package net

import (
	"context"
	"errors"
	"io"
	"net"
	"os"
	"sync"
	"testing"
	"time"

	"github.com/plgd-dev/go-coap/v3/internal/requestnotsent"
	"github.com/plgd-dev/go-coap/v3/internal/writecontext"
	"github.com/stretchr/testify/require"
)

// frameWriteStep scripts one Write call of frameWriteConn. A blocking step
// waits until the write deadline is moved to the past, as a write interrupted
// through its deadline does, and then reports n bytes with a timeout. A step
// with release waits until it is closed. Other steps report n bytes and err.
type frameWriteStep struct {
	n       int
	block   bool
	release <-chan struct{}
	err     error
	onWrite func()
	// beforeReturn runs right before the write returns.
	beforeReturn func()
}

// frameWriteConn is a stream transport that records the bytes written to it.
// Writes without a scripted step write all data.
type frameWriteConn struct {
	net.Conn
	mu          sync.Mutex
	steps       []frameWriteStep
	stream      []byte
	writes      int
	deadlines   []time.Time
	started     chan struct{}
	interrupted chan struct{}
}

func newFrameWriteConn(t *testing.T, steps ...frameWriteStep) (*frameWriteConn, net.Conn) {
	client, peer := net.Pipe()
	t.Cleanup(func() { _ = peer.Close() })
	return &frameWriteConn{
		Conn:        client,
		steps:       steps,
		started:     make(chan struct{}, len(steps)),
		interrupted: make(chan struct{}, 1),
	}, peer
}

func (c *frameWriteConn) Write(data []byte) (int, error) {
	c.mu.Lock()
	c.writes++
	if len(c.steps) == 0 {
		c.stream = append(c.stream, data...)
		c.mu.Unlock()
		return len(data), nil
	}
	step := c.steps[0]
	c.steps = c.steps[1:]
	c.mu.Unlock()
	if step.onWrite != nil {
		step.onWrite()
	}
	err := step.err
	if step.release != nil {
		c.started <- struct{}{}
		<-step.release
	}
	if step.block {
		c.started <- struct{}{}
		<-c.interrupted
		err = os.ErrDeadlineExceeded
	}
	n := min(step.n, len(data))
	c.mu.Lock()
	c.stream = append(c.stream, data[:n]...)
	c.mu.Unlock()
	if step.beforeReturn != nil {
		step.beforeReturn()
	}
	return n, err
}

func (c *frameWriteConn) SetWriteDeadline(deadline time.Time) error {
	if deadline.After(time.Now()) {
		c.mu.Lock()
		c.deadlines = append(c.deadlines, deadline)
		c.mu.Unlock()
	}
	if !deadline.IsZero() && !deadline.After(time.Now()) {
		select {
		case c.interrupted <- struct{}{}:
		default:
		}
	}
	return nil
}

func (c *frameWriteConn) writeDeadlines() []time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]time.Time(nil), c.deadlines...)
}

func (c *frameWriteConn) written() (string, int) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return string(c.stream), c.writes
}

// waitWriteStarted waits until the transport starts a scripted write and fails
// the test when the write returns before that.
func waitWriteStarted(t *testing.T, started <-chan struct{}, done <-chan error) {
	t.Helper()
	select {
	case <-started:
	case err := <-done:
		t.Fatalf("the write returned before it reached the transport: %v", err)
	case <-time.After(5 * time.Second):
		t.Fatal("the write did not reach the transport")
	}
}

func TestConnStreamExchangeCanceledBeforeFirstByteIsNotSent(t *testing.T) {
	underlying, _ := newFrameWriteConn(t, frameWriteStep{block: true})
	conn := NewConn(underlying)
	defer conn.Close()
	req, cancelReq := context.WithCancel(context.Background())
	defer cancelReq()
	ctx, cancel := writecontext.New(req, context.Background(), 0)
	defer cancel()

	done := make(chan error, 1)
	go func() { done <- conn.WriteWithContext(ctx, []byte("test")) }()
	waitWriteStarted(t, underlying.started, done)
	cancelReq()
	err := <-done
	var notSent *requestnotsent.Error
	require.ErrorAs(t, err, &notSent)
	require.ErrorIs(t, err, context.Canceled)

	require.NoError(t, conn.WriteWithContext(context.Background(), []byte("next")))
	stream, writes := underlying.written()
	require.Equal(t, "next", stream)
	require.Equal(t, 2, writes)
}

