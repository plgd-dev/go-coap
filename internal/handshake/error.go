package handshake

import "strings"

// Error marks the error of a failed lazy handshake of a pion/dtls/v4
// connection, which, unlike pion/dtls v3, does not wrap handshake errors in an
// exported type. It keeps the message and the error chain of its cause, so
// that the DTLS session can tell a handshake failure from an error of a
// record read after the handshake.
type Error struct {
	Err error
}

func (e *Error) Error() string {
	return e.Err.Error()
}

func (e *Error) Unwrap() error {
	return e.Err
}

// maxMessageLen is the longest message kept of the error of a failed handshake.
const maxMessageLen = 1024

// boundedError keeps the error chain of err and has a message of its own.
type boundedError struct {
	msg string
	err error
}

func (e *boundedError) Error() string {
	return e.msg
}

func (e *boundedError) Unwrap() error {
	return e.err
}

// BoundMessage returns err with its message formatted once and cut to a bounded
// length. The error of a failed handshake can quote a certificate of the peer,
// and every caller that waits for the handshake formats it.
func BoundMessage(err error) error {
	msg := err.Error()
	if len(msg) > maxMessageLen {
		msg = strings.ToValidUTF8(msg[:maxMessageLen], "") + "..."
	}
	return &boundedError{msg: msg, err: err}
}
