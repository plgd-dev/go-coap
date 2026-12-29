package blockwise

import (
	"bytes"
	"errors"
	"net"
	"testing"
	"time"

	"github.com/dsnet/golib/memfile"
	"github.com/plgd-dev/go-coap/v3/message"
	"github.com/plgd-dev/go-coap/v3/message/codes"
	"github.com/plgd-dev/go-coap/v3/message/pool"
	"github.com/plgd-dev/go-coap/v3/net/responsewriter"
	"github.com/plgd-dev/go-coap/v3/pkg/cache"
	"github.com/stretchr/testify/require"
)

func TestBlock2CompletionPreservesInitialToken(t *testing.T) {
	r := newBlock1Receiver(t, time.Minute)
	initialToken := message.Token{1}
	finalToken := message.Token{2}
	cached := r.cc.AcquireMessage(t.Context())
	defer r.cc.ReleaseMessage(cached)
	cached.SetToken(initialToken)
	cached.SetCode(codes.Content)
	payload := memfile.New(nil)
	_, err := payload.Write(bytes.Repeat([]byte{0}, testBlock1Size))
	require.NoError(t, err)
	cached.SetBody(payload)
	request := r.cc.AcquireMessage(t.Context())
	defer r.cc.ReleaseMessage(request)
	request.SetToken(finalToken)
	request.SetCode(codes.Content)
	request.SetBody(bytes.NewReader([]byte("last")))
	w := responsewriter.New(r.cc.AcquireMessage(t.Context()), r.cc)
	defer func() { r.cc.ReleaseMessage(w.Message()) }()
	calls := 0
	err = r.bw.appendReceivedBlock(w, request, newRequestGuard(cached, blockwiseKey{}, blockwiseKey{}, blockProtectionIdentity{}),
		func(_ *responsewriter.ResponseWriter[*testClient], msg *pool.Message) {
			calls++
			require.Equal(t, initialToken, msg.Token())
			body, readErr := msg.ReadBody()
			require.NoError(t, readErr)
			require.Equal(t, append(bytes.Repeat([]byte{0}, testBlock1Size), []byte("last")...), body)
		},
		receivedBlock{token: finalToken, blockType: message.Block2, sizeType: message.Size2}, nil,
		payload, testBlock1Size, testBlock1Size)
	require.NoError(t, err)
	require.Equal(t, 1, calls)
}

func TestBlock2CompletionUsesExchangeKeyWhenSendingKeyIsUnset(t *testing.T) {
	r := newBlock1Receiver(t, time.Minute)
	exchangeKey := blockwiseKey{0x12, 0x34}
	initialToken := message.Token{1}
	finalToken := message.Token{2}
	cached := r.cc.AcquireMessage(t.Context())
	defer r.cc.ReleaseMessage(cached)
	cached.SetToken(initialToken)
	cached.SetCode(codes.Content)
	payload := memfile.New(nil)
	_, err := payload.Write(bytes.Repeat([]byte{0}, testBlock1Size))
	require.NoError(t, err)
	cached.SetBody(payload)

	sent := r.cc.AcquireMessage(t.Context())
	defer r.cc.ReleaseMessage(sent)
	sent.SetCode(codes.Content)
	sending := newSendingMessage(sent)
	_, loaded := r.bw.sendingMessagesCache.LoadOrStore(exchangeKey,
		cache.NewElement(sending, time.Now().Add(time.Minute), nil))
	require.False(t, loaded)

	request := r.cc.AcquireMessage(t.Context())
	defer r.cc.ReleaseMessage(request)
	request.SetToken(finalToken)
	request.SetCode(codes.Content)
	request.SetBody(bytes.NewReader([]byte("last")))
	w := responsewriter.New(r.cc.AcquireMessage(t.Context()), r.cc)
	defer func() { r.cc.ReleaseMessage(w.Message()) }()
	err = r.bw.appendReceivedBlock(w, request, newRequestGuard(cached, blockwiseKey{}, blockwiseKey{}, blockProtectionIdentity{}),
		func(*responsewriter.ResponseWriter[*testClient], *pool.Message) {},
		receivedBlock{
			exchangeKey: exchangeKey, sending: r.bw.sendingMessagesCache.Load(exchangeKey), token: finalToken,
			blockType: message.Block2, sizeType: message.Size2,
		}, nil, payload, testBlock1Size, testBlock1Size)
	require.NoError(t, err)
	require.Nil(t, r.bw.sendingMessagesCache.Load(exchangeKey),
		"completion must fall back to exchangeKey when a legacy caller omits sendingKey")
}

// A tokenless request shares its exchange key with every other tokenless
// request to the same peer. Once Do returns, the partial Block2 response
// it received must be dropped: otherwise the next tokenless request, even
// for another resource, resumes it and gets the first resource's block 0
// in front of its own blocks.
func TestTokenlessBlock2DoesNotResumeAnotherResource(t *testing.T) {
	cc := newTestClient()
	remote := &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 5683}
	bw := New(cc, time.Minute, func(err error) { t.Log(err) }, nil)
	var delivered [][]byte
	receive := func(num int64, more bool, body []byte) {
		resp := cc.AcquireMessage(t.Context())
		defer cc.ReleaseMessage(resp)
		resp.SetCode(codes.Content)
		block, err := EncodeBlockOption(SZX16, num, more)
		require.NoError(t, err)
		resp.SetOptionUint32(message.Block2, block)
		resp.SetBody(bytes.NewReader(body))
		w := responsewriter.New(cc.AcquireMessage(t.Context()), cc)
		defer func() { cc.ReleaseMessage(w.Message()) }()
		bw.Handle(w, resp, SZX16, 1024, remote, func(_ *responsewriter.ResponseWriter[*testClient], r *pool.Message) {
			got, err := r.ReadBody()
			require.NoError(t, err)
			delivered = append(delivered, got)
		})
	}
	get := func(path string, exchange func()) {
		req := cc.AcquireMessage(t.Context())
		defer cc.ReleaseMessage(req)
		req.SetCode(codes.GET)
		require.NoError(t, req.SetPath(path))
		_, err := bw.Do(req, SZX16, 1024, remote, func(*pool.Message) (*pool.Message, error) {
			exchange()
			return nil, errAbandoned
		})
		require.ErrorIs(t, err, errAbandoned)
	}
	a := bytes.Repeat([]byte{'A'}, 16)
	b := append(bytes.Repeat([]byte{'B'}, 16), bytes.Repeat([]byte{'b'}, 16)...)

	// The request for /a ends after block 0 of its response.
	get("/a", func() { receive(0, true, a) })
	require.Empty(t, delivered)
	require.Zero(t, bw.receivingMessagesCache.Length(), "Do must drop the partial Block2 response")
	get("/b", func() {
		receive(0, true, b[:16])
		receive(1, false, b[16:])
	})
	require.Equal(t, [][]byte{b}, delivered)
}

var errAbandoned = errors.New("request abandoned")
