package blockwise

import (
	"bytes"
	"context"
	"crypto/sha256"
	"io"
	"net"
	"strconv"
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

	r.bw.sendingMessagesCache.Range(func(key blockwiseKey, element *cache.Element[*sendingMessage]) bool {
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

	r.bw.sendingMessagesCache.Range(func(key blockwiseKey, element *cache.Element[*sendingMessage]) bool {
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
		// The continuation gets the next block of the newer representation,
		// never one of the superseded representation (RFC 7959 section 2.6).
		resumed := fetch(token, &block)
		require.Equal(t, codes.Content, resumed.code)
		require.Equal(t, bytes.Repeat([]byte("B"), testBlock1Size), resumed.payload)
	}
	require.Equal(t, 1, handlerCalls)
}

// fetchObserveScope runs FETCH Observe exchanges of identity clientA on one
// endpoint. The n-th registration answers with a representation made of the
// n-th letter, starting with "A".
type fetchObserveScope struct {
	t            *testing.T
	cc           *testClient
	bw           *BlockWise[*testClient]
	remote       net.Addr
	handlerCalls int
}

func newFetchObserveScope(t *testing.T) *fetchObserveScope {
	cc := newTestClient()
	return &fetchObserveScope{
		t:      t,
		cc:     cc,
		bw:     New(cc, time.Minute, func(error) {}, nil),
		remote: &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 5683},
	}
}

func fetchObserveRepresentation(letter byte) []byte {
	return bytes.Repeat([]byte{letter}, 3*testBlock1Size)
}

func (s *fetchObserveScope) fetch(token message.Token, block2 *uint32, info oscore.RequestInfo) block1Block2Exchange {
	query := "query"
	if block2 != nil {
		query = ""
	}
	return s.fetchQuery(token, block2, info, query)
}

// fetchQuery sends a FETCH with the payload query, none when it is empty.
func (s *fetchObserveScope) fetchQuery(token message.Token, block2 *uint32, info oscore.RequestInfo, query string) block1Block2Exchange {
	t := s.t
	req := s.cc.AcquireMessage(t.Context())
	defer s.cc.ReleaseMessage(req)
	req.SetCode(codes.FETCH)
	req.SetType(message.Confirmable)
	req.SetToken(token)
	require.NoError(t, req.SetPath("/fetch"))
	req.SetContentFormat(message.AppJSON)
	req.SetContext(oscore.ContextWithRequestInfo(req.Context(), info))
	req.SetObserve(0)
	if query != "" {
		req.SetBody(bytes.NewReader([]byte(query)))
	}
	if block2 != nil {
		req.SetOptionUint32(message.Block2, *block2)
	}
	resp := s.cc.AcquireMessage(t.Context())
	resp.SetToken(token)
	w := responsewriter.New(resp, s.cc)
	defer func() { s.cc.ReleaseMessage(w.Message()) }()
	s.bw.Handle(w, req, SZX1024, 64*1024, s.remote, func(w *responsewriter.ResponseWriter[*testClient], _ *pool.Message) {
		s.handlerCalls++
		require.NoError(t, w.SetResponse(codes.Content, message.TextPlain,
			bytes.NewReader(fetchObserveRepresentation(byte('A'+s.handlerCalls-1)))))
		w.Message().SetObserve(1)
	})
	var body []byte
	if w.Message().Body() != nil {
		var err error
		body, err = w.Message().ReadBody()
		require.NoError(t, err)
	}
	return block1Block2Exchange{code: w.Message().Code(), payload: body}
}

func (s *fetchObserveScope) notify(token message.Token, info oscore.RequestInfo, letter byte) {
	t := s.t
	notification := s.cc.AcquireMessage(oscore.ContextWithRequestInfo(t.Context(), info))
	defer s.cc.ReleaseMessage(notification)
	notification.SetCode(codes.Content)
	notification.SetToken(token)
	notification.SetObserve(2)
	notification.SetBody(bytes.NewReader(fetchObserveRepresentation(letter)))
	require.NoError(t, s.bw.WriteMessage(notification, SZX1024, 64*1024, s.remote,
		func(msg *pool.Message) error {
			s.cc.ReleaseMessage(msg)
			return nil
		}))
}

func TestFetchObserveTransferIsSupersededOnlyByItsObservation(t *testing.T) {
	clientA := oscore.RequestInfo{Protected: true, RecipientID: []byte(testClientARecipientID)}
	clientB := oscore.RequestInfo{Protected: true, RecipientID: []byte("client-b")}
	observation := message.Token{0x01}
	block1, err := EncodeBlockOption(SZX1024, 1, false)
	require.NoError(t, err)
	tests := []struct {
		name  string
		token message.Token
		info  oscore.RequestInfo
	}{
		{name: "notification of another observation", token: message.Token{0x09}, info: clientA},
		{name: "notification of another OSCORE identity", token: observation, info: clientB},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			s := newFetchObserveScope(t)
			first := s.fetch(observation, nil, clientA)
			require.Equal(t, codes.Content, first.code)
			s.notify(tt.token, tt.info, 'X')

			resumed := s.fetch(observation, &block1, clientA)
			require.Equal(t, codes.Content, resumed.code)
			require.Equal(t, fetchObserveRepresentation('A')[:testBlock1Size], resumed.payload)
			require.Equal(t, 1, s.handlerCalls)
		})
	}
}

func TestFetchObserveRegistrationReplacesIncompleteTransfer(t *testing.T) {
	clientA := oscore.RequestInfo{Protected: true, RecipientID: []byte(testClientARecipientID)}
	observation := message.Token{0x01}
	block1, err := EncodeBlockOption(SZX1024, 1, false)
	require.NoError(t, err)
	s := newFetchObserveScope(t)

	first := s.fetch(observation, nil, clientA)
	require.Equal(t, codes.Content, first.code)
	require.Equal(t, fetchObserveRepresentation('A')[:testBlock1Size], first.payload)

	// RFC 7641 section 4.1: a registration with the same token replaces the
	// observation, also while the transfer of the earlier response is incomplete.
	again := s.fetch(observation, nil, clientA)
	require.Equal(t, codes.Content, again.code)
	require.Equal(t, fetchObserveRepresentation('B')[:testBlock1Size], again.payload)

	resumed := s.fetch(observation, &block1, clientA)
	require.Equal(t, codes.Content, resumed.code)
	require.Equal(t, fetchObserveRepresentation('B')[testBlock1Size:2*testBlock1Size], resumed.payload)
	require.Equal(t, 2, s.handlerCalls)
}

func (s *fetchObserveScope) notifyEnd(token message.Token, info oscore.RequestInfo) {
	t := s.t
	notification := s.cc.AcquireMessage(oscore.ContextWithRequestInfo(t.Context(), info))
	defer s.cc.ReleaseMessage(notification)
	notification.SetCode(codes.NotFound)
	notification.SetToken(token)
	require.NoError(t, s.bw.WriteMessage(notification, SZX1024, 64*1024, s.remote,
		func(msg *pool.Message) error {
			s.cc.ReleaseMessage(msg)
			return nil
		}))
}

func TestFetchObserveNotificationsResumeAfterCompletedTransfers(t *testing.T) {
	clientA := oscore.RequestInfo{Protected: true, RecipientID: []byte(testClientARecipientID)}
	observation := message.Token{0x01}
	blocks := make([]uint32, 3)
	for num := range blocks {
		block, err := EncodeBlockOption(SZX1024, int64(num), false)
		require.NoError(t, err)
		blocks[num] = block
	}
	for _, tt := range []struct {
		name  string
		token func(n int) message.Token
	}{
		{name: "continuations with new tokens", token: func(n int) message.Token { return message.Token{0x10, byte(n)} }},
		{name: "continuations with the observation token", token: func(int) message.Token { return observation }},
	} {
		t.Run(tt.name, func(t *testing.T) {
			s := newFetchObserveScope(t)
			n := 0
			download := func(letter byte) {
				for num := 1; num < len(blocks); num++ {
					n++
					resumed := s.fetch(tt.token(n), &blocks[num], clientA)
					require.Equal(t, codes.Content, resumed.code, "block %d of %c", num, letter)
					require.Equal(t, fetchObserveRepresentation(letter)[num*testBlock1Size:(num+1)*testBlock1Size], resumed.payload)
				}
			}
			first := s.fetch(observation, nil, clientA)
			require.Equal(t, codes.Content, first.code)
			download('A')
			// Each notification is resumed after the transfer of the previous
			// representation completed (RFC 7959 section 2.6).
			for _, letter := range []byte("XY") {
				s.notify(observation, clientA, letter)
				download(letter)
			}
			require.Equal(t, 1, s.handlerCalls)
		})
	}
}

// final sends a response without Observe, which ends the observation (RFC
// 7641 section 3.2), with the representation made of letter.
func (s *fetchObserveScope) final(token message.Token, info oscore.RequestInfo, letter byte) {
	t := s.t
	final := s.cc.AcquireMessage(oscore.ContextWithRequestInfo(t.Context(), info))
	defer s.cc.ReleaseMessage(final)
	final.SetCode(codes.Content)
	final.SetToken(token)
	final.SetBody(bytes.NewReader(fetchObserveRepresentation(letter)))
	require.NoError(t, s.bw.WriteMessage(final, SZX1024, 64*1024, s.remote,
		func(msg *pool.Message) error {
			s.cc.ReleaseMessage(msg)
			return nil
		}))
}

func TestFetchObserveTerminalResponseReplacesItsNotification(t *testing.T) {
	clientA := oscore.RequestInfo{Protected: true, RecipientID: []byte(testClientARecipientID)}
	observation := message.Token{0x01}
	block1, err := EncodeBlockOption(SZX1024, 1, false)
	require.NoError(t, err)
	s := newFetchObserveScope(t)
	first := s.fetch(observation, nil, clientA)
	require.Equal(t, codes.Content, first.code)
	s.notify(observation, clientA, 'X')

	// A final response without Observe larger than one block (RFC 7641
	// section 3.2) takes the key of the last notification.
	s.final(observation, clientA, 'Z')
	resumed := s.fetch(observation, &block1, clientA)
	require.Equal(t, codes.Content, resumed.code)
	require.Equal(t, fetchObserveRepresentation('Z')[testBlock1Size:2*testBlock1Size], resumed.payload)
	require.Equal(t, 1, s.handlerCalls)
}

