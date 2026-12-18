package server

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"net"
	"time"

	piondtls "github.com/pion/dtls/v3"
	piondtlsv4 "github.com/pion/dtls/v4"
	"github.com/plgd-dev/go-coap/v3/internal/connctx"
	"github.com/plgd-dev/go-coap/v3/internal/handshake"
	"github.com/plgd-dev/go-coap/v3/internal/onclose"
	"github.com/plgd-dev/go-coap/v3/internal/queuefull"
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

	ctx *connctx.Context

	cancel     context.CancelFunc
	connection *coapNet.Conn
	// dtlsV4 marks a session over a pion/dtls/v4 connection, whose read
	// errors are not wrapped in exported types (see isDroppedRecordError).
	dtlsV4 bool

	done chan struct{}

	maxMessageSize uint32

	mtu uint16

	closeSocket  bool
	writeTimeout time.Duration

	// dropWhenQueueFull is set for server sessions: a datagram for a full
	// received message queue is dropped, so that the connection is read, and
	// DTLS records such as alerts are processed, while handlers are busy.
	dropWhenQueueFull bool
	// errors reports dropped datagrams; only Run uses it and the reporters,
	// which rate-limit the reports of datagrams dropped for a full queue, over
	// the max message size and of DTLS records pion/dtls dropped.
	errors         func(error)
	queueFull      queuefull.Reporter
	oversized      queuefull.Reporter
	droppedRecords queuefull.Reporter
	// unreachable rate-limits the reports of peer-unreachable read errors.
	unreachable queuefull.Reporter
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
	dtlsV4 := false
	if connection != nil {
		_, dtlsV4 = connection.NetConn().(interface {
			ConnectionState() (piondtlsv4.State, bool)
		})
	}
	s := &Session{
		ctx:            connctx.New(ctx),
		cancel:         cancel,
		connection:     connection,
		dtlsV4:         dtlsV4,
		maxMessageSize: maxMessageSize,
		closeSocket:    closeSocket,
		mtu:            mtu,
		done:           make(chan struct{}),
		writeTimeout:   writeTimeout,
		unreachable:    queuefull.NewICMPErrorReporter(),
		errors: func(error) {
			// Reporting is optional: drop errors until SetErrors installs a handler.
		},
	}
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
	return s.ctx.Context()
}

// SetContextValue stores the value associated with key to context of connection.
// Setting a key again replaces its value. Each call copies the stored values,
// so the number of distinct keys is meant to stay small.
func (s *Session) SetContextValue(key interface{}, val interface{}) {
	s.ctx.Set(key, val)
}

