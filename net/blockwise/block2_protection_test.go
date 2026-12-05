package blockwise

import (
	"bytes"
	"context"
	"net"
	"sync"
	"sync/atomic"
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

const testClientARecipientID = "client-a"

type releaseCountingTestClient struct {
	*testClient
	mu       sync.Mutex
	acquired map[*pool.Message]int
	released map[*pool.Message]int
}

func (c *releaseCountingTestClient) AcquireMessage(ctx context.Context) *pool.Message {
	msg := c.testClient.AcquireMessage(ctx)
	c.mu.Lock()
	if c.acquired == nil {
		c.acquired = make(map[*pool.Message]int)
	}
	c.acquired[msg]++
	c.mu.Unlock()
	return msg
}

func (c *releaseCountingTestClient) ReleaseMessage(msg *pool.Message) {
	c.mu.Lock()
	c.released[msg]++
	c.mu.Unlock()
	c.testClient.ReleaseMessage(msg)
}

func (b *block1Receiver) getWithRequestInfo(
	token message.Token,
	block2 *uint32,
	info *oscore.RequestInfo,
	h func(*responsewriter.ResponseWriter[*testClient], *pool.Message),
) block1Block2Exchange {
	return b.getWithRequestInfoAndObserve(token, block2, info, false, h)
}

func (b *block1Receiver) getWithRequestInfoAndObserve(
	token message.Token,
	block2 *uint32,
	info *oscore.RequestInfo,
	observe bool,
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
	if observe {
		req.SetOptionUint32(message.Observe, 0)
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
	clientA := oscore.RequestInfo{Protected: true, RecipientID: []byte(testClientARecipientID)}
	clientB := oscore.RequestInfo{Protected: true, RecipientID: []byte("client-b")}
	clientAContextA := oscore.RequestInfo{
		Protected: true, RecipientID: []byte("client"), IDContext: []byte("context-a"), IDContextSet: true,
	}
	clientAContextB := oscore.RequestInfo{
		Protected: true, RecipientID: []byte("client"), IDContext: []byte("context-b"), IDContextSet: true,
	}
	clientAContextAbsent := oscore.RequestInfo{Protected: true, RecipientID: []byte("client")}
	clientAContextEmpty := oscore.RequestInfo{Protected: true, RecipientID: []byte("client"), IDContextSet: true}

	encode := func(num int64) *uint32 {
		value, err := EncodeBlockOption(SZX1024, num, false)
		require.NoError(t, err)
		return &value
	}
	const size = 2 * testBlock1Size

	for _, tt := range []struct {
		name         string
		firstInfo    *oscore.RequestInfo
		originalInfo *oscore.RequestInfo
		info         *oscore.RequestInfo
		token        message.Token
		continues    bool
	}{
		{name: "same identity same token", info: &clientA, token: message.Token{0x01}, continues: true},
		{name: "same identity new token", info: &clientA, token: message.Token{0x02}, continues: true},
		{name: "other identity same token", info: &clientB, token: message.Token{0x01}},
		{name: "other identity new token", info: &clientB, token: message.Token{0x02}},
		{name: "plaintext same token", token: message.Token{0x01}},
		{name: "plaintext new token", token: message.Token{0x02}},
		{
			name: "same recipient different ID Context", firstInfo: &clientAContextA,
			originalInfo: &clientAContextA, info: &clientAContextB, token: message.Token{0x01},
		},
		{
			name: "same recipient different ID Context new token", firstInfo: &clientAContextA,
			originalInfo: &clientAContextA, info: &clientAContextB, token: message.Token{0x02},
		},
		{
			name: "absent versus empty ID Context", firstInfo: &clientAContextAbsent,
			originalInfo: &clientAContextAbsent, info: &clientAContextEmpty, token: message.Token{0x01},
		},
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

			firstIdentity := tt.firstInfo
			if firstIdentity == nil {
				firstIdentity = &clientA
			}
			originalIdentity := tt.originalInfo
			if originalIdentity == nil {
				originalIdentity = &clientA
			}
			first := r.getWithRequestInfo(message.Token{0x01}, nil, firstIdentity, h)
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
			resumed := r.getWithRequestInfo(message.Token{0x01}, encode(1), originalIdentity, h)
			require.Equal(t, codes.Content, resumed.code)
			require.Equal(t, bytes.Repeat([]byte{1}, testBlock1Size), resumed.payload)
			require.Len(t, served, 2)
		})
	}
}

func TestWriteMessageBlock2ContinuationUsesRequestInfoIdentity(t *testing.T) {
	r := newBlock1Receiver(t, time.Minute)
	responseToken := message.Token{0x71}
	const responseSize = 2 * testBlock1Size
	info := oscore.RequestInfo{
		Protected: true, RecipientID: []byte(testClientARecipientID),
		IDContext: []byte("context-a"), IDContextSet: true,
	}
	response := r.cc.AcquireMessage(t.Context())
	defer r.cc.ReleaseMessage(response)
	response.SetCode(codes.Content)
	response.SetToken(responseToken)
	response.SetContext(oscore.ContextWithRequestInfo(response.Context(), info))
	response.SetBody(bytes.NewReader(bytes.Repeat([]byte("A"), responseSize)))

	var firstBlock []byte
	require.NoError(t, r.bw.WriteMessage(response, SZX1024, 64*1024, r.remote,
		func(msg *pool.Message) error {
			defer r.cc.ReleaseMessage(msg)
			require.Equal(t, codes.Content, msg.Code())
			require.Equal(t, responseToken, msg.Token())
			value, getErr := msg.GetOptionUint32(message.Block2)
			require.NoError(t, getErr)
			_, num, _, decodeErr := DecodeBlockOption(value)
			require.NoError(t, decodeErr)
			require.Zero(t, num)
			var readErr error
			firstBlock, readErr = msg.ReadBody()
			return readErr
		}))
	require.Equal(t, bytes.Repeat([]byte("A"), testBlock1Size), firstBlock)

	continuation := r.cc.AcquireMessage(t.Context())
	defer r.cc.ReleaseMessage(continuation)
	continuation.SetCode(codes.GET)
	continuation.SetType(message.Confirmable)
	continuation.SetToken(responseToken)
	continuation.SetContext(oscore.ContextWithRequestInfo(continuation.Context(), info))
	require.NoError(t, continuation.SetPath("/notification"))
	block, err := EncodeBlockOption(SZX1024, 1, false)
	require.NoError(t, err)
	continuation.SetOptionUint32(message.Block2, block)
	writer := responsewriter.New(r.cc.AcquireMessage(t.Context()), r.cc)
	defer r.cc.ReleaseMessage(writer.Message())
	writer.Message().SetToken(responseToken)
	handlerCalls := 0
	r.bw.Handle(writer, continuation, SZX1024, 64*1024, r.remote,
		func(w *responsewriter.ResponseWriter[*testClient], _ *pool.Message) {
			handlerCalls++
			require.NoError(t, w.SetResponse(codes.Content, message.TextPlain,
				bytes.NewReader(bytes.Repeat([]byte("B"), responseSize))))
		})

	require.Equal(t, 0, handlerCalls, "the identity-matched Block2 continuation must use the WriteMessage transfer")
	require.Equal(t, codes.Content, writer.Message().Code())
	_, num, _, err := func() (SZX, int64, bool, error) {
		value, getErr := writer.Message().GetOptionUint32(message.Block2)
		if getErr != nil {
			return 0, 0, false, getErr
		}
		return DecodeBlockOption(value)
	}()
	require.NoError(t, err)
	require.Equal(t, int64(1), num)
	secondBlock, err := writer.Message().ReadBody()
	require.NoError(t, err)
	require.Equal(t, bytes.Repeat([]byte("A"), testBlock1Size), secondBlock)

	r.bw.sendingMessagesCache.Range(func(key uint64, element *cache.Element[*sendingMessage]) bool {
		r.bw.sendingMessagesCache.Delete(key)
		r.cc.ReleaseMessage(element.Data().Message)
		return true
	})
}

