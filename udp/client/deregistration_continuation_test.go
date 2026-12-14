package client_test

import (
	"bytes"
	"context"
	"errors"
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

// TestConnDeregistrationCompletedBySeparateContinuationReply covers a server
// that keeps Observe in the piggybacked first block of its response to a
// deregistration, and answers the request for the rest of it, which has a
// token of its own, with a separate response. That response completes the
// deregistration as a piggybacked one does: whether it carries the rest in
// one message, restarts the representation in one block, or repeats Observe
// in the last block.
func TestConnDeregistrationCompletedBySeparateContinuationReply(t *testing.T) {
	body := bytes.Repeat([]byte("0123456789abcdef"), 2)
	for _, tt := range []struct {
		name  string
		reply func(token message.Token) *pool.Message
		want  []byte
	}{
		{
			name: "whole representation",
			reply: func(token message.Token) *pool.Message {
				return separateReply(token, body)
			},
			want: body,
		},
		{
			name: "restarted in one block",
			reply: func(token message.Token) *pool.Message {
				msg := separateReply(token, []byte("deregistered"))
				msg.SetOptionUint32(message.Block2, encodeBlock2(t, 0, false))
				return msg
			},
			want: []byte("deregistered"),
		},
		{
			name: "last block with Observe",
			reply: func(token message.Token) *pool.Message {
				msg := separateReply(token, body[blockwise.SZX16.Size():])
				msg.SetOptionUint32(message.Block2, encodeBlock2(t, 1, false))
				msg.SetObserve(6)
				return msg
			},
			want: body,
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			testConnDeregistrationCompletedBySeparateContinuationReply(t, body, tt.reply, tt.want)
		})
	}
}

func encodeBlock2(t *testing.T, num int64, more bool) uint32 {
	t.Helper()
	value, err := blockwise.EncodeBlockOption(blockwise.SZX16, num, more)
	require.NoError(t, err)
	return value
}

// separateReply is a non-confirmable 2.05 response with token and payload.
func separateReply(token message.Token, payload []byte) *pool.Message {
	msg := pool.NewMessage(context.Background())
	msg.SetCode(codes.Content)
	msg.SetType(message.NonConfirmable)
	msg.SetToken(token)
	msg.SetContentFormat(message.TextPlain)
	msg.SetBody(bytes.NewReader(payload))
	return msg
}

func testConnDeregistrationCompletedBySeparateContinuationReply(t *testing.T, body []byte, reply func(token message.Token) *pool.Message, want []byte) {
	conn, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	require.NoError(t, err)
	defer func() { _ = conn.Close() }()

	served := make(chan error, 1)
	go func() {
		served <- serveDeregistrationWithSeparateContinuationReply(conn, body, reply)
	}()

	cc, err := udp.Dial(conn.LocalAddr().String(), options.WithBlockwise(true, blockwise.SZX16, 5*time.Second))
	require.NoError(t, err)
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	req, err := cc.NewGetRequest(ctx, "/obs")
	require.NoError(t, err)
	req.SetType(message.Confirmable)
	req.SetObserve(1)
	resp, err := cc.Do(req)
	require.NoError(t, err, "the reply to the continuation completes the deregistration")
	got, err := resp.ReadBody()
	require.NoError(t, err)
	require.Equal(t, want, got)
	cc.ReleaseMessage(resp)
	cc.ReleaseMessage(req)
	require.NoError(t, cc.Close())
	require.NoError(t, conn.Close())
	require.NoError(t, <-served)
}

// serveDeregistrationWithSeparateContinuationReply answers the deregistration
// with its piggybacked first block, with Observe, and the request for the
// next block with an empty acknowledgement, if confirmable, and reply.
func serveDeregistrationWithSeparateContinuationReply(conn *net.UDPConn, body []byte, reply func(token message.Token) *pool.Message) error {
	write := func(msg *pool.Message, addr *net.UDPAddr) error {
		data, err := msg.MarshalWithEncoder(coder.DefaultCoder)
		if err != nil {
			return err
		}
		_, err = conn.WriteToUDP(data, addr)
		return err
	}
	buf := make([]byte, 1500)
	var deregistration message.Token
	for {
		n, addr, err := conn.ReadFromUDP(buf)
		if errors.Is(err, net.ErrClosed) {
			return nil
		}
		if err != nil {
			return err
		}
		req := pool.NewMessage(context.Background())
		if _, err = req.UnmarshalWithDecoder(coder.DefaultCoder, buf[:n]); err != nil {
			return err
		}
		if req.Code() == codes.Empty {
			continue
		}
		if deregistration == nil {
			deregistration = append(message.Token(nil), req.Token()...)
			first := pool.NewMessage(context.Background())
			first.SetCode(codes.Content)
			first.SetType(message.Acknowledgement)
			first.SetMessageID(req.MessageID())
			first.SetToken(req.Token())
			first.SetObserve(5)
			first.SetContentFormat(message.TextPlain)
			value, errE := blockwise.EncodeBlockOption(blockwise.SZX16, 0, true)
			if errE != nil {
				return errE
			}
			first.SetOptionUint32(message.Block2, value)
			first.SetBody(bytes.NewReader(body[:blockwise.SZX16.Size()]))
			if err = write(first, addr); err != nil {
				return err
			}
			continue
		}
		if bytes.Equal(req.Token(), deregistration) || !req.HasOption(message.Block2) {
			continue
		}
		if req.Type() == message.Confirmable {
			ack := pool.NewMessage(context.Background())
			ack.SetCode(codes.Empty)
			ack.SetType(message.Acknowledgement)
			ack.SetMessageID(req.MessageID())
			if err = write(ack, addr); err != nil {
				return err
			}
		}
		msg := reply(req.Token())
		msg.SetMessageID(int32(uint16(req.MessageID() + 1000)))
		if err = write(msg, addr); err != nil {
			return err
		}
	}
}
