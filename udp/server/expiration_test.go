package server

import (
	"context"
	"errors"
	"net"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/plgd-dev/go-coap/v3/message/pool"
	coapNet "github.com/plgd-dev/go-coap/v3/net"
	"github.com/plgd-dev/go-coap/v3/udp/client"
	"github.com/stretchr/testify/require"
)

type expirationRecordingCache struct {
	sweeps atomic.Int32
}

func (*expirationRecordingCache) Load(string, *pool.Message) (bool, error) { return false, nil }
func (*expirationRecordingCache) Store(string, *pool.Message) error        { return nil }
func (c *expirationRecordingCache) CheckExpirations(time.Time)             { c.sweeps.Add(1) }

type expirationRecordingMonitor struct {
	checks  atomic.Int32
	notices atomic.Int32
	close   atomic.Bool
}

func (m *expirationRecordingMonitor) Notify() { m.notices.Add(1) }
func (m *expirationRecordingMonitor) CheckInactivity(_ time.Time, cc *client.Conn) {
	m.checks.Add(1)
	if m.close.Load() {
		_ = cc.Close()
	}
}

func TestGetConnReplacesInactiveConnection(t *testing.T) {
	server := New()
	defer server.Stop()
	listener, err := coapNet.NewListenUDP("udp4", "127.0.0.1:0")
	require.NoError(t, err)
	defer listener.Close()
	remote := &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 12345}
	local := listener.LocalAddr().(*net.UDPAddr)
	monitor := &expirationRecordingMonitor{}
	server.cfg.CreateInactivityMonitor = func() client.InactivityMonitor { return monitor }
	first, created, err := server.getConn(listener, remote, local, true)
	require.NoError(t, err)
	require.True(t, created)
	monitor.close.Store(true)
	next, created, err := server.getConn(listener, remote, local, true)
	require.NoError(t, err)
	require.True(t, created)
	require.NotSame(t, first, next)
	require.ErrorIs(t, first.Context().Err(), context.Canceled)
	require.Zero(t, monitor.notices.Load(), "closed connections must not be refreshed")
	require.NoError(t, next.Context().Err())
	<-getClose(first)()
	<-getClose(next)()
}

func TestGetConnBoundsReplacementsWhileOnCloseRuns(t *testing.T) {
	server := New()
	defer server.Stop()
	listener, err := coapNet.NewListenUDP("udp4", "127.0.0.1:0")
	require.NoError(t, err)
	defer listener.Close()
	remote := &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 12345}
	local := listener.LocalAddr().(*net.UDPAddr)

	releaseOnClose := make(chan struct{})
	var releaseOnce sync.Once
	defer func() { releaseOnce.Do(func() { close(releaseOnClose) }) }()
	closing := make([]*client.Conn, 0, maxClosingConnsPerPeer)
	for range maxClosingConnsPerPeer {
		cc, created, getErr := server.getConn(listener, remote, local, true)
		require.NoError(t, getErr)
		require.True(t, created)
		onCloseStarted := make(chan struct{})
		cc.AddOnClose(func() {
			close(onCloseStarted)
			<-releaseOnClose
		})
		require.NoError(t, cc.Close())
		// A blocked OnClose callback must not block the caller (the read loop),
		// and the peer must stay reachable while it runs.
		closeDone := getClose(cc)()
		<-onCloseStarted
		select {
		case <-closeDone:
			t.Fatal("close finished before OnClose callbacks completed")
		default:
		}
		closing = append(closing, cc)
	}

	got, created, err := server.getConn(listener, remote, local, true)
	require.ErrorIs(t, err, errConnectionClosing)
	require.Nil(t, got)
	require.False(t, created)

	otherRemote := &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 12346}
	otherConn, created, err := server.getConn(listener, otherRemote, local, true)
	require.NoError(t, err)
	require.True(t, created)
	<-getClose(otherConn)()

	releaseOnce.Do(func() { close(releaseOnClose) })
	for _, cc := range closing {
		<-getClose(cc)()
	}
	got, created, err = server.getConn(listener, remote, local, true)
	require.NoError(t, err)
	require.True(t, created)
	for _, cc := range closing {
		require.NotSame(t, cc, got)
	}
	<-getClose(got)()
}

// Stop starts the close of every connection and returns without waiting for
// OnClose callbacks; Serve waits for them.
func TestServerStopDoesNotWaitForOnCloseCallbacks(t *testing.T) {
	server := New()
	served := serveForTest(t, server)
	cc, err := server.NewConn(testPeer(12345))
	require.NoError(t, err)
	started, release := blockingOnClose(t, cc)

	stopped := make(chan struct{})
	go func() {
		server.Stop()
		close(stopped)
	}()
	select {
	case <-stopped:
	case <-time.After(5 * time.Second):
		release()
		t.Fatal("Stop waited for an OnClose callback")
	}
	waitStarted(t, started)
	select {
	case err = <-served:
		t.Fatalf("Serve returned (%v) before the OnClose callbacks finished", err)
	case <-time.After(25 * time.Millisecond):
	}
	release()
	select {
	case err = <-served:
		require.NoError(t, err)
	case <-time.After(time.Second):
		t.Fatal("Serve did not return after the OnClose callbacks finished")
	}
}

