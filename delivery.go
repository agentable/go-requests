package requests

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"slices"
	"sync"
	"time"
)

// Timeout bounds delivery by the earlier of this duration and the parent deadline.
// Zero adds no request-local deadline. A negative duration records an
// ErrInvalidConfigValue returned by Send or SendStream before dispatch.
func (b *RequestBuilder) Timeout(timeout time.Duration) *RequestBuilder {
	if err := validateDurationOption("Timeout", timeout); err != nil {
		b.setPreparationError(err, preparationErrorClassInvalidConfigValue)
		return b
	}
	b.timeout = timeout
	return b
}

// MaxResponseBodyBytes limits the bytes buffered by Send for this request.
// Zero leaves the buffered response size unlimited.
// A negative value records an ErrInvalidConfigValue returned by Send or
// SendStream before body preparation or dispatch.
func (b *RequestBuilder) MaxResponseBodyBytes(maxBytes int64) *RequestBuilder {
	if maxBytes < 0 {
		b.setPreparationError(invalidOptionValue("MaxResponseBodyBytes"), preparationErrorClassInvalidConfigValue)
		return b
	}
	b.maxResponseBodyBytes = maxBytes
	return b
}

// Retry sets the request-local retry policy, replacing the client policy.
// A negative Max records an ErrInvalidConfigValue returned before dispatch.
func (b *RequestBuilder) Retry(policy RetryPolicy) *RequestBuilder {
	if err := validateIntOption("Retry.Max", policy.Max); err != nil {
		b.setPreparationError(err, preparationErrorClassInvalidConfigValue)
		return b
	}
	b.retryPolicy = policy
	b.hasRetryPolicy = true
	return b
}

// NoRetry disables retries for this request.
func (b *RequestBuilder) NoRetry() *RequestBuilder {
	return b.Retry(RetryPolicy{})
}

// deliverySnapshot is the private handoff between request compilation and
// delivery. It contains no builder containers; all policy values are frozen
// before body materialization begins.
type deliverySnapshot struct {
	plan                 *requestPlan
	client               clientSnapshot
	middlewares          []Middleware
	retryPolicy          RetryPolicy
	timeout              time.Duration
	maxResponseBodyBytes int64
}

type openedDelivery struct {
	request              *http.Request
	client               clientSnapshot
	middlewares          []Middleware
	retryPolicy          RetryPolicy
	maxResponseBodyBytes int64
	multipartLifecycle   *multipartSourceLifecycle
	rawBody              *deliveryBody
	cancel               context.CancelFunc
	start                time.Time
}

func (b *RequestBuilder) compileDeliverySnapshot() (*deliverySnapshot, error) {
	if b == nil || b.client == nil {
		return nil, fmt.Errorf("%w: request delivery", ErrInvalidConfigValue)
	}
	if b.preparationErr != nil {
		return nil, b.preparationErr
	}

	snap := b.client.snapshot()
	plan, err := b.compileRequestPlanSnapshot(snap)
	if err != nil {
		if creation, ok := errors.AsType[*requestPlanCreationError](err); ok {
			if snap.logger != nil {
				snap.logger.Errorf("Error creating request: %v", sanitizeURLDiagnosticError(creation.cause))
			}
			return nil, fmt.Errorf("%w: %w", ErrRequestCreationFailed, sanitizeURLDiagnosticError(creation.cause))
		}
		if snap.logger != nil {
			snap.logger.Errorf("Error preparing request plan: %v", err)
		}
		return nil, err
	}
	if err := validateDeliveryPreflightFacts(plan.body, plan.bodyPreflightHeaders()); err != nil {
		if snap.logger != nil {
			snap.logger.Errorf("Error preparing request body: %v", err)
		}
		return nil, err
	}

	retryPolicy := snap.retry
	if b.hasRetryPolicy {
		retryPolicy = b.retryPolicy
	}
	return &deliverySnapshot{
		plan:                 plan,
		client:               snap,
		middlewares:          slices.Clone(b.middlewares),
		retryPolicy:          retryPolicy.normalize(),
		timeout:              b.timeout,
		maxResponseBodyBytes: b.maxResponseBodyBytes,
	}, nil
}

// validateDeliveryPreflightFacts keeps delivery's historical error boundary.
// Multipart part metadata is consumed by the producer during materialization;
// only checks that the reader constructor itself performs synchronously belong
// before openDelivery.
func validateDeliveryPreflightFacts(body requestBodyPlan, headers http.Header) error { //nolint:gocritic // Validation consumes a detached plan snapshot without mutation.
	if body.kind != requestBodyMultipart {
		return validateDeliveryStaticFacts(body, headers)
	}
	if body.multipart == nil {
		return previewInvalidBodyError()
	}
	if body.multipart.canReplay && body.multipart.replayMaxBytes < 0 {
		return previewInvalidBodyError()
	}
	if body.multipart.boundary != "" && !validMultipartBoundary(body.multipart.boundary) {
		return previewInvalidBodyError()
	}
	return nil
}

