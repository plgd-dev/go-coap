package oscore

import (
	"bytes"
	"crypto"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/plgd-dev/go-coap/v3/message"
	"github.com/plgd-dev/go-coap/v3/message/codes"
	"golang.org/x/crypto/chacha20poly1305"
)

func mustHex(t *testing.T, value string) []byte {
	t.Helper()
	decoded, err := hex.DecodeString(value)
	if err != nil {
		t.Fatal(err)
	}
	return decoded
}

func TestReplayRecoveryChallengeRateLimitIsPerPeer(t *testing.T) {
	ctx := &Context{}
	now := time.Unix(100, 0)
	ctx.replayRecoveryNow = func() time.Time { return now }
	for range replayRecoveryChallengeLimit {
		if err := ctx.allowReplayRecoveryChallengeForPeer("peer-a"); err != nil {
			t.Fatalf("peer-a challenge rejected: %v", err)
		}
	}
	if err := ctx.allowReplayRecoveryChallengeForPeer("peer-a"); !errors.Is(err, ErrReplayRecoveryRateLimited) {
		t.Fatalf("peer-a over-limit error = %v, want ErrReplayRecoveryRateLimited", err)
	}
	if err := ctx.allowReplayRecoveryChallengeForPeer("peer-b"); err != nil {
		t.Fatalf("peer-b budget was consumed by peer-a: %v", err)
	}
	now = now.Add(replayRecoveryChallengeWindow)
	for range replayRecoveryChallengeLimit {
		if err := ctx.allowReplayRecoveryChallengeForPeer("peer-a"); err != nil {
			t.Fatalf("peer-a challenge after the rate-limit window was rejected: %v", err)
		}
	}
}

func TestReplayRecoveryPeerLimiterPrunesExpiredPeers(t *testing.T) {
	now := time.Unix(100, 0)
	ctx := &Context{
		replayRecoveryPeers: make(map[string]*replayRecoveryPeerState, replayRecoveryPeerLimit),
		replayRecoveryNow:   func() time.Time { return now },
	}
	for i := 0; i < replayRecoveryPeerLimit; i++ {
		ctx.replayRecoveryPeers[string(rune(i+1))] = &replayRecoveryPeerState{
			window: now.Add(-2 * replayRecoveryChallengeWindow),
			count:  replayRecoveryChallengeLimit,
		}
	}
	if err := ctx.allowReplayRecoveryChallengeForPeer("new-peer"); err != nil {
		t.Fatalf("expired peer entries blocked a new peer: %v", err)
	}
	if got := len(ctx.replayRecoveryPeers); got != 1 {
		t.Fatalf("peer limiter retained %d entries, want 1", got)
	}
}

func TestReplayRecoveryPeerLimiterEvictsOldestPeerAtCapacity(t *testing.T) {
	now := time.Unix(100, 0)
	ctx := &Context{
		replayRecoveryPeers: make(map[string]*replayRecoveryPeerState, replayRecoveryPeerLimit),
		replayRecoveryNow:   func() time.Time { return now },
	}
	for i := 0; i < replayRecoveryPeerLimit; i++ {
		window := now.Add(time.Duration(i) * time.Millisecond)
		ctx.replayRecoveryPeers[fmt.Sprintf("peer-%d", i)] = &replayRecoveryPeerState{
			window: window,
			count:  replayRecoveryChallengeLimit,
		}
	}
	if err := ctx.allowReplayRecoveryChallengeForPeer("new-peer"); err != nil {
		t.Fatalf("new peer challenge rejected at limiter capacity: %v", err)
	}
	if len(ctx.replayRecoveryPeers) != replayRecoveryPeerLimit {
		t.Fatalf("peer limiter size = %d, want %d", len(ctx.replayRecoveryPeers), replayRecoveryPeerLimit)
	}
	if _, exists := ctx.replayRecoveryPeers["peer-0"]; exists {
		t.Fatal("oldest peer entry was not evicted")
	}
	if _, exists := ctx.replayRecoveryPeers["new-peer"]; !exists {
		t.Fatal("new peer entry was not retained")
	}
}

func TestQBlock2ObserveWindowConfiguration(t *testing.T) {
	ctx, err := NewContext(ContextConfig{
		UnsafeVolatileSenderSequence: true,
		AcceptReplayStateLoss:        true,
		MasterSecret:                 []byte("Q-Block2 window configuration"),
		SenderID:                     []byte("client"),
		RecipientID:                  []byte("server"),
		QBlock2ObserveWindowSize:     64,
	})
	if err != nil {
		t.Fatal(err)
	}
	if ctx.qBlock2ObserveWindowSize != 64 {
		t.Fatalf("configured Q-Block2 Observe window = %d, want 64", ctx.qBlock2ObserveWindowSize)
	}
	_, err = NewContext(ContextConfig{
		UnsafeVolatileSenderSequence: true,
		AcceptReplayStateLoss:        true,
		MasterSecret:                 []byte("invalid Q-Block2 window configuration"),
		SenderID:                     []byte("client"),
		RecipientID:                  []byte("server"),
		QBlock2ObserveWindowSize:     maxQBlock2ObserveWindowSize + 1,
	})
	if !errors.Is(err, ErrInvalidContext) {
		t.Fatalf("oversized Q-Block2 Observe window error = %v, want ErrInvalidContext", err)
	}
	processor, err := NewProcessor(ProcessorConfig{Contexts: []*Context{ctx}})
	if err != nil {
		t.Fatal(err)
	}
	if err := processor.ValidateQBlock2ObserveWindow(64); err != nil {
		t.Fatalf("window validation rejected exact configured capacity: %v", err)
	}
	if err := processor.ValidateQBlock2ObserveWindow(65); !errors.Is(err, ErrInvalidContext) {
		t.Fatalf("undersized Q-Block2 Observe window error = %v, want ErrInvalidContext", err)
	}
}

