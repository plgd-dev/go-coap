package client

import (
	"context"
	"errors"
	"math"
	"net"
	"os"
	"sync"
	stdatomic "sync/atomic"
	"testing"
	"time"

	"github.com/plgd-dev/go-coap/v3/message"
	"github.com/plgd-dev/go-coap/v3/message/codes"
	"github.com/plgd-dev/go-coap/v3/message/pool"
	"github.com/plgd-dev/go-coap/v3/net/monitor/inactivity"
	"github.com/plgd-dev/go-coap/v3/net/responsewriter"
	coapSync "github.com/plgd-dev/go-coap/v3/pkg/sync"
	"github.com/plgd-dev/go-coap/v3/pkg/sync/atomic"
	"github.com/stretchr/testify/require"
)

func TestMidElementRetransmitExponentialBackoff(t *testing.T) {
	start := time.Now()
	m := midElement{
		start:              start,
		acknowledgeTimeout: 100 * time.Millisecond,
	}

	require.False(t, m.Retransmit(start.Add(100*time.Millisecond)))
	require.True(t, m.Retransmit(start.Add(101*time.Millisecond)))
	m.MarkRetransmitted(start.Add(101 * time.Millisecond))
	require.False(t, m.Retransmit(start.Add(300*time.Millisecond)))
	require.False(t, m.Retransmit(start.Add(301*time.Millisecond)))
	require.True(t, m.Retransmit(start.Add(302*time.Millisecond)))
	m.MarkRetransmitted(start.Add(302 * time.Millisecond))
	require.False(t, m.Retransmit(start.Add(701*time.Millisecond)))
	require.False(t, m.Retransmit(start.Add(702*time.Millisecond)))
	require.True(t, m.Retransmit(start.Add(703*time.Millisecond)))
}

func TestMidElementRetransmitDelayedExpirationCheck(t *testing.T) {
	start := time.Now()
	m := midElement{
		start:              start,
		acknowledgeTimeout: 2500 * time.Millisecond,
	}

	retransmittedAt := start.Add(4 * time.Second)
	require.True(t, m.Retransmit(retransmittedAt))
	m.MarkRetransmitted(retransmittedAt)
	require.False(t, m.Retransmit(start.Add(8*time.Second)))
	require.False(t, m.Retransmit(start.Add(9*time.Second)))
	require.True(t, m.Retransmit(start.Add(9*time.Second+time.Millisecond)))
}

func TestMidElementExpiresAfterFinalAcknowledgmentWait(t *testing.T) {
	start := time.Now()
	m := midElement{
		start:              start,
		acknowledgeTimeout: 2500 * time.Millisecond,
	}
	m.retransmit.Store(4)

	finalAckDeadline := start.Add(40 * time.Second)
	require.False(t, m.IsExpired(finalAckDeadline.Add(-time.Nanosecond), 4))
	require.False(t, m.IsExpired(finalAckDeadline, 4))
	require.True(t, m.IsExpired(finalAckDeadline.Add(time.Nanosecond), 4))
}

func TestMidElementCleanupSetAfterAcknowledgmentStillRuns(t *testing.T) {
	var m midElement
	cleanupCalls := 0

	m.runCleanup()
	m.setCleanup(func() {
		cleanupCalls++
	})
	m.runCleanup()

	require.Equal(t, 1, cleanupCalls)
}

func TestMidElementCleanupConcurrentRegistrationAndRequests(t *testing.T) {
	for range 100 {
		var m midElement
		var cleanupCalls stdatomic.Int32
		start := make(chan struct{})
		var wg sync.WaitGroup
		for range 16 {
			wg.Add(1)
			go func() {
				defer wg.Done()
				<-start
				m.runCleanup()
			}()
		}
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			m.setCleanup(func() { cleanupCalls.Add(1) })
		}()
		close(start)
		wg.Wait()
		m.runCleanup()
		require.EqualValues(t, 1, cleanupCalls.Load())
	}
}

func TestMIDHandlerACKRacesWithConnectionClose(t *testing.T) {
	for range 100 {
		cc, _ := newTestConnWithSession(t)
		req := cc.AcquireMessage(context.Background())
		req.SetType(message.Confirmable)
		req.SetCode(codes.GET)
		req.SetMessageID(123)
		waitForAcknowledge := make(chan error, 2)
		var cleanupCalls stdatomic.Int32
		closeResult := make(chan error, 1)
		closeFn, _, err := cc.prepareWriteMessage(req, func(_ *responsewriter.ResponseWriter[*Conn], _ *pool.Message) {
			notifyWaitForAcknowledge(waitForAcknowledge, nil)
		}, waitForAcknowledge, func() { cleanupCalls.Add(1) })
		require.NoError(t, err)

		start := make(chan struct{})
		var wg sync.WaitGroup
		wg.Add(2)
		go func() {
			defer wg.Done()
			<-start
			ack := cc.AcquireMessage(context.Background())
			ack.SetType(message.Acknowledgement)
			ack.SetCode(codes.Empty)
			ack.SetMessageID(123)
			cc.handleSpecialMessages(ack)
			cc.ReleaseMessage(ack)
		}()
		go func() {
			defer wg.Done()
			<-start
			closeResult <- cc.Close()
		}()
		close(start)
		wg.Wait()
		require.NoError(t, <-closeResult)
		closeFn()

		select {
		case ackErr := <-waitForAcknowledge:
			require.True(t, ackErr == nil || errors.Is(ackErr, net.ErrClosed),
				"ACK or connection close should win, got %v", ackErr)
		case <-time.After(time.Second):
			require.FailNow(t, "ACK/close race leaked the acknowledgement notification")
		}
		select {
		case err := <-waitForAcknowledge:
			require.Failf(t, "duplicate acknowledgement notification", "got %v", err)
		default:
		}
		_, exists := cc.midHandlerContainer.Load(123)
		require.False(t, exists)
		require.EqualValues(t, 1, cleanupCalls.Load())
		cc.ReleaseMessage(req)
	}
}

