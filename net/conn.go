package net

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"net"
	"sync"
	"time"

	"github.com/pion/dtls/v3"
	piondtlsv4 "github.com/pion/dtls/v4"
	"github.com/plgd-dev/go-coap/v3/internal/handshake"
	"github.com/plgd-dev/go-coap/v3/internal/requestnotsent"
	"github.com/plgd-dev/go-coap/v3/internal/writecontext"
	"github.com/plgd-dev/go-coap/v3/pkg/sync/atomic"
)

// Conn is a network connection that provides Read/Write with context. Lazy TLS
// and DTLS handshakes run once, bounded by the handshake timeout (by default
// handshake.DefaultTimeout).
//
// Multiple goroutines may invoke methods on a Conn simultaneously.
type Conn struct {
	connection       net.Conn
	closed           atomic.Bool
	handshakeContext func(ctx context.Context) error
	handshakeTimeout atomic.Duration
	// handshakeOK lets reads and writes skip handshakeMu once the handshake
	// has succeeded.
	handshakeOK   atomic.Bool
	handshakeMu   sync.Mutex
	handshakeDone chan struct{}
	handshakeErr  error
	// handshakeFailure is the error of a failed handshake for the callers
	// that find the connection closed. It is set before the handshake closes
	// the connection, and stays nil when its owner closed the connection
	// before the handshake failed; Close sets closed under handshakeMu, so
	// the two are ordered. The other paths that set closed run only after a
	// successful handshake. Unlike handshakeErr, it leaves out the error of that
	// close, and it is always a handshake.Error, so a read loop never takes it
	// for an error it can read past.
	handshakeFailure error
	onError          func(error)
	writeGate        chan struct{}
	dtlsDatagram     bool
	// dtlsV4 marks a pion/dtls/v4 connection, whose handshake error is
	// wrapped in handshake.Error.
	dtlsV4     bool
	dtlsClient bool
	dtlsServer bool
	// tlsStream marks a TLS connection, also when wrapped, detected by the
	// ConnectionState method of tls.Conn. An interrupted TLS write leaves the
	// connection unusable.
	tlsStream bool
	// atomicStream marks a stream whose started write cannot be resumed after
	// an interruption, because the bytes it reports are not those on the
	// stream: a TLS record, or any stream on Windows; see
	// writecontext.AtomicStreams.
	atomicStream bool
	// writeShut is set by a final write before it releases writeGate, so no
	// write follows it.
	writeShut atomic.Bool
}

// NewConn creates a connection over net.Conn. Pion DTLS connections retain
// datagram write handling. Asynchronous close errors are not reported; use
// NewConnWithErrors to receive them.
func NewConn(c net.Conn) *Conn {
	return NewConnWithErrors(c, nil)
}

// NewConnWithErrors creates a connection and reports asynchronous close errors through
// onError. A nil callback disables error reporting.
func NewConnWithErrors(c net.Conn, onError func(error)) *Conn {
	if onError == nil {
		onError = func(error) {
			// A nil callback intentionally suppresses asynchronous close errors.
		}
	}
	connection := Conn{
		connection: c,
		onError:    onError,
		writeGate:  make(chan struct{}, 1),
	}
	connection.handshakeTimeout.Store(handshake.DefaultTimeout)
	connection.dtlsDatagram, connection.dtlsV4 = pionDTLSConn(c)
	_, connection.tlsStream = c.(interface {
		ConnectionState() tls.ConnectionState
	})
	connection.atomicStream = connection.tlsStream || writecontext.AtomicStreams()

	if v, ok := c.(interface {
		HandshakeContext(ctx context.Context) error
	}); ok {
		connection.handshakeContext = v.HandshakeContext
	}

	return &connection
}

// pionDTLSConn reports whether c is a pion/dtls connection of a supported
// major version, detected by its ConnectionState method, and whether it is
// one of pion/dtls/v4.
func pionDTLSConn(c net.Conn) (isDTLS, isV4 bool) {
	switch c.(type) {
	case interface {
		ConnectionState() (dtls.State, bool)
	}:
		return true, false
	case interface {
		ConnectionState() (piondtlsv4.State, bool)
	}:
		return true, true
	}
	return false, false
}

