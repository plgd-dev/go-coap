package net

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/pion/dtls/v3"
	piondtlsv4 "github.com/pion/dtls/v4"
	"github.com/plgd-dev/go-coap/v3/internal/handshake"
	"github.com/plgd-dev/go-coap/v3/internal/requestnotsent"
	"github.com/plgd-dev/go-coap/v3/internal/writecontext"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const testNameCancelled = "cancelled"

func TestConnWriteWithContext(t *testing.T) {
	ctxCanceled, ctxCancel := context.WithCancel(context.Background())
	ctxCancel()
	helloWorld := make([]byte, 1024*1024*256)

	type args struct {
		ctx  context.Context
		data []byte
	}

	tests := []struct {
		name    string
		args    args
		wantErr bool
	}{
		{
			name: "valid",
			args: args{
				ctx:  context.Background(),
				data: helloWorld,
			},
		},
		{
			name: testNameCancelled,
			args: args{
				ctx:  ctxCanceled,
				data: helloWorld,
			},
			wantErr: true,
		},
	}

	listener, err := NewTCPListener("tcp", "127.0.0.1:")
	require.NoError(t, err)
	defer func() {
		err := listener.Close()
		require.NoError(t, err)
	}()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	go func() {
		for {
			conn, err := listener.AcceptWithContext(ctx)
			if err != nil {
				return
			}
			c := NewConn(conn)
			b := make([]byte, len(helloWorld))
			_ = c.ReadFullWithContext(ctx, b)
			err = c.Close()
			assert.NoError(t, err)
		}
	}()

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			dialer := net.Dialer{}
			tcpConn, err := dialer.DialContext(context.Background(), "tcp", listener.Addr().String())
			require.NoError(t, err)
			c := NewConn(tcpConn)
			defer func() {
				errC := c.Close()
				require.NoError(t, errC)
			}()

			c.LocalAddr()
			c.RemoteAddr()

			err = c.WriteWithContext(tt.args.ctx, tt.args.data)
			if tt.wantErr {
				require.Error(t, err)
				return
			}
			require.NoError(t, err)
		})
	}
}

func TestConnWriteWithContextInterruptsBlockedWrite(t *testing.T) {
	clientConn, peerConn := net.Pipe()
	defer clientConn.Close()
	defer peerConn.Close()

	conn := NewConn(clientConn)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Millisecond)
	defer cancel()
	err := conn.WriteWithContext(ctx, make([]byte, 1024))
	require.Error(t, err)
	var netErr net.Error
	require.ErrorAs(t, err, &netErr)
	require.True(t, netErr.Timeout())

	read := make(chan error, 1)
	go func() {
		buf := make([]byte, 1)
		_, readErr := io.ReadFull(peerConn, buf)
		read <- readErr
	}()
	require.NoError(t, conn.WriteWithContext(context.Background(), []byte{1}))
	require.NoError(t, <-read)
}

type scriptedWriteResult struct {
	n   int
	err error
}

type scriptedWriteConn struct {
	net.Conn
	results  []scriptedWriteResult
	writes   int
	closeErr error
	onWrite  func()
}

func (c *scriptedWriteConn) Write(data []byte) (int, error) {
	c.writes++
	if c.onWrite != nil {
		c.onWrite()
	}
	if len(c.results) == 0 {
		return len(data), nil
	}
	result := c.results[0]
	c.results = c.results[1:]
	return result.n, result.err
}

func (c *scriptedWriteConn) Close() error {
	err := c.Conn.Close()
	return errors.Join(err, c.closeErr)
}

type limitedWriteConn struct {
	net.Conn
	limit int
}

type cancelOnDeadlineConn struct {
	net.Conn
	cancel context.CancelFunc
	writes int
}

func (c *cancelOnDeadlineConn) SetWriteDeadline(deadline time.Time) error {
	if !deadline.IsZero() {
		c.cancel()
	}
	return c.Conn.SetWriteDeadline(deadline)
}

func (c *cancelOnDeadlineConn) Write(data []byte) (int, error) {
	c.writes++
	return c.Conn.Write(data)
}

func TestConnWriteWithContextPreservesWriteError(t *testing.T) {
	for _, tt := range []struct {
		name string
		err  error
	}{
		{name: "sentinel", err: io.EOF},
		{name: "typed", err: &net.OpError{Op: "write", Err: io.EOF}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			raw, peer := net.Pipe()
			defer peer.Close()
			conn := NewConn(&scriptedWriteConn{Conn: raw, results: []scriptedWriteResult{{err: tt.err}}})
			defer conn.Close()
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()

			err := conn.WriteWithContext(ctx, []byte("frame"))
			require.Same(t, tt.err, err)
		})
	}
}

func TestConnWriteWithContextJoinsCancellationAndWriteError(t *testing.T) {
	raw, peer := net.Pipe()
	defer peer.Close()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	conn := NewConn(&scriptedWriteConn{
		Conn: raw, results: []scriptedWriteResult{{err: io.EOF}}, onWrite: cancel,
	})
	defer conn.Close()

	err := conn.WriteWithContext(ctx, []byte("frame"))
	require.ErrorIs(t, err, io.EOF)
	require.ErrorIs(t, err, context.Canceled)
}

func TestConnWriteCanceledBeforeFirstWriteIsNotSent(t *testing.T) {
	raw, peer := net.Pipe()
	defer peer.Close()
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	underlying := &cancelOnDeadlineConn{Conn: raw, cancel: cancel}
	conn := NewConn(underlying)
	defer conn.Close()
	err := conn.WriteWithContext(ctx, []byte("frame"))
	var notSent *requestnotsent.Error
	require.ErrorAs(t, err, &notSent)
	require.ErrorIs(t, err, context.Canceled)
	require.Zero(t, underlying.writes)
}

type partialDatagramDTLSConn struct {
	net.Conn
	writeErr   error
	written    int
	noDatagram bool
	onWrite    func()
	datagrams  chan []byte
	writes     int
}

