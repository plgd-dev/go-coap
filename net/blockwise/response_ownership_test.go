package blockwise

import (
	"bytes"
	"context"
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

type failingSeekBody struct{}

func (failingSeekBody) Read([]byte) (int, error) {
	return 0, errors.New("read should not be reached")
}

func (failingSeekBody) Seek(int64, int) (int64, error) {
	return 0, errors.New("seek failed")
}

type messageReuseClient struct {
	free []*pool.Message
}

func (c *messageReuseClient) AcquireMessage(ctx context.Context) *pool.Message {
	if len(c.free) == 0 {
		return pool.NewMessage(ctx)
	}
	last := len(c.free) - 1
	msg := c.free[last]
	c.free = c.free[:last]
	msg.Reset()
	msg.SetContext(ctx)
	return msg
}

func (c *messageReuseClient) ReleaseMessage(msg *pool.Message) {
	msg.Reset()
	c.free = append(c.free, msg)
}

func TestDeliveredResponseCanBeReusedBeforeHandlerReturns(t *testing.T) {
	cc := newTestClient()
	bw := New(cc, time.Minute, func(err error) { t.Error(err) }, nil)
	response := pool.NewMessage(context.Background())
	response.SetCode(codes.Changed)
	response.SetToken([]byte("response"))
	writer := responsewriter.New(cc.AcquireMessage(context.Background()), cc)
	writer.Message().SetCode(codes.Changed)
	defer cc.ReleaseMessage(writer.Message())

	_, err := bw.handleReceivedMessage(writer, response, snapshotReceivedMessage(response), incomingMessageContext[*testClient]{
		maxSZX:         SZX1024,
		maxMessageSize: 65535,
		remoteAddr:     &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 5683},
		exchangeKey:    blockwiseKey{1},
		identity:       blockProtectionIdentityFor(response),
		next: func(_ *responsewriter.ResponseWriter[*testClient], delivered *pool.Message) {
			// A receiving application may immediately release and reuse its response.
			delivered.Reset()
			delivered.SetCode(codes.PUT)
			delivered.SetOptionUint32(message.Block1, 0)
		},
	})
	require.NoError(t, err)
	require.False(t, writer.Message().HasOption(message.Block1),
		"reused response metadata must not be interpreted as a new request")
}

func TestBlockwiseErrorKeepsTokenAfterReceivedMessageReuse(t *testing.T) {
	cc := &messageReuseClient{}
	bw := New(cc, time.Minute, func(error) {}, nil)
	token := message.Token("original-token")
	request := cc.AcquireMessage(context.Background())
	request.SetCode(codes.GET)
	request.SetType(message.Confirmable)
	request.SetToken(token)
	block, err := EncodeBlockOption(SZX16, 0, false)
	require.NoError(t, err)
	request.SetOptionUint32(message.Block2, block)
	writer := responsewriter.New(cc.AcquireMessage(context.Background()), cc)
	writer.Message().SetCode(codes.Content)
	writer.Message().SetBody(failingSeekBody{})
	defer cc.ReleaseMessage(writer.Message())

	var reused *pool.Message
	nextCalled := false
	bw.HandleWithResult(writer, request, SZX16, 1152, &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 5683},
		func(_ *responsewriter.ResponseWriter[*messageReuseClient], delivered *pool.Message) {
			nextCalled = true
			cc.ReleaseMessage(delivered)
			reused = cc.AcquireMessage(context.Background())
			reused.Reset()
			reused.SetToken([]byte("reused-token"))
		})
	require.True(t, nextCalled)
	require.Same(t, request, reused, "the incoming message should be reused from the pool")
	cc.ReleaseMessage(reused)

	require.Equal(t, codes.RequestEntityIncomplete, writer.Message().Code())
	require.Equal(t, token, writer.Message().Token(), "the BlockWise error response must retain the original token")
}

