package blockwise

import (
	"bytes"
	"net"
	"testing"
	"time"

	"github.com/plgd-dev/go-coap/v3/message"
	"github.com/plgd-dev/go-coap/v3/message/codes"
	"github.com/plgd-dev/go-coap/v3/message/pool"
	"github.com/plgd-dev/go-coap/v3/net/responsewriter"
	"github.com/plgd-dev/go-coap/v3/pkg/cache"
	"github.com/stretchr/testify/require"
)

func TestBlock1TransferIndexTracksIdentityOffsetAndExpiration(t *testing.T) {
	r := newBlock1Receiver(t, time.Minute)
	// The continuation below changes the token, so it is tagged (RFC 9175 §3).
	r.requestTag = []byte("upload1")
	matchingRequest := r.cc.AcquireMessage(t.Context())
	defer r.cc.ReleaseMessage(matchingRequest)
	matchingRequest.SetCode(codes.PUT)
	matchingRequest.SetToken(r.token)
	require.NoError(t, matchingRequest.SetRequestTag(r.requestTag))
	matchingKey := requestMatchingKey(matchingRequest, r.remote)

	require.Equal(t, codes.Continue, r.send(0, true).code)
	unprotectedKey := r.exchangeKey()
	r.token = message.Token{2}
	require.Equal(t, codes.Continue, r.sendPayloadWithPathAndOSCORE(0, true, make([]byte, testBlock1Size), "", true).code)
	var protectedKey blockwiseKey
	r.bw.receivingMessagesCache.Range(func(key blockwiseKey, element *cache.Element[*messageGuard]) bool {
		if element.Data().identity.protected {
			protectedKey = key
			return false
		}
		return true
	})
	require.NotEqual(t, unprotectedKey, protectedKey)

	unprotectedPosition := block1Position{matchingKey: matchingKey, received: testBlock1Size}
	protectedGuard := r.bw.receivingMessagesCache.Load(protectedKey)
	require.NotNil(t, protectedGuard)
	protectedIdentity := protectedGuard.Data().identity
	require.NotEqual(t, blockProtectionIdentity{}, protectedIdentity)
	protectedPosition := block1Position{matchingKey: matchingKey, received: testBlock1Size, identity: protectedIdentity}
	key, matches := r.bw.block1Transfers.find(unprotectedPosition)
	require.Equal(t, 1, matches)
	require.Equal(t, unprotectedKey, key)
	key, matches = r.bw.block1Transfers.find(protectedPosition)
	require.Equal(t, 1, matches)
	require.Equal(t, protectedKey, key)
	_, matches = r.bw.block1Positions.find(block1PositionWithoutIdentity{matchingKey: matchingKey, received: testBlock1Size})
	require.Equal(t, 2, matches)

	r.token = message.Token{3}
	require.Equal(t, codes.Continue, r.send(1, true).code)
	key, matches = r.bw.block1Transfers.find(block1Position{matchingKey: matchingKey, received: 2 * testBlock1Size})
	require.Equal(t, 1, matches)
	require.Equal(t, unprotectedKey, key)
	_, matches = r.bw.block1Transfers.find(unprotectedPosition)
	require.Zero(t, matches)

	r.bw.CheckExpirations(time.Now().Add(2 * time.Minute))
	require.Zero(t, r.bw.receivingMessagesCache.Length())
	require.Zero(t, r.bw.block1Transfers.length())
	require.Zero(t, r.bw.block1Positions.length())
}

func TestBlock1TransferIndexTracksOffsetDuringUpdate(t *testing.T) {
	r := newBlock1Receiver(t, time.Minute)
	require.Equal(t, codes.Continue, r.send(0, true).code)
	exchangeKey := r.exchangeKey()
	element := r.bw.receivingMessagesCache.Load(exchangeKey)
	require.NotNil(t, element)
	guard := element.Data()

	position := func(received int64) block1Position {
		return block1Position{matchingKey: guard.matchingKey, received: received, identity: guard.identity}
	}
	positionWithoutIdentity := func(received int64) block1PositionWithoutIdentity {
		return block1PositionWithoutIdentity{matchingKey: guard.matchingKey, received: received}
	}
	requireIndexedAt := func(received int64) {
		t.Helper()
		// Look up the new offset first: an entry left under the old one
		// would not be found there.
		key, matches := r.bw.block1Transfers.find(position(received))
		require.Equal(t, 1, matches)
		require.Equal(t, exchangeKey, key)
		key, matches = r.bw.block1Positions.find(positionWithoutIdentity(received))
		require.Equal(t, 1, matches)
		require.Equal(t, exchangeKey, key)
		_, matches = r.bw.block1Transfers.find(position(received - testBlock1Size))
		require.Zero(t, matches)
		_, matches = r.bw.block1Positions.find(positionWithoutIdentity(received - testBlock1Size))
		require.Zero(t, matches)
	}

	requireIndexedAt(testBlock1Size)
	r.bw.setReceived(exchangeKey, guard, 2*testBlock1Size)
	requireIndexedAt(2 * testBlock1Size)
}