// newIdleConns creates n connections of server for distinct peers.
func newIdleConns(t *testing.T, server *Server, listener *coapNet.UDPConn, n int) []*client.Conn {
	t.Helper()
	local := listener.LocalAddr().(*net.UDPAddr)
	conns := make([]*client.Conn, 0, n)
	for i := range n {
		cc, created, err := server.getConn(listener, &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 12345 + i}, local, true)
		require.NoError(t, err)
		require.True(t, created)
		conns = append(conns, cc)
	}
	return conns
}

// When its listener fails, Serve stops the server as Stop does: it starts every
// close before it waits for any OnClose callback, so that the callbacks of
// connections that wait for each other finish.
func TestServerServeTeardownStartsEveryCloseBeforeWaiting(t *testing.T) {
	server := New()
	defer server.Stop()
	served := serveForTest(t, server)
	listener := server.getListener()
	conns := newIdleConns(t, server, listener, 2)
	started := []chan struct{}{make(chan struct{}), make(chan struct{})}
	finished := []chan bool{make(chan bool, 1), make(chan bool, 1)} // whether the other callback had started
	for i, cc := range conns {
		cc.AddOnClose(func() {
			close(started[i])
			select {
			case <-started[1-i]:
				finished[i] <- true
			case <-time.After(10 * time.Second):
				finished[i] <- false
			}
		})
	}
	require.NoError(t, listener.Close())
	select {
	case err := <-served:
		require.NoError(t, err)
	case <-time.After(5 * time.Second):
		serveErr := <-served
		t.Fatalf("Serve waited for an OnClose callback before starting the other close (Serve returned %v)", serveErr)
	}
	require.Error(t, server.ctx.Err(), "Serve's teardown must stop the server")
	for i := range conns {
		select {
		case ok := <-finished[i]:
			require.True(t, ok, "an OnClose callback did not see the other one start")
		default:
			t.Fatal("Serve returned before the OnClose callbacks finished")
		}
	}
}

// Stop may be called from an OnClose callback. While a connection closed before
// Stop was called still runs its OnClose callbacks, Stop waits for none: the
// caller may be one of them, and the callbacks of the connections that Stop
// closes may wait for it. Serve still waits for all of them.
func TestServerStopFromOnCloseDoesNotWaitForDependentOnClose(t *testing.T) {
	server := New()
	served := serveForTest(t, server)
	conns := newIdleConns(t, server, server.getListener(), 2)
	first, other := conns[0], conns[1]

	firstDone := make(chan struct{})
	stopReturned := make(chan bool, 1)
	first.AddOnClose(func() {
		defer close(firstDone)
		returned := make(chan struct{})
		go func() {
			server.Stop()
			close(returned)
		}()
		select {
		case <-returned:
			stopReturned <- true
		case <-time.After(5 * time.Second):
			// Returning lets the other callback, and so Stop, finish.
			stopReturned <- false
		}
	})
	otherSawFirstDone := make(chan bool, 1)
	other.AddOnClose(func() {
		select {
		case <-firstDone:
			otherSawFirstDone <- true
		case <-time.After(10 * time.Second):
			otherSawFirstDone <- false
		}
	})

	// The first connection closes before Stop, for example after expiring.
	require.NoError(t, first.Close())
	require.True(t, <-stopReturned, "Stop called from an OnClose callback waited for a callback that waits for the caller")
	select {
	case err := <-served:
		require.NoError(t, err)
	case <-time.After(5 * time.Second):
		t.Fatal("Serve did not return after Stop")
	}
	select {
	case ok := <-otherSawFirstDone:
		require.True(t, ok, "the other OnClose callback did not see the first one finish")
	default:
		t.Fatal("Serve returned before the OnClose callbacks finished")
	}
}

func serveForTest(t *testing.T, server *Server) <-chan error {
	t.Helper()
	listener, err := coapNet.NewListenUDP("udp4", "127.0.0.1:0")
	require.NoError(t, err)
	t.Cleanup(func() { _ = listener.Close() })
	served := make(chan error, 1)
	go func() { served <- server.Serve(listener) }()
	<-server.serverStartedChan
	return served
}

