package httpretry

import "errors"

// The base transport and GetBody can put the entire URL in their errors.
// Keep those errors out of the printable chain. Callers can still match
// a sentinel or explicitly inspect a typed cause.
type requestError struct {
	message string
	cause   error
}

func (e *requestError) Error() string        { return e.message }
func (e *requestError) GoString() string     { return e.message }
func (e *requestError) Is(target error) bool { return errors.Is(e.cause, target) }
func (e *requestError) As(target any) bool   { return errors.As(e.cause, target) }

// net/url.Error checks its immediate cause for Timeout.
func (e *requestError) Timeout() bool {
	var timeout interface{ Timeout() bool }

	return errors.As(e.cause, &timeout) && timeout.Timeout()
}
