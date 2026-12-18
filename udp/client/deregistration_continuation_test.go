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
	"github.com/plgd-dev/go-coap/v3/udp/client"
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

// TestConnRequestContinuationNotDeliveredToLaterObservation covers a Do with
// Observe, as a deregistration, whose response starts in a piggybacked first
// block with Observe, and which returns before the rest of it arrives. The
// rest, fetched by a continuation with a token of its own, answers only that
// Do: it is not delivered to an observation registered meanwhile with the
// same token.
func TestConnRequestContinuationNotDeliveredToLaterObservation(t *testing.T) {
	conn, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	require.NoError(t, err)
	defer func() { _ = conn.Close() }()

	old := bytes.Repeat([]byte("0123456789abcdef"), 2)
	srv := &lateContinuationServer{
		conn:         conn,
		old:          old,
		continuation: make(chan struct{}),
		registered:   make(chan struct{}),
		restAcked:    make(chan struct{}),
	}
	served := make(chan error, 1)
	go func() { served <- srv.serve() }()

	cc, err := udp.Dial(conn.LocalAddr().String(), options.WithBlockwise(true, blockwise.SZX16, 5*time.Second))
	require.NoError(t, err)
	defer func() { _ = cc.Close() }()
	token := doUntilContinuation(t, cc, srv)

	obsCtx, obsCancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer obsCancel()
	obsReq, err := cc.NewObserveRequest(obsCtx, "/obs")
	require.NoError(t, err)
	defer cc.ReleaseMessage(obsReq)
	obsReq.SetToken(token)
	notifications := make(chan []byte, 8)
	_, err = cc.DoObserve(obsReq, func(n *pool.Message) {
		body, errR := n.ReadBody()
		if errR == nil {
			notifications <- body
		}
	})
	require.NoError(t, err)
	close(srv.registered)

	for {
		select {
		case body := <-notifications:
			require.NotEqual(t, old, body, "the rest of the response to the Do must not reach the later observation")
			if bytes.Equal(body, []byte("after")) {
				require.NoError(t, cc.Close())
				require.NoError(t, conn.Close())
				require.NoError(t, <-served)
				return
			}
		case <-time.After(3 * time.Second):
			require.FailNow(t, "the notification after the rest of the response is not delivered")
		}
	}
}

// doUntilContinuation sends a Do with Observe, as a deregistration, to srv,
// and ends it once srv got the request for the rest of the response, before
// the rest arrives. It returns the token of the Do.
func doUntilContinuation(t *testing.T, cc *client.Conn, srv *lateContinuationServer) message.Token {
	t.Helper()
	// The deadline only bounds the test: the Do is canceled once the rest
	// of its response is requested.
	doCtx, doCancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer doCancel()
	req, err := cc.NewGetRequest(doCtx, "/obs")
	require.NoError(t, err)
	defer cc.ReleaseMessage(req)
	token := append(message.Token(nil), req.Token()...)
	req.SetType(message.Confirmable)
	req.SetObserve(1)
	done := make(chan error, 1)
	go func() {
		resp, errD := cc.Do(req)
		if resp != nil {
			cc.ReleaseMessage(resp)
		}
		done <- errD
	}()
	select {
	case <-srv.continuation:
	case err = <-done:
		require.FailNow(t, "the Do returned before the rest of its response was requested", "error: %v", err)
	case <-time.After(5 * time.Second):
		require.FailNow(t, "the rest of the response is not requested")
	}
	doCancel()
	require.ErrorIs(t, <-done, context.Canceled, "the Do returns before the rest of its response arrives")
	return token
}

// TestConnRequestContinuationNotDeliveredToLaterRequest covers a Do with
// Observe, as a deregistration, whose response starts in a piggybacked first
// block with Observe, and which returns before the rest of it arrives. The
// rest, fetched by a continuation with a token of its own, answers only that
// Do: it is not the response to a later request with the same token.
func TestConnRequestContinuationNotDeliveredToLaterRequest(t *testing.T) {
	conn, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	require.NoError(t, err)
	defer func() { _ = conn.Close() }()

	old := bytes.Repeat([]byte("0123456789abcdef"), 2)
	srv := &lateContinuationServer{
		conn:         conn,
		old:          old,
		continuation: make(chan struct{}),
		registered:   make(chan struct{}),
		restAcked:    make(chan struct{}),
	}
	// The later request waits for its response while the rest arrives.
	close(srv.registered)
	served := make(chan error, 1)
	go func() { served <- srv.serve() }()

	cc, err := udp.Dial(conn.LocalAddr().String(), options.WithBlockwise(true, blockwise.SZX16, 5*time.Second))
	require.NoError(t, err)
	defer func() { _ = cc.Close() }()
	token := doUntilContinuation(t, cc, srv)

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	req, err := cc.NewGetRequest(ctx, "/obs")
	require.NoError(t, err)
	defer cc.ReleaseMessage(req)
	req.SetToken(token)
	req.SetType(message.Confirmable)
	resp, err := cc.Do(req)
	require.NoError(t, err)
	defer cc.ReleaseMessage(resp)
	body, err := resp.ReadBody()
	require.NoError(t, err)
	require.Equal(t, []byte("after"), body, "the rest of the response to the Do must not answer the later request")
	require.NoError(t, cc.Close())
	require.NoError(t, conn.Close())
	require.NoError(t, <-served)
}

