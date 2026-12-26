package requests

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"net"
	"net/url"
	"reflect"
	"time"
)

// DeliveryError describes a failed Send or SendStream after request setup.
// A delivered HTTP status, including a 4xx or 5xx, is not itself a failure.
type DeliveryError struct {
	// StatusCode is the final response status, or zero without a response.
	StatusCode int
	// Attempts counts calls to http.Client.Do. Middleware can stop at zero.
	Attempts int
	// Elapsed includes request setup and cleanup.
	Elapsed time.Duration
	cause   error
}

// Error reports only delivery facts, without request or response data.
func (e *DeliveryError) Error() string {
	return fmt.Sprintf("delivery failed (status %d, attempts %d, elapsed %s)", e.StatusCode, e.Attempts, e.Elapsed)
}

// Unwrap exposes safe classifications, including cancellation, redirect
// failures, response read errors and [ResponseBodyLimitError].
func (e *DeliveryError) Unwrap() error {
	return e.cause
}

// Transport, middleware and source errors can include URLs, credentials or
// arbitrary payloads. Rebuild typed diagnostics with only the facts callers
// need for classification. Keep unknown causes matchable without publishing
// their text or allowing traversal into their private data.
func safeDeliveryCause(err error) error {
	// Caller-defined errors can cycle or fan out through Unwrap.
	remaining := 256
	return redactDeliveryCause(err, &remaining)
}

func redactDeliveryCause(err error, remaining *int) error {
	if *remaining == 0 {
		return errors.New("delivery cause unavailable")
	}
	*remaining--
	if err == nil {
		return nil
	}
	if isNilInterface(err) {
		return errors.New("delivery cause unavailable")
	}
	switch err { //nolint:errorlint // Only exact safe sentinels may be exposed unchanged.
	case context.Canceled, context.DeadlineExceeded, io.EOF, io.ErrUnexpectedEOF,
		io.ErrClosedPipe, ErrAutoRedirectDisabled, ErrTooManyRedirects, ErrRedirectNotAllowed,
		ErrResponseReadFailed, ErrResponseBodyTooLarge, ErrRequestBodyNotReplayable, ErrResponseNil:
		return err
	}
	switch e := err.(type) { //nolint:errorlint // Sanitize each node before exposing any children.
	case *ResponseBodyLimitError, *privateDeliveryError, *privateNetworkError:
		return e
	case *url.Error:
		return &url.Error{Op: "request", Err: redactDeliveryCause(e.Err, remaining)}
	case *net.OpError:
		return &net.OpError{Op: "network", Err: redactDeliveryCause(e.Err, remaining)}
	case *net.DNSError:
		return &net.DNSError{
			Err:         "lookup failed",
			IsTimeout:   e.IsTimeout,
			IsNotFound:  e.IsNotFound,
			IsTemporary: e.IsTemporary,
			UnwrapErr:   redactDeliveryCause(e.Unwrap(), remaining),
		}
	case *tls.CertificateVerificationError:
		return &tls.CertificateVerificationError{Err: redactDeliveryCause(e.Err, remaining)}
	case interface{ Unwrap() []error }:
		causes := e.Unwrap()
		safe := make([]error, 0, min(len(causes), *remaining))
		for _, cause := range causes {
			safe = append(safe, redactDeliveryCause(cause, remaining))
			if *remaining == 0 {
				break
			}
		}
		if joined := errors.Join(safe...); joined != nil {
			return joined
		}
	}

	// Check this node only. errors.Is will follow the sanitized children.
	// A closure keeps caller data out of Go-syntax formatting as well.
	comparable := reflect.ValueOf(err).Comparable()
	matcher, _ := err.(interface{ Is(error) bool })
	masked := &privateDeliveryError{
		match: func(target error) bool {
			return comparable && err == target || matcher != nil && matcher.Is(target) //nolint:errorlint // Match one node without following untrusted Unwrap chains.
		},
		cause: redactDeliveryCause(errors.Unwrap(err), remaining),
	}
	if timeout, ok := err.(interface{ Timeout() bool }); ok {
		return &privateNetworkError{privateDeliveryError: masked, timeout: timeout.Timeout()}
	}
	return masked
}

type privateDeliveryError struct {
	match func(error) bool
	cause error
}

func (e *privateDeliveryError) Error() string        { return "delivery operation failed" }
func (e *privateDeliveryError) Is(target error) bool { return e.match(target) }
func (e *privateDeliveryError) Unwrap() error        { return e.cause }

type privateNetworkError struct {
	*privateDeliveryError
	timeout bool
}

func (e *privateNetworkError) Timeout() bool   { return e.timeout }
func (e *privateNetworkError) Temporary() bool { return false }
