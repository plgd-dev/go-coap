//go:build plan9

package client

import "syscall"

// Plan 9 has no transient send errno; IsTransientSendError always reports
// false there, so the transient send error tests are skipped.
const (
	errTransientSend            = syscall.ErrorString("no buffer space available")
	errTransientSendIsTransient = false
)

// Plan 9 reports no ICMP errors; IsPeerUnreachableError always reports false
// there, so a peer-unreachable write error is not handled as a lost datagram.
const (
	errPeerUnreachable       = syscall.ErrorString("connection refused")
	errPeerUnreachableIsLost = false
)

// errMessageSize is the error of a datagram write that is too large, or that
// consumed an EMSGSIZE an ICMP error left pending; a response write that fails
// with it keeps the connection where IsMessageSizeError recognizes it.
const (
	errMessageSize          = syscall.ErrorString("message too long")
	errMessageSizeKeepsConn = false
)
