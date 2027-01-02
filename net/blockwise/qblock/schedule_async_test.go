package qblock

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net"
	"runtime"
	"sync"
	"testing"
	"time"

	"github.com/plgd-dev/go-coap/v3/message"
	"github.com/plgd-dev/go-coap/v3/message/codes"
	"github.com/plgd-dev/go-coap/v3/message/pool"
	"github.com/plgd-dev/go-coap/v3/net/responsewriter"
	"github.com/stretchr/testify/require"
)

type asyncTestTransport struct {
	*qTestTransport
	done        func(error)
	sendContext context.Context
	// scheduleHook, when set, runs first and may fail ScheduleQBlock.
	scheduleHook func() error
}

func (c *asyncTestTransport) ScheduleQBlock(key string, deadline time.Time, run func() error) error {
	_, err := c.ScheduleQBlockKept(key, deadline, run)
	return err
}

func (c *asyncTestTransport) ScheduleQBlockKept(key string, deadline time.Time, run func() error) (bool, error) {
	if c.scheduleHook != nil {
		if err := c.scheduleHook(); err != nil {
			return false, err
		}
	}
	return c.qTestTransport.ScheduleQBlockKept(key, deadline, run)
}

func (c *asyncTestTransport) SendQBlockAsync(msg *pool.Message, done func(error)) error {
	if err := c.SendQBlock(msg); err != nil {
		return err
	}
	c.sendContext = msg.Context()
	c.done = done
	return nil
}

func TestQBlockConfirmableSchedulerWaitsOutsideWorker(t *testing.T) {
	for _, failed := range []bool{false, true} {
		t.Run(map[bool]string{false: "ack", true: "failure"}[failed], func(t *testing.T) {
			cc := &asyncTestTransport{qTestTransport: &qTestTransport{
				testClient: newTestClient(), jobs: make(map[string]qBlockTestJob),
			}}
			var reported error
			engine := New(cc, func(err error) { reported = err })
			defer engine.CloseQBlockTransfers()
			req := qTestRequest(t, "body", struct {
				num  int64
				more bool
			}{0, true})
			req.SetType(message.Confirmable)
			ctx, afterWrite := responsewriter.WithPostWriteCallbacks(req.Context())
			req.SetContext(ctx)
			writer := responsewriter.New(cc.AcquireMessage(req.Context()), cc)
			defer cc.ReleaseMessage(writer.Message())
			require.NoError(t, engine.handleQBlock2(writer, req, SZX16, nil,
				func(w *responsewriter.ResponseWriter[*asyncTestTransport], _ *pool.Message) {
					require.NoError(t, w.SetResponse(codes.Content, message.AppOctets, bytes.NewReader(make([]byte, 64))))
				}))
			require.Empty(t, cc.jobs, "follow-up waits until the initial response is written")
			afterWrite()
			require.Len(t, cc.jobs, 1)
			for key, job := range cc.jobs {
				delete(cc.jobs, key)
				require.NoError(t, job.run())
			}
			require.Len(t, cc.sent, 1, "only one CON may await its ACK for this body")
			require.NotNil(t, cc.done)
			require.Empty(t, cc.jobs, "the shared worker is free while the ACK is pending")
			if failed {
				sendErr := errors.New("ACK timeout")
				cc.done(sendErr)
				require.ErrorIs(t, reported, sendErr)
				require.Empty(t, cc.jobs)
			} else {
				cc.done(nil)
				require.NoError(t, reported)
				require.Len(t, cc.jobs, 1)
				for _, job := range cc.jobs {
					require.WithinDuration(t, time.Now(), job.deadline, time.Second)
				}
			}
		})
	}
}

type asyncTestContextKey struct{}

func runAsyncTestJob(t *testing.T, cc *asyncTestTransport, key string) {
	t.Helper()
	job, ok := cc.jobs[key]
	require.True(t, ok, "job %q is not scheduled", key)
	delete(cc.jobs, key)
	require.NoError(t, job.run())
}

func TestQBlockConfirmableRecoveryDoesNotDuplicatePendingSend(t *testing.T) {
	cc := &asyncTestTransport{qTestTransport: &qTestTransport{
		testClient: newTestClient(), jobs: make(map[string]qBlockTestJob),
	}}
	engine := New(cc, func(err error) { t.Error(err) })
	defer engine.CloseQBlockTransfers()
	req := qTestRequest(t, "body", struct {
		num  int64
		more bool
	}{0, true})
	req.SetType(message.Confirmable)
	ctx, afterWrite := responsewriter.WithPostWriteCallbacks(req.Context())
	req.SetContext(ctx)
	writer := responsewriter.New(cc.AcquireMessage(req.Context()), cc)
	defer cc.ReleaseMessage(writer.Message())
	require.NoError(t, engine.handleQBlock2(writer, req, SZX16, nil,
		func(w *responsewriter.ResponseWriter[*asyncTestTransport], _ *pool.Message) {
			require.NoError(t, w.SetResponse(codes.Content, message.AppOctets, bytes.NewReader(make([]byte, 64))))
		}))
	afterWrite()

	var transferKey string
	var transfer *q2SendTransfer
	for transferKey, transfer = range engine.q2Senders {
		break
	}
	require.NotNil(t, transfer)
	bodyJob := q2JobKey(transferKey, nil, nil, false)
	runAsyncTestJob(t, cc, bodyJob)
	require.Len(t, cc.sent, 1)
	bodyDone := cc.done
	require.NotNil(t, bodyDone)

	// A recovery request answered with its own exchange (e.g. its own OSCORE
	// binding) while the body payload awaits its ACK.
	recoveryToken := message.Token("recovery")
	recoveryCtx := context.WithValue(context.Background(), asyncTestContextKey{}, "recovery")
	recovery := &q2SetJob[*asyncTestTransport]{
		transport: cc, key: transferKey, token: recoveryToken, szx: SZX16,
		mode: message.Confirmable, nums: []int64{3}, recovery: true,
		generation: transfer,
	}
	recoveryJob := q2JobKey(transferKey, recoveryToken, recovery.nums, true)
	require.NoError(t, engine.scheduleQ2Set(recoveryCtx, recovery, time.Now()))
	runAsyncTestJob(t, cc, recoveryJob)
	require.Len(t, cc.sent, 1, "recovery must not start another send while awaiting the first ACK")
	require.NotContains(t, cc.jobs, recoveryJob, "a parked job stays out of the connection scheduler")
	requireAsyncWaiters(t, engine, transfer, recoveryJob)

	bodyDone(nil)
	require.Contains(t, cc.jobs, bodyJob)
	require.Contains(t, cc.jobs, recoveryJob)
	runAsyncTestJob(t, cc, recoveryJob)
	require.Len(t, cc.sent, 2)
	require.Equal(t, recoveryToken, cc.sent[1].Token())
	require.Equal(t, "recovery", cc.sendContext.Value(asyncTestContextKey{}),
		"the send must keep the context of the request it answers")
	recoveryDone := cc.done

	runAsyncTestJob(t, cc, bodyJob)
	require.Len(t, cc.sent, 2, "the body waits for the recovery ACK")
	recoveryDone(nil)
	runAsyncTestJob(t, cc, bodyJob)
	require.Len(t, cc.sent, 3, "the body resumes after the recovery send completes")
	require.Empty(t, cc.jobs)

	sendContext := cc.sendContext
	pendingDone := cc.done
	require.NoError(t, engine.scheduleQ2Set(recoveryCtx, recovery, time.Now()))
	runAsyncTestJob(t, cc, recoveryJob)
	requireAsyncWaiters(t, engine, transfer, recoveryJob)
	engine.CheckExpirations(transfer.expires.Add(time.Second))
	require.Eventually(t, func() bool { return errors.Is(sendContext.Err(), context.Canceled) },
		time.Second, time.Millisecond)
	requireAsyncWaiters(t, engine, transfer)
	require.Empty(t, cc.jobs, "parked sends of an expired transfer are canceled")
	pendingDone(nil)
	require.Empty(t, cc.jobs, "a completed send for an expired transfer must not schedule follow-up work")
}

