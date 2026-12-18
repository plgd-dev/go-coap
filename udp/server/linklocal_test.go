package server

import (
	"net"
	"testing"

	coapNet "github.com/plgd-dev/go-coap/v3/net"
	"github.com/plgd-dev/go-coap/v3/udp/client"
	"github.com/stretchr/testify/require"
)

// emptyAck is a CoAP empty ACK for an unknown message ID: the conn drops it,
// after taking in its control message, without writing anything.
var emptyAck = []byte{0x60, 0x00, 0x12, 0x34}

func newLinkLocalTestServer(t *testing.T) (*Server, *coapNet.UDPConn) {
	t.Helper()
	l, err := coapNet.NewListenUDP("udp4", "0.0.0.0:0")
	require.NoError(t, err)
	s := New()
	t.Cleanup(func() {
		s.Stop()
		_ = l.Close()
	})
	return s, l
}

// receive delivers a datagram as the read loop does: it resolves the local
// address, looks the conn up by the arrival interface and processes the datagram.
func receive(t *testing.T, s *Server, l *coapNet.UDPConn, raddr *net.UDPAddr, cm *coapNet.ControlMessage) (*client.Conn, bool) {
	t.Helper()
	laddr, err := s.resolvePacketLocalAddr(l, cm)
	require.NoError(t, err)
	cc, created, err := s.getConnOn(l, raddr, laddr, cm.GetIfIndex(), testLookup, true)
	require.NoError(t, err)
	require.NoError(t, cc.ProcessNonBlocking(cm, emptyAck))
	return cc, created
}

func TestIPv4LinkLocalPeerGetsConnPerInterface(t *testing.T) {
	s, l := newLinkLocalTestServer(t)
	peer := &net.UDPAddr{IP: net.IPv4(169, 254, 10, 20), Port: 5683}
	local := net.IPv4(169, 254, 1, 1).To4()

	onA, created := receive(t, s, l, peer, &coapNet.ControlMessage{Dst: local, IfIndex: 2})
	require.True(t, created)
	// The same address on another link, a second device or a forged datagram,
	// gets its own conn and does not move the traffic of the first one.
	onB, created := receive(t, s, l, peer, &coapNet.ControlMessage{Dst: local, IfIndex: 3})
	require.True(t, created)
	require.NotSame(t, onA, onB)

	again, created := receive(t, s, l, peer, &coapNet.ControlMessage{Dst: local, IfIndex: 2})
	require.False(t, created)
	require.Same(t, onA, again)

	require.Equal(t, 2, onA.ReplyInterface(nil), "notifications leave through the interface of the conn")
	require.Equal(t, 3, onB.ReplyInterface(nil))

	// The message ID sequence belongs to the address, so a device that reaches
	// the server on two links never sees a message ID reused.
	first := onA.GetMessageID()
	require.Equal(t, (first+1)&0xffff, onB.GetMessageID())

	s.connsMutex.Lock()
	defer s.connsMutex.Unlock()
	require.Equal(t, 1, s.openPeers[endpointKeyOn(peer, 2)])
	require.Equal(t, 1, s.openPeers[endpointKeyOn(peer, 3)])
}

func TestMalformedFirstDatagramPinsLinkLocalPeer(t *testing.T) {
	s, l := newLinkLocalTestServer(t)
	peer := &net.UDPAddr{IP: net.IPv4(169, 254, 10, 20), Port: 5683}
	cm := &coapNet.ControlMessage{Dst: net.IPv4(169, 254, 1, 1).To4(), IfIndex: 2}
	laddr, err := s.resolvePacketLocalAddr(l, cm)
	require.NoError(t, err)
	cc, _, err := s.getConnOn(l, peer, laddr, cm.IfIndex, testLookup, true)
	require.NoError(t, err)

	// A malformed confirmable message gets an RST, so it pins the conn too.
	err = cc.ProcessNonBlocking(cm, []byte{0x40})
	var malformed *client.MalformedMessageError
	require.ErrorAs(t, err, &malformed)
	require.Equal(t, 2, cc.ReplyInterface(nil))
	require.Equal(t, 2, cc.ReplyInterface(&coapNet.ControlMessage{Dst: cm.Dst, IfIndex: 3}))
}

