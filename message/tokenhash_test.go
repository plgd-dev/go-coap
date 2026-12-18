package message_test

import (
	"testing"

	"github.com/plgd-dev/go-coap/v3/internal/testutil"
	"github.com/plgd-dev/go-coap/v3/message"
	"github.com/stretchr/testify/require"
)

// TestTokenHashHelper pins testutil.TokenHash, which tests use instead of the
// deprecated Token.Hash, to the output of Token.Hash.
func TestTokenHashHelper(t *testing.T) {
	fixed := []message.Token{
		nil,
		{},
		{0x00},
		{0x01, 0x02, 0x03, 0x04},
		{0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff},
	}
	const random = 16
	tokens := make([]message.Token, 0, len(fixed)+random)
	tokens = append(tokens, fixed...)
	for range random {
		token, err := message.GetToken()
		require.NoError(t, err)
		tokens = append(tokens, token)
	}
	for _, token := range tokens {
		require.Equal(t, token.Hash(), testutil.TokenHash(token), "token %v", token)
	}
}
