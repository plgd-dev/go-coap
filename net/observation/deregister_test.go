package observation

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/plgd-dev/go-coap/v3/internal/requestnotsent"
	"github.com/plgd-dev/go-coap/v3/message"
	"github.com/plgd-dev/go-coap/v3/message/codes"
	"github.com/plgd-dev/go-coap/v3/message/pool"
	"github.com/stretchr/testify/require"
)

type deregisterClient struct {
	ownershipClient
	ctx      context.Context
	writeErr error
	written  chan struct{}
}

func (c *deregisterClient) Context() context.Context { return c.ctx }

func (c *deregisterClient) WriteMessage(*pool.Message) error {
	if c.written != nil {
		close(c.written)
	}
	return c.writeErr
}

type deregisterRequest struct {
	code    codes.Code
	token   message.Token
	path    string
	observe uint32
}

func newDeregisterHandler(cc *deregisterClient) (*Handler[*deregisterClient], <-chan deregisterRequest) {
	sent := make(chan deregisterRequest, 4)
	handler := NewHandler(cc, nil, func(req *pool.Message) (*pool.Message, error) {
		path, _ := req.Path()
		observe, _ := req.Observe()
		sent <- deregisterRequest{code: req.Code(), token: append(message.Token(nil), req.Token()...), path: path, observe: observe}
		resp := pool.NewMessage(req.Context())
		resp.SetCode(codes.Content)
		resp.SetToken(req.Token())
		return resp, nil
	})
	return handler, sent
}

func newObserveRequest(ctx context.Context, t *testing.T) *pool.Message {
	req := pool.NewMessage(ctx)
	req.SetCode(codes.GET)
	req.SetToken(message.Token("observe"))
	require.NoError(t, req.SetPath("/state"))
	req.SetObserve(0)
	return req
}

func requireDeregistered(t *testing.T, sent <-chan deregisterRequest) {
	t.Helper()
	select {
	case req := <-sent:
		require.Equal(t, deregisterRequest{code: codes.GET, token: message.Token("observe"), path: "/state", observe: 1}, req)
	case <-time.After(time.Second * 5):
		require.Fail(t, "deregistration was not sent")
	}
}

func requireNotDeregistered(t *testing.T, sent <-chan deregisterRequest) {
	t.Helper()
	select {
	case req := <-sent:
		require.Failf(t, "unexpected deregistration", "%+v", req)
	case <-time.After(time.Millisecond * 100):
	}
}

func TestNewObservationDeregistersWhenRequestContextEnds(t *testing.T) {
	cc := &deregisterClient{ctx: context.Background(), written: make(chan struct{})}
	handler, sent := newDeregisterHandler(cc)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() {
		<-cc.written
		cancel()
	}()

	o, err := handler.NewObservation(newObserveRequest(ctx, t), func(*pool.Message) {})
	require.ErrorIs(t, err, context.Canceled)
	require.Nil(t, o)
	requireDeregistered(t, sent)
	_, ok := handler.GetObservation(message.Token("observe").Hash())
	require.False(t, ok)
}

func TestNewObservationDeregistersAfterWriteMayHaveBeenSent(t *testing.T) {
	cc := &deregisterClient{ctx: context.Background(), writeErr: context.DeadlineExceeded}
	handler, sent := newDeregisterHandler(cc)

	_, err := handler.NewObservation(newObserveRequest(context.Background(), t), func(*pool.Message) {})
	require.ErrorIs(t, err, context.DeadlineExceeded)
	requireDeregistered(t, sent)
}

func TestNewObservationDoesNotDeregisterUnsentRequest(t *testing.T) {
	cc := &deregisterClient{ctx: context.Background(), writeErr: &requestnotsent.Error{Err: errors.New("cannot marshal")}}
	handler, sent := newDeregisterHandler(cc)

	_, err := handler.NewObservation(newObserveRequest(context.Background(), t), func(*pool.Message) {})
	require.Error(t, err)
	requireNotDeregistered(t, sent)
	_, ok := handler.GetObservation(message.Token("observe").Hash())
	require.False(t, ok)
}

func TestNewObservationDoesNotDeregisterOnClosedConnection(t *testing.T) {
	connCtx, closeConn := context.WithCancel(context.Background())
	cc := &deregisterClient{ctx: connCtx, written: make(chan struct{})}
	handler, sent := newDeregisterHandler(cc)
	go func() {
		<-cc.written
		closeConn()
	}()

	_, err := handler.NewObservation(newObserveRequest(context.Background(), t), func(*pool.Message) {})
	require.ErrorIs(t, err, context.Canceled)
	requireNotDeregistered(t, sent)
}

func TestNewObservationDoesNotDeregisterRefusedRegistration(t *testing.T) {
	cc := &deregisterClient{ctx: context.Background(), written: make(chan struct{})}
	handler, sent := newDeregisterHandler(cc)
	go func() {
		<-cc.written
		resp := pool.NewMessage(context.Background())
		resp.SetCode(codes.NotFound)
		resp.SetToken(message.Token("observe"))
		handler.HandleNotification(resp)
	}()

	o, err := handler.NewObservation(newObserveRequest(context.Background(), t), func(*pool.Message) {})
	require.Error(t, err)
	require.Nil(t, o)
	requireNotDeregistered(t, sent)
}
