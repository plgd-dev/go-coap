package blockwise

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"strconv"
	"testing"
	"time"

	"github.com/plgd-dev/go-coap/v3/internal/observationidentity"
	"github.com/plgd-dev/go-coap/v3/internal/requestnotsent"
	"github.com/plgd-dev/go-coap/v3/internal/responseadmission"
	"github.com/plgd-dev/go-coap/v3/message"
	"github.com/plgd-dev/go-coap/v3/message/codes"
	"github.com/plgd-dev/go-coap/v3/message/noresponse"
	"github.com/plgd-dev/go-coap/v3/message/pool"
	"github.com/plgd-dev/go-coap/v3/net/oscore"
	"github.com/plgd-dev/go-coap/v3/net/responsewriter"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// registerWithoutResponse sends an unprotected FETCH Observe registration with
// options, and expects handler to leave its response empty. The writer has a
// No-Response option that suppresses every response set with SetResponse.
func (s *fetchObserveScope) registerWithoutResponse(token message.Token, handler func(*responsewriter.ResponseWriter[*testClient]), options ...message.Option) {
	t := s.t
	req := s.cc.AcquireMessage(t.Context())
	defer s.cc.ReleaseMessage(req)
	req.SetCode(codes.FETCH)
	req.SetType(message.Confirmable)
	req.SetToken(token)
	require.NoError(t, req.SetPath("/fetch"))
	req.SetContentFormat(message.AppJSON)
	req.SetObserve(0)
	for _, option := range options {
		req.AddOptionBytes(option.ID, option.Value)
	}
	req.SetBody(bytes.NewReader([]byte("query")))
	resp := s.cc.AcquireMessage(t.Context())
	resp.SetToken(token)
	w := responsewriter.New(resp, s.cc, message.Option{ID: message.NoResponse, Value: []byte{26}})
	defer func() { s.cc.ReleaseMessage(w.Message()) }()
	s.bw.Handle(w, req, SZX1024, 64*1024, s.remote, func(w *responsewriter.ResponseWriter[*testClient], _ *pool.Message) {
		handler(w)
	})
	require.Equal(t, codes.Empty, w.Message().Code())
}

// resumesNotification writes a new notification of the unprotected observation
// with token and reports whether its second block can be retrieved.
func (s *fetchObserveScope) resumesNotification(token message.Token) bool {
	block1, err := EncodeBlockOption(SZX1024, 1, false)
	require.NoError(s.t, err)
	s.notify(token, oscore.RequestInfo{}, 'X')
	return s.fetch(message.Token("continuation"), &block1, oscore.RequestInfo{}).code == codes.Content
}

func TestFetchRegistrationWithEmptyResponse(t *testing.T) {
	type writer = responsewriter.ResponseWriter[*testClient]
	const (
		forgotten = iota
		pending
		accepted
	)
	var plain oscore.RequestInfo
	token := message.Token{0x01}
	suppressed := func(s *fetchObserveScope, w *writer, code codes.Code, options ...message.Option) {
		require.ErrorIs(s.t, w.SetResponse(code, message.TextPlain, nil, options...), noresponse.ErrMessageNotInterested)
	}
	tests := []struct {
		name    string
		handler func(*fetchObserveScope, *writer)
		// first is the state that a first registration leaves, and again is
		// the state after an accepted observation was registered once more.
		first, again int
	}{
		{
			name:    "answered later",
			handler: func(*fetchObserveScope, *writer) {},
			first:   pending, again: pending,
		},
		{
			name:    "suppressed error",
			handler: func(s *fetchObserveScope, w *writer) { suppressed(s, w, codes.NotFound) },
			first:   forgotten, again: forgotten,
		},
		{
			name:    "suppressed response without Observe",
			handler: func(s *fetchObserveScope, w *writer) { suppressed(s, w, codes.Content) },
			first:   forgotten, again: forgotten,
		},
		{
			name: "suppressed response with Observe",
			handler: func(s *fetchObserveScope, w *writer) {
				suppressed(s, w, codes.Content, message.Option{ID: message.Observe, Value: []byte{1}})
			},
			first: pending, again: pending,
		},
		{
			name: "suppressed response with Observe set afterwards",
			handler: func(s *fetchObserveScope, w *writer) {
				suppressed(s, w, codes.Content)
				w.Message().SetObserve(1)
			},
			first: pending, again: pending,
		},
		{
			name:    "dropped request",
			handler: func(_ *fetchObserveScope, w *writer) { w.Discard() },
			first:   forgotten, again: accepted,
		},
		{
			name:    "reset request",
			handler: func(_ *fetchObserveScope, w *writer) { w.Message().SetType(message.Reset) },
			first:   forgotten, again: forgotten,
		},
		{
			name:    "final response written by the handler",
			handler: func(s *fetchObserveScope, _ *writer) { s.notifyEnd(token, plain) },
			first:   forgotten, again: forgotten,
		},
		{
			name:    "notification written by the handler",
			handler: func(s *fetchObserveScope, _ *writer) { s.notify(token, plain, 'N') },
			first:   accepted, again: accepted,
		},
	}
	for _, tt := range tests {
		for _, again := range []bool{false, true} {
			want := tt.first
			if again {
				want = tt.again
			}
			t.Run(fmt.Sprintf("%s/again=%t", tt.name, again), func(t *testing.T) {
				s := newFetchObserveScope(t)
				if again {
					require.Equal(t, codes.Content, s.fetch(token, nil, plain).code)
				}
				s.registerWithoutResponse(token, func(w *writer) { tt.handler(s, w) })
				require.Equal(t, want != forgotten, len(s.bw.fetchObservations) == 1)
				require.Equal(t, want == pending, s.bw.pendingFetchObservations == 1)
				require.Equal(t, want != forgotten, s.resumesNotification(token))
				require.Zero(t, s.bw.pendingFetchObservations)
			})
		}
	}
}