func TestQBlockScheduledResponseRetainsToken(t *testing.T) {
	cc := &qTestTransport{testClient: newTestClient(), jobs: make(map[string]qBlockTestJob)}
	engine := New(cc, func(error) {})
	defer engine.CloseQBlockTransfers()

	req := qTestRequest(t, "original-token", struct {
		num  int64
		more bool
	}{0, true})
	req.SetType(message.Confirmable)
	writer := responsewriter.New(cc.AcquireMessage(req.Context()), cc)
	defer cc.ReleaseMessage(writer.Message())

	require.NoError(t, engine.handleQBlock2(writer, req, SZX16, nil,
		func(w *responsewriter.ResponseWriter[*qTestTransport], _ *pool.Message) {
			require.NoError(t, w.SetResponse(codes.Content, message.AppOctets, bytes.NewReader(make([]byte, 64))))
		}))
	require.Len(t, cc.jobs, 1)

	req.SetToken([]byte("overwritten"))
	for key, job := range cc.jobs {
		delete(cc.jobs, key)
		require.NoError(t, job.run())
	}
	require.Len(t, cc.sent, 3)
	for _, response := range cc.sent {
		require.Equal(t, message.Token("original-token"), response.Token())
	}
}

func TestQBlockScheduledResponseWithNilRequestContext(t *testing.T) {
	cc := &qTestTransport{testClient: newTestClient(), jobs: make(map[string]qBlockTestJob)}
	engine := New(cc, func(error) {})
	defer engine.CloseQBlockTransfers()

	req := qTestRequest(t, "body", struct {
		num  int64
		more bool
	}{0, true})
	req.SetType(message.Confirmable)
	req.SetContext(nil) //nolint:staticcheck // Exercise handling of a nil request context.
	writer := responsewriter.New(cc.AcquireMessage(context.Background()), cc)
	defer cc.ReleaseMessage(writer.Message())

	require.NoError(t, engine.handleQBlock2(writer, req, SZX16, nil,
		func(w *responsewriter.ResponseWriter[*qTestTransport], _ *pool.Message) {
			require.NoError(t, w.SetResponse(codes.Content, message.AppOctets, bytes.NewReader(make([]byte, 64))))
		}))
	require.Len(t, cc.jobs, 1)
	for _, job := range cc.jobs {
		require.NoError(t, job.run())
	}
	require.Len(t, cc.sent, 3)
}

// startAsyncTestTransfer caches a CON body for token and runs its first
// scheduled payload, which then awaits its ACK. It returns the transfer key,
// the transfer and the completion of the pending send.
func startAsyncTestTransfer(t *testing.T, cc *asyncTestTransport, engine *Engine[*asyncTestTransport],
	token string,
) (string, *q2SendTransfer, func(error)) {
	t.Helper()
	req := qTestRequest(t, token, struct {
		num  int64
		more bool
	}{0, true})
	req.SetType(message.Confirmable)
	ctx, afterWrite := responsewriter.WithPostWriteCallbacks(req.Context())
	req.SetContext(ctx)
	writer := responsewriter.New(cc.AcquireMessage(req.Context()), cc)
	t.Cleanup(func() { cc.ReleaseMessage(writer.Message()) })
	before := make(map[string]bool)
	for key := range engine.q2Senders {
		before[key] = true
	}
	require.NoError(t, engine.handleQBlock2(writer, req, SZX16, nil,
		func(w *responsewriter.ResponseWriter[*asyncTestTransport], _ *pool.Message) {
			require.NoError(t, w.SetResponse(codes.Content, message.AppOctets, bytes.NewReader(make([]byte, 64))))
		}))
	afterWrite()
	var key string
	for candidate := range engine.q2Senders {
		if !before[candidate] {
			key = candidate
		}
	}
	transfer := engine.q2Senders[key]
	require.NotNil(t, transfer)
	cc.done = nil
	runAsyncTestJob(t, cc, q2JobKey(key, nil, nil, false))
	require.NotNil(t, cc.done, "the first scheduled CON payload awaits its ACK")
	return key, transfer, cc.done
}

// runAsyncTestRecovery schedules and runs a CON recovery job for block 2.
func runAsyncTestRecovery(t *testing.T, cc *asyncTestTransport, engine *Engine[*asyncTestTransport],
	key string, token message.Token,
) string {
	t.Helper()
	recovery := &q2SetJob[*asyncTestTransport]{
		transport: cc, key: key, token: token, szx: SZX16,
		mode: message.Confirmable, nums: []int64{2}, recovery: true,
	}
	require.NoError(t, engine.scheduleQ2Set(context.Background(), recovery, time.Now()))
	jobKey := q2JobKey(key, token, recovery.nums, true)
	runAsyncTestJob(t, cc, jobKey)
	return jobKey
}

func requireAsyncWaiters[C Client](t *testing.T, engine *Engine[C], transfer *q2SendTransfer, keys ...string) {
	t.Helper()
	engine.q2SendMu.Lock()
	defer engine.q2SendMu.Unlock()
	parked := make([]string, 0, len(transfer.asyncWaiters))
	for key := range transfer.asyncWaiters {
		parked = append(parked, key)
	}
	require.ElementsMatch(t, keys, parked)
}

func newAsyncTestEngine(t *testing.T) (*asyncTestTransport, *Engine[*asyncTestTransport]) {
	t.Helper()
	cc := &asyncTestTransport{qTestTransport: &qTestTransport{
		testClient: newTestClient(), jobs: make(map[string]qBlockTestJob),
	}}
	engine := New(cc, func(err error) { t.Error(err) })
	t.Cleanup(engine.CloseQBlockTransfers)
	return cc, engine
}

func TestQBlockConfirmableRecoveryWaitersAreBounded(t *testing.T) {
	cc, engine := newAsyncTestEngine(t)
	key, transfer, _ := startAsyncTestTransfer(t, cc, engine, "body")

	// The next body set waits as well; it must not take a recovery slot.
	body := &q2SetJob[*asyncTestTransport]{
		transport: cc, key: key, token: message.Token("body"), szx: SZX16,
		mode: message.Confirmable, nums: []int64{2}, count: 4, wholeBody: true,
	}
	require.NoError(t, engine.scheduleQ2Set(context.Background(), body, time.Now()))
	bodyJob := q2JobKey(key, nil, nil, false)
	runAsyncTestJob(t, cc, bodyJob)

	parked := []string{bodyJob}
	for i := range q2MaxAsyncRecoveryWaiters + 4 {
		jobKey := runAsyncTestRecovery(t, cc, engine, key, message.Token{byte(i)})
		if i < q2MaxAsyncRecoveryWaiters {
			parked = append(parked, jobKey)
		}
	}
	require.Len(t, cc.sent, 1)
	require.Empty(t, cc.jobs, "parked jobs stay out of the connection scheduler")
	requireAsyncWaiters(t, engine, transfer, parked...)
	engine.q2SendMu.Lock()
	require.Equal(t, q2MaxAsyncRecoveryWaiters, transfer.asyncRecoveryWaiters)
	require.Equal(t, q2MaxAsyncRecoveryWaiters, engine.q2AsyncRecoveryWaiters)
	engine.q2SendMu.Unlock()
}

