package net

import (
	"context"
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
// through its deadline does, and then reports n bytes with a timeout.
type frameWriteStep struct {
	n       int
	block   bool
	onWrite func()
}

// frameWriteConn is a stream transport that records the bytes written to it.
// Writes without a scripted step write all data.
type frameWriteConn struct {
	net.Conn
	mu          sync.Mutex
	steps       []frameWriteStep
	stream      []byte
	writes      int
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
	var err error
	if step.block {
		c.started <- struct{}{}
		<-c.interrupted
		err = os.ErrDeadlineExceeded
	}
	n := min(step.n, len(data))
	c.mu.Lock()
	c.stream = append(c.stream, data[:n]...)
	c.mu.Unlock()
	return n, err
}

func (c *frameWriteConn) SetWriteDeadline(deadline time.Time) error {
	if !deadline.IsZero() && !deadline.After(time.Now()) {
		select {
		case c.interrupted <- struct{}{}:
		default:
		}
	}
	return nil
}

func (c *frameWriteConn) written() (string, int) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return string(c.stream), c.writes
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
	<-underlying.started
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
			if !tt.blockFirst {
				step.onWrite = func() {
					cancelReq()
					<-ctx.Done()
				}
			}
			underlying, _ := newFrameWriteConn(t, step)
			conn := NewConn(underlying)
			defer conn.Close()

			done := make(chan error, 1)
			go func() { done <- conn.WriteWithContext(ctx, []byte("test")) }()
			if tt.blockFirst {
				<-underlying.started
				cancelReq()
			}
			require.NoError(t, <-done)
			require.ErrorIs(t, writecontext.Error(ctx), context.Canceled)

			require.NoError(t, conn.WriteWithContext(context.Background(), []byte("next")))
			stream, _ := underlying.written()
			require.Equal(t, "testnext", stream)
		})
	}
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
		wantErr         error
		wantInStream    string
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
			closeCtx, closeSession := context.WithCancel(context.Background())
			defer closeSession()
			ctx, cancel := writecontext.New(req, closeCtx, tt.writeTimeout)
			defer cancel()

			done := make(chan error, 1)
			go func() { done <- conn.WriteWithContext(ctx, []byte("test")) }()
			if tt.cancelFirst {
				<-underlying.started
				cancelReq()
			}
			if tt.closeSession {
				<-underlying.started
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
