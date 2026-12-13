package blockwise

import (
	"bytes"
	"encoding/binary"
	"net"
	"testing"
	"time"

	"github.com/plgd-dev/go-coap/v3/message"
	"github.com/plgd-dev/go-coap/v3/message/codes"
	"github.com/plgd-dev/go-coap/v3/message/pool"
	"github.com/plgd-dev/go-coap/v3/net/oscore"
	"github.com/plgd-dev/go-coap/v3/net/responsewriter"
	"github.com/stretchr/testify/require"
)

func BenchmarkTokenExchangeKey(b *testing.B) {
	token := message.Token{1, 2, 3, 4, 5, 6, 7, 8}
	b.ReportAllocs()
	for b.Loop() {
		_ = tokenExchangeKey(token)
	}
}

func BenchmarkMessageExchangeKey(b *testing.B) {
	cc := newTestClient()
	remote := &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 5683}
	for _, code := range []codes.Code{codes.GET, codes.PUT} {
		b.Run(code.String(), func(b *testing.B) {
			req := cc.AcquireMessage(b.Context())
			defer cc.ReleaseMessage(req)
			req.SetCode(code)
			req.SetToken(message.Token{1, 2, 3, 4, 5, 6, 7, 8})
			if err := req.SetPath("/a/b/c"); err != nil {
				b.Fatal(err)
			}
			b.ReportAllocs()
			for b.Loop() {
				// As HandleWithResultAndUnpairedResponse does, the keys are
				// kept on the stack; computing the endpoint string allocates.
				keys := newRequestKeys(req.Code(), req.Options(), remote)
				if _, err := getMessageExchangeKeyWithKeys(req, &keys); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}

func newRequestKeysFor(r *pool.Message, remoteAddr net.Addr) *requestKeys {
	keys := newRequestKeys(r.Code(), r.Options(), remoteAddr)
	return &keys
}

func getMessageExchangeKey(r *pool.Message, remoteAddr net.Addr) (blockwiseKey, error) {
	return getMessageExchangeKeyWithKeys(r, newRequestKeysFor(r, remoteAddr))
}

func requestMatchingKey(r *pool.Message, remoteAddr net.Addr) blockwiseKey {
	return newRequestKeysFor(r, remoteAddr).matchingKey()
}

// A request found outside BlockWise pairs a response only when its token is the
// response's token: the outside lookup may be keyed by a token hash.
func TestGetSentRequestFromOutsideRequiresSameToken(t *testing.T) {
	tokenA := message.Token{0x01}
	tokenB := message.Token{0x42, 0x2f, 0xf4, 0x42, 0x2f, 0xf4, 0x42, 0xf1}
	require.Equal(t, tokenA.Hash(), tokenB.Hash())

	cc := newTestClient()
	bw := New(cc, time.Minute, func(error) {}, func(token message.Token) (*pool.Message, bool) {
		if token.Hash() != tokenA.Hash() {
			return nil, false
		}
		req := cc.AcquireMessage(t.Context())
		req.SetCode(codes.GET)
		req.SetToken(tokenA)
		return req, true
	})

	require.Nil(t, bw.getSentRequest(tokenExchangeKey(tokenB), tokenB, nil),
		"a request with another token must not be paired")
	req := bw.getSentRequest(tokenExchangeKey(tokenA), tokenA, nil)
	require.NotNil(t, req)
	require.Equal(t, tokenA, req.Token())
	cc.ReleaseMessage(req)
}

// Keys derived for different purposes never coincide, even for inputs that
// encode to the same bytes.
func TestExchangeKeyDomainSeparation(t *testing.T) {
	remote := &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 5683}
	endpointKey, err := getExchangeKey(nil, remote)
	require.NoError(t, err)
	// A token with the bytes of the endpoint string.
	tokenKey := tokenExchangeKey(message.Token(remote.String()))
	require.NotEqual(t, endpointKey, tokenKey)

	cc := newTestClient()
	req := cc.AcquireMessage(t.Context())
	defer cc.ReleaseMessage(req)
	req.SetCode(codes.GET)
	tokenlessKey, err := getMessageExchangeKey(req, remote)
	require.NoError(t, err)
	require.NotEqual(t, endpointKey, tokenlessKey)
	require.NotEqual(t, tokenKey, tokenlessKey)
	// A tokenless request is keyed by its matching key, scoped to its OSCORE
	// identity like every request exchange key; see
	// TestTokenlessOSCOREBlock2TransferKey for the key Handle stores it under.
	require.Equal(t, getRequestMatchingKey(req, remote), tokenlessKey)
	identity := blockProtectionIdentityFromRequestInfo(oscore.RequestInfo{Protected: true, RecipientID: []byte(testClientARecipientID)})
	require.Equal(t, scopeExchangeKeyToIdentity(getRequestMatchingKey(req, remote), identity),
		exchangeKeyForIdentity(codes.GET, tokenlessKey, identity))
	require.NotEqual(t, tokenlessKey, exchangeKeyForIdentity(codes.GET, tokenlessKey, identity))

	// The OSCORE-scoped key differs from the key it scopes.
	scoped := scopeExchangeKeyToIdentity(tokenKey, blockProtectionIdentity{protected: true})
	require.NotEqual(t, tokenKey, scoped)
	require.Equal(t, tokenKey, scopeExchangeKeyToIdentity(tokenKey, blockProtectionIdentity{}))

	// Every derivation hashes its own domain label first.
	for _, domain := range []string{"token", "endpoint"} {
		require.NotEqual(t, exchangeKeyDigest(domain, []byte("x")), exchangeKeyDigest("x", []byte(domain)))
	}
	require.NotEqual(t, exchangeKeyDigest("token", []byte("ab")), exchangeKeyDigest("token", []byte("a"), []byte("b")),
		"parts are length-prefixed")
}

// The matching key without Observe differs from the matching key only for a
// request with Observe, and a GET with a token is keyed without it, as its
// Block2 continuations omit Observe.
func TestMatchingKeyWithoutObserve(t *testing.T) {
	remote := &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 5683}
	cc := newTestClient()
	req := cc.AcquireMessage(t.Context())
	defer cc.ReleaseMessage(req)
	req.SetCode(codes.GET)
	req.SetToken(message.Token{1, 2})
	require.NoError(t, req.SetPath("/obs"))
	plain := newRequestKeysFor(req, remote)
	require.Equal(t, plain.matchingKey(), plain.matchingKeyWithoutObserve())
	plainExchange, err := getMessageExchangeKey(req, remote)
	require.NoError(t, err)

	req.SetObserve(0)
	observe := newRequestKeysFor(req, remote)
	require.NotEqual(t, observe.matchingKey(), observe.matchingKeyWithoutObserve())
	require.Equal(t, plain.matchingKey(), observe.matchingKeyWithoutObserve())
	observeExchange, err := getMessageExchangeKey(req, remote)
	require.NoError(t, err)
	require.Equal(t, plainExchange, observeExchange)
	require.NotEqual(t, tokenExchangeKey(req.Token()), observeExchange)
}

// Deriving a key does not allocate. AllocsPerRun measures the warm path: the
// endpoint string is computed once per request and memoized by requestKeys,
// so it is computed before the measured runs.
func TestExchangeKeysDoNotAllocate(t *testing.T) {
	token := message.Token{1, 2, 3, 4, 5, 6, 7, 8}
	require.Zero(t, testing.AllocsPerRun(100, func() {
		_ = tokenExchangeKey(token)
	}))

	cc := newTestClient()
	remote := &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 5683}
	endpoint := remote.String()
	require.Zero(t, testing.AllocsPerRun(100, func() {
		_ = endpointExchangeKey(endpoint)
	}))

	// A tokenless GET is keyed by its matching key, hashed from its options.
	req := cc.AcquireMessage(t.Context())
	defer cc.ReleaseMessage(req)
	req.SetCode(codes.GET)
	require.NoError(t, req.SetPath("/a/b/c"))
	require.NoError(t, req.AddQuery("x=1"))
	key, err := getMessageExchangeKey(req, remote)
	require.NoError(t, err)
	require.Equal(t, getRequestKeyForOptions(req.Code(), req.Options(), endpoint, true, true), key)
	require.Zero(t, testing.AllocsPerRun(100, func() {
		_ = getRequestKeyForOptions(req.Code(), req.Options(), endpoint, true, true)
	}))
	require.Zero(t, testing.AllocsPerRun(100, func() {
		_ = scopeExchangeKeyToIdentity(key, blockProtectionIdentity{protected: true, recipientID: "client"})
	}))
}

