package server

import (
	"context"
	"errors"
	"fmt"
	"net"
	"sync"
	"time"

	"github.com/plgd-dev/go-coap/v3/internal/acceptloop"
	"github.com/plgd-dev/go-coap/v3/internal/queuefull"
	"github.com/plgd-dev/go-coap/v3/internal/stoponcancel"
	"github.com/plgd-dev/go-coap/v3/message"
	"github.com/plgd-dev/go-coap/v3/message/pool"
	coapNet "github.com/plgd-dev/go-coap/v3/net"
	"github.com/plgd-dev/go-coap/v3/net/blockwise"
	"github.com/plgd-dev/go-coap/v3/net/monitor/inactivity"
	"github.com/plgd-dev/go-coap/v3/pkg/connections"
	udpClient "github.com/plgd-dev/go-coap/v3/udp/client"
)

// Listener defined used by coap
//
// While the server is full (MaxConnections), Serve does not call
// AcceptWithContext. A listener that also has a method
// Done() <-chan struct{}, closed when the listener is closed, as the coapNet
// listeners do, lets Serve return when the listener is closed then; with any
// other listener Serve returns only once a connection frees a slot or Stop is
// called.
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
	ctx    context.Context
	cancel context.CancelFunc
	cfg    *Config

	reportCloseError func(error)
	listenMutex      sync.Mutex
	listen           Listener
	// served is set by the first Serve: a server serves once (ErrServerClosed).
	served bool
}

// A Option sets options such as credentials, codec and keepalive parameters, etc.
type Option interface {
	DTLSServerApply(cfg *Config)
}

