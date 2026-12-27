# Retries and delivery

Retry behavior is part of request delivery. This spec defines `RetryPolicy`, attempt counts, retry conditions, backoff strategies, `Retry-After` handling, cancellation behavior, and request body replay.

## Delivery outcomes

`Send` and `SendStream` return a response only on success. An HTTP status
such as 503 remains a successful delivery if the final response was delivered
normally. The application decides how to handle that status.

| Outcome | Returned result | Cleanup |
| --- | --- | --- |
| Invalid configuration, preflight or body setup | Nil response and the setup error | No transfer to the caller |
| Failure in middleware, transport, retries, response buffering or upload completion before handoff | Nil response and `*DeliveryError` | Library completes cleanup before returning |
| Buffered response | `*Response` and nil error | Library has read and closed the transport body |
| Open stream | `*StreamResponse` and nil error | Caller reads and closes the stream |
| Read or cleanup failure after stream handoff | Error from `Read`, `ReadAllLimited`, `Lines` or `Close` | Caller checks both reading and closing, with no retry |

`DeliveryError.StatusCode` is the status of the response returned by the
delivery layer, or zero when it returned none. A rejected 301 reports 301.
The library avoids a second close of the redirect body already closed by
`net/http`. Cancellation during retry backoff reports zero because the
intermediate response has already been discarded.

`Attempts` counts calls to `http.Client.Do`, including the first attempt.
Redirect hops within one call do not increment it. Middleware can stop before
any attempt. `Elapsed` measures from request opening through completed cleanup.

`Error()` uses fixed text and numeric facts. `Unwrap()` exposes safe causes.
Use `errors.Is` for cancellation, redirect policies and I/O failures, and
`errors.AsType` for `*ResponseBodyLimitError` and sanitized transport details.
The error supplies no headers or URLs. Arbitrary collaborator errors remain
matchable by identity without exposing their text. Traversal of untrusted
error trees is bounded.

`Preview` and `Prepare` skip delivery, middleware and retries. Delivery borrows
encoder readers, plain readers and multipart parts. A raw `io.ReadCloser`
source participates in request-body cleanup.

## Retry Policy

Retry configuration is one value:

```go
type RetryPolicy struct {
	Max              int
	Backoff          BackoffStrategy
	ShouldRetry      RetryIfFunc
	IgnoreRetryAfter bool
}
```

`Max` is the number of retry attempts after the initial transport attempt.

- `0` means a single transport attempt with no retries.
- `3` means up to four total attempts.
- Even `math.MaxInt` allows the initial attempt.
- A negative value is invalid configuration. Client construction returns
  `ErrInvalidConfigValue`; request-local `Retry` retains the same error and
  returns it from `Send` or `SendStream` before delivery body materialization or
  dispatch.

Client defaults come from `WithRetry(policy)` during construction or cloning. Request-local overrides come from `RequestBuilder.Retry(policy)`. `RequestBuilder.NoRetry()` disables retries for one request.

`Response.Attempts()` and `StreamResponse.Attempts()` use the same count as
`DeliveryError.Attempts`.

Each retry starts from the request passed to the final handler by middleware.
The explicit cookies keep their order. The HTTP client adds the current jar
cookies on each attempt, so a replaced or deleted jar value does not persist
in the next request's headers.

## Retry Conditions

`RetryIfFunc` decides whether an HTTP response or transport error should be
retried. The retry loop calls `ShouldRetry(req, resp, err)` for every outcome,
including the final attempt and the only attempt when `Max` is zero. Once the
retry budget is spent, the result is final and `Backoff` is skipped.

For a successful HTTP/2 `304 Not Modified`, a positive `ContentLength` describes
the selected representation. Delivery exposes an empty body to the retry
policy and response middleware while retaining the original status, headers,
and length. The response still closes the original transport body through the
usual delivery or caller cleanup.

If `RetryPolicy.ShouldRetry` is nil, delivery uses `DefaultRetryIf`.
The built-in decision traverses bounded, sanitized causes. A custom
`ShouldRetry` receives the original error from `http.Client.Do`. A response
and error together mean the redirect was rejected. The default stops even
if the redirect callback returned a timeout or connection error. A custom
policy can explicitly retry this outcome.

`DefaultRetryIf` retries on:

- errors classified by `IsTimeout`
- errors whose chain contains `*net.OpError`, as classified by `IsConnectionError`
- `408 Request Timeout`
- `429 Too Many Requests`
- `500` through `599` except `501 Not Implemented`

Default retry does not retry caller cancellation, TLS certificate verification,
malformed request construction, invalid headers, redirect policy failures, or
other deterministic caller/configuration errors. Error joins from exhausted
attempts preserve `errors.Is` / `errors.As` traversal and therefore preserve the
same helper classifications.
Within the default retry decision, caller cancellation takes precedence over
other joined classifications, so an error that contains both
`context.Canceled` and a retryable transport cause is not retried.

## Backoff Strategies

The package defines:

- `ConstantBackoffStrategy`
- `LinearBackoffStrategy`
- `ExponentialBackoffStrategy`
- `JitterBackoffStrategy`

Backoff strategies receive a zero-based retry attempt index. If `RetryPolicy.Backoff` is nil, delivery uses `ConstantBackoffStrategy(1*time.Second)`.

