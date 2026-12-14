// Package observationinstance binds a message to the observation it belongs
// to, not only to its token.
//
// A notification sent in Block2 blocks is fetched with a continuation request
// of its own token (RFC 7959 section 2.6), and its representation is then
// delivered with the observation token. An observation that ends frees its
// token, and a later observation may reuse it: binding the request and the
// representation to the observation instance keeps the representation from
// being delivered to that later observation.
package observationinstance

import "context"

type instanceKey struct{}

// With returns ctx bound to the observation instance. instance must be
// comparable, such as a pointer to the observation.
func With(ctx context.Context, instance any) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	return context.WithValue(ctx, instanceKey{}, instance)
}

// From returns the observation instance ctx is bound to, if any.
func From(ctx context.Context) (any, bool) {
	if ctx == nil {
		return nil, false
	}
	instance := ctx.Value(instanceKey{})
	return instance, instance != nil
}

// Ended reports whether instance, an observation instance as From returns it,
// has ended: it implements Canceled, as an observation does, and that reports
// true. An instance that cannot tell has not ended.
func Ended(instance any) bool {
	canceler, ok := instance.(interface{ Canceled() bool })
	return ok && canceler.Canceled()
}
