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
	"github.com/plgd-dev/go-coap/v3/udp/coder"
	"github.com/stretchr/testify/require"
)

// An unprotected OSCORE error to a protected registration completes its
// exchange, so a plaintext request may use the token again. The deregistration
// that follows is protected all the same, also when the PlaintextAllowlist
// accepts it.
func TestOSCOREDeregistrationAfterUnprotectedErrorIsProtected(t *testing.T) {
	p := newUDPOSCOREObservePeer(t, func(cfg *Config) {
		clientContext, err := oscore.NewContext(oscore.ContextConfig{
			UnsafeVolatileSenderSequence: true,
			AcceptReplayStateLoss:        true,
			MasterSecret:                 []byte("UDP OSCORE observation owner"),
			SenderID:                     []byte("client"),
			RecipientID:                  []byte("server"),
		})
		require.NoError(t, err)
		cfg.OSCORE, err = oscore.NewProcessor(oscore.ProcessorConfig{
			Contexts: []*oscore.Context{clientContext},
			PlaintextAllowlist: func(request message.Message) bool {
				observe, errO := request.Options.Observe()
				return errO != nil || observe != 0
			},
		})
		require.NoError(t, err)
	})
	failed := make(chan error, 1)
	go func() {
		_, err := p.cc.Observe(context.Background(), "/owned", func(*pool.Message) {})
		failed <- err
	}()
	_, _ = p.request(t)
	response := pool.NewMessage(context.Background())
	response.SetType(message.NonConfirmable)
	response.SetMessageID(0x4001)
	response.SetCode(codes.Unauthorized)
	response.SetToken(p.token)
	datagram, err := response.MarshalWithEncoder(coder.DefaultCoder)
	require.NoError(t, err)
	require.NoError(t, p.cc.Process(nil, datagram))
	select {
	case err = <-failed:
		require.ErrorContains(t, err, "unexpected return code")
	case <-time.After(time.Second):
		require.FailNow(t, "the registration did not fail")
	}
	// The peer accepts only a protected request.
	deregistration, _ := p.request(t)
	observe, err := deregistration.Options.Observe()
	require.NoError(t, err)
	require.Equal(t, uint32(1), observe)
}

// deregisterOverQBlock2 sends a deregistration of the observation of p, which
// was registered over Q-Block2 too, and returns a function that passes cc the
// payload num of a response in 2 Q-Block2 payloads, and the deregistration,
// which has the mark of a Do.
func (p *udpOSCOREObservePeer) deregisterOverQBlock2(t *testing.T) (func(num int64) error, *pool.Message) {
	t.Helper()
	registration, ok := p.exchange(t)
	require.True(t, ok)
	registration.qBlock2 = true
	p.cc.oscoreExchanges[string(p.token)] = registration
	registration.record.exchange = registration
	deregistration := pool.NewMessage(context.Background())
	deregistration.SetCode(codes.GET)
	deregistration.SetToken(p.token)
	deregistration.SetObserve(1)
	deregistration.SetOptionUint32(message.QBlock2, 8)
	markDoRequest(deregistration)
	wire, finish, err := p.cc.protectRequestMessage(deregistration)
	require.NoError(t, err)
	protected, err := udpPoolMessageToOSCOREMessage(wire)
	require.NoError(t, err)
	_, exchange, err := p.server.UnprotectRequest(protected)
	require.NoError(t, err)
	finish(true)
	return func(num int64) error {
		option, err := blockwise.EncodeQBlockOption(blockwise.SZX16, num, num == 0)
		require.NoError(t, err)
		options, _, err := message.Options(nil).SetUint32(make([]byte, 4), message.QBlock2, option)
		require.NoError(t, err)
		protected, err := p.server.ProtectResponseWithPartialIV(message.Message{
			Code: codes.Content, Token: p.token, Options: options, Payload: make([]byte, 16),
		}, exchange)
		require.NoError(t, err)
		response := pool.NewMessage(context.Background())
		response.SetMessage(protected)
		return p.cc.unprotectIncomingResponse(response)
	}, deregistration
}

