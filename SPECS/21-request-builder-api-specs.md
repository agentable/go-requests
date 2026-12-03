# Request Builder API Specs

## Overview

`RequestBuilder` defines one outbound HTTP request. This spec defines path,
metadata, body, timeout, middleware, retry, and dispatch behavior.

## Builder Creation

A builder is created by either:

- `Client.Request(method, path)`
- one of the verb helpers: `Get`, `Post`, `Delete`, `Put`, `Patch`, `Options`,
  `Head`, `Connect`, or `Trace`

A builder remains mutable and reusable. It is a single-owner object; callers
MUST NOT mutate a builder concurrently with `Preview`, `Prepare`, `Send`, or
`SendStream`. Each exit snapshots its inputs, and later mutations do not alter
an in-flight exit.

## Request Preview

`Preview(ctx)` returns `(*RequestPreview, error)` as a synchronous, detached
projection of the builder before delivery:

```go
preview, err := client.Post("/resources").
	Bytes(body).
	ContentType("application/json").
	Preview(ctx)
if err != nil {
	return err
}
```

Preview reads one client snapshot and does not send, freeze, or write back to
the builder. It is not an exact wire request, a post-middleware request, a
complete delivery validation, a prepared request, or a body that can be sent
later. Calling `Preview` does not prevent a later independent `Send` or
`SendStream` on the same builder.

`RequestPreview` exposes these facts through accessors:

- `Method` returns the effective method; an empty method is reported as `GET`.
- `Target` returns scheme and host plus a path value whose state is
  `omitted-by-policy`. `URL` returns a detached URL containing only safe scheme
  and host structure; userinfo, path, query, opaque data, and fragments are
  absent. Scheme and authority are structural safety exceptions and may be
  projected by Prepare in the same resolved spelling (authority excludes
  userinfo); the no-splitting rule applies to private pathname, query, fragment,
  and userinfo data.
- `Query` returns sorted query keys and preserves each key's value multiplicity.
  Query values are `omitted-by-policy`.
- `Headers` returns semantic header names and values. Header values are
  `omitted-by-policy` except for the single `Header.Get("Content-Type")` value;
  additional same-name values remain omitted. `OrderedHeaders` preserves
  ordered-header intent and the same value policy; pseudo-headers remain intent
  metadata.
- `Cookies` returns cookie names in precedence order. Cookie values are always
  `omitted-by-policy`. Names derived from `Cookie` headers use the same
  acceptance, invalid-name/value filtering, and cookie-count behavior as a pure
  `http.Request.Cookies()` call. Explicit client and request-local
  `*http.Cookie` names are included only when `http.Cookie.Valid` accepts the
  name; Preview does not use `AddCookie` or serialization to sanitize them.
  This is intentionally not the delivery wire-valid cookie set: Preview
  validates and retains only a legal name for an explicit typed `*http.Cookie`
  and omits its value. Preview never consults a `CookieJar`; `Cookie` headers
  continue to be parsed with `http.Request.Cookies()` rules.
- `ContentType` returns the final semantic `Content-Type` header value. It is
  independent from `PreviewBody.MediaType`, which describes the selected body
  vocabulary before header precedence. When multipart's generated content type
  remains active, Preview omits this semantic value because it does not create
  the automatic boundary; client defaults and headers set before `Multipart`
  are not reported as final values. An explicit `ContentType` after `Multipart`
  remains the final semantic value.
- `Body` returns the selected body kind, presence, structural media type,
  static length/replayability facts, and an optional multipart manifest. Body
  values are `omitted-by-policy` whenever a body is selected.

`PreviewValue.State` distinguishes `unknown`, `omitted-by-policy`, and
`present`; `PreviewValue.Value` returns an empty string unless the state is
`present` (a present value itself may be empty). The following body rules are
fixed:

| Body selection | Preview result | Static validation and ownership |
| --- | --- | --- |
| No body | `PreviewBodyNone`, unknown presence | No body is opened or created |
| `Text`, `Bytes` | Kind, selection media type, present selection, omitted value; length is known from the in-memory input | Empty selections remain present; body is known replayable |
| URL-encoded form | Kind, selection media type, present selection, omitted value; length remains unknown | Preview does not execute form serialization; body is known replayable |
| `JSON`, `XML`, `YAML` | Kind, selection media type, present selection, omitted value; length is unknown and replayability is known | Encoder and input marshal hooks are not called; missing semantic `Content-Type` returns `ErrUnsupportedContentType` |
| Opaque `Reader` | Kind, optional media type, present selection, omitted value | `Read`, `ReadAt`, `Seek`, `Size`, and `Close` are not called; replayability and length remain unknown |
| `Multipart` | Selection media type and a detached manifest | No generated boundary, pipe, producer, part read, or part close; negative replay limits, invalid explicit boundaries, empty file fields, and nil/typed-nil part bodies are checked |

The multipart manifest sorts field names while preserving each field's value
multiplicity, preserves file-part order, and exposes only file field name,
filename, and explicit content type. An explicitly configured boundary is
present; an automatically generated boundary is unknown because Preview never
generates it. `Replayable(maxBytes)` is reflected as known replayability, but
replay-size overflow remains a delivery-time failure because Preview does not
read parts.

All returned slices, URLs, and nested manifests are detached. Accessors return
copies, and no result retains a builder, client, body source, auth method,
encoder, or other caller-owned collaborator.

Preview reports retained fluent preparation failures through a fixed-text,
Preview-only error before taking a client snapshot. It preserves `errors.Is`
for package-owned preparation classifications such as `ErrInvalidConfigValue`
and `ErrUnsupportedFormFieldsType`, but does not unwrap arbitrary caller or
library causes or expose them through `errors.As`. `Send` and `SendStream`
continue to return the original retained preparation cause. A nil context
returns `ErrRequestCreationFailed` without calling any context method. A
pre-canceled context or expired deadline preserves `context.Canceled` or
`context.DeadlineExceeded`. Invalid method or URL preflight returns
`ErrRequestCreationFailed` without caller URL text; unknown/caller-defined auth
implementations fail closed with `ErrInvalidConfigValue` without calling
`Valid` or `Apply` for Preview. Prepare uses its distinct
`ErrPreparationNotPreparable` classification for the same unknown shape. Preview never calls unknown/caller-defined
`AuthMethod.Valid` or `AuthMethod.Apply`.

Preview never invokes middleware, cookie jars, retry or backoff callbacks,
redirect policies, proxy selectors, transports, loggers, body encoders,
readers, multipart producers, `Request.AddCookie`, or standard-library request
serialization. The shared facts compiler may use a no-body
`http.NewRequest` only as a method/URL preflight validator; it does not serialize
body, headers, cookies, or any caller source, and it never exposes that internal
request. Preview does not replace the delivery lifecycle and has no caller
cleanup obligation.

## Request Preparation

`Prepare(ctx, PrepareOptions{MaxPreparedBodyBytes: n})` returns
`(*RequestPreparation, error)`. The retained byte budget is non-negative.
Zero permits no retained body bytes. For public text or bytes, a known size
over budget returns `ErrPreparationBodyTooLarge`. For all-public form data,
an overflow-safe lower bound based on names, values, and separators can
reject the form before encoding. Accepted input uses `url.Values.Encode`
ordering and escaping, then checks the final size. The budget applies to
`PreparedBody.Data`. Memory used by encoding or by the caller before
`PublicPayload` is outside that scope.

### Inspection and ownership

Validate the receiver, retained builder error, context, and budget before
projection work. Compile one snapshot of request facts, including method and
URL preflight, before checking static body and target eligibility. Inspect
only approved library-owned text, bytes, or all-public form values. Delivery
owns body encoding and replay, middleware, auth execution, cookie jars,
retry, redirects, proxy selection, logging, and transport.

| Selected body | Preparation result |
| --- | --- |
| Public text or owned bytes | Present data when within the retained byte limit |
| Typed JSON, XML, or YAML | Structural kind and media type with redacted data. Encoder and marshal hooks remain unused |
| Opaque reader | Structural selection with redacted data and no source calls |
| Multipart | Structural field names, occurrence counts, and file field order. Filename and part content type remain withheld. Preparation can validate static header syntax without opening a part |
| URL-encoded form | Present encoded bytes only if at least one occurrence is owner-approved and every occurrence is public |
| Legacy text, bytes, or empty form | Selected body with redacted data |

Basic, bearer and custom auth values and their non-nil pointer forms are
recognized by shape. Static field validation produces a redacted
Authorization occurrence for valid auth. Unknown active auth is
`ErrPreparationNotPreparable`. No auth method is invoked.

