package connserver_test

import (
	"context"
	"errors"
	"net"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/plgd-dev/go-coap/v3/internal/acceptloop"
	"github.com/plgd-dev/go-coap/v3/internal/connserver"
	"github.com/plgd-dev/go-coap/v3/internal/testutil/stopwait"
	coapNet "github.com/plgd-dev/go-coap/v3/net"
	"github.com/plgd-dev/go-coap/v3/pkg/connections"
	"github.com/stretchr/testify/require"
)

const timeout = 5 * time.Second

// listener hands out the connections sent to conns, and, like a TCP
// listener, does not watch the context of Accept: only Close ends a pending
// Accept. Its Close blocks until release is closed, if set.
type listener struct {
	conns    chan net.Conn
	closing  chan struct{}
	closed   chan struct{}
	release  chan struct{}
	closeErr error
	// fail, if set, makes Accept fail with errAcceptFailed once closed.
	fail      chan struct{}
	closeOnce sync.Once
	closes    atomic.Int32
}

func newListener() *listener {
	return &listener{
		conns:   make(chan net.Conn, 1),
		closing: make(chan struct{}),
		closed:  make(chan struct{}),
	}
}

func (l *listener) AcceptWithContext(context.Context) (net.Conn, error) {
	select {
	case c := <-l.conns:
		return c, nil
	case <-l.closed:
		return nil, coapNet.ErrListenerIsClosed
	case <-l.fail:
		return nil, errAcceptFailed
	}
}

func (l *listener) Close() error {
	l.closes.Add(1)
	l.closeOnce.Do(func() {
		close(l.closing)
		if l.release != nil {
			<-l.release
		}
		close(l.closed)
	})
	return l.closeErr
}

func (l *listener) isClosed() bool {
	select {
	case <-l.closed:
		return true
	default:
		return false
	}
}

// server wires a connserver.Server as the TCP and DTLS servers do.
type server struct {
	core     connserver.Server
	ctx      context.Context
	cancel   context.CancelFunc
	stops    atomic.Int32
	reported chan error
	// serveConn, if set, serves the accepted connections.
	serveConn func(conns *connections.Connections, rw net.Conn)
	// periodic is the function registered with the periodic runner.
	periodic func(now time.Time) bool
	// onStop, if set, is called by the n-th Stop, counted from 1 as they
	// start, before it returns.
	onStop func(n int32)
	// finished, if set, is the Finished of Serve.
	finished func()
}

func newServer() *server {
	ctx, cancel := context.WithCancel(context.Background())
	return &server{ctx: ctx, cancel: cancel, reported: make(chan error, 16)}
}

func (s *server) Stop() {
	n := s.stops.Add(1)
	s.cancel()
	s.core.CloseListener()
	if s.onStop != nil {
		s.onStop(n)
	}
}

// checkAcceptError stops the server when the listener is closed, as the TCP
// and DTLS servers do; any other error ends the accept loop without a Stop.
func (s *server) checkAcceptError(err error) acceptloop.Action {
	if errors.Is(err, coapNet.ErrListenerIsClosed) {
		s.Stop()
		return acceptloop.Stop
	}
	if err != nil {
		return acceptloop.Stop
	}
	return acceptloop.Continue
}

func (s *server) serve(l connserver.Listener) error {
	return s.core.Serve(s.ctx, l, connserver.ServeConfig{
		Stop:             s.Stop,
		PeriodicRunner:   func(f func(now time.Time) bool) { s.periodic = f },
		Errors:           func(err error) { s.reported <- err },
		CheckAcceptError: s.checkAcceptError,
		Finished:         s.finished,
		ServeConn: func(conns *connections.Connections, rw net.Conn) {
			if s.serveConn != nil {
				s.serveConn(conns, rw)
			}
		},
	})
}

func (s *server) start(t *testing.T, l connserver.Listener) <-chan error {
	t.Helper()
	served := make(chan error, 1)
	go func() { served <- s.serve(l) }()
	require.Eventually(t, s.core.Served, timeout, time.Millisecond)
	return served
}

// refused checks that Serve of l returns ErrServerClosed at once.
func (s *server) refused(t *testing.T, l connserver.Listener) {
	t.Helper()
	served := make(chan error, 1)
	go func() { served <- s.serve(l) }()
	require.ErrorIs(t, wait(t, served, "the refused Serve returns"), coapNet.ErrServerClosed)
}

