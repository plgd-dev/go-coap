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
	_, loaded := tt.handler.observations.LoadOrStore(tt.token.Hash(), tt.observed)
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
	select {
	case r := <-tt.started:
		return r
	case <-time.After(time.Second):
		require.FailNow(t, "callback was not called")
		return nil
	}
}

func requireObserve(t *testing.T, want uint32, r *pool.Message) {
	got, err := r.Observe()
	require.NoError(t, err)
	require.Equal(t, want, got)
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

// A final response that cannot be copied is still delivered last, and the
// notification kept before it is not.
func TestUncopyableFinalResponseIsDeliveredLast(t *testing.T) {
	tt := newCallbackOrderTest(t)
	done := make(chan bool, 1)
	go func() { done <- tt.handler.HandleNotification(tt.response(1)) }()
	requireObserve(t, 1, tt.next(t))
	require.True(t, tt.handler.HandleNotification(tt.response(2)))
	final := tt.response(-1)
	final.SetBody(failingSeeker{})
	require.True(t, tt.handler.HandleNotification(final))
	require.True(t, final.IsHijacked(), "the final response is kept itself")

	tt.resume <- struct{}{}
	require.Same(t, final, tt.next(t))
	tt.resume <- struct{}{}
	require.True(t, <-done)
}
