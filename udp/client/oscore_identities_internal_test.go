package client

import (
	"bytes"
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/plgd-dev/go-coap/v3/internal/observationidentity"
	"github.com/plgd-dev/go-coap/v3/message"
	"github.com/plgd-dev/go-coap/v3/message/codes"
	"github.com/plgd-dev/go-coap/v3/message/noresponse"
	"github.com/plgd-dev/go-coap/v3/message/pool"
	"github.com/plgd-dev/go-coap/v3/net/blockwise"
	"github.com/plgd-dev/go-coap/v3/net/client"
	"github.com/plgd-dev/go-coap/v3/net/oscore"
	"github.com/plgd-dev/go-coap/v3/net/responsewriter"
	"github.com/plgd-dev/go-coap/v3/udp/coder"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// sharedToken is the token that two OSCORE identities use on one connection.
const sharedToken = "shared"

// noObserve is the Observe value of a message without the option.
const noObserve = -1

// identitiesScope is a server connection over which the clients a and b, two
// OSCORE identities, send requests.
type identitiesScope struct {
	t    *testing.T
	cc   *Conn
	a, b *oscore.Context
	// handle answers the next request, the default being an observation.
	handle func(w *responsewriter.ResponseWriter[*Conn], r *pool.Message)
	// arrived runs once the next request came, before it is handled.
	arrived func()
	// received holds the contexts of the requests that were handled.
	received []context.Context
	session  *recordingSession
}

func newIdentityTestContext(t *testing.T, sender, recipient string) *oscore.Context {
	t.Helper()
	securityContext, err := oscore.NewContext(oscore.ContextConfig{
		UnsafeVolatileSenderSequence: true,
		AcceptReplayStateLoss:        true,
		MasterSecret:                 []byte("identities test of " + min(sender, recipient)),
		SenderID:                     []byte(sender),
		RecipientID:                  []byte(recipient),
	})
	require.NoError(t, err)
	return securityContext
}

func newIdentitiesScope(t *testing.T) *identitiesScope {
	t.Helper()
	s := &identitiesScope{
		t: t, a: newIdentityTestContext(t, "a", "server"), b: newIdentityTestContext(t, "b", "server"),
		session: newRecordingSession(),
	}
	processor, err := oscore.NewProcessor(oscore.ProcessorConfig{
		Contexts:        []*oscore.Context{newIdentityTestContext(t, "server", "a"), newIdentityTestContext(t, "server", "b")},
		PlaintextPolicy: oscore.PlaintextAllowed,
	})
	require.NoError(t, err)
	cfg := DefaultConfig
	cfg.OSCORE = processor
	cfg.BlockwiseSZX = blockwise.SZX16
	cfg.QBlockwiseMode = blockwise.QBlockwiseAuto
	cfg.Errors = func(err error) { t.Log(err) }
	cfg.Handler = func(w *responsewriter.ResponseWriter[*Conn], r *pool.Message) {
		s.received = append(s.received, context.WithoutCancel(r.Context()))
		handle := s.handle
		s.handle = nil
		if handle == nil {
			handle = acceptIdentityTestRegistration(t)
		}
		handle(w, r)
	}
	s.cc = NewConnWithOpts(s.session, &cfg, WithBlockWise(func(cc *Conn) *blockwise.BlockWise[*Conn] {
		return blockwise.New(cc, time.Minute, func(error) {}, nil)
	}))
	t.Cleanup(func() { require.NoError(t, s.cc.Close()) })
	return s
}

func acceptIdentityTestRegistration(t *testing.T) func(w *responsewriter.ResponseWriter[*Conn], r *pool.Message) {
	return func(w *responsewriter.ResponseWriter[*Conn], _ *pool.Message) {
		assert.NoError(t, w.SetResponse(codes.Content, message.TextPlain, bytes.NewReader([]byte("initial")),
			message.Option{ID: message.Observe, Value: []byte{1}}))
	}
}

func rejectIdentityTestRequest(t *testing.T) func(w *responsewriter.ResponseWriter[*Conn], r *pool.Message) {
	return func(w *responsewriter.ResponseWriter[*Conn], r *pool.Message) {
		err := w.SetResponse(codes.Forbidden, message.TextPlain, nil)
		if r.HasOption(message.NoResponse) {
			assert.ErrorIs(t, err, noresponse.ErrMessageNotInterested)
			return
		}
		assert.NoError(t, err)
	}
}

// receive lets the server handle a request of peer.
func (s *identitiesScope) receive(peer *oscore.Context, code codes.Code, token string, observe int, options ...message.Option) oscore.Exchange {
	s.t.Helper()
	return s.receiveFor(peer, "/observe", nil, code, token, observe, options...)
}

// receiveFor is receive of a request for path with payload.
func (s *identitiesScope) receiveFor(peer *oscore.Context, path string, payload []byte, code codes.Code, token string, observe int, options ...message.Option) oscore.Exchange {
	s.t.Helper()
	plain := pool.NewMessage(context.Background())
	require.NoError(s.t, plain.SetPath(path))
	if observe != noObserve {
		plain.SetObserve(uint32(observe))
	}
	for _, option := range options {
		plain.SetOptionBytes(option.ID, option.Value)
	}
	msg, exchange, err := peer.ProtectRequest(message.Message{Code: code, Token: message.Token(token), Options: plain.Options(), Payload: payload})
	require.NoError(s.t, err)
	msg.Type, msg.MessageID = message.NonConfirmable, s.cc.GetMessageID()
	request := s.cc.AcquireMessage(s.cc.Context())
	request.SetMessage(msg)
	datagram, err := request.MarshalWithEncoder(coder.DefaultCoder)
	require.NoError(s.t, err)
	require.False(s.t, s.cc.processIncomingOSCOREMessage(request, datagram))
	arrived := s.arrived
	s.arrived = nil
	if arrived == nil {
		s.cc.ProcessReceivedMessage(request)
		return exchange
	}
	s.cc.ProcessReceivedMessageWithHandler(request, func(w *responsewriter.ResponseWriter[*Conn], r *pool.Message) {
		arrived()
		s.cc.handleReq(w, r)
	})
	return exchange
}

func (s *identitiesScope) written() []*pool.Message {
	s.session.mu.Lock()
	defer s.session.mu.Unlock()
	return append([]*pool.Message(nil), s.session.written...)
}

// write writes a response with the shared token, one that ends the observation
// if observe is noObserve.
func (s *identitiesScope) write(ctx context.Context, observe, size int) error {
	resp := s.newResponse(ctx, observe, size)
	defer s.cc.ReleaseMessage(resp)
	return s.cc.WriteMessage(resp)
}

func (s *identitiesScope) newResponse(ctx context.Context, observe, size int) *pool.Message {
	resp := s.cc.AcquireMessage(ctx)
	resp.SetCode(codes.Content)
	resp.SetType(message.NonConfirmable)
	resp.SetToken(message.Token(sharedToken))
	if observe != noObserve {
		resp.SetObserve(uint32(observe))
	}
	resp.SetBody(bytes.NewReader(identityTestBody(size)))
	return resp
}

func identityTestBody(size int) []byte {
	body := make([]byte, size)
	for i := range body {
		body[i] = 'a' + byte(i%26)
	}
	return body
}

// requireFor requires that the messages written from the one numbered first are
// protected for the exchange of peer, and returns their payloads.
func (s *identitiesScope) requireFor(peer *oscore.Context, exchange oscore.Exchange, first, count int) []byte {
	s.t.Helper()
	// The payloads of a Q-Block body after the first one follow later.
	require.Eventually(s.t, func() bool { return len(s.written()) >= first+count }, 3*time.Second, time.Millisecond)
	written := s.written()
	require.Len(s.t, written, first+count)
	var body []byte
	for _, msg := range written[first:] {
		require.True(s.t, msg.HasOption(message.OSCORE))
		outer, err := udpPoolMessageToOSCOREMessage(msg)
		require.NoError(s.t, err)
		plain, err := peer.UnprotectResponse(outer, exchange)
		require.NoError(s.t, err)
		body = append(body, plain.Payload...)
	}
	return body
}

func requireMayBeWrittenAgain(t *testing.T, err error) {
	t.Helper()
	var notSent *client.RequestNotSentError
	require.ErrorAs(t, err, &notSent)
	require.ErrorIs(t, err, observationidentity.ErrAmbiguousToken)
	require.NotErrorIs(t, err, oscore.ErrOSCORERequired)
}

func requireRefusedForGood(t *testing.T, err error) {
	t.Helper()
	var notSent *client.RequestNotSentError
	require.ErrorAs(t, err, &notSent)
	require.ErrorIs(t, err, oscore.ErrOSCORERequired)
}

// identityTestMode is how the observation of a test is registered, and the size
// of its notifications.
type identityTestMode struct {
	name string
	code codes.Code
	// options are those of the requests.
	options []message.Option
	size    int
	// payloads is the number of messages of a notification.
	payloads int
}

// requireObservationEnded requires that err, that of a notification, tells to
// drop the observer.
func (m identityTestMode) requireObservationEnded(t *testing.T, err error) {
	t.Helper()
	if len(m.options) > 0 {
		require.ErrorIs(t, err, blockwise.ErrQBlockObservationCanceled)
	}
	requireRefusedForGood(t, err)
}

func identityTestModes(t *testing.T) []identityTestMode {
	t.Helper()
	block, err := blockwise.EncodeQBlockOption(blockwise.SZX16, 0, true)
	require.NoError(t, err)
	plain := pool.NewMessage(context.Background())
	plain.SetOptionUint32(message.QBlock2, block)
	value, err := plain.Options().GetBytes(message.QBlock2)
	require.NoError(t, err)
	qBlock := []message.Option{{ID: message.QBlock2, Value: value}}
	return []identityTestMode{
		{name: "FETCH", code: codes.FETCH, size: 7, payloads: 1},
		{name: "FETCH in blocks", code: codes.FETCH, size: 40, payloads: 1},
		{name: "GET", code: codes.GET, size: 7, payloads: 1},
		{name: "Q-Block", code: codes.GET, options: qBlock, size: 7, payloads: 1},
		{name: "Q-Block in blocks", code: codes.GET, options: qBlock, size: 40, payloads: 3},
	}
}

// identityTestContexts name the context with which a response is written.
const (
	contextOfA    = "that of the registration of A"
	contextOfB    = "that of the request of B"
	contextOfConn = "that of the connection"
)

func (s *identitiesScope) contextNamed(name string) context.Context {
	switch name {
	case contextOfA:
		return s.received[0]
	case contextOfB:
		return s.received[1]
	default:
		return s.cc.Context()
	}
}

// What becomes of a response with the shared token.
const (
	forA  = "for A"
	forB  = "for B"
	again = "not sent"
)

// observer returns the Sender ID of the client whose observation the shared
// token is, or an empty string.
func (s *identitiesScope) observer() string {
	s.cc.oscoreMu.Lock()
	defer s.cc.oscoreMu.Unlock()
	observation, observed := s.cc.oscoreObservations[sharedToken]
	if !observed {
		return ""
	}
	return string(observation.context.RequestInfo().RecipientID)
}

// While a request of another OSCORE identity with the token of an observation is
// handled, a response with the token is protected for the identity whose
// request its context has, never for the other one. Without such a context, it
// is not sent, and may be written again, when it may be for either.
func TestOSCOREResponseWhileAnotherIdentityUsesToken(t *testing.T) {
	const register, cancel = 0, 1
	for _, mode := range identityTestModes(t) {
		for _, test := range []struct {
			// request is the Observe value of the request of B, and observe
			// that of the response.
			request, observe int
			context, want    string
		}{
			{register, 5, contextOfA, forA},
			{register, 5, contextOfB, forB},
			{register, 5, contextOfConn, again},
			{register, noObserve, contextOfA, forA},
			{register, noObserve, contextOfB, forB},
			{register, noObserve, contextOfConn, again},
			{cancel, 5, contextOfA, forA},
			{cancel, 5, contextOfB, again},
			{cancel, 5, contextOfConn, forA},
			{cancel, noObserve, contextOfA, forA},
			{cancel, noObserve, contextOfB, forB},
			{cancel, noObserve, contextOfConn, again},
			{noObserve, 5, contextOfA, forA},
			{noObserve, 5, contextOfB, again},
			{noObserve, 5, contextOfConn, forA},
			{noObserve, noObserve, contextOfA, forA},
			{noObserve, noObserve, contextOfB, forB},
			{noObserve, noObserve, contextOfConn, again},
		} {
			t.Run(fmt.Sprintf("%s, request Observe %d, response Observe %d, context %s", mode.name, test.request, test.observe, test.context), func(t *testing.T) {
				s := newIdentitiesScope(t)
				exchangeA := s.receive(s.a, mode.code, sharedToken, register, mode.options...)
				require.Len(t, s.written(), 1)
				var err error
				var during int
				s.handle = func(*responsewriter.ResponseWriter[*Conn], *pool.Message) {
					// The request is left unanswered.
					err = s.write(s.contextNamed(test.context), test.observe, mode.size)
					during = len(s.written())
				}
				exchangeB := s.receive(s.b, mode.code, sharedToken, test.request, mode.options...)
				switch test.want {
				case again:
					requireMayBeWrittenAgain(t, err)
					require.Equal(t, 1, during, "nothing is sent")
				case forA:
					require.NoError(t, err)
					body := s.requireFor(s.a, exchangeA, 1, mode.payloads)
					require.Equal(t, identityTestBody(mode.size)[:min(mode.size, 16*mode.payloads)], body)
				case forB:
					require.NoError(t, err)
					// Its registration, if any, is not one for Q-Block yet.
					body := s.requireFor(s.b, exchangeB, 1, 1)
					require.Equal(t, identityTestBody(mode.size)[:min(mode.size, 16)], body)
				}
				want := "a"
				switch {
				case test.want == forA && test.observe == noObserve:
					want = ""
				case test.want == forB && test.request == register && test.observe != noObserve:
					want = "b"
				}
				require.Equal(t, want, s.observer())
			})
		}
	}
}

// The observation goes on when the handler refuses the request of another
// OSCORE identity with its token, also a deregistration, and is replaced once
// the handler has registered that request.
func TestOSCOREObservationAfterRequestOfAnotherIdentity(t *testing.T) {
	for _, mode := range identityTestModes(t) {
		for _, request := range []int{0, 1, noObserve} {
			t.Run(fmt.Sprintf("%s, request with Observe %d refused", mode.name, request), func(t *testing.T) {
				s := newIdentitiesScope(t)
				exchangeA := s.receive(s.a, mode.code, sharedToken, 0, mode.options...)
				s.handle = rejectIdentityTestRequest(t)
				exchangeB := s.receive(s.b, mode.code, sharedToken, request, mode.options...)
				s.requireFor(s.b, exchangeB, 1, 1)
				requireRefusedForGood(t, s.write(s.contextNamed(contextOfB), 5, mode.size))
				count := 2
				for _, name := range []string{contextOfA, contextOfConn} {
					require.NoError(t, s.write(s.contextNamed(name), 5, mode.size))
					s.requireFor(s.a, exchangeA, count, mode.payloads)
					count += mode.payloads
				}
			})
		}
		t.Run(mode.name+", registered", func(t *testing.T) {
			s := newIdentitiesScope(t)
			s.receive(s.a, mode.code, sharedToken, 0, mode.options...)
			exchangeB := s.receive(s.b, mode.code, sharedToken, 0, mode.options...)
			for _, observe := range []int{5, noObserve} {
				requireRefusedForGood(t, s.write(s.contextNamed(contextOfA), observe, mode.size))
				require.Len(t, s.written(), 2)
			}
			require.NoError(t, s.write(s.contextNamed(contextOfB), 5, mode.size))
			s.requireFor(s.b, exchangeB, 2, mode.payloads)
		})
	}
}

// A response that was not sent for want of its context is sent once it is
// written with that of the registration, and to the observer without it once
// the other request is answered.
func TestOSCOREAmbiguousResponseWrittenAgain(t *testing.T) {
	for _, mode := range identityTestModes(t) {
		t.Run(mode.name, func(t *testing.T) {
			s := newIdentitiesScope(t)
			exchangeA := s.receive(s.a, mode.code, sharedToken, 0, mode.options...)
			s.handle = func(w *responsewriter.ResponseWriter[*Conn], r *pool.Message) {
				requireMayBeWrittenAgain(t, s.write(s.cc.Context(), 5, mode.size))
				require.NoError(t, s.write(s.contextNamed(contextOfA), 5, mode.size))
				s.requireFor(s.a, exchangeA, 1, mode.payloads)
				rejectIdentityTestRequest(t)(w, r)
			}
			s.receive(s.b, mode.code, sharedToken, 0, mode.options...)
			require.NoError(t, s.write(s.cc.Context(), 6, mode.size))
			s.requireFor(s.a, exchangeA, 2+mode.payloads, mode.payloads)
		})
	}
}

// Once a request of another OSCORE identity with the token of an observation got
// a separate response, its context is that of an exchange that is over, and the
// observation goes on.
func TestOSCORESeparateResponseToAnotherIdentityKeepsObservation(t *testing.T) {
	for _, request := range []int{1, noObserve} {
		t.Run(fmt.Sprintf("Observe %d", request), func(t *testing.T) {
			s := newIdentitiesScope(t)
			exchangeA := s.receive(s.a, codes.FETCH, sharedToken, 0)
			s.handle = func(*responsewriter.ResponseWriter[*Conn], *pool.Message) {
				// The answer is left to a separate response.
			}
			exchangeB := s.receive(s.b, codes.FETCH, sharedToken, request)
			require.NoError(t, s.write(s.contextNamed(contextOfB), noObserve, 7))
			s.requireFor(s.b, exchangeB, 1, 1)
			requireRefusedForGood(t, s.write(s.contextNamed(contextOfB), 5, 7))
			require.NoError(t, s.write(s.contextNamed(contextOfA), 5, 7))
			s.requireFor(s.a, exchangeA, 2, 1)
		})
	}
}

// While a new registration of the same OSCORE identity is handled, a
// notification answers it, whatever its context.
func TestOSCOREResponseWhileSameIdentityRegistersAgain(t *testing.T) {
	for _, name := range []string{contextOfA, contextOfB, contextOfConn} {
		t.Run(name, func(t *testing.T) {
			s := newIdentitiesScope(t)
			s.receive(s.a, codes.FETCH, sharedToken, 0)
			s.handle = func(*responsewriter.ResponseWriter[*Conn], *pool.Message) {
				assert.NoError(t, s.write(s.contextNamed(name), 5, 7))
			}
			exchange := s.receive(s.a, codes.FETCH, sharedToken, 0)
			require.Equal(t, identityTestBody(7), s.requireFor(s.a, exchange, 1, 1))
		})
	}
}

// Of two requests of different OSCORE identities with one token that wait for
// their answers, the earlier one gets none, and the later one gets one written
// with its context.
func TestOSCORETwoWaitingRequestsOfDifferentIdentities(t *testing.T) {
	unanswered := func(*responsewriter.ResponseWriter[*Conn], *pool.Message) {
		// The answer is left to a separate response.
	}
	s := newIdentitiesScope(t)
	s.handle = unanswered
	s.receive(s.a, codes.FETCH, sharedToken, noObserve)
	s.handle = unanswered
	exchangeB := s.receive(s.b, codes.FETCH, sharedToken, noObserve)
	requireMayBeWrittenAgain(t, s.write(s.cc.Context(), noObserve, 7))
	requireRefusedForGood(t, s.write(s.contextNamed(contextOfA), noObserve, 7))
	require.Empty(t, s.written())
	require.NoError(t, s.write(s.contextNamed(contextOfB), noObserve, 7))
	s.requireFor(s.b, exchangeB, 0, 1)
}

// A late notification of an observation that ended is not taken for the answer
// to a registration of another OSCORE identity with its token, while a response
// without Observe is.
func TestOSCORELateNotificationWhileAnotherIdentityRegisters(t *testing.T) {
	s := newIdentitiesScope(t)
	s.receive(s.a, codes.FETCH, sharedToken, 0)
	s.cc.CancelObservation(message.Token(sharedToken))
	s.handle = func(*responsewriter.ResponseWriter[*Conn], *pool.Message) {
		requireMayBeWrittenAgain(t, s.write(s.cc.Context(), 5, 7))
		requireRefusedForGood(t, s.write(s.contextNamed(contextOfA), 5, 7))
		assert.Len(t, s.written(), 1)
		assert.NoError(t, s.write(s.cc.Context(), noObserve, 7))
	}
	exchangeB := s.receive(s.b, codes.FETCH, sharedToken, 0)
	s.requireFor(s.b, exchangeB, 1, 1)
}

// The blocks of a notification written while another OSCORE identity registers
// with the token are served to the observer only.
func TestOSCOREBlocksOfNotificationWhileAnotherIdentityRegisters(t *testing.T) {
	block, err := blockwise.EncodeBlockOption(blockwise.SZX16, 1, false)
	require.NoError(t, err)
	next := pool.NewMessage(context.Background())
	next.SetOptionUint32(message.Block2, block)
	value, err := next.Options().GetBytes(message.Block2)
	require.NoError(t, err)
	second := message.Option{ID: message.Block2, Value: value}
	for _, observe := range []int{5, noObserve} {
		t.Run(fmt.Sprintf("Observe %d", observe), func(t *testing.T) {
			s := newIdentitiesScope(t)
			s.receive(s.a, codes.FETCH, sharedToken, 0)
			s.handle = func(w *responsewriter.ResponseWriter[*Conn], r *pool.Message) {
				require.NoError(t, s.write(s.contextNamed(contextOfA), observe, 40))
				rejectIdentityTestRequest(t)(w, r)
			}
			s.receive(s.b, codes.FETCH, sharedToken, 0)
			require.Len(t, s.written(), 3)
			handled := len(s.received)
			refused := s.requireFor(s.b, s.receive(s.b, codes.FETCH, "u", noObserve, second), 3, 1)
			require.Empty(t, refused)
			rest := s.requireFor(s.a, s.receive(s.a, codes.FETCH, "v", noObserve, second), 4, 1)
			require.Equal(t, identityTestBody(40)[16:32], rest)
			require.Len(t, s.received, handled)
		})
	}
}

// A final notification that is not sent leaves its observation registered, or,
// when the record of its token is gone by then, tells that the observation has
// ended: later notifications are refused.
func TestOSCOREFinalNotificationNotSentRecordGone(t *testing.T) {
	for _, mode := range identityTestModes(t) {
		for _, gone := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s, gone %t", mode.name, gone), func(t *testing.T) {
				s := newIdentitiesScope(t)
				exchange := s.receive(s.a, mode.code, sharedToken, 0, mode.options...)
				err := s.writeNotSent(noObserve, mode.size, func() {
					s.cc.oscoreMu.Lock()
					defer s.cc.oscoreMu.Unlock()
					assert.NotContains(t, s.cc.oscoreObservations, sharedToken)
					if gone {
						s.cc.protectedTokensLocked().Expire(time.Now().Add(2 * ExchangeLifetime))
					}
				})
				before := len(s.written())
				if gone {
					requireRefusedForGood(t, err)
					mode.requireObservationEnded(t, s.write(s.contextNamed(contextOfA), 5, mode.size))
					require.Len(t, s.written(), before)
					return
				}
				var notSent *client.RequestNotSentError
				require.ErrorAs(t, err, &notSent)
				require.NotErrorIs(t, err, oscore.ErrOSCORERequired)
				require.NoError(t, s.write(s.contextNamed(contextOfA), 5, mode.size))
				s.requireFor(s.a, exchange, before, mode.payloads)
			})
		}
	}
}

