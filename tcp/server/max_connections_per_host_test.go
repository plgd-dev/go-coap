package server_test

import (
	"context"
	"errors"
	"io"
	"net"
	"sync"
	"testing"
	"time"

	"github.com/plgd-dev/go-coap/v3/options"
	"github.com/plgd-dev/go-coap/v3/tcp/client"
	"github.com/plgd-dev/go-coap/v3/tcp/server"
	"github.com/stretchr/testify/require"
)

const (
	hostA = "192.0.2.1"
	hostB = "192.0.2.2"
)

// perHostServer is a running server whose listener accepts the connections the
// test queues, from the remote addresses the test chooses.
type perHostServer struct {
	listener *queueListener
	// served gets the remote address of each connection the server serves.
	served chan string
	// refused gets the refusals the server reports.
	refused chan error
}

func newPerHostServer(t *testing.T, opts ...server.Option) *perHostServer {
	t.Helper()
	s := &perHostServer{
		listener: &queueListener{conns: make(chan net.Conn, 16), closed: make(chan struct{}), accepting: make(chan struct{}, 1)},
		served:   make(chan string, 16),
		refused:  make(chan error, 16),
	}
	srv := server.New(append([]server.Option{
		options.WithOnNewConn(func(cc *client.Conn) { s.served <- cc.RemoteAddr().String() }),
		options.WithErrors(func(err error) {
			if errors.Is(err, server.ErrMaxConnectionsPerHostReached) {
				s.refused <- err
			}
		}),
	}, opts...)...)
	served := make(chan error, 1)
	go func() { served <- srv.Serve(s.listener) }()
	t.Cleanup(func() {
		srv.Stop()
		require.NoError(t, <-served)
	})
	return s
}

// hostPeer is the client side of a connection.
type hostPeer struct {
	net.Conn
	addr string
	// closed is closed once either side has closed the connection.
	closed chan struct{}
}

// newHostPeer returns the client side of a connection from host and port, and
// its server side.
func newHostPeer(t *testing.T, host string, port int) (*hostPeer, *sameRemoteAddrConn) {
	t.Helper()
	remote := &net.TCPAddr{IP: net.ParseIP(host), Port: port}
	serverSide, clientSide := net.Pipe()
	t.Cleanup(func() { _ = clientSide.Close() })
	p := &hostPeer{Conn: clientSide, addr: remote.String(), closed: make(chan struct{})}
	go func() {
		// Drain what the server writes, such as its CSM.
		_, _ = io.Copy(io.Discard, clientSide)
		close(p.closed)
	}()
	return p, &sameRemoteAddrConn{Conn: serverSide, remote: remote}
}

func (s *perHostServer) connect(t *testing.T, host string, port int) *hostPeer {
	t.Helper()
	p, conn := newHostPeer(t, host, port)
	s.listener.conns <- conn
	return p
}

func (s *perHostServer) requireServed(t *testing.T, p *hostPeer) {
	t.Helper()
	select {
	case addr := <-s.served:
		require.Equal(t, p.addr, addr)
	case <-p.closed:
		t.Fatalf("the connection from %v was refused", p.addr)
	case <-time.After(5 * time.Second):
		t.Fatalf("the connection from %v was not served", p.addr)
	}
}

func (s *perHostServer) requireRefused(t *testing.T, p *hostPeer) {
	t.Helper()
	select {
	case addr := <-s.served:
		t.Fatalf("the connection from %v was served", addr)
	case <-p.closed:
	case <-time.After(5 * time.Second):
		t.Fatalf("the connection from %v was not closed", p.addr)
	}
}

// requireHostAServedAgain connects from host A until the server serves it, which
// it does once it has noticed that a slot was freed.
func (s *perHostServer) requireHostAServedAgain(t *testing.T) {
	t.Helper()
	require.Eventually(t, func() bool {
		p := s.connect(t, hostA, 100)
		select {
		case <-s.served:
			return true
		case <-p.closed:
			return false
		}
	}, 10*time.Second, 10*time.Millisecond)
}

// A host at its limit gets no further connection, whatever port it uses, while
// other hosts are served, until one of its connections closes.
func TestServerMaxConnectionsPerHost(t *testing.T) {
	s := newPerHostServer(t, options.WithMaxConnectionsPerHost(2))
	first := s.connect(t, hostA, 1)
	s.requireServed(t, first)
	s.requireServed(t, s.connect(t, hostA, 2))

	s.requireRefused(t, s.connect(t, hostA, 3))
	s.requireRefused(t, s.connect(t, hostA, 4))
	require.Len(t, s.refused, 1, "refusals are reported at most once a minute")
	require.ErrorContains(t, <-s.refused, hostA)

	// Another host has a limit of its own.
	s.requireServed(t, s.connect(t, hostB, 1))
	s.requireServed(t, s.connect(t, hostB, 2))
	s.requireRefused(t, s.connect(t, hostB, 3))

	// A closed connection frees its slot once the server has noticed it.
	require.NoError(t, first.Close())
	s.requireHostAServedAgain(t)
	s.requireRefused(t, s.connect(t, hostA, 5))
}