func TestQBlockConfirmableParkedJobsDoNotFillScheduler(t *testing.T) {
	cc, engine := newAsyncTestEngine(t)
	transfers := q2MaxEngineAsyncRecoveryWaiters/q2MaxAsyncRecoveryWaiters + 1
	var last *q2SendTransfer
	var lastKey string
	for i := range transfers {
		key, transfer, _ := startAsyncTestTransfer(t, cc, engine, fmt.Sprintf("body-%d", i))
		for j := range q2MaxAsyncRecoveryWaiters {
			runAsyncTestRecovery(t, cc, engine, key, message.Token{byte(j)})
		}
		last, lastKey = transfer, key
	}
	require.Len(t, cc.sent, transfers)
	require.Empty(t, cc.jobs, "parked jobs must leave the connection scheduler to other transfers")
	engine.q2SendMu.Lock()
	require.Equal(t, q2MaxEngineAsyncRecoveryWaiters, engine.q2AsyncRecoveryWaiters)
	require.Zero(t, last.asyncRecoveryWaiters, "recovery beyond the engine bound is left to the client")
	engine.q2SendMu.Unlock()

	// A body set still waits for its turn.
	body := &q2SetJob[*asyncTestTransport]{
		transport: cc, key: lastKey, token: message.Token(fmt.Sprintf("body-%d", transfers-1)), szx: SZX16,
		mode: message.Confirmable, nums: []int64{2}, count: 4, wholeBody: true,
	}
	require.NoError(t, engine.scheduleQ2Set(context.Background(), body, time.Now()))
	runAsyncTestJob(t, cc, q2JobKey(lastKey, nil, nil, false))
	requireAsyncWaiters(t, engine, last, q2JobKey(lastKey, nil, nil, false))

	engine.CloseQBlockTransfers()
	engine.q2SendMu.Lock()
	require.Zero(t, engine.q2AsyncRecoveryWaiters)
	engine.q2SendMu.Unlock()
}

func TestQBlockConfirmableExpiredTransferSendsAndParksNothing(t *testing.T) {
	cc, engine := newAsyncTestEngine(t)
	key, transfer, bodyDone := startAsyncTestTransfer(t, cc, engine, "body")
	// The lifetime ended, but CheckExpirations has not yet removed the transfer.
	engine.q2SendMu.Lock()
	transfer.expires = time.Now().Add(-time.Second)
	engine.q2SendMu.Unlock()

	runAsyncTestRecovery(t, cc, engine, key, message.Token("recovery"))
	requireAsyncWaiters(t, engine, transfer)
	for jobKey, job := range cc.jobs {
		require.True(t, job.deadline.After(time.Now()), "job %q would run again at once", jobKey)
	}
	require.Empty(t, cc.jobs)

	bodyDone(nil)
	for len(cc.jobs) > 0 {
		for jobKey := range cc.jobs {
			runAsyncTestJob(t, cc, jobKey)
		}
	}
	require.Len(t, cc.sent, 1, "nothing more is sent for a transfer past its lifetime")
}

func TestQBlockConfirmableFailedSendEndsTransfer(t *testing.T) {
	for name, sendErr := range map[string]error{
		"timeout": fmt.Errorf("cannot write request: %w", ErrMessageNotAcknowledged),
		"reset":   fmt.Errorf("cannot write request: %w", ErrMessageReset),
		"local":   errors.New("local send failure"),
	} {
		t.Run(name, func(t *testing.T) {
			cc := &asyncTestTransport{qTestTransport: &qTestTransport{
				testClient: newTestClient(), jobs: make(map[string]qBlockTestJob),
			}}
			var reported []error
			engine := New(cc, func(err error) { reported = append(reported, err) })
			defer engine.CloseQBlockTransfers()
			key, transfer, bodyDone := startAsyncTestTransfer(t, cc, engine, "body")
			runAsyncTestRecovery(t, cc, engine, key, message.Token("recovery"))
			sendContext := cc.sendContext

			bodyDone(sendErr)
			require.NotContains(t, engine.q2Senders, key, "a failed CON payload ends the transfer")
			require.Empty(t, cc.jobs, "no parked job is woken after a failed send")
			requireAsyncWaiters(t, engine, transfer)
			require.ErrorIs(t, sendContext.Err(), context.Canceled)
			require.Len(t, reported, 1)
			require.ErrorIs(t, reported[0], sendErr)
			engine.q2SendMu.Lock()
			require.Zero(t, engine.q2AsyncRecoveryWaiters)
			engine.q2SendMu.Unlock()
		})
	}
}

// notificationSendHookTransport passes the next payload sent to hook, which
// may fail it or wait for its context, instead of sending it.
type notificationSendHookTransport struct {
	*asyncTestTransport
	hook func(*pool.Message) error
}

func (c *notificationSendHookTransport) SendQBlock(msg *pool.Message) error {
	if hook := c.hook; hook != nil {
		c.hook = nil
		return hook(msg)
	}
	return c.asyncTestTransport.SendQBlock(msg)
}

func newNotificationTestEngine(t *testing.T, reportError func(error)) (*notificationSendHookTransport,
	*Engine[*notificationSendHookTransport], *pool.Message,
) {
	t.Helper()
	cc := &notificationSendHookTransport{asyncTestTransport: &asyncTestTransport{qTestTransport: &qTestTransport{
		testClient: newTestClient(), jobs: make(map[string]qBlockTestJob),
	}}}
	engine := New(cc, reportError)
	t.Cleanup(engine.CloseQBlockTransfers)
	request := pool.NewMessage(context.Background())
	request.SetCode(codes.GET)
	request.SetToken([]byte("observe"))
	request.SetObserve(0)
	require.NoError(t, engine.registerQObservation(request, nil, SZX16, nil))
	return cc, engine, request
}

func newTestNotification(request *pool.Message, observe uint32) *pool.Message {
	notification := pool.NewMessage(context.Background())
	notification.SetCode(codes.Content)
	notification.SetType(message.Confirmable)
	notification.SetToken(request.Token())
	notification.SetObserve(observe)
	notification.SetBody(bytes.NewReader(bytes.Repeat([]byte{byte(observe)}, 64)))
	return notification
}

func TestQBlockConfirmableNotificationFirstPayloadHoldsSend(t *testing.T) {
	cc, engine, request := newNotificationTestEngine(t, func(err error) { t.Error(err) })
	key := q2TransferKey(request, nil)

	token := message.Token("recovery")
	recovery := &q2SetJob[*notificationSendHookTransport]{
		transport: cc, key: key, token: token, szx: SZX16,
		mode: message.Confirmable, nums: []int64{2}, recovery: true,
	}
	recoveryJob := q2JobKey(key, token, recovery.nums, true)
	cc.hook = func(msg *pool.Message) error {
		require.NoError(t, engine.scheduleQ2Set(context.Background(), recovery, time.Now()))
		job := cc.jobs[recoveryJob]
		delete(cc.jobs, recoveryJob)
		require.NoError(t, job.run())
		require.Empty(t, cc.sent, "recovery waits for the first payload of the notification")
		return cc.asyncTestTransport.SendQBlock(msg)
	}

	handled, err := engine.WriteNotification(newTestNotification(request, 1), nil)
	require.True(t, handled)
	require.NoError(t, err)
	require.Len(t, cc.sent, 1)
	require.Contains(t, cc.jobs, recoveryJob, "the recovery is woken after the first payload")
}

