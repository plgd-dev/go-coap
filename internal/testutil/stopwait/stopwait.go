// Package stopwait holds the tests that the TCP and DTLS servers share: how
// Stop closes the listener, and how a connection reports its close errors. It
// must not be used in production code.
package stopwait

import (
	"context"
	"crypto/tls"
	"errors"
	"io"
	"net"
	"os"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	coapNet "github.com/plgd-dev/go-coap/v3/net"
	"github.com/stretchr/testify/require"
)

const timeout = 5 * time.Second

// serveReturns is what the tests wait for last.
const serveReturns = "Serve returns"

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

// SlowCloseListener is a listener whose first Close blocks until Release is
// called, then marks the listener closed and returns its close error.
type SlowCloseListener struct {
	conns       chan net.Conn
	closing     chan struct{}
	release     chan struct{}
	closedCh    chan struct{}
	closed      atomic.Bool
	closeOnce   sync.Once
	releaseOnce sync.Once
	closeErr    error
}

// NewSlowCloseListener returns a SlowCloseListener whose Close returns
// closeErr.
func NewSlowCloseListener(closeErr error) *SlowCloseListener {
	return &SlowCloseListener{
		conns:    make(chan net.Conn, 1),
		closing:  make(chan struct{}),
		release:  make(chan struct{}),
		closedCh: make(chan struct{}),
		closeErr: closeErr,
	}
}

// Release lets the blocked Close return. It may be called more than once.
func (l *SlowCloseListener) Release() {
	l.releaseOnce.Do(func() { close(l.release) })
}

// Close blocks the first time until Release is called.
func (l *SlowCloseListener) Close() error {
	err := error(nil)
	l.closeOnce.Do(func() {
		close(l.closing)
		<-l.release
		l.closed.Store(true)
		close(l.closedCh)
		err = l.closeErr
	})
	return err
}

// AcceptWithContext returns a connection sent to conns, or waits until ctx ends
// or the listener is closed.
func (l *SlowCloseListener) AcceptWithContext(ctx context.Context) (net.Conn, error) {
	select {
	case c := <-l.conns:
		return c, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	case <-l.closedCh:
		return nil, coapNet.ErrListenerIsClosed
	}
}

// Server is the part of a TCP or DTLS server the tests use.
type Server struct {
	// ContextErr returns the error of the server context, which Stop cancels.
	ContextErr func() error
	// Serve serves l until the server stops.
	Serve func(l *SlowCloseListener) error
	// Served tells whether Serve has taken the listener.
	Served func() bool
	// Cancel cancels the server context, which makes Serve call Stop.
	Cancel func()
	// Stop is the Stop of the server.
	Stop func()
	// Reported returns the number of errors reported by the server.
	Reported func() int32
	// SetOnNewConn makes f the OnNewConn callback of the server.
	SetOnNewConn func(f func())
	// SetHandler makes f the handler of the server.
	SetHandler func(f func())
	// Request is an encoded request, which the server passes to its handler.
	Request []byte
}

// blockedInStop tells whether a goroutine other than the one closing the
// listener waits in the sync.Once of Stop.
func blockedInStop() bool {
	return BlockedInOnce("server.(*Server).Stop(", "(*SlowCloseListener).Close(")
}

// allStacks returns the stacks of all goroutines. runtime.Stack cuts a dump that
// does not fit into the buffer, so the buffer grows until it fits.
func allStacks() string {
	buf := make([]byte, 1<<20)
	for {
		if n := runtime.Stack(buf, true); n < len(buf) {
			return string(buf[:n])
		}
		buf = make([]byte, 2*len(buf))
	}
}

// BlockedInOnce tells whether a goroutine that runs function waits in a
// sync.Once, except one that runs except, the function of that Once.
func BlockedInOnce(function, except string) bool {
	for _, g := range strings.Split(allStacks(), "\n\n") {
		if strings.Contains(g, function) &&
			strings.Contains(g, "sync.(*Once).doSlow") &&
			!strings.Contains(g, except) {
			return true
		}
	}
	return false
}