func TestRefusedFinalResponseKeepsFetchObservationRegisteredAgain(t *testing.T) {
	token := message.Token{0x01}
	s := newFetchObserveScope(t)
	require.Equal(t, codes.Content, s.fetch(token, nil, oscore.RequestInfo{}).code)
	s.bw.CheckExpirations(time.Now().Add(time.Hour))
	s.bw.SetSendingMessagesCacheMaxEntries(1)
	s.registerWithoutResponse(token, func(*responsewriter.ResponseWriter[*testClient]) {
		final := s.cc.AcquireMessage(t.Context())
		defer s.cc.ReleaseMessage(final)
		final.SetCode(codes.Content)
		final.SetToken(token)
		final.SetBody(bytes.NewReader(fetchObserveRepresentation('Z')))
		require.ErrorIs(t, s.bw.WriteMessage(final, SZX1024, 64*1024, s.remote, nil), ErrSendingMessagesCacheFull)
	})
	require.True(t, s.resumesNotification(token))
}

// A final response that was certainly not sent does not end the registration
// whose handler wrote it.
// The final response may still wait to be sent when the handler returns.
func TestFinalResponseNotSentByHandlerKeepsRegistration(t *testing.T) {
	token := message.Token{0x01}
	notSent := &requestnotsent.Error{Err: errors.New("refused")}
	for _, accepted := range []bool{false, true} {
		for _, handlerReturnsFirst := range []bool{false, true} {
			t.Run(fmt.Sprintf("accepted=%v,handlerReturnsFirst=%v", accepted, handlerReturnsFirst), func(t *testing.T) {
				s := newFetchObserveScope(t)
				if accepted {
					require.Equal(t, codes.Content, s.fetch(token, nil, oscore.RequestInfo{}).code)
				}
				writing, refuse, written := make(chan struct{}), make(chan struct{}), make(chan error, 1)
				s.registerWithoutResponse(token, func(*responsewriter.ResponseWriter[*testClient]) {
					go func() {
						final := s.cc.AcquireMessage(context.Background())
						defer s.cc.ReleaseMessage(final)
						final.SetCode(codes.NotFound)
						final.SetToken(token)
						written <- s.bw.WriteMessage(final, SZX1024, 64*1024, s.remote, func(msg *pool.Message) error {
							s.cc.ReleaseMessage(msg)
							close(writing)
							<-refuse
							return notSent
						})
					}()
					<-writing
					if !handlerReturnsFirst {
						close(refuse)
						assert.ErrorIs(t, <-written, notSent)
					}
				})
				if handlerReturnsFirst {
					close(refuse)
					require.ErrorIs(t, <-written, notSent)
				}
				require.Equal(t, 1, s.bw.pendingFetchObservations)
				require.True(t, s.resumesNotification(token))
			})
		}
	}
}