// NewDTLSClientConn creates a connection that keeps the DTLS client open when
// a write is canceled or times out. Later writes wait for the interrupted write.
func NewDTLSClientConn(c net.Conn, onError func(error)) *Conn {
	conn := NewConnWithErrors(c, onError)
	conn.dtlsClient = true
	return conn
}

// NewDTLSServerConn creates a connection that closes after a started DTLS write
// ends with the write timeout, the close of the session or a timeout of the
// transport. The end of the exchange of a write, by cancellation or by its own
// deadline, keeps it open.
func NewDTLSServerConn(c net.Conn, onError func(error)) *Conn {
	conn := NewConnWithErrors(c, onError)
	conn.dtlsServer = true
	return conn
}

// SetHandshakeTimeout bounds the lazy TLS/DTLS handshake of the connection;
// a nonpositive timeout disables the bound, so only Close ends a handshake
// with a silent peer. A handshake already started keeps its timeout.
func (c *Conn) SetHandshakeTimeout(timeout time.Duration) {
	c.handshakeTimeout.Store(timeout)
}

// LocalAddr returns the local network address. The Addr returned is shared by all invocations of LocalAddr, so do not modify it.
func (c *Conn) LocalAddr() net.Addr {
	return c.connection.LocalAddr()
}

// NetConn returns the underlying connection that is wrapped by c. The Conn returned is shared by all invocations of Connection, so do not modify it.
func (c *Conn) NetConn() net.Conn {
	return c.connection
}

// RemoteAddr returns the remote network address. The Addr returned is shared by all invocations of RemoteAddr, so do not modify it.
func (c *Conn) RemoteAddr() net.Addr {
	return c.connection.RemoteAddr()
}

// Close closes the connection.
func (c *Conn) Close() error {
	// closed is set under handshakeMu, so a failed handshake either finds the
	// connection closed by its owner or records its error before that close.
	c.handshakeMu.Lock()
	closing := c.closed.CompareAndSwap(false, true)
	c.handshakeMu.Unlock()
	if !closing {
		return nil
	}
	return c.connection.Close()
}

// handshake waits for the lazy TLS/DTLS handshake of the connection, which the
// first caller starts. The handshake belongs to the connection, not to that
// caller: it runs without the caller's cancellation, bounded by the handshake
// timeout and by Close, so a caller whose context ends only stops
// waiting and leaves the handshake to the others.
func (c *Conn) handshake(ctx context.Context) error {
	if c.handshakeContext == nil || c.handshakeOK.Load() {
		return nil
	}

	c.handshakeMu.Lock()
	done := c.handshakeDone
	if done == nil {
		done = make(chan struct{})
		c.handshakeDone = done
		go c.runHandshake(context.WithoutCancel(ctx), done)
	}
	c.handshakeMu.Unlock()

	select {
	case <-done:
		return c.handshakeErr
	default:
	}
	select {
	case <-done:
		return c.handshakeErr
	case <-ctx.Done():
		return writecontext.Error(ctx)
	}
}

// runHandshake performs the handshake and closes the connection when it fails.
// handshakeErr is set before done is closed.
func (c *Conn) runHandshake(ctx context.Context, done chan struct{}) {
	var handshakeCtx context.Context
	var cancel context.CancelFunc
	if timeout := c.handshakeTimeout.Load(); timeout > 0 {
		handshakeCtx, cancel = context.WithTimeout(ctx, timeout)
	} else {
		handshakeCtx, cancel = context.WithCancel(ctx)
	}
	err := c.handshakeContext(handshakeCtx)
	cancel()
	if err != nil {
		err = handshake.BoundMessage(err)
		if c.dtlsV4 {
			err = &handshake.Error{Err: err}
		}
		failure := err
		if _, ok := errors.AsType[*handshake.Error](err); !ok {
			failure = &handshake.Error{Err: err}
		}
		c.handshakeMu.Lock()
		if !c.closed.Load() {
			c.handshakeFailure = failure
		}
		c.handshakeMu.Unlock()
		// A failed TLS handshake may have closed the transport already; that
		// close error would hide the cause, so that callers dropping close
		// errors would drop the handshake failure too.
		if errC := c.Close(); errC != nil && !errors.Is(errC, net.ErrClosed) {
			err = errors.Join(err, errC)
		}
	}

	c.handshakeMu.Lock()
	c.handshakeErr = err
	c.handshakeOK.Store(err == nil)
	close(done)
	c.handshakeMu.Unlock()
}

