//go:build windows
// +build windows

package net

import (
	"errors"

	"golang.org/x/sys/windows"
)

// IsPeerUnreachableError reports whether a UDP operation on a connected socket
// failed with an error that Windows reports for an ICMP/ICMPv6 error received
// for an earlier datagram (RFC 1122 §4.1.3.3). ICMP is not authenticated
// (RFC 8085 §5.2), so such an error does not end a session.
//
//   - WSAECONNRESET: port unreachable. The Go runtime disables
//     SIO_UDP_CONNRESET on its UDP sockets, so this rarely arrives; it is
//     accepted for sockets created otherwise.
//   - WSAENETRESET: time to live exceeded.
//   - WSAEHOSTUNREACH and WSAENETUNREACH: host or network unreachable. A write
//     can also fail with them when there is no route to the peer; see the Unix
//     variant for how such a write is handled.
//
// The errors come from golang.org/x/sys/windows: the syscall package's
// EHOSTUNREACH and ENETUNREACH on Windows are values invented by Go that no
// Winsock call returns.
func IsPeerUnreachableError(err error) bool {
	return errors.Is(err, windows.WSAECONNRESET) ||
		errors.Is(err, windows.WSAENETRESET) ||
		errors.Is(err, windows.WSAEHOSTUNREACH) ||
		errors.Is(err, windows.WSAENETUNREACH)
}
