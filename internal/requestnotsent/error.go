package requestnotsent

import "errors"

// Error identifies a failure that occurred before transmission.
type Error struct {
	Err error
}

func (e *Error) Error() string {
	return e.Err.Error()
}

func (e *Error) Unwrap() error {
	return e.Err
}

// NothingSent reports whether err, the error of the whole write of a message,
// tells that nothing of the message was sent.
func NothingSent(err error) bool {
	var notSent *Error
	return errors.As(err, &notSent)
}

// MaybeSent returns err without its mark as an Error: for a message of an
// exchange that follows one that was sent, as the exchange as a whole may then
// have reached the peer. The returned error has the text of err, and errors.Is
// and errors.As find everything else that err wraps.
func MaybeSent(err error) error {
	if !NothingSent(err) {
		return err
	}
	return &maybeSentError{err: err}
}

// maybeSentError hides an Error in err, wherever err wraps it. It has no
// Unwrap, which would show it.
type maybeSentError struct {
	err error
}

func (e *maybeSentError) Error() string {
	return e.err.Error()
}

func (e *maybeSentError) Is(target error) bool {
	return errors.Is(e.err, target)
}

func (e *maybeSentError) As(target any) bool {
	if _, ok := target.(**Error); ok {
		return false
	}
	return errors.As(e.err, target)
}
