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
	getClose(next)()
}

func TestGetConnWaitsForOnNewConn(t *testing.T) {
	server := New()
	listener, err := coapNet.NewListenUDP("udp4", "127.0.0.1:0")
	require.NoError(t, err)
	defer listener.Close()
	remote := &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 12345}
	local := listener.LocalAddr().(*net.UDPAddr)
	onNewConnStarted := make(chan struct{})
	releaseOnNewConn := make(chan struct{})
	var releaseOnce sync.Once
	server.cfg.OnNewConn = func(*client.Conn) {
		close(onNewConnStarted)
		<-releaseOnNewConn
	}
	defer func() {
		releaseOnce.Do(func() { close(releaseOnNewConn) })
		server.Stop()
	}()

	type result struct {
		conn    *client.Conn
		created bool
		err     error
	}
	results := make(chan result, 2)
	go func() {
		conn, created, err := server.getConn(listener, remote, local, true)
		results <- result{conn: conn, created: created, err: err}
	}()
	<-onNewConnStarted

	go func() {
		conn, created, err := server.getConn(listener, remote, local, true)
		results <- result{conn: conn, created: created, err: err}
	}()
	select {
	case got := <-results:
		t.Fatalf("connection lookup returned before OnNewConn completed: %+v", got)
	case <-time.After(25 * time.Millisecond):
	}

	releaseOnce.Do(func() { close(releaseOnNewConn) })
	first, second := <-results, <-results
	require.NoError(t, first.err)
	require.NoError(t, second.err)
	require.Same(t, first.conn, second.conn)
	require.NotEqual(t, first.created, second.created, "only one lookup should create the connection")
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

func TestGetConnRecreatesConnectionClosedByOnNewConn(t *testing.T) {
	server := New()
	listener, err := coapNet.NewListenUDP("udp4", "127.0.0.1:0")
	require.NoError(t, err)
	defer listener.Close()
	remote := &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 12345}
	local := listener.LocalAddr().(*net.UDPAddr)
	onNewConnStarted := make(chan struct{}, 2)
	releaseOnNewConn := make(chan struct{})
	var calls atomic.Int32
	server.cfg.OnNewConn = func(cc *client.Conn) {
		if calls.Add(1) > 1 {
			return
		}
		onNewConnStarted <- struct{}{}
		<-releaseOnNewConn
		require.NoError(t, cc.Close())
	}
	defer server.Stop()

	type result struct {
		conn    *client.Conn
		created bool
		err     error
	}
	results := make(chan result, 2)
	go func() {
		conn, created, err := server.getConn(listener, remote, local, false)
		results <- result{conn: conn, created: created, err: err}
	}()
	<-onNewConnStarted
	go func() {
		conn, created, err := server.getConn(listener, remote, local, true)
		results <- result{conn: conn, created: created, err: err}
	}()
	select {
	case got := <-results:
		t.Fatalf("connection lookup returned before OnNewConn completed: %+v", got)
	case <-time.After(25 * time.Millisecond):
	}
	close(releaseOnNewConn)

	first, second := <-results, <-results
	if first.err == nil {
		first, second = second, first
	}
	require.Error(t, first.err, "connection closed by OnNewConn must not be returned")
	require.NoError(t, second.err)
	require.True(t, second.created, "waiting lookup should create a fresh connection")
	require.NoError(t, second.conn.Context().Err())
	require.Equal(t, int32(2), calls.Load())
}
