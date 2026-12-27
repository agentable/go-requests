# Reusable client configuration

`Client` owns reusable HTTP configuration. This spec defines construction, persistent defaults, transport policy, proxy and redirect controls, and the rules that apply before a request becomes a `RequestBuilder`.

## Construction

The package construction contract is:

```go
func New(opts ...Option) (*Client, error)
func (c *Client) Clone(opts ...Option) (*Client, error)
```

`New` applies options in order and returns the first option error. `Clone` copies
the current client defaults, applies options through the same validation path,
and returns a new client. After all options run, the complete configuration is
validated once so option order does not change final-state validity. Invalid
base URLs, invalid numeric values, invalid proxy URLs, profile option errors,
and file-loading failures from certificate options fail during construction or
cloning. A caller that receives a non-nil `*Client` receives a validated client.

A non-empty base URL MUST be an absolute hierarchical URL with a scheme and
host, and MUST NOT contain a fragment. Base URL query values are valid reusable
defaults when they parse according to `net/url`; malformed query syntax fails
construction. Valid values are combined with request-path and builder query
values during dispatch. With the nil/default transport or a standard `*http.Transport`, the
base scheme MUST be HTTP or HTTPS. A custom `http.RoundTripper` MAY support
another absolute hierarchical scheme. This scheme rule observes the final
transport, regardless of option order.

Construction errors that carry a URL omit userinfo, query values, and
fragments from their diagnostic text while preserving standard wrapped causes
and package error classification.

Invalid or typed-nil auth, nil middleware, nil or typed-nil cookie jars,
typed-nil codecs, loggers, transports, and local addresses, empty/nil redirect
policies, and PEM input containing no certificates also fail construction with
`ErrInvalidConfigValue`. Plain nil keeps each option's established vocabulary:
codecs remain invalid, while logger, transport, and local address clear their
configured value. Option-local invalid values are rejected before installation;
final validation runs on the disposable new or cloned client, so a failed
`Clone` does not mutate the base client.

> **Why**: Construction is a trust boundary. A client should either be valid and
> ready to create requests, or construction should return an error the caller can
> handle.
>
> **Rejected**: Constructors or fluent options that hide validation failures in
> logs, best-effort mutation, or later request-time surprises.

## Persistent Defaults

The full audit of every effective default value applied by `New` (and the
rationale behind each) lives in [`SPECS/30-defaults.md`](30-defaults.md).
Changes to any default value listed there are contract changes.

A `Client` MAY define reusable defaults for:

- base URL
- headers
- ordered headers
- cookies
- authentication
- profile-applied identity defaults
- retry policy
- codecs for JSON, XML, and optional YAML
- logger
- transport and timeout settings

`RequestBuilder` dispatch applies these defaults. The metadata precedence and
cookie-merge rules are owned by
[`SPECS/21-request-builder.md`](21-request-builder.md).
Client defaults are not mutated through public runtime setters; callers derive
a modified client with `Clone(opts...)`.

`WithBaseURL(string)` remains the ordinary legacy configuration entry and its
base URL pathname, query, and userinfo data are private in
`RequestPreparation`; base URL fragments remain rejected during construction.
The initial `RequestPreparation` contract
does not add a disclosure-aware base URL option: base URL provenance is a client
configuration concern, and there is no repository owner callsite that justifies
freezing another public option. `GetBaseURL` remains the explicit configuration
escape hatch and is outside the preparation projection. Structural scheme and
authority facts are a narrow safety exception and may still follow the existing
`RequestPreview` policy (authority excludes userinfo), but Prepare never publishes
base URL pathname, query, or userinfo data merely because the client was
configured with a string.

`WithHeaders(http.Header)` captures a clone when the option is applied. A nil
header is an empty default set, and later mutation of the caller's map or value
slices cannot change the client. `Client.Clone` owns another independent header
copy.

`WithCookieJar(http.CookieJar)` accepts any non-nil implementation of the
standard interface and installs it by identity. The jar remains a borrowed
collaborator; callers own its concurrency safety and lifecycle. `WithSession`
preserves an existing standard cookie jar instead of replacing it.
For `WithHTTPClient` and `WithSharedHTTPClient`, a nil `Jar` disables cookie
storage. Both options borrow a valid jar and reject a typed-nil jar with
`ErrInvalidConfigValue` during construction or cloning.

