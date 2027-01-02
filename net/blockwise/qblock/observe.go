package qblock

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"maps"
	"net"
	"time"

	"github.com/plgd-dev/go-coap/v3/internal/connctx"
	"github.com/plgd-dev/go-coap/v3/internal/deregistration"
	"github.com/plgd-dev/go-coap/v3/internal/observationidentity"
	"github.com/plgd-dev/go-coap/v3/internal/requestnotsent"
	"github.com/plgd-dev/go-coap/v3/internal/responseadmission"
	"github.com/plgd-dev/go-coap/v3/internal/writecontext"
	"github.com/plgd-dev/go-coap/v3/message"
	"github.com/plgd-dev/go-coap/v3/message/codes"
	"github.com/plgd-dev/go-coap/v3/message/pool"
	"github.com/plgd-dev/go-coap/v3/net/blockwise/internal/blocks"
	"github.com/plgd-dev/go-coap/v3/net/oscore"
)

// errQObservationLimit reports that a registration that claimed no
// observation slot before its handler ran exceeds the observation budgets.
var errQObservationLimit = fmt.Errorf("%w: Q-Block observation limit reached", ErrQBlockTooLarge)

type qObservation struct {
	// peer is the OSCORE identity of the client (see qPeer).
	peer            string
	identity        string
	key             string
	szx             SZX
	registrationKey string
	// bodylessRequest marks an observation registered by a body-method
	// request without a payload, whose notifications then supersede older
	// transfers of the same request (markQ2BodylessRequestLocked).
	bodylessRequest bool
	order           RegistrationOrder
	// request is the registration as the connection knows it, or nil when it
	// was not protected with OSCORE.
	request *observationidentity.Request
	// replacing is set once a registration without Q-Block waits for a separate
	// response: the next notification answers it (see AwaitReplacement). It is
	// guarded by q2SendMu.
	replacing bool
	// protected tells that the registration was protected with OSCORE, so
	// that only a protected request gets a transfer of its notifications.
	protected bool
	// canceled is set when the registration is canceled, also while its final
	// notification is being written, which then no longer brings it back
	// (see restoreQObservation). It is guarded by q2SendMu.
	canceled bool
	// renewed is set when the client registers again with the token, from
	// before the handler of that registration runs: a notification prepared
	// for this one that was not sent may be written again. It is guarded by
	// q2SendMu.
	renewed bool
	// retainedTurn is the turn of the newest notification that was retained
	// (see Engine.q2NotificationTurns). It is guarded by q2SendMu.
	retainedTurn uint64
}

// qPeer returns the OSCORE identity of the client that sent the request r, or
// that of no protection. A request with the token of an observation of another
// identity neither ends nor renews it, until the handler has registered it.
func qPeer(r *pool.Message) string {
	return withOSCOREIdentity(r, "")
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
	defer b.q2SendMu.Unlock()
	b.cancelQObservationOfKeyLocked(qObservationKey(token, remote), true)
}

// cancelQObservationOf is CancelQBlockObservation for the token of the request
// r, unless its observation is one of another OSCORE identity. A registration
// that replaces the observation goes on.
func (b *Engine[C]) cancelQObservationOf(r *pool.Message, remote net.Addr) {
	b.q2SendMu.Lock()
	defer b.q2SendMu.Unlock()
	key := qObservationKey(r.Token(), remote)
	if !b.ofAnotherQPeerLocked(key, qPeer(r)) {
		b.cancelQObservationOfKeyLocked(key, false)
	}
}

// Deregistration returns the function to call with the code of the answer to the
// request r. If r is a deregistration (Observe 1), that ends the observation that
// its token has now for the same OSCORE identity, and what renews it, unless the
// code refuses r: the application then still has the observer. A later
// registration with the token stays.
func (b *Engine[C]) Deregistration(r *pool.Message, remote net.Addr) func(code codes.Code) {
	if !deregistration.IsReceivedRequest(r) {
		return func(codes.Code) { /* It ends no observation. */ }
	}
	b.q2SendMu.Lock()
	defer b.q2SendMu.Unlock()
	key := qObservationKey(r.Token(), remote)
	if b.ofAnotherQPeerLocked(key, qPeer(r)) {
		return func(codes.Code) { /* It ends no observation. */ }
	}
	observation := b.qObservations[key]
	if terminal, ok := b.qTerminalObservations[key]; ok && observation == nil {
		observation = terminal.observation
	}
	renewals := maps.Clone(b.qRenewals[key])
	return func(code codes.Code) {
		if !deregistration.IsRefusal(code) {
			b.endDeregisteredObservation(key, observation, renewals)
		}
	}
}

