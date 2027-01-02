package qblock

import (
	"bytes"
	"context"
	"fmt"
	"net"
	"testing"
	"time"

	"github.com/plgd-dev/go-coap/v3/message"
	"github.com/plgd-dev/go-coap/v3/message/codes"
	"github.com/plgd-dev/go-coap/v3/message/pool"
	"github.com/plgd-dev/go-coap/v3/net/responsewriter"
	"github.com/stretchr/testify/require"
)

type contextExchange struct {
	qObserveExchange
	receive func(context.Context) *pool.Message
}

func (e *contextExchange) Receive(ctx context.Context) (*pool.Message, error) {
	return e.receive(ctx), nil
}

func TestQBlockResponseContextOutlivesReceiveDeadline(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var receiveDone <-chan struct{}
	exchange := &contextExchange{receive: func(receiveCtx context.Context) *pool.Message {
		receiveDone = receiveCtx.Done()
		return pool.NewMessage(receiveCtx)
	}}
	response, err := receiveQBlockResponse(ctx, exchange, time.Now().Add(time.Minute))
	require.NoError(t, err)
	require.Same(t, ctx, response.Context())
	require.NoError(t, response.Context().Err())
	select {
	case <-receiveDone:
	default:
		t.Fatal("receive context must be canceled after returning")
	}
	cancel()
	require.ErrorIs(t, response.Context().Err(), context.Canceled)
}

type contextTransport struct {
	*qTestTransport
	onSend func(context.Context)
}

func (c *contextTransport) SendQBlock(msg *pool.Message) error {
	c.onSend(msg.Context())
	return c.qTestTransport.SendQBlock(msg)
}

func TestQBlockScheduledSetsPreserveContext(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	sent := 0
	cc := &contextTransport{
		qTestTransport: &qTestTransport{testClient: newTestClient(), jobs: make(map[string]qBlockTestJob)},
		onSend: func(sendCtx context.Context) {
			require.Same(t, ctx, sendCtx)
			require.NoError(t, sendCtx.Err())
			sent++
		},
	}
	engine := New(cc, func(err error) { t.Error(err) })
	defer engine.CloseQBlockTransfers()
	config := DefaultConfig()
	config.MaxPayloads = 1
	require.NoError(t, engine.SetConfig(config))
	response := cc.AcquireMessage(ctx)
	defer cc.ReleaseMessage(response)
	response.SetCode(codes.Content)
	response.SetBody(bytes.NewReader(make([]byte, 48)))
	require.NoError(t, engine.cacheQBlock2Response(ctx, "context", "identity", response, message.NonConfirmable, SZX16))
	require.NoError(t, engine.scheduleQ2Set(ctx, &q2SetJob[*contextTransport]{
		transport: cc, key: "context", token: []byte("token"), szx: SZX16, mode: message.NonConfirmable,
		nums: []int64{0}, count: 3, wholeBody: true,
	}, time.Now()))
	for range 3 {
		job, ok := cc.jobs["q2:context"]
		require.True(t, ok)
		delete(cc.jobs, "q2:context")
		require.NoError(t, job.run())
	}
	require.Empty(t, cc.jobs)
	require.Equal(t, 3, sent)
}

func TestQBlockDeregistrationReceiveStopsAtDeadlineWhileLateNotificationsQueue(t *testing.T) {
	request := pool.NewMessage(context.Background())
	request.SetToken([]byte("observe"))
	request.SetCode(codes.GET)
	request.SetObserve(1)
	receives := 0
	released := 0
	deadline := time.Now().Add(50 * time.Millisecond)
	exchange := &contextExchange{receive: func(context.Context) *pool.Message {
		// Like a Q-Block route, return a queued response without checking
		// the receive context.
		receives++
		if receives == 1 {
			time.Sleep(time.Until(deadline))
		}
		notification := pool.NewMessage(context.Background())
		notification.SetObserve(uint32(receives + 1))
		return notification
	}}
	response, err := receiveQBlockResponseTo(request, exchange, deadline, func(*pool.Message) { released++ },
		isLateNotificationTo(request))
	require.ErrorIs(t, err, context.DeadlineExceeded)
	require.Nil(t, response)
	require.Equal(t, 1, receives)
	require.Equal(t, 1, released)
}