// writeNotSent writes a response of the first request that the transport does not send,
// after it called written.
func (s *identitiesScope) writeNotSent(observe, size int, written func()) error {
	s.session.mu.Lock()
	s.session.writeHook = func(*pool.Message) { written() }
	s.session.mu.Unlock()
	s.session.setWriteError(&client.RequestNotSentError{Err: context.DeadlineExceeded})
	defer func() {
		s.session.mu.Lock()
		s.session.writeHook, s.session.writeErr = nil, nil
		s.session.mu.Unlock()
	}()
	return s.write(s.contextNamed(contextOfA), observe, size)
}

// A notification is not sent when the observation is replaced by that of
// another OSCORE identity while it is protected.
func TestOSCOREObservationOfAnotherIdentityDuringProtection(t *testing.T) {
	const key = "t"
	peer, server, processor, store := newNotSentTestContextsWithStore(t)
	registration, _ := notSentTestRegistration(t, peer, server)
	another, _ := notSentTestRegistration(t, newIdentityTestContext(t, "b", "server"), newIdentityTestContext(t, "server", "b"))
	cc := &Conn{oscoreProcessor: processor, oscoreObservations: map[string]udpOSCORERequestContext{}}
	register := func(binding udpOSCORERequestContext) {
		cc.oscoreMu.Lock()
		defer cc.oscoreMu.Unlock()
		cc.storeObservationLocked(key, binding)
	}
	register(registration.binding)
	store.setHook(func() { register(another.binding) })
	notification := newNotSentTestResponse(3)
	_, err := cc.protectObservationResponse(notification)
	require.ErrorIs(t, err, observationidentity.ErrAmbiguousToken)
	require.NotErrorIs(t, err, oscore.ErrOSCORERequired)
	require.False(t, notification.HasOption(message.OSCORE))
}

