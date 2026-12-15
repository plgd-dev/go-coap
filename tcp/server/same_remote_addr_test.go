package server_test

import (
	"context"
	"io"
	"net"
	"sync"
	"testing"
	"time"

	coapNet "github.com/plgd-dev/go-coap/v3/net"
	"github.com/plgd-dev/go-coap/v3/options"
	"github.com/plgd-dev/go-coap/v3/pkg/runner/periodic"
	"github.com/plgd-dev/go-coap/v3/tcp/client"
	"github.com/plgd-dev/go-coap/v3/tcp/server"
	"github.com/stretchr/testify/require"
)

// sameRemoteAddrConn reports a fixed remote address.
type sameRemoteAddrConn struct {
	net.Conn
	remote net.Addr
}

func (c *sameRemoteAddrConn) RemoteAddr() net.Addr { return c.remote }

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

// Connections that share a remote address are all monitored and all closed
// when the server stops.
func TestServerTracksConnectionsWithSameRemoteAddress(t *testing.T) {
	const numConns = 2
	remote := &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 5683}
	l := &queueListener{conns: make(chan net.Conn, numConns), closed: make(chan struct{})}
	peers := make([]net.Conn, 0, numConns)
	for range numConns {
		serverSide, peer := net.Pipe()
		peers = append(peers, peer)
		// Drain what the server writes, such as its CSM.
		go func() { _, _ = io.Copy(io.Discard, peer) }()
		l.conns <- &sameRemoteAddrConn{Conn: serverSide, remote: remote}
	}
	t.Cleanup(func() {
		for _, p := range peers {
			_ = p.Close()
		}
	})

	var mu sync.Mutex
	inactive := make(map[*client.Conn]struct{})
	allInactive := make(chan struct{})
	stop := make(chan struct{})
	defer close(stop)
	var closed sync.WaitGroup
	closed.Add(numConns)
	s := server.New(
		options.WithPeriodicRunner(periodic.New(stop, 10*time.Millisecond)),
		options.WithInactivityMonitor(50*time.Millisecond, func(cc *client.Conn) {
			mu.Lock()
			defer mu.Unlock()
			if _, ok := inactive[cc]; ok {
				return
			}
			inactive[cc] = struct{}{}
			if len(inactive) == numConns {
				close(allInactive)
			}
		}),
		options.WithOnNewConn(func(cc *client.Conn) {
			cc.AddOnClose(closed.Done)
		}),
	)

	served := make(chan error, 1)
	go func() { served <- s.Serve(l) }()

	select {
	case <-allInactive:
	case <-time.After(5 * time.Second):
		mu.Lock()
		n := len(inactive)
		mu.Unlock()
		t.Fatalf("inactivity was detected on %v of %v connections with the same remote address", n, numConns)
	}

	s.Stop()
	select {
	case err := <-served:
		require.NoError(t, err)
	case <-time.After(5 * time.Second):
		t.Fatal("Serve did not return after Stop")
	}
	closedCh := make(chan struct{})
	go func() {
		closed.Wait()
		close(closedCh)
	}()
	select {
	case <-closedCh:
	case <-time.After(5 * time.Second):
		t.Fatal("not every connection was closed")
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

// A peer reconnects from the same address while its previous connection is
// still closing. When the previous connection ends, the new one must stay
// monitored for inactivity and must be closed when the server stops.
func TestServerKeepsReconnectedConnectionAfterPreviousEnds(t *testing.T) {
	remote := &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 5683}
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
		// Drain what the server writes, such as its CSM.
		go func() { _, _ = io.Copy(io.Discard, peer) }()
		return &slowCloseConn{
			Conn:    serverSide,
			local:   &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1), Port: localPort},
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
	// connection here has a *net.TCPAddr local address.
	port := func(cc *client.Conn) int {
		if addr, ok := cc.LocalAddr().(*net.TCPAddr); ok {
			return addr.Port
		}
		t.Errorf("unexpected local address %v", cc.LocalAddr())
		return 0
	}
	stop := make(chan struct{})
	defer close(stop)
	s := server.New(
		// With both connections served the server is full, so it asks for
		// the next connection only after the previous one has been served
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
	waitFor(t, inactive[previousPort], "previous connection is not monitored")
	// The peer goes away; the server starts closing the previous connection and
	// holds in its Close.
	_ = previousPeer.Close()
	waitFor(t, previous.closing, "previous connection is not closing")

	// The peer reconnects from the same address.
	l.conns <- reconnected
	waitFor(t, inactive[reconnectedPort], "reconnected connection is not monitored")
	// The server is full now: drop the requests for a connection made so far.
	select {
	case <-l.accepting:
	default:
	}

	// The previous connection ends and stops being tracked.
	release()
	waitFor(t, closed[previousPort], "previous connection did not end")
	// The server asks for a connection again only once the previous one is
	// served to the end. Then look for a check that came after that.
	waitFor(t, l.accepting, "server did not finish serving the previous connection")
	select {
	case <-inactive[reconnectedPort]:
	default:
	}
	// A check that had already started may still report; a connection
	// checks one at a time, so the second check started after that point.
	for range 2 {
		waitFor(t, inactive[reconnectedPort], "reconnected connection is no longer monitored after the previous one ended")
	}

	s.Stop()
	select {
	case err := <-served:
		require.NoError(t, err)
	case <-time.After(5 * time.Second):
		t.Fatal("Serve did not return after Stop")
	}
	waitFor(t, closed[reconnectedPort], "reconnected connection was not closed by Stop")
}
