package requests

import (
	"math"
	"math/rand/v2"
	"net/http"
	"strconv"
	"strings"
	"time"
)

// BackoffStrategy defines a function that returns the delay before the next retry.
type BackoffStrategy func(attempt int) time.Duration

// ConstantBackoffStrategy provides a simple constant delay between retries.
func ConstantBackoffStrategy(delay time.Duration) func(int) time.Duration {
	return func(_ int) time.Duration {
		return delay
	}
}

// LinearBackoffStrategy increases the delay linearly with each retry attempt.
// The delay increments by `initialInterval` with each attempt.
func LinearBackoffStrategy(initialInterval time.Duration) func(int) time.Duration {
	return func(attempt int) time.Duration {
		return initialInterval * time.Duration(attempt+1)
	}
}

// ExponentialBackoffStrategy starts at initialInterval for retry zero and
// multiplies the delay by multiplier for each retry, up to maxBackoffTime.
func ExponentialBackoffStrategy(initialInterval time.Duration, multiplier float64, maxBackoffTime time.Duration) func(int) time.Duration {
	return func(attempt int) time.Duration {
		if attempt == 0 || initialInterval == 0 || multiplier == 1 {
			return min(initialInterval, maxBackoffTime)
		}
		delay := float64(initialInterval) * math.Pow(multiplier, float64(attempt))
		if delay >= float64(maxBackoffTime) {
			return maxBackoffTime
		}
		return time.Duration(delay)
	}
}

// JitterBackoffStrategy wraps a base backoff strategy and applies random jitter.
// The fraction parameter controls the jitter range: the delay is adjusted by plus or minus
// the fraction of the base delay. For example, a fraction of 0.25 means plus or minus 25% jitter.
func JitterBackoffStrategy(base BackoffStrategy, fraction float64) BackoffStrategy {
	return func(attempt int) time.Duration {
		delay := base(attempt)
		if fraction <= 0 {
			return delay
		}
		jitter := float64(delay) * fraction * (2*rand.Float64() - 1) //nolint:gosec // retry jitter does not require cryptographic randomness
		result := time.Duration(float64(delay) + jitter)
		return max(result, 0)
	}
}

// RetryIfFunc defines the function signature for retry conditions.
type RetryIfFunc func(req *http.Request, resp *http.Response, err error) bool

// RetryPolicy describes retry delivery as one value.
type RetryPolicy struct {
	// Max is the number of retry attempts after the first delivery attempt.
	Max int
	// Backoff returns the delay when no Retry-After value applies.
	Backoff BackoffStrategy
	// ShouldRetry sees every outcome, including the last attempt and Max == 0.
	ShouldRetry RetryIfFunc
	// IgnoreRetryAfter makes Backoff authoritative even when Retry-After is present.
	IgnoreRetryAfter bool
}

// DefaultRetryPolicy returns the default retry behavior with retries disabled.
func DefaultRetryPolicy() RetryPolicy {
	return RetryPolicy{
		Backoff:     ConstantBackoffStrategy(time.Second),
		ShouldRetry: DefaultRetryIf,
	}
}

func (p RetryPolicy) normalize() RetryPolicy {
	if p.Max < 0 {
		p.Max = 0
	}
	if p.Backoff == nil {
		p.Backoff = DefaultRetryPolicy().Backoff
	}
	return p
}

func (p RetryPolicy) shouldRetry(req *http.Request, resp *http.Response, err, diagnosticErr error) bool {
	if p.ShouldRetry != nil {
		return p.ShouldRetry(req, resp, err)
	}
	// Only a caller-supplied policy needs the original transport error.
	return defaultRetryIf(resp, diagnosticErr)
}

func (p RetryPolicy) delay(attempt int, resp *http.Response) time.Duration {
	if !p.IgnoreRetryAfter && resp != nil &&
		(resp.StatusCode == http.StatusTooManyRequests || resp.StatusCode == http.StatusServiceUnavailable) {
		if values := resp.Header.Values("Retry-After"); len(values) == 1 {
			if delay, ok := ParseRetryAfter(values[0], time.Now()); ok {
				return delay
			}
		}
	}
	return p.Backoff(attempt)
}

// DefaultRetryIf retries timeout-classified errors, errors containing
// *net.OpError, HTTP 408, 429, and 5xx except 501. It stops on a rejected
// redirect or deterministic TLS verification failure.
func DefaultRetryIf(_ *http.Request, resp *http.Response, err error) bool {
	return defaultRetryIf(resp, safeDeliveryCause(err))
}

func defaultRetryIf(resp *http.Response, err error) bool {
	if err != nil {
		// Client.Do returns both a response and an error for a rejected redirect.
		if resp != nil || IsCanceled(err) {
			return false
		}
		return IsTimeout(err) || IsConnectionError(err)
	}
	if resp == nil {
		return false
	}
	status := resp.StatusCode
	return status == http.StatusRequestTimeout ||
		status == http.StatusTooManyRequests ||
		(status >= 500 && status < 600 && status != http.StatusNotImplemented)
}

// ParseRetryAfter parses one Retry-After value as unsigned decimal seconds or
// an HTTP date relative to now. Zero seconds and dates at or before now return
// (0, true). Invalid values and delays that exceed [time.Duration] return (0, false).
func ParseRetryAfter(value string, now time.Time) (time.Duration, bool) {
	value = strings.Trim(value, " \t")
	if value == "" {
		return 0, false
	}
	if value[0] >= '0' && value[0] <= '9' {
		seconds, err := strconv.ParseUint(value, 10, 64)
		if err != nil || seconds > uint64(math.MaxInt64/time.Second) {
			return 0, false
		}
		return time.Duration(seconds) * time.Second, true
	}

	// ParseTime accepts fractional seconds, even .000. HTTP dates have
	// whole seconds and allow a comma only before the time of day.
	if _, clock, ok := strings.Cut(value, ":"); ok && strings.ContainsAny(clock, ".,") {
		return 0, false
	}
	when, err := http.ParseTime(value)
	if err != nil || when.After(now.Add(math.MaxInt64)) {
		return 0, false
	}
	return max(when.Sub(now), 0), true
}
