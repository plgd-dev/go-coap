package client

import (
	"context"
	"errors"
	"testing"

	"github.com/plgd-dev/go-coap/v3/internal/requestnotsent"
	"github.com/plgd-dev/go-coap/v3/message"
	"github.com/plgd-dev/go-coap/v3/message/codes"
	"github.com/plgd-dev/go-coap/v3/message/pool"
	"github.com/plgd-dev/go-coap/v3/net/responsewriter"
	coapErrors "github.com/plgd-dev/go-coap/v3/pkg/errors"
	coapSync "github.com/plgd-dev/go-coap/v3/pkg/sync"
	"github.com/stretchr/testify/require"
)

func TestRegisterResponseHandler(t *testing.T) {
	for _, token := range []message.Token{nil, {1, 2, 3}} {
		t.Run(token.String(), func(t *testing.T) {
			type handlerFunc = func(*responsewriter.ResponseWriter[responsewriter.Client], *pool.Message)
			handlers := coapSync.NewMap[string, handlerFunc]()
			var tokenless TokenlessHandler[handlerFunc]
			responses, remove, err := RegisterResponseHandler(token, handlers, &tokenless)
			require.NoError(t, err)
			defer func() {
				require.NoError(t, remove(nil))
			}()

			_, _, err = RegisterResponseHandler(token, handlers, &tokenless)
			require.ErrorIs(t, err, coapErrors.ErrKeyAlreadyExists)

			var handler handlerFunc
			var loaded bool
			if len(token) == 0 {
				handler, loaded = tokenless.Load(false)
			} else {
				handler, loaded = handlers.Load(string(token))
			}
			require.True(t, loaded)
			response := pool.NewMessage(context.Background())
			handler(nil, response)
			require.True(t, response.IsHijacked())
			select {
			case got := <-responses:
				require.Same(t, response, got)
			default:
				t.Fatal("response was not delivered")
			}

			require.NoError(t, remove(nil))
			_, loaded = tokenless.Load(false)
			require.False(t, loaded)
			_, loaded = handlers.Load(string(token))
			require.False(t, loaded)
			_, removeNext, err := RegisterResponseHandler(token, handlers, &tokenless)
			require.NoError(t, err)
			require.NoError(t, removeNext(nil))
		})
	}
}

// A tokenless request of which nothing was sent leaves tokenless requests
// usable; one whose retransmission only was not sent blocks them, as a late
// response to it could be taken for that of the next one.
func TestRegisterResponseHandlerTokenlessNotSent(t *testing.T) {
	type handlerFunc = func(*responsewriter.ResponseWriter[responsewriter.Client], *pool.Message)
	refused := &RequestNotSentError{Err: errors.New("refused")}
	register := func(tokenless *TokenlessHandler[handlerFunc]) (func(error) error, error) {
		_, remove, err := RegisterResponseHandler(nil, coapSync.NewMap[string, handlerFunc](), tokenless)
		return remove, err
	}

	var tokenless TokenlessHandler[handlerFunc]
	remove, err := register(&tokenless)
	require.NoError(t, err)
	require.NotErrorIs(t, remove(refused), ErrTokenlessRequestsBlocked)
	remove, err = register(&tokenless)
	require.NoError(t, err)
	err = remove(&requestnotsent.AfterSendError{Err: refused})
	require.ErrorIs(t, err, refused)
	require.ErrorIs(t, err, ErrTokenlessRequestsBlocked)
	_, err = register(&tokenless)
	require.ErrorIs(t, err, ErrTokenlessRequestsBlocked)
}

type requestHandlerClient struct {
	pool *pool.Pool
}

func (c *requestHandlerClient) AcquireMessage(ctx context.Context) *pool.Message {
	return c.pool.AcquireMessage(ctx)
}

func (c *requestHandlerClient) ReleaseMessage(msg *pool.Message) {
	c.pool.ReleaseMessage(msg)
}

