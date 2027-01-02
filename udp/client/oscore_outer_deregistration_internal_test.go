package client

import (
	"bytes"
	"context"
	"testing"
	"time"

	"github.com/plgd-dev/go-coap/v3/message"
	"github.com/plgd-dev/go-coap/v3/message/codes"
	"github.com/plgd-dev/go-coap/v3/message/pool"
	"github.com/plgd-dev/go-coap/v3/net/blockwise"
	"github.com/plgd-dev/go-coap/v3/net/oscore"
	"github.com/plgd-dev/go-coap/v3/net/responsewriter"
	"github.com/stretchr/testify/require"
)

// With Outer Block-wise, the connection tells block-wise how the handler
// answered a deregistration: the later blocks of a notification can be
// retrieved only if it was refused.
func TestOSCOREOuterBlockwiseReportsAnswerToDeregistration(t *testing.T) {
	token := message.Token("t")
	for _, test := range []struct {
		answer codes.Code
		want   codes.Code
	}{
		{answer: codes.ServiceUnavailable, want: codes.Content},
		{answer: codes.Content, want: codes.RequestEntityIncomplete},
	} {
		t.Run(test.answer.String(), func(t *testing.T) {
			peer, server, processor := newNotSentTestContexts(t)
			session := newRecordingSession()
			defer session.Close()
			cfg := DefaultConfig
			cfg.Errors = func(error) {}
			cfg.OSCORE = processor
			cfg.OSCOREOuterBlockwise = true
			cc := NewConnWithOpts(session, &cfg, WithBlockWise(func(cc *Conn) *blockwise.BlockWise[*Conn] {
				return blockwise.New(cc, time.Minute, cfg.Errors, nil)
			}))
			defer cc.Close()
			ctx := oscore.ContextWithRequestInfo(context.Background(), server.RequestInfo())
			body := func() *bytes.Reader { return bytes.NewReader(make([]byte, 3000)) }
			fetch := func(token message.Token, set func(*pool.Message)) codes.Code {
				request := cc.AcquireMessage(ctx)
				defer cc.ReleaseMessage(request)
				request.SetCode(codes.FETCH)
				request.SetToken(token)
				set(request)
				w := responsewriter.New(cc.AcquireMessage(ctx), cc)
				defer func() { cc.ReleaseMessage(w.Message()) }()
				cc.blockWise.Handle(w, request, blockwise.SZX1024, 64*1024, cc.peerEndpoint(), func(w *responsewriter.ResponseWriter[*Conn], _ *pool.Message) {
					require.NoError(t, w.SetResponse(codes.Content, message.AppOctets, body()))
					w.Message().SetToken(token)
					w.Message().SetObserve(1)
				})
				return w.Message().Code()
			}
			require.Equal(t, codes.Content, fetch(token, func(r *pool.Message) { r.SetObserve(0) }))

			protected, _, err := peer.ProtectRequest(message.Message{
				Code: codes.FETCH, Token: token, Options: message.Options{{ID: message.Observe, Value: []byte{1}}},
			})
			require.NoError(t, err)
			deregistration := pool.NewMessage(context.Background())
			deregistration.SetMessage(protected)
			w := responsewriter.New(cc.AcquireMessage(context.Background()), cc)
			defer func() { cc.ReleaseMessage(w.Message()) }()
			cc.outerBlockwiseRequestHandler(deregistration, func(w *responsewriter.ResponseWriter[*Conn], _ *pool.Message) {
				require.NoError(t, w.SetResponse(test.answer, message.TextPlain, nil))
			})(w, deregistration)
			require.True(t, w.Message().HasOption(message.OSCORE))

			notification := cc.AcquireMessage(ctx)
			defer cc.ReleaseMessage(notification)
			notification.SetCode(codes.Content)
			notification.SetToken(token)
			notification.SetObserve(2)
			notification.SetBody(body())
			require.NoError(t, cc.blockWise.WriteMessage(notification, blockwise.SZX1024, 64*1024, cc.peerEndpoint(), func(*pool.Message) error { return nil }))
			require.Equal(t, test.want, fetch(message.Token("next"), func(r *pool.Message) {
				block, errB := blockwise.EncodeBlockOption(blockwise.SZX1024, 1, false)
				require.NoError(t, errB)
				r.SetOptionUint32(message.Block2, block)
			}))
		})
	}
}
