package paseo

import "errors"

// outcomeError is a failed request's error with what is known of the daemon's side of it. Its text
// is the error's own.
type outcomeError struct {
	error
	sent bool // the daemon got the request and refused it; false: it never left this process
}

func (e *outcomeError) Unwrap() error { return e.error }

func notSent(err error) error { return &outcomeError{err, false} }

func refused(err error) error { return &outcomeError{err, true} }

// NotSent reports whether err is of a request that never reached the daemon.
func NotSent(err error) bool {
	var o *outcomeError
	return errors.As(err, &o) && !o.sent
}

// Refused reports whether err is the daemon's own refusal of a request. Any other failure that is
// not NotSent (a lost connection, a deadline) leaves unknown whether the daemon acted on it.
func Refused(err error) bool {
	var o *outcomeError
	return errors.As(err, &o) && o.sent
}
