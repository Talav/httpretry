package httpretry_test

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/talav/httpretry"
)

// startTimes records GET attempts from concurrent callers.
type startTimes chan time.Time

func (s startTimes) RoundTrip(*http.Request) (*http.Response, error) {
	s <- time.Now()

	return &http.Response{StatusCode: http.StatusOK, Body: http.NoBody}, nil
}

func requireStatus(t *testing.T, client *http.Client, req *http.Request, want int) {
	t.Helper()

	resp, err := client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != want {
		t.Fatalf("got status %d, want %d", resp.StatusCode, want)
	}
}

func TestRateLimitTransport(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		// name describes the interaction between pacing and backoff.
		name string

		// first is the response before the measured interval.
		first reply

		// attempts configures the outer retry transport. Zero tests the limiter alone.
		attempts int

		// requestsPerMinute sets the proactive rate for both sends.
		requestsPerMinute int

		// fallback is the configured cooldown without a valid header.
		fallback time.Duration

		// delay is the expected interval between the two sends.
		delay time.Duration

		// statuses lists the responses visible to the client across calls.
		statuses []int
	}{
		{"pace retries", reply{status: 503, retryAfter: "0"}, 2, 120, 0, 500 * time.Millisecond, []int{200}},
		{"pace independent requests", reply{status: 200}, 0, 60, 0, time.Second, []int{200, 200}},
		{"round interval up", reply{status: 200}, 0, 7, 0, time.Minute/7 + time.Nanosecond, []int{200, 200}},
		{"external pacing", reply{status: 200}, 0, 0, 0, 0, []int{200, 200}},
		{"negative rate", reply{status: 200}, 0, -1, 0, 0, []int{200, 200}},
		{"longer pacing wins", reply{status: 429, retryAfter: "1"}, 2, 30, 0, 2 * time.Second, []int{200}},
		{"overlapping waits", reply{status: 429, retryAfter: "2"}, 2, 60, 0, 2 * time.Second, []int{200}},
		{"over retry budget", reply{status: 429, retryAfter: "60"}, 2, 0, 0, time.Minute, []int{429, 200}},
		{"final attempt", reply{status: 429, retryAfter: "2"}, 1, 0, 0, 2 * time.Second, []int{429, 200}},
		{"future date", reply{status: 429, retryAfter: "future"}, 0, 0, 0, 3 * time.Second, []int{429, 200}},
		{"immediate", reply{status: 429, retryAfter: "0"}, 0, 0, time.Hour, 0, []int{429, 200}},
		{"no header", reply{status: 429}, 0, 0, 0, time.Second, []int{429, 200}},
		{"negative fallback", reply{status: 429}, 0, 0, -time.Second, time.Second, []int{429, 200}},
		{"malformed header", reply{status: 429, retryAfter: "-1"}, 0, 0, 3 * time.Second, 3 * time.Second, []int{429, 200}},
		{"unrelated response", reply{status: 503, retryAfter: "60"}, 0, 0, 0, 0, []int{503, 200}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			synctest.Test(t, func(t *testing.T) {
				wire := script{steps: []reply{tc.first, {status: 200}}}
				if tc.first.retryAfter == "future" {
					wire.steps[0].retryAfter = time.Now().UTC().Add(3 * time.Second).Format(http.TimeFormat)
				}

				limit := &httpretry.RateLimitTransport{
					Base:              &wire,
					RequestsPerMinute: tc.requestsPerMinute,
					FallbackWait:      tc.fallback,
				}
				client := &http.Client{Transport: limit}
				if tc.attempts > 0 {
					client.Transport = &httpretry.Transport{Base: limit, MaxAttempts: tc.attempts}
				}
				start := time.Now()
				for _, status := range tc.statuses {
					requireStatus(t, client, newRequest(t, http.MethodGet, nil), status)
				}
				if wire.calls != 2 || !wire.steps[0].sent.Equal(start) {
					t.Fatalf("expected two sends starting immediately, got %d sends", wire.calls)
				}
				if delay := wire.steps[1].sent.Sub(start); delay != tc.delay {
					t.Errorf("send interval = %v, want %v", delay, tc.delay)
				}
				if wire.steps[0].body.closes != 1 || wire.steps[1].body.closes != 1 {
					t.Error("each response body must be closed exactly once")
				}
			})
		})
	}
}

func TestRateLimitConcurrentFirstUse(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		const requests = 8
		starts := make(startTimes, requests)
		limiter := &httpretry.RateLimitTransport{Base: starts, RequestsPerMinute: 120}
		start := time.Now()

		// The test waits for all callers and bounds their queue time.
		ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
		defer cancel()
		var wg sync.WaitGroup
		for range requests {
			req := newRequest(t, http.MethodGet, nil).WithContext(ctx)
			wg.Go(func() {
				resp, err := limiter.RoundTrip(req)
				if err != nil {
					t.Error(err)

					return
				}
				_ = resp.Body.Close()
			})
		}
		wg.Wait()

		if len(starts) != requests {
			t.Fatalf("got %d sends, want %d", len(starts), requests)
		}
		for i := range requests {
			got := (<-starts).Sub(start)
			if want := time.Duration(i) * 500 * time.Millisecond; got != want {
				t.Errorf("request %d started at %v, want %v", i+1, got, want)
			}
		}
	})
}

// heldResponse keeps the first request in flight while another queues for pacing.
type heldResponse struct {
	// RoundTripper provides the scripted response sequence.
	http.RoundTripper

	// release signals that the server has sent its first response.
	release chan struct{}
}