func TestWriteMessageBlock2ContinuationRegeneratesForDifferentRequestInfoIdentity(t *testing.T) {
	r := newBlock1Receiver(t, time.Minute)
	responseToken := message.Token{0x72}
	const responseSize = 2 * testBlock1Size
	clientA := oscore.RequestInfo{
		Protected: true, RecipientID: []byte(testClientARecipientID),
		IDContext: []byte("context-a"), IDContextSet: true,
	}
	clientB := oscore.RequestInfo{
		Protected: true, RecipientID: []byte(testClientARecipientID),
		IDContext: []byte("context-b"), IDContextSet: true,
	}
	response := r.cc.AcquireMessage(t.Context())
	defer r.cc.ReleaseMessage(response)
	response.SetCode(codes.Content)
	response.SetToken(responseToken)
	response.SetContext(oscore.ContextWithRequestInfo(response.Context(), clientA))
	response.SetBody(bytes.NewReader(bytes.Repeat([]byte("A"), responseSize)))
	require.NoError(t, r.bw.WriteMessage(response, SZX1024, 64*1024, r.remote,
		func(*pool.Message) error { return nil }))

	block, err := EncodeBlockOption(SZX1024, 1, false)
	require.NoError(t, err)
	var handlerCalls int
	handler := func(w *responsewriter.ResponseWriter[*testClient], _ *pool.Message) {
		handlerCalls++
		require.NoError(t, w.SetResponse(codes.Content, message.TextPlain,
			bytes.NewReader(bytes.Repeat([]byte("B"), responseSize))))
	}
	foreign := r.getWithRequestInfo(responseToken, &block, &clientB, handler)
	require.Equal(t, codes.Content, foreign.code)
	require.Equal(t, bytes.Repeat([]byte("B"), testBlock1Size), foreign.payload,
		"a different ID Context must not receive the cached response body")
	require.Equal(t, 1, handlerCalls)

	resumed := r.getWithRequestInfo(responseToken, &block, &clientA, handler)
	require.Equal(t, codes.Content, resumed.code)
	require.Equal(t, bytes.Repeat([]byte("A"), testBlock1Size), resumed.payload,
		"the original identity's cached representation must remain available")
	require.Equal(t, 1, handlerCalls)

	r.bw.sendingMessagesCache.Range(func(key uint64, element *cache.Element[*sendingMessage]) bool {
		r.bw.sendingMessagesCache.Delete(key)
		r.cc.ReleaseMessage(element.Data().Message)
		return true
	})
}

func TestWriteMessageObserveNotificationIsNotRetainedAsBlock2Transfer(t *testing.T) {
	r := newBlock1Receiver(t, time.Minute)
	responseToken := message.Token{0x73}
	const responseSize = 2 * testBlock1Size
	clientA := oscore.RequestInfo{Protected: true, RecipientID: []byte(testClientARecipientID)}
	notification := r.cc.AcquireMessage(t.Context())
	defer r.cc.ReleaseMessage(notification)
	notification.SetCode(codes.Content)
	notification.SetToken(responseToken)
	notification.SetObserve(1)
	notification.SetContext(oscore.ContextWithRequestInfo(notification.Context(), clientA))
	notification.SetBody(bytes.NewReader(bytes.Repeat([]byte("A"), responseSize)))
	require.NoError(t, r.bw.WriteMessage(notification, SZX1024, 64*1024, r.remote,
		func(msg *pool.Message) error {
			defer r.cc.ReleaseMessage(msg)
			require.Equal(t, codes.Content, msg.Code())
			require.True(t, msg.HasOption(message.Block2), "large notification is sent as a Block2 first block")
			value, err := msg.GetOptionUint32(message.Block2)
			require.NoError(t, err)
			_, num, more, err := DecodeBlockOption(value)
			require.NoError(t, err)
			require.Zero(t, num)
			require.True(t, more)
			return nil
		}))

	exchangeKey, err := getExchangeKey(responseToken, r.remote)
	require.NoError(t, err)
	require.Nil(t, r.bw.sendingMessagesCache.Load(scopeExchangeKeyToIdentity(exchangeKey,
		blockProtectionIdentityFromRequestInfo(clientA))),
		"WriteMessage Observe notifications must not be retained as Block2 transfers")
}

func TestWriteMessageObserveNotificationKeepsUnrelatedFetchBlock2Transfer(t *testing.T) {
	r := newBlock1Receiver(t, time.Minute)
	const responseSize = 2*testBlock1Size + 100
	responseBody := bytes.Repeat([]byte("A"), responseSize)
	handlerCalls := 0
	fetch := func(block *uint32) []byte {
		req := r.cc.AcquireMessage(t.Context())
		defer r.cc.ReleaseMessage(req)
		req.SetCode(codes.FETCH)
		require.NoError(t, req.SetPath("/records"))
		if block == nil {
			req.SetBody(bytes.NewReader([]byte("bob")))
		} else {
			req.SetOptionUint32(message.Block2, *block)
		}

		w := responsewriter.New(r.cc.AcquireMessage(t.Context()), r.cc)
		defer func() { r.cc.ReleaseMessage(w.Message()) }()
		r.bw.Handle(w, req, SZX1024, 64*1024, r.remote, func(w *responsewriter.ResponseWriter[*testClient], request *pool.Message) {
			handlerCalls++
			body, err := request.ReadBody()
			require.NoError(t, err)
			require.Equal(t, []byte("bob"), body)
			require.NoError(t, w.SetResponse(codes.Content, message.TextPlain, bytes.NewReader(responseBody)))
		})
		require.Equal(t, codes.Content, w.Message().Code())
		body, err := w.Message().ReadBody()
		require.NoError(t, err)
		return body
	}

	require.Equal(t, responseBody[:testBlock1Size], fetch(nil))

	notification := r.cc.AcquireMessage(t.Context())
	defer r.cc.ReleaseMessage(notification)
	notification.SetCode(codes.Content)
	notification.SetToken(message.Token{0x74})
	require.NoError(t, notification.SetPath("/scratch"))
	notification.SetObserve(1)
	notification.SetBody(bytes.NewReader([]byte("update")))
	require.NoError(t, r.bw.WriteMessage(notification, SZX1024, 64*1024, r.remote,
		func(msg *pool.Message) error {
			r.cc.ReleaseMessage(msg)
			return nil
		}))

	block, err := EncodeBlockOption(SZX1024, 1, false)
	require.NoError(t, err)
	require.Equal(t, responseBody[testBlock1Size:2*testBlock1Size], fetch(&block))
	require.Equal(t, 1, handlerCalls, "the notification must not rerun the unrelated FETCH handler")
}

