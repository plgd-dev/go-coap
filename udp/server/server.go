package server

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"net"
	"slices"
	"strconv"
	"sync"
	"time"

	"github.com/plgd-dev/go-coap/v3/internal/queuefull"
	"github.com/plgd-dev/go-coap/v3/internal/writecontext"
	"github.com/plgd-dev/go-coap/v3/message"
	"github.com/plgd-dev/go-coap/v3/message/pool"
	coapNet "github.com/plgd-dev/go-coap/v3/net"
	"github.com/plgd-dev/go-coap/v3/net/blockwise"
	"github.com/plgd-dev/go-coap/v3/net/monitor/inactivity"
	"github.com/plgd-dev/go-coap/v3/net/oscore"
	"github.com/plgd-dev/go-coap/v3/net/responsewriter"
	pkgMath "github.com/plgd-dev/go-coap/v3/pkg/math"
	coapSync "github.com/plgd-dev/go-coap/v3/pkg/sync"
	"github.com/plgd-dev/go-coap/v3/pkg/sync/atomic"
	"github.com/plgd-dev/go-coap/v3/udp/client"
	"github.com/plgd-dev/go-coap/v3/udp/coder"
)

// ErrServerClosed is returned by Serve once the server has served or was
// stopped: a server serves only once.
var ErrServerClosed = coapNet.ErrServerClosed

type Server struct {
	doneCtx           context.Context
	ctx               context.Context
	multicastRequests *client.RequestsMap
	multicastHandler  *coapSync.Map[uint64, *multicastResponseHandler]
	serverStartedChan chan struct{}
	doneCancel        context.CancelFunc
	cancel            context.CancelFunc

	// queueFull rate-limits reports of messages dropped for a full received
	// message queue (see reportQueueFull).
	queueFull queuefull.Reporter

	connsMutex sync.Mutex
	conns      map[string]*client.Conn
	// peerConns lists, per remote endpoint (endpointKeyOn), the open
	// connections in conns, oldest first, so a datagram sent to a wildcard
	// local address (multicast or broadcast) continues on the peer's connection.
	peerConns map[string][]peerConn
	// wildcardLocalKeys holds, per conn keyed by a wildcard local address, the key (connKeyOn) of the
	// concrete local address it took its first unicast datagram for (see adoptLocalAddr).
	wildcardLocalKeys map[*client.Conn]string
	broadcastAddrs    *broadcastAddrs
	// openPeers and closingPeers count, per remote endpoint (endpointKeyOn),
	// the connections whose close has not started yet and those whose close
	// (waiting for active handlers, then OnClose callbacks) is still running,
	// whatever local address (wildcard or concrete) they were keyed by.
	openPeers    map[string]int
	closingPeers map[string]int
	// closingTotal counts connections whose close (waiting for active handlers,
	// then OnClose callbacks) is still running; at maxClosingConns only a
	// replacement for a peer with one closing connection and no open one is
	// admitted, and only below twice maxClosingConns (closingAdmissionErr).
	closingTotal int
	// maxClosingConns and maxClosingConnsPerPeer are the resolved
	// cfg.ClosingConnectionsLimit.
	maxClosingConns        int
	maxClosingConnsPerPeer int
	pendingCloses          map[<-chan struct{}]struct{}
	messageIDs             *endpointMessageIDs
	nextMIDOverflowWarning time.Time
	// nextClosingLimitWarning rate-limits ErrClosingConnectionsLimit reports.
	nextClosingLimitWarning time.Time
	// nextMaxConnectionsWarning rate-limits ErrMaxConnectionsReached reports.
	nextMaxConnectionsWarning time.Time
	// nextPeerClosingWarning rate-limits ErrPeerClosingConnectionsLimit reports.
	nextPeerClosingWarning time.Time

	listenMutex sync.Mutex
	listen      *coapNet.UDPConn
	// served is set by the first Serve and stopped by Stop: a server serves
	// once (ErrServerClosed).
	served  bool
	stopped bool
	// stopListener makes concurrent Stop calls return only once the listener
	// is closed.
	stopListener    sync.Once
	stopListenerErr error

	cfg *Config
}

// A Option sets options such as credentials, codec and keepalive parameters, etc.
type Option interface {
	UDPServerApply(cfg *Config)
}

func New(opt ...Option) *Server {
	cfg := DefaultConfig
	for _, o := range opt {
		o.UDPServerApply(&cfg)
	}
	if isNoRequestMonitor(cfg.RequestMonitor) {
		// Running the default monitor would only count as an active handler on
		// the read path that all connections share, deferring OnClose callbacks
		// for no work of the user.
		cfg.RequestMonitor = nil
	}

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
		cfg.CreateInactivityMonitor = func() client.InactivityMonitor {
			return inactivity.NewNilMonitor[*client.Conn]()
		}
	}
	if cfg.MessagePool == nil {
		cfg.MessagePool = pool.New(0, 0)
	}

	closingLimit := cfg.ClosingConnectionsLimit.resolve()

	ctx, cancel := context.WithCancel(cfg.Ctx)
	serverStartedChan := make(chan struct{})

	doneCtx, doneCancel := context.WithCancel(context.Background())
	errorsFunc := cfg.Errors
	cfg.Errors = func(err error) {
		if coapNet.IsCancelOrCloseError(err) {
			// this error was produced by cancellation context or closing connection.
			return
		}
		errorsFunc(fmt.Errorf("udp: %w", err))
	}
	return &Server{
		ctx:                    ctx,
		cancel:                 cancel,
		multicastHandler:       coapSync.NewMap[uint64, *multicastResponseHandler](),
		multicastRequests:      coapSync.NewMap[uint64, *pool.Message](),
		serverStartedChan:      serverStartedChan,
		doneCtx:                doneCtx,
		doneCancel:             doneCancel,
		conns:                  make(map[string]*client.Conn),
		peerConns:              make(map[string][]peerConn),
		wildcardLocalKeys:      make(map[*client.Conn]string),
		broadcastAddrs:         newBroadcastAddrs(),
		openPeers:              make(map[string]int),
		closingPeers:           make(map[string]int),
		maxClosingConns:        closingLimit.MaxTotal,
		maxClosingConnsPerPeer: closingLimit.MaxPerPeer,
		pendingCloses:          make(map[<-chan struct{}]struct{}),
		messageIDs:             newEndpointMessageIDs(cfg.EndpointMessageIDCache.MaxEntries, cfg.EndpointMessageIDCache.Unlimited),

		cfg: &cfg,
	}
}

func (s *Server) checkAndSetListener(l *coapNet.UDPConn) error {
	s.listenMutex.Lock()
	defer s.listenMutex.Unlock()
	// A server serves once: Stop and the end of Serve cancel its context for
	// good, which also refuses every new connection.
	if s.served || s.stopped || s.ctx.Err() != nil {
		return ErrServerClosed
	}
	s.served = true
	s.listen = l
	close(s.serverStartedChan)
	return nil
}

