package client

import (
	"bytes"
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/plgd-dev/go-coap/v3/internal/observationidentity"
	"github.com/plgd-dev/go-coap/v3/internal/protectedtokens"
	"github.com/plgd-dev/go-coap/v3/message"
	"github.com/plgd-dev/go-coap/v3/message/codes"
	"github.com/plgd-dev/go-coap/v3/message/pool"
	"github.com/plgd-dev/go-coap/v3/net/oscore"
	"github.com/plgd-dev/go-coap/v3/udp/coder"
	"github.com/stretchr/testify/require"
)

// A response that registered an observation is not undone once a later
// response was let through for that observation, even when that one was
// protected first: the peer may have it and observe.
func TestOSCORERegistrationNotSentAfterLaterResponseLetThrough(t *testing.T) {
	peer, server, processor := newNotSentTestContexts(t)
	const key = "t"
	for _, test := range []struct {
		name string
		// letThrough lets a later response through for the observation that
		// the first one registered.
		letThrough func(t *testing.T, cc *Conn, registration udpPendingOSCOREResponse, later *pool.Message, protected message.Message)
	}{
		{name: "later separate response", letThrough: func(t *testing.T, cc *Conn, registration udpPendingOSCOREResponse, later *pool.Message, protected message.Message) {
			_, err := cc.commitSeparateResponse(later, protected, key, registration)
			require.NoError(t, err)
			require.True(t, later.HasOption(message.OSCORE), "the later response is let through")
		}},
		{name: "answer of the handler", letThrough: func(t *testing.T, cc *Conn, registration udpPendingOSCOREResponse, later *pool.Message, _ message.Message) {
			require.NoError(t, cc.updateOSCOREObservationForResponseData(message.Token(key), 0, true, later, registration.binding))
		}},
	} {
		t.Run(test.name, func(t *testing.T) {
			registration := notSentTestPendingOf(t, peer, server, 0)
			cc := &Conn{oscoreProcessor: processor, oscoreObservations: map[string]udpOSCORERequestContext{}}
			cc.oscoreMu.Lock()
			cc.protectedTokensLocked().SetPending(key, registration, time.Now())
			cc.oscoreMu.Unlock()
			protect := func(observe int) (*pool.Message, message.Message) {
				resp := newNotSentTestResponse(observe)
				response, err := udpPoolMessageToOSCOREMessage(resp)
				require.NoError(t, err)
				protected, err := registration.binding.context.ProtectResponseWithPartialIV(response, registration.binding.exchange)
				require.NoError(t, err)
				return resp, protected
			}
			// The later response is protected first, the first one is
			// committed first.
			later, laterProtected := protect(3)
			first, firstProtected := protect(2)
			notSent, err := cc.commitSeparateResponse(first, firstProtected, key, registration)
			require.NoError(t, err)
			test.letThrough(t, cc, registration, later, laterProtected)
			notSent()
			cc.oscoreMu.Lock()
			defer cc.oscoreMu.Unlock()
			state, _ := cc.protectedTokensLocked().Get(key, time.Now())
			observation, observed := cc.oscoreObservations[key]
			require.True(t, observed, "the observation that the later response relies on stays")
			require.Equal(t, registration.binding.exchange, observation.exchange)
			require.Equal(t, protectedtokens.Unknown, state)
		})
	}
}

// The registrations a notification may be sent for, or observed by, in the
// tests below.
const (
	sentForLater      = "later"
	observedByRequest = "request"
	observedByEarlier = "earlier"
)

// hookedSequenceStore reserves sender sequence numbers, and calls hook, if
// set, during each reservation, that is while a message is protected.
type hookedSequenceStore struct {
	mu   sync.Mutex
	next uint64
	hook func()
}

func (s *hookedSequenceStore) Reserve() (uint64, error) {
	s.mu.Lock()
	seq := s.next
	s.next++
	hook := s.hook
	s.mu.Unlock()
	if hook != nil {
		hook()
	}
	return seq, nil
}

func (s *hookedSequenceStore) setHook(hook func()) {
	s.mu.Lock()
	s.hook = hook
	s.mu.Unlock()
}

