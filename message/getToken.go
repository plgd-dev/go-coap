package message

import (
	"crypto/rand"
	"encoding/hex"
	"hash/crc64"
)

type Token []byte

func (t Token) String() string {
	return hex.EncodeToString(t)
}

// Hash returns the CRC-64 (ISO) checksum of the token.
//
// Deprecated: distinct tokens can share a hash, so the hash must not identify
// a token or an exchange. Key by the token bytes instead, e.g. string(token).
// Hash will be removed in the next major version.
func (t Token) Hash() uint64 {
	return crc64.Checksum(t, crc64.MakeTable(crc64.ISO))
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
