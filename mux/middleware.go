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
func (r *Router) Use(mwf ...MiddlewareFunc) {
	r.m.Lock()
	defer r.m.Unlock()
	// Defensive: a request being dispatched holds the previous slice; keep it
	// immutable even if the chain is ever shortened.
	r.middlewares = append(slices.Clip(r.middlewares), mwf...)
}
