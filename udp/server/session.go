package server

import (
	"context"
	"errors"
	"fmt"
	"net"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"github.com/plgd-dev/go-coap/v3/internal/connctx"
	"github.com/plgd-dev/go-coap/v3/internal/onclose"
	"github.com/plgd-dev/go-coap/v3/internal/queuefull"
	"github.com/plgd-dev/go-coap/v3/internal/writecontext"
	"github.com/plgd-dev/go-coap/v3/message"
	"github.com/plgd-dev/go-coap/v3/message/pool"
	coapNet "github.com/plgd-dev/go-coap/v3/net"
	netClient "github.com/plgd-dev/go-coap/v3/net/client"
	"github.com/plgd-dev/go-coap/v3/udp/client"
	"github.com/plgd-dev/go-coap/v3/udp/coder"
)

type EventFunc = func()

type Session struct {
	onClose      onclose.Callbacks
	shutdownOnce sync.Once

	ctx *connctx.Context

	doneCtx    context.Context
	connection *coapNet.UDPConn
	doneCancel context.CancelFunc

	cancel context.CancelFunc
	raddr  *net.UDPAddr
	// localIP is the source address of the messages that don't carry one: the local address the conn
	// is keyed by, or the one a conn keyed by a wildcard local address adopted (see setLocalIP).
	localIP atomic.Pointer[net.IP]

	maxMessageSize uint32
	mtu            uint16

	// created is when the session was created, with its monotonic clock
	// reading; lastWrite is when a message was last written to the peer, as
	// nanoseconds since created plus one, zero if none was, so that a change
	// of the wall clock does not change it.
	created   time.Time
	lastWrite atomic.Int64
	// writing counts the writes in progress, unicast or multicast.
	writing atomic.Int32

	closeSocket  bool
	errors       client.ErrorFunc
	writeMu      sync.RWMutex
	writeTimeout time.Duration
	// unreachable rate-limits the reports of ICMP errors that Run reads.
	unreachable queuefull.Reporter
}

// NewSession creates a UDP session. Optional error handlers receive recoverable
// datagram errors; otherwise the default client error handler is used.
func NewSession(
	ctx, doneCtx context.Context,
	connection *coapNet.UDPConn,
	raddr *net.UDPAddr,
	maxMessageSize uint32,
	mtu uint16,
	closeSocket bool,
	errorHandlers ...client.ErrorFunc,
) *Session {
	return newSession(sessionConfig{
		ctx: ctx, doneCtx: doneCtx, connection: connection, raddr: raddr,
		maxMessageSize: maxMessageSize, mtu: mtu, closeSocket: closeSocket, errorHandlers: errorHandlers,
	})
}

type sessionConfig struct {
	ctx, doneCtx   context.Context
	connection     *coapNet.UDPConn
	raddr          *net.UDPAddr
	maxMessageSize uint32
	mtu            uint16
	closeSocket    bool
	writeTimeout   time.Duration
	errorHandlers  []client.ErrorFunc
}

func newSession(cfg sessionConfig) *Session {
	ctx, cancel := context.WithCancel(cfg.ctx)

	doneCtx, doneCancel := context.WithCancel(cfg.doneCtx)
	s := &Session{
		ctx:            connctx.New(ctx),
		unreachable:    queuefull.NewICMPErrorReporter(),
		cancel:         cancel,
		connection:     cfg.connection,
		raddr:          cfg.raddr,
		maxMessageSize: cfg.maxMessageSize,
		mtu:            cfg.mtu,
		closeSocket:    cfg.closeSocket,
		doneCtx:        doneCtx,
		doneCancel:     doneCancel,
		errors:         client.DefaultConfig.Errors,
		writeTimeout:   cfg.writeTimeout,
		created:        time.Now(),
	}
	if len(cfg.errorHandlers) > 0 {
		s.errors = func(err error) {
			for _, handler := range cfg.errorHandlers {
				if handler != nil {
					handler(err)
				}
			}
		}
	}
	return s
}

// SetContextValue stores the value associated with key to context of connection.
// Setting a key again replaces its value. Each call copies the stored values,
// so the number of distinct keys is meant to stay small.
func (s *Session) SetContextValue(key interface{}, val interface{}) {
	s.ctx.Set(key, val)
}