func wait[T any](t *testing.T, ch <-chan T, what string) T {
	t.Helper()
	select {
	case v := <-ch:
		return v
	case <-time.After(timeout):
		require.FailNow(t, "timed out: "+what)
		var zero T
		return zero
	}
}

// notYet checks that nothing arrives on ch for a while.
func notYet[T any](t *testing.T, ch <-chan T, what string) {
	t.Helper()
	select {
	case v := <-ch:
		require.FailNowf(t, "too early: "+what, "%v", v)
	case <-time.After(50 * time.Millisecond):
	}
}

func TestServeServesOnce(t *testing.T) {
	t.Run("second Serve while serving", func(t *testing.T) {
		s := newServer()
		l := newListener()
		served := s.start(t, l)
		s.refused(t, newListener())
		require.Equal(t, l, s.core.Listener())
		require.NoError(t, s.ctx.Err())
		s.Stop()
		require.NoError(t, wait(t, served, "Serve returns"))
		require.Nil(t, s.core.Listener())
		s.refused(t, newListener())
	})
	t.Run("Serve after Stop", func(t *testing.T) {
		s := newServer()
		s.Stop()
		l := newListener()
		s.refused(t, l)
		require.False(t, s.core.Served())
		require.Zero(t, l.closes.Load(), "a refused listener is not closed")
	})
}

// Cancelling the server context stops the server, also while Accept, which
// does not watch the context, waits.
func TestServeStopsOnCancel(t *testing.T) {
	s := newServer()
	l := newListener()
	served := s.start(t, l)
	s.cancel()
	require.NoError(t, wait(t, served, "Serve returns once the context is cancelled"))
	require.True(t, l.isClosed())
	require.Equal(t, int32(1), l.closes.Load())
	require.False(t, s.periodic(time.Now()), "the periodic checks end with the server")
}

// Serve returns only once the Stop started by the cancellation has returned,
// also when that Stop is still running after it has closed the listener.
func TestServeWaitsForStopOnCancel(t *testing.T) {
	s := newServer()
	stopping := make(chan struct{})
	finish := make(chan struct{})
	var stopped atomic.Bool
	s.onStop = func(n int32) {
		// The first Stop is the one of the cancellation: the accept loop
		// calls Stop only once the listener is closed.
		if n == 1 {
			close(stopping)
			<-finish
			stopped.Store(true)
		}
	}
	served := s.start(t, newListener())
	s.cancel()
	wait(t, stopping, "the cancellation stops the server")
	notYet(t, served, "Serve returned before the Stop of the cancellation")
	close(finish)
	require.NoError(t, wait(t, served, "Serve returns"))
	require.True(t, stopped.Load())
}

// Every CloseListener returns only once the listener is closed, also when a
// concurrent one closes it, and its error is reported once.
func TestCloseListenerWaitsForClose(t *testing.T) {
	s := newServer()
	l := newListener()
	l.release = make(chan struct{})
	l.closeErr = errors.New("close failed")
	served := s.start(t, l)

	go s.core.CloseListener()
	wait(t, l.closing, "the first CloseListener closes the listener")
	stopped := make(chan bool, 1)
	go func() {
		s.core.CloseListener()
		stopped <- l.isClosed()
	}()
	// Release the listener only once the second CloseListener waits for the
	// first close, so one that returns early is caught.
	require.Eventually(t, func() bool {
		return len(stopped) > 0 || stopwait.BlockedInOnce("connserver.(*Server).CloseListener(", "(*listener).Close(")
	}, timeout, time.Millisecond, "the second CloseListener does not wait for the close")
	require.Empty(t, stopped, "CloseListener returned while the listener was being closed")
	close(l.release)
	require.True(t, wait(t, stopped, "CloseListener returns"), "CloseListener returned before the listener was closed")
	require.NoError(t, wait(t, served, "Serve returns"))
	require.Equal(t, int32(1), l.closes.Load())
	err := wait(t, s.reported, "the close error is reported")
	require.ErrorIs(t, err, l.closeErr)
	select {
	case err := <-s.reported:
		require.FailNowf(t, "reported twice", "%v", err)
	default:
	}
}

func TestCloseListenerWithoutServe(t *testing.T) {
	var core connserver.Server
	core.CloseListener()
	require.Nil(t, core.Listener())
}

// conn is a connection tracked by connections.Connections; Run waits until
// Close.
type conn struct {
	// running is closed once Run is called, as the connection is tracked.
	running   chan struct{}
	closeOnce sync.Once
	closed    chan struct{}
	closes    atomic.Int32
	runErr    error
}

