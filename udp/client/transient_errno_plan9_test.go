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
