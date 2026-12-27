package blockwise

import (
	"bytes"
	"context"
	"fmt"
	"net"
	"sync"
	"testing"
	"time"

	"github.com/plgd-dev/go-coap/v3/message"
	"github.com/plgd-dev/go-coap/v3/message/codes"
	"github.com/plgd-dev/go-coap/v3/message/pool"
	"github.com/plgd-dev/go-coap/v3/net/oscore"
	"github.com/plgd-dev/go-coap/v3/net/responsewriter"
	"github.com/plgd-dev/go-coap/v3/pkg/cache"
	"github.com/stretchr/testify/require"
)

// A response of an older registration that is sent in one message drops the
// transfers it supersedes, those of its registration and older ones, but not
// the transfer of a registration made meanwhile (RFC 7641 section 4.1).
func TestResponseSentInOneMessageKeepsTheTransferOfANewerRegistration(t *testing.T) {
	for _, endsObservation := range []bool{false, true} {
		t.Run(fmt.Sprintf("endsObservation=%v", endsObservation), func(t *testing.T) {
			cc := newTestClient()
			bw := New(cc, time.Minute, func(error) {}, nil)
			remote := &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 5683}
			token := message.Token{0x01}
			observation := newFetchObservation(remote.String(), token, blockProtectionIdentity{})
			register := func() uint64 {
				bw.rememberFetchObservation(observation, sendingMatch{code: codes.FETCH, endpoint: remote.String()})
				registered, ok := bw.fetchObservationMatch(observation)
				require.True(t, ok)
				return registered.generation
			}
			older := register()
			olderTransfer := storeFetchObserveTransferOf(t, bw, cc, remote, token, testKey(41), older)
			newer := register()
			newerTransfer := storeFetchObserveTransferOf(t, bw, cc, remote, token, testKey(42), newer)
			require.NotNil(t, bw.sendingMessagesCache.Load(testKey(41)), "the transfer of the older registration is stored")

			msg := cc.AcquireMessage(t.Context())
			msg.SetCode(codes.Content)
			msg.SetToken(token)
			if !endsObservation {
				msg.SetObserve(3)
			}
			msg.SetBody(bytes.NewReader([]byte("small")))
			w := responsewriter.New(msg, cc)
			block, err := EncodeBlockOption(SZX1024, 0, true)
			require.NoError(t, err)
			_, startErr := bw.startSendingMessage(w, SZX1024, 64*1024, block, testKey(43), sendingMatch{
				code: codes.FETCH, endpoint: remote.String(), generation: older,
				endsObservation: endsObservation, supersedesObservation: true,
			})
			require.NoError(t, startErr)
			cc.ReleaseMessage(w.Message())
			require.Nil(t, bw.sendingMessagesCache.Load(testKey(41)), "the transfer of its own registration is dropped")
			require.True(t, olderTransfer.superseded.Load())
			require.NotNil(t, bw.sendingMessagesCache.Load(testKey(42)), "the transfer of the newer registration is kept")
			require.False(t, newerTransfer.superseded.Load())
		})
	}
}

// A transfer that the cache drops before it is tracked, e.g. as expired, is
// not left tracked: the entry would keep its body alive and the observation
// would look active.
func TestFetchObservationTransferDroppedBeforeTrackingIsNotTracked(t *testing.T) {
	cc := newTestClient()
	bw := New(cc, time.Minute, func(error) {}, nil)
	remote := &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 5683}
	token := message.Token{0x01}
	msg := cc.AcquireMessage(t.Context())
	defer cc.ReleaseMessage(msg)
	msg.SetToken(token)
	sending := newSendingMessage(msg)
	sending.requestCode = codes.FETCH
	sending.endpoint = remote.String()
	sending.observation = true
	sending.observationToken = string(token)
	element := cache.NewElement(sending, time.Now().Add(-time.Second), nil)

	require.False(t, bw.trackStoredFetchObservationTransfer(testKey(42), element))
	require.Empty(t, observationTransfers(bw, fetchObservationOf(sending)))
	require.False(t, bw.hasFetchObservationState(fetchObservationOf(sending)))

	bw.sendingMessagesCache.Store(testKey(42), element)
	require.True(t, bw.trackStoredFetchObservationTransfer(testKey(42), element))
	require.Len(t, observationTransfers(bw, fetchObservationOf(sending)), 1)
}

