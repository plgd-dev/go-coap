//go:build unix

package packetconn

import (
	"context"
	"net"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	piondtlsv4 "github.com/pion/dtls/v4"
	"github.com/pion/dtls/v4/pkg/protocol"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// failingConn fails its next writes with err, as a connected socket does for
// an error that is pending for an earlier datagram.
type failingConn struct {
	net.Conn
	err      error
	failures atomic.Int32
	writes   atomic.Int32
}

func (c *failingConn) Write(b []byte) (int, error) {
	c.writes.Add(1)
	if c.failures.Add(-1) >= 0 {
		return 0, c.err
	}
	return c.Conn.Write(b)
}

func writeError(errno syscall.Errno) error {
	return &net.OpError{Op: "write", Net: "udp", Err: errno}
}

// TestWriteToRepeatsWriteAfterPendingError checks that a write is repeated
// once after an error that the socket kept for an earlier datagram, and not
// after another one.
func TestWriteToRepeatsWriteAfterPendingError(t *testing.T) {
	tests := []struct {
		name       string
		err        error
		failures   int32
		wantWrites int32
		wantErr    bool
	}{
		{name: "no error", wantWrites: 1},
		{name: "connection refused", err: writeError(syscall.ECONNREFUSED), failures: 1, wantWrites: 2},
		{name: "host unreachable", err: writeError(syscall.EHOSTUNREACH), failures: 1, wantWrites: 2},
		{name: "message too long", err: writeError(syscall.EMSGSIZE), failures: 1, wantWrites: 2},
		{name: "persistent error", err: writeError(syscall.ECONNREFUSED), failures: 3, wantWrites: 2, wantErr: true},
		{name: "other error", err: writeError(syscall.EPERM), failures: 1, wantWrites: 1, wantErr: true},
		{name: "closed", err: net.ErrClosed, failures: 1, wantWrites: 1, wantErr: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			peer, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
			require.NoError(t, err)
			defer peer.Close()
			udpConn, err := net.Dial("udp4", peer.LocalAddr().String())
			require.NoError(t, err)
			conn := &failingConn{Conn: udpConn, err: tt.err}
			conn.failures.Store(tt.failures)
			p := FromConn(conn)
			defer p.Close()

			data := []byte("datagram")
			n, err := p.WriteTo(data, nil)
			require.Equal(t, tt.wantWrites, conn.writes.Load())
			if tt.wantErr {
				require.ErrorIs(t, err, tt.err)
				return
			}
			require.NoError(t, err)
			require.Len(t, data, n)
			require.NoError(t, peer.SetReadDeadline(time.Now().Add(5*time.Second)))
			buf := make([]byte, 64)
			n, _, err = peer.ReadFromUDP(buf)
			require.NoError(t, err)
			require.Equal(t, data, buf[:n])
		})
	}
}

// TestKeyUpdateAfterPendingWriteError checks that a DTLS 1.3 client
// acknowledges a key update and stays usable when the socket reports a pending
// error for the acknowledgment.
func TestKeyUpdateAfterPendingWriteError(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	psk := piondtlsv4.WithPSK(
		func() ([]piondtlsv4.PSK, error) {
			return []piondtlsv4.PSK{{Identity: []byte("client"), Key: []byte("0123456789abcdef")}}, nil
		},
		func([][]byte) (*piondtlsv4.PSK, error) {
			return &piondtlsv4.PSK{Identity: []byte("client"), Key: []byte("0123456789abcdef")}, nil
		},
	)
	version := piondtlsv4.WithMinVersion(protocol.Version1_3)
	l, err := piondtlsv4.ListenAddr("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)}, psk, version)
	require.NoError(t, err)
	defer l.Close()
	udpConn, err := net.Dial("udp4", l.Addr().String())
	require.NoError(t, err)
	socket := &failingConn{Conn: udpConn, err: writeError(syscall.ECONNREFUSED)}
	client, err := piondtlsv4.Client(FromConn(socket), udpConn.RemoteAddr(), psk, version)
	require.NoError(t, err)
	defer client.Close()

	clientDone := make(chan error, 1)
	go func() { clientDone <- client.HandshakeContext(ctx) }()
	accepted, err := l.Accept()
	require.NoError(t, err)
	defer accepted.Close()
	server, ok := accepted.(*piondtlsv4.Conn)
	require.True(t, ok)
	require.NoError(t, server.HandshakeContext(ctx))
	require.NoError(t, <-clientDone)

	// Both sides read, so that they handle the records of the key update.
	received := make(chan string, 1)
	go func() {
		buf := make([]byte, 64)
		n, errR := server.Read(buf)
		assert.NoError(t, errR)
		received <- string(buf[:n])
	}()
	go func() {
		_, _ = client.Read(make([]byte, 64))
	}()

	socket.failures.Store(1)
	updateCtx, cancelUpdate := context.WithTimeout(ctx, 5*time.Second)
	defer cancelUpdate()
	require.NoError(t, server.UpdateKeys(updateCtx, piondtlsv4.KeyUpdateOptions{}))
	require.Negative(t, socket.failures.Load(), "no write met the pending error")
	_, err = client.Write([]byte("ping"))
	require.NoError(t, err)
	require.Equal(t, "ping", <-received)
}