// q2SendFailures are failures of a CON payload as the transport reports them,
// and whether each removes the observer of a notification (RFC 7641 Section
// 4.5): only a Reset and a missing ACK after the last retransmission do.
var q2SendFailures = map[string]struct {
	err            error
	removeObserver bool
}{
	"not acknowledged": {fmt.Errorf("cannot write request: %w", ErrMessageNotAcknowledged), true},
	"reset":            {fmt.Errorf("cannot write request: %w", ErrMessageReset), true},
	"deadline before sending": {
		fmt.Errorf("not sent: %w", context.DeadlineExceeded), false,
	},
	// The first payload is sent with the context of the notification; a
	// deadline of that context shorter than MAX_TRANSMIT_WAIT ends it first
	// and keeps the observer (see WriteNotification).
	"context deadline while waiting for the ACK": {
		fmt.Errorf("cannot write request: %w", context.DeadlineExceeded), false,
	},
	"datagram too large": {fmt.Errorf("%w: datagram exceeds limit", ErrQBlockTooLarge), false},
	"disabled":           {ErrQBlockDisabled, false},
	"local error":        {errors.New("cannot protect message"), false},
}

func TestQBlockConfirmableNotificationFirstPayloadFailureEndsTransfer(t *testing.T) {
	for name, tc := range q2SendFailures {
		t.Run(name, func(t *testing.T) {
			cc, engine, request := newNotificationTestEngine(t, func(err error) { t.Error(err) })
			registrationKey := qObservationKey(request.Token(), nil)
			cc.hook = func(*pool.Message) error { return tc.err }
			handled, err := engine.WriteNotification(newTestNotification(request, 1), nil)
			require.True(t, handled)
			require.ErrorIs(t, err, tc.err)
			require.NotContains(t, engine.q2Senders, q2TransferKey(request, nil), "a failed first payload ends the transfer")
			require.Empty(t, cc.jobs, "no body is scheduled after a failed first payload")

			handled, err = engine.WriteNotification(newTestNotification(request, 2), nil)
			require.True(t, handled)
			if !tc.removeObserver {
				require.Contains(t, engine.qObservations, registrationKey, "a payload the client did not reject keeps the observer")
				require.NoError(t, err)
				return
			}
			require.NotContains(t, engine.qObservations, registrationKey,
				"a notification that is not acknowledged removes the observer (RFC 7641 Section 4.5)")
			require.ErrorIs(t, err, ErrQBlockObservationCanceled, "the next notification for the removed observer fails")
			require.ErrorIs(t, err, context.Canceled)
			require.Empty(t, cc.sent)
			requireNoQRetained(t, engine)
		})
	}
}

// requireNoQRetained checks that the engine retains no transfer and no bytes.
func requireNoQRetained[C Client](t *testing.T, engine *Engine[C]) {
	t.Helper()
	engine.q2SendMu.Lock()
	defer engine.q2SendMu.Unlock()
	require.Zero(t, engine.qRetainedTransfers.Load(), "retained transfers")
	require.Zero(t, engine.qRetainedBytes.Load(), "retained bytes")
	require.Zero(t, engine.q2SendBytes, "retained Q-Block2 bytes")
}

func TestQBlockConfirmableNotificationReplacementCancelsFirstPayload(t *testing.T) {
	cc, engine, request := newNotificationTestEngine(t, func(err error) { t.Error(err) })
	started := make(chan context.Context, 1)
	cc.hook = func(msg *pool.Message) error {
		started <- msg.Context()
		select {
		case <-msg.Context().Done():
			return fmt.Errorf("write request: %w", msg.Context().Err())
		case <-time.After(5 * time.Second):
			return errors.New("the first payload was not canceled")
		}
	}
	firstDone := make(chan error, 1)
	go func() {
		_, err := engine.WriteNotification(newTestNotification(request, 1), nil)
		firstDone <- err
	}()
	firstContext := <-started
	cc.hook = func(msg *pool.Message) error {
		require.ErrorIs(t, firstContext.Err(), context.Canceled,
			"the replaced first payload must not stay in flight with the new one")
		return cc.asyncTestTransport.SendQBlock(msg)
	}

	handled, err := engine.WriteNotification(newTestNotification(request, 2), nil)
	require.True(t, handled)
	require.NoError(t, err)
	firstErr := <-firstDone
	require.ErrorIs(t, firstErr, ErrQBlockNotificationSuperseded)
	require.ErrorIs(t, firstErr, context.Canceled)
	require.Len(t, cc.sent, 1)
	require.Contains(t, engine.q2Senders, q2TransferKey(request, nil))
}

func TestQBlockConfirmableWakeSchedulesUnderLockAndSkipsFailures(t *testing.T) {
	cc := &asyncTestTransport{qTestTransport: &qTestTransport{
		testClient: newTestClient(), jobs: make(map[string]qBlockTestJob),
	}}
	var reported []error
	engine := New(cc, func(err error) { reported = append(reported, err) })
	defer engine.CloseQBlockTransfers()
	key, transfer, _ := startAsyncTestTransfer(t, cc, engine, "body")
	parked := make([]string, 0, 3)
	for i := range 3 {
		parked = append(parked, runAsyncTestRecovery(t, cc, engine, key, message.Token{byte(i)}))
	}

	scheduleErr := errors.New("schedule full")
	failures := 2
	cc.scheduleHook = func() error {
		if engine.q2SendMu.TryLock() {
			engine.q2SendMu.Unlock()
			t.Error("a woken job must be scheduled with q2SendMu held")
		}
		if failures > 0 {
			failures--
			return scheduleErr
		}
		return nil
	}
	engine.endQ2AsyncSend(key, transfer, nil, false)
	cc.scheduleHook = nil
	require.Len(t, cc.jobs, 1, "the job after the failed ones is woken")
	for jobKey := range cc.jobs {
		require.Contains(t, parked, jobKey)
	}
	requireAsyncWaiters(t, engine, transfer)
	require.Len(t, reported, 1, "the scheduling errors are reported once")
	require.ErrorIs(t, reported[0], scheduleErr)
}

func TestQBlockConfirmableCanceledSendIsNotReported(t *testing.T) {
	t.Run("closed", func(t *testing.T) {
		cc, engine := newAsyncTestEngine(t)
		key, _, bodyDone := startAsyncTestTransfer(t, cc, engine, "body")
		bodyDone(fmt.Errorf("write request: %w", net.ErrClosed))
		require.Contains(t, engine.q2Senders, key, "a closed connection is not a failed send")
	})
	t.Run("retired", func(t *testing.T) {
		cc, engine := newAsyncTestEngine(t)
		_, _, bodyDone := startAsyncTestTransfer(t, cc, engine, "body")
		engine.CloseQBlockTransfers()
		bodyDone(errors.New("ACK timeout"))
	})
}

type raceTestTransferKey struct{}

// lockedAsyncTransport is safe for concurrent use. It keeps the completion of
// each send for the test to call, and counts the sends of each transfer that
// await their completion.
type lockedAsyncTransport struct {
	*testClient
	mu          sync.Mutex
	pending     []func(error)
	inFlight    map[string]int
	maxInFlight int
}

func (c *lockedAsyncTransport) OpenQBlockExchange(context.Context, message.Token) (Exchange, error) {
	return nil, errors.New("not used")
}

func (c *lockedAsyncTransport) ScheduleQBlock(string, time.Time, func() error) error { return nil }
func (c *lockedAsyncTransport) CancelQBlock(string)                                  {}
func (c *lockedAsyncTransport) DelayQBlock(string, time.Time)                        {}
func (c *lockedAsyncTransport) SendQBlock(*pool.Message) error                       { return nil }

func (c *lockedAsyncTransport) SendQBlockAsync(msg *pool.Message, done func(error)) error {
	key, _ := msg.Context().Value(raceTestTransferKey{}).(string)
	c.mu.Lock()
	defer c.mu.Unlock()
	c.inFlight[key]++
	c.maxInFlight = max(c.maxInFlight, c.inFlight[key])
	c.pending = append(c.pending, func(err error) {
		c.mu.Lock()
		c.inFlight[key]--
		c.mu.Unlock()
		done(err)
	})
	return nil
}

