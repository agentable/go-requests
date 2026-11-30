# Streaming API Specs

## Overview

Streaming is an explicit dispatch mode. `RequestBuilder.SendStream(ctx)` returns a `StreamResponse` with an open response body owned by the caller.

`RequestBuilder.Send(ctx)` is buffered and never starts a background stream reader.

## Stream Result

`StreamResponse` exposes:

- `Raw() *http.Response`
- `StatusCode`, `Status`, `Header`, and `URL`
- `Elapsed` and `Attempts`
- `Body() io.ReadCloser`
- `Lines() iter.Seq2[[]byte, error]`
- `Close() error`

The caller MUST close `StreamResponse`. Closing the stream response closes the
response body and releases any request context derived from builder timeout.
The derived request context is released before the body is closed, so a body
whose cleanup waits for request cancellation can finish. Repeated or concurrent
calls wait for the same cleanup and return the same final error.

An HTTP/2 `304 Not Modified` with positive representation length ends at the
headers. `Body()` and `Raw().Body` expose the same empty reader. `Lines()` yields
no lines. The response metadata is preserved and the caller still closes
`StreamResponse` to release the original transport body.

For a successful `SendStream` using default streaming multipart, the response
may be returned while the upload producer is still reading borrowed
`FilePart.Body` values. `Close()` stops the library-owned request pipe, releases
the request context, closes the response body, and waits until the producer can
no longer access those parts. It does not close the borrowed parts. Reading the
response body to EOF or closing `Body()` alone does not finish this cleanup.
Errors from the producer are joined with a response-body close error and
returned by `Close()`.

For `Reader` and `SizedReader`, `Close()` also closes the original request
body and waits for its active source reads. Further reads on that body cannot
reach the source. The request cleanup closes sources that implement
`io.ReadCloser` once and leaves a plain `io.Reader` in the caller's care.

An arbitrary source `Read` can remain blocked after request cancellation. If it
does, `Close()` can wait beyond the request deadline until the read returns.

`Elapsed()` returns the duration from request dispatch through stream response
setup; it does not include a later `Close()` wait. `Attempts()` returns transport
attempts for the stream response, including the first request.

When delivery returns both an HTTP response and an error, `SendStream` returns
both a non-nil `StreamResponse` and that error. Its status, headers, URL, elapsed
time, and attempt count remain available as evidence of the received response;
the body is already closed and must not be read. Any derived context is canceled
before body cleanup, and request source reads have ended before the method returns.
A subsequent `Close` is idempotent. A rejected redirect preserves the response
metadata without closing the body a second time after `net/http` has closed it.
Transport errors without a response still return nil after request-body cleanup.

`Header()` and `URL()` return snapshots. `URL()` returns nil when the response
has no request URL. Callers can use `Raw()` to mutate the underlying response.

## Line Iteration

`Lines()` is line-oriented.

- It scans `StreamResponse.Body()` with `bufio.Scanner`.
- Each yielded value is one scanner token, which in practice is one line.
- Yielded byte slices are owned by the caller and remain stable after the next scan.
- The maximum line token size is 512 KiB.
- Scanner errors are yielded as the second iterator value.

Callers that need a protocol other than line-oriented scanning SHOULD read directly from `Body()`.

> **Why**: Line-oriented iteration fits SSE, JSONL, and newline-delimited protocols while keeping the helper small. Returning errors through the iterator keeps the lifecycle caller-owned instead of hiding it in callbacks.
>
> **Rejected**: Arbitrary chunk callbacks with transport-dependent chunk boundaries.

## Buffered Helper Boundary

`StreamResponse` is not the buffered `Response` API described in
`SPECS/22-response-api-specs.md`. It does not expose `Bytes`, `String`,
`Decode*`, `Save`, or buffered `Lines`. It is the only response type with a
caller-owned `Close` lifecycle.

## Forbidden

- Do not use `Send(ctx)` when the caller intends to read a live response body.
- Do not assume `Lines()` receives arbitrary transport chunks.
- Do not forget to close `StreamResponse`.

## Contract Invariants

- Streaming is selected with `SendStream(ctx)`.
- Stream body ownership belongs to the caller.
- The line-oriented scanner model and size limit are explicit.
- Scanner errors are observable by callers.