### Projection and disclosure

The detached result exposes method, resolved target, query, semantic and
ordered headers, cookies, and selected body facts. Target offers scheme,
authority, and a policy-filtered path. The result provides inspection
accessors only. The body kind vocabulary is shared with Preview.

`PreparedString` and `PreparedBytes` distinguish `redacted` and `present`.
Zero values are redacted and contain no private raw value. Present empty
values remain distinguishable. An absent selection belongs to its enclosing
structure, such as a nil multipart manifest or empty query list. Accessors
return detached slices and bytes.

| Data | Rule |
| --- | --- |
| Scheme and authority | Preserve resolved spelling, including ports and IPv6 brackets. Omit userinfo. Missing relative-target components are empty structural strings |
| Path | Use the resolved `EscapedPath`. Publish it as one value only when the outer path and every actual pathname parameter contribution are public and no private base pathname contributes |
| Query | Sort resolved keys lexically. Preserve value append order and disclosure per occurrence after base, path and builder composition |
| Headers and cookies | Treat ordinary values as private. Credential headers and compound `Cookie` values stay private even through owner-aware header setters. An explicitly owner-marked cookie value can be present |
| Body media | Project only generated library media types. Caller headers and reader-supplied types remain private. Multipart keeps its base media type without a generated boundary |
| Multipart | Project structural field names and occurrence counts. A file row exposes only its field name and order |

A non-empty base path other than `/` contributes private path data. An absolute
request overrides the base path. Only actual pathname replacements affect the
pathname's disclosure, and owner-marking the outer path applies only to the
pathname. Query and fragment replacements, absent matches, and userinfo do not
publish path data. A private substitution in scheme, authority, or a query name
fails closed. Fragments never enter the projection. Structural names must be
safe to expose.

The closed set of generated body media types comprises `application/json`,
`application/xml`, `application/yaml`, `text/plain`,
`application/x-www-form-urlencoded`, and `multipart/form-data`. Explicit
`Content-Type` values stay private even when owner-marked or spelled like a
generated type. Byte and reader selections expose no generated media type.

### Errors and cancellation

Observe context after retained errors and at checkpoints between bounded
projection loops. Preparation uses the caller context and creates no
request-local delivery deadline. Report `ErrPreparationInvalidBudget`,
`ErrPreparationBodyTooLarge`, or `ErrPreparationNotPreparable` for the matching
condition. Preserve cancellation and deadline classifications.

Method or URL preflight and nil context return `ErrRequestCreationFailed`
without exposing raw URL errors. Invalid static multipart structure returns
`ErrInvalidConfigValue` with fixed text. Missing semantic Content-Type for a
typed selection returns `ErrUnsupportedContentType`; after the builder
removes its generated type, a client default alone is insufficient. Retained
builder errors use fixed text, preserving only package-owned classifications.
Inspection errors withhold caller URL, payload and collaborator causes.

The result is a point-in-time projection. A later `Send` or `SendStream`
independently resolves its request, including mutable typed inputs and the
state of provider-supplied encoders.

## Preparation Errors

Fluent helpers that cannot return an error directly retain the first preparation
failure on the builder. This applies to `QueriesStruct`, `Form`, `FormFields`,
invalid or typed-nil request-local `Auth`, and nil entries passed to
`AddMiddleware`. It also applies to negative request-local timeout, retry count,
and buffered response limit values.

`Send` and `SendStream` return that original cause before taking a client
snapshot, deriving a context, opening or encoding a body, applying middleware,
or calling the transport. Later fluent calls do not replace the first cause.
Logging MAY report the failure but MUST NOT be its only caller-visible channel.

## Disclosure Capability

The owner-aware methods attach an explicit disclosure declaration to an input occurrence.

```go
type Value struct { /* private */ }
type Payload struct { /* private */ }

func Public(string) Value
func PublicPayload([]byte) Payload
func (b *RequestBuilder) PathValue(Value) *RequestBuilder
func (b *RequestBuilder) PathParamValue(name string, value Value) *RequestBuilder
func (b *RequestBuilder) QueryValue(name string, value Value) *RequestBuilder
func (b *RequestBuilder) HeaderValue(name string, value Value) *RequestBuilder
func (b *RequestBuilder) AddHeaderValue(name string, value Value) *RequestBuilder
func (b *RequestBuilder) CookieValue(name string, value Value) *RequestBuilder
func (b *RequestBuilder) FormFieldValue(name string, value Value) *RequestBuilder
func (b *RequestBuilder) TextValue(Value) *RequestBuilder
func (b *RequestBuilder) BytesPayload(Payload) *RequestBuilder
```

