//go:build !plan9

package net

import (
	"context"
	"errors"
	"io"
	"net"
	"os"
	"reflect"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	dtls "github.com/pion/dtls/v3"
	piondtlsv4 "github.com/pion/dtls/v4"
	dtlsv4net "github.com/pion/dtls/v4/pkg/net"
	"github.com/stretchr/testify/require"
)

const testTimeout = 5 * time.Second

// strictPacketConn fails the read of a datagram larger than the read buffer on
// every system, as Windows does.
type strictPacketConn struct {
	*net.UDPConn
	reads     atomic.Int32
	oversized atomic.Int32
}

func (c *strictPacketConn) ReadFrom(p []byte) (int, net.Addr, error) {
	c.reads.Add(1)
	buf := make([]byte, 1<<16)
	n, addr, err := c.UDPConn.ReadFrom(buf)
	if err != nil {
		return 0, nil, err
	}
	if n > len(p) {
		c.oversized.Add(1)
		return 0, nil, &net.OpError{Op: opRead, Net: udpNetwork, Source: c.LocalAddr(), Err: os.NewSyscallError("wsarecvfrom", messageSizeErrno())}
	}
	return copy(p, buf[:n]), addr, nil
}

func listenLoopback(t *testing.T) *net.UDPConn {
	t.Helper()
	conn, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	require.NoError(t, err)
	t.Cleanup(func() { _ = conn.Close() })
	return conn
}

func newStrictPacketListener(t *testing.T) (*dtlsPacketListener, *strictPacketConn) {
	t.Helper()
	conn := &strictPacketConn{UDPConn: listenLoopback(t)}
	l := &dtlsPacketListener{}
	l.serve(conn, nil)
	t.Cleanup(func() { _ = l.Close() })
	return l, conn
}

func testPSKOptions(extra ...dtls.Option) []dtls.Option {
	return append([]dtls.Option{
		dtls.WithPSK(func([]byte) ([]byte, error) { return []byte{1, 2, 3, 4}, nil }),
		dtls.WithPSKIdentityHint([]byte("test")),
		dtls.WithCipherSuites(dtls.TLS_PSK_WITH_AES_128_CCM_8),
	}, extra...)
}

func serverOptions(opts []dtls.Option) []dtls.ServerOption {
	res := make([]dtls.ServerOption, 0, len(opts))
	for _, o := range opts {
		res = append(res, o)
	}
	return res
}

func clientOptions(opts []dtls.Option) []dtls.ClientOption {
	res := make([]dtls.ClientOption, 0, len(opts))
	for _, o := range opts {
		res = append(res, o)
	}
	return res
}

// connectDTLS performs a handshake over conn and returns both ends.
func connectDTLS(t *testing.T, l net.Listener, conn net.PacketConn, opts []dtls.Option) (client, server *dtls.Conn) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), testTimeout)
	defer cancel()
	type result struct {
		conn *dtls.Conn
		err  error
	}
	accepted := make(chan result, 1)
	go func() {
		c, err := l.Accept()
		if err != nil {
			accepted <- result{err: err}
			return
		}
		s := c.(*dtls.Conn)
		accepted <- result{conn: s, err: s.HandshakeContext(ctx)}
	}()
	client, err := dtls.ClientWithOptions(conn, l.Addr(), clientOptions(opts)...)
	require.NoError(t, err)
	t.Cleanup(func() { _ = client.Close() })
	require.NoError(t, client.HandshakeContext(ctx))
	select {
	case r := <-accepted:
		require.NoError(t, r.err)
		t.Cleanup(func() { _ = r.conn.Close() })
		return client, r.conn
	case <-ctx.Done():
		require.FailNow(t, "connection was not accepted")
		return nil, nil
	}
}

func requireTransfer(t *testing.T, from, to net.Conn, data string) {
	t.Helper()
	_, err := from.Write([]byte(data))
	require.NoError(t, err)
	require.NoError(t, to.SetReadDeadline(time.Now().Add(testTimeout)))
	buf := make([]byte, 128)
	n, err := to.Read(buf)
	require.NoError(t, err)
	require.Equal(t, data, string(buf[:n]))
}

func sendDatagram(t *testing.T, from net.PacketConn, to net.Addr, size int) {
	t.Helper()
	// The first record is a handshake record, which may start a connection.
	datagram := make([]byte, size)
	copy(datagram, handshakeDatagram())
	_, err := from.WriteTo(datagram, to)
	require.NoError(t, err)
}