func (c *lockedAsyncTransport) takePending() []func(error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	pending := c.pending
	c.pending = nil
	return pending
}

func TestQBlockConfirmableReleaseRacesRetirement(t *testing.T) {
	for _, retire := range []string{"expire", "close", "remove"} {
		t.Run(retire, func(t *testing.T) {
			cc := &lockedAsyncTransport{testClient: newTestClient(), inFlight: make(map[string]int)}
			engine := New(cc, func(error) {})
			defer engine.CloseQBlockTransfers()
			const transfers = 8
			keys := make([]string, transfers)
			generations := make([]*q2SendTransfer, transfers)
			for i := range keys {
				keys[i] = fmt.Sprintf("transfer-%d", i)
				response := pool.NewMessage(context.Background())
				response.SetCode(codes.Content)
				response.SetBody(bytes.NewReader(make([]byte, 64)))
				require.NoError(t, engine.cacheQBlock2Response(context.Background(), keys[i], keys[i], response,
					message.Confirmable, SZX16))
				generations[i] = engine.q2Senders[keys[i]]
			}
			run := func(i, j int) {
				job := &q2SetJob[*lockedAsyncTransport]{
					b: engine, transport: cc, key: keys[i], token: message.Token{byte(j)}, szx: SZX16,
					mode: message.Confirmable, nums: []int64{int64(j % 4)}, count: 4,
					recovery: j > 0, wholeBody: j == 0, generation: generations[i],
				}
				_ = job.run(context.WithValue(context.Background(), raceTestTransferKey{}, keys[i]))
			}
			// Each transfer starts with a send awaiting its ACK and parked jobs.
			for i := range keys {
				for j := range 3 {
					run(i, j)
				}
			}
			cc.mu.Lock()
			require.Len(t, cc.pending, transfers, "one pending send per transfer")
			cc.mu.Unlock()

			var jobs, wg sync.WaitGroup
			for i := range keys {
				for j := range 4 {
					jobs.Go(func() {
						for range 20 {
							run(i, j)
						}
					})
				}
			}
			stop := make(chan struct{})
			wg.Go(func() {
				// ACK the pending sends as they appear.
				for {
					for _, done := range cc.takePending() {
						done(nil)
					}
					select {
					case <-stop:
						return
					default:
						runtime.Gosched()
					}
				}
			})
			wg.Go(func() {
				switch retire {
				case "expire":
					engine.CheckExpirations(time.Now().Add(time.Hour))
				case "close":
					engine.CloseQBlockTransfers()
				case "remove":
					engine.q2SendMu.Lock()
					for _, key := range keys {
						engine.removeQ2SenderLocked(key)
					}
					engine.q2SendMu.Unlock()
				}
			})
			jobs.Wait()
			close(stop)
			wg.Wait()
			for _, done := range cc.takePending() {
				done(nil)
			}
			engine.CloseQBlockTransfers()
			cc.mu.Lock()
			require.Equal(t, 1, cc.maxInFlight, "at most one CON payload of a transfer awaits its ACK")
			cc.mu.Unlock()
			engine.q2SendMu.Lock()
			defer engine.q2SendMu.Unlock()
			require.Empty(t, engine.q2Senders)
			require.Zero(t, engine.q2AsyncRecoveryWaiters)
			for _, transfer := range generations {
				require.Empty(t, transfer.asyncWaiters)
			}
		})
	}
}

func TestQBlockConfirmableReleaseWakesRecoveryFirst(t *testing.T) {
	cc, engine := newAsyncTestEngine(t)
	key, transfer, _ := startAsyncTestTransfer(t, cc, engine, "body")
	body := &q2SetJob[*asyncTestTransport]{
		transport: cc, key: key, token: message.Token("body"), szx: SZX16,
		mode: message.Confirmable, nums: []int64{2}, count: 4, wholeBody: true,
	}
	require.NoError(t, engine.scheduleQ2Set(context.Background(), body, time.Now()))
	bodyJob := q2JobKey(key, nil, nil, false)
	runAsyncTestJob(t, cc, bodyJob)
	recoveryJob := runAsyncTestRecovery(t, cc, engine, key, message.Token("recovery"))
	requireAsyncWaiters(t, engine, transfer, bodyJob, recoveryJob)

	engine.endQ2AsyncSend(key, transfer, nil, false)
	require.Len(t, cc.jobs, 1, "one job is woken for the single send slot")
	require.Contains(t, cc.jobs, recoveryJob, "recovery answers a waiting client before the body goes on")
	requireAsyncWaiters(t, engine, transfer, bodyJob)
	engine.endQ2AsyncSend(key, transfer, nil, false)
	require.Contains(t, cc.jobs, bodyJob)
	requireAsyncWaiters(t, engine, transfer)
}

func TestQBlockConfirmableNotificationRecoveryWaitsForFirstPayloadACK(t *testing.T) {
	cc, engine, request := newNotificationTestEngine(t, func(err error) { t.Error(err) })
	key := q2TransferKey(request, nil)
	started, ack := make(chan struct{}), make(chan struct{})
	cc.hook = func(msg *pool.Message) error {
		close(started)
		select {
		case <-ack:
		case <-msg.Context().Done():
			return msg.Context().Err()
		}
		return cc.asyncTestTransport.SendQBlock(msg)
	}
	firstDone := make(chan error, 1)
	go func() {
		_, err := engine.WriteNotification(newTestNotification(request, 1), nil)
		firstDone <- err
	}()
	<-started

	token := message.Token("recovery")
	recovery := &q2SetJob[*notificationSendHookTransport]{
		transport: cc, key: key, token: token, szx: SZX16,
		mode: message.Confirmable, nums: []int64{2}, recovery: true,
	}
	recoveryJob := q2JobKey(key, token, recovery.nums, true)
	require.NoError(t, engine.scheduleQ2Set(context.Background(), recovery, time.Now()))
	job := cc.jobs[recoveryJob]
	delete(cc.jobs, recoveryJob)
	require.NoError(t, job.run())
	require.Empty(t, cc.sent, "recovery sends nothing before the first payload is acknowledged")
	require.Nil(t, cc.done)

	close(ack)
	require.NoError(t, <-firstDone)
	require.Len(t, cc.sent, 1)
	require.Contains(t, cc.jobs, recoveryJob, "the ACK wakes the recovery")
	job = cc.jobs[recoveryJob]
	delete(cc.jobs, recoveryJob)
	require.NoError(t, job.run())
	require.Len(t, cc.sent, 2)
	require.Equal(t, token, cc.sent[1].Token())
}

func TestQBlock2RetirementCancelsScheduledBodyJob(t *testing.T) {
	for name, retire := range map[string]func(*Engine[*qTestTransport]){
		"expired": func(engine *Engine[*qTestTransport]) { engine.CheckExpirations(time.Now().Add(time.Hour)) },
		"closed":  func(engine *Engine[*qTestTransport]) { engine.CloseQBlockTransfers() },
	} {
		t.Run(name, func(t *testing.T) {
			cc := &qTestTransport{testClient: newTestClient(), jobs: make(map[string]qBlockTestJob)}
			engine := New(cc, func(err error) { t.Error(err) })
			defer engine.CloseQBlockTransfers()
			response := pool.NewMessage(context.Background())
			response.SetCode(codes.Content)
			response.SetBody(bytes.NewReader(make([]byte, 64)))
			require.NoError(t, engine.cacheQBlock2Response(context.Background(), "body", "body", response,
				message.NonConfirmable, SZX16))
			require.NoError(t, engine.scheduleQ2Set(context.Background(), &q2SetJob[*qTestTransport]{
				transport: cc, key: "body", token: message.Token("body"), szx: SZX16,
				mode: message.NonConfirmable, nums: []int64{1}, count: 4, wholeBody: true,
			}, time.Now().Add(time.Minute)))
			require.Contains(t, cc.jobs, q2JobKey("body", nil, nil, false))
			retire(engine)
			require.Empty(t, cc.jobs, "a retired transfer must not keep its body job in the scheduler")
		})
	}
}