func TestServerServeWaitsForOnCloseStartedBeforeStop(t *testing.T) {
	server := New()
	served := serveForTest(t, server)
	cc, err := server.NewConn(&net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 12345})
	require.NoError(t, err)

	onCloseStarted := make(chan struct{})
	releaseOnClose := make(chan struct{})
	var releaseOnce sync.Once
	defer func() { releaseOnce.Do(func() { close(releaseOnClose) }) }()
	cc.AddOnClose(func() {
		close(onCloseStarted)
		<-releaseOnClose
	})
	// The close starts before Stop, so the connection is no longer in the
	// snapshot Stop takes.
	require.NoError(t, cc.Close())
	getClose(cc)()
	<-onCloseStarted

	server.Stop()
	select {
	case err = <-served:
		t.Fatalf("Serve returned (%v) before OnClose callbacks completed", err)
	case <-time.After(25 * time.Millisecond):
	}

	releaseOnce.Do(func() { close(releaseOnClose) })
	select {
	case err = <-served:
		require.NoError(t, err)
	case <-time.After(time.Second):
		t.Fatal("Serve did not return after OnClose callbacks completed")
	}
}

func TestServerStopFromOnCloseDoesNotDeadlock(t *testing.T) {
	server := New()
	served := serveForTest(t, server)
	conns := make([]*client.Conn, 0, 2)
	for _, port := range []int{12345, 12346} {
		cc, err := server.NewConn(&net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: port})
		require.NoError(t, err)
		conns = append(conns, cc)
	}
	stopped := make(chan struct{})
	conns[0].AddOnClose(func() {
		server.Stop()
		close(stopped)
	})

	require.NoError(t, conns[0].Close())
	getClose(conns[0])()
	select {
	case <-stopped:
	case <-time.After(time.Second):
		t.Fatal("Stop called from OnClose did not return")
	}
	select {
	case err := <-served:
		require.NoError(t, err)
	case <-time.After(time.Second):
		t.Fatal("Serve did not return")
	}
	require.ErrorIs(t, conns[1].Context().Err(), context.Canceled)
}

func TestGetConnOnlyChecksInactivity(t *testing.T) {
	server := New()
	defer server.Stop()
	remote := &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 12345}
	local := &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 5683}
	session := NewSession(context.Background(), context.Background(), nil, remote, 1024, 1024, false)
	defer session.shutdown(nil)
	defer session.Close()
	cache := &expirationRecordingCache{}
	monitor := &expirationRecordingMonitor{}
	cfg := client.DefaultConfig
	cfg.BlockwiseEnable = false
	cc := client.NewConnWithOpts(session, &cfg,
		client.WithResponseMessageCache(cache), client.WithInactivityMonitor(monitor))
	server.conns[getConnKey(remote, local)] = cc

	for range 100 {
		got, created, err := server.getConn(nil, remote, local, true)
		require.NoError(t, err)
		require.Same(t, cc, got)
		require.False(t, created)
	}
	require.Equal(t, int32(100), monitor.checks.Load())
	require.Equal(t, int32(100), monitor.notices.Load())
	require.Zero(t, cache.sweeps.Load())

	server.handleInactivityMonitors(time.Now())
	require.Equal(t, int32(101), monitor.checks.Load())
	require.Equal(t, int32(1), cache.sweeps.Load())
}

// Serve must not return while a close detached by a concurrent Stop is still
// running its OnClose callback, even if that close has not started yet when
// Serve begins waiting.
func TestServerServeWaitsForClosesDetachedByStop(t *testing.T) {
	server := New()
	served := serveForTest(t, server)
	const n = 3
	started := make(chan int, n)
	release := make([]chan struct{}, n)
	releaseOnce := make([]sync.Once, n)
	releaseConn := func(i int) { releaseOnce[i].Do(func() { close(release[i]) }) }
	for i := range n {
		release[i] = make(chan struct{})
		cc, err := server.NewConn(&net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 12345 + i})
		require.NoError(t, err)
		cc.AddOnClose(func() {
			started <- i
			<-release[i]
		})
	}
	defer func() {
		for i := range n {
			releaseConn(i)
		}
	}()

	go server.Stop()
	// Stop closes the detached connections one by one; release each callback
	// as it starts and check that Serve keeps waiting for the remaining ones.
	for range n {
		var i int
		select {
		case i = <-started:
		case <-time.After(time.Second):
			t.Fatal("OnClose callback did not start")
		}
		select {
		case err := <-served:
			t.Fatalf("Serve returned (%v) before all OnClose callbacks completed", err)
		case <-time.After(10 * time.Millisecond):
		}
		releaseConn(i)
	}
	select {
	case err := <-served:
		require.NoError(t, err)
	case <-time.After(time.Second):
		t.Fatal("Serve did not return after OnClose callbacks completed")
	}
}