// closeConnection closes cc and starts its server-side close (unless cc was
// not created by the server).
func (s *Server) closeConnection(cc *client.Conn) {
	if err := cc.Close(); err != nil {
		s.cfg.Errors(fmt.Errorf("cannot close connection: %w", err))
	}
	// Start the server-side close right away (it does not wait for OnClose), so
	// the connection counts against maxClosingConns before the next datagram
	// is admitted.
	if closeFn := getClose(cc); closeFn != nil {
		closeFn()
	}
}

func (s *Server) shouldPropagateError(err error) bool {
	return s.ctx.Err() == nil && !coapNet.IsCancelOrCloseError(err)
}

func isMalformedMessageError(err error) bool {
	var malformedErr *client.MalformedMessageError
	return errors.As(err, &malformedErr)
}

func makeResetDatagram(mid int32) ([]byte, error) {
	if !message.ValidateMID(mid) {
		return nil, fmt.Errorf("invalid reset mid: %v", mid)
	}
	d := make([]byte, 4)
	// Ver=1, Type=RST(3), TKL=0
	d[0] = 0x70
	// Code=0.00 Empty
	d[1] = 0x00
	midU16, err := pkgMath.SafeCastTo[uint16](mid)
	if err != nil {
		return nil, fmt.Errorf("invalid reset mid: %w", err)
	}
	binary.BigEndian.PutUint16(d[2:4], midU16)
	return d, nil
}

func (s *Server) maybeRejectMalformedConfirmable(l *coapNet.UDPConn, cc *client.Conn, cm *coapNet.ControlMessage, processErr error) {
	if !isMalformedMessageError(processErr) {
		return
	}
	var malformedErr *client.MalformedMessageError
	if !errors.As(processErr, &malformedErr) {
		return
	}
	if malformedErr.InvalidVersion {
		// RFC 7252 §3: unknown CoAP versions MUST be silently ignored.
		return
	}
	if !malformedErr.HasHeader {
		return
	}
	if malformedErr.Type != message.Confirmable {
		return
	}
	if !message.ValidateMID(malformedErr.MessageID) {
		return
	}

	raddr, ok := cc.RemoteAddr().(*net.UDPAddr)
	if !ok || raddr == nil {
		return
	}

	resetDatagram, err := makeResetDatagram(malformedErr.MessageID)
	if err != nil {
		s.cfg.Errors(fmt.Errorf("%v: cannot build reset for malformed confirmable packet: %w", cc.RemoteAddr(), err))
		return
	}
	ctx, cancel := writecontext.New(context.Background(), s.ctx, s.cfg.WriteTimeout)
	defer cancel()
	writeOpts := []coapNet.UDPWriteOption{coapNet.WithContext(ctx), coapNet.WithRemoteAddr(raddr)}
	rstCM := resetControlMessage(cm, cc.ReplyInterface(cm))
	if session, ok := cc.Session().(*Session); ok {
		rstCM = session.withLocalIP(rstCM)
	}
	if rstCM != nil {
		writeOpts = append(writeOpts, coapNet.WithControlMessage(rstCM))
	}
	if err := l.WriteWithOptions(resetDatagram, writeOpts...); err != nil {
		s.cfg.Errors(fmt.Errorf("%v: cannot send reset for malformed confirmable packet: %w", cc.RemoteAddr(), err))
	}
}

func isUnknownVersionError(err error) bool {
	var malformedErr *client.MalformedMessageError
	if errors.As(err, &malformedErr) {
		return malformedErr.InvalidVersion
	}
	return errors.Is(err, coder.ErrMessageInvalidVersion)
}

type incomingDatagram struct {
	buf   []byte
	raddr *net.UDPAddr
	cm    *coapNet.ControlMessage
}

func (s *Server) readIncomingDatagram(l *coapNet.UDPConn, buf []byte) (incomingDatagram, error) {
	var raddr *net.UDPAddr
	var cm *coapNet.ControlMessage
	n, err := l.ReadWithOptions(buf, coapNet.WithContext(s.ctx), coapNet.WithGetControlMessage(&cm), coapNet.WithGetRemoteAddr(&raddr))
	if err != nil {
		return incomingDatagram{}, err
	}
	return incomingDatagram{
		buf:   buf[:n],
		raddr: raddr,
		cm:    cm,
	}, nil
}

func (s *Server) resolvePacketLocalAddr(l *coapNet.UDPConn, cm *coapNet.ControlMessage) (*net.UDPAddr, error) {
	// UDPConn.LocalAddr() only takes into account the address it is bound to.
	// In the case of a wildcard address, the actual destination address is in the control message.
	// On server-initiated exchanges, listener's LocalAddr can be used as the client has no assumptions of the source.
	laddr, err := s.getListenerLocalAddr(l)
	if err != nil {
		return nil, err
	}
	// Like a multicast destination, a broadcast one addresses a group (RFC
	// 7252 section 8): it is marked, so the conn neither replies from it nor
	// remembers it as its local address.
	if cm != nil && s.broadcastAddrs.isBroadcast(cm.Dst) {
		cm.Group = true
	}
	// A group destination does not identify a local address: keep the wildcard
	// address so that it never becomes a conn key.
	if cm != nil && len(cm.Dst) > 0 && !cm.IsGroup() {
		laddr.IP = cm.Dst
	}
	return laddr, nil
}

// isUnprotectableGroupRequest reports whether err rejected a group request
// that OSCORE cannot protect, such as a Q-Block2 request sent to a multicast or
// broadcast address (RFC 9177 section 4.8). Such a request is dropped before
// any authentication, so anyone can send it with the source address of a peer.
func isUnprotectableGroupRequest(cm *coapNet.ControlMessage, err error) bool {
	return cm.IsGroup() && errors.Is(err, oscore.ErrUnsupportedOption)
}

// handlePacketError handles an error of processing a datagram on cc, which
// the datagram created when created is set.
func (s *Server) handlePacketError(l *coapNet.UDPConn, cc *client.Conn, created bool, cm *coapNet.ControlMessage, err error) {
	s.handleProcessError(l, cc, cm, err)
	if created && (isMalformedMessageError(err) || isUnprotectableGroupRequest(cm, err)) {
		// handleProcessError keeps the conn open, which is not kept for a
		// datagram that only created it.
		s.closeConnection(cc)
	}
}

// receivedMessageQueueSize is the size of the received message queue of a
// connection (see queuefull.ReceivedMessageQueueSize).
func (s *Server) receivedMessageQueueSize() int {
	return queuefull.ReceivedMessageQueueSize(s.cfg.ReceivedMessageQueueSize, s.cfg.QBlockwiseMode, s.cfg.QBlockwiseConfig)
}

// reportQueueFull reports messages dropped for a full received message queue
// at most once a second (see queuefull.Reporter). Only Serve calls it.
func (s *Server) reportQueueFull(remoteAddr net.Addr, err error) {
	s.queueFull.Report(s.cfg.Errors, remoteAddr, err)
}

