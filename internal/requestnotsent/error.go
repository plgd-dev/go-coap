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

// AfterSendError marks the error of a write that failed after the first
// datagram of the message was sent, or counts as sent since it may be
// retransmitted, such as while the write waited for the acknowledgement, or
// after one of the messages that carry its body was sent. An Error in its
// chain then tells only that a later attempt, such as a retransmission, or a
// later message was not sent. The chain itself is kept as it is.
type AfterSendError struct {
	Err error
}

func (e *AfterSendError) Error() string {
	return e.Err.Error()
}

func (e *AfterSendError) Unwrap() error {
	return e.Err
}

// NothingSent reports whether err, the error of the whole write of a message,
// tells that nothing of the message was sent.
func NothingSent(err error) bool {
	var notSent *Error
	var afterSend *AfterSendError
	return errors.As(err, &notSent) && !errors.As(err, &afterSend)
}
