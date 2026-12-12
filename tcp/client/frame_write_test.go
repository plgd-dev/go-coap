package client

import (
	"bytes"
	"context"
	"net"
	"os"
	"sync"
	"testing"
	"time"

	"github.com/plgd-dev/go-coap/v3/message"
	"github.com/plgd-dev/go-coap/v3/message/codes"
	"github.com/plgd-dev/go-coap/v3/message/pool"
	coapNet "github.com/plgd-dev/go-coap/v3/net"
	"github.com/plgd-dev/go-coap/v3/tcp/coder"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// stallFirstWriteConn writes the first 2 bytes of its first write to the
// stream, then blocks until the write deadline is moved to the past, as a
// write interrupted through its deadline does. Later writes pass through.
type stallFirstWriteConn struct {
	net.Conn
	once        sync.Once
	stalled     chan struct{}
	interrupted chan struct{}
}

func (c *stallFirstWriteConn) Write(data []byte) (int, error) {
	stall := false
	c.once.Do(func() { stall = true })
	if !stall {
		return c.Conn.Write(data)
	}
	n, err := c.Conn.Write(data[:2])
	if err != nil {
		return n, err
	}
	close(c.stalled)
	<-c.interrupted
	return n, os.ErrDeadlineExceeded
}

func (c *stallFirstWriteConn) SetWriteDeadline(deadline time.Time) error {
	if !deadline.IsZero() && !deadline.After(time.Now()) {
		select {
		case c.interrupted <- struct{}{}:
		default:
		}
	}
	return c.Conn.SetWriteDeadline(deadline)
}

// servePeer decodes the frames the client writes and answers each GET to
// /b with Content. It sends every decoded message to received.
func servePeer(t *testing.T, peer net.Conn, received chan<- message.Message) {
	var buf []byte
	read := make([]byte, 4096)
	for {
		n, err := peer.Read(read)
		if err != nil {
			return
		}
		buf = append(buf, read[:n]...)
		for {
			var header coder.MessageHeader
			if _, err := coder.DefaultCoder.DecodeHeader(buf, &header); err != nil || uint32(len(buf)) < header.MessageLength {
				break
			}
			m := message.Message{Options: make(message.Options, 0, 16)}
			_, err := coder.DefaultCoder.Decode(buf[:header.MessageLength], &m)
			if !assertNoError(t, err) {
				return
			}
			buf = buf[header.MessageLength:]
			received <- m
			if path, _ := m.Options.Path(); m.Code == codes.GET && path == "/b" {
				resp := message.Message{Code: codes.Content, Token: m.Token}
				data := make([]byte, 64)
				l, err := coder.DefaultCoder.Encode(resp, data)
				if !assertNoError(t, err) {
					return
				}
				if _, err := peer.Write(data[:l]); err != nil {
					return
				}
			}
		}
	}
}

func assertNoError(t *testing.T, err error) bool {
	if err != nil {
		t.Errorf("peer cannot decode a frame: %v", err)
		return false
	}
	return true
}

// An exchange canceled mid-frame completes its frame, so the stream stays in
// sync and another exchange on the connection still gets its response.
func TestExchangeCanceledMidFrameKeepsOtherExchanges(t *testing.T) {
	local, peer := net.Pipe()
	defer peer.Close()
	transport := &stallFirstWriteConn{Conn: local, stalled: make(chan struct{}), interrupted: make(chan struct{}, 1)}
	cfg := DefaultConfig
	cfg.DisableTCPSignalMessageCSM = true
	cfg.DisablePeerTCPSignalMessageCSMs = true
	cc := NewConnWithOpts(coapNet.NewConn(transport), &cfg)
	defer func() { _ = cc.Close() }()
	go func() { _ = cc.Run() }()
	received := make(chan message.Message, 4)
	go servePeer(t, peer, received)

	ctxA, cancelA := context.WithCancel(context.Background())
	defer cancelA()
	errA := make(chan error, 1)
	go func() {
		_, err := cc.Get(ctxA, "/a")
		errA <- err
	}()
	<-transport.stalled
	ctxB, cancelB := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancelB()
	respB := make(chan error, 1)
	go func() {
		resp, err := cc.Get(ctxB, "/b")
		if err == nil && resp.Code() != codes.Content {
			err = context.Canceled
		}
		respB <- err
	}()
	cancelA()

	require.ErrorIs(t, <-errA, context.Canceled)
	require.NoError(t, <-respB)
	for _, want := range []string{"/a", "/b"} {
		m := <-received
		path, err := m.Options.Path()
		require.NoError(t, err)
		require.Equal(t, want, path)
	}
	select {
	case <-cc.Done():
		t.Fatal("the connection was closed")
	default:
	}
}

// blockingWriteConn blocks every write until the connection closes.
type blockingWriteConn struct {
	net.Conn
	started chan struct{}
	once    sync.Once
	closed  chan struct{}
}

func (c *blockingWriteConn) Write([]byte) (int, error) {
	c.once.Do(func() { close(c.started) })
	<-c.closed
	return 0, net.ErrClosed
}

func (c *blockingWriteConn) Close() error {
	select {
	case <-c.closed:
	default:
		close(c.closed)
	}
	return c.Conn.Close()
}

func TestAsyncPingWithoutWriteTimeoutWhileWriterHoldsGate(t *testing.T) {
	timeout := pingWriteTimeout
	pingWriteTimeout = 100 * time.Millisecond
	defer func() { pingWriteTimeout = timeout }()
	local, peer := net.Pipe()
	defer peer.Close()
	transport := &blockingWriteConn{Conn: local, started: make(chan struct{}), closed: make(chan struct{})}
	cfg := DefaultConfig
	cfg.DisableTCPSignalMessageCSM = true
	cfg.WriteTimeout = 0
	cc := NewConnWithOpts(coapNet.NewConn(transport), &cfg)
	defer func() { _ = cc.Close() }()

	req := cc.AcquireMessage(context.Background())
	defer cc.ReleaseMessage(req)
	req.SetCode(codes.POST)
	req.SetToken(message.Token{1})
	req.SetBody(bytes.NewReader([]byte("held")))
	written := make(chan struct{})
	go func() {
		defer close(written)
		_ = cc.session.WriteMessage(req)
	}()
	// The held write ends only when its transport closes; it ends before req
	// is released.
	defer func() {
		_ = transport.Close()
		<-written
	}()
	<-transport.started

	done := make(chan error, 1)
	go func() {
		_, err := cc.AsyncPing(func() {})
		done <- err
	}()
	select {
	case err := <-done:
		require.ErrorIs(t, err, context.DeadlineExceeded)
		require.ErrorIs(t, err, coapNet.ErrWriteTimeout)
	case <-time.After(5 * time.Second):
		t.Fatal("a Ping waiting for a held write did not return")
	}
}

// countingConn counts the writes that reach the transport.
type countingConn struct {
	net.Conn
	mu     sync.Mutex
	writes int
}

func (c *countingConn) Write(data []byte) (int, error) {
	c.mu.Lock()
	c.writes++
	c.mu.Unlock()
	return c.Conn.Write(data)
}

func (c *countingConn) count() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.writes
}