func TestGetSentRequestReturnsOwnedCopies(t *testing.T) {
	cc := newTestClient()
	bw := New(cc, time.Minute, func(err error) { t.Error(err) }, nil)
	token := message.Token("tracked-request")
	remote := &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 5683}
	request := cc.AcquireMessage(context.Background())
	request.SetCode(codes.GET)
	request.SetToken(token)
	request.SetBody(bytes.NewReader([]byte("retained request")))
	sending := newSendingMessage(request)
	sending.trackedRequest = true
	sending.peerEndpoint = remote.String()
	entry := cache.NewElement(sending, time.Now().Add(time.Minute), nil)
	key := tokenExchangeKey(token)
	_, loaded := bw.sendingMessagesCache.LoadOrStore(key, entry)
	require.False(t, loaded)
	defer func() {
		bw.sendingMessagesCache.Delete(key)
		cc.ReleaseMessage(request)
	}()

	firstCopy := bw.getSentRequest(key, token, remote)
	require.NotNil(t, firstCopy)
	require.NotSame(t, request, firstCopy)
	cc.ReleaseMessage(firstCopy)
	secondCopy := bw.getSentRequest(key, token, remote)
	require.NotNil(t, secondCopy)
	require.NotSame(t, request, secondCopy)
	cc.ReleaseMessage(secondCopy)
	require.Same(t, request, entry.Data().Message)
	require.Equal(t, codes.GET, request.Code())
	require.NotNil(t, request.Body())
}

func TestDoRemovesSendingCacheEntryOnEveryReturnPath(t *testing.T) {
	requestErr := errors.New("request failed")
	tests := []struct {
		name        string
		cancel      bool
		callbackErr error
		wantErr     error
	}{
		{name: "success"},
		{name: "callback error", callbackErr: requestErr, wantErr: requestErr},
		{name: "canceled context", cancel: true, wantErr: context.Canceled},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			cc := newTestClient()
			bw := New(cc, time.Minute, func(err error) { t.Error(err) }, nil)
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			if test.cancel {
				cancel()
			}

			token := message.Token("do-cache-cleanup-" + test.name)
			request := cc.AcquireMessage(ctx)
			defer cc.ReleaseMessage(request)
			request.SetCode(codes.GET)
			request.SetToken(token)

			response, err := bw.Do(request, SZX1024, 65535, nil,
				func(*pool.Message) (*pool.Message, error) {
					if test.cancel {
						return nil, ctx.Err()
					}
					if test.callbackErr != nil {
						return nil, test.callbackErr
					}
					result := cc.AcquireMessage(ctx)
					result.SetCode(codes.Content)
					return result, nil
				})
			if test.wantErr != nil {
				require.ErrorIs(t, err, test.wantErr)
			} else {
				require.NoError(t, err)
				require.NotNil(t, response)
				cc.ReleaseMessage(response)
			}
			require.Nil(t, bw.sendingMessagesCache.Load(tokenExchangeKey(token)),
				"Do must remove its tracked request after returning")
		})
	}
}

func TestHandleWithResultDoesNotMatchRemovedTransfer(t *testing.T) {
	cc := newTestClient()
	bw := New(cc, time.Minute, func(err error) { t.Error(err) }, nil)
	token := message.Token("tracked-request")
	request := cc.AcquireMessage(context.Background())
	request.SetCode(codes.GET)
	request.SetToken(token)
	request.SetBody(bytes.NewReader([]byte("retained request")))
	entry := cache.NewElement(newSendingMessage(request), time.Now().Add(time.Minute), nil)
	key := tokenExchangeKey(token)
	_, loaded := bw.sendingMessagesCache.LoadOrStore(key, entry)
	require.False(t, loaded)
	defer cc.ReleaseMessage(request)

	remote := &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 5683}
	response := pool.NewMessage(context.Background())
	defer cc.ReleaseMessage(response)
	response.SetCode(codes.Content)
	response.SetType(message.Confirmable)
	response.SetToken(token)
	block, err := EncodeBlockOption(SZX16, 0, false)
	require.NoError(t, err)
	response.SetOptionUint32(message.Block2, block)
	bw.sendingMessagesCache.Delete(key)
	writer := responsewriter.New(cc.AcquireMessage(context.Background()), cc)
	defer cc.ReleaseMessage(writer.Message())
	nextCalled := false
	matched := bw.HandleWithResult(writer, response, SZX16, 1152, remote,
		func(*responsewriter.ResponseWriter[*testClient], *pool.Message) { nextCalled = true })
	require.True(t, nextCalled, "unpaired confirmable response proceeds to its caller")
	require.False(t, matched, "a transfer removed after precheck is not a matched response")
}