func TestFetchObserveNotificationIsNotResumedAfterObservationEnds(t *testing.T) {
	clientA := oscore.RequestInfo{Protected: true, RecipientID: []byte(testClientARecipientID)}
	observation := message.Token{0x01}
	block1, err := EncodeBlockOption(SZX1024, 1, false)
	require.NoError(t, err)
	s := newFetchObserveScope(t)
	first := s.fetch(observation, nil, clientA)
	require.Equal(t, codes.Content, first.code)

	s.notifyEnd(observation, clientA)
	_, ok := s.bw.fetchObservationMatch(fetchObservation{
		endpoint: s.remote.String(), token: string(observation), identity: blockProtectionIdentityFromRequestInfo(clientA),
	})
	require.False(t, ok, "a notification without Observe ends the observation")
	s.notify(observation, clientA, 'X')
	resumed := s.fetch(message.Token{0x02}, &block1, clientA)
	require.Equal(t, codes.RequestEntityIncomplete, resumed.code)
}

// deregister sends a FETCH deregistration (Observe 1), answered without
// Observe (RFC 7641 section 3.6).
func (s *fetchObserveScope) deregister(token message.Token, info oscore.RequestInfo) {
	code := s.answerDeregistration(token, info, func(w *responsewriter.ResponseWriter[*testClient], _ *pool.Message) {
		require.NoError(s.t, w.SetResponse(codes.Content, message.TextPlain, bytes.NewReader([]byte("bye"))))
	})
	require.Equal(s.t, codes.Content, code)
}

// answerDeregistration sends the deregistration of deregister, answered by
// handler, and returns the code of the response.
func (s *fetchObserveScope) answerDeregistration(token message.Token, info oscore.RequestInfo, handler func(*responsewriter.ResponseWriter[*testClient], *pool.Message), options ...message.Option) codes.Code {
	t := s.t
	req := s.cc.AcquireMessage(t.Context())
	defer s.cc.ReleaseMessage(req)
	req.SetCode(codes.FETCH)
	req.SetType(message.Confirmable)
	req.SetToken(token)
	require.NoError(t, req.SetPath("/fetch"))
	req.SetContentFormat(message.AppJSON)
	req.SetContext(oscore.ContextWithRequestInfo(req.Context(), info))
	req.SetObserve(1)
	req.SetBody(bytes.NewReader([]byte("query")))
	resp := s.cc.AcquireMessage(t.Context())
	resp.SetToken(token)
	w := responsewriter.New(resp, s.cc)
	defer func() { s.cc.ReleaseMessage(w.Message()) }()
	for _, option := range options {
		req.AddOptionBytes(option.ID, option.Value)
	}
	s.bw.Handle(w, req, SZX1024, 64*1024, s.remote, handler)
	return w.Message().Code()
}

func TestFetchObserveNotificationIsNotResumedAfterDeregistration(t *testing.T) {
	clientA := oscore.RequestInfo{Protected: true, RecipientID: []byte(testClientARecipientID)}
	observation := message.Token{0x01}
	block1, err := EncodeBlockOption(SZX1024, 1, false)
	require.NoError(t, err)
	s := newFetchObserveScope(t)
	first := s.fetch(observation, nil, clientA)
	require.Equal(t, codes.Content, first.code)

	s.deregister(observation, clientA)
	// A late notification of the ended observation is not resumable.
	s.notify(observation, clientA, 'X')
	resumed := s.fetch(message.Token{0x02}, &block1, clientA)
	require.Equal(t, codes.RequestEntityIncomplete, resumed.code)
}

func TestFetchObserveNotificationIsNotResumedAfterGetTakesItsToken(t *testing.T) {
	clientA := oscore.RequestInfo{Protected: true, RecipientID: []byte(testClientARecipientID)}
	observation := message.Token{0x01}
	block1, err := EncodeBlockOption(SZX1024, 1, false)
	require.NoError(t, err)
	s := newFetchObserveScope(t)
	require.Equal(t, codes.Content, s.fetch(observation, nil, clientA).code)

	// A GET with the token replaces the FETCH observation (RFC 7641 section
	// 4.1), so a notification with that token is not stored as a FETCH one.
	require.Equal(t, codes.Content, s.get(observation, nil, clientA, 'G').code)
	// The transfer of the FETCH observation ends with it.
	resumed := s.fetch(message.Token{0x02}, &block1, clientA)
	require.Equal(t, codes.RequestEntityIncomplete, resumed.code)
	s.notify(observation, clientA, 'X')
	resumed = s.fetch(message.Token{0x03}, &block1, clientA)
	require.Equal(t, codes.RequestEntityIncomplete, resumed.code)
}

func TestFetchObserveNotificationIsSentWhenItsKeyHoldsARequest(t *testing.T) {
	clientA := oscore.RequestInfo{Protected: true, RecipientID: []byte(testClientARecipientID)}
	observation := message.Token{0x01}
	s := newFetchObserveScope(t)
	first := s.fetch(observation, nil, clientA)
	require.Equal(t, codes.Content, first.code)
	// The client downloads the rest with the observation token, which ends the
	// transfer and frees its key.
	for num := 1; num < 3; num++ {
		block, err := EncodeBlockOption(SZX1024, int64(num), false)
		require.NoError(t, err)
		require.Equal(t, codes.Content, s.fetch(observation, &block, clientA).code)
	}

	// A local request with the same token holds the key of the notification.
	exchangeKey, err := getExchangeKey(observation, s.remote)
	require.NoError(t, err)
	key := scopeExchangeKeyToIdentity(exchangeKey, blockProtectionIdentityFromRequestInfo(clientA))
	request := s.cc.AcquireMessage(t.Context())
	defer s.cc.ReleaseMessage(request)
	tracked := newSendingMessage(request)
	tracked.trackedRequest = true
	tracked.identity = blockProtectionIdentityFromRequestInfo(clientA)
	element := cache.NewElement(tracked, time.Now().Add(time.Minute), nil)
	_, loaded := s.bw.sendingMessagesCache.LoadOrStore(key, element)
	require.False(t, loaded)

	s.notify(observation, clientA, 'X')
	require.Same(t, element, s.bw.sendingMessagesCache.Load(key), "the request keeps its key")
	block1, err := EncodeBlockOption(SZX1024, 1, false)
	require.NoError(t, err)
	resumed := s.fetch(message.Token{0x02}, &block1, clientA)
	require.Equal(t, codes.Content, resumed.code, "the notification is resumable with a new token")
	require.Equal(t, fetchObserveRepresentation('X')[testBlock1Size:2*testBlock1Size], resumed.payload)

	// So is the final response of the observation.
	s.final(observation, clientA, 'Z')
	require.Same(t, element, s.bw.sendingMessagesCache.Load(key), "the request keeps its key")
	resumed = s.fetch(message.Token{0x03}, &block1, clientA)
	require.Equal(t, codes.Content, resumed.code, "the final response is resumable with a new token")
	require.Equal(t, fetchObserveRepresentation('Z')[testBlock1Size:2*testBlock1Size], resumed.payload)
}

// registerSeparately sends a FETCH Observe registration that the handler does
// not answer yet: the response follows separately (RFC 7252 section 5.2.2).
func (s *fetchObserveScope) registerSeparately(token message.Token, info oscore.RequestInfo) {
	t := s.t
	req := s.cc.AcquireMessage(t.Context())
	defer s.cc.ReleaseMessage(req)
	req.SetCode(codes.FETCH)
	req.SetType(message.Confirmable)
	req.SetToken(token)
	require.NoError(t, req.SetPath("/fetch"))
	req.SetContentFormat(message.AppJSON)
	req.SetContext(oscore.ContextWithRequestInfo(req.Context(), info))
	req.SetObserve(0)
	req.SetBody(bytes.NewReader([]byte("query")))
	resp := s.cc.AcquireMessage(t.Context())
	resp.SetToken(token)
	w := responsewriter.New(resp, s.cc)
	defer func() { s.cc.ReleaseMessage(w.Message()) }()
	s.bw.Handle(w, req, SZX1024, 64*1024, s.remote, func(*responsewriter.ResponseWriter[*testClient], *pool.Message) {})
	require.Equal(t, codes.Empty, w.Message().Code())
}

func TestFetchObserveSeparateResponseIsResumed(t *testing.T) {
	clientA := oscore.RequestInfo{Protected: true, RecipientID: []byte(testClientARecipientID)}
	observation := message.Token{0x01}
	block1, err := EncodeBlockOption(SZX1024, 1, false)
	require.NoError(t, err)
	s := newFetchObserveScope(t)
	s.registerSeparately(observation, clientA)
	// The separate response and a later notification are both resumable.
	for _, letter := range []byte("XY") {
		s.notify(observation, clientA, letter)
		resumed := s.fetch(message.Token{0x10, letter}, &block1, clientA)
		require.Equal(t, codes.Content, resumed.code)
		require.Equal(t, fetchObserveRepresentation(letter)[testBlock1Size:2*testBlock1Size], resumed.payload)
	}
}

// get runs a GET of /get for identity info, answered by a representation
// made of letter.
func (s *fetchObserveScope) get(token message.Token, block2 *uint32, info oscore.RequestInfo, letter byte) block1Block2Exchange {
	t := s.t
	req := s.cc.AcquireMessage(t.Context())
	defer s.cc.ReleaseMessage(req)
	req.SetCode(codes.GET)
	req.SetType(message.Confirmable)
	req.SetToken(token)
	require.NoError(t, req.SetPath("/get"))
	req.SetContext(oscore.ContextWithRequestInfo(req.Context(), info))
	if block2 != nil {
		req.SetOptionUint32(message.Block2, *block2)
	}
	resp := s.cc.AcquireMessage(t.Context())
	resp.SetToken(token)
	w := responsewriter.New(resp, s.cc)
	defer func() { s.cc.ReleaseMessage(w.Message()) }()
	s.bw.Handle(w, req, SZX1024, 64*1024, s.remote, func(w *responsewriter.ResponseWriter[*testClient], _ *pool.Message) {
		s.handlerCalls++
		require.NoError(t, w.SetResponse(codes.Content, message.TextPlain,
			bytes.NewReader(fetchObserveRepresentation(letter))))
	})
	body, err := w.Message().ReadBody()
	require.NoError(t, err)
	return block1Block2Exchange{code: w.Message().Code(), payload: body}
}