func TestRFC8613AppendixC2DerivationAndNonce(t *testing.T) {
	ctx, err := NewContext(ContextConfig{
		UnsafeVolatileSenderSequence: true,
		AcceptReplayStateLoss:        true,
		MasterSecret:                 mustHex(t, "0102030405060708090a0b0c0d0e0f10"),
		SenderID:                     mustHex(t, "00"),
		RecipientID:                  mustHex(t, "01"),
	})
	if err != nil {
		t.Fatal(err)
	}
	senderKey, err := deriveKey(crypto.SHA256,
		mustHex(t, "0102030405060708090a0b0c0d0e0f10"),
		nil, mustHex(t, "00"), nil, "Key", 16, AEADAlgorithmAESCCM16_64_128,
	)
	if err != nil {
		t.Fatal(err)
	}
	recipientKey, err := deriveKey(crypto.SHA256,
		mustHex(t, "0102030405060708090a0b0c0d0e0f10"),
		nil, mustHex(t, "01"), nil, "Key", 16, AEADAlgorithmAESCCM16_64_128,
	)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(senderKey, mustHex(t, "321b26943253c7ffb6003b0b64d74041")) {
		t.Fatalf("sender key = %x", senderKey)
	}
	if !bytes.Equal(recipientKey, mustHex(t, "e57b5635815177cd679ab4bcec9d7dda")) {
		t.Fatalf("recipient key = %x", recipientKey)
	}
	if !bytes.Equal(ctx.commonIV, mustHex(t, "be35ae297d2dace910c52e99f9")) {
		t.Fatalf("common IV = %x", ctx.commonIV)
	}

	piv := []byte{0}
	senderNonce, err := ctx.nonce(piv, ctx.senderID)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(senderNonce, mustHex(t, "bf35ae297d2dace910c52e99f9")) {
		t.Fatalf("sender nonce = %x", senderNonce)
	}
	recipientNonce, err := ctx.nonce(piv, ctx.recipientID)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(recipientNonce, mustHex(t, "bf35ae297d2dace810c52e99f9")) {
		t.Fatalf("recipient nonce = %x", recipientNonce)
	}
}

func TestRFC8613AppendixC1DerivationWithMasterSalt(t *testing.T) {
	ctx, err := NewContext(ContextConfig{
		UnsafeVolatileSenderSequence: true,
		AcceptReplayStateLoss:        true,
		MasterSecret:                 mustHex(t, "0102030405060708090a0b0c0d0e0f10"),
		MasterSalt:                   mustHex(t, "9e7ca92223786340"),
		SenderID:                     []byte{},
		RecipientID:                  mustHex(t, "01"),
	})
	if err != nil {
		t.Fatal(err)
	}
	senderKey, err := deriveKey(crypto.SHA256,
		mustHex(t, "0102030405060708090a0b0c0d0e0f10"),
		mustHex(t, "9e7ca92223786340"), []byte{}, nil, "Key", 16, AEADAlgorithmAESCCM16_64_128,
	)
	if err != nil {
		t.Fatal(err)
	}
	recipientKey, err := deriveKey(crypto.SHA256,
		mustHex(t, "0102030405060708090a0b0c0d0e0f10"),
		mustHex(t, "9e7ca92223786340"), mustHex(t, "01"), nil, "Key", 16, AEADAlgorithmAESCCM16_64_128,
	)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(senderKey, mustHex(t, "f0910ed7295e6ad4b54fc793154302ff")) {
		t.Fatalf("sender key = %x", senderKey)
	}
	if !bytes.Equal(recipientKey, mustHex(t, "ffb14e093c94c9cac9471648b4f98710")) {
		t.Fatalf("recipient key = %x", recipientKey)
	}
	if !bytes.Equal(ctx.commonIV, mustHex(t, "4622d4dd6d944168eefb54987c")) {
		t.Fatalf("common IV = %x", ctx.commonIV)
	}
}

