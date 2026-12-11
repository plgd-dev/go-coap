package server

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"net"
	"sync/atomic"
	"time"

	"github.com/plgd-dev/go-coap/v3/internal/onclose"
	"github.com/plgd-dev/go-coap/v3/internal/writecontext"
	"github.com/plgd-dev/go-coap/v3/message"
	"github.com/plgd-dev/go-coap/v3/message/pool"
	coapNet "github.com/plgd-dev/go-coap/v3/net"
	netClient "github.com/plgd-dev/go-coap/v3/net/client"
	pkgMath "github.com/plgd-dev/go-coap/v3/pkg/math"
	"github.com/plgd-dev/go-coap/v3/udp/client"
	"github.com/plgd-dev/go-coap/v3/udp/coder"
)

type EventFunc = func()

type Session struct {
	onClose onclose.Callbacks

	ctx atomic.Pointer[context.Context]

	cancel     context.CancelFunc
	connection *coapNet.Conn

	done chan struct{}

	maxMessageSize uint32

	mtu uint16

	closeSocket  bool
	writeTimeout time.Duration

	// dropWhenQueueFull is set for server sessions: a datagram for a full
	// received message queue is dropped, so that the connection is read, and
	// DTLS records such as alerts are processed, while handlers are busy.
	dropWhenQueueFull bool
	// errors reports dropped datagrams, at most once a second (see
	// reportQueueFull). Only Run uses it and the fields below.
	errors            func(error)
	queueFullDrops    int
	queueFullReported time.Time
}

func NewSession(
	ctx context.Context,
	connection *coapNet.Conn,
	maxMessageSize uint32,
	mtu uint16,
	closeSocket bool,
) *Session {
	return newSession(ctx, connection, maxMessageSize, mtu, closeSocket, 0)
}

func newSession(
	ctx context.Context,
	connection *coapNet.Conn,
	maxMessageSize uint32,
	mtu uint16,
	closeSocket bool,
	writeTimeout time.Duration,
) *Session {
	ctx, cancel := context.WithCancel(ctx)
	s := &Session{
		cancel:         cancel,
		connection:     connection,
		maxMessageSize: maxMessageSize,
		closeSocket:    closeSocket,
		mtu:            mtu,
		done:           make(chan struct{}),
		writeTimeout:   writeTimeout,
		errors:         func(error) {},
	}
	s.ctx.Store(&ctx)
	return s
}

// Done signals that connection shutdown has started.
func (s *Session) Done() <-chan struct{} {
	return s.done
}

func (s *Session) AddOnClose(f EventFunc) {
	s.onClose.Add(f)
}

func (s *Session) shutdown(stopReceivedMessages func()) {
	close(s.done)
	if stopReceivedMessages != nil {
		stopReceivedMessages()
	}
	s.onClose.Close()
}

func (s *Session) Close() error {
	s.cancel()
	if s.closeSocket {
		return s.connection.Close()
	}
	return nil
}

func (s *Session) Context() context.Context {
	return *s.ctx.Load()
}

// SetContextValue stores the value associated with key to context of connection.
func (s *Session) SetContextValue(key interface{}, val interface{}) {
	ctx := context.WithValue(s.Context(), key, val)
	s.ctx.Store(&ctx)
}

func (s *Session) WriteMessage(req *pool.Message) error {
	data, err := req.MarshalWithEncoder(coder.DefaultCoder)
	if err != nil {
		return &netClient.RequestNotSentError{Err: fmt.Errorf("cannot marshal: %w", err)}
	}
	closeCtx := req.Context()
	if sessionCtx := s.ctx.Load(); sessionCtx != nil {
		closeCtx = *sessionCtx
	}
	ctx, cancel := writecontext.New(req.Context(), closeCtx, s.writeTimeout)
	defer cancel()
	err = s.connection.WriteWithContext(ctx, data)
	if err != nil {
		return fmt.Errorf("cannot write to connection: %w", err)
	}
	return err
}

// WriteMulticastMessage sends multicast to the remote multicast address.
// Currently it is not implemented - is just satisfy golang udp/client/Session interface.
func (s *Session) WriteMulticastMessage(*pool.Message, *net.UDPAddr, ...coapNet.MulticastOption) error {
	return errors.New("multicast messages not implemented for DTLS")
}