// A notification whose observation changes while it is protected is never
// sent for the observation that is gone: it is protected again for what the
// token has become, or refused.
func TestOSCORENotificationObservationChangedDuringProtection(t *testing.T) {
	const key = "t"
	for _, test := range []struct {
		name string
		// change changes the token while the notification is protected, at
		// its attempt.
		change func(cc *Conn, attempt int, first, later udpPendingOSCOREResponse)
		// sentFor tells which registration the notification is sent for:
		// "later" (sentForLater), "first", or "" when it is refused.
		sentFor  string
		observed bool
		want     protectedtokens.State
	}{
		{name: "registered again", sentFor: sentForLater, observed: true, want: protectedtokens.Unknown, change: func(cc *Conn, attempt int, _, later udpPendingOSCOREResponse) {
			if attempt == 1 {
				cc.storeObservationLocked(key, later.binding)
			}
		}},
		{name: "ended", want: protectedtokens.Ended, change: func(cc *Conn, attempt int, _, _ udpPendingOSCOREResponse) {
			if attempt == 1 {
				delete(cc.oscoreObservations, key)
				cc.protectedTokensLocked().SetEnded(key, udpPendingOSCOREResponse{}, time.Now())
			}
		}},
		{name: "registration not sent", sentFor: "first", observed: true, want: protectedtokens.Unknown, change: func(cc *Conn, attempt int, first, _ udpPendingOSCOREResponse) {
			if attempt == 1 {
				// As the undo of the response that registered it.
				delete(cc.oscoreObservations, key)
				cc.protectedTokensLocked().SetPending(key, first, time.Now())
			}
		}},
		// Each attempt finds another registration (see below).
		{name: "keeps changing", observed: true, want: protectedtokens.Unknown},
	} {
		t.Run(test.name, func(t *testing.T) {
			peer, server, processor, store := newNotSentTestContextsWithStore(t)
			firstPending, firstClient := notSentTestRegistration(t, peer, server)
			laterPending, laterClient := notSentTestRegistration(t, peer, server)
			if test.name == "keeps changing" {
				// Each change registers a new observation.
				registrations := make([]udpPendingOSCOREResponse, 0, maxNotificationProtectAttempts)
				for range maxNotificationProtectAttempts {
					p, _ := notSentTestRegistration(t, peer, server)
					registrations = append(registrations, p)
				}
				test.change = func(cc *Conn, attempt int, _, _ udpPendingOSCOREResponse) {
					cc.storeObservationLocked(key, registrations[attempt-1].binding)
				}
			}
			cc := &Conn{oscoreProcessor: processor, oscoreObservations: map[string]udpOSCORERequestContext{}}
			cc.oscoreMu.Lock()
			cc.storeObservationLocked(key, firstPending.binding)
			cc.oscoreMu.Unlock()
			attempt := 0
			store.setHook(func() {
				attempt++
				cc.oscoreMu.Lock()
				defer cc.oscoreMu.Unlock()
				test.change(cc, attempt, firstPending, laterPending)
			})
			notification := newNotSentTestResponse(3)
			_, err := cc.protectObservationResponse(notification)
			store.setHook(nil)
			cc.oscoreMu.Lock()
			state, _ := cc.protectedTokensLocked().Get(key, time.Now())
			_, observed := cc.oscoreObservations[key]
			cc.oscoreMu.Unlock()
			require.Equal(t, test.want, state)
			require.Equal(t, test.observed, observed)
			if test.sentFor == "" {
				// Only while the observation goes on may it be written again.
				require.Error(t, err)
				require.Equal(t, !test.observed, errors.Is(err, oscore.ErrOSCORERequired))
				require.False(t, notification.HasOption(message.OSCORE), "a refused notification is left unprotected")
				return
			}
			require.NoError(t, err)
			require.Equal(t, 2, attempt, "the notification is protected again once")
			protected, err := udpPoolMessageToOSCOREMessage(notification)
			require.NoError(t, err)
			clientExchange := laterClient
			if test.sentFor == "first" {
				clientExchange = firstClient
			}
			plaintext, err := peer.UnprotectResponse(protected, clientExchange)
			require.NoError(t, err)
			require.Equal(t, []byte("representation"), plaintext.Payload)
		})
	}
}

// newNotSentTestContextsWithStore is newNotSentTestContexts with a server
// context whose sender sequence numbers come from the returned store.
func newNotSentTestContextsWithStore(t *testing.T) (*oscore.Context, *oscore.Context, *oscore.Processor, *hookedSequenceStore) {
	t.Helper()
	const secret = "separate response not sent test"
	peer, err := oscore.NewContext(oscore.ContextConfig{
		UnsafeVolatileSenderSequence: true,
		AcceptReplayStateLoss:        true,
		MasterSecret:                 []byte(secret),
		SenderID:                     []byte("client"),
		RecipientID:                  []byte("server"),
	})
	require.NoError(t, err)
	store := &hookedSequenceStore{}
	server, err := oscore.NewContext(oscore.ContextConfig{
		SenderSequenceStore:   store,
		AcceptReplayStateLoss: true,
		MasterSecret:          []byte(secret),
		SenderID:              []byte("server"),
		RecipientID:           []byte("client"),
	})
	require.NoError(t, err)
	processor, err := oscore.NewProcessor(oscore.ProcessorConfig{Contexts: []*oscore.Context{server}})
	require.NoError(t, err)
	return peer, server, processor, store
}

