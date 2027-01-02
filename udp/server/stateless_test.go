package server

import (
	"context"
	"net"
	"slices"
	"testing"
	"time"

	"github.com/plgd-dev/go-coap/v3/message"
	"github.com/plgd-dev/go-coap/v3/message/codes"
	"github.com/plgd-dev/go-coap/v3/message/pool"
	coapNet "github.com/plgd-dev/go-coap/v3/net"
	"github.com/plgd-dev/go-coap/v3/net/oscore"
	"github.com/plgd-dev/go-coap/v3/net/responsewriter"
	"github.com/plgd-dev/go-coap/v3/udp/client"
	"github.com/plgd-dev/go-coap/v3/udp/coder"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Datagrams that cannot start anything on a new connection create none, so
// they hold no MaxConnections slot. Confirmable ones are rejected with a Reset.
func TestServerCreatesNoConnectionForNonRequests(t *testing.T) {
	listener, _ := newEvictionListener(t)
	created := make(chan *client.Conn, 16)
	s := New(configOption(func(cfg *Config) {
		cfg.OnNewConn = func(cc *client.Conn) { created <- cc }
	}))
	served := make(chan error, 1)
	go func() { served <- s.Serve(listener) }()
	t.Cleanup(func() {
		s.Stop()
		require.NoError(t, <-served)
	})
	peer, err := net.DialUDP("udp4", nil, listener.LocalAddr().(*net.UDPAddr))
	require.NoError(t, err)
	defer peer.Close()
	reply := func() []byte {
		require.NoError(t, peer.SetReadDeadline(time.Now().Add(200*time.Millisecond)))
		buf := make([]byte, 64)
		n, readErr := peer.Read(buf)
		if readErr != nil {
			return nil
		}
		return buf[:n]
	}

	tests := []struct {
		name     string
		datagram []byte
		reset    bool
	}{
		{name: "ping", datagram: []byte{0x40, 0x00, 0x12, 0x34}, reset: true},
		{name: "confirmable response", datagram: []byte{0x41, 0x45, 0x12, 0x35, 0xaa}, reset: true},
		{name: "confirmable reserved class", datagram: []byte{0x40, 0x21, 0x12, 0x36}, reset: true},
		{name: "empty ack", datagram: []byte{0x60, 0x00, 0x12, 0x37}},
		{name: "reset", datagram: []byte{0x70, 0x00, 0x12, 0x38}},
		{name: "non-confirmable response", datagram: []byte{0x51, 0x45, 0x12, 0x39, 0xaa}},
		{name: "piggybacked response", datagram: []byte{0x61, 0x45, 0x12, 0x3a, 0xaa}},
		{name: "unknown version", datagram: []byte{0x80, 0x01, 0x12, 0x3b}},
		{name: "ack carrying a request", datagram: []byte{0x60, 0x01, 0x12, 0x3c}},
		{name: "reset carrying a request", datagram: []byte{0x71, 0x01, 0x12, 0x3d, 0xaa}},
		{name: "empty datagram", datagram: []byte{}},
		{name: "one byte", datagram: []byte{0x40}},
		{name: "two bytes", datagram: []byte{0x40, 0x01}},
		{name: "three bytes", datagram: []byte{0x50, 0x01, 0x12}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			_, writeErr := peer.Write(tc.datagram)
			require.NoError(t, writeErr)
			got := reply()
			if tc.reset {
				require.Equal(t, []byte{0x70, 0x00, tc.datagram[2], tc.datagram[3]}, got)
			} else {
				require.Nil(t, got)
			}
			require.Zero(t, connCount(s))
			select {
			case <-created:
				t.Fatal("a connection was created")
			default:
			}
		})
	}

	// A request creates one.
	_, err = peer.Write([]byte{0x50, 0x01, 0x12, 0x40})
	require.NoError(t, err)
	select {
	case <-created:
	case <-time.After(5 * time.Second):
		t.Fatal("a request created no connection")
	}
	// Then the connection handles a ping from its peer.
	_, err = peer.Write([]byte{0x40, 0x00, 0x12, 0x41})
	require.NoError(t, err)
	require.Eventually(t, func() bool {
		got := reply()
		return len(got) == 4 && got[0] == 0x70 && got[2] == 0x12 && got[3] == 0x41
	}, 5*time.Second, time.Millisecond)
}

// A response from a new peer to a multicast request of the server still
// reaches a connection, which passes it to the multicast handler.
func TestServerPassesMulticastResponsesToConnection(t *testing.T) {
	listener, _ := newEvictionListener(t)
	handled := make(chan struct{}, 1)
	s := New()
	token := message.Token{0xaa}
	s.multicastHandler.Store(string(token), &multicastResponseHandler{receiverFunc: func(*client.Conn, *pool.Message) {
		handled <- struct{}{}
	}})
	served := make(chan error, 1)
	go func() { served <- s.Serve(listener) }()
	t.Cleanup(func() {
		s.Stop()
		require.NoError(t, <-served)
	})
	peer, err := net.DialUDP("udp4", nil, listener.LocalAddr().(*net.UDPAddr))
	require.NoError(t, err)
	defer peer.Close()
	_, err = peer.Write([]byte{0x51, 0x45, 0x12, 0x35, 0xaa})
	require.NoError(t, err)
	select {
	case <-handled:
	case <-time.After(5 * time.Second):
		t.Fatal("the multicast response did not reach the multicast handler")
	}
}

