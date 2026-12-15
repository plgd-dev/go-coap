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
	require.ErrorIs(t, err, errBlock2TransferReplaced)
	require.Nil(t, element)
}
