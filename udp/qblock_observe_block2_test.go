package udp_test

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net"
	"testing"
	"time"

	"github.com/plgd-dev/go-coap/v3/message"
	"github.com/plgd-dev/go-coap/v3/message/codes"
	"github.com/plgd-dev/go-coap/v3/message/pool"
	"github.com/plgd-dev/go-coap/v3/net/blockwise"
	"github.com/plgd-dev/go-coap/v3/options"
	"github.com/plgd-dev/go-coap/v3/udp"
	"github.com/plgd-dev/go-coap/v3/udp/client"
	"github.com/plgd-dev/go-coap/v3/udp/coder"
	"github.com/stretchr/testify/require"
)

// qRawPeer is a raw UDP CoAP peer of a Q-Block client: it sends any options,
// such as RFC 7959 Block2 in a Q-Block exchange.
type qRawPeer struct {
	t      *testing.T
	conn   *net.UDPConn
	client *net.UDPAddr
	mid    int32
}

// newQRawPeer starts a raw peer and dials it with a Q-Block-only client using
// 16-byte blocks and opts.
func newQRawPeer(t *testing.T, opts ...udp.Option) (*qRawPeer, *client.Conn) {
	t.Helper()
	conn, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	require.NoError(t, err)
	t.Cleanup(func() { _ = conn.Close() })
	require.NoError(t, conn.SetDeadline(time.Now().Add(10*time.Second)))
	cc, err := udp.Dial(conn.LocalAddr().String(), append([]udp.Option{
		options.WithQBlockwise(options.QBlockwiseOnly),
		options.WithBlockwise(true, blockwise.SZX16, 5*time.Second),
	}, opts...)...)
	require.NoError(t, err)
	t.Cleanup(func() { _ = cc.Close() })
	return &qRawPeer{t: t, conn: conn, mid: 100}, cc
}

// receive returns the first message from the client that match accepts.
func (p *qRawPeer) receive(match func(message.Message) bool) message.Message {
	p.t.Helper()
	for {
		data := make([]byte, 65535)
		n, from, err := p.conn.ReadFromUDP(data)
		require.NoError(p.t, err)
		p.client = from
		msg := message.Message{Options: make(message.Options, 0, 32)}
		_, err = coder.DefaultCoder.Decode(data[:n], &msg)
		require.NoError(p.t, err)
		if match(msg) {
			return msg
		}
	}
}

func (p *qRawPeer) send(msg message.Message) {
	p.t.Helper()
	if msg.Type != message.Acknowledgement {
		p.mid++
		msg.MessageID = p.mid
	}
	size, err := coder.DefaultCoder.Size(msg)
	require.NoError(p.t, err)
	buf := make([]byte, size)
	_, err = coder.DefaultCoder.Encode(msg, buf)
	require.NoError(p.t, err)
	_, err = p.conn.WriteToUDP(buf, p.client)
	require.NoError(p.t, err)
}

// reply sends response to req: piggybacked on the ACK of a confirmable
// request, otherwise as a nonconfirmable response.
func (p *qRawPeer) reply(req, response message.Message) {
	p.t.Helper()
	response.Token = req.Token
	response.Type = message.NonConfirmable
	if req.Type == message.Confirmable {
		response.Type, response.MessageID = message.Acknowledgement, req.MessageID
	}
	p.send(response)
}

// qBlock2Option returns a Q-Block2 option of the first 16-byte payload.
func qBlock2Option(t *testing.T, more bool) []byte {
	t.Helper()
	v, err := blockwise.EncodeQBlockOption(blockwise.SZX16, 0, more)
	require.NoError(t, err)
	return uint32Option(v)
}

func block2Option(t *testing.T, num int64, more bool) []byte {
	t.Helper()
	v, err := blockwise.EncodeBlockOption(blockwise.SZX16, num, more)
	require.NoError(t, err)
	return uint32Option(v)
}

func uint32Option(v uint32) []byte {
	buf := make([]byte, 4)
	n, _ := message.EncodeUint32(buf, v)
	return buf[:n]
}