func TestHandleDoesNotReplyToUnpairedAcknowledgementResponse(t *testing.T) {
	cc := newTestClient()
	var reported []error
	bw := New(cc, time.Minute, func(err error) { reported = append(reported, err) }, nil)
	response := cc.AcquireMessage(context.Background())
	defer cc.ReleaseMessage(response)
	response.SetCode(codes.Content)
	response.SetType(message.Acknowledgement)
	response.SetToken(message.Token("unpaired-response"))
	block, err := EncodeBlockOption(SZX16, 1, true)
	require.NoError(t, err)
	response.SetOptionUint32(message.Block2, block)
	writer := responsewriter.New(cc.AcquireMessage(context.Background()), cc)
	defer cc.ReleaseMessage(writer.Message())

	nextCalled := false
	matched := bw.HandleWithResult(writer, response, SZX16, uint32(SZX16.Size()), nil,
		func(*responsewriter.ResponseWriter[*testClient], *pool.Message) { nextCalled = true })
	require.False(t, matched)
	require.False(t, nextCalled)
	require.Equal(t, codes.Empty, writer.Message().Code())
	require.Len(t, reported, 1)
}

func TestBlock2ResponseFromWrongEndpointIsUnmatched(t *testing.T) {
	correctRemote := &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 5683}
	wrongRemote := &net.UDPAddr{IP: net.IPv4(127, 0, 0, 2), Port: 5683}
	for _, test := range []struct {
		name         string
		responsePeer net.Addr
		wantMatched  bool
	}{
		{name: "correct endpoint", responsePeer: correctRemote, wantMatched: true},
		{name: "wrong endpoint", responsePeer: wrongRemote},
	} {
		t.Run(test.name, func(t *testing.T) {
			cc := newTestClient()
			bw := New(cc, time.Minute, func(err error) { t.Error(err) }, nil)
			token := message.Token("endpoint-request")
			request := cc.AcquireMessage(context.Background())
			defer cc.ReleaseMessage(request)
			request.SetCode(codes.GET)
			request.SetToken(token)
			response := pool.NewMessage(context.Background())
			defer cc.ReleaseMessage(response)
			response.SetCode(codes.Content)
			response.SetType(message.Confirmable)
			response.SetToken(token)
			block, err := EncodeBlockOption(SZX16, 0, false)
			require.NoError(t, err)
			response.SetOptionUint32(message.Block2, block)
			writer := responsewriter.New(cc.AcquireMessage(context.Background()), cc)
			defer cc.ReleaseMessage(writer.Message())

			nextCalled := false
			matched := false
			received, err := bw.Do(request, SZX16, 1152, correctRemote, func(*pool.Message) (*pool.Message, error) {
				matched = bw.HandleWithResult(writer, response, SZX16, 1152, test.responsePeer,
					func(_ *responsewriter.ResponseWriter[*testClient], delivered *pool.Message) {
						nextCalled = true
						delivered.SetCode(codes.PUT)
					})
				result := cc.AcquireMessage(context.Background())
				result.SetCode(codes.Content)
				return result, nil
			})
			require.NoError(t, err)
			cc.ReleaseMessage(received)
			require.True(t, nextCalled)
			require.Equal(t, test.wantMatched, matched)
		})
	}
}

