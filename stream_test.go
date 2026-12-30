package requests

import (
	"bytes"
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"testing/iotest"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/test-go/testify/require"
)

type contextBoundCloseBody struct {
	done     <-chan struct{}
	reader   io.Reader
	closeErr error
	closes   int
}

func (b *contextBoundCloseBody) Read(p []byte) (int, error) {
	if b.reader != nil {
		return b.reader.Read(p)
	}
	return 0, io.EOF
}

func (b *contextBoundCloseBody) Close() error {
	b.closes++
	<-b.done
	return b.closeErr
}

func TestStream(t *testing.T) {
	t.Parallel()

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		for i := range 3 {
			_, _ = fmt.Fprintf(w, "data: Message %d\n", i)
			w.(http.Flusher).Flush()
		}
	}))
	defer server.Close()

	dataReceived := make([]string, 0, 3)

	client := newTestClient(t, WithBaseURL(server.URL))
	resp, err := client.Get("/").SendStream(t.Context())
	require.NoError(t, err)
	defer resp.Close() //nolint:errcheck // test cleanup closes response body

	for data, err := range resp.Lines() {
		require.NoError(t, err)
		dataReceived = append(dataReceived, string(data))
		assert.Contains(t, string(data), "data: Message")
	}
	assert.Equal(t, 3, len(dataReceived))
}

func TestStreamHTTP2NotModifiedHasEmptyBody(t *testing.T) {
	t.Parallel()

	const etag = `"article-v1"`
	server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, 2, r.ProtoMajor)
		assert.Equal(t, etag, r.Header.Get("If-None-Match"))
		w.Header().Set("ETag", etag)
		w.Header().Set("Content-Length", "1024")
		w.WriteHeader(http.StatusNotModified)
	}))
	server.EnableHTTP2 = true
	server.StartTLS()
	t.Cleanup(server.Close)
	client := newTestClient(t, WithHTTPClient(server.Client()))

	builder := client.Get(server.URL).Header("If-None-Match", etag)
	builder.AddMiddleware(func(next MiddlewareHandlerFunc) MiddlewareHandlerFunc {
		return func(req *http.Request) (*http.Response, error) {
			resp, err := next(req)
			if err == nil {
				var p [1]byte
				n, readErr := resp.Body.Read(p[:])
				assert.Zero(t, n)
				assert.ErrorIs(t, readErr, io.EOF)
			}
			return resp, err
		}
	})
	stream, err := builder.SendStream(t.Context())
	require.NoError(t, err)
	t.Cleanup(func() { assert.NoError(t, stream.Close()) })
	assert.Equal(t, "HTTP/2.0", stream.Raw().Proto)
	assert.Equal(t, http.StatusNotModified, stream.StatusCode())
	assert.Equal(t, etag, stream.Header().Get("ETag"))
	assert.Equal(t, "1024", stream.Header().Get("Content-Length"))
	assert.Equal(t, int64(1024), stream.Raw().ContentLength)
	assert.Same(t, stream, stream.Raw().Body)
	var p [1]byte
	n, err := stream.Read(p[:])
	assert.Zero(t, n)
	assert.ErrorIs(t, err, io.EOF)
	for line, lineErr := range stream.Lines() {
		t.Errorf("empty stream returned line %q and error %v", line, lineErr)
	}
}

