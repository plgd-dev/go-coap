// Package oscore contains transport-independent RFC 8613 security-context and
// message-protection support.
package oscore

import (
	"bytes"
	"crypto"
	"crypto/aes"
	"crypto/cipher"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	_ "crypto/sha512" // registers SHA-384 and SHA-512 for crypto.Hash
	"errors"
	"fmt"
	"io"
	"math"
	"sync"
	"sync/atomic"
	"time"

	"github.com/pion/dtls/v4/pkg/crypto/ccm"
	"golang.org/x/crypto/chacha20poly1305"
	"golang.org/x/crypto/hkdf"
)

const (
	maxPartialIV = uint64(1<<40 - 1)
	// maxIdentifierSize is the largest sender ID any supported algorithm
	// allows: the 13-byte AES-CCM-16 nonce minus 6. The option codec and
	// exchange validation use it as an upper bound; NewContext and nonce
	// construction enforce the smaller limit of the context's algorithm.
	maxIdentifierSize             = 7
	replayRecoveryChallengeLimit  = 8
	replayRecoveryChallengeWindow = time.Second
	replayRecoveryPeerLimit       = 1024
)

// AEADAlgorithm identifies a COSE AEAD algorithm supported by OSCORE.
type AEADAlgorithm uint64

const (
	// AEADAlgorithmA128GCM is AES-GCM with a 128-bit key.
	AEADAlgorithmA128GCM AEADAlgorithm = 1
	// AEADAlgorithmA192GCM is AES-GCM with a 192-bit key.
	AEADAlgorithmA192GCM AEADAlgorithm = 2
	// AEADAlgorithmA256GCM is AES-GCM with a 256-bit key.
	AEADAlgorithmA256GCM AEADAlgorithm = 3
	// AEADAlgorithmAESCCM16_64_128 is AES-CCM with a 13-byte nonce, 64-bit tag
	// and 128-bit key.
	AEADAlgorithmAESCCM16_64_128 AEADAlgorithm = 10
	// AEADAlgorithmAESCCM16_64_256 is AES-CCM with a 13-byte nonce, 64-bit tag
	// and 256-bit key.
	AEADAlgorithmAESCCM16_64_256 AEADAlgorithm = 11
	// AEADAlgorithmAESCCM64_64_128 is AES-CCM with a 7-byte nonce, 64-bit tag
	// and 128-bit key. Sender and recipient IDs are at most 1 byte.
	AEADAlgorithmAESCCM64_64_128 AEADAlgorithm = 12
	// AEADAlgorithmAESCCM64_64_256 is AES-CCM with a 7-byte nonce, 64-bit tag
	// and 256-bit key. Sender and recipient IDs are at most 1 byte.
	AEADAlgorithmAESCCM64_64_256 AEADAlgorithm = 13
	// AEADAlgorithmChaCha20Poly1305 is ChaCha20-Poly1305 with a 256-bit key.
	AEADAlgorithmChaCha20Poly1305 AEADAlgorithm = 24
	// AEADAlgorithmAESCCM16_128_128 is AES-CCM with a 13-byte nonce, 128-bit
	// tag and 128-bit key.
	AEADAlgorithmAESCCM16_128_128 AEADAlgorithm = 30
	// AEADAlgorithmAESCCM16_128_256 is AES-CCM with a 13-byte nonce, 128-bit
	// tag and 256-bit key.
	AEADAlgorithmAESCCM16_128_256 AEADAlgorithm = 31
	// AEADAlgorithmAESCCM64_128_128 is AES-CCM with a 7-byte nonce, 128-bit tag
	// and 128-bit key. Sender and recipient IDs are at most 1 byte.
	AEADAlgorithmAESCCM64_128_128 AEADAlgorithm = 32
	// AEADAlgorithmAESCCM64_128_256 is AES-CCM with a 7-byte nonce, 128-bit tag
	// and 256-bit key. Sender and recipient IDs are at most 1 byte.
	AEADAlgorithmAESCCM64_128_256 AEADAlgorithm = 33
)

var (
	ErrInvalidContext          = errors.New("invalid OSCORE security context")
	ErrUnsupportedAlgorithm    = errors.New("unsupported OSCORE AEAD algorithm")
	ErrUnsupportedHKDFHash     = errors.New("unsupported OSCORE HKDF hash")
	ErrSenderSequenceExhausted = errors.New("OSCORE sender sequence number exhausted")
	ErrReplay                  = errors.New("OSCORE replay detected")
	ErrInvalidPartialIV        = errors.New("invalid OSCORE Partial IV")
	ErrPlaintextTooLarge       = errors.New("OSCORE plaintext exceeds AEAD limit")
)

