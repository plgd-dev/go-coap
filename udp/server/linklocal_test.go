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
	cc, created, err := s.getConnOn(l, raddr, laddr, cm.GetIfIndex(), true)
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

	s.connsMutex.Lock()
	defer s.connsMutex.Unlock()
	require.Equal(t, 1, s.openPeers[endpointKeyOn(peer, 2)])
	require.Equal(t, 1, s.openPeers[endpointKeyOn(peer, 3)])
	require.NotEqual(t, endpointKeyOn(peer, 2), endpointKeyOn(peer, 3), "each link has its own message ID sequence")
}

func TestNewConnToIPv4LinkLocalPeerKeepsFirstInterface(t *testing.T) {
	s, l := newLinkLocalTestServer(t)
	peer := &net.UDPAddr{IP: net.IPv4(169, 254, 10, 20), Port: 5683}
	local := net.IPv4(169, 254, 1, 1).To4()

	// A conn created by NewConn knows no interface: it takes the peer's
	// datagrams and is pinned to the interface of the first one.
	cc, _, err := s.getConn(l, peer, nil)
	require.NoError(t, err)
	require.Zero(t, cc.ReplyInterface(nil))

	got, created := receive(t, s, l, peer, &coapNet.ControlMessage{Dst: local, IfIndex: 2})
	require.False(t, created)
	require.Same(t, cc, got)
	require.Equal(t, 2, cc.ReplyInterface(nil))

	forged := &coapNet.ControlMessage{Dst: local, IfIndex: 3}
	got, created = receive(t, s, l, peer, forged)
	require.False(t, created)
	require.Same(t, cc, got)
	require.Equal(t, 2, cc.ReplyInterface(nil), "a datagram from another interface must not move the peer")
	require.Equal(t, 2, cc.ReplyInterface(forged), "a reply to it, such as an RST, leaves through the pinned interface")
}

func TestGlobalPeerIsNotPinnedByLinkLocalDestination(t *testing.T) {
	s, l := newLinkLocalTestServer(t)
	peer := &net.UDPAddr{IP: net.IPv4(198, 51, 100, 7), Port: 5683}

	// The wildcard conn created by NewConn takes the datagrams the peer sends
	// to any local address, including a link-local one.
	cc, _, err := s.getConn(l, peer, nil)
	require.NoError(t, err)
	toLinkLocal := &coapNet.ControlMessage{Dst: net.IPv4(169, 254, 1, 1).To4(), IfIndex: 3}
	got, created := receive(t, s, l, peer, toLinkLocal)
	require.False(t, created)
	require.Same(t, cc, got)
	require.Zero(t, cc.ReplyInterface(nil), "later messages to a routable peer follow routing")
	require.Equal(t, 3, cc.ReplyInterface(toLinkLocal), "the direct reply leaves the link it came from")

	// A broadcast to the link-local network addresses a group, not a link-local endpoint.
	broadcast := &coapNet.ControlMessage{Dst: net.IPv4(169, 254, 255, 255).To4(), IfIndex: 4}
	got, _ = receive(t, s, l, peer, broadcast)
	require.Same(t, cc, got, "a broadcast continues on the peer's conn")
	require.True(t, broadcast.IsGroup())
	require.Zero(t, cc.ReplyInterface(broadcast))
	require.Zero(t, cc.ReplyInterface(nil))
}