// A Reset that is not Empty is a format error (RFC 7252 section 4.2): a
// connection ignores it, so a Reset carrying a request code does not reach
// the handler as a request.
func TestConnIgnoresNonEmptyReset(t *testing.T) {
	listener, _ := newEvictionListener(t)
	handled := make(chan uint16, 16)
	s := New(configOption(func(cfg *Config) {
		cfg.Handler = func(_ *responsewriter.ResponseWriter[*client.Conn], r *pool.Message) {
			handled <- uint16(r.MessageID())
		}
	}))
	served := make(chan error, 1)
	go func() { served <- s.Serve(listener) }()
	t.Cleanup(func() {
		s.Stop()
		require.NoError(t, <-served)
	})
	peer, err := net.DialUDP("udp4", nil, listener.LocalAddr().(*net.UDPAddr))
	require.NoError(t, err)
	defer peer.Close()

	for _, datagram := range [][]byte{
		{0x50, 0x01, 0x12, 0x40},       // NON GET: creates the connection
		{0x70, 0x01, 0x12, 0x41},       // RST GET
		{0x71, 0x02, 0x12, 0x42, 0xaa}, // RST POST with a token
		{0x70, 0x45, 0x12, 0x43},       // RST 2.05
		{0x50, 0x01, 0x12, 0x44},       // NON GET
	} {
		_, err = peer.Write(datagram)
		require.NoError(t, err)
	}
	for _, want := range []uint16{0x1240, 0x1244} {
		select {
		case got := <-handled:
			require.Equal(t, want, got)
		case <-time.After(5 * time.Second):
			t.Fatalf("the request %#x was not handled", want)
		}
	}
	select {
	case got := <-handled:
		t.Fatalf("the handler got %#x", got)
	case <-time.After(100 * time.Millisecond):
	}
}

// A Confirmable non-request from a peer without a connection that was sent
// to a group gets no Reset: messages to a group are Non-confirmable (RFC 7252
// section 8.1), and every member of the group would answer a forged source.
// One sent to the server's own address gets one.
func TestServerSendsNoResetForGroupNonRequestWithoutConnection(t *testing.T) {
	listener, _ := newEvictionListener(t)
	s := New()
	t.Cleanup(s.Stop)
	peer, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	require.NoError(t, err)
	defer peer.Close()
	raddr := peer.LocalAddr().(*net.UDPAddr)
	reply := func() []byte {
		require.NoError(t, peer.SetReadDeadline(time.Now().Add(200*time.Millisecond)))
		buf := make([]byte, 64)
		n, _, readErr := peer.ReadFromUDP(buf)
		if readErr != nil {
			return nil
		}
		return buf[:n]
	}
	ping := []byte{0x40, 0x00, 0x12, 0x34}

	unicast := &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 5683}
	wildcard := &net.UDPAddr{IP: net.IPv4zero, Port: 5683}
	for _, tc := range []struct {
		name  string
		cm    *coapNet.ControlMessage
		laddr *net.UDPAddr
	}{
		{name: "multicast", cm: &coapNet.ControlMessage{Dst: net.IPv4(224, 0, 1, 187)}, laddr: wildcard},
		{name: "limited broadcast", cm: &coapNet.ControlMessage{Dst: net.IPv4bcast}, laddr: wildcard},
		{name: "subnet broadcast", cm: &coapNet.ControlMessage{Dst: net.IPv4(127, 0, 0, 1), Group: true}, laddr: wildcard},
		// Without a destination, a listener bound to a group address may have
		// received group traffic.
		{name: "no control message on a multicast listener", laddr: &net.UDPAddr{IP: net.IPv4(224, 0, 1, 187), Port: 5683}},
		{name: "no control message on a broadcast listener", laddr: &net.UDPAddr{IP: net.IPv4bcast, Port: 5683}},
	} {
		s.handleWithoutConn(listener, raddr, tc.laddr, tc.cm, ping)
		require.Nil(t, reply(), "a Reset was sent: %s", tc.name)
	}
	s.handleWithoutConn(listener, raddr, unicast, &coapNet.ControlMessage{Dst: net.IPv4(127, 0, 0, 1)}, ping)
	require.Equal(t, []byte{0x70, 0x00, 0x12, 0x34}, reply())
	// Without a destination, as on Windows, a listener that has joined no
	// group answers, whatever address it is bound to.
	for _, laddr := range []*net.UDPAddr{unicast, wildcard, nil} {
		s.handleWithoutConn(listener, raddr, laddr, nil, ping)
		require.Equal(t, []byte{0x70, 0x00, 0x12, 0x34}, reply(), "no Reset for %v", laddr)
		s.handleWithoutConn(listener, raddr, laddr, &coapNet.ControlMessage{IfIndex: 1}, ping)
		require.Equal(t, []byte{0x70, 0x00, 0x12, 0x34}, reply(), "no Reset for %v without a destination", laddr)
	}
	// One that has joined a group may have received group traffic.
	ifaces, err := net.Interfaces()
	require.NoError(t, err)
	joined := false
	for i := range ifaces {
		if ifaces[i].Flags&net.FlagMulticast != 0 && listener.JoinGroup(&ifaces[i], &net.UDPAddr{IP: net.IPv4(224, 0, 1, 187)}) == nil {
			joined = true
			break
		}
	}
	if !joined {
		t.Skip("cannot join a multicast group")
	}
	require.True(t, listener.HasJoinedGroups())
	s.handleWithoutConn(listener, raddr, wildcard, nil, ping)
	require.Nil(t, reply(), "a Reset was sent by a listener that joined a group")
	s.handleWithoutConn(listener, raddr, unicast, &coapNet.ControlMessage{Dst: net.IPv4(127, 0, 0, 1)}, ping)
	require.Equal(t, []byte{0x70, 0x00, 0x12, 0x34}, reply(), "a known unicast destination is answered")
}

