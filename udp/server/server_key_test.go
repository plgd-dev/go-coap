package server

import (
	"errors"
	"fmt"
	"net"
	"runtime"
	"testing"
	"time"

	coapNet "github.com/plgd-dev/go-coap/v3/net"
	"github.com/plgd-dev/go-coap/v3/net/oscore"
	"github.com/plgd-dev/go-coap/v3/udp/client"
	"github.com/stretchr/testify/require"
)

// getOrCreateConn gets or creates the connection of a peer as a received
// datagram does, and initializes a connection it creates (see initConn).
func (s *Server) getOrCreateConn(udpConn *coapNet.UDPConn, raddr, laddr *net.UDPAddr) (cc *client.Conn, created bool, err error) {
	cc, created, err = s.getOrCreateConnOn(udpConn, raddr, laddr, 0, connLookup{create: true, received: true})
	if created {
		s.initConn(udpConn, cc)
	}
	return cc, created, err
}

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
	require.Same(t, wildcardConn, s.findConn(remote, local, 0))
	s.conns[key] = exactConn
	require.Same(t, exactConn, s.findConn(remote, local, 0))
	delete(s.conns, key)
	delete(s.conns, wildcardKey)
	require.Nil(t, s.findConn(remote, local, 0))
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

	// An IPv4 link-local address is keyed per interface, as an IPv6 one is per zone.
	linkLocal := &net.UDPAddr{IP: net.IPv4(169, 254, 0, 7), Port: 5683}
	mappedLinkLocal := &net.UDPAddr{IP: net.ParseIP("::ffff:169.254.0.7"), Port: 5683}
	require.NotEqual(t, endpointKeyOn(linkLocal, 2), endpointKeyOn(linkLocal, 3))
	require.Equal(t, endpointKeyOn(linkLocal, 2), endpointKeyOn(mappedLinkLocal, 2))
	require.Equal(t, getEndpointKey(linkLocal), endpointKeyOn(linkLocal, 0))
	require.NotEqual(t, connKeyOn(linkLocal, local, 2), connKeyOn(linkLocal, local, 3))
	require.Equal(t, endpointKeyOn(ipv4, 2), getEndpointKey(ipv4), "a routable peer is not keyed by interface")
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

	first, created, err := s.getConn(l, remote, &net.UDPAddr{IP: net.IPv4(127, 0, 0, 2), Port: 5683})
	require.NoError(t, err)
	require.True(t, created)
	second, created, err := s.getConn(l, remote, &net.UDPAddr{IP: net.IPv4(127, 0, 0, 3), Port: 5683})
	require.NoError(t, err)
	require.True(t, created)

	// Both conns of the peer have expired: they are closed together, not one
	// per retry, so the datagram is refused only while they are closing
	// (ClosingConnectionsLimitConfig.MaxPerPeer, 2 by default), never given an
	// expired conn.
	// OnClose callbacks that wait keep both conns closing until released.
	_, releaseFirst := blockingOnClose(t, first)
	_, releaseSecond := blockingOnClose(t, second)
	monitor.close.Store(true)
	_, _, err = s.getConn(l, remote, wildcard)
	require.ErrorIs(t, err, ErrPeerClosingConnectionsLimit)
	require.Error(t, first.Context().Err())
	require.Error(t, second.Context().Err())

	releaseFirst()
	releaseSecond()
	<-getClose(first)()
	<-getClose(second)()
	monitor.close.Store(false)
	cc, created, err := s.getConn(l, remote, wildcard)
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

	cc, created, err := s.getConn(l, peerAddr, concrete)
	require.NoError(t, err)
	require.True(t, created)
	got, created, err := s.getConn(l, peerAddr, mcast)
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
			&net.IPNet{IP: net.IPv4(203, 0, 113, 7).To4(), Mask: net.CIDRMask(32, 32)},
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
		net.IPv4(203, 0, 113, 7),
		net.ParseIP("2001:db8::ffff:ffff:ffff:ffff"),
	} {
		require.False(t, b.isBroadcast(ip), ip)
	}
}