// A response written outside a handler for a token without a FETCH
// observation, a notification of a GET observation or a final response,
// does not take fetchNotificationsMutex.
func TestResponsesWithoutAFetchObservationTakeNoLock(t *testing.T) {
	cc := newTestClient()
	bw := New(cc, time.Minute, func(error) {}, nil)
	remote := &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 5683}
	for _, observe := range []bool{false, true} {
		bw.fetchNotificationsMutex.Lock()
		var unlockOnce sync.Once
		unlock := func() { unlockOnce.Do(bw.fetchNotificationsMutex.Unlock) }
		t.Cleanup(unlock)
		done := make(chan sendingMatch, 1)
		go func() {
			msg := cc.AcquireMessage(t.Context())
			defer cc.ReleaseMessage(msg)
			msg.SetCode(codes.Content)
			msg.SetToken(message.Token{0x01})
			if observe {
				msg.SetObserve(2)
			}
			done <- bw.trackWrittenResponse(msg, remote.String(), blockProtectionIdentity{})
		}()
		select {
		case match := <-done:
			require.False(t, match.supersedesObservation)
		case <-time.After(5 * time.Second):
			require.FailNow(t, "a response without a FETCH observation waited for fetchNotificationsMutex", "observe: %v", observe)
		}
		unlock()
	}
}

// When the key of a response holds a request this endpoint sent with the same
// token, a GET sends the response without storing it, as its continuations
// regenerate it. A method with a body, FETCH included, is refused: its
// continuations get 4.08 rather than regenerating the representation, so
// announcing more blocks would leave a response that cannot be completed.
func TestStoredTransferCollisionWithATrackedRequest(t *testing.T) {
	cc := newTestClient()
	msg := cc.AcquireMessage(t.Context())
	defer cc.ReleaseMessage(msg)
	tracked := newSendingMessage(msg)
	tracked.trackedRequest = true
	for code, want := range map[codes.Code]error{
		codes.GET:   nil,
		codes.FETCH: errBlock2TransferKeyHeldByRequest,
		codes.POST:  errBlock2TransferKeyHeldByRequest,
		codes.PUT:   errBlock2TransferKeyHeldByRequest,
	} {
		err := storedTransferCollision(tracked, sendingMatch{code: code}, msg, msg)
		if want == nil {
			require.NoError(t, err, code)
			continue
		}
		require.ErrorIs(t, err, want, code)
	}
	other := newSendingMessage(msg)
	other.identity = blockProtectionIdentity{protected: true}
	require.ErrorIs(t, storedTransferCollision(other, sendingMatch{code: codes.FETCH}, msg, msg), ErrBlock2TransferIdentityMismatch)
}

// A notification written outside a handler that finds no FETCH registration
// drops the transfers of the observation, which belong to no remembered
// registration, in the same step as it checks the registration again. A
// registration with another query made in between, with the same endpoint,
// token and OSCORE identity, keeps the transfer of its response (RFC 7641
// section 4.1). The notification answers the registration that was missed,
// so it is not stored as one of the new registration, whose payload it does
// not answer (RFC 8132 section 2): a Block2 continuation gets the blocks of
// the response to the new registration.
func TestNotificationWithoutARegistrationKeepsTheTransferOfANewRegistration(t *testing.T) {
	clientA := oscore.RequestInfo{Protected: true, RecipientID: []byte(testClientARecipientID)}
	identity := blockProtectionIdentityFromRequestInfo(clientA)
	token := message.Token{0x01}
	s := newFetchObserveScope(t)
	observation := newFetchObservation(s.remote.String(), token, identity)
	// Registration A, whose registration is evicted: its transfer remains.
	require.Equal(t, codes.Content, s.fetchQuery(token, nil, clientA, "a").code)
	evicted := observationTransfers(s.bw, observation)
	require.Len(t, evicted, 1)
	s.bw.forgetFetchObservation(observation)

	t.Cleanup(func() { afterFetchObservationMiss = nil })
	registered := false
	afterFetchObservationMiss = func() {
		afterFetchObservationMiss = nil
		// Registration B, with another query, is made after the notification
		// of A missed its registration.
		require.Equal(t, codes.Content, s.fetchQuery(token, nil, clientA, "b").code)
		registered = true
	}
	s.notify(token, clientA, 'X')
	require.True(t, registered, "the registration was made between the lookups")
	for _, sending := range evicted {
		require.True(t, sending.superseded.Load(), "the transfer of the evicted registration is dropped")
	}

	block1, err := EncodeBlockOption(SZX1024, 1, false)
	require.NoError(t, err)
	resumed := s.fetch(token, &block1, clientA)
	require.Equal(t, codes.Content, resumed.code)
	require.Equal(t, 2, s.handlerCalls, "the continuation is served from the stored transfer")
	require.Equal(t, fetchObserveRepresentation('B')[testBlock1Size:2*testBlock1Size], resumed.payload,
		"the continuation gets the response to registration B, not the notification of A")
}