// handshakeDatagram returns a datagram with one handshake record.
func handshakeDatagram() []byte {
	return []byte{22, 0xfe, 0xfd, 0, 0, 0, 0, 0, 0, 0, 0, 0, 1, 1}
}

func TestDTLSPacketListenerSkipsOversizedDatagram(t *testing.T) {
	inner, conn := newStrictPacketListener(t)
	l, err := dtls.NewListenerWithOptions(inner, serverOptions(testPSKOptions())...)
	require.NoError(t, err)
	client, server := connectDTLS(t, l, listenLoopback(t), testPSKOptions())
	requireTransfer(t, client, server, "before")

	const count = 3
	for range count {
		sendDatagram(t, listenLoopback(t), l.Addr(), dtlsReadBufferSize+1)
	}
	require.Eventually(t, func() bool { return conn.oversized.Load() == count }, testTimeout, time.Millisecond)

	requireTransfer(t, client, server, "after")
	requireTransfer(t, server, client, "answer")
	client2, server2 := connectDTLS(t, l, listenLoopback(t), testPSKOptions())
	requireTransfer(t, client2, server2, "new")
}

func TestDTLSPacketListenerSocketErrorEndsAccept(t *testing.T) {
	inner, conn := newStrictPacketListener(t)
	l := &DTLSListener{listener: mustDTLSListener(t, inner), attemptErrors: true}
	require.NoError(t, conn.Close())
	<-inner.readDoneCh
	for range 3 {
		_, err := l.Accept()
		var acceptErr *DTLSAcceptError
		require.ErrorAs(t, err, &acceptErr, "a socket error must not be taken for one attempt")
		require.ErrorIs(t, err, net.ErrClosed)
		_, unwrapped := acceptErr.Unwrap().(*net.OpError) //nolint:errorlint // the listener must not wrap the error
		require.True(t, unwrapped)
	}
	require.LessOrEqual(t, conn.reads.Load(), int32(2), "the failed socket must not be read again")
}

func mustDTLSListener(t *testing.T, inner *dtlsPacketListener) net.Listener {
	t.Helper()
	l, err := dtls.NewListenerWithOptions(inner, serverOptions(testPSKOptions())...)
	require.NoError(t, err)
	return l
}

func TestDTLSPacketListenerCloseEndsAccept(t *testing.T) {
	inner, _ := newStrictPacketListener(t)
	l := &DTLSListener{listener: mustDTLSListener(t, inner), attemptErrors: true}
	accepted := make(chan error, 1)
	go func() {
		_, err := l.Accept()
		accepted <- err
	}()
	require.NoError(t, l.Close())
	require.ErrorIs(t, <-accepted, ErrListenerIsClosed)
	_, _, err := inner.Accept()
	require.Error(t, err)
	require.NoError(t, inner.Close())
}

func requireSocketClosed(t *testing.T, conn net.PacketConn) {
	t.Helper()
	_, err := conn.WriteTo([]byte{1}, conn.LocalAddr())
	require.ErrorIs(t, err, net.ErrClosed)
}

func TestDTLSPacketListenerClosesSocketWithLastConnection(t *testing.T) {
	l, conn := newStrictPacketListener(t)
	peer := listenLoopback(t)
	sendDatagram(t, peer, l.Addr(), 14)
	accepted, raddr, err := l.Accept()
	require.NoError(t, err)
	require.Equal(t, peer.LocalAddr().String(), raddr.String())
	// Another connection, which is not accepted.
	sendDatagram(t, listenLoopback(t), l.Addr(), 14)
	require.Eventually(t, func() bool { return len(l.acceptCh) == 1 }, testTimeout, time.Millisecond)

	require.NoError(t, l.Close())
	require.Empty(t, l.acceptCh)
	require.Equal(t, 1, l.open)

	// The accepted connection goes on, a new one does not start.
	sendDatagram(t, listenLoopback(t), l.Addr(), 14)
	buf := make([]byte, 128)
	for range 2 {
		n, addr, errR := accepted.ReadFrom(buf)
		require.NoError(t, errR)
		require.Equal(t, 14, n)
		require.Equal(t, raddr.String(), addr.String())
		_, errR = accepted.WriteTo(buf[:n], addr)
		require.NoError(t, errR)
		_, err = peer.WriteTo(handshakeDatagram(), l.Addr())
		require.NoError(t, err)
	}
	require.NoError(t, accepted.Close())
	require.NoError(t, accepted.Close())
	requireSocketClosed(t, conn)
	require.Empty(t, l.addrs)
	require.Zero(t, l.open)
}

