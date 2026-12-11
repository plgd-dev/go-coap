package blockwise

import (
	"bytes"
	"context"
	"errors"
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
		exchangeKey:    1,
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
	_, loaded := bw.sendingMessagesCache.LoadOrStore(token.Hash(), entry)
	require.False(t, loaded)
	defer func() {
		bw.sendingMessagesCache.Delete(token.Hash())
		cc.ReleaseMessage(request)
	}()

	firstCopy := bw.getSentRequest(token.Hash(), token, remote)
	require.NotNil(t, firstCopy)
	require.NotSame(t, request, firstCopy)
	cc.ReleaseMessage(firstCopy)
	secondCopy := bw.getSentRequest(token.Hash(), token, remote)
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
			require.Nil(t, bw.sendingMessagesCache.Load(token.Hash()),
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
	_, loaded := bw.sendingMessagesCache.LoadOrStore(token.Hash(), entry)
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
	bw.sendingMessagesCache.Delete(token.Hash())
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

func TestBlock2MultiBlockResponseWithoutETagIsRejected(t *testing.T) {
	cc := newTestClient()
	var reported []error
	bw := New(cc, time.Minute, func(err error) { reported = append(reported, err) }, nil)
	remote := &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 5683}
	request := cc.AcquireMessage(context.Background())
	defer cc.ReleaseMessage(request)
	request.SetCode(codes.GET)
	request.SetToken(message.Token("missing-etag"))
	require.NoError(t, request.SetPath("/resource"))

	errNoResponse := errors.New("no response")
	var responseCode codes.Code
	received, err := bw.Do(request, SZX16, 1152, remote, func(*pool.Message) (*pool.Message, error) {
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
		responseCode = writer.Message().Code()
		return nil, errNoResponse
	})
	require.ErrorIs(t, err, errNoResponse)
	require.Nil(t, received)
	require.Equal(t, codes.RequestEntityIncomplete, responseCode)
	require.ErrorIs(t, errors.Join(reported...), ErrRequestEntityIncomplete)
	require.Zero(t, bw.receivingMessagesCache.Length(), "rejected response must not retain partial body")
}

func TestValidateBlock2ResponseETag(t *testing.T) {
	tests := []struct {
		name         string
		code         codes.Code
		cachedETag   []byte
		responseETag []byte
		more         bool
		wantErr      bool
	}{
		{name: "same ETag", code: codes.Content, cachedETag: []byte("version1"), responseETag: []byte("version1")},
		{name: "changed ETag", code: codes.Content, cachedETag: []byte("version1"), responseETag: []byte("version2"), wantErr: true},
		{name: "missing ETag", code: codes.Content, cachedETag: []byte("version1"), wantErr: true},
		{name: "missing ETag on non-final block", code: codes.Content, cachedETag: []byte("version1"), more: true, wantErr: true},
		{name: "no ETag in 2.05 transfer", code: codes.Content, more: true, wantErr: true},
		{name: "no ETag in 2.04 transfer", code: codes.Changed, more: true},
		{name: "no ETag in 4.00 transfer", code: codes.BadRequest, more: true},
		{name: "added ETag in 2.04 transfer", code: codes.Changed, responseETag: []byte("version1"), wantErr: true},
		{name: "changed ETag in 2.04 transfer", code: codes.Changed, cachedETag: []byte("version1"), responseETag: []byte("version2"), more: true, wantErr: true},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			response := pool.NewMessage(context.Background())
			response.SetCode(test.code)
			cachedResponse := pool.NewMessage(context.Background())
			if len(test.cachedETag) > 0 {
				cachedResponse.SetOptionBytes(message.ETag, test.cachedETag)
			}
			if len(test.responseETag) > 0 {
				response.SetOptionBytes(message.ETag, test.responseETag)
			}

			err := validateBlock2ResponseETag(response, cachedResponse, test.more)
			if test.wantErr {
				require.ErrorIs(t, err, ErrRequestEntityIncomplete)
			} else {
				require.NoError(t, err)
			}
		})
	}
}
