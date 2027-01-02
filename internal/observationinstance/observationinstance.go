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

import (
	"context"

	"github.com/plgd-dev/go-coap/v3/internal/connctx"
)

type instanceKey struct{ connctx.MessageKey }

type noObservationKey struct{ connctx.MessageKey }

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

// Do is the wait of a Do for the response to its request, as a block-wise
// continuation that fetches the rest of that response knows it. Returned
// reports whether the Do has returned; once it reports true it does so for
// good.
type Do interface {
	Returned() bool
}

// doBinding is the value of noObservationKey: the Do whose request a marked
// response answers.
type doBinding struct {
	do Do
}

// WithoutObservation returns ctx marked as that of a response to a request of
// do, a Do such as a deregistration, that a block-wise continuation fetched:
// it answers that request only. A handler delivers it to the Do that waits for
// it, and never to an observation, also not to a later one that reuses the
// token after the Do returned. The response is bound to do, not only to its
// token: once do returned, it is not delivered by its token either (see
// ReturnedDo), so a later Do that reuses the token does not take it.
func WithoutObservation(ctx context.Context, do Do) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	return context.WithValue(ctx, noObservationKey{}, doBinding{do: do})
}

// ForNoObservation reports whether ctx is marked by WithoutObservation.
func ForNoObservation(ctx context.Context) bool {
	if ctx == nil {
		return false
	}
	_, marked := ctx.Value(noObservationKey{}).(doBinding)
	return marked
}

// ReturnedDo reports whether ctx is marked by WithoutObservation for a Do that
// has returned. Such a response answers no request in flight: a handler that
// takes a response by its token checks it in the same step in which it takes
// the handler, under the lock that the Do holds to remove its own handler and
// a later Do holds to register one with the same token. A Do reports that it
// returned already before it removes its handler, as it stops waiting for the
// response, so a check that finds it not returned takes, if any, the handler
// of that Do, never one of a later Do. The token is not otherwise kept from a
// later Do until the earlier one returns: the entry of the block-wise layer
// that reserves it expires with the context of the request. A request that
// the transport sends without that layer, e.g. one with a Q-Block option in
// UDP, binds no response to its Do; an application that reuses a token still
// in use by such a request does not keep the token unique (RFC 7252 section
// 5.3.1).
func ReturnedDo(ctx context.Context) bool {
	if ctx == nil {
		return false
	}
	binding, _ := ctx.Value(noObservationKey{}).(doBinding)
	if binding.do != nil && binding.do.Returned() {
		return true
	}
	exchange, _ := ctx.Value(exchangeKey{}).(doBinding)
	return exchange.do != nil && exchange.do.Returned()
}

// ExpiringDo is a Do that may tell that the deadline of its request has
// passed. Expired reports what Returned will once a Do whose deadline has
// passed has returned as well: until the goroutine of the Do wakes up, it may
// still take a response, although the block-wise layer no longer has its
// request.
type ExpiringDo interface {
	Do
	Expired() bool
}

// ExpiredDo reports whether the Do of the exchange that ctx is marked with by
// WithExchange has expired (see ExpiringDo).
func ExpiredDo(ctx context.Context) bool {
	if ctx == nil {
		return false
	}
	exchange, _ := ctx.Value(exchangeKey{}).(doBinding)
	do, ok := exchange.do.(ExpiringDo)
	return ok && do.Expired()
}

// registrationAnswerKey is the key of the value set by WithRegistrationAnswer.
type registrationAnswerKey struct{ connctx.MessageKey }

// WithRegistrationAnswer returns ctx marked as that of a response that the
// transport verified as an answer to the registration of an observation, or to
// a block-wise continuation of such an answer, and not to a later request with
// its token, e.g. the deregistration that Cancel waits for. The mark only
// tells the two apart: unlike WithExchange, it does not tell whether the
// response still answers a request in flight.
func WithRegistrationAnswer(ctx context.Context) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	return context.WithValue(ctx, registrationAnswerKey{}, true)
}

// AnswersRegistration reports whether ctx is marked by WithRegistrationAnswer.
func AnswersRegistration(ctx context.Context) bool {
	if ctx == nil {
		return false
	}
	marked, _ := ctx.Value(registrationAnswerKey{}).(bool)
	return marked
}

// returnedDo is a Do that has returned.
type returnedDo struct{}

func (returnedDo) Returned() bool { return true }

// WithReturnedExchange returns ctx marked by WithExchange for a Do that has
// returned: the response answers no request in flight, even if its Do, which
// has expired, has not returned yet.
func WithReturnedExchange(ctx context.Context) context.Context {
	return WithExchange(ctx, returnedDo{})
}

// exchangeKey is the key of the value set by WithExchange.
type exchangeKey struct{ connctx.MessageKey }

// WithExchange returns ctx marked as that of a response verified with an
// exchange that the transport keeps verifiable after the request or the
// observation it belongs to ended at the client. do reports when that
// happened: from then on ReturnedDo reports true, and the response answers no
// request in flight, so a later Do or observation that reuses the token must
// not take it. Unlike WithoutObservation, the response is delivered as usual
// until then, also to an observation.
func WithExchange(ctx context.Context, do Do) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	return context.WithValue(ctx, exchangeKey{}, doBinding{do: do})
}

type registrationKey struct{ connctx.MessageKey }

// Registration is the wait of an Observe registration for its first
// response, which the block-wise layer ends when it refuses that response.
type Registration interface {
	// Fail ends the wait with err, if it still waits.
	Fail(err error)
	// Refuse ends the wait with err, the refusal of a notification, unless
	// the rest of another response is still fetched: that response may
	// complete the registration, so err, unless one is kept already, is kept
	// for the last EndFetch. It reports whether it kept err: false if the
	// wait ended or an earlier refusal is kept.
	Refuse(err error) bool
	// BeginFetch tells that the rest of a response that may complete the
	// registration is being fetched, and reports whether the wait counts it:
	// one that is unverified, so that anyone may have sent it, is not counted
	// once Refuse kept an error, or such responses could keep the
	// registration waiting for good. None is counted once the wait failed.
	BeginFetch(unverified bool) bool
	// EndFetch ends one BeginFetch that was counted, once that response was
	// delivered or will not be. The last one ends the wait with the refusal
	// kept by Refuse, if any and if it still waits. It neither blocks nor
	// calls the block-wise layer, so it may be called with a lock held.
	EndFetch()
	// Failed reports whether the wait failed, so that the observation gets no
	// notification.
	Failed() bool
}

// WithRegistration returns ctx with registration, the wait of an Observe
// registration for its first response. The observation handler of a
// connection sends a registration itself, not with a Do, so the block-wise
// layer that refuses the first response reaches the wait through the request
// of the observation, as a Do through its own request.
func WithRegistration(ctx context.Context, registration Registration) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	return context.WithValue(ctx, registrationKey{}, registration)
}

type registeredKey struct{}

// WithRegistered returns ctx marked as that of a request whose observation was
// registered: its wait for the first response succeeded.
func WithRegistered(ctx context.Context) context.Context {
	return context.WithValue(ctx, registeredKey{}, true)
}

// IsRegistered reports whether WithRegistered marked ctx.
func IsRegistered(ctx context.Context) bool {
	return ctx != nil && ctx.Value(registeredKey{}) != nil
}

// RegistrationOf returns the registration given to WithRegistration, or nil
// when ctx has none.
func RegistrationOf(ctx context.Context) Registration {
	if ctx == nil {
		return nil
	}
	registration, _ := ctx.Value(registrationKey{}).(Registration)
	return registration
}
