package observation

import (
	"context"
	"errors"
	"io"
	"sync"
	"testing"
	"time"

	"github.com/plgd-dev/go-coap/v3/message"
	"github.com/plgd-dev/go-coap/v3/message/codes"
	"github.com/plgd-dev/go-coap/v3/message/pool"
	"github.com/plgd-dev/go-coap/v3/net/oscore"
	"github.com/stretchr/testify/require"
)

// countingClient counts the messages it releases.
type countingClient struct {
	ownershipClient
	ctx      context.Context
	mutex    sync.Mutex
	releases int
}

func (c *countingClient) Context() context.Context {
	if c.ctx != nil {
		return c.ctx
	}
	return context.Background()
}

func (c *countingClient) ReleaseMessage(msg *pool.Message) {
	c.mutex.Lock()
	c.releases++
	c.mutex.Unlock()
	c.ownershipClient.ReleaseMessage(msg)
}

func (c *countingClient) released() int {
	c.mutex.Lock()
	defer c.mutex.Unlock()
	return c.releases
}

type callbackOrderTest struct {
	cc       *countingClient
	handler  *Handler[*countingClient]
	token    message.Token
	started  chan *pool.Message
	resume   chan struct{}
	observed *Observation[*countingClient]
}

func newCallbackOrderTest(t *testing.T) *callbackOrderTest {
	cc := new(countingClient)
	tt := &callbackOrderTest{
		cc:      cc,
		handler: NewHandler(cc, nil, nil),
		token:   message.Token("observe"),
		started: make(chan *pool.Message, 4),
		resume:  make(chan struct{}, 4),
	}
	tt.observed = newObservation(message.Message{Code: codes.GET, Token: tt.token}, tt.handler,
		func(r *pool.Message) {
			tt.started <- r
			<-tt.resume
		}, make(chan respObservationMessage, 1))
	_, loaded := tt.handler.observations.LoadOrStore(string(tt.token), tt.observed)
	require.False(t, loaded)
	return tt
}

func (tt *callbackOrderTest) response(observe int64) *pool.Message {
	r := pool.NewMessage(context.Background())
	r.SetCode(codes.Content)
	r.SetToken(tt.token)
	if observe >= 0 {
		r.SetObserve(uint32(observe))
	}
	return r
}

func (tt *callbackOrderTest) next(t *testing.T) *pool.Message {
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	select {
	case r := <-tt.started:
		return r
	case <-ctx.Done():
		require.FailNow(t, "callback was not called")
		return nil
	}
}

func requireObserve(t *testing.T, want uint32, r *pool.Message) {
	got, err := r.Observe()
	require.NoError(t, err)
	require.Equal(t, want, got)
}

// A notification kept while a callback runs keeps what the transport recorded
// on its receipt.
func TestKeptNotificationKeepsTransportState(t *testing.T) {
	tt := newCallbackOrderTest(t)
	done := make(chan bool, 1)
	go func() { done <- tt.handler.HandleNotification(tt.response(1)) }()
	requireObserve(t, 1, tt.next(t))

	refreshed := tt.response(2)
	refreshed.SetMatchedByMessageID(true)
	refreshed.SetAnswersRegistration(true)
	require.True(t, tt.handler.HandleNotification(refreshed))
	tt.resume <- struct{}{}
	kept := tt.next(t)
	require.True(t, kept.MatchedByMessageID())
	require.True(t, kept.AnswersRegistration())
	tt.resume <- struct{}{}
	require.True(t, <-done)
}

// A notification that arrives while a callback runs returns at once; the
// newest one is delivered by the goroutine running the callback once it
// returns, and an older one accepted later is rejected.
func TestNotificationDuringCallbackIsDeliveredAfterIt(t *testing.T) {
	tt := newCallbackOrderTest(t)
	first := tt.response(1)
	done := make(chan bool, 1)
	go func() { done <- tt.handler.HandleNotification(first) }()
	requireObserve(t, 1, tt.next(t))

	superseded := tt.response(2)
	require.True(t, tt.handler.HandleNotification(superseded), "the notification must not wait for the callback")
	require.False(t, superseded.IsHijacked(), "the transport keeps ownership of a kept notification")
	newest := tt.response(4)
	require.True(t, tt.handler.HandleNotification(newest))
	require.Equal(t, 1, tt.cc.released(), "the copy of a superseded notification must be released")
	stale := tt.response(3)
	require.True(t, tt.handler.HandleNotification(stale))
	require.Equal(t, 1, tt.cc.released(), "a notification older than an accepted one must be rejected")
	select {
	case r := <-tt.started:
		require.FailNow(t, "callbacks overlapped", "observe=%v", r)
	default:
	}

	tt.resume <- struct{}{}
	requireObserve(t, 4, tt.next(t))
	select {
	case <-done:
		require.FailNow(t, "the first dispatch returned before delivering the kept notification")
	default:
	}
	tt.resume <- struct{}{}
	require.True(t, <-done)
	require.Equal(t, 2, tt.cc.released(), "the delivered copy must be released after its callback")
	select {
	case r := <-tt.started:
		require.FailNow(t, "a superseded notification was delivered", "observe=%v", r)
	default:
	}
}