// ContextConfig contains pre-established RFC 8613 security-context parameters.
// Set SenderSequenceNumber to the next sequence number to use, or provide a
// SenderSequenceStore for durable reservations across process restarts. Without
// a store, explicitly set UnsafeVolatileSenderSequence to accept in-memory
// sequence state. Restarting with the same sender key can then reuse Partial
// IVs and AEAD nonces; see RFC 8613 Appendix B.2. Never reset the sequence
// number for an existing sender key. Configure ReplayWindowStore for durable
// inbound replay state, set RequireEchoRecovery after a receiver restart, or
// explicitly set AcceptReplayStateLoss to allow an unprotected volatile replay
// window.
type ContextConfig struct {
	// Algorithm is a COSE AEAD algorithm. Zero selects AES-CCM-16-64-128.
	Algorithm AEADAlgorithm
	// HKDFHash is the hash used by HKDF to derive the keys and Common IV:
	// crypto.SHA256, crypto.SHA384 or crypto.SHA512. Zero selects SHA-256,
	// the RFC 8613 default. Other values are rejected; SHAKE256, which EDHOC
	// cipher suite 25 uses, is not supported.
	HKDFHash crypto.Hash
	// MasterSecret is high-entropy secret material provisioned securely to
	// both peers, not a human password. NewContext derives its keys immediately
	// and does not retain this slice.
	MasterSecret         []byte
	MasterSalt           []byte
	IDContext            []byte
	SenderID             []byte
	RecipientID          []byte
	SenderSequenceNumber uint64
	SenderSequenceStore  SenderSequenceReserver
	ReplayWindowSize     uint8
	ReplayWindowStore    ReplayWindowStore
	// QBlock2ObserveWindowSize bounds authenticated PIVs retained for
	// out-of-order Q-Block2 Observe fragments. Zero selects a window sized for
	// the default Q-Block retry configuration and maximum tracked body. A
	// Q-Block2 Observe registration that this context is to protect fails
	// with ErrInvalidContext when the window is too small for the Q-Block
	// configuration. That is checked for each message sent: see
	// OutgoingContextSelector for a registration whose body is split.
	QBlock2ObserveWindowSize uint64
	// UnsafeVolatileSenderSequence explicitly accepts in-memory sender sequence
	// state when SenderSequenceStore is not configured. Restarting with the
	// same sender key can reuse Partial IVs and AEAD nonces; see RFC 8613
	// Appendix B.2. Use only when this risk is acceptable.
	UnsafeVolatileSenderSequence bool
	// AcceptReplayStateLoss explicitly accepts that replay protection resets
	// after a restart when no ReplayWindowStore is configured: a request that
	// was answered before the restart may be accepted again. The nonce of the
	// request must then not protect the second response too, so set
	// SenderSequenceStore or FreshResponsePartialIV with it. Without either,
	// the nonce of such a request is reused.
	AcceptReplayStateLoss bool
	// FreshResponsePartialIV protects every response with a sender Partial IV
	// of its own instead of the nonce of its request (RFC 8613 Section 8.3),
	// so that a request accepted again after a restart does not lead to nonce
	// reuse. It costs one sender sequence number per response. It is always on
	// with a SenderSequenceStore when neither ReplayWindowStore nor
	// RequireEchoRecovery is set. Without a store, set it only when
	// SenderSequenceNumber is restored to a value above every number used
	// before, or to zero when none was: a sequence that starts over, or too
	// low, reuses the nonces of other responses. The application cannot count
	// the numbers itself, as the library also protects messages the
	// application does not see, such as the blocks of a response. Once the
	// Context is no longer used, NextPartialIV tells the last one: restore
	// that value plus one. After a crash it is not known, so use a
	// SenderSequenceStore if that may happen.
	FreshResponsePartialIV bool
	// RequireEchoRecovery challenges requests with a fresh, context-specific
	// Echo option after a receiver restart. The authenticated request carrying
	// the challenge seeds the replay window before application dispatch. Use
	// it when replay state was not persisted; it cannot be combined with
	// ReplayWindowStore.
	RequireEchoRecovery bool
	// EDHOCMessage3, if set, is the EDHOC message_3 that this endpoint, as
	// the EDHOC Initiator, has not sent yet for the session the context comes
	// from. The first request protected with the context, unless it is a
	// later Block1 block (NUM > 0), is then an EDHOC + OSCORE request (RFC
	// 9668, Section 3.2.1): it carries the EDHOC option, and message_3 before
	// the OSCORE ciphertext in its payload, which makes it larger than the
	// transport sized it for. Later requests are protected as usual. While
	// message_3 is pending, a Q-Block1 request is rejected with
	// ErrEDHOCMessage3QBlock1, and a request whose combined payload would
	// exceed MaxUnfragmentedSize with ErrEDHOCCombinedPayloadTooLarge (RFC
	// 9668, Section 3.2.2, Step 3.1); neither takes message_3. Until the
	// request that carried message_3 is answered, not sent, or abandoned,
	// other requests protected with the context get
	// EDHOCMessage3InFlightError, as they could reach the server before the
	// server has the context (Processor.ProtectRequestWithContextWhenReady
	// waits instead). For a session context, an EDHOC error message or an
	// unprotected 4.xx or 5.xx other than 4.00, 4.01 and 4.02 to the request
	// that carried it removes the context, unless a message the peer protected with the context has verified (see
	// Exchange.UnprotectedResponse).
	EDHOCMessage3 []byte
}

// SenderSequenceReserver returns sender sequence numbers from durably reserved
// space. Implementations shared by multiple Context instances must coordinate
// reservations so that a number is never returned more than once. Values may
// be skipped, including after a restart. A returned number remains consumed
// even if message protection or transmission later fails.
type SenderSequenceReserver interface {
	Reserve() (uint64, error)
}

// SequenceBinder associates a sender sequence store with the OSCORE sender
// context whose Partial IVs it reserves.
type SequenceBinder interface {
	Bind(fingerprint [sha256.Size]byte) error
}

type noCopy struct{}

// Lock and Unlock are no-ops recognized by go vet's copylocks analyzer.
func (*noCopy) Lock() {
	// The marker prevents accidental copies; it is not a runtime mutex.
}

