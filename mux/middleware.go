package mux

import "slices"

// MiddlewareFunc is a function which receives an Handler and returns another Handler.
// Typically, the returned handler is a closure which does something with the ResponseWriter and Message passed
// to it, and then calls the handler passed as parameter to the MiddlewareFunc.
type MiddlewareFunc func(Handler) Handler

// Middleware allows MiddlewareFunc to implement the middleware interface.
func (mw MiddlewareFunc) Middleware(handler Handler) Handler {
	return mw(handler)
}

// Use appends a MiddlewareFunc to the chain. Middleware can be used to intercept or otherwise modify requests and/or responses, and are executed in the order that they are applied to the Router.
// Use is safe to call while the router serves requests; a request already
// being dispatched keeps the chain it started with.
//
// Middleware runs when the router handles a request. A request for a further
// block of a response usually does not get there, as it is answered from the
// response kept for the transfer. When none is kept, e.g. for a notification or
// once the transfer expired, a GET or DELETE for a further block is handled as a
// new request. So middleware that checks the Echo option sees only some of these
// requests, and clients should repeat the option in them. A check that must see
// every message belongs in options.WithProcessReceivedMessageFunc; see
// docs/udp/udp.md.
func (r *Router) Use(mwf ...MiddlewareFunc) {
	r.m.Lock()
	defer r.m.Unlock()
	// Defensive: a request being dispatched holds the previous slice; keep it
	// immutable even if the chain is ever shortened.
	r.middlewares = append(slices.Clip(r.middlewares), mwf...)
}
