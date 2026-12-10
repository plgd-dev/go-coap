package server

import (
	"net"
	"testing"
	"time"

	"github.com/plgd-dev/go-coap/v3/message"
	"github.com/plgd-dev/go-coap/v3/message/pool"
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
	s.multicastHandler.Store(token.Hash(), func(*responsewriter.ResponseWriter[*client.Conn], *pool.Message) {
		handled <- struct{}{}
	})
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