// Done signals that connection shutdown has started.
func (s *Session) Done() <-chan struct{} {
	return s.doneCtx.Done()
}

func (s *Session) AddOnClose(f EventFunc) {
	s.onClose.Add(f)
}

// shutdown runs once. Run and the server's close of the connection both call
// it; the later call waits until the first has finished, so neither returns
// while OnClose callbacks still run. Callers must not reach it from an OnClose
// callback or from stopReceivedMessages, which would deadlock.
func (s *Session) shutdown(stopReceivedMessages func()) {
	s.shutdownOnce.Do(func() {
		s.doneCancel()
		if stopReceivedMessages != nil {
			stopReceivedMessages()
		}
		s.onClose.Close()
	})
}

// Close cancels the session and blocks until in-flight writes have drained.
// It must not be called while holding the session write lock.
func (s *Session) Close() error {
	s.cancel()
	var err error
	if s.closeSocket {
		err = s.connection.Close()
	}
	// Drain in-flight writes before the server releases this peer's MID sequence.
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	return err
}

func (s *Session) Context() context.Context {
	return s.ctx.Context()
}

func (s *Session) WriteMessage(req *pool.Message) error {
	if err := s.Context().Err(); err != nil {
		return &netClient.RequestNotSentError{Err: errors.Join(err, net.ErrClosed)}
	}
	data, err := req.MarshalWithEncoder(coder.DefaultCoder)
	if err != nil {
		return &netClient.RequestNotSentError{Err: fmt.Errorf("cannot marshal: %w", err)}
	}
	ctx, cancel := writecontext.New(req.Context(), s.Context(), s.writeTimeout)
	defer cancel()
	// Counted before waiting for the shared socket, so a connection with a
	// write pending is not evicted.
	s.writing.Add(1)
	defer s.writing.Add(-1)
	s.writeMu.RLock()
	defer s.writeMu.RUnlock()
	if ctxErr := s.Context().Err(); ctxErr != nil {
		return &netClient.RequestNotSentError{Err: errors.Join(ctxErr, net.ErrClosed)}
	}
	err = s.connection.WriteWithOptions(data, coapNet.WithContext(ctx), coapNet.WithRemoteAddr(s.raddr), coapNet.WithControlMessage(s.withLocalIP(req.ControlMessage())))
	if err == nil {
		s.setLastWrite(time.Now())
	}
	return err
}

// setLastWrite records t as the time of the last write to the peer, unless a
// concurrent write has recorded a later one.
func (s *Session) setLastWrite(t time.Time) {
	v := int64(max(t.Sub(s.created), 0)) + 1
	for {
		old := s.lastWrite.Load()
		if old >= v || s.lastWrite.CompareAndSwap(old, v) {
			return
		}
	}
}

// writesInProgress reports whether a write, unicast or multicast, is in
// progress.
func (s *Session) writesInProgress() bool {
	return s.writing.Load() > 0
}

// withLocalIP returns the control message with the local address of the session as the source address
// when the control message doesn't carry one, e.g. for the response to a multicast request.
func (s *Session) withLocalIP(cm *coapNet.ControlMessage) *coapNet.ControlMessage {
	localIP := s.localSource()
	if len(localIP) == 0 || (cm != nil && len(cm.Src) > 0) {
		return cm
	}
	return &coapNet.ControlMessage{IfIndex: cm.GetIfIndex(), Src: localIP}
}

// localSource returns the source address of the messages that don't carry one, or nil when the
// system chooses it.
func (s *Session) localSource() net.IP {
	if ip := s.localIP.Load(); ip != nil {
		return *ip
	}
	return nil
}

// setLocalIP makes a copy of ip the source address of the messages that don't carry one.
func (s *Session) setLocalIP(ip net.IP) {
	localIP := slices.Clone(ip)
	s.localIP.Store(&localIP)
}

// lastWriteTime returns when a message was last written to the peer, or the
// zero time if none was.
func (s *Session) lastWriteTime() time.Time {
	n := s.lastWrite.Load()
	if n == 0 {
		return time.Time{}
	}
	// Add keeps the monotonic clock reading of created.
	return s.created.Add(time.Duration(n - 1))
}

