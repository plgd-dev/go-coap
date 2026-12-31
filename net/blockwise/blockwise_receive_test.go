package blockwise

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/plgd-dev/go-coap/v3/internal/testutil"
	"github.com/plgd-dev/go-coap/v3/message"
	"github.com/plgd-dev/go-coap/v3/message/codes"
	"github.com/plgd-dev/go-coap/v3/message/pool"
	coapNet "github.com/plgd-dev/go-coap/v3/net"
	"github.com/plgd-dev/go-coap/v3/net/observation"
	"github.com/plgd-dev/go-coap/v3/net/oscore"
	"github.com/plgd-dev/go-coap/v3/net/responsewriter"
	"github.com/plgd-dev/go-coap/v3/pkg/cache"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const testBlock1Size = 1024

type block1Receiver struct {
	t          *testing.T
	cc         *testClient
	bw         *BlockWise[*testClient]
	token      message.Token
	requestTag []byte
	remote     net.Addr
	delivered  [][]byte
	// deliveredTagged records whether a delivered request had a Request-Tag.
	deliveredTagged []bool
	protected       []bool
	identities      []oscore.RequestInfo
	contexts        []context.Context
	controlMessages []*coapNet.ControlMessage
	messageIDs      []int32
	sequences       []uint64
	// onRequest, when set, is called with every request delivered to the handler.
	onRequest func(*pool.Message)
}

func newBlock1Receiver(t *testing.T, expiration time.Duration) *block1Receiver {
	cc := newTestClient()
	return &block1Receiver{
		t:      t,
		cc:     cc,
		bw:     New(cc, expiration, func(error) {}, nil),
		token:  message.Token{0x01},
		remote: &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 5683},
	}
}

func (b *block1Receiver) exchangeKey() blockwiseKey {
	return b.exchangeKeyWithPath("")
}

func (b *block1Receiver) exchangeKeyWithPath(path string) blockwiseKey {
	req := b.cc.AcquireMessage(b.t.Context())
	defer b.cc.ReleaseMessage(req)
	req.SetCode(codes.PUT)
	req.SetToken(b.token)
	b.setRequestTag(req)
	if path != "" {
		require.NoError(b.t, req.SetPath(path))
	}
	req.SetOptionUint32(message.Block1, 0)
	key, err := getMessageExchangeKey(req, b.remote)
	require.NoError(b.t, err)
	return key
}

type block1Response struct {
	code   codes.Code
	size1  uint32
	block1 *uint32
	maxAge *uint32
}

func (b *block1Receiver) send(num int64, more bool, size1 ...uint32) block1Response {
	return b.sendPayload(num, more, bytes.Repeat([]byte{byte(num)}, testBlock1Size), size1...)
}

func (b *block1Receiver) sendPayload(num int64, more bool, payload []byte, size1 ...uint32) block1Response {
	return b.sendPayloadWithPath(num, more, payload, "", size1...)
}

func (b *block1Receiver) sendPayloadWithPath(num int64, more bool, payload []byte, path string, size1 ...uint32) block1Response {
	return b.sendPayloadWithPathAndOSCORE(num, more, payload, path, false, size1...)
}

func (b *block1Receiver) sendPayloadWithPathAndOSCORE(num int64, more bool, payload []byte, path string, protected bool, size1 ...uint32) block1Response {
	return b.sendPayloadWithMetadata(b.t.Context(), block1Request{
		num: num, more: more, payload: payload, path: path, protected: protected, size1: size1,
	}, nil)
}

// block1Request describes a single Block1 request sent by sendPayloadWithMetadata.
type block1Request struct {
	num       int64
	more      bool
	payload   []byte
	path      string
	protected bool
	size1     []uint32
	messageID int32
	sequence  uint64
	// bert sends the block with SZX 7 (RFC 8323 section 6) and lets the
	// receiver accept it.
	bert bool
}

func (b *block1Receiver) sendPayloadWithMetadata(
	ctx context.Context,
	blockReq block1Request,
	controlMessage *coapNet.ControlMessage,
) block1Response {
	resp, err := b.trySendPayloadWithMetadata(ctx, blockReq, controlMessage)
	require.NoError(b.t, err)
	return resp
}

// trySendPayloadWithMetadata is sendPayloadWithMetadata for a goroutine other
// than the test's: it reports failures instead of stopping the test.
func (b *block1Receiver) trySendPayloadWithMetadata(
	ctx context.Context,
	blockReq block1Request,
	controlMessage *coapNet.ControlMessage,
) (block1Response, error) {
	req := b.cc.AcquireMessage(ctx)
	defer b.cc.ReleaseMessage(req)
	req.SetCode(codes.PUT)
	req.SetToken(b.token)
	b.setRequestTag(req)
	req.SetType(message.Confirmable)
	req.SetControlMessage(controlMessage)
	if blockReq.messageID != 0 {
		req.SetMessageID(blockReq.messageID)
	}
	req.SetSequence(blockReq.sequence)
	if blockReq.protected {
		req.SetOptionBytes(message.OSCORE, []byte{0})
	}
	if blockReq.path != "" {
		if err := req.SetPath(blockReq.path); err != nil {
			return block1Response{}, err
		}
	}
	szx := SZX1024
	if blockReq.bert {
		szx = SZXBERT
	}
	block, err := EncodeBlockOption(szx, blockReq.num, blockReq.more)
	if err != nil {
		return block1Response{}, err
	}
	req.SetOptionUint32(message.Block1, block)
	for _, v := range blockReq.size1 {
		req.SetOptionUint32(message.Size1, v)
	}
	req.SetBody(bytes.NewReader(blockReq.payload))

	w := responsewriter.New(b.cc.AcquireMessage(b.t.Context()), b.cc)
	defer func() { b.cc.ReleaseMessage(w.Message()) }()
	var handlerErr error
	b.bw.Handle(w, req, szx, 64*1024, b.remote, func(w *responsewriter.ResponseWriter[*testClient], r *pool.Message) {
		body, errR := r.ReadBody()
		if errR != nil {
			handlerErr = errR
			return
		}
		b.delivered = append(b.delivered, body)
		b.deliveredTagged = append(b.deliveredTagged, r.HasOption(message.RequestTag))
		b.contexts = append(b.contexts, r.Context())
		b.controlMessages = append(b.controlMessages, r.ControlMessage())
		b.messageIDs = append(b.messageIDs, r.MessageID())
		b.sequences = append(b.sequences, r.Sequence())
		if b.onRequest != nil {
			b.onRequest(r)
		}
		handlerErr = w.SetResponse(codes.Changed, message.TextPlain, nil)
	})
	if handlerErr != nil {
		return block1Response{}, handlerErr
	}
	respSize1, _ := w.Message().GetOptionUint32(message.Size1)
	resp := block1Response{code: w.Message().Code(), size1: respSize1}
	if v, err := w.Message().GetOptionUint32(message.Block1); err == nil {
		resp.block1 = &v
	}
	if v, err := w.Message().GetOptionUint32(message.MaxAge); err == nil {
		resp.maxAge = &v
	}
	return resp, nil
}

// sendBlocks sends blocks 0..n-1, all with the M bit set.
func (b *block1Receiver) sendBlocks(n int64) {
	for num := range n {
		require.Equal(b.t, codes.Continue, b.send(num, true).code, "block %v", num)
	}
}

func TestBlockWiseReceiveExpiredTransfer(t *testing.T) {
	tests := []struct {
		name string
		more bool
	}{
		{name: "intermediate block", more: true},
		{name: "last block", more: false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			r := newBlock1Receiver(t, time.Minute)
			r.sendBlocks(3)
			r.bw.CheckExpirations(time.Now().Add(2 * time.Minute))

			// The transfer state is gone, so the block must not be
			// acknowledged with 2.31 nor forwarded as a complete body.
			require.Equal(t, codes.RequestEntityIncomplete, r.send(3, tt.more).code)
			require.Empty(t, r.delivered)

			// The transfer can be restarted from block 0.
			r.sendBlocks(2)
			require.Equal(t, codes.Changed, r.send(2, false).code)
			require.Len(t, r.delivered, 1)
			require.Len(t, r.delivered[0], 3*testBlock1Size)
		})
	}
}

func TestBlockWiseReceiveBlock1ExpirationIgnoresPairedRequestDeadline(t *testing.T) {
	cc := newTestClient()
	token := message.Token{0x42}
	discoverDeadline := time.Now().Add(time.Hour)
	discoverCtx, cancel := context.WithDeadline(t.Context(), discoverDeadline)
	defer cancel()
	discoverRequest := cc.AcquireMessage(discoverCtx)
	defer cc.ReleaseMessage(discoverRequest)
	discoverRequest.SetCode(codes.GET)
	discoverRequest.SetToken(token)

	var lookups atomic.Int32
	bw := New(cc, time.Minute, func(err error) { t.Error(err) }, func(gotToken message.Token) (*pool.Message, bool) {
		lookups.Add(1)
		if !bytes.Equal(gotToken, token) {
			return nil, false
		}
		request := cc.AcquireMessage(discoverCtx)
		require.NoError(t, discoverRequest.Clone(request))
		return request, true
	})
	remote := &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 5683}
	request := cc.AcquireMessage(t.Context())
	defer cc.ReleaseMessage(request)
	request.SetCode(codes.PUT)
	request.SetToken(token)
	require.NoError(t, request.SetPath("/resource"))
	block, err := EncodeBlockOption(SZX1024, 0, true)
	require.NoError(t, err)
	request.SetOptionUint32(message.Block1, block)
	request.SetBody(bytes.NewReader(make([]byte, testBlock1Size)))

	writer := responsewriter.New(cc.AcquireMessage(t.Context()), cc)
	defer cc.ReleaseMessage(writer.Message())
	bw.Handle(writer, request, SZX1024, 64*1024, remote, func(*responsewriter.ResponseWriter[*testClient], *pool.Message) {
		t.Fatal("incomplete Block1 request must not be delivered")
	})
	require.Equal(t, codes.Continue, writer.Message().Code())

	exchangeKey, err := getMessageExchangeKey(request, remote)
	require.NoError(t, err)
	entry := bw.receivingMessagesCache.Load(exchangeKey)
	require.NotNil(t, entry)
	require.True(t, entry.ValidUntil.Load().Before(discoverDeadline),
		"an unrelated Discover request deadline must not extend Block1 transfer lifetime")
	require.WithinDuration(t, time.Now().Add(time.Minute), entry.ValidUntil.Load(), time.Second)
	require.Zero(t, lookups.Load(), "a Block1 block of the peer must not be paired with a request of ours")
}

func TestBlockWiseGetValidUntilBlock1IgnoresPairedRequestDeadline(t *testing.T) {
	const expiration = time.Minute
	for _, test := range []struct {
		name      string
		blockType message.OptionID
		deadline  time.Duration
		wantOwn   bool
	}{
		{name: "Block1 later deadline", blockType: message.Block1, deadline: time.Hour},
		{name: "Block1 earlier deadline", blockType: message.Block1, deadline: time.Second},
		{name: "Block2 keeps request deadline", blockType: message.Block2, deadline: time.Hour, wantOwn: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			cc := newTestClient()
			bw := New(cc, expiration, func(error) {}, nil)
			deadline := time.Now().Add(test.deadline)
			ctx, cancel := context.WithDeadline(t.Context(), deadline)
			defer cancel()
			sentRequest := cc.AcquireMessage(ctx)
			defer cc.ReleaseMessage(sentRequest)
			sentRequest.SetCode(codes.GET)
			sentRequest.SetToken(message.Token{0x42})

			// The retry of a block that waited for an ended transfer computes
			// the lifetime again with getValidUntil, so it is checked directly.
			got := bw.getValidUntil(receivedBlock{
				exchangeKey: tokenExchangeKey(sentRequest.Token()), blockType: test.blockType,
			}, sentRequest)
			if test.wantOwn {
				require.Equal(t, deadline, got)
				return
			}
			require.WithinDuration(t, time.Now().Add(expiration), got, time.Second)
		})
	}
}

func TestBlockWiseReceiveBlock1RejectsMixedProtection(t *testing.T) {
	for _, test := range []struct {
		name           string
		firstProtected bool
	}{
		{name: "plaintext then protected", firstProtected: false},
		{name: "protected then plaintext", firstProtected: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			r := newBlock1Receiver(t, time.Minute)
			errorsCh := make(chan error, 1)
			r.bw = New(r.cc, time.Minute, func(err error) { errorsCh <- err }, nil)

			require.Equal(t, codes.Continue, r.sendPostUnprotectedBlock(0, true, test.firstProtected).code)
			resp := r.sendPostUnprotectedBlock(1, false, !test.firstProtected)
			require.Equal(t, codes.RequestEntityIncomplete, resp.code)
			require.Empty(t, r.delivered, "mixed-protection transfer reached the handler")

			select {
			case err := <-errorsCh:
				require.ErrorIs(t, err, ErrRequestEntityIncomplete)
			case <-time.After(time.Second):
				require.FailNow(t, "mixed-protection transfer was not reported")
			}
			require.Equal(t, codes.Changed, r.sendPostUnprotectedBlock(1, false, test.firstProtected).code,
				"rejected mixed block must not discard the original transfer")
			require.Len(t, r.delivered, 1)
		})
	}
}

func TestBlockWiseReceiveBlock1PreservesProtectionMode(t *testing.T) {
	r := newBlock1Receiver(t, time.Minute)
	require.Equal(t, codes.Continue, r.sendPostUnprotectedBlock(0, true, true).code)
	require.Equal(t, codes.Changed, r.sendPostUnprotectedBlock(1, false, true).code)
	require.Equal(t, []bool{true}, r.protected)
}

