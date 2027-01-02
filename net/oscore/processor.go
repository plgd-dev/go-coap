package oscore

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sync"

	"github.com/plgd-dev/go-coap/v3/internal/connctx"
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
// request. The request is refused as a replay from then on, so the response
// must be sent. On an error there is no response to send, and the request is
// not recorded as used.
func ProtectReplayRecoveryResponse(err error, response message.Message) (message.Message, bool, error) {
	return ProtectReplayRecoveryResponseForPeer(err, response, "")
}

// ProtectReplayRecoveryResponseForPeer applies the replay-recovery challenge
// budget independently to the supplied peer identity. All peers together are
// limited too, except for the first challenge of each. A copy of a request that
// was challenged before gets the same challenge again and is not charged.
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
	state.context.replayRecoveryBuild.Lock()
	defer state.context.replayRecoveryBuild.Unlock()
	repeated, ok, err := state.context.repeatedReplayRecoveryChallenge(state.requestPartialIV)
	if err != nil {
		return message.Message{}, true, err
	}
	if ok {
		repeated.Type, repeated.MessageID = response.Type, response.MessageID
		repeated.Token = append(message.Token(nil), state.requestToken...)
		return repeated, true, nil
	}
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
	// Last, so that a request that gets no challenge can still be accepted.
	if err := state.context.recordReplayRecoveryChallenge(state.requestPartialIV, protected); err != nil {
		return message.Message{}, true, fmt.Errorf("record replay recovery challenge: %w", err)
	}
	return protected, true, nil
}

type (
	unprotectedProcessingErrorKey struct{ connctx.MessageKey }
	unprotectedProxyErrorKey      struct{ connctx.MessageKey }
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
	case errors.Is(err, ErrInvalidOSCOREOption):
		return codes.BadOption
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
// The contexts slice is a snapshot of the processor's configured contexts.
// Return one of those contexts or an error; returning nil without an error is
// treated as ErrNoSecurityContext.
type OutgoingContextSelector func(request message.Message, contexts []*Context) (*Context, error)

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
	// outgoing is derived from outgoingContexts, or nil after they changed.
	outgoing         *outgoingSnapshot
	outgoingSelector OutgoingContextSelector
	plaintextPolicy  PlaintextPolicy
}

// outgoingSnapshot is what the processor needs to know of its contexts for each
// message, so that a message does not walk all of them. It does not change.
type outgoingSnapshot struct {
	contexts []*Context
	// maxFixedOverhead is the largest request overhead that does not depend on
	// the options of the request.
	maxFixedOverhead int
	// minObserveWindow is the context with the smallest Q-Block2 Observe
	// window, or nil without contexts.
	minObserveWindow *Context
}

func newOutgoingSnapshot(contexts []*Context) *outgoingSnapshot {
	s := &outgoingSnapshot{contexts: slices.Clone(contexts)}
	for _, context := range contexts {
		optionValueSize := 1 + 5 + len(context.senderID)
		if context.idContextSet {
			optionValueSize += 1 + len(context.idContext)
		}
		s.maxFixedOverhead = max(s.maxFixedOverhead, 3+optionValueSize+1+algorithmParameters(context.algorithm).tagSize)
		if s.minObserveWindow == nil || context.qBlock2ObserveWindowSize < s.minObserveWindow.qBlock2ObserveWindowSize {
			s.minObserveWindow = context
		}
	}
	return s
}

