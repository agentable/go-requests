package requests

import (
	"bytes"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"iter"
	"mime"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/valyala/bytebufferpool"
)

// Response represents an HTTP response.
type Response struct {
	elapsed     time.Duration
	attempts    int
	jsonDecoder Decoder
	xmlDecoder  Decoder
	yamlDecoder Decoder
	logger      Logger
	rawResponse *http.Response
	body        []byte
}

func newResponse(
	resp *http.Response,
	snap *clientSnapshot,
	maxBodyBytes int64,
	requestMethod string,
) (*Response, error) {
	response := &Response{
		rawResponse: resp,
	}
	if snap != nil {
		response.jsonDecoder = snap.jsonDecoder
		response.xmlDecoder = snap.xmlDecoder
		response.yamlDecoder = snap.yamlDecoder
		response.logger = snap.logger
	}

	if resp.Request != nil {
		requestMethod = resp.Request.Method
	}
	if err := response.bufferBody(maxBodyBytes, requestMethod); err != nil {
		return nil, err
	}
	return response, nil
}

// Raw returns the underlying HTTP response for callers that need net/http details.
func (r *Response) Raw() *http.Response {
	return r.rawResponse
}

func (r *Response) bufferBody(maxBodyBytes int64, requestMethod string) error {
	defer r.rawResponse.Body.Close() //nolint:errcheck // buffered response ownership treats close as best-effort

	// A 304 ends at the response headers (RFC 9110 §15.4.5).
	if r.rawResponse.StatusCode == http.StatusNotModified {
		r.rawResponse.Body = http.NoBody
		return nil
	}

	// A HEAD response may declare the size of the selected representation.
	size := r.rawResponse.ContentLength
	if requestMethod == http.MethodHead {
		size = 0
	}
	if maxBodyBytes > 0 && size > maxBodyBytes {
		return &ResponseBodyLimitError{
			LimitBytes:        maxBodyBytes,
			ObservedBytes:     size,
			FromContentLength: true,
		}
	}

	body, err := readResponseBody(r.rawResponse.Body, size, maxBodyBytes)
	if err != nil {
		return err
	}
	r.body = body
	r.rawResponse.Body = io.NopCloser(bytes.NewReader(body))
	return nil
}

// readResponseBody uses sizeHint only for allocation. A zero limit is unlimited.
func readResponseBody(body io.Reader, sizeHint, maxBytes int64) ([]byte, error) {
	const maxPreallocate = 1 << 20
	owned := sizeHint > 0 && sizeHint <= maxPreallocate
	var buf *bytebufferpool.ByteBuffer
	if owned {
		// Leave room to read EOF without doubling the buffer when it fills.
		buf = &bytebufferpool.ByteBuffer{B: make([]byte, 0, sizeHint+1)}
	} else {
		buf = getBuffer()
		defer putBuffer(buf)
	}
	source := body
	if maxBytes > 0 {
		source = io.LimitReader(body, maxBytes)
	}
	readBytes, err := buf.ReadFrom(source)
	if err != nil {
		return nil, fmt.Errorf("%w: %w", ErrResponseReadFailed, safeDeliveryCause(err))
	}
	if maxBytes > 0 && readBytes == maxBytes {
		probeBytes, probeErr := io.CopyN(io.Discard, body, 1)
		if probeBytes > 0 {
			return nil, &ResponseBodyLimitError{
				LimitBytes:    maxBytes,
				ObservedBytes: readBytes + probeBytes,
			}
		}
		if probeErr != nil && !errors.Is(probeErr, io.EOF) {
			return nil, fmt.Errorf("%w: %w", ErrResponseReadFailed, safeDeliveryCause(probeErr))
		}
	}

	if owned && readBytes == sizeHint {
		return buf.B, nil
	}
	// Detach pooled storage and avoid retaining an overstated allocation.
	return bytes.Clone(buf.B), nil
}

// StatusCode returns the HTTP status code of the response.
func (r *Response) StatusCode() int {
	return r.rawResponse.StatusCode
}

// Status returns the status string of the response (e.g., "200 OK").
func (r *Response) Status() string {
	return r.rawResponse.Status
}

