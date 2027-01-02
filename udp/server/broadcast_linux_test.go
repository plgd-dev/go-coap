//go:build linux

package server

import (
	"fmt"
	"net"
	"os"
	"syscall"
	"testing"
	"time"

	"github.com/plgd-dev/go-coap/v3/internal/broadcastaddrs"
	"github.com/plgd-dev/go-coap/v3/message"
	"github.com/plgd-dev/go-coap/v3/message/codes"
	"github.com/plgd-dev/go-coap/v3/message/pool"
	coapNet "github.com/plgd-dev/go-coap/v3/net"
	"github.com/plgd-dev/go-coap/v3/net/responsewriter"
	"github.com/plgd-dev/go-coap/v3/udp/client"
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

// requireBroadcastEnvVar names the environment variable that turns a missing
// loopback broadcast into a test failure instead of a skip, for environments
// that are known to support it.
const requireBroadcastEnvVar = "GO_COAP_REQUIRE_BROADCAST"

// skipWithoutBroadcastf skips the test, logging why, when the environment
// cannot deliver loopback broadcast; it fails the test instead when
// requireBroadcastEnvVar is set.
func skipWithoutBroadcastf(t *testing.T, format string, args ...any) {
	t.Helper()
	reason := fmt.Sprintf(format, args...)
	if os.Getenv(requireBroadcastEnvVar) != "" {
		t.Fatalf("%s is set, but %s", requireBroadcastEnvVar, reason)
	}
	t.Skipf("%s (set %s to fail instead)", reason, requireBroadcastEnvVar)
}

// requireLoopbackBroadcastDelivery checks that 127.255.255.255 is a local
// broadcast address and that a datagram a peer sends to it reaches a socket
// listening on the wildcard address, and skips the test where it does not.
func requireLoopbackBroadcastDelivery(t *testing.T) {
	t.Helper()
	if !broadcastaddrs.New(net.InterfaceAddrs).IsBroadcast(net.IPv4(127, 255, 255, 255)) {
		skipWithoutBroadcastf(t, "127.255.255.255 is not a local broadcast address here")
	}
	peer := newBroadcastPeer(t)
	probe, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4zero})
	require.NoError(t, err)
	defer func() { _ = probe.Close() }()
	want := []byte("broadcast probe")
	_, err = peer.WriteToUDP(want, &net.UDPAddr{IP: net.IPv4(127, 255, 255, 255), Port: probe.LocalAddr().(*net.UDPAddr).Port})
	if err != nil {
		skipWithoutBroadcastf(t, "loopback broadcast unavailable: %v", err)
	}
	require.NoError(t, probe.SetReadDeadline(time.Now().Add(time.Second)))
	buf := make([]byte, len(want)+1)
	n, err := probe.Read(buf)
	if err != nil {
		skipWithoutBroadcastf(t, "loopback broadcast not delivered: %v", err)
	}
	require.Equal(t, want, buf[:n])
}

type requestMonitorOption client.RequestMonitorFunc

func (o requestMonitorOption) UDPServerApply(cfg *Config) {
	cfg.RequestMonitor = client.RequestMonitorFunc(o)
}

type handlerOption HandlerFunc

func (o handlerOption) UDPServerApply(cfg *Config) {
	cfg.Handler = HandlerFunc(o)
}

// A datagram sent to a broadcast address carries no proof of its source: it
// must not close the connection the server has with the address it claims
// to come from. The peer sends a GET to the broadcast address of the
// loopback network, which the server, listening on the wildcard address,
// receives on the connection it opened to the peer. The request gets no ACK
// or Reset, and the connection keeps serving the peer.
//
// A request sent to a group is Non-confirmable (RFC 7252 section 8.1), so
// the NON cases are the conforming ones. A NON request with an unrecognized
// critical option is rejected (section 5.4.1), and the server must not send
// a Reset for a NON received by multicast or broadcast (section 8.1), so it
// drops it silently. A NON request it can serve is answered with a NON
// response sent from a unicast address (section 8.2, RFC 1122 section
// 3.2.1.3). The CON cases are nonconforming traffic: the server handles such
// a request defensively as the NON request it should have been, so it
// neither acknowledges it nor sends a Reset or a 4.02 Bad Option, which
// would multiply the traffic sent to a possibly forged source.
func TestBroadcastRequestKeepsThePeerConnOpen(t *testing.T) {
	requireLoopbackBroadcastDelivery(t)
	tests := []struct {
		name string
		// typ is the first header byte: version 1, the type and TKL 1.
		typ byte
		// unknownCritical adds option 25, which the server does not know.
		unknownCritical bool
	}{
		{name: "NON group request with an unknown critical option", typ: 0x51, unknownCritical: true},
		{name: "NON group request answered", typ: 0x51},
		{name: "CON group request with an unknown critical option, nonconforming, handled defensively", typ: 0x41, unknownCritical: true},
		{name: "CON group request answered, nonconforming, handled defensively", typ: 0x41},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			testBroadcastRequestKeepsThePeerConnOpen(t, tc.typ, tc.unknownCritical)
		})
	}
}

