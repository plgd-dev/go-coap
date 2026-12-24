package server

import (
	"errors"
	"fmt"
	"net"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	coapNet "github.com/plgd-dev/go-coap/v3/net"
	"github.com/plgd-dev/go-coap/v3/udp/client"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type maxConnectionsOption uint32

func (o maxConnectionsOption) UDPServerApply(cfg *Config) {
	cfg.MaxConnections = uint32(o)
}

func connCount(s *Server) int {
	s.connsMutex.Lock()
	defer s.connsMutex.Unlock()
	return len(s.conns)
}

// connInvariantsErr checks, under connsMutex, that the server holds at most
// limit connections (zero: no limit) and that its per-peer counters agree with
// the connections and closes it tracks.
func connInvariantsErr(s *Server, limit int) error {
	s.connsMutex.Lock()
	defer s.connsMutex.Unlock()
	if limit != 0 && len(s.conns) > limit {
		return fmt.Errorf("%d connections over the limit %d", len(s.conns), limit)
	}
	open := 0
	for endpoint, n := range s.openPeers {
		if n <= 0 {
			return fmt.Errorf("open count %d kept for %v", n, endpoint)
		}
		open += n
	}
	if open != len(s.conns) {
		return fmt.Errorf("open counts sum to %d for %d connections", open, len(s.conns))
	}
	openOfHosts := 0
	for host, n := range s.openHosts {
		if n <= 0 {
			return fmt.Errorf("open count %d kept for host %v", n, host)
		}
		openOfHosts += n
	}
	if openOfHosts != open {
		return fmt.Errorf("open counts per host sum to %d, per peer to %d", openOfHosts, open)
	}
	closing := 0
	for endpoint, n := range s.closingPeers {
		if n <= 0 {
			return fmt.Errorf("closing count %d kept for %v", n, endpoint)
		}
		closing += n
	}
	if closing != s.closingTotal {
		return fmt.Errorf("closing counts sum to %d, closingTotal is %d", closing, s.closingTotal)
	}
	return nil
}

// openPeerCount returns the open connections of the peer at raddr, read under
// connsMutex, which it releases before the caller asserts on the count.
func openPeerCount(s *Server, raddr *net.UDPAddr) int {
	s.connsMutex.Lock()
	defer s.connsMutex.Unlock()
	return s.openPeers[getEndpointKey(raddr)]
}

func testPeerAddr(i int) *net.UDPAddr {
	return &net.UDPAddr{IP: net.IPv4(127, 0, byte(i>>8), byte(i)), Port: 10000 + i}
}

func newMaxConnectionsServer(t *testing.T, limit uint32, opts ...Option) (*Server, *coapNet.UDPConn) {
	t.Helper()
	s := New(append([]Option{maxConnectionsOption(limit)}, opts...)...)
	t.Cleanup(s.Stop)
	listener, err := coapNet.NewListenUDP("udp4", "127.0.0.1:0")
	require.NoError(t, err)
	t.Cleanup(func() { _ = listener.Close() })
	return s, listener
}

func TestServerMaxConnections(t *testing.T) {
	s, listener := newMaxConnectionsServer(t, 1)
	local := listener.LocalAddr().(*net.UDPAddr)

	firstAddr := testPeerAddr(2)
	first, created, err := s.getConn(listener, firstAddr, local)
	require.NoError(t, err)
	require.True(t, created)

	reused, created, err := s.getConn(listener, firstAddr, local)
	require.NoError(t, err)
	require.False(t, created)
	require.Same(t, first, reused)

	secondAddr := testPeerAddr(3)
	rejected, created, err := s.getConn(listener, secondAddr, local)
	require.ErrorIs(t, err, ErrMaxConnectionsReached)
	require.False(t, created)
	require.Nil(t, rejected)
	require.Equal(t, 1, connCount(s))

	getClose(first)()
	second, created, err := s.getConn(listener, secondAddr, local)
	require.NoError(t, err)
	require.True(t, created)
	require.NotNil(t, second)
	require.Equal(t, 1, connCount(s))

	// A connection closed through the public API releases its slot without
	// waiting for the periodic runner.
	require.NoError(t, second.Close())
	thirdAddr := testPeerAddr(4)
	require.Eventually(t, func() bool {
		third, created, err := s.getConn(listener, thirdAddr, local)
		return err == nil && created && third != nil
	}, time.Second, time.Millisecond)
	require.Equal(t, 1, connCount(s))
	require.NoError(t, connInvariantsErr(s, 1))
}

// NewConn, a server-initiated connection, counts against the limit as well.
func TestServerNewConnRespectsMaxConnections(t *testing.T) {
	s, listener := newMaxConnectionsServer(t, 1)
	// What Serve sets; NewConn needs a listener.
	s.listenMutex.Lock()
	s.listen = listener
	s.listenMutex.Unlock()
	_, err := s.NewConn(testPeerAddr(2))
	require.NoError(t, err)
	_, err = s.NewConn(testPeerAddr(3))
	require.ErrorIs(t, err, ErrMaxConnectionsReached)
}

func TestServerZeroMaxConnectionsDisablesLimit(t *testing.T) {
	s, listener := newMaxConnectionsServer(t, 0)
	local := listener.LocalAddr().(*net.UDPAddr)
	const peers = int(DefaultMaxConnections) + 1
	for i := range peers {
		_, created, err := s.getConn(listener, testPeerAddr(i), local)
		require.NoError(t, err)
		require.True(t, created)
	}
	require.Equal(t, peers, connCount(s))
}

// Many peers racing for the only slot: at most one connection exists at any
// time, and the counters stay consistent while connections close and new ones
// are admitted.
func TestServerMaxConnectionsConcurrentAdmission(t *testing.T) {
	const limit, workers, rounds = 1, 32, 50
	s, listener := newMaxConnectionsServer(t, limit)
	local := listener.LocalAddr().(*net.UDPAddr)

	var admitted, refused atomic.Int32
	stop := make(chan struct{})
	checked := make(chan struct{})
	go func() {
		defer close(checked)
		for {
			select {
			case <-stop:
				return
			default:
				if !assert.NoError(t, connInvariantsErr(s, limit)) {
					return
				}
			}
		}
	}()
	// A held connection takes the only slot, so every worker's first attempt
	// is refused whatever the schedule; the race starts once it is released.
	holder, created, err := s.getConn(listener, testPeerAddr(0xffff), local)
	require.NoError(t, err)
	require.True(t, created)
	release := make(chan struct{})
	var firstRefused, wg sync.WaitGroup
	firstRefused.Add(workers)
	for w := range workers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, _, firstErr := s.getConn(listener, testPeerAddr(w*rounds+1), local)
			assert.ErrorIs(t, firstErr, ErrMaxConnectionsReached)
			refused.Add(1)
			firstRefused.Done()
			<-release
			for r := 1; r < rounds; r++ {
				cc, created, err := s.getConn(listener, testPeerAddr(w*rounds+r+1), local)
				if err != nil {
					refused.Add(1)
					continue
				}
				if created {
					admitted.Add(1)
					<-getClose(cc)()
				}
			}
		}()
	}
	firstRefused.Wait()
	<-getClose(holder)()
	close(release)
	wg.Wait()
	close(stop)
	<-checked
	require.Positive(t, admitted.Load())
	require.Positive(t, refused.Load())
	require.Zero(t, connCount(s))
	require.NoError(t, connInvariantsErr(s, limit))
	s.connsMutex.Lock()
	defer s.connsMutex.Unlock()
	require.Zero(t, s.closingTotal, "closing peers: %v", s.closingPeers)
	require.Empty(t, s.openPeers)
}

