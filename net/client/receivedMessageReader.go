package client

import (
	"sync"

	"github.com/plgd-dev/go-coap/v3/message/pool"
	"github.com/plgd-dev/go-coap/v3/pkg/sync/atomic"
)

type ReceivedMessageReaderClient interface {
	Done() <-chan struct{}
	ProcessReceivedMessage(req *pool.Message)
	ReleaseMessage(req *pool.Message)
}

type ReceivedMessageReader[C ReceivedMessageReaderClient] struct {
	queue chan *pool.Message
	cc    C

	private struct {
		mutex           sync.Mutex
		loopDone        chan struct{}
		readingMessages *atomic.Bool
		stopping        chan struct{}
		stopped         bool
		loops           sync.WaitGroup
		pushers         sync.WaitGroup
	}
}

// NewReceivedMessageReader creates a new ReceivedMessageReader[C] instance.
func NewReceivedMessageReader[C ReceivedMessageReaderClient](cc C, queueSize int) *ReceivedMessageReader[C] {
	r := ReceivedMessageReader[C]{
		queue: make(chan *pool.Message, queueSize),
		cc:    cc,
		private: struct {
			mutex           sync.Mutex
			loopDone        chan struct{}
			readingMessages *atomic.Bool
			stopping        chan struct{}
			stopped         bool
			loops           sync.WaitGroup
			pushers         sync.WaitGroup
		}{
			loopDone:        make(chan struct{}),
			readingMessages: atomic.NewBool(true),
			stopping:        make(chan struct{}),
		},
	}

	r.private.loops.Add(1)
	go r.loop(r.private.loopDone, r.private.readingMessages)
	return &r
}

// C returns the channel to push received messages to.
func (r *ReceivedMessageReader[C]) C() chan<- *pool.Message {
	return r.queue
}

// Push queues a received message unless shutdown has started.
func (r *ReceivedMessageReader[C]) Push(req *pool.Message) bool {
	r.private.mutex.Lock()
	if r.private.stopped {
		r.private.mutex.Unlock()
		return false
	}
	r.private.pushers.Add(1)
	r.private.mutex.Unlock()
	defer r.private.pushers.Done()

	select {
	case r.queue <- req:
		return true
	case <-r.private.stopping:
		return false
	case <-r.cc.Done():
		return false
	}
}

// The loop function continuously listens to messages. IT can be replaced with a new one by calling the TryToReplaceLoop function,
// ensuring that only one loop is reading from the queue at a time.
// The loopDone channel is used to signal when the loop should be closed.
// The readingMessages variable is used to indicate if the loop is currently reading from the queue.
// When the loop is not reading from the queue, it sets readingMessages to false, and when it starts reading again, it sets it to true.
// If the client is closed, the loop also closes.
func (r *ReceivedMessageReader[C]) loop(loopDone chan struct{}, readingMessages *atomic.Bool) {
	defer r.private.loops.Done()
	for {
		select {
		case <-r.private.stopping:
			return
		default:
		}
		select {
		// if the loop is replaced, the old loop will be closed
		case <-loopDone:
			return
		case <-r.private.stopping:
			return
		// process received message until the queue is empty
		case req := <-r.queue:
			select {
			case <-r.private.stopping:
				r.cc.ReleaseMessage(req)
				return
			default:
			}
			// This signalizes that the loop is not reading messages.
			readingMessages.Store(false)
			r.cc.ProcessReceivedMessage(req)
			// This signalizes that the loop is reading messages. We call mutex because we want to ensure that TryToReplaceLoop has ended and
			// loopDone is closed if it was replaced.
			r.private.mutex.Lock()
			readingMessages.Store(true)
			r.private.mutex.Unlock()
		// if the client is closed, the loop will be closed
		case <-r.cc.Done():
			return
		}
	}
}

// TryToReplaceLoop function attempts to replace the loop with a new one,
// but only if the loop is not currently reading messages. If the loop is reading messages,
// the function returns immediately. If the loop is not reading messages, the current loop is closed,
// and new loopDone and readingMessages channels and variables are created.
func (r *ReceivedMessageReader[C]) TryToReplaceLoop() {
	r.private.mutex.Lock()
	if r.private.stopped || r.private.readingMessages.Load() {
		r.private.mutex.Unlock()
		return
	}
	defer r.private.mutex.Unlock()
	close(r.private.loopDone)
	loopDone := make(chan struct{})
	readingMessages := atomic.NewBool(true)
	r.private.loopDone = loopDone
	r.private.readingMessages = readingMessages
	r.private.loops.Add(1)
	go r.loop(loopDone, readingMessages)
}

// StopAndWait stops message dispatch, waits for an active handler to return,
// and releases messages that were queued but not yet processed.
func (r *ReceivedMessageReader[C]) StopAndWait() {
	r.private.mutex.Lock()
	if !r.private.stopped {
		r.private.stopped = true
		close(r.private.stopping)
	}
	r.private.mutex.Unlock()

	r.private.pushers.Wait()
	r.private.loops.Wait()
	for {
		select {
		case req := <-r.queue:
			r.cc.ReleaseMessage(req)
		default:
			return
		}
	}
}
