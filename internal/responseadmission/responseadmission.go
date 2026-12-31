// Package responseadmission lets the transport tell the writer of a message
// that the message was admitted: the transport authorized it and is about to
// write it, e.g. after OSCORE protected it rather than refusing it.
package responseadmission

import (
	"context"

	"github.com/plgd-dev/go-coap/v3/internal/connctx"
	"github.com/plgd-dev/go-coap/v3/message/codes"
	"github.com/plgd-dev/go-coap/v3/message/pool"
)

type (
	admitKey    struct{ connctx.MessageKey }
	announceKey struct{ connctx.MessageKey }
	protectKey  struct{ connctx.MessageKey }
	answerKey   struct{ connctx.MessageKey }
	otherKey    struct{ connctx.MessageKey }
)

// Announce tells the writer of resp, in its context, that the transport calls
// Admit for a response before it writes it. The transport would refuse resp for
// now if check, which the writer calls through Check, returns an error. It
// returns a function that restores the context of resp. It changes only a
// response.
func Announce(resp *pool.Message, check func() error) func() {
	ctx := resp.Context()
	if ctx == nil || !codes.IsResponseClassCode(resp.Code()) {
		return func() {
			// The context was not changed.
		}
	}
	resp.SetContext(context.WithValue(ctx, announceKey{}, check))
	return func() { resp.SetContext(ctx) }
}

// Announced reports whether the transport announced (see Announce) that it
// admits the message with ctx.
func Announced(ctx context.Context) bool {
	if ctx == nil {
		return false
	}
	_, announced := ctx.Value(announceKey{}).(func() error)
	return announced
}

// Check returns the error of the function that Announce set in ctx, if any.
// The writer of a response calls it once it has looked up what the response
// supersedes, e.g. the observation of its token and its transfer, and before
// it changes that: the token may have come to belong to a later request since
// the transport was called.
func Check(ctx context.Context) error {
	if ctx == nil {
		return nil
	}
	if check, ok := ctx.Value(announceKey{}).(func() error); ok && check != nil {
		return check()
	}
	return nil
}

// WithAdmit returns ctx with admit, which Admit calls for a message with the
// returned context. An error of admit tells that the blocks which follow the
// message are no longer available for the exchange it was written for.
func WithAdmit(ctx context.Context, admit func() error) context.Context {
	return context.WithValue(ctx, admitKey{}, admit)
}

// Admit calls the function that WithAdmit set in ctx, if any. A transport
// calls it once it lets the message with ctx be written, before writing it. A
// message that was protected is not written when Admit returns an error: it may
// be protected for a later registration than the one its blocks belonged to.
func Admit(ctx context.Context) error {
	if ctx == nil {
		return nil
	}
	if admit, ok := ctx.Value(admitKey{}).(func() error); ok {
		return admit()
	}
	return nil
}

// WithProtection returns ctx, that of a response, so that the transport never
// writes the response without protection: it protects it for the exchange of its
// token or refuses it.
func WithProtection(ctx context.Context) context.Context {
	return context.WithValue(ctx, protectKey{}, true)
}

// RequiresProtection reports whether WithProtection returned ctx.
func RequiresProtection(ctx context.Context) bool {
	if ctx == nil {
		return false
	}
	protect, _ := ctx.Value(protectKey{}).(bool)
	return protect
}

// WithAnswer returns ctx, that of a response which answers a request that waits
// for it, and is not a notification of an earlier observation with its token.
func WithAnswer(ctx context.Context) context.Context {
	return context.WithValue(ctx, answerKey{}, true)
}

// IsAnswer reports whether WithAnswer returned ctx.
func IsAnswer(ctx context.Context) bool {
	if ctx == nil {
		return false
	}
	answer, _ := ctx.Value(answerKey{}).(bool)
	return answer
}

// WithAnswerToOther is WithAnswer for a response whose request asks for
// something else than the observation with its token, if any: the observation
// goes on, also when the response has no Observe.
func WithAnswerToOther(ctx context.Context) context.Context {
	return context.WithValue(WithAnswer(ctx), otherKey{}, true)
}

// AnswersOther reports whether WithAnswerToOther returned ctx.
func AnswersOther(ctx context.Context) bool {
	if ctx == nil {
		return false
	}
	other, _ := ctx.Value(otherKey{}).(bool)
	return other
}
