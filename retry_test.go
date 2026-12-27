package requests

import (
	"context"
	"errors"
	"math"
	"net"
	"net/http"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/test-go/testify/require"
)

type retryTimeoutError struct{}

func (retryTimeoutError) Error() string {
	return "timeout"
}

func (retryTimeoutError) Timeout() bool {
	return true
}

func (retryTimeoutError) Temporary() bool {
	return true
}

func TestDefaultRetryIf(t *testing.T) {
	assert.False(t, DefaultRetryIf(nil, nil, assert.AnError))
	assert.True(t, DefaultRetryIf(nil, nil, context.DeadlineExceeded))
	assert.True(t, DefaultRetryIf(nil, nil, &net.OpError{Op: "dial", Net: "tcp", Err: assert.AnError}))
	assert.True(t, DefaultRetryIf(nil, &http.Response{StatusCode: http.StatusRequestTimeout}, nil))
	assert.True(t, DefaultRetryIf(nil, &http.Response{StatusCode: http.StatusTooManyRequests}, nil))
	assert.True(t, DefaultRetryIf(nil, &http.Response{StatusCode: http.StatusInternalServerError}, nil))
	assert.False(t, DefaultRetryIf(nil, &http.Response{StatusCode: http.StatusBadRequest}, nil))
}

func TestDefaultRetryIfClassifiesTransportErrors(t *testing.T) {
	tests := []struct {
		name string
		err  error
		want bool
	}{
		{name: "caller cancellation", err: context.Canceled},
		{name: "unknown error", err: assert.AnError},
		{name: "redirect disabled", err: ErrAutoRedirectDisabled},
		{name: "too many redirects", err: ErrTooManyRedirects},
		{name: "unsupported proxy scheme", err: ErrUnsupportedScheme},
		{name: "deadline exceeded", err: context.DeadlineExceeded, want: true},
		{name: "net timeout", err: retryTimeoutError{}, want: true},
		{name: "connection error", err: &net.OpError{Op: "dial", Net: "tcp", Err: assert.AnError}, want: true},
		{
			name: "caller cancellation joined with connection error",
			err: errors.Join(
				context.Canceled,
				&net.OpError{Op: "dial", Net: "tcp", Err: assert.AnError},
			),
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, DefaultRetryIf(nil, nil, tt.err))
		})
	}
}

func TestDefaultRetryCancellationStopsDelivery(t *testing.T) {
	joinedErr := errors.Join(
		context.Canceled,
		&net.OpError{Op: "dial", Net: "tcp", Err: assert.AnError},
	)
	var attempts atomic.Int32
	client := newTestClient(t,
		WithHTTPClient(&http.Client{Transport: testRoundTripperFunc(func(*http.Request) (*http.Response, error) {
			attempts.Add(1)
			return nil, joinedErr
		})}),
		WithRetry(RetryPolicy{Max: 3, Backoff: ConstantBackoffStrategy(0)}),
	)

	resp, err := client.Get("https://example.com").Send(t.Context())

	assert.Nil(t, resp)
	assert.ErrorIs(t, err, context.Canceled)
	assert.True(t, IsCanceled(err))
	assert.Equal(t, int32(1), attempts.Load())
}

