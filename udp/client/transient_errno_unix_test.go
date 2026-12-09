//go:build aix || darwin || dragonfly || freebsd || js || linux || netbsd || openbsd || solaris

package client

import "syscall"

// errTransientSend is the errno the local stack returns when a datagram is
// dropped because the interface queue or socket buffer is full.
const (
	errTransientSend            = syscall.ENOBUFS
	errTransientSendIsTransient = true
)
