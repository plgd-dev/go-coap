package server

import (
	"context"
	"errors"
	"fmt"
	"net"

	"github.com/plgd-dev/go-coap/v3/internal/acceptloop"
	"github.com/plgd-dev/go-coap/v3/internal/connserver"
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
//
// Close must not call Stop of the server, nor wait for the connections or
// handlers of the server: Stop waits for that Close, so both would deadlock
// (see Server.Stop).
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

// ErrMaxConnectionsPerHostReached is reported when the server refuses a
// connection because it serves MaxConnectionsPerHost connections of the same
// remote host already.
var ErrMaxConnectionsPerHostReached = coapNet.ErrMaxConnectionsPerHostReached

type Server struct {
	// core serves the listener once and closes it.
	core   connserver.Server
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
	conn := coapNet.NewConnWithErrors(rw, connserver.CloseErrors(s.reportCloseError, "tcp", rw))
	cc := s.createConn(conn, inactivityMonitor, s.cfg.RequestMonitor)
	connserver.ServeConn(connections, cc, s.cfg.OnNewConn, s.cfg.Errors)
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

	cfg := s.cfg.serveConfig()
	cfg.Stop = s.Stop
	cfg.CheckAcceptError = s.checkAcceptError
	cfg.ServeConn = s.serveConnection
	return s.core.Serve(s.ctx, l, cfg)
}

// Stop stops the server without waiting for Serve to return: it cancels the
// server context, which refuses a later Serve (ErrServerClosed), and closes the
// listener. Stop may be called repeatedly and concurrently. Only the first call
// closes the listener, and every call returns only once that close has
// finished, so the port is free once any of them returns. Stop does not wait
// for a close of the listener that the application started itself. The Close
// of the listener passed to Serve must not call Stop: that Stop would wait
// for the close it runs in and deadlock. Nor may that Close wait for the
// connections or handlers of this server: a handler that calls Stop while
// another Stop is closing the listener waits for that Close, which would wait
// for the handler.
func (s *Server) Stop() {
	// Cancelling the context starts the Stop of the stoponcancel watcher of
	// Serve, which may win the race for the listener. Every Stop therefore
	// waits here for the first close; nothing in the close calls back into
	// Stop, so a Stop called from Serve cannot deadlock on it.
	s.cancel()
	s.core.CloseListener()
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
	cfg.RequirePeerCSM = !s.cfg.DisablePeerTCPSignalMessageCSMs
	cfg.CloseSocket = true
	cfg.ConnectionCacheSize = s.cfg.ConnectionCacheSize
	cfg.MaxUnsplitBodySize = s.cfg.MaxUnsplitBodySize
	cfg.MessagePool = s.cfg.MessagePool
	cfg.GetToken = s.cfg.GetToken
	cfg.OSCORE = s.cfg.OSCORE
	cfg.OSCOREProxy = s.cfg.OSCOREProxy
	cfg.OSCOREErrorResponses = s.cfg.OSCOREErrorResponses
	cfg.OSCOREMaxObservations = s.cfg.OSCOREMaxObservations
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