func (s *Server) handleProcessError(l *coapNet.UDPConn, cc *client.Conn, cm *coapNet.ControlMessage, err error) {
	if errors.Is(err, client.ErrReceivedMessageQueueFull) {
		s.reportQueueFull(cc.RemoteAddr(), err)
		return
	}
	if isMalformedMessageError(err) {
		s.maybeRejectMalformedConfirmable(l, cc, cm, err)
		if isUnknownVersionError(err) {
			// RFC 7252 §3: unknown CoAP versions MUST be silently ignored.
			return
		}
		s.cfg.Errors(fmt.Errorf("%v: dropping malformed packet: %w", cc.RemoteAddr(), err))
		return
	}
	if isUnprotectableGroupRequest(cm, err) {
		// It may reach a conn that findPeerConn shares with unicast exchanges
		// of the peer, so it does not close that conn; Serve closes one it
		// created for it.
		s.cfg.Errors(fmt.Errorf("%v: dropping group packet: %w", cc.RemoteAddr(), err))
		return
	}
	s.closeConnection(cc)
	s.cfg.Errors(fmt.Errorf("%v: cannot process packet: %w", cc.RemoteAddr(), err))
}

// Serve reads datagrams from l and serves its peers until Stop is called or a
// read fails. A server serves once: a later Serve returns ErrServerClosed.
// However Serve ends, it stops the server, which closes l, and it returns only
// once the OnClose callbacks that the server runs have finished (see Stop). The
// TCP and DTLS servers likewise close their listener when Serve returns.
func (s *Server) Serve(l *coapNet.UDPConn) error {
	if err := s.validateConfig(); err != nil {
		return err
	}

	err := s.checkAndSetListener(l)
	if err != nil {
		return err
	}

	defer func() {
		// However Serve ends, even on a read error that leaves the socket open,
		// the server is done: stop it, which also closes the listener it
		// accepted, and return only once every OnClose callback the server runs
		// has finished.
		s.Stop()
		s.waitForPendingCloses()
		s.doneCancel()
		s.listenMutex.Lock()
		defer s.listenMutex.Unlock()
		s.listen = nil
	}()

	// One extra byte so that an oversized datagram is not silently truncated to
	// MaxMessageSize and is rejected before selecting a peer connection.
	m := make([]byte, uint64(s.cfg.MaxMessageSize)+1)

	s.cfg.PeriodicRunner(func(now time.Time) bool {
		s.handleInactivityMonitors(now)
		return s.ctx.Err() == nil
	})
	// Report the drops that the rate limit has not reported yet.
	defer s.queueFull.Flush(s.cfg.Errors)

	for {
		packet, err := s.readIncomingDatagram(l, m)
		if err != nil {
			if !s.shouldPropagateError(err) {
				return nil
			}
			if coapNet.IsMessageSizeError(err) {
				s.cfg.Errors(fmt.Errorf("cannot read oversized datagram: %w", err))
				continue
			}
			return err
		}
		if int64(len(packet.buf)) > int64(s.cfg.MaxMessageSize) {
			s.cfg.Errors(fmt.Errorf("%v: max message size(%v) was exceeded %v", packet.raddr, s.cfg.MaxMessageSize, len(packet.buf)))
			continue
		}

		laddr, err := s.resolvePacketLocalAddr(l, packet.cm)
		if err != nil {
			return err
		}

		cc, created, err := s.getConnOn(l, packet.raddr, laddr, packet.cm.GetIfIndex(), true)
		if err != nil {
			s.reportGetConnError(packet.raddr, err)
			continue
		}
		err = cc.ProcessNonBlocking(packet.cm, packet.buf)
		if err != nil {
			s.handlePacketError(l, cc, created, packet.cm, err)
			continue
		}
	}
}

func (s *Server) validateConfig() error {
	if err := s.validateEndpointMessageIDCache(); err != nil {
		return err
	}
	if err := validateClosingConnectionsLimit(s.cfg.ClosingConnectionsLimit); err != nil {
		return err
	}
	if s.cfg.BlockwiseSZX > blockwise.SZX1024 {
		return errors.New("invalid blockwiseSZX")
	}
	if _, err := s.cfg.QBlockwiseConfig.Resolve(); err != nil {
		return err
	}
	return blockwise.ValidateQBlockwiseConfig(s.cfg.QBlockwiseMode, s.cfg.BlockwiseEnable)
}

func (s *Server) reportGetConnError(addr *net.UDPAddr, err error) {
	if errors.Is(err, errServerShuttingDown) {
		return
	}
	report := true
	switch {
	case errors.Is(err, ErrPeerClosingConnectionsLimit):
		report = s.shouldReport(&s.nextPeerClosingWarning, time.Now())
	case errors.Is(err, ErrEndpointMessageIDsFull):
		report = s.shouldReportMIDOverflow(time.Now())
	case errors.Is(err, ErrClosingConnectionsLimit):
		report = s.shouldReport(&s.nextClosingLimitWarning, time.Now())
	case errors.Is(err, ErrMaxConnectionsReached):
		report = s.shouldReport(&s.nextMaxConnectionsWarning, time.Now())
	}
	if report {
		s.cfg.Errors(fmt.Errorf("%v: cannot get client connection: %w", addr, err))
	}
}

func (s *Server) validateEndpointMessageIDCache() error {
	cfg := s.cfg.EndpointMessageIDCache
	if cfg.OverflowMode != EndpointMessageIDFailOpen && cfg.OverflowMode != EndpointMessageIDFailClosed {
		return fmt.Errorf("invalid endpoint message ID overflow mode: %d", cfg.OverflowMode)
	}
	if cfg.Unlimited && cfg.MaxEntries != 0 {
		return errors.New("unlimited endpoint message ID cache requires MaxEntries to be zero")
	}
	if !cfg.Unlimited && cfg.MaxEntries == 0 && cfg.OverflowMode == EndpointMessageIDFailClosed {
		return errors.New("zero endpoint message ID cache capacity requires fail-open overflow mode")
	}
	return nil
}

func validateClosingConnectionsLimit(cfg ClosingConnectionsLimitConfig) error {
	if cfg.MaxTotal < 0 {
		return fmt.Errorf("invalid closing connections limit MaxTotal: %d", cfg.MaxTotal)
	}
	if cfg.MaxPerPeer < 0 {
		return fmt.Errorf("invalid closing connections limit MaxPerPeer: %d", cfg.MaxPerPeer)
	}
	return nil
}

func (s *Server) shouldReportMIDOverflow(now time.Time) bool {
	return s.shouldReport(&s.nextMIDOverflowWarning, now)
}

// shouldReport rate-limits an admission warning to once per minute; next is
// guarded by connsMutex.
func (s *Server) shouldReport(next *time.Time, now time.Time) bool {
	s.connsMutex.Lock()
	defer s.connsMutex.Unlock()
	if now.Before(*next) {
		return false
	}
	*next = now.Add(time.Minute)
	return true
}

func (s *Server) getListener() *coapNet.UDPConn {
	s.listenMutex.Lock()
	defer s.listenMutex.Unlock()
	return s.listen
}

func (s *Server) getListenerLocalAddr(l *coapNet.UDPConn) (*net.UDPAddr, error) {
	localAddr, ok := l.LocalAddr().(*net.UDPAddr)
	if !ok || localAddr == nil {
		return nil, fmt.Errorf("unexpected listener local addr type: %T", l.LocalAddr())
	}
	laddrVal := *localAddr
	return &laddrVal, nil
}

