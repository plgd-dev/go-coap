package server

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"strconv"
	"strings"
	"sync"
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
// times, then for d more, and returns the number of reported errors and how
// long Serve ran.
func serveFailingListener(t *testing.T, l *failingListener, minAccepts int32, d time.Duration) (int32, time.Duration) {
	t.Helper()
	s := New()
	var reported atomic.Int32
	s.cfg.Errors = func(error) { reported.Add(1) }
	s.reportCloseError = s.cfg.Errors
	// Stop is idempotent: the server also stops when the test fails before
	// the explicit Stop below.
	t.Cleanup(s.Stop)
	served := make(chan error, 1)
	start := time.Now()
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
	return reported.Load(), time.Since(start)
}

// maxBackoffAccepts returns the most accepts that fit in elapsed when each
// failed accept is followed by the backoff of the accept loop.
func maxBackoffAccepts(elapsed time.Duration) int32 {
	accepts := int32(1)
	var delay, waited time.Duration
	for {
		delay = min(max(2*delay, acceptloop.MinBackoff), acceptloop.MaxBackoff)
		if waited+delay > elapsed {
			return accepts
		}
		waited += delay
		accepts++
	}
}

func TestServerBacksOffAcceptErrorsOfOpenListener(t *testing.T) {
	// An error that no connection attempt caused, like a DTLSAcceptError
	// after the socket of the listener failed, may persist.
	l := &failingListener{err: errors.New("socket failed")}
	reported, elapsed := serveFailingListener(t, l, 1, 300*time.Millisecond)
	accepts := l.accepts.Load()
	// The delays are 5, 10, 20, 40, 80 and 160 ms, so about seven accepts
	// fit in 300 ms; without them, Accept would be called millions of times.
	// The bound follows from how long Serve ran, which a loaded machine may
	// stretch.
	require.LessOrEqual(t, accepts, maxBackoffAccepts(elapsed), "elapsed %v", elapsed)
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
	reported, _ := serveFailingListener(t, l, 21, 0)
	accepts := l.accepts.Load()
	require.Greater(t, accepts, int32(20))
	// The first refused attempts are reported; the reports are rate-limited
	// (TestServerRateLimitsRefusalReports).
	require.GreaterOrEqual(t, reported, int32(refusalReportBurst))
	require.LessOrEqual(t, reported, accepts)
}

func TestServerRateLimitsRefusalReports(t *testing.T) {
	// A refusal costs a peer one datagram: reporting each would let peers
	// flood the error handler, which writes to standard output by default.
	var reports []error
	s := New()
	s.cfg.Errors = func(err error) { reports = append(reports, err) }
	s.reportCloseError = s.cfg.Errors
	refusal := &coapNet.DTLSConnectionAttemptError{Err: errors.New("connection attempt refused")}
	now := time.Now()
	for range refusalReportBurst + 15 {
		s.reportRefusal(now, refusal)
	}
	// The first ones are reported, the others are counted.
	require.Len(t, reports, refusalReportBurst)
	for _, err := range reports {
		require.ErrorIs(t, err, refusal)
	}
	s.reportRefusal(now.Add(refusalReportInterval-time.Nanosecond), refusal)
	require.Len(t, reports, refusalReportBurst)
	// The next interval reports again, with the number not reported.
	s.reportRefusal(now.Add(refusalReportInterval), refusal)
	require.Len(t, reports, refusalReportBurst+1)
	require.ErrorIs(t, reports[refusalReportBurst], refusal)
	require.Contains(t, reports[refusalReportBurst].Error(), "16 more refused connection attempts not reported")
	s.reportRefusal(now.Add(refusalReportInterval), refusal)
	require.Len(t, reports, refusalReportBurst+2)
	require.NotContains(t, reports[refusalReportBurst+1].Error(), "not reported")
}

func TestCheckAcceptErrorRateLimitsRefusalReports(t *testing.T) {
	// The accept loop reports a refused attempt through checkAcceptError,
	// which must apply the limit of reportRefusal.
	var reports []error
	s := New()
	s.cfg.Errors = func(err error) { reports = append(reports, err) }
	s.reportCloseError = s.cfg.Errors
	refusal := &coapNet.DTLSConnectionAttemptError{Err: errors.New("connection attempt refused")}
	start := time.Now()
	for range refusalReportBurst + 15 {
		require.Equal(t, acceptloop.Continue, s.checkAcceptError(refusal))
	}
	elapsed := time.Since(start)
	// The window starts at the first refusal: all of them fit in it unless
	// the loop took an interval. Each window spanned reports at most a burst.
	windows := int(elapsed/refusalReportInterval) + 1
	if windows == 1 {
		require.Len(t, reports, refusalReportBurst)
	} else {
		require.LessOrEqual(t, len(reports), windows*refusalReportBurst)
	}
	for _, err := range reports {
		require.ErrorIs(t, err, refusal)
	}
}

