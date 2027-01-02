package client

import (
	"context"
	"sync"
	stdatomic "sync/atomic"

	"github.com/plgd-dev/go-coap/v3/message/pool"
	"github.com/plgd-dev/go-coap/v3/pkg/sync/atomic"
)

type ReceivedMessageReaderClient interface {
	Done() <-chan struct{}
	ProcessReceivedMessage(req *pool.Message)
	ReleaseMessage(req *pool.Message)
}

// maxReplacedLoops bounds the handlers that go on running after a new loop took
// over from theirs, besides those that wait for a slot of a request limit; see
// ReceivedMessageReader.HandlerLimitReached.
const maxReplacedLoops = 256

type ReceivedMessageReader[C ReceivedMessageReaderClient] struct {
	queue chan *pool.Message
	cc    C
	// maxWaitingHandOffs bounds waitingHandOffs.
	maxWaitingHandOffs int
	// waitingHandOffs counts the handlers that replaced the loop by
	// HandOffBeforeWait and still wait; guarded by private.mutex.
	waitingHandOffs int
	// liveLoops counts the loops that have not ended: the current one, and the
	// replaced ones whose handler still runs; guarded by private.mutex.
	liveLoops int
	// afterDequeue, if set, is called by a loop right after it has taken a
	// message from the queue; tests use it to pause the loop there.
	afterDequeue func()

	private struct {
		mutex           sync.Mutex
		loopDone        chan struct{}
		readingMessages *atomic.Bool
		stopping        chan struct{}
		stopped         bool
		activeAtStop    bool
		loopsExited     bool
		running         int // handlers RunHandler or GoHandler is running; guarded by mutex
		drained         chan struct{}
		activeHandlers  stdatomic.Int32
		// queued counts messages Push or TryPush is queuing or has queued that no loop
		// has yet taken from the queue.
		queued stdatomic.Int32
		// busy counts the work Idle sees: a message from the moment Push or
		// TryPush is called, or one sent on C from the moment a loop takes it,
		// until its handler has returned or it has been released, and each
		// handler run by RunHandler or GoHandler. Work started by a handler is
		// counted before the handler stops being counted, so busy never drops
		// to zero while work is in flight.
		busy     stdatomic.Int32
		loops    sync.WaitGroup
		pushers  sync.WaitGroup
		handlers sync.WaitGroup
	}
}

// NewReceivedMessageReader creates a new ReceivedMessageReader[C] instance.
func NewReceivedMessageReader[C ReceivedMessageReaderClient](cc C, queueSize int) *ReceivedMessageReader[C] {
	r := ReceivedMessageReader[C]{
		queue:              make(chan *pool.Message, queueSize),
		cc:                 cc,
		maxWaitingHandOffs: max(queueSize, 1),
		liveLoops:          1,
		private: struct {
			mutex           sync.Mutex
			loopDone        chan struct{}
			readingMessages *atomic.Bool
			stopping        chan struct{}
			stopped         bool
			activeAtStop    bool
			loopsExited     bool
			running         int
			drained         chan struct{}
			activeHandlers  stdatomic.Int32
			queued          stdatomic.Int32
			busy            stdatomic.Int32
			loops           sync.WaitGroup
			pushers         sync.WaitGroup
			handlers        sync.WaitGroup
		}{
			loopDone:        make(chan struct{}),
			readingMessages: atomic.NewBool(true),
			stopping:        make(chan struct{}),
			drained:         make(chan struct{}),
		},
	}

	r.private.loops.Add(1)
	go r.loop(r.private.loopDone, r.private.readingMessages)
	return &r
}

// Idle reports whether no handler is active and no received message waits to
// be dispatched. A message pushed by Push or TryPush counts from the moment it is
// called until its handler has returned or it has been released, and a handler
// run by RunHandler or GoHandler while it runs. All of them are kept in one
// counter, which a handler that starts more work does not let drop to zero in
// between, so a true answer means that the reader was idle when Idle read it.
// Idle is only best-effort for a message sent on the deprecated C: it is seen
// while in the queue and from the moment a loop counts it, and mixing C with
// Push can hide a message Push is still queuing. The answer may be stale as
// soon as it is returned.
func (r *ReceivedMessageReader[C]) Idle() bool {
	return r.private.busy.Load() == 0 && len(r.queue) == 0
}

// reserve counts a message Push or TryPush is about to queue.
func (r *ReceivedMessageReader[C]) reserve() {
	r.private.busy.Add(1)
	r.private.queued.Add(1)
}

// unreserve undoes reserve for a message that was not queued.
func (r *ReceivedMessageReader[C]) unreserve() {
	r.private.queued.Add(-1)
	r.private.busy.Add(-1)
}