// notSentTestRegistration returns the record of a protected registration
// with token "t", and the exchange of the peer that sent it.
func notSentTestRegistration(t *testing.T, peer, server *oscore.Context) (udpPendingOSCOREResponse, oscore.Exchange) {
	t.Helper()
	observeResource := message.Options{{ID: message.URIPath, Value: []byte("observe")}}
	request := message.Message{Code: codes.GET, Token: message.Token("t"), Options: observeResource}
	var err error
	request.Options, _, err = request.Options.SetObserve(make([]byte, 4), 0)
	require.NoError(t, err)
	protected, clientExchange, err := peer.ProtectRequest(request)
	require.NoError(t, err)
	_, exchange, err := server.UnprotectRequest(protected)
	require.NoError(t, err)
	return udpPendingOSCOREResponse{binding: udpOSCORERequestContext{context: server, exchange: exchange, options: observationidentity.NewRequestOptions(observeResource)}, hasObserve: true}, clientExchange
}

// The final response of an observation that the separate response of its
// registration ends, after the handler answered the registration, is undone
// if it is not sent, unless the observation was canceled meanwhile.
func TestOSCOREFinalSeparateResponseNotSentKeepsObservation(t *testing.T) {
	peer, server, processor := newNotSentTestContexts(t)
	const key = "t"
	for _, test := range []struct {
		name     string
		cancel   bool
		observed bool
		want     protectedtokens.State
	}{
		{name: "not sent", observed: true, want: protectedtokens.Unknown},
		{name: "canceled meanwhile", cancel: true, want: protectedtokens.Ended},
	} {
		t.Run(test.name, func(t *testing.T) {
			registration := notSentTestPendingOf(t, peer, server, 0)
			cc := &Conn{oscoreProcessor: processor, oscoreObservations: map[string]udpOSCORERequestContext{}}
			cc.oscoreMu.Lock()
			// The handler answered the registration.
			cc.storeObservationLocked(key, registration.binding)
			cc.oscoreMu.Unlock()
			notSent, err := cc.protectSeparateResponse(newNotSentTestResponse(-1), key, protectedtokens.Pending, registration)
			require.NoError(t, err)
			cc.oscoreMu.Lock()
			_, observed := cc.oscoreObservations[key]
			cc.oscoreMu.Unlock()
			require.False(t, observed, "the final response ends the observation")
			if test.cancel {
				cc.CancelObservation(message.Token(key))
			}
			notSent()
			cc.oscoreMu.Lock()
			defer cc.oscoreMu.Unlock()
			state, _ := cc.protectedTokensLocked().Get(key, time.Now())
			observation, observed := cc.oscoreObservations[key]
			require.Equal(t, test.want, state)
			require.Equal(t, test.observed, observed)
			if observed {
				require.Equal(t, registration.binding.exchange, observation.exchange)
			}
		})
	}
}

// A final notification that is not sent does not bring back an observation
// that was canceled while it was written.
func TestOSCOREFinalNotificationNotSentAfterCancelObservation(t *testing.T) {
	peer, server, processor := newNotSentTestContexts(t)
	const key = "t"
	registration := notSentTestPendingOf(t, peer, server, 0)
	cc := &Conn{oscoreProcessor: processor, oscoreObservations: map[string]udpOSCORERequestContext{}}
	cc.oscoreMu.Lock()
	cc.storeObservationLocked(key, registration.binding)
	cc.oscoreMu.Unlock()
	notSent, err := cc.protectObservationResponse(newNotSentTestResponse(-1))
	require.NoError(t, err)
	cc.CancelObservation(message.Token(key))
	notSent()
	cc.oscoreMu.Lock()
	defer cc.oscoreMu.Unlock()
	state, _ := cc.protectedTokensLocked().Get(key, time.Now())
	_, observed := cc.oscoreObservations[key]
	require.False(t, observed, "the canceled observation stays ended")
	require.Equal(t, protectedtokens.Ended, state)
}

