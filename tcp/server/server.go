package server

import (
	"context"
	"errors"
	"fmt"
	"net"
	"sync"
	"time"

	"github.com/plgd-dev/go-coap/v3/internal/acceptloop"
	"github.com/plgd-dev/go-coap/v3/internal/stoponcancel"
	"github.com/plgd-dev/go-coap/v3/message"
	"github.com/plgd-dev/go-coap/v3/message/pool"
	coapNet "github.com/plgd-dev/go-coap/v3/net"
	"github.com/plgd-dev/go-coap/v3/net/blockwise"
	"github.com/plgd-dev/go-coap/v3/net/monitor/inactivity"
	"github.com/plgd-dev/go-coap/v3/pkg/connections"
	"github.com/plgd-dev/go-coap/v3/tcp/client"
)

// Listener defined used by coap
//
// While the server is full (MaxConnections), Serve does not call
// AcceptWithContext. A listener that also has a method
// Done() <-chan struct{}, closed when the listener is closed, as the coapNet
// listeners do, lets Serve return when the listener is closed then; with any
// other listener Serve returns only once a connection frees a slot or Stop is
// called.
//
// An error of AcceptWithContext that matches coapNet.ErrListenerIsClosed or
// net.ErrClosed means that the listener is closed, as for a net.Listener:
// Serve returns. Any other error is reported, and the next accept waits (5 ms,
// doubling up to 1 s). Done, if the listener has it, also ends that wait;
// otherwise a listener closed during it is noticed only at the next accept.
type Listener interface {
	Close() error
	AcceptWithContext(ctx context.Context) (net.Conn, error)
}

// ErrServerClosed is returned by Serve once the server has served or was
// stopped: a server serves only once.
var ErrServerClosed = coapNet.ErrServerClosed

// ErrMaxConnectionsReached is reported when the server refuses a connection
// because it serves MaxConnections connections already.
var ErrMaxConnectionsReached = coapNet.ErrMaxConnectionsReached

type Server struct {
	listenMutex sync.Mutex
	listen      Listener
	// served is set by the first Serve: a server serves once (ErrServerClosed).
	served bool
	ctx    context.Context
	cancel context.CancelFunc
	cfg    *Config
	// reportCloseError reports, unfiltered, as the DTLS server does, a
	// connection close that runs in the background and an accept error of
	// an open listener.
	reportCloseError func(error)
}

// A Option sets options such as credentials, codec and keepalive parameters, etc.
type Option interface {
	TCPServerApply(cfg *Config)
}

func New(opt ...Option) *Server {
	cfg := DefaultConfig
	for _, o := range opt {
		o.TCPServerApply(&cfg)
	}

	ctx, cancel := context.WithCancel(cfg.Ctx)

	if cfg.CreateInactivityMonitor == nil {
		cfg.CreateInactivityMonitor = func() client.InactivityMonitor {
			return inactivity.NewNilMonitor[*client.Conn]()
		}
	}
	if cfg.MessagePool == nil {
		cfg.MessagePool = pool.New(0, 0)
	}

	if cfg.Errors == nil {
		cfg.Errors = func(error) {
			// default no-op
		}
	}
	if cfg.GetToken == nil {
		cfg.GetToken = message.GetToken
	}
	errorsFunc := cfg.Errors
	// assign updated func to opts.errors so opts.handler also uses the updated error handler
	cfg.Errors = func(err error) {
		if coapNet.IsCancelOrCloseError(err) {
			// this error was produced by cancellation context or closing connection.
			return
		}
		errorsFunc(fmt.Errorf("tcp: %w", err))
	}

	return &Server{
		ctx:    ctx,
		cancel: cancel,
		cfg:    &cfg,

		reportCloseError: errorsFunc,
	}
}

func (s *Server) checkAndSetListener(l Listener) error {
	s.listenMutex.Lock()
	defer s.listenMutex.Unlock()
	// A server serves once: the end of Serve stops it for good.
	if s.served || s.ctx.Err() != nil {
		return ErrServerClosed
	}
	s.served = true
	s.listen = l
	return nil
}

func (s *Server) popListener() Listener {
	s.listenMutex.Lock()
	defer s.listenMutex.Unlock()
	l := s.listen
	s.listen = nil
	return l
}

// checkAcceptError returns what the accept loop does after an accept that
// returned err. An error of an open listener is reported, and the next accept
// waits (acceptloop.Backoff): a TCP or TLS listener fails because of the
// listener or the system, for example when no file descriptor is free, and
// accepting again at once would fail again, at full speed, until that ends.
// The delay also bounds how often such an error is reported.
func (s *Server) checkAcceptError(err error) acceptloop.Action {
	if err == nil {
		return acceptloop.Continue
	}
	// Unlike DTLS, where pion/dtls v3 may return the error of one refused
	// attempt, net.ErrClosed from a TCP listener means it is closed.
	if errors.Is(err, coapNet.ErrListenerIsClosed) || errors.Is(err, net.ErrClosed) {
		s.Stop()
		return acceptloop.Stop
	}
	if s.ctx.Err() != nil {
		return acceptloop.Stop
	}
	// Reported unfiltered, as the DTLS server does: an open listener may
	// fail with an error that wraps a cancellation, which the filter of
	// s.cfg.Errors would drop.
	s.reportCloseError(fmt.Errorf("tcp: cannot accept connection: %w", err))
	return acceptloop.Backoff
}