func blockingOnClose(t *testing.T, cc *client.Conn) (started <-chan struct{}, release func()) {
	t.Helper()
	onCloseStarted := make(chan struct{})
	releaseOnClose := make(chan struct{})
	var releaseOnce sync.Once
	release = func() { releaseOnce.Do(func() { close(releaseOnClose) }) }
	t.Cleanup(release)
	cc.AddOnClose(func() {
		close(onCloseStarted)
		<-releaseOnClose
	})
	return onCloseStarted, release
}

func testPeer(port int) *net.UDPAddr {
	return &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: port}
}

// Once Stop is called, no connection may be created: Stop already took its
// snapshot of the connections, and the server cannot serve again.
func TestServerStopRejectsNewConn(t *testing.T) {
	server := New()
	listener, err := coapNet.NewListenUDP("udp4", "127.0.0.1:0")
	require.NoError(t, err)
	defer listener.Close()
	local := listener.LocalAddr().(*net.UDPAddr)
	cc, created, err := server.getConn(listener, testPeer(12345), local, true)
	require.NoError(t, err)
	require.True(t, created)
	started, release := blockingOnClose(t, cc)

	stopped := make(chan struct{})
	go func() {
		server.Stop()
		close(stopped)
	}()
	select {
	case <-stopped:
	case <-time.After(5 * time.Second):
		release()
		<-stopped
		t.Fatal("Stop waited for an OnClose callback")
	}
	waitStarted(t, started)
	_, _, err = server.getConn(listener, testPeer(12346), local, true)
	require.ErrorIs(t, err, errServerShuttingDown)
	release()
	<-getClose(cc)()
	_, _, err = server.getConn(listener, testPeer(12347), local, true)
	require.ErrorIs(t, err, errServerShuttingDown)
	require.Empty(t, server.conns)
}

// When Serve ends without Stop (the listener is closed) its teardown stops the
// server, which admits no connection, neither while Serve waits for OnClose
// callbacks nor after it returned.
func TestServerServeTeardownRejectsNewConn(t *testing.T) {
	server := New()
	defer server.Stop()
	var created atomic.Int32
	server.cfg.OnNewConn = func(*client.Conn) { created.Add(1) }
	served := serveForTest(t, server)
	l := server.getListener()
	cc, err := server.NewConn(testPeer(12345))
	require.NoError(t, err)
	require.Equal(t, int32(1), created.Load())
	started, release := blockingOnClose(t, cc)

	require.NoError(t, l.Close())
	<-started
	require.Error(t, server.ctx.Err(), "Serve's teardown must stop the server")
	_, _, err = server.getConn(l, testPeer(12346), nil, true)
	require.ErrorIs(t, err, errServerShuttingDown)

	release()
	select {
	case err = <-served:
		require.NoError(t, err)
	case <-time.After(time.Second):
		t.Fatal("Serve did not return")
	}
	// A caller that obtained the listener before the teardown.
	_, _, err = server.getConn(l, testPeer(12347), testPeer(5683), true)
	require.ErrorIs(t, err, errServerShuttingDown)
	require.Equal(t, int32(1), created.Load())
	require.Empty(t, server.conns)
}

// A server serves once: a second Serve, whether the first one still runs or
// has returned, and a Serve after Stop return ErrServerClosed.
func TestServerServesOnce(t *testing.T) {
	newListener := func(t *testing.T) *coapNet.UDPConn {
		t.Helper()
		l, err := coapNet.NewListenUDP("udp4", "127.0.0.1:0")
		require.NoError(t, err)
		t.Cleanup(func() { _ = l.Close() })
		return l
	}
	t.Run("second Serve while serving", func(t *testing.T) {
		server := New()
		served := serveForTest(t, server)
		require.ErrorIs(t, server.Serve(newListener(t)), ErrServerClosed)
		// The refused Serve must leave the running one untouched.
		require.NoError(t, server.ctx.Err())
		require.NotNil(t, server.getListener())
		_, err := server.NewConn(testPeer(12345))
		require.NoError(t, err)
		select {
		case err = <-served:
			t.Fatalf("the running Serve returned %v", err)
		default:
		}
		server.Stop()
		require.NoError(t, <-served)
	})
	t.Run("Serve after Serve returned", func(t *testing.T) {
		server := New()
		served := serveForTest(t, server)
		require.NoError(t, server.getListener().Close())
		require.NoError(t, <-served)
		require.ErrorIs(t, server.Serve(newListener(t)), ErrServerClosed)
		_, err := server.NewConn(testPeer(12345))
		require.Error(t, err)
	})
	t.Run("Serve after Stop", func(t *testing.T) {
		server := New()
		server.Stop()
		require.ErrorIs(t, server.Serve(newListener(t)), ErrServerClosed)
	})
}

func waitStarted(t *testing.T, started <-chan struct{}) {
	t.Helper()
	select {
	case <-started:
	case <-time.After(time.Second):
		t.Fatal("OnClose callback did not start")
	}
}