// A response that registered an observation is not undone once a Q-Block
// response, such as a block of a notification, was let through for that
// observation.
func TestOSCORERegistrationNotSentAfterQBlockResponse(t *testing.T) {
	peer, server, processor := newNotSentTestContexts(t)
	const key = "t"
	registration := notSentTestPendingOf(t, peer, server, 0)
	cc := &Conn{oscoreProcessor: processor, oscoreObservations: map[string]udpOSCORERequestContext{}}
	cc.oscoreMu.Lock()
	cc.protectedTokensLocked().SetPending(key, registration, time.Now())
	cc.oscoreMu.Unlock()
	notSent, err := cc.protectSeparateResponse(newNotSentTestResponse(2), key, protectedtokens.Pending, registration)
	require.NoError(t, err)
	block := pool.NewMessage(context.WithValue(context.Background(), udpOSCORERequestContextKey{}, registration.binding))
	block.SetCode(codes.Content)
	block.SetToken(message.Token(key))
	block.SetObserve(3)
	block.SetOptionUint32(message.QBlock2, 0)
	block.SetBody(bytes.NewReader([]byte("block")))
	handled, _, err := cc.protectContextQBlockResponse(block)
	require.True(t, handled)
	require.NoError(t, err)
	notSent()
	cc.oscoreMu.Lock()
	defer cc.oscoreMu.Unlock()
	_, observed := cc.oscoreObservations[key]
	require.True(t, observed, "the observation that the Q-Block response relies on stays")
}

// A notification whose observation ended while it was protected, and whose
// record of the end is gone already, is refused, not taken for a response to
// no protected request, which PlaintextAllowed would send in plaintext.
func TestOSCORENotificationObservationEndedAndForgottenDuringProtection(t *testing.T) {
	const key = "t"
	peer, server, _, store := newNotSentTestContextsWithStore(t)
	processor, err := oscore.NewProcessor(oscore.ProcessorConfig{
		Contexts:        []*oscore.Context{server},
		PlaintextPolicy: oscore.PlaintextAllowed,
	})
	require.NoError(t, err)
	registration, _ := notSentTestRegistration(t, peer, server)
	cc := &Conn{oscoreProcessor: processor, oscoreObservations: map[string]udpOSCORERequestContext{}}
	cc.oscoreMu.Lock()
	cc.storeObservationLocked(key, registration.binding)
	cc.oscoreMu.Unlock()
	store.setHook(func() {
		// Canceled, and its record of the end pushed out by others.
		cc.CancelObservation(message.Token(key))
		cc.oscoreMu.Lock()
		defer cc.oscoreMu.Unlock()
		cc.protectedTokensLocked().Remove(key)
	})
	notification := newNotSentTestResponse(3)
	_, err = cc.protectObservationResponse(notification)
	store.setHook(nil)
	require.ErrorIs(t, err, oscore.ErrOSCORERequired)
	require.False(t, notification.HasOption(message.OSCORE), "a refused notification is left unprotected")
}

// A final notification that is not sent does not bring back its observation
// when a deregistration came while it was protected and the observation was
// canceled meanwhile: the deregistration keeps its record.
func TestOSCOREFinalNotificationNotSentAfterDeregistrationAndCancel(t *testing.T) {
	const key = "t"
	peer, server, processor, store := newNotSentTestContextsWithStore(t)
	registration, _ := notSentTestRegistration(t, peer, server)
	deregistration := notSentTestPendingOf(t, peer, server, 1)
	cc := &Conn{oscoreProcessor: processor, oscoreObservations: map[string]udpOSCORERequestContext{}}
	cc.oscoreMu.Lock()
	cc.storeObservationLocked(key, registration.binding)
	cc.oscoreMu.Unlock()
	store.setHook(func() {
		cc.oscoreMu.Lock()
		defer cc.oscoreMu.Unlock()
		cc.protectedTokensLocked().SetPending(key, deregistration, time.Now())
	})
	notSent, err := cc.protectObservationResponse(newNotSentTestResponse(-1))
	store.setHook(nil)
	require.NoError(t, err)
	cc.oscoreMu.Lock()
	state, _ := cc.protectedTokensLocked().Get(key, time.Now())
	_, observed := cc.oscoreObservations[key]
	cc.oscoreMu.Unlock()
	require.Equal(t, protectedtokens.Pending, state, "the deregistration keeps its record")
	require.False(t, observed, "the final notification ends the observation")
	cc.CancelObservation(message.Token(key))
	notSent()
	cc.oscoreMu.Lock()
	defer cc.oscoreMu.Unlock()
	state, pending := cc.protectedTokensLocked().Get(key, time.Now())
	_, observed = cc.oscoreObservations[key]
	require.False(t, observed, "the canceled observation stays ended")
	require.Equal(t, protectedtokens.Pending, state, "the deregistration still waits for its answer")
	require.Equal(t, deregistration.binding.exchange, pending.binding.exchange)
}