func TestMIDHandlerTimeoutRacesWithACK(t *testing.T) {
	for range 100 {
		cc, _ := newTestConnWithSession(t)
		req := cc.AcquireMessage(context.Background())
		req.SetType(message.Confirmable)
		req.SetCode(codes.GET)
		req.SetMessageID(124)
		waitForAcknowledge := make(chan error, 2)
		var cleanupCalls stdatomic.Int32
		closeFn, _, err := cc.prepareWriteMessage(req, func(_ *responsewriter.ResponseWriter[*Conn], _ *pool.Message) {
			notifyWaitForAcknowledge(waitForAcknowledge, nil)
		}, waitForAcknowledge, func() { cleanupCalls.Add(1) })
		require.NoError(t, err)
		element, exists := cc.midHandlerContainer.Load(124)
		require.True(t, exists)

		start := make(chan struct{})
		var wg sync.WaitGroup
		wg.Add(2)
		go func() {
			defer wg.Done()
			<-start
			cc.expireMidHandler(124, element, false)
		}()
		go func() {
			defer wg.Done()
			<-start
			ack := cc.AcquireMessage(context.Background())
			ack.SetType(message.Acknowledgement)
			ack.SetCode(codes.Empty)
			ack.SetMessageID(124)
			cc.handleSpecialMessages(ack)
			cc.ReleaseMessage(ack)
		}()
		close(start)
		wg.Wait()
		closeFn()

		select {
		case ackErr := <-waitForAcknowledge:
			require.True(t, ackErr == nil || errors.Is(ackErr, context.DeadlineExceeded),
				"ACK or timeout should win, got %v", ackErr)
		case <-time.After(time.Second):
			require.FailNow(t, "timeout/ACK race leaked the acknowledgement notification")
		}
		select {
		case err := <-waitForAcknowledge:
			require.Failf(t, "duplicate acknowledgement notification", "got %v", err)
		default:
		}
		_, exists = cc.midHandlerContainer.Load(124)
		require.False(t, exists)
		require.EqualValues(t, 1, cleanupCalls.Load())
		require.NoError(t, cc.Close())
		cc.ReleaseMessage(req)
	}
}

func TestMIDWriteFailureRacesWithConnectionClose(t *testing.T) {
	for range 50 {
		cc, session := newTestConnWithSession(t)
		req := cc.AcquireMessage(context.Background())
		req.SetType(message.Confirmable)
		req.SetCode(codes.GET)
		req.SetMessageID(125)
		session.setWriteError(context.DeadlineExceeded)
		writeStarted := make(chan struct{})
		continueWrite := make(chan struct{})
		session.mu.Lock()
		session.writeErrorHook = func() {
			close(writeStarted)
			<-continueWrite
		}
		session.mu.Unlock()
		var cleanupCalls stdatomic.Int32
		writeDone := make(chan error, 1)
		go func() {
			writeDone <- cc.writeMessageAsyncWithCleanup(req, func() {
				cleanupCalls.Add(1)
			})
		}()
		select {
		case <-writeStarted:
		case <-time.After(time.Second):
			require.FailNow(t, "write did not reach its failure hook")
		}
		require.NoError(t, cc.Close())
		close(continueWrite)
		select {
		case err := <-writeDone:
			require.Error(t, err)
		case <-time.After(time.Second):
			require.FailNow(t, "write/close race deadlocked")
		}
		_, exists := cc.midHandlerContainer.Load(125)
		require.False(t, exists)
		require.EqualValues(t, 1, cleanupCalls.Load())
		cc.ReleaseMessage(req)
	}
}

func TestBlock2ContinuationContextLivesUntilMIDCleanup(t *testing.T) {
	cc, session := newTestConnWithSession(t)
	t.Cleanup(func() {
		require.NoError(t, cc.Close())
	})

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	req := cc.AcquireMessage(ctx)
	defer cc.ReleaseMessage(req)
	req.SetCode(codes.Content)
	req.SetType(message.Acknowledgement)

	response := cc.AcquireMessage(ctx)
	defer cc.ReleaseMessage(response)
	response.SetCode(codes.GET)
	response.SetOptionUint32(message.Block2, 1)

	afterWrite := make(chan struct{}, 1)
	require.NoError(t, cc.writeHandlerResponse(req, response, func() {
		afterWrite <- struct{}{}
	}))
	select {
	case <-afterWrite:
	case <-time.After(time.Second):
		require.FailNow(t, "Block2 continuation was not sent")
	}

	firstSend := session.lastWritten()
	require.NotNil(t, firstSend)
	element, ok := cc.midHandlerContainer.Load(firstSend.MessageID())
	require.True(t, ok)
	continuationContext := element.private.msg.Context()
	select {
	case <-continuationContext.Done():
		require.FailNow(t, "continuation context was canceled after its first send")
	default:
	}

	cc.retransmitMidHandler(newExpirationClock(time.Now()), firstSend.MessageID(), cc.transmission.maxRetransmit.Load(), element)
	require.Equal(t, 2, session.writtenCount(), "the retained continuation must be retransmittable")
	select {
	case <-continuationContext.Done():
		require.FailNow(t, "continuation context was canceled before its MID handler was removed")
	default:
	}

	ack := cc.AcquireMessage(context.Background())
	ack.SetType(message.Acknowledgement)
	ack.SetCode(codes.Empty)
	ack.SetMessageID(firstSend.MessageID())
	handled := cc.handleSpecialMessages(ack)
	cc.ReleaseMessage(ack)
	require.False(t, handled)
	select {
	case <-continuationContext.Done():
	case <-time.After(time.Second):
		require.FailNow(t, "continuation context was not canceled when its MID handler was removed")
	}
}

