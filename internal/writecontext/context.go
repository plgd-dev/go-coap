package writecontext

import (
	"context"
	"errors"
	"fmt"
	"net"
	"sync"
	"time"
)

// ErrWriteTimeout identifies expiration of the configured server write timeout.
var ErrWriteTimeout = fmt.Errorf("server write timeout: %w", context.DeadlineExceeded)

type requestDeadline struct {
	context.Context
	request       context.Context
	cancellation  *cancellation
	cancelRequest func()
}

type cancellation struct {
	mu     sync.Mutex
	err    error
	cancel context.CancelCauseFunc
}

func (c *cancellation) cancelWith(err, cause error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.err == nil {
		// Record the winning error before cancellation makes it observable.
		c.err = err
		c.cancel(cause)
	}
}

func (c requestDeadline) Deadline() (time.Time, bool) {
	requestDeadline, hasRequest := c.request.Deadline()
	deadline, hasDeadline := c.Context.Deadline()
	if hasRequest && (!hasDeadline || requestDeadline.Before(deadline)) {
		return requestDeadline, true
	}
	return deadline, hasDeadline
}

func (c requestDeadline) Err() error {
	err := c.Context.Err()
	if err == context.Canceled {
		c.cancellation.mu.Lock()
		err = c.cancellation.err
		c.cancellation.mu.Unlock()
	}
	return err
}

// New returns a context canceled with the request, session close, or timeout.
func New(ctx, closeCtx context.Context, timeout time.Duration) (context.Context, func()) {
	request := ctx
	ctx, cancel := context.WithCancelCause(context.WithoutCancel(request))
	cancellation := &cancellation{cancel: cancel}
	cancelRequest := func() {
		if closeCtx.Err() != nil {
			cancellation.cancelWith(context.Canceled, net.ErrClosed)
		} else {
			cancellation.cancelWith(request.Err(), context.Cause(request))
		}
	}
	stopRequest := context.AfterFunc(request, cancelRequest)
	if closeCtx.Err() != nil {
		cancellation.cancelWith(context.Canceled, net.ErrClosed)
	} else if request.Err() != nil {
		cancelRequest()
	}
	stop := context.AfterFunc(closeCtx, func() { cancellation.cancelWith(context.Canceled, net.ErrClosed) })
	if timeout > 0 {
		timedCtx, timedCancel := context.WithTimeoutCause(ctx, timeout, ErrWriteTimeout)
		return requestDeadline{Context: timedCtx, request: request, cancellation: cancellation, cancelRequest: cancelRequest}, func() {
			stopRequest()
			stop()
			cancellation.cancelWith(context.Canceled, context.Canceled)
			timedCancel()
		}
	}
	return requestDeadline{Context: ctx, request: request, cancellation: cancellation, cancelRequest: cancelRequest}, func() {
		stopRequest()
		stop()
		cancellation.cancelWith(context.Canceled, context.Canceled)
	}
}

// Error joins a context's cancellation and cause, preserving both identities.
// An expired external deadline is reported without waiting for its cancellation.
func Error(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return errors.Join(err, context.Cause(ctx))
	}
	deadline, ok := ctx.Deadline()
	if !ok || time.Now().Before(deadline) {
		return nil
	}
	if err := ctx.Err(); err != nil {
		return errors.Join(err, context.Cause(ctx))
	}
	c, ok := ctx.(requestDeadline)
	if !ok {
		return context.DeadlineExceeded
	}
	// This deadline belongs to the standard-library timer created by New.
	if timeout, ok := c.Context.Deadline(); ok && !time.Now().Before(timeout) {
		<-c.Done()
		return errors.Join(c.Err(), context.Cause(c))
	}
	err := Error(c.request)
	if c.request.Err() != nil {
		c.cancelRequest()
		return errors.Join(c.Err(), context.Cause(c))
	}
	if err != nil {
		return err
	}
	return context.DeadlineExceeded
}

// ExchangeEnded reports whether err comes only from ctx, the context of the
// exchange a request was written for, having been canceled or having passed
// its deadline. A deadline that has passed counts before the context's own
// timer cancels it, because Error reports it in that window too. A server
// write timeout also wraps context.DeadlineExceeded but means the transport
// could not be written, so it never counts.
func ExchangeEnded(ctx context.Context, err error) bool {
	if ctx == nil || err == nil || errors.Is(err, ErrWriteTimeout) {
		return false
	}
	if ctx.Err() != nil {
		return errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded)
	}
	deadline, ok := ctx.Deadline()
	return ok && !time.Now().Before(deadline) && errors.Is(err, context.DeadlineExceeded)
}
