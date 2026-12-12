package net

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"syscall"
	"testing"
	"time"

	piondtls "github.com/pion/dtls/v3"
	"github.com/plgd-dev/go-coap/v3/internal/requestnotsent"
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
	// failures is the number of leading writes that fail.
	failures int
	// pionErr makes failed writes look like pion/dtls: the payload length is
	// reported as written and the socket error is wrapped in a FatalError.
	pionErr bool
	// onWrite, if set, runs at each write, before its result.
	onWrite func()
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
	if c.onWrite != nil {
		c.onWrite()
	}
	if c.writes > c.failures {
		return len(buffer), nil
	}
	if !c.pionErr {
		return 0, syscall.ECONNREFUSED
	}
	return len(buffer), &piondtls.FatalError{Err: &net.OpError{
		Op:  opWrite,
		Net: udpNetwork,
		Err: os.NewSyscallError(opWrite, syscall.EHOSTUNREACH),
	}}
}

func TestDTLSConnRetriesPeerUnreachableWriteError(t *testing.T) {
	for _, pionErr := range []bool{false, true} {
		t.Run(fmt.Sprintf("pionErr=%v", pionErr), func(t *testing.T) {
			underlying := &peerUnreachableWriteConn{failures: 1, pionErr: pionErr}
			conn := NewDTLSClientConn(underlying, nil)
			defer conn.Close()

			require.NoError(t, conn.WriteWithContext(context.Background(), []byte("message")))
			require.Equal(t, 2, underlying.writes)
		})
	}
}

func TestDTLSClientConnStaysOpenAfterPeerUnreachableWriteError(t *testing.T) {
	underlying := &peerUnreachableWriteConn{failures: 2, pionErr: true}
	conn := NewDTLSClientConn(underlying, nil)
	defer conn.Close()

	err := conn.WriteWithContext(context.Background(), []byte("message"))
	require.True(t, IsPeerUnreachableError(err), "%v", err)
	require.Equal(t, 2, underlying.writes)
	require.False(t, conn.closed.Load())

	require.NoError(t, conn.WriteWithContext(context.Background(), []byte("message")))
	require.Equal(t, 3, underlying.writes)
}

func TestIsPeerUnreachableErrorDoesNotMatchWrappedUnrelatedError(t *testing.T) {
	err := fmt.Errorf("read failed: %w", errors.New("unrelated"))
	require.False(t, IsPeerUnreachableError(err))
}

// TestDTLSConnSkipsRetryWhenContextEnded checks that the write retry is
// skipped once the context of the write has ended, and that the write is
// then reported as not sent: a write that fails with a peer-unreachable error
// sends nothing, even when pion/dtls reports the payload length as written.
func TestDTLSConnSkipsRetryWhenContextEnded(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	underlying := &peerUnreachableWriteConn{failures: 1, pionErr: true, onWrite: cancel}
	conn := NewDTLSClientConn(underlying, nil)
	defer conn.Close()

	err := conn.WriteWithContext(ctx, []byte("message"))
	var notSent *requestnotsent.Error
	require.ErrorAs(t, err, &notSent)
	require.True(t, IsPeerUnreachableError(err), "%v", err)
	require.Equal(t, 1, underlying.writes)
	require.False(t, conn.closed.Load())
}

// TestUDPConnSkipsRetryWhenContextEnded checks the same for a UDP write.
func TestUDPConnSkipsRetryWhenContextEnded(t *testing.T) {
	conn, err := NewListenUDP(udpNetwork, "127.0.0.1:0")
	require.NoError(t, err)
	defer func() { require.NoError(t, conn.Close()) }()
	originalWriteTo := udpConnWriteTo
	defer func() {
		udpConnWriteTo = originalWriteTo
	}()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	writes := 0
	udpConnWriteTo = func(*UDPConn, *net.UDPAddr, *ControlMessage, []byte) (int, error) {
		writes++
		cancel()
		return 0, os.NewSyscallError("sendmsg", syscall.ECONNREFUSED)
	}

	err = conn.writeWithCfg([]byte("message"), UDPWriteCfg{
		Ctx:        ctx,
		RemoteAddr: &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 5683},
	})
	var notSent *requestnotsent.Error
	require.ErrorAs(t, err, &notSent)
	require.ErrorIs(t, err, context.Canceled)
	require.True(t, IsPeerUnreachableError(err), "%v", err)
	require.Equal(t, 1, writes)
}
