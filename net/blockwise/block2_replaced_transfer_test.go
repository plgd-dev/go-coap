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

// TestBlock2ContinuationDoesNotReadReplacedTransfer walks the two steps that
// handleReceivedMessage takes for a Block2 continuation: it matches the
// transfer stored under the key of the request, and reads a block of it. In
// between, the matched transfer completes and another request of the same peer
// stores its own response under the same token and address, so the block must
// not come from that response.
func TestBlock2ContinuationDoesNotReadReplacedTransfer(t *testing.T) {
	cc := newTestClient()
	bw := New(cc, time.Hour, func(error) {}, nil)
	token := message.Token{0x01, 0x02, 0x03, 0x04}
	exchangeKey := tokenExchangeKey(token)

	store := func(content byte) *pool.Message {
		response := cc.AcquireMessage(t.Context())
		response.SetCode(codes.Content)
		response.SetToken(token)
		response.SetBody(bytes.NewReader(bytes.Repeat([]byte{content}, int(2*SZX1024.Size()))))
		_, loaded := bw.sendingMessagesCache.LoadOrStore(exchangeKey,
			cache.NewElement(newSendingMessage(response), time.Now().Add(time.Hour), nil))
		require.False(t, loaded)
		return response
	}

	first := store('A')
	defer cc.ReleaseMessage(first)

	request := cc.AcquireMessage(t.Context())
	defer cc.ReleaseMessage(request)
	request.SetCode(codes.GET)
	request.SetToken(token)
	block, err := EncodeBlockOption(SZX1024, 1, false)
	require.NoError(t, err)
	request.SetOptionUint32(message.Block2, block)
	identity := blockProtectionIdentityFor(request)

	found, code, exists := bw.findSendingTransfer(exchangeKey, identity, codes.GET)
	require.True(t, exists)

	bw.sendingMessagesCache.Delete(exchangeKey)
	second := store('B')
	defer cc.ReleaseMessage(second)

	writer := responsewriter.New(cc.AcquireMessage(t.Context()), cc)
	defer cc.ReleaseMessage(writer.Message())
	_, element, err := bw.continueSelectedSendingMessage(writer, request, SZX1024, 64*1024, code,
		selectedTransfer{exchangeKey: exchangeKey, identity: identity, method: codes.GET, found: found})
	require.ErrorIs(t, err, errBlock2TransferMissing)
	require.Nil(t, element)
}

// TestBlock2ContinuationRefusedForReplacedTransfer runs the continuation of a
// request whose transfer was replaced, between the match and the read, by the
// response to another request of the same peer with the same token. The
// continuation gets 4.08, the answer to a continuation whose transfer is gone:
// no block of the other representation, and the handler does not run again,
// which for a request with a body would repeat it without its body.
// The other transfer is kept.
func TestBlock2ContinuationRefusedForReplacedTransfer(t *testing.T) {
	for _, method := range []codes.Code{codes.GET, codes.POST} {
		t.Run(method.String(), func(t *testing.T) {
			cc := newTestClient()
			bw := New(cc, time.Minute, func(error) {}, nil)
			remote := &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 5683}
			token := message.Token{0x01}
			key := testKey(42)

			store := func(letter byte) *sendingMessage {
				msg := cc.AcquireMessage(t.Context())
				msg.SetCode(codes.Content)
				msg.SetToken(token)
				msg.SetBody(bytes.NewReader(bytes.Repeat([]byte{letter}, 3*testBlock1Size)))
				sending := newSendingMessage(msg)
				sending.requestCode = method
				sending.endpoint = remote.String()
				storeIndexedSendingMessage(bw, key, cache.NewElement(sending, time.Now().Add(time.Minute), nil))
				return sending
			}
			store('A')
			found, code, ok := bw.findSendingTransfer(key, blockProtectionIdentity{}, method)
			require.True(t, ok)

			// The matched transfer completes, and the response to another
			// request of the peer with the same token takes its key.
			bw.sendingMessagesCache.Delete(key)
			other := store('B')

			block2, err := EncodeBlockOption(SZX1024, 1, false)
			require.NoError(t, err)
			req := cc.AcquireMessage(t.Context())
			defer cc.ReleaseMessage(req)
			req.SetCode(method)
			req.SetToken(token)
			require.NoError(t, req.SetPath("/a"))
			req.SetOptionUint32(message.Block2, block2)
			resp := cc.AcquireMessage(t.Context())
			resp.SetToken(token)
			w := responsewriter.New(resp, cc)
			defer func() { cc.ReleaseMessage(w.Message()) }()
			ctx := newIncomingMessageContext(SZX1024, 64*1024, remote,
				incomingExchangeKeys{exchange: key, sendingExchange: key, ownSendingExchange: key, found: found},
				blockProtectionIdentity{}, func(*responsewriter.ResponseWriter[*testClient], *pool.Message) {
					t.Error("the handler ran for a continuation of a replaced transfer")
				}, nil)
			_, element, continued, _ := bw.continueSendingMessageOrRegenerate(w, req, snapshotReceivedMessage(req), ctx, code, method)
			require.False(t, continued)
			require.Nil(t, element)
			require.Equal(t, codes.RequestEntityIncomplete, w.Message().Code())
			require.False(t, w.Message().HasOption(message.Block2))
			body, err := w.Message().ReadBody()
			require.NoError(t, err)
			require.Empty(t, body)
			stored := bw.sendingMessagesCache.Load(key)
			require.NotNil(t, stored)
			require.Same(t, other, stored.Data())
		})
	}
}

