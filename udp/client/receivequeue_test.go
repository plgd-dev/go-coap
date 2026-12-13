package client

import (
	"bytes"
	"context"
	"testing"
	"time"

	"github.com/plgd-dev/go-coap/v3/message"
	"github.com/plgd-dev/go-coap/v3/message/codes"
	"github.com/plgd-dev/go-coap/v3/message/pool"
	"github.com/plgd-dev/go-coap/v3/net/client"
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

// newQueueFullTestConn returns a connection with a received message queue of
// queueSize whose handler blocks on the first message until release is
// closed, and a confirmable GET with token and message ID mid that waits for
// its acknowledgement on the returned channel.
func newQueueFullTestConn(t *testing.T, queueSize int, token message.Token, mid int32) (cc *Conn, handlerStarted <-chan struct{}, release chan struct{}, acknowledged <-chan error) {
	t.Helper()
	session := newRecordingSession()
	t.Cleanup(func() { _ = session.Close() })
	started := make(chan struct{}, 1)
	release = make(chan struct{})
	var handlerCalls atomic.Int32
	cfg := DefaultConfig
	cfg.Errors = func(error) {}
	cfg.BlockwiseEnable = false
	cfg.ReceivedMessageQueueSize = queueSize
	cfg.Handler = func(*responsewriter.ResponseWriter[*Conn], *pool.Message) {
		if handlerCalls.Add(1) == 1 {
			started <- struct{}{}
			<-release
		}
	}
	cc = NewConnWithOpts(session, &cfg)
	t.Cleanup(func() { _ = cc.Close() })

	req := cc.AcquireMessage(context.Background())
	t.Cleanup(func() { cc.ReleaseMessage(req) })
	req.SetType(message.Confirmable)
	req.SetCode(codes.GET)
	req.SetToken(token)
	req.SetMessageID(mid)
	waitForAcknowledge := make(chan error, 1)
	closeFn, _, err := cc.prepareWriteMessage(req, func(*responsewriter.ResponseWriter[*Conn], *pool.Message) {
		notifyWaitForAcknowledge(waitForAcknowledge, nil)
	}, waitForAcknowledge, nil)
	require.NoError(t, err)
	t.Cleanup(closeFn)
	return cc, started, release, waitForAcknowledge
}

// A piggybacked response ends the exchange: the peer does not retransmit it,
// and it may not answer the retransmitted request again, as a device that
// resets after the request does. A full queue must not drop it, nor block the
// read path: it is handled in a goroutine of its own.
func TestProcessNonBlockingHandlesPiggybackedResponseWhenQueueIsFull(t *testing.T) {
	const ackMID = 123
	cc, handlerStarted, release, acknowledged := newQueueFullTestConn(t, 1, message.Token{0x01}, ackMID)
	defer close(release)
	responses, removeHandler, err := client.RegisterRequestHandler(message.Token{0x01}, cc.tokenHandlerContainer, &cc.tokenlessHandler)
	require.NoError(t, err)
	defer func() { _ = removeHandler(nil) }()

	saturateReceivedMessageQueue(t, cc, handlerStarted,
		marshalTestDatagram(t, message.Message{Code: codes.GET, Type: message.NonConfirmable, MessageID: 1, Token: message.Token{0x10}}),
		marshalTestDatagram(t, message.Message{Code: codes.GET, Type: message.NonConfirmable, MessageID: 2, Token: message.Token{0x11}}))

	piggybacked := marshalTestDatagram(t, message.Message{
		Code: codes.Content, Type: message.Acknowledgement, MessageID: ackMID, Token: message.Token{0x01},
		Payload: []byte("piggybacked"),
	})
	require.NoError(t, cc.ProcessNonBlocking(nil, piggybacked))
	select {
	case ackErr := <-acknowledged:
		require.NoError(t, ackErr)
	case <-time.After(time.Second):
		require.FailNow(t, "piggybacked response did not acknowledge the request while the queue was full")
	}
	_, pending := cc.midHandlerContainer.Load(ackMID)
	require.False(t, pending)
	select {
	case resp := <-responses:
		body, err := resp.ReadBody()
		require.NoError(t, err)
		require.Equal(t, []byte("piggybacked"), body)
		cc.ReleaseMessage(resp)
	case <-time.After(time.Second):
		require.FailNow(t, "the piggybacked response must be handled while the queued messages wait")
	}
	require.True(t, cc.receivedMessageQueueFull())
	require.Eventually(t, func() bool { return cc.fullQueueBypasses.Load() == 0 }, time.Second, time.Millisecond)

	// The request is answered, so a duplicate of its ACK is dropped as any
	// other message.
	require.ErrorIs(t, cc.ProcessNonBlocking(nil, piggybacked), ErrReceivedMessageQueueFull)
}

// While maxFullQueueBypasses responses are handled outside the full queue, a
// further piggybacked response is dropped before its message ID handler is
// removed: the request is still retransmitted, so its response comes again
// and is handled once a reservation is free.
func TestProcessNonBlockingDropsPiggybackedResponseOverBypassLimit(t *testing.T) {
	const ackMID = 126
	cc, handlerStarted, release, acknowledged := newQueueFullTestConn(t, 1, message.Token{0x05}, ackMID)
	defer close(release)

	saturateReceivedMessageQueue(t, cc, handlerStarted,
		marshalTestDatagram(t, message.Message{Code: codes.GET, Type: message.NonConfirmable, MessageID: 1, Token: message.Token{0x10}}),
		marshalTestDatagram(t, message.Message{Code: codes.GET, Type: message.NonConfirmable, MessageID: 2, Token: message.Token{0x11}}))

	piggybacked := marshalTestDatagram(t, message.Message{
		Code: codes.Content, Type: message.Acknowledgement, MessageID: ackMID, Token: message.Token{0x05},
	})
	cc.fullQueueBypasses.Store(maxFullQueueBypasses)
	require.ErrorIs(t, cc.ProcessNonBlocking(nil, piggybacked), ErrReceivedMessageQueueFull)
	require.Equal(t, int32(maxFullQueueBypasses), cc.fullQueueBypasses.Load())
	_, pending := cc.midHandlerContainer.Load(ackMID)
	require.True(t, pending)
	select {
	case ackErr := <-acknowledged:
		require.FailNow(t, "dropped ACK must not acknowledge the request", "got %v", ackErr)
	default:
	}

	cc.fullQueueBypasses.Store(0)
	require.NoError(t, cc.ProcessNonBlocking(nil, piggybacked))
	select {
	case ackErr := <-acknowledged:
		require.NoError(t, ackErr)
	case <-time.After(time.Second):
		require.FailNow(t, "piggybacked response did not acknowledge the request")
	}
}

// An ACK of a confirmable response of ours, such as a notification, carries no
// response (RFC 7252 section 5.2.1): one with a response code does not bypass
// a full queue and leaves the message ID handler of the notification in place.
func TestProcessNonBlockingDropsACKWithCodeOfNotificationWhenQueueIsFull(t *testing.T) {
	const ackMID = 127
	cc, handlerStarted, release, _ := newQueueFullTestConn(t, 1, message.Token{0x06}, 1000)
	defer close(release)

	notification := cc.AcquireMessage(context.Background())
	t.Cleanup(func() { cc.ReleaseMessage(notification) })
	notification.SetType(message.Confirmable)
	notification.SetCode(codes.Content)
	notification.SetToken(message.Token{0x07})
	notification.SetMessageID(ackMID)
	closeFn, _, err := cc.prepareWriteMessage(notification, func(*responsewriter.ResponseWriter[*Conn], *pool.Message) {}, make(chan error, 1), nil)
	require.NoError(t, err)
	t.Cleanup(closeFn)

	saturateReceivedMessageQueue(t, cc, handlerStarted,
		marshalTestDatagram(t, message.Message{Code: codes.GET, Type: message.NonConfirmable, MessageID: 1, Token: message.Token{0x10}}),
		marshalTestDatagram(t, message.Message{Code: codes.GET, Type: message.NonConfirmable, MessageID: 2, Token: message.Token{0x11}}))

	ack := marshalTestDatagram(t, message.Message{
		Code: codes.Content, Type: message.Acknowledgement, MessageID: ackMID, Token: message.Token{0x07},
	})
	require.ErrorIs(t, cc.ProcessNonBlocking(nil, ack), ErrReceivedMessageQueueFull)
	require.Zero(t, cc.fullQueueBypasses.Load())
	_, pending := cc.midHandlerContainer.Load(ackMID)
	require.True(t, pending)
}

// A reserved response that its message ID handler did not match, because the
// handler expired after the reservation, is dropped as before and returns the
// reservation.
func TestPushReceivedMessageDropsUnmatchedResponseWithBypass(t *testing.T) {
	cc, handlerStarted, release, _ := newQueueFullTestConn(t, 1, message.Token{0x08}, 128)
	defer close(release)
	saturateReceivedMessageQueue(t, cc, handlerStarted,
		marshalTestDatagram(t, message.Message{Code: codes.GET, Type: message.NonConfirmable, MessageID: 1, Token: message.Token{0x10}}),
		marshalTestDatagram(t, message.Message{Code: codes.GET, Type: message.NonConfirmable, MessageID: 2, Token: message.Token{0x11}}))

	bypass := cc.reserveFullQueueBypass()
	require.NotNil(t, bypass)
	resp := cc.AcquireMessage(context.Background())
	resp.SetType(message.Acknowledgement)
	resp.SetCode(codes.Content)
	resp.SetToken(message.Token{0x08})
	resp.SetMessageID(128)
	require.ErrorIs(t, cc.pushReceivedMessage(resp, true, bypass), ErrReceivedMessageQueueFull)
	bypass.release()
	require.Zero(t, cc.fullQueueBypasses.Load())
}

// Once dispatch has stopped, as the connection closes, a matched response
// that cannot be handled outside the queue is released without an error: its
// request is already acknowledged, so it is not a message the peer repeats.
func TestHandleOutsideQueueAfterDispatchStopped(t *testing.T) {
	session := newRecordingSession()
	t.Cleanup(func() { _ = session.Close() })
	cfg := DefaultConfig
	cfg.Errors = func(error) {}
	var handled atomic.Int32
	cfg.Handler = func(*responsewriter.ResponseWriter[*Conn], *pool.Message) { handled.Add(1) }
	cc := NewConnWithOpts(session, &cfg)
	t.Cleanup(func() { _ = cc.Close() })
	cc.receivedMessageReader.StopAndWait()

	bypass := cc.reserveFullQueueBypass()
	require.NotNil(t, bypass)
	resp := cc.AcquireMessage(context.Background())
	resp.SetType(message.Acknowledgement)
	resp.SetCode(codes.Content)
	require.NoError(t, cc.handleOutsideQueue(resp, bypass))
	bypass.release()
	require.Zero(t, cc.fullQueueBypasses.Load())
	require.Zero(t, handled.Load())
}

// Only a response that answers a pending request bypasses a full queue: an ACK
// with another token does not answer it (RFC 7252 section 5.3.2).
func TestProcessNonBlockingDropsACKWithOtherTokenWhenQueueIsFull(t *testing.T) {
	const ackMID = 125
	cc, handlerStarted, release, acknowledged := newQueueFullTestConn(t, 1, message.Token{0x03}, ackMID)
	defer close(release)

	saturateReceivedMessageQueue(t, cc, handlerStarted,
		marshalTestDatagram(t, message.Message{Code: codes.GET, Type: message.NonConfirmable, MessageID: 1, Token: message.Token{0x10}}),
		marshalTestDatagram(t, message.Message{Code: codes.GET, Type: message.NonConfirmable, MessageID: 2, Token: message.Token{0x11}}))

	otherToken := marshalTestDatagram(t, message.Message{
		Code: codes.Content, Type: message.Acknowledgement, MessageID: ackMID, Token: message.Token{0x04},
		Payload: []byte("piggybacked"),
	})
	require.ErrorIs(t, cc.ProcessNonBlocking(nil, otherToken), ErrReceivedMessageQueueFull)
	_, pending := cc.midHandlerContainer.Load(ackMID)
	require.True(t, pending)
	select {
	case ackErr := <-acknowledged:
		require.FailNow(t, "dropped ACK must not acknowledge the request", "got %v", ackErr)
	default:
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
// committed, so the connection keeps room for one message. A piggybacked
// response that finds it taken is still handled outside the queue.
func TestProcessNonBlockingUnbufferedQueueHandlesPiggybackedResponse(t *testing.T) {
	const ackMID = 124
	cc, handlerStarted, release, acknowledged := newQueueFullTestConn(t, 0, message.Token{0x02}, ackMID)
	defer close(release)
	responses, removeHandler, err := client.RegisterRequestHandler(message.Token{0x02}, cc.tokenHandlerContainer, &cc.tokenlessHandler)
	require.NoError(t, err)
	defer func() { _ = removeHandler(nil) }()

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
	require.NoError(t, cc.ProcessNonBlocking(nil, piggybacked))
	select {
	case ackErr := <-acknowledged:
		require.NoError(t, ackErr)
	case <-time.After(time.Second):
		require.FailNow(t, "piggybacked response did not acknowledge the request")
	}
	_, pending := cc.midHandlerContainer.Load(ackMID)
	require.False(t, pending)
	select {
	case resp := <-responses:
		body, err := resp.ReadBody()
		require.NoError(t, err)
		require.Equal(t, []byte("piggybacked"), body)
		cc.ReleaseMessage(resp)
	case <-time.After(time.Second):
		require.FailNow(t, "the piggybacked response was not delivered")
	}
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

// addPendingTestRequest prepares a confirmable GET with token and message ID
// mid on cc that waits for its acknowledgement on the returned channel.
func addPendingTestRequest(t *testing.T, cc *Conn, token message.Token, mid int32) <-chan error {
	t.Helper()
	req := cc.AcquireMessage(context.Background())
	t.Cleanup(func() { cc.ReleaseMessage(req) })
	req.SetType(message.Confirmable)
	req.SetCode(codes.GET)
	req.SetToken(token)
	req.SetMessageID(mid)
	waitForAcknowledge := make(chan error, 1)
	closeFn, _, err := cc.prepareWriteMessage(req, func(*responsewriter.ResponseWriter[*Conn], *pool.Message) {
		notifyWaitForAcknowledge(waitForAcknowledge, nil)
	}, waitForAcknowledge, nil)
	require.NoError(t, err)
	t.Cleanup(closeFn)
	return waitForAcknowledge
}

// maxFullQueueBypasses piggybacked responses whose handlers block occupy all
// reservations: one more is dropped with ErrReceivedMessageQueueFull and its
// request stays pending, so it is retransmitted. Once the handlers return, the
// response of the retransmitted request is handled.
func TestProcessNonBlockingBypassLimitWithBlockedHandlers(t *testing.T) {
	const firstMID = 300
	cc, handlerStarted, release, _ := newQueueFullTestConn(t, 1, message.Token{0x30}, firstMID-1)
	defer close(release)
	// All the requests are outstanding at once (RFC 7252 section 4.7).
	cc.Transmission().SetTransmissionNStart(2 * maxFullQueueBypasses)
	unblock := make(chan struct{})
	defer close(unblock)
	handling := make(chan struct{}, maxFullQueueBypasses+1)
	acks := make([]<-chan error, 0, maxFullQueueBypasses+1)
	for i := range maxFullQueueBypasses + 1 {
		token := message.Token{0x40, byte(i)}
		acks = append(acks, addPendingTestRequest(t, cc, token, firstMID+int32(i)))
		cc.tokenHandlerContainer.Store(token.Hash(), func(*responsewriter.ResponseWriter[*Conn], *pool.Message) {
			handling <- struct{}{}
			<-unblock
		})
	}
	piggybacked := func(i int) []byte {
		return marshalTestDatagram(t, message.Message{
			Code: codes.Content, Type: message.Acknowledgement, MessageID: firstMID + int32(i), Token: message.Token{0x40, byte(i)},
		})
	}

	saturateReceivedMessageQueue(t, cc, handlerStarted,
		marshalTestDatagram(t, message.Message{Code: codes.GET, Type: message.NonConfirmable, MessageID: 1, Token: message.Token{0x10}}),
		marshalTestDatagram(t, message.Message{Code: codes.GET, Type: message.NonConfirmable, MessageID: 2, Token: message.Token{0x11}}))

	for i := range maxFullQueueBypasses {
		require.NoError(t, cc.ProcessNonBlocking(nil, piggybacked(i)))
		select {
		case <-handling:
		case <-time.After(time.Second):
			require.FailNow(t, "the piggybacked response was not handled outside the full queue", "response %d", i)
		}
		require.NoError(t, <-acks[i])
	}
	require.Equal(t, int32(maxFullQueueBypasses), cc.fullQueueBypasses.Load())

	last := maxFullQueueBypasses
	require.ErrorIs(t, cc.ProcessNonBlocking(nil, piggybacked(last)), ErrReceivedMessageQueueFull)
	_, pending := cc.midHandlerContainer.Load(firstMID + int32(last))
	require.True(t, pending, "the request of a dropped response must stay pending")
	select {
	case ackErr := <-acks[last]:
		require.FailNow(t, "dropped response must not acknowledge the request", "got %v", ackErr)
	default:
	}

	for range maxFullQueueBypasses {
		unblock <- struct{}{}
	}
	require.Eventually(t, func() bool { return cc.fullQueueBypasses.Load() == 0 }, time.Second, time.Millisecond)
	require.NoError(t, cc.ProcessNonBlocking(nil, piggybacked(last)))
	select {
	case <-handling:
	case <-time.After(time.Second):
		require.FailNow(t, "the response of the retransmitted request was not handled")
	}
	require.NoError(t, <-acks[last])
}