func TestRFC8613AppendixC3DerivationWithIDContext(t *testing.T) {
	ctx, err := NewContext(ContextConfig{
		UnsafeVolatileSenderSequence: true,
		AcceptReplayStateLoss:        true,
		MasterSecret:                 mustHex(t, "0102030405060708090a0b0c0d0e0f10"),
		MasterSalt:                   mustHex(t, "9e7ca92223786340"),
		IDContext:                    mustHex(t, "37cbf3210017a2d3"),
		SenderID:                     []byte{},
		RecipientID:                  mustHex(t, "01"),
	})
	if err != nil {
		t.Fatal(err)
	}

	senderKey, err := deriveKey(crypto.SHA256,
		mustHex(t, "0102030405060708090a0b0c0d0e0f10"),
		mustHex(t, "9e7ca92223786340"), []byte{},
		mustHex(t, "37cbf3210017a2d3"), "Key", 16, AEADAlgorithmAESCCM16_64_128,
	)
	if err != nil {
		t.Fatal(err)
	}
	recipientKey, err := deriveKey(crypto.SHA256,
		mustHex(t, "0102030405060708090a0b0c0d0e0f10"),
		mustHex(t, "9e7ca92223786340"), mustHex(t, "01"),
		mustHex(t, "37cbf3210017a2d3"), "Key", 16, AEADAlgorithmAESCCM16_64_128,
	)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(senderKey, mustHex(t, "af2a1300a5e95788b356336eeecd2b92")) {
		t.Fatalf("sender key = %x", senderKey)
	}
	if !bytes.Equal(recipientKey, mustHex(t, "e39a0c7c77b43f03b4b39ab9a268699f")) {
		t.Fatalf("recipient key = %x", recipientKey)
	}
	if !bytes.Equal(ctx.commonIV, mustHex(t, "2ca58fb85ff1b81c0b7181b85e")) {
		t.Fatalf("common IV = %x", ctx.commonIV)
	}
}

func TestSupportedAEADAlgorithms(t *testing.T) {
	tests := []struct {
		name    string
		id      AEADAlgorithm
		keySize int
		tagSize int
	}{
		{"A128GCM", AEADAlgorithmA128GCM, 16, 16},
		{"A192GCM", AEADAlgorithmA192GCM, 24, 16},
		{"A256GCM", AEADAlgorithmA256GCM, 32, 16},
		{"AES-CCM-16-64-128", AEADAlgorithmAESCCM16_64_128, 16, 8},
		{"AES-CCM-16-64-256", AEADAlgorithmAESCCM16_64_256, 32, 8},
		{"AES-CCM-64-64-128", AEADAlgorithmAESCCM64_64_128, 16, 8},
		{"AES-CCM-64-64-256", AEADAlgorithmAESCCM64_64_256, 32, 8},
		{"ChaCha20-Poly1305", AEADAlgorithmChaCha20Poly1305, 32, 16},
		{"AES-CCM-16-128-128", AEADAlgorithmAESCCM16_128_128, 16, 16},
		{"AES-CCM-16-128-256", AEADAlgorithmAESCCM16_128_256, 32, 16},
		{"AES-CCM-64-128-128", AEADAlgorithmAESCCM64_128_128, 16, 16},
		{"AES-CCM-64-128-256", AEADAlgorithmAESCCM64_128_256, 32, 16},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			secret := mustHex(t, "0102030405060708090a0b0c0d0e0f10")
			client, err := NewContext(ContextConfig{
				UnsafeVolatileSenderSequence: true,
				AcceptReplayStateLoss:        true,
				Algorithm:                    tt.id,
				MasterSecret:                 secret,
				SenderID:                     []byte{0},
				RecipientID:                  []byte{1},
			})
			if err != nil {
				t.Fatal(err)
			}
			server, err := NewContext(ContextConfig{
				UnsafeVolatileSenderSequence: true,
				AcceptReplayStateLoss:        true,
				Algorithm:                    tt.id,
				MasterSecret:                 secret,
				SenderID:                     []byte{1},
				RecipientID:                  []byte{0},
			})
			if err != nil {
				t.Fatal(err)
			}
			if client.Algorithm() != tt.id || client.senderAEAD.Overhead() != tt.tagSize {
				t.Fatalf("algorithm parameters = %d/%d", client.Algorithm(), client.senderAEAD.Overhead())
			}
			derivedKey, err := deriveKey(crypto.SHA256, secret, nil, []byte{0}, nil, "Key", tt.keySize, tt.id)
			if err != nil {
				t.Fatal(err)
			}
			if len(derivedKey) != tt.keySize {
				t.Fatalf("derived key length = %d, want %d", len(derivedKey), tt.keySize)
			}

			aadBuilder := func(partialIV []byte) ([]byte, error) {
				return BuildAADWithAlgorithm(tt.id, []byte{0}, partialIV, nil)
			}
			piv, ciphertext, err := client.Seal([]byte("OSCORE algorithm test"), aadBuilder)
			if err != nil {
				t.Fatal(err)
			}
			aad, err := BuildAADWithAlgorithm(tt.id, []byte{0}, piv, nil)
			if err != nil {
				t.Fatal(err)
			}
			opened, err := server.Open(piv, ciphertext, aad)
			if err != nil {
				t.Fatal(err)
			}
			if string(opened) != "OSCORE algorithm test" {
				t.Fatalf("opened plaintext = %q", opened)
			}
		})
	}
}

func TestNewContextRejectsUnsupportedAEADAlgorithm(t *testing.T) {
	_, err := NewContext(ContextConfig{
		UnsafeVolatileSenderSequence: true,
		AcceptReplayStateLoss:        true,
		Algorithm:                    AEADAlgorithm(999),
		MasterSecret:                 []byte{1},
	})
	if !errors.Is(err, ErrUnsupportedAlgorithm) {
		t.Fatalf("unsupported algorithm error = %v", err)
	}
}

func TestNewContextRejectsUnsupportedHKDFHash(t *testing.T) {
	for _, hash := range []crypto.Hash{crypto.MD5, crypto.SHA1, crypto.SHA224, crypto.SHA3_256, crypto.SHA512_256, crypto.Hash(999)} {
		_, err := NewContext(ContextConfig{
			UnsafeVolatileSenderSequence: true,
			AcceptReplayStateLoss:        true,
			HKDFHash:                     hash,
			MasterSecret:                 []byte{1},
			SenderID:                     []byte{0},
			RecipientID:                  []byte{1},
		})
		if !errors.Is(err, ErrUnsupportedHKDFHash) {
			t.Fatalf("HKDF hash %v error = %v, want ErrUnsupportedHKDFHash", hash, err)
		}
	}
}