// Stop stops the server without waiting for Serve to return or for OnClose
// callbacks. It closes the listener, so its port is free once Stop returns,
// cancels the server context, which refuses new connections for good (a
// stopped server cannot serve again, see ErrServerClosed), and starts the
// close of every connection of the server. Stop may be called repeatedly and
// concurrently: only the first call closes the listener, and every call
// returns only once it is closed. Each call also closes the connections that
// are still open, and closing a connection waits for the writes in flight on
// it, so Stop can wait for them. A connection's OnClose callbacks run once its active handlers (see
// client.Conn.StopReceivedMessageProcessing) have returned. Serve returns only
// after all OnClose callbacks that the server runs when closing its
// connections have finished: wait for Serve to return before releasing
// resources that OnClose callbacks use. A callback added after a connection's
// OnClose callbacks have started runs at once in the goroutine that adds it
// (see Conn.AddOnClose). Serve waits for it when that goroutine is a handler of
// a connection of the server, whose close waits for the handler, but not when
// it is, for example, OnNewConn of a NewConn call racing with Stop or a
// goroutine that a handler started. Serve's read loop has ended while it waits
// for OnClose callbacks, so a callback that waits for a response to a request
// sent through this server gets it only when the request times out, and holds
// up Serve until then. Connections created without a running Serve (for
// example before Stop of a server that never served) have nobody waiting for
// their OnClose callbacks. Stop may be called from a handler or from an
// OnClose callback, but neither may wait for Serve to return, nor for anything
// that waits for it: Serve waits for every OnClose callback, and those wait for
// the handlers of their connection.
func (s *Server) Stop() {
	// Every Stop waits here until the first one has closed the listener, so the
	// port is free once any of them returns. Nothing in it calls back into
	// application code, which may call Stop.
	s.stopListener.Do(s.closeListener)
	if err := s.takeStopListenerErr(); err != nil {
		s.cfg.Errors(fmt.Errorf("cannot close listener: %w", err))
	}
	s.shutdown()
}

// closeListener marks the server stopped and closes its listener. It takes the
// listener before anything wakes Serve, whose teardown forgets it, and marks
// the server stopped in the same critical section, so a Serve starting
// concurrently either has set its listener or returns ErrServerClosed. The
// listener is closed before the connections: a Serve woken by the
// cancellation may return at once, and its caller may bind the port again.
func (s *Server) closeListener() {
	s.listenMutex.Lock()
	l := s.listen
	s.listen = nil
	served := s.served
	s.stopped = true
	s.listenMutex.Unlock()
	if !served {
		// No Serve will run, so none ends the connections' done context.
		s.doneCancel()
	}
	if l != nil {
		err := l.Close()
		s.listenMutex.Lock()
		s.stopListenerErr = err
		s.listenMutex.Unlock()
	}
}

// takeStopListenerErr returns the error of closing the listener, once.
func (s *Server) takeStopListenerErr() error {
	s.listenMutex.Lock()
	defer s.listenMutex.Unlock()
	err := s.stopListenerErr
	s.stopListenerErr = nil
	return err
}

// shutdown cancels the server context and starts the close of every
// connection of the server, without waiting for the closes to finish.
func (s *Server) shutdown() {
	conns, finish := s.detachSessions()
	defer finish()
	for _, cc := range conns {
		s.closeConnection(cc)
	}
}

// detachSessions cancels the server context and unpublishes all connections.
// Under connsMutex, which getOrCreateConn holds while it checks the context, so
// a connection is either in the returned snapshot or never created. The
// detached connections are registered as pending in the same critical section,
// so a concurrent waitForPendingCloses (Serve) cannot observe neither the
// connections nor their closes and return early. The returned finish must be
// called once the closes have started.
func (s *Server) detachSessions() (map[string]*client.Conn, func()) {
	s.connsMutex.Lock()
	defer s.connsMutex.Unlock()
	// cancel only closes channels; AfterFunc callbacks run in their own
	// goroutines, so this is safe under connsMutex.
	s.cancel()
	conns := s.conns
	s.conns = make(map[string]*client.Conn)
	s.peerConns = make(map[string][]peerConn)
	s.wildcardLocalKeys = make(map[*client.Conn]string)
	if len(conns) == 0 {
		return nil, func() {
			// nothing was registered as pending
		}
	}
	detached := make(chan struct{})
	s.pendingCloses[detached] = struct{}{}
	return conns, func() {
		s.connsMutex.Lock()
		delete(s.pendingCloses, detached)
		s.connsMutex.Unlock()
		close(detached)
	}
}

// waitForPendingCloses waits until all started OnClose callbacks have finished,
// including callbacks started while waiting. It must not be called from an
// OnClose callback, so it is only used by Serve.
func (s *Server) waitForPendingCloses() {
	for {
		s.connsMutex.Lock()
		var done <-chan struct{}
		for done = range s.pendingCloses {
			break
		}
		s.connsMutex.Unlock()
		if done == nil {
			return
		}
		<-done
	}
}

const closeKey = "gocoapCloseConnection"

var errServerShuttingDown = errors.New("server is shutting down")

// ErrPeerClosingConnectionsLimit means that no new connection is created for a
// peer because ClosingConnectionsLimitConfig.MaxPerPeer of its connections are
// still closing: waiting for their active handlers to return or running their
// OnClose callbacks.
var ErrPeerClosingConnectionsLimit = errors.New("too many connections of the peer are still waiting for handlers or running OnClose callbacks")

// ErrClosingConnectionsLimit means that no new connection is created because
// too many closed connections are still closing: waiting for their active
// handlers to return or running their OnClose callbacks.
var ErrClosingConnectionsLimit = errors.New("too many closed connections are still waiting for handlers or running OnClose callbacks")

// ErrMaxConnectionsReached means that no new connection is created because the
// server holds MaxConnections connections already.
var ErrMaxConnectionsReached = coapNet.ErrMaxConnectionsReached

func (s *Server) getConns() []*client.Conn {
	s.connsMutex.Lock()
	defer s.connsMutex.Unlock()
	conns := make([]*client.Conn, 0, 32)
	for _, c := range s.conns {
		conns = append(conns, c)
	}
	return conns
}

func (s *Server) handleInactivityMonitors(now time.Time) {
	for _, cc := range s.getConns() {
		select {
		case <-cc.Context().Done():
			if closeFn := getClose(cc); closeFn != nil {
				closeFn()
			}
			continue
		default:
			cc.CheckExpirations(now)
		}
	}
}

func getClose(cc *client.Conn) func() <-chan struct{} {
	v := cc.Context().Value(closeKey)
	if v == nil {
		return nil
	}
	closeFn, ok := v.(func() <-chan struct{})
	if !ok {
		panic(fmt.Errorf("invalid type(%T) of context value for key %s", v, closeKey))
	}
	return closeFn
}

func getConnKey(raddr, laddr *net.UDPAddr) string {
	return connKeyOn(raddr, laddr, 0)
}