func TestStreamHTTP2NotModifiedPreservesCloseError(t *testing.T) {
	t.Parallel()

	closeErr := errors.New("close failed")
	var deliveryContext context.Context
	var body *contextBoundCloseBody
	client := newTestClient(t, WithTransport(testRoundTripperFunc(func(req *http.Request) (*http.Response, error) {
		deliveryContext = req.Context()
		body = &contextBoundCloseBody{
			done:     deliveryContext.Done(),
			reader:   strings.NewReader("not part of the response"),
			closeErr: closeErr,
		}
		return &http.Response{
			StatusCode:    http.StatusNotModified,
			ProtoMajor:    2,
			ContentLength: 1024,
			Body:          body,
		}, nil
	})))

	stream, err := client.Get("https://example.test/").Timeout(time.Second).SendStream(t.Context())
	require.NoError(t, err)
	var p [1]byte
	n, err := stream.Read(p[:])
	assert.Zero(t, n)
	assert.ErrorIs(t, err, io.EOF)
	assert.Zero(t, body.closes)
	assert.ErrorIs(t, stream.Close(), closeErr)
	assert.ErrorIs(t, deliveryContext.Err(), context.Canceled)
	assert.ErrorIs(t, stream.Close(), closeErr)
	assert.Equal(t, 1, body.closes)
}

func TestStreamResponseRawAndAccessors(t *testing.T) {
	t.Parallel()

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Stream", "yes")
		w.WriteHeader(http.StatusAccepted)
		_, _ = fmt.Fprint(w, "hello\n")
	}))
	defer server.Close()

	client := newTestClient(t, WithBaseURL(server.URL))
	resp, err := client.Get("/events").SendStream(t.Context())
	require.NoError(t, err)
	defer resp.Close() //nolint:errcheck // test cleanup closes response body

	assert.Equal(t, http.StatusAccepted, resp.StatusCode())
	assert.Equal(t, "202 Accepted", resp.Status())
	assert.Equal(t, "yes", resp.Header().Get("X-Stream"))
	headers := resp.Header()
	headers.Set("X-Stream", "mutated")
	assert.Equal(t, "yes", resp.Raw().Header.Get("X-Stream"))
	responseURL := resp.URL()
	assert.Equal(t, "/events", responseURL.Path)
	responseURL.Path = "/mutated"
	assert.Equal(t, "/events", resp.Raw().Request.URL.Path)
	assert.Equal(t, 1, resp.Attempts())
	assert.Positive(t, resp.Elapsed())
	assert.Equal(t, http.StatusAccepted, resp.Raw().StatusCode)

	body, err := io.ReadAll(resp)
	require.NoError(t, err)
	assert.Equal(t, "hello\n", string(body))
}

func TestStreamResponseCloseReleasesTimeoutContext(t *testing.T) {
	t.Parallel()

	ctxDone := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		w.(http.Flusher).Flush()
		<-r.Context().Done()
		close(ctxDone)
	}))
	defer server.Close()

	client := newTestClient(t, WithBaseURL(server.URL))
	resp, err := client.Get("/").Timeout(time.Second).SendStream(t.Context())
	require.NoError(t, err)

	require.NoError(t, resp.Close())
	require.NoError(t, resp.Close())

	select {
	case <-ctxDone:
	case <-time.After(time.Second):
		t.Fatal("stream close did not release request context")
	}
}

func TestStreamResponseCloseCancelsBeforeClosingBody(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		closeErr := errors.New("close failed")
		body := &contextBoundCloseBody{done: ctx.Done(), closeErr: closeErr}
		resp := newStreamResponse(&http.Response{Body: body}, deliveryCleanup{cancel: cancel})
		closeDone := make(chan error, 1)

		go func() {
			closeDone <- resp.Close()
		}()
		synctest.Wait()

		select {
		case err := <-closeDone:
			assert.ErrorIs(t, err, closeErr)
		default:
			cancel()
			<-closeDone
			t.Fatal("StreamResponse.Close blocked before canceling its request context")
		}

		assert.ErrorIs(t, resp.Close(), closeErr)
		assert.Equal(t, 1, body.closes)
	})
}

