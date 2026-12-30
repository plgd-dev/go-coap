package client

import (
	"bytes"
	"context"
	"fmt"
	"sync"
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

const plaintextTokenSecret = "plaintext request reuses a token"

func newPlaintextTokenConn(t *testing.T) *Conn {
	t.Helper()
	return newPlaintextTokenConnWithErrors(t, func(error) {})
}

func newPlaintextTokenConnWithErrors(t *testing.T, errorsFunc func(error)) *Conn {
	t.Helper()
	return newPlaintextTokenConnWithConfig(t, func(cfg *Config) { cfg.Errors = errorsFunc })
}

func newPlaintextTokenConnWithConfig(t *testing.T, configure func(*Config), opts ...Option) *Conn {
	t.Helper()
	session := newRecordingSession()
	t.Cleanup(func() { _ = session.Close() })
	return newPlaintextTokenConnOnSession(t, session, configure, opts...)
}

// newPlaintextTokenConnOnSession is newPlaintextTokenConnWithConfig that
// writes to session.
func newPlaintextTokenConnOnSession(t *testing.T, session Session, configure func(*Config), opts ...Option) *Conn {
	t.Helper()
	clientContext, err := oscore.NewContext(oscore.ContextConfig{
		UnsafeVolatileSenderSequence: true,
		AcceptReplayStateLoss:        true,
		MasterSecret:                 []byte(plaintextTokenSecret),
		SenderID:                     []byte("client"),
		RecipientID:                  []byte("server"),
	})
	require.NoError(t, err)
	processor, err := oscore.NewProcessor(oscore.ProcessorConfig{
		Contexts:           []*oscore.Context{clientContext},
		PlaintextAllowlist: oscore.IsWellKnownEDHOC,
	})
	require.NoError(t, err)
	cfg := DefaultConfig
	cfg.Errors = func(error) {}
	cfg.BlockwiseEnable = false
	cfg.OSCORE = processor
	configure(&cfg)
	cc := NewConnWithOpts(session, &cfg, opts...)
	t.Cleanup(func() { _ = cc.Close() })
	return cc
}

// sendRequest protects a GET of /resource with token as the connection would
// before sending it and returns the function that marks it sent.
func sendRequest(t *testing.T, cc *Conn, token message.Token) func(bool) {
	t.Helper()
	_, finish := sendWireRequest(t, cc, token)
	return finish
}

// sendWireRequest is sendRequest that also returns the request as sent.
func sendWireRequest(t *testing.T, cc *Conn, token message.Token) (message.Message, func(bool)) {
	t.Helper()
	req := cc.AcquireMessage(context.Background())
	defer cc.ReleaseMessage(req)
	req.SetCode(codes.GET)
	req.SetToken(token)
	require.NoError(t, req.SetPath("/resource"))
	wire, finish, err := cc.protectRequestMessage(req)
	require.NoError(t, err)
	sent, err := udpPoolMessageToOSCOREMessage(wire)
	require.NoError(t, err)
	return sent, finish
}

// protectPlaintextRequest protects a plaintext POST to /.well-known/edhoc
// with token as the connection would before sending it, and marks it sent.
func protectPlaintextRequest(t *testing.T, cc *Conn, token message.Token) error {
	t.Helper()
	req := cc.AcquireMessage(context.Background())
	defer cc.ReleaseMessage(req)
	req.SetCode(codes.POST)
	req.SetToken(token)
	require.NoError(t, req.SetPath("/.well-known/edhoc"))
	wire, finish, err := cc.protectRequestMessage(req)
	if err != nil {
		return err
	}
	require.False(t, wire.HasOption(message.OSCORE))
	finish(true)
	return nil
}

func unprotectedResponse(cc *Conn, code codes.Code, token message.Token) error {
	resp := pool.NewMessage(context.Background())
	resp.SetCode(code)
	resp.SetToken(token)
	return cc.unprotectIncomingResponse(resp)
}

// TestPlaintextRequestSupersedesCompletedExchange: a protected request
// completed by an unprotected 4.01 keeps its exchange, so that a late
// authenticated response can still be matched. A plaintext request that
// reuses its token ends it: the plaintext response is accepted instead of
// being dropped as one that must be protected.
func TestPlaintextRequestSupersedesCompletedExchange(t *testing.T) {
	var (
		mu       sync.Mutex
		reported []error
	)
	cc := newPlaintextTokenConnWithErrors(t, func(err error) {
		mu.Lock()
		defer mu.Unlock()
		reported = append(reported, err)
	})
	token := message.Token{0x51}
	protected, finish := sendWireRequest(t, cc, token)
	finish(true)
	require.NoError(t, unprotectedResponse(cc, codes.Unauthorized, token))
	require.True(t, cc.requiresOSCOREResponse(token))

	require.NoError(t, protectPlaintextRequest(t, cc, token))
	require.False(t, cc.requiresOSCOREResponse(token))
	require.NoError(t, unprotectedResponse(cc, codes.Changed, token))

	// A late authenticated response to the superseded protected request
	// is dropped where the connection receives it, not delivered as the
	// answer to the plaintext one.
	serverContext, err := oscore.NewContext(oscore.ContextConfig{
		UnsafeVolatileSenderSequence: true,
		AcceptReplayStateLoss:        true,
		MasterSecret:                 []byte(plaintextTokenSecret),
		SenderID:                     []byte("server"),
		RecipientID:                  []byte("client"),
	})
	require.NoError(t, err)
	_, serverExchange, err := serverContext.UnprotectRequest(protected)
	require.NoError(t, err)
	late, err := serverContext.ProtectResponse(message.Message{
		Code: codes.Content, Token: token, Payload: []byte("late"),
	}, serverExchange)
	require.NoError(t, err)
	delivered := make(chan struct{}, 1)
	cc.tokenHandlerContainer.Store(string(token), func(*responsewriter.ResponseWriter[*Conn], *pool.Message) {
		delivered <- struct{}{}
	})
	require.NoError(t, cc.Process(nil, marshalWithMID(t, message.NonConfirmable, late.Code, 0x5151, late.Token, late.Options, late.Payload)))
	// Process reports the error before it returns, so the response is
	// already dropped and cannot reach the handler later.
	mu.Lock()
	require.Len(t, reported, 1)
	require.ErrorIs(t, reported[0], oscore.ErrNoSecurityContext)
	mu.Unlock()
	select {
	case <-delivered:
		require.FailNow(t, "the late response reached the handler of the token")
	default:
	}
}

// TestPlaintextRequestRejectedWhileProtectedRequestOutstanding: a plaintext
// request with the token of a protected request that awaits its response is
// not sent, and the protected response is still required.
func TestPlaintextRequestRejectedWhileProtectedRequestOutstanding(t *testing.T) {
	cc := newPlaintextTokenConn(t)
	token := message.Token{0x55}
	sendRequest(t, cc, token)(true)
	require.ErrorIs(t, protectPlaintextRequest(t, cc, token), oscore.ErrTokenInUse)
	require.True(t, cc.requiresOSCOREResponse(token))
	require.ErrorIs(t, unprotectedResponse(cc, codes.Changed, token), oscore.ErrOSCORERequired)
}

// TestPlaintextRequestSupersedesExpiredExchange: the token of a protected
// request whose exchange has expired may be reused.
func TestPlaintextRequestSupersedesExpiredExchange(t *testing.T) {
	cc := newPlaintextTokenConn(t)
	token := message.Token{0x56}
	sendRequest(t, cc, token)(true)
	key := string(token)
	cc.oscoreMu.Lock()
	exchange := cc.oscoreExchanges[key]
	exchange.expires = time.Now().Add(-time.Second)
	cc.oscoreExchanges[key] = exchange
	cc.oscoreMu.Unlock()
	require.NoError(t, protectPlaintextRequest(t, cc, token))
	require.False(t, cc.requiresOSCOREResponse(token))
	require.NoError(t, unprotectedResponse(cc, codes.Changed, token))
}

// TestPlaintextRequestKeepsObservationRegistration: an Observe registration
// that has received no response yet keeps its token, also before the
// observation is registered with the connection.
func TestPlaintextRequestKeepsObservationRegistration(t *testing.T) {
	cc := newPlaintextTokenConn(t)
	token := message.Token{0x54}
	req := cc.AcquireMessage(context.Background())
	defer cc.ReleaseMessage(req)
	req.SetCode(codes.GET)
	req.SetToken(token)
	req.SetObserve(0)
	require.NoError(t, req.SetPath("/resource"))
	_, finish, err := cc.protectRequestMessage(req)
	require.NoError(t, err)
	finish(true)
	require.ErrorIs(t, protectPlaintextRequest(t, cc, token), oscore.ErrTokenInUse)
	require.True(t, cc.requiresOSCOREResponse(token))
}

// TestPlaintextRequestKeepsActiveObservation: an observation that has
// received a protected notification keeps its token, also after an
// unprotected 4.01, which anyone on the path could send (RFC 8613, Appendix
// D.5.3).
func TestPlaintextRequestKeepsActiveObservation(t *testing.T) {
	cc := newPlaintextTokenConn(t)
	token := message.Token{0x53}
	req := cc.AcquireMessage(context.Background())
	defer cc.ReleaseMessage(req)
	req.SetCode(codes.GET)
	req.SetToken(token)
	req.SetObserve(0)
	require.NoError(t, req.SetPath("/resource"))
	wire, finish, err := cc.protectRequestMessage(req)
	require.NoError(t, err)
	registration, err := udpPoolMessageToOSCOREMessage(wire)
	require.NoError(t, err)
	finish(true)

	serverContext, err := oscore.NewContext(oscore.ContextConfig{
		UnsafeVolatileSenderSequence: true,
		AcceptReplayStateLoss:        true,
		MasterSecret:                 []byte(plaintextTokenSecret),
		SenderID:                     []byte("server"),
		RecipientID:                  []byte("client"),
	})
	require.NoError(t, err)
	_, serverExchange, err := serverContext.UnprotectRequest(registration)
	require.NoError(t, err)
	options, _, err := message.Options{}.SetObserve(make([]byte, 4), 1)
	require.NoError(t, err)
	notification, err := serverContext.ProtectResponseWithPartialIV(message.Message{
		Code: codes.Content, Token: token, Options: options, Payload: []byte("state"),
	}, serverExchange)
	require.NoError(t, err)
	cc.tokenHandlerContainer.Store(string(token), func(*responsewriter.ResponseWriter[*Conn], *pool.Message) {})
	require.NoError(t, cc.Process(nil, marshalWithMID(t, message.NonConfirmable, notification.Code, 0x5353,
		notification.Token, notification.Options, notification.Payload)))
	cc.oscoreMu.Lock()
	exchange := cc.oscoreExchanges[string(token)]
	cc.oscoreMu.Unlock()
	require.True(t, exchange.observe)
	require.True(t, exchange.expires.IsZero(), "the notification did not make the observation active")

	require.NoError(t, unprotectedResponse(cc, codes.Unauthorized, token))
	require.ErrorIs(t, protectPlaintextRequest(t, cc, token), oscore.ErrTokenInUse)
	require.True(t, cc.requiresOSCOREResponse(token))
}

// TestPlaintextRequestKeepsPendingExchange: a protected request with the
// token that is still being sent keeps its token, even after an unprotected
// 4.01.
func TestPlaintextRequestKeepsPendingExchange(t *testing.T) {
	cc := newPlaintextTokenConn(t)
	token := message.Token{0x52}
	finish := sendRequest(t, cc, token)
	require.NoError(t, unprotectedResponse(cc, codes.Unauthorized, token))
	require.ErrorIs(t, protectPlaintextRequest(t, cc, token), oscore.ErrTokenInUse)
	require.True(t, cc.requiresOSCOREResponse(token))
	finish(true)
}

// TestPlaintextRequestAfterConcurrentResponses: an unprotected 4.01 and the
// protected response to the same request, handled concurrently, both end
// the request, so its token may then be reused for a plaintext request.
func TestPlaintextRequestAfterConcurrentResponses(t *testing.T) {
	for i := range 20 {
		// Each connection starts its sender sequence again, so each gets a
		// peer of its own.
		serverContext, err := oscore.NewContext(oscore.ContextConfig{
			UnsafeVolatileSenderSequence: true,
			AcceptReplayStateLoss:        true,
			MasterSecret:                 []byte(plaintextTokenSecret),
			SenderID:                     []byte("server"),
			RecipientID:                  []byte("client"),
		})
		require.NoError(t, err)
		cc := newPlaintextTokenConn(t)
		token := message.Token{0x57, byte(i)}
		protected, finish := sendWireRequest(t, cc, token)
		finish(true)
		_, serverExchange, err := serverContext.UnprotectRequest(protected)
		require.NoError(t, err)
		response, err := serverContext.ProtectResponse(message.Message{
			Code: codes.Content, Token: token, Payload: []byte("state"),
		}, serverExchange)
		require.NoError(t, err)
		wire := marshalWithMID(t, message.NonConfirmable, response.Code, int32(0x5700+i), response.Token, response.Options, response.Payload)
		cc.tokenHandlerContainer.Store(string(token), func(*responsewriter.ResponseWriter[*Conn], *pool.Message) {})
		var wg sync.WaitGroup
		errs := make(chan error, 2)
		wg.Add(2)
		go func() {
			defer wg.Done()
			errs <- unprotectedResponse(cc, codes.Unauthorized, token)
		}()
		go func() {
			defer wg.Done()
			errs <- cc.Process(nil, wire)
		}()
		wg.Wait()
		close(errs)
		for err := range errs {
			require.NoError(t, err)
		}
		require.NoError(t, protectPlaintextRequest(t, cc, token))
		require.False(t, cc.requiresOSCOREResponse(token))
	}
}

// TestPlaintextRequestRejectedWhileConsumerWaits: the requirement of a
// protected request outlives its expired exchange while a consumer of the
// response still waits, and keeps the token until the consumer is done.
func TestPlaintextRequestRejectedWhileConsumerWaits(t *testing.T) {
	cc := newPlaintextTokenConn(t)
	token := message.Token{0x58}
	sendRequest(t, cc, token)(true)
	cc.tokenHandlerContainer.Store(string(token), func(*responsewriter.ResponseWriter[*Conn], *pool.Message) {})
	key := string(token)
	cc.oscoreMu.Lock()
	exchange := cc.oscoreExchanges[key]
	exchange.expires = time.Now().Add(-time.Second)
	cc.oscoreExchanges[key] = exchange
	cc.oscoreMu.Unlock()
	// Before the expired exchange is removed, as after.
	require.ErrorIs(t, protectPlaintextRequest(t, cc, token), oscore.ErrTokenInUse)
	cc.CheckExpirations(time.Now())
	cc.oscoreMu.Lock()
	_, hasExchange := cc.oscoreExchanges[key]
	cc.oscoreMu.Unlock()
	require.False(t, hasExchange)
	require.ErrorIs(t, protectPlaintextRequest(t, cc, token), oscore.ErrTokenInUse)
	require.True(t, cc.requiresOSCOREResponse(token))

	cc.tokenHandlerContainer.Delete(key)
	require.NoError(t, protectPlaintextRequest(t, cc, token))
	require.False(t, cc.requiresOSCOREResponse(token))
}

// TestPlaintextDoNotRejectedByOwnHandler: Do registers the response handler
// of its token before it protects the request, so that handler is not taken
// for a consumer of an earlier protected request that still waits, before
// or after the expired exchange of that request is removed.
func TestPlaintextDoNotRejectedByOwnHandler(t *testing.T) {
	for _, test := range []struct {
		name      string
		removed   bool
		blockwise bool
	}{
		{name: "expired exchange"},
		{name: "removed exchange", removed: true},
		{name: "expired exchange with block-wise", blockwise: true},
		{name: "removed exchange with block-wise", removed: true, blockwise: true},
	} {
		removed := test.removed
		t.Run(test.name, func(t *testing.T) {
			var opts []Option
			if test.blockwise {
				opts = append(opts, WithBlockWise(func(cc *Conn) *blockwise.BlockWise[*Conn] {
					return blockwise.New(cc, time.Minute, func(error) {}, func(token message.Token) (*pool.Message, bool) {
						return cc.GetObservationRequest(token)
					})
				}))
			}
			cc := newPlaintextTokenConnWithConfig(t, func(cfg *Config) {
				cfg.BlockwiseEnable = test.blockwise
			}, opts...)
			require.Equal(t, test.blockwise, cc.blockWise != nil)
			token := message.Token{0x59}
			key := string(token)
			sendRequest(t, cc, token)(true)
			cc.tokenHandlerContainer.Store(key, func(*responsewriter.ResponseWriter[*Conn], *pool.Message) {})
			cc.oscoreMu.Lock()
			exchange := cc.oscoreExchanges[key]
			exchange.expires = time.Now().Add(-time.Second)
			cc.oscoreExchanges[key] = exchange
			cc.oscoreMu.Unlock()
			if removed {
				cc.CheckExpirations(time.Now())
			}
			// The earlier consumer is done; the requirement is left until
			// the next expiration pass.
			cc.tokenHandlerContainer.Delete(key)
			require.True(t, cc.oscoreRequiredResponses.HasToken(key))

			ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
			defer cancel()
			req := cc.AcquireMessage(ctx)
			defer cc.ReleaseMessage(req)
			req.SetCode(codes.POST)
			req.SetToken(token)
			require.NoError(t, req.SetPath("/.well-known/edhoc"))
			_, err := cc.Do(req)
			require.ErrorIs(t, err, context.DeadlineExceeded)
			require.NotErrorIs(t, err, oscore.ErrTokenInUse)
			require.False(t, cc.hasOwnResponseHandler(req), "Do left its mark on the request")
		})
	}
}

// TestPlaintextDoBlock1NotRejectedByOwnHandler: the blocks of a plaintext
// request that Do uploads in blocks are sent with the token of an earlier
// protected request that is over. Only the first block is the message Do
// sends; the receive path sends the others once their 2.31 Continue arrives,
// while the response handler of Do waits for the token. None of them is
// rejected for that handler.
func TestPlaintextDoBlock1NotRejectedByOwnHandler(t *testing.T) {
	var (
		mu       sync.Mutex
		reported []error
	)
	session := newGatedSession()
	t.Cleanup(func() { _ = session.Close() })
	cc := newPlaintextTokenConnOnSession(t, session, func(cfg *Config) {
		cfg.BlockwiseEnable = true
		cfg.BlockwiseSZX = blockwise.SZX16
		cfg.Errors = func(err error) {
			mu.Lock()
			defer mu.Unlock()
			reported = append(reported, err)
		}
	}, WithBlockWise(func(cc *Conn) *blockwise.BlockWise[*Conn] {
		return blockwise.New(cc, time.Minute, func(error) {}, func(token message.Token) (*pool.Message, bool) {
			return cc.GetObservationRequest(token)
		})
	}))
	h := &exchangeHarness{cc: cc, session: session}
	token := message.Token{0x5a}
	key := string(token)
	sendRequest(t, cc, token)(true)
	cc.tokenHandlerContainer.Store(key, func(*responsewriter.ResponseWriter[*Conn], *pool.Message) {})
	cc.oscoreMu.Lock()
	exchange := cc.oscoreExchanges[key]
	exchange.expires = time.Now().Add(-time.Second)
	cc.oscoreExchanges[key] = exchange
	cc.oscoreMu.Unlock()
	cc.tokenHandlerContainer.Delete(key)
	require.True(t, cc.oscoreRequiredResponses.HasToken(key))

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	type result struct {
		code codes.Code
		err  error
	}
	done := make(chan result, 1)
	go func() {
		req := cc.AcquireMessage(ctx)
		defer cc.ReleaseMessage(req)
		req.SetCode(codes.POST)
		req.SetToken(token)
		req.SetContentFormat(message.AppOctets)
		req.SetBody(bytes.NewReader(make([]byte, 48)))
		if err := req.SetPath("/.well-known/edhoc"); err != nil {
			done <- result{err: err}
			return
		}
		resp, err := cc.Do(req)
		if err != nil {
			done <- result{err: err}
			return
		}
		defer cc.ReleaseMessage(resp)
		done <- result{code: resp.Code()}
	}()
	for num := int64(0); num < 3; num++ {
		block := receiveWrite(t, h)
		require.False(t, block.HasOption(message.OSCORE))
		require.Equal(t, token, block.Token())
		value, err := block.GetOptionUint32(message.Block1)
		require.NoError(t, err)
		_, got, more, err := blockwise.DecodeBlockOption(value)
		require.NoError(t, err)
		require.Equal(t, num, got)
		require.Equal(t, num < 2, more)
		if more {
			h.injectAck(t, block, codes.Continue, num, true)
			continue
		}
		h.injectAck(t, block, codes.Changed, num, false)
	}
	res := <-done
	require.NoError(t, res.err)
	require.Equal(t, codes.Changed, res.code)
	mu.Lock()
	defer mu.Unlock()
	for _, err := range reported {
		require.NotErrorIs(t, err, oscore.ErrTokenInUse)
	}
}

// TestPlaintextRequestRejectedWhileAnsweredConsumerWaits: an unprotected
// 4.01 accepted for a protected request answers it only once its consumer
// takes it. While the response handler of the token is still registered, as
// when a RequestMonitor dropped the 4.01, the token stays in use.
func TestPlaintextRequestRejectedWhileAnsweredConsumerWaits(t *testing.T) {
	cc := newPlaintextTokenConn(t)
	token := message.Token{0x5b}
	key := string(token)
	sendRequest(t, cc, token)(true)
	cc.tokenHandlerContainer.Store(key, func(*responsewriter.ResponseWriter[*Conn], *pool.Message) {})
	require.NoError(t, unprotectedResponse(cc, codes.Unauthorized, token))
	require.ErrorIs(t, protectPlaintextRequest(t, cc, token), oscore.ErrTokenInUse)
	require.True(t, cc.requiresOSCOREResponse(token))

	cc.tokenHandlerContainer.Delete(key)
	require.NoError(t, protectPlaintextRequest(t, cc, token))
	require.False(t, cc.requiresOSCOREResponse(token))
}

// TestPlaintextRequestAfterRefusedObservation: an Observe registration made
// with Observe and refused with an unprotected 4.01, which anyone on the path
// could send, is deregistered with a protected request with its token. A
// plaintext request may reuse the token only once that deregistration is
// over.
func TestPlaintextRequestAfterRefusedObservation(t *testing.T) {
	session := newGatedSession()
	t.Cleanup(func() { _ = session.Close() })
	cc := newPlaintextTokenConnOnSession(t, session, func(*Config) {})
	h := &exchangeHarness{cc: cc, session: session}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	done := make(chan error, 1)
	go func() {
		obs, err := cc.Observe(ctx, "/resource", func(*pool.Message) {})
		if err == nil {
			_ = obs.Cancel(ctx)
		}
		done <- err
	}()
	registration := receiveWrite(t, h)
	require.True(t, registration.HasOption(message.OSCORE))
	token := registration.Token()
	require.NoError(t, cc.Process(nil, marshalWithMID(t, message.Acknowledgement, codes.Unauthorized,
		registration.MessageID(), token, nil, nil)))
	select {
	case err := <-done:
		require.Error(t, err)
	case <-ctx.Done():
		require.FailNow(t, "Observe did not return after the 4.01")
	}
	deregistration := receiveWrite(t, h)
	require.True(t, deregistration.HasOption(message.OSCORE))
	require.Equal(t, token, deregistration.Token())
	require.ErrorIs(t, protectPlaintextRequest(t, cc, token), oscore.ErrTokenInUse)

	require.NoError(t, cc.Process(nil, marshalWithMID(t, message.Acknowledgement, codes.Unauthorized,
		deregistration.MessageID(), token, nil, nil)))
	require.Eventually(t, func() bool {
		return protectPlaintextRequest(t, cc, token) == nil
	}, 5*time.Second, 10*time.Millisecond)
	require.False(t, cc.requiresOSCOREResponse(token))
}

// TestPlaintextRequestRejectedWhileMonitorDroppedError: a RequestMonitor runs
// after a response is unprotected, so it can drop an accepted unprotected
// 4.01, sent as a separate response, to a protected request that Do still
// waits for. The token of that request stays in use until Do returns.
func TestPlaintextRequestRejectedWhileMonitorDroppedError(t *testing.T) {
	session := newGatedSession()
	t.Cleanup(func() { _ = session.Close() })
	cc := newPlaintextTokenConnOnSession(t, session, func(*Config) {},
		WithRequestMonitor(func(_ *Conn, msg *pool.Message) (bool, error) {
			return msg.Code() == codes.Unauthorized, nil
		}))
	h := &exchangeHarness{cc: cc, session: session}
	token := message.Token{0x5c}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() {
		req := cc.AcquireMessage(ctx)
		defer cc.ReleaseMessage(req)
		req.SetCode(codes.GET)
		req.SetToken(token)
		if err := req.SetPath("/resource"); err != nil {
			done <- err
			return
		}
		resp, err := cc.Do(req)
		if resp != nil {
			cc.ReleaseMessage(resp)
		}
		done <- err
	}()
	request := receiveWrite(t, h)
	require.True(t, request.HasOption(message.OSCORE))
	// A separate response: the empty ACK ends the retransmission of the
	// request, then the 4.01 comes as a Confirmable message of its own.
	require.NoError(t, cc.Process(nil, marshalWithMID(t, message.Acknowledgement, codes.Empty,
		request.MessageID(), nil, nil, nil)))
	require.Eventually(t, func() bool {
		cc.oscoreMu.Lock()
		defer cc.oscoreMu.Unlock()
		for record := cc.oscoreExchanges[string(token)].record; record != nil; record = record.previous {
			if record.state == udpOSCOREExchangePending {
				return false
			}
		}
		return true
	}, 5*time.Second, time.Millisecond, "the request was not recorded as sent")
	require.NoError(t, cc.Process(nil, marshalWithMID(t, message.Confirmable, codes.Unauthorized,
		0x5c5c, token, nil, nil)))
	cc.oscoreMu.Lock()
	exchange := cc.oscoreExchanges[string(token)]
	cc.oscoreMu.Unlock()
	require.True(t, exchange.errorAnswered)
	select {
	case err := <-done:
		require.FailNow(t, "Do returned after the dropped 4.01", "%v", err)
	default:
	}
	require.ErrorIs(t, protectPlaintextRequest(t, cc, token), oscore.ErrTokenInUse)
	require.True(t, cc.requiresOSCOREResponse(token))

	cancel()
	require.ErrorIs(t, <-done, context.Canceled)
	require.NoError(t, protectPlaintextRequest(t, cc, token))
}

// TestPlaintextRequestNotSentRestoresExchange: a plaintext request that
// reuses the token of a protected request answered with an unprotected 4.01,
// and is then not sent, leaves the state of that request as it was: a late
// authenticated response to it is still delivered, and an unprotected one is
// still refused.
func TestPlaintextRequestNotSentRestoresExchange(t *testing.T) {
	var (
		mu       sync.Mutex
		reported []error
	)
	cc := newPlaintextTokenConnWithErrors(t, func(err error) {
		mu.Lock()
		defer mu.Unlock()
		reported = append(reported, err)
	})
	token := message.Token{0x5d}
	protected, finish := sendWireRequest(t, cc, token)
	finish(true)
	require.NoError(t, unprotectedResponse(cc, codes.Unauthorized, token))

	req := cc.AcquireMessage(context.Background())
	defer cc.ReleaseMessage(req)
	req.SetCode(codes.POST)
	req.SetToken(token)
	require.NoError(t, req.SetPath("/.well-known/edhoc"))
	wire, finishPlaintext, err := cc.protectRequestMessage(req)
	require.NoError(t, err)
	require.False(t, wire.HasOption(message.OSCORE))
	require.False(t, cc.requiresOSCOREResponse(token))
	finishPlaintext(false)
	require.True(t, cc.requiresOSCOREResponse(token))
	require.ErrorIs(t, unprotectedResponse(cc, codes.Changed, token), oscore.ErrOSCORERequired)

	serverContext, err := oscore.NewContext(oscore.ContextConfig{
		UnsafeVolatileSenderSequence: true,
		AcceptReplayStateLoss:        true,
		MasterSecret:                 []byte(plaintextTokenSecret),
		SenderID:                     []byte("server"),
		RecipientID:                  []byte("client"),
	})
	require.NoError(t, err)
	_, serverExchange, err := serverContext.UnprotectRequest(protected)
	require.NoError(t, err)
	late, err := serverContext.ProtectResponse(message.Message{
		Code: codes.Content, Token: token, Payload: []byte("late"),
	}, serverExchange)
	require.NoError(t, err)
	delivered := make(chan struct{}, 1)
	cc.tokenHandlerContainer.Store(string(token), func(*responsewriter.ResponseWriter[*Conn], *pool.Message) {
		delivered <- struct{}{}
	})
	require.NoError(t, cc.Process(nil, marshalWithMID(t, message.NonConfirmable, late.Code, 0x5d5d, late.Token, late.Options, late.Payload)))
	select {
	case <-delivered:
	case <-time.After(5 * time.Second):
		mu.Lock()
		defer mu.Unlock()
		require.FailNow(t, "the late response was not delivered", "%v", reported)
	}
}

// TestPlaintextRequestNotSentKeepsNewerState: the state of the earlier
// request is not restored over state that a later request with the token
// added in the meantime.
func TestPlaintextRequestNotSentKeepsNewerState(t *testing.T) {
	cc := newPlaintextTokenConn(t)
	token := message.Token{0x5e}
	sendRequest(t, cc, token)(true)
	require.NoError(t, unprotectedResponse(cc, codes.Unauthorized, token))

	req := cc.AcquireMessage(context.Background())
	defer cc.ReleaseMessage(req)
	req.SetCode(codes.POST)
	req.SetToken(token)
	require.NoError(t, req.SetPath("/.well-known/edhoc"))
	_, finishPlaintext, err := cc.protectRequestMessage(req)
	require.NoError(t, err)
	_, finishNewer := sendWireRequest(t, cc, token)
	finishNewer(true)
	cc.oscoreMu.Lock()
	newer := cc.oscoreExchanges[string(token)]
	cc.oscoreMu.Unlock()
	require.False(t, newer.errorAnswered)

	finishPlaintext(false)
	cc.oscoreMu.Lock()
	current := cc.oscoreExchanges[string(token)]
	cc.oscoreMu.Unlock()
	require.Equal(t, newer.exchange, current.exchange)
	require.False(t, current.errorAnswered)
}

// Two plaintext requests with the same token drop the OSCORE state of the
// token together: it is restored once both have finished, in either order,
// if neither was sent. If one was, its response must not be required to be
// protected, so nothing is restored.
func TestPlaintextRequestsWithSameTokenRestoreOnlyIfNoneSent(t *testing.T) {
	for _, test := range []struct {
		newerFirst, olderSent, newerSent bool
	}{
		{newerFirst: false, olderSent: false, newerSent: true},
		{newerFirst: true, olderSent: false, newerSent: true},
		{newerFirst: false, olderSent: true, newerSent: false},
		{newerFirst: true, olderSent: true, newerSent: false},
		{newerFirst: false, olderSent: false, newerSent: false},
		{newerFirst: true, olderSent: false, newerSent: false},
	} {
		t.Run(fmt.Sprintf("newer first %v older sent %v newer sent %v", test.newerFirst, test.olderSent, test.newerSent), func(t *testing.T) {
			cc := newPlaintextTokenConn(t)
			token := message.Token{0x5f}
			sendRequest(t, cc, token)(true)
			require.NoError(t, unprotectedResponse(cc, codes.Unauthorized, token))
			cc.oscoreMu.Lock()
			original := cc.oscoreExchanges[string(token)]
			cc.oscoreMu.Unlock()

			plaintextRequest := func() func(bool) {
				req := cc.AcquireMessage(context.Background())
				t.Cleanup(func() { cc.ReleaseMessage(req) })
				req.SetCode(codes.POST)
				req.SetToken(token)
				require.NoError(t, req.SetPath("/.well-known/edhoc"))
				_, finish, err := cc.protectRequestMessage(req)
				require.NoError(t, err)
				return finish
			}
			finishOlder := plaintextRequest()
			finishNewer := plaintextRequest()
			if test.newerFirst {
				finishNewer(test.newerSent)
				finishOlder(test.olderSent)
			} else {
				finishOlder(test.olderSent)
				finishNewer(test.newerSent)
			}
			cc.oscoreMu.Lock()
			defer cc.oscoreMu.Unlock()
			current, hasExchange := cc.oscoreExchanges[string(token)]
			restored := !test.olderSent && !test.newerSent
			require.Equal(t, restored, hasExchange)
			require.Equal(t, restored, cc.oscoreRequiredResponses.HasToken(string(token)))
			if restored {
				require.Equal(t, original.exchange, current.exchange)
			}
			require.Empty(t, cc.oscorePlaintextSupersedes)
		})
	}
}

// A plaintext request that is not sent restores nothing once a protected
// request with the same token has installed its state since, even when that
// request has completed and its state is gone.
func TestPlaintextRequestNotSentAfterCompletedProtectedRequest(t *testing.T) {
	cc := newPlaintextTokenConn(t)
	token := message.Token{0x60}
	sendRequest(t, cc, token)(true)
	require.NoError(t, unprotectedResponse(cc, codes.Unauthorized, token))

	req := cc.AcquireMessage(context.Background())
	defer cc.ReleaseMessage(req)
	req.SetCode(codes.POST)
	req.SetToken(token)
	require.NoError(t, req.SetPath("/.well-known/edhoc"))
	_, finishPlaintext, err := cc.protectRequestMessage(req)
	require.NoError(t, err)

	sendRequest(t, cc, token)(true)
	// The protected request completes and its state is dropped.
	cc.oscoreMu.Lock()
	delete(cc.oscoreExchanges, string(token))
	cc.oscoreRequiredResponses.RemoveToken(string(token))
	cc.oscoreMu.Unlock()

	finishPlaintext(false)
	cc.oscoreMu.Lock()
	defer cc.oscoreMu.Unlock()
	_, hasExchange := cc.oscoreExchanges[string(token)]
	require.False(t, hasExchange, "the state the protected request replaced was restored")
	require.False(t, cc.oscoreRequiredResponses.HasToken(string(token)))
	require.Empty(t, cc.oscorePlaintextSupersedes)
}

// TestPlaintextRequestSupersedesAnsweredRegistration: a registration that got
// its final response is kept only for the response to its Observe
// cancellation, so the token is free once that has expired, unless a consumer
// of that response still waits. The Do of the cancellation returning frees it
// too.
func TestPlaintextRequestSupersedesAnsweredRegistration(t *testing.T) {
	for _, tt := range []struct {
		name     string
		notified bool
		waiting  bool
	}{
		{name: "ended registration"},
		{name: "observation that got a notification", notified: true},
		{name: "consumer of the cancellation response waits", notified: true, waiting: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			cc := newPlaintextTokenConn(t)
			token := message.Token{0x77}
			key := oscore.ExchangeTrackerKey(token)
			_, finish := protectEDHOCTestRequest(context.Background(), t, cc, token, 0)
			finish(true)
			if tt.notified {
				current, ok := cc.oscoreExchangeForResponse(key)
				require.True(t, ok)
				require.NoError(t, cc.updateOSCOREExchangeResponse(key, current, false, true, nil))
				require.True(t, cc.oscoreExchanges[key].expires.IsZero())
			}
			_, finish = protectEDHOCTestRequest(context.Background(), t, cc, token, 1)
			finish(true)
			current, ok := cc.oscoreExchangeForResponse(key)
			require.True(t, ok)
			require.NoError(t, cc.updateOSCOREExchangeResponse(key, current, false, false, nil))
			require.ErrorIs(t, protectPlaintextRequest(t, cc, token), oscore.ErrTokenInUse)

			cc.oscoreMu.Lock()
			current = cc.oscoreExchanges[key]
			require.True(t, current.answered)
			require.Equal(t, tt.notified, current.expires.IsZero())
			current.cancelExpires = time.Now().Add(-time.Second)
			cc.oscoreExchanges[key] = current
			require.True(t, cc.oscoreRequiredResponses.HasToken(key))
			cc.oscoreMu.Unlock()
			if tt.waiting {
				cc.tokenHandlerContainer.Store(key, func(*responsewriter.ResponseWriter[*Conn], *pool.Message) {})
				require.ErrorIs(t, protectPlaintextRequest(t, cc, token), oscore.ErrTokenInUse)
				cc.tokenHandlerContainer.Delete(key)
			}
			require.NoError(t, protectPlaintextRequest(t, cc, token))
		})
	}
}

