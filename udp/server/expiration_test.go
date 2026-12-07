package server

import (
	"context"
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
	closing := make([]*client.Conn, 0, maxClosingConnsPerKey)
	for range maxClosingConnsPerKey {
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

func TestServerStopWaitsForOnCloseCallbacks(t *testing.T) {
	server := New()
	listener, err := coapNet.NewListenUDP("udp4", "127.0.0.1:0")
	require.NoError(t, err)
	defer listener.Close()
	remote := &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 12345}
	local := listener.LocalAddr().(*net.UDPAddr)
	cc, created, err := server.getConn(listener, remote, local, true)
	require.NoError(t, err)
	require.True(t, created)

	onCloseStarted := make(chan struct{})
	releaseOnClose := make(chan struct{})
	var releaseOnce sync.Once
	defer func() { releaseOnce.Do(func() { close(releaseOnClose) }) }()
	cc.AddOnClose(func() {
		close(onCloseStarted)
		<-releaseOnClose
	})

	stopped := make(chan struct{})
	go func() {
		server.Stop()
		close(stopped)
	}()
	<-onCloseStarted
	select {
	case <-stopped:
		t.Fatal("Stop returned before OnClose callbacks completed")
	case <-time.After(25 * time.Millisecond):
	}

	releaseOnce.Do(func() { close(releaseOnClose) })
	select {
	case <-stopped:
	case <-time.After(time.Second):
		t.Fatal("Stop did not return after OnClose callbacks completed")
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
	defer session.shutdown()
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
// snapshot of the connections and would not wait for the new one.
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
	<-started
	// Stop is blocked on the OnClose callback; Serve is not running.
	_, _, err = server.getConn(listener, testPeer(12346), local, true)
	require.ErrorIs(t, err, errServerShuttingDown)

	release()
	select {
	case <-stopped:
	case <-time.After(time.Second):
		t.Fatal("Stop did not return")
	}
	require.Empty(t, server.conns)
}

// When Serve ends without Stop (the listener is closed) its teardown must not
// admit connections either, neither while it waits for OnClose callbacks nor
// after it returned.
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
	require.NoError(t, server.ctx.Err(), "Serve must end without Stop")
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

// After Serve is restarted on another listener, a caller still holding the
// previous listener must not create a connection bound to it.
func TestServerRestartRejectsConnOnPreviousListener(t *testing.T) {
	server := New()
	defer server.Stop()
	served := serveForTest(t, server)
	previous := server.getListener()
	require.NoError(t, previous.Close())
	select {
	case err := <-served:
		require.NoError(t, err)
	case <-time.After(time.Second):
		t.Fatal("Serve did not return")
	}

	served = serveForTest(t, server)
	current := server.getListener()
	// The restarted server must admit connections as soon as its listener is
	// visible.
	_, err := server.NewConn(testPeer(12340))
	require.NoError(t, err)
	_, _, err = server.getConn(previous, testPeer(12345), testPeer(5683), true)
	require.ErrorIs(t, err, errServerShuttingDown)
	cc, created, err := server.getConn(current, testPeer(12345), current.LocalAddr().(*net.UDPAddr), true)
	require.NoError(t, err)
	require.True(t, created)
	require.NotNil(t, cc)

	server.Stop()
	select {
	case err = <-served:
		require.NoError(t, err)
	case <-time.After(time.Second):
		t.Fatal("restarted Serve did not return")
	}
}

// With Serve running, Stop wakes Serve, whose teardown also detaches the
// connections. Stop must still wait for the OnClose callbacks of the
// connections that were open when it was called.
func TestServerStopWithServeWaitsForOnCloseCallbacks(t *testing.T) {
	server := New()
	served := serveForTest(t, server)
	l := server.getListener()
	const n = 3
	started := make(chan int, n)
	releases := make([]chan struct{}, n)
	releaseOnce := make([]sync.Once, n)
	release := func(i int) { releaseOnce[i].Do(func() { close(releases[i]) }) }
	for i := range n {
		releases[i] = make(chan struct{})
		cc, err := server.NewConn(testPeer(12345 + i))
		require.NoError(t, err)
		cc.AddOnClose(func() {
			started <- i
			<-releases[i]
		})
	}
	defer func() {
		for i := range n {
			release(i)
		}
	}()

	// Hold listenMutex so that Stop cannot close the listener, then let Serve
	// tear down (by closing its listener) after Stop has canceled the server
	// and before Stop can go on. Serve's teardown and the periodic runner
	// remove every connection they still find; a Stop that has not taken its
	// own snapshot by then finds none and returns without waiting.
	server.listenMutex.Lock()
	stopped := make(chan struct{})
	go func() {
		server.Stop()
		close(stopped)
	}()
	require.Eventually(t, func() bool { return server.ctx.Err() != nil }, time.Second, time.Millisecond)
	require.NoError(t, l.Close())
	require.Eventually(t, func() bool {
		server.connsMutex.Lock()
		defer server.connsMutex.Unlock()
		return len(server.conns) == 0
	}, time.Second, time.Millisecond)
	server.listenMutex.Unlock()

	// The connections are closed one by one; release each callback as it
	// starts and check that Stop is still waiting.
	for range n {
		var i int
		select {
		case i = <-started:
		case <-time.After(time.Second):
			t.Fatal("OnClose callback did not start")
		}
		select {
		case <-stopped:
			t.Fatal("Stop returned before OnClose callbacks completed")
		case <-time.After(10 * time.Millisecond):
		}
		release(i)
	}
	select {
	case <-stopped:
	case <-time.After(time.Second):
		t.Fatal("Stop did not return after OnClose callbacks completed")
	}
	select {
	case err := <-served:
		require.NoError(t, err)
	case <-time.After(time.Second):
		t.Fatal("Serve did not return")
	}
}