func TestDefaultRetryStopsAtRejectedRedirect(t *testing.T) {
	private := errors.New("private-policy")
	for _, test := range []struct {
		name  string
		veto  error
		cause error
	}{
		{"timeout", context.DeadlineExceeded, context.DeadlineExceeded},
		{"network", &net.OpError{Op: "private-operation", Err: private}, private},
	} {
		for _, mode := range []string{"Send", "SendStream"} {
			t.Run(test.name+"/"+mode, func(t *testing.T) {
				var calls, backoffs int
				body := &recordingResponseBody{data: []byte("redirect")}
				owner := &http.Client{
					CheckRedirect: func(*http.Request, []*http.Request) error { return test.veto },
					Transport: testRoundTripperFunc(func(req *http.Request) (*http.Response, error) {
						calls++
						require.NoError(t, req.Body.Close())
						return &http.Response{
							Request:    req,
							StatusCode: http.StatusFound,
							Header:     http.Header{"Location": {"/private-location"}},
							Body:       body,
						}, nil
					}),
				}
				backoff := func(int) time.Duration {
					backoffs++
					return 0
				}
				builder := newTestClient(t, WithHTTPClient(owner)).Post("https://example.test/private-source").
					Text("payload").Retry(RetryPolicy{Max: 1, Backoff: backoff})
				err := requireSendFailure(t, builder, mode)
				detail, ok := errors.AsType[*DeliveryError](err)
				require.True(t, ok)
				assert.ErrorIs(t, err, test.cause)
				assert.NotContains(t, detail.Unwrap().Error(), "private-")
				assert.Equal(t, http.StatusFound, detail.StatusCode)
				assert.Equal(t, 1, detail.Attempts)
				assert.Equal(t, 1, calls)
				assert.Equal(t, 1, body.closeCount)
				assert.Zero(t, backoffs)
				assert.False(t, DefaultRetryIf(nil, &http.Response{StatusCode: http.StatusFound}, test.veto))
				assert.True(t, DefaultRetryIf(nil, nil, test.veto))
			})
		}
	}
}

func TestDefaultRetryIfClassifiesResponses(t *testing.T) {
	tests := []struct {
		name   string
		status int
		want   bool
	}{
		{name: "request timeout", status: http.StatusRequestTimeout, want: true},
		{name: "too many requests", status: http.StatusTooManyRequests, want: true},
		{name: "internal server error", status: http.StatusInternalServerError, want: true},
		{name: "bad request", status: http.StatusBadRequest},
		{name: "ok", status: http.StatusOK},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			resp := &http.Response{StatusCode: tt.status}
			assert.Equal(t, tt.want, DefaultRetryIf(nil, resp, nil))
		})
	}
}

func TestParseRetryAfter(t *testing.T) {
	now := time.Date(2026, time.July, 31, 12, 0, 0, 0, time.UTC)
	for _, test := range []struct {
		value string
		delay time.Duration
		valid bool
	}{
		{"0", 0, true},
		{" \t003 ", 3 * time.Second, true},
		{now.Add(3 * time.Second).Format(http.TimeFormat), 3 * time.Second, true},
		{now.Format(http.TimeFormat), 0, true},
		{now.Add(-time.Second).Format(http.TimeFormat), 0, true},
		{"Fri, 31 Jul 2026 12:00:01.000 GMT", 0, false},
		{"Fri, 31 Jul 2026 11:59:59,500 GMT", 0, false},
		{"9223372036", 9223372036 * time.Second, true},
		{"9223372037", 0, false},
		{"18446744073709551616", 0, false},
		{"Fri, 31 Dec 9999 23:59:59 GMT", 0, false},
		{"", 0, false},
		{"-1", 0, false},
		{"+1", 0, false},
		{"1.5", 0, false},
		{"1, 2", 0, false},
		{"later", 0, false},
	} {
		t.Run(test.value, func(t *testing.T) {
			delay, valid := ParseRetryAfter(test.value, now)
			assert.Equal(t, test.valid, valid)
			assert.Equal(t, test.delay, delay)
		})
	}

	// Time.Sub saturates at MaxInt64 for both of these dates.
	date := now.Format(http.TimeFormat)
	start := now.Add(-math.MaxInt64)
	delay, valid := ParseRetryAfter(date, start)
	assert.True(t, valid)
	assert.Equal(t, time.Duration(math.MaxInt64), delay)
	delay, valid = ParseRetryAfter(date, start.Add(-time.Nanosecond))
	assert.False(t, valid)
	assert.Zero(t, delay)
}

