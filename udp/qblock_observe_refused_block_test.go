package udp_test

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
	"github.com/plgd-dev/go-coap/v3/net/blockwise/qblock"
	"github.com/plgd-dev/go-coap/v3/options"
	"github.com/plgd-dev/go-coap/v3/udp"
	"github.com/plgd-dev/go-coap/v3/udp/coder"
	"github.com/stretchr/testify/require"
)

// A server that refuses the request for a missing payload of a notification,
// on the token of that request and without Q-Block2 or Observe, does not end
// the observation: the callback gets no error response, the observation stays
// registered, the payloads of the notification given up are not requested
// again and the next notification is delivered, also when it keeps the
// content and so the ETag of the notification given up.
func TestQBlockObserveRefusedBlockRequestKeepsObservationOfConn(t *testing.T) {
	for _, code := range []codes.Code{codes.BadRequest, codes.TooManyRequests, codes.InternalServerError} {
		t.Run(code.String(), func(t *testing.T) {
			testQBlockObserveRefusedBlockRequest(t, code, 3, false)
		})
	}
	t.Run("same ETag", func(t *testing.T) {
		testQBlockObserveRefusedBlockRequest(t, codes.ServiceUnavailable, 2, true)
	})
}

// testQBlockObserveRefusedBlockRequest refuses the request for the missing
// payloads of a notification with refusalCode and sends a next notification
// of ETag nextETag; with waitSilent it first checks that no request is sent
// for the notification given up.
func testQBlockObserveRefusedBlockRequest(t *testing.T, refusalCode codes.Code, nextETag byte, waitSilent bool) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	peer, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	require.NoError(t, err)
	defer func() { require.NoError(t, peer.Close()) }()
	require.NoError(t, peer.SetDeadline(time.Now().Add(10*time.Second)))

	var clientAddr *net.UDPAddr
	receive := func() *pool.Message {
		t.Helper()
		wire := make([]byte, 4096)
		n, addr, readErr := peer.ReadFromUDP(wire)
		require.NoError(t, readErr)
		clientAddr = addr
		msg := pool.NewMessage(ctx)
		_, decodeErr := msg.UnmarshalWithDecoder(coder.DefaultCoder, wire[:n])
		require.NoError(t, decodeErr)
		return msg
	}
	messageID := int32(1000)
	send := func(msg *pool.Message) {
		t.Helper()
		if msg.Type() != message.Acknowledgement {
			messageID++
			msg.SetMessageID(messageID)
		}
		wire, encodeErr := msg.MarshalWithEncoder(coder.DefaultCoder)
		require.NoError(t, encodeErr)
		_, writeErr := peer.WriteToUDP(wire, clientAddr)
		require.NoError(t, writeErr)
	}
	szx := blockwise.SZX16
	payload := func(token message.Token, sequence uint32, etag byte, size, num int64) *pool.Message {
		msg := pool.NewMessage(ctx)
		msg.SetCode(codes.Content)
		msg.SetType(message.NonConfirmable)
		msg.SetToken(token)
		msg.SetObserve(sequence)
		value, encodeErr := blockwise.EncodeQBlockOption(szx, num, (num+1)*szx.Size() < size)
		require.NoError(t, encodeErr)
		msg.SetOptionUint32(message.QBlock2, value)
		msg.SetOptionUint32(message.Size2, uint32(size))
		msg.SetOptionBytes(message.ETag, []byte{etag})
		msg.SetBody(bytes.NewReader(bytes.Repeat([]byte{etag}, int(min(szx.Size(), size-num*szx.Size())))))
		return msg
	}

	config := qblock.DefaultConfig()
	config.NonTimeout = 10 * time.Millisecond
	config.NonReceiveTimeout = config.NonTimeout + config.NonTimeout/2 + time.Second
	cc, err := udp.Dial(peer.LocalAddr().String(),
		options.WithQBlockwise(options.QBlockwiseOnly),
		options.WithQBlockwiseConfig(config),
		options.WithBlockwise(true, szx, time.Second),
	)
	require.NoError(t, err)
	defer func() { require.NoError(t, cc.Close()) }()

	type event struct {
		code     codes.Code
		sequence uint32
		observe  bool
		body     []byte
	}
	events := make(chan event, 8)
	registered := make(chan error, 1)
	go func() {
		obs, observeErr := cc.Observe(ctx, "/refused", func(response *pool.Message) {
			sequence, _ := response.Observe()
			body, _ := response.ReadBody()
			events <- event{code: response.Code(), sequence: sequence, observe: response.HasOption(message.Observe), body: body}
		})
		if observeErr == nil && obs.Canceled() {
			observeErr = context.Canceled
		}
		registered <- observeErr
	}()

	registration := receive()
	obsValue, err := registration.Observe()
	require.NoError(t, err)
	require.Zero(t, obsValue)
	token := bytes.Clone(registration.Token())
	first := payload(token, 10, 1, 16, 0)
	if registration.Type() == message.Confirmable {
		first.SetType(message.Acknowledgement)
		first.SetMessageID(registration.MessageID())
	}
	send(first)
	select {
	case err = <-registered:
		require.NoError(t, err)
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	var got event
	select {
	case got = <-events:
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	require.Equal(t, codes.Content, got.code)
	require.EqualValues(t, 10, got.sequence)

	// A notification of three payloads loses NUM 1 and 2; the server refuses
	// the request for them, as after the body was replaced.
	send(payload(token, 11, 2, 48, 0))
	var recovery *pool.Message
	for recovery == nil {
		msg := receive()
		if msg.Type() == message.Acknowledgement || msg.Type() == message.Reset {
			continue
		}
		require.False(t, bytes.Equal(msg.Token(), token), "missing payloads are requested on a token of their own")
		require.False(t, msg.HasOption(message.Observe))
		recovery = msg
	}
	refusal := pool.NewMessage(ctx)
	refusal.SetCode(refusalCode)
	refusal.SetToken(recovery.Token())
	refusal.SetType(message.NonConfirmable)
	if recovery.Type() == message.Confirmable {
		refusal.SetType(message.Acknowledgement)
		refusal.SetMessageID(recovery.MessageID())
	}
	send(refusal)

	if waitSilent {
		requireQBlockNoRequest(ctx, t, peer, 5*config.NonReceiveTimeout/2)
		require.NoError(t, peer.SetDeadline(time.Now().Add(10*time.Second)))
	}

	// The next notification has the same size and, with nextETag 2, the same
	// content and ETag as the notification given up.
	for num := range int64(3) {
		send(payload(token, 12, nextETag, 48, num))
	}
	select {
	case got = <-events:
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	require.Equal(t, codes.Content, got.code, "a refused block request is no notification")
	require.True(t, got.observe, "the observation goes on")
	require.EqualValues(t, 12, got.sequence)
	require.Equal(t, bytes.Repeat([]byte{nextETag}, 48), got.body)
	require.Empty(t, events)
}

// requireQBlockNoRequest checks that the client sends no request, only
// acknowledgements or resets, within wait: no payload of a notification given
// up is requested again, past the time the client would retry the request.
func requireQBlockNoRequest(ctx context.Context, t *testing.T, peer *net.UDPConn, wait time.Duration) {
	t.Helper()
	require.NoError(t, peer.SetReadDeadline(time.Now().Add(wait)))
	for {
		wire := make([]byte, 4096)
		n, _, readErr := peer.ReadFromUDP(wire)
		var netErr net.Error
		if errors.As(readErr, &netErr) && netErr.Timeout() {
			break
		}
		require.NoError(t, readErr)
		msg := pool.NewMessage(ctx)
		_, decodeErr := msg.UnmarshalWithDecoder(coder.DefaultCoder, wire[:n])
		require.NoError(t, decodeErr)
		require.Contains(t, []message.Type{message.Acknowledgement, message.Reset}, msg.Type(),
			"no request is sent for a notification given up")
	}
}