func New(opt ...Option) *Server {
	cfg := DefaultConfig
	for _, o := range opt {
		o.DTLSServerApply(&cfg)
	}

	ctx, cancel := context.WithCancel(cfg.Ctx)
	if cfg.Errors == nil {
		cfg.Errors = func(error) {
			// default no-op
		}
	}

	if cfg.GetMID == nil {
		cfg.GetMID = message.GetMID
	}

	if cfg.GetToken == nil {
		cfg.GetToken = message.GetToken
	}

	if cfg.CreateInactivityMonitor == nil {
		cfg.CreateInactivityMonitor = func() udpClient.InactivityMonitor {
			return inactivity.NewNilMonitor[*udpClient.Conn]()
		}
	}

	if cfg.MessagePool == nil {
		cfg.MessagePool = pool.New(0, 0)
	}

	errorsFunc := cfg.Errors
	// assign updated func to cfg.errors so cfg.handler also uses the updated error handler
	cfg.Errors = func(err error) {
		var acceptErr *coapNet.DTLSAcceptError
		if !errors.As(err, &acceptErr) && coapNet.IsCancelOrCloseError(err) {
			// this error was produced by cancellation context or closing connection.
			return
		}
		errorsFunc(fmt.Errorf("dtls: %w", err))
	}

	return &Server{
		ctx:              ctx,
		cancel:           cancel,
		cfg:              &cfg,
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

func (s *Server) checkAcceptError(err error) bool {
	if err == nil {
		return true
	}
	var acceptErr *coapNet.DTLSAcceptError
	switch {
	case errors.As(err, &acceptErr):
		s.cfg.Errors(fmt.Errorf("cannot accept connection: %w", err))
		return true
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

func (s *Server) serveConnection(connections *connections.Connections, rw net.Conn) {
	inactivityMonitor := s.cfg.CreateInactivityMonitor()
	requestMonitor := s.cfg.RequestMonitor
	dtlsConn := coapNet.NewDTLSServerConn(rw, func(err error) {
		s.reportCloseError(fmt.Errorf("dtls: %v: %w", rw.RemoteAddr(), err))
	})
	cc := s.createConn(dtlsConn, inactivityMonitor, requestMonitor)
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
	if _, err := s.cfg.QBlockwiseConfig.Resolve(); err != nil {
		return err
	}
	if err := blockwise.ValidateQBlockwiseConfig(s.cfg.QBlockwiseMode, s.cfg.BlockwiseEnable); err != nil {
		return err
	}
	if s.cfg.BlockwiseSZX > blockwise.SZX1024 {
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

// receivedMessageQueueSize is the size of the received message queue of a
// connection (see queuefull.ReceivedMessageQueueSize).
func (s *Server) receivedMessageQueueSize() int {
	return queuefull.ReceivedMessageQueueSize(s.cfg.ReceivedMessageQueueSize, s.cfg.QBlockwiseMode, s.cfg.QBlockwiseConfig)
}

func (s *Server) createConn(connection *coapNet.Conn, inactivityMonitor udpClient.InactivityMonitor, requestMonitor udpClient.RequestMonitorFunc) *udpClient.Conn {
	createBlockWise := func(*udpClient.Conn) *blockwise.BlockWise[*udpClient.Conn] {
		return nil
	}
	if s.cfg.BlockwiseEnable {
		createBlockWise = func(cc *udpClient.Conn) *blockwise.BlockWise[*udpClient.Conn] {
			v := cc
			bw := blockwise.New(
				v,
				s.cfg.BlockwiseTransferTimeout,
				s.cfg.Errors,
				func(token message.Token) (*pool.Message, bool) {
					return v.GetObservationRequest(token)
				},
			)
			bw.SetReceivingMessagesCacheMaxEntries(s.cfg.BlockwiseReceivingMessagesCacheMaxEntries)
			bw.SetMaxReceiveBodySize(s.cfg.BlockwiseMaxReceiveBodySize)
			bw.SetRequireBlock2ETag(s.cfg.BlockwiseRequireBlock2ETag)
			bw.SetSendingMessagesCacheMaxEntries(s.cfg.BlockwiseSendingMessagesCacheMaxEntries)
			return bw
		}
	}
	session := newServerSession(
		s.ctx,
		connection,
		s.cfg.MaxMessageSize,
		s.cfg.MTU,
		s.cfg.WriteTimeout,
		s.cfg.Errors,
	)
	cfg := udpClient.DefaultConfig
	cfg.TransmissionNStart = s.cfg.TransmissionNStart
	cfg.TransmissionAcknowledgeTimeout = s.cfg.TransmissionAcknowledgeTimeout
	cfg.TransmissionAcknowledgeRandomFactor = s.cfg.TransmissionAcknowledgeRandomFactor
	cfg.TransmissionMaxRetransmit = s.cfg.TransmissionMaxRetransmit
	cfg.MaxPendingMessages = s.cfg.MaxPendingMessages
	cfg.ResponseMessageCacheMaxEntries = s.cfg.ResponseMessageCacheMaxEntries
	cfg.LegacyACKBlock2Continuation = s.cfg.LegacyACKBlock2Continuation
	cfg.QBlockwiseMode = s.cfg.QBlockwiseMode
	cfg.QBlockwiseConfig = s.cfg.QBlockwiseConfig
	cfg.QBlockwiseSecure = true
	cfg.MTU = s.cfg.MTU
	cfg.Handler = s.cfg.Handler
	cfg.BlockwiseSZX = s.cfg.BlockwiseSZX
	cfg.Errors = s.cfg.Errors
	cfg.Debug = s.cfg.Debug
	cfg.GetMID = s.cfg.GetMID
	cfg.GetToken = s.cfg.GetToken
	cfg.MessagePool = s.cfg.MessagePool
	cfg.OSCORE = s.cfg.OSCORE
	cfg.OSCOREProxy = s.cfg.OSCOREProxy
	cfg.OSCOREErrorResponses = s.cfg.OSCOREErrorResponses
	cfg.OSCOREOuterBlockwise = s.cfg.OSCOREOuterBlockwise
	cfg.OSCOREOuterBlockwiseMaxReassembledPayloadSize = s.cfg.OSCOREOuterBlockwiseMaxReassembledPayloadSize
	cfg.ReceivedMessageQueueSize = s.receivedMessageQueueSize()
	cfg.ProcessReceivedMessage = s.cfg.ProcessReceivedMessage

	cc := udpClient.NewConnWithOpts(
		session,
		&cfg,
		udpClient.WithBlockWise(createBlockWise),
		udpClient.WithInactivityMonitor(inactivityMonitor),
		udpClient.WithRequestMonitor(requestMonitor),
		// One connection is one DTLS association, which keeps its exchanges
		// when the DTLS layer moves the peer to a new address.
		udpClient.WithAssociationPeerIdentity(),
	)

	return cc
}