func (b *Engine[C]) endDeregisteredObservation(key string, observation *qObservation, renewals map[*qObservationClaim]struct{}) {
	b.q2SendMu.Lock()
	defer b.q2SendMu.Unlock()
	current := b.qRenewals[key]
	for claim := range renewals {
		if _, renewing := current[claim]; !renewing {
			continue
		}
		delete(current, claim)
		if len(current) == 0 {
			delete(b.qRenewals, key)
			b.rememberQCancellationLocked(key, latestQOrder(renewals))
		}
	}
	if observation == nil {
		return
	}
	// Its final notification may have ended it already.
	observation.canceled = true
	if b.qObservations[key] == observation {
		b.cancelQObservationLocked(observation)
	}
}

// EndReplacedQBlockObservation ends the observation of token, of any OSCORE
// identity, once a registration without Q-Block replaced it (RFC 7641 Section
// 4.1). The token has an observer all the same: unlike after a cancellation,
// its notifications are not refused, but left to the caller. order is that of
// the registration: what a later one with Q-Block left stays.
func (b *Engine[C]) EndReplacedQBlockObservation(token message.Token, remote net.Addr, order RegistrationOrder) {
	b.q2SendMu.Lock()
	defer b.q2SendMu.Unlock()
	key := qObservationKey(token, remote)
	if terminal, ok := b.qTerminalObservations[key]; ok && !terminal.observation.order.after(order) {
		terminal.observation.canceled = true
	}
	if observation := b.qObservations[key]; observation != nil && !observation.order.after(order) {
		observation.renewed = true
		b.cancelQObservationLocked(observation)
	}
	for claim := range b.qRenewals[key] {
		if !claim.order.after(order) {
			delete(b.qRenewals[key], claim)
		}
	}
	if len(b.qRenewals[key]) == 0 {
		delete(b.qRenewals, key)
	}
	if !b.qCanceledObservations[key].order.after(order) {
		delete(b.qCanceledObservations, key)
	}
}

// RegistrationOrder orders the registrations of the observations of a token.
type RegistrationOrder struct {
	// arrival is the number of the request on its connection, 0 if it has none
	// (see observationidentity.WithRequestArrival).
	arrival uint64
	// registrations is how many registrations with Q-Block were handled, this
	// one included.
	registrations uint64
}

// after reports whether the registration with Q-Block of o is later than that
// of other. Requests may be handled in another order than they came in, so the
// count decides only if one of them has no arrival.
func (o RegistrationOrder) after(other RegistrationOrder) bool {
	if o.arrival != 0 && other.arrival != 0 {
		return o.arrival > other.arrival
	}
	return o.registrations > other.registrations
}

// RegistrationOrder returns the order of a registration without Q-Block that is
// about to be handled or answered. arrival is that of its request, or 0.
func (b *Engine[C]) RegistrationOrder(arrival uint64) RegistrationOrder {
	return RegistrationOrder{arrival: arrival, registrations: b.qRegistrations.Load()}
}

// nextRegistrationOrder returns the order of r, a registration with Q-Block.
func (b *Engine[C]) nextRegistrationOrder(r *pool.Message) RegistrationOrder {
	return RegistrationOrder{
		arrival:       observationidentity.RequestArrival(r.Context()),
		registrations: b.qRegistrations.Add(1),
	}
}

// AwaitReplacement tells that a registration of token without Q-Block waits for
// a separate response (RFC 7252 Section 5.2.2). The next notification of the
// token answers it, as the client takes any for that. For an observation
// protected with OSCORE, the connection tells the answer instead (see
// responseadmission.WithAnswer). order is that of the registration.
func (b *Engine[C]) AwaitReplacement(token message.Token, remote net.Addr, order RegistrationOrder) {
	b.q2SendMu.Lock()
	defer b.q2SendMu.Unlock()
	observation := b.qObservations[qObservationKey(token, remote)]
	if observation != nil && !observation.protected && !observation.order.after(order) {
		observation.replacing = true
	}
}

