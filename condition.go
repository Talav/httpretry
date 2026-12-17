package httpretry

import (
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"slices"
	"syscall"
)

// Condition reports whether to retry one attempt. The transport passes either
// a response or an error. Conditions may inspect headers but must leave the
// response and its body untouched. Shared conditions must be concurrency-safe.
type Condition func(resp *http.Response, err error) bool

// Default matches [NetworkError] and HTTP 408, 429, 500, 502, 503 and 504.
func Default(resp *http.Response, err error) bool {
	if err != nil {
		return NetworkError(nil, err)
	}
	if resp == nil {
		return false
	}
	switch resp.StatusCode {
	case http.StatusRequestTimeout, http.StatusTooManyRequests, http.StatusInternalServerError,
		http.StatusBadGateway, http.StatusServiceUnavailable, http.StatusGatewayTimeout:
		return true
	default:
		return false
	}
}

// NetworkError matches transient DNS failures, timeouts and interrupted
// connections while the request context is active.
func NetworkError(_ *http.Response, err error) bool {
	if err == nil || errors.Is(err, context.Canceled) {
		return false
	}
	if dns, ok := errors.AsType[*net.DNSError](err); ok {
		return !dns.IsNotFound && (dns.IsTimeout || dns.IsTemporary)
	}
	if network, ok := errors.AsType[net.Error](err); ok && network.Timeout() {
		return true
	}

	return isConnectionError(err)
}

// StatusCodes matches responses with one of the listed HTTP status codes.
// An empty list matches nothing.
func StatusCodes(codes ...int) Condition {
	return func(resp *http.Response, err error) bool {
		return err == nil && resp != nil && slices.Contains(codes, resp.StatusCode)
	}
}

// Any evaluates conditions in order until one matches. An empty list or
// a nil condition contributes no match.
func Any(conditions ...Condition) Condition {
	return func(resp *http.Response, err error) bool {
		for _, condition := range conditions {
			if condition != nil && condition(resp, err) {
				return true
			}
		}

		return false
	}
}

// All evaluates conditions in order until one fails. An empty list matches
// every result. A nil condition never matches.
func All(conditions ...Condition) Condition {
	return func(resp *http.Response, err error) bool {
		for _, condition := range conditions {
			if condition == nil || !condition(resp, err) {
				return false
			}
		}

		return true
	}
}

func isConnectionError(err error) bool {
	return errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) ||
		errors.Is(err, io.ErrClosedPipe) || errors.Is(err, net.ErrClosed) ||
		errors.Is(err, syscall.ECONNRESET) || errors.Is(err, syscall.ECONNABORTED) ||
		errors.Is(err, syscall.ECONNREFUSED) || errors.Is(err, syscall.EPIPE)
}