// The context of a Block2 continuation ends with its exchange once its first
// write has ended, even while the post-write callbacks of the handler block:
// they are not part of the write.
func TestBlock2ContinuationContextEndsWhileAfterWriteBlocks(t *testing.T) {
	cc, session := newTestConnWithSession(t)
	t.Cleanup(func() {
		require.NoError(t, cc.Close())
	})

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	req := cc.AcquireMessage(ctx)
	defer cc.ReleaseMessage(req)
	req.SetCode(codes.Content)
	req.SetType(message.Acknowledgement)

	response := cc.AcquireMessage(ctx)
	defer cc.ReleaseMessage(response)
	response.SetCode(codes.GET)
	response.SetOptionUint32(message.Block2, 1)

	afterWriteStarted := make(chan struct{})
	unblock := make(chan struct{})
	t.Cleanup(func() { close(unblock) })
	require.NoError(t, cc.writeHandlerResponse(req, response, func() {
		close(afterWriteStarted)
		<-unblock
	}))
	select {
	case <-afterWriteStarted:
	case <-time.After(time.Second):
		require.FailNow(t, "Block2 continuation was not sent")
	}

	firstSend := session.lastWritten()
	require.NotNil(t, firstSend)
	element, ok := cc.midHandlerContainer.Load(firstSend.MessageID())
	require.True(t, ok)
	continuationContext := element.private.msg.Context()

	ack := cc.AcquireMessage(context.Background())
	ack.SetType(message.Acknowledgement)
	ack.SetCode(codes.Empty)
	ack.SetMessageID(firstSend.MessageID())
	handled := cc.handleSpecialMessages(ack)
	cc.ReleaseMessage(ack)
	require.False(t, handled)
	select {
	case <-continuationContext.Done():
	case <-time.After(time.Second):
		require.FailNow(t, "the continuation context outlived its exchange while afterWrite blocked")
	}
}

func TestBlock2ContinuationDoesNotRetainReleasedHandlerMessages(t *testing.T) {
	cc, session := newTestConnWithSession(t)
	t.Cleanup(func() {
		require.NoError(t, cc.Close())
	})

	afterWrite := make(chan struct{}, 1)
	req := cc.AcquireMessage(context.Background())
	req.SetCode(codes.Content)
	req.SetType(message.Acknowledgement)
	response := cc.AcquireMessage(context.Background())
	response.SetCode(codes.GET)
	response.SetOptionUint32(message.Block2, 1)
	require.NoError(t, cc.writeHandlerResponse(req, response, func() {
		afterWrite <- struct{}{}
	}))

	cc.ReleaseMessage(req)
	cc.ReleaseMessage(response)
	reusedReq := cc.AcquireMessage(context.Background())
	reusedResponse := cc.AcquireMessage(context.Background())
	reusedReq.SetCode(codes.GET)
	reusedResponse.SetCode(codes.NotFound)

	select {
	case <-afterWrite:
	case <-time.After(time.Second):
		require.FailNow(t, "Block2 continuation did not complete its afterWrite callback")
	}
	require.Eventually(t, func() bool {
		return session.writtenCount() == 1
	}, time.Second, time.Millisecond, "continuation must be written using its owned clone")
	require.Equal(t, codes.GET, reusedReq.Code())
	require.Equal(t, codes.NotFound, reusedResponse.Code())

	cc.ReleaseMessage(reusedReq)
	cc.ReleaseMessage(reusedResponse)
}

func TestCloseCleansPendingMIDHandlers(t *testing.T) {
	session := newRecordingSession()
	cfg := DefaultConfig
	cfg.MessagePool = pool.New(1, 2048)
	cc := NewConnWithOpts(session, &cfg)
	t.Cleanup(func() {
		_ = session.Close()
	})
	msg := cc.AcquireMessage(context.Background())
	msg.SetMatchedByMessageID(true)
	const mid = 1
	element := &midElement{
		private: struct {
			sync.Mutex
			msg *pool.Message
		}{msg: msg},
	}
	cleanupCalls := 0
	element.setCleanup(func() {
		cleanupCalls++
	})
	cc.midHandlerContainer.Store(mid, element)

	require.NoError(t, cc.Close())

	_, ok := cc.midHandlerContainer.Load(mid)
	require.False(t, ok)
	require.Equal(t, 1, cleanupCalls)
	reused := cc.AcquireMessage(context.Background())
	defer cc.ReleaseMessage(reused)
	require.False(t, reused.MatchedByMessageID(), "acquired messages must not retain MID match state")
	element.private.Lock()
	require.Nil(t, element.private.msg)
	element.private.Unlock()
}

func TestMidElementFailedRetransmissionDoesNotAdvanceBackoff(t *testing.T) {
	cc, session := newTestConnWithSession(t)
	session.setWriteError(context.DeadlineExceeded)
	msg := cc.AcquireMessage(context.Background())
	const mid = 1
	element := &midElement{
		start:              time.Now().Add(-time.Second),
		acknowledgeTimeout: 100 * time.Millisecond,
		private: struct {
			sync.Mutex
			msg *pool.Message
		}{msg: msg},
	}
	cc.midHandlerContainer.Store(mid, element)
	defer func() {
		cc.midHandlerContainer.Delete(mid)
		element.ReleaseMessage(cc)
	}()

	now := time.Now()
	cc.checkMidHandlerContainer(now, 4, mid, element)
	require.Zero(t, element.retransmit.Load())
	require.False(t, element.retransmitting)

	session.setWriteError(nil)
	cc.checkMidHandlerContainer(now, 4, mid, element)
	require.Equal(t, uint32(1), element.retransmit.Load())
}

func TestRetransmissionFailureDoesNotOverrideAcknowledgment(t *testing.T) {
	cc, session := newTestConnWithSession(t)
	session.setWriteError(context.DeadlineExceeded)
	msg := cc.AcquireMessage(context.Background())
	const mid = 1
	waitForAcknowledge := make(chan error, 1)
	element := &midElement{
		start:              time.Now().Add(-time.Second),
		acknowledgeTimeout: 100 * time.Millisecond,
		waitForAcknowledge: waitForAcknowledge,
		private: struct {
			sync.Mutex
			msg *pool.Message
		}{msg: msg},
	}
	cc.midHandlerContainer.Store(mid, element)
	session.writeErrorHook = func() {
		if acknowledged, ok := cc.midHandlerContainer.LoadAndDelete(mid); ok {
			acknowledged.ReleaseMessage(cc)
			notifyWaitForAcknowledge(acknowledged.waitForAcknowledge, nil)
		}
	}

	cc.checkMidHandlerContainer(time.Now(), 4, mid, element)

	require.NoError(t, <-waitForAcknowledge)
	_, ok := cc.midHandlerContainer.Load(mid)
	require.False(t, ok)
	element.private.Lock()
	require.Nil(t, element.private.msg)
	element.private.Unlock()
}