// A response that ends the observation while a callback runs ends it at once,
// and its callback follows the running one.
func TestFinalResponseDuringCallbackIsDeliveredLast(t *testing.T) {
	tt := newCallbackOrderTest(t)
	done := make(chan bool, 1)
	go func() { done <- tt.handler.HandleNotification(tt.response(1)) }()
	requireObserve(t, 1, tt.next(t))

	require.True(t, tt.handler.HandleNotification(tt.response(2)))
	final := tt.response(-1)
	require.True(t, tt.handler.HandleNotification(final))
	require.True(t, tt.observed.Canceled())
	require.False(t, tt.handler.HandleNotification(tt.response(3)), "the observation has ended")

	tt.resume <- struct{}{}
	r := tt.next(t)
	require.False(t, r.HasOption(message.Observe))
	require.Equal(t, final.Code(), r.Code())
	tt.resume <- struct{}{}
	require.True(t, <-done)
}

// A response that ends the observation ends it before its own callback runs,
// so a notification that arrives while that callback blocks is not accepted.
func TestFinalResponseEndsObservationBeforeItsCallback(t *testing.T) {
	tt := newCallbackOrderTest(t)
	final := tt.response(-1)
	done := make(chan bool, 1)
	go func() { done <- tt.handler.HandleNotification(final) }()
	require.Same(t, final, tt.next(t))
	require.True(t, tt.observed.Canceled())

	late := tt.response(2)
	require.False(t, tt.handler.HandleNotification(late), "the observation has ended")
	// A dispatch admitted before the cleanup is refused as well.
	require.False(t, tt.observed.handle(late))
	tt.resume <- struct{}{}
	require.True(t, <-done)
	select {
	case r := <-tt.started:
		require.FailNow(t, "a notification after the final response was delivered", "observe=%v", r)
	default:
	}
}

// A kept notification is dropped once the observation is canceled before the
// running callback returns.
func TestCanceledObservationDropsKeptNotification(t *testing.T) {
	tt := newCallbackOrderTest(t)
	done := make(chan bool, 1)
	go func() { done <- tt.handler.HandleNotification(tt.response(1)) }()
	requireObserve(t, 1, tt.next(t))
	require.True(t, tt.handler.HandleNotification(tt.response(2)))
	require.True(t, tt.handler.ForgetObservation(tt.token))

	// Two resumes, so a wrongly delivered notification does not block.
	tt.resume <- struct{}{}
	tt.resume <- struct{}{}
	require.True(t, <-done)
	require.Equal(t, 1, tt.cc.released(), "the dropped copy must be released")
	select {
	case r := <-tt.started:
		require.FailNow(t, "a notification kept before the cancellation was delivered", "observe=%v", r)
	default:
	}
}

// An error response that failed OSCORE verification does not replace a kept
// notification.
func TestUnprotectedErrorDoesNotReplaceKeptNotification(t *testing.T) {
	tt := newCallbackOrderTest(t)
	done := make(chan bool, 1)
	go func() { done <- tt.handler.HandleNotification(tt.response(1)) }()
	requireObserve(t, 1, tt.next(t))
	require.True(t, tt.handler.HandleNotification(tt.response(2)))
	unprotected := tt.response(-1)
	unprotected.SetCode(codes.Unauthorized)
	unprotected.SetContext(oscore.ContextWithUnprotectedProcessingError(unprotected.Context()))
	require.True(t, tt.handler.HandleNotification(unprotected))
	require.False(t, tt.observed.Canceled())

	tt.resume <- struct{}{}
	requireObserve(t, 2, tt.next(t))
	tt.resume <- struct{}{}
	require.True(t, <-done)
}

// A kept notification is dropped once the connection is closed.
func TestClosedConnectionDropsKeptNotification(t *testing.T) {
	tt := newCallbackOrderTest(t)
	ctx, cancel := context.WithCancel(context.Background())
	tt.cc.ctx = ctx
	done := make(chan bool, 1)
	go func() { done <- tt.handler.HandleNotification(tt.response(1)) }()
	requireObserve(t, 1, tt.next(t))
	require.True(t, tt.handler.HandleNotification(tt.response(2)))
	cancel()

	// Two resumes, so a wrongly delivered notification does not block.
	tt.resume <- struct{}{}
	tt.resume <- struct{}{}
	require.True(t, <-done)
	require.Equal(t, 1, tt.cc.released(), "the dropped copy must be released")
	select {
	case r := <-tt.started:
		require.FailNow(t, "a notification kept before the connection closed was delivered", "observe=%v", r)
	default:
	}
}

