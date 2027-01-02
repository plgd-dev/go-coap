package server

import (
	"net"
	"testing"
	"time"

	coapNet "github.com/plgd-dev/go-coap/v3/net"
	"github.com/plgd-dev/go-coap/v3/udp/client"
	"github.com/stretchr/testify/require"
)

type maxConnectionsPerHostOption uint32

func (o maxConnectionsPerHostOption) UDPServerApply(cfg *Config) {
	cfg.MaxConnectionsPerHost = uint32(o)
}

// hostPeerAddr returns the address of a peer on one of the hosts 192.0.2.0/24.
func hostPeerAddr(host byte, port int) *net.UDPAddr {
	return &net.UDPAddr{IP: net.IPv4(192, 0, 2, host), Port: port}
}

func requireNewConn(t *testing.T, s *Server, listener *coapNet.UDPConn, raddr, laddr *net.UDPAddr) *client.Conn {
	t.Helper()
	cc, created, err := s.getConn(listener, raddr, laddr)
	require.NoError(t, err)
	require.True(t, created)
	return cc
}

// A host at its limit gets no further connection, whatever port it uses, while
// its connections and other hosts are served, until one of them closes.
func TestServerMaxConnectionsPerHost(t *testing.T) {
	s := New(maxConnectionsPerHostOption(2))
	t.Cleanup(s.Stop)
	listener, local := newEvictionListener(t)

	first := requireNewConn(t, s, listener, hostPeerAddr(1, 1), local)
	requireNewConn(t, s, listener, hostPeerAddr(1, 2), local)
	rejected, created, err := s.getConn(listener, hostPeerAddr(1, 3), local)
	require.ErrorIs(t, err, ErrMaxConnectionsPerHostReached)
	require.False(t, created)
	require.Nil(t, rejected)

	reused, created, err := s.getConn(listener, hostPeerAddr(1, 1), local)
	require.NoError(t, err)
	require.False(t, created)
	require.Same(t, first, reused)

	requireNewConn(t, s, listener, hostPeerAddr(2, 1), local)
	require.NoError(t, connInvariantsErr(s, 3))

	// A connection frees its slot as soon as its close starts.
	getClose(first)()
	requireNewConn(t, s, listener, hostPeerAddr(1, 3), local)
	_, _, err = s.getConn(listener, hostPeerAddr(1, 1), local)
	require.ErrorIs(t, err, ErrMaxConnectionsPerHostReached)
	require.NoError(t, connInvariantsErr(s, 3))
}

// Without the option a host is only bound by the server-wide limit.
func TestServerMaxConnectionsPerHostIsOffByDefault(t *testing.T) {
	const peers = 64
	s := New()
	t.Cleanup(s.Stop)
	listener, local := newEvictionListener(t)
	for i := range peers {
		requireNewConn(t, s, listener, hostPeerAddr(1, i+1), local)
	}
	require.Equal(t, peers, connCount(s))
}

// NewConn, a server-initiated connection, counts against the limit as well.
func TestServerNewConnRespectsMaxConnectionsPerHost(t *testing.T) {
	s := New(maxConnectionsPerHostOption(1))
	t.Cleanup(s.Stop)
	listener, _ := newEvictionListener(t)
	// What Serve sets; NewConn needs a listener.
	s.listenMutex.Lock()
	s.listen = listener
	s.listenMutex.Unlock()
	_, err := s.NewConn(hostPeerAddr(1, 1))
	require.NoError(t, err)
	_, err = s.NewConn(hostPeerAddr(1, 2))
	require.ErrorIs(t, err, ErrMaxConnectionsPerHostReached)
	_, err = s.NewConn(hostPeerAddr(2, 1))
	require.NoError(t, err)
}

// A full server evicts no idle connection for a peer whose host is at its
// limit, only for one that it then admits.
func TestServerDoesNotEvictForHostAtItsLimit(t *testing.T) {
	const idle = time.Minute
	s := New(maxConnectionsOption(2), maxConnectionsPerHostOption(1), evictIdleConnectionsOption(idle))
	t.Cleanup(s.Stop)
	listener, local := newEvictionListener(t)
	clock := useTestClock(s)

	oldest := requireNewConn(t, s, listener, hostPeerAddr(1, 1), local)
	requireNewConn(t, s, listener, hostPeerAddr(2, 1), local)
	clock.Advance(2 * idle)

	_, _, err := s.getConn(listener, hostPeerAddr(2, 2), local)
	require.ErrorIs(t, err, ErrMaxConnectionsPerHostReached)
	require.NoError(t, oldest.Context().Err(), "a connection was evicted for a refused peer")
	require.Equal(t, 2, connCount(s))

	requireNewConn(t, s, listener, hostPeerAddr(3, 1), local)
	requireClosing(t, oldest)
	require.NoError(t, connInvariantsErr(s, 2))
}