func TestBlockWiseReceiveBlock1RejectsDifferentOSCOREIdentity(t *testing.T) {
	tests := []struct {
		name  string
		first oscore.RequestInfo
		next  oscore.RequestInfo
	}{
		{
			name:  "recipient ID differs",
			first: oscore.RequestInfo{Protected: true, RecipientID: []byte("client-a")},
			next:  oscore.RequestInfo{Protected: true, RecipientID: []byte("client-b")},
		},
		{
			name:  "ID Context differs",
			first: oscore.RequestInfo{Protected: true, RecipientID: []byte("client"), IDContext: []byte("context-a"), IDContextSet: true},
			next:  oscore.RequestInfo{Protected: true, RecipientID: []byte("client"), IDContext: []byte("context-b"), IDContextSet: true},
		},
		{
			name:  "absent and present empty ID Context differ",
			first: oscore.RequestInfo{Protected: true, RecipientID: []byte("client")},
			next:  oscore.RequestInfo{Protected: true, RecipientID: []byte("client"), IDContextSet: true},
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			r := newBlock1Receiver(t, time.Minute)
			token := message.Token{0x21}
			require.Equal(t, codes.Continue, r.sendPostBlockWithIdentity(0, true, token, test.first).code)
			require.Equal(t, codes.RequestEntityIncomplete, r.sendPostBlockWithIdentity(1, false, token, test.next).code)
			require.Empty(t, r.delivered, "request assembled from different OSCORE identities reached the handler")
			require.Equal(t, codes.Changed, r.sendPostBlockWithIdentity(1, false, token, test.first).code,
				"rejected foreign block must not discard the original transfer")
			require.Len(t, r.delivered, 1)
		})
	}
}

func TestBlockProtectionIdentityUsesOuterOSCOREOption(t *testing.T) {
	tests := []struct {
		name   string
		first  oscore.OptionValue
		second oscore.OptionValue
	}{
		{
			name: "sender ID differs",
			first: oscore.OptionValue{
				PartialIV: []byte{1}, SenderID: []byte("clientA"), SenderIDSet: true,
			},
			second: oscore.OptionValue{
				PartialIV: []byte{1}, SenderID: []byte("clientB"), SenderIDSet: true,
			},
		},
		{
			name: "ID Context differs",
			first: oscore.OptionValue{
				PartialIV: []byte{1}, IDContext: []byte("context-a"), IDContextSet: true,
				SenderID: []byte("client"), SenderIDSet: true,
			},
			second: oscore.OptionValue{
				PartialIV: []byte{1}, IDContext: []byte("context-b"), IDContextSet: true,
				SenderID: []byte("client"), SenderIDSet: true,
			},
		},
		{
			name: "absent and present empty ID Context differ",
			first: oscore.OptionValue{
				PartialIV: []byte{1}, SenderID: []byte("client"), SenderIDSet: true,
			},
			second: oscore.OptionValue{
				PartialIV: []byte{1}, IDContextSet: true,
				SenderID: []byte("client"), SenderIDSet: true,
			},
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			firstValue, err := test.first.MarshalBinary()
			require.NoError(t, err)
			secondValue, err := test.second.MarshalBinary()
			require.NoError(t, err)

			first := pool.NewMessage(t.Context())
			first.SetOptionBytes(message.OSCORE, firstValue)
			second := pool.NewMessage(t.Context())
			second.SetOptionBytes(message.OSCORE, secondValue)

			firstIdentity := blockProtectionIdentityFor(first)
			secondIdentity := blockProtectionIdentityFor(second)
			require.True(t, firstIdentity.protected)
			require.True(t, firstIdentity.identityKnown)
			require.True(t, secondIdentity.protected)
			require.True(t, secondIdentity.identityKnown)
			require.NotEqual(t, firstIdentity, secondIdentity,
				"distinct outer OSCORE identities must not collapse to protected=true")
		})
	}
}

func TestBlockWiseReceiveOverlappingOuterOSCORETransfers(t *testing.T) {
	r := newBlock1Receiver(t, time.Minute)
	token := message.Token{0x61}
	makeOption := func(senderID string) []byte {
		value, err := (oscore.OptionValue{
			PartialIV: []byte{1}, SenderID: []byte(senderID), SenderIDSet: true,
		}).MarshalBinary()
		require.NoError(t, err)
		return value
	}
	firstIdentity := makeOption("clientA")
	secondIdentity := makeOption("clientB")

	require.Equal(t, codes.Continue,
		r.sendPostBlockWithOSCOREOption(0, true, token, firstIdentity, 0xa0).code)
	require.Equal(t, codes.Continue,
		r.sendPostBlockWithOSCOREOption(0, true, token, secondIdentity, 0xb0).code)
	require.Equal(t, codes.Changed,
		r.sendPostBlockWithOSCOREOption(1, false, token, firstIdentity, 0xa1).code)
	require.Equal(t, codes.Changed,
		r.sendPostBlockWithOSCOREOption(1, false, token, secondIdentity, 0xb1).code)

	require.Len(t, r.delivered, 2)
	require.Len(t, r.delivered[0], 2*testBlock1Size)
	require.Len(t, r.delivered[1], 2*testBlock1Size)
	require.Equal(t, bytes.Repeat([]byte{0xa0}, testBlock1Size),
		r.delivered[0][:testBlock1Size])
	require.Equal(t, bytes.Repeat([]byte{0xa1}, testBlock1Size),
		r.delivered[0][testBlock1Size:])
	require.Equal(t, bytes.Repeat([]byte{0xb0}, testBlock1Size),
		r.delivered[1][:testBlock1Size])
	require.Equal(t, bytes.Repeat([]byte{0xb1}, testBlock1Size),
		r.delivered[1][testBlock1Size:])
}

func TestBlockWiseReceiveOuterOSCOREFragmentsIgnorePartialIV(t *testing.T) {
	makeOption := func(senderID string, partialIV byte, idContext []byte, idContextSet bool) []byte {
		value, err := (oscore.OptionValue{
			PartialIV: partialIVBytes(partialIV), SenderID: []byte(senderID), SenderIDSet: true,
			IDContext: idContext, IDContextSet: idContextSet,
		}).MarshalBinary()
		require.NoError(t, err)
		return value
	}

	tests := []struct {
		name          string
		firstOption   []byte
		nextOption    []byte
		firstToken    message.Token
		nextToken     message.Token
		wantDelivered bool
	}{
		{
			name:          "same identity different Partial IV",
			firstOption:   makeOption("client", 1, []byte("context"), true),
			nextOption:    makeOption("client", 2, []byte("context"), true),
			firstToken:    message.Token{0x71},
			nextToken:     message.Token{0x72},
			wantDelivered: true,
		},
		{
			name:        "different Recipient ID",
			firstOption: makeOption("clientA", 1, []byte("context"), true),
			nextOption:  makeOption("clientB", 2, []byte("context"), true),
			firstToken:  message.Token{0x73},
			nextToken:   message.Token{0x74},
		},
		{
			name:        "different ID Context",
			firstOption: makeOption("client", 1, []byte("context-a"), true),
			nextOption:  makeOption("client", 2, []byte("context-b"), true),
			firstToken:  message.Token{0x75},
			nextToken:   message.Token{0x76},
		},
		{
			name:        "absent versus empty ID Context",
			firstOption: makeOption("client", 1, nil, false),
			nextOption:  makeOption("client", 2, nil, true),
			firstToken:  message.Token{0x77},
			nextToken:   message.Token{0x78},
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			r := newBlock1Receiver(t, time.Minute)
			r.requestTag = []byte("oscore1")
			require.Equal(t, codes.Continue,
				r.sendPostBlockWithOSCOREOption(0, true, test.firstToken, test.firstOption, 0xa0).code)
			if test.wantDelivered {
				require.Equal(t, codes.Changed,
					r.sendPostBlockWithOSCOREOption(1, false, test.nextToken, test.nextOption, 0xa1).code)
				require.Len(t, r.delivered, 1)
				require.Equal(t, append(
					bytes.Repeat([]byte{0xa0}, testBlock1Size),
					bytes.Repeat([]byte{0xa1}, testBlock1Size)...,
				), r.delivered[0])
				return
			}
			require.Equal(t, codes.RequestEntityIncomplete,
				r.sendPostBlockWithOSCOREOption(1, false, test.nextToken, test.nextOption, 0xb1).code)
			require.Empty(t, r.delivered)

			require.Equal(t, codes.Changed,
				r.sendPostBlockWithOSCOREOption(1, false, test.firstToken, test.firstOption, 0xa1).code)
			require.Len(t, r.delivered, 1)
		})
	}
}

func partialIVBytes(value byte) []byte {
	return []byte{value}
}

func TestBlockWiseReceiveOversizedForeignBlockPreservesTransfer(t *testing.T) {
	const limit = 2 * testBlock1Size
	r := newBlock1Receiver(t, time.Minute)
	r.bw.SetMaxReassembledPayloadSize(limit)
	firstIdentity := oscore.RequestInfo{Protected: true, RecipientID: []byte("client-a")}
	otherIdentity := oscore.RequestInfo{Protected: true, RecipientID: []byte("client-b")}
	token := message.Token{0x51}

	require.Equal(t, codes.Continue, r.sendPostBlockWithIdentity(0, true, token, firstIdentity).code)
	require.Equal(t, codes.RequestEntityTooLarge,
		r.sendPostBlockWithIdentity(1, true, token, otherIdentity, limit*2).code)
	require.Empty(t, r.delivered, "foreign block reached the handler")

	require.Equal(t, codes.Changed, r.sendPostBlockWithIdentity(1, false, token, firstIdentity).code,
		"oversized foreign block must not discard the original transfer")
	require.Len(t, r.delivered, 1)
	require.Equal(t, []byte("client-a"), r.identities[0].RecipientID)
}

// TestBlockWiseReceiveBlock1IgnoresTransferOfOtherIdentity checks that a block
// is answered the same way whether or not another identity has a transfer of a
// request with the same method and options, and that the transfer goes on.
func TestBlockWiseReceiveBlock1IgnoresTransferOfOtherIdentity(t *testing.T) {
	const limit = 4 * testBlock1Size
	owner := oscore.RequestInfo{Protected: true, RecipientID: []byte("clientA")}
	other := oscore.RequestInfo{Protected: true, RecipientID: []byte("clientB")}
	claimed, err := (oscore.OptionValue{
		PartialIV: partialIVBytes(1), SenderID: owner.RecipientID, SenderIDSet: true,
	}).MarshalBinary()
	require.NoError(t, err)

	senders := map[string]func(r *block1Receiver, num int64, token message.Token) codes.Code{
		"unprotected block": func(r *block1Receiver, num int64, token message.Token) codes.Code {
			return r.sendPostBlockWithIdentity(num, true, token, oscore.RequestInfo{}).code
		},
		"too large unprotected block": func(r *block1Receiver, num int64, token message.Token) codes.Code {
			return r.sendPostBlockWithIdentity(num, true, token, oscore.RequestInfo{}, 2*limit).code
		},
		"block of client B": func(r *block1Receiver, num int64, token message.Token) codes.Code {
			return r.sendPostBlockWithIdentity(num, true, token, other).code
		},
		"too large block of client B": func(r *block1Receiver, num int64, token message.Token) codes.Code {
			return r.sendPostBlockWithIdentity(num, true, token, other, 2*limit).code
		},
		"outer block": func(r *block1Receiver, num int64, token message.Token) codes.Code {
			return r.sendPostBlockWithOSCOREOption(num, true, token, claimed, 0xff).code
		},
	}
	tokens := []struct {
		name         string
		owner, other message.Token
		requestTag   []byte
	}{
		{name: "both without a token"},
		{name: "both with one token", owner: message.Token{0x21}, other: message.Token{0x21}},
		{name: "two tokens", owner: message.Token{0x21}, other: message.Token{0x22}},
		{name: "two tokens with Request-Tag", owner: message.Token{0x21}, other: message.Token{0x22}, requestTag: []byte("upload1")},
	}
	for name, send := range senders {
		for _, token := range tokens {
			for num := range int64(2) {
				t.Run(fmt.Sprintf("%v/%v/block %v", name, token.name, num), func(t *testing.T) {
					run := func(transfer bool) (*block1Receiver, codes.Code, []string) {
						r := newBlock1Receiver(t, time.Minute)
						var errs []string
						r.bw = New(r.cc, time.Minute, func(err error) { errs = append(errs, err.Error()) }, nil)
						r.bw.SetMaxReassembledPayloadSize(limit)
						r.requestTag = token.requestTag
						if transfer {
							require.Equal(t, codes.Continue, r.sendPostBlockWithIdentity(0, true, token.owner, owner).code)
						}
						return r, send(r, num, token.other), errs
					}
					_, wantCode, wantErrs := run(false)
					r, code, errs := run(true)
					require.Equal(t, wantCode, code)
					require.Equal(t, wantErrs, errs)

					require.Equal(t, codes.Changed, r.sendPostBlockWithIdentity(1, false, token.owner, owner).code)
					require.Equal(t, [][]byte{append(
						bytes.Repeat([]byte{0}, testBlock1Size),
						bytes.Repeat([]byte{1}, testBlock1Size)...,
					)}, r.delivered)
				})
			}
		}
	}
}

func TestBlockWiseReceiveTokenlessBlock1TransfersOfTwoIdentities(t *testing.T) {
	owner := oscore.RequestInfo{Protected: true, RecipientID: []byte("client-a")}
	for name, other := range map[string]oscore.RequestInfo{
		"without protection": {},
		"of client B":        {Protected: true, RecipientID: []byte("client-b")},
	} {
		t.Run(name, func(t *testing.T) {
			r := newBlock1Receiver(t, time.Minute)
			require.Equal(t, codes.Continue, r.sendPostBlockWithIdentity(0, true, nil, other).code)
			require.Equal(t, codes.Continue, r.sendPostBlockWithIdentity(0, true, nil, owner).code)
			require.Equal(t, codes.Changed, r.sendPostBlockWithIdentity(1, false, nil, owner).code)
			require.Equal(t, codes.Changed, r.sendPostBlockWithIdentity(1, false, nil, other).code)
			require.Equal(t, []oscore.RequestInfo{owner, other}, r.identities)
		})
	}
}

