package server

import (
	"context"
	"fmt"
	"net"
	"sync"
	"testing"
	"time"

	"github.com/plgd-dev/go-coap/v3/message"
	"github.com/plgd-dev/go-coap/v3/message/codes"
	"github.com/plgd-dev/go-coap/v3/message/pool"
	coapNet "github.com/plgd-dev/go-coap/v3/net"
	"github.com/plgd-dev/go-coap/v3/udp/client"
	"github.com/stretchr/testify/require"
)

type evictIdleConnectionsOption time.Duration

func (o evictIdleConnectionsOption) UDPServerApply(cfg *Config) {
	cfg.EvictIdleConnectionsAfter = time.Duration(o)
}

// testClock replaces the clock eviction measures idleness by, so tests
// advance it instead of sleeping.
type testClock struct {
	mu  sync.Mutex
	now time.Time
}

// useTestClock makes s measure idleness by a test clock. Call it before s
// creates connections.
func useTestClock(s *Server) *testClock {
	c := &testClock{now: time.Now()}
	s.connsMutex.Lock()
	s.evictionClock = c.Now
	s.connsMutex.Unlock()
	return c
}

func (c *testClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *testClock) Advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.now = c.now.Add(d)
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
	const idle = time.Minute
	s := New(maxConnectionsOption(1), evictIdleConnectionsOption(idle))
	t.Cleanup(s.Stop)
	listener, local := newEvictionListener(t)
	clock := useTestClock(s)

	first, created, err := s.getConn(listener, testPeerAddr(2), local)
	require.NoError(t, err)
	require.True(t, created)

	// Not idle long enough yet.
	_, _, err = s.getConn(listener, testPeerAddr(3), local)
	require.ErrorIs(t, err, ErrMaxConnectionsReached)

	clock.Advance(2 * idle)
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
	_, _, err = s.getConn(listener, testPeerAddr(3), local)
	require.ErrorIs(t, err, ErrMaxConnectionsReached)
}