func TestWriteMessageObserveNotificationSupersedesFetchObserveBlock2Transfer(t *testing.T) {
	r := newBlock1Receiver(t, time.Minute)
	observationToken := message.Token{0x01}
	const responseSize = 3 * testBlock1Size
	handlerCalls := 0
	handler := func(w *responsewriter.ResponseWriter[*testClient], _ *pool.Message) {
		handlerCalls++
		require.NoError(t, w.SetResponse(codes.Content, message.TextPlain,
			bytes.NewReader(bytes.Repeat([]byte("A"), responseSize))))
		w.Message().SetObserve(1)
	}
	fetch := func(token message.Token, block2 *uint32) block1Block2Exchange {
		req := r.cc.AcquireMessage(t.Context())
		defer r.cc.ReleaseMessage(req)
		req.SetCode(codes.FETCH)
		req.SetToken(token)
		require.NoError(t, req.SetPath("/fetch"))
		req.SetContentFormat(message.AppJSON)
		req.SetObserve(0)
		if block2 == nil {
			req.SetBody(bytes.NewReader([]byte("query")))
		} else {
			req.SetOptionUint32(message.Block2, *block2)
		}
		resp := r.cc.AcquireMessage(t.Context())
		resp.SetToken(token)
		w := responsewriter.New(resp, r.cc)
		defer func() { r.cc.ReleaseMessage(w.Message()) }()
		r.bw.Handle(w, req, SZX1024, 64*1024, r.remote, handler)
		var body []byte
		if w.Message().Body() != nil {
			var err error
			body, err = w.Message().ReadBody()
			require.NoError(t, err)
		}
		return block1Block2Exchange{code: w.Message().Code(), payload: body}
	}

	first := fetch(observationToken, nil)
	require.Equal(t, codes.Content, first.code)
	require.Equal(t, bytes.Repeat([]byte("A"), testBlock1Size), first.payload)

	notification := r.cc.AcquireMessage(t.Context())
	defer r.cc.ReleaseMessage(notification)
	notification.SetCode(codes.Content)
	notification.SetToken(observationToken)
	notification.SetObserve(2)
	notification.SetBody(bytes.NewReader(bytes.Repeat([]byte("B"), responseSize)))
	require.NoError(t, r.bw.WriteMessage(notification, SZX1024, 64*1024, r.remote,
		func(msg *pool.Message) error {
			r.cc.ReleaseMessage(msg)
			return nil
		}))

	block, err := EncodeBlockOption(SZX1024, 1, false)
	require.NoError(t, err)
	for _, token := range []message.Token{observationToken, {0x02}} {
		resumed := fetch(token, &block)
		require.False(t, bytes.Equal(bytes.Repeat([]byte("A"), testBlock1Size), resumed.payload),
			"a block of the superseded representation must not be served after a newer notification")
		require.Equal(t, codes.RequestEntityIncomplete, resumed.code)
	}
	require.Equal(t, 1, handlerCalls)
}

func TestGetSendingMessageCodeRejectsMismatchedIdentity(t *testing.T) {
	cc := newTestClient()
	bw := New(cc, time.Minute, func(error) {}, nil)
	clientA := oscore.RequestInfo{Protected: true, RecipientID: []byte(testClientARecipientID)}
	clientB := oscore.RequestInfo{Protected: true, RecipientID: []byte("client-b")}
	requestA := requestWithInfo(t, cc, message.Token{0x74}, &clientA)
	defer cc.ReleaseMessage(requestA)
	requestB := requestWithInfo(t, cc, message.Token{0x74}, &clientB)
	defer cc.ReleaseMessage(requestB)
	key := uint64(0x1234)
	stored := cc.AcquireMessage(t.Context())
	defer cc.ReleaseMessage(stored)
	stored.SetCode(codes.Content)
	sending := newSendingMessage(stored)
	sending.identity = blockProtectionIdentityFor(requestA)
	_, loaded := bw.sendingMessagesCache.LoadOrStore(key, cache.NewElement(sending, time.Now().Add(time.Minute), nil))
	require.False(t, loaded)
	defer bw.sendingMessagesCache.Delete(key)

	_, exists := bw.getSendingMessageCode(key, blockProtectionIdentityFor(requestB))
	require.False(t, exists, "a different identity must not match the cached sending transfer")
	_, exists = bw.getSendingMessageCode(key, blockProtectionIdentityFor(requestA))
	require.True(t, exists, "the owner identity can still match its cached sending transfer")
}

func TestBlock2RawOSCOREContinuationIgnoresPartialIV(t *testing.T) {
	cc := newTestClient()
	bw := New(cc, time.Minute, func(error) {}, nil)
	remote := &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 5683}
	makeOption := func(partialIV byte) []byte {
		value, err := (oscore.OptionValue{
			PartialIV: []byte{partialIV}, SenderID: []byte("client"), SenderIDSet: true,
			IDContext: []byte{}, IDContextSet: true,
		}).MarshalBinary()
		require.NoError(t, err)
		return value
	}
	calls := 0
	handler := func(w *responsewriter.ResponseWriter[*testClient], _ *pool.Message) {
		calls++
		require.NoError(t, w.SetResponse(codes.Content, message.TextPlain,
			bytes.NewReader(bytes.Repeat([]byte("A"), 2*testBlock1Size))))
	}
	send := func(token message.Token, block2 *uint32, partialIV byte) block1Block2Exchange {
		req := cc.AcquireMessage(t.Context())
		defer cc.ReleaseMessage(req)
		req.SetCode(codes.GET)
		req.SetType(message.Confirmable)
		req.SetToken(token)
		require.NoError(t, req.SetPath("/raw-oscore"))
		req.SetOptionBytes(message.OSCORE, makeOption(partialIV))
		if block2 != nil {
			req.SetOptionUint32(message.Block2, *block2)
		}
		w := responsewriter.New(cc.AcquireMessage(t.Context()), cc)
		defer func() { cc.ReleaseMessage(w.Message()) }()
		bw.Handle(w, req, SZX1024, 64*1024, remote, handler)
		body, err := w.Message().ReadBody()
		require.NoError(t, err)
		return block1Block2Exchange{code: w.Message().Code(), payload: body}
	}
	first := send(message.Token{0x01}, nil, 1)
	require.Equal(t, codes.Content, first.code)
	require.Equal(t, bytes.Repeat([]byte("A"), testBlock1Size), first.payload)
	block, err := EncodeBlockOption(SZX1024, 1, false)
	require.NoError(t, err)
	second := send(message.Token{0x02}, &block, 2)
	require.Equal(t, codes.Content, second.code)
	require.Equal(t, bytes.Repeat([]byte("A"), testBlock1Size), second.payload)
	require.Equal(t, 1, calls, "Partial IV changes must not break same-identity continuation matching")
}