func TestFetchObserveNotificationKeepsGetTransfers(t *testing.T) {
	clientA := oscore.RequestInfo{Protected: true, RecipientID: []byte(testClientARecipientID)}
	observation := message.Token{0x01}
	block1, err := EncodeBlockOption(SZX1024, 1, false)
	require.NoError(t, err)
	for _, tt := range []struct {
		name         string
		token        message.Token
		handlerCalls int
		letter       byte
	}{
		// A notification of a FETCH observation leaves a GET transfer cached.
		{name: "FETCH notification", token: observation, handlerCalls: 2, letter: 'G'},
		// Any other notification may be one of a GET observation, so the GET
		// transfer is regenerated.
		{name: "other notification", token: message.Token{0x02}, handlerCalls: 3, letter: 'H'},
	} {
		t.Run(tt.name, func(t *testing.T) {
			s := newFetchObserveScope(t)
			require.Equal(t, codes.Content, s.fetch(observation, nil, clientA).code)
			require.Equal(t, fetchObserveRepresentation('G')[:testBlock1Size],
				s.get(message.Token{0x20}, nil, clientA, 'G').payload)
			s.notify(tt.token, clientA, 'X')
			resumed := s.get(message.Token{0x21}, &block1, clientA, 'H')
			require.Equal(t, codes.Content, resumed.code)
			require.Equal(t, fetchObserveRepresentation(tt.letter)[testBlock1Size:2*testBlock1Size], resumed.payload)
			require.Equal(t, tt.handlerCalls, s.handlerCalls)
		})
	}
}

func TestStoreFetchNotificationReplacesItsObservation(t *testing.T) {
	cc := newTestClient()
	bw := New(cc, time.Minute, func(error) {}, nil)
	key := testKey(42)
	newElementValidUntil := func(token string, tracked bool, validUntil time.Time) *cache.Element[*sendingMessage] {
		msg := cc.AcquireMessage(t.Context())
		t.Cleanup(func() { cc.ReleaseMessage(msg) })
		sending := newSendingMessage(msg)
		sending.requestCode = codes.FETCH
		sending.endpoint = "192.0.2.1:5683"
		sending.trackedRequest = tracked
		if !tracked {
			sending.observation = true
			sending.observationToken = token
		}
		return cache.NewElement(sending, validUntil, nil)
	}
	newElement := func(token string, tracked bool) *cache.Element[*sendingMessage] {
		return newElementValidUntil(token, tracked, time.Now().Add(time.Minute))
	}
	first := newElement("a", false)
	require.True(t, bw.storeFetchNotification(key, first, false))
	require.Same(t, first, bw.sendingMessagesCache.Load(key))

	// A concurrent notification of the same observation replaces the first.
	second := newElement("a", false)
	require.True(t, bw.storeFetchNotification(key, second, false))
	require.Same(t, second, bw.sendingMessagesCache.Load(key))

	// A notification of another observation keeps it and takes the other key.
	other := newElement("b", false)
	require.True(t, bw.storeFetchNotification(key, other, false))
	require.Same(t, second, bw.sendingMessagesCache.Load(key))
	require.Same(t, other, bw.sendingMessagesCache.Load(notificationExchangeKey(key)))

	// With both keys taken by others, the notification is not stored.
	require.False(t, bw.storeFetchNotification(key, newElement("c", false), false))
	require.Same(t, second, bw.sendingMessagesCache.Load(key))
	require.Same(t, other, bw.sendingMessagesCache.Load(notificationExchangeKey(key)))

	// When the first key is free again, a newer notification of the
	// observation stored under the other key takes it and removes the older
	// one, so only one transfer of the observation is left.
	bw.sendingMessagesCache.Delete(key)
	newer := newElement("b", false)
	require.True(t, bw.storeFetchNotification(key, newer, false))
	require.Same(t, newer, bw.sendingMessagesCache.Load(key))
	require.Nil(t, bw.sendingMessagesCache.Load(notificationExchangeKey(key)))

	// An expired transfer of another observation does not hold its key.
	bw.sendingMessagesCache.Delete(key)
	bw.sendingMessagesCache.Delete(notificationExchangeKey(key))
	expired := newElementValidUntil("d", false, time.Now().Add(-time.Second))
	storeIndexedSendingMessage(bw, key, expired)
	fresh := newElement("e", false)
	require.True(t, bw.storeFetchNotification(key, fresh, false))
	require.Same(t, fresh, bw.sendingMessagesCache.Load(key))
	require.Nil(t, bw.sendingMessagesCache.Load(notificationExchangeKey(key)))

	// A token may be empty (RFC 7252 section 5.3.1): a notification of an
	// observation with the empty token replaces the previous one too.
	bw.sendingMessagesCache.Delete(key)
	empty := newElement("", false)
	require.True(t, bw.storeFetchNotification(key, empty, false))
	emptyNewer := newElement("", false)
	require.True(t, bw.storeFetchNotification(key, emptyNewer, false))
	require.Same(t, emptyNewer, bw.sendingMessagesCache.Load(key))
	require.Nil(t, bw.sendingMessagesCache.Load(notificationExchangeKey(key)))
	require.True(t, isFetchObservationResponse(emptyNewer.Data()), "a response of an observation with the empty token")
}

func TestStoreFetchNotificationSwapIsAtomicForContinuations(t *testing.T) {
	cc := newTestClient()
	bw := New(cc, time.Minute, func(error) {}, nil)
	remote := &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 5683}
	block1, err := EncodeBlockOption(SZX1024, 1, false)
	require.NoError(t, err)
	continuation := cc.AcquireMessage(t.Context())
	defer cc.ReleaseMessage(continuation)
	continuation.SetCode(codes.FETCH)
	continuation.SetToken(message.Token{0x02})
	require.NoError(t, continuation.SetPath("/fetch"))
	continuation.SetOptionUint32(message.Block2, block1)
	matchingKey := getRequestMatchingKeyWithObserve(continuation, remote, false)
	newElement := func() *cache.Element[*sendingMessage] {
		msg := cc.AcquireMessage(t.Context())
		msg.SetCode(codes.Content)
		msg.SetToken(message.Token{0x01})
		msg.SetObserve(2)
		sending := newSendingMessage(msg)
		sending.requestCode = codes.FETCH
		sending.endpoint = remote.String()
		sending.observation = true
		sending.observationToken = string(message.Token{0x01})
		sending.matchingKey.Store(matchingKey)
		return cache.NewElement(sending, time.Now().Add(time.Minute), nil)
	}
	key := testKey(42)

	// A newer notification taking the first key back from the transfer of its
	// observation under the other key is never seen as a second transfer.
	var done atomic.Bool
	var ambiguous atomic.Int64
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		for !done.Load() {
			if _, _, errR := bw.resolveBlock2ExchangeKey(continuation, remote, blockwiseKey{}); errR != nil {
				ambiguous.Add(1)
			}
		}
	}()
	stop := func() {
		done.Store(true)
		wg.Wait()
	}
	defer stop()
	for range 20000 {
		// The setup moves the transfer to the other key in one step too.
		bw.fetchNotificationsMutex.Lock()
		bw.sendingMessagesCache.Delete(key)
		storeIndexedSendingMessage(bw, notificationExchangeKey(key), newElement())
		bw.fetchNotificationsMutex.Unlock()
		require.True(t, bw.storeFetchNotification(key, newElement(), false))
	}
	stop()
	require.Zero(t, ambiguous.Load())
}

