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
}

func (l *queueListener) Close() error {
	l.closeOnce.Do(func() { close(l.closed) })
	return nil
}

func (l *queueListener) AcceptWithContext(ctx context.Context) (net.Conn, error) {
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