func newConn() *conn { return &conn{running: make(chan struct{}), closed: make(chan struct{})} }

func (c *conn) Context() context.Context   { return context.Background() }
func (c *conn) CheckExpirations(time.Time) {}
func (c *conn) RemoteAddr() net.Addr       { return &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 5684} }

func (c *conn) Close() error {
	c.closes.Add(1)
	c.closeOnce.Do(func() { close(c.closed) })
	return nil
}

func (c *conn) Run() error {
	close(c.running)
	<-c.closed
	return c.runErr
}

func (c *conn) isClosed() bool {
	select {
	case <-c.closed:
		return true
	default:
		return false
	}
}

var errAcceptFailed = errors.New("accept failed")

// When the accept loop ends without a Stop, Serve closes the connections,
// waits for them, stops the server, and then calls Finished.
func TestServeClosesAndWaitsForConnections(t *testing.T) {
	s := newServer()
	l := newListener()
	l.fail = make(chan struct{})
	cc := newConn()
	var connServed atomic.Bool
	finish := make(chan struct{})
	s.serveConn = func(conns *connections.Connections, rw net.Conn) {
		defer connServed.Store(true)
		_ = rw.Close()
		connserver.ServeConn(conns, cc, nil, func(error) {
			// The connection ends without an error.
		})
		<-finish
	}
	var lastStopSawConnServed atomic.Bool
	s.onStop = func(int32) { lastStopSawConnServed.Store(connServed.Load()) }
	var finished, finishedSawStop atomic.Int32
	s.finished = func() {
		finished.Add(1)
		finishedSawStop.Store(s.stops.Load())
	}
	served := s.start(t, l)
	c1, c2 := net.Pipe()
	defer c2.Close()
	l.conns <- c1
	wait(t, cc.running, "the connection is served")

	// The accept loop ends on an error, without a Stop.
	close(l.fail)
	wait(t, cc.closed, "Serve closes the connections")
	notYet(t, served, "Serve returned before its connections finished")
	require.Zero(t, s.stops.Load(), "Stop runs once the connections have finished")
	close(finish)
	require.NoError(t, wait(t, served, "Serve returns"))
	require.Equal(t, int32(1), s.stops.Load())
	require.True(t, lastStopSawConnServed.Load())
	require.Equal(t, int32(1), finished.Load())
	require.Equal(t, int32(1), finishedSawStop.Load(), "Finished is called after the last Stop")
	require.Error(t, s.ctx.Err(), "Serve stops the server")
	require.True(t, l.isClosed(), "Serve closes the listener")
}

func TestServeConn(t *testing.T) {
	conns := connections.New()
	cc := newConn()
	cc.runErr = errors.New("run failed")
	var newConns []*conn
	var reported []error
	var trackedInOnNewConn bool
	onNewConn := func(c *conn) {
		newConns = append(newConns, c)
		conns.Close()
		trackedInOnNewConn = c.isClosed()
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		connserver.ServeConn(conns, cc, onNewConn, func(err error) { reported = append(reported, err) })
	}()
	// The connection is tracked while it runs: closing the tracked
	// connections ends it.
	require.Eventually(t, func() bool {
		conns.Close()
		return cc.isClosed()
	}, timeout, time.Millisecond)
	wait(t, done, "ServeConn returns")
	require.Equal(t, []*conn{cc}, newConns)
	require.False(t, trackedInOnNewConn, "OnNewConn runs before the connection is tracked")
	require.Len(t, reported, 1)
	require.ErrorIs(t, reported[0], cc.runErr)
	require.Contains(t, reported[0].Error(), cc.RemoteAddr().String())

	// No error, no OnNewConn: nothing is reported.
	ok := newConn()
	require.NoError(t, ok.Close())
	connserver.ServeConn(conns, ok, nil, func(err error) { require.Fail(t, "unexpected report", "%v", err) })

	// Neither finished connection is tracked any more.
	closes := cc.closes.Load()
	conns.Close()
	require.Equal(t, closes, cc.closes.Load())
	require.Equal(t, int32(1), ok.closes.Load())
}

func TestCloseErrors(t *testing.T) {
	c1, c2 := net.Pipe()
	defer c1.Close()
	defer c2.Close()
	var reported error
	errClose := errors.New("close")
	connserver.CloseErrors(func(err error) { reported = err }, "tcp", c1)(errClose)
	require.ErrorIs(t, reported, errClose)
	require.Equal(t, "tcp: "+c1.RemoteAddr().String()+": close", reported.Error())
}
