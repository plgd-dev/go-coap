package client

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"slices"
	"time"

	"github.com/plgd-dev/go-coap/v3/internal/connctx"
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
	ctx                        *connctx.Context
	maxMessageSize             uint32
	onClose                    onclose.Callbacks
	connectionCacheSize        uint16
	disableTCPSignalMessageCSM bool
	closeSocket                bool
	// expectCSM is set until the first message of the peer, which must be a CSM,
	// is received. Only Run uses it.
	expectCSM    bool
	writeTimeout time.Duration
	// abortTimeout bounds each step of rejecting a malformed message; zero
	// means defaultAbortTimeout.
	abortTimeout time.Duration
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
	requirePeerCSM             bool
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
		ctx:                        connctx.New(ctx),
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
		expectCSM:                  cfg.requirePeerCSM,
	}

	if !cfg.disableTCPSignalMessageCSM {
		err := s.sendCSM()
		if err != nil {
			s.errSendCSM = fmt.Errorf("cannot send CSM: %w", err)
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
	return s.ctx.Context()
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

const (
	// defaultAbortTimeout bounds each step of rejecting a malformed message:
	// waiting for the code byte of an invalid header, writing the Abort, and
	// draining the connection after it. On TLS, shutting down writing sends a
	// close_notify alert, which crypto/tls bounds by a write deadline of its
	// own of 5 seconds, so a peer that does not read can delay the close by
	// that much more.
	defaultAbortTimeout = time.Second
	// abortDrainLimit bounds the bytes discarded after an Abort.
	abortDrainLimit = 1 << 20
)

// incompleteHeaderError reports an invalid header whose code byte has not been
// received yet; until it arrives, it is unknown whether it is an Abort.
type incompleteHeaderError struct {
	err error
}

func (e *incompleteHeaderError) Error() string {
	return e.err.Error()
}

func (e *incompleteHeaderError) Unwrap() error {
	return e.err
}

// malformedMessageError reports a received message that cannot be decoded.
// RFC 8323 section 5.6 requires such messages to be rejected with an Abort.
type malformedMessageError struct {
	err error
	// code of the malformed message.
	code codes.Code
	// diagnostic is sent as the payload of the Abort.
	diagnostic string
}

func (e *malformedMessageError) Error() string {
	return e.err.Error()
}

func (e *malformedMessageError) Unwrap() error {
	return e.err
}

// peekMessageCode returns the code of the message at the start of data when
// its byte has been received, even when the header is invalid, so that a
// malformed Abort is not answered with an Abort. The code byte follows the
// Len/TKL byte and the extended length, so it comes before any token.
func peekMessageCode(data []byte) (codes.Code, bool) {
	if len(data) == 0 {
		return 0, false
	}
	// The Len nibble selects 0, 1, 2 or 4 extended length bytes.
	extLen := [16]int{13: 1, 14: 2, 15: 4}[data[0]>>4]
	if len(data) <= 1+extLen {
		return 0, false
	}
	return codes.Code(data[1+extLen]), true
}

func (s *Session) decodeMessageFromBuffer(buffer *bytes.Buffer) (*pool.Message, int, bool, error) {
	var header coder.MessageHeader
	_, err := coder.DefaultCoder.DecodeHeader(buffer.Bytes(), &header)
	if errors.Is(err, message.ErrShortRead) {
		return nil, 0, false, nil
	}
	if err != nil {
		diagnostic := "message format error"
		if errors.Is(err, coder.ErrMessageTooLong) {
			diagnostic = "message too large"
		}
		err = fmt.Errorf("cannot decode header: %w", err)
		code, hasCode := peekMessageCode(buffer.Bytes())
		if !hasCode {
			// Run waits for the code byte, at most 5 more bytes, so that an
			// Abort split across reads is not answered with an Abort either.
			return nil, 0, false, &incompleteHeaderError{err: err}
		}
		return nil, 0, false, &malformedMessageError{
			err:        err,
			code:       code,
			diagnostic: diagnostic,
		}
	}
	if header.MessageLength > s.maxMessageSize {
		return nil, 0, false, &malformedMessageError{
			err:        fmt.Errorf("max message size(%v) was exceeded %v", s.maxMessageSize, header.MessageLength),
			code:       header.Code,
			diagnostic: "message too large",
		}
	}
	if math.CastTo[uint32](buffer.Len()) < header.MessageLength {
		return nil, 0, false, nil
	}

	req := s.messagePool.AcquireMessage(s.Context())
	read, err := req.UnmarshalWithDecoder(coder.DefaultCoder, buffer.Bytes()[:header.MessageLength])
	if err != nil {
		s.messagePool.ReleaseMessage(req)
		return nil, 0, false, &malformedMessageError{
			err:        fmt.Errorf("cannot unmarshal with header: %w", err),
			code:       header.Code,
			diagnostic: "message format error",
		}
	}

	seekBufferToNextMessage(buffer, read)
	req.SetSequence(s.Sequence())
	return req, read, true, nil
}

// abortTimeoutOrDefault returns the bound of each step of rejecting a
// malformed message.
func (s *Session) abortTimeoutOrDefault() time.Duration {
	if s.abortTimeout > 0 {
		return s.abortTimeout
	}
	return defaultAbortTimeout
}

// sendAbort writes an Abort (7.05) with a diagnostic payload on a best-effort
// basis, as the last frame of the connection: no write follows it. The write
// is bounded by the shorter of the write timeout and the abort timeout, so a
// peer that stops reading cannot stall the close. The bound is passed as the
// write timeout, which, unlike a request deadline, also ends a frame whose
// write has started, so neither a TLS write nor a partial TCP write runs on for
// the frame completion timeout. As for any write, it bounds waiting for the
// connection and writing the frame each, so the attempt takes at most twice
// the bound.
func (s *Session) sendAbort(diagnostic string) error {
	timeout := s.abortTimeoutOrDefault()
	if s.writeTimeout > 0 && s.writeTimeout < timeout {
		timeout = s.writeTimeout
	}
	req := s.messagePool.AcquireMessage(s.Context())
	defer s.messagePool.ReleaseMessage(req)
	req.SetCode(codes.Abort)
	if diagnostic != "" {
		req.SetBody(bytes.NewReader([]byte(diagnostic)))
	}
	return s.writeMessageWith(req, timeout, s.connection.WriteFinalWithContext)
}

// abortMalformedMessage rejects a malformed message with an Abort before the
// connection is closed (RFC 8323 section 5.6) and reports whether the Abort was
// sent. No Abort answers an Abort. A failure is reported only while the
// connection is still open and not reset by the peer.
func (s *Session) abortMalformedMessage(err error) bool {
	var malformed *malformedMessageError
	if !errors.As(err, &malformed) {
		return false
	}
	if malformed.code == codes.Abort {
		return false
	}
	if s.Context().Err() != nil {
		return false
	}
	abortErr := s.sendAbort(malformed.diagnostic)
	if abortErr == nil {
		return true
	}
	if s.Context().Err() == nil && !coapNet.IsConnectionBrokenError(abortErr) && !errors.Is(abortErr, coapNet.ErrConnectionIsClosed) {
		s.errors(fmt.Errorf("cannot send abort: %w", abortErr))
	}
	return false
}

// closeWriteAndDrain ends the CoAP transport after a sent Abort (RFC 8323
// section 5.6) by shutting down writing, when the connection supports it: a
// TCP connection sends FIN, and a TLS connection sends a close_notify alert and
// leaves the TCP connection open. Writing is shut down also on a socket that
// the session does not close, because the caller owns the socket, but the
// Abort ends the transport over it.
//
// On a socket that the session closes, it then discards what the peer still
// sends, bounded in time and bytes, until the peer closes. Closing a TCP
// connection with unread data resets it, and a reset can discard the Abort
// before the peer reads it. A socket that the session does not close is left
// to its owner without draining it.
func (s *Session) closeWriteAndDrain() {
	nc := s.connection.NetConn()
	closeWriter, ok := nc.(interface{ CloseWrite() error })
	if !ok || closeWriter.CloseWrite() != nil || !s.closeSocket {
		return
	}
	if nc.SetReadDeadline(time.Now().Add(s.abortTimeoutOrDefault())) != nil {
		return
	}
	_, _ = io.CopyN(io.Discard, nc, abortDrainLimit)
}

// handleBufferError handles an error of processBuffer and returns the error
// that ends Run, or nil to read on. An invalid header without its code byte is
// kept in pending, and the wait for that byte is bounded by the abort timeout,
// counted once from when the header is first found invalid, so neither a
// silent peer nor one sending byte by byte holds the connection longer. Any
// other malformed message is rejected with an Abort.
func (s *Session) handleBufferError(err error, pending *error) error {
	var incomplete *incompleteHeaderError
	if !errors.As(err, &incomplete) {
		if s.abortMalformedMessage(err) {
			s.closeWriteAndDrain()
		}
		return err
	}
	if *pending == nil {
		if errD := s.connection.NetConn().SetReadDeadline(time.Now().Add(s.abortTimeoutOrDefault())); errD != nil {
			return errors.Join(err, fmt.Errorf("cannot bound the wait for the message code: %w", errD))
		}
		*pending = err
	}
	return nil
}

// shouldDropRequest answers a request with an unrecognized critical option
// with 4.02 Bad Option. It covers every message handled as a request, see
// requiresOSCORERequestProcessing, so a message of a reserved class does not
// reach the handler with an option the request check would refuse.
func (s *Session) shouldDropRequest(cc *Conn, req *pool.Message, requestSize int) (bool, error) {
	if !requiresOSCORERequestProcessing(req.Code()) {
		return false, nil
	}
	unknownCriticalOpts := netClient.GetUnknownCriticalOptions(req.Options())
	if cc.oscoreProxy {
		// The handler processes the OSCORE option.
		unknownCriticalOpts = slices.DeleteFunc(unknownCriticalOpts, func(id message.OptionID) bool { return id == message.OSCORE })
	}
	if len(unknownCriticalOpts) == 0 {
		return false, nil
	}
	if err := s.respondUnknownCriticalOptions(cc, req, unknownCriticalOpts, requestSize); err != nil {
		return false, err
	}
	return true, nil
}

// requiresOSCORERequestProcessing reports whether a message with code goes
// through OSCORE request processing. It fails closed: everything that is not
// a response, an assigned signal or an Empty message, which is dropped, is
// processed as a request. A request with an unassigned method code
// (0.08-0.31), or a message of a reserved class (1.xx, 6.xx) or with an
// unassigned 7.xx code, which reaches the handler when the plaintext policy
// allows it, is thus subject to that policy.
func requiresOSCORERequestProcessing(code codes.Code) bool {
	return code != codes.Empty && !codes.IsResponseClassCode(code) && !isTCPSignalCode(code)
}

func (s *Session) handleReceivedRequest(cc *Conn, req *pool.Message, requestSize int) (bool, error) {
	if requiresOSCORERequestProcessing(req.Code()) {
		if err := cc.unprotectIncomingRequest(req); err != nil {
			if responseErr := cc.respondToOSCOREProcessingError(req, err); responseErr != nil {
				s.errors(responseErr)
			}
			s.errors(fmt.Errorf("cannot process incoming OSCORE request: %w", err))
			return true, nil
		}
	}
	// The monitor runs before the unrecognized critical option check, so its
	// drop or error verdict also applies to a request that would get a 4.02
	// Bad Option. A request that fails OSCORE processing above never reaches
	// it (see WithRequestMonitor).
	drop, err := s.requestMonitor(cc, req)
	if err != nil {
		return false, fmt.Errorf("request monitor: %w", err)
	}
	if drop {
		return true, nil
	}
	if req.Code() == codes.Empty {
		// The recipient ignores an Empty message (RFC 8323 §3.4), whatever it
		// carries. Once the monitor accepted it, it still shows that the
		// peer is alive.
		s.inactivityMonitor.Notify()
		return true, nil
	}

	drop, err = s.shouldDropRequest(cc, req, requestSize)
	if err != nil {
		return false, err
	}
	if drop {
		return true, nil
	}

	s.inactivityMonitor.Notify()
	cc.pushToReceivedMessageQueue(req)
	return false, nil
}

// checkFirstMessage returns an error if the peer must send a CSM first (RFC 8323
// section 5.3) and req is its first message and another one. The bytes of a
// client of another protocol, such as HTTP, may also form valid messages, and
// must not reach the handler.
func (s *Session) checkFirstMessage(req *pool.Message) error {
	if !s.expectCSM {
		return nil
	}
	s.expectCSM = false
	if req.Code() == codes.CSM {
		return nil
	}
	return &malformedMessageError{
		err:        fmt.Errorf("first message is %v, not a CSM", req.Code()),
		code:       req.Code(),
		diagnostic: "first message is not a CSM",
	}
}

func (s *Session) processBuffer(buffer *bytes.Buffer, cc *Conn) error {
	for buffer.Len() > 0 {
		req, requestSize, ready, err := s.decodeMessageFromBuffer(buffer)
		if err != nil {
			return err
		}
		if !ready {
			return nil
		}
		// Before the message is handled, which may take long.
		shrinkBufferIfNecessary(buffer, s.connectionCacheSize)

		if err = s.checkFirstMessage(req); err != nil {
			s.messagePool.ReleaseMessage(req)
			return err
		}
		drop, err := s.handleReceivedRequest(cc, req, requestSize)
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

// maxBadOptionDiagnosticSize returns the largest diagnostic payload that keeps
// a 4.02 Bad Option reply no larger than its requestSize-byte request.
func maxBadOptionDiagnosticSize(requestSize, tokenLen int) int {
	// Len/TKL byte + Code + Token, then Content-Format option and payload marker.
	const contentFormatAndMarkerLen = 2
	fixed := 2 + tokenLen + contentFormatAndMarkerLen
	for _, extLen := range []struct {
		size  int
		limit int
	}{
		{0, coder.MessageLength13Base},
		{1, coder.MessageLength14Base},
		{2, coder.MessageLength15Base},
	} {
		diagnosticSize := requestSize - fixed - extLen.size
		if diagnosticSize+contentFormatAndMarkerLen < extLen.limit {
			return diagnosticSize
		}
	}
	return requestSize - fixed - 4
}

func (s *Session) respondUnknownCriticalOptions(cc *Conn, req *pool.Message, unknownCriticalOpts []message.OptionID, requestSize int) error {
	resp := s.messagePool.AcquireMessage(req.Context())
	defer s.messagePool.ReleaseMessage(resp)

	resp.SetCode(codes.BadOption)
	resp.SetToken(req.Token())
	protected, err := cc.protectBadOptionResponse(req, resp)
	if err != nil {
		// The response to a protected request must not be sent unprotected, so
		// no reply is sent. Only a write failure closes the connection.
		s.errors(fmt.Errorf("cannot protect bad option response: %w", err))
		return nil
	}
	if !protected {
		// Keep the reply within the size of the triggering request so a request
		// full of unknown critical options cannot produce a larger reply.
		maxDiagnosticSize := maxBadOptionDiagnosticSize(requestSize, len(req.Token()))
		if diagnostic := netClient.FormatBoundedUnknownCriticalOptionsDiagnostic(unknownCriticalOpts, maxDiagnosticSize); len(diagnostic) > 0 {
			resp.SetContentFormat(message.TextPlain)
			resp.SetBody(bytes.NewReader(diagnostic))
		}
	}

	if err := s.WriteMessage(resp); err != nil {
		return fmt.Errorf("cannot write bad option response: %w", err)
	}
	return nil
}

// WriteMessage writes req. When the request context ends before any byte of
// the frame is written, the error is a RequestNotSentError and the connection
// stays open. When it ends after the frame has started, the frame is still
// completed, so the peer processes the request, and WriteMessage returns nil
// once the whole frame is written. A frame that cannot complete within the
// write timeout, or within the frame completion timeout (5 seconds) after the
// request context ended, closes the connection. On TLS, a started write cannot
// be interrupted without closing the connection, so a request whose context
// ends while its write is blocked by a peer that does not read returns only
// when one of those bounds ends the write.
func (s *Session) WriteMessage(req *pool.Message) error {
	return s.writeMessage(req, s.writeTimeout)
}

// writeMessage writes req bounded by writeTimeout, which, unlike the request
// context, also bounds a frame whose write has started.
func (s *Session) writeMessage(req *pool.Message, writeTimeout time.Duration) error {
	return s.writeMessageWith(req, writeTimeout, s.connection.WriteWithContext)
}

// writeMessageWith is writeMessage that writes the frame with write.
func (s *Session) writeMessageWith(req *pool.Message, writeTimeout time.Duration, write func(context.Context, []byte) error) error {
	data, err := req.MarshalWithEncoder(coder.DefaultCoder)
	if err != nil {
		return &netClient.RequestNotSentError{Err: fmt.Errorf("cannot marshal: %w", err)}
	}
	closeCtx := req.Context()
	if sessionCtx := s.ctx.Context(); sessionCtx != nil {
		closeCtx = sessionCtx
	}
	ctx, cancel := writecontext.New(req.Context(), closeCtx, writeTimeout)
	defer cancel()
	err = write(ctx, data)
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

// maxGrownBufferFactor is how many times larger than the connection cache size
// the buffer may stay while it holds the start of the next message. One read
// into a buffer that is not empty grows it about three times, so messages that
// follow one another do not reallocate it on every read.
const maxGrownBufferFactor = 4

// shrinkBufferIfNecessary replaces the storage of buffer, grown by a large
// message, once the unread rest fits into maxCap. A peer may always send the
// start of the next message too, so an empty buffer is not waited for.
func shrinkBufferIfNecessary(buffer *bytes.Buffer, maxCap uint16) {
	limit := int(maxCap)
	if buffer.Len() > limit {
		return
	}
	if buffer.Len() > 0 {
		limit *= maxGrownBufferFactor
	}
	if buffer.Cap() > limit {
		*buffer = *bytes.NewBuffer(append(make([]byte, 0, maxCap), buffer.Bytes()...))
	}
}

// Run reads and process requests from a connection, until the connection is not closed.
func (s *Session) Run(cc *Conn) (err error) {
	// pending is an invalid header still waiting for its code byte.
	var pending error
	defer func() {
		if pending != nil && !s.closeSocket {
			// The wait for the code byte set a read deadline; the socket is
			// left to its owner without it.
			_ = s.connection.NetConn().SetReadDeadline(time.Time{})
		}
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
			if err = s.handleBufferError(err, &pending); err != nil {
				return err
			}
		}
		readLen, err := s.connection.ReadWithContext(s.Context(), readBuf)
		if err != nil {
			if pending != nil {
				// The code byte did not arrive in time, or the peer closed
				// first; it is unknown whether the message was an Abort, so
				// none is sent.
				return pending
			}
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
