# Building and inspecting requests

Choose the HTTP method and path template when creating the builder.

```go
func (c *Client) Request(method, path string) *RequestBuilder
func (c *Client) RequestValue(method string, path Value) *RequestBuilder
```

`Request` and the verb helpers (`Get`, `Post`, `Delete`, `Put`, `Patch`,
`Options`, `Head`, `Connect`, `Trace`) keep the template private.
`RequestValue` accepts an explicitly approved template through `Public`.
An empty method resolves to `GET`. To change the method or template, create
another builder. Parameters, metadata, bodies and policy remain mutable.

A builder is reusable and single-owner. Each exit snapshots client
settings, library-owned values, and container structure. Later changes to
client settings leave the in-flight snapshot intact. Callers serialize builder
mutations with exits and keep borrowed inputs, including typed values, encoders,
auth methods, multipart containers, and parts, stable during each exit.

| Exit | Result and effects |
| --- | --- |
| `Preview(ctx)` | Detached `*RequestPreview` with structural facts |
| `Prepare(ctx, PrepareOptions{MaxPreparedBodyBytes: n})` | Detached `*RequestPreparation` with approved data within the retained-body budget |
| `Send(ctx)` | Delivered `*Response` with a complete buffered body |
| `SendStream(ctx)` | Delivered `*StreamResponse` that the caller reads and closes |

The exits share resolved request facts. Inspection leaves the builder usable and
requires no cleanup. A subsequent send takes a fresh snapshot, including any
then-current typed inputs and configured encoder state.

## Path and query construction

`PathParam`, `PathParams` and `PathParamValue` replace named entries used for
`{name}` substitutions. The resolver applies `url.PathEscape` once per value.
For a public template `/posts/{id}` and approved parameter `a/b`, preparation
shows `/posts/a%2Fb` when no private base path contributes. Changing `id` to
`b` before sending yields `/posts/b` without changing the earlier snapshot.
`DelPathParam` removes named entries. `Query`, `Queries`, and `QueriesStruct`
append values, and `DelQuery` removes named entries.

Relative targets join a non-empty request path to the base path with one slash
at the join. An empty request path preserves the base path. Queries append
values from the base, path, and builder in that order. An absolute
target replaces the base path and query. Without builder query values, an
absolute target preserves its raw query, including semicolons or percent escapes
that fail form parsing. Malformed request query syntax when merging is required
returns `ErrRequestCreationFailed` before body materialization.

`QueryEncoded(name, value)` appends a private occurrence with an already
encoded value. The builder encodes the logical name and preserves the supplied
value bytes, including literal separators such as `,` and `|`. An empty value
writes `name=`. `DelQuery` removes both ordinary and encoded builder
occurrences by logical name. The shared request plan rejects malformed percent
escapes, raw `&`, `=`, `;`, `#`, and bytes outside visible ASCII with
`ErrRequestCreationFailed`, without disclosing query data.

## Request metadata

`Header` and `Headers` set request-local header values. `AddHeader` appends within
the request-local set, and `DelHeader` removes entries. `ContentType`, `Accept`,
`UserAgent`, and `Referer` set their named headers. Merge in order from client
headers through client auth, request headers, and request auth. Each later
layer replaces same-name values case-insensitively. A request-local append to
a defaulted header wins with the request-local values.

`OrderedHeaders` takes a `HeaderOrder` slice of names and all
values. Its insertion order is transport intent. Every request-local header
mutation, including generated `Content-Type` and owner-aware setters, keeps the
intent synchronized. After auth and cookie precedence, existing non-pseudo
entries reflect the final semantic values. A plain request-local override drops
the corresponding client ordered entry unless the request supplies its own
ordered entry. Pseudo-headers remain intent for supporting HTTP/2 or HTTP/3
transports and stay out of the `net/http` header map.
At each hop, `OrderedHeaders(req)` returns a detached copy with ordinary
values from the current request. It drops removed entries, including
credentials stripped on redirects and payload headers removed on a GET.

Cookie precedence increases from client `Cookie` headers through `WithCookies`
defaults, request `Cookie` headers, and explicit `Cookie` or `CookieValue` entries.
For each case-sensitive name, keep all occurrences from its highest-precedence
source. Concatenate surviving entries in source order, preserving occurrence
order within each source. Map-based setters carry no iteration-order guarantee.
For example, explicit `theme=first`, `other=middle`, and `theme=second` replace
lower-priority occurrences of both names and keep that order. Repeated
`WithCookies` options replace defaults by name, including in `Clone`.
`DelCookie` removes all explicit request occurrences of the named cookies.
Defaults and headers remain eligible.