func prepareDeliveryContext(ctx context.Context, timeout time.Duration) (context.Context, context.CancelFunc) {
	if timeout > 0 {
		return context.WithTimeout(ctx, timeout)
	}
	return ctx, nil
}

func (s *deliverySnapshot) openDelivery(ctx context.Context) (*openedDelivery, error) {
	if s == nil || s.plan == nil {
		return nil, fmt.Errorf("%w: delivery snapshot", ErrInvalidConfigValue)
	}
	start := time.Now()
	if _, err := http.NewRequestWithContext(ctx, s.plan.method, s.plan.targetURL.String(), nil); err != nil {
		return nil, fmt.Errorf("%w: %w", ErrRequestCreationFailed, sanitizeURLDiagnosticError(err))
	}

	deliveryContext, cancel := prepareDeliveryContext(ctx, s.timeout)
	cancelOnError := func() {
		if cancel != nil {
			cancel()
		}
	}
	preparedBody, err := buildDeliveryBody(
		s.plan.body,
		s.plan.bodyPreflightHeaders(),
		&s.client,
	)
	if err != nil {
		cancelOnError()
		if s.client.logger != nil {
			s.client.logger.Errorf("Error preparing request body: %v", err)
		}
		return nil, err
	}

	req, err := http.NewRequestWithContext(deliveryContext, s.plan.method, s.plan.targetURL.String(), preparedBody.body)
	if err != nil {
		cancelOnError()
		if s.client.logger != nil {
			s.client.logger.Errorf("Error creating request: %v", sanitizeURLDiagnosticError(err))
		}
		return nil, fmt.Errorf("%w: %w", ErrRequestCreationFailed, sanitizeURLDiagnosticError(err))
	}
	req.GetBody = preparedBody.getBody
	req.ContentLength = preparedBody.contentLength
	req = applyPlanAuthAndHeaders(req, s.plan, preparedBody.contentType)
	var rawBody *deliveryBody
	if s.plan.body.kind == requestBodyReader && req.Body != nil && req.Body != http.NoBody {
		rawBody = &deliveryBody{Reader: req.Body, close: sync.OnceValue(req.Body.Close), reads: &rawBodyReads{}}
		req.Body = rawBody
	}
	if preparedBody.multipartLifecycle != nil {
		preparedBody.multipartLifecycle.watchContext(req.Context())
	}

	return &openedDelivery{
		request:              req,
		client:               s.client,
		middlewares:          slices.Clone(s.middlewares),
		retryPolicy:          s.retryPolicy,
		maxResponseBodyBytes: s.maxResponseBodyBytes,
		multipartLifecycle:   preparedBody.multipartLifecycle,
		rawBody:              rawBody,
		cancel:               cancel,
		start:                start,
	}, nil
}

func (d *openedDelivery) stopMultipart() {
	if d.multipartLifecycle != nil {
		d.multipartLifecycle.stop()
	}
}

func (d *openedDelivery) waitMultipart() error {
	if d.multipartLifecycle == nil {
		return nil
	}
	return d.multipartLifecycle.wait()
}

type multipartResponseBody struct {
	io.ReadCloser
	lifecycle *multipartSourceLifecycle
}

func (b multipartResponseBody) Read(p []byte) (int, error) {
	n, err := b.ReadCloser.Read(p)
	if err != nil {
		b.lifecycle.stop()
	}
	return n, err
}

func (b multipartResponseBody) Close() error {
	b.lifecycle.stop()
	return b.ReadCloser.Close()
}

// deliveryBody preserves the original close obligation when middleware replaces
// or wraps req.Body. Closing a wrapper and then the original releases it once.
type deliveryBody struct {
	io.Reader
	close func() error
	reads *rawBodyReads
}

type rawBodyReads struct {
	// Closing admission under mu makes waiting safe even when no read has started.
	mu      sync.Mutex
	active  sync.WaitGroup
	stopped bool
}

func (b *deliveryBody) Read(p []byte) (int, error) {
	if b.reads != nil {
		b.reads.mu.Lock()
		if b.reads.stopped {
			b.reads.mu.Unlock()
			return 0, io.ErrClosedPipe
		}
		b.reads.active.Add(1)
		b.reads.mu.Unlock()
		defer b.reads.active.Done()
	}
	return b.Reader.Read(p)
}

func (b *deliveryBody) Close() error {
	if b.reads != nil {
		b.reads.mu.Lock()
		b.reads.stopped = true
		b.reads.mu.Unlock()
	}
	return b.close()
}

