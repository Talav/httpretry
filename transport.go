// Package httpretry retries idempotent HTTP requests through an http.RoundTripper.
package httpretry

import (
	"context"
	"errors"
	"math"
	"math/rand/v2"
	"net/http"
	"strconv"
	"strings"
	"time"
)

// Transport retries transient failures. The zero value is ready to use.
// Configure the transport and its dependencies before sharing them.
type Transport struct {
	// Base sends each attempt. A nil Base uses http.DefaultTransport.
	Base http.RoundTripper

	// MaxAttempts includes the initial request. The default is 3.
	MaxAttempts int

	// MinWait is the minimum local backoff. The default is 100ms.
	MinWait time.Duration

	// MaxWait limits one retry delay. A longer Retry-After stops retries
	// and leaves the response open for the caller. The default is 5s.
	MaxWait time.Duration

	// Policy selects eligible requests and failures. Nil uses DefaultPolicy.
	Policy Policy

	// Backoff supplies local delays when Retry-After is absent or invalid.
	// Nil uses exponential backoff with jitter.
	Backoff Backoff

	// Observer receives scheduled retries. Nil disables notifications.
	Observer Observer
}

// RoundTrip returns the final response with its body open. For a retry with
// a request body, it gets a fresh body from req.GetBody.
func (t Transport) RoundTrip(req *http.Request) (*http.Response, error) {
	t = t.withDefaults()
	ctx := req.Context()
	replayable := t.canReplay(req)

	for attempt := 1; ; attempt++ {
		current, err := requestForAttempt(req, attempt)
		if err != nil {
			return nil, err
		}

		resp, attemptErr := t.Base.RoundTrip(current)
		if err := ctx.Err(); err != nil {
			discard(resp)

			return nil, err
		}
		if !replayable || attempt >= t.MaxAttempts || !t.shouldRetry(resp, attemptErr) {
			return finalResult(resp, attemptErr)
		}

		// Decide whether the next attempt fits before giving up the response.
		delay, ok := t.retryDelay(ctx, attempt, resp)
		if !ok {
			return finalResult(resp, attemptErr)
		}
		discard(resp)
		if err := t.waitForRetry(ctx, attempt, resp, delay); err != nil {
			return nil, err
		}
	}
}

// CloseIdleConnections forwards [http.Client.CloseIdleConnections] to Base
// when it supports closing idle connections.
func (t Transport) CloseIdleConnections() {
	closeIdleConnections(t.Base)
}

func (t Transport) withDefaults() Transport {
	t.Base = baseTransport(t.Base)
	if t.MaxAttempts <= 0 {
		t.MaxAttempts = 3
	}
	if t.MinWait <= 0 {
		t.MinWait = 100 * time.Millisecond
	}
	if t.MaxWait <= 0 {
		t.MaxWait = 5 * time.Second
	}
	t.MinWait = min(t.MinWait, t.MaxWait)

	return t
}

func (t Transport) canReplay(req *http.Request) bool {
	if t.MaxAttempts == 1 || (hasBody(req) && req.GetBody == nil) {
		return false
	}
	if t.Policy == nil {
		return DefaultPolicy{}.IsIdempotent(req)
	}

	return t.Policy.IsIdempotent(req)
}

func (t Transport) shouldRetry(resp *http.Response, err error) bool {
	if err != nil {
		if errors.Is(err, context.Canceled) {
			return false
		}
		if t.Policy == nil {
			return DefaultPolicy{}.RetryError(err)
		}

		return t.Policy.RetryError(err)
	}
	if resp == nil {
		return false
	}
	if t.Policy == nil {
		return DefaultPolicy{}.RetryStatus(resp.StatusCode)
	}

	return t.Policy.RetryStatus(resp.StatusCode)
}

func (t Transport) retryDelay(ctx context.Context, attempt int, resp *http.Response) (time.Duration, bool) {
	var delay time.Duration
	var specified bool
	if resp != nil {
		delay, specified = parseRetryAfter(resp.Header.Get("Retry-After"))
	}
	if !specified {
		delay = t.localDelay(attempt)
	}
	if deadline, ok := ctx.Deadline(); ok && delay >= time.Until(deadline) {
		return 0, false
	}

	// A server delay is a minimum. Clamping it would send a request too early.
	return delay, delay <= t.MaxWait
}

func (t Transport) localDelay(attempt int) time.Duration {
	if t.Backoff != nil {
		delay := t.Backoff.Delay(attempt, t.MinWait, t.MaxWait)

		return min(t.MaxWait, max(t.MinWait, delay))
	}

	return backoff(attempt, t.MinWait, t.MaxWait)
}

func (t Transport) waitForRetry(ctx context.Context, attempt int, resp *http.Response, delay time.Duration) error {
	if t.Observer != nil {
		var statusCode int
		if resp != nil {
			statusCode = resp.StatusCode
		}
		t.Observer.RetryScheduled(attempt, statusCode, delay)
	}

	return wait(ctx, delay)
}

// Backoff selects a local delay when the server provides no valid Retry-After.
// Implementations must be safe for concurrent use.
type Backoff interface {
	// Delay receives the number of completed attempts, starting at one.
	// The transport clamps the result to the supplied bounds.
	Delay(attempt int, minWait, maxWait time.Duration) time.Duration
}

// Observer receives retry metadata without request URLs, headers or raw
// errors. Implementations must be concurrency-safe and should return promptly.
type Observer interface {
	// RetryScheduled reports the completed attempt number and the planned
	// delay before the next call to Base. A transport error has status zero.
	RetryScheduled(attempt, statusCode int, delay time.Duration)
}

func baseTransport(base http.RoundTripper) http.RoundTripper {
	if base == nil {
		return http.DefaultTransport
	}

	return base
}

func closeIdleConnections(base http.RoundTripper) {
	if closer, ok := baseTransport(base).(interface{ CloseIdleConnections() }); ok {
		closer.CloseIdleConnections()
	}
}

func hasBody(req *http.Request) bool {
	return req.Body != nil && req.Body != http.NoBody
}

// The first attempt uses the original body. Later attempts own a separate
// reader, even if the base transport is still closing the previous one.
func requestForAttempt(req *http.Request, attempt int) (*http.Request, error) {
	ctx := req.Context()
	ctxErr := ctx.Err()
	if attempt == 1 {
		if ctxErr != nil && req.Body != nil {
			_ = req.Body.Close()
		}

		return req, ctxErr
	}
	if ctxErr != nil || !hasBody(req) {
		return req, ctxErr
	}

	body, err := req.GetBody()
	if err != nil {
		if body != nil {
			_ = body.Close()
		}

		return nil, err
	}
	if body == nil {
		return nil, errors.New("httpretry: GetBody returned a nil body")
	}
	if err := ctx.Err(); err != nil {
		_ = body.Close()

		return nil, err
	}
	next := req.Clone(ctx)
	next.Body = body

	return next, nil
}

func finalResult(resp *http.Response, err error) (*http.Response, error) {
	if err != nil {
		discard(resp)

		return nil, err
	}
	if resp == nil {
		return nil, errors.New("httpretry: transport returned no response")
	}

	return resp, nil
}

func discard(resp *http.Response) {
	if resp != nil && resp.Body != nil {
		_ = resp.Body.Close()
	}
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
	// The context timer can fire just after the retry timer at the deadline.
	if deadline, ok := ctx.Deadline(); ok && !time.Now().Before(deadline) {
		return context.DeadlineExceeded
	}

	return ctx.Err()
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

func parseRetryAfter(value string) (time.Duration, bool) {
	value = strings.TrimSpace(value)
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
