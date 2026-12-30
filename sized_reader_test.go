package requests

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/test-go/testify/require"
)

func TestSizedReaderPreservesOneShotLength(t *testing.T) {
	const payload = "reviewed mutation"
	for _, method := range []string{http.MethodPost, http.MethodPatch} {
		t.Run(method, func(t *testing.T) {
			calls := 0
			client := newTestClient(t, WithTransport(testRoundTripperFunc(func(req *http.Request) (*http.Response, error) {
				calls++
				assert.Equal(t, int64(len(payload)), req.ContentLength)
				assert.Nil(t, req.GetBody)
				assert.Equal(t, "application/json", req.Header.Get("Content-Type"))
				data, err := io.ReadAll(req.Body)
				require.NoError(t, err)
				assert.Equal(t, payload, string(data))
				require.NoError(t, req.Body.Close())
				return &http.Response{StatusCode: http.StatusAccepted, Body: http.NoBody, Request: req}, nil
			})))
			// Even a source that Reader normally snapshots must remain one-shot.
			resp, err := client.Request(method, "https://example.test").
				SizedReader(bytes.NewReader([]byte(payload)), "application/json", int64(len(payload))).
				NoRetry().SendStream(t.Context())
			require.NoError(t, err)
			require.NoError(t, resp.Close())
			assert.Equal(t, 1, calls)
		})
	}
}

func TestRawReaderStreamCloseWaitsForSource(t *testing.T) {
	for _, sized := range []bool{false, true} {
		name := "Reader"
		if sized {
			name = "SizedReader"
		}
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				entered := make(chan struct{})
				release := make(chan struct{})
				readDone := make(chan struct{})
				released := false
				defer func() {
					if !released {
						close(release)
					}
				}()
				source := &multipartLifecycleReader{entered: entered, release: release}
				reader := struct{ io.Reader }{source}
				var body io.ReadCloser
				client := newTestClient(t, WithTransport(testRoundTripperFunc(func(req *http.Request) (*http.Response, error) {
					body = req.Body
					go func() {
						defer close(readDone)
						_, _ = io.Copy(io.Discard, req.Body)
						_ = req.Body.Close()
					}()
					<-entered
					return &http.Response{StatusCode: http.StatusRequestEntityTooLarge, Body: http.NoBody, Request: req}, nil
				})))
				builder := client.Post("https://example.test").NoRetry()
				if sized {
					builder.SizedReader(reader, "text/plain", 1)
				} else {
					builder.Reader(reader, "text/plain")
				}
				response, err := builder.SendStream(t.Context())
				require.NoError(t, err)
				assert.Equal(t, http.StatusRequestEntityTooLarge, response.StatusCode())
				closed := make(chan error, 1)
				go func() { closed <- response.Close() }()
				synctest.Wait()
				assert.Empty(t, closed, "Close returned while the raw source was still being read")
				close(release)
				released = true
				require.NoError(t, <-closed)
				<-readDone
				_, _ = body.Read(make([]byte, 1))
				assert.EqualValues(t, 1, source.reads.Load(), "closed request body read the source again")
				assert.Zero(t, source.closes.Load(), "the borrowed reader was closed")
			})
		})
	}
}

func TestRawReaderDeliveryWaitsForSource(t *testing.T) {
	for _, test := range []struct {
		name      string
		streamErr error
	}{
		{name: "buffered response"},
		{name: "canceled stream", streamErr: context.Canceled},
		{name: "transport failure", streamErr: errors.New("transport failed")},
	} {
		t.Run(test.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				entered := make(chan struct{})
				release := make(chan struct{})
				readDone := make(chan struct{})
				source := &multipartLifecycleReader{entered: entered, release: release}
				client := newTestClient(t, WithTransport(testRoundTripperFunc(func(req *http.Request) (*http.Response, error) {
					go func() {
						defer close(readDone)
						_, _ = io.Copy(io.Discard, req.Body)
						_ = req.Body.Close()
					}()
					<-entered
					if errors.Is(test.streamErr, context.Canceled) {
						<-req.Context().Done()
					}
					if test.streamErr != nil {
						return nil, test.streamErr
					}
					return &http.Response{StatusCode: http.StatusRequestEntityTooLarge, Body: http.NoBody, Request: req}, nil
				})))
				builder := client.Post("https://example.test").Reader(struct{ io.Reader }{source}, "text/plain").NoRetry()
				finished := make(chan error, 1)
				go func() {
					if test.streamErr == nil {
						_, err := builder.Send(ctx)
						finished <- err
						return
					}
					_, err := builder.SendStream(ctx)
					finished <- err
				}()
				<-entered
				if errors.Is(test.streamErr, context.Canceled) {
					cancel()
				}
				synctest.Wait()
				assert.Empty(t, finished, "delivery returned while the raw source was still being read")
				close(release)
				assert.ErrorIs(t, <-finished, test.streamErr)
				<-readDone
				assert.EqualValues(t, 1, source.reads.Load())
				assert.Zero(t, source.closes.Load())
			})
		})
	}
}

