package server

import (
	"context"
	"net"
	"testing"
	"time"

	"github.com/plgd-dev/go-coap/v3/message"
	"github.com/plgd-dev/go-coap/v3/message/pool"
	coapNet "github.com/plgd-dev/go-coap/v3/net"
	"github.com/plgd-dev/go-coap/v3/net/responsewriter"
	"github.com/plgd-dev/go-coap/v3/udp/client"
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

// requireOnlyReset reads from peer and requires that the first datagram there
// is the Reset of the message ID mid. A Reset sent before it, for a datagram
// that was to get none, would arrive first, as the server writes it on the
// loopback interface before the one expected.
func requireOnlyReset(t *testing.T, peer *net.UDPConn, mid uint16, msgAndArgs ...interface{}) {
	t.Helper()
	require.NoError(t, peer.SetReadDeadline(time.Now().Add(5*time.Second)))
	buf := make([]byte, 64)
	n, _, err := peer.ReadFromUDP(buf)
	require.NoError(t, err, msgAndArgs...)
	require.Equal(t, []byte{0x70, 0x00, byte(mid >> 8), byte(mid)}, buf[:n], msgAndArgs...)
}

// joinAnyGroup makes l join a multicast group on an interface that can, or
// skips the test.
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

// groupDestinations are control messages of datagrams sent to a group: a
// multicast address, IPv4 or IPv6, or a broadcast address, which the server
// marks as Group when it is the broadcast address of a local network.
var groupDestinations = []*coapNet.ControlMessage{
	{Dst: net.IPv4(224, 0, 1, 187)},
	{Dst: net.ParseIP("ff02::fd")},
	{Dst: net.ParseIP("ff05::fd")},
	{Dst: net.IPv4bcast},
	{Dst: net.IPv4(169, 254, 255, 255)},
	{Dst: net.IPv4(127, 0, 0, 1), Group: true},
}

// A malformed Confirmable datagram that may have been sent to a group gets no
// Reset either, whether or not it created a connection for its peer: messages
// to a group are Non-confirmable (RFC 7252 section 8.1), and a Reset from
// every member of the group would multiply the traffic sent to a possibly
// forged source. One sent to the server's own address is rejected with a
// Reset (section 4.2), as is one without a destination on a listener that has
// joined no group (as on Windows, which gives no control messages).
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
	unicast := func() *coapNet.ControlMessage {
		return &coapNet.ControlMessage{Dst: net.IPv4(127, 0, 0, 1)}
	}

	mid := uint16(0x1100)
	for _, cm := range groupDestinations {
		mid++
		deliver(cm, mid)
		// A Reset for the datagram sent to the group would be read first.
		mid++
		deliver(unicast(), mid)
		requireOnlyReset(t, peer, mid, "a Reset was sent for the destination %v", cm.Dst)
	}
	// Without a destination, a listener that has joined no group answers.
	for _, cm := range []*coapNet.ControlMessage{nil, {IfIndex: 1}} {
		mid++
		deliver(cm, mid)
		requireOnlyReset(t, peer, mid, "no Reset without a destination (%v)", cm)
	}
	// One that has joined a group may have received group traffic.
	joinAnyGroup(t, listener)
	for _, cm := range []*coapNet.ControlMessage{nil, {IfIndex: 1}} {
		mid++
		deliver(cm, mid)
		mid++
		deliver(unicast(), mid)
		requireOnlyReset(t, peer, mid, "a Reset was sent by a listener that joined a group (%v)", cm)
	}
}

// The session of a client (Session.Run) rejects a malformed Confirmable
// datagram as the server does: one that may have been sent to a group gets no
// Reset.
func TestSessionSendsNoResetForMalformedGroupConfirmable(t *testing.T) {
	listener, _ := newEvictionListener(t)
	s := New()
	t.Cleanup(s.Stop)
	peer, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	require.NoError(t, err)
	defer peer.Close()
	raddr := peer.LocalAddr().(*net.UDPAddr)
	laddr, err := s.resolvePacketLocalAddr(listener, nil)
	require.NoError(t, err)
	cc, _, err := s.getConnOn(listener, raddr, laddr, 0, testLookup, true)
	require.NoError(t, err)
	session, ok := cc.Session().(*Session)
	require.True(t, ok)
	reject := func(cm *coapNet.ControlMessage, mid uint16) {
		errProcess := cc.ProcessNonBlocking(cm, malformedConfirmable(mid))
		var malformedErr *client.MalformedMessageError
		require.ErrorAs(t, errProcess, &malformedErr)
		session.rejectMalformedConfirmable(cc, cm, malformedErr)
	}
	unicast := func() *coapNet.ControlMessage {
		return &coapNet.ControlMessage{Dst: net.IPv4(127, 0, 0, 1)}
	}

	mid := uint16(0x2200)
	for _, cm := range groupDestinations {
		mid++
		reject(cm, mid)
		mid++
		reject(unicast(), mid)
		requireOnlyReset(t, peer, mid, "a Reset was sent for the destination %v", cm.Dst)
	}
	for _, cm := range []*coapNet.ControlMessage{nil, {IfIndex: 1}} {
		mid++
		reject(cm, mid)
		requireOnlyReset(t, peer, mid, "no Reset without a destination (%v)", cm)
	}
	joinAnyGroup(t, listener)
	for _, cm := range []*coapNet.ControlMessage{nil, {IfIndex: 1}} {
		mid++
		reject(cm, mid)
		mid++
		reject(unicast(), mid)
		requireOnlyReset(t, peer, mid, "a Reset was sent by a session that joined a group (%v)", cm)
	}
}