// The connection that has received a datagram least recently is evicted.
func TestServerEvictsLeastRecentlyActiveConnection(t *testing.T) {
	const idle = time.Minute
	s := New(maxConnectionsOption(2), evictIdleConnectionsOption(idle))
	t.Cleanup(s.Stop)
	listener, local := newEvictionListener(t)
	clock := useTestClock(s)

	a, _, err := s.getConn(listener, testPeerAddr(2), local)
	require.NoError(t, err)
	b, _, err := s.getConn(listener, testPeerAddr(3), local)
	require.NoError(t, err)
	clock.Advance(2 * idle)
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
	const idle = time.Minute
	s := New(maxConnectionsOption(1), evictIdleConnectionsOption(idle))
	t.Cleanup(s.Stop)
	listener, local := newEvictionListener(t)
	clock := useTestClock(s)

	first, _, err := s.getConn(listener, testPeerAddr(2), local)
	require.NoError(t, err)
	clock.Advance(2 * idle)
	session, ok := first.Session().(*Session)
	require.True(t, ok)
	session.setLastWrite(clock.Now())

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
	const idle = time.Minute
	s := New(
		maxConnectionsOption(1),
		evictIdleConnectionsOption(idle),
		endpointMessageIDCacheOption{MaxEntries: 1, OverflowMode: EndpointMessageIDFailClosed},
	)
	t.Cleanup(s.Stop)
	listener, local := newEvictionListener(t)
	clock := useTestClock(s)

	first, _, err := s.getConn(listener, testPeerAddr(2), local)
	require.NoError(t, err)
	clock.Advance(2 * idle)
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

// NewConn receives nothing from the peer, so it does not refresh the peer's
// existing connection like a datagram does: it protects it only for the ACK
// timeout, in which the caller is expected to start an exchange on it.
func TestServerNewConnProtectsConnectionOnlyBriefly(t *testing.T) {
	const idle = time.Minute
	const grace = time.Second
	s := New(maxConnectionsOption(1), evictIdleConnectionsOption(idle), configOption(func(cfg *Config) {
		cfg.TransmissionAcknowledgeTimeout = grace
	}))
	listener, local := newEvictionListener(t)
	clock := useTestClock(s)
	served := make(chan error, 1)
	go func() { served <- s.Serve(listener) }()
	t.Cleanup(func() {
		s.Stop()
		require.NoError(t, <-served)
	})
	require.Eventually(t, func() bool { return s.getListener() != nil }, time.Second, time.Millisecond)

	first, _, err := s.getConn(listener, testPeerAddr(2), local)
	require.NoError(t, err)
	clock.Advance(2 * idle)
	got, err := s.NewConn(testPeerAddr(2))
	require.NoError(t, err)
	require.Same(t, first, got)
	// Within the grace period the connection NewConn returned stays.
	_, _, err = s.getConn(listener, testPeerAddr(3), local)
	require.ErrorIs(t, err, ErrMaxConnectionsReached)

	// After it, NewConn did not refresh the connection's idle time.
	clock.Advance(2 * grace)
	_, created, err := s.getConn(listener, testPeerAddr(3), local)
	require.NoError(t, err)
	require.True(t, created)
	requireClosing(t, first)
}

// Eviction starts closing a connection, so it evicts nothing while the
// closing connections are at their server-wide limit, even for a peer whose
// previous connection is still closing, which that limit still admits.
func TestServerDoesNotEvictAtClosingLimit(t *testing.T) {
	const idle = time.Minute
	s := New(maxConnectionsOption(1), evictIdleConnectionsOption(idle))
	t.Cleanup(s.Stop)
	listener, local := newEvictionListener(t)
	clock := useTestClock(s)

	first, _, err := s.getConn(listener, testPeerAddr(2), local)
	require.NoError(t, err)
	clock.Advance(2 * idle)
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
	const idle = time.Minute
	const busy = maxEvictionCandidates
	s := New(maxConnectionsOption(busy+1), evictIdleConnectionsOption(idle))
	t.Cleanup(s.Stop)
	listener, local := newEvictionListener(t)
	clock := useTestClock(s)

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
	clock.Advance(2 * idle)
	// The busy connections, at the back, wrote recently.
	for _, session := range busyConns {
		session.setLastWrite(clock.Now())
	}

	// One admission inspects at most maxEvictionCandidates connections, all
	// busy; the next one reaches the idle connection.
	_, _, err = s.getConn(listener, testPeerAddr(100), local)
	require.ErrorIs(t, err, ErrMaxConnectionsReached)
	select {
	case <-idleConn.Done():
		t.Fatal("an admission inspected more than maxEvictionCandidates connections")
	default:
	}
	_, created, err := s.getConn(listener, testPeerAddr(101), local)
	require.NoError(t, err)
	require.True(t, created)
	requireClosing(t, idleConn)
}

// The message ID cache is keyed by the peer's address whatever the interface,
// so at the limit a link-local peer that reaches the server on another
// interface, and whose sequence the full fail-closed cache already holds, is
// admitted by evicting an idle connection.
func TestServerEvictsForLinkLocalPeerOnAnotherInterface(t *testing.T) {
	const idle = time.Minute
	s := New(
		maxConnectionsOption(1),
		evictIdleConnectionsOption(idle),
		endpointMessageIDCacheOption{MaxEntries: 1, OverflowMode: EndpointMessageIDFailClosed},
	)
	t.Cleanup(s.Stop)
	listener, local := newEvictionListener(t)
	clock := useTestClock(s)
	remote := &net.UDPAddr{IP: net.IPv4(169, 254, 1, 1), Port: 5683}

	first, created, err := s.getConnOn(listener, remote, local, 1, testLookup, true)
	require.NoError(t, err)
	require.True(t, created)
	clock.Advance(2 * idle)
	second, created, err := s.getConnOn(listener, remote, local, 2, testLookup, true)
	require.NoError(t, err)
	require.True(t, created)
	require.NotSame(t, first, second)
	requireClosing(t, first)
}

// Eviction closes the evicted connection like any other, so its OnClose
// callbacks run, and the admission does not wait for the close: a write still
// in progress on the evicted connection does not hold up the new peer.
// A connection with a write in progress, which may still wait for the shared
// socket, is not evicted.
func TestServerDoesNotEvictConnectionWithWriteInProgress(t *testing.T) {
	const idle = time.Minute
	s := New(maxConnectionsOption(1), evictIdleConnectionsOption(idle))
	t.Cleanup(s.Stop)
	listener, local := newEvictionListener(t)
	clock := useTestClock(s)

	first, _, err := s.getConn(listener, testPeerAddr(2), local)
	require.NoError(t, err)
	session, ok := first.Session().(*Session)
	require.True(t, ok)
	clock.Advance(2 * idle)
	session.writing.Add(1)
	_, _, err = s.getConn(listener, testPeerAddr(3), local)
	require.ErrorIs(t, err, ErrMaxConnectionsReached)
	session.writing.Add(-1)
	_, created, err := s.getConn(listener, testPeerAddr(3), local)
	require.NoError(t, err)
	require.True(t, created)
	requireClosing(t, first)
}

// The time of the last write keeps the monotonic clock reading, so a change of
// the wall clock does not make a connection that just wrote look idle.
func TestSessionLastWriteTimeIsMonotonic(t *testing.T) {
	s := New()
	t.Cleanup(s.Stop)
	listener, local := newEvictionListener(t)
	cc, _, err := s.getConn(listener, testPeerAddr(2), local)
	require.NoError(t, err)
	session, ok := cc.Session().(*Session)
	require.True(t, ok)
	require.True(t, session.lastWriteTime().IsZero())
	now := time.Now()
	session.setLastWrite(now)
	got := session.lastWriteTime()
	// Round(0) strips the monotonic reading; got must still carry one.
	require.NotEqual(t, got.Round(0).String(), got.String())
	require.InDelta(t, 0, float64(got.Sub(now)), float64(time.Microsecond))
}

// Concurrent writes may record their times out of order; the latest wins.
func TestSessionLastWriteKeepsTheLatest(t *testing.T) {
	s := New()
	t.Cleanup(s.Stop)
	listener, local := newEvictionListener(t)
	cc, _, err := s.getConn(listener, testPeerAddr(2), local)
	require.NoError(t, err)
	session, ok := cc.Session().(*Session)
	require.True(t, ok)
	now := time.Now()
	session.setLastWrite(now.Add(time.Second))
	session.setLastWrite(now)
	require.True(t, session.lastWriteTime().Equal(now.Add(time.Second)))

	var wg sync.WaitGroup
	for i := range 16 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			session.setLastWrite(now.Add(time.Duration(i) * time.Millisecond))
		}()
	}
	wg.Wait()
	require.True(t, session.lastWriteTime().Equal(now.Add(time.Second)))
	session.setLastWrite(now.Add(2 * time.Second))
	require.True(t, session.lastWriteTime().Equal(now.Add(2*time.Second)))
}