func TestDTLSPacketListenerAdmission(t *testing.T) {
	l, _ := newStrictPacketListener(t)
	addr := func(port int) net.Addr { return &net.UDPAddr{IP: net.IPv4(192, 0, 2, 1), Port: port} }
	// An application data record and a datagram without a record.
	require.Nil(t, l.getConn(addr(1), []byte{23, 0xfe, 0xfd, 0, 0, 0, 0, 0, 0, 0, 0, 0, 1, 1}))
	require.Nil(t, l.getConn(addr(1), []byte{22}))
	require.Nil(t, l.getConn(addr(1), nil))
	first := l.getConn(addr(1), handshakeDatagram())
	require.NotNil(t, first)
	for i := 2; i <= dtlsAcceptBacklog; i++ {
		require.NotNil(t, l.getConn(addr(i), handshakeDatagram()))
	}
	require.Nil(t, l.getConn(addr(dtlsAcceptBacklog+1), handshakeDatagram()), "the accept queue is full")
	require.Same(t, first, l.getConn(addr(1), nil), "a known peer is not filtered")
}

func TestDTLSPacketConnDeadlinesAndClose(t *testing.T) {
	l, _ := newStrictPacketListener(t)
	peer := listenLoopback(t)
	sendDatagram(t, peer, l.Addr(), 14)
	c, raddr, err := l.Accept()
	require.NoError(t, err)
	require.Equal(t, l.Addr(), c.LocalAddr())

	_, _, err = c.ReadFrom(make([]byte, 13))
	require.ErrorIs(t, err, io.ErrShortBuffer)

	read := make(chan error, 1)
	startRead := func() {
		go func() {
			_, _, errR := c.ReadFrom(make([]byte, 128))
			read <- errR
		}()
	}
	startRead()
	require.NoError(t, c.SetReadDeadline(time.Now().Add(10*time.Millisecond)))
	require.ErrorIs(t, <-read, os.ErrDeadlineExceeded)
	_, err = c.WriteTo([]byte{1}, raddr)
	require.NoError(t, err, "a read deadline does not end writes")

	require.NoError(t, c.SetDeadline(time.Now().Add(-time.Second)))
	_, _, err = c.ReadFrom(make([]byte, 128))
	require.ErrorIs(t, err, os.ErrDeadlineExceeded)
	_, err = c.WriteTo([]byte{1}, raddr)
	require.ErrorIs(t, err, context.DeadlineExceeded)
	require.NoError(t, c.SetWriteDeadline(time.Time{}))
	_, err = c.WriteTo([]byte{1}, raddr)
	require.NoError(t, err)

	require.NoError(t, c.SetDeadline(time.Time{}))
	startRead()
	require.NoError(t, c.Close())
	require.ErrorIs(t, <-read, io.EOF)
	_, err = c.WriteTo([]byte{1}, raddr)
	require.ErrorIs(t, err, net.ErrClosed, "the listener keeps the socket open")
}

// movingPacketConn sends from another socket once it has moved.
type movingPacketConn struct {
	*net.UDPConn
	moved atomic.Pointer[net.UDPConn]
}

func (c *movingPacketConn) WriteTo(p []byte, addr net.Addr) (int, error) {
	if conn := c.moved.Load(); conn != nil {
		return conn.WriteTo(p, addr)
	}
	return c.UDPConn.WriteTo(p, addr)
}

func testConnectionIDRouting(t *testing.T, l net.Listener) {
	t.Helper()
	t.Cleanup(func() { _ = l.Close() })
	opts := testPSKOptions(dtls.WithConnectionIDGenerator(dtls.OnlySendCIDGenerator()))
	conn := &movingPacketConn{UDPConn: listenLoopback(t)}
	client, server := connectDTLS(t, l, conn, opts)
	requireTransfer(t, client, server, "before")
	require.Equal(t, conn.LocalAddr().String(), server.RemoteAddr().String())

	moved := listenLoopback(t)
	conn.moved.Store(moved)
	requireTransfer(t, client, server, "after")
	// pion/dtls updates the address only after it hands the data to Read.
	require.Eventually(t, func() bool {
		return server.RemoteAddr().String() == moved.LocalAddr().String()
	}, testTimeout, time.Millisecond)
	// The server answers to the new address, which frees the first one.
	_, err := server.Write([]byte("answer"))
	require.NoError(t, err)
	require.NoError(t, moved.SetReadDeadline(time.Now().Add(testTimeout)))
	n, _, err := moved.ReadFrom(make([]byte, 128))
	require.NoError(t, err)
	require.Positive(t, n)
	requireTransfer(t, client, server, "again")

	// Another client without a connection ID is routed by its address.
	client2, server2 := connectDTLS(t, l, listenLoopback(t), testPSKOptions())
	requireTransfer(t, client2, server2, "address")
	requireTransfer(t, client, server, "connection ID")
}

