//go:build windows

package net

import (
	"context"
	"fmt"
	"net"
	"os"
	"syscall"
	"testing"

	"github.com/stretchr/testify/require"
	"golang.org/x/sys/windows"
)

func TestIsMessageSizeError(t *testing.T) {
	require.False(t, IsMessageSizeError(nil))
	require.False(t, IsMessageSizeError(syscall.WSAECONNRESET))
	require.True(t, IsMessageSizeError(windows.WSAEMSGSIZE))
	err := &net.OpError{
		Op:  "read",
		Net: "udp",
		Err: os.NewSyscallError("wsarecvfrom", windows.WSAEMSGSIZE),
	}
	require.True(t, IsMessageSizeError(fmt.Errorf("cannot read from udp connection: %w", err)))
}

func TestIsTransientSendError(t *testing.T) {
	require.False(t, IsTransientSendError(nil))
	require.False(t, IsTransientSendError(syscall.WSAECONNRESET))
	require.False(t, IsTransientSendError(windows.WSAEMSGSIZE))
	require.False(t, IsTransientSendError(net.ErrClosed))
	for _, errno := range []syscall.Errno{windows.WSAENOBUFS, windows.WSAEWOULDBLOCK} {
		err := &net.OpError{
			Op:  "write",
			Net: udpNetwork,
			Err: os.NewSyscallError("wsasendto", errno),
		}
		require.True(t, IsTransientSendError(fmt.Errorf("cannot write request: %w", err)), errno.Error())
	}
}

func TestDTLSClientMessageSizeErrorKeepsConnection(t *testing.T) {
	raw, peer := net.Pipe()
	defer peer.Close()
	writeErr := os.NewSyscallError("write", windows.WSAEMSGSIZE)
	underlying := &partialDatagramDTLSConn{
		Conn: raw, writeErr: writeErr, noDatagram: true, datagrams: make(chan []byte, 2),
	}
	conn := NewDTLSClientConn(underlying, nil)
	defer conn.Close()

	require.ErrorIs(t, conn.WriteWithContext(context.Background(), []byte("frame")), writeErr)
	require.ErrorIs(t, conn.WriteWithContext(context.Background(), []byte("next")), writeErr)
	// Each write is retried once, as the error may be one that an ICMP
	// error left pending for an earlier datagram.
	require.Equal(t, 4, underlying.writes)
	require.Empty(t, underlying.datagrams)
}

// A transient local send error drops one DTLS record, which DTLS tolerates
// as a lost record, so it must not close the DTLS client connection.
func TestDTLSClientTransientSendErrorKeepsConnection(t *testing.T) {
	raw, peer := net.Pipe()
	defer peer.Close()
	writeErr := os.NewSyscallError("wsasendto", windows.WSAENOBUFS)
	underlying := &partialDatagramDTLSConn{
		Conn: raw, writeErr: writeErr, noDatagram: true, datagrams: make(chan []byte, 2),
	}
	conn := NewDTLSClientConn(underlying, nil)
	defer conn.Close()

	require.ErrorIs(t, conn.WriteWithContext(context.Background(), []byte("frame")), windows.WSAENOBUFS)
	require.ErrorIs(t, conn.WriteWithContext(context.Background(), []byte("next")), windows.WSAENOBUFS)
	require.Equal(t, 2, underlying.writes)
	require.False(t, conn.closed.Load())
}