func TestBlock2RawOSCOREOptionWithoutRequestInfoIsolatesIdentities(t *testing.T) {
	cc := newTestClient()
	bw := New(cc, time.Minute, func(error) {}, nil)
	remote := &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 5683}
	makeOption := func(senderID string, partialIV byte) []byte {
		value, err := (oscore.OptionValue{
			PartialIV: []byte{partialIV}, SenderID: []byte(senderID), SenderIDSet: true,
			IDContext: []byte("ctx"), IDContextSet: true,
		}).MarshalBinary()
		require.NoError(t, err)
		return value
	}
	calls := 0
	handler := func(w *responsewriter.ResponseWriter[*testClient], r *pool.Message) {
		calls++
		identity := blockProtectionIdentityFor(r)
		value := byte('A')
		if identity.recipientID == "clientB" {
			value = 'B'
		}
		require.NoError(t, w.SetResponse(codes.Content, message.TextPlain,
			bytes.NewReader(bytes.Repeat([]byte{value}, 2*testBlock1Size))))
	}
	send := func(token message.Token, block2 *uint32, senderID string, partialIV byte) block1Block2Exchange {
		req := cc.AcquireMessage(t.Context())
		defer cc.ReleaseMessage(req)
		req.SetCode(codes.GET)
		req.SetType(message.Confirmable)
		req.SetToken(token)
		require.NoError(t, req.SetPath("/raw-oscore-identities"))
		req.SetOptionBytes(message.OSCORE, makeOption(senderID, partialIV))
		if block2 != nil {
			req.SetOptionUint32(message.Block2, *block2)
		}
		w := responsewriter.New(cc.AcquireMessage(t.Context()), cc)
		defer func() { cc.ReleaseMessage(w.Message()) }()
		bw.Handle(w, req, SZX1024, 64*1024, remote, handler)
		body, err := w.Message().ReadBody()
		require.NoError(t, err)
		return block1Block2Exchange{code: w.Message().Code(), payload: body}
	}
	first := send(message.Token{0x01}, nil, "clientA", 1)
	require.Equal(t, codes.Content, first.code)
	require.Equal(t, bytes.Repeat([]byte("A"), testBlock1Size), first.payload)
	block, err := EncodeBlockOption(SZX1024, 1, false)
	require.NoError(t, err)
	foreign := send(message.Token{0x02}, &block, "clientB", 2)
	require.Equal(t, codes.Content, foreign.code)
	require.Equal(t, bytes.Repeat([]byte("B"), testBlock1Size), foreign.payload)
	resumed := send(message.Token{0x03}, &block, "clientA", 3)
	require.Equal(t, codes.Content, resumed.code)
	require.Equal(t, bytes.Repeat([]byte("A"), testBlock1Size), resumed.payload)
	require.Equal(t, 2, calls, "raw OSCORE identities without RequestInfo must remain isolated")
}

func TestBlock2ConcurrentTransfersRemainScopedToOSCOREIdentity(t *testing.T) {
	const clientBRecipientID = "client-b"
	cc := newTestClient()
	bw := New(cc, time.Minute, func(error) {}, nil)
	remote := &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 5683}
	clientA := oscore.RequestInfo{Protected: true, RecipientID: []byte(testClientARecipientID)}
	clientB := oscore.RequestInfo{Protected: true, RecipientID: []byte(clientBRecipientID)}
	var handlerCalls int
	handlerCallsByIdentity := make(map[string]int)
	handler := func(w *responsewriter.ResponseWriter[*testClient], r *pool.Message) {
		handlerCalls++
		info, ok := oscore.RequestInfoFromContext(r.Context())
		require.True(t, ok)
		handlerCallsByIdentity[string(info.RecipientID)]++
		value := byte('A')
		if string(info.RecipientID) == clientBRecipientID {
			value = 'B'
		}
		require.NoError(t, w.SetResponse(codes.Content, message.TextPlain,
			bytes.NewReader(bytes.Repeat([]byte{value}, 3*testBlock1Size))))
	}
	send := func(token message.Token, block2 *uint32, info oscore.RequestInfo) block1Block2Exchange {
		req := cc.AcquireMessage(t.Context())
		defer cc.ReleaseMessage(req)
		req.SetCode(codes.GET)
		req.SetType(message.Confirmable)
		req.SetToken(token)
		require.NoError(t, req.SetPath("/shared"))
		req.SetContext(oscore.ContextWithRequestInfo(req.Context(), info))
		if block2 != nil {
			req.SetOptionUint32(message.Block2, *block2)
		}
		w := responsewriter.New(cc.AcquireMessage(t.Context()), cc)
		defer func() { cc.ReleaseMessage(w.Message()) }()
		bw.Handle(w, req, SZX1024, 64*1024, remote, handler)
		body, err := w.Message().ReadBody()
		require.NoError(t, err)
		return block1Block2Exchange{code: w.Message().Code(), token: w.Message().Token(), payload: body}
	}
	block1, err := EncodeBlockOption(SZX1024, 1, false)
	require.NoError(t, err)
	block2, err := EncodeBlockOption(SZX1024, 2, false)
	require.NoError(t, err)

	firstA := send(message.Token{0x01}, nil, clientA)
	firstB := send(message.Token{0x01}, nil, clientB)
	require.Equal(t, bytes.Repeat([]byte("A"), testBlock1Size), firstA.payload)
	require.Equal(t, bytes.Repeat([]byte("B"), testBlock1Size), firstB.payload)
	require.Equal(t, 2, handlerCalls)
	require.Equal(t, 1, handlerCallsByIdentity["client-b"])

	nextA := send(message.Token{0x01}, &block1, clientA)
	nextB := send(message.Token{0x01}, &block1, clientB)
	require.Equal(t, bytes.Repeat([]byte("A"), testBlock1Size), nextA.payload)
	require.Equal(t, bytes.Repeat([]byte("B"), testBlock1Size), nextB.payload)
	require.Equal(t, 2, handlerCalls, "continuations should use their own cached representations")

	lastA := send(message.Token{0x01}, &block2, clientA)
	lastB := send(message.Token{0x01}, &block2, clientB)
	require.Equal(t, bytes.Repeat([]byte("A"), testBlock1Size), lastA.payload)
	require.Equal(t, bytes.Repeat([]byte("B"), testBlock1Size), lastB.payload)
	require.Equal(t, 2, handlerCalls, "identity B must store and complete its same-token transfer without re-entering the handler")
	require.Equal(t, 1, handlerCallsByIdentity["client-b"], "identity B's handler should run exactly once")
}