func TestBlock2TransferIndexTracksContinuationAndExpiration(t *testing.T) {
	for _, expire := range []bool{false, true} {
		name := "completed"
		if expire {
			name = "expired"
		}
		t.Run(name, func(t *testing.T) {
			r := newBlock1Receiver(t, time.Minute)
			token := message.Token{1}
			body := bytes.Repeat([]byte{0x42}, 2*testBlock1Size+100)
			calls := 0
			handler := func(w *responsewriter.ResponseWriter[*testClient], _ *pool.Message) {
				calls++
				require.NoError(t, w.SetResponse(codes.Content, message.TextPlain, bytes.NewReader(body)))
			}
			request := r.cc.AcquireMessage(t.Context())
			request.SetCode(codes.GET)
			request.SetToken(token)
			require.NoError(t, request.SetPath("/big"))
			matchingKey := requestMatchingKey(request, r.remote)
			exchangeKey, err := getMessageExchangeKey(request, r.remote)
			require.NoError(t, err)
			r.cc.ReleaseMessage(request)

			first := r.get(token, nil, handler)
			require.Equal(t, codes.Content, first.code)
			key, matches := r.bw.block2Transfers.find(block2Position{matchingKey: matchingKey})
			require.Equal(t, 1, matches)
			require.Equal(t, exchangeKey, key)

			if expire {
				r.bw.CheckExpirations(time.Now().Add(2 * time.Minute))
			} else {
				block, err := EncodeBlockOption(SZX1024, 1, false)
				require.NoError(t, err)
				next := r.get(message.Token{2}, &block, handler)
				require.Equal(t, codes.Content, next.code)
				require.Equal(t, body[testBlock1Size:2*testBlock1Size], next.payload)
				lastBlock, err := EncodeBlockOption(SZX1024, 2, false)
				require.NoError(t, err)
				last := r.get(message.Token{3}, &lastBlock, handler)
				require.Equal(t, codes.Content, last.code)
				require.Equal(t, body[2*testBlock1Size:], last.payload)
				require.Equal(t, 1, calls)
			}
			require.Zero(t, r.bw.block2Transfers.length())
		})
	}
}

