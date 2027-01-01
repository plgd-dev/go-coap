package blockwise

import (
	"bytes"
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

// testSendingEndpoint is the endpoint of the transfers of FETCH observations.
const testSendingEndpoint = "192.0.2.2:5683"

func newLimitedSendingBlockWise(t *testing.T, maxEntries int) *BlockWise[*testClient] {
	t.Helper()
	bw := New(newTestClient(), time.Minute, func(error) {}, nil)
	bw.SetSendingMessagesCacheMaxEntries(maxEntries)
	return bw
}

// fillSendingMessagesCache stores a transfer under each of keys.
func fillSendingMessagesCache(t *testing.T, bw *BlockWise[*testClient], keys ...blockwiseKey) {
	t.Helper()
	for _, key := range keys {
		msg := bw.cc.AcquireMessage(t.Context())
		msg.SetCode(codes.Content)
		_, loaded, err := bw.storeSendingMessage(key, newSendingMessage(msg), time.Now().Add(time.Minute))
		require.NoError(t, err)
		require.False(t, loaded)
	}
}

func TestSendingReservationsBoundStores(t *testing.T) {
	bw := newLimitedSendingBlockWise(t, 3)
	fillSendingMessagesCache(t, bw, testKey(1))

	releaseFirst, ok := bw.reserveSendingTransfer()
	require.True(t, ok)
	releaseSecond, ok := bw.reserveSendingTransfer()
	require.True(t, ok)
	_, ok = bw.reserveSendingTransfer()
	require.False(t, ok, "the stored transfer and the reservations take every entry")

	// A store without a reservation does not take a reserved entry.
	msg := bw.cc.AcquireMessage(t.Context())
	defer bw.cc.ReleaseMessage(msg)
	_, _, err := bw.storeSendingMessage(testKey(2), newSendingMessage(msg), time.Now().Add(time.Minute))
	require.ErrorIs(t, err, ErrSendingMessagesCacheFull)

	releaseFirst()
	fillSendingMessagesCache(t, bw, testKey(2))
	releaseSecond()
	require.Equal(t, 2, bw.sendingMessagesCache.Length())
	releaseThird, ok := bw.reserveSendingTransfer()
	require.True(t, ok, "a released reservation frees its entry")
	defer releaseThird()
	_, ok = bw.reserveSendingTransfer()
	require.False(t, ok)
}

func TestSendingMessagesCacheReclaimsExpiredEntries(t *testing.T) {
	bw := newLimitedSendingBlockWise(t, 1)
	msg := bw.cc.AcquireMessage(t.Context())
	_, _, err := bw.storeSendingMessage(testKey(1), newSendingMessage(msg), time.Now().Add(-time.Second))
	require.NoError(t, err)

	// The expired transfer is reclaimed by the store that finds the cache full.
	fillSendingMessagesCache(t, bw, testKey(2))
	require.Nil(t, bw.sendingMessagesCache.Load(testKey(1)))

	// A later full store does not scan the cache again right away.
	bw.sendingReclaimedAt.Store(time.Now().Add(time.Hour).UnixNano())
	expired := bw.sendingMessagesCache.Load(testKey(2))
	expired.ValidUntil.Store(time.Now().Add(-time.Second))
	msg = bw.cc.AcquireMessage(t.Context())
	defer bw.cc.ReleaseMessage(msg)
	_, _, err = bw.storeSendingMessage(testKey(3), newSendingMessage(msg), time.Now().Add(time.Minute))
	require.ErrorIs(t, err, ErrSendingMessagesCacheFull)
	bw.sendingReclaimedAt.Store(time.Now().Add(-time.Hour).UnixNano())
	fillSendingMessagesCache(t, bw, testKey(3))
}

func TestDoIsNotLimitedBySendingMessagesCache(t *testing.T) {
	bw := newLimitedSendingBlockWise(t, 1)
	fillSendingMessagesCache(t, bw, testKey(1))

	req := bw.cc.AcquireMessage(t.Context())
	defer bw.cc.ReleaseMessage(req)
	req.SetCode(codes.GET)
	req.SetToken(message.Token{0x02})
	resp, err := bw.Do(req, SZX16, 1024, nil, func(*pool.Message) (*pool.Message, error) {
		resp := bw.cc.AcquireMessage(t.Context())
		resp.SetCode(codes.Content)
		resp.SetToken(message.Token{0x02})
		return resp, nil
	})
	require.NoError(t, err)
	bw.cc.ReleaseMessage(resp)
}

func TestNotificationRetrievalIsLimitedBySendingMessagesCache(t *testing.T) {
	bw := newLimitedSendingBlockWise(t, 1)
	fillSendingMessagesCache(t, bw, testKey(1))

	sent := bw.cc.AcquireMessage(t.Context())
	defer bw.cc.ReleaseMessage(sent)
	sent.SetCode(codes.GET)
	sent.SetToken(message.Token{0x02})
	notification := bw.cc.AcquireMessage(t.Context())
	defer bw.cc.ReleaseMessage(notification)
	notification.SetCode(codes.Content)
	notification.SetToken(message.Token{0x02})
	notification.SetObserve(2)
	_, _, err := bw.handleObserveResponse(sent, notification, nil)
	require.ErrorIs(t, err, ErrSendingMessagesCacheFull)
	require.Equal(t, 1, bw.sendingMessagesCache.Length())
}

func TestWriteMessageFailsWhenSendingMessagesCacheIsFull(t *testing.T) {
	bw := newLimitedSendingBlockWise(t, 1)
	fillSendingMessagesCache(t, bw, testKey(1))

	msg := bw.cc.AcquireMessage(t.Context())
	defer bw.cc.ReleaseMessage(msg)
	msg.SetCode(codes.Content)
	msg.SetToken(message.Token{0x02})
	msg.SetBody(bytes.NewReader(make([]byte, 2*SZX16.Size())))
	written := false
	err := bw.WriteMessage(msg, SZX16, 1024, nil, func(*pool.Message) error {
		written = true
		return nil
	})
	require.ErrorIs(t, err, ErrSendingMessagesCacheFull)
	require.False(t, written)

	// A message in one block needs no transfer.
	msg.SetBody(bytes.NewReader(make([]byte, SZX16.Size())))
	require.NoError(t, bw.WriteMessage(msg, SZX16, 1024, nil, func(*pool.Message) error {
		written = true
		return nil
	}))
	require.True(t, written)
}

func TestFetchNotificationReplacesItsTransferWhenSendingMessagesCacheIsFull(t *testing.T) {
	bw := newLimitedSendingBlockWise(t, 1)
	key := testKey(42)
	newElement := func(token string) *cache.Element[*sendingMessage] {
		msg := bw.cc.AcquireMessage(t.Context())
		t.Cleanup(func() { bw.cc.ReleaseMessage(msg) })
		sending := newSendingMessage(msg)
		sending.requestCode = codes.FETCH
		sending.endpoint = testSendingEndpoint
		sending.observation = true
		sending.observationToken = token
		return bw.newFetchNotificationElement(key, sending, time.Now().Add(time.Minute))
	}
	first := newElement("a")
	require.True(t, bw.storeFetchNotification(key, first, false))

	// The cache is full, but a notification of the same observation replaces
	// the transfer of its observation.
	second := newElement("a")
	require.True(t, bw.storeFetchNotification(key, second, false))
	require.Same(t, second, bw.sendingMessagesCache.Load(key))

	// One of another observation needs a new entry, which is not free.
	stored, err := bw.storeFetchNotificationFor(key, newElement("b"), sendingMatch{})
	require.ErrorIs(t, err, ErrSendingMessagesCacheFull)
	require.False(t, stored)
	require.Nil(t, bw.sendingMessagesCache.Load(notificationExchangeKey(key)))
	require.Equal(t, 1, bw.sendingMessagesCache.Length())

	// A reserved response is stored without the limit.
	stored, err = bw.storeFetchNotificationFor(key, newElement("c"), sendingMatch{reserved: true})
	require.NoError(t, err)
	require.True(t, stored)
	require.Equal(t, 2, bw.sendingMessagesCache.Length())
}

func TestFullSendingMessagesCacheReplacesExpiredEntryUnderKey(t *testing.T) {
	bw := newLimitedSendingBlockWise(t, 1)
	release, ok := bw.reserveSendingTransfer()
	require.True(t, ok)
	defer release()
	// A reserved store takes the entry; then it expires.
	msg := bw.cc.AcquireMessage(t.Context())
	_, _, err := bw.storeSendingMessageLimited(testKey(1), newSendingMessage(msg), time.Now().Add(-time.Second), false)
	require.NoError(t, err)
	bw.sendingReclaimedAt.Store(time.Now().Add(time.Hour).UnixNano())

	// Every entry is reserved, but the expired one under the key is replaced.
	fillSendingMessagesCache(t, bw, testKey(1))
	msg = bw.cc.AcquireMessage(t.Context())
	defer bw.cc.ReleaseMessage(msg)
	_, _, err = bw.storeSendingMessage(testKey(2), newSendingMessage(msg), time.Now().Add(time.Minute))
	require.ErrorIs(t, err, ErrSendingMessagesCacheFull)
}

func TestDoRequestsDoNotCountAgainstSendingMessagesCacheLimit(t *testing.T) {
	bw := newLimitedSendingBlockWise(t, 1)
	req := bw.cc.AcquireMessage(t.Context())
	defer bw.cc.ReleaseMessage(req)
	req.SetCode(codes.GET)
	req.SetToken(message.Token{0x01})
	resp, err := bw.Do(req, SZX16, 1024, nil, func(*pool.Message) (*pool.Message, error) {
		// While the request waits for its response, the peer can still get
		// the entry.
		release, ok := bw.reserveSendingTransfer()
		require.True(t, ok)
		release()
		fillSendingMessagesCache(t, bw, testKey(2))
		resp := bw.cc.AcquireMessage(t.Context())
		resp.SetCode(codes.Content)
		resp.SetToken(message.Token{0x01})
		return resp, nil
	})
	require.NoError(t, err)
	bw.cc.ReleaseMessage(resp)
}

func TestFetchNotificationWithoutTransferFailsWhenSendingMessagesCacheIsFull(t *testing.T) {
	bw := newLimitedSendingBlockWise(t, 1)
	fillSendingMessagesCache(t, bw, testKey(1))
	token := message.Token{0x09}
	send := func(size int64) error {
		msg := bw.cc.AcquireMessage(t.Context())
		msg.SetCode(codes.Content)
		msg.SetToken(token)
		msg.SetObserve(2)
		msg.SetBody(bytes.NewReader(make([]byte, size)))
		w := responsewriter.New(msg, bw.cc)
		defer bw.cc.ReleaseMessage(w.Message())
		block, err := EncodeBlockOption(SZX16, 0, true)
		require.NoError(t, err)
		_, err = bw.startSendingTransfer(w, SZX16, 1024, block, tokenExchangeKey(token), sendingMatch{code: codes.FETCH, endpoint: testSendingEndpoint})
		return err
	}
	// The observation has no transfer to replace, and its blocks could not
	// be retrieved.
	require.ErrorIs(t, send(2*SZX16.Size()), ErrSendingMessagesCacheFull)
	// A notification in one block needs no transfer.
	require.NoError(t, send(SZX16.Size()))
	require.Equal(t, 1, bw.sendingMessagesCache.Length())
}

func TestFetchNotificationKeepsObservationTransfersWhenSendingMessagesCacheIsFull(t *testing.T) {
	bw := newLimitedSendingBlockWise(t, 1)
	newElement := func(key blockwiseKey) *cache.Element[*sendingMessage] {
		msg := bw.cc.AcquireMessage(t.Context())
		t.Cleanup(func() { bw.cc.ReleaseMessage(msg) })
		sending := newSendingMessage(msg)
		sending.requestCode = codes.FETCH
		sending.endpoint = testSendingEndpoint
		sending.observation = true
		sending.observationToken = "a"
		return bw.newFetchNotificationElement(key, sending, time.Now().Add(time.Minute))
	}
	// The only entry is reserved, and its response, a transfer of the
	// observation, is stored under another key.
	release, ok := bw.reserveSendingTransfer()
	require.True(t, ok)
	defer release()
	oldKey, key := testKey(7), testKey(42)
	old := newElement(oldKey)
	stored, err := bw.storeFetchNotificationFor(oldKey, old, sendingMatch{reserved: true})
	require.NoError(t, err)
	require.True(t, stored)

	// A newer notification that needs a free entry is not stored, and the
	// client can still retrieve the transfer it would have replaced.
	stored, err = bw.storeFetchNotificationFor(key, newElement(key), sendingMatch{supersedesObservation: true})
	require.ErrorIs(t, err, ErrSendingMessagesCacheFull)
	require.False(t, stored)
	require.Same(t, old, bw.sendingMessagesCache.Load(oldKey))
	require.False(t, old.Data().superseded.Load())
}

func TestRefusedLastBlock1BlockKeepsTransferOnce(t *testing.T) {
	bw := newLimitedSendingBlockWise(t, 1)
	fillSendingMessagesCache(t, bw, testKey(1))
	token := message.Token("upload")
	send := func(num int64, more bool, body []byte) codes.Code {
		req := bw.cc.AcquireMessage(t.Context())
		defer bw.cc.ReleaseMessage(req)
		req.SetCode(codes.POST)
		req.SetToken(token)
		block, err := EncodeBlockOption(SZX16, num, more)
		require.NoError(t, err)
		req.SetOptionUint32(message.Block1, block)
		req.SetBody(bytes.NewReader(body))
		w := responsewriter.New(bw.cc.AcquireMessage(t.Context()), bw.cc)
		defer bw.cc.ReleaseMessage(w.Message())
		bw.Handle(w, req, SZX16, 1024, nil, func(w *responsewriter.ResponseWriter[*testClient], _ *pool.Message) {
			w.Message().SetCode(codes.Changed)
		})
		return w.Message().Code()
	}
	require.Equal(t, codes.Continue, send(0, true, make([]byte, SZX16.Size())))
	element := bw.receivingMessagesCache.Load(tokenExchangeKey(token))
	require.NotNil(t, element)

	// The transfer would expire soon; the refusal of its last block keeps it
	// for the transfer timeout from now.
	soon := time.Now().Add(10 * time.Second)
	element.ValidUntil.Store(soon)
	require.Equal(t, codes.ServiceUnavailable, send(1, false, []byte("q")))
	require.True(t, element.ValidUntil.Load().After(time.Now().Add(30*time.Second)))
	require.Same(t, element, bw.receivingMessagesCache.Load(tokenExchangeKey(token)))

	// It does so only once.
	element.ValidUntil.Store(soon)
	require.Equal(t, codes.ServiceUnavailable, send(1, false, []byte("q")))
	require.Equal(t, soon, element.ValidUntil.Load())
}

func TestWriteMessageRequestsAreNotLimitedBySendingMessagesCache(t *testing.T) {
	bw := newLimitedSendingBlockWise(t, 1)
	fillSendingMessagesCache(t, bw, testKey(1))

	req := bw.cc.AcquireMessage(t.Context())
	defer bw.cc.ReleaseMessage(req)
	req.SetCode(codes.POST)
	req.SetToken(message.Token{0x02})
	req.SetBody(bytes.NewReader(make([]byte, 2*SZX16.Size())))
	require.NoError(t, bw.WriteMessage(req, SZX16, 1024, nil, func(m *pool.Message) error {
		bw.cc.ReleaseMessage(m)
		return nil
	}))
	require.Equal(t, 2, bw.sendingMessagesCache.Length())
	require.Equal(t, int64(1), bw.sendingTracked.Load())
	_, ok := bw.reserveSendingTransfer()
	require.False(t, ok, "the request does not free an entry for the peer either")

	// It is no longer counted once it is removed.
	bw.deleteSendingMessage(tokenExchangeKey(message.Token{0x02}))
	require.Zero(t, bw.sendingTracked.Load())
}

func TestDoRequestIsUncountedWhenItExpires(t *testing.T) {
	bw := newLimitedSendingBlockWise(t, 1)
	req := bw.cc.AcquireMessage(t.Context())
	defer bw.cc.ReleaseMessage(req)
	req.SetCode(codes.GET)
	req.SetToken(message.Token{0x01})
	resp, err := bw.Do(req, SZX16, 1024, nil, func(*pool.Message) (*pool.Message, error) {
		require.Equal(t, int64(1), bw.sendingTracked.Load())
		bw.sendingMessagesCache.Load(tokenExchangeKey(message.Token{0x01})).ValidUntil.Store(time.Now().Add(-time.Second))
		bw.CheckExpirations(time.Now())
		require.Zero(t, bw.sendingTracked.Load())
		resp := bw.cc.AcquireMessage(t.Context())
		resp.SetCode(codes.Content)
		return resp, nil
	})
	require.NoError(t, err)
	bw.cc.ReleaseMessage(resp)
	require.Zero(t, bw.sendingTracked.Load())
}

func TestLocalRequestIsUncountedWhenItsKeyIsTaken(t *testing.T) {
	bw := newLimitedSendingBlockWise(t, 2)
	token := message.Token{0x03}
	fillSendingMessagesCache(t, bw, tokenExchangeKey(token))

	req := bw.cc.AcquireMessage(t.Context())
	defer bw.cc.ReleaseMessage(req)
	req.SetCode(codes.POST)
	req.SetToken(token)
	req.SetBody(bytes.NewReader(make([]byte, 2*SZX16.Size())))
	_ = bw.WriteMessage(req, SZX16, 1024, nil, func(m *pool.Message) error {
		bw.cc.ReleaseMessage(m)
		return nil
	})
	require.Equal(t, 1, bw.sendingMessagesCache.Length())
	require.Zero(t, bw.sendingTracked.Load(), "a request that is not stored is not counted")
}

// TestFetchNotificationTakesNoEntryAnotherStoreCountsOn checks that a FETCH
// notification that needs a new entry and the response to a request, which
// reserved its entry before its handler ran, never both get the only entry.
// A store without a reservation may still race with a reserved one; that is
// the bound of twice the limit, see reserveSendingTransfer.
func TestFetchNotificationTakesNoEntryAnotherStoreCountsOn(t *testing.T) {
	for i := range 200 {
		bw := newLimitedSendingBlockWise(t, 1)
		msg := bw.cc.AcquireMessage(t.Context())
		sending := newSendingMessage(msg)
		sending.requestCode = codes.FETCH
		sending.endpoint = testSendingEndpoint
		sending.observation = true
		sending.observationToken = "a"
		notificationKey, transferKey := testKey(42), testKey(7)
		element := bw.newFetchNotificationElement(notificationKey, sending, time.Now().Add(time.Minute))
		other := bw.cc.AcquireMessage(t.Context())
		other.SetCode(codes.Content)

		var wg sync.WaitGroup
		start := make(chan struct{})
		wg.Go(func() {
			<-start
			_, _ = bw.storeFetchNotificationFor(notificationKey, element, sendingMatch{})
		})
		wg.Go(func() {
			<-start
			release, ok := bw.reserveSendingTransfer()
			if !ok {
				return
			}
			defer release()
			_, _, _ = bw.storeSendingMessageLimited(transferKey, newSendingMessage(other), time.Now().Add(time.Minute), false)
		})
		close(start)
		wg.Wait()
		require.LessOrEqual(t, bw.sendingMessagesCache.Length(), 1, "iteration %d", i)
		bw.cc.ReleaseMessage(msg)
		bw.cc.ReleaseMessage(other)
	}
}

func TestFinalFetchResponseKeepsObservationWhenSendingMessagesCacheIsFull(t *testing.T) {
	bw := newLimitedSendingBlockWise(t, 1)
	fillSendingMessagesCache(t, bw, testKey(1))
	remote := &net.UDPAddr{IP: net.IPv4(192, 0, 2, 3), Port: 5683}
	token := message.Token{0x05}
	observation := newFetchObservation(remote.String(), token, blockProtectionIdentity{})
	bw.rememberFetchObservation(observation, sendingMatch{code: codes.FETCH, endpoint: remote.String()})
	registration := func() (fetchObservationEntry, bool) {
		bw.fetchObservationsMutex.Lock()
		defer bw.fetchObservationsMutex.Unlock()
		entry, ok := bw.fetchObservations[observation]
		return entry, ok
	}
	before, ok := registration()
	require.True(t, ok)

	// A final response, without Observe, in more than one block cannot be
	// stored: it is not sent, and the observation goes on.
	msg := bw.cc.AcquireMessage(t.Context())
	defer bw.cc.ReleaseMessage(msg)
	msg.SetCode(codes.Content)
	msg.SetToken(token)
	msg.SetBody(bytes.NewReader(make([]byte, 2*SZX16.Size())))
	err := bw.WriteMessage(msg, SZX16, 1024, remote, func(*pool.Message) error {
		t.Error("the final response must not be sent")
		return nil
	})
	require.ErrorIs(t, err, ErrSendingMessagesCacheFull)
	after, ok := registration()
	require.True(t, ok, "the registration is not forgotten for a response that is not sent")
	require.Equal(t, before.match, after.match)
	require.Zero(t, bw.sendingReservations.Load())

	// With a free entry, the final response is stored against a reservation
	// taken before the registration is forgotten.
	bw.deleteSendingMessage(testKey(1))
	msg.SetBody(bytes.NewReader(make([]byte, 2*SZX16.Size())))
	written := false
	require.NoError(t, bw.WriteMessage(msg, SZX16, 1024, remote, func(m *pool.Message) error {
		written = true
		bw.cc.ReleaseMessage(m)
		return nil
	}))
	require.True(t, written)
	_, ok = registration()
	require.False(t, ok, "the final response ends the observation")
	require.Equal(t, 1, bw.sendingMessagesCache.Length())
	require.Zero(t, bw.sendingReservations.Load())
}

func TestFetchNotificationDoesNotInheritReservationOfItsRegistration(t *testing.T) {
	bw := newLimitedSendingBlockWise(t, 1)
	fillSendingMessagesCache(t, bw, testKey(1))
	remote := &net.UDPAddr{IP: net.IPv4(192, 0, 2, 4), Port: 5683}
	token := message.Token{0x06}
	observation := newFetchObservation(remote.String(), token, blockProtectionIdentity{})
	// The registration was handled with a reservation, which covered only its
	// own response.
	bw.rememberFetchObservation(observation, sendingMatch{code: codes.FETCH, endpoint: remote.String(), reserved: true})

	msg := bw.cc.AcquireMessage(t.Context())
	defer bw.cc.ReleaseMessage(msg)
	msg.SetCode(codes.Content)
	msg.SetToken(token)
	msg.SetObserve(3)
	msg.SetBody(bytes.NewReader(make([]byte, 2*SZX16.Size())))
	err := bw.WriteMessage(msg, SZX16, 1024, remote, func(*pool.Message) error {
		t.Error("a notification that cannot be stored must not be sent")
		return nil
	})
	require.ErrorIs(t, err, ErrSendingMessagesCacheFull)
	require.Equal(t, 1, bw.sendingMessagesCache.Length())
}

func TestFinalFetchResponseReplacesTransferOfItsObservationWhenSendingMessagesCacheIsFull(t *testing.T) {
	bw := newLimitedSendingBlockWise(t, 1)
	remote := &net.UDPAddr{IP: net.IPv4(192, 0, 2, 5), Port: 5683}
	token := message.Token{0x07}
	observation := newFetchObservation(remote.String(), token, blockProtectionIdentity{})
	bw.rememberFetchObservation(observation, sendingMatch{code: codes.FETCH, endpoint: remote.String()})
	write := func(observe bool) error {
		msg := bw.cc.AcquireMessage(t.Context())
		defer bw.cc.ReleaseMessage(msg)
		msg.SetCode(codes.Content)
		msg.SetToken(token)
		if observe {
			msg.SetObserve(4)
		}
		msg.SetBody(bytes.NewReader(make([]byte, 2*SZX16.Size())))
		return bw.WriteMessage(msg, SZX16, 1024, remote, func(m *pool.Message) error {
			bw.cc.ReleaseMessage(m)
			return nil
		})
	}
	// The transfer of a notification takes the only entry.
	require.NoError(t, write(true))
	require.Equal(t, 1, bw.sendingMessagesCache.Length())

	// The final response replaces it, so it needs no free entry.
	require.NoError(t, write(false))
	require.Equal(t, 1, bw.sendingMessagesCache.Length())
	require.Zero(t, bw.sendingReservations.Load())
	bw.fetchObservationsMutex.Lock()
	_, ok := bw.fetchObservations[observation]
	bw.fetchObservationsMutex.Unlock()
	require.False(t, ok, "the final response ends the observation")
}

func TestFetchNotificationSkipsKeyOfAnotherTransferWhenSendingMessagesCacheIsFull(t *testing.T) {
	key := testKey(42)
	for _, tc := range []struct {
		name     string
		occupied blockwiseKey
	}{
		{name: "first key holds another transfer", occupied: key},
		{name: "second key holds another transfer", occupied: notificationExchangeKey(key)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			bw := newLimitedSendingBlockWise(t, 1)
			fillSendingMessagesCache(t, bw, tc.occupied)
			msg := bw.cc.AcquireMessage(t.Context())
			t.Cleanup(func() { bw.cc.ReleaseMessage(msg) })
			sending := newSendingMessage(msg)
			sending.requestCode = codes.FETCH
			sending.endpoint = testSendingEndpoint
			sending.observation = true
			sending.observationToken = "a"
			// The other key is free, so the notification needs a new entry,
			// and none is free: it is not stored under either key.
			stored, err := bw.storeFetchNotificationFor(key, bw.newFetchNotificationElement(key, sending, time.Now().Add(time.Minute)), sendingMatch{})
			require.ErrorIs(t, err, ErrSendingMessagesCacheFull)
			require.False(t, stored)
			require.Equal(t, 1, bw.sendingMessagesCache.Length())
			require.Zero(t, bw.sendingReservations.Load())
		})
	}
}

