package server

import (
	"context"
	"net"
	"runtime"
	"testing"
	"time"

	"github.com/plgd-dev/go-coap/v3/message"
	"github.com/plgd-dev/go-coap/v3/message/codes"
	coapNet "github.com/plgd-dev/go-coap/v3/net"
	"github.com/plgd-dev/go-coap/v3/udp/client"
	"github.com/stretchr/testify/require"
)

// newSourcePeer returns a UDP socket of the peer on 127.0.0.1, which reads what the server sends.
func newSourcePeer(t *testing.T) *net.UDPConn {
	t.Helper()
	peer, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	require.NoError(t, err)
	t.Cleanup(func() { _ = peer.Close() })
	return peer
}

// requireSourceSelection skips the rest of a test that needs the system to send from a chosen local
// address: only Linux sets the source of a datagram from its control message, and 127.0.0.2 is a
// local address there; on macOS lo0 has 127.0.0.1 only, and on Windows the control message is ignored.
func requireSourceSelection(t *testing.T, ip net.IP) {
	t.Helper()
	if runtime.GOOS != "linux" {
		t.Skipf("the system does not send from a chosen source address on %v", runtime.GOOS)
	}
	probe, err := net.ListenUDP("udp4", &net.UDPAddr{IP: ip})
	if err != nil {
		t.Skipf("%v is not a local address: %v", ip, err)
	}
	_ = probe.Close()
}

// requireSentFrom checks the source of the messages of cc without one of their own, first as the
// session sets it, then, where the system supports it, as the peer receives a message on a real socket.
func requireSentFrom(t *testing.T, cc *client.Conn, peer *net.UDPConn, want net.IP) {
	t.Helper()
	session, ok := cc.Session().(*Session)
	require.True(t, ok)
	require.True(t, session.withLocalIP(nil).Src.Equal(want), "session source %v, want %v", session.localSource(), want)

	requireSourceSelection(t, want)
	msg := cc.AcquireMessage(context.Background())
	defer cc.ReleaseMessage(msg)
	msg.SetType(message.NonConfirmable)
	msg.SetCode(codes.Content)
	token, err := message.GetToken()
	require.NoError(t, err)
	msg.SetToken(token)
	require.NoError(t, cc.WriteMessage(msg))

	require.NoError(t, peer.SetReadDeadline(time.Now().Add(time.Second)))
	buf := make([]byte, 1500)
	_, from, err := peer.ReadFromUDP(buf)
	require.NoError(t, err)
	require.True(t, from.IP.Equal(want), "sent from %v, want %v", from.IP, want)
}

// TestWildcardConnSendsFromAdoptedAddress checks that a conn created by a group datagram, once it takes
// a unicast datagram sent to the local address A, sends its messages without a source of their own,
// such as the response to a later group request, from A: the peer's next request is sent to A and
// continues on this conn, instead of on a new one without the exchange's state.
func TestWildcardConnSendsFromAdoptedAddress(t *testing.T) {
	s, l := newLinkLocalTestServer(t)
	peer := newSourcePeer(t)
	raddr, ok := peer.LocalAddr().(*net.UDPAddr)
	require.True(t, ok)
	adopted := net.IPv4(127, 0, 0, 2).To4()

	cc, created := receive(t, s, l, raddr, &coapNet.ControlMessage{Dst: net.IPv4(224, 0, 1, 187).To4()})
	require.True(t, created)
	got, created := receive(t, s, l, raddr, &coapNet.ControlMessage{Dst: adopted})
	require.False(t, created)
	require.Same(t, cc, got)
	got, created = receive(t, s, l, raddr, &coapNet.ControlMessage{Dst: net.IPv4(224, 0, 1, 187).To4()})
	require.False(t, created)
	require.Same(t, cc, got)

	requireSentFrom(t, cc, peer, adopted)
}

// TestNewConnWithLocalAddressOverWildcardConnSendsFromIt checks that NewConn with the local address A,
// which returns the peer's existing conn keyed by a wildcard local address, sends from A, so the peer's
// responses reach that conn.
func TestNewConnWithLocalAddressOverWildcardConnSendsFromIt(t *testing.T) {
	s, l := newLinkLocalTestServer(t)
	peer := newSourcePeer(t)
	raddr, ok := peer.LocalAddr().(*net.UDPAddr)
	require.True(t, ok)
	listenerAddr, err := s.getListenerLocalAddr(l)
	require.NoError(t, err)
	local := &net.UDPAddr{IP: net.IPv4(127, 0, 0, 2).To4(), Port: listenerAddr.Port}

	wildcard, _, err := s.getConn(l, raddr, nil)
	require.NoError(t, err)
	cc, created, err := s.getConn(l, raddr, local)
	require.NoError(t, err)
	require.False(t, created)
	require.Same(t, wildcard, cc)

	requireSentFrom(t, cc, peer, local.IP)
}
