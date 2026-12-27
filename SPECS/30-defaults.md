# Client defaults

Callers inherit standard HTTP behavior wherever they omit a policy. The tables specify the value each caller observes and the reason it applies.

## Construction

| Field | Default | Why |
|---|---|---|
| `New()` options | none applied | Lets callers compose the smallest meaningful client while still receiving construction errors. `New()` and `New(WithBaseURL("..."))` are both valid. |
| underlying `*http.Client` | `&http.Client{}` | Keeps transport, timeout, cookie jar, and redirect behavior on standard-library defaults until callers opt in. |

## Timeouts

| Field | Default | Why |
|---|---|---|
| `http.Client.Timeout` | `0` | Zero passes through to `net/http`'s "no timeout" behavior. We deliberately do not impose a 30 s default: many call sites already use `context.WithTimeout`, and adding a hidden ceiling would surprise long-poll, SSE, and large-download users. Callers who forget to set a timeout are no worse off than they would be using `net/http` directly. |
| `WithDialTimeout` | not applied | Dial timeout is only configured when the caller explicitly sets it; otherwise the underlying `http.Transport` default applies. |
| `WithTLSHandshakeTimeout` | not applied | Same passthrough rule. |
| `WithResponseHeaderTimeout` | not applied | Same passthrough rule. |
| `WithIdleConnTimeout` | not applied | Same passthrough rule. |
| `RequestBuilder.Timeout` | `0` (no per-request deadline) | Per-request timeout layered onto the caller's `ctx` only when set; `ctx`'s own deadline is preserved otherwise. |

Negative client and request-local timeout values are invalid configuration;
they do not change the zero-value default.

## Retries