func TestServerEvictionRunsOnCloseWithoutWaitingForIt(t *testing.T) {
	const idle = time.Minute
	s := New(maxConnectionsOption(1), evictIdleConnectionsOption(idle))
	t.Cleanup(s.Stop)
	listener, local := newEvictionListener(t)
	clock := useTestClock(s)

	first, _, err := s.getConn(listener, testPeerAddr(2), local)
	require.NoError(t, err)
	onClose := make(chan struct{})
	first.AddOnClose(func() { close(onClose) })
	session, ok := first.Session().(*Session)
	require.True(t, ok)
	clock.Advance(2 * idle)
	// A write in progress: closing the session waits for it.
	session.writeMu.RLock()
	writing := true
	defer func() {
		if writing {
			session.writeMu.RUnlock()
		}
	}()

	admitted := make(chan error, 1)
	go func() {
		_, _, getErr := s.getConn(listener, testPeerAddr(3), local)
		admitted <- getErr
	}()
	select {
	case getErr := <-admitted:
		require.NoError(t, getErr)
	case <-time.After(5 * time.Second):
		t.Fatal("the admission waited for the evicted connection's close")
	}
	select {
	case <-onClose:
		t.Fatal("OnClose ran before the write in progress returned")
	default:
	}
	session.writeMu.RUnlock()
	writing = false
	select {
	case <-onClose:
	case <-time.After(5 * time.Second):
		t.Fatal("the evicted connection's OnClose callbacks did not run")
	}
}

