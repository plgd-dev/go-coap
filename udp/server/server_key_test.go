package server

import (
	"net"
	"runtime"
	"testing"
	"time"

	coapNet "github.com/plgd-dev/go-coap/v3/net"
	"github.com/plgd-dev/go-coap/v3/udp/client"
	"github.com/stretchr/testify/require"
)

func TestGetConnKeyIgnoresMulticastLocalAddress(t *testing.T) {
	raddr := &net.UDPAddr{IP: net.ParseIP("2001:db8::1"), Port: 56830}
	mcastV6 := &net.UDPAddr{IP: net.ParseIP("ff02::fd"), Port: 5683}
	mcastV4 := &net.UDPAddr{IP: net.ParseIP("224.0.1.187"), Port: 5683}
	normalized := &net.UDPAddr{Port: 5683}

	require.Equal(t, getConnKey(raddr, mcastV6), getConnKey(raddr, normalized))
	require.Equal(t, getConnKey(raddr, mcastV4), getConnKey(raddr, normalized))
}

func TestGetOrCreateConnMatchesWildcardLocalAddressToPeerConn(t *testing.T) {
	l, err := coapNet.NewListenUDP("udp4", "0.0.0.0:0")
	require.NoError(t, err)
	defer l.Close()
	s := New()
	defer s.Stop()
	remote := &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 56830}
	concrete := &net.UDPAddr{IP: net.IPv4(127, 0, 0, 2), Port: 5683}
	wildcard := &net.UDPAddr{Port: 5683}

	first, created, err := s.getOrCreateConn(l, remote, concrete)
	require.NoError(t, err)
	require.True(t, created)
	same, created, err := s.getOrCreateConn(l, remote, wildcard)
	require.NoError(t, err)
	require.False(t, created)
	require.Same(t, first, same)
}

func TestGetConnKeyKeepsUnicastLocalAddressDistinct(t *testing.T) {
	raddr := &net.UDPAddr{IP: net.ParseIP("2001:db8::1"), Port: 56830}
	laddrA := &net.UDPAddr{IP: net.ParseIP("2001:db8::10"), Port: 5683}
	laddrB := &net.UDPAddr{IP: net.ParseIP("2001:db8::11"), Port: 5683}

	require.NotEqual(t, getConnKey(raddr, laddrA), getConnKey(raddr, laddrB))
}

func TestGetConnKeyNormalizesUnspecifiedLocalAddress(t *testing.T) {
	raddr := &net.UDPAddr{IP: net.ParseIP("192.0.2.1"), Port: 56830}
	unspecifiedV4 := &net.UDPAddr{IP: net.IPv4zero, Port: 5683}
	unspecifiedV6 := &net.UDPAddr{IP: net.IPv6zero, Port: 5683}
	normalized := &net.UDPAddr{Port: 5683}

	require.Equal(t, getConnKey(raddr, unspecifiedV4), getConnKey(raddr, normalized))
	require.Equal(t, getConnKey(raddr, unspecifiedV6), getConnKey(raddr, normalized))
}

func TestFindConnPrefersExactMatchAndFallsBackToWildcard(t *testing.T) {
	s := New()
	defer s.Stop()
	remote := &net.UDPAddr{IP: net.IPv4(192, 0, 2, 1), Port: 12345}
	local := &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 5683}
	wildcard := &net.UDPAddr{Port: local.Port}
	exactConn := &client.Conn{}
	wildcardConn := &client.Conn{}
	key := getConnKey(remote, local)
	wildcardKey := getConnKey(remote, wildcard)

	s.conns[wildcardKey] = wildcardConn
	require.Same(t, wildcardConn, s.findConn(key, remote, local))
	s.conns[key] = exactConn
	require.Same(t, exactConn, s.findConn(key, remote, local))
	delete(s.conns, key)
	delete(s.conns, wildcardKey)
	require.Nil(t, s.findConn(key, remote, local))
}

