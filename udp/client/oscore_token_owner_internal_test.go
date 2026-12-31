package client

import (
	"bytes"
	"context"
	"fmt"
	"slices"
	"strconv"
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

const (
	registerValue   = 0
	deregisterValue = 1

	firstTestPath    = "/first"
	secondTestPath   = "/second"
	firstTestPayload = "query"
	// firstTestBlock is the first block of a longer payload.
	firstTestBlock = "0123456789abcdef"
)

// tokenTestRequest is a request with the shared token.
type tokenTestRequest struct {
	name    string
	peer    string
	path    string
	payload string
	options []message.Option
}

// firstTokenTestRequest is what the first observer registers for.
var firstTokenTestRequest = tokenTestRequest{peer: "a", path: firstTestPath, payload: firstTestPayload}

// otherTokenTestRequests are requests that are not for the same as
// firstTokenTestRequest.
func otherTokenTestRequests(mode identityTestMode) []tokenTestRequest {
	requests := []tokenTestRequest{
		{name: "another resource", peer: "a", path: secondTestPath, payload: firstTestPayload},
		{name: "another identity", peer: "b", path: firstTestPath, payload: firstTestPayload},
		{name: "another identity and resource", peer: "b", path: secondTestPath, payload: firstTestPayload},
	}
	if mode.code == codes.FETCH {
		requests = append(requests, tokenTestRequest{name: "another payload", peer: "a", path: firstTestPath, payload: "another query"})
	}
	return requests
}

func (s *identitiesScope) peerOf(request tokenTestRequest) *oscore.Context {
	if request.peer == "b" {
		return s.b
	}
	return s.a
}

func (s *identitiesScope) send(mode identityTestMode, request tokenTestRequest, observe int) oscore.Exchange {
	s.t.Helper()
	var payload []byte
	if mode.code != codes.GET {
		payload = []byte(request.payload)
	}
	if observe == deregisterValue && s.handle == nil {
		s.handle = acceptTokenTestRequest(s.t)
	}
	return s.receiveFor(s.peerOf(request), request.path, payload, mode.code, sharedToken, observe,
		append(append([]message.Option(nil), mode.options...), request.options...)...)
}

// requireNotSent requires that write sends nothing, and returns its error.
func (s *identitiesScope) requireNotSent(write func() error) error {
	s.t.Helper()
	before := len(s.written())
	err := write()
	require.Error(s.t, err)
	require.Len(s.t, s.written(), before)
	return err
}

// requireAmbiguous requires that a notification and a final response without the
// context of a registration are not sent.
func (s *identitiesScope) requireAmbiguous(mode identityTestMode) {
	s.t.Helper()
	for _, observe := range []int{5, noObserve} {
		requireMayBeWrittenAgain(s.t, s.requireNotSent(func() error { return s.write(s.cc.Context(), observe, mode.size) }))
	}
}

// requireNotifies requires that a notification with the context ctx is sent to
// the client of request, which registered with exchange.
func (s *identitiesScope) requireNotifies(ctx context.Context, mode identityTestMode, request tokenTestRequest, exchange oscore.Exchange) {
	s.t.Helper()
	before := len(s.written())
	require.NoError(s.t, s.write(ctx, 6, mode.size))
	s.requireFor(s.peerOf(request), exchange, before, mode.payloads)
}

func acceptTokenTestRequest(t *testing.T) func(*responsewriter.ResponseWriter[*Conn], *pool.Message) {
	return func(w *responsewriter.ResponseWriter[*Conn], _ *pool.Message) {
		require.NoError(t, w.SetResponse(codes.Content, message.TextPlain, bytes.NewReader([]byte("done"))))
	}
}

// withoutTokenTestRecord is handle for a request whose record is gone.
func withoutTokenTestRecord(s *identitiesScope, handle func(*responsewriter.ResponseWriter[*Conn], *pool.Message)) func(*responsewriter.ResponseWriter[*Conn], *pool.Message) {
	return func(w *responsewriter.ResponseWriter[*Conn], r *pool.Message) {
		s.cc.oscoreMu.Lock()
		s.cc.protectedTokensLocked().Remove(oscore.ExchangeTrackerKey(r.Token()))
		s.cc.oscoreMu.Unlock()
		handle(w, r)
	}
}

func leaveTokenTestRequest(*responsewriter.ResponseWriter[*Conn], *pool.Message) {
	// The answer is left to a separate response.
}

// A registration for another resource, or of another OSCORE identity, that
// replaced an observation with its token does not get what the application
// writes without the context of a registration: it may be for the observer
// before. With its context, a notification goes to its own observer only.
func TestOSCORETokenOfObservationTakenOver(t *testing.T) {
	for _, mode := range identityTestModes(t) {
		for _, second := range otherTokenTestRequests(mode) {
			t.Run(mode.name+", "+second.name, func(t *testing.T) {
				s := newIdentitiesScope(t)
				first := s.send(mode, firstTokenTestRequest, registerValue)
				s.handle = func(w *responsewriter.ResponseWriter[*Conn], r *pool.Message) {
					s.requireAmbiguous(mode)
					// The observation is not over yet.
					if len(mode.options) == 0 || second.peer == "b" {
						s.requireNotifies(s.received[0], mode, firstTokenTestRequest, first)
					}
					acceptIdentityTestRegistration(t)(w, r)
				}
				exchange := s.send(mode, second, registerValue)
				s.requireAmbiguous(mode)
				for _, observe := range []int{5, noObserve} {
					requireRefusedForGood(t, s.requireNotSent(func() error { return s.write(s.received[0], observe, mode.size) }))
				}
				s.requireNotifies(s.received[1], mode, second, exchange)

				// Nor is it known once the registration is refreshed.
				exchange = s.send(mode, second, registerValue)
				s.requireAmbiguous(mode)
				s.requireNotifies(s.received[2], mode, second, exchange)
				// A registration that was refreshed is still one of the observer.
				s.requireNotifies(s.received[1], mode, second, exchange)

				// The context of a request that registers nothing tells no
				// observer.
				s.handle = rejectIdentityTestRequest(t)
				s.send(identityTestMode{code: codes.POST}, second, noObserve)
				requireMayBeWrittenAgain(t, s.requireNotSent(func() error { return s.write(s.received[3], 5, mode.size) }))
			})
		}
	}
}

// A request that registers nothing leaves the observation of another request as
// it is, whatever the context of its notifications.
func TestOSCORETokenOfObservationKept(t *testing.T) {
	accept := acceptTokenTestRequest(t)
	for _, mode := range identityTestModes(t) {
		for _, second := range otherTokenTestRequests(mode) {
			for _, test := range []struct {
				name    string
				observe int
				handle  func(*responsewriter.ResponseWriter[*Conn], *pool.Message)
			}{
				{name: "registration refused", observe: registerValue, handle: rejectIdentityTestRequest(t)},
				{name: "registration declined", observe: registerValue, handle: accept},
				{name: "deregistration refused", observe: deregisterValue, handle: rejectIdentityTestRequest(t)},
				{name: "deregistration accepted", observe: deregisterValue, handle: accept},
				{name: "request answered", observe: noObserve, handle: accept},
			} {
				if second.peer == "a" && test.observe != noObserve && len(mode.options) > 0 {
					// Q-Block ends the observation of its token for a
					// request of the same client.
					continue
				}
				t.Run(mode.name+", "+second.name+", "+test.name, func(t *testing.T) {
					s := newIdentitiesScope(t)
					first := s.send(mode, firstTokenTestRequest, registerValue)
					s.handle = test.handle
					s.send(mode, second, test.observe)
					s.requireNotifies(s.received[0], mode, firstTokenTestRequest, first)
					s.requireNotifies(s.cc.Context(), mode, firstTokenTestRequest, first)
				})
			}
		}
	}
}

// A client that registers again for the same gets the notifications that are
// written without the context of its registration.
func TestOSCORETokenOfObservationRefreshed(t *testing.T) {
	again := firstTokenTestRequest
	again.options = []message.Option{{ID: message.ETag, Value: []byte{1}}}
	for _, mode := range identityTestModes(t) {
		t.Run(mode.name, func(t *testing.T) {
			s := newIdentitiesScope(t)
			s.send(mode, firstTokenTestRequest, registerValue)
			for range 3 {
				exchange := s.send(mode, again, registerValue)
				s.requireNotifies(s.cc.Context(), mode, again, exchange)
			}
			// Also after the application refused to refresh it.
			s.handle = rejectIdentityTestRequest(t)
			s.send(mode, again, registerValue)
			require.ErrorIs(t, s.requireNotSent(func() error { return s.write(s.cc.Context(), 5, mode.size) }), oscore.ErrOSCORERequired)
			exchange := s.send(mode, firstTokenTestRequest, registerValue)
			s.requireNotifies(s.cc.Context(), mode, firstTokenTestRequest, exchange)
		})
	}
}

// The observers of a token are no longer mixed up once the application knows
// that all but one of them are gone.
func TestOSCORETokenOfObservationFree(t *testing.T) {
	for _, mode := range identityTestModes(t) {
		second := otherTokenTestRequests(mode)[2]
		for _, test := range []struct {
			name      string
			ambiguous bool
			// before runs once the first observer is registered.
			before func(s *identitiesScope)
			// after runs once the second one is.
			after func(s *identitiesScope)
		}{
			{name: "deregistered", before: func(s *identitiesScope) { s.send(mode, firstTokenTestRequest, deregisterValue) }},
			{name: "deregistration refused", ambiguous: true, before: func(s *identitiesScope) {
				s.handle = rejectIdentityTestRequest(t)
				s.send(mode, firstTokenTestRequest, deregisterValue)
			}},
			{name: "canceled", before: func(s *identitiesScope) { s.cc.CancelObservation(message.Token(sharedToken)) }},
			{name: "final notification", before: func(s *identitiesScope) {
				require.NoError(s.t, s.write(s.cc.Context(), noObserve, 7))
			}},
			{name: "refresh refused", ambiguous: true, before: func(s *identitiesScope) {
				s.handle = rejectIdentityTestRequest(t)
				s.send(mode, firstTokenTestRequest, registerValue)
			}},
			{name: "refresh refused without its record", ambiguous: true, before: func(s *identitiesScope) {
				s.handle = withoutTokenTestRecord(s, rejectIdentityTestRequest(t))
				s.send(mode, firstTokenTestRequest, registerValue)
			}},
			{name: "refresh refused and canceled", before: func(s *identitiesScope) {
				s.handle = rejectIdentityTestRequest(t)
				s.send(mode, firstTokenTestRequest, registerValue)
				s.cc.CancelObservation(message.Token(sharedToken))
			}},
			{name: "refresh refused, another request answered and canceled", before: func(s *identitiesScope) {
				s.handle = rejectIdentityTestRequest(t)
				s.send(mode, firstTokenTestRequest, registerValue)
				s.handle = acceptTokenTestRequest(t)
				s.send(mode, otherTokenTestRequests(mode)[0], noObserve)
				s.cc.CancelObservation(message.Token(sharedToken))
			}},
			{name: "refreshed and canceled", before: func(s *identitiesScope) {
				s.send(mode, firstTokenTestRequest, registerValue)
				s.cc.CancelObservation(message.Token(sharedToken))
			}},
			{name: "deregistered later", after: func(s *identitiesScope) { s.send(mode, firstTokenTestRequest, deregisterValue) }},
			{name: "deregistration refused later", ambiguous: true, after: func(s *identitiesScope) {
				s.handle = rejectIdentityTestRequest(t)
				s.send(mode, firstTokenTestRequest, deregisterValue)
			}},
		} {
			t.Run(mode.name+", "+test.name, func(t *testing.T) {
				s := newIdentitiesScope(t)
				s.send(mode, firstTokenTestRequest, registerValue)
				if test.before != nil {
					test.before(s)
				}
				last := len(s.received)
				exchange := s.send(mode, second, registerValue)
				if test.after != nil {
					test.after(s)
				}
				if test.ambiguous {
					s.requireAmbiguous(mode)
				}
				if !test.ambiguous {
					s.requireNotifies(s.cc.Context(), mode, second, exchange)
				}
				s.requireNotifies(s.received[last], mode, second, exchange)
			})
		}
	}
}

// A separate response to a deregistration tells the same as one of its handler.
func TestOSCORETokenOfObservationDeregisteredSeparately(t *testing.T) {
	for _, mode := range identityTestModes(t) {
		for _, code := range []codes.Code{codes.Content, codes.Forbidden} {
			t.Run(mode.name+", "+code.String(), func(t *testing.T) {
				s := newIdentitiesScope(t)
				second := otherTokenTestRequests(mode)[0]
				s.send(mode, firstTokenTestRequest, registerValue)
				s.handle = leaveTokenTestRequest
				s.send(mode, firstTokenTestRequest, deregisterValue)
				resp := s.newResponse(s.received[1], noObserve, 7)
				resp.SetCode(code)
				require.NoError(t, s.cc.WriteMessage(resp))
				s.handle = acceptIdentityTestRegistration(t)
				exchange := s.send(mode, second, registerValue)
				if code == codes.Forbidden {
					s.requireAmbiguous(mode)
				} else {
					s.requireNotifies(s.cc.Context(), mode, second, exchange)
				}
				s.requireNotifies(s.received[2], mode, second, exchange)
			})
		}
	}
}

// A refresh may have other options than the registration, as long as they do not
// name the resource. So may a deregistration.
func TestOSCORETokenOfObservationWithTransferOptions(t *testing.T) {
	for _, id := range []message.OptionID{message.Echo, message.Size2, message.HopLimit, message.Block2} {
		for _, mode := range identityTestModes(t)[:3] {
			t.Run(mode.name+", "+id.String(), func(t *testing.T) {
				with := firstTokenTestRequest
				with.options = []message.Option{{ID: id, Value: []byte{2}}}
				for _, requests := range [][2]tokenTestRequest{{with, firstTokenTestRequest}, {firstTokenTestRequest, with}} {
					s := newIdentitiesScope(t)
					s.send(mode, requests[0], registerValue)
					exchange := s.send(mode, requests[1], registerValue)
					s.requireNotifies(s.cc.Context(), mode, firstTokenTestRequest, exchange)
					s.send(mode, requests[0], deregisterValue)
					require.ErrorIs(t, s.requireNotSent(func() error { return s.write(s.cc.Context(), 5, mode.size) }), oscore.ErrOSCORERequired)
				}
			})
		}
	}
}

// The answer to a deregistration does not tell anything of a registration that
// came after it.
func TestOSCORETokenOfObservationDeregisteredLate(t *testing.T) {
	for _, mode := range identityTestModes(t) {
		t.Run(mode.name, func(t *testing.T) {
			s := newIdentitiesScope(t)
			second := otherTokenTestRequests(mode)[2]
			s.send(mode, firstTokenTestRequest, registerValue)
			var exchange oscore.Exchange
			s.handle = func(w *responsewriter.ResponseWriter[*Conn], r *pool.Message) {
				s.send(mode, firstTokenTestRequest, registerValue)
				exchange = s.send(mode, second, registerValue)
				acceptTokenTestRequest(t)(w, r)
			}
			s.send(mode, firstTokenTestRequest, deregisterValue)
			s.requireAmbiguous(mode)
			s.requireNotifies(s.received[3], mode, second, exchange)
		})
	}
}

// The connection remembers a bounded number of earlier observers. Once there
// were more, a response needs its context, also when all of them are gone.
func TestOSCORETokenOfManyObservations(t *testing.T) {
	mode := identityTestMode{code: codes.GET, size: 7, payloads: 1}
	for _, count := range []int{5, 6} {
		t.Run(strconv.Itoa(count), func(t *testing.T) {
			s := newIdentitiesScope(t)
			requests := make([]tokenTestRequest, count)
			var exchange oscore.Exchange
			for i := range requests {
				requests[i] = tokenTestRequest{peer: "a", path: "/" + strconv.Itoa(i)}
				exchange = s.send(mode, requests[i], registerValue)
			}
			last := count - 1
			s.requireAmbiguous(mode)
			for _, request := range requests[:last] {
				s.send(mode, request, deregisterValue)
			}
			if count == 5 {
				s.requireNotifies(s.cc.Context(), mode, requests[last], exchange)
			} else {
				s.requireAmbiguous(mode)
			}
			s.requireNotifies(s.received[last], mode, requests[last], exchange)
		})
	}
}

// Once the observer that took the token over is gone, the first one may register
// again.
func TestOSCORETokenOfObservationTakenBack(t *testing.T) {
	for _, mode := range identityTestModes(t) {
		t.Run(mode.name, func(t *testing.T) {
			s := newIdentitiesScope(t)
			second := otherTokenTestRequests(mode)[2]
			s.send(mode, firstTokenTestRequest, registerValue)
			s.send(mode, second, registerValue)
			s.send(mode, second, deregisterValue)
			exchange := s.send(mode, firstTokenTestRequest, registerValue)
			s.requireNotifies(s.cc.Context(), mode, firstTokenTestRequest, exchange)
		})
	}
}

// The final notification to the later observer leaves the earlier one, which the
// application may still notify.
func TestOSCORETokenOfObservationTakenOverAfterFinalNotification(t *testing.T) {
	for _, mode := range identityTestModes(t) {
		t.Run(mode.name, func(t *testing.T) {
			s := newIdentitiesScope(t)
			second := otherTokenTestRequests(mode)[0]
			s.send(mode, firstTokenTestRequest, registerValue)
			s.send(mode, second, registerValue)
			require.NoError(t, s.write(s.received[1], noObserve, 7))
			exchange := s.send(mode, second, registerValue)
			s.requireAmbiguous(mode)
			s.requireNotifies(s.received[2], mode, second, exchange)
		})
	}
}

// A registration that waits for a separate response has an observer too, which
// a later request with its token must not take the place of.
func TestOSCORETokenOfWaitingRegistrationTakenOver(t *testing.T) {
	mode := identityTestModes(t)[0]
	for _, second := range otherTokenTestRequests(mode) {
		t.Run(second.name, func(t *testing.T) {
			s := newIdentitiesScope(t)
			s.handle = leaveTokenTestRequest
			s.send(mode, firstTokenTestRequest, registerValue)
			s.handle = leaveTokenTestRequest
			exchange := s.send(mode, second, registerValue)
			s.requireAmbiguous(mode)
			s.requireNotifies(s.received[1], mode, second, exchange)
			s.requireAmbiguous(mode)
		})
	}
	t.Run("a request that registers nothing came between", func(t *testing.T) {
		s := newIdentitiesScope(t)
		s.handle = leaveTokenTestRequest
		s.send(mode, firstTokenTestRequest, registerValue)
		second := otherTokenTestRequests(mode)[0]
		s.handle = rejectIdentityTestRequest(t)
		s.send(mode, second, noObserve)
		s.send(mode, second, registerValue)
		s.requireAmbiguous(mode)
	})
	t.Run("while another resource is observed", func(t *testing.T) {
		s := newIdentitiesScope(t)
		first := s.send(mode, firstTokenTestRequest, registerValue)
		s.handle = leaveTokenTestRequest
		s.send(mode, otherTokenTestRequests(mode)[0], registerValue)
		s.handle = rejectIdentityTestRequest(t)
		s.send(mode, firstTokenTestRequest, noObserve)
		s.requireAmbiguous(mode)
		s.requireNotifies(s.received[0], mode, firstTokenTestRequest, first)
	})
}

// A separate response without the context of its request is not sent while it may
// be the final notification of an observation of another resource. With it, the
// response does not end the observation, nor is it served to a later request for
// the observed resource.
func TestOSCORESeparateResponseWhileAnotherResourceIsObserved(t *testing.T) {
	for _, mode := range identityTestModes(t) {
		t.Run(mode.name, func(t *testing.T) {
			s := newIdentitiesScope(t)
			first := s.send(mode, firstTokenTestRequest, registerValue)
			second := otherTokenTestRequests(mode)[0]
			s.handle = leaveTokenTestRequest
			exchange := s.send(mode, second, noObserve)
			requireMayBeWrittenAgain(t, s.requireNotSent(func() error { return s.write(s.cc.Context(), noObserve, mode.size) }))
			s.requireNotifies(s.cc.Context(), mode, firstTokenTestRequest, first)
			before := len(s.written())
			require.NoError(t, s.write(s.received[1], noObserve, mode.size))
			s.requireFor(s.a, exchange, before, 1)
			s.requireNotifies(s.cc.Context(), mode, firstTokenTestRequest, first)

			handled := len(s.received)
			s.handle = rejectIdentityTestRequest(t)
			s.send(mode, firstTokenTestRequest, deregisterValue)
			require.Len(t, s.received, handled+1)
		})
	}
}

// The separate response to a request that came while a registration for another
// resource was handled is not served to a later request for that resource either.
func TestOSCORESeparateResponseAfterLateRegistration(t *testing.T) {
	for _, mode := range identityTestModes(t) {
		t.Run(mode.name, func(t *testing.T) {
			s := newIdentitiesScope(t)
			var exchange oscore.Exchange
			s.handle = func(w *responsewriter.ResponseWriter[*Conn], r *pool.Message) {
				s.handle = leaveTokenTestRequest
				exchange = s.send(mode, otherTokenTestRequests(mode)[0], noObserve)
				acceptIdentityTestRegistration(t)(w, r)
			}
			s.send(mode, firstTokenTestRequest, registerValue)
			before := len(s.written())
			require.NoError(t, s.write(s.received[1], noObserve, mode.size))
			s.requireFor(s.a, exchange, before, 1)
			before = len(s.written())
			s.handle = rejectIdentityTestRequest(t)
			exchange = s.send(mode, firstTokenTestRequest, noObserve)
			payload := s.requireFor(s.a, exchange, before, 1)
			require.False(t, len(payload) > 0 && bytes.HasPrefix(identityTestBody(mode.size), payload))
		})
	}
}

// The separate response to a request of another method does not end the FETCH
// observation with its token: the later blocks of its notifications are served.
func TestOSCOREBlocksOfFetchNotificationAfterSeparateResponse(t *testing.T) {
	mode := identityTestMode{code: codes.FETCH, size: 40, payloads: 1}
	s := newIdentitiesScope(t)
	s.send(mode, firstTokenTestRequest, registerValue)
	s.handle = leaveTokenTestRequest
	s.send(identityTestMode{code: codes.POST}, otherTokenTestRequests(mode)[0], noObserve)
	require.NoError(t, s.write(s.received[1], noObserve, 7))
	require.NoError(t, s.write(s.received[0], 5, mode.size))
	again := firstTokenTestRequest
	again.payload = ""
	again.options = []message.Option{blockTestOption(t, message.Block2, 1, false)}
	before := len(s.written())
	exchange := s.send(mode, again, noObserve)
	require.Equal(t, identityTestBody(mode.size)[16:32], s.requireFor(s.a, exchange, before, 1))
	require.Len(t, s.received, 2)
}

// A notification of an observation that is over, written with the context of the
// request that made the application notify, does not answer that request.
func TestOSCORENotificationWithContextOfWaitingRequest(t *testing.T) {
	for _, mode := range identityTestModes(t) {
		t.Run(mode.name, func(t *testing.T) {
			s := newIdentitiesScope(t)
			s.send(mode, firstTokenTestRequest, registerValue)
			s.cc.CancelObservation(message.Token(sharedToken))
			second := otherTokenTestRequests(mode)[0]
			s.handle = leaveTokenTestRequest
			exchange := s.send(mode, second, noObserve)
			requireRefusedForGood(t, s.requireNotSent(func() error { return s.write(s.received[1], 5, mode.size) }))
			before := len(s.written())
			require.NoError(t, s.write(s.received[1], noObserve, 7))
			s.requireFor(s.a, exchange, before, 1)
		})
	}
}

// The observation knows the earlier observers of its token also when the record of
// the request that replaces it is gone before its answer.
func TestOSCORETokenOfObservationTakenOverWithoutRecord(t *testing.T) {
	for _, mode := range identityTestModes(t) {
		t.Run(mode.name, func(t *testing.T) {
			s := newIdentitiesScope(t)
			s.send(mode, firstTokenTestRequest, registerValue)
			second := otherTokenTestRequests(mode)[0]
			s.handle = withoutTokenTestRecord(s, acceptIdentityTestRegistration(t))
			// The second time it refreshes its observation.
			for i := range 2 {
				exchange := s.send(mode, second, registerValue)
				s.requireAmbiguous(mode)
				s.requireNotifies(s.received[i+1], mode, second, exchange)
			}
		})
	}
}

// The response to a request for the observed resource that registers nothing is
// not taken for a notification once another request waits with the token.
func TestOSCOREResponseToSupersededRequestForObservedResource(t *testing.T) {
	for _, mode := range identityTestModes(t) {
		t.Run(mode.name, func(t *testing.T) {
			s := newIdentitiesScope(t)
			exchange := s.send(mode, firstTokenTestRequest, registerValue)
			s.handle = leaveTokenTestRequest
			// Q-Block would answer such a request with its options itself.
			plain := identityTestMode{code: mode.code}
			s.send(plain, firstTokenTestRequest, noObserve)
			require.Len(t, s.received, 2)
			s.send(mode, otherTokenTestRequests(mode)[0], noObserve)
			require.Error(t, s.requireNotSent(func() error { return s.write(s.received[1], noObserve, mode.size) }))
			// The observation goes on.
			s.requireNotifies(s.received[0], mode, firstTokenTestRequest, exchange)
		})
	}
}

// A notification whose write started for an observation is not sent to one for
// another resource that the client registers with the token meanwhile, also after
// it deregistered.
func TestOSCORETokenOfObservationTakenOverDuringWrite(t *testing.T) {
	for _, mode := range identityTestModes(t) {
		for _, deregister := range []bool{false, true} {
			name := mode.name
			if deregister {
				name += ", deregistered"
			}
			t.Run(name, func(t *testing.T) {
				s := newIdentitiesScope(t)
				s.send(mode, firstTokenTestRequest, registerValue)
				written := 0
				resp := s.newResponse(s.cc.Context(), 5, mode.size)
				defer s.cc.ReleaseMessage(resp)
				resp.SetBody(&hookedBody{ReadSeeker: bytes.NewReader(identityTestBody(mode.size)), hook: func() {
					if deregister {
						s.send(mode, firstTokenTestRequest, deregisterValue)
					}
					s.send(mode, otherTokenTestRequests(mode)[0], registerValue)
					written = len(s.written())
				}})
				require.Error(t, s.cc.WriteMessage(resp))
				require.NotZero(t, written)
				require.Len(t, s.written(), written)
			})
		}
	}
}

func blockTestOption(t *testing.T, id message.OptionID, num int64, more bool) message.Option {
	t.Helper()
	block, err := blockwise.EncodeBlockOption(blockwise.SZX16, num, more)
	require.NoError(t, err)
	msg := pool.NewMessage(context.Background())
	msg.SetOptionUint32(id, block)
	value, err := msg.Options().GetBytes(id)
	require.NoError(t, err)
	return message.Option{ID: id, Value: value}
}

// The payload of a FETCH registration that came in blocks is that of all of them:
// a registration with another one is not a refresh, even if it ends in the same
// block, and the observation goes on until the last block came.
func TestOSCORETokenOfFetchObservationInBlocks(t *testing.T) {
	mode := identityTestMode{code: codes.FETCH, size: 7, payloads: 1}
	const last = "last"
	register := func(s *identitiesScope, first, tag string, between func()) oscore.Exchange {
		request := tokenTestRequest{path: firstTestPath, payload: first}
		request.options = []message.Option{blockTestOption(t, message.Block1, 0, true), {ID: message.RequestTag, Value: []byte(tag)}}
		s.send(mode, request, registerValue)
		between()
		request.payload = last
		request.options = []message.Option{blockTestOption(t, message.Block1, 1, false), {ID: message.RequestTag, Value: []byte(tag)}}
		return s.send(mode, request, registerValue)
	}
	for _, test := range []struct {
		name, payload, tag string
		same               bool
	}{
		{name: "same payload", payload: firstTestBlock, tag: "2", same: true},
		{name: "same payload and Request-Tag", payload: firstTestBlock, tag: "1", same: true},
		{name: "another payload", payload: "fedcba9876543210", tag: "2"},
		{name: "another payload, same Request-Tag", payload: "fedcba9876543210", tag: "1"},
	} {
		t.Run(test.name, func(t *testing.T) {
			s := newIdentitiesScope(t)
			first := register(s, firstTestBlock, "1", func() {
				// Nothing is observed yet.
			})
			require.Len(t, s.received, 1)
			exchange := register(s, test.payload, test.tag, func() {
				s.requireNotifies(s.cc.Context(), mode, firstTokenTestRequest, first)
			})
			require.Len(t, s.received, 2)
			if test.same {
				s.requireNotifies(s.cc.Context(), mode, firstTokenTestRequest, exchange)
				s.requireNotifies(s.received[0], mode, firstTokenTestRequest, exchange)
			} else {
				s.requireAmbiguous(mode)
				requireRefusedForGood(t, s.requireNotSent(func() error { return s.write(s.received[0], 5, mode.size) }))
			}
			s.requireNotifies(s.received[1], mode, firstTokenTestRequest, exchange)
		})
	}
}

// qBlock1TestRequest is what sendQBlock1 asks for.
var qBlock1TestRequest = tokenTestRequest{path: firstTestPath, payload: firstTestBlock + "last"}

// sendQBlock1 sends payload num of the two Q-Block1 payloads of
// qBlock1TestRequest.
func (s *identitiesScope) sendQBlock1(num int64, observe int) oscore.Exchange {
	s.t.Helper()
	return s.sendQBlock1Of(1, num, observe)
}

// sendQBlock1Of is sendQBlock1 for the transfer with the Request-Tag tag.
func (s *identitiesScope) sendQBlock1Of(tag byte, num int64, observe int) oscore.Exchange {
	s.t.Helper()
	return s.sendQBlock1As(codes.FETCH, tag, num, observe)
}

// sendQBlock1As is sendQBlock1Of for a request with code.
func (s *identitiesScope) sendQBlock1As(code codes.Code, tag byte, num int64, observe int) oscore.Exchange {
	s.t.Helper()
	request := qBlock1TestRequest
	request.payload = firstTestBlock
	if num == 1 {
		request.payload = qBlock1TestRequest.payload[len(firstTestBlock):]
	}
	block, err := blockwise.EncodeQBlockOption(blockwise.SZX16, num, num == 0)
	require.NoError(s.t, err)
	msg := pool.NewMessage(context.Background())
	msg.SetOptionUint32(message.QBlock1, block)
	value, err := msg.Options().GetBytes(message.QBlock1)
	require.NoError(s.t, err)
	request.options = []message.Option{
		{ID: message.QBlock1, Value: value},
		{ID: message.Size1, Value: []byte{byte(len(qBlock1TestRequest.payload))}},
		{ID: message.RequestTag, Value: []byte{tag}},
	}
	return s.send(identityTestMode{code: code}, request, observe)
}

// The application does not have a registration yet while its payload arrives:
// what it writes is for the observation, also once a payload was sent again.
func TestOSCORETokenOfFetchObservationRefreshedInQBlock1(t *testing.T) {
	mode := identityTestMode{code: codes.FETCH, size: 7, payloads: 1}
	for _, observe := range []int{6, noObserve} {
		s := newIdentitiesScope(t)
		first := s.send(mode, qBlock1TestRequest, registerValue)
		for range 2 {
			s.sendQBlock1(0, registerValue)
			s.requireNotifies(s.cc.Context(), mode, qBlock1TestRequest, first)
			s.requireNotifies(s.received[0], mode, qBlock1TestRequest, first)
		}
		require.Len(t, s.received, 1)
		before := len(s.written())
		require.NoError(t, s.write(s.cc.Context(), observe, mode.size))
		s.requireFor(s.a, first, before, 1)
		s.sendQBlock1(1, registerValue)
		require.Len(t, s.received, 2)
		before = len(s.written())
		require.NoError(t, s.write(s.cc.Context(), 7, mode.size))
		require.Len(t, s.written(), before+1)
	}
}

// A response with the context of a payload of a Q-Block1 body, as Q-Block writes
// them, answers that request and not the observation, also before the whole body
// arrived.
func TestOSCOREResponseToIncompleteQBlock1Request(t *testing.T) {
	mode := identityTestMode{code: codes.FETCH, size: 7, payloads: 1}
	for _, repeated := range []bool{false, true} {
		s := newIdentitiesScope(t)
		s.send(mode, qBlock1TestRequest, registerValue)
		exchange := s.sendQBlock1(0, registerValue)
		s.cc.oscoreMu.Lock()
		_, pending := s.cc.protectedTokensLocked().Get(sharedToken, time.Now())
		s.cc.oscoreMu.Unlock()
		if repeated {
			exchange = s.sendQBlock1(0, registerValue)
		}
		ctx := context.WithValue(s.cc.Context(), udpOSCORERequestContextKey{}, pending.binding)
		before := len(s.written())
		require.NoError(t, s.write(ctx, noObserve, mode.size))
		s.requireFor(s.a, exchange, before, 1)
	}
}

// Without an observation, a response without the context of a request answers the
// request with its token, also when the client sends it again in Q-Block1.
func TestOSCOREResponseWhileRequestIsSentAgainInQBlock1(t *testing.T) {
	mode := identityTestMode{code: codes.FETCH, size: 7, payloads: 1}
	s := newIdentitiesScope(t)
	s.handle = leaveTokenTestRequest
	s.send(mode, qBlock1TestRequest, noObserve)
	exchange := s.sendQBlock1(0, noObserve)
	before := len(s.written())
	require.NoError(t, s.write(s.cc.Context(), noObserve, mode.size))
	s.requireFor(s.a, exchange, before, 1)
}

// Q-Block does not take a notification of a later registration, accepted while
// the handler of the earlier one still ran, for one of the earlier one.
func TestOSCORENotificationOfRegistrationAcceptedMeanwhile(t *testing.T) {
	for _, mode := range identityTestModes(t)[3:] {
		for _, plain := range []bool{false, true} {
			s := newIdentitiesScope(t)
			second, secondMode := otherTokenTestRequests(mode)[0], mode
			if plain {
				secondMode.options = nil
			}
			var exchange oscore.Exchange
			s.handle = func(w *responsewriter.ResponseWriter[*Conn], r *pool.Message) {
				exchange = s.send(secondMode, second, registerValue)
				acceptIdentityTestRegistration(t)(w, r)
			}
			s.send(mode, firstTokenTestRequest, registerValue)
			before := len(s.written())
			require.NoError(t, s.write(s.received[1], 6, mode.size))
			s.requireFor(s.a, exchange, before, 1)

			// The resource of the earlier one is read from the application.
			before = len(s.written())
			s.handle = rejectIdentityTestRequest(t)
			exchange = s.send(mode, firstTokenTestRequest, noObserve)
			payload := s.requireFor(s.a, exchange, before, 1)
			require.False(t, len(payload) > 0 && bytes.HasPrefix(identityTestBody(mode.size), payload))
		}
	}
}

// The application is not told of a deregistration that block-wise answers with
// the next block of a response that it has: it may go on to notify the observer.
func TestOSCORETokenOfObservationDeregisteredWithinTransfer(t *testing.T) {
	for _, code := range []codes.Code{codes.GET, codes.FETCH} {
		t.Run(code.String(), func(t *testing.T) {
			mode := identityTestMode{code: code, size: 40, payloads: 1}
			s := newIdentitiesScope(t)
			second := otherTokenTestRequests(mode)[2]
			answer := func(w *responsewriter.ResponseWriter[*Conn], _ *pool.Message) {
				require.NoError(t, w.SetResponse(codes.Content, message.TextPlain, bytes.NewReader(identityTestBody(mode.size)),
					message.Option{ID: message.Observe, Value: []byte{1}}))
			}
			s.handle = answer
			s.send(mode, firstTokenTestRequest, registerValue)
			next := firstTokenTestRequest
			next.options = []message.Option{blockTestOption(t, message.Block2, 1, false)}
			if code == codes.GET {
				// The application writes the next block of a GET response again.
				s.handle = answer
				s.send(mode, next, registerValue)
			}
			handled, before := len(s.received), len(s.written())
			exchange := s.send(mode, next, deregisterValue)
			require.Equal(t, identityTestBody(mode.size)[16:32], s.requireFor(s.a, exchange, before, 1))
			require.Len(t, s.received, handled, "the application does not get the deregistration")
			s.handle = nil
			exchange = s.send(mode, second, registerValue)
			s.requireAmbiguous(mode)
			s.requireNotifies(s.received[handled], mode, second, exchange)
		})
	}
}

// A deregistration of which the client sends a payload again before the
// application answers it separately ends the registration as any other one.
func TestOSCOREDeregistrationSentAgainInQBlock1BeforeAnswer(t *testing.T) {
	mode := identityTestMode{code: codes.FETCH, size: 7, payloads: 1}
	second := otherTokenTestRequests(mode)[0]
	s := newIdentitiesScope(t)
	s.send(mode, qBlock1TestRequest, registerValue)
	s.sendQBlock1(0, deregisterValue)
	s.handle = leaveTokenTestRequest
	s.sendQBlock1(1, deregisterValue)
	received := len(s.received)
	s.sendQBlock1(1, deregisterValue)
	s.handle = nil
	require.Len(t, s.received, received)
	require.NoError(t, s.write(s.received[received-1], noObserve, mode.size))
	exchange := s.send(mode, second, registerValue)
	s.requireNotifies(s.cc.Context(), mode, second, exchange)
}

// Nor is it told of a payload of a deregistration that the client sends again once
// it registered anew: that registration may still be notified, also after another
// one replaced it.
func TestOSCOREDeregistrationSentAgainInQBlock1AfterRegistration(t *testing.T) {
	mode := identityTestMode{code: codes.FETCH, size: 7, payloads: 1}
	second := otherTokenTestRequests(mode)[0]
	for _, replaced := range []bool{false, true} {
		t.Run(fmt.Sprintf("sent again after the other registration %v", replaced), func(t *testing.T) {
			s := newIdentitiesScope(t)
			s.send(mode, qBlock1TestRequest, registerValue)
			s.sendQBlock1(0, deregisterValue)
			s.handle = acceptTokenTestRequest(t)
			s.sendQBlock1(1, deregisterValue)
			s.handle = nil
			own := s.send(mode, qBlock1TestRequest, registerValue)
			registration := s.received[len(s.received)-1]
			var exchange oscore.Exchange
			if replaced {
				exchange = s.send(mode, second, registerValue)
			}
			received := len(s.received)
			s.sendQBlock1(1, deregisterValue)
			s.handle = nil
			require.Len(t, s.received, received, "the application does not get the deregistration again")
			if !replaced {
				s.requireNotifies(registration, mode, qBlock1TestRequest, own)
				exchange = s.send(mode, second, registerValue)
			}
			s.requireAmbiguous(mode)
			s.requireNotifies(s.received[len(s.received)-1], mode, second, exchange)
		})
	}
}

// A payload of a registration that the client sends again does not make that
// registration current again, once another one replaced it.
func TestOSCORERegistrationSentAgainInQBlock1AfterRegistration(t *testing.T) {
	mode := identityTestMode{code: codes.FETCH, size: 7, payloads: 1}
	second := otherTokenTestRequests(mode)[0]
	s := newIdentitiesScope(t)
	s.sendQBlock1(0, registerValue)
	s.handle = acceptIdentityTestRegistration(t)
	s.sendQBlock1(1, registerValue)
	s.handle = nil
	exchange := s.send(mode, second, registerValue)
	received := len(s.received)
	s.sendQBlock1(1, registerValue)
	require.Len(t, s.received, received, "the application does not get the registration again")
	s.requireNotifies(s.received[received-1], mode, second, exchange)
}

// A payload of a refused registration that the client sends again does not end the
// observation of a later one.
func TestOSCORERefusedRegistrationSentAgainInQBlock1(t *testing.T) {
	mode := identityTestMode{code: codes.FETCH, size: 7, payloads: 1}
	s := newIdentitiesScope(t)
	s.sendQBlock1(0, registerValue)
	s.handle = func(w *responsewriter.ResponseWriter[*Conn], _ *pool.Message) {
		require.NoError(t, w.SetResponse(codes.Forbidden, message.TextPlain, nil))
	}
	s.sendQBlock1(1, registerValue)
	s.handle = nil
	exchange := s.send(mode, qBlock1TestRequest, registerValue)
	received := len(s.received)
	s.sendQBlock1(1, registerValue)
	require.Len(t, s.received, received, "the application does not get the registration again")
	s.requireNotifies(s.received[received-1], mode, qBlock1TestRequest, exchange)
}

// The later blocks of a notification of a FETCH observation, final or not, are not
// served to a request with another payload, also when that one is a registration
// which was answered after the observation was registered.
func TestOSCOREBlocksOfNotificationForAnotherPayload(t *testing.T) {
	mode := identityTestMode{code: codes.FETCH, size: 40, payloads: 1}
	another := firstTokenTestRequest
	another.payload = "another query"
	body := identityTestBody(mode.size)[16:32]
	for _, test := range []struct {
		name    string
		observe int
		// late tells that another is answered late.
		late bool
		read tokenTestRequest
		want []byte
	}{
		{name: "same payload", observe: 5, read: firstTokenTestRequest, want: body},
		{name: "payload of another request", observe: 5, read: another},
		{name: "same payload, final", observe: noObserve, read: firstTokenTestRequest, want: body},
		{name: "another payload, final", observe: noObserve, read: another},
		{name: "another payload, answered late", observe: 5, late: true, read: another},
		{name: "another payload, answered late, final", observe: noObserve, late: true, read: another},
	} {
		t.Run(test.name, func(t *testing.T) {
			s := newIdentitiesScope(t)
			if test.late {
				s.handle = func(w *responsewriter.ResponseWriter[*Conn], r *pool.Message) {
					s.handle = leaveTokenTestRequest
					s.send(mode, firstTokenTestRequest, registerValue)
					acceptIdentityTestRegistration(t)(w, r)
				}
				s.send(mode, another, registerValue)
			} else {
				s.send(mode, firstTokenTestRequest, registerValue)
			}
			handled := len(s.received)
			require.NoError(t, s.write(s.received[handled-1], test.observe, mode.size))
			before := len(s.written())
			test.read.options = []message.Option{blockTestOption(t, message.Block2, 1, false)}
			exchange := s.send(mode, test.read, registerValue)
			require.Equal(t, test.want, s.requireFor(s.a, exchange, before, 1))
			require.Len(t, s.received, handled)
		})
	}
}

// The later blocks of a separate response are served to a request for the same
// resource only.
func TestOSCOREBlocksOfSeparateResponseToAnotherRequest(t *testing.T) {
	body := identityTestBody(40)
	for _, code := range []codes.Code{codes.GET, codes.POST, codes.DELETE} {
		for _, context := range []string{contextOfA, contextOfConn} {
			t.Run(code.String()+", context "+context, func(t *testing.T) {
				s := newIdentitiesScope(t)
				s.handle = leaveTokenTestRequest
				s.receiveFor(s.a, firstTestPath, nil, code, sharedToken, noObserve, message.Option{ID: message.ETag, Value: []byte{1}})
				require.NoError(t, s.write(s.contextNamed(context), noObserve, len(body)))
				second := blockTestOption(t, message.Block2, 1, false)
				read := func(path string) []byte {
					before := len(s.written())
					s.handle = func(w *responsewriter.ResponseWriter[*Conn], _ *pool.Message) {
						require.NoError(t, w.SetResponse(codes.NotFound, message.TextPlain, nil))
					}
					exchange := s.receiveFor(s.a, path, nil, code, sharedToken, noObserve, second)
					return s.requireFor(s.a, exchange, before, 1)
				}
				require.Empty(t, read(secondTestPath))
				require.Equal(t, body[16:32], read(firstTestPath))
			})
		}
	}
}

// blockTestRequest is block num of the two blocks of a FETCH payload that starts
// with first. All of them end alike and have the same Request-Tag, which the
// client may use again once an exchange is over.
func blockTestRequest(t *testing.T, first string, num int64) tokenTestRequest {
	t.Helper()
	request := tokenTestRequest{path: firstTestPath, payload: first}
	if num == 1 {
		request.payload = "last"
	}
	request.options = []message.Option{blockTestOption(t, message.Block1, num, num == 0), {ID: message.RequestTag, Value: []byte{1}}}
	return request
}

// Until the application gets a registration whose last block came, what it writes
// is for the earlier one, also if both end in the same block.
func TestOSCORENotificationAsLastBlockArrives(t *testing.T) {
	mode := identityTestMode{code: codes.FETCH, size: 7, payloads: 1}
	const another = "fedcba9876543210"
	for _, payload := range []string{firstTestBlock, another} {
		for _, final := range []bool{false, true} {
			s := newIdentitiesScope(t)
			s.send(mode, blockTestRequest(t, firstTestBlock, 0), registerValue)
			first := s.send(mode, blockTestRequest(t, firstTestBlock, 1), registerValue)
			require.Len(t, s.received, 1)
			s.send(mode, blockTestRequest(t, payload, 0), registerValue)
			s.arrived = func() {
				s.handle = acceptTokenTestRequest(t)
				s.receiveFor(s.a, "/changed", nil, codes.POST, "changed", noObserve)
				require.Len(t, s.received, 2)
				for _, ctx := range []context.Context{s.received[0], s.cc.Context(), s.received[1]} {
					s.requireNotifies(ctx, mode, firstTokenTestRequest, first)
				}
				if final {
					before := len(s.written())
					require.NoError(t, s.write(s.cc.Context(), noObserve, mode.size))
					s.requireFor(s.a, first, before, 1)
				}
			}
			exchange := s.send(mode, blockTestRequest(t, payload, 1), registerValue)
			require.Nil(t, s.arrived)
			require.Len(t, s.received, 3)
			s.requireNotifies(s.received[2], mode, firstTokenTestRequest, exchange)
			if payload == another && !final {
				s.requireAmbiguous(mode)
			} else {
				s.requireNotifies(s.cc.Context(), mode, firstTokenTestRequest, exchange)
			}
		}
	}
}

// What the application writes without the context of a request, as it did for an
// observation that ended, does not answer a registration whose last block is
// only arriving, whenever the observation ended.
func TestOSCOREResponseWithoutContextAsLastBlockArrives(t *testing.T) {
	const byDeregistration = "ended by a deregistration"
	const another = "fedcba9876543210"
	mode := identityTestMode{code: codes.FETCH, size: 7, payloads: 1}
	first := tokenTestRequest{path: firstTestPath, payload: "x"}
	for name, end := range map[string]func(s *identitiesScope){
		"canceled by the application": func(s *identitiesScope) { s.cc.CancelObservation(message.Token(sharedToken)) },
		"ended by its last notification": func(s *identitiesScope) {
			require.NoError(s.t, s.write(s.received[0], noObserve, mode.size))
		},
		byDeregistration: func(s *identitiesScope) {
			s.send(mode, first, deregisterValue)
			s.handle = nil
		},
	} {
		for _, endsLater := range []bool{false, true} {
			if endsLater && name == byDeregistration {
				// The client gives up the registration then.
				continue
			}
			t.Run(fmt.Sprintf("%s, after a block %v", name, endsLater), func(t *testing.T) {
				s := newIdentitiesScope(t)
				s.send(mode, first, registerValue)
				if !endsLater {
					end(s)
				}
				s.send(mode, blockTestRequest(t, another, 0), registerValue)
				s.arrived = func() {
					if endsLater {
						end(s)
					}
					for _, observe := range []int{5, noObserve} {
						requireRefusedForGood(t, s.requireNotSent(func() error { return s.write(s.cc.Context(), observe, mode.size) }))
					}
				}
				exchange := s.send(mode, blockTestRequest(t, another, 1), registerValue)
				require.Nil(t, s.arrived)
				// The application has the registration now.
				s.requireNotifies(s.cc.Context(), mode, first, exchange)
			})
		}
	}
}

// Nor does it answer a Q-Block1 request of which payloads are missing.
func TestOSCOREResponseWithoutContextWhileQBlock1Arrives(t *testing.T) {
	mode := identityTestMode{code: codes.FETCH, size: 7, payloads: 1}
	s := newIdentitiesScope(t)
	s.send(mode, firstTokenTestRequest, registerValue)
	s.cc.CancelObservation(message.Token(sharedToken))
	s.sendQBlock1(0, registerValue)
	for _, observe := range []int{5, noObserve} {
		requireRefusedForGood(t, s.requireNotSent(func() error { return s.write(s.cc.Context(), observe, mode.size) }))
	}
}

// Nor does it answer a request that came in one message, until the application
// gets that. A token that had no observation is not concerned.
func TestOSCOREResponseWithoutContextBeforeRequestIsHandled(t *testing.T) {
	first := tokenTestRequest{path: firstTestPath, payload: "x"}
	for _, code := range []codes.Code{codes.GET, codes.FETCH} {
		for _, observe := range []int{registerValue, noObserve} {
			for _, hadObservation := range []bool{false, true} {
				t.Run(fmt.Sprintf("%v, Observe %d, observed before %v", code, observe, hadObservation), func(t *testing.T) {
					mode := identityTestMode{code: code, size: 7, payloads: 1}
					s := newIdentitiesScope(t)
					if hadObservation {
						s.send(mode, first, registerValue)
						s.cc.CancelObservation(message.Token(sharedToken))
					}
					write := func() error { return s.write(s.cc.Context(), noObserve, mode.size) }
					before := 0
					s.handle = leaveTokenTestRequest
					s.arrived = func() {
						before = len(s.written())
						if hadObservation {
							requireRefusedForGood(t, s.requireNotSent(write))
							return
						}
						require.NoError(t, write())
					}
					exchange := s.send(mode, tokenTestRequest{path: secondTestPath, payload: "y"}, observe)
					require.Nil(t, s.arrived)
					if hadObservation {
						// The application has the request now.
						before = len(s.written())
						require.NoError(t, write())
					}
					s.requireFor(s.a, exchange, before, 1)
				})
			}
		}
	}
}

// A response without the context of a request answers the one that waits also as
// the client sends it again in blocks, if the token had no observation.
func TestOSCOREResponseWhileRequestIsSentAgainInBlocks(t *testing.T) {
	mode := identityTestMode{code: codes.FETCH, size: 7, payloads: 1}
	s := newIdentitiesScope(t)
	s.handle = leaveTokenTestRequest
	s.send(mode, firstTokenTestRequest, noObserve)
	s.send(mode, blockTestRequest(t, firstTestBlock, 0), noObserve)
	before := 0
	s.arrived = func() {
		before = len(s.written())
		require.NoError(t, s.write(s.cc.Context(), noObserve, mode.size))
		s.handle = leaveTokenTestRequest
	}
	exchange := s.send(mode, blockTestRequest(t, firstTestBlock, 1), noObserve)
	s.requireFor(s.a, exchange, before, 1)
}

// If the token had an observation that ended, that response may be for it, so it
// is not sent until the application gets the request again.
func TestOSCOREResponseWhileRequestIsSentAgainAfterObservation(t *testing.T) {
	mode := identityTestMode{code: codes.FETCH, size: 7, payloads: 1}
	s := newIdentitiesScope(t)
	s.send(mode, firstTokenTestRequest, registerValue)
	s.cc.CancelObservation(message.Token(sharedToken))
	s.handle = leaveTokenTestRequest
	s.send(mode, firstTokenTestRequest, noObserve)
	s.send(mode, blockTestRequest(t, firstTestBlock, 0), noObserve)
	write := func() error { return s.write(s.cc.Context(), noObserve, mode.size) }
	s.arrived = func() {
		requireRefusedForGood(t, s.requireNotSent(write))
		s.handle = leaveTokenTestRequest
	}
	exchange := s.send(mode, blockTestRequest(t, firstTestBlock, 1), noObserve)
	require.Nil(t, s.arrived)
	before := len(s.written())
	require.NoError(t, write())
	s.requireFor(s.a, exchange, before, 1)
}

// A notification of an observation that is over is not sent as the last block of
// another registration arrives.
func TestOSCORELateNotificationAsLastBlockArrives(t *testing.T) {
	mode := identityTestMode{code: codes.FETCH, size: 7, payloads: 1}
	s := newIdentitiesScope(t)
	s.send(mode, blockTestRequest(t, firstTestBlock, 0), registerValue)
	s.send(mode, blockTestRequest(t, firstTestBlock, 1), registerValue)
	s.cc.CancelObservation(message.Token(sharedToken))
	s.send(mode, blockTestRequest(t, "fedcba9876543210", 0), registerValue)
	s.arrived = func() {
		requireRefusedForGood(t, s.requireNotSent(func() error { return s.write(s.received[0], 5, mode.size) }))
	}
	exchange := s.send(mode, blockTestRequest(t, "fedcba9876543210", 1), registerValue)
	require.Nil(t, s.arrived)
	s.requireNotifies(s.received[1], mode, firstTokenTestRequest, exchange)
}

// Notifications written while the last block of another registration arrives are
// sent to the earlier observer or not at all.
func TestOSCORENotificationsWhileLastBlockArrives(t *testing.T) {
	mode := identityTestMode{code: codes.FETCH, size: 7, payloads: 1}
	for round := range 200 {
		s := newIdentitiesScope(t)
		s.send(mode, blockTestRequest(t, firstTestBlock, 0), registerValue)
		first := s.send(mode, blockTestRequest(t, firstTestBlock, 1), registerValue)
		s.send(mode, blockTestRequest(t, "fedcba9876543210", 0), registerValue)
		ctx := s.cc.Context()
		if round%2 == 0 {
			ctx = s.received[0]
		}
		before := len(s.written())
		started, stop, stopped := make(chan struct{}), make(chan struct{}), make(chan int)
		go func() {
			sent := 0
			defer func() { stopped <- sent }()
			for i := 0; ; i++ {
				if s.write(ctx, 6, mode.size) == nil {
					sent++
				}
				if i == 0 {
					close(started)
				}
				select {
				case <-stop:
					return
				default:
				}
			}
		}()
		<-started
		s.send(mode, blockTestRequest(t, "fedcba9876543210", 1), registerValue)
		close(stop)
		sent := <-stopped
		notified := 0
		for _, msg := range s.written()[before:] {
			outer, err := udpPoolMessageToOSCOREMessage(msg)
			require.NoError(t, err)
			if plain, errU := s.a.UnprotectResponse(outer, first); errU == nil {
				require.Equal(t, identityTestBody(mode.size), plain.Payload)
				notified++
			}
		}
		require.Equal(t, sent, notified, "a notification is sent to another observer")
	}
}

// Of several registrations that replaced each other, CancelObservation ends the
// last one. The application may still notify the others until they end too.
func TestOSCORETokenOfObservationReplacedTwiceCanceled(t *testing.T) {
	for _, mode := range identityTestModes(t) {
		t.Run(mode.name, func(t *testing.T) {
			s := newIdentitiesScope(t)
			earlier := append([]tokenTestRequest{firstTokenTestRequest}, otherTokenTestRequests(mode)[0])
			last := otherTokenTestRequests(mode)[1]
			for _, request := range append(slices.Clone(earlier), last) {
				s.send(mode, request, registerValue)
			}
			s.cc.CancelObservation(message.Token(sharedToken))
			for _, ctx := range []context.Context{s.received[0], s.received[1], s.received[2], s.cc.Context()} {
				_ = s.requireNotSent(func() error { return s.write(ctx, 5, mode.size) })
			}
			exchange := s.send(mode, last, registerValue)
			s.requireAmbiguous(mode)
			s.requireNotifies(s.received[3], mode, last, exchange)
			for i, request := range earlier {
				s.requireAmbiguous(mode)
				s.send(mode, request, deregisterValue)
				require.Len(t, s.received, 5+i)
			}
			s.requireNotifies(s.cc.Context(), mode, last, exchange)
		})
	}
}

// A Q-Block1 transfer of a refresh that the client started again, as payloads
// were lost, leaves no registration that the application does not know: the
// notifications need no context, also while the next transfer goes on.
func TestOSCORETokenOfFetchObservationRefreshedInQBlock1Again(t *testing.T) {
	mode := identityTestMode{code: codes.FETCH, size: 7, payloads: 1}
	s := newIdentitiesScope(t)
	const last = 7 // more than the registrations that are remembered
	exchange := s.send(mode, qBlock1TestRequest, registerValue)
	for tag := byte(1); tag <= last; tag++ {
		s.sendQBlock1Of(tag, 0, registerValue)
		s.requireNotifies(s.cc.Context(), mode, qBlock1TestRequest, exchange)
	}
	require.Len(t, s.received, 1)
	s.sendQBlock1Of(last, 1, registerValue)
	require.Len(t, s.received, 2)
	for _, ctx := range []context.Context{s.received[1], s.received[0], s.cc.Context()} {
		before := len(s.written())
		require.NoError(t, s.write(ctx, 7, mode.size))
		require.Len(t, s.written(), before+1)
	}
}

// A registration whose last block came before a later request with the token, but
// that the application only gets afterwards, has an observer too.
func TestOSCORETokenOfRegistrationHandledLate(t *testing.T) {
	mode := identityTestMode{code: codes.FETCH, size: 7, payloads: 1}
	second := otherTokenTestRequests(mode)[0]
	for _, observe := range []int{registerValue, noObserve} {
		for _, waits := range []bool{false, true} {
			s := newIdentitiesScope(t)
			s.send(mode, blockTestRequest(t, firstTestBlock, 0), observe)
			var exchange oscore.Exchange
			s.arrived = func() {
				if waits {
					s.handle = leaveTokenTestRequest
				}
				exchange = s.send(mode, second, registerValue)
				s.handle = acceptTokenTestRequest(t)
			}
			s.send(mode, blockTestRequest(t, firstTestBlock, 1), observe)
			require.Len(t, s.received, 2)
			if observe == registerValue {
				s.requireAmbiguous(mode)
			} else {
				s.requireNotifies(s.cc.Context(), mode, second, exchange)
			}
			s.requireNotifies(s.received[0], mode, second, exchange)
		}
	}
}

// The application gets a registration after it canceled the observation of a later
// one: it has an observer again, though the token belonged to another request.
func TestOSCORETokenOfRegistrationHandledAfterCancel(t *testing.T) {
	for _, mode := range identityTestModes(t) {
		t.Run(mode.name, func(t *testing.T) {
			s := newIdentitiesScope(t)
			second := otherTokenTestRequests(mode)[0]
			s.arrived = func() {
				s.send(mode, firstTokenTestRequest, registerValue)
				s.cc.CancelObservation(message.Token(sharedToken))
			}
			s.send(mode, firstTokenTestRequest, registerValue)
			require.Len(t, s.received, 2)
			exchange := s.send(mode, second, registerValue)
			s.requireAmbiguous(mode)
			s.requireNotifies(s.received[2], mode, second, exchange)
		})
	}
}

// A registration that came while the final notification for the one before was
// written has an observer, though the final notification ended its observation.
func TestOSCORETokenOfObservationRefreshedDuringFinalNotification(t *testing.T) {
	for _, mode := range identityTestModes(t) {
		for _, refreshed := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s, refreshed %v", mode.name, refreshed), func(t *testing.T) {
				s := newIdentitiesScope(t)
				s.send(mode, firstTokenTestRequest, registerValue)
				resp := s.newResponse(s.received[0], noObserve, 7)
				defer s.cc.ReleaseMessage(resp)
				resp.SetBody(&hookedBody{ReadSeeker: bytes.NewReader(identityTestBody(7)), hook: func() {
					if refreshed {
						s.send(mode, firstTokenTestRequest, registerValue)
					}
				}})
				if err := s.cc.WriteMessage(resp); !refreshed {
					require.NoError(t, err)
				}
				second := otherTokenTestRequests(mode)[0]
				exchange := s.send(mode, second, registerValue)
				if refreshed {
					s.requireAmbiguous(mode)
				}
				s.requireNotifies(s.received[len(s.received)-1], mode, second, exchange)
				if !refreshed {
					s.requireNotifies(s.cc.Context(), mode, second, exchange)
				}
			})
		}
	}
}