func TestFetchNotificationTakesKeysInStoreOrderWhenSendingMessagesCacheIsFull(t *testing.T) {
	key := testKey(42)
	newElement := func(bw *BlockWise[*testClient], token string) *cache.Element[*sendingMessage] {
		msg := bw.cc.AcquireMessage(t.Context())
		t.Cleanup(func() { bw.cc.ReleaseMessage(msg) })
		sending := newSendingMessage(msg)
		sending.requestCode = codes.FETCH
		sending.endpoint = testSendingEndpoint
		sending.observation = true
		sending.observationToken = token
		return bw.newFetchNotificationElement(key, sending, time.Now().Add(time.Minute))
	}
	for _, tc := range []struct {
		name string
		// occupied is the key that holds the only entry.
		occupied blockwiseKey
		// sameObservation makes it a transfer of the observation of the
		// notification; otherwise it is an expired transfer of another one.
		sameObservation bool
		stored          bool
	}{
		// The notification takes the free first key, and the expired transfer
		// of another observation under the second key stays: it needs a new
		// entry, which is not free.
		{name: "first key free, second holds expired transfer", occupied: notificationExchangeKey(key)},
		// It replaces the expired transfer under the first key.
		{name: "first key holds expired transfer", occupied: key, stored: true},
		// It takes the free first key and drops the transfer of its
		// observation under the second one.
		{name: "first key free, second holds its observation", occupied: notificationExchangeKey(key), sameObservation: true, stored: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			bw := newLimitedSendingBlockWise(t, 1)
			if tc.sameObservation {
				stored, err := bw.storeFetchNotificationFor(tc.occupied, newElement(bw, "a"), sendingMatch{})
				require.NoError(t, err)
				require.True(t, stored)
			} else {
				_, _, err := bw.storeSendingMessageLimited(tc.occupied, newElement(bw, "b").Data(), time.Now().Add(-time.Second), false)
				require.NoError(t, err)
			}
			require.Equal(t, 1, bw.sendingMessagesCache.Length())
			// No scan reclaims the expired entry meanwhile.
			bw.sendingReclaimedAt.Store(time.Now().Add(time.Hour).UnixNano())

			stored, err := bw.storeFetchNotificationFor(key, newElement(bw, "a"), sendingMatch{})
			require.Equal(t, tc.stored, stored)
			if tc.stored {
				require.NoError(t, err)
			} else {
				require.ErrorIs(t, err, ErrSendingMessagesCacheFull)
			}
			require.Equal(t, 1, bw.sendingMessagesCache.Length())
			require.Zero(t, bw.sendingReservations.Load())
		})
	}
}

