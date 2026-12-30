package oscore

import (
	"context"
	"errors"
	"fmt"

	"github.com/plgd-dev/go-coap/v3/internal/oscoreregistration"
	"github.com/plgd-dev/go-coap/v3/message"
)

// ErrEDHOCMessage3InFlight is wrapped by EDHOCMessage3InFlightError.
var ErrEDHOCMessage3InFlight = errors.New("OSCORE: the request that carries the EDHOC message_3 of the context is not answered yet")

// EDHOCMessage3InFlightError rejects a request protected with a context whose
// EDHOC message_3 another request carries, until that request is answered:
// sent before it, the request could reach the server before the server has
// the context (RFC 9668, Section 3.2.1). Done is closed once the request
// that carries message_3 is answered, not sent, or abandoned; the request can
// then be protected again. ProtectRequestWithContextWhenReady waits for it.
type EDHOCMessage3InFlightError struct {
	done    <-chan struct{}
	context *Context
}

func (e *EDHOCMessage3InFlightError) Error() string { return ErrEDHOCMessage3InFlight.Error() }

func (e *EDHOCMessage3InFlightError) Unwrap() error { return ErrEDHOCMessage3InFlight }

// Done is closed once the request that carries message_3 is answered, not
// sent, or abandoned.
func (e *EDHOCMessage3InFlightError) Done() <-chan struct{} { return e.done }

// EDHOCMessage3Wait configures how ProtectRequestWithContextWhenReady waits
// for the request that carries the EDHOC message_3 of a context, and how it
// checks the context it selected.
type EDHOCMessage3Wait struct {
	// Done, when closed, ends the wait, as the end of its ctx does, such as
	// when the connection that would send the request closes.
	Done <-chan struct{}
	// BeforeWait, if set, is called before the request waits, and the
	// function it returns once the wait ends. A transport hands over the loop
	// that reads its received messages there, as the answer the request
	// waits for may be read by it.
	BeforeWait func() (afterWait func())
	// CheckContext, if set, is called with the context selected for the
	// request before the request is protected with it, again after each wait.
	// Its error refuses the request, which then uses no sender sequence number
	// of the context and does not take its EDHOC message_3. It is not called
	// for a request that is sent without OSCORE.
	CheckContext func(selected *Context) error
}

// ProtectRequestWithContextWhenReady is ProtectRequestWithContext that, while
// another request carries the EDHOC message_3 of the selected context and is
// not answered (EDHOCMessage3InFlightError), waits for it, or until ctx ends
// or wait.Done is closed. A nil ctx waits until the request is answered.
// wait.CheckContext can refuse the selected context.
//
// After the wait, a configured OutgoingContextSelector chooses the context
// again; without one, the request is protected only with the context
// selected before the wait, and fails with ErrNoSecurityContext if that
// context is no longer live.
//
// The deregistration of an observation, as the UDP and TCP clients send it, is
// protected only with the context that protected the registration, and fails
// with ErrNoSecurityContext if that context is no longer live. Neither the
// OutgoingContextSelector nor the PlaintextAllowlist is asked for it.
func (p *Processor) ProtectRequestWithContextWhenReady(ctx context.Context, request message.Message, wait EDHOCMessage3Wait) (message.Message, *Context, Exchange, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	protect := p.protectRequestWithContext
	pinned, deregistration := oscoreregistration.SecurityContext(ctx).(*Context)
	if deregistration {
		protect = p.protectRequestWithLiveContext
	}
	for {
		protected, selected, exchange, err := protect(request, pinned, wait.CheckContext)
		var inFlight *EDHOCMessage3InFlightError
		if !errors.As(err, &inFlight) {
			return protected, selected, exchange, err
		}
		if err = waitEDHOCMessage3(ctx, inFlight, wait); err != nil {
			return message.Message{}, nil, Exchange{}, err
		}
		// The request was selected for this context. While it waited, the
		// context may have been removed or expired, leaving only another
		// peer's context, which must not protect it.
		pinned = inFlight.context
	}
}

// waitEDHOCMessage3 waits until the request inFlight waits for is answered,
// ctx ends or wait.Done is closed; it returns an error in the last two cases.
func waitEDHOCMessage3(ctx context.Context, inFlight *EDHOCMessage3InFlightError, wait EDHOCMessage3Wait) error {
	if wait.BeforeWait != nil {
		afterWait := wait.BeforeWait()
		defer afterWait()
	}
	select {
	case <-inFlight.done:
		return nil
	case <-ctx.Done():
		return fmt.Errorf("%w: %w", inFlight, ctx.Err())
	case <-wait.Done:
		return fmt.Errorf("%w: the wait ended", inFlight)
	}
}

