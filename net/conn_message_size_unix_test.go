//go:build aix || darwin || dragonfly || freebsd || js || linux || netbsd || openbsd || solaris

package net

import (
	"context"
	"net"
	"os"
	"syscall"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestDTLSClientMessageSizeErrorKeepsConnection(t *testing.T) {
	raw, peer := net.Pipe()
	defer peer.Close()
	writeErr := os.NewSyscallError("write", syscall.EMSGSIZE)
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