// The payloads of a Q-Block2 response to a deregistration are all protected for
// its exchange and arrive in any order: the exchange is kept until the whole
// body was received.
func TestOSCOREDeregistrationQBlock2ResponseKeepsExchange(t *testing.T) {
	for _, order := range [][]int64{{0, 1}, {1, 0}} {
		p := newUDPOSCOREObservePeer(t)
		p.observe(t)
		receive, deregistration := p.deregisterOverQBlock2(t)
		p.cc.releaseAnsweredOSCORECancellation(deregistration)
		_, ok := p.exchange(t)
		require.True(t, ok, "the deregistration has no response yet")
		for _, num := range order {
			require.NoError(t, receive(num), "payload %d of the order %v", num, order)
		}
		_, ok = p.exchange(t)
		require.True(t, ok)
		p.cc.releaseAnsweredOSCORECancellation(deregistration)
		_, ok = p.exchange(t)
		require.False(t, ok)
		require.NotContains(t, p.cc.oscoreRequiredResponses, string(p.token))
	}
}

// The end of the Do of a deregistration leaves the exchange of a later one with
// the token alone, also when that one is already answered in part.
func TestOSCOREEndOfDeregistrationKeepsLaterOne(t *testing.T) {
	p := newUDPOSCOREObservePeer(t)
	p.observe(t)
	receive, first := p.deregisterOverQBlock2(t)
	require.NoError(t, receive(0))
	require.NoError(t, receive(1))
	receive, second := p.deregisterOverQBlock2(t)
	p.cc.releaseAnsweredOSCORECancellation(second)
	p.cc.releaseAnsweredOSCORECancellation(first)
	require.NoError(t, receive(0))
	p.cc.releaseAnsweredOSCORECancellation(first)
	require.NoError(t, receive(1))
	p.cc.releaseAnsweredOSCORECancellation(second)
	_, ok := p.exchange(t)
	require.False(t, ok)
}

// expireAt lets the OSCORE state of p expire as at deadline, and returns
// whether the exchange with its token is left.
func (p *udpOSCOREObservePeer) expireAt(t *testing.T, deadline time.Time) bool {
	t.Helper()
	p.cc.expireOSCORERequests(deadline)
	_, ok := p.exchange(t)
	return ok
}

// A deregistration that the application sends itself ends no Do that releases
// its exchange. Once it is answered, the exchange is kept until it expires, and
// no longer, also when a notification sent before arrives late and the
// observation is still active locally.
func TestOSCOREAnsweredDeregistrationExpires(t *testing.T) {
	p := newUDPOSCOREObservePeer(t)
	obs := p.observe(t)
	receive, _ := p.deregisterOverQBlock2(t)
	exchange, ok := p.exchange(t)
	require.True(t, ok)
	require.True(t, exchange.expires.IsZero(), "the notification made the exchange last")
	require.NoError(t, receive(1))
	p.respond(t, p.registration, codes.Content, true)
	exchange, ok = p.exchange(t)
	require.True(t, ok)
	require.Equal(t, exchange.cancelExpires, exchange.expires)
	require.True(t, p.expireAt(t, exchange.expires.Add(-time.Second)))
	require.NoError(t, receive(0))
	require.False(t, p.expireAt(t, exchange.expires))
	require.False(t, obs.Canceled())
}

// The receive path removes the expired exchange as well.
func TestOSCOREAnsweredDeregistrationExpiresOnReceive(t *testing.T) {
	p := newUDPOSCOREObservePeer(t)
	obs := p.observe(t)
	receive, _ := p.deregisterOverQBlock2(t)
	require.NoError(t, receive(1))
	exchange, ok := p.exchange(t)
	require.True(t, ok)
	exchange.expires = time.Now().Add(-time.Second)
	exchange.cancelExpires = exchange.expires
	p.cc.oscoreExchanges[string(p.token)] = exchange
	require.False(t, p.cc.hasOSCOREExchange(p.token))
	require.ErrorIs(t, receive(0), oscore.ErrNoSecurityContext)
	_, ok = p.exchange(t)
	require.False(t, ok)
	require.False(t, obs.Canceled())
}

// A deregistration repeated after one that was answered in part gets the whole
// lifetime for its response, but the exchange is not kept longer for the
// observation, which had already ended at the peer.
func TestOSCORERepeatedDeregistrationExpires(t *testing.T) {
	p := newUDPOSCOREObservePeer(t)
	p.observe(t)
	receive, _ := p.deregisterOverQBlock2(t)
	require.NoError(t, receive(1))
	first, ok := p.exchange(t)
	require.True(t, ok)
	_, _ = p.deregisterOverQBlock2(t)
	repeated, ok := p.exchange(t)
	require.True(t, ok)
	require.True(t, repeated.expires.After(first.expires))
	require.True(t, p.expireAt(t, first.expires))
	require.False(t, p.expireAt(t, repeated.expires))
}