// A response with the token of a multicast request that has ended creates no
// connection, although its handler stays registered until its callbacks return.
func TestDatagramAdmissionIgnoresClosedMulticastHandler(t *testing.T) {
	s := New()
	t.Cleanup(s.Stop)
	token := message.Token{0xaa}
	response := []byte{0x51, 0x45, 0x12, 0x35, 0xaa}
	h := &multicastResponseHandler{receiverFunc: func(*client.Conn, *pool.Message) {}}
	s.multicastHandler.Store(string(token), h)
	create, ignore := s.datagramAdmission(response)
	require.True(t, create)
	require.False(t, ignore)

	h.close()
	create, ignore = s.datagramAdmission(response)
	require.False(t, create)
	require.False(t, ignore)

	// Nor once the discovery's context has ended, before its handler closes.
	listen, cancel := context.WithCancel(context.Background())
	s.multicastHandler.Store(string(token), &multicastResponseHandler{receiverFunc: func(*client.Conn, *pool.Message) {}, listen: listen})
	create, _ = s.datagramAdmission(response)
	require.True(t, create)
	cancel()
	create, _ = s.datagramAdmission(response)
	require.False(t, create)
}

// Only a Confirmable or Non-confirmable response in a response class may
// answer a multicast request of the server, and only a request with a well
// formed header may create a connection.
func TestDatagramAdmission(t *testing.T) {
	s := New()
	t.Cleanup(s.Stop)
	token := message.Token{0xaa}
	s.multicastHandler.Store(string(token), &multicastResponseHandler{receiverFunc: func(*client.Conn, *pool.Message) {}})
	tests := []struct {
		name     string
		datagram []byte
		create   bool
		ignore   bool
	}{
		{name: "CON request", datagram: []byte{0x40, 0x01, 0x12, 0x34}, create: true},
		{name: "NON request with token", datagram: []byte{0x51, 0x01, 0x12, 0x34, 0xbb}, create: true},
		{name: "NON multicast response", datagram: []byte{0x51, 0x45, 0x12, 0x34, 0xaa}, create: true},
		{name: "CON multicast response", datagram: []byte{0x41, 0x84, 0x12, 0x34, 0xaa}, create: true},
		{name: "NON 5.03 multicast response", datagram: []byte{0x51, 0xa3, 0x12, 0x34, 0xaa}, create: true},
		{name: "ACK with multicast token", datagram: []byte{0x61, 0x45, 0x12, 0x34, 0xaa}},
		{name: "RST with multicast token", datagram: []byte{0x71, 0x45, 0x12, 0x34, 0xaa}},
		{name: "class 1 with multicast token", datagram: []byte{0x51, 0x21, 0x12, 0x34, 0xaa}},
		{name: "class 6 with multicast token", datagram: []byte{0x51, 0xc0, 0x12, 0x34, 0xaa}},
		{name: "class 7 with multicast token", datagram: []byte{0x51, 0xff, 0x12, 0x34, 0xaa}},
		{name: "response with another token", datagram: []byte{0x51, 0x45, 0x12, 0x34, 0xbb}},
		{name: "request with token length 9", datagram: append([]byte{0x49, 0x01, 0x12, 0x34}, make([]byte, 9)...)},
		{name: "request with token length 15", datagram: append([]byte{0x4f, 0x01, 0x12, 0x34}, make([]byte, 15)...)},
		{name: "request shorter than its token", datagram: []byte{0x58, 0x01, 0x12, 0x34, 0x01, 0x02}},
		{name: "unknown version", datagram: []byte{0x80, 0x01, 0x12, 0x34}, ignore: true},
		{name: "too short", datagram: []byte{0x40, 0x01, 0x12}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			create, ignore := s.datagramAdmission(tc.datagram)
			require.Equal(t, tc.create, create)
			require.Equal(t, tc.ignore, ignore)
		})
	}
}

