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
	preflight            *http.Request
	client               clientSnapshot
	middlewares          []Middleware
	retryPolicy          RetryPolicy
	timeout              time.Duration
	maxResponseBodyBytes int64
}

type openedDelivery struct {
	deliveryCleanup
	*deliverySnapshot
	request  *http.Request
	start    time.Time
	attempts int
}

// deliveryCleanup moves to a successful stream. Every other exit runs it
// before returning, even if middleware stopped the request before dispatch.
type deliveryCleanup struct {
	multipartLifecycle *multipartSourceLifecycle
	rawBodies          []*deliveryBody
	cancel             context.CancelFunc
}

func (b *RequestBuilder) compileDeliverySnapshot() (*deliverySnapshot, error) {
	if b == nil || b.client == nil {
		return nil, fmt.Errorf("%w: request delivery", ErrInvalidConfigValue)
	}
	if b.preparationErr != nil {
		return nil, b.preparationErr
	}

	snap := b.client.snapshot()
	plan, preflight, err := b.compilePlanFrom(snap)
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
	if err := validateDeliveryBody(plan.body, plan.bodyPreflightHeaders()); err != nil {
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
		preflight:            preflight,
		client:               snap,
		middlewares:          slices.Clone(b.middlewares),
		retryPolicy:          retryPolicy.normalize(),
		timeout:              b.timeout,
		maxResponseBodyBytes: b.maxResponseBodyBytes,
	}, nil
}