func TestConnStreamExchangeEndedMidFrameCompletesFrame(t *testing.T) {
	for _, tt := range []struct {
		name string
		// blockFirst interrupts the first write through its deadline;
		// otherwise the exchange ends between two writes of the frame.
		blockFirst bool
	}{
		{name: "interrupted write", blockFirst: true},
		{name: "between writes"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			req, cancelReq := context.WithCancel(context.Background())
			defer cancelReq()
			ctx, cancel := writecontext.New(req, context.Background(), time.Hour)
			defer cancel()
			step := frameWriteStep{n: 2, block: tt.blockFirst}
			var underlying *frameWriteConn
			if !tt.blockFirst {
				step.onWrite = func() {
					cancelReq()
					// The write context interrupts the write once it ended.
					select {
					case <-underlying.interrupted:
					case <-time.After(5 * time.Second):
						t.Error("the write was not interrupted")
					}
				}
			}
			underlying, _ = newFrameWriteConn(t, step)
			conn := NewConn(underlying)
			defer conn.Close()

			done := make(chan error, 1)
			go func() { done <- conn.WriteWithContext(ctx, []byte("test")) }()
			if tt.blockFirst {
				waitWriteStarted(t, underlying.started, done)
				cancelReq()
			}
			require.NoError(t, <-done)
			<-ctx.Done()

			require.NoError(t, conn.WriteWithContext(context.Background(), []byte("next")))
			stream, _ := underlying.written()
			require.Equal(t, "testnext", stream)
		})
	}
}

// On an atomic stream, as every stream on Windows is, a started write that
// reports no bytes may have sent some: the end of its exchange does not
// interrupt it, and when the frame bounds end it the connection closes.
func TestConnStreamAtomicWriteIsNotResumed(t *testing.T) {
	defer writecontext.SetAtomicStreams(writecontext.SetAtomicStreams(true))
	defer writecontext.SetFrameCompletionTimeout(writecontext.SetFrameCompletionTimeout(50 * time.Millisecond))
	underlying, peer := newFrameWriteConn(t, frameWriteStep{block: true})
	conn := NewConn(underlying)
	defer conn.Close()
	req, cancelReq := context.WithCancel(context.Background())
	defer cancelReq()
	ctx, cancel := writecontext.New(req, context.Background(), 0)
	defer cancel()

	done := make(chan error, 1)
	go func() { done <- conn.WriteWithContext(ctx, []byte("test")) }()
	waitWriteStarted(t, underlying.started, done)
	cancelReq()
	err := <-done
	require.ErrorIs(t, err, writecontext.ErrFrameTimeout)
	require.NotErrorIs(t, err, context.Canceled)
	var notSent *requestnotsent.Error
	require.NotErrorAs(t, err, &notSent)
	_, writes := underlying.written()
	require.Equal(t, 1, writes, "a started atomic write is not resumed")
	require.ErrorIs(t, conn.WriteWithContext(context.Background(), []byte("next")), ErrConnectionIsClosed)
	_, err = peer.Read(make([]byte, 1))
	require.ErrorIs(t, err, io.EOF)
}

// A frame that its completion timeout ends before the rest of it starts
// reports the frame completion timeout alone, not the cancellation that
// carries it.
func TestConnStreamFrameTimeoutBeforeSuffixIsNotCancel(t *testing.T) {
	defer writecontext.SetFrameCompletionTimeout(writecontext.SetFrameCompletionTimeout(time.Millisecond))
	underlying, _ := newFrameWriteConn(t)
	conn := NewConn(underlying)
	defer conn.Close()
	req, cancelReq := context.WithCancel(context.Background())
	ctx, cancel := writecontext.New(req, context.Background(), 0)
	defer cancel()
	_, frame, stop, bounded := writecontext.Frame(ctx)
	defer stop()
	require.True(t, bounded)
	cancelReq()
	<-frame.Done()

	_, started, _, err := conn.writeStream(frame, frame, []byte("st"))
	require.False(t, started)
	require.ErrorIs(t, err, writecontext.ErrFrameTimeout)
	require.NotErrorIs(t, err, context.Canceled)
	stream, _ := underlying.written()
	require.Empty(t, stream)
}