func (b heldResponse) RoundTrip(req *http.Request) (*http.Response, error) {
	resp, err := b.RoundTripper.RoundTrip(req)
	if err == nil && resp.StatusCode == http.StatusTooManyRequests {
		select {
		case <-b.release:
		case <-req.Context().Done():
			_ = resp.Body.Close()

			return nil, req.Context().Err()
		}
	}

	return resp, err
}

func TestRateLimitConcurrentCooldown(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		wire := script{steps: []reply{{status: 429, retryAfter: "5"}, {status: 200}, {status: 200}}}
		base := heldResponse{RoundTripper: &wire, release: make(chan struct{})}
		tr := &httpretry.RateLimitTransport{Base: base, RequestsPerMinute: 60}

		// The test releases the first response and waits for both callers.
		var wg sync.WaitGroup
		startRequest := func() {
			req := newRequest(t, http.MethodGet, nil)
			wg.Go(func() {
				resp, err := tr.RoundTrip(req)
				if err != nil {
					t.Error(err)

					return
				}
				_ = resp.Body.Close()
			})
			synctest.Wait()
		}

		// Another client can send while the first response is still in flight.
		startRequest()
		client := &http.Client{Transport: tr}
		requireStatus(t, client, newRequest(t, http.MethodGet, nil), http.StatusOK)

		// The delayed 429 arrives while a new request is waiting for its slot.
		startRequest()
		close(base.release)
		synctest.Wait()

		// A caller can also cancel while queued behind the active timer.
		ctx, cancel := context.WithTimeout(t.Context(), time.Second)
		defer cancel()
		body := &trackedBody{Reader: strings.NewReader("queued")}
		resp, err := tr.RoundTrip(newRequest(t, http.MethodPut, body).WithContext(ctx))
		requireFailure(t, resp, err, context.DeadlineExceeded)
		wg.Wait()
		if body.closes != 1 || wire.calls != 3 {
			t.Fatalf("got %d queued body closes and %d sends, want 1 and 3", body.closes, wire.calls)
		}
		if delay := wire.steps[1].sent.Sub(wire.steps[0].sent); delay != time.Second {
			t.Errorf("second request waited %v, want one second", delay)
		}
		if delay := wire.steps[2].sent.Sub(wire.steps[1].sent); delay != 5*time.Second {
			t.Errorf("already waiting request ignored cooldown, waited %v", delay)
		}
	})
}

func TestRateLimitCooldownSurvivesCancellation(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		wire := script{steps: []reply{{status: 429, retryAfter: "60"}, {status: 200}}}
		limit := &httpretry.RateLimitTransport{Base: &wire, RequestsPerMinute: 60}
		tr := httpretry.Transport{Base: limit}
		start := time.Now()
		resp, err := tr.RoundTrip(newRequest(t, http.MethodGet, nil))
		if err != nil {
			t.Fatal(err)
		}
		_ = resp.Body.Close()
		if time.Since(start) != 0 || resp.StatusCode != http.StatusTooManyRequests {
			t.Fatal("expected an immediate 429")
		}

		ctx, cancel := context.WithTimeout(t.Context(), time.Second)
		defer cancel()
		resp, err = tr.RoundTrip(newRequest(t, http.MethodGet, nil).WithContext(ctx))
		requireFailure(t, resp, err, context.DeadlineExceeded)
		if wire.calls != 1 || time.Since(start) != time.Second {
			t.Fatal("a canceled waiter must leave the cooldown intact")
		}

		resp, err = tr.RoundTrip(newRequest(t, http.MethodGet, nil))
		if err != nil {
			t.Fatal(err)
		}
		_ = resp.Body.Close()
		if wire.calls != 2 || time.Since(start) != time.Minute {
			t.Errorf("got %d sends in %v, want 2 sends one minute apart", wire.calls, time.Since(start))
		}
	})
}

func TestRateLimitCanceledBeforeSend(t *testing.T) {
	t.Parallel()

	wire := script{}
	limit := &httpretry.RateLimitTransport{Base: &wire}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	body := &trackedBody{Reader: strings.NewReader("unsent")}
	resp, err := limit.RoundTrip(newRequest(t, http.MethodPost, body).WithContext(ctx))
	requireFailure(t, resp, err, context.Canceled)
	if wire.calls != 0 || body.closes != 1 {
		t.Fatalf("got %d sends and %d closes, want zero sends and one close", wire.calls, body.closes)
	}
}

func TestRateLimitDefaultBase(t *testing.T) {
	t.Parallel()

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusTooManyRequests)
	}))
	defer server.Close()

	for _, limit := range []*httpretry.RateLimitTransport{{}, {RequestsPerMinute: 120}} {
		client := &http.Client{Transport: limit}
		req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, server.URL, nil)
		if err != nil {
			t.Fatal(err)
		}
		requireStatus(t, client, req, http.StatusTooManyRequests)
	}
}

func TestRateLimitCloseIdleConnections(t *testing.T) {
	t.Parallel()

	base := &idleCloser{}
	limiter := &httpretry.RateLimitTransport{Base: base, RequestsPerMinute: 120}
	client := &http.Client{Transport: &httpretry.Transport{Base: limiter}}
	client.CloseIdleConnections()
	if !base.closed {
		t.Error("base transport did not receive CloseIdleConnections through the limiter")
	}
}
