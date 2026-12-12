package net

import (
	"context"
	"errors"
	"io"
	"net"

	"github.com/plgd-dev/go-coap/v3/internal/writecontext"
)

var (
	ErrListenerIsClosed   = io.EOF
	ErrConnectionIsClosed = io.EOF
	ErrWriteInterrupted   = errors.New("only part data was written to socket")
	// ErrWriteTimeout identifies expiration of the configured server write timeout.
	ErrWriteTimeout = writecontext.ErrWriteTimeout
	// ErrServerClosed is returned by Serve of a UDP, TCP or DTLS server that has
	// already served or was stopped: a server serves only once.
	ErrServerClosed = errors.New("coap: server closed")
	// ErrMaxConnectionsReached is reported by a UDP, TCP or DTLS server that
	// serves as many connections as its MaxConnections allows, when it refuses
	// a new connection or stops accepting them.
	ErrMaxConnectionsReached = errors.New("coap: maximum connections reached")
)

// IsLostDatagramError reports whether a datagram write failed in a way that
// CoAP over UDP or DTLS handles as a lost datagram (RFC 7252 §4.2): a
// transient local send error (IsTransientSendError) or a peer-unreachable
// error that the write retry did not clear (IsPeerUnreachableError). The
// session stays usable; a confirmable message is retransmitted, and the
// exchange fails only after MAX_RETRANSMIT, as for a loss.
func IsLostDatagramError(err error) bool {
	return IsTransientSendError(err) || IsPeerUnreachableError(err)
}

func IsCancelOrCloseError(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, context.Canceled) || errors.Is(err, io.EOF) || errors.Is(err, net.ErrClosed) {
		// this error was produced by cancellation context or closing connection.
		return true
	}
	return false
}
