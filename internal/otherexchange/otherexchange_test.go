package otherexchange

import (
	"context"
	"testing"

	"github.com/plgd-dev/go-coap/v3/internal/responseadmission"
	"github.com/plgd-dev/go-coap/v3/message"
	"github.com/plgd-dev/go-coap/v3/message/codes"
	"github.com/plgd-dev/go-coap/v3/message/pool"
	"github.com/plgd-dev/go-coap/v3/net"
	"github.com/plgd-dev/go-coap/v3/net/oscore"
	"github.com/plgd-dev/go-coap/v3/net/responsewriter"
	"github.com/stretchr/testify/require"
)

type testClient struct {
	ctx      context.Context
	released []*pool.Message
}

func (c *testClient) Context() context.Context { return c.ctx }

func (c *testClient) AcquireMessage(ctx context.Context) *pool.Message { return pool.NewMessage(ctx) }

func (c *testClient) ReleaseMessage(msg *pool.Message) { c.released = append(c.released, msg) }

type ctxKey string

func TestTake(t *testing.T) {
	const own, first, other = "request", "first", "other"
	for _, test := range []struct {
		name string
		// firstPayload is the token of the response the handler is given.
		firstPayload string
		code         codes.Code
		token        string
		noMessage    bool
		unmodified   bool
		// protected tells that the request is, and emptyProtected that a
		// protected exchange has the empty token.
		protected      bool
		emptyProtected bool
		taken          bool
	}{
		{name: "another token", firstPayload: own, code: codes.Content, token: other, taken: true},
		{name: "another token, protected", firstPayload: own, code: codes.Content, token: other, protected: true, taken: true},
		{name: "no token", firstPayload: own, code: codes.Content},
		{name: "no token, protected", firstPayload: own, code: codes.Content, protected: true, emptyProtected: true},
		{name: "no token, that of a protected exchange", firstPayload: own, code: codes.Content, emptyProtected: true, taken: true},
		{name: "token of the request", firstPayload: first, code: codes.Content, token: own},
		{name: "token of the response", firstPayload: first, code: codes.Content, token: first},
		{name: "a request", firstPayload: own, code: codes.GET, token: other},
		{name: "no response", firstPayload: own, code: codes.Empty, token: other},
		{name: "not to be sent", firstPayload: own, code: codes.Content, token: other, unmodified: true},
		{name: "nothing set", firstPayload: own, noMessage: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			ctx, cancel := context.WithCancelCause(context.WithValue(context.Background(), ctxKey("conn"), 1))
			defer cancel(nil)
			cc := &testClient{ctx: ctx}
			request := pool.NewMessage(ctx)
			request.SetToken(message.Token(own))
			initial := pool.NewMessage(ctx)
			initial.SetToken(message.Token(test.firstPayload))
			initial.SetModified(false)
			w := responsewriter.New(initial, cc)
			exchange := Of(w, request, test.protected)
			set := initial
			if !test.noMessage {
				msgCtx, cancelMsg := context.WithCancel(context.WithValue(context.Background(), ctxKey("msg"), 2))
				set = pool.NewMessage(msgCtx)
				set.SetCode(test.code)
				set.SetToken(message.Token(test.token))
				set.SetControlMessage(&net.ControlMessage{IfIndex: 1})
				set.SetModified(!test.unmodified)
				w.SetMessage(set)
				cancelMsg()
			}

			taken := Take(cc, w, exchange, func() bool { return test.emptyProtected })
			require.NotContains(t, cc.released, set)
			if !test.taken {
				require.Nil(t, taken)
				require.Same(t, set, w.Message())
				return
			}
			require.Same(t, set, taken)
			require.Equal(t, test.protected, responseadmission.RequiresProtection(taken.Context()))
			require.NoError(t, Check(taken))
			taken.SetOptionBytes(message.OSCORE, nil)
			if test.protected {
				require.ErrorIs(t, Check(taken), oscore.ErrOSCORERequired)
			} else {
				require.NoError(t, Check(taken))
			}
			require.Nil(t, taken.ControlMessage(), "it may come from another connection")
			require.Equal(t, 1, taken.Context().Value(ctxKey("conn")))
			require.Equal(t, 2, taken.Context().Value(ctxKey("msg")))
			require.NoError(t, taken.Context().Err())
			cancel(net.ErrConnectionIsClosed)
			require.ErrorIs(t, taken.Context().Err(), context.Canceled)
			require.ErrorIs(t, context.Cause(taken.Context()), net.ErrConnectionIsClosed)
			require.False(t, w.Message().IsModified())
			require.Equal(t, message.Token(test.firstPayload), w.Message().Token())
		})
	}
}