`Value` is an input-side disclosure capability and is intentionally distinct
from the existing policy-result type `PreviewValue`.

Legacy entries remain valid and default to Private. Capability values have
private fields, a private zero value, no raw accessor, no `Reveal`, and no
value-revealing formatter or serializer; any default formatting path uses only a
fixed disclosure-safe marker. `PublicPayload` copies caller bytes. Repeated owner
values use repeated single-value calls. Base URL and typed body values participate
through their ordinary private setters.

Owner siblings preserve the existing mutation language: `PathValue` replaces the
complete selected path, and `PathParamValue` replaces the named path-parameter
entry just as `PathParam` does;
`QueryValue`, `CookieValue`, and `FormFieldValue` append an occurrence;
`HeaderValue` replaces the request-local header name and `AddHeaderValue`
appends within that name. Cookie occurrences follow the source precedence and
occurrence-preservation rules defined under Request Metadata. `TextValue` and
`BytesPayload` replace the current body selection with builder-owned in-memory
data; `BytesPayload` copies the supplied payload bytes into that storage. Typed
JSON/XML/YAML methods are intentionally absent. All owner header mutations
update ordered-header intent using the same synchronization rules as their legacy
counterparts.

## Path and Query Construction

A builder MAY define:

- path replacement through `Path`, `PathValue`, `PathParam`, `PathParamValue`,
  `PathParams`, and `DelPathParam`
- query parameters through `Query`, `Queries`, `QueriesStruct`, and `DelQuery`

Path parameters use `{name}` placeholders and MUST be URL-path-escaped before dispatch.
`PathParamValue` has the same replacement and `url.PathEscape` behavior as
`PathParam`, but records an owner-approved value for Prepare. `PathParam` and
`PathParams` remain private inputs. `DelPathParam` removes either kind of entry.
For preparation, only a placeholder actually replaced in the resolved pathname
participates in pathname taint; occurrences in scheme, authority, query names,
userinfo, or fragment follow their existing privacy rules, and unmatched
parameters do not affect pathname disclosure. A public parameter does not by
itself authorize the outer path: `PathValue(Public(...))` remains required for
pathname projection.

Dispatch uses one resolver for base URL, request path, path params, absolute
URLs, and query composition. Base URL paths and request paths are joined without
accidental slash loss or duplication. For a relative request path, query values
from the base URL, request path, and builder are combined in that order. Values
are appended rather than replaced, so repeated keys remain repeated. An
absolute request URL overrides both the base path and base query.

An absolute request URL without added query values preserves its raw query
string, including semicolons or percent escapes that cannot be parsed as
form values. When a relative URL or builder query values require merging,
malformed request-path query syntax fails URL preflight with
`ErrRequestCreationFailed` before body preparation or transport dispatch.

## Request Metadata

A builder MAY define request-local metadata through:

- `Header`, `Headers`, `AddHeader`, `DelHeader`
- `OrderedHeaders`
- `Cookie`, `Cookies`, `DelCookie`
- `ContentType`, `Accept`, `UserAgent`, `Referer`
- `Auth`

Metadata applies in this order: client headers, client auth, request-local
headers, request-local auth. Each later layer replaces same-name values from
earlier layers, so Authorization has one unambiguous owner and value set.

Request-local headers override client default headers with the same header name,
using case-insensitive header-name matching. Request-local `AddHeader` adds
values within the request-local header set; it does not preserve an older client
default value for that same header name.

Cookie sources apply in increasing precedence: client `Cookie` headers,
`WithCookies` defaults, request-local `Cookie` headers, then explicit
`Cookie` / `CookieValue` occurrences. Cookie names are case-sensitive. For each
name, the highest-precedence source containing that name replaces all
same-name occurrences from lower sources. Every occurrence within the winning
source is retained in its original order, including repeated names. Surviving
sources are concatenated in precedence order; map-based setters do not promise
map iteration order.