// A request with a malformed header from a new peer creates no connection, so
// at the limit it evicts no idle connection; a Confirmable one gets a Reset.
func TestServerMalformedRequestEvictsNothing(t *testing.T) {
	listener, _ := newEvictionListener(t)
	created := make(chan *client.Conn, 16)
	s := New(maxConnectionsOption(1), evictIdleConnectionsOption(time.Nanosecond), configOption(func(cfg *Config) {
		cfg.OnNewConn = func(cc *client.Conn) { created <- cc }
	}))
	served := make(chan error, 1)
	go func() { served <- s.Serve(listener) }()
	t.Cleanup(func() {
		s.Stop()
		require.NoError(t, <-served)
	})
	dial := func() *net.UDPConn {
		peer, err := net.DialUDP("udp4", nil, listener.LocalAddr().(*net.UDPAddr))
		require.NoError(t, err)
		t.Cleanup(func() { _ = peer.Close() })
		return peer
	}
	a := dial()
	_, err := a.Write([]byte{0x50, 0x01, 0x12, 0x40})
	require.NoError(t, err)
	var connA *client.Conn
	select {
	case connA = <-created:
	case <-time.After(5 * time.Second):
		t.Fatal("a request created no connection")
	}
	require.Eventually(t, connA.Idle, 5*time.Second, time.Millisecond)

	b := dial()
	for _, datagram := range [][]byte{
		append([]byte{0x49, 0x01, 0x12, 0x41}, make([]byte, 9)...),
		{0x48, 0x01, 0x12, 0x42, 0x01},
		{0x71, 0x45, 0x12, 0x43, 0xaa},
		{0x51, 0xe0, 0x12, 0x44, 0xaa},
	} {
		_, err = b.Write(datagram)
		require.NoError(t, err)
		if datagram[0]&0x30 == 0 {
			require.NoError(t, b.SetReadDeadline(time.Now().Add(5*time.Second)))
			buf := make([]byte, 16)
			n, readErr := b.Read(buf)
			require.NoError(t, readErr)
			require.Equal(t, []byte{0x70, 0x00, datagram[2], datagram[3]}, buf[:n])
		}
	}
	// A ping from a is answered by its connection with a Reset; it was read
	// after b's datagrams, so those were processed by then.
	_, err = a.Write([]byte{0x40, 0x00, 0x12, 0x45})
	require.NoError(t, err)
	require.NoError(t, a.SetReadDeadline(time.Now().Add(5*time.Second)))
	buf := make([]byte, 64)
	for {
		// Skip the response to a's request.
		n, readErr := a.Read(buf)
		require.NoError(t, readErr)
		if buf[0]&0x30 == 0x30 {
			require.Equal(t, []byte{0x70, 0x00, 0x12, 0x45}, buf[:n])
			break
		}
	}
	select {
	case cc := <-created:
		t.Fatalf("a connection was created for %v", cc.RemoteAddr())
	default:
	}
	select {
	case <-connA.Done():
		t.Fatal("the idle connection was evicted")
	default:
	}
}

// malformedConfirmable returns a Confirmable GET with the message ID mid whose
// only option byte carries the reserved extend marker: its header parses, its
// options do not, so a connection reports it as malformed.
func malformedConfirmable(mid uint16) []byte {
	return []byte{0x40, 0x01, byte(mid >> 8), byte(mid), 0xF0}
}

// confirmablePing returns a CoAP ping with the message ID mid.
func confirmablePing(mid uint16) []byte {
	return []byte{0x40, 0x00, byte(mid >> 8), byte(mid)}
}

// readDatagram reads the next datagram from peer.
func readDatagram(t *testing.T, peer *net.UDPConn, msgAndArgs ...interface{}) []byte {
	t.Helper()
	require.NoError(t, peer.SetReadDeadline(time.Now().Add(5*time.Second)))
	buf := make([]byte, 64)
	n, _, err := peer.ReadFromUDP(buf)
	require.NoError(t, err, msgAndArgs...)
	return buf[:n]
}

// requireOnlyReset reads from peer and requires that the first datagram there
// is the Reset of the message ID mid. A datagram sent before it, such as a
// Reset for a datagram that was to get none, would arrive first, as it was
// written on the loopback interface before the one expected.
func requireOnlyReset(t *testing.T, peer *net.UDPConn, mid uint16, msgAndArgs ...interface{}) {
	t.Helper()
	require.Equal(t, []byte{0x70, 0x00, byte(mid >> 8), byte(mid)}, readDatagram(t, peer, msgAndArgs...), msgAndArgs...)
}

// joinAnyGroup makes l join a multicast group on an interface that can, or
// skips the (sub)test.
func joinAnyGroup(t *testing.T, l *coapNet.UDPConn) {
	t.Helper()
	ifaces, err := net.Interfaces()
	require.NoError(t, err)
	for i := range ifaces {
		if ifaces[i].Flags&net.FlagMulticast != 0 && l.JoinGroup(&ifaces[i], &net.UDPAddr{IP: net.IPv4(224, 0, 1, 187)}) == nil {
			require.True(t, l.HasJoinedGroups())
			return
		}
	}
	t.Skip("cannot join a multicast group")
}

