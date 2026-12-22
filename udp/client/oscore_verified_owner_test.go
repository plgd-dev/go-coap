package client

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/plgd-dev/go-coap/v3/message"
	"github.com/plgd-dev/go-coap/v3/message/codes"
	"github.com/plgd-dev/go-coap/v3/message/pool"
	"github.com/plgd-dev/go-coap/v3/net/oscore"
	"github.com/stretchr/testify/require"
)

// blockingWriteSession is a recordingSession whose writes wait until release
// is closed, after they report on entered.
type blockingWriteSession struct {
	*recordingSession
	entered chan struct{}
	release chan struct{}
}

func (s *blockingWriteSession) WriteMessage(req *pool.Message) error {
	select {
	case s.entered <- struct{}{}:
	default:
	}
	<-s.release
	return s.recordingSession.WriteMessage(req)
}

// TestDoIgnoresVerifiedResponseToEarlierRequest: the handler of a token is
// looked up after a protected response was verified for an earlier request
// with the token, which can end in between, so the handler found may be that
// of a later request with the token. That request, plaintext or protected
// with another exchange, does not take the verified response, which also
// does not take the place of its own response that follows it before Do
// reads either, nor does it use up the handler of Do on the receive path.
func TestDoIgnoresVerifiedResponseToEarlierRequest(t *testing.T) {
	for _, test := range []struct {
		name      string
		path      string
		protected bool
		tokenless bool
	}{
		{name: "plaintext request", path: "/.well-known/edhoc"},
		{name: "protected request", path: "/resource", protected: true},
		{name: "protected request without a token", path: "/resource", protected: true, tokenless: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			session := &blockingWriteSession{
				recordingSession: newRecordingSession(),
				entered:          make(chan struct{}, 1),
				release:          make(chan struct{}),
			}
			t.Cleanup(func() { _ = session.Close() })
			// A failing run does not leave Do waiting in its write.
			var releaseOnce sync.Once
			releaseWrite := func() { releaseOnce.Do(func() { close(session.release) }) }
			t.Cleanup(releaseWrite)
			cc := newPlaintextTokenConnOnSession(t, session, func(*Config) {})
			token := message.Token{0x5a}
			if test.tokenless {
				token = nil
			}
			// dispatch delivers a response as the receive path does, which
			// consumes the handler it finds.
			dispatch := func(resp *pool.Message) bool {
				if test.tokenless {
					return cc.handleTokenlessResponse(nil, resp)
				}
				return cc.handleTokenResponse(nil, resp)
			}

			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			req := cc.AcquireMessage(ctx)
			req.SetCode(codes.POST)
			req.SetType(message.NonConfirmable)
			req.SetToken(token)
			require.NoError(t, req.SetPath(test.path))
			type result struct {
				code codes.Code
				err  error
			}
			done := make(chan result, 1)
			finished := make(chan struct{})
			go func() {
				defer close(finished)
				resp, err := cc.Do(req)
				if err != nil {
					done <- result{err: err}
					return
				}
				done <- result{code: resp.Code()}
				cc.ReleaseMessage(resp)
			}()
			// req is released once Do has returned, also after a failing
			// require (the deferred cancel ends Do first).
			t.Cleanup(func() {
				releaseWrite()
				<-finished
				cc.ReleaseMessage(req)
			})

			// Do waits in its write, so both responses below reach its
			// handler before it reads any.
			select {
			case <-session.entered:
			case <-ctx.Done():
				require.FailNow(t, "Do did not write its request")
			}
			var own oscore.Exchange
			if test.protected {
				owner, ok := cc.responseOwner(token)
				require.True(t, ok)
				owner.mu.Lock()
				exchanges := append([]oscore.Exchange(nil), owner.exchanges...)
				owner.mu.Unlock()
				require.Len(t, exchanges, 1)
				own = exchanges[0]
			}

			// The verified response to an earlier request with the token.
			earlier := cc.AcquireMessage(context.WithValue(context.Background(), oscoreVerifiedExchangeContextKey{}, oscore.Exchange{}))
			earlier.SetCode(codes.Content)
			earlier.SetToken(token)
			// The receive path leaves it to the paths for a response no Do
			// matched, such as an observation with the token, before the
			// lookup that would consume the handler of Do.
			require.True(t, cc.dropsResponseToEarlierRequest(earlier))
			require.False(t, dispatch(earlier))

			response := context.Background()
			if test.protected {
				response = context.WithValue(response, oscoreVerifiedExchangeContextKey{}, own)
			}
			resp := cc.AcquireMessage(response)
			resp.SetCode(codes.Changed)
			resp.SetToken(token)
			require.False(t, cc.dropsResponseToEarlierRequest(resp))
			require.True(t, dispatch(resp), "the handler of Do is still registered for its own response")
			releaseWrite()

			got := <-done
			require.NoError(t, got.err)
			require.Equal(t, codes.Changed, got.code, "Do did not return its own response")
			// No handler took the earlier response.
			cc.ReleaseMessage(earlier)
		})
	}
}