// A partial write that the end of its exchange interrupts after the write
// timeout of its frame passed reports the write timeout, not the end of the
// exchange, and closes the connection.
func TestConnStreamWriteTimeoutPassedDuringExchangeEnd(t *testing.T) {
	defer writecontext.SetFrameCompletionTimeout(writecontext.SetFrameCompletionTimeout(time.Hour))
	const timeout = 100 * time.Millisecond
	underlying, peer := newFrameWriteConn(t, frameWriteStep{
		n:     2,
		block: true,
		// The write timeout of the frame passes before the interrupted write
		// returns.
		beforeReturn: func() { time.Sleep(timeout + 50*time.Millisecond) },
	})
	conn := NewConn(underlying)
	defer conn.Close()
	req, cancelReq := context.WithCancel(context.Background())
	defer cancelReq()
	ctx, cancel := writecontext.New(req, context.Background(), timeout)
	defer cancel()

	done := make(chan error, 1)
	go func() { done <- conn.WriteWithContext(ctx, []byte("test")) }()
	waitWriteStarted(t, underlying.started, done)
	cancelReq()
	err := <-done
	require.ErrorIs(t, err, ErrWriteTimeout)
	require.NotErrorIs(t, err, context.Canceled)
	stream, writes := underlying.written()
	require.Equal(t, "te", stream)
	require.Equal(t, 1, writes, "the frame is not resumed after its write timeout")
	require.ErrorIs(t, conn.WriteWithContext(context.Background(), []byte("next")), ErrConnectionIsClosed)
	_, err = peer.Read(make([]byte, 1))
	require.ErrorIs(t, err, io.EOF)
}

// A started write on a context not created by writecontext.New keeps its own
// error when it ends with no byte written, and keeps the connection.
func TestConnStreamOrdinaryContextStartedWriteKeepsError(t *testing.T) {
	underlying, _ := newFrameWriteConn(t, frameWriteStep{block: true})
	conn := NewConn(underlying)
	defer conn.Close()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	done := make(chan error, 1)
	go func() { done <- conn.WriteWithContext(ctx, []byte("test")) }()
	waitWriteStarted(t, underlying.started, done)
	cancel()
	err := <-done
	require.ErrorIs(t, err, context.Canceled)
	var notSent *requestnotsent.Error
	require.NotErrorAs(t, err, &notSent)

	require.NoError(t, conn.WriteWithContext(context.Background(), []byte("next")))
	stream, _ := underlying.written()
	require.Equal(t, "next", stream)
}

func TestConnStreamWriteTimeoutBeforeFirstByteIsNotSent(t *testing.T) {
	underlying, _ := newFrameWriteConn(t, frameWriteStep{block: true})
	conn := NewConn(underlying)
	defer conn.Close()
	// The fake blocks until the timeout moves the write deadline to the past,
	// so the length of the timeout only delays the test.
	ctx, cancel := writecontext.New(context.Background(), context.Background(), 50*time.Millisecond)
	defer cancel()

	err := conn.WriteWithContext(ctx, []byte("test"))
	require.ErrorIs(t, err, ErrWriteTimeout)
	var notSent *requestnotsent.Error
	require.ErrorAs(t, err, &notSent)

	require.NoError(t, conn.WriteWithContext(context.Background(), []byte("next")))
	stream, _ := underlying.written()
	require.Equal(t, "next", stream)
}

var errBrokenTransport = errors.New("broken transport")

// completedPart is the part of the frame "test" that the scripted steps of
// a frame completion write before the frame bounds end it.
const completedPart = "tes"

