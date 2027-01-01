package writecontext

import (
	"context"
	"sync"

	"github.com/plgd-dev/go-coap/v3/internal/connctx"
)

type heldCancelKey struct{ connctx.MessageKey }

// heldCancel is a cancellation that waits for the writes that hold it.
type heldCancel struct {
	mu        sync.Mutex
	holds     int
	requested bool
	cancel    context.CancelFunc
}

func (h *heldCancel) request() {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.requested = true
	if h.holds == 0 {
		h.cancel()
	}
}

func (h *heldCancel) release() {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.holds--
	if h.holds == 0 && h.requested {
		h.cancel()
	}
}

// WithHeldCancel returns a copy of parent that ends with parent or once
// cancel is called, but not while a write of a message with the context, or
// one derived from it, holds it (see HoldCancel): cancel then takes effect
// when the last such write ends. The end of an exchange can so stop the
// exchange without interrupting a write that has already sent its message,
// e.g. a DTLS 1.3 write of pion/dtls/v4, which returns only after its
// handshake state machine has handled a record already on the wire; the
// interrupted write would fail, and close a DTLS server connection.
//
// A held write that hangs is so not ended by cancel, only by parent, the
// connection closing or a write timeout. This is intended: a write that is
// slow to return is better than closing a healthy connection.
// A hold is taken before the write waits for its turn to be sent; a write
// that gets its turn after cancel was called is not sent (see
// CancelRequested).
func WithHeldCancel(parent context.Context) (context.Context, context.CancelFunc) {
	ctx, cancel := context.WithCancel(parent)
	h := &heldCancel{cancel: cancel}
	return context.WithValue(ctx, heldCancelKey{}, h), h.request
}

// HoldCancel holds the cancel function of the nearest WithHeldCancel of ctx,
// if any, until the returned function is called; call it once the write that
// holds it has ended. A cancel already in effect is not undone: the write
// then sees the ended context and is not sent.
// Only the nearest WithHeldCancel is held: the cancel of an outer one that
// ctx is also derived from still takes effect at once.
func HoldCancel(ctx context.Context) func() {
	if ctx == nil {
		return func() {
			// Nothing is held.
		}
	}
	h, ok := ctx.Value(heldCancelKey{}).(*heldCancel)
	if !ok {
		return func() {
			// Nothing is held.
		}
	}
	h.mu.Lock()
	h.holds++
	h.mu.Unlock()
	return sync.OnceFunc(h.release)
}

// CancelRequested returns context.Canceled once the cancel function of the
// nearest WithHeldCancel of ctx was called, also while a held write keeps ctx
// alive, and nil otherwise. A write checks it when its turn to be sent comes:
// a message whose exchange ended while the write waited for its turn is then
// not sent, and a write already sending it is not interrupted.
func CancelRequested(ctx context.Context) error {
	if ctx == nil {
		return nil
	}
	h, ok := ctx.Value(heldCancelKey{}).(*heldCancel)
	if !ok {
		return nil
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.requested {
		return context.Canceled
	}
	return nil
}