// A payload of a registration that the client sends again before the application
// answered is of the same registration: its answer needs no context.
func TestOSCOREResponseToRegistrationSentAgainInQBlock1(t *testing.T) {
	mode := identityTestMode{code: codes.FETCH, size: 7, payloads: 1}
	for _, test := range []struct {
		code             codes.Code
		observe, respond int
	}{
		{codes.FETCH, registerValue, 5},
		{codes.FETCH, noObserve, noObserve},
		{codes.POST, noObserve, noObserve},
	} {
		// Also when the token had an observation that ended.
		for _, observedBefore := range []bool{false, true} {
			t.Run(fmt.Sprintf("%v, Observe %d, observed before %v", test.code, test.observe, observedBefore), func(t *testing.T) {
				s := newIdentitiesScope(t)
				if observedBefore {
					s.send(mode, firstTokenTestRequest, registerValue)
					s.cc.CancelObservation(message.Token(sharedToken))
				}
				received := len(s.received) + 1
				s.handle = leaveTokenTestRequest
				s.sendQBlock1As(test.code, 1, 0, test.observe)
				s.sendQBlock1As(test.code, 1, 1, test.observe)
				require.Len(t, s.received, received)
				exchange := s.sendQBlock1As(test.code, 1, 1, test.observe)
				require.Len(t, s.received, received)
				before := len(s.written())
				require.NoError(t, s.write(s.cc.Context(), test.respond, mode.size))
				s.requireFor(s.a, exchange, before, 1)
			})
		}
	}
}

