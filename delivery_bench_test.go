package requests

import (
	"bytes"
	"io"
	"net/http"
	"testing"
)

// bytes.Reader reports EOF on the call after the last byte. Sizes on both
// sides of a buffer boundary catch growth solely to discover EOF.
func BenchmarkDelivery(b *testing.B) {
	for _, tc := range []struct {
		name     string
		size     int
		declared int64
	}{
		{"1KiB", 1024, 1024},
		{"64KiB-1", 65535, 65535},
		{"64KiB", 65536, 65536},
		{"unknown64KiB", 65536, -1},
	} {
		payload := make([]byte, tc.size)
		client, err := New(WithTransport(testRoundTripperFunc(func(req *http.Request) (*http.Response, error) {
			return &http.Response{
				Request: req, StatusCode: http.StatusOK, Header: make(http.Header),
				Body: io.NopCloser(bytes.NewReader(payload)), ContentLength: tc.declared,
			}, nil
		})))
		if err != nil {
			b.Fatal(err)
		}
		const target = "https://example.invalid/catalog"
		b.Run("Send/"+tc.name, func(b *testing.B) {
			b.ReportAllocs()
			b.SetBytes(int64(tc.size))
			for b.Loop() {
				resp, err := client.Get(target).MaxResponseBodyBytes(1 << 20).Send(b.Context())
				if err != nil || resp.ContentLength() != tc.size {
					b.Fatalf("unexpected buffered response, error = %v", err)
				}
			}
		})
		if tc.size != 1024 {
			continue
		}
		b.Run("SendStream/"+tc.name, func(b *testing.B) {
			b.ReportAllocs()
			for b.Loop() {
				resp, err := client.Get(target).SendStream(b.Context())
				if err != nil {
					b.Fatal(err)
				}
				n, err := io.Copy(io.Discard, resp)
				if closeErr := resp.Close(); closeErr != nil || err != nil || n != int64(tc.size) {
					b.Fatalf("read %d bytes, read error = %v, close error = %v", n, err, closeErr)
				}
			}
		})
	}
}