// A response of the handler to another request with the token ends no
// registration, as the one to the registration itself does. Connections mark
// both as such when an observation with the token exists already.
func TestAnswerToOtherRequestKeepsPendingRegistration(t *testing.T) {
	token := message.Token{0x01}
	answered := func(code codes.Code, options ...message.Option) func(context.Context) context.Context {
		return func(ctx context.Context) context.Context {
			request := observationidentity.Request{Code: code, Options: observationidentity.NewRequestOptions(options)}
			return responseadmission.WithAnswerToOther(observationidentity.WithAnsweredRequest(ctx, request))
		}
	}
	for _, tt := range []struct {
		name string
		mark func(context.Context) context.Context
		kept bool
	}{
		{"not marked", func(ctx context.Context) context.Context { return ctx }, false},
		{"unknown request", responseadmission.WithAnswerToOther, true},
		{"request without Observe", answered(codes.POST), true},
		{"GET registration", answered(codes.GET, message.Option{ID: message.Observe}), true},
		{"FETCH without Observe", answered(codes.FETCH), true},
		{"FETCH deregistration", answered(codes.FETCH, message.Option{ID: message.Observe, Value: []byte{1}}), true},
		{"FETCH registration", answered(codes.FETCH, message.Option{ID: message.Observe}), false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			s := newFetchObserveScope(t)
			s.registerWithoutResponse(token, func(*responsewriter.ResponseWriter[*testClient]) {
				response := s.cc.AcquireMessage(tt.mark(t.Context()))
				defer s.cc.ReleaseMessage(response)
				response.SetCode(codes.Changed)
				response.SetToken(token)
				require.NoError(t, s.bw.WriteMessage(response, SZX1024, 64*1024, s.remote, func(msg *pool.Message) error {
					s.cc.ReleaseMessage(msg)
					return nil
				}))
			})
			require.Equal(t, tt.kept, s.bw.pendingFetchObservations == 1)
			require.Equal(t, tt.kept, s.resumesNotification(token))
		})
	}
}

// A notification that was certainly not sent accepts no registration: it stays
// pending with its deadline, unless another notification was sent for it.
func TestNotificationNotSentKeepsRegistrationPending(t *testing.T) {
	token := message.Token{0x01}
	notSent := &requestnotsent.Error{Err: errors.New("not sent")}
	write := func(t *testing.T, s *fetchObserveScope, size int, send func() error) {
		notification := s.cc.AcquireMessage(t.Context())
		defer s.cc.ReleaseMessage(notification)
		notification.SetCode(codes.Content)
		notification.SetToken(token)
		notification.SetObserve(2)
		notification.SetBody(bytes.NewReader(make([]byte, size)))
		err := s.bw.WriteMessage(notification, SZX1024, 64*1024, s.remote, func(msg *pool.Message) error {
			s.cc.ReleaseMessage(msg)
			return send()
		})
		if err != nil {
			require.ErrorIs(t, err, notSent)
		}
	}
	refuse := func() error { return notSent }
	// As of a connection that no longer knows the request.
	refuseUnknown := func() error { return fmt.Errorf("%w: %w", oscore.ErrOSCORERequired, notSent) }
	accept := func() error { return nil }
	for _, size := range []int{10, 3000} {
		for _, inHandler := range []bool{false, true} {
			for _, tt := range []struct {
				name    string
				write   func(t *testing.T, s *fetchObserveScope)
				pending int
			}{
				{"not sent", func(t *testing.T, s *fetchObserveScope) { write(t, s, size, refuse) }, 1},
				{"request no longer known", func(t *testing.T, s *fetchObserveScope) { write(t, s, size, refuseUnknown) }, 1},
				{"not sent twice", func(t *testing.T, s *fetchObserveScope) {
					write(t, s, size, refuse)
					write(t, s, size, refuse)
				}, 1},
				{"not sent at once", func(t *testing.T, s *fetchObserveScope) {
					write(t, s, size, func() error {
						write(t, s, size, refuse)
						return notSent
					})
				}, 1},
				{"sent before", func(t *testing.T, s *fetchObserveScope) {
					write(t, s, size, accept)
					write(t, s, size, refuse)
				}, 0},
				{"sent meanwhile", func(t *testing.T, s *fetchObserveScope) {
					write(t, s, size, func() error {
						write(t, s, size, accept)
						return notSent
					})
				}, 0},
			} {
				t.Run(fmt.Sprintf("%s/size=%d,inHandler=%v", tt.name, size, inHandler), func(t *testing.T) {
					s := newFetchObserveScope(t)
					s.registerWithoutResponse(token, func(*responsewriter.ResponseWriter[*testClient]) {
						if inHandler {
							tt.write(t, s)
						}
					})
					deadline := time.Time{}
					if !inHandler {
						for _, entry := range s.bw.fetchObservations {
							deadline = entry.match.pendingUntil
						}
						tt.write(t, s)
					}
					require.Equal(t, tt.pending, s.bw.pendingFetchObservations)
					require.Len(t, s.bw.fetchObservations, 1)
					for _, entry := range s.bw.fetchObservations {
						require.Equal(t, tt.pending == 1, !entry.match.pendingUntil.IsZero())
						if !inHandler && tt.pending == 1 {
							require.Equal(t, deadline, entry.match.pendingUntil)
						}
					}
					require.True(t, s.resumesNotification(token))
					require.Zero(t, s.bw.pendingFetchObservations)
				})
			}
		}
	}
}

