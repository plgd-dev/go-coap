package blockwise

import (
	"bytes"
	"net"
	"testing"
	"time"

	"github.com/plgd-dev/go-coap/v3/internal/testutil"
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
	requireIndexedAt := func(received int64) {
		t.Helper()
		// Look up the new offset first: an entry left under the old one
		// would not be found there.
		key, matches := r.bw.block1Transfers.find(position(received))
		require.Equal(t, 1, matches)
		require.Equal(t, exchangeKey, key)
		_, matches = r.bw.block1Transfers.find(position(received - testBlock1Size))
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
	require.Equal(t, 1, bw.block2SelectorTransfers.length())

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
	require.Zero(t, bw.block2SelectorTransfers.length())
	require.Zero(t, bw.block2PayloadSelectorTransfers.length())
}

// replace leaves only its transfer at the position and does nothing for a
// transfer that is not stored.
func TestTransferIndexReplaceKeepsOneTransferAtPosition(t *testing.T) {
	c := cache.NewCache[blockwiseKey, *int]()
	index := newTransferIndex[int](c)
	store := func(n uint64) *int {
		transfer := new(int)
		_, loaded := c.LoadOrStore(testKey(n), cache.NewElement(transfer, time.Now().Add(time.Minute), nil))
		require.False(t, loaded)
		return transfer
	}
	for n, position := range map[uint64]int{1: 7, 2: 7, 3: 8} {
		index.insert(testKey(n), store(n), position)
	}
	index.replace(testKey(4), new(int), 7)
	require.Equal(t, 3, index.length())

	index.replace(testKey(4), store(4), 7)
	key, matches := index.find(7)
	require.Equal(t, 1, matches)
	require.Equal(t, testKey(4), key)
	key, matches = index.find(8)
	require.Equal(t, 1, matches)
	require.Equal(t, testKey(3), key)
	require.Equal(t, 2, index.length())
	require.Equal(t, 4, c.Length(), "a replaced transfer stays stored")
}

// A lookup looks at a bounded number of transfers, rejected and expired ones
// included, and takes a position with more of them as ambiguous.
func TestTransferIndexLookupIsBounded(t *testing.T) {
	fill := func(transfers int, validUntil time.Time) *transferIndex[int, *int] {
		c := cache.NewCache[blockwiseKey, *int]()
		index := newTransferIndex[int](c)
		for n := range transfers {
			key, transfer := testKey(uint64(n+1)), new(int)
			c.Store(key, cache.NewElement(transfer, validUntil, nil))
			index.insert(key, transfer, 7)
		}
		return index
	}
	visited := 0
	reject := func(*int) bool {
		visited++
		return false
	}
	valid, expired := time.Now().Add(time.Minute), time.Now().Add(-time.Second)

	_, _, matches := fill(DefaultSendingMessagesCacheMaxEntries, valid).findAccepted(reject, 7)
	require.Equal(t, 2, matches)
	require.LessOrEqual(t, visited, maxVisitedTransfers)

	visited = 0
	_, matches = fill(DefaultReceivingMessagesCacheMaxEntries, valid).findWithCurrentPosition(7, func(*int) int {
		visited++
		return 8
	})
	require.Equal(t, 2, matches)
	require.LessOrEqual(t, visited, maxVisitedTransfers)

	_, matches = fill(DefaultSendingMessagesCacheMaxEntries, expired).find(7)
	require.Equal(t, 2, matches)

	// A position that holds no more than the bound is still counted exactly.
	_, _, matches = fill(maxVisitedTransfers, valid).findAccepted(reject, 7)
	require.Zero(t, matches)
	_, matches = fill(maxVisitedTransfers, expired).find(7)
	require.Zero(t, matches)
}

// With more transfers stored than a lookup looks at, a continuation that
// leaves out the options describing the payload is still served from the
// transfer stored with its token.
func TestBlock2SelectorIndexSelectsTheTransferOfTheToken(t *testing.T) {
	const transfers = 2 * maxVisitedTransfers
	p := newPayloadOptionsReceiver(t, codes.POST)
	for i := range transfers {
		p.body = bytes.Repeat([]byte{byte(i)}, 2*testBlock1Size)
		code, _ := p.send(payloadOptionsRequest{token: message.Token{1, byte(i)}})
		require.Equal(t, codes.Content, code)
	}

	code, _ := p.send(payloadOptionsRequest{token: message.Token{2}, continuation: true})
	require.Equal(t, codes.RequestEntityIncomplete, code)
	for i := range transfers {
		code, payload := p.send(payloadOptionsRequest{token: message.Token{1, byte(i)}, continuation: true})
		require.Equal(t, codes.Content, code)
		require.Equal(t, bytes.Repeat([]byte{byte(i)}, testBlock1Size), payload)
	}
	require.Equal(t, transfers, p.calls)
	require.Zero(t, p.r.bw.block2SelectorTransfers.length())
}

// With more observations registered than a lookup looks at, a FETCH
// continuation that has a new token is still served from the response of the
// observation that it tells by its Request-Tag, its payload, or both.
func TestBlock2SelectorIndexSelectsTheObservationOfTheRequestTag(t *testing.T) {
	const all = 2 * maxVisitedTransfers
	own := func(i int) int { return i }
	same := func(int) int { return all }
	for _, tt := range []struct {
		name string
		// tag and query give the Request-Tag, if not 0, and the payload of
		// an observation.
		tag, query  func(i int) int
		withPayload bool
	}{
		{name: "tags", tag: own, query: own},
		{name: "tags, one payload", tag: own, query: same, withPayload: true},
		{name: "payloads, no tag", tag: func(int) int { return 0 }, query: own, withPayload: true},
		{name: "payloads, one tag", tag: same, query: own, withPayload: true},
		{
			// Half of them have the payload of observation 0, half its tag.
			name: "one payload or one tag", withPayload: true,
			tag:   func(i int) int { return 1 + i*(i%2) },
			query: func(i int) int { return i * ((i + 1) % 2) },
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			testBlock2SelectorIndexSelectsTheObservation(t, tt.tag, tt.query, tt.withPayload)
		})
	}
}