func TestMultipartLifecycleStreamClose(t *testing.T) {
	sourceErr := errors.New("private-upload failure")
	responseCloseErr := errors.New("private-response close failed")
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
		var responseBody *contextBoundCloseBody
		client := newTestClient(t, WithTransport(testRoundTripperFunc(func(req *http.Request) (*http.Response, error) {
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
			responseBody = &contextBoundCloseBody{
				done:     req.Context().Done(),
				reader:   strings.NewReader("stream response"),
				closeErr: responseCloseErr,
			}
			return &http.Response{
				Status:     "413 Request Entity Too Large",
				StatusCode: http.StatusRequestEntityTooLarge,
				Header:     http.Header{},
				Body:       responseBody,
				Request:    req,
			}, nil
		})))
		type streamResult struct {
			response *StreamResponse
			err      error
		}
		resultCh := make(chan streamResult, 1)
		go func() {
			response, err := client.Post("https://example.com").
				Timeout(time.Hour).
				Multipart(NewMultipart().File("upload", "payload.txt", source)).
				SendStream(t.Context())
			resultCh <- streamResult{response: response, err: err}
		}()

		waitMultipartLifecycleSignal(t, entered, time.Second, "multipart source read did not start")
		var result streamResult
		select {
		case result = <-resultCh:
		case <-time.After(time.Second):
			t.Fatal("SendStream did not return before the multipart source was released")
		}
		require.NoError(t, result.err)
		require.NotNil(t, result.response)
		body, err := io.ReadAll(result.response)
		require.NoError(t, err)
		assert.Equal(t, "stream response", string(body))
		assert.Equal(t, int32(1), source.active.Load(), "reading the response to EOF must not end the multipart borrow")

		closeResults := make(chan error, 2)
		go func() { closeResults <- result.response.Close() }()
		synctest.Wait()
		select {
		case <-closeResults:
			t.Fatal("StreamResponse.Close returned while a multipart source Read was active")
		default:
		}

		// A second Close can block on sync.Once's mutex. synctest.Wait cannot
		// observe that as a durable block, so signal the second caller directly.
		started := make(chan struct{})
		go func() {
			close(started)
			closeResults <- result.response.Raw().Body.Close()
		}()
		<-started
		close(release)
		released = true

		var closeErrs [2]error
		for i := range closeErrs {
			select {
			case closeErrs[i] = <-closeResults:
				assert.ErrorIs(t, closeErrs[i], sourceErr)
				assert.ErrorIs(t, closeErrs[i], responseCloseErr)
			case <-time.After(time.Second):
				t.Fatal("concurrent StreamResponse.Close did not finish after releasing the source")
			}
		}
		assert.Same(t, closeErrs[0], closeErrs[1])
		assert.Zero(t, result.response.cleanup)
		assertRedactedCauses(t, closeErrs[0], "private-")
		assert.Equal(t, 1, responseBody.closes)
		assert.Zero(t, source.active.Load())
		assert.Zero(t, source.closes.Load(), "the borrowed source must remain caller-owned")
	})
}

func TestStreamResponseLinesReportsScannerError(t *testing.T) {
	t.Parallel()

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write(bytes.Repeat([]byte("x"), maxStreamBufferSize+1))
	}))
	defer server.Close()

	client := newTestClient(t, WithBaseURL(server.URL))
	resp, err := client.Get("/").SendStream(t.Context())
	require.NoError(t, err)
	defer resp.Close() //nolint:errcheck // test cleanup closes response body

	var gotErr error
	for _, err := range resp.Lines() {
		gotErr = err
	}
	require.Error(t, gotErr)
}

func TestDeliveredStreamSeparatesReadAndCloseFailures(t *testing.T) {
	readErr := errors.New("private-stream read failed")
	closeErr := errors.New("private-stream close failed")
	body := &recordingResponseBody{data: []byte("prefix"), readErr: readErr, closeErr: closeErr}
	calls := 0
	client := newTestClient(t, WithTransport(testRoundTripperFunc(func(*http.Request) (*http.Response, error) {
		calls++
		return &http.Response{StatusCode: http.StatusOK, Body: body}, nil
	})))
	stream, err := client.Get("https://example.test").
		Retry(RetryPolicy{Max: 1}).MaxResponseBodyBytes(1).SendStream(t.Context())
	require.NoError(t, err)
	assert.Same(t, stream, stream.Raw().Body)
	assert.Zero(t, body.readCount)
	n, err := io.Copy(io.Discard, stream)
	assert.EqualValues(t, len("prefix"), n)
	assert.ErrorIs(t, err, readErr)
	assert.NotErrorIs(t, err, closeErr)
	assertRedactedCauses(t, err, "private-stream")
	err = stream.Raw().Body.Close()
	assert.ErrorIs(t, err, closeErr)
	assert.Same(t, err, stream.Close())
	assertRedactedCauses(t, err, "private-stream")
	assert.Equal(t, 1, body.closeCount)
	assert.Equal(t, 1, calls)
}