// failedHandshake returns the error of the handshake that failed and closed the
// connection, or nil.
func (c *Conn) failedHandshake() error {
	c.handshakeMu.Lock()
	defer c.handshakeMu.Unlock()
	return c.handshakeFailure
}

// WriteWithContext writes data with context. Writes are synchronous:
// cancellation interrupts them through the connection write deadline where the
// transport honors one, and the call waits for the underlying write to finish.
//
// A stream write whose context ends before the write starts is reported as
// requestnotsent.Error and keeps the connection, so the caller can retry it.
// For a context from writecontext.New, so is a plain TCP write, except on
// Windows, that ends before any byte of data is on the stream. A stream write
// that fails after a partial frame closes the connection, because the stream is
// no longer in sync. For a context from writecontext.New, the end of the
// exchange does not cut a started frame short; it is completed within the
// bounds of writecontext.Frame, and the call returns nil when it completes, so
// the peer processes the message although the exchange ended. A TLS write, or
// any stream write on Windows, that has started is interrupted only by those
// bounds, and closes the connection when they end it, as does any other failure
// of such a started write. So when the exchange of such a started write ends
// and the peer does not read, the call returns only when the frame completion
// timeout (5 seconds by default) or the write timeout ends it.
//
// A started DTLS server write that the write timeout, the close of the session
// or a timeout of the transport ends also closes the connection. The end of its
// exchange only ends the write: a DTLS record is one datagram, so no later
// record depends on it. DTLS client connections created with NewDTLSClientConn
// remain open on cancellation or timeout.
//
// A failed TLS/DTLS handshake closes the connection. Every later write, also
// one that finds the connection closed while the handshake is still closing
// it, returns the handshake error as requestnotsent.Error, and every later
// read returns it, instead of ErrConnectionIsClosed.
func (c *Conn) WriteWithContext(ctx context.Context, data []byte) error {
	return c.writeWithContext(ctx, data, false)
}

// WriteFinalWithContext writes data like WriteWithContext and then shuts down
// writing: a later write is not sent and returns a requestnotsent.Error that
// wraps ErrWriteShutdown. Writing is shut down while the write gate is still
// held, so no other write can follow data. It is shut down also when data
// could not be written: when ctx ends while waiting for the gate, it is shut
// down without the gate, so a write holding the gate completes and none
// starts after it. The connection itself stays open, so it can still be read.
func (c *Conn) WriteFinalWithContext(ctx context.Context, data []byte) error {
	return c.writeWithContext(ctx, data, true)
}

func (c *Conn) writeWithContext(ctx context.Context, data []byte, final bool) error {
	if c.closed.Load() {
		if err := c.failedHandshake(); err != nil {
			// No data is written after a failed handshake.
			return &requestnotsent.Error{Err: err}
		}
		return ErrConnectionIsClosed
	}
	if c.writeShut.Load() {
		return &requestnotsent.Error{Err: ErrWriteShutdown}
	}
	if c.dtlsClient {
		if err := writecontext.Error(ctx); err != nil {
			if final {
				c.writeShut.Store(true)
			}
			return &requestnotsent.Error{Err: err}
		}
	}
	if err := c.handshake(ctx); err != nil {
		// No data is written before the handshake completes.
		if final {
			c.writeShut.Store(true)
		}
		return &requestnotsent.Error{Err: err}
	}
	select {
	case c.writeGate <- struct{}{}:
		defer func() {
			if final {
				c.writeShut.Store(true)
			}
			<-c.writeGate
		}()
	case <-ctx.Done():
		if final {
			c.writeShut.Store(true)
		}
		return &requestnotsent.Error{Err: writecontext.Error(ctx)}
	}
	return c.writeGated(ctx, data)
}