func testBlock2SelectorIndexSelectsTheObservation(t *testing.T, tag, query func(i int) int, withPayload bool) {
	const observations = 2 * maxVisitedTransfers
	cc := newTestClient()
	bw := New(cc, time.Minute, func(error) {}, nil)
	remote := &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 5683}
	block2, err := EncodeBlockOption(SZX16, 1, false)
	require.NoError(t, err)
	fetch := func(i int, continuation bool) (codes.Code, []byte) {
		r := cc.AcquireMessage(t.Context())
		defer cc.ReleaseMessage(r)
		r.SetCode(codes.FETCH)
		require.NoError(t, r.SetPath("/records"))
		if tag(i) != 0 {
			require.NoError(t, r.SetRequestTag([]byte{byte(tag(i))}))
		}
		if continuation {
			r.SetToken(message.Token{2, byte(i)})
			r.SetOptionUint32(message.Block2, block2)
		} else {
			r.SetToken(message.Token{1, byte(i)})
			r.SetObserve(0)
		}
		if !continuation || withPayload {
			r.SetBody(bytes.NewReader([]byte{byte(query(i))}))
		}
		w := responsewriter.New(cc.AcquireMessage(t.Context()), cc)
		defer func() { cc.ReleaseMessage(w.Message()) }()
		w.Message().SetToken(r.Token())
		bw.Handle(w, r, SZX16, 1024, remote, func(w *responsewriter.ResponseWriter[*testClient], _ *pool.Message) {
			require.NoError(t, w.SetResponse(codes.Content, message.AppOctets, bytes.NewReader(bytes.Repeat([]byte{byte(i)}, 32))))
			w.Message().SetObserve(2)
		})
		payload, err := w.Message().ReadBody()
		require.NoError(t, err)
		return w.Message().Code(), payload
	}
	for i := range observations {
		code, _ := fetch(i, false)
		require.Equal(t, codes.Content, code)
	}

	code, _ := fetch(observations, true)
	require.Equal(t, codes.RequestEntityIncomplete, code)
	for i := range observations {
		code, payload := fetch(i, true)
		require.Equal(t, codes.Content, code)
		require.Equal(t, bytes.Repeat([]byte{byte(i)}, 16), payload)
	}
	bw.CheckExpirations(time.Now().Add(2 * time.Minute))
	require.Zero(t, bw.block2SelectorTransfers.length())
	require.Zero(t, bw.block2PayloadSelectorTransfers.length())
}

// The cache and the index give back the memory of expired transfers while other
// transfers are still stored and found.
func TestTransferIndexGivesBackMemoryOfExpiredTransfers(t *testing.T) {
	for _, test := range []struct {
		name     string
		rounds   uint64
		position func(round, n uint64) int64
	}{
		{"one position per transfer", 1, func(_, n uint64) int64 { return int64(n) }},
		{"one position per round", 128, func(round, _ uint64) int64 { return int64(round) }},
	} {
		t.Run(test.name, func(t *testing.T) {
			c := cache.NewCache[blockwiseKey, *int]()
			index := newTransferIndex[block1Position](c)
			now := time.Now()
			store := func(key blockwiseKey, received int64, expire time.Time) {
				transfer := new(int)
				_, loaded := c.LoadOrStore(key, cache.NewElement(transfer, expire, func(d *int) { index.remove(key, d) }))
				require.False(t, loaded)
				index.insert(key, transfer, block1Position{received: received})
			}
			// With many rounds a transfer of each one stays, which keeps the
			// index near the size it had at its peak.
			burst := 4096 / min(test.rounds, 16)
			before := testutil.LiveHeap()
			for round := range test.rounds {
				store(testKey(1+round), test.position(round, 0), now.Add(time.Hour))
				for n := uint64(1); n < burst; n++ {
					store(testKey(1<<32+n), test.position(round, n), now.Add(time.Minute))
				}
				c.CheckExpirations(now.Add(2 * time.Minute))
			}
			require.Less(t, testutil.LiveHeap()-before, int64(256<<10))
			require.Equal(t, int(test.rounds), index.length())
			for round := range test.rounds {
				key, matches := index.find(block1Position{received: test.position(round, 0)})
				require.Equal(t, 1, matches)
				require.Equal(t, testKey(1+round), key)
			}
		})
	}
}

// A lookup at a position where it has to unlink most of the transfers still
// finds the one that is left, although the index moves to new maps under it.
func TestTransferIndexShrinksDuringLookup(t *testing.T) {
	c := cache.NewCache[blockwiseKey, *int]()
	index := newTransferIndex[int](c)
	for n := uint64(1); n <= 64; n++ {
		element, _ := c.LoadOrStore(testKey(n), cache.NewElement(new(int), time.Now().Add(time.Minute), nil))
		index.insert(testKey(n), element.Data(), 7)
	}
	for n := uint64(2); n <= 64; n++ {
		c.Delete(testKey(n))
	}
	key, matches := index.find(7)
	require.Equal(t, 1, matches)
	require.Equal(t, testKey(1), key)
	require.Equal(t, 1, index.length())
}