// testKey returns a distinct key for each n, ordered like n. testKey(0) is the
// zero key, which marks a disabled key, so it panics: a test that wants the
// zero key spells it blockwiseKey{}.
func testKey(n uint64) blockwiseKey {
	if n == 0 {
		panic("testKey(0) is the zero key")
	}
	var key blockwiseKey
	binary.BigEndian.PutUint64(key[len(key)-8:], n)
	return key
}

// testOtherKey returns a key that differs from key.
func testOtherKey(key blockwiseKey) blockwiseKey {
	return exchangeKeyDigest("test-other", key[:])
}

func getRequestMatchingKeyWithObserve(r *pool.Message, remoteAddr net.Addr, includeObserve bool) blockwiseKey {
	return getRequestKeyForOptions(r.Code(), r.Options(), remoteAddr.String(), includeObserve, true)
}

func getRequestMatchingKey(r *pool.Message, remoteAddr net.Addr) blockwiseKey {
	return getRequestMatchingKeyWithObserve(r, remoteAddr, true)
}

func (b *BlockWise[C]) resolveBlock2ExchangeKey(r *pool.Message, remoteAddr net.Addr, exchangeKey blockwiseKey) (blockwiseKey, *block2Lookup, error) {
	return b.resolveBlock2ExchangeKeyWithPayload(r, remoteAddr, exchangeKey, newRequestKeysFor(r, remoteAddr), fetchPayloadOf(r))
}