func (c *partialDatagramDTLSConn) ConnectionState() (dtls.State, bool) {
	return dtls.State{}, true
}

func (c *partialDatagramDTLSConn) Write(data []byte) (int, error) {
	c.writes++
	if !c.noDatagram {
		c.datagrams <- append([]byte(nil), data[:1]...)
	}
	if c.onWrite != nil {
		c.onWrite()
	}
	return c.written, c.writeErr
}

func TestDTLSCompletedWriteErrorAfterDatagram(t *testing.T) {
	otherErr := errors.New("write failed")
	for _, tt := range []struct {
		name       string
		err        error
		written    int
		wantClosed bool
	}{
		{name: "context deadline", err: context.DeadlineExceeded, wantClosed: true},
		{name: "transport timeout", err: os.ErrDeadlineExceeded, wantClosed: true},
		{name: "context canceled", err: context.Canceled, wantClosed: true},
		{name: "other error without reported bytes", err: otherErr},
		{name: "other error with reported bytes", err: otherErr, written: 1},
	} {
		t.Run(tt.name, func(t *testing.T) {
			for _, cancellable := range []bool{false, true} {
				t.Run(fmt.Sprintf("cancellable=%t", cancellable), func(t *testing.T) {
					raw, peer := net.Pipe()
					defer peer.Close()
					underlying := &partialDatagramDTLSConn{Conn: raw, writeErr: tt.err, written: tt.written, datagrams: make(chan []byte, 2)}
					conn := NewDTLSServerConn(underlying, nil)
					defer conn.Close()
					ctx := context.Background()
					if cancellable {
						var cancel context.CancelFunc
						ctx, cancel = context.WithCancel(ctx)
						defer cancel()
					}

					require.ErrorIs(t, conn.WriteWithContext(ctx, []byte("frame")), tt.err)
					require.Equal(t, []byte("f"), <-underlying.datagrams)
					err := conn.WriteWithContext(ctx, []byte("next"))
					if tt.wantClosed {
						require.ErrorIs(t, err, ErrConnectionIsClosed)
						require.Equal(t, 1, underlying.writes)
					} else {
						require.ErrorIs(t, err, tt.err)
						require.Equal(t, []byte("n"), <-underlying.datagrams)
						require.Equal(t, 2, underlying.writes)
					}
				})
			}
		})
	}
}

func TestDTLSServerLateCancellationDoesNotCloseAfterTransportError(t *testing.T) {
	writeErr := errors.New("datagram send failed")
	raw, peer := net.Pipe()
	defer peer.Close()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	underlying := &partialDatagramDTLSConn{
		Conn: raw, writeErr: writeErr, written: len("frame"),
		onWrite: cancel, datagrams: make(chan []byte, 2),
	}
	conn := NewDTLSServerConn(underlying, nil)
	defer conn.Close()

	err := conn.WriteWithContext(ctx, []byte("frame"))
	require.ErrorIs(t, err, writeErr)
	require.ErrorIs(t, err, context.Canceled)
	require.Equal(t, []byte("f"), <-underlying.datagrams)

	err = conn.WriteWithContext(context.Background(), []byte("next"))
	require.ErrorIs(t, err, writeErr)
	require.Equal(t, []byte("n"), <-underlying.datagrams)
	require.Equal(t, 2, underlying.writes)
}

type datagramDTLSv4Conn struct {
	net.Conn
}

func (c *datagramDTLSv4Conn) ConnectionState() (piondtlsv4.State, bool) {
	return piondtlsv4.State{}, true
}

// NewConn detects a pion/dtls connection of either supported major version
// by its ConnectionState method.
func TestNewConnDetectsPionDTLS(t *testing.T) {
	raw, peer := net.Pipe()
	defer peer.Close()
	defer raw.Close()
	for _, tt := range []struct {
		name   string
		conn   net.Conn
		dtls   bool
		dtlsV4 bool
	}{
		{name: "plain", conn: raw},
		{name: "pion/dtls v3", conn: &partialDatagramDTLSConn{Conn: raw}, dtls: true},
		{name: "pion/dtls v4", conn: &datagramDTLSv4Conn{Conn: raw}, dtls: true, dtlsV4: true},
		{name: "real pion/dtls v4", conn: &piondtlsv4.Conn{}, dtls: true, dtlsV4: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			conn := NewConn(tt.conn)
			require.Equal(t, tt.dtls, conn.dtlsDatagram)
			require.Equal(t, tt.dtlsV4, conn.dtlsV4)
		})
	}
}

// A pion/dtls/v4 connection uses the datagram write semantics, as one of
// pion/dtls v3 does.
func TestGenericDTLSv4ConnectionUsesDatagramWriteSemantics(t *testing.T) {
	writeErr := errors.New("datagram send failed")
	raw, peer := net.Pipe()
	defer peer.Close()
	underlying := &partialDatagramDTLSConn{
		Conn: raw, writeErr: writeErr, written: len("frame"),
		datagrams: make(chan []byte, 2),
	}
	conn := NewConn(&datagramDTLSv4Conn{Conn: underlying})
	defer conn.Close()

	require.ErrorIs(t, conn.WriteWithContext(context.Background(), []byte("frame")), writeErr)
	require.Equal(t, []byte("f"), <-underlying.datagrams)
	require.ErrorIs(t, conn.WriteWithContext(context.Background(), []byte("next")), writeErr)
	require.Equal(t, []byte("n"), <-underlying.datagrams)
	require.Equal(t, 2, underlying.writes)
}