func TestQBlockDeregistrationReceiveStopsWhenRequestIsCanceled(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	request := pool.NewMessage(ctx)
	request.SetToken([]byte("observe"))
	request.SetCode(codes.GET)
	request.SetObserve(1)
	receives := 0
	exchange := &contextExchange{receive: func(context.Context) *pool.Message {
		receives++
		cancel()
		notification := pool.NewMessage(context.Background())
		notification.SetObserve(2)
		return notification
	}}
	response, err := receiveQBlockResponseTo(request, exchange, time.Now().Add(time.Minute), func(*pool.Message) {},
		isLateNotificationTo(request))
	require.ErrorIs(t, err, context.Canceled)
	require.Nil(t, response)
	require.Equal(t, 1, receives)
}

// TestQBlockResponseOfClosedExchangeIsAnError checks that an exchange
// returning no response and no error, as a closed one may, ends the receive
// with net.ErrClosed instead of a nil response its callers would read.
func TestQBlockResponseOfClosedExchangeIsAnError(t *testing.T) {
	request := pool.NewMessage(context.Background())
	request.SetToken(message.Token("observe"))
	request.SetCode(codes.GET)
	request.SetObserve(1)
	exchange := &contextExchange{receive: func(context.Context) *pool.Message { return nil }}
	response, err := receiveQBlockResponse(request.Context(), exchange, time.Now().Add(time.Minute))
	require.ErrorIs(t, err, net.ErrClosed)
	require.Nil(t, response)
	response, err = receiveQBlockResponseTo(request, exchange, time.Now().Add(time.Minute),
		func(*pool.Message) {}, isLateNotificationTo(request))
	require.ErrorIs(t, err, net.ErrClosed)
	require.Nil(t, response)
}

// poisonedReleaseTransport gives every message it releases a canceled
// context, as if the pool had already handed it to another request. It keeps
// released messages out of the pool, so no other user can race on them, and
// records the messages it handed out and released.
type poisonedReleaseTransport struct {
	*qTestTransport
	poisoned context.Context
	acquired []*pool.Message
	released map[*pool.Message]bool
}

func (c *poisonedReleaseTransport) AcquireMessage(ctx context.Context) *pool.Message {
	m := c.qTestTransport.AcquireMessage(ctx)
	c.acquired = append(c.acquired, m)
	return m
}

func (c *poisonedReleaseTransport) ReleaseMessage(m *pool.Message) {
	c.released[m] = true
	m.SetContext(c.poisoned)
}

// requestContextKey keys a sentinel value of the request context, so a sent
// payload can be checked to carry that context rather than the poisoned one.
type requestContextKey struct{}

// TestQBlock2ContinuationKeepsRequestContextAfterRelease checks that the
// payloads following the first response to a Q-Block2 request with M=1
// (RFC 9177 Section 4.4) are sent with the context of the request. They are
// scheduled once the response is written, after the handler request, a
// clone at the negotiated (here lowered) SZX, has been released.
func TestQBlock2ContinuationKeepsRequestContextAfterRelease(t *testing.T) {
	poisoned, cancelPoisoned := context.WithCancel(context.Background())
	cancelPoisoned()
	cc := &poisonedReleaseTransport{
		qTestTransport: &qTestTransport{testClient: newTestClient(), jobs: make(map[string]qBlockTestJob)},
		poisoned:       poisoned,
		released:       make(map[*pool.Message]bool),
	}
	b := New(cc, func(err error) { t.Error(err) })
	defer b.CloseQBlockTransfers()

	const sentinel = "Q-Block2 request"
	requestCtx, cancelRequest := context.WithCancel(context.WithValue(context.Background(), requestContextKey{}, sentinel))
	defer cancelRequest()
	ctx, runPostWrite := responsewriter.WithPostWriteCallbacks(requestCtx)
	req := pool.NewMessage(ctx)
	req.SetCode(codes.GET)
	req.SetType(message.NonConfirmable)
	req.SetToken([]byte("context"))
	require.NoError(t, req.SetPath("/q"))
	// The client asks for 64-byte blocks; the server lowers them to 16.
	value, err := EncodeQBlockOption(SZX64, 0, true)
	require.NoError(t, err)
	req.SetOptionUint32(message.QBlock2, value)

	body := bytes.Repeat([]byte{7}, 4*16)
	w := responsewriter.New(cc.AcquireMessage(ctx), cc)
	defer func() { cc.ReleaseMessage(w.Message()) }()
	require.NoError(t, b.handleQBlock2(w, req, SZX16, nil, func(w *responsewriter.ResponseWriter[*poisonedReleaseTransport], _ *pool.Message) {
		require.NoError(t, w.SetResponse(codes.Content, message.AppOctets, bytes.NewReader(body)))
	}))
	got, err := w.Message().GetOptionUint32(message.QBlock2)
	require.NoError(t, err)
	szx, num, more, err := DecodeQBlockOption(got)
	require.NoError(t, err)
	require.Equal(t, SZX16, szx)
	require.Equal(t, int64(0), num)
	require.True(t, more)
	require.Empty(t, cc.jobs, "the rest is scheduled only after the response is written")
	// Every clone of the request (two today: one per SZX) is released, its
	// context poisoned, before the response is written; the continuation
	// must not take its context from any of them.
	clones := 0
	for _, m := range cc.acquired {
		// Responses share the request's token: only GETs are request clones.
		if m == w.Message() || string(m.Token()) != "context" || m.Code() != codes.GET {
			continue
		}
		clones++
		require.True(t, cc.released[m], "a request clone must be released before the response is written")
	}
	require.Positive(t, clones, "the handler must get a clone of the request")

	runPostWrite()
	// The processor of the request may end its context once it was handled.
	cancelRequest()
	require.Len(t, cc.jobs, 1)
	for key, job := range cc.jobs {
		delete(cc.jobs, key)
		require.NoError(t, job.run())
	}
	require.Len(t, cc.sentContexts, 3)
	for _, sent := range cc.sentContexts {
		require.Equal(t, sentinel, sent.Value(requestContextKey{}), "a payload must be sent with the request context")
		require.NoError(t, sent.Err(), "a payload must not be sent with a released message's context")
	}
}

