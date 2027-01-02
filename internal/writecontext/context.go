package writecontext

import (
	"context"
	"errors"
	"fmt"
	"net"
	"runtime"
	"slices"
	"sync"
	"time"

	"github.com/plgd-dev/go-coap/v3/internal/requestnotsent"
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

// atomicStreams makes every stream atomic: a started write on it is not
// resumed after an interruption, and its failure closes the connection. On
// Windows a canceled overlapped send may report no bytes for data it has sent,
// and a wrapper of a socket cannot be told from a stream that is not one, so
// all streams are atomic there.
var atomicStreams = atomic.NewBool(runtime.GOOS == "windows")

// AtomicStreams reports whether every stream is atomic; see atomicStreams.
func AtomicStreams() bool {
	return atomicStreams.Load()
}

// SetAtomicStreams sets whether streams created later are all atomic and
// returns the previous value. Tests whose fake transports report exactly the
// bytes they write use it to resume their writes on Windows too.
func SetAtomicStreams(enabled bool) bool {
	return atomicStreams.Swap(enabled)
}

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
	request context.Context
	// session returns the context that ends with the session; a function
	// keeps no context field beside the request.
	session       func() context.Context
	timeout       time.Duration
	cancellation  *cancellation
	cancelRequest func()
	// parent is the context of New that a context of Frame was started
	// from; its end other than by its timeout ends this context too.
	parent *requestDeadline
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
	var deadline time.Time
	if timeout > 0 {
		deadline = time.Now().Add(timeout)
	}
	return newWithDeadline(ctx, closeCtx, timeout, deadline)
}

// newWithDeadline is New with the write timeout ending at deadline; a zero
// deadline means no write timeout.
func newWithDeadline(request, closeCtx context.Context, timeout time.Duration, deadline time.Time) (requestDeadline, func()) {
	ctx, cancel := context.WithCancelCause(context.WithoutCancel(request))
	cancellation := &cancellation{cancel: cancel}
	cancelRequest := func() {
		if closeCtx.Err() != nil {
			cancellation.cancelWith(context.Canceled, net.ErrClosed)
		} else {
			cancellation.cancelWith(request.Err(), requestCause(request))
		}
	}
	stopRequest := context.AfterFunc(request, cancelRequest)
	if closeCtx.Err() != nil {
		cancellation.cancelWith(context.Canceled, net.ErrClosed)
	} else if request.Err() != nil {
		cancelRequest()
	}
	stop := context.AfterFunc(closeCtx, func() { cancellation.cancelWith(context.Canceled, net.ErrClosed) })
	session := func() context.Context { return closeCtx }
	if !deadline.IsZero() {
		timedCtx, timedCancel := context.WithDeadlineCause(ctx, deadline, ErrWriteTimeout)
		return requestDeadline{
			Context: timedCtx, request: request, session: session, timeout: timeout,
			cancellation: cancellation, cancelRequest: cancelRequest,
		}, func() {
			stopRequest()
			stop()
			cancellation.cancelWith(context.Canceled, context.Canceled)
			timedCancel()
		}
	}
	return requestDeadline{
		Context: ctx, request: request, session: session,
		cancellation: cancellation, cancelRequest: cancelRequest,
	}, func() {
		stopRequest()
		stop()
		cancellation.cancelWith(context.Canceled, context.Canceled)
	}
}

// Frame starts the bounds of a frame write for a context created by New and
// returns them with true; call stop when the write ends. The write timeout of
// both is counted from this call, not from New, whose timeout covers waiting
// for the write gate and the handshake, so one message may take up to twice
// the write timeout in all. Both share one deadline.
//
// exchange ends with the request, the session close or the write timeout; it
// bounds a write until the first byte of the frame is on the stream.
//
// frame bounds the rest of the write. A frame whose bytes have reached the
// stream must be completed, because RFC 8323 has no way to abort a message,
// so the end of the request does not end the frame. The frame ends with the
// session close, with the write timeout, and with the frame completion timeout
// counted from the end of exchange, so that a peer that stops reading cannot
// hold the write forever when no write timeout is set.
//
// Any other context is returned as both, with false.
func Frame(ctx context.Context) (exchange, frame context.Context, stop func(), ok bool) {
	c, ok := ctx.(requestDeadline)
	if !ok {
		return ctx, ctx, func() {
			// Nothing was started.
		}, false
	}
	var deadline time.Time
	if c.timeout > 0 {
		deadline = time.Now().Add(c.timeout)
		// A timeout of New that has already passed is not renewed.
		if timeout, ok := c.Context.Deadline(); ok && !time.Now().Before(timeout) {
			deadline = timeout
		}
	}
	closeCtx := c.session()
	bound, stopExchange := newWithDeadline(c.request, closeCtx, c.timeout, deadline)
	bound.parent = &c
	// The exchange also ends when the cancel function of New is called. The
	// timeout of New is left out: the write has a timeout of its own.
	stopCancel := context.AfterFunc(c, func() {
		if cause := context.Cause(c); !errors.Is(cause, ErrWriteTimeout) {
			bound.cancellation.cancelWith(c.Err(), cause)
		}
	})
	base, cancelBase := context.WithCancelCause(context.WithoutCancel(c.request))
	if closeCtx.Err() != nil {
		cancelBase(net.ErrClosed)
	}
	stopClose := context.AfterFunc(closeCtx, func() { cancelBase(net.ErrClosed) })
	frame, cancelDeadline := base, context.CancelFunc(func() {
		// No write timeout.
	})
	if !deadline.IsZero() {
		frame, cancelDeadline = context.WithDeadlineCause(base, deadline, ErrWriteTimeout)
	}
	grace := frameCompletionTimeout.Load()
	var mu sync.Mutex
	var timer *time.Timer
	stopped := false
	stopGrace := context.AfterFunc(bound, func() {
		mu.Lock()
		defer mu.Unlock()
		if !stopped {
			timer = time.AfterFunc(grace, func() { cancelBase(ErrFrameTimeout) })
		}
	})
	return bound, frameContext{frame}, func() {
		stopGrace()
		mu.Lock()
		stopped = true
		if timer != nil {
			timer.Stop()
		}
		mu.Unlock()
		stopClose()
		stopCancel()
		cancelBase(context.Canceled)
		cancelDeadline()
		stopExchange()
	}, true
}

