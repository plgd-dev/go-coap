//go:build windows

package net

import (
	"syscall"

	"golang.org/x/sys/windows"
)

func peerUnreachableErrnos() []syscall.Errno {
	return []syscall.Errno{
		windows.WSAECONNRESET,
		windows.WSAENETRESET,
		windows.WSAEHOSTUNREACH,
		windows.WSAENETUNREACH,
	}
}

func notPeerUnreachableErrnos() []syscall.Errno {
	return []syscall.Errno{
		// Not ICMP errors: an invalid socket option and a denied access.
		windows.WSAENOPROTOOPT,
		windows.WSAEACCES,
		windows.WSAEMSGSIZE,
		windows.WSAENOBUFS,
		// Values invented by Go that no Winsock call returns.
		syscall.EHOSTUNREACH,
		syscall.ENETUNREACH,
		syscall.ECONNREFUSED,
	}
}

func messageSizeErrno() syscall.Errno {
	return windows.WSAEMSGSIZE
}
