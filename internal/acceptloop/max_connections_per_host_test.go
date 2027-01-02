package acceptloop

import (
	"context"
	"errors"
	"net"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/plgd-dev/go-coap/v3/internal/connlimit"
	"github.com/plgd-dev/go-coap/v3/internal/handshake"
	coapNet "github.com/plgd-dev/go-coap/v3/net"
	"github.com/stretchr/testify/require"
)

// hostConn is a connection from a remote host that records being closed. It
// reads and writes nothing.
type hostConn struct {
	net.Conn
	remote  net.Addr
	closed  atomic.Bool
	onClose func()
}

func hostAddr(ip string) net.Addr {
	return &net.TCPAddr{IP: net.ParseIP(ip), Port: 1}
}

func newHostConn(ip string) *hostConn {
	return &hostConn{remote: hostAddr(ip)}
}

func (c *hostConn) RemoteAddr() net.Addr { return c.remote }

func (c *hostConn) Close() error {
	c.closed.Store(true)
	if c.onClose != nil {
		c.onClose()
	}
	return nil
}

// handshakingConn is a hostConn that has a handshake, which it counts and which
// lasts until finish, if set, is closed. If movesTo is set, its peer has moved
// there when the handshake returns.
type handshakingConn struct {
	*hostConn
	handshakes atomic.Uint32
	finish     chan struct{}
	movesTo    net.Addr
}

func (c *handshakingConn) HandshakeContext(ctx context.Context) error {
	c.handshakes.Add(1)
	if c.movesTo != nil {
		c.remote = c.movesTo
	}
	if c.finish == nil {
		return nil
	}
	select {
	case <-c.finish:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// newTestLoop returns the state Run starts with, for a test that drives it.
func newTestLoop(limits Limits, errs func(error)) *loop {
	return &loop{
		wg:      &sync.WaitGroup{},
		cfg:     Config{Limits: limits, Errors: errs, Serve: func(net.Conn) {}},
		pending: handshake.NewPending(limits.MaxPendingHandshakes),
		hosts:   connlimit.NewHosts(limits.MaxConnectionsPerHost, limits.HostIPv6PrefixLength, errs),
		limit:   connlimit.New(limits.MaxConnections, errs),
	}
}

// hasFreeSlot reports whether a new connection of the host would be admitted.
func hasFreeSlot(l *loop, ip string) bool {
	conn := newHostConn(ip)
	return l.hosts.Admit(conn, l.hosts.RemoteHost(conn))
}

// take takes the slots of a new connection of the host.
func take(l *loop, ip string) (release func()) {
	conn := newHostConn(ip)
	return l.acquire(conn, l.hosts.RemoteHost(conn))
}

func receive[T any](t *testing.T, ch <-chan T) T {
	t.Helper()
	var v T
	select {
	case v = <-ch:
	case <-time.After(10 * time.Second):
		require.FailNow(t, "timed out")
	}
	return v
}

// A connection that the server-wide limit refuses holds no slot of its host
// while it is closed and reported: another one of the host is not turned away
// for it.
func TestRefusalAtServerLimitHoldsNoHostSlot(t *testing.T) {
	const full, refusedHost = "192.0.2.2", "192.0.2.1"
	refused := newHostConn(refusedHost)
	var l *loop
	var reported []error
	l = newTestLoop(Limits{MaxConnections: 1, MaxConnectionsPerHost: 1}, func(err error) {
		reported = append(reported, err)
		require.True(t, refused.closed.Load(), "reported before it was closed")
		require.True(t, hasFreeSlot(l, refusedHost), "held a slot of its host while it was reported")
	})
	require.NotNil(t, take(l, full))

	refused.onClose = func() {
		require.True(t, hasFreeSlot(l, refusedHost), "held a slot of its host while it was closed")
	}
	require.Nil(t, l.acquire(refused, l.hosts.RemoteHost(refused)))
	require.True(t, refused.closed.Load())
	require.Len(t, reported, 1)
	require.ErrorIs(t, reported[0], coapNet.ErrMaxConnectionsReached)
	require.Nil(t, take(l, refusedHost))
	require.Len(t, reported, 1, "refusals are reported at most once a minute")

	// If the host is at its limit too, that is what is reported.
	require.Nil(t, take(l, full))
	require.Len(t, reported, 2)
	require.ErrorIs(t, reported[1], coapNet.ErrMaxConnectionsPerHostReached)
}

// A connection accepted just before the server became full waits for a slot. If
// its host has reached its limit by then, it is closed without a handshake and
// does not evict the pending one of another host.
func TestHostLimitCheckedAgainAfterWaitingForSlot(t *testing.T) {
	waiting, proceed := make(chan struct{}), make(chan struct{})
	// The server reports that it is full as it starts to wait for a slot, which
	// holds it there until the test goes on.
	errs := func(err error) {
		if errors.Is(err, coapNet.ErrMaxConnectionsReached) {
			close(waiting)
			<-proceed
		}
	}
	l := newTestLoop(Limits{MaxPendingHandshakes: 1, MaxConnections: 2, MaxConnectionsPerHost: 1}, errs)
	pending := &handshakingConn{hostConn: newHostConn("192.0.2.4"), finish: make(chan struct{})}
	require.True(t, l.start(context.Background(), context.Background(), pending))
	releaseFirst := take(l, "192.0.2.2")
	releaseSecond := take(l, "192.0.2.3")

	conn := &handshakingConn{hostConn: newHostConn("192.0.2.1")}
	started := make(chan bool, 1)
	go func() { started <- l.start(context.Background(), context.Background(), conn) }()
	receive(t, waiting)
	// Meanwhile another connection of the host completes its handshake and takes
	// a freed slot, and then one more slot is freed.
	releaseFirst()
	require.NotNil(t, take(l, "192.0.2.1"))
	releaseSecond()
	close(proceed)

	require.True(t, receive(t, started))
	require.True(t, conn.closed.Load())
	require.False(t, pending.closed.Load(), "the pending handshake of another host was evicted")
	close(pending.finish)
	l.wg.Wait()
	require.Zero(t, conn.handshakes.Load(), "a host at its limit cost a handshake")
}

// With a DTLS connection ID a peer may move to another address as soon as its
// handshake has completed. Its connection counts for the host that made the
// handshake, not for one whose address was never verified.
func TestConnectionCountsForHostOfItsHandshake(t *testing.T) {
	const host, movedTo = "192.0.2.1", "192.0.2.2"
	l := newTestLoop(Limits{MaxConnectionsPerHost: 1}, func(error) {})
	serving, finish := make(chan struct{}), make(chan struct{})
	l.cfg.Serve = func(net.Conn) {
		close(serving)
		<-finish
	}
	conn := &handshakingConn{hostConn: newHostConn(host), movesTo: hostAddr(movedTo)}
	require.True(t, l.start(context.Background(), context.Background(), conn))
	receive(t, serving)
	require.True(t, hasFreeSlot(l, movedTo), "counted for the address the peer moved to")
	require.False(t, hasFreeSlot(l, host), "not counted for the host of the handshake")
	close(finish)
	l.wg.Wait()
	require.True(t, hasFreeSlot(l, host))
}
