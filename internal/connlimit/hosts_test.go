package connlimit

import (
	"io"
	"net"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	coapNet "github.com/plgd-dev/go-coap/v3/net"
	"github.com/stretchr/testify/require"
)

func TestHostOf(t *testing.T) {
	for _, tt := range []struct {
		name string
		addr net.Addr
		want string
	}{
		{name: "IPv4", addr: &net.TCPAddr{IP: net.IPv4(192, 0, 2, 1).To4(), Port: 1}, want: "192.0.2.1"},
		// As a dual-stack listener reports an IPv4 client.
		{name: "IPv4-mapped", addr: &net.TCPAddr{IP: net.ParseIP("::ffff:192.0.2.1"), Port: 2}, want: "192.0.2.1"},
		{name: "IPv6", addr: &net.UDPAddr{IP: net.ParseIP("2001:db8:0:0::1"), Port: 3}, want: "2001:db8::1"},
		// A link-local address is unique only within its zone.
		{name: "zone", addr: &net.UDPAddr{IP: net.ParseIP("fe80::1"), Port: 4, Zone: "eth0"}, want: "fe80::1%eth0"},
		{name: "no port", addr: &net.UnixAddr{Name: "/run/coap.sock", Net: "unix"}, want: "/run/coap.sock"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			require.Equal(t, tt.want, HostOf(tt.addr.String(), 0))
			require.Equal(t, tt.want, HostOf(tt.addr.String(), 128))
		})
	}
}

func TestHostOfIPv6Prefix(t *testing.T) {
	for _, tt := range []struct {
		name    string
		address string
		prefix  uint8
		want    string
	}{
		{name: "64", address: "[2001:db8:0:1:2:3:4:5]:1", prefix: 64, want: "2001:db8:0:1::/64"},
		{name: "56", address: "[2001:db8:0:1ff::1]:1", prefix: 56, want: "2001:db8:0:100::/56"},
		{name: "IPv4", address: "198.51.100.1:1", prefix: 64, want: "198.51.100.1"},
		{name: "IPv4-mapped", address: "[::ffff:192.0.2.1]:1", prefix: 64, want: "::ffff:192.0.2.1"},
		// The UDP server adds the interface to an IPv4 link-local address.
		{name: "IPv4 link-local", address: "169.254.0.1%2:1", prefix: 64, want: "169.254.0.1%2"},
		// All hosts of a link have the same prefix.
		{name: "link-local", address: "[fe80::1%eth0]:1", prefix: 64, want: "fe80::1%eth0"},
		{name: "link-local without zone", address: "[fe80::1]:1", prefix: 64, want: "fe80::1"},
		// An application may give Server.NewConn a zone that the address does not need.
		{name: "zone, not link-local", address: "[2001:db8:0:1::1%eth0]:1", prefix: 64, want: "2001:db8:0:1::/64"},
		{name: "link-local group", address: "[ff02::1%eth0]:1", prefix: 64, want: "ff02::1%eth0"},
		{name: "unique local", address: "[fd00:0:0:1::1]:1", prefix: 64, want: "fd00:0:0:1::/64"},
		{name: "no port", address: "/run/app.sock", prefix: 64, want: "/run/app.sock"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			require.Equal(t, tt.want, HostOf(tt.address, tt.prefix))
		})
	}
}

// remoteConn is one side of a pipe with a remote address that a test sets.
type remoteConn struct {
	net.Conn
	remote net.Addr
}

func (c *remoteConn) RemoteAddr() net.Addr { return c.remote }

func newRemoteConn(t *testing.T, ip string, port int) (conn *remoteConn, peer net.Conn) {
	t.Helper()
	serverSide, peer := net.Pipe()
	t.Cleanup(func() {
		_ = serverSide.Close()
		_ = peer.Close()
	})
	// Set before either side is closed: a closed pipe refuses a deadline.
	require.NoError(t, peer.SetReadDeadline(time.Now().Add(5*time.Second)))
	return &remoteConn{Conn: serverSide, remote: &net.UDPAddr{IP: net.ParseIP(ip), Port: port}}, peer
}

func requireClosed(t *testing.T, peer net.Conn) {
	t.Helper()
	_, err := peer.Read(make([]byte, 1))
	require.ErrorIs(t, err, io.EOF, "the refused connection was not closed")
}

func admit(h *Hosts, conn net.Conn) bool {
	return h.Admit(conn, h.RemoteHost(conn))
}

func acquire(h *Hosts, conn net.Conn, server *Limiter) (release func()) {
	return h.Acquire(conn, h.RemoteHost(conn), server)
}

