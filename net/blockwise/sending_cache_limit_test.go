package blockwise

import (
	"bytes"
	"testing"
	"time"

	"github.com/plgd-dev/go-coap/v3/message"
	"github.com/plgd-dev/go-coap/v3/message/codes"
	"github.com/plgd-dev/go-coap/v3/message/pool"
	"github.com/plgd-dev/go-coap/v3/net/responsewriter"
	"github.com/plgd-dev/go-coap/v3/pkg/cache"
	"github.com/stretchr/testify/require"
)

func newLimitedSendingBlockWise(t *testing.T, maxEntries int) *BlockWise[*testClient] {
	t.Helper()
	bw := New(newTestClient(), time.Minute, func(error) {}, nil)
	bw.SetSendingMessagesCacheMaxEntries(maxEntries)
	return bw
}

// fillSendingMessagesCache stores a transfer under each of keys.
func fillSendingMessagesCache(t *testing.T, bw *BlockWise[*testClient], keys ...uint64) {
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
	fillSendingMessagesCache(t, bw, 1)

	releaseFirst, ok := bw.reserveSendingTransfer()
	require.True(t, ok)
	releaseSecond, ok := bw.reserveSendingTransfer()
	require.True(t, ok)
	_, ok = bw.reserveSendingTransfer()
	require.False(t, ok, "the stored transfer and the reservations take every entry")

	// A store without a reservation does not take a reserved entry.
	msg := bw.cc.AcquireMessage(t.Context())
	defer bw.cc.ReleaseMessage(msg)
	_, _, err := bw.storeSendingMessage(2, newSendingMessage(msg), time.Now().Add(time.Minute))
	require.ErrorIs(t, err, ErrSendingMessagesCacheFull)

	releaseFirst()
	fillSendingMessagesCache(t, bw, 2)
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
	_, _, err := bw.storeSendingMessage(1, newSendingMessage(msg), time.Now().Add(-time.Second))
	require.NoError(t, err)

	// The expired transfer is reclaimed by the store that finds the cache full.
	fillSendingMessagesCache(t, bw, 2)
	require.Nil(t, bw.sendingMessagesCache.Load(1))

	// A later full store does not scan the cache again right away.
	bw.sendingReclaimedAt.Store(time.Now().UnixNano())
	expired := bw.sendingMessagesCache.Load(2)
	expired.ValidUntil.Store(time.Now().Add(-time.Second))
	msg = bw.cc.AcquireMessage(t.Context())
	defer bw.cc.ReleaseMessage(msg)
	_, _, err = bw.storeSendingMessage(3, newSendingMessage(msg), time.Now().Add(time.Minute))
	require.ErrorIs(t, err, ErrSendingMessagesCacheFull)
	bw.sendingReclaimedAt.Store(time.Now().Add(-sendingReclaimInterval).UnixNano())
	fillSendingMessagesCache(t, bw, 3)
}

func TestDoIsNotLimitedBySendingMessagesCache(t *testing.T) {
	bw := newLimitedSendingBlockWise(t, 1)
	fillSendingMessagesCache(t, bw, 1)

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
	fillSendingMessagesCache(t, bw, 1)

	sent := bw.cc.AcquireMessage(t.Context())
	defer bw.cc.ReleaseMessage(sent)
	sent.SetCode(codes.GET)
	sent.SetToken(message.Token{0x02})
	_, _, err := bw.handleObserveResponse(sent, nil)
	require.ErrorIs(t, err, ErrSendingMessagesCacheFull)
	require.Equal(t, 1, bw.sendingMessagesCache.Length())
}

func TestWriteMessageFailsWhenSendingMessagesCacheIsFull(t *testing.T) {
	bw := newLimitedSendingBlockWise(t, 1)
	fillSendingMessagesCache(t, bw, 1)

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
	const key = uint64(42)
	newElement := func(token string) *cache.Element[*sendingMessage] {
		msg := bw.cc.AcquireMessage(t.Context())
		t.Cleanup(func() { bw.cc.ReleaseMessage(msg) })
		sending := newSendingMessage(msg)
		sending.requestCode = codes.FETCH
		sending.endpoint = "192.0.2.2:5683"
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
	_, _, err := bw.storeSendingMessageLimited(1, newSendingMessage(msg), time.Now().Add(-time.Second), false)
	require.NoError(t, err)
	bw.sendingReclaimedAt.Store(time.Now().UnixNano())

	// Every entry is reserved, but the expired one under the key is replaced.
	fillSendingMessagesCache(t, bw, 1)
	msg = bw.cc.AcquireMessage(t.Context())
	defer bw.cc.ReleaseMessage(msg)
	_, _, err = bw.storeSendingMessage(2, newSendingMessage(msg), time.Now().Add(time.Minute))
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
		fillSendingMessagesCache(t, bw, 2)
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
	fillSendingMessagesCache(t, bw, 1)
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
		_, err = bw.startSendingTransfer(w, SZX16, 1024, block, token.Hash(), sendingMatch{code: codes.FETCH, endpoint: "192.0.2.2:5683"})
		return err
	}
	// The observation has no transfer to replace, and its blocks could not
	// be retrieved.
	require.ErrorIs(t, send(2*SZX16.Size()), ErrSendingMessagesCacheFull)
	// A notification in one block needs no transfer.
	require.NoError(t, send(SZX16.Size()))
	require.Equal(t, 1, bw.sendingMessagesCache.Length())
}
