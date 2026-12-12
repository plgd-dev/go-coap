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
// no more blocks and drops the transfer, so its token is free again. A
// notification with the same token does not end it.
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

	// A notification of the observation that the registration refreshes with
	// the same token (RFC 7641 section 3.3.1) does not end the upload.
	notification := sender.cc.AcquireMessage(context.Background())
	defer sender.cc.ReleaseMessage(notification)
	notification.SetCode(codes.Content)
	notification.SetToken(token)
	notification.SetType(message.NonConfirmable)
	notification.SetObserve(7)
	notification.SetBody(bytes.NewReader([]byte("old")))
	notificationResp := responsewriter.New(sender.cc.AcquireMessage(context.Background()), sender.cc)
	sender.Handle(notificationResp, notification, SZX16, uint32(SZX1024.Size()), receiverAddr, func(*responsewriter.ResponseWriter[*testClient], *pool.Message) {})
	require.NotNil(t, sender.sendingMessagesCache.Load(token.Hash()), "a notification must not end the upload")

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

// A BERT block 0 that holds the whole body of a request does not announce
// more blocks (RFC 7959 section 2.2, RFC 8323 section 6), so the receiver
// handles it at once instead of rejecting a block with M set whose size is not
// a multiple of 1024. Its final response ends the transfer.
func TestWriteMessageSendsWholeBodyInOneBERTBlock(t *testing.T) {
	const maxMessageSize = 2048
	for _, viaDo := range []bool{false, true} {
		name := "WriteMessage"
		if viaDo {
			name = "Do"
		}
		t.Run(name, func(t *testing.T) {
			sender := New(newTestClient(), time.Minute, func(err error) { t.Log(err) }, nil)
			receiver := New(newTestClient(), time.Minute, func(err error) { t.Log(err) }, nil)
			senderAddr := &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 5683}
			receiverAddr := &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 5684}
			body := bytes.Repeat([]byte{'B'}, 1500)

			req := sender.cc.AcquireMessage(context.Background())
			defer sender.cc.ReleaseMessage(req)
			req.SetCode(codes.POST)
			req.SetToken(message.Token{9, 9, 9, 9})
			require.NoError(t, req.SetPath("/bert"))
			req.SetBody(bytes.NewReader(body))

			var first *pool.Message
			capture := func(r *pool.Message) {
				first = sender.cc.AcquireMessage(context.Background())
				first.SetCode(r.Code())
				first.SetToken(r.Token())
				first.ResetOptionsTo(r.Options())
				got, errR := r.ReadBody()
				require.NoError(t, errR)
				first.SetBody(bytes.NewReader(got))
			}
			if viaDo {
				_, err := sender.Do(req, SZXBERT, maxMessageSize, receiverAddr, func(r *pool.Message) (*pool.Message, error) {
					capture(r)
					return nil, context.Canceled
				})
				require.ErrorIs(t, err, context.Canceled)
			} else {
				require.NoError(t, sender.WriteMessage(req, SZXBERT, maxMessageSize, receiverAddr, func(r *pool.Message) error {
					capture(r)
					return nil
				}))
			}
			require.NotNil(t, first)
			defer sender.cc.ReleaseMessage(first)
			value, err := first.GetOptionUint32(message.Block1)
			require.NoError(t, err)
			_, num, more, err := DecodeBlockOption(value)
			require.NoError(t, err)
			require.Equal(t, int64(0), num)
			require.False(t, more, "a block holding the whole body must not set M")

			var handled [][]byte
			receiverResp := responsewriter.New(receiver.cc.AcquireMessage(context.Background()), receiver.cc)
			receiver.Handle(receiverResp, first, SZXBERT, maxMessageSize, senderAddr, func(w *responsewriter.ResponseWriter[*testClient], r *pool.Message) {
				got, errR := r.ReadBody()
				require.NoError(t, errR)
				handled = append(handled, got)
				require.NoError(t, w.SetResponse(codes.Changed, message.TextPlain, bytes.NewReader([]byte("ok"))))
			})
			require.Equal(t, [][]byte{body}, handled)
			require.Equal(t, codes.Changed, receiverResp.Message().Code())

			// The final response ends the transfer of the written request.
			resp := receiverResp.Message()
			resp.SetToken(first.Token())
			senderResp := responsewriter.New(sender.cc.AcquireMessage(context.Background()), sender.cc)
			sender.Handle(senderResp, resp, SZXBERT, maxMessageSize, receiverAddr, func(*responsewriter.ResponseWriter[*testClient], *pool.Message) {})
			require.Nil(t, sender.sendingMessagesCache.Load(first.Token().Hash()))
		})
	}
}
