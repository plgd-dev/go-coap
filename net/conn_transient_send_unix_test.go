//go:build aix || darwin || dragonfly || freebsd || js || linux || netbsd || openbsd || solaris

package net

import (
	"context"
	"net"
	"os"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	piondtls "github.com/pion/dtls/v3"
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

// failingPacketConn fails WriteTo with a transient send error while fail is
// set, as the socket would.
type failingPacketConn struct {
	net.PacketConn
	fail atomic.Bool
}

func (c *failingPacketConn) WriteTo(p []byte, addr net.Addr) (int, error) {
	if c.fail.Load() {
		return 0, &net.OpError{Op: "sendto", Net: udpNetwork, Addr: addr, Err: os.NewSyscallError("sendto", syscall.ENOBUFS)}
	}
	return c.PacketConn.WriteTo(p, addr)
}

// A transient send error of the socket below pion/dtls stays in the error
// chain of the DTLS write, so a DTLS client connection keeps working after it.
func TestDTLSClientTransientSendErrorThroughPionKeepsConnection(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	opts := []piondtls.Option{
		piondtls.WithPSK(func([]byte) ([]byte, error) { return []byte{0xAB, 0xC1, 0x23}, nil }),
		piondtls.WithPSKIdentityHint([]byte("server")),
		piondtls.WithCipherSuites(piondtls.TLS_PSK_WITH_AES_128_CCM_8),
	}
	serverOpts := make([]piondtls.ServerOption, 0, len(opts))
	clientOpts := make([]piondtls.ClientOption, 0, len(opts))
	for _, o := range opts {
		serverOpts = append(serverOpts, o)
		clientOpts = append(clientOpts, o)
	}
	serverPC, err := net.ListenPacket(udpNetwork, "127.0.0.1:0")
	require.NoError(t, err)
	defer serverPC.Close()
	clientRaw, err := net.ListenPacket(udpNetwork, "127.0.0.1:0")
	require.NoError(t, err)
	clientPC := &failingPacketConn{PacketConn: clientRaw}
	defer clientPC.Close()

	server, err := piondtls.ServerWithOptions(serverPC, clientRaw.LocalAddr(), serverOpts...)
	require.NoError(t, err)
	defer server.Close()
	client, err := piondtls.ClientWithOptions(clientPC, serverPC.LocalAddr(), clientOpts...)
	require.NoError(t, err)
	handshaken := make(chan error, 1)
	go func() { handshaken <- server.HandshakeContext(ctx) }()
	require.NoError(t, client.HandshakeContext(ctx))
	require.NoError(t, <-handshaken)

	conn := NewDTLSClientConn(client, nil)
	defer conn.Close()
	clientPC.fail.Store(true)
	err = conn.WriteWithContext(ctx, []byte("dropped"))
	require.ErrorIs(t, err, syscall.ENOBUFS)
	require.False(t, conn.closed.Load())

	clientPC.fail.Store(false)
	require.NoError(t, conn.WriteWithContext(ctx, []byte("sent")))
	buf := make([]byte, 64)
	require.NoError(t, server.SetReadDeadline(time.Now().Add(5*time.Second)))
	n, err := server.Read(buf)
	require.NoError(t, err)
	require.Equal(t, []byte("sent"), buf[:n])
}