For example, `Cookie("theme", "first").Cookie("other", "middle").Cookie("theme",
"second")` retains those three occurrences in that order, replacing any
same-name defaults. Preview preserves their names, Prepare preserves each
occurrence's disclosure state, and delivery serializes the selected occurrences.

Repeated `WithCookies` options replace configured defaults by name, including
when deriving a client with `Clone`. `DelCookie` removes all explicit request
occurrences for the supplied names; it does not remove client defaults or
cookies supplied through headers.

`OrderedHeaders` accepts an `orderedobject.Object[[]string]` where keys are
header names and values are all values for each header. It sets request-local
header values and preserves insertion order as request intent. Pseudo-headers
are retained in ordered metadata for supporting HTTP/2 or HTTP/3 transports,
but are not applied to `net/http` header maps.

When ordered headers are active, all request-local header helpers that mutate
headers, including `Header`, `AddHeader`, `DelHeader`, `ContentType`, `Accept`,
`UserAgent`, `Referer`, and body helpers that set `Content-Type`, MUST keep the
ordered metadata in sync with the semantic `http.Header` values.

After auth and cookie precedence is applied, every existing non-pseudo ordered
entry is synchronized to the final semantic values. Pseudo-header entries stay
as intent and are never inserted into `http.Header`.

If a request-local plain header overrides a client ordered default without
supplying request-local ordered metadata for that header, the client ordered
metadata for that header is removed so supporting transports do not observe
stale default values.

Authentication remains the existing mutation contract:

```go
type AuthMethod interface {
	Apply(*http.Request)
	Valid() bool
}
```

The existing construction/request-helper validation still calls `Valid` for the
configured auth and rejects nil or typed-nil auth. A non-nil caller-defined auth
that passes that existing validation remains valid for delivery, but Prepare
returns `ErrPreparationNotPreparable` before it calls `Valid` or `Apply` again.
Client auth and request-local auth are both active delivery collaborators; Prepare
checks both independently, even when request-local auth will override the final
Authorization header. An unknown shape at either layer is therefore not
preparable.
Preview also never calls unknown/caller-defined `Valid` or `Apply`. Prepare
recognizes `BasicAuth`, `BearerAuth`, and `CustomAuth` as built-in shapes without
invoking their methods; a package-private shape helper owns only that recognition
and field-qualification rule. If a caller mutates an installed built-in auth pointer
so its required field becomes empty, Prepare returns fixed `ErrInvalidConfigValue`
without calling `Valid` or `Apply`. Delivery keeps the existing order of client
headers, client auth, request-local headers, then request-local auth; therefore
request-local auth wins over an explicit request-local Authorization header, and
Prepare exposes only a redacted Authorization occurrence. Built-in `Apply` remains
the delivery formatting path. A future preparation-aware signing contract,
including any body digest semantics, requires a separate specification and must
not replace this interface.

## Body Selection and Encoding

Each builder owns one body selection. Every body setter atomically replaces the
previous selection, so the last setter determines the outbound payload:

- `JSON`, `XML`, `YAML`, and `Text` select their named encoding.
- `Bytes`, `Reader`, and `SizedReader` select a raw body.
- `Form`, `FormFields`, and `FormField` select a URL-encoded form.
- `Multipart` selects the multipart builder.

Repeated `FormField` and `FormFields` calls are additive while the current
selection is a form. The first such call after another body kind starts a new
form instead of reviving older fields.

`JSON`, `XML`, `YAML`, `Text`, form, and multipart generate their corresponding
content type. A later explicit request-header call owns `Content-Type` instead.
`Bytes` preserves an explicit caller header but removes a media type generated by
the body it replaces. `Reader` generates a media type only when its
`contentType` argument is non-empty and is one-shot unless the reader is
seekable and sized. Changing `Content-Type` after a typed setter does not change
which encoder that setter selected.

`SizedReader(r io.Reader, contentType string, contentLength int64)` selects an
explicitly one-shot raw body with an exact non-negative length, independently of
replayability. It never reads, seeks, or snapshots the reader and always leaves
`http.Request.GetBody` nil, including for sized/seekable readers. Negative lengths
record `ErrInvalidConfigValue` before dispatch; zero sends an empty body. A later
body setter replaces this length together with the selected source. Preview may
report the declared length and known non-replayability without consulting the
reader; Prepare continues to redact its opaque contents. The normal transport
contract validates actual bytes against a positive declared length.