func TestSeparateResponseOfHandlerIsStoredAgainstItsReservation(t *testing.T) {
	bw := newLimitedSendingBlockWise(t, 1)
	remote := &net.UDPAddr{IP: net.IPv4(192, 0, 2, 6), Port: 5683}
	token := message.Token{0x08}
	reservedWhileWriting := int64(-1)
	writeSeparate := func(token message.Token) error {
		resp := bw.cc.AcquireMessage(t.Context())
		defer bw.cc.ReleaseMessage(resp)
		resp.SetCode(codes.Changed)
		resp.SetToken(token)
		resp.SetBody(bytes.NewReader(make([]byte, 2*SZX16.Size())))
		return bw.WriteMessage(resp, SZX16, 1024, remote, func(m *pool.Message) error {
			reservedWhileWriting = bw.sendingReservations.Load()
			bw.cc.ReleaseMessage(m)
			return nil
		})
	}

	req := bw.cc.AcquireMessage(t.Context())
	defer bw.cc.ReleaseMessage(req)
	req.SetCode(codes.POST)
	req.SetToken(token)
	req.SetBody(bytes.NewReader([]byte("q")))
	w := responsewriter.New(bw.cc.AcquireMessage(t.Context()), bw.cc)
	defer bw.cc.ReleaseMessage(w.Message())
	var separateErr, otherErr error
	var secondErr error
	bw.Handle(w, req, SZX16, 1024, remote, func(w *responsewriter.ResponseWriter[*testClient], _ *pool.Message) {
		// The request holds the only entry. The handler answers with a
		// separate response in more than one block, which takes it.
		separateErr = writeSeparate(token)
		// The transfer is stored before it is written, which may wait for
		// the peer: the reservation is released by then.
		require.Zero(t, reservedWhileWriting)
		// The reservation covers one transfer only: once that one is gone
		// and another transfer holds the only entry, a second separate
		// response is refused.
		bw.deleteSendingMessage(tokenExchangeKey(token))
		fillSendingMessagesCache(t, bw, testKey(1))
		secondErr = writeSeparate(token)
		// A response with another token is not covered.
		otherErr = writeSeparate(message.Token{0x09})
		// Nor is the handler's own response, once the separate one used it.
		w.Message().SetCode(codes.Changed)
		w.Message().SetBody(bytes.NewReader(make([]byte, 2*SZX16.Size())))
	})
	require.NoError(t, separateErr)
	require.ErrorIs(t, secondErr, ErrSendingMessagesCacheFull)
	require.ErrorIs(t, otherErr, ErrSendingMessagesCacheFull)
	require.Equal(t, codes.ServiceUnavailable, w.Message().Code())
	require.Equal(t, 1, bw.sendingMessagesCache.Length())
	require.Zero(t, bw.sendingReservations.Load())

	// Once the handler returned, the reservation no longer covers it.
	require.ErrorIs(t, writeSeparate(token), ErrSendingMessagesCacheFull)
}

