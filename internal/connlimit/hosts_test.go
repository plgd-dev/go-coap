package connlimit

import (
	"io"
	"net"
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
			require.Equal(t, tt.want, HostOf(tt.addr.String()))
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

func TestHosts(t *testing.T) {
	var reported reports
	h := NewHosts(1, reported.add)
	first, _ := newRemoteConn(t, "192.0.2.1", 1)
	require.True(t, h.Admit(first))
	release := h.Acquire(first)
	require.NotNil(t, release)

	// The host is full, whatever the port.
	second, secondPeer := newRemoteConn(t, "192.0.2.1", 2)
	require.False(t, h.Admit(second))
	requireClosed(t, secondPeer)
	third, thirdPeer := newRemoteConn(t, "192.0.2.1", 3)
	require.Nil(t, h.Acquire(third))
	requireClosed(t, thirdPeer)
	errs := reported.get()
	require.Len(t, errs, 1, "refusals are reported at most once a minute")
	require.ErrorIs(t, errs[0], coapNet.ErrMaxConnectionsPerHostReached)

	// Another host is not.
	other, _ := newRemoteConn(t, "192.0.2.2", 1)
	require.True(t, h.Admit(other))
	releaseOther := h.Acquire(other)
	require.NotNil(t, releaseOther)

	// The slot is freed for the host that took it, although the connection has
	// moved to another address since.
	first.remote = &net.UDPAddr{IP: net.ParseIP("192.0.2.3"), Port: 1}
	release()
	fourth, _ := newRemoteConn(t, "192.0.2.1", 4)
	releaseFourth := h.Acquire(fourth)
	require.NotNil(t, releaseFourth)

	releaseFourth()
	releaseOther()
	require.Empty(t, h.active, "a host without connections is still tracked")
}

func TestHostsReportsAgainAfterAMinute(t *testing.T) {
	h := NewHosts(1, nil)
	now := time.Now()
	require.True(t, h.shouldReport(now))
	require.False(t, h.shouldReport(now.Add(time.Second)))
	require.True(t, h.shouldReport(now.Add(time.Minute)))
}

func TestHostsZeroDisablesLimit(t *testing.T) {
	h := NewHosts(0, nil)
	for i := range 10 {
		conn, _ := newRemoteConn(t, "192.0.2.1", i+1)
		require.True(t, h.Admit(conn))
		require.NotNil(t, h.Acquire(conn))
	}
	require.Empty(t, h.active)
}
