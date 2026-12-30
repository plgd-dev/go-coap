package oscore

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/plgd-dev/go-coap/v3/internal/oscoreorigin"
	"github.com/plgd-dev/go-coap/v3/message"
	"github.com/plgd-dev/go-coap/v3/message/codes"
	pkgMath "github.com/plgd-dev/go-coap/v3/pkg/math"
)

var (
	ErrNoSecurityContext         = errors.New("no matching OSCORE security context")
	ErrAmbiguousContext          = errors.New("multiple OSCORE security contexts are configured")
	ErrPlaintextDisabled         = errors.New("unprotected CoAP is not permitted")
	ErrOSCORERequired            = errors.New("OSCORE protection is required")
	ErrOSCOREDisabled            = errors.New("OSCORE-protected CoAP is not permitted")
	ErrReplayRecoveryRequired    = errors.New("OSCORE replay recovery Echo is required")
	ErrReplayRecoveryRateLimited = errors.New("OSCORE replay recovery challenge rate limited")
	ErrUnprocessedEDHOCOption    = errors.New("EDHOC option was not processed")
	ErrEDHOCWithoutOSCORE        = errors.New("EDHOC option without OSCORE option")
	// ErrTokenInUse reports a plaintext request with the token of a
	// protected request that still awaits its response, or of an
	// observation that is still active (RFC 7252, Section 5.3.1). A
	// protected request whose response a consumer, such as Do, still waits
	// for keeps its token until the consumer is done, however long it waits.
	ErrTokenInUse = errors.New("token of an outstanding OSCORE request")
	// ErrCombinedRequestFailed marks the failure of a request whose EDHOC
	// part changed the state of the IncomingRequestHook, such as by ending
	// an EDHOC handshake. The Processor wraps it around a failure of the
	// OSCORE processing after the hook processed and removed the EDHOC
	// option, as for an RFC 9668 combined request whose EDHOC part completed
	// a session; a hook that leaves the option in place fails the request
	// with ErrUnprocessedEDHOCOption instead. A hook wraps it in its own
	// error when it changed its state for a request it rejects without a
	// response, such as on an EDHOC error message in place of message_3.
	// Running the hook again for a copy of the request would answer
	// differently, so UDP treats the failure as a hook error response with
	// ErrorResponse.Retain: a retransmission gets the cached response, or
	// none, and the hook does not run again. UDP honours it only when it
	// is wrapped by the hook or the Processor, not by an application
	// adapter, such as a ReplayWindowStore.
	ErrCombinedRequestFailed = errors.New("combined request failed after its EDHOC part changed the hook state")
)

type replayRecoveryRequiredError struct {
	echo     []byte
	exchange Exchange
}

func (e *replayRecoveryRequiredError) Error() string {
	return ErrReplayRecoveryRequired.Error()
}

func (e *replayRecoveryRequiredError) Unwrap() error {
	return ErrReplayRecoveryRequired
}

// ReplayRecoveryEcho returns a copy of the Echo challenge from a replay recovery error.
func ReplayRecoveryEcho(err error) ([]byte, bool) {
	var recoveryErr *replayRecoveryRequiredError
	if !errors.As(err, &recoveryErr) {
		return nil, false
	}
	return append([]byte(nil), recoveryErr.echo...), true
}

// ProtectReplayRecoveryResponse builds a protected 4.01 response carrying the
// authenticated replay-recovery Echo challenge. The supplied response provides
// transport fields such as type and message ID; its code, token, options, and
// payload are replaced with the challenge response bound to the authenticated
// request.
func ProtectReplayRecoveryResponse(err error, response message.Message) (message.Message, bool, error) {
	return ProtectReplayRecoveryResponseForPeer(err, response, "")
}

// ProtectReplayRecoveryResponseForPeer applies the replay-recovery challenge
// budget independently to the supplied peer identity.
func ProtectReplayRecoveryResponseForPeer(
	err error,
	response message.Message,
	peer string,
) (message.Message, bool, error) {
	var recoveryErr *replayRecoveryRequiredError
	if !errors.As(err, &recoveryErr) {
		return message.Message{}, false, nil
	}
	if recoveryErr.exchange.responseState == nil {
		return message.Message{}, true, ErrInvalidContext
	}
	state := recoveryErr.exchange.responseState
	if err := state.context.allowReplayRecoveryChallengeForPeer(peer); err != nil {
		return message.Message{}, true, err
	}
	response.Code = codes.Unauthorized
	response.Token = append(message.Token(nil), state.requestToken...)
	response.Options = message.Options{{
		ID:    message.Echo,
		Value: append([]byte(nil), recoveryErr.echo...),
	}}
	response.Payload = nil
	protected, protectErr := state.context.ProtectResponseWithPartialIV(response, recoveryErr.exchange)
	if protectErr != nil {
		return message.Message{}, true, fmt.Errorf("protect replay recovery response: %w", protectErr)
	}
	return protected, true, nil
}

type (
	unprotectedProcessingErrorKey struct{}
	unprotectedProxyErrorKey      struct{}
)