// Peers closing through the public API while new peers are admitted: the
// counters stay consistent throughout, and once every close has finished no
// slot or closing entry is left behind.
func TestServerMaxConnectionsCloseAdmissionRace(t *testing.T) {
	const limit, workers, rounds = 4, 16, 100
	s, listener := newMaxConnectionsServer(t, limit)
	local := listener.LocalAddr().(*net.UDPAddr)

	var wg sync.WaitGroup
	for w := range workers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for r := range rounds {
				// Two workers share each peer, so a peer is closed by one while
				// the other one looks it up or replaces it.
				cc, _, err := s.getConn(listener, testPeerAddr(w/2*rounds+r+1), local)
				if err != nil {
					continue
				}
				if r%2 == 0 {
					_ = cc.Close()
				} else {
					getClose(cc)()
				}
				assert.NoError(t, connInvariantsErr(s, limit))
			}
		}()
	}
	wg.Wait()
	require.Eventually(t, func() bool {
		s.connsMutex.Lock()
		defer s.connsMutex.Unlock()
		return len(s.conns) == 0 && s.closingTotal == 0
	}, 5*time.Second, time.Millisecond)
	require.NoError(t, connInvariantsErr(s, limit))
}

// MaxConnections bounds open connections and ClosingConnectionsLimit.MaxTotal
// bounds admission while closed ones still run OnClose callbacks; the two are
// separate. Closing connections do not take MaxConnections slots, so a server
// can track up to MaxConnections open connections plus the closing ones, and
// admits no new peer once MaxTotal closes are pending.
func TestServerMaxConnectionsAndClosingLimitAreSeparate(t *testing.T) {
	const limit, maxClosing = 2, 2
	s, listener := newMaxConnectionsServer(t, limit, closingConnectionsLimitOption{MaxTotal: maxClosing})
	local := listener.LocalAddr().(*net.UDPAddr)
	peer := 0
	create := func() (*client.Conn, error) {
		peer++
		cc, _, err := s.getConn(listener, testPeerAddr(peer), local)
		return cc, err
	}

	// Fill the open slots, then close both with OnClose callbacks that block.
	for range limit {
		cc, err := create()
		require.NoError(t, err)
		started, _ := blockingOnClose(t, cc)
		getClose(cc)()
		waitStarted(t, started)
	}
	require.Zero(t, connCount(s))
	require.Equal(t, maxClosing, closingTotal(s))

	// The closing connections take no open slots, but they have reached the
	// closing limit, so no new peer is admitted.
	_, err := create()
	require.ErrorIs(t, err, ErrClosingConnectionsLimit)
	require.NoError(t, connInvariantsErr(s, limit))
}