func TestNewContextDefaultsHKDFHashToSHA256(t *testing.T) {
	for _, hash := range []crypto.Hash{0, crypto.SHA256} {
		context, err := NewContext(ContextConfig{
			UnsafeVolatileSenderSequence: true,
			AcceptReplayStateLoss:        true,
			HKDFHash:                     hash,
			MasterSecret:                 mustHex(t, "0102030405060708090a0b0c0d0e0f10"),
			MasterSalt:                   mustHex(t, "9e7ca92223786340"),
			SenderID:                     []byte{},
			RecipientID:                  mustHex(t, "01"),
		})
		if err != nil {
			t.Fatal(err)
		}
		// RFC 8613 Appendix C.1.1 Common IV.
		if want := mustHex(t, "4622d4dd6d944168eefb54987c"); !bytes.Equal(context.commonIV, want) {
			t.Fatalf("HKDF hash %v Common IV = %x, want %x", hash, context.commonIV, want)
		}
	}
}

func TestBoundedAEADOpenRejectsOversizeCiphertext(t *testing.T) {
	aead, err := chacha20poly1305.New(make([]byte, chacha20poly1305.KeySize))
	if err != nil {
		t.Fatal(err)
	}
	bounded := boundedAEAD{AEAD: aead, maxLength: 4}
	nonce := make([]byte, aead.NonceSize())
	if _, err := bounded.Open(nil, nonce, make([]byte, 4+aead.Overhead()+1), nil); !errors.Is(err, errBoundedAEADOpen) {
		t.Fatalf("oversize Open error = %v, want errBoundedAEADOpen", err)
	}
	sealed := bounded.Seal(nil, nonce, []byte("data"), nil)
	if opened, err := bounded.Open(nil, nonce, sealed, nil); err != nil || string(opened) != "data" {
		t.Fatalf("Open at the limit = %q, %v", opened, err)
	}
}

func TestNewContextLimitsIDsToAlgorithmNonce(t *testing.T) {
	for _, tt := range []struct {
		algorithm AEADAlgorithm
		maxID     int
	}{
		{AEADAlgorithmAESCCM16_64_128, 7},
		{AEADAlgorithmA128GCM, 6},
		{AEADAlgorithmChaCha20Poly1305, 6},
		{AEADAlgorithmAESCCM64_64_128, 1},
		{AEADAlgorithmAESCCM64_128_256, 1},
	} {
		newContext := func(senderID, recipientID []byte) (*Context, error) {
			return NewContext(ContextConfig{
				UnsafeVolatileSenderSequence: true,
				AcceptReplayStateLoss:        true,
				Algorithm:                    tt.algorithm,
				MasterSecret:                 []byte{1},
				SenderID:                     senderID,
				RecipientID:                  recipientID,
			})
		}
		longest := bytes.Repeat([]byte{1}, tt.maxID)
		context, err := newContext(longest, []byte{})
		if err != nil {
			t.Fatalf("algorithm %d with %d-byte sender ID: %v", tt.algorithm, tt.maxID, err)
		}
		if _, _, err := context.Seal(nil, func([]byte) ([]byte, error) { return nil, nil }); err != nil {
			t.Fatalf("algorithm %d seal with %d-byte sender ID: %v", tt.algorithm, tt.maxID, err)
		}
		tooLong := bytes.Repeat([]byte{2}, tt.maxID+1)
		if _, err := newContext(tooLong, []byte{}); !errors.Is(err, ErrInvalidContext) {
			t.Fatalf("algorithm %d with %d-byte sender ID error = %v, want ErrInvalidContext", tt.algorithm, tt.maxID+1, err)
		}
		if _, err := newContext([]byte{}, tooLong); !errors.Is(err, ErrInvalidContext) {
			t.Fatalf("algorithm %d with %d-byte recipient ID error = %v, want ErrInvalidContext", tt.algorithm, tt.maxID+1, err)
		}
		if tt.maxID < maxIdentifierSize {
			kid := bytes.Repeat([]byte{3}, maxIdentifierSize)
			encoded, err := (OptionValue{PartialIV: []byte{0}, SenderID: kid, SenderIDSet: true}).MarshalBinary()
			if err != nil {
				t.Fatalf("algorithm %d encode 7-byte KID: %v", tt.algorithm, err)
			}
			decoded, _, err := parseOSCOREOuter(message.Options{{ID: message.OSCORE, Value: encoded}})
			if err != nil {
				t.Fatalf("algorithm %d decode 7-byte KID: %v", tt.algorithm, err)
			}
			if _, err := context.nonce(decoded.PartialIV, kid); err == nil {
				t.Fatalf("algorithm %d accepted 7-byte KID despite %d-byte limit", tt.algorithm, tt.maxID)
			}
		}
	}
}