// The FETCH observation key is the matching key without Observe and without
// Request-Tag: it equals matchingKeyWithoutObserve for a registration without
// a Request-Tag and differs from it, and from matchingKey, with one.
func TestFetchObservationKey(t *testing.T) {
	remote := &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 5683}
	cc := newTestClient()
	newFetch := func(tag []byte) *pool.Message {
		req := cc.AcquireMessage(t.Context())
		t.Cleanup(func() { cc.ReleaseMessage(req) })
		req.SetCode(codes.FETCH)
		req.SetToken(message.Token{1})
		require.NoError(t, req.SetPath("/q"))
		req.SetObserve(0)
		if tag != nil {
			req.AddOptionBytes(message.RequestTag, tag)
		}
		return req
	}
	untagged := newRequestKeysFor(newFetch(nil), remote)
	require.Equal(t, untagged.matchingKeyWithoutObserve(), untagged.fetchObservationKey())
	require.NotEqual(t, untagged.matchingKey(), untagged.fetchObservationKey())

	tagged := newRequestKeysFor(newFetch([]byte{7}), remote)
	require.Equal(t, untagged.fetchObservationKey(), tagged.fetchObservationKey(),
		"Request-Tag is not part of the FETCH observation key")
	require.NotEqual(t, tagged.matchingKeyWithoutObserve(), tagged.fetchObservationKey())
	require.NotEqual(t, tagged.matchingKey(), tagged.fetchObservationKey())
	require.NotEqual(t, untagged.matchingKeyWithoutObserve(), tagged.matchingKeyWithoutObserve(),
		"Request-Tag is part of the matching key (RFC 9175 section 3.3)")
}