// Header returns the response headers.
func (r *Response) Header() http.Header {
	return r.rawResponse.Header.Clone()
}

// Cookies parses and returns the cookies set in the response.
func (r *Response) Cookies() []*http.Cookie {
	return r.rawResponse.Cookies()
}

// Location returns the URL redirected address.
func (r *Response) Location() (*url.URL, error) {
	return r.rawResponse.Location()
}

// URL returns a copy of the request URL, or nil when the response has no request URL.
func (r *Response) URL() *url.URL {
	return responseURL(r.rawResponse)
}

func responseURL(resp *http.Response) *url.URL {
	if resp == nil || resp.Request == nil {
		return nil
	}
	return resp.Request.URL.Clone()
}

// Elapsed returns the duration from request dispatch through response setup.
func (r *Response) Elapsed() time.Duration {
	return r.elapsed
}

// Attempts returns the total number of transport attempts, including the first request.
func (r *Response) Attempts() int {
	return r.attempts
}

// Protocol returns the response protocol, such as "HTTP/1.1" or "HTTP/2.0".
func (r *Response) Protocol() string {
	if r.rawResponse == nil {
		return ""
	}
	return r.rawResponse.Proto
}

// TLS returns a copy of the response TLS connection state, if any.
func (r *Response) TLS() *tls.ConnectionState {
	if r.rawResponse == nil || r.rawResponse.TLS == nil {
		return nil
	}
	state := new(*r.rawResponse.TLS)
	state.PeerCertificates = slices.Clone(state.PeerCertificates)
	state.VerifiedChains = slices.Clone(state.VerifiedChains)
	for i, chain := range state.VerifiedChains {
		state.VerifiedChains[i] = slices.Clone(chain)
	}
	state.SignedCertificateTimestamps = cloneByteSlices(state.SignedCertificateTimestamps)
	state.OCSPResponse = slices.Clone(state.OCSPResponse)
	state.TLSUnique = slices.Clone(state.TLSUnique)
	return state
}

// ContentType returns the value of the "Content-Type" header.
func (r *Response) ContentType() string {
	return r.rawResponse.Header.Get("Content-Type")
}

// IsContentType checks if the response Content-Type header matches a given content type.
func (r *Response) IsContentType(contentType string) bool {
	actual, actualOK := canonicalMediaType(r.ContentType())
	want, wantOK := canonicalMediaType(contentType)
	return actualOK && wantOK && actual == want
}

// IsJSON checks if the response Content-Type indicates JSON.
func (r *Response) IsJSON() bool {
	return classifyMediaType(r.ContentType()) == mediaJSON
}

// IsXML checks if the response Content-Type indicates XML.
func (r *Response) IsXML() bool {
	return classifyMediaType(r.ContentType()) == mediaXML
}

// IsYAML checks if the response Content-Type indicates YAML.
func (r *Response) IsYAML() bool {
	return classifyMediaType(r.ContentType()) == mediaYAML
}

// ContentLength returns the length of the response body.
func (r *Response) ContentLength() int {
	return len(r.body)
}

// IsEmpty checks if the response body is empty.
func (r *Response) IsEmpty() bool {
	return r.ContentLength() == 0
}

// IsSuccess checks if the response status code indicates success (200 - 299).
func (r *Response) IsSuccess() bool {
	code := r.StatusCode()
	return code >= 200 && code <= 299
}

// IsError checks if the response status code indicates an error (>= 400).
func (r *Response) IsError() bool {
	return r.StatusCode() >= 400
}

// IsClientError checks if the response status code indicates a client error (400 - 499).
func (r *Response) IsClientError() bool {
	code := r.StatusCode()
	return code >= 400 && code < 500
}

// IsServerError checks if the response status code indicates a server error (>= 500).
func (r *Response) IsServerError() bool {
	return r.StatusCode() >= 500
}

// IsRedirect checks if the response status code indicates a redirect (300 - 399).
func (r *Response) IsRedirect() bool {
	code := r.StatusCode()
	return code >= 300 && code < 400
}

// Bytes returns the response body as a caller-owned byte slice.
func (r *Response) Bytes() []byte {
	return bytes.Clone(r.body)
}

// String returns the response body as a string.
func (r *Response) String() string {
	return string(r.body)
}

