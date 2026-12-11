package client

import (
	"bytes"
	"context"
	"testing"
	"time"

	"github.com/plgd-dev/go-coap/v3/message"
	"github.com/plgd-dev/go-coap/v3/message/codes"
	"github.com/plgd-dev/go-coap/v3/message/pool"
	"github.com/plgd-dev/go-coap/v3/net/oscore"
	"github.com/plgd-dev/go-coap/v3/net/responsewriter"
	"github.com/plgd-dev/go-coap/v3/pkg/sync/atomic"
	"github.com/plgd-dev/go-coap/v3/udp/coder"
	"github.com/stretchr/testify/require"
)

func marshalTestDatagram(t *testing.T, msg message.Message) []byte {
	t.Helper()
	m := pool.NewMessage(context.Background())
	m.SetMessage(msg)
	datagram, err := m.MarshalWithEncoder(coder.DefaultCoder)
	require.NoError(t, err)
	return datagram
}

// saturateReceivedMessageQueue blocks the handler on the first datagram and
// queues the second one, leaving a received message queue of size 1 full.
func saturateReceivedMessageQueue(t *testing.T, cc *Conn, handlerStarted <-chan struct{}, first, second []byte) {
	t.Helper()
	require.NoError(t, cc.ProcessNonBlocking(nil, first))
	select {
	case <-handlerStarted:
	case <-time.After(time.Second):
		require.FailNow(t, "handler did not start")
	}
	require.NoError(t, cc.ProcessNonBlocking(nil, second))
	require.True(t, cc.receivedMessageQueueFull())
}

func TestProcessNonBlockingKeepsMIDHandlerWhenQueueIsFull(t *testing.T) {
	const ackMID = 123
	session := newRecordingSession()
	defer session.Close()
	handlerStarted := make(chan struct{}, 1)
	release := make(chan struct{})
	var handlerCalls atomic.Int32
	cfg := DefaultConfig
	cfg.Errors = func(error) {}
	cfg.BlockwiseEnable = false
	cfg.ReceivedMessageQueueSize = 1
	cfg.Handler = func(*responsewriter.ResponseWriter[*Conn], *pool.Message) {
		if handlerCalls.Add(1) == 1 {
			handlerStarted <- struct{}{}
			<-release
		}
	}
	cc := NewConnWithOpts(session, &cfg)
	defer cc.Close()

	req := cc.AcquireMessage(context.Background())
	defer cc.ReleaseMessage(req)
	req.SetType(message.Confirmable)
	req.SetCode(codes.GET)
	req.SetToken(message.Token{0x01})
	req.SetMessageID(ackMID)
	waitForAcknowledge := make(chan error, 1)
	closeFn, _, err := cc.prepareWriteMessage(req, func(*responsewriter.ResponseWriter[*Conn], *pool.Message) {
		notifyWaitForAcknowledge(waitForAcknowledge, nil)
	}, waitForAcknowledge, nil)
	require.NoError(t, err)
	defer closeFn()

	saturateReceivedMessageQueue(t, cc, handlerStarted,
		marshalTestDatagram(t, message.Message{Code: codes.GET, Type: message.NonConfirmable, MessageID: 1, Token: message.Token{0x10}}),
		marshalTestDatagram(t, message.Message{Code: codes.GET, Type: message.NonConfirmable, MessageID: 2, Token: message.Token{0x11}}))

	piggybacked := marshalTestDatagram(t, message.Message{
		Code: codes.Content, Type: message.Acknowledgement, MessageID: ackMID, Token: message.Token{0x01},
		Payload: []byte("piggybacked"),
	})
	require.ErrorIs(t, cc.ProcessNonBlocking(nil, piggybacked), ErrReceivedMessageQueueFull)
	_, pending := cc.midHandlerContainer.Load(ackMID)
	require.True(t, pending, "a dropped ACK must keep the request retransmitting so the peer repeats the response")
	select {
	case ackErr := <-waitForAcknowledge:
		require.FailNow(t, "dropped ACK must not acknowledge the request", "got %v", ackErr)
	default:
	}

	close(release)
	require.Eventually(t, func() bool {
		return handlerCalls.Load() == 2 && !cc.receivedMessageQueueFull()
	}, time.Second, time.Millisecond)
	require.NoError(t, cc.ProcessNonBlocking(nil, piggybacked))
	select {
	case ackErr := <-waitForAcknowledge:
		require.NoError(t, ackErr)
	case <-time.After(time.Second):
		require.FailNow(t, "repeated ACK was not accepted")
	}
}

