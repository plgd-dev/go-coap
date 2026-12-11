package client

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net"
	"time"

	"github.com/plgd-dev/go-coap/v3/internal/onclose"
	"github.com/plgd-dev/go-coap/v3/internal/writecontext"
	"github.com/plgd-dev/go-coap/v3/message"
	"github.com/plgd-dev/go-coap/v3/message/codes"
	"github.com/plgd-dev/go-coap/v3/message/pool"
	coapNet "github.com/plgd-dev/go-coap/v3/net"
	netClient "github.com/plgd-dev/go-coap/v3/net/client"
	"github.com/plgd-dev/go-coap/v3/net/monitor/inactivity"
	"github.com/plgd-dev/go-coap/v3/pkg/math"
	"github.com/plgd-dev/go-coap/v3/pkg/sync/atomic"
	"github.com/plgd-dev/go-coap/v3/tcp/coder"
)

type Session struct {
	// This field needs to be the first in the struct to ensure proper word alignment on 32-bit platforms.
	// See: https://golang.org/pkg/sync/atomic/#pkg-note-BUG
	sequence                   atomic.Uint64
	inactivityMonitor          InactivityMonitor
	requestMonitor             RequestMonitorFunc
	errSendCSM                 error
	cancel                     context.CancelFunc
	done                       chan struct{}
	errors                     ErrorFunc
	connection                 *coapNet.Conn
	messagePool                *pool.Pool
	ctx                        atomic.Pointer[context.Context]
	maxMessageSize             uint32
	onClose                    onclose.Callbacks
	connectionCacheSize        uint16
	disableTCPSignalMessageCSM bool
	closeSocket                bool
	writeTimeout               time.Duration
}

func NewSession(
	ctx context.Context,
	connection *coapNet.Conn,
	maxMessageSize uint32,
	errors ErrorFunc,
	disableTCPSignalMessageCSM, closeSocket bool,
	inactivityMonitor InactivityMonitor,
	requestMonitor RequestMonitorFunc,
	connectionCacheSize uint16,
	messagePool *pool.Pool,
) *Session {
	return newSession(sessionConfig{
		ctx: ctx, connection: connection, maxMessageSize: maxMessageSize, errors: errors,
		disableTCPSignalMessageCSM: disableTCPSignalMessageCSM, closeSocket: closeSocket,
		inactivityMonitor: inactivityMonitor, requestMonitor: requestMonitor,
		connectionCacheSize: connectionCacheSize, messagePool: messagePool,
	})
}

type sessionConfig struct {
	ctx                        context.Context
	connection                 *coapNet.Conn
	maxMessageSize             uint32
	errors                     ErrorFunc
	disableTCPSignalMessageCSM bool
	closeSocket                bool
	inactivityMonitor          InactivityMonitor
	requestMonitor             RequestMonitorFunc
	connectionCacheSize        uint16
	messagePool                *pool.Pool
	writeTimeout               time.Duration
}

func newSession(cfg sessionConfig) *Session {
	ctx, cancel := context.WithCancel(cfg.ctx)
	if cfg.errors == nil {
		cfg.errors = func(error) {
			// default no-op
		}
	}
	if cfg.inactivityMonitor == nil {
		cfg.inactivityMonitor = inactivity.NewNilMonitor[*Conn]()
	}
	if cfg.requestMonitor == nil {
		cfg.requestMonitor = func(*Conn, *pool.Message) (bool, error) {
			return false, nil
		}
	}

	s := &Session{
		cancel:                     cancel,
		connection:                 cfg.connection,
		maxMessageSize:             cfg.maxMessageSize,
		errors:                     cfg.errors,
		disableTCPSignalMessageCSM: cfg.disableTCPSignalMessageCSM,
		closeSocket:                cfg.closeSocket,
		inactivityMonitor:          cfg.inactivityMonitor,
		requestMonitor:             cfg.requestMonitor,
		done:                       make(chan struct{}),
		connectionCacheSize:        cfg.connectionCacheSize,
		messagePool:                cfg.messagePool,
		writeTimeout:               cfg.writeTimeout,
	}
	s.ctx.Store(&ctx)

	if !cfg.disableTCPSignalMessageCSM {
		err := s.sendCSM()
		if err != nil {
			s.errSendCSM = fmt.Errorf("cannot send CSM: %w", err)
		}
	}

	return s
}

