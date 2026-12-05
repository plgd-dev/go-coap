//go:build windows
// +build windows

package net

import (
	"errors"
	"syscall"
)

// IsPeerUnreachableError reports whether a connected UDP operation failed because
// the system received an ICMP/ICMPv6 error for an earlier datagram.
func IsPeerUnreachableError(err error) bool {
	return errors.Is(err, syscall.WSAECONNRESET) ||
		errors.Is(err, syscall.WSAENOPROTOOPT) ||
		errors.Is(err, syscall.WSAEACCES)
}