func (s *Session) WriteMessage(req *pool.Message) error {
	data, err := req.MarshalWithEncoder(coder.DefaultCoder)
	if err != nil {
		return &netClient.RequestNotSentError{Err: fmt.Errorf("cannot marshal: %w", err)}
	}
	closeCtx := req.Context()
	if sessionCtx := s.ctx.Context(); sessionCtx != nil {
		closeCtx = sessionCtx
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

// SetErrors sets the function that reports datagrams the session drops, for
// example those over the max message size. It must be called before Run.
func (s *Session) SetErrors(errorsFunc func(error)) {
	if errorsFunc == nil {
		errorsFunc = func(error) {
			// No handler: dropped datagrams are not reported.
		}
	}
	s.errors = errorsFunc
}

// newServerSession creates the session of a connection accepted by a server: it
// drops a datagram for a full received message queue, as the UDP server does,
// and reports the drops to errorsFunc, as it reports datagrams over the max
// message size.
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
	s.SetErrors(errorsFunc)
	return s
}

func (s *Session) process(cc *client.Conn, datagram []byte) error {
	if !s.dropWhenQueueFull {
		return cc.Process(nil, datagram)
	}
	err := cc.ProcessNonBlocking(nil, datagram)
	if errors.Is(err, client.ErrReceivedMessageQueueFull) {
		// Like a datagram lost in the network (RFC 7252 section 4.2 and 4.3):
		// the peer retransmits a confirmable message.
		s.queueFull.Report(s.errors, s.RemoteAddr(), err)
		return nil
	}
	return err
}

// oversizedMessageError describes a datagram over the max message size, with
// the type and message ID from its header, if it has one, so that a confirmable
// message can be rejected with a Reset: dropped silently, it would be
// retransmitted in vain (RFC 7252 section 4.2).
func oversizedMessageError(datagram []byte, maxMessageSize uint32) *client.MalformedMessageError {
	malformedErr := &client.MalformedMessageError{
		Err: fmt.Errorf("max message size(%v) was exceeded %v", maxMessageSize, len(datagram)),
	}
	if len(datagram) >= 1 && datagram[0]>>6 != 1 {
		malformedErr.InvalidVersion = true
		return malformedErr
	}
	if len(datagram) >= 4 {
		malformedErr.HasHeader = true
		malformedErr.Type = message.Type((datagram[0] >> 4) & 0x3)
		malformedErr.MessageID = int32(binary.BigEndian.Uint16(datagram[2:4]))
	}
	return malformedErr
}

// recordTooLargeMessage is the message of the error that pion/dtls returns
// from Read, once the handshake has completed, for a record larger than the
// read buffer: it has consumed the record and sent nothing to the peer, so the
// connection stays usable. The error is not exported, so it is matched by
// message; should a pion/dtls update change it, such a record ends the session,
// as it did before. pion/dtls v3 wraps it in a TemporaryError; pion/dtls/v4
// returns it as is.
//
// The pion/dtls/v4 match is broader than the pion/dtls v3 one: v4 uses the
// same unexported sentinel for every short buffer, also when it parses or
// unprotects a received record (for example the DTLS 1.3 sequence number mask
// of a truncated record) and reports that from Read. Each such error is
// reported for one record taken from the receive queue, which pion/dtls
// dropped, so skipping it reads the next record; once the connection is
// closed, Read returns io.EOF, so the session cannot loop on it.
//
// The other record-level temporary errors of pion/dtls v3 (application data of
// epoch 0, an unhandled or invalid content type) come with a fatal alert that
// pion/dtls sends to the peer, which then closes the connection (RFC 5246
// section 7.2.2, RFC 6347), so they end the session.
const recordTooLargeMessage = "buffer is too small"

// isDroppedRecordError reports whether a read failed for a DTLS record larger
// than the read buffer, which pion/dtls dropped. Other temporary errors, such
// as those of the handshake (run by the first read), end the session; an ICMP
// error for an earlier datagram, reported as a refused connection, is handled
// by isRecoverableNetworkError. dtlsV4 selects the rules of pion/dtls/v4.
func isDroppedRecordError(err error, dtlsV4 bool) bool {
	if err == nil {
		return false
	}
	// coapNet.Conn wraps the handshake error of a pion/dtls/v4 connection in a
	// handshake.Error, and pion/dtls v3 wraps every handshake error in a
	// HandshakeError, so a message it might reuse on the handshake path is not
	// taken for a dropped record.
	var hsErr *handshake.Error
	if errors.As(err, &hsErr) {
		return false
	}
	var handshakeErr *piondtls.HandshakeError
	if errors.As(err, &handshakeErr) {
		return false
	}
	var opErr *net.OpError
	if dtlsV4 {
		// pion/dtls/v4 returns its unexported sentinel error as is.
		if errors.As(err, &opErr) {
			return false
		}
		cause := err
		for next := errors.Unwrap(cause); next != nil; next = errors.Unwrap(cause) {
			cause = next
		}
		return cause != nil && cause.Error() == recordTooLargeMessage
	}
	var temporaryErr *piondtls.TemporaryError
	if !errors.As(err, &temporaryErr) || temporaryErr.Err == nil {
		return false
	}
	if errors.As(temporaryErr.Err, &opErr) {
		return false
	}
	return temporaryErr.Err.Error() == recordTooLargeMessage
}

// isRecoverableNetworkError reports whether a read, after the handshake, failed
// because the system reported an ICMP/ICMPv6 error for an earlier datagram
// (see coapNet.IsPeerUnreachableError) or a message size error. On a connected
// socket, Linux reports an ICMP "fragmentation needed" or "packet too big"
// for an earlier datagram as EMSGSIZE, like the other ICMP errors; on Windows,
// a datagram larger than the read buffer fails the read with WSAEMSGSIZE and
// is dropped. The UDP session keeps going after a message size error too.
//
// Such an error says nothing about the datagrams that follow, and ICMP is not
// authenticated (RFC 8085 §5.2; RFC 1122 §4.1.3.3 has UDP pass it to the
// application, which decides). Like a lost datagram (RFC 7252 §4.2), it keeps
// the session: CoAP retransmission or the inactivity monitor ends the
// exchange or the session.
//
// After the handshake, pion/dtls reports such an error of its socket read to
// Read and keeps its read loop running (pion/dtls v3 reports an ICMP port
// unreachable as a TemporaryError, others as a FatalError). Its own alert
// writes cannot put a network error there: each fatal alert it sends comes
// with the error that caused it, which it returns instead of an error of the
// alert write.
//
// A handshake error is not recoverable: pion/dtls returns it for every later
// read, and coapNet.Conn closes the connection after a failed handshake.
func isRecoverableNetworkError(err error) bool {
	var hsErr *handshake.Error
	if errors.As(err, &hsErr) {
		return false
	}
	var handshakeErr *piondtls.HandshakeError
	if errors.As(err, &handshakeErr) {
		return false
	}
	return coapNet.IsMessageSizeError(err) || coapNet.IsPeerUnreachableError(err)
}

// Run reads and processes requests from a connection, until the connection is closed.
//
// A datagram is read into a buffer of MTU bytes. A DTLS record larger than
// that, which pion/dtls drops (see isDroppedRecordError), is dropped and
// reported without a Reset, as nothing of it can be read. A
// datagram that fits the buffer but exceeds the max message size is dropped
// and reported, and rejected with a Reset if it is confirmable. Neither ends
// the session, and their reports are rate-limited like those of a full queue.
// An ICMP/ICMPv6 error for an earlier datagram after the handshake is reported
// and does not end the session either (see isRecoverableNetworkError).
// A failed handshake, another network error, a record that pion/dtls answers
// with a fatal alert, or a DTLS alert received ends the session.
func (s *Session) Run(cc *client.Conn) (err error) {
	defer func() {
		s.queueFull.Flush(s.errors)
		s.oversized.Flush(s.errors)
		s.droppedRecords.Flush(s.errors)
		s.unreachable.Flush(s.errors)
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
			if s.Context().Err() == nil && isDroppedRecordError(err, s.dtlsV4) {
				s.droppedRecords.Report(s.errors, s.RemoteAddr(), fmt.Errorf("DTLS record larger than the read buffer MTU(%v): %w", s.mtu, err))
				continue
			}
			if s.Context().Err() == nil && isRecoverableNetworkError(err) {
				s.unreachable.Report(s.errors, s.RemoteAddr(), err)
				continue
			}
			return fmt.Errorf("cannot read from connection: %w", err)
		}
		readBuf = readBuf[:readLen]
		if pkgMath.CastTo[uint32](readLen) > s.maxMessageSize {
			// Like the UDP session and server, drop it: a single datagram must
			// not tear down the DTLS session.
			oversizedErr := oversizedMessageError(readBuf, s.maxMessageSize)
			s.oversized.Report(s.errors, s.RemoteAddr(), oversizedErr)
			s.rejectMalformedConfirmable(oversizedErr)
			continue
		}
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