func TestExpiredMIDHandlerDoesNotRemoveReplacement(t *testing.T) {
	cc, _ := newTestConnWithSession(t)
	const mid = 1
	now := time.Now()
	expired := &midElement{start: now.Add(-time.Hour), acknowledgeTimeout: time.Millisecond}
	expired.retransmit.Store(4)
	replacement := &midElement{start: now, acknowledgeTimeout: time.Hour}
	cc.midHandlerContainer.Store(mid, replacement)

	cc.checkMidHandlerContainer(now, 4, mid, expired)

	current, ok := cc.midHandlerContainer.Load(mid)
	require.True(t, ok)
	require.Same(t, replacement, current)
}

func TestMidElementRepeatedRetransmissionFailuresAreBounded(t *testing.T) {
	cc, session := newTestConnWithSession(t)
	session.setWriteError(context.DeadlineExceeded)
	msg := cc.AcquireMessage(context.Background())
	const (
		mid           = 1
		maxRetransmit = 2
	)
	waitForAcknowledge := make(chan error, 1)
	element := &midElement{
		start:              time.Now().Add(-time.Second),
		acknowledgeTimeout: 100 * time.Millisecond,
		waitForAcknowledge: waitForAcknowledge,
		private: struct {
			sync.Mutex
			msg *pool.Message
		}{msg: msg},
	}
	cc.midHandlerContainer.Store(mid, element)

	now := time.Now()
	for range maxRetransmit {
		cc.checkMidHandlerContainer(now, maxRetransmit, mid, element)
	}

	req := cc.AcquireMessage(context.Background())
	defer cc.ReleaseMessage(req)
	ackErr := cc.waitForAcknowledge(context.Background(), req, waitForAcknowledge)
	require.ErrorIs(t, ackErr, context.DeadlineExceeded)
	require.NotErrorIs(t, ackErr, ErrMessageNotAcknowledged,
		"retransmissions that could not be written never reached the peer")

	_, ok := cc.midHandlerContainer.Load(mid)
	require.False(t, ok)
	require.Zero(t, element.retransmit.Load())
	element.private.Lock()
	require.Nil(t, element.private.msg)
	element.private.Unlock()
}

type inactivityMonitorRecorder struct {
	checks   int
	notifies int
}

func (m *inactivityMonitorRecorder) Notify() {
	m.notifies++
}

func (m *inactivityMonitorRecorder) CheckInactivity(time.Time, *Conn) {
	m.checks++
}

// deferringMonitor wraps a recorder with a deferring monitor whose clock is
// the time of the last check.
type deferringMonitor struct {
	*inactivityMonitorRecorder
	wrapped *pendingConfirmableInactivityMonitor
	now     time.Time
}

func newDeferringMonitor() *deferringMonitor {
	m := &deferringMonitor{inactivityMonitorRecorder: &inactivityMonitorRecorder{}}
	m.wrapped = DeferInactivityWhileConfirmableMessagesPending(m.inactivityMonitorRecorder).(*pendingConfirmableInactivityMonitor)
	m.wrapped.clock = func() time.Time { return m.now }
	return m
}

func (m *deferringMonitor) check(now time.Time, cc *Conn) {
	m.now = now
	m.wrapped.CheckInactivity(now, cc)
}

func TestInactivityDeferredWhileConfirmableMessagesPending(t *testing.T) {
	monitor := &inactivityMonitorRecorder{}
	cc := newDeferralTestConn()
	wrapped := DeferInactivityWhileConfirmableMessagesPending(monitor)

	cc.midHandlerContainer.Store(1, &midElement{created: time.Now()})
	wrapped.CheckInactivity(time.Now(), cc)
	require.Zero(t, monitor.checks)

	cc.midHandlerContainer.Delete(1)
	wrapped.CheckInactivity(time.Now(), cc)
	require.Equal(t, 1, monitor.checks)
}

func newDeferralTestConn() *Conn {
	return &Conn{
		midHandlerContainer: coapSync.NewMap[int32, *midElement](),
		transmission: &Transmission{
			acknowledgeTimeout:      atomic.NewDuration(2 * time.Second),
			acknowledgeRandomFactor: atomic.NewFloat64(1.5),
			maxRetransmit:           atomic.NewUint32(4),
		},
	}
}

func TestInactivityDeferralEndsForSilentPeer(t *testing.T) {
	monitor := newDeferringMonitor()
	cc := newDeferralTestConn()
	maxTransmitWait := cc.transmission.maxTransmitWait()
	require.Equal(t, 93*time.Second, maxTransmitWait)
	const tick = 4 * time.Second

	// Each check sees a new Confirmable message replacing the previous one.
	// Those registered within the window keep the check deferred.
	start := time.Now()
	now := start
	mid := int32(1)
	replace := func(created time.Time) {
		cc.midHandlerContainer.Store(mid, &midElement{created: created})
		cc.midHandlerContainer.Delete(mid - 1)
		mid++
	}
	for ; now.Sub(start) < maxTransmitWait; now = now.Add(tick) {
		replace(now)
		monitor.check(now, cc)
	}
	require.Zero(t, monitor.checks)
	// The last one, registered within the window, is still outstanding.
	monitor.check(now, cc)
	require.Zero(t, monitor.checks)

	// Messages registered after the window do not extend the deferral.
	for i := 1; i <= 10; i++ {
		replace(now)
		monitor.check(now, cc)
		require.Equal(t, i, monitor.checks)
		now = now.Add(tick)
	}

	// A message from the peer opens a new window at the next check.
	monitor.wrapped.Notify()
	require.Equal(t, 1, monitor.notifies)
	monitor.check(now, cc)
	monitor.check(now.Add(maxTransmitWait-time.Nanosecond), cc)
	require.Equal(t, 10, monitor.checks)
	now = now.Add(maxTransmitWait)
	replace(now.Add(time.Nanosecond))
	monitor.check(now, cc)
	require.Equal(t, 11, monitor.checks)

	// A check without outstanding messages closes the window.
	cc.midHandlerContainer.Range(func(mid int32, _ *midElement) bool {
		cc.midHandlerContainer.Delete(mid)
		return true
	})
	monitor.check(now, cc)
	require.Equal(t, 12, monitor.checks)
	replace(now.Add(time.Hour))
	monitor.check(now, cc)
	monitor.check(now.Add(maxTransmitWait-time.Nanosecond), cc)
	require.Equal(t, 12, monitor.checks)
	monitor.check(now.Add(maxTransmitWait), cc)
	require.Equal(t, 13, monitor.checks)
}