func TestRetryAfterDelay(t *testing.T) {
	const fallback = 2 * time.Second
	for _, test := range []struct {
		name     string
		status   int
		values   []string
		ignore   bool
		delay    time.Duration
		backoffs int
	}{
		{"rate limited", http.StatusTooManyRequests, []string{"3"}, false, 3 * time.Second, 0},
		{"unavailable", http.StatusServiceUnavailable, []string{"0"}, false, 0, 0},
		{"duplicate zero first", http.StatusTooManyRequests, []string{"0", "60"}, false, fallback, 1},
		{"duplicate zero last", http.StatusServiceUnavailable, []string{"60", "0"}, false, fallback, 1},
		{"fractional date", http.StatusServiceUnavailable, []string{"Fri, 31 Jul 2026 12:00:01.000 GMT"}, false, fallback, 1},
		{"invalid", http.StatusTooManyRequests, []string{"bad"}, false, fallback, 1},
		{"overflow", http.StatusServiceUnavailable, []string{"9223372037"}, false, fallback, 1},
		{"other status", http.StatusInternalServerError, []string{"3"}, false, fallback, 1},
		{"explicit backoff", http.StatusTooManyRequests, []string{"3"}, true, fallback, 1},
	} {
		t.Run(test.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				calls, backoffs := 0, 0
				client := newTestClient(t, WithTransport(testRoundTripperFunc(func(req *http.Request) (*http.Response, error) {
					calls++
					return &http.Response{
						Request:    req,
						StatusCode: test.status,
						Header:     http.Header{"Retry-After": test.values},
						Body:       http.NoBody,
					}, nil
				})))
				start := time.Now()
				resp, err := client.Get("https://example.test").Retry(RetryPolicy{
					Max:              1,
					IgnoreRetryAfter: test.ignore,
					Backoff: func(int) time.Duration {
						backoffs++
						return fallback
					},
				}).Send(t.Context())
				require.NoError(t, err)
				assert.Equal(t, test.delay, time.Since(start))
				assert.Equal(t, test.backoffs, backoffs)
				assert.Equal(t, 2, calls)
				assert.Equal(t, 2, resp.Attempts())
			})
		})
	}
}

func TestJitterBackoffStrategy(t *testing.T) {
	t.Run("OutputWithinExpectedBounds", func(t *testing.T) {
		base := ConstantBackoffStrategy(1 * time.Second)
		jittered := JitterBackoffStrategy(base, 0.25)

		for range 100 {
			delay := jittered(0)
			assert.GreaterOrEqual(t, delay, 750*time.Millisecond, "Delay should be >= 750ms with 25%% jitter on 1s base")
			assert.LessOrEqual(t, delay, 1250*time.Millisecond, "Delay should be <= 1250ms with 25%% jitter on 1s base")
		}
	})

	t.Run("ZeroFractionReturnsBaseDelay", func(t *testing.T) {
		base := ConstantBackoffStrategy(500 * time.Millisecond)
		jittered := JitterBackoffStrategy(base, 0)

		for range 10 {
			delay := jittered(0)
			assert.Equal(t, 500*time.Millisecond, delay, "Zero fraction should return exact base delay")
		}
	})

	t.Run("NegativeFractionReturnsBaseDelay", func(t *testing.T) {
		base := ConstantBackoffStrategy(500 * time.Millisecond)
		jittered := JitterBackoffStrategy(base, -0.5)

		for range 10 {
			delay := jittered(0)
			assert.Equal(t, 500*time.Millisecond, delay, "Negative fraction should return exact base delay")
		}
	})

	t.Run("ResultNeverNegative", func(t *testing.T) {
		// Use a very high fraction to try to produce negative results.
		base := ConstantBackoffStrategy(10 * time.Millisecond)
		jittered := JitterBackoffStrategy(base, 2.0)

		for range 1000 {
			delay := jittered(0)
			assert.GreaterOrEqual(t, delay, time.Duration(0), "Jittered delay should never be negative")
		}
	})

	t.Run("WorksWithExponentialBackoff", func(t *testing.T) {
		base := ExponentialBackoffStrategy(100*time.Millisecond, 2.0, 10*time.Second)
		jittered := JitterBackoffStrategy(base, 0.1)

		// Attempt 0: base = 100ms, jitter +/-10%.
		delay := jittered(0)
		assert.GreaterOrEqual(t, delay, 90*time.Millisecond)
		assert.LessOrEqual(t, delay, 110*time.Millisecond)

		// Attempt 2: base = 400ms, jitter +/-10%.
		delay = jittered(2)
		assert.GreaterOrEqual(t, delay, 360*time.Millisecond)
		assert.LessOrEqual(t, delay, 440*time.Millisecond)
	})
}