// WriteMulticastMessage sends multicast to the remote multicast address.
// By default it is sent over all network interfaces and all compatible source IP addresses with hop limit 1.
// Via opts you can specify the network interface, source IP address, and hop limit.
func (s *Session) WriteMulticastMessage(req *pool.Message, address *net.UDPAddr, opts ...coapNet.MulticastOption) error {
	multicastOpts := coapNet.DefaultMulticastOptions()
	for _, opt := range opts {
		multicastOpts.Apply(opt)
	}
	type interfaceFailure struct {
		iface *net.Interface
		err   error
	}
	var failures []interfaceFailure
	if multicastOpts.InterfaceError != nil {
		opts = append(append([]coapNet.MulticastOption(nil), opts...), coapNet.WithMulticastInterfaceError(func(iface *net.Interface, err error) {
			failures = append(failures, interfaceFailure{iface: iface, err: err})
		}))
	}
	writeErr := func() error {
		if s.Context().Err() != nil {
			return net.ErrClosed
		}
		data, err := req.MarshalWithEncoder(coder.DefaultCoder)
		if err != nil {
			return fmt.Errorf("cannot marshal: %w", err)
		}
		ctx, cancel := writecontext.New(req.Context(), s.Context(), s.writeTimeout)
		defer cancel()
		// Counted like a unicast write, before waiting for the shared socket.
		s.writing.Add(1)
		defer s.writing.Add(-1)
		s.writeMu.RLock()
		defer s.writeMu.RUnlock()
		if s.Context().Err() != nil {
			return net.ErrClosed
		}
		return s.connection.WriteMulticast(ctx, address, data, opts...)
	}()
	for _, failure := range failures {
		multicastOpts.InterfaceError(failure.iface, failure.err)
	}
	return writeErr
}

// resetControlMessage returns the control message of an RST answering a
// datagram received with cm: it leaves through ifIndex, the interface the conn
// gives a reply to that datagram (client.Conn.ReplyInterface), and, for a
// datagram sent to a group, not from the group address. withLocalIP then sends
// it from the address of the conn, as its other messages.
func resetControlMessage(cm *coapNet.ControlMessage, ifIndex int) *coapNet.ControlMessage {
	if cm == nil {
		return nil
	}
	return &coapNet.ControlMessage{IfIndex: ifIndex, Src: cm.ReplySource()}
}

// MayBeGroupDestination reports whether a message received by the session
// with cm may have been sent to a group, as its listener sees it: by the
// destination in cm, or without one, by whether the listener is bound to a
// group address or has joined a multicast group.
func (s *Session) MayBeGroupDestination(cm *coapNet.ControlMessage) bool {
	return mayBeGroupDestination(s.connection, cm, listenerLocalAddr(s.connection))
}

// rejectMalformedConfirmable replies with RST to a malformed confirmable message
// whose header could be parsed (RFC 7252 section 4.2), unless it may have been
// sent to a group (section 8.1). Unknown versions are silently ignored (section 3).
func (s *Session) rejectMalformedConfirmable(cc *client.Conn, cm *coapNet.ControlMessage, malformedErr *client.MalformedMessageError) {
	if malformedErr.InvalidVersion {
		return
	}
	s.errors(fmt.Errorf("%v: dropping malformed packet: %w", s.raddr, malformedErr))
	if !malformedErr.HasHeader || malformedErr.Type != message.Confirmable {
		return
	}
	if mayBeGroupDestination(s.connection, cm, listenerLocalAddr(s.connection)) {
		// As on the server (see Server.maybeRejectMalformedConfirmable), a
		// datagram that may have been sent to a group gets no Reset: a
		// deliberate departure from section 4.2, see dropGroupConfirmable.
		return
	}
	rst, err := makeResetDatagram(malformedErr.MessageID)
	if err != nil {
		return
	}
	ctx, cancel := writecontext.New(context.Background(), s.Context(), s.writeTimeout)
	defer cancel()
	writeOpts := []coapNet.UDPWriteOption{coapNet.WithContext(ctx), coapNet.WithRemoteAddr(s.raddr)}
	if rstCM := s.withLocalIP(resetControlMessage(cm, cc.ReplyInterface(cm))); rstCM != nil {
		writeOpts = append(writeOpts, coapNet.WithControlMessage(rstCM))
	}
	if err := s.connection.WriteWithOptions(rst, writeOpts...); err != nil {
		s.errors(fmt.Errorf("%v: cannot send reset for malformed confirmable packet: %w", s.raddr, err))
	}
}

