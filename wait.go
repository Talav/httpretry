package httpretry

import (
	"context"
	"math"
	"net/http"
	"strconv"
	"strings"
	"time"
)

// retryAfter distinguishes an explicit zero delay from an absent or invalid
// header. The retry transport and the limiter use different fallbacks.
func retryAfter(resp *http.Response) (time.Duration, bool) {
	if resp == nil {
		return 0, false
	}

	value := strings.TrimSpace(resp.Header.Get("Retry-After"))
	if value == "" {
		return 0, false
	}
	if strings.Trim(value, "0123456789") == "" {
		seconds, err := strconv.ParseInt(value, 10, 64)
		if err != nil || seconds > math.MaxInt64/int64(time.Second) {
			// A valid but unrepresentable wait must not turn into a short retry.
			return math.MaxInt64, true
		}

		return time.Duration(seconds) * time.Second, true
	}
	when, err := http.ParseTime(value)
	if err != nil {
		return 0, false
	}

	return max(0, time.Until(when)), true
}

func wait(ctx context.Context, delay time.Duration) error {
	if delay > 0 {
		timer := time.NewTimer(delay)
		defer timer.Stop()
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-timer.C:
		}
	}
	// The context timer can fire just after the wait timer at the deadline.
	if deadline, ok := ctx.Deadline(); ok && !time.Now().Before(deadline) {
		return context.DeadlineExceeded
	}

	return ctx.Err()
}