func (*noCopy) Unlock() {
	// The marker prevents accidental copies; it is not a runtime mutex.
}

type senderSequenceState struct {
	mu        sync.Mutex
	next      uint64
	store     SenderSequenceReserver
	exhausted bool
}

// Context holds the derived keys and mutable sender and recipient state for one
// pair of OSCORE endpoints. A Context must not be copied after first use.
type Context struct {
	noCopy                   noCopy
	commonIV                 []byte
	senderContextFingerprint [sha256.Size]byte
	senderSequence           *senderSequenceState
	senderID                 []byte
	recipientID              []byte
	idContext                []byte
	idContextSet             bool
	algorithm                AEADAlgorithm
	maxIDSize                int
	senderAEAD               contextAEAD
	recipientAEAD            contextAEAD
	replay                   *ReplayWindow
	// freshResponseNonce reports that the nonce of a request must not protect
	// its response (see needsFreshResponseNonce).
	freshResponseNonce       bool
	replayRecoveryMu         sync.Mutex
	replayRecoveryEcho       []byte
	replayRecoveryPending    bool
	replayRecoveryWindow     time.Time
	replayRecoveryCount      int
	replayRecoveryPeers      map[string]*replayRecoveryPeerState
	qBlock2ObserveWindowSize uint64
	replayRecoveryNow        func() time.Time
	// edhocMessage3 is ContextConfig.EDHOCMessage3 until a request takes it.
	edhocMessage3 atomic.Pointer[[]byte]
	// edhocMessage3Mu guards taking message_3 and edhocMessage3Done.
	edhocMessage3Mu sync.Mutex
	// edhocMessage3Done is closed, and edhocMessage3Busy cleared, once the
	// request that took message_3 is answered, not sent, or abandoned; until
	// then other requests are held back (EDHOCMessage3InFlightError).
	edhocMessage3Done chan struct{}
	edhocMessage3Busy atomic.Pointer[<-chan struct{}]
	// edhocMessage3Stops unregisters the callbacks of AbandonWhenDone for
	// the request that took message_3, once the wait for it ends.
	edhocMessage3Stops []func() bool
	// sessionProcessor is the processor that AddSessionContext added the
	// context to, which Exchange.UnprotectedResponse removes it from.
	sessionProcessor *Processor
	// peerState is peerUnconfirmed until a message protected by the peer with
	// the context verifies (peerConfirmed), or until an unprotected error to
	// the request that carried message_3 ends the context (peerEnded). Only
	// one of the two transitions happens, so a context that the peer has
	// shown it holds is never removed because of an unprotected response.
	peerState atomic.Int32
}

const (
	peerUnconfirmed int32 = iota
	peerConfirmed
	peerEnded
)

// confirmPeer records that a message the peer protected with c verified.
func (c *Context) confirmPeer() {
	c.peerState.CompareAndSwap(peerUnconfirmed, peerConfirmed)
	// The server has the context, so a request held back for message_3 can
	// go.
	c.endEDHOCMessage3Wait(nil)
}

// ValidateQBlock2ObserveWindow verifies that this context can track every
// fragment in the configured Q-Block2 body and retry budget.
func (c *Context) ValidateQBlock2ObserveWindow(required uint64) error {
	if c == nil || c.qBlock2ObserveWindowSize < required {
		var configured uint64
		if c != nil {
			configured = c.qBlock2ObserveWindowSize
		}
		return fmt.Errorf("%w: Q-Block2 Observe replay window %d is smaller than required %d",
			ErrInvalidContext, configured, required)
	}
	return nil
}

type replayRecoveryPeerState struct {
	window time.Time
	count  int
}

// ReplayMessagesRejectedBelowCutoff reports the number of inbound sequences
// rejected below the durable high-water cutoff loaded when this context was
// created. It can be sampled by application metrics after receiver restarts.
func (c *Context) ReplayMessagesRejectedBelowCutoff() uint64 {
	return c.replay.RejectedBelowCutoff()
}

func (c *Context) allowReplayRecoveryChallengeForPeer(peer string) error {
	c.replayRecoveryMu.Lock()
	defer c.replayRecoveryMu.Unlock()
	now := time.Now()
	if c.replayRecoveryNow != nil {
		now = c.replayRecoveryNow()
	}
	if peer != "" {
		return c.allowPeerReplayRecoveryChallenge(peer, now)
	}
	if c.replayRecoveryWindow.IsZero() ||
		now.Sub(c.replayRecoveryWindow) >= replayRecoveryChallengeWindow {
		c.replayRecoveryWindow = now
		c.replayRecoveryCount = 0
	}
	if c.replayRecoveryCount >= replayRecoveryChallengeLimit {
		return ErrReplayRecoveryRateLimited
	}
	c.replayRecoveryCount++
	return nil
}

func (c *Context) allowPeerReplayRecoveryChallenge(peer string, now time.Time) error {
	state := c.replayRecoveryPeers[peer]
	if state == nil {
		state = c.newReplayRecoveryPeerState(peer, now)
	}
	if state.window.IsZero() || now.Sub(state.window) >= replayRecoveryChallengeWindow {
		state.window = now
		state.count = 0
	}
	if state.count >= replayRecoveryChallengeLimit {
		return ErrReplayRecoveryRateLimited
	}
	state.count++
	return nil
}

