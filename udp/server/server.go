package server

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"net"
	"sync"
	"time"

	"github.com/plgd-dev/go-coap/v3/internal/writecontext"
	"github.com/plgd-dev/go-coap/v3/message"
	"github.com/plgd-dev/go-coap/v3/message/pool"
	coapNet "github.com/plgd-dev/go-coap/v3/net"
	"github.com/plgd-dev/go-coap/v3/net/blockwise"
	"github.com/plgd-dev/go-coap/v3/net/monitor/inactivity"
	"github.com/plgd-dev/go-coap/v3/net/responsewriter"
	pkgMath "github.com/plgd-dev/go-coap/v3/pkg/math"
	coapSync "github.com/plgd-dev/go-coap/v3/pkg/sync"
	"github.com/plgd-dev/go-coap/v3/pkg/sync/atomic"
	"github.com/plgd-dev/go-coap/v3/udp/client"
	"github.com/plgd-dev/go-coap/v3/udp/coder"
)

type Server struct {
	doneCtx           context.Context
	ctx               context.Context
	multicastRequests *client.RequestsMap
	multicastHandler  *coapSync.Map[uint64, HandlerFunc]
	serverStartedChan chan struct{}
	doneCancel        context.CancelFunc
	cancel            context.CancelFunc

	connsMutex sync.Mutex
	conns      map[string]*client.Conn
	// openPeers and closingPeers count, per remote endpoint (getEndpointKey),
	// the connections whose close has not started yet and those whose close
	// (waiting for active handlers, then OnClose callbacks) is still running,
	// whatever local address
	// (wildcard or concrete) they were keyed by.
	openPeers    map[string]int
	closingPeers map[string]int
	// closingTotal counts connections whose close (waiting for active handlers,
	// then OnClose callbacks) is still running; at maxClosingConns only replacements for peers whose
	// previous connection is still closing are admitted (closingAdmissionErr).
	closingTotal    int
	maxClosingConns int
	pendingCloses   map[<-chan struct{}]struct{}
	// closesDeciding holds, for each started close that has not yet found
	// whether its OnClose callbacks wait for a running handler, a channel that
	// decideClose removes and closes once it has; closesDeferred counts the
	// closes that still wait for one (see Stop).
	closesDeciding map[<-chan struct{}]struct{}
	closesDeferred int
	// serving is the listener of the current (or last) Serve and shuttingDown
	// is set when Stop or Serve's teardown detaches the connections, until the
	// next Serve starts.
	// Together with a canceled server context they stop getOrCreateConn from
	// admitting connections that no shutdown would wait for.
	serving                *coapNet.UDPConn
	shuttingDown           bool
	messageIDs             *endpointMessageIDs
	nextMIDOverflowWarning time.Time
	// nextClosingLimitWarning rate-limits ErrClosingConnectionsLimit reports.
	nextClosingLimitWarning time.Time

	listenMutex sync.Mutex
	listen      *coapNet.UDPConn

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
		// the read path that all connections share (see Stop).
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
		ctx:               ctx,
		cancel:            cancel,
		multicastHandler:  coapSync.NewMap[uint64, HandlerFunc](),
		multicastRequests: coapSync.NewMap[uint64, *pool.Message](),
		serverStartedChan: serverStartedChan,
		doneCtx:           doneCtx,
		doneCancel:        doneCancel,
		conns:             make(map[string]*client.Conn),
		openPeers:         make(map[string]int),
		closingPeers:      make(map[string]int),
		maxClosingConns:   maxClosingConns,
		pendingCloses:     make(map[<-chan struct{}]struct{}),
		closesDeciding:    make(map[<-chan struct{}]struct{}),
		messageIDs:        newEndpointMessageIDs(cfg.EndpointMessageIDCache.MaxEntries, cfg.EndpointMessageIDCache.Unlimited),

		cfg: &cfg,
	}
}

