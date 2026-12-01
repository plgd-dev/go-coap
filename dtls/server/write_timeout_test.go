package server_test

import (
	"context"
	"fmt"
	"net"
	"os"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	piondtls "github.com/pion/dtls/v3"
	coapDTLS "github.com/plgd-dev/go-coap/v3/dtls"
	"github.com/plgd-dev/go-coap/v3/dtls/server"
	"github.com/plgd-dev/go-coap/v3/message"
	"github.com/plgd-dev/go-coap/v3/message/codes"
	"github.com/plgd-dev/go-coap/v3/message/pool"
	coapNet "github.com/plgd-dev/go-coap/v3/net"
	"github.com/plgd-dev/go-coap/v3/options"
	"github.com/plgd-dev/go-coap/v3/udp/client"
	"github.com/plgd-dev/go-coap/v3/udp/coder"
	"github.com/stretchr/testify/require"
)

type blockedPacketConn struct {
	net.PacketConn
	block   atomic.Bool
	started chan struct{}
	release chan struct{}
	once    sync.Once
}

func (c *blockedPacketConn) WriteTo(p []byte, addr net.Addr) (int, error) {
	if c.block.Load() {
		c.once.Do(func() { close(c.started) })
		<-c.release
	}
	return c.PacketConn.WriteTo(p, addr)
}

func (c *blockedPacketConn) SetWriteDeadline(time.Time) error { return nil }

type failSecondPacketConn struct {
	net.PacketConn
	enabled   atomic.Bool
	writes    atomic.Int32
	firstSent chan struct{}
}

func (c *failSecondPacketConn) WriteTo(p []byte, addr net.Addr) (int, error) {
	var write int32
	if c.enabled.Load() {
		write = c.writes.Add(1)
		if write == 2 {
			return 0, os.ErrDeadlineExceeded
		}
	}
	n, err := c.PacketConn.WriteTo(p, addr)
	if write == 1 && err == nil {
		close(c.firstSent)
	}
	return n, err
}

type splitDTLSConn struct {
	*piondtls.Conn
	closed chan struct{}
}

func (c *splitDTLSConn) Write(data []byte) (int, error) {
	mid := len(data) / 2
	if _, err := c.Conn.Write(data[:mid]); err != nil {
		return 0, err
	}
	if _, err := c.Conn.Write(data[mid:]); err != nil {
		return 0, err
	}
	return len(data), nil
}

func (c *splitDTLSConn) Close() error {
	defer close(c.closed)
	return c.Conn.Close()
}

type singleConnListener struct {
	conn      net.Conn
	once      sync.Once
	closeOnce sync.Once
	closed    chan struct{}
}

func (l *singleConnListener) AcceptWithContext(ctx context.Context) (net.Conn, error) {
	var conn net.Conn
	l.once.Do(func() { conn = l.conn })
	if conn != nil {
		return conn, nil
	}
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case <-l.closed:
		return nil, coapNet.ErrListenerIsClosed
	}
}

func (l *singleConnListener) Close() error {
	l.closeOnce.Do(func() { close(l.closed) })
	return nil
}

func TestDTLSCompletedTimeoutAfterDatagramClosesConnection(t *testing.T) {
	serverSocket, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	require.NoError(t, err)
	defer serverSocket.Close()
	clientSocket, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	require.NoError(t, err)
	defer clientSocket.Close()

	psk := piondtls.WithPSK(func([]byte) ([]byte, error) { return []byte{0xab, 0xc1, 0x23}, nil })
	identity := piondtls.WithPSKIdentityHint([]byte("identity"))
	cipher := piondtls.WithCipherSuites(piondtls.TLS_PSK_WITH_AES_128_CCM_8)
	serverConn, err := piondtls.ServerWithOptions(serverSocket, clientSocket.LocalAddr(), psk, identity, cipher)
	require.NoError(t, err)
	defer serverConn.Close()
	packet := &failSecondPacketConn{PacketConn: clientSocket, firstSent: make(chan struct{})}
	clientConn, err := piondtls.ClientWithOptions(packet, serverSocket.LocalAddr(), psk, identity, cipher)
	require.NoError(t, err)
	transport := &splitDTLSConn{Conn: clientConn, closed: make(chan struct{})}
	conn := coapNet.NewDTLSServerConn(transport, nil)
	defer conn.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	serverHandshake := make(chan error, 1)
	go func() { serverHandshake <- serverConn.HandshakeContext(ctx) }()
	require.NoError(t, clientConn.HandshakeContext(ctx))
	require.NoError(t, <-serverHandshake)
	packet.enabled.Store(true)

	err = conn.WriteWithContext(ctx, []byte("first and second"))
	require.ErrorIs(t, err, os.ErrDeadlineExceeded)
	select {
	case <-packet.firstSent:
	case <-ctx.Done():
		t.Fatal("first DTLS datagram was not sent")
	}
	require.GreaterOrEqual(t, packet.writes.Load(), int32(2))
	require.ErrorIs(t, conn.WriteWithContext(ctx, []byte("next")), coapNet.ErrConnectionIsClosed)
	select {
	case <-transport.closed:
	case <-ctx.Done():
		t.Fatal("DTLS connection did not close")
	}
}