func TestBlockWiseReceiveBlock1ChangedTokenMatchesSameOSCOREIdentity(t *testing.T) {
	r := newBlock1Receiver(t, time.Minute)
	r.requestTag = []byte("upload1")
	info := oscore.RequestInfo{
		Protected: true, RecipientID: []byte("client"), IDContext: []byte("context"), IDContextSet: true,
	}
	require.Equal(t, codes.Continue, r.sendPostBlockWithIdentity(0, true, message.Token{0x31}, info).code)
	require.Equal(t, codes.Changed, r.sendPostBlockWithIdentity(1, false, message.Token{0x32}, info).code)
	require.Len(t, r.delivered, 1)
	require.Equal(t, []bool{true}, r.protected)
	require.Equal(t, []byte("client"), r.identities[0].RecipientID)
	require.Equal(t, []byte("context"), r.identities[0].IDContext)
}

func TestBlockWiseReceiveBlock1ChangedTokenDoesNotMatchDifferentOSCOREIdentity(t *testing.T) {
	r := newBlock1Receiver(t, time.Minute)
	r.requestTag = []byte("upload1")
	firstIdentity := oscore.RequestInfo{Protected: true, RecipientID: []byte("client-a")}
	otherIdentity := oscore.RequestInfo{Protected: true, RecipientID: []byte("client-b")}
	require.Equal(t, codes.Continue, r.sendPostBlockWithIdentity(0, true, message.Token{0x41}, firstIdentity).code)
	require.Equal(t, codes.RequestEntityIncomplete, r.sendPostBlockWithIdentity(1, false, message.Token{0x42}, otherIdentity).code)
	require.Empty(t, r.delivered, "block from a different identity reached the handler")

	require.Equal(t, codes.Changed, r.sendPostBlockWithIdentity(1, false, message.Token{0x43}, firstIdentity).code)
	require.Len(t, r.delivered, 1)
	require.Equal(t, []byte("client-a"), r.identities[0].RecipientID)
}

func TestBlockWiseReceiveForeignBlockWithDifferentOffsetPreservesTransfer(t *testing.T) {
	r := newBlock1Receiver(t, time.Minute)
	r.requestTag = []byte("upload1")
	tokenA := message.Token{0x49}
	tokenB := message.Token{0x4a}
	clientA := oscore.RequestInfo{Protected: true, RecipientID: []byte("client-a")}
	clientB := oscore.RequestInfo{Protected: true, RecipientID: []byte("client-b")}

	require.Equal(t, codes.Continue, r.sendPostBlockWithIdentity(0, true, tokenA, clientA).code)
	require.Equal(t, codes.RequestEntityIncomplete,
		r.sendPostBlockWithIdentity(2, false, tokenB, clientB).code,
		"a foreign block at a different offset is missing transfer state, not a match for A's guard")
	require.Empty(t, r.delivered)

	require.Equal(t, codes.Changed,
		r.sendPostBlockWithIdentity(1, false, message.Token{0x4b}, clientA).code,
		"the foreign offset must not select, overwrite, or delete A's transfer")
	require.Len(t, r.delivered, 1)
	require.Equal(t, []byte("client-a"), r.identities[0].RecipientID)
}

func (b *block1Receiver) sendPostUnprotectedBlock(num int64, more, protected bool) block1Response {
	return b.sendPostBlockWithIdentity(num, more, b.token, oscore.RequestInfo{Protected: protected})
}

func (b *block1Receiver) setRequestTag(req *pool.Message) {
	if b.requestTag != nil {
		require.NoError(b.t, req.SetRequestTag(b.requestTag))
	}
}

func (b *block1Receiver) sendPostBlockWithIdentity(
	num int64,
	more bool,
	token message.Token,
	info oscore.RequestInfo,
	size1 ...uint32,
) block1Response {
	req := b.cc.AcquireMessage(b.t.Context())
	defer b.cc.ReleaseMessage(req)
	req.SetCode(codes.PUT)
	req.SetToken(token)
	b.setRequestTag(req)
	req.SetType(message.Confirmable)
	req.SetContext(oscore.ContextWithRequestInfo(req.Context(), info))
	block, err := EncodeBlockOption(SZX1024, num, more)
	require.NoError(b.t, err)
	req.SetOptionUint32(message.Block1, block)
	for _, value := range size1 {
		req.SetOptionUint32(message.Size1, value)
	}
	req.SetBody(bytes.NewReader(bytes.Repeat([]byte{byte(num)}, testBlock1Size)))

	w := responsewriter.New(b.cc.AcquireMessage(b.t.Context()), b.cc)
	defer func() { b.cc.ReleaseMessage(w.Message()) }()
	b.bw.Handle(w, req, SZX1024, 64*1024, b.remote, func(w *responsewriter.ResponseWriter[*testClient], r *pool.Message) {
		body, readErr := r.ReadBody()
		require.NoError(b.t, readErr)
		b.delivered = append(b.delivered, body)
		requestInfo, ok := oscore.RequestInfoFromContext(r.Context())
		b.protected = append(b.protected, ok && requestInfo.Protected)
		b.identities = append(b.identities, requestInfo)
		require.NoError(b.t, w.SetResponse(codes.Changed, message.TextPlain, nil))
	})
	return block1Response{code: w.Message().Code()}
}

func (b *block1Receiver) sendPostBlockWithOSCOREOption(
	num int64,
	more bool,
	token message.Token,
	oscoreOption []byte,
	payloadByte byte,
) block1Response {
	req := b.cc.AcquireMessage(b.t.Context())
	defer b.cc.ReleaseMessage(req)
	req.SetCode(codes.PUT)
	req.SetToken(token)
	b.setRequestTag(req)
	req.SetType(message.Confirmable)
	req.SetOptionBytes(message.OSCORE, oscoreOption)
	block, err := EncodeBlockOption(SZX1024, num, more)
	require.NoError(b.t, err)
	req.SetOptionUint32(message.Block1, block)
	req.SetBody(bytes.NewReader(bytes.Repeat([]byte{payloadByte}, testBlock1Size)))

	w := responsewriter.New(b.cc.AcquireMessage(b.t.Context()), b.cc)
	defer func() { b.cc.ReleaseMessage(w.Message()) }()
	b.bw.Handle(w, req, SZX1024, 64*1024, b.remote, func(w *responsewriter.ResponseWriter[*testClient], r *pool.Message) {
		body, readErr := r.ReadBody()
		require.NoError(b.t, readErr)
		b.delivered = append(b.delivered, body)
		require.NoError(b.t, w.SetResponse(codes.Changed, message.TextPlain, nil))
	})
	return block1Response{code: w.Message().Code()}
}

func TestBlockWiseReceiveMissingBlock(t *testing.T) {
	r := newBlock1Receiver(t, time.Minute)
	r.sendBlocks(2)
	require.Equal(t, codes.RequestEntityIncomplete, r.send(3, true).code)
	require.Equal(t, codes.RequestEntityIncomplete, r.send(2, true).code, "state must be discarded after a gap")
	require.Empty(t, r.delivered)
}

func TestBlockWiseReceiveLastBlockBehindPayload(t *testing.T) {
	r := newBlock1Receiver(t, time.Minute)
	r.sendBlocks(3)
	require.Equal(t, codes.RequestEntityIncomplete, r.send(1, false).code)
	require.Empty(t, r.delivered)
}

func TestBlockWiseReceiveDuplicateBlock(t *testing.T) {
	r := newBlock1Receiver(t, time.Minute)
	r.sendBlocks(2)
	require.Equal(t, codes.Continue, r.send(1, true).code)
	require.Equal(t, codes.Changed, r.send(2, false).code)
	require.Len(t, r.delivered, 1)
	require.Len(t, r.delivered[0], 3*testBlock1Size)
	require.Equal(t, byte(1), r.delivered[0][testBlock1Size])
	require.Equal(t, byte(2), r.delivered[0][2*testBlock1Size])
}

func TestBlockWiseReceiveRollingExpiration(t *testing.T) {
	tests := []struct {
		name     string
		rolling  bool
		wantLast codes.Code
	}{
		{name: "fixed", rolling: false, wantLast: codes.RequestEntityIncomplete},
		{name: "rolling", rolling: true, wantLast: codes.Changed},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			r := newBlock1Receiver(t, time.Hour)
			r.bw.SetRollingExpiration(tt.rolling)
			r.sendBlocks(1)
			e := r.bw.receivingMessagesCache.Load(r.exchangeKey())
			require.NotNil(t, e)
			pinned := time.Now().Add(time.Minute)
			e.ValidUntil.Store(pinned)
			require.Equal(t, codes.Continue, r.send(1, true).code)
			r.bw.CheckExpirations(pinned.Add(time.Nanosecond))
			require.Equal(t, tt.wantLast, r.send(2, false).code)
			if tt.rolling {
				require.Len(t, r.delivered, 1)
				require.Len(t, r.delivered[0], 3*testBlock1Size)
			} else {
				require.Empty(t, r.delivered)
			}
		})
	}
}

func TestBlockWiseReceiveRollingExpirationIdle(t *testing.T) {
	r := newBlock1Receiver(t, time.Minute)
	r.bw.SetRollingExpiration(true)
	r.sendBlocks(2)
	r.bw.CheckExpirations(time.Now().Add(2 * time.Minute))
	require.Equal(t, codes.RequestEntityIncomplete, r.send(2, true).code)
}

func TestBlockWiseReceiveRollingExpirationOnlyOnNewData(t *testing.T) {
	r := newBlock1Receiver(t, time.Minute)
	r.bw.SetRollingExpiration(true)
	r.sendBlocks(2)
	e := r.bw.receivingMessagesCache.Load(r.exchangeKey())
	require.NotNil(t, e)
	pinned := time.Now().Add(time.Second)
	e.ValidUntil.Store(pinned)

	require.Equal(t, codes.Continue, r.send(1, true).code)
	require.True(t, e.ValidUntil.Load().Equal(pinned), "duplicate block must not extend the expiration")

	require.Equal(t, codes.Continue, r.send(2, true).code)
	require.True(t, e.ValidUntil.Load().After(pinned), "new block must extend the expiration")
}

func TestBlockWiseReceiveInvalidNonFinalBlock(t *testing.T) {
	payloads := map[string][]byte{
		"empty": nil,
		"short": make([]byte, testBlock1Size/2),
		"long":  make([]byte, testBlock1Size+1),
	}
	for name, payload := range payloads {
		t.Run(name+" first block", func(t *testing.T) {
			r := newBlock1Receiver(t, time.Minute)
			require.Equal(t, codes.RequestEntityIncomplete, r.sendPayload(0, true, payload).code)
			require.Nil(t, r.bw.receivingMessagesCache.Load(r.exchangeKey()))
		})
		t.Run(name+" next block", func(t *testing.T) {
			r := newBlock1Receiver(t, time.Minute)
			r.bw.SetRollingExpiration(true)
			r.sendBlocks(2)
			require.Equal(t, codes.RequestEntityIncomplete, r.sendPayload(2, true, payload).code)
			require.Nil(t, r.bw.receivingMessagesCache.Load(r.exchangeKey()), "state must be discarded")
			require.Empty(t, r.delivered)
		})
	}
}

func TestBlockWiseReceiveMaxReassembledPayloadSize(t *testing.T) {
	const limit = 2 * testBlock1Size
	r := newBlock1Receiver(t, time.Minute)
	r.bw.SetMaxReassembledPayloadSize(limit)
	r.bw.SetMaxReceiveBodySize(limit * 2)

	resp := r.send(0, true, limit+1)
	require.Equal(t, codes.RequestEntityTooLarge, resp.code)
	require.Equal(t, uint32(limit), resp.size1)
	require.Empty(t, r.delivered)
}

func TestBlockWiseReceiveOSCOREPayloadLimitDoesNotAffectPlaintext(t *testing.T) {
	const limit = 64 * 1024
	r := newBlock1Receiver(t, time.Minute)
	r.bw.SetMaxOSCOREReassembledPayloadSize(limit)

	for block := int64(0); block < limit/testBlock1Size; block++ {
		require.Equal(t, codes.Continue, r.send(block, true).code)
	}
	require.Equal(t, codes.Changed, r.send(limit/testBlock1Size, false).code)
	require.Len(t, r.delivered, 1)
	require.Len(t, r.delivered[0], limit+testBlock1Size)

	protected := newBlock1Receiver(t, time.Minute)
	protected.bw.SetMaxOSCOREReassembledPayloadSize(limit)
	for block := int64(0); block < limit/testBlock1Size; block++ {
		payload := bytes.Repeat([]byte{byte(block)}, testBlock1Size)
		require.Equal(t, codes.Continue, protected.sendPayloadWithPathAndOSCORE(block, true, payload, "", true).code)
	}
	resp := protected.sendPayloadWithPathAndOSCORE(
		limit/testBlock1Size,
		false,
		bytes.Repeat([]byte{0xff}, testBlock1Size),
		"",
		true,
	)
	require.Equal(t, codes.RequestEntityTooLarge, resp.code)
	require.Empty(t, protected.delivered)
}

