package acceptloop

import (
	"context"
	"errors"
	"net"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	coapNet "github.com/plgd-dev/go-coap/v3/net"
	"github.com/stretchr/testify/require"
)

// scriptedListener returns the results of next, one per Accept.
type scriptedListener struct {
	mu    sync.Mutex
	calls []time.Time
	next  func(call int) (net.Conn, error)
}

func (l *scriptedListener) AcceptWithContext(ctx context.Context) (net.Conn, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	l.mu.Lock()
	l.calls = append(l.calls, time.Now())
	call := len(l.calls)
	l.mu.Unlock()
	return l.next(call)
}

func (l *scriptedListener) acceptTimes() []time.Time {
	l.mu.Lock()
	defer l.mu.Unlock()
	return append([]time.Time(nil), l.calls...)
}

func runFor(t *testing.T, l Listener, d time.Duration, check func(error) Action) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), d)
	defer cancel()
	var wg sync.WaitGroup
	done := make(chan struct{})
	go func() {
		defer close(done)
		Run(ctx, l, &wg, Config{
			CheckAcceptError: check,
			Errors:           func(error) {},
			Serve:            func(c net.Conn) { _ = c.Close() },
		})
	}()
	select {
	case <-done:
	case <-time.After(d + 5*time.Second):
		require.Fail(t, "Run did not return after its context ended")
	}
	wg.Wait()
}

func backoffOnError(err error) Action {
	if err != nil {
		return Backoff
	}
	return Continue
}

func TestRunBacksOffWhileAcceptKeepsFailing(t *testing.T) {
	l := &scriptedListener{next: func(int) (net.Conn, error) {
		return nil, syscall.EMFILE
	}}
	runFor(t, l, 300*time.Millisecond, backoffOnError)
	// The delays are 5, 10, 20, 40, 80 and 160 ms, so about seven accepts
	// fit in 300 ms; without them, Accept would be called millions of times.
	calls := len(l.acceptTimes())
	require.Positive(t, calls)
	require.LessOrEqual(t, calls, 20)
}

func TestRunRetriesAtOnceAfterContinue(t *testing.T) {
	var calls atomic.Int32
	l := &scriptedListener{next: func(int) (net.Conn, error) {
		calls.Add(1)
		return nil, errors.New("refused attempt")
	}}
	runFor(t, l, time.Minute, func(err error) Action {
		if err != nil && calls.Load() >= 100 {
			return Stop
		}
		return Continue
	})
	require.EqualValues(t, 100, calls.Load(), "an error with Continue must not delay the next accept")
}

func TestRunResetsBackoffAfterAccept(t *testing.T) {
	const failuresBefore = 6 // the last delay is 160 ms, the next would be 320 ms
	l := &scriptedListener{}
	l.next = func(call int) (net.Conn, error) {
		if call == failuresBefore+1 {
			c, peer := net.Pipe()
			_ = peer.Close()
			return c, nil
		}
		return nil, syscall.EMFILE
	}
	runFor(t, l, 800*time.Millisecond, backoffOnError)
	times := l.acceptTimes()
	require.Greater(t, len(times), failuresBefore+3)
	// After the accept, the first failure waits MinBackoff again.
	gap := times[failuresBefore+2].Sub(times[failuresBefore+1])
	require.Less(t, gap, 150*time.Millisecond, "the delay was not reset by the accept")
}

// backoffWaits returns a hook for Config.backoffStarted that passes each
// delay to the returned channel, and a function that waits until a backoff of
// MaxBackoff has started: its timer runs, so only an early end of the wait
// lets Run return in time.
func backoffWaits(t *testing.T) (func(time.Duration), func()) {
	t.Helper()
	waits := make(chan time.Duration)
	quit := make(chan struct{})
	// Once MaxBackoff is seen, nobody receives: a later backoff, after a stall
	// of the test, must not block in the hook.
	stopReceiving := sync.OnceFunc(func() { close(quit) })
	t.Cleanup(stopReceiving)
	hook := func(d time.Duration) {
		select {
		case waits <- d:
		case <-quit:
		}
	}
	untilMaxBackoff := func() {
		t.Helper()
		for {
			select {
			case d := <-waits:
				if d == MaxBackoff {
					stopReceiving()
					return
				}
			case <-time.After(10 * time.Second):
				require.Fail(t, "the backoff did not reach MaxBackoff")
				return
			}
		}
	}
	return hook, untilMaxBackoff
}

func TestRunBackoffEndsWhenContextEnds(t *testing.T) {
	l := &scriptedListener{next: func(int) (net.Conn, error) {
		return nil, syscall.EMFILE
	}}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	hook, untilMaxBackoff := backoffWaits(t)
	var wg sync.WaitGroup
	done := make(chan struct{})
	go func() {
		defer close(done)
		Run(ctx, l, &wg, Config{
			CheckAcceptError: func(err error) Action {
				if ctx.Err() != nil {
					return Stop
				}
				return backoffOnError(err)
			},
			Errors:         func(error) {},
			Serve:          func(c net.Conn) { _ = c.Close() },
			backoffStarted: hook,
		})
	}()
	// End the context while Run waits MaxBackoff.
	untilMaxBackoff()
	start := time.Now()
	cancel()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		require.Fail(t, "Run did not return after its context ended")
	}
	require.Less(t, time.Since(start), MaxBackoff/2, "the delay was not interrupted")
}

