package edhoc

import (
	"context"
	"crypto"
	"crypto/ecdh"
	"crypto/ecdsa"
	"crypto/ed25519"
	"errors"
	"fmt"
	"slices"

	"github.com/plgd-dev/go-coap/v3/net/edhoc/internal/suites"
)

// A Method is an EDHOC authentication method (RFC 9528, Section 3.2). It says
// whether each side authenticates with a signature key or a static
// Diffie-Hellman key.
type Method int

const (
	MethodSignSign     Method = 0 // Initiator signs, Responder signs
	MethodSignStatic   Method = 1 // Initiator signs, Responder uses static DH
	MethodStaticSign   Method = 2 // Initiator uses static DH, Responder signs
	MethodStaticStatic Method = 3 // both use static DH
)

func (m Method) String() string {
	switch m {
	case MethodSignSign:
		return "sign-sign"
	case MethodSignStatic:
		return "sign-static"
	case MethodStaticSign:
		return "static-sign"
	case MethodStaticStatic:
		return "static-static"
	}
	return fmt.Sprintf("method %d", int(m))
}

func (m Method) initiatorSigns() bool { return m == MethodSignSign || m == MethodSignStatic }
func (m Method) responderSigns() bool { return m == MethodSignSign || m == MethodStaticSign }

// A Suite is an EDHOC cipher suite (RFC 9528, Section 3.6).
type Suite int

// The cipher suites this package implements, from RFC 9528, Section 10.2. The
// comment after each lists the EDHOC AEAD and hash algorithms, the MAC length
// for static DH authentication, and the key exchange and signature
// algorithms. Suites 0 to 3 use AES-CCM-16-64-128 and SHA-256 for the
// application; the others use their own EDHOC AEAD and hash.
const (
	Suite0  Suite = 0  // AES-CCM-16-64-128, SHA-256, 8, X25519, EdDSA
	Suite1  Suite = 1  // AES-CCM-16-128-128, SHA-256, 16, X25519, EdDSA
	Suite2  Suite = 2  // AES-CCM-16-64-128, SHA-256, 8, P-256, ES256
	Suite3  Suite = 3  // AES-CCM-16-128-128, SHA-256, 16, P-256, ES256
	Suite4  Suite = 4  // ChaCha20/Poly1305, SHA-256, 16, X25519, EdDSA
	Suite5  Suite = 5  // ChaCha20/Poly1305, SHA-256, 16, P-256, ES256
	Suite6  Suite = 6  // A128GCM, SHA-256, 16, X25519, ES256
	Suite24 Suite = 24 // A256GCM, SHA-384, 16, P-384, ES384
)

var suiteNames = map[Suite]string{
	Suite0:  "AES-CCM-16-64-128, SHA-256, 8, X25519, EdDSA",
	Suite1:  "AES-CCM-16-128-128, SHA-256, 16, X25519, EdDSA",
	Suite2:  "AES-CCM-16-64-128, SHA-256, 8, P-256, ES256",
	Suite3:  "AES-CCM-16-128-128, SHA-256, 16, P-256, ES256",
	Suite4:  "ChaCha20/Poly1305, SHA-256, 16, X25519, EdDSA",
	Suite5:  "ChaCha20/Poly1305, SHA-256, 16, P-256, ES256",
	Suite6:  "A128GCM, SHA-256, 16, X25519, ES256",
	Suite24: "A256GCM, SHA-384, 16, P-384, ES384",
}

// MaxOSCOREIDLength returns the length of the longest connection identifier
// that can be an OSCORE Sender ID with the application AEAD algorithm of s:
// its nonce length minus 6 bytes (RFC 8613, Section 3.3). It is 0 for a
// suite this package does not implement.
func (s Suite) MaxOSCOREIDLength() int {
	suite, ok := suiteByID(s)
	if !ok {
		return 0
	}
	return suite.AppNonceSize() - 6
}

// String returns the suite's label and, for a suite this package implements,
// its algorithms, such as "suite 2 (AES-CCM-16-64-128, SHA-256, 8, P-256,
// ES256)".
func (s Suite) String() string {
	if name, ok := suiteNames[s]; ok {
		return fmt.Sprintf("suite %d (%s)", int(s), name)
	}
	return fmt.Sprintf("suite %d", int(s))
}

// A DHKey is a static Diffie-Hellman private key. *ecdh.PrivateKey satisfies
// it; so can a key held in hardware.
type DHKey interface {
	PublicKey() *ecdh.PublicKey
	ECDH(remote *ecdh.PublicKey) ([]byte, error)
}

// An EAD is an external authorization data item (RFC 9528, Section 3.8). A
// negative Label marks the item as critical; Label 0 is padding. Value is
// nil when the item has no ead_value. math.MinInt is not a valid Label: a
// write that is given it returns an error without ending the handshake.
type EAD struct {
	Label int
	Value []byte
}

// PeerInfo is what Config.PeerCredential is told about the peer and the
// session.
type PeerInfo struct {
	// ID is the ID_CRED field the peer sent: ID_CRED_R in message_2 or
	// ID_CRED_I in message_3.
	ID IDCred

	// EAD holds the EAD items sent in the same message, without padding.
	EAD []EAD

	// ConnID is this side's connection identifier and PeerConnID the peer's.
	ConnID, PeerConnID []byte
}