// edhocMessage3InFlight returns the error for a request protected with c
// while the request that took its EDHOC message_3 is not answered, or nil.
func (c *Context) edhocMessage3InFlight() error {
	if done := c.edhocMessage3Busy.Load(); done != nil {
		return &EDHOCMessage3InFlightError{done: *done, context: c}
	}
	return nil
}

// takeEDHOCMessage3Locked takes the pending message_3 of c and marks it in
// flight until endEDHOCMessage3Wait ends the wait it returns.
// c.edhocMessage3Mu must be held.
func (c *Context) takeEDHOCMessage3Locked() ([]byte, chan struct{}) {
	message3 := c.edhocMessage3.Swap(nil)
	if message3 == nil {
		return nil, nil
	}
	done := make(chan struct{})
	c.edhocMessage3Done = done
	var ro <-chan struct{} = done
	c.edhocMessage3Busy.Store(&ro)
	return *message3, done
}

// endEDHOCMessage3Wait records that the request that took the EDHOC
// message_3 of c with wait was answered, not sent, or abandoned: requests
// protected with c are no longer held back. A wait that has already ended is
// left alone, so that a late call does not end the wait for a request that
// took message_3 after it was given back. A nil wait ends any, as the peer
// has shown that it holds the context.
func (c *Context) endEDHOCMessage3Wait(wait chan struct{}) {
	if c.edhocMessage3Busy.Load() == nil {
		// Busy is set only under edhocMessage3Mu by a request that took
		// message_3, which happens before any answer to it.
		return
	}
	c.edhocMessage3Mu.Lock()
	defer c.edhocMessage3Mu.Unlock()
	c.endEDHOCMessage3WaitLocked(wait)
}

// endEDHOCMessage3WaitLocked is endEDHOCMessage3Wait with edhocMessage3Mu
// held.
func (c *Context) endEDHOCMessage3WaitLocked(wait chan struct{}) {
	if c.edhocMessage3Done == nil || wait != nil && wait != c.edhocMessage3Done {
		return
	}
	close(c.edhocMessage3Done)
	c.edhocMessage3Done = nil
	c.edhocMessage3Busy.Store(nil)
	for _, stop := range c.edhocMessage3Stops {
		stop()
	}
	c.edhocMessage3Stops = nil
}

// giveBackEDHOCMessage3 makes message3, which a request took with wait but
// did not send, pending again for the next request, and ends the wait for
// it, in one step under edhocMessage3Mu, so that no request sees neither.
func (c *Context) giveBackEDHOCMessage3(message3 []byte, wait chan struct{}) {
	c.edhocMessage3Mu.Lock()
	defer c.edhocMessage3Mu.Unlock()
	c.edhocMessage3.CompareAndSwap(nil, &message3)
	c.endEDHOCMessage3WaitLocked(wait)
}

// AbandonWhenDone calls Abandoned once ctx ends, if the request of e carried
// the EDHOC message_3 of its context, so that requests held back until it is
// answered do not wait longer than the request does. A transport calls it with
// the context of the request it sends.
//
// The callback may run before a write of the request that fails unsent gives
// message_3 back, and so release waiters early; see Abandoned for why that is
// accepted.
//
// The callback is unregistered once the wait for the request ends, so a
// long-lived ctx, such as that of a connection, keeps no request that has
// ended.
func (e Exchange) AbandonWhenDone(ctx context.Context) {
	if ctx == nil || ctx.Done() == nil {
		return
	}
	wait, carried := e.edhocMessage3Wait()
	if !carried {
		return
	}
	c := e.responseState.context
	c.edhocMessage3Mu.Lock()
	defer c.edhocMessage3Mu.Unlock()
	if c.edhocMessage3Done != wait {
		// The wait has already ended.
		return
	}
	// AfterFunc runs the callback in a goroutine of its own, also when ctx
	// has already ended, so it does not take edhocMessage3Mu here.
	c.edhocMessage3Stops = append(c.edhocMessage3Stops, context.AfterFunc(ctx, e.Abandoned))
}

// CarriesEDHOCMessage3 reports whether the request of e carried the EDHOC
// message_3 of its context, and so holds back other requests until it is
// answered, not sent, or abandoned.
func (e Exchange) CarriesEDHOCMessage3() bool {
	return e.carriedEDHOCMessage3()
}
