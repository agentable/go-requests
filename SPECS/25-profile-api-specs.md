# Client profiles

`Profile` expresses a coherent client identity as construction-time options. A
profile may contribute default headers, ordered headers, protocol preferences,
and fingerprint hooks.

Profiles are not request builders. They configure reusable client defaults before requests are created.

## Contract

The profile contract is:

```go
type Profile interface {
	Name() string
	Options() []Option
}
```

`WithProfile(profile)` applies the returned options in order during `New` or `Clone`. If a profile option fails, construction fails with profile context.
A nil or typed-nil profile is invalid and returns `ErrInvalidConfigValue` instead of panicking. Nil entries in extension profile option lists are ignored, matching root functional-option composition.

TLS options on fingerprint profile constructors capture a standard shallow
`tls.Config.Clone` when the profile option is applied. Delayed profile
application MUST NOT retain or mutate the caller's top-level config pointer.
Referenced collaborators retain the ownership rules defined in
`SPECS/20-client-api-specs.md`.

HTTP/3 is intentionally outside the profile contract. Its extension returns a
closable transport handle that callers pass to `WithTransport`, keeping QUIC
transport ownership visible at the call site.

## Fingerprint Configuration Ownership

Fingerprint profiles install `WithTLSHandshake` after establishing TLS defaults.
The root binds dialing and TLS config to each standard transport; the extension
owns the uTLS preset, config translation, connection-state adapter, and lazy
session cache. Clones may share the thread-safe cache, but use their own effective
TLS enablement, dialer, trust policy and connection pools. Reapplying all profile
options during Clone is forbidden because it would overwrite later caller choices.

Fingerprint handshakes return `ErrInvalidConfigValue` when the effective TLS
configuration has a `VerifyConnection` callback. This callback requires the
standard TLS transport, which supplies its native connection state.

The uTLS preset owns the supported groups and key shares sent in ClientHello.
The preset extensions determine the wire groups even when the caller sets
`tls.Config.CurvePreferences`. Use the standard TLS transport to enforce an
explicit curve allowlist. For a managed client, `WithTLSHandshake(nil)` after the
profile restores standard TLS. For a raw client, set
`TLSClientConfig.CurvePreferences` on a standard `http.Transport`.

Use `WithProfile(fingerprint.Chrome())` after any whole-client or transport
replacement. The standalone `fingerprint.ConfigureTransport` helper mutates and
captures exactly the supplied standard transport: apply it after the final raw
clone and reapply it after subsequent raw clones. Configuring a raw transport
before `WithTransport` / `WithHTTPClient` does not create managed rebinding;
requests clients should use the profile integration instead.

Both paths dial through the active `DialContext`, then `Dial`, then the
standard dialer. A nil connection returns `ErrInvalidConfigValue`. A positive
`TLSHandshakeTimeout` starts after dialing succeeds. Zero keeps the caller's
context as the only handshake limit. A failed or canceled handshake releases
the connection.

TLS dial-hook scope and callback lifetime boundaries are defined by
[SPECS/20-client-api-specs.md](20-client-api-specs.md#custom-tls-handshakes).

## Scope

Profiles MAY contribute:

- default headers
- ordered headers
- protocol preferences such as HTTP/2
- TLS fingerprint configuration in extension modules

Profiles MUST NOT apply request-local state. Request-local headers and ordered headers continue to override profile defaults according to `SPECS/21-request-builder.md`.

## Package Boundary

The root package defines the profile interface and option only. Concrete
profiles SHOULD live in small identity extension packages such as `browser` and
`fingerprint`, so root APIs stay stable and do not accumulate browser-version
or fingerprint dependency details. Protocol transports with an independent
close lifecycle MUST expose that lifecycle directly rather than hide it behind
a profile.

Fixed browser header profiles in the `browser` module MUST name the browser major version they emit, such as `Chrome145` or `Firefox148`. Auto-style fingerprint profiles in the `fingerprint` module may stay unversioned when the exact ClientHello version is controlled by the uTLS dependency.

## Forbidden

- Do not expose browser version details as root package methods.
- Do not use unversioned names for fixed browser header identities.
- Do not make profile application per-request.
- Do not use profile as a general mutation hook.
- Do not hide a closable transport behind a profile.
- Do not silently change TLS verification defaults from a profile.

## Contract Invariants

- Profiles are client-level only.
- Profile errors surface through `New` or `Clone`.
- `WithProfile` preserves construction-time option ordering.
- Unsupported profile/option combinations fail rather than partially applying or changing protocol.
- Request-local metadata overrides profile defaults.