`Reader` and `SizedReader` borrow a plain `io.Reader`. A source implementing
`io.ReadCloser` is closed once as part of request cleanup. A zero-length
`SizedReader` skips both reads and closing. `Send` and unsuccessful `SendStream`
return after the request body can no longer read the source. Successful
`SendStream` leaves that cleanup to `StreamResponse.Close()`.

`Encoder.Encode` returns an `io.Reader` whose complete lifecycle contract is
reading. The request pipeline reads the value and MUST NOT discover or invoke
an additional `Close` method based on its dynamic type.

For Prepare, legacy text, byte, form, typed, reader, filename, and part-content
data are Private by default. Owner siblings may mark supported in-memory data
Public; they do not change body selection or delivery serialization. Typed
JSON/XML/YAML bodies are always structural in Prepare: the configured encoder and
the caller value's marshal hooks are never called. A caller that needs public
encoded bytes must create them before entering this package and pass an owned
`PublicPayload` through `BytesPayload`. The retained-byte budget applies to the
result projection, not to allocations made before that handoff.

The builder does not infer content type from Go value shape. Non-raw encoded
bodies without an explicit content type fail before dispatch.

`Form` and `FormFields` accept `url.Values`, `map[string][]string`,
`map[string]string`, or a struct encoded from `url` tags. They do not infer
multipart files from `map[string]any`.

`JSON(nil)` encodes JSON `null`. `Form(nil)` selects a real empty URL-encoded
form. `Multipart(nil)` records `ErrInvalidConfigValue` and fails before body or
transport work.

`Multipart` is the only multipart upload vocabulary. It supports fields, file
readers, bytes, strings, explicit file metadata through `FilePart`, custom
boundaries, and explicit retry buffering through `Replayable(maxBytes)`. Without
`Replayable`, multipart bodies stream and are not replayable after the first
transport attempt.

The `Multipart` container and each `FilePart.Body` are borrowed. The multipart
writer reads nested bodies but MUST NOT close them based on their dynamic type.
Callers MUST NOT mutate the container, typed values, encoders, auth methods, or
nested parts concurrently with any request exit; the caller retains ownership
of all of those collaborators.
The outer `http.Request.Body` follows the standard transport contract and is
closed by the transport for each attempt or redirect hop.

For the default non-replayable streaming path, `Send` does not return until the
multipart producer can no longer access a borrowed `FilePart.Body`, including
when delivery or response handling fails. A non-EOF source error is preserved
and prevents `Send` from returning a response. A successful `SendStream` may
return while the producer is still reading; the caller must keep each borrowed
part open until `StreamResponse.Close()` returns. A `SendStream` failure
completes producer cleanup before returning, including when it retains closed
response metadata. Reading the response to EOF or closing `StreamResponse.Body()`
alone does not complete that cleanup. `Replayable(maxBytes)` continues to read
and buffer parts during synchronous delivery materialization instead.

The library never closes a borrowed part. Request cancellation and timeout stop
the library-owned pipe but cannot forcibly interrupt an arbitrary in-progress
`FilePart.Body.Read`. Consequently `Send`, a failed `SendStream`, or
`StreamResponse.Close()` may wait beyond the request deadline until that read
returns. A source that may block must have its own way to be unblocked.

Prepare projects an opaque `Reader` structurally without reading or closing it.
Multipart preparation is structural only: it retains field names, value counts,
and file-field order, never creates a boundary or producer, and never reads or
closes a borrowed part; its body data is redacted. It retains the existing
seekable+sized replay probe for Send, but
does not turn that probe into a new public reader source contract. A future
reopenable source must define retry and redirect behavior before being added.

> **Why**: One replaceable selection makes the fluent call order equal the
> payload order and prevents stale body sources or generated metadata from
> resurfacing.
>
> **Rejected**: Fixed source priority, merged multipart/form/arbitrary bodies,
> and a public generic `Body(any)` mode switch.

## Timeout and Retry Overrides

A builder MAY define request-local delivery policy through:

- `Timeout`
- `Retry`
- `NoRetry`

Positive `Timeout` bounds the entire request delivery, including retries and
response reading. The effective deadline is the earlier of the parent context
deadline and the request-local deadline. It never extends a parent's deadline
or cancels the parent when the request finishes or reaches its local limit.

