package httpretry_test

import (
	"context"
	"net/http"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/talav/httpretry"
)

func TestRateLimit(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		// name describes the interaction between pacing and backoff.
		name string

		// first is the response before the measured interval.
		first reply

		// attempts is the maximum number of sends for one request.
		attempts int

		// spacing is the proactive limit between request starts.
		spacing time.Duration

		// fallback is the configured cooldown without a valid header.
		fallback time.Duration

		// delay is the expected interval between the two sends.
		delay time.Duration

		// statuses lists the responses visible to the client across calls.
		statuses []int
	}{
		{"pace retries", reply{status: 503}, 2, time.Second, 0, time.Second, []int{200}},
		{"pace independent requests", reply{status: 200}, 1, time.Second, 0, time.Second, []int{200, 200}},
		{"longer pacing wins", reply{status: 429, retryAfter: "1"}, 2, 2 * time.Second, 0, 2 * time.Second, []int{200}},
		{"overlapping waits", reply{status: 429, retryAfter: "2"}, 2, time.Second, 0, 2 * time.Second, []int{200}},
		{"over budget", reply{status: 429, retryAfter: "60"}, 2, 0, 0, time.Minute, []int{429, 200}},
		{"final attempt", reply{status: 429, retryAfter: "2"}, 1, 0, 0, 2 * time.Second, []int{429, 200}},
		{"no header", reply{status: 429}, 1, 0, 0, time.Second, []int{429, 200}},
		{"malformed header", reply{status: 429, retryAfter: "-1"}, 1, 0, 3 * time.Second, 3 * time.Second, []int{429, 200}},
		{"unrelated response", reply{status: 503, retryAfter: "60"}, 1, 0, 0, 0, []int{503, 200}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			synctest.Test(t, func(t *testing.T) {
				wire := script{steps: []reply{tc.first, {status: 200}}}
				limit := &httpretry.RateLimitTransport{Base: &wire, MinInterval: tc.spacing, FallbackWait: tc.fallback}
				tr := httpretry.Transport{Base: limit, MaxAttempts: tc.attempts}
				client := &http.Client{Transport: tr}
				for _, status := range tc.statuses {
					resp, err := client.Do(newRequest(t, http.MethodGet, nil))
					if err != nil {
						t.Fatal(err)
					}
					_ = resp.Body.Close()
					if resp.StatusCode != status {
						t.Fatalf("got status %d, want %d", resp.StatusCode, status)
					}
				}
				if wire.calls != 2 {
					t.Fatalf("got %d sends, want 2", wire.calls)
				}
				if delay := wire.steps[1].sent.Sub(wire.steps[0].sent); delay != tc.delay {
					t.Errorf("send interval = %v, want %v", delay, tc.delay)
				}
			})
		})
	}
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

func TestConcurrentCooldown(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		wire := script{steps: []reply{{status: 429, retryAfter: "5"}, {status: 200}}}
		base := heldResponse{RoundTripper: &wire, release: make(chan struct{})}
		limit := &httpretry.RateLimitTransport{Base: base, MinInterval: time.Second}
		tr := httpretry.Transport{Base: limit, MaxAttempts: 1}

		// The test releases the first response and waits for both callers.
		var wg sync.WaitGroup
		for range 2 {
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
		close(base.release)
		synctest.Wait()

		// A third caller can cancel while queued behind the active timer.
		ctx, cancel := context.WithTimeout(t.Context(), time.Second)
		defer cancel()
		body := &trackedBody{Reader: strings.NewReader("queued")}
		resp, err := tr.RoundTrip(newRequest(t, http.MethodPut, body).WithContext(ctx))
		requireFailure(t, resp, err, context.DeadlineExceeded)
		wg.Wait()
		if body.closes != 1 || wire.calls != 2 {
			t.Fatalf("got %d queued body closes and %d sends, want 1 and 2", body.closes, wire.calls)
		}
		if delay := wire.steps[1].sent.Sub(wire.steps[0].sent); delay != 5*time.Second {
			t.Errorf("already waiting request ignored cooldown, waited %v", delay)
		}
	})
}

func TestCooldownSurvivesCancellation(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		wire := script{steps: []reply{{status: 429, retryAfter: "60"}, {status: 200}}}
		limit := &httpretry.RateLimitTransport{Base: &wire}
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