func TestQBlockConfirmableNotificationReplacedBeforeFirstPayloadIsBuilt(t *testing.T) {
	cc, engine, request := newNotificationTestEngine(t, func(err error) { t.Error(err) })
	key := q2TransferKey(request, nil)
	observation := engine.qObservations[qObservationKey(request.Token(), nil)]
	require.NotNil(t, observation)
	replaced := newTestNotification(request, 1)
	transfer, err := engine.cacheQBlock2Notification(replaced.Context(), key, observation.identity, replaced,
		message.Confirmable, observation, nil)
	require.NoError(t, err)
	handled, err := engine.WriteNotification(newTestNotification(request, 2), nil)
	require.True(t, handled)
	require.NoError(t, err)
	sent := len(cc.sent)

	err = engine.sendQ2Notification(replaced, cc, observation, message.Confirmable, transfer)
	require.ErrorIs(t, err, ErrQBlockNotificationSuperseded)
	require.Len(t, cc.sent, sent, "nothing of the replaced notification is sent")
}

func TestQBlockConfirmableNotificationStaysSupersededAfterReplacementFails(t *testing.T) {
	cc, engine, request := newNotificationTestEngine(t, func(err error) { t.Error(err) })
	started, replacementFailed := make(chan struct{}), make(chan struct{})
	cc.hook = func(msg *pool.Message) error {
		close(started)
		<-msg.Context().Done()
		// Resume only after the replacement has failed and was removed.
		<-replacementFailed
		return fmt.Errorf("write request: %w", msg.Context().Err())
	}
	firstDone := make(chan error, 1)
	go func() {
		_, err := engine.WriteNotification(newTestNotification(request, 1), nil)
		firstDone <- err
	}()
	<-started
	sendErr := errors.New("ACK timeout")
	cc.hook = func(*pool.Message) error { return sendErr }
	handled, err := engine.WriteNotification(newTestNotification(request, 2), nil)
	require.True(t, handled)
	require.ErrorIs(t, err, sendErr)
	require.NotContains(t, engine.q2Senders, q2TransferKey(request, nil))
	close(replacementFailed)
	require.ErrorIs(t, <-firstDone, ErrQBlockNotificationSuperseded)
}

func TestQBlock2RetirementCancelsScheduledRecoveryJobs(t *testing.T) {
	for name, retire := range map[string]func(*Engine[*asyncTestTransport], string){
		"expired": func(engine *Engine[*asyncTestTransport], _ string) {
			engine.CheckExpirations(time.Now().Add(time.Hour))
		},
		"closed": func(engine *Engine[*asyncTestTransport], _ string) { engine.CloseQBlockTransfers() },
		"removed": func(engine *Engine[*asyncTestTransport], key string) {
			engine.q2SendMu.Lock()
			engine.removeQ2SenderLocked(key)
			engine.q2SendMu.Unlock()
		},
	} {
		t.Run(name, func(t *testing.T) {
			cc, engine := newAsyncTestEngine(t)
			key, transfer, _ := startAsyncTestTransfer(t, cc, engine, "body")
			// A woken waiter and a recovery job scheduled for later.
			woken := runAsyncTestRecovery(t, cc, engine, key, message.Token("woken"))
			engine.endQ2AsyncSend(key, transfer, nil, false)
			require.Contains(t, cc.jobs, woken)
			later := &q2SetJob[*asyncTestTransport]{
				transport: cc, key: key, token: message.Token("later"), szx: SZX16,
				mode: message.Confirmable, nums: []int64{3}, recovery: true,
			}
			require.NoError(t, engine.scheduleQ2Set(context.Background(), later, time.Now().Add(time.Minute)))
			require.Len(t, cc.jobs, 2)

			retire(engine, key)
			require.Empty(t, cc.jobs, "a retired transfer must not keep recovery jobs in the scheduler")
		})
	}
}

func TestQBlock2RecoveryJobIsForgottenWhenItRuns(t *testing.T) {
	cc, engine := newAsyncTestEngine(t)
	key, transfer, bodyDone := startAsyncTestTransfer(t, cc, engine, "body")
	bodyDone(nil)
	clear(cc.jobs)
	runAsyncTestRecovery(t, cc, engine, key, message.Token("recovery"))
	engine.q2SendMu.Lock()
	defer engine.q2SendMu.Unlock()
	require.Empty(t, transfer.recoveryJobs, "a recovery job that ran is no longer tracked")
}

func TestQBlock2RecoveryJobIsForgottenWhenSchedulingFails(t *testing.T) {
	cc := &asyncTestTransport{qTestTransport: &qTestTransport{
		testClient: newTestClient(), jobs: make(map[string]qBlockTestJob),
	}}
	scheduleErr := errors.New("schedule full")
	var reported []error
	engine := New(cc, func(err error) { reported = append(reported, err) })
	defer engine.CloseQBlockTransfers()
	key, transfer, _ := startAsyncTestTransfer(t, cc, engine, "body")
	for i := range 3 {
		runAsyncTestRecovery(t, cc, engine, key, message.Token{'w', byte(i)})
	}
	cc.scheduleHook = func() error { return scheduleErr }

	// Recovery requests while the scheduler is full.
	for i := range 4 {
		recovery := &q2SetJob[*asyncTestTransport]{
			transport: cc, key: key, token: message.Token{'r', byte(i)}, szx: SZX16,
			mode: message.Confirmable, nums: []int64{int64(i % 4)}, recovery: true,
		}
		require.ErrorIs(t, engine.scheduleQ2Set(context.Background(), recovery, time.Now()), scheduleErr)
	}
	// Parked recovery jobs woken while the scheduler is full.
	engine.endQ2AsyncSend(key, transfer, nil, false)
	require.Len(t, reported, 1)
	requireAsyncWaiters(t, engine, transfer)

	engine.q2SendMu.Lock()
	defer engine.q2SendMu.Unlock()
	require.Empty(t, transfer.recoveryJobs, "a job that could not be scheduled is not tracked")
}

func TestQBlock2RecoveryJobForgetsOnlyItself(t *testing.T) {
	cc, engine := newAsyncTestEngine(t)
	key, _, _ := startAsyncTestTransfer(t, cc, engine, "body")
	token := message.Token("recovery")
	schedule := func() {
		require.NoError(t, engine.scheduleQ2Set(context.Background(), &q2SetJob[*asyncTestTransport]{
			transport: cc, key: key, token: token, szx: SZX16,
			mode: message.Confirmable, nums: []int64{2}, recovery: true,
		}, time.Now().Add(time.Minute)))
	}
	jobKey := q2JobKey(key, token, []int64{2}, true)
	schedule()
	// The worker takes the job off the scheduler; before it runs, a request
	// schedules a successor with the same key.
	first := cc.jobs[jobKey]
	delete(cc.jobs, jobKey)
	schedule()
	require.Contains(t, cc.jobs, jobKey)
	require.NoError(t, first.run())

	engine.CheckExpirations(time.Now().Add(time.Hour))
	require.NotContains(t, cc.jobs, jobKey, "retirement cancels the successor")
}

