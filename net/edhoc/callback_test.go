package edhoc

import (
	"bytes"
	"context"
	"crypto"
	"crypto/ecdh"
	"crypto/ecdsa"
	"crypto/ed25519"
	"crypto/elliptic"
	"crypto/rand"
	"errors"
	"math"
	"testing"
)

// Close called from GetConfig or PeerCredential ends the handshake, even if
// the callback then returns a usable answer.
func TestCloseInCallback(t *testing.T) {
	i, _, _, cfgR := newPair(t)
	msg1, err := i.WriteMessage1()
	if err != nil {
		t.Fatal(err)
	}
	var r *Responder
	r, err = NewResponder(&Config{
		Suites: []Suite{Suite2},
		GetConfig: func(context.Context, *Message1Info) (*Config, error) {
			r.Close()
			return cfgR, nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err = r.ReadMessage1(t.Context(), msg1); !errors.Is(err, ErrWrongState) {
		t.Fatalf("ReadMessage1 after Close in GetConfig: %v, want ErrWrongState", err)
	}
	if _, err = r.WriteMessage2(pairCR); !errors.Is(err, ErrWrongState) {
		t.Fatalf("WriteMessage2 after Close in GetConfig: %v, want ErrWrongState", err)
	}

	i, r, cfgI, _ := newPair(t)
	peer := cfgI.PeerCredential
	cfgI.PeerCredential = func(ctx context.Context, p *PeerInfo) (Credential, error) {
		i.Close()
		return peer(ctx, p)
	}
	msg1, err = i.WriteMessage1()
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
	if _, err = i.ReadMessage2(t.Context(), msg2); !errors.Is(err, ErrWrongState) {
		t.Fatalf("ReadMessage2 after Close in PeerCredential: %v, want ErrWrongState", err)
	}
	if _, err = i.WriteMessage3(); !errors.Is(err, ErrWrongState) {
		t.Fatalf("WriteMessage3 after Close in PeerCredential: %v, want ErrWrongState", err)
	}
}

// Callbacks get EAD that shares no memory with what the handshake returns,
// and the credential PeerCredential returns is copied.
func TestCallbacksGetCopies(t *testing.T) {
	i, _, _, cfgR := newPair(t)
	ead := []EAD{{Label: 5, Value: []byte{1, 2, 3}}}
	msg1, err := i.WriteMessage1(ead...)
	if err != nil {
		t.Fatal(err)
	}
	r, err := NewResponder(&Config{
		Suites: []Suite{Suite2},
		GetConfig: func(_ context.Context, m *Message1Info) (*Config, error) {
			m.EAD[0].Value[0] = 0xff
			return cfgR, nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	m1, err := r.ReadMessage1(t.Context(), msg1)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(m1.EAD[0].Value, ead[0].Value) {
		t.Fatalf("EAD_1 after GetConfig changed it = %x, want %x", m1.EAD[0].Value, ead[0].Value)
	}

	i, r, cfgI, _ := newPair(t)
	peer := cfgI.PeerCredential
	var raw []byte
	cfgI.PeerCredential = func(ctx context.Context, p *PeerInfo) (Credential, error) {
		p.EAD[0].Value[0] = 0xff
		c, lookupErr := peer(ctx, p)
		c.Raw = bytes.Clone(c.Raw)
		raw = c.Raw
		return c, lookupErr
	}
	msg1, err = i.WriteMessage1()
	if err != nil {
		t.Fatal(err)
	}
	if _, err = r.ReadMessage1(t.Context(), msg1); err != nil {
		t.Fatal(err)
	}
	msg2, err := r.WriteMessage2(pairCR, ead...)
	if err != nil {
		t.Fatal(err)
	}
	ead2, err := i.ReadMessage2(t.Context(), msg2)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(ead2[0].Value, ead[0].Value) {
		t.Fatalf("EAD_2 after PeerCredential changed it = %x, want %x", ead2[0].Value, ead[0].Value)
	}
	want := bytes.Clone(raw)
	clear(raw)
	msg3, err := i.WriteMessage3()
	if err != nil {
		t.Fatalf("WriteMessage3 after the application reused its buffer: %v", err)
	}
	if _, err = r.ReadMessage3(t.Context(), msg3); err != nil {
		t.Fatal(err)
	}
	s, err := i.Session()
	if err != nil {
		t.Fatal(err)
	}
	if got := s.PeerCredential().Raw; !bytes.Equal(got, want) {
		t.Fatal("Session.PeerCredential changed when the application reused its buffer")
	}
}

// A write given an EAD label the peer cannot read fails without ending the
// handshake: it can be called again.
func TestWriteUnreadableEADLabel(t *testing.T) {
	bad := EAD{Label: math.MinInt}
	i, r, _, _ := newPair(t)
	if _, err := i.WriteMessage1(bad); err == nil {
		t.Fatal("WriteMessage1 accepted EAD label math.MinInt")
	}
	msg1, err := i.WriteMessage1()
	if err != nil {
		t.Fatalf("WriteMessage1 after a rejected EAD label: %v", err)
	}
	if _, err = r.ReadMessage1(t.Context(), msg1); err != nil {
		t.Fatal(err)
	}
	if _, err = r.WriteMessage2(pairCR, bad); err == nil {
		t.Fatal("WriteMessage2 accepted EAD label math.MinInt")
	}
	msg2, err := r.WriteMessage2(pairCR)
	if err != nil {
		t.Fatalf("WriteMessage2 after a rejected EAD label: %v", err)
	}
	if _, err = i.ReadMessage2(t.Context(), msg2); err != nil {
		t.Fatal(err)
	}
	if _, err = i.WriteMessage3(bad); err == nil {
		t.Fatal("WriteMessage3 accepted EAD label math.MinInt")
	}
	msg3, err := i.WriteMessage3()
	if err != nil {
		t.Fatalf("WriteMessage3 after a rejected EAD label: %v", err)
	}
	if _, err = r.ReadMessage3(t.Context(), msg3); err != nil {
		t.Fatal(err)
	}
	if _, err = r.WriteMessage4(bad); err == nil {
		t.Fatal("WriteMessage4 accepted EAD label math.MinInt")
	}
	if _, err = r.Session(); err != nil {
		t.Fatalf("Session after a rejected EAD label: %v", err)
	}
	msg4, err := r.WriteMessage4()
	if err != nil {
		t.Fatalf("WriteMessage4 after a rejected EAD label: %v", err)
	}
	if _, err = i.ReadMessage4(msg4); err != nil {
		t.Fatal(err)
	}
}

// OSCORE on a closed session returns ErrWrongState, even if a connection
// identifier is too long to be an OSCORE ID.
func TestOSCOREClosedSession(t *testing.T) {
	i, r, _, _ := newPair(t)
	msg1, err := i.WriteMessage1()
	if err != nil {
		t.Fatal(err)
	}
	if _, err = r.ReadMessage1(t.Context(), msg1); err != nil {
		t.Fatal(err)
	}
	// Suite 2 uses AES-CCM: OSCORE IDs are at most 7 bytes.
	msg2, err := r.WriteMessage2(make([]byte, 8))
	if err != nil {
		t.Fatal(err)
	}
	if _, err = i.ReadMessage2(t.Context(), msg2); err != nil {
		t.Fatal(err)
	}
	if _, err = i.WriteMessage3(); err != nil {
		t.Fatal(err)
	}
	s, err := i.Session()
	if err != nil {
		t.Fatal(err)
	}
	if _, err = s.OSCORE(); err == nil || errors.Is(err, ErrWrongState) {
		t.Fatalf("OSCORE with an 8-byte C_R: %v, want the ID length error", err)
	}
	s.Close()
	if _, err = s.OSCORE(); !errors.Is(err, ErrWrongState) {
		t.Fatalf("OSCORE on a closed session: %v, want ErrWrongState", err)
	}
}

// A malformed Ed25519 or a nil private key is rejected, not a panic.
func TestMalformedSignatureKey(t *testing.T) {
	pub, _, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	cred, err := NewCCS("", []byte{1}, pub)
	if err != nil {
		t.Fatal(err)
	}
	// A P-256 credential, so that a zero-value key reaches the comparison
	// with the credential's key.
	p256, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	cred256, err := NewCCS("", []byte{2}, &p256.PublicKey)
	if err != nil {
		t.Fatal(err)
	}
	short := ed25519.PrivateKey(make([]byte, 10))
	for _, test := range []struct {
		method Method
		suite  Suite
		cred   Credential
		key    any
	}{
		{MethodSignSign, Suite0, cred, short},
		{MethodSignSign, Suite0, cred, &short},
		{MethodSignSign, Suite0, cred, (*ed25519.PrivateKey)(nil)},
		{MethodSignSign, Suite2, cred, (*ecdsa.PrivateKey)(nil)},
		{MethodStaticStatic, Suite2, cred, (*ecdh.PrivateKey)(nil)},
		{MethodSignSign, Suite2, cred256, &ecdsa.PrivateKey{}},
		{MethodSignSign, Suite2, cred256, &ecdsa.PrivateKey{PublicKey: ecdsa.PublicKey{Curve: elliptic.P256()}}},
		{MethodSignSign, Suite2, cred256, &ecdsa.PrivateKey{PublicKey: ecdsa.PublicKey{Curve: elliptic.P256()}, D: p256.D}}, //nolint:staticcheck // SA1019: a key without its point.
		{MethodSignSign, Suite2, cred256, &ecdsa.PrivateKey{PublicKey: p256.PublicKey}},                                     // the credential's point without D
		{MethodStaticStatic, Suite2, cred256, &ecdh.PrivateKey{}},
	} {
		cfg := &Config{
			Method:         test.method,
			Suites:         []Suite{test.suite},
			Credential:     test.cred,
			Key:            test.key,
			PeerCredential: lookup(test.cred),
		}
		if _, err = NewInitiator(cfg, []byte{1}); err == nil {
			t.Fatalf("NewInitiator accepted key %#v", test.key)
		}
		if _, err = NewResponder(cfg); err == nil {
			t.Fatalf("NewResponder accepted key %#v", test.key)
		}
	}
}

// A peer credential with a key that cannot be used fails the handshake
// instead of panicking later.
func TestPeerCredentialUnusableKey(t *testing.T) {
	for _, pub := range []crypto.PublicKey{
		&ecdsa.PublicKey{Curve: elliptic.P256()},
		ed25519.PublicKey(make([]byte, 10)),
		(*ecdh.PublicKey)(nil),
		(*ecdsa.PublicKey)(nil),
	} {
		i, r, cfgI, _ := newPair(t)
		peer := cfgI.PeerCredential
		cfgI.PeerCredential = func(ctx context.Context, p *PeerInfo) (Credential, error) {
			c, err := peer(ctx, p)
			c.PublicKey = pub
			return c, err
		}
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
		if _, err = i.ReadMessage2(t.Context(), msg2); err == nil {
			t.Fatalf("ReadMessage2 accepted a peer credential with an unusable %T", pub)
		}
	}
}

// Close called from the Responder's PeerCredential ends the handshake, and
// ErrWrongState wins over an error the callback then returns.
func TestCloseInResponderPeerCredential(t *testing.T) {
	for _, fail := range []bool{false, true} {
		i, r, _, cfgR := newPair(t)
		peer := cfgR.PeerCredential
		cfgR.PeerCredential = func(ctx context.Context, p *PeerInfo) (Credential, error) {
			r.Close()
			if fail {
				return Credential{}, errors.New("lookup failed")
			}
			return peer(ctx, p)
		}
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
		if _, err = i.ReadMessage2(t.Context(), msg2); err != nil {
			t.Fatal(err)
		}
		msg3, err := i.WriteMessage3()
		if err != nil {
			t.Fatal(err)
		}
		if _, err = r.ReadMessage3(t.Context(), msg3); !errors.Is(err, ErrWrongState) {
			t.Fatalf("ReadMessage3 after Close in PeerCredential (callback error %v): %v, want ErrWrongState", fail, err)
		}
		if _, err = r.Session(); !errors.Is(err, ErrWrongState) {
			t.Fatalf("Session after Close in PeerCredential: %v, want ErrWrongState", err)
		}
	}
}