func TestCachedOutgoingBlock2ResponseDoesNotMatchIncomingResponse(t *testing.T) {
	cc := newTestClient()
	bw := New(cc, time.Minute, func(err error) { t.Error(err) }, nil)
	token := message.Token("outgoing-response")
	remote := &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 5683}
	exchangeKey, err := getExchangeKey(token, remote)
	require.NoError(t, err)

	cachedResponse := cc.AcquireMessage(context.Background())
	cachedResponse.SetCode(codes.Content)
	cachedResponse.SetToken(token)
	cachedResponse.SetBody(bytes.NewReader([]byte("cached response body")))
	sending := newSendingMessage(cachedResponse)
	sending.requestCode = codes.GET
	sending.endpoint = remote.String()
	_, loaded := bw.sendingMessagesCache.LoadOrStore(exchangeKey,
		cache.NewElement(sending, time.Now().Add(time.Minute), nil))
	require.False(t, loaded)
	defer func() {
		bw.sendingMessagesCache.Delete(exchangeKey)
		cc.ReleaseMessage(cachedResponse)
	}()

	response := cc.AcquireMessage(context.Background())
	defer cc.ReleaseMessage(response)
	response.SetCode(codes.Content)
	response.SetType(message.Confirmable)
	response.SetToken(token)
	block, err := EncodeBlockOption(SZX16, 0, false)
	require.NoError(t, err)
	response.SetOptionUint32(message.Block2, block)
	writer := responsewriter.New(cc.AcquireMessage(context.Background()), cc)
	defer cc.ReleaseMessage(writer.Message())

	nextCalled := false
	matched := bw.HandleWithResult(writer, response, SZX16, 1152, remote,
		func(*responsewriter.ResponseWriter[*testClient], *pool.Message) { nextCalled = true })
	require.True(t, nextCalled, "unpaired confirmable responses proceed to the caller for rejection")
	require.False(t, matched, "a cached outgoing response is not a tracked request")
}

// With SetRequireBlock2ETag, a 2.05 response sent in blocks without an ETag
// is rejected at its first block, and Do returns the rejection.
func TestBlock2MultiBlockResponseWithoutETagIsRejected(t *testing.T) {
	cc := newTestClient()
	var reported []error
	bw := New(cc, time.Minute, func(err error) { reported = append(reported, err) }, nil)
	bw.SetRequireBlock2ETag(true)
	remote := &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 5683}
	request := cc.AcquireMessage(context.Background())
	defer cc.ReleaseMessage(request)
	request.SetCode(codes.GET)
	request.SetToken(message.Token("missing-etag"))
	require.NoError(t, request.SetPath("/resource"))

	errNoResponse := errors.New("no response")
	answered := true
	received, err := bw.Do(request, SZX16, 1152, remote, func(req *pool.Message) (*pool.Message, error) {
		response := cc.AcquireMessage(context.Background())
		defer cc.ReleaseMessage(response)
		response.SetCode(codes.Content)
		response.SetType(message.Confirmable)
		response.SetToken(request.Token())
		response.SetBody(bytes.NewReader(bytes.Repeat([]byte("a"), int(SZX16.Size()))))
		block, err := EncodeBlockOption(SZX16, 0, true)
		require.NoError(t, err)
		response.SetOptionUint32(message.Block2, block)

		writer := responsewriter.New(cc.AcquireMessage(context.Background()), cc)
		defer cc.ReleaseMessage(writer.Message())
		bw.HandleWithResult(writer, response, SZX16, 1152, remote,
			func(*responsewriter.ResponseWriter[*testClient], *pool.Message) {
				t.Fatal("an incomplete response must not be delivered")
			})
		answered = writer.Message().IsModified()
		// A client waits for the response or for ResponseFailed.
		select {
		case <-ResponseFailed(req.Context()):
			return nil, ResponseError(req.Context())
		default:
			return nil, errNoResponse
		}
	})
	require.ErrorIs(t, err, ErrBlock2ETagMismatch, "the wait of Do ends with the rejection")
	require.Equal(t, context.Background(), request.Context(), "Do leaves the context of the request as it was")
	require.Nil(t, received)
	require.False(t, answered, "a rejected response is not answered with a request-side error")
	require.ErrorIs(t, errors.Join(reported...), ErrRequestEntityIncomplete)
	require.Zero(t, bw.receivingMessagesCache.Length(), "rejected response must not retain partial body")
}

