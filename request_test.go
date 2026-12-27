package requests

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json/v2"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/test-go/testify/require"
)

type closeSignalBody struct {
	io.ReadCloser
	closed chan<- struct{}
}

type failingReader struct{}

func (failingReader) Read([]byte) (int, error) {
	return 0, errCodecRead
}

var errCodecRead = errors.New("codec read failed")

func (b *closeSignalBody) Close() error {
	err := b.ReadCloser.Close()
	select {
	case b.closed <- struct{}{}:
	default:
	}
	return err
}

func TestMiddlewareShortCircuitClosesStreamingMultipartBody(t *testing.T) {
	middlewareErr := errors.New("middleware stopped delivery")
	tests := []struct {
		name    string
		result  func(*http.Request) (*http.Response, error)
		wantErr error
	}{
		{
			name: "response",
			result: func(req *http.Request) (*http.Response, error) {
				return &http.Response{
					Status:     "204 No Content",
					StatusCode: http.StatusNoContent,
					Header:     http.Header{},
					Body:       http.NoBody,
					Request:    req,
				}, nil
			},
		},
		{
			name: "error",
			result: func(*http.Request) (*http.Response, error) {
				return nil, middlewareErr
			},
			wantErr: middlewareErr,
		},
		{
			name: "nil response",
			result: func(*http.Request) (*http.Response, error) {
				return nil, nil
			},
			wantErr: ErrResponseNil,
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				bodyClosed := make(chan struct{}, 1)
				var capturedBody io.ReadCloser
				client := newTestClient(t)
				client.addMiddleware(func(MiddlewareHandlerFunc) MiddlewareHandlerFunc {
					return func(req *http.Request) (*http.Response, error) {
						capturedBody = &closeSignalBody{ReadCloser: req.Body, closed: bodyClosed}
						req.Body = capturedBody
						return test.result(req)
					}
				})

				resp, err := client.Post("https://example.com").
					Multipart(NewMultipart().FileString("upload", "payload.txt", "payload")).
					Send(t.Context())
				if test.wantErr == nil {
					require.NoError(t, err)
					assert.Equal(t, 0, resp.Attempts())
				} else {
					assert.Nil(t, resp)
					assert.ErrorIs(t, err, test.wantErr)
				}

				select {
				case <-bodyClosed:
				default:
					_ = capturedBody.Close()
					synctest.Wait()
					t.Fatal("middleware short circuit did not close the undelivered request body")
				}
				synctest.Wait()
			})
		})
	}
}

func TestMiddlewareShortCircuitSendStreamCleanup(t *testing.T) {
	middlewareErr := errors.New("middleware stopped stream delivery")
	tests := []struct {
		name               string
		result             func(*http.Request, chan<- struct{}) (*http.Response, error)
		wantErr            error
		wantResponseClosed bool
	}{
		{
			name: "response",
			result: func(req *http.Request, closed chan<- struct{}) (*http.Response, error) {
				return &http.Response{
					Status:     "200 OK",
					StatusCode: http.StatusOK,
					Header:     http.Header{},
					Body: &closeSignalBody{
						ReadCloser: io.NopCloser(strings.NewReader("first\nsecond\n")),
						closed:     closed,
					},
					Request: req,
				}, nil
			},
			wantResponseClosed: true,
		},
		{
			name: "partial response and error",
			result: func(req *http.Request, closed chan<- struct{}) (*http.Response, error) {
				return &http.Response{
					StatusCode: http.StatusBadGateway,
					Header:     http.Header{},
					Body:       &closeSignalBody{ReadCloser: http.NoBody, closed: closed},
					Request:    req,
				}, middlewareErr
			},
			wantErr:            middlewareErr,
			wantResponseClosed: true,
		},
		{
			name: "nil response",
			result: func(*http.Request, chan<- struct{}) (*http.Response, error) {
				return nil, nil
			},
			wantErr: ErrResponseNil,
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				requestBodyClosed := make(chan struct{}, 1)
				responseBodyClosed := make(chan struct{}, 1)
				logger := &mockLogger{}
				client := newTestClient(t,
					WithLogger(logger),
					WithMiddleware(func(MiddlewareHandlerFunc) MiddlewareHandlerFunc {
						return func(req *http.Request) (*http.Response, error) {
							req.Body = &closeSignalBody{ReadCloser: req.Body, closed: requestBodyClosed}
							return test.result(req, responseBodyClosed)
						}
					}),
				)

				resp, err := client.Post("https://example.com").
					Timeout(time.Second).
					Multipart(NewMultipart().FileString("upload", "payload.txt", "payload")).
					SendStream(t.Context())
				if test.wantErr != nil {
					assert.Nil(t, resp)
					detail, ok := errors.AsType[*DeliveryError](err)
					require.True(t, ok)
					assert.Zero(t, detail.Attempts)
					if test.wantResponseClosed {
						assert.Equal(t, http.StatusBadGateway, detail.StatusCode)
					} else {
						assert.Zero(t, detail.StatusCode)
					}
					assert.ErrorIs(t, err, test.wantErr)
					require.NotEmpty(t, logger.Errors)
				} else {
					require.NoError(t, err)
					var lines int
					for line, lineErr := range resp.Lines() {
						require.NoError(t, lineErr)
						assert.Equal(t, "first", string(line))
						lines++
						break
					}
					assert.Equal(t, 1, lines)
					require.NoError(t, resp.Close())
				}

				select {
				case <-requestBodyClosed:
				default:
					t.Fatal("middleware short circuit did not close the undelivered request body")
				}
				select {
				case <-responseBodyClosed:
					assert.True(t, test.wantResponseClosed)
				default:
					assert.False(t, test.wantResponseClosed)
				}
				synctest.Wait()
			})
		})
	}
}

func TestMiddlewareShortCircuitReplacedMultipartBody(t *testing.T) {
	for _, stream := range []bool{false, true} {
		for _, replacement := range []string{"nil", "empty", "unchanged", "closed"} {
			for _, result := range []string{"response", "error", "nil"} {
				t.Run(fmt.Sprintf("stream=%v/%s/%s", stream, replacement, result), func(t *testing.T) {
					synctest.Test(t, func(t *testing.T) {
						stopped := errors.New("stopped")
						var original io.ReadCloser
						calls := 0
						client := newTestClient(t, WithTransport(testRoundTripperFunc(func(*http.Request) (*http.Response, error) {
							calls++
							return nil, errors.New("unexpected transport")
						})), WithMiddleware(func(MiddlewareHandlerFunc) MiddlewareHandlerFunc {
							return func(req *http.Request) (*http.Response, error) {
								original = req.Body
								switch replacement {
								case "nil":
									req.Body = nil
								case "empty":
									req.Body = http.NoBody
								case "closed":
									_ = req.Body.Close()
								}
								switch result {
								case "response":
									return &http.Response{StatusCode: 204, Header: http.Header{}, Body: http.NoBody, Request: req}, nil
								case "error":
									return nil, stopped
								default:
									return nil, nil
								}
							}
						}))
						b := client.Post("http://example.test").Multipart(NewMultipart().FileString("f", "a.txt", "payload"))
						var err error
						if stream {
							var resp *StreamResponse
							resp, err = b.SendStream(t.Context())
							if resp != nil {
								require.NoError(t, resp.Close())
							}
						} else {
							_, err = b.Send(t.Context())
						}
						switch result {
						case "response":
							require.NoError(t, err)
						case "error":
							assert.ErrorIs(t, err, stopped)
						default:
							assert.ErrorIs(t, err, ErrResponseNil)
						}
						require.NotNil(t, original)
						_, readErr := original.Read(make([]byte, 1))
						_ = original.Close() // Release the producer even when the assertion fails.
						synctest.Wait()
						assert.ErrorIs(t, readErr, io.ErrClosedPipe)
						assert.Zero(t, calls)
					})
				})
			}
		}
	}
}

func TestMiddlewareShortCircuitClosesOriginalOnce(t *testing.T) {
	for _, mode := range []string{"unchanged", "wrapped", "closed"} {
		t.Run(mode, func(t *testing.T) {
			body := &recordingResponseBody{}
			req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, "http://example.test", body)
			require.NoError(t, err)
			wrapperClosed := make(chan struct{}, 2)
			d := &openedDelivery{request: req, deliverySnapshot: &deliverySnapshot{}}
			d.middlewares = []Middleware{
				func(MiddlewareHandlerFunc) MiddlewareHandlerFunc {
					return func(req *http.Request) (*http.Response, error) {
						switch mode {
						case "wrapped":
							req.Body = &closeSignalBody{ReadCloser: req.Body, closed: wrapperClosed}
						case "closed":
							_ = req.Body.Close()
						}
						return nil, nil
					}
				},
			}
			_, err = d.do()
			require.NoError(t, err)
			assert.Zero(t, d.attempts)
			assert.Equal(t, 1, body.closeCount)
			if mode == "wrapped" {
				assert.Len(t, wrapperClosed, 1)
			}
		})
	}
}

func TestOrderedHeadersAttachMetadataAndApplyHeaders(t *testing.T) {
	headers := HeaderOrder{
		{Key: "X-First", Values: []string{"1"}},
		{Key: ":authority", Values: []string{"metadata-only"}},
		{Key: "X-Second", Values: []string{"2a", "2b"}},
	}

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, "1", r.Header.Get("X-First"))
		assert.Equal(t, []string{"2a", "2b"}, r.Header.Values("X-Second"))
		assert.Empty(t, r.Header.Values(":authority"))
		_, _ = w.Write([]byte("ok"))
	}))
	defer server.Close()

	client := newTestClient(t)
	client.addMiddleware(func(next MiddlewareHandlerFunc) MiddlewareHandlerFunc {
		return func(req *http.Request) (*http.Response, error) {
			ordered, ok := OrderedHeaders(req)
			require.True(t, ok)
			assert.Equal(t, []string{"X-First", ":authority", "X-Second"}, ordered.Keys())
			first, ok := ordered.Get("X-First")
			require.True(t, ok)
			assert.Equal(t, []string{"1"}, first)
			return next(req)
		}
	})

	req := client.Get(server.URL).OrderedHeaders(headers)
	headers[0].Values[0] = "mutated"

	_, err := req.Send(context.Background())
	require.NoError(t, err)
}

func TestOrderedHeadersCaseInsensitiveDuplicatesDoNotLeakAfterOverride(t *testing.T) {
	headers := HeaderOrder{
		{Key: "X-Dupe", Values: []string{"one"}},
		{Key: "x-dupe", Values: []string{"two"}},
		{Key: "X-Keep", Values: []string{"keep"}},
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte("ok"))
	}))
	defer server.Close()

	client := newTestClient(t)
	client.addMiddleware(func(next MiddlewareHandlerFunc) MiddlewareHandlerFunc {
		return func(req *http.Request) (*http.Response, error) {
			assert.Equal(t, []string{"request"}, req.Header.Values("X-Dupe"))

			ordered, ok := OrderedHeaders(req)
			require.True(t, ok)
			assert.Equal(t, []string{"X-Dupe", "X-Keep"}, ordered.Keys())
			dupe, ok := ordered.Get("X-Dupe")
			require.True(t, ok)
			assert.Equal(t, []string{"request"}, dupe)

			return next(req)
		}
	})

	_, err := client.Get(server.URL).
		OrderedHeaders(headers).
		Header("x-dupe", "request").
		Send(t.Context())
	require.NoError(t, err)
}

func TestOrderedHeadersNilClearsRequestHeaders(t *testing.T) {
	t.Parallel()

	headers := HeaderOrder{{Key: "X-First", Values: []string{"1"}}}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Empty(t, r.Header.Get("X-First"))
		_, _ = w.Write([]byte("ok"))
	}))
	defer server.Close()

	client := newTestClient(t)
	client.addMiddleware(func(next MiddlewareHandlerFunc) MiddlewareHandlerFunc {
		return func(req *http.Request) (*http.Response, error) {
			_, ok := OrderedHeaders(req)
			assert.False(t, ok)
			return next(req)
		}
	})

	_, err := client.Get(server.URL).
		OrderedHeaders(headers).
		OrderedHeaders(nil).
		Send(t.Context())
	require.NoError(t, err)
}

func TestSetDefaultOrderedHeadersNilClearsDefaults(t *testing.T) {
	t.Parallel()

	headers := HeaderOrder{{Key: "X-Default", Values: []string{"1"}}}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Empty(t, r.Header.Get("X-Default"))
		_, _ = w.Write([]byte("ok"))
	}))
	defer server.Close()

	client := newTestClient(t, WithOrderedHeaders(headers))
	client.setDefaultOrderedHeaders(nil)
	client.addMiddleware(func(next MiddlewareHandlerFunc) MiddlewareHandlerFunc {
		return func(req *http.Request) (*http.Response, error) {
			_, ok := OrderedHeaders(req)
			assert.False(t, ok)
			return next(req)
		}
	})

	_, err := client.Get(server.URL).Send(t.Context())
	require.NoError(t, err)
}

func TestOrderedHeadersMergeClientDefaultsAndRequestOverrides(t *testing.T) {
	clientHeaders := HeaderOrder{
		{Key: "X-First", Values: []string{"client"}},
		{Key: ":authority", Values: []string{"metadata-only"}},
		{Key: "X-Shared", Values: []string{"client"}},
	}
	requestHeaders := HeaderOrder{
		{Key: "X-Shared", Values: []string{"request"}},
		{Key: "X-Second", Values: []string{"request"}},
	}

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, "client", r.Header.Get("X-First"))
		assert.Equal(t, "request", r.Header.Get("X-Shared"))
		assert.Equal(t, "request", r.Header.Get("X-Second"))
		assert.Empty(t, r.Header.Values(":authority"))
		_, _ = w.Write([]byte("ok"))
	}))
	defer server.Close()

	client := newTestClient(t, WithOrderedHeaders(clientHeaders))
	clientHeaders[0].Values[0] = "mutated"
	client.addMiddleware(func(next MiddlewareHandlerFunc) MiddlewareHandlerFunc {
		return func(req *http.Request) (*http.Response, error) {
			ordered, ok := OrderedHeaders(req)
			require.True(t, ok)
			assert.Equal(t, []string{"X-First", ":authority", "X-Shared", "X-Second"}, ordered.Keys())

			shared, ok := ordered.Get("X-Shared")
			require.True(t, ok)
			assert.Equal(t, []string{"request"}, shared)

			ordered[0].Values[0] = "changed"
			again, ok := OrderedHeaders(req)
			require.True(t, ok)
			first, ok := again.Get("X-First")
			require.True(t, ok)
			assert.Equal(t, []string{"client"}, first)
			return next(req)
		}
	})

	req := client.Get(server.URL).OrderedHeaders(requestHeaders)
	requestHeaders[0].Values[0] = "mutated"

	_, err := req.Send(context.Background())
	require.NoError(t, err)
}

func TestOrderedHeadersStaySyncedWithHeaderHelpers(t *testing.T) {
	headers := HeaderOrder{
		{Key: "X-First", Values: []string{"1"}},
		{Key: "X-Delete", Values: []string{"remove"}},
	}

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, []string{"2", "3"}, r.Header.Values("X-First"))
		assert.Equal(t, "4", r.Header.Get("X-Added"))
		assert.Equal(t, []string{"5", "6"}, r.Header.Values("X-Bulk"))
		assert.Empty(t, r.Header.Get("X-Delete"))
		assert.Equal(t, "application/json", r.Header.Get("Content-Type"))
		assert.Equal(t, "application/json", r.Header.Get("Accept"))
		assert.Equal(t, "agent", r.Header.Get("User-Agent"))
		assert.Equal(t, "https://example.com", r.Header.Get("Referer"))
		_, _ = w.Write([]byte("ok"))
	}))
	defer server.Close()

	client := newTestClient(t)
	client.addMiddleware(func(next MiddlewareHandlerFunc) MiddlewareHandlerFunc {
		return func(req *http.Request) (*http.Response, error) {
			ordered, ok := OrderedHeaders(req)
			require.True(t, ok)
			assert.Equal(t, []string{
				"X-First",
				"X-Added",
				"X-Bulk",
				"Content-Type",
				"Accept",
				"User-Agent",
				"Referer",
			}, ordered.Keys())

			first, ok := ordered.Get("X-First")
			require.True(t, ok)
			assert.Equal(t, []string{"2", "3"}, first)
			bulk, ok := ordered.Get("X-Bulk")
			require.True(t, ok)
			assert.Equal(t, []string{"5", "6"}, bulk)

			contentType, ok := ordered.Get("Content-Type")
			require.True(t, ok)
			assert.Equal(t, []string{"application/json"}, contentType)
			return next(req)
		}
	})

	_, err := client.Post(server.URL).
		OrderedHeaders(headers).
		Header("x-first", "2").
		AddHeader("X-FIRST", "3").
		AddHeader("X-Added", "4").
		Headers(http.Header{"X-Bulk": {"5", "6"}}).
		DelHeader("x-delete").
		ContentType("text/plain").
		Accept("application/json").
		UserAgent("agent").
		Referer("https://example.com").
		JSON(map[string]string{"hello": "world"}).
		Send(context.Background())
	require.NoError(t, err)
}

func TestOrderedHeadersStaySyncedWithTextContentType(t *testing.T) {
	headers := HeaderOrder{{Key: "X-First", Values: []string{"1"}}}

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, "text/plain", r.Header.Get("Content-Type"))
		_, _ = w.Write([]byte("ok"))
	}))
	defer server.Close()

	client := newTestClient(t)
	client.addMiddleware(func(next MiddlewareHandlerFunc) MiddlewareHandlerFunc {
		return func(req *http.Request) (*http.Response, error) {
			ordered, ok := OrderedHeaders(req)
			require.True(t, ok)
			assert.Equal(t, []string{"X-First", "Content-Type"}, ordered.Keys())
			contentType, ok := ordered.Get("Content-Type")
			require.True(t, ok)
			assert.Equal(t, []string{"text/plain"}, contentType)
			return next(req)
		}
	})

	_, err := client.Post(server.URL).
		OrderedHeaders(headers).
		Text("hello").
		Send(context.Background())
	require.NoError(t, err)
}

func TestOrderedHeadersDropClientMetadataWhenPlainRequestHeaderOverrides(t *testing.T) {
	clientHeaders := HeaderOrder{
		{Key: "X-First", Values: []string{"client"}},
		{Key: "X-Shared", Values: []string{"client"}},
	}

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, "client", r.Header.Get("X-First"))
		assert.Equal(t, "request", r.Header.Get("X-Shared"))
		_, _ = w.Write([]byte("ok"))
	}))
	defer server.Close()

	client := newTestClient(t, WithOrderedHeaders(clientHeaders))
	client.addMiddleware(func(next MiddlewareHandlerFunc) MiddlewareHandlerFunc {
		return func(req *http.Request) (*http.Response, error) {
			ordered, ok := OrderedHeaders(req)
			require.True(t, ok)
			assert.Equal(t, []string{"X-First"}, ordered.Keys())
			return next(req)
		}
	})

	_, err := client.Get(server.URL).Header("X-Shared", "request").Send(context.Background())
	require.NoError(t, err)
}

func TestHeadersPreserveMultipleValuesWhenOverridingOrderedDefaults(t *testing.T) {
	clientHeaders := HeaderOrder{
		{Key: "X-Keep", Values: []string{"default"}},
		{Key: "X-Multi", Values: []string{"default"}},
	}

	client := newTestClient(t, WithOrderedHeaders(clientHeaders))
	client.addMiddleware(func(next MiddlewareHandlerFunc) MiddlewareHandlerFunc {
		return func(req *http.Request) (*http.Response, error) {
			assert.Equal(t, []string{"default"}, req.Header.Values("X-Keep"))
			assert.Equal(t, []string{"one", "two"}, req.Header.Values("X-Multi"))

			ordered, ok := OrderedHeaders(req)
			require.True(t, ok)
			assert.Equal(t, []string{"X-Keep"}, ordered.Keys())

			return &http.Response{
				StatusCode: http.StatusOK,
				Status:     "200 OK",
				Header:     http.Header{},
				Body:       http.NoBody,
				Request:    req,
			}, nil
		}
	})

	_, err := client.Get("https://example.com").
		Headers(http.Header{"X-Multi": []string{"one", "two"}}).
		Send(t.Context())
	require.NoError(t, err)
}

func TestMetadataPrecedenceClientAuthOverridesClientHeader(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, []string{"Bearer client-token"}, r.Header.Values("Authorization"))
		w.WriteHeader(http.StatusOK)
	}))
	defer server.Close()

	client := newTestClient(t,
		WithBaseURL(server.URL),
		WithHTTPClient(server.Client()),
		WithHeaders(http.Header{"Authorization": {"client-header"}}),
		WithBearerAuth("client-token"),
	)
	_, err := client.Get("/").Send(t.Context())
	require.NoError(t, err)
}

func TestMetadataPrecedenceRequestHeadersOverrideClientAuth(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, []string{"request-first", "request-second"}, r.Header.Values("Authorization"))
		w.WriteHeader(http.StatusOK)
	}))
	defer server.Close()

	client := newTestClient(t,
		WithBaseURL(server.URL),
		WithHTTPClient(server.Client()),
		WithHeaders(http.Header{"Authorization": {"client-header"}}),
		WithBearerAuth("client-token"),
	)
	_, err := client.Get("/").Headers(http.Header{
		"authorization": {"request-first", "request-second"},
	}).Send(t.Context())
	require.NoError(t, err)
}