// A connection whose peer has another connection closing is not evicted:
// the peer would be refused a new connection while both close. With
// MaxPerPeer 1 a peer is refused while any of its connections closes, so only
// one with a closing connection is spared.
func TestServerDoesNotEvictConnectionOfPeerWithClosingConnection(t *testing.T) {
	for _, tt := range []struct {
		maxPerPeer int
		spared     int
	}{
		{maxPerPeer: 0, spared: DefaultMaxClosingConnsPerPeer - 1},
		{maxPerPeer: 1, spared: 1},
		{maxPerPeer: 3, spared: 2},
	} {
		t.Run(fmt.Sprintf("MaxPerPeer=%d", tt.maxPerPeer), func(t *testing.T) {
			const idle = time.Minute
			s := New(maxConnectionsOption(1), evictIdleConnectionsOption(idle), configOption(func(cfg *Config) {
				cfg.ClosingConnectionsLimit.MaxPerPeer = tt.maxPerPeer
			}))
			t.Cleanup(s.Stop)
			listener, local := newEvictionListener(t)
			clock := useTestClock(s)

			first, _, err := s.getConn(listener, testPeerAddr(2), local)
			require.NoError(t, err)
			clock.Advance(2 * idle)
			endpoint := getEndpointKey(testPeerAddr(2))
			s.connsMutex.Lock()
			s.closingPeers[endpoint] = tt.spared
			s.connsMutex.Unlock()
			_, _, err = s.getConn(listener, testPeerAddr(3), local)
			require.ErrorIs(t, err, ErrMaxConnectionsReached)
			select {
			case <-first.Done():
				t.Fatal("the connection of a peer with a closing connection was evicted")
			default:
			}

			s.connsMutex.Lock()
			s.closingPeers[endpoint] = tt.spared - 1
			if tt.spared == 1 {
				delete(s.closingPeers, endpoint)
			}
			s.connsMutex.Unlock()
			_, created, err := s.getConn(listener, testPeerAddr(3), local)
			require.NoError(t, err)
			require.True(t, created)
			requireClosing(t, first)
		})
	}
}