type bodyAuth func(*http.Request)

func (a bodyAuth) Apply(req *http.Request) { a(req) }
func (a bodyAuth) Valid() bool             { return a != nil }

func TestRawReaderAuthCleanup(t *testing.T) {
	for _, change := range []string{"replace", "wrap", "replace twice"} {
		for _, mode := range []string{"Send", "SendStream failure", "SendStream success"} {
			t.Run(change+"/"+mode, func(t *testing.T) {
				original := &recordingResponseBody{data: []byte("a")}
				intermediate := &recordingResponseBody{data: []byte("b")}
				replacement := &recordingResponseBody{data: []byte("c")}
				closed := make(chan struct{}, 2)
				var clientAuth Option
				if change == "replace twice" {
					clientAuth = WithAuth(bodyAuth(func(req *http.Request) { req.Body = intermediate }))
				}
				client := newTestClient(t, clientAuth, WithTransport(testRoundTripperFunc(func(req *http.Request) (*http.Response, error) {
					data, err := io.ReadAll(req.Body)
					require.NoError(t, err)
					if change == "wrap" {
						assert.Equal(t, "a", string(data))
					} else {
						assert.Equal(t, "c", string(data))
					}
					require.NoError(t, req.Body.Close())
					if mode == "SendStream failure" {
						return nil, assert.AnError
					}
					return &http.Response{Request: req, StatusCode: http.StatusOK, Body: http.NoBody}, nil
				})))
				builder := client.Post("https://example.test").SizedReader(original, "text/plain", 1).
					Auth(bodyAuth(func(req *http.Request) {
						if change != "wrap" {
							req.Body = replacement
						}
						req.Body = &closeSignalBody{ReadCloser: req.Body, closed: closed}
					}))
				switch mode {
				case "Send":
					_, err := builder.Send(t.Context())
					require.NoError(t, err)
				case "SendStream failure":
					assert.ErrorIs(t, requireSendFailure(t, builder, "SendStream"), assert.AnError)
				case "SendStream success":
					stream, err := builder.SendStream(t.Context())
					require.NoError(t, err)
					if change != "wrap" {
						assert.Zero(t, original.closeCount)
					}
					require.NoError(t, stream.Close())
					assert.Zero(t, stream.cleanup)
					assert.Equal(t, http.StatusOK, stream.Raw().StatusCode)
					assert.Equal(t, http.MethodPost, stream.Raw().Request.Method)
					require.NoError(t, stream.Close())
				}
				assert.Len(t, closed, 1)
				assert.Equal(t, 1, original.closeCount)
				if change != "wrap" {
					assert.Zero(t, original.readCount)
					assert.Equal(t, 1, replacement.closeCount)
				}
				if change == "replace twice" {
					assert.Zero(t, intermediate.readCount)
					assert.Equal(t, 1, intermediate.closeCount)
				}
			})
		}
	}
}

func TestRawReaderStreamClosesOwnedSourceOnce(t *testing.T) {
	for _, test := range []struct {
		name        string
		replaceBody bool
	}{
		{name: "sized reader"},
		{name: "authentication replacement", replaceBody: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				reader, writer := io.Pipe()
				defer func() { _ = writer.Close() }()
				closed := make(chan struct{}, 2)
				source := &closeSignalBody{ReadCloser: reader, closed: closed}
				readDone := make(chan struct{})
				client := newTestClient(t, WithTransport(testRoundTripperFunc(func(req *http.Request) (*http.Response, error) {
					go func() {
						defer close(readDone)
						_, _ = io.Copy(io.Discard, req.Body)
						_ = req.Body.Close()
					}()
					synctest.Wait()
					return &http.Response{StatusCode: http.StatusRequestEntityTooLarge, Body: http.NoBody, Request: req}, nil
				})))
				builder := client.Post("https://example.test").NoRetry()
				if test.replaceBody {
					builder.SizedReader(strings.NewReader("x"), "text/plain", 1).Auth(bodyAuth(func(req *http.Request) { req.Body = source }))
				} else {
					builder.SizedReader(source, "text/plain", 1)
				}
				response, err := builder.SendStream(t.Context())
				require.NoError(t, err)
				require.NoError(t, response.Close())
				<-readDone
				require.NoError(t, response.Close())
				assert.Len(t, closed, 1)
			})
		})
	}
}

func TestSizedReaderInspectionDoesNotRead(t *testing.T) {
	reader := &previewTrackingReader{}
	builder := newTestClient(t).Post("https://example.test").SizedReader(reader, "text/plain", 7)
	preview, err := builder.Preview(t.Context())
	require.NoError(t, err)
	assert.Equal(t, int64(7), preview.Body().Length())
	assert.True(t, preview.Body().LengthKnown())
	assert.True(t, preview.Body().ReplayabilityKnown())
	assert.False(t, preview.Body().Replayable())
	_, err = builder.Prepare(t.Context(), PrepareOptions{})
	require.NoError(t, err)
	assert.Zero(t, reader.reads.Load())
	_, err = builder.SizedReader(reader, "text/plain", -1).SendStream(t.Context())
	assert.ErrorIs(t, err, ErrInvalidConfigValue)
	assert.Zero(t, reader.reads.Load())
}

