package server

import (
	"container/list"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"net"
	"sync"
	"time"

	"github.com/plgd-dev/go-coap/v3/internal/writecontext"
	"github.com/plgd-dev/go-coap/v3/message"
	"github.com/plgd-dev/go-coap/v3/message/codes"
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

// ErrServerClosed is returned by Serve once the server has served or was
// stopped: a server serves only once.
var ErrServerClosed = coapNet.ErrServerClosed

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
	// whatever local address (wildcard or concrete) they were keyed by.
	openPeers    map[string]int
	closingPeers map[string]int
	// closingTotal counts connections whose close (waiting for active handlers,
	// then OnClose callbacks) is still running; at maxClosingConns only
	// replacements for peers whose previous connection is still closing are
	// admitted (closingAdmissionErr).
	closingTotal    int
	maxClosingConns int
	pendingCloses   map[<-chan struct{}]struct{}
	// evictionOrder lists the open connections' closers, the one that has
	// received a datagram least recently at the back; evictionElems maps each
	// connection to its element. Both are guarded by connsMutex.
	evictionOrder          list.List
	evictionElems          map[*client.Conn]*list.Element
	messageIDs             *endpointMessageIDs
	nextMIDOverflowWarning time.Time
	// nextClosingLimitWarning rate-limits ErrClosingConnectionsLimit reports.
	nextClosingLimitWarning time.Time
	// nextMaxConnectionsWarning rate-limits ErrMaxConnectionsReached reports.
	nextMaxConnectionsWarning time.Time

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
		evictionElems:     make(map[*client.Conn]*list.Element),
		messageIDs:        newEndpointMessageIDs(cfg.EndpointMessageIDCache.MaxEntries, cfg.EndpointMessageIDCache.Unlimited),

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

	s.sendReset(l, raddr, cm, malformedErr.MessageID, "malformed confirmable packet")
}

// sendReset sends a Reset for the message with the given ID to raddr through
// l; what names the rejected message in error reports.
func (s *Server) sendReset(l *coapNet.UDPConn, raddr *net.UDPAddr, cm *coapNet.ControlMessage, mid int32, what string) {
	resetDatagram, err := makeResetDatagram(mid)
	if err != nil {
		s.cfg.Errors(fmt.Errorf("%v: cannot build reset for %s: %w", raddr, what, err))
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
		s.cfg.Errors(fmt.Errorf("%v: cannot send reset for %s: %w", raddr, what, err))
	}
}

// coapVersion is the only CoAP version (RFC 7252 §3).
const coapVersion = 1

// datagramAdmission reports whether a datagram may create a connection for a
// peer that has none, and whether it is to be ignored whatever connection the
// peer has. A new connection has no exchange in flight, so only a Confirmable
// or Non-confirmable request can start anything on it; an ACK or RST, even one
// carrying a request code, and a response nothing waits for cannot. A response
// that may answer a multicast request of the server is the exception: it goes
// to a connection, which passes it to the multicast handler. A message of an
// unknown CoAP version is ignored (RFC 7252 §3). A datagram too short for a
// header creates no connection; an existing connection reports it as
// malformed.
func (s *Server) datagramAdmission(datagram []byte) (create, ignore bool) {
	const headerLen = 4
	if len(datagram) < headerLen {
		return false, false
	}
	if datagram[0]>>6 != coapVersion {
		return false, true
	}
	code := codes.Code(datagram[1])
	typ := message.Type((datagram[0] >> 4) & 0x03)
	if code != codes.Empty && code < 32 && (typ == message.Confirmable || typ == message.NonConfirmable) {
		// A request: class 0 with a nonzero detail.
		return true, false
	}
	if code >= 64 {
		tkl := int(datagram[0] & 0x0f)
		if tkl <= message.MaxTokenSize && len(datagram) >= headerLen+tkl {
			if _, ok := s.multicastHandler.Load(message.Token(datagram[headerLen : headerLen+tkl]).Hash()); ok {
				return true, false
			}
		}
	}
	return false, false
}