// TestAnswersOwnRequestBeforeSend: the response handler of Do is bound to
// its record from before the handler is registered, so a verified response
// answers none of its requests until one of them was protected with the
// exchange it was verified for, and none once Do has ended, even when the
// handler runs after that or a later Do holds the token.
func TestAnswersOwnRequestBeforeSend(t *testing.T) {
	cc := newPlaintextTokenConn(t)
	token := message.Token{0x5b}
	answers := func(owner *udpOSCOREResponseOwner, ctx context.Context) bool {
		resp := cc.AcquireMessage(ctx)
		defer cc.ReleaseMessage(resp)
		resp.SetToken(token)
		return cc.answersOwnRequest(owner, resp)
	}
	verified := func(exchange oscore.Exchange) context.Context {
		return context.WithValue(context.Background(), oscoreVerifiedExchangeContextKey{}, exchange)
	}
	earlier := oscore.Exchange{}
	own := protectedExchange(t)

	req := cc.AcquireMessage(context.Background())
	defer cc.ReleaseMessage(req)
	req.SetToken(token)
	owner := newResponseOwner(req)
	require.False(t, answers(owner, verified(earlier)), "the handler is registered, Do has not marked it yet")
	require.True(t, answers(owner, context.Background()), "a response without the mark is not checked")
	unmark := cc.markOwnResponseHandler(req, owner)
	require.False(t, answers(owner, verified(earlier)), "Do has sent no request yet")
	cc.recordOwnRequestProtection(req, &oscore.Context{}, own)
	require.True(t, answers(owner, verified(own)))
	require.False(t, answers(owner, verified(earlier)))
	// A plaintext request with the token, which another caller may write
	// once the exchange of Do is answered, does not drop Do's own response.
	cc.recordOwnRequestProtection(req, nil, oscore.Exchange{})
	require.True(t, answers(owner, verified(own)), "after a plaintext request with the token")
	unmark()
	require.False(t, answers(owner, verified(own)), "Do has ended")

	// A later Do with the token does not change what the earlier handler
	// accepts.
	later := newResponseOwner(req)
	unmarkLater := cc.markOwnResponseHandler(req, later)
	cc.recordOwnRequestProtection(req, &oscore.Context{}, own)
	require.True(t, answers(later, verified(own)))
	require.False(t, answers(owner, verified(own)))
	unmarkLater()

	// Only the requests of the Do are recorded: another request with the
	// token, such as one written with WriteMessage while the Do waits, is
	// not, but a block sent from a copy of the Do's request, and one that
	// continues a response verified for the Do's exchange, as the receive
	// path sends them, are.
	doReq := cc.AcquireMessage(context.Background())
	defer cc.ReleaseMessage(doReq)
	doReq.SetToken(token)
	markDoRequest(doReq)
	doOwner := newResponseOwner(doReq)
	unmarkDo := cc.markOwnResponseHandler(doReq, doOwner)
	cc.recordOwnRequestProtection(doReq, &oscore.Context{}, own)
	foreign := protectedExchange(t)
	other := cc.AcquireMessage(context.Background())
	defer cc.ReleaseMessage(other)
	other.SetToken(token)
	cc.recordOwnRequestProtection(other, &oscore.Context{}, foreign)
	require.False(t, answers(doOwner, verified(foreign)), "another request with the token")
	otherDo := protectedExchange(t)
	markDoRequest(other)
	cc.recordOwnRequestProtection(other, &oscore.Context{}, otherDo)
	require.False(t, answers(doOwner, verified(otherDo)), "a request with the mark of another Do")
	block1 := protectedExchange(t)
	block := cc.AcquireMessage(doReq.Context())
	defer cc.ReleaseMessage(block)
	block.SetToken(token)
	cc.recordOwnRequestProtection(block, &oscore.Context{}, block1)
	require.True(t, answers(doOwner, verified(block1)), "a block sent from a copy of the Do's request")
	next := protectedExchange(t)
	continuation := cc.AcquireMessage(verified(own))
	defer cc.ReleaseMessage(continuation)
	continuation.SetToken(token)
	cc.recordOwnRequestProtection(continuation, &oscore.Context{}, next)
	require.True(t, answers(doOwner, verified(next)), "a block that continues the Do's response")
	unmarkDo()

	// A request without a token has its record too.
	tokenless := cc.AcquireMessage(context.Background())
	defer cc.ReleaseMessage(tokenless)
	tokenlessOwner := newResponseOwner(tokenless)
	unmarkTokenless := cc.markOwnResponseHandler(tokenless, tokenlessOwner)
	cc.recordOwnRequestProtection(tokenless, &oscore.Context{}, own)
	require.True(t, answers(tokenlessOwner, verified(own)), "a protected request without a token")
	unmarkTokenless()

	// The exchange of a wire request is taken only from Outer Blockwise.
	derived := cc.AcquireMessage(withProtectedExchange(context.Background(), earlier))
	defer cc.ReleaseMessage(derived)
	require.False(t, answers(newResponseOwner(derived), verified(earlier)), "a request that Outer Blockwise did not protect")
	wire := cc.AcquireMessage(context.WithValue(withProtectedExchange(context.Background(), earlier), oscoreOuterBlockwiseContextKey{}, true))
	defer cc.ReleaseMessage(wire)
	require.True(t, answers(newResponseOwner(wire), verified(earlier)), "the exchange the request was protected with before Do")
}