func TestBlockWiseReceiveOSCOREPayloadLimitDoesNotLowerPlaintextSize1(t *testing.T) {
	const oscoreLimit = testBlock1Size
	const bodyLimit = 4 * testBlock1Size
	newReceiver := func(t *testing.T) *block1Receiver {
		r := newBlock1Receiver(t, time.Minute)
		r.bw.SetMaxOSCOREReassembledPayloadSize(oscoreLimit)
		r.bw.SetMaxReceiveBodySize(bodyLimit)
		return r
	}

	t.Run("size1 exceeds limit", func(t *testing.T) {
		r := newReceiver(t)
		resp := r.send(0, true, bodyLimit+1)
		require.Equal(t, codes.RequestEntityTooLarge, resp.code)
		require.Equal(t, uint32(bodyLimit), resp.size1)
	})
	t.Run("payload exceeds limit", func(t *testing.T) {
		r := newReceiver(t)
		r.sendBlocks(bodyLimit / testBlock1Size)
		resp := r.send(bodyLimit/testBlock1Size, true)
		require.Equal(t, codes.RequestEntityTooLarge, resp.code)
		require.Equal(t, uint32(bodyLimit), resp.size1)
	})
	t.Run("OSCORE request", func(t *testing.T) {
		r := newReceiver(t)
		resp := r.sendPayloadWithPathAndOSCORE(0, true, bytes.Repeat([]byte{0xff}, testBlock1Size), "", true)
		require.Equal(t, codes.Continue, resp.code)
		resp = r.sendPayloadWithPathAndOSCORE(1, true, bytes.Repeat([]byte{0xff}, testBlock1Size), "", true)
		require.Equal(t, codes.RequestEntityTooLarge, resp.code)
		require.Equal(t, uint32(oscoreLimit), resp.size1)
	})
}

func TestBlockWiseReceiveMaxReassembledPayloadSizeClearsTransfer(t *testing.T) {
	const limit = 2 * testBlock1Size
	r := newBlock1Receiver(t, time.Minute)
	r.bw.SetMaxReassembledPayloadSize(limit)

	require.Equal(t, codes.Continue, r.send(0, true, limit).code)
	require.NotNil(t, r.bw.receivingMessagesCache.Load(r.exchangeKey()))

	resp := r.send(1, true, limit+1)
	require.Equal(t, codes.RequestEntityTooLarge, resp.code)
	require.Nil(t, r.bw.receivingMessagesCache.Load(r.exchangeKey()))
	require.Empty(t, r.delivered)
}

func TestBlockWiseReceiveMaxReassembledPayloadSizeClearsOnlyExceededTransfer(t *testing.T) {
	const limit = 2 * testBlock1Size
	r := newBlock1Receiver(t, time.Minute)
	r.bw.SetMaxReassembledPayloadSize(limit)

	firstToken := r.token
	firstKey := r.exchangeKey()
	require.Equal(t, codes.Continue, r.send(0, true).code)

	r.token = message.Token{0x02}
	secondKey := r.exchangeKey()
	require.Equal(t, codes.Continue, r.send(0, true).code)
	require.NotNil(t, r.bw.receivingMessagesCache.Load(firstKey))
	require.NotNil(t, r.bw.receivingMessagesCache.Load(secondKey))

	r.token = firstToken
	require.Equal(t, codes.Continue, r.send(1, true).code)
	require.Equal(t, codes.RequestEntityTooLarge, r.send(2, true).code)
	require.Nil(t, r.bw.receivingMessagesCache.Load(firstKey), "exceeded transfer must be removed immediately")
	require.NotNil(t, r.bw.receivingMessagesCache.Load(secondKey), "unrelated transfer must remain intact")

	r.token = message.Token{0x02}
	require.Equal(t, codes.Continue, r.send(1, true).code)
	require.NotNil(t, r.bw.receivingMessagesCache.Load(secondKey))
	require.Empty(t, r.delivered)
}

func TestBlockWiseReceiveMaxBodySize(t *testing.T) {
	const limit = 2 * testBlock1Size
	t.Run("payload exceeds limit", func(t *testing.T) {
		r := newBlock1Receiver(t, time.Minute)
		r.bw.SetMaxReceiveBodySize(limit)
		r.sendBlocks(2)
		resp := r.send(2, true)
		require.Equal(t, codes.RequestEntityTooLarge, resp.code)
		require.Equal(t, uint32(limit), resp.size1)
		require.Equal(t, codes.RequestEntityIncomplete, r.send(3, false).code, "state must be discarded")
		require.Empty(t, r.delivered)
	})
	t.Run("size1 exceeds limit", func(t *testing.T) {
		r := newBlock1Receiver(t, time.Minute)
		r.bw.SetMaxReceiveBodySize(limit)
		resp := r.send(0, true, limit+1)
		require.Equal(t, codes.RequestEntityTooLarge, resp.code)
		require.Equal(t, uint32(limit), resp.size1)
	})
	t.Run("within limit", func(t *testing.T) {
		r := newBlock1Receiver(t, time.Minute)
		r.bw.SetMaxReceiveBodySize(limit)
		require.Equal(t, codes.Continue, r.send(0, true, limit).code)
		require.Equal(t, codes.Changed, r.send(1, false).code)
		require.Len(t, r.delivered, 1)
	})
}

func TestBlockWiseReceiveNonpositiveMaxBodySizeDisablesLimit(t *testing.T) {
	for _, size := range []int64{0, -1} {
		r := newBlock1Receiver(t, time.Minute)
		r.bw.SetMaxReceiveBodySize(testBlock1Size)
		r.bw.SetMaxReceiveBodySize(size)
		require.Equal(t, codes.Continue, r.send(0, true, 4*testBlock1Size).code, "size %d", size)
		require.Equal(t, codes.Continue, r.send(1, true).code, "size %d", size)
		require.Equal(t, codes.Continue, r.send(2, true).code, "size %d", size)
		require.Equal(t, codes.Changed, r.send(3, false).code, "size %d", size)
		require.Len(t, r.delivered, 1, "size %d", size)
	}
}

// TestBlockWiseReceiveRefusedFirstBlockDoesNotUseCache checks that a Block1
// block that is refused without a transfer to belong to (RFC 7959 sections
// 2.2, 2.9.2, 2.9.3 and 4) is refused before it takes an entry of the receive
// cache: a full cache holding an expired entry keeps it, as no entry was
// needed. An accepted first block of a transfer takes the entry instead.
func TestBlockWiseReceiveRefusedFirstBlockDoesNotUseCache(t *testing.T) {
	const limit = 2 * testBlock1Size
	tests := []struct {
		name    string
		num     int64
		more    bool
		bert    bool
		payload int
		size1   []uint32
		code    codes.Code
		// cached reports whether the block takes the entry of the expired
		// one: it is the accepted first block of a transfer.
		cached bool
	}{
		{name: "payload over limit", more: true, payload: 3 * testBlock1Size, bert: true, code: codes.RequestEntityTooLarge},
		{name: "Size1 over limit", more: true, payload: testBlock1Size, size1: []uint32{2 * limit}, code: codes.RequestEntityTooLarge},
		{name: "Size1 over limit, single block", payload: testBlock1Size / 2, size1: []uint32{2 * limit}, code: codes.RequestEntityTooLarge},
		{name: "non-full block", more: true, payload: testBlock1Size / 2, code: codes.RequestEntityIncomplete},
		{name: "BERT non-full block", more: true, bert: true, payload: testBlock1Size + testBlock1Size/2, code: codes.RequestEntityIncomplete},
		{name: "later block without transfer", num: 1, more: true, payload: testBlock1Size, code: codes.RequestEntityIncomplete},
		{name: "single short block", payload: testBlock1Size / 2, code: codes.Changed},
		{name: "full first block", more: true, payload: testBlock1Size, code: codes.Continue, cached: true},
		{name: "BERT first block", more: true, bert: true, payload: limit, code: codes.Continue, cached: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			r := newBlock1Receiver(t, time.Minute)
			expiredKey := testKey(0xdead)
			r.bw.SetMaxReceiveBodySize(limit)
			r.bw.SetReceivingMessagesCacheMaxEntries(1)
			r.bw.receivingMessagesCache.Store(expiredKey, cache.NewElement[*messageGuard](nil, time.Now().Add(-time.Second), nil))

			resp := r.sendPayloadWithMetadata(t.Context(), block1Request{
				num: tt.num, more: tt.more, bert: tt.bert, payload: make([]byte, tt.payload), size1: tt.size1,
			}, nil)
			require.Equal(t, tt.code, resp.code)
			if tt.code == codes.RequestEntityTooLarge {
				require.Equal(t, uint32(limit), resp.size1)
			}
			_, expiredEntryPresent := r.bw.receivingMessagesCache.Map.Load(expiredKey)
			require.Equal(t, !tt.cached, expiredEntryPresent, "only an accepted first block of a transfer may sweep the full cache")
			if tt.code == codes.Changed {
				require.Len(t, r.delivered, 1)
			} else {
				require.Empty(t, r.delivered)
			}
		})
	}
}

// TestBlockWiseReceiveRepeatedFirstBlockRefusedAsTooLarge checks that a first
// block that reaches a transfer which already has data is refused as one that
// starts a transfer: 4.13 with Size1 when it is too large, though it is also
// not a full block (RFC 7959 sections 2.9.3 and 4). The refusal ends the
// transfer.
func TestBlockWiseReceiveRepeatedFirstBlockRefusedAsTooLarge(t *testing.T) {
	const limit = 2 * testBlock1Size
	tests := []struct {
		name    string
		bert    bool
		payload int
	}{
		{name: "SZX 1024", payload: testBlock1Size / 2},
		{name: "BERT", bert: true, payload: testBlock1Size + testBlock1Size/2},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			r := newBlock1Receiver(t, time.Minute)
			r.bw.SetMaxReceiveBodySize(limit)
			first := r.sendPayloadWithMetadata(t.Context(), block1Request{
				more: true, bert: tt.bert, payload: make([]byte, testBlock1Size),
			}, nil)
			require.Equal(t, codes.Continue, first.code)
			require.NotNil(t, r.bw.receivingMessagesCache.Load(r.exchangeKey()))

			resp := r.sendPayloadWithMetadata(t.Context(), block1Request{
				more: true, bert: tt.bert, payload: make([]byte, tt.payload), size1: []uint32{2 * limit},
			}, nil)
			require.Equal(t, codes.RequestEntityTooLarge, resp.code)
			require.Equal(t, uint32(limit), resp.size1)
			require.Nil(t, r.bw.receivingMessagesCache.Load(r.exchangeKey()))
			require.Empty(t, r.delivered)
		})
	}
}

// TestBlockWiseReceiveLaterBlockRefusedAsTooLarge checks that a later block
// that is too large is refused with 4.13 and Size1 (RFC 7959 sections 2.9.3
// and 4) even when it is out of order, and that the refusal ends the transfer.
func TestBlockWiseReceiveLaterBlockRefusedAsTooLarge(t *testing.T) {
	const limit = 2 * testBlock1Size
	r := newBlock1Receiver(t, time.Minute)
	r.bw.SetMaxReceiveBodySize(limit)
	require.Equal(t, codes.Continue, r.send(0, true).code)

	resp := r.send(3, true)
	require.Equal(t, codes.RequestEntityTooLarge, resp.code)
	require.Equal(t, uint32(limit), resp.size1)
	require.Nil(t, r.bw.receivingMessagesCache.Load(r.exchangeKey()))
	require.Empty(t, r.delivered)
}

// TestBlockWiseReceiveTooLargeBlockOfOtherIdentityKeepsTransfer checks that a
// block of another OSCORE identity, even a too large one, is refused like a
// block without a transfer and does not end the transfer of the first identity.
func TestBlockWiseReceiveTooLargeBlockOfOtherIdentityKeepsTransfer(t *testing.T) {
	const limit = 2 * testBlock1Size
	r := newBlock1Receiver(t, time.Minute)
	var errs []error
	r.bw = New(r.cc, time.Minute, func(err error) { errs = append(errs, err) }, nil)
	r.bw.SetMaxReceiveBodySize(limit)
	token := message.Token{0x21}
	owner := oscore.RequestInfo{Protected: true, RecipientID: []byte("client-a")}
	other := oscore.RequestInfo{Protected: true, RecipientID: []byte("client-b")}
	require.Equal(t, codes.Continue, r.sendPostBlockWithIdentity(0, true, token, owner).code)

	require.Equal(t, codes.RequestEntityIncomplete, r.sendPostBlockWithIdentity(1, true, token, other, 2*limit).code)
	require.Len(t, errs, 1)
	require.ErrorIs(t, errs[0], ErrRequestEntityIncomplete)
	require.Empty(t, r.delivered)

	require.Equal(t, codes.Changed, r.sendPostBlockWithIdentity(1, false, token, owner).code,
		"a refused block of another identity must not end the transfer")
	require.Len(t, r.delivered, 1)
	require.Len(t, r.delivered[0], 2*testBlock1Size)
}

// TestBlockWiseReceiveBodySizeLimitIgnoresBlock2 checks that the Block1 body
// size limit does not apply to a Block2 response that is forwarded without a
// transfer, its only block, while the reassembled payload limit does.
func TestBlockWiseReceiveBodySizeLimitIgnoresBlock2(t *testing.T) {
	body := bytes.Repeat([]byte{1}, 16)
	t.Run("body size limit", func(t *testing.T) {
		s := newStaleGuardTransfer(t, codes.Content, message.Block2)
		s.bw.SetMaxReceiveBodySize(8)
		s.handle(t.Context(), 0, false, bytes.NewReader(body), 64)
		require.Equal(t, [][]byte{body}, s.delivered)
		require.Empty(t, s.errs)
	})
	t.Run("reassembled payload limit", func(t *testing.T) {
		s := newStaleGuardTransfer(t, codes.Content, message.Block2)
		s.bw.SetMaxReassembledPayloadSize(8)
		s.handle(t.Context(), 0, false, bytes.NewReader(body), 0)
		require.Empty(t, s.delivered)
		require.Len(t, s.errs, 1)
		require.ErrorIs(t, s.errs[0], ErrRequestEntityTooLarge)
		require.Zero(t, s.bw.receivingMessagesCache.Length())
	})
}