// The window keeps the length it had when it opened: raising the
// transmission settings within it neither extends it nor lets messages
// registered after its original end extend the deferral.
func TestInactivityDeferralWindowKeepsItsLength(t *testing.T) {
	monitor := newDeferringMonitor()
	cc := newDeferralTestConn()
	maxTransmitWait := cc.transmission.maxTransmitWait()
	start := time.Now()
	cc.midHandlerContainer.Store(1, &midElement{created: start})
	monitor.check(start, cc)

	cc.transmission.SetTransmissionAcknowledgeTimeout(time.Minute)
	cc.transmission.SetTransmissionMaxRetransmit(10)
	require.Greater(t, cc.transmission.maxTransmitWait(), maxTransmitWait)
	monitor.check(start.Add(maxTransmitWait-time.Nanosecond), cc)
	require.Zero(t, monitor.checks)

	cc.midHandlerContainer.Store(2, &midElement{created: start.Add(maxTransmitWait + time.Nanosecond)})
	cc.midHandlerContainer.Delete(1)
	monitor.check(start.Add(maxTransmitWait), cc)
	require.Equal(t, 1, monitor.checks)
}

// The window and the registration of messages are measured on the clock of
// the monitor, not on the time given to the check, so a periodic runner
// whose time lags does not extend the deferral.
func TestInactivityDeferralIgnoresCheckTime(t *testing.T) {
	monitor := newDeferringMonitor()
	cc := newDeferralTestConn()
	maxTransmitWait := cc.transmission.maxTransmitWait()
	start := time.Now()
	stale := start.Add(-time.Hour)
	cc.midHandlerContainer.Store(1, &midElement{created: start})
	monitor.now = start
	monitor.wrapped.CheckInactivity(stale, cc)

	cc.midHandlerContainer.Store(2, &midElement{created: start.Add(maxTransmitWait + time.Second)})
	cc.midHandlerContainer.Delete(1)
	monitor.now = start.Add(maxTransmitWait + time.Second)
	monitor.wrapped.CheckInactivity(stale, cc)
	require.Equal(t, 1, monitor.checks)
}

// When retransmissions run only at expiration checks, each step of the back-off
// can be late by up to one check interval and an exchange can outlast
// MAX_TRANSMIT_WAIT. The inactivity check stays deferred until the exchange
// ends by its own expiration.
func TestInactivityDeferralLetsConfirmableExchangeFinish(t *testing.T) {
	cc, _ := newTestConnWithSession(t)
	monitor := newDeferringMonitor()
	maxTransmitWait := cc.transmission.maxTransmitWait()
	maxRetransmit := cc.transmission.maxRetransmit.Load()
	require.Equal(t, 93*time.Second, maxTransmitWait)
	require.Equal(t, uint32(4), maxRetransmit)
	const tick = 4 * time.Second
	const mid = 1

	start := time.Now()
	element := &midElement{created: start, start: start, acknowledgeTimeout: 3 * time.Second}
	cc.midHandlerContainer.Store(mid, element)

	now := start
	for ; ; now = now.Add(tick) {
		monitor.check(now, cc)
		cc.checkMidHandlerContainer(now, maxRetransmit, mid, element)
		if _, ok := cc.midHandlerContainer.Load(mid); !ok {
			break
		}
		require.Zero(t, monitor.checks, "inactivity checked at %v with the exchange outstanding", now.Sub(start))
		require.Less(t, now.Sub(start), time.Hour)
	}
	require.Equal(t, maxRetransmit, element.retransmit.Load())
	require.Zero(t, monitor.checks)
	require.Greater(t, now.Sub(start), maxTransmitWait+tick)

	monitor.check(now.Add(tick), cc)
	require.Equal(t, 1, monitor.checks)
}

// A message that never expires, as when the time given to the expiration
// checks lags, does not defer the check past the cap.
func TestInactivityDeferralEndsAtCapForStaleConfirmable(t *testing.T) {
	monitor := newDeferringMonitor()
	cc := newDeferralTestConn()
	maxTransmitWait := cc.transmission.maxTransmitWait()
	start := time.Now()
	cc.midHandlerContainer.Store(1, &midElement{created: start})

	monitor.check(start, cc)
	monitor.check(start.Add(2*maxTransmitWait), cc)
	monitor.check(start.Add(deferralCap(maxTransmitWait)-time.Nanosecond), cc)
	require.Zero(t, monitor.checks)
	monitor.check(start.Add(deferralCap(maxTransmitWait)), cc)
	require.Equal(t, 1, monitor.checks)
	monitor.check(start.Add(10*maxTransmitWait), cc)
	require.Equal(t, 2, monitor.checks)
}

// Raising MAX_RETRANSMIT during an exchange lengthens the exchange, but not
// the deferral.
func TestInactivityDeferralEndsAtCapWhenMaxRetransmitRaised(t *testing.T) {
	cc, _ := newTestConnWithSession(t)
	monitor := newDeferringMonitor()
	maxTransmitWait := cc.transmission.maxTransmitWait()
	const tick = 4 * time.Second
	const mid = 1

	start := time.Now()
	element := &midElement{created: start, start: start, acknowledgeTimeout: 3 * time.Second}
	cc.midHandlerContainer.Store(mid, element)
	monitor.check(start, cc)
	cc.transmission.SetTransmissionMaxRetransmit(10)

	now := start.Add(tick)
	for ; monitor.checks == 0; now = now.Add(tick) {
		monitor.check(now, cc)
		cc.checkMidHandlerContainer(now, cc.transmission.maxRetransmit.Load(), mid, element)
		require.Less(t, now.Sub(start), time.Hour)
	}
	checkedAt := now.Add(-tick).Sub(start)
	require.GreaterOrEqual(t, checkedAt, deferralCap(maxTransmitWait))
	require.Less(t, checkedAt, deferralCap(maxTransmitWait)+tick)
	_, ok := cc.midHandlerContainer.Load(mid)
	require.True(t, ok)
}

