# Public API decisions

## Construction and body language

`New(opts...)` and `Client.Clone(opts...)` validate options during construction.
Verb helpers and `Request(method, path)` pass private templates to
`RequestValue(method, path)`. The method and template are fixed at construction.
The method-first form follows standard HTTP call sites. Client-level options
belong to construction and cloning, while delivery overrides belong to each
builder. [Client API](20-client-api-specs.md) · [Builder API](21-request-builder.md)

Typed body methods name the encoding and generated media type. Text, byte,
reader, form and multipart helpers make ownership visible. Configure each
client's codecs through `With*Encoder` and `With*Decoder`. `Encoder` owns
encoding and typed body helpers own the wire media type. Instance-owned
configuration prevents one caller from altering unrelated clients.
[Body selection](21-request-builder.md#body-selection-and-encoding)

## Inspection and delivery

`Preview` provides structure for a caller deciding whether to send. `Prepare`
adds explicitly approved values under a retained-body-byte budget. Both return
detached projections so review cannot accidentally invoke delivery or take
ownership of a body source. The builder spec owns disclosure, privacy, and
error classifications. [Request builder](21-request-builder.md)

Select buffered ownership with `Send` and streaming ownership with
`SendStream`. Buffered helpers give callers copies of bytes and headers.
A stream implements `io.ReadCloser` and shares its close operation with
`Raw().Body`. A failed send returns a nil response.
Use one `RetryPolicy` for retry count, backoff, condition, and Retry-After
behavior. A request policy takes precedence over the client policy.
[Buffered response](22-response-api-specs.md) · [Streaming](23-streaming-api-specs.md) · [Retrying](41-delivery.md)

## Transport and integration

Standard transports are cloned. Other transports remain caller-owned and may
be shared by clients, clones, and snapshots. The caller closes a closable
transport after its clients and in-flight requests are done.

The managed TLS hook binds to each client-owned standard transport. Clones
rebind it to their dialer and TLS settings, since Go's transport copy preserves
function closures. The optional fingerprint module owns its uTLS
implementation, and the client spec owns first-hop scope, handshake timeout,
and error cleanup. [Client TLS](20-client-api-specs.md#custom-tls-handshakes)

| Escape hatch | Ownership |
| --- | --- |
| `AsHTTPClient` | Return a caller-owned standard-client snapshot. Request metadata and middleware belong to builder dispatch |
| `UnsafeHTTPClient` | Expose the live client for callers that own synchronization |
| `Response.Raw` and `StreamResponse.Raw` | Expose standard response state. A caller that mutates it owns the effects |
| `GetTLSConfig` | Return a shallow TLS clone for the active standard transport. Collaborators retain the standard library's reference semantics |
| `RoundRobinProxies` and `RandomProxies` | Construct selectors for `WithProxySelector` |