// loopbackIndex returns the index of a loopback interface, or 0 if there is
// none: the arrival interface of a control message without a destination.
func loopbackIndex(t *testing.T) int {
	t.Helper()
	if iface := findLoopback(t); iface != nil {
		return iface.Index
	}
	return 0
}

// loopbackInterface returns a loopback interface, or skips the test if there is
// none.
func loopbackInterface(t *testing.T) *net.Interface {
	t.Helper()
	iface := findLoopback(t)
	if iface == nil {
		t.Skip("no loopback interface")
	}
	return iface
}

func findLoopback(t *testing.T) *net.Interface {
	t.Helper()
	ifaces, err := net.Interfaces()
	require.NoError(t, err)
	for _, iface := range ifaces {
		if iface.Flags&net.FlagLoopback != 0 {
			return &iface
		}
	}
	return nil
}

// localSubnetBroadcast returns the directed broadcast address of a local IPv4
// network (see subnetBroadcast), or skips the (sub)test if there is none.
func localSubnetBroadcast(t *testing.T) net.IP {
	t.Helper()
	addrs, err := net.InterfaceAddrs()
	require.NoError(t, err)
	bcast := subnetBroadcast(addrs)
	if bcast == nil {
		t.Skip("no local IPv4 network with a broadcast address")
	}
	return bcast
}

// subnetBroadcast returns the directed broadcast address of the first IPv4
// network of addrs that has one which a control message does not already take
// for a group address (unlike 169.254.255.255, see ControlMessage.IsGroup), or
// nil if there is none.
func subnetBroadcast(addrs []net.Addr) net.IP {
	for _, a := range addrs {
		ipNet, ok := a.(*net.IPNet)
		if !ok || ipNet.IP.To4() == nil {
			continue
		}
		ones, bits := ipNet.Mask.Size()
		if bits != 8*net.IPv4len || ones >= 8*net.IPv4len-1 {
			continue
		}
		ip4, mask := ipNet.IP.To4(), net.IP(ipNet.Mask).To4()
		bcast := make(net.IP, net.IPv4len)
		for i := range bcast {
			bcast[i] = ip4[i] | ^mask[i]
		}
		if !(&coapNet.ControlMessage{Dst: bcast}).IsGroup() {
			return bcast
		}
	}
	return nil
}

// The broadcast address that TestSessionMarksSubnetBroadcastAsGroup sends to
// is one that only the marking makes a group address.
func TestSubnetBroadcastSkipsKnownGroupAddresses(t *testing.T) {
	ipNet := func(cidr string) net.Addr {
		ip, n, err := net.ParseCIDR(cidr)
		require.NoError(t, err)
		n.IP = ip
		return n
	}
	require.Nil(t, subnetBroadcast([]net.Addr{ipNet("169.254.10.1/16"), ipNet("0.0.0.1/0"), ipNet("10.0.0.1/31"), ipNet("fe80::1/64")}))
	require.Equal(t, net.IPv4(10, 0, 0, 255).To4(), subnetBroadcast([]net.Addr{ipNet("169.254.10.1/16"), ipNet("10.0.0.1/24")}))
}

// groupDestinations returns fresh control messages of datagrams sent to a
// group, as the read path gives them: a multicast address, IPv4 or IPv6, or a
// broadcast address known without the local networks. A directed broadcast
// address of a local network is marked by the read path (see
// TestSessionMarksSubnetBroadcastAsGroup).
func groupDestinations() []*coapNet.ControlMessage {
	return []*coapNet.ControlMessage{
		{Dst: net.IPv4(224, 0, 1, 187)},
		{Dst: net.ParseIP("ff02::fd")},
		{Dst: net.ParseIP("ff05::fd")},
		{Dst: net.IPv4bcast},
		{Dst: net.IPv4(169, 254, 255, 255)},
	}
}

func unicastDestination() *coapNet.ControlMessage {
	return &coapNet.ControlMessage{Dst: net.IPv4(127, 0, 0, 1)}
}

// noDestinations returns fresh control messages that carry no destination: none
// at all, as on Windows, or only the arrival interface.
func noDestinations(t *testing.T) []*coapNet.ControlMessage {
	return []*coapNet.ControlMessage{nil, {IfIndex: loopbackIndex(t)}}
}

