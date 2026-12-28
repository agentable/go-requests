# Working on go-requests

Follow a request from a reusable `Client` through its `RequestBuilder` to
inspection or delivery. Start with the [consumer examples](README.md)
and [request lifecycle](SPECS/00-overview.md).

## Run checks

Use Go 1.27.5 across the root, `browser`, `fingerprint`, and `http3` modules.
Run commands from the repository root.

[`task help`](Taskfile.yml) lists the available tasks. `task fmt:check` checks
formatting without rewriting Go files. Use `task verify` for the root module and
`task verify:all` to include the extensions.

| Scope | Command |
| --- | --- |
| Buffered response limits | `go test -run '^TestBufferedResponseBodyLimit$' .` |
| Root race tests and lint | `task test` and `task lint` |
| Root and extensions together | `task verify:all` |
| Standalone module checks | `GOWORK=off task verify:all` |
| Extension tests with the published root pin | `GOWORK=off task test:published` |
| Dependency upgrades | `task deps:update` |

Check `go env GOWORK` before testing shared changes. The local `go.work` is
ignored by Git. It must include all four modules to exercise local changes
together. With `GOWORK=off` the extensions use the root version in their
manifests. Keep local replacements out of those manifests.

`task test:all` runs `go mod tidy` in every module. `task verify:all` also
formats sources. Check the diff before and after these commands.

## Trace a change

1. Check `git status --short` and preserve unrelated work. Read the affected
   contract, exported method, and nearest caller or test.
2. Reproduce the behavior through the public request API with a local HTTP or
   protocol server. Include cancellation, retries, redirects, and cleanup
   where they affect the result.
3. For implementation patterns, consult the relevant projects in `.references/`.
   Use `resty` for client and middleware design, `lathe` for inspection,
   `req` for ordered headers, and `go-retryablehttp` for retry loops.
4. Change the smallest owning layer. During development, run only focused checks for the affected module or request path. Run the full test suite and verification with `task verify:all` only at the end of the task, before reporting completion. Update runnable examples when public behavior changes.

## Find the owner

| Contract | Files |
| --- | --- |
| [Client, TLS, proxy and redirects](SPECS/20-client-api-specs.md) · [Defaults](SPECS/30-defaults.md) | `client.go`, `client_option.go`, `transport.go`, `tls.go`, `proxy.go`, `redirect.go` |
| [Request building and inspection](SPECS/21-request-builder.md) | `request.go`, `metadata.go`, `ordered_headers.go`, `body.go`, `plan.go`, `preview.go`, `prepare.go`, `disclosure.go` |
| [Middleware](SPECS/40-middleware-architecture-specs.md) · [Retries and cancellation](SPECS/41-delivery.md) | `middleware.go`, `delivery.go`, `retry.go` |
| [Buffered responses](SPECS/22-response-api-specs.md) · [Streams](SPECS/23-streaming-api-specs.md) | `response.go`, `stream_response.go`, `stream.go` |
| [Logging](SPECS/24-logging-api-specs.md) · [Profiles](SPECS/25-profile-api-specs.md) · [Integration](SPECS/31-public-surface-decisions.md) | `logger.go`, `profile.go`, `adapter.go`, `browser/`, `fingerprint/`, `http3/` |

## Keep the lifecycle explicit

- Put reusable defaults on `Client` and per-request state on a single-owner
  builder. Route arbitrary methods through `Request(method, path)`.
- Share static request facts. Keep `Preview` and `Prepare` detached and
  non-consuming. Reserve body materialization, auth, middleware, and transport
  for delivery.
- Require explicit approval for disclosing values. Bound retained body bytes
  and preserve header and form occurrences alongside ordering preferences.
- Select one body. Keep replay with its source. Borrow encoder readers and
  multipart parts. Honor the close contract of raw `io.ReadCloser` sources.
- Close buffered bodies in the library. Transfer a successful stream to the
  caller and report late cleanup errors from `StreamResponse.Close`.
- Count redirect hops after the initial request. Test the exact limit and
  the next hop within one delivery attempt.
- Use `ParseRetryAfter` with a fixed clock in boundary tests. Call `Backoff`
  only when it supplies the delay.
- Use `Client.CloseIdleConnections` for client-owned standard pools. Leave
  the shared default and borrowed transports to their owners.
- Apply managed TLS to standard transports. Preserve the effective first-hop
  dialer, timeouts, and TLS settings when cloning. Keep uTLS and QUIC optional.
- Wrap causes with `%w` and preserve error classification. Keep credentials,
  URL userinfo, headers, cookies, bodies, and personal data out of diagnostics.
- Reuse `net/http` and existing helpers. Test observable behavior. Avoid code
  or checks whose only purpose is to repeat specification prose.

## Dependency defects

Report the dependency and version, trigger, expected and actual behavior,
sanitized errors, and possible remedy in `reports/<dependency-name>.md`.
Route the defect to its maintainer and continue independent work. Avoid
reimplementing the dependency locally.

## Releases

Follow the [coordinated release procedure](docs/RELEASE.md) for pinning, checksum
verification, the atomic push, and published checks. Once a pin refers to an
unpublished root, defer tidy and standalone checks until publication.

## Agent skills

| Skill | When to use |
| --- | --- |
| [code-simplifying](.agents/skills/code-simplifying/SKILL.md) | Simplify names and control flow without changing behavior. |
| [modernizing](.agents/skills/modernizing/SKILL.md) | Use language and standard library features supported by the module's Go version. |
| [go-best-practices](.agents/skills/go-best-practices/SKILL.md) | Check Go naming, error handling, interfaces, and tests. |
| [code-review](.agents/skills/code-review/SKILL.md) | Review the diff for correctness, regressions, and missing tests. |
