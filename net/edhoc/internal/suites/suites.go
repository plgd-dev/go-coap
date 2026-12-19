// Package suites holds the EDHOC cipher suites (RFC 9528, Section 3.6) and
// the algorithms behind them.
package suites

import (
	"crypto"
	"crypto/aes"
	"crypto/cipher"
	"crypto/ecdh"
	"crypto/ecdsa"
	"crypto/ed25519"
	"crypto/elliptic"
	"crypto/rand"
	_ "crypto/sha256" // registers SHA-256 for crypto.Hash
	_ "crypto/sha512" // registers SHA-384 for crypto.Hash
	"encoding/asn1"
	"errors"
	"fmt"
	"math"
	"math/big"

	"github.com/pion/dtls/v3/pkg/crypto/ccm"
	"golang.org/x/crypto/chacha20poly1305"
)

// COSE algorithm identifiers (RFC 9053).
const (
	AlgA128GCM          = 1
	AlgA256GCM          = 3
	AlgAESCCM16_64_128  = 10
	AlgAESCCM16_128_128 = 30
	AlgChaCha20Poly1305 = 24
	AlgSHA256           = -16
	AlgSHA384           = -43
	AlgES256            = -7
	AlgES384            = -35
	AlgEdDSA            = -8
)

var errInvalidPoint = errors.New("suites: invalid public key")

// A Suite is an EDHOC cipher suite.
type Suite struct {
	ID int

	// EDHOC AEAD algorithm.
	KeySize   int
	NonceSize int
	TagSize   int
	newAEAD   func(key []byte) (cipher.AEAD, error)

	// EDHOC hash algorithm.
	Hash crypto.Hash

	// EDHOC MAC length in bytes, used with static DH authentication.
	MACLength int

	// EDHOC key exchange algorithm. compressed is the same curve for point
	// decompression, nil for X25519, whose public keys are already in
	// compact form.
	Curve      ecdh.Curve
	compressed elliptic.Curve

	// EDHOC signature algorithm.
	SigAlg int

	// Application AEAD and hash algorithms, as COSE identifiers, and the key
	// length of the application AEAD algorithm.
	AppAEAD    int
	AppHash    int
	AppKeySize int
}

var suite0 = &Suite{
	ID:         0,
	KeySize:    16,
	NonceSize:  13,
	TagSize:    8,
	newAEAD:    newAESCCM(8),
	Hash:       crypto.SHA256,
	MACLength:  8,
	Curve:      ecdh.X25519(),
	SigAlg:     AlgEdDSA,
	AppAEAD:    AlgAESCCM16_64_128,
	AppHash:    AlgSHA256,
	AppKeySize: 16,
}

var suite2 = &Suite{
	ID:         2,
	KeySize:    16,
	NonceSize:  13,
	TagSize:    8,
	newAEAD:    newAESCCM(8),
	Hash:       crypto.SHA256,
	MACLength:  8,
	Curve:      ecdh.P256(),
	compressed: elliptic.P256(),
	SigAlg:     AlgES256,
	AppAEAD:    AlgAESCCM16_64_128,
	AppHash:    AlgSHA256,
	AppKeySize: 16,
}

var suite1 = &Suite{
	ID:         1,
	KeySize:    16,
	NonceSize:  13,
	TagSize:    16,
	newAEAD:    newAESCCM(16),
	Hash:       crypto.SHA256,
	MACLength:  16,
	Curve:      ecdh.X25519(),
	SigAlg:     AlgEdDSA,
	AppAEAD:    AlgAESCCM16_64_128,
	AppHash:    AlgSHA256,
	AppKeySize: 16,
}

var suite3 = &Suite{
	ID:         3,
	KeySize:    16,
	NonceSize:  13,
	TagSize:    16,
	newAEAD:    newAESCCM(16),
	Hash:       crypto.SHA256,
	MACLength:  16,
	Curve:      ecdh.P256(),
	compressed: elliptic.P256(),
	SigAlg:     AlgES256,
	AppAEAD:    AlgAESCCM16_64_128,
	AppHash:    AlgSHA256,
	AppKeySize: 16,
}

var suite6 = &Suite{
	ID:         6,
	KeySize:    16,
	NonceSize:  12,
	TagSize:    16,
	newAEAD:    newAESGCM,
	Hash:       crypto.SHA256,
	MACLength:  16,
	Curve:      ecdh.X25519(),
	SigAlg:     AlgES256,
	AppAEAD:    AlgA128GCM,
	AppHash:    AlgSHA256,
	AppKeySize: 16,
}