// frameError reports the end of a frame without waiting: a passed deadline is
// the write timeout even before its timer fires. The write timeout and the
// frame completion timeout are reported alone, without the context.Canceled
// of the cancellation that carries them, so they are not taken for a canceled
// request.
func frameError(f frameContext) error {
	if f.Err() == nil {
		if deadline, ok := f.Deadline(); !ok || time.Now().Before(deadline) {
			return nil
		}
		return ErrWriteTimeout
	}
	cause := context.Cause(f)
	if errors.Is(cause, ErrWriteTimeout) || errors.Is(cause, ErrFrameTimeout) {
		return cause
	}
	return errors.Join(f.Err(), cause)
}

// endNow ends c at once when its request, its session or its parent has
// ended, without waiting for the callbacks that end it.
func (c requestDeadline) endNow() {
	if c.Context.Err() != nil {
		return
	}
	if c.session().Err() != nil || c.request.Err() != nil {
		c.cancelRequest()
		return
	}
	if c.parent == nil {
		return
	}
	// The cancellation of the parent records no timeout, and it cancels the
	// parent while holding the lock, so its cause is set once err is.
	c.parent.cancellation.mu.Lock()
	err := c.parent.cancellation.err
	c.parent.cancellation.mu.Unlock()
	if err != nil {
		c.cancellation.cancelWith(err, context.Cause(c.parent))
	}
}

// writeOutcomes are the errors that tell, beside requestnotsent.Error, how a
// write ended.
var writeOutcomes = []error{ErrWriteTimeout, ErrFrameTimeout, net.ErrClosed}

// requestCauseError is the cause of a request context that wraps one of the
// writeOutcomes or a requestnotsent.Error. The cause may be about another
// write, e.g. on another connection, so it does not match these errors. It has
// no Unwrap, which would show them.
type requestCauseError struct {
	err error
}

func (e *requestCauseError) Error() string {
	return e.err.Error()
}

func (e *requestCauseError) Is(target error) bool {
	return !slices.Contains(writeOutcomes, target) && errors.Is(e.err, target)
}

func (e *requestCauseError) As(target any) bool {
	if _, ok := target.(**requestnotsent.Error); ok {
		return false
	}
	return errors.As(e.err, target)
}

// requestCause returns the cause of the end of request, for the error of a
// write with it; see requestCauseError. The cause of a context created by New
// or Frame is taken as it is, as they know who set it.
func requestCause(request context.Context) error {
	cause := context.Cause(request)
	if _, ok := request.(requestDeadline); ok {
		return cause
	}
	var notSent *requestnotsent.Error
	if errors.As(cause, &notSent) ||
		slices.ContainsFunc(writeOutcomes, func(outcome error) bool { return errors.Is(cause, outcome) }) {
		return &requestCauseError{err: cause}
	}
	return cause
}

// Error joins a context's cancellation and cause, preserving both identities,
// but a cause that the application gave its request does not match the errors
// that tell how this write ended (see requestCauseError).
// An expired external deadline, and the end of the request or the session of
// a context created by New or Frame, are reported without waiting for their
// cancellation.
func Error(ctx context.Context) error {
	if f, isFrame := ctx.(frameContext); isFrame {
		return frameError(f)
	}
	if c, ok := ctx.(requestDeadline); ok {
		c.endNow()
	}
	if err := ctx.Err(); err != nil {
		return errors.Join(err, requestCause(ctx))
	}
	deadline, ok := ctx.Deadline()
	if !ok || time.Now().Before(deadline) {
		return nil
	}
	if err := ctx.Err(); err != nil {
		return errors.Join(err, requestCause(ctx))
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