// A request of another OSCORE identity that was answered, or a request of the
// observer itself, does not make a late notification of an observation that
// ended, written without the context of its registration, one for a later
// registration of that identity.
func TestOSCORELateNotificationAfterAnsweredRequests(t *testing.T) {
	const cancel, deregister, refused, final = "canceled", "deregistered", "canceled during a refused registration", "final notification"
	for _, end := range []string{cancel, deregister, refused, final} {
		for _, between := range []string{"", "a", "b", "ab", "ba", "bb", "B", "Bb"} {
			t.Run(fmt.Sprintf("%s, requests %q answered", end, between), func(t *testing.T) {
				s := newIdentitiesScope(t)
				s.receive(s.a, codes.FETCH, sharedToken, 0)
				switch end {
				case cancel:
					s.cc.CancelObservation(message.Token(sharedToken))
				case deregister:
					s.receive(s.a, codes.FETCH, sharedToken, 1)
				case refused:
					s.handle = func(w *responsewriter.ResponseWriter[*Conn], r *pool.Message) {
						s.cc.CancelObservation(message.Token(sharedToken))
						rejectIdentityTestRequest(t)(w, r)
					}
					s.receive(s.b, codes.FETCH, sharedToken, 0)
				case final:
					require.NoError(t, s.write(s.contextNamed(contextOfA), noObserve, 7))
				}
				for _, name := range between {
					s.handle = rejectIdentityTestRequest(t)
					// B is a deregistration.
					observe := map[bool]int{false: noObserve, true: 1}[name == 'B']
					s.receive(map[rune]*oscore.Context{'a': s.a, 'b': s.b, 'B': s.b}[name], codes.FETCH, sharedToken, observe)
				}
				before := len(s.written())
				s.handle = func(*responsewriter.ResponseWriter[*Conn], *pool.Message) {
					requireMayBeWrittenAgain(t, s.write(s.cc.Context(), 5, 7))
					require.Len(t, s.written(), before)
				}
				s.receive(s.b, codes.FETCH, sharedToken, 0)
				// The observer itself still gets it for its own registration.
				s.handle = func(*responsewriter.ResponseWriter[*Conn], *pool.Message) {
					// The answer is left to a separate response.
				}
				last := len(s.received)
				exchange := s.receive(s.b, codes.FETCH, sharedToken, 0)
				require.NoError(t, s.write(s.received[last], 5, 7))
				s.requireFor(s.b, exchange, before, 1)
			})
		}
	}
}