func TestBlock2TransferIndexFetchObserveKeyOnlyMatchesNotifications(t *testing.T) {
	cc := newTestClient()
	bw := New(cc, time.Minute, func(err error) {
		require.NoError(t, err)
	}, nil)
	remote := &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 5683}
	newRequest := func(token message.Token, observe bool, blockNum int64) *pool.Message {
		req := cc.AcquireMessage(t.Context())
		req.SetCode(codes.FETCH)
		req.SetToken(token)
		require.NoError(t, req.SetPath("/resource"))
		req.SetContentFormat(message.AppJSON)
		if observe {
			req.SetOptionUint32(message.Observe, 0)
		}
		if blockNum == 0 {
			req.SetBody(bytes.NewReader([]byte("query")))
			return req
		}
		block, err := EncodeBlockOption(SZX128, blockNum, false)
		require.NoError(t, err)
		req.SetOptionUint32(message.Block2, block)
		return req
	}

	// A plain FETCH response (not a notification) is stored for Block2 continuations.
	initial := newRequest(message.Token{1}, false, 0)
	w := responsewriter.New(cc.AcquireMessage(t.Context()), cc)
	bw.Handle(w, initial, SZX128, 1024, remote, func(w *responsewriter.ResponseWriter[*testClient], _ *pool.Message) {
		require.NoError(t, w.SetResponse(codes.Content, message.AppOctets, bytes.NewReader(bytes.Repeat([]byte("fetch"), 64))))
	})
	require.Equal(t, codes.Content, w.Message().Code())
	cc.ReleaseMessage(w.Message())
	storedKey, err := getMessageExchangeKey(initial, remote)
	require.NoError(t, err)
	cc.ReleaseMessage(initial)
	require.Equal(t, 1, bw.block2Transfers.length())

	// An Observe FETCH continuation shares the plain FETCH's Observe-less key, but
	// only stored notifications are reachable through it.
	observeContinuation := newRequest(message.Token{2}, true, 1)
	defer cc.ReleaseMessage(observeContinuation)
	exchangeKey, err := getMessageExchangeKey(observeContinuation, remote)
	require.NoError(t, err)
	resolved, _, err := bw.resolveBlock2ExchangeKey(observeContinuation, remote, exchangeKey)
	require.NoError(t, err)
	require.Equal(t, exchangeKey, resolved)
	require.Equal(t, 1, bw.block2Transfers.length(), "the plain FETCH transfer must stay indexed")

	plainContinuation := newRequest(message.Token{3}, false, 1)
	defer cc.ReleaseMessage(plainContinuation)
	exchangeKey, err = getMessageExchangeKey(plainContinuation, remote)
	require.NoError(t, err)
	resolved, _, err = bw.resolveBlock2ExchangeKey(plainContinuation, remote, exchangeKey)
	require.NoError(t, err)
	require.Equal(t, storedKey, resolved)
}

func TestBlock2ContinuationConfirmationKeepsOtherTransferIndexed(t *testing.T) {
	r := newBlock1Receiver(t, time.Minute)
	token := message.Token{1}
	body := bytes.Repeat([]byte{0x42}, 2*testBlock1Size+100)
	handler := func(w *responsewriter.ResponseWriter[*testClient], _ *pool.Message) {
		require.NoError(t, w.SetResponse(codes.Content, message.TextPlain, bytes.NewReader(body)))
	}
	request := r.cc.AcquireMessage(t.Context())
	request.SetCode(codes.GET)
	request.SetToken(token)
	require.NoError(t, request.SetPath("/big"))
	matchingKey := requestMatchingKey(request, r.remote)
	r.cc.ReleaseMessage(request)

	require.Equal(t, codes.Content, r.get(token, nil, handler).code)
	key, matches := r.bw.block2Transfers.find(block2Position{matchingKey: matchingKey})
	require.Equal(t, 1, matches)

	// A lookup that found another transfer under this key, which was then
	// replaced by this one, must not unindex it.
	found := r.bw.sendingMessagesCache.Load(key)
	require.NotNil(t, found)
	require.False(t, r.bw.confirmBlock2Continuation(key, found.Data(), &block2Lookup{requestKey: testOtherKey(matchingKey)}))
	_, matches = r.bw.block2Transfers.find(block2Position{matchingKey: matchingKey})
	require.Equal(t, 1, matches)
}

// An expired transfer that is still cached is skipped, not dropped from the
// index: rolling expiration may extend it again.
func TestTransferIndexKeepsExpiredTransferUntilRemoved(t *testing.T) {
	c := cache.NewCache[blockwiseKey, *int]()
	index := newTransferIndex[int](c)
	transfer := new(int)
	element := cache.NewElement(transfer, time.Now().Add(time.Minute), nil)
	_, loaded := c.LoadOrStore(testKey(1), element)
	require.False(t, loaded)
	index.insert(testKey(1), transfer, 7)

	element.ValidUntil.Store(time.Now().Add(-time.Second))
	_, matches := index.find(7)
	require.Zero(t, matches)
	require.Equal(t, 1, index.length())

	element.ValidUntil.Store(time.Now().Add(time.Minute))
	key, matches := index.find(7)
	require.Equal(t, 1, matches)
	require.Equal(t, testKey(1), key)

	// A move while expired relinks the transfer under its new position.
	element.ValidUntil.Store(time.Now().Add(-time.Second))
	index.move(testKey(1), transfer, 8)
	element.ValidUntil.Store(time.Now().Add(time.Minute))
	_, matches = index.find(7)
	require.Zero(t, matches)
	key, matches = index.find(8)
	require.Equal(t, 1, matches)
	require.Equal(t, testKey(1), key)

	c.Delete(testKey(1))
	_, matches = index.find(8)
	require.Zero(t, matches)
	require.Zero(t, index.length())
}

