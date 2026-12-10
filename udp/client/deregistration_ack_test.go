package client_test

import (
	"bytes"
	"context"
	"net"
	"testing"
	"time"

	"github.com/plgd-dev/go-coap/v3/message"
	"github.com/plgd-dev/go-coap/v3/message/codes"
	"github.com/plgd-dev/go-coap/v3/message/pool"
	"github.com/plgd-dev/go-coap/v3/net/blockwise"
	"github.com/plgd-dev/go-coap/v3/options"
	"github.com/plgd-dev/go-coap/v3/udp"
	"github.com/plgd-dev/go-coap/v3/udp/coder"
	"github.com/stretchr/testify/require"
)

// TestConnDeregistrationSkipsUnmatchedACKWithObserve checks that an
// acknowledgement with Observe that no request of the client waits for, such
// as a delayed duplicate of the registration's piggybacked response, is not
// taken for the response to a deregistration, and that its first block does
// not start a block-wise transfer.
func TestConnDeregistrationSkipsUnmatchedACKWithObserve(t *testing.T) {
	for _, tt := range []struct {
		name  string
		block bool
	}{
		{name: "one message"},
		{name: "first block", block: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			testConnDeregistrationSkipsUnmatchedACKWithObserve(t, tt.block)
		})
	}
}

func testConnDeregistrationSkipsUnmatchedACKWithObserve(t *testing.T, block bool) {
	conn, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	require.NoError(t, err)
	defer func() { _ = conn.Close() }()

	// The server answers the deregistration with a stale acknowledgement of
	// another message ID, then with its piggybacked response. It reports
	// every later request, such as one for a further block.
	later := make(chan *pool.Message, 4)
	served := make(chan error, 1)
	go func() {
		buf := make([]byte, 1500)
		first := true
		for {
			n, addr, errR := conn.ReadFromUDP(buf)
			if errR != nil {
				served <- nil
				return
			}
			req := pool.NewMessage(context.Background())
			if _, errR = req.UnmarshalWithDecoder(coder.DefaultCoder, buf[:n]); errR != nil {
				served <- errR
				return
			}
			if !first {
				later <- req
				continue
			}
			first = false
			stale := pool.NewMessage(context.Background())
			stale.SetCode(codes.Content)
			stale.SetType(message.Acknowledgement)
			stale.SetMessageID(int32(uint16(req.MessageID() + 1000)))
			stale.SetToken(req.Token())
			stale.SetObserve(3)
			stale.SetContentFormat(message.TextPlain)
			payload := []byte("late")
			if block {
				value, errE := blockwise.EncodeBlockOption(blockwise.SZX16, 0, true)
				if errE != nil {
					served <- errE
					return
				}
				stale.SetOptionUint32(message.Block2, value)
				payload = bytes.Repeat([]byte("late"), 4)
			}
			stale.SetBody(bytes.NewReader(payload))
			response := pool.NewMessage(context.Background())
			response.SetCode(codes.Content)
			response.SetType(message.Acknowledgement)
			response.SetMessageID(req.MessageID())
			response.SetToken(req.Token())
			response.SetContentFormat(message.TextPlain)
			response.SetBody(bytes.NewReader([]byte("deregistered")))
			for _, msg := range []*pool.Message{stale, response} {
				data, errM := msg.MarshalWithEncoder(coder.DefaultCoder)
				if errM != nil {
					served <- errM
					return
				}
				if _, errM = conn.WriteToUDP(data, addr); errM != nil {
					served <- errM
					return
				}
			}
		}
	}()

	cc, err := udp.Dial(conn.LocalAddr().String(), options.WithBlockwise(true, blockwise.SZX16, time.Second))
	require.NoError(t, err)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	req, err := cc.NewGetRequest(ctx, "/obs")
	require.NoError(t, err)
	req.SetType(message.Confirmable)
	req.SetObserve(1)
	resp, err := cc.Do(req)
	require.NoError(t, err)
	body, err := resp.ReadBody()
	require.NoError(t, err)
	require.Equal(t, []byte("deregistered"), body)
	cc.ReleaseMessage(resp)
	cc.ReleaseMessage(req)
	// A request for a further block of the stale response would follow at
	// once.
	time.Sleep(100 * time.Millisecond)
	select {
	case got := <-later:
		t.Fatalf("unexpected request after the deregistration: %v", got)
	default:
	}
	require.NoError(t, cc.Close())
	require.NoError(t, conn.Close())
	require.NoError(t, <-served)
}
