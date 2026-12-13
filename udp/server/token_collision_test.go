package server

import (
	"context"
	"testing"

	"github.com/plgd-dev/go-coap/v3/internal/testutil"
	"github.com/plgd-dev/go-coap/v3/message"
	"github.com/plgd-dev/go-coap/v3/message/codes"
	"github.com/plgd-dev/go-coap/v3/message/pool"
	"github.com/plgd-dev/go-coap/v3/net/responsewriter"
	"github.com/plgd-dev/go-coap/v3/udp/client"
	"github.com/stretchr/testify/require"
)

// discoveryToken and discoveryTokenPeer return fresh copies of two distinct
// tokens that share a Token.Hash.
func discoveryToken() message.Token {
	return message.Token{0x01, 0x02, 0x03, 0x04, 0x05, 0x06, 0x07}
}

func discoveryTokenPeer() message.Token {
	return message.Token{0x42, 0x01, 0x02, 0x03, 0x04, 0x05, 0x06, 0xf7}
}

// A response to a discovery is matched by the token bytes (RFC 7252 section
// 5.3.2, section 8.2): a response carrying a distinct token that shares the
// hash of the discovery token must not reach the discovery.
func TestDiscoveryResponseWithTokenSharingHashIsNotDelivered(t *testing.T) {
	require.Equal(t, testutil.TokenHash(discoveryToken()), testutil.TokenHash(discoveryTokenPeer()), "the tokens must share a hash")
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
	s.multicastHandler.Store(string(discoveryToken()), handler)

	cfg := s.newConnConfig()
	respond := func(token message.Token) bool {
		r := pool.NewMessage(context.Background())
		r.SetCode(codes.Content)
		r.SetToken(token)
		return cfg.UnmatchedResponseHandler(responsewriter.New[*client.Conn](pool.NewMessage(context.Background()), nil), r)
	}
	require.False(t, respond(discoveryTokenPeer()))
	require.True(t, respond(discoveryToken()))
	require.Equal(t, []message.Token{discoveryToken()}, delivered)
}

// A response whose token only shares the hash of a discovery token creates no
// connection: admission matches the token bytes as well.
func TestDatagramAdmissionIgnoresTokenSharingHash(t *testing.T) {
	require.Equal(t, testutil.TokenHash(discoveryToken()), testutil.TokenHash(discoveryTokenPeer()), "the tokens must share a hash")
	s := New()
	t.Cleanup(s.Stop)
	s.multicastHandler.Store(string(discoveryToken()), &multicastResponseHandler{receiverFunc: func(*client.Conn, *pool.Message) {}})
	datagram := func(token message.Token) []byte {
		// Version 1, Non-confirmable, 2.05 Content, message ID 0x1235.
		return append([]byte{0x50 | byte(len(token)), byte(codes.Content), 0x12, 0x35}, token...)
	}
	create, ignore := s.datagramAdmission(datagram(discoveryTokenPeer()))
	require.False(t, create)
	require.False(t, ignore)
	create, ignore = s.datagramAdmission(datagram(discoveryToken()))
	require.True(t, create)
	require.False(t, ignore)
}

// A Block2 response to a discovery is paired with the discovery request by the
// token bytes: a token that only shares the hash of the discovery token finds
// no request.
func TestMulticastRequestLookupIgnoresTokenSharingHash(t *testing.T) {
	require.Equal(t, testutil.TokenHash(discoveryToken()), testutil.TokenHash(discoveryTokenPeer()), "the tokens must share a hash")
	s := New()
	t.Cleanup(s.Stop)
	req := pool.NewMessage(context.Background())
	req.SetCode(codes.GET)
	req.SetToken(discoveryToken())
	require.NoError(t, req.SetPath("/oic/res"))
	s.multicastRequests.Store(string(discoveryToken()), req)

	_, ok := s.loadMulticastRequest(discoveryTokenPeer(), pool.NewMessage)
	require.False(t, ok, "a token sharing the hash found the discovery request")

	found, ok := s.loadMulticastRequest(discoveryToken(), pool.NewMessage)
	require.True(t, ok)
	require.Equal(t, discoveryToken(), found.Token())
	path, err := found.Path()
	require.NoError(t, err)
	require.Equal(t, "/oic/res", path)
}