func (c *Context) newReplayRecoveryPeerState(peer string, now time.Time) *replayRecoveryPeerState {
	if c.replayRecoveryPeers == nil {
		c.replayRecoveryPeers = make(map[string]*replayRecoveryPeerState)
	}
	oldestKey, oldestWindow := "", time.Time{}
	for key, existing := range c.replayRecoveryPeers {
		if now.Sub(existing.window) >= replayRecoveryChallengeWindow {
			delete(c.replayRecoveryPeers, key)
			continue
		}
		if oldestKey == "" || existing.window.Before(oldestWindow) {
			oldestKey, oldestWindow = key, existing.window
		}
	}
	if len(c.replayRecoveryPeers) >= replayRecoveryPeerLimit {
		delete(c.replayRecoveryPeers, oldestKey)
	}
	state := &replayRecoveryPeerState{}
	c.replayRecoveryPeers[peer] = state
	return state
}

// NewContext derives keys for the configured AEAD algorithm and HKDF hash.
// The zero-value Algorithm selects AES-CCM-16-64-128 and the zero-value
// HKDFHash selects SHA-256. Input byte slices are consumed during
// construction; identifier slices retained by the
// Context are copied. Go cannot guarantee complete zeroization of temporary
// secret copies.
func NewContext(cfg ContextConfig) (*Context, error) {
	cfg, err := validateContextConfig(cfg)
	if err != nil {
		return nil, err
	}

	var idContext []byte
	if cfg.IDContext != nil {
		idContext = append([]byte{}, cfg.IDContext...)
	}
	senderID := append([]byte{}, cfg.SenderID...)
	recipientID := append([]byte{}, cfg.RecipientID...)
	algorithm := algorithmParameters(cfg.Algorithm)

	derivation := keyDerivation{hash: cfg.HKDFHash, secret: cfg.MasterSecret, salt: cfg.MasterSalt, idContext: idContext, algorithm: cfg.Algorithm}
	senderKey, err := derivation.derive(senderID, "Key", algorithm.keySize)
	if err != nil {
		return nil, err
	}
	recipientKey, err := derivation.derive(recipientID, "Key", algorithm.keySize)
	if err != nil {
		return nil, err
	}
	commonIV, err := derivation.derive([]byte{}, "IV", algorithm.nonceSize)
	if err != nil {
		return nil, err
	}
	senderContextFingerprint := senderSequenceFingerprint(senderKey, commonIV)
	if binder, ok := cfg.SenderSequenceStore.(SequenceBinder); ok {
		if bindErr := binder.Bind(senderContextFingerprint); bindErr != nil {
			return nil, fmt.Errorf("bind OSCORE sender sequence store: %w", bindErr)
		}
	}

	senderAEAD, err := newContextAEAD(senderKey, algorithm, "sender")
	if err != nil {
		return nil, err
	}
	recipientAEAD, err := newContextAEAD(recipientKey, algorithm, "recipient")
	if err != nil {
		return nil, err
	}

	replay, err := loadReplayWindow(cfg)
	if err != nil {
		return nil, err
	}
	var replayRecoveryEcho []byte
	if cfg.RequireEchoRecovery {
		replayRecoveryEcho = make([]byte, 16)
		if _, err := rand.Read(replayRecoveryEcho); err != nil {
			return nil, fmt.Errorf("generate OSCORE replay recovery Echo: %w", err)
		}
	}
	context := &Context{
		commonIV:                 commonIV,
		senderContextFingerprint: senderContextFingerprint,
		senderSequence: &senderSequenceState{
			next:  cfg.SenderSequenceNumber,
			store: cfg.SenderSequenceStore,
		},
		senderID:                 senderID,
		recipientID:              recipientID,
		idContext:                idContext,
		idContextSet:             cfg.IDContext != nil,
		algorithm:                cfg.Algorithm,
		maxIDSize:                algorithm.nonceSize - 6,
		senderAEAD:               senderAEAD,
		recipientAEAD:            recipientAEAD,
		replay:                   replay,
		freshResponseNonce:       needsFreshResponseNonce(cfg),
		replayRecoveryEcho:       replayRecoveryEcho,
		replayRecoveryPending:    cfg.RequireEchoRecovery,
		qBlock2ObserveWindowSize: cfg.QBlock2ObserveWindowSize,
	}
	if len(cfg.EDHOCMessage3) > 0 {
		message3 := append([]byte(nil), cfg.EDHOCMessage3...)
		context.edhocMessage3.Store(&message3)
	}
	return context, nil
}

func senderSequenceFingerprint(senderKey, commonIV []byte) [sha256.Size]byte {
	const label = "go-coap/oscore/sender-sequence-store/v1\x00"
	input := make([]byte, 0, len(label)+len(commonIV))
	input = append(input, label...)
	input = append(input, commonIV...)
	mac := hmac.New(sha256.New, senderKey)
	_, _ = mac.Write(input)
	var fingerprint [sha256.Size]byte
	copy(fingerprint[:], mac.Sum(nil))
	return fingerprint
}