// TestBlock2ObserveResponseWithoutETagFailsDo checks that the rejection of the
// first notification, whose blocks continue under a token of their own, ends
// the wait of the Do that registered the observation.
func TestBlock2ObserveResponseWithoutETagFailsDo(t *testing.T) {
	cc := newTestClient()
	var reported []error
	bw := New(cc, time.Minute, func(err error) { reported = append(reported, err) }, nil)
	bw.SetRequireBlock2ETag(true)
	remote := &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 5683}
	request := cc.AcquireMessage(context.Background())
	defer cc.ReleaseMessage(request)
	request.SetCode(codes.GET)
	request.SetToken(message.Token("observe-missing-etag"))
	require.NoError(t, request.SetPath("/resource"))
	request.SetObserve(0)

	errNoResponse := errors.New("no response")
	answered := true
	received, err := bw.Do(request, SZX16, 1152, remote, func(req *pool.Message) (*pool.Message, error) {
		response := cc.AcquireMessage(context.Background())
		defer cc.ReleaseMessage(response)
		response.SetCode(codes.Content)
		response.SetType(message.Confirmable)
		response.SetToken(request.Token())
		response.SetObserve(2)
		response.SetBody(bytes.NewReader(bytes.Repeat([]byte("a"), int(SZX16.Size()))))
		block, err := EncodeBlockOption(SZX16, 0, true)
		require.NoError(t, err)
		response.SetOptionUint32(message.Block2, block)

		writer := responsewriter.New(cc.AcquireMessage(context.Background()), cc)
		defer cc.ReleaseMessage(writer.Message())
		bw.HandleWithResult(writer, response, SZX16, 1152, remote,
			func(*responsewriter.ResponseWriter[*testClient], *pool.Message) {
				t.Fatal("an incomplete response must not be delivered")
			})
		answered = writer.Message().IsModified()
		// A client waits for the response or for ResponseFailed.
		select {
		case <-ResponseFailed(req.Context()):
			return nil, ResponseError(req.Context())
		default:
			return nil, errNoResponse
		}
	})
	require.ErrorIs(t, err, ErrBlock2ETagMismatch, "the wait of Do ends with the rejection")
	require.Equal(t, context.Background(), request.Context(), "Do leaves the context of the request as it was")
	require.Nil(t, received)
	require.False(t, answered, "a rejected response is not answered with a request-side error")
	require.ErrorIs(t, errors.Join(reported...), ErrRequestEntityIncomplete)
	require.Zero(t, bw.receivingMessagesCache.Length(), "rejected response must not retain partial body")
}