func expectQBody(ctx context.Context, t *testing.T, bodies <-chan []byte, want []byte) {
	t.Helper()
	select {
	case got := <-bodies:
		require.Equal(t, want, got)
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
}

// newQFetchObserveRequest returns a FETCH Observe registration whose body fits
// one Q-Block1 payload.
func newQFetchObserveRequest(ctx context.Context, t *testing.T, cc *client.Conn) *pool.Message {
	t.Helper()
	req := cc.AcquireMessage(ctx)
	req.SetCode(codes.FETCH)
	req.SetType(message.Confirmable)
	req.SetToken([]byte("fetchobs"))
	require.NoError(t, req.SetPath("/fetch-observe"))
	req.SetObserve(0)
	req.SetContentFormat(message.AppOctets)
	req.SetBody(bytes.NewReader([]byte("query")))
	return req
}

// startQObserve registers req as an observation in the background; the
// registration result is sent to the returned channel and each notification
// body to bodies.
func startQObserve(cc *client.Conn, req *pool.Message, bodies chan<- []byte) <-chan error {
	observeErr := make(chan error, 1)
	go func() {
		_, err := cc.DoObserve(req, func(response *pool.Message) {
			body, _ := response.ReadBody()
			bodies <- body
		})
		observeErr <- err
	}()
	return observeErr
}

// qBlock2Notification is a Q-Block2 notification whose body fits one payload.
type qBlock2Notification struct {
	observe uint32
	etag    byte
	body    []byte
}

// sendQNotification sends n on token and expects its body.
func sendQNotification(ctx context.Context, t *testing.T, peer *qRawPeer, bodies <-chan []byte, token message.Token, n qBlock2Notification) {
	t.Helper()
	peer.send(message.Message{
		Code: codes.Content, Token: token, Type: message.NonConfirmable,
		Options: message.Options{
			{ID: message.ETag, Value: []byte{n.etag}},
			{ID: message.Observe, Value: uint32Option(n.observe)},
			{ID: message.Size2, Value: []byte{byte(len(n.body))}},
			{ID: message.QBlock2, Value: qBlock2Option(t, false)},
		},
		Payload: n.body,
	})
	expectQBody(ctx, t, bodies, n.body)
}

// sendLegacyNotification sends a notification whose body spans two RFC 7959
// Block2 blocks and answers the continuation request, which must carry
// neither Q-Block option (RFC 9177 section 4.1).
func sendLegacyNotification(t *testing.T, peer *qRawPeer, token message.Token, observe byte, code codes.Code, first, last []byte) {
	t.Helper()
	peer.send(message.Message{
		Code: codes.Content, Token: token, Type: message.NonConfirmable,
		Options: message.Options{
			{ID: message.Observe, Value: []byte{observe}},
			{ID: message.Block2, Value: block2Option(t, 0, true)},
		},
		Payload: first,
	})
	continuation := peer.receive(func(m message.Message) bool {
		return m.Code == code && m.Options.HasOption(message.Block2)
	})
	require.False(t, continuation.Options.HasOption(message.QBlock2),
		"RFC 9177 section 4.1: Block2 and Q-Block2 must not be mixed")
	require.False(t, continuation.Options.HasOption(message.QBlock1),
		"RFC 9177 section 4.1: Block2 and Q-Block1 must not be mixed")
	require.False(t, continuation.Options.HasOption(message.Observe))
	peer.reply(continuation, message.Message{
		Code:    codes.Content,
		Options: message.Options{{ID: message.Block2, Value: block2Option(t, 1, false)}},
		Payload: last,
	})
}

// A legacy RFC 7959 Block2 notification arriving after a Q-Block2 notification
// started the observation's Q route must be reassembled, not truncated, and
// must leave the Q route working.
func TestQBlockObserveLegacyBlock2NotificationReassembled(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	peer, cc := newQRawPeer(t)

	req, err := cc.NewObserveRequest(ctx, "/obs")
	require.NoError(t, err)
	defer cc.ReleaseMessage(req)
	// An explicit Q-Block1 option, which the registration keeps, must not
	// reach the continuation request of a legacy notification either.
	req.SetOptionUint32(message.QBlock1, 0)
	bodies := make(chan []byte, 8)
	observeErr := startQObserve(cc, req, bodies)

	register := peer.receive(func(m message.Message) bool { return m.Code == codes.GET })
	require.True(t, register.Options.HasOption(message.QBlock2))
	require.True(t, register.Options.HasOption(message.QBlock1))
	token := register.Token
	peer.reply(register, message.Message{
		Code: codes.Content,
		Options: message.Options{
			{ID: message.ETag, Value: []byte{1}},
			{ID: message.Observe, Value: []byte{2}},
			{ID: message.Size2, Value: []byte{5}},
			{ID: message.QBlock2, Value: qBlock2Option(t, false)},
		},
		Payload: []byte("hello"),
	})
	require.NoError(t, <-observeErr)
	expectQBody(ctx, t, bodies, []byte("hello"))

	qNotification := func(observe uint32, etag byte, body []byte) {
		sendQNotification(ctx, t, peer, bodies, token, qBlock2Notification{observe: observe, etag: etag, body: body})
	}
	// A Q-Block2 notification opens the observation's Q-Block route.
	qNotification(3, 2, []byte("world"))

	// The next notification uses legacy Block2 and spans two blocks.
	first := bytes.Repeat([]byte{'A'}, 16)
	last := []byte("BBBB")
	sendLegacyNotification(t, peer, token, 4, codes.GET, first, last)
	expectQBody(ctx, t, bodies, append(append([]byte{}, first...), last...))

	// A legacy notification with its whole body in Block2 NUM 0, M 0.
	peer.send(message.Message{
		Code: codes.Content, Token: token, Type: message.NonConfirmable,
		Options: message.Options{
			{ID: message.Observe, Value: []byte{5}},
			{ID: message.Block2, Value: block2Option(t, 0, false)},
		},
		Payload: []byte("solo"),
	})
	expectQBody(ctx, t, bodies, []byte("solo"))

	// The Q route still receives Q-Block2 notifications.
	qNotification(6, 3, []byte("again"))
}

// A legacy Block2 notification accepted by the observation bypasses the Q
// worker. A later Q-Block2 notification that is fresh against the legacy one
// (RFC 7641 §3.4) must be delivered even when it is not fresh against the
// last Q-Block2 notification.
func TestQBlockObserveQBlock2NotificationAfterLegacyJump(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	peer, cc := newQRawPeer(t)

	req, err := cc.NewObserveRequest(ctx, "/obs")
	require.NoError(t, err)
	defer cc.ReleaseMessage(req)
	bodies := make(chan []byte, 8)
	observeErr := startQObserve(cc, req, bodies)

	register := peer.receive(func(m message.Message) bool { return m.Code == codes.GET })
	token := register.Token
	peer.reply(register, message.Message{
		Code: codes.Content,
		Options: message.Options{
			{ID: message.ETag, Value: []byte{1}},
			{ID: message.Observe, Value: []byte{2}},
			{ID: message.Size2, Value: []byte{5}},
			{ID: message.QBlock2, Value: qBlock2Option(t, false)},
		},
		Payload: []byte("hello"),
	})
	require.NoError(t, <-observeErr)
	expectQBody(ctx, t, bodies, []byte("hello"))
	// Opens the observation's Q route.
	sendQNotification(ctx, t, peer, bodies, token, qBlock2Notification{observe: 3, etag: 2, body: []byte("world")})

	// 3 + 2^23 - 1: fresh against 3.
	peer.send(message.Message{
		Code: codes.Content, Token: token, Type: message.NonConfirmable,
		Options: message.Options{
			{ID: message.Observe, Value: uint32Option(3 + 1<<23 - 1)},
			{ID: message.Block2, Value: block2Option(t, 0, false)},
		},
		Payload: []byte("solo"),
	})
	expectQBody(ctx, t, bodies, []byte("solo"))
	// 3 + 2^23: fresh against the legacy notification, not against 3.
	sendQNotification(ctx, t, peer, bodies, token, qBlock2Notification{observe: 3 + 1<<23, etag: 3, body: []byte("again")})
}

// A response with RFC 7959 Block2 to a block request of a Q-Block2
// notification carries the request's own token, not the observation's: it
// must reach the Q route, which rejects it at once, and the observation must
// go on.
func TestQBlockObserveRejectsLegacyBlock2BlockResponse(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	errs := make(chan error, 16)
	peer, cc := newQRawPeer(t, options.WithErrors(func(err error) {
		select {
		case errs <- err:
		default:
		}
	}))

	req, err := cc.NewObserveRequest(ctx, "/obs")
	require.NoError(t, err)
	defer cc.ReleaseMessage(req)
	bodies := make(chan []byte, 8)
	observeErr := startQObserve(cc, req, bodies)

	register := peer.receive(func(m message.Message) bool { return m.Code == codes.GET })
	token := register.Token
	peer.reply(register, message.Message{
		Code: codes.Content,
		Options: message.Options{
			{ID: message.ETag, Value: []byte{1}},
			{ID: message.Observe, Value: []byte{2}},
			{ID: message.Size2, Value: []byte{5}},
			{ID: message.QBlock2, Value: qBlock2Option(t, false)},
		},
		Payload: []byte("hello"),
	})
	require.NoError(t, <-observeErr)
	expectQBody(ctx, t, bodies, []byte("hello"))

	// The first of two payloads; the client asks for the other one.
	peer.send(message.Message{
		Code: codes.Content, Token: token, Type: message.NonConfirmable,
		Options: message.Options{
			{ID: message.ETag, Value: []byte{2}},
			{ID: message.Observe, Value: []byte{3}},
			{ID: message.Size2, Value: []byte{20}},
			{ID: message.QBlock2, Value: qBlock2Option(t, true)},
		},
		Payload: bytes.Repeat([]byte{'Q'}, 16),
	})
	blockRequest := peer.receive(func(m message.Message) bool {
		return m.Code == codes.GET && !bytes.Equal(m.Token, token)
	})
	replied := time.Now()
	peer.reply(blockRequest, message.Message{
		Code:    codes.Content,
		Options: message.Options{{ID: message.Block2, Value: block2Option(t, 0, true)}},
		Payload: bytes.Repeat([]byte{'A'}, 16),
	})
	for {
		select {
		case err = <-errs:
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		}
		if errors.Is(err, blockwise.ErrInvalidOptionBlock2) {
			break
		}
	}
	// Well below the recovery timeouts the route would otherwise wait for.
	require.Less(t, time.Since(replied), time.Second)
	select {
	case body := <-bodies:
		t.Fatalf("truncated body %q delivered", body)
	default:
	}
	sendQNotification(ctx, t, peer, bodies, token, qBlock2Notification{observe: 4, etag: 3, body: []byte("again")})
}

// A FETCH Observe whose body fits one Q-Block1 payload waits for its response
// on the Q route of the observation's token. A response with RFC 7959 Block2
// and without Q-Block2 must reach it: a whole body completes the registration
// and a partial one fails it, both without waiting for a timeout.
func TestQBlockFetchObserveLegacyBlock2Response(t *testing.T) {
	tests := []struct {
		name string
		more bool
	}{
		{name: "whole body"},
		{name: "partial body", more: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			peer, cc := newQRawPeer(t)

			req := newQFetchObserveRequest(ctx, t, cc)
			defer cc.ReleaseMessage(req)
			bodies := make(chan []byte, 8)
			start := time.Now()
			observeErr := startQObserve(cc, req, bodies)

			register := peer.receive(func(m message.Message) bool { return m.Code == codes.FETCH })
			require.True(t, register.Options.HasOption(message.QBlock1))
			peer.reply(register, message.Message{
				Code: codes.Content,
				Options: message.Options{
					{ID: message.Observe, Value: []byte{2}},
					{ID: message.Block2, Value: block2Option(t, 0, tt.more)},
				},
				Payload: bytes.Repeat([]byte{'A'}, 16),
			})
			var err error
			select {
			case err = <-observeErr:
			case <-ctx.Done():
				t.Fatal(ctx.Err())
			}
			// Well below the Q-Block timeouts the exchange would otherwise
			// wait for.
			require.Less(t, time.Since(start), 2*time.Second)
			if tt.more {
				require.ErrorIs(t, err, blockwise.ErrInvalidOptionBlock2)
				return
			}
			require.NoError(t, err)
			expectQBody(ctx, t, bodies, bytes.Repeat([]byte{'A'}, 16))

			// A Q-Block2 notification opens the observation's Q route; a
			// later legacy notification is reassembled with a continuation
			// request without the Q-Block options of the registration.
			sendQNotification(ctx, t, peer, bodies, register.Token, qBlock2Notification{observe: 3, etag: 2, body: []byte("world")})
			first, last := bytes.Repeat([]byte{'B'}, 16), []byte("CC")
			sendLegacyNotification(t, peer, register.Token, 4, codes.FETCH, first, last)
			expectQBody(ctx, t, bodies, append(append([]byte{}, first...), last...))
		})
	}
}

