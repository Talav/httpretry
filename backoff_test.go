package httpretry_test

import (
	"context"
	"errors"
	"math"
	"net/http"
	"testing"
	"testing/synctest"
	"time"

	"github.com/talav/httpretry"
)

func TestRetryAfter(t *testing.T) {
	const maxWait = 5 * time.Second
	for _, tc := range []struct {
		name   string
		header string
		date   time.Duration // relative to the time of the response
		wait   time.Duration
	}{
		{name: "seconds", header: " 2 ", wait: 2 * time.Second},
		{name: "future date", date: 3 * time.Second, wait: 3 * time.Second},
		{name: "past date", date: -time.Hour, wait: 0},
		{name: "immediate", header: "0", wait: 0},
		{name: "capped seconds", header: "20", wait: maxWait},
		{name: "capped date", date: time.Hour, wait: maxWait},
		{name: "seconds too large for an integer", header: "99999999999999999999999999", wait: maxWait},
		{name: "invalid seconds use backoff", header: "-1", wait: maxWait},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				header := tc.header
				if tc.date != 0 {
					header = time.Now().Add(tc.date).UTC().Format(http.TimeFormat)
				}
				wire := script{steps: []reply{{status: 503, retryAfter: header}, {status: 200}}}
				tr := httpretry.Transport{Base: &wire, MinWait: maxWait, MaxWait: maxWait}
				resp, err := tr.RoundTrip(newRequest(t, http.MethodGet, nil))
				if err != nil {
					t.Fatal(err)
				}
				_ = resp.Body.Close()
				if delay := wire.steps[1].sent.Sub(wire.steps[0].sent); delay != tc.wait {
					t.Errorf("waited %v, want %v", delay, tc.wait)
				}
			})
		})
	}
}

func TestExponentialBackoff(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const sec = time.Second
		wire := script{steps: []reply{{status: 503}, {status: 503}, {status: 503}, {status: 503}, {status: 200}}}
		tr := httpretry.Transport{Base: &wire, MaxAttempts: 5, MinWait: sec, MaxWait: 8 * sec}
		resp, err := tr.RoundTrip(newRequest(t, http.MethodGet, nil))
		if err != nil {
			t.Fatal(err)
		}
		_ = resp.Body.Close()
		windows := [][2]time.Duration{{sec, 2 * sec}, {2 * sec, 4 * sec}, {4 * sec, 8 * sec}, {4 * sec, 8 * sec}}
		for i, window := range windows {
			delay := wire.steps[i+1].sent.Sub(wire.steps[i].sent)
			if delay < window[0] || delay > window[1] {
				t.Errorf("retry %d waited %v, want [%v, %v]", i+1, delay, window[0], window[1])
			}
		}
	})
}

func TestInterruptedBackoff(t *testing.T) {
	for _, tc := range []struct {
		name string
		wait time.Duration
		want error
	}{
		{"canceled during wait", time.Hour, context.Canceled},
		{"deadline before retry", math.MaxInt64, context.DeadlineExceeded},
		{"deadline at retry", time.Second, context.DeadlineExceeded},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				var ctx context.Context
				var cancel context.CancelFunc
				if errors.Is(tc.want, context.Canceled) {
					ctx, cancel = context.WithCancel(t.Context())
					time.AfterFunc(time.Second, cancel)
				} else {
					ctx, cancel = context.WithTimeout(t.Context(), time.Second)
				}
				defer cancel()
				wire := script{steps: []reply{{status: 429}}}
				tr := httpretry.Transport{Base: &wire, MinWait: tc.wait, MaxWait: tc.wait}
				start := time.Now()
				resp, err := tr.RoundTrip(newRequest(t, http.MethodGet, nil).WithContext(ctx))
				requireFailure(t, resp, err, tc.want)
				if wire.calls != 1 || time.Since(start) != time.Second {
					t.Fatalf("got %d sends in %v, want one send in one second", wire.calls, time.Since(start))
				}
				discarded := wire.steps[0].body
				if discarded.closes != 1 || !discarded.closedAt.Equal(start) {
					t.Error("response body must be closed before backoff begins")
				}
			})
		})
	}
}