var suite24 = &Suite{
	ID:         24,
	KeySize:    32,
	NonceSize:  12,
	TagSize:    16,
	newAEAD:    newAESGCM,
	Hash:       crypto.SHA384,
	MACLength:  16,
	Curve:      ecdh.P384(),
	compressed: elliptic.P384(),
	SigAlg:     AlgES384,
	AppAEAD:    AlgA256GCM,
	AppHash:    AlgSHA384,
	AppKeySize: 32,
}

var suite4 = &Suite{
	ID:         4,
	KeySize:    chacha20poly1305.KeySize,
	NonceSize:  chacha20poly1305.NonceSize,
	TagSize:    chacha20poly1305.Overhead,
	newAEAD:    chacha20poly1305.New,
	Hash:       crypto.SHA256,
	MACLength:  16,
	Curve:      ecdh.X25519(),
	SigAlg:     AlgEdDSA,
	AppAEAD:    AlgChaCha20Poly1305,
	AppHash:    AlgSHA256,
	AppKeySize: chacha20poly1305.KeySize,
}

var suite5 = &Suite{
	ID:         5,
	KeySize:    chacha20poly1305.KeySize,
	NonceSize:  chacha20poly1305.NonceSize,
	TagSize:    chacha20poly1305.Overhead,
	newAEAD:    chacha20poly1305.New,
	Hash:       crypto.SHA256,
	MACLength:  16,
	Curve:      ecdh.P256(),
	compressed: elliptic.P256(),
	SigAlg:     AlgES256,
	AppAEAD:    AlgChaCha20Poly1305,
	AppHash:    AlgSHA256,
	AppKeySize: chacha20poly1305.KeySize,
}

// ByID returns a copy of the cipher suite with the given label, or false if
// it is not supported. A caller that changes the copy does not change the
// suite for anyone else.
func ByID(id int) (*Suite, bool) {
	var s *Suite
	switch id {
	case 0:
		s = suite0
	case 1:
		s = suite1
	case 2:
		s = suite2
	case 3:
		s = suite3
	case 4:
		s = suite4
	case 5:
		s = suite5
	case 6:
		s = suite6
	case 24:
		s = suite24
	default:
		return nil, false
	}
	c := *s
	return &c, true
}

func newAESCCM(tagSize int) func([]byte) (cipher.AEAD, error) {
	return func(key []byte) (cipher.AEAD, error) {
		b, err := aes.NewCipher(key)
		if err != nil {
			return nil, err
		}
		return ccm.NewCCM(b, tagSize, 13)
	}
}

func newAESGCM(key []byte) (cipher.AEAD, error) {
	b, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	return cipher.NewGCM(b)
}

// AEAD returns the EDHOC AEAD algorithm keyed with key.
func (s *Suite) AEAD(key []byte) (cipher.AEAD, error) {
	if len(key) != s.KeySize {
		return nil, errors.New("suites: wrong AEAD key length")
	}
	return s.newAEAD(key)
}

// MaxPlaintextSize returns the longest plaintext the EDHOC AEAD algorithm
// can encrypt. AES-CCM with a 13-byte nonce encodes the length in 2 bytes.
// Other algorithms are capped at 2 GiB, less the tag so that the ciphertext
// length fits in an int on 32-bit platforms too.
func (s *Suite) MaxPlaintextSize() int {
	if s.NonceSize == 13 {
		return 1<<16 - 1
	}
	return min(math.MaxInt32, math.MaxInt-s.TagSize)
}

// AppNonceSize returns the nonce length of the application AEAD algorithm.
func (s *Suite) AppNonceSize() int {
	if s.AppAEAD == AlgAESCCM16_64_128 || s.AppAEAD == AlgAESCCM16_128_128 {
		return 13
	}
	return 12
}

// HashLength returns the output length of the EDHOC hash algorithm.
func (s *Suite) HashLength() int {
	return s.Hash.Size()
}

// PublicKeySize returns the length of a public key in compact representation.
func (s *Suite) PublicKeySize() int {
	if s.compressed == nil {
		return 32
	}
	return (s.compressed.Params().BitSize + 7) / 8
}

// GenerateKey returns a fresh ephemeral key pair.
func (s *Suite) GenerateKey() (*ecdh.PrivateKey, error) {
	return s.Curve.GenerateKey(rand.Reader)
}

// CompactPublicKey returns the compact representation of a public key
// (RFC 9528, Appendix B): the x-coordinate alone.
func (s *Suite) CompactPublicKey(pub *ecdh.PublicKey) []byte {
	if s.compressed == nil {
		return pub.Bytes()
	}
	return pub.Bytes()[1 : 1+s.PublicKeySize()]
}