// AnswersRegistration reports whether response, a separate one that is about to
// be written, answers a registration without Q-Block, if it has Observe.
func (b *Engine[C]) AnswersRegistration(response *pool.Message, remote net.Addr) bool {
	if responseadmission.IsAnswer(response.Context()) {
		return true
	}
	b.q2SendMu.Lock()
	defer b.q2SendMu.Unlock()
	observation := b.qObservations[qObservationKey(response.Token(), remote)]
	return observation != nil && observation.replacing
}

// ofAnotherQPeerLocked reports whether the observation of registrationKey, also
// one that its final notification ended or that is renewed, is that of another
// OSCORE identity than peer. q2SendMu must be held.
func (b *Engine[C]) ofAnotherQPeerLocked(registrationKey, peer string) bool {
	if observation := b.qObservations[registrationKey]; observation != nil {
		return observation.peer != peer
	}
	for claim := range b.qRenewals[registrationKey] {
		if claim.peer != peer {
			return true
		}
	}
	terminal, ok := b.qTerminalObservations[registrationKey]
	return ok && terminal.observation.peer != peer
}

func (b *Engine[C]) cancelQObservationOfKeyLocked(key string, client bool) {
	if client {
		if len(b.qRenewals[key]) > 0 {
			b.rememberQCancellationLocked(key, latestQOrder(b.qRenewals[key]))
		}
		delete(b.qRenewals, key)
	}
	if observation := b.qObservations[key]; observation != nil {
		b.cancelQObservationLocked(observation)
	} else if terminal, ok := b.qTerminalObservations[key]; ok {
		terminal.observation.canceled = true
	}
}

type qObservationContextKey struct{ connctx.MessageKey }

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
	// Its final notification may have ended it already.
	registration.canceled = true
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
	b.rememberQCancellationLocked(observation.registrationKey, observation.order)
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

// qCancellation remembers that the observation of a registration was canceled.
type qCancellation struct {
	expires time.Time
	order   RegistrationOrder
}

// latestQOrder returns the order of the latest registration of claims.
func latestQOrder(claims map[*qObservationClaim]struct{}) RegistrationOrder {
	var latest RegistrationOrder
	for claim := range claims {
		if claim.order.after(latest) {
			latest = claim.order
		}
	}
	return latest
}

// rememberQCancellationLocked remembers that the observation of key, that of
// the registration with order, was canceled. q2SendMu must be held.
func (b *Engine[C]) rememberQCancellationLocked(key string, order RegistrationOrder) {
	if b.qCanceledObservations == nil {
		b.qCanceledObservations = make(map[string]qCancellation)
	}
	if len(b.qCanceledObservations) >= 128 {
		oldest := ""
		for candidate, canceled := range b.qCanceledObservations {
			if oldest == "" || canceled.expires.Before(b.qCanceledObservations[oldest].expires) {
				oldest = candidate
			}
		}
		delete(b.qCanceledObservations, oldest)
	}
	b.qCanceledObservations[key] = qCancellation{expires: time.Now().Add(b.config.NonPartialTimeout()), order: order}
}

