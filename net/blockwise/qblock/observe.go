package qblock

import (
	"bytes"
	"context"
	"errors"
	"net"
	"time"

	"github.com/plgd-dev/go-coap/v3/message"
	"github.com/plgd-dev/go-coap/v3/message/pool"
	"github.com/plgd-dev/go-coap/v3/net/blockwise/internal/blocks"
)

type qObservation struct {
	identity        string
	key             string
	szx             SZX
	registrationKey string
}

func qObservationKey(token message.Token, remote net.Addr) string {
	var key bytes.Buffer
	if remote != nil {
		blocks.WriteExchangeKeyPart(&key, []byte(remote.String()))
	}
	blocks.WriteExchangeKeyPart(&key, token)
	return key.String()
}

// CancelQBlockObservation drops a registration and partial outgoing body after
// an Observe cancellation or a transport-correlated Reset.
func (b *Engine[C]) CancelQBlockObservation(token message.Token, remote net.Addr) {
	b.q2SendMu.Lock()
	key := qObservationKey(token, remote)
	if observation := b.qObservations[key]; observation != nil {
		b.cancelQObservationLocked(key, observation)
	}
	b.q2SendMu.Unlock()
}

func (b *Engine[C]) cancelQObservationLocked(key string, observation *qObservation) {
	delete(b.qObservations, key)
	b.rememberQCancellationLocked(key)
	qReleaseObservation()
	if transfer := b.q2Senders[observation.key]; transfer != nil {
		delete(b.q2Senders, observation.key)
		b.q2SendBytes -= transfer.size
		b.qReleaseBytes(transfer.size)
		b.qReleaseTransfer()
		b.cc.ReleaseMessage(transfer.message)
	}
	if transport, ok := any(b.cc).(Transport); ok {
		transport.CancelQBlock("q2:" + observation.key)
	}
}

// retireUnacknowledgedQObservation removes a registration whose Confirmable
// notification timed out after its last retransmission (RFC 7641 section 4.5).
// A failure caused by the application's own context leaves it registered.
func (b *Engine[C]) retireUnacknowledgedQObservation(ctx context.Context, generation *qObservation, mode message.Type, err error) {
	if mode != message.Confirmable || ctx.Err() != nil || !errors.Is(err, context.DeadlineExceeded) {
		return
	}
	b.q2SendMu.Lock()
	if b.qObservations[generation.registrationKey] == generation {
		b.cancelQObservationLocked(generation.registrationKey, generation)
	}
	b.q2SendMu.Unlock()
}

func (b *Engine[C]) rememberQCancellationLocked(key string) {
	if b.qCanceledObservations == nil {
		b.qCanceledObservations = make(map[string]time.Time)
	}
	if len(b.qCanceledObservations) >= 128 {
		oldest := ""
		for candidate, expires := range b.qCanceledObservations {
			if oldest == "" || expires.Before(b.qCanceledObservations[oldest]) {
				oldest = candidate
			}
		}
		delete(b.qCanceledObservations, oldest)
	}
	b.qCanceledObservations[key] = time.Now().Add(b.config.NonPartialTimeout())
}

func (b *Engine[C]) registerQObservation(r *pool.Message, remote net.Addr, szx SZX) error {
	b.q2SendMu.Lock()
	defer b.q2SendMu.Unlock()
	if b.q2Closed {
		return qClosedError(true)
	}
	if b.qObservations == nil {
		b.qObservations = make(map[string]*qObservation)
	}
	key := qObservationKey(r.Token(), remote)
	delete(b.qCanceledObservations, key)
	if previous := b.qObservations[key]; previous != nil {
		if transport, ok := any(b.cc).(Transport); ok {
			transport.CancelQBlock("q2:" + previous.key)
		}
		if transfer := b.q2Senders[previous.key]; transfer != nil {
			delete(b.q2Senders, previous.key)
			b.q2SendBytes -= transfer.size
			b.qReleaseBytes(transfer.size)
			b.qReleaseTransfer()
			b.cc.ReleaseMessage(transfer.message)
		}
	} else if !b.qReserveObservationLocked() {
		return ErrQBlockTooLarge
	}
	b.qObservations[key] = &qObservation{
		identity: qTransferKey(r, remote, nil, true), key: q2TransferKey(r, remote),
		szx: szx, registrationKey: key,
	}
	return nil
}

