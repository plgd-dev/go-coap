package blockwise

import (
	"bytes"
	"net"
	"sync"
	"testing"
	"time"

	"github.com/plgd-dev/go-coap/v3/message"
	"github.com/plgd-dev/go-coap/v3/message/codes"
	"github.com/plgd-dev/go-coap/v3/net/responsewriter"
	"github.com/plgd-dev/go-coap/v3/pkg/cache"
	"github.com/stretchr/testify/require"
)

// A response of an older registration that is sent in one message drops the
// transfers it supersedes, those of its registration and older ones, but not
// the transfer of a registration made meanwhile (RFC 7641 section 4.1).
func TestResponseSentInOneMessageKeepsTheTransferOfANewerRegistration(t *testing.T) {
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
	storeFetchObserveTransferOf(t, bw, cc, remote, token, 41, older)
	newer := register()
	newerTransfer := storeFetchObserveTransferOf(t, bw, cc, remote, token, 42, newer)

	for _, endsObservation := range []bool{false, true} {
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
		require.NoError(t, bw.startSendingMessage(w, SZX1024, 64*1024, block, 43, sendingMatch{
			code: codes.FETCH, endpoint: remote.String(), generation: older,
			endsObservation: endsObservation, supersedesObservation: true,
		}))
		cc.ReleaseMessage(w.Message())
		require.Nil(t, bw.sendingMessagesCache.Load(41), "the transfer of its own registration is dropped")
		require.NotNil(t, bw.sendingMessagesCache.Load(42), "the transfer of the newer registration is kept")
		require.False(t, newerTransfer.superseded.Load())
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

	require.False(t, bw.trackStoredFetchObservationTransfer(42, element))
	require.Empty(t, observationTransfers(bw, fetchObservationOf(sending)))
	require.False(t, bw.hasFetchObservationState(fetchObservationOf(sending)))

	bw.sendingMessagesCache.Store(42, element)
	require.True(t, bw.trackStoredFetchObservationTransfer(42, element))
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
// registration, in the same step as it checks the registration again: a
// registration made in between, with the same endpoint, token and OSCORE
// identity, keeps the transfer of its response (RFC 7641 section 4.1), and the
// notification is stored under it.
func TestNotificationWithoutARegistrationKeepsTheTransferOfANewRegistration(t *testing.T) {
	cc := newTestClient()
	bw := New(cc, time.Minute, func(error) {}, nil)
	remote := &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 5683}
	token := message.Token{0x01}
	observation := newFetchObservation(remote.String(), token, blockProtectionIdentity{})
	// The transfer of a registration that was evicted, so the observation has
	// state but no registration.
	evicted := storeFetchObserveTransfer(t, bw, cc, remote, token, 41)
	var generation uint64
	var newTransfer *sendingMessage
	bw.afterFetchObservationMiss = func() {
		bw.afterFetchObservationMiss = nil
		generation = bw.replaceFetchObservation(observation, sendingMatch{code: codes.FETCH, endpoint: remote.String()})
		newTransfer = storeFetchObserveTransferOf(t, bw, cc, remote, token, 42, generation)
	}

	notification := cc.AcquireMessage(t.Context())
	defer cc.ReleaseMessage(notification)
	notification.SetCode(codes.Content)
	notification.SetToken(token)
	notification.SetObserve(3)
	match := bw.trackWrittenResponse(notification, remote.String(), blockProtectionIdentity{})

	require.NotNil(t, newTransfer, "the registration was made between the lookups")
	require.True(t, evicted.superseded.Load(), "the transfer of the evicted registration is dropped")
	require.NotNil(t, bw.sendingMessagesCache.Load(42), "the transfer of the new registration is kept")
	require.False(t, newTransfer.superseded.Load())
	require.Equal(t, generation, match.generation, "the notification is stored under the new registration")
	require.True(t, match.supersedesObservation)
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
	evicted := storeFetchObserveTransfer(t, bw, cc, remote, token, 41)
	register := func() {
		bw.afterFetchObservationMiss = nil
		generation := bw.replaceFetchObservation(observation, sendingMatch{code: codes.FETCH, endpoint: remote.String()})
		storeFetchObserveTransferOf(t, bw, cc, remote, token, 42, generation)
	}
	bw.afterFetchObservationMiss = register

	final := cc.AcquireMessage(t.Context())
	defer cc.ReleaseMessage(final)
	final.SetCode(codes.Content)
	final.SetToken(token)
	match := bw.trackWrittenResponse(final, remote.String(), blockProtectionIdentity{})
	require.False(t, match.endsObservation)
	require.True(t, evicted.superseded.Load(), "the transfer of the evicted registration is dropped")
	if bw.afterFetchObservationMiss != nil {
		// The final response checked and dropped in one step; the
		// registration comes after it.
		register()
	}

	_, ok := bw.fetchObservationMatch(observation)
	require.True(t, ok, "the later registration is remembered")
	require.NotNil(t, bw.sendingMessagesCache.Load(42), "the transfer of the later registration is kept")
}
