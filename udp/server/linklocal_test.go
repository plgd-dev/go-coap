package server

import (
	"math"
	"net"
	"slices"
	"strconv"
	"testing"
	"time"

	coapNet "github.com/plgd-dev/go-coap/v3/net"
	"github.com/plgd-dev/go-coap/v3/udp/client"
	"github.com/stretchr/testify/assert"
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

// peerLookup is a lookup of the conn of one peer: a datagram has an interface, NewConn with a zone too, and
// NewConn without one has none. A nil local address is that of a group datagram or of a NewConn without one.
type peerLookup struct {
	local   net.IP
	ifIndex int
}

// connLookupTester follows the conns of one peer. It knows of them only the interface that they were created
// for, and what their messages show: the interface they are pinned to and their source address.
type connLookupTester struct {
	s     *Server
	l     *coapNet.UDPConn
	peer  *net.UDPAddr
	port  int
	conns []*client.Conn // oldest first
	// createdFor holds the interface of the lookup that created the conn.
	createdFor map[*client.Conn]int
}

func (c *connLookupTester) addr(ip net.IP) *net.UDPAddr {
	return &net.UDPAddr{IP: ip, Port: c.port}
}

func sourceOf(cc *client.Conn) net.IP {
	session, ok := cc.Session().(*Session)
	if !ok {
		return nil
	}
	return session.localSource()
}

// interfaceOf returns the interface that cc is pinned to, or else the one it was created for.
func (c *connLookupTester) interfaceOf(cc *client.Conn) int {
	if pinned := cc.ReplyInterface(nil); pinned != 0 {
		return pinned
	}
	return c.createdFor[cc]
}

// fits reports whether messages of cc could go to, or come from, the interface.
func (c *connLookupTester) fits(cc *client.Conn, ifIndex int) bool {
	pinned := cc.ReplyInterface(nil)
	return ifIndex == 0 || pinned == 0 || pinned == ifIndex
}

// want returns the conn that the lookup is to find, or nil if it is to create one: the conn that has the
// local address, then one without an address, then a new one. Of several, it is the oldest one of the
// interface, or else the oldest one.
func (c *connLookupTester) want(lookup peerLookup) *client.Conn {
	var has, free []*client.Conn
	routable := !c.peer.IP.IsLinkLocalUnicast()
	for _, cc := range c.conns {
		source := sourceOf(cc)
		switch {
		case !c.fits(cc, lookup.ifIndex):
		case lookup.local == nil && routable && source.IsLinkLocalUnicast():
		case lookup.local == nil || source.Equal(lookup.local):
			has = append(has, cc)
		case source == nil && (!routable || !lookup.local.IsLinkLocalUnicast()):
			free = append(free, cc)
		}
	}
	for _, conns := range [][]*client.Conn{has, free} {
		for _, cc := range conns {
			if lookup.ifIndex != 0 && c.interfaceOf(cc) == lookup.ifIndex {
				return cc
			}
		}
		if len(conns) > 0 {
			return conns[0]
		}
	}
	return nil
}

// requireTrafficKept requires that the datagrams to the source address of each conn reach that conn.
func (c *connLookupTester) requireTrafficKept(t *testing.T, sequence []peerLookup) {
	c.s.connsMutex.Lock()
	defer c.s.connsMutex.Unlock()
	for _, cc := range c.conns {
		source := sourceOf(cc)
		if source == nil {
			continue
		}
		for _, ifIndex := range []int{0, 2, 3} {
			if pinned := cc.ReplyInterface(nil); pinned != 0 && pinned != ifIndex {
				continue
			}
			if c.s.findOpenConn(c.peer, c.addr(source), ifIndex) != cc {
				require.FailNow(t, "a datagram reaches another conn", "%v: to %v on %v", sequence, source, ifIndex)
			}
		}
	}
}

func (c *connLookupTester) run(t *testing.T, sequence []peerLookup) {
	for _, lookup := range sequence {
		want := c.want(lookup)
		cc, created, err := c.s.getConnOn(c.l, c.peer, c.addr(lookup.local), lookup.ifIndex, testLookup, true)
		require.NoError(t, err)
		if created != (want == nil) || (want != nil && want != cc) {
			require.FailNow(t, "wrong conn", "%v at %v", sequence, lookup)
		}
		if created {
			c.conns = append(c.conns, cc)
			c.createdFor[cc] = lookup.ifIndex
		}
		c.requireTrafficKept(t, sequence)
	}
}

// All sequences of four lookups, with and without an interface and a local address, find the conn that
// has the address, then the oldest one without an address, then a new one; and the datagrams to the source
// address of a conn always reach that conn.
func TestLookupsKeepTrafficOnItsConn(t *testing.T) {
	linkLocal, linkLocal2 := net.IPv4(169, 254, 1, 1).To4(), net.IPv4(169, 254, 1, 2).To4()
	routable, routable2 := net.IPv4(203, 0, 113, 10).To4(), net.IPv4(203, 0, 113, 11).To4()
	for name, tc := range map[string]struct {
		peer   net.IP
		locals []net.IP
	}{
		"link-local peer": {peer: net.IPv4(169, 254, 10, 20), locals: []net.IP{nil, linkLocal, linkLocal2}},
		"routable peer":   {peer: net.IPv4(198, 51, 100, 7), locals: []net.IP{nil, linkLocal, routable, routable2}},
	} {
		t.Run(name, func(t *testing.T) {
			s, l := newLinkLocalTestServer(t)
			s.cfg.Errors = func(error) {} // the message ID cache is full
			var lookups []peerLookup
			for _, local := range tc.locals {
				for _, ifIndex := range []int{0, 2, 3} {
					lookups = append(lookups, peerLookup{local: local, ifIndex: ifIndex})
				}
			}
			const length = 4
			count := 1
			for range length {
				count *= len(lookups)
			}
			for n := range count {
				sequence := make([]peerLookup, length)
				for i, rest := 0, n; i < length; i, rest = i+1, rest/len(lookups) {
					sequence[i] = lookups[rest%len(lookups)]
				}
				first := slices.IndexFunc(sequence, func(lookup peerLookup) bool { return lookup.ifIndex != 0 })
				if first >= 0 && sequence[first].ifIndex == 3 {
					continue // the same as with the interfaces exchanged
				}
				c := connLookupTester{
					s: s, l: l, port: listenerLocalAddr(l).Port, peer: &net.UDPAddr{IP: tc.peer, Port: 1 + n},
					createdFor: make(map[*client.Conn]int),
				}
				c.run(t, sequence)
				for _, cc := range c.conns {
					_ = cc.Close()
				}
			}
		})
	}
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

// A zone names the interface of an IPv4 link-local peer: NewConn takes only a conn of that interface,
// and datagrams that arrive on another one get a conn of their own.
func TestNewConnWithZoneUsesItsInterface(t *testing.T) {
	peer := &net.UDPAddr{IP: net.IPv4(169, 254, 10, 20), Port: 5683}
	lo := loopbackIndex(t)
	zone := strconv.Itoa(lo)
	other := lo + 1
	zoned := &net.UDPAddr{IP: peer.IP, Port: peer.Port, Zone: zone}
	dst := net.IPv4(169, 254, 1, 1).To4()

	for name, tc := range map[string]struct {
		addr, local func(port int) *net.UDPAddr
	}{
		"peer": {
			addr:  func(int) *net.UDPAddr { return zoned },
			local: func(int) *net.UDPAddr { return nil },
		},
		"peer and local address": {
			addr:  func(int) *net.UDPAddr { return zoned },
			local: func(port int) *net.UDPAddr { return &net.UDPAddr{IP: dst, Port: port} },
		},
		"local address": {
			addr:  func(int) *net.UDPAddr { return peer },
			local: func(port int) *net.UDPAddr { return &net.UDPAddr{IP: dst, Port: port, Zone: zone} },
		},
	} {
		t.Run(name, func(t *testing.T) {
			newConn := func(t *testing.T, s *Server, l *coapNet.UDPConn) *client.Conn {
				port := listenerLocalAddr(l).Port
				cc, err := s.NewConn(tc.addr(port), tc.local(port))
				require.NoError(t, err)
				require.Equal(t, lo, cc.ReplyInterface(nil))
				return cc
			}
			t.Run("before the datagrams", func(t *testing.T) {
				s, l := newLinkLocalTestServer(t)
				require.NoError(t, s.checkAndSetListener(l))
				cc := newConn(t, s, l)
				for _, ip := range []net.IP{dst, net.IPv4(224, 0, 1, 187).To4()} {
					second, _ := receive(t, s, l, peer, &coapNet.ControlMessage{Dst: ip, IfIndex: other})
					require.NotSame(t, cc, second)
				}
				got, created := receive(t, s, l, peer, &coapNet.ControlMessage{Dst: dst, IfIndex: lo})
				require.False(t, created)
				require.Same(t, cc, got)
				require.Same(t, cc, newConn(t, s, l))
			})
			t.Run("after a datagram on another interface", func(t *testing.T) {
				s, l := newLinkLocalTestServer(t)
				require.NoError(t, s.checkAndSetListener(l))
				second, _ := receive(t, s, l, peer, &coapNet.ControlMessage{Dst: dst, IfIndex: other})
				require.NotSame(t, second, newConn(t, s, l))
			})
			t.Run("after NewConn without a zone", func(t *testing.T) {
				s, l := newLinkLocalTestServer(t)
				require.NoError(t, s.checkAndSetListener(l))
				unzoned, err := s.NewConn(peer)
				require.NoError(t, err)
				require.Same(t, unzoned, newConn(t, s, l), "the conn is used and pinned")
			})
		})
	}
}

// A NewConn for a local address takes the conn of an IPv4 link-local peer that took no local address yet,
// in any order of the calls and the datagrams. The datagrams of the peer to that address on the interface
// then reach this conn; those to another local address, or from another interface, get a conn of their own.
func TestNewConnWithLocalAddressTakesWildcardConn(t *testing.T) {
	peer := &net.UDPAddr{IP: net.IPv4(169, 254, 10, 20), Port: 5683}
	lo := loopbackIndex(t)
	group := net.IPv4(224, 0, 1, 187).To4()
	type env struct {
		s     *Server
		l     *coapNet.UDPConn
		local *net.UDPAddr
	}
	newConn := func(t *testing.T, e env, zone string, laddr ...*net.UDPAddr) *client.Conn {
		t.Helper()
		cc, err := e.s.NewConn(&net.UDPAddr{IP: peer.IP, Port: peer.Port, Zone: zone}, laddr...)
		require.NoError(t, err)
		return cc
	}
	datagram := func(t *testing.T, e env, dst net.IP, ifIndex int) *client.Conn {
		t.Helper()
		cc, _ := receive(t, e.s, e.l, peer, &coapNet.ControlMessage{Dst: dst, IfIndex: ifIndex})
		return cc
	}
	for name, first := range map[string]func(t *testing.T, e env) *client.Conn{
		"NewConn with a zone": func(t *testing.T, e env) *client.Conn {
			return newConn(t, e, strconv.Itoa(lo))
		},
		"NewConn with a zone, datagram": func(t *testing.T, e env) *client.Conn {
			cc := newConn(t, e, strconv.Itoa(lo))
			require.Same(t, cc, datagram(t, e, e.local.IP, lo))
			return cc
		},
		"NewConn without a zone": func(t *testing.T, e env) *client.Conn {
			return newConn(t, e, "")
		},
		"NewConn without a zone, datagram": func(t *testing.T, e env) *client.Conn {
			cc := newConn(t, e, "")
			require.Same(t, cc, datagram(t, e, e.local.IP, lo))
			return cc
		},
		"group datagram": func(t *testing.T, e env) *client.Conn {
			return datagram(t, e, group, lo)
		},
	} {
		for _, ip := range []net.IP{net.IPv4(169, 254, 1, 1).To4(), net.IPv4(203, 0, 113, 10).To4()} {
			t.Run(name+" "+ip.String(), func(t *testing.T) {
				s, l := newLinkLocalTestServer(t)
				require.NoError(t, s.checkAndSetListener(l))
				e := env{s: s, l: l, local: &net.UDPAddr{IP: ip, Port: listenerLocalAddr(l).Port}}
				cc := first(t, e)
				require.Same(t, cc, newConn(t, e, "", e.local))
				session, ok := cc.Session().(*Session)
				require.True(t, ok)
				require.True(t, session.localSource().Equal(ip))

				require.Same(t, cc, datagram(t, e, ip, lo))
				require.Same(t, cc, newConn(t, e, strconv.Itoa(lo), e.local))
				require.Same(t, cc, newConn(t, e, "", e.local))

				second := &net.UDPAddr{IP: net.IPv4(169, 254, 1, 2).To4(), Port: e.local.Port}
				other := datagram(t, e, second.IP, lo)
				require.NotSame(t, cc, other)
				require.Same(t, other, newConn(t, e, "", second))
				require.NotSame(t, cc, datagram(t, e, ip, lo+1))
			})
		}
	}
}

// NewConn for a local address takes the conn that already has it before an older one of another interface
// that took none, which stays free for the first address it gets a datagram for.
func TestNewConnPrefersConnOfLocalAddress(t *testing.T) {
	peer := &net.UDPAddr{IP: net.IPv4(169, 254, 10, 20), Port: 5683}
	group := net.IPv4(224, 0, 1, 187).To4()
	for name, groupFirst := range map[string]bool{"keyed by it": false, "took it": true} {
		t.Run(name, func(t *testing.T) {
			s, l := newLinkLocalTestServer(t)
			require.NoError(t, s.checkAndSetListener(l))
			local := &net.UDPAddr{IP: net.IPv4(169, 254, 1, 1).To4(), Port: listenerLocalAddr(l).Port}
			free, _ := receive(t, s, l, peer, &coapNet.ControlMessage{Dst: group, IfIndex: 2})
			if groupFirst {
				_, _ = receive(t, s, l, peer, &coapNet.ControlMessage{Dst: group, IfIndex: 3})
			}
			has, _ := receive(t, s, l, peer, &coapNet.ControlMessage{Dst: local.IP, IfIndex: 3})
			require.NotSame(t, free, has)

			cc, err := s.NewConn(peer, local)
			require.NoError(t, err)
			require.Same(t, has, cc)
			got, _ := receive(t, s, l, peer, &coapNet.ControlMessage{Dst: net.IPv4(169, 254, 1, 2).To4(), IfIndex: 2})
			require.Same(t, free, got)
		})
	}
}

// The same when the older conn was created without a zone, and a NewConn with one pinned it.
func TestNewConnPrefersConnOfLocalAddressOverPinnedOne(t *testing.T) {
	s, l := newLinkLocalTestServer(t)
	require.NoError(t, s.checkAndSetListener(l))
	peer := &net.UDPAddr{IP: net.IPv4(169, 254, 10, 20), Port: 5683}
	local := &net.UDPAddr{IP: net.IPv4(169, 254, 1, 1).To4(), Port: listenerLocalAddr(l).Port}
	lo := loopbackIndex(t)

	free, err := s.NewConn(peer)
	require.NoError(t, err)
	zoned, err := s.NewConn(&net.UDPAddr{IP: peer.IP, Port: peer.Port, Zone: strconv.Itoa(lo)})
	require.NoError(t, err)
	require.Same(t, free, zoned)
	has, created := receive(t, s, l, peer, &coapNet.ControlMessage{Dst: local.IP, IfIndex: lo + 1})
	require.True(t, created)

	cc, err := s.NewConn(peer, local)
	require.NoError(t, err)
	require.Same(t, has, cc)
	require.Nil(t, sourceOf(free))
}

// NewConn for a local address creates a conn when those of the peer on several interfaces have expired.
func TestNewConnWithLocalAddressReplacesExpiredConns(t *testing.T) {
	s, l := newLinkLocalTestServer(t)
	monitor := &expirationRecordingMonitor{}
	s.cfg.CreateInactivityMonitor = func() client.InactivityMonitor { return monitor }
	require.NoError(t, s.checkAndSetListener(l))
	peer := &net.UDPAddr{IP: net.IPv4(169, 254, 10, 20), Port: 5683}
	for _, ifIndex := range []int{2, 3} {
		receive(t, s, l, peer, &coapNet.ControlMessage{Dst: net.IPv4(224, 0, 1, 187).To4(), IfIndex: ifIndex})
	}
	monitor.close.Store(true)
	cc, err := s.NewConn(peer, &net.UDPAddr{IP: net.IPv4(169, 254, 1, 1), Port: listenerLocalAddr(l).Port})
	require.NoError(t, err)
	require.NoError(t, cc.Context().Err())
}

// A datagram that arrives while OnNewConn of a conn that NewConn created without a zone runs is held, and
// pins the conn already: a NewConn that names another interface does not take it.
func TestHeldDatagramPinsConn(t *testing.T) {
	s, l := newLinkLocalTestServer(t)
	require.NoError(t, s.checkAndSetListener(l))
	peer := &net.UDPAddr{IP: net.IPv4(169, 254, 10, 20), Port: 5683}
	lo := loopbackIndex(t)
	other := lo + 1
	started, proceed := make(chan struct{}), make(chan struct{})
	first := true
	s.cfg.OnNewConn = func(*client.Conn) {
		if first {
			first = false
			close(started)
			<-proceed
		}
	}
	newConn := func(addr *net.UDPAddr) <-chan *client.Conn {
		created := make(chan *client.Conn, 1)
		go func() {
			cc, err := s.NewConn(addr)
			assert.NoError(t, err)
			created <- cc
		}()
		return created
	}
	created := newConn(peer)
	<-started
	require.NoError(t, s.handleDatagram(l, incomingDatagram{
		buf: emptyAck, raddr: peer, cm: &coapNet.ControlMessage{Dst: net.IPv4(169, 254, 1, 1).To4(), IfIndex: other},
	}))
	var zoned *client.Conn
	select {
	case zoned = <-newConn(&net.UDPAddr{IP: peer.IP, Port: peer.Port, Zone: strconv.Itoa(lo)}):
	case <-time.After(5 * time.Second):
		close(proceed)
		require.FailNow(t, "NewConn waits for the conn of the other interface")
	}
	require.Equal(t, lo, zoned.ReplyInterface(nil))
	close(proceed)
	unzoned := <-created
	require.NotSame(t, unzoned, zoned)
	require.Equal(t, other, unzoned.ReplyInterface(nil))
}

func TestResolveZones(t *testing.T) {
	iface := loopbackInterface(t)
	index := strconv.Itoa(iface.Index)
	linkLocal, routable := net.IPv4(169, 254, 10, 20), net.IPv4(198, 51, 100, 7)
	linkLocal6, routable6 := net.ParseIP("fe80::7"), net.ParseIP("2001:db8::7")
	addr := func(ip net.IP, zone string) *net.UDPAddr { return &net.UDPAddr{IP: ip, Port: 5683, Zone: zone} }
	for name, tc := range map[string]struct {
		raddr, laddr, wantRaddr, wantLaddr *net.UDPAddr
		want                               int
	}{
		"no address":                {},
		"no zone":                   {raddr: addr(linkLocal, ""), wantRaddr: addr(linkLocal, "")},
		"name":                      {raddr: addr(linkLocal, iface.Name), wantRaddr: addr(linkLocal, ""), want: iface.Index},
		"index":                     {raddr: addr(linkLocal, index), wantRaddr: addr(linkLocal, ""), want: iface.Index},
		"IPv6 name":                 {raddr: addr(linkLocal6, iface.Name), wantRaddr: addr(linkLocal6, iface.Name), want: iface.Index},
		"IPv6 index":                {raddr: addr(linkLocal6, index), wantRaddr: addr(linkLocal6, iface.Name), want: iface.Index},
		"routable":                  {raddr: addr(routable, "no-such-interface"), wantRaddr: addr(routable, "")},
		"IPv6 routable":             {raddr: addr(routable6, "no-such-interface"), wantRaddr: addr(routable6, "")},
		"IPv6 group":                {raddr: addr(net.ParseIP("ff02::fd"), index), wantRaddr: addr(net.ParseIP("ff02::fd"), index)},
		"routable, local address":   {raddr: addr(routable, ""), laddr: addr(linkLocal, index), wantRaddr: addr(routable, ""), wantLaddr: addr(linkLocal, ""), want: iface.Index},
		"IPv6, local address":       {raddr: addr(linkLocal6, ""), laddr: addr(linkLocal6, index), wantRaddr: addr(linkLocal6, iface.Name), wantLaddr: addr(linkLocal6, ""), want: iface.Index},
		"routable on both sides":    {raddr: addr(routable, ""), laddr: addr(routable, index), wantRaddr: addr(routable, ""), wantLaddr: addr(routable, "")},
		"peer before local address": {raddr: addr(linkLocal, index), laddr: addr(linkLocal, "no-such-interface"), wantRaddr: addr(linkLocal, ""), wantLaddr: addr(linkLocal, ""), want: iface.Index},
	} {
		t.Run(name, func(t *testing.T) {
			raddr, laddr, ifIndex, err := resolveZones(tc.raddr, tc.laddr)
			require.NoError(t, err)
			require.Equal(t, tc.wantRaddr, raddr)
			require.Equal(t, tc.wantLaddr, laddr)
			require.Equal(t, tc.want, ifIndex)
		})
	}
	for _, ip := range []net.IP{linkLocal, linkLocal6} {
		for _, zone := range []string{"no-such-interface", "-1", "0", strconv.Itoa(math.MaxInt32)} {
			_, _, _, err := resolveZones(addr(ip, zone), nil)
			require.Error(t, err, "%v %v", ip, zone)
		}
	}
}

// The datagrams of a peer continue on the conn that NewConn created, however the zones of its addresses
// are written, and a NewConn for the same peer and interface returns it again.
func TestDatagramsReachConnOfZonedAddresses(t *testing.T) {
	iface := loopbackInterface(t)
	index := strconv.Itoa(iface.Index)
	routable, linkLocal := net.IPv4(198, 51, 100, 7), net.IPv4(169, 254, 10, 20)
	linkLocal6 := net.ParseIP("fe80::7")
	local, local6 := net.IPv4(169, 254, 1, 1).To4(), net.ParseIP("fe80::1")
	for name, tc := range map[string]struct {
		peer, local         net.IP
		peerZone, localZone string
		receivedZone        string
	}{
		"routable, zone of a routable local address": {peer: routable, local: net.IPv4(203, 0, 113, 10).To4(), localZone: iface.Name},
		"routable, link-local local address":         {peer: routable, local: local, localZone: iface.Name},
		"link-local, both zones":                     {peer: linkLocal, local: local, peerZone: iface.Name, localZone: iface.Name},
		"IPv6, index":                                {peer: linkLocal6, local: local6, peerZone: index, receivedZone: iface.Name},
		"IPv6, both zones":                           {peer: linkLocal6, local: local6, peerZone: iface.Name, localZone: iface.Name, receivedZone: iface.Name},
		"IPv6, zone of the local address":            {peer: linkLocal6, local: local6, localZone: index, receivedZone: iface.Name},
		"IPv6 routable, link-local local address":    {peer: net.ParseIP("2001:db8::7"), local: local6, localZone: iface.Name},
	} {
		t.Run(name, func(t *testing.T) {
			s, l := newLinkLocalTestServer(t)
			require.NoError(t, s.checkAndSetListener(l))
			port := listenerLocalAddr(l).Port
			newConn := func(peerZone, localZone string) *client.Conn {
				cc, err := s.NewConn(&net.UDPAddr{IP: tc.peer, Port: 5683, Zone: peerZone}, &net.UDPAddr{IP: tc.local, Port: port, Zone: localZone})
				require.NoError(t, err)
				return cc
			}
			cc := newConn(tc.peerZone, tc.localZone)
			got, created := receive(t, s, l, &net.UDPAddr{IP: tc.peer, Port: 5683, Zone: tc.receivedZone}, &coapNet.ControlMessage{Dst: tc.local, IfIndex: iface.Index})
			require.False(t, created)
			require.Same(t, cc, got)
			require.Same(t, cc, newConn(tc.peerZone, tc.localZone))
		})
	}
}

// The Zone of a listener that is bound to an IPv6 link-local address does not make a second conn: a lookup
// that names no interface and one that does find the same conn, and so does a datagram.
func TestZoneOfListenerAddressKeepsConn(t *testing.T) {
	iface := loopbackInterface(t)
	listenerAddr := &net.UDPAddr{IP: net.ParseIP("fe80::1"), Port: 5683, Zone: iface.Name}
	routable := &net.UDPAddr{IP: net.ParseIP("2001:db8::7"), Port: 5683}
	linkLocal := &net.UDPAddr{IP: net.ParseIP("fe80::7"), Port: 5683, Zone: iface.Name}
	for name, tc := range map[string]struct {
		peer *net.UDPAddr
		// received is set when a datagram without a control message creates the conn.
		received bool
	}{
		"NewConn without a local address":   {peer: routable},
		"datagram without control messages": {peer: linkLocal, received: true},
	} {
		t.Run(name, func(t *testing.T) {
			s, l := newLinkLocalTestServer(t)
			require.NoError(t, s.checkAndSetListener(l))
			first, created, err := s.getConnOn(l, tc.peer, listenerAddr, 0, connLookup{create: true, received: tc.received}, true)
			require.NoError(t, err)
			require.True(t, created)
			second, err := s.NewConn(tc.peer, listenerAddr)
			require.NoError(t, err)
			require.Same(t, first, second)
			for _, ifIndex := range []int{0, iface.Index} {
				got, _, err := s.getConnOn(l, tc.peer, listenerAddr, ifIndex, testLookup, true)
				require.NoError(t, err)
				require.Same(t, first, got)
			}
		})
	}
}

// The Zone of a group address is not a part of the key, as the group itself is not, and that of a peer
// is: the same address on two links is two peers.
func TestConnKeyIgnoresLocalZone(t *testing.T) {
	peer := &net.UDPAddr{IP: net.ParseIP("fe80::7"), Port: 5683, Zone: "eth0"}
	local := func(ip, zone string) *net.UDPAddr { return &net.UDPAddr{IP: net.ParseIP(ip), Port: 5683, Zone: zone} }
	for _, ip := range []string{"fe80::1", "2001:db8::1", "::", "ff02::fd", "169.254.1.1"} {
		for _, ifIndex := range []int{0, 2} {
			require.Equal(t, connKeyOn(peer, local(ip, ""), ifIndex), connKeyOn(peer, local(ip, "eth0"), ifIndex), "%v %v", ip, ifIndex)
		}
	}
	require.Equal(t, getConnKey(peer, local("::", "")), getConnKey(peer, local("ff02::fd", "eth0")), "a group is no local address")
	require.NotEqual(t, connKeyOn(peer, local("fe80::1", ""), 2), connKeyOn(peer, local("fe80::1", ""), 3))
	other := *peer
	other.Zone = "eth1"
	require.NotEqual(t, getConnKey(peer, local("fe80::1", "")), getConnKey(&other, local("fe80::1", "")))
}

// A NewConn with zones takes the conn that one without them created for the same addresses.
func TestNewConnWithZonesTakesUnzonedConn(t *testing.T) {
	zone := loopbackInterface(t).Name
	for name, tc := range map[string]struct {
		peer     net.IP
		peerZone string
	}{
		"link-local peer": {peer: net.IPv4(169, 254, 10, 20), peerZone: zone},
		"routable peer":   {peer: net.IPv4(198, 51, 100, 7)},
	} {
		t.Run(name, func(t *testing.T) {
			s, l := newLinkLocalTestServer(t)
			require.NoError(t, s.checkAndSetListener(l))
			newConn := func(peerZone, localZone string) *client.Conn {
				cc, err := s.NewConn(&net.UDPAddr{IP: tc.peer, Port: 5683, Zone: peerZone},
					&net.UDPAddr{IP: net.IPv4(169, 254, 1, 1), Port: listenerLocalAddr(l).Port, Zone: localZone})
				require.NoError(t, err)
				return cc
			}
			unzoned := newConn("", "")
			require.Same(t, unzoned, newConn(tc.peerZone, zone))
		})
	}
}

// A NewConn with a zone creates a conn when those of the peer, which were created without one, have all
// expired.
func TestNewConnWithZoneReplacesExpiredConns(t *testing.T) {
	s, l := newLinkLocalTestServer(t)
	monitor := &expirationRecordingMonitor{}
	s.cfg.CreateInactivityMonitor = func() client.InactivityMonitor { return monitor }
	require.NoError(t, s.checkAndSetListener(l))
	peer := net.IPv4(169, 254, 10, 20)
	for _, ip := range []net.IP{net.IPv4(169, 254, 1, 1), net.IPv4(169, 254, 1, 2)} {
		_, err := s.NewConn(&net.UDPAddr{IP: peer, Port: 5683}, &net.UDPAddr{IP: ip, Port: listenerLocalAddr(l).Port})
		require.NoError(t, err)
	}
	monitor.close.Store(true)
	cc, err := s.NewConn(&net.UDPAddr{IP: peer, Port: 5683, Zone: loopbackInterface(t).Name})
	require.NoError(t, err)
	require.NoError(t, cc.Context().Err())
}

// A connection keyed by an interface is pinned to it before its first datagram is processed, so a
// concurrent NewConn for another interface does not take it.
func TestConnOfInterfaceIsPinnedFromTheStart(t *testing.T) {
	s, l := newLinkLocalTestServer(t)
	peer := &net.UDPAddr{IP: net.IPv4(169, 254, 10, 20), Port: 5683}
	cc, _, err := s.getConnOn(l, peer, listenerLocalAddr(l), 3, testLookup, true)
	require.NoError(t, err)
	require.Equal(t, 3, cc.ReplyInterface(nil))
}

// A datagram whose source and destination are of different address families creates no connection and
// does not reach the one of the peer.
func TestServerDropsDatagramOfMixedAddressFamilies(t *testing.T) {
	s, l := newLinkLocalTestServer(t)
	peer := &net.UDPAddr{IP: net.IPv4(198, 51, 100, 7), Port: 5683}
	deliver := func(raddr *net.UDPAddr, dst net.IP) {
		request := []byte{0x50, 0x01, 0x00, 0x01}
		require.NoError(t, s.handleDatagram(l, incomingDatagram{buf: request, raddr: raddr, cm: &coapNet.ControlMessage{Dst: dst, IfIndex: 2}}))
	}
	mapped := &net.UDPAddr{IP: peer.IP.To16(), Port: peer.Port}
	deliver(mapped, net.ParseIP("2001:db8::1"))
	deliver(mapped, net.ParseIP("ff02::fd"))
	deliver(&net.UDPAddr{IP: net.ParseIP("2001:db8::7"), Port: 5683}, net.IPv4(203, 0, 113, 10))
	require.Empty(t, s.getConns())

	cc, _, err := s.getConn(l, peer, nil)
	require.NoError(t, err)
	session, ok := cc.Session().(*Session)
	require.True(t, ok)
	deliver(mapped, net.ParseIP("2001:db8::1"))
	require.Nil(t, session.localSource())
	// The IPv4-mapped forms of both addresses, as a dual-stack socket gives them, are of one family.
	deliver(mapped, net.IPv4(203, 0, 113, 10).To16())
	require.True(t, session.localSource().Equal(net.IPv4(203, 0, 113, 10)))
}

// testLookup is the lookup of a datagram that may create a connection.
var testLookup = connLookup{create: true, received: true}