// With Outer Block-wise, the transport verifies a request only in its handler,
// so the separate response has an identity that the request did not have yet
// when its entry was reserved.
func TestSeparateResponseToOuterBlockwiseRequestIsStoredAgainstItsReservation(t *testing.T) {
	bw := newLimitedSendingBlockWise(t, 1)
	remote := &net.UDPAddr{IP: net.IPv4(192, 0, 2, 6), Port: 5683}
	token := message.Token{0x08}
	info := oscore.RequestInfo{Protected: true, RecipientID: []byte("client")}
	option, err := (oscore.OptionValue{PartialIV: []byte{1}, SenderID: info.RecipientID, SenderIDSet: true}).MarshalBinary()
	require.NoError(t, err)

	req := bw.cc.AcquireMessage(t.Context())
	defer bw.cc.ReleaseMessage(req)
	req.SetCode(codes.POST)
	req.SetToken(token)
	req.SetOptionBytes(message.OSCORE, option)
	req.SetBody(bytes.NewReader([]byte("q")))
	w := responsewriter.New(bw.cc.AcquireMessage(t.Context()), bw.cc)
	defer func() { bw.cc.ReleaseMessage(w.Message()) }()
	handled := false
	bw.Handle(w, req, SZX16, 1024, remote, func(*responsewriter.ResponseWriter[*testClient], *pool.Message) {
		handled = true
		resp := bw.cc.AcquireMessage(oscore.ContextWithRequestInfo(t.Context(), info))
		defer bw.cc.ReleaseMessage(resp)
		resp.SetCode(codes.Changed)
		resp.SetToken(token)
		resp.SetBody(bytes.NewReader(make([]byte, 2*SZX16.Size())))
		// The request holds the only entry, which its response takes.
		require.NoError(t, bw.WriteMessage(resp, SZX16, 1024, remote, func(m *pool.Message) error {
			bw.cc.ReleaseMessage(m)
			return nil
		}))
	})
	require.True(t, handled)
	require.Zero(t, bw.sendingReservations.Load())
}

