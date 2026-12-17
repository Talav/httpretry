package httpretry

import (
	"errors"
	"io"
	"net"
	"net/http"
	"slices"
	"syscall"
)

// Policy selects the operations and failures eligible for retry. Implementations
// must be safe for concurrent use and must not change or consume the request.
// Embed DefaultPolicy to override individual decisions.
type Policy interface {
	// IsIdempotent reports whether repeating this operation is safe.
	IsIdempotent(req *http.Request) bool

	// RetryStatus selects responses that might succeed on another attempt.
	RetryStatus(statusCode int) bool

	// RetryError classifies a transport failure while the request is active.
	// The error may contain sensitive details from the base transport.
	RetryError(err error) bool
}

// DefaultPolicy retries idempotent operations on transient failures.
// A non-nil list replaces its defaults. An empty list disables that category.
type DefaultPolicy struct {
	// Methods lists methods known to be idempotent for every endpoint using
	// this transport. For endpoint-specific exceptions override IsIdempotent.
	Methods []string

	// StatusCodes lists HTTP response codes eligible for retry.
	StatusCodes []int
}

// IsIdempotent defaults to the idempotent methods defined by HTTP.
func (p DefaultPolicy) IsIdempotent(req *http.Request) bool {
	method := req.Method
	if method == "" {
		method = http.MethodGet
	}
	if p.Methods != nil {
		return slices.Contains(p.Methods, method)
	}
	switch method {
	case http.MethodGet, http.MethodHead, http.MethodOptions, http.MethodTrace, http.MethodPut, http.MethodDelete:
		return true
	default:
		return false
	}
}

// RetryStatus defaults to 408, 429, 500, 502, 503 and 504.
func (p DefaultPolicy) RetryStatus(statusCode int) bool {
	if p.StatusCodes != nil {
		return slices.Contains(p.StatusCodes, statusCode)
	}
	switch statusCode {
	case http.StatusRequestTimeout, http.StatusTooManyRequests, http.StatusInternalServerError,
		http.StatusBadGateway, http.StatusServiceUnavailable, http.StatusGatewayTimeout:
		return true
	default:
		return false
	}
}

// RetryError recognizes transient DNS failures, timeouts and interrupted
// connections. A net.Error alone can also mean a permanent configuration error.
func (DefaultPolicy) RetryError(err error) bool {
	if dns, ok := errors.AsType[*net.DNSError](err); ok {
		return !dns.IsNotFound && (dns.IsTimeout || dns.IsTemporary)
	}
	if network, ok := errors.AsType[net.Error](err); ok && network.Timeout() {
		return true
	}

	return isConnectionError(err)
}

func isConnectionError(err error) bool {
	return errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) ||
		errors.Is(err, io.ErrClosedPipe) || errors.Is(err, net.ErrClosed) ||
		errors.Is(err, syscall.ECONNRESET) || errors.Is(err, syscall.ECONNABORTED) ||
		errors.Is(err, syscall.ECONNREFUSED) || errors.Is(err, syscall.EPIPE)
}