// A response to a plaintext request that waits for its answer is sent as it
// is with PlaintextAllowed: the refusal of a notification whose observation
// ended while it was protected applies only to an attempt after the first.
func TestOSCOREPlaintextSeparateResponseNotRefusedByRetryGuard(t *testing.T) {
	const key = "t"
	_, server, _ := newNotSentTestContexts(t)
	processor, err := oscore.NewProcessor(oscore.ProcessorConfig{
		Contexts:        []*oscore.Context{server},
		PlaintextPolicy: oscore.PlaintextAllowed,
	})
	require.NoError(t, err)
	cc := &Conn{oscoreProcessor: processor, oscoreObservations: map[string]udpOSCORERequestContext{}}
	cc.oscoreMu.Lock()
	cc.protectedTokensLocked().SetPlaintextPending(key, time.Now())
	cc.oscoreMu.Unlock()
	resp := newNotSentTestResponse(-1)
	_, err = cc.protectObservationResponse(resp)
	require.NoError(t, err)
	require.False(t, resp.HasOption(message.OSCORE), "the response to a plaintext request is sent as it is")
}

// CancelObservation puts back the record of a deregistration that waits for
// its answer as it is: it still expires when it would have.
func TestOSCORECancelObservationKeepsDeregistrationExpiry(t *testing.T) {
	const key = "t"
	const lifetime = time.Minute
	peer, server, processor := newNotSentTestContexts(t)
	deregistration := notSentTestPendingOf(t, peer, server, 1)
	cc := &Conn{oscoreProcessor: processor, oscoreObservations: map[string]udpOSCORERequestContext{}}
	now := time.Now()
	cc.oscoreMu.Lock()
	cc.oscoreProtectedTokens = protectedtokens.New[udpPendingOSCOREResponse](MaxOSCOREProtectedTokens, lifetime)
	// It expires 10 seconds from now.
	cc.protectedTokensLocked().SetPending(key, deregistration, now.Add(10*time.Second-lifetime))
	cc.oscoreMu.Unlock()
	cc.CancelObservation(message.Token(key))
	cc.oscoreMu.Lock()
	defer cc.oscoreMu.Unlock()
	state, pending := cc.protectedTokensLocked().Get(key, now)
	require.Equal(t, protectedtokens.Pending, state)
	require.Equal(t, deregistration.binding.exchange, pending.binding.exchange)
	state, _ = cc.protectedTokensLocked().Get(key, now.Add(20*time.Second))
	require.Equal(t, protectedtokens.Unknown, state, "the record expires when it would have")
}

