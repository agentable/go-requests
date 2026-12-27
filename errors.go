package requests

import (
	"context"
	"errors"
	"fmt"
	"net"
)

// ResponseBodyLimitError reports the byte limit exceeded by [RequestBuilder.Send]
// or [StreamResponse.ReadAllLimited].
type ResponseBodyLimitError struct {
	// LimitBytes is the maximum number of bytes allowed for this read.
	LimitBytes int64
	// ObservedBytes is the declared length or the number of bytes read,
	// including the one-byte overflow probe.
	ObservedBytes int64
	// FromContentLength is true when Send rejected the declared length
	// before reading the body.
	FromContentLength bool
}

// Error reports the byte counts and the source of the observation.
func (e *ResponseBodyLimitError) Error() string {
	source := "read at least"
	if e.FromContentLength {
		source = "declared"
	}
	return fmt.Sprintf("response body exceeds %d-byte limit (%s %d bytes)", e.LimitBytes, source, e.ObservedBytes)
}

// Unwrap makes ResponseBodyLimitError match ErrResponseBodyTooLarge.
func (e *ResponseBodyLimitError) Unwrap() error {
	return ErrResponseBodyTooLarge
}

// Sentinel errors returned by the package. Use [errors.Is] to match against
// them. The classification helpers below ([IsTimeout], [IsCanceled],
// [IsConnectionError]) cover the most common transport-level questions
// without forcing callers to enumerate every cause.
var (
	// ErrUnsupportedContentType is returned when a body encoder cannot handle
	// the request's Content-Type, or when a raw body is given a value type
	// other than string, []byte, or io.Reader. Set Content-Type explicitly or
	// use a typed body setter (JSON, XML, YAML, Text, Bytes).
	ErrUnsupportedContentType = errors.New("unsupported content type")

	// ErrEncodingFailed is returned when an encoder rejects a body value.
	// Wrapped errors carry the codec-specific cause; inspect with errors.As.
	ErrEncodingFailed = errors.New("encoding failed")

	// ErrRequestCreationFailed is returned when http.NewRequestWithContext
	// rejects the context, method, or resolved URL. Validation happens before
	// opening the request body. Verify with errors.As to inspect an underlying
	// *url.Error when present.
	ErrRequestCreationFailed = errors.New("failed to create request")

	// ErrRequestBodyNotReplayable is returned when retries are configured but
	// the body is a one-shot io.Reader from [RequestBuilder.Reader]. Switch
	// to a buffered body setter such as JSON, Bytes, Form, or call
	// Multipart.Replayable(maxBytes) to opt in to buffering for multipart.
	ErrRequestBodyNotReplayable = errors.New("request body is not replayable")

	// ErrRequestBodyReadIncomplete is returned when a sized request body
	// (ReadAt+Seek+Size) reports fewer bytes than its declared size. Indicates
	// a truncated source; do not retry until the source is fixed.
	ErrRequestBodyReadIncomplete = errors.New("request body read incomplete")

	// ErrResponseReadFailed is returned when the response body cannot be read
	// in full. Wrapped errors carry the I/O cause.
	ErrResponseReadFailed = errors.New("failed to read response")

	// ErrResponseBodyTooLarge is returned when Send or ReadAllLimited
	// encounters a body larger than the supplied limit.
	ErrResponseBodyTooLarge = errors.New("response body too large")

	// ErrUnsupportedScheme is returned when a proxy URL uses a scheme other
	// than http, https, or socks5.
	ErrUnsupportedScheme = errors.New("unsupported proxy scheme")

	// ErrNoProxies is returned when a proxy rotation function is given an
	// empty list of proxy URLs.
	ErrNoProxies = errors.New("no proxy URLs provided")

	// ErrUnsupportedFormFieldsType is returned when [RequestBuilder.FormFields]
	// or [RequestBuilder.Form] receives a value that is not a struct, map, or
	// url.Values.
	ErrUnsupportedFormFieldsType = errors.New("unsupported form fields type")

	// ErrUnsupportedSaveType is returned when [Response.Save] is given a
	// destination it does not understand. Use a string path, *os.File, or
	// io.Writer.
	ErrUnsupportedSaveType = errors.New("unsupported save type")

	// ErrInvalidTransportType is returned when a TLS or HTTP/2 helper is
	// asked to mutate a transport that is not *http.Transport. Set the
	// transport before applying TLS/HTTP/2 options, or apply the option to a
	// *http.Transport directly.
	ErrInvalidTransportType = errors.New("invalid transport type")

	// ErrResponseNil is returned when transport returned no error and no
	// response. Indicates a transport bug; the request should not be retried
	// blindly.
	ErrResponseNil = errors.New("response is nil")

	// ErrAutoRedirectDisabled is returned by [ProhibitRedirectPolicy] when a
	// 3xx response would normally trigger a follow-up request.
	ErrAutoRedirectDisabled = errors.New("auto redirect disabled")

	// ErrTooManyRedirects is returned when a redirect chain exceeds the
	// configured limit.
	ErrTooManyRedirects = errors.New("too many redirects")

	// ErrRedirectNotAllowed is returned by [HostRedirectPolicy]
	// when the redirect target host is not in the allow-list.
	ErrRedirectNotAllowed = errors.New("redirect not allowed")

	// ErrInvalidConfigValue is returned by construction options and fluent
	// request helpers when a value cannot be applied. Wrapped errors name the
	// offending option or request setting.
	ErrInvalidConfigValue = errors.New("invalid config value")

	// ErrPreparationInvalidBudget is returned when PrepareOptions requests a
	// negative retained-byte budget.
	ErrPreparationInvalidBudget = errors.New("invalid preparation budget")

	// ErrPreparationNotPreparable is returned when a request contains an
	// active collaborator or target substitution that cannot be inspected
	// without invoking caller-owned behavior or making an unsafe disclosure.
	ErrPreparationNotPreparable = errors.New("request is not preparable")

	// ErrPreparationBodyTooLarge is returned when public body bytes exceed the
	// retained-byte budget for Prepare.
	ErrPreparationBodyTooLarge = errors.New("prepared body exceeds byte budget")
)

// IsTimeout reports whether err is or wraps a deadline-driven failure:
// [context.DeadlineExceeded] from a request or per-call timeout, or any
// [net.Error] whose Timeout method returns true (for example, dial,
// TLS-handshake, or response-header timeouts).
//
// IsTimeout intentionally does not match [context.Canceled]; use [IsCanceled]
// for explicit cancellation.
func IsTimeout(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return true
	}
	netErr, ok := errors.AsType[net.Error](err)
	return ok && netErr.Timeout()
}

// IsCanceled reports whether err is or wraps [context.Canceled], which
// indicates the caller cancelled the request before completion. Use this to
// distinguish caller-initiated cancellation from deadline-driven timeout
// (see [IsTimeout]).
func IsCanceled(err error) bool {
	if err == nil {
		return false
	}
	return errors.Is(err, context.Canceled)
}

// IsConnectionError reports whether err contains a [net.OpError]. In the
// standard HTTP transport this includes DNS resolution and TCP dial failures.
// TLS certificate verification errors and HTTP transport timeouts do not
// necessarily contain net.OpError; use [IsTimeout] for timeout-classified
// failures and errors.As to inspect a specific TLS cause.
func IsConnectionError(err error) bool {
	if err == nil {
		return false
	}
	_, ok := errors.AsType[*net.OpError](err)
	return ok
}
