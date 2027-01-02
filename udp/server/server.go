package server

import (
	"container/list"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"hash/maphash"
	"net"
	"slices"
	"strconv"
	"sync"
	"time"

	"github.com/plgd-dev/go-coap/v3/internal/broadcastaddrs"
	"github.com/plgd-dev/go-coap/v3/internal/closeonce"
	"github.com/plgd-dev/go-coap/v3/internal/connlimit"
	"github.com/plgd-dev/go-coap/v3/internal/queuefull"
	"github.com/plgd-dev/go-coap/v3/internal/stoponcancel"
	"github.com/plgd-dev/go-coap/v3/internal/writecontext"
	"github.com/plgd-dev/go-coap/v3/message"
	"github.com/plgd-dev/go-coap/v3/message/codes"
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
	doneCtx context.Context
	ctx     context.Context
	// multicastRequests and multicastHandler are keyed by the token bytes of
	// a discovery: distinct tokens can share a Token.Hash.
	multicastRequests *coapSync.Map[string, *pool.Message]
	multicastHandler  *coapSync.Map[string, *multicastResponseHandler]
	serverStartedChan chan struct{}
	doneCancel        context.CancelFunc
	cancel            context.CancelFunc

	// queueFull rate-limits reports of messages dropped for a full received
	// message queue (see reportQueueFull). It is guarded by queueFullMutex:
	// datagrams held for an initializing connection are processed by the
	// goroutine that runs its OnNewConn, not by the read loop.
	queueFullMutex sync.Mutex
	queueFull      queuefull.Reporter

	connsMutex sync.Mutex
	conns      map[string]*client.Conn
	// peerConns lists, per remote endpoint (getEndpointKey), the open
	// connections in conns, oldest first, so a datagram sent to a wildcard
	// local address (multicast or broadcast) continues on the peer's connection.
	peerConns map[string][]peerConn
	// wildcardLocalKeys holds, per conn keyed by a wildcard local address, the localKey of the
	// concrete local address it took its first unicast datagram for (see adoptLocalAddr).
	wildcardLocalKeys map[*client.Conn]string
	// initializing holds the connections whose OnNewConn callback has not
	// returned yet, or whose held datagrams are still being processed, with
	// the datagrams received for them meanwhile (see initConn). Guarded by
	// connsMutex.
	initializing map[*client.Conn]*connInit
	// initializingCount is len(initializing), changed only under connsMutex
	// together with it, so that holdForInit skips connsMutex while no
	// connection is initializing (see holdForInit).
	initializingCount atomic.Int32
	// drains counts the running drainHeld goroutines, so that Serve returns
	// only once they have returned. finishInit adds to it under connsMutex
	// only while the server context is not canceled, and detachSessions
	// cancels the context under connsMutex before Serve waits, so no Add
	// races with that Wait.
	drains sync.WaitGroup
	// heldSeed keys the hashes by which holdForInit tells a retransmission of
	// a held confirmable datagram from another datagram with its message ID.
	heldSeed       maphash.Seed
	broadcastAddrs *broadcastaddrs.Addrs
	// openPeers and closingPeers count, per remote endpoint (endpointKeyOn),
	// the connections whose close has not started yet and those whose close
	// (waiting for active handlers, then OnClose callbacks) is still running,
	// whatever local address (wildcard or concrete) they were keyed by.
	openPeers    map[string]int
	closingPeers map[string]int
	// openHosts counts, per remote host (connlimit.HostOf of the endpoint), the
	// connections openPeers counts.
	openHosts map[string]int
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
	// evictionOrder lists the open connections' closers, the one that has
	// received a datagram least recently at the back; evictionElems maps each
	// connection to its element. Both are guarded by connsMutex.
	evictionOrder list.List
	evictionElems map[*client.Conn]*list.Element
	// evictionClock returns the time eviction measures idleness by; tests
	// replace it.
	evictionClock func() time.Time
	// initWaitWarning is how long NewConn waits for the OnNewConn of a
	// connection that another goroutine is initializing before it reports
	// the wait (see waitForInit); tests replace it.
	initWaitWarning time.Duration
	// beforeRead, if set, is called by the read loop right before it reads
	// the listener; tests set it to see the read loop wait in the read.
	beforeRead             func()
	messageIDs             *endpointMessageIDs
	nextMIDOverflowWarning time.Time
	// nextClosingLimitWarning rate-limits ErrClosingConnectionsLimit reports.
	nextClosingLimitWarning time.Time
	// nextMaxConnectionsWarning rate-limits ErrMaxConnectionsReached reports.
	nextMaxConnectionsWarning time.Time
	// nextMaxConnectionsPerHostWarning rate-limits
	// ErrMaxConnectionsPerHostReached reports.
	nextMaxConnectionsPerHostWarning time.Time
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
	stopListener closeonce.Closer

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
		multicastHandler:       coapSync.NewMap[string, *multicastResponseHandler](),
		multicastRequests:      coapSync.NewMap[string, *pool.Message](),
		serverStartedChan:      serverStartedChan,
		doneCtx:                doneCtx,
		doneCancel:             doneCancel,
		conns:                  make(map[string]*client.Conn),
		peerConns:              make(map[string][]peerConn),
		wildcardLocalKeys:      make(map[*client.Conn]string),
		initializing:           make(map[*client.Conn]*connInit),
		heldSeed:               maphash.MakeSeed(),
		broadcastAddrs:         broadcastaddrs.New(net.InterfaceAddrs),
		openPeers:              make(map[string]int),
		closingPeers:           make(map[string]int),
		openHosts:              make(map[string]int),
		maxClosingConns:        closingLimit.MaxTotal,
		maxClosingConnsPerPeer: closingLimit.MaxPerPeer,
		pendingCloses:          make(map[<-chan struct{}]struct{}),
		evictionElems:          make(map[*client.Conn]*list.Element),
		messageIDs:             newEndpointMessageIDs(cfg.EndpointMessageIDCache.MaxEntries, cfg.EndpointMessageIDCache.Unlimited),

		evictionClock:   time.Now,
		initWaitWarning: defaultInitWaitWarning,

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
	if mayBeGroupDestination(l, cm, listenerLocalAddr(l)) {
		// A datagram that may have been sent to a group gets no Reset, as it
		// gets none from handleWithoutConn: messages to a group are
		// Non-confirmable (RFC 7252 section 8.1), and a Reset from every
		// member of the group would multiply the traffic sent to a possibly
		// forged source (section 11.3). This deliberately departs from the
		// rejection with a Reset of section 4.2 (see dropGroupConfirmable).
		// Without a destination it is also skipped for a unicast datagram
		// to a listener that is bound to a group address or has joined a
		// group, which cannot be told apart from a group one then.
		return
	}

	raddr, ok := cc.RemoteAddr().(*net.UDPAddr)
	if !ok || raddr == nil {
		return
	}

	rstCM := resetControlMessage(cm, cc.ReplyInterface(cm))
	if session, ok := cc.Session().(*Session); ok {
		rstCM = session.withLocalIP(rstCM)
	}
	s.sendReset(l, raddr, rstCM, malformedErr.MessageID, "malformed confirmable packet")
}

// sendReset sends a Reset for the message with the given ID to raddr through
// l with the control message rstCM (see resetControlMessage); what names the
// rejected message in error reports.
func (s *Server) sendReset(l *coapNet.UDPConn, raddr *net.UDPAddr, rstCM *coapNet.ControlMessage, mid int32, what string) {
	resetDatagram, err := makeResetDatagram(mid)
	if err != nil {
		s.cfg.Errors(fmt.Errorf("%v: cannot build reset for %s: %w", raddr, what, err))
		return
	}
	ctx, cancel := writecontext.New(context.Background(), s.ctx, s.cfg.WriteTimeout)
	defer cancel()
	writeOpts := []coapNet.UDPWriteOption{coapNet.WithContext(ctx), coapNet.WithRemoteAddr(raddr)}
	if rstCM != nil {
		writeOpts = append(writeOpts, coapNet.WithControlMessage(rstCM))
	}
	if err := l.WriteWithOptions(resetDatagram, writeOpts...); err != nil {
		s.cfg.Errors(fmt.Errorf("%v: cannot send reset for %s: %w", raddr, what, err))
	}
}

