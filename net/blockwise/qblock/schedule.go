package qblock

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"net"
	"sync"
	"time"

	"github.com/plgd-dev/go-coap/v3/internal/writecontext"
	"github.com/plgd-dev/go-coap/v3/message"
	"github.com/plgd-dev/go-coap/v3/message/pool"
	"github.com/plgd-dev/go-coap/v3/net/blockwise/internal/blocks"
)

type q2SetJob[C Client] struct {
	b                   *Engine[C]
	transport           Transport
	key                 string
	token               message.Token
	szx                 SZX
	mode                message.Type
	nums                []int64
	count               int64
	wholeBody, recovery bool
	generation          *q2SendTransfer
}

func q2JobKey(key string, token message.Token, nums []int64, recovery bool) string {
	jobKey := "q2:" + key
	if !recovery {
		return jobKey
	}
	var recoveryKey bytes.Buffer
	blocks.WriteExchangeKeyPart(&recoveryKey, token)
	for _, num := range nums {
		var encoded [4]byte
		binary.BigEndian.PutUint32(encoded[:], uint32(num)) // #nosec G115 -- requested NUMs were validated as 20-bit values.
		recoveryKey.Write(encoded[:])
	}
	return jobKey + ":recovery:" + recoveryKey.String()
}

// q2BodyContext returns the context that the payloads of a body after the first
// are sent with. They are sent after the call that started the body returned,
// and its caller often ends ctx then, so only the values of ctx are kept, such as
// the OSCORE exchange that each payload must be protected for. The body ends
// with its transfer (see q2SetJob.current and bindQ2PendingSend) or with the
// connection.
func q2BodyContext(ctx context.Context) context.Context {
	if ctx == nil {
		return context.Background()
	}
	return context.WithoutCancel(ctx)
}

func (b *Engine[C]) scheduleQ2Set(ctx context.Context, job *q2SetJob[C], deadline time.Time) error {
	if ctx == nil {
		ctx = context.Background()
	}
	b.q2SendMu.Lock()
	defer b.q2SendMu.Unlock()
	generation := b.q2Senders[job.key]
	if generation == nil || job.generation != nil && generation != job.generation {
		return nil
	}
	// A newer notification of the other type may have replaced the transfer
	// the request was checked against (RFC 7641 Section 4.5); its payloads
	// are never sent with the type of the request.
	if generation.mode != job.mode {
		return nil
	}
	job.b, job.generation = b, generation
	job.token = bytes.Clone(job.token)
	jobKey := q2JobKey(job.key, job.token, job.nums, job.recovery)
	run := func() error { return job.run(ctx) }
	if job.recovery {
		return b.scheduleQ2RecoveryJobLocked(generation, job.transport, jobKey, deadline, run)
	}
	return job.transport.ScheduleQBlock(jobKey, deadline, run)
}

// q2RecoveryJob is a scheduled recovery job of a transfer. Each schedule has
// its own entry, so that a job that already left the scheduler forgets only
// itself and not a successor with the same key.
type q2RecoveryJob struct {
	transport Transport
}

// scheduleQ2RecoveryJobLocked schedules a recovery job of transfer and tracks
// it, so that retiring the transfer removes it from the connection scheduler.
// The job forgets its entry when it runs. Nothing is tracked when scheduling
// fails, or when the scheduler keeps an earlier job with the same key, whose
// own entry stays. q2SendMu must be held, so the entry is in place before the
// job can run.
func (b *Engine[C]) scheduleQ2RecoveryJobLocked(transfer *q2SendTransfer, transport Transport, jobKey string,
	deadline time.Time, run func() error,
) error {
	tracked := &q2RecoveryJob{transport: transport}
	kept, err := scheduleQBlockKept(transport, jobKey, deadline, func() error {
		b.q2SendMu.Lock()
		if transfer.recoveryJobs[jobKey] == tracked {
			delete(transfer.recoveryJobs, jobKey)
		}
		b.q2SendMu.Unlock()
		return run()
	})
	if err != nil || kept {
		return err
	}
	if transfer.recoveryJobs == nil {
		transfer.recoveryJobs = make(map[string]*q2RecoveryJob)
	}
	transfer.recoveryJobs[jobKey] = tracked
	return nil
}

func (s *q2SetJob[C]) current() bool {
	s.b.q2SendMu.Lock()
	defer s.b.q2SendMu.Unlock()
	return s.b.q2Senders[s.key] == s.generation
}