func (p *Processor) outgoingSnapshot() *outgoingSnapshot {
	p.mu.RLock()
	snapshot := p.outgoing
	p.mu.RUnlock()
	if snapshot != nil {
		return snapshot
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.outgoing == nil {
		p.outgoing = newOutgoingSnapshot(p.outgoingContexts)
	}
	return p.outgoing
}

// hasContext reports whether context is one of snapshot.
func (p *Processor) hasContext(snapshot *outgoingSnapshot, context *Context) bool {
	key := keyForContext(context)
	p.mu.RLock()
	current, configured := p.outgoing, p.contexts[key]
	p.mu.RUnlock()
	if current == snapshot {
		return configured == context
	}
	// The contexts changed since the snapshot was taken.
	return slices.Contains(snapshot.contexts, context)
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
	processor := &Processor{
		contexts:            make(map[contextKey]*Context, len(cfg.Contexts)),
		contextsByRecipient: make(map[string][]*Context, len(cfg.Contexts)),
		senderContexts:      make(map[[32]byte]*senderSequenceState, len(cfg.Contexts)),
		outgoingSelector:    cfg.OutgoingContextSelector,
		plaintextPolicy:     policy,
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
	if policy == PlaintextDisabled && len(cfg.Contexts) == 0 {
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
	key := keyForContext(context)
	p.mu.Lock()
	defer p.mu.Unlock()
	if _, exists := p.contexts[key]; exists {
		return fmt.Errorf("%w: duplicate recipient ID and ID Context", ErrInvalidContext)
	}
	if previous, exists := p.senderContexts[context.senderContextFingerprint]; exists && previous != context.senderSequence {
		return fmt.Errorf("%w: duplicate sender key and common IV", ErrInvalidContext)
	}
	p.contexts[key] = context
	p.contextsByRecipient[key.recipientID] = append(p.contextsByRecipient[key.recipientID], context)
	p.senderContexts[context.senderContextFingerprint] = context.senderSequence
	p.outgoingContexts = append(p.outgoingContexts, context)
	p.outgoing = nil
	return nil
}

// RemoveContext removes the configured context identified by recipientID and
// ID Context. A nil ID Context means absent; a non-nil empty slice means
// present but empty. Operations that selected the context before removal, and
// exchanges, may complete; subsequent selection does not include it. Operations
// holding a pre-removal context snapshot may also complete. Key material is not
// modified or zeroed while existing Exchanges may still reference the Context.
// ValidateQBlock2ObserveWindow rejects a processor whose outgoing contexts
// cannot retain the requested number of authenticated Q-Block2 fragment IDs.
func (p *Processor) ValidateQBlock2ObserveWindow(required uint64) error {
	if context := p.outgoingSnapshot().minObserveWindow; context != nil {
		return context.ValidateQBlock2ObserveWindow(required)
	}
	return nil
}

func (p *Processor) RemoveContext(recipientID, idContext []byte) error {
	key := contextKey{
		recipientID:  string(recipientID),
		idContext:    string(idContext),
		idContextSet: idContext != nil,
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	context, exists := p.contexts[key]
	if !exists {
		return ErrNoSecurityContext
	}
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
	p.outgoing = nil
	return nil
}

func (p *Processor) contextForRequest(options message.Options) (*Context, error) {
	option, _, err := parseOSCOREOuter(options)
	if err != nil {
		return nil, err
	}
	if !option.SenderIDSet {
		return nil, fmt.Errorf("%w: request has no KID", ErrInvalidOSCOREMessage)
	}
	p.mu.RLock()
	defer p.mu.RUnlock()
	if option.IDContextSet {
		context := p.contexts[keyForOption(option)]
		if context == nil {
			return nil, ErrNoSecurityContext
		}
		return context, nil
	}
	contexts := p.contextsByRecipient[string(option.SenderID)]
	if len(contexts) == 0 {
		return nil, ErrNoSecurityContext
	}
	if len(contexts) > 1 {
		return nil, ErrAmbiguousContext
	}
	return contexts[0], nil
}

// ProtectRequest protects an outgoing request using the sole configured
// context, or the configured OutgoingContextSelector when multiple contexts
// are available.
func (p *Processor) ProtectRequest(request message.Message) (message.Message, Exchange, error) {
	protected, _, exchange, err := p.ProtectRequestWithContext(request)
	return protected, exchange, err
}

// ProtectRequestWithContext protects an outgoing request and returns the
// context needed to open its response. Multiple configured contexts require
// an OutgoingContextSelector.
func (p *Processor) ProtectRequestWithContext(request message.Message) (message.Message, *Context, Exchange, error) {
	snapshot := p.outgoingSnapshot()
	contexts := snapshot.contexts
	if len(contexts) == 0 {
		return message.Message{}, nil, Exchange{}, ErrNoSecurityContext
	}
	var context *Context
	switch {
	case len(contexts) == 1:
		context = contexts[0]
	case p.outgoingSelector == nil:
		return message.Message{}, nil, Exchange{}, ErrAmbiguousContext
	default:
		selectorRequest := request
		selectorRequest.Token = append(message.Token(nil), request.Token...)
		selectorRequest.Options = CloneOptions(request.Options)
		selectorRequest.Payload = append([]byte(nil), request.Payload...)
		// The selector may modify or keep the slice.
		selected, err := p.outgoingSelector(selectorRequest, slices.Clone(contexts))
		if err != nil {
			return message.Message{}, nil, Exchange{}, fmt.Errorf("select outgoing OSCORE context: %w", err)
		}
		if selected == nil || !p.hasContext(snapshot, selected) {
			return message.Message{}, nil, Exchange{}, ErrNoSecurityContext
		}
		context = selected
	}
	protected, exchange, err := context.ProtectRequest(request)
	if err != nil {
		return message.Message{}, nil, Exchange{}, err
	}
	return protected, context, exchange, nil
}

// MaxRequestOverhead returns a conservative bound for the additional wire size
// OSCORE adds to a request with the given number of options. It accounts for
// the largest configured request option (including ID Context and KID), the
// inner code, AEAD tag, and option delta growth after class splitting.
func (p *Processor) MaxRequestOverhead(optionCount int, observes bool) uint32 {
	snapshot := p.outgoingSnapshot()
	if len(snapshot.contexts) == 0 {
		return 0
	}
	if optionCount < 0 {
		optionCount = 0
	}
	const maxUint32 = uint64(^uint32(0))
	optionCount64, err := pkgMath.SafeCastTo[uint64](optionCount)
	if err != nil {
		return ^uint32(0)
	}
	fixedOverhead, err := pkgMath.SafeCastTo[uint64](snapshot.maxFixedOverhead)
	if err != nil {
		return ^uint32(0)
	}
	if observes {
		fixedOverhead += 5
	}
	if optionCount64 > (maxUint32-fixedOverhead)/2 {
		return ^uint32(0)
	}
	overhead, err := pkgMath.SafeCastTo[uint32](fixedOverhead + 2*optionCount64)
	if err != nil {
		return ^uint32(0)
	}
	return overhead
}

// ProcessIncomingRequest returns plaintext requests unchanged only when the
// configured policy allows them. Once an OSCORE option is present, all parse,
// context, replay, and authentication failures are returned without fallback.
// For protected requests, the returned context and Exchange must be retained
// to protect any corresponding response.
func (p *Processor) ProcessIncomingRequest(request message.Message) (message.Message, *Context, Exchange, error) {
	if !request.Options.HasOption(message.OSCORE) {
		switch p.plaintextPolicy {
		case PlaintextDisabled:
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
	context, err := p.contextForRequest(request.Options)
	if err != nil {
		return message.Message{}, nil, Exchange{}, err
	}
	plaintext, exchange, err := context.UnprotectRequest(request)
	if err != nil {
		if !IsInternalProcessingError(err) &&
			(errors.Is(err, ErrInvalidContext) || errors.Is(err, ErrInvalidReplayState)) {
			err = fmt.Errorf("%w: %w", ErrInternalProcessing, err)
		}
		return message.Message{}, nil, Exchange{}, err
	}
	return plaintext, context, exchange, nil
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