func TestDeferralCapSaturates(t *testing.T) {
	require.Equal(t, 279*time.Second, deferralCap(93*time.Second))
	require.Equal(t, time.Duration(math.MaxInt64), deferralCap(time.Duration(math.MaxInt64)))
}

// Checks, notifications and changes of the outstanding messages run
// concurrently: the server also checks inactivity from its read loop.
func TestInactivityDeferralConcurrentUse(t *testing.T) {
	cc := newDeferralTestConn()
	wrapped := DeferInactivityWhileConfirmableMessagesPending(inactivity.New(time.Hour, func(*Conn) {}))
	const iterations = 1000
	var wg sync.WaitGroup
	// Two checkers: the periodic runner and the server's read loop.
	for range 2 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for range iterations {
				wrapped.CheckInactivity(time.Now(), cc)
			}
		}()
	}
	wg.Add(2)
	go func() {
		defer wg.Done()
		for range iterations {
			wrapped.Notify()
		}
	}()
	go func() {
		defer wg.Done()
		for i := range int32(iterations) {
			cc.midHandlerContainer.Store(i%8, &midElement{created: time.Now()})
			cc.midHandlerContainer.Delete((i + 4) % 8)
		}
	}()
	wg.Wait()

	wrapped.Notify()
	m := wrapped.(*pendingConfirmableInactivityMonitor)
	m.mu.Lock()
	defer m.mu.Unlock()
	require.True(t, m.since.IsZero())
	require.Zero(t, m.length)
}

func TestInactivityNotDeferredWithoutAcknowledgeTimeout(t *testing.T) {
	monitor := newDeferringMonitor()
	cc := newDeferralTestConn()
	start := time.Now()
	cc.midHandlerContainer.Store(1, &midElement{created: start})

	monitor.check(start, cc)
	require.Zero(t, monitor.checks)

	cc.transmission.SetTransmissionAcknowledgeTimeout(0)
	monitor.check(start.Add(time.Second), cc)
	require.Equal(t, 1, monitor.checks)
	cc.transmission.SetTransmissionAcknowledgeTimeout(-time.Second)
	monitor.check(start.Add(2*time.Second), cc)
	require.Equal(t, 2, monitor.checks)

	// The window opened before was closed, so a new one opens now.
	cc.transmission.SetTransmissionAcknowledgeTimeout(2 * time.Second)
	now := start.Add(200 * time.Second)
	cc.midHandlerContainer.Store(1, &midElement{created: now.Add(time.Hour)})
	monitor.check(now, cc)
	require.Equal(t, 2, monitor.checks)
}

func TestTransmissionMaxTransmitWait(t *testing.T) {
	tests := []struct {
		name               string
		acknowledgeTimeout time.Duration
		randomFactor       float64
		maxRetransmit      uint32
		want               time.Duration
	}{
		{name: "defaults", acknowledgeTimeout: 2 * time.Second, randomFactor: 1.5, maxRetransmit: 4, want: 93 * time.Second},
		{name: "no retransmission", acknowledgeTimeout: 2 * time.Second, randomFactor: 1.5, maxRetransmit: 0, want: 3 * time.Second},
		{name: "no timeout", acknowledgeTimeout: 0, randomFactor: 1.5, maxRetransmit: 4, want: 0},
		{name: "negative timeout", acknowledgeTimeout: -time.Second, randomFactor: 1.5, maxRetransmit: 4, want: 0},
		{name: "no random factor", acknowledgeTimeout: 2 * time.Second, randomFactor: 1, maxRetransmit: 4, want: 62 * time.Second},
		{name: "random factor below one", acknowledgeTimeout: 2 * time.Second, randomFactor: 0.5, maxRetransmit: 4, want: 62 * time.Second},
		{name: "negative random factor", acknowledgeTimeout: 2 * time.Second, randomFactor: -1, maxRetransmit: 4, want: 62 * time.Second},
		{name: "invalid random factor", acknowledgeTimeout: 2 * time.Second, randomFactor: math.NaN(), maxRetransmit: 4, want: 62 * time.Second},
		{name: "infinite random factor", acknowledgeTimeout: 2 * time.Second, randomFactor: math.Inf(1), maxRetransmit: 4, want: 62 * time.Second},
		{name: "timeout limit", acknowledgeTimeout: time.Duration(math.MaxInt64), randomFactor: 2, maxRetransmit: 4, want: time.Duration(math.MaxInt64)},
		{name: "retransmit limit", acknowledgeTimeout: 2 * time.Second, randomFactor: 1.5, maxRetransmit: math.MaxUint32, want: time.Duration(math.MaxInt64)},
		{name: "duration limit", acknowledgeTimeout: 2 * time.Second, randomFactor: 1.5, maxRetransmit: 40, want: time.Duration(math.MaxInt64)},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			transmission := Transmission{
				acknowledgeTimeout:      atomic.NewDuration(tt.acknowledgeTimeout),
				acknowledgeRandomFactor: atomic.NewFloat64(tt.randomFactor),
				maxRetransmit:           atomic.NewUint32(tt.maxRetransmit),
			}
			require.Equal(t, tt.want, transmission.maxTransmitWait())
		})
	}
}

func TestTransmissionNextAcknowledgeTimeoutRandomFactor(t *testing.T) {
	transmission := Transmission{
		acknowledgeTimeout:      atomic.NewDuration(100 * time.Millisecond),
		acknowledgeRandomFactor: atomic.NewFloat64(1.5),
	}

	for range 100 {
		timeout := transmission.nextAcknowledgeTimeout()
		require.GreaterOrEqual(t, timeout, 100*time.Millisecond)
		require.Less(t, timeout, 150*time.Millisecond)
	}
}