// A FETCH Observe whose Q-Block2 response is cut short by a response without
// Observe, which ends the registration (RFC 7641 section 3.2), must not
// deliver the first RFC 7959 Block2 block of that response as the whole body.
func TestQBlockFetchObserveRejectsPartialLegacyBlock2Registration(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	peer, cc := newQRawPeer(t)

	req := newQFetchObserveRequest(ctx, t, cc)
	defer cc.ReleaseMessage(req)
	bodies := make(chan []byte, 8)
	observeErr := startQObserve(cc, req, bodies)

	register := peer.receive(func(m message.Message) bool { return m.Code == codes.FETCH })
	require.True(t, register.Options.HasOption(message.QBlock1))
	peer.reply(register, message.Message{
		Code: codes.Content,
		Options: message.Options{
			{ID: message.ETag, Value: []byte{1}},
			{ID: message.Observe, Value: []byte{2}},
			{ID: message.Size2, Value: []byte{20}},
			{ID: message.QBlock2, Value: qBlock2Option(t, true)},
		},
		Payload: bytes.Repeat([]byte{'Q'}, 16),
	})
	peer.send(message.Message{
		Code: codes.Content, Token: register.Token, Type: message.NonConfirmable,
		Options: message.Options{{ID: message.Block2, Value: block2Option(t, 0, true)}},
		Payload: bytes.Repeat([]byte{'A'}, 16),
	})
	select {
	case err := <-observeErr:
		require.ErrorIs(t, err, blockwise.ErrInvalidOptionBlock2)
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	select {
	case body := <-bodies:
		t.Fatalf("truncated body %q delivered", body)
	case <-time.After(100 * time.Millisecond):
	}
}

// requireQBlockUnsupportedOnlyForBadOption checks that the error of a partial
// Block2 response also tells that the peer does not support Q-Block exactly
// when the response is a 4.02 (Bad Option).
func requireQBlockUnsupportedOnlyForBadOption(t *testing.T, err error, code codes.Code) {
	t.Helper()
	if code == codes.BadOption {
		require.ErrorIs(t, err, blockwise.ErrQBlockUnsupported)
		return
	}
	require.NotErrorIs(t, err, blockwise.ErrQBlockUnsupported)
}

// A Q-Block2 GET answered with only the first RFC 7959 Block2 block of an error
// response, or with an invalid Block2, must fail instead of returning that
// block as the whole body.
func TestQBlockGetRejectsPartialLegacyBlock2ErrorResponse(t *testing.T) {
	tests := []struct {
		name   string
		code   codes.Code
		block2 [][]byte
	}{
		{name: "first of many", block2: [][]byte{block2Option(t, 0, true)}},
		{name: "bad option first of many", code: codes.BadOption, block2: [][]byte{block2Option(t, 0, true)}},
		{name: "reserved SZX", block2: [][]byte{{0x07}}},
		{name: "longer than 4 bytes", block2: [][]byte{{0, 0, 0, 0, 0x08}}},
		{name: "repeated", block2: [][]byte{block2Option(t, 0, false), block2Option(t, 1, true)}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			peer, cc := newQRawPeer(t)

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

			req := peer.receive(func(m message.Message) bool { return m.Code == codes.GET })
			require.True(t, req.Options.HasOption(message.QBlock2))
			var block2 message.Options
			for _, value := range tt.block2 {
				block2 = append(block2, message.Option{ID: message.Block2, Value: value})
			}
			code := tt.code
			if code == codes.Empty {
				code = codes.NotFound
			}
			peer.reply(req, message.Message{
				Code:    code,
				Options: block2,
				Payload: bytes.Repeat([]byte{'A'}, 16),
			})
			select {
			case got := <-done:
				require.ErrorIs(t, got.err, blockwise.ErrInvalidOptionBlock2, "truncated body %q", got.body)
				requireQBlockUnsupportedOnlyForBadOption(t, got.err, code)
			case <-ctx.Done():
				t.Fatal(ctx.Err())
			}
		})
	}
}