func validateContextConfig(cfg ContextConfig) (ContextConfig, error) {
	if err := validateContextAlgorithms(&cfg); err != nil {
		return cfg, err
	}
	if len(cfg.MasterSecret) == 0 {
		return cfg, fmt.Errorf("%w: master secret is empty", ErrInvalidContext)
	}
	if maxIDSize := algorithmParameters(cfg.Algorithm).nonceSize - 6; len(cfg.SenderID) > maxIDSize || len(cfg.RecipientID) > maxIDSize {
		return cfg, fmt.Errorf("%w: sender and recipient IDs must be at most %d bytes for COSE algorithm %d",
			ErrInvalidContext, maxIDSize, cfg.Algorithm)
	}
	if bytes.Equal(cfg.SenderID, cfg.RecipientID) {
		return cfg, fmt.Errorf("%w: sender and recipient IDs must differ", ErrInvalidContext)
	}
	maxIdentifierLength := max(len(cfg.SenderID), len(cfg.RecipientID))
	maxIDContextSize := maxOSCOREOptionLength - 1 - 5 - 1 - maxIdentifierLength
	if len(cfg.IDContext) > maxIDContextSize {
		return cfg, fmt.Errorf("%w: ID Context exceeds %d bytes for the request OSCORE option", ErrInvalidContext, maxIDContextSize)
	}
	if cfg.SenderSequenceNumber > maxPartialIV {
		return cfg, fmt.Errorf("%w: initial sender sequence number exceeds 40 bits", ErrInvalidContext)
	}
	if cfg.SenderSequenceStore != nil && cfg.SenderSequenceNumber != 0 {
		return cfg, fmt.Errorf("%w: configure either a persistent sender sequence store or an initial sender sequence number", ErrInvalidContext)
	}
	if cfg.ReplayWindowSize == 0 {
		cfg.ReplayWindowSize = 32
	}
	if cfg.ReplayWindowSize > 64 {
		return cfg, fmt.Errorf("%w: replay window exceeds 64 entries", ErrInvalidReplayWindow)
	}
	if err := validateContextPersistencePolicy(cfg); err != nil {
		return cfg, err
	}
	if err := validateQBlock2ObserveWindowSize(&cfg); err != nil {
		return cfg, err
	}
	return cfg, nil
}

func validateContextAlgorithms(cfg *ContextConfig) error {
	if cfg.Algorithm == 0 {
		cfg.Algorithm = AEADAlgorithmAESCCM16_64_128
	}
	if algorithmParameters(cfg.Algorithm).keySize == 0 {
		return fmt.Errorf("%w: COSE algorithm %d", ErrUnsupportedAlgorithm, cfg.Algorithm)
	}
	if cfg.HKDFHash == 0 {
		cfg.HKDFHash = crypto.SHA256
	}
	if cfg.HKDFHash != crypto.SHA256 && cfg.HKDFHash != crypto.SHA384 && cfg.HKDFHash != crypto.SHA512 {
		return fmt.Errorf("%w: %v", ErrUnsupportedHKDFHash, cfg.HKDFHash)
	}
	return nil
}

// needsFreshResponseNonce reports whether each response needs a sender Partial
// IV of its own instead of the nonce of its request: a restart loses the replay
// window, so the same request may be answered again. Without a
// SenderSequenceStore only the application knows whether the sender sequence
// goes on after a restart. If it does not, own Partial IVs would repeat for
// every response, not only for a request that is received again.
func needsFreshResponseNonce(cfg ContextConfig) bool {
	return cfg.FreshResponsePartialIV ||
		cfg.SenderSequenceStore != nil && cfg.ReplayWindowStore == nil && !cfg.RequireEchoRecovery
}

func validateQBlock2ObserveWindowSize(cfg *ContextConfig) error {
	if cfg.QBlock2ObserveWindowSize == 0 {
		cfg.QBlock2ObserveWindowSize = defaultQBlock2ObserveWindowSize
	}
	if cfg.QBlock2ObserveWindowSize > maxQBlock2ObserveWindowSize {
		return fmt.Errorf("%w: Q-Block2 Observe replay window exceeds %d entries",
			ErrInvalidContext, maxQBlock2ObserveWindowSize)
	}
	return nil
}

func validateContextPersistencePolicy(cfg ContextConfig) error {
	if cfg.RequireEchoRecovery && cfg.ReplayWindowStore != nil {
		return fmt.Errorf("%w: RequireEchoRecovery cannot be combined with ReplayWindowStore", ErrInvalidContext)
	}
	if cfg.ReplayWindowStore == nil && !cfg.AcceptReplayStateLoss && !cfg.RequireEchoRecovery {
		return fmt.Errorf("%w: configure a ReplayWindowStore, explicitly accept replay-state loss with AcceptReplayStateLoss, or require Echo recovery with RequireEchoRecovery", ErrInvalidContext)
	}
	if cfg.SenderSequenceStore == nil && !cfg.UnsafeVolatileSenderSequence {
		return fmt.Errorf("%w: configure a SenderSequenceStore or explicitly accept volatile sender sequence state with UnsafeVolatileSenderSequence", ErrInvalidContext)
	}
	return nil
}

type aeadKind uint8

const (
	aeadKindCCM aeadKind = iota + 1
	aeadKindGCM
	aeadKindChaCha20Poly1305
)

type aeadParameters struct {
	kind      aeadKind
	keySize   int
	tagSize   int
	nonceSize int
}

