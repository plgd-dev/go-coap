package client

import (
	"context"
	"testing"
	"time"

	"github.com/plgd-dev/go-coap/v3/message/pool"
	"github.com/stretchr/testify/require"
)

type receivedMessageReaderTestClient struct {
	done     chan struct{}
	started  chan *pool.Message
	resume   chan struct{}
	released chan *pool.Message
}

func (c *receivedMessageReaderTestClient) Done() <-chan struct{} {
	return c.done
}

func (c *receivedMessageReaderTestClient) ProcessReceivedMessage(req *pool.Message) {
	c.started <- req
	<-c.resume
}

func (c *receivedMessageReaderTestClient) ReleaseMessage(req *pool.Message) {
	c.released <- req
}

func TestReceivedMessageReaderStopAndWait(t *testing.T) {
	cc := &receivedMessageReaderTestClient{
		done:     make(chan struct{}),
		started:  make(chan *pool.Message, 1),
		resume:   make(chan struct{}),
		released: make(chan *pool.Message, 1),
	}
	reader := NewReceivedMessageReader(cc, 1)
	active := new(pool.Message)
	queued := new(pool.Message)
	require.True(t, reader.Push(context.Background(), active))
	require.Same(t, active, <-cc.started)
	require.True(t, reader.Push(context.Background(), queued))

	stopped := make(chan struct{})
	go func() {
		reader.StopAndWait()
		close(stopped)
	}()
	<-reader.private.stopping
	select {
	case <-stopped:
		t.Fatal("StopAndWait returned before the active handler finished")
	default:
	}

	close(cc.resume)
	select {
	case <-stopped:
	case <-time.After(time.Second):
		t.Fatal("StopAndWait did not finish")
	}
	require.Same(t, queued, <-cc.released)
}

func newReceivedMessageReaderTestClient() *receivedMessageReaderTestClient {
	return &receivedMessageReaderTestClient{
		done:     make(chan struct{}),
		started:  make(chan *pool.Message, 1),
		resume:   make(chan struct{}),
		released: make(chan *pool.Message, 2),
	}
}

func TestReceivedMessageReaderPushStopsOnContextDone(t *testing.T) {
	cc := newReceivedMessageReaderTestClient()
	reader := NewReceivedMessageReader(cc, 1)
	defer func() {
		close(cc.resume)
		reader.StopAndWait()
	}()
	require.True(t, reader.Push(context.Background(), new(pool.Message)))
	<-cc.started
	require.True(t, reader.Push(context.Background(), new(pool.Message)))

	// The queue is full and the handler is blocked: Push must return once ctx is done.
	ctx, cancel := context.WithCancel(context.Background())
	pushed := make(chan bool, 1)
	go func() { pushed <- reader.Push(ctx, new(pool.Message)) }()
	cancel()
	select {
	case ok := <-pushed:
		require.False(t, ok)
	case <-time.After(time.Second):
		t.Fatal("Push did not return after its context was canceled")
	}
}

func TestReceivedMessageReaderStopAndThenFromHandler(t *testing.T) {
	cc := newReceivedMessageReaderTestClient()
	reader := NewReceivedMessageReader(cc, 1)
	active := new(pool.Message)
	queued := new(pool.Message)
	require.True(t, reader.Push(context.Background(), active))
	require.Same(t, active, <-cc.started)
	require.True(t, reader.Push(context.Background(), queued))

	// A handler is active, so StopAndThen must not block and must defer f.
	called := make(chan struct{})
	returned := make(chan struct{})
	go func() {
		reader.StopAndThen(func() { close(called) })
		close(returned)
	}()
	select {
	case <-returned:
	case <-time.After(time.Second):
		t.Fatal("StopAndThen blocked on an active handler")
	}
	select {
	case <-called:
		t.Fatal("StopAndThen callback ran before the active handler finished")
	default:
	}

	close(cc.resume)
	select {
	case <-called:
	case <-time.After(time.Second):
		t.Fatal("StopAndThen callback was not called")
	}
	require.Same(t, queued, <-cc.released)

	// Without an active handler a later caller runs f synchronously.
	var calledSync bool
	reader.StopAndThen(func() { calledSync = true })
	require.True(t, calledSync)
}