func (s *Server) serveConnection(connections *connections.Connections, rw net.Conn) {
	inactivityMonitor := s.cfg.CreateInactivityMonitor()
	requestMonitor := s.cfg.RequestMonitor
	conn := coapNet.NewConnWithErrors(rw, func(err error) {
		s.reportCloseError(fmt.Errorf("tcp: %v: %w", rw.RemoteAddr(), err))
	})
	cc := s.createConn(conn, inactivityMonitor, requestMonitor)
	if s.cfg.OnNewConn != nil {
		s.cfg.OnNewConn(cc)
	}
	connections.Store(cc)
	defer connections.Delete(cc)

	if err := cc.Run(); err != nil {
		s.cfg.Errors(fmt.Errorf("%v: %w", cc.RemoteAddr(), err))
	}
}

// Serve accepts connections from l and serves them until Stop is called, the
// server context (options.WithContext) is cancelled, or accepting fails. A
// server serves once: a later Serve returns ErrServerClosed. Cancelling the
// server context stops the server as Stop does: it closes l, also while Serve
// waits in Accept, and closes the connections. However Serve ends, it stops the
// server, which closes l, and it returns once the connections it accepted have
// finished.
func (s *Server) Serve(l Listener) error {
	if s.cfg.BlockwiseSZX > blockwise.SZXBERT {
		return errors.New("invalid blockwiseSZX")
	}

	err := s.checkAndSetListener(l)
	if err != nil {
		return err
	}
	defer func() {
		s.Stop()
	}()
	// A cancelled server context stops the server as Stop does: Accept does
	// not watch the context while it waits, so the listener must be closed to
	// wake it. Serve waits for that Stop, so it reports nothing once Serve has
	// returned.
	defer stoponcancel.Start(s.ctx, s.Stop)()
	var wg sync.WaitGroup
	defer wg.Wait()

	connections := connections.New()
	s.cfg.PeriodicRunner(func(now time.Time) bool {
		connections.CheckExpirations(now)
		return s.ctx.Err() == nil
	})
	defer connections.Close()

	serve := func(rw net.Conn) { s.serveConnection(connections, rw) }
	acceptloop.Run(s.ctx, l, &wg, acceptloop.Config{Limits: s.cfg.acceptLimits(), CheckAcceptError: s.checkAcceptError, Errors: s.cfg.Errors, Serve: serve})
	return nil
}

// Stop stops the server without waiting for Serve to return: it cancels the
// server context, which refuses a later Serve (ErrServerClosed), and closes the
// listener. Stop may be called repeatedly and concurrently. Only the first call
// closes the listener, and unlike the UDP server's Stop, the other calls do not
// wait for that close to finish.
func (s *Server) Stop() {
	s.cancel()
	l := s.popListener()
	if l == nil {
		return
	}
	if err := l.Close(); err != nil {
		s.cfg.Errors(fmt.Errorf("cannot close listener: %w", err))
	}
}

func (s *Server) createConn(connection *coapNet.Conn, inactivityMonitor client.InactivityMonitor, requestMonitor client.RequestMonitorFunc) *client.Conn {
	createBlockWise := func(*client.Conn) *blockwise.BlockWise[*client.Conn] {
		return nil
	}
	if s.cfg.BlockwiseEnable {
		createBlockWise = func(cc *client.Conn) *blockwise.BlockWise[*client.Conn] {
			bw := blockwise.New(
				cc,
				s.cfg.BlockwiseTransferTimeout,
				s.cfg.Errors,
				func(message.Token) (*pool.Message, bool) {
					return nil, false
				},
			)
			bw.SetReceivingMessagesCacheMaxEntries(s.cfg.BlockwiseReceivingMessagesCacheMaxEntries)
			bw.SetMaxReceiveBodySize(s.cfg.BlockwiseMaxReceiveBodySize)
			bw.SetMaxReceiveResponseBodySize(s.cfg.BlockwiseMaxReceiveResponseBodySize)
			bw.SetRequireBlock2ETag(s.cfg.BlockwiseRequireBlock2ETag)
			bw.SetSendingMessagesCacheMaxEntries(s.cfg.BlockwiseSendingMessagesCacheMaxEntries)
			return bw
		}
	}
	cfg := client.DefaultConfig
	cfg.Ctx = s.ctx
	cfg.Handler = s.cfg.Handler
	cfg.MaxMessageSize = s.cfg.MaxMessageSize
	cfg.Errors = s.cfg.Errors
	cfg.BlockwiseSZX = s.cfg.BlockwiseSZX
	cfg.DisablePeerTCPSignalMessageCSMs = s.cfg.DisablePeerTCPSignalMessageCSMs
	cfg.DisableTCPSignalMessageCSM = s.cfg.DisableTCPSignalMessageCSM
	cfg.CloseSocket = true
	cfg.ConnectionCacheSize = s.cfg.ConnectionCacheSize
	cfg.MessagePool = s.cfg.MessagePool
	cfg.GetToken = s.cfg.GetToken
	cfg.OSCORE = s.cfg.OSCORE
	cfg.OSCOREErrorResponses = s.cfg.OSCOREErrorResponses
	cfg.WriteTimeout = s.cfg.WriteTimeout
	cfg.ProcessReceivedMessage = s.cfg.ProcessReceivedMessage
	cfg.ReceivedMessageQueueSize = s.cfg.ReceivedMessageQueueSize
	cc := client.NewConnWithOpts(
		connection,
		&cfg,
		client.WithBlockWise(createBlockWise),
		client.WithInactivityMonitor(inactivityMonitor),
		client.WithRequestMonitor(requestMonitor),
	)

	return cc
}