func TestBlockWiseReceiveMaxBodySizeSingleBlock(t *testing.T) {
	const limit = testBlock1Size / 2
	tests := []struct {
		name     string
		size     int
		size1    []uint32
		wantCode codes.Code
	}{
		{name: "payload exceeds limit", size: limit + 1, wantCode: codes.RequestEntityTooLarge},
		{name: "size1 exceeds limit", size: limit, size1: []uint32{limit + 1}, wantCode: codes.RequestEntityTooLarge},
		{name: "within limit", size: limit, size1: []uint32{limit}, wantCode: codes.Changed},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			r := newBlock1Receiver(t, time.Minute)
			r.bw.SetMaxReceiveBodySize(limit)
			resp := r.sendPayload(0, false, make([]byte, tt.size), tt.size1...)
			require.Equal(t, tt.wantCode, resp.code)
			if tt.wantCode == codes.RequestEntityTooLarge {
				require.Equal(t, uint32(limit), resp.size1)
				require.Empty(t, r.delivered)
				return
			}
			require.Len(t, r.delivered, 1)
			require.Len(t, r.delivered[0], tt.size)
		})
	}
}

func TestBlockWiseReceiveTokenless(t *testing.T) {
	const limit = testBlock1Size / 2
	r := newBlock1Receiver(t, time.Minute)
	r.token = nil
	r.bw.SetMaxReceiveBodySize(testBlock1Size * 2)

	require.Equal(t, codes.Continue, r.send(0, true).code)
	require.Empty(t, r.delivered)
	require.NotNil(t, r.bw.receivingMessagesCache.Load(r.exchangeKey()))
	require.Equal(t, codes.Changed, r.sendPayload(1, false, make([]byte, limit)).code)
	require.Len(t, r.delivered, 1)
	require.Len(t, r.delivered[0], testBlock1Size+limit)

	exchangeKey := r.exchangeKey()
	require.Nil(t, r.bw.receivingMessagesCache.Load(exchangeKey))
	require.Nil(t, r.bw.sendingMessagesCache.Load(exchangeKey))

	t.Run("rejects oversized payload", func(t *testing.T) {
		r := newBlock1Receiver(t, time.Minute)
		r.token = nil
		r.bw.SetMaxReceiveBodySize(limit)
		resp := r.sendPayload(0, false, make([]byte, testBlock1Size))
		require.Equal(t, codes.RequestEntityTooLarge, resp.code)
		require.Equal(t, uint32(limit), resp.size1)
		require.Empty(t, r.delivered)
	})

	t.Run("requires earlier blocks", func(t *testing.T) {
		r := newBlock1Receiver(t, time.Minute)
		r.token = nil
		resp := r.sendPayload(1, true, make([]byte, testBlock1Size))
		require.Equal(t, codes.RequestEntityIncomplete, resp.code)
		require.Empty(t, r.delivered)
	})
}

func TestBlockWiseReceiveBlock1ContinuationWithoutPath(t *testing.T) {
	r := newBlock1Receiver(t, time.Minute)
	r.requestTag = []byte("upload1")
	r.token = message.Token{0x01}
	require.Equal(t, codes.Continue, r.send(0, true).code)

	r.token = message.Token{0x02}
	resp := r.send(1, false)
	require.Equal(t, codes.Changed, resp.code)
	wantBlock1, err := EncodeBlockOption(SZX1024, 1, false)
	require.NoError(t, err)
	require.NotNil(t, resp.block1)
	require.Equal(t, wantBlock1, *resp.block1)
	require.Len(t, r.delivered, 1)
	require.Len(t, r.delivered[0], 2*testBlock1Size)
}

func TestBlockWiseReceiveBlock1DeliversRequestWithoutRequestTag(t *testing.T) {
	r := newBlock1Receiver(t, time.Minute)
	r.requestTag = []byte("upload1")
	require.Equal(t, codes.Continue, r.send(0, true).code)
	require.Equal(t, codes.Changed, r.send(1, false).code)
	require.Equal(t, []bool{false}, r.deliveredTagged)
}

func TestBlockWiseReceiveSingleBlock1DeliversRequestWithoutRequestTag(t *testing.T) {
	r := newBlock1Receiver(t, time.Minute)
	r.requestTag = []byte("upload1")
	require.Equal(t, codes.Changed, r.send(0, false).code)
	require.Equal(t, []bool{false}, r.deliveredTagged)
}

func TestBlockWiseReceiveBlock1OtherRequestTagDoesNotJoinTransfer(t *testing.T) {
	for _, otherToken := range []message.Token{{0x01}, {0x02}} {
		r := newBlock1Receiver(t, time.Minute)
		r.requestTag = []byte("upload1")
		r.token = message.Token{0x01}
		require.Equal(t, codes.Continue, r.send(0, true).code)

		r.token = otherToken
		r.requestTag = []byte("upload2")
		require.Equal(t, codes.RequestEntityIncomplete, r.send(1, false).code,
			"token %v: a block of another Request-Tag must not join the transfer", otherToken)
		r.requestTag = nil
		require.Equal(t, codes.RequestEntityIncomplete, r.send(1, false).code,
			"token %v: an untagged block must not join a tagged transfer", otherToken)
		require.Empty(t, r.delivered)

		r.token = message.Token{0x01}
		r.requestTag = []byte("upload1")
		require.Equal(t, codes.Changed, r.send(1, false).code)
		require.Len(t, r.delivered, 1)
		require.Len(t, r.delivered[0], 2*testBlock1Size)
	}
}

func TestBlockWiseReceiveBlock1DoesNotSpliceAbandonedTransfer(t *testing.T) {
	r := newBlock1Receiver(t, time.Minute)
	r.token = message.Token{0x01}
	require.Equal(t, codes.Continue, r.send(0, true).code)
	r.bw.receivingMessagesCache.Delete(r.exchangeKey())

	r.token = message.Token{0x02}
	require.Equal(t, codes.Continue, r.send(0, true).code)

	r.token = message.Token{0x01}
	require.Equal(t, codes.RequestEntityIncomplete, r.send(1, false).code,
		"an untagged continuation for the abandoned token must not join another upload")
	require.Empty(t, r.delivered)

	r.token = message.Token{0x02}
	require.Equal(t, codes.Changed, r.send(1, false).code)
	require.Len(t, r.delivered, 1)
	require.Len(t, r.delivered[0], 2*testBlock1Size)
	require.Equal(t, byte(0), r.delivered[0][0])
	require.Equal(t, byte(1), r.delivered[0][testBlock1Size])
}

func TestBlockWiseReceiveBlock1AmbiguousRequestTagContinuationIsRejected(t *testing.T) {
	r := newBlock1Receiver(t, time.Minute)
	r.requestTag = []byte("upload1")
	r.token = message.Token{0x01}
	require.Equal(t, codes.Continue, r.send(0, true).code)
	r.token = message.Token{0x02}
	require.Equal(t, codes.Continue, r.send(0, true).code)

	r.token = message.Token{0x03}
	require.Equal(t, codes.RequestEntityIncomplete, r.send(1, false).code,
		"a continuation matching two transfers with the same Request-Tag must not be delivered")
	require.Empty(t, r.delivered)
}

func TestBlockWiseReceiveBlock1DifferentPath(t *testing.T) {
	r := newBlock1Receiver(t, time.Minute)
	require.Equal(t, codes.Continue, r.sendPayloadWithPath(0, true, bytes.Repeat([]byte{0}, testBlock1Size), "/first").code)
	require.Equal(t, codes.RequestEntityIncomplete, r.sendPayloadWithPath(1, false, bytes.Repeat([]byte{1}, testBlock1Size), "/second").code)
	require.Empty(t, r.delivered)
}

func TestBlockWiseReceiveBlock1UsesFinalRequestOptions(t *testing.T) {
	const customNoCacheKey message.OptionID = 2044
	tests := []struct {
		name        string
		first, last message.Options
		want        codes.Code
	}{
		{
			name:  "changed query is rejected",
			first: message.Options{{ID: message.URIQuery, Value: []byte("auth=allowed")}},
			last:  message.Options{{ID: message.URIQuery, Value: []byte("auth=denied")}},
			want:  codes.RequestEntityIncomplete,
		},
		{
			name:  "changed non-cache-key option is delivered",
			first: message.Options{{ID: customNoCacheKey, Value: []byte("allowed")}},
			last:  message.Options{{ID: customNoCacheKey, Value: []byte("denied")}},
			want:  codes.Changed,
		},
		{
			name:  "omitted non-cache-key option is not retained",
			first: message.Options{{ID: customNoCacheKey, Value: []byte("allowed")}},
			last:  message.Options{},
			want:  codes.Changed,
		},
		{
			name: "final echo and matching query are delivered",
			first: message.Options{
				{ID: message.URIQuery, Value: []byte("auth=allowed")},
				{ID: message.Echo, Value: []byte("old")},
			},
			last: message.Options{
				{ID: message.URIQuery, Value: []byte("auth=allowed")},
				{ID: message.Echo, Value: []byte("new")},
			},
			want: codes.Changed,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			r := newBlock1Receiver(t, time.Minute)
			var delivered message.Options
			send := func(num int64, more bool, opts message.Options) codes.Code {
				req := r.cc.AcquireMessage(t.Context())
				defer r.cc.ReleaseMessage(req)
				req.SetCode(codes.PUT)
				req.SetToken(r.token)
				req.SetType(message.Confirmable)
				req.ResetOptionsTo(opts)
				block, err := EncodeBlockOption(SZX1024, num, more)
				require.NoError(t, err)
				req.SetOptionUint32(message.Block1, block)
				req.SetBody(bytes.NewReader(bytes.Repeat([]byte{byte(num)}, testBlock1Size)))

				w := responsewriter.New(r.cc.AcquireMessage(t.Context()), r.cc)
				defer r.cc.ReleaseMessage(w.Message())
				r.bw.Handle(w, req, SZX1024, 64*1024, r.remote, func(w *responsewriter.ResponseWriter[*testClient], request *pool.Message) {
					delivered, err = request.Options().Clone()
					require.NoError(t, err)
					body, err := request.ReadBody()
					require.NoError(t, err)
					require.Len(t, body, 2*testBlock1Size)
					require.NoError(t, w.SetResponse(codes.Changed, message.TextPlain, nil))
				})
				return w.Message().Code()
			}
			require.Equal(t, codes.Continue, send(0, true, tt.first))
			require.Equal(t, tt.want, send(1, false, tt.last))
			if tt.want == codes.Changed {
				require.Equal(t, tt.last, delivered)
			} else {
				require.Nil(t, delivered)
			}
		})
	}
}

type block1Block2Exchange struct {
	code    codes.Code
	token   message.Token
	block1  *uint32
	block2  *uint32
	payload []byte
}

