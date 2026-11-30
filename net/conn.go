package net

import (
	"bytes"
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"net"
	stdatomic "sync/atomic"
	"time"

	"github.com/pion/dtls/v3"
	"github.com/plgd-dev/go-coap/v3/internal/requestnotsent"
	"github.com/plgd-dev/go-coap/v3/internal/writecontext"
	"github.com/plgd-dev/go-coap/v3/pkg/sync/atomic"
)

// Conn is a generic stream-oriented network connection that provides Read/Write with context.
//
// Multiple goroutines may invoke methods on a Conn simultaneously.
type Conn struct {
	connection       net.Conn
	closed           atomic.Bool
	handshakeContext func(ctx context.Context) error
	onError          func(error)
	writeGate        chan struct{}
}

// NewConn creates connection over net.Conn.
func NewConn(c net.Conn) *Conn {
	return NewConnWithErrors(c, func(error) {})
}

// NewConnWithErrors creates a connection and reports asynchronous close errors through
// onError. A nil callback disables error reporting.
func NewConnWithErrors(c net.Conn, onError func(error)) *Conn {
	if onError == nil {
		onError = func(error) {}
	}
	connection := Conn{
		connection: c,
		onError:    onError,
		writeGate:  make(chan struct{}, 1),
	}

	if v, ok := c.(interface {
		HandshakeContext(ctx context.Context) error
	}); ok {
		connection.handshakeContext = v.HandshakeContext
	}

	return &connection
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
	if !c.closed.CompareAndSwap(false, true) {
		return nil
	}
	return c.connection.Close()
}

func (c *Conn) handshake(ctx context.Context) error {
	if c.handshakeContext != nil {
		err := c.handshakeContext(ctx)
		if err == nil {
			return nil
		}
		errC := c.Close()
		if errC == nil {
			return err
		}
		return fmt.Errorf("%v", []error{err, errC})
	}
	return nil
}

// WriteWithContext writes data with context. A failure after any bytes have
// been written closes the connection to prevent reuse of an incomplete frame.
// A DTLS write failure after starting also closes the connection.
func (c *Conn) WriteWithContext(ctx context.Context, data []byte) error {
	if c.closed.Load() {
		return ErrConnectionIsClosed
	}
	if err := c.handshake(ctx); err != nil {
		return err
	}
	select {
	case c.writeGate <- struct{}{}:
		defer func() { <-c.writeGate }()
	case <-ctx.Done():
		return &requestnotsent.Error{Err: writecontext.Error(ctx)}
	}
	if err := writecontext.Error(ctx); err != nil {
		return &requestnotsent.Error{Err: err}
	}
	if c.closed.Load() {
		return ErrConnectionIsClosed
	}
	if _, ok := c.connection.(interface{ ConnectionState() (dtls.State, bool) }); ok {
		return c.writeDTLSWithContext(ctx, data)
	}
	return c.writeStreamWithContext(ctx, data)
}

func (c *Conn) writeStreamWithContext(ctx context.Context, data []byte) error {
	written := 0
	started := false
	err := c.withWriteContext(ctx, func() error {
		var writeErr error
		written, started, writeErr = c.writeAll(ctx, data)
		return writeErr
	})
	if err != nil && !started && ctx.Err() != nil {
		return &requestnotsent.Error{Err: err}
	}
	if err != nil && (written > 0 || c.tlsWriteTimedOut(err, started)) {
		if closeErr := c.abortStream(); closeErr != nil {
			return errors.Join(err, fmt.Errorf("cannot close connection after partial write: %w", closeErr))
		}
	}
	return err
}

func (c *Conn) abortStream() error {
	if !c.closed.CompareAndSwap(false, true) {
		return nil
	}
	if tlsConn, ok := c.connection.(*tls.Conn); ok {
		return tlsConn.NetConn().Close()
	}
	return c.connection.Close()
}

type dtlsWriteResult struct {
	written int
	started bool
	err     error
}

func waitDTLSWriteResult(ctx context.Context, result <-chan dtlsWriteResult) (dtlsWriteResult, bool) {
	select {
	case r := <-result:
		return r, true
	case <-ctx.Done():
		select {
		case r := <-result:
			return r, true
		default:
			return dtlsWriteResult{}, false
		}
	}
}

func (c *Conn) writeDTLSWithContext(ctx context.Context, data []byte) error {
	if ctx.Done() == nil {
		_, started, err := c.writeAll(ctx, data)
		if err != nil && started {
			c.closeDTLSAsync()
		}
		return err
	}
	const (
		writePending int32 = iota
		writeStarted
		writeCanceled
	)
	result := make(chan dtlsWriteResult, 1)
	data = bytes.Clone(data)
	var state stdatomic.Int32
	var written int
	var started bool
	err := c.withWriteContext(ctx, func() error {
		go func() {
			if !state.CompareAndSwap(writePending, writeStarted) {
				return
			}
			n, didStart, writeErr := c.writeAll(ctx, data)
			if !didStart && writeErr != nil && ctx.Err() != nil {
				writeErr = &requestnotsent.Error{Err: writecontext.Error(ctx)}
			}
			result <- dtlsWriteResult{written: n, started: didStart, err: writeErr}
		}()
		if r, ok := waitDTLSWriteResult(ctx, result); ok {
			written = r.written
			started = r.started
			return r.err
		}
		if state.CompareAndSwap(writePending, writeCanceled) {
			return &requestnotsent.Error{Err: writecontext.Error(ctx)}
		}
		c.closeDTLSAsync()
		return writecontext.Error(ctx)
	})
	if err != nil && (written > 0 || started) {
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

func (c *Conn) tlsWriteTimedOut(err error, started bool) bool {
	if _, ok := c.connection.(*tls.Conn); !ok || !started {
		return false
	}
	return isWriteTimeout(err)
}

func isWriteTimeout(err error) bool {
	var netErr net.Error
	return errors.Is(err, context.DeadlineExceeded) || (errors.As(err, &netErr) && netErr.Timeout())
}

func (c *Conn) writeAll(ctx context.Context, data []byte) (written int, started bool, err error) {
	for written < len(data) {
		if err := ctx.Err(); err != nil {
			return written, started, err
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

// ReadWithContext reads stream with context.
func (c *Conn) ReadWithContext(ctx context.Context, buffer []byte) (int, error) {
	select {
	case <-ctx.Done():
		return -1, ctx.Err()
	default:
	}
	if c.closed.Load() {
		return -1, ErrConnectionIsClosed
	}
	if err := c.handshake(ctx); err != nil {
		return -1, err
	}
	return c.connection.Read(buffer)
}