func TestNewContextRejectsIdenticalIDs(t *testing.T) {
	_, err := NewContext(ContextConfig{
		UnsafeVolatileSenderSequence: true,
		AcceptReplayStateLoss:        true,
		MasterSecret:                 []byte("0123456789abcdef"),
		SenderID:                     []byte{1},
		RecipientID:                  []byte{1},
	})
	if !errors.Is(err, ErrInvalidContext) {
		t.Fatalf("identical IDs error = %v, want %v", err, ErrInvalidContext)
	}
}

func TestNewContextRequiresReplayStatePersistenceOrExplicitOptIn(t *testing.T) {
	cfg := ContextConfig{
		MasterSecret: []byte("0123456789abcdef"),
		SenderID:     []byte{1},
		RecipientID:  []byte{2},
	}
	if _, err := NewContext(cfg); !errors.Is(err, ErrInvalidContext) {
		t.Fatalf("context without replay-state policy error = %v, want %v", err, ErrInvalidContext)
	} else if !strings.Contains(err.Error(), "ReplayWindowStore") || !strings.Contains(err.Error(), "AcceptReplayStateLoss") {
		t.Fatalf("replay-state policy error is not actionable: %v", err)
	}

	cfg.AcceptReplayStateLoss = true
	cfg.UnsafeVolatileSenderSequence = true
	if _, err := NewContext(cfg); err != nil {
		t.Fatalf("context with explicit replay-state-loss opt-in: %v", err)
	}

	cfg.AcceptReplayStateLoss = false
	cfg.ReplayWindowStore = &testReplayWindowStore{}
	if _, err := NewContext(cfg); err != nil {
		t.Fatalf("context with replay window store: %v", err)
	}
	cfg.RequireEchoRecovery = true
	if _, err := NewContext(cfg); !errors.Is(err, ErrInvalidContext) {
		t.Fatalf("context combining replay store and Echo recovery error = %v, want %v", err, ErrInvalidContext)
	}
}

func TestNewContextRequiresSenderSequencePersistenceOrExplicitOptIn(t *testing.T) {
	cfg := ContextConfig{
		AcceptReplayStateLoss: true,
		MasterSecret:          []byte("0123456789abcdef"),
		SenderID:              []byte{1},
		RecipientID:           []byte{2},
	}
	if _, err := NewContext(cfg); !errors.Is(err, ErrInvalidContext) {
		t.Fatalf("context without sender-sequence policy error = %v, want %v", err, ErrInvalidContext)
	} else if !strings.Contains(err.Error(), "SenderSequenceStore") ||
		!strings.Contains(err.Error(), "UnsafeVolatileSenderSequence") {
		t.Fatalf("sender-sequence policy error is not actionable: %v", err)
	}

	cfg.UnsafeVolatileSenderSequence = true
	first, err := NewContext(cfg)
	if err != nil {
		t.Fatalf("context with volatile sender-sequence opt-in: %v", err)
	}
	firstPartialIV, err := first.NextPartialIV()
	if err != nil {
		t.Fatal(err)
	}

	cfg.UnsafeVolatileSenderSequence = false
	_, recreateErr := NewContext(cfg)
	if !errors.Is(recreateErr, ErrInvalidContext) {
		t.Fatalf("recreated context without sender-sequence policy error = %v, want %v", recreateErr, ErrInvalidContext)
	}

	cfg.UnsafeVolatileSenderSequence = true
	recreated, err := NewContext(cfg)
	if err != nil {
		t.Fatalf("recreated context with explicit volatile sender-sequence opt-in: %v", err)
	}
	recreatedPartialIV, err := recreated.NextPartialIV()
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(firstPartialIV, recreatedPartialIV) {
		t.Fatalf("recreated context Partial IV = %x, want repeated volatile value %x", recreatedPartialIV, firstPartialIV)
	}

	cfg.UnsafeVolatileSenderSequence = false
	cfg.SenderSequenceStore = &testSenderSequenceStore{}
	if _, err := NewContext(cfg); err != nil {
		t.Fatalf("context with durable sender sequence store: %v", err)
	}
}

func TestNewContextIDContextFitsMaximumRequestOption(t *testing.T) {
	senderID := bytes.Repeat([]byte{1}, maxIdentifierSize)
	recipientID := bytes.Repeat([]byte{2}, maxIdentifierSize)
	maxIDContextSize := maxOSCOREOptionLength - 1 - 5 - 1 - len(senderID)
	context, err := NewContext(ContextConfig{
		UnsafeVolatileSenderSequence: true,
		AcceptReplayStateLoss:        true,
		MasterSecret:                 []byte("0123456789abcdef"),
		IDContext:                    bytes.Repeat([]byte{3}, maxIDContextSize),
		SenderID:                     senderID,
		RecipientID:                  recipientID,
		SenderSequenceNumber:         maxPartialIV,
	})
	if err != nil {
		t.Fatalf("NewContext at maximum request option size: %v", err)
	}
	protected, _, err := context.ProtectRequest(message.Message{Code: codes.GET})
	if err != nil {
		t.Fatalf("ProtectRequest at maximum Partial IV: %v", err)
	}
	start, end, err := protected.Options.Find(message.OSCORE)
	if err != nil {
		t.Fatal(err)
	}
	if got := len(protected.Options[start].Value); got != maxOSCOREOptionLength {
		t.Fatalf("OSCORE option length = %d, want %d", got, maxOSCOREOptionLength)
	}
	if end-start != 1 {
		t.Fatalf("OSCORE option count = %d, want 1", end-start)
	}

	_, err = NewContext(ContextConfig{
		UnsafeVolatileSenderSequence: true,
		AcceptReplayStateLoss:        true,
		MasterSecret:                 []byte("0123456789abcdef"),
		IDContext:                    bytes.Repeat([]byte{3}, maxIDContextSize+1),
		SenderID:                     senderID,
		RecipientID:                  recipientID,
	})
	if !errors.Is(err, ErrInvalidContext) {
		t.Fatalf("oversized ID Context error = %v, want %v", err, ErrInvalidContext)
	}
}