// An unanswered deregistration leaves the exchange of the active observation.
func TestOSCOREUnansweredDeregistrationKeepsRegistration(t *testing.T) {
	p := newUDPOSCOREObservePeer(t)
	p.observe(t)
	_, _ = p.deregisterOverQBlock2(t)
	require.True(t, p.expireAt(t, time.Now().Add(ExchangeLifetime+time.Second)))
	p.respond(t, p.registration, codes.Content, true)
	_, ok := p.exchange(t)
	require.True(t, ok)
}

// The end of a Do whose deregistration got no protected response, such as one
// answered with an unprotected error after its exchange expired, leaves the
// exchange of the active observation.
func TestOSCOREEndOfExpiredDeregistrationKeepsRegistration(t *testing.T) {
	p := newUDPOSCOREObservePeer(t)
	p.observe(t)
	_, deregistration := p.deregisterOverQBlock2(t)
	require.True(t, p.expireAt(t, time.Now().Add(ExchangeLifetime+time.Second)))
	exchange, _ := p.exchange(t)
	require.Nil(t, exchange.cancelDo)
	p.cc.releaseAnsweredOSCORECancellation(deregistration)
	_, ok := p.exchange(t)
	require.True(t, ok)

	// The mark alone does not make it answered.
	exchange.cancelDo = doMarkOf(deregistration)
	p.cc.oscoreExchanges[string(p.token)] = exchange
	p.cc.releaseAnsweredOSCORECancellation(deregistration)
	_, ok = p.exchange(t)
	require.True(t, ok)
}

// An entry whose registration and cancellation have both expired is removed.
func TestOSCOREExpiredDeregistrationIsRemoved(t *testing.T) {
	p := newUDPOSCOREObservePeer(t)
	obs := p.observe(t)
	receive, _ := p.deregisterOverQBlock2(t)
	require.NoError(t, receive(1))
	p.cc.observationHandler.ForgetObservation(p.token)
	require.True(t, obs.Canceled())
	p.requireOSCOREStateExpires(t)
}

// A 2.31 with the token of an observation of the peer acknowledges a block of
// a request that reuses the token: it is not protected as a notification.
func TestOSCOREContinueIsNoNotification(t *testing.T) {
	p := newUDPOSCOREObservePeer(t)
	p.observe(t)
	binding := udpOSCORERequestContext{context: p.server, exchange: p.registration}
	key := string(p.token)
	p.cc.oscoreObservations[key] = binding
	newContinue := func(ctx context.Context, block message.OptionID) *pool.Message {
		response := pool.NewMessage(ctx)
		response.SetCode(codes.Continue)
		response.SetToken(p.token)
		response.SetOptionUint32(block, 8)
		return response
	}

	protect := func(response *pool.Message) {
		_, err := p.cc.protectObservationResponse(response)
		require.NoError(t, err)
	}

	// The reply to a block has the context of a response of the handler.
	response := newContinue(context.WithValue(context.Background(), handlerResponseContextKey{}, true), message.Block1)
	protect(response)
	require.Equal(t, codes.Continue, response.Code())
	require.False(t, response.HasOption(message.OSCORE))
	require.Contains(t, p.cc.oscoreObservations, key)

	response = newContinue(context.WithValue(context.Background(), udpOSCORERequestContextKey{}, binding), message.QBlock1)
	protect(response)
	require.True(t, response.HasOption(message.OSCORE), "Q-Block1 is an inner option")

	// A 2.31 with a payload, or one that acknowledges no block, is not such
	// an acknowledgement.
	response = newContinue(context.Background(), message.Block1)
	response.SetBody(bytes.NewReader([]byte("state")))
	protect(response)
	require.True(t, response.HasOption(message.OSCORE), "a 2.31 with a payload")

	p.cc.oscoreObservations[key] = binding
	response = pool.NewMessage(context.Background())
	response.SetCode(codes.Continue)
	response.SetToken(p.token)
	protect(response)
	require.True(t, response.HasOption(message.OSCORE), "a 2.31 without Block1")
}