// protectedExchange returns the exchange of a request protected with a new
// security context.
func protectedExchange(t *testing.T) oscore.Exchange {
	t.Helper()
	securityContext, err := oscore.NewContext(oscore.ContextConfig{
		UnsafeVolatileSenderSequence: true,
		AcceptReplayStateLoss:        true,
		MasterSecret:                 []byte{1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11, 12, 13, 14, 15, 16},
		SenderID:                     []byte{0x01},
		RecipientID:                  []byte{0x02},
	})
	require.NoError(t, err)
	processor, err := oscore.NewProcessor(oscore.ProcessorConfig{Contexts: []*oscore.Context{securityContext}})
	require.NoError(t, err)
	_, _, exchange, err := processor.ProtectRequestWithContext(message.Message{Code: codes.POST, Token: message.Token{0x5b}})
	require.NoError(t, err)
	require.NotEqual(t, oscore.Exchange{}, exchange)
	return exchange
}

// TestMarkDoRequestReplacesEarlierMark: a request used by several Do calls
// carries only the mark of the last one, without a context layer for each.
func TestMarkDoRequestReplacesEarlierMark(t *testing.T) {
	cc := newPlaintextTokenConn(t)
	req := cc.AcquireMessage(context.Background())
	defer cc.ReleaseMessage(req)
	markDoRequest(req)
	first := doMarkOf(req)
	markDoRequest(req)
	second := doMarkOf(req)
	require.NotNil(t, first)
	require.NotSame(t, first, second)
	marked, ok := req.Context().(*doMarkContext)
	require.True(t, ok)
	_, nested := marked.Context.(*doMarkContext)
	require.False(t, nested)
}
