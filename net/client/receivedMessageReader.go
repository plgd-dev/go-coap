package client

import (
	"sync"

	"github.com/plgd-dev/go-coap/v3/message"
	"github.com/plgd-dev/go-coap/v3/message/codes"
	"github.com/plgd-dev/go-coap/v3/message/pool"
	"github.com/plgd-dev/go-coap/v3/pkg/sync/atomic"
)

type ReceivedMessageReaderClient interface {
	Done() <-chan struct{}
	ProcessReceivedMessage(req *pool.Message)
}

// ObservationTokenChecker is implemented by clients that can tell whether a
// token belongs to an active observation. Such clients route every response for
// an active observation, including a final response without the Observe option
// (RFC 7641, Section 3.2), through the ordered Observe worker.
type ObservationTokenChecker interface {
	HasObservation(token message.Token) bool
}

type ReceivedMessageReader[C ReceivedMessageReaderClient] struct {
	queue        chan *pool.Message
	observeQueue chan *pool.Message
	cc           C

	private struct {
		mutex sync.Mutex
		// queueMutex keeps message routing ordered across replaced readers.
		queueMutex      sync.Mutex
		loopDone        chan struct{}
		readingMessages *atomic.Bool
	}
}

// NewReceivedMessageReader creates a new ReceivedMessageReader[C] instance.
func NewReceivedMessageReader[C ReceivedMessageReaderClient](cc C, queueSize int) *ReceivedMessageReader[C] {
	r := ReceivedMessageReader[C]{
		queue:        make(chan *pool.Message, queueSize),
		observeQueue: make(chan *pool.Message, max(queueSize, 1)),
		cc:           cc,
		private: struct {
			mutex           sync.Mutex
			queueMutex      sync.Mutex
			loopDone        chan struct{}
			readingMessages *atomic.Bool
		}{
			loopDone:        make(chan struct{}),
			readingMessages: atomic.NewBool(true),
		},
	}

	go r.loop(r.private.loopDone, r.private.readingMessages)
	go r.observeLoop()
	return &r
}

// C returns the channel to push received messages to.
func (r *ReceivedMessageReader[C]) C() chan<- *pool.Message {
	return r.queue
}

// The loop function continuously listens to messages. IT can be replaced with a new one by calling the TryToReplaceLoop function,
// ensuring that only one loop is reading from the queue at a time.
// The loopDone channel is used to signal when the loop should be closed.
// The readingMessages variable is used to indicate if the loop is currently reading from the queue.
// When the loop is not reading from the queue, it sets readingMessages to false, and when it starts reading again, it sets it to true.
// If the client is closed, the loop also closes.
func (r *ReceivedMessageReader[C]) loop(loopDone chan struct{}, readingMessages *atomic.Bool) {
	for {
		r.private.queueMutex.Lock()
		select {
		// if the loop is replaced, the old loop will be closed
		case <-loopDone:
			r.private.queueMutex.Unlock()
			return
		// process received message until the queue is empty
		case req := <-r.queue:
			if r.isObservationResponse(req) {
				select {
				case r.observeQueue <- req:
				case <-r.cc.Done():
					r.private.queueMutex.Unlock()
					return
				}
				r.private.queueMutex.Unlock()
				continue
			}
			r.private.queueMutex.Unlock()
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
			r.private.queueMutex.Unlock()
			return
		}
	}
}

func (r *ReceivedMessageReader[C]) isObservationResponse(req *pool.Message) bool {
	if !codes.IsResponseClassCode(req.Code()) {
		return false
	}
	if checker, ok := any(r.cc).(ObservationTokenChecker); ok {
		return checker.HasObservation(req.Token())
	}
	return req.HasOption(message.Observe)
}

// observeLoop serializes Observe responses while the replaceable reader remains
// available to process responses awaited by an Observe callback.
func (r *ReceivedMessageReader[C]) observeLoop() {
	for {
		select {
		case <-r.cc.Done():
			return
		case req := <-r.observeQueue:
			r.cc.ProcessReceivedMessage(req)
		}
	}
}

// TryToReplaceLoop function attempts to replace the loop with a new one,
// but only if the loop is not currently reading messages. If the loop is reading messages,
// the function returns immediately. If the loop is not reading messages, the current loop is closed,
// and new loopDone and readingMessages channels and variables are created.
func (r *ReceivedMessageReader[C]) TryToReplaceLoop() {
	r.private.mutex.Lock()
	if r.private.readingMessages.Load() {
		r.private.mutex.Unlock()
		return
	}
	defer r.private.mutex.Unlock()
	close(r.private.loopDone)
	loopDone := make(chan struct{})
	readingMessages := atomic.NewBool(true)
	r.private.loopDone = loopDone
	r.private.readingMessages = readingMessages
	go r.loop(loopDone, readingMessages)
}