// The response of a handler changes the observation of its token only while
// the token still belongs to its request: after a separate response answered
// the request, a later request with the token keeps its record and its
// observation.
func TestOSCOREHandlerResponseKeepsLaterRequestWithToken(t *testing.T) {
	peer, server, processor := newNotSentTestContexts(t)
	const key = "t"
	for _, test := range []struct {
		name    string
		observe int
		// set is the record and observation of the token when the handler
		// answers, given an earlier request, the request and a later one.
		set func(cc *Conn, earlier, request, later udpPendingOSCOREResponse)
		// want is the state of the token after, and observedBy the request
		// whose observation is recorded: "earlier", "request", "later" or "".
		want       protectedtokens.State
		observedBy string
		// endedByRequest is set when the request itself ends the
		// observation: the record is its own, not that of the later request.
		endedByRequest bool
	}{
		{name: "registration waits", observe: 0, want: protectedtokens.Unknown, observedBy: observedByRequest, set: func(cc *Conn, _, request, _ udpPendingOSCOREResponse) {
			cc.protectedTokensLocked().SetPending(key, request, time.Now())
		}},
		{name: "registration answered, later request waits", observe: 0, want: protectedtokens.Pending, set: func(cc *Conn, _, _, later udpPendingOSCOREResponse) {
			cc.protectedTokensLocked().SetPending(key, later, time.Now())
		}},
		{name: "registration answered, later request observes", observe: 0, want: protectedtokens.Unknown, observedBy: sentForLater, set: func(cc *Conn, _, _, later udpPendingOSCOREResponse) {
			cc.storeObservationLocked(key, later.binding)
		}},
		{name: "registration answered, later request answered", observe: 0, want: protectedtokens.Answered, set: func(cc *Conn, _, _, later udpPendingOSCOREResponse) {
			cc.protectedTokensLocked().SetAnswered(key, tokenRecordOf(later.binding), time.Now())
		}},
		{name: "registration answered, later deregistration answered", observe: 0, want: protectedtokens.Ended, set: func(cc *Conn, _, _, later udpPendingOSCOREResponse) {
			cc.protectedTokensLocked().SetEnded(key, tokenRecordOf(later.binding), time.Now())
		}},
		{name: "registration answered, plaintext request waits", observe: 0, want: protectedtokens.PlaintextPending, set: func(cc *Conn, _, _, _ udpPendingOSCOREResponse) {
			cc.protectedTokensLocked().SetPlaintextPending(key, time.Now())
		}},
		{name: "registration answered by its separate response", observe: 0, want: protectedtokens.Unknown, observedBy: observedByRequest, set: func(cc *Conn, _, request, _ udpPendingOSCOREResponse) {
			cc.storeObservationLocked(key, request.binding)
		}},
		{name: "registration answered by its separate response, not observed", observe: 0, want: protectedtokens.Unknown, observedBy: observedByRequest, set: func(cc *Conn, _, request, _ udpPendingOSCOREResponse) {
			cc.protectedTokensLocked().SetAnswered(key, tokenRecordOf(request.binding), time.Now())
		}},
		{name: "registration refreshes an earlier observation", observe: 0, want: protectedtokens.Unknown, observedBy: observedByRequest, set: func(cc *Conn, earlier, _, _ udpPendingOSCOREResponse) {
			cc.storeObservationLocked(key, earlier.binding)
		}},
		{name: "registration after an earlier request answered", observe: 0, want: protectedtokens.Unknown, observedBy: observedByRequest, set: func(cc *Conn, earlier, _, _ udpPendingOSCOREResponse) {
			cc.protectedTokensLocked().SetAnswered(key, tokenRecordOf(earlier.binding), time.Now())
		}},
		{name: "deregistration of an earlier observation", observe: 1, want: protectedtokens.Ended, endedByRequest: true, set: func(cc *Conn, earlier, _, _ udpPendingOSCOREResponse) {
			cc.storeObservationLocked(key, earlier.binding)
		}},
		{name: "deregistration of a later observation", observe: 1, want: protectedtokens.Unknown, observedBy: sentForLater, set: func(cc *Conn, _, _, later udpPendingOSCOREResponse) {
			cc.storeObservationLocked(key, later.binding)
		}},
		{name: "deregistration answered, later request waits", observe: 1, want: protectedtokens.Pending, observedBy: sentForLater, set: func(cc *Conn, _, _, later udpPendingOSCOREResponse) {
			cc.storeObservationLocked(key, later.binding)
			cc.protectedTokensLocked().SetPending(key, later, time.Now())
		}},
		{name: "deregistration answered, later request answered", observe: 1, want: protectedtokens.Answered, observedBy: observedByEarlier, set: func(cc *Conn, earlier, _, later udpPendingOSCOREResponse) {
			cc.storeObservationLocked(key, earlier.binding)
			cc.protectedTokensLocked().SetAnswered(key, tokenRecordOf(later.binding), time.Now())
		}},
	} {
		t.Run(test.name, func(t *testing.T) {
			// The requests arrive in this order.
			earlier := notSentTestPendingOf(t, peer, server, 0)
			earlier.binding.arrival = 1
			request := notSentTestPendingOf(t, peer, server, test.observe)
			request.binding.arrival = 2
			later := notSentTestPendingOf(t, peer, server, 0)
			later.binding.arrival = 3
			cc := &Conn{oscoreProcessor: processor, oscoreObservations: map[string]udpOSCORERequestContext{}}
			cc.oscoreMu.Lock()
			test.set(cc, earlier, request, later)
			cc.oscoreMu.Unlock()
			resp := newNotSentTestResponse(-1)
			if test.observe == 0 {
				resp = newNotSentTestResponse(2)
			}
			require.NoError(t, cc.updateOSCOREObservationForResponseData(message.Token(key), uint32(test.observe), true, resp, request.binding))
			cc.oscoreMu.Lock()
			defer cc.oscoreMu.Unlock()
			state, current := cc.protectedTokensLocked().Get(key, time.Now())
			require.Equal(t, test.want, state)
			switch {
			case test.endedByRequest:
				require.Equal(t, request.binding.arrival, current.binding.arrival, "the record is that of the request")
			case state != protectedtokens.Unknown && state != protectedtokens.PlaintextPending:
				require.Equal(t, later.binding.arrival, current.binding.arrival, "the later request keeps its record")
			}
			if state == protectedtokens.Pending {
				require.Equal(t, later.binding.exchange, current.binding.exchange, "the later request keeps its record")
			}
			observation, observed := cc.oscoreObservations[key]
			require.Equal(t, test.observedBy != "", observed)
			switch test.observedBy {
			case observedByEarlier:
				require.Equal(t, earlier.binding.exchange, observation.exchange)
			case observedByRequest:
				require.Equal(t, request.binding.exchange, observation.exchange)
			case sentForLater:
				require.Equal(t, later.binding.exchange, observation.exchange)
			}
		})
	}
}

