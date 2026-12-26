package edhoc

import (
	"bytes"
	"crypto"
	"crypto/ecdh"
	"crypto/ecdsa"
	"errors"
	"io"
	"testing"

	"github.com/plgd-dev/go-coap/v3/net/edhoc/internal/cbor"
)

// closingSigner calls close before it signs.
type closingSigner struct {
	crypto.Signer
	close func()
}

func (s closingSigner) Sign(r io.Reader, digest []byte, opts crypto.SignerOpts) ([]byte, error) {
	s.close()
	return s.Signer.Sign(r, digest, opts)
}

// closingDH calls close before it computes the shared secret.
type closingDH struct {
	DHKey
	close func()
}

func (k closingDH) ECDH(remote *ecdh.PublicKey) ([]byte, error) {
	k.close()
	return k.DHKey.ECDH(remote)
}

// TestKeyCallbackCloses: a signer or DHKey that closes the handshake and
// then succeeds ends WriteMessage2 and WriteMessage3 with ErrWrongState,
// without a message or a session.
func TestKeyCallbackCloses(t *testing.T) {
	for _, method := range []Method{MethodSignSign, MethodStaticStatic} {
		signs := method == MethodSignSign
		for _, closeInitiator := range []bool{false, true} {
			keyI, credI := party(t, signs, Suite2, 0x01)
			keyR, credR := party(t, signs, Suite2, 0x02)
			var closeFn func()
			wrap := func(key any) any {
				if signs {
					return closingSigner{Signer: key.(crypto.Signer), close: func() { closeFn() }}
				}
				return closingDH{DHKey: key.(DHKey), close: func() { closeFn() }}
			}
			if closeInitiator {
				keyI = wrap(keyI)
			} else {
				keyR = wrap(keyR)
			}
			cfgI := &Config{Method: method, Suites: []Suite{Suite2}, Credential: credI, Key: keyI, PeerCredential: lookup(credR)}
			cfgR := &Config{Method: method, Suites: []Suite{Suite2}, Credential: credR, Key: keyR, PeerCredential: lookup(credI)}
			i, err := NewInitiator(cfgI, pairCI)
			if err != nil {
				t.Fatal(err)
			}
			r, err := NewResponder(cfgR)
			if err != nil {
				t.Fatal(err)
			}
			if closeInitiator {
				closeFn = i.Close
			} else {
				closeFn = r.Close
			}
			msg1, err := i.WriteMessage1()
			if err != nil {
				t.Fatal(err)
			}
			if _, err = r.ReadMessage1(t.Context(), msg1); err != nil {
				t.Fatal(err)
			}
			msg2, err := r.WriteMessage2(pairCR)
			if !closeInitiator {
				if !errors.Is(err, ErrWrongState) || msg2 != nil {
					t.Fatalf("%v: WriteMessage2 after Close in the key callback = %x, %v", method, msg2, err)
				}
				continue
			}
			if err != nil {
				t.Fatal(err)
			}
			if _, err = i.ReadMessage2(t.Context(), msg2); err != nil {
				t.Fatal(err)
			}
			msg3, err := i.WriteMessage3()
			if !errors.Is(err, ErrWrongState) || msg3 != nil {
				t.Fatalf("%v: WriteMessage3 after Close in the key callback = %x, %v", method, msg3, err)
			}
			if _, err = i.Session(); err == nil {
				t.Fatalf("%v: Session after Close in the key callback succeeded", method)
			}
		}
	}
}

// TestUnusableCredentialPublicKey: a typed nil or incomplete public key in
// Credential is refused instead of panicking in the comparison with Key.
func TestUnusableCredentialPublicKey(t *testing.T) {
	key, cred := party(t, true, Suite2, 0x01)
	for _, pub := range []crypto.PublicKey{
		(*ecdsa.PublicKey)(nil),
		(*ecdh.PublicKey)(nil),
		&ecdsa.PublicKey{},
	} {
		c := cred
		c.PublicKey = pub
		cfg := &Config{Method: MethodSignSign, Suites: []Suite{Suite2}, Credential: c, Key: key, PeerCredential: lookup(cred)}
		if _, err := NewInitiator(cfg, pairCI); err == nil {
			t.Fatalf("NewInitiator accepted Credential.PublicKey %#v", pub)
		}
		if _, err := NewResponder(cfg); err == nil {
			t.Fatalf("NewResponder accepted Credential.PublicKey %#v", pub)
		}
	}
}

// TestPeerConnIDAfterMalformedIDCredR: C_R is known once message_2 has
// been decrypted, also when ID_CRED_R after it is malformed, so that the
// error message can be sent to it (RFC 9528, Section 5.3.3).
func TestPeerConnIDAfterMalformedIDCredR(t *testing.T) {
	i, r, _, cfgR := newPair(t)
	msg1, err := i.WriteMessage1()
	if err != nil {
		t.Fatal(err)
	}
	if _, err = r.ReadMessage1(t.Context(), msg1); err != nil {
		t.Fatal(err)
	}
	msg2, err := r.WriteMessage2(pairCR)
	if err != nil {
		t.Fatal(err)
	}
	// message_2 is a byte string (2-byte header) of G_Y (32 bytes for
	// P-256) and CIPHERTEXT_2, PLAINTEXT_2 XOR KEYSTREAM_2, which starts
	// with C_R (3 bytes) and ID_CRED_R. Flipping bits of the ciphertext
	// flips the same bits of the plaintext: turn the first byte of
	// ID_CRED_R into 0xff, a break code, which no ID_CRED_R starts with.
	pos := 2 + 32 + len(cbor.AppendID(nil, pairCR))
	msg2[pos] ^= cfgR.Credential.ID.appendCompact(nil)[0] ^ 0xff
	if _, err = i.ReadMessage2(t.Context(), msg2); err == nil {
		t.Fatal("ReadMessage2 accepted a malformed ID_CRED_R")
	}
	if got := i.PeerConnID(); !bytes.Equal(got, pairCR) {
		t.Fatalf("PeerConnID = %x, want %x", got, pairCR)
	}
}
