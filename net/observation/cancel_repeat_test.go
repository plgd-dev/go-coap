package observation

import (
	"bytes"
	"context"
	"errors"
	"testing"

	"github.com/plgd-dev/go-coap/v3/internal/requestnotsent"
	"github.com/plgd-dev/go-coap/v3/message"
	"github.com/plgd-dev/go-coap/v3/message/codes"
	"github.com/plgd-dev/go-coap/v3/message/pool"
	"github.com/plgd-dev/go-coap/v3/net/responsewriter"
	pkgErrors "github.com/plgd-dev/go-coap/v3/pkg/errors"
	"github.com/stretchr/testify/require"
)

// deregistrationClient is a client whose connection can be closed. It sends
// no registration.
type deregistrationClient struct {
	ctx context.Context
}

func (c *deregistrationClient) Context() context.Context { return c.ctx }
func (*deregistrationClient) WriteMessage(*pool.Message) error {
	return &requestnotsent.Error{Err: errors.New("not sent")}
}

func (*deregistrationClient) ReleaseMessage(msg *pool.Message) { msg.Reset() }

func (*deregistrationClient) AcquireMessage(ctx context.Context) *pool.Message {
	return pool.NewMessage(ctx)
}

// deregistrationTest sends each deregistration to respond, which the test
// sets before each Cancel, and answers it with code.
type deregistrationTest struct {
	cc          *deregistrationClient
	closeConn   context.CancelFunc
	handler     *Handler[*deregistrationClient]
	observation *Observation[*deregistrationClient]
	token       message.Token
	respond     func(req *pool.Message) error
	code        codes.Code
	sent        []*pool.Message
	callbacks   int
	forwarded   int
}

func newDeregistrationTest(t *testing.T) *deregistrationTest {
	ctx, closeConn := context.WithCancel(context.Background())
	t.Cleanup(closeConn)
	d := &deregistrationTest{
		cc:        &deregistrationClient{ctx: ctx},
		closeConn: closeConn,
		token:     message.Token("observe"),
		code:      codes.Content,
	}
	d.handler = NewHandler(d.cc, func(*responsewriter.ResponseWriter[*deregistrationClient], *pool.Message) {
		d.forwarded++
	}, func(req *pool.Message) (*pool.Message, error) {
		sent := pool.NewMessage(context.Background())
		require.NoError(t, req.Clone(sent))
		d.sent = append(d.sent, sent)
		if err := d.respond(req); err != nil {
			return nil, err
		}
		resp := pool.NewMessage(req.Context())
		resp.SetCode(d.code)
		resp.SetToken(req.Token())
		return resp, nil
	})
	d.observation = newObservation(message.Message{Code: codes.GET, Token: d.token}, d.handler,
		func(*pool.Message) { d.callbacks++ }, make(chan respObservationMessage, 1))
	_, loaded := d.handler.observations.LoadOrStore(string(d.token), d.observation)
	require.False(t, loaded)
	return d
}

func succeed(*pool.Message) error { return nil }

func failWith(err error) func(*pool.Message) error {
	return func(*pool.Message) error { return err }
}

// requireTokenHeld checks, while a deregistration is in flight, that its
// token is held and that the ended observation takes no notification.
func (d *deregistrationTest) requireTokenHeld(t *testing.T) {
	t.Helper()
	require.True(t, d.handler.Observing())
	require.True(t, d.observation.Canceled())
	_, ok := d.handler.GetObservationByToken(d.token)
	require.False(t, ok, "a held token has no active observation")
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	o, err := d.handler.NewObservation(newRegistrationRequest(ctx, d.token), func(*pool.Message) {})
	require.ErrorIs(t, err, pkgErrors.ErrKeyAlreadyExists)
	require.Nil(t, o)

	notification := pool.NewMessage(context.Background())
	notification.SetCode(codes.Content)
	notification.SetToken(d.token)
	notification.SetObserve(2)
	require.False(t, d.handler.HandleNotification(notification))
	forwarded := d.forwarded
	writer := responsewriter.New(pool.NewMessage(context.Background()), d.cc)
	require.False(t, d.handler.HandleNotificationOrNext(writer, notification))
	require.Equal(t, forwarded+1, d.forwarded, "a notification is handled as unmatched")
	require.Zero(t, d.callbacks)
}