func TestProcessNonBlockingDropsOSCORERequestBeforeReplayState(t *testing.T) {
	masterSecret := []byte("received queue OSCORE test secret")
	clientContext, err := oscore.NewContext(oscore.ContextConfig{
		UnsafeVolatileSenderSequence: true,
		AcceptReplayStateLoss:        true,
		MasterSecret:                 masterSecret,
		SenderID:                     []byte("client"),
		RecipientID:                  []byte("server"),
	})
	require.NoError(t, err)
	serverContext, err := oscore.NewContext(oscore.ContextConfig{
		UnsafeVolatileSenderSequence: true,
		AcceptReplayStateLoss:        true,
		MasterSecret:                 masterSecret,
		SenderID:                     []byte("server"),
		RecipientID:                  []byte("client"),
	})
	require.NoError(t, err)
	processor, err := oscore.NewProcessor(oscore.ProcessorConfig{
		Contexts:        []*oscore.Context{serverContext},
		PlaintextPolicy: oscore.PlaintextDisabled,
	})
	require.NoError(t, err)
	protect := func(mid int32, token byte) []byte {
		protected, _, protectErr := clientContext.ProtectRequest(message.Message{
			Code: codes.GET, Type: message.Confirmable, MessageID: mid, Token: message.Token{token},
		})
		require.NoError(t, protectErr)
		return marshalTestDatagram(t, protected)
	}

	session := newRecordingSession()
	defer session.Close()
	handlerStarted := make(chan struct{}, 1)
	release := make(chan struct{})
	var handlerCalls atomic.Int32
	cfg := DefaultConfig
	cfg.Errors = func(error) {}
	cfg.OSCORE = processor
	cfg.ReceivedMessageQueueSize = 1
	cfg.Handler = func(w *responsewriter.ResponseWriter[*Conn], _ *pool.Message) {
		if handlerCalls.Add(1) == 1 {
			handlerStarted <- struct{}{}
			<-release
		}
		_ = w.SetResponse(codes.Content, message.TextPlain, bytes.NewReader([]byte("ok")))
	}
	cc := NewConnWithOpts(session, &cfg)
	defer cc.Close()

	saturateReceivedMessageQueue(t, cc, handlerStarted, protect(1, 0x21), protect(2, 0x22))
	dropped := protect(3, 0x23)
	require.ErrorIs(t, cc.ProcessNonBlocking(nil, dropped), ErrReceivedMessageQueueFull)

	close(release)
	require.Eventually(t, func() bool {
		return handlerCalls.Load() == 2 && !cc.receivedMessageQueueFull()
	}, time.Second, time.Millisecond)
	// The retransmission of the dropped request must reach the handler rather
	// than being treated as a replay of an already processed request.
	require.NoError(t, cc.ProcessNonBlocking(nil, dropped))
	require.Eventually(t, func() bool { return handlerCalls.Load() == 3 }, time.Second, time.Millisecond)
}