// A Q-Block1 POST answered with only the first RFC 7959 Block2 block of its
// response must fail instead of returning that block as the whole body.
func TestQBlockPostRejectsPartialLegacyBlock2Response(t *testing.T) {
	for _, code := range []codes.Code{codes.Changed, codes.BadOption} {
		t.Run(code.String(), func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			peer, cc := newQRawPeer(t)

			type result struct {
				body []byte
				err  error
			}
			done := make(chan result, 1)
			go func() {
				response, postErr := cc.Post(ctx, "/upload", message.AppOctets, bytes.NewReader([]byte("data")))
				if postErr != nil {
					done <- result{err: postErr}
					return
				}
				body, _ := response.ReadBody()
				done <- result{body: body}
			}()

			req := peer.receive(func(m message.Message) bool { return m.Code == codes.POST })
			require.True(t, req.Options.HasOption(message.QBlock1))
			peer.reply(req, message.Message{
				Code:    code,
				Options: message.Options{{ID: message.Block2, Value: block2Option(t, 0, true)}},
				Payload: bytes.Repeat([]byte{'A'}, 16),
			})
			select {
			case got := <-done:
				require.ErrorIs(t, got.err, blockwise.ErrInvalidOptionBlock2, "truncated body %q", got.body)
				requireQBlockUnsupportedOnlyForBadOption(t, got.err, code)
			case <-ctx.Done():
				t.Fatal(ctx.Err())
			}
		})
	}
}

