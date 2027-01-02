// Package oscore contains transport-independent RFC 8613 security-context and
// message-protection support.
package oscore

import (
	"bytes"
	"crypto/aes"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"maps"
	"sync"
	"time"

	"github.com/pion/dtls/v4/pkg/crypto/ccm"
	"github.com/plgd-dev/go-coap/v3/message"
	"golang.org/x/crypto/hkdf"
)

const (
	aeadNonceSize                 = 13
	maxPartialIV                  = uint64(1<<40 - 1)
	maxIdentifierSize             = 7
	replayRecoveryChallengeLimit  = 8 // of one peer
	replayRecoveryChallengeWindow = time.Second
	// replayRecoveryContextLimit is the limit of all peers together, without the
	// first challenge of each.
	replayRecoveryContextLimit = 2 * replayRecoveryChallengeLimit
	replayRecoveryPeerLimit    = 1024
)

// AEADAlgorithm identifies a COSE AEAD algorithm supported by OSCORE.
type AEADAlgorithm uint64

const (
	// AEADAlgorithmAESCCM16_64_128 is AES-CCM with a 64-bit tag and 128-bit key.
	AEADAlgorithmAESCCM16_64_128 AEADAlgorithm = 10
	// AEADAlgorithmAESCCM16_64_256 is AES-CCM with a 64-bit tag and 256-bit key.
	AEADAlgorithmAESCCM16_64_256 AEADAlgorithm = 11
	// AEADAlgorithmAESCCM16_128_128 is AES-CCM with a 128-bit tag and 128-bit key.
	AEADAlgorithmAESCCM16_128_128 AEADAlgorithm = 30
	// AEADAlgorithmAESCCM16_128_256 is AES-CCM with a 128-bit tag and 256-bit key.
	AEADAlgorithmAESCCM16_128_256 AEADAlgorithm = 31
)

