package writecontext

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"net"
	"runtime"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/plgd-dev/go-coap/v3/internal/requestnotsent"
	"github.com/stretchr/testify/require"
)

func TestNewCauses(t *testing.T) {
	tests := []struct {
		name        string
		timeout     time.Duration
		prepare     func(context.CancelFunc, context.CancelFunc)
		wantErr     error
		wantCause   error
		wantTimeout bool
	}{
		{name: "timeout", timeout: 200 * time.Millisecond, wantErr: context.DeadlineExceeded, wantCause: ErrWriteTimeout, wantTimeout: true},
		{name: "request canceled", prepare: func(request, _ context.CancelFunc) { request() }, wantErr: context.Canceled, wantCause: context.Canceled},
		{name: "session closed", prepare: func(_, closeSession context.CancelFunc) { closeSession() }, wantErr: context.Canceled, wantCause: net.ErrClosed},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			request, cancelRequest := context.WithCancel(context.Background())
			defer cancelRequest()
			closeCtx, cancelClose := context.WithCancel(context.Background())
			defer cancelClose()
			ctx, cancel := New(request, closeCtx, tt.timeout)
			defer cancel()
			if tt.prepare != nil {
				tt.prepare(cancelRequest, cancelClose)
			}
			select {
			case <-ctx.Done():
			case <-time.After(2 * time.Second):
				t.Fatal("write context did not finish")
			}
			require.ErrorIs(t, ctx.Err(), tt.wantErr)
			require.ErrorIs(t, context.Cause(ctx), tt.wantCause)
			require.ErrorIs(t, Error(ctx), tt.wantErr)
			require.ErrorIs(t, Error(ctx), tt.wantCause)
			if !tt.wantTimeout {
				require.NotErrorIs(t, Error(ctx), ErrWriteTimeout)
			}
		})
	}
}

func TestNewPreservesRequestCauseAndValues(t *testing.T) {
	type key struct{}
	request, cancelRequest := context.WithCancelCause(context.WithValue(context.Background(), key{}, "value"))
	defer cancelRequest(nil)
	ctx, cancel := New(request, context.Background(), time.Hour)
	defer cancel()
	require.Equal(t, "value", ctx.Value(key{}))
	cause := errors.New("request aborted")
	cancelRequest(cause)
	select {
	case <-ctx.Done():
	case <-time.After(2 * time.Second):
		t.Fatal("request cancellation did not propagate")
	}
	require.ErrorIs(t, Error(ctx), context.Canceled)
	require.ErrorIs(t, Error(ctx), cause)
}

func TestNewPreservesRequestDeadlineCause(t *testing.T) {
	cause := errors.New("request deadline")
	request, cancelRequest := context.WithTimeoutCause(context.Background(), 100*time.Millisecond, cause)
	defer cancelRequest()
	ctx, cancel := New(request, context.Background(), time.Second)
	defer cancel()
	select {
	case <-ctx.Done():
	case <-time.After(2 * time.Second):
		t.Fatal("request deadline did not propagate")
	}
	require.ErrorIs(t, ctx.Err(), context.DeadlineExceeded)
	require.ErrorIs(t, Error(ctx), cause)
	require.NotErrorIs(t, Error(ctx), context.Canceled)
	require.NotErrorIs(t, Error(ctx), ErrWriteTimeout)
}