// A client that gave up a response stored by WriteMessage may reuse its token.
// The request in outer block-wise blocks removes that response only once it is
// verified, so until then the entry of the response stands for its own.
func TestOuterBlockwiseRequestMayUseTheEntryItReplaces(t *testing.T) {
	remote := &net.UDPAddr{IP: net.IPv4(192, 0, 2, 6), Port: 5683}
	stored, other := message.Token{0x08}, message.Token{0x09}
	client, otherClient := []byte("client"), []byte("other")
	for _, test := range []struct {
		name     string
		token    message.Token
		sender   []byte
		verified bool
		block2   bool
		handled  bool
	}{
		{name: "token of the entry", token: stored, sender: client, verified: true, handled: true},
		{name: "token of the entry, Block2 continuation", token: stored, sender: client, verified: true, block2: true, handled: true},
		{name: "token of the entry, not verified", token: stored, sender: client, handled: true},
		{name: "other token", token: other, sender: client},
		{name: "other client", token: stored, sender: otherClient},
	} {
		t.Run(test.name, func(t *testing.T) {
			bw := newLimitedSendingBlockWise(t, 1)
			info := oscore.RequestInfo{Protected: true, RecipientID: client}
			write := func(token message.Token) error {
				resp := bw.cc.AcquireMessage(oscore.ContextWithRequestInfo(t.Context(), info))
				defer bw.cc.ReleaseMessage(resp)
				resp.SetCode(codes.Changed)
				resp.SetToken(token)
				resp.SetBody(bytes.NewReader(make([]byte, 2*SZX16.Size())))
				return bw.WriteMessage(resp, SZX16, 1024, remote, func(m *pool.Message) error {
					bw.cc.ReleaseMessage(m)
					return nil
				})
			}
			require.NoError(t, write(stored))

			option, err := (oscore.OptionValue{PartialIV: []byte{1}, SenderID: test.sender, SenderIDSet: true}).MarshalBinary()
			require.NoError(t, err)
			req := bw.cc.AcquireMessage(t.Context())
			defer bw.cc.ReleaseMessage(req)
			req.SetCode(codes.POST)
			req.SetToken(test.token)
			req.SetOptionBytes(message.OSCORE, option)
			req.SetBody(bytes.NewReader([]byte("q")))
			w := responsewriter.New(bw.cc.AcquireMessage(t.Context()), bw.cc)
			defer func() { bw.cc.ReleaseMessage(w.Message()) }()
			handled := false
			bw.Handle(w, req, SZX16, 1024, remote, func(_ *responsewriter.ResponseWriter[*testClient], r *pool.Message) {
				handled = true
				if !test.verified {
					return
				}
				r.Remove(message.OSCORE)
				r.SetContext(oscore.ContextWithRequestInfo(t.Context(), info))
				if test.block2 {
					block, errB := EncodeBlockOption(SZX16, 1, false)
					require.NoError(t, errB)
					r.SetOptionUint32(message.Block2, block)
				}
				bw.RequestAccepted(r, remote)
				require.Zero(t, bw.sendingMessagesCache.Length())
				require.NoError(t, write(test.token))
			})
			require.Equal(t, test.handled, handled)
			require.Zero(t, bw.sendingReservations.Load())
			require.Equal(t, 1, bw.sendingMessagesCache.Length(), "the limit is kept")
		})
	}
}