func TestStreamJSONProgress(t *testing.T) {
	t.Parallel()

	body := &recordingResponseBody{data: []byte("9007199254740993\n9007199254740995\n"), readErr: context.Canceled}
	calls := 0
	client := newTestClient(t, WithTransport(testRoundTripperFunc(func(*http.Request) (*http.Response, error) {
		calls++
		return &http.Response{StatusCode: http.StatusOK, Body: body}, nil
	})))
	stream, err := client.Get("https://example.test").Retry(RetryPolicy{Max: 1}).SendStream(t.Context())
	require.NoError(t, err)
	t.Cleanup(func() {
		assert.NoError(t, stream.Close())
		assert.Equal(t, 1, body.closeCount)
	})

	decoder := jsontext.NewDecoder(stream)
	var ids []uint64
	for {
		var id uint64
		if err := json.UnmarshalDecode(decoder, &id); err != nil {
			assert.ErrorIs(t, err, context.Canceled)
			break
		}
		ids = append(ids, id)
	}
	assert.Equal(t, []uint64{9007199254740993, 9007199254740995}, ids)
	assert.Equal(t, 1, calls)
	assert.Zero(t, body.closeCount)
}

func TestStreamTerminalReadPreservesData(t *testing.T) {
	cause := errors.New("private-read")
	for _, test := range []struct {
		name string
		err  error
	}{
		{"EOF", io.EOF},
		{"read failure", fmt.Errorf("private-wrapper: %w", cause)},
	} {
		t.Run(test.name, func(t *testing.T) {
			body := &recordingResponseBody{data: []byte("prefix"), readErr: test.err}
			stream := newStreamResponse(&http.Response{Body: io.NopCloser(iotest.DataErrReader(body))}, deliveryCleanup{})
			var buf [8]byte
			n, err := stream.Raw().Body.Read(buf[:])
			assert.Equal(t, "prefix", string(buf[:n]))
			if errors.Is(test.err, io.EOF) {
				assert.Equal(t, io.EOF, err)
			} else {
				assert.ErrorIs(t, err, cause)
				assertRedactedCauses(t, err, "private-")
			}
			require.NoError(t, stream.Close())
		})
	}
}

func TestStreamLinesRedactsReadFailure(t *testing.T) {
	cause := errors.New("private-line")
	body := &recordingResponseBody{data: []byte("line\n"), readErr: cause}
	stream := newStreamResponse(&http.Response{Body: body}, deliveryCleanup{})
	var terminal error
	for line, err := range stream.Lines() {
		if err == nil {
			assert.Equal(t, "line", string(line))
		}
		terminal = err
	}
	assert.ErrorIs(t, terminal, cause)
	assertRedactedCauses(t, terminal, "private-")
	assert.Zero(t, body.closeCount)
	require.NoError(t, stream.Close())
	assert.Equal(t, 1, body.closeCount)
}

