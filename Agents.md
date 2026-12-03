# go-requests agent guide

`github.com/agentable/go-requests` is a fluent HTTP client over `net/http`.
Use Go 1.27.4 exactly across the root, `browser`, `fingerprint`, and `http3`
modules. [Consumer examples](README.md)

## Commands

Run from the repository root.

```bash
task deps:update
task test
task lint
task verify:all
GOWORK=off task verify:all
GOWORK=off task test:published
```

Use the workspace gate for changes to local root and extension source. Use the
workspace-disabled gates to verify the released graph. Extension manifests pin
the coordinated root version without local replacements. Follow the published
checksum and atomic push sequence for a new version. [Release procedure](RELEASE.md)

## Architecture

| Boundary | Owner |
| --- | --- |
| Shared settings, request snapshots, standard transport | `client.go`, `client_option.go`, `transport.go`, `tls.go` |
| Builder state, ordered metadata, body selection | `request.go`, `request_metadata.go`, `ordered_headers.go`, `body.go` |
| Structural and disclosure-aware inspection | `request_plan.go`, `request_preview.go`, `prepare.go`, `request_value.go` |
| Delivery, replay, and response ownership | `delivery.go`, `retry.go`, `response.go`, `stream.go` |
| Optional browser profiles, uTLS handshakes, and QUIC | `browser/`, `fingerprint/`, `http3/` |

## Agent workflow

1. Choose the [request lifecycle contract](SPECS/00-overview.md) for the affected exit. Trace its exported method through request construction and the nearest caller or behavior test.
2. Use matching local reference code for design evidence. Check Resty for
   client and middleware patterns, Lathe for no-send projections,
   `req` for ordered header behavior, and `go-retryablehttp` for retry loops.
3. Implement in the owning layer and preserve unrelated canonical changes.
4. Reproduce regressions through the public request path with local HTTP or
   protocol servers. Verify the affected modes, then run the complete gate.

## SPECS index

| Contract | Authority |
| --- | --- |
| Consumer outcomes, module boundaries, and lifecycle | [Overview](SPECS/00-overview.md) |
| Validated construction, TLS, proxy, and redirects | [Client](SPECS/20-client-api-specs.md) |
| Builder, disclosure, body selection, and request exits | [Request builder](SPECS/21-request-builder-api-specs.md) |
| Buffered and streaming ownership | [Response](SPECS/22-response-api-specs.md) · [Streaming](SPECS/23-streaming-api-specs.md) |
| Logging, profiles, and defaults | [Logging](SPECS/24-logging-api-specs.md) · [Profiles](SPECS/25-profile-api-specs.md) · [Defaults](SPECS/30-defaults.md) |
| Shared design decisions and escape hatches | [Public surface](SPECS/31-public-surface-decisions.md) |
| Middleware, retry, cancellation, and cleanup | [Middleware](SPECS/40-middleware-architecture-specs.md) · [Delivery](SPECS/41-retry-and-delivery-specs.md) |

## Coding rules

- Keep reusable policy on `Client` and one-shot state on `RequestBuilder`.
  Route arbitrary methods through `Request(method, path)`.
- Share static request facts across exits. Keep inspection non-consuming and
  reserve body materialization, middleware, auth execution, and transport for delivery.
- Keep disclosure owner-approved, detached, and bounded at retained body bytes.
  Preserve header and form occurrences alongside ordered intent.
- Give the builder one selected body. Borrow encoder readers and multipart
  parts without assuming close ownership. Keep delivery replay in its body owner.
- Close buffered response bodies in the library. Give callers successful
  stream bodies and preserve late cleanup errors on stream closure.
- Apply managed TLS to standard transports and carry forward the effective
  first-hop dialer, timeout, and TLS settings when cloning.
- Keep uTLS, QUIC, and their dependency costs in optional modules.
- Return classified, wrapped errors and use safe inspection diagnostics.
- Use behavior tests for request, transport, and cleanup guarantees. Keep
  specification prose in documents and executable assertions in tests.

## Dependency issue reporting

Record a dependency defect in `reports/<dependency-name>.md` with the version,
trigger, expected and actual behavior, relevant errors, and a possible
workaround. Continue independent work and route the defect to its maintainer.

## Skills

Use the matching skill under [`.agents/skills/`](.agents/skills/).

| Skill | Use |
| --- | --- |
| [agent-md-writing](.agents/skills/agent-md-writing/) | Maintain this guide |
| [readme-writing](.agents/skills/readme-writing/) | Document consumer workflows |
| [spec-writing](.agents/skills/spec-writing/) | Maintain durable contracts |
| [dependency-selecting](.agents/skills/dependency-selecting/) | Evaluate dependency ownership and cost |
| [golangci-linting](.agents/skills/golangci-linting/) | Diagnose lint failures |
| [committing](.agents/skills/committing/) | Review and stage scoped changes |
| [releasing](.agents/skills/releasing/) | Publish coordinated module versions |