// writeGated writes data while holding the write gate.
func (c *Conn) writeGated(ctx context.Context, data []byte) error {
	if err := writecontext.Error(ctx); err != nil {
		return &requestnotsent.Error{Err: err}
	}
	if err := writecontext.CancelRequested(ctx); err != nil {
		// The exchange ended while the write waited for its turn.
		return &requestnotsent.Error{Err: err}
	}
	if c.closed.Load() {
		return ErrConnectionIsClosed
	}
	if c.writeShut.Load() {
		return &requestnotsent.Error{Err: ErrWriteShutdown}
	}
	if c.dtlsClient {
		return c.writeDatagramWithContext(ctx, data, shouldCloseDTLSClientWrite)
	}
	if c.dtlsServer {
		return c.writeDatagramWithContext(ctx, data, shouldCloseDTLSWrite)
	}
	if c.dtlsDatagram {
		return c.writeDatagramWithContext(ctx, data, shouldCloseDTLSWrite)
	}
	return c.writeStreamWithContext(ctx, data)
}

// writeStreamWithContext writes one frame to a stream within the bounds of
// writecontext.Frame. On plain TCP the end of the exchange interrupts the
// write: with no byte written it is reported as not sent; otherwise the rest of
// the frame is written within the frame bounds. On TLS, and on any stream on
// Windows, an interruption corrupts the connection, so a write runs within the
// frame bounds only, which end it the frame completion timeout after the
// exchange ended.
func (c *Conn) writeStreamWithContext(ctx context.Context, data []byte) error {
	exchange, frame, stopFrame, bounded := writecontext.Frame(ctx)
	defer stopFrame()
	writeCtx := exchange
	if bounded && c.atomicStream {
		if err := writecontext.Error(exchange); err != nil {
			return &requestnotsent.Error{Err: err}
		}
		writeCtx = frame
	}
	// The exchange is checked again right before the first byte; an atomic
	// write cannot be stopped from here, so an exchange that ends after that
	// check does not stop it.
	written, started, transportErr, err := c.writeStream(writeCtx, exchange, data)
	if err != nil && bounded && !c.atomicStream {
		written, err = c.completeFrame(frame, data, written, transportErr, err)
	}
	return c.streamWriteResult(exchange, writeCtx, bounded, written, started, err)
}

// streamWriteResult classifies a stream write that ended with err after
// writing written bytes within writeCtx, and closes the connection when the
// stream is no longer usable. A write that ended with no byte written is not
// sent only when it did not start, or when it ran within the bounds of
// writecontext.Frame; a started write on another context keeps its own error.
func (c *Conn) streamWriteResult(exchange, writeCtx context.Context, bounded bool, written int, started bool, err error) error {
	if err == nil {
		return nil
	}
	// A started atomic write may report 0 bytes even when part of it was
	// sent, and any failure leaves the connection unusable. The error of the
	// context that ended the write is already in err: withWriteContext joins
	// the one of writeCtx, and writeAll returns the one of exchange.
	if written == 0 && (!c.atomicStream || !started) {
		if writecontext.Error(writeCtx) != nil && (bounded || !started) {
			return &requestnotsent.Error{Err: err}
		}
		if !started && writecontext.Error(exchange) != nil {
			return &requestnotsent.Error{Err: err}
		}
	}
	if written > 0 || (c.atomicStream && started) {
		if closeErr := c.abortStream(); closeErr != nil {
			return errors.Join(err, fmt.Errorf("cannot close connection after partial write: %w", closeErr))
		}
	}
	return err
}

// completeFrame writes the rest of a frame whose first bytes are on the stream
// when only its exchange ended, so the frame bounds still allow writing. When
// the frame bounds have ended too, their error is returned, so a write timeout
// that passed meanwhile is not reported as the end of the exchange. Any other
// failure is returned as is.
func (c *Conn) completeFrame(frame context.Context, data []byte, written int, transportErr, err error) (int, error) {
	interrupted := isWriteTimeout(transportErr) || errors.Is(transportErr, context.Canceled)
	if written == 0 || !interrupted {
		return written, err
	}
	if frameErr := writecontext.Error(frame); frameErr != nil {
		return written, frameErr
	}
	n, _, _, err := c.writeStream(frame, frame, data[written:])
	return written + n, err
}

// writeStream writes data within ctx; start, when not nil, must not have ended
// before the first write.
func (c *Conn) writeStream(ctx, start context.Context, data []byte) (written int, started bool, transportErr, err error) {
	err = c.withWriteContext(ctx, func() error {
		written, started, transportErr = c.writeAll(ctx, start, data)
		return transportErr
	})
	return written, started, transportErr, err
}