func TestBlock2ConcurrentInitialResponsesDoNotReplaceAnotherIdentity(t *testing.T) {
	const clientBRecipientID = "client-b"
	cc := newTestClient()
	bw := New(cc, time.Minute, func(error) {}, nil)
	remote := &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 5683}
	identities := []oscore.RequestInfo{
		{Protected: true, RecipientID: []byte(testClientARecipientID)},
		{Protected: true, RecipientID: []byte(clientBRecipientID)},
	}
	entered := make(chan struct{}, len(identities))
	release := make(chan struct{})
	var releaseOnce sync.Once
	defer releaseOnce.Do(func() { close(release) })
	var handlerCalls atomic.Int32
	handler := func(w *responsewriter.ResponseWriter[*testClient], r *pool.Message) {
		call := handlerCalls.Add(1)
		info, ok := oscore.RequestInfoFromContext(r.Context())
		require.True(t, ok)
		value := byte('A')
		if string(info.RecipientID) == clientBRecipientID {
			value = 'B'
		}
		if call <= int32(len(identities)) {
			entered <- struct{}{}
			<-release
		}
		require.NoError(t, w.SetResponse(codes.Content, message.TextPlain,
			bytes.NewReader(bytes.Repeat([]byte{value}, 2*testBlock1Size))))
	}
	type result struct {
		code    codes.Code
		want    byte
		payload []byte
		err     error
	}
	results := make(chan result, len(identities))
	for _, info := range identities {
		info := info
		go func() {
			token := message.Token{0x01}
			want := byte('A')
			if string(info.RecipientID) == clientBRecipientID {
				want = 'B'
			}
			req := cc.AcquireMessage(t.Context())
			defer cc.ReleaseMessage(req)
			req.SetCode(codes.GET)
			req.SetType(message.Confirmable)
			req.SetToken(token)
			if err := req.SetPath("/shared"); err != nil {
				results <- result{want: want, err: err}
				return
			}
			req.SetContext(oscore.ContextWithRequestInfo(req.Context(), info))
			w := responsewriter.New(cc.AcquireMessage(t.Context()), cc)
			defer func() { cc.ReleaseMessage(w.Message()) }()
			w.Message().SetToken(token)
			bw.Handle(w, req, SZX1024, 64*1024, remote, handler)
			payload, err := w.Message().ReadBody()
			if err != nil {
				results <- result{code: codes.Empty, want: want, err: err}
			} else {
				results <- result{code: w.Message().Code(), want: want, payload: payload}
			}
		}()
	}
	for range identities {
		select {
		case <-entered:
		case <-time.After(5 * time.Second):
			t.Fatal("concurrent initial requests did not both reach the handler")
		}
	}
	releaseOnce.Do(func() { close(release) })

	for range identities {
		got := <-results
		require.NoError(t, got.err)
		require.Equal(t, codes.Content, got.code)
		require.Equal(t, bytes.Repeat([]byte{got.want}, testBlock1Size), got.payload)
	}
	require.LessOrEqual(t, handlerCalls.Load(), int32(3))

	block, err := EncodeBlockOption(SZX1024, 1, false)
	require.NoError(t, err)
	for i, info := range identities {
		func() {
			req := cc.AcquireMessage(t.Context())
			defer cc.ReleaseMessage(req)
			req.SetCode(codes.GET)
			req.SetType(message.Confirmable)
			req.SetToken(message.Token{byte(i + 2)})
			require.NoError(t, req.SetPath("/shared"))
			req.SetContext(oscore.ContextWithRequestInfo(req.Context(), info))
			req.SetOptionUint32(message.Block2, block)
			w := responsewriter.New(cc.AcquireMessage(t.Context()), cc)
			defer func() { cc.ReleaseMessage(w.Message()) }()
			w.Message().SetToken(req.Token())
			bw.Handle(w, req, SZX1024, 64*1024, remote, handler)
			payload, readErr := w.Message().ReadBody()
			require.NoError(t, readErr)
			expected := byte('A' + i)
			require.Equal(t, bytes.Repeat([]byte{expected}, testBlock1Size), payload,
				"an identity can only continue its own cached representation or regenerate its own")
		}()
	}
}

func TestBlock2FetchObserveContinuationRejectsDifferentIdentity(t *testing.T) {
	cc := newTestClient()
	bw := New(cc, time.Minute, func(error) {}, nil)
	remote := &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 5683}
	clientA := oscore.RequestInfo{Protected: true, RecipientID: []byte(testClientARecipientID)}
	clientB := oscore.RequestInfo{Protected: true, RecipientID: []byte("client-b")}
	var handlerCalls int
	handler := func(w *responsewriter.ResponseWriter[*testClient], _ *pool.Message) {
		handlerCalls++
		require.NoError(t, w.SetResponse(codes.Content, message.TextPlain,
			bytes.NewReader(bytes.Repeat([]byte("A"), 3*testBlock1Size))))
		w.Message().SetOptionUint32(message.Observe, 1)
	}
	send := func(token message.Token, block2 *uint32, info oscore.RequestInfo, initial bool) block1Block2Exchange {
		req := cc.AcquireMessage(t.Context())
		defer cc.ReleaseMessage(req)
		req.SetCode(codes.FETCH)
		req.SetType(message.Confirmable)
		req.SetToken(token)
		require.NoError(t, req.SetPath("/fetch"))
		req.SetContentFormat(message.AppJSON)
		req.SetContext(oscore.ContextWithRequestInfo(req.Context(), info))
		if initial {
			req.SetOptionUint32(message.Observe, 0)
			req.SetBody(bytes.NewReader([]byte("query")))
		} else {
			req.SetOptionUint32(message.Observe, 0)
			req.SetOptionUint32(message.Block2, *block2)
		}
		w := responsewriter.New(cc.AcquireMessage(t.Context()), cc)
		defer func() { cc.ReleaseMessage(w.Message()) }()
		bw.Handle(w, req, SZX1024, 64*1024, remote, handler)
		var body []byte
		if w.Message().Body() != nil {
			var err error
			body, err = w.Message().ReadBody()
			require.NoError(t, err)
		}
		return block1Block2Exchange{code: w.Message().Code(), token: w.Message().Token(), payload: body}
	}
	block1, err := EncodeBlockOption(SZX1024, 1, false)
	require.NoError(t, err)

	first := send(message.Token{0x01}, nil, clientA, true)
	require.Equal(t, codes.Content, first.code)
	require.Equal(t, bytes.Repeat([]byte("A"), testBlock1Size), first.payload)
	require.Equal(t, 1, handlerCalls)

	foreign := send(message.Token{0x02}, &block1, clientB, false)
	require.Equal(t, codes.RequestEntityIncomplete, foreign.code)
	require.NotEqual(t, first.payload, foreign.payload)
	require.Equal(t, 1, handlerCalls, "foreign FETCH continuation must not reach the handler")

	resumed := send(message.Token{0x03}, &block1, clientA, false)
	require.Equal(t, codes.Content, resumed.code)
	require.Equal(t, first.payload, resumed.payload)
	require.Equal(t, 1, handlerCalls, "the original FETCH Observe representation must remain resumable")
}