// The cause of a request may be the error of another write. It keeps its text
// and what the application put there, but tells nothing about this write.
func TestErrorHidesWriteOutcomeOfRequestCause(t *testing.T) {
	own := &fs.PathError{Op: "relay", Path: "upstream", Err: errors.New("failed")}
	for _, outcome := range append(slices.Clone(writeOutcomes), &requestnotsent.Error{Err: errors.New("not sent")}) {
		request, cancelRequest := context.WithCancelCause(context.Background())
		ctx, cancel := New(request, context.Background(), time.Hour)
		exchange, _, stop, ok := Frame(ctx)
		require.True(t, ok)
		cause := fmt.Errorf("other connection: %w: %w", own, outcome)
		cancelRequest(cause)
		for name, writeCtx := range map[string]context.Context{"plain": request, "New": ctx, "Frame": exchange} {
			t.Run(outcome.Error()+"/"+name, func(t *testing.T) {
				err := Error(writeCtx)
				require.ErrorIs(t, err, context.Canceled)
				require.ErrorContains(t, err, cause.Error())
				var path *fs.PathError
				require.ErrorAs(t, err, &path)
				require.ErrorIs(t, err, own)
				require.False(t, slices.Contains(writeOutcomes, outcome) && errors.Is(err, outcome))
				var notSent *requestnotsent.Error
				require.NotErrorAs(t, err, &notSent)
				require.True(t, ExchangeEnded(request, &requestnotsent.Error{Err: err}))
			})
		}
		stop()
		cancel()
	}
}

func TestNewWriteTimeoutPrecedesRequestDeadline(t *testing.T) {
	cause := errors.New("request deadline")
	request, cancelRequest := context.WithTimeoutCause(context.Background(), 5*time.Second, cause)
	defer cancelRequest()
	ctx, cancel := New(request, context.Background(), 100*time.Millisecond)
	defer cancel()

	select {
	case <-ctx.Done():
	case <-time.After(2 * time.Second):
		t.Fatal("write timeout did not cancel context")
	}
	require.ErrorIs(t, ctx.Err(), context.DeadlineExceeded)
	require.ErrorIs(t, Error(ctx), ErrWriteTimeout)
	require.NotErrorIs(t, Error(ctx), cause)
	require.NoError(t, request.Err())
}

func TestNewFirstCancellationRemainsStable(t *testing.T) {
	for _, timeout := range []time.Duration{0, time.Second} {
		for _, sessionFirst := range []bool{true, false} {
			name := "request deadline first"
			if sessionFirst {
				name = "session close first"
			}
			t.Run(timeout.String()+"/"+name, func(t *testing.T) {
				cause := errors.New("request deadline")
				request, cancelRequest := context.WithTimeoutCause(context.Background(), 100*time.Millisecond, cause)
				defer cancelRequest()
				session, closeSession := context.WithCancel(context.Background())
				defer closeSession()
				ctx, cancel := New(request, session, timeout)
				defer cancel()

				if sessionFirst {
					closeSession()
				}
				select {
				case <-ctx.Done():
				case <-time.After(2 * time.Second):
					t.Fatal("write context did not finish")
				}
				wantErr, wantCause, otherCause := context.DeadlineExceeded, cause, net.ErrClosed
				if sessionFirst {
					wantErr, wantCause, otherCause = context.Canceled, net.ErrClosed, cause
				}
				require.Equal(t, wantErr, ctx.Err())
				require.ErrorIs(t, Error(ctx), wantCause)
				if sessionFirst {
					<-request.Done()
				} else {
					closeSession()
				}
				require.Equal(t, wantErr, ctx.Err())
				require.ErrorIs(t, Error(ctx), wantErr)
				require.ErrorIs(t, Error(ctx), wantCause)
				require.NotErrorIs(t, Error(ctx), otherCause)
				if sessionFirst {
					require.NotErrorIs(t, Error(ctx), context.DeadlineExceeded)
				}
			})
		}
	}
}

type expiredDeadlineContext struct {
	context.Context
	deadline time.Time
	done     chan struct{}
}

func (c expiredDeadlineContext) Deadline() (time.Time, bool) {
	return c.deadline, true
}

func (c expiredDeadlineContext) Done() <-chan struct{} { return c.done }

func (c expiredDeadlineContext) Err() error {
	select {
	case <-c.done:
		return context.Canceled
	default:
		return nil
	}
}