func (s *q2SetJob[C]) reschedule(ctx context.Context, nums []int64, deadline time.Time) error {
	next := *s
	next.nums = nums
	return s.b.scheduleQ2Set(ctx, &next, deadline)
}

func (s *q2SetJob[C]) recoveryDeadline() time.Time {
	if !s.wholeBody || s.mode != message.NonConfirmable {
		return time.Time{}
	}
	s.b.q2SendMu.Lock()
	defer s.b.q2SendMu.Unlock()
	if s.b.q2Senders[s.key] == s.generation {
		return s.generation.recoveryUntil
	}
	return time.Time{}
}

func (s *q2SetJob[C]) response(ctx context.Context, num int64) (*pool.Message, error) {
	response, _, err := s.b.buildQBlock2ResponseFrom(ctx, s.key, s.token, s.szx, num, s.generation)
	if err != nil {
		return nil, err
	}
	response.SetType(s.mode)
	if s.recovery {
		response.Remove(message.Observe)
	}
	// Payloads sent for missing-block requests count for the sent prefix too:
	// a client whose Continue was lost asks for the missing set and then
	// continues after it (RFC 9177 Section 4.4). A payload at another block
	// size than the one the progress counts in is not recorded (markSent).
	// Neither is a payload over the datagram budget of the connection, which
	// Transport.SendQBlock rejects without writing it: its NUM, as it grows,
	// may take one more byte than that of the payload before it. It is
	// checked as it is sent, without Observe for a recovery job.
	fits := !s.b.q2OverDatagramBudget(response)
	s.b.q2SendMu.Lock()
	if fits && s.b.q2Senders[s.key] == s.generation && s.generation.markSent(s.szx, num) {
		if s.wholeBody {
			s.generation.sentThrough = max(s.generation.sentThrough, num)
		}
		s.generation.raiseSentThroughLocked(s.b.config.MaxPayloads)
	}
	s.b.q2SendMu.Unlock()
	return response, nil
}

func (s *q2SetJob[C]) send(ctx context.Context, num int64) error {
	response, err := s.response(ctx, num)
	if err != nil {
		return err
	}
	defer s.b.cc.ReleaseMessage(response)
	return s.transport.SendQBlock(response)
}

// q2MaxAsyncRecoveryWaiters bounds the recovery jobs parked per transfer
// behind an unacknowledged CON payload; q2MaxEngineAsyncRecoveryWaiters bounds
// them per engine. Further recovery is left to the client, which asks again for
// the blocks still missing (RFC 9177 Section 4.4).
const (
	q2MaxAsyncRecoveryWaiters       = 8
	q2MaxEngineAsyncRecoveryWaiters = 128
)

// claimAsyncSend reserves the single CON payload a transfer may have awaiting
// an ACK. A job that finds one pending is parked on the transfer, outside the
// connection scheduler, and endQ2AsyncSend wakes it. Nothing is sent or parked
// for a transfer past its lifetime.
func (s *q2SetJob[C]) claimAsyncSend(ctx context.Context) bool {
	s.b.q2SendMu.Lock()
	defer s.b.q2SendMu.Unlock()
	transfer := s.generation
	if s.b.q2Senders[s.key] != transfer || !transfer.expires.After(time.Now()) {
		return false
	}
	if !transfer.asyncSendPending {
		transfer.asyncSendPending, transfer.recoverySendPending = true, s.recovery
		return true
	}
	jobKey := q2JobKey(s.key, s.token, s.nums, s.recovery)
	if _, parked := transfer.asyncWaiters[jobKey]; !parked && s.recovery {
		if transfer.asyncRecoveryWaiters >= q2MaxAsyncRecoveryWaiters ||
			s.b.q2AsyncRecoveryWaiters >= q2MaxEngineAsyncRecoveryWaiters {
			return false
		}
		transfer.asyncRecoveryWaiters++
		s.b.q2AsyncRecoveryWaiters++
	}
	if transfer.asyncWaiters == nil {
		transfer.asyncWaiters = make(map[string]q2AsyncWaiter)
	}
	transfer.asyncWaiters[jobKey] = q2AsyncWaiter{
		transport: s.transport, run: func() error { return s.run(ctx) }, recovery: s.recovery,
	}
	return false
}

