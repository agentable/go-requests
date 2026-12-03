# HTTP request lifecycle

Applications reuse a client across outbound HTTP requests. A request builder
captures one operation and lets a caller inspect its intent before dispatch.
Delivery returns a buffered value or a stream the caller closes. Applications
decide whether to deliver and how to consume the result.

## Contract index

| Concern | Authority | Evidence |
| --- | --- | --- |
| Consumer outcomes and lifecycle | This document | [Example](../examples/fetch-post/main_test.go) |
| Config, TLS, redirects, proxy, and integration ownership | [Client API](20-client-api-specs.md) | [Client tests](../client_test.go) |
| Builder terms, disclosure, body data, and errors | [Builder API](21-request-builder-api-specs.md) | [Preparation tests](../prepare_test.go) · [Request tests](../request_test.go) |
| Buffered result, decoding and storage | [Response API](22-response-api-specs.md) | [Response tests](../response_test.go) |
| Streaming ownership and cleanup | [Streaming](23-streaming-api-specs.md) | [Stream tests](../stream_test.go) |
| Diagnostics, profiles, and defaults | [Logging](24-logging-api-specs.md) · [Profiles](25-profile-api-specs.md) · [Defaults](30-defaults.md) | [Client tests](../client_test.go) |
| Architecture and public integration decisions | This document · [Public surface](31-public-surface-decisions.md) | [Manifests](../go.mod) · [Release procedure](../RELEASE.md) |
| Middleware, retry, timeout, and cancellation | [Middleware](40-middleware-architecture-specs.md) · [Delivery](41-retry-and-delivery-specs.md) | [Delivery tests](../delivery_test.go) · [Retry tests](../retry_test.go) |
| Coding and verification | [Agent guide](../Agents.md#coding-rules) · [Verification](#verification) | [Taskfile](../Taskfile.yml) |

## Public model

| Owner | Role |
| --- | --- |
| `Client` | Validated shared configuration, including codecs and transport policy |
| `RequestBuilder` | Mutable one-request method, path, metadata, body and delivery overrides |
| `RequestPreview` | Detached structure and policy-filtered metadata |
| `RequestPreparation` | Detached sanitized values and budgeted, explicitly approved body bytes |
| `Response` | Buffered result whose transport body the library has closed |
| `StreamResponse` | Unbuffered result whose successful body the caller closes |

Construct with `New`, then create a builder with `Request(method, path)` or a
verb helper. Choose `Preview` for structure or `Prepare` for approved values
before deciding whether to deliver. Call `Send` or `SendStream` separately to
start delivery. Each exit reads a snapshot of client settings, and a delivery
attempt resolves path, query, body, and metadata before entering its middleware
and transport. [Caller examples](../README.md)

## Architecture

The root owns construction, request facts, inspection, delivery policy, and
response lifetime. Shared static request facts drive all exits. Delivery alone
owns request body materialization, auth application, middleware, retries, and
transport dispatch. Inspection returns detached values and leaves those
collaborators untouched.

Go's `net/http` owns baseline client and transport behavior. Ordered metadata
uses OrderedObject so the semantic `http.Header` view can coexist with caller
order intent. Codecs and query encoders remain attached to client or builder
semantics. The [defaults](30-defaults.md) define policy the library adds.

Keep browser profiles in `browser/`, uTLS handshakes in `fingerprint/`, and
QUIC transport in `http3/`. These modules depend on the core and carry their
own dependencies. Keep the core usable without the optional modules. The
caller owns the lifetime of a borrowed custom transport.
[Client API](20-client-api-specs.md) · [Profiles](25-profile-api-specs.md)

## Verification

Run `task verify:all` from the repository root for local-source tests, vet,
lint, and vulnerability scanning. Run `GOWORK=off task verify:all` and
`GOWORK=off task test:published` from the same directory to verify the released
module graph. Local HTTP and protocol tests exercise transport behavior,
inspection purity, response closure, and replay.