// A separate response without the context of its request is not taken for the
// answer to a later request of another OSCORE identity, also once other requests
// of that identity were answered.
func TestOSCORESeparateResponseAfterRequestOfAnotherIdentityAnswered(t *testing.T) {
	leave := func(*responsewriter.ResponseWriter[*Conn], *pool.Message) {
		// The answer is left to a separate response.
	}
	s := newIdentitiesScope(t)
	s.handle = leave
	s.receive(s.a, codes.FETCH, sharedToken, noObserve)
	s.handle = rejectIdentityTestRequest(t)
	s.receive(s.b, codes.FETCH, sharedToken, noObserve)
	s.handle = leave
	exchangeB := s.receive(s.b, codes.FETCH, sharedToken, noObserve)
	requireMayBeWrittenAgain(t, s.write(s.cc.Context(), noObserve, 7))
	require.Len(t, s.written(), 1)
	require.NoError(t, s.write(s.received[2], noObserve, 7))
	s.requireFor(s.b, exchangeB, 1, 1)
	// The first client reuses the token: its earlier request is over.
	s.handle = leave
	exchangeA := s.receive(s.a, codes.FETCH, sharedToken, noObserve)
	require.NoError(t, s.write(s.cc.Context(), noObserve, 7))
	s.requireFor(s.a, exchangeA, 2, 1)
	// So the token is that of the next client only.
	s.handle = leave
	exchangeB = s.receive(s.b, codes.FETCH, sharedToken, noObserve)
	require.NoError(t, s.write(s.cc.Context(), noObserve, 7))
	s.requireFor(s.b, exchangeB, 3, 1)
}

