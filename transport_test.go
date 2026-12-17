package httpretry_test

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/talav/httpretry"
)

const requestURL = "https://example.test/"

type trackedBody struct {
	io.Reader
	closes   int
	closedAt time.Time
}

func (b *trackedBody) Close() error {
	b.closes++
	b.closedAt = time.Now()

	return nil
}

type reply struct {
	status     int
	retryAfter string
	err        error
	sent       time.Time
	body       *trackedBody
}

type script struct {
	steps []reply
	calls int
}

func (s *script) RoundTrip(req *http.Request) (*http.Response, error) {
	if req.Body != nil {
		_ = req.Body.Close()
	}
	s.calls++
	if s.calls > len(s.steps) {
		return nil, errors.New("unexpected extra attempt")
	}
	step := &s.steps[s.calls-1]
	step.sent = time.Now()
	if step.err != nil {
		return nil, step.err
	}
	step.body = &trackedBody{Reader: strings.NewReader(http.StatusText(step.status))}

	return &http.Response{
		StatusCode: step.status,
		Header:     http.Header{"Retry-After": {step.retryAfter}},
		Body:       step.body,
	}, nil
}

func newRequest(t *testing.T, method string, content io.Reader) *http.Request {
	t.Helper()
	req, err := http.NewRequestWithContext(t.Context(), method, requestURL, content)
	if err != nil {
		t.Fatal(err)
	}

	return req
}

func requireFailure(t *testing.T, resp *http.Response, err, want error) {
	t.Helper()
	if resp != nil {
		_ = resp.Body.Close()
		t.Fatalf("got HTTP %d, want error", resp.StatusCode)
	}
	if !errors.Is(err, want) {
		t.Fatalf("error %v does not match %v", err, want)
	}
	if err.Error() != want.Error() {
		t.Errorf("transport changed the error message from %q to %q", want, err)
	}
	if wantNet, ok := errors.AsType[*net.OpError](want); ok {
		if got, ok := errors.AsType[*net.OpError](err); !ok || got != wantNet {
			t.Error("lost the typed network error")
		}
	}
}

func TestRoundTrip(t *testing.T) {
	for _, tc := range []struct {
		name  string
		limit int
		steps []reply
	}{
		{"503 then 200", 0, []reply{{status: 503}, {status: 200}}},
		{"429 then 502 then 503", 0, []reply{{status: 429}, {status: 502}, {status: 503}}},
		{"attempts limited to one", 1, []reply{{status: 503}}},
		{"404", 0, []reply{{status: 404}}},
		{"redirect", 0, []reply{{status: 302}}},
		{"outside the 5xx range", 0, []reply{{status: 600}}},
		{"connection error then 200", 2, []reply{{err: &net.OpError{Op: "read", Err: net.ErrClosed}}, {status: 200}}},
		{"EOF then 200", 2, []reply{{err: io.EOF}, {status: 200}}},
		{"short read then 200", 2, []reply{{err: fmt.Errorf("read: %w", io.ErrUnexpectedEOF)}, {status: 200}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			wire := script{steps: tc.steps}
			tr := httpretry.Transport{Base: &wire, MaxAttempts: tc.limit, MaxWait: time.Nanosecond}
			resp, err := tr.RoundTrip(newRequest(t, http.MethodGet, nil))
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = resp.Body.Close() }()

			last := wire.steps[len(wire.steps)-1]
			if wire.calls != len(wire.steps) || resp.StatusCode != last.status || resp.Body != last.body {
				t.Fatalf("got status %d after %d attempts, want final %d after %d", resp.StatusCode, wire.calls, last.status, len(wire.steps))
			}
			if last.body.closes != 0 {
				t.Error("final response body was closed before returning it")
			}
			for _, step := range wire.steps[:len(wire.steps)-1] {
				if step.body != nil && step.body.closes != 1 {
					t.Errorf("discarded %d response body closed %d times", step.status, step.body.closes)
				}
			}
		})
	}
}

