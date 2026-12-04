package client

import (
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
	require.True(t, reader.Push(active))
	require.Same(t, active, <-cc.started)
	require.True(t, reader.Push(queued))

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
