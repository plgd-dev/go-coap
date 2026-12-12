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

func TestConnStreamWriteTimeoutClosesConnection(t *testing.T) {
	for _, tt := range []struct {
		name         string
		steps        []frameWriteStep
		cancelFirst  bool
		wantInStream string
	}{
		{name: "before first byte", steps: []frameWriteStep{{block: true}}},
		{name: "mid-frame", steps: []frameWriteStep{{n: 2, block: true}}, wantInStream: "te"},
		{
			name:         "while completing a frame after its exchange ended",
			steps:        []frameWriteStep{{n: 2, block: true}, {n: 1, block: true}},
			cancelFirst:  true,
			wantInStream: "tes",
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			underlying, peer := newFrameWriteConn(t, tt.steps...)
			conn := NewConn(underlying)
			defer conn.Close()
			req, cancelReq := context.WithCancel(context.Background())
			defer cancelReq()
			// The fake blocks until the timeout moves the write deadline to
			// the past, so the length of the timeout only delays the test.
			ctx, cancel := writecontext.New(req, context.Background(), 50*time.Millisecond)
			defer cancel()

			done := make(chan error, 1)
			go func() { done <- conn.WriteWithContext(ctx, []byte("test")) }()
			if tt.cancelFirst {
				<-underlying.started
				cancelReq()
			}
			err := <-done
			require.ErrorIs(t, err, ErrWriteTimeout)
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