func TestConstantBackoffStrategy(t *testing.T) {
	strategy := ConstantBackoffStrategy(2 * time.Second)
	assert.Equal(t, 2*time.Second, strategy(0))
	assert.Equal(t, 2*time.Second, strategy(5))
}

func TestLinearBackoffStrategy(t *testing.T) {
	strategy := LinearBackoffStrategy(1 * time.Second)
	assert.Equal(t, 1*time.Second, strategy(0))
	assert.Equal(t, 2*time.Second, strategy(1))
	assert.Equal(t, 3*time.Second, strategy(2))
}

func TestExponentialBackoffStrategy(t *testing.T) {
	for _, test := range []struct {
		initial    time.Duration
		multiplier float64
		want       []time.Duration
	}{
		{100 * time.Millisecond, 1.5, []time.Duration{100 * time.Millisecond, 150 * time.Millisecond, 225 * time.Millisecond}},
		{500 * time.Millisecond, 2, []time.Duration{500 * time.Millisecond, time.Second, 2 * time.Second}},
	} {
		strategy := ExponentialBackoffStrategy(test.initial, test.multiplier, 30*time.Second)
		for attempt, want := range test.want {
			assert.Equal(t, want, strategy(attempt))
		}
	}

	capped := ExponentialBackoffStrategy(time.Second, 2, 30*time.Second)
	for _, attempt := range []int{5, 34, math.MaxInt} {
		assert.Equal(t, 30*time.Second, capped(attempt))
	}
	assert.Zero(t, ExponentialBackoffStrategy(0, 2, time.Second)(math.MaxInt))
}

func TestRetryAttemptLimits(t *testing.T) {
	for _, test := range []struct {
		name     string
		max      int
		status   int
		attempts int
	}{
		{"maximum", math.MaxInt, http.StatusOK, 1},
		{"not implemented", 3, http.StatusNotImplemented, 1},
		{"last server error", 3, 599, 4},
		{"outside server errors", 3, 600, 1},
		{"disabled", 0, http.StatusTooManyRequests, 1},
		{"exhausted", 1, http.StatusTooManyRequests, 2},
	} {
		for _, method := range []string{"Send", "SendStream"} {
			t.Run(test.name+"/"+method, func(t *testing.T) {
				var calls, decisions, backoffs int
				client := newTestClient(t, WithTransport(testRoundTripperFunc(func(*http.Request) (*http.Response, error) {
					calls++
					return &http.Response{StatusCode: test.status, Body: http.NoBody}, nil
				})))
				req := client.Get("https://example.test").Retry(RetryPolicy{
					Max: test.max,
					ShouldRetry: func(req *http.Request, resp *http.Response, err error) bool {
						decisions++
						return DefaultRetryIf(req, resp, err)
					},
					Backoff: func(int) time.Duration {
						backoffs++
						return 0
					},
				})
				if method == "Send" {
					resp, err := req.Send(t.Context())
					require.NoError(t, err)
					assert.Equal(t, test.attempts, resp.Attempts())
				} else {
					stream, err := req.SendStream(t.Context())
					require.NoError(t, err)
					assert.Equal(t, test.attempts, stream.Attempts())
					require.NoError(t, stream.Close())
				}
				assert.Equal(t, test.attempts, calls)
				assert.Equal(t, calls, decisions)
				assert.Equal(t, calls-1, backoffs)
			})
		}
	}
}