// Nor does it need one when the payload came again before the application got the
// registration or while it handled it, unless the token has another observer.
func TestOSCOREPayloadSentAgainWhileRequestIsHandled(t *testing.T) {
	mode := identityTestMode{code: codes.FETCH, size: 7, payloads: 1}
	other := otherTokenTestRequests(mode)[0]
	for _, observed := range []bool{false, true} {
		for _, handled := range []bool{false, true} {
			t.Run(fmt.Sprintf("another observer %v, handled %v", observed, handled), func(t *testing.T) {
				s := newIdentitiesScope(t)
				if observed {
					s.send(mode, other, registerValue)
				}
				s.sendQBlock1(0, registerValue)
				var exchange oscore.Exchange
				again := func() { exchange = s.sendQBlock1(0, registerValue) }
				if handled {
					s.handle = func(w *responsewriter.ResponseWriter[*Conn], r *pool.Message) {
						again()
						acceptIdentityTestRegistration(t)(w, r)
					}
				} else {
					s.arrived = again
				}
				s.sendQBlock1(1, registerValue)
				if observed {
					require.Len(t, s.received, 2)
					s.requireAmbiguous(mode)
				} else {
					require.Len(t, s.received, 1)
					s.requireNotifies(s.cc.Context(), mode, firstTokenTestRequest, exchange)
				}
				s.requireNotifies(s.received[len(s.received)-1], mode, firstTokenTestRequest, exchange)
			})
		}
	}
}