// A connection NewConn creates is not evicted before NewConn returns, however
// long OnNewConn runs. Nothing has been received on it, so once NewConn has
// returned and its grace period has passed, it is the first to be evicted.
func TestServerNewConnPinsConnectionUntilItReturns(t *testing.T) {
	const idle = time.Minute
	const grace = time.Second
	target := testPeerAddr(2)
	inOnNewConn := make(chan struct{})
	releaseOnNewConn := make(chan struct{})
	var releaseOnce sync.Once
	release := func() { releaseOnce.Do(func() { close(releaseOnNewConn) }) }
	s := New(maxConnectionsOption(1), evictIdleConnectionsOption(idle), configOption(func(cfg *Config) {
		cfg.TransmissionAcknowledgeTimeout = grace
		cfg.OnNewConn = func(cc *client.Conn) {
			if cc.RemoteAddr().String() == target.String() {
				close(inOnNewConn)
				<-releaseOnNewConn
			}
		}
	}))
	listener, local := newEvictionListener(t)
	clock := useTestClock(s)
	served := make(chan error, 1)
	go func() { served <- s.Serve(listener) }()
	t.Cleanup(func() {
		release()
		s.Stop()
		require.NoError(t, <-served)
	})
	require.Eventually(t, func() bool { return s.getListener() != nil }, time.Second, time.Millisecond)

	type result struct {
		cc  *client.Conn
		err error
	}
	returned := make(chan result, 1)
	go func() {
		cc, err := s.NewConn(target)
		returned <- result{cc: cc, err: err}
	}()
	<-inOnNewConn
	clock.Advance(2 * idle)
	_, _, err := s.getConn(listener, testPeerAddr(3), local)
	require.ErrorIs(t, err, ErrMaxConnectionsReached, "a connection was evicted while NewConn created it")
	release()
	got := <-returned
	require.NoError(t, got.err)
	require.NoError(t, got.cc.Context().Err())

	// Within the grace period after NewConn returned it stays.
	_, _, err = s.getConn(listener, testPeerAddr(3), local)
	require.ErrorIs(t, err, ErrMaxConnectionsReached)
	// Then it goes, although less than the idle time has passed since it was
	// created: nothing was received on it.
	clock.Advance(2 * grace)
	_, created, err := s.getConn(listener, testPeerAddr(3), local)
	require.NoError(t, err)
	require.True(t, created)
	requireClosing(t, got.cc)
}

// A connection NewConn created, on which nothing has been received, keeps
// its place at the back while its grace period refuses an admission, so it is
// the one evicted once the grace period is over, not a connection that has
// received a datagram since.
func TestServerNewConnKeepsItsPlaceDuringGrace(t *testing.T) {
	const idle = time.Minute
	const grace = time.Second
	s := New(maxConnectionsOption(2), evictIdleConnectionsOption(idle), configOption(func(cfg *Config) {
		cfg.TransmissionAcknowledgeTimeout = grace
	}))
	listener, local := newEvictionListener(t)
	clock := useTestClock(s)
	served := make(chan error, 1)
	go func() { served <- s.Serve(listener) }()
	t.Cleanup(func() {
		s.Stop()
		require.NoError(t, <-served)
	})
	require.Eventually(t, func() bool { return s.getListener() != nil }, time.Second, time.Millisecond)

	a, created, err := s.getConn(listener, testPeerAddr(1), local)
	require.NoError(t, err)
	require.True(t, created)
	clock.Advance(2 * idle)
	b, err := s.NewConn(testPeerAddr(2))
	require.NoError(t, err)
	_, created, err = s.getConn(listener, testPeerAddr(1), local)
	require.NoError(t, err)
	require.False(t, created)

	// b is within its grace period and a has just received a datagram.
	_, _, err = s.getConn(listener, testPeerAddr(3), local)
	require.ErrorIs(t, err, ErrMaxConnectionsReached)

	clock.Advance(2 * idle)
	_, created, err = s.getConn(listener, testPeerAddr(4), local)
	require.NoError(t, err)
	require.True(t, created)
	requireClosing(t, b)
	require.NoError(t, a.Context().Err(), "the connection that received a datagram more recently was evicted")
}

// The grace period of a connection NewConn returned is the ACK timeout, but
// never longer than the idle time.
func TestServerLocalUseGraceIsCappedByIdleTime(t *testing.T) {
	s := New(configOption(func(cfg *Config) {
		cfg.TransmissionAcknowledgeTimeout = 10 * time.Second
	}))
	t.Cleanup(s.Stop)
	require.Equal(t, time.Second, s.localUseGrace(time.Second))
	require.Equal(t, 10*time.Second, s.localUseGrace(time.Minute))
	s.cfg.TransmissionAcknowledgeTimeout = -time.Second
	require.Zero(t, s.localUseGrace(time.Minute))
}