var (
	ErrInvalidContext          = errors.New("invalid OSCORE security context")
	ErrUnsupportedAlgorithm    = errors.New("unsupported OSCORE AEAD algorithm")
	ErrSenderSequenceExhausted = errors.New("OSCORE sender sequence number exhausted")
	ErrReplay                  = errors.New("OSCORE replay detected")
	ErrInvalidPartialIV        = errors.New("invalid OSCORE Partial IV")
	ErrPlaintextTooLarge       = errors.New("OSCORE plaintext exceeds AES-CCM limit")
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
	// the default Q-Block retry configuration and maximum tracked body.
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
	senderAEAD               ccm.CCM
	recipientAEAD            ccm.CCM
	replay                   *ReplayWindow
	// freshResponseNonce reports that the nonce of a request must not protect
	// its response (see needsFreshResponseNonce).
	freshResponseNonce bool
	// replayRecoveryBuild is held while a challenge is built, so that copies of
	// a request that arrive at the same time share one. It is taken before
	// replayRecoveryMu and the lock of the sender sequence.
	replayRecoveryBuild      sync.Mutex
	replayRecoveryMu         sync.Mutex
	replayRecoveryEcho       []byte
	replayRecoveryPending    bool
	replayRecoverySequence   uint64 // of the request that completed the recovery
	replayRecoveryWindow     time.Time
	replayRecoveryCount      int
	replayRecoveryPeers      map[string]*replayRecoveryPeerState
	replayRecoveryNewest     uint64 // of the requests that needed a challenge
	replayRecoveryChallenges map[uint64]message.Message
	qBlock2ObserveWindowSize uint64
	replayRecoveryNow        func() time.Time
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

// allowReplayRecoveryChallengeForPeer charges a new challenge to the budget of the
// peer and, unless it is the first one of the peer in its window, to that of the
// context. So requests of others, sent again from other addresses, use up few
// sender sequence numbers, but do not keep the legitimate peer from a challenge.
func (c *Context) allowReplayRecoveryChallengeForPeer(peer string) error {
	c.replayRecoveryMu.Lock()
	defer c.replayRecoveryMu.Unlock()
	now := time.Now()
	if c.replayRecoveryNow != nil {
		now = c.replayRecoveryNow()
	}
	if c.replayRecoveryWindow.IsZero() ||
		now.Sub(c.replayRecoveryWindow) >= replayRecoveryChallengeWindow {
		c.replayRecoveryWindow = now
		c.replayRecoveryCount = 0
	}
	state := c.replayRecoveryPeer(peer, now)
	if state != nil && state.count >= replayRecoveryChallengeLimit {
		return ErrReplayRecoveryRateLimited
	}
	if state == nil || state.count > 0 {
		if c.replayRecoveryCount >= replayRecoveryContextLimit {
			return ErrReplayRecoveryRateLimited
		}
		c.replayRecoveryCount++
	}
	if state != nil {
		state.count++
	}
	return nil
}

// repeatedReplayRecoveryChallenge returns the challenge that was built before for
// the request with partialIV, if there is one. Anyone can send copies of a
// request, so they must not use up the budget of the peer or the sender sequence.
// It returns ErrReplay for a request that is too old for the replay window, as no
// challenge is kept for it and each copy would need a new one.
func (c *Context) repeatedReplayRecoveryChallenge(partialIV []byte) (message.Message, bool, error) {
	sequence, err := decodePartialIV(partialIV)
	if err != nil {
		return message.Message{}, false, err
	}
	c.replayRecoveryMu.Lock()
	defer c.replayRecoveryMu.Unlock()
	if !c.replayRecoveryPending {
		return message.Message{}, false, nil
	}
	c.replayRecoveryNewest = max(c.replayRecoveryNewest, sequence)
	tooOld := func(sequence uint64, _ message.Message) bool {
		return c.replayRecoveryNewest-sequence >= uint64(c.replay.size)
	}
	maps.DeleteFunc(c.replayRecoveryChallenges, tooOld)
	if tooOld(sequence, message.Message{}) {
		return message.Message{}, false, ErrReplay
	}
	challenge, ok := c.replayRecoveryChallenges[sequence]
	return cloneReplayRecoveryChallenge(challenge), ok, nil
}

func cloneReplayRecoveryChallenge(challenge message.Message) message.Message {
	challenge.Options = CloneOptions(challenge.Options)
	challenge.Payload = bytes.Clone(challenge.Payload)
	return challenge
}

// recordReplayRecoveryChallenge records the request with partialIV as used, as
// challenge is about to be sent for it: its sender sends it again as a new
// request, so this one must not be accepted anymore. It returns ErrReplay, and
// no challenge may be sent, if a copy of the request may have been accepted
// after another request completed the recovery. The challenge is kept for copies
// of the request until then.
func (c *Context) recordReplayRecoveryChallenge(partialIV []byte, challenge message.Message) error {
	sequence, err := decodePartialIV(partialIV)
	if err != nil {
		return err
	}
	c.replayRecoveryMu.Lock()
	defer c.replayRecoveryMu.Unlock()
	err = c.replay.Accept(sequence, func() error { return nil })
	if errors.Is(err, ErrReplay) && (c.replayRecoveryPending || sequence < c.replayRecoverySequence) {
		// Nothing is accepted before the recovery, and nothing older than the
		// request that completed it is accepted after it.
		err = nil
	}
	if err == nil && c.replayRecoveryPending {
		if c.replayRecoveryChallenges == nil {
			c.replayRecoveryChallenges = make(map[uint64]message.Message)
		}
		c.replayRecoveryChallenges[sequence] = cloneReplayRecoveryChallenge(challenge)
	}
	return err
}

// replayRecoveryPeer returns the challenge count of the peer in its window. It
// returns nil for a new peer when there are too many: to forget another one
// instead would give that one a new budget.
func (c *Context) replayRecoveryPeer(peer string, now time.Time) *replayRecoveryPeerState {
	state := c.replayRecoveryPeers[peer]
	if state != nil && now.Sub(state.window) < replayRecoveryChallengeWindow {
		return state
	}
	maps.DeleteFunc(c.replayRecoveryPeers, func(_ string, existing *replayRecoveryPeerState) bool {
		return now.Sub(existing.window) >= replayRecoveryChallengeWindow
	})
	if len(c.replayRecoveryPeers) >= replayRecoveryPeerLimit {
		return nil
	}
	if c.replayRecoveryPeers == nil {
		c.replayRecoveryPeers = make(map[string]*replayRecoveryPeerState)
	}
	state = &replayRecoveryPeerState{window: now}
	c.replayRecoveryPeers[peer] = state
	return state
}

// NewContext derives keys for the configured AEAD algorithm. The zero-value
// Algorithm selects AES-CCM-16-64-128. Input byte slices are consumed during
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

	senderKey, err := deriveKey(cfg.MasterSecret, cfg.MasterSalt, senderID, idContext, "Key", algorithm.keySize, cfg.Algorithm)
	if err != nil {
		return nil, err
	}
	recipientKey, err := deriveKey(cfg.MasterSecret, cfg.MasterSalt, recipientID, idContext, "Key", algorithm.keySize, cfg.Algorithm)
	if err != nil {
		return nil, err
	}
	commonIV, err := deriveKey(cfg.MasterSecret, cfg.MasterSalt, []byte{}, idContext, "IV", aeadNonceSize, cfg.Algorithm)
	if err != nil {
		return nil, err
	}
	senderContextFingerprint := senderSequenceFingerprint(senderKey, commonIV)
	if binder, ok := cfg.SenderSequenceStore.(SequenceBinder); ok {
		if bindErr := binder.Bind(senderContextFingerprint); bindErr != nil {
			return nil, fmt.Errorf("bind OSCORE sender sequence store: %w", bindErr)
		}
	}

	senderAEAD, err := newContextAEAD(senderKey, algorithm.tagSize, "sender")
	if err != nil {
		return nil, err
	}
	recipientAEAD, err := newContextAEAD(recipientKey, algorithm.tagSize, "recipient")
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
		senderAEAD:               senderAEAD,
		recipientAEAD:            recipientAEAD,
		replay:                   replay,
		freshResponseNonce:       needsFreshResponseNonce(cfg),
		replayRecoveryEcho:       replayRecoveryEcho,
		replayRecoveryPending:    cfg.RequireEchoRecovery,
		qBlock2ObserveWindowSize: cfg.QBlock2ObserveWindowSize,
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
	if cfg.Algorithm == 0 {
		cfg.Algorithm = AEADAlgorithmAESCCM16_64_128
	}
	if algorithmParameters(cfg.Algorithm).keySize == 0 {
		return cfg, fmt.Errorf("%w: COSE algorithm %d", ErrUnsupportedAlgorithm, cfg.Algorithm)
	}
	if len(cfg.MasterSecret) == 0 {
		return cfg, fmt.Errorf("%w: master secret is empty", ErrInvalidContext)
	}
	if len(cfg.SenderID) > maxIdentifierSize || len(cfg.RecipientID) > maxIdentifierSize {
		return cfg, fmt.Errorf("%w: AES-CCM sender and recipient IDs must be at most %d bytes", ErrInvalidContext, maxIdentifierSize)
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

type aeadParameters struct {
	keySize int
	tagSize int
}

func algorithmParameters(algorithm AEADAlgorithm) aeadParameters {
	switch algorithm {
	case AEADAlgorithmAESCCM16_64_128:
		return aeadParameters{keySize: 16, tagSize: 8}
	case AEADAlgorithmAESCCM16_64_256:
		return aeadParameters{keySize: 32, tagSize: 8}
	case AEADAlgorithmAESCCM16_128_128:
		return aeadParameters{keySize: 16, tagSize: 16}
	case AEADAlgorithmAESCCM16_128_256:
		return aeadParameters{keySize: 32, tagSize: 16}
	default:
		return aeadParameters{}
	}
}

func newContextAEAD(key []byte, tagSize int, endpoint string) (ccm.CCM, error) {
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, fmt.Errorf("create OSCORE %s cipher: %w", endpoint, err)
	}
	aead, err := ccm.NewCCM(block, tagSize, aeadNonceSize)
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

func deriveKey(secret, salt, id, idContext []byte, label string, length int, algorithm AEADAlgorithm) ([]byte, error) {
	info := make([]byte, 0, 32+len(id)+len(idContext))
	info = appendCBORHead(info, 4, 5)
	info = appendCBORBytes(info, id)
	if idContext == nil {
		info = append(info, 0xf6)
	} else {
		info = appendCBORBytes(info, idContext)
	}
	info = appendCBORHead(info, 0, uint64(algorithm))
	info = appendCBORHead(info, 3, uint64(len(label)))
	info = append(info, label...)
	info = appendCBORHead(info, 0, uint64(uint(length)))

	key := make([]byte, length)
	if _, err := io.ReadFull(hkdf.New(sha256.New, secret, salt, info), key); err != nil {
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
	if len(senderID) > maxIdentifierSize {
		return nil, fmt.Errorf("%w: sender ID exceeds %d bytes", ErrInvalidContext, maxIdentifierSize)
	}
	nonceInput := make([]byte, aeadNonceSize)
	nonceInput[0] = byte(len(senderID) & 0xff)
	copy(nonceInput[1+aeadNonceSize-6-len(senderID):1+aeadNonceSize-6], senderID)
	copy(nonceInput[aeadNonceSize-len(partialIV):], partialIV)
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