func TestEndpointKeyNormalizesIPv4AndPreservesIPv6Zone(t *testing.T) {
	ipv4 := &net.UDPAddr{IP: net.IP{192, 0, 2, 1}, Port: 5683}
	mapped := &net.UDPAddr{IP: net.ParseIP("::ffff:192.0.2.1"), Port: 5683, Zone: "ignored"}
	local := &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 5683}
	require.Equal(t, getEndpointKey(ipv4), getEndpointKey(mapped))
	require.Equal(t, getConnKey(ipv4, local), getConnKey(mapped, local))
	require.NotEqual(t, getEndpointKey(ipv4), getEndpointKey(&net.UDPAddr{IP: ipv4.IP, Port: 5684}))

	zone1 := &net.UDPAddr{IP: net.ParseIP("fe80::1"), Port: 5683, Zone: "eth0"}
	zone2 := &net.UDPAddr{IP: net.ParseIP("fe80::1"), Port: 5683, Zone: "eth1"}
	require.NotEqual(t, getEndpointKey(zone1), getEndpointKey(zone2))
}

func TestNormalizedEndpointSharesSequenceAcrossConnections(t *testing.T) {
	s := New(endpointMessageIDCacheOption{MaxEntries: 1})
	defer s.Stop()
	listener, err := coapNet.NewListenUDP("udp4", "127.0.0.1:0")
	require.NoError(t, err)
	defer listener.Close()
	ipv4 := &net.UDPAddr{IP: net.IP{192, 0, 2, 1}, Port: 5683}
	mapped := &net.UDPAddr{IP: net.ParseIP("::ffff:192.0.2.1"), Port: 5683, Zone: "ignored"}
	local1 := &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 5683}
	local2 := &net.UDPAddr{IP: net.IPv4(127, 0, 0, 2), Port: 5683}
	first, created, err := s.getOrCreateConn(listener, ipv4, local1)
	require.NoError(t, err)
	require.True(t, created)
	last := first.GetMessageID()
	second, created, err := s.getOrCreateConn(listener, mapped, local2)
	require.NoError(t, err)
	require.True(t, created)
	require.Equal(t, (last+1)&0xffff, second.GetMessageID())
	<-getClose(first)()
	<-getClose(second)()
	reconnected, created, err := s.getOrCreateConn(listener, mapped, local1)
	require.NoError(t, err)
	require.True(t, created)
	require.Equal(t, (last+2)&0xffff, reconnected.GetMessageID())
	<-getClose(reconnected)()
}

func TestGetConnSkipsExpiredPeerConnsForWildcardLocalAddress(t *testing.T) {
	l, err := coapNet.NewListenUDP("udp4", "0.0.0.0:0")
	require.NoError(t, err)
	defer l.Close()
	s := New()
	defer s.Stop()
	monitor := &expirationRecordingMonitor{}
	s.cfg.CreateInactivityMonitor = func() client.InactivityMonitor { return monitor }
	remote := &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 56830}
	wildcard := &net.UDPAddr{Port: 5683}

	first, created, err := s.getConn(l, remote, &net.UDPAddr{IP: net.IPv4(127, 0, 0, 2), Port: 5683}, true)
	require.NoError(t, err)
	require.True(t, created)
	second, created, err := s.getConn(l, remote, &net.UDPAddr{IP: net.IPv4(127, 0, 0, 3), Port: 5683}, true)
	require.NoError(t, err)
	require.True(t, created)

	// Both conns of the peer have expired: they are closed together, not one
	// per retry, so the datagram is refused only while they are closing
	// (maxClosingConnsPerPeer), never given an expired conn.
	// OnClose callbacks that wait keep both conns closing until released.
	_, releaseFirst := blockingOnClose(t, first)
	_, releaseSecond := blockingOnClose(t, second)
	monitor.close.Store(true)
	_, _, err = s.getConn(l, remote, wildcard, true)
	require.ErrorIs(t, err, errConnectionClosing)
	require.Error(t, first.Context().Err())
	require.Error(t, second.Context().Err())

	releaseFirst()
	releaseSecond()
	<-getClose(first)()
	<-getClose(second)()
	monitor.close.Store(false)
	cc, created, err := s.getConn(l, remote, wildcard, true)
	require.NoError(t, err)
	require.True(t, created)
	require.NoError(t, cc.Context().Err())
}

