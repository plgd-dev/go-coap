package handshake

import (
	"strconv"
	"strings"
	"unicode/utf8"
)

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

// BoundMessage returns err with a message of bounded length on one line. The
// error of a failed handshake can quote a certificate of the peer, and with it
// any character, also one that starts a new line in a log. A message with such
// characters is escaped as by strconv.QuoteToGraphic. The message is formatted
// once, as every caller that waits for the handshake formats it. An error whose
// message needs no change is returned as it is.
func BoundMessage(err error) error {
	original := err.Error()
	msg := original
	if !isGraphic(msg) {
		msg = strconv.QuoteToGraphic(msg)
		msg = msg[1 : len(msg)-1]
	}
	if len(msg) > maxMessageLen {
		msg = strings.ToValidUTF8(msg[:maxMessageLen], "") + "..."
	}
	if msg == original {
		return err
	}
	return &boundedError{msg: msg, err: err}
}

// isGraphic reports whether s is valid UTF-8 and has only characters that are
// visible or spaces.
func isGraphic(s string) bool {
	return utf8.ValidString(s) && !strings.ContainsFunc(s, func(r rune) bool { return !strconv.IsGraphic(r) })
}