func (c *Conn) abortStream() error {
	if !c.closed.CompareAndSwap(false, true) {
		return nil
	}
	// Closing a TLS connection first sends close_notify through the failed
	// write, with a deadline of its own, so the transport under it is closed
	// instead. A wrapper that does not expose the transport is closed in the
	// background, and its close error is reported through onError. Its write
	// deadline is moved to the past first, so a close_notify of a wrapper
	// that keeps that deadline fails at once; tls.Conn sets a deadline of
	// five seconds of its own. A Close that ignores both blocks only its own
	// goroutine.
	if c.tlsStream {
		if tlsConn, ok := c.connection.(interface{ NetConn() net.Conn }); ok {
			return tlsConn.NetConn().Close()
		}
		_ = c.connection.SetWriteDeadline(time.Now())
		go func() {
			if err := c.connection.Close(); err != nil {
				c.onError(fmt.Errorf("cannot close TLS connection after failed write: %w", err))
			}
		}()
		return nil
	}
	return c.connection.Close()
}

func shouldCloseDTLSWrite(err error, _ int, started bool) bool {
	return err != nil && started && (errors.Is(err, context.Canceled) || isWriteTimeout(err))
}

// interruptedByExchange reports whether only the end of the exchange of ctx
// interrupted a write that failed with err: the exchange was canceled or its
// deadline passed, and neither the write timeout nor the close of the session
// ended the write.
func interruptedByExchange(ctx context.Context, err error) bool {
	if !errors.Is(err, context.Canceled) && !isWriteTimeout(err) {
		return false
	}
	ctxErr := writecontext.Error(ctx)
	return ctxErr != nil && !errors.Is(ctxErr, ErrWriteTimeout) && !errors.Is(ctxErr, net.ErrClosed)
}

func shouldCloseDTLSClientWrite(err error, _ int, started bool) bool {
	// A transient local send error drops the record, which DTLS tolerates as a
	// lost record (RFC 6347 §4.1.2), so it does not end the association. Nor
	// does a peer-unreachable error that the retry did not clear: it reports
	// an ICMP/ICMPv6 error, which is not authenticated (RFC 8085 §5.2), or a
	// missing route, which closing the association would not bring back.
	// Either says nothing about the DTLS state, and the retransmission limits
	// of CoAP (RFC 7252 §4.2) decide whether the peer is gone. A message that
	// is too large was not sent and fails alone.
	if err == nil || !started || errors.Is(err, context.Canceled) || isWriteTimeout(err) || isMessageTooLargeError(err) ||
		IsTransientSendError(err) || IsPeerUnreachableError(err) {
		return false
	}
	var temporaryErr interface{ Temporary() bool }
	return !errors.As(err, &temporaryErr) || !temporaryErr.Temporary()
}

// writeDatagramWithContext writes synchronously: a UDP socket write does not
// block indefinitely, so the call is bounded. Cancellation interrupts the
// write through the connection write deadline where the transport honors one;
// a write that completes anyway returns its own result.
func (c *Conn) writeDatagramWithContext(ctx context.Context, data []byte, shouldClose func(err error, written int, started bool) bool) error {
	var written int
	var started bool
	var transportErr error
	var notSent bool
	err := c.withWriteContext(ctx, func() error {
		written, started, transportErr = c.writeAll(ctx, nil, data)
		if !isRetriableDatagramWriteError(transportErr) {
			return transportErr
		}
		// A datagram write that fails with a pending ICMP error (see
		// isRetriableDatagramWriteError) sends nothing,
		// even when the DTLS layer reports the payload length as written, and
		// consumes the error (Linux and the BSDs clear the pending socket
		// error), so the retry sends the record once. started is always set
		// here, as the transport write was called, so it does not tell
		// whether anything was sent: pion/dtls writes the payload as one
		// record in one datagram, and a datagram send that returns an error
		// sends nothing. The retry encrypts the payload again with a new
		// record sequence number, so the peer cannot take it for a replay
		// (RFC 6347 §4.1.2.6).
		if ctx.Err() != nil {
			notSent = true
			return transportErr
		}
		written, started, transportErr = c.writeAll(ctx, nil, data)
		return retriedDatagramWriteError(transportErr, len(data))
	})
	if notSent || (err != nil && !started && ctx.Err() != nil) {
		// Neither write function retires the connection for an error of a
		// write that sent nothing.
		return &requestnotsent.Error{Err: err}
	}
	// Retirement follows the underlying write result, not a context error
	// joined afterward by withWriteContext. A write that the end of its exchange
	// interrupted says nothing about the connection.
	if shouldClose(transportErr, written, started) && !interruptedByExchange(ctx, transportErr) {
		c.closeDTLSAsync()
	}
	return err
}