// handleWithoutConn handles a datagram that created no connection for a peer
// without one, so takes no MaxConnections slot: a Confirmable message (a CoAP
// ping or a response nothing waits for) is rejected with a Reset, others are
// ignored (RFC 7252 §4.2, §4.3), as is a datagram too short for a header.
func (s *Server) handleWithoutConn(l *coapNet.UDPConn, raddr *net.UDPAddr, cm *coapNet.ControlMessage, datagram []byte) {
	const headerLen = 4
	if len(datagram) < headerLen || message.Type((datagram[0]>>4)&0x03) != message.Confirmable {
		return
	}
	s.sendReset(l, raddr, cm, int32(binary.BigEndian.Uint16(datagram[2:4])), "confirmable non-request from a peer without a connection")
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

		create, ignore := s.datagramAdmission(packet.buf)
		if ignore {
			continue
		}
		cc, created, err := s.lookupConn(l, packet.raddr, laddr, connLookup{create: create, received: true}, true)
		if err != nil {
			s.reportGetConnError(packet.raddr, err)
			continue
		}
		if cc == nil {
			s.handleWithoutConn(l, packet.raddr, packet.cm, packet.buf)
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

// endpointMessageIDAdmissionErr returns the error acquireEndpointMessageID
// would return for endpoint, without acquiring anything. Caller holds
// connsMutex.
func (s *Server) endpointMessageIDAdmissionErr(endpoint string, now time.Time) error {
	if err := s.validateEndpointMessageIDCache(); err != nil {
		return err
	}
	if s.cfg.EndpointMessageIDCache.OverflowMode == EndpointMessageIDFailClosed && !s.messageIDs.admits(endpoint, now) {
		return fmt.Errorf("cannot track endpoint %s: %w", endpoint, ErrEndpointMessageIDsFull)
	}
	return nil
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
	return s.lookupOrCreateConn(udpConn, raddr, laddr, connLookup{create: true, received: true})
}

func (s *Server) lookupOrCreateConn(udpConn *coapNet.UDPConn, raddr, laddr *net.UDPAddr, lookup connLookup) (cc *client.Conn, created bool, err error) {
	s.connsMutex.Lock()
	warnOverflow := false
	var evicted *connCloser
	defer func() {
		s.connsMutex.Unlock()
		if evicted != nil {
			// Closing the session waits for its writes, so not under connsMutex.
			evicted.complete()
		}
		if warnOverflow {
			s.cfg.Errors(fmt.Errorf("%w: admitting peers with untracked message ID sequences", ErrEndpointMessageIDsFull))
		}
	}()
	key := getConnKey(raddr, laddr)
	cc = s.findConn(key, raddr, laddr)

	now := time.Now()
	if cc != nil {
		if lookup.received {
			s.touchConnLocked(cc, now)
		}
		return cc, false, nil
	}
	if !lookup.create {
		return nil, false, nil
	}
	// Checked under connsMutex, which detachSessions holds while it detaches the
	// connections: a connection is either in that snapshot or never created.
	if s.ctx.Err() != nil {
		return nil, false, errServerShuttingDown
	}
	endpoint := getEndpointKey(raddr)
	// Checked before the message-ID sequence is acquired, so a refused peer
	// leaves no state behind.
	if admitErr := s.closingAdmissionErr(endpoint); admitErr != nil {
		return nil, false, admitErr
	}
	// Closed connections leave s.conns as soon as their close starts; those
	// still closing are bounded by the closing-connection limits instead.
	if s.cfg.MaxConnections != 0 && uint64(len(s.conns)) >= uint64(s.cfg.MaxConnections) {
		// Evict only once nothing else can refuse the new connection, so a
		// refused peer does not cost an idle one its connection.
		if midErr := s.endpointMessageIDAdmissionErr(endpoint, now); midErr != nil {
			return nil, false, midErr
		}
		evicted = s.evictIdleConnLocked(now)
		if evicted == nil {
			return nil, false, ErrMaxConnectionsReached
		}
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
	closer := &connCloser{s: s, key: key, endpoint: endpoint, cc: cc, session: session, closeDone: make(chan struct{}), lastReceived: now}
	cc.SetContextValue(closeKey, closer.close)
	// Connections closed elsewhere (inactivity, Conn.Close, a canceled server)
	// start their server-side close as soon as they are canceled instead of at
	// the next periodic run, so they are counted against maxClosingConns.
	context.AfterFunc(cc.Context(), func() { closer.close() })
	cc.AddOnClose(func() { s.onConnClose(key, endpoint, tracked, cc) })
	s.conns[key] = cc
	s.openPeers[endpoint]++
	s.evictionElems[cc] = s.evictionOrder.PushFront(closer)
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

// connCloser closes a connection on the server side. Its close is stored under
// closeKey: the first call unpublishes the connection, closes the session and
// returns a channel that is closed once the session shutdown (including
// OnClose callbacks) is done; later calls return the same channel.
type connCloser struct {
	s             *Server
	key, endpoint string
	cc            *client.Conn
	session       *Session
	closeDone     chan struct{}
	// started and lastReceived are guarded by the server's connsMutex.
	started      bool
	lastReceived time.Time
}

func (c *connCloser) close() <-chan struct{} {
	c.s.connsMutex.Lock()
	started := c.startLocked()
	c.s.connsMutex.Unlock()
	if started {
		c.complete()
	}
	return c.closeDone
}

// startLocked unpublishes the connection and counts it as closing, and reports
// whether this call did so. Caller holds connsMutex and, if it returns true,
// calls complete once it has released connsMutex.
func (c *connCloser) startLocked() bool {
	if c.started {
		return false
	}
	c.started = true
	s := c.s
	decrementPeer(s.openPeers, c.endpoint)
	s.closingPeers[c.endpoint]++
	s.closingTotal++
	s.pendingCloses[c.closeDone] = struct{}{}
	// Unpublish the connection so the peer can be served by a replacement
	// while OnClose callbacks run outside the read and periodic loops.
	if s.conns[c.key] == c.cc {
		delete(s.conns, c.key)
	}
	if e, ok := s.evictionElems[c.cc]; ok {
		s.evictionOrder.Remove(e)
		delete(s.evictionElems, c.cc)
	}
	return true
}

// complete closes the session and starts the server-side close. It runs
// without connsMutex, once, after startLocked returned true.
func (c *connCloser) complete() {
	if err := c.session.Close(); err != nil {
		c.s.cfg.Errors(fmt.Errorf("cannot close session: %w", err))
	}
	go c.s.finishConnClose(c.endpoint, c.cc, c.session, c.closeDone)
}

// maxEvictionCandidates bounds the connections one admission inspects for
// eviction, so a server at the limit spends constant time per new peer.
const maxEvictionCandidates = 8

// touchConnLocked records that cc received a datagram. Caller holds
// connsMutex.
func (s *Server) touchConnLocked(cc *client.Conn, now time.Time) {
	e, ok := s.evictionElems[cc]
	if !ok {
		return
	}
	if c, ok := e.Value.(*connCloser); ok {
		c.lastReceived = now
	}
	s.evictionOrder.MoveToFront(e)
}

// evictIdleConnLocked starts closing a connection that has neither received
// nor sent a datagram for EvictIdleConnectionsAfter and has no work in flight
// (see client.Conn.Idle), to make room for a new one, and returns its closer,
// whose complete the caller runs once it has released connsMutex, or nil. It
// inspects at most maxEvictionCandidates connections from the back of
// evictionOrder, where a connection moves to the front when it receives a
// datagram; one that cannot be evicted moves to the front as well, so the next
// admission inspects others, and the order is only roughly that of the last
// received datagram. It evicts nothing while the closing connections are at
// their server-wide limit, which the evicted one would exceed. Caller holds
// connsMutex.
func (s *Server) evictIdleConnLocked(now time.Time) *connCloser {
	minIdle := s.cfg.EvictIdleConnectionsAfter
	if minIdle <= 0 || s.closingTotal >= s.maxClosingConns {
		return nil
	}
	for range maxEvictionCandidates {
		e := s.evictionOrder.Back()
		if e == nil {
			return nil
		}
		c, ok := e.Value.(*connCloser)
		if !ok {
			return nil
		}
		if now.Sub(c.lastReceived) < minIdle || now.Sub(c.session.lastWriteTime()) < minIdle || !c.cc.Idle() {
			s.evictionOrder.MoveToFront(e)
			continue
		}
		c.startLocked()
		return c
	}
	return nil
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

// connLookup says what a connection lookup may do.
type connLookup struct {
	// create allows creating a connection for a peer that has none; without it
	// the lookup returns no connection then.
	create bool
	// received records the lookup as a datagram received from the peer, which
	// keeps its connection from being evicted.
	received bool
}

// getConn gets or creates the connection of a peer that sent a datagram.
func (s *Server) getConn(l *coapNet.UDPConn, raddr *net.UDPAddr, laddr *net.UDPAddr) (*client.Conn, bool, error) {
	return s.lookupConn(l, raddr, laddr, connLookup{create: true, received: true}, true)
}

// lookupConn gets the connection of the peer at raddr, reached through laddr,
// or creates one if lookup allows it; if it does not, it returns no connection
// and no error for a peer without one.
func (s *Server) lookupConn(l *coapNet.UDPConn, raddr *net.UDPAddr, laddr *net.UDPAddr, lookup connLookup, firstTime bool) (*client.Conn, bool, error) {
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

	cc, created, err := s.lookupOrCreateConn(l, raddr, laddr, lookup)
	if err != nil || cc == nil {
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
			return s.lookupConn(l, raddr, laddr, lookup, false)
		}
		return nil, false, errors.New("connection is closed")
	}
	return cc, created, nil
}

// NewConn creates or gets a connection for the provided remote address. A new
// connection counts against MaxConnections: at the limit NewConn returns
// ErrMaxConnectionsReached.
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
	// NewConn receives nothing from the peer, so it does not keep an existing
	// connection from being evicted.
	cc, _, err := s.lookupConn(l, addr, localAddr, connLookup{create: true}, true)
	return cc, err
}
