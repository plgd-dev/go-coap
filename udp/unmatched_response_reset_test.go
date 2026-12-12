package udp_test

import (
	"bytes"
	"fmt"
	"net"
	"sync"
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
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// RFC 7252 §4.2 and §5.3.2: a Confirmable response whose token matches no
// pending request is rejected with an Empty Reset carrying its Message ID,
// also when blockwise transfers are enabled (the default) and the response
// carries a Block2 option. It must neither be acknowledged nor make the
// endpoint request further blocks.
func TestUnmatchedConfirmableResponseIsReset(t *testing.T) {
	blocks := []struct {
		name   string
		block2 []byte // nil: no Block2 option
	}{
		{name: "no Block2"},
		{name: "Block2 NUM=0 M=1", block2: []byte{0x08}},
		{name: "Block2 NUM=0 M=1 SZX=1024", block2: []byte{0x0e}},
		{name: "Block2 NUM=1 M=1", block2: []byte{0x18}},
		{name: "Block2 NUM=1 M=0", block2: []byte{0x10}},
	}
	sides := []struct {
		name       string
		serverSide bool
		replying   bool
	}{
		{name: "client"},
		{name: "client replying handler", replying: true},
		{name: "server", serverSide: true},
		{name: "server replying handler", serverSide: true, replying: true},
	}
	for _, side := range sides {
		for _, blk := range blocks {
			t.Run(side.name+"/"+blk.name, func(t *testing.T) {
				handler := func(w *responsewriter.ResponseWriter[*client.Conn], r *pool.Message) {
					if side.replying {
						// A handler trying to answer must not turn the unmatched
						// response into an ACK carrying another response.
						assert.NoError(t, w.SetResponse(codes.Content, message.TextPlain, bytes.NewReader([]byte("reply"))))
						return
					}
					client.DefaultConfig.Handler(w, r)
				}
				target, peer := startUnmatchedResponseEndpoint(t, side.serverSide, handler)

				const mid = 0x2345
				var opts []rawOption
				if blk.block2 != nil {
					opts = append(opts, rawOption{id: uint16(message.Block2), val: blk.block2})
				}
				packet := rawMessage(uint8(message.Confirmable), uint8(codes.Content), mid, []byte{0xde, 0xad, 0xbe, 0xef}, opts, bytes.Repeat([]byte{'x'}, 16))
				_, err := peer.WriteToUDP(packet, target)
				require.NoError(t, err)

				buf := make([]byte, 1500)
				require.NoError(t, peer.SetReadDeadline(time.Now().Add(2*time.Second)))
				n, _, err := peer.ReadFromUDP(buf)
				require.NoError(t, err)
				require.Equal(t, []byte{0x70, 0x00, 0x23, 0x45}, buf[:n], "expected an Empty RST with the response MID")

				// Nothing else may follow: no ACK, no request for the next block.
				require.NoError(t, peer.SetReadDeadline(time.Now().Add(300*time.Millisecond)))
				n, _, err = peer.ReadFromUDP(buf)
				var netErr net.Error
				require.ErrorAs(t, err, &netErr, "unexpected datagram % x", buf[:n])
				require.True(t, netErr.Timeout())
			})
		}
	}
}

func startUnmatchedResponseEndpoint(t *testing.T, serverSide bool, handler func(*responsewriter.ResponseWriter[*client.Conn], *pool.Message)) (*net.UDPAddr, *net.UDPConn) {
	t.Helper()
	peer, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, peer.Close()) })

	if serverSide {
		listener, listenErr := coapNet.NewListenUDP("udp4", "127.0.0.1:0")
		require.NoError(t, listenErr)
		t.Cleanup(func() { require.NoError(t, listener.Close()) })
		s := udp.NewServer(options.WithHandlerFunc(handler))
		var wg sync.WaitGroup
		wg.Add(1)
		go func() {
			defer wg.Done()
			assert.NoError(t, s.Serve(listener))
		}()
		t.Cleanup(func() { s.Stop(); wg.Wait() })
		target, resolveErr := net.ResolveUDPAddr("udp4", listener.LocalAddr().String())
		require.NoError(t, resolveErr)
		return target, peer
	}
	cc, err := udp.Dial(peer.LocalAddr().String(), options.WithHandlerFunc(handler))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, cc.Close()); <-cc.Done() })
	target, err := net.ResolveUDPAddr("udp4", cc.LocalAddr().String())
	require.NoError(t, err)
	return target, peer
}

// RFC 7252 §4.1: a handler that answers a Confirmable request with code 0.00
// makes the endpoint send an Empty ACK, which carries nothing after its
// Message ID, whatever token, options or payload the handler set. A peer
// silently ignores any other ACK with code 0.00 (RFC 7252 §4.2).
func TestHandlerEmptyResponseIsSentAsEmptyAcknowledgement(t *testing.T) {
	for _, serverSide := range []bool{false, true} {
		t.Run(fmt.Sprintf("serverSide=%v", serverSide), func(t *testing.T) {
			handler := func(w *responsewriter.ResponseWriter[*client.Conn], _ *pool.Message) {
				assert.NoError(t, w.SetResponse(codes.Empty, message.TextPlain, bytes.NewReader([]byte("body")),
					message.Option{ID: message.ETag, Value: []byte{1}}))
			}
			target, peer := startUnmatchedResponseEndpoint(t, serverSide, handler)

			const mid = 0x3456
			packet := rawMessage(uint8(message.Confirmable), uint8(codes.GET), mid, []byte{0xca, 0xfe}, nil, nil)
			_, err := peer.WriteToUDP(packet, target)
			require.NoError(t, err)

			buf := make([]byte, 1500)
			require.NoError(t, peer.SetReadDeadline(time.Now().Add(2*time.Second)))
			n, _, err := peer.ReadFromUDP(buf)
			require.NoError(t, err)
			require.Equal(t, []byte{0x60, 0x00, 0x34, 0x56}, buf[:n], "expected an Empty ACK with the request MID")
		})
	}
}