func TestGenericDTLSConnectionUsesDatagramWriteSemantics(t *testing.T) {
	writeErr := errors.New("datagram send failed")
	raw, peer := net.Pipe()
	defer peer.Close()
	underlying := &partialDatagramDTLSConn{
		Conn: raw, writeErr: writeErr, written: len("frame"),
		datagrams: make(chan []byte, 2),
	}
	conn := NewConn(underlying)
	defer conn.Close()

	require.ErrorIs(t, conn.WriteWithContext(context.Background(), []byte("frame")), writeErr)
	require.Equal(t, []byte("f"), <-underlying.datagrams)
	require.ErrorIs(t, conn.WriteWithContext(context.Background(), []byte("next")), writeErr)
	require.Equal(t, []byte("n"), <-underlying.datagrams)
	require.Equal(t, 2, underlying.writes)
}

func TestDTLSClientCompletedWriteError(t *testing.T) {
	otherErr := errors.New("write failed")
	temporaryErr := temporaryWriteError{err: errors.New("temporary write failure")}
	for _, tt := range []struct {
		name       string
		err        error
		written    int
		wantClosed bool
	}{
		{name: "canceled with reported bytes", err: context.Canceled, written: 1},
		{name: "timeout with reported bytes", err: os.ErrDeadlineExceeded, written: 1},
		{name: "other error without reported bytes", err: otherErr, wantClosed: true},
		{name: "other error with reported bytes", err: otherErr, written: 1, wantClosed: true},
		{name: "temporary error", err: temporaryErr},
	} {
		t.Run(tt.name, func(t *testing.T) {
			for _, cancellable := range []bool{false, true} {
				t.Run(fmt.Sprintf("cancellable=%t", cancellable), func(t *testing.T) {
					raw, peer := net.Pipe()
					defer peer.Close()
					underlying := &partialDatagramDTLSConn{Conn: raw, writeErr: tt.err, written: tt.written, datagrams: make(chan []byte, 2)}
					conn := NewDTLSClientConn(underlying, nil)
					defer conn.Close()
					ctx := context.Background()
					if cancellable {
						var cancel context.CancelFunc
						ctx, cancel = context.WithCancel(ctx)
						defer cancel()
					}

					require.ErrorIs(t, conn.WriteWithContext(ctx, []byte("frame")), tt.err)
					require.Equal(t, []byte("f"), <-underlying.datagrams)
					err := conn.WriteWithContext(ctx, []byte("next"))
					if tt.wantClosed {
						require.ErrorIs(t, err, ErrConnectionIsClosed)
						require.Equal(t, 1, underlying.writes)
					} else {
						require.ErrorIs(t, err, tt.err)
						require.Equal(t, []byte("n"), <-underlying.datagrams)
						require.Equal(t, 2, underlying.writes)
					}
				})
			}
		})
	}
}

type temporaryWriteError struct {
	err error
}

func (e temporaryWriteError) Error() string { return e.err.Error() }
func (e temporaryWriteError) Unwrap() error { return e.err }
func (temporaryWriteError) Temporary() bool { return true }
func (temporaryWriteError) Timeout() bool   { return false }

// pendingHandshakeDTLSConn models a handshake with a silent peer: it runs
// until it is released, its context ends or it fails with err.
type pendingHandshakeDTLSConn struct {
	net.Conn
	started   chan struct{}
	release   chan struct{}
	closed    chan struct{}
	closeOnce sync.Once
	err       error
}

func newPendingHandshakeDTLSConn(raw net.Conn, err error) *pendingHandshakeDTLSConn {
	return &pendingHandshakeDTLSConn{
		Conn: raw, started: make(chan struct{}), release: make(chan struct{}), closed: make(chan struct{}), err: err,
	}
}

func (c *pendingHandshakeDTLSConn) HandshakeContext(ctx context.Context) error {
	close(c.started)
	if c.err != nil {
		return c.err
	}
	select {
	case <-c.release:
		return nil
	case <-c.closed:
		return net.ErrClosed
	case <-ctx.Done():
		return ctx.Err()
	}
}

// Close ends a pending handshake, as closing its transport does.
func (c *pendingHandshakeDTLSConn) Close() error {
	c.closeOnce.Do(func() { close(c.closed) })
	return c.Conn.Close()
}

type deadlineHandshakeConn struct {
	net.Conn
	deadline chan time.Time
}

func (c *deadlineHandshakeConn) HandshakeContext(ctx context.Context) error {
	// The zero time stands for a handshake without a deadline.
	deadline, _ := ctx.Deadline()
	c.deadline <- deadline
	return nil
}

func TestHandshakeUsesDefaultTimeout(t *testing.T) {
	raw, peer := net.Pipe()
	defer peer.Close()
	underlying := &deadlineHandshakeConn{Conn: raw, deadline: make(chan time.Time, 1)}
	conn := NewConn(underlying)
	defer conn.Close()

	start := time.Now()
	require.NoError(t, conn.handshake(context.Background()))
	deadline := <-underlying.deadline
	require.WithinDuration(t, start.Add(handshake.DefaultTimeout), deadline, time.Second)
}

func TestHandshakeUsesConfiguredTimeout(t *testing.T) {
	for _, timeout := range []time.Duration{time.Minute, 0} {
		raw, peer := net.Pipe()
		underlying := &deadlineHandshakeConn{Conn: raw, deadline: make(chan time.Time, 1)}
		conn := NewConn(underlying)
		conn.SetHandshakeTimeout(timeout)

		start := time.Now()
		require.NoError(t, conn.handshake(context.Background()))
		deadline := <-underlying.deadline
		if timeout > 0 {
			require.WithinDuration(t, start.Add(timeout), deadline, time.Second)
		} else {
			require.True(t, deadline.IsZero(), "a nonpositive timeout must not bound the handshake")
		}
		// After a successful handshake, no other one is started.
		require.NoError(t, conn.handshake(context.Background()))
		require.Empty(t, underlying.deadline)
		_ = conn.Close()
		_ = peer.Close()
	}
}