func TestServerFlushesSuppressedRefusalCount(t *testing.T) {
	var reports []error
	s := New()
	s.cfg.Errors = func(err error) { reports = append(reports, err) }
	s.reportCloseError = s.cfg.Errors
	refusal := &coapNet.DTLSConnectionAttemptError{Err: errors.New("connection attempt refused")}
	now := time.Now()
	for range refusalReportBurst + 5 {
		s.reportRefusal(now, refusal)
	}
	require.Len(t, reports, refusalReportBurst)
	s.flushRefusals()
	require.Len(t, reports, refusalReportBurst+1)
	require.Contains(t, reports[refusalReportBurst].Error(), "5 more refused connection attempts not reported")
	// Nothing is left to report.
	s.flushRefusals()
	require.Len(t, reports, refusalReportBurst+1)
}

// refusingListener refuses the first refusals accepts, then blocks until
// the context is done.
type refusingListener struct {
	refusals int32
	accepts  atomic.Int32
}

func (l *refusingListener) Close() error { return nil }

func (l *refusingListener) AcceptWithContext(ctx context.Context) (net.Conn, error) {
	if l.accepts.Add(1) <= l.refusals {
		return nil, &coapNet.DTLSConnectionAttemptError{Err: errors.New("connection attempt refused")}
	}
	<-ctx.Done()
	return nil, ctx.Err()
}

func TestServeAccountsForEveryRefusal(t *testing.T) {
	// Every refusal is either reported or counted in a later report, the
	// last of which Serve makes when it returns.
	const refusals = 3*refusalReportBurst + 5
	l := &refusingListener{refusals: refusals}
	s := New()
	var mu sync.Mutex
	var reports []string
	s.cfg.Errors = func(err error) {
		mu.Lock()
		defer mu.Unlock()
		reports = append(reports, err.Error())
	}
	s.reportCloseError = s.cfg.Errors
	t.Cleanup(s.Stop)
	served := make(chan error, 1)
	go func() { served <- s.Serve(l) }()
	require.Eventually(t, func() bool { return l.accepts.Load() > refusals }, 5*time.Second, time.Millisecond)
	s.Stop()
	select {
	case err := <-served:
		require.NoError(t, err)
	case <-time.After(5 * time.Second):
		require.Fail(t, "server did not stop")
	}
	mu.Lock()
	defer mu.Unlock()
	accounted := 0
	for _, report := range reports {
		var more int
		if i := strings.Index(report, "more refused connection attempts not reported"); i >= 0 {
			start := strings.LastIndexAny(report[:i-1], "( ") + 1
			n, err := strconv.Atoi(report[start : i-1])
			require.NoError(t, err, report)
			more = n
		}
		if strings.Contains(report, "connection attempt refused") {
			accounted++
		}
		accounted += more
	}
	require.Equal(t, refusals, accounted, "%q", reports)
	require.LessOrEqual(t, len(reports), refusals)
}

// connThenClosedListener accepts one connection, then reports itself closed.
type connThenClosedListener struct {
	accepts atomic.Int32
	conn    net.Conn
}

func (l *connThenClosedListener) Close() error { return nil }

func (l *connThenClosedListener) AcceptWithContext(context.Context) (net.Conn, error) {
	if l.accepts.Add(1) == 1 {
		return l.conn, nil
	}
	return nil, coapNet.ErrListenerIsClosed
}

func TestServeReportsSuppressedRefusalsAfterStopping(t *testing.T) {
	// The count of refusals not reported is reported only once the server
	// has stopped and its connections have finished, so an error handler
	// blocking on it holds up nothing else.
	serverSide, clientSide := net.Pipe()
	t.Cleanup(func() { _ = clientSide.Close() })
	l := &connThenClosedListener{conn: serverSide}
	s := New()
	var connectionServed atomic.Bool
	s.connectionServed = func() { connectionServed.Store(true) }
	summaries := make(chan string, 1)
	servedAtSummary := make(chan bool, 1)
	s.cfg.Errors = func(err error) {
		if !strings.Contains(err.Error(), "connection attempt refused") && strings.Contains(err.Error(), "not reported") {
			servedAtSummary <- connectionServed.Load()
			summaries <- err.Error()
		}
	}
	s.reportCloseError = func(error) {}
	t.Cleanup(s.Stop)
	// Refusals within one window, so that the last ones are not reported
	// however long the rest of the test takes.
	refusal := &coapNet.DTLSConnectionAttemptError{Err: errors.New("connection attempt refused")}
	now := time.Now()
	for range refusalReportBurst + 5 {
		s.reportRefusal(now, refusal)
	}
	require.Empty(t, summaries, "the count was reported before Serve returned")
	require.NoError(t, s.Serve(l))
	require.True(t, connectionServed.Load(), "the connection was not served")
	select {
	case served := <-servedAtSummary:
		require.True(t, served, "the summary was reported before the connections finished")
		require.Contains(t, <-summaries, "5 more refused connection attempts not reported")
	default:
		require.Fail(t, "the number of refusals not reported was not reported")
	}
}