func (b *block1Receiver) post(token message.Token, block1, block2 *uint32, payload []byte, h func(*responsewriter.ResponseWriter[*testClient], *pool.Message)) block1Block2Exchange {
	req := b.cc.AcquireMessage(b.t.Context())
	defer b.cc.ReleaseMessage(req)
	req.SetCode(codes.POST)
	req.SetToken(token)
	b.setRequestTag(req)
	req.SetType(message.Confirmable)
	require.NoError(b.t, req.SetPath("/big"))
	if block1 != nil {
		req.SetOptionUint32(message.Block1, *block1)
	}
	if block2 != nil {
		req.SetOptionUint32(message.Block2, *block2)
	}
	if payload != nil {
		req.SetBody(bytes.NewReader(payload))
	}

	// like udp/tcp conn, the response is prepared with the request token
	respMsg := b.cc.AcquireMessage(b.t.Context())
	respMsg.SetToken(token)
	w := responsewriter.New(respMsg, b.cc)
	defer func() { b.cc.ReleaseMessage(w.Message()) }()
	b.bw.Handle(w, req, SZX1024, 64*1024, b.remote, h)

	resp := block1Block2Exchange{code: w.Message().Code(), token: w.Message().Token()}
	// a response always echoes the token of the request it answers (RFC 7252 §5.3.2)
	require.Equal(b.t, token, resp.token)
	if v, err := w.Message().GetOptionUint32(message.Block1); err == nil {
		resp.block1 = &v
	}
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

// TestBlockWiseReceiveBlock1UsesFinalRequestMetadata checks that the handler of
// a reassembled Block1 request sees the context, control message, message ID
// and sequence of the block that completed the transfer (RFC 7959 section 2.5),
// not those of an earlier block.
func TestBlockWiseReceiveBlock1UsesFinalRequestMetadata(t *testing.T) {
	type contextKey struct{}
	r := newBlock1Receiver(t, time.Minute)
	blocks := []struct {
		name    string
		control *coapNet.ControlMessage
	}{
		{name: "first", control: &coapNet.ControlMessage{IfIndex: 1}},
		{name: "middle"},
		{name: "final", control: &coapNet.ControlMessage{IfIndex: 3}},
	}
	var want []byte
	for i, blk := range blocks {
		more := i < len(blocks)-1
		payload := bytes.Repeat([]byte{byte(i)}, testBlock1Size)
		want = append(want, payload...)
		ctx := context.WithValue(context.Background(), contextKey{}, blk.name)
		resp := r.sendPayloadWithMetadata(ctx, block1Request{
			num: int64(i), more: more, payload: payload,
			messageID: int32(100 + i), sequence: uint64(10 + i),
		}, blk.control)
		if more {
			require.Equal(t, codes.Continue, resp.code, "block %v", i)
		} else {
			require.Equal(t, codes.Changed, resp.code)
		}
	}
	require.Equal(t, [][]byte{want}, r.delivered)
	require.Len(t, r.contexts, 1)
	require.Equal(t, "final", r.contexts[0].Value(contextKey{}))
	require.Len(t, r.controlMessages, 1)
	require.Same(t, blocks[2].control, r.controlMessages[0])
	require.Equal(t, []int32{102}, r.messageIDs)
	require.Equal(t, []uint64{12}, r.sequences)
}

// TestBlockWiseReceiveBlock1AfterWriteRunsAfterFinalResponse checks that a
// callback the handler of a reassembled Block1 request registers with
// responsewriter.AfterWrite runs after the response to the final block is
// written, not at once because the first block's response was written long ago.
func TestBlockWiseReceiveBlock1AfterWriteRunsAfterFinalResponse(t *testing.T) {
	r := newBlock1Receiver(t, time.Minute)
	firstCtx, firstWritten := responsewriter.WithPostWriteCallbacks(t.Context())
	resp := r.sendPayloadWithMetadata(firstCtx, block1Request{
		num: 0, more: true, payload: bytes.Repeat([]byte{0}, testBlock1Size),
	}, nil)
	require.Equal(t, codes.Continue, resp.code)
	firstWritten()

	called := false
	r.onRequest = func(req *pool.Message) {
		require.True(t, responsewriter.AfterWrite(req.Context(), func() { called = true }))
	}
	finalCtx, finalWritten := responsewriter.WithPostWriteCallbacks(t.Context())
	resp = r.sendPayloadWithMetadata(finalCtx, block1Request{
		num: 1, payload: bytes.Repeat([]byte{1}, testBlock1Size),
	}, nil)
	require.Equal(t, codes.Changed, resp.code)
	require.False(t, called, "callback ran before the final response was written")
	finalWritten()
	require.True(t, called)
}

// TestBlockWiseReceiveBlock1AfterFirstExchangeContextCanceled checks that the
// blocks of a transfer do not depend on the context of the block that started
// it: that exchange ended with 2.31 (Continue), and a transport may cancel its
// context.
func TestBlockWiseReceiveBlock1AfterFirstExchangeContextCanceled(t *testing.T) {
	r := newBlock1Receiver(t, time.Minute)
	firstCtx, cancelFirst := context.WithCancel(t.Context())
	resp := r.sendPayloadWithMetadata(firstCtx, block1Request{
		num: 0, more: true, payload: bytes.Repeat([]byte{0}, testBlock1Size),
	}, nil)
	require.Equal(t, codes.Continue, resp.code)
	cancelFirst()

	require.Equal(t, codes.Continue, r.send(1, true).code)
	require.Equal(t, codes.Changed, r.send(2, false).code)
	require.Len(t, r.delivered, 1)
	require.Len(t, r.delivered[0], 3*testBlock1Size)
}

// TestBlockWiseReceiveBlock1WaitEndsWithOwnContext checks that a block waiting
// for its transfer, which another block holds, stops waiting when its own
// context is canceled. The transfer is intact, so the block is answered with
// 5.03 and Max-Age, not 4.08 (RFC 7959 section 2.9.2), and then continues.
func TestBlockWiseReceiveBlock1WaitEndsWithOwnContext(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r := newBlock1Receiver(t, time.Minute)
		var errs []error
		var errsMu sync.Mutex
		r.bw = New(r.cc, time.Minute, func(err error) {
			errsMu.Lock()
			defer errsMu.Unlock()
			errs = append(errs, err)
		}, nil)
		require.Equal(t, codes.Continue, r.send(0, true).code)
		e := r.bw.receivingMessagesCache.Load(r.exchangeKey())
		require.NotNil(t, e)
		mg := e.Data()
		require.NoError(t, acquireMessageGuard(t.Context(), mg))

		type result struct {
			resp block1Response
			err  error
		}
		waitCtx, cancelWait := context.WithCancel(t.Context())
		done := make(chan result, 1)
		go func() {
			resp, err := r.trySendPayloadWithMetadata(waitCtx, block1Request{
				num: 1, more: true, payload: bytes.Repeat([]byte{1}, testBlock1Size),
			}, nil)
			done <- result{resp: resp, err: err}
		}()
		// Wait returns once the block is durably blocked waiting for the guard.
		synctest.Wait()
		select {
		case <-done:
			require.FailNow(t, "block did not wait for the transfer")
		default:
		}
		cancelWait()
		synctest.Wait()
		var res result
		select {
		case res = <-done:
			mg.Release(1)
		default:
			mg.Release(1)
			select {
			case <-done:
			case <-time.After(5 * time.Second):
			}
			require.FailNow(t, "block kept waiting after its context was canceled")
		}
		require.NoError(t, res.err)
		require.Equal(t, codes.ServiceUnavailable, res.resp.code)
		require.NotNil(t, res.resp.maxAge)
		require.Equal(t, uint32(receivedBlockRetryAfter), *res.resp.maxAge)
		require.Nil(t, res.resp.block1)
		require.Empty(t, r.delivered)
		errsMu.Lock()
		require.Len(t, errs, 1)
		require.ErrorIs(t, errs[0], context.Canceled)
		errsMu.Unlock()

		require.Equal(t, codes.Continue, r.send(1, true).code)
		require.Equal(t, codes.Changed, r.send(2, false).code)
		require.Len(t, r.delivered, 1)
		require.Len(t, r.delivered[0], 3*testBlock1Size)
	})
}

// TestBlockWiseReceiveBlock1FirstBlockWithCanceledContext checks that a first
// block whose context has already ended is answered with 5.03 and Max-Age,
// creates no transfer, and does not keep a later first block from starting one.
func TestBlockWiseReceiveBlock1FirstBlockWithCanceledContext(t *testing.T) {
	r := newBlock1Receiver(t, time.Minute)
	var errs []error
	r.bw = New(r.cc, time.Minute, func(err error) { errs = append(errs, err) }, nil)
	canceled, cancel := context.WithCancel(t.Context())
	cancel()
	resp := r.sendPayloadWithMetadata(canceled, block1Request{
		num: 0, more: true, payload: bytes.Repeat([]byte{0}, testBlock1Size),
	}, nil)
	require.Equal(t, codes.ServiceUnavailable, resp.code)
	require.NotNil(t, resp.maxAge)
	require.Equal(t, uint32(receivedBlockRetryAfter), *resp.maxAge)
	require.Nil(t, r.bw.receivingMessagesCache.Load(r.exchangeKey()))
	require.Len(t, errs, 1)
	require.ErrorIs(t, errs[0], context.Canceled)

	require.Equal(t, codes.Continue, r.send(0, true).code)
	require.NotNil(t, r.bw.receivingMessagesCache.Load(r.exchangeKey()))
	require.Equal(t, codes.Changed, r.send(1, false).code)
	require.Len(t, r.delivered, 1)
	require.Len(t, r.delivered[0], 2*testBlock1Size)
}

// TestBlockWiseBlock2NotificationKeepsFirstBlockContext checks that a
// notification reassembled from Block2 responses keeps the context of its
// first block. Only that block carries Observe (RFC 7959 section 2.6), so only
// its context has the authenticated sequence number that orders OSCORE
// notifications (RFC 8613 section 7.4.1).
func TestBlockWiseBlock2NotificationKeepsFirstBlockContext(t *testing.T) {
	const authenticatedSequence = 7
	sender := New(newTestClient(), time.Minute, func(error) {}, nil)
	receiver := New(newTestClient(), time.Minute, func(error) {}, nil)
	body := bytes.Repeat([]byte{0xab}, 3*int(SZX64.Size())+10)
	handler := func(w *responsewriter.ResponseWriter[*testClient], r *pool.Message) {
		require.NoError(t, w.SetResponse(codes.Content, message.TextPlain, bytes.NewReader(body)))
		if r.HasOption(message.Observe) {
			w.Message().SetObserve(2)
		}
	}

	req := sender.cc.AcquireMessage(t.Context())
	defer sender.cc.ReleaseMessage(req)
	req.SetCode(codes.GET)
	req.SetToken(message.Token{0x07})
	require.NoError(t, req.SetPath("/obs"))
	req.SetObserve(0)

	blocks := 0
	resp, err := sender.Do(req, SZX64, 1024, nil, func(msg *pool.Message) (*pool.Message, error) {
		// release returns a continuation request this loop created; the
		// first request belongs to the caller of Do.
		release := func(m *pool.Message) {
			if m != req {
				sender.cc.ReleaseMessage(m)
			}
		}
		for {
			blocks++
			if blocks > 20 {
				release(msg)
				return nil, errors.New("no reassembled notification")
			}
			receiverResp := responsewriter.New(receiver.cc.AcquireMessage(msg.Context()), receiver.cc)
			receiverResp.Message().SetToken(msg.Token())
			receiver.Handle(receiverResp, msg, SZX64, 1024, nil, handler)
			senderResp := responsewriter.New(sender.cc.AcquireMessage(msg.Context()), sender.cc)
			release(msg)
			incoming := receiverResp.Message()
			// Every block arrives with a context of its own; the transport
			// marks only the block that carries Observe.
			incoming.SetContext(context.Background())
			if incoming.HasOption(message.Observe) {
				observation.SetAuthenticatedSequenceNumber(incoming, authenticatedSequence)
			}
			var reassembled *pool.Message
			sender.Handle(senderResp, incoming, SZX64, 1024, nil, func(_ *responsewriter.ResponseWriter[*testClient], r *pool.Message) {
				reassembled = r
			})
			if reassembled != incoming {
				receiver.cc.ReleaseMessage(incoming)
			}
			if reassembled != nil {
				sender.cc.ReleaseMessage(senderResp.Message())
				return reassembled, nil
			}
			msg = senderResp.Message()
		}
	})
	require.NoError(t, err)
	require.Greater(t, blocks, 1)
	got, err := resp.ReadBody()
	require.NoError(t, err)
	require.Equal(t, body, got)
	require.True(t, resp.HasOption(message.Observe))
	sequence, ok := observation.AuthenticatedSequenceNumber(resp.Context())
	require.True(t, ok, "reassembled notification lost its authenticated sequence number")
	require.Equal(t, uint64(authenticatedSequence), sequence)
}

// TestBlockWiseReceivePostBlock1ThenBlock2 covers RFC 7959 section 2.7 (combined
// Block1 and Block2): a large POST request is uploaded with Block1, the large
// response is returned with Block2 and the client changes the token for every
// request, as libcoap does.
func TestBlockWiseReceivePostBlock1ThenBlock2(t *testing.T) {
	const requestBlocks = 3
	const responseSize = 2*testBlock1Size + 100
	request := make([]byte, 0, requestBlocks*testBlock1Size)
	for i := range requestBlocks {
		request = append(request, bytes.Repeat([]byte{byte(i)}, testBlock1Size)...)
	}
	response := make([]byte, responseSize)
	for i := range response {
		response[i] = byte(i % 251)
	}

	encode := func(num int64, more bool) *uint32 {
		v, err := EncodeBlockOption(SZX1024, num, more)
		require.NoError(t, err)
		return &v
	}

	tests := []struct {
		name   string
		tokens []message.Token
	}{
		{
			name:   "changing tokens",
			tokens: []message.Token{{0x01}, {0x02}, {0x03}, {0x04}, {0x05}},
		},
		{
			name:   "same token",
			tokens: []message.Token{{0x01}, {0x01}, {0x01}, {0x01}, {0x01}},
		},
		{
			name:   "tokenless",
			tokens: []message.Token{nil, nil, nil, nil, nil},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			r := newBlock1Receiver(t, time.Minute)
			r.requestTag = []byte("upload1")
			handlerCalls := 0
			h := func(w *responsewriter.ResponseWriter[*testClient], req *pool.Message) {
				handlerCalls++
				require.Equal(t, codes.POST, req.Code())
				require.Equal(t, tt.tokens[requestBlocks-1], req.Token())
				body, err := req.ReadBody()
				require.NoError(t, err)
				require.Equal(t, request, body)
				require.NoError(t, w.SetResponse(codes.Content, message.TextPlain, bytes.NewReader(response)))
			}

			for num := range int64(requestBlocks) {
				more := num < requestBlocks-1
				resp := r.post(tt.tokens[num], encode(num, more), nil, request[num*testBlock1Size:(num+1)*testBlock1Size], h)
				if more {
					require.Equal(t, codes.Continue, resp.code, "block1 %v", num)
					require.NotNil(t, resp.block1, "block1 %v", num)
					require.Equal(t, *encode(num, more), *resp.block1, "block1 %v", num)
					continue
				}
				// last Block1 request: the response carries the first Block2 block
				require.Equal(t, codes.Content, resp.code)
				// final response echoes the last Block1 (RFC 7959 §3.2)
				require.NotNil(t, resp.block1)
				require.Equal(t, *encode(num, false), *resp.block1)
				require.NotNil(t, resp.block2)
				require.Equal(t, *encode(0, true), *resp.block2)
				require.Equal(t, response[:testBlock1Size], resp.payload)
			}
			require.Equal(t, 1, handlerCalls)

			got := append([]byte(nil), response[:testBlock1Size]...)
			for num := int64(1); num*testBlock1Size < responseSize; num++ {
				resp := r.post(tt.tokens[requestBlocks+num-1], nil, encode(num, false), nil, h)
				require.Equal(t, codes.Content, resp.code, "block2 %v", num)
				require.Nil(t, resp.block1, "block2 %v", num)
				require.NotNil(t, resp.block2, "block2 %v", num)
				_, _, more, err := DecodeBlockOption(*resp.block2)
				require.NoError(t, err)
				require.Equal(t, (num+1)*testBlock1Size < responseSize, more, "block2 %v", num)
				got = append(got, resp.payload...)
			}
			require.Equal(t, response, got)
			require.Equal(t, 1, handlerCalls)
		})
	}
}

