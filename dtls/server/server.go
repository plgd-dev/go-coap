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
//
// An error of AcceptWithContext that matches coapNet.ErrListenerIsClosed,
// and is neither a DTLSAcceptError nor a DTLSConnectionAttemptError, means
// that the listener is closed: Serve returns. Any other error is reported,
// and the next accept waits (5 ms, doubling up to 1 s), unless it is a
// coapNet.DTLSConnectionAttemptError, whatever it wraps: one connection
// attempt caused it, so it is reported, at most 10 times in a fixed window of
// a second (so up to 20 within a second that spans two windows), and the next
// accept follows at once. The number of refusals not reported is reported
// with the next refusal that is, or when Serve returns. The coapNet DTLS
// listeners return that error for an attempt that pion/dtls v3 refused.
//
// A custom listener must mark the error of an attempt that one peer caused,
// such as one that the OnConnectionAttempt callback of pion/dtls v3 refused,
// by returning nil, &coapNet.DTLSConnectionAttemptError{Err: err}. Serve used
// to retry every such error at once; an unmarked one is now taken for a
// failure of the listener, so the next accept waits, and peers that keep
// being refused stretch that wait to 1 s between the accepts of all peers of
// the listener.
//
// coapNet.ErrListenerIsClosed is io.EOF: a custom listener that returns an
// io.EOF of one peer unwrapped, or wrapped without
// DTLSConnectionAttemptError, stops the server, so it returns
// coapNet.DTLSConnectionAttemptError{Err: err} for it. A DTLSAcceptError is
// only returned by the coapNet DTLS listeners themselves, for a failed
// listener: it is reported and retried after the wait. Done, if the listener
// has it, also ends that wait; otherwise a listener closed during it is
// noticed only at the next accept.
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
	ctx    context.Context
	cancel context.CancelFunc
	cfg    *Config

	reportCloseError func(error)
	// refusals bounds how often refused connection attempts are reported.
	// Only the accept loop uses it, and a server serves once.
	refusals    refusalReports
	listenMutex sync.Mutex
	listen      Listener
	// served is set by the first Serve: a server serves once (ErrServerClosed).
	served bool
	// connectionServed, when set by a test before Serve, is called last by
	// serveConnection, as it returns.
	connectionServed func()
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
		var attemptErr *coapNet.DTLSConnectionAttemptError
		if !errors.As(err, &acceptErr) && !errors.As(err, &attemptErr) && coapNet.IsCancelOrCloseError(err) {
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

// checkAcceptError returns what the accept loop does after an accept that
// returned err. An error that one connection attempt caused, such as one
// refused by the OnConnectionAttempt callback of pion/dtls v3, is reported,
// at most refusalReportBurst times per refusalReportInterval, and retried
// without a wait (acceptloop.Continue): the next Accept waits for another
// attempt. The error handler runs in the accept loop, so a slow one still
// delays accepting the connections of all peers. Any other
// error of an open listener, such as a DTLSAcceptError after its socket
// failed, may persist: it is reported, and the next accept waits
// (acceptloop.Backoff), which also bounds how often it is reported.
func (s *Server) checkAcceptError(err error) acceptloop.Action {
	if err == nil {
		return acceptloop.Continue
	}
	var attemptErr *coapNet.DTLSConnectionAttemptError
	var acceptErr *coapNet.DTLSAcceptError
	switch {
	case s.ctx.Err() != nil:
		// The server stops: the error that ends Accept is not reported.
		return s.stopAccepting()
	case errors.As(err, &attemptErr):
		// Checked first: the error of a refused attempt may wrap any error,
		// also a closed connection or a DTLSAcceptError of another
		// operation. A refusal costs a peer one datagram, so the reports are
		// rate-limited, unlike those of failed handshakes.
		s.reportRefusal(time.Now(), err)
		return acceptloop.Continue
	case errors.As(err, &acceptErr):
		// The listener is still open, even if the error wraps io.EOF or
		// net.ErrClosed: reported, and retried after a backoff below.
	case errors.Is(err, coapNet.ErrListenerIsClosed):
		// Only ErrListenerIsClosed: an error that merely wraps net.ErrClosed
		// may come from one attempt of a listener that does not mark it.
		return s.stopAccepting()
	}
	// A DTLSAcceptError, or another error of the listener. Reported without
	// the filter of close errors: an unmarked error that wraps net.ErrClosed
	// is retried, so it must not be retried silently.
	s.reportCloseError(fmt.Errorf("dtls: cannot accept connection: %w", err))
	return acceptloop.Backoff
}

// The reports of refused connection attempts: at most refusalReportBurst
// per refusalReportInterval. A policy that refuses attempts, for example to
// protect against brute force, may refuse many of them, and each would
// otherwise be reported.
const (
	refusalReportInterval = time.Second
	refusalReportBurst    = 10
)

// refusalReports rate-limits the reports of refused connection attempts.
type refusalReports struct {
	// windowEnd ends the current interval; reported counts the refusals
	// reported in it.
	windowEnd time.Time
	reported  int
	// suppressed counts the refusals not reported since the last report.
	suppressed uint64
}

// admit reports whether a refusal at now is reported, and if so how many
// were not reported before it.
func (r *refusalReports) admit(now time.Time) (report bool, suppressed uint64) {
	if !now.Before(r.windowEnd) {
		r.windowEnd = now.Add(refusalReportInterval)
		r.reported = 0
	}
	if r.reported >= refusalReportBurst {
		r.suppressed++
		return false, 0
	}
	r.reported++
	suppressed = r.suppressed
	r.suppressed = 0
	return true, suppressed
}

// reportRefusal reports err of a refused connection attempt, unless
// refusalReportBurst have been reported in the current window of
// refusalReportInterval. The windows are fixed, so the limit is approximate:
// up to twice the burst can be reported within an interval that spans two of
// them. The refusals not reported are counted, and the count is reported
// only with the next refusal that is reported, or by flushRefusals when
// Serve returns.
func (s *Server) reportRefusal(now time.Time, err error) {
	report, suppressed := s.refusals.admit(now)
	if !report {
		return
	}
	if suppressed > 0 {
		s.cfg.Errors(fmt.Errorf("cannot accept connection: %w (%d more refused connection attempts not reported)", err, suppressed))
		return
	}
	s.cfg.Errors(fmt.Errorf("cannot accept connection: %w", err))
}

// flushRefusals reports the number of refused connection attempts that were
// not reported, if any. Serve calls it last, once the accept loop has
// returned, the server has stopped and its connections have finished.
func (s *Server) flushRefusals() {
	if suppressed := s.refusals.suppressed; suppressed > 0 {
		s.refusals.suppressed = 0
		s.cfg.Errors(fmt.Errorf("cannot accept connection: %d more refused connection attempts not reported", suppressed))
	}
}

// stopAccepting stops the server, and so the accept loop.
func (s *Server) stopAccepting() acceptloop.Action {
	s.Stop()
	return acceptloop.Stop
}

func (s *Server) serveConnection(connections *connections.Connections, rw net.Conn) {
	if s.connectionServed != nil {
		defer s.connectionServed()
	}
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
	// The count of refusals not reported is reported last, once the server
	// has stopped and its connections have finished, so an error handler
	// that blocks on it holds up only the return of Serve.
	defer s.flushRefusals()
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
			bw.SetMaxReceiveResponseBodySize(s.cfg.BlockwiseMaxReceiveResponseBodySize)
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