// An unbuffered queue cannot report free capacity before receive state is
// committed, so the connection keeps room for one message and a piggybacked
// response that cannot be queued still leaves the request retransmitting.
func TestProcessNonBlockingUnbufferedQueueKeepsMIDHandler(t *testing.T) {
	const ackMID = 124
	session := newRecordingSession()
	defer session.Close()
	handlerStarted := make(chan struct{}, 1)
	release := make(chan struct{})
	var handlerCalls atomic.Int32
	cfg := DefaultConfig
	cfg.Errors = func(error) {}
	cfg.BlockwiseEnable = false
	cfg.ReceivedMessageQueueSize = 0
	cfg.Handler = func(*responsewriter.ResponseWriter[*Conn], *pool.Message) {
		if handlerCalls.Add(1) == 1 {
			handlerStarted <- struct{}{}
			<-release
		}
	}
	cc := NewConnWithOpts(session, &cfg)
	defer cc.Close()
	defer close(release)

	req := cc.AcquireMessage(context.Background())
	defer cc.ReleaseMessage(req)
	req.SetType(message.Confirmable)
	req.SetCode(codes.GET)
	req.SetToken(message.Token{0x02})
	req.SetMessageID(ackMID)
	waitForAcknowledge := make(chan error, 1)
	closeFn, _, err := cc.prepareWriteMessage(req, func(*responsewriter.ResponseWriter[*Conn], *pool.Message) {
		notifyWaitForAcknowledge(waitForAcknowledge, nil)
	}, waitForAcknowledge, nil)
	require.NoError(t, err)
	defer closeFn()

	first := marshalTestDatagram(t, message.Message{Code: codes.GET, Type: message.NonConfirmable, MessageID: 1, Token: message.Token{0x10}})
	require.Eventually(t, func() bool { return cc.ProcessNonBlocking(nil, first) == nil }, time.Second, time.Millisecond)
	select {
	case <-handlerStarted:
	case <-time.After(time.Second):
		require.FailNow(t, "handler did not start")
	}
	second := marshalTestDatagram(t, message.Message{Code: codes.GET, Type: message.NonConfirmable, MessageID: 2, Token: message.Token{0x11}})
	// Fills the single queue slot; with no slot at all this datagram is dropped.
	_ = cc.ProcessNonBlocking(nil, second)

	piggybacked := marshalTestDatagram(t, message.Message{
		Code: codes.Content, Type: message.Acknowledgement, MessageID: ackMID, Token: message.Token{0x02},
		Payload: []byte("piggybacked"),
	})
	require.ErrorIs(t, cc.ProcessNonBlocking(nil, piggybacked), ErrReceivedMessageQueueFull)
	_, pending := cc.midHandlerContainer.Load(ackMID)
	require.True(t, pending, "a dropped ACK must keep the request retransmitting so the peer repeats the response")
}

// An empty ACK is handled by its message ID handler without the queue, so a
// full queue must not drop it: the confirmable message it acknowledges would
// be retransmitted until the peer gives up (RFC 7252 section 4.2).
func TestProcessNonBlockingHandlesEmptyACKWhenQueueIsFull(t *testing.T) {
	const ackMID = 124
	session := newRecordingSession()
	defer session.Close()
	handlerStarted := make(chan struct{}, 1)
	release := make(chan struct{})
	defer close(release)
	var handlerCalls atomic.Int32
	cfg := DefaultConfig
	cfg.Errors = func(error) {}
	cfg.BlockwiseEnable = false
	cfg.ReceivedMessageQueueSize = 1
	cfg.Handler = func(*responsewriter.ResponseWriter[*Conn], *pool.Message) {
		if handlerCalls.Add(1) == 1 {
			handlerStarted <- struct{}{}
			<-release
		}
	}
	cc := NewConnWithOpts(session, &cfg)
	defer cc.Close()

	req := cc.AcquireMessage(context.Background())
	defer cc.ReleaseMessage(req)
	req.SetType(message.Confirmable)
	req.SetCode(codes.GET)
	req.SetToken(message.Token{0x02})
	req.SetMessageID(ackMID)
	waitForAcknowledge := make(chan error, 1)
	closeFn, _, err := cc.prepareWriteMessage(req, func(*responsewriter.ResponseWriter[*Conn], *pool.Message) {
		notifyWaitForAcknowledge(waitForAcknowledge, nil)
	}, waitForAcknowledge, nil)
	require.NoError(t, err)
	defer closeFn()

	saturateReceivedMessageQueue(t, cc, handlerStarted,
		marshalTestDatagram(t, message.Message{Code: codes.GET, Type: message.NonConfirmable, MessageID: 1, Token: message.Token{0x10}}),
		marshalTestDatagram(t, message.Message{Code: codes.GET, Type: message.NonConfirmable, MessageID: 2, Token: message.Token{0x11}}))

	emptyACK := marshalTestDatagram(t, message.Message{Code: codes.Empty, Type: message.Acknowledgement, MessageID: ackMID})
	require.NoError(t, cc.ProcessNonBlocking(nil, emptyACK))
	select {
	case ackErr := <-waitForAcknowledge:
		require.NoError(t, ackErr)
	case <-time.After(time.Second):
		require.FailNow(t, "empty ACK was not handled while the queue was full")
	}
}