// A FETCH notification whose transfer expired before it is stored, e.g. as
// its context deadline passed, is not stored, so the caller releases it.
func TestExpiredFetchNotificationIsNotStored(t *testing.T) {
	cc := newTestClient()
	bw := New(cc, time.Minute, func(error) {}, nil)
	remote := &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 5683}
	token := message.Token{0x01}
	msg := cc.AcquireMessage(t.Context())
	defer cc.ReleaseMessage(msg)
	msg.SetToken(token)
	sending := newSendingMessage(msg)
	sending.requestCode = codes.FETCH
	sending.endpoint = remote.String()
	sending.observation = true
	sending.observationToken = string(token)
	element := bw.newFetchNotificationElement(testKey(42), sending, time.Now().Add(-time.Second))

	require.False(t, bw.storeFetchNotification(testKey(42), element, false))
	_, ok := bw.sendingMessagesCache.Map.Load(testKey(42))
	require.False(t, ok)
	_, ok = bw.sendingMessagesCache.Map.Load(notificationExchangeKey(testKey(42)))
	require.False(t, ok)
	require.False(t, bw.hasFetchObservationState(fetchObservationOf(sending)))
}

// A final response written outside a handler that finds no FETCH
// registration drops the transfers of the observation in the same step, so a
// registration made just after it is neither forgotten nor loses its
// transfer.
func TestFinalResponseWithoutARegistrationKeepsALaterRegistration(t *testing.T) {
	cc := newTestClient()
	bw := New(cc, time.Minute, func(error) {}, nil)
	remote := &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 5683}
	token := message.Token{0x01}
	observation := newFetchObservation(remote.String(), token, blockProtectionIdentity{})
	evicted := storeFetchObserveTransfer(t, bw, cc, remote, token, testKey(41))
	register := func() {
		afterFetchObservationMiss = nil
		generation := bw.replaceFetchObservation(observation, sendingMatch{code: codes.FETCH, endpoint: remote.String()})
		storeFetchObserveTransferOf(t, bw, cc, remote, token, testKey(42), generation)
	}
	t.Cleanup(func() { afterFetchObservationMiss = nil })
	afterFetchObservationMiss = register

	final := cc.AcquireMessage(t.Context())
	defer cc.ReleaseMessage(final)
	final.SetCode(codes.Content)
	final.SetToken(token)
	match := bw.trackWrittenResponse(final, remote.String(), blockProtectionIdentity{})
	require.False(t, match.endsObservation)
	require.True(t, evicted.superseded.Load(), "the transfer of the evicted registration is dropped")
	if afterFetchObservationMiss != nil {
		// The final response checked and dropped in one step; the
		// registration comes after it.
		register()
	}

	_, ok := bw.fetchObservationMatch(observation)
	require.True(t, ok, "the later registration is remembered")
	require.NotNil(t, bw.sendingMessagesCache.Load(testKey(42)), "the transfer of the later registration is kept")
}

