package client

import (
	"bytes"
	"context"
	"errors"
	"io"
	"sync/atomic"
	"testing"
	"time"

	"github.com/plgd-dev/go-coap/v3/message"
	"github.com/plgd-dev/go-coap/v3/message/codes"
	"github.com/plgd-dev/go-coap/v3/message/pool"
	"github.com/plgd-dev/go-coap/v3/net/blockwise"
	"github.com/plgd-dev/go-coap/v3/net/oscore"
	"github.com/plgd-dev/go-coap/v3/net/responsewriter"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// reusedBody is a body whose reads fail once it is reused, and also before if
// err is set.
type reusedBody struct {
	*bytes.Reader
	reused atomic.Bool
	err    error
}

func (b *reusedBody) Read(p []byte) (int, error) {
	if b.reused.Load() {
		return 0, errors.New("read of a reused body")
	}
	if b.err != nil {
		return 0, b.err
	}
	return b.Reader.Read(p)
}

// A handler may set a notification of another exchange and reuse its body in a
// callback of AfterWrite. The callback runs once the request is acknowledged,
// while the confirmable notification may still have to be written.
func TestOSCOREHandlerMessageOfAnotherExchangeWithReusedBody(t *testing.T) {
	errRead := errors.New("cannot read")
	for _, test := range []struct {
		name string
		typ  message.Type
		size int
		err  error
	}{
		{name: "confirmable", typ: message.Confirmable, size: 10},
		{name: "confirmable in blocks", typ: message.Confirmable, size: 3000},
		{name: "type of the request", typ: message.Unset, size: 10},
		{name: "non-confirmable", typ: message.NonConfirmable, size: 10},
		{name: "body cannot be read", typ: message.Confirmable, size: 10, err: errRead},
	} {
		t.Run(test.name, func(t *testing.T) {
			peer, server, _ := newNotSentTestContexts(t)
			processor, err := oscore.NewProcessor(oscore.ProcessorConfig{
				Contexts: []*oscore.Context{server}, PlaintextPolicy: oscore.PlaintextAllowed,
			})
			require.NoError(t, err)
			session := newRecordingSession()
			cfg := DefaultConfig
			cfg.OSCORE = processor
			reported := make(chan error, 16)
			cfg.Errors = func(err error) { reported <- err }
			content := bytes.Repeat([]byte{7}, test.size)
			body := &reusedBody{Reader: bytes.NewReader(content), err: test.err}
			cfg.Handler = func(w *responsewriter.ResponseWriter[*Conn], r *pool.Message) {
				msg := w.Conn().AcquireMessage(context.Background())
				msg.SetCode(codes.Content)
				msg.SetToken(message.Token("t"))
				msg.SetType(test.typ)
				msg.SetObserve(2)
				msg.SetBody(io.ReadSeeker(body))
				w.SetMessage(msg)
				assert.True(t, responsewriter.AfterWrite(r.Context(), func() { body.reused.Store(true) }))
			}
			cc := NewConnWithOpts(session, &cfg, WithBlockWise(func(cc *Conn) *blockwise.BlockWise[*Conn] {
				return blockwise.New(cc, time.Minute, func(error) {}, nil)
			}))
			defer func() { require.NoError(t, cc.Close()) }()
			pending, exchange := notSentTestExchangeOf(t, peer, server, 0)
			cc.oscoreMu.Lock()
			observedToken(cc, pending)
			cc.oscoreMu.Unlock()

			request := cc.AcquireMessage(context.Background())
			request.SetCode(codes.POST)
			request.SetType(message.Confirmable)
			request.SetMessageID(cc.GetMessageID())
			request.SetToken(message.Token("x"))
			drop, err := cc.processIncomingOSCORERequest(request, nil)
			require.NoError(t, err)
			require.False(t, drop)
			cc.ProcessReceivedMessage(request)
			require.True(t, body.reused.Load(), "the request is acknowledged")
			if test.err != nil {
				require.ErrorIs(t, <-reported, errRead)
				return
			}

			var notification *pool.Message
			require.Eventually(t, func() bool {
				session.mu.Lock()
				defer session.mu.Unlock()
				for _, msg := range session.written {
					if msg.HasOption(message.OSCORE) {
						notification = msg
					}
				}
				return notification != nil || len(reported) > 0
			}, 5*time.Second, time.Millisecond)
			require.Empty(t, reported)
			outer, err := udpPoolMessageToOSCOREMessage(notification)
			require.NoError(t, err)
			inner, err := peer.UnprotectResponse(outer, exchange)
			require.NoError(t, err)
			require.Equal(t, content[:min(test.size, 1024)], inner.Payload)
		})
	}
}
