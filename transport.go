// Package httpretry retries idempotent HTTP requests through an http.RoundTripper.
package httpretry

import (
	"context"
	"errors"
	"math"
	"math/rand/v2"
	"net/http"
	"slices"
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

	// Methods lists the HTTP methods safe to repeat on this transport.
	// Nil allows GET, HEAD, OPTIONS, TRACE, PUT and DELETE. An empty list
	// disables retries. Only add POST for operations known to be idempotent.
	Methods []string

	// ShouldRetry selects which responses and errors to retry. Nil uses
	// [Default]. The transport always enforces replay and attempt limits.
	ShouldRetry Condition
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
		if !replayable || attempt >= t.MaxAttempts || !t.matches(resp, attemptErr) {
			return finalResult(resp, attemptErr)
		}

		// Decide whether the next attempt fits before giving up the response.
		delay, ok := t.retryDelay(ctx, attempt, resp)
		if !ok {
			return finalResult(resp, attemptErr)
		}
		discard(resp)
		if err := wait(ctx, delay); err != nil {
			return nil, err
		}
	}
}

// CloseIdleConnections forwards [http.Client.CloseIdleConnections] to Base
// when it supports closing idle connections.
func (t Transport) CloseIdleConnections() {
	if base, ok := t.withDefaults().Base.(interface{ CloseIdleConnections() }); ok {
		base.CloseIdleConnections()
	}
}

func (t Transport) withDefaults() Transport {
	if t.Base == nil {
		t.Base = http.DefaultTransport
	}
	if t.ShouldRetry == nil {
		t.ShouldRetry = Default
	}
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
	method := req.Method
	if method == "" {
		method = http.MethodGet
	}
	if t.Methods != nil {
		return slices.Contains(t.Methods, method)
	}
	switch method {
	case http.MethodGet, http.MethodHead, http.MethodOptions, http.MethodTrace, http.MethodPut, http.MethodDelete:
		return true
	default:
		return false
	}
}

func (t Transport) matches(resp *http.Response, err error) bool {
	if err != nil {
		return !errors.Is(err, context.Canceled) && t.ShouldRetry(nil, err)
	}

	return resp != nil && t.ShouldRetry(resp, nil)
}

func (t Transport) retryDelay(ctx context.Context, attempt int, resp *http.Response) (time.Duration, bool) {
	var delay time.Duration
	var specified bool
	if resp != nil {
		delay, specified = parseRetryAfter(resp.Header.Get("Retry-After"))
	}
	if !specified {
		delay = backoff(attempt, t.MinWait, t.MaxWait)
	}
	if deadline, ok := ctx.Deadline(); ok && delay >= time.Until(deadline) {
		return 0, false
	}

	// A server delay is a minimum. Clamping it would send a request too early.
	return delay, delay <= t.MaxWait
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