```go
type AuthMethod interface {
	Apply(*http.Request)
	Valid() bool
}
```

Configuration and request-local `Auth` reject nil or typed-nil auth and call
`Valid` on non-nil values. Delivery runs `Apply` in the merge order above.
Inspection checks both active layers, even when request auth owns the final
Authorization header. It checks `BasicAuth`, `BearerAuth`, and `CustomAuth` values
and non-nil pointers by shape and required fields, without calling either
method. Changed built-in pointer fields that fail validation yield fixed
`ErrInvalidConfigValue`. Prepare exposes a redacted Authorization occurrence.
An unknown active auth shape yields `ErrInvalidConfigValue` in Preview and
`ErrPreparationNotPreparable` in Prepare.

## Body selection and encoding

The builder owns one selected body. The last selection wins, including its
source and any declared length.

| Setters | Selection |
| --- | --- |
| `JSON`, `XML`, `YAML`, `Text`, `TextValue` | Named encoding |
| `Bytes`, `BytesPayload`, `Reader`, `SizedReader` | Raw body |
| `Form`, `FormFields`, `FormField`, `FormFieldValue` | URL-encoded form |
| `Multipart` | Multipart fields and file parts |

`FormField`, `FormFieldValue`, and `FormFields` append to the active form or
start a new one after another body kind. `Form` and `FormFields` accept
`url.Values`, `map[string][]string`, `map[string]string`, or structs encoded
using `url` tags. File uploads use `Multipart` and explicit `FilePart` metadata.
`JSON(nil)` encodes `null`, `Form(nil)` selects an empty form, and
`Multipart(nil)` retains `ErrInvalidConfigValue` before dispatch.

Named encodings, form, and multipart generate their media types. A later
explicit request header owns `Content-Type` while the selected encoder stays
the same. `Bytes` removes the previous generated type and keeps any explicit
type. Reader setters generate a type only when supplied one. Body choice comes
from the setter, and a typed selection without a semantic content type fails
before dispatch with `ErrUnsupportedContentType`. A client default alone is
insufficient after removing the builder's generated type.

`Reader(r, contentType)` selects an opaque source, with replay available to
eligible seekable and sized sources. `SizedReader(r, contentType, contentLength)`
declares an exact non-negative length and selects one-shot delivery. It leaves
`GetBody` nil even for seekable inputs and performs no replay probe. A negative
length retains `ErrInvalidConfigValue`. A zero-length selection sends an empty
body and skips source reads and close. The transport checks actual bytes against
a positive declared length.

