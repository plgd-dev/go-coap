package edhoc

import (
	"bytes"
	"testing"
)

// TestPeerConnID: the Initiator keeps C_R once message_2 is decrypted, also
// when message_2 then fails, so that the error message can reach C_R.
func TestPeerConnID(t *testing.T) {
	i, r, _, _ := newPair(t)
	if i.PeerConnID() != nil {
		t.Fatal("PeerConnID before message_2")
	}
	msg1, _ := i.WriteMessage1()
	if _, err := r.ReadMessage1(t.Context(), msg1); err != nil {
		t.Fatal(err)
	}
	msg2, err := r.WriteMessage2(pairCR)
	if err != nil {
		t.Fatal(err)
	}
	msg2[len(msg2)-1] ^= 1
	if _, err = i.ReadMessage2(t.Context(), msg2); err == nil {
		t.Fatal("ReadMessage2 accepted a corrupted message_2")
	}
	if got := i.PeerConnID(); !bytes.Equal(got, pairCR) {
		t.Fatalf("PeerConnID = %x, want %x", got, pairCR)
	}
}

func TestMaxOSCOREIDLength(t *testing.T) {
	for suite, want := range map[Suite]int{
		Suite0: 7, Suite2: 7, // AES-CCM-16-64-128: 13-byte nonce
		Suite4: 6, Suite6: 6, Suite24: 6, // ChaCha20/Poly1305, AES-GCM: 12-byte nonce
		Suite(99): 0,
	} {
		if got := suite.MaxOSCOREIDLength(); got != want {
			t.Errorf("%v: MaxOSCOREIDLength = %d, want %d", suite, got, want)
		}
	}
}
