package blockwise

import (
	"bytes"
	"fmt"
	"testing"
	"time"

	"github.com/plgd-dev/go-coap/v3/message"
	"github.com/plgd-dev/go-coap/v3/message/codes"
	"github.com/plgd-dev/go-coap/v3/message/pool"
	coapNet "github.com/plgd-dev/go-coap/v3/net"
	"github.com/plgd-dev/go-coap/v3/net/oscore"
	"github.com/plgd-dev/go-coap/v3/net/responsewriter"
	"github.com/plgd-dev/go-coap/v3/pkg/cache"
	"github.com/stretchr/testify/require"
)

const (
	reuseResponseSize = 2*testBlock1Size + 100
	reusePath         = "/log"
)

type block2ReuseRequest struct {
	code    codes.Code
	token   message.Token
	path    string
	observe *uint32
	block   *int64
	body    []byte
	info    *oscore.RequestInfo

	requestTag []byte
}

type block2ReuseResponse struct {
	code           codes.Code
	body           []byte
	observe        bool
	etag           []byte
	controlMessage *coapNet.ControlMessage
}

func observeValue(v uint32) *uint32 { return &v }

func blockNum(v int64) *int64 { return &v }

func (r *block1Receiver) handleBlock2(req block2ReuseRequest, handler func(*responsewriter.ResponseWriter[*testClient], *pool.Message)) block2ReuseResponse {
	t := r.t
	msg := r.cc.AcquireMessage(t.Context())
	defer r.cc.ReleaseMessage(msg)
	msg.SetCode(req.code)
	msg.SetToken(req.token)
	require.NoError(t, msg.SetPath(req.path))
	if req.observe != nil {
		msg.SetObserve(*req.observe)
	}
	if req.block != nil {
		block, err := EncodeBlockOption(SZX1024, *req.block, false)
		require.NoError(t, err)
		msg.SetOptionUint32(message.Block2, block)
	}
	if req.requestTag != nil {
		require.NoError(t, msg.SetRequestTag(req.requestTag))
	}
	if req.body != nil {
		msg.SetBody(bytes.NewReader(req.body))
	}
	if req.info != nil {
		msg.SetContext(oscore.ContextWithRequestInfo(msg.Context(), *req.info))
	}
	respMsg := r.cc.AcquireMessage(t.Context())
	respMsg.SetToken(req.token)
	w := responsewriter.New(respMsg, r.cc)
	defer func() { r.cc.ReleaseMessage(w.Message()) }()
	r.bw.Handle(w, msg, SZX1024, 64*1024, r.remote, handler)
	resp := block2ReuseResponse{
		code: w.Message().Code(), observe: w.Message().HasOption(message.Observe),
		controlMessage: w.Message().ControlMessage(),
	}
	if etag, err := w.Message().GetOptionBytes(message.ETag); err == nil {
		resp.etag = bytes.Clone(etag)
	}
	if w.Message().Body() != nil {
		body, err := w.Message().ReadBody()
		require.NoError(t, err)
		resp.body = body
	}
	return resp
}

func (r *block1Receiver) writeLargeMessage(code codes.Code, token message.Token, observe *uint32, body []byte) {
	r.writeLargeMessageWithRequestInfo(code, token, observe, body, nil)
}

func (r *block1Receiver) writeLargeMessageWithRequestInfo(code codes.Code, token message.Token, observe *uint32, body []byte, info *oscore.RequestInfo) {
	t := r.t
	msg := r.cc.AcquireMessage(t.Context())
	defer r.cc.ReleaseMessage(msg)
	if info != nil {
		msg.SetContext(oscore.ContextWithRequestInfo(msg.Context(), *info))
	}
	msg.SetCode(code)
	msg.SetToken(token)
	if observe != nil {
		msg.SetObserve(*observe)
	}
	msg.SetBody(bytes.NewReader(body))
	require.NoError(t, r.bw.WriteMessage(msg, SZX1024, 64*1024, r.remote, func(m *pool.Message) error {
		r.cc.ReleaseMessage(m)
		return nil
	}))
}

// largeHandler answers with body and, when observe is set, accepts the
// Observe registration (RFC 7641 §3.2).
func largeHandler(t *testing.T, calls *int, body []byte, observe *uint32) func(*responsewriter.ResponseWriter[*testClient], *pool.Message) {
	return func(w *responsewriter.ResponseWriter[*testClient], _ *pool.Message) {
		*calls++
		require.NoError(t, w.SetResponse(codes.Content, message.TextPlain, bytes.NewReader(body)))
		if observe != nil {
			w.Message().SetObserve(*observe)
		}
	}
}

