// Package httpretry provides two [http.RoundTripper] implementations for [http.Client].
//
// [Transport] retries transient failures on replayable requests.
// [RateLimitTransport] spaces requests and shares HTTP 429 cooldowns.
// Set [Transport.Base] to a shared [RateLimitTransport] to pace every attempt.
package httpretry

import (
	"context"
	"errors"
	"math/rand/v2"
	"net/http"
	"slices"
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
	closeIdleConnections(t.Base)
}

func (t Transport) withDefaults() Transport {
	t.Base = baseTransport(t.Base)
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
	delay, ok := retryAfter(resp)
	if !ok {
		delay = backoff(attempt, t.MinWait, t.MaxWait)
	}
	if deadline, ok := ctx.Deadline(); ok && delay >= time.Until(deadline) {
		return 0, false
	}

	// A server delay is a minimum. Clamping it would send a request too early.
	return delay, delay <= t.MaxWait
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