func (c *Conn) closeDTLSAsync() {
	if !c.closed.CompareAndSwap(false, true) {
		return
	}
	go func() {
		if err := c.connection.Close(); err != nil {
			c.onError(fmt.Errorf("cannot close DTLS connection after interrupted write: %w", err))
		}
	}()
}

func isWriteTimeout(err error) bool {
	var netErr net.Error
	return errors.Is(err, context.DeadlineExceeded) || (errors.As(err, &netErr) && netErr.Timeout())
}

func (c *Conn) writeAll(ctx, start context.Context, data []byte) (written int, started bool, err error) {
	for written < len(data) {
		if ctx.Err() != nil {
			// Error keeps the frame completion timeout and the write timeout
			// of a frame apart from the cancellation that carries them.
			return written, started, writecontext.Error(ctx)
		}
		// The end of start is read at once, also when its callbacks have
		// not run yet; a started write does not look at it.
		if !started && start != nil {
			if err := writecontext.Error(start); err != nil {
				return written, started, err
			}
		}
		if c.closed.Load() {
			return written, started, ErrConnectionIsClosed
		}
		started = true
		n, writeErr := c.connection.Write(data[written:])
		written += n
		if writeErr != nil {
			return written, started, writeErr
		}
		if n == 0 {
			return written, started, io.ErrNoProgress
		}
	}
	return written, started, nil
}

func (c *Conn) withWriteContext(ctx context.Context, write func() error) (err error) {
	if ctx.Done() == nil {
		return write()
	}
	deadline, _ := ctx.Deadline()
	if deadlineErr := c.connection.SetWriteDeadline(deadline); deadlineErr != nil {
		return errors.Join(writecontext.Error(ctx), fmt.Errorf("cannot set connection write deadline: %w", deadlineErr))
	}
	interrupted := make(chan error, 1)
	stop := context.AfterFunc(ctx, func() {
		interrupted <- c.connection.SetWriteDeadline(time.Now())
	})
	defer func() {
		if !stop() {
			if deadlineErr := <-interrupted; deadlineErr != nil && !c.closed.Load() {
				err = errors.Join(err, fmt.Errorf("cannot interrupt connection write: %w", deadlineErr))
			}
		}
		if !c.closed.Load() {
			if deadlineErr := c.connection.SetWriteDeadline(time.Time{}); deadlineErr != nil {
				err = errors.Join(err, fmt.Errorf("cannot clear connection write deadline: %w", deadlineErr))
			}
		}
	}()
	err = write()
	if err != nil {
		if ctxErr := writecontext.Error(ctx); ctxErr != nil {
			err = errors.Join(ctxErr, err)
		}
	}
	return err
}

// ReadFullWithContext reads stream with context until whole buffer is satisfied.
func (c *Conn) ReadFullWithContext(ctx context.Context, buffer []byte) error {
	offset := 0
	for offset < len(buffer) {
		n, err := c.ReadWithContext(ctx, buffer[offset:])
		if err != nil {
			return fmt.Errorf("cannot read full from connection: %w", err)
		}
		offset += n
	}
	return nil
}

// ReadWithContext reads stream with context. After a failed TLS/DTLS handshake
// closed the connection, every later read returns the handshake error instead
// of ErrConnectionIsClosed.
func (c *Conn) ReadWithContext(ctx context.Context, buffer []byte) (int, error) {
	select {
	case <-ctx.Done():
		return -1, ctx.Err()
	default:
	}
	if c.closed.Load() {
		if err := c.failedHandshake(); err != nil {
			return -1, err
		}
		return -1, ErrConnectionIsClosed
	}
	if err := c.handshake(ctx); err != nil {
		return -1, err
	}
	if !c.dtlsDatagram {
		return c.connection.Read(buffer)
	}
	var n int
	err := readDatagram(ctx, func() (err error) {
		n, err = c.connection.Read(buffer)
		return err
	})
	return n, err
}