// The payloads of a notification after the first are sent once WriteNotification
// has returned: they keep the values of the context of the notification, but not
// its end.
func TestQBlockNotificationBodyOutlivesCallerContext(t *testing.T) {
	for _, mode := range []message.Type{message.Confirmable, message.NonConfirmable} {
		for _, final := range []bool{false, true} {
			t.Run(fmt.Sprintf("%v/final=%t", mode, final), func(t *testing.T) {
				cc, engine, request := newNotificationTestEngine(t, func(err error) { t.Error(err) })
				key := q2JobKey(q2TransferKey(request, nil), nil, nil, false)
				write := func(ctx context.Context, observe uint32) {
					notification := newTestNotification(request, observe)
					notification.SetType(mode)
					if final {
						notification.SetCode(codes.NotFound)
						notification.Remove(message.Observe)
					}
					notification.SetContext(ctx)
					handled, err := engine.WriteNotification(notification, nil)
					require.True(t, handled)
					require.NoError(t, err)
				}
				ctx, cancel := context.WithCancel(context.WithValue(context.Background(), requestContextKey{}, "notification"))
				write(ctx, 1)
				cancel()
				for len(cc.jobs) > 0 {
					runAsyncTestJob(t, cc.asyncTestTransport, key)
					sent := cc.sentContexts[len(cc.sentContexts)-1]
					require.NoError(t, sent.Err())
					require.Equal(t, "notification", sent.Value(requestContextKey{}))
					if mode == message.Confirmable {
						cc.done(nil)
					}
				}
				require.Len(t, cc.sent, 4)
			})
		}
	}
}

// A payload that waits for its acknowledgement outlives its body, as its result
// decides on the observation, but ends with the observation.
func TestQBlockNotificationPayloadEndsWithTransfer(t *testing.T) {
	cc, engine, request := newNotificationTestEngine(t, func(err error) { t.Error(err) })
	handled, err := engine.WriteNotification(newTestNotification(request, 1), nil)
	require.True(t, handled)
	require.NoError(t, err)
	runAsyncTestJob(t, cc.asyncTestTransport, q2JobKey(q2TransferKey(request, nil), nil, nil, false))
	sent := cc.sentContexts[len(cc.sentContexts)-1]
	require.NoError(t, sent.Err())
	engine.CheckExpirations(time.Now().Add(time.Hour))
	require.NoError(t, sent.Err())
	engine.CancelQBlockObservation(request.Token(), nil)
	require.ErrorIs(t, sent.Err(), context.Canceled)
	cc.done(sent.Err())
	require.Empty(t, cc.jobs)
	require.Len(t, cc.sent, 2)
}
