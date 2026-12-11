package server

import (
	"context"
	"testing"

	"github.com/plgd-dev/go-coap/v3/message"
	"github.com/plgd-dev/go-coap/v3/message/codes"
	"github.com/plgd-dev/go-coap/v3/message/pool"
	"github.com/plgd-dev/go-coap/v3/net/responsewriter"
	"github.com/plgd-dev/go-coap/v3/udp/client"
	"github.com/stretchr/testify/require"
)

var (
	discoveryToken     = message.Token{0x01, 0x02, 0x03, 0x04, 0x05, 0x06, 0x07}
	discoveryTokenPeer = message.Token{0x42, 0x01, 0x02, 0x03, 0x04, 0x05, 0x06, 0xf7}
)

// A response to a discovery is matched by the token bytes (RFC 7252 section
// 5.3.2, section 8.2): a response carrying a distinct token that shares the
// hash of the discovery token must not reach the discovery.
func TestDiscoveryResponseWithTokenSharingHashIsNotDelivered(t *testing.T) {
	require.Equal(t, discoveryToken.Hash(), discoveryTokenPeer.Hash(), "the tokens must share a hash")
	s := New()
	defer s.Stop()

	var delivered []message.Token
	handler := &multicastResponseHandler{
		listen: context.Background(),
		server: context.Background(),
		receiverFunc: func(_ *client.Conn, r *pool.Message) {
			delivered = append(delivered, append(message.Token(nil), r.Token()...))
		},
	}
	s.multicastHandler.Store(string(discoveryToken), handler)

	cfg := s.newConnConfig()
	respond := func(token message.Token) bool {
		r := pool.NewMessage(context.Background())
		r.SetCode(codes.Content)
		r.SetToken(token)
		return cfg.UnmatchedResponseHandler(responsewriter.New[*client.Conn](pool.NewMessage(context.Background()), nil), r)
	}
	require.False(t, respond(discoveryTokenPeer))
	require.True(t, respond(discoveryToken))
	require.Equal(t, []message.Token{discoveryToken}, delivered)
}