// connKeyOn is getConnKey for a datagram that arrived on the interface ifIndex (0 when unknown).
func connKeyOn(raddr, laddr *net.UDPAddr, ifIndex int) string {
	normalizedLocalAddr := *laddr
	if len(normalizedLocalAddr.IP) > 0 && normalizedLocalAddr.IP.IsMulticast() {
		// Multicast destination address does not identify a unique server-side source address.
		// Normalize it to avoid creating one conn key per multicast group.
		normalizedLocalAddr.IP = nil
		normalizedLocalAddr.Zone = ""
	}
	if len(normalizedLocalAddr.IP) > 0 && normalizedLocalAddr.IP.IsUnspecified() {
		// Wildcard listener addresses (0.0.0.0 / ::) are placeholders and do not identify
		// a concrete destination address selected by the kernel for outgoing packets.
		normalizedLocalAddr.IP = nil
		normalizedLocalAddr.Zone = ""
	}
	if ifIndex > 0 && normalizedLocalAddr.IP.IsLinkLocalUnicast() {
		// A link-local address of the server is reachable only on its link, which the
		// interface identifies: an exchange to it is keyed per interface, as one with a
		// link-local peer is.
		normalizedLocalAddr.Zone = strconv.Itoa(ifIndex)
	}
	return endpointKeyOn(raddr, ifIndex) + "-" + normalizedLocalAddr.String()
}

func getEndpointKey(addr *net.UDPAddr) string {
	return endpointKeyOn(addr, 0)
}

// endpointKeyOn returns the key of the remote endpoint addr for a datagram that arrived on the
// interface ifIndex (0 when unknown). An IPv4 link-local address is unique only on its own link
// (RFC 3927, Section 3.2) and, unlike an IPv6 one, carries no zone, so the interface stands in for
// the zone: peers with the same address on two links, or a datagram that forges the address of a
// peer and arrives on another link, get a conn, a message ID sequence and limits of their own.
func endpointKeyOn(addr *net.UDPAddr, ifIndex int) string {
	normalized := *addr
	if ip4 := normalized.IP.To4(); ip4 != nil {
		normalized.Zone = ""
		if ifIndex > 0 && ip4.IsLinkLocalUnicast() {
			normalized.Zone = strconv.Itoa(ifIndex)
		}
	}
	return normalized.String()
}

func localAddrCanFallbackToWildcard(laddr *net.UDPAddr) bool {
	if laddr == nil || len(laddr.IP) == 0 {
		return false
	}
	if laddr.IP.IsMulticast() || laddr.IP.IsUnspecified() {
		return false
	}
	return true
}

func toWildcardLocalAddr(laddr *net.UDPAddr) *net.UDPAddr {
	wildcard := *laddr
	wildcard.IP = nil
	wildcard.Zone = ""
	return &wildcard
}

// findConn returns the conn of a datagram from raddr to laddr that arrived on the interface ifIndex
// (0 when unknown). An exact local address is matched before a wildcard one, the conn keyed by the
// interface before one keyed by none (see findConnAt).
//
// A conn keyed by a wildcard local address, e.g. one created by NewConn, takes the unicast datagrams of
// one concrete local address only, the first it gets (see adoptLocalAddr). A datagram that a routable
// peer sends to a link-local address of the server never falls back to it: it gets a conn of its own,
// keyed by its interface, so that it neither pins the peer's conn to that interface nor gives it a
// link-local source.
//
// Caller holds connsMutex.
func (s *Server) findConn(raddr, laddr *net.UDPAddr, ifIndex int) *client.Conn {
	if cc := s.findConnAt(raddr, laddr, ifIndex); cc != nil {
		return cc
	}
	if !localAddrCanFallbackToWildcard(laddr) || (laddr.IP.IsLinkLocalUnicast() && !raddr.IP.IsLinkLocalUnicast()) {
		return nil
	}
	// NewConn on a wildcard listener is keyed by wildcard local address, but
	// incoming packets can carry a concrete destination address.
	cc := s.findConnAt(raddr, toWildcardLocalAddr(laddr), ifIndex)
	if cc == nil {
		return nil
	}
	return s.adoptLocalAddr(cc, connKeyOn(raddr, laddr, ifIndex), laddr.IP)
}

// adoptLocalAddr returns cc, a conn keyed by a wildcard local address, for a unicast datagram to, or a
// NewConn from, the local address ip keyed by key, when key is the first one cc takes, or nil when cc
// took another. A conn sends its messages from one local address, the destination of the request they
// answer (RFC 7252, Section 5.3.2), such as the registration of an observation (RFC 7641, Section 3.2);
// a request sent to another local address gets a conn of its own instead.
//
// The adopted address becomes the source of the conn's messages that carry none, such as a response
// to a later group request or a request of NewConn, so the peer keeps sending to the address the conn
// takes. Until it adopts one, the system chooses the source: a NewConn without a local address sends
// its first request from an address the system picks, and if the peer sends to another local address
// first, the conn adopts that one; a later NewConn with a local address that adopts it changes the
// source of a conn that already sent from the picked one. Caller holds connsMutex.
func (s *Server) adoptLocalAddr(cc *client.Conn, key string, ip net.IP) *client.Conn {
	adopted, ok := s.wildcardLocalKeys[cc]
	if !ok {
		s.wildcardLocalKeys[cc] = key
		if session, isSession := cc.Session().(*Session); isSession {
			session.setLocalIP(ip)
		}
		return cc
	}
	if adopted == key {
		return cc
	}
	return nil
}

// findConnAt returns the conn keyed by raddr and laddr on the interface ifIndex or, when there is
// none, the one keyed by no interface, e.g. one created by NewConn, unless that one is pinned to
// another interface (see pinCompatible). Caller holds connsMutex.
func (s *Server) findConnAt(raddr, laddr *net.UDPAddr, ifIndex int) *client.Conn {
	if cc := s.conns[connKeyOn(raddr, laddr, ifIndex)]; cc != nil || ifIndex == 0 {
		return cc
	}
	if cc := s.conns[connKeyOn(raddr, laddr, 0)]; cc != nil && pinCompatible(cc, ifIndex) {
		return cc
	}
	return nil
}

// pinCompatible reports whether a datagram that arrived on the interface ifIndex may continue on cc,
// a conn keyed by no interface: cc is not pinned yet, or pinned to that interface. Once pinned, the
// conn is the conn of its interface, and the same address on another link gets a conn of its own.
func pinCompatible(cc *client.Conn, ifIndex int) bool {
	pinned := cc.ReplyInterface(nil)
	return ifIndex == 0 || pinned == 0 || pinned == ifIndex
}