func TestIPv6LinkLocalPeerGetsConnPerZone(t *testing.T) {
	s, l := newLinkLocalTestServer(t)
	local := net.ParseIP("fe80::1")

	// The zone of an IPv6 link-local peer is the interface its datagrams arrive on.
	onA, created := receive(t, s, l, &net.UDPAddr{IP: net.ParseIP("fe80::7"), Port: 5683, Zone: "2"}, &coapNet.ControlMessage{Dst: local, IfIndex: 2})
	require.True(t, created)
	onB, created := receive(t, s, l, &net.UDPAddr{IP: net.ParseIP("fe80::7"), Port: 5683, Zone: "3"}, &coapNet.ControlMessage{Dst: local, IfIndex: 3})
	require.True(t, created)
	require.NotSame(t, onA, onB)
	require.Equal(t, 2, onA.ReplyInterface(nil))
	require.Equal(t, 3, onB.ReplyInterface(nil))
}

func TestMulticastFromGlobalPeerIsNotPinned(t *testing.T) {
	s, l := newLinkLocalTestServer(t)
	for _, tc := range []struct {
		peer  *net.UDPAddr
		group net.IP
	}{
		{peer: &net.UDPAddr{IP: net.IPv4(198, 51, 100, 7), Port: 5683}, group: net.IPv4(224, 0, 1, 187).To4()},
		{peer: &net.UDPAddr{IP: net.ParseIP("2001:db8::7"), Port: 5683}, group: net.ParseIP("ff02::fd")},
	} {
		cm := &coapNet.ControlMessage{Dst: tc.group, IfIndex: 4}
		cc, _ := receive(t, s, l, tc.peer, cm)
		require.Zero(t, cc.ReplyInterface(nil), "%v", tc.group)
		require.Zero(t, cc.ReplyInterface(cm), "the response is unicast to the peer by routing (%v)", tc.group)
	}
}

// TestNewConnWithLocalAddressTakesLinkLocalPeerDatagrams checks the lookup order: the conn NewConn
// created for a local address takes the peer's group and unicast datagrams of any interface that has no
// conn of its own, before a conn keyed by the wildcard local address.
func TestNewConnWithLocalAddressTakesLinkLocalPeerDatagrams(t *testing.T) {
	s, l := newLinkLocalTestServer(t)
	peer := &net.UDPAddr{IP: net.IPv4(169, 254, 10, 20), Port: 5683}
	listenerAddr, err := s.getListenerLocalAddr(l)
	require.NoError(t, err)
	local := &net.UDPAddr{IP: net.IPv4(169, 254, 1, 1).To4(), Port: listenerAddr.Port}

	cc, _, err := s.getConn(l, peer, local)
	require.NoError(t, err)
	group, created := receive(t, s, l, peer, &coapNet.ControlMessage{Dst: net.IPv4(224, 0, 1, 187).To4(), IfIndex: 2})
	require.False(t, created)
	require.Same(t, cc, group, "a group datagram continues on the conn NewConn created")
	unicast, created := receive(t, s, l, peer, &coapNet.ControlMessage{Dst: local.IP, IfIndex: 2})
	require.False(t, created)
	require.Same(t, cc, unicast)
	require.Equal(t, 2, cc.ReplyInterface(nil))
}

func TestFindConnPrefersExactLocalAddressOverZonedWildcard(t *testing.T) {
	s := New()
	defer s.Stop()
	peer := &net.UDPAddr{IP: net.IPv4(169, 254, 10, 20), Port: 5683}
	local := &net.UDPAddr{IP: net.IPv4(169, 254, 1, 1).To4(), Port: 5683}
	wildcard := toWildcardLocalAddr(local)
	zonedExact, unzonedExact, zonedWildcard, unzonedWildcard := &client.Conn{}, &client.Conn{}, &client.Conn{}, &client.Conn{}
	// The stubs are no real conns: Stop must not close them.
	defer clear(s.conns)

	s.conns[connKeyOn(peer, wildcard, 0)] = unzonedWildcard
	require.Same(t, unzonedWildcard, s.findConn(peer, local, 2))
	s.conns[connKeyOn(peer, wildcard, 2)] = zonedWildcard
	require.Same(t, zonedWildcard, s.findConn(peer, local, 2))
	s.conns[connKeyOn(peer, local, 0)] = unzonedExact
	require.Same(t, unzonedExact, s.findConn(peer, local, 2))
	s.conns[connKeyOn(peer, local, 2)] = zonedExact
	require.Same(t, zonedExact, s.findConn(peer, local, 2))
	// The stubs are not pinned, so the conn keyed by no interface takes another interface too; a pinned
	// one does not (TestSameIPv4LinkLocalAddressOnTwoLinks).
	require.Same(t, unzonedExact, s.findConn(peer, local, 3))
}

