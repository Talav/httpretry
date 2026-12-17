package httpretry

import (
	"context"
	"math/rand/v2"
	"net/http"
	"strconv"
	"strings"
	"time"
)

// attempt counts completed requests. A valid Retry-After replaces the
// jittered delay, including when the server requests an immediate retry.
func (t Transport) waitForRetry(ctx context.Context, attempt int, retryAfter string) error {
	delay, ok := parseRetryAfter(retryAfter, t.MaxWait)
	if !ok {
		delay = backoff(attempt, t.MinWait, t.MaxWait)
	}
	deadline, hasDeadline := ctx.Deadline()
	if hasDeadline {
		delay = min(delay, time.Until(deadline))
	}
	timer := time.NewTimer(delay)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		// Both timers can fire together. A retry at the deadline is too late.
		if hasDeadline && !time.Now().Before(deadline) {
			return context.DeadlineExceeded
		}

		return ctx.Err()
	}
}

func backoff(attempt int, minWait, maxWait time.Duration) time.Duration {
	// Sample the upper half of the exponential window. Grow it only up to
	// maxWait so even the largest time.Duration cannot overflow.
	upper := minWait
	for retry := 0; retry < attempt && upper < maxWait; retry++ {
		upper += min(upper, maxWait-upper)
	}
	lower := max(minWait, upper/2)

	return lower + rand.N(upper-lower+1) //nolint:gosec // Jitter only determines when to retry.
}

func parseRetryAfter(value string, maxWait time.Duration) (time.Duration, bool) {
	value = strings.TrimSpace(value)
	if value == "" {
		return 0, false
	}
	if strings.Trim(value, "0123456789") == "" {
		seconds, err := strconv.ParseInt(value, 10, 64)
		if err != nil || seconds > int64(maxWait/time.Second) {
			return maxWait, true
		}

		return time.Duration(seconds) * time.Second, true
	}
	when, err := http.ParseTime(value)
	if err != nil {
		return 0, false
	}

	return min(maxWait, max(0, time.Until(when))), true
}