// qObservationClaim is the observation slot that an Observe registration
// holds from before its handler runs until the registration takes it over or
// the request is done. The slot is decided before the handler runs, so that a
// handler never adds an observer that the engine cannot register: when no
// slot is left, the handler gets the request without the Observe option and
// serves it as a normal request (RFC 7641 Section 4.1).
type qObservationClaim struct {
	held bool
	// renews is the registration key under which qRenewals holds the claim, or
	// empty. It is guarded by q2SendMu.
	renews string
	// peer is that of the registration when renews is set (see qPeer).
	peer  string
	order RegistrationOrder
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
// took it over. A registration that ends without registering, such as one that
// its handler refused, no longer renews an observation.
func (b *Engine[C]) releaseQObservationClaim(claim *qObservationClaim) {
	b.q2SendMu.Lock()
	b.endQRenewalLocked(claim)
	b.q2SendMu.Unlock()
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
	registrationKey := qObservationKey(r.Token(), remote)
	claim.peer, claim.order = qPeer(r), b.nextRegistrationOrder(r)
	if b.ofAnotherQPeerLocked(registrationKey, claim.peer) {
		// It goes on until the handler has registered r.
		return
	}
	b.beginQRenewalLocked(registrationKey, claim)
	if observation := b.qObservations[registrationKey]; observation != nil {
		b.retireQObservationLocked(observation)
		b.passQObservationSlotLocked(claim)
	}
	if terminal {
		b.invalidateTerminalQ2ObservationLocked(r, remote, claim)
	}
}

// beginQRenewalLocked records that the registration of claim replaces the
// observation of registrationKey, if any, also one that its final notification
// ended or that another registration being handled replaces. Until the
// registration ends, a notification is refused as not sent, not as one of a
// canceled observation, so that the application keeps the observer. q2SendMu
// must be held.
func (b *Engine[C]) beginQRenewalLocked(registrationKey string, claim *qObservationClaim) {
	b.markQObservationRenewedLocked(registrationKey)
	_, terminal := b.qTerminalObservations[registrationKey]
	if b.qObservations[registrationKey] == nil && !terminal && len(b.qRenewals[registrationKey]) == 0 {
		return
	}
	if b.qRenewals == nil {
		b.qRenewals = make(map[string]map[*qObservationClaim]struct{})
	}
	if b.qRenewals[registrationKey] == nil {
		b.qRenewals[registrationKey] = make(map[*qObservationClaim]struct{})
	}
	b.qRenewals[registrationKey][claim] = struct{}{}
	claim.renews = registrationKey
}

// endQRenewalLocked ends what beginQRenewalLocked began for claim, if anything.
// When no observation was registered and no other registration is handled, the
// client is no longer an observer. That is remembered from now on: the handler
// may have run for longer than a cancellation is remembered. q2SendMu must be
// held.
func (b *Engine[C]) endQRenewalLocked(claim *qObservationClaim) {
	if claim == nil || claim.renews == "" {
		return
	}
	key := claim.renews
	claim.renews = ""
	renewals := b.qRenewals[key]
	if _, renewing := renewals[claim]; !renewing {
		return
	}
	delete(renewals, claim)
	if len(renewals) > 0 {
		return
	}
	delete(b.qRenewals, key)
	if b.qObservations[key] == nil {
		b.rememberQCancellationLocked(key, claim.order)
	}
}

// markQObservationRenewedLocked marks the observation of registrationKey, also
// one that its final notification ended, as registered again. q2SendMu must be
// held.
func (b *Engine[C]) markQObservationRenewedLocked(registrationKey string) {
	if observation := b.qObservations[registrationKey]; observation != nil {
		observation.renewed = true
	}
	if terminal, ok := b.qTerminalObservations[registrationKey]; ok {
		terminal.observation.renewed = true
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
	b.markQObservationRenewedLocked(key)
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
	var order RegistrationOrder
	if claim != nil {
		order = claim.order
	} else {
		order = b.nextRegistrationOrder(r)
	}
	observation := &qObservation{
		peer:     qPeer(r),
		identity: qTransferKey(r, remote, nil, true), key: transferKey,
		szx: szx, registrationKey: key, bodylessRequest: isQ2BodylessRequest(r),
		order: order, protected: isProtected(r.Context()),
		request: observationidentity.ReceivedRequest(r.Context()),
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
	b.endQRenewalLocked(claim)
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
//
// Its error tells what became of the notification. Check in this order:
//   - oscore.ErrOSCORERequired: it was not sent, and is refused if written
//     again. When it was the final one, or the error also wraps
//     ErrQBlockObservationCanceled, the observation has ended.
//   - ErrQBlockObservationCanceled: the client is no longer an observer, for
//     example because it did not acknowledge a CON notification (RFC 7641
//     Section 4.5), the final notification was sent, or the handler refused to
//     register the client again. Drop the observer: the engine remembers this
//     only for a limited time and number of observations, after which it no
//     longer handles the notification.
//   - ErrQBlockNotificationSuperseded: a newer notification replaced this one
//     before its first CON payload was acknowledged, or the client registered
//     again after that payload may have been sent. A final notification gets it
//     only for the latter: write a new one to end the new registration too.
//   - ErrMessageNotAcknowledged or ErrMessageReset: the client did not
//     acknowledge the first CON payload, or rejected it. The observer is
//     removed.
//   - client.RequestNotSentError: it was not sent, and the observation goes on.
//     With ErrQBlockTooLarge, its body or datagram does not fit: write the
//     current state later. Otherwise it may be written again. While the handler
//     of a registration that renews the observation runs, or its final
//     notification is being written, that fails again: do so once the handler
//     or that write has returned, not in a loop within that handler, and only
//     if the notification suits the observation that is registered then.
//   - Any other error: it may have been sent. The observer stays registered,
//     unless the notification was the final one.
//
// The first payload of a CON notification is sent with the context of
// response. If that context ends before the payload is acknowledged or its
// last retransmission times out (MAX_TRANSMIT_WAIT, RFC 7252 Section 4.8.2),
// the call fails with the context error and the observer stays registered:
// with a shorter deadline, a client that is gone is never detected by a
// notification that fits in one payload. Give such notifications no deadline,
// or one longer than MAX_TRANSMIT_WAIT. The other payloads are sent after the
// call returned, whether or not that context has ended by then.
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
	if !response.HasOption(message.ETag) {
		// The caller may write response again with another body, which must
		// not get the ETag made for this one.
		defer response.Remove(message.ETag)
	}
	transfer, err := b.cacheQBlock2Notification(response.Context(), key, generation.identity,
		response, mode, generation, nil)
	if errors.Is(err, ErrQBlockObservationCanceled) {
		return true, refusedQNotificationError(response)
	}
	if err != nil {
		return true, qNotificationNotSent(err)
	}
	return true, b.sendQ2Notification(response, transport, generation, mode, transfer)
}

// qNotificationNotSent returns err, with which a notification failed before it
// was handed to the transport, as a requestnotsent.Error, unless it tells that
// the notification must not be written again.
func qNotificationNotSent(err error) error {
	var notSent *requestnotsent.Error
	if errors.Is(err, ErrQBlockNotificationSuperseded) || errors.Is(err, ErrQBlockObservationCanceled) || errors.As(err, &notSent) {
		return err
	}
	return &requestnotsent.Error{Err: err}
}

// sendQ2Notification sends the first payload of the cached notification
// transfer and schedules the rest of its body, at the block size its progress
// counts in, that of its observation (newQ2SendTransfer), so that the
// payloads it records count for the progress.
func (b *Engine[C]) sendQ2Notification(response *pool.Message, transport Transport, observation *qObservation,
	mode message.Type, transfer *q2SendTransfer,
) error {
	key := observation.key
	// sentSZX of a notification is set before it is published and never
	// changes.
	szx := transfer.sentSZX
	b.q2SendMu.Lock()
	size := transfer.size
	b.q2SendMu.Unlock()
	count := max(int64(1), (size+szx.Size()-1)/szx.Size())
	first, _, err := b.buildQBlock2ResponseFrom(response.Context(), key, response.Token(), szx, 0, transfer)
	if err != nil {
		b.undoQ2Notification(observation, transfer, err)
		b.endQ2FirstNotificationSend(key, transfer, mode, nil)
		return b.q2NotificationSupersededError(observation, transfer, qNotificationNotSent(err), true)
	}
	first.SetType(mode)
	first.SetContext(responseadmission.WithAdmit(first.Context(), func() error { return b.checkQ2Transfer(observation, transfer) }))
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
	var notSent *requestnotsent.Error
	if errors.As(err, &notSent) {
		b.undoQ2Notification(observation, transfer, err)
	}
	b.endQ2FirstNotificationSend(key, transfer, mode, err)
	if errors.Is(err, context.Canceled) || errors.Is(err, errQNotificationDropped) {
		err = b.q2NotificationSupersededError(observation, transfer, err, notSent != nil)
	}
	if err != nil || count == 1 {
		return err
	}
	if response.HasOption(message.Observe) && !transfer.expires.After(time.Now()) {
		return errQNotificationExpired
	}
	nums, deadline := b.firstNotificationSet(key, mode, count)
	return b.scheduleQ2Set(q2BodyContext(response.Context()), &q2SetJob[C]{
		transport: transport, key: key, token: response.Token(), szx: szx, mode: mode,
		nums: nums, count: count, wholeBody: true, generation: transfer,
	}, deadline)
}

// errQNotificationDropped reports that the transfer of a notification was
// dropped before its first payload was written, e.g. as the client registered
// again.
var errQNotificationDropped = errors.New("the Q-Block observation was registered again or ended while its notification was prepared")

// errQNotificationExpired reports that the body of a notification expired before
// its first payload was acknowledged, so the client did not get the rest.
var errQNotificationExpired = errors.New("the Q-Block notification expired before its first payload was acknowledged")

// errQFinalNotificationPending reports that a notification was not sent as the
// final notification of its observation is being written.
var errQFinalNotificationPending = errors.New("the final notification of the Q-Block observation is being written")

// checkQ2Transfer returns an error when transfer, that of a notification for
// observation about to be written, is no longer stored, so that the client
// could not get the rest of it, unless a newer notification of the same
// registration replaced it.
func (b *Engine[C]) checkQ2Transfer(observation *qObservation, transfer *q2SendTransfer) error {
	b.q2SendMu.Lock()
	defer b.q2SendMu.Unlock()
	if b.q2Senders[observation.key] == transfer || transfer.replaced && !observation.renewed {
		return nil
	}
	return errQNotificationDropped
}

// undoQ2Notification undoes the notification of transfer, whose first payload
// was certainly not sent: observation goes on when it was the final one, unless
// err, its error, tells that the connection refuses later notifications, as the
// OSCORE exchange of observation has ended.
func (b *Engine[C]) undoQ2Notification(observation *qObservation, transfer *q2SendTransfer, err error) {
	if !errors.Is(err, oscore.ErrOSCORERequired) {
		b.restoreQObservation(observation, transfer)
	}
	b.withdrawQ2Transfer(observation.key, transfer)
}

// withdrawQ2Transfer removes transfer, whose first payload was not sent, unless
// another one is stored under key by now.
func (b *Engine[C]) withdrawQ2Transfer(key string, transfer *q2SendTransfer) {
	b.q2SendMu.Lock()
	defer b.q2SendMu.Unlock()
	if b.q2Senders[key] == transfer {
		b.removeQ2SenderLocked(key)
	}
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
		return &requestnotsent.Error{Err: context.Canceled}
	}
	first.SetContext(sendCtx)
	return transport.SendQBlock(first)
}

// q2NotificationSupersededError returns the error of a notification for
// observation whose first payload failed with err, or was not built, because
// transfer is gone: ErrQBlockNotificationSuperseded when a newer notification
// replaced it, or when the client registered again and may have got the payload;
// a requestnotsent.Error when the client registered again and the payload was
// not sent, so that the application does not take the observer for gone;
// ErrQBlockObservationCanceled when the observation was canceled, and err
// otherwise.
func (b *Engine[C]) q2NotificationSupersededError(observation *qObservation, transfer *q2SendTransfer, err error, notSent bool) error {
	b.q2SendMu.Lock()
	defer b.q2SendMu.Unlock()
	switch {
	case transfer.replaced:
		return ErrQBlockNotificationSuperseded
	case observation.renewed && notSent:
		return &requestnotsent.Error{Err: errQNotificationDropped}
	case observation.renewed:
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
// observer (RFC 7641 Section 4.5). Another notification written after a final
// one is from now on refused as one of an ended observation, not as not sent.
func (b *Engine[C]) endQ2FirstNotificationSend(key string, transfer *q2SendTransfer, mode message.Type, sendErr error) {
	if mode == message.Confirmable {
		b.endQ2AsyncSend(key, transfer, sendErr, true)
	}
	b.q2SendMu.Lock()
	transfer.finalPending = false
	b.q2SendMu.Unlock()
}

// registeredQNotification returns the registration that response is a
// notification of, and reports whether its token has, or had, one. A final
// response that the connection protects for a certain registration is refused
// when the client has registered again since: it would end the newer
// registration with a notification protected for the older one.
func (b *Engine[C]) registeredQNotification(response *pool.Message, remote net.Addr) (*qObservation, bool, error) {
	if isRequestCode(response.Code()) {
		return nil, false, nil
	}
	b.q2SendMu.Lock()
	observationKey := qObservationKey(response.Token(), remote)
	observation := b.qObservations[observationKey]
	if b.answersAnotherRequestLocked(response, observationKey, observation) {
		b.q2SendMu.Unlock()
		return nil, false, nil
	}
	if observation == nil {
		err := b.endedQObservationErrorLocked(observationKey)
		canceled := b.qCanceledObservations[observationKey].expires.After(time.Now())
		b.q2SendMu.Unlock()
		if err == nil && canceled {
			err = canceledQNotificationError(response)
		}
		return nil, err != nil, err
	}
	b.q2SendMu.Unlock()
	if arrival := observationidentity.RequestArrival(response.Context()); !response.HasOption(message.Observe) &&
		arrival != 0 && arrival < observation.order.arrival {
		return nil, true, &requestnotsent.Error{Err: errQNotificationDropped}
	}
	if responseadmission.RequiresProtection(response.Context()) && !observation.protected {
		// The connection may protect response for a later request with the
		// token, but its transfer would be served to plaintext requests.
		return nil, true, &requestnotsent.Error{
			Err: fmt.Errorf("%w: the observation of token %v is not protected", oscore.ErrOSCORERequired, response.Token()),
		}
	}
	// The token may have come to belong to a later registration since the
	// connection was called: response would replace its notification.
	if err := responseadmission.Check(response.Context()); err != nil {
		return nil, true, qNotificationNotSent(err)
	}
	return observation, true, nil
}

// answersAnotherRequestLocked reports whether response answers another request
// than that of observation, which registrationKey has, if not nil. q2SendMu must
// be held.
func (b *Engine[C]) answersAnotherRequestLocked(response *pool.Message, registrationKey string, observation *qObservation) bool {
	if observation != nil && observation.protected {
		// The connection does not know a plaintext observation, for which the
		// response may be. Otherwise it knows what the token belongs to: when it
		// accepted a later registration while the one of observation was
		// handled, its notifications are not for observation.
		answered, known := observationidentity.AnsweredRequest(response.Context())
		if responseadmission.AnswersOther(response.Context()) ||
			known && observation.request != nil && !answered.Same(*observation.request) {
			return true
		}
	}
	if observation != nil && response.HasOption(message.Observe) &&
		(observation.replacing || responseadmission.IsAnswer(response.Context())) {
		// It answers a registration without Q-Block: one with Q-Block would
		// have ended observation when it came (takeOverQObservationSlotLocked).
		return true
	}
	// The client of observation must not get the body of a response to a
	// request of another OSCORE identity.
	return isProtected(response.Context()) && (observation == nil || observation.protected) &&
		b.ofAnotherQPeerLocked(registrationKey, qPeer(response))
}

// canceledQNotificationError returns the error of response, written with the
// token of a canceled observation, or nil if it answers a later request.
func canceledQNotificationError(response *pool.Message) error {
	if responseadmission.IsAnswer(response.Context()) {
		return nil
	}
	return refusedQNotificationError(response)
}

// refusedQNotificationError returns the error of response, a notification of a
// canceled observation that was not sent. It also wraps
// oscore.ErrOSCORERequired when response would be protected, and any error with
// which the connection refuses it.
func refusedQNotificationError(response *pool.Message) error {
	err := responseadmission.Check(response.Context())
	if err == nil && isProtected(response.Context()) {
		err = &requestnotsent.Error{Err: oscore.ErrOSCORERequired}
	}
	if err != nil {
		return fmt.Errorf("%w: %w", ErrQBlockObservationCanceled, err)
	}
	return ErrQBlockObservationCanceled
}

// endedQObservationErrorLocked returns the error of a notification that may be
// written again although registrationKey has no observation now: a registration
// that renews it is being handled, or its final notification is being written
// and may turn out not to be sent. It returns nil when neither is so. q2SendMu
// must be held.
func (b *Engine[C]) endedQObservationErrorLocked(registrationKey string) error {
	if len(b.qRenewals[registrationKey]) > 0 {
		return &requestnotsent.Error{Err: errQNotificationDropped}
	}
	if terminal, ok := b.qTerminalObservations[registrationKey]; ok && terminal.transfer.finalPending && !terminal.observation.canceled {
		return &requestnotsent.Error{Err: errQFinalNotificationPending}
	}
	return nil
}

// isProtected reports whether ctx is that of a request protected with OSCORE.
func isProtected(ctx context.Context) bool {
	info, ok := oscore.RequestInfoFromContext(ctx)
	return ok && info.Protected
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

// validateQNotificationLocked returns an error when generation, the registration
// that a notification is prepared for, if any, is no longer registered.
// q2SendMu must be held.
func (b *Engine[C]) validateQNotificationLocked(generation *qObservation) error {
	switch {
	case generation == nil || b.qObservations[generation.registrationKey] == generation:
		return nil
	case generation.renewed:
		return &requestnotsent.Error{Err: errQNotificationDropped}
	}
	if err := b.endedQObservationErrorLocked(generation.registrationKey); err != nil {
		return err
	}
	return ErrQBlockObservationCanceled
}

// validateQNotificationTurnLocked is validateQNotificationLocked for the
// notification response with turn, which is also refused when a newer one of
// generation was retained, or is being copied in place of the one retained
// under key. A final notification ends the observation, whatever was written
// after it.
func (b *Engine[C]) validateQNotificationTurnLocked(key string, generation *qObservation, response *pool.Message,
	turn uint64,
) error {
	if generation == nil {
		return nil
	}
	loan := b.q2Loans[key]
	overtaken := generation.retainedTurn > turn || loan != nil && loan.loanTurn > turn
	if overtaken && response.HasOption(message.Observe) {
		return ErrQBlockNotificationSuperseded
	}
	return b.validateQNotificationLocked(generation)
}

func (b *Engine[C]) finishQNotificationLocked(key string, generation *qObservation, transfer *q2SendTransfer,
	turn uint64,
) {
	if generation == nil {
		return
	}
	// A final notification may be older than the one it replaces. When it is not
	// sent, the observation goes on, and a still older one must not follow.
	generation.retainedTurn = max(generation.retainedTurn, turn)
	if transfer.observation != nil {
		return
	}
	// Retire the registration, but leave the terminal body available to recovery.
	delete(b.qObservations, generation.registrationKey)
	b.rememberQCancellationLocked(generation.registrationKey, generation.order)
	// The terminal body keeps the observation's slot until it is retired or
	// a new registration of its token takes the slot over.
	transfer.observationSlot = false
	transfer.heldObservationSlot = true
	transfer.finalPending = true
	if b.qTerminalObservations == nil {
		b.qTerminalObservations = make(map[string]qTerminalObservation)
	}
	b.qTerminalObservations[generation.registrationKey] = qTerminalObservation{key: key, transfer: transfer, observation: generation}
}

// restoreQObservation puts back observation, which its final notification
// transfer ended, when the first payload of transfer was certainly not sent:
// the client still observes the resource. It is not put back when the client
// canceled it or registered again with its token meanwhile. The body of the
// notification is dropped; that of the notification before is gone.
func (b *Engine[C]) restoreQObservation(observation *qObservation, transfer *q2SendTransfer) {
	b.q2SendMu.Lock()
	defer b.q2SendMu.Unlock()
	terminal, ok := b.qTerminalObservations[observation.registrationKey]
	if !ok || terminal.transfer != transfer || observation.canceled ||
		b.qObservations[observation.registrationKey] != nil {
		return
	}
	// The slot that transfer holds passes back to the observation.
	b.forgetQTerminalObservationLocked(transfer)
	transfer.heldObservationSlot = false
	transfer.observationSlot = true
	b.removeQ2SenderLocked(observation.key)
	delete(b.qCanceledObservations, observation.registrationKey)
	b.qObservations[observation.registrationKey] = observation
}

// forgetQTerminalObservationLocked removes transfer, a retained body that
// gives up the observation slot it held, from the terminal bodies of its
// token. q2SendMu must be held.
func (b *Engine[C]) forgetQTerminalObservationLocked(transfer *q2SendTransfer) {
	if terminal, ok := b.qTerminalObservations[transfer.terminalObservationKey]; ok && terminal.transfer == transfer {
		delete(b.qTerminalObservations, transfer.terminalObservationKey)
	}
}