func TestErrorExpiredDeadlineDoesNotWaitForDone(t *testing.T) {
	for _, tt := range []struct {
		name    string
		wrap    bool
		nilDone bool
		timeout time.Duration
	}{
		{name: "direct"},
		{name: "direct with nil done", nilDone: true},
		{name: "wrapped", wrap: true},
		{name: "wrapped with nil done", wrap: true, nilDone: true},
		{name: "wrapped with later timeout", wrap: true, timeout: time.Hour},
	} {
		t.Run(tt.name, func(t *testing.T) {
			request := expiredDeadlineContext{
				Context: context.Background(), deadline: time.Now().Add(-time.Second),
			}
			if !tt.nilDone {
				request.done = make(chan struct{})
				defer close(request.done)
			}
			var ctx context.Context = request
			if tt.wrap {
				var cancel func()
				ctx, cancel = New(request, context.Background(), tt.timeout)
				defer cancel()
			}
			result := make(chan error, 1)
			go func() { result <- Error(ctx) }()
			select {
			case err := <-result:
				require.ErrorIs(t, err, context.DeadlineExceeded)
			case <-time.After(time.Second):
				t.Fatal("Error blocked waiting for the context to cancel")
			}
		})
	}
}

func TestNewRequestDeadlineAndDisabledTimeout(t *testing.T) {
	for _, timeout := range []time.Duration{0, -time.Second} {
		t.Run(timeout.String(), func(t *testing.T) {
			request, cancelRequest := context.WithTimeout(context.Background(), 200*time.Millisecond)
			defer cancelRequest()
			ctx, cancel := New(request, context.Background(), timeout)
			defer cancel()
			deadline, ok := ctx.Deadline()
			require.True(t, ok)
			expected, _ := request.Deadline()
			require.Equal(t, expected, deadline)
			select {
			case <-ctx.Done():
			case <-time.After(2 * time.Second):
				t.Fatal("request deadline did not cancel write context")
			}
			require.ErrorIs(t, context.Cause(ctx), context.DeadlineExceeded)
			require.ErrorIs(t, ctx.Err(), context.DeadlineExceeded)
			require.NotErrorIs(t, Error(ctx), context.Canceled)
			require.NotErrorIs(t, Error(ctx), ErrWriteTimeout)
		})
	}
}

type trackedContext struct {
	context.Context
	active atomic.Int32
	done   chan struct{}
}

func (c *trackedContext) Done() <-chan struct{} { return c.done }

func (c *trackedContext) AfterFunc(f func()) func() bool {
	c.active.Add(1)
	var once sync.Once
	done := func() { once.Do(func() { c.active.Add(-1) }) }
	stop := context.AfterFunc(c.Context, func() {
		done()
		f()
	})
	return func() bool {
		stopped := stop()
		if stopped {
			done()
		}
		return stopped
	}
}

func TestNewCancelUnregistersCallbacksAndCancelsTimerContext(t *testing.T) {
	request := &trackedContext{Context: context.Background(), done: make(chan struct{})}
	closeCtx := &trackedContext{Context: context.Background(), done: make(chan struct{})}
	for range 100 {
		ctx, cancel := New(request, closeCtx, time.Hour)
		require.EqualValues(t, 1, request.active.Load())
		require.EqualValues(t, 1, closeCtx.active.Load())
		cancel()
		require.ErrorIs(t, ctx.Err(), context.Canceled)
		require.ErrorIs(t, context.Cause(ctx), context.Canceled)
		require.EqualValues(t, 0, request.active.Load())
		require.EqualValues(t, 0, closeCtx.active.Load())
		cancel()
	}
}

