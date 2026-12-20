package edhoc

import (
	"bytes"
	"context"
	"crypto"
	"crypto/ecdh"
	"crypto/ecdsa"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"testing"

	"github.com/plgd-dev/go-coap/v3/net/edhoc/internal/suites"
)

var allSuites = []Suite{Suite0, Suite1, Suite2, Suite3, Suite4, Suite5, Suite6, Suite24}

// TestTrace1 runs the session of RFC 9529, Section 2: method 0, cipher suite
// 0, X.509 certificates identified by x5t.
func TestTrace1(t *testing.T) {
	tr := trace1(t)
	credI, err := NewX509(tr("CRED_I (Raw Value)"))
	if err != nil {
		t.Fatal(err)
	}
	credR, err := NewX509(tr("CRED_R (Raw Value)"))
	if err != nil {
		t.Fatal(err)
	}
	check(t, "ID_CRED_I", credI.ID.Bytes(), nil, tr("ID_CRED_I (CBOR Data Item)"))
	check(t, "ID_CRED_R", credR.ID.Bytes(), nil, tr("ID_CRED_R (CBOR Data Item)"))
	check(t, "CRED_R", credR.Raw, nil, tr("CRED_R (CBOR Data Item)"))

	i, err := NewInitiator(&Config{
		Method:         MethodSignSign,
		Suites:         []Suite{Suite0},
		Credential:     credI,
		Key:            ed25519.NewKeyFromSeed(tr("SK_I (Raw Value)")),
		PeerCredential: lookup(credR),
	}, tr("C_I (Raw Value)"))
	if err != nil {
		t.Fatal(err)
	}
	r, err := NewResponder(&Config{
		Method:         MethodSignSign,
		Suites:         []Suite{Suite0},
		Credential:     credR,
		Key:            ed25519.NewKeyFromSeed(tr("SK_R (Raw Value)")),
		PeerCredential: lookup(credI),
	})
	if err != nil {
		t.Fatal(err)
	}
	x, err := ecdh.X25519().NewPrivateKey(tr("X (Raw Value)"))
	if err != nil {
		t.Fatal(err)
	}
	y, err := ecdh.X25519().NewPrivateKey(tr("Y (Raw Value)"))
	if err != nil {
		t.Fatal(err)
	}
	i.h.eph, r.h.eph = x, y

	msg1, err := i.WriteMessage1()
	check(t, "message_1", msg1, err, tr("message_1 (CBOR Sequence)"))
	if _, err = r.ReadMessage1(t.Context(), msg1); err != nil {
		t.Fatal(err)
	}
	msg2, err := r.WriteMessage2(tr("C_R (Raw Value)"))
	check(t, "message_2", msg2, err, tr("message_2 (CBOR Sequence)"))
	if _, err = i.ReadMessage2(t.Context(), msg2); err != nil {
		t.Fatal(err)
	}
	msg3, err := i.WriteMessage3()
	check(t, "message_3", msg3, err, tr("message_3 (CBOR Sequence)"))
	if _, err = r.ReadMessage3(t.Context(), msg3); err != nil {
		t.Fatal(err)
	}
	msg4, err := r.WriteMessage4()
	check(t, "message_4", msg4, err, tr("message_4 (CBOR Sequence)"))
	if _, err := i.ReadMessage4(msg4); err != nil {
		t.Fatal(err)
	}
	si, _ := i.Session()
	sr, _ := r.Session()
	check(t, "PRK_out", si.prkOut, nil, tr("PRK_out (Raw Value)"))
	for _, s := range []*Session{si, sr} {
		o, err := s.OSCORE()
		if err != nil {
			t.Fatal(err)
		}
		check(t, "OSCORE Master Secret", o.MasterSecret, nil, tr("OSCORE Master Secret (Raw Value)"))
		check(t, "OSCORE Master Salt", o.MasterSalt, nil, tr("OSCORE Master Salt (Raw Value)"))
	}
	if o, _ := si.OSCORE(); hex.EncodeToString(o.SenderID) != hex.EncodeToString(tr("Client's OSCORE Sender ID (Raw Value)")) {
		t.Fatalf("client Sender ID = %x", o.SenderID)
	}
}