// OpenQBlockExchange returns a nil interface, not a typed nil, on error.
func TestQBlockOpenExchangeErrorReturnsNilInterface(t *testing.T) {
	_, cc := newQRawPeer(t)
	exchange, err := cc.OpenQBlockExchange(context.Background(), nil)
	require.Error(t, err)
	if exchange != nil {
		t.Fatalf("typed nil %#v", exchange)
	}
}

// A response without Observe on the token of a running Q-Block observation
// ends it (RFC 7641 §3.2). With RFC 7959 Block2 and without Q-Block2 it goes
// to the legacy blockwise path, which delivers or reassembles its body, and
// the observation ends.
func TestQBlockObserveTerminalLegacyBlock2Response(t *testing.T) {
	for _, more := range []bool{false, true} {
		t.Run(fmt.Sprintf("more=%v", more), func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			peer, cc := newQRawPeer(t)

			req, err := cc.NewObserveRequest(ctx, "/obs")
			require.NoError(t, err)
			defer cc.ReleaseMessage(req)
			bodies := make(chan []byte, 8)
			type registration struct {
				obs interface{ Canceled() bool }
				err error
			}
			registered := make(chan registration, 1)
			go func() {
				obs, observeErr := cc.DoObserve(req, func(response *pool.Message) {
					body, _ := response.ReadBody()
					bodies <- body
				})
				registered <- registration{obs: obs, err: observeErr}
			}()

			register := peer.receive(func(m message.Message) bool { return m.Code == codes.GET })
			token := register.Token
			peer.reply(register, message.Message{
				Code: codes.Content,
				Options: message.Options{
					{ID: message.ETag, Value: []byte{1}},
					{ID: message.Observe, Value: []byte{2}},
					{ID: message.Size2, Value: []byte{5}},
					{ID: message.QBlock2, Value: qBlock2Option(t, false)},
				},
				Payload: []byte("hello"),
			})
			reg := <-registered
			require.NoError(t, reg.err)
			expectQBody(ctx, t, bodies, []byte("hello"))
			// Opens the observation's Q route.
			sendQNotification(ctx, t, peer, bodies, token, qBlock2Notification{observe: 3, etag: 2, body: []byte("world")})

			first := bytes.Repeat([]byte{'T'}, 16)
			peer.send(message.Message{
				Code: codes.Content, Token: token, Type: message.NonConfirmable,
				Options: message.Options{{ID: message.Block2, Value: block2Option(t, 0, more)}},
				Payload: first,
			})
			want := first
			if more {
				last := []byte("end")
				continuation := peer.receive(func(m message.Message) bool {
					return m.Code == codes.GET && m.Options.HasOption(message.Block2)
				})
				require.False(t, continuation.Options.HasOption(message.QBlock2))
				require.False(t, continuation.Options.HasOption(message.Observe))
				peer.reply(continuation, message.Message{
					Code:    codes.Content,
					Options: message.Options{{ID: message.Block2, Value: block2Option(t, 1, false)}},
					Payload: last,
				})
				want = append(append([]byte{}, first...), last...)
			}
			expectQBody(ctx, t, bodies, want)
			require.Eventually(t, reg.obs.Canceled, 5*time.Second, 10*time.Millisecond)
		})
	}
}

