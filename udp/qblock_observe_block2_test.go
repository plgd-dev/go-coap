package udp_test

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

// A legacy RFC 7959 Block2 notification arriving after a Q-Block2 notification
// started the observation's Q route must be reassembled, not truncated.
func TestQBlockObserveLegacyBlock2NotificationReassembled(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	server, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	require.NoError(t, err)
	defer server.Close()
	require.NoError(t, server.SetDeadline(time.Now().Add(10*time.Second)))

	cc, err := udp.Dial(server.LocalAddr().String(),
		options.WithQBlockwise(options.QBlockwiseOnly),
		options.WithBlockwise(true, blockwise.SZX16, 5*time.Second),
	)
	require.NoError(t, err)
	defer func() { _ = cc.Close() }()

	bodies := make(chan []byte, 8)
	observeErr := make(chan error, 1)
	go func() {
		req, reqErr := cc.NewObserveRequest(ctx, "/obs")
		if reqErr != nil {
			observeErr <- reqErr
			return
		}
		defer cc.ReleaseMessage(req)
		_, doErr := cc.DoObserve(req, func(response *pool.Message) {
			body, _ := response.ReadBody()
			bodies <- body
		})
		observeErr <- doErr
	}()

	var client *net.UDPAddr
	receive := func(match func(message.Message) bool) message.Message {
		t.Helper()
		for {
			data := make([]byte, 65535)
			n, from, readErr := server.ReadFromUDP(data)
			require.NoError(t, readErr)
			client = from
			msg := message.Message{Options: make(message.Options, 0, 32)}
			_, decodeErr := coder.DefaultCoder.Decode(data[:n], &msg)
			require.NoError(t, decodeErr)
			if match(msg) {
				return msg
			}
		}
	}
	mid := int32(100)
	send := func(msg message.Message) {
		t.Helper()
		if msg.Type != message.Acknowledgement {
			mid++
			msg.MessageID = mid
		}
		size, sizeErr := coder.DefaultCoder.Size(msg)
		require.NoError(t, sizeErr)
		buf := make([]byte, size)
		_, encodeErr := coder.DefaultCoder.Encode(msg, buf)
		require.NoError(t, encodeErr)
		_, writeErr := server.WriteToUDP(buf, client)
		require.NoError(t, writeErr)
	}
	qOption := func(num uint32, more bool) []byte {
		v, encErr := blockwise.EncodeQBlockOption(blockwise.SZX16, int64(num), more)
		require.NoError(t, encErr)
		return uint32Option(v)
	}
	expectBody := func(want []byte) {
		t.Helper()
		select {
		case got := <-bodies:
			require.Equal(t, want, got)
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		}
	}

	register := receive(func(m message.Message) bool { return m.Code == codes.GET })
	require.True(t, register.Options.HasOption(message.QBlock2))
	token := register.Token
	send(message.Message{
		Code: codes.Content, Token: token, Type: message.Acknowledgement, MessageID: register.MessageID,
		Options: message.Options{
			{ID: message.ETag, Value: []byte{1}},
			{ID: message.Observe, Value: []byte{2}},
			{ID: message.Size2, Value: []byte{5}},
			{ID: message.QBlock2, Value: qOption(0, false)},
		},
		Payload: []byte("hello"),
	})
	require.NoError(t, <-observeErr)
	expectBody([]byte("hello"))

	// A Q-Block2 notification opens the observation's Q-Block route.
	send(message.Message{
		Code: codes.Content, Token: token, Type: message.NonConfirmable,
		Options: message.Options{
			{ID: message.ETag, Value: []byte{2}},
			{ID: message.Observe, Value: []byte{3}},
			{ID: message.Size2, Value: []byte{5}},
			{ID: message.QBlock2, Value: qOption(0, false)},
		},
		Payload: []byte("world"),
	})
	expectBody([]byte("world"))

	// The next notification uses legacy Block2 and spans two blocks.
	first := bytes.Repeat([]byte{'A'}, 16)
	last := []byte("BBBB")
	block0, err := blockwise.EncodeBlockOption(blockwise.SZX16, 0, true)
	require.NoError(t, err)
	send(message.Message{
		Code: codes.Content, Token: token, Type: message.NonConfirmable,
		Options: message.Options{
			{ID: message.Observe, Value: []byte{4}},
			{ID: message.Block2, Value: uint32Option(block0)},
		},
		Payload: first,
	})
	continuation := receive(func(m message.Message) bool {
		return m.Code == codes.GET && m.Options.HasOption(message.Block2)
	})
	require.False(t, continuation.Options.HasOption(message.QBlock2),
		"RFC 9177 section 4.1: Block2 and Q-Block2 must not be mixed")
	require.False(t, continuation.Options.HasOption(message.Observe))
	block1, err := blockwise.EncodeBlockOption(blockwise.SZX16, 1, false)
	require.NoError(t, err)
	response := message.Message{
		Code: codes.Content, Token: continuation.Token, Type: message.NonConfirmable,
		Options: message.Options{{ID: message.Block2, Value: uint32Option(block1)}},
		Payload: last,
	}
	if continuation.Type == message.Confirmable {
		response.Type, response.MessageID = message.Acknowledgement, continuation.MessageID
	}
	send(response)
	expectBody(append(append([]byte{}, first...), last...))
}

