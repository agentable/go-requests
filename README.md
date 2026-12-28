# go-requests

Send HTTP requests from Go with a reusable client. Put shared settings such
as the base URL and timeout on the client, then build each request separately.

## Features

- [Fetch and decode JSON](#fetch-a-post) or [send a JSON body](#send-json) with a limit on the buffered response.
- [Inspect a request](#inspect-a-request) before sending it and choose which values a reviewer can see.
- [Retry a read](#retry-a-read) with backoff and [inspect delivery failures](#handle-a-delivery-failure) by status, attempt count and cause.
- [Stream a download](#read-a-stream) to a writer or process a response line by line.

## Install

Install the client in your application module with [Go 1.27.5 or later](go.mod).

```sh
go get github.com/agentable/go-requests
```

## Fetch a post

This example starts a local server and prints `1 hello`. It connects directly,
sets a five-second timeout and limits the response to 1 MiB.

```go
package main

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"time"

	"github.com/agentable/go-requests"
)

func main() {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"id":1,"title":"hello"}`)
	}))
	defer server.Close()

	client, err := requests.New(
		requests.WithBaseURL(server.URL),
		requests.WithTimeout(5*time.Second),
		requests.WithoutProxy(),
	)
	if err != nil {
		fmt.Println(err)
		return
	}
	defer client.CloseIdleConnections()

	resp, err := client.Get("/posts/{id}").
		PathParam("id", "1").
		MaxResponseBodyBytes(1 << 20).
		Send(context.Background())
	if err != nil {
		fmt.Println(err)
		return
	}
	if !resp.IsSuccess() {
		fmt.Println("HTTP", resp.StatusCode())
		return
	}

	var post struct {
		ID    int    `json:"id"`
		Title string `json:"title"`
	}
	if err := resp.DecodeJSON(&post); err != nil {
		fmt.Println(err)
		return
	}
	fmt.Println(post.ID, post.Title)
}
```

`Send` reads and closes the transport body. Check the status before decoding.
An HTTP error status can arrive with a nil Go error. Exceeding the byte limit
returns an error matching `ErrResponseBodyTooLarge` without a partial response.

The default client has **no overall timeout or
buffered size limit**. Retries are off by default.
[Defaults](SPECS/30-defaults.md) · [Buffered responses](SPECS/22-response-api-specs.md)

## Send JSON

For an API that accepts new posts at `/posts`, pass a Go value to `JSON`.
The builder sets `Content-Type: application/json`. If the server creates a
post but its reply gets lost, a repeat request could create a second post.
This helper disables the client's retry policy for the create request.

```go
func createPost(ctx context.Context, client *requests.Client, title string) error {
	resp, err := client.Post("/posts").
		JSON(map[string]string{"title": title}).
		MaxResponseBodyBytes(1 << 20).
		NoRetry().
		Send(ctx)
	if err != nil {
		return err
	}
	if !resp.IsSuccess() {
		return fmt.Errorf("create post returned HTTP %d", resp.StatusCode())
	}
	return nil
}
```

## Inspect a request

Reuse the client and give each builder one owner. `Preview(ctx)` shows the
request structure. Use `Prepare` when a reviewer also needs selected values.
Both leave the builder available for a separate `Send` or `SendStream` call.

```go
request := client.RequestValue(http.MethodPost, requests.Public("/posts/{id}")).
	PathParamValue("id", requests.Public("1")).
	TextValue(requests.Public("hello"))

review, err := request.Prepare(ctx, requests.PrepareOptions{
	MaxPreparedBodyBytes: 64,
})
if err != nil {
	return err
}
fmt.Println(review.Target().Path().Value())       // /posts/1
fmt.Println(string(review.Body().Data().Bytes())) // hello
```

Choose the method and path template once. Ordinary strings stay private.
Approve each path parameter separately. If you change a parameter after
review, the next send uses the new value and the review keeps the old one.

Only mark values public if they are safe to display. Credential headers stay
private. `MaxPreparedBodyBytes` limits retained body data only. Zero allows
no retained bytes. Inspection leaves readers and multipart files untouched
and skips typed JSON, XML, and YAML encoding.
[Request inspection](SPECS/21-request-builder.md)

## Retry a read

For a repeatable operation, set a request timeout and a maximum number of
retries. With `Max: 2` the client makes up to three attempts.

```go
resp, err := client.Get("/posts/1").
	Timeout(3 * time.Second).
	MaxResponseBodyBytes(1 << 20).
	Retry(requests.RetryPolicy{
		Max:     2,
		Backoff: requests.ConstantBackoffStrategy(200 * time.Millisecond),
	}).
	Send(ctx)