func TestHosts(t *testing.T) {
	var reported reports
	h := NewHosts(1, 0, reported.add)
	server := New(0, reported.add)
	first, _ := newRemoteConn(t, "192.0.2.1", 1)
	require.True(t, admit(h, first))
	release := acquire(h, first, server)
	require.NotNil(t, release)

	// The host is full, whatever the port.
	second, secondPeer := newRemoteConn(t, "192.0.2.1", 2)
	require.False(t, admit(h, second))
	requireClosed(t, secondPeer)
	third, thirdPeer := newRemoteConn(t, "192.0.2.1", 3)
	require.Nil(t, acquire(h, third, server))
	requireClosed(t, thirdPeer)
	errs := reported.get()
	require.Len(t, errs, 1, "refusals are reported at most once a minute")
	require.ErrorIs(t, errs[0], coapNet.ErrMaxConnectionsPerHostReached)

	// Another host is not.
	other, _ := newRemoteConn(t, "192.0.2.2", 1)
	require.True(t, admit(h, other))
	releaseOther := acquire(h, other, server)
	require.NotNil(t, releaseOther)
	require.False(t, admit(h, hostAddrConn("192.0.2.2")))
	require.Len(t, reported.get(), 1, "refusals of all hosts together are reported at most once a minute")

	// The slot is freed for the host that took it, although the connection has
	// moved to another address since.
	first.remote = &net.UDPAddr{IP: net.ParseIP("192.0.2.3"), Port: 1}
	release()
	fourth, _ := newRemoteConn(t, "192.0.2.1", 4)
	releaseFourth := acquire(h, fourth, server)
	require.NotNil(t, releaseFourth)

	releaseFourth()
	releaseOther()
	require.Empty(t, h.active, "a host without connections is still tracked")

	// A connection without a remote address is no exception.
	require.True(t, admit(h, addrConn{}))
}

func TestHostsReportsAgainAfterAMinute(t *testing.T) {
	h := NewHosts(1, 0, nil)
	now := time.Now()
	require.True(t, h.shouldReport(now))
	require.False(t, h.shouldReport(now.Add(time.Minute-time.Nanosecond)))
	require.True(t, h.shouldReport(now.Add(time.Minute)))
}

func TestHostsZeroDisablesLimit(t *testing.T) {
	h := NewHosts(0, 0, nil)
	server := New(0, nil)
	for i := range 10 {
		conn, _ := newRemoteConn(t, "192.0.2.1", i+1)
		require.True(t, admit(h, conn))
		require.NotNil(t, acquire(h, conn, server))
	}
	require.Empty(t, h.active)
}

// addrConn is a connection of a remote address that reads and writes nothing.
type addrConn struct {
	net.Conn
	remote net.Addr
}

func (c addrConn) RemoteAddr() net.Addr { return c.remote }
func (c addrConn) Close() error         { return nil }

func hostAddrConn(ip string) addrConn {
	return addrConn{remote: &net.TCPAddr{IP: net.ParseIP(ip), Port: 1}}
}

func activeConns(l *Limiter) uint64 {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.active
}

// Handshakes of one host that complete at once take no more slots of it, and of
// the server, than its limit.
func TestHostsAcquireAtOnceTakesNoMoreThanTheLimit(t *testing.T) {
	const limit, parallel, rounds = 2, 16, 500
	for range rounds {
		h := NewHosts(limit, 0, func(error) {})
		server := New(0, func(error) {})
		var taken atomic.Uint32
		var wg sync.WaitGroup
		start := make(chan struct{})
		for range parallel {
			wg.Add(1)
			go func() {
				defer wg.Done()
				<-start
				if acquire(h, hostAddrConn("192.0.2.1"), server) != nil {
					taken.Add(1)
				}
			}()
		}
		close(start)
		wg.Wait()
		require.EqualValues(t, limit, taken.Load())
		require.EqualValues(t, limit, activeConns(server))
	}
}

// Freeing the slot of the server may let the next connection of the same host
// in, so the slot of the host is freed first.
func TestHostsReleaseFreesTheHostFirst(t *testing.T) {
	h := NewHosts(1, 0, func(error) {})
	server := New(1, func(error) {})
	release := acquire(h, hostAddrConn("192.0.2.1"), server)
	require.NotNil(t, release)

	// While this is held the slot of the server cannot be freed.
	server.mu.Lock()
	unlock := sync.OnceFunc(server.mu.Unlock)
	defer unlock()
	released := make(chan struct{})
	go func() {
		defer close(released)
		release()
	}()
	require.Eventually(t, func() bool { return admit(h, hostAddrConn("192.0.2.1")) }, 5*time.Second, time.Millisecond,
		"the slot of the host was not freed before the one of the server")
	unlock()
	<-released
	require.Zero(t, activeConns(server))
	require.Empty(t, h.active)
}