// ParsePublicKey parses a public key in compact representation. For P-256 and
// P-384 it rejects an x-coordinate that is not reduced modulo p or that is not
// on the curve. Either square root gives the same ECDH result, so the point is
// decompressed with an even y (RFC 9528, Appendix B). An X25519 key of low
// order is caught later: ECDH with it fails.
func (s *Suite) ParsePublicKey(x []byte) (*ecdh.PublicKey, error) {
	n := s.PublicKeySize()
	if len(x) != n {
		return nil, errInvalidPoint
	}
	if s.compressed == nil {
		return s.Curve.NewPublicKey(x)
	}
	px, py := elliptic.UnmarshalCompressed(s.compressed, append([]byte{2}, x...))
	if px == nil {
		return nil, errInvalidPoint
	}
	point := make([]byte, 1+2*n)
	point[0] = 4
	px.FillBytes(point[1 : 1+n])
	py.FillBytes(point[1+n:])
	return s.Curve.NewPublicKey(point)
}

// Sign signs msg with key using the EDHOC signature algorithm and returns the
// signature as COSE encodes it.
func (s *Suite) Sign(key crypto.Signer, msg []byte) ([]byte, error) {
	if s.SigAlg == AlgEdDSA {
		if _, ok := key.Public().(ed25519.PublicKey); !ok {
			return nil, errors.New("suites: EdDSA needs an Ed25519 key")
		}
		return key.Sign(rand.Reader, msg, crypto.Hash(0))
	}
	e, ok := ecdsaAlgs[s.SigAlg]
	if !ok {
		return nil, errors.New("suites: unsupported signature algorithm")
	}
	if pub, ok := key.Public().(*ecdsa.PublicKey); !ok || pub.Curve != e.curve {
		return nil, fmt.Errorf("suites: %s needs a %s ECDSA key", e.name, e.curve.Params().Name)
	}
	h := e.hash.New()
	h.Write(msg)
	der, err := key.Sign(rand.Reader, h.Sum(nil), e.hash)
	if err != nil {
		return nil, err
	}
	var sig struct{ R, S *big.Int }
	if rest, err := asn1.Unmarshal(der, &sig); err != nil || len(rest) != 0 {
		return nil, errors.New("suites: signer returned a malformed ECDSA signature")
	}
	// R and S are in 1..N-1 (SEC 1, Section 4.1.3), so they fit in n bytes.
	order := e.curve.Params().N
	if sig.R.Sign() <= 0 || sig.S.Sign() <= 0 || sig.R.Cmp(order) >= 0 || sig.S.Cmp(order) >= 0 {
		return nil, errors.New("suites: signer returned a malformed ECDSA signature")
	}
	n := e.size()
	out := make([]byte, 2*n)
	sig.R.FillBytes(out[:n])
	sig.S.FillBytes(out[n:])
	return out, nil
}

// Verify reports whether sig is a valid signature of msg by pub, which must be
// an ed25519.PublicKey for EdDSA and an *ecdsa.PublicKey on the right curve
// for ECDSA.
func (s *Suite) Verify(pub crypto.PublicKey, msg, sig []byte) bool {
	if s.SigAlg == AlgEdDSA {
		k, ok := pub.(ed25519.PublicKey)
		return ok && len(k) == ed25519.PublicKeySize && ed25519.Verify(k, msg, sig)
	}
	e, ok := ecdsaAlgs[s.SigAlg]
	if !ok {
		return false
	}
	k, ok := pub.(*ecdsa.PublicKey)
	n := e.size()
	if !ok || k.Curve != e.curve || len(sig) != 2*n {
		return false
	}
	h := e.hash.New()
	h.Write(msg)
	r := new(big.Int).SetBytes(sig[:n])
	ss := new(big.Int).SetBytes(sig[n:])
	return ecdsa.Verify(k, h.Sum(nil), r, ss)
}

// SignatureCurve returns the curve of the suite's ECDSA signature algorithm,
// or nil for EdDSA.
func (s *Suite) SignatureCurve() elliptic.Curve {
	return ecdsaAlgs[s.SigAlg].curve
}

type ecdsaAlg struct {
	name  string
	curve elliptic.Curve
	hash  crypto.Hash
}

func (e ecdsaAlg) size() int {
	return (e.curve.Params().BitSize + 7) / 8
}

var ecdsaAlgs = map[int]ecdsaAlg{
	AlgES256: {"ES256", elliptic.P256(), crypto.SHA256},
	AlgES384: {"ES384", elliptic.P384(), crypto.SHA384},
}