// listenerLocalAddr returns the address l is bound to, which stands in for the
// local address of a datagram whose destination is unknown: for such a
// datagram resolvePacketLocalAddr keeps that address, so it is the one a reply
// path that does not carry the resolved local address compares (see
// mayBeGroupDestination).
func listenerLocalAddr(l *coapNet.UDPConn) *net.UDPAddr {
	if l == nil {
		return nil
	}
	laddr, _ := l.LocalAddr().(*net.UDPAddr)
	return laddr
}

// mayBeGroupDestination reports whether a datagram received on l with cm,
// resolved to the local address laddr, may have been sent to a group. With its
// destination in cm, the answer is cm.IsGroup, which covers the broadcast
// addresses of the local networks that resolvePacketLocalAddr marks. Without
// it, as on Windows, which gives no control messages, a datagram is taken as
// sent to a group when l is bound to a group address or has joined a
// multicast group, so such a listener sends no Reset for a unicast one
// either; on a listener that has not, such as a plain unicast server, the
// peer is answered as before, although a broadcast to a wildcard listener
// cannot be told apart then (a known limitation: telling it apart would cost
// every unicast peer its Reset).
func mayBeGroupDestination(l *coapNet.UDPConn, cm *coapNet.ControlMessage, laddr *net.UDPAddr) bool {
	if cm != nil && len(cm.Dst) > 0 {
		return cm.IsGroup()
	}
	if laddr != nil && (laddr.IP.IsMulticast() || laddr.IP.Equal(net.IPv4bcast)) {
		return true
	}
	return l != nil && l.HasJoinedGroups()
}

// coapVersion is the only CoAP version (RFC 7252 §3).
const coapVersion = 1

// Response classes (RFC 7252 §12.1.2): 2.xx to 5.xx. Classes 1, 6 and 7 are
// reserved.
const (
	minResponseCode codes.Code = 2 << 5
	maxResponseCode codes.Code = 6<<5 - 1
)

// datagramAdmission reports whether a datagram may create a connection for a
// peer that has none, and whether it is to be ignored whatever connection the
// peer has. A new connection has no exchange in flight, so only a Confirmable
// or Non-confirmable request can start anything on it; an ACK or RST, even one
// carrying a request code, and a response nothing waits for cannot. A
// Confirmable or Non-confirmable response that may answer a multicast request
// of the server, which is Non-confirmable (RFC 7252 §8.1), so is never
// acknowledged, is the exception: it goes to a connection, which passes it to
// the multicast handler. So is any response when an UnmatchedResponseHandler is
// set, as it may claim one. A datagram whose header or token is malformed, such
// as one with a token length over 8 (RFC 7252 §3) or shorter than its token,
// creates none either. A message of an unknown CoAP version is ignored (RFC
// 7252 §3). A datagram too short for a header creates no connection; an
// existing connection reports it as malformed.
func (s *Server) datagramAdmission(datagram []byte) (create, ignore bool) {
	if len(datagram) < coapHeaderLen {
		return false, false
	}
	if datagram[0]>>coapVersionShift != coapVersion {
		return false, true
	}
	tkl := int(datagram[0] & 0x0f)
	if tkl > message.MaxTokenSize || len(datagram) < coapHeaderLen+tkl {
		return false, false
	}
	code := codes.Code(datagram[1])
	typ := headerType(datagram)
	if typ != message.Confirmable && typ != message.NonConfirmable {
		return false, false
	}
	if code != codes.Empty && code>>coapClassShift == 0 {
		// A request: class 0 with a nonzero detail.
		return true, false
	}
	if code >= minResponseCode && code <= maxResponseCode {
		if s.cfg.UnmatchedResponseHandler != nil {
			// The handler may claim the response, and only a connection calls it.
			return true, false
		}
		if h, ok := s.multicastHandler.Load(string(datagram[coapHeaderLen : coapHeaderLen+tkl])); ok && h.accepting() {
			return true, false
		}
	}
	return false, false
}

// handleWithoutConn handles a datagram that created no connection for a peer
// without one, so takes no MaxConnections slot: a Confirmable message (a CoAP
// ping, a response nothing waits for or a message with a malformed header) is
// rejected with a Reset, others are ignored (RFC 7252 §4.2, §4.3), as is a
// datagram too short for a header. A Confirmable message that may have been
// sent to a group is ignored as well: messages to a group are Non-confirmable
// (RFC 7252 §8.1), and a Reset from every member of the group would multiply
// the traffic sent to a possibly forged source. laddr is the local address the
// datagram was resolved to (resolvePacketLocalAddr).
func (s *Server) handleWithoutConn(l *coapNet.UDPConn, raddr, laddr *net.UDPAddr, cm *coapNet.ControlMessage, datagram []byte) {
	if len(datagram) < coapHeaderLen || headerType(datagram) != message.Confirmable || mayBeGroupDestination(l, cm, laddr) {
		return
	}
	rstCM := resetControlMessage(cm, cm.ReplyIfIndex(raddr.IP))
	s.sendReset(l, raddr, rstCM, int32(binary.BigEndian.Uint16(datagram[2:4])), "confirmable non-request from a peer without a connection")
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
	if s.beforeRead != nil {
		s.beforeRead()
	}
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
	if cm != nil && s.broadcastAddrs.IsBroadcast(cm.Dst) {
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
// at most once a second (see queuefull.Reporter).
func (s *Server) reportQueueFull(remoteAddr net.Addr, err error) {
	s.queueFullMutex.Lock()
	defer s.queueFullMutex.Unlock()
	s.queueFull.Report(s.cfg.Errors, remoteAddr, err)
}

// flushQueueFull reports the drops that the rate limit has not reported yet.
func (s *Server) flushQueueFull() {
	s.queueFullMutex.Lock()
	defer s.queueFullMutex.Unlock()
	s.queueFull.Flush(s.cfg.Errors)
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
		// It may reach a conn that findOpenConn shares with unicast exchanges
		// of the peer, so it does not close that conn; Serve closes one it
		// created for it.
		s.cfg.Errors(fmt.Errorf("%v: dropping group packet: %w", cc.RemoteAddr(), err))
		return
	}
	s.closeConnection(cc)
	s.cfg.Errors(fmt.Errorf("%v: cannot process packet: %w", cc.RemoteAddr(), err))
}

// Serve reads datagrams from l and serves its peers until Stop is called, the
// server context (options.WithContext) is cancelled, or a read fails. A server
// serves once: a later Serve returns ErrServerClosed. Cancelling the server
// context stops the server as Stop does: it closes l, also while Serve waits
// for a datagram, and closes the connections. However Serve ends, it stops the
// server, which closes l, and it returns only once the OnClose callbacks that
// the server runs have finished (see Stop). The TCP and DTLS servers likewise
// close their listener when Serve returns.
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
		// Held datagrams are processed by drainHeld as the read loop processes
		// the others: a drain that runs a callback, such as a RequestMonitor,
		// when the server stops is waited for, as the read loop would be, and
		// drops the rest of its datagrams.
		s.drains.Wait()
		s.doneCancel()
		s.listenMutex.Lock()
		defer s.listenMutex.Unlock()
		s.listen = nil
	}()
	// A cancelled server context stops the server as Stop does: a read does
	// not watch the context while it waits, so the listener must be closed to
	// wake it. Serve waits for that Stop, so it reports nothing once Serve has
	// returned.
	defer stoponcancel.Start(s.ctx, s.Stop)()

	// One extra byte so that an oversized datagram is not silently truncated to
	// MaxMessageSize and is rejected before selecting a peer connection.
	m := make([]byte, uint64(s.cfg.MaxMessageSize)+1)

	s.cfg.PeriodicRunner(func(now time.Time) bool {
		s.handleInactivityMonitors(now)
		return s.ctx.Err() == nil
	})
	// Report the drops that the rate limit has not reported yet.
	defer s.flushQueueFull()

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

		if err := s.handleDatagram(l, packet); err != nil {
			return err
		}
	}
}

