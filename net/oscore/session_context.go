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
// The context is selected for SessionContextLifetime after it is added. An
// expired session context is removed, as by RemoveContext, by the next
// AddContext, AddSessionContext or RemoveContext call. At most
// SessionContextLimit session contexts are held: at the limit,
// AddSessionContext removes the oldest one, whose peer then has to run a new
// key exchange. Once a session context is removed, the processor keeps its
// sender key only among the last SessionContextLimit removed ones, and
// AddContext and AddSessionContext reject those; past that, cfg must never be
// added again: its keys would reuse AEAD nonces. Contexts added with NewProcessor or AddContext are not counted and
// never expire. As with AddContext, every session context is also an outgoing
// context, so with more than one context outgoing requests need an
// OutgoingContextSelector.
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
	return context, nil
}

func (p *Processor) removeOldestSessionLocked() {
	var oldest *Context
	for context, expiry := range p.sessionExpiry {
		if oldest == nil || expiry.Before(p.sessionExpiry[oldest]) {
			oldest = context
		}
	}
	p.removeLocked(keyForContext(oldest), oldest)
}

// retireSessionLocked forgets a removed session context's sender key, keeping
// its fingerprint among the last sessionLimit retired ones.
func (p *Processor) retireSessionLocked(context *Context) {
	delete(p.sessionExpiry, context)
	delete(p.senderContexts, context.senderContextFingerprint)
	p.retiredSessions[context.senderContextFingerprint] = struct{}{}
	p.retiredOrder = append(p.retiredOrder, context.senderContextFingerprint)
	if len(p.retiredOrder) > p.sessionLimit {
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

func (p *Processor) removeExpiredLocked(now time.Time) {
	for context := range p.sessionExpiry {
		if p.expiredLocked(context, now) {
			p.removeLocked(keyForContext(context), context)
		}
	}
}

// IsWellKnownEDHOC reports whether request is a POST to /.well-known/edhoc,
// the resource that carries EDHOC messages over CoAP (RFC 9528 Appendix
// A.2), without Proxy-Uri or Proxy-Scheme. It can be used as the
// ProcessorConfig PlaintextAllowlist; EDHOC through a forward proxy or at
// another resource needs an allowlist of its own.
func IsWellKnownEDHOC(request message.Message) bool {
	if request.Code != codes.POST {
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
