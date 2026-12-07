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
	// The queued message is released before StopAndWait returns, so a close
	// callback run after it never races with queued messages.
	select {
	case released := <-cc.released:
		require.Same(t, queued, released)
	default:
		t.Fatal("StopAndWait returned before the queued message was released")
	}
}

// Concurrent StopAndWait calls all wait for the same drain: none returns while a
// handler is active, and the queued message is released exactly once.
func TestReceivedMessageReaderConcurrentStopAndWait(t *testing.T) {
	cc := newReceivedMessageReaderTestClient()
	reader := NewReceivedMessageReader(cc, 1)
	active := new(pool.Message)
	queued := new(pool.Message)
	require.True(t, reader.Push(context.Background(), active))
	require.Same(t, active, <-cc.started)
	require.True(t, reader.Push(context.Background(), queued))

	const callers = 4
	stopped := make(chan struct{}, callers)
	for range callers {
		go func() {
			reader.StopAndWait()
			stopped <- struct{}{}
		}()
	}
	<-reader.private.stopping
	select {
	case <-stopped:
		t.Fatal("StopAndWait returned before the active handler finished")
	case <-time.After(20 * time.Millisecond):
	}

	close(cc.resume)
	for range callers {
		select {
		case <-stopped:
		case <-time.After(time.Second):
			t.Fatal("StopAndWait did not finish")
		}
	}
	require.Same(t, queued, <-cc.released)
	select {
	case m := <-cc.released:
		t.Fatalf("message %p released twice", m)
	default:
	}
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

	// The queue is full and the handler is blocked: Push must return once ctx is
	// done, also when ctx is done before Push is called.
	canceled, cancelNow := context.WithCancel(context.Background())
	cancelNow()
	require.False(t, reader.Push(canceled, new(pool.Message)))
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
