# Reading a buffered response

`Response` exposes the result of `RequestBuilder.Send`. This spec defines buffered response behavior, status helpers, decoding, saving, and line iteration.

## Buffered Result

`Response` is the buffered result returned by `RequestBuilder.Send`.

The response body is fully read into an internal buffer, the underlying body is
replaced with a reader over the buffered bytes, and buffered helpers such as
`Bytes()` and `String()` are available. `Bytes()` returns a caller-owned copy;
callers that need mutable `net/http` state use `Raw()`.

`Send` owns the transport response body as soon as delivery returns it and
closes it exactly once. A buffering failure returns a nil response and a
[`DeliveryError`](41-delivery.md#delivery-outcomes). Read failures match
`ErrResponseReadFailed` and preserve safe I/O causes. Closing the buffered
transport body is best-effort. On success, `Raw().Body` reads from owned bytes.

A `304 Not Modified` response ends at the headers. `Send` closes the transport
body without reading it, exposes `http.NoBody` as `Raw().Body`, and preserves
the response metadata, including its declared representation length.

For `Reader` and `SizedReader`, `Send` waits for active source reads to return
and prevents further reads from the original request body before it returns.

`RequestBuilder.MaxResponseBodyBytes` can bound buffering for one `Send` call.
Zero means unlimited. When a positive ceiling is exceeded, `Send` closes the
transport body exactly once and returns no partial `Response`. The error matches
`ErrResponseBodyTooLarge`. A `ResponseBodyLimitError` gives the configured
`LimitBytes` and explains the source of `ObservedBytes`.

- `FromContentLength` is true only when `Send` rejects an oversized
  declaration before reading. `ObservedBytes` is the declared length.
- Otherwise `ObservedBytes` counts bytes read, including one byte beyond the
  limit. This is a lower bound on the body size. A HEAD response can declare
  the size of the selected representation, so only bytes read count for HEAD.

Ordinary read failures continue to wrap `ErrResponseReadFailed` and preserve
cancellation causes.

`Response` has no `Close` method because it owns no live transport resource.
Caller-owned response-body cleanup belongs exclusively to `StreamResponse`.

> **Why**: Buffered helpers and caller-owned streaming solve different workloads. Keeping them separate avoids ambiguous ownership of the response body.
>
> **Rejected**: A hybrid response that partially buffers streamed data while also promising caller-owned streaming.

A response exactly at its buffering limit is admissible. Unknown-length responses must stop once observed bytes exceed the limit. Streaming never pre-reads or truncates bytes to enforce the buffered limit.

## Accessors and Status Helpers

`Response` exposes:

- `StatusCode`, `Status`
- `Raw`
- `Header`, `Cookies`, `Location`, `URL`
- `Elapsed`, `Attempts`, `Protocol`, `TLS`
- `ContentType`, `IsContentType`, `IsJSON`, `IsXML`, `IsYAML`
- `ContentLength`, `IsEmpty`
- `IsSuccess`, `IsError`, `IsClientError`, `IsServerError`, `IsRedirect`
- `Bytes`, `String`

These helpers describe response metadata only. They do not change delivery behavior.
`Header()` and `URL()` return snapshots. `URL()` returns nil when the response
has no request URL. Intentional mutation goes through `Raw()`.
`ContentType()` reads the current `Content-Type` value directly and returns it
as a string.

Diagnostics:

- `Elapsed()` returns the duration from request dispatch through buffered response setup. For default streaming multipart, it also includes waiting until the producer can no longer access its borrowed parts.
- `Attempts()` counts calls to `http.Client.Do`. Middleware may return a response without an attempt.
- `Protocol()` returns the final `http.Response.Proto` string.
- `TLS()` returns a copy of the final response TLS connection state, or nil for non-TLS responses.

Intermediate responses discarded by retries remain owned by the delivery loop;
a body-reopening error does not return them for a second cleanup.

## Decoding Contract

`Decode` dispatches by `Content-Type` and only supports the content types recognized by `IsJSON`, `IsXML`, and `IsYAML`.

One private classifier parses media types with `mime.ParseMediaType` and drives
both the helpers and `Decode`:

- JSON is `application/json` or a type ending in `+json`.
- XML is `application/xml`, `text/xml`, or a type ending in `+xml`.
- YAML is `application/yaml` or a type ending in `+yaml`.

Media-type parameters, case, and permitted whitespace are normalized by the
parser. Malformed values, `application/jsonp`, and otherwise unsupported types
are not guessed. `IsContentType` compares the parsed base media type exactly;
parameters do not change the match and substrings are not matches.

- `DecodeJSON` uses the JSON decoder captured when `Send` dispatched the request.
- `DecodeXML` uses the XML decoder captured when `Send` dispatched the request.
- `DecodeYAML` and automatic YAML decoding require `WithYAMLDecoder`. Without a decoder, they return `ErrUnsupportedContentType`. Media type detection works independently.

The default JSON decoder requires a single JSON value with optional surrounding
whitespace. It rejects additional values or trailing non-whitespace data and
preserves reader errors. Custom JSON decoders retain their own decoding policy.

For integer IDs such as `9007199254740993`, decode into a field of type
`uint64` if the wire values fit. A `float64` can round the ID. The transport
body is already closed if decoding fails. Use `errors.AsType` to inspect a
`*json.SemanticError` from `encoding/json/v2` for a type mismatch.
For a sequence of values, [decode the live stream](23-streaming-api-specs.md#reading).

If `Decode` cannot match a supported content type, it returns `ErrUnsupportedContentType`.

> **Why**: A returned response is the result of one dispatch snapshot. Later
> client mutations must not change how that response decodes its buffered body.
>
> **Rejected**: Decoding through the live client after the request has completed.

## Save Contract

`Save` accepts exactly two output forms:

- a filesystem path as `string`
- an `io.Writer`

When saving to a path, parent directories are created as needed. Any other save target is invalid.

When saving to an `io.Writer`, `Save` writes the buffered body but does not close or flush the caller-provided writer. The caller owns that writer's lifecycle. `Save` only closes files it opens itself for string path targets.

## Line Iteration

`Lines()` returns an `iter.Seq[[]byte]` over the buffered response body. It has
no scanner token limit because the complete body is already owned. Each yielded
line is a caller-owned copy. Empty lines, CRLF trimming, the final unterminated
line, and a trailing newline follow `bufio.ScanLines` semantics.

## Forbidden

- Do not call `Decode` and expect fallback decoding for unsupported content types.
- Do not pass unsupported target types to `Save`.
- Do not add a no-op or replacement-reader `Close` method to buffered `Response`.
- Do not treat an oversize buffered response as truncated success; use
  `SendStream` when the caller intentionally owns partial reads.

## Contract Invariants

- Buffered response ownership is explicit.
- The supported decoding paths are explicit.
- Response diagnostics are read-only helpers.
- Save targets are explicit.
- `Lines()` is defined over buffered response bytes.