func TestBlockWiseFetchObserveResponseBlock2(t *testing.T) {
	cc := newTestClient()
	bw := New(cc, time.Minute, func(err error) {
		require.NoError(t, err)
	}, nil)
	remote := &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 5683}
	responseBody := bytes.Repeat([]byte("fetch-observe"), 32)
	handlerCalls := 0
	handler := func(w *responsewriter.ResponseWriter[*testClient], req *pool.Message) {
		handlerCalls++
		require.Equal(t, codes.FETCH, req.Code())
		if handlerCalls == 1 {
			body, err := req.ReadBody()
			require.NoError(t, err)
			require.Equal(t, []byte("query"), body)
		}
		require.NoError(t, w.SetResponse(codes.Content, message.AppOctets, bytes.NewReader(responseBody)))
		w.Message().SetOptionUint32(message.Observe, 1)
	}

	type result struct {
		code     codes.Code
		token    message.Token
		body     []byte
		block2   uint32
		hasBlock bool
	}
	send := func(req *pool.Message) result {
		t.Helper()
		defer cc.ReleaseMessage(req)
		w := responsewriter.New(cc.AcquireMessage(req.Context()), cc)
		defer func() { cc.ReleaseMessage(w.Message()) }()
		bw.Handle(w, req, SZX128, 1024, remote, handler)
		body, err := w.Message().ReadBody()
		require.NoError(t, err)
		block2, blockErr := w.Message().GetOptionUint32(message.Block2)
		return result{
			code:     w.Message().Code(),
			token:    w.Message().Token(),
			body:     body,
			block2:   block2,
			hasBlock: blockErr == nil,
		}
	}
	newRequest := func(blockNum int64, initial bool) *pool.Message {
		req := cc.AcquireMessage(t.Context())
		req.SetCode(codes.FETCH)
		req.SetToken(message.Token{byte(blockNum + 1)})
		require.NoError(t, req.SetPath("/resource"))
		if initial {
			req.SetContentFormat(message.AppJSON)
			req.SetOptionUint32(message.Observe, 0)
			req.SetBody(bytes.NewReader([]byte("query")))
			return req
		}
		req.SetContentFormat(message.AppJSON)
		req.SetOptionUint32(message.Observe, 0)
		block, err := EncodeBlockOption(SZX128, blockNum, false)
		require.NoError(t, err)
		req.SetOptionUint32(message.Block2, block)
		return req
	}

	got := send(newRequest(0, true))
	require.Equal(t, codes.Content, got.code)
	require.True(t, got.hasBlock)
	_, num, more, err := DecodeBlockOption(got.block2)
	require.NoError(t, err)
	require.Equal(t, int64(0), num)
	require.True(t, more)
	require.Equal(t, responseBody[:SZX128.Size()], got.body)

	registration := cc.AcquireMessage(t.Context())
	registration.SetCode(codes.GET)
	registration.SetToken(message.Token{0x80})
	registration.SetObserve(0)
	require.NoError(t, registration.SetPath("/other"))
	w := responsewriter.New(cc.AcquireMessage(t.Context()), cc)
	bw.Handle(w, registration, SZX128, 1024, remote, func(w *responsewriter.ResponseWriter[*testClient], _ *pool.Message) {
		require.NoError(t, w.SetResponse(codes.Content, message.TextPlain, bytes.NewReader([]byte("observed"))))
		w.Message().SetObserve(0)
	})
	require.Equal(t, codes.Content, w.Message().Code())
	cc.ReleaseMessage(w.Message())
	cc.ReleaseMessage(registration)

	var assembled []byte
	assembled = append(assembled, got.body...)
	for blockNum := int64(1); ; blockNum++ {
		got = send(newRequest(blockNum, false))
		require.Equal(t, codes.Content, got.code, "Block2 %d", blockNum)
		require.Equal(t, message.Token{byte(blockNum + 1)}, got.token, "Block2 %d token", blockNum)
		require.True(t, got.hasBlock, "Block2 %d", blockNum)
		_, num, more, err = DecodeBlockOption(got.block2)
		require.NoError(t, err)
		require.Equal(t, blockNum, num)
		assembled = append(assembled, got.body...)
		if !more {
			break
		}
	}
	require.Equal(t, responseBody, assembled)
	require.Equal(t, 1, handlerCalls, "Block2 continuations must use the cached FETCH Observe representation")
}

func TestObserveRegistrationDoesNotInvalidateDifferentResourceBlock2Transfer(t *testing.T) {
	r := newBlock1Receiver(t, time.Minute)
	const responseSize = 3 * testBlock1Size
	version := byte('A')
	handlerCalls := 0
	handler := func(w *responsewriter.ResponseWriter[*testClient], req *pool.Message) {
		if req.HasOption(message.Observe) {
			require.NoError(t, w.SetResponse(codes.Content, message.TextPlain, bytes.NewReader([]byte("observed"))))
			w.Message().SetObserve(0)
			return
		}
		handlerCalls++
		body := bytes.Repeat([]byte{version}, responseSize)
		require.NoError(t, w.SetResponse(codes.Content, message.TextPlain, bytes.NewReader(body)))
	}
	send := func(path string, token message.Token, blockNum *int64, observe bool) []byte {
		t.Helper()
		req := r.cc.AcquireMessage(t.Context())
		defer r.cc.ReleaseMessage(req)
		req.SetCode(codes.GET)
		req.SetToken(token)
		require.NoError(t, req.SetPath(path))
		if blockNum != nil {
			block, err := EncodeBlockOption(SZX1024, *blockNum, false)
			require.NoError(t, err)
			req.SetOptionUint32(message.Block2, block)
		}
		if observe {
			req.SetObserve(0)
		}

		w := responsewriter.New(r.cc.AcquireMessage(t.Context()), r.cc)
		defer func() { r.cc.ReleaseMessage(w.Message()) }()
		r.bw.Handle(w, req, SZX1024, 64*1024, r.remote, handler)
		require.Equal(t, codes.Content, w.Message().Code())
		body, err := w.Message().ReadBody()
		require.NoError(t, err)
		return body
	}

	require.Equal(t, bytes.Repeat([]byte{'A'}, testBlock1Size),
		send("/a", message.Token{0x01}, nil, false))

	version = 'B'
	require.Equal(t, []byte("observed"),
		send("/b", message.Token{0x10}, nil, true))

	blockNum := int64(1)
	require.Equal(t, bytes.Repeat([]byte{'A'}, testBlock1Size),
		send("/a", message.Token{0x02}, &blockNum, false))
	require.Equal(t, 1, handlerCalls, "the /a continuation must use its cached representation")
}

func TestGetRequestMatchingKey(t *testing.T) {
	cc := newTestClient()
	remote := &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 5683}
	newRequest := func(code codes.Code, path string, opts ...message.Option) *pool.Message {
		req := cc.AcquireMessage(t.Context())
		t.Cleanup(func() { cc.ReleaseMessage(req) })
		req.SetCode(code)
		require.NoError(t, req.SetPath(path))
		for _, o := range opts {
			req.AddOptionBytes(o.ID, o.Value)
		}
		return req
	}
	base := getRequestMatchingKey(newRequest(codes.GET, "/a"), remote)

	// RFC 9175 §3.3: block-wise and elective NoCacheKey options (Size1, Size2) are ignored.
	require.Equal(t, base, getRequestMatchingKey(newRequest(codes.GET, "/a",
		message.Option{ID: message.Block2, Value: []byte{0x16}},
		message.Option{ID: message.Size2, Value: []byte{0x0b, 0xb8}},
		message.Option{ID: message.Size1, Value: []byte{0x0b, 0xb8}},
		message.Option{ID: message.Echo, Value: []byte{0x01}},
	), remote))

	// Everything else distinguishes requests.
	for name, req := range map[string]*pool.Message{
		"path":           newRequest(codes.GET, "/b"),
		"code":           newRequest(codes.DELETE, "/a"),
		"observe":        newRequest(codes.GET, "/a", message.Option{ID: message.Observe}),
		"content-format": newRequest(codes.GET, "/a", message.Option{ID: message.ContentFormat, Value: []byte{50}}),
		"etag":           newRequest(codes.GET, "/a", message.Option{ID: message.ETag, Value: []byte{1}}),
		"accept":         newRequest(codes.GET, "/a", message.Option{ID: message.Accept, Value: []byte{50}}),
		"request-tag":    newRequest(codes.GET, "/a", message.Option{ID: message.RequestTag, Value: []byte{1}}),
		"unsafe-option":  newRequest(codes.GET, "/a", message.Option{ID: 30, Value: []byte{2}}),
	} {
		require.NotEqual(t, base, getRequestMatchingKey(req, remote), name)
	}
	require.NotEqual(t, getRequestMatchingKey(newRequest(codes.GET, "/a", message.Option{ID: message.RequestTag, Value: []byte{1}}), remote),
		getRequestMatchingKey(newRequest(codes.GET, "/a", message.Option{ID: message.RequestTag, Value: []byte{2}}), remote),
		"different request tags identify different operations")
	require.NotEqual(t, getRequestMatchingKey(newRequest(codes.GET, "/a", message.Option{ID: 30, Value: []byte{1}}), remote),
		getRequestMatchingKey(newRequest(codes.GET, "/a", message.Option{ID: 30, Value: []byte{2}}), remote),
		"different unsafe option values identify different operations")
	require.NotEqual(t, base, getRequestMatchingKey(newRequest(codes.GET, "/a"), &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 5684}), "remote")
}

func TestGetMessageExchangeKeyAvoidsTokenHashCollisions(t *testing.T) {
	tokenA := message.Token{0x01}
	tokenB := message.Token{0x42, 0x2f, 0xf4, 0x42, 0x2f, 0xf4, 0x42, 0xf1}
	require.Equal(t, testutil.TokenHash(tokenA), testutil.TokenHash(tokenB), "the tokens collide under the legacy CRC64 hash")

	cc := newTestClient()
	remote := &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 5683}
	makeRequest := func(code codes.Code, token message.Token, path string) *pool.Message {
		req := cc.AcquireMessage(t.Context())
		t.Cleanup(func() { cc.ReleaseMessage(req) })
		req.SetCode(code)
		req.SetToken(token)
		require.NoError(t, req.SetPath(path))
		return req
	}

	for _, code := range []codes.Code{codes.GET, codes.PUT} {
		reqA := makeRequest(code, tokenA, "/resource")
		reqB := makeRequest(code, tokenB, "/resource")
		keyA, err := getMessageExchangeKey(reqA, remote)
		require.NoError(t, err)
		keyB, err := getMessageExchangeKey(reqB, remote)
		require.NoError(t, err)
		require.NotEqual(t, keyA, keyB, "different tokens must never alias a transfer")
	}

	requestA := makeRequest(codes.PUT, tokenA, "/first")
	requestB := makeRequest(codes.PUT, tokenA, "/second")
	keyA, err := getMessageExchangeKey(requestA, remote)
	require.NoError(t, err)
	keyB, err := getMessageExchangeKey(requestB, remote)
	require.NoError(t, err)
	require.NotEqual(t, keyA, keyB, "different request identities must produce independent transfer keys")
}

// A Block2 request whose token differs from that of a stored response must not
// be served from it (RFC 7252 §5.3.1), even when the tokens collide under a
// non-cryptographic hash.
func TestBlockWiseBlock2DoesNotServeResponseOfCollidingToken(t *testing.T) {
	tokenA := message.Token{0x01}
	tokenB := message.Token{0x42, 0x2f, 0xf4, 0x42, 0x2f, 0xf4, 0x42, 0xf1}
	require.Equal(t, testutil.TokenHash(tokenA), testutil.TokenHash(tokenB))

	r := newBlock1Receiver(t, time.Minute)
	secret := bytes.Repeat([]byte("S"), 3*testBlock1Size)
	public := bytes.Repeat([]byte("P"), 3*testBlock1Size)
	get := func(token message.Token, path string, block2 *uint32) ([]byte, codes.Code) {
		req := r.cc.AcquireMessage(t.Context())
		defer r.cc.ReleaseMessage(req)
		req.SetCode(codes.GET)
		req.SetToken(token)
		req.SetType(message.Confirmable)
		require.NoError(t, req.SetPath(path))
		if block2 != nil {
			req.SetOptionUint32(message.Block2, *block2)
		}
		respMsg := r.cc.AcquireMessage(t.Context())
		respMsg.SetToken(token)
		w := responsewriter.New(respMsg, r.cc)
		defer func() { r.cc.ReleaseMessage(w.Message()) }()
		r.bw.Handle(w, req, SZX1024, 64*1024, r.remote, func(w *responsewriter.ResponseWriter[*testClient], req *pool.Message) {
			body := public
			if p, _ := req.Path(); p == "/secret" {
				body = secret
			}
			require.NoError(t, w.SetResponse(codes.Content, message.TextPlain, bytes.NewReader(body)))
		})
		var payload []byte
		if w.Message().Body() != nil {
			var err error
			payload, err = w.Message().ReadBody()
			require.NoError(t, err)
		}
		return payload, w.Message().Code()
	}

	first, code := get(tokenA, "/secret", nil)
	require.Equal(t, codes.Content, code)
	require.Equal(t, secret[:testBlock1Size], first)

	block, err := EncodeBlockOption(SZX1024, 1, false)
	require.NoError(t, err)
	next, code := get(tokenB, "/public", &block)
	require.Equal(t, codes.Content, code)
	require.Equal(t, public[testBlock1Size:2*testBlock1Size], next,
		"a request with another token must not read a stored response")
}

