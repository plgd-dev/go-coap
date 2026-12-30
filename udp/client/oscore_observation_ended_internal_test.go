package client

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/plgd-dev/go-coap/v3/internal/observationidentity"
	"github.com/plgd-dev/go-coap/v3/internal/protectedtokens"
	"github.com/plgd-dev/go-coap/v3/message"
	"github.com/plgd-dev/go-coap/v3/net/oscore"
	"github.com/stretchr/testify/require"
)

// receivePendingForTest records request, a protected request with token "t", as
// the connection does, and that the application got it.
func receivePendingForTest(t *testing.T, cc *Conn, request udpPendingOSCOREResponse) {
	t.Helper()
	request.binding.handled = &observationidentity.Handled{}
	request.binding.handled.Set(request.binding.arrival)
	_, protected, dispatch := cc.rememberOSCORERequest(
		context.WithValue(context.Background(), udpOSCORERequestContextKey{}, request.binding),
		handlerRequest{
			code: request.code, token: message.Token("t"), observe: request.observe, hasObserve: request.hasObserve,
		}, true)
	require.True(t, protected)
	require.True(t, dispatch)
}

// answerPendingForTest answers the request with token "t" with a separate
// response with the Observe value observe, unless that is 0, and undoes that if
// the response was not sent.
func answerPendingForTest(t *testing.T, cc *Conn, observe int, sent bool) {
	t.Helper()
	if observe == 0 {
		return
	}
	notSent, err := cc.protectObservationResponse(newNotSentTestResponse(observe))
	require.NoError(t, err)
	if !sent {
		notSent()
	}
}

// answerOthersForTest answers as many protected requests with other tokens as
// are remembered, and one more.
func answerOthersForTest(cc *Conn) {
	cc.oscoreMu.Lock()
	defer cc.oscoreMu.Unlock()
	for i := range MaxOSCOREProtectedTokens + 1 {
		cc.protectedTokensLocked().SetAnswered(fmt.Sprintf("other%d", i), udpPendingOSCOREResponse{}, time.Now())
	}
}

// A protected observation that ends while a later request with its token waits
// for its answer, or before that request came, is remembered once the request is
// answered without a new observation: other answered requests do not push that
// out, so a late notification is refused, not sent in plaintext.
func TestOSCOREObservationEndedBeforeRequestAnswered(t *testing.T) {
	const key = "t"
	final := func(t *testing.T, cc *Conn) {
		_, err := cc.protectObservationResponse(newNotSentTestResponse(-1))
		require.NoError(t, err)
	}
	cancel := func(_ *testing.T, cc *Conn) { cc.CancelObservation(message.Token(key)) }
	for _, test := range []struct {
		name string
		// observe is the Observe value of the later request, or -1.
		observe int
		// before and end end the observation before the later request comes
		// and while it waits.
		before, end func(t *testing.T, cc *Conn)
		// answer is the Observe value of a separate response that answers
		// the later request, or 0 when its handler answers it.
		answer int
		// notSent tells that this separate response was not sent.
		notSent bool
		// lives tells that the later request registers an observation.
		lives bool
	}{
		{name: "canceled during a registration", end: cancel},
		{name: "canceled during a registration answered separately", end: cancel, answer: -1},
		{name: "canceled during a request", observe: -1, end: cancel},
		{name: "canceled during a deregistration", observe: 1, end: cancel},
		{name: "canceled before a registration", before: cancel},
		{name: "canceled before a request", observe: -1, before: cancel},
		{name: "ended before a registration", before: final},
		{name: "canceled during a registration that observes", end: cancel, answer: 2, lives: true},
		{name: "canceled during a registration whose answer is not sent", end: cancel, answer: 2, notSent: true},
		{name: "registered by an answer that is not sent", before: func(_ *testing.T, cc *Conn) {
			// No observation was registered before.
			cc.oscoreMu.Lock()
			defer cc.oscoreMu.Unlock()
			delete(cc.oscoreObservations, key)
		}, answer: 2, notSent: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			peer, server, _ := newNotSentTestContexts(t)
			processor, err := oscore.NewProcessor(oscore.ProcessorConfig{
				Contexts: []*oscore.Context{server}, PlaintextPolicy: oscore.PlaintextAllowed,
			})
			require.NoError(t, err)
			cc := &Conn{oscoreProcessor: processor, oscoreObservations: map[string]udpOSCORERequestContext{}}
			first := notSentTestPendingOf(t, peer, server, 0)
			first.binding.arrival = 1
			cc.oscoreMu.Lock()
			cc.storeObservationLocked(key, first.binding)
			cc.oscoreMu.Unlock()
			if test.before != nil {
				test.before(t, cc)
			}
			later := notSentTestPendingOf(t, peer, server, test.observe)
			later.binding.arrival = 2
			receivePendingForTest(t, cc, later)
			if test.end != nil {
				test.end(t, cc)
			}
			answerPendingForTest(t, cc, test.answer, !test.notSent)
			cc.endPendingOSCOREResponse(message.Token(key), later.binding.exchange, true)
			answerOthersForTest(cc)
			notification := newNotSentTestResponse(3)
			_, err = cc.protectObservationResponse(notification)
			require.Equal(t, test.lives, notification.HasOption(message.OSCORE))
			if test.lives {
				require.NoError(t, err)
				return
			}
			require.ErrorIs(t, err, oscore.ErrOSCORERequired)
		})
	}
}