// A notification may still be written when the handler that started it returns.
// It accepts the registration then, but not if it turns out that it was not
// sent, unless another one was.
func TestNotificationNotSentAfterHandlerReturned(t *testing.T) {
	token := message.Token{0x01}
	notSent := &requestnotsent.Error{Err: errors.New("not sent")}
	for _, otherSent := range []bool{false, true} {
		t.Run(fmt.Sprintf("otherSent=%v", otherSent), func(t *testing.T) {
			s := newFetchObserveScope(t)
			writing, returned, done := make(chan struct{}), make(chan struct{}), make(chan error, 1)
			notify := func(send func() error) error {
				notification := s.cc.AcquireMessage(t.Context())
				defer s.cc.ReleaseMessage(notification)
				notification.SetCode(codes.Content)
				notification.SetToken(token)
				notification.SetObserve(2)
				notification.SetBody(bytes.NewReader(make([]byte, 10)))
				return s.bw.WriteMessage(notification, SZX1024, 64*1024, s.remote, func(msg *pool.Message) error {
					s.cc.ReleaseMessage(msg)
					return send()
				})
			}
			s.registerWithoutResponse(token, func(*responsewriter.ResponseWriter[*testClient]) {
				go func() {
					done <- notify(func() error {
						close(writing)
						<-returned
						return notSent
					})
				}()
				<-writing
				if otherSent {
					require.NoError(t, notify(func() error { return nil }))
				}
			})
			require.Equal(t, otherSent, s.bw.pendingFetchObservations == 0)
			close(returned)
			require.ErrorIs(t, <-done, notSent)
			require.Equal(t, otherSent, s.bw.pendingFetchObservations == 0)
			require.True(t, s.resumesNotification(token))
			require.Zero(t, s.bw.pendingFetchObservations)
		})
	}
}

// The same when the notification finds the registration, which its handler left
// meanwhile.
func TestNotificationNotSentFindsRegistration(t *testing.T) {
	s := newFetchObserveScope(t)
	token := message.Token{0x01}
	observation := newFetchObservation(s.remote.String(), token, blockProtectionIdentity{})
	var written func(notSent bool)
	s.registerWithoutResponse(token, func(*responsewriter.ResponseWriter[*testClient]) {
		notification := s.cc.AcquireMessage(t.Context())
		defer s.cc.ReleaseMessage(notification)
		notification.SetCode(codes.Content)
		notification.SetToken(token)
		notification.SetObserve(2)
		written = s.bw.writingNotification(notification, s.remote, blockProtectionIdentity{})
	})
	match, ok := s.bw.fetchObservationMatch(observation)
	require.True(t, ok)
	s.bw.settleAcceptedFetchObservation(match, true)
	written(true)
	require.Equal(t, 1, s.bw.pendingFetchObservations)
	require.True(t, s.resumesNotification(token))
	require.Zero(t, s.bw.pendingFetchObservations)
}