// IsUnprotectedProcessingErrorCode reports whether RFC 8613 permits this
// response code for an OSCORE processing error without OSCORE protection.
func IsUnprotectedProcessingErrorCode(code codes.Code) bool {
	switch code {
	case codes.BadRequest, codes.Unauthorized, codes.BadOption:
		return true
	default:
		return false
	}
}

// ProcessingErrorCode maps peer-caused OSCORE errors to the unprotected
// response codes clients recognize. Internal processing errors map to 5.00
// for classification and must not be sent as OSCORE processing-error responses.
func ProcessingErrorCode(err error) codes.Code {
	switch {
	case IsInternalProcessingError(err):
		return codes.InternalServerError
	case errors.Is(err, ErrNoSecurityContext), errors.Is(err, ErrAmbiguousContext), errors.Is(err, ErrReplay):
		return codes.Unauthorized
	case errors.Is(err, ErrReplayRecoveryRequired):
		return codes.Unauthorized
	case errors.Is(err, ErrInvalidOSCOREOption), errors.Is(err, ErrUnprocessedEDHOCOption):
		return codes.BadOption
	case errors.Is(err, ErrEDHOCWithoutOSCORE):
		return codes.BadRequest
	default:
		return codes.BadRequest
	}
}

// ContextWithUnprotectedProcessingError marks a received response as an
// unprotected OSCORE processing error. The caller must pass a non-nil context.
func ContextWithUnprotectedProcessingError(ctx context.Context) context.Context {
	return context.WithValue(ctx, unprotectedProcessingErrorKey{}, true)
}

// IsUnprotectedProcessingError reports whether the response context was marked
// as an unprotected OSCORE processing error by a client transport.
func IsUnprotectedProcessingError(ctx context.Context) bool {
	if ctx == nil {
		return false
	}
	marked, _ := ctx.Value(unprotectedProcessingErrorKey{}).(bool)
	return marked
}

// IsUnprotectedProxyError reports whether the response is an unprotected
// proxy-generated error for a proxied OSCORE request. Such responses are
// unauthenticated and may be spoofed by an on-path attacker.
func IsUnprotectedProxyError(ctx context.Context) bool {
	if ctx == nil {
		return false
	}
	marked, _ := ctx.Value(unprotectedProxyErrorKey{}).(bool)
	return marked
}

// ContextWithUnprotectedProxyError marks an unprotected proxy-generated error.
func ContextWithUnprotectedProxyError(ctx context.Context) context.Context {
	return context.WithValue(ctx, unprotectedProxyErrorKey{}, true)
}

// IsUnprotectedError reports whether the response context was marked as an
// unprotected OSCORE processing error or an unprotected proxy error. Such a
// response is not authenticated (RFC 8613 Appendix D.5.3).
func IsUnprotectedError(ctx context.Context) bool {
	return IsUnprotectedProcessingError(ctx) || IsUnprotectedProxyError(ctx)
}

// CopyUnprotectedErrorMarks returns dst with the unprotected-error marks of
// src, for a received response that is copied or given another context. The
// caller must pass a non-nil dst.
func CopyUnprotectedErrorMarks(dst, src context.Context) context.Context {
	if IsUnprotectedProcessingError(src) {
		dst = ContextWithUnprotectedProcessingError(dst)
	}
	if IsUnprotectedProxyError(src) {
		dst = ContextWithUnprotectedProxyError(dst)
	}
	return dst
}

// IsUnprotectedProxyErrorCode reports whether code is an error response code
// other than one reserved for OSCORE processing errors.
func IsUnprotectedProxyErrorCode(code codes.Code) bool {
	return code >= codes.BadRequest && code < 192 && !IsUnprotectedProcessingErrorCode(code)
}

// OutgoingContextSelector chooses a security context for an outgoing request.
// The contexts slice is a snapshot of the processor's live contexts. The
// selector is called for every protected request, even when the snapshot holds
// a single context, so it must check that the context fits the request's
// destination: expiry or eviction of session contexts can leave only an
// unrelated peer's context. Return one of those contexts or an error;
// returning nil without an error is treated as ErrNoSecurityContext. So is
// returning a context that is not configured, or has expired, at the check
// just before the request is protected with it.
//
// The context is chosen separately for each message that is protected, so also
// for each payload of a request body split into blocks. When the selector is
// called for several payloads of a body, it should return the same context for
// all of them, and the PlaintextAllowlist, which is asked first, should decide
// the same for all of them. Otherwise a payload can be refused after earlier
// ones were sent: a Q-Block FETCH Observe registration fails with
// ErrInvalidContext when the context of a later payload has a
// QBlock2ObserveWindowSize that is too small. The error then does not mean
// that nothing was sent.
//
// It is not called for the deregistration of an observation whose registration
// was protected: the UDP and TCP clients protect it with the context of the
// registration (see ProtectRequestWithContextWhenReady).
type OutgoingContextSelector func(request message.Message, contexts []*Context) (*Context, error)