func TestNewContextIDContextUsesBothIDs(t *testing.T) {
	_, err := NewContext(ContextConfig{
		UnsafeVolatileSenderSequence: true,
		AcceptReplayStateLoss:        true,
		MasterSecret:                 []byte("0123456789abcdef"),
		SenderID:                     []byte{1},
		RecipientID:                  []byte{1, 2, 3, 4, 5, 6, 7},
		IDContext:                    bytes.Repeat([]byte{3}, 242),
	})
	if !errors.Is(err, ErrInvalidContext) {
		t.Fatalf("oversized ID Context for recipient ID error = %v, want %v", err, ErrInvalidContext)
	}
}

func TestNewContextOwnsConfigurationSlices(t *testing.T) {
	masterSecret := []byte("caller-owned secret material")
	masterSalt := []byte("salt")
	idContext := []byte{0xa1}
	senderID := []byte{0x10}
	recipientID := []byte{0x20}
	server, err := NewContext(ContextConfig{
		UnsafeVolatileSenderSequence: true,
		AcceptReplayStateLoss:        true,
		MasterSecret:                 append([]byte(nil), masterSecret...),
		MasterSalt:                   append([]byte(nil), masterSalt...),
		IDContext:                    append([]byte(nil), idContext...),
		SenderID:                     append([]byte(nil), recipientID...),
		RecipientID:                  append([]byte(nil), senderID...),
	})
	if err != nil {
		t.Fatal(err)
	}
	client, err := NewContext(ContextConfig{
		UnsafeVolatileSenderSequence: true,
		AcceptReplayStateLoss:        true,
		MasterSecret:                 masterSecret,
		MasterSalt:                   masterSalt,
		IDContext:                    idContext,
		SenderID:                     senderID,
		RecipientID:                  recipientID,
	})
	if err != nil {
		t.Fatal(err)
	}
	masterSecret[0] ^= 0xff
	masterSalt[0] ^= 0xff
	idContext[0] ^= 0xff
	senderID[0] ^= 0xff
	recipientID[0] ^= 0xff
	if !bytes.Equal(client.SenderID(), []byte{0x10}) ||
		!bytes.Equal(client.RecipientID(), []byte{0x20}) {
		t.Fatal("mutating caller-owned identifiers changed Context identifiers")
	}
	if got, set := client.IDContext(); !set || !bytes.Equal(got, []byte{0xa1}) {
		t.Fatalf("ID Context = %x, set=%t; want a1, true", got, set)
	}
	protected, _, err := client.ProtectRequest(message.Message{Code: codes.GET})
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := server.UnprotectRequest(protected); err != nil {
		t.Fatalf("peer could not authenticate using constructor-time values: %v", err)
	}
}