type failingSeeker struct{}

func (failingSeeker) Read([]byte) (int, error) { return 0, io.EOF }

func (failingSeeker) Seek(int64, int) (int64, error) { return 0, errors.New("seek failed") }

// A final response whose body cannot be copied is still delivered last, as a
// copy without its body, and the notification kept before it is not. The
// transport keeps ownership of the response.
func TestUncopyableFinalResponseIsDeliveredLast(t *testing.T) {
	tt := newCallbackOrderTest(t)
	done := make(chan bool, 1)
	go func() { done <- tt.handler.HandleNotification(tt.response(1)) }()
	requireObserve(t, 1, tt.next(t))
	require.True(t, tt.handler.HandleNotification(tt.response(2)))
	final := tt.response(-1)
	final.SetCode(codes.NotFound)
	final.SetBody(failingSeeker{})
	require.True(t, tt.handler.HandleNotification(final))
	require.False(t, final.IsHijacked(), "the transport keeps ownership of the final response")

	tt.resume <- struct{}{}
	r := tt.next(t)
	require.NotSame(t, final, r)
	require.Equal(t, codes.NotFound, r.Code())
	require.Equal(t, tt.token, r.Token())
	require.False(t, r.HasOption(message.Observe))
	require.Nil(t, r.Body())
	tt.resume <- struct{}{}
	require.True(t, <-done)
	require.Equal(t, 2, tt.cc.released(), "the superseded and the delivered copies must be released")
}

// A notification that cannot be copied does not drop the notification kept
// before it.
func TestUncopyableNotificationKeepsKeptNotification(t *testing.T) {
	tt := newCallbackOrderTest(t)
	done := make(chan bool, 1)
	go func() { done <- tt.handler.HandleNotification(tt.response(1)) }()
	requireObserve(t, 1, tt.next(t))
	require.True(t, tt.handler.HandleNotification(tt.response(2)))
	uncopyable := tt.response(3)
	uncopyable.SetBody(failingSeeker{})
	require.True(t, tt.handler.HandleNotification(uncopyable))

	tt.resume <- struct{}{}
	requireObserve(t, 2, tt.next(t))
	tt.resume <- struct{}{}
	require.True(t, <-done)
}

// An unprotected OSCORE error that carries an Observe option does not replace
// a kept notification either.
func TestUnprotectedErrorWithObserveDoesNotReplaceKeptNotification(t *testing.T) {
	tt := newCallbackOrderTest(t)
	done := make(chan bool, 1)
	go func() { done <- tt.handler.HandleNotification(tt.response(1)) }()
	requireObserve(t, 1, tt.next(t))
	require.True(t, tt.handler.HandleNotification(tt.response(2)))
	unprotected := tt.response(3)
	unprotected.SetCode(codes.Unauthorized)
	unprotected.SetContext(oscore.ContextWithUnprotectedProcessingError(unprotected.Context()))
	require.True(t, tt.handler.HandleNotification(unprotected))
	require.False(t, tt.observed.Canceled())

	tt.resume <- struct{}{}
	r := tt.next(t)
	require.Equal(t, codes.Content, r.Code())
	requireObserve(t, 2, r)
	tt.resume <- struct{}{}
	require.True(t, <-done)
}

// A response that ends the observation and was admitted before a local
// cancellation is matched, so not passed on, but not delivered.
func TestFinalResponseAfterCancelIsNotDelivered(t *testing.T) {
	tt := newCallbackOrderTest(t)
	// A wrongly delivered response does not block.
	tt.resume <- struct{}{}
	tt.handler.beforeHandle = func() {
		require.True(t, tt.handler.ForgetObservation(tt.token))
	}
	require.True(t, tt.handler.HandleNotification(tt.response(-1)), "the final response is matched")
	// A notification admitted before the cancellation is not matched.
	tt.handler.beforeHandle = nil
	require.False(t, tt.observed.handle(tt.response(2)))
	select {
	case r := <-tt.started:
		require.FailNow(t, "a response after the cancellation was delivered", "observe=%v", r)
	default:
	}
}