// Message1Info describes a received message_1. Responder.ReadMessage1
// returns it, and Config.GetConfig is passed it.
type Message1Info struct {
	// Method is the authentication method the Initiator chose.
	Method Method

	// Suite is the cipher suite the Initiator selected and the Responder
	// accepted, and Suites is SUITES_I, which ends with Suite.
	Suite  Suite
	Suites []Suite

	// EAD holds the EAD items in message_1, without padding.
	EAD []EAD

	// PeerConnID is C_I, the Initiator's connection identifier.
	PeerConnID []byte
}

// Config configures one side of EDHOC sessions. A Config may be shared by
// any number of sessions but must not be changed once it has been passed to
// NewInitiator or NewResponder. Values that differ between sessions, such as
// the connection identifier, are passed to NewInitiator and NewResponder.
type Config struct {
	// Method is the authentication method. Both sides must use the same one.
	Method Method

	// Suites lists the supported cipher suites. For the Initiator the order
	// is its order of preference, most preferred first. For a Responder with
	// GetConfig, it lists every suite the Responder supports.
	Suites []Suite

	// Credential is this side's authentication credential, CRED_I or CRED_R.
	Credential Credential

	// Key is the private authentication key matching Credential: a
	// crypto.Signer if this side authenticates with a signature, a DHKey if
	// it uses static DH. Signing keys are ed25519.PrivateKey for EdDSA and
	// *ecdsa.PrivateKey on P-256 for ES256 or on P-384 for ES384, or anything
	// else that implements crypto.Signer with those public keys, such as a key
	// in a KMS. Static DH keys must be on the curve of the suite. An
	// Initiator's key must suit the cipher suite it selects, and a
	// Responder's every suite in Suites; a Responder that needs different
	// keys for different suites uses GetConfig.
	Key crypto.PrivateKey

	// PeerCredential returns the peer's credential for the ID_CRED field it
	// sent, or an error wrapping ErrUnknownCredential if there is no such
	// credential, but another error if the type of the ID_CRED is not
	// supported. It is called during ReadMessage2 on the Initiator and
	// ReadMessage3 on the Responder, with the context passed to them, before
	// the peer has been authenticated, so nothing in p is proof of anything.
	// The returned credential is the one the peer must then prove it holds
	// the key for. Its Raw and PublicKey are copied after the callback
	// returns, so they must not be modified until the ReadMessage2 or
	// ReadMessage3 call that asked for them returns.
	// An *Error returned here is the one ErrorMessage sends to the peer, with
	// ErrCodeUnspecified in place of ErrCodeWrongSelectedSuite, which only a
	// reply to message_1 may have.
	PeerCredential func(ctx context.Context, p *PeerInfo) (Credential, error)

	// EADLabels lists the absolute values of the EAD labels the application
	// handles. A received critical EAD item with any other label fails the
	// session. Padding (label 0) is always discarded.
	EADLabels []int

	// GetConfig, if set, is called by a Responder during ReadMessage1, with
	// the context passed to it, once the selected cipher suite has been
	// accepted. It returns the Config for the rest of the session, which
	// must have the method m.Method and include m.Suite. It lets one
	// Responder accept several methods, or choose its credential by the
	// selected suite or by EAD_1. When GetConfig is set, the Responder uses
	// only Suites from this Config, for cipher suite negotiation, and ignores
	// the GetConfig field of the returned Config. An Initiator ignores
	// GetConfig. An *Error returned by GetConfig is the one ErrorMessage
	// sends to the peer, with ErrCodeUnspecified in place of
	// ErrCodeUnknownCredential, as message_1 refers to no credential.
	GetConfig func(ctx context.Context, m *Message1Info) (*Config, error)
}

// suiteByID returns the implementation of a suite.
func suiteByID(id Suite) (*suites.Suite, bool) {
	return suites.ByID(int(id))
}

// check validates a Config for one role.
func (c *Config) check(initiator bool) error {
	if c.Method < MethodSignSign || c.Method > MethodStaticStatic {
		return fmt.Errorf("edhoc: method %d is not supported", c.Method)
	}
	if err := c.checkSuites(); err != nil {
		return err
	}
	if len(c.Credential.Raw) == 0 {
		return errors.New("edhoc: Credential.Raw is empty")
	}
	if c.Credential.ID.raw == "" {
		return errors.New("edhoc: Credential.ID is not set")
	}
	if err := c.checkKey(initiator); err != nil {
		return err
	}
	if c.PeerCredential == nil {
		return errors.New("edhoc: PeerCredential is not set")
	}
	return nil
}