// The first Cancel holds the token while it deregisters, as a repeat does: a
// registration with the same token cannot start and then be ended at the
// server by the deregistration, and no notification is delivered.
func TestCancelHoldsTokenWhileDeregistering(t *testing.T) {
	for _, result := range []error{nil, context.DeadlineExceeded} {
		d := newDeregistrationTest(t)
		d.respond = func(*pool.Message) error {
			d.requireTokenHeld(t)
			return result
		}
		require.ErrorIs(t, d.observation.Cancel(context.Background()), result)
		require.Len(t, d.sent, 1)
		require.False(t, d.handler.Observing(), "the token is released after the deregistration")

		d.respond = func(*pool.Message) error {
			d.requireTokenHeld(t)
			return nil
		}
		require.NoError(t, d.observation.Cancel(context.Background()))
		require.False(t, d.handler.Observing())
		if result == nil {
			require.Len(t, d.sent, 1)
		} else {
			require.Len(t, d.sent, 2, "the failed deregistration is repeated")
		}
	}
}

// A failure is marked only after the token is released: a Cancel that runs
// while the token is still held sends nothing, and the failure is still
// repeated by a later call. Were the failure marked before the token is
// released, that Cancel would take it, fail to reserve the token held by the
// failed call, and the failure would be lost.
func TestFailureMarkedAfterTokenRelease(t *testing.T) {
	for _, repeat := range []bool{false, true} {
		d := newDeregistrationTest(t)
		d.respond = failWith(context.DeadlineExceeded)
		sent := 0
		if repeat {
			require.ErrorIs(t, d.observation.Cancel(context.Background()), context.DeadlineExceeded)
			sent++
		}
		hookRan := false
		d.handler.beforeTokenRelease = func() {
			d.handler.beforeTokenRelease = nil
			hookRan = true
			d.requireTokenHeld(t)
			require.NoError(t, d.observation.Cancel(context.Background()), "nothing to deregister while the token is held")
		}
		require.ErrorIs(t, d.observation.Cancel(context.Background()), context.DeadlineExceeded)
		sent++
		require.True(t, hookRan)
		require.Len(t, d.sent, sent, "the Cancel during the release sends nothing")
		require.False(t, d.handler.Observing())

		d.respond = succeed
		require.NoError(t, d.observation.Cancel(context.Background()))
		require.Len(t, d.sent, sent+1, "the failed deregistration must be repeated")
		require.NoError(t, d.observation.Cancel(context.Background()))
		require.Len(t, d.sent, sent+1)
	}
}

// While a repeat is in flight, a Cancel sends nothing, and a failure of the
// repeat is still repeated by a later call.
func TestFailedRepeatStaysRepeatableForConcurrentCancel(t *testing.T) {
	d := newDeregistrationTest(t)
	d.respond = failWith(context.DeadlineExceeded)
	require.ErrorIs(t, d.observation.Cancel(context.Background()), context.DeadlineExceeded)

	entered := make(chan struct{})
	results := make(chan error)
	d.respond = func(*pool.Message) error {
		entered <- struct{}{}
		return <-results
	}
	done := make(chan error, 1)
	go func() { done <- d.observation.Cancel(context.Background()) }()
	<-entered
	require.NoError(t, d.observation.Cancel(context.Background()))
	results <- context.DeadlineExceeded
	require.ErrorIs(t, <-done, context.DeadlineExceeded)
	require.Len(t, d.sent, 2)
	require.False(t, d.handler.Observing())

	d.respond = succeed
	require.NoError(t, d.observation.Cancel(context.Background()))
	require.Len(t, d.sent, 3, "the failed repeat must be repeated")
	require.NoError(t, d.observation.Cancel(context.Background()))
	require.Len(t, d.sent, 3)
}