// A notification that was not sent leaves the registration accepted when
// another one was sent before that is settled.
func TestNotificationSentBeforeRefusedOneIsSettled(t *testing.T) {
	for _, sentBeforeReturn := range []bool{false, true} {
		t.Run(fmt.Sprintf("sentBeforeReturn=%v", sentBeforeReturn), func(t *testing.T) {
			s := newFetchObserveScope(t)
			exchange := newFetchObservation(s.remote.String(), message.Token{0x01}, blockProtectionIdentity{})
			var refused *handlerReservation
			var sent func(notSent bool)
			s.registerWithoutResponse(message.Token{0x01}, func(*responsewriter.ResponseWriter[*testClient]) {
				// The notification was not sent, which is settled only later.
				s.bw.handlerReservations.writingNotification(exchange, func(r *handlerReservation) { refused = r })(true)
				sent = s.bw.handlerReservations.writingNotification(exchange, s.bw.settleAcceptedReservation)
				if sentBeforeReturn {
					sent(false)
				}
			})
			s.bw.settleAcceptedReservation(refused)
			require.Equal(t, sentBeforeReturn, s.bw.pendingFetchObservations == 0)
			if !sentBeforeReturn {
				sent(false)
			}
			s.bw.settleAcceptedReservation(refused)
			require.Zero(t, s.bw.pendingFetchObservations)
			require.Nil(t, s.bw.fetchObservations[exchange].acceptance)
		})
	}
}

// A notification that is being written does not make its registration take the
// room of the accepted ones.
func TestNotificationNotSentEvictsNoAcceptedRegistration(t *testing.T) {
	s := newFetchObserveScope(t)
	remember := func(name string, pendingUntil time.Time) fetchObservation {
		observation := fetchObservation{token: name}
		s.bw.rememberFetchObservation(observation, sendingMatch{code: codes.FETCH, pendingUntil: pendingUntil})
		return observation
	}
	for n := range maxFetchObservations {
		remember("accepted"+strconv.Itoa(n), time.Time{})
	}
	var last fetchObservation
	for n := range maxPendingFetchObservations {
		last = remember("pending"+strconv.Itoa(n), time.Now().Add(time.Minute))
	}
	match, ok := s.bw.fetchObservationMatch(last)
	require.True(t, ok)
	remember("another", time.Now().Add(time.Minute))
	s.bw.settleAcceptedFetchObservation(match, true)
	require.Equal(t, maxPendingFetchObservations, s.bw.pendingFetchObservations)
	require.Len(t, s.bw.fetchObservations, maxFetchObservations+maxPendingFetchObservations)
	_, remembered := s.bw.fetchObservations[last]
	require.True(t, remembered)
}

// A notification written by the handler of a registration does not accept a
// later registration of the same observation.
func TestNotificationDoesNotAcceptLaterRegistration(t *testing.T) {
	for _, sent := range []bool{false, true} {
		t.Run(fmt.Sprintf("sent=%v", sent), func(t *testing.T) {
			s := newFetchObserveScope(t)
			observation := fetchObservation{token: "observation"}
			pending := sendingMatch{code: codes.FETCH, pendingUntil: time.Now().Add(time.Minute)}
			earlier := s.bw.replaceFetchObservation(observation, pending)
			s.bw.replaceFetchObservation(observation, pending)
			reservation := &handlerReservation{}
			reservation.notifications.Add(1)
			reservation.sent.Store(sent)
			s.bw.acceptNotifiedFetchObservation(observation, earlier, reservation)
			require.Nil(t, reservation.acceptance.Load())
			entry := s.bw.fetchObservations[observation]
			require.Nil(t, entry.acceptance)
			require.Equal(t, pending.pendingUntil, entry.match.pendingUntil)
			require.Equal(t, 1, s.bw.pendingFetchObservations)
		})
	}
}

// A registration whose first notification is being written is forgotten for a
// new one only when no other pending one is left.
func TestNotificationBeingWrittenKeepsPendingRegistration(t *testing.T) {
	s := newFetchObserveScope(t)
	remember := func(name string) fetchObservation {
		observation := fetchObservation{token: name}
		s.bw.rememberFetchObservation(observation, sendingMatch{code: codes.FETCH, pendingUntil: time.Now().Add(time.Minute)})
		return observation
	}
	startNotification := func(observation fetchObservation) {
		_, ok := s.bw.fetchObservationMatch(observation)
		require.True(t, ok)
	}
	notified := remember("notified")
	startNotification(notified)
	for n := range maxPendingFetchObservations {
		remember("other" + strconv.Itoa(n))
	}
	require.Equal(t, maxPendingFetchObservations, s.bw.pendingFetchObservations)
	require.Contains(t, s.bw.fetchObservations, notified)
	for observation, entry := range s.bw.fetchObservations {
		if entry.acceptance == nil {
			startNotification(observation)
		}
	}
	another := remember("another")
	require.Equal(t, maxPendingFetchObservations, s.bw.pendingFetchObservations)
	require.NotContains(t, s.bw.fetchObservations, notified)
	require.Contains(t, s.bw.fetchObservations, another)
}