func TestBlock2GetObserveContinuationStillRegenerates(t *testing.T) {
	r := newBlock1Receiver(t, time.Minute)
	clientA := oscore.RequestInfo{Protected: true, RecipientID: []byte(testClientARecipientID)}
	clientB := oscore.RequestInfo{Protected: true, RecipientID: []byte("client-b")}
	calls := 0
	handler := func(w *responsewriter.ResponseWriter[*testClient], _ *pool.Message) {
		calls++
		body := bytes.Repeat([]byte{byte('A' + calls - 1)}, 2*testBlock1Size)
		require.NoError(t, w.SetResponse(codes.Content, message.TextPlain, bytes.NewReader(body)))
		w.Message().SetOptionUint32(message.Observe, uint32(calls))
	}
	first := r.getWithRequestInfoAndObserve(message.Token{0x01}, nil, &clientA, true, handler)
	require.Equal(t, bytes.Repeat([]byte("A"), testBlock1Size), first.payload)

	block, err := EncodeBlockOption(SZX1024, 1, false)
	require.NoError(t, err)
	second := r.getWithRequestInfoAndObserve(message.Token{0x02}, &block, &clientB, false, handler)
	require.Equal(t, codes.Content, second.code)
	require.Equal(t, bytes.Repeat([]byte("B"), testBlock1Size), second.payload,
		"GET Observe continuation should regenerate rather than reuse a cached notification")
	require.Equal(t, 2, calls)
}

