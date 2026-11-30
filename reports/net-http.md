# net/http HTTP/2 returns a read error for a bodyless 304 with Content-Length

Go 1.27.4's standard HTTP/2 transport can return a valid `304 Not Modified`
response with a `Body` that reports `io.ErrUnexpectedEOF`. A 304 can carry
the length that would have been sent in a 200 response to the same request.
[RFC 9110, §8.6](https://www.rfc-editor.org/rfc/rfc9110.html#section-8.6)

In a local `httptest` TLS server with HTTP/2 enabled, send a 304 with
`Content-Length: 1024` and no body. The standard HTTP/2 transport preserves
the declared representation length. On receiving end-of-stream it selects a
reader that reports `io.ErrUnexpectedEOF` because the declared length is
positive. The error is observable when reading a `go-requests` `SendStream`
body because streaming hands ownership of the transport body to the caller.
[HTTP/2 transport at Go 1.27.4](https://github.com/golang/go/blob/go1.27.4/src/net/http/internal/http2/transport.go#L2307)

Buffered `Send` handles a 304 at the response boundary by closing the transport
body without reading it and returning an empty body with the original metadata.

An upstream correction should expose an empty body for a 304 and retain its
representation metadata. Verify that the same HTTP/2 response returns EOF on
the first read and that real truncated response bodies continue to fail.
