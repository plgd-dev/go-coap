// Package postwrite tells whether the handler of a request registered a
// callback that runs once the response is written (see
// responsewriter.AfterWrite).
package postwrite

import (
	"context"

	"github.com/plgd-dev/go-coap/v3/internal/connctx"
)

// Key is the context key of the Callbacks of a request.
type Key struct{ connctx.MessageKey }

// Callbacks are the callbacks to run after the response to a request is
// written.
type Callbacks interface {
	// Registered reports whether a callback is still to run.
	Registered() bool
}

// Registered reports whether a callback registered with ctx, the context
// of a request, is still to run.
func Registered(ctx context.Context) bool {
	if ctx == nil {
		return false
	}
	callbacks, ok := ctx.Value(Key{}).(Callbacks)
	return ok && callbacks.Registered()
}