func TestServerWriteTimeoutWhileDTLSTransportBlocked(t *testing.T) {
	serverSocket, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	require.NoError(t, err)
	defer serverSocket.Close()
	require.NoError(t, serverSocket.SetWriteBuffer(1024))
	clientSocket, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	require.NoError(t, err)
	defer clientSocket.Close()
	require.NoError(t, clientSocket.SetReadBuffer(1024))

	psk := piondtls.WithPSK(func([]byte) ([]byte, error) { return []byte{0xab, 0xc1, 0x23}, nil })
	identity := piondtls.WithPSKIdentityHint([]byte("identity"))
	cipher := piondtls.WithCipherSuites(piondtls.TLS_PSK_WITH_AES_128_CCM_8)
	packet := &blockedPacketConn{
		PacketConn: serverSocket,
		started:    make(chan struct{}),
		release:    make(chan struct{}),
	}
	serverConn, err := piondtls.ServerWithOptions(packet, clientSocket.LocalAddr(), psk, identity, cipher)
	require.NoError(t, err)
	clientConn, err := piondtls.ClientWithOptions(clientSocket, serverSocket.LocalAddr(), psk, identity, cipher)
	require.NoError(t, err)
	defer clientConn.Close()
	listener := &singleConnListener{conn: serverConn, closed: make(chan struct{})}
	connections := make(chan *client.Conn, 1)
	s := server.New(
		options.WithServerWriteTimeout(200*time.Millisecond),
		options.WithOnNewConn(func(cc *client.Conn) { connections <- cc }),
	)
	served := make(chan error, 1)
	go func() { served <- s.Serve(listener) }()
	var releaseOnce sync.Once
	release := func() { releaseOnce.Do(func() { close(packet.release) }) }
	defer func() {
		release()
		s.Stop()
		require.NoError(t, <-served)
	}()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	require.NoError(t, clientConn.HandshakeContext(ctx))
	var conn *client.Conn
	select {
	case conn = <-connections:
	case <-ctx.Done():
		t.Fatal("server handshake did not finish")
	}
	packet.block.Store(true)
	req := pool.NewMessage(context.Background())
	req.SetType(message.NonConfirmable)
	req.SetCode(codes.Content)
	req.SetMessageID(42)
	req.SetToken([]byte{1})
	done := make(chan error, 1)
	go func() { done <- conn.WriteMessage(req) }()
	select {
	case <-packet.started:
	case <-ctx.Done():
		t.Fatal("DTLS socket write did not start")
	}
	// A write waiting for the gate is bounded by the server write timeout.
	waiting := pool.NewMessage(context.Background())
	waiting.SetType(message.NonConfirmable)
	waiting.SetCode(codes.Content)
	waiting.SetMessageID(43)
	err = conn.WriteMessage(waiting)
	require.ErrorIs(t, err, coapNet.ErrWriteTimeout)
	require.ErrorIs(t, err, context.DeadlineExceeded)
	// The blocked transport write cannot be interrupted on the shared socket.
	select {
	case err = <-done:
		t.Fatalf("blocked DTLS write returned before the transport unblocked: %v", err)
	default:
	}
	packet.block.Store(false)
	release()
	select {
	case err = <-done:
		require.NoError(t, err)
	case <-ctx.Done():
		t.Fatal("blocked DTLS write did not finish")
	}
	// The completed write keeps the connection usable.
	next := pool.NewMessage(context.Background())
	next.SetType(message.NonConfirmable)
	next.SetCode(codes.Content)
	next.SetMessageID(44)
	next.SetToken([]byte{2})
	require.NoError(t, conn.WriteMessage(next))

	require.NoError(t, clientConn.SetReadDeadline(time.Now().Add(2*time.Second)))
	for _, token := range [][]byte{{1}, {2}} {
		buf := make([]byte, 1024)
		n, readErr := clientConn.Read(buf)
		require.NoError(t, readErr)
		received := pool.NewMessage(context.Background())
		_, readErr = received.UnmarshalWithDecoder(coder.DefaultCoder, buf[:n])
		require.NoError(t, readErr)
		require.Equal(t, token, []byte(received.Token()))
	}
}

