// Package otherexchange separates from the response to a request a message of
// another exchange, such as a notification, that a handler set in its place.
package otherexchange

import (
	"bytes"
	"context"
	"fmt"

	"github.com/plgd-dev/go-coap/v3/internal/responseadmission"
	"github.com/plgd-dev/go-coap/v3/message"
	"github.com/plgd-dev/go-coap/v3/message/codes"
	"github.com/plgd-dev/go-coap/v3/message/pool"
	"github.com/plgd-dev/go-coap/v3/net/oscore"
	"github.com/plgd-dev/go-coap/v3/net/responsewriter"
)

// Client is the connection that handles the request.
type Client interface {
	responsewriter.Client
	Context() context.Context
	AcquireMessage(ctx context.Context) *pool.Message
}

// Exchange is the exchange that a handler answers.
type Exchange struct {
	// request is that of the request the handler gets: for a Q-Block1 body
	// it may be the one of the first payload.
	request message.Token
	// response is that of the response the handler is given.
	response message.Token
	// protected tells that the request was protected with OSCORE.
	protected bool
}

// Of returns the exchange of r, protected with OSCORE or not, and of the
// response in w, before the handler gets them.
func Of[C Client](w *responsewriter.ResponseWriter[C], r *pool.Message, protected bool) Exchange {
	return Exchange{request: bytes.Clone(r.Token()), response: bytes.Clone(w.Message().Token()), protected: protected}
}

// Take returns the response that the handler set in w when it has neither
// token of exchange, and nil otherwise. In w, it leaves a response that no
// handler set, so that the request still waits for its answer. The caller writes
// the returned message to cc, as one written outside the handler, and releases
// it. Only the end of cc cancels its context, which keeps its values: the
// message may come from another connection.
//
// A response without a token is one whose token the handler did not set: it
// answers the request. Only to a plaintext request it does not while
// emptyProtected reports that a protected exchange has the empty token.
//
// The message that the handler of a protected request set may be the answer to
// that request with a wrong token, so its context tells the transport not to
// send it without protection (see responseadmission.WithProtection).
func Take[C Client](cc C, w *responsewriter.ResponseWriter[C], exchange Exchange, emptyProtected func() bool) *pool.Message {
	msg := w.Message()
	if !msg.IsModified() || !codes.IsResponseClassCode(msg.Code()) ||
		bytes.Equal(msg.Token(), exchange.request) || bytes.Equal(msg.Token(), exchange.response) {
		return nil
	}
	if len(msg.Token()) == 0 && (exchange.protected || !emptyProtected()) {
		return nil
	}
	unset := cc.AcquireMessage(cc.Context())
	unset.SetToken(exchange.response)
	w.Swap(unset)
	if w.MessageReplaced() {
		msg.SetControlMessage(nil)
	}
	ctx := cc.Context()
	if values := msg.Context(); values != nil {
		ctx = valuesContext{Context: ctx, values: context.WithoutCancel(values)}
	}
	if exchange.protected {
		ctx = responseadmission.WithProtection(ctx)
	}
	msg.SetContext(ctx)
	return msg
}

// Check returns an error for msg, which Take returned, when it must be
// protected but has the OSCORE option already: the transport would send it as it
// is, although nothing tells that it is protected for the exchange of its token.
func Check(msg *pool.Message) error {
	if responseadmission.RequiresProtection(msg.Context()) && msg.HasOption(message.OSCORE) {
		return fmt.Errorf("%w: the handler of a protected request set a response with token %v that has the OSCORE option", oscore.ErrOSCORERequired, msg.Token())
	}
	return nil
}

// valuesContext is a context with the values of another one too.
type valuesContext struct {
	context.Context
	values context.Context
}

func (c valuesContext) Value(key any) any {
	if value := c.values.Value(key); value != nil {
		return value
	}
	return c.Context.Value(key)
}
