package message

import (
	"crypto/rand"
	"encoding/hex"
	"hash/maphash"
)

type Token []byte

func (t Token) String() string {
	return hex.EncodeToString(t)
}

// tokenHashSeed is picked per process so that a peer which sees a token on the
// wire cannot derive another token that shares its key.
var tokenHashSeed = maphash.MakeSeed()

// Hash returns the in-memory key under which the exchange of this token is
// tracked. Tokens that differ must not share a key, because RFC 7252 section
// 5.3.2 requires the token of a response to match the token of its request.
func (t Token) Hash() uint64 {
	return maphash.Bytes(tokenHashSeed, t)
}

// GetToken generates a random token by a given length
func GetToken() (Token, error) {
	b := make(Token, 8)
	_, err := rand.Read(b)
	// Note that err == nil only if we read len(b) bytes.
	if err != nil {
		return nil, err
	}

	return b, nil
}