func TestBroadcastAddrsRefresh(t *testing.T) {
	b := newBroadcastAddrs()
	var reads int
	var readErr error
	b.interfaceAddrs = func() ([]net.Addr, error) {
		reads++
		if readErr != nil {
			return nil, readErr
		}
		return []net.Addr{&net.IPNet{IP: net.IPv4(192, 168, 1, 10).To4(), Mask: net.CIDRMask(24, 32)}}, nil
	}
	bcast := net.IPv4(192, 168, 1, 255)
	require.True(t, b.isBroadcast(bcast))
	require.True(t, b.isBroadcast(bcast))
	require.Equal(t, 1, reads, "a fresh snapshot is not re-read")

	stale := func() {
		snap := *b.snapshot.Load()
		snap.refreshed = snap.refreshed.Add(-broadcastAddrsRefreshInterval)
		b.snapshot.Store(&snap)
	}
	// While another reader refreshes the stale snapshot, it is used as it is.
	stale()
	b.refreshing.Store(true)
	require.True(t, b.isBroadcast(bcast))
	require.Equal(t, 1, reads)
	b.refreshing.Store(false)

	// A failed read keeps the addresses read before.
	readErr = errors.New("interfaces unavailable")
	require.True(t, b.isBroadcast(bcast))
	require.Equal(t, 2, reads)
	require.False(t, b.refreshing.Load())
	require.True(t, b.isBroadcast(bcast))
	require.Equal(t, 2, reads, "a failed read is not retried before the interval")

	// A failed first read does not replace the snapshot of a concurrent one that succeeded.
	b = newBroadcastAddrs()
	b.interfaceAddrs = func() ([]net.Addr, error) {
		// The concurrent first read succeeds while this one is failing.
		b.snapshot.Store(&broadcastAddrsSnapshot{
			addrs:     map[[net.IPv4len]byte]struct{}{[net.IPv4len]byte(bcast.To4()): {}},
			refreshed: time.Now(),
		})
		return nil, readErr
	}
	require.True(t, b.isBroadcast(bcast))
	require.True(t, b.isBroadcast(bcast))

	// Without any snapshot, a failed read classifies nothing but the limited broadcast address.
	b = newBroadcastAddrs()
	b.interfaceAddrs = func() ([]net.Addr, error) { return nil, readErr }
	require.False(t, b.isBroadcast(bcast))
	require.True(t, b.isBroadcast(net.IPv4bcast))
}

func TestGetConnClosesOnlyItsOwnExpiredConnForConcreteLocalAddress(t *testing.T) {
	l, err := coapNet.NewListenUDP("udp4", "0.0.0.0:0")
	require.NoError(t, err)
	defer l.Close()
	s := New()
	defer s.Stop()
	monitor := &expirationRecordingMonitor{}
	s.cfg.CreateInactivityMonitor = func() client.InactivityMonitor { return monitor }
	remote := &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 56831}
	localA := &net.UDPAddr{IP: net.IPv4(127, 0, 0, 2), Port: 5683}
	localB := &net.UDPAddr{IP: net.IPv4(127, 0, 0, 3), Port: 5683}

	first, created, err := s.getConn(l, remote, localA)
	require.NoError(t, err)
	require.True(t, created)
	second, created, err := s.getConn(l, remote, localB)
	require.NoError(t, err)
	require.True(t, created)

	// Both conns would be found expired, but a datagram to the concrete address A
	// only checks the conn keyed by A: the conn on B keeps serving its exchanges.
	monitor.close.Store(true)
	cc, created, err := s.getConn(l, remote, localA)
	require.NoError(t, err)
	require.True(t, created)
	require.NotSame(t, first, cc)
	require.Error(t, first.Context().Err())
	require.NoError(t, second.Context().Err())
}

func TestFindPeerConnPrefersConnOfTheSameInterface(t *testing.T) {
	l, err := coapNet.NewListenUDP("udp4", "0.0.0.0:0")
	require.NoError(t, err)
	defer l.Close()
	s := New()
	defer s.Stop()
	remote := &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 56832}
	wildcard := &net.UDPAddr{Port: 5683}

	first, created, err := s.getConnOn(l, remote, &net.UDPAddr{IP: net.IPv4(127, 0, 0, 2), Port: 5683}, 1, testLookup, true)
	require.NoError(t, err)
	require.True(t, created)
	second, created, err := s.getConnOn(l, remote, &net.UDPAddr{IP: net.IPv4(127, 0, 0, 3), Port: 5683}, 2, testLookup, true)
	require.NoError(t, err)
	require.True(t, created)

	for _, tc := range []struct {
		ifIndex int
		want    *client.Conn
	}{
		{ifIndex: 2, want: second},
		{ifIndex: 1, want: first},
		{ifIndex: 0, want: first},
		{ifIndex: 3, want: first},
	} {
		cc, isNew, errG := s.getConnOn(l, remote, wildcard, tc.ifIndex, testLookup, true)
		require.NoError(t, errG)
		require.False(t, isNew)
		require.Same(t, tc.want, cc, "ifIndex %d", tc.ifIndex)
	}

	// An expired conn of the interface is skipped for an open one of another interface.
	require.NoError(t, second.Close())
	cc, created, err := s.getConnOn(l, remote, wildcard, 2, testLookup, true)
	require.NoError(t, err)
	require.False(t, created)
	require.Same(t, first, cc)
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
		cm := &coapNet.ControlMessage{Dst: dst}
		laddr, errR := s.resolvePacketLocalAddr(l, cm)
		require.NoError(t, errR)
		require.True(t, laddr.IP.IsUnspecified(), dst)
		require.True(t, cm.IsGroup(), dst)
		require.Nil(t, cm.ReplySource(), "a reply never comes from %v", dst)
	}
	cm := &coapNet.ControlMessage{Dst: net.IPv4(127, 0, 0, 2).To4()}
	laddr, err := s.resolvePacketLocalAddr(l, cm)
	require.NoError(t, err)
	require.True(t, laddr.IP.Equal(net.IPv4(127, 0, 0, 2)))
	require.False(t, cm.IsGroup())
}