// A notification sent by WriteMessage replaces the one the handler stored for
// the same FETCH observation: a continuation with the observation's token must
// not get a block of the older notification. GET notifications are not stored;
// their continuations regenerate the representation.
func TestBlock2NotificationSupersedesStoredFetchNotificationOfSameToken(t *testing.T) {
	r := newBlock1Receiver(t, time.Minute)
	token := message.Token{0x51}
	first := bytes.Repeat([]byte{1}, reuseResponseSize)
	second := bytes.Repeat([]byte{2}, reuseResponseSize)
	calls := 0
	handler := largeHandler(t, &calls, first, observeValue(1))
	resp := r.handleBlock2(block2ReuseRequest{code: codes.FETCH, token: token, path: reusePath, observe: observeValue(0), body: []byte("q")}, handler)
	require.Equal(t, codes.Content, resp.code)
	require.True(t, resp.observe)
	require.True(t, bytes.Equal(first[:testBlock1Size], resp.body), "unexpected block")

	r.writeLargeMessage(codes.Content, token, observeValue(2), second)

	resp = r.handleBlock2(block2ReuseRequest{code: codes.FETCH, token: token, path: reusePath, block: blockNum(1)}, handler)
	require.False(t, bytes.Equal(first[testBlock1Size:2*testBlock1Size], resp.body), "a block of the superseded notification was served")
	// The newer notification is stored for its FETCH observation, so the
	// continuation gets its block (RFC 7959 §2.6).
	require.Equal(t, codes.Content, resp.code)
	require.True(t, bytes.Equal(second[testBlock1Size:2*testBlock1Size], resp.body), "unexpected block")
	require.Equal(t, 1, calls)
}

// A response sent by WriteMessage carries no request, so it must not answer a
// later request that reuses its token for another resource.
func TestBlock2WriteMessageTransferDoesNotAnswerLaterRequest(t *testing.T) {
	for _, test := range []struct {
		name         string
		code         codes.Code
		observe      *uint32
		changedToken bool
	}{
		{name: "GET declined Observe", code: codes.GET, observe: observeValue(0)},
		{name: "GET declined Observe changed token", code: codes.GET, observe: observeValue(0), changedToken: true},
		{name: "GET", code: codes.GET},
		{name: "DELETE", code: codes.DELETE},
	} {
		t.Run(test.name, func(t *testing.T) {
			r := newBlock1Receiver(t, time.Minute)
			token := message.Token{0x52}
			other := bytes.Repeat([]byte{7}, reuseResponseSize)
			body := bytes.Repeat([]byte{8}, reuseResponseSize)
			r.writeLargeMessage(codes.Content, token, nil, other)

			calls := 0
			handler := largeHandler(t, &calls, body, nil)
			resp := r.handleBlock2(block2ReuseRequest{code: test.code, token: token, path: reusePath, observe: test.observe}, handler)
			require.True(t, bytes.Equal(body[:testBlock1Size], resp.body), "unexpected block")
			require.False(t, resp.observe)

			next := token
			if test.changedToken {
				next = message.Token{0x53}
			}
			resp = r.handleBlock2(block2ReuseRequest{code: test.code, token: next, path: reusePath, block: blockNum(1)}, handler)
			require.True(t, bytes.Equal(body[testBlock1Size:2*testBlock1Size], resp.body), "unexpected block")
		})
	}
}

// The token fallback for WriteMessage transfers must only resume stored
// responses, never this endpoint's own outgoing request.
func TestBlock2ContinuationDoesNotResumeOutgoingRequest(t *testing.T) {
	r := newBlock1Receiver(t, time.Minute)
	token := message.Token{0x54}
	r.writeLargeMessage(codes.PUT, token, nil, bytes.Repeat([]byte{9}, reuseResponseSize))

	body := bytes.Repeat([]byte{8}, reuseResponseSize)
	calls := 0
	resp := r.handleBlock2(block2ReuseRequest{code: codes.GET, token: token, path: reusePath, block: blockNum(1)}, largeHandler(t, &calls, body, nil))
	require.Equal(t, 1, calls, "the continuation must regenerate the representation")
	require.Equal(t, codes.Content, resp.code)
	require.True(t, bytes.Equal(body[testBlock1Size:2*testBlock1Size], resp.body), "unexpected block")
}

