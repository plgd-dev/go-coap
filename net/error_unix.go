//go:build aix || darwin || dragonfly || freebsd || js || linux || netbsd || openbsd || solaris
// +build aix darwin dragonfly freebsd js linux netbsd openbsd solaris

package net

import (
	"errors"
	"syscall"
)

// Check if error returned by operation on a socket failed because
// the other side has closed the connection.
func IsConnectionBrokenError(err error) bool {
	return errors.Is(err, syscall.EPIPE) ||
		errors.Is(err, syscall.ECONNRESET)
}

// IsMessageSizeError reports whether a socket operation failed because a datagram exceeded the buffer or network limit.
func IsMessageSizeError(err error) bool {
	return errors.Is(err, syscall.EMSGSIZE)
}

// IsTransientSendError reports whether a datagram write failed because of a
// transient local resource shortage (for example ENOBUFS returned by macOS
// when the interface queue is full). The datagram was not sent, which for UDP
// is equivalent to a lost datagram (RFC 7252 §4.2): the connection stays
// usable and CoAP retransmission recovers the exchange.
func IsTransientSendError(err error) bool {
	return errors.Is(err, syscall.ENOBUFS) ||
		errors.Is(err, syscall.EAGAIN) ||
		errors.Is(err, syscall.EWOULDBLOCK) ||
		errors.Is(err, syscall.ENOMEM)
}