// A malformed Confirmable datagram that may have been sent to a group gets no
// Reset either, whether or not it created a connection for its peer: messages
// to a group are Non-confirmable (RFC 7252 section 8.1), and a Reset from
// every member of the group would multiply the traffic sent to a possibly
// forged source. One sent to the server's own address is rejected with a
// Reset (section 4.2), as is one without a destination on a listener that has
// joined no group (as on Windows, which gives no control messages). The
// datagram goes through the steps of handleDatagram after its screening by
// dropGroupConfirmable, which would drop or demote it earlier.
func TestServerSendsNoResetForMalformedGroupConfirmable(t *testing.T) {
	listener, _ := newEvictionListener(t)
	s := New()
	t.Cleanup(s.Stop)
	peer, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	require.NoError(t, err)
	defer peer.Close()
	raddr := peer.LocalAddr().(*net.UDPAddr)
	deliver := func(cm *coapNet.ControlMessage, mid uint16) {
		malformed := malformedConfirmable(mid)
		laddr, errAddr := s.resolvePacketLocalAddr(listener, cm)
		require.NoError(t, errAddr)
		create, ignore := s.datagramAdmission(malformed)
		require.True(t, create)
		require.False(t, ignore)
		cc, _, errConn := s.getConnOn(listener, raddr, laddr, cm.GetIfIndex(), testLookup, true)
		require.NoError(t, errConn)
		errProcess := cc.ProcessNonBlocking(cm, malformed)
		require.True(t, isMalformedMessageError(errProcess), "%v", errProcess)
		s.handlePacketError(listener, cc, false, cm, errProcess)
	}

	mid := uint16(0x1100)
	for _, cm := range append(groupDestinations(), &coapNet.ControlMessage{Dst: net.IPv4(127, 0, 0, 1), Group: true}) {
		mid++
		deliver(cm, mid)
		// A Reset for the datagram sent to the group would be read first.
		mid++
		deliver(unicastDestination(), mid)
		requireOnlyReset(t, peer, mid, "a Reset was sent for the destination %v", cm.Dst)
	}
	// Without a destination, a listener that has joined no group answers.
	for _, cm := range noDestinations(t) {
		mid++
		deliver(cm, mid)
		requireOnlyReset(t, peer, mid, "no Reset without a destination (%v)", cm)
	}
	t.Run("joined group", func(t *testing.T) {
		// One that has joined a group may have received group traffic.
		joinAnyGroup(t, listener)
		for _, cm := range noDestinations(t) {
			mid++
			deliver(cm, mid)
			mid++
			deliver(unicastDestination(), mid)
			requireOnlyReset(t, peer, mid, "a Reset was sent by a listener that joined a group (%v)", cm)
		}
	})
}

// groupConfirmableHarness drives the handling of datagrams from peer by deliver
// for TestServerScreensGroupConfirmable and TestSessionScreensGroupConfirmable.
type groupConfirmableHarness struct {
	peer    *net.UDPConn
	deliver func(cm *coapNet.ControlMessage, datagram []byte)
	// requests receives the type of each request that reaches the handler.
	requests chan message.Type
	// groups are the destinations of the datagrams sent to a group.
	groups []*coapNet.ControlMessage
}

// newGroupConfirmableServer returns a server whose handler reports the type of
// each request to requests and answers it with 2.05 Content.
func newGroupConfirmableServer(t *testing.T, requests chan message.Type) *Server {
	s := New(configOption(func(cfg *Config) {
		cfg.Handler = func(w *responsewriter.ResponseWriter[*client.Conn], r *pool.Message) {
			requests <- r.Type()
			assert.NoError(t, w.SetResponse(codes.Content, message.TextPlain, nil))
		}
	}))
	t.Cleanup(s.Stop)
	return s
}

// request returns the type of the next request that reaches the handler.
func (h *groupConfirmableHarness) request(t *testing.T, msgAndArgs ...interface{}) message.Type {
	t.Helper()
	select {
	case typ := <-h.requests:
		return typ
	case <-time.After(5 * time.Second):
		require.FailNow(t, "no request reached the handler", msgAndArgs...)
		return 0
	}
}

// requireOnlyNonResponse delivers a Non-confirmable request with the token
// token from a unicast address and requires that the first datagram the peer
// reads is the Non-confirmable response to it. The request passes through the
// received message queue of the connection after the datagrams delivered
// before it, so a reply that one of them got from that queue, such as a Reset
// for a response nothing waits for, would be read first.
func (h *groupConfirmableHarness) requireOnlyNonResponse(t *testing.T, mid uint16, token byte, msgAndArgs ...interface{}) {
	t.Helper()
	h.deliver(unicastDestination(), []byte{0x51, 0x01, byte(mid >> 8), byte(mid), token})
	require.Equal(t, message.NonConfirmable, h.request(t, msgAndArgs...), msgAndArgs...)
	resp := readDatagram(t, h.peer, msgAndArgs...)
	require.GreaterOrEqual(t, len(resp), 5, msgAndArgs...)
	require.Equal(t, []byte{0x51, byte(codes.Content)}, resp[:2], msgAndArgs...)
	require.Equal(t, token, resp[4], msgAndArgs...)
}