// An observation that ends while a request with its token waits for its answer is
// remembered for a lifetime from then, not from when the request came.
func TestOSCOREObservationEndedWhileRequestPendingLifetime(t *testing.T) {
	const key = "t"
	const lifetime = time.Minute
	peer, server, processor := newNotSentTestContexts(t)
	registration := notSentTestPendingOf(t, peer, server, 0)
	cc := &Conn{oscoreProcessor: processor, oscoreObservations: map[string]udpOSCORERequestContext{}}
	now := time.Now()
	cc.oscoreMu.Lock()
	cc.oscoreProtectedTokens = protectedtokens.New[udpPendingOSCOREResponse](MaxOSCOREProtectedTokens, lifetime)
	cc.storeObservationLocked(key, registration.binding)
	cc.protectedTokensLocked().SetPending(key, registration, now.Add(10*time.Second-lifetime))
	cc.oscoreMu.Unlock()
	cc.CancelObservation(message.Token(key))
	cc.oscoreMu.Lock()
	defer cc.oscoreMu.Unlock()
	state, _ := cc.protectedTokensLocked().Get(key, now.Add(20*time.Second))
	require.Equal(t, protectedtokens.Pending, state)
}

// The response that registered an observation is not undone once a later
// request with its token came, also when the record of that request is gone: the
// peer has the response, or no longer waits for it.
func TestOSCORERegistrationNotSentAfterLaterRequestForgotten(t *testing.T) {
	const key = "t"
	for _, later := range []bool{false, true} {
		t.Run(fmt.Sprintf("later=%t", later), func(t *testing.T) {
			peer, server, processor := newNotSentTestContexts(t)
			registration := notSentTestPendingOf(t, peer, server, 0)
			registration.binding.arrival = 1
			cc := &Conn{oscoreProcessor: processor, oscoreObservations: map[string]udpOSCORERequestContext{}}
			receivePendingForTest(t, cc, registration)
			notSent, err := cc.protectObservationResponse(newNotSentTestResponse(2))
			require.NoError(t, err)
			if later {
				request := notSentTestPendingOf(t, peer, server, -1)
				request.binding.arrival = 2
				receivePendingForTest(t, cc, request)
				cc.endPendingOSCOREResponse(message.Token(key), request.binding.exchange, true)
				cc.oscoreMu.Lock()
				cc.protectedTokensLocked().Remove(key)
				cc.oscoreMu.Unlock()
			}
			notSent()
			cc.oscoreMu.Lock()
			defer cc.oscoreMu.Unlock()
			state, _ := cc.protectedTokensLocked().Get(key, time.Now())
			_, observed := cc.oscoreObservations[key]
			require.Equal(t, later, observed)
			if later {
				require.Equal(t, protectedtokens.Unknown, state)
			} else {
				require.Equal(t, protectedtokens.Pending, state)
			}
		})
	}
}

// The same holds for an observation whose final notification was protected when a
// request with its token came: here one that is no registration.
func TestOSCOREObservationEndedByFinalNotificationWhileRequestPending(t *testing.T) {
	const key = "t"
	peer, server, processor, store := newNotSentTestContextsWithStore(t)
	registration := notSentTestPendingOf(t, peer, server, 0)
	request := notSentTestPendingOf(t, peer, server, -1)
	cc := &Conn{oscoreProcessor: processor, oscoreObservations: map[string]udpOSCORERequestContext{}}
	cc.oscoreMu.Lock()
	cc.storeObservationLocked(key, registration.binding)
	cc.oscoreMu.Unlock()
	store.setHook(func() { receivePendingForTest(t, cc, request) })
	_, err := cc.protectObservationResponse(newNotSentTestResponse(-1))
	store.setHook(nil)
	require.NoError(t, err)
	cc.endPendingOSCOREResponse(message.Token(key), request.binding.exchange, true)
	cc.oscoreMu.Lock()
	defer cc.oscoreMu.Unlock()
	_, observed := cc.oscoreObservations[key]
	require.False(t, observed)
	state, _ := cc.protectedTokensLocked().Get(key, time.Now())
	require.Equal(t, protectedtokens.Ended, state)
}
