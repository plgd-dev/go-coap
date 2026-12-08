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

	first, created, err := s.getConn(listener, testPeerAddr(2), local, true)
	require.NoError(t, err)
	require.True(t, created)

	// Not idle long enough yet.
	_, _, err = s.getConn(listener, testPeerAddr(3), local, true)
	require.ErrorIs(t, err, ErrMaxConnectionsReached)

	time.Sleep(2 * idle)
	second, created, err := s.getConn(listener, testPeerAddr(3), local, true)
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
	_, _, err := s.getConn(listener, testPeerAddr(2), local, true)
	require.NoError(t, err)
	time.Sleep(20 * time.Millisecond)
	_, _, err = s.getConn(listener, testPeerAddr(3), local, true)
	require.ErrorIs(t, err, ErrMaxConnectionsReached)
}

// The connection that has received a datagram least recently is evicted.
func TestServerEvictsLeastRecentlyActiveConnection(t *testing.T) {
	const idle = 50 * time.Millisecond
	s := New(maxConnectionsOption(2), evictIdleConnectionsOption(idle))
	t.Cleanup(s.Stop)
	listener, local := newEvictionListener(t)

	a, _, err := s.getConn(listener, testPeerAddr(2), local, true)
	require.NoError(t, err)
	b, _, err := s.getConn(listener, testPeerAddr(3), local, true)
	require.NoError(t, err)
	time.Sleep(2 * idle)
	// A datagram from a makes b the least recently active.
	again, created, err := s.getConn(listener, testPeerAddr(2), local, true)
	require.NoError(t, err)
	require.False(t, created)
	require.Same(t, a, again)

	_, created, err = s.getConn(listener, testPeerAddr(4), local, true)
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

	first, _, err := s.getConn(listener, testPeerAddr(2), local, true)
	require.NoError(t, err)
	time.Sleep(2 * idle)
	session, ok := first.Session().(*Session)
	require.True(t, ok)
	session.lastWrite.Store(time.Now().UnixNano())

	_, _, err = s.getConn(listener, testPeerAddr(3), local, true)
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