// run checks that a Confirmable message sent to a group gets no Reset and no
// Acknowledgement from a peer that has a connection: a ping and a response
// nothing waits for are dropped, and a request is processed as a
// Non-confirmable one. The same messages sent to a unicast address are
// answered as before (RFC 7252 section 4.2).
func (h *groupConfirmableHarness) run(t *testing.T) {
	// A Non-confirmable request from the peer gives it a connection.
	mid := uint16(0x3300)
	h.requireOnlyNonResponse(t, mid, 0x01)

	for _, cm := range h.groups {
		// A ping, which the connection answers as it processes the datagram:
		// dropped.
		mid++
		h.deliver(cm, confirmablePing(mid))
		mid++
		h.deliver(unicastDestination(), confirmablePing(mid))
		requireOnlyReset(t, h.peer, mid, "a ping to %v was answered", cm.Dst)

		// A Confirmable response nothing waits for, which the connection
		// rejects from its received message queue: dropped.
		mid++
		h.deliver(cm, []byte{0x41, 0x45, byte(mid >> 8), byte(mid), 0xbb})
		mid++
		h.requireOnlyNonResponse(t, mid, 0x04, "a response to %v was answered", cm.Dst)

		// A Confirmable request: processed as Non-confirmable, so the
		// response is not piggybacked on an Acknowledgement.
		mid++
		h.deliver(cm, []byte{0x41, 0x01, byte(mid >> 8), byte(mid), 0x02})
		require.Equal(t, message.NonConfirmable, h.request(t, "the request to %v", cm.Dst), "the request to %v", cm.Dst)
		resp := readDatagram(t, h.peer)
		require.Equal(t, byte(message.NonConfirmable), resp[0]>>4&0x03, "the response to the request to %v: %x", cm.Dst, resp)
		require.Equal(t, byte(codes.Content), resp[1])
	}

	// The same messages sent to a unicast address are answered.
	mid++
	h.deliver(unicastDestination(), []byte{0x41, 0x45, byte(mid >> 8), byte(mid), 0xbb})
	requireOnlyReset(t, h.peer, mid, "an unmatched Confirmable response was not reset")
	mid++
	h.deliver(unicastDestination(), []byte{0x41, 0x01, byte(mid >> 8), byte(mid), 0x03})
	require.Equal(t, message.Confirmable, h.request(t, "the unicast request"))
	resp := readDatagram(t, h.peer)
	require.Equal(t, []byte{0x61, byte(codes.Content), byte(mid >> 8), byte(mid), 0x03}, resp[:5], "%x", resp)

	// Without a destination, as on Windows, an established connection keeps
	// answering a ping, which cannot be told apart from a unicast one, even
	// when the listener has joined a group.
	for _, cm := range noDestinations(t) {
		mid++
		h.deliver(cm, confirmablePing(mid))
		requireOnlyReset(t, h.peer, mid, "a ping without a destination (%v) was not answered", cm)
	}
}

func newGroupConfirmablePeer(t *testing.T) (*net.UDPConn, *net.UDPAddr) {
	peer, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	require.NoError(t, err)
	t.Cleanup(func() { _ = peer.Close() })
	return peer, peer.LocalAddr().(*net.UDPAddr)
}

// The server screens a Confirmable message sent to a group before its
// connection sees it (dropGroupConfirmable).
func TestServerScreensGroupConfirmable(t *testing.T) {
	listener, _ := newEvictionListener(t)
	requests := make(chan message.Type, 16)
	s := newGroupConfirmableServer(t, requests)
	peer, raddr := newGroupConfirmablePeer(t)
	h := &groupConfirmableHarness{
		peer: peer,
		deliver: func(cm *coapNet.ControlMessage, datagram []byte) {
			require.NoError(t, s.handleDatagram(listener, incomingDatagram{buf: datagram, raddr: raddr, cm: cm}))
		},
		requests: requests,
		// The server drops a datagram of the IPv4 peer to an IPv6 group.
		groups: slices.DeleteFunc(groupDestinations(), func(cm *coapNet.ControlMessage) bool { return coapNet.IsIPv6(cm.Dst) }),
	}
	h.run(t)
}

// The session of a client (Session.processDatagram, which Session.Run calls)
// screens a Confirmable message sent to a group as the server does. A
// connection of the server, which has the same Session, stands in for it.
func TestSessionScreensGroupConfirmable(t *testing.T) {
	listener, _ := newEvictionListener(t)
	requests := make(chan message.Type, 16)
	s := newGroupConfirmableServer(t, requests)
	peer, raddr := newGroupConfirmablePeer(t)
	session, cc := newPeerSession(t, s, listener, raddr)
	h := &groupConfirmableHarness{
		peer: peer,
		deliver: func(cm *coapNet.ControlMessage, datagram []byte) {
			require.NoError(t, session.processDatagram(cc, cm, datagram))
		},
		requests: requests,
		groups:   groupDestinations(),
	}
	h.run(t)
}

// newPeerSession returns a connection of s for the peer raddr and its Session.
func newPeerSession(t *testing.T, s *Server, listener *coapNet.UDPConn, raddr *net.UDPAddr) (*Session, *client.Conn) {
	t.Helper()
	laddr, err := s.resolvePacketLocalAddr(listener, nil)
	require.NoError(t, err)
	cc, _, err := s.getConnOn(listener, raddr, laddr, 0, testLookup, true)
	require.NoError(t, err)
	session, ok := cc.Session().(*Session)
	require.True(t, ok)
	return session, cc
}