// dequeued stops counting a message taken from the queue as queued. A message
// sent on C directly was not counted by reserve, so it starts counting as busy
// here.
func (r *ReceivedMessageReader[C]) dequeued() {
	for {
		n := r.private.queued.Load()
		if n <= 0 {
			r.private.busy.Add(1)
			return
		}
		if r.private.queued.CompareAndSwap(n, n-1) {
			return
		}
	}
}

// finished stops counting a message whose handler has returned or that was
// released after a loop took it from the queue.
func (r *ReceivedMessageReader[C]) finished() {
	r.private.busy.Add(-1)
}

// C returns the channel to push received messages to.
//
// Deprecated: Use Push or TryPush. Idle is only best-effort for a message
// sent on C: it is not counted between a loop taking it from the queue and
// counting it, and mixing C with Push can hide a message Push is still
// queuing.
func (r *ReceivedMessageReader[C]) C() chan<- *pool.Message {
	return r.queue
}

// QueueFull reports whether the queue of received messages is full, so that
// TryPush would fail.
func (r *ReceivedMessageReader[C]) QueueFull() bool {
	return len(r.queue) >= cap(r.queue)
}

// Push queues a received message unless shutdown has started, ctx is done or
// the client is closed. It returns false when the message was not queued; the
// caller keeps ownership of it then.
func (r *ReceivedMessageReader[C]) Push(ctx context.Context, req *pool.Message) bool {
	// select chooses among ready cases at random, so a free queue slot must not
	// win over a context or client that is already done.
	if ctx.Err() != nil {
		return false
	}
	select {
	case <-r.cc.Done():
		return false
	default:
	}
	r.private.mutex.Lock()
	if r.private.stopped {
		r.private.mutex.Unlock()
		return false
	}
	r.private.pushers.Add(1)
	r.reserve()
	r.private.mutex.Unlock()
	defer r.private.pushers.Done()

	select {
	case r.queue <- req:
		return true
	case <-r.private.stopping:
	case <-ctx.Done():
	case <-r.cc.Done():
	}
	r.unreserve()
	return false
}