func uint32Option(v uint32) []byte {
	buf := make([]byte, 4)
	n, _ := message.EncodeUint32(buf, v)
	return buf[:n]
}

// A Q-Block2 GET answered with only the first RFC 7959 Block2 block of an error
// response must fail instead of returning that block as the whole body.
func TestQBlockGetRejectsPartialLegacyBlock2ErrorResponse(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	server, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	require.NoError(t, err)
	defer server.Close()
	require.NoError(t, server.SetDeadline(time.Now().Add(10*time.Second)))

	cc, err := udp.Dial(server.LocalAddr().String(),
		options.WithQBlockwise(options.QBlockwiseOnly),
		options.WithBlockwise(true, blockwise.SZX16, 5*time.Second),
	)
	require.NoError(t, err)
	defer func() { _ = cc.Close() }()

	type result struct {
		body []byte
		err  error
	}
	done := make(chan result, 1)
	go func() {
		response, getErr := cc.Get(ctx, "/large")
		if getErr != nil {
			done <- result{err: getErr}
			return
		}
		body, _ := response.ReadBody()
		done <- result{body: body}
	}()

	for {
		data := make([]byte, 65535)
		n, from, readErr := server.ReadFromUDP(data)
		require.NoError(t, readErr)
		req := message.Message{Options: make(message.Options, 0, 32)}
		_, err = coder.DefaultCoder.Decode(data[:n], &req)
		require.NoError(t, err)
		if req.Code != codes.GET {
			continue
		}
		require.True(t, req.Options.HasOption(message.QBlock2))
		block0, encErr := blockwise.EncodeBlockOption(blockwise.SZX16, 0, true)
		require.NoError(t, encErr)
		response := message.Message{
			Code: codes.NotFound, Token: req.Token, Type: message.Acknowledgement, MessageID: req.MessageID,
			Options: message.Options{{ID: message.Block2, Value: uint32Option(block0)}},
			Payload: bytes.Repeat([]byte{'A'}, 16),
		}
		size, sizeErr := coder.DefaultCoder.Size(response)
		require.NoError(t, sizeErr)
		buf := make([]byte, size)
		_, err = coder.DefaultCoder.Encode(response, buf)
		require.NoError(t, err)
		_, err = server.WriteToUDP(buf, from)
		require.NoError(t, err)
		break
	}
	select {
	case got := <-done:
		require.ErrorIs(t, got.err, blockwise.ErrQBlockUnsupported, "truncated body %q", got.body)
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
}