// The session of a client rejects a malformed Confirmable datagram as the
// server does: one that may have been sent to a group gets no Reset. The
// datagram is passed to rejectMalformedConfirmable directly, as processDatagram
// would demote or drop it before.
func TestSessionSendsNoResetForMalformedGroupConfirmable(t *testing.T) {
	listener, _ := newEvictionListener(t)
	s := New()
	t.Cleanup(s.Stop)
	peer, raddr := newGroupConfirmablePeer(t)
	session, cc := newPeerSession(t, s, listener, raddr)
	reject := func(cm *coapNet.ControlMessage, mid uint16) {
		errProcess := cc.ProcessNonBlocking(cm, malformedConfirmable(mid))
		var malformedErr *client.MalformedMessageError
		require.ErrorAs(t, errProcess, &malformedErr)
		session.rejectMalformedConfirmable(cc, cm, malformedErr)
	}

	mid := uint16(0x2200)
	for _, cm := range groupDestinations() {
		mid++
		reject(cm, mid)
		mid++
		reject(unicastDestination(), mid)
		requireOnlyReset(t, peer, mid, "a Reset was sent for the destination %v", cm.Dst)
	}
	for _, cm := range noDestinations(t) {
		mid++
		reject(cm, mid)
		requireOnlyReset(t, peer, mid, "no Reset without a destination (%v)", cm)
	}
	t.Run("joined group", func(t *testing.T) {
		joinAnyGroup(t, listener)
		for _, cm := range noDestinations(t) {
			mid++
			reject(cm, mid)
			mid++
			reject(unicastDestination(), mid)
			requireOnlyReset(t, peer, mid, "a Reset was sent by a session that joined a group (%v)", cm)
		}
	})
}

// A datagram that the session of a client reads with the directed broadcast
// address of a local network as its destination, which the control message
// does not mark as Group, is marked as sent to a group, as the server marks
// it, so a ping or a malformed Confirmable message sent there gets no Reset.
func TestSessionMarksSubnetBroadcastAsGroup(t *testing.T) {
	bcast := localSubnetBroadcast(t)
	listener, _ := newEvictionListener(t)
	s := New()
	t.Cleanup(s.Stop)
	peer, raddr := newGroupConfirmablePeer(t)
	session, cc := newPeerSession(t, s, listener, raddr)

	broadcast := &coapNet.ControlMessage{Dst: bcast}
	require.False(t, broadcast.IsGroup())
	require.NoError(t, session.processDatagram(cc, broadcast, confirmablePing(0x4401)))
	require.True(t, broadcast.Group)
	require.NoError(t, session.processDatagram(cc, &coapNet.ControlMessage{Dst: bcast}, malformedConfirmable(0x4402)))
	require.NoError(t, session.processDatagram(cc, unicastDestination(), confirmablePing(0x4403)))
	requireOnlyReset(t, peer, 0x4403, "a Reset was sent for the broadcast destination %v", bcast)
}

// A Q-Block2 request sent to a group, which OSCORE cannot protect (RFC 9177
// section 4.8), is dropped by the session of a client that uses OSCORE as the
// server drops it (isUnprotectableGroupRequest): it may come from anyone, so it
// does not end the session. Other errors still do.
func TestSessionDropsUnprotectableGroupRequest(t *testing.T) {
	masterSecret := []byte("group request OSCORE test secret")
	serverContext, err := oscore.NewContext(oscore.ContextConfig{
		UnsafeVolatileSenderSequence: true,
		AcceptReplayStateLoss:        true,
		MasterSecret:                 masterSecret,
		SenderID:                     []byte("server"),
		RecipientID:                  []byte("client"),
	})
	require.NoError(t, err)
	processor, err := oscore.NewProcessor(oscore.ProcessorConfig{
		Contexts:        []*oscore.Context{serverContext},
		PlaintextPolicy: oscore.PlaintextDisabled,
	})
	require.NoError(t, err)
	listener, _ := newEvictionListener(t)
	s := New(configOption(func(cfg *Config) { cfg.OSCORE = processor }))
	t.Cleanup(s.Stop)
	_, raddr := newGroupConfirmablePeer(t)
	session, cc := newPeerSession(t, s, listener, raddr)
	qBlock2Request := func(mid uint16) []byte {
		m := pool.NewMessage(context.Background())
		m.SetMessage(message.Message{
			Code:      codes.GET,
			Type:      message.NonConfirmable,
			MessageID: int32(mid),
			Token:     message.Token{0x05},
			Options:   message.Options{{ID: message.QBlock2, Value: []byte{0x06}}},
		})
		datagram, errM := m.MarshalWithEncoder(coder.DefaultCoder)
		require.NoError(t, errM)
		return datagram
	}

	mid := uint16(0x5500)
	// The connection itself refuses such a request, so the session has an
	// error to drop.
	require.ErrorIs(t, cc.Process(groupDestinations()[0], qBlock2Request(mid)), oscore.ErrUnsupportedOption)
	for _, cm := range groupDestinations() {
		mid++
		require.NoError(t, session.processDatagram(cc, cm, qBlock2Request(mid)), "the request to %v", cm.Dst)
	}
	t.Run("subnet broadcast", func(t *testing.T) {
		mid++
		require.NoError(t, session.processDatagram(cc, &coapNet.ControlMessage{Dst: localSubnetBroadcast(t)}, qBlock2Request(mid)))
	})
	// Other errors end the session, as before.
	require.Error(t, session.processDatagram(cc, unicastDestination(), make([]byte, session.MaxMessageSize()+1)))
}