func TestConnStreamFrameBoundsCloseConnection(t *testing.T) {
	for _, tt := range []struct {
		name string
		// writeTimeout is the write timeout passed to writecontext.New.
		writeTimeout time.Duration
		steps        []frameWriteStep
		// cancelFirst ends the exchange once the first write blocks.
		cancelFirst bool
		// closeSession closes the session once the frame completion blocks.
		closeSession bool
		// frameCompletion overrides the frame completion timeout of an hour.
		frameCompletion time.Duration
		// requestTimeout is a deadline of the request.
		requestTimeout time.Duration
		wantErr        error
		wantInStream   string
	}{
		{
			name:         "write timeout mid-frame",
			writeTimeout: 50 * time.Millisecond,
			steps:        []frameWriteStep{{n: 2, block: true}},
			wantErr:      ErrWriteTimeout,
			wantInStream: "te",
		},
		{
			name:         "write timeout while completing a frame after its exchange ended",
			writeTimeout: 50 * time.Millisecond,
			steps:        []frameWriteStep{{n: 2, block: true}, {n: 1, block: true}},
			cancelFirst:  true,
			wantErr:      ErrWriteTimeout,
			wantInStream: completedPart,
		},
		{
			name:            "frame completion timeout without a write timeout",
			steps:           []frameWriteStep{{n: 2, block: true}, {n: 1, block: true}},
			cancelFirst:     true,
			frameCompletion: 50 * time.Millisecond,
			wantErr:         writecontext.ErrFrameTimeout,
			wantInStream:    "tes",
		},
		{
			name:           "write timeout ends a frame completed after the request deadline",
			writeTimeout:   200 * time.Millisecond,
			requestTimeout: 50 * time.Millisecond,
			steps:          []frameWriteStep{{n: 2, block: true}, {n: 1, block: true}},
			wantErr:        ErrWriteTimeout,
			wantInStream:   completedPart,
		},
		{
			name:         "transport error while completing a frame",
			writeTimeout: time.Hour,
			steps:        []frameWriteStep{{n: 2, block: true}, {n: 1, err: errBrokenTransport}},
			cancelFirst:  true,
			wantErr:      errBrokenTransport,
			wantInStream: completedPart,
		},
		{
			name:         "session close while completing a frame",
			writeTimeout: time.Hour,
			steps:        []frameWriteStep{{n: 2, block: true}, {n: 1, block: true}},
			cancelFirst:  true,
			closeSession: true,
			wantErr:      net.ErrClosed,
			wantInStream: completedPart,
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			frameCompletion := time.Hour
			if tt.frameCompletion > 0 {
				frameCompletion = tt.frameCompletion
			}
			defer writecontext.SetFrameCompletionTimeout(writecontext.SetFrameCompletionTimeout(frameCompletion))
			underlying, peer := newFrameWriteConn(t, tt.steps...)
			conn := NewConn(underlying)
			defer conn.Close()
			req, cancelReq := context.WithCancel(context.Background())
			defer cancelReq()
			if tt.requestTimeout > 0 {
				var cancelTimeout context.CancelFunc
				req, cancelTimeout = context.WithTimeout(req, tt.requestTimeout)
				defer cancelTimeout()
			}
			closeCtx, closeSession := context.WithCancel(context.Background())
			defer closeSession()
			ctx, cancel := writecontext.New(req, closeCtx, tt.writeTimeout)
			defer cancel()

			done := make(chan error, 1)
			go func() { done <- conn.WriteWithContext(ctx, []byte("test")) }()
			if tt.cancelFirst {
				waitWriteStarted(t, underlying.started, done)
				cancelReq()
			}
			if tt.closeSession {
				waitWriteStarted(t, underlying.started, done)
				closeSession()
			}
			err := <-done
			require.ErrorIs(t, err, tt.wantErr)
			var notSent *requestnotsent.Error
			require.NotErrorAs(t, err, &notSent)
			stream, writes := underlying.written()
			require.Equal(t, tt.wantInStream, stream)

			require.ErrorIs(t, conn.WriteWithContext(context.Background(), []byte("next")), ErrConnectionIsClosed)
			_, writesAfter := underlying.written()
			require.Equal(t, writes, writesAfter)
			_, err = peer.Read(make([]byte, 1))
			require.ErrorIs(t, err, io.EOF)
		})
	}
}

// A peer that stops reading mid-frame must not hold the write forever when no
// write timeout is set.
func TestConnStreamPeerStopsReadingWithoutWriteTimeout(t *testing.T) {
	defer writecontext.SetFrameCompletionTimeout(writecontext.SetFrameCompletionTimeout(100 * time.Millisecond))
	client, peer := net.Pipe()
	defer peer.Close()
	conn := NewConn(client)
	defer conn.Close()
	read := make(chan error, 1)
	go func() {
		_, err := io.ReadFull(peer, make([]byte, 2))
		read <- err
	}()
	req, cancelReq := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancelReq()
	ctx, cancel := writecontext.New(req, context.Background(), 0)
	defer cancel()

	done := make(chan error, 1)
	go func() { done <- conn.WriteWithContext(ctx, []byte("test")) }()
	select {
	case err := <-done:
		require.ErrorIs(t, err, writecontext.ErrFrameTimeout)
	case <-time.After(5 * time.Second):
		t.Fatal("a write to a peer that stopped reading did not return")
	}
	require.NoError(t, <-read)
	require.ErrorIs(t, conn.WriteWithContext(context.Background(), []byte("next")), ErrConnectionIsClosed)
}

