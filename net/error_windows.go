//go:build windows
// +build windows

package net

import (
	"errors"
	"syscall"

	"golang.org/x/sys/windows"
)

func IsConnectionBrokenError(err error) bool {
	return errors.Is(err, syscall.WSAECONNRESET) ||
		errors.Is(err, syscall.WSAECONNABORTED)
}

// IsMessageSizeError reports whether a socket operation failed because a datagram exceeded the buffer or network limit.
func IsMessageSizeError(err error) bool {
	return errors.Is(err, windows.WSAEMSGSIZE)
}

// IsTransientSendError reports whether a datagram write failed because of a
// transient local resource shortage. The datagram was not sent, which for UDP
// is equivalent to a lost datagram (RFC 7252 §4.2): the connection stays
// usable and CoAP retransmission recovers the exchange.
//
// WSAENOBUFS means that no buffer space was available for the datagram, and
// WSAEWOULDBLOCK that the send buffer of a non-blocking socket is full; neither
// changes the state of the socket. The Go runtime handles WSAEWOULDBLOCK
// itself, so it is accepted only as a safeguard. See the Unix variant for a
// shortage that persists and for the errors deliberately not included.
func IsTransientSendError(err error) bool {
	return errors.Is(err, windows.WSAENOBUFS) ||
		errors.Is(err, windows.WSAEWOULDBLOCK)
}