func (s *Server) checkAndSetListener(l *coapNet.UDPConn) error {
	s.listenMutex.Lock()
	defer s.listenMutex.Unlock()
	if s.listen != nil {
		return fmt.Errorf("server already serve: %v", s.listen.LocalAddr().String())
	}
	s.listen = l
	// Reset the shutdown guard before the listener becomes visible (NewConn,
	// serverStartedChan), so connections for the new Serve are admitted at once.
	// Lock order: listenMutex, then connsMutex.
	s.connsMutex.Lock()
	s.serving = l
	s.shuttingDown = false
	s.connsMutex.Unlock()
	close(s.serverStartedChan)
	return nil
}

// closeConnection closes cc and starts its server-side close. It returns a
// channel closed once the OnClose callbacks of cc have finished, or nil if cc
// was not created by the server.
func (s *Server) closeConnection(cc *client.Conn) <-chan struct{} {
	if err := cc.Close(); err != nil {
		s.cfg.Errors(fmt.Errorf("cannot close connection: %w", err))
	}
	// Start the server-side close right away (it does not wait for OnClose), so
	// the connection counts against maxClosingConns before the next datagram
	// is admitted.
	if closeFn := getClose(cc); closeFn != nil {
		return closeFn()
	}
	return nil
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
	if cm != nil {
		writeOpts = append(writeOpts, coapNet.WithControlMessage(&coapNet.ControlMessage{
			IfIndex: cm.GetIfIndex(),
			Src:     cm.Dst,
		}))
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
	if cm != nil && len(cm.Dst) > 0 && !cm.Dst.IsMulticast() {
		laddr.IP = cm.Dst
	}
	return laddr, nil
}

func (s *Server) handleProcessError(l *coapNet.UDPConn, cc *client.Conn, cm *coapNet.ControlMessage, err error) {
	if isMalformedMessageError(err) {
		s.maybeRejectMalformedConfirmable(l, cc, cm, err)
		if isUnknownVersionError(err) {
			// RFC 7252 §3: unknown CoAP versions MUST be silently ignored.
			return
		}
		s.cfg.Errors(fmt.Errorf("%v: dropping malformed packet: %w", cc.RemoteAddr(), err))
		return
	}
	s.closeConnection(cc)
	s.cfg.Errors(fmt.Errorf("%v: cannot process packet: %w", cc.RemoteAddr(), err))
}

func (s *Server) Serve(l *coapNet.UDPConn) error {
	if err := s.validateConfig(); err != nil {
		return err
	}

	err := s.checkAndSetListener(l)
	if err != nil {
		return err
	}

	defer func() {
		s.closeSessions()
		s.waitForPendingCloses()
		s.doneCancel()
		s.listenMutex.Lock()
		defer s.listenMutex.Unlock()
		s.listen = nil
		s.serverStartedChan = make(chan struct{}, 1)
	}()

	// One extra byte so that an oversized datagram is not silently truncated to
	// MaxMessageSize and is rejected before selecting a peer connection.
	m := make([]byte, uint64(s.cfg.MaxMessageSize)+1)

	s.cfg.PeriodicRunner(func(now time.Time) bool {
		s.handleInactivityMonitors(now)
		return s.ctx.Err() == nil
	})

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

		cc, created, err := s.getConn(l, packet.raddr, laddr, true)
		if err != nil {
			s.reportGetConnError(packet.raddr, err)
			continue
		}
		err = cc.Process(packet.cm, packet.buf)
		if err != nil {
			s.handleProcessError(l, cc, packet.cm, err)
			if created && isMalformedMessageError(err) {
				s.closeConnection(cc)
			}
			continue
		}
	}
}