// A notification that was sent while a final response was being written, which
// was not sent then, keeps the registration accepted.
func TestNotificationSentWhileFinalResponseIsWritten(t *testing.T) {
	s := newFetchObserveScope(t)
	token := message.Token{0x01}
	observation := newFetchObservation(s.remote.String(), token, blockProtectionIdentity{})
	s.registerSeparately(token, oscore.RequestInfo{})
	first, ok := s.bw.fetchObservationMatch(observation)
	require.True(t, ok)
	s.bw.fetchNotificationsMutex.Lock()
	ending, ok := s.bw.endFetchObservationLocked(observation)
	s.bw.fetchNotificationsMutex.Unlock()
	require.True(t, ok)
	s.bw.settleAcceptedFetchObservation(first, false)
	s.bw.settleEndingFetchObservation(ending, true)
	later, ok := s.bw.fetchObservationMatch(observation)
	require.True(t, ok)
	s.bw.settleAcceptedFetchObservation(later, true)
	require.Zero(t, s.bw.pendingFetchObservations)
}

// More pending registrations than the limit may be put back, as others came
// while their final responses were written. The excess is dropped, and no
// accepted one.
func TestPendingRegistrationsPutBackOverLimit(t *testing.T) {
	for _, pending := range []bool{false, true} {
		t.Run(fmt.Sprintf("pending=%v", pending), func(t *testing.T) {
			s := newFetchObserveScope(t)
			accepted := message.Token("accepted")
			require.Equal(t, codes.Content, s.fetch(accepted, nil, oscore.RequestInfo{}).code)
			const count = maxFetchObservations + maxPendingFetchObservations
			ending := make([]sendingMatch, 0, count)
			for n := range count {
				observation := fetchObservation{token: strconv.Itoa(n)}
				s.bw.rememberFetchObservation(observation, sendingMatch{code: codes.FETCH, pendingUntil: time.Now().Add(time.Minute)})
				s.bw.fetchNotificationsMutex.Lock()
				match, ok := s.bw.endFetchObservationLocked(observation)
				s.bw.fetchNotificationsMutex.Unlock()
				require.True(t, ok)
				ending = append(ending, match)
			}
			for _, match := range ending {
				s.bw.settleEndingFetchObservation(match, true)
			}
			require.Equal(t, maxPendingFetchObservations, s.bw.pendingFetchObservations)
			last := message.Token("last")
			if pending {
				s.registerSeparately(last, oscore.RequestInfo{})
			} else {
				require.Equal(t, codes.Content, s.fetch(last, nil, oscore.RequestInfo{}).code)
			}
			require.Equal(t, maxPendingFetchObservations, s.bw.pendingFetchObservations)
			for _, token := range []message.Token{accepted, last} {
				_, remembered := s.bw.fetchObservations[newFetchObservation(s.remote.String(), token, blockProtectionIdentity{})]
				require.True(t, remembered, "%s", token)
			}
		})
	}
}

// A pending registration that a final response ended is counted again when it
// is put back, as that response was not sent.
func TestPendingRegistrationPutBackIsCounted(t *testing.T) {
	s := newFetchObserveScope(t)
	token := message.Token{0x01}
	s.registerSeparately(token, oscore.RequestInfo{})
	require.Equal(t, 1, s.bw.pendingFetchObservations)
	s.bw.fetchNotificationsMutex.Lock()
	match, ok := s.bw.endFetchObservationLocked(newFetchObservation(s.remote.String(), token, blockProtectionIdentity{}))
	s.bw.fetchNotificationsMutex.Unlock()
	require.True(t, ok)
	require.Zero(t, s.bw.pendingFetchObservations)
	s.bw.settleEndingFetchObservation(match, true)
	require.Equal(t, 1, s.bw.pendingFetchObservations)
	require.True(t, s.resumesNotification(token))
	require.Zero(t, s.bw.pendingFetchObservations)
}