// find counts the transfers of all positions it is given in one snapshot.
func TestTransferIndexFindCountsAllPositions(t *testing.T) {
	c := cache.NewCache[blockwiseKey, *int]()
	index := newTransferIndex[int](c)
	for n, position := range map[uint64]int{1: 7, 2: 8, 3: 8} {
		key := testKey(n)
		transfer := new(int)
		_, loaded := c.LoadOrStore(key, cache.NewElement(transfer, time.Now().Add(time.Minute), nil))
		require.False(t, loaded)
		index.insert(key, transfer, position)
	}
	key, matches := index.find(9, 7)
	require.Equal(t, 1, matches)
	require.Equal(t, testKey(1), key)
	_, matches = index.find(7, 9, 8)
	require.Equal(t, 2, matches)
	_, matches = index.find(9)
	require.Zero(t, matches)
}

// findAccepted counts only the transfers that accept reports true for and
// returns the transfer found under the returned key.
func TestTransferIndexFindAcceptedFiltersCandidates(t *testing.T) {
	c := cache.NewCache[blockwiseKey, *int]()
	index := newTransferIndex[int](c)
	transfers := make(map[blockwiseKey]*int)
	for n, position := range map[uint64]int{1: 7, 2: 7, 3: 8} {
		key := testKey(n)
		transfer := new(int)
		*transfer = int(n)
		transfers[key] = transfer
		_, loaded := c.LoadOrStore(key, cache.NewElement(transfer, time.Now().Add(time.Minute), nil))
		require.False(t, loaded)
		index.insert(key, transfer, position)
	}
	rejectTwo := func(transfer *int) bool { return *transfer != 2 }

	key, transfer, matches := index.findAccepted(rejectTwo, 7)
	require.Equal(t, 1, matches)
	require.Equal(t, testKey(1), key)
	require.Same(t, transfers[testKey(1)], transfer)

	_, _, matches = index.findAccepted(rejectTwo, 7, 8)
	require.Equal(t, 2, matches)
	_, _, matches = index.findAccepted(nil, 7)
	require.Equal(t, 2, matches)

	key, transfer, matches = index.findAccepted(rejectTwo, 9, 8)
	require.Equal(t, 1, matches)
	require.Equal(t, testKey(3), key)
	require.Same(t, transfers[testKey(3)], transfer)

	_, transfer, matches = index.findAccepted(func(*int) bool { return false }, 7, 8)
	require.Zero(t, matches)
	require.Nil(t, transfer)
	require.Equal(t, 3, index.length(), "a rejected transfer stays indexed")
}

// A FETCH continuation that carries its payload (RFC 8132 section 2) selects
// the transfer of that payload from the payload index, among any number of
// transfers of other payloads under the same matching key.
func TestBlock2PayloadIndexSelectsTheTransferOfThePayload(t *testing.T) {
	cc := newTestClient()
	bw := New(cc, time.Minute, func(error) {}, nil)
	remote := &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 5683}
	block1, err := EncodeBlockOption(SZX1024, 1, false)
	require.NoError(t, err)
	fetch := func(token message.Token, query string) *pool.Message {
		r := cc.AcquireMessage(t.Context())
		t.Cleanup(func() { cc.ReleaseMessage(r) })
		r.SetCode(codes.FETCH)
		r.SetToken(token)
		require.NoError(t, r.SetPath("/fetch"))
		if query != "" {
			r.SetBody(bytes.NewReader([]byte(query)))
		}
		r.SetOptionUint32(message.Block2, block1)
		return r
	}
	matchingKey := getRequestMatchingKey(fetch(message.Token{0x01}, ""), remote)
	const transfers = 64
	for i := range transfers {
		msg := cc.AcquireMessage(t.Context())
		t.Cleanup(func() { cc.ReleaseMessage(msg) })
		msg.SetCode(codes.Content)
		msg.SetBody(bytes.NewReader(fetchObserveRepresentation('A')))
		sending := newSendingMessage(msg)
		sending.requestCode = codes.FETCH
		sending.endpoint = remote.String()
		sending.matchingKey.Store(matchingKey)
		sending.payload = fetchPayloadOf(fetch(message.Token{0x01}, "query"+string(rune('a'+i))))
		require.True(t, sending.payload.valid)
		storeIndexedSendingMessage(bw, testKey(uint64(100+i)), cache.NewElement(sending, time.Now().Add(time.Minute), nil))
	}
	require.Equal(t, transfers, bw.block2PayloadTransfers.length())

	own := testKey(7)
	resolved, lookup, err := bw.resolveBlock2ExchangeKey(fetch(message.Token{0x02}, "queryc"), remote, own)
	require.NoError(t, err)
	require.Equal(t, testKey(102), resolved)
	require.NotNil(t, lookup)

	// Without its payload the continuation is ambiguous (RFC 7959 section 2.4).
	_, _, err = bw.resolveBlock2ExchangeKey(fetch(message.Token{0x03}, ""), remote, own)
	require.Error(t, err)

	// A continuation with a payload no transfer answers is a new request.
	resolved, lookup, err = bw.resolveBlock2ExchangeKey(fetch(message.Token{0x04}, "other"), remote, own)
	require.NoError(t, err)
	require.Equal(t, own, resolved)
	require.Nil(t, lookup)
}