func TestBlock2ContinuationRechecksTheSelectedTransfer(t *testing.T) {
	cc := newTestClient()
	bw := New(cc, time.Minute, func(error) {}, nil)
	remote := &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 5683}
	block1, err := EncodeBlockOption(SZX1024, 1, false)
	require.NoError(t, err)
	fetch := func(query string) *pool.Message {
		r := cc.AcquireMessage(t.Context())
		t.Cleanup(func() { cc.ReleaseMessage(r) })
		r.SetCode(codes.FETCH)
		r.SetToken(message.Token{0x02})
		require.NoError(t, r.SetPath("/fetch"))
		r.SetBody(bytes.NewReader([]byte(query)))
		return r
	}
	continuation := fetch("first")
	continuation.SetOptionUint32(message.Block2, block1)
	// A continuation of a notification carries no payload (RFC 7959 section 3.3).
	payloadless := cc.AcquireMessage(t.Context())
	defer cc.ReleaseMessage(payloadless)
	payloadless.SetCode(codes.FETCH)
	payloadless.SetToken(message.Token{0x02})
	require.NoError(t, payloadless.SetPath("/fetch"))
	payloadless.SetOptionUint32(message.Block2, block1)
	matchingKey := getRequestMatchingKeyWithObserve(continuation, remote, false)
	require.Equal(t, matchingKey, getRequestMatchingKeyWithObserve(payloadless, remote, false))
	transfer := func(query string, letter byte) *cache.Element[*sendingMessage] {
		msg := cc.AcquireMessage(t.Context())
		msg.SetCode(codes.Content)
		msg.SetToken(message.Token{0x01})
		msg.SetObserve(2)
		msg.SetBody(bytes.NewReader(fetchObserveRepresentation(letter)))
		sending := newSendingMessage(msg)
		sending.requestCode = codes.FETCH
		sending.endpoint = remote.String()
		sending.observation = true
		sending.observationToken = string(message.Token{0x01})
		sending.matchingKey.Store(matchingKey)
		sending.payload = fetchPayloadOf(fetch(query))
		return cache.NewElement(sending, time.Now().Add(time.Minute), nil)
	}
	key := testKey(42)
	continueRequestWith := func(continuation *pool.Message, replacement *cache.Element[*sendingMessage]) ([]byte, error) {
		storeIndexedSendingMessage(bw, key, transfer("first", 'A'))
		resolved, lookup, errR := bw.resolveBlock2ExchangeKey(continuation, remote, blockwiseKey{})
		require.NoError(t, errR)
		require.Equal(t, key, resolved)
		require.NotNil(t, lookup)
		found, _, ok := bw.findSendingTransfer(resolved, blockProtectionIdentityFor(continuation), codes.FETCH)
		require.True(t, ok)
		// A request run concurrently stores another transfer under the key,
		// or removes the transfer.
		if replacement == nil {
			bw.sendingMessagesCache.Delete(key)
		} else {
			storeIndexedSendingMessage(bw, key, replacement)
		}
		w := responsewriter.New(cc.AcquireMessage(t.Context()), cc)
		defer func() { cc.ReleaseMessage(w.Message()) }()
		_, _, errC := bw.continueSelectedSendingMessage(w, continuation, SZX1024, 64*1024, codes.Content,
			selectedTransfer{exchangeKey: resolved, identity: blockProtectionIdentityFor(continuation), lookup: lookup, found: found})
		if errC != nil {
			return nil, errC
		}
		return w.Message().ReadBody()
	}
	continueWith := func(replacement *cache.Element[*sendingMessage]) ([]byte, error) {
		return continueRequestWith(continuation, replacement)
	}

	// A continuation without a payload is not continued with the transfer of
	// another payload either, though it would not select one by its payload.
	_, err = continueRequestWith(payloadless, transfer("second", 'B'))
	require.ErrorIs(t, err, errBlock2TransferReplaced)
	body, err := continueRequestWith(payloadless, transfer("first", 'W'))
	require.NoError(t, err)
	require.Equal(t, fetchObserveRepresentation('W')[testBlock1Size:2*testBlock1Size], body)

	_, err = continueWith(transfer("second", 'B'))
	require.ErrorIs(t, err, errBlock2TransferReplaced)
	_, err = continueWith(nil)
	require.ErrorIs(t, err, errBlock2TransferReplaced)

	// A notification of another observation with the same payload replaces
	// the matched transfer: the request is handled as a new one under its own
	// key, as when the lookup no longer selects the transfer.
	otherObservation := transfer("first", 'O')
	otherObservation.Data().observationToken = string(message.Token{0x03})
	_, err = continueWith(otherObservation)
	require.ErrorIs(t, err, errBlock2TransferReplaced)

	// A newer notification of the same observation is still continued.
	body, err = continueWith(transfer("first", 'X'))
	require.NoError(t, err)
	require.Equal(t, fetchObserveRepresentation('X')[testBlock1Size:2*testBlock1Size], body)

	// A transfer selected by its payload is not replaced by one whose payload
	// is unknown, as that of a FETCH sent with Block1 is.
	unknownPayload := func() *cache.Element[*sendingMessage] {
		e := transfer("first", 'U')
		e.Data().payload = fetchPayload{}
		return e
	}
	_, err = continueWith(unknownPayload())
	require.ErrorIs(t, err, errBlock2TransferReplaced)

	// The same holds when the payload chose among several transfers: one of
	// an unknown payload matches the continuation as well.
	storeIndexedSendingMessage(bw, testOtherKey(key), unknownPayload())
	_, err = continueWith(unknownPayload())
	require.ErrorIs(t, err, errBlock2TransferReplaced)
	body, err = continueWith(transfer("first", 'Y'))
	require.NoError(t, err)
	require.Equal(t, fetchObserveRepresentation('Y')[testBlock1Size:2*testBlock1Size], body)
}

func TestFetchObservationsAreBounded(t *testing.T) {
	bw := New(newTestClient(), time.Minute, func(error) {}, nil)
	observation := func(n int) fetchObservation {
		return fetchObservation{endpoint: "192.0.2.1:5683", token: strconv.Itoa(n)}
	}
	for n := range maxFetchObservations {
		bw.rememberFetchObservation(observation(n), sendingMatch{key: testKey(uint64(n) + 1)})
	}
	// A notification of registration 0 makes registration 1 the least recently
	// used, so a new registration evicts it.
	_, ok := bw.fetchObservationMatch(observation(0))
	require.True(t, ok)
	bw.rememberFetchObservation(observation(maxFetchObservations), sendingMatch{key: testKey(1)})
	require.Len(t, bw.fetchObservations, maxFetchObservations)
	for _, n := range []int{0, 2, maxFetchObservations} {
		_, ok = bw.fetchObservationMatch(observation(n))
		require.True(t, ok, "registration %d", n)
	}
	_, ok = bw.fetchObservationMatch(observation(1))
	require.False(t, ok)

	bw.rememberFetchObservation(observation(0), sendingMatch{key: testKey(42)})
	match, ok := bw.fetchObservationMatch(observation(0))
	require.True(t, ok)
	require.Equal(t, testKey(42), match.key, "a remembered registration is updated")
	require.Len(t, bw.fetchObservations, maxFetchObservations)

	bw.forgetFetchObservation(observation(0))
	_, ok = bw.fetchObservationMatch(observation(0))
	require.False(t, ok)
}

