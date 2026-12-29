// Package connserver holds what the TCP and DTLS servers share: the listener
// that a server serves once, its close by Stop, the wiring that ends Serve,
// and the serving of a connection.
package connserver

import (
	"context"
	"fmt"
	"io"
	"net"
	"sync"
	"time"

	"github.com/plgd-dev/go-coap/v3/internal/acceptloop"
	"github.com/plgd-dev/go-coap/v3/internal/closeonce"
	"github.com/plgd-dev/go-coap/v3/internal/stoponcancel"
	coapNet "github.com/plgd-dev/go-coap/v3/net"
	"github.com/plgd-dev/go-coap/v3/pkg/connections"
	"github.com/plgd-dev/go-coap/v3/pkg/runner/periodic"
)

// Listener is the listener of a TCP or DTLS server.
type Listener interface {
	io.Closer
	acceptloop.Listener
}

// Server is the part of a TCP or DTLS server that serves one listener, once,
// and closes it. The zero value is ready to use.
type Server struct {
	mu     sync.Mutex
	listen Listener
	// errs receives the errors of the server that took listen.
	errs func(error)
	// served is set by the first Serve: a server serves once (ErrServerClosed).
	served bool
	// closer makes concurrent CloseListener calls return only once the
	// listener is closed.
	closer closeonce.Closer
}

// ServeConfig configures Serve.
type ServeConfig struct {
	// Stop stops the server: it cancels the server context, then calls
	// CloseListener. It may be called repeatedly and concurrently.
	Stop func()
	// PeriodicRunner runs the checks of the expirations of the connections.
	PeriodicRunner periodic.Func
	// Errors receives the errors of the accept loop and of the close of the
	// listener. It must not be nil.
	Errors func(error)
	// Limits bounds the connections that the accept loop handles.
	Limits acceptloop.Limits
	// CheckAcceptError returns what the accept loop does after an accept that
	// returned err, which may be nil (see acceptloop.Config).
	CheckAcceptError func(err error) acceptloop.Action
	// ServeConn serves a connection accepted from the listener, which it
	// tracks in conns.
	ServeConn func(conns *connections.Connections, rw net.Conn)
	// Finished, if set, is called last by a Serve that took the listener, once
	// the server has stopped and its connections have finished.
	Finished func()
}

// Serve serves l until the accept loop ends. ctx is the server context, which
// Stop cancels before it calls CloseListener. A server serves once: if it has
// served, or ctx has ended, Serve returns coapNet.ErrServerClosed. A Serve
// that runs concurrently with a Stop either takes l, which that Stop then
// closes, or returns the error.
//
// Serve stops the server as ctx is cancelled: Accept does not watch the
// context while it waits, so the listener must be closed to wake it. However
// the accept loop ends, Serve closes the connections, waits for them, waits
// for a Stop started by the cancellation, and calls Stop last, so no Stop that
// Serve starts reports anything once Serve has returned. A concurrent Stop of
// the application may still report the close error just after that.
func (s *Server) Serve(ctx context.Context, l Listener, cfg ServeConfig) error {
	if err := s.set(ctx, l, cfg.Errors); err != nil {
		return err
	}
	if cfg.Finished != nil {
		defer cfg.Finished()
	}
	defer cfg.Stop()
	defer stoponcancel.Start(ctx, cfg.Stop)()
	var wg sync.WaitGroup
	defer wg.Wait()

	conns := connections.New()
	cfg.PeriodicRunner(func(now time.Time) bool {
		conns.CheckExpirations(now)
		return ctx.Err() == nil
	})
	defer conns.Close()

	serve := func(rw net.Conn) { cfg.ServeConn(conns, rw) }
	acceptloop.Run(ctx, l, &wg, acceptloop.Config{Limits: cfg.Limits, CheckAcceptError: cfg.CheckAcceptError, Errors: cfg.Errors, Serve: serve})
	return nil
}

func (s *Server) set(ctx context.Context, l Listener, errs func(error)) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.served || ctx.Err() != nil {
		return coapNet.ErrServerClosed
	}
	s.served = true
	s.listen = l
	s.errs = errs
	return nil
}

// Served tells whether Serve has taken a listener.
func (s *Server) Served() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.served
}

// Listener returns the listener that Serve has taken and CloseListener has
// not, or nil. Only tests use it.
func (s *Server) Listener() Listener {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.listen
}

func (s *Server) take() Listener {
	s.mu.Lock()
	defer s.mu.Unlock()
	l := s.listen
	s.listen = nil
	return l
}

// CloseListener closes the listener that Serve has taken, if any, and reports
// an error of that close to the Errors of that Serve. Only the first call
// closes it, and every call, also a concurrent one, returns only once that
// close has finished. The Close of the listener must not call CloseListener of
// the same server: it would wait for itself.
func (s *Server) CloseListener() {
	closeonce.StopListener(&s.closer, s.take, s.reportError)
}

// reportError reports err of the close of the listener that Serve has taken.
func (s *Server) reportError(err error) {
	s.mu.Lock()
	errs := s.errs
	s.mu.Unlock()
	errs(err)
}

// Conn is a connection of a server.
type Conn interface {
	connections.Connection
	// Run serves the connection until it is closed.
	Run() error
}

// ServeConn passes cc to onNewConn, if set, and runs it, tracked in conns
// while it runs. An error that ends cc is reported to errs with the remote
// address of cc.
func ServeConn[C Conn](conns *connections.Connections, cc C, onNewConn func(C), errs func(error)) {
	if onNewConn != nil {
		onNewConn(cc)
	}
	conns.Store(cc)
	defer conns.Delete(cc)

	if err := cc.Run(); err != nil {
		errs(fmt.Errorf("%v: %w", cc.RemoteAddr(), err))
	}
}

// CloseErrors returns the function that reports to report an error of a close
// of rw that runs in the background, prefixed with network and the remote
// address of rw.
func CloseErrors(report func(error), network string, rw net.Conn) func(error) {
	return func(err error) {
		report(fmt.Errorf("%s: %v: %w", network, rw.RemoteAddr(), err))
	}
}
