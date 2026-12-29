// Package oscoreregistration binds the deregistration of an observation to the
// OSCORE security context that protected its registration.
//
// A server matches a deregistration (RFC 7641 section 3.6) to the observation
// of the client that registered it, which over OSCORE is the client of the
// security context. A deregistration of a protected registration is therefore
// not protected as a request of its own: another context would not end the
// observation, or would use the keys of another peer, and without OSCORE it
// would show what the registration protects. The observation keeps the context
// in a Record, and its deregistration carries it in its context.Context, so
// that every message made from the deregistration, such as its blocks, is
// protected with it.
//
// Security contexts are passed as any, as the oscore package imports this one.
package oscoreregistration

import (
	"context"
	"sync"
)

// Record holds the security context of the registration of an observation. The
// observation embeds it; it has no exported method, so that it adds nothing to
// the methods of the observation. The zero value records no context.
type Record struct {
	mutex sync.Mutex
	// newest is the newest protected registration, or nil.
	newest *registration
	// accepted is set once the server accepted a registration.
	accepted bool
}

type registration struct {
	securityContext any
	// previous is what was recorded before this registration, until it is
	// known whether this one was sent.
	previous *registration
	// notSent is set once it is known that the registration was not sent.
	notSent bool
}

func (r *Record) record() *Record { return r }

type recorder interface{ record() *Record }

func keep(bool) {
	// Nothing to restore.
}

// Protected records that a registration of observation, the first one or one
// that refreshes it, is sent protected with securityContext. Nothing is
// recorded for an observation without a Record, also nil. Call the returned
// function once it is known whether the registration was sent, or may have been.
// When neither it nor any later one was sent, it restores what was recorded
// before it, without the registrations that were not sent either. That is no
// context when the server accepted a plaintext registration. While no
// registration was accepted, the context of the first one is kept instead: the
// caller may still send a deregistration, which must not go without OSCORE.
func Protected(observation, securityContext any) (settled func(sent bool)) {
	o, ok := observation.(recorder)
	if !ok {
		return keep
	}
	r := o.record()
	r.mutex.Lock()
	defer r.mutex.Unlock()
	current := &registration{securityContext: securityContext, previous: r.newest}
	r.newest = current
	return func(sent bool) { r.settle(current, sent) }
}

func (r *Record) settle(current *registration, sent bool) {
	r.mutex.Lock()
	defer r.mutex.Unlock()
	if sent {
		// It is never undone, so what was recorded before it can go.
		current.previous = nil
		return
	}
	current.notSent = true
	r.skipNotSentLocked()
}

// skipNotSentLocked is called with mutex held: it restores the newest
// registration that was sent, or still may be, as Protected describes.
func (r *Record) skipNotSentLocked() {
	for r.newest != nil && r.newest.notSent && (r.newest.previous != nil || r.accepted) {
		r.newest = r.newest.previous
	}
}

// Accepted records that the server accepted a registration of the observation
// that embeds r. When it accepted a plaintext one, a protected refresh that was
// not sent before leaves no context.
func Accepted(r *Record) {
	r.mutex.Lock()
	defer r.mutex.Unlock()
	r.accepted = true
	r.skipNotSentLocked()
}

type securityContextKey struct{}

// ForDeregistration returns ctx for a deregistration of the observation that
// embeds r: with the security context of its newest registration, or unchanged
// when no registration was protected.
func ForDeregistration(ctx context.Context, r *Record) context.Context {
	r.mutex.Lock()
	defer r.mutex.Unlock()
	if r.newest == nil {
		return ctx
	}
	return with(ctx, r.newest.securityContext)
}

// Copy returns dst with the security context that ForDeregistration put in
// src, if any.
func Copy(dst, src context.Context) context.Context {
	return with(dst, SecurityContext(src))
}

func with(ctx context.Context, securityContext any) context.Context {
	if securityContext == nil {
		return ctx
	}
	if ctx == nil {
		ctx = context.Background()
	}
	return context.WithValue(ctx, securityContextKey{}, securityContext)
}

// SecurityContext returns the security context that must protect a request
// with ctx, or nil when ctx is not that of a deregistration of a protected
// registration.
func SecurityContext(ctx context.Context) any {
	if ctx == nil {
		return nil
	}
	return ctx.Value(securityContextKey{})
}