func TestDeleteSendingMessageIfCurrentKeepsNewerEntry(t *testing.T) {
	cc := newTestClient()
	bw := New(cc, time.Minute, func(error) {}, nil)
	key := testKey(42)
	newElement := func() *cache.Element[*sendingMessage] {
		msg := cc.AcquireMessage(t.Context())
		t.Cleanup(func() { cc.ReleaseMessage(msg) })
		return cache.NewElement(newSendingMessage(msg), time.Now().Add(time.Minute), nil)
	}
	stale := newElement()
	current := newElement()
	_, loaded := bw.sendingMessagesCache.LoadOrStore(key, current)
	require.False(t, loaded)

	// The element selected for invalidation was replaced in the meantime.
	bw.deleteSendingMessageIfCurrent(key, stale)
	require.Same(t, current, bw.sendingMessagesCache.Load(key))

	bw.deleteSendingMessageIfCurrent(key, current)
	require.Nil(t, bw.sendingMessagesCache.Load(key))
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
	key := blockwiseKey{0x12, 0x34}
	stored := cc.AcquireMessage(t.Context())
	defer cc.ReleaseMessage(stored)
	stored.SetCode(codes.Content)
	sending := newSendingMessage(stored)
	sending.identity = blockProtectionIdentityFor(requestA)
	_, loaded := bw.sendingMessagesCache.LoadOrStore(key, cache.NewElement(sending, time.Now().Add(time.Minute), nil))
	require.False(t, loaded)
	defer bw.sendingMessagesCache.Delete(key)

	_, exists := bw.getSendingMessageCode(key, blockProtectionIdentityFor(requestB), codes.Empty)
	require.False(t, exists, "a different identity must not match the cached sending transfer")
	_, exists = bw.getSendingMessageCode(key, blockProtectionIdentityFor(requestA), codes.Empty)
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

// When outer block-wise is enabled, a request carrying a Block option arrives
// here ahead of OSCORE verification, so its OSCORE option is only a claim. Such
// a request must stay away from the plaintext held for the peer that OSCORE
// authenticated under the same kid.
func TestRawOSCOREOptionDoesNotReachVerifiedTransfers(t *testing.T) {
	client := oscore.RequestInfo{Protected: true, RecipientID: []byte("client")}
	rawOption, err := (oscore.OptionValue{
		PartialIV: []byte{1}, SenderID: client.RecipientID, SenderIDSet: true,
	}).MarshalBinary()
	require.NoError(t, err)
	observation, other := message.Token{0x01}, message.Token{0x02}
	type request struct {
		verified bool
		code     codes.Code
		token    message.Token
		option   message.OptionID
		num      int64
		more     bool
		// letter is the byte every Block1 payload is filled with.
		letter byte
		setup  func(*pool.Message)
	}
	// send hands r to Handle and reports the response code together with the
	// body the handler received. The handler sets no response, so the code
	// stays Empty, just as it does when OSCORE refuses the request.
	send := func(s *fetchObserveScope, r request) (codes.Code, []byte) {
		req := s.cc.AcquireMessage(s.t.Context())
		defer s.cc.ReleaseMessage(req)
		if r.verified {
			req.SetContext(oscore.ContextWithRequestInfo(req.Context(), client))
		} else {
			req.SetOptionBytes(message.OSCORE, rawOption)
		}
		req.SetCode(r.code)
		req.SetType(message.Confirmable)
		req.SetToken(r.token)
		block, errE := EncodeBlockOption(SZX1024, r.num, r.more)
		require.NoError(s.t, errE)
		req.SetOptionUint32(r.option, block)
		if r.option == message.Block1 {
			req.SetBody(bytes.NewReader(bytes.Repeat([]byte{r.letter}, testBlock1Size)))
		}
		if r.setup != nil {
			r.setup(req)
		}
		w := responsewriter.New(s.cc.AcquireMessage(s.t.Context()), s.cc)
		defer func() { s.cc.ReleaseMessage(w.Message()) }()
		var handled []byte
		s.bw.Handle(w, req, SZX1024, 64*1024, s.remote, func(_ *responsewriter.ResponseWriter[*testClient], r *pool.Message) {
			if r.Body() != nil {
				var errR error
				handled, errR = r.ReadBody()
				require.NoError(s.t, errR)
			}
		})
		return w.Message().Code(), handled
	}
	fetchOptions := func(req *pool.Message) {
		require.NoError(t, req.SetPath("/fetch"))
		req.SetContentFormat(message.AppJSON)
	}

	t.Run("notification", func(t *testing.T) {
		s := newFetchObserveScope(t)
		s.fetch(observation, nil, client)
		s.notify(observation, client, 'S')
		continuation := request{code: codes.FETCH, token: other, option: message.Block2, num: 1, setup: fetchOptions}
		code, _ := send(s, continuation)
		require.Equal(t, codes.RequestEntityIncomplete, code)
		continuation.verified = true
		code, _ = send(s, continuation)
		require.Equal(t, codes.Content, code)
	})

	t.Run("forged registration", func(t *testing.T) {
		s := newFetchObserveScope(t)
		s.fetch(observation, nil, client)
		send(s, request{code: codes.FETCH, token: observation, option: message.Block2, setup: func(req *pool.Message) {
			req.SetObserve(0)
		}})
		s.notify(observation, client, 'S')
		code, _ := send(s, request{code: codes.FETCH, token: other, option: message.Block2, num: 1})
		require.Equal(t, codes.RequestEntityIncomplete, code)
		code, _ = send(s, request{verified: true, code: codes.FETCH, token: other, option: message.Block2, num: 1, setup: fetchOptions})
		require.Equal(t, codes.Content, code)
	})

	t.Run("written response", func(t *testing.T) {
		s := newFetchObserveScope(t)
		response := s.cc.AcquireMessage(oscore.ContextWithRequestInfo(t.Context(), client))
		defer s.cc.ReleaseMessage(response)
		response.SetCode(codes.Content)
		response.SetToken(observation)
		response.SetBody(bytes.NewReader(fetchObserveRepresentation('S')))
		require.NoError(t, s.bw.WriteMessage(response, SZX1024, 64*1024, s.remote, func(msg *pool.Message) error {
			s.cc.ReleaseMessage(msg)
			return nil
		}))
		continuation := request{code: codes.GET, token: observation, option: message.Block2, num: 1}
		code, _ := send(s, continuation)
		require.Equal(t, codes.Empty, code)
		continuation.verified = true
		code, _ = send(s, continuation)
		require.Equal(t, codes.Content, code)
	})

	uploads := []struct {
		name               string
		token, forgedToken message.Token
		tag                []byte
	}{
		{name: "upload continued with its token", token: observation, forgedToken: observation},
		{name: "upload continued with its Request-Tag", token: observation, forgedToken: other, tag: []byte("1")},
		{name: "upload without a token"},
	}
	for _, tt := range uploads {
		block := func(t *testing.T, verified bool, token message.Token, num int64) request {
			letter := byte('A')
			if verified {
				letter = 'c'
			}
			return request{
				verified: verified, code: codes.PUT, token: token, option: message.Block1,
				num: num, more: num < 2, letter: letter, setup: func(req *pool.Message) {
					if tt.tag != nil {
						require.NoError(t, req.SetRequestTag(tt.tag))
					}
				},
			}
		}
		finish := func(t *testing.T, s *fetchObserveScope) {
			code, _ := send(s, block(t, true, tt.token, 1))
			require.Equal(t, codes.Continue, code)
			_, body := send(s, block(t, true, tt.token, 2))
			require.Equal(t, bytes.Repeat([]byte{'c'}, 3*testBlock1Size), body)
		}
		t.Run(tt.name, func(t *testing.T) {
			s := newFetchObserveScope(t)
			code, _ := send(s, block(t, true, tt.token, 0))
			require.Equal(t, codes.Continue, code)
			code, _ = send(s, block(t, false, tt.forgedToken, 1))
			require.Equal(t, codes.RequestEntityIncomplete, code)
			finish(t, s)
		})
		if len(tt.token) == 0 {
			// Without a token, uploads of all identities share one key.
			continue
		}
		// A forged upload that comes first does not block the verified one.
		t.Run(tt.name+" after a forged one", func(t *testing.T) {
			s := newFetchObserveScope(t)
			send(s, block(t, false, tt.forgedToken, 0))
			code, _ := send(s, block(t, true, tt.token, 0))
			require.Equal(t, codes.Continue, code)
			finish(t, s)
		})
	}
}

// A request in Outer Block-wise blocks ends what an earlier request of its
// client left under its token, but only once OSCORE has verified it.
func TestOuterBlockwiseRequestEndsEarlierExchangeOnceVerified(t *testing.T) {
	info := oscore.RequestInfo{Protected: true, RecipientID: []byte("client")}
	rawOption, err := (oscore.OptionValue{PartialIV: []byte{1}, SenderID: info.RecipientID, SenderIDSet: true}).MarshalBinary()
	require.NoError(t, err)
	token := message.Token{0x01}
	block1, err := EncodeBlockOption(SZX1024, 1, false)
	require.NoError(t, err)

	// handle passes the outer request to block-wise. Its handler is that of
	// the transport, which refuses the request or reports it as verified.
	handle := func(s *fetchObserveScope, code codes.Code, verified bool) {
		outer := s.cc.AcquireMessage(s.t.Context())
		defer s.cc.ReleaseMessage(outer)
		outer.SetCode(code)
		outer.SetType(message.Confirmable)
		outer.SetToken(token)
		outer.SetOptionBytes(message.OSCORE, rawOption)
		outer.SetOptionUint32(message.Block2, 0)
		w := responsewriter.New(s.cc.AcquireMessage(s.t.Context()), s.cc)
		defer func() { s.cc.ReleaseMessage(w.Message()) }()
		s.bw.Handle(w, outer, SZX1024, 64*1024, s.remote, func(_ *responsewriter.ResponseWriter[*testClient], r *pool.Message) {
			if !verified {
				return
			}
			inner := s.cc.AcquireMessage(oscore.ContextWithRequestInfo(s.t.Context(), info))
			defer s.cc.ReleaseMessage(inner)
			inner.SetCode(r.Code())
			inner.SetToken(token)
			s.bw.RequestAccepted(inner, s.remote)
		})
	}

	t.Run("written response", func(t *testing.T) {
		s := newFetchObserveScope(t)
		write := func() error {
			response := s.cc.AcquireMessage(oscore.ContextWithRequestInfo(t.Context(), info))
			defer s.cc.ReleaseMessage(response)
			response.SetCode(codes.Content)
			response.SetToken(token)
			response.SetBody(bytes.NewReader(fetchObserveRepresentation('S')))
			return s.bw.WriteMessage(response, SZX1024, 64*1024, s.remote, func(msg *pool.Message) error {
				s.cc.ReleaseMessage(msg)
				return nil
			})
		}
		require.NoError(t, write())
		handle(s, codes.POST, false)
		require.Error(t, write(), "an unverified request must not drop the response")
		handle(s, codes.POST, true)
		require.NoError(t, write())
	})

	t.Run("FETCH observation", func(t *testing.T) {
		s := newFetchObserveScope(t)
		s.fetch(token, nil, info)
		s.notify(token, info, 'S')
		handle(s, codes.GET, false)
		require.Equal(t, codes.Content, s.fetch(message.Token{0x02}, &block1, info).code)
		handle(s, codes.GET, true)
		require.Equal(t, codes.RequestEntityIncomplete, s.fetch(message.Token{0x03}, &block1, info).code)
	})
}

func TestBlockProtectionIdentityOfInvalidOSCOREOptionsHasFixedSize(t *testing.T) {
	identityOf := func(values ...[]byte) blockProtectionIdentity {
		options := make(message.Options, 0, len(values))
		for _, value := range values {
			options = append(options, message.Option{ID: message.OSCORE, Value: value})
		}
		req := pool.NewMessage(t.Context())
		req.SetMessage(message.Message{Code: codes.GET, Options: options})
		return blockProtectionIdentityFor(req)
	}
	oversized := identityOf(bytes.Repeat([]byte{0xff}, 60000))
	repeated := identityOf(make([][]byte, 1000)...)
	require.Len(t, oversized.rawOption, sha256.Size)
	require.Len(t, repeated.rawOption, sha256.Size)
	require.NotEqual(t, oversized, repeated)
	require.Equal(t, oversized, identityOf(bytes.Repeat([]byte{0xff}, 60000)))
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
			b.sendingMessagesCache.LoadOrStore(tokenExchangeKey(token), cache.NewElement(sending, time.Now().Add(time.Hour), nil))

			block, err := EncodeBlockOption(SZX1024, 1, false)
			require.NoError(t, err)
			r := requestWithInfo(t, cli, token, tt.info)
			defer cli.ReleaseMessage(r)
			r.SetOptionUint32(message.Block2, block)

			w := responsewriter.New(cli.AcquireMessage(t.Context()), cli)
			defer func() { cli.ReleaseMessage(w.Message()) }()
			_, _, err = b.continueSendingMessage(w, r, SZX1024, 64*1024, codes.Content,
				tokenExchangeKey(token), blockProtectionIdentityFor(r))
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
			exchangeKey := blockwiseKey{byte(test.code)}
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
			exchangeKey := blockwiseKey{byte(test.code)}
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
	_, exists := b.getSendingMessageCode(exchangeKey, identityA, codes.Empty)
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
		writer, request, snapshotReceivedMessage(request), ctx, codes.Content, codes.Empty,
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

			exchangeKey := blockwiseKey{0x12, 0x34}
			for _, keyCase := range []struct {
				name       string
				sendingKey blockwiseKey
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
					guard, locked, err := bw.getOrCreateReceivedMessageGuard(incoming, receivedBlock{
						exchangeKey: exchangeKey, sendingKey: keyCase.sendingKey, sending: bw.sendingMessagesCache.Load(cachedKey),
					}, time.Now().Add(-time.Second))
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

// TestFetchObserveContinuationIsTakenByItsPayload checks that a continuation
// with a changed token resumes the observation whose FETCH had the same
// payload (RFC 8132 section 2), when two observations differ only in it.
func TestFetchObserveContinuationIsTakenByItsPayload(t *testing.T) {
	clientA := oscore.RequestInfo{Protected: true, RecipientID: []byte(testClientARecipientID)}
	block1, err := EncodeBlockOption(SZX1024, 1, false)
	require.NoError(t, err)
	s := newFetchObserveScope(t)
	require.Equal(t, codes.Content, s.fetchQuery(message.Token{0x01}, nil, clientA, "first").code)
	require.Equal(t, codes.Content, s.fetchQuery(message.Token{0x02}, nil, clientA, "second").code)

	// Without a payload, the continuation matches both transfers.
	resumed := s.fetch(message.Token{0x03}, &block1, clientA)
	require.Equal(t, codes.RequestEntityIncomplete, resumed.code)

	resumed = s.fetchQuery(message.Token{0x04}, &block1, clientA, "second")
	require.Equal(t, codes.Content, resumed.code)
	require.Equal(t, fetchObserveRepresentation('B')[testBlock1Size:2*testBlock1Size], resumed.payload)

	// The notifications keep the payload of their registration.
	s.notify(message.Token{0x01}, clientA, 'X')
	s.notify(message.Token{0x02}, clientA, 'Y')
	resumed = s.fetchQuery(message.Token{0x05}, &block1, clientA, "first")
	require.Equal(t, codes.Content, resumed.code)
	require.Equal(t, fetchObserveRepresentation('X')[testBlock1Size:2*testBlock1Size], resumed.payload)

	resumed = s.fetchQuery(message.Token{0x06}, &block1, clientA, "other")
	require.Equal(t, codes.RequestEntityIncomplete, resumed.code)
	require.Equal(t, 2, s.handlerCalls)
}

func TestFetchObserveContinuationIsNotTakenByAnotherPayload(t *testing.T) {
	clientA := oscore.RequestInfo{Protected: true, RecipientID: []byte(testClientARecipientID)}
	block1, err := EncodeBlockOption(SZX1024, 1, false)
	require.NoError(t, err)
	s := newFetchObserveScope(t)
	require.Equal(t, codes.Content, s.fetchQuery(message.Token{0x01}, nil, clientA, "first").code)

	// The only transfer answers another payload (RFC 8132 section 2).
	resumed := s.fetchQuery(message.Token{0x02}, &block1, clientA, "second")
	require.Equal(t, codes.RequestEntityIncomplete, resumed.code)

	resumed = s.fetchQuery(message.Token{0x03}, &block1, clientA, "first")
	require.Equal(t, codes.Content, resumed.code)
	require.Equal(t, fetchObserveRepresentation('A')[testBlock1Size:2*testBlock1Size], resumed.payload)

	// A continuation without a payload still resumes it.
	resumed = s.fetch(message.Token{0x04}, &block1, clientA)
	require.Equal(t, codes.Content, resumed.code)
	require.Equal(t, 1, s.handlerCalls)

	// A registration without a payload is not resumed by a continuation
	// with one.
	require.Equal(t, codes.Content, s.fetchQuery(message.Token{0x05}, nil, clientA, "").code)
	resumed = s.fetchQuery(message.Token{0x06}, &block1, clientA, "second")
	require.Equal(t, codes.RequestEntityIncomplete, resumed.code)
	require.Equal(t, 2, s.handlerCalls)
}

func TestFetchPayloadOfKeepsTheBodyPosition(t *testing.T) {
	cc := newTestClient()
	newFetch := func(code codes.Code, payload string) *pool.Message {
		req := cc.AcquireMessage(t.Context())
		req.SetCode(code)
		if payload != "" {
			req.SetBody(bytes.NewReader([]byte(payload)))
		}
		return req
	}
	req := newFetch(codes.FETCH, "query")
	_, err := req.Body().Seek(2, io.SeekStart)
	require.NoError(t, err)
	payload := fetchPayloadOf(req)
	require.True(t, payload.valid)
	position, err := req.Body().Seek(0, io.SeekCurrent)
	require.NoError(t, err)
	require.EqualValues(t, 2, position)
	require.Equal(t, payload, fetchPayloadOf(newFetch(codes.FETCH, "query")))
	require.NotEqual(t, payload, fetchPayloadOf(newFetch(codes.FETCH, "other")))

	empty := fetchPayloadOf(newFetch(codes.FETCH, ""))
	require.True(t, empty.valid && empty.empty, "a FETCH without a payload has a known, empty payload")
	require.NotEqual(t, payload, empty)
	require.Equal(t, fetchPayload{}, continuationPayload(newFetch(codes.FETCH, "")),
		"a continuation without a payload selects by none")
	emptyReader := newFetch(codes.FETCH, "")
	emptyReader.SetBody(bytes.NewReader(nil))
	require.Equal(t, empty, fetchPayloadOf(emptyReader), "an empty body is no payload")
	require.False(t, fetchPayloadOf(newFetch(codes.POST, "query")).valid)
	block := newFetch(codes.FETCH, "query")
	block.SetOptionUint32(message.Block1, 0)
	require.False(t, fetchPayloadOf(block).valid)
}

func TestBlock2ContinuationIsRegeneratedUnderItsOwnKey(t *testing.T) {
	cc := newTestClient()
	var errs []error
	bw := New(cc, time.Minute, func(err error) { errs = append(errs, err) }, nil)
	remote := &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 5683}
	block1, err := EncodeBlockOption(SZX1024, 1, false)
	require.NoError(t, err)
	continuation := cc.AcquireMessage(t.Context())
	defer cc.ReleaseMessage(continuation)
	continuation.SetCode(codes.GET)
	continuation.SetToken(message.Token{0x02})
	require.NoError(t, continuation.SetPath("/get"))
	continuation.SetOptionUint32(message.Block2, block1)

	transfer := func(matchingKey blockwiseKey, letter byte) *cache.Element[*sendingMessage] {
		msg := cc.AcquireMessage(t.Context())
		msg.SetCode(codes.Content)
		msg.SetToken(message.Token{0x01})
		msg.SetBody(bytes.NewReader(fetchObserveRepresentation(letter)))
		sending := newSendingMessage(msg)
		sending.requestCode = codes.GET
		sending.endpoint = remote.String()
		sending.matchingKey.Store(matchingKey)
		return cache.NewElement(sending, time.Now().Add(time.Minute), nil)
	}
	selectedKey, ownKey := testKey(42), testKey(7)
	storeIndexedSendingMessage(bw, selectedKey, transfer(getRequestMatchingKey(continuation, remote), 'A'))
	resolved, lookup, err := bw.resolveBlock2ExchangeKey(continuation, remote, ownKey)
	require.NoError(t, err)
	require.Equal(t, selectedKey, resolved)
	// A request run concurrently stores the transfer of another resource
	// under the key.
	replacement := transfer(testOtherKey(getRequestMatchingKey(continuation, remote)), 'B')
	storeIndexedSendingMessage(bw, selectedKey, replacement)

	w := responsewriter.New(cc.AcquireMessage(t.Context()), cc)
	defer func() { cc.ReleaseMessage(w.Message()) }()
	next := func(w *responsewriter.ResponseWriter[*testClient], _ *pool.Message) {
		require.NoError(t, w.SetResponse(codes.Content, message.TextPlain, bytes.NewReader(fetchObserveRepresentation('C'))))
	}
	ctx := newIncomingMessageContext(SZX1024, 64*1024, remote,
		incomingExchangeKeys{exchange: ownKey, sendingExchange: resolved, lookup: lookup, ownSendingExchange: ownKey},
		blockProtectionIdentityFor(continuation), next, nil)
	more, element, continued, _ := bw.continueSendingMessageOrRegenerate(w, continuation, snapshotReceivedMessage(continuation), ctx, codes.Content, codes.Empty)
	require.False(t, continued)
	require.False(t, more)
	require.Nil(t, element)
	require.Empty(t, errs)

	// The regenerated representation is sent and stored under the key of the
	// continuation; the transfer that replaced the selected one is kept.
	body, err := w.Message().ReadBody()
	require.NoError(t, err)
	require.Equal(t, fetchObserveRepresentation('C')[testBlock1Size:2*testBlock1Size], body)
	require.NotNil(t, bw.sendingMessagesCache.Load(ownKey))
	require.Same(t, replacement, bw.sendingMessagesCache.Load(selectedKey))
}

func TestFetchContinuationOfItsTokenRechecksThePayload(t *testing.T) {
	cc := newTestClient()
	bw := New(cc, time.Minute, func(error) {}, nil)
	remote := &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 5683}
	block1, err := EncodeBlockOption(SZX1024, 1, false)
	require.NoError(t, err)
	fetch := func(query string) *pool.Message {
		r := cc.AcquireMessage(t.Context())
		t.Cleanup(func() { cc.ReleaseMessage(r) })
		r.SetCode(codes.FETCH)
		r.SetToken(message.Token{0x01})
		require.NoError(t, r.SetPath("/fetch"))
		if query != "" {
			r.SetBody(bytes.NewReader([]byte(query)))
		}
		return r
	}
	transfer := func(query string, letter byte) *cache.Element[*sendingMessage] {
		msg := cc.AcquireMessage(t.Context())
		t.Cleanup(func() { cc.ReleaseMessage(msg) })
		msg.SetCode(codes.Content)
		msg.SetToken(message.Token{0x01})
		msg.SetBody(bytes.NewReader(fetchObserveRepresentation(letter)))
		sending := newSendingMessage(msg)
		sending.requestCode = codes.FETCH
		sending.endpoint = remote.String()
		sending.payload = fetchPayloadOf(fetch(query))
		return cache.NewElement(sending, time.Now().Add(time.Minute), nil)
	}
	key := testKey(42)
	storeIndexedSendingMessage(bw, key, transfer("first", 'A'))

	for _, tt := range []struct {
		query string
		ok    bool
	}{
		{query: "first", ok: true},
		{query: "", ok: true},
		{query: "second"},
	} {
		continuation := fetch(tt.query)
		continuation.SetOptionUint32(message.Block2, block1)
		resolved, lookup, errR := bw.resolveBlock2ExchangeKey(continuation, remote, key)
		if !tt.ok {
			require.Error(t, errR, "a continuation with payload %q", tt.query)
			require.Nil(t, lookup)
			continue
		}
		require.NoError(t, errR)
		require.Equal(t, key, resolved)
		require.NotNil(t, lookup)
	}

	// The continuation reads the transfer only while it answers the payload
	// it was found with, as a request run concurrently may replace it.
	continuation := fetch("first")
	continuation.SetOptionUint32(message.Block2, block1)
	continueWith := func(replacement *cache.Element[*sendingMessage]) error {
		storeIndexedSendingMessage(bw, key, transfer("first", 'A'))
		_, lookup, errR := bw.resolveBlock2ExchangeKey(continuation, remote, key)
		require.NoError(t, errR)
		storeIndexedSendingMessage(bw, key, replacement)
		w := responsewriter.New(cc.AcquireMessage(t.Context()), cc)
		defer func() { cc.ReleaseMessage(w.Message()) }()
		_, _, errC := bw.continueSelectedSendingMessage(w, continuation, SZX1024, 64*1024, codes.Content,
			selectedTransfer{exchangeKey: key, identity: blockProtectionIdentityFor(continuation), lookup: lookup})
		return errC
	}
	require.ErrorIs(t, continueWith(transfer("second", 'B')), errBlock2TransferReplaced)
	require.NoError(t, continueWith(transfer("first", 'C')))
}

func TestNewRequestSendingKey(t *testing.T) {
	resolved, own := testKey(1), testKey(2)
	lookup := &block2Lookup{}
	require.Equal(t, own, newRequestSendingKey(resolved, own, lookup, false),
		"the transfer a lookup selected is gone")
	require.Equal(t, resolved, newRequestSendingKey(resolved, own, lookup, true))
	require.Equal(t, resolved, newRequestSendingKey(resolved, own, nil, false))
}

func TestMayResumeBlock2SkipsRequestsWithBlock1(t *testing.T) {
	cc := newTestClient()
	block2, err := EncodeBlockOption(SZX16, 1, false)
	require.NoError(t, err)
	block1, err := EncodeBlockOption(SZX16, 0, true)
	require.NoError(t, err)
	for _, code := range []codes.Code{codes.FETCH, codes.POST, codes.PUT, codes.PATCH, codes.IPATCH} {
		r := cc.AcquireMessage(t.Context())
		r.SetCode(code)
		r.SetOptionUint32(message.Block2, block2)
		require.True(t, mayResumeBlock2(r), code)
		r.SetOptionUint32(message.Block1, block1)
		require.False(t, mayResumeBlock2(r), "%v carrying Block1 transfers its own body", code)
		cc.ReleaseMessage(r)
	}
}

func TestRequestWithTheTokenOfAFetchObservationDropsItsTransfer(t *testing.T) {
	for _, code := range []codes.Code{codes.GET, codes.FETCH} {
		t.Run(code.String(), func(t *testing.T) {
			cc := newTestClient()
			bw := New(cc, time.Minute, func(error) {}, nil)
			remote := &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 5683}
			token := message.Token{0x01}
			msg := cc.AcquireMessage(t.Context())
			msg.SetCode(codes.Content)
			msg.SetToken(token)
			msg.SetObserve(2)
			msg.SetBody(bytes.NewReader(fetchObserveRepresentation('A')))
			sending := newSendingMessage(msg)
			sending.requestCode = codes.FETCH
			sending.endpoint = remote.String()
			sending.observation = true
			sending.observationToken = string(token)
			sending.matchingKey.Store(testKey(7))
			key := testKey(42)
			storeIndexedSendingMessage(bw, key, cache.NewElement(sending, time.Now().Add(time.Minute), nil))

			// The registration of the observation was evicted earlier, and a
			// request with its token replaces it (RFC 7641 section 4.1).
			request := cc.AcquireMessage(t.Context())
			defer cc.ReleaseMessage(request)
			request.SetCode(code)
			request.SetToken(token)
			require.NoError(t, request.SetPath("/other"))
			response := cc.AcquireMessage(t.Context())
			defer cc.ReleaseMessage(response)
			response.SetCode(codes.Content)
			response.SetToken(token)
			identity := blockProtectionIdentityFor(request)
			ctx := incomingMessageContext[*testClient]{remoteAddr: remote, identity: identity}
			bw.trackObservationRegistration(snapshotReceivedMessage(request), responsewriter.New(response, cc), nil,
				sendingMatch{endpoint: remote.String(), identity: identity}, ctx)
			require.Nil(t, bw.sendingMessagesCache.Load(key))
		})
	}
}

