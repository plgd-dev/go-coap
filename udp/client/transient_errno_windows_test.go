//go:build windows

package client

import "golang.org/x/sys/windows"

// errTransientSend is the errno WSASendTo returns when a datagram is dropped
// because no buffer space is available. syscall.ENOBUFS cannot be used on
// Windows: it is a Go-defined errno that Winsock never returns.
const (
	errTransientSend            = windows.WSAENOBUFS
	errTransientSendIsTransient = true
)

// errPeerUnreachable is the errno a connected socket returns for an ICMP port
// unreachable received for an earlier datagram; a write that the retry does
// not clear is handled as a lost datagram, as a transient send error is.
const (
	errPeerUnreachable       = windows.WSAECONNRESET
	errPeerUnreachableIsLost = true
)

// errMessageSize is the error of a datagram write that is too large, or that
// consumed an EMSGSIZE an ICMP error left pending; a response write that fails
// with it keeps the connection where IsMessageSizeError recognizes it.
const (
	errMessageSize          = windows.WSAEMSGSIZE
	errMessageSizeKeepsConn = true
)