func TestSizedReaderWireLengthAndRedirect(t *testing.T) {
	calls := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		assert.Equal(t, int64(7), r.ContentLength)
		data, err := io.ReadAll(r.Body)
		assert.NoError(t, err)
		assert.Equal(t, "payload", string(data))
		w.Header().Set("Location", "/replay")
		w.WriteHeader(http.StatusTemporaryRedirect)
	}))
	defer server.Close()
	resp, err := newTestClient(t).Post(server.URL).
		SizedReader(strings.NewReader("payload"), "text/plain", 7).SendStream(t.Context())
	require.NoError(t, err)
	assert.Equal(t, http.StatusTemporaryRedirect, resp.StatusCode())
	require.NoError(t, resp.Close())
	assert.Equal(t, 1, calls)
}

func TestSizedReaderDoesNotReplayOnResponseLoss(t *testing.T) {
	lost := errors.New("response lost after commit")
	calls := 0
	client := newTestClient(t, WithTransport(testRoundTripperFunc(func(req *http.Request) (*http.Response, error) {
		calls++
		_, err := io.Copy(io.Discard, req.Body)
		require.NoError(t, err)
		require.NoError(t, req.Body.Close())
		return nil, lost
	})), WithRetry(RetryPolicy{Max: 2, ShouldRetry: func(*http.Request, *http.Response, error) bool { return true }}))
	resp, err := client.Post("https://example.test").SizedReader(strings.NewReader("payload"), "", 7).SendStream(t.Context())
	assert.Nil(t, resp)
	assert.ErrorIs(t, err, lost)
	assert.ErrorIs(t, err, ErrRequestBodyNotReplayable)
	assert.Equal(t, 1, calls)
}

func TestRejectedRedirectReturnsOnlyDeliveryError(t *testing.T) {
	for _, mode := range []string{"buffered", "stream"} {
		t.Run(mode, func(t *testing.T) {
			veto := errors.New("redirect veto")
			closes := 0
			var deliveryContext context.Context
			httpClient := &http.Client{
				Transport: testRoundTripperFunc(func(req *http.Request) (*http.Response, error) {
					deliveryContext = req.Context()
					_ = req.Body.Close()
					return &http.Response{
						StatusCode: http.StatusMovedPermanently,
						Header:     http.Header{"Location": {"/private-destination"}, "X-Request-Id": {"private-id"}},
						Body:       &countedCloseBody{Reader: strings.NewReader("redirect"), closes: &closes}, Request: req,
					}, nil
				}),
				CheckRedirect: func(*http.Request, []*http.Request) error { return veto },
			}
			builder := newTestClient(t, WithHTTPClient(httpClient)).Post("https://example.test/private-source").
				SizedReader(strings.NewReader("payload"), "", 7).Timeout(time.Second)
			var err error
			if mode == "buffered" {
				var resp *Response
				resp, err = builder.Send(t.Context())
				assert.Nil(t, resp)
			} else {
				var stream *StreamResponse
				stream, err = builder.SendStream(t.Context())
				assert.Nil(t, stream)
			}

			assert.ErrorIs(t, err, veto)
			detail, ok := errors.AsType[*DeliveryError](err)
			require.True(t, ok)
			assert.Equal(t, http.StatusMovedPermanently, detail.StatusCode)
			assert.Equal(t, 1, detail.Attempts)
			assert.Positive(t, detail.Elapsed)
			assert.NotContains(t, err.Error(), "private-")
			assert.NotContains(t, detail.Unwrap().Error(), "private-")
			assert.ErrorIs(t, deliveryContext.Err(), context.Canceled)
			assert.Equal(t, 1, closes)
		})
	}
}

func TestSendStreamClosesMiddlewareErrorResponse(t *testing.T) {
	deliveryErr := errors.New("middleware response failure")
	closeErr := errors.New("response close failure")
	var body *contextBoundCloseBody
	client := newTestClient(t, WithMiddleware(func(MiddlewareHandlerFunc) MiddlewareHandlerFunc {
		return func(req *http.Request) (*http.Response, error) {
			body = &contextBoundCloseBody{done: req.Context().Done(), closeErr: closeErr}
			return &http.Response{StatusCode: http.StatusAccepted, Body: body, Request: req}, deliveryErr
		}
	}))
	resp, err := client.Get("https://example.test").Timeout(time.Second).SendStream(t.Context())
	assert.ErrorIs(t, err, deliveryErr)
	assert.Nil(t, resp)
	assert.ErrorIs(t, err, closeErr)
	detail, ok := errors.AsType[*DeliveryError](err)
	require.True(t, ok)
	assert.Equal(t, http.StatusAccepted, detail.StatusCode)
	assert.Zero(t, detail.Attempts)
	assert.Equal(t, 1, body.closes)
}

type countedCloseBody struct {
	io.Reader
	closes *int
}

func (b *countedCloseBody) Close() error {
	*b.closes++
	return nil
}
