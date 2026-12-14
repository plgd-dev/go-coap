package client

import (
	"context"
	"testing"

	"github.com/plgd-dev/go-coap/v3/internal/testutil"
	"github.com/plgd-dev/go-coap/v3/message"
	"github.com/plgd-dev/go-coap/v3/message/pool"
	"github.com/plgd-dev/go-coap/v3/net/responsewriter"
	coapErrors "github.com/plgd-dev/go-coap/v3/pkg/errors"
	coapSync "github.com/plgd-dev/go-coap/v3/pkg/sync"
	"github.com/stretchr/testify/require"
)

// collidingToken and collidingTokenOther return fresh copies of two distinct
// tokens that share a Token.Hash.
func collidingToken() message.Token {
	return message.Token{0x01, 0x02, 0x03, 0x04, 0x05, 0x06, 0x07}
}

func collidingTokenOther() message.Token {
	return message.Token{0x42, 0x01, 0x02, 0x03, 0x04, 0x05, 0x06, 0xf7}
}

type collisionHandlerFunc = func(*responsewriter.ResponseWriter[responsewriter.Client], *pool.Message)

// Handlers registered by RegisterResponseHandler are keyed by the token bytes
// (RFC 7252 section 5.3.2): tokens that share a Token.Hash get handlers of
// their own, and each response reaches the handler of its own token only.
func TestRegisterResponseHandlerSeparatesTokensSharingHash(t *testing.T) {
	require.Equal(t, testutil.TokenHash(collidingToken()), testutil.TokenHash(collidingTokenOther()), "the tokens must share a hash")
	handlers := coapSync.NewMap[string, collisionHandlerFunc]()
	var tokenless TokenlessHandler[collisionHandlerFunc]

	responses, remove, err := RegisterResponseHandler(collidingToken(), handlers, &tokenless)
	require.NoError(t, err)
	otherResponses, removeOther, err := RegisterResponseHandler(collidingTokenOther(), handlers, &tokenless)
	require.NoError(t, err)

	deliver := func(token message.Token) *pool.Message {
		handler, ok := handlers.Load(string(token))
		require.True(t, ok)
		response := pool.NewMessage(context.Background())
		response.SetToken(token)
		handler(nil, response)
		return response
	}
	other := deliver(collidingTokenOther())
	require.Same(t, other, <-otherResponses)
	require.Empty(t, responses, "a response with another token reached the handler")

	require.NoError(t, removeOther(nil))
	_, ok := handlers.Load(string(collidingTokenOther()))
	require.False(t, ok)
	response := deliver(collidingToken())
	require.Same(t, response, <-responses, "removing the other token removed this handler")
	require.NoError(t, remove(nil))
	require.Zero(t, handlers.Length())
}

// The deprecated RegisterRequestHandler keeps keying handlers by Token.Hash:
// a second token sharing the hash is refused, and cleanup removes the handler.
func TestRegisterRequestHandlerKeysByHash(t *testing.T) {
	require.Equal(t, testutil.TokenHash(collidingToken()), testutil.TokenHash(collidingTokenOther()), "the tokens must share a hash")
	handlers := coapSync.NewMap[uint64, collisionHandlerFunc]()
	var tokenless TokenlessHandler[collisionHandlerFunc]

	responses, remove, err := RegisterRequestHandler(collidingToken(), handlers, &tokenless)
	require.NoError(t, err)
	_, _, err = RegisterRequestHandler(collidingTokenOther(), handlers, &tokenless)
	require.ErrorIs(t, err, coapErrors.ErrKeyAlreadyExists)
	require.Equal(t, 1, handlers.Length(), "the refused registration changed the handlers")

	handler, ok := handlers.Load(testutil.TokenHash(collidingToken()))
	require.True(t, ok)
	response := pool.NewMessage(context.Background())
	handler(nil, response)
	require.Same(t, response, <-responses)

	require.NoError(t, remove(nil))
	require.Zero(t, handlers.Length())
}
