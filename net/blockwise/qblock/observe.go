package qblock

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net"
	"time"

	"github.com/plgd-dev/go-coap/v3/internal/writecontext"
	"github.com/plgd-dev/go-coap/v3/message"
	"github.com/plgd-dev/go-coap/v3/message/pool"
	"github.com/plgd-dev/go-coap/v3/net/blockwise/internal/blocks"
)

// errQObservationLimit reports that a registration that claimed no
// observation slot before its handler ran exceeds the observation budgets.
var errQObservationLimit = fmt.Errorf("%w: Q-Block observation limit reached", ErrQBlockTooLarge)

type qObservation struct {
	identity        string
	key             string
	szx             SZX
	registrationKey string
	// bodylessRequest marks an observation registered by a body-method
	// request without a payload, whose notifications then supersede older
	// transfers of the same request (markQ2BodylessRequestLocked).
	bodylessRequest bool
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
		b.cancelQObservationLocked(observation)
	}
	b.q2SendMu.Unlock()
}

type qObservationContextKey struct{}

// withQObservation returns ctx carrying observation, the registration a
// notification payload built with it is sent for. A nil ctx is taken for
// context.Background.
func withQObservation(ctx context.Context, observation *qObservation) context.Context {
	if observation == nil {
		return ctx
	}
	if ctx == nil {
		ctx = context.Background()
	}
	return context.WithValue(ctx, qObservationContextKey{}, observation)
}

// Observation identifies the registration that a Q-Block2 notification
// payload was sent for. It is opaque and comparable; its zero value
// identifies no registration.
type Observation struct {
	registration *qObservation
}

// IsZero reports whether o identifies no registration.
func (o Observation) IsZero() bool {
	return o.registration == nil
}

// ObservationOf returns the registration that the Q-Block2 notification
// payload with context ctx was sent for, or the zero Observation if it was
// not sent by the engine for a registered observation. Pass it to
// CancelQBlockObservationOf.
func ObservationOf(ctx context.Context) Observation {
	if ctx == nil {
		return Observation{}
	}
	registration, _ := ctx.Value(qObservationContextKey{}).(*qObservation)
	return Observation{registration: registration}
}

// CancelQBlockObservationOf drops the registration observation, as returned
// by ObservationOf, and its partial outgoing body, but only while it is still
// the registration of its token. A newer registration with the same token,
// which replaced it (RFC 7641 Section 4.1), is left alone. It reports whether
// the registration was dropped.
func (b *Engine[C]) CancelQBlockObservationOf(observation Observation) bool {
	registration := observation.registration
	if registration == nil {
		return false
	}
	b.q2SendMu.Lock()
	defer b.q2SendMu.Unlock()
	if b.qObservations[registration.registrationKey] != registration {
		return false
	}
	b.cancelQObservationLocked(registration)
	return true
}

// cancelQNotificationObservationLocked removes the observation whose
// notification a CON payload of transfer carried after that payload was not
// acknowledged: the server removes the client from the observers (RFC 7641
// Section 4.5), so the next notification for it fails. A newer registration
// with the same token is left alone. q2SendMu must be held.
func (b *Engine[C]) cancelQNotificationObservationLocked(transfer *q2SendTransfer) {
	observation := transfer.observation
	if observation != nil && b.qObservations[observation.registrationKey] == observation {
		b.cancelQObservationLocked(observation)
	}
}

// cancelQObservationLocked drops the registered observation and its partial
// outgoing body. q2SendMu must be held. Transport.CancelQBlock only takes the
// transport's own job lock, never q2SendMu, and canceling a key twice, as
// after removeQ2SenderLocked, is harmless.
func (b *Engine[C]) cancelQObservationLocked(observation *qObservation) {
	b.retireQObservationLocked(observation)
	b.qReleaseObservation()
}