func (b *deliveryBody) finishRawBody() {
	if b != nil {
		_ = b.Close()
		b.reads.active.Wait()
	}
}

func (d *openedDelivery) do() (*http.Response, int, error) {
	attempts := 0
	req := d.request
	snap := &d.client
	ctx := req.Context()
	originalBody := d.rawBody
	if originalBody == nil && req.Body != nil && req.Body != http.NoBody {
		originalBody = &deliveryBody{Reader: req.Body, close: sync.OnceValue(req.Body.Close)}
		req.Body = originalBody
	}

	finalHandler := MiddlewareHandlerFunc(func(req *http.Request) (*http.Response, error) {
		retry := d.retryPolicy

		var errs []error
		var resp *http.Response
		for attempt := range retry.Max + 1 {
			if attempt > 0 {
				if err := resetRequestBody(req); err != nil {
					return nil, err
				}
			}

			var err error
			attempts++
			resp, err = snap.httpClient.Do(req)
			if resp != nil {
				if err != nil {
					// net/http returns both only for a rejected redirect and has
					// already closed its body. Retain metadata without closing it twice.
					resp.Body = http.NoBody
				} else {
					normalizeHTTP2NotModifiedBody(resp)
				}
			}
			diagnosticErr := sanitizeURLDiagnosticError(err)

			if err != nil {
				errs = append(errs, fmt.Errorf("attempt %d/%d: %w", attempt+1, retry.Max+1, diagnosticErr))
			}

			shouldRetry := retry.ShouldRetry(req, resp, err)
			if !shouldRetry || attempt == retry.Max {
				if err != nil {
					if snap.logger != nil {
						snap.logger.Errorf("Error after %d attempts: %v", attempt+1, diagnosticErr)
					}
					if len(errs) > 1 {
						return resp, errors.Join(errs...)
					}
					return resp, diagnosticErr
				}
				break
			}

			if !canReplayRequestBody(req) {
				if snap.logger != nil {
					snap.logger.Warnf("request body cannot be replayed; failing retry after attempt %d", attempt+1)
				}
				if err != nil {
					return resp, errors.Join(diagnosticErr, ErrRequestBodyNotReplayable)
				}
				return resp, ErrRequestBodyNotReplayable
			}

			if resp != nil && err == nil {
				d.stopMultipart()
				if err := drainAndCloseBody(resp.Body); err != nil {
					return nil, fmt.Errorf("cleaning retry response body: %w", err)
				}
			}

			if snap.logger != nil {
				snap.logger.Infof("Retrying request (attempt %d) after backoff", attempt+1)
			}

			delay := retry.delay(attempt, resp)
			timer := time.NewTimer(delay)
			select {
			case <-ctx.Done():
				timer.Stop()
				if snap.logger != nil {
					snap.logger.Errorf("Request canceled or timed out: %v", ctx.Err())
				}
				return nil, ctx.Err()
			case <-timer.C:
			}
		}

		return resp, nil
	})

	for _, mw := range slices.Backward(d.middlewares) {
		finalHandler = mw(finalHandler)
	}
	for _, mw := range slices.Backward(snap.middlewares) {
		finalHandler = mw(finalHandler)
	}

	resp, err := finalHandler(req)
	if attempts == 0 {
		if req.Body != nil {
			_ = req.Body.Close()
		}
		if originalBody != nil {
			_ = originalBody.Close()
		}
	}
	return resp, attempts, err
}

const maxRetryDrainBytes = 64 << 10

type emptyResponseBody struct {
	io.Reader
	io.Closer
}

func normalizeHTTP2NotModifiedBody(resp *http.Response) {
	if resp.ProtoMajor != 2 || resp.StatusCode != http.StatusNotModified || resp.ContentLength <= 0 {
		return
	}
	switch resp.Body.(type) {
	case nil, emptyResponseBody:
		return
	}
	// A 304 ends at the headers. Keep the transport body's close obligation.
	resp.Body = emptyResponseBody{Reader: http.NoBody, Closer: resp.Body}
}

func drainAndCloseBody(body io.ReadCloser) error {
	if body == nil {
		return nil
	}
	_, drainErr := io.Copy(io.Discard, io.LimitReader(body, maxRetryDrainBytes))
	return errors.Join(drainErr, body.Close())
}