// checkKey validates Key against the Method, the Credential and, for the
// Responder, every configured suite.
func (c *Config) checkKey(initiator bool) error {
	signs := c.Method.initiatorSigns()
	if !initiator {
		signs = c.Method.responderSigns()
	}
	pub := c.signerOrDHPublic(signs)
	if pub == nil && signs {
		return errors.New("edhoc: signature authentication needs a Key that implements crypto.Signer")
	}
	if pub == nil {
		return errors.New("edhoc: static DH authentication needs a Key that implements DHKey")
	}
	if c.Credential.PublicKey != nil {
		// A typed nil or incomplete key would make the comparison panic.
		if _, err := clonePublicKey(c.Credential.PublicKey); err != nil {
			return fmt.Errorf("edhoc: unusable public key in Credential: %w", err)
		}
		if !samePublicKey(pub, c.Credential.PublicKey) {
			return errors.New("edhoc: Key does not match the public key in Credential")
		}
	}
	if err := checkCredentialUsage(c.Credential.Raw, signs, false); err != nil {
		return fmt.Errorf("edhoc: Credential: %w", err)
	}
	if !initiator {
		for _, s := range c.Suites {
			if !c.keyFits(s, signs) {
				return fmt.Errorf("edhoc: Key cannot be used with %v", s)
			}
		}
	}
	return nil
}

// checkSuites validates Suites.
func (c *Config) checkSuites() error {
	if len(c.Suites) == 0 {
		return errors.New("edhoc: no cipher suites configured")
	}
	for i, s := range c.Suites {
		if _, ok := suiteByID(s); !ok {
			return fmt.Errorf("edhoc: cipher suite %d is not supported", s)
		}
		if slices.Contains(c.Suites[:i], s) {
			return fmt.Errorf("edhoc: cipher suite %d is listed twice", s)
		}
	}
	return nil
}

// keyFits reports whether Key can authenticate this side with suite id.
func (c *Config) keyFits(id Suite, signs bool) bool {
	s, _ := suiteByID(id)
	pub := c.signerOrDHPublic(signs)
	if signs {
		_, ok := signaturePublicKey(pub, s)
		return ok
	}
	_, ok := dhPublicKey(pub, s.Curve)
	return ok
}

// signerOrDHPublic returns the public half of Key, or nil if Key is not of the
// kind the method needs.
func (c *Config) signerOrDHPublic(signs bool) crypto.PublicKey {
	if signs {
		if k, ok := c.Key.(crypto.Signer); ok && usableSigner(c.Key) {
			return k.Public()
		}
		return nil
	}
	if k, ok := c.Key.(*ecdh.PrivateKey); ok && k == nil {
		// PublicKey panics on a nil key.
		return nil
	}
	if k, ok := c.Key.(DHKey); ok {
		// A zero-value *ecdh.PrivateKey has no public key: do not let a nil
		// *ecdh.PublicKey become a non-nil crypto.PublicKey.
		if pub := k.PublicKey(); pub != nil {
			return pub
		}
	}
	return nil
}

// usableSigner reports whether the public half of a signing key can be taken
// and compared. Public panics on an Ed25519 key of the wrong length and on a
// nil pointer, and an ECDSA key without its curve, scalar or point panics
// when compared with the credential's key. Other signers are left to the
// application.
func usableSigner(key any) bool {
	switch k := key.(type) {
	case ed25519.PrivateKey:
		return len(k) == ed25519.PrivateKeySize
	case *ed25519.PrivateKey:
		return k != nil && len(*k) == ed25519.PrivateKeySize
	case *ecdsa.PrivateKey:
		return k != nil && k.Curve != nil && k.D != nil && k.X != nil && k.Y != nil //nolint:staticcheck // SA1019: only checked for nil.
	}
	return true
}

// dhPublicKey returns pub as an ECDH public key on curve.
func dhPublicKey(pub crypto.PublicKey, curve ecdh.Curve) (*ecdh.PublicKey, bool) {
	switch k := pub.(type) {
	case *ecdh.PublicKey:
		return k, k.Curve() == curve
	case *ecdsa.PublicKey:
		e, err := k.ECDH()
		return e, err == nil && e.Curve() == curve
	}
	return nil, false
}

// signaturePublicKey returns pub in the form the suite's signature algorithm
// verifies with.
func signaturePublicKey(pub crypto.PublicKey, s *suites.Suite) (crypto.PublicKey, bool) {
	if s.SigAlg == suites.AlgEdDSA {
		k, ok := pub.(ed25519.PublicKey)
		return k, ok && len(k) == ed25519.PublicKeySize
	}
	curve := s.SignatureCurve()
	switch k := pub.(type) {
	case *ecdsa.PublicKey:
		return k, k.Curve == curve
	case *ecdh.PublicKey:
		e, err := ecdsa.ParseUncompressedPublicKey(curve, k.Bytes())
		return e, err == nil
	}
	return nil, false
}

// samePublicKey reports whether a and b are the same key. A NIST curve key may
// be given as *ecdsa.PublicKey or *ecdh.PublicKey.
func samePublicKey(a, b crypto.PublicKey) bool {
	if ea, ok := a.(*ecdsa.PublicKey); ok {
		if e, err := ea.ECDH(); err == nil {
			a = e
		}
	}
	if eb, ok := b.(*ecdsa.PublicKey); ok {
		if e, err := eb.ECDH(); err == nil {
			b = e
		}
	}
	k, ok := a.(interface{ Equal(crypto.PublicKey) bool })
	return ok && k.Equal(b)
}