// TestNewConnToIPv4LinkLocalPeerIsTakenOnlyOnItsInterface checks that a conn created by NewConn, which
// knows no interface, takes the peer's datagrams until the first one pins it, and then only those of
// its interface: the same address on another link, another device or a forged datagram, gets a conn of
// its own.
func TestNewConnToIPv4LinkLocalPeerIsTakenOnlyOnItsInterface(t *testing.T) {
	s, l := newLinkLocalTestServer(t)
	peer := &net.UDPAddr{IP: net.IPv4(169, 254, 10, 20), Port: 5683}
	local := net.IPv4(169, 254, 1, 1).To4()

	cc, _, err := s.getConn(l, peer, nil)
	require.NoError(t, err)
	require.Zero(t, cc.ReplyInterface(nil))

	got, created := receive(t, s, l, peer, &coapNet.ControlMessage{Dst: local, IfIndex: 2})
	require.False(t, created)
	require.Same(t, cc, got)
	require.Equal(t, 2, cc.ReplyInterface(nil))

	other, created := receive(t, s, l, peer, &coapNet.ControlMessage{Dst: local, IfIndex: 3})
	require.True(t, created)
	require.NotSame(t, cc, other)
	require.Equal(t, 2, cc.ReplyInterface(nil), "a datagram from another interface must not move the peer")
	require.Equal(t, 3, other.ReplyInterface(nil))
}

// TestSameIPv4LinkLocalAddressOnTwoLinks checks that a device on another link, with the address of a
// peer whose NewConn conn is pinned, gets its own conn for its group and unicast datagrams.
func TestSameIPv4LinkLocalAddressOnTwoLinks(t *testing.T) {
	s, l := newLinkLocalTestServer(t)
	peer := &net.UDPAddr{IP: net.IPv4(169, 254, 10, 20), Port: 5683}
	listenerAddr, err := s.getListenerLocalAddr(l)
	require.NoError(t, err)
	local := &net.UDPAddr{IP: net.IPv4(169, 254, 1, 1).To4(), Port: listenerAddr.Port}

	first, _, err := s.getConn(l, peer, local)
	require.NoError(t, err)
	got, _ := receive(t, s, l, peer, &coapNet.ControlMessage{Dst: local.IP, IfIndex: 2})
	require.Same(t, first, got)
	require.Equal(t, 2, first.ReplyInterface(nil))

	group, created := receive(t, s, l, peer, &coapNet.ControlMessage{Dst: net.IPv4(224, 0, 1, 187).To4(), IfIndex: 3})
	require.True(t, created, "a conn pinned to another interface does not take the group datagram")
	unicast, created := receive(t, s, l, peer, &coapNet.ControlMessage{Dst: local.IP, IfIndex: 3})
	require.False(t, created)
	require.Same(t, group, unicast, "the unicast datagram continues the second device's exchange")
	require.Equal(t, 3, group.ReplyInterface(nil))
	require.Equal(t, 2, first.ReplyInterface(nil))
}

// TestGlobalPeerToLinkLocalAddressGetsConnPerInterface checks that a datagram a routable peer sends to a
// link-local address of the server does not fall back to the peer's wildcard conn: it gets a conn keyed
// by that address and interface, pinned to the interface and sending from that address, so that its
// notifications match the registration and stay on the link.
func TestGlobalPeerToLinkLocalAddressGetsConnPerInterface(t *testing.T) {
	s, l := newLinkLocalTestServer(t)
	peer := &net.UDPAddr{IP: net.IPv4(198, 51, 100, 7), Port: 5683}
	linkLocal := net.IPv4(169, 254, 1, 1).To4()

	cc, _, err := s.getConn(l, peer, nil)
	require.NoError(t, err)
	onLink3, created := receive(t, s, l, peer, &coapNet.ControlMessage{Dst: linkLocal, IfIndex: 3})
	require.True(t, created)
	require.NotSame(t, cc, onLink3)
	require.Zero(t, cc.ReplyInterface(nil), "the peer's other messages follow routing")
	require.Equal(t, 3, onLink3.ReplyInterface(nil))
	session, ok := onLink3.Session().(*Session)
	require.True(t, ok)
	require.True(t, session.localSource().Equal(linkLocal), "the conn sends from the link-local address")

	again, created := receive(t, s, l, peer, &coapNet.ControlMessage{Dst: linkLocal, IfIndex: 3})
	require.False(t, created)
	require.Same(t, onLink3, again)
	onLink4, created := receive(t, s, l, peer, &coapNet.ControlMessage{Dst: linkLocal, IfIndex: 4})
	require.True(t, created)
	require.NotSame(t, onLink3, onLink4)

	// A broadcast to the link-local network addresses a group, not a link-local endpoint.
	broadcast := &coapNet.ControlMessage{Dst: net.IPv4(169, 254, 255, 255).To4(), IfIndex: 4}
	got, _ := receive(t, s, l, peer, broadcast)
	require.True(t, broadcast.IsGroup())
	require.Zero(t, got.ReplyInterface(broadcast))
	require.Zero(t, cc.ReplyInterface(nil))
}