func closingTotal(s *Server) int {
	s.connsMutex.Lock()
	defer s.connsMutex.Unlock()
	return s.closingTotal
}

// Connections of distinct peers whose OnClose callbacks are blocked must not
// accumulate without a bound: new peers are refused while existing
// connections keep being served, and admission resumes once callbacks return.
func TestServerBoundsClosingConnsAcrossPeers(t *testing.T) {
	server := New()
	defer server.Stop()
	var reported atomic.Int32
	server.cfg.Errors = func(err error) {
		if errors.Is(err, ErrClosingConnectionsLimit) {
			reported.Add(1)
		}
	}
	server.maxClosingConns = 2
	listener, err := coapNet.NewListenUDP("udp4", "127.0.0.1:0")
	require.NoError(t, err)
	defer listener.Close()
	local := listener.LocalAddr().(*net.UDPAddr)

	releases := make([]func(), 0, 2)
	for i := range 2 {
		cc, created, connErr := server.getConn(listener, testPeer(12345+i), local, true)
		require.NoError(t, connErr)
		require.True(t, created)
		started, release := blockingOnClose(t, cc)
		releases = append(releases, release)
		server.closeConnection(cc)
		waitStarted(t, started)
		// Repeated close calls (read loop retries, periodic runner) count once.
		getClose(cc)()
		require.Equal(t, i+1, closingTotal(server))
	}
	_, created, err := server.getConn(listener, testPeer(12400), local, true)
	require.ErrorIs(t, err, ErrClosingConnectionsLimit)
	require.False(t, created)
	// A refused peer leaves no state behind, in particular no pinned
	// message-ID sequence.
	server.connsMutex.Lock()
	_, tracked := server.messageIDs.entries[getEndpointKey(testPeer(12400))]
	server.connsMutex.Unlock()
	require.False(t, tracked)

	// A peer whose previous connection is still closing may reconnect.
	reconnected, reconnectCreated, reconnectErr := server.getConn(listener, testPeer(12345), local, true)
	require.NoError(t, reconnectErr)
	require.True(t, reconnectCreated)
	require.NotNil(t, reconnected)

	// Refusals are reported at most once per minute, independently of
	// message-ID cache overflow warnings.
	require.True(t, server.shouldReportMIDOverflow(time.Now()))
	server.reportGetConnError(testPeer(12400), err)
	server.reportGetConnError(testPeer(12401), err)
	require.Equal(t, int32(1), reported.Load())

	releases[0]()
	require.Eventually(t, func() bool { return closingTotal(server) == 1 }, time.Second, time.Millisecond)
	_, created, err = server.getConn(listener, testPeer(12400), local, true)
	require.NoError(t, err)
	require.True(t, created)
	releases[1]()
	require.Eventually(t, func() bool { return closingTotal(server) == 0 }, time.Second, time.Millisecond)
}

// Existing connections keep being served while the closing limit is reached.
func TestServerClosingConnsLimitKeepsExistingConns(t *testing.T) {
	server := New()
	defer server.Stop()
	server.maxClosingConns = 1
	listener, err := coapNet.NewListenUDP("udp4", "127.0.0.1:0")
	require.NoError(t, err)
	defer listener.Close()
	local := listener.LocalAddr().(*net.UDPAddr)

	kept, created, err := server.getConn(listener, testPeer(12345), local, true)
	require.NoError(t, err)
	require.True(t, created)
	closed, _, err := server.getConn(listener, testPeer(12346), local, true)
	require.NoError(t, err)
	started, release := blockingOnClose(t, closed)
	defer release()
	// A close started outside the server (Conn.Close) is counted without
	// waiting for the periodic runner.
	require.NoError(t, closed.Close())
	waitStarted(t, started)
	require.Equal(t, 1, closingTotal(server))

	got, created, err := server.getConn(listener, testPeer(12345), local, true)
	require.NoError(t, err)
	require.False(t, created)
	require.Same(t, kept, got)
	_, _, err = server.getConn(listener, testPeer(12347), local, true)
	require.ErrorIs(t, err, ErrClosingConnectionsLimit)
}

