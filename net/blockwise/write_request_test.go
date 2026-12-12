package blockwise

import (
	"bytes"
	"context"
	"io"
	"net"
	"testing"
	"time"

	"github.com/plgd-dev/go-coap/v3/message"
	"github.com/plgd-dev/go-coap/v3/message/codes"
	"github.com/plgd-dev/go-coap/v3/message/pool"
	"github.com/plgd-dev/go-coap/v3/net/responsewriter"
	"github.com/stretchr/testify/require"
)

// A request written by WriteMessage whose body does not fit one block is sent
// in Block1 blocks starting with block 0, and each 2.31 (Continue) gets the
// next one (RFC 7959 section 2.5). So is a FETCH Observe registration (RFC 8132
// sections 2.4 and 2.5): the receiver handles it once, with the whole body and
// the Observe option. Nothing of the transfer is left once its last block is
// sent, so the token can be used again, e.g. by the deregistration.
func TestWriteMessageSendsRequestBodyInBlocks(t *testing.T) {
	tests := []struct {
		name    string
		code    codes.Code
		observe bool
	}{
		{name: "FETCH Observe", code: codes.FETCH, observe: true},
		{name: "FETCH", code: codes.FETCH},
		{name: "POST", code: codes.POST},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			sender := New(newTestClient(), time.Minute, func(err error) { t.Log(err) }, nil)
			receiver := New(newTestClient(), time.Minute, func(err error) { t.Log(err) }, nil)
			senderAddr := &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 5683}
			receiverAddr := &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 5684}
			body := bytes.Repeat([]byte{'Q'}, 60)
			token := message.Token{1, 2, 3, 4}

			req := sender.cc.AcquireMessage(context.Background())
			defer sender.cc.ReleaseMessage(req)
			req.SetCode(tt.code)
			req.SetToken(token)
			req.SetType(message.Confirmable)
			require.NoError(t, req.SetPath("/obs"))
			if tt.observe {
				req.SetObserve(0)
			}
			req.SetBody(bytes.NewReader(body))

			var written []*pool.Message
			err := sender.WriteMessage(req, SZX16, uint32(SZX1024.Size()), receiverAddr, func(r *pool.Message) error {
				written = append(written, r)
				return nil
			})
			require.NoError(t, err)
			require.Len(t, written, 1)

			type handledRequest struct {
				body     []byte
				observe  bool
				hasBlock bool
			}
			var handled []handledRequest
			next := func(w *responsewriter.ResponseWriter[*testClient], r *pool.Message) {
				got, errR := r.ReadBody()
				require.NoError(t, errR)
				handled = append(handled, handledRequest{
					body: got, observe: r.HasOption(message.Observe),
					hasBlock: r.HasOption(message.Block1) || r.HasOption(message.RequestTag),
				})
				require.NoError(t, w.SetResponse(codes.Content, message.TextPlain, bytes.NewReader([]byte("ok"))))
			}

			msg := written[0]
			var nums []int64
			for range 16 {
				value, errB := msg.GetOptionUint32(message.Block1)
				require.NoError(t, errB)
				_, num, _, errD := DecodeBlockOption(value)
				require.NoError(t, errD)
				nums = append(nums, num)
				_, errS := msg.Body().Seek(0, io.SeekStart)
				require.NoError(t, errS)
				require.Equal(t, tt.observe, msg.HasOption(message.Observe))

				receiverResp := responsewriter.New(receiver.cc.AcquireMessage(context.Background()), receiver.cc)
				receiver.Handle(receiverResp, msg, SZX16, uint32(SZX1024.Size()), senderAddr, next)
				resp := receiverResp.Message()
				if resp.Code() != codes.Continue {
					require.Equal(t, codes.Content, resp.Code())
					// The connection sends a response with the token of its request.
					resp.SetToken(msg.Token())
					senderResp := responsewriter.New(sender.cc.AcquireMessage(context.Background()), sender.cc)
					sender.Handle(senderResp, resp, SZX16, uint32(SZX1024.Size()), receiverAddr, func(*responsewriter.ResponseWriter[*testClient], *pool.Message) {})
					break
				}
				senderResp := responsewriter.New(sender.cc.AcquireMessage(context.Background()), sender.cc)
				orig := senderResp.Message()
				sender.Handle(senderResp, resp, SZX16, uint32(SZX1024.Size()), receiverAddr, func(*responsewriter.ResponseWriter[*testClient], *pool.Message) {})
				require.NotSame(t, orig, senderResp.Message(), "2.31 Continue did not get the next block")
				msg = senderResp.Message()
			}
			require.Equal(t, []int64{0, 1, 2, 3}, nums)
			require.Equal(t, []handledRequest{{body: body, observe: tt.observe}}, handled)
			require.Nil(t, sender.sendingMessagesCache.Load(token.Hash()), "the transfer must be gone once its last block is sent")
		})
	}
}

// A final response to a block before the last one ends the Block1 transfer of
// a request written by WriteMessage (RFC 7959 section 2.3): the sender sends
// no more blocks and drops the transfer, so its token is free again.
func TestWriteMessageDropsRequestTransferEndedByFinalResponse(t *testing.T) {
	sender := New(newTestClient(), time.Minute, func(err error) { t.Log(err) }, nil)
	receiverAddr := &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 5684}
	token := message.Token{5, 6, 7, 8}

	req := sender.cc.AcquireMessage(context.Background())
	defer sender.cc.ReleaseMessage(req)
	req.SetCode(codes.FETCH)
	req.SetToken(token)
	req.SetType(message.Confirmable)
	require.NoError(t, req.SetPath("/obs"))
	req.SetObserve(0)
	req.SetBody(bytes.NewReader(bytes.Repeat([]byte{'Q'}, 60)))
	err := sender.WriteMessage(req, SZX16, uint32(SZX1024.Size()), receiverAddr, func(*pool.Message) error {
		return nil
	})
	require.NoError(t, err)
	require.NotNil(t, sender.sendingMessagesCache.Load(token.Hash()))

	resp := sender.cc.AcquireMessage(context.Background())
	defer sender.cc.ReleaseMessage(resp)
	resp.SetCode(codes.RequestEntityTooLarge)
	resp.SetToken(token)
	resp.SetType(message.Acknowledgement)
	handled := false
	senderResp := responsewriter.New(sender.cc.AcquireMessage(context.Background()), sender.cc)
	sender.Handle(senderResp, resp, SZX16, uint32(SZX1024.Size()), receiverAddr, func(*responsewriter.ResponseWriter[*testClient], *pool.Message) {
		handled = true
	})
	require.True(t, handled, "the final response must reach the application")
	require.Nil(t, sender.sendingMessagesCache.Load(token.Hash()), "the transfer must be gone once a final response ended it")
}