func TestMetadataPrecedenceRequestAuthSynchronizesOrderedAuthorization(t *testing.T) {
	clientOrdered := HeaderOrder{
		{Key: "Authorization", Values: []string{"client-header"}},
		{Key: "X-Client", Values: []string{"client"}},
	}
	requestOrdered := HeaderOrder{
		{Key: ":authority", Values: []string{"api.example.com"}},
		{Key: "authorization", Values: []string{"request-header"}},
	}
	client := newTestClient(t,
		WithOrderedHeaders(clientOrdered),
		WithBearerAuth("client-token"),
		WithTransport(testRoundTripperFunc(func(req *http.Request) (*http.Response, error) {
			assert.Equal(t, []string{"Bearer request-token"}, req.Header.Values("Authorization"))
			ordered, ok := OrderedHeaders(req)
			require.True(t, ok)
			auth, ok := ordered.Get("authorization")
			require.True(t, ok)
			assert.Equal(t, []string{"Bearer request-token"}, auth)
			authority, ok := ordered.Get(":authority")
			require.True(t, ok)
			assert.Equal(t, []string{"api.example.com"}, authority)
			return &http.Response{
				Status:     "200 OK",
				StatusCode: http.StatusOK,
				Header:     http.Header{},
				Body:       http.NoBody,
				Request:    req,
			}, nil
		})),
	)

	_, err := client.Get("https://example.com").
		OrderedHeaders(requestOrdered).
		Auth(BearerAuth{Token: "request-token"}).
		Send(t.Context())

	require.NoError(t, err)
}

func TestMetadataPrecedenceClientAuthSynchronizesOrderedAuthorization(t *testing.T) {
	ordered := HeaderOrder{
		{Key: ":authority", Values: []string{"api.example.com"}},
		{Key: "Authorization", Values: []string{"client-header"}},
	}
	client := newTestClient(t,
		WithOrderedHeaders(ordered),
		WithBearerAuth("client-token"),
		WithTransport(testRoundTripperFunc(func(req *http.Request) (*http.Response, error) {
			assert.Equal(t, []string{"Bearer client-token"}, req.Header.Values("Authorization"))
			gotOrdered, ok := OrderedHeaders(req)
			require.True(t, ok)
			auth, ok := gotOrdered.Get("Authorization")
			require.True(t, ok)
			assert.Equal(t, []string{"Bearer client-token"}, auth)
			authority, ok := gotOrdered.Get(":authority")
			require.True(t, ok)
			assert.Equal(t, []string{"api.example.com"}, authority)
			return &http.Response{
				Status:     "200 OK",
				StatusCode: http.StatusOK,
				Header:     http.Header{},
				Body:       http.NoBody,
				Request:    req,
			}, nil
		})),
	)

	_, err := client.Get("https://example.com").Send(t.Context())
	require.NoError(t, err)
}

func TestRequestCookieOccurrencesPreserveOrder(t *testing.T) {
	setters := []struct {
		name  string
		apply func(*RequestBuilder) *RequestBuilder
	}{
		{
			name: "Cookie",
			apply: func(b *RequestBuilder) *RequestBuilder {
				return b.Cookie("theme", "first").Cookie("other", "middle").Cookie("theme", "second")
			},
		},
		{
			name: "CookieValue",
			apply: func(b *RequestBuilder) *RequestBuilder {
				return b.CookieValue("theme", Public("first")).
					Cookie("other", "middle").CookieValue("theme", Public("second"))
			},
		},
		{
			name: "Header",
			apply: func(b *RequestBuilder) *RequestBuilder {
				return b.Header("Cookie", "theme=first; other=middle; theme=second")
			},
		},
		{
			name: "AddHeader",
			apply: func(b *RequestBuilder) *RequestBuilder {
				return b.AddHeader("Cookie", "theme=first").
					AddHeader("Cookie", "other=middle; theme=second")
			},
		},
	}
	for _, setter := range setters {
		for _, stream := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/stream=%t", setter.name, stream), func(t *testing.T) {
				observed := make(chan string, 1)
				server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					observed <- r.Header.Get("Cookie")
					w.WriteHeader(http.StatusOK)
				}))
				defer server.Close()

				builder := setter.apply(newTestClient(t, WithHTTPClient(server.Client())).Get(server.URL))
				if stream {
					response, err := builder.SendStream(t.Context())
					require.NoError(t, err)
					require.NoError(t, response.Close())
				} else {
					_, err := builder.Send(t.Context())
					require.NoError(t, err)
				}
				assert.Equal(t, "theme=first; other=middle; theme=second", <-observed)
			})
		}
	}
}

func TestMetadataPrecedenceCookieLayersPreserveOccurrences(t *testing.T) {
	const want = "client=first; client=second; Theme=case-sensitive; shared=client-cookie; " +
		"header=first; header=second; theme=first; other=middle; theme=second"
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = fmt.Fprint(w, r.Header.Get("Cookie"))
	}))
	defer server.Close()
	client := newTestClient(t,
		WithHTTPClient(server.Client()),
		WithOrderedHeaders(HeaderOrder{{Key: "Cookie", Values: []string{
			"theme=client-header; client=first; client=second; Theme=case-sensitive; shared=header",
		}}}),
		WithCookies(map[string]string{"theme": "client-cookie", "shared": "client-cookie"}),
		WithMiddleware(func(next MiddlewareHandlerFunc) MiddlewareHandlerFunc {
			return func(req *http.Request) (*http.Response, error) {
				ordered, ok := OrderedHeaders(req)
				require.True(t, ok)
				cookies, ok := ordered.Get("cookie")
				require.True(t, ok)
				assert.Equal(t, []string{want}, cookies)
				assert.Equal(t, req.Header.Values("Cookie"), cookies)
				return next(req)
			}
		}),
	)

	response, err := client.Get(server.URL).
		OrderedHeaders(HeaderOrder{{Key: "cookie", Values: []string{
			"theme=request-header-first; header=first; theme=request-header-second; header=second",
		}}}).
		Cookie("theme", "first").Cookie("other", "middle").Cookie("theme", "second").
		Send(t.Context())

	require.NoError(t, err)
	assert.Equal(t, want, response.String())
}

func TestDelCookieRemovesAllRequestOccurrences(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = fmt.Fprint(w, r.Header.Get("Cookie"))
	}))
	defer server.Close()
	client := newTestClient(t,
		WithHTTPClient(server.Client()),
		WithCookies(map[string]string{"theme": "default"}),
	)

	response, err := client.Get(server.URL).
		Cookie("theme", "first").Cookie("other", "middle").Cookie("theme", "second").
		DelCookie("theme").Send(t.Context())

	require.NoError(t, err)
	assert.Equal(t, "theme=default; other=middle", response.String())
}

func TestMetadataPrecedenceRequestCookiesOverrideByName(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		values := map[string]string{}
		counts := map[string]int{}
		for _, cookie := range r.Cookies() {
			values[cookie.Name] = cookie.Value
			counts[cookie.Name]++
		}
		assert.Equal(t, map[string]string{
			"default": "client",
			"shared":  "request",
			"local":   "request",
		}, values)
		assert.Equal(t, 1, counts["shared"])
		w.WriteHeader(http.StatusOK)
	}))
	defer server.Close()

	client := newTestClient(t,
		WithBaseURL(server.URL),
		WithHTTPClient(server.Client()),
		WithCookies(map[string]string{
			"default": "client",
			"shared":  "client",
		}),
	)
	_, err := client.Get("/").
		Cookie("shared", "request").
		Cookie("local", "request").
		Send(t.Context())
	require.NoError(t, err)
}

func TestMetadataPrecedenceSynchronizesOrderedCookies(t *testing.T) {
	clientOrdered := HeaderOrder{{Key: "Cookie", Values: []string{"default=client; shared=client"}}}
	requestOrdered := HeaderOrder{
		{Key: ":authority", Values: []string{"api.example.com"}},
		{Key: "cookie", Values: []string{"shared=request"}},
	}
	client := newTestClient(t,
		WithOrderedHeaders(clientOrdered),
		WithTransport(testRoundTripperFunc(func(req *http.Request) (*http.Response, error) {
			assert.Equal(t, []string{"default=client; shared=request; local=request"}, req.Header.Values("Cookie"))
			ordered, ok := OrderedHeaders(req)
			require.True(t, ok)
			cookies, ok := ordered.Get("cookie")
			require.True(t, ok)
			assert.Equal(t, req.Header.Values("Cookie"), cookies)
			authority, ok := ordered.Get(":authority")
			require.True(t, ok)
			assert.Equal(t, []string{"api.example.com"}, authority)
			return &http.Response{
				Status:     "200 OK",
				StatusCode: http.StatusOK,
				Header:     http.Header{},
				Body:       http.NoBody,
				Request:    req,
			}, nil
		})),
	)

	_, err := client.Get("https://example.com").
		OrderedHeaders(requestOrdered).
		Cookie("local", "request").
		Send(t.Context())

	require.NoError(t, err)
}

func TestMetadataPrecedencePreservesMiddlewareRetryCadence(t *testing.T) {
	var middlewareCalls atomic.Int64
	var transportCalls atomic.Int64
	client := newTestClient(t,
		WithRetry(RetryPolicy{Max: 1, Backoff: ConstantBackoffStrategy(0)}),
		WithTransport(testRoundTripperFunc(func(req *http.Request) (*http.Response, error) {
			status := http.StatusInternalServerError
			if transportCalls.Add(1) == 2 {
				status = http.StatusOK
			}
			return &http.Response{
				Status:     http.StatusText(status),
				StatusCode: status,
				Header:     http.Header{},
				Body:       http.NoBody,
				Request:    req,
			}, nil
		})),
	)
	client.addMiddleware(func(next MiddlewareHandlerFunc) MiddlewareHandlerFunc {
		return func(req *http.Request) (*http.Response, error) {
			middlewareCalls.Add(1)
			return next(req)
		}
	})

	resp, err := client.Get("https://example.com").Send(t.Context())

	require.NoError(t, err)
	assert.Equal(t, 2, resp.Attempts())
	assert.Equal(t, int64(1), middlewareCalls.Load())
	assert.Equal(t, int64(2), transportCalls.Load())
}

func TestRequestCancellation(t *testing.T) {
	t.Parallel()

	release := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		<-release
		_, _ = fmt.Fprintln(w, "This response may never be sent")
	}))
	defer server.Close()
	defer close(release)

	client := newTestClient(t, WithBaseURL(server.URL))
	ctx, cancel := context.WithCancelCause(context.Background())
	cancel(errTestTimeout)

	_, err := client.Get("/").Send(ctx)
	require.Error(t, err)
	assert.ErrorIs(t, context.Cause(ctx), errTestTimeout)
}

// TestSendMethodQuery checks the Send method for handling query parameters.
func TestSendMethodQuery(t *testing.T) {
	// Start a test HTTP server.
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Respond with the full URL received, including query parameters.
		_, _ = fmt.Fprintln(w, r.URL.String())
	}))
	defer server.Close()

	// Define a client with the test server's URL.
	client := newTestClient(t, WithBaseURL(server.URL))

	tests := []struct {
		name          string
		url           string            // URL to request, may include query params
		additionalQPs map[string]string // Query params added via Query method
		expectedURL   string            // Expected URL path and query received by the server
	}{
		{
			name:        "URL only",
			url:         "/test?param1=value1",
			expectedURL: "/test?param1=value1",
		},
		{
			name:          "Method only",
			url:           "/test",
			additionalQPs: map[string]string{"param2": "value2"},
			expectedURL:   "/test?param2=value2",
		},
		{
			name:          "URL and Method",
			url:           "/test?param1=value1",
			additionalQPs: map[string]string{"param2": "value2"},
			expectedURL:   "/test?param1=value1&param2=value2",
		},
		{
			name:          "Method preserves URL value",
			url:           "/test?param1=value1",
			additionalQPs: map[string]string{"param1": "value2"},
			expectedURL:   "/test?param1=value1&param1=value2",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			// Create a new RequestBuilder for each test case.
			rb := client.Request(http.MethodGet, tc.url)

			// If there are additional query params defined, add them.
			if tc.additionalQPs != nil {
				for key, value := range tc.additionalQPs {
					rb.Queries(map[string][]string{key: {value}})
				}
			}

			// Send the request.
			resp, err := rb.Send(context.Background())
			assert.NoError(t, err)

			// Read the response body.
			bodyBytes, err := io.ReadAll(resp.Raw().Body)
			assert.NoError(t, err)
			body := string(bodyBytes)

			// The body should contain the expected URL path and query.
			assert.Contains(t, body, tc.expectedURL, "The server did not receive the expected URL.")
		})
	}
}

func TestPatchDispatchesSelectedMethodAndPath(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, http.MethodPatch, r.Method)
		assert.Equal(t, "/mutated", r.URL.Path)
		w.WriteHeader(http.StatusNoContent)
	}))
	defer server.Close()

	client := newTestClient(t, WithBaseURL(server.URL))
	resp, err := client.Patch("/mutated").Send(t.Context())

	require.NoError(t, err)
	assert.Equal(t, http.StatusNoContent, resp.StatusCode())
}

func TestSendPreservesRepeatedQueryValues(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = fmt.Fprintln(w, r.URL.RawQuery)
	}))
	defer server.Close()

	client := newTestClient(t, WithBaseURL(server.URL))
	resp, err := client.Get("/search?tag=existing").
		Query("tag", "builder").
		Queries(url.Values{"tag": {"queries"}}).
		Send(t.Context())
	require.NoError(t, err)

	body, err := io.ReadAll(resp.Raw().Body)
	require.NoError(t, err)
	got, err := url.ParseQuery(strings.TrimSpace(string(body)))
	require.NoError(t, err)
	assert.Equal(t, []string{"existing", "builder", "queries"}, got["tag"])
}

func TestQueryEncodedRequest(t *testing.T) {
	t.Parallel()
	var calls atomic.Int32
	queries := make(chan string, 4)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		index := calls.Add(1)
		if index <= int32(cap(queries)) {
			queries <- r.URL.RawQuery
		}
		w.WriteHeader(http.StatusNoContent)
	}))
	defer server.Close()
	client := newTestClient(t, WithBaseURL(server.URL+"/api?tag=base-one&tag=base-two"))

	t.Run("wire and disclosure", func(t *testing.T) {
		builder := client.Get("/search?tag=path").
			QueryEncoded("a&=b", "").
			Query("tag", "before,delimiter").
			QueryEncoded("tag", "a%2Cb,c%26d%3De,%2525").
			QueryValue("tag", Public("middle")).
			QueryEncoded("tag", "a%7Cb|c%20d+e")

		preview, err := builder.Preview(t.Context())
		require.NoError(t, err)
		assert.Empty(t, preview.URL().RawQuery)
		entries := preview.Query()
		assert.Equal(t, []string{"a&=b", "tag"}, previewQueryKeys(entries))
		require.Len(t, entries, 2)
		assert.Equal(t, []PreviewValue{{state: PreviewValueOmitted}}, entries[0].Values())
		assert.Equal(t, []PreviewValue{
			{state: PreviewValueOmitted}, {state: PreviewValueOmitted}, {state: PreviewValueOmitted},
			{state: PreviewValueOmitted}, {state: PreviewValueOmitted},
			{state: PreviewValueOmitted}, {state: PreviewValueOmitted},
		}, entries[1].Values())

		prepared, err := builder.Prepare(t.Context(), PrepareOptions{})
		require.NoError(t, err)
		preparedQuery := prepared.Query()
		require.Len(t, preparedQuery, 2)
		assert.Equal(t, "a&=b", preparedQuery[0].Name())
		assert.Equal(t, "tag", preparedQuery[1].Name())
		values := preparedQuery[1].Values()
		require.Len(t, values, 7)
		for i, value := range values {
			if i == 5 {
				assert.Equal(t, PreparedValuePresent, value.State())
				assert.Equal(t, "middle", value.Value())
				continue
			}
			assert.Equal(t, PreparedValueRedacted, value.State())
			assert.Empty(t, value.Value())
		}

		assert.Zero(t, calls.Load())
		const want = "a%26%3Db=&tag=base-one&tag=base-two&tag=path&tag=before%2Cdelimiter&tag=a%2Cb,c%26d%3De,%2525&tag=middle&tag=a%7Cb|c%20d+e"
		_, err = builder.Send(t.Context())
		require.NoError(t, err)
		assert.Equal(t, want, <-queries)
		stream, err := builder.SendStream(t.Context())
		require.NoError(t, err)
		require.NoError(t, stream.Close())
		assert.Equal(t, want, <-queries)
	})

	t.Run("delete and replace", func(t *testing.T) {
		_, err := client.Get(server.URL+"/search?token=from-url").
			QueryEncoded("token", "stale%").
			Query("token", "old").
			DelQuery("token").
			QueryEncoded("token", "replacement%2Cvalue,tail").
			Send(t.Context())
		require.NoError(t, err)
		assert.Equal(t, "token=from-url&token=replacement%2Cvalue,tail", <-queries)
	})

	t.Run("invalid boundaries", func(t *testing.T) {
		before := calls.Load()
		for _, invalid := range []struct{ name, value string }{
			{"percent short", "secret-marker%"},
			{"percent non-hex", "secret-marker%2Z"},
			{"parameter separator", "secret-marker&x"},
			{"pair separator", "secret-marker=x"},
			{"legacy separator", "secret-marker;x"},
			{"fragment", "secret-marker#x"},
			{"space", "secret-marker x"},
			{"line break", "secret-marker\r\nx"},
			{"DEL", "secret-marker\x7fx"},
		} {
			t.Run(invalid.name, func(t *testing.T) {
				builder := client.Get("/search").QueryEncoded("secret-marker-name", invalid.value)
				preview, previewErr := builder.Preview(t.Context())
				prepared, prepareErr := builder.Prepare(t.Context(), PrepareOptions{})
				response, sendErr := builder.Send(t.Context())
				stream, streamErr := builder.SendStream(t.Context())
				assert.Nil(t, preview)
				assert.Nil(t, prepared)
				assert.Nil(t, response)
				assert.Nil(t, stream)
				for _, err := range []error{previewErr, prepareErr, sendErr, streamErr} {
					if assert.ErrorIs(t, err, ErrRequestCreationFailed) {
						assert.NotContains(t, err.Error(), "secret-marker")
					}
				}
			})
		}
		assert.Equal(t, before, calls.Load())
	})
}

func TestRequestPreviewResolvesMethodAndOmitsUnsafeTargetParts(t *testing.T) {
	client := newTestClient(t, WithBaseURL("https://user:password@example.com/api?base=one"))

	preview, err := client.Request("", "/items/{id}?tag=path#fragment").
		PathParam("id", "a/b").
		Query("tag", "builder").
		Preview(t.Context())

	require.NoError(t, err)
	assert.Equal(t, http.MethodGet, preview.Method())
	assert.Equal(t, "https", preview.Target().Scheme())
	assert.Equal(t, "example.com", preview.Target().Host())
	assert.Equal(t, PreviewValueOmitted, preview.Target().Path().State())

	safeURL := preview.URL()
	require.NotNil(t, safeURL)
	assert.Equal(t, "https", safeURL.Scheme)
	assert.Equal(t, "example.com", safeURL.Host)
	assert.Empty(t, safeURL.User)
	assert.Empty(t, safeURL.Path)
	assert.Empty(t, safeURL.RawQuery)
	assert.Empty(t, safeURL.Fragment)
	assert.Empty(t, safeURL.RawFragment)

	queries := preview.Query()
	require.Len(t, queries, 2)
	assert.Equal(t, "base", queries[0].Key())
	assert.Equal(t, "tag", queries[1].Key())
	assert.Len(t, queries[0].Values(), 1)
	assert.Len(t, queries[1].Values(), 2)
	for _, value := range queries[1].Values() {
		assert.Equal(t, PreviewValueOmitted, value.State())
	}
}

func TestRequestPreviewProjectsMetadataWithoutValues(t *testing.T) {
	ordered := HeaderOrder{
		{Key: "X-Ordered", Values: []string{"ordered"}},
		{Key: ":authority", Values: []string{"example.com"}},
	}
	client := newTestClient(t,
		WithHeaders(http.Header{
			"X-Client":     {"client"},
			"Content-Type": {"application/json"},
			"Cookie":       {"session=client; shared=client"},
		}),
		WithCookies(map[string]string{"default": "cookie", "shared": "default"}),
		WithBasicAuth("user", "password"),
	)

	preview, err := client.Post("https://example.com/items").
		OrderedHeaders(ordered).
		Header("X-Client", "request").
		Header("Content-Type", "text/plain").
		Header("Cookie", "shared=request; request=header").
		Cookie("request", "cookie").
		Auth(BearerAuth{Token: "token"}).
		Preview(t.Context())

	require.NoError(t, err)
	assert.Equal(t, "text/plain", preview.ContentType())
	headerValues := func(name string) []PreviewValue {
		for _, header := range preview.Headers() {
			if header.Key() == name {
				return header.Values()
			}
		}
		return nil
	}
	assert.Equal(t, []PreviewValue{{state: PreviewValueOmitted}}, headerValues("X-Client"))
	assert.Equal(t, []PreviewValue{{state: PreviewValuePresent, value: "text/plain"}}, headerValues("Content-Type"))
	assert.Equal(t, []PreviewValue{{state: PreviewValueOmitted}}, headerValues("Authorization"))

	orderedHeaders := preview.OrderedHeaders()
	require.Len(t, orderedHeaders, 5)
	assert.Equal(t, "X-Ordered", orderedHeaders[0].Key())
	assert.Equal(t, ":authority", orderedHeaders[1].Key())
	assert.Equal(t, PreviewValueOmitted, orderedHeaders[1].Values()[0].State())

	cookies := preview.Cookies()
	assert.Equal(t, []string{"session", "default", "shared", "request"}, []string{cookies[0].Name(), cookies[1].Name(), cookies[2].Name(), cookies[3].Name()})
	for _, cookie := range cookies {
		assert.Equal(t, PreviewValueOmitted, cookie.Value().State())
	}
}

