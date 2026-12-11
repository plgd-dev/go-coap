package blockwise

import (
	"encoding/binary"
	"net"
	"testing"
	"time"

	"github.com/plgd-dev/go-coap/v3/message"
	"github.com/plgd-dev/go-coap/v3/message/codes"
	"github.com/plgd-dev/go-coap/v3/message/pool"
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
				if _, err := getMessageExchangeKey(req, remote); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}

func newRequestKeysFor(r *pool.Message, remoteAddr net.Addr) *requestKeys {
	return newRequestKeys(r.Code(), r.Options(), remoteAddr)
}

func getMessageExchangeKey(r *pool.Message, remoteAddr net.Addr) (blockwiseKey, error) {
	return getMessageExchangeKeyWithKeys(r, remoteAddr, newRequestKeysFor(r, remoteAddr))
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
	// invalidateObservationTransfers drops a tokenless transfer by comparing its
	// exchange key with its matching key scoped to the OSCORE identity, so the
	// two must be equal.
	require.Equal(t, getRequestMatchingKey(req, remote), tokenlessKey)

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

// testKey returns a distinct key for each n, ordered like n.
func testKey(n uint64) blockwiseKey {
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