func algorithmParameters(algorithm AEADAlgorithm) aeadParameters {
	switch algorithm {
	case AEADAlgorithmA128GCM:
		return aeadParameters{kind: aeadKindGCM, keySize: 16, tagSize: 16, nonceSize: 12}
	case AEADAlgorithmA192GCM:
		return aeadParameters{kind: aeadKindGCM, keySize: 24, tagSize: 16, nonceSize: 12}
	case AEADAlgorithmA256GCM:
		return aeadParameters{kind: aeadKindGCM, keySize: 32, tagSize: 16, nonceSize: 12}
	case AEADAlgorithmAESCCM16_64_128:
		return aeadParameters{kind: aeadKindCCM, keySize: 16, tagSize: 8, nonceSize: 13}
	case AEADAlgorithmAESCCM16_64_256:
		return aeadParameters{kind: aeadKindCCM, keySize: 32, tagSize: 8, nonceSize: 13}
	case AEADAlgorithmAESCCM64_64_128:
		return aeadParameters{kind: aeadKindCCM, keySize: 16, tagSize: 8, nonceSize: 7}
	case AEADAlgorithmAESCCM64_64_256:
		return aeadParameters{kind: aeadKindCCM, keySize: 32, tagSize: 8, nonceSize: 7}
	case AEADAlgorithmChaCha20Poly1305:
		return aeadParameters{kind: aeadKindChaCha20Poly1305, keySize: 32, tagSize: 16, nonceSize: 12}
	case AEADAlgorithmAESCCM16_128_128:
		return aeadParameters{kind: aeadKindCCM, keySize: 16, tagSize: 16, nonceSize: 13}
	case AEADAlgorithmAESCCM16_128_256:
		return aeadParameters{kind: aeadKindCCM, keySize: 32, tagSize: 16, nonceSize: 13}
	case AEADAlgorithmAESCCM64_128_128:
		return aeadParameters{kind: aeadKindCCM, keySize: 16, tagSize: 16, nonceSize: 7}
	case AEADAlgorithmAESCCM64_128_256:
		return aeadParameters{kind: aeadKindCCM, keySize: 32, tagSize: 16, nonceSize: 7}
	default:
		return aeadParameters{}
	}
}

// contextAEAD is an AEAD that also reports its largest accepted plaintext.
type contextAEAD interface {
	cipher.AEAD
	MaxLength() int
}

// boundedAEAD adds a fixed plaintext limit to an AEAD that has none of its
// own in its interface.
type boundedAEAD struct {
	cipher.AEAD
	maxLength int
}

func (a boundedAEAD) MaxLength() int {
	return a.maxLength
}

// Open rejects ciphertext over the limit for GCM and ChaCha20-Poly1305;
// x/crypto's ChaCha20-Poly1305 would otherwise panic on it.
func (a boundedAEAD) Open(dst, nonce, ciphertext, additionalData []byte) ([]byte, error) {
	if len(ciphertext)-a.Overhead() > a.maxLength {
		return nil, errBoundedAEADOpen
	}
	return a.AEAD.Open(dst, nonce, ciphertext, additionalData)
}

var errBoundedAEADOpen = errors.New("OSCORE ciphertext exceeds AEAD limit")

const (
	// gcmMaxLength is the NIST SP 800-38D plaintext limit, 2^39-256 bits.
	gcmMaxLength = uint64(1<<36 - 32)
	// chaCha20Poly1305MaxLength is the RFC 8439 plaintext limit.
	chaCha20Poly1305MaxLength = uint64(1<<38 - 64)
)

func clampMaxLength(limit uint64) int {
	if limit > uint64(math.MaxInt) {
		return math.MaxInt
	}
	return int(limit)
}

func newContextAEAD(key []byte, algorithm aeadParameters, endpoint string) (contextAEAD, error) {
	if algorithm.kind == aeadKindChaCha20Poly1305 {
		aead, err := chacha20poly1305.New(key)
		if err != nil {
			return nil, fmt.Errorf("create OSCORE %s AEAD: %w", endpoint, err)
		}
		return boundedAEAD{AEAD: aead, maxLength: clampMaxLength(chaCha20Poly1305MaxLength)}, nil
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, fmt.Errorf("create OSCORE %s cipher: %w", endpoint, err)
	}
	if algorithm.kind == aeadKindGCM {
		aead, gcmErr := cipher.NewGCM(block)
		if gcmErr != nil {
			return nil, fmt.Errorf("create OSCORE %s AEAD: %w", endpoint, gcmErr)
		}
		return boundedAEAD{AEAD: aead, maxLength: clampMaxLength(gcmMaxLength)}, nil
	}
	aead, err := ccm.NewCCM(block, algorithm.tagSize, algorithm.nonceSize)
	if err != nil {
		return nil, fmt.Errorf("create OSCORE %s AEAD: %w", endpoint, err)
	}
	return aead, nil
}

func loadReplayWindow(cfg ContextConfig) (*ReplayWindow, error) {
	replayState := ReplayWindowState{}
	highWaterSet := false
	var err error
	if cfg.ReplayWindowStore != nil {
		replayState, highWaterSet, err = loadReplayState(cfg.ReplayWindowStore, cfg.ReplayWindowSize)
		if err != nil {
			return nil, fmt.Errorf("load OSCORE replay state: %w", err)
		}
	}
	replay, err := newReplayWindow(cfg.ReplayWindowSize, replayState, cfg.ReplayWindowStore, highWaterSet)
	if err != nil {
		return nil, err
	}
	return replay, nil
}

// SenderID returns a copy of the sender identifier.
func (c *Context) SenderID() []byte {
	return append([]byte(nil), c.senderID...)
}

// RecipientID returns a copy of the recipient identifier.
func (c *Context) RecipientID() []byte {
	return append([]byte(nil), c.recipientID...)
}

// IDContext returns a copy of the ID Context and whether one was configured.
// The boolean distinguishes an absent ID Context from a present empty one.
func (c *Context) IDContext() ([]byte, bool) {
	if !c.idContextSet {
		return nil, false
	}
	return append([]byte{}, c.idContext...), true
}

