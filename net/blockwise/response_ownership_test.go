package blockwise

import (
	"bytes"
	"context"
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

func TestDeliveredResponseCanBeReusedBeforeHandlerReturns(t *testing.T) {
	cc := newTestClient()
	bw := New(cc, time.Minute, func(err error) { t.Error(err) }, nil)
	response := pool.NewMessage(context.Background())
	response.SetCode(codes.Changed)
	response.SetToken([]byte("response"))
	writer := responsewriter.New(cc.AcquireMessage(context.Background()), cc)
	writer.Message().SetCode(codes.Changed)
	defer cc.ReleaseMessage(writer.Message())

	_, err := bw.handleReceivedMessage(writer, response, SZX1024, 65535,
		&net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 5683}, 1,
		func(_ *responsewriter.ResponseWriter[*testClient], delivered *pool.Message) {
			// A receiving application may immediately release and reuse its response.
			delivered.Reset()
			delivered.SetCode(codes.PUT)
			delivered.SetOptionUint32(message.Block1, 0)
		})
	require.NoError(t, err)
	require.False(t, writer.Message().HasOption(message.Block1),
		"reused response metadata must not be interpreted as a new request")
}

func TestIsResponseExpectedReleasesOnlyItsRequestCopy(t *testing.T) {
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
	defer func() {
		bw.sendingMessagesCache.Delete(token.Hash())
		cc.ReleaseMessage(request)
	}()

	remote := &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 5683}
	response := pool.NewMessage(context.Background())
	response.SetCode(codes.Content)
	response.SetToken(token)
	response.SetOptionUint32(message.Block2, 8)

	require.True(t, bw.IsResponseExpected(response, remote))
	require.True(t, bw.IsResponseExpected(response, remote), "repeated lookup should remain valid")
	require.Same(t, request, entry.Data().Message)
	require.Equal(t, codes.GET, request.Code())
	require.NotNil(t, request.Body())

	response.Remove(message.Block2)
	require.False(t, bw.IsResponseExpected(response, remote), "response without Block2")
	response.SetOptionUint32(message.Block2, 8)
	response.SetToken(message.Token("unknown"))
	require.False(t, bw.IsResponseExpected(response, remote), "unknown token")
	response.SetToken(token)
	response.SetCode(codes.GET)
	require.False(t, bw.IsResponseExpected(response, remote), "non-response code")
}

func TestHandleWithResultDoesNotTrustExpiredPrecheck(t *testing.T) {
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
	response.SetCode(codes.Content)
	response.SetType(message.Confirmable)
	response.SetToken(token)
	block, err := EncodeBlockOption(SZX16, 0, false)
	require.NoError(t, err)
	response.SetOptionUint32(message.Block2, block)
	require.True(t, bw.IsResponseExpected(response, remote), "precheck sees the tracked transfer")

	bw.sendingMessagesCache.Delete(token.Hash())
	writer := responsewriter.New(cc.AcquireMessage(context.Background()), cc)
	defer cc.ReleaseMessage(writer.Message())
	nextCalled := false
	matched := bw.HandleWithResult(writer, response, SZX16, 1152, remote,
		func(*responsewriter.ResponseWriter[*testClient], *pool.Message) { nextCalled = true })
	require.True(t, nextCalled, "unpaired confirmable response proceeds to its caller")
	require.False(t, matched, "a transfer removed after precheck is not a matched response")
}
