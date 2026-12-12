package writecontext

import (
	"context"
	"errors"
	"fmt"
	"net"
	"sync"
	"time"

	"github.com/plgd-dev/go-coap/v3/pkg/sync/atomic"
)

// ErrWriteTimeout identifies expiration of the configured write timeout: the
// server WriteTimeout, or the bound of a client Ping write.
var ErrWriteTimeout = fmt.Errorf("write timeout: %w", context.DeadlineExceeded)

// ErrFrameTimeout identifies a started frame that did not complete within
// the frame completion timeout after its exchange ended.
var ErrFrameTimeout = fmt.Errorf("frame completion timeout: %w", context.DeadlineExceeded)

// DefaultFrameCompletionTimeout bounds how long a started frame is still
// written after its exchange ended.
const DefaultFrameCompletionTimeout = 5 * time.Second

var frameCompletionTimeout = atomic.NewDuration(DefaultFrameCompletionTimeout)

// SetFrameCompletionTimeout sets the frame completion timeout of frames
// started later and returns the previous value. Tests use it to shorten the
// timeout.
func SetFrameCompletionTimeout(timeout time.Duration) time.Duration {
	previous := frameCompletionTimeout.Load()
	frameCompletionTimeout.Store(timeout)
	return previous
}

type requestDeadline struct {
	context.Context
	request       context.Context
	frame         context.Context
	timeout       time.Duration
	cancellation  *cancellation
	cancelRequest func()
}

// frameContext bounds a frame write that has started; see Frame.
type frameContext struct {
	context.Context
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
	frame, cancelFrame := context.WithCancelCause(context.WithoutCancel(request))
	if closeCtx.Err() != nil {
		cancelFrame(net.ErrClosed)
	}
	stop := context.AfterFunc(closeCtx, func() {
		cancellation.cancelWith(context.Canceled, net.ErrClosed)
		cancelFrame(net.ErrClosed)
	})
	if timeout > 0 {
		timedCtx, timedCancel := context.WithTimeoutCause(ctx, timeout, ErrWriteTimeout)
		return requestDeadline{
			Context: timedCtx, request: request, frame: frame, timeout: timeout,
			cancellation: cancellation, cancelRequest: cancelRequest,
		}, func() {
			stopRequest()
			stop()
			cancellation.cancelWith(context.Canceled, context.Canceled)
			timedCancel()
			cancelFrame(context.Canceled)
		}
	}
	return requestDeadline{
		Context: ctx, request: request, frame: frame,
		cancellation: cancellation, cancelRequest: cancelRequest,
	}, func() {
		stopRequest()
		stop()
		cancellation.cancelWith(context.Canceled, context.Canceled)
		cancelFrame(context.Canceled)
	}
}

// Frame starts the bounds of a frame write for a context created by New and
// returns them with true; call stop when the write ends. A frame whose bytes
// have reached the stream must be completed, because RFC 8323 has no way to
// abort a message, so the end of the exchange does not end the frame at once.
// The frame ends with the session close, with the write timeout counted from
// this call rather than from New, and with the frame completion timeout counted
// from the end of the exchange, so that a peer that stops reading cannot hold
// the write forever when no write timeout is set. Any other context is
// returned unchanged, with false.
func Frame(ctx context.Context) (frame context.Context, stop func(), ok bool) {
	c, ok := ctx.(requestDeadline)
	if !ok {
		return ctx, func() {
			// Nothing was started.
		}, false
	}
	frame, cancelTimeout := c.frame, context.CancelFunc(func() {
		// No write timeout.
	})
	if c.timeout > 0 {
		frame, cancelTimeout = context.WithTimeoutCause(frame, c.timeout, ErrWriteTimeout)
	}
	frame, cancelFrame := context.WithCancelCause(frame)
	grace := frameCompletionTimeout.Load()
	var mu sync.Mutex
	var timer *time.Timer
	stopped := false
	stopExchange := context.AfterFunc(ctx, func() {
		mu.Lock()
		defer mu.Unlock()
		if !stopped {
			timer = time.AfterFunc(grace, func() { cancelFrame(ErrFrameTimeout) })
		}
	})
	return frameContext{frame}, func() {
		stopExchange()
		mu.Lock()
		stopped = true
		if timer != nil {
			timer.Stop()
		}
		mu.Unlock()
		cancelFrame(context.Canceled)
		cancelTimeout()
	}, true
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
	if f, isFrame := ctx.(frameContext); isFrame {
		// This deadline belongs to the standard-library timer created by Frame.
		<-f.Done()
		return errors.Join(f.Err(), context.Cause(f))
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