func TestReplayEligibility(t *testing.T) {
	for _, tc := range []struct {
		method string
		stream bool
		want   int
	}{
		{"", false, 2},
		{"GET", false, 2},
		{"HEAD", false, 2},
		{"OPTIONS", false, 2},
		{"TRACE", false, 2},
		{"PUT", false, 2},
		{"DELETE", false, 2},
		{"POST", false, 1},
		{"PATCH", false, 1},
		{"CONNECT", false, 1},
		{"get", false, 1},
		{"PUT", true, 1},
	} {
		t.Run(fmt.Sprintf("%s/stream=%t", tc.method, tc.stream), func(t *testing.T) {
			req := newRequest(t, tc.method, http.NoBody)
			req.Method = tc.method // A literal empty method means GET to net/http.
			req.Header.Set("Idempotency-Key", "key")
			if tc.stream {
				req.Body = io.NopCloser(strings.NewReader("one-shot body"))
				req.GetBody = nil
			}
			wire := script{steps: []reply{{status: 503}, {status: 200}}}
			tr := httpretry.Transport{Base: &wire, MaxWait: time.Nanosecond}
			resp, err := tr.RoundTrip(req)
			if err != nil {
				t.Fatal(err)
			}
			_ = resp.Body.Close()
			if wire.calls != tc.want {
				t.Fatalf("attempts = %d, want %d", wire.calls, tc.want)
			}
		})
	}
}

func TestShouldRetry(t *testing.T) {
	t.Parallel()

	getOnly := []string{http.MethodGet}
	postOnly := []string{http.MethodPost}
	for _, tc := range []struct {
		// name identifies the transport guard or custom decision.
		name string

		// methods replaces the default set of idempotent methods.
		methods []string

		// method is the outbound request method.
		method string

		// stream marks a body with no GetBody function.
		stream bool

		// first is the result of the initial send.
		first reply

		// limit includes the original request.
		limit int

		// checks counts the results eligible for the custom condition.
		checks int

		// sends includes the initial request.
		sends int
	}{
		{"custom status", getOnly, "GET", false, reply{status: 529}, 2, 1, 2},
		{"replace defaults", getOnly, "GET", false, reply{status: 503}, 2, 1, 1},
		{"restrict methods", getOnly, "PUT", false, reply{status: 529}, 2, 0, 1},
		{"empty methods", []string{}, "GET", false, reply{status: 529}, 2, 0, 1},
		{"read-only POST", postOnly, "POST", false, reply{status: 529}, 2, 1, 2},
		{"one-shot POST", postOnly, "POST", true, reply{status: 529}, 2, 0, 1},
		{"ordinary POST", nil, "POST", false, reply{status: 529}, 2, 0, 1},
		{"custom error", nil, "GET", false, reply{err: errors.ErrUnsupported}, 2, 1, 2},
		{"canceled", nil, "GET", false, reply{err: context.Canceled}, 2, 0, 1},
		{"limit reached", nil, "GET", false, reply{status: 529}, 1, 0, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			req := newRequest(t, tc.method, strings.NewReader("payload"))
			if tc.stream {
				req.GetBody = nil
			}
			wire := script{steps: []reply{tc.first, {status: 200}}}
			checks := 0
			tr := httpretry.Transport{
				Base:        &wire,
				Methods:     tc.methods,
				MaxAttempts: tc.limit,
				MaxWait:     time.Nanosecond,
				ShouldRetry: func(resp *http.Response, err error) bool {
					checks++
					if err != nil {
						return true
					}

					return resp.StatusCode == 529
				},
			}
			resp, err := tr.RoundTrip(req)
			if tc.first.err != nil && tc.sends == 1 {
				requireFailure(t, resp, err, tc.first.err)
			} else {
				if err != nil {
					t.Fatal(err)
				}
				_ = resp.Body.Close()
			}
			if wire.calls != tc.sends || checks != tc.checks {
				t.Errorf("got %d sends and %d checks, want %d and %d", wire.calls, checks, tc.sends, tc.checks)
			}
		})
	}
}