// TestHandshakeWaitRespectsCallerContext checks that every caller, the one
// that started the handshake included, stops waiting when its own context
// ends, while the handshake of the connection goes on for the others.
func TestHandshakeWaitRespectsCallerContext(t *testing.T) {
	raw, peer := net.Pipe()
	defer peer.Close()
	underlying := newPendingHandshakeDTLSConn(raw, nil)
	conn := NewDTLSClientConn(underlying, nil)
	defer conn.Close()

	ownerCtx, cancelOwner := context.WithCancel(context.Background())
	defer cancelOwner()
	ownerDone := make(chan error, 1)
	go func() {
		ownerDone <- conn.handshake(ownerCtx)
	}()
	select {
	case <-underlying.started:
	case <-time.After(time.Second):
		t.Fatal("handshake did not start")
	}

	waitCtx, cancelWait := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancelWait()
	start := time.Now()
	err := conn.handshake(waitCtx)
	require.ErrorIs(t, err, context.DeadlineExceeded)
	require.Less(t, time.Since(start), time.Second)

	writeCtx, cancelWrite := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancelWrite()
	err = conn.WriteWithContext(writeCtx, []byte("request"))
	require.ErrorIs(t, err, context.DeadlineExceeded)
	var notSent *requestnotsent.Error
	require.ErrorAs(t, err, &notSent, "a write waiting for the handshake sends no data")

	cancelOwner()
	select {
	case err = <-ownerDone:
		require.ErrorIs(t, err, context.Canceled)
	case <-time.After(time.Second):
		t.Fatal("the caller that started the handshake did not stop waiting")
	}
	require.False(t, conn.closed.Load(), "a canceled caller does not end the handshake of the connection")

	close(underlying.release)
	require.NoError(t, conn.handshake(context.Background()))
}

func TestDTLSClientCanceledWriteKeepsHandshake(t *testing.T) {
	raw, peer := net.Pipe()
	defer peer.Close()
	underlying := newPendingHandshakeDTLSConn(raw, nil)
	conn := NewDTLSClientConn(underlying, nil)
	defer conn.Close()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	result := make(chan error, 1)
	go func() { result <- conn.WriteWithContext(ctx, []byte("frame")) }()
	select {
	case <-underlying.started:
	case <-time.After(time.Second):
		t.Fatal("handshake did not start")
	}
	cancel()
	select {
	case err := <-result:
		require.ErrorIs(t, err, context.Canceled)
		var notSent *requestnotsent.Error
		require.ErrorAs(t, err, &notSent)
	case <-time.After(time.Second):
		t.Fatal("write did not return after cancellation")
	}
	require.False(t, conn.closed.Load())
	close(underlying.release)
	require.NoError(t, conn.handshake(context.Background()))
}

// TestHandshakeEndsForEveryWaiterOnClose checks that closing the connection
// during the handshake ends it for the caller that started it and for every
// caller waiting for it, and that nothing is written.
func TestHandshakeEndsForEveryWaiterOnClose(t *testing.T) {
	raw, peer := net.Pipe()
	defer peer.Close()
	underlying := newPendingHandshakeDTLSConn(raw, nil)
	conn := NewDTLSClientConn(underlying, nil)

	const waiters = 3
	results := make(chan error, waiters)
	go func() { results <- conn.handshake(context.Background()) }()
	<-underlying.started
	for range waiters - 1 {
		go func() { results <- conn.WriteWithContext(context.Background(), []byte("frame")) }()
	}
	require.NoError(t, conn.Close())
	for range waiters {
		select {
		case err := <-results:
			require.Error(t, err)
		case <-time.After(time.Second):
			t.Fatal("a caller kept waiting for the handshake after Close")
		}
	}
	require.ErrorIs(t, conn.handshake(context.Background()), net.ErrClosed)
	require.ErrorIs(t, conn.WriteWithContext(context.Background(), []byte("next")), ErrConnectionIsClosed)
}

// countedError counts how often its message is formatted.
type countedError struct {
	error
	formatted int
}

func (e *countedError) Error() string {
	e.formatted++
	return e.error.Error()
}

// The error of a failed handshake is given to every caller that waits for the
// handshake, so its message is short and formatted once.
func TestHandshakeErrorMessageIsBounded(t *testing.T) {
	raw, peer := net.Pipe()
	defer peer.Close()
	cause := &countedError{error: errors.New(strings.Repeat("9", 1<<20))}
	conn := NewConn(newPendingHandshakeDTLSConn(raw, cause))
	defer conn.Close()

	// The first write waits for the handshake, the second one finds the
	// connection closed by it.
	for range 2 {
		err := conn.WriteWithContext(context.Background(), []byte("frame"))
		require.ErrorIs(t, err, cause)
		require.Contains(t, err.Error(), strings.Repeat("9", 32))
		require.Less(t, len(err.Error()), 2048)
	}
	require.Equal(t, 1, cause.formatted)
}

func TestDTLSClientHandshakeTransportTimeoutClosesConnection(t *testing.T) {
	raw, peer := net.Pipe()
	defer peer.Close()
	underlying := newPendingHandshakeDTLSConn(raw, os.ErrDeadlineExceeded)
	conn := NewDTLSClientConn(underlying, nil)
	defer conn.Close()

	require.ErrorIs(t, conn.WriteWithContext(context.Background(), []byte("frame")), os.ErrDeadlineExceeded)
	// A later write finds the connection closed and gets the handshake error.
	require.ErrorIs(t, conn.WriteWithContext(context.Background(), []byte("next")), os.ErrDeadlineExceeded)
}

// lockedHandshakeDTLSConn models pion/dtls: HandshakeContext serializes callers
// on a mutex that does not observe the waiting caller's context, and the
// handshake itself runs until it is released or its owner's context ends.
type lockedHandshakeDTLSConn struct {
	partialDatagramDTLSConn
	mu       sync.Mutex
	done     bool
	started  chan struct{}
	release  chan struct{}
	attempts int
}

