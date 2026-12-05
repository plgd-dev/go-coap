package net

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestIsPeerUnreachableError(t *testing.T) {
	for _, err := range []error{
		syscall.ECONNREFUSED,
		syscall.EHOSTUNREACH,
		syscall.ENETUNREACH,
		syscall.EHOSTDOWN,
		syscall.ENOPROTOOPT,
		syscall.EPROTO,
		syscall.EACCES,
		syscall.ENONET,
	} {
		require.True(t, IsPeerUnreachableError(fmt.Errorf("read failed: %w", err)), "%v", err)
	}
	require.False(t, IsPeerUnreachableError(nil))
	require.False(t, IsPeerUnreachableError(context.Canceled))
	require.False(t, IsPeerUnreachableError(syscall.ETIMEDOUT))
}

func TestUDPConnRetriesPeerUnreachableWriteError(t *testing.T) {
	conn := &UDPConn{}
	originalWriteTo := udpConnWriteTo
	defer func() {
		udpConnWriteTo = originalWriteTo
	}()
	writes := 0
	udpConnWriteTo = func(_ *UDPConn, _ *net.UDPAddr, _ *ControlMessage, buffer []byte) (int, error) {
		writes++
		if writes == 1 {
			return 0, syscall.ECONNREFUSED
		}
		return len(buffer), nil
	}

	err := conn.writeWithCfg([]byte("message"), UDPWriteCfg{
		Ctx:        context.Background(),
		RemoteAddr: &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 5683},
	})
	require.NoError(t, err)
	require.Equal(t, 2, writes)
}

type peerUnreachableWriteConn struct {
	writes int
}

func (c *peerUnreachableWriteConn) Read([]byte) (int, error)         { return 0, io.EOF }
func (c *peerUnreachableWriteConn) Close() error                     { return nil }
func (c *peerUnreachableWriteConn) LocalAddr() net.Addr              { return &net.UDPAddr{} }
func (c *peerUnreachableWriteConn) RemoteAddr() net.Addr             { return &net.UDPAddr{} }
func (c *peerUnreachableWriteConn) SetDeadline(time.Time) error      { return nil }
func (c *peerUnreachableWriteConn) SetReadDeadline(time.Time) error  { return nil }
func (c *peerUnreachableWriteConn) SetWriteDeadline(time.Time) error { return nil }

func (c *peerUnreachableWriteConn) Write(buffer []byte) (int, error) {
	c.writes++
	if c.writes == 1 {
		return 0, syscall.ECONNREFUSED
	}
	return len(buffer), nil
}

func TestDTLSConnRetriesPeerUnreachableWriteError(t *testing.T) {
	underlying := &peerUnreachableWriteConn{}
	conn := NewDTLSClientConn(underlying, nil)
	defer conn.Close()

	require.NoError(t, conn.WriteWithContext(context.Background(), []byte("message")))
	require.Equal(t, 2, underlying.writes)
}

func TestIsPeerUnreachableErrorDoesNotMatchWrappedUnrelatedError(t *testing.T) {
	err := fmt.Errorf("read failed: %w", errors.New("unrelated"))
	require.False(t, IsPeerUnreachableError(err))
}