func testBroadcastRequestKeepsThePeerConnOpen(t *testing.T, typ byte, unknownCritical bool) {
	l, err := coapNet.NewListenUDP("udp4", "0.0.0.0:0")
	require.NoError(t, err)
	// Serve closes l when it ends; this covers a test that fails before.
	t.Cleanup(func() { _ = l.Close() })
	port := l.LocalAddr().(*net.UDPAddr).Port
	// The monitor runs before the check of critical options: it reports the
	// connection that received the broadcast request.
	broadcastOn := make(chan *client.Conn, 1)
	s := New(requestMonitorOption(func(c *client.Conn, req *pool.Message) (bool, error) {
		if string(req.Token()) == "\x01" {
			select {
			case broadcastOn <- c:
			default:
			}
		}
		return false, nil
	}), handlerOption(func(w *responsewriter.ResponseWriter[*client.Conn], _ *pool.Message) {
		// A success response: error responses to a group request may be
		// suppressed, so they are not what this test is about.
		// The error is not logged: the handler may still run on a connection
		// goroutine after the subtest has ended, and a missing response
		// fails the subtest anyway.
		_ = w.SetResponse(codes.Content, message.TextPlain, nil)
	}))
	served := make(chan error, 1)
	go func() { served <- s.Serve(l) }()
	t.Cleanup(func() {
		s.Stop()
		require.NoError(t, <-served)
	})

	require.Eventually(t, func() bool { return s.getListener() != nil }, 5*time.Second, time.Millisecond)

	peer := newBroadcastPeer(t)
	cc, err := s.NewConn(peer.LocalAddr().(*net.UDPAddr))
	require.NoError(t, err)

	group := []byte{
		typ,        // version 1, type (CON 0x4_ or NON 0x5_), token length 1
		0x01,       // code 0.01 GET
		0x12, 0x34, // message ID 0x1234
		0x01, // token 0x01
	}
	if unknownCritical {
		// Option delta 13 with the extended delta 0x0c (13+12 = 25) and
		// length 0: option 25, unassigned and odd, so critical.
		group = append(group, 0xd0, 0x0c)
	}
	broadcast := net.IPv4(127, 255, 255, 255)
	_, err = peer.WriteToUDP(group, &net.UDPAddr{IP: broadcast, Port: port})
	require.NoError(t, err)

	// Loopback delivers each datagram to the receiving socket within the
	// send call, and one loop reads and handles them in order: once the
	// response to a unicast NON GET (token 0x02) arrives, the broadcast
	// datagram has been read, and an ACK, a Reset or a rejection of it would
	// have arrived before. A response to it from the handler may arrive
	// after, so it is waited for too.
	_, err = peer.WriteToUDP([]byte{0x51, 0x01, 0x12, 0x35, 0x02}, &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: port})
	require.NoError(t, err)
	buf := make([]byte, 64)
	// go-coap answers a group request without the Leisure delay of RFC 7252
	// section 8.2; if one is added, this deadline must exceed it.
	require.NoError(t, peer.SetReadDeadline(time.Now().Add(5*time.Second)))
	unicastAnswered, groupAnswered := false, false
	for !unicastAnswered || (!unknownCritical && !groupAnswered) {
		n, from, errR := peer.ReadFromUDP(buf)
		require.NoError(t, errR, "unicast answered: %v, group answered: %v", unicastAnswered, groupAnswered)
		require.False(t, from.IP.Equal(broadcast), "a reply must not come from a broadcast address")
		// Only an ACK (type 2) or Reset (type 3) echoes the request's MID; a
		// NON response carries a server-generated MID that may match it.
		isAckOrReset := n >= 4 && (buf[0]>>4)&0x3 >= 2
		require.False(t, isAckOrReset && buf[2] == 0x12 && buf[3] == 0x34,
			"a request sent to a group must get no ACK or Reset")
		switch {
		case n >= 5 && buf[0]&0x0f == 1 && buf[4] == 0x02:
			unicastAnswered = true
		case n >= 5 && buf[0]&0x0f == 1 && buf[4] == 0x01:
			// A request with an unrecognized critical option is dropped
			// silently: no response, such as a 4.02, carries its token.
			require.False(t, unknownCritical,
				"a request sent to a group with an unrecognized critical option must get no response")
			require.Equal(t, byte(0x51), buf[0], "the response to a group request must be NON")
			require.Equal(t, byte(codes.Content), buf[1])
			groupAnswered = true
		}
	}
	select {
	case c := <-broadcastOn:
		require.Same(t, cc, c, "the broadcast request must reach the connection of the peer")
	default:
		require.FailNow(t, "the broadcast request was not handled")
	}
	// The connection closes asynchronously: give a wrongful close time to land.
	select {
	case <-cc.Done():
		require.FailNow(t, "the broadcast datagram closed the connection of the peer")
	case <-time.After(500 * time.Millisecond):
	}
}
