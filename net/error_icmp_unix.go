//go:build aix || darwin || dragonfly || freebsd || js || linux || netbsd || openbsd || solaris
// +build aix darwin dragonfly freebsd js linux netbsd openbsd solaris

package net

import (
	"errors"
	"syscall"
)

// IsPeerUnreachableError reports whether a connected UDP operation failed because
// the system received an ICMP/ICMPv6 error for an earlier datagram.
func IsPeerUnreachableError(err error) bool {
	return errors.Is(err, syscall.ECONNREFUSED) ||
		errors.Is(err, syscall.EHOSTUNREACH) ||
		errors.Is(err, syscall.ENETUNREACH) ||
		errors.Is(err, syscall.EHOSTDOWN) ||
		errors.Is(err, syscall.ENOPROTOOPT) ||
		errors.Is(err, syscall.EPROTO) ||
		errors.Is(err, syscall.EACCES) ||
		isPlatformPeerUnreachableError(err)
}
