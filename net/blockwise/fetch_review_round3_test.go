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
	olderTransfer := storeFetchObserveTransfer(t, bw, cc, remote, token, 41)
	olderTransfer.generation = older
	newer := register()
	newerTransfer := storeFetchObserveTransfer(t, bw, cc, remote, token, 42)
	newerTransfer.generation = newer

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
// token, a safe method sends the response without storing it, as for another
// OSCORE identity; an unsafe one is refused, as its later blocks could be
// served only by repeating the request.
func TestStoredTransferCollisionWithATrackedRequest(t *testing.T) {
	cc := newTestClient()
	msg := cc.AcquireMessage(t.Context())
	defer cc.ReleaseMessage(msg)
	tracked := newSendingMessage(msg)
	tracked.trackedRequest = true
	for code, want := range map[codes.Code]error{
		codes.GET:   nil,
		codes.FETCH: nil,
		codes.POST:  errBlock2TransferKeyHeldByRequest,
		codes.PUT:   errBlock2TransferKeyHeldByRequest,
	} {
		require.ErrorIs(t, storedTransferCollision(tracked, sendingMatch{code: code}, msg, msg), want, code)
		if want == nil {
			require.NoError(t, storedTransferCollision(tracked, sendingMatch{code: code}, msg, msg), code)
		}
	}
	other := newSendingMessage(msg)
	other.identity = blockProtectionIdentity{protected: true}
	require.ErrorIs(t, storedTransferCollision(other, sendingMatch{code: codes.FETCH}, msg, msg), ErrBlock2TransferIdentityMismatch)
}
