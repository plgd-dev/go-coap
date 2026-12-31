package net

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"runtime"
	"time"

	"github.com/pion/dtls/v4/pkg/protocol/recordlayer"
	"github.com/plgd-dev/go-coap/v3/internal/requestnotsent"
	"github.com/plgd-dev/go-coap/v3/internal/writecontext"
)

var (
	ErrListenerIsClosed   = io.EOF
	ErrConnectionIsClosed = io.EOF
	ErrWriteInterrupted   = errors.New("only part data was written to socket")
	// ErrWriteShutdown is wrapped by the error of a write that is not sent
	// because a final write, see Conn.WriteFinalWithContext, shut down
	// writing on the connection.
	ErrWriteShutdown = errors.New("connection writing is shut down")
	// ErrWriteTimeout identifies expiration of the configured write timeout: the
	// server WriteTimeout, or the bound of a client Ping write.
	ErrWriteTimeout = writecontext.ErrWriteTimeout
	// ErrServerClosed is returned by Serve of a UDP, TCP or DTLS server that has
	// already served or was stopped: a server serves only once.
	ErrServerClosed = errors.New("coap: server closed")
	// ErrMaxConnectionsReached is reported by a UDP, TCP or DTLS server that
	// serves as many connections as its MaxConnections allows, when it refuses
	// a new connection or stops accepting them.
	ErrMaxConnectionsReached = errors.New("coap: maximum connections reached")
	// ErrMaxConnectionsPerHostReached is reported by a UDP, TCP or DTLS server
	// that refuses a new connection of a remote host, because it serves as many
	// connections of that host as its MaxConnectionsPerHost allows.
	ErrMaxConnectionsPerHostReached = errors.New("coap: maximum connections per host reached")
	// ErrMessageNotAcknowledged reports a Confirmable message that got neither
	// an ACK nor a Reset after its last retransmission (RFC 7252 Section 4.2).
	// It wraps context.DeadlineExceeded.
	ErrMessageNotAcknowledged = fmt.Errorf("confirmable message not acknowledged after the last retransmission: %w", context.DeadlineExceeded)
	// ErrMessageReset reports a Confirmable message that the peer rejected
	// with a Reset (RFC 7252 Section 4.2).
	ErrMessageReset = errors.New("message rejected by peer with Reset")
)

// IsLostDatagramError reports whether a datagram write failed in a way that
// CoAP over UDP or DTLS handles as a lost datagram (RFC 7252 §4.2): a
// transient local send error (IsTransientSendError), or a peer-unreachable
// error that the write retry did not clear (IsPeerUnreachableError), or a
// message size error of a message too small to cause it. The session stays
// usable; a confirmable message is retransmitted, and the exchange fails only
// after MAX_RETRANSMIT, as for a loss.
//
// A write that was not sent because its context ended (a canceled request, a
// closing session or an expired write timeout) is never a lost datagram, even
// when the error of a failed attempt is joined to it: the message must fail
// as not sent instead of being left to retransmission.
func IsLostDatagramError(err error) bool {
	if err == nil || isNotSentError(err) {
		return false
	}
	var pending *pendingSizeError
	return IsTransientSendError(err) || IsPeerUnreachableError(err) || errors.As(err, &pending)
}

// maxFittingMessageSize is the size up to which a message is taken to fit in a
// datagram, also with the overhead of DTLS: the upper bound that RFC 7252 §4.6
// recommends when nothing is known of the path. On a path with a smaller MTU the
// system fragments such a datagram, unless the application forbids it on the
// socket. Then the exchange fails after MAX_RETRANSMIT instead of at once.
const maxFittingMessageSize = 1152

// pendingSizeError is the message size error of a message that is small
// enough to be sent. One more ICMP "fragmentation needed" or "packet too big",
// which are not authenticated (RFC 8085 §5.2), has failed the write retry.
type pendingSizeError struct {
	err error
}

func (e *pendingSizeError) Error() string { return e.err.Error() }

func (e *pendingSizeError) Unwrap() error { return e.err }

// retriedDatagramWriteError returns err, the result of the retry of a datagram
// write, and marks a message size error that the size of the message, in bytes,
// does not explain.
func retriedDatagramWriteError(err error, size int) error {
	if size <= maxFittingMessageSize && IsMessageSizeError(err) {
		return &pendingSizeError{err: err}
	}
	return err
}

// IsDroppedResponseError reports whether a response write failed in a way
// that keeps the connection: a lost datagram (IsLostDatagramError) or a
// message size error, which for any but a small message (see
// IsLostDatagramError) means that the response itself is too large.
// Its peer retransmits the request and gets the cached response, which fails
// again, until the peer's retransmission limit ends the exchange (RFC 7252
// §4.2); closing the connection would also end its other exchanges. The same
// holds for a response larger than one DTLS record.
func IsDroppedResponseError(err error) bool {
	if err == nil || isNotSentError(err) {
		return false
	}
	return IsLostDatagramError(err) || isMessageTooLargeError(err)
}

// isMessageTooLargeError reports whether a datagram write failed because the
// message is too large: for a datagram (IsMessageSizeError), or for one DTLS
// record, which pion/dtls/v4 refuses before it sends anything.
func isMessageTooLargeError(err error) bool {
	return IsMessageSizeError(err) || errors.Is(err, recordlayer.ErrInvalidPacketLength)
}

// isNotSentError reports whether a write was not sent because its context
// ended. ErrWriteTimeout wraps context.DeadlineExceeded.
func isNotSentError(err error) bool {
	var notSent *requestnotsent.Error
	return errors.As(err, &notSent) || errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded)
}

// isRetriableDatagramWriteError reports whether a datagram write failed with
// an error that the system may have left pending on a connected socket for an
// earlier datagram: an ICMP error (IsPeerUnreachableError) or a message size
// error, which Linux reports for an ICMP "fragmentation needed" or "packet
// too big". The failed write sent nothing and consumed the pending error
// (Linux and the BSDs clear it), so a retry sends the datagram once; a
// datagram that is itself too large, or a peer without a route, fails the
// retry the same way and nothing is sent.
func isRetriableDatagramWriteError(err error) bool {
	return IsPeerUnreachableError(err) || IsMessageSizeError(err)
}

// isNotPollableError reports whether the Go runtime refused a read without a
// system call, because the last event of the socket was an error and nothing
// else. On Linux this happens to a connected UDP socket that gets an ICMP error
// while half of its send buffer is in use and no datagram waits to be read. The
// next event of the socket ends that state; on other systems nothing is bound to
// end it, so the error is not matched there. The runtime does not export the
// error (internal/poll.ErrNotPollable), so its text is compared.
func isNotPollableError(err error) bool {
	if err == nil || (runtime.GOOS != "linux" && runtime.GOOS != "android") {
		return false
	}
	for next := errors.Unwrap(err); next != nil; next = errors.Unwrap(err) {
		err = next
	}
	return err.Error() == "not pollable"
}

// notPollableRetryInterval is the pause between two reads of readDatagram.
const notPollableRetryInterval = 10 * time.Millisecond

// readDatagram calls read, and repeats it while the runtime refuses to read
// after an ICMP error (see isNotPollableError). A refused read returns at once,
// so it is repeated with a pause. A closed socket or an expired deadline gives
// another error, which ends the loop, as the end of ctx does.
func readDatagram(ctx context.Context, read func() error) error {
	for {
		err := read()
		if !isNotPollableError(err) {
			return err
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(notPollableRetryInterval):
		}
	}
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
