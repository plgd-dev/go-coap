package server_test

import (
	"context"
	"io"
	"net"
	"sync"
	"testing"
	"time"

	"github.com/plgd-dev/go-coap/v3/dtls/server"
	coapNet "github.com/plgd-dev/go-coap/v3/net"
	"github.com/plgd-dev/go-coap/v3/options"
	"github.com/plgd-dev/go-coap/v3/pkg/runner/periodic"
	"github.com/plgd-dev/go-coap/v3/udp/client"
	"github.com/stretchr/testify/require"
)

// queueListener accepts the queued connections, then blocks until it is closed
// or its context ends.
type queueListener struct {
	conns     chan net.Conn
	closeOnce sync.Once
	closed    chan struct{}
	// accepting, if set, gets a value each time the server asks for a
	// connection.
	accepting chan struct{}
}

func (l *queueListener) Close() error {
	l.closeOnce.Do(func() { close(l.closed) })
	return nil
}

func (l *queueListener) AcceptWithContext(ctx context.Context) (net.Conn, error) {
	if l.accepting != nil {
		select {
		case l.accepting <- struct{}{}:
		default:
		}
	}
	select {
	case c := <-l.conns:
		return c, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	case <-l.closed:
		return nil, coapNet.ErrListenerIsClosed
	}
}

// slowCloseConn reports fixed addresses. Its Close waits for release, so the
// server goroutine that serves it ends only when the test lets it.
type slowCloseConn struct {
	net.Conn
	local, remote net.Addr
	closing       chan struct{}
	closingOnce   sync.Once
	release       <-chan struct{}
}

func (c *slowCloseConn) LocalAddr() net.Addr  { return c.local }
func (c *slowCloseConn) RemoteAddr() net.Addr { return c.remote }

func (c *slowCloseConn) Close() error {
	c.closingOnce.Do(func() { close(c.closing) })
	<-c.release
	return c.Conn.Close()
}

func waitFor(t *testing.T, ch <-chan struct{}, msg string) {
	t.Helper()
	select {
	case <-ch:
	case <-time.After(5 * time.Second):
		t.Fatal(msg)
	}
}

// A peer reconnects from the same address while its previous session is still
// closing. When the previous session ends, the new one must stay monitored for
// inactivity and must be closed when the server stops.
func TestServerKeepsReconnectedConnectionAfterPreviousEnds(t *testing.T) {
	remote := &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 5684}
	l := &queueListener{conns: make(chan net.Conn, 2), closed: make(chan struct{}), accepting: make(chan struct{}, 1)}

	released := make(chan struct{})
	var releaseOnce sync.Once
	release := func() { releaseOnce.Do(func() { close(released) }) }
	t.Cleanup(release)
	noWait := make(chan struct{})
	close(noWait)

	const previousPort, reconnectedPort = 1, 2
	newConn := func(localPort int, release <-chan struct{}) (*slowCloseConn, net.Conn) {
		serverSide, peer := net.Pipe()
		t.Cleanup(func() { _ = peer.Close() })
		go func() { _, _ = io.Copy(io.Discard, peer) }()
		return &slowCloseConn{
			Conn:    serverSide,
			local:   &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: localPort},
			remote:  remote,
			closing: make(chan struct{}),
			release: release,
		}, peer
	}
	previous, previousPeer := newConn(previousPort, released)
	reconnected, _ := newConn(reconnectedPort, noWait)

	inactive := map[int]chan struct{}{
		previousPort:    make(chan struct{}, 1),
		reconnectedPort: make(chan struct{}, 1),
	}
	closed := map[int]chan struct{}{
		previousPort:    make(chan struct{}),
		reconnectedPort: make(chan struct{}),
	}
	// port runs on server goroutines, where the test must not stop. Every
	// connection here has a *net.UDPAddr local address.
	port := func(cc *client.Conn) int {
		if addr, ok := cc.LocalAddr().(*net.UDPAddr); ok {
			return addr.Port
		}
		t.Errorf("unexpected local address %v", cc.LocalAddr())
		return 0
	}
	stop := make(chan struct{})
	defer close(stop)
	s := server.New(
		// With both sessions served the server is full, so it asks for the
		// next connection only after the previous session has been served
		// to the end, including no longer being tracked.
		options.WithMaxConnections(2),
		options.WithPeriodicRunner(periodic.New(stop, 10*time.Millisecond)),
		options.WithInactivityMonitor(20*time.Millisecond, func(cc *client.Conn) {
			select {
			case inactive[port(cc)] <- struct{}{}:
			default:
			}
		}),
		options.WithOnNewConn(func(cc *client.Conn) {
			if ch, ok := closed[port(cc)]; ok {
				cc.AddOnClose(func() { close(ch) })
			}
		}),
	)
	t.Cleanup(s.Stop)
	served := make(chan error, 1)
	go func() { served <- s.Serve(l) }()

	l.conns <- previous
	waitFor(t, inactive[previousPort], "previous session is not monitored")
	// The peer goes away; the server starts closing the previous session and
	// holds in its Close.
	_ = previousPeer.Close()
	waitFor(t, previous.closing, "previous session is not closing")

	// The peer reconnects from the same address.
	l.conns <- reconnected
	waitFor(t, inactive[reconnectedPort], "reconnected session is not monitored")
	// The server is full now: drop the requests for a connection made so far.
	select {
	case <-l.accepting:
	default:
	}

	// The previous session ends and stops being tracked.
	release()
	waitFor(t, closed[previousPort], "previous session did not end")
	// The server asks for a connection again only once the previous session
	// is served to the end. Then look for a check that came after that.
	waitFor(t, l.accepting, "server did not finish serving the previous session")
	select {
	case <-inactive[reconnectedPort]:
	default:
	}
	// A check that had already started may still report; a connection
	// checks one at a time, so the second check started after that point.
	for range 2 {
		waitFor(t, inactive[reconnectedPort], "reconnected session is no longer monitored after the previous one ended")
	}

	s.Stop()
	select {
	case err := <-served:
		require.NoError(t, err)
	case <-time.After(5 * time.Second):
		t.Fatal("Serve did not return after Stop")
	}
	waitFor(t, closed[reconnectedPort], "reconnected session was not closed by Stop")
}
