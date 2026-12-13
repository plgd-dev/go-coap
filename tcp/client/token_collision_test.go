package client

import (
	"context"
	"testing"

	"github.com/plgd-dev/go-coap/v3/internal/testutil"
	"github.com/plgd-dev/go-coap/v3/message"
	"github.com/plgd-dev/go-coap/v3/message/codes"
	"github.com/plgd-dev/go-coap/v3/message/pool"
	coapNet "github.com/plgd-dev/go-coap/v3/net"
	"github.com/plgd-dev/go-coap/v3/net/responsewriter"
	"github.com/stretchr/testify/require"
)

// A Pong is matched to its Ping by the token bytes (RFC 8323 section 5.4,
// RFC 7252 section 5.3.2): a Pong whose token only shares the Token.Hash of a
// pending request neither takes nor removes the handler of that request.
func TestPongWithTokenSharingHashKeepsRequestHandler(t *testing.T) {
	requestToken := message.Token{0x01, 0x02, 0x03, 0x04, 0x05, 0x06, 0x07}
	pingToken := message.Token{0x42, 0x01, 0x02, 0x03, 0x04, 0x05, 0x06, 0xf7}
	require.Equal(t, testutil.TokenHash(requestToken), testutil.TokenHash(pingToken), "the tokens must share a hash")

	cfg := DefaultConfig
	cc := NewConnWithOpts(coapNet.NewConn(&tcpClientWriteRecorder{}), &cfg)
	defer func() { require.NoError(t, cc.Close()) }()

	requestCalls := 0
	_, loaded := cc.tokenHandlerContainer.LoadOrStore(string(requestToken), func(*responsewriter.ResponseWriter[*Conn], *pool.Message) {
		requestCalls++
	})
	require.False(t, loaded)
	pongs := 0
	_, loaded = cc.tokenHandlerContainer.LoadOrStore(string(pingToken), func(_ *responsewriter.ResponseWriter[*Conn], r *pool.Message) {
		if r.Code() == codes.Pong {
			pongs++
		}
	})
	require.False(t, loaded, "a token sharing the hash of a pending request must get a handler of its own")

	pong := cc.AcquireMessage(context.Background())
	defer cc.ReleaseMessage(pong)
	pong.SetCode(codes.Pong)
	pong.SetToken(pingToken)
	require.True(t, cc.handleSignals(pong))

	require.Equal(t, 1, pongs)
	require.Zero(t, requestCalls, "the Pong reached the handler of the request")
	_, ok := cc.tokenHandlerContainer.Load(string(pingToken))
	require.False(t, ok, "the Pong did not remove the handler of its Ping")
	_, ok = cc.tokenHandlerContainer.Load(string(requestToken))
	require.True(t, ok, "the Pong removed the handler of the request")
}