// party returns a key and credential for one side of a session with the
// given method and suite.
func party(t testing.TB, signs bool, suite Suite, kid byte) (any, Credential) {
	t.Helper()
	s, ok := suiteByID(suite)
	if !ok {
		t.Fatalf("suite %d not supported", suite)
	}
	var key any
	var pub crypto.PublicKey
	switch {
	case signs && s.SigAlg == suites.AlgEdDSA:
		p, k, err := ed25519.GenerateKey(rand.Reader)
		if err != nil {
			t.Fatal(err)
		}
		key, pub = k, p
	case signs:
		k, err := ecdsa.GenerateKey(s.SignatureCurve(), rand.Reader)
		if err != nil {
			t.Fatal(err)
		}
		key, pub = k, &k.PublicKey
	default:
		k, err := s.Curve.GenerateKey(rand.Reader)
		if err != nil {
			t.Fatal(err)
		}
		key, pub = k, k.PublicKey()
	}
	cred, err := NewCCS("", []byte{kid}, pub)
	if err != nil {
		t.Fatal(err)
	}
	return key, cred
}

func TestMethodsAndSuites(t *testing.T) {
	for _, suite := range allSuites {
		for m := MethodSignSign; m <= MethodStaticStatic; m++ {
			t.Run(fmt.Sprintf("suite %d method %d", suite, m), func(t *testing.T) {
				keyI, credI := party(t, m.initiatorSigns(), suite, 0x01)
				keyR, credR := party(t, m.responderSigns(), suite, 0x02)
				parsedI, err := ParseCCS(credI.Raw)
				if err != nil {
					t.Fatal(err)
				}
				parsedR, err := ParseCCS(credR.Raw)
				if err != nil {
					t.Fatal(err)
				}
				cfgI := &Config{
					Method: m, Suites: []Suite{suite},
					Credential: credI, Key: keyI, PeerCredential: lookup(parsedR),
				}
				cfgR := &Config{
					Method: m, Suites: []Suite{suite},
					Credential: credR, Key: keyR, PeerCredential: lookup(parsedI),
				}
				newSides := func() (*Initiator, *Responder) {
					i, errI := NewInitiator(cfgI, pairCI)
					if errI != nil {
						t.Fatal(errI)
					}
					r, errR := NewResponder(cfgR)
					if errR != nil {
						t.Fatal(errR)
					}
					return i, r
				}
				i, r := newSides()
				if err = run(t, i, r, nil, nil, nil); err != nil {
					t.Fatal(err)
				}
				si, _ := i.Session()
				sr, _ := r.Session()
				a, errA := si.Exporter(0, nil, 16)
				b, errB := sr.Exporter(0, nil, 16)
				if errA != nil || errB != nil {
					t.Fatalf("export: %v, %v", errA, errB)
				}
				if len(a) != 16 || hex.EncodeToString(a) != hex.EncodeToString(b) {
					t.Fatal("the two sides derived different keys")
				}

				// A Signature_or_MAC from someone without the private key is
				// rejected.
				_, imposter := party(t, m.responderSigns(), suite, 0x02)
				cfgI.PeerCredential = lookup(imposter)
				i, r = newSides()
				err = run(t, i, r, nil, nil, nil)
				if err == nil {
					t.Fatal("Initiator accepted a Responder with a different key")
				}
				var e *Error
				if !errors.As(err, &e) {
					t.Fatalf("error %v is not an *Error", err)
				}
				cfgI.PeerCredential = lookup(parsedR)

				_, imposter = party(t, m.initiatorSigns(), suite, 0x01)
				cfgR.PeerCredential = lookup(imposter)
				i, r = newSides()
				if err := run(t, i, r, nil, nil, nil); err == nil {
					t.Fatal("Responder accepted an Initiator with a different key")
				}
			})
		}
	}
}