// When the connection closes during a repeat, the token is released and no
// later Cancel sends anything.
func TestConnectionClosedDuringRepeatReleasesToken(t *testing.T) {
	d := newDeregistrationTest(t)
	d.respond = failWith(context.DeadlineExceeded)
	require.ErrorIs(t, d.observation.Cancel(context.Background()), context.DeadlineExceeded)

	d.respond = func(*pool.Message) error {
		d.requireTokenHeld(t)
		d.closeConn()
		return context.Canceled
	}
	require.ErrorIs(t, d.observation.Cancel(context.Background()), context.Canceled)
	require.False(t, d.handler.Observing())
	_, ok := d.handler.GetObservationByToken(d.token)
	require.False(t, ok)

	d.respond = succeed
	require.NoError(t, d.observation.Cancel(context.Background()))
	require.Len(t, d.sent, 2, "nothing is sent once the connection is closed")
	require.False(t, d.handler.Observing())
}

// An observation forgotten locally is not deregistered by Cancel.
func TestCancelAfterForgetObservationSendsNothing(t *testing.T) {
	d := newDeregistrationTest(t)
	d.respond = succeed
	require.True(t, d.handler.ForgetObservation(d.token))
	require.NoError(t, d.observation.Cancel(context.Background()))
	require.NoError(t, d.observation.Cancel(context.Background()))
	require.Empty(t, d.sent)
	require.False(t, d.observation.cancelFailed.Load())
	require.False(t, d.handler.Observing())
}

// Each Cancel sends the deregistration with its own opts: a repeat does not
// keep the opts of the call that failed.
func TestRepeatedCancelSendsItsOwnOptions(t *testing.T) {
	queries := func(req *pool.Message) [][]byte {
		var values [][]byte
		for _, option := range req.Options() {
			if option.ID == message.URIQuery {
				values = append(values, bytes.Clone(option.Value))
			}
		}
		return values
	}
	d := newDeregistrationTest(t)
	d.respond = failWith(context.DeadlineExceeded)
	require.Error(t, d.observation.Cancel(context.Background(),
		message.Option{ID: message.URIQuery, Value: []byte("first")}))
	require.Error(t, d.observation.Cancel(context.Background(),
		message.Option{ID: message.URIQuery, Value: []byte("second")}))
	d.respond = succeed
	require.NoError(t, d.observation.Cancel(context.Background()))
	require.Len(t, d.sent, 3)
	require.Equal(t, [][]byte{[]byte("first")}, queries(d.sent[0]))
	require.Equal(t, [][]byte{[]byte("second")}, queries(d.sent[1]))
	require.Empty(t, queries(d.sent[2]))
}

// A server that did not process the deregistration still has the client as an
// observer, so the next Cancel repeats it. Any other error response ends the
// observation.
func TestCancelRepeatsRefusedDeregistration(t *testing.T) {
	for code, repeated := range map[codes.Code]bool{
		codes.BadOption:               true,
		codes.RequestEntityIncomplete: true,
		codes.RequestEntityTooLarge:   true,
		codes.TooManyRequests:         true,
		codes.ServiceUnavailable:      true,
		codes.BadRequest:              false,
		codes.NotFound:                false,
		codes.InternalServerError:     false,
	} {
		t.Run(code.String(), func(t *testing.T) {
			d := newDeregistrationTest(t)
			d.respond = succeed
			d.code = code
			require.ErrorContains(t, d.observation.Cancel(context.Background()), "unexpected return code")

			d.code = codes.Content
			want := 1
			if repeated {
				want = 2
			}
			for range 2 {
				require.NoError(t, d.observation.Cancel(context.Background()))
				require.Len(t, d.sent, want)
			}
			require.False(t, d.handler.Observing())
		})
	}
}