// Writes that race the close of their session end without hanging, every frame
// the peer receives in full decodes, and no write reaches the transport once
// the session is closed.
func TestSessionWritesRaceClose(t *testing.T) {
	for range 100 {
		local, peer := net.Pipe()
		transport := &countingConn{Conn: local}
		session := NewSession(context.Background(), coapNet.NewConn(transport), 1024*1024, nil, true, true, nil, nil, 1024, pool.New(0, 0))
		received := make(chan message.Message, 8)
		peerDone := make(chan struct{})
		go func() {
			defer close(peerDone)
			servePeer(t, peer, received)
		}()
		write := func(path string) error {
			req := pool.NewMessage(context.Background())
			req.SetCode(codes.POST)
			req.SetToken(message.Token(path))
			if err := req.SetPath(path); err != nil {
				return err
			}
			req.SetBody(bytes.NewReader(bytes.Repeat([]byte{'x'}, 4096)))
			return session.WriteMessage(req)
		}
		var wg sync.WaitGroup
		for _, path := range []string{"/1", "/2"} {
			wg.Go(func() { _ = write(path) })
		}
		wg.Go(func() { assert.NoError(t, session.Close()) })
		finished := make(chan struct{})
		go func() {
			wg.Wait()
			close(finished)
		}()
		select {
		case <-finished:
		case <-time.After(5 * time.Second):
			t.Fatal("a write racing the session close did not return")
		}
		writes := transport.count()
		require.Error(t, write("/3"))
		require.Equal(t, writes, transport.count(), "a write reached the transport after the close")
		_ = peer.Close()
		<-peerDone
	}
}