// The keys derived from a key or an endpoint are the digests of their own
// domain and differ from the key they derive from.
func TestDerivedKeyEncodings(t *testing.T) {
	key := tokenExchangeKey(message.Token{1, 2})
	notification := notificationExchangeKey(key)
	require.Equal(t, exchangeKeyDigest("fetch-notification", key[:]), notification)
	require.NotEqual(t, key, notification)
	require.NotEqual(t, notification, notificationExchangeKey(notification))

	const endpoint = "127.0.0.1:5683"
	require.Equal(t, exchangeKeyDigest("endpoint", []byte(endpoint)), endpointExchangeKey(endpoint))
	require.Equal(t, exchangeKeyDigest("token", []byte{1, 2}), key)
}

// Matchable requests may differ in elective NoCacheKey options only (RFC 9175
// section 1.1, RFC 7252 section 5.4.6): option 28 is elective NoCacheKey and
// left out of the matching key, while 29, a critical NoCacheKey option, and
// 30, an unsafe one, are part of it.
func TestMatchingKeyOmitsOnlyElectiveNoCacheKeyOptions(t *testing.T) {
	remote := &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 5683}
	cc := newTestClient()
	key := func(opts ...message.Option) blockwiseKey {
		req := cc.AcquireMessage(t.Context())
		defer cc.ReleaseMessage(req)
		req.SetCode(codes.GET)
		require.NoError(t, req.SetPath("/a"))
		for _, o := range opts {
			req.AddOptionBytes(o.ID, o.Value)
		}
		return getRequestMatchingKey(req, remote)
	}
	base := key()
	for id := message.OptionID(0); id < 2048; id++ {
		noCacheKey := id&0x1e == 0x1c
		critical := id&0x01 != 0
		require.Equal(t, noCacheKey && !critical, isElectiveNoCacheKey(id), "option %d", id)
	}
	require.Equal(t, base, key(message.Option{ID: 28, Value: []byte{1}}))
	require.Equal(t, base, key(message.Option{ID: message.Size1, Value: []byte{1}}))
	require.NotEqual(t, base, key(message.Option{ID: 29, Value: []byte{1}}))
	require.NotEqual(t, base, key(message.Option{ID: 30, Value: []byte{1}}))
}

// requestKeys hashes the options it was built from: once built from the
// snapshot of a request, its keys do not change with the request, e.g. after
// its handler took it over.
func TestRequestKeysUseTheSnapshotOfTheRequest(t *testing.T) {
	remote := &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 5683}
	cc := newTestClient()
	req := cc.AcquireMessage(t.Context())
	defer cc.ReleaseMessage(req)
	req.SetCode(codes.FETCH)
	req.SetToken(message.Token{1})
	require.NoError(t, req.SetPath("/a"))
	want := getRequestMatchingKey(req, remote)
	snapshot := snapshotReceivedMessage(req)
	keys := newRequestKeys(snapshot.code, snapshot.options, remote)
	require.NoError(t, req.SetPath("/changed"))
	req.SetCode(codes.GET)
	require.Equal(t, want, keys.matchingKey())
	require.NotEqual(t, want, getRequestMatchingKey(req, remote))
}

// Loading an atomicBlockwiseKey and storing the zero key do not allocate;
// storing another key allocates its copy once.
func TestAtomicBlockwiseKeyAllocations(t *testing.T) {
	var a atomicBlockwiseKey
	key := testKey(1)
	require.Zero(t, testing.AllocsPerRun(100, func() { _ = a.Load() }))
	require.Zero(t, testing.AllocsPerRun(100, func() { a.Store(blockwiseKey{}) }))
	require.InDelta(t, 1, testing.AllocsPerRun(100, func() { a.Store(key) }), 0)
	require.Equal(t, key, a.Load())
	a.Store(blockwiseKey{})
	require.True(t, a.Load().isZero())
}