// TestStopWaitsForListenerClose checks that Stop does not return while the
// Stop started by the cancelled server context still closes the listener,
// so the listener is closed once Stop returns, and that the close error is
// reported once.
func TestStopWaitsForListenerClose(t *testing.T, s Server) {
	closeErr := errors.New("close failed")
	l := NewSlowCloseListener(closeErr)
	t.Cleanup(l.Release)
	served := make(chan error, 1)
	go func() { served <- s.Serve(l) }()
	require.Eventually(t, s.Served, time.Second, time.Millisecond)

	// Cancelling the server context makes the stoponcancel watcher of Serve
	// call Stop, which takes the listener and blocks in Close.
	s.Cancel()
	wait(t, l.closing, "the cancelled server context closes the listener")

	stopped := make(chan bool, 1)
	go func() {
		s.Stop()
		stopped <- l.closed.Load()
	}()
	// Release the listener only once the second Stop waits for the first
	// close, so a Stop that returns early is caught.
	deadline := time.Now().Add(5 * time.Second)
	for !blockedInStop() {
		select {
		case closed := <-stopped:
			require.FailNowf(t, "Stop returned while the listener was being closed", "closed=%v", closed)
		case <-time.After(time.Millisecond):
		}
		require.True(t, time.Now().Before(deadline), "the second Stop does not wait for the close")
	}
	l.Release()
	require.True(t, wait(t, stopped, "Stop returns"), "Stop returned before the listener was closed")
	require.NoError(t, wait(t, served, serveReturns))
	require.Equal(t, int32(1), s.Reported())
}

// TestStopCancelsBeforeClose checks that Stop cancels the server context before
// it closes the listener: a Serve that starts in between is then refused,
// instead of taking a listener that nobody closes.
func TestStopCancelsBeforeClose(t *testing.T, s Server) {
	l := NewSlowCloseListener(nil)
	t.Cleanup(l.Release)
	served := make(chan error, 1)
	go func() { served <- s.Serve(l) }()
	require.Eventually(t, s.Served, timeout, time.Millisecond)
	go s.Stop()
	wait(t, l.closing, "Stop closes the listener")
	err := s.ContextErr()
	l.Release()
	require.ErrorIs(t, err, context.Canceled, "Stop closes the listener before it cancels the context")
	require.NoError(t, wait(t, served, serveReturns))
}

// TestStopFromCallback checks that OnNewConn and the handler, which run while
// Serve waits for their connection, can call Stop. newServer returns a new
// server for each of them.
func TestStopFromCallback(t *testing.T, newServer func() Server) {
	for name, set := range map[string]func(s Server, f func()){
		"OnNewConn": func(s Server, f func()) { s.SetOnNewConn(f) },
		"Handler":   func(s Server, f func()) { s.SetHandler(f) },
	} {
		t.Run(name, func(t *testing.T) {
			s := newServer()
			l := NewSlowCloseListener(nil)
			l.Release()
			stopped := make(chan bool, 1)
			set(s, func() {
				s.Stop()
				stopped <- l.closed.Load()
			})
			served := make(chan error, 1)
			go func() { served <- s.Serve(l) }()

			conn, peer := net.Pipe()
			defer peer.Close()
			go func() { _, _ = io.Copy(io.Discard, peer) }()
			go func() { _, _ = peer.Write(s.Request) }()
			l.conns <- conn
			require.True(t, wait(t, stopped, "Stop returns in the callback"), "Stop returned before the listener was closed")
			require.NoError(t, wait(t, served, serveReturns))
		})
	}
}

// failingConn is a connection that delivers one request and whose writes time
// out, so the server closes it in the background, which fails with closeErr.
type failingConn struct {
	net.Conn
	request  chan []byte
	closed   chan struct{}
	once     sync.Once
	closeErr error
}

// ConnectionState makes the connection a TLS one for the TCP server, which
// closes only a TLS connection in the background.
func (c *failingConn) ConnectionState() tls.ConnectionState { return tls.ConnectionState{} }

func (c *failingConn) Read(b []byte) (int, error) {
	select {
	case r := <-c.request:
		return copy(b, r), nil
	case <-c.closed:
		return 0, net.ErrClosed
	}
}

func (c *failingConn) Write([]byte) (int, error) { return 0, os.ErrDeadlineExceeded }

func (c *failingConn) Close() error {
	c.once.Do(func() { close(c.closed) })
	return errors.Join(c.Conn.Close(), c.closeErr)
}

// TestCloseErrorPrefix checks that the error of a connection closed in the
// background is reported with network and the remote address. serveConnection
// serves rw, which receives request, and reports such errors to report.
func TestCloseErrorPrefix(t *testing.T, network string, request []byte, serveConnection func(rw net.Conn, report func(error))) {
	conn, peer := net.Pipe()
	defer peer.Close()
	rw := &failingConn{Conn: conn, request: make(chan []byte, 1), closed: make(chan struct{}), closeErr: errors.New("close failed")}
	// Ends the server's read when the test fails before it closes rw.
	defer rw.Close()
	rw.request <- request
	reported := make(chan error, 1)
	served := make(chan struct{})
	go func() {
		defer close(served)
		serveConnection(rw, func(err error) { reported <- err })
	}()
	err := wait(t, reported, "the close error is reported")
	require.ErrorIs(t, err, rw.closeErr)
	require.True(t, strings.HasPrefix(err.Error(), network+": "+rw.RemoteAddr().String()+": "), "%v", err)
	wait(t, served, "the connection ends")
}