// handleDatagram handles a datagram that Serve read from l. It returns an
// error only when the local address of l cannot be read, which ends Serve.
// A datagram from a group address is dropped, see broadcastaddrs.Addrs.IsGroup.
func (s *Server) handleDatagram(l *coapNet.UDPConn, packet incomingDatagram) error {
	if s.broadcastAddrs.IsGroup(packet.raddr.IP) || addressFamiliesDiffer(packet.raddr, packet.cm) {
		return nil
	}
	laddr, err := s.resolvePacketLocalAddr(l, packet.cm)
	if err != nil {
		return err
	}
	if dropGroupConfirmable(packet.cm, packet.buf) {
		return nil
	}

	create, ignore := s.datagramAdmission(packet.buf)
	if ignore {
		return nil
	}
	cc, created, err := s.getConnOn(l, packet.raddr, laddr, packet.cm.GetIfIndex(), connLookup{create: create, received: true}, true)
	if err != nil {
		s.reportGetConnError(packet.raddr, err)
		return nil
	}
	if cc == nil {
		s.handleWithoutConn(l, packet.raddr, laddr, packet.cm, packet.buf)
		return nil
	}
	if s.holdForInit(cc, packet.cm, packet.buf) {
		return nil
	}
	if err := cc.ProcessNonBlocking(packet.cm, packet.buf); err != nil {
		s.handlePacketError(l, cc, created, packet.cm, err)
	}
	return nil
}

// addressFamiliesDiffer reports whether a datagram received with cm names a
// source of one address family and a destination of the other. The two
// addresses of an IP packet are of one family; an IPv6 packet whose source is an
// IPv4-mapped address (RFC 4291 section 2.5.5.2) would otherwise be taken for
// one of the IPv4 peer, whose connection would then send from an IPv6 address.
// It is false when the destination is unknown.
func addressFamiliesDiffer(raddr *net.UDPAddr, cm *coapNet.ControlMessage) bool {
	return raddr != nil && cm != nil && len(cm.Dst) > 0 && coapNet.IsIPv6(raddr.IP) != coapNet.IsIPv6(cm.Dst)
}

// dropGroupConfirmable screens a datagram received with cm before any
// connection sees it, and reports whether it is to be dropped. A Confirmable
// message sent to a group (cm.IsGroup: a multicast address or a broadcast
// address that resolvePacketLocalAddr or Session.Run marked) would otherwise be
// acknowledged or rejected with a Reset, each member of the group sending its
// own to a source that may be forged. Messages to a group are Non-confirmable
// (RFC 7252 section 8.1), and an endpoint should not amplify traffic toward an
// unverified source (section 11.3), so, as anti-reflection policy, a
// Confirmable request sent to a group is processed as the Non-confirmable
// request it was to be (its type is rewritten in datagram), so that it is
// never acknowledged, and any other Confirmable message sent to a group, such
// as a CoAP ping or a response, is dropped: this deliberately departs from the
// rejection with a Reset of section 4.2. A datagram whose destination is
// unknown (no control message, as on Windows) is passed on: an established
// connection still answers it, so that unicast pings and requests keep working
// on a listener that has joined a group; see mayBeGroupDestination for the
// paths that stay silent then.
//
// datagram is the read buffer of this datagram alone: the read loop processes
// it before it reads the next one, a held copy is cloned from it after the
// rewrite, and the rewritten type is not protected by OSCORE (RFC 8613
// section 5.4).
func dropGroupConfirmable(cm *coapNet.ControlMessage, datagram []byte) bool {
	if !cm.IsGroup() || len(datagram) < coapHeaderLen || datagram[0]>>coapVersionShift != coapVersion {
		return false
	}
	if headerType(datagram) != message.Confirmable {
		return false
	}
	if code := codes.Code(datagram[1]); code == codes.Empty || code>>coapClassShift != 0 {
		// Not a request (class 0 with a nonzero detail).
		return true
	}
	setHeaderNonConfirmable(datagram)
	return false
}

// Layout of the first bytes of a CoAP message (RFC 7252 section 3): the
// version in the two high bits and the type in the next two bits of the first
// byte, then the code, whose three high bits are its class.
const (
	coapHeaderLen    = 4
	coapVersionShift = 6
	coapTypeShift    = 4
	coapTypeMask     = 0x03
	coapClassShift   = 5
)

// headerType returns the type of the CoAP message whose header datagram
// starts with; datagram holds at least coapHeaderLen bytes.
func headerType(datagram []byte) message.Type {
	return message.Type((datagram[0] >> coapTypeShift) & coapTypeMask)
}