func TestRequestPreviewCookieHeadersFollowDeliveryParser(t *testing.T) {
	invalidName := "bad\x00"
	nonASCIIName := string([]byte{0xc3, 0xa9})
	client := newTestClient(t,
		WithHeaders(http.Header{
			"Cookie": {"missing-equals; broken=\"unterminated; " + invalidName + "=value; " + nonASCIIName + "=value; client=one; shared=client; shared=client-last"},
		}),
	)

	preview, err := client.Get("https://example.com").Preview(t.Context())

	require.NoError(t, err)
	cookies := preview.Cookies()
	require.Len(t, cookies, 4)
	assert.Equal(t, []string{"missing-equals", "client", "shared", "shared"}, []string{
		cookies[0].Name(),
		cookies[1].Name(),
		cookies[2].Name(),
		cookies[3].Name(),
	})
	for _, cookie := range cookies {
		assert.Equal(t, PreviewValueOmitted, cookie.Value().State())
	}
}

func TestRequestPreviewCookiePrecedenceFiltersInvalidNames(t *testing.T) {
	nonASCIIName := string([]byte{0xc3, 0xa9})
	client := newTestClient(t,
		WithHeaders(http.Header{
			"Cookie": {"client=one; shared=client; shared=client-last"},
		}),
	)
	client.setDefaultCookie("default", "value")
	client.setDefaultCookie("bad\x00", "value")

	preview, err := client.Get("https://example.com").
		Header("Cookie", "shared=request; request=header; shared=request-last; malformed=\"unterminated").
		Cookie("typed", "value").
		Cookie(nonASCIIName, "value").
		Preview(t.Context())

	require.NoError(t, err)
	cookies := preview.Cookies()
	require.Len(t, cookies, 6)
	assert.Equal(t, []string{"client", "default", "shared", "request", "shared", "typed"}, []string{
		cookies[0].Name(),
		cookies[1].Name(),
		cookies[2].Name(),
		cookies[3].Name(),
		cookies[4].Name(),
		cookies[5].Name(),
	})
}

func TestRequestPreviewMultipartContentTypePrecedence(t *testing.T) {
	findHeader := func(headers PreviewHeaders, name string) (PreviewHeader, bool) {
		for _, header := range headers {
			if strings.EqualFold(header.Key(), name) {
				return header, true
			}
		}
		return PreviewHeader{}, false
	}

	t.Run("client default is not stale semantic content type", func(t *testing.T) {
		preview, err := newTestClient(t, WithContentType("application/json")).Post("https://example.com").
			Multipart(NewMultipart().Field("name", "value")).
			Preview(t.Context())

		require.NoError(t, err)
		assert.Equal(t, "multipart/form-data", preview.Body().MediaType())
		assert.Empty(t, preview.ContentType())
		_, ok := findHeader(preview.Headers(), "Content-Type")
		assert.False(t, ok)
	})

	t.Run("ordered client default is not stale intent", func(t *testing.T) {
		ordered := HeaderOrder{{Key: "Content-Type", Values: []string{"application/json"}}}
		preview, err := newTestClient(t, WithOrderedHeaders(ordered)).Post("https://example.com").
			Multipart(NewMultipart().Field("name", "value")).
			Preview(t.Context())

		require.NoError(t, err)
		assert.Empty(t, preview.ContentType())
		_, ok := findHeader(preview.Headers(), "Content-Type")
		assert.False(t, ok)
		_, ok = findHeader(preview.OrderedHeaders(), "Content-Type")
		assert.False(t, ok)
	})

	t.Run("explicit header after multipart wins", func(t *testing.T) {
		preview, err := newTestClient(t, WithContentType("application/json")).Post("https://example.com").
			Multipart(NewMultipart().Field("name", "value")).
			ContentType("application/custom").
			Preview(t.Context())

		require.NoError(t, err)
		assert.Equal(t, "application/custom", preview.ContentType())
		header, ok := findHeader(preview.Headers(), "Content-Type")
		require.True(t, ok)
		assert.Equal(t, []PreviewValue{{state: PreviewValuePresent, value: "application/custom"}}, header.Values())
	})

	t.Run("explicit header before multipart is replaced by generated type", func(t *testing.T) {
		preview, err := newTestClient(t).Post("https://example.com").
			ContentType("application/custom").
			Multipart(NewMultipart().Field("name", "value")).
			Preview(t.Context())

		require.NoError(t, err)
		assert.Empty(t, preview.ContentType())
		_, ok := findHeader(preview.Headers(), "Content-Type")
		assert.False(t, ok)
	})
}

func TestRequestPreviewAccessorsReturnDetachedValues(t *testing.T) {
	preview, err := newTestClient(t).Post("https://example.com/items?tag=one").
		Query("tag", "two").
		Header("X-Request", "value").
		Preview(t.Context())
	require.NoError(t, err)

	queries := preview.Query()
	queries[0].values[0] = PreviewValue{state: PreviewValuePresent, value: "query-leak"}
	queriesAgain := preview.Query()
	assert.Equal(t, PreviewValueOmitted, queriesAgain[0].Values()[0].State())

	headers := preview.Headers()
	headers[0].values[0] = PreviewValue{state: PreviewValuePresent, value: "header-leak"}
	headersAgain := preview.Headers()
	assert.Equal(t, PreviewValueOmitted, headersAgain[0].Values()[0].State())

	safeURL := preview.URL()
	safeURL.Host = "mutated.example"
	assert.Equal(t, "example.com", preview.URL().Host)
}

func TestRequestPreviewRejectsUnqualifiedAuthWithoutCallingIt(t *testing.T) {
	var validCalls atomic.Int64
	var applyCalls atomic.Int64
	auth := previewCountingAuth{validCalls: &validCalls, applyCalls: &applyCalls}
	client := newTestClient(t)

	builder := client.Get("https://example.com").Auth(auth)
	validCalls.Store(0)
	preview, err := builder.Preview(t.Context())

	assert.Nil(t, preview)
	assert.ErrorIs(t, err, ErrInvalidConfigValue)
	assert.Zero(t, validCalls.Load())
	assert.Zero(t, applyCalls.Load())
}

func TestRequestPreviewAcceptsBuiltInAuthValuesAndPointers(t *testing.T) {
	tests := []struct {
		name string
		auth AuthMethod
	}{
		{name: "basic value", auth: BasicAuth{Username: "user", Password: "password"}},
		{name: "basic pointer", auth: &BasicAuth{Username: "user", Password: "password"}},
		{name: "bearer value", auth: BearerAuth{Token: "token"}},
		{name: "bearer pointer", auth: &BearerAuth{Token: "token"}},
		{name: "custom value", auth: CustomAuth{Header: "Custom value"}},
		{name: "custom pointer", auth: &CustomAuth{Header: "Custom value"}},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			preview, err := newTestClient(t).Get("https://example.com").Auth(test.auth).Preview(t.Context())
			require.NoError(t, err)
			assert.NotNil(t, preview)
		})
	}
}

func TestRequestPreviewRejectsTypedNilBuiltInAuth(t *testing.T) {
	var auth *BasicAuth
	preview, err := newTestClient(t).Get("https://example.com").Auth(auth).Preview(t.Context())

	assert.Nil(t, preview)
	assert.ErrorIs(t, err, ErrInvalidConfigValue)
}

func TestRequestPreviewPreflightErrorsAreSafeAndClassified(t *testing.T) {
	tests := []struct {
		name    string
		builder *RequestBuilder
	}{
		{
			name:    "invalid method",
			builder: newTestClient(t).Request("bad method", "https://user:password@example.com/items?secret=value#fragment"),
		},
		{
			name:    "invalid query escape",
			builder: newTestClient(t).Get("https://user:password@example.com/items?secret=%zz#fragment").Query("other", "value"),
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			preview, err := test.builder.Preview(t.Context())
			assert.Nil(t, preview)
			assert.ErrorIs(t, err, ErrRequestCreationFailed)
			assert.NotContains(t, err.Error(), "user")
			assert.NotContains(t, err.Error(), "password")
			assert.NotContains(t, err.Error(), "secret")
			assert.NotContains(t, err.Error(), "fragment")
		})
	}
}

func TestRequestPreviewCancellationAndNilContext(t *testing.T) {
	client := newTestClient(t)

	canceled, cancel := context.WithCancel(t.Context())
	cancel()
	preview, err := client.Get("https://example.com").Preview(canceled)
	assert.Nil(t, preview)
	assert.ErrorIs(t, err, context.Canceled)
	assert.True(t, IsCanceled(err))
	assert.False(t, IsTimeout(err))

	deadline, deadlineCancel := context.WithDeadline(t.Context(), time.Now().Add(-time.Second))
	defer deadlineCancel()
	preview, err = client.Get("https://example.com").Preview(deadline)
	assert.Nil(t, preview)
	assert.ErrorIs(t, err, context.DeadlineExceeded)
	assert.True(t, IsTimeout(err))
	assert.False(t, IsCanceled(err))

	preview, err = client.Get("https://example.com").Preview(nil) //nolint:staticcheck // verifies nil context handling
	assert.Nil(t, preview)
	assert.ErrorIs(t, err, ErrRequestCreationFailed)
}

func TestRequestPreviewRetainsFluentErrorBeforeProjection(t *testing.T) {
	input := struct {
		Value failingQueryValue `url:"value"`
	}{}
	builder := newTestClient(t).Get("https://example.com").
		QueriesStruct(input).
		Auth(nil)

	preview, err := builder.Preview(t.Context())

	assert.Nil(t, preview)
	assert.Equal(t, "request preview preparation failed", err.Error())
	assert.Nil(t, errors.Unwrap(err))
	assert.NotErrorIs(t, err, assert.AnError)
	assert.NotErrorIs(t, err, ErrInvalidConfigValue)
}

func TestRequestPreviewSanitizesRetainedPreparationErrors(t *testing.T) {
	tests := []struct {
		name   string
		secret string
		cause  *previewPreparationCause
		build  func(*Client, error) *RequestBuilder
		wantIs error
	}{
		{
			name:   "query struct",
			secret: "query-secret",
			cause:  &previewPreparationCause{secret: "query-secret"},
			build: func(client *Client, cause error) *RequestBuilder {
				input := struct {
					Value previewPreparationValue `url:"value"`
				}{Value: previewPreparationValue{cause: cause}}
				return client.Get("https://example.com").QueriesStruct(input)
			},
		},
		{
			name:   "form",
			secret: "form-secret",
			cause:  &previewPreparationCause{secret: "form-secret"},
			build: func(client *Client, cause error) *RequestBuilder {
				input := struct {
					Value previewPreparationValue `url:"value"`
				}{Value: previewPreparationValue{cause: cause}}
				return client.Post("https://example.com").Form(input)
			},
			wantIs: ErrUnsupportedFormFieldsType,
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			preview, err := test.build(newTestClient(t), test.cause).Preview(t.Context())

			assert.Nil(t, preview)
			require.Error(t, err)
			assert.Equal(t, "request preview preparation failed", err.Error())
			assert.NotContains(t, err.Error(), test.secret)
			assert.NotErrorIs(t, err, test.cause)
			assert.Nil(t, errors.Unwrap(err))
			if test.wantIs != nil {
				assert.ErrorIs(t, err, test.wantIs)
			}
			var got *previewPreparationCause
			assert.NotErrorAs(t, err, &got)
		})
	}
}

func TestRequestPreviewDoesNotInspectRetainedPreparationError(t *testing.T) {
	var isCalls atomic.Int64
	var unwrapCalls atomic.Int64
	cause := &previewPreparationAdversarialError{
		isCalls:     &isCalls,
		unwrapCalls: &unwrapCalls,
	}
	input := struct {
		Value previewPreparationValue `url:"value"`
	}{Value: previewPreparationValue{cause: cause}}

	preview, err := newTestClient(t).Get("https://example.com").
		QueriesStruct(input).
		Preview(t.Context())

	assert.Nil(t, preview)
	require.Error(t, err)
	assert.Equal(t, "request preview preparation failed", err.Error())
	assert.Zero(t, isCalls.Load())
	assert.Zero(t, unwrapCalls.Load())
}

func TestRequestPreviewDoesNotInvokeAdversarialRetainedErrorMethods(t *testing.T) {
	inputFor := func(cause error) struct {
		Value previewPreparationValue `url:"value"`
	} {
		return struct {
			Value previewPreparationValue `url:"value"`
		}{Value: previewPreparationValue{cause: cause}}
	}

	t.Run("panic", func(t *testing.T) {
		cause := &previewPreparationAdversarialError{panicOnIs: true, panicOnUnwrap: true}
		builder := newTestClient(t).Get("https://example.com").QueriesStruct(inputFor(cause))

		var preview *RequestPreview
		var err error
		assert.NotPanics(t, func() {
			preview, err = builder.Preview(t.Context())
		})
		assert.Nil(t, preview)
		assert.EqualError(t, err, "request preview preparation failed")
	})

	t.Run("block", func(t *testing.T) {
		release := make(chan struct{})
		var isCalls atomic.Int64
		var unwrapCalls atomic.Int64
		cause := &previewPreparationAdversarialError{
			isCalls:       &isCalls,
			unwrapCalls:   &unwrapCalls,
			blockOnIs:     release,
			blockOnUnwrap: release,
		}
		builder := newTestClient(t).Get("https://example.com").QueriesStruct(inputFor(cause))

		type previewResult struct {
			preview *RequestPreview
			err     error
		}
		result := make(chan previewResult, 1)
		go func() {
			preview, err := builder.Preview(t.Context())
			result <- previewResult{preview: preview, err: err}
		}()

		select {
		case got := <-result:
			assert.Nil(t, got.preview)
			assert.EqualError(t, got.err, "request preview preparation failed")
		case <-time.After(time.Second):
			close(release)
			<-result
			t.Fatal("Preview invoked a blocking retained error method")
		}
		assert.Zero(t, isCalls.Load())
		assert.Zero(t, unwrapCalls.Load())
	})
}

func TestRequestPreviewRedactsRepeatedContentTypeValues(t *testing.T) {
	findHeader := func(headers PreviewHeaders, name string) (PreviewHeader, bool) {
		for _, header := range headers {
			if strings.EqualFold(header.Key(), name) {
				return header, true
			}
		}
		return PreviewHeader{}, false
	}

	t.Run("semantic AddHeader", func(t *testing.T) {
		preview, err := newTestClient(t).Post("https://example.com").
			AddHeader("Content-Type", "application/first").
			AddHeader("Content-Type", "application/second").
			Preview(t.Context())

		require.NoError(t, err)
		assert.Equal(t, "application/first", preview.ContentType())
		header, ok := findHeader(preview.Headers(), "Content-Type")
		require.True(t, ok)
		assert.Equal(t, []PreviewValue{
			{state: PreviewValuePresent, value: "application/first"},
			{state: PreviewValueOmitted},
		}, header.Values())
	})

	t.Run("ordered intent", func(t *testing.T) {
		ordered := HeaderOrder{{Key: "Content-Type", Values: []string{"application/first", "application/second"}}}
		preview, err := newTestClient(t).Post("https://example.com").
			OrderedHeaders(ordered).
			Preview(t.Context())

		require.NoError(t, err)
		assert.Equal(t, "application/first", preview.ContentType())
		header, ok := findHeader(preview.Headers(), "Content-Type")
		require.True(t, ok)
		assert.Equal(t, []PreviewValue{
			{state: PreviewValuePresent, value: "application/first"},
			{state: PreviewValueOmitted},
		}, header.Values())
		orderedHeader, ok := findHeader(preview.OrderedHeaders(), "Content-Type")
		require.True(t, ok)
		assert.Equal(t, []PreviewValue{
			{state: PreviewValuePresent, value: "application/first"},
			{state: PreviewValueOmitted},
		}, orderedHeader.Values())
	})
}

type previewPreparationCause struct {
	secret string
}

func (e *previewPreparationCause) Error() string {
	return "preparation cause contains " + e.secret
}

type previewPreparationAdversarialError struct {
	isCalls       *atomic.Int64
	unwrapCalls   *atomic.Int64
	panicOnIs     bool
	panicOnUnwrap bool
	blockOnIs     <-chan struct{}
	blockOnUnwrap <-chan struct{}
}

func (*previewPreparationAdversarialError) Error() string {
	return "opaque preparation error"
}

func (e *previewPreparationAdversarialError) Is(error) bool {
	if e.isCalls != nil {
		e.isCalls.Add(1)
	}
	if e.panicOnIs {
		panic("adversarial Is called")
	}
	if e.blockOnIs != nil {
		<-e.blockOnIs
	}
	return false
}

func (e *previewPreparationAdversarialError) Unwrap() error {
	if e.unwrapCalls != nil {
		e.unwrapCalls.Add(1)
	}
	if e.panicOnUnwrap {
		panic("adversarial Unwrap called")
	}
	if e.blockOnUnwrap != nil {
		<-e.blockOnUnwrap
	}
	return ErrInvalidConfigValue
}

type previewPreparationValue struct {
	cause error
}

func (v previewPreparationValue) EncodeValues(string, *url.Values) error {
	return v.cause
}

func TestRequestPreviewTypedBodyWithoutPreparationMediaKeepsContentTypeError(t *testing.T) {
	var encoderCalls atomic.Int64
	builder := newTestClient(t,
		WithContentType("application/json"),
		WithJSONEncoder(countingEncoder{calls: &encoderCalls}),
	).
		Post("https://example.com").JSON(struct{}{}).DelHeader("Content-Type")

	preview, err := builder.Preview(t.Context())

	assert.Nil(t, preview)
	assert.ErrorIs(t, err, ErrUnsupportedContentType)
	assert.Zero(t, encoderCalls.Load())
}

func TestRequestPreviewDoesNotEnterDeliveryCollaborators(t *testing.T) {
	var transportCalls atomic.Int64
	var middlewareCalls atomic.Int64
	var jarCalls atomic.Int64
	var retryCalls atomic.Int64
	var backoffCalls atomic.Int64
	var redirectCalls atomic.Int64
	var proxyCalls atomic.Int64
	logger := &mockLogger{}
	jar := &previewCookieJar{calls: &jarCalls}
	proxySelector := func(*http.Request) (*url.URL, error) {
		proxyCalls.Add(1)
		return nil, nil
	}
	transport := &http.Transport{
		DialContext: func(context.Context, string, string) (net.Conn, error) {
			transportCalls.Add(1)
			return nil, errors.New("transport must not run")
		},
	}
	client := newTestClient(t,
		WithTransport(transport),
		WithCookieJar(jar),
		WithLogger(logger),
		WithMiddleware(func(next MiddlewareHandlerFunc) MiddlewareHandlerFunc {
			return func(req *http.Request) (*http.Response, error) {
				middlewareCalls.Add(1)
				return next(req)
			}
		}),
		WithRetry(RetryPolicy{
			Max: 1,
			Backoff: func(int) time.Duration {
				backoffCalls.Add(1)
				return 0
			},
			ShouldRetry: func(*http.Request, *http.Response, error) bool {
				retryCalls.Add(1)
				return true
			},
		}),
		WithRedirectPolicy(&previewRedirectPolicy{calls: &redirectCalls}),
		WithProxySelector(proxySelector),
	)

	preview, err := client.Post("https://example.com").Text("payload").Preview(t.Context())

	require.NoError(t, err)
	assert.NotNil(t, preview)
	assert.Zero(t, transportCalls.Load())
	assert.Zero(t, middlewareCalls.Load())
	assert.Zero(t, jarCalls.Load())
	assert.Zero(t, retryCalls.Load())
	assert.Zero(t, backoffCalls.Load())
	assert.Zero(t, redirectCalls.Load())
	assert.Zero(t, proxyCalls.Load())
	assert.Empty(t, logger.Errors)
	assert.Empty(t, logger.Infos)
}

