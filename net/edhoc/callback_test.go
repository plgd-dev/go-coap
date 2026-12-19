package edhoc

import (
	"bytes"
	"context"
	"crypto/ed25519"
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

// A writer fails on an EAD label the peer cannot read.
func TestWriteUnreadableEADLabel(t *testing.T) {
	bad := EAD{Label: math.MinInt}
	i, _, _, _ := newPair(t) //nolint:dogsled // Only the Initiator is needed.
	if _, err := i.WriteMessage1(bad); err == nil {
		t.Fatal("WriteMessage1 accepted EAD label math.MinInt")
	}

	i, r, _, _ := newPair(t)
	msg1, err := i.WriteMessage1()
	if err != nil {
		t.Fatal(err)
	}
	if _, err = r.ReadMessage1(t.Context(), msg1); err != nil {
		t.Fatal(err)
	}
	if _, err = r.WriteMessage2(pairCR, bad); err == nil {
		t.Fatal("WriteMessage2 accepted EAD label math.MinInt")
	}

	i, _ = throughMessage2(t)
	if _, err = i.WriteMessage3(bad); err == nil {
		t.Fatal("WriteMessage3 accepted EAD label math.MinInt")
	}

	i, r = throughMessage2(t)
	msg3, err := i.WriteMessage3()
	if err != nil {
		t.Fatal(err)
	}
	if _, err = r.ReadMessage3(t.Context(), msg3); err != nil {
		t.Fatal(err)
	}
	if _, err = r.WriteMessage4(bad); err == nil {
		t.Fatal("WriteMessage4 accepted EAD label math.MinInt")
	}
	if _, err = r.Session(); !errors.Is(err, ErrWrongState) {
		t.Fatalf("Session after WriteMessage4 failed: %v, want ErrWrongState", err)
	}
}

// throughMessage2 returns an Initiator and a Responder that have exchanged
// message_1 and message_2.
func throughMessage2(t *testing.T) (*Initiator, *Responder) {
	t.Helper()
	i, r, _, _ := newPair(t)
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
	return i, r
}

// OSCORE on a closed session returns ErrWrongState, even if a connection
// identifier is too long to be an OSCORE ID.
func TestOSCOREClosedSession(t *testing.T) {
	suite, _ := suiteByID(Suite2)
	s := &Session{suite: suite, cI: make([]byte, 8), cR: []byte{1}}
	if _, err := s.OSCORE(); !errors.Is(err, ErrWrongState) {
		t.Fatalf("OSCORE on a closed session: %v, want ErrWrongState", err)
	}
}

// A malformed Ed25519 key is rejected, not a panic.
func TestShortEd25519Key(t *testing.T) {
	pub, _, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	cred, err := NewCCS("", []byte{1}, pub)
	if err != nil {
		t.Fatal(err)
	}
	_, err = NewInitiator(&Config{
		Method:         MethodSignSign,
		Suites:         []Suite{Suite0},
		Credential:     cred,
		Key:            ed25519.PrivateKey(make([]byte, 10)),
		PeerCredential: lookup(cred),
	}, []byte{1})
	if err == nil {
		t.Fatal("NewInitiator accepted a 10-byte Ed25519 key")
	}
}