func TestNextBackoff(t *testing.T) {
	delay := time.Duration(0)
	got := make([]time.Duration, 0, 10)
	for range 10 {
		delay = nextBackoff(delay)
		got = append(got, delay)
	}
	require.Equal(t, []time.Duration{
		5 * time.Millisecond, 10 * time.Millisecond, 20 * time.Millisecond, 40 * time.Millisecond,
		80 * time.Millisecond, 160 * time.Millisecond, 320 * time.Millisecond, 640 * time.Millisecond,
		time.Second, time.Second,
	}, got)
}

// closableListener fails every Accept with err; its Done channel is closed by
// Close, as the coapNet listeners do.
type closableListener struct {
	err  error
	done chan struct{}
}

func (l *closableListener) AcceptWithContext(ctx context.Context) (net.Conn, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return nil, l.err
}

func (l *closableListener) Done() <-chan struct{} { return l.done }

func TestRunBackoffEndsWhenListenerIsClosed(t *testing.T) {
	l := &closableListener{err: syscall.EMFILE, done: make(chan struct{})}
	hook, untilMaxBackoff := backoffWaits(t)
	var closedReported atomic.Bool
	var wg sync.WaitGroup
	returned := make(chan struct{})
	go func() {
		defer close(returned)
		Run(context.Background(), l, &wg, Config{
			CheckAcceptError: func(err error) Action {
				if errors.Is(err, coapNet.ErrListenerIsClosed) {
					closedReported.Store(true)
					return Stop
				}
				return Backoff
			},
			Errors:         func(error) {},
			Serve:          func(c net.Conn) { _ = c.Close() },
			backoffStarted: hook,
		})
	}()
	// Close the listener while Run waits MaxBackoff.
	untilMaxBackoff()
	closedAt := time.Now()
	close(l.done)
	select {
	case <-returned:
	case <-time.After(5 * time.Second):
		require.Fail(t, "Run did not return after the listener was closed")
	}
	require.Less(t, time.Since(closedAt), MaxBackoff/2)
	require.True(t, closedReported.Load(), "the closed listener must be reported to CheckAcceptError")
	wg.Wait()
}

// ctxBlindListener fails every Accept with err and ignores the context, as a
// listener may after the server stopped.
type ctxBlindListener struct {
	err     error
	accepts atomic.Int32
}

func (l *ctxBlindListener) AcceptWithContext(context.Context) (net.Conn, error) {
	l.accepts.Add(1)
	return nil, l.err
}

func TestRunReturnsAfterContextEndsWhileContinuing(t *testing.T) {
	l := &ctxBlindListener{err: errors.New("refused attempt")}
	ctx, cancel := context.WithCancel(context.Background())
	var wg sync.WaitGroup
	returned := make(chan struct{})
	go func() {
		defer close(returned)
		Run(ctx, l, &wg, Config{
			CheckAcceptError: func(error) Action { return Continue },
			Errors:           func(error) {},
			Serve:            func(c net.Conn) { _ = c.Close() },
		})
	}()
	require.Eventually(t, func() bool { return l.accepts.Load() > 0 }, 5*time.Second, time.Millisecond)
	cancel()
	select {
	case <-returned:
	case <-time.After(5 * time.Second):
		require.Fail(t, "Run did not return after its context ended")
	}
	wg.Wait()
}

type failingHandshakeConn struct {
	net.Conn
}

func (failingHandshakeConn) HandshakeContext(context.Context) error {
	return errors.New("refused")
}

func (failingHandshakeConn) RemoteAddr() net.Addr { return &net.TCPAddr{} }

func (failingHandshakeConn) Close() error { return nil }

// Failed handshakes are reported within the limit of pending handshakes.
func TestRunBoundsReportedHandshakes(t *testing.T) {
	const limit, conns = 2, 6
	reporting, report := make(chan error, conns), make(chan struct{})
	ctx, cancel := context.WithCancel(context.Background())
	l := &scriptedListener{next: func(call int) (net.Conn, error) {
		if call > conns {
			<-ctx.Done()
			return nil, ctx.Err()
		}
		return failingHandshakeConn{}, nil
	}}
	var wg sync.WaitGroup
	wg.Go(func() {
		Run(ctx, l, &wg, Config{
			Limits: Limits{MaxPendingHandshakes: limit},
			CheckAcceptError: func(err error) Action {
				if err != nil {
					return Stop
				}
				return Continue
			},
			Errors: func(err error) {
				reporting <- err
				<-report
			},
		})
	})
	defer wg.Wait()
	defer cancel()
	defer close(report)
	for range limit {
		require.ErrorContains(t, <-reporting, "refused")
	}
	select {
	case err := <-reporting:
		require.Fail(t, "more failed handshakes than the limit are reported at once", "%v", err)
	case <-time.After(50 * time.Millisecond):
	}
	for range conns - limit {
		report <- struct{}{}
		require.ErrorContains(t, <-reporting, "refused")
	}
}
