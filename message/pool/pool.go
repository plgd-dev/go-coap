package pool

import (
	"context"
	"sync"
)

// Pool recycles released messages. It keeps at most maxNumMessages of them;
// a message released while the pool is full is left to the garbage collector.
type Pool struct {
	mutex sync.Mutex
	// messages holds the released messages, the last released on top. It
	// grows only as messages are released, up to maxNumMessages.
	messages             []*Message
	maxNumMessages       uint32
	maxMessageBufferSize uint16
}

// New creates a pool that keeps at most maxNumMessages released messages for
// reuse; 0 disables pooling. The pool allocates room for them only as they
// are released.
//
// The pool keeps the messages until they are acquired again, also when the
// load that released them is gone. Reset bounds what each of them holds: it
// drops the body, the decoded datagram, the option values and a marshal
// buffer larger than 1 KiB, so a kept message holds a few KiB at most. A
// marshal buffer it keeps may still contain bytes of the last message it
// carried. The list of kept messages also stays at its largest size, a
// pointer per message. Choose maxNumMessages for the memory the pool may
// keep.
//
// maxMessageBufferSize is not used.
func New(maxNumMessages uint32, maxMessageBufferSize uint16) *Pool {
	return &Pool{
		maxNumMessages:       maxNumMessages,
		maxMessageBufferSize: maxMessageBufferSize,
	}
}

// AcquireMessage returns an empty Message instance from Message pool.
//
// The returned Message instance may be passed to ReleaseMessage when it is
// no longer needed. This allows Message recycling, reduces GC pressure
// and usually improves performance.
func (p *Pool) AcquireMessage(ctx context.Context) *Message {
	r := p.pop()
	if r == nil {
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

// pop returns the last released message, or nil when the pool has none.
func (p *Pool) pop() *Message {
	p.mutex.Lock()
	defer p.mutex.Unlock()
	n := len(p.messages)
	if n == 0 {
		return nil
	}
	r := p.messages[n-1]
	p.messages[n-1] = nil
	p.messages = p.messages[:n-1]
	return r
}

// releaseMessage keeps req for reuse unless the pool is full. Unlike a
// sync.Pool, the pool never loses a message it took, so the number of kept
// messages is exact and needs no separate counter.
func (p *Pool) releaseMessage(req *Message) {
	if p.maxNumMessages == 0 {
		return
	}
	// Reset outside the lock; a message that finds the pool full is dropped.
	req.Reset()
	req.ctx = nil
	p.mutex.Lock()
	defer p.mutex.Unlock()
	if uint64(len(p.messages)) < uint64(p.maxNumMessages) {
		p.messages = append(p.messages, req)
	}
}