func TestRequestPreparationDoesNotEnterDeliveryCollaborators(t *testing.T) {
	var transportCalls atomic.Int64
	var middlewareCalls atomic.Int64
	var jarCalls atomic.Int64
	var retryCalls atomic.Int64
	var backoffCalls atomic.Int64
	var redirectCalls atomic.Int64
	var proxyCalls atomic.Int64
	var loggerCalls atomic.Int64

	proxySelector := func(*http.Request) (*url.URL, error) {
		proxyCalls.Add(1)
		return nil, errors.New("proxy selector must not run")
	}
	client := newTestClient(t,
		WithCookieJar(&previewCookieJar{calls: &jarCalls}),
		WithLogger(&requestPreparationCountingLogger{calls: &loggerCalls}),
		WithMiddleware(func(next MiddlewareHandlerFunc) MiddlewareHandlerFunc {
			return func(req *http.Request) (*http.Response, error) {
				middlewareCalls.Add(1)
				return next(req)
			}
		}),
		WithRetry(RetryPolicy{
			Max: 1,
			Backoff: func(int) time.Duration {
				backoffCalls.Add(1)
				return 0
			},
			ShouldRetry: func(*http.Request, *http.Response, error) bool {
				retryCalls.Add(1)
				return true
			},
		}),
		WithRedirectPolicy(&previewRedirectPolicy{calls: &redirectCalls}),
		WithProxySelector(proxySelector),
	)

	transport := client.httpClient.Transport.(*http.Transport)
	client.httpClient.Transport = testRoundTripperFunc(func(req *http.Request) (*http.Response, error) {
		transportCalls.Add(1)
		return transport.RoundTrip(req)
	})
	builder := client.Post("https://example.test").BytesPayload(PublicPayload([]byte("payload")))
	builder.AddMiddleware(func(next MiddlewareHandlerFunc) MiddlewareHandlerFunc {
		return func(req *http.Request) (*http.Response, error) {
			middlewareCalls.Add(1)
			return next(req)
		}
	})

	resetCalls := func() {
		transportCalls.Store(0)
		middlewareCalls.Store(0)
		jarCalls.Store(0)
		retryCalls.Store(0)
		backoffCalls.Store(0)
		redirectCalls.Store(0)
		proxyCalls.Store(0)
		loggerCalls.Store(0)
	}
	assertNoCalls := func() {
		assert.Zero(t, transportCalls.Load())
		assert.Zero(t, middlewareCalls.Load())
		assert.Zero(t, jarCalls.Load())
		assert.Zero(t, retryCalls.Load())
		assert.Zero(t, backoffCalls.Load())
		assert.Zero(t, redirectCalls.Load())
		assert.Zero(t, proxyCalls.Load())
		assert.Zero(t, loggerCalls.Load())
	}

	resetCalls()
	preparation, err := builder.Prepare(t.Context(), PrepareOptions{MaxPreparedBodyBytes: 7})
	require.NoError(t, err)
	require.NotNil(t, preparation)
	assert.Equal(t, PreparedValuePresent, preparation.Body().Data().State())
	assert.Equal(t, []byte("payload"), preparation.Body().Data().Bytes())
	assertNoCalls()

	resetCalls()
	preparation, err = builder.Prepare(t.Context(), PrepareOptions{MaxPreparedBodyBytes: 6})
	assert.Nil(t, preparation)
	assert.ErrorIs(t, err, ErrPreparationBodyTooLarge)
	assertNoCalls()
}

type previewCookieJar struct {
	calls *atomic.Int64
}

func (j *previewCookieJar) SetCookies(*url.URL, []*http.Cookie) {
	j.calls.Add(1)
}

func (j *previewCookieJar) Cookies(*url.URL) []*http.Cookie {
	j.calls.Add(1)
	return nil
}

type previewRedirectPolicy struct {
	calls *atomic.Int64
}

func (p *previewRedirectPolicy) Apply(*http.Request, []*http.Request) error {
	p.calls.Add(1)
	return nil
}

type requestPreparationCountingLogger struct {
	calls *atomic.Int64
}

func (l *requestPreparationCountingLogger) Debugf(string, ...any) { l.calls.Add(1) }
func (l *requestPreparationCountingLogger) Infof(string, ...any)  { l.calls.Add(1) }
func (l *requestPreparationCountingLogger) Warnf(string, ...any)  { l.calls.Add(1) }
func (l *requestPreparationCountingLogger) Errorf(string, ...any) { l.calls.Add(1) }

func TestRequestPreviewLeavesBuilderUsableForIndependentSend(t *testing.T) {
	var received string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		data, err := io.ReadAll(r.Body)
		require.NoError(t, err)
		received = string(data)
		w.WriteHeader(http.StatusNoContent)
	}))
	defer server.Close()

	builder := newTestClient(t).Post(server.URL).Text("payload")
	preview, err := builder.Preview(t.Context())
	require.NoError(t, err)
	assert.Equal(t, PreviewBodyText, preview.Body().Kind())

	response, err := builder.Send(t.Context())
	require.NoError(t, err)
	assert.Equal(t, http.StatusNoContent, response.StatusCode())
	assert.Equal(t, "payload", received)
}

type previewCountingAuth struct {
	validCalls *atomic.Int64
	applyCalls *atomic.Int64
}

func (a previewCountingAuth) Valid() bool {
	a.validCalls.Add(1)
	return true
}

func (a previewCountingAuth) Apply(*http.Request) {
	a.applyCalls.Add(1)
}

func TestSendResolvesBaseURLAndRequestPath(t *testing.T) {
	tests := []struct {
		name        string
		basePath    string
		requestPath string
		configure   func(*RequestBuilder)
		wantURI     string
	}{
		{
			name:        "joins base path and relative request path",
			basePath:    "/api",
			requestPath: "users",
			wantURI:     "/api/users",
		},
		{
			name:        "normalizes slash between base and request path",
			basePath:    "/api/",
			requestPath: "/users",
			wantURI:     "/api/users",
		},
		{
			name:        "preserves escaped path parameters",
			basePath:    "/api",
			requestPath: "/items/{id}",
			configure: func(rb *RequestBuilder) {
				rb.PathParam("id", "a/b")
			},
			wantURI: "/api/items/a%2Fb",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				_, _ = fmt.Fprintln(w, r.URL.RequestURI())
			}))
			defer server.Close()

			client := newTestClient(t, WithBaseURL(server.URL+tt.basePath))
			rb := client.Get(tt.requestPath)
			if tt.configure != nil {
				tt.configure(rb)
			}
			resp, err := rb.Send(t.Context())
			require.NoError(t, err)

			body, err := io.ReadAll(resp.Raw().Body)
			require.NoError(t, err)
			assert.Equal(t, tt.wantURI, strings.TrimSpace(string(body)))
		})
	}
}

func TestSendAbsoluteURLOverridesBaseURL(t *testing.T) {
	var baseCalled atomic.Bool
	base := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		baseCalled.Store(true)
		_, _ = fmt.Fprintln(w, "base")
	}))
	defer base.Close()
	absolute := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = fmt.Fprintln(w, r.URL.RequestURI())
	}))
	defer absolute.Close()

	client := newTestClient(t, WithBaseURL(base.URL+"/api"))
	resp, err := client.Get(absolute.URL + "/direct").Send(t.Context())
	require.NoError(t, err)

	body, err := io.ReadAll(resp.Raw().Body)
	require.NoError(t, err)
	assert.Equal(t, "/direct", strings.TrimSpace(string(body)))
	assert.False(t, baseCalled.Load())
}

func TestSendInvalidResolvedURLDoesNotDispatch(t *testing.T) {
	var called atomic.Bool
	client := newTestClient(t, WithHTTPClient(&http.Client{
		Transport: testRoundTripperFunc(func(*http.Request) (*http.Response, error) {
			called.Store(true)
			return nil, nil
		}),
	}))
	source := newTrackingReadCloser("payload")
	body := NewMultipart().
		Boundary(strings.Repeat("x", 71)).
		File("upload", "payload.txt", source)

	_, err := client.Post("/bad/%zz").Multipart(body).Send(t.Context())
	require.Error(t, err)
	assert.Zero(t, source.readBytes.Load())
	assert.False(t, source.closed.Load())
	assert.False(t, called.Load())
}

func TestSendAbsoluteURLPreservesRawQueryWithoutBuilderValues(t *testing.T) {
	for _, rawQuery := range []string{"q=a;b", "q=%ZZ"} {
		t.Run(rawQuery, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				_, _ = fmt.Fprint(w, r.RequestURI)
			}))
			defer server.Close()

			client := newTestClient(t)
			resp, err := client.Get(server.URL + "/search?" + rawQuery).Send(t.Context())
			require.NoError(t, err)
			body, err := io.ReadAll(resp.Raw().Body)
			require.NoError(t, err)
			assert.Equal(t, "/search?"+rawQuery, string(body))
			assert.Equal(t, rawQuery, resp.URL().RawQuery)
		})
	}
}

func TestSendMalformedRequestQueryDoesNotDispatch(t *testing.T) {
	var called atomic.Bool
	client := newTestClient(t, WithTransport(testRoundTripperFunc(func(*http.Request) (*http.Response, error) {
		called.Store(true)
		return nil, nil
	})))

	_, err := client.Get("https://example.test/path?tenant=acme;marker=secret").
		Query("q", "hello").
		Send(t.Context())

	assert.ErrorIs(t, err, ErrRequestCreationFailed)
	if err != nil {
		assert.NotContains(t, err.Error(), "secret")
	}
	assert.False(t, called.Load())
}

func TestSendURLDiagnosticRedaction(t *testing.T) {
	tests := []struct {
		name string
		send func(*RequestBuilder) error
	}{
		{
			name: "Send",
			send: func(builder *RequestBuilder) error {
				_, err := builder.Send(t.Context())
				return err
			},
		},
		{
			name: "SendStream",
			send: func(builder *RequestBuilder) error {
				_, err := builder.SendStream(t.Context())
				return err
			},
		},
	}

	markers := []string{"path-user-marker", "path-password-marker", "path-query-marker", "path-fragment-marker"}
	requestURL := "https://path-user-marker:path-password-marker@example.com/%zz?token=path-query-marker#path-fragment-marker"

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			var transportCalls atomic.Int64
			client := newTestClient(t, WithTransport(testRoundTripperFunc(func(*http.Request) (*http.Response, error) {
				transportCalls.Add(1)
				return nil, assert.AnError
			})))

			err := test.send(client.Get(requestURL))

			require.Error(t, err)
			var urlErr *url.Error
			require.True(t, errors.As(err, &urlErr))
			var escapeErr url.EscapeError
			assert.True(t, errors.As(err, &escapeErr))
			assert.NotEmpty(t, urlErr.Op)
			for _, marker := range markers {
				assert.NotContains(t, err.Error(), marker)
				assert.NotContains(t, urlErr.URL, marker)
			}
			assert.Zero(t, transportCalls.Load())
		})
	}
}

type testAddress struct {
	Postcode string `url:"postcode"`
	City     string `url:"city"`
}

type testQueryStruct struct {
	Name       string      `url:"name"`
	Occupation string      `url:"occupation,omitempty"`
	Age        int         `url:"age"`
	IsActive   bool        `url:"is_active,int"`
	Tags       []string    `url:"tags,comma"`
	Address    testAddress `url:"addr"`
}

func TestQueryStructWithClient(t *testing.T) {
	// Start a test HTTP server that JSON-encodes and echoes back the query parameters received
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		queryParams := r.URL.Query()
		w.Header().Set("Content-Type", "application/json")

		if err := json.MarshalWrite(w, queryParams); err != nil {
			http.Error(w, "Failed to encode response", http.StatusInternalServerError)
		}
	}))
	defer server.Close()

	// Create an instance of the client, pointing to the test server
	client := newTestClient(t, WithBaseURL(server.URL))

	// Define the struct to be used for query parameters
	exampleStruct := testQueryStruct{
		Name:       "John Doe",
		Occupation: "Developer",
		Age:        30,
		IsActive:   true,
		Tags:       []string{"go", "programming"},
		Address: testAddress{
			Postcode: "1234",
			City:     "GoCity",
		},
	}

	// Send a request to the server using the client and the struct for query parameters
	resp, err := client.Request("GET", "/").QueriesStruct(exampleStruct).Send(context.Background())
	assert.NoError(t, err)

	// Read and verify the response
	var response map[string][]string
	err = resp.DecodeJSON(&response)
	assert.NoError(t, err)

	// Now we can assert the values directly
	assert.Contains(t, response, "name")
	assert.Equal(t, []string{"John Doe"}, response["name"])
	assert.Contains(t, response, "occupation")
	assert.Equal(t, []string{"Developer"}, response["occupation"])
	assert.Contains(t, response, "age")
	assert.Equal(t, []string{"30"}, response["age"])
	assert.Contains(t, response, "is_active")
	assert.Equal(t, []string{"1"}, response["is_active"])
	assert.Contains(t, response, "tags")
	assert.Equal(t, []string{"go,programming"}, response["tags"])
}

type failingQueryValue struct{}

func (failingQueryValue) EncodeValues(string, *url.Values) error {
	return assert.AnError
}

func TestQueriesStructReturnsPreparationErrorWithoutDispatch(t *testing.T) {
	var transportCalls atomic.Int64
	client := newTestClient(t, WithTransport(testRoundTripperFunc(func(*http.Request) (*http.Response, error) {
		transportCalls.Add(1)
		return nil, fmt.Errorf("unexpected transport call")
	})))
	queryInput := struct {
		Value failingQueryValue `url:"value"`
	}{}

	resp, err := client.Get("https://example.com").QueriesStruct(queryInput).Send(t.Context())

	assert.Nil(t, resp)
	assert.ErrorIs(t, err, assert.AnError)
	assert.Zero(t, transportCalls.Load())
}

type countingEncoder struct {
	calls *atomic.Int64
}

func (e countingEncoder) Encode(any) (io.Reader, error) {
	e.calls.Add(1)
	return strings.NewReader("{}"), nil
}

type readErrorEncoder struct{}

func (readErrorEncoder) Encode(any) (io.Reader, error) {
	return failingReader{}, nil
}

type closeObservingReader struct {
	io.Reader
	closes *atomic.Int64
}

func (r closeObservingReader) Close() error {
	r.closes.Add(1)
	return nil
}

type closeObservingEncoder struct {
	closes *atomic.Int64
}

func (e closeObservingEncoder) Encode(any) (io.Reader, error) {
	return closeObservingReader{
		Reader: strings.NewReader("{}"),
		closes: e.closes,
	}, nil
}

type encodeOnlyEncoder struct{}

func (encodeOnlyEncoder) Encode(any) (io.Reader, error) {
	return strings.NewReader(`{"encoded":true}`), nil
}

func TestEncodeOnlyCustomEncoderUsesTypedBodyMediaType(t *testing.T) {
	request := make(chan struct {
		body        string
		contentType string
	}, 1)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		require.NoError(t, err)
		request <- struct {
			body        string
			contentType string
		}{body: string(body), contentType: r.Header.Get("Content-Type")}
		w.WriteHeader(http.StatusNoContent)
	}))
	t.Cleanup(server.Close)

	tests := []struct {
		name        string
		option      Option
		body        func(*RequestBuilder) *RequestBuilder
		contentType string
	}{
		{name: "JSON", option: WithJSONEncoder(encodeOnlyEncoder{}), body: func(b *RequestBuilder) *RequestBuilder { return b.JSON(struct{}{}) }, contentType: "application/json"},
		{name: "XML", option: WithXMLEncoder(encodeOnlyEncoder{}), body: func(b *RequestBuilder) *RequestBuilder { return b.XML(struct{}{}) }, contentType: "application/xml"},
		{name: "YAML", option: WithYAMLEncoder(encodeOnlyEncoder{}), body: func(b *RequestBuilder) *RequestBuilder { return b.YAML(struct{}{}) }, contentType: "application/yaml"},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			client := newTestClient(t, WithBaseURL(server.URL), test.option)
			response, err := test.body(client.Post("/")).Send(t.Context())
			require.NoError(t, err)
			require.Equal(t, http.StatusNoContent, response.StatusCode())
			got := <-request
			assert.Equal(t, `{"encoded":true}`, got.body)
			assert.Equal(t, test.contentType, got.contentType)
		})
	}

	client := newTestClient(t, WithBaseURL(server.URL), WithJSONEncoder(encodeOnlyEncoder{}))
	response, err := client.Post("/").JSON(struct{}{}).ContentType("application/custom").Send(t.Context())
	require.NoError(t, err)
	require.Equal(t, http.StatusNoContent, response.StatusCode())
	got := <-request
	assert.Equal(t, `{"encoded":true}`, got.body)
	assert.Equal(t, "application/custom", got.contentType)
}

func TestCustomEncoderReaderLifecycleIsReadOnly(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		w.WriteHeader(http.StatusNoContent)
	}))
	defer server.Close()

	var closes atomic.Int64
	client := newTestClient(t,
		WithBaseURL(server.URL),
		WithJSONEncoder(closeObservingEncoder{closes: &closes}),
	)

	resp, err := client.Post("/").JSON(struct{}{}).Send(t.Context())

	require.NoError(t, err)
	assert.Equal(t, http.StatusNoContent, resp.StatusCode())
	assert.Zero(t, closes.Load())
}

func TestEncodedBodyReadErrorPreservesCauseWithoutDispatch(t *testing.T) {
	var transportCalls atomic.Int64
	client := newTestClient(t,
		WithJSONEncoder(readErrorEncoder{}),
		WithTransport(testRoundTripperFunc(func(*http.Request) (*http.Response, error) {
			transportCalls.Add(1)
			return nil, fmt.Errorf("unexpected transport call")
		})),
	)

	resp, err := client.Post("https://example.com").JSON(struct{}{}).Send(t.Context())

	assert.Nil(t, resp)
	assert.ErrorIs(t, err, errCodecRead)
	assert.Zero(t, transportCalls.Load())
}

func TestFormReturnsPreparationErrorBeforeBodyEncoding(t *testing.T) {
	var encoderCalls atomic.Int64
	var transportCalls atomic.Int64
	client := newTestClient(t,
		WithJSONEncoder(countingEncoder{calls: &encoderCalls}),
		WithTransport(testRoundTripperFunc(func(*http.Request) (*http.Response, error) {
			transportCalls.Add(1)
			return nil, fmt.Errorf("unexpected transport call")
		})),
	)
	formInput := struct {
		Value failingQueryValue `url:"value"`
	}{}

	resp, err := client.Post("https://example.com").Form(formInput).JSON(struct{}{}).Send(t.Context())

	assert.Nil(t, resp)
	assert.ErrorIs(t, err, assert.AnError)
	assert.Zero(t, encoderCalls.Load())
	assert.Zero(t, transportCalls.Load())
}

func TestFormFieldsReturnsPreparationErrorFromSendStream(t *testing.T) {
	var encoderCalls atomic.Int64
	var transportCalls atomic.Int64
	client := newTestClient(t,
		WithJSONEncoder(countingEncoder{calls: &encoderCalls}),
		WithTransport(testRoundTripperFunc(func(*http.Request) (*http.Response, error) {
			transportCalls.Add(1)
			return nil, fmt.Errorf("unexpected transport call")
		})),
	)
	formInput := struct {
		Value failingQueryValue `url:"value"`
	}{}

	resp, err := client.Post("https://example.com").
		FormFields(formInput).
		JSON(struct{}{}).
		SendStream(t.Context())

	assert.Nil(t, resp)
	assert.ErrorIs(t, err, assert.AnError)
	assert.Zero(t, encoderCalls.Load())
	assert.Zero(t, transportCalls.Load())
}

func TestRequestAuthReturnsPreparationErrorWithoutDispatch(t *testing.T) {
	tests := []struct {
		name string
		auth AuthMethod
	}{
		{name: "nil", auth: nil},
		{name: "typed nil", auth: (*nilAuth)(nil)},
		{name: "empty basic", auth: BasicAuth{}},
		{name: "empty bearer", auth: BearerAuth{}},
		{name: "empty custom", auth: CustomAuth{}},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			var transportCalls atomic.Int64
			client := newTestClient(t, WithTransport(testRoundTripperFunc(func(*http.Request) (*http.Response, error) {
				transportCalls.Add(1)
				return nil, fmt.Errorf("unexpected transport call")
			})))

			resp, err := client.Get("https://example.com").Auth(test.auth).Send(t.Context())

			assert.Nil(t, resp)
			assert.ErrorIs(t, err, ErrInvalidConfigValue)
			assert.Zero(t, transportCalls.Load())
		})
	}
}

func TestRequestMiddlewareReturnsPreparationErrorWithoutDispatch(t *testing.T) {
	var transportCalls atomic.Int64
	client := newTestClient(t, WithTransport(testRoundTripperFunc(func(*http.Request) (*http.Response, error) {
		transportCalls.Add(1)
		return nil, fmt.Errorf("unexpected transport call")
	})))
	source := newTrackingReadCloser("payload")
	builder := client.RequestValue(http.MethodPost, Public("https://example.com")).Reader(source, "text/plain")
	builder.AddMiddleware(nil)
	builder.FormFields(42)
	builder.Reader(source, "text/plain")

	_, previewErr := builder.Preview(t.Context())
	_, prepareErr := builder.Prepare(t.Context(), PrepareOptions{})
	resp, sendErr := builder.Send(t.Context())
	stream, streamErr := builder.SendStream(t.Context())
	assert.Nil(t, resp)
	assert.Nil(t, stream)
	for _, err := range []error{previewErr, prepareErr, sendErr, streamErr} {
		assert.ErrorIs(t, err, ErrInvalidConfigValue)
		assert.NotErrorIs(t, err, ErrUnsupportedFormFieldsType)
		_, delivered := errors.AsType[*DeliveryError](err)
		assert.False(t, delivered)
	}
	assert.Zero(t, source.readBytes.Load())
	assert.False(t, source.closed.Load())
	assert.Zero(t, transportCalls.Load())
}