// With a prefix length, an IPv6 host cannot get around its limit with another
// address of its network.
func TestServerMaxConnectionsPerHostIPv6PrefixLength(t *testing.T) {
	s := newPerHostServer(t, options.WithMaxConnectionsPerHost(1), options.WithHostIPv6PrefixLength(64))
	s.requireServed(t, s.connect(t, "2001:db8:0:1::1", 1))
	s.requireRefused(t, s.connect(t, "2001:db8:0:1::2", 1))
	s.requireServed(t, s.connect(t, "2001:db8:0:2::1", 1))
}

// Without the option a host is only bound by the server-wide limit.
func TestServerMaxConnectionsPerHostIsOffByDefault(t *testing.T) {
	const conns = 64
	s := newPerHostServer(t)
	for i := range conns {
		s.requireServed(t, s.connect(t, hostA, i+1))
	}
	require.Empty(t, s.refused)
}

// handshakeConn is a connection whose handshake completes when the test closes
// finish.
type handshakeConn struct {
	*sameRemoteAddrConn
	once    sync.Once
	started chan struct{}
	finish  chan struct{}
}

func (c *handshakeConn) HandshakeContext(ctx context.Context) error {
	c.once.Do(func() { close(c.started) })
	select {
	case <-c.finish:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (s *perHostServer) connectHandshaking(t *testing.T, host string, port int) (*hostPeer, *handshakeConn) {
	t.Helper()
	p, conn := newHostPeer(t, host, port)
	h := &handshakeConn{sameRemoteAddrConn: conn, started: make(chan struct{}), finish: make(chan struct{})}
	s.listener.conns <- h
	return p, h
}

// A connection with a handshake takes the slot of its host once the handshake
// has completed, and a host at its limit gets no handshake.
func TestServerMaxConnectionsPerHostCountsHandshakedConnections(t *testing.T) {
	s := newPerHostServer(t, options.WithMaxConnectionsPerHost(1))

	// A handshake in progress does not keep the host from being served.
	slowPeer, slow := s.connectHandshaking(t, hostA, 1)
	waitFor(t, slow.started, "the handshake did not start")
	firstPeer, first := s.connectHandshaking(t, hostA, 2)
	close(first.finish)
	s.requireServed(t, firstPeer)

	refusedPeer, refused := s.connectHandshaking(t, hostA, 3)
	s.requireRefused(t, refusedPeer)
	select {
	case <-refused.started:
		t.Fatal("the handshake of a host at its limit started")
	default:
	}

	// Its slot was taken while it was handshaking.
	close(slow.finish)
	s.requireRefused(t, slowPeer)

	otherPeer, other := s.connectHandshaking(t, hostB, 1)
	close(other.finish)
	s.requireServed(t, otherPeer)
}

// A connection of a host at its limit is refused at once also if the server
// became full while it was waiting for that connection.
func TestServerMaxConnectionsPerHostRefusesWhileServerIsFull(t *testing.T) {
	s := newPerHostServer(t, options.WithMaxConnections(2), options.WithMaxConnectionsPerHost(1))
	const notAccepting = "the server does not accept connections"
	waitFor(t, s.listener.accepting, notAccepting)
	s.requireServed(t, s.connect(t, hostA, 1))
	waitFor(t, s.listener.accepting, notAccepting)
	otherPeer, other := s.connectHandshaking(t, hostB, 1)
	waitFor(t, other.started, "the handshake did not start")
	waitFor(t, s.listener.accepting, notAccepting)

	// The other host takes the last slot of the server, which is accepting.
	close(other.finish)
	s.requireServed(t, otherPeer)
	s.requireRefused(t, s.connect(t, hostA, 2))
}

// A connection that the server-wide limit refuses after its handshake takes no
// slot of its host.
func TestServerMaxConnectionsPerHostFreesSlotWhenServerIsFull(t *testing.T) {
	s := newPerHostServer(t, options.WithMaxConnections(1), options.WithMaxConnectionsPerHost(1))

	slowPeer, slow := s.connectHandshaking(t, hostA, 1)
	waitFor(t, slow.started, "the handshake did not start")
	other := s.connect(t, hostB, 1)
	s.requireServed(t, other)

	// The other host took the only slot of the server during the handshake.
	close(slow.finish)
	s.requireRefused(t, slowPeer)
	require.Empty(t, s.refused, "refused by the limit per host")

	require.NoError(t, other.Close())
	s.requireHostAServedAgain(t)
}
