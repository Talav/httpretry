package httpretry_test

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"net"
	"net/http"
	"syscall"
	"testing"

	"github.com/talav/httpretry"
)

func TestDefault(t *testing.T) {
	t.Parallel()

	for _, code := range []int{408, 429, 500, 502, 503, 504} {
		if !httpretry.Default(&http.Response{StatusCode: code}, nil) {
			t.Errorf("expected to retry status %d", code)
		}
	}
	for _, code := range []int{200, 301, 400, 401, 404, 501, 505, 599} {
		if httpretry.Default(&http.Response{StatusCode: code}, nil) {
			t.Errorf("unexpected retry for status %d", code)
		}
	}

	if httpretry.Default(nil, nil) {
		t.Error("an empty result must not be retried")
	}
}

func TestNetworkError(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		// name identifies the failure mode.
		name string

		// err is the underlying transport failure.
		err error

		// retry indicates whether the failure is transient.
		retry bool
	}{
		{"canceled", context.Canceled, false},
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

			err := fmt.Errorf("send: %w", tc.err)
			if got := httpretry.NetworkError(nil, err); got != tc.retry {
				t.Errorf("NetworkError = %v, want %v", got, tc.retry)
			}
			if got := httpretry.Default(nil, err); got != tc.retry {
				t.Errorf("Default = %v, want %v", got, tc.retry)
			}
		})
	}
}

func TestConditions(t *testing.T) {
	t.Parallel()

	retryable := func(resp *http.Response, _ error) bool {
		return resp != nil && resp.Header.Get("X-Retryable") == "true"
	}
	selected := httpretry.StatusCodes(500, 529)
	extended := httpretry.Any(httpretry.Default, httpretry.StatusCodes(529))
	conditional := httpretry.Any(httpretry.NetworkError, httpretry.All(selected, retryable))
	serverError := &http.Response{StatusCode: http.StatusInternalServerError}
	overloaded := &http.Response{StatusCode: 529, Header: http.Header{"X-Retryable": {"true"}}}
	success := &http.Response{StatusCode: http.StatusOK, Header: http.Header{"X-Retryable": {"true"}}}

	for _, tc := range []struct {
		// name describes the combination under test.
		name string

		// match decides whether to retry the supplied result.
		match httpretry.Condition

		// resp is nil for transport failures.
		resp *http.Response

		// err is nil for HTTP responses.
		err error

		// want is the expected retry decision.
		want bool
	}{
		{"extra status outside defaults", httpretry.Default, overloaded, nil, false},
		{"extend defaults", extended, overloaded, nil, true},
		{"retain default statuses", extended, serverError, nil, true},
		{"retain network errors", extended, nil, net.ErrClosed, true},
		{"status only", selected, serverError, nil, true},
		{"status without response", selected, nil, net.ErrClosed, false},
		{"empty statuses", httpretry.StatusCodes(), serverError, nil, false},
		{"status and header", conditional, overloaded, nil, true},
		{"missing header", conditional, serverError, nil, false},
		{"header alone", conditional, success, nil, false},
		{"network failure", conditional, nil, net.ErrClosed, true},
		{"permanent failure", conditional, nil, errors.ErrUnsupported, false},
		{"empty any", httpretry.Any(), serverError, nil, false},
		{"empty all", httpretry.All(), serverError, nil, true},
		{"nil in any", httpretry.Any(nil, selected), serverError, nil, true},
		{"nil in all", httpretry.All(nil, selected), serverError, nil, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			if got := tc.match(tc.resp, tc.err); got != tc.want {
				t.Errorf("got %v, want %v", got, tc.want)
			}
		})
	}
}

func TestShortCircuit(t *testing.T) {
	t.Parallel()

	unexpected := func(*http.Response, error) bool {
		t.Fatal("evaluated another condition after the result was known")

		return false
	}
	resp := &http.Response{StatusCode: http.StatusServiceUnavailable}
	httpretry.Any(httpretry.Default, unexpected)(resp, nil)
	httpretry.All(httpretry.NetworkError, unexpected)(resp, nil)
}