func TestClientInterruptedWriteKeepsConnection(t *testing.T) {
	for _, timeout := range []bool{false, true} {
		t.Run(fmt.Sprintf("timeout=%t", timeout), func(t *testing.T) {
			testClientInterruptedWriteKeepsConnection(t, timeout)
		})
	}
}

func testClientInterruptedWriteKeepsConnection(t *testing.T, timeout bool) {
	t.Helper()
	serverSocket, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	require.NoError(t, err)
	defer serverSocket.Close()
	clientSocket, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	require.NoError(t, err)
	defer clientSocket.Close()

	psk := piondtls.WithPSK(func([]byte) ([]byte, error) { return []byte{0xab, 0xc1, 0x23}, nil })
	identity := piondtls.WithPSKIdentityHint([]byte("identity"))
	cipher := piondtls.WithCipherSuites(piondtls.TLS_PSK_WITH_AES_128_CCM_8)
	serverConn, err := piondtls.ServerWithOptions(serverSocket, clientSocket.LocalAddr(), psk, identity, cipher)
	require.NoError(t, err)
	defer serverConn.Close()
	packet := &blockedPacketConn{
		PacketConn: clientSocket,
		started:    make(chan struct{}),
		release:    make(chan struct{}),
	}
	var releaseOnce sync.Once
	release := func() { releaseOnce.Do(func() { close(packet.release) }) }
	defer release()
	clientConn, err := piondtls.ClientWithOptions(packet, serverSocket.LocalAddr(), psk, identity, cipher)
	require.NoError(t, err)
	cc := coapDTLS.Client(clientConn)
	defer func() {
		release()
		_ = cc.Close()
	}()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	require.NoError(t, serverConn.HandshakeContext(ctx))
	require.NoError(t, clientConn.HandshakeContext(ctx))
	packet.block.Store(true)
	var requestCtx context.Context
	var cancelRequest context.CancelFunc
	if timeout {
		requestCtx, cancelRequest = context.WithTimeout(context.Background(), 200*time.Millisecond)
	} else {
		requestCtx, cancelRequest = context.WithCancel(context.Background())
	}
	defer cancelRequest()
	req := pool.NewMessage(requestCtx)
	req.SetType(message.NonConfirmable)
	req.SetCode(codes.Content)
	req.SetMessageID(42)
	req.SetToken([]byte{1})
	result := make(chan error, 1)
	go func() { result <- cc.WriteMessage(req) }()
	select {
	case <-packet.started:
	case <-ctx.Done():
		t.Fatal("DTLS client write did not start")
	}
	if !timeout {
		cancelRequest()
	}
	waitCtx, cancelWait := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancelWait()
	waiting := pool.NewMessage(waitCtx)
	waiting.SetType(message.NonConfirmable)
	waiting.SetCode(codes.Content)
	waiting.SetMessageID(43)
	require.ErrorIs(t, cc.WriteMessage(waiting), context.DeadlineExceeded)
	<-requestCtx.Done()
	// The blocked transport write cannot be interrupted; the call waits for it.
	select {
	case err = <-result:
		t.Fatalf("interrupted write returned before the transport unblocked: %v", err)
	default:
	}

	packet.block.Store(false)
	release()
	select {
	case err = <-result:
		require.NoError(t, err)
	case <-ctx.Done():
		t.Fatal("DTLS client write did not finish")
	}
	next := pool.NewMessage(ctx)
	next.SetType(message.NonConfirmable)
	next.SetCode(codes.Content)
	next.SetMessageID(44)
	next.SetToken([]byte{2})
	require.NoError(t, cc.WriteMessage(next))

	require.NoError(t, serverConn.SetReadDeadline(time.Now().Add(time.Second)))
	for _, token := range [][]byte{{1}, {2}} {
		buf := make([]byte, 1024)
		n, readErr := serverConn.Read(buf)
		require.NoError(t, readErr)
		received := pool.NewMessage(context.Background())
		_, readErr = received.UnmarshalWithDecoder(coder.DefaultCoder, buf[:n])
		require.NoError(t, readErr)
		require.Equal(t, token, []byte(received.Token()))
	}
}