func TestQBlock2RecoveryJobKeptBySchedulerLeavesNoEntry(t *testing.T) {
	cc, engine := newAsyncTestEngine(t)
	key, transfer, _ := startAsyncTestTransfer(t, cc, engine, "body")
	token := message.Token("recovery")
	schedule := func(deadline time.Time) {
		require.NoError(t, engine.scheduleQ2Set(context.Background(), &q2SetJob[*asyncTestTransport]{
			transport: cc, key: key, token: token, szx: SZX16,
			mode: message.Confirmable, nums: []int64{2}, recovery: true,
		}, deadline))
	}
	jobKey := q2JobKey(key, token, []int64{2}, true)
	schedule(time.Now().Add(time.Minute))
	// The scheduler keeps the queued job; the later callback never runs.
	schedule(time.Now().Add(2 * time.Minute))
	runAsyncTestJob(t, cc, jobKey)

	engine.q2SendMu.Lock()
	defer engine.q2SendMu.Unlock()
	require.Empty(t, transfer.recoveryJobs, "no entry is left for a job the scheduler did not keep")
}

// A CON payload of a notification body that is not acknowledged after its
// last retransmission, or rejected with a Reset, removes the client from the
// observers (RFC 7641 Section 4.5), as a failed first payload does by failing
// WriteNotification: the next notification for the observation then fails.
// Any other failure ends the transfer but keeps the observer.
func TestQBlockConfirmableNotificationBodyFailureCancelsObservation(t *testing.T) {
	for name, tc := range q2SendFailures {
		t.Run(name, func(t *testing.T) {
			var reported []error
			cc, engine, request := newNotificationTestEngine(t, func(err error) { reported = append(reported, err) })
			key := q2TransferKey(request, nil)
			registrationKey := qObservationKey(request.Token(), nil)

			handled, err := engine.WriteNotification(newTestNotification(request, 1), nil)
			require.True(t, handled)
			require.NoError(t, err)
			require.Len(t, cc.sent, 1)
			for jobKey := range cc.jobs {
				runAsyncTestJob(t, cc.asyncTestTransport, jobKey)
			}
			require.Len(t, cc.sent, 2, "the body goes on with a CON payload")
			require.NotNil(t, cc.done)

			cc.done(tc.err)
			require.Len(t, reported, 1)
			require.ErrorIs(t, reported[0], tc.err)
			require.NotContains(t, engine.q2Senders, key, "a failed CON payload ends the transfer")

			handled, err = engine.WriteNotification(newTestNotification(request, 2), nil)
			require.True(t, handled)
			if !tc.removeObserver {
				require.Contains(t, engine.qObservations, registrationKey, "a payload the client did not reject keeps the observer")
				require.NoError(t, err)
				return
			}
			require.NotContains(t, engine.qObservations, registrationKey,
				"a notification that is not acknowledged removes the observer")
			require.ErrorIs(t, err, ErrQBlockObservationCanceled, "the next notification for the removed observer fails")
			require.Len(t, cc.sent, 2)
			requireNoQRetained(t, engine)
		})
	}
}

// A CON payload of a notification that times out after the client registered
// again with the same token leaves the newer registration in place.
func TestQBlockConfirmableNotificationBodyFailureKeepsNewerRegistration(t *testing.T) {
	sendErr := fmt.Errorf("cannot write request: %w", ErrMessageNotAcknowledged)
	var reported []error
	cc, engine, request := newNotificationTestEngine(t, func(err error) { reported = append(reported, err) })
	registrationKey := qObservationKey(request.Token(), nil)

	handled, err := engine.WriteNotification(newTestNotification(request, 1), nil)
	require.True(t, handled)
	require.NoError(t, err)
	for jobKey := range cc.jobs {
		runAsyncTestJob(t, cc.asyncTestTransport, jobKey)
	}
	require.Len(t, cc.sent, 2, "the body goes on with a CON payload")
	require.NotNil(t, cc.done)
	old := engine.qObservations[registrationKey]

	require.NoError(t, engine.registerQObservation(request, nil, SZX16, nil))
	newer := engine.qObservations[registrationKey]
	require.NotSame(t, old, newer)

	cc.done(sendErr)
	require.Empty(t, reported, "the payload of a dropped body ends nothing")
	require.Same(t, newer, engine.qObservations[registrationKey], "the newer registration stays")

	handled, err = engine.WriteNotification(newTestNotification(request, 2), nil)
	require.True(t, handled)
	require.NoError(t, err, "notifications for the newer registration go on")
}

// A CON payload that the transport reports as not acknowledged after a newer
// notification of the same observation replaced its transfer still removes
// the observer: the failure is not lost (RFC 7641 Section 4.5).
func TestQBlockConfirmableNotificationFailureAfterReplacementRemovesObserver(t *testing.T) {
	var reported []error
	cc, engine, request := newNotificationTestEngine(t, func(err error) { reported = append(reported, err) })
	key := q2TransferKey(request, nil)
	registrationKey := qObservationKey(request.Token(), nil)

	handled, err := engine.WriteNotification(newTestNotification(request, 1), nil)
	require.True(t, handled)
	require.NoError(t, err)
	old := engine.q2Senders[key]
	require.NotNil(t, old)
	cc.hook = func(*pool.Message) error { return nil }
	handled, err = engine.WriteNotification(newTestNotification(request, 2), nil)
	require.True(t, handled)
	require.NoError(t, err)
	require.NotSame(t, old, engine.q2Senders[key])

	require.False(t, engine.endQ2AsyncSend(key, old, fmt.Errorf("cannot write request: %w", ErrMessageNotAcknowledged), true),
		"the replaced transfer is not ended again")
	require.NotContains(t, engine.qObservations, registrationKey, "the observer is removed")
	require.NotContains(t, engine.q2Senders, key, "the newer body ends with its observer")
	require.Empty(t, reported)
	handled, err = engine.WriteNotification(newTestNotification(request, 3), nil)
	require.True(t, handled)
	require.ErrorIs(t, err, ErrQBlockObservationCanceled)
	requireNoQRetained(t, engine)
}

// A recovery payload answers a client request for missing blocks, not a
// notification: its failure ends the transfer but keeps the observer.
func TestQBlockConfirmableRecoveryFailureKeepsObserver(t *testing.T) {
	cc, engine, request := newNotificationTestEngine(t, func(err error) { t.Error(err) })
	key := q2TransferKey(request, nil)
	registrationKey := qObservationKey(request.Token(), nil)
	handled, err := engine.WriteNotification(newTestNotification(request, 1), nil)
	require.True(t, handled)
	require.NoError(t, err)
	transfer := engine.q2Senders[key]
	require.NotNil(t, transfer)
	engine.q2SendMu.Lock()
	transfer.asyncSendPending = true
	engine.q2SendMu.Unlock()

	require.True(t, engine.endQ2AsyncSend(key, transfer, fmt.Errorf("cannot write request: %w", ErrMessageNotAcknowledged), false))
	require.NotContains(t, engine.q2Senders, key, "the failed payload ends the transfer")
	require.Contains(t, engine.qObservations, registrationKey, "the observer stays")
	cc.hook = func(*pool.Message) error { return nil }
	handled, err = engine.WriteNotification(newTestNotification(request, 2), nil)
	require.True(t, handled)
	require.NoError(t, err)
}

// A transfer whose observation was replaced by a newer registration with the
// same token does not cancel that registration.
func TestQBlockCancelNotificationObservationKeepsNewerRegistration(t *testing.T) {
	_, engine, request := newNotificationTestEngine(t, func(err error) { t.Error(err) })
	registrationKey := qObservationKey(request.Token(), nil)
	stale := &q2SendTransfer{observation: engine.qObservations[registrationKey]}
	require.NoError(t, engine.registerQObservation(request, nil, SZX16, nil))
	newer := engine.qObservations[registrationKey]
	require.NotSame(t, stale.observation, newer)

	engine.q2SendMu.Lock()
	engine.cancelQNotificationObservationLocked(stale)
	engine.q2SendMu.Unlock()
	require.Same(t, newer, engine.qObservations[registrationKey])
}

