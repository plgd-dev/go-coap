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
// reads either.
func TestDoIgnoresVerifiedResponseToEarlierRequest(t *testing.T) {
	for _, test := range []struct {
		name      string
		path      string
		protected bool
	}{
		{name: "plaintext request", path: "/.well-known/edhoc"},
		{name: "protected request", path: "/resource", protected: true},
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

			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			req := cc.AcquireMessage(ctx)
			defer cc.ReleaseMessage(req)
			req.SetCode(codes.POST)
			req.SetType(message.NonConfirmable)
			req.SetToken(token)
			require.NoError(t, req.SetPath(test.path))
			type result struct {
				code codes.Code
				err  error
			}
			done := make(chan result, 1)
			go func() {
				resp, err := cc.Do(req)
				if err != nil {
					done <- result{err: err}
					return
				}
				done <- result{code: resp.Code()}
				cc.ReleaseMessage(resp)
			}()

			// Do waits in its write, so both responses below reach its
			// handler before it reads any.
			select {
			case <-session.entered:
			case <-ctx.Done():
				require.FailNow(t, "Do did not write its request")
			}
			handler, ok := cc.tokenHandlerContainer.Load(string(token))
			require.True(t, ok)
			var own oscore.Exchange
			if test.protected {
				owner, ok := cc.responseOwner(token)
				require.True(t, ok)
				owner.mu.Lock()
				require.Len(t, owner.exchanges, 1)
				own = owner.exchanges[0]
				owner.mu.Unlock()
			}

			// The verified response to an earlier request with the token.
			earlier := cc.AcquireMessage(context.WithValue(context.Background(), oscoreVerifiedExchangeContextKey{}, oscore.Exchange{}))
			earlier.SetCode(codes.Content)
			earlier.SetToken(token)
			handler(nil, earlier)

			response := context.Background()
			if test.protected {
				response = context.WithValue(response, oscoreVerifiedExchangeContextKey{}, own)
			}
			resp := cc.AcquireMessage(response)
			resp.SetCode(codes.Changed)
			resp.SetToken(token)
			handler(nil, resp)
			releaseWrite()

			got := <-done
			require.NoError(t, got.err)
			require.Equal(t, codes.Changed, got.code, "Do did not return its own response")
		})
	}
}

// TestAnswersOwnRequestBeforeSend: once Do holds the response handler of a
// token, a verified response answers none of its requests until one of them
// was protected with the exchange it was verified for: the response handler
// is registered before the request is protected, and a verified response to
// an earlier request with the token can arrive in between.
func TestAnswersOwnRequestBeforeSend(t *testing.T) {
	cc := newPlaintextTokenConn(t)
	token := message.Token{0x5b}
	verified := func(exchange oscore.Exchange) bool {
		resp := cc.AcquireMessage(context.WithValue(context.Background(), oscoreVerifiedExchangeContextKey{}, exchange))
		defer cc.ReleaseMessage(resp)
		resp.SetToken(token)
		return cc.answersOwnRequest(token, resp)
	}
	earlier := oscore.Exchange{}

	require.True(t, verified(earlier), "without a Do on the token the response is not checked")

	req := cc.AcquireMessage(context.Background())
	defer cc.ReleaseMessage(req)
	req.SetToken(token)
	unmark := cc.markOwnResponseHandler(req)
	require.False(t, verified(earlier), "Do has sent no request yet")

	// The exchange of a wire request is taken only from Outer Blockwise.
	derived := cc.AcquireMessage(withProtectedExchange(context.Background(), earlier))
	defer cc.ReleaseMessage(derived)
	derived.SetToken(token)
	unmark()
	unmarkDerived := cc.markOwnResponseHandler(derived)
	require.False(t, verified(earlier), "a request that Outer Blockwise did not protect")
	unmarkDerived()

	// Outer Blockwise protects the request before Do registers its handler.
	wire := cc.AcquireMessage(context.WithValue(withProtectedExchange(context.Background(), earlier), oscoreOuterBlockwiseContextKey{}, true))
	defer cc.ReleaseMessage(wire)
	wire.SetToken(token)
	unmarkWire := cc.markOwnResponseHandler(wire)
	require.True(t, verified(earlier), "the exchange the request was protected with before Do")
	unmarkWire()
}