// Each protected request is numbered by its arrival on the connection, so
// that the response of a handler tells a later request with its token from
// an earlier one (see handlerResponseOwnsTokenLocked).
func TestOSCORERequestsNumberedByArrival(t *testing.T) {
	peer, _, processor := newNotSentTestContexts(t)
	session := newRecordingSession()
	defer session.Close()
	cfg := DefaultConfig
	cfg.OSCORE = processor
	cc := NewConnWithOpts(session, &cfg)
	defer cc.Close()
	arrivals := make([]uint64, 0, 3)
	for i := range 3 {
		protected, _, err := peer.ProtectRequest(message.Message{
			Code: codes.GET, Token: message.Token("t"), Type: message.Confirmable, MessageID: int32(i + 1),
		})
		require.NoError(t, err)
		request := cc.AcquireMessage(context.Background())
		defer cc.ReleaseMessage(request)
		request.SetMessage(protected)
		datagram, err := request.MarshalWithEncoder(coder.DefaultCoder)
		require.NoError(t, err)
		drop, err := cc.processIncomingOSCORERequest(request, datagram)
		require.NoError(t, err)
		require.False(t, drop)
		binding, ok := request.Context().Value(udpOSCORERequestContextKey{}).(udpOSCORERequestContext)
		require.True(t, ok)
		arrivals = append(arrivals, binding.arrival)
	}
	require.Equal(t, []uint64{1, 2, 3}, arrivals)
}