// TestBlock2IdentityReadBeforeHandlerOwnsRequest checks that the protection
// identity stored with a transfer is read from the request before the handler
// runs. A handler may release and reuse the request it was given, so anything
// read from it afterwards can belong to an unrelated message.
func TestBlock2IdentityReadBeforeHandlerOwnsRequest(t *testing.T) {
	clientA := oscore.RequestInfo{Protected: true, RecipientID: []byte(testClientARecipientID)}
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
func TestBlock2ContinuationRechecksIdentityAfterReload(t *testing.T) {
	clientA := oscore.RequestInfo{Protected: true, RecipientID: []byte(testClientARecipientID)}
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
			identityRequest := requestWithInfo(t, cli, token, &clientA)
			sending.identity = blockProtectionIdentityFor(identityRequest)
			defer cli.ReleaseMessage(identityRequest)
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

func TestBlock2StartSendingMessageRejectsUnregenerableIdentityCollision(t *testing.T) {
	cc := newTestClient()
	bw := New(cc, time.Hour, func(error) {}, nil)
	remote := &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 5683}
	token := message.Token{0x01}
	block, err := EncodeBlockOption(SZX1024, 0, true)
	require.NoError(t, err)
	identityA := blockProtectionIdentity{
		protected: true, identityKnown: true, senderIDSet: true,
		recipientID: testClientARecipientID,
	}
	identityB := blockProtectionIdentity{
		protected: true, identityKnown: true, senderIDSet: true,
		recipientID: "client-b",
	}

	for _, test := range []struct {
		name      string
		code      codes.Code
		wantError bool
	}{
		{name: "POST is not safely regenerable", code: codes.POST, wantError: true},
		{name: "FETCH is not safely regenerable", code: codes.FETCH, wantError: true},
		{name: "PUT is not safely regenerable", code: codes.PUT, wantError: true},
		{name: "GET can regenerate", code: codes.GET},
		{name: "DELETE can regenerate", code: codes.DELETE},
	} {
		t.Run(test.name, func(t *testing.T) {
			existingResponse := cc.AcquireMessage(t.Context())
			existingResponse.SetCode(codes.Content)
			existingResponse.SetToken(token)
			existingResponse.SetBody(bytes.NewReader(bytes.Repeat([]byte("A"), 2*testBlock1Size)))
			existingSending := newSendingMessage(existingResponse)
			existingSending.identity = identityA
			exchangeKey := uint64(test.code)
			entry := cache.NewElement(existingSending, time.Now().Add(time.Hour), nil)
			_, loaded := bw.sendingMessagesCache.LoadOrStore(exchangeKey, entry)
			require.False(t, loaded)
			defer func() {
				bw.sendingMessagesCache.Delete(exchangeKey)
				cc.ReleaseMessage(existingResponse)
			}()

			response := cc.AcquireMessage(t.Context())
			response.SetCode(codes.Content)
			response.SetToken(token)
			response.SetBody(bytes.NewReader(bytes.Repeat([]byte("B"), 2*testBlock1Size)))
			writer := responsewriter.New(response, cc)
			defer cc.ReleaseMessage(writer.Message())

			err := bw.startSendingMessage(writer, SZX1024, 64*1024, block, exchangeKey,
				sendingMatch{
					code: test.code, endpoint: remote.String(), identity: identityB,
				})
			if test.wantError {
				require.ErrorIs(t, err, ErrBlock2TransferIdentityMismatch)
			} else {
				require.NoError(t, err)
			}
			require.Same(t, entry, bw.sendingMessagesCache.Load(exchangeKey),
				"identity collision must not replace or remove the existing transfer")
		})
	}
}

func TestBlock2BodyMethodContinuationRejectsForeignIdentity(t *testing.T) {
	cc := newTestClient()
	bw := New(cc, time.Hour, func(error) {}, nil)
	token := message.Token{0x01}
	block, err := EncodeBlockOption(SZX1024, 1, false)
	require.NoError(t, err)
	requestBlock, err := EncodeBlockOption(SZX1024, 1, false)
	require.NoError(t, err)

	identityA := blockProtectionIdentity{
		protected: true, identityKnown: true, senderIDSet: true,
		recipientID: testClientARecipientID,
	}
	identityB := blockProtectionIdentity{
		protected: true, identityKnown: true, senderIDSet: true,
		recipientID: "client-b",
	}

	for _, test := range []struct {
		name string
		code codes.Code
	}{
		{name: "POST", code: codes.POST},
		{name: "PUT", code: codes.PUT},
		{name: "FETCH", code: codes.FETCH},
		{name: "PATCH", code: codes.PATCH},
	} {
		t.Run(test.name, func(t *testing.T) {
			existingResponse := cc.AcquireMessage(t.Context())
			existingResponse.SetCode(codes.Content)
			existingResponse.SetToken(token)
			existingResponse.SetBody(bytes.NewReader(bytes.Repeat([]byte("A"), 2*testBlock1Size)))
			existingSending := newSendingMessage(existingResponse)
			existingSending.identity = identityA
			exchangeKey := uint64(test.code)
			entry := cache.NewElement(existingSending, time.Now().Add(time.Hour), nil)
			_, loaded := bw.sendingMessagesCache.LoadOrStore(exchangeKey, entry)
			require.False(t, loaded)
			defer func() {
				bw.sendingMessagesCache.Delete(exchangeKey)
				cc.ReleaseMessage(existingResponse)
			}()

			request := cc.AcquireMessage(t.Context())
			defer cc.ReleaseMessage(request)
			request.SetCode(test.code)
			request.SetToken(token)
			request.SetOptionUint32(message.Block2, block)
			request.SetOptionUint32(message.Block1, requestBlock)
			request.SetContext(oscore.ContextWithRequestInfo(request.Context(), oscore.RequestInfo{
				Protected: true, RecipientID: []byte("client-b"),
			}))

			writer := responsewriter.New(cc.AcquireMessage(t.Context()), cc)
			defer cc.ReleaseMessage(writer.Message())

			_, element, err := bw.continueSendingMessage(
				writer, request, SZX1024, 64*1024, test.code, exchangeKey, identityB,
			)
			require.ErrorIs(t, err, ErrBlock2TransferIdentityMismatch)
			require.Nil(t, element)
			require.Same(t, entry, bw.sendingMessagesCache.Load(exchangeKey),
				"foreign continuation must not replace or delete the original transfer")
		})
	}
}

func TestBlock2BodyMethodIdentityCollisionReturnsIncomplete(t *testing.T) {
	cc := &releaseCountingTestClient{testClient: newTestClient(), released: make(map[*pool.Message]int)}
	remote := &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 5683}
	token := message.Token{0x01}
	identityA := blockProtectionIdentity{
		protected: true, identityKnown: true, senderIDSet: true,
		recipientID: testClientARecipientID,
	}
	identityBInfo := oscore.RequestInfo{Protected: true, RecipientID: []byte("client-b")}

	for _, code := range []codes.Code{codes.POST, codes.PUT, codes.FETCH, codes.PATCH} {
		t.Run(code.String(), func(t *testing.T) {
			defer func() {
				cc.mu.Lock()
				acquired := make(map[*pool.Message]int, len(cc.acquired))
				released := make(map[*pool.Message]int, len(cc.released))
				for msg, count := range cc.acquired {
					acquired[msg] = count
				}
				for msg, count := range cc.released {
					released[msg] = count
				}
				cc.mu.Unlock()
				for msg, count := range acquired {
					require.Equal(t, count, released[msg], "message %p must be released once per acquisition", msg)
				}
			}()
			var reported []error
			bw := New(cc, time.Hour, func(err error) { reported = append(reported, err) }, nil)
			request := cc.AcquireMessage(t.Context())
			defer cc.ReleaseMessage(request)
			request.SetCode(code)
			request.SetToken(token)
			request.SetBody(bytes.NewReader([]byte("request payload")))
			request.SetContext(oscore.ContextWithRequestInfo(request.Context(), identityBInfo))
			exchangeKey, err := getMessageExchangeKey(request, remote)
			require.NoError(t, err)
			exchangeKey = scopeExchangeKeyToIdentity(exchangeKey, blockProtectionIdentityFor(request))

			existingResponse := cc.AcquireMessage(t.Context())
			existingResponse.SetCode(codes.Content)
			existingResponse.SetToken(token)
			existingResponse.SetBody(bytes.NewReader(bytes.Repeat([]byte("A"), 2*testBlock1Size)))
			existingSending := newSendingMessage(existingResponse)
			existingSending.identity = identityA
			entry := cache.NewElement(existingSending, time.Now().Add(time.Hour), nil)
			_, loaded := bw.sendingMessagesCache.LoadOrStore(exchangeKey, entry)
			require.False(t, loaded)
			defer func() {
				bw.sendingMessagesCache.Delete(exchangeKey)
				cc.ReleaseMessage(existingResponse)
			}()

			writer := responsewriter.New(cc.AcquireMessage(t.Context()), cc)
			defer func() { cc.ReleaseMessage(writer.Message()) }()
			handlerCalls := 0
			bw.Handle(writer, request, SZX1024, 64*1024, remote,
				func(w *responsewriter.ResponseWriter[*releaseCountingTestClient], _ *pool.Message) {
					handlerCalls++
					require.NoError(t, w.SetResponse(codes.Content, message.TextPlain,
						bytes.NewReader(bytes.Repeat([]byte("B"), 2*testBlock1Size))))
				})

			require.Equal(t, codes.RequestEntityIncomplete, writer.Message().Code())
			require.Equal(t, 1, handlerCalls)
			require.Len(t, reported, 1)
			require.ErrorIs(t, reported[0], ErrBlock2TransferIdentityMismatch)
			require.Same(t, entry, bw.sendingMessagesCache.Load(exchangeKey),
				"the collision must preserve identity A's cached response")
			cachedBody, readErr := existingResponse.ReadBody()
			require.NoError(t, readErr)
			require.Equal(t, bytes.Repeat([]byte("A"), 2*testBlock1Size), cachedBody,
				"identity B must not consume or replace A's cached response body")
		})
	}
}

