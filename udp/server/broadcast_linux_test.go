//go:build linux

package server

import (
	"net"
	"syscall"
	"testing"
	"time"

	coapNet "github.com/plgd-dev/go-coap/v3/net"
	"github.com/stretchr/testify/require"
)

// newBroadcastPeer returns a UDP socket on 127.0.0.1 that may send to a
// broadcast address.
func newBroadcastPeer(t *testing.T) *net.UDPConn {
	t.Helper()
	peer, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	require.NoError(t, err)
	t.Cleanup(func() { _ = peer.Close() })
	raw, err := peer.SyscallConn()
	require.NoError(t, err)
	var errOpt error
	require.NoError(t, raw.Control(func(fd uintptr) {
		errOpt = syscall.SetsockoptInt(int(fd), syscall.SOL_SOCKET, syscall.SO_BROADCAST, 1)
	}))
	require.NoError(t, errOpt)
	return peer
}

// requireLoopbackBroadcastDelivery checks that a datagram peer sends to the
// broadcast address of the loopback network reaches a socket listening on
// the wildcard address, and skips the test where it does not.
func requireLoopbackBroadcastDelivery(t *testing.T, peer *net.UDPConn) {
	t.Helper()
	probe, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4zero})
	require.NoError(t, err)
	defer func() { _ = probe.Close() }()
	want := []byte("broadcast probe")
	_, err = peer.WriteToUDP(want, &net.UDPAddr{IP: net.IPv4(127, 255, 255, 255), Port: probe.LocalAddr().(*net.UDPAddr).Port})
	if err != nil {
		t.Skipf("loopback broadcast unavailable: %v", err)
	}
	require.NoError(t, probe.SetReadDeadline(time.Now().Add(time.Second)))
	buf := make([]byte, len(want)+1)
	n, err := probe.Read(buf)
	if err != nil {
		t.Skipf("loopback broadcast not delivered: %v", err)
	}
	require.Equal(t, want, buf[:n])
}

// A datagram sent to a broadcast address carries no proof of its source: it
// must not close the connection the server has with the address it claims
// to come from. The peer sends a Confirmable request with an unknown
// critical option to the broadcast address of the loopback network, which
// the server, listening on the wildcard address, receives on the
// connection it opened to the peer. The connection keeps serving the peer.
func TestBroadcastRequestKeepsThePeerConnOpen(t *testing.T) {
	l, err := coapNet.NewListenUDP("udp4", "0.0.0.0:0")
	require.NoError(t, err)
	port := l.LocalAddr().(*net.UDPAddr).Port
	s := New()
	served := make(chan error, 1)
	go func() { served <- s.Serve(l) }()
	t.Cleanup(func() {
		s.Stop()
		require.NoError(t, <-served)
	})

	require.Eventually(t, func() bool { return s.getListener() != nil }, 5*time.Second, time.Millisecond)

	peer := newBroadcastPeer(t)
	requireLoopbackBroadcastDelivery(t, peer)
	cc, err := s.NewConn(peer.LocalAddr().(*net.UDPAddr))
	require.NoError(t, err)

	// CON GET, token 0x01, option 25 (unassigned, odd so critical).
	group := []byte{0x41, 0x01, 0x12, 0x34, 0x01, 0xd0, 0x0c}
	_, err = peer.WriteToUDP(group, &net.UDPAddr{IP: net.IPv4(127, 255, 255, 255), Port: port})
	require.NoError(t, err)

	// Loopback delivers each datagram to the receiving socket within the
	// send call, so the server reads the two datagrams in the order sent: once
	// the response to a unicast NON GET (token 0x02) arrives, the broadcast
	// datagram has been handled.
	_, err = peer.WriteToUDP([]byte{0x51, 0x01, 0x12, 0x35, 0x02}, &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: port})
	require.NoError(t, err)
	buf := make([]byte, 64)
	for {
		require.NoError(t, peer.SetReadDeadline(time.Now().Add(5*time.Second)))
		n, errR := peer.Read(buf)
		require.NoError(t, errR, "the unicast request got no response")
		if n >= 5 && buf[4] == 0x02 {
			break
		}
	}
	// The connection closes asynchronously: give a wrongful close time to land.
	select {
	case <-cc.Done():
		require.FailNow(t, "the broadcast datagram closed the connection of the peer")
	case <-time.After(500 * time.Millisecond):
	}
}
