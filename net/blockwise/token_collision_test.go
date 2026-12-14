package blockwise

import (
	"bytes"
	"testing"
	"time"

	"github.com/plgd-dev/go-coap/v3/internal/testutil"
	"github.com/plgd-dev/go-coap/v3/message"
	"github.com/plgd-dev/go-coap/v3/message/codes"
	"github.com/plgd-dev/go-coap/v3/message/pool"
	"github.com/plgd-dev/go-coap/v3/net/responsewriter"
	"github.com/stretchr/testify/require"
)

// collidingTokens returns two tokens that share the legacy CRC64 Token.Hash,
// which blockwise transfers were keyed by.
func collidingTokens(t *testing.T) (message.Token, message.Token) {
	t.Helper()
	tokenA := message.Token{0x01}
	tokenB := message.Token{0x42, 0x2f, 0xf4, 0x42, 0x2f, 0xf4, 0x42, 0xf1}
	require.Equal(t, testutil.TokenHash(tokenA), testutil.TokenHash(tokenB), "the tokens collide under the legacy CRC64 hash")
	return tokenA, tokenB
}

// A response written with WriteMessage, e.g. a separate response, is resumed
// only by a Block2 continuation with its own token (RFC 7252 §5.3.1, RFC 7959
// §2.4): a GET with a token that only shares its key under a weak hash gets a
// representation of its own resource.
func TestWriteMessageResponseIsNotContinuedByCollidingToken(t *testing.T) {
	tokenA, tokenB := collidingTokens(t)
	r := newBlock1Receiver(t, time.Minute)
	stored := bytes.Repeat([]byte("S"), 3*testBlock1Size)
	public := bytes.Repeat([]byte("P"), 3*testBlock1Size)

	msg := r.cc.AcquireMessage(t.Context())
	defer r.cc.ReleaseMessage(msg)
	msg.SetCode(codes.Content)
	msg.SetToken(tokenA)
	msg.SetBody(bytes.NewReader(stored))
	require.NoError(t, r.bw.WriteMessage(msg, SZX1024, 64*1024, r.remote, func(m *pool.Message) error {
		r.cc.ReleaseMessage(m)
		return nil
	}))

	block, err := EncodeBlockOption(SZX1024, 1, false)
	require.NoError(t, err)
	// The response is resumed with its own token.
	resp := r.get(tokenA, &block, func(*responsewriter.ResponseWriter[*testClient], *pool.Message) {
		require.Fail(t, "the continuation of the stored response is served from it")
	})
	require.Equal(t, stored[testBlock1Size:2*testBlock1Size], resp.payload)

	called := false
	resp = r.get(tokenB, &block, func(w *responsewriter.ResponseWriter[*testClient], _ *pool.Message) {
		called = true
		require.NoError(t, w.SetResponse(codes.Content, message.TextPlain, bytes.NewReader(public)))
	})
	require.True(t, called, "the request with another token is handled as a new one")
	require.Equal(t, codes.Content, resp.code)
	require.Equal(t, public[testBlock1Size:2*testBlock1Size], resp.payload,
		"a request with another token must not read the stored response")
}

// The Block2 responses a client receives for two requests whose tokens share
// the legacy key are assembled separately (RFC 7252 §5.3.2): a block with one
// token never continues the body received with the other.
func TestBlock2ResponsesOfCollidingTokensAreNotMerged(t *testing.T) {
	tokenA, tokenB := collidingTokens(t)
	cc := newTestClient()
	bw := New(cc, time.Minute, func(error) {}, func(token message.Token) (*pool.Message, bool) {
		// Both requests are outstanding, each with its own token.
		req := cc.AcquireMessage(t.Context())
		req.SetCode(codes.GET)
		req.SetToken(token)
		return req, true
	})
	var bodies [][]byte
	handle := func(token message.Token, num int64, more bool, body []byte) {
		resp := cc.AcquireMessage(t.Context())
		defer cc.ReleaseMessage(resp)
		resp.SetCode(codes.Content)
		resp.SetToken(token)
		value, err := EncodeBlockOption(SZX16, num, more)
		require.NoError(t, err)
		resp.SetOptionUint32(message.Block2, value)
		resp.SetBody(bytes.NewReader(body))
		w := responsewriter.New(cc.AcquireMessage(t.Context()), cc)
		defer func() { cc.ReleaseMessage(w.Message()) }()
		bw.Handle(w, resp, SZX1024, 1024, nil, func(_ *responsewriter.ResponseWriter[*testClient], r *pool.Message) {
			body, err := r.ReadBody()
			require.NoError(t, err)
			bodies = append(bodies, body)
		})
	}
	partA := bytes.Repeat([]byte("A"), 16)
	partB := []byte("BBBB")
	handle(tokenA, 0, true, partA)
	handle(tokenB, 1, false, partB)
	require.Empty(t, bodies, "a block with another token must not complete the body of the first")

	// The transfer of token A is still there and completes with its own block.
	lastA := []byte("aaaa")
	handle(tokenA, 1, false, lastA)
	require.Equal(t, [][]byte{append(append([]byte{}, partA...), lastA...)}, bodies)
}
