package httpretry_test

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"net"
	"net/http"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/talav/httpretry"
)

func TestDefaultPolicy(t *testing.T) {
	t.Parallel()

	policy := httpretry.DefaultPolicy{}
	for _, code := range []int{408, 429, 500, 502, 503, 504} {
		if !policy.RetryStatus(code) {
			t.Errorf("expected to retry status %d", code)
		}
	}
	for _, code := range []int{200, 301, 400, 401, 404, 501, 505, 599} {
		if policy.RetryStatus(code) {
			t.Errorf("unexpected retry for status %d", code)
		}
	}

	for _, tc := range []struct {
		// name identifies the failure mode.
		name string

		// err is the underlying transport failure.
		err error

		// retry indicates whether the default policy accepts the failure.
		retry bool
	}{
		{"temporary DNS", &net.DNSError{IsTemporary: true}, true},
		{"DNS timeout", &net.DNSError{IsTimeout: true}, true},
		{"missing name", &net.OpError{Op: "dial", Err: &net.DNSError{IsNotFound: true}}, false},
		{"invalid address", &net.AddrError{Err: "invalid address"}, false},
		{"permanent network failure", &net.OpError{Op: "dial", Err: errors.ErrUnsupported}, false},
		{"untrusted certificate", &tls.CertificateVerificationError{Err: x509.UnknownAuthorityError{Cert: &x509.Certificate{}}}, false},
		{"timeout", &net.OpError{Op: "read", Err: syscall.ETIMEDOUT}, true},
		{"connection reset", &net.OpError{Op: "read", Err: syscall.ECONNRESET}, true},
		{"connection aborted", syscall.ECONNABORTED, true},
		{"connection refused", syscall.ECONNREFUSED, true},
		{"broken pipe", syscall.EPIPE, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			if got := policy.RetryError(fmt.Errorf("send: %w", tc.err)); got != tc.retry {
				t.Errorf("RetryError = %v, want %v", got, tc.retry)
			}
		})
	}
}

// lookupPolicy permits one read-only POST and accepts all transport failures.
type lookupPolicy struct {
	// DefaultPolicy handles the other methods and statuses.
	httpretry.DefaultPolicy
}

func (p lookupPolicy) IsIdempotent(req *http.Request) bool {
	return p.DefaultPolicy.IsIdempotent(req) || (req.Method == http.MethodPost && req.URL.Path == "/lookup")
}

func (lookupPolicy) RetryError(error) bool { return true }

func TestConfiguredPolicy(t *testing.T) {
	t.Parallel()

	getOnly := httpretry.DefaultPolicy{Methods: []string{http.MethodGet}, StatusCodes: []int{409}}
	for _, tc := range []struct {
		// name identifies the policy decision.
		name string

		// policy selects retryable requests and failures.
		policy httpretry.Policy

		// method is the outbound HTTP method.
		method string

		// path distinguishes read-only lookups from writes.
		path string

		// stream provides a request body that cannot be reopened.
		stream bool

		// first is the result of the initial send.
		first reply

		// sends includes the initial request.
		sends int
	}{
		{"override statuses", getOnly, "GET", "/", false, reply{status: 409}, 2},
		{"replace defaults", getOnly, "GET", "/", false, reply{status: 503}, 1},
		{"restrict methods", getOnly, "PUT", "/", false, reply{status: 409}, 1},
		{"empty methods", httpretry.DefaultPolicy{Methods: []string{}}, "GET", "/", false, reply{status: 503}, 1},
		{"empty statuses", httpretry.DefaultPolicy{StatusCodes: []int{}}, "GET", "/", false, reply{status: 429}, 1},
		{"read-only POST", lookupPolicy{}, "POST", "/lookup", false, reply{status: 503}, 2},
		{"different POST", lookupPolicy{}, "POST", "/orders", false, reply{status: 503}, 1},
		{"one-shot POST", lookupPolicy{}, "POST", "/lookup", true, reply{status: 503}, 1},
		{"custom error", lookupPolicy{}, "GET", "/", false, reply{err: errors.ErrUnsupported}, 2},
		{"canceled", lookupPolicy{}, "GET", "/", false, reply{err: context.Canceled}, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			req := newRequest(t, tc.method, strings.NewReader("payload"))
			req.URL.Path = tc.path
			if tc.stream {
				req.GetBody = nil
			}
			wire := script{steps: []reply{tc.first, {status: 200}}}
			tr := httpretry.Transport{Base: &wire, Policy: tc.policy, MaxWait: time.Nanosecond}
			resp, err := tr.RoundTrip(req)
			if tc.first.err != nil && tc.sends == 1 {
				requireFailure(t, resp, err, tc.first.err)
			} else {
				if err != nil {
					t.Fatal(err)
				}
				_ = resp.Body.Close()
			}
			if wire.calls != tc.sends {
				t.Errorf("got %d sends, want %d", wire.calls, tc.sends)
			}
		})
	}
}