func TestWrongKeyType(t *testing.T) {
	keyI, credI := party(t, true, Suite2, 0x01)
	keyR, credR := party(t, false, Suite2, 0x02)
	cfg := &Config{
		Method: MethodStaticStatic, Suites: []Suite{Suite2},
		Credential: credI, Key: keyI, PeerCredential: lookup(credR),
	}
	if _, err := NewInitiator(cfg, pairCI); err == nil {
		t.Fatal("NewInitiator accepted a signing key for static DH")
	}
	cfg = &Config{
		Method: MethodSignSign, Suites: []Suite{Suite2},
		Credential: credR, Key: keyR, PeerCredential: lookup(credI),
	}
	if _, err := NewResponder(cfg); err == nil {
		t.Fatal("NewResponder accepted a DH key for signing")
	}
}

// TestCredentialsByValue runs sessions where each side sends its credential
// in ID_CRED and the peer builds the Credential from it.
func TestCredentialsByValue(t *testing.T) {
	tr := trace1(t)
	fromX5Chain := func(_ context.Context, p *PeerInfo) (Credential, error) {
		chain, ok := p.ID.X5Chain()
		if !ok {
			return Credential{}, ErrUnknownCredential
		}
		return NewX509(chain[0])
	}
	fromKCCS := func(_ context.Context, p *PeerInfo) (Credential, error) {
		ccs, ok := p.ID.KCCS()
		if !ok {
			return Credential{}, ErrUnknownCredential
		}
		return ParseCCS(ccs)
	}

	credI, _ := NewX509(tr("CRED_I (Raw Value)"))
	credR, _ := NewX509(tr("CRED_R (Raw Value)"))
	credI.ID = X5Chain(tr("CRED_I (Raw Value)"))
	credR.ID = X5Chain(tr("CRED_R (Raw Value)"))
	keyI := ed25519.NewKeyFromSeed(tr("SK_I (Raw Value)"))
	keyR := ed25519.NewKeyFromSeed(tr("SK_R (Raw Value)"))
	t.Run("x5chain", func(t *testing.T) {
		testByValue(t,
			&Config{Method: MethodSignSign, Suites: []Suite{Suite0}, Credential: credI, Key: keyI, PeerCredential: fromX5Chain},
			&Config{Method: MethodSignSign, Suites: []Suite{Suite0}, Credential: credR, Key: keyR, PeerCredential: fromX5Chain})
	})

	for m := MethodSignSign; m <= MethodStaticStatic; m++ {
		keyI, credI := party(t, m.initiatorSigns(), Suite2, 0x01)
		keyR, credR := party(t, m.responderSigns(), Suite2, 0x02)
		credI.ID, credR.ID = KCCS(credI.Raw), KCCS(credR.Raw)
		t.Run(fmt.Sprintf("kccs method %d", m), func(t *testing.T) {
			testByValue(t,
				&Config{Method: m, Suites: []Suite{Suite2}, Credential: credI, Key: keyI, PeerCredential: fromKCCS},
				&Config{Method: m, Suites: []Suite{Suite2}, Credential: credR, Key: keyR, PeerCredential: fromKCCS})
		})
	}
}

// testByValue runs a handshake between an Initiator with cfgI and a
// Responder with cfgR and checks that each side got the other's credential.
func testByValue(t *testing.T, cfgI, cfgR *Config) {
	i, err := NewInitiator(cfgI, pairCI)
	if err != nil {
		t.Fatal(err)
	}
	r, err := NewResponder(cfgR)
	if err != nil {
		t.Fatal(err)
	}
	if err := run(t, i, r, nil, nil, nil); err != nil {
		t.Fatal(err)
	}
	si, _ := i.Session()
	sr, _ := r.Session()
	if !bytes.Equal(si.PeerCredential().Raw, cfgR.Credential.Raw) || !bytes.Equal(sr.PeerCredential().Raw, cfgI.Credential.Raw) {
		t.Fatal("peer credential does not match what was sent")
	}
}