func TestRequestPreparationErrorKeepsFirstCause(t *testing.T) {
	client := newTestClient(t)
	queryInput := struct {
		Value failingQueryValue `url:"value"`
	}{}
	source := newTrackingReadCloser("payload")
	body := NewMultipart().
		Boundary(strings.Repeat("x", 71)).
		File("upload", "payload.txt", source)
	builder := client.Get("https://example.com").
		QueriesStruct(queryInput).
		Auth(nil).
		Multipart(body)

	resp, err := builder.Send(t.Context())

	assert.Nil(t, resp)
	assert.ErrorIs(t, err, assert.AnError)
	assert.NotErrorIs(t, err, ErrInvalidConfigValue)
	assert.Zero(t, source.readBytes.Load())
	assert.False(t, source.closed.Load())
}

func TestNegativeResponseBodyLimitReturnsPreparationError(t *testing.T) {
	tests := []struct {
		name string
		send func(*RequestBuilder) error
	}{
		{
			name: "Send",
			send: func(builder *RequestBuilder) error {
				_, err := builder.Send(t.Context())
				return err
			},
		},
		{
			name: "SendStream",
			send: func(builder *RequestBuilder) error {
				_, err := builder.SendStream(t.Context())
				return err
			},
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			var encoderCalls atomic.Int64
			var transportCalls atomic.Int64
			client := newTestClient(t,
				WithJSONEncoder(countingEncoder{calls: &encoderCalls}),
				WithTransport(testRoundTripperFunc(func(*http.Request) (*http.Response, error) {
					transportCalls.Add(1)
					return nil, fmt.Errorf("unexpected transport call")
				})),
			)
			builder := client.Post("https://example.test/").
				MaxResponseBodyBytes(-1).
				JSON(struct{}{})

			err := test.send(builder)

			assert.ErrorIs(t, err, ErrInvalidConfigValue)
			assert.Zero(t, encoderCalls.Load())
			assert.Zero(t, transportCalls.Load())
		})
	}
}

func TestNegativeRequestDeliveryPolicyReturnsPreparationError(t *testing.T) {
	tests := []struct {
		name       string
		configure  func(*RequestBuilder) *RequestBuilder
		wantCause  string
		otherCause string
	}{
		{
			name: "timeout stays first",
			configure: func(builder *RequestBuilder) *RequestBuilder {
				return builder.Timeout(-time.Second).Retry(RetryPolicy{Max: -1})
			},
			wantCause:  "Timeout",
			otherCause: "Retry.Max",
		},
		{
			name: "retry stays first",
			configure: func(builder *RequestBuilder) *RequestBuilder {
				return builder.Retry(RetryPolicy{Max: -1}).Timeout(-time.Second)
			},
			wantCause:  "Retry.Max",
			otherCause: "Timeout",
		},
	}
	terminals := []struct {
		name string
		send func(*RequestBuilder) error
	}{
		{
			name: "Send",
			send: func(builder *RequestBuilder) error {
				_, err := builder.Send(t.Context())
				return err
			},
		},
		{
			name: "SendStream",
			send: func(builder *RequestBuilder) error {
				_, err := builder.SendStream(t.Context())
				return err
			},
		},
	}

	for _, test := range tests {
		for _, terminal := range terminals {
			t.Run(test.name+"/"+terminal.name, func(t *testing.T) {
				var encoderCalls atomic.Int64
				var transportCalls atomic.Int64
				client := newTestClient(t,
					WithJSONEncoder(countingEncoder{calls: &encoderCalls}),
					WithTransport(testRoundTripperFunc(func(*http.Request) (*http.Response, error) {
						transportCalls.Add(1)
						return nil, fmt.Errorf("unexpected transport call")
					})),
				)
				builder := test.configure(client.Post("https://example.test/")).JSON(struct{}{})

				err := terminal.send(builder)

				assert.ErrorIs(t, err, ErrInvalidConfigValue)
				assert.ErrorContains(t, err, test.wantCause)
				assert.NotContains(t, err.Error(), test.otherCause)
				assert.Zero(t, encoderCalls.Load())
				assert.Zero(t, transportCalls.Load())
			})
		}
	}
}

func TestInvalidResolvedMethodFailsBeforeOpeningMultipart(t *testing.T) {
	var transportCalls atomic.Int64
	client := newTestClient(t, WithTransport(testRoundTripperFunc(func(*http.Request) (*http.Response, error) {
		transportCalls.Add(1)
		return nil, fmt.Errorf("unexpected transport call")
	})))
	source := newTrackingReadCloser("payload")
	body := NewMultipart().
		Boundary(strings.Repeat("x", 71)).
		File("upload", "payload.txt", source)

	resp, err := client.Request("bad method", "https://example.com").
		Multipart(body).
		Send(t.Context())

	assert.Nil(t, resp)
	assert.ErrorIs(t, err, ErrRequestCreationFailed)
	assert.Zero(t, source.readBytes.Load())
	assert.False(t, source.closed.Load())
	assert.Zero(t, transportCalls.Load())
}

func TestNilRequestContextFailsBeforeOpeningMultipart(t *testing.T) {
	var transportCalls atomic.Int64
	client := newTestClient(t, WithTransport(testRoundTripperFunc(func(*http.Request) (*http.Response, error) {
		transportCalls.Add(1)
		return nil, fmt.Errorf("unexpected transport call")
	})))
	source := newTrackingReadCloser("payload")
	body := NewMultipart().
		Boundary(strings.Repeat("x", 71)).
		File("upload", "payload.txt", source)

	resp, err := client.Post("https://example.com").Multipart(body).Send(nil) //nolint:staticcheck // verifies nil context rejection

	assert.Nil(t, resp)
	assert.ErrorIs(t, err, ErrRequestCreationFailed)
	assert.Zero(t, source.readBytes.Load())
	assert.False(t, source.closed.Load())
	assert.Zero(t, transportCalls.Load())
}

func TestMultipartProducerExitsWhenTransportRejectsRequest(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		client := newTestClient(t, WithTransport(testRoundTripperFunc(func(req *http.Request) (*http.Response, error) {
			_ = req.Body.Close()
			return nil, assert.AnError
		})))
		body := NewMultipart().Field("name", "value")

		resp, err := client.Post("https://example.com").Multipart(body).Send(t.Context())

		assert.Nil(t, resp)
		assert.ErrorIs(t, err, assert.AnError)
	})
}

type gatedReader struct {
	ready  <-chan struct{}
	reader io.Reader
}

func (r gatedReader) Read(p []byte) (int, error) {
	<-r.ready
	return r.reader.Read(p)
}

type multipartLifecycleReader struct {
	entered      chan struct{}
	release      <-chan struct{}
	data         []byte
	err          error
	once         sync.Once
	active       atomic.Int32
	closes       atomic.Int32
	reads        atomic.Int32
	writeToCalls atomic.Int32
}

func waitMultipartLifecycleSignal(t testing.TB, signal <-chan struct{}, timeout time.Duration, message string) {
	t.Helper()
	select {
	case <-signal:
	case <-time.After(timeout):
		t.Fatal(message)
	}
}

func (r *multipartLifecycleReader) Read(p []byte) (int, error) {
	r.reads.Add(1)
	r.active.Add(1)
	defer r.active.Add(-1)
	r.once.Do(func() { close(r.entered) })
	<-r.release
	if r.err != nil {
		return copy(p, r.data), r.err
	}
	return 0, io.EOF
}

func (r *multipartLifecycleReader) Close() error {
	r.closes.Add(1)
	return nil
}

func (r *multipartLifecycleReader) WriteTo(w io.Writer) (int64, error) {
	r.writeToCalls.Add(1)
	return io.Copy(w, struct{ io.Reader }{r})
}

func TestMultipartLifecycleSendQuiescesSource(t *testing.T) {
	lateSourceErr := errors.New("late multipart source failure")
	closedPipeSourceErr := &multipartLifecycleSourceError{cause: io.ErrClosedPipe}
	for _, test := range []struct {
		name       string
		sourceErr  error
		sourceData []byte
	}{
		{name: "response remains available"},
		{name: "late source error is returned", sourceErr: lateSourceErr},
		{name: "positive read and closed pipe error are preserved", sourceErr: closedPipeSourceErr, sourceData: []byte("partial")},
	} {
		t.Run(test.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				entered := make(chan struct{})
				release := make(chan struct{})
				released := false
				defer func() {
					if !released {
						close(release)
					}
				}()
				source := &multipartLifecycleReader{entered: entered, release: release, err: test.sourceErr, data: test.sourceData}
				var requestBody io.ReadCloser
				client := newTestClient(t, WithTransport(testRoundTripperFunc(func(req *http.Request) (*http.Response, error) {
					requestBody = req.Body
					consumeDone := make(chan struct{})
					go func() {
						_, _ = io.Copy(io.Discard, req.Body)
						close(consumeDone)
					}()
					select {
					case <-entered:
					case <-time.After(2 * time.Second):
						_ = req.Body.Close()
						<-consumeDone
						return nil, errors.New("multipart source read did not start")
					}
					_ = req.Body.Close()
					<-consumeDone
					return &http.Response{
						Status:     "413 Request Entity Too Large",
						StatusCode: http.StatusRequestEntityTooLarge,
						Header:     http.Header{},
						Body:       io.NopCloser(strings.NewReader("rejected")),
						Request:    req,
					}, nil
				})))
				type result struct {
					response *Response
					err      error
				}
				resultCh := make(chan result, 1)
				go func() {
					response, err := client.Post("https://example.com").
						Multipart(NewMultipart().File("upload", "payload.txt", source)).
						Send(t.Context())
					resultCh <- result{response: response, err: err}
				}()

				waitMultipartLifecycleSignal(t, entered, time.Second, "multipart source read did not start")
				synctest.Wait()
				returnedBeforeRelease := false
				var sendResult result
				select {
				case sendResult = <-resultCh:
					returnedBeforeRelease = true
				default:
				}

				close(release)
				released = true
				if !returnedBeforeRelease {
					select {
					case sendResult = <-resultCh:
					case <-time.After(time.Second):
						t.Fatal("Send did not return after releasing the multipart source")
					}
				}

				if test.sourceErr == nil {
					require.NoError(t, sendResult.err)
					require.NotNil(t, sendResult.response)
					assert.Equal(t, http.StatusRequestEntityTooLarge, sendResult.response.StatusCode())
				} else {
					assert.Nil(t, sendResult.response)
					assert.ErrorIs(t, sendResult.err, test.sourceErr)
					if errors.Is(test.sourceErr, io.ErrClosedPipe) {
						assert.ErrorIs(t, sendResult.err, io.ErrClosedPipe)
					}
				}
				readsAtReturn := source.reads.Load()
				_, readErr := io.Copy(io.Discard, requestBody)
				assert.ErrorIs(t, readErr, io.ErrClosedPipe)
				assert.Equal(t, readsAtReturn, source.reads.Load(), "reading a completed request body must not access the borrowed source again")
				assert.False(t, returnedBeforeRelease, "Send returned while a multipart source Read was active")
				assert.Zero(t, source.active.Load())
				assert.Zero(t, source.closes.Load(), "the borrowed source must remain caller-owned")
				assert.Zero(t, source.writeToCalls.Load(), "multipart copy must not bypass source-read control through WriterTo")
			})
		})
	}
}

func TestMultipartLifecyclePreservesProducerError(t *testing.T) {
	release := make(chan struct{})
	close(release)
	source := &multipartLifecycleReader{entered: make(chan struct{}), release: release}
	client := newTestClient(t, WithTransport(testRoundTripperFunc(func(req *http.Request) (*http.Response, error) {
		_ = req.Body.Close()
		return &http.Response{
			Status:     "200 OK",
			StatusCode: http.StatusOK,
			Header:     http.Header{},
			Body:       http.NoBody,
			Request:    req,
		}, nil
	})))

	response, err := client.Post("https://example.com").
		Multipart(NewMultipart().Part(FilePart{Filename: "payload.txt", Body: source})).
		Send(t.Context())

	assert.Nil(t, response)
	assert.ErrorIs(t, err, ErrInvalidConfigValue)
	assert.Zero(t, source.reads.Load(), "invalid part metadata must fail before reading its borrowed source")
}

func TestMultipartLifecycleSendStopsBeforeClosingResponse(t *testing.T) {
	responseReadErr := errors.New("response read failed")
	for _, test := range []struct {
		name              string
		responseReadErr   error
		responseCloseErr  error
		contentLength     int64
		maxResponseBytes  int64
		wantResponseError error
	}{
		{name: "response EOF", contentLength: -1, responseCloseErr: errors.New("buffered response close failed")},
		{name: "response read error", responseReadErr: responseReadErr, contentLength: -1, wantResponseError: responseReadErr},
		{name: "response exceeds limit", contentLength: 2, maxResponseBytes: 1, wantResponseError: ErrResponseBodyTooLarge},
	} {
		t.Run(test.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				entered := make(chan struct{})
				release := make(chan struct{})
				released := false
				defer func() {
					if !released {
						close(release)
					}
				}()
				source := &multipartLifecycleReader{entered: entered, release: release}
				responseClosed := make(chan error, 1)
				requestBodyClosed := make(chan struct{})
				client := newTestClient(t, WithTransport(testRoundTripperFunc(func(req *http.Request) (*http.Response, error) {
					bodyReadDone := make(chan struct{})
					go func() {
						_, _ = io.Copy(io.Discard, req.Body)
						close(bodyReadDone)
					}()
					go func() {
						<-req.Context().Done()
						_ = req.Body.Close()
						close(requestBodyClosed)
					}()
					select {
					case <-entered:
					case <-time.After(time.Second):
						_ = req.Body.Close()
						return nil, errors.New("multipart source read did not start")
					}
					return &http.Response{
						Status:        "200 OK",
						StatusCode:    http.StatusOK,
						Header:        http.Header{},
						ContentLength: test.contentLength,
						Body: &multipartLifecycleResponseBody{
							readDone: bodyReadDone,
							closed:   responseClosed,
							err:      test.responseReadErr,
							closeErr: test.responseCloseErr,
						},
						Request: req,
					}, nil
				})))
				resultCh := make(chan error, 1)
				go func() {
					builder := client.Post("https://example.com").
						Timeout(time.Hour).
						Multipart(NewMultipart().File("upload", "payload.txt", source))
					if test.maxResponseBytes > 0 {
						builder.MaxResponseBodyBytes(test.maxResponseBytes)
					}
					_, err := builder.Send(t.Context())
					resultCh <- err
				}()

				waitMultipartLifecycleSignal(t, entered, time.Second, "multipart source read did not start")
				synctest.Wait()
				var responseCloseErr error
				closedBeforeSourceRelease := false
				select {
				case responseCloseErr = <-responseClosed:
					closedBeforeSourceRelease = true
				default:
				}
				assert.True(t, closedBeforeSourceRelease, "buffered response Close must finish before the blocked source is released")
				assert.ErrorIs(t, responseCloseErr, test.responseCloseErr)
				select {
				case err := <-resultCh:
					t.Fatalf("Send returned while the multipart source Read was active: %v", err)
				default:
				}

				close(release)
				released = true
				select {
				case err := <-resultCh:
					if test.wantResponseError == nil {
						assert.NoError(t, err)
					} else {
						assert.ErrorIs(t, err, test.wantResponseError)
					}
				case <-time.After(time.Second):
					t.Fatal("Send did not return after releasing the multipart source")
				}
				if !closedBeforeSourceRelease {
					select {
					case <-responseClosed:
					case <-time.After(time.Second):
						t.Fatal("Send did not finish closing the buffered response")
					}
				}
				waitMultipartLifecycleSignal(t, requestBodyClosed, time.Second, "transport did not close the request body")
				assert.Zero(t, source.active.Load())
			})
		})
	}
}

func TestMultipartLifecycleStopsBeforeRetryDrain(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		entered := make(chan struct{})
		release := make(chan struct{})
		released := false
		defer func() {
			if !released {
				close(release)
			}
		}()
		source := &multipartLifecycleReader{entered: entered, release: release}
		secondAttempt := make(chan struct{}, 1)
		var attempts atomic.Int32
		client := newTestClient(t,
			WithRetry(RetryPolicy{Max: 1, Backoff: ConstantBackoffStrategy(0)}),
			WithMiddleware(func(next MiddlewareHandlerFunc) MiddlewareHandlerFunc {
				return func(req *http.Request) (*http.Response, error) {
					req.GetBody = func() (io.ReadCloser, error) {
						return io.NopCloser(strings.NewReader("replayed")), nil
					}
					return next(req)
				}
			}),
			WithTransport(testRoundTripperFunc(func(req *http.Request) (*http.Response, error) {
				if attempts.Add(1) == 1 {
					requestBody := req.Body
					bodyReadDone := make(chan struct{})
					go func() {
						_, _ = io.Copy(io.Discard, requestBody)
						close(bodyReadDone)
					}()
					go func() {
						<-bodyReadDone
						_ = requestBody.Close()
					}()
					select {
					case <-entered:
					case <-time.After(time.Second):
						_ = req.Body.Close()
						return nil, errors.New("multipart source read did not start")
					}
					return &http.Response{
						Status:     "503 Service Unavailable",
						StatusCode: http.StatusServiceUnavailable,
						Header:     http.Header{},
						Body:       &multipartLifecycleResponseBody{readDone: bodyReadDone, closed: make(chan error, 1)},
						Request:    req,
					}, nil
				}
				secondAttempt <- struct{}{}
				_, err := io.Copy(io.Discard, req.Body)
				_ = req.Body.Close()
				if err != nil {
					return nil, err
				}
				return &http.Response{
					Status:     "200 OK",
					StatusCode: http.StatusOK,
					Header:     http.Header{},
					Body:       io.NopCloser(strings.NewReader("ok")),
					Request:    req,
				}, nil
			})),
		)
		resultCh := make(chan error, 1)
		go func() {
			_, err := client.Post("https://example.com").
				Multipart(NewMultipart().File("upload", "payload.txt", source)).
				Send(t.Context())
			resultCh <- err
		}()

		waitMultipartLifecycleSignal(t, entered, time.Second, "multipart source read did not start")
		synctest.Wait()
		reachedRetryBeforeRelease := false
		select {
		case <-secondAttempt:
			reachedRetryBeforeRelease = true
		default:
		}
		close(release)
		released = true
		select {
		case err := <-resultCh:
			assert.NoError(t, err)
		case <-time.After(time.Second):
			t.Fatal("retried Send did not finish after releasing the source")
		}
		assert.True(t, reachedRetryBeforeRelease, "retry response drain must not wait for the borrowed source")
		assert.Equal(t, int32(2), attempts.Load())
		assert.Zero(t, source.active.Load())
		assert.Zero(t, source.closes.Load())
	})
}

type multipartLifecycleResponseBody struct {
	readDone <-chan struct{}
	closed   chan<- error
	err      error
	closeErr error
}

func (b *multipartLifecycleResponseBody) Read([]byte) (int, error) {
	if b.err != nil {
		return 0, b.err
	}
	return 0, io.EOF
}

func (b *multipartLifecycleResponseBody) Close() error {
	<-b.readDone
	b.closed <- b.closeErr
	return b.closeErr
}

type multipartLifecycleSourceError struct {
	cause error
}

func (e *multipartLifecycleSourceError) Error() string {
	return "multipart source failed: " + e.cause.Error()
}

func (e *multipartLifecycleSourceError) Unwrap() error {
	return e.cause
}

func TestMultipartLifecycleSendStreamFailureQuiescesSource(t *testing.T) {
	deliveryErr := errors.New("delivery failed")
	sourceErr := errors.New("late multipart source failure")
	for _, test := range []struct {
		name            string
		partialResponse bool
	}{
		{name: "transport error"},
		{name: "partial response", partialResponse: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				entered := make(chan struct{})
				release := make(chan struct{})
				released := false
				defer func() {
					if !released {
						close(release)
					}
				}()
				source := &multipartLifecycleReader{entered: entered, release: release, err: sourceErr}
				consumerDone := make(chan struct{})
				startConsumer := func(req *http.Request) {
					go func() {
						_, _ = io.Copy(io.Discard, req.Body)
						close(consumerDone)
					}()
				}
				responseClosed := make(chan struct{}, 1)
				var client *Client
				if test.partialResponse {
					client = newTestClient(t, WithMiddleware(func(MiddlewareHandlerFunc) MiddlewareHandlerFunc {
						return func(req *http.Request) (*http.Response, error) {
							startConsumer(req)
							select {
							case <-entered:
							case <-time.After(2 * time.Second):
								return nil, errors.New("multipart source read did not start")
							}
							return &http.Response{
								Status:     "502 Bad Gateway",
								StatusCode: http.StatusBadGateway,
								Header:     http.Header{},
								Body:       &closeSignalBody{ReadCloser: io.NopCloser(strings.NewReader("partial")), closed: responseClosed},
								Request:    req,
							}, deliveryErr
						}
					}))
				} else {
					client = newTestClient(t, WithTransport(testRoundTripperFunc(func(req *http.Request) (*http.Response, error) {
						startConsumer(req)
						select {
						case <-entered:
						case <-time.After(2 * time.Second):
							_ = req.Body.Close()
							<-consumerDone
							return nil, errors.New("multipart source read did not start")
						}
						_ = req.Body.Close()
						<-consumerDone
						return nil, deliveryErr
					})))
				}

				type result struct {
					response *StreamResponse
					err      error
				}
				resultCh := make(chan result, 1)
				go func() {
					response, err := client.Post("https://example.com").
						Multipart(NewMultipart().File("upload", "payload.txt", source)).
						SendStream(t.Context())
					resultCh <- result{response: response, err: err}
				}()

				waitMultipartLifecycleSignal(t, entered, time.Second, "multipart source read did not start")
				synctest.Wait()
				returnedBeforeRelease := false
				var sendResult result
				select {
				case sendResult = <-resultCh:
					returnedBeforeRelease = true
				default:
				}

				close(release)
				released = true
				if !returnedBeforeRelease {
					select {
					case sendResult = <-resultCh:
					case <-time.After(time.Second):
						t.Fatal("SendStream did not return after releasing the multipart source")
					}
				}
				waitMultipartLifecycleSignal(t, consumerDone, time.Second, "request body consumer did not stop")

				assert.False(t, returnedBeforeRelease, "SendStream returned while a multipart source Read was active")
				assert.ErrorIs(t, sendResult.err, deliveryErr)
				assert.ErrorIs(t, sendResult.err, sourceErr)
				assert.Zero(t, source.active.Load())
				assert.Zero(t, source.closes.Load(), "the borrowed source must remain caller-owned")
				assert.Zero(t, source.writeToCalls.Load(), "multipart copy must not bypass source-read control through WriterTo")
				assert.Nil(t, sendResult.response)
				detail, ok := errors.AsType[*DeliveryError](sendResult.err)
				require.True(t, ok)
				if test.partialResponse {
					assert.Equal(t, http.StatusBadGateway, detail.StatusCode)
					assert.Zero(t, detail.Attempts)
					select {
					case <-responseClosed:
					default:
						t.Fatal("partial response body was not closed")
					}
				} else {
					assert.Zero(t, detail.StatusCode)
					assert.Equal(t, 1, detail.Attempts)
				}
			})
		})
	}
}