// A flood of malformed datagrams from distinct sources creates connections
// that are closed at once; with blocked OnClose callbacks it must stop at the
// limit, without help from the periodic runner.
func TestServerMalformedFloodRespectsClosingConnsLimit(t *testing.T) {
	const limit = 4
	server := New()
	server.cfg.PeriodicRunner = func(func(time.Time) bool) {}
	var created atomic.Int32
	var releasesMu sync.Mutex
	var releases []func()
	server.cfg.OnNewConn = func(cc *client.Conn) {
		created.Add(1)
		_, release := blockingOnClose(t, cc)
		releasesMu.Lock()
		releases = append(releases, release)
		releasesMu.Unlock()
	}
	server.cfg.Errors = func(error) {}
	server.maxClosingConns = limit
	served := serveForTest(t, server)
	defer func() {
		// Serve waits for every started OnClose callback before it returns.
		releasesMu.Lock()
		for _, release := range releases {
			release()
		}
		releasesMu.Unlock()
		server.Stop()
		select {
		case err := <-served:
			require.NoError(t, err)
		case <-time.After(time.Second):
			t.Error("Serve did not return")
		}
	}()
	addr := server.getListener().LocalAddr().String()

	for i := range 3 * limit {
		// Keep every socket open so each datagram has its own source port; a
		// reused port would be a reconnect of a closing peer, which may bypass
		// the limit.
		c, err := net.Dial("udp4", addr)
		require.NoError(t, err)
		t.Cleanup(func() { _ = c.Close() })
		// CON GET with the reserved option delta 15: malformed.
		_, err = c.Write([]byte{0x40, 0x01, 0x00, byte(i), 0xf0})
		require.NoError(t, err)
	}
	require.Eventually(t, func() bool { return closingTotal(server) == limit }, time.Second, time.Millisecond)
	require.Never(t, func() bool { return created.Load() > limit || closingTotal(server) > limit }, 200*time.Millisecond, 5*time.Millisecond)
	require.Equal(t, int32(limit), created.Load())
}

// The read loop closes a connection through closeConnection; it must start the
// server-side close synchronously, so the connection is counted against
// maxClosingConns before the next datagram can be admitted.
func TestCloseConnectionStartsServerCloseSynchronously(t *testing.T) {
	server := New()
	defer server.Stop()
	remote := testPeer(12345)
	session := NewSession(context.Background(), context.Background(), nil, remote, 1024, 1024, false)
	defer session.shutdown(nil)
	cfg := client.DefaultConfig
	cfg.BlockwiseEnable = false
	cc := client.NewConnWithOpts(session, &cfg)
	var calls atomic.Int32
	done := make(chan struct{})
	close(done)
	cc.SetContextValue(closeKey, func() <-chan struct{} {
		calls.Add(1)
		return done
	})
	server.closeConnection(cc)
	require.Equal(t, int32(1), calls.Load())
}

// A connection created by NewConn on a wildcard listener is keyed by the
// wildcard local address while the peer's datagrams carry the concrete one;
// the peer must still count as reconnecting while that connection closes.
func TestServerClosingConnsLimitAllowsReconnectFromWildcardConn(t *testing.T) {
	server := New()
	defer server.Stop()
	server.maxClosingConns = 1
	listener, err := coapNet.NewListenUDP("udp4", "0.0.0.0:0")
	require.NoError(t, err)
	defer listener.Close()
	port := listener.LocalAddr().(*net.UDPAddr).Port

	cc, created, err := server.getConn(listener, testPeer(12345), nil, true)
	require.NoError(t, err)
	require.True(t, created)
	started, release := blockingOnClose(t, cc)
	defer release()
	server.closeConnection(cc)
	waitStarted(t, started)
	require.Equal(t, 1, closingTotal(server))

	concrete := &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: port}
	_, created, err = server.getConn(listener, testPeer(12345), concrete, true)
	require.NoError(t, err)
	require.True(t, created)
	_, _, err = server.getConn(listener, testPeer(12346), concrete, true)
	require.ErrorIs(t, err, ErrClosingConnectionsLimit)
}

func TestServerClosingConnsSharesWildcardPeerBudget(t *testing.T) {
	server := New()
	defer server.Stop()
	server.maxClosingConns = 10
	listener, err := coapNet.NewListenUDP("udp4", "0.0.0.0:0")
	require.NoError(t, err)
	defer listener.Close()
	port := listener.LocalAddr().(*net.UDPAddr).Port

	remote := testPeer(12345)
	wildcardConn, created, err := server.getConn(listener, remote, nil, true)
	require.NoError(t, err)
	require.True(t, created)
	wildcardStarted, releaseWildcard := blockingOnClose(t, wildcardConn)
	defer releaseWildcard()
	server.closeConnection(wildcardConn)
	waitStarted(t, wildcardStarted)

	concrete1 := &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: port}
	concreteConn, created, err := server.getConn(listener, remote, concrete1, true)
	require.NoError(t, err)
	require.True(t, created)
	concreteStarted, releaseConcrete := blockingOnClose(t, concreteConn)
	defer releaseConcrete()
	server.closeConnection(concreteConn)
	waitStarted(t, concreteStarted)

	concrete2 := &net.UDPAddr{IP: net.IPv4(127, 0, 0, 2), Port: port}
	_, created, err = server.getConn(listener, remote, concrete2, true)
	require.ErrorIs(t, err, errConnectionClosing)
	require.False(t, created)

	releaseConcrete()
	require.Eventually(t, func() bool {
		server.connsMutex.Lock()
		defer server.connsMutex.Unlock()
		return server.closingPeers[getEndpointKey(remote)] == 1
	}, time.Second, time.Millisecond)
	_, created, err = server.getConn(listener, remote, concrete2, true)
	require.NoError(t, err)
	require.True(t, created)
}