// fetchInBlock1 sends query as a FETCH Observe registration in Block1 blocks
// of 16 bytes and returns the response to the last one.
func (s *fetchObserveScope) fetchInBlock1(token message.Token, info oscore.RequestInfo, query string) block1Block2Exchange {
	t := s.t
	var last block1Block2Exchange
	for num := 0; num*16 < len(query); num++ {
		end := min((num+1)*16, len(query))
		more := end < len(query)
		block1, err := EncodeBlockOption(SZX16, int64(num), more)
		require.NoError(t, err)
		req := s.cc.AcquireMessage(t.Context())
		req.SetCode(codes.FETCH)
		req.SetType(message.Confirmable)
		req.SetToken(token)
		require.NoError(t, req.SetPath("/fetch"))
		req.SetContentFormat(message.AppJSON)
		req.SetContext(oscore.ContextWithRequestInfo(req.Context(), info))
		req.SetObserve(0)
		req.SetOptionUint32(message.Block1, block1)
		req.SetBody(bytes.NewReader([]byte(query[num*16 : end])))
		resp := s.cc.AcquireMessage(t.Context())
		resp.SetToken(token)
		w := responsewriter.New(resp, s.cc)
		s.bw.Handle(w, req, SZX1024, 64*1024, s.remote, func(w *responsewriter.ResponseWriter[*testClient], _ *pool.Message) {
			s.handlerCalls++
			require.NoError(t, w.SetResponse(codes.Content, message.TextPlain,
				bytes.NewReader(fetchObserveRepresentation(byte('A'+s.handlerCalls-1)))))
			w.Message().SetObserve(1)
		})
		last = block1Block2Exchange{code: w.Message().Code()}
		s.cc.ReleaseMessage(w.Message())
		s.cc.ReleaseMessage(req)
	}
	return last
}