// A kept final response is delivered only once the observation has ended,
// also when the goroutine that kept it has not ended it yet.
func TestKeptFinalResponseEndsObservationBeforeItsCallback(t *testing.T) {
	tt := newCallbackOrderTest(t)
	done := make(chan bool, 1)
	go func() { done <- tt.handler.HandleNotification(tt.response(1)) }()
	requireObserve(t, 1, tt.next(t))

	inHook := make(chan struct{})
	leaveHook := make(chan struct{})
	tt.handler.beforeFinalCleanUp = func() {
		close(inHook)
		<-leaveHook
	}
	finalDone := make(chan bool, 1)
	go func() { finalDone <- tt.handler.HandleNotification(tt.response(-1)) }()
	<-inHook

	tt.resume <- struct{}{}
	r := tt.next(t)
	require.False(t, r.HasOption(message.Observe))
	require.True(t, tt.observed.Canceled(), "the observation must end before the callback of its final response")
	tt.resume <- struct{}{}
	require.True(t, <-done)
	close(leaveHook)
	require.True(t, <-finalDone)
}

// goClient starts handler goroutines for the observation, or refuses to once
// refuse is set, as a client whose received message processing has stopped.
type goClient struct {
	countingClient
	refuse bool
}

func (c *goClient) GoReceivedMessageHandler(f func()) bool {
	if c.refuse {
		return false
	}
	go f()
	return true
}

func newGoCallbackOrderTest(t *testing.T, refuse bool) (*Handler[*goClient], *goClient, chan *pool.Message, chan struct{}) {
	cc := &goClient{refuse: refuse}
	h := NewHandler(cc, nil, nil)
	token := message.Token("observe")
	started := make(chan *pool.Message, 4)
	resume := make(chan struct{}, 4)
	o := newObservation(message.Message{Code: codes.GET, Token: token}, h,
		func(r *pool.Message) {
			started <- r
			<-resume
		}, make(chan respObservationMessage, 1))
	_, loaded := h.observations.LoadOrStore(string(token), o)
	require.False(t, loaded)
	return h, cc, started, resume
}

func goResponse(observe uint32) *pool.Message {
	r := pool.NewMessage(context.Background())
	r.SetCode(codes.Content)
	r.SetToken(message.Token("observe"))
	r.SetObserve(observe)
	return r
}

func nextStarted(t *testing.T, started chan *pool.Message) *pool.Message {
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	select {
	case r := <-started:
		return r
	case <-ctx.Done():
		require.FailNow(t, "callback was not called")
		return nil
	}
}

// When the client can start handler goroutines, the dispatch of a
// notification returns once its own callback returns: a notification kept
// meanwhile is delivered from another goroutine, still after that callback.
func TestKeptNotificationIsDeliveredFromHandlerGoroutine(t *testing.T) {
	h, cc, started, resume := newGoCallbackOrderTest(t, false)
	done := make(chan bool, 1)
	go func() { done <- h.HandleNotification(goResponse(1)) }()
	requireObserve(t, 1, nextStarted(t, started))
	require.True(t, h.HandleNotification(goResponse(2)))

	resume <- struct{}{}
	select {
	case matched := <-done:
		require.True(t, matched)
	case <-time.After(10 * time.Second):
		require.FailNow(t, "the first dispatch must return before the kept callback returns")
	}
	requireObserve(t, 2, nextStarted(t, started))
	// Callbacks still run one at a time: a notification that arrives now is
	// kept, not delivered.
	require.True(t, h.HandleNotification(goResponse(3)))
	select {
	case r := <-started:
		require.FailNow(t, "callbacks overlapped", "observe=%v", r)
	default:
	}
	resume <- struct{}{}
	requireObserve(t, 3, nextStarted(t, started))
	resume <- struct{}{}
	require.Eventually(t, func() bool { return cc.released() == 2 }, 10*time.Second, time.Millisecond,
		"the delivered copies must be released")
}

// When the client refuses to start a handler goroutine, because received
// message processing has stopped, a kept notification is dropped, and the
// next notification is delivered at once.
func TestKeptNotificationIsDroppedWhenHandlerGoroutineIsRefused(t *testing.T) {
	h, cc, started, resume := newGoCallbackOrderTest(t, true)
	done := make(chan bool, 1)
	go func() { done <- h.HandleNotification(goResponse(1)) }()
	requireObserve(t, 1, nextStarted(t, started))
	require.True(t, h.HandleNotification(goResponse(2)))

	resume <- struct{}{}
	require.True(t, <-done)
	require.Equal(t, 1, cc.released(), "the dropped copy must be released")
	select {
	case r := <-started:
		require.FailNow(t, "a dropped notification was delivered", "observe=%v", r)
	default:
	}
	resume <- struct{}{}
	require.True(t, h.HandleNotification(goResponse(3)))
	requireObserve(t, 3, nextStarted(t, started))
}