func (s *Session) Run(cc *client.Conn) (err error) {
	defer func() {
		s.unreachable.Flush(s.errors)
		err1 := s.Close()
		if err == nil {
			err = err1
		}
		s.shutdown(cc.StopReceivedMessageProcessing)
	}()
	// One extra byte so that a datagram larger than the MTU is detected
	// instead of being silently truncated and processed.
	m := make([]byte, int(s.mtu)+1)
	for {
		buf := m
		var cm *coapNet.ControlMessage
		n, err := s.connection.ReadWithOptions(buf, coapNet.WithContext(s.Context()), coapNet.WithGetControlMessage(&cm))
		if err != nil {
			if coapNet.IsMessageSizeError(err) {
				s.errors(fmt.Errorf("cannot read oversized datagram: %w", err))
				continue
			}
			if coapNet.IsPeerUnreachableError(err) {
				// An ICMP/ICMPv6 error for an earlier datagram, which is not
				// authenticated (RFC 8085 §5.2): like a lost datagram (RFC
				// 7252 §4.2), it leaves the session to retransmission and the
				// inactivity monitor. Its reports are rate-limited, as anyone
				// who can send ICMP errors for the path can make Run read them.
				s.unreachable.Report(s.errors, s.raddr, err)
				continue
			}
			return err
		}
		if n > int(s.mtu) {
			s.errors(fmt.Errorf("datagram exceeds MTU(%v)", s.mtu))
			continue
		}
		if int64(n) > int64(s.maxMessageSize) {
			s.errors(fmt.Errorf("max message size(%v) was exceeded %v", s.maxMessageSize, n))
			continue
		}
		if err := s.processDatagram(cc, cm, buf[:n]); err != nil {
			return err
		}
	}
}

// clientBroadcastAddrs caches the directed broadcast addresses of the local
// IPv4 networks for the sessions that read their own socket (Run), as
// Server.broadcastAddrs does for a server. It reads the interfaces on its
// first use and re-reads them when a lookup finds the cache older than
// broadcastAddrsRefreshInterval, so it follows address changes.
var clientBroadcastAddrs = newBroadcastAddrs()

// processDatagram processes a datagram that Run read with cm. A datagram sent
// to a broadcast address is marked as sent to a group, as the server marks it
// (see Server.resolvePacketLocalAddr), and a Confirmable message sent to a
// group is screened as on the server (see dropGroupConfirmable). It returns an
// error that ends Run; a malformed datagram, or a group request that OSCORE
// cannot protect (isUnprotectableGroupRequest), does not.
func (s *Session) processDatagram(cc *client.Conn, cm *coapNet.ControlMessage, datagram []byte) error {
	if cm != nil && clientBroadcastAddrs.isBroadcast(cm.Dst) {
		cm.Group = true
	}
	if dropGroupConfirmable(cm, datagram) {
		return nil
	}
	err := cc.Process(cm, datagram)
	if err == nil {
		return nil
	}
	if isUnprotectableGroupRequest(cm, err) {
		// Like a malformed datagram, a group request that OSCORE cannot
		// protect may come from anyone, so it is dropped, as the server
		// drops it, and does not tear down the session.
		s.errors(fmt.Errorf("%v: dropping group packet: %w", s.raddr, err))
		return nil
	}
	var malformedErr *client.MalformedMessageError
	if !errors.As(err, &malformedErr) {
		return err
	}
	// Malformed datagram must not tear down the session.
	s.rejectMalformedConfirmable(cc, cm, malformedErr)
	return nil
}

func (s *Session) MaxMessageSize() uint32 {
	return s.maxMessageSize
}

func (s *Session) RemoteAddr() net.Addr {
	return s.raddr
}

func (s *Session) LocalAddr() net.Addr {
	return s.connection.LocalAddr()
}

// NetConn returns the underlying connection that is wrapped by s. The Conn returned is shared by all invocations of NetConn, so do not modify it.
func (s *Session) NetConn() net.Conn {
	return s.connection.NetConn()
}