// The observation of a registration whose response was not sent is one that
// ended: a late notification of it is not taken for one of a later registration
// of another OSCORE identity.
func TestOSCORELateNotificationAfterRegistrationNotAnswered(t *testing.T) {
	leave := func(*responsewriter.ResponseWriter[*Conn], *pool.Message) {
		// The answer is left to a separate response.
	}
	s := newIdentitiesScope(t)
	s.handle = leave
	s.receive(s.a, codes.FETCH, sharedToken, 0)
	require.Error(t, s.writeNotSent(4, 7, func() {}))
	require.Empty(t, s.observer())
	require.NoError(t, s.write(s.received[0], noObserve, 7))
	s.handle = rejectIdentityTestRequest(t)
	s.receive(s.b, codes.FETCH, sharedToken, noObserve)
	s.handle = leave
	exchange := s.receive(s.b, codes.FETCH, sharedToken, 0)
	before := len(s.written())
	requireMayBeWrittenAgain(t, s.write(s.cc.Context(), 5, 7))
	require.NoError(t, s.write(s.received[2], 5, 7))
	s.requireFor(s.b, exchange, before, 1)
}

// A client that sends its request again, once the observation of another OSCORE
// identity with the token that it came during was canceled, does not get a
// response written without the context of its request either.
func TestOSCORERequestAgainAfterObservationOfAnotherIdentity(t *testing.T) {
	s := newIdentitiesScope(t)
	s.receive(s.a, codes.FETCH, sharedToken, 0)
	leave := func(*responsewriter.ResponseWriter[*Conn], *pool.Message) {
		// The answer is left to a separate response.
	}
	s.handle = leave
	s.receive(s.b, codes.FETCH, sharedToken, noObserve)
	s.cc.CancelObservation(message.Token(sharedToken))
	s.handle = leave
	exchange := s.receive(s.b, codes.FETCH, sharedToken, noObserve)
	before := len(s.written())
	requireMayBeWrittenAgain(t, s.write(s.cc.Context(), noObserve, 7))
	require.NoError(t, s.write(s.received[2], noObserve, 7))
	s.requireFor(s.b, exchange, before, 1)
}