// keyDerivation holds the inputs of the OSCORE key derivation (RFC 8613,
// Section 3.2.1) that are common to a security context.
type keyDerivation struct {
	hash      crypto.Hash
	secret    []byte
	salt      []byte
	idContext []byte
	algorithm AEADAlgorithm
}

// derive returns the length bytes derived for id and label ("Key" or "IV").
func (d keyDerivation) derive(id []byte, label string, length int) ([]byte, error) {
	info := make([]byte, 0, 32+len(id)+len(d.idContext))
	info = appendCBORHead(info, 4, 5)
	info = appendCBORBytes(info, id)
	if d.idContext == nil {
		info = append(info, 0xf6)
	} else {
		info = appendCBORBytes(info, d.idContext)
	}
	info = appendCBORHead(info, 0, uint64(d.algorithm))
	info = appendCBORHead(info, 3, uint64(len(label)))
	info = append(info, label...)
	info = appendCBORHead(info, 0, uint64(uint(length)))

	key := make([]byte, length)
	if _, err := io.ReadFull(hkdf.New(d.hash.New, d.secret, d.salt, info), key); err != nil {
		return nil, fmt.Errorf("derive OSCORE %s: %w", label, err)
	}
	return key, nil
}

// Algorithm returns the COSE AEAD algorithm configured for this context.
func (c *Context) Algorithm() AEADAlgorithm {
	return c.algorithm
}

// TagSize returns the authentication tag size, in bytes, for the context's
// configured AEAD algorithm.
func (c *Context) TagSize() int {
	return algorithmParameters(c.algorithm).tagSize
}

func appendCBORHead(dst []byte, majorType uint8, value uint64) []byte {
	prefix := majorType << 5
	switch {
	case value < 24:
		return append(dst, prefix|byte(value))
	case value <= 0xff:
		return append(dst, prefix|24, byte(value))
	case value <= 0xffff:
		return append(dst, prefix|25, byte(value>>8), byte(value&0xff))
	case value <= 0xffffffff:
		return append(dst, prefix|26, byte((value>>24)&0xff), byte((value>>16)&0xff), byte((value>>8)&0xff), byte(value&0xff))
	default:
		return append(dst, prefix|27,
			byte((value>>56)&0xff), byte((value>>48)&0xff), byte((value>>40)&0xff), byte((value>>32)&0xff),
			byte((value>>24)&0xff), byte((value>>16)&0xff), byte((value>>8)&0xff), byte(value&0xff))
	}
}

func appendCBORBytes(dst, value []byte) []byte {
	dst = appendCBORHead(dst, 2, uint64(len(value)))
	return append(dst, value...)
}

// NextPartialIV reserves the next sender sequence number and returns its
// minimal OSCORE Partial IV encoding. A reserved value remains consumed even if
// the caller later fails to send a message.
func (c *Context) NextPartialIV() ([]byte, error) {
	state := c.senderSequence
	state.mu.Lock()
	defer state.mu.Unlock()
	if state.exhausted {
		return nil, ErrSenderSequenceExhausted
	}
	if state.store != nil {
		seq, err := state.store.Reserve()
		if err != nil {
			return nil, fmt.Errorf("reserve persistent OSCORE sender sequence number: %w", err)
		}
		if seq > maxPartialIV {
			state.exhausted = true
			return nil, ErrSenderSequenceExhausted
		}
		if seq == maxPartialIV {
			state.exhausted = true
		}
		return encodePartialIV(seq), nil
	}
	seq := state.next
	if seq == maxPartialIV {
		state.exhausted = true
	} else {
		state.next++
	}
	return encodePartialIV(seq), nil
}

func encodePartialIV(value uint64) []byte {
	var encoded [5]byte
	for i := len(encoded) - 1; i >= 0; i-- {
		encoded[i] = byte(value)
		value >>= 8
	}
	first := 0
	for first < len(encoded)-1 && encoded[first] == 0 {
		first++
	}
	return append([]byte(nil), encoded[first:]...)
}

func decodePartialIV(partialIV []byte) (uint64, error) {
	if len(partialIV) == 0 || len(partialIV) > 5 || (len(partialIV) > 1 && partialIV[0] == 0) {
		return 0, ErrInvalidPartialIV
	}
	var value uint64
	for _, b := range partialIV {
		value = value<<8 | uint64(b)
	}
	return value, nil
}

func (c *Context) nonce(partialIV, senderID []byte) ([]byte, error) {
	if _, err := decodePartialIV(partialIV); err != nil {
		return nil, err
	}
	if len(senderID) > c.maxIDSize {
		return nil, fmt.Errorf("%w: sender ID exceeds %d bytes", ErrInvalidContext, c.maxIDSize)
	}
	nonceSize := len(c.commonIV)
	nonceInput := make([]byte, nonceSize)
	nonceInput[0] = byte(len(senderID) & 0xff)
	copy(nonceInput[1+c.maxIDSize-len(senderID):1+c.maxIDSize], senderID)
	copy(nonceInput[nonceSize-len(partialIV):], partialIV)
	for i := range nonceInput {
		nonceInput[i] ^= c.commonIV[i]
	}
	return nonceInput, nil
}

// AADBuilder builds the RFC 8613 COSE_Encrypt0 Enc_structure using the fresh
// Partial IV that Seal is about to use.
type AADBuilder func(partialIV []byte) ([]byte, error)