// A newer notification whose first CON payload is still pending when the
// observer is removed fails with ErrQBlockObservationCanceled, as later ones
// do.
func TestQBlockConfirmableNotificationInFlightFailsWithCanceledObservation(t *testing.T) {
	cc, engine, request := newNotificationTestEngine(t, func(err error) { t.Error(err) })
	key := q2TransferKey(request, nil)
	handled, err := engine.WriteNotification(newTestNotification(request, 1), nil)
	require.True(t, handled)
	require.NoError(t, err)
	old := engine.q2Senders[key]
	require.NotNil(t, old)

	started := make(chan struct{})
	cc.hook = func(msg *pool.Message) error {
		close(started)
		<-msg.Context().Done()
		return msg.Context().Err()
	}
	result := make(chan error, 1)
	go func() {
		_, writeErr := engine.WriteNotification(newTestNotification(request, 2), nil)
		result <- writeErr
	}()
	<-started
	engine.endQ2AsyncSend(key, old, fmt.Errorf("cannot write request: %w", ErrMessageNotAcknowledged), true)
	select {
	case err = <-result:
	case <-time.After(time.Second):
		require.FailNow(t, "the pending first payload was not canceled")
	}
	require.ErrorIs(t, err, ErrQBlockObservationCanceled)
	requireNoQRetained(t, engine)
}

// A confirmable notification is still sent when its body expires: whether the
// client acknowledges it decides on the observation.
func TestQBlockConfirmableNotificationOutlivesItsBody(t *testing.T) {
	for name, tc := range map[string]struct {
		sendErr error
		want    error
		keeps   bool
	}{
		"acknowledged":     {want: errQNotificationExpired, keeps: true},
		"not acknowledged": {sendErr: ErrMessageNotAcknowledged, want: ErrMessageNotAcknowledged},
	} {
		t.Run("first payload "+name, func(t *testing.T) {
			cc, engine, request := newNotificationTestEngine(t, func(err error) { t.Error(err) })
			cc.hook = func(msg *pool.Message) error {
				requireExpiredWithPendingPayload(t, engine, q2TransferKey(request, nil))
				require.NoError(t, msg.Context().Err(), "the payload is still sent")
				return tc.sendErr
			}
			_, err := engine.WriteNotification(newTestNotification(request, 1), nil)
			require.ErrorIs(t, err, tc.want)
			require.Empty(t, cc.jobs)
			requireQObservationAfterExpiry(t, engine, tc.keeps)
		})
		t.Run("later payload "+name, func(t *testing.T) {
			cc, engine, request := newNotificationTestEngine(t, func(err error) { require.ErrorIs(t, err, tc.sendErr) })
			key := q2TransferKey(request, nil)
			_, err := engine.WriteNotification(newTestNotification(request, 1), nil)
			require.NoError(t, err)
			runAsyncTestJob(t, cc.asyncTestTransport, q2JobKey(key, nil, nil, false))
			requireExpiredWithPendingPayload(t, engine, key)
			require.NoError(t, cc.sendContext.Err(), "the payload is still sent")
			cc.done(tc.sendErr)
			for job := range cc.jobs {
				runAsyncTestJob(t, cc.asyncTestTransport, job)
			}
			require.Len(t, cc.sent, 2, "nothing more of an expired body is sent")
			requireQObservationAfterExpiry(t, engine, tc.keeps)
		})
	}
}

// requireExpiredWithPendingPayload expires the body of key, and checks that it
// is released while its pending payload keeps the transfer.
func requireExpiredWithPendingPayload[C Client](t *testing.T, engine *Engine[C], key string) {
	t.Helper()
	transfer := engine.q2Senders[key]
	require.NotNil(t, transfer)
	transfer.expires = time.Now().Add(-time.Second)
	for range 2 {
		engine.CheckExpirations(time.Now())
		require.Same(t, transfer, engine.q2Senders[key])
		require.Nil(t, transfer.message.Body())
		require.Zero(t, engine.q2SendBytes)
	}
}

func requireQObservationAfterExpiry[C Client](t *testing.T, engine *Engine[C], kept bool) {
	t.Helper()
	engine.CheckExpirations(time.Now())
	require.Empty(t, engine.q2Senders)
	require.Equal(t, kept, len(engine.qObservations) == 1)
	requireNoQRetained(t, engine)
}

func TestQBlockConfirmableNotificationWithoutBodyIsCanceled(t *testing.T) {
	type testEngine = Engine[*notificationSendHookTransport]
	for name, tc := range map[string]struct {
		end  func(*testing.T, *testEngine, *pool.Message)
		want error
	}{
		"observation canceled": {func(_ *testing.T, engine *testEngine, request *pool.Message) {
			engine.CancelQBlockObservation(request.Token(), nil)
		}, ErrQBlockObservationCanceled},
		"replaced": {func(t *testing.T, engine *testEngine, request *pool.Message) {
			_, err := engine.WriteNotification(newTestNotification(request, 2), nil)
			require.NoError(t, err)
		}, ErrQBlockNotificationSuperseded},
		"connection closed": {func(_ *testing.T, engine *testEngine, _ *pool.Message) {
			engine.CloseQBlockTransfers()
		}, context.Canceled},
	} {
		t.Run(name, func(t *testing.T) {
			cc, engine, request := newNotificationTestEngine(t, func(err error) { t.Error(err) })
			cc.hook = func(msg *pool.Message) error {
				requireExpiredWithPendingPayload(t, engine, q2TransferKey(request, nil))
				tc.end(t, engine, request)
				return msg.Context().Err()
			}
			_, err := engine.WriteNotification(newTestNotification(request, 1), nil)
			require.ErrorIs(t, err, tc.want)
		})
	}
}

// A payload sent again on request says nothing of the observation, so it ends
// with the body.
func TestQBlockConfirmableNotificationRecoveryEndsWithItsBody(t *testing.T) {
	cc, engine, request := newNotificationTestEngine(t, func(err error) { t.Error(err) })
	key := q2TransferKey(request, nil)
	_, err := engine.WriteNotification(newTestNotification(request, 1), nil)
	require.NoError(t, err)
	token := message.Token("recovery")
	require.NoError(t, engine.scheduleQ2Set(context.Background(), &q2SetJob[*notificationSendHookTransport]{
		transport: cc, key: key, token: token, szx: SZX16,
		mode: message.Confirmable, nums: []int64{2}, recovery: true,
	}, time.Now()))
	runAsyncTestJob(t, cc.asyncTestTransport, q2JobKey(key, token, []int64{2}, true))

	engine.q2Senders[key].expires = time.Now().Add(-time.Second)
	engine.CheckExpirations(time.Now())
	require.ErrorIs(t, cc.sendContext.Err(), context.Canceled)
	requireQObservationAfterExpiry(t, engine, true)
}

// An expired body that is kept for its pending payload refuses no request of
// the other message type, just as if it were gone.
func TestQBlockExpiredNotificationAllowsOtherRequestType(t *testing.T) {
	cc, engine, request := newNotificationTestEngine(t, func(err error) { t.Error(err) })
	key := q2TransferKey(request, nil)
	request.SetType(message.NonConfirmable)
	cc.hook = func(*pool.Message) error {
		_, err := engine.q2ResponseKey(request, q2ResponseLoadContext{})
		require.ErrorIs(t, err, errQBlockBadOption)
		requireExpiredWithPendingPayload(t, engine, key)
		found, err := engine.q2ResponseKey(request, q2ResponseLoadContext{})
		require.NoError(t, err)
		require.Equal(t, key, found)
		return nil
	}
	_, err := engine.WriteNotification(newTestNotification(request, 1), nil)
	require.ErrorIs(t, err, errQNotificationExpired)
}