// IncomingRequestHook runs for each incoming OSCORE-protected request whose
// OSCORE option and outer options are valid and whose OSCORE option carries a
// KID, with or without the EDHOC option, before the Processor looks up its
// security context. The Processor does not implement RFC 9668 EDHOC processing.
// For a combined request, the hook must validate COMB_PAYLOAD; use the OSCORE
// KID to identify the EDHOC connection identifier; extract, authenticate, and
// process message_3; derive and add the OSCORE context; extract the OSCORE
// ciphertext; and return the reconstructed CoAP request with message_3 and
// the EDHOC option removed. The hook must be safe for concurrent use. A panic
// in the hook is not recovered.
//
// The hook runs before the OSCORE replay and integrity checks, so it must
// itself reject replayed data it acts on, such as a repeated EDHOC message_3,
// enforce the negotiated application profile, and not add a context until
// EDHOC authentication succeeds.
// A context the hook adds stays in the Processor when the later OSCORE
// processing fails, as RFC 9668 Section 3.3.1 keeps the context established
// before the request is decrypted; the hook owner expires or removes such
// contexts with RemoveContextInstance when appropriate, or adds them with
// AddSessionContext, which bounds and expires them. Unlike RemoveContext,
// RemoveContextInstance keeps a context that has replaced the removed one
// since. The Processor cannot tell that
// a new session replaces one of the same peer's, so a context from a peer's
// earlier session also stays, with its keys still accepted, until the hook
// owner removes it once a request under the new context has been verified:
// after ProcessIncomingRequest returns that request's context, or in the
// handler, not in the hook, which runs before verification. At
// SessionContextLimit, though, AddSessionContext removes the oldest session
// context at once, which may be that earlier one: the peer then has only the
// new context, which it still holds, as the hook added it once EDHOC
// authentication succeeded.
// Every added context is also an outgoing context: with more than one,
// outgoing requests fail with ErrAmbiguousContext unless an
// OutgoingContextSelector is set.
//
// The hook returns the request to unprotect. Only the returned Options and
// Payload are used: the options passed in are a copy owned by the hook, while
// the Token and Payload share memory with the caller and must not be modified
// in place. The context is then looked up by the returned request's OSCORE
// option. A returned error stops processing and is returned by
// ProcessIncomingRequest; wrap ErrInternalProcessing for local faults, and use
// WithErrorResponse when the protocol the hook implements specifies the
// response, such as an EDHOC error message. As for
// UnprotectRequest errors, ErrInvalidContext and ErrInvalidReplayState, such
// as from AddContext, are treated as internal processing errors. A request
// that carries the EDHOC option more than once, or still carries it after the
// hook, is rejected with ErrUnprocessedEDHOCOption. While a hook is set and
// the plaintext policy is not PlaintextOnly, a request that carries the EDHOC
// option without the OSCORE option is rejected with ErrEDHOCWithoutOSCORE
// (4.00 Bad Request), which also wraps ErrPlaintextDisabled under
// PlaintextDisabled. RFC 9668 Section 3.3.1 requires that response, so TCP
// and UDP send it even when OSCORE error responses are disabled, also for a
// Non-confirmable request.
type IncomingRequestHook func(processor *Processor, request message.Message) (message.Message, error)

// PlaintextPolicy defines which incoming message protection modes a Processor
// accepts. The zero value rejects plaintext.
type PlaintextPolicy uint8

const (
	// PlaintextDisabled accepts only OSCORE-protected messages. It is the
	// zero-value policy.
	PlaintextDisabled PlaintextPolicy = iota
	// PlaintextAllowed accepts both plaintext and OSCORE-protected messages.
	PlaintextAllowed
	// PlaintextOnly accepts only plaintext messages.
	PlaintextOnly
)

// ProcessorConfig configures pre-established contexts and endpoint plaintext
// policy. A Processor is opt-in; applications that do not create one retain
// their existing CoAP behavior.
type ProcessorConfig struct {
	Contexts                []*Context
	OutgoingContextSelector OutgoingContextSelector
	// PlaintextPolicy selects the accepted incoming message protection modes.
	// Its zero value is PlaintextDisabled.
	PlaintextPolicy PlaintextPolicy
	// IncomingRequestHook optionally runs before the context lookup for
	// incoming OSCORE-protected requests. With a hook, PlaintextDisabled
	// does not require pre-established contexts.
	IncomingRequestHook IncomingRequestHook
	// PlaintextAllowlist optionally selects requests that are exchanged
	// without OSCORE whatever the plaintext policy, such as EDHOC messages
	// sent to /.well-known/edhoc (see IsWellKnownEDHOC). An incoming request
	// without the OSCORE option that it accepts is returned unchanged under
	// PlaintextDisabled, unless it carries the EDHOC option and an
	// IncomingRequestHook is set. An outgoing request that it accepts is
	// not protected: ProtectRequestWithContext returns it with a nil Context,
	// unless it carries the EDHOC option, which is sent only together with
	// the OSCORE option (RFC 9668, Section 3.2). It is not asked for the
	// deregistration of an observation whose registration was protected,
	// which the UDP and TCP clients always protect.
	// Under PlaintextDisabled, a response to an accepted request that is
	// written outside its handler, such as a notification, is sent only when
	// it has the context of that request.
	// It must not modify the message and must be safe for concurrent use.
	PlaintextAllowlist func(request message.Message) bool
	// SessionContextLimit bounds the number of contexts added with
	// AddSessionContext, across all peers: at the limit, a new session
	// context replaces the oldest one, so peers that keep completing key
	// exchanges push out the sessions of others. Zero disables
	// AddSessionContext.
	SessionContextLimit int
	// SessionContextLifetime is how long a context added with
	// AddSessionContext is selected after it is added. It is required when
	// SessionContextLimit is set. It limits the selection of the context for
	// new requests and for incoming protected requests; an Exchange that a
	// request already got keeps the context, so the response to it, and the
	// notifications of an observation it registered, are still verified or
	// protected with it after the context expires.
	SessionContextLifetime time.Duration
}