// A write waiting for the socket counts as in progress, multicast as unicast,
// so eviction does not close a connection under it.
func TestSessionCountsWritesWaitingForTheSocket(t *testing.T) {
	writes := map[string]func(*Session, *pool.Message) error{
		"unicast": func(s *Session, req *pool.Message) error { return s.WriteMessage(req) },
		"multicast": func(s *Session, req *pool.Message) error {
			return s.WriteMulticastMessage(req, &net.UDPAddr{IP: net.IPv4(224, 0, 1, 187), Port: 5683})
		},
	}
	for name, write := range writes {
		t.Run(name, func(t *testing.T) {
			s := New()
			t.Cleanup(s.Stop)
			listener, local := newEvictionListener(t)
			cc, _, err := s.getConn(listener, testPeerAddr(2), local)
			require.NoError(t, err)
			session, ok := cc.Session().(*Session)
			require.True(t, ok)
			req := cc.AcquireMessage(context.Background())
			defer cc.ReleaseMessage(req)
			req.SetCode(codes.GET)
			req.SetType(message.NonConfirmable)
			req.SetMessageID(1)

			session.writeMu.Lock()
			locked := true
			defer func() {
				if locked {
					session.writeMu.Unlock()
				}
			}()
			done := make(chan struct{})
			go func() {
				defer close(done)
				_ = write(session, req)
			}()
			// The write counts before it waits for the socket, and a multicast
			// write looks for interfaces only once it holds it, so this holds
			// also on a host without a multicast interface.
			require.Eventually(t, session.writesInProgress, time.Second, time.Millisecond)
			select {
			case <-done:
				t.Fatal("the write returned without waiting for the socket")
			default:
			}
			session.writeMu.Unlock()
			locked = false
			<-done
			require.False(t, session.writesInProgress())
		})
	}
}

// A peer does not get a new connection by evicting another connection of its
// own, such as one keyed by another local address, if that close would leave
// it as many closing connections as MaxPerPeer refuses a new one at.
func TestServerDoesNotEvictConnectionOfTheNewPeer(t *testing.T) {
	for _, tt := range []struct {
		maxPerPeer int
		evicts     bool
	}{
		{maxPerPeer: 1, evicts: false},
		{maxPerPeer: 2, evicts: true},
	} {
		t.Run(fmt.Sprintf("MaxPerPeer=%d", tt.maxPerPeer), func(t *testing.T) {
			const idle = time.Minute
			s := New(maxConnectionsOption(1), evictIdleConnectionsOption(idle), configOption(func(cfg *Config) {
				cfg.ClosingConnectionsLimit.MaxPerPeer = tt.maxPerPeer
			}))
			t.Cleanup(s.Stop)
			listener, local := newEvictionListener(t)
			clock := useTestClock(s)
			otherLocal := &net.UDPAddr{IP: net.IPv4(127, 0, 0, 2), Port: local.Port}
			peer := testPeerAddr(2)
			endpoint := getEndpointKey(peer)

			first, created, err := s.getConn(listener, peer, local)
			require.NoError(t, err)
			require.True(t, created)
			clock.Advance(2 * idle)

			second, created, err := s.getConn(listener, peer, otherLocal)
			if !tt.evicts {
				require.ErrorIs(t, err, ErrMaxConnectionsReached)
				select {
				case <-first.Done():
					t.Fatal("the peer's own connection was evicted")
				default:
				}
				s.connsMutex.Lock()
				require.Zero(t, s.closingPeers[endpoint])
				s.connsMutex.Unlock()
				// Another peer may still evict it.
				_, created, err = s.getConn(listener, testPeerAddr(3), local)
				require.NoError(t, err)
				require.True(t, created)
				requireClosing(t, first)
				return
			}
			require.NoError(t, err)
			require.True(t, created)
			require.NotSame(t, first, second)
			requireClosing(t, first)
			require.NoError(t, connInvariantsErr(s, 1))
		})
	}
}
