package blockwise

import (
	"bytes"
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

func (b *block1Receiver) getWithRequestInfo(
	token message.Token,
	block2 *uint32,
	info *oscore.RequestInfo,
	h func(*responsewriter.ResponseWriter[*testClient], *pool.Message),
) block1Block2Exchange {
	req := b.cc.AcquireMessage(b.t.Context())
	defer b.cc.ReleaseMessage(req)
	req.SetCode(codes.GET)
	req.SetToken(token)
	req.SetType(message.Confirmable)
	require.NoError(b.t, req.SetPath("/big"))
	if info != nil {
		req.SetContext(oscore.ContextWithRequestInfo(req.Context(), *info))
	}
	if block2 != nil {
		req.SetOptionUint32(message.Block2, *block2)
	}
	respMsg := b.cc.AcquireMessage(b.t.Context())
	respMsg.SetToken(token)
	w := responsewriter.New(respMsg, b.cc)
	defer func() { b.cc.ReleaseMessage(w.Message()) }()
	b.bw.Handle(w, req, SZX1024, 64*1024, b.remote, h)

	resp := block1Block2Exchange{code: w.Message().Code(), token: w.Message().Token()}
	if v, err := w.Message().GetOptionUint32(message.Block2); err == nil {
		resp.block2 = &v
	}
	if w.Message().Body() != nil {
		body, err := w.Message().ReadBody()
		require.NoError(b.t, err)
		resp.payload = body
	}
	return resp
}

// TestBlock2ContinuationKeepsOSCOREIdentity checks that a stored Block2 response
// is only continued by requests authenticated under the same OSCORE identity,
// like the Block1 transfers guarded by ErrBlock1TransferIdentityMismatch.
func TestBlock2ContinuationKeepsOSCOREIdentity(t *testing.T) {
	clientA := oscore.RequestInfo{Protected: true, RecipientID: []byte("client-a")}
	clientB := oscore.RequestInfo{Protected: true, RecipientID: []byte("client-b")}

	encode := func(num int64) *uint32 {
		value, err := EncodeBlockOption(SZX1024, num, false)
		require.NoError(t, err)
		return &value
	}
	const size = 2 * testBlock1Size

	for _, tt := range []struct {
		name      string
		info      *oscore.RequestInfo
		token     message.Token
		continues bool
	}{
		{name: "same identity same token", info: &clientA, token: message.Token{0x01}, continues: true},
		{name: "same identity new token", info: &clientA, token: message.Token{0x02}, continues: true},
		{name: "other identity same token", info: &clientB, token: message.Token{0x01}},
		{name: "other identity new token", info: &clientB, token: message.Token{0x02}},
		{name: "plaintext same token", token: message.Token{0x01}},
		{name: "plaintext new token", token: message.Token{0x02}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			r := newBlock1Receiver(t, time.Minute)
			var served []oscore.RequestInfo
			h := func(w *responsewriter.ResponseWriter[*testClient], req *pool.Message) {
				info, _ := oscore.RequestInfoFromContext(req.Context())
				served = append(served, info)
				body := bytes.Repeat([]byte{byte(len(served))}, size)
				require.NoError(t, w.SetResponse(codes.Content, message.TextPlain, bytes.NewReader(body)))
			}

			first := r.getWithRequestInfo(message.Token{0x01}, nil, &clientA, h)
			require.Equal(t, codes.Content, first.code)
			require.Equal(t, bytes.Repeat([]byte{1}, testBlock1Size), first.payload)
			require.Len(t, served, 1)

			second := r.getWithRequestInfo(tt.token, encode(1), tt.info, h)
			if tt.continues {
				require.Equal(t, codes.Content, second.code)
				require.Equal(t, bytes.Repeat([]byte{1}, testBlock1Size), second.payload)
				require.Len(t, served, 1)
				return
			}
			require.Len(t, served, 2, "continuation read the stored response of another identity")
			require.Equal(t, tt.info != nil, served[1].Protected)
			// The mismatched request gets the block of a representation
			// generated for it (RFC 7959 section 2.4), not an error and not a
			// block of the stored body.
			require.Equal(t, codes.Content, second.code)
			require.Equal(t, bytes.Repeat([]byte{2}, testBlock1Size), second.payload)
			require.NotEqual(t, bytes.Repeat([]byte{1}, testBlock1Size), second.payload)

			// The transfer of the original identity survives untouched.
			resumed := r.getWithRequestInfo(message.Token{0x01}, encode(1), &clientA, h)
			require.Equal(t, codes.Content, resumed.code)
			require.Equal(t, bytes.Repeat([]byte{1}, testBlock1Size), resumed.payload)
			require.Len(t, served, 2)
		})
	}
}