type contextKey struct {
	recipientID  string
	idContext    string
	idContextSet bool
}

// Processor selects contexts for incoming protected requests and applies the
// endpoint's plaintext policy. Responses remain explicitly bound to the
// context and Exchange returned by ProcessIncomingRequest.
type Processor struct {
	mu                  sync.RWMutex
	contexts            map[contextKey]*Context
	contextsByRecipient map[string][]*Context
	// senderContexts preserves nonce-space ownership without retaining removed keys.
	senderContexts   map[[32]byte]*senderSequenceState
	outgoingContexts []*Context
	outgoingSelector OutgoingContextSelector
	plaintextPolicy  PlaintextPolicy
	incomingHook     IncomingRequestHook
	plaintextAllowed func(message.Message) bool
	sessionLimit     int
	sessionLifetime  time.Duration
	// sessionExpiry holds the contexts added with AddSessionContext, oldest
	// first in sessionOrder.
	sessionExpiry map[*Context]time.Time
	sessionOrder  []*Context
	// retiredSessions holds the sender keys of the last retiredLimit removed
	// session contexts, oldest first in retiredOrder.
	retiredSessions map[[32]byte]struct{}
	retiredOrder    [][32]byte
	retiredLimit    int
	now             func() time.Time
}

// PlaintextPolicy returns the plaintext policy of the processor.
func (p *Processor) PlaintextPolicy() PlaintextPolicy {
	return p.plaintextPolicy
}

// NewProcessor validates the configured contexts and plaintext policy.
func NewProcessor(cfg ProcessorConfig) (*Processor, error) {
	policy := cfg.PlaintextPolicy
	switch policy {
	case PlaintextDisabled, PlaintextAllowed, PlaintextOnly:
	default:
		return nil, fmt.Errorf("%w: invalid plaintext policy %d", ErrInvalidContext, policy)
	}
	if cfg.SessionContextLimit < 0 || cfg.SessionContextLifetime < 0 ||
		(cfg.SessionContextLimit > 0) != (cfg.SessionContextLifetime > 0) {
		return nil, fmt.Errorf("%w: session contexts need both a positive limit and a positive lifetime", ErrInvalidContext)
	}
	processor := &Processor{
		contexts:            make(map[contextKey]*Context, len(cfg.Contexts)),
		contextsByRecipient: make(map[string][]*Context, len(cfg.Contexts)),
		senderContexts:      make(map[[32]byte]*senderSequenceState, len(cfg.Contexts)),
		outgoingSelector:    cfg.OutgoingContextSelector,
		plaintextPolicy:     policy,
		incomingHook:        cfg.IncomingRequestHook,
		plaintextAllowed:    cfg.PlaintextAllowlist,
		sessionLimit:        cfg.SessionContextLimit,
		sessionLifetime:     cfg.SessionContextLifetime,
		sessionExpiry:       make(map[*Context]time.Time),
		retiredLimit:        max(cfg.SessionContextLimit, minRetiredSessionKeys),
		retiredSessions:     make(map[[32]byte]struct{}),
		now:                 time.Now,
	}
	for _, context := range cfg.Contexts {
		if context == nil {
			return nil, fmt.Errorf("%w: nil security context", ErrInvalidContext)
		}
		key := keyForContext(context)
		if _, exists := processor.contexts[key]; exists {
			return nil, fmt.Errorf("%w: duplicate recipient ID and ID Context", ErrInvalidContext)
		}
		if previous, exists := processor.senderContexts[context.senderContextFingerprint]; exists && previous != context.senderSequence {
			return nil, fmt.Errorf("%w: duplicate sender key and common IV", ErrInvalidContext)
		}
		processor.contexts[key] = context
		processor.contextsByRecipient[key.recipientID] = append(
			processor.contextsByRecipient[key.recipientID], context)
		processor.senderContexts[context.senderContextFingerprint] = context.senderSequence
		processor.outgoingContexts = append(processor.outgoingContexts, context)
	}
	if policy == PlaintextDisabled && len(cfg.Contexts) == 0 && cfg.IncomingRequestHook == nil &&
		cfg.SessionContextLimit == 0 && cfg.PlaintextAllowlist == nil {
		return nil, fmt.Errorf("%w: required OSCORE has no security contexts", ErrInvalidContext)
	}
	return processor, nil
}