// A continuation with the token of a declined Observe registration resumes
// that registration's response even when another transfer of the same
// resource is stored.
func TestBlock2DeclinedObserveContinuationPrefersOwnToken(t *testing.T) {
	r := newBlock1Receiver(t, time.Minute)
	body := bytes.Repeat([]byte{4}, reuseResponseSize)
	calls := 0
	handler := largeHandler(t, &calls, body, nil)
	resp := r.handleBlock2(block2ReuseRequest{code: codes.GET, token: message.Token{0x61}, path: reusePath, observe: observeValue(0)}, handler)
	require.False(t, resp.observe)
	r.handleBlock2(block2ReuseRequest{code: codes.GET, token: message.Token{0x62}, path: reusePath}, handler)
	require.Equal(t, 2, calls)

	resp = r.handleBlock2(block2ReuseRequest{code: codes.GET, token: message.Token{0x61}, path: reusePath, block: blockNum(1)}, handler)
	require.True(t, bytes.Equal(body[testBlock1Size:2*testBlock1Size], resp.body), "unexpected block")
	require.Equal(t, 2, calls, "the continuation must use the stored response")
}

// An Observe registration or deregistration starts a new exchange (RFC 7641
// §3.1, §3.6), so it reaches the handler even when it reuses the token of a
// stored response of the same resource.
func TestBlock2ObserveRequestWithReusedTokenReachesHandler(t *testing.T) {
	for _, observe := range []uint32{0, 1} {
		t.Run(map[uint32]string{0: "register", 1: "deregister"}[observe], func(t *testing.T) {
			r := newBlock1Receiver(t, time.Minute)
			token := message.Token{0x63}
			body := bytes.Repeat([]byte{4}, reuseResponseSize)
			calls := 0
			// A declined registration is stored like a plain GET response.
			handler := largeHandler(t, &calls, body, nil)
			r.handleBlock2(block2ReuseRequest{code: codes.GET, token: token, path: reusePath, observe: observeValue(0)}, handler)
			r.handleBlock2(block2ReuseRequest{code: codes.GET, token: token, path: reusePath, observe: observeValue(observe), block: blockNum(0)}, handler)
			require.Equal(t, 2, calls)
		})
	}
}

// GET notifications are not stored, so the continuation of an accepted
// registration regenerates the representation. It must not resume a response
// that WriteMessage sent earlier with the same token.
func TestBlock2ObserveContinuationDoesNotResumeEarlierWriteMessage(t *testing.T) {
	r := newBlock1Receiver(t, time.Minute)
	token := message.Token{0x55}
	r.writeLargeMessage(codes.Content, token, nil, bytes.Repeat([]byte{7}, reuseResponseSize))

	body := bytes.Repeat([]byte{8}, reuseResponseSize)
	calls := 0
	handler := largeHandler(t, &calls, body, observeValue(1))
	resp := r.handleBlock2(block2ReuseRequest{code: codes.GET, token: token, path: reusePath, observe: observeValue(0)}, handler)
	require.True(t, resp.observe)
	resp = r.handleBlock2(block2ReuseRequest{code: codes.GET, token: token, path: reusePath, block: blockNum(1)}, handler)
	require.True(t, bytes.Equal(body[testBlock1Size:2*testBlock1Size], resp.body), "unexpected block")
	require.Equal(t, 2, calls)
}

// A continuation with a changed token and the Request-Tag of its request
// resumes the transfer of that request even when WriteMessage has since stored
// a response with the token of the continuation.
func TestBlock2ChangedTokenContinuationPrefersRequestTag(t *testing.T) {
	for _, method := range []codes.Code{codes.GET, codes.POST, codes.PUT, codes.FETCH, codes.PATCH, codes.IPATCH} {
		t.Run(method.String(), func(t *testing.T) {
			r := newBlock1Receiver(t, time.Minute)
			body := bytes.Repeat([]byte{8}, reuseResponseSize)
			calls := 0
			handler := largeHandler(t, &calls, body, nil)
			request := block2ReuseRequest{code: method, token: message.Token{0x56}, path: reusePath, requestTag: []byte("tag")}
			if method != codes.GET {
				request.body = []byte("request")
			}
			r.handleBlock2(request, handler)

			next := message.Token{0x57}
			r.writeLargeMessage(codes.Content, next, nil, bytes.Repeat([]byte{7}, reuseResponseSize))
			resp := r.handleBlock2(block2ReuseRequest{code: method, token: next, path: reusePath, block: blockNum(1), requestTag: []byte("tag")}, handler)
			require.True(t, bytes.Equal(body[testBlock1Size:2*testBlock1Size], resp.body), "unexpected block")
			require.Equal(t, 1, calls)
		})
	}
}