func (c *lockedHandshakeDTLSConn) HandshakeContext(ctx context.Context) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.done {
		return nil
	}
	c.attempts++
	close(c.started)
	select {
	case <-c.release:
		c.done = true
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// TestDTLSClientWriteHonorsContextWhileReaderHandshakes covers a DTLS client
// whose session reader started the handshake under the connection context. A
// write must stop waiting for that handshake when its own context ends,
// report that the request was not sent, and leave the connection and the
// handshake in progress intact.
func TestDTLSClientWriteHonorsContextWhileReaderHandshakes(t *testing.T) {
	raw, peer := net.Pipe()
	defer peer.Close()
	underlying := &lockedHandshakeDTLSConn{
		partialDatagramDTLSConn: partialDatagramDTLSConn{Conn: raw, written: 5, datagrams: make(chan []byte, 1)},
		started:                 make(chan struct{}),
		release:                 make(chan struct{}),
	}
	conn := NewDTLSClientConn(underlying, nil)
	defer conn.Close()

	readerCtx, cancelReader := context.WithCancel(context.Background())
	defer cancelReader()
	readerHandshake := make(chan error, 1)
	go func() { readerHandshake <- conn.handshake(readerCtx) }()
	select {
	case <-underlying.started:
	case <-time.After(time.Second):
		t.Fatal("reader handshake did not start")
	}

	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	result := make(chan error, 1)
	go func() { result <- conn.WriteWithContext(ctx, []byte("frame")) }()
	select {
	case err := <-result:
		require.ErrorIs(t, err, context.DeadlineExceeded)
		var notSent *requestnotsent.Error
		require.ErrorAs(t, err, &notSent)
	case <-time.After(2 * time.Second):
		close(underlying.release)
		t.Fatal("write did not honor its context while another goroutine performed the handshake")
	}
	require.Zero(t, underlying.writes)

	close(underlying.release)
	require.NoError(t, <-readerHandshake)
	require.NoError(t, conn.WriteWithContext(context.Background(), []byte("frame")))
	require.Equal(t, []byte("f"), <-underlying.datagrams)
	require.Equal(t, 1, underlying.attempts)
}

func TestDTLSCanceledBeforeWriteDoesNotCloseConnection(t *testing.T) {
	raw, peer := net.Pipe()
	defer peer.Close()
	writeErr := errors.New("write failed")
	underlying := &partialDatagramDTLSConn{Conn: raw, writeErr: writeErr, datagrams: make(chan []byte, 1)}
	conn := NewDTLSServerConn(underlying, nil)
	defer conn.Close()
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	require.ErrorIs(t, conn.WriteWithContext(ctx, []byte("frame")), context.Canceled)
	require.Zero(t, underlying.writes)
	require.ErrorIs(t, conn.WriteWithContext(context.Background(), []byte("frame")), writeErr)
	require.Equal(t, []byte("f"), <-underlying.datagrams)
}

type blockedDTLSWriteConn struct {
	net.Conn
	started  chan struct{}
	unblock  chan struct{}
	once     sync.Once
	closeErr error
}

// SetWriteDeadline interrupts a blocked write like a real socket would.
func (c *blockedDTLSWriteConn) SetWriteDeadline(deadline time.Time) error {
	if !deadline.IsZero() && !deadline.After(time.Now()) {
		c.once.Do(func() { close(c.unblock) })
	}
	return nil
}

func (c *blockedDTLSWriteConn) Write([]byte) (int, error) {
	close(c.started)
	<-c.unblock
	return 0, os.ErrDeadlineExceeded
}

func (c *blockedDTLSWriteConn) Close() error {
	c.once.Do(func() { close(c.unblock) })
	return errors.Join(c.Conn.Close(), c.closeErr)
}

func TestDTLSInterruptedWriteReportsCloseError(t *testing.T) {
	raw, peer := net.Pipe()
	defer peer.Close()
	closeErr := errors.New("close failed")
	underlying := &blockedDTLSWriteConn{
		Conn: raw, started: make(chan struct{}), unblock: make(chan struct{}),
		closeErr: closeErr,
	}
	reported := make(chan error, 2)
	conn := NewDTLSServerConn(underlying, func(err error) { reported <- err })
	defer conn.Close()
	ctx, cancel := writecontext.New(context.Background(), context.Background(), 50*time.Millisecond)
	defer cancel()
	result := make(chan error, 1)
	go func() { result <- conn.WriteWithContext(ctx, []byte("frame")) }()
	select {
	case <-underlying.started:
	case <-time.After(time.Second):
		t.Fatal("DTLS write did not start")
	}
	select {
	case err := <-result:
		require.ErrorIs(t, err, ErrWriteTimeout)
	case <-time.After(time.Second):
		t.Fatal("DTLS write did not return after the write timeout")
	}
	select {
	case err := <-reported:
		require.ErrorIs(t, err, closeErr)
		require.ErrorContains(t, err, "cannot close DTLS connection")
	case <-time.After(time.Second):
		t.Fatal("DTLS close error was not reported")
	}
	conn.closeDTLSAsync()
	select {
	case err := <-reported:
		t.Fatalf("close error reported more than once: %v", err)
	default:
	}
}

// interruptibleDTLSConn is a DTLS connection whose first write blocks until the
// write deadline passes; later writes succeed.
type interruptibleDTLSConn struct {
	blockedDTLSWriteConn
	writes atomic.Int32
}

func (c *interruptibleDTLSConn) Write(data []byte) (int, error) {
	if c.writes.Add(1) == 1 {
		return c.blockedDTLSWriteConn.Write(data)
	}
	return len(data), nil
}

// The end of the exchange of a started DTLS server write ends only that write;
// the write timeout and the close of the session still close the connection.
func TestDTLSServerInterruptedWrite(t *testing.T) {
	type bounds struct {
		request, session context.Context
		timeout          time.Duration
	}
	for _, tt := range []struct {
		name       string
		bounds     func(ended context.Context) bounds
		wantErr    error
		wantClosed bool
	}{
		{name: "request canceled", bounds: func(ended context.Context) bounds {
			return bounds{request: ended, session: context.Background(), timeout: time.Minute}
		}, wantErr: context.Canceled},
		{name: "request deadline", bounds: func(context.Context) bounds {
			ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
			t.Cleanup(cancel)
			return bounds{request: ctx, session: context.Background(), timeout: time.Minute}
		}, wantErr: context.DeadlineExceeded},
		{name: "request ended by the write timeout of another connection", bounds: func(context.Context) bounds {
			ctx, cancel := context.WithTimeoutCause(context.Background(), 50*time.Millisecond, ErrWriteTimeout)
			t.Cleanup(cancel)
			return bounds{request: ctx, session: context.Background(), timeout: time.Minute}
		}, wantErr: context.DeadlineExceeded},
		{name: "request ended by the close of another connection", bounds: func(context.Context) bounds {
			ctx, cancel := context.WithTimeoutCause(context.Background(), 50*time.Millisecond, net.ErrClosed)
			t.Cleanup(cancel)
			return bounds{request: ctx, session: context.Background(), timeout: time.Minute}
		}, wantErr: context.DeadlineExceeded},
		{name: "write timeout", bounds: func(context.Context) bounds {
			return bounds{request: context.Background(), session: context.Background(), timeout: 50 * time.Millisecond}
		}, wantErr: ErrWriteTimeout, wantClosed: true},
		{name: "session closed", bounds: func(ended context.Context) bounds {
			return bounds{request: context.Background(), session: ended, timeout: time.Minute}
		}, wantErr: net.ErrClosed, wantClosed: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			raw, peer := net.Pipe()
			defer peer.Close()
			underlying := &interruptibleDTLSConn{blockedDTLSWriteConn: blockedDTLSWriteConn{
				Conn: raw, started: make(chan struct{}), unblock: make(chan struct{}),
			}}
			conn := NewDTLSServerConn(underlying, nil)
			defer conn.Close()
			ended, end := context.WithCancel(context.Background())
			defer end()
			b := tt.bounds(ended)
			ctx, cancel := writecontext.New(b.request, b.session, b.timeout)
			defer cancel()
			result := make(chan error, 1)
			go func() { result <- conn.WriteWithContext(ctx, []byte("frame")) }()
			select {
			case <-underlying.started:
			case <-time.After(time.Second):
				t.Fatal("DTLS write did not start")
			}
			end()
			select {
			case err := <-result:
				require.ErrorIs(t, err, tt.wantErr)
			case <-time.After(time.Second):
				t.Fatal("DTLS write was not interrupted")
			}

			err := conn.WriteWithContext(context.Background(), []byte("next"))
			if tt.wantClosed {
				require.ErrorIs(t, err, ErrConnectionIsClosed)
				return
			}
			require.NoError(t, err)
		})
	}
}