// TestBlock2IdentityReadBeforeHandlerOwnsRequest checks that the protection
// identity stored with a transfer is read from the request before the handler
// runs. A handler may release and reuse the request it was given, so anything
// read from it afterwards can belong to an unrelated message.
func TestBlock2IdentityReadBeforeHandlerOwnsRequest(t *testing.T) {
	clientA := oscore.RequestInfo{Protected: true, RecipientID: []byte("client-a")}
	clientB := oscore.RequestInfo{Protected: true, RecipientID: []byte("client-b")}

	block1, err := EncodeBlockOption(SZX1024, 1, false)
	require.NoError(t, err)
	const size = 2 * testBlock1Size

	r := newBlock1Receiver(t, time.Minute)
	calls := 0
	h := func(w *responsewriter.ResponseWriter[*testClient], req *pool.Message) {
		calls++
		body := bytes.Repeat([]byte{byte(calls)}, size)
		require.NoError(t, w.SetResponse(codes.Content, message.TextPlain, bytes.NewReader(body)))
		// The handler takes over the request: a reused message can carry the
		// identity of another exchange by the time the match is built.
		req.SetContext(oscore.ContextWithRequestInfo(req.Context(), clientB))
	}

	first := r.getWithRequestInfo(message.Token{0x01}, nil, &clientA, h)
	require.Equal(t, codes.Content, first.code)
	require.Equal(t, bytes.Repeat([]byte{1}, testBlock1Size), first.payload)
	require.Equal(t, 1, calls)

	// client-a sent the request, so client-a may resume it.
	second := r.getWithRequestInfo(message.Token{0x01}, &block1, &clientA, h)
	require.Equal(t, codes.Content, second.code)
	require.Equal(t, bytes.Repeat([]byte{1}, testBlock1Size), second.payload)
	require.Equal(t, 1, calls, "transfer was stored under the identity of the reused request")
}

// TestBlock2ContinuationRechecksIdentityAfterReload models the window between
// the identity check in Handle and the cache load in continueSendingMessage.
// The exchange key carries no identity, so a transfer of another identity can
// take that key in between; the body must only be read from an entry whose
// identity still matches.
func TestBlock2ContinuationRechecksIdentityAfterReload(t *testing.T) {
	clientA := oscore.RequestInfo{Protected: true, RecipientID: []byte("client-a")}
	clientB := oscore.RequestInfo{Protected: true, RecipientID: []byte("client-b")}

	for _, tt := range []struct {
		name string
		info *oscore.RequestInfo
	}{
		{name: "other identity", info: &clientB},
		{name: "plaintext", info: nil},
	} {
		t.Run(tt.name, func(t *testing.T) {
			cli := newTestClient()
			b := New(cli, time.Hour, func(error) {}, nil)
			token := message.Token{0x01}
			secret := bytes.Repeat([]byte{0xAA}, 2*testBlock1Size)

			// The entry client-a stored after its request was authenticated.
			stored := cli.AcquireMessage(t.Context())
			defer cli.ReleaseMessage(stored)
			stored.SetCode(codes.Content)
			stored.SetToken(token)
			stored.SetBody(bytes.NewReader(secret))
			sending := newSendingMessage(stored)
			sending.identity = blockProtectionIdentityFor(requestWithInfo(t, cli, token, &clientA))
			b.sendingMessagesCache.LoadOrStore(token.Hash(), cache.NewElement(sending, time.Now().Add(time.Hour), nil))

			block, err := EncodeBlockOption(SZX1024, 1, false)
			require.NoError(t, err)
			r := requestWithInfo(t, cli, token, tt.info)
			defer cli.ReleaseMessage(r)
			r.SetOptionUint32(message.Block2, block)

			w := responsewriter.New(cli.AcquireMessage(t.Context()), cli)
			defer func() { cli.ReleaseMessage(w.Message()) }()
			_, _, err = b.continueSendingMessage(w, r, SZX1024, 64*1024, codes.Content,
				token.Hash(), blockProtectionIdentityFor(r))
			require.ErrorIs(t, err, ErrBlock2TransferIdentityMismatch)
			require.Nil(t, w.Message().Body(), "continuation read the body of another identity")
		})
	}
}

func requestWithInfo(t *testing.T, cli *testClient, token message.Token, info *oscore.RequestInfo) *pool.Message {
	t.Helper()
	r := cli.AcquireMessage(t.Context())
	r.SetCode(codes.GET)
	r.SetToken(token)
	if info != nil {
		r.SetContext(oscore.ContextWithRequestInfo(r.Context(), *info))
	}
	return r
}