func (s *Session) MaxMessageSize() uint32 {
	return s.maxMessageSize
}

func (s *Session) RemoteAddr() net.Addr {
	return s.connection.RemoteAddr()
}

func (s *Session) LocalAddr() net.Addr {
	return s.connection.LocalAddr()
}

// rejectMalformedConfirmable replies with RST to a malformed confirmable message
// whose header could be parsed (RFC 7252 section 4.2). Unknown versions are silently ignored (section 3).
func (s *Session) rejectMalformedConfirmable(malformedErr *client.MalformedMessageError) {
	if malformedErr.InvalidVersion || !malformedErr.HasHeader || malformedErr.Type != message.Confirmable {
		return
	}
	mid, err := pkgMath.SafeCastTo[uint16](malformedErr.MessageID)
	if err != nil {
		return
	}
	// Ver=1, Type=RST(3), TKL=0, Code=0.00 Empty
	rst := []byte{0x70, 0x00, 0, 0}
	binary.BigEndian.PutUint16(rst[2:4], mid)
	ctx, cancel := writecontext.New(context.Background(), s.Context(), s.writeTimeout)
	defer cancel()
	_ = s.connection.WriteWithContext(ctx, rst)
}

// newServerSession creates the session of a connection accepted by a server: it
// drops a datagram for a full received message queue, as the UDP server does,
// and reports the drops to errorsFunc.
func newServerSession(
	ctx context.Context,
	connection *coapNet.Conn,
	maxMessageSize uint32,
	mtu uint16,
	writeTimeout time.Duration,
	errorsFunc func(error),
) *Session {
	s := newSession(ctx, connection, maxMessageSize, mtu, true, writeTimeout)
	s.dropWhenQueueFull = true
	if errorsFunc != nil {
		s.errors = errorsFunc
	}
	return s
}

// reportQueueFull reports datagrams dropped for a full received message queue
// at most once a second, with how many were dropped, so that a flood of
// dropped datagrams does not flood the error log.
func (s *Session) reportQueueFull(err error) {
	s.queueFullDrops++
	now := time.Now()
	if !s.queueFullReported.IsZero() && now.Sub(s.queueFullReported) < time.Second {
		return
	}
	s.errors(fmt.Errorf("%v: dropping incoming messages (%d dropped since the last report): %w", s.RemoteAddr(), s.queueFullDrops, err))
	s.queueFullDrops = 0
	s.queueFullReported = now
}

func (s *Session) process(cc *client.Conn, datagram []byte) error {
	if !s.dropWhenQueueFull {
		return cc.Process(nil, datagram)
	}
	err := cc.ProcessNonBlocking(nil, datagram)
	if errors.Is(err, client.ErrReceivedMessageQueueFull) {
		// Like a datagram lost in the network (RFC 7252 section 4.2 and 4.3):
		// the peer retransmits a confirmable message.
		s.reportQueueFull(err)
		return nil
	}
	return err
}

// Run reads and processes requests from a connection, until the connection is closed.
func (s *Session) Run(cc *client.Conn) (err error) {
	defer func() {
		err1 := s.Close()
		if err == nil {
			err = err1
		}
		s.shutdown(cc.StopReceivedMessageProcessing)
	}()
	m := make([]byte, s.mtu)
	for {
		readBuf := m
		readLen, err := s.connection.ReadWithContext(s.Context(), readBuf)
		if err != nil {
			return fmt.Errorf("cannot read from connection: %w", err)
		}
		readBuf = readBuf[:readLen]
		err = s.process(cc, readBuf)
		if err != nil {
			var malformedErr *client.MalformedMessageError
			if !errors.As(err, &malformedErr) {
				return err
			}
			// Malformed datagram must not tear down the DTLS session.
			s.rejectMalformedConfirmable(malformedErr)
		}
	}
}

// NetConn returns the underlying connection that is wrapped by s. The Conn returned is shared by all invocations of NetConn, so do not modify it.
func (s *Session) NetConn() net.Conn {
	return s.connection.NetConn()
}
