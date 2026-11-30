# go-requests
[![License](https://img.shields.io/badge/license-Agentable%20Commercial-blue.svg?style=flat-square)](LICENSE)

A fluent HTTP client library for Go that builds, inspects, and delivers requests with middleware, retries, transport controls, streaming, ordered headers, profiles, and JSON/XML/YAML helpers

## Contents

- [Features](#features)
- [Installation](#installation)
- [Quick Start](#quick-start)
- [Examples](#examples)
- [Choose a request exit](#choose-a-request-exit)
- [Configuration](#configuration)
- [Making Requests](#making-requests)
- [Retries and Delivery](#retries-and-delivery)
- [net/http Integration](#nethttp-integration)
- [Responses](#responses)
- [Streaming](#streaming)
- [Documentation](#documentation)
- [Development](#development)

## Features

- **Fluent request builder**: Chain paths, parameters, headers, cookies, authentication, bodies, and request-local delivery settings.
- **Validated construction**: Build clients with `New(...)`; malformed options return errors before any request is sent.
- **Retry-aware delivery**: Combine retry counts, backoff strategies, and `Retry-After` handling without wrapping `net/http` yourself.
- **Transport controls**: Configure TLS, mTLS, HTTP/2, redirect policies, proxies, bypass rules, resolver/dialer hooks, and connection pooling.
- **Ordered headers**: Express header order as request intent with `orderedobject`, while preserving `net/http` header semantics.
- **Safe request inspection**: Use detached `Preview` and `Prepare` projections before delivery without sending or consuming caller-owned values.
- **Optional profiles and transports**: Apply browser-like headers or TLS fingerprints, or install an explicit caller-owned HTTP/3 transport.
- **`net/http` integration**: Hand a configured client or transport to another SDK through a snapshot.
- **Responses and streaming**: Bound buffered responses, decode JSON/XML/YAML, save data, inspect diagnostics, or iterate caller-owned streams.
- **Composable middleware**: Attach header or cookie middleware at the client or request level.

## Installation

```bash
go get github.com/agentable/go-requests
```

Requires **Go 1.27.4+**.

Optional extension modules:

```bash
go get github.com/agentable/go-requests/browser
go get github.com/agentable/go-requests/fingerprint
go get github.com/agentable/go-requests/http3
```

## Quick Start

Use this path when an application needs one configured client, one request, and a decoded response. The example starts a local server, so it runs without an external API.

```go
package main

import (
	"context"
	"fmt"
	"log"
	"net/http"
	"net/http/httptest"
	"time"

	"github.com/agentable/go-requests"
)

type Post struct {
	ID    int    `json:"id"`
	Title string `json:"title"`
}

func main() {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprint(w, "{\"id\":1,\"title\":\"hello\"}")
	}))
	defer server.Close()

	client, err := requests.New(
		requests.WithBaseURL(server.URL),
		requests.WithTimeout(10*time.Second),
	)
	if err != nil {
		log.Fatal(err)
	}

	resp, err := client.Get("/posts/{id}").
		PathParam("id", "1").
		Send(context.Background())
	if err != nil {
		log.Fatal(err)
	}

	var post Post
	if err := resp.DecodeJSON(&post); err != nil {
		log.Fatal(err)
	}

	fmt.Println(post.ID, post.Title)
}
```

The output is `1 hello`. This example performs one local HTTP request and
decodes its response; replace `server.URL` with the API base URL in a real
application.

## Examples

The runnable example in `examples/fetch-post` starts a local test server,
fetches one Post, decodes its JSON response, and logs the result. It needs no
network access or credentials.

```bash
go run ./examples/fetch-post
```

## Choose a request exit

Build one request, then choose the exit that matches the caller's intent:

| Need | Call | Network request |
| --- | --- | --- |
| Inspect structure only | `Preview(ctx)` | Never |
| Inspect approved values before delivery | `Prepare(ctx, opts)` | Never |
| Deliver a buffered response | `Send(ctx)` | Yes |
| Deliver a caller-owned stream | `SendStream(ctx)` | Yes |

`Preview` and `Prepare` return detached projections. They do not turn into a
request that can be sent later; call `Send` or `SendStream` explicitly when
delivery is intended.

## Configuration

### Functional Options

```go
client, err := requests.New(
	requests.WithBaseURL("https://api.example.com"),
	requests.WithTimeout(30*time.Second),
	requests.WithHeaders(http.Header{"X-Client": {"requests"}}),
	requests.WithBearerAuth("token"),
	requests.WithRetry(requests.RetryPolicy{Max: 3}),
)
if err != nil {
	log.Fatal(err)
}
```

`WithHeaders` captures a copy during construction. Later changes to the input
header do not affect the client; a nil header means no default headers.

A non-empty base URL must be absolute and hierarchical, include a host, and
have no fragment. Base URL query values are retained and combined with query
values from the request path and builder. The default and standard transports
accept HTTP(S) bases; a custom scheme requires a custom transport in the final
client configuration. Malformed base query syntax fails construction;
malformed request-path query syntax fails request preflight. Construction rejects typed-nil codecs, loggers,
transports, and local addresses instead of deferring method dispatch until the
first request.

### Optional profiles and transports

Browser-like defaults:

```go
import (
	"github.com/agentable/go-requests"
	"github.com/agentable/go-requests/browser"
)

client, err := requests.New(
	requests.WithProfile(browser.Chrome145()),
)
if err != nil {
	log.Fatal(err)
}
```

Profiles apply client-level defaults. Request-local headers still override profile headers.

TLS fingerprint profile:

```go
import (
	"github.com/agentable/go-requests"
	"github.com/agentable/go-requests/fingerprint"
)

client, err := requests.New(
	requests.WithProfile(fingerprint.Chrome()),
)
if err != nil {
	log.Fatal(err)
}
```

Use the fingerprint profile with `requests.New` or `Client.Clone`; its TLS
handshake follows each client's effective dialer and TLS settings. For manual
`net/http` setup, `fingerprint.ConfigureTransport` configures the final transport
object. Reapply it after `http.Transport.Clone`; do not configure a transport
with it before `WithTransport`, which clones standard transports.

Fingerprint presets determine the TLS groups and key shares. Use the standard
TLS transport to enforce a `tls.Config.CurvePreferences` allowlist.

HTTP/3 transport:

```go
import (
	"crypto/tls"

	"github.com/agentable/go-requests"
	"github.com/agentable/go-requests/http3"
)

transport := http3.Transport(http3.WithTLSConfig(&tls.Config{
		MinVersion: tls.VersionTLS13,
	}))
defer func() {
	if err := transport.Close(); err != nil {
		log.Printf("close HTTP/3 transport: %v", err)
	}
}()

client, err := requests.New(requests.WithTransport(transport))
if err != nil {
	log.Fatal(err)
}
```

Optional extension packages keep heavier dependencies out of the core module:

- `github.com/agentable/go-requests/browser` applies browser-like headers, ordered header metadata, and HTTP/2 preference.
- `github.com/agentable/go-requests/fingerprint` applies uTLS ClientHello fingerprints.
- `github.com/agentable/go-requests/http3` returns a QUIC HTTP/3 transport whose lifecycle remains caller-owned.

### Transport Options

```go
client, err := requests.New(
	requests.WithBaseURL("https://api.example.com"),
	requests.WithTimeout(30*time.Second),
	requests.WithHTTP2(),
	requests.WithTLSServerName("api.example.com"),
	requests.WithDialTimeout(5*time.Second),
	requests.WithTLSHandshakeTimeout(5*time.Second),
	requests.WithResponseHeaderTimeout(10*time.Second),
	requests.WithMaxIdleConnsPerHost(10),
)
if err != nil {
	log.Fatal(err)
}
```

### Customize a TLS handshake

Use `WithTLSHandshake` to attach a TLS implementation or inspect a completed
handshake while keeping the standard transport's dialing and pooling. This
example logs the negotiated TLS version using Go's TLS implementation:

```go
client, err := requests.New(
	requests.WithoutProxy(),
	requests.WithTLSHandshakeTimeout(5*time.Second),
	requests.WithTLSHandshake(func(ctx context.Context, raw net.Conn, config *tls.Config) (net.Conn, error) {
		conn := tls.Client(raw, config)
		if err := conn.HandshakeContext(ctx); err != nil {
			return nil, err
		}
		log.Printf("TLS version: %x", conn.ConnectionState().Version)
		return conn, nil
	}),
)
if err != nil {
	log.Fatal(err)
}
```

Import `context`, `crypto/tls`, `log`, `net`, and `time` alongside `requests`.
The callback runs for TLS to the first hop: direct HTTPS connections or TLS
to an HTTPS proxy. It must be safe for concurrent calls, honor its context,
and return a connection with the TLS
handshake complete. It receives a shallow TLS-config copy with the destination
server name filled when unset. Leave failure cleanup to `requests`; do not
close the input connection in the callback. The transport owns successful
connections.

This hook requires a standard `*http.Transport`; it does not customize target
TLS after CONNECT or SOCKS proxy setup, or HTTP/3. `WithTLSHandshake(nil)` restores standard TLS
dialing. Replacing the transport or HTTP client clears the managed hook, so
apply those options before `WithTLSHandshake` or a fingerprint profile.

## Making Requests

Build the request with fluent helpers, then choose `Preview`, `Prepare`,
`Send`, or `SendStream` for the operation you need. Builder methods remain
chainable; configuration and encoding errors return from the selected exit
before delivery.

The resolved URL, method, and context are validated by `net/http` before a
streaming body is opened. Invalid request shape returns
`ErrRequestCreationFailed` without reading or closing the caller's body source.

### Preview a request before sending

Use `Preview` when a CLI or SDK needs request structure before it decides to
send. It performs no network or delivery work and keeps ordinary query,
header, cookie, and body values omitted by policy; the final semantic
`Content-Type` remains available as structural metadata. The examples below
reuse the configured `client` from Quick Start.

```go
preview, err := client.Post("/articles").
	JSON(map[string]string{"title": "hello"}).
	Query("include", "comments").
	Preview(context.Background())
if err != nil {
	log.Fatal(err)
}

fmt.Println(preview.Method())                  // POST
fmt.Println(preview.Body().Kind())             // json
fmt.Println(preview.ContentType())             // application/json
fmt.Println(len(preview.Query()[0].Values()))  // 1
```

`RequestPreview` is a detached structural projection, not an exact wire dump,
post-middleware request, or sendable prepared request. `Preview` does not
consume readers or multipart parts, invoke encoders or auth methods, or change
the builder; call `Send` or `SendStream` separately when delivery is wanted.

### Prepare a request without sending

Use `Prepare` for a dry-run or review flow when you need selected,
owner-approved values before deciding whether to deliver. It never sends the
request. Legacy values remain private; use `Public` only at an explicit owner
boundary.

```go
preparation, err := client.Post("/articles/{id}").
	PathValue(requests.Public("/articles/{id}")).
	PathParamValue("id", requests.Public("42")).
	QueryValue("include", requests.Public("comments")).
	TextValue(requests.Public("approved body")).
	Prepare(context.Background(), requests.PrepareOptions{
		MaxPreparedBodyBytes: 1 << 20,
	})
if err != nil {
	log.Fatal(err)
}

fmt.Println(preparation.Method())
fmt.Println(preparation.Target().Path().Value())       // /articles/42
fmt.Println(string(preparation.Body().Data().Bytes())) // approved body
```

The result is a detached, sanitized DTO. This call does not invoke the
transport, middleware, auth method, encoder, reader, or multipart producer.
For already encoded bytes, use the owned payload boundary:

```go
approved := requests.PublicPayload([]byte(`{"title":"approved"}`))
builder := client.Post("/articles").BytesPayload(approved)
```

`PublicPayload` copies the supplied slice, and `BytesPayload` stores a
builder-owned copy. Mutating the original slice after either call does not
change the selected body.

The other owner-aware setters (`PathValue`, `HeaderValue`,
`AddHeaderValue`, `CookieValue`, and `FormFieldValue`) use the same explicit
disclosure rule. `PathValue` can disclose only the complete resolved pathname;
an ordinary `PathParam` remains private, and any private pathname contribution
redacts the whole pathname. `Public` is a disclosure declaration, not an
authorization mechanism. Credentials remain private even when passed through a
public header setter, and a `Cookie` header is never split into public cookie
values.

`RequestPreparation` is a detached sanitized projection, not a final wire dump,
`*http.Request`, replay handle, or sendable request. `Prepare` does not invoke
middleware, cookie jars, retry or redirect callbacks, transports, loggers,
auth methods, encoders, readers, or multipart part producers. Typed JSON, XML,
and YAML bodies are reported structurally and are not encoded. An opaque reader
is reported structurally with redacted data and is not read, sought, or closed.
Multipart preparation returns a structural manifest with redacted values; it
does not create a boundary or read a part. `MaxPreparedBodyBytes` limits only
bytes retained in `PreparedBody.Data`; it is not a total-memory or
transient-allocation limit. For an all-public URL-encoded form, Prepare first
computes an overflow-safe raw-byte lower bound. If that lower bound proves the
form is over budget, it returns `ErrPreparationBodyTooLarge` before calling
`url.Values.Encode`; otherwise the standard library performs the final sorted,
escaped encoding and the retained-byte check still applies. Because escaping
can expand a value beyond the lower bound, this optimization does not remove
that final check. Allocations made before the caller hands data to
`PublicPayload` are also outside the limit. Call `Send` or `SendStream`
separately when delivery is wanted.

### Ordered headers

```go
import "github.com/agentable/go-orderedobject"

headers := orderedobject.NewObject[[]string]().
	Set("Accept", []string{"application/json"}).
	Set("User-Agent", []string{"requests-example/1.0"})

resp, err := client.Get("/articles").
	OrderedHeaders(headers).
	Send(context.Background())
```

Default `net/http` transports preserve header semantics. Transports that explicitly read `requests.OrderedHeaders(req)` can use the metadata for wire-order delivery.

Fluent dispatch has one metadata precedence rule: client headers < client auth
< request headers < request auth. Cookie sources apply in order: client
`Cookie` headers < `WithCookies` defaults < request `Cookie` headers < explicit
`Cookie` / `CookieValue` calls. For each case-sensitive name, the winning source
preserves all its occurrences in order, including repeated names. Repeated
`WithCookies` options replace same-name defaults. Existing ordered entries are
synchronized to the final semantic header values; pseudo-header intent is
preserved separately.

### JSON request body

```go
resp, err := client.Post("/articles").
	Header("X-Trace-ID", "trace-123").
	JSON(map[string]any{"title": "hello"}).
	Send(context.Background())
```

Custom encoders implement only `Encode(any) (io.Reader, error)`. The typed body
helper owns the wire media type: `JSON`, `XML`, and `YAML` set their respective
`Content-Type`, and a later explicit `ContentType(...)` call overrides it.

### Path and query parameters

```go
resp, err := client.Get("/articles/{id}").
	PathParam("id", "42").
	Query("include", "comments").
	Send(context.Background())
```

Repeated query keys are preserved:

```go
resp, err := client.Get("/search").
	Query("tag", "go").
	Query("tag", "http").
	Send(context.Background())
```

Query values already present on the base URL or request path are preserved.
Builder values are appended, including when a key repeats across those layers.

For non-standard methods, use the method-first request entry:

```go
resp, err := client.Request("PROPFIND", "/files/{id}").
	PathParam("id", "report").
	Send(context.Background())
```

Each request has one body selection. A later `JSON`, `XML`, `YAML`, `Text`,
`Bytes`, `Reader`, `Form`, `FormField`, `FormFields`, or `Multipart` call
replaces the earlier body kind; repeated form-field calls remain additive.
Typed bodies set their media type. `Bytes` keeps a caller-set `Content-Type`
but removes a media type generated by the body it replaces.

`TextValue` and `BytesPayload` select the same wire body kinds while marking
owned in-memory data as eligible for `Prepare`. `FormFieldValue` can mark form
occurrences individually, but any private occurrence keeps the retained form
body redacted. Prepare never invokes a configured encoder or a typed value's
marshal hook.

### Forms and files

```go
resp, err := client.Post("/upload").
	FormField("user", "alice").
	Send(context.Background())
```

All multipart uploads use the streaming multipart builder:

```go
file, err := os.Open("avatar.png")
if err != nil {
	log.Fatal(err)
}
defer file.Close()

body := requests.NewMultipart().
	Field("user", "alice").
	Part(requests.FilePart{
		Field:       "avatar",
		Filename:    "avatar.png",
		ContentType: "image/png",
		Body:        file,
	})

resp, err := client.Post("/upload").
	Multipart(body).
	Send(context.Background())
```

`FilePart.Body` is borrowed. The caller closes files and other owned sources;
`requests` never closes them by dynamic type. The HTTP transport still owns and
closes the outer request body for each attempt.

With `Send`, the multipart producer has stopped reading borrowed parts before
the method returns. With `SendStream`, keep each part open until
`StreamResponse.Close()` returns. Reading the response to EOF or closing its
body alone does not end the borrow. `Close()` returns producer errors along with
the response-body close error. Request cancellation stops the internal pipe but
cannot interrupt an arbitrary blocked `Read`; the caller must independently
unblock a source that may wait indefinitely.

```go
streamFile, err := os.Open("avatar.png")
if err != nil {
	return err
}
streamBody := requests.NewMultipart().File("avatar", "avatar.png", streamFile)

stream, sendErr := client.Post("/upload").Multipart(streamBody).SendStream(ctx)
if stream == nil {
	return errors.Join(sendErr, streamFile.Close())
}
if sendErr != nil {
	return errors.Join(sendErr, stream.Close(), streamFile.Close())
}

readErr := consumeResponse(stream.Body())
closeErr := stream.Close()
return errors.Join(readErr, closeErr, streamFile.Close())
```

Prepare does not open or close multipart parts. Its manifest keeps field names,
value multiplicity, and file field order while withholding part values,
filenames, content types, boundaries, and raw framing. Manifest order is a
stable inspection order and does not redefine multipart wire order.

Use `Replayable(maxBytes)` when a multipart request must be replayable for
retries or 307/308 redirects:

```go
body := requests.NewMultipart().
	Field("user", "alice").
	FileString("note", "note.txt", "hello").
	Replayable(1 << 20)
```

Buffered built-in bodies (`JSON`, `XML`, `YAML`, `Text`, `Bytes`, and form)
always populate the standard `http.Request.GetBody` contract, even when retry
is disabled. Each retry or body-preserving redirect receives a fresh reader.
`Reader` remains one-shot unless its source is seekable and sized.

For a known-length body that must remain non-replayable, including a seekable
source, use `SizedReader`. It sets `ContentLength` without pre-reading the reader
or installing `GetBody`:

```go
stream, err := client.Post("/mutation").
	SizedReader(strings.NewReader("payload"), "text/plain", 7).
	NoRetry().SendStream(ctx)
if stream != nil {
	defer stream.Close()
}
if err != nil {
	return err
}
```

For `Reader` and `SizedReader`, `Send` waits for the request body to finish
reading the source. After a successful `SendStream`, keep the source usable
until `StreamResponse.Close()` returns. A failed `SendStream` waits before
returning, including when it returns closed response metadata.

An `io.Reader` without a `Close` method stays in the caller's care. A source
that implements `io.ReadCloser` is closed as part of request cleanup. A
zero-length `SizedReader` leaves the source untouched.

## Retries and Delivery

Use `client.Get(path).Timeout(d).Send(ctx)` to bound a request, including retries
and response reading. A positive `d` applies even when `ctx` already has a
deadline; the earlier deadline wins. Zero adds no request-local deadline.
Completing the request leaves the parent context usable. Cancellation stops the
default multipart request pipe. An arbitrary source `Read` can remain blocked
after cancellation, so `Send`, failed `SendStream`, or `StreamResponse.Close()`
may wait past the deadline until the read returns. Close a successful streaming
response to release the request context and finish request-body cleanup.

### Client-level retries

```go
client, err := requests.New(
	requests.WithBaseURL("https://api.example.com"),
	requests.WithRetry(requests.RetryPolicy{
		Max: 3,
		Backoff: requests.JitterBackoffStrategy(
			requests.ExponentialBackoffStrategy(250*time.Millisecond, 2, 5*time.Second),
			0.2,
		),
	}),
)
if err != nil {
	log.Fatal(err)
}
```

### Request-level overrides

```go
resp, err := client.Get("/jobs/{id}").
	PathParam("id", "job-1").
	Retry(requests.RetryPolicy{
		Max:     5,
		Backoff: requests.LinearBackoffStrategy(500 * time.Millisecond),
	}).
	Send(context.Background())
```

Use `NoRetry()` on a request to disable a positive client default. Replayable request bodies are restored before retry attempts; non-replayable streaming bodies are attempted once.

The retry logic automatically honors `Retry-After` on `429` and `503` responses.
Before a retry, a successfully returned prior response body owned by the retry
loop is drained within an internal cap and closed. A drain or close failure
stops delivery and remains inspectable through the returned error chain. If
recreating the request body fails after that cleanup, delivery returns an error
and no response; the already-closed response is not returned.

## `net/http` Integration

Use `AsHTTPClient()` when another SDK accepts `*http.Client`:

```go
httpClient := client.AsHTTPClient()
resp, err := httpClient.Get("https://api.example.com/resource")
if err != nil {
	log.Fatal(err)
}
defer resp.Body.Close()
fmt.Println(resp.StatusCode)
```

The returned client snapshots `net/http` configuration: timeout, cookie jar,
redirect callback, and transport. A standard transport and its top-level TLS
config are copied; custom transports, the jar, redirect callback, and values
referenced by TLS configuration retain their identity. The receiving caller
owns response-body cleanup, as with any ordinary `http.Client`.

Managed TLS handshake hooks follow the copied transport in `Client.Clone` and
`AsHTTPClient`. To derive another configured client, call `Client.Clone` before
exporting it. Cloning the exported `http.Transport` directly cannot rebind its
handshake callback to the new transport.

The snapshot does not carry the requests base URL, headers, cookies outside the
jar, auth, ordered metadata, middleware, retries, codecs, or response helpers.
Use fluent dispatch when those semantics are required:

```go
resp, err := client.Get("/resource").Send(ctx)
```

When an SDK accepts only `http.RoundTripper`, pass the snapshot's transport and
let the SDK own request preparation:

```go
configured := client.AsHTTPClient()
transport := configured.Transport
if transport == nil {
	transport = http.DefaultTransport
}
sdkClient.SetTransport(transport)
```

`UnsafeHTTPClient()` exposes the live underlying `*http.Client` only for advanced integrations that must inspect or mutate raw transport state. Prefer construction options or `AsHTTPClient` for ordinary integration.

## Session and Dialing

```go
client, err := requests.New(
	requests.WithSession(),
	requests.WithHTTP2(),
	requests.WithResolver(net.DefaultResolver),
)
if err != nil {
	log.Fatal(err)
}
```

`WithSession()` creates a cookie jar and TLS session cache when missing. `WithDialContext` and `WithLocalAddr` are available for custom gateway and network binding setups.

`WithCookieJar` accepts any non-nil `http.CookieJar`. The client borrows that
jar by identity; `WithSession` preserves it instead of replacing it.

Root TLS, session, proxy, dial, and pool options configure the standard
`*http.Transport`. When a custom transport is active, incompatible root options
return `ErrInvalidTransportType`; they never replace it silently. Configure an
HTTP/3 transport directly with `http3.WithTLSConfig` and the other HTTP/3
options before passing it to `requests.WithTransport`.

`WithTLSConfig(nil)` explicitly clears TLS state established by an earlier root
TLS option and restores the active standard transport to Go's TLS defaults. It
still requires an active `*http.Transport`; it does not silently mutate or
replace a custom transport.

Construction rejects invalid auth, nil middleware or redirect policies, and malformed root-certificate PEM. A non-nil client has passed these setup checks; failures are returned from `New` or `Clone` rather than deferred until the first request.

Construction ownership is explicit:

| Input | Captured by `requests` | Still caller-owned |
| --- | --- | --- |
| `WithHeaders` | Header map and value slices | Nothing |
| `WithTLSConfig` and extension TLS options | Standard shallow `tls.Config.Clone` | Referenced slices/maps, callbacks, certificate pools, session cache, key logger, private keys, and parsed leaves |
| `WithCertificates` | Certificate slice, DER bytes, signature algorithms, OCSP staple, and SCT bytes | Private keys and parsed leaves |
| `WithTransport` with `*http.Transport` | Standard transport clone; a separate connection pool | Referenced callbacks and TLS collaborators |
| `WithHTTPClient` | Client value and standard transport clone | Cookie jar, redirect callback, custom transport and referenced TLS collaborators |
| Custom `WithTransport`, `WithCookieJar`, custom auth/logger/codecs | Nothing | The supplied collaborator and its concurrency safety |

After construction, do not mutate values listed as caller-owned while the client
may use them. `GetTLSConfig` returns a shallow clone of the active standard
transport TLS settings. Incremental TLS options preserve injected trust roots
and session caches; replacing the transport replaces its TLS settings.

`WithTransport` clones standard transports without copying their connection pools.
Other transports are borrowed. Clones and `AsHTTPClient`
snapshots may share a custom transport by identity. If it implements `Close`,
the caller closes it only after all clients, snapshots, and in-flight requests
using it are done.

## Proxies and Redirects

### Proxy configuration

```go
client, err := requests.New(
	requests.WithProxyBypass("http://proxy.internal:8080", "localhost,.svc.cluster.local,10.0.0.0/8"),
)
if err != nil {
	log.Fatal(err)
}

rotating, err := requests.New(
	requests.WithProxies("http://proxy1:8080", "http://proxy2:8080"),
)
if err != nil {
	log.Fatal(err)
}
```

Proxy URLs support `http`, `https`, and `socks5` schemes and require a host.
Malformed proxy errors do not expose URL userinfo.
Without an explicit proxy option, delivery follows `net/http` and its environment proxy rules. Use `WithoutProxy()` when the client must connect directly regardless of `HTTP_PROXY`, `HTTPS_PROXY`, or `NO_PROXY`.

### Redirect policies

```go
client, err := requests.New(
	requests.WithRedirectPolicy(requests.NewAllowRedirectPolicy(10)),
)
```

Use `NewProhibitRedirectPolicy` or `NewHostRedirectPolicy` when you
need to reject all redirects or restrict destination hosts. `net/http` owns
redirect method, body, Referer, Cookie, and payload-header transitions.
`NewAllowRedirectPolicy` additionally keeps initial sensitive credentials only
when the redirect target has the same scheme, canonical hostname, and effective
port. Authorization, proxy authorization, and explicit cookie headers are
removed across origins; cookies supplied by the client's Jar still follow
`net/http` domain, path, and secure rules. An `AsHTTPClient` snapshot preserves
the redirect callback without reapplying requests metadata between hops.

## Responses

### Bound a buffered response

Use a request-local ceiling when a complete response must fit a known memory
budget. `Send` returns no partial response when the body exceeds the limit.

```go
resp, err := client.Get("/reports/current").
	MaxResponseBodyBytes(2 << 20).
	Send(ctx)
if errors.Is(err, requests.ErrResponseBodyTooLarge) {
	var detail *requests.ResponseBodyLimitError
	if errors.As(err, &detail) {
		fmt.Printf("response exceeded %d bytes\n", detail.LimitBytes)
	}
	return err
}
if err != nil {
	return err
}
fmt.Println(resp.ContentLength())
```

Zero leaves buffering unlimited. A negative limit is invalid request
configuration. `SendStream` remains caller-owned and does not apply the
positive buffering ceiling.

### Decode structured payloads

```go
var out struct {
	Message string `json:"message"`
}
if err := resp.DecodeJSON(&out); err != nil {
	log.Fatal(err)
}
```

`Decode` parses `Content-Type` with the standard MIME parser. It recognizes
`application/json` and `+json`, `application/xml` / `text/xml` and `+xml`, and
`application/yaml` and `+yaml`. Parameters and case are normalized; malformed
or unsupported types return `ErrUnsupportedContentType` instead of guessing a
codec. `IsContentType` compares parsed base media types exactly.

### Save to disk

```go
if err := resp.Save("downloads/report.json"); err != nil {
	log.Fatal(err)
}
```

`Send` reads the transport response body into a buffer and closes it before
returning, including when the read fails. For a `304 Not Modified` response,
it closes the body without reading it and preserves the response metadata.
A read failure wraps `ErrResponseReadFailed`. Body-close errors are
best-effort. On success, `resp.Raw().Body` reads from the owned buffered bytes.
`resp.Bytes()` returns a caller-owned copy and `resp.Header()` returns a header
snapshot. Mutate `resp.Raw()` only when you intentionally need the underlying
`net/http` response.

Buffered `Response` values have no `Close` method and require no cleanup call.
Only `StreamResponse` retains a caller-owned live response body.

### Iterate line-oriented responses

```go
for line := range resp.Lines() {
	fmt.Printf("%s\n", line)
}
```

Buffered `Lines` iterates the already-owned response bytes without a scanner
token limit. Each yielded line is a caller-owned copy; CRLF and trailing-newline
handling match `bufio.ScanLines`. `StreamResponse.Lines` remains bounded and
reports oversized-line errors through its two-value iterator.

### Classify failures

```go
_, err := client.Get("/health").Send(ctx)
switch {
case requests.IsCanceled(err):
	log.Println("caller canceled the request")
case requests.IsTimeout(err):
	log.Println("request hit a deadline")
case requests.IsConnectionError(err):
	log.Println("DNS resolution or TCP dial failed")
}
```

`IsCanceled` matches `context.Canceled` only; `IsTimeout` matches
`context.DeadlineExceeded` and `net.Error` timeouts. `IsConnectionError` means
the error chain contains `*net.OpError`, which the standard transport uses for
DNS and TCP dial failures. TLS certificate verification errors remain available
through `errors.As` and are not retried by `DefaultRetryIf`; TLS handshake and
response-header timeouts match `IsTimeout`. Joined retry errors preserve these
`errors.Is` / `errors.As` classifications. Sentinel errors in
[`errors.go`](errors.go) cover non-transport causes (body replay, redirects,
decoding, config).

URL-bearing construction, preflight, and transport errors omit URL userinfo,
query values, and fragments from returned and logged diagnostics. `Preview`
returns a fixed `ErrRequestCreationFailed` for invalid method or URL preflight
and does not expose the underlying cause. `Send` and `SendStream` retain or
wrap their existing request-creation causes, while terminal transport causes
and the classifications above remain available through the standard error
chain. `Prepare` returns sanitized detached data or a safe preparation error;
it never exposes the original private value or a sendable request.

### Inspect diagnostics

```go
fmt.Println(resp.Elapsed())
fmt.Println(resp.Attempts())
fmt.Println(resp.Protocol())
fmt.Println(resp.TLS() != nil)
```

## Streaming

```go
stream, err := client.Get("/events").SendStream(context.Background())
if err != nil {
	log.Fatal(err)
}

var readErr error
for line, err := range stream.Lines() {
	if err != nil {
		readErr = err
		break
	}
	fmt.Printf("event: %s\n", line)
}
closeErr := stream.Close()
if err := errors.Join(readErr, closeErr); err != nil {
	log.Fatal(err)
}
```

Reaching response EOF does not close the stream. Check `Close()` because it may
also report a late multipart source error.

An HTTP/2 `304 Not Modified` with positive representation length exposes an
empty stream. The status, headers, and declared length remain available.
Close the stream to release its transport resources.

If `SendStream` returns both a response and an error (for example, when
`CheckRedirect` rejects a redirect), the response retains status and headers but
is already closed. Inspect its metadata for received-response evidence; do not
read its body. Calling `Close` again is safe.

## Middleware

```go
headers := http.Header{}
headers.Set("X-Client", "requests")

client, err := requests.New(
	requests.WithMiddleware(
		middlewares.AddHeaders(headers),
		middlewares.AddCookies([]*http.Cookie{{Name: "session", Value: "abc"}}),
	),
)
if err != nil {
	log.Fatal(err)
}
```

Middleware may return without calling the next handler. In that case no
transport owns the materialized delivery body, so `requests` closes it when the
middleware chain returns.

## Logging

`Logger` contains only the four formatted emission methods used by the request
pipeline. The built-in logger keeps level configuration on its concrete type:

```go
logger := requests.NewDefaultLogger(os.Stderr, requests.LevelInfo)
logger.SetLevel(requests.LevelDebug)

client, err := requests.New(requests.WithLogger(logger))
```

Without `WithLogger`, clients remain silent. Custom loggers do not implement
`SetLevel` unless their own API needs it.

## Documentation

- Development guidance: [AGENTS.md](AGENTS.md)
- API and contract details: [SPECS/](SPECS/)
- Release handoff: [RELEASE.md](RELEASE.md)
- Package docs: [pkg.go.dev/github.com/agentable/go-requests](https://pkg.go.dev/github.com/agentable/go-requests)
- Browser profile docs: [pkg.go.dev/github.com/agentable/go-requests/browser](https://pkg.go.dev/github.com/agentable/go-requests/browser)
- TLS fingerprint profile docs: [pkg.go.dev/github.com/agentable/go-requests/fingerprint](https://pkg.go.dev/github.com/agentable/go-requests/fingerprint)
- HTTP/3 transport docs: [pkg.go.dev/github.com/agentable/go-requests/http3](https://pkg.go.dev/github.com/agentable/go-requests/http3)

## Development

```bash
task test            # Run root tests with race detection
task test:all        # Run root and extension tests with race detection
task test:published  # Verify extensions outside go.work after a root release
task lint            # Run root golangci-lint and tidy checks
task lint:all        # Run root and extension linters
task tidy:all        # Tidy root and extension modules
task vuln:all        # Run root and extension vulnerability checks
task verify          # Run deps, fmt, vet, lint, test, and vuln checks for root
task verify:all      # Run full root and extension verification
```

## Contributing

Contributions are welcome. Read [CONTRIBUTING.md](CONTRIBUTING.md) before
opening a pull request. Keep changes focused. Run `task test` plus
`task lint` for root-only changes, and `task test:all` plus `task lint:all`
when a change touches extension modules or shared contracts.

## License

This software is licensed under the **Agentable Commercial License**, exclusively for use with Agentable platform services and their direct integrations.
See the [LICENSE](LICENSE) file for full terms.