// takeQ2AsyncWaiterLocked removes the next parked job of transfer. Recovery
// goes before the body, as it answers a client that is already waiting. A
// client that keeps asking for blocks can so delay the rest of its own body,
// but no other transfer.
func (b *Engine[C]) takeQ2AsyncWaiterLocked(transfer *q2SendTransfer) (string, q2AsyncWaiter, bool) {
	next, found := "", false
	for key, waiter := range transfer.asyncWaiters {
		if !found || waiter.recovery && !transfer.asyncWaiters[next].recovery {
			next, found = key, true
		}
	}
	if !found {
		return "", q2AsyncWaiter{}, false
	}
	waiter := transfer.asyncWaiters[next]
	delete(transfer.asyncWaiters, next)
	if waiter.recovery {
		transfer.asyncRecoveryWaiters--
		b.q2AsyncRecoveryWaiters--
	}
	return next, waiter, true
}

// isQ2SendFailure reports a CON payload that was not acknowledged, as opposed
// to one canceled because its transfer was retired or its connection closed.
func isQ2SendFailure(err error) bool {
	return err != nil && !errors.Is(err, context.Canceled) && !errors.Is(err, net.ErrClosed)
}

// isQ2ObserverGone reports a CON payload that the client rejected with a
// Reset or did not acknowledge after its last retransmission: only these
// remove the client from the observers (RFC 7641 Section 4.5). A payload that
// was not sent at all, such as one failing a local check or still waiting for
// NSTART when its context ended, leaves the observer registered.
func isQ2ObserverGone(err error) bool {
	return errors.Is(err, ErrMessageNotAcknowledged) || errors.Is(err, ErrMessageReset)
}

// endQ2AsyncSend ends the pending CON payload of transfer and reports whether
// a failure ended the transfer. A payload that failed, for example timed out
// or was rejected with a Reset, ends it: the server stops sending the body
// (RFC 9177 Section 4.4) and cancels the exchange (RFC 7252 Section 4.2).
// Otherwise the next parked job is woken. It is scheduled with q2SendMu held,
// so that removeQ2SenderLocked cannot run between the check that the transfer
// is current and the insert.
//
// When mayRemoveObserver is set (the payload belongs to a notification body,
// not to a recovery answer) and the client rejected the payload or did not
// acknowledge it, the observer of the notification is removed in the same
// critical section (RFC 7641 Section 4.5). This is done even if a newer
// notification has replaced transfer since the transport reported the
// failure, so that the failure is not lost; a newer registration with the
// same token is kept.
func (b *Engine[C]) endQ2AsyncSend(key string, transfer *q2SendTransfer, sendErr error, mayRemoveObserver bool) bool {
	var scheduleErr error
	ended := false
	b.q2SendMu.Lock()
	switch {
	case b.q2Senders[key] != transfer:
	case isQ2SendFailure(sendErr):
		b.removeQ2SenderLocked(key)
		ended = true
	default:
		transfer.asyncSendPending = false
		transfer.cancelPendingSend = nil
		for {
			jobKey, waiter, ok := b.takeQ2AsyncWaiterLocked(transfer)
			if !ok {
				break
			}
			var err error
			if waiter.recovery {
				err = b.scheduleQ2RecoveryJobLocked(transfer, waiter.transport, jobKey, time.Now(), waiter.run)
			} else {
				err = waiter.transport.ScheduleQBlock(jobKey, time.Now(), waiter.run)
			}
			if err == nil {
				break
			}
			// The job is dropped; wake the next one rather than leave it parked.
			scheduleErr = errors.Join(scheduleErr, err)
		}
	}
	if mayRemoveObserver && isQ2ObserverGone(sendErr) {
		b.cancelQNotificationObservationLocked(transfer)
	}
	b.q2SendMu.Unlock()
	if scheduleErr != nil {
		b.errors(scheduleErr)
	}
	return ended
}

// bindQ2PendingSend lets retirement of transfer cancel its pending CON payload
// at once. It cancels the payload and reports false when the transfer is
// already retired.
func (b *Engine[C]) bindQ2PendingSend(key string, transfer *q2SendTransfer, cancel context.CancelFunc) bool {
	b.q2SendMu.Lock()
	defer b.q2SendMu.Unlock()
	if b.q2Senders[key] != transfer {
		cancel()
		return false
	}
	transfer.cancelPendingSend = cancel
	return true
}

