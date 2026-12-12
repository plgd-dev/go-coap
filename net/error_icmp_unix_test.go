//go:build aix || darwin || dragonfly || freebsd || js || linux || netbsd || openbsd || solaris

package net

import "syscall"

func peerUnreachableErrnos() []syscall.Errno {
	return []syscall.Errno{
		syscall.ECONNREFUSED,
		syscall.EHOSTUNREACH,
		syscall.ENETUNREACH,
		syscall.EHOSTDOWN,
		syscall.ENOPROTOOPT,
		syscall.EPROTO,
		syscall.EACCES,
	}
}

func notPeerUnreachableErrnos() []syscall.Errno {
	return []syscall.Errno{
		syscall.ECONNRESET,
		syscall.EMSGSIZE,
		syscall.ENOBUFS,
		syscall.ENETDOWN,
		syscall.EADDRNOTAVAIL,
		syscall.ETIMEDOUT,
		syscall.EPERM,
	}
}

func messageSizeErrno() syscall.Errno {
	return syscall.EMSGSIZE
}