Ordered headers preserve caller-specified insertion order as request intent. `HeaderOrder` stores a slice of `HeaderField` values. The first occurrence determines name spelling and position. Later occurrences append their values case-insensitively. Default `net/http` transports preserve header semantics but do not guarantee wire order; wire-order delivery is only guaranteed by transports that explicitly support ordered-header metadata.

## Transport and Timeout Policy

`Client` owns the underlying `http.Client` and transport-level configuration:

- `WithTimeout` sets the default `http.Client.Timeout`.
- `WithTransport` and `WithHTTPClient` replace the underlying transport or client; `WithHTTPClient(nil)` is invalid. `WithHTTPClient` copies the client value and clones its standard transport; the jar, redirect callback and custom transports retain their identity. Subsequent options do not change the supplied client.
- `WithTransport` clones a standard `*http.Transport` when the option is applied,
  keeping configuration and connection pools independent. Referenced callbacks
  and TLS collaborators retain standard shallow-clone semantics. Clone may
  initialize source protocol defaults; later options do not configure the source.
- A non-standard `WithTransport` value is borrowed. The caller owns its lifecycle
  and concurrency safety and MUST NOT mutate or close it while this client, its
  clones, its snapshots, or their requests may still use it.
- `WithHTTP2` enables HTTP/2 on the active `*http.Transport` and reports configuration errors during construction.
- When a standard transport option first needs a writable `*http.Transport`, it clones `http.DefaultTransport` and changes only the option's named concern. Unrelated `net/http` proxy, dial, timeout, pooling, and HTTP/2 defaults remain intact.
- `WithDialTimeout`, `WithResolver`, `WithDialContext`, `WithLocalAddr`, `WithTLSHandshakeTimeout`, `WithResponseHeaderTimeout`, `WithMaxIdleConns`, `WithMaxIdleConnsPerHost`, `WithMaxConnsPerHost`, and `WithIdleConnTimeout` apply only when the underlying transport is a `*http.Transport`; construction fails with `ErrInvalidTransportType` when they cannot apply.
- Root TLS and session options also apply only to the nil/default or active `*http.Transport`. They return `ErrInvalidTransportType` instead of replacing or partially configuring a custom transport.
- HTTP/2 enablement configures the active `*http.Transport` instead of replacing it, preserving proxy, dialer, resolver, local address, TLS, timeout, and connection-pool settings.
- Resolver and local-address configuration use `net` package types only.
- `WithHTTPClient` MUST be applied before transport-mutating options such as `WithProxy` or `WithDialTimeout`, because replacing the client discards earlier transport mutations.

`WithDialTimeout(d)` gives the active `DialContext` an additional deadline
when `d` is positive. The earlier parent deadline still applies. Repeating
the option replaces the previous duration, including on a clone. Zero removes
the extra deadline and preserves the underlying dialer and its own limits.
A transport with only the legacy `Dial` callback cannot accept a deadline.
Supply a `DialContext` or construction with a positive timeout returns
`ErrInvalidConfigValue`. Replacing the client or transport discards earlier
dialer, resolver, local address and dial timeout settings.

`WithHTTP2()` enables explicit HTTP/2 transport configuration during construction.

Profiles are applied at the client layer through `WithProfile`. They contribute
construction options such as headers, ordered headers, protocol preferences,
and fingerprint hooks as reusable defaults. Request-local metadata still
overrides profile-applied defaults. HTTP/3 is not a profile: its extension
returns an explicit caller-owned transport for `WithTransport`. Root transport
options that require `*http.Transport` fail with `ErrInvalidTransportType` when
applied to HTTP/3 or another incompatible custom transport.

### Idle connections

`Client.CloseIdleConnections()` releases idle connections in the client's
own `*http.Transport`. Options such as `WithoutProxy` create a private pool.
Explicit standard transports supplied through `WithTransport` or
`WithHTTPClient` are cloned. `WithSharedHTTPClient` copies the client while
borrowing its pool. `Client.Clone` respects that choice. `AsHTTPClient`
always copies a configured standard transport. Only the owner can close
the borrowed pool through its original client. Transport-modifying options
return `ErrInvalidTransportType` while sharing.

The call leaves traffic in progress untouched and the client remains usable.
Callers still close every successful stream. With a nil transport the method
leaves `http.DefaultTransport` alone. It also skips borrowed custom transports,
including HTTP/3, even if they expose their own idle connection cleanup method.

## TLS and HTTP/2

`Client` owns TLS configuration and certificate material through its active
standard transport. Incremental TLS options start from that transport's current
TLS configuration, including settings injected by WithTransport or WithHTTPClient.
Replacing the transport replaces this source; custom transports expose no root
TLS settings:


- `WithTLSConfig`, `WithInsecureSkipVerify`, `WithCertificates`, `WithClientCertificate`, `WithTLSServerName`, `WithRootCertificate`, and `WithRootCertificateFromString` configure client-level TLS state.
- `WithTLSConfig` captures `tls.Config.Clone()` when the option is applied. This
  gives the client an independent top-level config but deliberately preserves
  the standard library's shallow-clone semantics for referenced slices, maps,
  callbacks, certificate pools, session caches, key loggers, private keys, and
  parsed certificate leaves. Callers MUST NOT mutate those referenced values
  while the client may use them.
- `WithTLSConfig(nil)` clears TLS state, including injected settings,
  and assigns nil to the active standard transport's `TLSClientConfig`. If HTTP/2
  remains enabled, its ALPN configuration may materialize a fresh TLS config. It is
  still a root transport option and fails on a custom non-`*http.Transport`
  instead of leaving client state and live transport state inconsistent.
- `WithCertificates` additionally owns copies of the certificate slice, DER
  bytes, supported-signature slice, OCSP staple, and SCT bytes. Private keys and
  parsed leaves remain borrowed opaque collaborators.
- `WithHTTP2()` configures HTTP/2 on the existing or default `*http.Transport`; custom non-`*http.Transport` implementations fail with `ErrInvalidTransportType`.
- `WithSession` creates a cookie jar and TLS client session cache when missing.
- `WithSession` is atomic: if the active transport cannot use the TLS session config, construction fails before installing the jar or cache.
- File-loading construction options such as `WithClientCertificate` and `WithRootCertificate` return errors from `New` when files cannot be loaded.
- Root certificate options also reject readable input that contains no valid PEM certificates; they do not log and continue with an empty pool.

`WithSession` MUST NOT replace an existing cookie jar or `TLSConfig.ClientSessionCache`.

`GetTLSConfig` reads the effective standard transport TLS settings (nil for a
custom transport). `GetTLSConfig` and `Client.Clone` return or retain another standard shallow
`tls.Config.Clone`. They do not expose the client's top-level config pointer and
do not claim to deep-copy opaque collaborators.

> **Why**: TLS policy is connection-level state, so it belongs on the client instead of on individual builders.
>
> **Rejected**: Per-request TLS mutation and constructors that silently mix transport and request concerns.

## Custom TLS Handshakes

```go
func WithTLSHandshake(func(context.Context, net.Conn, *tls.Config) (net.Conn, error)) Option
```

This option is for TLS extensions such as fingerprint profiles. It applies to
standard transports through `DialTLSContext`: direct HTTPS and TLS to an HTTPS
proxy. It does not replace target TLS after CONNECT/SOCKS or in HTTP/3. Incompatible custom
transports fail construction with `ErrInvalidTransportType`, including when
clearing the hook.

The root owns dialing and binding to the active transport. It uses that
transport's DialContext, then Dial, then a standard dialer as available. The
callback receives the connected socket and a non-nil standard shallow TLS clone;
an empty ServerName is filled with the target host, including IP addresses.
The callback must support concurrent calls, honor its context, complete the
handshake, and return a TLS wrapper of the input connection. ALPN requires a
connection exposing `ConnectionState() tls.ConnectionState`. It must not retain
or close a failed input: root closes it on error, cancellation, timeout, or an
invalid nil/typed-nil result. Successful connections belong to net/http.
Callbacks must not open unrelated connections or capture mutable transport
configuration; the config parameter supplies the effective per-connection view.

`TLSHandshakeTimeout` limits only the handshake by deriving a context after
successful dialing. Zero means no additional timeout. Cooperative callbacks
return on cancellation; ignoring context is unsupported. Timeout errors remain
classifiable by `IsTimeout`. Invalid connections return `ErrInvalidConfigValue`.

`Clone` and `AsHTTPClient` rebind managed callbacks to the copied standard
transport, with independent connection pools. Later TLS and dial options use
that copy's effective settings. Callback-owned collaborators may remain shared.
Request snapshots reuse the existing transport and pool.

`WithTLSHandshake(nil)` clears both TLS dial hooks and the managed selection,
restoring standard TLS rather than reviving a previous callback. Replacing the
whole transport/client through `WithTransport` or `WithHTTPClient` clears the
managed selection; the new input's own callback fields retain ordinary standard
shallow-copy semantics. Apply the TLS profile or handshake after replacement.