func TestFetchRegisteredInBlock1RecordsTheAssembledPayload(t *testing.T) {
	clientA := oscore.RequestInfo{Protected: true, RecipientID: []byte(testClientARecipientID)}
	query := "a query longer than one block"
	block2, err := EncodeBlockOption(SZX16, 1, false)
	require.NoError(t, err)

	s := newFetchObserveScope(t)
	require.Equal(t, codes.Content, s.fetchInBlock1(message.Token{0x01}, clientA, query).code)
	require.Equal(t, 1, s.handlerCalls)

	// A continuation with a new token and another query does not continue the
	// transfer of the reassembled query (RFC 8132 section 2).
	other := s.fetchQuery(message.Token{0x02}, &block2, clientA, "another query")
	require.Equal(t, codes.RequestEntityIncomplete, other.code)

	resumed := s.fetchQuery(message.Token{0x03}, &block2, clientA, query)
	require.Equal(t, codes.Content, resumed.code)
	require.Equal(t, fetchObserveRepresentation('A')[16:32], resumed.payload)
	require.Equal(t, 1, s.handlerCalls)
}

func TestBlock2ContinuationSkipsTheTransferOfAnotherMethodWithItsToken(t *testing.T) {
	cc := newTestClient()
	bw := New(cc, time.Minute, func(error) {}, nil)
	token := message.Token{0x01}
	msg := cc.AcquireMessage(t.Context())
	msg.SetCode(codes.Content)
	msg.SetToken(token)
	msg.SetObserve(2)
	msg.SetBody(bytes.NewReader(fetchObserveRepresentation('A')))
	sending := newSendingMessage(msg)
	sending.requestCode = codes.FETCH
	sending.observation = true
	sending.observationToken = string(token)
	key := testKey(42)
	storeIndexedSendingMessage(bw, key, cache.NewElement(sending, time.Now().Add(time.Minute), nil))

	block2, err := EncodeBlockOption(SZX16, 1, false)
	require.NoError(t, err)
	for code, want := range map[codes.Code]bool{codes.GET: false, codes.FETCH: true} {
		r := cc.AcquireMessage(t.Context())
		r.SetCode(code)
		r.SetToken(token)
		r.SetOptionUint32(message.Block2, block2)
		found, _, err := bw.hasDirectBlock2Transfer(r, key)
		require.NoError(t, err)
		require.Equal(t, want, found, code)
		cc.ReleaseMessage(r)
	}
}

// storeFetchObserveTransfer stores a transfer of a FETCH notification with
// token for remote under key.
func storeFetchObserveTransfer(t *testing.T, bw *BlockWise[*testClient], cc *testClient, remote net.Addr, token message.Token, key blockwiseKey) *sendingMessage {
	return storeFetchObserveTransferOf(t, bw, cc, remote, token, key, 0)
}

// storeFetchObserveTransferOf is storeFetchObserveTransfer for a notification
// of registration generation, which is set before the transfer is stored, as
// in storeFetchNotification.
func storeFetchObserveTransferOf(t *testing.T, bw *BlockWise[*testClient], cc *testClient, remote net.Addr, token message.Token, key blockwiseKey, generation uint64) *sendingMessage {
	msg := cc.AcquireMessage(t.Context())
	msg.SetCode(codes.Content)
	msg.SetToken(token)
	msg.SetObserve(2)
	msg.SetBody(bytes.NewReader(fetchObserveRepresentation('A')))
	sending := newSendingMessage(msg)
	sending.requestCode = codes.FETCH
	sending.endpoint = remote.String()
	sending.observation = true
	sending.observationToken = string(token)
	sending.generation = generation
	storeIndexedSendingMessage(bw, key, cache.NewElement(sending, time.Now().Add(time.Minute), nil))
	return sending
}

func TestNotificationOfAnEvictedFetchObservationKeepsGETTransfers(t *testing.T) {
	cc := newTestClient()
	bw := New(cc, time.Minute, func(error) {}, nil)
	remote := &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 5683}
	token := message.Token{0x01}
	storeFetchObserveTransfer(t, bw, cc, remote, token, testKey(42))

	get := cc.AcquireMessage(t.Context())
	get.SetCode(codes.Content)
	get.SetBody(bytes.NewReader(fetchObserveRepresentation('G')))
	getSending := newSendingMessage(get)
	getSending.requestCode = codes.GET
	getSending.endpoint = remote.String()
	getSending.matchingKey.Store(testKey(7))
	storeIndexedSendingMessage(bw, testKey(7), cache.NewElement(getSending, time.Now().Add(time.Minute), nil))

	// The registration of the FETCH observation was evicted; its next
	// notification replaces the transfer of the earlier one, not GET transfers.
	notification := cc.AcquireMessage(t.Context())
	defer cc.ReleaseMessage(notification)
	notification.SetCode(codes.Content)
	notification.SetToken(token)
	notification.SetObserve(3)
	match := bw.trackWrittenResponse(notification, remote.String(), blockProtectionIdentity{})
	require.Equal(t, codes.Empty, match.code)
	require.Nil(t, bw.sendingMessagesCache.Load(testKey(42)))
	require.NotNil(t, bw.sendingMessagesCache.Load(testKey(7)))
}