func TestListenDTLSRoutesConnectionID(t *testing.T) {
	laddr := &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)}
	t.Run("config", func(t *testing.T) {
		l, err := listenDTLS("udp4", laddr, &dtls.Config{ //nolint:staticcheck // the deprecated configuration is supported
			PSK:                   func([]byte) ([]byte, error) { return []byte{1, 2, 3, 4}, nil },
			PSKIdentityHint:       []byte("test"),
			CipherSuites:          []dtls.CipherSuiteID{dtls.TLS_PSK_WITH_AES_128_CCM_8},
			ConnectionIDGenerator: dtls.RandomCIDGenerator(8),
		})
		require.NoError(t, err)
		testConnectionIDRouting(t, l)
	})
	t.Run("options", func(t *testing.T) {
		l, err := listenDTLSWithOptions("udp4", laddr, serverOptions(testPSKOptions(dtls.WithConnectionIDGenerator(dtls.RandomCIDGenerator(8))))...)
		require.NoError(t, err)
		testConnectionIDRouting(t, l)
	})
}

func TestDTLSPacketListenerFreesMovedAddress(t *testing.T) {
	l := &dtlsPacketListener{}
	l.serve(listenLoopback(t), dtls.RandomCIDGenerator(8))
	defer l.Close()
	peer := listenLoopback(t)
	first := l.getConn(peer.LocalAddr(), handshakeDatagram())
	require.NotNil(t, first)
	l.mu.Lock()
	first.cid = "12345678"
	l.cids[first.cid] = first
	l.mu.Unlock()
	record := append([]byte{25, 0xfe, 0xfd, 0, 1, 0, 0, 0, 0, 0, 0}, "12345678\x00\x01x"...)
	other := listenLoopback(t).LocalAddr()
	require.Same(t, first, l.getConn(other, record))

	_, err := first.WriteTo([]byte{1}, peer.LocalAddr())
	require.NoError(t, err)
	require.Same(t, first, l.getConn(peer.LocalAddr(), handshakeDatagram()))
	// A write that fails does not free the address.
	_, err = first.WriteTo([]byte{1}, &net.UDPAddr{IP: net.IPv6loopback, Port: 5684})
	require.Error(t, err, "the socket is IPv4 only")
	require.NoError(t, first.SetWriteDeadline(time.Now().Add(-time.Second)))
	_, err = first.WriteTo([]byte{1}, other)
	require.ErrorIs(t, err, context.DeadlineExceeded)
	require.Same(t, first, l.getConn(peer.LocalAddr(), handshakeDatagram()))
	require.NoError(t, first.SetWriteDeadline(time.Time{}))

	_, err = first.WriteTo([]byte{1}, other)
	require.NoError(t, err)
	second := l.getConn(peer.LocalAddr(), handshakeDatagram())
	require.NotNil(t, second)
	require.NotSame(t, first, second)
	// Closing the first connection keeps the route of the second one.
	require.NoError(t, first.Close())
	require.Same(t, second, l.getConn(peer.LocalAddr(), nil))
	require.Nil(t, l.getConn(other, record))
}