// validateDeliveryBody keeps delivery's historical error boundary.
// Multipart part metadata is consumed by the producer during materialization;
// only checks that the reader constructor itself performs synchronously belong
// before openDelivery.
func validateDeliveryBody(body requestBodyPlan, headers http.Header) error { //nolint:gocritic // Validation consumes a detached plan snapshot without mutation.
	if body.kind != requestBodyMultipart {
		return validateNonMultipartBody(body, headers)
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

	var req *http.Request
	if preparedBody.body == nil {
		req = s.preflight.WithContext(deliveryContext)
	} else {
		// Let net/http bind readers, including zero-length bodies and closers.
		req, err = http.NewRequestWithContext(deliveryContext, s.plan.method, s.plan.targetURL.String(), preparedBody.body)
		if err != nil {
			cancelOnError()
			if s.client.logger != nil {
				s.client.logger.Errorf("Error creating request: %v", sanitizeURLDiagnosticError(err))
			}
			return nil, fmt.Errorf("%w: %w", ErrRequestCreationFailed, sanitizeURLDiagnosticError(err))
		}
		req.GetBody = preparedBody.getBody
		req.ContentLength = preparedBody.contentLength
	}
	opened := &openedDelivery{
		deliverySnapshot:   s,
		multipartLifecycle: preparedBody.multipartLifecycle,
		cancel:             cancel,
		start:              start,
	}
	opened.trackRawBody(req)
	opened.request = opened.applyPlanAuthAndHeaders(req, preparedBody.contentType)
	if opened.multipartLifecycle != nil {
		opened.multipartLifecycle.watchContext(opened.request.Context())
	}
	return opened, nil
}

// Keep every raw source reachable even if a later auth callback replaces it.
func (d *openedDelivery) trackRawBody(req *http.Request) {
	if d.plan.body.kind != requestBodyReader || req.Body == nil || req.Body == http.NoBody {
		return
	}
	if _, tracked := req.Body.(*deliveryBody); tracked {
		return
	}
	body := &deliveryBody{Reader: req.Body, close: sync.OnceValue(req.Body.Close), reads: &rawBodyReads{}}
	d.rawBodies = append(d.rawBodies, body)
	req.Body = body
}

func (d *deliveryCleanup) stopMultipart() {
	if d.multipartLifecycle != nil {
		d.multipartLifecycle.stop()
	}
}

// finish cancels before closing a response that might wait for cancellation.
// Close every upload before waiting so one source can unblock another.
func (d *deliveryCleanup) finish(body io.Closer) error {
	d.stopMultipart()
	if d.cancel != nil {
		d.cancel()
	}
	for _, upload := range slices.Backward(d.rawBodies) {
		_ = upload.Close()
	}
	var err error
	if body != nil {
		err = body.Close()
	}
	if d.multipartLifecycle != nil {
		err = errors.Join(err, d.multipartLifecycle.wait())
	}
	for _, upload := range d.rawBodies {
		upload.reads.active.Wait()
	}
	return err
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

// deliveryBody preserves the close obligation when auth or middleware wraps
// req.Body. Closing a wrapper and then the original releases it once.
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

func (d *openedDelivery) do() (*http.Response, error) {
	req := d.request
	snap := &d.client
	ctx := req.Context()
	originalBody, _ := req.Body.(*deliveryBody)
	if originalBody == nil && req.Body != nil && req.Body != http.NoBody {
		originalBody = &deliveryBody{Reader: req.Body, close: sync.OnceValue(req.Body.Close)}
		req.Body = originalBody
	}

	finalHandler := MiddlewareHandlerFunc(func(template *http.Request) (*http.Response, error) {
		retry := d.retryPolicy
		requestCtx := template.Context()

		var errs []error
		for attempt := 0; ; attempt++ {
			// Do appends jar cookies to the request. Start each attempt from
			// the headers supplied by the builder and middleware.
			req := template
			if retry.Max > 0 {
				req = template.Clone(requestCtx)
			}
			if attempt > 0 {
				if err := resetRequestBody(req); err != nil {
					return nil, err
				}
			}

			d.attempts++
			resp, err := snap.httpClient.Do(req)
			if resp != nil {
				if err != nil {
					// net/http returns both only for a rejected redirect and has
					// already closed its body. Retain metadata without closing it twice.
					resp.Body = http.NoBody
				} else {
					emptyHTTP2NotModifiedBody(resp)
				}
			}
			diagnosticErr := safeDeliveryCause(err)

			if err != nil {
				errs = append(errs, diagnosticErr)
			}

			shouldRetry := retry.shouldRetry(req, resp, err, diagnosticErr)
			if !shouldRetry || attempt == retry.Max {
				if err != nil && len(errs) > 1 {
					return resp, errors.Join(errs...)
				}
				return resp, diagnosticErr
			}

			if !canReplayRequestBody(template) {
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

			if err := waitForRetry(ctx, requestCtx, retry.delay(attempt, resp)); err != nil {
				if snap.logger != nil {
					snap.logger.Errorf("Request canceled or timed out: %v", err)
				}
				return nil, err
			}
		}
	})

	for _, mw := range slices.Backward(d.middlewares) {
		finalHandler = mw(finalHandler)
	}
	for _, mw := range slices.Backward(snap.middlewares) {
		finalHandler = mw(finalHandler)
	}

	resp, err := finalHandler(req)
	if d.attempts == 0 {
		if req.Body != nil {
			_ = req.Body.Close()
		}
		if originalBody != nil {
			_ = originalBody.Close()
		}
	}
	return resp, err
}

func waitForRetry(ctx, requestCtx context.Context, delay time.Duration) error {
	timer := time.NewTimer(delay)
	defer timer.Stop()
	select {
	case <-ctx.Done():
	case <-requestCtx.Done():
	case <-timer.C:
	}
	// Cancellation wins even when a zero-delay timer is also ready.
	if err := ctx.Err(); err != nil {
		return err
	}
	return requestCtx.Err()
}

const maxRetryDrainBytes = 64 << 10

type emptyResponseBody struct {
	io.Reader
	io.Closer
}

func emptyHTTP2NotModifiedBody(resp *http.Response) {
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

// deliver transfers ownership only on success. Preflight and body setup
// errors are returned unchanged. Failures from do onward include diagnostics.
func (b *RequestBuilder) deliver(ctx context.Context) (*openedDelivery, *http.Response, error) {
	if ctx == nil {
		return nil, nil, ErrRequestCreationFailed
	}
	snapshot, err := b.compileDeliverySnapshot()
	if err != nil {
		return nil, nil, err
	}
	opened, err := snapshot.openDelivery(ctx)
	if err != nil {
		return nil, nil, err
	}

	resp, err := opened.do()
	if err == nil && resp != nil {
		if resp.Body == nil {
			resp.Body = http.NoBody
		}
		return opened, resp, nil
	}
	if err == nil {
		err = ErrResponseNil
	}
	var body io.Closer
	if resp != nil {
		body = resp.Body
	}
	err = errors.Join(err, opened.finish(body))
	return nil, nil, opened.failure(resp, err)
}

func (d *openedDelivery) failure(resp *http.Response, cause error) *DeliveryError {
	err := &DeliveryError{
		Attempts: d.attempts,
		Elapsed:  time.Since(d.start),
		cause:    safeDeliveryCause(cause),
	}
	if resp != nil {
		err.StatusCode = resp.StatusCode
	}
	if d.client.logger != nil {
		d.client.logger.Errorf("Error executing request: %v", err)
	}
	return err
}

// Send reads and closes the final response. Any HTTP status can succeed.
// A 304 keeps its metadata and has an empty body. On failure Send returns a
// nil response and, once delivery has begun, a [DeliveryError].
//
// The caller context governs transport, retries and response reads. Send
// waits for active request source reads before returning. A blocked source
// can delay cleanup beyond the deadline.
func (b *RequestBuilder) Send(ctx context.Context) (*Response, error) {
	opened, resp, err := b.deliver(ctx) //nolint:bodyclose // newResponse calls bufferBody, which defers Close even on failure.
	if err != nil {
		return nil, err
	}
	if opened.multipartLifecycle != nil {
		resp.Body = multipartResponseBody{ReadCloser: resp.Body, lifecycle: opened.multipartLifecycle}
	}
	response, readErr := newResponse(resp, &opened.client, opened.maxResponseBodyBytes, opened.request.Method)
	if err := errors.Join(readErr, opened.finish(nil)); err != nil {
		return nil, opened.failure(resp, err)
	}
	response.elapsed = time.Since(opened.start)
	response.attempts = opened.attempts
	return response, nil
}

// SendStream returns a caller-owned [StreamResponse]. Read it directly and
// close it even after EOF. Keep borrowed upload sources open until Close
// returns. A blocked source can delay cleanup beyond the deadline.
//
// On failure SendStream returns a nil stream and, once delivery has begun,
// a [DeliveryError]. The library completes cleanup before returning the error.
func (b *RequestBuilder) SendStream(ctx context.Context) (*StreamResponse, error) {
	opened, resp, err := b.deliver(ctx) //nolint:bodyclose // Ownership transfers to the stream on success.
	if err != nil {
		return nil, err
	}
	stream := newStreamResponse(resp, opened.deliveryCleanup)
	if opened.request.Method != http.MethodHead && resp.StatusCode != http.StatusNotModified {
		stream.sizeHint = resp.ContentLength
	}
	stream.elapsed = time.Since(opened.start)
	stream.attempts = opened.attempts
	return stream, nil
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