func (s *q2SetJob[C]) sendAsync(ctx context.Context, transport AsyncSender) error {
	if !s.claimAsyncSend(ctx) {
		return nil
	}
	var releaseOnce sync.Once
	release := func(sendErr error) (ended bool) {
		releaseOnce.Do(func() { ended = s.b.endQ2AsyncSend(s.key, s.generation, sendErr, !s.recovery) })
		return ended
	}
	response, err := s.response(ctx, s.nums[0])
	if err != nil {
		release(nil)
		if errors.Is(err, errQBlock2ResponseNotFound) {
			return nil
		}
		return err
	}
	defer s.b.cc.ReleaseMessage(response)
	// Keep the job's context values (e.g. the OSCORE exchange of the request
	// being answered); only add cancellation when the transfer is retired,
	// which does not interrupt a write of the payload already in progress
	// (see writecontext.WithHeldCancel).
	sendParent := response.Context()
	if sendParent == nil {
		sendParent = ctx
	}
	sendCtx, cancelSend := writecontext.WithHeldCancel(sendParent)
	if !s.b.bindQ2PendingSend(s.key, s.generation, cancelSend) {
		cancelSend()
		release(nil)
		return nil
	}
	response.SetContext(sendCtx)
	err = transport.SendQBlockAsync(response, func(sendErr error) {
		cancelSend()
		if release(sendErr) {
			s.b.errors(sendErr)
			return
		}
		if sendErr != nil || !s.current() {
			return
		}
		if followErr := s.following(ctx, 1); isQ2SendFailure(followErr) {
			s.b.errors(followErr)
		}
	})
	if err != nil {
		// Nothing was sent, so the transfer goes on. The job is dropped and the
		// worker reports err; a body then waits until the client asks for the
		// blocks still missing (RFC 9177 Section 4.4).
		cancelSend()
		release(nil)
	}
	return err
}

// pauseNormalUntil postpones the body of the transfer of the recovery job
// until deadline. Nothing is postponed once the transfer was replaced: the
// scheduler job under its key then belongs to the newer transfer, so the
// deadline is changed with q2SendMu held.
func (s *q2SetJob[C]) pauseNormalUntil(deadline time.Time) {
	s.b.q2SendMu.Lock()
	defer s.b.q2SendMu.Unlock()
	if s.b.q2Senders[s.key] != s.generation {
		return
	}
	if deadline.After(s.generation.recoveryUntil) {
		s.generation.recoveryUntil = deadline
	}
	s.transport.DelayQBlock("q2:"+s.key, deadline)
}

func (s *q2SetJob[C]) following(ctx context.Context, end int) error {
	delay := time.Duration(0)
	if s.mode == message.NonConfirmable {
		delay = s.b.q2SetDelay(s.key)
	}
	if end < len(s.nums) {
		deadline := time.Now().Add(delay)
		if s.recovery && s.mode == message.NonConfirmable {
			s.pauseNormalUntil(deadline.Add(delay))
		}
		return s.reschedule(ctx, s.nums[end:], deadline)
	}
	if !s.wholeBody || len(s.nums) == 0 || s.nums[len(s.nums)-1]+1 >= s.count {
		return nil
	}
	next := s.nums[len(s.nums)-1] + 1
	var following []int64
	for num := next; num <= s.b.config.setLast(next, s.count); num++ {
		following = append(following, num)
	}
	return s.reschedule(ctx, following, time.Now().Add(delay))
}

func (s *q2SetJob[C]) run(ctx context.Context) error {
	if !s.current() || len(s.nums) == 0 {
		return nil
	}
	if transport, ok := s.transport.(AsyncSender); ok && s.mode == message.Confirmable {
		return s.sendAsync(ctx, transport)
	}
	end := s.q2SetEnd(s.nums)
	for i, num := range s.nums[:end] {
		if !s.current() {
			return nil
		}
		if deadline := s.recoveryDeadline(); deadline.After(time.Now()) {
			return s.reschedule(ctx, s.nums[i:], deadline)
		}
		err := s.send(ctx, num)
		switch {
		case errors.Is(err, errQBlock2ResponseNotFound):
			return nil
		case err != nil:
			return err
		}
	}
	if s.recovery && s.mode == message.NonConfirmable {
		s.pauseNormalUntil(time.Now().Add(s.b.q2SetDelay(s.key)))
	}
	if !s.current() {
		return nil
	}
	return s.following(ctx, end)
}

func (s *q2SetJob[C]) q2SetEnd(nums []int64) int {
	for i, num := range nums {
		if num/s.b.config.MaxPayloads != nums[0]/s.b.config.MaxPayloads {
			return i
		}
	}
	return len(nums)
}