// A separate response to a deregistration of a Q-Block observation, or to a
// later request with its token, answers that request, while a late notification
// is refused.
func TestOSCOREQBlockSeparateResponseAfterObservation(t *testing.T) {
	block := identityTestModes(t)[3].options
	for _, test := range []struct {
		name string
		// deregistered tells that a deregistration was answered before the
		// request, which has the Observe value observe.
		deregistered bool
		observe      int
		// response is the Observe value of the separate response.
		response int
	}{
		{name: "to the deregistration", observe: 1, response: noObserve},
		{name: "to a later registration", deregistered: true, observe: 0, response: 5},
		{name: "refusal of a later registration", deregistered: true, observe: 0, response: noObserve},
	} {
		t.Run(test.name, func(t *testing.T) {
			s := newIdentitiesScope(t)
			s.receive(s.a, codes.GET, sharedToken, 0, block...)
			if test.deregistered {
				s.receive(s.a, codes.GET, sharedToken, 1, block...)
			}
			before, request := len(s.written()), len(s.received)
			s.handle = func(*responsewriter.ResponseWriter[*Conn], *pool.Message) {
				// The answer is left to a separate response.
			}
			options := block
			if test.deregistered {
				// With Q-Block2 it would be served from the retained body.
				options = nil
			}
			exchange := s.receive(s.a, codes.GET, sharedToken, test.observe, options...)
			require.Len(t, s.received, request+1)
			if test.observe == 1 {
				err := s.write(s.contextNamed(contextOfA), 5, 7)
				require.ErrorIs(t, err, blockwise.ErrQBlockObservationCanceled)
				requireRefusedForGood(t, err)
			}
			require.NoError(t, s.write(s.received[request], test.response, 7))
			s.requireFor(s.a, exchange, before, 1)
		})
	}
}

// A Reset to a Q-Block notification ends its observation also after another
// OSCORE identity sent an Observe request with the token, unless that request
// replaced the observation, which then stays.
func TestOSCOREQBlockResetAfterRequestOfAnotherIdentity(t *testing.T) {
	block := identityTestModes(t)[3].options
	for _, test := range []struct {
		name     string
		observe  int
		accepted bool
	}{
		{name: "registration refused", observe: 0},
		{name: "deregistration of another identity", observe: 1},
		{name: "registration accepted", observe: 0, accepted: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			s := newIdentitiesScope(t)
			s.receive(s.a, codes.GET, sharedToken, 0, block...)
			require.NoError(t, s.write(s.contextNamed(contextOfA), 5, 7))
			notification := s.written()[1]
			observer := contextOfB
			if !test.accepted {
				observer = contextOfA
				s.handle = rejectIdentityTestRequest(t)
			}
			s.receive(s.b, codes.GET, sharedToken, test.observe, block...)
			s.reset(notification)
			err := s.write(s.contextNamed(observer), 6, 7)
			if test.accepted {
				require.NoError(t, err)
				return
			}
			require.ErrorIs(t, err, blockwise.ErrQBlockObservationCanceled)
			requireRefusedForGood(t, err)
		})
	}
}

// A notification that is being written for the observation of one OSCORE
// identity is not sent to another one that registers with the token while its
// body is read, whatever the context of the notification.
func TestOSCORENotificationWhileAnotherIdentityRegisters(t *testing.T) {
	const current, earlier, conn = "current registration", "earlier registration", "connection"
	for _, mode := range append(identityTestModes(t), identityTestMode{name: "GET in blocks", code: codes.GET, size: 40}) {
		for _, name := range []string{current, earlier, conn} {
			for _, final := range []bool{false, true} {
				t.Run(fmt.Sprintf("%s, context of the %s, final %v", mode.name, name, final), func(t *testing.T) {
					testNotificationWhileAnotherIdentityRegisters(t, mode, final, func(s *identitiesScope) context.Context {
						return map[string]context.Context{current: s.received[1], earlier: s.received[0], conn: s.cc.Context()}[name]
					})
				})
			}
		}
	}
}

func testNotificationWhileAnotherIdentityRegisters(t *testing.T, mode identityTestMode, final bool, contextOf func(*identitiesScope) context.Context) {
	t.Helper()
	observe := 5
	if final {
		observe = noObserve
	}
	for _, sized := range []bool{false, true} {
		s := newIdentitiesScope(t)
		s.receive(s.a, mode.code, sharedToken, 0, mode.options...)
		s.receive(s.a, mode.code, sharedToken, 0, append([]message.Option{{ID: message.ETag, Value: []byte{1}}}, mode.options...)...)
		written := 0
		register := func() {
			s.receive(s.b, codes.FETCH, sharedToken, 0)
			written = len(s.written())
		}
		body := &hookedBody{ReadSeeker: bytes.NewReader(identityTestBody(mode.size)), hook: register}
		if sized {
			body.hook, body.sizeHook = nil, register
		}
		resp := s.newResponse(contextOf(s), observe, mode.size)
		resp.SetBody(body)
		err := s.cc.WriteMessage(resp)
		s.cc.ReleaseMessage(resp)
		var notSent *client.RequestNotSentError
		require.ErrorAs(t, err, &notSent)
		require.NotZero(t, written, "it was registered")
		require.Len(t, s.written(), written)
		require.Equal(t, "b", s.observer())
	}
}