if err != nil {
	return err
}
fmt.Println(resp.StatusCode(), resp.Attempts())
```

An earlier parent deadline still applies. A valid `Retry-After` on 429 or 503
sets the delay and skips `Backoff`. Set `IgnoreRetryAfter: true` when your
backoff function chooses and records the delay. To read a header yourself,
use `delay, ok := requests.ParseRetryAfter(value, time.Now())`. Zero seconds
and past dates give a valid zero delay. Invalid or oversized values return
`ok == false`.

For increasing delays, use
`requests.ExponentialBackoffStrategy(100*time.Millisecond, 1.5, time.Second)`.
The first three waits are 100, 150 and 225 ms, with a one-second ceiling.

`NoRetry()` disables client retries for one request.
If a retry requires resending a one-use body, delivery fails with
`ErrRequestBodyNotReplayable`. [Retry and delivery](SPECS/41-delivery.md)

## Handle a delivery failure

A failed `Send` or `SendStream` returns a nil response. Setup errors keep their
original classification. Once delivery begins, use `errors.AsType` to read
the status, attempt count and time spent through cleanup. A rejected redirect
can have a status such as 301. Zero means there was no final response.

```go
if detail, ok := errors.AsType[*requests.DeliveryError](err); ok {
	fmt.Println(detail.StatusCode, detail.Attempts, detail.Elapsed)
}
if limit, ok := errors.AsType[*requests.ResponseBodyLimitError](err); ok {
	if limit.FromContentLength {
		fmt.Println("server declared", limit.ObservedBytes, "bytes")
	} else {
		fmt.Println("read at least", limit.ObservedBytes, "bytes")
	}
}
```

Use `errors.Is` for causes such as `context.Canceled` and
`requests.ErrAutoRedirectDisabled`. A completed 503 response still comes with
a nil Go error. [Delivery outcomes](SPECS/41-delivery.md#delivery-outcomes)

To follow one redirect, pass
`requests.WithRedirectPolicy(requests.NewAllowRedirectPolicy(1))` to
`requests.New`. A second redirect fails with `requests.ErrTooManyRedirects`.
The attempt count stays at one. Run `go run ./examples/fetch-post` in this
repository to try the [local example](examples/fetch-post/main.go).

## Read a stream

Use `SendStream` for large downloads or long-lived responses. Close the
stream even after EOF and check for cleanup errors. This helper uses the
standard `io` and `errors` packages to copy a response to a caller-owned writer.

```go
func download(ctx context.Context, client *requests.Client, dst io.Writer) (err error) {
	stream, err := client.Get("/posts/export").SendStream(ctx)
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, stream.Close()) }()

	if stream.StatusCode() != http.StatusOK {
		return fmt.Errorf("unexpected HTTP status %d", stream.StatusCode())
	}
	_, err = io.Copy(dst, stream)
	return err
}
```

The stream implements `io.ReadCloser`. Closing `stream.Raw().Body` runs the
same cleanup. During an upload, keep borrowed files open until close returns.
A blocked upload read can delay cleanup beyond the request deadline.

The buffered size limit does not apply to streams. After checking the status,
use `data, err := stream.ReadAllLimited(1 << 20)` to read up to 1 MiB from
the current position. An extra byte returns nil data and an error matching
`ErrResponseBodyTooLarge`. Close the stream on every path.

For line-oriented data, `stream.Lines()` uses a 512 KiB scanner limit and
yields read errors. Choose one way to read the stream because the scanner
can read ahead.
[Stream ownership](SPECS/23-streaming-api-specs.md)

## Share an HTTP connection pool

Use `requests.WithSharedHTTPClient(owner)` to borrow an existing transport.
The client copies the timeout, redirect callback and jar reference.
Derived clients keep using the same pool. Configure the transport first
and close idle connections through `owner`. For an independent standard
transport, use `requests.WithHTTPClient(owner)`.

Use `requests.HeaderOrder` for ordered headers. Each entry contains a
`Key` and its `Values`. Order is advisory for the standard HTTP transport.

## Enable YAML

JSON and XML work by default. To send or decode YAML, import
`github.com/agentable/go-requests/yamlcodec` and configure the codecs
you need. HTTP clients that omit this package can build without a YAML parser.

```go
client, err := requests.New(
    requests.WithYAMLEncoder(&yamlcodec.Encoder{}),
    requests.WithYAMLDecoder(&yamlcodec.Decoder{}),
)
```

## Add a transport or profile

| Install | Use |
| --- | --- |
| `go get github.com/agentable/go-requests/browser` | Browser-style header defaults and ordering preferences |
| `go get github.com/agentable/go-requests/fingerprint` | TLS ClientHello profiles |
| `go get github.com/agentable/go-requests/http3` | HTTP/3 transport for `WithTransport` |

Call `client.CloseIdleConnections()` when you finish with a client that has
its own standard transport. Active streams stay open. The method leaves the
shared default transport and borrowed transports alone. Close a custom
transport, including HTTP/3, after its last user finishes.

Use `client.AsHTTPClient()` for an SDK that accepts a standard HTTP client.
The snapshot has its own copy of any configured standard transport. It
excludes builder headers, auth, middleware, and retry policy.
[Transport rules](SPECS/20-client-api-specs.md) · [Profiles](SPECS/25-profile-api-specs.md)

## Development

Use [`task test`](Taskfile.yml) for root module race tests. `task verify` can
rewrite Go source and module files. Use `task verify:all` to include the
extensions.

[Contributing](.github/CONTRIBUTING.md) · [Repository guide](Agents.md)

## License

[Agentable Commercial License](LICENSE)