func keyForContext(context *Context) contextKey {
	idContext, idContextSet := context.IDContext()
	return contextKey{
		recipientID:  string(context.RecipientID()),
		idContext:    string(idContext),
		idContextSet: idContextSet,
	}
}

func keyForOption(option OptionValue) contextKey {
	return contextKey{
		recipientID:  string(option.SenderID),
		idContext:    string(option.IDContext),
		idContextSet: option.IDContextSet,
	}
}

// AddContext adds a bidirectional context to the processor. Its recipient ID
// and ID Context must be unique among configured peers.
func (p *Processor) AddContext(context *Context) error {
	if context == nil {
		return fmt.Errorf("%w: nil security context", ErrInvalidContext)
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	p.removeExpiredLocked(p.now())
	return p.addLocked(context)
}

func (p *Processor) addLocked(context *Context) error {
	key := keyForContext(context)
	if _, exists := p.contexts[key]; exists {
		return fmt.Errorf("%w: duplicate recipient ID and ID Context", ErrInvalidContext)
	}
	if previous, exists := p.senderContexts[context.senderContextFingerprint]; exists && previous != context.senderSequence {
		return fmt.Errorf("%w: duplicate sender key and common IV", ErrInvalidContext)
	}
	if _, retired := p.retiredSessions[context.senderContextFingerprint]; retired {
		return fmt.Errorf("%w: sender key of a removed session context", ErrInvalidContext)
	}
	p.contexts[key] = context
	p.contextsByRecipient[key.recipientID] = append(p.contextsByRecipient[key.recipientID], context)
	p.senderContexts[context.senderContextFingerprint] = context.senderSequence
	p.outgoingContexts = append(p.outgoingContexts, context)
	return nil
}

// ValidateQBlock2ObserveWindow rejects a processor whose outgoing contexts
// cannot retain the requested number of authenticated Q-Block2 fragment IDs.
//
// Deprecated: a request is protected with one context, so check only that
// one with Context.ValidateQBlock2ObserveWindow. This method checks every
// live outgoing context, also ones that protect no Q-Block2 Observe.
func (p *Processor) ValidateQBlock2ObserveWindow(required uint64) error {
	now := p.now()
	p.mu.RLock()
	defer p.mu.RUnlock()
	for _, context := range p.liveLocked(p.outgoingContexts, now) {
		if err := context.ValidateQBlock2ObserveWindow(required); err != nil {
			return err
		}
	}
	return nil
}

// RemoveContext removes the configured context identified by recipientID and
// ID Context. A nil ID Context means absent; a non-nil empty slice means
// present but empty. Operations that selected the context before removal, and
// exchanges, may complete; subsequent selection does not include it. Operations
// holding a pre-removal context snapshot may also complete, except that a
// request whose context an OutgoingContextSelector returned is refused with
// ErrNoSecurityContext when the context is not configured at the check just
// before the request is protected. The same Context added again by then counts
// as configured. Key material is not
// modified or zeroed while existing Exchanges may still reference the Context.
// Removing a context added with AddSessionContext also forgets its sender key,
// as described there. Such a context is removed when it expires, so for it
// ErrNoSecurityContext also means that it is gone.
func (p *Processor) RemoveContext(recipientID, idContext []byte) error {
	key := contextKey{
		recipientID:  string(recipientID),
		idContext:    string(idContext),
		idContextSet: idContext != nil,
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	p.removeExpiredLocked(p.now())
	context, exists := p.contexts[key]
	if !exists {
		return ErrNoSecurityContext
	}
	p.removeLocked(key, context)
	return nil
}

// RemoveContextInstance removes context, such as one AddSessionContext
// returned, only while it is the context configured for its Recipient ID and
// ID Context: a context that has replaced it since is kept, and
// ErrNoSecurityContext is returned. Otherwise it is RemoveContext.
func (p *Processor) RemoveContextInstance(context *Context) error {
	if context == nil {
		return ErrNoSecurityContext
	}
	key := keyForContext(context)
	p.mu.Lock()
	defer p.mu.Unlock()
	p.removeExpiredLocked(p.now())
	if p.contexts[key] != context {
		return ErrNoSecurityContext
	}
	p.removeLocked(key, context)
	return nil
}

// HasRecipientID reports whether a context of the processor that is still
// selected has recipientID as its Recipient ID, with any ID Context. A key
// exchange that chooses the Recipient ID of a new context uses it to avoid
// one that would make the KID of incoming requests ambiguous.
func (p *Processor) HasRecipientID(recipientID []byte) bool {
	now := p.now()
	p.mu.RLock()
	defer p.mu.RUnlock()
	return len(p.liveLocked(p.contextsByRecipient[string(recipientID)], now)) > 0
}

func (p *Processor) removeLocked(key contextKey, context *Context) {
	delete(p.contexts, key)
	contexts := p.contextsByRecipient[key.recipientID]
	for i, candidate := range contexts {
		if candidate == context {
			copy(contexts[i:], contexts[i+1:])
			contexts[len(contexts)-1] = nil
			contexts = contexts[:len(contexts)-1]
			break
		}
	}
	if len(contexts) == 0 {
		delete(p.contextsByRecipient, key.recipientID)
	} else {
		p.contextsByRecipient[key.recipientID] = contexts
	}
	for i, configured := range p.outgoingContexts {
		if configured == context {
			copy(p.outgoingContexts[i:], p.outgoingContexts[i+1:])
			last := len(p.outgoingContexts) - 1
			p.outgoingContexts[last] = nil
			p.outgoingContexts = p.outgoingContexts[:last]
			break
		}
	}
	if _, session := p.sessionExpiry[context]; session {
		p.retireSessionLocked(context)
	}
}

func (p *Processor) contextForRequest(options message.Options) (*Context, error) {
	option, _, err := parseOSCOREOuter(options)
	if err != nil {
		return nil, err
	}
	if !option.SenderIDSet {
		return nil, fmt.Errorf("%w: request has no KID", ErrInvalidOSCOREMessage)
	}
	now := p.now()
	p.mu.RLock()
	if option.IDContextSet {
		context := p.contexts[keyForOption(option)]
		if context != nil && p.expiredLocked(context, now) {
			context = nil
		}
		p.mu.RUnlock()
		if context == nil {
			return nil, ErrNoSecurityContext
		}
		return context, nil
	}
	contexts := p.liveLocked(p.contextsByRecipient[string(option.SenderID)], now)
	p.mu.RUnlock()
	if len(contexts) == 0 {
		return nil, ErrNoSecurityContext
	}
	if len(contexts) > 1 {
		return nil, ErrAmbiguousContext
	}
	return contexts[0], nil
}

// ProtectRequest protects an outgoing request using the context chosen by the
// configured OutgoingContextSelector, or, without a selector, the sole live
// context. A request that the PlaintextAllowlist accepts is returned
// unchanged with a zero Exchange: it carries no OSCORE option, and its
// response is not opened with UnprotectResponse, which rejects a zero
// Exchange. See ProtectRequestWithContext.
func (p *Processor) ProtectRequest(request message.Message) (message.Message, Exchange, error) {
	protected, _, exchange, err := p.ProtectRequestWithContext(request)
	return protected, exchange, err
}

// ProtectRequestWithContext protects an outgoing request and returns the
// context needed to open its response. When an OutgoingContextSelector is
// configured, it chooses the context for every request, even when only one
// context is live; without one, more than one live context fails with
// ErrAmbiguousContext. A request that the PlaintextAllowlist accepts is
// returned unchanged with a nil Context and a zero Exchange, and the caller
// sends it, and accepts its response, without OSCORE. The allowlist is not
// consulted for a request with the OSCORE or the EDHOC option: the EDHOC
// option is sent only in an OSCORE-protected request (RFC 9668, Section 3.2).
func (p *Processor) ProtectRequestWithContext(request message.Message) (message.Message, *Context, Exchange, error) {
	return p.protectRequestWithContext(request, nil, nil)
}

// protectRequestWithContext is ProtectRequestWithContext. Without a selector,
// a non-nil pinned restricts the choice to that context, and the request
// fails with ErrNoSecurityContext when it is no longer live. Unless
// checkContext is nil, it is first called with the selected context, see
// EDHOCMessage3Wait.CheckContext.
func (p *Processor) protectRequestWithContext(request message.Message, pinned *Context, checkContext func(*Context) error) (message.Message, *Context, Exchange, error) {
	if p.plaintextAllowed != nil && !request.Options.HasOption(message.OSCORE) &&
		!request.Options.HasOption(message.EDHOC) && p.plaintextAllowed(request) {
		return request, nil, Exchange{}, nil
	}
	now := p.now()
	p.mu.RLock()
	// Keep a stable selection snapshot after releasing the lock.
	contexts := p.liveLocked(p.outgoingContexts, now)
	selector := p.outgoingSelector
	p.mu.RUnlock()
	if len(contexts) == 0 {
		return message.Message{}, nil, Exchange{}, ErrNoSecurityContext
	}
	context, err := selectOutgoingContext(request, contexts, selector, pinned)
	if err != nil {
		return message.Message{}, nil, Exchange{}, err
	}
	if selector != nil {
		// The context may have been removed or expired while the selector ran.
		// One that was added again since is configured and may be used.
		return p.protectRequestWithLiveContext(request, context, checkContext)
	}
	return protectRequestWith(request, context, checkContext, nil)
}

// protectRequestWithLiveContext protects request with context, or fails with
// ErrNoSecurityContext when context is not live. Unless checkContext is nil, it
// is called first, see EDHOCMessage3Wait.CheckContext.
func (p *Processor) protectRequestWithLiveContext(request message.Message, context *Context, checkContext func(*Context) error) (message.Message, *Context, Exchange, error) {
	return protectRequestWith(request, context, checkContext, p.isLive)
}

// protectRequestWith protects request with context once checkContext, unless
// it is nil, returns no error for it and isLive, unless it is nil, reports it.
func protectRequestWith(request message.Message, context *Context, checkContext func(*Context) error, isLive func(*Context) bool) (message.Message, *Context, Exchange, error) {
	if checkContext != nil {
		if err := checkContext(context); err != nil {
			return message.Message{}, nil, Exchange{}, err
		}
	}
	if isLive != nil && !isLive(context) {
		return message.Message{}, nil, Exchange{}, ErrNoSecurityContext
	}
	protected, exchange, err := context.ProtectRequest(request)
	if err != nil {
		return message.Message{}, nil, Exchange{}, err
	}
	return protected, context, exchange, nil
}

// isLive reports whether context is configured and not expired.
func (p *Processor) isLive(context *Context) bool {
	now := p.now()
	p.mu.RLock()
	defer p.mu.RUnlock()
	return p.contexts[keyForContext(context)] == context && !p.expiredLocked(context, now)
}

// selectOutgoingContext chooses the context of an outgoing request from the
// live contexts, which must not be empty. Without a selector, a non-nil
// pinned restricts the choice to that context.
func selectOutgoingContext(request message.Message, contexts []*Context, selector OutgoingContextSelector, pinned *Context) (*Context, error) {
	switch {
	case selector == nil && pinned != nil:
		if !containsContext(contexts, pinned) {
			return nil, ErrNoSecurityContext
		}
		return pinned, nil
	// A configured selector decides even when only one context is live:
	// expiry or eviction of session contexts can leave a single context of
	// an unrelated peer, which must not protect a request meant for another.
	case selector == nil && len(contexts) == 1:
		return contexts[0], nil
	case selector == nil:
		return nil, ErrAmbiguousContext
	default:
		selectorRequest := request
		selectorRequest.Token = append(message.Token(nil), request.Token...)
		selectorRequest.Options = CloneOptions(request.Options)
		selectorRequest.Payload = append([]byte(nil), request.Payload...)
		selected, err := selector(selectorRequest, append([]*Context(nil), contexts...))
		if err != nil {
			return nil, fmt.Errorf("select outgoing OSCORE context: %w", err)
		}
		if selected == nil || !containsContext(contexts, selected) {
			return nil, ErrNoSecurityContext
		}
		return selected, nil
	}
}

// MaxRequestOverhead returns a conservative bound for the additional wire size
// OSCORE adds to a request with the given number of options. It accounts for
// the largest configured request option (including ID Context and KID), the
// inner code, AEAD tag, and option delta growth after class splitting.
func (p *Processor) MaxRequestOverhead(optionCount int, observes bool) uint32 {
	now := p.now()
	p.mu.RLock()
	contexts := p.liveLocked(p.outgoingContexts, now)
	p.mu.RUnlock()

	if optionCount < 0 {
		optionCount = 0
	}
	const maxUint32 = uint64(^uint32(0))
	optionCount64, err := pkgMath.SafeCastTo[uint64](optionCount)
	if err != nil {
		return ^uint32(0)
	}
	var maxOverhead uint32
	for _, context := range contexts {
		idContext, idContextSet := context.IDContext()
		optionValueSize := 1 + 5 + len(context.SenderID())
		if idContextSet {
			optionValueSize += 1 + len(idContext)
		}
		// A pending EDHOC message_3 adds itself and the EDHOC option (at
		// most 2 bytes: an empty option with a delta up to 21) to the next
		// request.
		edhocSize := 0
		if size := context.pendingEDHOCMessage3Size(); size > 0 {
			edhocSize = size + 2
		}
		fixedOverhead, err := pkgMath.SafeCastTo[uint64](3 + optionValueSize + 1 + algorithmParameters(context.algorithm).tagSize + edhocSize)
		if err != nil {
			return ^uint32(0)
		}
		if observes {
			fixedOverhead += 5
		}
		if optionCount64 > (maxUint32-fixedOverhead)/2 {
			return ^uint32(0)
		}
		overhead := fixedOverhead + 2*optionCount64
		safeOverhead, err := pkgMath.SafeCastTo[uint32](overhead)
		if err != nil {
			return ^uint32(0)
		}
		maxOverhead = max(maxOverhead, safeOverhead)
	}
	return maxOverhead
}

func containsContext(contexts []*Context, selected *Context) bool {
	for _, context := range contexts {
		if context == selected {
			return true
		}
	}
	return false
}

// ProcessIncomingRequest returns plaintext requests unchanged only when the
// configured policy or the PlaintextAllowlist allows them and, with an
// IncomingRequestHook and a policy other than PlaintextOnly, they do not carry
// the EDHOC option. Once an OSCORE
// option is present, all parse, context, replay, and authentication failures
// are returned without fallback. A failure after an IncomingRequestHook
// processed the EDHOC option also wraps ErrCombinedRequestFailed.
// For protected requests, the returned context and Exchange must be retained
// to protect any corresponding response.
func (p *Processor) ProcessIncomingRequest(request message.Message) (message.Message, *Context, Exchange, error) {
	if !request.Options.HasOption(message.OSCORE) {
		if p.incomingHook != nil && p.plaintextPolicy != PlaintextOnly && request.Options.HasOption(message.EDHOC) {
			if p.plaintextPolicy == PlaintextDisabled {
				return message.Message{}, nil, Exchange{}, fmt.Errorf("%w: %w", ErrEDHOCWithoutOSCORE, ErrPlaintextDisabled)
			}
			return message.Message{}, nil, Exchange{}, ErrEDHOCWithoutOSCORE
		}
		switch p.plaintextPolicy {
		case PlaintextDisabled:
			if p.plaintextAllowed != nil && p.plaintextAllowed(request) {
				return request, nil, Exchange{}, nil
			}
			return message.Message{}, nil, Exchange{}, ErrPlaintextDisabled
		case PlaintextOnly, PlaintextAllowed:
			return request, nil, Exchange{}, nil
		default:
			return message.Message{}, nil, Exchange{}, fmt.Errorf("%w: %w: invalid plaintext policy %d",
				ErrInternalProcessing, ErrInvalidContext, p.plaintextPolicy)
		}
	}
	if p.plaintextPolicy == PlaintextOnly {
		return message.Message{}, nil, Exchange{}, ErrOSCOREDisabled
	}
	combined := p.incomingHook != nil && request.Options.HasOption(message.EDHOC)
	request, err := p.runIncomingHook(request)
	if err != nil {
		return message.Message{}, nil, Exchange{}, err
	}
	context, err := p.contextForRequest(request.Options)
	if err != nil {
		return message.Message{}, nil, Exchange{}, combinedRequestError(combined, err)
	}
	plaintext, exchange, err := context.UnprotectRequest(request)
	if err != nil {
		return message.Message{}, nil, Exchange{}, combinedRequestError(combined, classifyLocalFault(err))
	}
	return plaintext, context, exchange, nil
}

// combinedRequestError returns err, wrapping ErrCombinedRequestFailed when
// the IncomingRequestHook processed the EDHOC option of the request. Only
// ErrCombinedRequestFailed is marked as trusted, so that the transports keep
// the request recorded, while err, which may come from an application
// adapter such as a replay window store, is not trusted to carry a hook
// error response.
func combinedRequestError(combined bool, err error) error {
	if !combined {
		return err
	}
	return fmt.Errorf("%w: %w", oscoreorigin.Mark(ErrCombinedRequestFailed), err)
}

func classifyLocalFault(err error) error {
	if !IsInternalProcessingError(err) &&
		(errors.Is(err, ErrInvalidContext) || errors.Is(err, ErrInvalidReplayState)) {
		return fmt.Errorf("%w: %w", ErrInternalProcessing, err)
	}
	return err
}

func (p *Processor) runIncomingHook(request message.Message) (message.Message, error) {
	edhocOptions := 0
	for _, option := range request.Options {
		if option.ID == message.EDHOC {
			edhocOptions++
		}
	}
	if edhocOptions > 1 {
		return message.Message{}, fmt.Errorf("%w: repeated EDHOC option", ErrUnprocessedEDHOCOption)
	}
	if p.incomingHook != nil && hasValidOuterKID(request.Options) {
		hooked := request
		hooked.Options = CloneOptions(request.Options)
		hooked, err := p.incomingHook(p, hooked)
		if err != nil {
			// The mark lets the transports trust an error response or
			// ErrCombinedRequestFailed in the error the hook returns,
			// including one from an adapter the hook itself called, and not
			// ones in errors that application adapters return elsewhere.
			return message.Message{}, oscoreorigin.Mark(classifyLocalFault(err))
		}
		request.Options, request.Payload = hooked.Options, hooked.Payload
	}
	if edhocOptions > 0 {
		for _, option := range request.Options {
			if option.ID == message.EDHOC {
				return message.Message{}, ErrUnprocessedEDHOCOption
			}
		}
	}
	return request, nil
}

// hasValidOuterKID reports whether the OSCORE option and outer options are
// valid and the OSCORE option carries a KID. Other requests skip the hook and
// fail the context lookup as they would without one.
func hasValidOuterKID(options message.Options) bool {
	option, _, err := parseOSCOREOuter(options)
	return err == nil && option.SenderIDSet
}

// IsInternalProcessingError reports whether processing failed because of a
// local OSCORE configuration or persistence fault rather than a peer request.
func IsInternalProcessingError(err error) bool {
	return errors.Is(err, ErrInternalProcessing)
}

// UnprotectResponse decrypts a response using the context bound to exchange.
// The supplied context must be the same Context instance used to create the
// Exchange; a context removed from this Processor remains valid for an
// in-flight Exchange. Removing a context prevents future selection, but does
// not zeroize its keys or revoke operations already holding it.
func (p *Processor) UnprotectResponse(response message.Message, context *Context, exchange Exchange) (message.Message, error) {
	if !exchange.matchesContext(context) {
		return message.Message{}, ErrNoSecurityContext
	}
	return context.UnprotectResponse(response, exchange)
}