type observedContext struct {
	context.Context
	waiting chan struct{}
	once    sync.Once
}

func (c *observedContext) Done() <-chan struct{} {
	c.once.Do(func() { close(c.waiting) })
	return c.Context.Done()
}

func (c *limitedWriteConn) Write(data []byte) (int, error) {
	if len(data) > c.limit {
		data = data[:c.limit]
	}
	return c.Conn.Write(data)
}

func TestConnWriteWithContextPartialFailure(t *testing.T) {
	writeErr := errors.New("write failed")
	closeErr := errors.New("close failed")
	for _, tt := range []struct {
		name       string
		results    []scriptedWriteResult
		err        error
		closeErr   error
		wantClosed bool
		wantWrites int
	}{
		{
			name:       "failure after earlier partial write",
			results:    []scriptedWriteResult{{n: 2}, {err: writeErr}},
			err:        writeErr,
			wantClosed: true,
			wantWrites: 2,
		},
		{
			name:       "partial write and error together",
			results:    []scriptedWriteResult{{n: 2, err: writeErr}},
			err:        writeErr,
			wantClosed: true,
			wantWrites: 1,
		},
		{
			name:       "all bytes and error together",
			results:    []scriptedWriteResult{{n: 4, err: writeErr}},
			err:        writeErr,
			wantClosed: true,
			wantWrites: 1,
		},
		{
			name:       "close error is reported with write error",
			results:    []scriptedWriteResult{{n: 2, err: writeErr}},
			err:        writeErr,
			closeErr:   closeErr,
			wantClosed: true,
			wantWrites: 1,
		},
		{
			name:       "failure before writing",
			results:    []scriptedWriteResult{{err: writeErr}},
			err:        writeErr,
			wantWrites: 1,
		},
		{
			name:       "zero progress before writing",
			results:    []scriptedWriteResult{{}},
			err:        io.ErrNoProgress,
			wantWrites: 1,
		},
		{
			name:       "zero progress after partial write",
			results:    []scriptedWriteResult{{n: 2}, {}},
			err:        io.ErrNoProgress,
			wantClosed: true,
			wantWrites: 2,
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			client, peer := net.Pipe()
			defer peer.Close()
			underlying := &scriptedWriteConn{Conn: client, results: tt.results, closeErr: tt.closeErr}
			conn := NewConn(underlying)
			defer conn.Close()

			err := conn.WriteWithContext(context.Background(), []byte("test"))
			require.ErrorIs(t, err, tt.err)
			if tt.closeErr != nil {
				require.ErrorIs(t, err, tt.closeErr)
			}
			require.Equal(t, tt.wantWrites, underlying.writes)

			err = conn.WriteWithContext(context.Background(), []byte("next"))
			if tt.wantClosed {
				require.ErrorIs(t, err, ErrConnectionIsClosed)
				require.Equal(t, tt.wantWrites, underlying.writes)
				_, err = peer.Read(make([]byte, 1))
				require.ErrorIs(t, err, io.EOF)
			} else {
				require.NoError(t, err)
				require.Equal(t, tt.wantWrites+1, underlying.writes)
			}
		})
	}
}

