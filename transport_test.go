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
	"time"

	"github.com/talav/httpretry"
)

const requestURL = "https://example.test/private?token=secret"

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
	for _, message := range []string{err.Error(), fmt.Sprintf("%#v", err)} {
		if strings.Contains(message, "example.test") || strings.Contains(message, "secret") {
			t.Errorf("error contains the private URL: %q", message)
		}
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
		{"429 then 501 then 599", 0, []reply{{status: 429}, {status: 501}, {status: 599}}},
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
	dial := &net.OpError{Op: "dial", Err: &net.DNSError{Name: requestURL, IsTimeout: true}}
	sensitive := &url.Error{Op: "get", URL: requestURL, Err: dial}
	for _, tc := range []struct {
		name  string
		steps []reply
		want  error
	}{
		{"last network failure", []reply{{err: io.ErrClosedPipe}, {err: sensitive}}, sensitive},
		{"permanent failure", []reply{{err: errors.ErrUnsupported}}, errors.ErrUnsupported},
		{"local failure with URL", []reply{{err: &url.Error{URL: requestURL, Err: errors.ErrUnsupported}}}, errors.ErrUnsupported},
		{"canceled transport", []reply{{err: context.Canceled}}, context.Canceled},
	} {
		t.Run(tc.name, func(t *testing.T) {
			wire := script{steps: tc.steps}
			tr := httpretry.Transport{Base: &wire, MaxAttempts: 2, MaxWait: time.Nanosecond}
			resp, err := tr.RoundTrip(newRequest(t, http.MethodGet, nil))
			requireFailure(t, resp, err, tc.want)
			if wire.calls != len(tc.steps) {
				t.Fatalf("sent %d attempts, want %d", wire.calls, len(tc.steps))
			}
		})
	}
}

func TestGetBodyError(t *testing.T) {
	cause := fmt.Errorf("cannot open body for %s", requestURL)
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
	dial := &net.DNSError{Name: requestURL, IsTimeout: true}
	wire := script{steps: []reply{{err: dial}}}
	client := &http.Client{Transport: httpretry.Transport{Base: &wire, MaxAttempts: 1}}
	resp, err := client.Do(newRequest(t, http.MethodGet, nil))
	if resp != nil {
		_ = resp.Body.Close()
		t.Fatal("unexpected response on dial failure")
	}
	outer, ok := errors.AsType[*url.Error](err)
	if !ok || outer.URL != requestURL || !outer.Timeout() {
		t.Fatalf("expected net/http's URL wrapper and the final timeout, got %v", err)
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