// The peer sends the datagrams that continue an exchange to the source address of the response. For a conn
// keyed by a concrete local address, the response to a multicast request must leave from that address.
func TestConnWithConcreteLocalAddressRespondsFromItToMulticastRequest(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("needs a second loopback address")
	}
	l, err := coapNet.NewListenUDP("udp4", "0.0.0.0:0")
	require.NoError(t, err)
	defer l.Close()
	lAddr, ok := l.LocalAddr().(*net.UDPAddr)
	require.True(t, ok)
	s := New()
	defer s.Stop()
	peer, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	require.NoError(t, err)
	defer peer.Close()
	peerAddr, ok := peer.LocalAddr().(*net.UDPAddr)
	require.True(t, ok)
	// not the address the kernel chooses for a datagram to the peer
	concrete := &net.UDPAddr{IP: net.IPv4(127, 0, 0, 2), Port: lAddr.Port}
	mcast := &net.UDPAddr{IP: net.IPv4(224, 0, 1, 187), Port: lAddr.Port}

	cc, created, err := s.getConn(l, peerAddr, concrete, true)
	require.NoError(t, err)
	require.True(t, created)
	got, created, err := s.getConn(l, peerAddr, mcast, true)
	require.NoError(t, err)
	require.False(t, created)
	require.Same(t, cc, got)

	// NON GET, token 0xaa
	err = cc.Process(&coapNet.ControlMessage{Dst: mcast.IP}, []byte{0x51, 0x01, 0x12, 0x34, 0xaa})
	require.NoError(t, err)
	err = peer.SetReadDeadline(time.Now().Add(time.Second))
	require.NoError(t, err)
	resp := make([]byte, 64)
	_, from, err := peer.ReadFromUDP(resp)
	require.NoError(t, err)
	require.Equal(t, concrete.String(), from.String())
}

func TestBroadcastAddrs(t *testing.T) {
	b := newBroadcastAddrs()
	b.interfaceAddrs = func() ([]net.Addr, error) {
		return []net.Addr{
			&net.IPNet{IP: net.IPv4(192, 168, 1, 10).To4(), Mask: net.CIDRMask(25, 32)},
			&net.IPNet{IP: net.IPv4(10, 0, 3, 4).To4(), Mask: net.CIDRMask(16, 32)},
			&net.IPNet{IP: net.IPv4(198, 51, 100, 0).To4(), Mask: net.CIDRMask(31, 32)},
			&net.IPNet{IP: net.ParseIP("2001:db8::1"), Mask: net.CIDRMask(64, 128)},
		}, nil
	}
	for _, ip := range []net.IP{
		net.IPv4bcast,
		net.IPv4(192, 168, 1, 127),
		net.IPv4(192, 168, 1, 127).To4(),
		net.IPv4(10, 0, 255, 255),
	} {
		require.True(t, b.isBroadcast(ip), ip)
	}
	for _, ip := range []net.IP{
		net.IPv4(192, 168, 1, 10),
		net.IPv4(192, 168, 1, 255),
		net.IPv4(10, 0, 1, 255),
		net.IPv4(198, 51, 100, 1),
		net.ParseIP("2001:db8::ffff:ffff:ffff:ffff"),
	} {
		require.False(t, b.isBroadcast(ip), ip)
	}
}

func TestResolvePacketLocalAddrKeepsWildcardForBroadcast(t *testing.T) {
	l, err := coapNet.NewListenUDP("udp4", "0.0.0.0:0")
	require.NoError(t, err)
	defer l.Close()
	s := New()
	defer s.Stop()
	s.broadcastAddrs.interfaceAddrs = func() ([]net.Addr, error) {
		return []net.Addr{&net.IPNet{IP: net.IPv4(127, 0, 0, 1).To4(), Mask: net.CIDRMask(8, 32)}}, nil
	}

	for _, dst := range []net.IP{net.IPv4(127, 255, 255, 255).To4(), net.IPv4(127, 255, 255, 255), net.IPv4bcast} {
		laddr, errR := s.resolvePacketLocalAddr(l, &coapNet.ControlMessage{Dst: dst})
		require.NoError(t, errR)
		require.True(t, laddr.IP.IsUnspecified(), dst)
	}
	laddr, err := s.resolvePacketLocalAddr(l, &coapNet.ControlMessage{Dst: net.IPv4(127, 0, 0, 2).To4()})
	require.NoError(t, err)
	require.True(t, laddr.IP.Equal(net.IPv4(127, 0, 0, 2)))
}