func TestBlock2TOCTOUIdentityMismatchRegeneratesResponse(t *testing.T) {
	cli := &releaseCountingTestClient{testClient: newTestClient(), released: make(map[*pool.Message]int)}
	remote := &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 5683}
	b := New(cli, time.Hour, func(error) {}, nil)
	clientA := oscore.RequestInfo{Protected: true, RecipientID: []byte(testClientARecipientID)}
	clientB := oscore.RequestInfo{Protected: true, RecipientID: []byte("client-b")}
	token := message.Token{0x01}
	request := requestWithInfo(t, cli, token, &clientA)
	defer cli.ReleaseMessage(request)
	require.NoError(t, request.SetPath("/resource"))
	block, err := EncodeBlockOption(SZX1024, 1, false)
	require.NoError(t, err)
	request.SetOptionUint32(message.Block2, block)
	identityA := blockProtectionIdentityFor(request)
	exchangeKey, err := getMessageExchangeKey(request, remote)
	require.NoError(t, err)
	exchangeKey = scopeExchangeKeyToIdentity(exchangeKey, identityA)

	secretA := cli.AcquireMessage(t.Context())
	secretA.SetCode(codes.Content)
	secretA.SetToken(token)
	secretA.SetBody(bytes.NewReader(bytes.Repeat([]byte("A"), 2*testBlock1Size)))
	sendingA := newSendingMessage(secretA)
	sendingA.identity = identityA
	entryA := cache.NewElement(sendingA, time.Now().Add(time.Hour), nil)
	_, loaded := b.sendingMessagesCache.LoadOrStore(exchangeKey, entryA)
	require.False(t, loaded)
	_, exists := b.getSendingMessageCode(exchangeKey, identityA)
	require.True(t, exists, "Handle's identity precheck should see A's entry")

	// Replace A after the precheck but before continueSendingMessage's cache
	// load, simulating a concurrent cache replacement at the TOCTOU boundary.
	secretB := cli.AcquireMessage(t.Context())
	secretB.SetCode(codes.Content)
	secretB.SetToken(token)
	secretB.SetBody(bytes.NewReader(bytes.Repeat([]byte("B"), 2*testBlock1Size)))
	sendingB := newSendingMessage(secretB)
	requestB := requestWithInfo(t, cli, token, &clientB)
	sendingB.identity = blockProtectionIdentityFor(requestB)
	cli.ReleaseMessage(requestB)
	b.sendingMessagesCache.ReplaceWithFunc(exchangeKey, func(current *cache.Element[*sendingMessage], loaded bool) (*cache.Element[*sendingMessage], bool) {
		require.True(t, loaded)
		require.Same(t, entryA, current)
		return cache.NewElement(sendingB, time.Now().Add(time.Hour), nil), false
	})
	cli.ReleaseMessage(secretA)
	defer func() {
		b.sendingMessagesCache.Delete(exchangeKey)
		cli.ReleaseMessage(secretB)
	}()

	writer := responsewriter.New(cli.AcquireMessage(t.Context()), cli)
	defer func() { cli.ReleaseMessage(writer.Message()) }()
	cli.mu.Lock()
	cli.released[writer.Message()] = 0
	cli.mu.Unlock()
	calls := 0
	var generatedResponse *pool.Message
	handler := func(w *responsewriter.ResponseWriter[*releaseCountingTestClient], _ *pool.Message) {
		calls++
		generatedResponse = w.Message()
		require.NoError(t, w.SetResponse(codes.Content, message.TextPlain,
			bytes.NewReader(bytes.Repeat([]byte("A"), 2*testBlock1Size))))
	}
	ctx := incomingMessageContext[*releaseCountingTestClient]{
		maxSZX: SZX1024, maxMessageSize: 64 * 1024, remoteAddr: remote,
		exchangeKey: exchangeKey, sendingExchangeKey: exchangeKey,
		identity: identityA, next: handler,
	}
	more, element, continued, matched := b.continueSendingMessageOrRegenerate(
		writer, request, snapshotReceivedMessage(request), ctx, codes.Content,
	)
	require.False(t, continued, "identity mismatch should regenerate rather than continue cached response")
	require.False(t, more)
	require.Nil(t, element)
	require.False(t, matched)
	require.Equal(t, 1, calls, "the request should be serviced by the handler")
	body, err := writer.Message().ReadBody()
	require.NoError(t, err)
	require.Equal(t, bytes.Repeat([]byte("A"), testBlock1Size), body)
	require.NotEqual(t, bytes.Repeat([]byte("B"), testBlock1Size), body)
	cli.mu.Lock()
	releaseCount := cli.released[generatedResponse]
	cli.mu.Unlock()
	require.Equal(t, 1, releaseCount,
		"the collision branch must release the uncached original response exactly once")
}

func TestReceivedGuardEvictionDeletesSendingEntryForMessageType(t *testing.T) {
	for _, test := range []struct {
		name       string
		code       codes.Code
		trackedReq bool
	}{
		{name: "protected response keeps token key", code: codes.Content, trackedReq: true},
		{name: "protected request uses identity-scoped key", code: codes.POST},
	} {
		t.Run(test.name, func(t *testing.T) {
			cc := newTestClient()
			bw := New(cc, time.Minute, func(error) {}, nil)
			identityInfo := oscore.RequestInfo{Protected: true, RecipientID: []byte(testClientARecipientID)}
			probe := cc.AcquireMessage(t.Context())
			defer cc.ReleaseMessage(probe)
			probe.SetCode(test.code)
			probe.SetContext(oscore.ContextWithRequestInfo(probe.Context(), identityInfo))
			identity := blockProtectionIdentityFor(probe)

			exchangeKey := uint64(0x1234)
			for _, keyCase := range []struct {
				name       string
				sendingKey uint64
			}{
				{name: "explicit sending key", sendingKey: exchangeKeyForIdentity(test.code, exchangeKey, identity)},
				{name: "legacy exchange key fallback"},
			} {
				t.Run(keyCase.name, func(t *testing.T) {
					cachedKey := receivedMessageSendingKey(exchangeKey, keyCase.sendingKey)
					cachedMessage := cc.AcquireMessage(t.Context())
					cachedMessage.SetCode(codes.Content)
					sending := newSendingMessage(cachedMessage)
					sending.identity = identity
					sending.trackedRequest = test.trackedReq
					_, loaded := bw.sendingMessagesCache.LoadOrStore(cachedKey,
						cache.NewElement(sending, time.Now().Add(time.Hour), nil))
					require.False(t, loaded)
					defer cc.ReleaseMessage(cachedMessage)

					incoming := cc.AcquireMessage(t.Context())
					defer cc.ReleaseMessage(incoming)
					incoming.SetCode(test.code)
					incoming.SetContext(oscore.ContextWithRequestInfo(incoming.Context(), identityInfo))
					guard, locked, err := bw.getOrCreateReceivedMessageGuard(
						incoming, exchangeKey, 0, keyCase.sendingKey, time.Now().Add(-time.Second))
					require.NoError(t, err)
					require.True(t, locked)
					guard.Release(1)

					bw.receivingMessagesCache.CheckExpirations(time.Now())
					require.Nil(t, bw.sendingMessagesCache.Load(cachedKey),
						"eviction must remove the matching tracked request or identity-scoped response")
					cc.ReleaseMessage(guard.Message)
				})
			}
		})
	}
}

func requestWithInfo[C Client](t *testing.T, cli C, token message.Token, info *oscore.RequestInfo) *pool.Message {
	t.Helper()
	r := cli.AcquireMessage(t.Context())
	r.SetCode(codes.GET)
	r.SetToken(token)
	if info != nil {
		r.SetContext(oscore.ContextWithRequestInfo(r.Context(), *info))
	}
	return r
}
