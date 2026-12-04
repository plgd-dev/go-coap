package client

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/plgd-dev/go-coap/v3/message/codes"
	"github.com/plgd-dev/go-coap/v3/message/pool"
	"github.com/stretchr/testify/require"
)

type receivedMessageReaderTestClient struct {
	done    chan struct{}
	process func(*pool.Message)
}

func (c *receivedMessageReaderTestClient) Done() <-chan struct{} {
	return c.done
}

func (c *receivedMessageReaderTestClient) ProcessReceivedMessage(req *pool.Message) {
	c.process(req)
}

func TestReceivedMessageReaderKeepsObserveCallbacksOrdered(t *testing.T) {
	const timeout = time.Second
	releaseFirst := make(chan struct{})
	var releaseOnce sync.Once
	done := make(chan struct{})
	var reader *ReceivedMessageReader[*receivedMessageReaderTestClient]

	firstStarted := make(chan struct{})
	secondStarted := make(chan struct{})
	normalProcessed := make(chan struct{})
	cc := &receivedMessageReaderTestClient{
		done: done,
		process: func(req *pool.Message) {
			switch req.Sequence() {
			case 1:
				close(firstStarted)
				reader.TryToReplaceLoop()
				<-releaseFirst
			case 2:
				close(secondStarted)
			case 3:
				close(normalProcessed)
			}
		},
	}
	reader = NewReceivedMessageReader(cc, 4)
	t.Cleanup(func() {
		releaseOnce.Do(func() { close(releaseFirst) })
		close(done)
	})

	send := func(sequence uint64, observe bool) {
		req := pool.NewMessage(context.Background())
		req.SetCode(codes.Content)
		req.SetSequence(sequence)
		if observe {
			req.SetObserve(0)
		}
		reader.C() <- req
	}

	send(1, true)
	select {
	case <-firstStarted:
	case <-time.After(timeout):
		t.Fatal("first Observe message was not processed")
	}

	send(2, true)
	require.Eventually(t, func() bool {
		return len(reader.observeQueue) == 1
	}, timeout, time.Millisecond, "second Observe message was not queued")
	send(3, false)

	select {
	case <-normalProcessed:
	case <-time.After(timeout):
		t.Fatal("non-Observe response was blocked by the Observe callback")
	}
	select {
	case <-secondStarted:
		t.Fatal("second Observe callback started before the first completed")
	default:
	}

	releaseOnce.Do(func() { close(releaseFirst) })
	select {
	case <-secondStarted:
	case <-time.After(timeout):
		t.Fatal("second Observe message was not processed after the first completed")
	}
}