// The payloads of a Q-Block notification that follow the first one are not sent
// to another OSCORE identity that registers with the token meanwhile.
func TestOSCOREQBlockNotificationWhileAnotherIdentityRegisters(t *testing.T) {
	block := identityTestModes(t)[3].options
	for _, name := range []string{contextOfA, contextOfConn} {
		for _, options := range [][]message.Option{nil, block} {
			t.Run(fmt.Sprintf("%s, options %v", name, len(options)), func(t *testing.T) {
				s := newIdentitiesScope(t)
				s.receive(s.a, codes.GET, sharedToken, 0, block...)
				// It takes the registration out of the context.
				s.receive(s.a, codes.GET, sharedToken, 0, append([]message.Option{{ID: message.ETag, Value: []byte{1}}}, block...)...)
				before := len(s.written())
				s.session.mu.Lock()
				s.session.writeHook = func(*pool.Message) {
					s.session.mu.Lock()
					s.session.writeHook = nil
					s.session.mu.Unlock()
					s.receive(s.b, codes.GET, sharedToken, 0, options...)
				}
				s.session.mu.Unlock()
				// The first payload may have been sent.
				_ = s.write(s.contextNamed(name), 5, 90)
				require.Never(t, func() bool { return len(s.written()) != before+2 }, 50*time.Millisecond, 5*time.Millisecond)
				require.Len(t, s.received, 3)
				require.Equal(t, "b", s.observer())
			})
		}
	}
}

// An accepted registration without Q-Block, of either OSCORE identity or
// without OSCORE, replaces a Q-Block observation with the token: a late Reset to
// a notification of that one does not cancel the new observation, whose
// notifications are sent without Q-Block. A refused one leaves the Q-Block
// observation as it is.
func TestQBlockObservationReplacedWithoutQBlock(t *testing.T) {
	const a, b, unprotected = "a", "b", "without OSCORE"
	for _, test := range []struct {
		first, second     string
		separate, refused bool
		// observe and otherToken tell of a refusal with the Observe option,
		// and of an answer to another exchange.
		observe, otherToken bool
		// suppressed tells of a refusal that No-Response suppresses.
		suppressed bool
	}{
		{first: a, second: b},
		{first: a, second: a},
		{first: a, second: b, separate: true},
		{first: a, second: a, separate: true},
		{first: a, second: b, refused: true},
		{first: a, second: b, separate: true, refused: true},
		{first: unprotected, second: unprotected},
		{first: unprotected, second: unprotected, separate: true},
		{first: unprotected, second: unprotected, refused: true},
		{first: unprotected, second: unprotected, refused: true, observe: true},
		{first: unprotected, second: unprotected, refused: true, otherToken: true},
		{first: unprotected, second: unprotected, refused: true, suppressed: true},
	} {
		t.Run(fmt.Sprintf("%+v", test), func(t *testing.T) {
			s := newIdentitiesScope(t)
			peers := map[string]*oscore.Context{a: s.a, b: s.b}
			if test.first == unprotected {
				s.cc.oscoreProcessor = nil
			}
			s.register(peers[test.first], identityTestModes(t)[3].options...)
			require.NoError(t, s.write(s.received[0], 5, 7))
			notification := s.written()[1]
			s.handle = identityTestHandler(t, test.separate, test.refused, test.observe, test.otherToken)
			var noResponse []message.Option
			if test.suppressed {
				noResponse = append(noResponse, message.Option{ID: message.NoResponse, Value: []byte{26}})
			}
			exchange := s.register(peers[test.second], noResponse...)
			if test.refused {
				s.refuseSeparately(test.separate)
				s.requireQBlockObservation()
				return
			}
			if test.separate {
				require.NoError(t, s.write(s.received[1], 1, 7))
				s.requireWithoutQBlock(peers[test.second], exchange)
			}
			s.reset(notification)
			before := len(s.written())
			require.NoError(t, s.write(s.received[1], 6, 7))
			require.Len(t, s.written(), before+1)
			s.requireWithoutQBlock(peers[test.second], exchange)
			require.Equal(t, map[string]string{a: a, b: b}[test.second], s.observer())
		})
	}
}

// A registration with Q-Block that comes while an earlier one without Q-Block is
// answered is not ended once the latter was accepted, nor is its cancellation
// forgotten.
func TestQBlockObservationReplacesOneBeingAnswered(t *testing.T) {
	const a, b, unprotected = "a", "b", "without OSCORE"
	block := identityTestModes(t)[3].options
	for _, test := range []struct {
		first, second             string
		replaced, separate, reset bool
	}{
		{first: a, second: a, separate: true},
		{first: a, second: b, separate: true},
		{first: a, second: a, separate: true, replaced: true},
		{first: a, second: a},
		{first: a, second: b},
		{first: unprotected, second: unprotected},
		{first: unprotected, second: unprotected, replaced: true},
		{first: unprotected, second: unprotected, replaced: true, separate: true},
		{first: unprotected, second: unprotected, reset: true},
		{first: unprotected, second: unprotected, replaced: true, separate: true, reset: true},
	} {
		t.Run(fmt.Sprintf("%+v", test), func(t *testing.T) {
			s := newIdentitiesScope(t)
			peers := map[string]*oscore.Context{a: s.a, b: s.b}
			if test.first == unprotected {
				s.cc.oscoreProcessor = nil
			}
			if test.replaced {
				s.register(peers[test.first], block...)
			}
			registerAgain := func() {
				s.register(peers[test.second], append([]message.Option{{ID: message.ETag, Value: []byte{1}}}, block...)...)
				if test.reset {
					require.NoError(t, s.write(s.cc.Context(), 4, 7))
					s.reset(s.written()[len(s.written())-1])
				}
			}
			if test.separate {
				s.handle = identityTestHandler(t, true, false, false, false)
				s.register(peers[test.first])
				s.session.mu.Lock()
				s.session.writeHook = func(*pool.Message) {
					s.session.mu.Lock()
					s.session.writeHook = nil
					s.session.mu.Unlock()
					registerAgain()
				}
				s.session.mu.Unlock()
				require.NoError(t, s.write(s.received[len(s.received)-1], 1, 7))
			} else {
				s.handle = func(w *responsewriter.ResponseWriter[*Conn], r *pool.Message) {
					registerAgain()
					acceptIdentityTestRegistration(t)(w, r)
				}
				s.register(peers[test.first])
			}
			if test.reset {
				require.ErrorIs(t, s.write(s.cc.Context(), 5, 7), blockwise.ErrQBlockObservationCanceled)
				return
			}
			// Only the Q-Block engine takes the Reset for a cancellation.
			require.NoError(t, s.write(s.received[len(s.received)-1], 5, 7))
			s.reset(s.written()[len(s.written())-1])
			require.ErrorIs(t, s.write(s.received[len(s.received)-1], 6, 7), blockwise.ErrQBlockObservationCanceled)
		})
	}
}

