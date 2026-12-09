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