func TestClientRetryHeader(t *testing.T) {
	t.Parallel()

	var calls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Retry-After", "0")
		if calls.Add(1) == 1 {
			w.Header().Set("X-Retryable", "true")
			w.WriteHeader(529)

			return
		}
		w.Header().Set("X-Retryable", "false")
		w.WriteHeader(http.StatusInternalServerError)
		_, _ = io.WriteString(w, "final response")
	}))
	defer server.Close()

	allowed := func(resp *http.Response, _ error) bool {
		return resp == nil || resp.Header.Get("X-Retryable") != "false"
	}
	client := &http.Client{Transport: httpretry.Transport{
		ShouldRetry: httpretry.All(allowed, httpretry.Any(httpretry.Default, httpretry.StatusCodes(529))),
	}}
	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, server.URL, nil)
	if err != nil {
		t.Fatal(err)
	}
	resp, err := client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	if calls.Load() != 2 || resp.StatusCode != http.StatusInternalServerError || string(body) != "final response" {
		t.Fatalf("got %d sends, status %d and body %q", calls.Load(), resp.StatusCode, body)
	}
}

func TestClientReplaysPUT(t *testing.T) {
	const payload = "request payload"
	var calls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		data, err := io.ReadAll(req.Body)
		if err != nil || string(data) != payload {
			t.Errorf("received %q, error %v", data, err)
		}
		if calls.Add(1) == 1 {
			w.Header().Set("Retry-After", "0")
			w.WriteHeader(http.StatusServiceUnavailable)

			return
		}
		w.WriteHeader(http.StatusCreated)
	}))
	defer server.Close()

	req, err := http.NewRequestWithContext(t.Context(), http.MethodPut, server.URL, strings.NewReader(payload))
	if err != nil {
		t.Fatal(err)
	}
	original, getBody := req.Body, req.GetBody
	replays := 0
	req.GetBody = func() (io.ReadCloser, error) {
		replays++

		return getBody()
	}
	client := &http.Client{Transport: httpretry.Transport{}}
	resp, err := client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusCreated || calls.Load() != 2 || replays != 1 || req.Body != original {
		t.Fatalf("status %d, %d sends, %d replays, original body retained %t", resp.StatusCode, calls.Load(), replays, req.Body == original)
	}
}

func TestTransportErrors(t *testing.T) {
	dial := &net.OpError{Op: "dial", Err: &net.DNSError{Name: "example.test", IsTimeout: true}}
	for _, tc := range []struct {
		// name describes the failure sequence.
		name string

		// steps ends with the error the caller should receive.
		steps []reply
	}{
		{"last network failure", []reply{{err: io.ErrClosedPipe}, {err: dial}}},
		{"permanent failure", []reply{{err: errors.ErrUnsupported}}},
		{"local failure with URL", []reply{{err: &url.Error{URL: requestURL, Err: errors.ErrUnsupported}}}},
		{"canceled transport", []reply{{err: context.Canceled}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			wire := script{steps: tc.steps}
			tr := httpretry.Transport{Base: &wire, MaxAttempts: 2, MaxWait: time.Nanosecond}
			resp, err := tr.RoundTrip(newRequest(t, http.MethodGet, nil))
			requireFailure(t, resp, err, tc.steps[len(tc.steps)-1].err)
			if wire.calls != len(tc.steps) {
				t.Fatalf("sent %d attempts, want %d", wire.calls, len(tc.steps))
			}
		})
	}
}

func TestGetBodyError(t *testing.T) {
	cause := errors.New("cannot reopen body")
	req := newRequest(t, http.MethodPut, strings.NewReader("payload"))
	req.GetBody = func() (io.ReadCloser, error) { return nil, cause }
	wire := script{steps: []reply{{status: 429, retryAfter: "0"}}}
	tr := httpretry.Transport{Base: &wire}
	resp, err := tr.RoundTrip(req)
	requireFailure(t, resp, err, cause)
	if wire.calls != 1 || wire.steps[0].body.closes != 1 {
		t.Error("expected the first response to be closed and no further request to be sent")
	}
}