For raw readers, cleanup closes a source implementing `io.ReadCloser` once.
If taking a replay snapshot fails, delivery closes that source before
returning the setup error. Both the snapshot and close causes remain
matchable with `errors.Is` without exposing caller error text.
An `Encoder.Encode` result is borrowed under its `io.Reader` contract,
regardless of the result's dynamic type. Multipart also borrows each
`FilePart.Body` without closing it. It accepts fields and file readers, bytes,
or strings, supports explicit boundaries, and streams by default.
`Replayable(maxBytes)` buffers parts during synchronous delivery
materialization. The transport closes the outer request body per attempt or
redirect hop. [Replay and cleanup](41-delivery.md#request-body-replay)

`Multipart.FieldWithContentType(name, value, contentType)` adds an ordinary
field with explicit part media. It writes the value unchanged and uses the same
`Content-Disposition` as `Field`, with a quoted `name` and no `filename`.
An empty media type behaves like `Field`. A nonempty media type requires a type
and subtype with valid optional MIME parameters. ASCII control characters other
than horizontal tab are invalid in typed field names and media types. Invalid
field headers yield `ErrInvalidConfigValue` before dispatch or file reads. `Field`
and `FieldWithContentType` preserve the append order of values for the same
name. Inspection counts both as ordinary fields and withholds their data and
part media types.

## Disclosure capability

`Public(string)` returns a `Value`. `PublicPayload([]byte)` returns a `Payload`
with a copy of the input. They carry approval for individual occurrences.
Their private zero values and fixed-format markers keep raw data out of
accessors, formatting, and serialization. Ordinary strings and byte slices,
the base URL and typed body values are private by default. The methods below
record disclosure approval without changing how the request is delivered.

| RequestBuilder method | Mutation |
| --- | --- |
| `PathParamValue(name, Value)` | Replace the named path parameter with the same escaping as `PathParam` |
| `QueryValue(name, Value)`, `CookieValue(name, Value)`, `FormFieldValue(name, Value)` | Append one occurrence per call |
| `HeaderValue(name, Value)`, `AddHeaderValue(name, Value)` | Replace or append request-local header values, respectively |
| `TextValue(Value)`, `BytesPayload(Payload)` | Select builder-owned text or bytes, copying the payload bytes into builder storage |

To prepare public encoded bytes, encode outside the library and pass the result
through `BytesPayload(PublicPayload(data))`. Typed encoding remains a delivery
operation.

## Request Preview

`Preview` takes one client snapshot and returns detached structure before
delivery. A positive `Timeout` bounds inspection when the caller context has
no deadline. An existing context deadline governs inspection when present.
Accessors copy slices, URLs, and nested manifests. The result holds no
transport request or caller-owned references.

`PreviewValue` distinguishes `unknown`, `omitted-by-policy`, and `present`.
`Value()` returns an empty string for either non-present state. Present values
can also be empty.

| Accessor | Projected facts |
| --- | --- |
| `Method`, `Target`, `URL` | Effective method, resolved scheme and host, omitted path. The detached URL carries only scheme and host |
| `Query` | Lexically sorted keys and each key's value multiplicity, with values omitted |
| `Headers`, `OrderedHeaders` | Header occurrences and ordered intent, omitting values except the single semantic `Header.Get("Content-Type")` value |
| `Cookies` | Names in precedence order, with values omitted. Parse header cookies using `http.Request.Cookies` rules, including filtering and count limits. Include typed cookies only when their name passes the name check from `http.Cookie.Valid` |
| `ContentType` | Final semantic header. When the generated multipart type is active, omit it because no automatic boundary is created. A later explicit type is visible |
| `Body` | Selection kind, presence, media type before header precedence, static length and replay facts, and an optional multipart manifest. Selected body data is omitted |

| Selection | Static body facts |
| --- | --- |
| None | `PreviewBodyNone`, unknown presence |
| Text or bytes | Present, including empty input, with known length and replayability |
| Form or typed encoding | Present and replayable, with unknown encoded length |
| `Reader` | Present with any supplied type, unknown length and replayability |
| `SizedReader` | Present with declared length and known non-replayability |
| Multipart | Present with a structural media type and detached manifest |

A multipart manifest sorts field names, preserves value multiplicity and file
order, and exposes each file's field name, filename, and explicit content type.
An explicit boundary is present and an automatic boundary stays unknown.
`Replayable(maxBytes)` reports replayability. Overflow is checked during
delivery because inspection leaves the parts unread.

## Request Preparation

`Prepare` validates the receiver, retained error, context, and budget. It
compiles one request snapshot and then checks static body and target
eligibility. It uses the caller context and checks cancellation during bounded
projection, without deriving a delivery deadline.

The result exposes method, resolved target, query, semantic and ordered
headers, cookies, and selected body facts through detached accessors.
`PreparedString` and `PreparedBytes` have `redacted` and `present` states.
Redacted zero values retain no private data. Present empty values stay
distinguishable. An absent selection appears in the enclosing structure, such
as an empty query or nil multipart manifest.

| Data | Disclosure rule |
| --- | --- |
| Scheme and authority | Preserve resolved spelling, ports, and IPv6 brackets. Withhold userinfo. Missing components are empty structural strings |
| Path | Publish the whole resolved `EscapedPath` only when the outer path and every substituted pathname parameter are public and no private base pathname contributes |
| Query | Sort resolved keys lexically and preserve append order and disclosure per occurrence |
| Headers and cookies | Ordinary values require approval. Credential headers, compound `Cookie` header values, and explicit `Content-Type` stay private. An explicitly approved cookie value can be public |
| Body media | Expose generated `application/json`, `application/xml`, `application/yaml`, `text/plain`, `application/x-www-form-urlencoded`, or `multipart/form-data`. Bytes and reader-supplied types stay private. Omit generated multipart boundaries |
| Multipart | Expose field names, occurrence counts, and file-field names in order. Withhold filenames, part content types, and data |

A non-empty base path other than `/` is private. An absolute target overrides
the base path. Only substitutions in the effective pathname affect the path.
Query and fragment substitutions, unmatched parameters, and userinfo give no
pathname approval. Private substitutions in scheme, authority, or a query name
return `ErrPreparationNotPreparable`. Structural names must be safe to expose.
Fragments are withheld. Private path, query, fragment, and userinfo data
cannot be partially disclosed.

Only approved text and bytes, or a non-empty form whose every occurrence is
approved, may yield present body data. The form uses `url.Values.Encode`
ordering and escaping. `Text` and `Bytes` supply private data. For these
setters, empty forms, forms containing any private value, typed encodings,
readers and multipart, preparation returns structure with redacted body data.
Multipart inspection validates static metadata without opening a part.

`MaxPreparedBodyBytes` must be non-negative. Zero permits no retained bytes.
The budget covers `PreparedBody.Data`. Reject known oversized text or bytes
before copying. For form data, check an overflow-safe lower bound before
encoding and the exact size before retaining data. Report
`ErrPreparationBodyTooLarge` for overflow and `ErrPreparationInvalidBudget` for
a negative budget. The budget excludes encoding workspace and caller memory
used before `PublicPayload`.

## Preparation errors and inspection boundaries

Helpers that cannot return an error keep the first preparation error. This
includes `QueriesStruct`, `Form`, `FormFields`, invalid auth, nil middleware
entries, invalid body lengths, and negative timeouts, retry counts, or
response limits. Configuration violations match `ErrInvalidConfigValue`.
Later calls keep the original cause.

Inspection returns retained errors with fixed text and package-owned
`errors.Is` classifications such as `ErrInvalidConfigValue` and
`ErrUnsupportedFormFieldsType`. Caller and library causes stay private and
unavailable through `errors.As`. A nil context or failed method or URL
preflight returns `ErrRequestCreationFailed` without caller URL details.
Canceled or expired contexts preserve their classifications. Static multipart
checks reject invalid boundaries, negative replay limits, empty file fields,
and nil or typed-nil part bodies with fixed `ErrInvalidConfigValue`. Typed body
content-type failures and unknown auth retain the classifications above.

Inspection may use a bodyless standard request for method and URL validation.
It leaves serialization, auth methods, encoders and marshal hooks, all reader
methods, automatic multipart boundaries and producers, cookie jars, middleware,
retry and backoff, redirects, proxy selection, logging, and transport to
delivery.

## Timeout and retry overrides

`Timeout(d)` with a positive duration bounds delivery, retries, and response
reads at the earlier of the local deadline and the parent deadline. A zero
duration disables the request-local deadline. Cancellation of the request
leaves the parent context untouched.

`Retry(policy)` replaces the client policy for the request. `NoRetry()`
disables it. `RetryPolicy.Max` counts retries after the initial attempt,
with zero allowing one total attempt. Replay restores the body through
`GetBody` before retry and supplies the same byte-equivalent body for
307 and 308 redirects. A retry that needs a one-shot body returns
`ErrRequestBodyNotReplayable`. [Retry policy](41-delivery.md#retry-policy) · [Request body replay](41-delivery.md#request-body-replay)

## Dispatch

`Send` and `SendStream` return a retained preparation error before snapshot,
context derivation, body access, middleware, or transport. Otherwise they
snapshot client settings and preflight context, method, and resolved URL with a
bodyless standard request. Invalid preflight leaves caller sources unopened
and unclosed. Delivery then derives the timeout context, materializes the body,
applies metadata and auth, and runs middleware and transport with the effective
retry and redirect policy. `AddMiddleware` mutates in place without a fluent
return value. Both sends return a nil response on error. Once delivery starts,
`DeliveryError` exposes safe causes and numeric facts without headers or URLs.
[Middleware](40-middleware-architecture-specs.md) · [Delivery](41-delivery.md)

`MaxResponseBodyBytes(n)` caps the final response buffered by `Send` after
retries and redirects. Zero permits unlimited buffering. Exceeding the limit
returns `ErrResponseBodyTooLarge` without a partial response. `SendStream`
leaves reads to its caller and bypasses the buffering limit.
[Buffered ownership](22-response-api-specs.md) · [Streaming ownership](23-streaming-api-specs.md)

`Send` and failed `SendStream` wait until request-body cleanup prevents further
access to raw sources and borrowed multipart parts. A non-EOF multipart source
error remains visible and prevents buffered response success. Successful
`SendStream` can return before cleanup completes. Keep borrowed parts open
until `StreamResponse.Close()` returns, even after EOF. Closing `Raw().Body`
runs that same operation. Cancellation stops the library pipe.
A blocked source read can delay cleanup beyond the deadline, so a caller-owned
blocking source requires a way to unblock it.
[Cancellation and cleanup](41-delivery.md#cancellation-and-cleanup)

## Verification

Run `task test` from the root. The preparation, preview, and plan behavior
tests cover projection and disclosure. Body, multipart, stream, deadline, retry,
and redirect tests cover source access, request completion, and replay.