// An address that is unique only on its own link is counted per link: a
// link-local IPv6 one by its zone, a link-local IPv4 one by the interface its
// datagrams arrive on. NewConn is told no interface and counts apart.
func TestServerMaxConnectionsPerHostCountsLinkLocalPeersPerLink(t *testing.T) {
	s := New(maxConnectionsPerHostOption(1))
	t.Cleanup(s.Stop)
	listener, local := newEvictionListener(t)
	s.listenMutex.Lock()
	s.listen = listener
	s.listenMutex.Unlock()
	receive := func(raddr *net.UDPAddr, ifIndex int) error {
		_, _, err := s.getConnOn(listener, raddr, local, ifIndex, connLookup{create: true, received: true}, true)
		return err
	}

	v4 := func(port int) *net.UDPAddr { return &net.UDPAddr{IP: net.IPv4(169, 254, 1, 1), Port: port} }
	require.NoError(t, receive(v4(1), 2))
	require.ErrorIs(t, receive(v4(2), 2), ErrMaxConnectionsPerHostReached)
	require.NoError(t, receive(v4(3), 3))
	_, err := s.NewConn(v4(4))
	require.NoError(t, err)
	_, err = s.NewConn(v4(5))
	require.ErrorIs(t, err, ErrMaxConnectionsPerHostReached)

	v6 := func(port int, zone string) *net.UDPAddr {
		return &net.UDPAddr{IP: net.ParseIP("fe80::1"), Port: port, Zone: zone}
	}
	require.NoError(t, receive(v6(1, "eth0"), 0))
	require.ErrorIs(t, receive(v6(2, "eth0"), 0), ErrMaxConnectionsPerHostReached)
	require.NoError(t, receive(v6(3, "eth1"), 0))
	require.NoError(t, connInvariantsErr(s, 5))
	require.Equal(t, 5, connCount(s))

	// Each close frees the slot it took.
	for _, cc := range s.getConns() {
		getClose(cc)()
	}
	require.NoError(t, connInvariantsErr(s, 0))
	require.Zero(t, connCount(s))
}

type hostIPv6PrefixLengthOption uint8

func (o hostIPv6PrefixLengthOption) UDPServerApply(cfg *Config) {
	cfg.HostIPv6PrefixLength = uint8(o)
}

// With a prefix length, an IPv6 host cannot get around its limit with another
// address of its network.
func TestServerMaxConnectionsPerHostIPv6PrefixLength(t *testing.T) {
	s := New(maxConnectionsPerHostOption(2), hostIPv6PrefixLengthOption(64))
	t.Cleanup(s.Stop)
	listener, local := newEvictionListener(t)
	peer := func(ip string) *net.UDPAddr { return &net.UDPAddr{IP: net.ParseIP(ip), Port: 1} }

	first := requireNewConn(t, s, listener, peer("2001:db8:0:1::1"), local)
	requireNewConn(t, s, listener, peer("2001:db8:0:1::2"), local)
	_, _, err := s.getConn(listener, peer("2001:db8:0:1:ffff::3"), local)
	require.ErrorIs(t, err, ErrMaxConnectionsPerHostReached)
	requireNewConn(t, s, listener, peer("2001:db8:0:2::1"), local)

	getClose(first)()
	requireNewConn(t, s, listener, peer("2001:db8:0:1:ffff::3"), local)
	require.NoError(t, connInvariantsErr(s, 3))
}

// The refusals of one limit do not silence the reports of the other.
func TestServerReportsEachConnectionLimit(t *testing.T) {
	s := New()
	t.Cleanup(s.Stop)
	var reported []error
	s.cfg.Errors = func(err error) { reported = append(reported, err) }
	for range 2 {
		s.reportGetConnError(hostPeerAddr(1, 1), ErrMaxConnectionsReached)
		s.reportGetConnError(hostPeerAddr(1, 1), ErrMaxConnectionsPerHostReached)
	}
	require.Len(t, reported, 2)
	require.ErrorIs(t, reported[0], ErrMaxConnectionsReached)
	require.ErrorIs(t, reported[1], ErrMaxConnectionsPerHostReached)
}
