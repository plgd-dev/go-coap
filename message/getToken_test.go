package message

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestGetToken(t *testing.T) {
	token, err := GetToken()
	require.NoError(t, err)
	require.NotEmpty(t, token)
	require.NotEqual(t, 0, token.Hash())
}

func TestTokenHashSeparatesDifferentTokens(t *testing.T) {
	// Pairs that share a CRC64-ISO checksum. A peer that sees the token of an
	// exchange can compute the partner of any token shorter than the 8 byte
	// maximum, so the key must tell them apart.
	for _, pair := range [][2]Token{
		{{0x01, 0x02, 0x03, 0x04, 0x05, 0x06, 0x07}, {0x42, 0x01, 0x02, 0x03, 0x04, 0x05, 0x06, 0xf7}},
		{{0x01}, {0x42, 0x2f, 0xf4, 0x42, 0x2f, 0xf4, 0x42, 0xf1}},
		{{0xde, 0xad, 0xbe, 0xef}, {0x42, 0x2f, 0xf4, 0x42, 0xde, 0xad, 0xbe, 0x1f}},
		{{0x7b, 0x74, 0x6d, 0x66, 0x9f, 0x98, 0x61}, {0x42, 0x7b, 0x74, 0x6d, 0x66, 0x9f, 0x98, 0x91}},
	} {
		require.NotEqual(t, pair[0].Hash(), pair[1].Hash(), "tokens %v and %v share a key", pair[0], pair[1])
	}
}

func TestTokenHashIsStableWithinProcess(t *testing.T) {
	token := Token{0x01, 0x02, 0x03}
	require.Equal(t, token.Hash(), Token{0x01, 0x02, 0x03}.Hash())
	require.Equal(t, Token(nil).Hash(), Token{}.Hash())
}