// At the server-wide limit a peer whose previous connection is still closing
// and that has no other open connection gets one replacement, whatever local
// address it arrives on, so admissions at the limit never take its closing and
// open connections together beyond maxClosingConnsPerPeer.
func TestServerClosingConnsLimitAdmitsOneReplacementPerPeer(t *testing.T) {
	server := New()
	defer server.Stop()
	server.maxClosingConns = 1
	listener, err := coapNet.NewListenUDP("udp4", "0.0.0.0:0")
	require.NoError(t, err)
	defer listener.Close()
	port := listener.LocalAddr().(*net.UDPAddr).Port
	local := func(last byte) *net.UDPAddr {
		return &net.UDPAddr{IP: net.IPv4(127, 0, 0, last), Port: port}
	}
	remote := testPeer(12345)

	first, created, err := server.getConn(listener, remote, local(1), true)
	require.NoError(t, err)
	require.True(t, created)
	firstStarted, releaseFirst := blockingOnClose(t, first)
	server.closeConnection(first)
	waitStarted(t, firstStarted)
	_, _, err = server.getConn(listener, testPeer(12346), local(1), true)
	require.ErrorIs(t, err, ErrClosingConnectionsLimit)

	replacement, created, err := server.getConn(listener, remote, local(2), true)
	require.NoError(t, err)
	require.True(t, created)
	got, created, err := server.getConn(listener, remote, local(2), true)
	require.NoError(t, err)
	require.False(t, created)
	require.Same(t, replacement, got)
	// No second replacement on another local address: it could later close
	// together with the first one.
	_, created, err = server.getConn(listener, remote, local(3), true)
	require.ErrorIs(t, err, ErrClosingConnectionsLimit)
	require.False(t, created)
	// A datagram to the wildcard address continues on the replacement.
	got, created, err = server.getConn(listener, remote, nil, true)
	require.NoError(t, err)
	require.False(t, created)
	require.Same(t, replacement, got)

	replacementStarted, releaseReplacement := blockingOnClose(t, replacement)
	server.closeConnection(replacement)
	waitStarted(t, replacementStarted)
	_, _, err = server.getConn(listener, remote, local(3), true)
	require.ErrorIs(t, err, errConnectionClosing)

	// Once one of its closes finishes, the peer may get a replacement again.
	releaseFirst()
	require.Eventually(t, func() bool { return closingTotal(server) == 1 }, time.Second, time.Millisecond)
	again, created, err := server.getConn(listener, remote, local(3), true)
	require.NoError(t, err)
	require.True(t, created)

	// The per-peer counts are dropped once the peer's connections are closed.
	releaseReplacement()
	server.closeConnection(again)
	require.Eventually(t, func() bool {
		server.connsMutex.Lock()
		defer server.connsMutex.Unlock()
		return server.closingTotal == 0 && len(server.closingPeers) == 0 && len(server.openPeers) == 0
	}, time.Second, time.Millisecond)
}

// Stop closes the listener even when Serve, woken by Stop, finishes its
// teardown (which forgets the listener) before Stop gets to the listener.
func TestServerStopClosesListenerWhenServeEndsFirst(t *testing.T) {
	for range 50 {
		server := New()
		listener, err := coapNet.NewListenUDP("udp4", "127.0.0.1:0")
		require.NoError(t, err)
		served := make(chan error, 1)
		go func() { served <- server.Serve(listener) }()
		<-server.serverStartedChan
		server.Stop()
		require.NoError(t, <-served)
		// The port can be bound again only once the listener is closed.
		rebound, err := net.ListenUDP("udp4", listener.LocalAddr().(*net.UDPAddr))
		_ = listener.Close()
		require.NoError(t, err, "Stop left the listener open")
		require.NoError(t, rebound.Close())
	}
}