// retireQObservationLocked cancels the registered observation like
// cancelQObservationLocked, but leaves its observation slot to the caller.
// q2SendMu must be held.
func (b *Engine[C]) retireQObservationLocked(observation *qObservation) {
	delete(b.qObservations, observation.registrationKey)
	b.rememberQCancellationLocked(observation.registrationKey)
	if transfer := b.q2Senders[observation.key]; transfer != nil {
		transfer.observationCanceled = true
		delete(b.q2Senders, observation.key)
		b.cancelQ2PendingSendsLocked(transfer)
		b.q2SendBytes -= transfer.size
		b.qReleaseResponse(transfer)
		b.cc.ReleaseMessage(transfer.message)
	}
	if transport, ok := any(b.cc).(Transport); ok {
		transport.CancelQBlock("q2:" + observation.key)
	}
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

// qObservationClaim is the observation slot that an Observe registration
// holds from before its handler runs until the registration takes it over or
// the request is done. The slot is decided before the handler runs, so that a
// handler never adds an observer that the engine cannot register: when no
// slot is left, the handler gets the request without the Observe option and
// serves it as a normal request (RFC 7641 Section 4.1).
type qObservationClaim struct {
	held bool
}

// passTo moves the slot of claim, if any, to transfer, the retained response
// of its registration, which then holds it (heldObservationSlot) until the
// registration takes it over. q2SendMu must be held.
func (claim *qObservationClaim) passTo(transfer *q2SendTransfer) {
	if claim == nil || !claim.held {
		return
	}
	claim.held = false
	transfer.heldObservationSlot = true
}

// isQObservationRegistration reports whether r registers an observation
// (Observe 0).
func isQObservationRegistration(r *pool.Message) bool {
	observe, err := r.Observe()
	return err == nil && observe == 0
}

// releaseQObservationClaim releases the slot of claim unless a registration
// took it over.
func (b *Engine[C]) releaseQObservationClaim(claim *qObservationClaim) {
	if claim.held {
		claim.held = false
		b.qReleaseObservation()
	}
}

// takeOverQObservationSlotLocked ends what a registration r replaces and
// passes its observation slot to claim: the active observation of r's token
// (RFC 7641 Section 3.3.1), and, when terminal is set, the terminal
// notification body of that token retained under r's key. A client that
// refreshes its registration thus keeps its slot while the handler runs,
// instead of losing it to other peers when the budgets are exhausted. A slot
// that claim does not need is released. q2SendMu must be held.
func (b *Engine[C]) takeOverQObservationSlotLocked(r *pool.Message, remote net.Addr, terminal bool, claim *qObservationClaim) {
	if observation := b.qObservations[qObservationKey(r.Token(), remote)]; observation != nil {
		b.retireQObservationLocked(observation)
		b.passQObservationSlotLocked(claim)
	}
	if terminal {
		b.invalidateTerminalQ2ObservationLocked(r, remote, claim)
	}
}

// passQObservationSlotLocked gives claim a slot that its holder gives up, or
// releases that slot when claim already holds one.
func (b *Engine[C]) passQObservationSlotLocked(claim *qObservationClaim) {
	if claim.held {
		b.qReleaseObservation()
		return
	}
	claim.held = true
}

// claimQObservationSlot provides the observation slot of the registration r
// before its handler runs: the slot of what r replaces
// (takeOverQObservationSlotLocked), or a new one. It reports false when no
// slot is left; the request is then served without Observe.
func (b *Engine[C]) claimQObservationSlot(r *pool.Message, remote net.Addr, claim *qObservationClaim) bool {
	b.q2SendMu.Lock()
	b.takeOverQObservationSlotLocked(r, remote, true, claim)
	b.q2SendMu.Unlock()
	if !claim.held {
		claim.held = b.qReserveObservation()
	}
	return claim.held
}

// registerQObservation registers the observation of r. It takes over the slot
// of claim, which a registration whose handler ran always holds
// (claimQObservationSlot); without one, it reserves a slot and fails with
// errQObservationLimit when the budgets are exhausted.
func (b *Engine[C]) registerQObservation(r *pool.Message, remote net.Addr, szx SZX, claim *qObservationClaim) error {
	b.q2SendMu.Lock()
	defer b.q2SendMu.Unlock()
	if b.q2Closed {
		return qClosedError(true)
	}
	if b.qObservations == nil {
		b.qObservations = make(map[string]*qObservation)
	}
	key := qObservationKey(r.Token(), remote)
	previous := b.qObservations[key]
	if previous != nil {
		b.dropQObservationBodyLocked(previous)
	}
	transferKey := q2TransferKey(r, remote)
	// The registration response retained under the observation's key is
	// replaced by its first notification anyway, so it shares the
	// observation's slot now instead of holding a slot of its own meanwhile.
	response := b.q2Senders[transferKey]
	if response != nil && response.observationSlot {
		response = nil
	}
	if !b.takeQObservationSlotLocked(previous != nil, claim, response) {
		return errQObservationLimit
	}
	delete(b.qCanceledObservations, key)
	observation := &qObservation{
		identity: qTransferKey(r, remote, nil, true), key: transferKey,
		szx: szx, registrationKey: key, bodylessRequest: isQ2BodylessRequest(r),
	}
	if response != nil {
		response.observationSlot = true
		response.terminalObservationKey = ""
		if response.message.HasOption(message.Observe) {
			// The registration response is the first notification, so a CON
			// payload of its body that fails removes the observer too.
			response.observation = observation
		}
	}
	b.qObservations[key] = observation
	return nil
}

// takeQObservationSlotLocked provides the observation slot of a registration
// and lets response, the transfer retained under its key, if any, share it.
// The registration may already have slots: that of the registration it
// replaces (hasSlot), that of claim, and that of a terminal notification of
// its token retained as response. It keeps one and releases the others; it
// reserves one when it has none. Any other response gives up its transfer
// slot. It reports false, and changes nothing, when it has to reserve a slot
// and the observation budgets are exhausted. q2SendMu must be held.
func (b *Engine[C]) takeQObservationSlotLocked(hasSlot bool, claim *qObservationClaim, response *q2SendTransfer) bool {
	claimed := claim != nil && claim.held
	held := response != nil && response.heldObservationSlot
	slots := qCountTrue(hasSlot, claimed, held)
	if slots == 0 {
		if !b.qReserveObservation() {
			return false
		}
		slots = 1
	}
	if claimed {
		claim.held = false
	}
	switch {
	case held:
		b.forgetQTerminalObservationLocked(response)
		response.heldObservationSlot = false
	case response != nil:
		b.qReleaseTransfer()
	}
	for ; slots > 1; slots-- {
		b.qReleaseObservation()
	}
	return true
}

func qCountTrue(values ...bool) int {
	n := 0
	for _, value := range values {
		if value {
			n++
		}
	}
	return n
}

// dropQObservationBodyLocked cancels the body transfer of an observation that
// is registered again and releases its retained body. The observation's own
// observation slot passes to the new registration.
func (b *Engine[C]) dropQObservationBodyLocked(previous *qObservation) {
	if transport, ok := any(b.cc).(Transport); ok {
		transport.CancelQBlock("q2:" + previous.key)
	}
	if transfer := b.q2Senders[previous.key]; transfer != nil {
		delete(b.q2Senders, previous.key)
		b.cancelQ2PendingSendsLocked(transfer)
		b.q2SendBytes -= transfer.size
		b.qReleaseResponse(transfer)
		b.cc.ReleaseMessage(transfer.message)
	}
}

// WriteNotification sends a registered Q notification and reports whether it
// handled the message. A false result leaves non-Q notifications to the caller.
// When a newer notification replaces this one before its first CON payload is
// acknowledged, it returns ErrQBlockNotificationSuperseded. When the body
// cannot be retained within the budgets, it returns ErrQBlockTooLarge and the
// observation stays registered. For an observation that was canceled, for
// example because the client did not acknowledge a CON notification (RFC 7641
// Section 4.5), it returns ErrQBlockObservationCanceled; the caller should
// then drop the observer, since the engine remembers the cancellation only
// for a limited time and number of observations, after which it no longer
// handles the notification. A first CON payload that fails with an error
// wrapping ErrMessageNotAcknowledged or ErrMessageReset has removed the
// observer as well.
//
// The first payload of a CON notification is sent with the context of
// response. If that context ends before the payload is acknowledged or its
// last retransmission times out (MAX_TRANSMIT_WAIT, RFC 7252 Section 4.8.2),
// the call fails with the context error and the observer stays registered:
// with a shorter deadline, a client that is gone is never detected by a
// notification that fits in one payload. Give such notifications no deadline,
// or one longer than MAX_TRANSMIT_WAIT.
func (b *Engine[C]) WriteNotification(response *pool.Message, remote net.Addr) (bool, error) {
	generation, handled, err := b.registeredQNotification(response, remote)
	if !handled {
		return false, err
	}
	if err != nil {
		return true, err
	}
	key := generation.key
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
	return true, b.sendQ2Notification(response, transport, key, mode, transfer)
}

// sendQ2Notification sends the first payload of the cached notification
// transfer and schedules the rest of its body, at the block size its progress
// counts in, that of its observation (newQ2SendTransfer), so that the
// payloads it records count for the progress.
func (b *Engine[C]) sendQ2Notification(response *pool.Message, transport Transport, key string,
	mode message.Type, transfer *q2SendTransfer,
) error {
	// sentSZX of a notification is set before it is published and never
	// changes.
	szx := transfer.sentSZX
	count := max(int64(1), (transfer.size+szx.Size()-1)/szx.Size())
	first, _, err := b.buildQBlock2ResponseFrom(response.Context(), key, response.Token(), szx, 0, transfer)
	if err != nil {
		b.endQ2FirstNotificationSend(key, transfer, mode, nil)
		if errors.Is(err, errQBlock2ResponseNotFound) {
			return b.q2NotificationSupersededError(transfer, nil)
		}
		return err
	}
	first.SetType(mode)
	// NUM 0 is sent here rather than by a set job; record it so the sent
	// prefix can advance and a Continue for the next set is accepted. A
	// payload over the datagram budget of the connection is not written
	// (Transport.SendQBlock returns ErrQBlockTooLarge for it), so it is not
	// recorded: a Continue after it is dropped.
	fits := !b.q2OverDatagramBudget(first)
	b.q2SendMu.Lock()
	if fits && b.q2Senders[key] == transfer {
		if transfer.markSent(szx, 0) {
			transfer.sentThrough = max(transfer.sentThrough, 0)
			transfer.raiseSentThroughLocked(b.config.MaxPayloads)
		}
	}
	b.q2SendMu.Unlock()
	err = b.sendQ2FirstNotificationPayload(transport, key, transfer, first)
	b.cc.ReleaseMessage(first)
	b.endQ2FirstNotificationSend(key, transfer, mode, err)
	if errors.Is(err, context.Canceled) {
		err = b.q2NotificationSupersededError(transfer, err)
	}
	if err != nil || count == 1 {
		return err
	}
	nums, deadline := b.firstNotificationSet(key, mode, count)
	return b.scheduleQ2Set(response.Context(), &q2SetJob[C]{
		transport: transport, key: key, token: response.Token(), szx: szx, mode: mode,
		nums: nums, count: count, wholeBody: true, generation: transfer,
	}, deadline)
}

// sendQ2FirstNotificationPayload sends the first payload of a notification.
// A CON payload returns once acknowledged; a newer notification that replaces
// the transfer, or a canceled observation, cancels it, so that it stops
// retransmitting (RFC 7641 Section 4.5.2).
func (b *Engine[C]) sendQ2FirstNotificationPayload(transport Transport, key string, transfer *q2SendTransfer,
	first *pool.Message,
) error {
	if first.Type() != message.Confirmable {
		return transport.SendQBlock(first)
	}
	parent := first.Context()
	if parent == nil {
		parent = context.Background()
	}
	// Retiring the transfer stops the payload, but does not interrupt a write
	// of it already in progress (see writecontext.WithHeldCancel).
	sendCtx, cancelSend := writecontext.WithHeldCancel(parent)
	defer cancelSend()
	if !b.bindQ2PendingSend(key, transfer, cancelSend) {
		return context.Canceled
	}
	first.SetContext(sendCtx)
	return transport.SendQBlock(first)
}

// q2NotificationSupersededError returns ErrQBlockNotificationSuperseded when a
// newer notification replaced transfer, ErrQBlockObservationCanceled when its
// observation was canceled, and err otherwise.
func (b *Engine[C]) q2NotificationSupersededError(transfer *q2SendTransfer, err error) error {
	b.q2SendMu.Lock()
	defer b.q2SendMu.Unlock()
	switch {
	case transfer.replaced:
		return ErrQBlockNotificationSuperseded
	case transfer.observationCanceled:
		return ErrQBlockObservationCanceled
	}
	return err
}

// endQ2FirstNotificationSend ends the claim on the single pending CON payload
// that cacheQBlock2Notification took for the first payload of a notification.
// Transport.SendQBlock of a CON payload returns after its ACK, so the claim is
// held until then. A payload that was not acknowledged also removes the
// observer (RFC 7641 Section 4.5).
func (b *Engine[C]) endQ2FirstNotificationSend(key string, transfer *q2SendTransfer, mode message.Type, sendErr error) {
	if mode == message.Confirmable {
		b.endQ2AsyncSend(key, transfer, sendErr, true)
	}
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
			return nil, true, ErrQBlockObservationCanceled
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

func (b *Engine[C]) finishQNotificationLocked(key string, generation *qObservation, transfer *q2SendTransfer,
	observePresent bool,
) {
	if generation == nil || observePresent {
		return
	}
	// Retire the registration, but leave the terminal body available to recovery.
	delete(b.qObservations, generation.registrationKey)
	b.rememberQCancellationLocked(generation.registrationKey)
	// The terminal body keeps the observation's slot until it is retired or
	// a new registration of its token takes the slot over.
	transfer.observationSlot = false
	transfer.heldObservationSlot = true
	if b.qTerminalObservations == nil {
		b.qTerminalObservations = make(map[string]qTerminalObservation)
	}
	b.qTerminalObservations[generation.registrationKey] = qTerminalObservation{key: key, transfer: transfer}
}

// forgetQTerminalObservationLocked removes transfer, a retained body that
// gives up the observation slot it held, from the terminal bodies of its
// token. q2SendMu must be held.
func (b *Engine[C]) forgetQTerminalObservationLocked(transfer *q2SendTransfer) {
	if terminal, ok := b.qTerminalObservations[transfer.terminalObservationKey]; ok && terminal.transfer == transfer {
		delete(b.qTerminalObservations, transfer.terminalObservationKey)
	}
}
