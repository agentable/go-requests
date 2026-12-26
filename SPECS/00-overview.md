# HTTP request lifecycle

Applications reuse a client across outbound HTTP requests. A request builder
captures one operation and lets a caller inspect its intent before dispatch.
Delivery returns a buffered value or a stream the caller closes. Applications
decide whether to deliver and how to consume the result.

## Choose a contract

| Concern | Authority |
| --- | --- |
| Consumer outcomes and lifecycle | This document |
| Config, TLS, redirects, proxy, and integration ownership | [Client API](20-client-api-specs.md) |
| Builder terms, disclosure, body data, and errors | [Builder API](21-request-builder.md) |
| Buffered result, decoding and storage | [Response API](22-response-api-specs.md) |
| Streaming ownership and cleanup | [Streaming](23-streaming-api-specs.md) |
| Diagnostics, profiles, and defaults | [Logging](24-logging-api-specs.md) · [Profiles](25-profile-api-specs.md) · [Defaults](30-defaults.md) |
| Architecture and public integration decisions | This document · [Public surface](31-public-surface-decisions.md) |
| Middleware, retry, timeout, and cancellation | [Middleware](40-middleware-architecture-specs.md) · [Delivery](41-delivery.md) |

## Public model

| Owner | Role |
| --- | --- |
| `Client` | Validated shared configuration, including codecs and transport policy |
| `RequestBuilder` | Fixed method and path template with mutable parameters, metadata, body and delivery overrides |
| `RequestPreview` | Detached structure and policy-filtered metadata |
| `RequestPreparation` | Detached sanitized values and budgeted, explicitly approved body bytes |
| `Response` | Buffered result whose transport body the library has closed |
| `StreamResponse` | Caller-owned `io.ReadCloser` returned on success |
| `DeliveryError` | Status, attempt count, elapsed time and safe causes after a failed delivery |

Construct with `New`, then create a builder with `Request(method, path)`,
`RequestValue(method, path)` or a verb helper. Choose `Preview` for structure
or `Prepare` for approved values before deciding whether to deliver. Call `Send` or `SendStream` separately to
start delivery. Each exit reads a snapshot of client settings, and a delivery
attempt resolves path, query, body, and metadata before entering its middleware
and transport. Both delivery methods return a nil response on failure.
[Caller examples](../README.md)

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