// Decode decodes the response body based on its content type.
func (r *Response) Decode(v any) error {
	contentType := r.ContentType()
	switch classifyMediaType(contentType) {
	case mediaJSON:
		return r.DecodeJSON(v)
	case mediaXML:
		return r.DecodeXML(v)
	case mediaYAML:
		return r.DecodeYAML(v)
	default:
		return fmt.Errorf("%w: %s", ErrUnsupportedContentType, contentType)
	}
}

type mediaKind uint8

const (
	mediaUnsupported mediaKind = iota
	mediaJSON
	mediaXML
	mediaYAML
)

func canonicalMediaType(value string) (string, bool) {
	mediaType, _, err := mime.ParseMediaType(value)
	if err != nil {
		return "", false
	}
	return strings.ToLower(mediaType), true
}

func classifyMediaType(value string) mediaKind {
	mediaType, ok := canonicalMediaType(value)
	if !ok {
		return mediaUnsupported
	}

	switch mediaType {
	case "application/json":
		return mediaJSON
	case "application/xml", "text/xml":
		return mediaXML
	case "application/yaml":
		return mediaYAML
	default:
		switch {
		case strings.HasSuffix(mediaType, "+json"):
			return mediaJSON
		case strings.HasSuffix(mediaType, "+xml"):
			return mediaXML
		case strings.HasSuffix(mediaType, "+yaml"):
			return mediaYAML
		}
		return mediaUnsupported
	}
}

// DecodeJSON decodes the response body as JSON.
func (r *Response) DecodeJSON(v any) error {
	return r.decodeWith(r.jsonDecoder, v)
}

// DecodeXML decodes the response body as XML.
func (r *Response) DecodeXML(v any) error {
	return r.decodeWith(r.xmlDecoder, v)
}

// DecodeYAML decodes the response body as YAML.
func (r *Response) DecodeYAML(v any) error {
	return r.decodeWith(r.yamlDecoder, v)
}

func (r *Response) decodeWith(decoder Decoder, v any) error {
	if r.body == nil {
		return nil
	}
	return decoder.Decode(bytes.NewReader(r.body), v)
}

const dirPermissions = 0o750

// Save saves the response body to a file or io.Writer.
func (r *Response) Save(v any) error {
	switch p := v.(type) {
	case string:
		return r.saveToFile(p)
	case io.Writer:
		return r.saveToWriter(p)
	default:
		return ErrUnsupportedSaveType
	}
}

func (r *Response) saveToFile(path string) error {
	file := filepath.Clean(path)
	dir := filepath.Dir(file)

	if _, err := os.Stat(dir); err != nil {
		if !errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("failed to check directory: %w", err)
		}
		if err = os.MkdirAll(dir, dirPermissions); err != nil {
			return fmt.Errorf("failed to create directory: %w", err)
		}
	}

	outFile, err := os.Create(file)
	if err != nil {
		return fmt.Errorf("failed to create file: %w", err)
	}
	defer func() {
		if err := outFile.Close(); err != nil {
			if r.logger != nil {
				r.logger.Errorf("failed to close file: %v", err)
			}
		}
	}()

	if _, err = io.Copy(outFile, bytes.NewReader(r.body)); err != nil {
		return fmt.Errorf("failed to write response body to file: %w", err)
	}

	return nil
}

func (r *Response) saveToWriter(w io.Writer) error {
	if _, err := io.Copy(w, bytes.NewReader(r.body)); err != nil {
		return fmt.Errorf("failed to write response body to io.Writer: %w", err)
	}
	return nil
}

// Lines returns an iterator over the buffered response body lines.
func (r *Response) Lines() iter.Seq[[]byte] {
	return func(yield func([]byte) bool) {
		remaining := r.body
		for len(remaining) > 0 {
			line := remaining
			if i := bytes.IndexByte(remaining, '\n'); i >= 0 {
				line = remaining[:i]
				remaining = remaining[i+1:]
			} else {
				remaining = nil
			}
			if len(line) > 0 && line[len(line)-1] == '\r' {
				line = line[:len(line)-1]
			}
			if !yield(bytes.Clone(line)) {
				return
			}
		}
	}
}
