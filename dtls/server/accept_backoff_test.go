package server

import (
	"context"
	"errors"
	"fmt"
	"io"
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

// serveFailingListener serves l until it has been accepted from minAccepts
// times, then for d more, and returns the number of reported errors.
func serveFailingListener(t *testing.T, l *failingListener, minAccepts int32, d time.Duration) int32 {
	t.Helper()
	s := New()
	var reported atomic.Int32
	s.cfg.Errors = func(error) { reported.Add(1) }
	s.reportCloseError = s.cfg.Errors
	// Stop is idempotent: the server also stops when the test fails before
	// the explicit Stop below.
	t.Cleanup(s.Stop)
	served := make(chan error, 1)
	go func() { served <- s.Serve(l) }()
	// Stop only once Serve accepts: a Serve that starts after Stop returns
	// ErrServerClosed.
	require.Eventually(t, func() bool { return l.accepts.Load() >= minAccepts }, 5*time.Second, time.Millisecond)
	time.Sleep(d)
	s.Stop()
	select {
	case err := <-served:
		require.NoError(t, err)
	case <-time.After(5 * time.Second):
		require.Fail(t, "server did not stop")
	}
	return reported.Load()
}

func TestServerBacksOffAcceptErrorsOfOpenListener(t *testing.T) {
	// An error that no connection attempt caused, like a DTLSAcceptError
	// after the socket of the listener failed, may persist.
	l := &failingListener{err: errors.New("socket failed")}
	reported := serveFailingListener(t, l, 1, 300*time.Millisecond)
	accepts := l.accepts.Load()
	// The delays are 5, 10, 20, 40, 80 and 160 ms, so about seven accepts
	// fit in 300 ms; without them, Accept would be called millions of times.
	require.LessOrEqual(t, accepts, int32(20))
	require.Positive(t, reported)
	require.LessOrEqual(t, reported, accepts)
}

func TestCheckAcceptErrorAction(t *testing.T) {
	s := New()
	s.cfg.Errors = func(error) {}
	s.reportCloseError = s.cfg.Errors
	require.Equal(t, acceptloop.Continue, s.checkAcceptError(nil))
	require.Equal(t, acceptloop.Continue, s.checkAcceptError(&coapNet.DTLSConnectionAttemptError{Err: errors.New("connection attempt refused")}))
	// A connection attempt that failed with a context or EOF error is still
	// one peer's attempt.
	require.Equal(t, acceptloop.Continue, s.checkAcceptError(&coapNet.DTLSConnectionAttemptError{Err: context.DeadlineExceeded}))
	require.Equal(t, acceptloop.Backoff, s.checkAcceptError(errors.New("unclassified")))
	require.Equal(t, acceptloop.Continue, s.checkAcceptError(&coapNet.DTLSConnectionAttemptError{}))
	// The listener failed: retrying at once would spin.
	require.Equal(t, acceptloop.Backoff, s.checkAcceptError(&coapNet.DTLSAcceptError{}))
	require.Equal(t, acceptloop.Backoff, s.checkAcceptError(fmt.Errorf("listener: %w", &coapNet.DTLSAcceptError{})))
	// A refused attempt whose error wraps a closed connection or an accept
	// error of another operation is still one attempt.
	require.Equal(t, acceptloop.Continue, s.checkAcceptError(&coapNet.DTLSConnectionAttemptError{Err: fmt.Errorf("backend: %w", net.ErrClosed)}))
	require.Equal(t, acceptloop.Continue, s.checkAcceptError(&coapNet.DTLSConnectionAttemptError{Err: &coapNet.DTLSAcceptError{}}))
	require.NoError(t, s.ctx.Err(), "an attempt error must not stop the server")
	// An error of an open listener that also matches a closed one is still
	// an error of the listener.
	require.Equal(t, acceptloop.Backoff, s.checkAcceptError(errors.Join(&coapNet.DTLSAcceptError{}, io.EOF)))
	require.Equal(t, acceptloop.Backoff, s.checkAcceptError(errors.Join(&coapNet.DTLSAcceptError{}, net.ErrClosed)))
	require.NoError(t, s.ctx.Err(), "an error of an open listener must not stop the server")
	require.Equal(t, acceptloop.Backoff, s.checkAcceptError(context.DeadlineExceeded))
	require.Equal(t, acceptloop.Backoff, s.checkAcceptError(os.NewSyscallError("accept", syscall.EMFILE)))
	require.Equal(t, acceptloop.Backoff, s.checkAcceptError(fmt.Errorf("listener: %w", syscall.ENOBUFS)))
	s.Stop()
	require.Equal(t, acceptloop.Stop, s.checkAcceptError(context.Canceled))
	// Once the server stops, no error of Accept is retried.
	require.Equal(t, acceptloop.Stop, s.checkAcceptError(&coapNet.DTLSConnectionAttemptError{}))
	require.Equal(t, acceptloop.Stop, s.checkAcceptError(&coapNet.DTLSAcceptError{}))
}

func TestCheckAcceptErrorStopsOnClosedListener(t *testing.T) {
	for _, err := range []error{coapNet.ErrListenerIsClosed, fmt.Errorf("accept: %w", coapNet.ErrListenerIsClosed)} {
		s := New()
		var reported atomic.Int32
		s.cfg.Errors = func(error) { reported.Add(1) }
		s.reportCloseError = s.cfg.Errors
		require.Equal(t, acceptloop.Stop, s.checkAcceptError(err), "%v", err)
		require.Error(t, s.ctx.Err(), "the server must stop")
		require.Zero(t, reported.Load())
	}
}

// errorsOption sets the error handler of a server, as options.WithErrors.
type errorsOption func(error)

func (o errorsOption) DTLSServerApply(cfg *Config) { cfg.Errors = o }

func TestCheckAcceptErrorBacksOffUnmarkedClosedConnection(t *testing.T) {
	// A listener wrapping pion/dtls v3 may return the error of a refused
	// attempt without DTLSConnectionAttemptError, and it may wrap
	// net.ErrClosed: it does not stop the server, as before.
	// The error handler is set as an option, so the filter of close errors
	// that New installs applies.
	var reported atomic.Int32
	s := New(errorsOption(func(error) { reported.Add(1) }))
	require.Equal(t, acceptloop.Backoff, s.checkAcceptError(fmt.Errorf("handshake: %w", net.ErrClosed)))
	require.NoError(t, s.ctx.Err(), "the server must not stop")
	require.EqualValues(t, 1, reported.Load())
}

func TestServerRetriesRefusedConnectionAttemptAtOnce(t *testing.T) {
	// pion/dtls v3 returns an error of OnConnectionAttempt from Accept: it is
	// caused by one peer, so the next accept must not wait.
	l := &failingListener{err: &coapNet.DTLSConnectionAttemptError{Err: errors.New("connection attempt refused")}}
	// With the delays, about 13 accepts would fit in the 5 s that
	// serveFailingListener waits for 21.
	reported := serveFailingListener(t, l, 21, 0)
	accepts := l.accepts.Load()
	require.Greater(t, accepts, int32(20))
	// Each refused attempt is reported, as a failed handshake is. Only the
	// last one may be not: it can end after Stop, and is then not reported.
	require.GreaterOrEqual(t, reported, accepts-1)
	require.LessOrEqual(t, reported, accepts)
}