func TestInvalidateFetchObservationTransfersSkipsUnrelatedTransfersWithoutLocking(t *testing.T) {
	cc := newTestClient()
	bw := New(cc, time.Minute, func(error) {}, nil)
	remote := &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 5683}
	storeFetchObserveTransfer(t, bw, cc, remote, message.Token{0x01}, testKey(42))
	busy := storeFetchObserveTransfer(t, bw, cc, remote, message.Token{0x02}, testKey(43))
	get := newSendingMessage(cc.AcquireMessage(t.Context()))
	get.requestCode = codes.GET
	get.endpoint = remote.String()
	storeIndexedSendingMessage(bw, testKey(44), cache.NewElement(get, time.Now().Add(time.Minute), nil))

	// Transfers being read by continuations hold their locks.
	busy.mutex.Lock()
	defer busy.mutex.Unlock()
	get.mutex.Lock()
	defer get.mutex.Unlock()
	// Buffered, so the worker exits also when the test fails before reading it.
	done := make(chan bool, 1)
	go func() {
		done <- bw.invalidateFetchObservationTransfers(remote.String(), message.Token{0x01}, blockProtectionIdentity{})
	}()
	select {
	case dropped := <-done:
		require.True(t, dropped)
	case <-time.After(5 * time.Second):
		require.FailNow(t, "an unrelated transfer blocked the invalidation")
	}
	require.Nil(t, bw.sendingMessagesCache.Load(testKey(42)))
	require.NotNil(t, bw.sendingMessagesCache.Load(testKey(43)))
}

func TestFetchNotificationIsStoredOnlyForItsRegistration(t *testing.T) {
	cc := newTestClient()
	bw := New(cc, time.Minute, func(error) {}, nil)
	remote := &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 5683}
	token := message.Token{0x01}
	observation := fetchObservation{endpoint: remote.String(), token: string(token)}
	newElement := func(generation uint64) *cache.Element[*sendingMessage] {
		msg := cc.AcquireMessage(t.Context())
		msg.SetToken(token)
		sending := newSendingMessage(msg)
		sending.requestCode = codes.FETCH
		sending.endpoint = remote.String()
		sending.observation = true
		sending.observationToken = string(token)
		sending.generation = generation
		return cache.NewElement(sending, time.Now().Add(time.Minute), nil)
	}
	register := func() uint64 {
		bw.rememberFetchObservation(observation, sendingMatch{code: codes.FETCH, endpoint: remote.String()})
		registered, ok := bw.fetchObservationMatch(observation)
		require.True(t, ok)
		require.NotZero(t, registered.generation)
		return registered.generation
	}
	first := register()
	require.True(t, bw.storeFetchNotification(testKey(1), newElement(first), false))

	// A notification prepared for a registration that a new registration
	// replaced, or that a final response ended, is not stored.
	second := register()
	require.False(t, bw.storeFetchNotification(testKey(2), newElement(first), false))
	bw.forgetFetchObservation(observation)
	require.False(t, bw.storeFetchNotification(testKey(3), newElement(second), false))
	require.True(t, bw.storeFetchNotification(testKey(4), newElement(0), false), "a transfer without a generation is not checked")

	// The final response that ended a registration is stored, unless a newer
	// registration of the observation is remembered or has a transfer.
	require.True(t, bw.storeFetchNotification(testKey(5), newElement(second), true))
	third := register()
	require.True(t, bw.storeFetchNotification(testKey(6), newElement(third), false))
	require.False(t, bw.storeFetchNotification(testKey(7), newElement(second), true), "a newer registration is remembered")
	bw.forgetFetchObservation(observation)
	require.False(t, bw.storeFetchNotification(testKey(6), newElement(second), true), "the newer registration has a transfer")
	require.Equal(t, third, bw.sendingMessagesCache.Load(testKey(6)).Data().generation)

	// The same holds when the key holds a request, so the transfer of the newer
	// registration was stored under notificationExchangeKey.
	fourth := register()
	request := newElement(0)
	request.Data().observation = false
	_, loaded := bw.sendingMessagesCache.LoadOrStore(testKey(8), request)
	require.False(t, loaded)
	require.True(t, bw.storeFetchNotification(testKey(8), newElement(fourth), false))
	require.Equal(t, fourth, bw.sendingMessagesCache.Load(notificationExchangeKey(testKey(8))).Data().generation)
	bw.forgetFetchObservation(observation)
	require.False(t, bw.storeFetchNotification(testKey(8), newElement(third), true))
	require.Equal(t, fourth, bw.sendingMessagesCache.Load(notificationExchangeKey(testKey(8))).Data().generation)
}

func TestFetchObservationChangesWaitForANotificationBeingStored(t *testing.T) {
	cc := newTestClient()
	bw := New(cc, time.Minute, func(error) {}, nil)
	observation := fetchObservation{endpoint: "peer", token: "t"}
	for name, change := range map[string]func(){
		"forget":   func() { bw.forgetFetchObservation(observation) },
		"remember": func() { bw.rememberFetchObservation(observation, sendingMatch{code: codes.FETCH}) },
		"replace":  func() { bw.replaceFetchObservation(observation, sendingMatch{code: codes.FETCH}) },
		"end":      func() { bw.endFetchObservation(observation) },
	} {
		// storeFetchNotification checks the generation and stores the
		// notification under fetchNotificationsMutex: a registration ends or
		// is replaced only before or after that step, never inside it.
		bw.rememberFetchObservation(observation, sendingMatch{code: codes.FETCH})
		bw.fetchNotificationsMutex.Lock()
		done := make(chan struct{})
		go func() {
			change()
			close(done)
		}()
		select {
		case <-done:
			bw.fetchNotificationsMutex.Unlock()
			require.FailNow(t, name+" did not wait for the notification being stored")
		case <-time.After(50 * time.Millisecond):
		}
		bw.fetchNotificationsMutex.Unlock()
		<-done
	}
}

func TestGETContinuationWithTheTokenOfAFetchObservationIsHandledAsNew(t *testing.T) {
	clientA := oscore.RequestInfo{Protected: true, RecipientID: []byte(testClientARecipientID)}
	token := message.Token{0x01}
	s := newFetchObserveScope(t)
	require.Equal(t, codes.Content, s.fetch(token, nil, clientA).code)
	s.notify(token, clientA, 'X')

	// A GET continuation reusing the token of the FETCH observation (against
	// RFC 7252 section 5.3.1) gets a block of its own representation, not one of
	// the notification stored under the token.
	block2, err := EncodeBlockOption(SZX1024, 1, false)
	require.NoError(t, err)
	req := s.cc.AcquireMessage(t.Context())
	defer s.cc.ReleaseMessage(req)
	req.SetCode(codes.GET)
	req.SetType(message.Confirmable)
	req.SetToken(token)
	require.NoError(t, req.SetPath("/fetch"))
	req.SetContext(oscore.ContextWithRequestInfo(req.Context(), clientA))
	req.SetOptionUint32(message.Block2, block2)
	resp := s.cc.AcquireMessage(t.Context())
	resp.SetToken(token)
	w := responsewriter.New(resp, s.cc)
	defer func() { s.cc.ReleaseMessage(w.Message()) }()
	getCalls := 0
	s.bw.Handle(w, req, SZX1024, 64*1024, s.remote, func(w *responsewriter.ResponseWriter[*testClient], _ *pool.Message) {
		getCalls++
		require.NoError(t, w.SetResponse(codes.Content, message.TextPlain, bytes.NewReader(fetchObserveRepresentation('G'))))
	})
	require.Equal(t, 1, getCalls)
	require.Equal(t, codes.Content, w.Message().Code())
	body, err := w.Message().ReadBody()
	require.NoError(t, err)
	require.Equal(t, fetchObserveRepresentation('G')[testBlock1Size:2*testBlock1Size], body)
}

func TestFetchRegistrationResponseIsStoredForItsRegistration(t *testing.T) {
	clientA := oscore.RequestInfo{Protected: true, RecipientID: []byte(testClientARecipientID)}
	token := message.Token{0x01}
	s := newFetchObserveScope(t)
	require.Equal(t, codes.Content, s.fetch(token, nil, clientA).code)

	var stored *sendingMessage
	s.bw.sendingMessagesCache.Range(func(_ blockwiseKey, element *cache.Element[*sendingMessage]) bool {
		if sending := element.Data(); sending.observation && sending.observationToken == string(token) {
			stored = sending
		}
		return true
	})
	require.NotNil(t, stored)
	registered, ok := s.bw.fetchObservationMatch(fetchObservation{endpoint: stored.endpoint, token: string(token), identity: stored.identity})
	require.True(t, ok)
	// The response is checked as a notification of its registration, so it is
	// not stored once a concurrent registration with the token replaced it.
	require.Equal(t, registered.generation, stored.generation)
	s.bw.rememberFetchObservation(fetchObservation{endpoint: stored.endpoint, token: string(token), identity: stored.identity}, sendingMatch{code: codes.FETCH})
	require.False(t, s.bw.isCurrentFetchObservationTransfer(stored, false))
}

// storeIndexedSendingMessage stores a transfer and indexes it for Block2
// continuations with a changed token and by its FETCH observation, as
// startSendingMessage does.
func storeIndexedSendingMessage(bw *BlockWise[*testClient], key blockwiseKey, element *cache.Element[*sendingMessage]) {
	bw.sendingMessagesCache.Store(key, element)
	sending := element.Data()
	if sending.matchingKey.Load() != (blockwiseKey{}) {
		bw.indexBlock2Transfer(key, sending, block2PositionOf(sending))
	}
	if sending.observation {
		bw.trackFetchObservationTransfer(key, element)
	}
}