// findOpenConn returns the conn that takes a datagram from raddr to laddr that arrived on the interface
// ifIndex, if there is one: its own conn, or for a wildcard local address an open conn of the peer on
// the interface, or one keyed by no interface. Caller holds connsMutex.
func (s *Server) findOpenConn(raddr, laddr *net.UDPAddr, ifIndex int) *client.Conn {
	if cc := s.findConn(raddr, laddr, ifIndex); cc != nil {
		return cc
	}
	if ifIndex == 0 {
		if cc := s.findScopedConn(raddr, laddr); cc != nil {
			return cc
		}
	}
	endpoint := endpointKeyOn(raddr, ifIndex)
	if cc := s.findPeerConn(endpoint, laddr, ifIndex, false); cc != nil {
		return cc
	}
	if unzoned := getEndpointKey(raddr); unzoned != endpoint {
		return s.findPeerConn(unzoned, laddr, ifIndex, true)
	}
	return nil
}

// findScopedConn returns the oldest open conn keyed by an interface that a lookup without one, such as
// NewConn, finds for raddr and the concrete local address laddr: one of an IPv4 link-local peer, or one
// keyed by a link-local local address. Its peer's datagrams continue on it, so a second conn keyed by no
// interface would send requests whose responses never reach it. peerConns lists such a conn under the
// endpoint without an interface as well. Caller holds connsMutex.
func (s *Server) findScopedConn(raddr, laddr *net.UDPAddr) *client.Conn {
	if isWildcardLocalAddr(laddr) {
		// findPeerConn takes any open conn of the peer.
		return nil
	}
	for _, pc := range s.peerConns[getEndpointKey(raddr)] {
		if pc.ifIndex == 0 || pc.cc.Context().Err() != nil {
			continue
		}
		if s.conns[connKeyOn(raddr, laddr, pc.ifIndex)] == pc.cc {
			return pc.cc
		}
	}
	return nil
}

// peerConn is a conn of a remote endpoint with the index of the interface its first datagram arrived on
// (0 when unknown, e.g. a conn created by NewConn).
type peerConn struct {
	cc      *client.Conn
	ifIndex int
	// linkLocalOnly marks a conn of a routable peer keyed by a link-local local address: it sends from
	// that address, so it never takes the peer's datagrams sent to a wildcard local address.
	linkLocalOnly bool
}

// isWildcardLocalAddr reports whether laddr names no concrete local address: an unspecified address
// (NewConn without a local address on a wildcard listener) or a multicast group or broadcast address
// (resolvePacketLocalAddr maps both to the listener's address). getConn always passes a non-nil laddr.
func isWildcardLocalAddr(laddr *net.UDPAddr) bool {
	return laddr != nil && (len(laddr.IP) == 0 || laddr.IP.IsUnspecified() || laddr.IP.IsMulticast())
}

// findPeerConn returns an open conn of the remote endpoint when the local address is a wildcard
// (a datagram sent to a multicast group or broadcast address, NewConn without a local address).
// The datagrams that continue the exchange, e.g. the requests for the next blocks of the response to
// a multicast request, carry the concrete destination address and are matched to the conn the peer
// already has, so the exchange must start on that conn instead of on a second one.
//
// A conn whose datagrams arrived on the interface ifIndex is preferred, since its local address is the
// one the peer reaches on that interface; otherwise the oldest open conn is returned. Overlapping
// subnets, where the same peer endpoint is reachable on two interfaces, are the only case where
// the preference matters.
//
// When unzoned is set, endpoint is the key of an IPv4 link-local peer that names no interface, and a
// conn pinned to another interface than ifIndex is skipped (see pinCompatible).
//
// Caller holds connsMutex.
func (s *Server) findPeerConn(endpoint string, laddr *net.UDPAddr, ifIndex int, unzoned bool) *client.Conn {
	if !isWildcardLocalAddr(laddr) {
		return nil
	}
	var oldest *client.Conn
	for _, pc := range s.peerConns[endpoint] {
		if pc.linkLocalOnly || pc.cc.Context().Err() != nil || (unzoned && !pinCompatible(pc.cc, ifIndex)) {
			continue
		}
		if ifIndex == 0 || pc.ifIndex == ifIndex {
			return pc.cc
		}
		if oldest == nil {
			oldest = pc.cc
		}
	}
	return oldest
}

// removePeerConn forgets cc in peerConns. Caller holds connsMutex.
func (s *Server) removePeerConn(endpoint string, cc *client.Conn) {
	peerConns := slices.DeleteFunc(s.peerConns[endpoint], func(pc peerConn) bool { return pc.cc == cc })
	if len(peerConns) == 0 {
		delete(s.peerConns, endpoint)
	} else {
		s.peerConns[endpoint] = peerConns
	}
}

func (s *Server) blockWiseFactory() func(*client.Conn) *blockwise.BlockWise[*client.Conn] {
	if !s.cfg.BlockwiseEnable {
		return func(*client.Conn) *blockwise.BlockWise[*client.Conn] { return nil }
	}
	return func(cc *client.Conn) *blockwise.BlockWise[*client.Conn] {
		bw := blockwise.New(
			cc,
			s.cfg.BlockwiseTransferTimeout,
			s.cfg.Errors,
			func(token message.Token) (*pool.Message, bool) {
				msg, ok := cc.GetObservationRequest(token)
				if ok {
					return msg, ok
				}
				return s.multicastRequests.LoadWithFunc(token.Hash(), func(m *pool.Message) *pool.Message {
					msg := cc.AcquireMessage(m.Context())
					msg.ResetOptionsTo(m.Options())
					msg.SetCode(m.Code())
					msg.SetToken(m.Token())
					msg.SetMessageID(m.MessageID())
					return msg
				})
			},
		)
		bw.SetReceivingMessagesCacheMaxEntries(s.cfg.BlockwiseReceivingMessagesCacheMaxEntries)
		bw.SetMaxReceiveBodySize(s.cfg.BlockwiseMaxReceiveBodySize)
		bw.SetSendingMessagesCacheMaxEntries(s.cfg.BlockwiseSendingMessagesCacheMaxEntries)
		return bw
	}
}

// Caller holds connsMutex.
func (s *Server) acquireEndpointMessageID(endpoint string) (*atomic.Uint32, bool, bool, error) {
	if err := s.validateEndpointMessageIDCache(); err != nil {
		return nil, false, false, err
	}
	initial := func() uint32 {
		return pkgMath.CastTo[uint32](s.cfg.GetMID() + message.RandMID() - 0xffff/2)
	}
	now := time.Now()
	counter, err := s.messageIDs.acquire(endpoint, initial, now)
	if err == nil {
		return counter, true, false, nil
	}
	if !errors.Is(err, ErrEndpointMessageIDsFull) || s.cfg.EndpointMessageIDCache.OverflowMode == EndpointMessageIDFailClosed {
		return nil, false, false, fmt.Errorf("cannot track endpoint %s: %w", endpoint, err)
	}
	cache := s.cfg.EndpointMessageIDCache
	warn := (cache.MaxEntries != 0 || cache.Unlimited) && !now.Before(s.nextMIDOverflowWarning)
	if warn {
		s.nextMIDOverflowWarning = now.Add(time.Minute)
	}
	return atomic.NewUint32(initial()), false, warn, nil
}

func (s *Server) getOrCreateConn(udpConn *coapNet.UDPConn, raddr, laddr *net.UDPAddr) (cc *client.Conn, created bool, err error) {
	return s.getOrCreateConnOn(udpConn, raddr, laddr, 0)
}