// TestBlock2ContinuationKeepsNewerNotificationOfItsObservation checks that a
// continuation that matched a FETCH notification is still served from a newer
// notification of the same observation, which storeFetchNotification stores in
// its place so that the client never gets blocks of an older representation.
// Regenerating would rerun the FETCH handler with the continuation, which
// need not carry the payload of the registration. A notification of another
// observation stored under the key is not read: the continuation gets 4.08.
func TestBlock2ContinuationKeepsNewerNotificationOfItsObservation(t *testing.T) {
	token := message.Token{0x01}
	tests := []struct {
		name             string
		observationToken message.Token
		continued        bool
	}{
		{name: "sameObservation", observationToken: token, continued: true},
		{name: "otherObservation", observationToken: message.Token{0x02}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cc := newTestClient()
			bw := New(cc, time.Minute, func(error) {}, nil)
			remote := &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 5683}
			key := testKey(42)

			notification := func(letter byte, observationToken message.Token) {
				msg := cc.AcquireMessage(t.Context())
				msg.SetCode(codes.Content)
				msg.SetToken(token)
				msg.SetObserve(2)
				msg.SetBody(bytes.NewReader(fetchObserveRepresentation(letter)))
				sending := newSendingMessage(msg)
				sending.requestCode = codes.FETCH
				sending.endpoint = remote.String()
				sending.observation = true
				sending.observationToken = string(observationToken)
				storeIndexedSendingMessage(bw, key, cache.NewElement(sending, time.Now().Add(time.Minute), nil))
			}
			notification('A', token)
			found, code, ok := bw.findSendingTransfer(key, blockProtectionIdentity{}, codes.FETCH)
			require.True(t, ok)
			// A newer notification replaces the matched one.
			notification('X', tt.observationToken)

			block2, err := EncodeBlockOption(SZX1024, 1, false)
			require.NoError(t, err)
			req := cc.AcquireMessage(t.Context())
			defer cc.ReleaseMessage(req)
			req.SetCode(codes.FETCH)
			req.SetToken(token)
			req.SetOptionUint32(message.Block2, block2)
			resp := cc.AcquireMessage(t.Context())
			resp.SetToken(token)
			w := responsewriter.New(resp, cc)
			defer func() { cc.ReleaseMessage(w.Message()) }()
			ctx := newIncomingMessageContext(SZX1024, 64*1024, remote,
				incomingExchangeKeys{exchange: key, sendingExchange: key, ownSendingExchange: key, found: found},
				blockProtectionIdentity{}, func(*responsewriter.ResponseWriter[*testClient], *pool.Message) {
					t.Error("the handler ran for a continuation of a notification")
				}, nil)
			more, _, continued, _ := bw.continueSendingMessageOrRegenerate(w, req, snapshotReceivedMessage(req), ctx, code, codes.FETCH)
			require.Equal(t, tt.continued, continued)
			body, err := w.Message().ReadBody()
			require.NoError(t, err)
			if !tt.continued {
				require.Equal(t, codes.RequestEntityIncomplete, w.Message().Code())
				require.False(t, w.Message().HasOption(message.Block2))
				require.Empty(t, body)
				return
			}
			require.True(t, more)
			require.Equal(t, fetchObserveRepresentation('X')[testBlock1Size:2*testBlock1Size], body)
			size2, err := w.Message().GetOptionUint32(message.Size2)
			require.NoError(t, err)
			require.Equal(t, uint32(len(fetchObserveRepresentation('X'))), size2)
		})
	}
}
