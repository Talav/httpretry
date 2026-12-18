package httpretry

import (
	"context"
	"net/http"
	"sync"
	"time"
)

// RateLimitTransport spaces request starts and shares HTTP 429 cooldowns.
// The zero value enforces cooldowns without a proactive rate limit.
//
// Share one pointer per quota, either directly in [http.Client] or as
// [Transport.Base] to pace each retry. Configure it before first use.
// It is safe for concurrent use and must not be copied after first use.
type RateLimitTransport struct {
	// Base sends each request once. A nil Base uses http.DefaultTransport.
	Base http.RoundTripper

	// RequestsPerMinute spaces starts evenly at this rate. Nonpositive
	// values disable spacing. Requests can still be in flight together.
	RequestsPerMinute int

	// FallbackWait is the cooldown for a 429 with a missing or invalid
	// Retry-After header. Nonpositive values use one second.
	FallbackWait time.Duration

	// once initializes pacing when concurrent callers first share this limiter.
	once sync.Once

	// interval is the minimum time between starts, or zero without pacing.
	interval time.Duration

	// turn lets one caller wait for the next slot when pacing is enabled.
	turn chan struct{}

	// mu protects next while in-flight responses can extend a cooldown.
	mu sync.Mutex

	// next is the earliest start allowed by both pacing and server cooldowns.
	next time.Time
}

// RoundTrip waits for permission to send one request. A 429 delays subsequent
// requests even when the caller will not retry this one.
func (t *RateLimitTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	if err := t.acquire(req.Context()); err != nil {
		if req.Body != nil {
			_ = req.Body.Close()
		}

		return nil, err
	}

	resp, err := baseTransport(t.Base).RoundTrip(req)
	if err == nil && resp != nil && resp.StatusCode == http.StatusTooManyRequests {
		t.cooldown(resp)
	}

	return finalResult(resp, err)
}

// CloseIdleConnections forwards [http.Client.CloseIdleConnections] to Base
// when it supports closing idle connections.
func (t *RateLimitTransport) CloseIdleConnections() {
	closeIdleConnections(t.Base)
}

func (t *RateLimitTransport) acquire(ctx context.Context) error {
	if t.RequestsPerMinute > 0 {
		t.once.Do(func() {
			// Round up so fractional nanoseconds never admit an extra request.
			t.interval = (time.Minute-1)/time.Duration(t.RequestsPerMinute) + 1
			t.turn = make(chan struct{}, 1)
		})

		select {
		case t.turn <- struct{}{}:
			defer func() { <-t.turn }()
		case <-ctx.Done():
			return ctx.Err()
		}
	}

	// Recheck after waking. Another response may have extended the cooldown.
	for ctx.Err() == nil {
		delay := t.tryStart()
		if delay <= 0 {
			return nil
		}
		if err := wait(ctx, delay); err != nil {
			return err
		}
	}

	return ctx.Err()
}

func (t *RateLimitTransport) tryStart() time.Duration {
	t.mu.Lock()
	defer t.mu.Unlock()

	now := time.Now()
	if now.Before(t.next) {
		return t.next.Sub(now)
	}
	t.next = now.Add(t.interval)

	return 0
}

func (t *RateLimitTransport) cooldown(resp *http.Response) {
	delay, ok := retryAfter(resp)
	if !ok {
		delay = t.FallbackWait
		if delay <= 0 {
			delay = time.Second
		}
	}

	until := time.Now().Add(delay)
	t.mu.Lock()
	defer t.mu.Unlock()

	if until.After(t.next) {
		t.next = until
	}
}