// Requests handled at the same time do not all use the entry of the response
// that they replace: only one of them gets it.
func TestOuterBlockwiseRequestsShareNoReplacedEntry(t *testing.T) {
	remote := &net.UDPAddr{IP: net.IPv4(192, 0, 2, 6), Port: 5683}
	token, client := message.Token{0x08}, []byte("client")
	info := oscore.RequestInfo{Protected: true, RecipientID: client}
	bw := newLimitedSendingBlockWise(t, 1)
	resp := bw.cc.AcquireMessage(oscore.ContextWithRequestInfo(t.Context(), info))
	defer bw.cc.ReleaseMessage(resp)
	resp.SetCode(codes.Changed)
	resp.SetToken(token)
	resp.SetBody(bytes.NewReader(make([]byte, 2*SZX16.Size())))
	require.NoError(t, bw.WriteMessage(resp, SZX16, 1024, remote, func(m *pool.Message) error {
		bw.cc.ReleaseMessage(m)
		return nil
	}))

	option, err := (oscore.OptionValue{PartialIV: []byte{1}, SenderID: client, SenderIDSet: true}).MarshalBinary()
	require.NoError(t, err)
	// handle hands the bw a request with path; run is its handler, before it
	// verifies the request, unless the request is a forged one.
	handle := func(path string, forged bool, run func()) (handled bool) {
		req := bw.cc.AcquireMessage(t.Context())
		defer bw.cc.ReleaseMessage(req)
		req.SetCode(codes.POST)
		req.SetToken(token)
		req.SetOptionBytes(message.OSCORE, option)
		req.SetBody(bytes.NewReader([]byte(path)))
		w := responsewriter.New(bw.cc.AcquireMessage(t.Context()), bw.cc)
		defer func() { bw.cc.ReleaseMessage(w.Message()) }()
		bw.Handle(w, req, SZX16, 1024, remote, func(w *responsewriter.ResponseWriter[*testClient], r *pool.Message) {
			handled = true
			run()
			if forged {
				return
			}
			r.Remove(message.OSCORE)
			require.NoError(t, r.SetPath(path))
			r.SetContext(oscore.ContextWithRequestInfo(t.Context(), info))
			bw.RequestAccepted(r, remote)
			require.NoError(t, w.SetResponse(codes.Changed, message.AppOctets, bytes.NewReader(make([]byte, 2*SZX16.Size()))))
		})
		return handled
	}

	identity := blockProtectionIdentityFor(resp)
	key, element, ok := bw.findWriteMessageTransfer(token, remote, blockwiseKey{}, identity)
	require.True(t, ok)
	require.True(t, handle("/forged", true, func() {}))
	require.True(t, handle("/first", false, func() {
		require.False(t, handle("/second", false, func() {}), "the entry is in use")
		require.Equal(t, int64(1), bw.sendingReservations.Load())
	}))
	require.Equal(t, 1, bw.sendingMessagesCache.Length(), "the limit is kept")
	// A request that found the entry before /first replaced it comes too late.
	_, ok = bw.lendSendingEntry(key, element)
	require.False(t, ok, "the entry was replaced")
	require.Zero(t, bw.sendingReservations.Load())
}