// SetContextValue stores the value associated with key to context of connection.
func (s *Session) SetContextValue(key interface{}, val interface{}) {
	ctx := context.WithValue(s.Context(), key, val)
	s.ctx.Store(&ctx)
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

func (s *Session) Sequence() uint64 {
	return s.sequence.Add(1)
}

func (s *Session) Context() context.Context {
	return *s.ctx.Load()
}

func seekBufferToNextMessage(buffer *bytes.Buffer, msgSize int) *bytes.Buffer {
	if msgSize == buffer.Len() {
		// buffer is empty so reset it
		buffer.Reset()
		return buffer
	}
	// rewind to next message
	trimmed := 0
	for trimmed != msgSize {
		b := make([]byte, 4096)
		toRead := 4096
		if msgSize-trimmed < toRead {
			toRead = msgSize - trimmed
		}
		v, _ := buffer.Read(b[:toRead])
		trimmed += v
	}
	return buffer
}

// abortWriteTimeout bounds the best-effort write of an Abort sent before the
// connection is closed on a malformed message. A variable, so tests can shorten it.
var abortWriteTimeout = time.Second

// malformedMessageError reports a received message that cannot be decoded.
// RFC 8323 section 5.6 requires such messages to be rejected with an Abort.
type malformedMessageError struct {
	err error
	// code of the malformed message when its header was decoded.
	code    codes.Code
	hasCode bool
	// diagnostic is sent as the payload of the Abort.
	diagnostic string
}

func (e *malformedMessageError) Error() string {
	return e.err.Error()
}

func (e *malformedMessageError) Unwrap() error {
	return e.err
}

func (s *Session) decodeMessageFromBuffer(buffer *bytes.Buffer) (*pool.Message, bool, error) {
	var header coder.MessageHeader
	_, err := coder.DefaultCoder.DecodeHeader(buffer.Bytes(), &header)
	if errors.Is(err, message.ErrShortRead) {
		return nil, false, nil
	}
	if err != nil {
		diagnostic := "message format error"
		if errors.Is(err, coder.ErrMessageTooLong) {
			diagnostic = "message too large"
		}
		return nil, false, &malformedMessageError{
			err:        fmt.Errorf("cannot decode header: %w", err),
			diagnostic: diagnostic,
		}
	}
	if header.MessageLength > s.maxMessageSize {
		return nil, false, &malformedMessageError{
			err:        fmt.Errorf("max message size(%v) was exceeded %v", s.maxMessageSize, header.MessageLength),
			code:       header.Code,
			hasCode:    true,
			diagnostic: "message too large",
		}
	}
	if math.CastTo[uint32](buffer.Len()) < header.MessageLength {
		return nil, false, nil
	}

	req := s.messagePool.AcquireMessage(s.Context())
	read, err := req.UnmarshalWithDecoder(coder.DefaultCoder, buffer.Bytes()[:header.MessageLength])
	if err != nil {
		s.messagePool.ReleaseMessage(req)
		return nil, false, &malformedMessageError{
			err:        fmt.Errorf("cannot unmarshal with header: %w", err),
			code:       header.Code,
			hasCode:    true,
			diagnostic: "message format error",
		}
	}

	seekBufferToNextMessage(buffer, read)
	req.SetSequence(s.Sequence())
	return req, true, nil
}

// sendAbort writes an Abort (7.05) with a diagnostic payload on a best-effort
// basis. The write is bounded, so a peer that stops reading cannot stall the
// close, and it is skipped when the session is already closing.
func (s *Session) sendAbort(diagnostic string) error {
	timeout := abortWriteTimeout
	if s.writeTimeout > 0 && s.writeTimeout < timeout {
		timeout = s.writeTimeout
	}
	ctx, cancel := context.WithTimeout(s.Context(), timeout)
	defer cancel()
	req := s.messagePool.AcquireMessage(ctx)
	defer s.messagePool.ReleaseMessage(req)
	req.SetCode(codes.Abort)
	if diagnostic != "" {
		req.SetBody(bytes.NewReader([]byte(diagnostic)))
	}
	return s.WriteMessage(req)
}

// abortMalformedMessage rejects a malformed message with an Abort before the
// connection is closed (RFC 8323 section 5.6). No Abort answers an Abort.
func (s *Session) abortMalformedMessage(err error) {
	var malformed *malformedMessageError
	if !errors.As(err, &malformed) {
		return
	}
	if malformed.hasCode && malformed.code == codes.Abort {
		return
	}
	if s.Context().Err() != nil {
		return
	}
	if abortErr := s.sendAbort(malformed.diagnostic); abortErr != nil {
		s.errors(fmt.Errorf("cannot send abort: %w", abortErr))
	}
}

func (s *Session) shouldDropRequest(req *pool.Message) (bool, error) {
	if req.Code() < codes.GET || req.Code() >= 32 {
		return false, nil
	}
	unknownCriticalOpts := netClient.GetUnknownCriticalOptions(req.Options())
	if len(unknownCriticalOpts) == 0 {
		return false, nil
	}
	if err := s.respondUnknownCriticalOptions(req, unknownCriticalOpts); err != nil {
		return false, err
	}
	return true, nil
}

func (s *Session) handleReceivedRequest(cc *Conn, req *pool.Message) (bool, error) {
	if req.Code() >= codes.GET && req.Code() <= codes.IPATCH {
		if err := cc.unprotectIncomingRequest(req); err != nil {
			if responseErr := cc.respondToOSCOREProcessingError(req, err); responseErr != nil {
				s.errors(responseErr)
			}
			s.errors(fmt.Errorf("cannot process incoming OSCORE request: %w", err))
			return true, nil
		}
	}
	drop, err := s.shouldDropRequest(req)
	if err != nil {
		return false, err
	}
	if drop {
		return true, nil
	}

	drop, err = s.requestMonitor(cc, req)
	if err != nil {
		return false, fmt.Errorf("request monitor: %w", err)
	}
	if drop {
		return true, nil
	}

	s.inactivityMonitor.Notify()
	cc.pushToReceivedMessageQueue(req)
	return false, nil
}

func (s *Session) processBuffer(buffer *bytes.Buffer, cc *Conn) error {
	for buffer.Len() > 0 {
		req, ready, err := s.decodeMessageFromBuffer(buffer)
		if err != nil {
			s.abortMalformedMessage(err)
			return err
		}
		if !ready {
			return nil
		}

		drop, err := s.handleReceivedRequest(cc, req)
		if err != nil {
			s.messagePool.ReleaseMessage(req)
			return err
		}
		if drop {
			s.messagePool.ReleaseMessage(req)
		}
	}
	return nil
}

func (s *Session) respondUnknownCriticalOptions(req *pool.Message, unknownCriticalOpts []message.OptionID) error {
	resp := s.messagePool.AcquireMessage(req.Context())
	defer s.messagePool.ReleaseMessage(resp)

	resp.SetCode(codes.BadOption)
	resp.SetToken(req.Token())
	resp.SetContentFormat(message.TextPlain)
	resp.SetBody(bytes.NewReader([]byte(netClient.FormatUnknownCriticalOptionsDiagnostic(unknownCriticalOpts))))

	if err := s.WriteMessage(resp); err != nil {
		return fmt.Errorf("cannot write bad option response: %w", err)
	}
	return nil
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

func (s *Session) sendCSM() error {
	token, err := message.GetToken()
	if err != nil {
		return fmt.Errorf("cannot get token: %w", err)
	}
	req := s.messagePool.AcquireMessage(s.Context())
	defer s.messagePool.ReleaseMessage(req)
	req.SetCode(codes.CSM)
	req.SetToken(token)
	return s.WriteMessage(req)
}

func shrinkBufferIfNecessary(buffer *bytes.Buffer, maxCap uint16) *bytes.Buffer {
	if buffer.Len() == 0 && buffer.Cap() > int(maxCap) {
		buffer = bytes.NewBuffer(make([]byte, 0, maxCap))
	}
	return buffer
}

// Run reads and process requests from a connection, until the connection is not closed.
func (s *Session) Run(cc *Conn) (err error) {
	defer func() {
		err1 := s.Close()
		if err == nil {
			err = err1
		}
		s.shutdown(cc.receivedMessageReader.StopAndWait)
	}()
	if s.errSendCSM != nil {
		return s.errSendCSM
	}
	buffer := bytes.NewBuffer(make([]byte, 0, s.connectionCacheSize))
	readBuf := make([]byte, s.connectionCacheSize)
	for {
		err = s.processBuffer(buffer, cc)
		if err != nil {
			return err
		}
		buffer = shrinkBufferIfNecessary(buffer, s.connectionCacheSize)
		readLen, err := s.connection.ReadWithContext(s.Context(), readBuf)
		if err != nil {
			if coapNet.IsConnectionBrokenError(err) { // other side closed the connection, ignore the error and return
				return nil
			}
			return fmt.Errorf("cannot read from connection: %w", err)
		}
		if readLen > 0 {
			buffer.Write(readBuf[:readLen])
		}
	}
}

// CheckExpirations checks and remove expired items from caches.
func (s *Session) CheckExpirations(now time.Time, cc *Conn) {
	s.inactivityMonitor.CheckInactivity(now, cc)
}

func (s *Session) AcquireMessage(ctx context.Context) *pool.Message {
	return s.messagePool.AcquireMessage(ctx)
}

func (s *Session) ReleaseMessage(m *pool.Message) {
	s.messagePool.ReleaseMessage(m)
}

// ReleaseMessageIfNotHijacked releases only the captured message acquisition
// when the handler did not take ownership of it.
func (s *Session) ReleaseMessageIfNotHijacked(m *pool.Message, generation uint64) {
	s.messagePool.ReleaseMessageIfNotHijacked(m, generation)
}

// RemoteAddr gets remote address.
func (s *Session) RemoteAddr() net.Addr {
	return s.connection.RemoteAddr()
}

func (s *Session) LocalAddr() net.Addr {
	return s.connection.LocalAddr()
}

// NetConn returns the underlying connection that is wrapped by s. The Conn returned is shared by all invocations of NetConn, so do not modify it.
func (s *Session) NetConn() net.Conn {
	return s.connection.NetConn()
}