func TestRegisterResponseHandlerTransfersHijackedResponse(t *testing.T) {
	type handlerFunc = func(*responsewriter.ResponseWriter[*requestHandlerClient], *pool.Message)
	handlers := coapSync.NewMap[string, handlerFunc]()
	responses, remove, err := RegisterResponseHandler(
		message.Token{1},
		handlers,
		&TokenlessHandler[handlerFunc]{},
	)
	require.NoError(t, err)

	handler, loaded := handlers.Load(string(message.Token{1}))
	require.True(t, loaded)
	cc := &requestHandlerClient{pool: pool.New(16, 2048)}
	original := cc.AcquireMessage(context.Background())
	original.SetCode(codes.Content)
	original.SetToken(message.Token{1})
	writer := responsewriter.New(cc.AcquireMessage(context.Background()), cc)
	defer cc.ReleaseMessage(writer.Message())

	handler(writer, original)
	transferred := <-responses
	require.Same(t, original, transferred)
	require.True(t, original.IsHijacked())
	require.NoError(t, remove(nil))
	cc.ReleaseMessage(transferred)
}

func TestRegisterResponseHandlerLateResponse(t *testing.T) {
	type handlerFunc = func(*responsewriter.ResponseWriter[responsewriter.Client], *pool.Message)
	handlers := coapSync.NewMap[string, handlerFunc]()
	var tokenless TokenlessHandler[handlerFunc]
	_, finish, err := RegisterResponseHandler(nil, handlers, &tokenless)
	require.NoError(t, err)
	failure := finish(context.DeadlineExceeded)
	require.ErrorIs(t, failure, context.DeadlineExceeded)
	require.ErrorIs(t, failure, ErrTokenlessRequestsBlocked)
	require.Contains(t, failure.Error(), "recreate the connection")

	for _, consume := range []bool{false, true} {
		_, loaded := tokenless.Load(consume)
		require.False(t, loaded, "late responses must not find a handler")
		_, _, err = RegisterResponseHandler(nil, handlers, &tokenless)
		require.ErrorIs(t, err, ErrTokenlessRequestsBlocked)
	}

	token := message.Token{1}
	responses, finishToken, err := RegisterResponseHandler(token, handlers, &tokenless)
	require.NoError(t, err)
	handler, loaded := handlers.Load(string(token))
	require.True(t, loaded)
	response := pool.NewMessage(context.Background())
	handler(nil, response)
	require.Same(t, response, <-responses)
	require.NoError(t, finishToken(nil))

	var reconnected TokenlessHandler[handlerFunc]
	_, finishNew, err := RegisterResponseHandler(nil, handlers, &reconnected)
	require.NoError(t, err)
	require.NoError(t, finishNew(nil))
}

// TestRegisterAcceptingResponseHandlerRestoresHandler: the lookup of a
// response consumes the handler; a response the handler does not accept
// leaves it registered for a later response, until cleanup.
func TestRegisterAcceptingResponseHandlerRestoresHandler(t *testing.T) {
	type handlerFunc = func(*responsewriter.ResponseWriter[responsewriter.Client], *pool.Message)
	for _, token := range []message.Token{nil, {1, 2, 3}} {
		t.Run(token.String(), func(t *testing.T) {
			handlers := coapSync.NewMap[string, handlerFunc]()
			var tokenless TokenlessHandler[handlerFunc]
			respChan, cleanup, err := RegisterAcceptingResponseHandler(token, handlers, &tokenless,
				func(resp *pool.Message) bool { return resp.Code() == codes.Changed })
			require.NoError(t, err)
			// take looks a handler up as the receive path does, consuming it.
			take := func() (handlerFunc, bool) {
				if len(token) == 0 {
					return tokenless.Load(true)
				}
				return handlers.LoadAndDelete(string(token))
			}
			response := func(code codes.Code) *pool.Message {
				resp := pool.NewMessage(context.Background())
				resp.SetCode(code)
				resp.SetToken(token)
				return resp
			}

			handler, ok := take()
			require.True(t, ok)
			handler(nil, response(codes.Content))
			require.Empty(t, respChan)
			handler, ok = take()
			require.True(t, ok, "a response that is not accepted leaves the handler registered")
			handler(nil, response(codes.Changed))
			require.Len(t, respChan, 1)

			_, ok = take()
			require.False(t, ok, "an accepted response consumes the handler")
			require.NoError(t, cleanup(nil))
			// A late response that is not accepted does not register the
			// handler again once its request has ended.
			handler(nil, response(codes.Content))
			_, ok = take()
			require.False(t, ok)
		})
	}
}
