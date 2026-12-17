package handshake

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
