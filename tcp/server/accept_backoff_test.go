package server

import (
	"context"
	"errors"
	"fmt"
	"net"
	"os"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/plgd-dev/go-coap/v3/internal/acceptloop"
	coapNet "github.com/plgd-dev/go-coap/v3/net"
	"github.com/stretchr/testify/require"
)

// failingListener fails every Accept with err while the context is not done.
type failingListener struct {
	err     error
	accepts atomic.Int32
}

func (l *failingListener) Close() error { return nil }

func (l *failingListener) AcceptWithContext(ctx context.Context) (net.Conn, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	l.accepts.Add(1)
	return nil, l.err
}

// errorsOption sets the error handler of a server, as options.WithErrors, so
// that the filter of close errors that New installs applies.
type errorsOption func(error)

func (o errorsOption) TCPServerApply(cfg *Config) { cfg.Errors = o }

func TestServerBacksOffAndReportsPersistentAcceptErrors(t *testing.T) {
	var reported atomic.Int32
	s := New(errorsOption(func(err error) {
		if !errors.Is(err, syscall.EMFILE) {
			t.Errorf("unexpected error: %v", err)
			return
		}
		reported.Add(1)
	}))
	// Stop is idempotent: the server also stops when the test fails before
	// the explicit Stop below.
	t.Cleanup(s.Stop)
	l := &failingListener{err: &net.OpError{Op: "accept", Net: "tcp", Err: syscall.EMFILE}}
	served := make(chan error, 1)
	go func() { served <- s.Serve(l) }()
	// Stop only once Serve accepts: a Serve that starts after Stop returns
	// ErrServerClosed.
	require.Eventually(t, func() bool { return l.accepts.Load() > 0 }, 5*time.Second, time.Millisecond)
	time.Sleep(300 * time.Millisecond)
	s.Stop()
	select {
	case err := <-served:
		require.NoError(t, err)
	case <-time.After(5 * time.Second):
		require.Fail(t, "server did not stop")
	}
	accepts := l.accepts.Load()
	// The delays are 5, 10, 20, 40, 80 and 160 ms, so about seven accepts
	// fit in 300 ms; without them, Accept would be called millions of times.
	require.LessOrEqual(t, accepts, int32(20))
	require.Positive(t, reported.Load())
	require.LessOrEqual(t, reported.Load(), accepts)
}

func TestCheckAcceptErrorAction(t *testing.T) {
	for _, err := range []error{coapNet.ErrListenerIsClosed, fmt.Errorf("accept: %w", net.ErrClosed)} {
		var reported atomic.Int32
		s := New(errorsOption(func(error) { reported.Add(1) }))
		require.Equal(t, acceptloop.Stop, s.checkAcceptError(err), "%v", err)
		require.Error(t, s.ctx.Err(), "the server must stop")
		require.Zero(t, reported.Load())
	}

	var reported atomic.Int32
	s := New(errorsOption(func(error) { reported.Add(1) }))
	require.Equal(t, acceptloop.Continue, s.checkAcceptError(nil))
	require.Equal(t, acceptloop.Backoff, s.checkAcceptError(os.NewSyscallError("accept", syscall.EMFILE)))
	require.Equal(t, int32(1), reported.Load())
	// An open listener that fails with a cancellation error is reported too,
	// although the filter of close errors would drop it.
	require.Equal(t, acceptloop.Backoff, s.checkAcceptError(fmt.Errorf("listener: %w", context.Canceled)))
	require.Equal(t, int32(2), reported.Load())
	require.NoError(t, s.ctx.Err(), "an error of an open listener must not stop the server")
	// Once the server stopped, the error that ends Accept is not reported.
	s.Stop()
	require.Equal(t, acceptloop.Stop, s.checkAcceptError(context.Canceled))
	require.Equal(t, int32(2), reported.Load())
}