// TestWildcardConnTakesOneLocalAddress checks that a conn keyed by a wildcard local address takes the
// unicast datagrams of the first concrete local address only: a request sent to another local address
// gets a conn of its own, so each conn sends its notifications from the address of their registration.
func TestWildcardConnTakesOneLocalAddress(t *testing.T) {
	s, l := newLinkLocalTestServer(t)
	peer := &net.UDPAddr{IP: net.IPv4(198, 51, 100, 7), Port: 5683}
	first := &coapNet.ControlMessage{Dst: net.IPv4(203, 0, 113, 10).To4(), IfIndex: 2}

	cc, _, err := s.getConn(l, peer, nil)
	require.NoError(t, err)
	got, created := receive(t, s, l, peer, first)
	require.False(t, created)
	require.Same(t, cc, got)

	other, created := receive(t, s, l, peer, &coapNet.ControlMessage{Dst: net.IPv4(203, 0, 113, 11).To4(), IfIndex: 2})
	require.True(t, created)
	require.NotSame(t, cc, other)

	got, created = receive(t, s, l, peer, first)
	require.False(t, created)
	require.Same(t, cc, got)
}

// TestNewConnReturnsConnOfTheInterface checks that NewConn, which names no interface, returns the
// conn a peer already has on an interface instead of creating a second one, whose requests would get
// their responses on the first: for an IPv4 link-local peer and for a link-local local address.
func TestNewConnReturnsConnOfTheInterface(t *testing.T) {
	s, l := newLinkLocalTestServer(t)
	listenerAddr, err := s.getListenerLocalAddr(l)
	require.NoError(t, err)
	local := &net.UDPAddr{IP: net.IPv4(169, 254, 1, 1).To4(), Port: listenerAddr.Port}

	for _, peer := range []*net.UDPAddr{
		{IP: net.IPv4(169, 254, 10, 20), Port: 5683},
		{IP: net.IPv4(198, 51, 100, 7), Port: 5683},
	} {
		scoped, created := receive(t, s, l, peer, &coapNet.ControlMessage{Dst: local.IP, IfIndex: 2})
		require.True(t, created)

		// Even at the connection limit, NewConn gets the existing conn.
		s.cfg.MaxConnections = uint32(len(s.conns))
		cc, created, err := s.getConn(l, peer, local)
		require.NoError(t, err, "%v", peer)
		require.False(t, created)
		require.Same(t, scoped, cc, "%v", peer)
		if peer.IP.IsLinkLocalUnicast() {
			cc, created, err = s.getConn(l, peer, nil)
			require.NoError(t, err)
			require.False(t, created)
			require.Same(t, scoped, cc, "NewConn without a local address")
		}
		s.cfg.MaxConnections = 0
	}
}

// TestRoutablePeerWildcardDatagramSkipsLinkLocalAddressConn checks that the conn a routable peer has
// for a link-local address of the server, which sends from that address, takes neither its group
// datagrams nor NewConn without a local address: their messages leave the link.
func TestRoutablePeerWildcardDatagramSkipsLinkLocalAddressConn(t *testing.T) {
	s, l := newLinkLocalTestServer(t)
	peer := &net.UDPAddr{IP: net.IPv4(198, 51, 100, 7), Port: 5683}

	scoped, created := receive(t, s, l, peer, &coapNet.ControlMessage{Dst: net.IPv4(169, 254, 1, 1).To4(), IfIndex: 2})
	require.True(t, created)
	group, created := receive(t, s, l, peer, &coapNet.ControlMessage{Dst: net.IPv4(224, 0, 1, 187).To4(), IfIndex: 2})
	require.True(t, created)
	require.NotSame(t, scoped, group)
	require.Zero(t, group.ReplyInterface(nil))

	cc, created, err := s.getConn(l, peer, nil)
	require.NoError(t, err)
	require.False(t, created)
	require.Same(t, group, cc, "NewConn without a local address continues on the routable conn")
}

// testLookup is the lookup of a datagram that may create a connection.
var testLookup = connLookup{create: true, received: true}