`ExponentialBackoffStrategy` scales the initial duration by the multiplier
raised to that index. It caps the result before conversion to whole nanoseconds.
An initial 100 ms with multiplier 1.5 and cap 1 s yields 100, 150 and 225 ms
for the first three retries.

## Retry-After Handling

`ParseRetryAfter(value string, now time.Time) (time.Duration, bool)` parses
one header value without reading the clock or deciding whether to retry.
It trims surrounding spaces and tabs, then accepts unsigned decimal seconds
or an HTTP date with whole seconds. The `go-retry/retryhttp` package owns
field selection, syntax, overflow checks and transient HTTP status codes.
Delivery treats a valid elapsed date as permission to skip local backoff.
Zero seconds and dates at or before `now` return `0, true`. Malformed values
and delays beyond `time.Duration` return `0, false`. For example, 9,223,372,036
whole seconds fit and 9,223,372,037 overflow.

Once a retry is selected, the client skips `Backoff` only when a 429 or 503
has exactly one valid `Retry-After` value. Missing, repeated, or malformed
values cause one call to `Backoff`. An HTTP date keeps its comma.
`IgnoreRetryAfter: true` always delegates the delay to `Backoff`, so callers
can record the exact delay they choose. The request context can end the wait
early.

## Cancellation and Cleanup

Backoff observes both the original delivery context and the request context
passed to the final handler by middleware. Cancellation of either stops the
wait before reopening the body, even when the retry delay is zero.

- If the context is canceled or reaches its deadline during backoff, delivery stops and returns a `DeliveryError` matching `ctx.Err()`.
- For default streaming multipart, cancellation or timeout stops the library-owned request pipe but cannot interrupt an arbitrary borrowed `FilePart.Body.Read`. `Send` and failed `SendStream` exits wait for producer cleanup, so they may return after the request deadline once the caller unblocks the source.
- For `Reader` and `SizedReader`, `Send` and failed `SendStream` close the original request body and any authentication replacements once, then wait for active reads. An authentication wrapper can forward `Close` to the original body safely. Successful `SendStream` completes that cleanup at `StreamResponse.Close()`. The wait can extend beyond the request deadline if a source remains blocked.
- Before sleeping for a retry, any successfully returned response body owned by the retry loop is drained up to 64 KiB and closed.
- When a retry is selected for a streaming multipart request whose `GetBody` is supplied by middleware, delivery stops the original producer before draining the intermediate response. This does not make the default streaming multipart body replayable.
- If draining or closing that retry response fails, delivery stops before another transport attempt and returns an error preserving every cleanup cause.
- If reopening the body for the next attempt fails, delivery returns the reopening error without returning the already drained and closed intermediate response.
- When proxy rotation is configured through `WithProxies` or a proxy selector, proxy choice is evaluated per transport attempt, so retries may use different proxies.

Callers classify the failure with the package helpers: `IsCanceled` matches `context.Canceled` only, and `IsTimeout` matches `context.DeadlineExceeded` and `net.Error` timeouts. The two are orthogonal so caller-driven cancellation is distinguishable from a deadline hit.

> **Why**: Delivery policy must be a single value so callers can reason about latency, retry conditions, and request-local override without mentally merging three separate fields.
>
> **Rejected**: Ambiguous retry rules that split attempt count, backoff, and condition across unrelated setters.

## Request Override Rule

Request-local retry configuration overrides the client retry configuration completely for that request.

`RequestBuilder.NoRetry()` disables retries even when the client has a positive default.

## Request Body Replay

Before retrying a request with a replayable body, delivery restores `req.Body` through `req.GetBody`.

Replayable body sources include built-in buffered/string body helpers (`JSON`, `XML`, `YAML`, `Text`, `Bytes`, `Form`, `FormField`, `FormFields`) and multipart builders that explicitly opt into `Replayable(maxBytes)`. A non-seekable `io.Reader` passed to `Reader` is non-replayable: when a retry would need to resend the body, delivery returns `ErrRequestBodyNotReplayable` instead of silently re-sending or silently skipping.

Delivery materialization populates `GetBody` for replayable sources regardless
of the active retry count, because 307/308 redirects consume the same standard
contract. Every `GetBody` call returns a fresh body with byte-equivalent
content. The delivery loop does not inspect concrete reader types; it only
checks and invokes `req.GetBody`.

Non-replayable streaming bodies are attempted once; if their first attempt returns a retryable response, delivery returns `ErrRequestBodyNotReplayable`.

`SizedReader` explicitly selects a non-replayable reader with a known length.
Its positive length never implies replayability, even for a seekable source;
neither retries nor 307/308 redirects receive a `GetBody` callback.

The HTTP transport owns closing the request body. Raw request-body cleanup
shares that same close operation with the transport and stops new reads on the
original request body. Nested multipart `FilePart.Body` values remain
caller-owned.

## Forbidden

- Do not count the initial transport attempt as a retry.
- Do not expect `Retry-After` to apply to status codes other than `429` and `503`.
- Do not assume streaming request bodies can be retried unless the body source explicitly supports replay.

## Contract Invariants

- Retry configuration is expressed as one policy value.
- Attempts reporting includes the initial transport attempt.
- Default retry conditions are explicit.
- `Retry-After` precedence is explicit.
- Context cancellation and retry cleanup rules are explicit.
- Request body replay behavior is explicit.