// A notification on the token of a running Q-Block observation with an
// invalid RFC 7959 Block2 and without Q-Block2 must not be delivered: its body
// is unknown. The observation goes on.
func TestQBlockObserveRejectsInvalidLegacyBlock2Notification(t *testing.T) {
	for _, tc := range []struct {
		name   string
		block2 [][]byte
	}{
		{name: "longer than 3 bytes", block2: [][]byte{{0, 0, 0, 0, 0x08}}},
		{name: "repeated", block2: [][]byte{{0x06}, {0x16}}},
		{name: "reserved SZX", block2: [][]byte{{0x07}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			errs := make(chan error, 16)
			peer, cc := newQRawPeer(t, options.WithErrors(func(err error) {
				select {
				case errs <- err:
				default:
				}
			}))

			req, err := cc.NewObserveRequest(ctx, "/obs")
			require.NoError(t, err)
			defer cc.ReleaseMessage(req)
			bodies := make(chan []byte, 8)
			observeErr := startQObserve(cc, req, bodies)

			register := peer.receive(func(m message.Message) bool { return m.Code == codes.GET })
			token := register.Token
			peer.reply(register, message.Message{
				Code: codes.Content,
				Options: message.Options{
					{ID: message.ETag, Value: []byte{1}},
					{ID: message.Observe, Value: []byte{2}},
					{ID: message.Size2, Value: []byte{5}},
					{ID: message.QBlock2, Value: qBlock2Option(t, false)},
				},
				Payload: []byte("hello"),
			})
			require.NoError(t, <-observeErr)
			expectQBody(ctx, t, bodies, []byte("hello"))
			// Opens the observation's Q route.
			sendQNotification(ctx, t, peer, bodies, token, qBlock2Notification{observe: 3, etag: 2, body: []byte("world")})

			invalid := message.Options{{ID: message.Observe, Value: []byte{4}}}
			for _, value := range tc.block2 {
				invalid = append(invalid, message.Option{ID: message.Block2, Value: value})
			}
			peer.send(message.Message{
				Code: codes.Content, Token: token, Type: message.NonConfirmable,
				Options: invalid,
				Payload: []byte("bad"),
			})
			for {
				select {
				case err = <-errs:
				case <-ctx.Done():
					t.Fatal(ctx.Err())
				}
				if errors.Is(err, blockwise.ErrInvalidOptionBlock2) {
					break
				}
			}
			// The next body delivered is that of the next notification.
			sendQNotification(ctx, t, peer, bodies, token, qBlock2Notification{observe: 5, etag: 3, body: []byte("again")})
		})
	}
}