func TestConnWriteWithContextTimeoutAfterPartialWrite(t *testing.T) {
	for _, tt := range []struct {
		name        string
		limitWrites bool
	}{
		{name: "partial progress and timeout in same write"},
		{name: "timeout after earlier write", limitWrites: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			client, peer := net.Pipe()
			defer peer.Close()
			require.NoError(t, peer.SetReadDeadline(time.Now().Add(2*time.Second)))
			underlying := client
			if tt.limitWrites {
				underlying = &limitedWriteConn{Conn: client, limit: 2}
			}
			conn := NewConn(underlying)
			defer conn.Close()

			read := make(chan error, 1)
			go func() {
				buf := make([]byte, 2)
				_, err := io.ReadFull(peer, buf)
				read <- err
			}()
			ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
			defer cancel()
			err := conn.WriteWithContext(ctx, []byte("test"))
			require.NoError(t, <-read)
			require.Error(t, err)
			var netErr net.Error
			require.ErrorAs(t, err, &netErr)
			require.True(t, netErr.Timeout())
			require.ErrorIs(t, conn.WriteWithContext(context.Background(), []byte("next")), ErrConnectionIsClosed)
			_, err = peer.Read(make([]byte, 1))
			require.ErrorIs(t, err, io.EOF)
		})
	}
}

func TestConnWriteWithContextSuccessfulPartialWrites(t *testing.T) {
	client, peer := net.Pipe()
	defer peer.Close()
	underlying := &scriptedWriteConn{Conn: client, results: []scriptedWriteResult{{n: 2}, {n: 2}}}
	conn := NewConn(underlying)
	defer conn.Close()

	require.NoError(t, conn.WriteWithContext(context.Background(), []byte("test")))
	require.Equal(t, 2, underlying.writes)
	require.NoError(t, conn.WriteWithContext(context.Background(), []byte("next")))
	require.Equal(t, 3, underlying.writes)
}

func TestConnWriteWithContextCancellationAfterPartialWrite(t *testing.T) {
	client, peer := net.Pipe()
	defer peer.Close()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	underlying := &scriptedWriteConn{
		Conn:    client,
		results: []scriptedWriteResult{{n: 2}},
		onWrite: cancel,
	}
	conn := NewConn(underlying)
	defer conn.Close()

	require.ErrorIs(t, conn.WriteWithContext(ctx, []byte("test")), context.Canceled)
	require.Equal(t, 1, underlying.writes)
	require.ErrorIs(t, conn.WriteWithContext(context.Background(), []byte("next")), ErrConnectionIsClosed)
	require.Equal(t, 1, underlying.writes)
}

func TestConnWriteWithContextQueuedWriteAfterPartialFailure(t *testing.T) {
	client, peer := net.Pipe()
	defer peer.Close()
	started := make(chan struct{})
	release := make(chan struct{})
	writeErr := errors.New("write failed")
	underlying := &scriptedWriteConn{
		Conn:    client,
		results: []scriptedWriteResult{{n: 2, err: writeErr}},
		onWrite: func() {
			close(started)
			<-release
		},
	}
	conn := NewConn(underlying)
	defer conn.Close()

	first := make(chan error, 1)
	second := make(chan error, 1)
	go func() { first <- conn.WriteWithContext(context.Background(), []byte("test")) }()
	<-started
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	observed := &observedContext{Context: ctx, waiting: make(chan struct{})}
	go func() { second <- conn.WriteWithContext(observed, []byte("next")) }()
	<-observed.waiting
	close(release)
	require.ErrorIs(t, <-first, writeErr)
	require.ErrorIs(t, <-second, ErrConnectionIsClosed)
	require.Equal(t, 1, underlying.writes)
}

func TestConnWriteWithContextCancellationWhileWaiting(t *testing.T) {
	client, peer := net.Pipe()
	defer peer.Close()
	started := make(chan struct{})
	release := make(chan struct{})
	underlying := &scriptedWriteConn{
		Conn: client,
		onWrite: func() {
			close(started)
			<-release
		},
	}
	conn := NewConn(underlying)
	defer conn.Close()
	defer func() {
		select {
		case <-release:
		default:
			close(release)
		}
	}()

	first := make(chan error, 1)
	go func() { first <- conn.WriteWithContext(context.Background(), []byte("first")) }()
	<-started

	ctx, cancel := context.WithCancel(context.Background())
	observed := &observedContext{Context: ctx, waiting: make(chan struct{})}
	second := make(chan error, 1)
	go func() { second <- conn.WriteWithContext(observed, []byte("second")) }()
	<-observed.waiting
	cancel()
	select {
	case err := <-second:
		require.ErrorIs(t, err, context.Canceled)
	case <-time.After(time.Second):
		t.Fatal("canceled writer did not return while the first write was blocked")
	}
	close(release)
	require.NoError(t, <-first)
	require.Equal(t, 1, underlying.writes)
}

