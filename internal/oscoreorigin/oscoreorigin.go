// Package oscoreorigin marks the errors of OSCORE request processing whose
// origin the transports trust: errors returned by an IncomingRequestHook and
// the Processor's own wrapping of ErrCombinedRequestFailed. Errors from
// application adapters, such as a replay window store, are wrapped into the
// processing error too, so without the mark an adapter could make a
// transport send a hook error response, or keep a request recorded as
// retained, which only the hook may request.
package oscoreorigin

import "errors"

type markedError struct {
	err error
}

func (e *markedError) Error() string { return e.err.Error() }

// Unwrap keeps errors.Is and errors.As working through the mark.
func (e *markedError) Unwrap() error { return e.err }

// Mark returns err marked as coming from a trusted origin, or nil if err is
// nil.
func Mark(err error) error {
	if err == nil {
		return nil
	}
	return &markedError{err: err}
}

// Trusted returns the first error in the tree of err that Mark marked, or
// nil if there is none. Only the returned error, and not the rest of err, may
// be inspected for what a trusted origin attached.
func Trusted(err error) error {
	var marked *markedError
	if !errors.As(err, &marked) {
		return nil
	}
	return marked.err
}