// Stop may be called again, also concurrently from an OnClose callback of a
// connection the first Stop closes: only the first one closes the listener,
// and none reports an error for it.
func TestServerRepeatedStopFromOnCloseClosesListenerOnce(t *testing.T) {
	server := New()
	var errs []error
	var errsMu sync.Mutex
	server.cfg.Errors = func(err error) {
		errsMu.Lock()
		defer errsMu.Unlock()
		errs = append(errs, err)
	}
	served := serveForTest(t, server)
	listener := server.getListener()
	cc, err := server.NewConn(testPeer(12345))
	require.NoError(t, err)
	stoppedFromOnClose := make(chan struct{})
	cc.AddOnClose(func() {
		server.Stop()
		close(stoppedFromOnClose)
	})

	server.Stop()
	server.Stop()
	select {
	case <-stoppedFromOnClose:
	case <-time.After(5 * time.Second):
		t.Fatal("Stop called from OnClose did not return")
	}
	select {
	case err = <-served:
		require.NoError(t, err)
	case <-time.After(5 * time.Second):
		t.Fatal("Serve did not return")
	}
	rebound, err := net.ListenUDP("udp4", listener.LocalAddr().(*net.UDPAddr))
	require.NoError(t, err, "Stop left the listener open")
	require.NoError(t, rebound.Close())
	errsMu.Lock()
	defer errsMu.Unlock()
	require.Empty(t, errs)
}

// Whichever of concurrent Stop calls returns, the listener is closed by then.
func TestServerConcurrentStopReturnsAfterListenerClosed(t *testing.T) {
	var rebindMu sync.Mutex
	for range 50 {
		server := New()
		served := serveForTest(t, server)
		listener := server.getListener()
		addr := listener.LocalAddr().(*net.UDPAddr)
		const callers = 4
		start := make(chan struct{})
		open := make(chan error, callers)
		var wg sync.WaitGroup
		for range callers {
			wg.Add(1)
			go func() {
				defer wg.Done()
				<-start
				server.Stop()
				// The port can be bound again only once the listener is closed.
				rebindMu.Lock()
				defer rebindMu.Unlock()
				rebound, err := net.ListenUDP("udp4", addr)
				if err != nil {
					open <- err
					return
				}
				_ = rebound.Close()
			}()
		}
		close(start)
		wg.Wait()
		close(open)
		for err := range open {
			require.NoError(t, err, "a Stop returned while the listener was still open")
		}
		require.NoError(t, <-served)
	}
}

// However Serve ends, including on a read error that leaves the socket open,
// it closes the listener it accepted; a refused Serve leaves its listener alone.
func TestServerServeClosesAcceptedListenerOnReadError(t *testing.T) {
	server := New()
	defer server.Stop()
	raw, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	require.NoError(t, err)
	addr := raw.LocalAddr().(*net.UDPAddr)
	listener := coapNet.NewUDPConn("udp4", raw)
	defer listener.Close()
	require.NoError(t, raw.SetReadDeadline(time.Now().Add(-time.Second)))
	served := make(chan error, 1)
	go func() { served <- server.Serve(listener) }()
	select {
	case err = <-served:
		require.Error(t, err)
	case <-time.After(5 * time.Second):
		t.Fatal("Serve did not return on the read error")
	}
	rebound, err := net.ListenUDP("udp4", addr)
	require.NoError(t, err, "Serve left the listener open")
	require.NoError(t, rebound.Close())

	refused, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	require.NoError(t, err)
	defer refused.Close()
	require.ErrorIs(t, server.Serve(coapNet.NewUDPConn("udp4", refused)), ErrServerClosed)
	_, err = net.ListenUDP("udp4", refused.LocalAddr().(*net.UDPAddr))
	require.Error(t, err, "a refused Serve closed its listener")
}

// A connection's session can shut down from two goroutines: the Run of a
// connection that owns its socket returning, and the server-side close. The
// later one must not finish before the OnClose callbacks that the earlier one
// runs have returned, so the server does not count the close as done while a
// callback still runs.
func TestSessionShutdownWaitsForConcurrentCall(t *testing.T) {
	for range 20 {
		server := New()
		listener, err := coapNet.NewListenUDP("udp4", "127.0.0.1:0")
		require.NoError(t, err)
		cc, created, err := server.getConn(listener, testPeer(12345), listener.LocalAddr().(*net.UDPAddr), true)
		require.NoError(t, err)
		require.True(t, created)
		session, ok := cc.Session().(*Session)
		require.True(t, ok)
		started, release := blockingOnClose(t, cc)
		// What Run does when it returns. Run itself would block on the shared
		// listener, which ignores the session context while it reads.
		ranShutdown := make(chan struct{})
		go func() {
			defer close(ranShutdown)
			session.shutdown(cc.StopReceivedMessageProcessing)
		}()
		waitStarted(t, started)

		require.NoError(t, cc.Close())
		closeDone := getClose(cc)()
		select {
		case <-closeDone:
			t.Fatal("the server-side close finished while an OnClose callback still ran")
		case <-time.After(10 * time.Millisecond):
		}
		require.Equal(t, 1, closingTotal(server))
		release()
		for _, done := range []<-chan struct{}{closeDone, ranShutdown} {
			select {
			case <-done:
			case <-time.After(5 * time.Second):
				t.Fatal("a shutdown did not finish")
			}
		}
		require.Zero(t, closingTotal(server))
		server.Stop()
		require.NoError(t, listener.Close())
	}
}