// TestPlaintextRequestAfterCancelOfAnsweredRegistration: the response to an
// Observe cancellation keeps the token of an answered registration only while
// the Do that sent the cancellation waits for it.
func TestPlaintextRequestAfterCancelOfAnsweredRegistration(t *testing.T) {
	cc := newPlaintextTokenConn(t)
	token := message.Token{0x79}
	key := oscore.ExchangeTrackerKey(token)
	_, finish := protectEDHOCTestRequest(context.Background(), t, cc, token, 0)
	finish(true)
	cc.tokenHandlerContainer.Store(key, func(*responsewriter.ResponseWriter[*Conn], *pool.Message) {})
	do := &doMarkContext{Context: context.Background(), mark: &udpDoMark{}}
	_, finish = protectEDHOCTestRequest(do, t, cc, token, 1)
	finish(true)
	current, ok := cc.oscoreExchangeForResponse(key)
	require.True(t, ok)
	require.NoError(t, cc.updateOSCOREExchangeResponse(key, current, false, false, nil))
	require.True(t, cc.oscoreExchanges[key].pendingCancellation(time.Now()))
	// An unprotected error may have ended the requirement before the Do.
	cc.oscoreRequiredResponses.RemoveToken(key)
	require.ErrorIs(t, protectPlaintextRequest(t, cc, token), oscore.ErrTokenInUse)
	cc.tokenHandlerContainer.Delete(key)
	require.NoError(t, protectPlaintextRequest(t, cc, token))
}