// TryPush queues a received message like Push, but without waiting for a
// free queue slot. It reports whether the message was queued and, if it was
// not, whether that was because the queue was full; the caller keeps
// ownership of a message that was not queued.
func (r *ReceivedMessageReader[C]) TryPush(ctx context.Context, req *pool.Message) (queued, full bool) {
	if ctx.Err() != nil {
		return false, false
	}
	select {
	case <-r.cc.Done():
		return false, false
	default:
	}
	r.private.mutex.Lock()
	if r.private.stopped {
		r.private.mutex.Unlock()
		return false, false
	}
	r.private.pushers.Add(1)
	r.reserve()
	r.private.mutex.Unlock()
	defer r.private.pushers.Done()

	select {
	case r.queue <- req:
		return true, false
	default:
		r.unreserve()
		return false, true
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
	defer r.loopEnded()
	for {
		// A replaced loop must not read the queue again: select picks a ready
		// case at random, so with messages queued it could otherwise take one
		// while the new loop runs another, and run handlers out of order.
		select {
		case <-r.private.stopping:
			return
		case <-loopDone:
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
			if r.afterDequeue != nil {
				r.afterDequeue()
			}
			// Count the handler before checking stopping, so stop observes either
			// the active handler or a loop that will not start one.
			r.private.activeHandlers.Add(1)
			r.dequeued()
			if r.dispatchEnded() {
				r.private.activeHandlers.Add(-1)
				r.cc.ReleaseMessage(req)
				r.finished()
				continue
			}
			// This signalizes that the loop is not reading messages.
			readingMessages.Store(false)
			r.processReceivedMessage(req)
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

// loopEnded stops counting a loop. It counts also one that ends while it is the
// current one, as its handler exited its goroutine: that loop can still be
// replaced later.
func (r *ReceivedMessageReader[C]) loopEnded() {
	r.private.mutex.Lock()
	defer r.private.mutex.Unlock()
	r.liveLoops--
}

// HandlerLimitReached reports whether so many handlers run on replaced loops
// that no further one should start. Replacing the loop lets a handler wait for a
// message, but the handler then runs beside those of all later messages until
// it returns, also after its wait has ended: a peer could start any number of
// them. The loop itself is still replaced, as a handler that runs already
// could otherwise not get the message it waits for. The hand-offs of
// HandOffBeforeWait have their own bound, which is added to this one.
func (r *ReceivedMessageReader[C]) HandlerLimitReached() bool {
	r.private.mutex.Lock()
	defer r.private.mutex.Unlock()
	// One of the loops is the current one.
	return r.liveLoops > maxReplacedLoops+r.maxWaitingHandOffs
}

// dispatchEnded reports whether a message taken from the queue must be released
// instead of processed: dispatch has stopped, or the context of the client has
// ended. A closing connection ends its context first and stops dispatch later.
// A request processed in between would get no response, and the peer would send
// it again.
func (r *ReceivedMessageReader[C]) dispatchEnded() bool {
	select {
	case <-r.private.stopping:
		return true
	default:
	}
	cc, ok := any(r.cc).(interface{ Context() context.Context })
	return ok && cc.Context().Err() != nil
}

// processReceivedMessage runs the processor for req as an active handler. The
// handler stops being counted, first as active and then as busy, even if the
// processor exits its goroutine, so that stopping does not wait for it forever
// and Idle does not stay false.
func (r *ReceivedMessageReader[C]) processReceivedMessage(req *pool.Message) {
	defer r.finished()
	defer r.private.activeHandlers.Add(-1)
	r.cc.ProcessReceivedMessage(req)
}

// TryToReplaceLoop function attempts to replace the loop with a new one,
// but only if the loop is not currently reading messages. If the loop is reading messages,
// the function returns immediately. If the loop is not reading messages, the current loop is closed,
// and new loopDone and readingMessages channels and variables are created.
func (r *ReceivedMessageReader[C]) TryToReplaceLoop() {
	r.private.mutex.Lock()
	defer r.private.mutex.Unlock()
	r.replaceLoopLocked()
}

// HandOffBeforeWait is TryToReplaceLoop for a caller that is about to wait for
// something another received message may free, such as a slot of a request
// limit. The caller must call the returned afterWait once the wait ends.
//
// Such a wait has no bound of its own: a peer whose requests make handlers
// wait for a slot that is never freed could make every handler hand the loop
// over. So at most the queue size (at least one) of these hand-offs may be
// waiting at once. A hand-off counts from HandOffBeforeWait until its
// afterWait is called, that is while its caller waits, not while its handler
// runs, so more handlers than that may run on replaced loops. After a hand-off
// the waiting handler runs concurrently with the handlers of later messages,
// so handlers of the same connection may complete out of order.
//
// Beyond the bound the loop is not replaced and the caller waits on it, as it
// would without a hand-off: received messages, responses included, are not
// read until one of the waiting hand-offs ends. If the slots they wait for are
// never freed, that happens only when the context of one of their waits ends
// or the connection closes, so a handler that waits with a context without
// a deadline, such as the connection's context, can stall the connection until
// it closes.
//
// The bound covers only these hand-offs: TryToReplaceLoop, which requests call
// once sent, is not bounded here (see HandlerLimitReached). HandOffBeforeWait
// cannot tell whether the caller runs on the loop, so a caller on another
// goroutine may replace a busy loop too; the bound applies to it as well.
func (r *ReceivedMessageReader[C]) HandOffBeforeWait() (afterWait func()) {
	r.private.mutex.Lock()
	defer r.private.mutex.Unlock()
	if r.waitingHandOffs >= r.maxWaitingHandOffs || !r.replaceLoopLocked() {
		return func() {
			// The reader was not handed over, so there is nothing to undo.
		}
	}
	r.waitingHandOffs++
	var once sync.Once
	return func() {
		once.Do(func() {
			r.private.mutex.Lock()
			defer r.private.mutex.Unlock()
			r.waitingHandOffs--
		})
	}
}

// replaceLoopLocked replaces a loop that is not reading messages and reports
// whether it did. The caller holds private.mutex.
func (r *ReceivedMessageReader[C]) replaceLoopLocked() bool {
	if r.private.stopped || r.private.readingMessages.Load() {
		return false
	}
	close(r.private.loopDone)
	loopDone := make(chan struct{})
	readingMessages := atomic.NewBool(true)
	r.private.loopDone = loopDone
	r.private.readingMessages = readingMessages
	r.liveLoops++
	r.private.loops.Add(1)
	go r.loop(loopDone, readingMessages)
	return true
}

// RunHandler calls f and reports whether it called f. Use it for handlers and
// callbacks that run for received messages outside the reader loop: f counts as
// an active handler, so StopAndWait and StopAndThen wait for it to return, and
// StopAndThen may be called from f.
//
// Once dispatch has stopped, RunHandler returns false without calling f if no
// handler was active at that moment. Otherwise it still calls f while a reader
// loop has not returned or another f is running, because that handler may be
// waiting for f, as a ProcessReceivedMessage or a handler that waits for a
// handler it handed to another goroutine does. Once neither is left, no handler
// can start again, so RunHandler refuses for good. So while handlers run by
// RunHandler keep overlapping, shutdown waits for them: run it for work that
// a received message started, not in a loop that keeps calling it.
func (r *ReceivedMessageReader[C]) RunHandler(f func()) bool {
	if !r.admitHandler() {
		return false
	}
	defer r.handlerDone()
	f()
	return true
}

// GoHandler starts f in a new goroutine as a handler run by RunHandler, and
// reports whether it started f. f is counted before GoHandler returns, so a
// handler can hand the rest of its work over to f and return: StopAndWait and
// StopAndThen wait for f as they wait for the handler. Once dispatch has
// stopped, GoHandler refuses as RunHandler does.
func (r *ReceivedMessageReader[C]) GoHandler(f func()) bool {
	if !r.admitHandler() {
		return false
	}
	go func() {
		defer r.handlerDone()
		f()
	}()
	return true
}

// admitHandler counts a handler run by RunHandler or GoHandler, unless dispatch
// has stopped and no handler that may wait for it is left. It reports whether
// it counted the handler; the caller then calls handlerDone once it returns.
func (r *ReceivedMessageReader[C]) admitHandler() bool {
	r.private.mutex.Lock()
	defer r.private.mutex.Unlock()
	if r.private.stopped && !r.admitsLateHandlers() {
		return false
	}
	r.private.activeHandlers.Add(1)
	r.private.busy.Add(1)
	r.private.running++
	r.private.handlers.Add(1)
	return true
}

func (r *ReceivedMessageReader[C]) handlerDone() {
	r.private.activeHandlers.Add(-1)
	r.private.busy.Add(-1)
	// running drops before handlers.Done, so a RunHandler that sees it above
	// zero adds to a handlers counter that is above zero too.
	r.private.mutex.Lock()
	r.private.running--
	r.private.mutex.Unlock()
	r.private.handlers.Done()
}

// admitsLateHandlers reports whether RunHandler still calls f although dispatch
// has stopped. The caller holds the mutex.
func (r *ReceivedMessageReader[C]) admitsLateHandlers() bool {
	return r.private.activeAtStop && (!r.private.loopsExited || r.private.running > 0)
}

// stop stops message dispatch. It returns a channel that is closed once every
// active handler, including those run by RunHandler, has returned and queued
// messages have been released, and reports whether a handler was active when
// dispatch stopped (on later calls: whether one is active or may still be
// admitted).
func (r *ReceivedMessageReader[C]) stop() (<-chan struct{}, bool) {
	r.private.mutex.Lock()
	defer r.private.mutex.Unlock()
	if !r.private.stopped {
		r.private.stopped = true
		close(r.private.stopping)
		// A loop counts its handler before it checks stopping, so when none is
		// active now, no loop dispatches again and none waits for RunHandler.
		// RunHandler then refuses at once, which keeps StopAndThen, which runs
		// f before returning in that case, from waiting for a late handler.
		r.private.activeAtStop = r.private.activeHandlers.Load() > 0
		go r.drain()
		return r.private.drained, r.private.activeAtStop
	}
	// A handler RunHandler may still admit could be waiting for the caller, as
	// an active one could.
	return r.private.drained, r.private.activeHandlers.Load() > 0 || r.admitsLateHandlers()
}

func (r *ReceivedMessageReader[C]) drain() {
	defer close(r.private.drained)
	r.private.pushers.Wait()
	r.private.loops.Wait()
	// No loop is left to wait for a handler. Setting loopsExited under the mutex
	// orders every handlers.Add made so far before the Wait below; from now on
	// RunHandler adds only while another f runs, so never to a zero counter.
	r.private.mutex.Lock()
	r.private.loopsExited = true
	r.private.mutex.Unlock()
	r.private.handlers.Wait()
	for {
		select {
		case req := <-r.queue:
			r.dequeued()
			r.cc.ReleaseMessage(req)
			r.finished()
		default:
			return
		}
	}
}

// StopAndWait stops message dispatch, waits for active handlers, including
// those run by RunHandler, to return, and releases messages that were queued
// but not yet processed. It must not be called from a handler.
func (r *ReceivedMessageReader[C]) StopAndWait() {
	drained, _ := r.stop()
	<-drained
}

// StopAndThen stops message dispatch and calls f once active handlers,
// including those run by RunHandler, have returned and queued messages have
// been released. When no handler is active and RunHandler admits none any
// more, f is called before StopAndThen returns; otherwise it is called from a
// new goroutine, so StopAndThen may be called from a handler. Because f may
// run in the calling goroutine, it must not wait for anything the caller holds.
func (r *ReceivedMessageReader[C]) StopAndThen(f func()) {
	drained, active := r.stop()
	if !active {
		<-drained
		f()
		return
	}
	go func() {
		<-drained
		f()
	}()
}