func TestCheckBlock2Representation(t *testing.T) {
	v1, v2 := []byte("version1"), []byte("version2")
	protectedIdentity := blockProtectionIdentity{protected: true, identityKnown: true}
	otherIdentity := blockProtectionIdentity{protected: true, identityKnown: true, senderIDSet: true, recipientID: "other"}
	const (
		accept = iota
		restart
		replace
		reject
	)
	tests := []struct {
		name         string
		code         codes.Code
		cachedCode   codes.Code
		cachedETag   []byte
		responseETag []byte
		more         bool
		num          int64
		method       codes.Code
		restarts     int
		oscore       bool
		repeatETag   bool
		strict       bool
		observe      *uint32
		// identity and cachedIdentity are the protection of the block and
		// of block 0.
		identity       blockProtectionIdentity
		cachedIdentity blockProtectionIdentity
		awaitingBlock0 bool
		want           int
	}{
		{name: "same ETag", code: codes.Content, cachedETag: v1, responseETag: v1, num: 1},
		{name: "changed ETag in GET restarts", code: codes.Content, cachedETag: v1, responseETag: v2, num: 1, want: restart},
		{name: "changed ETag at block 0 replaces", code: codes.Content, cachedETag: v1, responseETag: v2, more: true, method: codes.POST, want: replace},
		{name: "changed ETag at block 0 replaces after restarts", code: codes.Content, cachedETag: v1, responseETag: v2, more: true, restarts: maxBlock2RepresentationRestarts, want: replace},
		{name: "block 0 with Observe keeps its Observe", code: codes.Content, cachedETag: v1, responseETag: v2, more: true, observe: new(uint32(9)), want: replace},
		{name: "changed ETag in POST", code: codes.Content, cachedETag: v1, responseETag: v2, num: 1, method: codes.POST, want: reject},
		{name: "changed ETag in FETCH", code: codes.Content, cachedETag: v1, responseETag: v2, num: 1, method: codes.FETCH, want: reject},
		{name: "changed ETag after restarts", code: codes.Content, cachedETag: v1, responseETag: v2, num: 1, restarts: maxBlock2RepresentationRestarts, want: reject},
		{name: "missing ETag", code: codes.Content, cachedETag: v1, num: 1, want: reject},
		{name: "missing ETag on non-final block", code: codes.Content, cachedETag: v1, more: true, num: 1, want: reject},
		{name: "no ETag in 2.05 transfer", code: codes.Content, more: true, num: 1},
		{name: "no ETag in final block of 2.05 transfer", code: codes.Content, num: 1},
		{name: "no ETag in 2.05 transfer, strict", code: codes.Content, more: true, strict: true, want: reject},
		{name: "no ETag in final block of 2.05 transfer, strict", code: codes.Content, num: 1, strict: true},
		{name: "no ETag in 2.04 transfer, strict", code: codes.Changed, more: true, strict: true},
		{name: "added ETag in 2.05 transfer", code: codes.Content, responseETag: v1, num: 1, want: reject},
		{name: "repeated ETag uses the first", code: codes.Content, cachedETag: v1, responseETag: v1, num: 1, repeatETag: true},
		{name: "ETag longer than 8 bytes is absent", code: codes.Content, cachedETag: v1, responseETag: []byte("123456789"), num: 1, want: reject},
		{name: "ETag longer than 8 bytes in both is absent", code: codes.Content, cachedETag: []byte("123456789"), responseETag: []byte("987654321"), num: 1},
		{name: "code changed", code: codes.Content, cachedCode: codes.Changed, cachedETag: v1, responseETag: v1, num: 1, want: reject},
		{name: "no ETag in OSCORE outer transfer", code: codes.Content, more: true, num: 1, oscore: true},
		{name: "code changed in OSCORE outer transfer", code: codes.Content, cachedCode: codes.Changed, num: 1, oscore: true, want: reject},
		{name: "empty ETag in a later block is absent", code: codes.Content, cachedETag: v1, responseETag: []byte{}, num: 1, want: reject},
		{name: "empty ETag in a later block of a transfer without ETag", code: codes.Content, responseETag: []byte{}, num: 1, more: true},
		{name: "empty ETag in a non-final block in strict mode", code: codes.Content, responseETag: []byte{}, num: 1, more: true, strict: true, want: reject},
		{name: "block 0 with empty ETag replaces a tagged transfer", code: codes.Content, cachedETag: v1, responseETag: []byte{}, more: true, want: replace},
		{name: "block 0 with another code replaces", code: codes.Content, cachedCode: codes.Changed, cachedETag: v1, responseETag: v1, more: true, want: replace},
		{name: "block 0 with another code and no ETag replaces", code: codes.NotFound, cachedETag: v1, more: true, want: replace},
		{name: "OSCORE block 0 with another code replaces", code: codes.Content, cachedCode: codes.Changed, more: true, oscore: true, want: replace},
		{name: "no ETag in 2.04 transfer", code: codes.Changed, more: true},
		{name: "no ETag in 4.00 transfer", code: codes.BadRequest, more: true},
		{name: "added ETag in 2.04 transfer", code: codes.Changed, responseETag: v1, num: 1, want: reject},
		{name: "block 0 adds an ETag", code: codes.Content, responseETag: v1, more: true, want: replace},
		{name: "block 0 removes the ETag", code: codes.Content, cachedETag: v1, more: true, want: replace},
		{name: "single block 0 without ETag after restart", code: codes.Content, cachedETag: v1, awaitingBlock0: true, want: replace},
		{name: "protected block after plaintext block 0", code: codes.Content, cachedETag: v1, responseETag: v1, num: 1, identity: protectedIdentity, want: reject},
		{name: "plaintext block after protected block 0", code: codes.Content, cachedETag: v1, responseETag: v1, num: 1, cachedIdentity: protectedIdentity, want: reject},
		{name: "block of another OSCORE identity", code: codes.Content, num: 1, oscore: true, cachedIdentity: protectedIdentity, identity: otherIdentity, want: reject},
		{name: "protected block 0 of another protection", code: codes.Content, more: true, identity: protectedIdentity, want: reject},
		{name: "changed ETag in 2.04 transfer", code: codes.Changed, cachedETag: v1, responseETag: v2, more: true, num: 1, method: codes.POST, want: reject},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			bw := New(newTestClient(), time.Minute, func(error) {}, nil)
			bw.SetRequireBlock2ETag(test.strict)
			response := pool.NewMessage(context.Background())
			response.SetCode(test.code)
			if test.responseETag != nil {
				response.SetOptionBytes(message.ETag, test.responseETag)
			}
			if test.repeatETag {
				response.AddOptionBytes(message.ETag, v2)
			}
			if test.observe != nil {
				response.SetObserve(*test.observe)
			}
			response.SetContentFormat(message.AppJSON)
			cached := pool.NewMessage(context.Background())
			cached.SetCode(test.code)
			if test.cachedCode != 0 {
				cached.SetCode(test.cachedCode)
			}
			if len(test.cachedETag) > 0 {
				cached.SetOptionBytes(message.ETag, test.cachedETag)
			}
			if test.oscore {
				response.SetOptionBytes(message.OSCORE, []byte{1})
				cached.SetOptionBytes(message.OSCORE, []byte{1})
			}
			cached.SetObserve(7)
			cached.SetBody(memfile.New([]byte("old")))
			mg := &messageGuard{Message: cached, representationRestarts: test.restarts, identity: test.cachedIdentity, awaitingBlock0: test.awaitingBlock0}
			request := pool.NewMessage(context.Background())
			method := test.method
			if method == 0 {
				method = codes.GET
			}
			request.SetCode(method)

			err := bw.checkBlock2Representation(response, mg, receivedBlock{num: test.num, more: test.more, identity: test.identity}, request)
			switch test.want {
			case reject:
				if test.identity != test.cachedIdentity {
					require.True(t, errors.Is(err, ErrMixedProtectionBlock2Transfer) || errors.Is(err, ErrBlock2TransferIdentityMismatch), "%v", err)
				} else {
					require.ErrorIs(t, err, ErrBlock2ETagMismatch)
				}
				require.ErrorIs(t, err, ErrRequestEntityIncomplete)
				require.Equal(t, test.restarts, mg.representationRestarts)
			case restart:
				require.NoError(t, err)
				require.Equal(t, test.restarts+1, mg.representationRestarts)
				size, errS := cached.BodySize()
				require.NoError(t, errS)
				require.Zero(t, size, "the blocks of the old representation are dropped")
				etag, errE := cached.GetOptionBytes(message.ETag)
				require.NoError(t, errE)
				require.Equal(t, test.responseETag, etag)
				observe, errO := cached.Observe()
				require.NoError(t, errO)
				require.Equal(t, uint32(7), observe, "a notification keeps its Observe option")
				require.True(t, mg.awaitingBlock0)
				require.False(t, cached.HasOption(message.ContentFormat), "the options come from the new block 0")
			case replace:
				require.NoError(t, err)
				require.Equal(t, test.restarts, mg.representationRestarts, "a block 0 replacement is not a restart")
				require.Equal(t, test.code, cached.Code(), "the transfer takes the response code of block 0")
				size, errS := cached.BodySize()
				require.NoError(t, errS)
				require.Zero(t, size, "the blocks of the old representation are dropped")
				etag, errE := cached.GetOptionBytes(message.ETag)
				if test.responseETag == nil {
					require.Error(t, errE, "the transfer takes the absence of the ETag of block 0")
				} else {
					require.NoError(t, errE)
					require.Equal(t, test.responseETag, etag)
				}
				require.False(t, mg.awaitingBlock0)
				format, errF := cached.ContentFormat()
				require.NoError(t, errF)
				require.Equal(t, message.AppJSON, format, "the transfer takes the options of block 0")
				observe, errO := cached.Observe()
				require.NoError(t, errO)
				want := uint32(7)
				if test.observe != nil {
					want = *test.observe
				}
				require.Equal(t, want, observe)
			default:
				require.NoError(t, err)
				require.Zero(t, mg.representationRestarts)
			}
		})
	}
}
