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

func TestBlock1TransferIndexTracksIdentityOffsetAndExpiration(t *testing.T) {
	r := newBlock1Receiver(t, time.Minute)
	matchingRequest := r.cc.AcquireMessage(t.Context())
	defer r.cc.ReleaseMessage(matchingRequest)
	matchingRequest.SetCode(codes.PUT)
	matchingRequest.SetToken(r.token)
	matchingKey := requestMatchingKey(matchingRequest, r.remote)

	require.Equal(t, codes.Continue, r.send(0, true).code)
	unprotectedKey := r.exchangeKey()
	r.token = message.Token{2}
	require.Equal(t, codes.Continue, r.sendPayloadWithPathAndOSCORE(0, true, make([]byte, testBlock1Size), "", true).code)
	var protectedKey uint64
	r.bw.receivingMessagesCache.Range(func(key uint64, element *cache.Element[*messageGuard]) bool {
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

	oldPosition := block1Position{
		matchingKey: guard.matchingKey,
		received:    0,
		identity:    guard.identity,
	}
	guard.received.Store(testBlock1Size)

	_, matches := r.bw.block1Transfers.find(oldPosition)
	require.Zero(t, matches)
	key, matches := r.bw.block1Transfers.find(block1Position{
		matchingKey: guard.matchingKey,
		received:    testBlock1Size,
		identity:    guard.identity,
	})
	require.Equal(t, 1, matches)
	require.Equal(t, exchangeKey, key)
	_, matches = r.bw.block1Positions.find(block1PositionWithoutIdentity{
		matchingKey: guard.matchingKey,
		received:    0,
	})
	require.Zero(t, matches)
	key, matches = r.bw.block1Positions.find(block1PositionWithoutIdentity{
		matchingKey: guard.matchingKey,
		received:    testBlock1Size,
	})
	require.Equal(t, 1, matches)
	require.Equal(t, exchangeKey, key)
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
			r.cc.ReleaseMessage(request)

			first := r.get(token, nil, handler)
			require.Equal(t, codes.Content, first.code)
			key, matches := r.bw.block2Transfers.find(block2Position{matchingKey: matchingKey})
			require.Equal(t, 1, matches)
			require.Equal(t, token.Hash(), key)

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