// TestUnsentOSCORECancellationIsNotRestored: an Observe cancellation that was
// not sent is dropped from the entry of the continuation that kept it, and from
// the one that a later failed continuation restores.
func TestUnsentOSCORECancellationIsNotRestored(t *testing.T) {
	cc := newPlaintextTokenConn(t)
	token := message.Token{0x78}
	key := oscore.ExchangeTrackerKey(token)
	exchanges := make([]oscore.Exchange, 3)
	var securityContext *oscore.Context
	for i := range exchanges {
		var err error
		_, securityContext, exchanges[i], err = cc.oscoreProcessor.ProtectRequestWithContext(message.Message{Code: codes.GET, Token: token})
		require.NoError(t, err)
	}
	cancellation := exchanges[0]
	expires := time.Now().Add(time.Hour)
	record := func(exchange oscore.Exchange, previous *udpOSCOREExchangeRecord, state udpOSCOREExchangeState) *udpOSCOREExchangeRecord {
		r := &udpOSCOREExchangeRecord{requestExchange: exchange, previous: previous, state: state}
		r.exchange = udpOSCOREExchange{
			context: securityContext, exchange: exchange, record: r, expires: expires,
			cancelContext: securityContext, cancelExchange: cancellation, cancelExpires: expires,
		}
		return r
	}
	first := record(exchanges[1], nil, udpOSCOREExchangeSent)
	second := record(exchanges[2], first, udpOSCOREExchangePending)
	cc.oscoreExchanges[key] = second.exchange

	cc.finishOSCOREExchange(key, &udpOSCOREExchangeRecord{requestExchange: cancellation}, false)
	require.Equal(t, exchanges[2], cc.oscoreExchanges[key].exchange)
	require.Equal(t, oscore.Exchange{}, cc.oscoreExchanges[key].cancelExchange)
	cc.finishOSCOREExchange(key, second, false)
	require.Equal(t, exchanges[1], cc.oscoreExchanges[key].exchange)
	require.Equal(t, oscore.Exchange{}, cc.oscoreExchanges[key].cancelExchange, "the unsent cancellation came back")
}