func TestResetControlMessageLeavesFromTheConnAddress(t *testing.T) {
	session := &Session{}
	session.setLocalIP(net.IPv4(127, 0, 0, 2).To4())
	group := &coapNet.ControlMessage{Dst: net.IPv4(127, 255, 255, 255).To4(), IfIndex: 4, Group: true}
	rst := session.withLocalIP(resetControlMessage(group, 0))
	require.True(t, rst.Src.Equal(net.IPv4(127, 0, 0, 2)), "an RST to a group datagram leaves from the conn address")
	require.Zero(t, rst.IfIndex, "the conn decides the interface, not the arrival of the datagram")
	rst = session.withLocalIP(resetControlMessage(group, 5))
	require.Equal(t, 5, rst.IfIndex)

	unicast := &coapNet.ControlMessage{Dst: net.IPv4(127, 0, 0, 3).To4(), IfIndex: 4}
	rst = session.withLocalIP(resetControlMessage(unicast, 0))
	require.True(t, rst.Src.Equal(net.IPv4(127, 0, 0, 3)))
	require.Zero(t, rst.IfIndex)

	require.Nil(t, (&Session{}).withLocalIP(resetControlMessage(nil, 0)))
	rst = (&Session{}).withLocalIP(resetControlMessage(group, 0))
	require.Nil(t, rst.Src, "the system chooses the source of an RST to a group datagram")
}

func TestGroupPacketErrorKeepsTheReusedPeerConnOpen(t *testing.T) {
	l, err := coapNet.NewListenUDP("udp4", "0.0.0.0:0")
	require.NoError(t, err)
	defer l.Close()
	s := New()
	defer s.Stop()
	newConn := func(port int) *client.Conn {
		remote := &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: port}
		cc, created, errG := s.getConnOn(l, remote, &net.UDPAddr{IP: net.IPv4(127, 0, 0, 2), Port: 5683}, 0, testLookup, true)
		require.NoError(t, errG)
		require.True(t, created)
		return cc
	}
	requireClosed := func(cc *client.Conn, closed bool, msg string) {
		// The conn closes asynchronously: give a wrongful close time to land.
		select {
		case <-cc.Done():
			require.True(t, closed, msg)
		case <-time.After(100 * time.Millisecond):
			require.False(t, closed, msg)
		}
	}

	// A group request that OSCORE cannot protect is unauthenticated: it
	// keeps the conn that existed open, and closes one it created.
	unprotectable := fmt.Errorf("wrapped: %w", oscore.ErrUnsupportedOption)
	cc := newConn(56833)
	for _, cm := range []*coapNet.ControlMessage{
		{Dst: net.IPv4(224, 0, 1, 187)},
		{Dst: net.IPv4(127, 255, 255, 255), Group: true},
	} {
		s.handlePacketError(l, cc, false, cm, unprotectable)
	}
	requireClosed(cc, false, "an unprotectable group request closed the conn")
	created := newConn(56840)
	s.handlePacketError(l, created, true, &coapNet.ControlMessage{Dst: net.IPv4(224, 0, 1, 187)}, unprotectable)
	requireClosed(created, true, "a conn created for an unprotectable group request was kept")

	// Other errors close the conn, also for group datagrams, e.g. one of a
	// request monitor, whose error closes the conn as documented.
	for _, cm := range []*coapNet.ControlMessage{
		{Dst: net.IPv4(224, 0, 1, 187)},
		{Dst: net.IPv4(127, 0, 0, 2)},
	} {
		cc = newConn(56834 + int(cm.Dst[len(cm.Dst)-1]))
		s.handlePacketError(l, cc, false, cm, errors.New("request monitor: refused"))
		requireClosed(cc, true, "the error left the conn open")
	}
}
