package qblock

import (
	"bytes"
	"context"
	"net"
	"testing"
	"time"

	"github.com/plgd-dev/go-coap/v3/message"
	"github.com/plgd-dev/go-coap/v3/message/codes"
	"github.com/plgd-dev/go-coap/v3/message/pool"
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
