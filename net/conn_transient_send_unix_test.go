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

// A transient local send error drops one DTLS record, which DTLS tolerates
// as a lost record, so it must not close the DTLS client connection.
func TestDTLSClientTransientSendErrorKeepsConnection(t *testing.T) {
	for _, errno := range []syscall.Errno{syscall.ENOBUFS, syscall.ENOMEM} {
		t.Run(errno.Error(), func(t *testing.T) {
			raw, peer := net.Pipe()
			defer peer.Close()
			writeErr := os.NewSyscallError("sendmsg", errno)
			underlying := &partialDatagramDTLSConn{
				Conn: raw, writeErr: writeErr, noDatagram: true, datagrams: make(chan []byte, 2),
			}
			conn := NewDTLSClientConn(underlying, nil)
			defer conn.Close()

			require.ErrorIs(t, conn.WriteWithContext(context.Background(), []byte("frame")), errno)
			require.ErrorIs(t, conn.WriteWithContext(context.Background(), []byte("next")), errno)
			require.Equal(t, 2, underlying.writes)
			require.False(t, conn.closed.Load())
		})
	}
}