// A client that stops after block 0 has ended the exchange, so it may reuse
// the token (RFC 7252 §5.3.1). The new request reaches the handler and gets a
// fresh representation (RFC 7959 §2.4), not the abandoned transfer.
func TestBlock2InitialRequestReplacesAbandonedTransfer(t *testing.T) {
	for _, test := range []struct {
		name  string
		block *int64
		path  string
	}{
		{name: "same resource", path: reusePath},
		{name: "same resource with Block2 num 0", path: reusePath, block: blockNum(0)},
		{name: "other resource", path: "/other"},
	} {
		t.Run(test.name, func(t *testing.T) {
			r := newBlock1Receiver(t, time.Minute)
			token := message.Token{0x58}
			first := bytes.Repeat([]byte{1}, reuseResponseSize)
			second := bytes.Repeat([]byte{2}, reuseResponseSize)
			calls := 0
			resp := r.handleBlock2(block2ReuseRequest{code: codes.GET, token: token, path: reusePath}, largeHandler(t, &calls, first, nil))
			require.True(t, bytes.Equal(first[:testBlock1Size], resp.body), "unexpected block")

			resp = r.handleBlock2(block2ReuseRequest{code: codes.GET, token: token, path: test.path, block: test.block}, largeHandler(t, &calls, second, nil))
			require.Equal(t, codes.Content, resp.code)
			require.True(t, bytes.Equal(second[:testBlock1Size], resp.body), "unexpected block")
			require.Equal(t, 2, calls)

			resp = r.handleBlock2(block2ReuseRequest{code: codes.GET, token: token, path: test.path, block: blockNum(1)}, largeHandler(t, &calls, second, nil))
			require.True(t, bytes.Equal(second[testBlock1Size:2*testBlock1Size], resp.body), "unexpected block")
			require.Equal(t, 2, calls)
		})
	}
}

// WriteMessage takes the identity of an OSCORE notification from the
// RequestInfo in its context. With it, the notification replaces the stored
// FETCH notification of that identity; without it, the notification is not
// attributed to the identity and the stored transfer is left untouched.
func TestBlock2ProtectedNotificationSupersedesOnlyWithRequestInfo(t *testing.T) {
	for _, withInfo := range []bool{true, false} {
		t.Run(map[bool]string{true: "with RequestInfo", false: "without RequestInfo"}[withInfo], func(t *testing.T) {
			r := newBlock1Receiver(t, time.Minute)
			info := &oscore.RequestInfo{Protected: true, RecipientID: []byte(testClientARecipientID)}
			token := message.Token{0x59}
			first := bytes.Repeat([]byte{1}, reuseResponseSize)
			calls := 0
			handler := largeHandler(t, &calls, first, observeValue(1))
			resp := r.handleBlock2(block2ReuseRequest{code: codes.FETCH, token: token, path: reusePath, observe: observeValue(0), body: []byte("q"), info: info}, handler)
			require.True(t, resp.observe)

			var notificationInfo *oscore.RequestInfo
			if withInfo {
				notificationInfo = info
			}
			second := bytes.Repeat([]byte{2}, reuseResponseSize)
			r.writeLargeMessageWithRequestInfo(codes.Content, token, observeValue(2), second, notificationInfo)

			resp = r.handleBlock2(block2ReuseRequest{code: codes.FETCH, token: token, path: reusePath, block: blockNum(1), info: info}, handler)
			if withInfo {
				require.True(t, bytes.Equal(second[testBlock1Size:2*testBlock1Size], resp.body), "unexpected block")
			} else {
				require.True(t, bytes.Equal(first[testBlock1Size:2*testBlock1Size], resp.body), "unexpected block")
			}
			require.Equal(t, 1, calls)
		})
	}
}