// getOrCreateConnOn is getOrCreateConn for a datagram that arrived on the interface ifIndex (0 when unknown).
func (s *Server) getOrCreateConnOn(udpConn *coapNet.UDPConn, raddr, laddr *net.UDPAddr, ifIndex int) (cc *client.Conn, created bool, err error) {
	s.connsMutex.Lock()
	warnOverflow := false
	defer func() {
		s.connsMutex.Unlock()
		if warnOverflow {
			s.cfg.Errors(fmt.Errorf("%w: admitting peers with untracked message ID sequences", ErrEndpointMessageIDsFull))
		}
	}()
	key := connKeyOn(raddr, laddr, ifIndex)
	endpoint := endpointKeyOn(raddr, ifIndex)
	if cc = s.findOpenConn(raddr, laddr, ifIndex); cc != nil {
		return cc, false, nil
	}
	// Checked under connsMutex, which detachSessions holds while it detaches the
	// connections: a connection is either in that snapshot or never created.
	if s.ctx.Err() != nil {
		return nil, false, errServerShuttingDown
	}
	// Closed connections leave s.conns as soon as their close starts; those
	// still closing are bounded by the closing-connection limits instead.
	if s.cfg.MaxConnections != 0 && uint64(len(s.conns)) >= uint64(s.cfg.MaxConnections) {
		return nil, false, ErrMaxConnectionsReached
	}
	// Checked before the message-ID sequence is acquired, so a refused peer
	// leaves no state behind.
	if admitErr := s.closingAdmissionErr(endpoint); admitErr != nil {
		return nil, false, admitErr
	}

	// The message ID sequence belongs to the peer's address whatever the interface, so a device that
	// reaches the server on two links never sees a message ID reused within its lifetime (RFC 7252,
	// Section 4.4).
	midEndpoint := getEndpointKey(raddr)
	counter, tracked, warn, err := s.acquireEndpointMessageID(midEndpoint)
	if err != nil {
		return nil, false, err
	}
	warnOverflow = warn

	createBlockWise := s.blockWiseFactory()
	session := newSession(sessionConfig{
		ctx: s.ctx, doneCtx: s.doneCtx, connection: udpConn, raddr: raddr,
		maxMessageSize: s.cfg.MaxMessageSize, mtu: s.cfg.MTU,
		writeTimeout: s.cfg.WriteTimeout, errorHandlers: []client.ErrorFunc{s.cfg.Errors},
	})
	if localAddrCanFallbackToWildcard(laddr) {
		// The peer's datagrams are matched to this conn by the local address they are sent to, and the peer
		// sends them to the address our messages come from. So a message without a source address, e.g. the
		// response to a multicast request, must leave from the address this conn is keyed by.
		session.setLocalIP(laddr.IP)
	}
	monitor := s.cfg.CreateInactivityMonitor()
	cfg := s.newConnConfig()

	requestMonitor := s.cfg.RequestMonitor
	cc = client.NewConnWithOpts(
		session,
		&cfg,
		client.WithInactivityMonitor(monitor),
		client.WithRequestMonitor(requestMonitor),
		client.WithBlockWise(createBlockWise),
		client.WithMessageIDCounter(counter),
	)
	closer := s.newConnCloser(key, endpoint, cc, session)
	cc.SetContextValue(closeKey, closer)
	// Connections closed elsewhere (inactivity, Conn.Close, a canceled server)
	// start their server-side close as soon as they are canceled instead of at
	// the next periodic run, so they are counted against maxClosingConns.
	context.AfterFunc(cc.Context(), func() { closer() })
	cc.AddOnClose(func() { s.onConnClose(key, endpoint, midEndpoint, tracked, cc) })
	s.conns[key] = cc
	pc := peerConn{cc: cc, ifIndex: ifIndex, linkLocalOnly: laddr.IP.IsLinkLocalUnicast() && !raddr.IP.IsLinkLocalUnicast()}
	s.peerConns[endpoint] = append(s.peerConns[endpoint], pc)
	if midEndpoint != endpoint {
		// Listed under the endpoint without an interface too, for findScopedConn and findPeerConn.
		s.peerConns[midEndpoint] = append(s.peerConns[midEndpoint], pc)
	}
	s.openPeers[endpoint]++
	return cc, true, nil
}

func (s *Server) newConnConfig() client.Config {
	cfg := client.DefaultConfig
	cfg.TransmissionNStart = s.cfg.TransmissionNStart
	cfg.TransmissionAcknowledgeTimeout = s.cfg.TransmissionAcknowledgeTimeout
	cfg.TransmissionAcknowledgeRandomFactor = s.cfg.TransmissionAcknowledgeRandomFactor
	cfg.TransmissionMaxRetransmit = s.cfg.TransmissionMaxRetransmit
	cfg.MaxPendingMessages = s.cfg.MaxPendingMessages
	cfg.ResponseMessageCacheMaxEntries = s.cfg.ResponseMessageCacheMaxEntries
	cfg.LegacyACKBlock2Continuation = s.cfg.LegacyACKBlock2Continuation
	cfg.QBlockwiseMode = s.cfg.QBlockwiseMode
	cfg.QBlockwiseConfig = s.cfg.QBlockwiseConfig
	cfg.QBlockwiseSecure = false
	cfg.MTU = s.cfg.MTU
	cfg.Handler = s.cfg.Handler
	cfg.UnmatchedResponseHandler = func(w *responsewriter.ResponseWriter[*client.Conn], r *pool.Message) bool {
		h, ok := s.multicastHandler.Load(r.Token().Hash())
		if !ok {
			return false
		}
		return h.handle(w, r)
	}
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
	cfg.ProcessReceivedMessage = s.cfg.ProcessReceivedMessage
	cfg.ReceivedMessageQueueSize = s.receivedMessageQueueSize()
	return cfg
}

// closingAdmissionErr reports whether the closing connections of the peer at
// endpoint, or of the whole server, refuse a new connection for it.
// Caller holds connsMutex.
func (s *Server) closingAdmissionErr(endpoint string) error {
	closing := s.closingPeers[endpoint]
	if closing >= s.maxClosingConnsPerPeer {
		return ErrPeerClosingConnectionsLimit
	}
	if s.closingTotal < s.maxClosingConns {
		return nil
	}
	// At the server-wide limit only a peer with exactly one closing connection
	// and no open one gets a replacement, whatever local address it is keyed
	// by, so that a peer that reconnects while its previous connection closes
	// stays reachable; a peer without a closing connection gets none. Many
	// peers can qualify at once, for example after open connections expired
	// together, so replacements stop once twice maxClosingConns connections
	// are closing (written as a difference, which cannot overflow).
	if closing != 1 || s.openPeers[endpoint] != 0 || s.closingTotal-s.maxClosingConns >= s.maxClosingConns {
		return ErrClosingConnectionsLimit
	}
	return nil
}

