package server

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"net"
	"sync/atomic"
	"time"

	piondtls "github.com/pion/dtls/v3"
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
	errors       client.ErrorFunc
}

func NewSession(
	ctx context.Context,
	connection *coapNet.Conn,
	maxMessageSize uint32,
	mtu uint16,
	closeSocket bool,
	errorHandlers ...client.ErrorFunc,
) *Session {
	return newSession(ctx, connection, maxMessageSize, mtu, closeSocket, 0, errorHandlers...)
}

func newSession(
	ctx context.Context,
	connection *coapNet.Conn,
	maxMessageSize uint32,
	mtu uint16,
	closeSocket bool,
	writeTimeout time.Duration,
	errorHandlers ...client.ErrorFunc,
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
		errors:         client.DefaultConfig.Errors,
	}
	if len(errorHandlers) > 0 {
		s.errors = func(err error) {
			for _, handler := range errorHandlers {
				if handler != nil {
					handler(err)
				}
			}
		}
	}
	s.ctx.Store(&ctx)
	return s
}

// Done signalizes that connection is not more processed.
func (s *Session) Done() <-chan struct{} {
	return s.done
}

func (s *Session) AddOnClose(f EventFunc) {
	s.onClose.Add(f)
}

func (s *Session) shutdown() {
	defer close(s.done)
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

// Run reads and processes requests from a connection, until the connection is closed.
func (s *Session) Run(cc *client.Conn) (err error) {
	defer func() {
		err1 := s.Close()
		if err == nil {
			err = err1
		}
		s.shutdown()
	}()
	m := make([]byte, s.mtu)
	for {
		readBuf := m
		readLen, err := s.connection.ReadWithContext(s.Context(), readBuf)
		if err != nil {
			var temporaryErr *piondtls.TemporaryError
			if coapNet.IsMessageSizeError(err) || coapNet.IsPeerUnreachableError(err) || errors.As(err, &temporaryErr) {
				s.errors(fmt.Errorf("cannot read from connection: %w", err))
				continue
			}
			return fmt.Errorf("cannot read from connection: %w", err)
		}
		if int64(readLen) > int64(s.maxMessageSize) {
			s.errors(fmt.Errorf("max message size(%v) was exceeded %v", s.maxMessageSize, readLen))
			continue
		}
		readBuf = readBuf[:readLen]
		err = cc.Process(nil, readBuf)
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