func TestMultipartLifecycleTimeouts(t *testing.T) {
	requestBodyNotStopped := errors.New("request body did not stop when its context ended")
	timeouts := []struct {
		name         string
		parentCancel bool
		builder      time.Duration
		client       time.Duration
		wantErr      error
	}{
		{name: "parent cancellation", parentCancel: true, wantErr: context.Canceled},
		{name: "builder timeout", builder: 50 * time.Millisecond, wantErr: context.DeadlineExceeded},
		{name: "client timeout", client: 50 * time.Millisecond, wantErr: context.DeadlineExceeded},
	}
	for _, timeout := range timeouts {
		for _, sendStream := range []bool{false, true} {
			name := "Send"
			if sendStream {
				name = "SendStream"
			}
			t.Run(timeout.name+"/"+name, func(t *testing.T) {
				synctest.Test(t, func(t *testing.T) {
					entered := make(chan struct{})
					release := make(chan struct{})
					released := false
					defer func() {
						if !released {
							close(release)
						}
					}()
					source := &multipartLifecycleReader{entered: entered, release: release}
					contextEnded := make(chan struct{})
					transport := testRoundTripperFunc(func(req *http.Request) (*http.Response, error) {
						bodyErr := make(chan error, 1)
						go func() {
							_, err := io.Copy(io.Discard, req.Body)
							bodyErr <- err
						}()
						select {
						case <-req.Context().Done():
							close(contextEnded)
						case <-time.After(2 * time.Second):
							_ = req.Body.Close()
							<-bodyErr
							return nil, errors.New("request context did not end")
						}
						select {
						case err := <-bodyErr:
							_ = req.Body.Close()
							if !errors.Is(err, io.ErrClosedPipe) {
								return nil, errors.Join(req.Context().Err(), requestBodyNotStopped)
							}
							return nil, req.Context().Err()
						case <-time.After(time.Second):
							_ = req.Body.Close()
							<-bodyErr
							return nil, errors.Join(req.Context().Err(), requestBodyNotStopped)
						}
					})

					var options []Option
					if timeout.client > 0 {
						options = append(options, WithTimeout(timeout.client))
					}
					client := newTestClient(t, append(options, WithTransport(transport))...)
					ctx, cancel := context.WithCancel(t.Context())
					defer cancel()
					builder := client.Post("https://example.com").
						Multipart(NewMultipart().File("upload", "payload.txt", source))
					if timeout.builder > 0 {
						builder.Timeout(timeout.builder)
					}
					resultCh := make(chan error, 1)
					go func() {
						if sendStream {
							_, err := builder.SendStream(ctx)
							resultCh <- err
							return
						}
						_, err := builder.Send(ctx)
						resultCh <- err
					}()

					waitMultipartLifecycleSignal(t, entered, time.Second, "multipart source read did not start")
					if timeout.parentCancel {
						cancel()
					}
					waitMultipartLifecycleSignal(t, contextEnded, time.Second, "request context did not end")
					synctest.Wait()
					returnedBeforeRelease := false
					var sendErr error
					select {
					case sendErr = <-resultCh:
						returnedBeforeRelease = true
					default:
					}

					close(release)
					released = true
					if !returnedBeforeRelease {
						select {
						case sendErr = <-resultCh:
						case <-time.After(time.Second):
							t.Fatal("delivery did not return after releasing the multipart source")
						}
					}
					assert.False(t, returnedBeforeRelease, "delivery returned while a multipart source Read was active")
					assert.ErrorIs(t, sendErr, timeout.wantErr)
					assert.False(t, errors.Is(sendErr, requestBodyNotStopped))
					assert.Equal(t, timeout.parentCancel, IsCanceled(sendErr))
					assert.Equal(t, !timeout.parentCancel, IsTimeout(sendErr))
					assert.Zero(t, source.active.Load())
					assert.Zero(t, source.closes.Load())
					assert.Zero(t, source.writeToCalls.Load())
				})
			})
		}
	}
}

func newMultipartLifecycleHTTPServer(t *testing.T, http2 bool, handler http.HandlerFunc) (*httptest.Server, *Client) {
	t.Helper()
	if http2 {
		server := httptest.NewUnstartedServer(handler)
		server.EnableHTTP2 = true
		server.StartTLS()
		t.Cleanup(server.Close)
		return server, newTestClient(t, WithHTTPClient(server.Client()))
	}
	server := httptest.NewServer(handler)
	t.Cleanup(server.Close)
	return server, newTestClient(t)
}

func TestMultipartLifecycleHTTPProtocols(t *testing.T) {
	protocols := []struct {
		name      string
		http2     bool
		wantProto string
	}{
		{name: "http1", wantProto: "HTTP/1.1"},
		{name: "http2", http2: true, wantProto: "HTTP/2.0"},
	}
	for _, protocol := range protocols {
		t.Run(protocol.name+"/early_response", func(t *testing.T) {
			responseSent := make(chan struct{})
			serverProto := make(chan string, 1)
			server, client := newMultipartLifecycleHTTPServer(t, protocol.http2, func(w http.ResponseWriter, r *http.Request) {
				serverProto <- r.Proto
				_ = http.NewResponseController(w).EnableFullDuplex()
				w.Header().Set("Content-Length", "8")
				w.WriteHeader(http.StatusRequestEntityTooLarge)
				_, _ = io.WriteString(w, "rejected")
				w.(http.Flusher).Flush()
				close(responseSent)
			})
			entered := make(chan struct{})
			release := make(chan struct{})
			released := false
			defer func() {
				if !released {
					close(release)
				}
			}()
			source := &multipartLifecycleReader{entered: entered, release: release}
			type result struct {
				response *Response
				err      error
			}
			resultCh := make(chan result, 1)
			go func() {
				response, err := client.Post(server.URL).
					Multipart(NewMultipart().File("upload", "payload.txt", source)).
					Send(t.Context())
				resultCh <- result{response: response, err: err}
			}()
			waitMultipartLifecycleSignal(t, entered, 5*time.Second, "multipart source read did not start")
			select {
			case <-responseSent:
			case <-time.After(5 * time.Second):
				t.Fatal("server did not send the early response")
			}
			var sendResult result
			returnedBeforeRelease := false
			select {
			case sendResult = <-resultCh:
				returnedBeforeRelease = true
			case <-time.After(100 * time.Millisecond):
			}
			close(release)
			released = true
			if !returnedBeforeRelease {
				select {
				case sendResult = <-resultCh:
				case <-time.After(5 * time.Second):
					t.Fatal("Send did not return after releasing the multipart source")
				}
			}
			assert.False(t, returnedBeforeRelease, "Send returned before the blocked multipart source exited")
			assert.Equal(t, protocol.wantProto, <-serverProto)
			require.NoError(t, sendResult.err)
			require.NotNil(t, sendResult.response)
			assert.Equal(t, http.StatusRequestEntityTooLarge, sendResult.response.StatusCode())
			assert.Zero(t, source.active.Load())
			assert.Zero(t, source.closes.Load())
		})

		t.Run(protocol.name+"/cancel", func(t *testing.T) {
			requestStarted := make(chan struct{})
			serverBodyDone := make(chan struct{})
			serverProto := make(chan string, 1)
			server, client := newMultipartLifecycleHTTPServer(t, protocol.http2, func(w http.ResponseWriter, r *http.Request) {
				serverProto <- r.Proto
				_ = http.NewResponseController(w).EnableFullDuplex()
				close(requestStarted)
				_, _ = io.Copy(io.Discard, r.Body)
				close(serverBodyDone)
			})
			entered := make(chan struct{})
			release := make(chan struct{})
			released := false
			defer func() {
				if !released {
					close(release)
				}
			}()
			source := &multipartLifecycleReader{entered: entered, release: release}
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			type result struct {
				response *Response
				err      error
			}
			resultCh := make(chan result, 1)
			go func() {
				response, err := client.Post(server.URL).
					Multipart(NewMultipart().File("upload", "payload.txt", source)).
					Send(ctx)
				resultCh <- result{response: response, err: err}
			}()
			waitMultipartLifecycleSignal(t, entered, 5*time.Second, "multipart source read did not start")
			select {
			case <-requestStarted:
			case <-time.After(5 * time.Second):
				t.Fatal("server did not receive the request")
			}
			cancel()
			var sendResult result
			returnedBeforeRelease := false
			select {
			case sendResult = <-resultCh:
				returnedBeforeRelease = true
			case <-time.After(100 * time.Millisecond):
			}
			close(release)
			released = true
			if !returnedBeforeRelease {
				select {
				case sendResult = <-resultCh:
				case <-time.After(5 * time.Second):
					t.Fatal("Send did not return after releasing the multipart source")
				}
			}
			select {
			case <-serverBodyDone:
			case <-time.After(5 * time.Second):
				t.Fatal("server did not finish reading the canceled request")
			}
			assert.Equal(t, protocol.wantProto, <-serverProto)
			assert.False(t, returnedBeforeRelease, "Send returned before the blocked multipart source exited")
			assert.Nil(t, sendResult.response)
			assert.ErrorIs(t, sendResult.err, context.Canceled)
			assert.Zero(t, source.active.Load())
			assert.Zero(t, source.closes.Load())
		})

		t.Run(protocol.name+"/full_duplex", func(t *testing.T) {
			serverProto := make(chan string, 1)
			server, client := newMultipartLifecycleHTTPServer(t, protocol.http2, func(w http.ResponseWriter, r *http.Request) {
				serverProto <- r.Proto
				_ = http.NewResponseController(w).EnableFullDuplex()
				_, _ = io.WriteString(w, "A")
				w.(http.Flusher).Flush()
				_, _ = io.Copy(io.Discard, r.Body)
				_, _ = io.WriteString(w, "B")
			})
			entered := make(chan struct{})
			release := make(chan struct{})
			released := false
			defer func() {
				if !released {
					close(release)
				}
			}()
			source := &multipartLifecycleReader{entered: entered, release: release}
			type result struct {
				response *StreamResponse
				err      error
			}
			resultCh := make(chan result, 1)
			go func() {
				response, err := client.Post(server.URL).
					Timeout(10 * time.Second).
					Multipart(NewMultipart().File("upload", "payload.txt", source)).
					SendStream(t.Context())
				resultCh <- result{response: response, err: err}
			}()
			waitMultipartLifecycleSignal(t, entered, 5*time.Second, "multipart source read did not start")
			var streamResult result
			select {
			case streamResult = <-resultCh:
			case <-time.After(5 * time.Second):
				t.Fatal("SendStream did not return the early response")
			}
			require.NoError(t, streamResult.err)
			require.NotNil(t, streamResult.response)
			assert.Equal(t, protocol.wantProto, streamResult.response.Raw().Proto)
			first := make([]byte, 1)
			_, err := io.ReadFull(streamResult.response, first)
			require.NoError(t, err)
			assert.Equal(t, "A", string(first))
			assert.Equal(t, int32(1), source.active.Load(), "the first response segment must not stop upload")
			close(release)
			released = true
			responseTail, err := io.ReadAll(streamResult.response)
			require.NoError(t, err)
			assert.Equal(t, "B", string(responseTail))
			assert.Equal(t, protocol.wantProto, <-serverProto)
			assert.NoError(t, streamResult.response.Close())
			assert.Zero(t, source.active.Load())
		})
	}
}

func TestMultipartStreamsAfterTransportStarts(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ready := make(chan struct{})
		var requestBody []byte
		client := newTestClient(t, WithTransport(testRoundTripperFunc(func(req *http.Request) (*http.Response, error) {
			close(ready)
			var err error
			requestBody, err = io.ReadAll(req.Body)
			if err != nil {
				return nil, err
			}
			return &http.Response{
				Status:     "200 OK",
				StatusCode: http.StatusOK,
				Header:     http.Header{},
				Body:       http.NoBody,
				Request:    req,
			}, nil
		})))
		body := NewMultipart().File("upload", "payload.txt", gatedReader{
			ready:  ready,
			reader: strings.NewReader("payload"),
		})

		resp, err := client.Post("https://example.com").Multipart(body).Send(t.Context())

		require.NoError(t, err)
		assert.Equal(t, http.StatusOK, resp.StatusCode())
		assert.Contains(t, string(requestBody), "payload")
	})
}

func TestMultipartProducerExitsAfterRequestCancellation(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		started := make(chan struct{})
		client := newTestClient(t, WithTransport(testRoundTripperFunc(func(req *http.Request) (*http.Response, error) {
			close(started)
			<-req.Context().Done()
			_ = req.Body.Close()
			return nil, req.Context().Err()
		})))
		ctx, cancel := context.WithCancel(t.Context())
		result := make(chan error)

		go func() {
			_, err := client.Post("https://example.com").
				Multipart(NewMultipart().Field("name", "value")).
				Send(ctx)
			result <- err
		}()

		<-started
		cancel()
		assert.ErrorIs(t, <-result, context.Canceled)
	})
}

func TestHeaderManipulationMethods(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, "application/json", r.Header.Get("Content-Type"))
		assert.Equal(t, "Bearer token", r.Header.Get("Authorization"))
		assert.Empty(t, r.Header.Get("X-Removed-Header"))

		_, _ = fmt.Fprintln(w, "Headers received")
	}))
	defer server.Close()

	rq := newTestClient(t, WithBaseURL(server.URL)).Get("/test-headers")
	rq.Headers(http.Header{"Content-Type": []string{"application/json"}})
	rq.AddHeader("Authorization", "Bearer token")
	rq.Header("X-Modified-Header", "NewValue")
	rq.AddHeader("X-Removed-Header", "OldValue")
	rq.DelHeader("X-Removed-Header")

	resp, err := rq.Send(context.Background())
	assert.NoError(t, err)

	responseBody, err := io.ReadAll(resp.Raw().Body)
	assert.NoError(t, err)
	assert.Contains(t, string(responseBody), "Headers received")
}

func TestUserAgentMethod(t *testing.T) {
	// Start a test HTTP server that checks received User-Agent header
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Check User-Agent header
		assert.Equal(t, "MyCustomUserAgent", r.Header.Get("User-Agent"))

		_, _ = fmt.Fprintln(w, "User-Agent received")
	}))
	defer server.Close()

	// Create an instance of the client, pointing to the test server
	client := newTestClient(t, WithBaseURL(server.URL))
	rq := client.Get("/test-user-agent")

	// Set the User-Agent header using the UserAgent method
	rq.UserAgent("MyCustomUserAgent")

	// Send the request
	resp, err := rq.Send(context.Background())
	assert.NoError(t, err)

	// Read and verify the response
	responseBody, err := io.ReadAll(resp.Raw().Body)
	assert.NoError(t, err)
	assert.Contains(t, string(responseBody), "User-Agent received")
}

func TestContentTypeMethod(t *testing.T) {
	// Start a test HTTP server that checks received Content-Type header
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Check Content-Type header
		assert.Equal(t, "application/json", r.Header.Get("Content-Type"))

		_, _ = fmt.Fprintln(w, "Content-Type received")
	}))
	defer server.Close()

	// Create an instance of the client, pointing to the test server
	client := newTestClient(t, WithBaseURL(server.URL))
	rq := client.Get("/test-content-type")

	// Set the Content-Type header using the ContentType method
	rq.ContentType("application/json")

	// Send the request
	resp, err := rq.Send(context.Background())
	assert.NoError(t, err)

	// Read and verify the response
	responseBody, err := io.ReadAll(resp.Raw().Body)
	assert.NoError(t, err)
	assert.Contains(t, string(responseBody), "Content-Type received")
}

func TestAcceptMethod(t *testing.T) {
	// Start a test HTTP server that checks received Accept header
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Check Accept header
		assert.Equal(t, "application/xml", r.Header.Get("Accept"))

		_, _ = fmt.Fprintln(w, "Accept received")
	}))
	defer server.Close()

	// Create an instance of the client, pointing to the test server
	client := newTestClient(t, WithBaseURL(server.URL))
	rq := client.Get("/test-accept")

	// Set the Accept header using the Accept method
	rq.Accept("application/xml")

	// Send the request
	resp, err := rq.Send(context.Background())
	assert.NoError(t, err)

	// Read and verify the response
	responseBody, err := io.ReadAll(resp.Raw().Body)
	assert.NoError(t, err)
	assert.Contains(t, string(responseBody), "Accept received")
}

func TestRefererMethod(t *testing.T) {
	// Start a test HTTP server that checks received Referer header
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Check Referer header
		assert.Equal(t, "https://example.com", r.Header.Get("Referer"))

		_, _ = fmt.Fprintln(w, "Referer received")
	}))
	defer server.Close()

	// Create an instance of the client, pointing to the test server
	client := newTestClient(t, WithBaseURL(server.URL))
	rq := client.Get("/test-referer")

	// Set the Referer header
	rq.Referer("https://example.com")

	// Send the request
	resp, err := rq.Send(context.Background())
	assert.NoError(t, err)

	// Read and verify the response
	responseBody, err := io.ReadAll(resp.Raw().Body)
	assert.NoError(t, err)
	assert.Contains(t, string(responseBody), "Referer received")
}

func TestCookieManipulationMethods(t *testing.T) {
	// Start a test HTTP server that checks received cookies
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Check cookies
		cookie1, err1 := r.Cookie("SessionID")
		assert.NoError(t, err1)
		assert.Equal(t, "12345", cookie1.Value)

		cookie2, err2 := r.Cookie("AuthToken")
		assert.NoError(t, err2)
		assert.Equal(t, "abcdef", cookie2.Value)

		// Ensure the deleted cookie is not present
		_, err3 := r.Cookie("DeletedCookie")
		assert.Error(t, err3) // We expect an error because the cookie should not be present

		_, _ = fmt.Fprintln(w, "Cookies received")
	}))
	defer server.Close()

	// Create an instance of the client, pointing to the test server
	rq := newTestClient(t, WithBaseURL(server.URL)).Get("/test-cookies")
	// Using SetCookies to set multiple cookies at once
	rq.Cookies(map[string]string{
		"SessionID":     "12345",
		"AuthToken":     "abcdef",
		"DeletedCookie": "should-be-deleted",
	})
	// Demonstrate individual cookie manipulation
	rq.Cookie("SingleCookie", "single-value")
	// Removing a previously set cookie
	rq.DelCookie("DeletedCookie")

	// Send the request
	resp, err := rq.Send(context.Background())
	assert.NoError(t, err)

	// Read and verify the response
	responseBody, err := io.ReadAll(resp.Raw().Body)
	assert.NoError(t, err)
	assert.Contains(t, string(responseBody), "Cookies received")
}

func TestPathParameterMethods(t *testing.T) {
	// Start a test HTTP server that checks the received path for correctness
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Check if the path is as expected
		expectedPath := "/users/johnDoe/posts/123"
		if r.URL.Path != expectedPath {
			t.Errorf("expected path %s, got %s", expectedPath, r.URL.Path)
		}
		_, _ = fmt.Fprintln(w, "Path parameters received correctly")
	}))
	defer server.Close()

	// Create an instance of the client, pointing to the test server
	client := newTestClient(t, WithBaseURL(server.URL))
	rq := client.Get("/users/{userId}/posts/{postId}")

	// Using PathParams to set multiple path params at once
	rq.PathParams(map[string]string{
		"postId": "123",
	})

	// Demonstrate individual path parameter manipulation
	rq.PathParam("userId", "johnDoe").PathParam("hello", "world")
	rq.DelPathParam("hello")

	// Send the request
	resp, err := rq.Send(context.Background())
	assert.NoError(t, err)

	// Read and verify the response
	responseBody, err := io.ReadAll(resp.Raw().Body)
	assert.NoError(t, err)
	assert.Contains(t, string(responseBody), "Path parameters received correctly")
}