The deadline stops the default streaming multipart request pipe. A raw reader
or borrowed `FilePart.Body` can remain blocked in `Read` beyond the deadline.
`Send`, unsuccessful `SendStream`, and `StreamResponse.Close()` wait for those
reads to return before completing request cleanup.

Zero timeout means no request-local deadline. A negative timeout is invalid and
returns `ErrInvalidConfigValue` through the preparation-error contract.

`Retry(policy)` replaces the client retry policy for that request.
`NoRetry()` disables retries even when the client has a positive default.

`RetryPolicy.Max` is the number of retries after the initial attempt. Zero means
no retries. A negative value is invalid and returns `ErrInvalidConfigValue`
before dispatch; private normalization remains defensive and is not the public
input contract.

Request bodies that can be replayed SHOULD be restored before each retry attempt.
Non-replayable bodies MUST NOT be retried after the first attempt once delivery
has started.

## Buffered Response Limit

`MaxResponseBodyBytes(maxBytes int64)` sets the ceiling for bytes buffered by
`Send` for one request. Zero means unlimited. A negative value is invalid and
follows the preparation-error contract.

The ceiling applies to the final response selected by retry and redirect
delivery. Exceeding it returns no partial `Response` and matches
`ErrResponseBodyTooLarge`. `SendStream` does not apply a positive buffering
ceiling because the caller owns streaming reads.

## Middleware and Streaming

A builder MAY attach request-local middleware with `AddMiddleware`.

`AddMiddleware` mutates the builder in place and does not return `*RequestBuilder`.

`Send(ctx)` returns a buffered `Response`. `SendStream(ctx)` returns an
unbuffered `StreamResponse` whose body is owned by the caller.

## Dispatch

The package has exactly three request exits:

- `Preview`: `compile -> structural project` with no collaborator materialization;
- `Prepare`: `exit-specific preflight -> compile -> optional inspect -> sanitized
  project` with no root delivery activity;
- `Send` / `SendStream`: `compile -> delivery materialize -> delivery`.

All three begin from the same private request-plan facts. The plan freezes
library-owned values and container structure at compile time; borrowed
collaborators remain borrowed and the builder is not made concurrency-safe.

`Send(ctx)`:

1. returns any retained preparation error;
2. snapshots client state;
3. resolves the URL and asks `http.NewRequestWithContext` to validate the
   context, method, and resolved URL with no body;
4. derives the request timeout context and only then opens or encodes the body;
5. constructs the outbound `http.Request` and applies auth, headers, and cookies;
6. executes middleware and retry policy; and
7. buffers the response within the request-local byte ceiling and returns a
   complete `Response`, or no response with `ErrResponseBodyTooLarge`.

Invalid context, method, or resolved URL returns `ErrRequestCreationFailed`
before streaming producers start. URL-resolution and retained preparation errors
have the same no-open guarantee. The library does not read or close a caller
body source on these preflight failures.

URL preflight and terminal transport errors omit URL userinfo, query values, and
fragments from returned and logged diagnostics. `Preview` returns a fixed
`ErrRequestCreationFailed` for invalid method or URL preflight and does not
expose the underlying cause. `Send` and `SendStream` retain or wrap their
existing request-creation causes; terminal transport causes and standard
`errors.Is` / `errors.As` classifications remain inspectable.

`SendStream(ctx)` follows the same request-body materialization and delivery path, but returns a
`StreamResponse` without buffering the response body. The caller must close the
stream response.

Client mutations after `Send` starts do not affect that in-flight request, but
mutating a builder concurrently with any exit is outside the contract.

## Forbidden

- Do not chain `AddMiddleware`; it is a mutator, not a fluent builder method.
- Do not add a `Custom(path, method)` alias; arbitrary request creation is
  method-first through `Request(method, path)`.
- Do not assume `Timeout` extends an earlier parent context deadline.
- Do not add body aliases or content-type inference that obscure `JSON`, `XML`,
  `YAML`, `Text`, `Bytes`, `Reader`, form, and multipart ownership.
- Do not replace `AuthMethod` or add a preparation-time reveal switch.

## Contract Invariants

- Builder creation and mutation boundaries are explicit.
- Body selection and generated content-type ownership are explicit.
- The retry-override rule and request body replay behavior are documented.
- Preview remains structural and detached.
- Prepare is retained-byte-limited, sanitized, and not sendable.