// A client may reuse the token of an abandoned transfer and start a request
// for another resource directly with a later block (RFC 7959 §2.4). The block
// must come from the requested resource.
func TestBlock2ContinuationWithReusedTokenForOtherResource(t *testing.T) {
	for _, method := range []codes.Code{codes.GET, codes.DELETE, codes.POST, codes.FETCH} {
		t.Run(method.String(), func(t *testing.T) {
			r := newBlock1Receiver(t, time.Minute)
			token := message.Token{0x5a}
			first := bytes.Repeat([]byte{1}, reuseResponseSize)
			second := bytes.Repeat([]byte{2}, reuseResponseSize)
			calls := 0
			var body []byte
			if method == codes.POST || method == codes.FETCH {
				body = []byte("q")
			}
			resp := r.handleBlock2(block2ReuseRequest{code: method, token: token, path: reusePath, body: body}, largeHandler(t, &calls, first, nil))
			require.True(t, bytes.Equal(first[:testBlock1Size], resp.body), "unexpected block")

			resp = r.handleBlock2(block2ReuseRequest{code: method, token: token, path: "/other", block: blockNum(1)}, largeHandler(t, &calls, second, nil))
			require.False(t, bytes.Equal(first[testBlock1Size:2*testBlock1Size], resp.body), "a block of another resource was served")
			if method == codes.GET || method == codes.DELETE {
				require.True(t, bytes.Equal(second[testBlock1Size:2*testBlock1Size], resp.body), "unexpected block")
				require.Equal(t, 2, calls)
			}
		})
	}
}

// A transfer whose last block is requested with the token it was stored with
// ends its exchange and is removed, also when the continuation found it under
// another key than its own.
func TestBlock2LastBlockWithOriginalTokenRemovesTransfer(t *testing.T) {
	r := newBlock1Receiver(t, time.Minute)
	token := message.Token{0x5b}
	body := bytes.Repeat([]byte{7}, reuseResponseSize)
	r.writeLargeMessage(codes.Content, token, nil, body)
	calls := 0
	handler := largeHandler(t, &calls, body, nil)
	for num := int64(1); num <= 2; num++ {
		resp := r.handleBlock2(block2ReuseRequest{code: codes.GET, token: token, path: reusePath, block: blockNum(num)}, handler)
		require.Equal(t, codes.Content, resp.code)
	}
	require.Zero(t, calls)
	require.Zero(t, r.bw.sendingMessagesCache.Length())
}

// A plain FETCH that reuses the token of a FETCH observation is a new
// request (RFC 7252 §5.3.1): it reaches the handler and is answered without
// Observe, whether the observation ended with a large final response whose
// rest the client did not fetch, or is still registered.
func TestBlock2PlainFetchWithTokenOfObservationReachesHandler(t *testing.T) {
	for _, test := range []struct {
		name  string
		ended bool
		block *int64
	}{
		{name: "ended", ended: true},
		{name: "ended with Block2 num 0", ended: true, block: blockNum(0)},
		{name: "registered"},
		{name: "registered with Block2 num 0", block: blockNum(0)},
	} {
		t.Run(test.name, func(t *testing.T) {
			r := newBlock1Receiver(t, time.Minute)
			token := message.Token{0x5c}
			first := bytes.Repeat([]byte{1}, reuseResponseSize)
			fresh := bytes.Repeat([]byte{3}, reuseResponseSize)
			calls := 0
			resp := r.handleBlock2(block2ReuseRequest{code: codes.FETCH, token: token, path: reusePath, observe: observeValue(0), body: []byte("q")}, largeHandler(t, &calls, first, observeValue(1)))
			require.True(t, resp.observe)
			if test.ended {
				r.writeLargeMessage(codes.Content, token, nil, bytes.Repeat([]byte{2}, reuseResponseSize))
			}

			resp = r.handleBlock2(block2ReuseRequest{code: codes.FETCH, token: token, path: reusePath, block: test.block, body: []byte("q")}, largeHandler(t, &calls, fresh, nil))
			require.Equal(t, codes.Content, resp.code)
			require.False(t, resp.observe)
			require.True(t, bytes.Equal(fresh[:testBlock1Size], resp.body), "unexpected block")
			require.Equal(t, 2, calls)

			// Reusing the token ends the observation (RFC 7641 §4.1): its
			// transfer is gone, and a continuation gets the new response.
			r.bw.sendingMessagesCache.Range(func(_ blockwiseKey, element *cache.Element[*sendingMessage]) bool {
				require.False(t, element.Data().observation, "the observation transfer must be dropped")
				return true
			})
			resp = r.handleBlock2(block2ReuseRequest{code: codes.FETCH, token: token, path: reusePath, block: blockNum(1)}, largeHandler(t, &calls, fresh, nil))
			require.Equal(t, codes.Content, resp.code)
			require.False(t, resp.observe)
			require.True(t, bytes.Equal(fresh[testBlock1Size:2*testBlock1Size], resp.body), "unexpected block")
			require.Equal(t, 2, calls)
		})
	}
}