// lateContinuationServer answers a Do with Observe with the first block of a
// response, with Observe, and acknowledges the request for its next block
// without answering it. It answers the registration of an observation with
// the token of the Do in one message, and once registered is closed, it
// sends the rest of the old response to the continuation, as confirmable,
// and, once the client acknowledges it, a notification "after" to the
// observation. It acknowledges a later request without Observe with the
// token of the Do, sends the rest the same way, and then answers that request
// with "after".
type lateContinuationServer struct {
	conn         *net.UDPConn
	old          []byte
	continuation chan struct{}
	registered   chan struct{}
	restAcked    chan struct{}
}

// restMessageID is the message ID of the rest of the old response.
const restMessageID = 7001

func (s *lateContinuationServer) write(msg *pool.Message, addr *net.UDPAddr) error {
	data, err := msg.MarshalWithEncoder(coder.DefaultCoder)
	if err != nil {
		return err
	}
	_, err = s.conn.WriteToUDP(data, addr)
	return err
}

func (s *lateContinuationServer) serve() error {
	buf := make([]byte, 1500)
	var doToken, continuationToken message.Token
	var restAcked bool
	for {
		n, addr, err := s.conn.ReadFromUDP(buf)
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
		switch {
		case req.Code() == codes.Empty:
			if req.MessageID() == restMessageID && (req.Type() == message.Acknowledgement || req.Type() == message.Reset) && !restAcked {
				restAcked = true
				close(s.restAcked)
			}
		case doToken == nil:
			doToken = append(message.Token(nil), req.Token()...)
			err = s.answerDo(req, addr)
		case continuationToken == nil && req.HasOption(message.Block2):
			continuationToken = append(message.Token(nil), req.Token()...)
			err = s.acknowledge(req, addr)
			close(s.continuation)
		case bytes.Equal(req.Token(), doToken) && isRegistration(req):
			err = s.answerRegistration(req, addr)
			if err == nil {
				go s.sendLate(continuationToken, doToken, addr, true)
			}
		case bytes.Equal(req.Token(), doToken) && !req.HasOption(message.Observe):
			err = s.acknowledge(req, addr)
			if err == nil {
				go s.sendLate(continuationToken, doToken, addr, false)
			}
		}
		if err != nil {
			return err
		}
	}
}

func isRegistration(req *pool.Message) bool {
	observe, err := req.Observe()
	return err == nil && observe == 0
}

func (s *lateContinuationServer) answerDo(req *pool.Message, addr *net.UDPAddr) error {
	first := pool.NewMessage(context.Background())
	first.SetCode(codes.Content)
	first.SetType(message.Acknowledgement)
	first.SetMessageID(req.MessageID())
	first.SetToken(req.Token())
	first.SetObserve(5)
	first.SetContentFormat(message.TextPlain)
	value, err := blockwise.EncodeBlockOption(blockwise.SZX16, 0, true)
	if err != nil {
		return err
	}
	first.SetOptionUint32(message.Block2, value)
	first.SetBody(bytes.NewReader(s.old[:blockwise.SZX16.Size()]))
	return s.write(first, addr)
}

func (s *lateContinuationServer) acknowledge(req *pool.Message, addr *net.UDPAddr) error {
	if req.Type() != message.Confirmable {
		return nil
	}
	ack := pool.NewMessage(context.Background())
	ack.SetCode(codes.Empty)
	ack.SetType(message.Acknowledgement)
	ack.SetMessageID(req.MessageID())
	return s.write(ack, addr)
}

func (s *lateContinuationServer) answerRegistration(req *pool.Message, addr *net.UDPAddr) error {
	resp := pool.NewMessage(context.Background())
	resp.SetCode(codes.Content)
	resp.SetType(message.Acknowledgement)
	resp.SetMessageID(req.MessageID())
	resp.SetToken(req.Token())
	resp.SetObserve(2)
	resp.SetContentFormat(message.TextPlain)
	resp.SetBody(bytes.NewReader([]byte("new")))
	return s.write(resp, addr)
}

// sendLate sends the rest of the old response to the continuation, as
// confirmable, and, once the client acknowledges it, "after" with the token
// of the Do: a notification to the observation when notification is set,
// otherwise a separate response to the later request. The client acknowledges a
// confirmable message only after it has processed it, so the rest is handled
// before "after" arrives.
func (s *lateContinuationServer) sendLate(continuationToken, token message.Token, addr *net.UDPAddr, notification bool) {
	<-s.registered
	rest := separateReply(continuationToken, s.old[blockwise.SZX16.Size():])
	rest.SetType(message.Confirmable)
	value, err := blockwise.EncodeBlockOption(blockwise.SZX16, 1, false)
	if err != nil {
		return
	}
	rest.SetOptionUint32(message.Block2, value)
	rest.SetMessageID(restMessageID)
	if s.write(rest, addr) != nil {
		return
	}
	select {
	case <-s.restAcked:
	case <-time.After(3 * time.Second):
		// Without the acknowledgement, "after" is not sent and the test fails.
		return
	}
	after := separateReply(token, []byte("after"))
	if notification {
		after.SetObserve(6)
	}
	after.SetMessageID(7002)
	_ = s.write(after, addr)
}