A raw `http.Transport.Clone` does not retain managed rebinding metadata. Derive
through `Client.Clone` before exporting with `AsHTTPClient` when further managed
copies are needed. Arbitrary callbacks supplied inside a raw transport are not
promised deep-copy or rebinding behavior.

## Proxy Policy

Proxy configuration belongs on `Client`:

- `WithProxy`, `WithProxyBypass`, `WithProxyFromEnv`, `WithProxies`, and `WithProxySelector` affect transport delivery and return errors when validation fails.
- `WithoutProxy` clears any configured proxy while constructing or cloning a client.
- With no explicit proxy option, the nil/default transport follows `http.ProxyFromEnvironment`. `WithoutProxy` materializes a standard transport with `Proxy == nil` for explicit direct delivery.
- `WithProxies` and selector-based proxy functions apply per transport attempt, including retry attempts.
- Explicit proxy URLs accept only `http`, `https`, and `socks5` schemes.
- Explicit proxy URLs require a host. Malformed proxy diagnostics classify as `ErrInvalidConfigValue` without exposing URL userinfo.

## Redirect Policy

Redirect policy belongs on `Client` through `WithRedirectPolicy` and the `RedirectPolicy` interface.

The built-in policies are:

- `NewProhibitRedirectPolicy`
- `NewAllowRedirectPolicy`
- `NewHostRedirectPolicy`

Multiple redirect policies MAY be composed in one `WithRedirectPolicy` call. They run in argument order and the first error stops redirect processing.

`NewAllowRedirectPolicy(n)` permits up to `n` redirects after the initial
request. For `/a → /b → /c`, limits 0, 1 and 2 stop at `/a`, `/b` and `/c`
respectively. At limits 0 and 1, delivery returns a nil response and a
`DeliveryError` matching `ErrTooManyRedirects` with the rejected redirect's
status. Limit 2 reaches the final response. Without retries all three
outcomes report one [attempt](41-delivery.md#delivery-outcomes).
With a positive limit, calling `Apply` without an initial request in `via`
returns `ErrRedirectNotAllowed` because the origin cannot be checked.

Policies only admit, reject, or limit redirects and apply the package's
credential-forwarding rule. `net/http` exclusively constructs each redirect
request, including method, body, `GetBody`, Referer, Cookie, and payload-header
transitions.

`NewAllowRedirectPolicy` retains sensitive credentials from the initial request
only when the target has the same scheme, canonical hostname, and effective
port. Hostname comparison canonicalizes IDNA names and parsed IP literals;
omitted HTTP and HTTPS ports mean 80 and 443. A hostname, scheme, or effective
port change removes Authorization, proxy authorization, and explicit cookie
headers. Cookie Jar values remain owned by `net/http` and follow their domain,
path, and secure scope.

## `net/http` Integration

`AsHTTPClient()` returns a caller-owned `*http.Client` snapshot of the current
underlying timeout, cookie jar, redirect callback, and transport. The client
value, a standard `*http.Transport`, and its top-level `tls.Config` are copied.
Custom transports, the cookie jar, redirect callback, and values referenced by
TLS configuration retain their identity.

When a custom transport is shared by a client, clone, or snapshot, every such
consumer shares the caller's external transport lifecycle. No implicit close,
reference count, or ownership transfer occurs.

The snapshot does not apply the requests base URL, headers, cookies outside the
jar, auth, ordered metadata, middleware, retries, codecs, response buffering,
streaming, or decoding helpers. The receiving caller or SDK owns request
preparation and response handling. A transport-only integration MAY pass
`AsHTTPClient().Transport`, using `http.DefaultTransport` when it is nil; this
carries transport configuration only.

`UnsafeHTTPClient` remains the live mutable escape hatch. It is not a snapshot,
and callers that mutate it own synchronization and consistency risk.

Direct requests through these integration points inherit standard transport response semantics. A declared representation length on a bodyless response describes the selected representation. A genuinely truncated payload remains a read error.

## Forbidden

- Do not ignore errors returned by `New`.
- Do not add public runtime setters for client defaults; derive modified clients with `Clone(opts...)`.
- Do not expect `*http.Transport`-specific timeout and pool options to mutate a custom non-`*http.Transport` transport.
- Do not use `AsHTTPClient` to carry requests metadata or middleware into another request owner.

## Contract Invariants

- All reusable configuration lives on `Client`.
- Constructor behavior and validation expectations are explicit.
- Proxy and redirect policy are defined as client-level concerns.
- `WithProxy` errors surface through `New`.