// Seal protects the serialized inner message with the sender context. The
// method reserves a fresh sequence number before building the AAD or encrypting.
// This low-level primitive does not enforce CoAP Exchange lifecycle; callers
// must preserve Partial IV uniqueness and use high-level message methods for
// exchange-bound messages.
func (c *Context) Seal(plaintext []byte, buildAAD AADBuilder) (partialIV, ciphertext []byte, err error) {
	return c.sealWithNonceID(plaintext, buildAAD, c.senderID)
}

func (c *Context) sealWithNonceID(plaintext []byte, buildAAD AADBuilder, nonceID []byte) (partialIV, ciphertext []byte, err error) {
	if buildAAD == nil {
		return nil, nil, fmt.Errorf("%w: missing AAD builder", ErrInvalidContext)
	}
	if len(plaintext) > c.senderAEAD.MaxLength() {
		return nil, nil, ErrPlaintextTooLarge
	}
	partialIV, err = c.NextPartialIV()
	if err != nil {
		return nil, nil, err
	}
	aad, err := buildAAD(append([]byte(nil), partialIV...))
	if err != nil {
		return nil, nil, err
	}
	nonce, err := c.nonce(partialIV, nonceID)
	if err != nil {
		return nil, nil, err
	}
	return partialIV, c.senderAEAD.Seal(nil, nonce, plaintext, aad), nil
}

// SealResponse protects a response with its own Partial IV, using the
// response sender ID for nonce construction. This low-level primitive does not
// track Exchange lifecycle or response ordering.
func (c *Context) SealResponse(plaintext []byte, buildAAD AADBuilder) (partialIV, ciphertext []byte, err error) {
	return c.sealWithNonceID(plaintext, buildAAD, c.senderID)
}

// SealResponseWithRequestNonce protects a non-notification response using the
// request Partial IV and request sender ID. No new sender sequence number is
// consumed and the response OSCORE option can be empty. This low-level
// primitive does not track Exchange lifecycle; repeated use with the same
// request Partial IV can reuse an AEAD nonce. Prefer ProtectResponse.
func (c *Context) SealResponseWithRequestNonce(plaintext, requestPartialIV []byte, buildAAD AADBuilder) ([]byte, error) {
	if buildAAD == nil {
		return nil, fmt.Errorf("%w: missing AAD builder", ErrInvalidContext)
	}
	if len(plaintext) > c.senderAEAD.MaxLength() {
		return nil, ErrPlaintextTooLarge
	}
	if _, err := decodePartialIV(requestPartialIV); err != nil {
		return nil, err
	}
	aad, err := buildAAD(append([]byte(nil), requestPartialIV...))
	if err != nil {
		return nil, err
	}
	nonce, err := c.nonce(requestPartialIV, c.recipientID)
	if err != nil {
		return nil, err
	}
	return c.senderAEAD.Seal(nil, nonce, plaintext, aad), nil
}

// Open authenticates and decrypts a serialized inner message. The recipient
// replay window is updated only after authentication succeeds. It does not
// bind the plaintext to a CoAP request or response Exchange.
func (c *Context) Open(partialIV, ciphertext, aad []byte) ([]byte, error) {
	return c.openWithNonceID(partialIV, ciphertext, aad, c.recipientID)
}

// OpenResponse authenticates a response with its own Partial IV, using the
// response sender ID for nonce construction. It does not update request replay
// state or enforce response replay/order; use UnprotectResponse for
// exchange-scoped response replay protection.
func (c *Context) OpenResponse(partialIV, ciphertext, aad []byte) ([]byte, error) {
	nonce, err := c.nonce(partialIV, c.recipientID)
	if err != nil {
		return nil, err
	}
	return c.recipientAEAD.Open(nil, nonce, ciphertext, aad)
}

// OpenResponseForExchange opens a response that is bound to an original
// request. Responses without a Partial IV use the request nonce and do not
// advance the recipient replay window. This primitive does not track exchange
// completion, enforce response replay/order, or authenticate the Exchange
// lifecycle; use UnprotectResponse with the Exchange returned by ProtectRequest
// or UnprotectRequest.
func (c *Context) OpenResponseForExchange(responsePartialIV, requestPartialIV, ciphertext, aad []byte) ([]byte, error) {
	if len(responsePartialIV) > 0 {
		nonce, err := c.nonce(responsePartialIV, c.recipientID)
		if err != nil {
			return nil, err
		}
		return c.recipientAEAD.Open(nil, nonce, ciphertext, aad)
	}
	if _, err := decodePartialIV(requestPartialIV); err != nil {
		return nil, err
	}
	nonce, err := c.nonce(requestPartialIV, c.senderID)
	if err != nil {
		return nil, err
	}
	return c.recipientAEAD.Open(nil, nonce, ciphertext, aad)
}

func (c *Context) openWithNonceID(partialIV, ciphertext, aad, nonceID []byte) ([]byte, error) {
	seq, err := decodePartialIV(partialIV)
	if err != nil {
		return nil, err
	}
	nonce, err := c.nonce(partialIV, nonceID)
	if err != nil {
		return nil, err
	}
	var plaintext []byte
	err = c.replay.Accept(seq, func() error {
		plaintext, err = c.recipientAEAD.Open(nil, nonce, ciphertext, aad)
		return err
	})
	if err != nil {
		return nil, err
	}
	return plaintext, nil
}