func TestConnWriteFinalShutsDownWriting(t *testing.T) {
	t.Run("after a written frame", func(t *testing.T) {
		local, peer := net.Pipe()
		defer local.Close()
		defer peer.Close()
		c := NewConn(local)
		read := make(chan []byte, 1)
		go func() {
			b := make([]byte, 16)
			n, _ := peer.Read(b)
			read <- b[:n]
		}()
		require.NoError(t, c.WriteFinalWithContext(context.Background(), []byte("final")))
		require.Equal(t, []byte("final"), <-read)
		err := c.WriteWithContext(context.Background(), []byte("later"))
		var notSent *requestnotsent.Error
		require.ErrorAs(t, err, &notSent)
		require.ErrorIs(t, err, ErrWriteShutdown)
		// Reading still works.
		go func() { _, _ = peer.Write([]byte("in")) }()
		b := make([]byte, 2)
		n, err := c.ReadWithContext(context.Background(), b)
		require.NoError(t, err)
		require.Equal(t, "in", string(b[:n]))
	})
	t.Run("a write concurrent with the final write", func(t *testing.T) {
		local, peer := net.Pipe()
		defer local.Close()
		defer peer.Close()
		c := NewConn(local)
		// The peer does not read yet, so the final write holds the gate.
		finalDone := make(chan error, 1)
		go func() {
			finalDone <- c.WriteFinalWithContext(context.Background(), []byte("final"))
		}()
		require.Eventually(t, func() bool { return len(c.writeGate) == 1 }, time.Second, time.Millisecond)
		laterDone := make(chan error, 1)
		go func() {
			laterDone <- c.WriteWithContext(context.Background(), []byte("later"))
		}()
		b := make([]byte, 16)
		n, err := peer.Read(b)
		require.NoError(t, err)
		require.Equal(t, "final", string(b[:n]))
		require.NoError(t, <-finalDone)
		require.ErrorIs(t, <-laterDone, ErrWriteShutdown)
		// Nothing follows the final write.
		require.NoError(t, peer.SetReadDeadline(time.Now().Add(50*time.Millisecond)))
		_, err = peer.Read(b)
		var netErr net.Error
		require.ErrorAs(t, err, &netErr)
		require.True(t, netErr.Timeout())
	})
	t.Run("final write canceled while waiting for the gate", func(t *testing.T) {
		local, peer := net.Pipe()
		defer local.Close()
		defer peer.Close()
		c := NewConn(local)
		// Hold the gate as a write in progress does.
		c.writeGate <- struct{}{}
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Millisecond)
		defer cancel()
		require.Error(t, c.WriteFinalWithContext(ctx, []byte("final")))
		<-c.writeGate
		require.ErrorIs(t, c.WriteWithContext(context.Background(), []byte("later")), ErrWriteShutdown)
	})
	t.Run("canceled final write on a DTLS client", func(t *testing.T) {
		local, peer := net.Pipe()
		defer local.Close()
		defer peer.Close()
		c := NewDTLSClientConn(local, nil)
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		require.Error(t, c.WriteFinalWithContext(ctx, []byte("final")))
		require.ErrorIs(t, c.WriteWithContext(context.Background(), []byte("later")), ErrWriteShutdown)
	})
	t.Run("after a failed write", func(t *testing.T) {
		local, peer := net.Pipe()
		defer local.Close()
		defer peer.Close()
		c := NewConn(local)
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		require.Error(t, c.WriteFinalWithContext(ctx, []byte("final")))
		err := c.WriteWithContext(context.Background(), []byte("later"))
		require.ErrorIs(t, err, ErrWriteShutdown)
	})
}

// closingHandshakeConn fails its handshake with err and holds Close until
// release is closed, so the connection is closed before its handshake ends.
type closingHandshakeConn struct {
	net.Conn
	err     error
	closing chan struct{}
	release chan struct{}
}

func (c *closingHandshakeConn) HandshakeContext(context.Context) error {
	return c.err
}

func (c *closingHandshakeConn) Close() error {
	close(c.closing)
	<-c.release
	return c.Conn.Close()
}

// TestFailedHandshakeReportedToLaterCallers checks that a caller that finds the
// connection closed by its failed handshake gets the handshake error, not
// ErrConnectionIsClosed, also while the handshake is still closing the
// connection.
func TestFailedHandshakeReportedToLaterCallers(t *testing.T) {
	raw, peer := net.Pipe()
	defer peer.Close()
	errHandshake := errors.New("certificate is not valid")
	underlying := &closingHandshakeConn{Conn: raw, err: errHandshake, closing: make(chan struct{}), release: make(chan struct{})}
	release := sync.OnceFunc(func() { close(underlying.release) })
	// A failed assertion must not leave the handshake blocked in Close.
	t.Cleanup(release)
	conn := NewDTLSClientConn(underlying, nil)

	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	readDone := make(chan error, 1)
	go func() {
		_, err := conn.ReadWithContext(ctx, make([]byte, 16))
		readDone <- err
	}()
	select {
	case <-underlying.closing:
	case <-time.After(time.Second):
		t.Fatal("the failed handshake did not close the connection")
	}

	err := conn.WriteWithContext(ctx, []byte{1})
	require.ErrorIs(t, err, errHandshake)
	var notSent *requestnotsent.Error
	require.ErrorAs(t, err, &notSent)
	_, err = conn.ReadWithContext(ctx, make([]byte, 16))
	require.ErrorIs(t, err, errHandshake)
	// A read loop must not take it for an error it can read past.
	var hsErr *handshake.Error
	require.ErrorAs(t, err, &hsErr)

	release()
	require.ErrorIs(t, <-readDone, errHandshake)
	err = conn.WriteWithContext(ctx, []byte{1})
	require.ErrorIs(t, err, errHandshake)
}

// TestClosedDuringHandshakeReportsClosedConnection checks that a connection
// closed by its owner during the handshake still reports
// ErrConnectionIsClosed, not the handshake error that the close caused.
func TestClosedDuringHandshakeReportsClosedConnection(t *testing.T) {
	raw, peer := net.Pipe()
	defer peer.Close()
	underlying := newPendingHandshakeDTLSConn(raw, nil)
	conn := NewDTLSClientConn(underlying, nil)

	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	handshakeDone := make(chan error, 1)
	go func() {
		handshakeDone <- conn.handshake(ctx)
	}()
	select {
	case <-underlying.started:
	case <-time.After(time.Second):
		t.Fatal("handshake did not start")
	}
	require.NoError(t, conn.Close())
	require.ErrorIs(t, <-handshakeDone, net.ErrClosed)

	require.ErrorIs(t, conn.WriteWithContext(ctx, []byte{1}), ErrConnectionIsClosed)
	_, err := conn.ReadWithContext(ctx, make([]byte, 16))
	require.ErrorIs(t, err, ErrConnectionIsClosed)
}