func TestExchangeEnded(t *testing.T) {
	canceled, cancel := context.WithCancel(context.Background())
	cancel()
	expired := expiredDeadlineContext{Context: context.Background(), deadline: time.Now().Add(-time.Second)}
	live, cancelLive := context.WithTimeout(context.Background(), time.Hour)
	defer cancelLive()
	wrap := func(err error) error { return fmt.Errorf("cannot write: %w", err) }
	for _, tt := range []struct {
		name string
		ctx  context.Context
		err  error
		want bool
	}{
		{name: "canceled", ctx: canceled, err: wrap(context.Canceled), want: true},
		{name: "canceled with deadline error", ctx: canceled, err: wrap(context.DeadlineExceeded), want: true},
		{name: "deadline passed before its timer", ctx: expired, err: wrap(context.DeadlineExceeded), want: true},
		{name: "deadline passed with cancel error", ctx: expired, err: wrap(context.Canceled)},
		{name: "server write timeout", ctx: canceled, err: wrap(ErrWriteTimeout)},
		{name: "other error", ctx: canceled, err: errors.New("write failed")},
		{name: "live exchange", ctx: live, err: wrap(context.DeadlineExceeded)},
		{name: "no error", ctx: canceled},
		{name: "nil context", err: context.Canceled},
	} {
		t.Run(tt.name, func(t *testing.T) {
			require.Equal(t, tt.want, ExchangeEnded(tt.ctx, tt.err))
		})
	}
}