func (b *block1Receiver) get(token message.Token, block2 *uint32, h func(*responsewriter.ResponseWriter[*testClient], *pool.Message)) block1Block2Exchange {
	return b.getWithObserve(token, block2, false, h)
}

func (b *block1Receiver) getWithObserve(token message.Token, block2 *uint32, observe bool, h func(*responsewriter.ResponseWriter[*testClient], *pool.Message)) block1Block2Exchange {
	req := b.cc.AcquireMessage(b.t.Context())
	defer b.cc.ReleaseMessage(req)
	req.SetCode(codes.GET)
	req.SetToken(token)
	req.SetType(message.Confirmable)
	require.NoError(b.t, req.SetPath("/big"))
	if block2 != nil {
		req.SetOptionUint32(message.Block2, *block2)
	}
	if observe {
		req.SetObserve(0)
	}
	respMsg := b.cc.AcquireMessage(b.t.Context())
	respMsg.SetToken(token)
	w := responsewriter.New(respMsg, b.cc)
	defer func() { b.cc.ReleaseMessage(w.Message()) }()
	b.bw.Handle(w, req, SZX1024, 64*1024, b.remote, h)

	resp := block1Block2Exchange{code: w.Message().Code(), token: w.Message().Token()}
	require.Equal(b.t, token, resp.token)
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

func (b *block1Receiver) notify(token message.Token, body []byte) {
	msg := b.cc.AcquireMessage(b.t.Context())
	defer b.cc.ReleaseMessage(msg)
	msg.SetCode(codes.Content)
	msg.SetToken(token)
	msg.SetObserve(2)
	msg.SetBody(bytes.NewReader(body))
	require.NoError(b.t, b.bw.WriteMessage(msg, SZX1024, 64*1024, b.remote, func(*pool.Message) error { return nil }))
}

// TestBlockWiseReceiveGetBlock2ChangingToken covers GET Block2 continuations with a new
// token per block (RFC 7959 §2.4), as libcoap does: the transfer resumes from the
// stored representation, so the handler is called once and the blocks are consistent.
func TestBlockWiseReceiveGetBlock2ChangingToken(t *testing.T) {
	encode := func(num int64) *uint32 {
		v, err := EncodeBlockOption(SZX1024, num, false)
		require.NoError(t, err)
		return &v
	}
	const size = 2*testBlock1Size + 100
	newRepresentation := func(version byte) []byte {
		body := bytes.Repeat([]byte{version}, size)
		return body
	}
	type server struct {
		r       *block1Receiver
		calls   int
		version byte
		h       func(*responsewriter.ResponseWriter[*testClient], *pool.Message)
	}
	newServer := func(t *testing.T) *server {
		s := &server{r: newBlock1Receiver(t, time.Minute), version: 1}
		s.h = func(w *responsewriter.ResponseWriter[*testClient], req *pool.Message) {
			s.calls++
			require.Equal(t, codes.GET, req.Code())
			require.NoError(t, w.SetResponse(codes.Content, message.TextPlain, bytes.NewReader(newRepresentation(s.version))))
		}
		return s
	}
	fetch := func(t *testing.T, s *server, tokens []message.Token) []byte {
		resp := s.r.get(tokens[0], nil, s.h)
		require.Equal(t, codes.Content, resp.code)
		got := resp.payload
		for num := int64(1); num*testBlock1Size < size; num++ {
			resp = s.r.get(tokens[num], encode(num), s.h)
			require.Equal(t, codes.Content, resp.code, "block %v", num)
			got = append(got, resp.payload...)
		}
		return got
	}

	t.Run("changing tokens", func(t *testing.T) {
		s := newServer(t)
		first := s.r.get(message.Token{0x01}, nil, s.h)
		require.Equal(t, newRepresentation(1)[:testBlock1Size], first.payload)
		// the representation changes during the transfer, the blocks stay consistent
		s.version = 2
		got := first.payload
		for num, token := range []message.Token{{0x02}, {0x03}} {
			resp := s.r.get(token, encode(int64(num+1)), s.h)
			require.Equal(t, codes.Content, resp.code)
			got = append(got, resp.payload...)
		}
		require.Equal(t, newRepresentation(1), got)
		require.Equal(t, 1, s.calls)
		// The original token remains usable until the transfer expires.
		require.Equal(t, 1, s.r.bw.sendingMessagesCache.Length())
		s.r.bw.CheckExpirations(time.Now().Add(2 * time.Minute))
		require.Equal(t, 0, s.r.bw.sendingMessagesCache.Length())
	})

	t.Run("completed transfer is not resumed", func(t *testing.T) {
		s := newServer(t)
		require.Equal(t, newRepresentation(1), fetch(t, s, []message.Token{{0x01}, {0x02}, {0x03}}))
		require.Equal(t, 1, s.calls)
		s.version = 2
		resp := s.r.get(message.Token{0x04}, encode(1), s.h)
		require.Equal(t, newRepresentation(2)[testBlock1Size:2*testBlock1Size], resp.payload)
		require.Equal(t, 2, s.calls)
	})

	t.Run("continuation resumes the newest transfer", func(t *testing.T) {
		s := newServer(t)
		s.r.get(message.Token{0x01}, nil, s.h)
		s.version = 2
		s.r.get(message.Token{0x02}, nil, s.h)
		s.version = 3
		resp := s.r.get(message.Token{0x03}, encode(1), s.h)
		require.Equal(t, codes.Content, resp.code)
		require.Equal(t, newRepresentation(2)[testBlock1Size:2*testBlock1Size], resp.payload)
		// the older transfer is still read with the token that started it
		resp = s.r.get(message.Token{0x01}, encode(1), s.h)
		require.Equal(t, newRepresentation(1)[testBlock1Size:2*testBlock1Size], resp.payload)
		require.Equal(t, 2, s.calls)
	})

	t.Run("restart after a regenerated block completes", func(t *testing.T) {
		s := newServer(t)
		s.r.get(message.Token{0x01}, nil, s.h)
		s.r.notify(message.Token{0x10}, []byte("another resource"))
		// The notification unindexed the transfer, so this block is generated
		// again and has another ETag. A client such as libcoap then starts
		// the download again from block 0, with a new token for each request.
		s.version = 2
		s.r.get(message.Token{0x02}, encode(1), s.h)
		s.version = 3
		got := s.r.get(message.Token{0x03}, encode(0), s.h).payload
		s.version = 4
		got = append(got, s.r.get(message.Token{0x04}, encode(1), s.h).payload...)
		got = append(got, s.r.get(message.Token{0x05}, encode(2), s.h).payload...)
		require.True(t, bytes.Equal(newRepresentation(3), got), "the restarted download mixes representations")
		require.Equal(t, 3, s.calls)
		// Once the restart completed, neither it nor the transfer the client
		// gave up is resumed.
		resp := s.r.get(message.Token{0x06}, encode(1), s.h)
		require.Equal(t, newRepresentation(4)[testBlock1Size:2*testBlock1Size], resp.payload)
	})

	t.Run("notification invalidates continuation", func(t *testing.T) {
		s := newServer(t)
		s.r.get(message.Token{0x01}, nil, s.h)
		s.version = 2
		s.r.notify(message.Token{0x10}, newRepresentation(2))
		// RFC 7959 §3.4: the rest of the notification must come from the new representation
		resp := s.r.get(message.Token{0x02}, encode(1), s.h)
		require.Equal(t, newRepresentation(2)[testBlock1Size:2*testBlock1Size], resp.payload)
		require.Equal(t, 2, s.calls)
		// the original token still continues its own consistent transfer
		resp = s.r.get(message.Token{0x01}, encode(1), s.h)
		require.Equal(t, newRepresentation(1)[testBlock1Size:2*testBlock1Size], resp.payload)
	})

	t.Run("tokenless notification invalidates continuation", func(t *testing.T) {
		s := newServer(t)
		s.r.get(nil, nil, s.h)
		s.version = 2
		s.r.notify(nil, newRepresentation(2))
		resp := s.r.get(nil, encode(1), s.h)
		require.Equal(t, newRepresentation(2)[testBlock1Size:2*testBlock1Size], resp.payload)
		require.Equal(t, 2, s.calls)
	})

	for _, tokenless := range []bool{false, true} {
		t.Run(fmt.Sprintf("registration invalidates continuation/tokenless=%t", tokenless), func(t *testing.T) {
			s := newServer(t)
			oldToken := message.Token{0x01}
			continuationToken := message.Token{0x02}
			if tokenless {
				oldToken = nil
				continuationToken = nil
			}
			s.r.get(oldToken, nil, s.h)
			s.version = 2
			registration := s.r.getWithObserve(message.Token{0x10}, nil, true, func(w *responsewriter.ResponseWriter[*testClient], req *pool.Message) {
				s.h(w, req)
				w.Message().SetObserve(0)
			})
			require.Equal(t, newRepresentation(2)[:testBlock1Size], registration.payload)
			resp := s.r.get(continuationToken, encode(1), s.h)
			require.Equal(t, newRepresentation(2)[testBlock1Size:2*testBlock1Size], resp.payload)
			require.Equal(t, 3, s.calls)
			if !tokenless {
				resp = s.r.get(oldToken, encode(1), s.h)
				require.Equal(t, newRepresentation(1)[testBlock1Size:2*testBlock1Size], resp.payload)
			}
		})
	}
}

// TestBlockWiseReceivePostBlock2ZeroIsNewRequest checks that a POST with a new token and
// Block2 num 0 (early size negotiation, RFC 7959 §2.4) starts a new request instead of
// resuming the cached response of a previous matchable POST.
func TestBlockWiseReceivePostBlock2ZeroIsNewRequest(t *testing.T) {
	const responseSize = 2*testBlock1Size + 100
	r := newBlock1Receiver(t, time.Minute)
	handlerCalls := 0
	h := func(w *responsewriter.ResponseWriter[*testClient], req *pool.Message) {
		handlerCalls++
		require.Equal(t, codes.POST, req.Code())
		response := bytes.Repeat([]byte{byte(handlerCalls)}, responseSize)
		require.NoError(t, w.SetResponse(codes.Content, message.TextPlain, bytes.NewReader(response)))
	}
	block2, err := EncodeBlockOption(SZX1024, 0, false)
	require.NoError(t, err)

	first := r.post(message.Token{0x01}, nil, &block2, nil, h)
	require.Equal(t, codes.Content, first.code)
	require.Equal(t, bytes.Repeat([]byte{1}, testBlock1Size), first.payload)
	require.Equal(t, 1, handlerCalls)

	// the first response is still cached, a new request must reach the handler
	second := r.post(message.Token{0x02}, nil, &block2, nil, h)
	require.Equal(t, codes.Content, second.code)
	require.Equal(t, 2, handlerCalls)
	require.Equal(t, bytes.Repeat([]byte{2}, testBlock1Size), second.payload)
}

// TestBlockWiseReceiveBlock1ContinuationDoesNotWaitForBusyTransfer checks that matching a
// token-changed Block1 continuation does not lock other transfers, so a busy transfer
// cannot stall message processing, while a busy matching transfer is still found.
func TestBlockWiseReceiveBlock1ContinuationDoesNotWaitForBusyTransfer(t *testing.T) {
	r := newBlock1Receiver(t, time.Minute)
	r.requestTag = []byte("upload1")
	r.token = message.Token{0x01}
	require.Equal(t, codes.Continue, r.sendPayloadWithPath(0, true, bytes.Repeat([]byte{0}, testBlock1Size), "/busy").code)
	busyKey := r.exchangeKeyWithPath("/busy")
	r.token = message.Token{0x02}
	require.Equal(t, codes.Continue, r.sendPayloadWithPath(0, true, bytes.Repeat([]byte{0}, testBlock1Size), "/next").code)
	nextKey := r.exchangeKeyWithPath("/next")

	busy := r.bw.receivingMessagesCache.Load(busyKey).Data()
	require.NoError(t, acquireMessageGuard(t.Context(), busy))
	defer busy.Release(1)
	next := r.bw.receivingMessagesCache.Load(nextKey).Data()
	require.NoError(t, acquireMessageGuard(t.Context(), next))

	resolve := func(path string) blockwiseKey {
		req := r.cc.AcquireMessage(t.Context())
		defer r.cc.ReleaseMessage(req)
		req.SetCode(codes.PUT)
		req.SetToken(message.Token{0x03})
		r.setRequestTag(req)
		require.NoError(t, req.SetPath(path))
		block, err := EncodeBlockOption(SZX1024, 1, false)
		require.NoError(t, err)
		req.SetOptionUint32(message.Block1, block)
		key, err := getMessageExchangeKey(req, r.remote)
		require.NoError(t, err)
		done := make(chan blockwiseKey, 1)
		go func() {
			resolved, errR := r.bw.resolveBlock1ExchangeKey(req, r.remote, key, newRequestKeysFor(req, r.remote))
			assert.NoError(t, errR)
			done <- resolved
		}()
		select {
		case resolved := <-done:
			return resolved
		case <-time.After(time.Second):
			require.FailNow(t, "resolveBlock1ExchangeKey waits for a busy transfer")
			return blockwiseKey{}
		}
	}
	// the matching transfer is busy, e.g. still processing a retransmission
	require.Equal(t, nextKey, resolve("/next"))
	next.Release(1)
	require.Equal(t, nextKey, resolve("/next"))

	r.token = message.Token{0x03}
	resp := r.sendPayloadWithPath(1, false, bytes.Repeat([]byte{1}, testBlock1Size), "/next")
	require.Equal(t, codes.Changed, resp.code)
	require.Len(t, r.delivered, 1)
	require.Len(t, r.delivered[0], 2*testBlock1Size)
}
