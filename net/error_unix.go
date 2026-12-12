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
// transient local resource shortage. The datagram was not sent, which for UDP
// is equivalent to a lost datagram (RFC 7252 §4.2): the connection stays
// usable and CoAP retransmission recovers the exchange.
//
// Each errno it accepts means that the kernel did not queue this datagram,
// and none of them changes the state of the socket:
//   - ENOBUFS: the interface queue or the socket send buffer is full, as macOS
//     and the BSDs report when a burst outpaces the interface;
//   - ENOMEM: the kernel could not allocate the buffer for the datagram, as
//     Linux can report under memory pressure;
//   - EAGAIN and EWOULDBLOCK: the send buffer is full. The Go runtime waits
//     for a non-blocking socket to become writable, so these reach the caller
//     only from a socket used outside the runtime poller; they are accepted
//     only as a safeguard.
//
// If the shortage persists, every write fails the same way, and the exchange
// ends by its retransmission limit (RFC 7252 §4.2) as for any lost datagram;
// closing the connection would not free the resource either.
//
// Errors that report the path to the peer as unreachable, such as ENETUNREACH
// or EHOSTUNREACH, are not a local resource shortage and are not included
// here; IsPeerUnreachableError classifies them, and IsLostDatagramError
// accepts both. ENETDOWN and EADDRNOTAVAIL, after an interface went down or an
// address changed, are in neither, so such a write error still closes the
// connection.
func IsTransientSendError(err error) bool {
	return errors.Is(err, syscall.ENOBUFS) ||
		errors.Is(err, syscall.EAGAIN) ||
		errors.Is(err, syscall.EWOULDBLOCK) ||
		errors.Is(err, syscall.ENOMEM)
}