// Transfers of two OSCORE identities with the same token stay apart: a
// continuation of identity B resumes the response written for B, never the
// transfer stored for identity A, and A's transfer stays resumable.
func TestBlock2WriteMessageContinuationKeepsIdentitiesApart(t *testing.T) {
	r := newBlock1Receiver(t, time.Minute)
	clientA := &oscore.RequestInfo{Protected: true, RecipientID: []byte(testClientARecipientID)}
	clientB := &oscore.RequestInfo{Protected: true, RecipientID: []byte("client-b")}
	token := message.Token{0x5d}
	bodyA := bytes.Repeat([]byte{1}, reuseResponseSize)
	bodyB := bytes.Repeat([]byte{2}, reuseResponseSize)
	calls := 0
	handler := largeHandler(t, &calls, bodyA, nil)
	resp := r.handleBlock2(block2ReuseRequest{code: codes.GET, token: token, path: reusePath, info: clientA}, handler)
	require.True(t, bytes.Equal(bodyA[:testBlock1Size], resp.body), "unexpected block")

	r.writeLargeMessageWithRequestInfo(codes.Content, token, nil, bodyB, clientB)

	resp = r.handleBlock2(block2ReuseRequest{code: codes.GET, token: token, path: reusePath, block: blockNum(1), info: clientB}, handler)
	require.True(t, bytes.Equal(bodyB[testBlock1Size:2*testBlock1Size], resp.body), "identity B must get its own response")
	resp = r.handleBlock2(block2ReuseRequest{code: codes.GET, token: token, path: reusePath, block: blockNum(1), info: clientA}, handler)
	require.True(t, bytes.Equal(bodyA[testBlock1Size:2*testBlock1Size], resp.body), "identity A must keep its transfer")
	require.Equal(t, 1, calls)
}

// The first block answers the request the handler answered, so it keeps the
// control message the handler set on the response. A later block answers
// another request and is sent from that request's endpoint by the connection.
func TestBlock2FirstBlockKeepsHandlerControlMessage(t *testing.T) {
	r := newBlock1Receiver(t, time.Minute)
	token := message.Token{0x54}
	body := bytes.Repeat([]byte{9}, reuseResponseSize)
	chosen := &coapNet.ControlMessage{IfIndex: 7}
	calls := 0
	handler := func(w *responsewriter.ResponseWriter[*testClient], _ *pool.Message) {
		calls++
		require.NoError(t, w.SetResponse(codes.Content, message.TextPlain, bytes.NewReader(body)))
		w.Message().SetControlMessage(chosen)
	}

	resp := r.handleBlock2(block2ReuseRequest{code: codes.GET, token: token, path: reusePath}, handler)
	require.True(t, bytes.Equal(body[:testBlock1Size], resp.body), "unexpected block")
	require.Same(t, chosen, resp.controlMessage)

	resp = r.handleBlock2(block2ReuseRequest{code: codes.GET, token: token, path: reusePath, block: blockNum(1)}, handler)
	require.True(t, bytes.Equal(body[testBlock1Size:2*testBlock1Size], resp.body), "unexpected block")
	require.Nil(t, resp.controlMessage)
	require.Equal(t, 1, calls)
}