func TestDelPathParamBeforeAnyParamsIsNoOp(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, "/items/{id}", r.URL.Path)
		w.WriteHeader(http.StatusNoContent)
	}))
	defer server.Close()

	client := newTestClient(t, WithBaseURL(server.URL))
	resp, err := client.Get("/items/{id}").DelPathParam("id").Send(t.Context())
	require.NoError(t, err)
	assert.Equal(t, http.StatusNoContent, resp.StatusCode())
}

func startEchoServer() *httptest.Server {
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		bodyBytes, _ := io.ReadAll(r.Body)
		w.Header().Set("Content-Type", "application/json")
		response := map[string]string{
			"body":        string(bodyBytes),
			"contentType": r.Header.Get("Content-Type"),
		}
		if err := json.MarshalWrite(w, response); err != nil {
			http.Error(w, "Failed to encode response", http.StatusInternalServerError)
		}
	}))
}

func TestFormFields(t *testing.T) {
	server := startEchoServer() // Starts a mock HTTP server that echoes back received requests
	defer server.Close()

	client := newTestClient(t, WithBaseURL(server.URL))

	// Example form data using a map
	formData := map[string]string{
		"name": "Jane Doe",
		"age":  "32",
	}

	resp, err := client.Post("/").
		FormFields(formData). // Using FormFields to set form data
		Send(context.Background())
	assert.NoError(t, err, "Request should not fail")

	var response map[string]string
	err = resp.Decode(&response)
	assert.NoError(t, err, "Response should be parsed without error")

	// Validates that the form data was correctly encoded and sent in the request body
	expectedEncodedFormData := url.Values{"name": {"Jane Doe"}, "age": {"32"}}.Encode()

	assert.Equal(t, expectedEncodedFormData, response["body"], "The body content should match the encoded form data")
	assert.Equal(t, "application/x-www-form-urlencoded", response["contentType"], "The content type should be application/x-www-form-urlencoded")
}

func TestFormField(t *testing.T) {
	server := startEchoServer() // Simulated HTTP server
	defer server.Close()

	client := newTestClient(t, WithBaseURL(server.URL))

	resp, err := client.Post("/").
		FormField("name", "John Doe"). // Adding a single form field
		Send(context.Background())
	assert.NoError(t, err, "No error expected on sending request")

	var response map[string]string
	err = resp.Decode(&response)
	assert.NoError(t, err, "Parsing response should not error")

	// Validate that the single form field was correctly encoded and sent
	expectedEncodedFormData := "name=John+Doe"
	assert.Equal(t, expectedEncodedFormData, response["body"], "The body content should match the single form field")
}

func TestBodySelectionFormFieldReplacesJSONAndRemainsAdditive(t *testing.T) {
	server := startEchoServer()
	defer server.Close()

	client := newTestClient(t, WithBaseURL(server.URL))

	resp, err := client.Post("/").
		JSON(map[string]string{"source": "json"}).
		FormField("source", "form").
		FormField("source", "second").
		Send(t.Context())
	require.NoError(t, err)

	var response map[string]string
	require.NoError(t, resp.Decode(&response))
	assert.Equal(t, "source=form&source=second", response["body"])
	assert.Equal(t, "application/x-www-form-urlencoded", response["contentType"])
}

func TestDelFormField(t *testing.T) {
	server := startEchoServer() // Setup mock server
	defer server.Close()

	client := newTestClient(t, WithBaseURL(server.URL))

	// Set initial form fields
	initialFormData := map[string]string{
		"name": "Jane Doe",
		"age":  "32",
	}

	// Delete the "age" field before sending
	resp, err := client.Post("/").
		FormFields(initialFormData).
		DelFormField("age"). // Removing an existing form field
		Send(context.Background())
	assert.NoError(t, err, "Expect no error on request send")

	var response map[string]string
	err = resp.Decode(&response)
	assert.NoError(t, err, "Expect no error on response parse")

	// Validates that the "age" field was correctly removed
	expectedEncodedFormData := "name=Jane+Doe"
	assert.Equal(t, expectedEncodedFormData, response["body"], "The body should match after deleting a field")
}

func TestFormBody(t *testing.T) {
	server := startEchoServer()
	defer server.Close()

	client := newTestClient(t, WithBaseURL(server.URL))

	// Example body data
	bodyData := url.Values{"key": []string{"value"}}
	encodedData := bodyData.Encode()

	resp, err := client.Post("/").
		Form(bodyData).
		Send(context.Background())

	assert.NoError(t, err)

	var response map[string]string
	err = resp.Decode(&response)
	assert.NoError(t, err)

	// Asserts
	assert.Equal(t, encodedData, response["body"], "The body content should match.")
	assert.Equal(t, "application/x-www-form-urlencoded", response["contentType"], "The content type should be set correctly.")
}

func TestJSON(t *testing.T) {
	server := startEchoServer()
	defer server.Close()

	client := newTestClient(t, WithBaseURL(server.URL))

	// Example JSON data
	jsonData := map[string]any{"name": "John Doe", "age": 30}
	jsonDataStr, _ := json.Marshal(jsonData)

	resp, err := client.Post("/").
		JSON(jsonData).
		Send(context.Background())
	assert.NoError(t, err)

	var response map[string]string
	err = resp.Decode(&response)
	assert.NoError(t, err)

	// Asserts
	assert.JSONEq(t, string(jsonDataStr), response["body"], "The body content should match.")
	assert.Equal(t, "application/json", response["contentType"], "The content type should be set to application/json.")
}

func TestBodySelectionJSONReplacesForm(t *testing.T) {
	server := startEchoServer()
	defer server.Close()

	client := newTestClient(t, WithBaseURL(server.URL))
	payload := map[string]string{"source": "json"}

	resp, err := client.Post("/").
		Form(url.Values{"source": {"form"}}).
		JSON(payload).
		Send(t.Context())
	require.NoError(t, err)

	var response map[string]string
	require.NoError(t, resp.Decode(&response))
	assert.JSONEq(t, `{"source":"json"}`, response["body"])
	assert.Equal(t, "application/json", response["contentType"])
}

func TestBodySelectionJSONNilEncodesNull(t *testing.T) {
	server := startEchoServer()
	defer server.Close()

	client := newTestClient(t, WithBaseURL(server.URL))

	resp, err := client.Post("/").JSON(nil).Send(t.Context())
	require.NoError(t, err)

	var response map[string]string
	require.NoError(t, resp.Decode(&response))
	assert.JSONEq(t, "null", response["body"])
	assert.Equal(t, "application/json", response["contentType"])
}

func TestBodySelectionEmptyFormReplacesJSON(t *testing.T) {
	server := startEchoServer()
	defer server.Close()

	client := newTestClient(t, WithBaseURL(server.URL))

	resp, err := client.Post("/").
		JSON(map[string]string{"source": "json"}).
		Form(nil).
		Send(t.Context())
	require.NoError(t, err)

	var response map[string]string
	require.NoError(t, resp.Decode(&response))
	assert.Empty(t, response["body"])
	assert.Equal(t, "application/x-www-form-urlencoded", response["contentType"])
}

func TestBodySelectionNilMultipartReturnsPreparationError(t *testing.T) {
	var transportCalls atomic.Int64
	client := newTestClient(t, WithTransport(testRoundTripperFunc(func(*http.Request) (*http.Response, error) {
		transportCalls.Add(1)
		return nil, fmt.Errorf("unexpected transport call")
	})))

	resp, err := client.Post("https://example.com").
		JSON(map[string]string{"source": "json"}).
		Multipart(nil).
		Send(t.Context())

	assert.Nil(t, resp)
	assert.ErrorIs(t, err, ErrInvalidConfigValue)
	assert.Zero(t, transportCalls.Load())
}

func TestXML(t *testing.T) {
	server := startEchoServer()
	defer server.Close()

	client := newTestClient(t, WithBaseURL(server.URL))

	// Example XML data
	xmlData := struct {
		XMLName xml.Name `xml:"Person"`
		Name    string   `xml:"Name"`
		Age     int      `xml:"Age"`
	}{Name: "Jane Doe", Age: 32}
	xmlDataStr, _ := xml.Marshal(xmlData)

	resp, err := client.Post("/").
		XML(xmlData).
		Send(context.Background())
	assert.NoError(t, err)

	var response map[string]string
	err = resp.Decode(&response)
	assert.NoError(t, err)

	// Asserts
	assert.Equal(t, string(xmlDataStr), strings.TrimSpace(response["body"]), "The body content should match.")
	assert.Equal(t, "application/xml", response["contentType"], "The content type should be set to application/xml.")
}

func TestFormWithURLValues(t *testing.T) {
	server := startEchoServer()
	defer server.Close()

	client := newTestClient(t, WithBaseURL(server.URL))

	// Example form data
	formData := url.Values{
		"name": []string{"Jane Doe"},
		"age":  []string{"32"},
	}

	resp, err := client.Post("/").
		Form(formData).
		Send(context.Background())
	assert.NoError(t, err)

	var response map[string]string
	err = resp.Decode(&response)
	assert.NoError(t, err)

	// Asserts
	assert.Equal(t, formData.Encode(), response["body"], "The body content should match.")
	assert.Equal(t, "application/x-www-form-urlencoded", response["contentType"], "The content type should be set correctly.")
}

func TestDelQuery(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = fmt.Fprint(w, r.URL.RawQuery)
	}))
	defer server.Close()

	client := newTestClient(t, WithBaseURL(server.URL))
	resp, err := client.Get("/").
		Query("keep", "1").
		Query("drop", "2").
		DelQuery("drop").
		Send(context.Background())
	assert.NoError(t, err)
	assert.Equal(t, "keep=1", resp.String())
}

func TestRequestTimeout(t *testing.T) {
	t.Parallel()

	release := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		<-release
		w.WriteHeader(http.StatusOK)
	}))
	defer server.Close()
	defer close(release)

	client := newTestClient(t, WithBaseURL(server.URL))
	_, err := client.Get("/").Timeout(50 * time.Millisecond).Send(context.Background())
	require.Error(t, err)
	assert.True(t, IsTimeout(err))
}

func TestFormFieldsWithStruct(t *testing.T) {
	server := startEchoServer()
	defer server.Close()

	client := newTestClient(t, WithBaseURL(server.URL))
	formData := struct {
		Name string `url:"name"`
		Age  int    `url:"age"`
	}{
		Name: "Jane Doe",
		Age:  32,
	}

	resp, err := client.Post("/").FormFields(formData).Send(context.Background())
	assert.NoError(t, err)

	var response map[string]string
	err = resp.Decode(&response)
	assert.NoError(t, err)
	assert.Equal(t, url.Values{"name": {"Jane Doe"}, "age": {"32"}}.Encode(), response["body"])
	assert.Equal(t, "application/x-www-form-urlencoded", response["contentType"])
}

func TestText(t *testing.T) {
	server := startEchoServer()
	defer server.Close()

	client := newTestClient(t, WithBaseURL(server.URL))

	// Example text data
	textData := "This is a plain text body."

	resp, err := client.Post("/").
		Text(textData).
		Send(context.Background())
	assert.NoError(t, err)

	var response map[string]string
	err = resp.Decode(&response)
	assert.NoError(t, err)

	// Asserts
	assert.Equal(t, textData, response["body"], "The body content should match.")
	assert.Equal(t, "text/plain", response["contentType"], "The content type should be set to text/plain.")
}

func TestBytes(t *testing.T) {
	server := startEchoServer()
	defer server.Close()

	client := newTestClient(t, WithBaseURL(server.URL))

	// Example raw data
	rawData := []byte("This is raw byte data.")

	resp, err := client.Post("/").
		Bytes(rawData).
		ContentType("application/octet-stream"). // Explicitly set content type
		Send(context.Background())
	assert.NoError(t, err)

	var response map[string]string
	err = resp.Decode(&response)
	assert.NoError(t, err)

	// Asserts
	assert.Equal(t, string(rawData), response["body"], "The body content should match.")
	assert.Equal(t, "application/octet-stream", response["contentType"], "The content type should be set to application/octet-stream.")
}

func TestBytesPreservesBytesWithJSONContentType(t *testing.T) {
	server := startEchoServer()
	defer server.Close()

	client := newTestClient(t, WithBaseURL(server.URL))
	rawData := []byte(`{"event":"created","ok":true}`)

	resp, err := client.Post("/").
		Bytes(rawData).
		ContentType("application/json").
		Send(t.Context())
	require.NoError(t, err)

	var response map[string]string
	err = resp.Decode(&response)
	require.NoError(t, err)

	assert.Equal(t, string(rawData), response["body"])
	assert.Equal(t, "application/json", response["contentType"])
}

func TestBodySelectionBytesRemovesReplacedBodyContentType(t *testing.T) {
	server := startEchoServer()
	defer server.Close()

	client := newTestClient(t, WithBaseURL(server.URL))

	resp, err := client.Post("/").
		JSON(map[string]string{"source": "json"}).
		Bytes([]byte("raw")).
		Send(t.Context())
	require.NoError(t, err)

	var response map[string]string
	require.NoError(t, resp.Decode(&response))
	assert.Equal(t, "raw", response["body"])
	assert.Empty(t, response["contentType"])
}

func TestBodySelectionBytesReplacesForm(t *testing.T) {
	server := startEchoServer()
	defer server.Close()

	client := newTestClient(t, WithBaseURL(server.URL))

	resp, err := client.Post("/").
		Form(url.Values{"source": {"form"}}).
		Bytes([]byte("raw")).
		Send(t.Context())
	require.NoError(t, err)

	var response map[string]string
	require.NoError(t, resp.Decode(&response))
	assert.Equal(t, "raw", response["body"])
	assert.Empty(t, response["contentType"])
}

func TestBodySelectionBytesPreservesExplicitContentType(t *testing.T) {
	server := startEchoServer()
	defer server.Close()

	client := newTestClient(t, WithBaseURL(server.URL))

	resp, err := client.Post("/").
		JSON(map[string]string{"source": "json"}).
		ContentType("application/custom").
		Bytes([]byte("raw")).
		Send(t.Context())
	require.NoError(t, err)

	var response map[string]string
	require.NoError(t, resp.Decode(&response))
	assert.Equal(t, "raw", response["body"])
	assert.Equal(t, "application/custom", response["contentType"])
}

func TestReader(t *testing.T) {
	server := startEchoServer()
	defer server.Close()

	client := newTestClient(t, WithBaseURL(server.URL))

	readerData := "This is data from an io.Reader."

	resp, err := client.Post("/").
		Reader(strings.NewReader(readerData), "text/plain").
		Send(context.Background())
	assert.NoError(t, err)

	var response map[string]string
	err = resp.Decode(&response)
	assert.NoError(t, err)

	assert.Equal(t, readerData, response["body"])
	assert.Equal(t, "text/plain", response["contentType"])
}

type countingReader struct {
	reader io.Reader
	reads  *atomic.Int64
}

type trackingSizedReadCloser struct {
	*bytes.Reader
	seekErr  error
	closeErr error
	extra    int64
	closes   atomic.Int32
}

func (r *trackingSizedReadCloser) Seek(offset int64, whence int) (int64, error) {
	if r.seekErr != nil {
		return 0, r.seekErr
	}
	return r.Reader.Seek(offset, whence)
}

func (r *trackingSizedReadCloser) Size() int64 {
	return r.Reader.Size() + r.extra
}

func (r *trackingSizedReadCloser) Close() error {
	r.closes.Add(1)
	return r.closeErr
}

func (r countingReader) Read(p []byte) (int, error) {
	r.reads.Add(1)
	return r.reader.Read(p)
}

func TestBodySelectionReaderReplacesMultipartWithoutReadingIt(t *testing.T) {
	server := startEchoServer()
	defer server.Close()

	var replacedReads atomic.Int64
	replaced := NewMultipart().File("upload", "old.txt", countingReader{
		reader: strings.NewReader("old"),
		reads:  &replacedReads,
	})
	client := newTestClient(t, WithBaseURL(server.URL))

	resp, err := client.Post("/").
		Multipart(replaced).
		Reader(strings.NewReader("reader"), "text/plain").
		Send(t.Context())
	require.NoError(t, err)

	var response map[string]string
	require.NoError(t, resp.Decode(&response))
	assert.Equal(t, "reader", response["body"])
	assert.Equal(t, "text/plain", response["contentType"])
	assert.Zero(t, replacedReads.Load())
}

func TestReaderOctetStream(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		assert.Equal(t, "application/octet-stream", r.Header.Get("Content-Type"))
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(body)
	}))
	defer server.Close()

	client := newTestClient(t, WithBaseURL(server.URL))

	data := []byte{0x00, 0x01, 0x02, 0xFF}

	resp, err := client.Post("/").
		Reader(bytes.NewReader(data), "application/octet-stream").
		Send(context.Background())
	assert.NoError(t, err)

	assert.Equal(t, data, resp.Bytes())
}

func TestReaderSourceClosesAtTransportBoundary(t *testing.T) {
	source := &trackingSizedReadCloser{Reader: bytes.NewReader([]byte("payload"))}
	var closedAtDispatch atomic.Bool
	client := newTestClient(t, WithTransport(testRoundTripperFunc(func(req *http.Request) (*http.Response, error) {
		closedAtDispatch.Store(source.closes.Load() > 0)
		body, err := io.ReadAll(req.Body)
		if err != nil {
			return nil, err
		}
		if err := req.Body.Close(); err != nil {
			return nil, err
		}
		return &http.Response{
			Status:     "200 OK",
			StatusCode: http.StatusOK,
			Header:     http.Header{},
			Body:       io.NopCloser(bytes.NewReader(body)),
			Request:    req,
		}, nil
	})))

	resp, err := client.Post("https://example.com").Reader(source, "text/plain").Send(t.Context())

	require.NoError(t, err)
	assert.Equal(t, "payload", resp.String())
	assert.False(t, closedAtDispatch.Load())
	assert.EqualValues(t, 1, source.closes.Load())
}

func TestReaderSnapshotFailureClosesSource(t *testing.T) {
	seekErr := errors.New("private-seek")
	closeErr := errors.New("private-close")
	for _, test := range []struct {
		name    string
		seekErr error
		offset  int64
		extra   int64
		wantErr error
	}{
		{name: "seek", seekErr: seekErr, wantErr: seekErr},
		{name: "past end", offset: 8, wantErr: ErrRequestBodyReadIncomplete},
		{name: "short read", extra: 1, wantErr: ErrRequestBodyReadIncomplete},
	} {
		for _, mode := range []string{"Send", "SendStream"} {
			t.Run(test.name+"/"+mode, func(t *testing.T) {
				source := &trackingSizedReadCloser{
					Reader: bytes.NewReader([]byte("payload")), seekErr: test.seekErr, extra: test.extra, closeErr: closeErr,
				}
				_, err := source.Reader.Seek(test.offset, io.SeekStart)
				require.NoError(t, err)
				logger := &mockLogger{}
				calls := 0
				client := newTestClient(t, WithLogger(logger), WithTransport(testRoundTripperFunc(func(*http.Request) (*http.Response, error) {
					calls++
					return nil, assert.AnError
				})))
				builder := client.Post("https://example.test").Reader(source, "text/plain")
				err = requireSendFailure(t, builder, mode)
				assert.ErrorIs(t, err, test.wantErr)
				assert.ErrorIs(t, err, closeErr)
				_, delivered := errors.AsType[*DeliveryError](err)
				assert.False(t, delivered)
				assertRedactedCauses(t, err, "private-")
				assert.NotContains(t, fmt.Sprint(logger.Errors), "private-")
				assert.EqualValues(t, 1, source.closes.Load())
				assert.Zero(t, calls)
			})
		}
	}
}

func TestReaderBeforeSnapshotLeavesSourceUntouched(t *testing.T) {
	source := &trackingSizedReadCloser{Reader: bytes.NewReader([]byte("payload")), seekErr: assert.AnError}
	client := newTestClient(t, WithTransport(testRoundTripperFunc(func(req *http.Request) (*http.Response, error) {
		assert.Equal(t, http.NoBody, req.Body)
		return &http.Response{StatusCode: http.StatusNoContent, Body: http.NoBody}, nil
	})))
	_, err := client.Post("https://example.test/%zz").Reader(source, "").Send(t.Context())
	assert.ErrorIs(t, err, ErrRequestCreationFailed)
	stream, err := client.Post("https://example.test/").SizedReader(source, "", 0).SendStream(t.Context())
	require.NoError(t, err)
	require.NoError(t, stream.Close())
	assert.Zero(t, source.closes.Load())
}

func TestReaderPreservesCurrentOffset(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(w, r.Body)
	}))
	defer server.Close()

	source := bytes.NewReader([]byte("prefixpayload"))
	_, err := source.Seek(int64(len("prefix")), io.SeekStart)
	require.NoError(t, err)
	client := newTestClient(t, WithBaseURL(server.URL))

	resp, err := client.Post("/").Reader(source, "text/plain").Send(t.Context())

	require.NoError(t, err)
	assert.Equal(t, "payload", resp.String())
}

