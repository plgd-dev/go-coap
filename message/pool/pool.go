package pool

import (
	"context"
)

// Pool recycles released messages. It keeps at most maxNumMessages of them;
// a message released while the pool is full is left to the garbage collector.
type Pool struct {
	// messages holds the released messages. It is nil when maxNumMessages is
	// 0, so the pool keeps none.
	messages             chan *Message
	maxNumMessages       uint32
	maxMessageBufferSize uint16
}

// New creates a pool that keeps at most maxNumMessages released messages for
// reuse; 0 disables pooling. The pool holds on to the messages it keeps until
// they are acquired again.
func New(maxNumMessages uint32, maxMessageBufferSize uint16) *Pool {
	p := &Pool{
		maxNumMessages:       maxNumMessages,
		maxMessageBufferSize: maxMessageBufferSize,
	}
	if maxNumMessages > 0 {
		p.messages = make(chan *Message, maxNumMessages)
	}
	return p
}

// AcquireMessage returns an empty Message instance from Message pool.
//
// The returned Message instance may be passed to ReleaseMessage when it is
// no longer needed. This allows Message recycling, reduces GC pressure
// and usually improves performance.
func (p *Pool) AcquireMessage(ctx context.Context) *Message {
	var r *Message
	select {
	case r = <-p.messages:
	default:
		return NewMessage(ctx)
	}
	r.ctx = ctx
	r.hijacked.Store(false)
	// Pooled messages have an odd (released) state. Advance to the next
	// even state only after initializing the new acquisition.
	r.lifetime.Add(1)
	return r
}

// ReleaseMessage returns req acquired via AcquireMessage to Message pool.
//
// It is forbidden to call any method of req after returning it to Message
// pool. Data obtained from req before, such as the slice returned by Options,
// an option value or the reader returned by Body, may still be used: the pool
// never writes to it again. Token returns a copy, which is the caller's. The bytes returned by
// MarshalWithEncoder are the exception and must not be used.
func (p *Pool) ReleaseMessage(req *Message) {
	state := req.lifetime.Load()
	if state&1 != 0 || !req.lifetime.CompareAndSwap(state, state|1) {
		return
	}
	p.releaseMessage(req)
}

// ReleaseMessageIfNotHijacked releases only the captured acquisition, provided
// its handler did not transfer ownership. It is safe after an owner has released
// the message, even if the pool has subsequently reused it.
func (p *Pool) ReleaseMessageIfNotHijacked(req *Message, generation uint64) {
	state := generation << 1
	if req.IsHijacked() || !req.lifetime.CompareAndSwap(state, state|1) {
		return
	}
	p.releaseMessage(req)
}

// releaseMessage keeps req for reuse unless the pool is full. Unlike a
// sync.Pool, the bounded list never loses a message it took, so the number
// of kept messages cannot drift from the messages that can be acquired.
func (p *Pool) releaseMessage(req *Message) {
	if len(p.messages) == cap(p.messages) {
		return
	}
	req.Reset()
	req.ctx = nil
	select {
	case p.messages <- req:
	default:
		// Another release filled the pool meanwhile.
	}
}
