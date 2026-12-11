package qblock

import (
	"bytes"
	"context"
	"errors"
	"fmt"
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
		"timeout": errors.New("ACK timeout"),
		// Stands for udp/client.ErrMessageReset, which this package cannot import.
		"reset": errors.New("message rejected by peer with Reset"),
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

// notificationSendHookTransport runs hook while the first payload of a
// notification is being sent.
type notificationSendHookTransport struct {
	*asyncTestTransport
	hook func()
}

func (c *notificationSendHookTransport) SendQBlock(msg *pool.Message) error {
	if hook := c.hook; hook != nil {
		c.hook = nil
		hook()
	}
	return c.asyncTestTransport.SendQBlock(msg)
}

func TestQBlockConfirmableNotificationFirstPayloadHoldsSend(t *testing.T) {
	cc := &notificationSendHookTransport{asyncTestTransport: &asyncTestTransport{qTestTransport: &qTestTransport{
		testClient: newTestClient(), jobs: make(map[string]qBlockTestJob),
	}}}
	engine := New(cc, func(err error) { t.Error(err) })
	defer engine.CloseQBlockTransfers()
	request := pool.NewMessage(context.Background())
	request.SetCode(codes.GET)
	request.SetToken([]byte("observe"))
	request.SetObserve(0)
	require.NoError(t, engine.registerQObservation(request, nil, SZX16))
	key := q2TransferKey(request, nil)

	token := message.Token("recovery")
	recovery := &q2SetJob[*notificationSendHookTransport]{
		transport: cc, key: key, token: token, szx: SZX16,
		mode: message.Confirmable, nums: []int64{2}, recovery: true,
	}
	recoveryJob := q2JobKey(key, token, recovery.nums, true)
	cc.hook = func() {
		require.NoError(t, engine.scheduleQ2Set(context.Background(), recovery, time.Now()))
		job := cc.jobs[recoveryJob]
		delete(cc.jobs, recoveryJob)
		require.NoError(t, job.run())
		require.Empty(t, cc.sent, "recovery waits for the first payload of the notification")
	}

	notification := pool.NewMessage(context.Background())
	notification.SetCode(codes.Content)
	notification.SetType(message.Confirmable)
	notification.SetToken(request.Token())
	notification.SetObserve(1)
	notification.SetBody(bytes.NewReader(make([]byte, 64)))
	handled, err := engine.WriteNotification(notification, nil)
	require.True(t, handled)
	require.NoError(t, err)
	require.Len(t, cc.sent, 1)
	require.Contains(t, cc.jobs, recoveryJob, "the recovery is woken after the first payload")
}

// lockedAsyncTransport is safe for concurrent use. It keeps the completion of
// each send for the test to call.
type lockedAsyncTransport struct {
	*testClient
	mu        sync.Mutex
	scheduled int
	pending   []func(error)
}

func (c *lockedAsyncTransport) OpenQBlockExchange(context.Context, message.Token) (Exchange, error) {
	return nil, errors.New("not used")
}

func (c *lockedAsyncTransport) ScheduleQBlock(string, time.Time, func() error) error {
	c.mu.Lock()
	c.scheduled++
	c.mu.Unlock()
	return nil
}
func (c *lockedAsyncTransport) CancelQBlock(string)           {}
func (c *lockedAsyncTransport) DelayQBlock(string, time.Time) {}
func (c *lockedAsyncTransport) SendQBlock(*pool.Message) error {
	return nil
}

func (c *lockedAsyncTransport) SendQBlockAsync(_ *pool.Message, done func(error)) error {
	c.mu.Lock()
	c.pending = append(c.pending, done)
	c.mu.Unlock()
	return nil
}

func TestQBlockConfirmableReleaseRacesRetirement(t *testing.T) {
	for _, retire := range []string{"expire", "close", "remove"} {
		t.Run(retire, func(t *testing.T) {
			cc := &lockedAsyncTransport{testClient: newTestClient()}
			engine := New(cc, func(error) {})
			defer engine.CloseQBlockTransfers()
			const transfers = 8
			keys := make([]string, transfers)
			for i := range keys {
				keys[i] = fmt.Sprintf("transfer-%d", i)
				response := pool.NewMessage(context.Background())
				response.SetCode(codes.Content)
				response.SetBody(bytes.NewReader(make([]byte, 64)))
				require.NoError(t, engine.cacheQBlock2Response(context.Background(), keys[i], keys[i], response,
					message.Confirmable))
			}
			engine.q2SendMu.Lock()
			generations := make([]*q2SendTransfer, transfers)
			for i, key := range keys {
				generations[i] = engine.q2Senders[key]
			}
			engine.q2SendMu.Unlock()

			job := func(i, j int) *q2SetJob[*lockedAsyncTransport] {
				return &q2SetJob[*lockedAsyncTransport]{
					b: engine, transport: cc, key: keys[i], token: message.Token{byte(j)}, szx: SZX16,
					mode: message.Confirmable, nums: []int64{int64(j % 4)}, count: 4,
					recovery: j > 0, wholeBody: j == 0, generation: generations[i],
				}
			}
			// Each transfer starts with a send awaiting its ACK and parked jobs.
			for i := range keys {
				for j := range 3 {
					require.NoError(t, job(i, j).run(context.Background()))
				}
			}
			takePending := func() []func(error) {
				cc.mu.Lock()
				defer cc.mu.Unlock()
				pending := cc.pending
				cc.pending = nil
				return pending
			}
			acked := takePending()
			require.Len(t, acked, transfers)

			var wg sync.WaitGroup
			for _, done := range acked {
				wg.Go(func() { done(nil) })
			}
			for i, key := range keys {
				for j := range 4 {
					wg.Go(func() {
						for range 20 {
							_ = job(i, j).run(context.Background())
						}
					})
				}
				wg.Go(func() {
					for range 20 {
						engine.endQ2AsyncSend(key, generations[i], nil)
					}
				})
			}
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
			wg.Wait()
			for _, done := range takePending() {
				done(nil)
			}
			engine.CloseQBlockTransfers()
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

	engine.endQ2AsyncSend(key, transfer, nil)
	require.Len(t, cc.jobs, 1, "one job is woken for the single send slot")
	require.Contains(t, cc.jobs, recoveryJob, "recovery answers a waiting client before the body goes on")
	requireAsyncWaiters(t, engine, transfer, bodyJob)
	engine.endQ2AsyncSend(key, transfer, nil)
	require.Contains(t, cc.jobs, bodyJob)
	requireAsyncWaiters(t, engine, transfer)
}