// The late answer of the handler of a request does not take the token from a
// later request with it that was answered, or whose observation ended, by the
// connection itself: the record that this leaves keeps the arrival of the
// later request, also when an earlier observation with the token then ends.
func TestOSCOREHandlerResponseKeepsTokenOfLaterRequestEnded(t *testing.T) {
	peer, server, processor := newNotSentTestContexts(t)
	const key = "t"
	for _, test := range []struct {
		name string
		// later is the Observe value of the later request, -1 for none.
		later int
		// set lets the later request, and the earlier observation, end
		// through the connection.
		set  func(t *testing.T, cc *Conn, earlier, later udpPendingOSCOREResponse)
		want protectedtokens.State
	}{
		{name: "later request answered", later: -1, want: protectedtokens.Answered, set: func(_ *testing.T, cc *Conn, _, later udpPendingOSCOREResponse) {
			cc.oscoreMu.Lock()
			cc.protectedTokensLocked().SetPending(key, later, time.Now())
			cc.oscoreMu.Unlock()
			cc.endPendingOSCOREResponse(message.Token(key), later.binding.exchange, true)
		}},
		{name: "later deregistration answered", later: 1, want: protectedtokens.Ended, set: func(_ *testing.T, cc *Conn, _, later udpPendingOSCOREResponse) {
			cc.oscoreMu.Lock()
			cc.protectedTokensLocked().SetPending(key, later, time.Now())
			cc.oscoreMu.Unlock()
			cc.endPendingOSCOREResponse(message.Token(key), later.binding.exchange, true)
		}},
		{name: "later observation ended by its final notification", later: 0, want: protectedtokens.Ended, set: func(t *testing.T, cc *Conn, _, later udpPendingOSCOREResponse) {
			cc.oscoreMu.Lock()
			cc.storeObservationLocked(key, later.binding)
			cc.oscoreMu.Unlock()
			_, err := cc.protectObservationResponse(newNotSentTestResponse(-1))
			require.NoError(t, err)
		}},
		{name: "later observation canceled", later: 0, want: protectedtokens.Ended, set: func(_ *testing.T, cc *Conn, _, later udpPendingOSCOREResponse) {
			cc.oscoreMu.Lock()
			cc.storeObservationLocked(key, later.binding)
			cc.oscoreMu.Unlock()
			cc.CancelObservation(message.Token(key))
		}},
		{name: "later observation canceled twice", later: 0, want: protectedtokens.Ended, set: func(_ *testing.T, cc *Conn, _, later udpPendingOSCOREResponse) {
			cc.oscoreMu.Lock()
			cc.storeObservationLocked(key, later.binding)
			cc.oscoreMu.Unlock()
			cc.CancelObservation(message.Token(key))
			cc.CancelObservation(message.Token(key))
		}},
		{name: "later observation ended by the answer of its handler", later: 0, want: protectedtokens.Ended, set: func(t *testing.T, cc *Conn, _, later udpPendingOSCOREResponse) {
			cc.oscoreMu.Lock()
			cc.storeObservationLocked(key, later.binding)
			cc.oscoreMu.Unlock()
			// The answer has no Observe option: it ends the observation.
			require.NoError(t, cc.updateOSCOREObservationForResponseData(message.Token(key), 0, true, newNotSentTestResponse(-1), later.binding))
		}},
		{name: "later request came while a plaintext request waited", later: -1, want: protectedtokens.Answered, set: func(t *testing.T, cc *Conn, _, later udpPendingOSCOREResponse) {
			cc.oscoreMu.Lock()
			cc.protectedTokensLocked().SetPlaintextPending(key, time.Now())
			cc.oscoreMu.Unlock()
			_, protected, dispatch := cc.rememberOSCORERequest(
				context.WithValue(context.Background(), udpOSCORERequestContextKey{}, later.binding),
				handlerRequest{code: codes.GET, token: message.Token(key)}, true)
			require.True(t, protected)
			require.True(t, dispatch)
		}},
		{name: "earlier observation canceled after the later request was answered", later: -1, want: protectedtokens.Ended, set: func(t *testing.T, cc *Conn, earlier, later udpPendingOSCOREResponse) {
			answerLaterWhileObserved(t, cc, earlier, later)
			cc.CancelObservation(message.Token(key))
		}},
		{name: "earlier observation ended after the later request was answered", later: -1, want: protectedtokens.Ended, set: func(t *testing.T, cc *Conn, earlier, later udpPendingOSCOREResponse) {
			answerLaterWhileObserved(t, cc, earlier, later)
			_, err := cc.protectObservationResponse(newNotSentTestResponse(-1))
			require.NoError(t, err)
		}},
	} {
		t.Run(test.name, func(t *testing.T) {
			// The requests arrive in this order; the request is a
			// registration whose handler answers last.
			earlier := notSentTestPendingOf(t, peer, server, 0)
			earlier.binding.arrival = 1
			request := notSentTestPendingOf(t, peer, server, 0)
			request.binding.arrival = 2
			later := notSentTestPendingOf(t, peer, server, test.later)
			later.binding.arrival = 3
			cc := &Conn{oscoreProcessor: processor, oscoreObservations: map[string]udpOSCORERequestContext{}}
			test.set(t, cc, earlier, later)
			require.NoError(t, cc.updateOSCOREObservationForResponseData(message.Token(key), 0, true, newNotSentTestResponse(2), request.binding))
			cc.oscoreMu.Lock()
			defer cc.oscoreMu.Unlock()
			state, record := cc.protectedTokensLocked().Get(key, time.Now())
			require.Equal(t, test.want, state)
			require.Equal(t, later.binding.arrival, record.binding.arrival, "the record is that of the later request")
			_, observed := cc.oscoreObservations[key]
			require.False(t, observed, "the late answer registers no observation")
		})
	}
}

// answerLaterWhileObserved answers later, a request that waits for its
// answer, with a separate response while the earlier observation with its
// token stays.
func answerLaterWhileObserved(t *testing.T, cc *Conn, earlier, later udpPendingOSCOREResponse) {
	t.Helper()
	const key = "t"
	cc.oscoreMu.Lock()
	cc.storeObservationLocked(key, earlier.binding)
	cc.protectedTokensLocked().SetPending(key, later, time.Now())
	cc.oscoreMu.Unlock()
	_, err := cc.protectObservationResponse(newNotSentTestResponse(-1))
	require.NoError(t, err)
	cc.oscoreMu.Lock()
	defer cc.oscoreMu.Unlock()
	state, _ := cc.protectedTokensLocked().Get(key, time.Now())
	require.Equal(t, protectedtokens.Answered, state)
	_, observed := cc.oscoreObservations[key]
	require.True(t, observed, "the earlier observation stays")
}
