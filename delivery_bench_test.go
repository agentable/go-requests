package requests

import (
	"bytes"
	"io"
	"net/http"
	"runtime"
	"sync/atomic"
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
		b.Run("ReadAllLimited/"+tc.name, func(b *testing.B) {
			b.ReportAllocs()
			b.SetBytes(int64(tc.size))
			for b.Loop() {
				resp, err := client.Get(target).SendStream(b.Context())
				if err != nil {
					b.Fatal(err)
				}
				data, err := resp.ReadAllLimited(1 << 20)
				if closeErr := resp.Close(); closeErr != nil || err != nil || len(data) != tc.size {
					b.Fatalf("read %d bytes, read error = %v, close error = %v", len(data), err, closeErr)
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

// Run each workload in a separate process with -cpu=1 or -cpu=10. RunParallel
// uses one worker per CPU. The mixed workload serves 8 MiB every 100 requests.
func BenchmarkSendBytes(b *testing.B) {
	payload := make([]byte, 8<<20)
	for _, workload := range []string{"64KiB", "mixed"} {
		b.Run(workload, func(b *testing.B) {
			mixed := workload == "mixed"
			var calls atomic.Uint64
			client := newTestClient(b, WithTransport(testRoundTripperFunc(func(req *http.Request) (*http.Response, error) {
				data := payload[:64<<10]
				if mixed && calls.Add(1)%100 == 0 {
					data = payload
				}
				return &http.Response{
					Request: req, StatusCode: http.StatusOK, Header: make(http.Header),
					Body: io.NopCloser(bytes.NewReader(data)), ContentLength: -1,
				}, nil
			})))
			send := func() {
				resp, err := client.Get("https://example.invalid/catalog").MaxResponseBodyBytes(10 << 20).Send(b.Context())
				if err != nil {
					b.Error(err)
					return
				}
				runtime.KeepAlive(resp.Bytes())
			}
			b.ReportAllocs()
			b.ResetTimer()
			b.RunParallel(func(pb *testing.PB) {
				for pb.Next() {
					send()
				}
			})
			b.StopTimer()

			// Sample after one collection following a known final response.
			calls.Store(99)
			send()
			runtime.GC()
			var stats runtime.MemStats
			runtime.ReadMemStats(&stats)
			b.ReportMetric(float64(stats.HeapAlloc), "live-B")
			runtime.KeepAlive(payload)
		})
	}
}
