// Package handshake bounds concurrent server-side TLS and DTLS handshakes.
package handshake

import (
	"context"
	"errors"
	"fmt"
	"net"
	"sync"
	"time"
)

const (
	// DefaultLimit is the default maximum number of pending handshakes.
	DefaultLimit = 1024
	// DefaultTimeout is the default TLS/DTLS handshake timeout.
	DefaultTimeout = 30 * time.Second

	// evictionGrace is how long Admit waits for a slot before it evicts one
	// more attempt. It doubles for each further one, so that one admission
	// evicts only a few attempts, however long they take to end.
	evictionGrace = 10 * time.Millisecond
)

// ErrTooManyPending indicates that a handshake was evicted to admit another.
var ErrTooManyPending = errors.New("too many pending handshakes")

// Conn is a connection that performs a context-aware handshake.
type Conn interface {
	net.Conn
	HandshakeContext(context.Context) error
}

// Pending tracks handshakes in admission order.
type Pending struct {
	mu          sync.Mutex
	first, last *Attempt
	count       uint64
	limit       uint64
	released    chan struct{}
}

// Attempt represents one admitted handshake and must be run exactly once.
type Attempt struct {
	pending    *Pending
	conn       Conn
	ctx        context.Context
	cancel     context.CancelCauseFunc
	closeOnce  sync.Once
	closed     chan struct{}
	prev, next *Attempt
	evicting   bool
}

// NewPending creates a tracker; a zero limit allows unlimited handshakes.
func NewPending(limit uint32) *Pending {
	return &Pending{limit: uint64(limit), released: make(chan struct{})}
}

// Admit registers conn or cancels and closes the oldest attempt. It waits for
// any slot to be released, and returns nil if ctx is canceled. An attempt that
// verifies a certificate ends only after that, so when no slot is released for
// a while, Admit evicts the next attempt too.
func (p *Pending) Admit(ctx context.Context, conn Conn) *Attempt {
	grace := evictionGrace
	for {
		p.mu.Lock()
		if ctx.Err() != nil {
			p.mu.Unlock()
			return nil
		}
		if p.limit == 0 || p.count < p.limit {
			handshakeCtx, cancel := context.WithCancelCause(ctx)
			a := &Attempt{pending: p, conn: conn, ctx: handshakeCtx, cancel: cancel, closed: make(chan struct{}), prev: p.last}
			if p.last == nil {
				p.first = a
			} else {
				p.last.next = a
			}
			p.last = a
			p.count++
			p.mu.Unlock()
			return a
		}
		p.first.evict()
		released := p.released
		p.mu.Unlock()
		select {
		case <-released:
		case <-time.After(grace):
			grace *= 2
			p.evictNext()
		case <-ctx.Done():
			return nil
		}
	}
}

// evictNext evicts the oldest attempt that is not evicted yet, if all slots are
// still taken.
func (p *Pending) evictNext() {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.count < p.limit {
		return
	}
	a := p.first
	for a != nil && a.evicting {
		a = a.next
	}
	if a != nil {
		a.evict()
	}
}

// evict cancels and closes the attempt once. The caller holds the lock of
// pending.
func (a *Attempt) evict() {
	if a.evicting {
		return
	}
	a.evicting = true
	a.cancel(ErrTooManyPending)
	a.startClose()
}

func (p *Pending) unlink(a *Attempt) {
	if a.prev == nil {
		p.first = a.next
	} else {
		a.prev.next = a.next
	}
	if a.next == nil {
		p.last = a.prev
	} else {
		a.next.prev = a.prev
	}
	p.count--
	close(p.released)
	p.released = make(chan struct{})
	a.cancel(nil)
}

func (a *Attempt) startClose() {
	a.closeOnce.Do(func() {
		go func() {
			_ = a.conn.Close()
			close(a.closed)
		}()
	})
}

func (p *Pending) remove(a *Attempt) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.unlink(a)
}

func (p *Pending) complete(ctx context.Context, a *Attempt) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	cause := context.Cause(ctx)
	if cause != nil {
		return cause
	}
	p.unlink(a)
	return nil
}

// Run performs the handshake and reports whether it succeeded. If not, it calls
// failed with the error, once conn is closed. The attempt keeps its slot until
// failed returns: the error may refer to what the peer sent, such as its
// certificate, and be long when formatted, so the limit covers that as well.
func (a *Attempt) Run(timeout time.Duration, failed func(error)) bool {
	if a == nil {
		failed(errors.New("nil handshake attempt"))
		return false
	}
	ctx := a.ctx
	cancel := func() {
		// No timeout context exists when timeout is disabled.
	}
	if timeout > 0 {
		ctx, cancel = context.WithTimeout(ctx, timeout)
	}
	err := a.conn.HandshakeContext(ctx)
	if err == nil {
		err = a.pending.complete(ctx, a)
	}
	cancel()
	if err == nil {
		return true
	}
	defer a.pending.remove(a)
	a.startClose()
	<-a.closed
	err = BoundMessage(err)
	if cause := context.Cause(a.ctx); errors.Is(cause, ErrTooManyPending) {
		if !errors.Is(err, ErrTooManyPending) {
			// Do not wrap cancellation or close errors: server callbacks filter them.
			err = fmt.Errorf("%w: %s", cause, err.Error())
		} else {
			err = cause
		}
	}
	failed(err)
	return false
}
