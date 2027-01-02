package client

import (
	"context"
	"runtime"
	"sync"
	"sync/atomic"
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

// select picks among ready cases at random, so Push must check an already-done
// context or client before it offers the message to a queue with free capacity.
func TestReceivedMessageReaderPushRejectsDoneWithFreeQueue(t *testing.T) {
	cc := newReceivedMessageReaderTestClient()
	reader := NewReceivedMessageReader(cc, 1)
	canceled, cancel := context.WithCancel(context.Background())
	cancel()
	for range 64 {
		require.False(t, reader.Push(canceled, new(pool.Message)), "Push queued a message with a canceled context")
	}
	close(cc.done)
	for range 64 {
		require.False(t, reader.Push(context.Background(), new(pool.Message)), "Push queued a message for a closed client")
	}
	reader.StopAndWait()
	select {
	case req := <-cc.started:
		t.Fatalf("message %p was dispatched", req)
	case req := <-cc.released:
		t.Fatalf("message %p was queued", req)
	default:
	}
}

// StopAndWait waits for a handler run by RunHandler outside the reader loop,
// and RunHandler does not call f once dispatch has stopped.
func TestReceivedMessageReaderStopAndWaitWaitsForRunHandler(t *testing.T) {
	cc := newReceivedMessageReaderTestClient()
	reader := NewReceivedMessageReader(cc, 1)
	entered := make(chan struct{})
	release := make(chan struct{})
	ran := make(chan bool, 1)
	go func() {
		ran <- reader.RunHandler(func() {
			close(entered)
			<-release
		})
	}()
	<-entered
	stopped := make(chan struct{})
	go func() {
		reader.StopAndWait()
		close(stopped)
	}()
	<-reader.private.stopping
	select {
	case <-stopped:
		t.Fatal("StopAndWait returned while a handler run by RunHandler was active")
	case <-time.After(50 * time.Millisecond):
	}
	close(release)
	select {
	case <-stopped:
	case <-time.After(time.Second):
		t.Fatal("StopAndWait did not return after the handler finished")
	}
	require.True(t, <-ran)
	require.False(t, reader.RunHandler(func() { t.Error("RunHandler called f after dispatch stopped") }))
}

// StopAndThen called from a handler run by RunHandler must not block, and its
// callback must run only after that handler returns.
func TestReceivedMessageReaderStopAndThenFromRunHandler(t *testing.T) {
	cc := newReceivedMessageReaderTestClient()
	reader := NewReceivedMessageReader(cc, 1)
	called := make(chan struct{})
	stopReturned := make(chan struct{})
	release := make(chan struct{})
	ran := make(chan bool, 1)
	go func() {
		ran <- reader.RunHandler(func() {
			reader.StopAndThen(func() { close(called) })
			close(stopReturned)
			<-release
		})
	}()
	select {
	case <-stopReturned:
	case <-time.After(time.Second):
		t.Fatal("StopAndThen blocked in a handler run by RunHandler")
	}
	select {
	case <-called:
		t.Fatal("StopAndThen callback ran before the handler returned")
	case <-time.After(50 * time.Millisecond):
	}
	close(release)
	select {
	case <-called:
	case <-time.After(time.Second):
		t.Fatal("StopAndThen callback was not called after the handler returned")
	}
	require.True(t, <-ran)
}

// A handler run by RunHandler concurrently with StopAndWait either returns
// before StopAndWait returns or is not called at all. While handlers overlap,
// RunHandler keeps admitting them after the stop (one may wait for the next),
// so the callers stop calling it a bounded number of calls after StopAndWait
// is called, as callers that run handlers for received messages do.
func TestReceivedMessageReaderRunHandlerRacingStop(t *testing.T) {
	for i := range 50 {
		cc := newReceivedMessageReaderTestClient()
		reader := NewReceivedMessageReader(cc, 1)
		var stopping, stopped atomic.Bool
		var wg sync.WaitGroup
		start := make(chan struct{})
		for range 4 {
			wg.Add(1)
			go func() {
				defer wg.Done()
				<-start
				handler := func() {
					if stopped.Load() {
						t.Error("handler started after StopAndWait returned")
					}
					if i%2 == 0 {
						runtime.Gosched()
					} else {
						// Make the handlers overlap, so RunHandler admits them after
						// the stop until the callers stop calling it.
						time.Sleep(time.Millisecond)
					}
					if stopped.Load() {
						t.Error("handler still ran after StopAndWait returned")
					}
				}
				// Bound the calls made after StopAndWait was called, so that
				// StopAndWait can return, and those made after it returned, so a
				// RunHandler that ignores stop fails the test instead of spinning.
				for afterStopping, late := 0, 0; afterStopping < 100 && late < 10 && reader.RunHandler(handler); {
					if stopping.Load() {
						afterStopping++
					}
					if stopped.Load() {
						late++
					}
				}
			}()
		}
		close(start)
		runtime.Gosched()
		stopping.Store(true)
		reader.StopAndWait()
		stopped.Store(true)
		wg.Wait()
	}
}

// A ProcessReceivedMessage that hands its message to another goroutine and
// waits for the handler it runs there through RunHandler must not stall
// shutdown when dispatch stops in between: RunHandler still calls that handler
// while the loop that waits for it has not returned.
func TestReceivedMessageReaderStopAdmitsHandlerAwaitedByActiveLoop(t *testing.T) {
	cc := newReceivedMessageReaderTestClient()
	reader := NewReceivedMessageReader(cc, 1)
	resume := sync.OnceFunc(func() { close(cc.resume) })
	t.Cleanup(resume)
	require.True(t, reader.Push(context.Background(), new(pool.Message)))
	<-cc.started // the loop is in ProcessReceivedMessage, which waits for resume
	stopped := make(chan struct{})
	go func() {
		reader.StopAndWait()
		close(stopped)
	}()
	<-reader.private.stopping
	ran := make(chan bool, 1)
	go func() { ran <- reader.RunHandler(resume) }() // the handler the processor waits for
	select {
	case <-stopped:
	case <-time.After(time.Second):
		t.Fatal("StopAndWait did not return: the handler the active loop waits for was refused")
	}
	require.True(t, <-ran)
	require.False(t, reader.RunHandler(func() { t.Error("RunHandler called f after the reader loops returned") }))
}

// When no handler is active as dispatch stops, nothing can wait for a late
// handler, so RunHandler refuses it at once, also before the reader loops have
// returned. StopAndThen then calls f before it returns, and a late handler
// must not hold it up: the handler could wait for StopAndThen's caller, as
// Server.Stop called from a handler does.
func TestReceivedMessageReaderRunHandlerRefusedAfterIdleStop(t *testing.T) {
	cc := newReceivedMessageReaderTestClient()
	reader := NewReceivedMessageReader(cc, 1)
	reader.private.loops.Add(1) // a reader loop that has not returned yet
	drained, active := reader.stop()
	require.False(t, active)
	require.False(t, reader.RunHandler(func() { t.Error("RunHandler called f after dispatch stopped with no handler active") }))
	reader.private.loops.Done()
	select {
	case <-drained:
	case <-time.After(time.Second):
		t.Fatal("dispatch did not drain")
	}
}

func loopsExited[C ReceivedMessageReaderClient](r *ReceivedMessageReader[C]) bool {
	r.private.mutex.Lock()
	defer r.private.mutex.Unlock()
	return r.private.loopsExited
}

// A handler that RunHandler runs outside the reader loop, as on an
// asynchronous processor's worker, may be active as dispatch stops and wait for
// the handler of another message. The idle reader loops return at once, so
// RunHandler must still call that handler while the waiting one runs.
func TestReceivedMessageReaderStopAdmitsHandlerAwaitedByRunningHandler(t *testing.T) {
	cc := newReceivedMessageReaderTestClient()
	reader := NewReceivedMessageReader(cc, 1)
	awaited := make(chan struct{})
	release := sync.OnceFunc(func() { close(awaited) })
	t.Cleanup(release)
	entered := make(chan struct{})
	ran := make(chan bool, 1)
	go func() {
		ran <- reader.RunHandler(func() {
			close(entered)
			<-awaited
		})
	}()
	<-entered
	stopped := make(chan struct{})
	go func() {
		reader.StopAndWait()
		close(stopped)
	}()
	require.Eventually(t, func() bool { return loopsExited(reader) }, time.Second, time.Millisecond)
	require.True(t, reader.RunHandler(release), "the handler the running handler waits for was refused")
	select {
	case <-stopped:
	case <-time.After(time.Second):
		t.Fatal("StopAndWait did not return")
	}
	require.True(t, <-ran)
	require.False(t, reader.RunHandler(func() { t.Error("RunHandler called f after StopAndWait returned") }))
}

// A handler admitted after dispatch stopped may itself wait for the handler of
// a later message, also once the handlers that were active at that moment have
// returned: RunHandler must call that one too while the waiting one runs.
func TestReceivedMessageReaderStopAdmitsHandlerAwaitedByLateHandler(t *testing.T) {
	cc := newReceivedMessageReaderTestClient()
	reader := NewReceivedMessageReader(cc, 1)
	firstReleased := make(chan struct{})
	releaseFirst := sync.OnceFunc(func() { close(firstReleased) })
	t.Cleanup(releaseFirst)
	awaited := make(chan struct{})
	releaseLate := sync.OnceFunc(func() { close(awaited) })
	t.Cleanup(releaseLate)

	firstEntered := make(chan struct{})
	firstRan := make(chan bool, 1)
	go func() {
		firstRan <- reader.RunHandler(func() {
			close(firstEntered)
			<-firstReleased
		})
	}()
	<-firstEntered
	stopped := make(chan struct{})
	go func() {
		reader.StopAndWait()
		close(stopped)
	}()
	require.Eventually(t, func() bool { return loopsExited(reader) }, time.Second, time.Millisecond)

	lateEntered := make(chan struct{})
	lateRan := make(chan bool, 1)
	go func() {
		lateRan <- reader.RunHandler(func() {
			close(lateEntered)
			<-awaited // the handler of a later message
		})
	}()
	select {
	case <-lateEntered:
	case <-lateRan:
		require.FailNow(t, "a handler was refused while one that was active at stop runs")
	}
	releaseFirst()
	require.True(t, <-firstRan)
	require.True(t, reader.RunHandler(releaseLate), "the handler the late handler waits for was refused")
	select {
	case <-stopped:
	case <-time.After(time.Second):
		t.Fatal("StopAndWait did not return")
	}
	require.True(t, <-lateRan)
	require.False(t, reader.RunHandler(func() { t.Error("RunHandler called f after StopAndWait returned") }))
}

// A repeated StopAndThen must not wait inline while RunHandler may still admit
// a handler, also when none is active at that moment: an admitted handler
// could be waiting for its caller.
func TestReceivedMessageReaderRepeatedStopAndThenWhileHandlersMayBeAdmitted(t *testing.T) {
	cc := newReceivedMessageReaderTestClient()
	reader := NewReceivedMessageReader(cc, 1)
	reader.private.loops.Add(1) // a reader loop that has not returned yet
	loopReturned := sync.OnceFunc(reader.private.loops.Done)
	t.Cleanup(loopReturned)
	release := make(chan struct{})
	entered := make(chan struct{})
	ran := make(chan bool, 1)
	go func() {
		ran <- reader.RunHandler(func() {
			close(entered)
			<-release
		})
	}()
	<-entered
	reader.StopAndThen(func() {}) // a handler is active, so f is deferred
	close(release)
	require.True(t, <-ran)
	returned := make(chan struct{})
	called := make(chan struct{})
	go func() {
		reader.StopAndThen(func() { close(called) })
		close(returned)
	}()
	select {
	case <-returned:
	case <-time.After(time.Second):
		t.Fatal("a repeated StopAndThen waited inline although RunHandler may still admit a handler")
	}
	loopReturned()
	select {
	case <-called:
	case <-time.After(time.Second):
		t.Fatal("f was not called once dispatch drained")
	}
}

// TryPush never waits: it reports a full queue, and like Push it queues
// nothing for a done context, a closed client or a stopped reader.
func TestReceivedMessageReaderTryPush(t *testing.T) {
	cc := newReceivedMessageReaderTestClient()
	reader := NewReceivedMessageReader(cc, 1)
	active := new(pool.Message)
	queued, full := reader.TryPush(context.Background(), active)
	require.True(t, queued)
	require.False(t, full)
	require.Same(t, active, <-cc.started)
	waiting := new(pool.Message)
	queued, full = reader.TryPush(context.Background(), waiting)
	require.True(t, queued)
	require.False(t, full)

	queued, full = reader.TryPush(context.Background(), new(pool.Message))
	require.False(t, queued)
	require.True(t, full, "a full queue must be reported")

	canceled, cancel := context.WithCancel(context.Background())
	cancel()
	queued, full = reader.TryPush(canceled, new(pool.Message))
	require.False(t, queued)
	require.False(t, full)

	// Stop before the handler resumes, so the waiting message is released by
	// the shutdown and not handled.
	stopped := make(chan struct{})
	go func() {
		reader.StopAndWait()
		close(stopped)
	}()
	<-reader.private.stopping
	close(cc.resume)
	select {
	case <-stopped:
	case <-time.After(time.Second):
		t.Fatal("StopAndWait did not finish")
	}
	require.Same(t, waiting, <-cc.released)
	queued, full = reader.TryPush(context.Background(), new(pool.Message))
	require.False(t, queued)
	require.False(t, full)
}

// A handler that GoHandler starts counts as active from the moment GoHandler
// returns: the handler that started it may return, and stopping still waits
// for it. GoHandler does not start f once dispatch has stopped.
func TestReceivedMessageReaderStopWaitsForGoHandler(t *testing.T) {
	cc := newReceivedMessageReaderTestClient()
	reader := NewReceivedMessageReader(cc, 1)
	release := make(chan struct{})
	finished := make(chan struct{})
	require.True(t, reader.RunHandler(func() {
		require.True(t, reader.GoHandler(func() {
			<-release
			close(finished)
		}))
	}))
	called := make(chan struct{})
	// With no active handler, StopAndThen would call f before it returns.
	reader.StopAndThen(func() { close(called) })
	select {
	case <-called:
		t.Fatal("dispatch stopped while a handler started by GoHandler was active")
	default:
	}
	close(release)
	<-finished
	select {
	case <-called:
	case <-time.After(10 * time.Second):
		t.Fatal("StopAndThen callback was not called after the handler returned")
	}
	require.False(t, reader.GoHandler(func() { t.Error("GoHandler started f after dispatch stopped") }))
}

type waitingHandlerTestClient struct {
	done    chan struct{}
	reader  *ReceivedMessageReader[*waitingHandlerTestClient]
	started chan *pool.Message
	resume  chan struct{}
	handled atomic.Int32
}

func (c *waitingHandlerTestClient) Done() <-chan struct{} {
	return c.done
}

// ProcessReceivedMessage hands the reader over, as a handler does before it
// waits for a request slot, and waits until the test resumes it or the client
// is closed.
func (c *waitingHandlerTestClient) ProcessReceivedMessage(req *pool.Message) {
	afterWait := c.reader.HandOffBeforeWait()
	defer afterWait()
	c.started <- req
	select {
	case <-c.resume:
	case <-c.done:
	}
	c.handled.Add(1)
}

func (c *waitingHandlerTestClient) ReleaseMessage(*pool.Message) {}

func newWaitingHandlerTestClient(queueSize, numMessages int) *waitingHandlerTestClient {
	cc := &waitingHandlerTestClient{
		done:    make(chan struct{}),
		started: make(chan *pool.Message, numMessages),
		resume:  make(chan struct{}),
	}
	cc.reader = NewReceivedMessageReader(cc, queueSize)
	return cc
}

func (c *waitingHandlerTestClient) waitingHandOffs() int {
	c.reader.private.mutex.Lock()
	defer c.reader.private.mutex.Unlock()
	return c.reader.waitingHandOffs
}

// startWaitingHandlers pushes numMessages messages and returns once the
// handlers the bound admits (queueSize hand-offs and the handler that waits
// on the loop) have started, checking that no more start.
func startWaitingHandlers(t *testing.T, cc *waitingHandlerTestClient, queueSize, numMessages int) {
	t.Helper()
	go func() {
		for range numMessages {
			if !cc.reader.Push(context.Background(), new(pool.Message)) {
				return
			}
		}
	}()
	for range queueSize + 1 {
		select {
		case <-cc.started:
		case <-time.After(time.Second):
			t.Fatal("a waiting handler did not start")
		}
	}
	select {
	case <-cc.started:
		t.Fatal("more handlers started than the bound allows")
	case <-time.After(200 * time.Millisecond):
	}
	require.Equal(t, queueSize, cc.waitingHandOffs())
}

// At most queue size hand-offs by HandOffBeforeWait wait at once, however
// many messages arrive: the next handler waits on the loop, and the other
// messages wait in the queue until the waits end.
func TestReceivedMessageReaderBoundsHandOffsBeforeWait(t *testing.T) {
	const queueSize = 2
	const numMessages = 10
	cc := newWaitingHandlerTestClient(queueSize, numMessages)
	defer close(cc.done)
	startWaitingHandlers(t, cc, queueSize, numMessages)

	close(cc.resume)
	require.Eventually(t, func() bool {
		return cc.handled.Load() == numMessages
	}, time.Second, 10*time.Millisecond)
	// A handler counts as handled before its afterWait runs.
	cc.reader.StopAndWait()
	require.Equal(t, 0, cc.waitingHandOffs())
}

// Closing the client while handlers wait after a hand-off lets them return:
// the hand-offs are released and StopAndWait returns.
func TestReceivedMessageReaderCloseReleasesHandOffsBeforeWait(t *testing.T) {
	const queueSize = 2
	const numMessages = 10
	cc := newWaitingHandlerTestClient(queueSize, numMessages)
	startWaitingHandlers(t, cc, queueSize, numMessages)

	close(cc.done)
	stopped := make(chan struct{})
	go func() {
		cc.reader.StopAndWait()
		close(stopped)
	}()
	select {
	case <-stopped:
	case <-time.After(time.Second):
		t.Fatal("StopAndWait did not return")
	}
	require.GreaterOrEqual(t, cc.handled.Load(), int32(queueSize+1))
	require.Equal(t, 0, cc.waitingHandOffs())
}

type orderTestClient struct {
	done     chan struct{}
	reader   *ReceivedMessageReader[*orderTestClient]
	handOff  chan struct{}
	firstRun chan struct{}
	mutex    sync.Mutex
	active   int
	overlap  bool
	order    []uint16
}

func (c *orderTestClient) Done() <-chan struct{} {
	return c.done
}

func (c *orderTestClient) ProcessReceivedMessage(req *pool.Message) {
	if req.MessageID() == 0 {
		// The first handler hands the loop over and returns while the new
		// loop runs the next handler.
		c.reader.TryToReplaceLoop()
		<-c.handOff
		return
	}
	c.mutex.Lock()
	c.active++
	if c.active > 1 {
		c.overlap = true
	}
	c.order = append(c.order, uint16(req.MessageID()))
	c.mutex.Unlock()
	if req.MessageID() == 1 {
		close(c.firstRun)
		<-c.handOff
		// let the replaced loop see the queued messages
		time.Sleep(time.Millisecond)
	}
	c.mutex.Lock()
	c.active--
	c.mutex.Unlock()
}

func (c *orderTestClient) ReleaseMessage(*pool.Message) {}

// A loop replaced by TryToReplaceLoop returns once its handler returns, even
// with messages queued, so a single loop runs the handlers in order.
func TestReceivedMessageReaderReplacedLoopStopsReading(t *testing.T) {
	const numMessages = 8
	for range 50 {
		cc := &orderTestClient{
			done:     make(chan struct{}),
			handOff:  make(chan struct{}),
			firstRun: make(chan struct{}),
		}
		cc.reader = NewReceivedMessageReader(cc, numMessages)
		for i := range numMessages {
			m := pool.NewMessage(context.Background())
			m.SetMessageID(int32(i))
			require.True(t, cc.reader.Push(context.Background(), m))
			if i == 1 {
				<-cc.firstRun
			}
		}
		// Both the first handler and the second one return now; the queue
		// holds the other messages.
		close(cc.handOff)
		require.Eventually(t, func() bool {
			cc.mutex.Lock()
			defer cc.mutex.Unlock()
			return len(cc.order) == numMessages-1
		}, time.Second, time.Millisecond)
		cc.reader.StopAndWait()
		close(cc.done)
		require.False(t, cc.overlap, "handlers ran concurrently")
		for i, id := range cc.order {
			require.Equal(t, uint16(i+1), id)
		}
	}
}

// A message a loop has taken from the queue but not yet counted as an active
// handler still keeps the reader from being idle.
func TestReceivedMessageReaderIdleWhileDequeuing(t *testing.T) {
	cc := newReceivedMessageReaderTestClient()
	reader := NewReceivedMessageReader(cc, 1)
	dequeued := make(chan struct{})
	proceed := make(chan struct{})
	reader.afterDequeue = func() {
		close(dequeued)
		<-proceed
	}
	var proceedOnce sync.Once
	release := func() { proceedOnce.Do(func() { close(proceed) }) }
	defer func() {
		// Unblock a loop paused by a failed assertion before stopping.
		release()
		close(cc.resume)
		reader.StopAndWait()
	}()
	require.True(t, reader.Idle())

	require.True(t, reader.Push(context.Background(), new(pool.Message)))
	<-dequeued
	// The queue is empty and no handler is counted yet.
	require.Empty(t, reader.queue)
	require.Zero(t, reader.private.activeHandlers.Load())
	require.False(t, reader.Idle())

	release()
	<-cc.started
	require.False(t, reader.Idle())
	cc.resume <- struct{}{}
	require.Eventually(t, reader.Idle, time.Second, time.Millisecond)
}

// A message queued by TryPush keeps the reader from being idle like one queued
// by Push, also while a loop has taken it from the queue but not yet counted
// it as an active handler; one TryPush could not queue is not counted.
func TestReceivedMessageReaderIdleAfterTryPush(t *testing.T) {
	cc := newReceivedMessageReaderTestClient()
	reader := NewReceivedMessageReader(cc, 1)
	dequeued := make(chan struct{})
	proceed := make(chan struct{})
	var once sync.Once
	reader.afterDequeue = func() {
		once.Do(func() {
			close(dequeued)
			<-proceed
		})
	}
	var proceedOnce sync.Once
	release := func() { proceedOnce.Do(func() { close(proceed) }) }
	defer func() {
		// Unblock a loop paused by a failed assertion before stopping.
		release()
		close(cc.resume)
		reader.StopAndWait()
	}()

	queued, full := reader.TryPush(context.Background(), new(pool.Message))
	require.True(t, queued)
	require.False(t, full)
	<-dequeued
	require.Empty(t, reader.queue)
	require.Zero(t, reader.private.activeHandlers.Load())
	require.False(t, reader.Idle())

	// The queue has room for one more; a third does not fit.
	queued, _ = reader.TryPush(context.Background(), new(pool.Message))
	require.True(t, queued)
	queued, full = reader.TryPush(context.Background(), new(pool.Message))
	require.False(t, queued)
	require.True(t, full)
	require.Equal(t, int32(2), reader.private.queued.Load())

	release()
	<-cc.started
	cc.resume <- struct{}{}
	<-cc.started
	cc.resume <- struct{}{}
	require.Eventually(t, reader.Idle, time.Second, time.Millisecond)
}

// Handlers run by RunHandler or GoHandler keep the reader from being idle, and
// one started by GoHandler from a handler is counted before that handler
// stops being counted.
func TestReceivedMessageReaderIdleWithRunAndGoHandlers(t *testing.T) {
	cc := newReceivedMessageReaderTestClient()
	reader := NewReceivedMessageReader(cc, 1)
	defer func() {
		close(cc.resume)
		reader.StopAndWait()
	}()
	release := make(chan struct{})
	finished := make(chan struct{})
	require.True(t, reader.RunHandler(func() {
		require.False(t, reader.Idle())
		require.True(t, reader.GoHandler(func() {
			<-release
			close(finished)
		}))
	}))
	require.False(t, reader.Idle(), "a handler started by GoHandler is running")
	close(release)
	<-finished
	require.Eventually(t, reader.Idle, time.Second, time.Millisecond)
}

// Every message a loop or drain takes from the queue is counted as busy once
// and stops being counted once, whether it was queued by Push or sent on C
// directly and whether it was processed or released by stop, so the busy
// counter returns to zero and never drops below it.
func TestReceivedMessageReaderBusyBalanced(t *testing.T) {
	cc := newReceivedMessageReaderTestClient()
	reader := NewReceivedMessageReader(cc, 2)
	resumed := false
	defer func() {
		if !resumed {
			close(cc.resume)
		}
		reader.StopAndWait()
	}()

	reader.C() <- new(pool.Message)
	<-cc.started
	require.True(t, reader.Push(context.Background(), new(pool.Message)))
	cc.resume <- struct{}{}
	<-cc.started
	cc.resume <- struct{}{}
	require.Eventually(t, reader.Idle, time.Second, time.Millisecond)
	require.Zero(t, reader.private.busy.Load())
	require.Zero(t, reader.private.queued.Load())

	// One message is being processed, one was pushed and one sent on C: stop
	// releases the two queued ones without processing them.
	require.True(t, reader.Push(context.Background(), new(pool.Message)))
	<-cc.started
	require.True(t, reader.Push(context.Background(), new(pool.Message)))
	reader.C() <- new(pool.Message)
	stopped := make(chan struct{})
	go func() {
		reader.StopAndWait()
		close(stopped)
	}()
	<-reader.private.stopping
	close(cc.resume)
	resumed = true
	for range 2 {
		<-cc.released
	}
	<-stopped
	require.Zero(t, reader.private.busy.Load())
	require.Zero(t, reader.private.queued.Load())
	require.True(t, reader.Idle())
}

type handlerLimitTestClient struct {
	done    chan struct{}
	reader  *ReceivedMessageReader[*handlerLimitTestClient]
	reached chan bool
	release chan struct{}
}

func (c *handlerLimitTestClient) Done() <-chan struct{} {
	return c.done
}

func (c *handlerLimitTestClient) ProcessReceivedMessage(*pool.Message) {
	c.reached <- c.reader.HandlerLimitReached()
	c.reader.TryToReplaceLoop()
	<-c.release
}

func (c *handlerLimitTestClient) ReleaseMessage(*pool.Message) {}

// The handlers of replaced loops count for the limit until they return.
func TestReceivedMessageReaderHandlerLimit(t *testing.T) {
	const queueSize = 3
	cc := &handlerLimitTestClient{done: make(chan struct{}), reached: make(chan bool), release: make(chan struct{})}
	cc.reader = NewReceivedMessageReader(cc, queueSize)
	push := func() bool {
		require.True(t, cc.reader.Push(context.Background(), pool.NewMessage(context.Background())))
		return <-cc.reached
	}
	for n := range maxReplacedLoops + queueSize {
		require.False(t, push(), "handler %d", n)
	}
	require.True(t, push())
	for range 2 {
		cc.release <- struct{}{}
	}
	require.Eventually(t, func() bool { return !cc.reader.HandlerLimitReached() }, 5*time.Second, time.Millisecond)
	require.False(t, push())
	close(cc.release)
	require.Eventually(t, func() bool {
		cc.reader.private.mutex.Lock()
		defer cc.reader.private.mutex.Unlock()
		return cc.reader.liveLoops == 1
	}, 5*time.Second, time.Millisecond)
	cc.reader.StopAndWait()
	close(cc.done)
}

type exitingTestClient struct {
	done    chan struct{}
	entered chan struct{}
}

func (c *exitingTestClient) Done() <-chan struct{} {
	return c.done
}

func (c *exitingTestClient) ProcessReceivedMessage(*pool.Message) {
	c.entered <- struct{}{}
	runtime.Goexit()
}

func (c *exitingTestClient) ReleaseMessage(*pool.Message) {}

// A loop whose handler exited its goroutine does not count for the limit once
// another loop has replaced it.
func TestReceivedMessageReaderHandlerLimitAfterGoexit(t *testing.T) {
	cc := &exitingTestClient{done: make(chan struct{}), entered: make(chan struct{})}
	reader := NewReceivedMessageReader(cc, 1)
	liveLoops := func() int {
		reader.private.mutex.Lock()
		defer reader.private.mutex.Unlock()
		return reader.liveLoops
	}
	for range 3 {
		require.True(t, reader.Push(context.Background(), pool.NewMessage(context.Background())))
		<-cc.entered
		require.Eventually(t, func() bool { return liveLoops() == 0 }, 5*time.Second, time.Millisecond)
		reader.TryToReplaceLoop()
		require.Equal(t, 1, liveLoops())
	}
	reader.StopAndWait()
	close(cc.done)
}

type contextTestClient struct {
	*receivedMessageReaderTestClient
	ctx context.Context
}

func (c contextTestClient) Context() context.Context {
	return c.ctx
}

// A closing connection ends its context before Done is closed and dispatch is
// stopped. The messages queued by then are released and not processed.
func TestReceivedMessageReaderReleasesQueueAfterContextEnds(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	cc := contextTestClient{newReceivedMessageReaderTestClient(), ctx}
	reader := NewReceivedMessageReader(cc, 2)
	defer reader.StopAndWait()
	require.True(t, reader.Push(ctx, new(pool.Message)))
	<-cc.started
	queued := []*pool.Message{new(pool.Message), new(pool.Message)}
	for _, req := range queued {
		require.True(t, reader.Push(ctx, req))
	}

	cancel()
	close(cc.resume)
	for _, req := range queued {
		select {
		case released := <-cc.released:
			require.Same(t, req, released)
		case <-cc.started:
			require.FailNow(t, "a queued message was processed after the context ended")
		case <-time.After(time.Second):
			require.FailNow(t, "a queued message was not released")
		}
	}
	require.Eventually(t, reader.Idle, time.Second, time.Millisecond)
}