func TestTransmissionNextAcknowledgeTimeoutInvalidFactor(t *testing.T) {
	for _, factor := range []float64{math.NaN(), math.Inf(1), 0.5, -1} {
		transmission := Transmission{
			acknowledgeTimeout:      atomic.NewDuration(100 * time.Millisecond),
			acknowledgeRandomFactor: atomic.NewFloat64(factor),
		}

		require.Equal(t, 100*time.Millisecond, transmission.nextAcknowledgeTimeout())
	}
}

func TestTransmissionNextAcknowledgeTimeoutDurationLimit(t *testing.T) {
	transmission := Transmission{
		acknowledgeTimeout:      atomic.NewDuration(time.Duration(math.MaxInt64)),
		acknowledgeRandomFactor: atomic.NewFloat64(2),
	}

	require.Equal(t, time.Duration(math.MaxInt64), transmission.nextAcknowledgeTimeout())
}

// Post-write callbacks of a Block2 continuation run after the handler has
// returned, in the goroutine that writes the continuation, so stopping received
// message processing must wait for them.
func TestStopReceivedMessageProcessingWaitsForBlock2ContinuationAfterWrite(t *testing.T) {
	cc, _ := newTestConnWithSession(t)
	t.Cleanup(func() {
		require.NoError(t, cc.Close())
	})
	req := cc.AcquireMessage(context.Background())
	defer cc.ReleaseMessage(req)
	req.SetCode(codes.Content)
	req.SetType(message.Acknowledgement)
	response := cc.AcquireMessage(context.Background())
	defer cc.ReleaseMessage(response)
	response.SetCode(codes.GET)
	response.SetOptionUint32(message.Block2, 1)

	entered := make(chan struct{})
	release := make(chan struct{})
	require.NoError(t, cc.writeHandlerResponse(req, response, func() {
		close(entered)
		<-release
	}))
	select {
	case <-entered:
	case <-time.After(time.Second):
		require.FailNow(t, "Block2 continuation did not run its afterWrite callback")
	}
	stopped := make(chan struct{})
	go func() {
		cc.StopReceivedMessageProcessing()
		close(stopped)
	}()
	select {
	case <-stopped:
		require.FailNow(t, "StopReceivedMessageProcessing returned while a post-write callback was running")
	case <-time.After(50 * time.Millisecond):
	}
	close(release)
	select {
	case <-stopped:
	case <-time.After(time.Second):
		require.FailNow(t, "StopReceivedMessageProcessing did not return after the post-write callback")
	}
}

// A CON message that is not acknowledged after its last retransmission fails
// with ErrMessageNotAcknowledged, which tells the Q-Block engine to
// remove the observer of a notification (RFC 7641 Section 4.5). A message
// whose context deadline passed first fails with context.DeadlineExceeded
// only. Both wrap context.DeadlineExceeded.
func TestMIDHandlerExpiryTellsExhaustedRetransmissions(t *testing.T) {
	for name, tc := range map[string]struct {
		deadline      time.Duration
		after         time.Duration
		maxRetransmit uint32
		exhausted     bool
	}{
		"retransmissions exhausted": {after: time.Hour, exhausted: true},
		"context deadline":          {deadline: time.Millisecond, after: 10 * time.Millisecond, maxRetransmit: 4},
	} {
		t.Run(name, func(t *testing.T) {
			cc, _ := newTestConnWithSession(t)
			ctx := context.Background()
			if tc.deadline > 0 {
				var cancel context.CancelFunc
				ctx, cancel = context.WithTimeout(ctx, tc.deadline)
				defer cancel()
			}
			req := cc.AcquireMessage(ctx)
			defer cc.ReleaseMessage(req)
			req.SetType(message.Confirmable)
			req.SetCode(codes.Content)
			req.SetMessageID(125)
			waitForAcknowledge := make(chan error, 1)
			closeFn, firstWriteEnded, err := cc.prepareWriteMessage(req, func(*responsewriter.ResponseWriter[*Conn], *pool.Message) {},
				waitForAcknowledge, nil)
			require.NoError(t, err)
			defer closeFn()
			firstWriteEnded()
			element, ok := cc.midHandlerContainer.Load(125)
			require.True(t, ok)

			cc.checkMidHandlerContainer(element.created.Add(tc.after), tc.maxRetransmit, 125, element)
			select {
			case ackErr := <-waitForAcknowledge:
				require.ErrorIs(t, ackErr, context.DeadlineExceeded)
				require.Equal(t, tc.exhausted, errors.Is(ackErr, ErrMessageNotAcknowledged), "%v", ackErr)
			case <-time.After(time.Second):
				require.FailNow(t, "the expired message was not reported")
			}
		})
	}
}

// notAcknowledged compares the context deadline of a message with the end of
// the timeout of its last retransmission, whenever the expiration check runs.
func TestMidElementNotAcknowledged(t *testing.T) {
	const maxRetransmit = 4
	start := time.Now()
	const ackTimeout = 100 * time.Millisecond
	// The timeout of the 4th retransmission is 16 ACK timeouts.
	exhaustedAt := start.Add(16 * ackTimeout)
	for name, tc := range map[string]struct {
		retransmit uint32
		deadline   time.Time
		now        time.Time
		expired    bool
		notAcked   bool
	}{
		"last retransmission timed out":        {retransmit: 4, now: exhaustedAt.Add(time.Millisecond), expired: true, notAcked: true},
		"last retransmission still waiting":    {retransmit: 4, now: exhaustedAt.Add(-time.Millisecond)},
		"retransmissions left":                 {retransmit: 3, now: exhaustedAt.Add(time.Hour)},
		"deadline before the last timeout":     {retransmit: 4, deadline: exhaustedAt.Add(-time.Millisecond), now: exhaustedAt.Add(time.Hour), expired: true},
		"deadline after the last timeout":      {retransmit: 4, deadline: exhaustedAt.Add(time.Millisecond), now: exhaustedAt.Add(time.Hour), expired: true, notAcked: true},
		"deadline with retransmissions left":   {retransmit: 2, deadline: start, now: start.Add(time.Millisecond), expired: true},
		"deadline checked before the last one": {retransmit: 4, deadline: start, now: exhaustedAt.Add(-time.Millisecond), expired: true},
	} {
		t.Run(name, func(t *testing.T) {
			m := &midElement{start: start, deadline: tc.deadline, acknowledgeTimeout: ackTimeout}
			m.retransmit.Store(tc.retransmit)
			require.Equal(t, tc.expired, m.IsExpired(tc.now, maxRetransmit))
			require.Equal(t, tc.notAcked, m.notAcknowledged(tc.now, maxRetransmit))
		})
	}
}