// A notification sent in blocks without an ETag of the application gets one
// derived from its body, so a client continuing the transfer after a newer
// notification replaced it sees an ETag of another representation and does
// not combine blocks of both (RFC 7959 sections 2.4 and 2.6).
func TestBlock2ReplacedNotificationContinuationHasAnotherETag(t *testing.T) {
	r := newBlock1Receiver(t, time.Minute)
	token := message.Token{0x5a}
	first := bytes.Repeat([]byte{1}, reuseResponseSize)
	second := bytes.Repeat([]byte{2}, reuseResponseSize)
	calls := 0
	handler := largeHandler(t, &calls, first, observeValue(1))
	resp := r.handleBlock2(block2ReuseRequest{code: codes.FETCH, token: token, path: reusePath, observe: observeValue(0), body: []byte("q")}, handler)
	require.Equal(t, codes.Content, resp.code)
	firstETag, err := message.GetETag(bytes.NewReader(first))
	require.NoError(t, err)
	require.Equal(t, firstETag, resp.etag)

	r.writeLargeMessage(codes.Content, token, observeValue(2), second)

	resp = r.handleBlock2(block2ReuseRequest{code: codes.FETCH, token: token, path: reusePath, block: blockNum(1)}, handler)
	require.Equal(t, codes.Content, resp.code)
	secondETag, err := message.GetETag(bytes.NewReader(second))
	require.NoError(t, err)
	require.Equal(t, secondETag, resp.etag, "the block of the newer notification carries its ETag")
	require.NotEqual(t, firstETag, resp.etag)
}

// A continuation with the token of a response stored by WriteMessage reads that
// response, and not that of another request with the same options.
func TestWriteMessageBlock2ContinuationPrefersItsToken(t *testing.T) {
	for _, method := range []codes.Code{codes.GET, codes.POST, codes.PUT, codes.PATCH, codes.IPATCH} {
		t.Run(method.String(), func(t *testing.T) {
			r := newBlock1Receiver(t, time.Minute)
			other := bytes.Repeat([]byte("a"), reuseResponseSize)
			own := bytes.Repeat([]byte("m"), reuseResponseSize)
			handler := func(w *responsewriter.ResponseWriter[*testClient], _ *pool.Message) {
				require.NoError(t, w.SetResponse(codes.Changed, message.TextPlain, bytes.NewReader(other)))
			}
			r.handleBlock2(block2ReuseRequest{code: method, token: message.Token{1}, path: reusePath, body: []byte("first")}, handler)
			r.writeLargeMessage(codes.Changed, message.Token{2}, nil, own)

			resp := r.handleBlock2(block2ReuseRequest{code: method, token: message.Token{2}, path: reusePath, block: blockNum(1)}, handler)
			require.Equal(t, codes.Changed, resp.code)
			require.True(t, bytes.Equal(own[testBlock1Size:2*testBlock1Size], resp.body), "a block of another response was served")

			// The other transfer goes on with its own token.
			resp = r.handleBlock2(block2ReuseRequest{code: method, token: message.Token{1}, path: reusePath, block: blockNum(1)}, handler)
			require.True(t, bytes.Equal(other[testBlock1Size:2*testBlock1Size], resp.body))
		})
	}
}

// A continuation reads the transfer of its own request also when WriteMessage
// stored another response with the same token, before or after it.
func TestWriteMessageKeepsBlock2TransferOfSameToken(t *testing.T) {
	for _, method := range []codes.Code{codes.POST, codes.PUT, codes.FETCH, codes.PATCH, codes.IPATCH} {
		for _, writeFirst := range []bool{true, false} {
			t.Run(fmt.Sprintf("%v write first %v", method, writeFirst), func(t *testing.T) {
				r := newBlock1Receiver(t, time.Minute)
				own := bytes.Repeat([]byte("a"), reuseResponseSize)
				written := bytes.Repeat([]byte("m"), reuseResponseSize)
				token := message.Token{1}
				handler := func(w *responsewriter.ResponseWriter[*testClient], _ *pool.Message) {
					require.NoError(t, w.SetResponse(codes.Changed, message.TextPlain, bytes.NewReader(own)))
				}
				if writeFirst {
					r.writeLargeMessage(codes.Changed, token, nil, written)
				}
				r.handleBlock2(block2ReuseRequest{code: method, token: token, path: reusePath, body: []byte("request")}, handler)
				if !writeFirst {
					r.writeLargeMessage(codes.Changed, token, nil, written)
				}
				resp := r.handleBlock2(block2ReuseRequest{code: method, token: token, path: reusePath, block: blockNum(1)}, handler)
				require.Equal(t, codes.Changed, resp.code)
				require.True(t, bytes.Equal(own[testBlock1Size:2*testBlock1Size], resp.body))
			})
		}
	}
}
