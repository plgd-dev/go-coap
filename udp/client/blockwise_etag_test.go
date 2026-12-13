package client_test

import (
	"bytes"
	"context"
	"fmt"
	"net"
	"testing"
	"time"

	"github.com/plgd-dev/go-coap/v3/message"
	"github.com/plgd-dev/go-coap/v3/message/codes"
	"github.com/plgd-dev/go-coap/v3/net/blockwise"
	"github.com/plgd-dev/go-coap/v3/options"
	"github.com/plgd-dev/go-coap/v3/udp"
	"github.com/plgd-dev/go-coap/v3/udp/coder"
	"github.com/stretchr/testify/require"
)

var (
	etaglessFirst = bytes.Repeat([]byte{1}, 16)
	etaglessLast  = []byte{2, 3}
)

// serveBlock2WithoutETag answers each GET with the block it asks for of a 2.05
// response sent in two blocks without an ETag, piggybacked or as a separate
// Confirmable response, and sends anything else it receives to received.
func serveBlock2WithoutETag(server net.PacketConn, typ message.Type, received chan<- message.Message) {
	buf := make([]byte, 2048)
	for {
		n, addr, err := server.ReadFrom(buf)
		if err != nil {
			return
		}
		req := message.Message{Options: make(message.Options, 0, 16)}
		if _, err = coder.DefaultCoder.Decode(buf[:n], &req); err != nil {
			continue
		}
		if req.Code != codes.GET {
			received <- req
			continue
		}
		var num int64
		if value, errB := req.Options.GetUint32(message.Block2); errB == nil {
			if _, num, _, errB = blockwise.DecodeBlockOption(value); errB != nil {
				return
			}
		}
		payload, more := etaglessFirst, true
		if num > 0 {
			payload, more = etaglessLast, false
		}
		value, err := blockwise.EncodeBlockOption(blockwise.SZX16, num, more)
		if err != nil {
			return
		}
		var encoded [4]byte
		size, err := message.EncodeUint32(encoded[:], value)
		if err != nil {
			return
		}
		resp := message.Message{
			Code: codes.Content, Type: typ, MessageID: req.MessageID, Token: req.Token,
			Options: message.Options{{ID: message.Block2, Value: encoded[:size]}},
			Payload: payload,
		}
		out := make([]byte, 2048)
		if typ == message.Confirmable {
			ack := message.Message{Type: message.Acknowledgement, MessageID: req.MessageID}
			k, errE := coder.DefaultCoder.Encode(ack, out)
			if errE != nil {
				return
			}
			_, _ = server.WriteTo(out[:k], addr)
			resp.MessageID = req.MessageID + 1000
		}
		k, err := coder.DefaultCoder.Encode(resp, out)
		if err != nil {
			return
		}
		_, _ = server.WriteTo(out[:k], addr)
	}
}

// A Get whose 2.05 response comes in blocks without an ETag gets the body by
// default. With WithBlockwiseRequireBlock2ETag, it returns
// ErrBlock2ETagMismatch at once rather than waiting for its context, and a
// Confirmable block is rejected with a Reset rather than retransmitted.
func TestGetBlock2ResponseWithoutETag(t *testing.T) {
	for _, strict := range []bool{false, true} {
		for _, typ := range []message.Type{message.Acknowledgement, message.Confirmable} {
			t.Run(fmt.Sprintf("strict=%v/%v", strict, typ), func(t *testing.T) {
				server, err := net.ListenPacket("udp", "127.0.0.1:0")
				require.NoError(t, err)
				defer server.Close()
				received := make(chan message.Message, 8)
				go serveBlock2WithoutETag(server, typ, received)
				cc, err := udp.Dial(server.LocalAddr().String(),
					options.WithBlockwise(true, blockwise.SZX16, time.Minute),
					options.WithBlockwiseRequireBlock2ETag(strict))
				require.NoError(t, err)
				defer cc.Close()

				ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
				defer cancel()
				start := time.Now()
				resp, err := cc.Get(ctx, "/resource")
				if !strict {
					require.NoError(t, err)
					defer cc.ReleaseMessage(resp)
					body, errR := resp.ReadBody()
					require.NoError(t, errR)
					require.Equal(t, append(append([]byte{}, etaglessFirst...), etaglessLast...), body)
					return
				}
				require.Nil(t, resp)
				require.ErrorIs(t, err, blockwise.ErrBlock2ETagMismatch)
				require.Less(t, time.Since(start), 5*time.Second, "Get must not wait for its context")
				if typ == message.Confirmable {
					select {
					case reply := <-received:
						require.Equal(t, message.Reset, reply.Type)
						require.Equal(t, codes.Empty, reply.Code)
					case <-ctx.Done():
						t.Fatal("the rejected Confirmable response was not answered")
					}
				}
			})
		}
	}
}