// A response stored by WriteMessage is found only for the token it carries,
// not for another token whose key holds it (RFC 7252 section 5.3.1).
func TestFindWriteMessageTransferRequiresItsToken(t *testing.T) {
	tokenA, tokenB := message.Token{0x0a}, message.Token{0x0b}
	cc := newTestClient()
	bw := New(cc, time.Minute, func(error) {}, nil)
	remote := &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 5683}
	msg := cc.AcquireMessage(t.Context())
	msg.SetCode(codes.Content)
	msg.SetToken(tokenA)
	msg.SetBody(bytes.NewReader(bytes.Repeat([]byte{1}, 64)))
	// Store the response of tokenA under the key of tokenB, as a key shared
	// by both tokens would.
	_, loaded, err := bw.storeSendingMessage(tokenExchangeKey(tokenB), newSendingMessage(msg), time.Now().Add(time.Minute))
	require.NoError(t, err)
	require.False(t, loaded)
	_, _, ok := bw.findWriteMessageTransfer(tokenB, remote, blockwiseKey{}, blockProtectionIdentity{})
	require.False(t, ok, "a response with another token is not resumed")
}

// BenchmarkHandleGET measures handling a GET answered in one block, including
// the derivation of its keys.
func BenchmarkHandleGET(b *testing.B) {
	cc := newTestClient()
	bw := New(cc, time.Minute, func(error) {}, nil)
	remote := &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 5683}
	req := cc.AcquireMessage(b.Context())
	defer cc.ReleaseMessage(req)
	req.SetCode(codes.GET)
	req.SetToken(message.Token{1, 2, 3, 4})
	require.NoError(b, req.SetPath("/a/b"))
	w := responsewriter.New(cc.AcquireMessage(b.Context()), cc)
	defer func() { cc.ReleaseMessage(w.Message()) }()
	b.ReportAllocs()
	for b.Loop() {
		w.Message().Reset()
		bw.Handle(w, req, SZX1024, 1024, remote, func(*responsewriter.ResponseWriter[*testClient], *pool.Message) {})
	}
}

// A Block2 continuation of a method with a body other than FETCH may omit
// Content-Format and OCF-Content-Format-Version, so its continuation key
// leaves them out; for GET and FETCH it is the matching key.
func TestContinuationKeyLeavesOutRequestPayloadOptions(t *testing.T) {
	remote := &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 5683}
	cc := newTestClient()
	newRequest := func(code codes.Code, payloadOptions bool) *requestKeys {
		req := cc.AcquireMessage(t.Context())
		t.Cleanup(func() { cc.ReleaseMessage(req) })
		req.SetCode(code)
		req.SetToken(message.Token{1})
		require.NoError(t, req.SetPath("/a"))
		req.SetObserve(0)
		if payloadOptions {
			req.SetContentFormat(message.AppCBOR)
			req.AddOptionBytes(message.OCFContentFormatVersion, []byte{0x08, 0x00})
		}
		return newRequestKeysFor(req, remote)
	}
	for _, code := range []codes.Code{codes.POST, codes.PUT, codes.PATCH, codes.IPATCH} {
		with, without := newRequest(code, true), newRequest(code, false)
		require.NotEqual(t, with.matchingKey(), without.matchingKey(), code)
		require.Equal(t, without.matchingKey(), with.continuationKey(), code)
		require.Equal(t, without.matchingKeyWithoutObserve(), with.continuationKeyWithoutObserve(), code)
		require.Equal(t, without.matchingKey(), without.continuationKey(), code)
	}
	for _, code := range []codes.Code{codes.GET, codes.FETCH} {
		keys := newRequest(code, true)
		require.Equal(t, keys.matchingKey(), keys.continuationKey(), code)
		require.Equal(t, keys.matchingKeyWithoutObserve(), keys.continuationKeyWithoutObserve(), code)
	}
	keys := newRequest(codes.PUT, true)
	keys.endpointString()
	require.Zero(t, testing.AllocsPerRun(100, func() {
		_ = hashRequestKey(keys.code, keys.options, keys.endpoint, true, true, false)
	}))
}
