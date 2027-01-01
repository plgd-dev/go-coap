package udp_test

import (
	"bytes"
	"net"
	"testing"
	"time"

	"github.com/plgd-dev/go-coap/v3/message"
	"github.com/plgd-dev/go-coap/v3/message/codes"
	"github.com/plgd-dev/go-coap/v3/message/pool"
	coapNet "github.com/plgd-dev/go-coap/v3/net"
	"github.com/plgd-dev/go-coap/v3/net/blockwise"
	"github.com/plgd-dev/go-coap/v3/net/responsewriter"
	"github.com/plgd-dev/go-coap/v3/options"
	"github.com/plgd-dev/go-coap/v3/udp"
	"github.com/plgd-dev/go-coap/v3/udp/client"
	"github.com/plgd-dev/go-coap/v3/udp/server"
	"github.com/stretchr/testify/require"
)

// serveRequestAsResponse starts a server whose handler answers with the
// message of the request.
func serveRequestAsResponse(t *testing.T, opts ...server.Option) string {
	t.Helper()
	l, err := coapNet.NewListenUDP("udp4", "127.0.0.1:0")
	require.NoError(t, err)
	s := udp.NewServer(append(opts, options.WithHandlerFunc(func(w *responsewriter.ResponseWriter[*client.Conn], r *pool.Message) {
		r.SetCode(codes.Content)
		r.Remove(message.URIPath)
		w.SetMessage(r)
	}))...)
	served := make(chan error, 1)
	go func() { served <- s.Serve(l) }()
	t.Cleanup(func() {
		s.Stop()
		require.NoError(t, l.Close())
		require.NoError(t, <-served)
	})
	return l.LocalAddr().String()
}

func TestRequestSetAsResponseIsKeptForBlock2(t *testing.T) {
	addr, err := net.ResolveUDPAddr("udp4", serveRequestAsResponse(t))
	require.NoError(t, err)
	peer, err := net.DialUDP("udp4", nil, addr)
	require.NoError(t, err)
	defer func() { require.NoError(t, peer.Close()) }()

	// CON POST /a with 1100 bytes in one datagram, then Block2 1/0/1024.
	sendAndReadUDPDatagram(t, peer, append([]byte{0x41, byte(codes.POST), 0, 1, 7, 0xb1, 'a', 0xff}, bytes.Repeat([]byte("A"), 1100)...))
	last := sendAndReadUDPDatagram(t, peer, []byte{0x41, byte(codes.POST), 0, 2, 7, 0xb1, 'a', 0xc1, 0x16})
	require.Equal(t, byte(codes.Content), last[1])
	require.True(t, bytes.HasSuffix(last, append([]byte{0xff}, bytes.Repeat([]byte("A"), 76)...)))
}

func TestGoQBlockRequestSetAsResponseIsSent(t *testing.T) {
	addr := serveRequestAsResponse(t,
		options.WithBlockwise(true, blockwise.SZX128, 30*time.Second),
		options.WithQBlockwise(options.QBlockwiseAuto))
	cc := qDial(t, addr, false, blockwise.SZX1024, options.QBlockwiseOnly, new(qWireCounts))

	payload := qPayload()
	response := qDo(t, cc, codes.PUT, "/q", payload, message.Confirmable)
	require.Equal(t, codes.Content, response.Code())
	got, err := response.ReadBody()
	require.NoError(t, err)
	require.Equal(t, payload, got)
}
