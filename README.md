# go-requests

Build, inspect, and send HTTP requests from Go with a reusable client, retries,
and bounded buffered or streaming responses.

## Installation

Use the Go toolchain specified in [go.mod](go.mod).

```bash
go get github.com/agentable/go-requests
```

## Fetch and decode a resource

The example starts a local HTTP server, fetches one post, and prints `1 hello`.
In an application, give the reusable client your API base URL and timeout.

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

You can also run the maintained example. [Example source](examples/fetch-post/main.go)

```bash
go run ./examples/fetch-post
```

## Review a request before sending

Choose the exit according to the caller's task.

| Call | Result |
| --- | --- |
| `Preview(ctx)` | Detached structure with method, safe authority, metadata names, and body shape |
| `Prepare(ctx, opts)` | Detached sanitized values with a retained-byte budget |
| `Send(ctx)` | Delivered response with a buffered body |
| `SendStream(ctx)` | Delivered response with a caller-owned stream |

For an editorial review, explicitly mark the path, parameter, query value and
body text that the review may show. Legacy values are private by default, and
credential-bearing values remain private. Preparation performs no network
delivery and leaves the builder available for a separate send.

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

Use `MaxPreparedBodyBytes` to limit bytes stored in the inspection result.
Opaque readers and multipart files remain unread. Typed JSON, XML, and YAML
appear as body structure without invoking an encoder.
[Request building and disclosure](SPECS/21-request-builder-api-specs.md)

## Set delivery policy

Apply a timeout to the client or to a single request. The earlier parent
deadline still applies. A retry policy counts attempts after the initial request.

```go
resp, err := client.Get("/jobs/{id}").
    PathParam("id", "job-1").
    Timeout(5 * time.Second).
    Retry(requests.RetryPolicy{
        Max:     2,
        Backoff: requests.ConstantBackoffStrategy(200 * time.Millisecond),
    }).
    Send(ctx)
if err != nil {
    return err
}
fmt.Println(resp.StatusCode())
```

Use `NoRetry()` to override client retries. A replayable body can be restored
for another attempt. Opaque one-use bodies are attempted once. The client honors
`Retry-After` on supported responses and reports errors while closing or
recreating request bodies. [Retry and delivery](SPECS/41-retry-and-delivery-specs.md)

## Stream events

A successful stream belongs to the caller. Close it even after reaching EOF
and check for late request-body cleanup failures.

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

When a redirect returns both metadata and an error, the response body is already
closed. [Streaming contract](SPECS/23-streaming-api-specs.md)

## Use optional transports and profiles

| Install | Use |
| --- | --- |
| `go get github.com/agentable/go-requests/browser` | Add browser-style default headers and ordered-header intent with a client profile |
| `go get github.com/agentable/go-requests/fingerprint` | Configure TLS ClientHello interoperability through a managed profile |
| `go get github.com/agentable/go-requests/http3` | Pass an HTTP/3 transport through `WithTransport` and close it after its clients are done |

Pass a configured client to another SDK using `AsHTTPClient` when the SDK
accepts a standard client. Retain any closable custom transport for the
lifetime of clients that use it.
[Client transport rules](SPECS/20-client-api-specs.md) · [Profiles](SPECS/25-profile-api-specs.md)

## Choosing a response mode

Use `Send` for bounded responses that need repeated reads or decoding. Use `SendStream` for incremental delivery and close the body when the consumer stops. [Request lifecycle](SPECS/00-overview.md)

## License

The Agentable Commercial License covers use with Agentable platform services
and direct integrations. [License terms](LICENSE)
