//go:build aix || darwin || dragonfly || freebsd || linux || netbsd || openbsd || solaris

package net

import (
	"fmt"
	"net"
	"os"
	"syscall"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestIsTransientSendError(t *testing.T) {
	require.False(t, IsTransientSendError(nil))
	require.False(t, IsTransientSendError(syscall.ECONNRESET))
	require.False(t, IsTransientSendError(syscall.EMSGSIZE))
	require.False(t, IsTransientSendError(net.ErrClosed))
	for _, errno := range []syscall.Errno{syscall.ENOBUFS, syscall.EAGAIN, syscall.EWOULDBLOCK, syscall.ENOMEM} {
		err := &net.OpError{
			Op:  "write",
			Net: udpNetwork,
			Err: os.NewSyscallError("sendmsg", errno),
		}
		require.True(t, IsTransientSendError(fmt.Errorf("cannot write request: %w", err)), errno.Error())
	}
}