// The listen config is a field that pion does not export: this fails when a new
// version of pion/dtls moves it.
func TestListenDTLSWithOptionsUsesListenConfig(t *testing.T) {
	var controlled atomic.Int32
	opts := append(serverOptions(testPSKOptions()), dtls.WithListenConfig(net.ListenConfig{
		Control: func(string, string, syscall.RawConn) error {
			controlled.Add(1)
			return nil
		},
	}))
	l, err := listenDTLSWithOptions("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)}, opts...)
	require.NoError(t, err)
	defer l.Close()
	require.EqualValues(t, 1, controlled.Load())
	_, _, ok := dtlsListenerConfig(l)
	require.True(t, ok, "the fields of the pion/dtls listener have changed")
	_, _, ok = dtlsListenerConfig(&failingDTLSListener{})
	require.False(t, ok)
}

func TestListenDTLSReportsErrors(t *testing.T) {
	used, ok := listenLoopback(t).LocalAddr().(*net.UDPAddr)
	require.True(t, ok)
	_, err := listenDTLS("udp4", used, nil)
	require.Error(t, err)
	_, err = listenDTLS("udp4", used, &dtls.Config{}) //nolint:staticcheck // the deprecated configuration is supported
	var opErr *net.OpError
	require.ErrorAs(t, err, &opErr)
	_, err = listenDTLSWithOptions("udp4", used, serverOptions(testPSKOptions())...)
	require.ErrorAs(t, err, &opErr)
	_, err = listenDTLSWithOptions("udp4", used, dtls.WithPSK(nil))
	require.Error(t, err)
	require.NotErrorAs(t, err, &opErr)
}

// TestDTLSPacketBufferIsBounded: datagrams that nobody reads do not take more
// and more memory, and there is room again once they are read.
func TestDTLSPacketBufferIsBounded(t *testing.T) {
	b := newDTLSPacketBuffer()
	datagram := make([]byte, 1000)
	fits := dtlsMaxQueuedSize / (len(datagram) + dtlsPacketOverhead)
	for range fits + 10 {
		b.push(datagram, nil)
	}
	require.Len(t, b.packets, fits)

	p := make([]byte, dtlsReadBufferSize)
	for range fits {
		n, _, err := b.readFrom(p)
		require.NoError(t, err)
		require.Equal(t, len(datagram), n)
	}
	require.Zero(t, b.size)
	b.push(datagram, nil)
	require.Len(t, b.packets, 1)
}

// TestNewDTLSListenerUsesOwnPacketListener: NewDTLSListener uses the packet
// listener with the bounded queues for both kinds of pion/dtls v3 configuration.
func TestNewDTLSListenerUsesOwnPacketListener(t *testing.T) {
	psk := func([]byte) ([]byte, error) { return []byte{1, 2, 3, 4}, nil }
	for name, listen := range map[string]func() (*DTLSListener, error){
		"config": func() (*DTLSListener, error) {
			return NewDTLSListener("udp4", "127.0.0.1:0", &dtls.Config{ //nolint:staticcheck // the deprecated configuration is supported
				PSK: psk, PSKIdentityHint: []byte("hint"),
				CipherSuites: []dtls.CipherSuiteID{dtls.TLS_PSK_WITH_AES_128_CCM_8},
			})
		},
		"options": func() (*DTLSListener, error) {
			return NewDTLSListener("udp4", "127.0.0.1:0", NewDTLSServerOptions(serverOptions(testPSKOptions())...))
		},
	} {
		t.Run(name, func(t *testing.T) {
			l, err := listen()
			require.NoError(t, err)
			defer l.Close()
			parent := reflect.ValueOf(l.listener).Elem().FieldByName("parent").Elem().Type()
			require.Equal(t, reflect.TypeFor[*dtlsPacketListener](), parent)
		})
	}
}

// TestDTLSv4ListenerQueueIsBounded: datagrams that nobody reads from a
// connection of a pion/dtls v4 listener are lost once its queue is full.
func TestDTLSv4ListenerQueueIsBounded(t *testing.T) {
	l, err := NewDTLSListener("udp4", "127.0.0.1:0", NewDTLSv4ServerOptions(
		piondtlsv4.WithPSK(nil, func([][]byte) (*piondtlsv4.PSK, error) { return nil, errors.New("unknown identity") }),
	))
	require.NoError(t, err)
	defer l.Close()
	// The queue is read below pion/dtls, which would take datagrams from it.
	parent, ok := unexportedField[dtlsv4net.PacketListener](reflect.ValueOf(l.listener).Elem(), "parent")
	require.True(t, ok)
	peer, err := net.Dial("udp4", l.Addr().String())
	require.NoError(t, err)
	defer peer.Close()

	// The header of an empty handshake record starts a connection.
	datagram := []byte{22, 0xfe, 0xfd, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0}
	_, err = peer.Write(datagram)
	require.NoError(t, err)
	conn, _, err := parent.Accept()
	require.NoError(t, err)
	defer conn.Close()
	p := make([]byte, 100)
	for range 4 * maxDTLSv4QueuedDatagrams {
		_, err = peer.Write(datagram)
		require.NoError(t, err)
		// Let the listener take it from the socket.
		time.Sleep(20 * time.Microsecond)
	}
	time.Sleep(50 * time.Millisecond)
	queued := 0
	for {
		require.NoError(t, conn.SetReadDeadline(time.Now().Add(100*time.Millisecond)))
		if _, _, err = conn.ReadFrom(p); err != nil {
			break
		}
		queued++
	}
	require.Equal(t, maxDTLSv4QueuedDatagrams, queued)
}
