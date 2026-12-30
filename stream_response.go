package requests

import (
	"bufio"
	"bytes"
	"io"
	"iter"
	"net/http"
	"net/url"
	"sync"
	"time"
)

// StreamResponse is an unbuffered HTTP response. Read it directly and call
// Close even after EOF to release the request and finish upload cleanup.
type StreamResponse struct {
	elapsed     time.Duration
	attempts    int
	sizeHint    int64
	rawResponse *http.Response
	body        io.ReadCloser
	cleanup     deliveryCleanup
	closeOnce   sync.Once
	closeErr    error
}

func newStreamResponse(resp *http.Response, cleanup deliveryCleanup) *StreamResponse {
	emptyHTTP2NotModifiedBody(resp)
	stream := &StreamResponse{rawResponse: resp, body: resp.Body, cleanup: cleanup}
	resp.Body = stream
	return stream
}

// Raw returns the underlying HTTP response. Its Body is the stream itself.
// Replacing that field does not change which body the stream reads and closes.
func (r *StreamResponse) Raw() *http.Response {
	return r.rawResponse
}

// StatusCode returns the HTTP status code of the response.
func (r *StreamResponse) StatusCode() int {
	return r.rawResponse.StatusCode
}

// Status returns the status string of the response.
func (r *StreamResponse) Status() string {
	return r.rawResponse.Status
}

// Header returns the response headers.
func (r *StreamResponse) Header() http.Header {
	return r.rawResponse.Header.Clone()
}

// URL returns a copy of the request URL, or nil when the response has no request URL.
func (r *StreamResponse) URL() *url.URL {
	return responseURL(r.rawResponse)
}

// Elapsed returns the duration from request dispatch through response setup.
func (r *StreamResponse) Elapsed() time.Duration {
	return r.elapsed
}

// Attempts returns the total number of transport attempts, including the first request.
func (r *StreamResponse) Attempts() int {
	return r.attempts
}

// Read preserves the byte count and io.EOF. Other errors retain safe causes
// for errors.Is and do not trigger retries.
func (r *StreamResponse) Read(p []byte) (int, error) {
	r.sizeHint = 0
	n, err := r.body.Read(p)
	if err != nil {
		err = safeDeliveryCause(err)
	}
	return n, err
}

// ReadAllLimited reads the remaining body from the current position. maxBytes
// must be positive. If one extra byte is present, it consumes that byte and
// returns a [ResponseBodyLimitError]. Any error returns nil data. The caller
// must still [StreamResponse.Close] the stream.
func (r *StreamResponse) ReadAllLimited(maxBytes int64) ([]byte, error) {
	if maxBytes <= 0 {
		return nil, invalidOptionValue("ReadAllLimited maxBytes")
	}
	size := r.sizeHint
	if size > maxBytes {
		size = 0
	}
	return readResponseBody(r, size, maxBytes)
}

// Lines scans the stream and yields each line or a terminal scanner error.
// Scanning may read ahead. Use either Lines or Read for a given stream.
func (r *StreamResponse) Lines() iter.Seq2[[]byte, error] {
	return func(yield func([]byte, error) bool) {
		scanner := bufio.NewScanner(r)
		scanBuf := make([]byte, 0, maxStreamBufferSize)
		scanner.Buffer(scanBuf, maxStreamBufferSize)

		for scanner.Scan() {
			if !yield(bytes.Clone(scanner.Bytes()), nil) {
				return
			}
		}
		if err := scanner.Err(); err != nil {
			yield(nil, err)
		}
	}
}

// Close stops a default streaming multipart producer, closes the response body,
// and releases the request context. It waits for active request source reads
// and joins multipart producer errors with the response body close error.
// A blocked source Read can delay Close. Multipart parts remain borrowed.
func (r *StreamResponse) Close() error {
	r.closeOnce.Do(func() {
		r.closeErr = safeDeliveryCause(r.cleanup.finish(r.body))
		r.cleanup = deliveryCleanup{}
	})
	return r.closeErr
}
