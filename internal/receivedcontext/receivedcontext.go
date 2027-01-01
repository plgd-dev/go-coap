// Package receivedcontext keeps what a transport stored in the context of a
// received message while the application has the message.
//
// A transport tells by the values of that context whether OSCORE verified the
// message, and with what the response to a request must be protected. A
// function that processes received messages, or a handler, may give the message
// another context. The missing values would then make a protected request look
// like a plaintext one, and an unprotected error like a verified one.
package receivedcontext

import (
	"context"

	"github.com/plgd-dev/go-coap/v3/internal/connctx"
	"github.com/plgd-dev/go-coap/v3/message/pool"
)

// snapshotKey is the key of the *snapshot that a context has the values of.
type snapshotKey struct{ connctx.MessageKey }

// snapshot is one state of the context of a received message.
type snapshot struct{ message *messageID }

// messageID identifies a received message by its address, so it must not be of
// size zero.
type messageID struct{ _ byte }

func snapshotOf(ctx context.Context) *snapshot {
	s, _ := ctx.Value(snapshotKey{}).(*snapshot)
	return s
}

func remember(ctx context.Context, msg *pool.Message, message *messageID) {
	ctx = context.WithValue(ctx, snapshotKey{}, &snapshot{message: message})
	msg.SetContext(ctx)
	msg.SetReceivedContext(ctx)
}

// Record remembers the context of msg, a received message, before the
// application gets it.
func Record(msg *pool.Message) {
	ctx := msg.Context()
	if ctx == nil {
		ctx = context.Background()
	}
	remember(ctx, msg, &messageID{})
}

// Update remembers the context that the transport gave msg since Record, e.g.
// once OSCORE verified it, which happens only after block-wise transfer for a
// message in outer blocks. It does nothing for a message that was not recorded.
func Update(msg *pool.Message) {
	if received := msg.ReceivedContext(); received != nil {
		remember(msg.Context(), msg, snapshotOf(received).message)
	}
}

// Adopt remembers the context of msg, a message that the transport built from
// received ones, e.g. from the blocks of a transfer, unless it was recorded or
// its context is not that of a recorded message.
func Adopt(msg *pool.Message) {
	if ctx := msg.Context(); ctx != nil && msg.ReceivedContext() == nil && snapshotOf(ctx) != nil {
		// A snapshot of its own: the transport may have added values since that
		// of the message whose context this is, e.g. once OSCORE verified the
		// reassembled one.
		remember(ctx, msg, snapshotOf(ctx).message)
	}
}

// Restore gives msg back the values of the remembered context, unless its
// context has them. The deadline and the cancellation of the context that the
// application set stay, and so do its other values, unless it is the context of
// another received message.
func Restore(msg *pool.Message) {
	received := msg.ReceivedContext()
	if received == nil {
		return
	}
	ctx := msg.Context()
	if ctx == nil {
		msg.SetContext(received)
		return
	}
	current, remembered := snapshotOf(ctx), snapshotOf(received)
	if current == remembered {
		return
	}
	// An earlier context of msg lacks what Update remembered since.
	ofAnotherMessage := current != nil && current.message != remembered.message
	msg.SetContext(restoredContext{applicationContext: ctx, received: received, ofAnotherMessage: ofAnotherMessage})
}

// applicationContext is the context that the application gave a message.
type applicationContext interface{ context.Context }

// restoredContext is applicationContext with the values of received.
type restoredContext struct {
	applicationContext
	received interface{ Value(key any) any }
	// ofAnotherMessage reports that applicationContext belongs to another
	// received message, whose values must not be taken for those of this one.
	// Then context.Cause does not tell the cause of applicationContext either.
	ofAnotherMessage bool
}

func (c restoredContext) Value(key any) any {
	if c.ofAnotherMessage || key == (snapshotKey{}) {
		// Also for a value that this message lacks: that of the other one
		// may tell that it is protected.
		return c.received.Value(key)
	}
	if value := c.applicationContext.Value(key); value != nil {
		return value
	}
	return c.received.Value(key)
}