// A registration that the application gets late does not make the connection
// forget the observers that it already remembers.
func TestOSCORETokenOfRegistrationHandledLateAmongOthers(t *testing.T) {
	mode := identityTestMode{code: codes.FETCH, size: 7, payloads: 1}
	others := otherTokenTestRequests(mode)
	s := newIdentitiesScope(t)
	s.send(mode, others[1], registerValue)
	s.send(mode, blockTestRequest(t, firstTestBlock, 0), registerValue)
	var exchange oscore.Exchange
	s.arrived = func() { exchange = s.send(mode, others[0], registerValue) }
	s.send(mode, blockTestRequest(t, firstTestBlock, 1), registerValue)
	require.Len(t, s.received, 3)
	s.requireAmbiguous(mode)
	s.send(mode, tokenTestRequest{path: firstTestPath, payload: firstTestBlock + "last"}, deregisterValue)
	s.requireAmbiguous(mode)
	s.send(mode, others[1], deregisterValue)
	s.requireNotifies(s.cc.Context(), mode, others[0], exchange)
}

// Refreshes that all came before the application got the first of them are for the
// same observer, however many there are.
func TestOSCORETokenOfManyRefreshesHandledLate(t *testing.T) {
	mode := identityTestMode{code: codes.FETCH, size: 7, payloads: 1}
	const count = 7 // more than the registrations that are remembered
	s := newIdentitiesScope(t)
	exchanges := make([]oscore.Exchange, count)
	block := func(i int, num int64) tokenTestRequest {
		request := blockTestRequest(t, firstTestBlock, num)
		request.options[1].Value = []byte{byte(i + 1)}
		return request
	}
	var refresh func(i int)
	refresh = func(i int) {
		s.send(mode, block(i, 0), registerValue)
		if i+1 < count {
			s.arrived = func() { refresh(i + 1) }
		}
		exchanges[i] = s.send(mode, block(i, 1), registerValue)
	}
	refresh(0)
	require.Len(t, s.received, count)
	s.requireNotifies(s.cc.Context(), mode, firstTokenTestRequest, exchanges[count-1])
}
