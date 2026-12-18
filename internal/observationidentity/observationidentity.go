// Package observationidentity gives an Observe notification the OSCORE request
// metadata of its registration.
//
// An application notification written outside of a request handler lacks the
// metadata, so blockwise could not scope the notification, and the transfers
// it supersedes, to the identity of the observer.
package observationidentity

import (
	"github.com/plgd-dev/go-coap/v3/message"
	"github.com/plgd-dev/go-coap/v3/message/codes"
	"github.com/plgd-dev/go-coap/v3/message/pool"
	"github.com/plgd-dev/go-coap/v3/net/oscore"
)

func keepContext() {
	// The context was not changed, so there is nothing to restore.
}

// WithRequestInfo sets on resp the metadata of the request that registered
// the observation of its token, which registration returns. It returns a
// function that restores the context of resp.
//
// A response without Observe gets the metadata too: it ends the observation
// (RFC 7641 section 3.2), and blockwise forgets the registration of that
// identity.
func WithRequestInfo(resp *pool.Message, registration func(token message.Token) (*oscore.Context, bool)) func() {
	if resp.Code() < codes.Created || resp.Code() >= 192 {
		return keepContext
	}
	ctx := resp.Context()
	if _, ok := oscore.RequestInfoFromContext(ctx); ok {
		return keepContext
	}
	securityContext, ok := registration(resp.Token())
	if !ok || securityContext == nil {
		return keepContext
	}
	resp.SetContext(oscore.ContextWithRequestInfo(ctx, securityContext.RequestInfo()))
	return func() { resp.SetContext(ctx) }
}
