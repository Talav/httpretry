// Package httpretry retries idempotent HTTP requests through an http.RoundTripper.
package httpretry

import (
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"net/url"
	"time"
)

// Transport retries network errors, HTTP 429, and HTTP 5xx. The zero value
// is ready to use. Set its fields before sending requests.
type Transport struct {
	// Base sends each attempt. A nil Base uses http.DefaultTransport.
	Base http.RoundTripper
	// MaxAttempts includes the first request. The default is 3.
	MaxAttempts int
	// MinWait is the minimum backoff without Retry-After. The default is 100ms.
	MinWait time.Duration
	// MaxWait caps every retry delay. The default is 5s.
	MaxWait time.Duration
}

// RoundTrip returns the final response with its body open. For a retry with
// a request body, it gets a fresh body from req.GetBody.
func (t Transport) RoundTrip(req *http.Request) (*http.Response, error) {
	t = t.withDefaults()
	replayable := canReplay(req)
	ctx := req.Context()

	for attempt := 1; ; attempt++ {
		current, err := requestForAttempt(req, attempt)
		if err != nil {
			return nil, err
		}

		resp, attemptErr := t.Base.RoundTrip(current)
		retry, err := checkRetry(ctx, resp, attemptErr, replayable && attempt < t.MaxAttempts)

		var retryAfter string
		if resp != nil && (retry || err != nil) {
			retryAfter = resp.Header.Get("Retry-After")
			if resp.Body != nil {
				_ = resp.Body.Close()
			}
			resp = nil
		}
		if !retry {
			return resp, err
		}

		if err := t.waitForRetry(ctx, attempt, retryAfter); err != nil {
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

func canReplay(req *http.Request) bool {
	switch req.Method {
	case "", http.MethodGet, http.MethodHead, http.MethodOptions, http.MethodTrace, http.MethodPut, http.MethodDelete:
		return !hasBody(req) || req.GetBody != nil
	default:
		return false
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

		return nil, &requestError{"httpretry: could not reopen request body", err}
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

// checkRetry classifies the result of one attempt. An error here is final.
func checkRetry(ctx context.Context, resp *http.Response, err error, canRetry bool) (bool, error) {
	if canceled := ctx.Err(); canceled != nil {
		return false, canceled
	}
	if err != nil {
		if canRetry && isNetworkError(err) {
			return true, nil
		}

		return false, &requestError{"httpretry: request failed", err}
	}
	if resp == nil {
		return false, errors.New("httpretry: transport returned no response")
	}

	return canRetry && (resp.StatusCode == http.StatusTooManyRequests || resp.StatusCode/100 == 5), nil
}

func isNetworkError(err error) bool {
	// url.Error also wraps local failures such as unsupported URL schemes.
	if u, ok := errors.AsType[*url.Error](err); ok {
		return isNetworkError(u.Err)
	}
	if errors.Is(err, context.Canceled) {
		return false
	}
	_, networkError := errors.AsType[net.Error](err)

	return networkError || errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) || errors.Is(err, io.ErrClosedPipe)
}