// A final response written outside a handler while the token has no FETCH
// registration, such as one ending an observation whose registration was
// evicted, may be written while a new registration with the token is
// handled, after the registration was looked up and before it is remembered.
// It is stored under the key of its token without a matching key, so it is
// not indexed; a Block2 continuation of the registration, looked up under the
// key of its request or through the index, gets the blocks of the latest
// notification of the registration, not of the final response (RFC 7959
// section 2.6).
func TestFinalResponseWrittenWhileARegistrationIsHandledIsNotContinued(t *testing.T) {
	clientA := oscore.RequestInfo{Protected: true, RecipientID: []byte(testClientARecipientID)}
	token := message.Token{0x01}
	s := newFetchObserveScope(t)

	req := s.cc.AcquireMessage(t.Context())
	defer s.cc.ReleaseMessage(req)
	req.SetCode(codes.FETCH)
	req.SetType(message.Confirmable)
	req.SetToken(token)
	require.NoError(t, req.SetPath("/fetch"))
	req.SetContentFormat(message.AppJSON)
	req.SetContext(oscore.ContextWithRequestInfo(req.Context(), clientA))
	req.SetObserve(0)
	req.SetBody(bytes.NewReader([]byte("query")))
	resp := s.cc.AcquireMessage(t.Context())
	resp.SetToken(token)
	w := responsewriter.New(resp, s.cc)
	defer func() { s.cc.ReleaseMessage(w.Message()) }()
	s.bw.Handle(w, req, SZX1024, 64*1024, s.remote, func(w *responsewriter.ResponseWriter[*testClient], _ *pool.Message) {
		// The application ends an earlier observation with this token, whose
		// registration is no longer remembered, while it answers the new one.
		final := s.cc.AcquireMessage(oscore.ContextWithRequestInfo(t.Context(), clientA))
		defer s.cc.ReleaseMessage(final)
		final.SetCode(codes.Content)
		final.SetToken(token)
		final.SetBody(bytes.NewReader(fetchObserveRepresentation('F')))
		require.NoError(t, s.bw.WriteMessage(final, SZX1024, 64*1024, s.remote, func(m *pool.Message) error {
			s.cc.ReleaseMessage(m)
			return nil
		}))
		require.NoError(t, w.SetResponse(codes.Content, message.TextPlain, bytes.NewReader(fetchObserveRepresentation('A'))))
		w.Message().SetObserve(1)
	})
	require.Equal(t, codes.Content, w.Message().Code())
	finalKey, err := getExchangeKey(token, s.remote)
	require.NoError(t, err)
	finalKey = scopeExchangeKeyToIdentity(finalKey, blockProtectionIdentityFromRequestInfo(clientA))
	final := s.bw.sendingMessagesCache.Load(finalKey)
	require.NotNil(t, final, "the final response is stored under the key of its token")
	require.Zero(t, final.Data().matchingKey.Load(), "and is not indexed")

	// A notification of the new registration, written outside a handler as
	// the final response was, has the key of the final response, so it is
	// stored under notificationExchangeKey.
	s.notify(token, clientA, 'X')

	block1, err := EncodeBlockOption(SZX1024, 1, false)
	require.NoError(t, err)
	resumed := s.fetch(token, &block1, clientA)
	require.Equal(t, codes.Content, resumed.code)
	require.Equal(t, 0, s.handlerCalls, "the continuation is served from the stored transfer")
	require.Equal(t, fetchObserveRepresentation('X')[testBlock1Size:2*testBlock1Size], resumed.payload)
}

// A FETCH notification that supersedes the transfer of its observation does
// so also when its own transfer expired before it was stored: its first
// block is still sent, so a Block2 continuation must not get a later block of
// the superseded representation, which would combine two representations
// (RFC 7959 section 2.6).
func TestExpiredFetchNotificationStillSupersedesItsObservation(t *testing.T) {
	clientA := oscore.RequestInfo{Protected: true, RecipientID: []byte(testClientARecipientID)}
	token := message.Token{0x01}
	s := newFetchObserveScope(t)
	require.Equal(t, codes.Content, s.fetch(token, nil, clientA).code)

	ctx, cancel := context.WithDeadline(oscore.ContextWithRequestInfo(t.Context(), clientA), time.Now().Add(-time.Second))
	defer cancel()
	notification := s.cc.AcquireMessage(ctx)
	defer s.cc.ReleaseMessage(notification)
	notification.SetCode(codes.Content)
	notification.SetToken(token)
	notification.SetObserve(2)
	notification.SetBody(bytes.NewReader(fetchObserveRepresentation('X')))
	var sent []byte
	require.NoError(t, s.bw.WriteMessage(notification, SZX1024, 64*1024, s.remote, func(m *pool.Message) error {
		defer s.cc.ReleaseMessage(m)
		body, err := m.ReadBody()
		require.NoError(t, err)
		sent = body
		return nil
	}))
	require.Equal(t, fetchObserveRepresentation('X')[:testBlock1Size], sent, "the first block of the notification is sent")

	block1, err := EncodeBlockOption(SZX1024, 1, false)
	require.NoError(t, err)
	resumed := s.fetch(token, &block1, clientA)
	require.NotEqual(t, fetchObserveRepresentation('A')[testBlock1Size:2*testBlock1Size], resumed.payload,
		"the continuation does not get a block of the superseded representation")
	require.Equal(t, codes.RequestEntityIncomplete, resumed.code, "the client registers again")
	require.Equal(t, 1, s.handlerCalls)
}
