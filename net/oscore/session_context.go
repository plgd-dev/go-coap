package oscore

import (
	"fmt"
	"time"

	"github.com/plgd-dev/go-coap/v3/message"
	"github.com/plgd-dev/go-coap/v3/message/codes"
)

// AddSessionContext derives a context from cfg and adds it as a session
// context, for keys from a key exchange such as EDHOC that are never used
// again. Session state is volatile: AddSessionContext sets
// UnsafeVolatileSenderSequence and AcceptReplayStateLoss, and rejects a
// configuration with a SenderSequenceStore, a ReplayWindowStore or
// RequireEchoRecovery. No key material of a session context may outlive the
// process, and after a restart the peers run a new key exchange.
//
// The context is selected for SessionContextLifetime after it is added; an
// Exchange that already uses it is not ended when it expires (see
// ProcessorConfig.SessionContextLifetime). An expired session context is
// removed, as by RemoveContext, by the next AddContext, AddSessionContext,
// RemoveContext or RemoveExpiredSessionContexts call. At most
// SessionContextLimit session contexts are held: at the limit,
// AddSessionContext removes the oldest one, whose peer then has to run a new
// key exchange. Once a session context is removed, the processor keeps a
// SHA-256 fingerprint of its sender key among the last 1024 removed ones, or
// SessionContextLimit if that is more (about 100 bytes each), and AddContext
// and AddSessionContext reject those. That protection is bounded and kept by
// this Processor only: cfg must never be added again, to this or any other
// Processor, as its keys would reuse AEAD nonces. Contexts added
// with NewProcessor or AddContext are not counted and never expire. As with
// AddContext, every session context is also an outgoing context, so with more
// than one context outgoing requests need an OutgoingContextSelector.
// Block-wise transfer state is keyed by the Recipient ID and ID Context, so a
// context that reuses them can take over an unfinished Block-wise transfer of
// the context that had them before; do not reuse them until
// BlockwiseTransferTimeout, or with Q-Block the longer
// qblock.Config.NonPartialTimeout of a retained partial body (247 s by
// default), after the earlier context was removed or expired and its last
// exchange ended, as removal does not end an exchange already using it.
func (p *Processor) AddSessionContext(cfg ContextConfig) (*Context, error) {
	if p.sessionLimit == 0 {
		return nil, fmt.Errorf("%w: session contexts are not enabled", ErrInvalidContext)
	}
	if cfg.SenderSequenceStore != nil || cfg.ReplayWindowStore != nil || cfg.RequireEchoRecovery {
		return nil, fmt.Errorf("%w: a session context has no persistent state", ErrInvalidContext)
	}
	cfg.UnsafeVolatileSenderSequence = true
	cfg.AcceptReplayStateLoss = true
	context, err := NewContext(cfg)
	if err != nil {
		return nil, err
	}
	context.sessionProcessor = p
	p.mu.Lock()
	defer p.mu.Unlock()
	now := p.now()
	p.removeExpiredLocked(now)
	if err := p.addLocked(context); err != nil {
		return nil, err
	}
	if len(p.sessionExpiry) >= p.sessionLimit {
		p.removeOldestSessionLocked()
	}
	p.sessionExpiry[context] = now.Add(p.sessionLifetime)
	p.sessionOrder = append(p.sessionOrder, context)
	return context, nil
}

// minRetiredSessionKeys is the least number of removed session contexts whose
// sender keys the processor keeps rejecting.
const minRetiredSessionKeys = 1024

func (p *Processor) removeOldestSessionLocked() {
	oldest := p.sessionOrder[0]
	p.removeLocked(keyForContext(oldest), oldest)
}

// retireSessionLocked forgets a removed session context's sender key, keeping
// its fingerprint among the last retiredLimit retired ones.
func (p *Processor) retireSessionLocked(context *Context) {
	delete(p.sessionExpiry, context)
	if len(p.sessionOrder) > 0 && p.sessionOrder[0] == context {
		p.sessionOrder[0] = nil
		p.sessionOrder = p.sessionOrder[1:]
	} else {
		for i, session := range p.sessionOrder {
			if session == context {
				last := len(p.sessionOrder) - 1
				copy(p.sessionOrder[i:], p.sessionOrder[i+1:])
				p.sessionOrder[last] = nil
				p.sessionOrder = p.sessionOrder[:last]
				break
			}
		}
	}
	delete(p.senderContexts, context.senderContextFingerprint)
	p.retiredSessions[context.senderContextFingerprint] = struct{}{}
	p.retiredOrder = append(p.retiredOrder, context.senderContextFingerprint)
	if len(p.retiredOrder) > p.retiredLimit {
		delete(p.retiredSessions, p.retiredOrder[0])
		p.retiredOrder = p.retiredOrder[1:]
	}
}

func (p *Processor) expiredLocked(context *Context, now time.Time) bool {
	expiry, session := p.sessionExpiry[context]
	return session && !now.Before(expiry)
}

// liveLocked returns a copy of contexts without expired session contexts.
func (p *Processor) liveLocked(contexts []*Context, now time.Time) []*Context {
	live := make([]*Context, 0, len(contexts))
	for _, context := range contexts {
		if !p.expiredLocked(context, now) {
			live = append(live, context)
		}
	}
	return live
}

// RemoveExpiredSessionContexts removes the session contexts whose
// SessionContextLifetime has passed, as RemoveContext does. Expired session
// contexts are never selected, so calling it only releases them sooner than
// the next AddContext, AddSessionContext or RemoveContext call would.
func (p *Processor) RemoveExpiredSessionContexts() {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.removeExpiredLocked(p.now())
}

// removeExpiredLocked removes the expired session contexts. They all have the
// same lifetime, so sessionOrder is also ordered by expiry.
func (p *Processor) removeExpiredLocked(now time.Time) {
	for len(p.sessionOrder) > 0 && p.expiredLocked(p.sessionOrder[0], now) {
		oldest := p.sessionOrder[0]
		p.removeLocked(keyForContext(oldest), oldest)
	}
}

// IsWellKnownEDHOC reports whether request is a POST to /.well-known/edhoc,
// the resource that carries EDHOC messages over CoAP (RFC 9528 Appendix
// A.2), without Proxy-Uri or Proxy-Scheme and without the EDHOC option,
// which is sent only together with the OSCORE option (RFC 9668, Section
// 3.2). Other options, such as Uri-Query, are not checked. It can be used as
// the ProcessorConfig PlaintextAllowlist; EDHOC through a forward proxy or at
// another resource needs an allowlist of its own.
func IsWellKnownEDHOC(request message.Message) bool {
	if request.Code != codes.POST || request.Options.HasOption(message.EDHOC) {
		return false
	}
	var path []string
	for _, option := range request.Options {
		switch option.ID {
		case message.URIPath:
			path = append(path, string(option.Value))
		case message.ProxyURI, message.ProxyScheme:
			return false
		}
	}
	return len(path) == 2 && path[0] == ".well-known" && path[1] == "edhoc"
}