// setHeaderNonConfirmable makes the CoAP message whose header datagram starts
// with Non-confirmable.
func setHeaderNonConfirmable(datagram []byte) {
	datagram[0] = datagram[0]&^(coapTypeMask<<coapTypeShift) | byte(message.NonConfirmable)<<coapTypeShift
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
	case errors.Is(err, ErrMaxConnectionsPerHostReached):
		report = s.shouldReport(&s.nextMaxConnectionsPerHostWarning, time.Now())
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
// it, so Stop can wait for them. A connection's OnClose callbacks run once
// its active handlers (see client.Conn.StopReceivedMessageProcessing) have
// returned. Serve returns only after all OnClose callbacks that the server
// runs when closing its connections have finished: wait for Serve to return
// before releasing resources that OnClose callbacks use. Serve also waits
// for the goroutines that process the datagrams held for a connection while
// its OnNewConn ran (see OnNewConnFunc): once the server stops they drop the
// datagrams they have not processed yet, but a callback, such as a
// RequestMonitor or Errors, that one of them runs when Stop is called holds
// up Serve until it returns, as it would in the read loop. A callback added
// after a connection's OnClose callbacks have started runs at once in the
// goroutine that adds it (see Conn.AddOnClose). Serve waits for it when that goroutine is a handler of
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
	if err := s.stopListener.Close(s.closeListener); err != nil {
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
func (s *Server) closeListener() error {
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
	if l == nil {
		return nil
	}
	return l.Close()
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

// ErrMaxConnectionsPerHostReached means that no new connection is created for
// a peer because the server holds MaxConnectionsPerHost connections of its host
// already.
var ErrMaxConnectionsPerHostReached = coapNet.ErrMaxConnectionsPerHostReached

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
//
// The Zone of laddr is not a part of the key: it is that of the listener or of the caller of NewConn,
// which the control message of a datagram to the same address does not have. The interface replaces it.
func connKeyOn(raddr, laddr *net.UDPAddr, ifIndex int) string {
	normalizedLocalAddr := *laddr
	normalizedLocalAddr.Zone = ""
	if len(normalizedLocalAddr.IP) > 0 && normalizedLocalAddr.IP.IsMulticast() {
		// Multicast destination address does not identify a unique server-side source address.
		// Normalize it to avoid creating one conn key per multicast group.
		normalizedLocalAddr.IP = nil
	}
	if len(normalizedLocalAddr.IP) > 0 && normalizedLocalAddr.IP.IsUnspecified() {
		// Wildcard listener addresses (0.0.0.0 / ::) are placeholders and do not identify
		// a concrete destination address selected by the kernel for outgoing packets.
		normalizedLocalAddr.IP = nil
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

// linkLocalInterface returns the interface that the Zone of the first link-local address among addrs
// that has one names, by its name or index, or nil when there is none.
func linkLocalInterface(addrs ...*net.UDPAddr) (*net.Interface, error) {
	for _, addr := range addrs {
		if addr == nil || addr.Zone == "" || !addr.IP.IsLinkLocalUnicast() {
			continue
		}
		iface, err := net.InterfaceByName(addr.Zone)
		if err == nil {
			return iface, nil
		}
		if ifIndex, errIndex := strconv.Atoi(addr.Zone); errIndex == nil {
			if iface, err = net.InterfaceByIndex(ifIndex); err == nil {
				return iface, nil
			}
		}
		return nil, fmt.Errorf("invalid zone of address %v: %w", addr, err)
	}
	return nil, nil //nolint:nilnil // no address names an interface
}

// resolveZones returns the addresses that NewConn got as the lookup of a datagram of the peer has them,
// and the index of the interface that their zones name, or 0 when there is none: otherwise the datagrams
// of the peer would miss the conn. Only an IPv6 link-local peer has a zone then, the name of the
// interface; for the others the index tells it (see connKeyOn). The zone of a group address is kept, as
// the group is joined on a link.
func resolveZones(raddr, laddr *net.UDPAddr) (_, _ *net.UDPAddr, ifIndex int, _ error) {
	iface, err := linkLocalInterface(raddr, laddr)
	if err != nil {
		return nil, nil, 0, err
	}
	zone := ""
	if iface != nil {
		ifIndex, zone = iface.Index, iface.Name
	}
	peerZone := ""
	if raddr != nil && raddr.IP.To4() == nil && raddr.IP.IsLinkLocalUnicast() {
		peerZone = zone
	}
	return withZone(raddr, peerZone), withZone(laddr, ""), ifIndex, nil
}

// withZone returns a copy of addr, a unicast address, with zone. Another address is returned as it is.
func withZone(addr *net.UDPAddr, zone string) *net.UDPAddr {
	if addr == nil || addr.IP.IsMulticast() {
		return addr
	}
	zoned := *addr
	zoned.Zone = zone
	return &zoned
}

// adoptLocalAddr records that cc, when it has no local address yet, takes the address ip, whose localKey
// is local, with a unicast datagram to it or a NewConn from it. A conn sends its messages from one local
// address, the destination of the request they answer (RFC 7252, Section 5.3.2), such as the registration
// of an observation (RFC 7641, Section 3.2); a request sent to another local address gets a conn of its own
// instead. The interface is not a part of this, as NewConn does not know it.
//
// The adopted address becomes the source of the conn's messages that carry none, such as a response
// to a later group request or a request of NewConn, so the peer keeps sending to the address the conn
// takes. Until it adopts one, the system chooses the source: a NewConn without a local address sends
// its first request from an address the system picks, and if the peer sends to another local address
// first, the conn adopts that one; a later NewConn with a local address that adopts it changes the
// source of a conn that already sent from the picked one. Caller holds connsMutex.
func (s *Server) adoptLocalAddr(cc *client.Conn, local string, ip net.IP) {
	if _, ok := s.wildcardLocalKeys[cc]; ok {
		return
	}
	s.wildcardLocalKeys[cc] = local
	if session, isSession := cc.Session().(*Session); isSession {
		session.setLocalIP(ip)
	}
}

// pinLinkLocalConn pins cc, looked up for raddr and laddr on the interface ifIndex, to that interface
// if one of the addresses is link-local. The lookup does so, not only the processing of the datagram,
// which may be held until OnNewConn has returned: meanwhile a NewConn that names another interface would
// take the conn. Caller holds connsMutex.
func pinLinkLocalConn(cc *client.Conn, raddr, laddr *net.UDPAddr, ifIndex int) {
	if raddr.IP.IsLinkLocalUnicast() || laddr.IP.IsLinkLocalUnicast() {
		cc.PinInterface(ifIndex)
	}
}

// findOpenConn returns the conn of the peer at raddr for a datagram to, or a NewConn from, the local
// address laddr on the interface ifIndex (0 when unknown, as in a NewConn without a zone), or nil when a
// new conn is to be created. This is the only place that decides it:
//
//   - The conn that has the local address is used: the one keyed by it, or the one that took it (see
//     adoptLocalAddr). Otherwise a conn that has none yet takes it. So each conn sends from one address,
//     and gets the datagrams that the peer sends there.
//   - A wildcard laddr (see isWildcardLocalAddr) names no address, so any conn of the peer is used. The
//     datagrams that continue the exchange, e.g. the requests for the next blocks of the response to a
//     multicast request, carry a concrete address and reach the conn that the peer already has.
//   - A conn of a link-local exchange belongs to one interface, as the same address on another link is
//     another peer. It is not used for another interface. One that is not pinned yet, e.g. a conn
//     that NewConn created, is used for any, and then pinned (see pinLinkLocalConn).
//   - A routable peer's conn for a link-local address of the server sends from that address on its link.
//     It is not used for a wildcard laddr, and another conn of such a peer never takes that address.
//   - Of several conns that fit, one of the interface is preferred, then the oldest one.
//
// A closed conn is returned only when it still holds the key that a new one would get, so that the caller
// replaces it.
// Caller holds connsMutex.
func (s *Server) findOpenConn(raddr, laddr *net.UDPAddr, ifIndex int) *client.Conn {
	keyed := s.conns[connKeyOn(raddr, laddr, ifIndex)]
	local := localKey(raddr, laddr)
	if keyed != nil && local != "" {
		// No other conn has the address on this interface.
		return keyed
	}
	linkLocal := raddr.IP.IsLinkLocalUnicast() || laddr.IP.IsLinkLocalUnicast()
	var found *client.Conn
	best := 0
	for _, pc := range s.peerConns[getEndpointKey(raddr)] {
		if linkLocal && !pc.fitsInterface(ifIndex) {
			continue
		}
		rank, ok := s.peerConnRank(pc, raddr, laddr, ifIndex, local)
		if ok && (found == nil || rank < best) {
			found, best = pc.cc, rank
		}
	}
	if found == nil {
		return keyed
	}
	if local != "" {
		s.adoptLocalAddr(found, local, laddr.IP)
	}
	return found
}

// peerConnRank reports whether the conn pc of raddr is open and may be used for laddr, whose localKey is
// local, and how well it fits with the interface ifIndex, 0 before 3 (see findOpenConn). Caller holds
// connsMutex.
func (s *Server) peerConnRank(pc peerConn, raddr, laddr *net.UDPAddr, ifIndex int, local string) (rank int, ok bool) {
	if pc.cc.Context().Err() != nil {
		return 0, false
	}
	rank, ok = s.localAddrRank(pc, raddr, laddr, local)
	if ok && ifIndex != 0 && pc.interfaceIndex() != ifIndex {
		rank++
	}
	return rank, ok
}

// localAddrRank reports whether the conn pc of raddr may be used for laddr, whose localKey is local, and
// how well it fits, 0 before 2 (see findOpenConn). Caller holds connsMutex.
func (s *Server) localAddrRank(pc peerConn, raddr, laddr *net.UDPAddr, local string) (rank int, ok bool) {
	if local == "" {
		return 0, !pc.linkLocalOnly
	}
	has := pc.local
	if has == "" {
		has = s.wildcardLocalKeys[pc.cc]
	}
	switch has {
	case local:
		return 0, true
	case "":
		return 2, raddr.IP.IsLinkLocalUnicast() || !laddr.IP.IsLinkLocalUnicast()
	default:
		return 0, false
	}
}

// localKey returns the key that tells the concrete local address laddr from others of the conns of
// raddr, whatever the interface, or "" for a wildcard one.
func localKey(raddr, laddr *net.UDPAddr) string {
	if isWildcardLocalAddr(laddr) {
		return ""
	}
	return getConnKey(raddr, laddr)
}

// peerConn is a conn of a remote endpoint with the index of the interface its first datagram arrived on
// (0 when unknown, e.g. a conn created by NewConn).
type peerConn struct {
	cc      *client.Conn
	ifIndex int
	// local is the localKey of the local address that the conn is keyed by, empty for a wildcard one.
	local string
	// linkLocalOnly marks a conn of a routable peer keyed by a link-local local address: it sends from
	// that address, so it never takes the peer's datagrams sent to a wildcard local address.
	linkLocalOnly bool
}

// interfaceIndex returns the interface that the conn is pinned to, or else the one its first datagram
// arrived on, or 0.
func (pc peerConn) interfaceIndex() int {
	if pinned := pc.cc.ReplyInterface(nil); pinned != 0 {
		return pinned
	}
	return pc.ifIndex
}

// fitsInterface reports whether the conn, one of a link-local exchange, may be used for the interface
// ifIndex.
func (pc peerConn) fitsInterface(ifIndex int) bool {
	index := pc.interfaceIndex()
	return ifIndex == 0 || index == 0 || index == ifIndex
}

// isWildcardLocalAddr reports whether laddr names no concrete local address: an unspecified address
// (NewConn without a local address on a wildcard listener) or a multicast group or broadcast address
// (resolvePacketLocalAddr maps both to the listener's address). getConn always passes a non-nil laddr.
func isWildcardLocalAddr(laddr *net.UDPAddr) bool {
	return laddr != nil && (len(laddr.IP) == 0 || laddr.IP.IsUnspecified() || laddr.IP.IsMulticast())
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
				return s.loadMulticastRequest(token, cc.AcquireMessage)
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

// loadMulticastRequest returns a copy of the discovery request with token,
// acquired by acquire. Discoveries are keyed by the token bytes, so a token
// that only shares the Token.Hash of a discovery finds none.
func (s *Server) loadMulticastRequest(token message.Token, acquire func(context.Context) *pool.Message) (*pool.Message, bool) {
	return s.multicastRequests.LoadWithFunc(string(token), func(m *pool.Message) *pool.Message {
		msg := acquire(m.Context())
		msg.ResetOptionsTo(m.Options())
		msg.SetCode(m.Code())
		msg.SetToken(m.Token())
		msg.SetMessageID(m.MessageID())
		return msg
	})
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

// admitNewConnLocked reports whether a new connection may be created for the
// peer at raddr, whose endpoint key is endpoint; now is the time of
// evictionClock. At MaxConnections it evicts an
// idle connection to make room and returns its closer, whose complete the
// caller runs once it has released connsMutex. Caller holds connsMutex.
func (s *Server) admitNewConnLocked(raddr *net.UDPAddr, endpoint string, now time.Time) (*connCloser, error) {
	// Checked under connsMutex, which detachSessions holds while it detaches the
	// connections: a connection is either in that snapshot or never created.
	if s.ctx.Err() != nil {
		return nil, errServerShuttingDown
	}
	// Checked before the message-ID sequence is acquired, so a refused peer
	// leaves no state behind.
	if admitErr := s.closingAdmissionErr(endpoint); admitErr != nil {
		return nil, admitErr
	}
	// Checked before eviction as well: a peer refused for its host does not
	// cost another host an idle connection.
	if limit := s.cfg.MaxConnectionsPerHost; limit != 0 && int64(s.openHosts[connlimit.HostOf(endpoint)]) >= int64(limit) {
		return nil, ErrMaxConnectionsPerHostReached
	}
	// Closed connections leave s.conns as soon as their close starts; those
	// still closing are bounded by the closing-connection limits instead.
	if s.cfg.MaxConnections == 0 || uint64(len(s.conns)) < uint64(s.cfg.MaxConnections) {
		return nil, nil //nolint:nilnil // admitted with room to spare: nothing to evict
	}
	// Evict only once nothing else can refuse the new connection, so a refused
	// peer does not cost an idle one its connection. The message ID sequence
	// is keyed by the peer's address whatever the interface. The cache measures
	// expiry by the wall clock, as acquireEndpointMessageID does, not by
	// evictionClock, which only measures idleness.
	if midErr := s.endpointMessageIDAdmissionErr(getEndpointKey(raddr), time.Now()); midErr != nil {
		return nil, midErr
	}
	evicted := s.evictIdleConnLocked(now, endpoint)
	if evicted == nil {
		return nil, ErrMaxConnectionsReached
	}
	return evicted, nil
}

// getOrCreateConnOn gets the open connection of the peer at raddr, reached through laddr on the
// interface ifIndex (0 when unknown), or creates one if lookup allows it. A connection it creates
// is initializing (see initConn), which the caller then runs.
func (s *Server) getOrCreateConnOn(udpConn *coapNet.UDPConn, raddr, laddr *net.UDPAddr, ifIndex int, lookup connLookup) (cc *client.Conn, created bool, err error) {
	s.connsMutex.Lock()
	warnOverflow := false
	var evicted *connCloser
	defer func() {
		s.connsMutex.Unlock()
		if evicted != nil {
			// Closing the session waits for its writes, up to WriteTimeout, so
			// neither under connsMutex nor in the read loop. The evicted conn
			// already counts as closing, so Stop waits for its close.
			go evicted.complete()
		}
		if warnOverflow {
			s.cfg.Errors(fmt.Errorf("%w: admitting peers with untracked message ID sequences", ErrEndpointMessageIDsFull))
		}
	}()
	key := connKeyOn(raddr, laddr, ifIndex)
	endpoint := endpointKeyOn(raddr, ifIndex)
	now := s.evictionClock()
	if cc = s.findOpenConn(raddr, laddr, ifIndex); cc != nil {
		if lookup.received {
			s.touchConnLocked(cc, now)
		} else {
			s.pinConnLocked(cc)
		}
		pinLinkLocalConn(cc, raddr, laddr, ifIndex)
		return cc, false, nil
	}
	if !lookup.create {
		return nil, false, nil
	}
	if evicted, err = s.admitNewConnLocked(raddr, endpoint, now); err != nil {
		return nil, false, err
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
	if !isWildcardLocalAddr(laddr) {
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
	pinLinkLocalConn(cc, raddr, laddr, ifIndex)
	closer := &connCloser{s: s, key: key, endpoint: endpoint, cc: cc, session: session, closeDone: make(chan struct{})}
	cc.SetContextValue(closeKey, closer.close)
	// Connections closed elsewhere (inactivity, Conn.Close, a canceled server)
	// start their server-side close as soon as they are canceled instead of at
	// the next periodic run, so they are counted against maxClosingConns.
	context.AfterFunc(cc.Context(), func() { closer.close() })
	cc.AddOnClose(func() { s.onConnClose(key, midEndpoint, tracked, cc) })
	s.conns[key] = cc
	// Published only together with its init state, so every lookup that finds
	// the conn also finds that it is initializing.
	s.initializing[cc] = &connInit{done: make(chan struct{})}
	s.initializingCount.Add(1)
	s.peerConns[midEndpoint] = append(s.peerConns[midEndpoint], peerConn{
		cc: cc, ifIndex: ifIndex, local: localKey(raddr, laddr),
		linkLocalOnly: laddr.IP.IsLinkLocalUnicast() && !raddr.IP.IsLinkLocalUnicast(),
	})
	s.openPeers[endpoint]++
	s.openHosts[connlimit.HostOf(endpoint)]++
	if lookup.received {
		closer.lastReceived = now
		s.evictionElems[cc] = s.evictionOrder.PushFront(closer)
	} else {
		// Nothing has been received from the peer: once NewConn has
		// returned and its grace period has passed, it is the first
		// candidate for eviction.
		closer.pins = 1
		s.evictionElems[cc] = s.evictionOrder.PushBack(closer)
	}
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
		h, ok := s.multicastHandler.Load(string(r.Token()))
		if !ok {
			return s.cfg.UnmatchedResponseHandler != nil && s.cfg.UnmatchedResponseHandler(w, r)
		}
		return h.handle(w, r)
	}
	cfg.AwaitsPlaintextResponse = func(token message.Token) bool {
		// A discovery is sent by the server, without protection.
		h, ok := s.multicastHandler.Load(string(token))
		return ok && h.accepting()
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
	cfg.OSCOREMaxObservations = s.cfg.OSCOREMaxObservations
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
	if !s.closingAtLimitLocked() {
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

// closingAtLimitLocked reports whether the closing connections are at their
// server-wide limit, where no connection may start closing to make room for
// another. Caller holds connsMutex.
func (s *Server) closingAtLimitLocked() bool {
	return s.closingTotal >= s.maxClosingConns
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
	// started, lastReceived, lastLocalUse and pins are guarded by the
	// server's connsMutex.
	started bool
	// lastReceived is when the connection last received a datagram, zero if
	// it never did.
	lastReceived time.Time
	// lastLocalUse is when NewConn last returned the connection.
	lastLocalUse time.Time
	// pins counts the NewConn calls that have found or created the connection
	// and not yet returned; a pinned connection is not evicted.
	pins int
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
	decrementPeer(s.openHosts, connlimit.HostOf(c.endpoint))
	s.closingPeers[c.endpoint]++
	s.closingTotal++
	s.pendingCloses[c.closeDone] = struct{}{}
	// Unpublish the connection so the peer can be served by a replacement
	// while OnClose callbacks run outside the read and periodic loops.
	if s.conns[c.key] == c.cc {
		delete(s.conns, c.key)
	}
	s.removePeerConn(getEndpointKey(c.session.raddr), c.cc)
	if e, ok := s.evictionElems[c.cc]; ok {
		s.evictionOrder.Remove(e)
		delete(s.evictionElems, c.cc)
	}
	if init := s.initializing[c.cc]; init != nil {
		// Its OnNewConn may still run for long: free the datagrams held for
		// the closed connection now, which finishInit or drainHeld would drop
		// anyway.
		init.dropPendingLocked()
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

// closerLocked returns the closer of the open connection cc, or nil. Caller
// holds connsMutex.
func (s *Server) closerLocked(cc *client.Conn) *connCloser {
	if e, ok := s.evictionElems[cc]; ok {
		if c, ok := e.Value.(*connCloser); ok {
			return c
		}
	}
	return nil
}

// pinConnLocked keeps cc, which NewConn has found or created, from being
// evicted until NewConn returns and calls unpinConn, including while
// OnNewConn runs. Unlike a received datagram, it does not move cc in
// evictionOrder. Caller holds connsMutex.
func (s *Server) pinConnLocked(cc *client.Conn) {
	if c := s.closerLocked(cc); c != nil {
		c.pins++
	}
}

// unpinConn undoes pinConnLocked once NewConn returns cc, and protects cc for
// localUseGrace from then on, so that the caller can start an exchange on it,
// which then keeps it from being idle.
func (s *Server) unpinConn(cc *client.Conn) {
	s.connsMutex.Lock()
	defer s.connsMutex.Unlock()
	if c := s.closerLocked(cc); c != nil && c.pins > 0 {
		c.pins--
		c.lastLocalUse = s.evictionClock()
	}
}

// localUseGrace is how long a connection NewConn returned is not evicted:
// the ACK timeout of the server's connections, at most the idle time.
func (s *Server) localUseGrace(minIdle time.Duration) time.Duration {
	return min(max(s.cfg.TransmissionAcknowledgeTimeout, 0), minIdle)
}

// evictIdleConnLocked starts closing a connection that has neither received
// nor sent a datagram for EvictIdleConnectionsAfter and has no work in flight
// (see client.Conn.Idle), to make room for a new one, and returns its closer,
// whose complete the caller runs once it has released connsMutex, or nil.
//
// It inspects at most maxEvictionCandidates connections, walking from the
// back of evictionOrder, where a connection moves to the front when it
// receives a datagram and a connection NewConn created, which has received
// none, starts at the back. A connection that has received a datagram within
// the idle time ends the walk: the connections in front of it have received
// one more recently, except those moved to the front for being busy and those
// NewConn created. A connection that is busy (it wrote recently or is
// writing, has work in flight or its peer's previous connections are still
// closing) moves to the front, so the next admission inspects others; the
// order is therefore only roughly that of the last received datagram, and a
// busy connection that becomes idle may be found only later. A connection
// that has received nothing and is only protected because NewConn is
// returning it or has just returned it (pinned or within localUseGrace) keeps
// its place, so it is the first candidate once that protection ends.
//
// It evicts nothing while the closing connections are at their server-wide
// limit, which the evicted one would exceed. It passes over, without moving
// it, a connection of the new peer itself (endpoint) whose close would leave
// the peer as many closing connections as closingAdmissionErr refuses it a
// new one at. Caller holds connsMutex.
func (s *Server) evictIdleConnLocked(now time.Time, endpoint string) *connCloser {
	minIdle := s.cfg.EvictIdleConnectionsAfter
	if minIdle <= 0 || s.closingAtLimitLocked() {
		return nil
	}
	grace := s.localUseGrace(minIdle)
	e := s.evictionOrder.Back()
	for range maxEvictionCandidates {
		if e == nil {
			return nil
		}
		prev := e.Prev()
		c, ok := e.Value.(*connCloser)
		if !ok || now.Sub(c.lastReceived) < minIdle {
			return nil
		}
		if s.evictCandidateLocked(e, c, now, minIdle, grace, endpoint) {
			return c
		}
		e = prev
	}
	return nil
}

// evictCandidateLocked starts closing c, the connection of e in
// evictionOrder, and reports true if it may be evicted for a new connection
// of endpoint. Otherwise it reorders e as evictIdleConnLocked describes and
// reports false. Caller holds connsMutex.
func (s *Server) evictCandidateLocked(e *list.Element, c *connCloser, now time.Time, minIdle, grace time.Duration, endpoint string) bool {
	if c.endpoint == endpoint && s.closingPeers[endpoint]+1 >= s.maxClosingConnsPerPeer {
		return false
	}
	if s.evictableLocked(c, now, minIdle, grace) {
		c.startLocked()
		return true
	}
	if !c.lastReceived.IsZero() || !s.locallyProtectedLocked(c, now, grace) {
		s.evictionOrder.MoveToFront(e)
	}
	return false
}

// locallyProtectedLocked reports whether NewConn is returning c (pinned) or
// returned it within grace. Caller holds connsMutex.
func (s *Server) locallyProtectedLocked(c *connCloser, now time.Time, grace time.Duration) bool {
	return c.pins > 0 || now.Sub(c.lastLocalUse) < grace
}

// evictableLocked reports whether c, whose last received datagram is older
// than minIdle, may be evicted. Caller holds connsMutex.
func (s *Server) evictableLocked(c *connCloser, now time.Time, minIdle, grace time.Duration) bool {
	if s.conns[c.key] != c.cc {
		// Not the published connection: evicting it would free no slot.
		return false
	}
	if s.closingPeers[c.endpoint] >= max(s.maxClosingConnsPerPeer-1, 1) {
		// Its peer would be refused a new connection while this one closes.
		// With MaxPerPeer 1 any close refuses the peer until it finishes, as
		// configured, so only a peer with no closing connection is spared.
		return false
	}
	if s.locallyProtectedLocked(c, now, grace) {
		return false
	}
	// Check for work in flight before the last write: a handler that writes
	// and then returns between the two checks is seen by one of them, as is a
	// write in progress, which counts before it waits for the socket. A write
	// that starts after this check is ordered after the eviction: it fails
	// with net.ErrClosed, or sends its datagram if it takes the socket before
	// the asynchronous close does, and the close then waits for it.
	if !c.cc.Idle() || c.session.writesInProgress() {
		return false
	}
	return now.Sub(c.session.lastWriteTime()) >= minIdle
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

// decrementPeer decrements the count of peer, an endpoint or a host, and drops
// it at zero, so the map holds only peers that have such connections. Caller
// holds connsMutex.
func decrementPeer(counts map[string]int, peer string) {
	if counts[peer]--; counts[peer] <= 0 {
		delete(counts, peer)
	}
}

func (s *Server) onConnClose(key, midEndpoint string, tracked bool, cc *client.Conn) {
	s.connsMutex.Lock()
	var releaseErr error
	if tracked {
		releaseErr = s.messageIDs.release(midEndpoint, time.Now())
	}
	if cc == s.conns[key] {
		delete(s.conns, key)
	}
	s.removePeerConn(midEndpoint, cc)
	delete(s.wildcardLocalKeys, cc)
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
	// keeps its connection from being evicted for the idle time. Without it,
	// as for NewConn, the connection is only protected for a short grace
	// period (localUseGrace).
	received bool
}

// getConn gets or creates the connection of a peer that sent a datagram.
func (s *Server) getConn(l *coapNet.UDPConn, raddr, laddr *net.UDPAddr) (*client.Conn, bool, error) {
	return s.getConnOn(l, raddr, laddr, 0, connLookup{create: true, received: true}, true)
}

// getConnOn gets the connection of the peer at raddr, reached through laddr on the interface ifIndex
// (0 when unknown), or creates one if lookup allows it; if it does not, it returns no connection and
// no error for a peer without one.
func (s *Server) getConnOn(l *coapNet.UDPConn, raddr, laddr *net.UDPAddr, ifIndex int, lookup connLookup, firstTime bool) (*client.Conn, bool, error) {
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

	cc, created, err := s.getOrCreateConnOn(l, raddr, laddr, ifIndex, lookup)
	if err != nil || cc == nil {
		return nil, false, err
	}
	if err = s.onConnLookedUp(l, cc, created, lookup); err != nil {
		return nil, false, err
	}

	if cc.Context().Err() != nil {
		// connection is closed so we need to create new one
		if closeFn := getClose(cc); closeFn != nil {
			closeFn()
		}
		if firstTime {
			if isWildcardLocalAddr(laddr) || raddr.IP.IsLinkLocalUnicast() || (ifIndex == 0 && laddr.IP.IsLinkLocalUnicast()) {
				// More than one conn of the peer may fit such a lookup (see findOpenConn), and more of them
				// can have expired: close them all so that the retry doesn't pick another expired one.
				// Any other lookup finds only the conn that has the local address, which is closed above.
				s.closeInactivePeerConns(raddr)
			}
			return s.getConnOn(l, raddr, laddr, ifIndex, lookup, false)
		}
		return nil, false, errors.New("connection is closed")
	}
	return cc, created, nil
}

// onConnLookedUp initializes a created conn (see initConn) and refreshes the
// inactivity of a reused one. A lookup that returns the conn to the
// application (NewConn) waits until its OnNewConn has returned; the read loop
// does not wait, it holds the peer's datagrams instead (see holdForInit).
func (s *Server) onConnLookedUp(l *coapNet.UDPConn, cc *client.Conn, created bool, lookup connLookup) error {
	if created {
		s.initConn(l, cc)
		return nil
	}
	if !lookup.received {
		if err := s.waitForInit(cc); err != nil {
			return err
		}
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
	return nil
}

// defaultInitWaitWarning is how long NewConn waits for the OnNewConn of a
// connection that another goroutine is initializing before it reports the wait.
const defaultInitWaitWarning = 5 * time.Second

// connInit is the init state of a connection whose OnNewConn callback has not
// returned yet, or whose held datagrams are still being processed by
// drainHeld, the only goroutine that processes them.
type connInit struct {
	// done is closed once OnNewConn has returned, so NewConn may return the
	// connection; the init state stays until the held datagrams have been
	// processed or dropped, and the read loop holds new ones meanwhile.
	done chan struct{}
	// pending holds, in order of arrival, the datagrams received for the
	// connection meanwhile that drainHeld has not taken yet.
	pending []heldDatagram
	// held counts the datagrams held for the connection: those pending and
	// those that drainHeld has taken and not yet processed or dropped. It
	// is bounded by heldDatagramsLimit.
	held int
	// heldCON holds the message IDs, with the hashes, of the confirmable
	// datagrams among the held ones, so that a retransmission of one is not
	// held again.
	heldCON map[heldCONKey]struct{}
}

// heldCONKey identifies a held confirmable datagram: its message ID and the
// hash of the whole datagram (see Server.heldSeed). A retransmission has the
// same key; another datagram with the message ID, such as a malformed one that
// the connection rejects before it records the message ID, has another key.
type heldCONKey struct {
	mid uint16
	sum uint64
}

// heldDatagram is a datagram held until its connection is initialized.
type heldDatagram struct {
	cm  *coapNet.ControlMessage
	buf []byte
	// con tells whether the datagram is confirmable, with the key conKey.
	con    bool
	conKey heldCONKey
}

// releaseLocked frees the place of the held datagram d once it is processed
// or dropped. Caller holds connsMutex.
func (ci *connInit) releaseLocked(d heldDatagram) {
	ci.held--
	if d.con {
		delete(ci.heldCON, d.conKey)
	}
}

// holdLocked holds a copy of datagram, received with cm, as the read loop
// reuses its buffer for the next one; con tells whether it is confirmable,
// with the key conKey. Caller holds connsMutex.
func (ci *connInit) holdLocked(cm *coapNet.ControlMessage, datagram []byte, con bool, conKey heldCONKey) {
	var heldCM *coapNet.ControlMessage
	if cm != nil {
		c := *cm
		heldCM = &c
	}
	if con {
		if ci.heldCON == nil {
			ci.heldCON = make(map[heldCONKey]struct{})
		}
		ci.heldCON[conKey] = struct{}{}
	}
	ci.pending = append(ci.pending, heldDatagram{cm: heldCM, buf: slices.Clone(datagram), con: con, conKey: conKey})
	ci.held++
}

// dropPendingLocked drops the datagrams pending for the connection, such as
// when it is closed. Caller holds connsMutex.
func (ci *connInit) dropPendingLocked() {
	ci.held -= len(ci.pending)
	ci.pending = nil
	// A closed connection holds no datagram anymore (see holdForInit).
	clear(ci.heldCON)
}

// heldDatagramsLimit is how many datagrams are held for an initializing
// connection: as many as its received message queue takes, at least one, as
// the connection normalizes its queue size.
func (s *Server) heldDatagramsLimit() int {
	return max(1, s.receivedMessageQueueSize())
}

// initConn runs OnNewConn for cc, which this goroutine has just created, and
// only then lets the connection process messages and other lookups return it:
// no datagram of the peer is processed, and NewConn does not return the
// connection, before OnNewConn has returned. Datagrams that the read loop
// received meanwhile are processed once OnNewConn returns, in order, by a
// goroutine of their own (see finishInit), so NewConn returns without waiting
// for them; they are dropped if the connection was closed. If OnNewConn
// panics, which leaves the connection set up only partly, the connection is
// closed and its held datagrams are dropped before the panic goes on in this
// goroutine.
func (s *Server) initConn(l *coapNet.UDPConn, cc *client.Conn) {
	returned := false
	defer func() {
		if !returned {
			s.closeConnection(cc)
		}
		s.finishInit(l, cc)
	}()
	if s.cfg.OnNewConn != nil {
		s.cfg.OnNewConn(cc)
	}
	returned = true
}

// finishInit lets NewConn return cc, as OnNewConn has returned. If datagrams
// are held for cc, it starts a goroutine that processes them (see drainHeld)
// and returns at once; otherwise, also when cc is closed or the server has
// stopped, which drops them, it drops the init state of cc itself.
//
// The held datagrams are not processed in the goroutine that ran OnNewConn,
// which may be a NewConn call: processing one runs callbacks, such as a
// RequestMonitor or Errors, that may wait for what the caller of NewConn does
// once it returns, or may call NewConn for the peer.
//
// Only a connection that NewConn created can have held datagrams: the read
// loop runs OnNewConn of a connection a datagram created itself, so it holds
// nothing meanwhile.
func (s *Server) finishInit(l *coapNet.UDPConn, cc *client.Conn) {
	s.connsMutex.Lock()
	defer s.connsMutex.Unlock()
	init := s.initializing[cc]
	if init == nil {
		return
	}
	close(init.done)
	// The server context is checked under connsMutex, which detachSessions
	// holds while it cancels it: either the drain is added to s.drains before
	// Serve waits for it, or no drain starts.
	if cc.Context().Err() != nil || s.ctx.Err() != nil {
		init.dropPendingLocked()
	}
	if len(init.pending) == 0 {
		// The read loop holds a datagram for cc only under connsMutex while
		// the init state is there, so none can arrive after it is dropped.
		s.dropInitLocked(cc)
		return
	}
	s.drains.Add(1)
	go s.drainHeld(l, cc, init)
}

// dropInitLocked drops the init state of cc, so the read loop processes its
// datagrams again. Caller holds connsMutex.
func (s *Server) dropInitLocked(cc *client.Conn) {
	delete(s.initializing, cc)
	s.initializingCount.Add(-1)
}

// drainHeld processes the datagrams held for cc, in order, and then drops its
// init state. It is the only goroutine that processes datagrams of cc (see
// Conn.ProcessNonBlocking) until then: while the init state is there the read
// loop keeps holding new datagrams, which drainHeld processes after the
// earlier ones. Once cc is closed, or the server stops, which closes cc, it
// drops the rest and returns. Errors are handled as for a datagram that did
// not create the connection. Serve waits for it to return (see s.drains).
func (s *Server) drainHeld(l *coapNet.UDPConn, cc *client.Conn, init *connInit) {
	defer s.drains.Done()
	for {
		s.connsMutex.Lock()
		pending := init.pending
		init.pending = nil
		if len(pending) == 0 {
			s.dropInitLocked(cc)
			s.connsMutex.Unlock()
			return
		}
		s.connsMutex.Unlock()
		s.processHeld(l, cc, init, pending)
	}
}

// processHeld processes the datagrams that drainHeld took from the init state
// of cc, in order, and frees their places among the held datagrams one by one;
// once cc is closed, or the server stops, it drops the rest, as the read loop
// replaces a closed connection.
func (s *Server) processHeld(l *coapNet.UDPConn, cc *client.Conn, init *connInit, pending []heldDatagram) {
	for i, d := range pending {
		pending[i] = heldDatagram{}
		if cc.Context().Err() != nil || s.ctx.Err() != nil {
			s.connsMutex.Lock()
			init.held -= len(pending) - i
			init.dropPendingLocked()
			s.connsMutex.Unlock()
			return
		}
		if err := cc.ProcessNonBlocking(d.cm, d.buf); err != nil {
			s.handlePacketError(l, cc, false, d.cm, err)
		}
		s.connsMutex.Lock()
		init.releaseLocked(d)
		s.connsMutex.Unlock()
	}
}

// confirmableMID returns the message ID of datagram if it has a well-formed
// header of a confirmable CoAP message (RFC 7252 §3): version 1, a token
// length of at most 8 and the whole token present.
func confirmableMID(datagram []byte) (uint16, bool) {
	if len(datagram) < coapHeaderLen || datagram[0]>>coapVersionShift != coapVersion || headerType(datagram) != message.Confirmable {
		return 0, false
	}
	if tkl := int(datagram[0] & 0xf); tkl > message.MaxTokenSize || len(datagram) < coapHeaderLen+tkl {
		return 0, false
	}
	return binary.BigEndian.Uint16(datagram[2:4]), true
}

// holdForInit holds a datagram that the read loop received for cc while cc is
// initializing, and reports whether it took the datagram: it holds it, or drops
// it because cc is closed, because it is a retransmission of a held
// confirmable datagram (a duplicate from the same endpoint, RFC 7252 §4.5,
// which cc would drop as well), or because heldDatagramsLimit datagrams are
// held already. A retransmission is a datagram with the message ID and the
// keyed hash of a held one; the hash is computed before connsMutex is taken.
// The read loop does not wait for OnNewConn, which runs in another goroutine
// when NewConn created cc, so other peers are still served meanwhile.
//
// While no connection is initializing it returns false without taking
// connsMutex. That is exact: a connection is published in conns together with
// its init state, and initializingCount is incremented, in one critical
// section of connsMutex, and the read loop found cc under connsMutex after
// that, so it reads a count of at least one until the init state of cc, or of
// another connection, is dropped.
func (s *Server) holdForInit(cc *client.Conn, cm *coapNet.ControlMessage, datagram []byte) bool {
	if s.initializingCount.Load() == 0 {
		return false
	}
	var conKey heldCONKey
	mid, con := confirmableMID(datagram)
	if con {
		conKey = heldCONKey{mid: mid, sum: maphash.Bytes(s.heldSeed, datagram)}
	}
	s.connsMutex.Lock()
	init := s.initializing[cc]
	if init == nil {
		s.connsMutex.Unlock()
		return false
	}
	if cc.Context().Err() != nil {
		s.connsMutex.Unlock()
		return true
	}
	if con {
		if _, dup := init.heldCON[conKey]; dup {
			s.connsMutex.Unlock()
			return true
		}
	}
	full := init.held >= s.heldDatagramsLimit()
	if !full {
		init.holdLocked(cm, datagram, con, conKey)
	}
	s.connsMutex.Unlock()
	if full {
		s.reportQueueFull(cc.RemoteAddr(), client.ErrReceivedMessageQueueFull)
	}
	return true
}

// waitForInit waits until OnNewConn of cc, which another goroutine created,
// has returned (see initConn), or cc is closed, or the server is shutting
// down. A wait that lasts initWaitWarning is reported to Errors, once, as it
// may be a NewConn call that cannot return (see OnNewConnFunc); the call keeps
// waiting.
func (s *Server) waitForInit(cc *client.Conn) error {
	s.connsMutex.Lock()
	init := s.initializing[cc]
	s.connsMutex.Unlock()
	if init == nil {
		return nil
	}
	warn := time.NewTimer(s.initWaitWarning)
	defer warn.Stop()
	for {
		select {
		case <-init.done:
			return nil
		case <-cc.Context().Done():
			// The caller replaces a closed connection.
			return nil
		case <-s.ctx.Done():
			return errServerShuttingDown
		case <-warn.C:
			s.cfg.Errors(fmt.Errorf("%v: NewConn has waited %v for OnNewConn of the connection to return; "+
				"OnNewConn may be slow, but it should return promptly, and it must not call NewConn "+
				"for its own peer, nor at all when it runs in the read loop", cc.RemoteAddr(), s.initWaitWarning))
		}
	}
}

// closeInactivePeerConns closes the conns of the peer at raddr whose inactivity
// monitor has expired.
func (s *Server) closeInactivePeerConns(raddr *net.UDPAddr) {
	s.connsMutex.Lock()
	conns := slices.Clone(s.peerConns[getEndpointKey(raddr)])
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
// connection counts against MaxConnections: at the limit NewConn evicts an
// idle connection like a new peer does, or returns ErrMaxConnectionsReached.
// It counts against MaxConnectionsPerHost as well: NewConn returns
// ErrMaxConnectionsPerHostReached instead of creating a connection of a host
// at its limit.
// It is also refused while too many closed connections are still closing
// (see ClosingConnectionsLimitConfig): NewConn returns
// ErrClosingConnectionsLimit at the server-wide limit and
// ErrPeerClosingConnectionsLimit at the per-peer one.
//
// At the limit, a connection NewConn finds or creates is not evicted before
// NewConn returns, also while OnNewConn runs, and then only for
// TransmissionAcknowledgeTimeout (at most EvictIdleConnectionsAfter):
// start an exchange on it at once, which keeps it busy, and check Done or the
// error of a request, as the connection may still be evicted once idle again.
// A connection NewConn created keeps its place among the first candidates
// while it is protected, and an admission inspects at most eight, so a burst
// of NewConn calls at the limit can refuse new peers for that time.
//
// NewConn returns a connection only once its OnNewConn callback has returned:
// if another goroutine is creating the connection of the peer, NewConn waits
// for it, until that OnNewConn returns, the connection is closed or the
// server stops (see OnNewConnFunc, which says when that wait cannot end,
// such as a call for the peer from its own OnNewConn). NewConn does not wait
// for the datagrams of the peer held while OnNewConn ran: another goroutine
// processes them after NewConn may have returned, so processing one can
// still close the connection. NewConn returns an open connection: if the
// connection is closed before it would be returned, for example by its
// OnNewConn, NewConn creates a new one once, which runs OnNewConn again, and
// otherwise returns an error.
//
// Optional laddr may be used to pin a concrete local address when the
// listener is bound to a wildcard address. If laddr is omitted or nil,
// listener's local address is used. For wildcard listeners, incoming packets
// addressed to concrete local IPs are matched to this conn. When that
// address is a wildcard and the peer already has an open conn, e.g. one
// created by a datagram it sent to a concrete address, NewConn returns that
// conn instead of creating a second one.
//
// The Zone of a link-local addr, or else of a link-local laddr, names the
// interface, by its name or index, that the link is on. NewConn then uses only a
// conn of that interface, and returns an error if the host has no such interface.
// The Zone of any other unicast address is ignored. For an IPv4 addr the Zone is
// optional: without it, the first datagram from the address of the peer chooses
// the interface. Set it on a host with more than one link.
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
	addr, localAddr, ifIndex, err := resolveZones(addr, localAddr)
	if err != nil {
		return nil, err
	}
	// NewConn receives nothing from the peer, so it keeps an existing
	// connection from being evicted only for a short grace period, in which
	// the caller is expected to start an exchange on it.
	cc, _, err := s.getConnOn(l, addr, localAddr, ifIndex, connLookup{create: true}, true)
	if err != nil {
		return nil, err
	}
	s.unpinConn(cc)
	return cc, nil
}