// identityTestHandler returns the handler of a registration, which accepts it
// unless it is refused or left to a separate response.
func identityTestHandler(t *testing.T, separate, refused, observe, otherToken bool) func(*responsewriter.ResponseWriter[*Conn], *pool.Message) {
	return func(w *responsewriter.ResponseWriter[*Conn], r *pool.Message) {
		switch {
		case separate:
			return
		case refused && !otherToken:
			rejectIdentityTestRequest(t)(w, r)
		default:
			acceptIdentityTestRegistration(t)(w, r)
		}
		if observe {
			w.Message().SetObserve(1)
		}
		if otherToken {
			w.Message().SetToken(message.Token("other"))
		}
	}
}

// requireWithoutQBlock requires that the last message is a notification for the
// exchange of peer, if not nil, without Q-Block.
func (s *identitiesScope) requireWithoutQBlock(peer *oscore.Context, exchange oscore.Exchange) {
	s.t.Helper()
	written := s.written()
	msg, err := udpPoolMessageToOSCOREMessage(written[len(written)-1])
	require.NoError(s.t, err)
	if peer != nil {
		msg, err = peer.UnprotectResponse(msg, exchange)
		require.NoError(s.t, err)
	}
	require.True(s.t, msg.Options.HasOption(message.Observe))
	require.False(s.t, msg.Options.HasOption(message.QBlock2))
}

// A deregistration of another OSCORE identity leaves the Q-Block observation of
// the token as it is, even if its response has Observe.
func TestQBlockObservationKeptByDeregistrationOfAnotherIdentity(t *testing.T) {
	s := newIdentitiesScope(t)
	s.receive(s.a, codes.GET, sharedToken, 0, identityTestModes(t)[3].options...)
	s.handle = acceptIdentityTestRegistration(t)
	s.receive(s.b, codes.GET, sharedToken, 1)
	s.requireQBlockObservation()
}

// refuseSeparately refuses the last request in a separate response, if separate.
func (s *identitiesScope) refuseSeparately(separate bool) {
	s.t.Helper()
	if !separate {
		return
	}
	resp := s.newResponse(s.received[len(s.received)-1], noObserve, 0)
	defer s.cc.ReleaseMessage(resp)
	resp.SetCode(codes.NotFound)
	require.NoError(s.t, s.cc.WriteMessage(resp))
}

// A response with Observe for another OSCORE identity that answers no waiting
// request leaves the Q-Block observation of the token as it is.
func TestQBlockObservationKeptByResponseToAnotherIdentity(t *testing.T) {
	s := newIdentitiesScope(t)
	s.receive(s.a, codes.GET, sharedToken, 0, identityTestModes(t)[3].options...)
	s.receive(s.b, codes.GET, "other", noObserve)
	resp := s.newResponse(s.received[1], 1, 7)
	defer s.cc.ReleaseMessage(resp)
	written := false
	require.NoError(t, s.cc.blockWise.WriteMessage(resp, blockwise.SZX16, 1024, s.cc.peerEndpoint(), func(*pool.Message) error {
		written = true
		return nil
	}))
	require.True(t, written)
	s.requireQBlockObservation()
}

// requireQBlockObservation requires that the first request still observes the
// resource, until it rejects a notification.
func (s *identitiesScope) requireQBlockObservation() {
	s.t.Helper()
	require.NoError(s.t, s.write(s.received[0], 6, 7))
	s.reset(s.written()[len(s.written())-1])
	require.ErrorIs(s.t, s.write(s.received[0], 7, 7), blockwise.ErrQBlockObservationCanceled)
}

// register lets the server handle a registration of peer, or one without OSCORE
// if that is nil.
func (s *identitiesScope) register(peer *oscore.Context, options ...message.Option) oscore.Exchange {
	s.t.Helper()
	if peer != nil {
		return s.receive(peer, codes.GET, sharedToken, 0, options...)
	}
	request := s.cc.AcquireMessage(s.cc.Context())
	request.SetCode(codes.GET)
	request.SetToken(message.Token(sharedToken))
	require.NoError(s.t, request.SetPath("/observe"))
	request.SetObserve(0)
	for _, option := range options {
		request.SetOptionBytes(option.ID, option.Value)
	}
	request.SetType(message.NonConfirmable)
	request.SetMessageID(s.cc.GetMessageID())
	s.cc.ProcessReceivedMessage(request)
	return oscore.Exchange{}
}

// reset lets the server get a Reset to notification.
func (s *identitiesScope) reset(notification *pool.Message) {
	reset := s.cc.AcquireMessage(s.cc.Context())
	defer s.cc.ReleaseMessage(reset)
	reset.SetCode(codes.Empty)
	reset.SetType(message.Reset)
	reset.SetMessageID(notification.MessageID())
	s.cc.handleQNotificationAcknowledgement(reset)
}

// A response that may have been for either identity when its write started stays
// refused, also once the token belongs to one of them only.
func TestOSCOREResponseRefusedWhenItsWriteStarted(t *testing.T) {
	s := newIdentitiesScope(t)
	s.receive(s.a, codes.FETCH, sharedToken, 0)
	s.handle = func(*responsewriter.ResponseWriter[*Conn], *pool.Message) {
		// The answer is left to a separate response.
	}
	s.receive(s.b, codes.FETCH, sharedToken, 0)
	resp := s.newResponse(s.cc.Context(), 5, 7)
	defer s.cc.ReleaseMessage(resp)
	defer s.cc.withObservationRequestInfo(resp)()
	require.NoError(t, s.write(s.contextNamed(contextOfB), noObserve, 7))
	requireMayBeWrittenAgain(t, s.cc.checkAnsweredRequest(resp))
	_, err := s.cc.protectObservationResponse(resp)
	require.ErrorIs(t, err, observationidentity.ErrAmbiguousToken)
	require.Equal(t, "a", s.observer())
}