func TestConnStreamSessionCloseRacesWrite(t *testing.T) {
	for range 100 {
		underlying, _ := newFrameWriteConn(t)
		conn := NewConn(underlying)
		closeCtx, closeSession := context.WithCancel(context.Background())
		go closeSession()
		ctx, cancel := writecontext.New(context.Background(), closeCtx, time.Hour)
		err := conn.WriteWithContext(ctx, []byte("test"))
		cancel()
		if err != nil {
			var notSent *requestnotsent.Error
			require.ErrorAs(t, err, &notSent)
			require.ErrorIs(t, err, net.ErrClosed)
		}
		require.NoError(t, conn.WriteWithContext(context.Background(), []byte("next")))
		require.NoError(t, conn.Close())
	}
}

// The write timeout of a frame counts from the start of its write, not from
// writecontext.New: a write that waited for the gate gets the whole timeout,
// with one deadline for the first byte and for the rest of the frame.
func TestConnStreamWriteTimeoutCountsFromWriteStart(t *testing.T) {
	const (
		timeout = 500 * time.Millisecond
		// hold is how long the gate is held after New; any hold shorter than
		// the timeout shows where the timeout counts from.
		hold = 50 * time.Millisecond
	)
	release := make(chan struct{})
	underlying, peer := newFrameWriteConn(t,
		frameWriteStep{n: 5, release: release},
		frameWriteStep{n: 2, block: true},
	)
	conn := NewConn(underlying)
	defer conn.Close()

	first := make(chan error, 1)
	go func() { first <- conn.WriteWithContext(context.Background(), []byte("first")) }()
	waitWriteStarted(t, underlying.started, first)
	ctx, cancel := writecontext.New(context.Background(), context.Background(), timeout)
	defer cancel()
	newDeadline, _ := ctx.Deadline()
	second := make(chan error, 1)
	go func() { second <- conn.WriteWithContext(ctx, []byte("test")) }()
	// Hold the gate for part of the write timeout of the second write. An
	// observing wrapper would hide the context from writecontext.Frame.
	time.Sleep(hold)
	released := time.Now()
	close(release)
	require.NoError(t, <-first)

	err := <-second
	require.ErrorIs(t, err, ErrWriteTimeout)
	var notSent *requestnotsent.Error
	if errors.As(err, &notSent) {
		// The test goroutine was delayed past the timeout of New, which ends
		// the wait for the gate; nothing else is checked then.
		t.Skipf("the gate was released after the timeout of New: %v", err)
	}
	deadlines := underlying.writeDeadlines()
	require.Len(t, deadlines, 1, "one deadline bounds the whole frame")
	require.True(t, deadlines[0].After(newDeadline))
	require.False(t, deadlines[0].Before(released.Add(timeout)))
	stream, writes := underlying.written()
	require.Equal(t, "firstte", stream)
	require.Equal(t, 2, writes, "the frame is not resumed after its write timeout")
	_, err = peer.Read(make([]byte, 1))
	require.ErrorIs(t, err, io.EOF)
}

// After the frame completion timeout closes the connection, a write that waits
// for the gate and a new write both fail with ErrConnectionIsClosed.
func TestConnStreamFrameTimeoutFailsPendingWrites(t *testing.T) {
	defer writecontext.SetFrameCompletionTimeout(writecontext.SetFrameCompletionTimeout(50 * time.Millisecond))
	underlying, _ := newFrameWriteConn(t, frameWriteStep{n: 2, block: true}, frameWriteStep{n: 1, block: true})
	conn := NewConn(underlying)
	defer conn.Close()
	req, cancelReq := context.WithCancel(context.Background())
	defer cancelReq()
	ctx, cancel := writecontext.New(req, context.Background(), 0)
	defer cancel()

	first := make(chan error, 1)
	go func() { first <- conn.WriteWithContext(ctx, []byte("test")) }()
	waitWriteStarted(t, underlying.started, first)
	pendingCtx := &observedContext{Context: context.Background(), waiting: make(chan struct{})}
	pending := make(chan error, 1)
	go func() { pending <- conn.WriteWithContext(pendingCtx, []byte("next")) }()
	<-pendingCtx.waiting
	cancelReq()

	require.ErrorIs(t, <-first, writecontext.ErrFrameTimeout)
	require.ErrorIs(t, <-pending, ErrConnectionIsClosed)
	require.ErrorIs(t, conn.WriteWithContext(context.Background(), []byte("new")), ErrConnectionIsClosed)
	stream, _ := underlying.written()
	require.Equal(t, completedPart, stream)
}
