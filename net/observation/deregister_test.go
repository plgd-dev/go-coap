package observation

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/plgd-dev/go-coap/v3/internal/oscoreregistration"
	"github.com/plgd-dev/go-coap/v3/internal/requestnotsent"
	"github.com/plgd-dev/go-coap/v3/message"
	"github.com/plgd-dev/go-coap/v3/message/codes"
	"github.com/plgd-dev/go-coap/v3/message/pool"
	"github.com/plgd-dev/go-coap/v3/net/oscore"
	pkgErrors "github.com/plgd-dev/go-coap/v3/pkg/errors"
	"github.com/stretchr/testify/require"
)

type deregisterClient struct {
	ownershipClient
	ctx      context.Context
	writeErr error
	written  chan struct{}
	onWrite  func()
}

func (c *deregisterClient) Context() context.Context { return c.ctx }

func (c *deregisterClient) WriteMessage(*pool.Message) error {
	if c.written != nil {
		close(c.written)
	}
	if c.onWrite != nil {
		c.onWrite()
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
	require.Eventually(t, func() bool {
		_, ok := handler.observations.Load(string(message.Token("observe")))
		return !ok
	}, time.Second*5, time.Millisecond*10)
}

func TestNewObservationKeepsTheTokenUntilDeregistered(t *testing.T) {
	cc := &deregisterClient{ctx: context.Background(), writeErr: context.DeadlineExceeded}
	started := make(chan struct{})
	release := make(chan struct{})
	handler := NewHandler(cc, nil, func(req *pool.Message) (*pool.Message, error) {
		close(started)
		<-release
		resp := pool.NewMessage(req.Context())
		resp.SetCode(codes.Content)
		resp.SetToken(req.Token())
		return resp, nil
	})

	_, err := handler.NewObservation(newObserveRequest(context.Background(), t), func(*pool.Message) {})
	require.ErrorIs(t, err, context.DeadlineExceeded)
	<-started
	// While the deregistration is pending, a registration with its token would
	// take its response, or be ended by it at the server.
	_, err = handler.NewObservation(newObserveRequest(context.Background(), t), func(*pool.Message) {})
	require.ErrorIs(t, err, pkgErrors.ErrKeyAlreadyExists)
	// The reserved token belongs to no active observation.
	_, ok := handler.GetObservationByToken(message.Token("observe"))
	require.False(t, ok)
	_, ok = handler.GetObservationRequest(message.Token("observe"))
	require.False(t, ok)
	close(release)
	require.Eventually(t, func() bool {
		_, ok := handler.observations.Load(string(message.Token("observe")))
		return !ok
	}, time.Second*5, time.Millisecond*10)
}

func TestNewObservationDeregistersWithTheRegistrationAsMade(t *testing.T) {
	cc := &deregisterClient{ctx: context.Background(), writeErr: context.DeadlineExceeded}
	type deregistration struct {
		code    codes.Code
		observe uint32
		hasSize bool
		payload string
	}
	sent := make(chan deregistration, 1)
	handler := NewHandler(cc, nil, func(req *pool.Message) (*pool.Message, error) {
		observe, _ := req.Observe()
		payload, _ := req.ReadBody()
		sent <- deregistration{code: req.Code(), observe: observe, hasSize: req.HasOption(message.Size2), payload: string(payload)}
		resp := pool.NewMessage(req.Context())
		resp.SetCode(codes.Content)
		resp.SetToken(req.Token())
		return resp, nil
	})
	req := newObserveRequest(context.Background(), t)
	req.SetCode(codes.FETCH)
	req.SetContentFormat(message.AppJSON)
	req.SetBody(bytes.NewReader([]byte(`{"q":1}`)))

	_, err := handler.NewObservationWithPrepare(req, func(req *pool.Message) error {
		req.SetOptionUint32(message.Size2, 0)
		return nil
	}, func(*pool.Message) {})
	require.ErrorIs(t, err, context.DeadlineExceeded)
	select {
	case got := <-sent:
		require.Equal(t, deregistration{code: codes.FETCH, observe: 1, payload: `{"q":1}`}, got)
	case <-time.After(time.Second * 5):
		require.Fail(t, "deregistration was not sent")
	}
}

func TestNewObservationDeregistersAfterWriteMayHaveBeenSent(t *testing.T) {
	cc := &deregisterClient{ctx: context.Background(), writeErr: context.DeadlineExceeded}
	handler, sent := newDeregisterHandler(cc)

	_, err := handler.NewObservation(newObserveRequest(context.Background(), t), func(*pool.Message) {})
	require.ErrorIs(t, err, context.DeadlineExceeded)
	requireDeregistered(t, sent)
}

// A registration whose first datagram was sent is deregistered, also when only
// a retransmission of it was not sent.
func TestNewObservationDeregistersAfterUnsentRetransmission(t *testing.T) {
	refused := &requestnotsent.Error{Err: errors.New("refused")}
	cc := &deregisterClient{ctx: context.Background(), writeErr: &requestnotsent.AfterSendError{Err: refused}}
	handler, sent := newDeregisterHandler(cc)

	_, err := handler.NewObservation(newObserveRequest(context.Background(), t), func(*pool.Message) {})
	require.ErrorIs(t, err, refused)
	requireDeregistered(t, sent)
}

func TestNewObservationDoesNotDeregisterUnsentRequest(t *testing.T) {
	cc := &deregisterClient{ctx: context.Background(), writeErr: &requestnotsent.Error{Err: errors.New("cannot marshal")}}
	handler, sent := newDeregisterHandler(cc)

	_, err := handler.NewObservation(newObserveRequest(context.Background(), t), func(*pool.Message) {})
	require.Error(t, err)
	requireNotDeregistered(t, sent)
	_, ok := handler.GetObservationByToken(message.Token("observe"))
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

func refuseRegistration(handler *Handler[*deregisterClient]) {
	resp := pool.NewMessage(context.Background())
	resp.SetCode(codes.NotFound)
	resp.SetToken(message.Token("observe"))
	handler.HandleNotification(resp)
}

// failUnprotected delivers an unprotected OSCORE processing error, which
// anyone on the path could have sent.
func failUnprotected(handler *Handler[*deregisterClient]) {
	resp := pool.NewMessage(oscore.ContextWithUnprotectedProcessingError(context.Background()))
	resp.SetCode(codes.Unauthorized)
	resp.SetToken(message.Token("observe"))
	handler.HandleNotification(resp)
}

func TestNewObservationDoesNotDeregisterRefusalRacingCancellation(t *testing.T) {
	// The refusal arrives and the request context ends while the registration
	// is written: both are ready when NewObservation picks. The refusal gets
	// no callback.
	sents := make([]<-chan deregisterRequest, 0, 32)
	for range cap(sents) {
		cc := &deregisterClient{ctx: context.Background()}
		handler, sent := newDeregisterHandler(cc)
		sents = append(sents, sent)
		ctx, cancel := context.WithCancel(context.Background())
		cc.onWrite = func() {
			refuseRegistration(handler)
			cancel()
		}

		o, err := handler.NewObservation(newObserveRequest(ctx, t), func(*pool.Message) {
			require.Fail(t, "a refused registration has no callback")
		})
		require.Error(t, err)
		require.Nil(t, o)
		cancel()
	}
	// A deregistration is sent from its own goroutine.
	time.Sleep(time.Millisecond * 100)
	for _, sent := range sents {
		select {
		case req := <-sent:
			require.Failf(t, "unexpected deregistration", "%+v", req)
		default:
		}
	}
}

func TestNewObservationDoesNotDeregisterRefusalBeforeWriteError(t *testing.T) {
	// The refusal arrives while the write still reports an error that leaves
	// open whether the request was sent: the refusal decides the
	// registration, without a callback.
	cc := &deregisterClient{ctx: context.Background(), writeErr: context.Canceled}
	handler, sent := newDeregisterHandler(cc)
	cc.onWrite = func() { refuseRegistration(handler) }

	o, err := handler.NewObservation(newObserveRequest(context.Background(), t), func(*pool.Message) {
		require.Fail(t, "a refused registration has no callback")
	})
	require.ErrorContains(t, err, "unexpected return code")
	require.Nil(t, o)
	requireNotDeregistered(t, sent)
}

func TestNewObservationDeregistersAfterUnprotectedOSCOREError(t *testing.T) {
	// The unprotected error arrives while the write still reports an error
	// that leaves open whether the request was sent.
	cc := &deregisterClient{ctx: context.Background(), writeErr: context.Canceled}
	handler, sent := newDeregisterHandler(cc)
	cc.onWrite = func() { failUnprotected(handler) }

	o, err := handler.NewObservation(newObserveRequest(context.Background(), t), func(*pool.Message) {
		require.Fail(t, "a failed registration has no callback")
	})
	require.ErrorContains(t, err, "unexpected return code")
	require.Nil(t, o)
	requireDeregistered(t, sent)
}

func TestNewObservationDeregistersWhenAnsweredByUnprotectedOSCOREError(t *testing.T) {
	cc := &deregisterClient{ctx: context.Background(), written: make(chan struct{})}
	handler, sent := newDeregisterHandler(cc)
	go func() {
		<-cc.written
		failUnprotected(handler)
	}()

	o, err := handler.NewObservation(newObserveRequest(context.Background(), t), func(*pool.Message) {})
	require.Error(t, err)
	require.Nil(t, o)
	requireDeregistered(t, sent)
}

// An unprotected error does not accept a registration: its deregistration stays
// bound to the context that protected it, also when its write counts as not
// sent.
func TestDeregistrationAfterUnprotectedOSCOREErrorKeepsContextOfRegistration(t *testing.T) {
	cc := &deregisterClient{ctx: context.Background()}
	bound := make(chan any, 1)
	handler := NewHandler(cc, nil, func(req *pool.Message) (*pool.Message, error) {
		bound <- oscoreregistration.SecurityContext(req.Context())
		return nil, context.Canceled
	})
	cc.onWrite = func() {
		o, ok := handler.GetObservationByToken(message.Token("observe"))
		require.True(t, ok)
		settled := oscoreregistration.Protected(o, "context")
		failUnprotected(handler)
		settled(false)
	}

	_, err := handler.NewObservation(newObserveRequest(context.Background(), t), func(*pool.Message) {})
	require.ErrorContains(t, err, "unexpected return code")
	select {
	case securityContext := <-bound:
		require.Equal(t, "context", securityContext)
	case <-time.After(time.Second * 5):
		require.Fail(t, "deregistration was not sent")
	}
}

func TestNewObservationDeregistersWhenAnsweredByUnprotectedProxyError(t *testing.T) {
	cc := &deregisterClient{ctx: context.Background(), written: make(chan struct{})}
	handler, sent := newDeregisterHandler(cc)
	go func() {
		<-cc.written
		resp := pool.NewMessage(oscore.ContextWithUnprotectedProxyError(context.Background()))
		resp.SetCode(codes.BadGateway)
		resp.SetToken(message.Token("observe"))
		handler.HandleNotification(resp)
	}()

	o, err := handler.NewObservation(newObserveRequest(context.Background(), t), func(*pool.Message) {})
	require.Error(t, err)
	require.Nil(t, o)
	requireDeregistered(t, sent)
}

func TestNewObservationDoesNotDeregisterRefusedRegistration(t *testing.T) {
	cc := &deregisterClient{ctx: context.Background(), written: make(chan struct{})}
	handler, sent := newDeregisterHandler(cc)
	go func() {
		<-cc.written
		refuseRegistration(handler)
	}()

	o, err := handler.NewObservation(newObserveRequest(context.Background(), t), func(*pool.Message) {})
	require.Error(t, err)
	require.Nil(t, o)
	requireNotDeregistered(t, sent)
}

// The debug log of an ignored unprotected OSCORE error is written without
// the callbacks mutex: a debug callback may cancel the observation.
func TestUnprotectedErrorDebugLogMayCancelObservation(t *testing.T) {
	cc := &deregisterClient{ctx: context.Background()}
	handler, sent := newDeregisterHandler(cc)
	cc.onWrite = func() {
		resp := pool.NewMessage(context.Background())
		resp.SetCode(codes.Content)
		resp.SetToken(message.Token("observe"))
		resp.SetObserve(2)
		handler.HandleNotification(resp)
	}
	o, err := handler.NewObservation(newObserveRequest(context.Background(), t), func(*pool.Message) {})
	require.NoError(t, err)

	var canceled atomic.Bool
	var cancelErr error
	handler.SetDebug(func(format string, args ...any) {
		if strings.Contains(fmt.Sprintf(format, args...), "unprotected=true") && canceled.CompareAndSwap(false, true) {
			ctx, cancel := context.WithTimeout(context.Background(), time.Second)
			defer cancel()
			cancelErr = o.Cancel(ctx)
		}
	})
	done := make(chan bool, 1)
	go func() {
		resp := pool.NewMessage(oscore.ContextWithUnprotectedProcessingError(context.Background()))
		resp.SetCode(codes.Unauthorized)
		resp.SetToken(message.Token("observe"))
		done <- handler.HandleNotification(resp)
	}()
	select {
	case matched := <-done:
		require.True(t, matched)
	case <-time.After(5 * time.Second):
		require.FailNow(t, "the debug callback deadlocked with the observation")
	}
	require.True(t, canceled.Load(), "the ignored error must be logged for debugging")
	require.NoError(t, cancelErr)
	require.True(t, o.Canceled())
	requireDeregistered(t, sent)
}