func TestDefaultRetryOn408And429(t *testing.T) {
	t.Run("408", func(t *testing.T) {
		var requestCount atomic.Int32
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			count := requestCount.Add(1)
			if count == 1 {
				w.WriteHeader(http.StatusRequestTimeout)
				return
			}
			w.WriteHeader(http.StatusOK)
		}))
		defer server.Close()

		client := newTestClient(t,
			WithBaseURL(server.URL),
			WithRetry(RetryPolicy{Max: 1, Backoff: ConstantBackoffStrategy(0)}),
		)
		_, err := client.Get("/").Send(context.Background())
		assert.NoError(t, err)
		assert.Equal(t, int32(2), requestCount.Load())
	})

	t.Run("429", func(t *testing.T) {
		var requestCount atomic.Int32
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			count := requestCount.Add(1)
			if count == 1 {
				w.WriteHeader(http.StatusTooManyRequests)
				return
			}
			w.WriteHeader(http.StatusOK)
		}))
		defer server.Close()

		client := newTestClient(t,
			WithBaseURL(server.URL),
			WithRetry(RetryPolicy{Max: 1, Backoff: ConstantBackoffStrategy(0)}),
		)
		_, err := client.Get("/").Send(context.Background())
		assert.NoError(t, err)
		assert.Equal(t, int32(2), requestCount.Load())
	})
}

func TestRetryAfterHeader(t *testing.T) {
	var requestCount atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		count := requestCount.Add(1)
		if count == 1 {
			w.Header().Set("Retry-After", "0")
			w.WriteHeader(http.StatusTooManyRequests)
			return
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer server.Close()

	client := newTestClient(t,
		WithBaseURL(server.URL),
		WithRetry(RetryPolicy{Max: 1, Backoff: ConstantBackoffStrategy(5 * time.Second)}),
	)
	_, err := client.Get("/").Send(context.Background())
	assert.NoError(t, err)
	assert.Equal(t, int32(2), requestCount.Load())
}

func TestRequestMaxRetriesZeroOverridesClientDefault(t *testing.T) {
	var requestCount atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requestCount.Add(1)
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer server.Close()

	client := newTestClient(t,
		WithBaseURL(server.URL),
		WithRetry(RetryPolicy{Max: 2, Backoff: ConstantBackoffStrategy(0)}),
	)
	resp, err := client.Get("/").NoRetry().Send(context.Background())
	require.NoError(t, err)
	assert.Equal(t, http.StatusInternalServerError, resp.StatusCode())
	assert.Equal(t, int32(1), requestCount.Load())
	assert.Equal(t, 1, resp.Attempts())
}

func TestRetryReplaysJSON(t *testing.T) {
	var requestCount atomic.Int32
	var bodies []string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		bodies = append(bodies, string(body))

		if requestCount.Add(1) == 1 {
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer server.Close()

	client := newTestClient(t,
		WithBaseURL(server.URL),
		WithRetry(RetryPolicy{Max: 1, Backoff: ConstantBackoffStrategy(0)}),
	)
	resp, err := client.Post("/").JSON(map[string]string{"message": "hello"}).Send(context.Background())
	require.NoError(t, err)
	assert.Equal(t, http.StatusOK, resp.StatusCode())
	assert.Equal(t, int32(2), requestCount.Load())
	require.Len(t, bodies, 2)
	assert.Equal(t, bodies[0], bodies[1])
	assert.Equal(t, 2, resp.Attempts())
}

func TestRetryReplaysFormAndBytes(t *testing.T) {
	tests := []struct {
		name  string
		build func(*Client) *RequestBuilder
	}{
		{
			name: "form",
			build: func(client *Client) *RequestBuilder {
				return client.Post("/").Form(url.Values{"message": {"hello"}})
			},
		},
		{
			name: "bytes",
			build: func(client *Client) *RequestBuilder {
				return client.Post("/").Bytes([]byte("hello"))
			},
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			var bodies []string
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				body, err := io.ReadAll(r.Body)
				require.NoError(t, err)
				bodies = append(bodies, string(body))
				if len(bodies) == 1 {
					w.WriteHeader(http.StatusInternalServerError)
					return
				}
				w.WriteHeader(http.StatusOK)
			}))
			defer server.Close()

			client := newTestClient(t,
				WithBaseURL(server.URL),
				WithRetry(RetryPolicy{Max: 1, Backoff: ConstantBackoffStrategy(0)}),
			)
			resp, err := test.build(client).Send(t.Context())

			require.NoError(t, err)
			assert.Equal(t, http.StatusOK, resp.StatusCode())
			require.Len(t, bodies, 2)
			assert.Equal(t, bodies[0], bodies[1])
		})
	}
}

func TestRetryRejectsNonReplayableBody(t *testing.T) {
	var requestCount atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, err := io.ReadAll(r.Body)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		requestCount.Add(1)
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer server.Close()

	client := newTestClient(t,
		WithBaseURL(server.URL),
		WithRetry(RetryPolicy{Max: 1, Backoff: ConstantBackoffStrategy(0)}),
	)
	body := &io.LimitedReader{R: strings.NewReader("payload"), N: int64(len("payload"))}
	_, err := client.Post("/").Reader(body, "text/plain").Send(context.Background())
	assert.ErrorIs(t, err, ErrRequestBodyNotReplayable)
	assert.Equal(t, int32(1), requestCount.Load())
}

func TestRetryRejectsNonReplayableJSONReader(t *testing.T) {
	var requestCount atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, err := io.ReadAll(r.Body)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		requestCount.Add(1)
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer server.Close()

	client := newTestClient(t,
		WithBaseURL(server.URL),
		WithRetry(RetryPolicy{Max: 1, Backoff: ConstantBackoffStrategy(0)}),
	)
	body := &io.LimitedReader{R: strings.NewReader(`{"message":"hello"}`), N: int64(len(`{"message":"hello"}`))}
	_, err := client.Post("/").
		Reader(body, "application/json").
		Send(context.Background())
	assert.ErrorIs(t, err, ErrRequestBodyNotReplayable)
	assert.Equal(t, int32(1), requestCount.Load())
}

type trackingReadCloser struct {
	reader    *strings.Reader
	readBytes atomic.Int64
	closed    atomic.Bool
}

type failingRetryBody struct {
	readErr    error
	closeErr   error
	closeCalls atomic.Int32
}

type closeAwareRedirectBody struct {
	closed       atomic.Bool
	readAfterErr error
}

func (b *closeAwareRedirectBody) Read([]byte) (int, error) {
	if b.closed.Load() {
		return 0, b.readAfterErr
	}
	return 0, io.EOF
}

func (b *closeAwareRedirectBody) Close() error {
	b.closed.Store(true)
	return nil
}

func (b *failingRetryBody) Read([]byte) (int, error) {
	return 0, b.readErr
}

func (b *failingRetryBody) Close() error {
	b.closeCalls.Add(1)
	return b.closeErr
}

func newTrackingReadCloser(body string) *trackingReadCloser {
	return &trackingReadCloser{reader: strings.NewReader(body)}
}

func (b *trackingReadCloser) Read(p []byte) (int, error) {
	n, err := b.reader.Read(p)
	b.readBytes.Add(int64(n))
	return n, err
}

func (b *trackingReadCloser) Close() error {
	b.closed.Store(true)
	return nil
}

func TestRetryDrainsResponseBodyBeforeRetry(t *testing.T) {
	retryBody := newTrackingReadCloser("retry body")
	var attempts atomic.Int32
	client := newTestClient(t,
		WithHTTPClient(&http.Client{Transport: testRoundTripperFunc(func(req *http.Request) (*http.Response, error) {
			if attempts.Add(1) == 1 {
				return &http.Response{
					Status:     "500 Internal Server Error",
					StatusCode: http.StatusInternalServerError,
					Header:     http.Header{},
					Body:       retryBody,
					Request:    req,
				}, nil
			}
			return &http.Response{
				Status:     "200 OK",
				StatusCode: http.StatusOK,
				Header:     http.Header{},
				Body:       io.NopCloser(strings.NewReader("ok")),
				Request:    req,
			}, nil
		})}),
		WithRetry(RetryPolicy{Max: 1, Backoff: ConstantBackoffStrategy(0)}),
	)

	resp, err := client.Get("http://example.com").Send(t.Context())
	require.NoError(t, err)
	assert.Equal(t, http.StatusOK, resp.StatusCode())
	assert.Equal(t, "ok", resp.String())
	assert.Equal(t, int32(2), attempts.Load())
	assert.Equal(t, int64(len("retry body")), retryBody.readBytes.Load())
	assert.True(t, retryBody.closed.Load())
}

func TestRetryDrainsResponseBodyWithLimit(t *testing.T) {
	retryBody := newTrackingReadCloser(strings.Repeat("x", maxRetryDrainBytes+1))
	var attempts atomic.Int32
	client := newTestClient(t,
		WithHTTPClient(&http.Client{Transport: testRoundTripperFunc(func(req *http.Request) (*http.Response, error) {
			if attempts.Add(1) == 1 {
				return &http.Response{
					Status:     "500 Internal Server Error",
					StatusCode: http.StatusInternalServerError,
					Header:     http.Header{},
					Body:       retryBody,
					Request:    req,
				}, nil
			}
			return &http.Response{
				Status:     "200 OK",
				StatusCode: http.StatusOK,
				Header:     http.Header{},
				Body:       io.NopCloser(strings.NewReader("ok")),
				Request:    req,
			}, nil
		})}),
		WithRetry(RetryPolicy{Max: 1, Backoff: ConstantBackoffStrategy(0)}),
	)

	resp, err := client.Get("http://example.com").Send(t.Context())
	require.NoError(t, err)
	assert.Equal(t, http.StatusOK, resp.StatusCode())
	assert.Equal(t, int64(maxRetryDrainBytes), retryBody.readBytes.Load())
	assert.True(t, retryBody.closed.Load())
}

func TestRetryCleanupFailureStopsRetry(t *testing.T) {
	readErr := errors.New("retry response read failed")
	closeErr := errors.New("retry response close failed")
	retryBody := &failingRetryBody{readErr: readErr, closeErr: closeErr}
	var attempts atomic.Int32
	client := newTestClient(t,
		WithHTTPClient(&http.Client{Transport: testRoundTripperFunc(func(req *http.Request) (*http.Response, error) {
			attempts.Add(1)
			return &http.Response{
				Status:     "500 Internal Server Error",
				StatusCode: http.StatusInternalServerError,
				Header:     http.Header{},
				Body:       retryBody,
				Request:    req,
			}, nil
		})}),
		WithRetry(RetryPolicy{Max: 1, Backoff: ConstantBackoffStrategy(0)}),
	)

	resp, err := client.Get("http://example.com").Send(t.Context())

	assert.Nil(t, resp)
	assert.ErrorIs(t, err, readErr)
	assert.ErrorIs(t, err, closeErr)
	detail, ok := errors.AsType[*DeliveryError](err)
	require.True(t, ok)
	assert.Zero(t, detail.StatusCode)
	assert.Equal(t, 1, detail.Attempts)
	assert.Equal(t, int32(1), attempts.Load())
	assert.Equal(t, int32(1), retryBody.closeCalls.Load())
}

func TestRetrySkipsCleanupForRedirectErrorResponse(t *testing.T) {
	redirectErr := errors.New("redirect rejected")
	readAfterCloseErr := errors.New("read after response close")
	redirectBody := &closeAwareRedirectBody{readAfterErr: readAfterCloseErr}
	var attempts atomic.Int32
	httpClient := &http.Client{
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return redirectErr
		},
		Transport: testRoundTripperFunc(func(req *http.Request) (*http.Response, error) {
			if attempts.Add(1) == 1 {
				return &http.Response{
					Status:     "302 Found",
					StatusCode: http.StatusFound,
					Header:     http.Header{"Location": []string{"https://example.com/final"}},
					Body:       redirectBody,
					Request:    req,
				}, nil
			}
			return &http.Response{
				Status:     "200 OK",
				StatusCode: http.StatusOK,
				Header:     http.Header{},
				Body:       http.NoBody,
				Request:    req,
			}, nil
		}),
	}
	client := newTestClient(t,
		WithHTTPClient(httpClient),
		WithRetry(RetryPolicy{
			Max:     1,
			Backoff: ConstantBackoffStrategy(0),
			ShouldRetry: func(_ *http.Request, _ *http.Response, err error) bool {
				return errors.Is(err, redirectErr)
			},
		}),
	)

	resp, err := client.Get("https://example.com/start").Send(t.Context())

	require.NoError(t, err)
	assert.Equal(t, http.StatusOK, resp.StatusCode())
	assert.Equal(t, int32(2), attempts.Load())
	assert.True(t, redirectBody.closed.Load())
}

func TestRequestLevelRetries(t *testing.T) {
	var requestCount atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		count := requestCount.Add(1)
		if count == 1 {
			// Simulate a server error on the first request
			w.WriteHeader(http.StatusInternalServerError)
		} else {
			// Succeed on subsequent attempts
			w.WriteHeader(http.StatusOK)
			_, _ = fmt.Fprintln(w, "Success")
		}
	}))

	defer server.Close()

	// Set up a request builder with retry configuration
	client := newTestClient(t, WithBaseURL(server.URL))
	rq := client.Get("/")
	rq.Retry(RetryPolicy{
		Max:     2,
		Backoff: func(attempt int) time.Duration { return 10 * time.Millisecond },
		ShouldRetry: func(req *http.Request, resp *http.Response, err error) bool {
			return resp.StatusCode == http.StatusInternalServerError
		},
	})

	// Send the request
	_, err := rq.Send(context.Background())
	if err != nil {
		t.Fatalf("Request failed: %v", err)
	}

	// Verify that the retry logic was applied
	expectedAttempts := int32(2)
	if requestCount.Load() != expectedAttempts {
		t.Errorf("Expected %d attempts, got %d", expectedAttempts, requestCount.Load())
	}
}

func TestFormWithNil(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		// Ensure a valid JSON response is sent back for all scenarios
		response := map[string]any{
			"status": "received",
			"body":   "empty or nil form",
		}
		if err := json.MarshalWrite(w, response); err != nil {
			http.Error(w, "Failed to encode response", http.StatusInternalServerError)
		}
	}))
	defer server.Close()

	client := newTestClient(t, WithBaseURL(server.URL))

	resp, err := client.Post("/").Form(nil).Send(context.Background())
	assert.NoError(t, err, "No error expected on sending request with nil form")

	var response map[string]any
	err = resp.DecodeJSON(&response)
	assert.NoError(t, err, "Expect no error on parsing response")

	// Assert form is correctly received
	assert.Contains(t, response, "status", "Status should be present")
	assert.Contains(t, response, "body", "Body should be present")
}

// TestAuthRequest verifies that the Auth method correctly applies basic authentication to a request.
func TestAuthRequest(t *testing.T) {
	// Expected username and password for basic authentication.
	expectedUsername := "testuser"
	expectedPassword := "testpass"

	// Encode the username and password into the expected format for the Authorization header.
	expectedAuthValue := "Basic " + base64.StdEncoding.EncodeToString([]byte(expectedUsername+":"+expectedPassword))

	// Set up a mock server to handle the request. This server checks the Authorization header.
	mockServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Retrieve the Authorization header from the incoming request.
		authHeader := r.Header.Get("Authorization")

		// Compare the Authorization header to the expected value.
		if authHeader != expectedAuthValue {
			// If they don't match, respond with 401 Unauthorized to indicate a failed authentication attempt.
			w.WriteHeader(http.StatusUnauthorized)
			return
		}

		// If the Authorization header is correct, respond with 200 OK to indicate successful authentication.
		w.WriteHeader(http.StatusOK)
	}))
	defer mockServer.Close() // Ensure the server is shut down at the end of the test.

	// Initialize the HTTP client with the base URL set to the mock server's URL.
	client := newTestClient(t, WithBaseURL(mockServer.URL))

	// Create a request to the mock server with basic authentication credentials.
	resp, err := client.Get("/").Auth(BasicAuth{
		Username: expectedUsername,
		Password: expectedPassword,
	}).Send(context.Background())

	if err != nil {
		// If there's an error sending the request, fail the test.
		t.Fatalf("Failed to send request: %v", err)
	}

	// Check if the response status code is 200 OK, which indicates successful authentication.
	if resp.StatusCode() != http.StatusOK {
		// If the status code is not 200, it indicates the Authorization header was not set correctly.
		t.Errorf("Expected status code 200, got %d. Indicates Authorization header was not set correctly.", resp.StatusCode())
	}
}

// TestDelCookie_SingleCookie tests deleting a single cookie
func TestDelCookie_SingleCookie(t *testing.T) {
	builder := newTestClient(t).Get("/").
		Cookie("sessionid", "abc123").
		Cookie("userid", "user456").
		Cookie("theme", "dark")

	builder.DelCookie("userid")
	cookies := builder.metadata.cookieValues()

	// Should have 2 cookies remaining
	assert.Len(t, cookies, 2)

	// Verify the correct cookies remain
	cookieNames := make([]string, len(cookies))
	for i, cookie := range cookies {
		cookieNames[i] = cookie.Name
	}

	assert.Contains(t, cookieNames, "sessionid")
	assert.Contains(t, cookieNames, "theme")
	assert.NotContains(t, cookieNames, "userid")
}

// TestDelCookie_MultipleCookies tests deleting multiple cookies at once
func TestDelCookie_MultipleCookies(t *testing.T) {
	builder := newTestClient(t).Get("/").
		Cookie("A", "1").
		Cookie("B", "2").
		Cookie("C", "3").
		Cookie("D", "4").
		Cookie("E", "5")

	// Delete multiple cookies including consecutive ones
	builder.DelCookie("B", "C", "E")
	cookies := builder.metadata.cookieValues()

	// Should have 2 cookies remaining
	assert.Len(t, cookies, 2)

	// Verify the correct cookies remain
	assert.Equal(t, "A", cookies[0].Name)
	assert.Equal(t, "D", cookies[1].Name)
}

// TestDelCookie_ConsecutiveCookies specifically tests the bug case
func TestDelCookie_ConsecutiveCookies(t *testing.T) {
	builder := newTestClient(t).Get("/").
		Cookie("keep1", "1").
		Cookie("delete1", "2").
		Cookie("delete2", "3").
		Cookie("delete3", "4").
		Cookie("keep2", "5")

	// This would fail with the old buggy implementation
	builder.DelCookie("delete1", "delete2", "delete3")
	cookies := builder.metadata.cookieValues()

	// Should have 2 cookies remaining
	assert.Len(t, cookies, 2)

	// Verify the correct cookies remain
	assert.Equal(t, "keep1", cookies[0].Name)
	assert.Equal(t, "keep2", cookies[1].Name)
}

// TestDelCookie_NonExistentCookie tests deleting non-existent cookies
func TestDelCookie_NonExistentCookie(t *testing.T) {
	builder := newTestClient(t).Get("/").Cookie("existing", "value")

	builder.DelCookie("nonexistent")
	cookies := builder.metadata.cookieValues()

	// Should still have the original cookie
	assert.Len(t, cookies, 1)
	assert.Equal(t, "existing", cookies[0].Name)
}

// TestDelCookie_DuplicateKeys tests deleting with duplicate keys
func TestDelCookie_DuplicateKeys(t *testing.T) {
	builder := newTestClient(t).Get("/").
		Cookie("keep1", "1").
		Cookie("delete", "2").
		Cookie("keep2", "3")

	builder.DelCookie("delete", "delete")
	cookies := builder.metadata.cookieValues()

	assert.Len(t, cookies, 2)
	assert.Equal(t, "keep1", cookies[0].Name)
	assert.Equal(t, "keep2", cookies[1].Name)
}

// TestDelCookie_EmptyCookies tests deleting from empty cookie slice
func TestDelCookie_EmptyCookies(t *testing.T) {
	builder := newTestClient(t).Get("/")

	// Should not panic
	builder.DelCookie("any")

	// Should remain nil
	assert.Nil(t, builder.metadata.cookies)
}

func TestRetryBodyResetFailure(t *testing.T) {
	for _, stream := range []bool{false, true} {
		t.Run(fmt.Sprintf("stream=%v", stream), func(t *testing.T) {
			replayErr := errors.New("cannot reopen body")
			responseBody := &recordingResponseBody{data: []byte("retry")}
			calls := 0
			client := newTestClient(t,
				WithTransport(testRoundTripperFunc(func(req *http.Request) (*http.Response, error) {
					calls++
					_ = req.Body.Close()
					return &http.Response{StatusCode: http.StatusServiceUnavailable, Header: http.Header{"Retry-After": {"0"}}, Body: responseBody, Request: req}, nil
				})),
				WithMiddleware(func(next MiddlewareHandlerFunc) MiddlewareHandlerFunc {
					return func(req *http.Request) (*http.Response, error) {
						req.GetBody = func() (io.ReadCloser, error) { return nil, replayErr }
						return next(req)
					}
				}),
			)
			builder := client.Post("http://example.test").Text("payload").Retry(RetryPolicy{Max: 1})
			if stream {
				resp, err := builder.SendStream(t.Context())
				assert.Nil(t, resp)
				assert.ErrorIs(t, err, replayErr)
			} else {
				resp, err := builder.Send(t.Context())
				assert.Nil(t, resp)
				assert.ErrorIs(t, err, replayErr)
			}
			assert.Equal(t, 1, calls)
			assert.Equal(t, 1, responseBody.closeCount)
			assert.Equal(t, len("retry"), responseBody.readBytes)
		})
	}
}