func TestFetchNotificationReservesWhenTheTransferItReplacesIsRemoved(t *testing.T) {
	bw := newLimitedSendingBlockWise(t, 1)
	key := testKey(42)
	newElement := func() *cache.Element[*sendingMessage] {
		msg := bw.cc.AcquireMessage(t.Context())
		t.Cleanup(func() { bw.cc.ReleaseMessage(msg) })
		sending := newSendingMessage(msg)
		sending.requestCode = codes.FETCH
		sending.endpoint = testSendingEndpoint
		sending.observation = true
		sending.observationToken = "a"
		return bw.newFetchNotificationElement(key, sending, time.Now().Add(time.Minute))
	}
	stored, err := bw.storeFetchNotificationFor(key, newElement(), sendingMatch{})
	require.NoError(t, err)
	require.True(t, stored)

	// The newer notification replaces the transfer of its observation, so it
	// takes no reservation. Before it is stored, that transfer completes and
	// another transfer takes the entry it held.
	afterFetchNotificationReservation = func() {
		bw.deleteSendingMessage(key)
		fillSendingMessagesCache(t, bw, testKey(7))
	}
	t.Cleanup(func() { afterFetchNotificationReservation = nil })
	stored, err = bw.storeFetchNotificationFor(key, newElement(), sendingMatch{supersedesObservation: true})
	require.ErrorIs(t, err, ErrSendingMessagesCacheFull)
	require.False(t, stored)
	require.Equal(t, 1, bw.sendingMessagesCache.Length())
	require.Zero(t, bw.sendingReservations.Load())
}

func TestSeparateResponseKeepsTheReservationItTookUntilItIsStored(t *testing.T) {
	bw := newLimitedSendingBlockWise(t, 1)
	remote := &net.UDPAddr{IP: net.IPv4(192, 0, 2, 7), Port: 5683}
	exchange := newFetchObservation(remote.String(), message.Token{0x0a}, blockProtectionIdentity{})
	reservation := bw.newSendingReservation(remote, message.Token{0x0a}, blockProtectionIdentity{})
	req := bw.cc.AcquireMessage(t.Context())
	defer bw.cc.ReleaseMessage(req)
	req.SetCode(codes.POST)
	require.True(t, reservation.acquire(req))
	require.Equal(t, int64(1), bw.sendingReservations.Load())

	// A separate response takes the reservation; the handler returns before
	// the response is stored.
	release, ok := bw.handlerReservations.take(exchange)
	require.True(t, ok)
	require.False(t, reservation.coversOwnResponse())
	reservation.done()
	require.Equal(t, int64(1), bw.sendingReservations.Load(), "the reservation is counted until the response is stored")
	release()
	require.Zero(t, bw.sendingReservations.Load())

	// A reservation that no response took is released by the handler.
	reservation = bw.newSendingReservation(remote, message.Token{0x0a}, blockProtectionIdentity{})
	require.True(t, reservation.acquire(req))
	require.True(t, reservation.coversOwnResponse())
	reservation.done()
	require.Zero(t, bw.sendingReservations.Load())
	_, ok = bw.handlerReservations.take(exchange)
	require.False(t, ok)
}

// The expiration pass releases the map of the reservations of running handlers
// once it is empty, and keeps the reservation of a handler that still runs.
func TestCheckExpirationsReleasesEmptyHandlerReservations(t *testing.T) {
	bw := newLimitedSendingBlockWise(t, 1)
	remote := &net.UDPAddr{IP: net.IPv4(192, 0, 2, 7), Port: 5683}
	reservation := bw.newSendingReservation(remote, message.Token{0x0a}, blockProtectionIdentity{})
	req := bw.cc.AcquireMessage(t.Context())
	defer bw.cc.ReleaseMessage(req)
	req.SetCode(codes.POST)
	require.True(t, reservation.acquire(req))

	bw.CheckExpirations(time.Now())
	require.Len(t, bw.handlerReservations.held, 1)

	reservation.done()
	bw.CheckExpirations(time.Now())
	require.Nil(t, bw.handlerReservations.held)

	reservation = bw.newSendingReservation(remote, message.Token{0x0a}, blockProtectionIdentity{})
	require.True(t, reservation.acquire(req))
	require.Len(t, bw.handlerReservations.held, 1)
	reservation.done()
}

func TestSendingStoreLimitIsRecomputedAfterReclaim(t *testing.T) {
	bw := newLimitedSendingBlockWise(t, 1)
	fillSendingMessagesCache(t, bw, testKey(1))
	// An expired local request, which the limit excludes.
	msg := bw.cc.AcquireMessage(t.Context())
	defer bw.cc.ReleaseMessage(msg)
	local := newSendingMessage(msg)
	local.local = true
	_, _, err := bw.storeSendingMessageLimited(testKey(2), local, time.Now().Add(-time.Second), false)
	require.NoError(t, err)
	require.Equal(t, int64(1), bw.sendingTracked.Load())
	bw.sendingReclaimedAt.Store(time.Now().Add(-time.Hour).UnixNano())

	// The scan removes the local request, so no entry is free.
	other := bw.cc.AcquireMessage(t.Context())
	defer bw.cc.ReleaseMessage(other)
	_, _, err = bw.storeSendingMessage(testKey(3), newSendingMessage(other), time.Now().Add(time.Minute))
	require.ErrorIs(t, err, ErrSendingMessagesCacheFull)
	require.Equal(t, 1, bw.sendingMessagesCache.Length())
	require.Zero(t, bw.sendingTracked.Load())
}

func TestRefusedNotificationInOneBlockSupersedesTransfersOfItsObservation(t *testing.T) {
	bw := newLimitedSendingBlockWise(t, 1)
	token := message.Token{0x0b}
	observation := newFetchObservation(testSendingEndpoint, token, blockProtectionIdentity{})
	bw.rememberFetchObservation(observation, sendingMatch{code: codes.FETCH, endpoint: testSendingEndpoint})
	newSending := func() *sendingMessage {
		msg := bw.cc.AcquireMessage(t.Context())
		sending := newSendingMessage(msg)
		sending.requestCode = codes.FETCH
		sending.endpoint = testSendingEndpoint
		sending.observation = true
		sending.observationToken = string(token)
		return sending
	}
	// The response to the registration takes the only entry under a key of
	// its request.
	requestKey := testKey(77)
	old := bw.newFetchNotificationElement(requestKey, newSending(), time.Now().Add(time.Minute))
	stored, err := bw.storeFetchNotificationFor(requestKey, old, sendingMatch{reserved: true})
	require.NoError(t, err)
	require.True(t, stored)

	// A notification in one block needs a new entry under its keys and gets
	// none, but it is sent whole: it supersedes the older transfer.
	require.NoError(t, bw.storeNotificationTransfer(tokenExchangeKey(token), newSending(), time.Now().Add(time.Minute), sendingMatch{supersedesObservation: true}, false))
	require.True(t, old.Data().superseded.Load())
	require.Nil(t, bw.sendingMessagesCache.Load(requestKey))
}