func TestStreamReadAllLimited(t *testing.T) {
	for _, test := range []struct {
		name     string
		declared int64
		limit    int64
		readErr  error
		wantErr  error
		wantRead int
	}{
		{"negative", -1, -1, nil, ErrInvalidConfigValue, 0},
		{"zero", -1, 0, nil, ErrInvalidConfigValue, 0},
		{"exact", -1, 4, nil, nil, 4},
		{"maximum", -1, math.MaxInt64, nil, nil, 4},
		{"oversize", -1, 2, nil, ErrResponseBodyTooLarge, 3},
		{"declared above limit", 10, 4, nil, nil, 4},
		{"shorter than declared", 8, 8, nil, nil, 4},
		{"longer than declared", 1, 2, nil, ErrResponseBodyTooLarge, 3},
		{"read canceled", -1, 8, context.Canceled, context.Canceled, 4},
		{"probe canceled", 4, 4, context.Canceled, context.Canceled, 4},
	} {
		t.Run(test.name, func(t *testing.T) {
			body := &recordingResponseBody{data: []byte("four"), readErr: test.readErr, closeErr: assert.AnError}
			client := newTestClient(t, WithTransport(testRoundTripperFunc(func(*http.Request) (*http.Response, error) {
				return &http.Response{StatusCode: http.StatusOK, Body: body, ContentLength: test.declared}, nil
			})))
			stream, err := client.Get("https://example.test").Retry(RetryPolicy{Max: 1}).SendStream(t.Context())
			require.NoError(t, err)
			data, err := stream.ReadAllLimited(test.limit)
			assert.Equal(t, test.wantRead, body.readBytes)
			if test.wantErr == nil {
				require.NoError(t, err)
				assert.Equal(t, "four", string(data))
			} else {
				assert.Nil(t, data)
				assert.ErrorIs(t, err, test.wantErr)
				assert.NotErrorIs(t, err, body.closeErr)
			}
			if test.limit <= 0 {
				assert.Zero(t, body.readCount)
			}
			if test.readErr != nil {
				assert.ErrorIs(t, err, ErrResponseReadFailed)
			}
			if errors.Is(test.wantErr, ErrResponseBodyTooLarge) {
				detail, ok := errors.AsType[*ResponseBodyLimitError](err)
				require.True(t, ok)
				assert.Equal(t, test.limit, detail.LimitBytes)
				assert.Equal(t, int64(test.wantRead), detail.ObservedBytes)
				assert.False(t, detail.FromContentLength)
			}
			assert.Zero(t, body.closeCount)
			assert.ErrorIs(t, stream.Close(), body.closeErr)
			assert.ErrorIs(t, stream.Close(), body.closeErr)
			assert.Equal(t, 1, body.closeCount)
		})
	}
}

func TestStreamReadAllLimitedUsesRemainingBytes(t *testing.T) {
	body := &recordingResponseBody{data: []byte("prefixfour")}
	client := newTestClient(t, WithTransport(testRoundTripperFunc(func(*http.Request) (*http.Response, error) {
		return &http.Response{StatusCode: http.StatusOK, Body: body, ContentLength: 10}, nil
	})))
	stream, err := client.Get("https://example.test").SendStream(t.Context())
	require.NoError(t, err)
	t.Cleanup(func() { assert.NoError(t, stream.Close()) })
	_, err = io.CopyN(io.Discard, stream, 6)
	require.NoError(t, err)
	data, err := stream.ReadAllLimited(4)
	require.NoError(t, err)
	assert.Equal(t, "four", string(data))
}

func TestStreamKeepsOriginalBodyAfterRawMutation(t *testing.T) {
	body := &recordingResponseBody{data: []byte("original")}
	client := newTestClient(t, WithTransport(testRoundTripperFunc(func(*http.Request) (*http.Response, error) {
		return &http.Response{StatusCode: http.StatusServiceUnavailable, Body: body}, nil
	})))
	stream, err := client.Get("https://example.test").SendStream(t.Context())
	require.NoError(t, err)
	assert.Equal(t, http.StatusServiceUnavailable, stream.StatusCode())
	assert.Equal(t, 1, stream.Attempts())
	stream.Raw().Body = http.NoBody
	data, err := io.ReadAll(stream)
	require.NoError(t, err)
	assert.Equal(t, "original", string(data))
	require.NoError(t, stream.Close())
	assert.Equal(t, 1, body.closeCount)
}