// Raising the closing limit shows the open limit on its own: with closes
// pending, the open slots still fill up to MaxConnections and no further.
func TestServerMaxConnectionsWithPendingCloses(t *testing.T) {
	const limit = 2
	s, listener := newMaxConnectionsServer(t, limit)
	local := listener.LocalAddr().(*net.UDPAddr)
	for i := range limit {
		cc, _, err := s.getConn(listener, testPeerAddr(i+1), local)
		require.NoError(t, err)
		started, _ := blockingOnClose(t, cc)
		getClose(cc)()
		waitStarted(t, started)
	}
	for i := range limit {
		_, created, err := s.getConn(listener, testPeerAddr(limit+i+1), local)
		require.NoError(t, err)
		require.True(t, created)
	}
	_, _, err := s.getConn(listener, testPeerAddr(2*limit+1), local)
	require.ErrorIs(t, err, ErrMaxConnectionsReached)
	require.Equal(t, limit, connCount(s))
	require.Equal(t, limit, closingTotal(s))
	require.NoError(t, connInvariantsErr(s, limit))
}

// On a wildcard listener a connection is keyed by the remote and the local
// address, so one peer reaching the server through two local addresses holds
// two connections, and two slots, while the per-peer counters, keyed by the
// remote endpoint alone, count both.
func TestServerMaxConnectionsCountsConnectionsPerLocalAddress(t *testing.T) {
	s := New(maxConnectionsOption(2))
	t.Cleanup(s.Stop)
	listener, err := coapNet.NewListenUDP("udp4", "0.0.0.0:0")
	require.NoError(t, err)
	t.Cleanup(func() { _ = listener.Close() })
	port := listener.LocalAddr().(*net.UDPAddr).Port
	local := func(ip byte) *net.UDPAddr { return &net.UDPAddr{IP: net.IPv4(127, 0, 0, ip), Port: port} }
	remote := testPeerAddr(9)

	first, created, err := s.getConn(listener, remote, local(1))
	require.NoError(t, err)
	require.True(t, created)
	second, created, err := s.getConn(listener, remote, local(2))
	require.NoError(t, err)
	require.True(t, created)
	require.NotSame(t, first, second)
	require.Equal(t, 2, openPeerCount(s, remote))

	// Both slots are taken by the one peer.
	_, _, err = s.getConn(listener, remote, local(3))
	require.ErrorIs(t, err, ErrMaxConnectionsReached)
	_, _, err = s.getConn(listener, testPeerAddr(10), local(1))
	require.ErrorIs(t, err, ErrMaxConnectionsReached)

	// Closing one frees one slot and moves one count to closing.
	<-getClose(first)()
	require.Equal(t, 1, openPeerCount(s, remote))
	_, created, err = s.getConn(listener, testPeerAddr(10), local(1))
	require.NoError(t, err)
	require.True(t, created)
	require.NoError(t, connInvariantsErr(s, 2))
}

// Connections closed through Conn.Close from many goroutines while others
// create connections with NewConn and OnClose callbacks are slow: the limits
// hold and, once every close has finished, the counters return to zero.
func TestServerConcurrentCloseAndNewConnWithSlowOnClose(t *testing.T) {
	const limit, workers, rounds, peers = 4, 16, 50, 6
	s, listener := newMaxConnectionsServer(t, limit)
	// What Serve sets; NewConn needs a listener.
	s.listenMutex.Lock()
	s.listen = listener
	s.listenMutex.Unlock()

	var wg sync.WaitGroup
	var admitted atomic.Int32
	for w := range workers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for r := range rounds {
				cc, err := s.NewConn(testPeerAddr((w+r)%peers + 1))
				if err != nil {
					// Refused by a limit, or the connection it found and the one
					// it created in its place were both closed by other workers.
					if !errors.Is(err, ErrMaxConnectionsReached) && !errors.Is(err, ErrClosingConnectionsLimit) &&
						!errors.Is(err, ErrPeerClosingConnectionsLimit) && err.Error() != "connection is closed" {
						assert.NoError(t, err)
						return
					}
					continue
				}
				admitted.Add(1)
				cc.AddOnClose(func() { time.Sleep(time.Millisecond) })
				// Several workers may close the same connection.
				_ = cc.Close()
				_ = cc.Close()
				assert.NoError(t, connInvariantsErr(s, limit))
			}
		}()
	}
	wg.Wait()
	require.Positive(t, admitted.Load())
	require.Eventually(t, func() bool {
		s.connsMutex.Lock()
		defer s.connsMutex.Unlock()
		return len(s.conns) == 0 && s.closingTotal == 0 && len(s.openPeers) == 0 && len(s.openHosts) == 0 && len(s.closingPeers) == 0
	}, 10*time.Second, time.Millisecond)
	require.NoError(t, connInvariantsErr(s, limit))
}
