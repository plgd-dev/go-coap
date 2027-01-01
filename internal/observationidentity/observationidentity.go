// Package observationidentity tells the OSCORE identities of the peers of a
// connection apart, and keeps a response for the one it is written for, also
// when another one takes over its token.
package observationidentity

import (
	"bytes"
	"context"
	"errors"
	"fmt"

	"github.com/plgd-dev/go-coap/v3/internal/connctx"
	"github.com/plgd-dev/go-coap/v3/message"
	"github.com/plgd-dev/go-coap/v3/message/pool"
	"github.com/plgd-dev/go-coap/v3/net/oscore"
)

type requestArrivalContextKey struct{ connctx.MessageKey }

// WithRequestArrival returns ctx, that of a request or of the final
// notification that ends the observation the request registered, with the
// number of the request in the order of arrival on its connection, from 1. The
// Q-Block engine does not let a final notification that the connection
// protects for one registration end a later one.
func WithRequestArrival(ctx context.Context, arrival uint64) context.Context {
	return context.WithValue(ctx, requestArrivalContextKey{}, arrival)
}

// RequestArrival returns the number that WithRequestArrival set, or 0.
func RequestArrival(ctx context.Context) uint64 {
	if ctx == nil {
		return 0
	}
	arrival, _ := ctx.Value(requestArrivalContextKey{}).(uint64)
	return arrival
}

type firstPayloadContextKey struct{ connctx.MessageKey }

// WithFirstPayload returns ctx, that of the request that completed a Q-Block1
// body, for a request or response with the token of the first payload of the
// body, whose context is first. That payload names the observation of a
// registration or deregistration, so the connection protects what has its
// token for it, and its arrival is that of the registration.
func WithFirstPayload(ctx, first context.Context) context.Context {
	return context.WithValue(WithRequestArrival(ctx, RequestArrival(first)), firstPayloadContextKey{}, first)
}

// FirstPayload returns the context of the first payload that WithFirstPayload
// set, or nil.
func FirstPayload(ctx context.Context) context.Context {
	if ctx == nil {
		return nil
	}
	first, _ := ctx.Value(firstPayloadContextKey{}).(context.Context)
	return first
}

type repeatedAnswerContextKey struct{ connctx.MessageKey }

// WithRepeatedAnswer returns ctx, that of a payload of a Q-Block1 body that
// was answered already, for the same answer sent again to that payload, whose
// token does not name the observation of the body: the answer is protected for
// the payload, but registers no observation with its token.
func WithRepeatedAnswer(ctx context.Context) context.Context {
	return context.WithValue(ctx, repeatedAnswerContextKey{}, true)
}

// IsRepeatedAnswer reports whether WithRepeatedAnswer returned ctx.
func IsRepeatedAnswer(ctx context.Context) bool {
	if ctx == nil {
		return false
	}
	repeated, _ := ctx.Value(repeatedAnswerContextKey{}).(bool)
	return repeated
}

func sameRequestInfo(a, b oscore.RequestInfo) bool {
	return a.Protected == b.Protected && a.IDContextSet == b.IDContextSet &&
		bytes.Equal(a.RecipientID, b.RecipientID) && bytes.Equal(a.IDContext, b.IDContext)
}

// Same reports whether requests protected with a and b come from one OSCORE
// identity, as block-wise tells them apart: a peer that set up a new security
// context keeps its identity. A nil context, that of a request that was not
// protected, is the same as another nil one only.
func Same(a, b *oscore.Context) bool {
	if a == nil || b == nil {
		return a == b
	}
	return a == b || sameRequestInfo(a.RequestInfo(), b.RequestInfo())
}

// ErrAmbiguousToken reports that a response is not sent as its token came to
// belong to another request while it belonged to an observation or a waiting
// request: one of another OSCORE identity or for another resource. The
// application may still write responses for either, and the context of the
// response does not tell for which of them it is.
var ErrAmbiguousToken = errors.New("the token was used by different requests: write the response with the context of its request")

// Recipient is what a response is for: the OSCORE identity whose observation or
// waiting request had its token when the connection started to write it. The
// response is sent to no other one, whatever becomes of the token until it is
// written, e.g. while its body is read or between the payloads of a Q-Block
// body.
type Recipient struct {
	// Context is the security context of that request, or nil when the token
	// belonged to no protected exchange.
	Context *oscore.Context
	// Request is that request.
	Request Request
	// Err is the error with which the response is refused, as it was for
	// nobody then.
	Err error

	conn  any
	token string
}

type recipientContextKey struct{ connctx.MessageKey }

// WithRecipient returns ctx, that of a response with token being written on
// conn, with its recipient.
func WithRecipient(ctx context.Context, conn any, token message.Token, recipient Recipient) context.Context {
	recipient.conn, recipient.token = conn, string(token)
	return context.WithValue(ctx, recipientContextKey{}, recipient)
}

// RecipientOf returns the recipient that WithRecipient set for resp, if it is
// written on conn.
func RecipientOf(resp *pool.Message, conn any) (Recipient, bool) {
	if resp.Context() == nil {
		return Recipient{}, false
	}
	recipient, ok := resp.Context().Value(recipientContextKey{}).(Recipient)
	return recipient, ok && recipient.conn == conn && recipient.token == string(resp.Token())
}

// Check returns the error with which a response for the recipient is refused
// when its token belongs by now to the observation or waiting request of
// current, or, if that is nil, to none that the response is for.
func (r Recipient) Check(current *oscore.Context) error {
	switch {
	case r.Err != nil:
		return r.Err
	case current != nil && !Same(r.Context, current):
		return ErrAmbiguousToken
	case current == nil && r.Context != nil:
		// The record of the end may be gone already: the response must not be
		// taken for one to no protected request, which may be sent in plaintext.
		return fmt.Errorf("%w: the exchange of the response ended while it was written", oscore.ErrOSCORERequired)
	}
	return nil
}

// CheckRequest is Check that also refuses a response whose token belongs by now
// to a request of the same identity for another resource.
func (r Recipient) CheckRequest(current Request) error {
	if err := r.Check(current.Context); err != nil {
		return err
	}
	if r.Context != nil && !r.Request.Same(current) {
		return ErrAmbiguousToken
	}
	return nil
}

// Identities is a set of OSCORE identities, to tell whether it has another one
// than a given identity.
type Identities struct {
	first   *oscore.Context
	several bool
}

// Add adds the identity of securityContext, unless it is nil.
func (i *Identities) Add(securityContext *oscore.Context) {
	if i.first == nil {
		i.first = securityContext
		return
	}
	i.several = i.several || securityContext != nil && !Same(i.first, securityContext)
}

// Empty reports whether no identity was added.
func (i Identities) Empty() bool {
	return i.first == nil
}

// HasOther reports whether the set has another identity than that of
// securityContext.
func (i Identities) HasOther(securityContext *oscore.Context) bool {
	return i.several || i.first != nil && !Same(i.first, securityContext)
}
