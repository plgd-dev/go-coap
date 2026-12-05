package client

import (
	"bytes"
	"context"
	"sync"
	"testing"
	"time"

	"github.com/plgd-dev/go-coap/v3/message"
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

type receivedMessageReaderObservationTestClient struct {
	receivedMessageReaderTestClient
	observed message.Token
}

func (c *receivedMessageReaderObservationTestClient) HasObservation(token message.Token) bool {
	return bytes.Equal(token, c.observed)
}

func TestReceivedMessageReaderOrdersFinalObserveResponse(t *testing.T) {
	const timeout = time.Second
	observed := message.Token("obs")
	releaseFirst := make(chan struct{})
	var releaseOnce sync.Once
	done := make(chan struct{})
	var reader *ReceivedMessageReader[*receivedMessageReaderObservationTestClient]

	firstStarted := make(chan struct{})
	finalStarted := make(chan struct{})
	otherProcessed := make(chan struct{})
	cc := &receivedMessageReaderObservationTestClient{
		receivedMessageReaderTestClient: receivedMessageReaderTestClient{
			done: done,
			process: func(req *pool.Message) {
				switch req.Sequence() {
				case 1:
					close(firstStarted)
					reader.TryToReplaceLoop()
					<-releaseFirst
				case 2:
					close(finalStarted)
				case 3:
					close(otherProcessed)
				}
			},
		},
		observed: observed,
	}
	reader = NewReceivedMessageReader(cc, 4)
	t.Cleanup(func() {
		releaseOnce.Do(func() { close(releaseFirst) })
		close(done)
	})

	send := func(sequence uint64, token message.Token, observe bool) {
		req := pool.NewMessage(context.Background())
		req.SetCode(codes.Content)
		req.SetToken(token)
		req.SetSequence(sequence)
		if observe {
			req.SetObserve(2)
		}
		reader.C() <- req
	}

	send(1, observed, true)
	select {
	case <-firstStarted:
	case <-time.After(timeout):
		t.Fatal("Observe notification was not processed")
	}

	// A final response without the Observe option ends the observation and
	// must not run alongside the earlier notification callback.
	send(2, observed, false)
	require.Eventually(t, func() bool {
		return len(reader.observeQueue) == 1
	}, timeout, time.Millisecond, "final response was not queued for the Observe worker")
	// A response for another token is processed even with the Observe option.
	send(3, message.Token("other"), true)
	select {
	case <-otherProcessed:
	case <-time.After(timeout):
		t.Fatal("response for another token was blocked by the Observe callback")
	}
	select {
	case <-finalStarted:
		t.Fatal("final response was processed before the notification callback completed")
	default:
	}

	releaseOnce.Do(func() { close(releaseFirst) })
	select {
	case <-finalStarted:
	case <-time.After(timeout):
		t.Fatal("final response was not processed after the notification callback completed")
	}
}

func TestReceivedMessageReaderReleasesQueueLockOnClose(t *testing.T) {
	done := make(chan struct{})
	cc := &receivedMessageReaderTestClient{
		done:    done,
		process: func(*pool.Message) {},
	}
	reader := NewReceivedMessageReader(cc, 1)
	// Wait until the loop is blocked in select while holding the queue lock.
	require.Eventually(t, func() bool {
		if reader.private.queueMutex.TryLock() {
			reader.private.queueMutex.Unlock()
			return false
		}
		return true
	}, time.Second, time.Millisecond)
	close(done)
	require.Eventually(t, func() bool {
		if reader.private.queueMutex.TryLock() {
			reader.private.queueMutex.Unlock()
			return true
		}
		return false
	}, time.Second, time.Millisecond, "loop returned on close without releasing the queue lock")
}