// Storing a FETCH notification replaces the transfer of the earlier
// notification of its observation in the indexes as well.
func TestStoreFetchNotificationKeepsBlock2IndexesConsistent(t *testing.T) {
	cc := newTestClient()
	bw := New(cc, time.Minute, func(error) {}, nil)
	remote := &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 5683}
	token := message.Token{0x01}
	exchangeKey, matchingKey := testKey(42), testKey(7)
	notification := func() *sendingMessage {
		msg := cc.AcquireMessage(t.Context())
		t.Cleanup(func() { cc.ReleaseMessage(msg) })
		msg.SetCode(codes.Content)
		msg.SetToken(token)
		msg.SetObserve(2)
		msg.SetBody(bytes.NewReader(fetchObserveRepresentation('N')))
		sending := newSendingMessage(msg)
		sending.requestCode = codes.FETCH
		sending.endpoint = remote.String()
		sending.matchingKey.Store(matchingKey)
		sending.observation = true
		sending.observationToken = string(token)
		return sending
	}
	position := block2Position{matchingKey: matchingKey, observe: true}

	first := notification()
	require.True(t, bw.storeFetchNotification(exchangeKey, bw.newFetchNotificationElement(exchangeKey, first, time.Now().Add(time.Minute)), false))
	key, found, matches := bw.block2Transfers.findAccepted(nil, position)
	require.Equal(t, 1, matches)
	require.Equal(t, exchangeKey, key)
	require.Same(t, first, found)

	second := notification()
	require.True(t, bw.storeFetchNotification(exchangeKey, bw.newFetchNotificationElement(exchangeKey, second, time.Now().Add(time.Minute)), false))
	_, found, matches = bw.block2Transfers.findAccepted(nil, position)
	require.Equal(t, 1, matches)
	require.Same(t, second, found)
	require.Equal(t, 1, bw.block2Transfers.length())
	require.Equal(t, 1, bw.block2PayloadTransfers.length())

	// The notification goes under its second key while its own one holds a
	// request with the same token.
	bw.deleteSendingMessage(exchangeKey)
	other := newSendingMessage(cc.AcquireMessage(t.Context()))
	t.Cleanup(func() { cc.ReleaseMessage(other.Message) })
	other.trackedRequest = true
	_, loaded, err := bw.storeSendingMessage(exchangeKey, other, time.Now().Add(time.Minute))
	require.NoError(t, err)
	require.False(t, loaded)
	third := notification()
	require.True(t, bw.storeFetchNotification(exchangeKey, bw.newFetchNotificationElement(exchangeKey, third, time.Now().Add(time.Minute)), false))
	key, found, matches = bw.block2Transfers.findAccepted(nil, position)
	require.Equal(t, 1, matches)
	require.Equal(t, notificationExchangeKey(exchangeKey), key)
	require.Same(t, third, found)

	// Expiration unindexes the transfer under whichever key it is stored.
	bw.CheckExpirations(time.Now().Add(2 * time.Minute))
	require.Zero(t, bw.block2Transfers.length())
	require.Zero(t, bw.block2PayloadTransfers.length())
}
