package udp_test

import (
	"net"
	"testing"
	"time"

	"github.com/plgd-dev/go-coap/v3/message"
	"github.com/plgd-dev/go-coap/v3/message/codes"
	"github.com/plgd-dev/go-coap/v3/message/pool"
	coapNet "github.com/plgd-dev/go-coap/v3/net"
	"github.com/plgd-dev/go-coap/v3/net/responsewriter"
	"github.com/plgd-dev/go-coap/v3/options"
	"github.com/plgd-dev/go-coap/v3/udp"
	"github.com/plgd-dev/go-coap/v3/udp/client"
	"github.com/stretchr/testify/require"
)

// A server that knows the token of a notification which its connection does not,
// as after a restart, claims it with its UnmatchedResponseHandler: the
// notification is acknowledged. One that the handler does not claim is reset.
func TestServerUnmatchedResponseHandler(t *testing.T) {
	for _, known := range []bool{false, true} {
		name := "peer without a connection"
		if known {
			name = "peer with a connection"
		}
		t.Run(name, func(t *testing.T) {
			testServerUnmatchedResponseHandler(t, known)
		})
	}
}

func testServerUnmatchedResponseHandler(t *testing.T, known bool) {
	l, err := coapNet.NewListenUDP("udp4", "127.0.0.1:0")
	require.NoError(t, err)
	defer func() { _ = l.Close() }()
	claimed := make(chan string, 1)
	s := udp.NewServer(options.WithUnmatchedResponseHandler(
		func(_ *responsewriter.ResponseWriter[*client.Conn], r *pool.Message) bool {
			if r.Token().String() != (message.Token{0x01}).String() {
				return false
			}
			body, errR := r.ReadBody()
			if errR != nil {
				t.Errorf("unexpected error: %v", errR)
				return false
			}
			claimed <- string(body)
			return true
		}))
	served := make(chan error, 1)
	go func() { served <- s.Serve(l) }()
	defer func() {
		s.Stop()
		require.NoError(t, <-served)
	}()

	peer, err := net.Dial("udp4", l.LocalAddr().String())
	require.NoError(t, err)
	defer peer.Close()
	exchange := func(datagram []byte) []byte {
		_, errW := peer.Write(datagram)
		require.NoError(t, errW)
		buf := make([]byte, 1500)
		require.NoError(t, peer.SetReadDeadline(time.Now().Add(5*time.Second)))
		n, errR := peer.Read(buf)
		require.NoError(t, errR)
		return buf[:n]
	}
	if known {
		exchange(rawMessage(uint8(message.Confirmable), uint8(codes.GET), 1, nil, nil, nil))
	}
	observe := []rawOption{{id: uint16(message.Observe), val: []byte{2}}}

	reply := exchange(rawMessage(uint8(message.Confirmable), uint8(codes.Content), 2, []byte{0x01}, observe, []byte("x")))
	require.Equal(t, []byte{0x60, 0x00, 0x00, 0x02}, reply, "expected an Empty ACK")
	require.Equal(t, "x", <-claimed)

	reply = exchange(rawMessage(uint8(message.Confirmable), uint8(codes.Content), 3, []byte{0x02}, observe, []byte("x")))
	require.Equal(t, []byte{0x70, 0x00, 0x00, 0x03}, reply, "expected an Empty RST")
}