func TestFrameKeepsOnlyCloseAndWriteTimeout(t *testing.T) {
	t.Run("request cancel", func(t *testing.T) {
		defer SetFrameCompletionTimeout(SetFrameCompletionTimeout(time.Hour))
		req, cancelReq := context.WithCancel(context.Background())
		ctx, cancel := New(req, context.Background(), time.Hour)
		defer cancel()
		exchange, frame, stop, ok := Frame(ctx)
		defer stop()
		require.True(t, ok)
		cancelReq()
		<-exchange.Done()
		require.ErrorIs(t, Error(exchange), context.Canceled)
		require.NoError(t, Error(frame))
	})
	t.Run("request deadline", func(t *testing.T) {
		defer SetFrameCompletionTimeout(SetFrameCompletionTimeout(time.Hour))
		req, cancelReq := context.WithDeadline(context.Background(), time.Now().Add(-time.Second))
		defer cancelReq()
		ctx, cancel := New(req, context.Background(), 0)
		defer cancel()
		exchange, frame, stop, _ := Frame(ctx)
		defer stop()
		require.ErrorIs(t, Error(exchange), context.DeadlineExceeded)
		require.NoError(t, Error(frame))
		_, ok := frame.Deadline()
		require.False(t, ok)
	})
	t.Run("frame completion timeout after the exchange ended", func(t *testing.T) {
		defer SetFrameCompletionTimeout(SetFrameCompletionTimeout(time.Millisecond))
		req, cancelReq := context.WithCancel(context.Background())
		ctx, cancel := New(req, context.Background(), 0)
		defer cancel()
		_, frame, stop, _ := Frame(ctx)
		defer stop()
		cancelReq()
		<-frame.Done()
		err := Error(frame)
		require.ErrorIs(t, err, ErrFrameTimeout)
		require.ErrorIs(t, err, context.DeadlineExceeded)
		require.NotErrorIs(t, err, context.Canceled)
	})
	t.Run("session close", func(t *testing.T) {
		closeCtx, closeSession := context.WithCancel(context.Background())
		ctx, cancel := New(context.Background(), closeCtx, 0)
		defer cancel()
		exchange, frame, stop, _ := Frame(ctx)
		defer stop()
		closeSession()
		<-frame.Done()
		<-exchange.Done()
		require.ErrorIs(t, Error(frame), context.Canceled)
		require.ErrorIs(t, Error(frame), net.ErrClosed)
		require.ErrorIs(t, Error(exchange), net.ErrClosed)
	})
	t.Run("write timeout counts from Frame and is shared", func(t *testing.T) {
		ctx, cancel := New(context.Background(), context.Background(), time.Hour)
		defer cancel()
		newDeadline, _ := ctx.Deadline()
		exchange, frame, stop, _ := Frame(ctx)
		defer stop()
		frameDeadline, ok := frame.Deadline()
		require.True(t, ok)
		exchangeDeadline, ok := exchange.Deadline()
		require.True(t, ok)
		require.Equal(t, frameDeadline, exchangeDeadline)
		require.False(t, frameDeadline.Before(newDeadline))
	})
	t.Run("write timeout", func(t *testing.T) {
		ctx, cancel := New(context.Background(), context.Background(), time.Nanosecond)
		defer cancel()
		exchange, frame, stop, _ := Frame(ctx)
		defer stop()
		// A coarse clock, as on Windows, may not have passed the deadline yet.
		deadline, _ := frame.Deadline()
		for time.Now().Before(deadline) {
			runtime.Gosched()
		}
		// A passed deadline is reported without waiting for its timer.
		err := Error(frame)
		require.ErrorIs(t, err, ErrWriteTimeout)
		require.NotErrorIs(t, err, context.Canceled)
		require.ErrorIs(t, Error(exchange), ErrWriteTimeout)
		<-frame.Done()
		require.Equal(t, ErrWriteTimeout, Error(frame))
	})
	t.Run("passed timeout of New is not renewed", func(t *testing.T) {
		ctx, cancel := New(context.Background(), context.Background(), 10*time.Millisecond)
		defer cancel()
		newDeadline, _ := ctx.Deadline()
		<-ctx.Done()
		exchange, frame, stop, _ := Frame(ctx)
		defer stop()
		exchangeDeadline, _ := exchange.Deadline()
		require.Equal(t, newDeadline, exchangeDeadline)
		require.ErrorIs(t, Error(exchange), ErrWriteTimeout)
		require.ErrorIs(t, Error(frame), ErrWriteTimeout)
	})
	t.Run("cancel of New ends the exchange", func(t *testing.T) {
		defer SetFrameCompletionTimeout(SetFrameCompletionTimeout(time.Hour))
		ctx, cancel := New(context.Background(), context.Background(), time.Hour)
		exchange, frame, stop, _ := Frame(ctx)
		defer stop()
		cancel()
		<-exchange.Done()
		require.ErrorIs(t, Error(exchange), context.Canceled)
		require.NoError(t, Error(frame))
	})
	t.Run("timeout of New does not end the exchange", func(t *testing.T) {
		ctx, cancel := New(context.Background(), context.Background(), 100*time.Millisecond)
		defer cancel()
		newDeadline, _ := ctx.Deadline()
		// The write starts after New, so its own timeout ends later.
		time.Sleep(20 * time.Millisecond)
		exchange, _, stop, _ := Frame(ctx)
		defer stop()
		exchangeDeadline, _ := exchange.Deadline()
		if !exchangeDeadline.After(newDeadline) {
			t.Skip("the write started after the timeout of New")
		}
		// An exchange ended by the timeout of New would end before its own
		// deadline.
		<-exchange.Done()
		require.False(t, time.Now().Before(exchangeDeadline), "the exchange ended before its own deadline")
		require.ErrorIs(t, Error(exchange), ErrWriteTimeout)
	})
	t.Run("end of the request or of New is seen at once", func(t *testing.T) {
		for _, end := range []string{"request", "session", "New"} {
			req, cancelReq := context.WithCancel(context.Background())
			closeCtx, closeSession := context.WithCancel(context.Background())
			ctx, cancel := New(req, closeCtx, time.Hour)
			exchange, _, stop, _ := Frame(ctx)
			want := context.Canceled
			switch end {
			case "request":
				cancelReq()
			case "session":
				closeSession()
				want = net.ErrClosed
			default:
				cancel()
			}
			// No wait for the callbacks that end the exchange.
			require.ErrorIs(t, Error(exchange), want, end)
			stop()
			cancel()
			closeSession()
			cancelReq()
		}
	})
	t.Run("other context", func(t *testing.T) {
		ctx := context.Background()
		exchange, frame, stop, ok := Frame(ctx)
		defer stop()
		require.False(t, ok)
		require.Equal(t, ctx, exchange)
		require.Equal(t, ctx, frame)
	})
}