func TestFinalResponseWrittenByHandlerDropsTransfersOfReplacedFetchObservation(t *testing.T) {
	var plain oscore.RequestInfo
	token := message.Token{0x01}
	block1, err := EncodeBlockOption(SZX1024, 1, false)
	require.NoError(t, err)
	s := newFetchObserveScope(t)
	require.Equal(t, codes.Content, s.fetch(token, nil, plain).code)
	// The handler answers a request for another resource, so a continuation
	// of the observation it replaced must not read that response.
	s.registerWithoutResponse(token, func(*responsewriter.ResponseWriter[*testClient]) { s.final(token, plain, 'Z') },
		message.Option{ID: message.URIQuery, Value: []byte("other")})
	require.Empty(t, s.bw.fetchObservations)
	require.Equal(t, codes.RequestEntityIncomplete, s.fetch(message.Token{0x02}, &block1, plain).code)
}

func TestPendingFetchObservationsDoNotEvictAcceptedOnes(t *testing.T) {
	s := newFetchObserveScope(t)
	for n := range maxFetchObservations {
		s.bw.rememberFetchObservation(fetchObservation{token: strconv.Itoa(n)}, sendingMatch{code: codes.FETCH})
	}
	pending := func(n int) message.Token { return message.Token("p" + strconv.Itoa(n)) }
	for n := range maxPendingFetchObservations + 1 {
		s.registerSeparately(pending(n), oscore.RequestInfo{})
	}
	require.Len(t, s.bw.fetchObservations, maxFetchObservations+maxPendingFetchObservations)
	require.Equal(t, maxPendingFetchObservations, s.bw.pendingFetchObservations)
	require.False(t, s.resumesNotification(pending(0)), "the pending registration used least recently is evicted")

	// A notification turns a pending registration into an accepted one. That
	// puts the accepted ones over their limit, and the oldest of them is
	// evicted as soon as its room is needed.
	require.True(t, s.resumesNotification(pending(1)))
	require.Equal(t, maxPendingFetchObservations-1, s.bw.pendingFetchObservations)
	s.registerSeparately(pending(0), oscore.RequestInfo{})
	require.Len(t, s.bw.fetchObservations, maxFetchObservations+maxPendingFetchObservations)
	require.NotContains(t, s.bw.fetchObservations, fetchObservation{token: "0"})
	require.Contains(t, s.bw.fetchObservations, fetchObservation{token: "1"})
}

func TestPendingFetchObservationsExpire(t *testing.T) {
	accepted := message.Token("accepted")
	s := newFetchObserveScope(t)
	require.Equal(t, codes.Content, s.fetch(accepted, nil, oscore.RequestInfo{}).code)
	for n := range 2 * keptPendingFetchObservations {
		s.registerSeparately(message.Token(strconv.Itoa(n)), oscore.RequestInfo{})
	}
	s.bw.CheckExpirations(time.Now().Add(pendingFetchObservationLifetime - time.Second))
	require.Equal(t, 2*keptPendingFetchObservations, s.bw.pendingFetchObservations)
	s.bw.CheckExpirations(time.Now().Add(pendingFetchObservationLifetime + time.Second))
	require.Equal(t, keptPendingFetchObservations, s.bw.pendingFetchObservations)
	require.Len(t, s.bw.fetchObservations, keptPendingFetchObservations+1)
	require.True(t, s.resumesNotification(accepted))
}

func TestFetchObservationSizeDoesNotDependOnRequestOptions(t *testing.T) {
	const tags = 1000
	options := make([]message.Option, 0, 1+tags)
	options = append(options, message.Option{ID: message.OSCORE, Value: make([]byte, 1000)})
	for range tags {
		options = append(options, message.Option{ID: message.RequestTag})
	}
	s := newFetchObserveScope(t)
	s.registerWithoutResponse(message.Token{0x01}, func(*responsewriter.ResponseWriter[*testClient]) {}, options...)
	require.Len(t, s.bw.fetchObservations, 1)
	for observation, entry := range s.bw.fetchObservations {
		require.Len(t, entry.match.requestTag, sha256.Size)
		require.Len(t, observation.identity.rawOption, sha256.Size)
	}
}