// Send executes the HTTP request.
//
// Invalid fluent preparation input is returned here before client snapshot,
// body preparation, middleware, or transport dispatch.
//
// Send takes a snapshot of the client at call time; later mutations on the
// client do not affect this in-flight request.
//
// Cancellation: ctx propagates through dial, TLS handshake, request header
// read, body read, retry backoff, and stream callbacks. When ctx is canceled
// before the response arrives, Send returns ctx.Err() and any partial response
// is closed internally. On success, Send fully reads and closes the transport
// body before returning the buffered Response. For a 304 Not Modified response,
// Send closes the transport body without reading it and returns an empty body
// with the original response metadata. For default streaming multipart, Send
// also waits until borrowed FilePart.Body values can no longer be read. Send
// also waits for active Reader and SizedReader source reads. Context cancellation
// cannot interrupt an arbitrary source Read, so it can delay Send's return.
//
// Retries: if the request body cannot be replayed, retries that would need to
// resend the body return [ErrRequestBodyNotReplayable] instead of silently
// re-sending or silently skipping.
func (b *RequestBuilder) Send(ctx context.Context) (*Response, error) {
	if ctx == nil {
		return nil, ErrRequestCreationFailed
	}
	snapshot, err := b.compileDeliverySnapshot()
	if err != nil {
		return nil, err
	}
	opened, err := snapshot.openDelivery(ctx)
	if err != nil {
		return nil, err
	}
	defer opened.rawBody.finishRawBody()
	if opened.cancel != nil {
		defer opened.cancel()
	}

	resp, attempts, err := opened.do()
	if err != nil {
		opened.stopMultipart()
		if opened.rawBody != nil {
			_ = opened.rawBody.Close()
		}
		if opened.client.logger != nil {
			opened.client.logger.Errorf("Error executing request: %v", err)
		}
		if resp != nil {
			_ = resp.Body.Close()
		}
		return nil, errors.Join(err, opened.waitMultipart())
	}

	if resp == nil {
		opened.stopMultipart()
		if opened.client.logger != nil {
			opened.client.logger.Errorf("Response is nil")
		}
		return nil, errors.Join(ErrResponseNil, opened.waitMultipart())
	}

	if opened.multipartLifecycle != nil {
		resp.Body = multipartResponseBody{ReadCloser: resp.Body, lifecycle: opened.multipartLifecycle}
	}
	response, responseErr := newResponse(resp, &opened.client, opened.maxResponseBodyBytes, opened.request.Method)
	multipartErr := opened.waitMultipart()
	if multipartErr != nil {
		return nil, errors.Join(responseErr, multipartErr)
	}
	if response != nil {
		response.elapsed = time.Since(opened.start)
		response.attempts = attempts
	}
	return response, responseErr
}

// SendStream sends the request and returns an unbuffered streaming response.
// An HTTP/2 304 with positive representation length reads as an empty stream.
// Invalid fluent preparation input is returned before any body or transport work.
// If delivery returns both a response and an error, the returned StreamResponse
// retains its metadata but is already closed; its body must not be read. A
// successful streaming multipart request may continue reading borrowed parts
// after SendStream returns; keep them open until StreamResponse.Close returns.
// Raw Reader and SizedReader sources have the same read completion boundary.
// A blocked source Read can delay Close or failed delivery beyond the deadline.
func (b *RequestBuilder) SendStream(ctx context.Context) (*StreamResponse, error) {
	if ctx == nil {
		return nil, ErrRequestCreationFailed
	}
	snapshot, err := b.compileDeliverySnapshot()
	if err != nil {
		return nil, err
	}
	opened, err := snapshot.openDelivery(ctx)
	if err != nil {
		return nil, err
	}

	resp, attempts, err := opened.do() //nolint:bodyclose // StreamResponse owns cleanup; failed delivery is closed below.
	if err != nil {
		if opened.client.logger != nil {
			opened.client.logger.Errorf("Error executing request: %v", err)
		}
	}

	if resp == nil {
		opened.stopMultipart()
		if opened.cancel != nil {
			opened.cancel()
		}
		opened.rawBody.finishRawBody()
		if err != nil {
			return nil, errors.Join(err, opened.waitMultipart())
		}
		if opened.client.logger != nil {
			opened.client.logger.Errorf("Response is nil")
		}
		return nil, errors.Join(ErrResponseNil, opened.waitMultipart())
	}

	response := newStreamResponse(resp, opened.cancel, opened.multipartLifecycle, opened.rawBody)
	response.elapsed = time.Since(opened.start)
	response.attempts = attempts
	if err != nil {
		opened.stopMultipart()
		closeErr := response.Close()
		resp.Body = http.NoBody
		return response, errors.Join(err, closeErr)
	}
	normalizeHTTP2NotModifiedBody(resp)
	return response, nil
}

func canReplayRequestBody(req *http.Request) bool {
	return req.Body == nil || req.Body == http.NoBody || req.GetBody != nil
}

func resetRequestBody(req *http.Request) error {
	if req.Body == nil || req.Body == http.NoBody {
		return nil
	}
	if req.GetBody == nil {
		return ErrRequestBodyNotReplayable
	}
	body, err := req.GetBody()
	if err != nil {
		return fmt.Errorf("reset request body: %w", err)
	}
	req.Body = body
	return nil
}
