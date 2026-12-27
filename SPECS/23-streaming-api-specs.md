# Owning a response stream

`RequestBuilder.SendStream(ctx)` returns a caller-owned `*StreamResponse` on
success. It implements `io.ReadCloser`. On failure the library completes
cleanup and returns a nil stream. [Delivery outcomes](41-delivery.md#delivery-outcomes)

## Reading

Read the stream directly with `Read`, `io.Copy`, or a decoder. A successful
send transfers the stream without pre-reading it or applying the buffered
response limit. Read errors after handoff do not trigger retries. Keep any
read error and check `Close` separately, even after EOF.
Reads preserve the byte count and exact `io.EOF` sentinel. Read and close
failures expose safe causes for `errors.Is` and withhold private transport
and upload error text, including through `Raw().Body` and `Lines`.

For a sequence of JSON values, create one `jsontext.NewDecoder(stream)`
and call `json.UnmarshalDecode` from `encoding/json/v2` once per value.
Count a value only after decoding succeeds. At a clean end the next call
returns `io.EOF`. On interruption, keep the count of values already delivered
and check the underlying error with `errors.Is`. Replaying the whole request
can duplicate those values. Close the stream even if you stop after one value.

`ReadAllLimited(maxBytes int64) ([]byte, error)` reads from the current
position. Before the first read, a declared length within the limit and
at most 1 MiB can guide allocation. Only bytes read determine whether the
limit is exceeded. A nonpositive limit returns
`ErrInvalidConfigValue` without reading. Exactly `maxBytes` followed by EOF
succeeds. One extra byte proves overflow and stops the read. The resulting
[`ResponseBodyLimitError`](22-response-api-specs.md#buffered-result) matches
`ErrResponseBodyTooLarge`, counts that extra byte and has
`FromContentLength == false`. Other read failures match `ErrResponseReadFailed`
and preserve safe causes. Any failure returns nil data. The caller still
owns the stream and must close it.

`Lines() iter.Seq2[[]byte, error]` scans the same stream with `bufio.Scanner`.
It yields caller-owned line bytes and any terminal scanner error. The scanner
has a 512 KiB limit and can read ahead, so callers should choose one reading
method for the stream.

An HTTP/2 `304 Not Modified` with positive representation length reads as an
empty stream. The length and headers remain available. Closing the stream
releases the original transport body.

## Closing

`Raw().Body` is the stream itself. Calling `Close` through either reference
runs cleanup once. Repeated and concurrent calls wait for completion and
return the same result. Replacing the raw response's `Body` does not redirect
the stream's reads or release its original close obligation.

1. Stop any default streaming multipart upload pipe.
2. Cancel the request-local timeout context, if present, so cleanup that
   waits for cancellation can proceed.
3. Close the original raw request body and the transport response body.
4. Wait for the multipart producer and any active raw source reads to exit.
   Return the joined response close and multipart producer errors.

A server can send a 413 while an upload is still reading a file. Keep each
borrowed `FilePart.Body` open until `Close` returns. The library leaves these
parts and plain readers in the caller's care. A raw `Reader` or `SizedReader`
source implementing `io.ReadCloser` closes once. A blocked source read can
delay cleanup beyond the request deadline.

## Metadata

`StatusCode` and `Status` describe the received response. `Header` and `URL`
return snapshots. A missing request URL yields nil. `Raw` exposes the
underlying `*http.Response` for deliberate mutation.

`Elapsed` measures delivery through stream setup and excludes the caller's
later reads and cleanup. `Attempts` counts calls to `http.Client.Do` and can
be zero when middleware supplies the response. Use [buffered delivery](22-response-api-specs.md)
when repeated reads, decoding helpers or saving are needed.