func TestAlreadyCanceled(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	original := &trackedBody{Reader: strings.NewReader("unsent")}
	wire := script{}
	tr := httpretry.Transport{Base: &wire}
	resp, err := tr.RoundTrip(newRequest(t, http.MethodPut, original).WithContext(ctx))
	requireFailure(t, resp, err, context.Canceled)
	if wire.calls != 0 || original.closes != 1 {
		t.Fatalf("got %d sends and %d closes, want zero sends and one close", wire.calls, original.closes)
	}
}

func TestClientError(t *testing.T) {
	dial := &net.DNSError{Name: "example.test", IsTimeout: true}
	wire := script{steps: []reply{{err: dial}}}
	client := &http.Client{Transport: httpretry.Transport{Base: &wire, MaxAttempts: 1}}
	resp, err := client.Do(newRequest(t, http.MethodGet, nil))
	if resp != nil {
		_ = resp.Body.Close()
		t.Fatal("unexpected response on dial failure")
	}
	outer, ok := errors.AsType[*url.Error](err)
	if !ok || !outer.Timeout() {
		t.Fatalf("expected the original timeout from the transport, got %v", err)
	}
	requireFailure(t, nil, outer.Err, dial)
}

type idleCloser struct {
	http.RoundTripper
	closed bool
}

func (c *idleCloser) CloseIdleConnections() { c.closed = true }

func TestCloseIdleConnections(t *testing.T) {
	base := &idleCloser{}
	client := &http.Client{Transport: httpretry.Transport{Base: base}}
	client.CloseIdleConnections()
	if !base.closed {
		t.Error("base transport did not receive CloseIdleConnections")
	}
}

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
		{name: "exact maximum", header: "5", wait: maxWait},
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

func TestNoTimeToRetry(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		// name describes the limit reached.
		name string

		// header is the server's Retry-After value.
		header string

		// budget is the remaining time on the request context.
		budget time.Duration
	}{
		{"seconds exceed maximum", "20", time.Minute},
		{"date exceeds maximum", "future", time.Minute},
		{"seconds overflow duration", "9223372037", time.Minute},
		{"seconds overflow integer", "99999999999999999999999", time.Minute},
		{"server delay equals deadline", "1", time.Second},
		{"server delay exceeds deadline", "1", time.Millisecond},
		{"local delay equals deadline", "", time.Second},
		{"local delay exceeds deadline", "", time.Millisecond},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			synctest.Test(t, func(t *testing.T) {
				header := tc.header
				if header == "future" {
					header = time.Now().UTC().Add(time.Hour).Format(http.TimeFormat)
				}
				ctx, cancel := context.WithTimeout(t.Context(), tc.budget)
				defer cancel()
				wire := script{steps: []reply{{status: 429, retryAfter: header}}}
				tr := httpretry.Transport{Base: &wire, MinWait: time.Second, MaxWait: time.Second}
				start := time.Now()
				resp, err := tr.RoundTrip(newRequest(t, http.MethodGet, nil).WithContext(ctx))
				if err != nil {
					t.Fatal(err)
				}
				defer func() { _ = resp.Body.Close() }()
				if wire.calls != 1 || time.Since(start) != 0 {
					t.Fatalf("got %d sends in %v, want one immediate response", wire.calls, time.Since(start))
				}
				last := wire.steps[0].body
				if resp.StatusCode != http.StatusTooManyRequests || resp.Body != last || last.closes != 0 || resp.Header.Get("Retry-After") != header {
					t.Fatal("the caller must receive the original open response")
				}
			})
		})
	}
}

func TestInterruptedBackoff(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		time.AfterFunc(time.Second, cancel)
		wire := script{steps: []reply{{status: 429}}}
		tr := httpretry.Transport{Base: &wire, MinWait: time.Hour, MaxWait: time.Hour}
		start := time.Now()
		resp, err := tr.RoundTrip(newRequest(t, http.MethodGet, nil).WithContext(ctx))
		requireFailure(t, resp, err, context.Canceled)
		if wire.calls != 1 || time.Since(start) != time.Second {
			t.Fatalf("got %d sends in %v, want one send in one second", wire.calls, time.Since(start))
		}
		discarded := wire.steps[0].body
		if discarded.closes != 1 || !discarded.closedAt.Equal(start) {
			t.Error("response body must be closed before backoff begins")
		}
	})
}
