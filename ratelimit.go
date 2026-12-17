package httpretry

import (
	"context"
	"net/http"
	"sync"
	"time"
)

// RateLimitTransport spaces request starts and shares HTTP 429 cooldowns.
// Use one instance per provider quota as [Transport.Base] so each retry is
// paced. Configure it before first use and never copy it after that.
type RateLimitTransport struct {
	// Base sends a single request. Nil uses http.DefaultTransport.
	Base http.RoundTripper

	// MinInterval is the minimum time between starts. Nonpositive values
	// disable proactive pacing without disabling cooldowns.
	MinInterval time.Duration

	// FallbackWait is the cooldown after a 429 without a valid Retry-After.
	// Nonpositive values use one second.
	FallbackWait time.Duration

	// once initializes turn so the zero value can be shared immediately.
	once sync.Once

	// turn lets just one queued caller run a timer. Waiting for a turn
	// is cancellable and never holds up a response extending the cooldown.
	turn chan struct{}

	// mu protects next from concurrent responses and the current waiter.
	mu sync.Mutex

	// next is the earliest allowed start under both pacing and cooldown.
	next time.Time
}

// RoundTrip sends one request and records a cooldown even on the last attempt.
func (t *RateLimitTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	if err := t.acquire(req.Context()); err != nil {
		if req.Body != nil {
			_ = req.Body.Close()
		}

		return nil, err
	}

	resp, err := baseTransport(t.Base).RoundTrip(req)
	if resp != nil && resp.StatusCode == http.StatusTooManyRequests {
		t.cooldown(resp.Header.Get("Retry-After"))
	}

	return finalResult(resp, err)
}

// CloseIdleConnections forwards [http.Client.CloseIdleConnections] to Base.
func (t *RateLimitTransport) CloseIdleConnections() {
	closeIdleConnections(t.Base)
}

func (t *RateLimitTransport) acquire(ctx context.Context) error {
	t.once.Do(func() { t.turn = make(chan struct{}, 1) })
	select {
	case t.turn <- struct{}{}:
		defer func() { <-t.turn }()
	case <-ctx.Done():
		return ctx.Err()
	}

	// Another in-flight response can extend the cooldown while we sleep.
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
	t.next = now.Add(t.MinInterval)

	return 0
}

func (t *RateLimitTransport) cooldown(header string) {
	delay, ok := parseRetryAfter(header)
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
