package server

import (
	"net"
	"testing"
	"time"

	coapNet "github.com/plgd-dev/go-coap/v3/net"
	"github.com/stretchr/testify/require"
)

type evictIdleConnectionsOption time.Duration

func (o evictIdleConnectionsOption) UDPServerApply(cfg *Config) {
	cfg.EvictIdleConnectionsAfter = time.Duration(o)
}

func requireClosing(t *testing.T, cc interface{ Done() <-chan struct{} }) {
	t.Helper()
	select {
	case <-cc.Done():
	case <-time.After(5 * time.Second):
		t.Fatal("the evicted connection was not closed")
	}
}

func TestServerEvictsIdleConnectionAtLimit(t *testing.T) {
	const idle = 50 * time.Millisecond
	s := New(maxConnectionsOption(1), evictIdleConnectionsOption(idle))
	t.Cleanup(s.Stop)
	listener, local := newEvictionListener(t)

	first, created, err := s.getConn(listener, testPeerAddr(2), local)
	require.NoError(t, err)
	require.True(t, created)

	// Not idle long enough yet.
	_, _, err = s.getConn(listener, testPeerAddr(3), local)
	require.ErrorIs(t, err, ErrMaxConnectionsReached)

	time.Sleep(2 * idle)
	second, created, err := s.getConn(listener, testPeerAddr(3), local)
	require.NoError(t, err)
	require.True(t, created)
	require.NotSame(t, first, second)
	requireClosing(t, first)
	require.Equal(t, 1, connCount(s))
	require.NoError(t, connInvariantsErr(s, 1))
}

func TestServerEvictionDisabled(t *testing.T) {
	s := New(maxConnectionsOption(1), evictIdleConnectionsOption(0))
	t.Cleanup(s.Stop)
	listener, local := newEvictionListener(t)
	_, _, err := s.getConn(listener, testPeerAddr(2), local)
	require.NoError(t, err)
	time.Sleep(20 * time.Millisecond)
	_, _, err = s.getConn(listener, testPeerAddr(3), local)
	require.ErrorIs(t, err, ErrMaxConnectionsReached)
}

// The connection that has received a datagram least recently is evicted.
func TestServerEvictsLeastRecentlyActiveConnection(t *testing.T) {
	const idle = 50 * time.Millisecond
	s := New(maxConnectionsOption(2), evictIdleConnectionsOption(idle))
	t.Cleanup(s.Stop)
	listener, local := newEvictionListener(t)

	a, _, err := s.getConn(listener, testPeerAddr(2), local)
	require.NoError(t, err)
	b, _, err := s.getConn(listener, testPeerAddr(3), local)
	require.NoError(t, err)
	time.Sleep(2 * idle)
	// A datagram from a makes b the least recently active.
	again, created, err := s.getConn(listener, testPeerAddr(2), local)
	require.NoError(t, err)
	require.False(t, created)
	require.Same(t, a, again)

	_, created, err = s.getConn(listener, testPeerAddr(4), local)
	require.NoError(t, err)
	require.True(t, created)
	requireClosing(t, b)
	select {
	case <-a.Done():
		t.Fatal("the recently active connection was evicted")
	default:
	}
}

// A connection that has written to its peer recently is not evicted.
func TestServerDoesNotEvictConnectionWithRecentWrite(t *testing.T) {
	const idle = 50 * time.Millisecond
	s := New(maxConnectionsOption(1), evictIdleConnectionsOption(idle))
	t.Cleanup(s.Stop)
	listener, local := newEvictionListener(t)

	first, _, err := s.getConn(listener, testPeerAddr(2), local)
	require.NoError(t, err)
	time.Sleep(2 * idle)
	session, ok := first.Session().(*Session)
	require.True(t, ok)
	session.lastWrite.Store(time.Now().UnixNano())

	_, _, err = s.getConn(listener, testPeerAddr(3), local)
	require.ErrorIs(t, err, ErrMaxConnectionsReached)
	select {
	case <-first.Done():
		t.Fatal("a connection that wrote recently was evicted")
	default:
	}
}

func newEvictionListener(t *testing.T) (*coapNet.UDPConn, *net.UDPAddr) {
	t.Helper()
	listener, err := coapNet.NewListenUDP("udp4", "127.0.0.1:0")
	require.NoError(t, err)
	t.Cleanup(func() { _ = listener.Close() })
	return listener, listener.LocalAddr().(*net.UDPAddr)
}