func TestFinalFetchResponseReservesWhenTheTransferItReplacesIsRemoved(t *testing.T) {
	bw := newLimitedSendingBlockWise(t, 1)
	remote := &net.UDPAddr{IP: net.IPv4(192, 0, 2, 8), Port: 5683}
	token := message.Token{0x0c}
	observation := newFetchObservation(remote.String(), token, blockProtectionIdentity{})
	bw.rememberFetchObservation(observation, sendingMatch{code: codes.FETCH, endpoint: remote.String()})
	write := func(observe bool) error {
		msg := bw.cc.AcquireMessage(t.Context())
		defer bw.cc.ReleaseMessage(msg)
		msg.SetCode(codes.Content)
		msg.SetToken(token)
		if observe {
			msg.SetObserve(5)
		}
		msg.SetBody(bytes.NewReader(make([]byte, 2*SZX16.Size())))
		return bw.WriteMessage(msg, SZX16, 1024, remote, func(m *pool.Message) error {
			bw.cc.ReleaseMessage(m)
			return nil
		})
	}
	// The transfer of a notification takes the only entry.
	require.NoError(t, write(true))
	require.Equal(t, 1, bw.sendingMessagesCache.Length())

	// The final response would replace it, so no entry needs to be free.
	// Before it is stored, that transfer completes and another transfer takes
	// the entry it held: the final response is not stored without one.
	afterFetchNotificationReservation = func() {
		bw.deleteSendingMessage(tokenExchangeKey(token))
		fillSendingMessagesCache(t, bw, testKey(7))
	}
	t.Cleanup(func() { afterFetchNotificationReservation = nil })
	require.ErrorIs(t, write(false), ErrSendingMessagesCacheFull)
	require.Equal(t, 1, bw.sendingMessagesCache.Length())
	require.Zero(t, bw.sendingReservations.Load())
}

func TestHandlerReservationCoversNoSeparateResponseOnceTheHandlerReturned(t *testing.T) {
	bw := newLimitedSendingBlockWise(t, 1)
	remote := &net.UDPAddr{IP: net.IPv4(192, 0, 2, 9), Port: 5683}
	token := message.Token{0x0d}
	reservation := bw.newSendingReservation(remote, token, blockProtectionIdentity{})
	req := bw.cc.AcquireMessage(t.Context())
	defer bw.cc.ReleaseMessage(req)
	req.SetCode(codes.POST)
	require.True(t, reservation.acquire(req))

	// The handler returned and its own response takes the reservation: a
	// separate response written by a goroutine of the handler cannot take it
	// as well.
	require.True(t, reservation.coversOwnResponse())
	_, ok := bw.handlerReservations.take(newFetchObservation(remote.String(), token, blockProtectionIdentity{}))
	require.False(t, ok)
	reservation.done()
	require.Zero(t, bw.sendingReservations.Load())
}

func TestFetchNotificationReplacedUnderItsSecondKeyIsContinuedWithItsToken(t *testing.T) {
	cc := newTestClient()
	bw := New(cc, time.Minute, func(error) {}, nil)
	bw.SetSendingMessagesCacheMaxEntries(2)
	remote := &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 5683}
	token := message.Token{0x0e}
	tokenKey, err := getExchangeKey(token, remote)
	require.NoError(t, err)
	tokenKey = scopeExchangeKeyToIdentity(tokenKey, blockProtectionIdentity{})
	request := func(setup func(r *pool.Message)) *pool.Message {
		r := cc.AcquireMessage(t.Context())
		t.Cleanup(func() { cc.ReleaseMessage(r) })
		r.SetCode(codes.FETCH)
		r.SetType(message.Confirmable)
		r.SetToken(token)
		require.NoError(t, r.SetPath("/records"))
		r.SetContentFormat(message.AppJSON)
		setup(r)
		return r
	}
	handle := func(r *pool.Message) *pool.Message {
		w := responsewriter.New(cc.AcquireMessage(t.Context()), cc)
		w.Message().SetToken(r.Token())
		t.Cleanup(func() { cc.ReleaseMessage(w.Message()) })
		bw.Handle(w, r, SZX16, 1024, remote, func(w *responsewriter.ResponseWriter[*testClient], _ *pool.Message) {
			require.NoError(t, w.SetResponse(codes.Content, message.TextPlain, bytes.NewReader([]byte("small"))))
			w.Message().SetObserve(2)
		})
		return w.Message()
	}
	notify := func(body []byte) {
		msg := cc.AcquireMessage(t.Context())
		defer cc.ReleaseMessage(msg)
		msg.SetCode(codes.Content)
		msg.SetToken(token)
		msg.SetObserve(3)
		msg.SetBody(bytes.NewReader(body))
		require.NoError(t, bw.WriteMessage(msg, SZX16, 1024, remote, func(m *pool.Message) error {
			cc.ReleaseMessage(m)
			return nil
		}))
	}
	require.Equal(t, codes.Content, handle(request(func(r *pool.Message) {
		r.SetObserve(0)
		r.SetBody(bytes.NewReader([]byte("q")))
	})).Code())

	// The key of the token holds another transfer, so the first notification
	// takes the second key.
	fillSendingMessagesCache(t, bw, tokenKey)
	notify(bytes.Repeat([]byte{'N'}, 40))
	require.NotNil(t, bw.sendingMessagesCache.Load(notificationExchangeKey(tokenKey)))
	// The key of the token is free again, but no entry is: the next
	// notification replaces the first under the second key.
	bw.deleteSendingMessage(tokenKey)
	fillSendingMessagesCache(t, bw, testKey(99))
	notification := bytes.Repeat([]byte{'M'}, 40)
	notify(notification)
	require.Nil(t, bw.sendingMessagesCache.Load(tokenKey))
	require.NotNil(t, bw.sendingMessagesCache.Load(notificationExchangeKey(tokenKey)))

	// A continuation with the token of the observation gets its blocks.
	block2, err := EncodeBlockOption(SZX16, 1, false)
	require.NoError(t, err)
	resp := handle(request(func(r *pool.Message) {
		r.SetOptionUint32(message.Block2, block2)
	}))
	require.Equal(t, codes.Content, resp.Code())
	body, err := resp.ReadBody()
	require.NoError(t, err)
	require.Equal(t, notification[16:32], body)
}

// deleteSendingMessage removes the entry under exchangeKey, whatever it is.
func (b *BlockWise[C]) deleteSendingMessage(exchangeKey blockwiseKey) {
	if element, loaded := b.sendingMessagesCache.LoadAndDelete(exchangeKey); loaded {
		b.forgetSendingMessage(exchangeKey, element.Data())
	}
}