func TestContextSealOpenAndReplayProtection(t *testing.T) {
	client, err := NewContext(ContextConfig{
		UnsafeVolatileSenderSequence: true,
		AcceptReplayStateLoss:        true,
		MasterSecret:                 mustHex(t, "0102030405060708090a0b0c0d0e0f10"),
		SenderID:                     mustHex(t, "00"),
		RecipientID:                  mustHex(t, "01"),
	})
	if err != nil {
		t.Fatal(err)
	}
	server, err := NewContext(ContextConfig{
		UnsafeVolatileSenderSequence: true,
		AcceptReplayStateLoss:        true,
		MasterSecret:                 mustHex(t, "0102030405060708090a0b0c0d0e0f10"),
		SenderID:                     mustHex(t, "01"),
		RecipientID:                  mustHex(t, "00"),
	})
	if err != nil {
		t.Fatal(err)
	}

	aad := []byte("external AAD")
	plaintext := []byte("serialized inner CoAP message")
	piv, ciphertext, err := client.Seal(plaintext, func([]byte) ([]byte, error) {
		return aad, nil
	})
	if err != nil {
		t.Fatal(err)
	}
	got, err := server.Open(piv, ciphertext, aad)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, plaintext) {
		t.Fatalf("plaintext = %q, want %q", got, plaintext)
	}
	if _, replayErr := server.Open(piv, ciphertext, aad); !errors.Is(replayErr, ErrReplay) {
		t.Fatalf("replayed message error = %v, want ErrReplay", replayErr)
	}

	piv, ciphertext, err = client.Seal(plaintext, func([]byte) ([]byte, error) {
		return aad, nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, authErr := server.Open(piv, ciphertext, []byte("wrong AAD")); authErr == nil {
		t.Fatal("expected authentication failure")
	}
	if _, openErr := server.Open(piv, ciphertext, aad); openErr != nil {
		t.Fatalf("failed authentication consumed replay sequence: %v", openErr)
	}
}

func TestContextReplayWindowRestoredAfterRestart(t *testing.T) {
	masterSecret := mustHex(t, "0102030405060708090a0b0c0d0e0f10")
	client, err := NewContext(ContextConfig{
		UnsafeVolatileSenderSequence: true,
		AcceptReplayStateLoss:        true,
		MasterSecret:                 masterSecret,
		SenderID:                     mustHex(t, "00"),
		RecipientID:                  mustHex(t, "01"),
	})
	if err != nil {
		t.Fatal(err)
	}
	store := &testReplayWindowStore{}
	serverConfig := ContextConfig{
		UnsafeVolatileSenderSequence: true,
		MasterSecret:                 masterSecret,
		SenderID:                     mustHex(t, "01"),
		RecipientID:                  mustHex(t, "00"),
		ReplayWindowStore:            store,
	}
	server, err := NewContext(serverConfig)
	if err != nil {
		t.Fatal(err)
	}
	aad := []byte("external AAD")
	piv, ciphertext, err := client.Seal([]byte("request"), func([]byte) ([]byte, error) {
		return aad, nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, openErr := server.Open(piv, ciphertext, aad); openErr != nil {
		t.Fatal(openErr)
	}

	restartedServer, err := NewContext(serverConfig)
	if err != nil {
		t.Fatal(err)
	}
	if _, replayErr := restartedServer.Open(piv, ciphertext, aad); !errors.Is(replayErr, ErrReplay) {
		t.Fatalf("replayed request after receiver restart error = %v, want ErrReplay", replayErr)
	}
}

func TestRFC8613AppendixC4Encryption(t *testing.T) {
	client, err := NewContext(ContextConfig{
		UnsafeVolatileSenderSequence: true,
		AcceptReplayStateLoss:        true,
		MasterSecret:                 mustHex(t, "0102030405060708090a0b0c0d0e0f10"),
		MasterSalt:                   mustHex(t, "9e7ca92223786340"),
		SenderID:                     []byte{},
		RecipientID:                  mustHex(t, "01"),
		SenderSequenceNumber:         20,
	})
	if err != nil {
		t.Fatal(err)
	}

	aad := mustHex(t, "8368456e63727970743040488501810a40411440")
	plaintext := mustHex(t, "01b3747631")
	partialIV, ciphertext, err := client.Seal(plaintext, func(partialIV []byte) ([]byte, error) {
		if !bytes.Equal(partialIV, mustHex(t, "14")) {
			t.Errorf("AAD builder Partial IV = %x, want 14", partialIV)
		}
		return aad, nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(partialIV, mustHex(t, "14")) {
		t.Fatalf("Partial IV = %x, want 14", partialIV)
	}
	if !bytes.Equal(ciphertext, mustHex(t, "612f1092f1776f1c1668b3825e")) {
		t.Fatalf("ciphertext = %x", ciphertext)
	}

	server, err := NewContext(ContextConfig{
		UnsafeVolatileSenderSequence: true,
		AcceptReplayStateLoss:        true,
		MasterSecret:                 mustHex(t, "0102030405060708090a0b0c0d0e0f10"),
		MasterSalt:                   mustHex(t, "9e7ca92223786340"),
		SenderID:                     mustHex(t, "01"),
		RecipientID:                  []byte{},
	})
	if err != nil {
		t.Fatal(err)
	}
	opened, err := server.Open(partialIV, ciphertext, aad)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(opened, plaintext) {
		t.Fatalf("opened plaintext = %x, want %x", opened, plaintext)
	}
}

func TestContextSequenceExhaustion(t *testing.T) {
	ctx, err := NewContext(ContextConfig{
		UnsafeVolatileSenderSequence: true,
		AcceptReplayStateLoss:        true,
		MasterSecret:                 []byte{1},
		SenderID:                     []byte{0},
		RecipientID:                  []byte{1},
		SenderSequenceNumber:         maxPartialIV,
	})
	if err != nil {
		t.Fatal(err)
	}
	piv, err := ctx.NextPartialIV()
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(piv, mustHex(t, "ffffffffff")) {
		t.Fatalf("max Partial IV = %x", piv)
	}
	if _, err := ctx.NextPartialIV(); !errors.Is(err, ErrSenderSequenceExhausted) {
		t.Fatalf("sequence exhaustion error = %v", err)
	}
}

func TestContextRejectsOversizedPlaintextWithoutConsumingSequence(t *testing.T) {
	ctx, err := NewContext(ContextConfig{
		UnsafeVolatileSenderSequence: true,
		AcceptReplayStateLoss:        true,
		MasterSecret:                 []byte{1},
		SenderID:                     []byte{0},
		RecipientID:                  []byte{1},
	})
	if err != nil {
		t.Fatal(err)
	}
	builderCalled := false
	_, _, err = ctx.Seal(make([]byte, ctx.senderAEAD.MaxLength()+1), func([]byte) ([]byte, error) {
		builderCalled = true
		return nil, nil
	})
	if !errors.Is(err, ErrPlaintextTooLarge) {
		t.Fatalf("oversized plaintext error = %v", err)
	}
	if builderCalled {
		t.Fatal("AAD builder called for oversized plaintext")
	}
	piv, err := ctx.NextPartialIV()
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(piv, []byte{0}) {
		t.Fatalf("sequence consumed on size failure: next Partial IV = %x", piv)
	}
}

func TestContextConcurrentSequenceAllocation(t *testing.T) {
	ctx, err := NewContext(ContextConfig{
		UnsafeVolatileSenderSequence: true,
		AcceptReplayStateLoss:        true,
		MasterSecret:                 []byte{1},
		SenderID:                     []byte{0},
		RecipientID:                  []byte{1},
	})
	if err != nil {
		t.Fatal(err)
	}
	const count = 128
	values := make(chan uint64, count)
	var wg sync.WaitGroup
	for range count {
		wg.Add(1)
		go func() {
			defer wg.Done()
			piv, err := ctx.NextPartialIV()
			if err != nil {
				t.Error(err)
				return
			}
			value, err := decodePartialIV(piv)
			if err != nil {
				t.Error(err)
				return
			}
			values <- value
		}()
	}
	wg.Wait()
	close(values)
	seen := make(map[uint64]bool, count)
	for value := range values {
		if seen[value] {
			t.Fatalf("duplicate sequence number %d", value)
		}
		seen[value] = true
	}
	if len(seen) != count {
		t.Fatalf("allocated %d unique sequence numbers, want %d", len(seen), count)
	}
}

func TestContextPersistentSequenceStoreSurvivesRecreation(t *testing.T) {
	store := &testSenderSequenceStore{}
	newContext := func() *Context {
		ctx, err := NewContext(ContextConfig{
			UnsafeVolatileSenderSequence: true,
			AcceptReplayStateLoss:        true,
			MasterSecret:                 []byte{1},
			SenderID:                     []byte{0},
			RecipientID:                  []byte{1},
			SenderSequenceStore:          store,
		})
		if err != nil {
			t.Fatal(err)
		}
		return ctx
	}

	first, err := newContext().NextPartialIV()
	if err != nil {
		t.Fatal(err)
	}
	second, err := newContext().NextPartialIV()
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(first, []byte{0}) || !bytes.Equal(second, []byte{1}) {
		t.Fatalf("persistent sequence numbers = %x, %x; want 00, 01", first, second)
	}
}

func TestContextPersistentSequenceStoreConcurrentAcrossContexts(t *testing.T) {
	store := &testSenderSequenceStore{}
	newContext := func() *Context {
		ctx, err := NewContext(ContextConfig{
			UnsafeVolatileSenderSequence: true,
			AcceptReplayStateLoss:        true,
			MasterSecret:                 []byte{1},
			SenderID:                     []byte{0},
			RecipientID:                  []byte{1},
			SenderSequenceStore:          store,
		})
		if err != nil {
			t.Fatal(err)
		}
		return ctx
	}
	contexts := []*Context{newContext(), newContext()}
	const count = 64
	values := make(chan uint64, count)
	var wg sync.WaitGroup
	for i := range count {
		wg.Add(1)
		go func() {
			defer wg.Done()
			piv, err := contexts[i%len(contexts)].NextPartialIV()
			if err != nil {
				t.Error(err)
				return
			}
			value, err := decodePartialIV(piv)
			if err != nil {
				t.Error(err)
				return
			}
			values <- value
		}()
	}
	wg.Wait()
	close(values)
	seen := make(map[uint64]bool, count)
	for value := range values {
		if seen[value] {
			t.Fatalf("persistent store returned duplicate sequence number %d", value)
		}
		seen[value] = true
	}
	if len(seen) != count {
		t.Fatalf("reserved %d unique sequence numbers, want %d", len(seen), count)
	}
}

func TestContextPersistentSequenceStoreErrorsAndExhaustion(t *testing.T) {
	storeErr := errors.New("storage unavailable")
	ctx, err := NewContext(ContextConfig{
		UnsafeVolatileSenderSequence: true,
		AcceptReplayStateLoss:        true,
		MasterSecret:                 []byte{1},
		SenderID:                     []byte{0},
		RecipientID:                  []byte{1},
		SenderSequenceStore: &testSenderSequenceStore{
			err: storeErr,
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, sequenceErr := ctx.NextPartialIV(); !errors.Is(sequenceErr, storeErr) {
		t.Fatalf("sequence store error = %v, want wrapped storage error", sequenceErr)
	}

	exhausted, err := NewContext(ContextConfig{
		AcceptReplayStateLoss: true,
		MasterSecret:          []byte{1},
		SenderID:              []byte{0},
		RecipientID:           []byte{1},
		SenderSequenceStore: &testSenderSequenceStore{
			next: maxPartialIV,
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	piv, err := exhausted.NextPartialIV()
	if err != nil || !bytes.Equal(piv, mustHex(t, "ffffffffff")) {
		t.Fatalf("last stored Partial IV = %x, error = %v", piv, err)
	}
	if _, err := exhausted.NextPartialIV(); !errors.Is(err, ErrSenderSequenceExhausted) {
		t.Fatalf("exhausted store error = %v", err)
	}
}

func TestContextRejectsConflictingSequenceConfiguration(t *testing.T) {
	_, err := NewContext(ContextConfig{
		AcceptReplayStateLoss: true,
		MasterSecret:          []byte{1},
		SenderSequenceNumber:  1,
		SenderSequenceStore:   &testSenderSequenceStore{},
	})
	if !errors.Is(err, ErrInvalidContext) {
		t.Fatalf("conflicting sequence configuration error = %v", err)
	}
}

type testSenderSequenceStore struct {
	mu   sync.Mutex
	next uint64
	err  error
}

func (s *testSenderSequenceStore) Reserve() (uint64, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.err != nil {
		return 0, s.err
	}
	value := s.next
	s.next++
	return value, nil
}