// newConnCloser returns the close function stored under closeKey. The first
// call unpublishes the connection, closes the session and returns a channel
// that is closed once the session shutdown (including OnClose callbacks) is done.
func (s *Server) newConnCloser(key, endpoint string, cc *client.Conn, session *Session) func() <-chan struct{} {
	closeDone := make(chan struct{})
	var closeOnce sync.Once
	return func() <-chan struct{} {
		closeOnce.Do(func() {
			s.connsMutex.Lock()
			decrementPeer(s.openPeers, endpoint)
			s.closingPeers[endpoint]++
			s.closingTotal++
			s.pendingCloses[closeDone] = struct{}{}
			// Unpublish the connection so the peer can be served by a replacement
			// while OnClose callbacks run outside the read and periodic loops.
			if s.conns[key] == cc {
				delete(s.conns, key)
			}
			s.removePeerConn(endpoint, cc)
			// A conn keyed by an interface is listed under the endpoint without one as well.
			s.removePeerConn(getEndpointKey(session.raddr), cc)
			s.connsMutex.Unlock()
			if err := session.Close(); err != nil {
				s.cfg.Errors(fmt.Errorf("cannot close session: %w", err))
			}
			go s.finishConnClose(endpoint, cc, session, closeDone)
		})
		return closeDone
	}
}

// finishConnClose runs the OnClose callbacks once active handlers of the
// connection have returned, outside the read and periodic loops.
func (s *Server) finishConnClose(endpoint string, cc *client.Conn, session *Session, closeDone chan struct{}) {
	// This runs in its own goroutine, never in a handler, so it may wait.
	session.shutdown(cc.StopReceivedMessageProcessing)
	s.connsMutex.Lock()
	decrementPeer(s.closingPeers, endpoint)
	s.closingTotal--
	delete(s.pendingCloses, closeDone)
	s.connsMutex.Unlock()
	close(closeDone)
}

// decrementPeer decrements the count of endpoint and drops it at zero, so the
// map holds only peers that have such connections. Caller holds connsMutex.
func decrementPeer(counts map[string]int, endpoint string) {
	if counts[endpoint]--; counts[endpoint] <= 0 {
		delete(counts, endpoint)
	}
}

func (s *Server) onConnClose(key, endpoint, midEndpoint string, tracked bool, cc *client.Conn) {
	s.connsMutex.Lock()
	var releaseErr error
	if tracked {
		releaseErr = s.messageIDs.release(midEndpoint, time.Now())
	}
	if cc == s.conns[key] {
		delete(s.conns, key)
	}
	s.removePeerConn(endpoint, cc)
	if midEndpoint != endpoint {
		s.removePeerConn(midEndpoint, cc)
	}
	delete(s.wildcardLocalKeys, cc)
	s.connsMutex.Unlock()
	if releaseErr != nil {
		s.cfg.Errors(releaseErr)
	}
}

func (s *Server) getConn(l *coapNet.UDPConn, raddr, laddr *net.UDPAddr) (*client.Conn, bool, error) {
	return s.getConnOn(l, raddr, laddr, 0, true)
}

// getConnOn is getConn for a datagram that arrived on the interface ifIndex (0 when unknown).
func (s *Server) getConnOn(l *coapNet.UDPConn, raddr, laddr *net.UDPAddr, ifIndex int, firstTime bool) (*client.Conn, bool, error) {
	if raddr == nil {
		return nil, false, errors.New("invalid remote address")
	}
	if laddr == nil {
		var err error
		laddr, err = s.getListenerLocalAddr(l)
		if err != nil {
			return nil, false, err
		}
	}

	cc, created, err := s.getOrCreateConnOn(l, raddr, laddr, ifIndex)
	if err != nil {
		return nil, false, err
	}
	s.onConnLookedUp(cc, created)

	if cc.Context().Err() != nil {
		// connection is closed so we need to create new one
		if closeFn := getClose(cc); closeFn != nil {
			closeFn()
		}
		if firstTime {
			if isWildcardLocalAddr(laddr) {
				// A wildcard local address is matched to any open conn of the peer, and more of them
				// can have expired: close them all so that the retry doesn't pick another expired one.
				// A concrete local address is matched only to its own conn, which is closed above.
				s.closeInactivePeerConns(endpointKeyOn(raddr, ifIndex))
			}
			return s.getConnOn(l, raddr, laddr, ifIndex, false)
		}
		return nil, false, errors.New("connection is closed")
	}
	return cc, created, nil
}

// onConnLookedUp reports a created conn to OnNewConn and refreshes the
// inactivity of a reused one.
func (s *Server) onConnLookedUp(cc *client.Conn, created bool) {
	if created {
		if s.cfg.OnNewConn != nil {
			s.cfg.OnNewConn(cc)
		}
		return
	}
	// Check inactivity before refreshing it; cache and retransmission expiry
	// are handled by the periodic runner instead of the packet read loop.
	// The 10ms slack treats a conn about to expire as expired, so it is
	// replaced now instead of being refreshed for one more datagram.
	cc.InactivityMonitor().CheckInactivity(time.Now().Add(10*time.Millisecond), cc)
	if cc.Context().Err() == nil {
		// if client is not closed, extend expiration time
		cc.InactivityMonitor().Notify()
	}
}

// closeInactivePeerConns closes the conns of the peer at endpoint whose
// inactivity monitor has expired.
func (s *Server) closeInactivePeerConns(endpoint string) {
	s.connsMutex.Lock()
	conns := slices.Clone(s.peerConns[endpoint])
	s.connsMutex.Unlock()
	now := time.Now().Add(10 * time.Millisecond)
	for _, pc := range conns {
		cc := pc.cc
		cc.InactivityMonitor().CheckInactivity(now, cc)
		if cc.Context().Err() == nil {
			continue
		}
		if closeFn := getClose(cc); closeFn != nil {
			closeFn()
		}
	}
}

// NewConn creates or gets a connection for the provided remote address. A new
// connection counts against MaxConnections: at the limit NewConn returns
// ErrMaxConnectionsReached. It is also refused while too many closed
// connections are still closing (see ClosingConnectionsLimitConfig): NewConn
// returns ErrClosingConnectionsLimit at the server-wide limit and
// ErrPeerClosingConnectionsLimit at the per-peer one.
//
// Optional laddr may be used to pin a concrete local address when the listener is bound to a wildcard address.
// If laddr is omitted or nil, listener's local address is used.
// For wildcard listeners, incoming packets addressed to concrete local IPs are matched to this conn.
// When that address is a wildcard and the peer already has an open conn, e.g. one created by a datagram
// it sent to a concrete address, NewConn returns that conn instead of creating a second one.
func (s *Server) NewConn(addr *net.UDPAddr, laddr ...*net.UDPAddr) (*client.Conn, error) {
	if len(laddr) > 1 {
		return nil, fmt.Errorf("invalid number of local addresses: %d", len(laddr))
	}
	var localAddr *net.UDPAddr
	if len(laddr) == 1 {
		localAddr = laddr[0]
	}

	l := s.getListener()
	if l == nil {
		// server is not started/stopped
		return nil, errors.New("server is not running")
	}
	cc, _, err := s.getConn(l, addr, localAddr)
	return cc, err
}