| Field | Default | Why |
|---|---|---|
| `RetryPolicy.Max` | `0` (no retries) | Retries are opt in. Defaulting to >0 would silently re-send POSTs, PUTs, and PATCHes when the body happens to be replayable; that is not a safe assumption to bake into a primitive. |
| `RetryPolicy.Backoff` | `ConstantBackoffStrategy(1*time.Second)` | Always populated so callers who set `Max` without thinking about backoff still get a sane delay between attempts. The delay gives a recovering server time between attempts. |
| `RetryPolicy.ShouldRetry` | `DefaultRetryIf` | Retries timeout-classified errors, errors containing `*net.OpError`, 408, 429, and 5xx except 501. Deterministic TLS verification errors are not retried. Callers who want stricter behavior must override. |
| `RetryPolicy.IgnoreRetryAfter` | `false` | A 429 or 503 response with exactly one [valid Retry-After](41-delivery.md#retry-after-handling) supplies the delay. Otherwise the client calls `Backoff`. |
| Body replay | auto-snapshot for `*bytes.Buffer` and `ReadAt+Seek+Size` readers | The library opts callers into replay safely (buffer if cheap, refuse otherwise) instead of silently re-sending unreplayable streams. |

Negative client and request-local retry counts are invalid configuration; they
are not another spelling for the zero-retry default.

## Buffered Responses

| Field | Default | Why |
|---|---|---|
| `RequestBuilder.MaxResponseBodyBytes` | `0` (unlimited) | Matches the existing complete-buffer behavior until a caller supplies a ceiling for one request. Different request jobs can choose different limits without adding reusable client state. |

## TLS

`WithTLSHandshake` is opt-in; no managed handshake is installed by default.
When installed, it observes the active standard transport TLS config and handshake
timeout. A fingerprint profile supplies its uTLS handshake through this option.

| Field | Default | Why |
|---|---|---|
| TLS config | `nil` (Go default `tls.Config`) | Passthrough to `crypto/tls`. The Go standard library already defaults to a safe configuration; we do not override it. |
| Internally created `tls.Config` | `MinVersion: tls.VersionTLS12` | When the library has to construct a TLS config because the caller supplied SNI, certificates, or CA material through client helpers/options, it pins TLS 1.2 as the floor. Callers supplying their own `tls.Config` choose their own floor. |
| `WithClientCertificate` | not applied | mTLS is opt in. File-loading errors fail construction instead of being logged and ignored. |
| `WithTLSServerName` | not applied | SNI defaults to the request host. Only set when callers need a different value. |

## Redirects

| Field | Default | Why |
|---|---|---|
| `http.Client.CheckRedirect` | unset | `net/http` controls redirects. Use [WithRedirectPolicy](20-client-api-specs.md#redirect-policy) with `NewProhibitRedirectPolicy`, `NewAllowRedirectPolicy(n)` or `NewHostRedirectPolicy` for explicit controls. |

## Proxy

| Field | Default | Why |
|---|---|---|
| Proxy | `http.ProxyFromEnvironment` through the nil/default transport | Default passthrough matches `net/http`. Standard transport options clone `http.DefaultTransport`, so changing an unrelated field does not change proxy behavior. Callers use `WithoutProxy()` for explicit direct delivery. |
| Bypass list | empty | Bypass rules are explicit through `WithProxyBypass`. |

## Codecs

| Field | Default | Why |
|---|---|---|
| `JSONEncoder` / `JSONDecoder` | private client-local `JSONEncoder` / `JSONDecoder` (`encoding/json/v2`) | Always populated so `JSON` / `DecodeJSON` work without ceremony. Callers can swap encoder/decoder with construction options. |
| `XMLEncoder` / `XMLDecoder` | private client-local `XMLEncoder` / `XMLDecoder` | Same. |
| YAML | Disabled | Use `WithYAMLEncoder` and `WithYAMLDecoder` with the optional `yamlcodec` package or custom implementations. Missing codecs return `ErrUnsupportedContentType`. |

Encoder implementations own payload production through `Encode`; typed body
helpers own their wire `Content-Type`.

## Headers, Cookies, Body

| Field | Default | Why |
|---|---|---|
| default headers | nil | No default headers. Callers add `User-Agent`, `Accept`, etc. explicitly. |
| ordered header intent | nil | Ordered header intent is opt in; standard transport semantics apply otherwise. |
| `http.Client.Jar` | nil | No cookie persistence by default. `WithSession()` enables a `cookiejar.Jar`. |
| Content-Type inference | none | Request bodies must be explicit: typed helpers set their own content type, while raw/stream bodies may omit it. The library no longer guesses from Go value shape. |

## Connection Pool

| Field | Default | Why |
|---|---|---|
| `WithMaxIdleConns` / `WithMaxIdleConnsPerHost` / `WithMaxConnsPerHost` | not applied | Transport pool sizing only changes when the caller explicitly opts in. |

## Logger

| Field | Default | Why |
|---|---|---|
| logger | nil | The library is silent by default. A nil-check in every emit site keeps the hot path zero-cost. Callers who want logs supply a logger via `WithLogger`. |

## HTTP/2 and HTTP/3

| Field | Default | Why |
|---|---|---|
| `WithHTTP2` | not applied | The Go standard library already negotiates HTTP/2 over TLS by default; this option is a manual override for callers who want explicit HTTP/2 transport. |
| HTTP/3 | not enabled | HTTP/3 is opt in through an explicit caller-owned transport. The core does not link `quic-go`, and the caller closes the transport after every user is done. |

## Profiles

| Field | Default | Why |
|---|---|---|
| `WithProfile` | not applied | Browser-like headers and uTLS fingerprints are opt in via `Profile`. The core has no implicit identity. |

## Stability Rules

- Adding a new default value where today there is none is a contract change. It
  must be called out in release notes and must preserve the existing behavior
  unless the change is explicitly desired.
- Removing or renaming a row is a contract change that must follow the release
  policy and appear in release notes.
- This document is the source of truth when reviewing a PR that changes `newClient`, a `With*` option, a `Default*` constructor, or a passthrough behavior.
