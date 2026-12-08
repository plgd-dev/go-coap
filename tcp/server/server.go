package server

import (
	"context"
	"errors"
	"fmt"
	"net"
	"sync"
	"time"

	"github.com/plgd-dev/go-coap/v3/internal/connlimit"
	"github.com/plgd-dev/go-coap/v3/internal/handshake"
	"github.com/plgd-dev/go-coap/v3/message"
	"github.com/plgd-dev/go-coap/v3/message/pool"
	coapNet "github.com/plgd-dev/go-coap/v3/net"
	"github.com/plgd-dev/go-coap/v3/net/blockwise"
	"github.com/plgd-dev/go-coap/v3/net/monitor/inactivity"
	"github.com/plgd-dev/go-coap/v3/pkg/connections"
	"github.com/plgd-dev/go-coap/v3/tcp/client"
)

// Listener defined used by coap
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

func (s *Server) checkAcceptError(err error) bool {
	if err == nil {
		return true
	}
	switch {
	case errors.Is(err, coapNet.ErrListenerIsClosed):
		s.Stop()
		return false
	case errors.Is(err, context.DeadlineExceeded), errors.Is(err, context.Canceled):
		select {
		case <-s.ctx.Done():
		default:
			s.cfg.Errors(fmt.Errorf("cannot accept connection: %w", err))
			return true
		}
		return false
	default:
		return true
	}
}

func (s *Server) serveConnection(connections *connections.Connections, limit *connlimit.Limiter, rw net.Conn, attempt *handshake.Attempt) {
	if attempt != nil {
		if err := attempt.Run(s.cfg.HandshakeTimeout); err != nil {
			s.cfg.Errors(fmt.Errorf("%v: handshake failed: %w", rw.RemoteAddr(), err))
			return
		}
	}
	// Only connections that completed their handshake take a slot, so
	// handshakes, which MaxPendingHandshakes bounds, cannot use up the slots.
	if !limit.Acquire(rw) {
		return
	}
	defer limit.Release()
	inactivityMonitor := s.cfg.CreateInactivityMonitor()
	requestMonitor := s.cfg.RequestMonitor
	cc := s.createConn(coapNet.NewConn(rw), inactivityMonitor, requestMonitor)
	if s.cfg.OnNewConn != nil {
		s.cfg.OnNewConn(cc)
	}
	connections.Store(cc)
	defer connections.Delete(cc)

	if err := cc.Run(); err != nil {
		s.cfg.Errors(fmt.Errorf("%v: %w", cc.RemoteAddr(), err))
	}
}

// Serve accepts connections from l and serves them until Stop is called or
// accepting fails. A server serves once: a later Serve returns
// ErrServerClosed. However Serve ends, it stops the server, which closes l, and
// it returns once the connections it accepted have finished.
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
	var wg sync.WaitGroup
	defer wg.Wait()

	connections := connections.New()
	pending := handshake.NewPending(s.cfg.MaxPendingHandshakes)
	limit := connlimit.New(s.cfg.MaxConnections, s.cfg.Errors)
	s.cfg.PeriodicRunner(func(now time.Time) bool {
		connections.CheckExpirations(now)
		return s.ctx.Err() == nil
	})
	defer connections.Close()

	for {
		rw, err := l.AcceptWithContext(s.ctx)
		if ok := s.checkAcceptError(err); !ok {
			return nil
		}
		if err != nil || rw == nil {
			continue
		}
		// Refuse before the handshake when the server is full anyway.
		if !limit.Admit(rw) {
			continue
		}
		var attempt *handshake.Attempt
		if h, ok := rw.(handshake.Conn); ok {
			attempt = pending.Admit(s.ctx, h)
			if attempt == nil {
				_ = rw.Close()
				return nil
			}
		}
		wg.Add(1)
		go func() {
			defer wg.Done()
			s.serveConnection(connections, limit, rw, attempt)
		}()
	}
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