// A peer that the message ID cache refuses costs no idle connection its place:
// eviction runs only once nothing else can refuse the new connection.
func TestServerDoesNotEvictForPeerRefusedByMessageIDCache(t *testing.T) {
	const idle = 50 * time.Millisecond
	s := New(
		maxConnectionsOption(1),
		evictIdleConnectionsOption(idle),
		endpointMessageIDCacheOption{MaxEntries: 1, OverflowMode: EndpointMessageIDFailClosed},
	)
	t.Cleanup(s.Stop)
	listener, local := newEvictionListener(t)

	first, _, err := s.getConn(listener, testPeerAddr(2), local)
	require.NoError(t, err)
	time.Sleep(2 * idle)
	// The cache holds the first peer's sequence, so it refuses another peer.
	_, _, err = s.getConn(listener, testPeerAddr(3), local)
	require.ErrorIs(t, err, ErrEndpointMessageIDsFull)
	select {
	case <-first.Done():
		t.Fatal("an idle connection was evicted for a peer that was refused")
	default:
	}
	require.Equal(t, 1, connCount(s))
	require.NoError(t, connInvariantsErr(s, 1))
}

// NewConn receives nothing from the peer, so it does not keep the peer's
// existing connection from being evicted.
func TestServerNewConnDoesNotRefreshEviction(t *testing.T) {
	const idle = 50 * time.Millisecond
	s := New(maxConnectionsOption(1), evictIdleConnectionsOption(idle))
	listener, local := newEvictionListener(t)
	served := make(chan error, 1)
	go func() { served <- s.Serve(listener) }()
	t.Cleanup(func() {
		s.Stop()
		require.NoError(t, <-served)
	})
	require.Eventually(t, func() bool { return s.getListener() != nil }, time.Second, time.Millisecond)

	first, _, err := s.getConn(listener, testPeerAddr(2), local)
	require.NoError(t, err)
	time.Sleep(2 * idle)
	got, err := s.NewConn(testPeerAddr(2))
	require.NoError(t, err)
	require.Same(t, first, got)

	_, created, err := s.getConn(listener, testPeerAddr(3), local)
	require.NoError(t, err)
	require.True(t, created)
	requireClosing(t, first)
}

// Eviction starts closing a connection, so it evicts nothing while the
// closing connections are at their server-wide limit, even for a peer whose
// previous connection is still closing, which that limit still admits.
func TestServerDoesNotEvictAtClosingLimit(t *testing.T) {
	const idle = 50 * time.Millisecond
	s := New(maxConnectionsOption(1), evictIdleConnectionsOption(idle))
	t.Cleanup(s.Stop)
	listener, local := newEvictionListener(t)

	first, _, err := s.getConn(listener, testPeerAddr(2), local)
	require.NoError(t, err)
	time.Sleep(2 * idle)
	replaced := getEndpointKey(testPeerAddr(3))
	s.connsMutex.Lock()
	s.closingPeers[replaced]++
	s.closingTotal += s.maxClosingConns
	s.connsMutex.Unlock()
	_, _, err = s.getConn(listener, testPeerAddr(3), local)
	s.connsMutex.Lock()
	decrementPeer(s.closingPeers, replaced)
	s.closingTotal -= s.maxClosingConns
	s.connsMutex.Unlock()
	require.ErrorIs(t, err, ErrMaxConnectionsReached)
	select {
	case <-first.Done():
		t.Fatal("a connection was evicted although closing connections are at their limit")
	default:
	}
}

// A connection that cannot be evicted moves out of the way, so busy
// connections at the back do not keep an idle one from being evicted for
// long.
func TestServerEvictionSkipsBusyConnections(t *testing.T) {
	const idle = 50 * time.Millisecond
	const busy = maxEvictionCandidates
	s := New(maxConnectionsOption(busy+1), evictIdleConnectionsOption(idle))
	t.Cleanup(s.Stop)
	listener, local := newEvictionListener(t)

	busyConns := make([]*Session, 0, busy)
	for i := range busy {
		cc, _, err := s.getConn(listener, testPeerAddr(10+i), local)
		require.NoError(t, err)
		session, ok := cc.Session().(*Session)
		require.True(t, ok)
		busyConns = append(busyConns, session)
	}
	idleConn, _, err := s.getConn(listener, testPeerAddr(2), local)
	require.NoError(t, err)
	time.Sleep(2 * idle)
	// The busy connections, at the back, wrote recently.
	for _, session := range busyConns {
		session.lastWrite.Store(time.Now().UnixNano())
	}

	// One admission inspects at most maxEvictionCandidates connections; the
	// next one reaches the idle connection.
	var admitted bool
	for i := range 2 {
		_, created, getErr := s.getConn(listener, testPeerAddr(100+i), local)
		if getErr == nil {
			require.True(t, created)
			admitted = true
			break
		}
		require.ErrorIs(t, getErr, ErrMaxConnectionsReached)
	}
	require.True(t, admitted)
	requireClosing(t, idleConn)
}
