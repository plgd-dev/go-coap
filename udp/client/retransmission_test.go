package client

import (
	"context"
	"errors"
	"math"
	"net"
	"sync"
	stdatomic "sync/atomic"
	"testing"
	"time"

	"github.com/plgd-dev/go-coap/v3/message"
	"github.com/plgd-dev/go-coap/v3/message/codes"
	"github.com/plgd-dev/go-coap/v3/message/pool"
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
		closeFn, err := cc.prepareWriteMessage(req, func(_ *responsewriter.ResponseWriter[*Conn], _ *pool.Message) {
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
		closeFn, err := cc.prepareWriteMessage(req, func(_ *responsewriter.ResponseWriter[*Conn], _ *pool.Message) {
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
			cc.expireMidHandler(124, element)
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
			writeDone <- cc.writeMessageAsyncWithPendingResponseAndCleanup(req, true, func() {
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

	cc.retransmitMidHandler(firstSend.MessageID(), cc.transmission.maxRetransmit.Load(), element)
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
	require.ErrorIs(t, cc.waitForAcknowledge(req, waitForAcknowledge), context.DeadlineExceeded)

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

func TestInactivityDeferredWhileConfirmableMessagesPending(t *testing.T) {
	monitor := &inactivityMonitorRecorder{}
	cc := Conn{
		midHandlerContainer: coapSync.NewMap[int32, *midElement](),
		transmission: &Transmission{
			acknowledgeTimeout:      atomic.NewDuration(2 * time.Second),
			acknowledgeRandomFactor: atomic.NewFloat64(1.5),
			maxRetransmit:           atomic.NewUint32(4),
		},
	}
	wrapped := DeferInactivityWhileConfirmableMessagesPending(monitor)

	cc.midHandlerContainer.Store(1, &midElement{})
	wrapped.CheckInactivity(time.Now(), &cc)
	require.Zero(t, monitor.checks)

	cc.midHandlerContainer.Delete(1)
	wrapped.CheckInactivity(time.Now(), &cc)
	require.Equal(t, 1, monitor.checks)
}

func TestInactivityDeferralEndsForSilentPeer(t *testing.T) {
	monitor := &inactivityMonitorRecorder{}
	cc := Conn{
		midHandlerContainer: coapSync.NewMap[int32, *midElement](),
		transmission: &Transmission{
			acknowledgeTimeout:      atomic.NewDuration(2 * time.Second),
			acknowledgeRandomFactor: atomic.NewFloat64(1.5),
			maxRetransmit:           atomic.NewUint32(4),
		},
	}
	maxTransmitWait := cc.transmission.maxTransmitWait()
	require.Equal(t, 93*time.Second, maxTransmitWait)
	wrapped := DeferInactivityWhileConfirmableMessagesPending(monitor)

	start := time.Now()
	now := start
	for mid := int32(1); now.Sub(start) < maxTransmitWait; mid++ {
		cc.midHandlerContainer.Store(mid, &midElement{})
		cc.midHandlerContainer.Delete(mid - 1)
		wrapped.CheckInactivity(now, &cc)
		now = now.Add(4 * time.Second)
	}
	require.Zero(t, monitor.checks)
	wrapped.CheckInactivity(now, &cc)
	require.Equal(t, 1, monitor.checks)

	wrapped.Notify()
	require.Equal(t, 1, monitor.notifies)
	wrapped.CheckInactivity(now, &cc)
	wrapped.CheckInactivity(now.Add(maxTransmitWait-time.Nanosecond), &cc)
	require.Equal(t, 1, monitor.checks)
	now = now.Add(maxTransmitWait)
	wrapped.CheckInactivity(now, &cc)
	require.Equal(t, 2, monitor.checks)

	cc.midHandlerContainer.Range(func(mid int32, _ *midElement) bool {
		cc.midHandlerContainer.Delete(mid)
		return true
	})
	wrapped.CheckInactivity(now, &cc)
	require.Equal(t, 3, monitor.checks)
	cc.midHandlerContainer.Store(1, &midElement{})
	wrapped.CheckInactivity(now, &cc)
	wrapped.CheckInactivity(now.Add(maxTransmitWait-time.Nanosecond), &cc)
	require.Equal(t, 3, monitor.checks)
	wrapped.CheckInactivity(now.Add(maxTransmitWait), &cc)
	require.Equal(t, 4, monitor.checks)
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
		{name: "no random factor", acknowledgeTimeout: 2 * time.Second, randomFactor: 1, maxRetransmit: 4, want: 62 * time.Second},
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
	for _, factor := range []float64{math.NaN(), math.Inf(1)} {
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