func (s *Server) validateConfig() error {
	if err := s.validateEndpointMessageIDCache(); err != nil {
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
	if errors.Is(err, errConnectionClosing) || errors.Is(err, errServerShuttingDown) {
		return
	}
	report := true
	switch {
	case errors.Is(err, ErrEndpointMessageIDsFull):
		report = s.shouldReportMIDOverflow(time.Now())
	case errors.Is(err, ErrClosingConnectionsLimit):
		report = s.shouldReport(&s.nextClosingLimitWarning, time.Now())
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

// Stop stops the server without waiting for Serve to return. It stops
// admitting new connections, closes the listener and the connections
// registered with the server when it is called, and waits for their OnClose
// callbacks, with two exceptions, in which Stop waits for no OnClose callbacks
// because the callbacks of the connections it closes may wait for its caller:
//   - A connection's OnClose callbacks run only after its active handlers (see
//     client.Conn.StopReceivedMessageProcessing) return, and the close of a
//     connection of the server waits for a handler that way: that handler may
//     be the one that called Stop.
//   - A connection closed before Stop was called (for example after expiring)
//     still runs its OnClose callbacks: one of them may have called Stop.
//
// So:
//   - Called from a handler, Stop returns while that handler still runs; the
//     OnClose callbacks of its connection run after the handler returns.
//   - Called from an OnClose callback, Stop returns once the closes have
//     started.
//   - Called elsewhere, Stop returns once the OnClose callbacks of the closed
//     connections have finished, unless one of the exceptions applies; then it
//     returns once the closes have started.
//
// Connections that were already removed from the server (whose close had
// already started, for example after expiring, or that a concurrent Stop or
// Serve shutdown detached first) are not waited for either. Serve returns only
// after all OnClose callbacks that the server runs when closing its connections
// have finished, including those that wait for a running handler: wait for
// Serve to return before releasing resources that OnClose callbacks use. A
// callback added after a connection's OnClose callbacks have started runs at
// once in the goroutine that adds it (see Conn.AddOnClose). Serve waits for it
// when that goroutine is a handler of a connection of the server, whose close
// waits for the handler, but not when it is, for example, OnNewConn of a
// NewConn call racing with Stop or a goroutine that a handler started.
// Stop may be called from a handler or from an OnClose callback.
func (s *Server) Stop() {
	// Take the snapshot before waking Serve: otherwise Serve's teardown could
	// detach the connections first and Stop would not wait for them.
	conns, finish, closing := s.detachSessions(true)
	l := s.getListener()
	if l != nil {
		if errC := l.Close(); errC != nil {
			s.cfg.Errors(fmt.Errorf("cannot close listener: %w", errC))
		}
	}
	// The caller may be an OnClose callback of a connection that is closing.
	s.closeDetachedSessions(conns, finish, !closing)
}

func (s *Server) closeSessions() {
	conns, finish, _ := s.detachSessions(false)
	s.closeDetachedSessions(conns, finish, true)
}

// detachSessions unpublishes all connections and stops admitting new ones
// (until the next Serve starts; this also covers a NewConn that obtained the
// listener before Serve's teardown). The detached connections are registered
// as pending in the same critical section, so a concurrent
// waitForPendingCloses (Serve) cannot observe neither the connections nor
// their closes and return early. The returned finish must be called once the
// connections are closed. With stop set it also cancels the server context in
// the same critical section, so a Serve starting concurrently (which resets
// shuttingDown) still cannot admit a connection after Stop was called. closing
// reports whether connections closed earlier still run their close (including
// OnClose callbacks).
func (s *Server) detachSessions(stop bool) (conns map[string]*client.Conn, finish func(), closing bool) {
	s.connsMutex.Lock()
	defer s.connsMutex.Unlock()
	if stop {
		// cancel only closes channels; AfterFunc callbacks run in their own
		// goroutines, so this is safe under connsMutex.
		s.cancel()
	}
	s.shuttingDown = true
	closing = s.closingTotal > 0
	conns = s.conns
	s.conns = make(map[string]*client.Conn)
	if len(conns) == 0 {
		return nil, func() {
			// nothing was registered as pending
		}, closing
	}
	detached := make(chan struct{})
	s.pendingCloses[detached] = struct{}{}
	return conns, func() {
		s.connsMutex.Lock()
		delete(s.pendingCloses, detached)
		s.connsMutex.Unlock()
		close(detached)
	}, closing
}

// closeDetachedSessions closes conns and, if wait is set, waits for their
// OnClose callbacks, unless the close of a connection waits for a running
// handler (see Stop).
func (s *Server) closeDetachedSessions(conns map[string]*client.Conn, finish func(), wait bool) {
	defer finish()
	// Start every close before waiting for any OnClose callback, which may wait
	// for the callbacks of another connection.
	closes := make([]<-chan struct{}, 0, len(conns))
	for _, cc := range conns {
		if closeDone := s.closeConnection(cc); closeDone != nil {
			closes = append(closes, closeDone)
		}
	}
	if !wait || s.closeWaitsForHandler() {
		// The handler may be the one that called Stop. Serve still waits for
		// all OnClose callbacks through pendingCloses.
		return
	}
	for _, closeDone := range closes {
		<-closeDone
	}
}

// closeWaitsForHandler waits until every close that has started has found
// whether its OnClose callbacks wait for a running handler, which takes no
// handler to return, and reports whether one of them still waits.
func (s *Server) closeWaitsForHandler() bool {
	s.connsMutex.Lock()
	deciding := make([]<-chan struct{}, 0, len(s.closesDeciding))
	for decided := range s.closesDeciding {
		deciding = append(deciding, decided)
	}
	s.connsMutex.Unlock()
	for _, decided := range deciding {
		<-decided
	}
	s.connsMutex.Lock()
	defer s.connsMutex.Unlock()
	return s.closesDeferred > 0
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

func (s *Server) conn() *coapNet.UDPConn {
	s.listenMutex.Lock()
	serverStartedChan := s.serverStartedChan
	s.listenMutex.Unlock()
	select {
	case <-serverStartedChan:
	case <-s.ctx.Done():
	}
	s.listenMutex.Lock()
	defer s.listenMutex.Unlock()
	return s.listen
}

const closeKey = "gocoapCloseConnection"

var (
	errConnectionClosing  = errors.New("connection is closing")
	errServerShuttingDown = errors.New("server is shutting down")
)

// maxClosingConnsPerPeer limits admission for a peer (remote endpoint, whatever
// local address its connections were keyed by) whose closed connections are
// still waiting for their active handlers to return or running their OnClose
// callbacks: no connection is created for it while that many are pending. Below the server-wide maxClosingConns a replacement is created
// while fewer are pending, so a closed peer stays reachable without waiting
// for its callbacks; at that limit the peer's closing and open connections
// together must stay below this value (see maxClosingConns). Connections of
// the peer that are already open (for example on several local addresses of a
// wildcard listener) may still close together beyond it.
const maxClosingConnsPerPeer = 2

// maxClosingConns limits admission while closed connections are still closing:
// waiting for their active handlers (see
// client.Conn.StopReceivedMessageProcessing) to return, then running their
// OnClose callbacks. Each holds a goroutine and its session until then. At
// this limit no connection is created for a new peer
// (ErrClosingConnectionsLimit), so with slow handlers or callbacks a stream of
// new peers cannot keep adding closing state; existing connections keep being
// served and a peer whose previous connection is still closing gets a
// replacement while its closing and open connections together stay below
// maxClosingConnsPerPeer. A peer whose close has already finished counts as
// new again, so while many closes are still running after a mass expiry such
// peers are refused until enough of them finish. Connections that were
// already open may still close together beyond this limit, which does not
// bound how many connections can be open at once.
const maxClosingConns = 4096

// ErrClosingConnectionsLimit means that no new connection is created because
// too many closed connections are still closing: waiting for their active
// handlers to return or running their OnClose callbacks.
var ErrClosingConnectionsLimit = errors.New("too many closed connections are still waiting for handlers or running OnClose callbacks")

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
	return getEndpointKey(raddr) + "-" + normalizedLocalAddr.String()
}

func getEndpointKey(addr *net.UDPAddr) string {
	normalized := *addr
	if normalized.IP.To4() != nil {
		normalized.Zone = ""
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

// Caller holds connsMutex.
func (s *Server) findConn(key string, raddr, laddr *net.UDPAddr) *client.Conn {
	if cc := s.conns[key]; cc != nil {
		return cc
	}
	// NewConn on a wildcard listener is keyed by wildcard local address, but
	// incoming packets can carry a concrete destination address.
	if localAddrCanFallbackToWildcard(laddr) {
		return s.conns[getConnKey(raddr, toWildcardLocalAddr(laddr))]
	}
	return nil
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
	s.connsMutex.Lock()
	warnOverflow := false
	defer func() {
		s.connsMutex.Unlock()
		if warnOverflow {
			s.cfg.Errors(fmt.Errorf("%w: admitting peers with untracked message ID sequences", ErrEndpointMessageIDsFull))
		}
	}()
	key := getConnKey(raddr, laddr)
	cc = s.findConn(key, raddr, laddr)

	if cc != nil {
		return cc, false, nil
	}
	// Checked under connsMutex, which detachSessions holds while it detaches the
	// connections: a connection is either in that snapshot or never created.
	if s.shuttingDown || s.ctx.Err() != nil || (s.serving != nil && udpConn != s.serving) {
		return nil, false, errServerShuttingDown
	}
	endpoint := getEndpointKey(raddr)
	// Checked before the message-ID sequence is acquired, so a refused peer
	// leaves no state behind.
	if admitErr := s.closingAdmissionErr(endpoint); admitErr != nil {
		return nil, false, admitErr
	}

	counter, tracked, warn, err := s.acquireEndpointMessageID(endpoint)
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
	monitor := s.cfg.CreateInactivityMonitor()
	cfg := client.DefaultConfig
	cfg.TransmissionNStart = s.cfg.TransmissionNStart
	cfg.TransmissionAcknowledgeTimeout = s.cfg.TransmissionAcknowledgeTimeout
	cfg.TransmissionAcknowledgeRandomFactor = s.cfg.TransmissionAcknowledgeRandomFactor
	cfg.TransmissionMaxRetransmit = s.cfg.TransmissionMaxRetransmit
	cfg.MaxPendingMessages = s.cfg.MaxPendingMessages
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
		h(w, r)
		return true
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
	cfg.ReceivedMessageQueueSize = s.cfg.ReceivedMessageQueueSize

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
	cc.AddOnClose(func() { s.onConnClose(key, endpoint, tracked, cc) })
	s.conns[key] = cc
	s.openPeers[endpoint]++
	return cc, true, nil
}

// closingAdmissionErr reports whether the closing connections of the peer at
// endpoint, or of the whole server, refuse a new connection for it.
// Caller holds connsMutex.
func (s *Server) closingAdmissionErr(endpoint string) error {
	closing := s.closingPeers[endpoint]
	if closing >= maxClosingConnsPerPeer {
		return errConnectionClosing
	}
	// At the server-wide limit only a peer whose previous connection is still
	// closing gets a replacement, and only while its closing and open
	// connections together stay below maxClosingConnsPerPeer, whatever local
	// address the replacement is keyed by.
	if s.closingTotal >= s.maxClosingConns && (closing == 0 || closing+s.openPeers[endpoint] >= maxClosingConnsPerPeer) {
		return ErrClosingConnectionsLimit
	}
	return nil
}

// newConnCloser returns the close function stored under closeKey. The first
// call unpublishes the connection, closes the session and returns a channel
// that is closed once the session shutdown (including OnClose callbacks) is done.
func (s *Server) newConnCloser(key, endpoint string, cc *client.Conn, session *Session) func() <-chan struct{} {
	closeDone := make(chan struct{})
	decided := make(chan struct{})
	var closeOnce sync.Once
	return func() <-chan struct{} {
		closeOnce.Do(func() {
			s.connsMutex.Lock()
			decrementPeer(s.openPeers, endpoint)
			s.closingPeers[endpoint]++
			s.closingTotal++
			s.pendingCloses[closeDone] = struct{}{}
			s.closesDeciding[decided] = struct{}{}
			// Unpublish the connection so the peer can be served by a replacement
			// while OnClose callbacks run outside the read and periodic loops.
			if s.conns[key] == cc {
				delete(s.conns, key)
			}
			s.connsMutex.Unlock()
			if err := session.Close(); err != nil {
				s.cfg.Errors(fmt.Errorf("cannot close session: %w", err))
			}
			go s.finishConnClose(endpoint, cc, session, closeDone, decided)
		})
		return closeDone
	}
}

// finishConnClose runs the OnClose callbacks once active handlers of the
// connection have returned, outside the read and periodic loops.
func (s *Server) finishConnClose(endpoint string, cc *client.Conn, session *Session, closeDone, decided chan struct{}) {
	session.shutdown(func() {
		handlersDone := make(chan struct{})
		cc.StopReceivedMessageProcessingAndThen(func() { close(handlersDone) })
		select {
		case <-handlersDone:
			s.decideClose(decided, false)
		default:
			// The handler still running may be the one that called Stop, so Stop
			// must not wait for OnClose callbacks meanwhile (see Stop).
			s.decideClose(decided, true)
			<-handlersDone
			s.connsMutex.Lock()
			s.closesDeferred--
			s.connsMutex.Unlock()
		}
	})
	s.connsMutex.Lock()
	decrementPeer(s.closingPeers, endpoint)
	s.closingTotal--
	delete(s.pendingCloses, closeDone)
	s.connsMutex.Unlock()
	close(closeDone)
}

// decideClose records whether a close waits for a running handler before its
// OnClose callbacks run.
func (s *Server) decideClose(decided chan struct{}, deferred bool) {
	s.connsMutex.Lock()
	delete(s.closesDeciding, decided)
	if deferred {
		s.closesDeferred++
	}
	s.connsMutex.Unlock()
	close(decided)
}

// decrementPeer decrements the count of endpoint and drops it at zero, so the
// map holds only peers that have such connections. Caller holds connsMutex.
func decrementPeer(counts map[string]int, endpoint string) {
	if counts[endpoint]--; counts[endpoint] <= 0 {
		delete(counts, endpoint)
	}
}

func (s *Server) onConnClose(key, endpoint string, tracked bool, cc *client.Conn) {
	s.connsMutex.Lock()
	var releaseErr error
	if tracked {
		releaseErr = s.messageIDs.release(endpoint, time.Now())
	}
	if cc == s.conns[key] {
		delete(s.conns, key)
	}
	s.connsMutex.Unlock()
	if releaseErr != nil {
		s.cfg.Errors(releaseErr)
	}
}

func (s *Server) getConn(l *coapNet.UDPConn, raddr *net.UDPAddr, laddr *net.UDPAddr, firstTime bool) (*client.Conn, bool, error) {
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

	cc, created, err := s.getOrCreateConn(l, raddr, laddr)
	if err != nil {
		return nil, false, err
	}
	if created {
		if s.cfg.OnNewConn != nil {
			s.cfg.OnNewConn(cc)
		}
	} else {
		// Check inactivity before refreshing it; cache and retransmission expiry
		// are handled by the periodic runner instead of the packet read loop.
		cc.InactivityMonitor().CheckInactivity(time.Now().Add(10*time.Millisecond), cc)
		if cc.Context().Err() == nil {
			// if client is not closed, extend expiration time
			cc.InactivityMonitor().Notify()
		}
	}

	if cc.Context().Err() != nil {
		// connection is closed so we need to create new one
		if closeFn := getClose(cc); closeFn != nil {
			closeFn()
		}
		if firstTime {
			return s.getConn(l, raddr, laddr, false)
		}
		return nil, false, errors.New("connection is closed")
	}
	return cc, created, nil
}

// NewConn creates or gets a connection for the provided remote address.
//
// Optional laddr may be used to pin a concrete local address when the listener is bound to a wildcard address.
// If laddr is omitted or nil, listener's local address is used.
// For wildcard listeners, incoming packets addressed to concrete local IPs are matched to this conn.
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
	cc, _, err := s.getConn(l, addr, localAddr, true)
	return cc, err
}
