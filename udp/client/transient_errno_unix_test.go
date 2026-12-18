//go:build aix || darwin || dragonfly || freebsd || js || linux || netbsd || openbsd || solaris

package client

import "syscall"

// errTransientSend is the errno the local stack returns when a datagram is
// dropped because the interface queue or socket buffer is full.
const (
	errTransientSend            = syscall.ENOBUFS
	errTransientSendIsTransient = true
)

// errPeerUnreachable is the errno a connected socket returns for an ICMP port
// unreachable received for an earlier datagram; a write that the retry does
// not clear is handled as a lost datagram, as a transient send error is.
const (
	errPeerUnreachable       = syscall.ECONNREFUSED
	errPeerUnreachableIsLost = true
)

// errMessageSize is the error of a datagram write that is too large, or that
// consumed an EMSGSIZE an ICMP error left pending; a response write that fails
// with it keeps the connection where IsMessageSizeError recognizes it.
const (
	errMessageSize          = syscall.EMSGSIZE
	errMessageSizeKeepsConn = true
)