// WriteNotification sends a registered Q notification and reports whether it
// handled the message. A false result leaves non-Q notifications to the caller.
func (b *Engine[C]) WriteNotification(response *pool.Message, remote net.Addr) (bool, error) {
	generation, handled, err := b.registeredQNotification(response, remote)
	if !handled {
		return false, err
	}
	if err != nil {
		return true, err
	}
	key, szx := generation.key, generation.szx
	transport, ok := any(b.cc).(Transport)
	if !ok {
		return true, errors.New("Q-Block notification transport is unavailable")
	}
	mode := response.Type()
	if mode != message.NonConfirmable {
		mode = message.Confirmable
	}
	transfer, err := b.cacheQBlock2Notification(response.Context(), key, generation.identity,
		response, mode, generation, nil)
	if err != nil {
		return true, err
	}
	count := max(int64(1), (transfer.size+szx.Size()-1)/szx.Size())
	first, err := b.buildQBlock2ResponseFrom(response.Context(), key, response.Token(), szx, 0, transfer)
	if errors.Is(err, errQBlock2ResponseNotFound) {
		return true, nil
	}
	if err != nil {
		return true, err
	}
	first.SetType(mode)
	err = transport.SendQBlock(first)
	b.cc.ReleaseMessage(first)
	if err != nil {
		b.retireUnacknowledgedQObservation(response.Context(), generation, mode, err)
		return true, err
	}
	if count == 1 {
		return true, nil
	}
	nums, deadline := b.firstNotificationSet(key, mode, count)
	return true, b.scheduleQ2Set(response.Context(), &q2SetJob[C]{
		transport: transport, key: key, token: response.Token(), szx: szx, mode: mode,
		nums: nums, count: count, wholeBody: true, generation: transfer,
	}, deadline)
}

func (b *Engine[C]) registeredQNotification(response *pool.Message, remote net.Addr) (*qObservation, bool, error) {
	if isRequestCode(response.Code()) {
		return nil, false, nil
	}
	b.q2SendMu.Lock()
	observationKey := qObservationKey(response.Token(), remote)
	observation := b.qObservations[observationKey]
	if observation == nil {
		canceled := b.qCanceledObservations[observationKey].After(time.Now())
		b.q2SendMu.Unlock()
		if canceled {
			return nil, true, context.Canceled
		}
		return nil, false, nil
	}
	b.q2SendMu.Unlock()
	return observation, true, nil
}

func (b *Engine[C]) firstNotificationSet(key string, mode message.Type, count int64) ([]int64, time.Time) {
	var nums []int64
	for num := int64(1); num <= b.config.setLast(0, count); num++ {
		nums = append(nums, num)
	}

	deadline := time.Now()
	if len(nums) == 0 {
		next := b.config.setLast(0, count) + 1
		for num := next; num <= b.config.setLast(next, count); num++ {
			nums = append(nums, num)
		}
		if mode == message.NonConfirmable {
			deadline = deadline.Add(b.q2SetDelay(key))
		}
	}
	return nums, deadline
}

func (b *Engine[C]) validateQNotificationLocked(generation *qObservation) error {
	if generation != nil && b.qObservations[generation.registrationKey] != generation {
		return context.Canceled
	}
	return nil
}

func (b *Engine[C]) finishQNotificationLocked(generation *qObservation, observePresent bool) {
	if generation == nil || observePresent {
		return
	}
	// Retire the registration, but leave the terminal body available to recovery.
	delete(b.qObservations, generation.registrationKey)
	b.rememberQCancellationLocked(generation.registrationKey)
	qReleaseObservation()
}