// A retransmission whose write fails because the peer is unreachable is
// handled as a lost datagram, so a message none of whose retransmissions get
// through still ends as not acknowledged after the last one.
func TestMidElementPeerUnreachableRetransmissionsEndNotAcknowledged(t *testing.T) {
	if !errPeerUnreachableIsLost {
		t.Skip("a peer-unreachable write error is not a lost datagram on this platform")
	}
	cc, session := newTestConnWithSession(t)
	session.setWriteError(os.NewSyscallError("sendmsg", errPeerUnreachable))
	msg := cc.AcquireMessage(context.Background())
	const (
		mid           = 1
		maxRetransmit = 2
	)
	waitForAcknowledge := make(chan error, 1)
	now := time.Now()
	element := &midElement{
		start:              now,
		acknowledgeTimeout: 100 * time.Millisecond,
		waitForAcknowledge: waitForAcknowledge,
		private: struct {
			sync.Mutex
			msg *pool.Message
		}{msg: msg},
	}
	cc.midHandlerContainer.Store(mid, element)

	for range maxRetransmit + 1 {
		now = now.Add(time.Hour)
		cc.checkMidHandlerContainer(now, maxRetransmit, mid, element)
	}
	require.EqualValues(t, maxRetransmit, element.retransmit.Load(), "every retransmission counts as sent")

	req := cc.AcquireMessage(context.Background())
	defer cc.ReleaseMessage(req)
	ackErr := cc.waitForAcknowledge(context.Background(), req, waitForAcknowledge)
	require.ErrorIs(t, ackErr, ErrMessageNotAcknowledged)
	require.ErrorIs(t, ackErr, context.DeadlineExceeded)
	_, ok := cc.midHandlerContainer.Load(mid)
	require.False(t, ok)
}

// When the context deadline of a CON message ends the wait for its ACK
// before the expiration pass has reported its last retransmission as timed
// out, the wait still tells which came first.
// The expiration pass does not run here (newTestConnWithSession does not start
// Run), so waitForAcknowledge alone tells a missing ACK from an ended context.
func TestWaitForAcknowledgeTellsNotAcknowledgedBeforeDeadline(t *testing.T) {
	for name, tc := range map[string]struct {
		startBefore     time.Duration
		cancel          bool
		noRetransmit    bool
		writeInProgress bool
		notAcked        bool
	}{
		"last retransmission timed out first":        {startBefore: time.Hour, notAcked: true},
		"deadline first":                             {},
		"canceled after the last retransmission":     {startBefore: time.Hour, cancel: true, notAcked: true},
		"canceled before the last ACK timeout":       {cancel: true},
		"no retransmission timed out first":          {startBefore: time.Hour, noRetransmit: true, notAcked: true},
		"no retransmission, deadline first":          {noRetransmit: true},
		"no retransmission, first write in progress": {startBefore: time.Hour, noRetransmit: true, writeInProgress: true},
	} {
		t.Run(name, func(t *testing.T) {
			cc, _ := newTestConnWithSession(t)
			if tc.noRetransmit {
				cc.transmission.maxRetransmit.Store(0)
			}
			var ctx context.Context
			var cancel context.CancelFunc
			if tc.cancel {
				ctx, cancel = context.WithCancel(context.Background())
			} else {
				ctx, cancel = context.WithTimeout(context.Background(), 20*time.Millisecond)
			}
			defer cancel()
			req := cc.AcquireMessage(ctx)
			defer cc.ReleaseMessage(req)
			req.SetType(message.Confirmable)
			req.SetCode(codes.Content)
			req.SetMessageID(126)
			waitForAcknowledge := make(chan error, 1)
			closeFn, firstWriteEnded, err := cc.prepareWriteMessage(req, func(*responsewriter.ResponseWriter[*Conn], *pool.Message) {},
				waitForAcknowledge, nil)
			require.NoError(t, err)
			defer closeFn()
			if !tc.writeInProgress {
				firstWriteEnded()
			}
			element, ok := cc.midHandlerContainer.Load(126)
			require.True(t, ok)
			element.retransmitMu.Lock()
			element.start = time.Now().Add(-tc.startBefore)
			element.retransmitMu.Unlock()
			element.retransmit.Store(cc.transmission.maxRetransmit.Load())
			if tc.cancel {
				cancel()
			}

			ackErr := cc.waitForAcknowledge(context.Background(), req, waitForAcknowledge)
			switch {
			case tc.notAcked:
				require.ErrorIs(t, ackErr, ErrMessageNotAcknowledged)
				require.ErrorIs(t, ackErr, context.DeadlineExceeded)
			case tc.cancel:
				require.ErrorIs(t, ackErr, context.Canceled)
			default:
				require.ErrorIs(t, ackErr, context.DeadlineExceeded)
				require.NotErrorIs(t, ackErr, ErrMessageNotAcknowledged)
			}
		})
	}
}

// With MAX_RETRANSMIT 0 the first transmission is the last one: its ACK
// timeout counts from the end of its write, so a write that takes longer than
// the timeout does not end the exchange as not acknowledged.
func TestMidElementFirstWriteInProgressIsNotExhausted(t *testing.T) {
	start := time.Now()
	m := &midElement{start: start, acknowledgeTimeout: 100 * time.Millisecond, retransmitting: true}
	later := start.Add(time.Second)
	require.False(t, m.IsExpired(later, 0), "the first transmission is still being written")
	require.False(t, m.notAcknowledged(later, 0))

	m.firstTransmissionWritten(later)
	require.False(t, m.IsExpired(later.Add(100*time.Millisecond), 0), "the ACK timeout counts from the end of the write")
	require.True(t, m.IsExpired(later.Add(101*time.Millisecond), 0))
	require.True(t, m.notAcknowledged(later.Add(101*time.Millisecond), 0))
}
