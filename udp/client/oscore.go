package client

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"time"

	"github.com/plgd-dev/go-coap/v3/internal/connctx"
	"github.com/plgd-dev/go-coap/v3/internal/deregistration"
	"github.com/plgd-dev/go-coap/v3/internal/observationidentity"
	"github.com/plgd-dev/go-coap/v3/internal/observationinstance"
	"github.com/plgd-dev/go-coap/v3/internal/protectedtokens"
	"github.com/plgd-dev/go-coap/v3/internal/receivedcontext"
	"github.com/plgd-dev/go-coap/v3/internal/responseadmission"
	"github.com/plgd-dev/go-coap/v3/internal/responseprotection"
	"github.com/plgd-dev/go-coap/v3/message"
	"github.com/plgd-dev/go-coap/v3/message/codes"
	"github.com/plgd-dev/go-coap/v3/message/pool"
	"github.com/plgd-dev/go-coap/v3/net/blockwise"
	"github.com/plgd-dev/go-coap/v3/net/client"
	"github.com/plgd-dev/go-coap/v3/net/observation"
	"github.com/plgd-dev/go-coap/v3/net/oscore"
	"github.com/plgd-dev/go-coap/v3/net/responsewriter"
)

type udpOSCOREExchange struct {
	context        *oscore.Context
	exchange       oscore.Exchange
	record         *udpOSCOREExchangeRecord
	observe        bool
	qBlock2        bool
	proxied        bool
	expires        time.Time
	cancelContext  *oscore.Context
	cancelExchange oscore.Exchange
	cancelExpires  time.Time
	// answered reports that exchange got its final response while an Observe
	// cancellation was pending: the entry is kept only for the response to
	// the cancellation, and responses are no longer verified with exchange.
	answered bool
	// owner is the observation that the exchange registers, as the
	// observation handler knows it, or nil.
	owner any
	// registration identifies the Observe registration that exchange belongs
	// to: exchange is that of the registration itself, or of a block-wise
	// continuation of a response to it. It is nil for any other request. A
	// response verified with exchange, and not with cancelExchange, answers
	// the registration (see observationinstance.WithRegistrationAnswer).
	registration *udpOSCORERegistration
}

// udpOSCORERegistration identifies an Observe registration, or a refresh of it,
// by its address.
type udpOSCORERegistration struct {
	// accepted is set once a response with Observe answered it. A response
	// without Observe refuses it before that, and ends the observation after.
	accepted atomic.Bool
}

// markAnswer records on resp, verified with the exchange of r or of a
// continuation of a response to it, that it does not answer a deregistration:
// it is a notification, whatever its unprotected type and message ID tell, or
// it refuses r. The message keeps that also when a processor or a Q-Block
// route replaces its context.
func (r *udpOSCORERegistration) markAnswer(resp *pool.Message, hasObserve bool) {
	if hasObserve || !r.accepted.Load() {
		resp.SetAnswersRegistration(true)
	}
}

// oscoreRegistrationContextKey is the key of the *udpOSCORERegistration that a
// response answers, in the context of the response.
type oscoreRegistrationContextKey struct{ connctx.MessageKey }

// errOSCOREContinuationSuperseded is returned for a block-wise continuation of
// a response to an Observe registration that is not sent, as a later request
// with the token, such as the deregistration or the continuation of its
// response, or a new registration once the deregistration returned, has
// published its exchange, or as the response to the deregistration replaced
// the response it continues (see blockwise.ContinuationReplaced): the
// continuation would replace the exchange that verifies the response to that
// request. The continuations of the two responses are written by goroutines of
// their own (see writeBlock2Continuation), so they publish in either order; in
// the other one, the later request replaces the exchange of the continuation.
//
// A late continuation can still be sent while neither tells: from the time a
// response to the later request was verified, which removes its exchange, until
// block-wise transfer has handled it, or, if that response is no Block2 block,
// e.g. a 2.31 response to a block of the deregistration, until the next request
// is published. So can one that asks for the response again from its first
// block, as it belongs to no transfer. This is harmless: it costs one needless
// request, and the next request with the token, if any, replaces its exchange,
// so that the reply to it is refused.
var errOSCOREContinuationSuperseded = errors.New("continuation of a superseded response to an Observe registration")

// errOSCOREExchangeAnswered is returned for a response that only the
// answered exchange of an entry could verify.
var errOSCOREExchangeAnswered = fmt.Errorf("%w: OSCORE exchange already answered", oscore.ErrNoSecurityContext)

// pendingCancellation reports whether e has an Observe cancellation whose
// response may still arrive at now.
func (e udpOSCOREExchange) pendingCancellation(now time.Time) bool {
	return e.cancelContext != nil && (e.cancelExpires.IsZero() || now.Before(e.cancelExpires))
}

// verifiedBy returns the security context that verified a response to the
// cancellation of the observation, or to the request of the exchange.
func (e udpOSCOREExchange) verifiedBy(cancellation bool) *oscore.Context {
	if cancellation {
		return e.cancelContext
	}
	return e.context
}

// expired reports whether e has expired at now. An exchange whose Observe
// cancellation is pending has not: Observation.Cancel ends the observation
// before it sends the cancellation, whose response must still be verified.
func (e udpOSCOREExchange) expired(now time.Time) bool {
	return !e.expires.IsZero() && !now.Before(e.expires) && !e.pendingCancellation(now)
}

// releasedWith reports whether e is released with observation, an ended
// observation with the token of e: when e is the exchange of a registration
// that observation owns, or of a registration that has no owner. Every
// registration of the observation handler has an owner (see
// oscoreRegistrationOwner), so a registration without one was sent with Do:
// the release goes by the token for it, as it did before owners were
// recorded.
func (e udpOSCOREExchange) releasedWith(observation any) bool {
	return e.observe && (e.owner == observation || e.owner == nil && e.exchange.IsObserve())
}

type udpOSCOREExchangeRecord struct {
	exchange        udpOSCOREExchange
	requestExchange oscore.Exchange
	previous        *udpOSCOREExchangeRecord
	state           udpOSCOREExchangeState
}

type udpOSCOREExchangeState uint8

const (
	udpOSCOREExchangePending udpOSCOREExchangeState = iota
	udpOSCOREExchangeSent
	udpOSCOREExchangeFailed

	maxOSCOREExchangeRecordsPerToken = 64
)

type udpOSCORERequestContextKey struct{ connctx.MessageKey }

// udpPlaintextRequestContextKey is the key of a plaintext request in its context:
// a udpOSCORERequestContext without context and exchange.
type udpPlaintextRequestContextKey struct{ connctx.MessageKey }

type udpOSCORERequestContext struct {
	context  *oscore.Context
	exchange oscore.Exchange
	code     codes.Code
	options  *observationidentity.RequestOptions
	// payload is that of a FETCH request, or nil.
	payload *observationidentity.Payload
	// handled tells whether the application got the request.
	handled *observationidentity.Handled
	// others holds, for an observation, the other registrations that its token
	// belonged to and whose observers the application may still notify (see
	// registerObservationLocked).
	others observationidentity.Requests
	// generation tells an observation stored in oscoreObservations from the
	// same observation after a response was let through for it (see
	// storeObservationLocked).
	generation uint64
	// arrival numbers the request among the requests of the
	// connection in the order they arrive, so that a late handler response
	// tells a later request with its token from an earlier one (see
	// handlerResponseOwnsTokenLocked).
	arrival uint64
	// conn and token are those the request came with: a context with the
	// request may be used for a response to another one (see
	// withObservationRequestInfo).
	conn  *Conn
	token string
	// final is set in the context of the final notification of the
	// observation that the request registered: its payloads are protected for
	// the observation, which the first of them ends.
	final bool
}

func udpPoolMessageToOSCOREMessage(msg *pool.Message) (message.Message, error) {
	payload, err := msg.ReadBody()
	if err != nil {
		return message.Message{}, err
	}
	return message.Message{
		Code:      msg.Code(),
		Token:     msg.Token(),
		Options:   msg.Options(),
		Payload:   payload,
		Type:      msg.Type(),
		MessageID: msg.MessageID(),
	}, nil
}

// setMessagePreservingControlMessage replaces the message of msg and keeps
// what the transport recorded on receipt. pool.Message.SetMessage keeps the
// sequence number; this helper restores the control message and whether the
// message was matched to a request by message ID.
func setMessagePreservingControlMessage(msg *pool.Message, replacement message.Message) {
	controlMessage := msg.ControlMessage()
	matched, answersRegistration := msg.MatchedByMessageID(), msg.AnswersRegistration()
	msg.SetMessage(replacement)
	msg.SetControlMessage(controlMessage)
	msg.SetMatchedByMessageID(matched)
	msg.SetAnswersRegistration(answersRegistration)
}

type oscoreOuterBlockwiseContextKey struct{ connctx.MessageKey }

// oscoreResponseAlreadyProcessedContextKey is the key of the connection that
// verified a response in the context of it.
type oscoreResponseAlreadyProcessedContextKey struct{ connctx.MessageKey }

// udpOSCOREResponseArrivalContextKey is the key of the arrival of a response in
// its context (see udpOSCOREMessage).
type udpOSCOREResponseArrivalContextKey struct{ connctx.MessageKey }

func isOSCOREResponseAlreadyProcessed(resp *pool.Message) bool {
	if resp.Context() == nil {
		return false
	}
	return verifiedBy(resp.Context()) != nil
}

// verifiedBy returns the connection that verified the response with the context
// ctx, or nil if none did.
func verifiedBy(ctx context.Context) *Conn {
	cc, _ := ctx.Value(oscoreResponseAlreadyProcessedContextKey{}).(*Conn)
	return cc
}

func (cc *Conn) protectOutgoingRequest(req *pool.Message) (*pool.Message, func(bool), error) {
	wireReq, finish, _, err := cc.protectOutgoingMessage(req)
	return wireReq, finish, err
}

// protectOutgoingMessage is protectOutgoingRequest that also returns, for a
// response, the function to call, unless nil, when the response is certainly
// not sent (see protectObservationResponse).
func (cc *Conn) protectOutgoingMessage(req *pool.Message) (*pool.Message, func(bool), func() bool, error) {
	if cc.oscoreProcessor == nil {
		return req, nil, nil, nil
	}
	if cc.isOuterBlockwiseContinuation(req) {
		return req, nil, nil, nil
	}
	if codes.IsResponseClassCode(req.Code()) {
		notSent, err := cc.protectObservationResponse(req)
		if err != nil {
			return nil, nil, nil, err
		}
		return req, nil, notSent, nil
	}
	if req.Code() == codes.Empty {
		return req, nil, nil, nil
	}
	// Any other code is protected as a request: OSCORE protects only GET to
	// iPATCH, so a request with another method code, or a message whose code
	// has a reserved class, fails rather than being sent in plaintext.
	wireReq, finish, err := cc.protectRequestMessage(req)
	return wireReq, finish, nil, err
}

func (cc *Conn) isOuterBlockwiseContinuation(req *pool.Message) bool {
	if req.Context() != nil {
		if outerBlockwise, _ := req.Context().Value(oscoreOuterBlockwiseContextKey{}).(bool); outerBlockwise {
			return true
		}
	}
	return cc.oscoreOuterBlockwise && req.HasOption(message.OSCORE) &&
		(req.HasOption(message.Block1) || req.HasOption(message.Block2)) &&
		cc.hasOSCOREExchange(req.Token())
}

func (cc *Conn) protectRequestMessage(req *pool.Message) (*pool.Message, func(bool), error) {
	original, err := udpPoolMessageToOSCOREMessage(req)
	if err != nil {
		return nil, nil, fmt.Errorf("read request for OSCORE: %w", err)
	}
	protected, context, exchange, err := cc.oscoreProcessor.ProtectRequestWithContext(original)
	if err != nil {
		return nil, nil, err
	}
	if err = cc.validateQBlockObserveContext(req, context); err != nil {
		return nil, nil, err
	}
	cleanupExchange, err := cc.trackOSCOREExchange(req, context, exchange)
	if err != nil {
		return nil, nil, err
	}
	wireRequest := cc.AcquireMessage(req.Context())
	wireRequest.SetMessage(protected)
	wireRequest.SetControlMessage(req.ControlMessage())
	finish := func(sent bool) {
		cleanupExchange(sent)
		cc.ReleaseMessage(wireRequest)
	}
	return wireRequest, finish, nil
}

func (cc *Conn) hasOSCOREExchange(token message.Token) bool {
	cc.oscoreMu.Lock()
	defer cc.oscoreMu.Unlock()
	key := string(token)
	exchange, ok := cc.oscoreExchanges[key]
	return ok && (!exchange.expired(time.Now()) || cc.hasPendingOSCOREObservation(key, exchange))
}

func (cc *Conn) requiresOSCOREResponse(token message.Token) bool {
	cc.oscoreMu.Lock()
	defer cc.oscoreMu.Unlock()
	if cc.oscoreRequiredResponses.Has(string(token), time.Now()) {
		return true
	}
	key := string(token)
	exchange, ok := cc.oscoreExchanges[key]
	return ok && (!exchange.expired(time.Now()) || cc.hasPendingOSCOREObservation(key, exchange))
}

// oscoreRegistrationOwner returns the observation that req
// registers, when registration is set: the active observation of the
// observation handler with the token, which it stores before it sends the
// registration. When no such observation is active, it returns
// endedOSCORERegistrationOwner for a registration of the observation handler,
// whose observation has ended, and nil for one that a caller sends with Do.
// It returns nil for another request.
func (cc *Conn) oscoreRegistrationOwner(req *pool.Message, registration bool) any {
	if !registration || cc.observationHandler == nil {
		return nil
	}
	if cc.beforeOSCORERegistrationOwnerLookup != nil {
		cc.beforeOSCORERegistrationOwnerLookup()
	}
	o, ok := cc.observationHandler.GetObservationByToken(req.Token())
	if cc.afterOSCORERegistrationOwnerLookup != nil {
		cc.afterOSCORERegistrationOwnerLookup()
	}
	if ok {
		return o
	}
	if cc.isManagedOSCORERegistration(req) {
		return endedOSCORERegistrationOwner
	}
	return nil
}

// endedOSCOREObservation stands for an observation that has ended.
type endedOSCOREObservation struct{ _ byte }

// endedOSCORERegistrationOwner is the owner of a registration of the
// observation handler whose observation has ended before its owner was looked
// up. Its release may have run already and found nothing, so the
// registration must not wait for it: no observation is ever this owner, so
// the registration is released, or its exchange expires, as one whose owner
// has ended.
var endedOSCORERegistrationOwner any = &endedOSCOREObservation{}

// isManagedOSCORERegistration reports whether req is a registration that the
// observation handler sends for an observation (see doObserve), not one that
// a caller sends with Do, also with a message that it passed to DoObserve
// before. The registration is found by its token, as its body may be sent in
// blocks, each a message of its own.
func (cc *Conn) isManagedOSCORERegistration(req *pool.Message) bool {
	return cc.oscoreManagedRegistrations.marked(string(req.Token()))
}

// observeManaged runs register, which sends req as the registration of an
// observation, with the token of req marked as such (see
// isManagedOSCORERegistration). The mark is kept by the connection, not in
// req, which belongs to the caller and may be sent again with Do once the
// registration is answered or given up. Each registration with the token
// holds the mark until it returns, so one that gives up, e.g. as another one
// took the token, does not remove the mark of the other. A request that
// reuses the token while a registration is sent is marked as well: a token is
// not used by two requests at once.
func (cc *Conn) observeManaged(req *pool.Message, register func() (client.Observation, error)) (client.Observation, error) {
	token := string(req.Token())
	cc.oscoreManagedRegistrations.add(token)
	defer cc.oscoreManagedRegistrations.remove(token)
	return register()
}

// oscoreRegistrationMarks counts, by token, the registrations that doObserve
// is sending.
type oscoreRegistrationMarks struct {
	mu     sync.Mutex
	counts map[string]int
}

func (m *oscoreRegistrationMarks) add(token string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.counts == nil {
		m.counts = make(map[string]int)
	}
	m.counts[token]++
}

func (m *oscoreRegistrationMarks) remove(token string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.counts[token] <= 1 {
		delete(m.counts, token)
		return
	}
	m.counts[token]--
}

func (m *oscoreRegistrationMarks) marked(token string) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.counts[token] > 0
}

// isOSCOREObservationExchangeActive reports whether a notification may keep
// exchange, the OSCORE exchange with key, from expiring: when it is the
// exchange of a registration that has no owner, or whose owner is still the
// active observation of the observation handler. The owner can end before or
// while its registration is sent, and its release then lets the exchange
// expire, or finds nothing, as the exchange is not published yet. A
// registration is published with an expiry, and a notification must not lift
// it once the owner has ended. The observation handler makes an observation
// inactive before it lets the connection release it under oscoreMu: when the
// owner is active here, that release runs after this and lets the exchange
// expire. The handler does not call the connection while it looks the
// observation up, so oscoreMu may be held.
func (cc *Conn) isOSCOREObservationExchangeActive(key string, exchange udpOSCOREExchange) bool {
	if !exchange.observe {
		return false
	}
	if exchange.owner == nil {
		return true
	}
	o, ok := cc.observationHandler.GetObservationByToken(message.Token(key))
	return ok && any(o) == exchange.owner
}

func (cc *Conn) hasPendingOSCOREObservation(token string, exchange udpOSCOREExchange) bool {
	if !exchange.observe || cc.observationHandler == nil {
		return false
	}
	_, exists := cc.observationHandler.GetObservationByToken(message.Token(token))
	return exists
}

func (cc *Conn) trackOSCOREExchange(
	req *pool.Message, context *oscore.Context, exchange oscore.Exchange,
) (func(bool), error) {
	key := oscore.ExchangeTrackerKey(req.Token())
	observeValue, observeErr := req.Options().Observe()
	isObserveRequest := observeErr == nil
	owner := cc.oscoreRegistrationOwner(req, isObserveRequest && observeValue == 0)
	expires := time.Now().Add(ExchangeLifetime)
	registration := continuedOSCORERegistration(req)
	if cc.beforeOSCOREExchangePublication != nil {
		cc.beforeOSCOREExchangePublication()
	}
	cc.oscoreMu.Lock()
	previous, hadPrevious := cc.oscoreExchanges[key]
	var previousRecord *udpOSCOREExchangeRecord
	if hadPrevious {
		previousRecord = previous.record
		if previousRecord == nil {
			previousRecord = &udpOSCOREExchangeRecord{
				exchange: previous,
				state:    udpOSCOREExchangeSent,
			}
		}
	}
	previousRecord, previousCount := pruneOSCOREExchangeRecords(previousRecord, time.Now())
	hadPrevious = previousRecord != nil
	if previousCount >= maxOSCOREExchangeRecordsPerToken {
		cc.oscoreMu.Unlock()
		return nil, fmt.Errorf(
			"too many pending OSCORE exchanges for token: limit %d",
			maxOSCOREExchangeRecordsPerToken,
		)
	}
	if hadPrevious {
		previous = previousRecord.exchange
	}
	if registration != nil && isOSCOREContinuationSuperseded(req, registration, previous, hadPrevious) {
		cc.oscoreMu.Unlock()
		return nil, errOSCOREContinuationSuperseded
	}
	if isObserveRequest && observeValue == 0 {
		registration = &udpOSCORERegistration{}
	}
	next := udpOSCOREExchange{
		context:  context,
		exchange: exchange,
		observe:  isObserveRequest,
		qBlock2:  req.HasOption(message.QBlock2),
		proxied:  req.HasOption(message.ProxyURI),
		expires:  expires,
		owner:    owner,

		registration: registration,
	}
	if isObserveRequest && observeValue == 1 && hadPrevious && previous.observe {
		next = previous
		next.cancelContext = context
		next.cancelExchange = exchange
		next.cancelExpires = expires
	}
	record := &udpOSCOREExchangeRecord{
		exchange:        next,
		requestExchange: exchange,
		previous:        previousRecord,
		state:           udpOSCOREExchangePending,
	}
	next.record = record
	record.exchange = next
	cc.oscoreExchanges[key] = next
	cc.oscoreRequiredResponses.Add(key, exchange, time.Time{})
	cc.oscoreMu.Unlock()
	return func(sent bool) {
		cc.finishOSCOREExchange(key, record, sent)
	}, nil
}

// isOSCOREContinuationSuperseded reports whether req, a continuation of a
// response to registration, must not be sent (see
// errOSCOREContinuationSuperseded). previous is the exchange stored for its
// token, if hadPrevious. It alone does not tell: it is gone from the time a
// response to the later request was verified until that is continued.
// The caller holds oscoreMu.
func isOSCOREContinuationSuperseded(
	req *pool.Message, registration *udpOSCORERegistration, previous udpOSCOREExchange, hadPrevious bool,
) bool {
	return hadPrevious && previous.registration != registration || blockwise.ContinuationReplaced(req.Context())
}

// continuedOSCORERegistration returns the Observe registration whose response
// req, a block-wise continuation, continues, or nil if there is none.
func continuedOSCORERegistration(req *pool.Message) *udpOSCORERegistration {
	response, ok := blockwise.ContinuationOf(req.Context())
	if !ok {
		return nil
	}
	registration, _ := response.Value(oscoreRegistrationContextKey{}).(*udpOSCORERegistration)
	return registration
}

func pruneOSCOREExchangeRecords(
	record *udpOSCOREExchangeRecord,
	now time.Time,
) (*udpOSCOREExchangeRecord, int) {
	var head, tail *udpOSCOREExchangeRecord
	count := 0
	for current := record; current != nil; {
		next := current.previous
		if current.state != udpOSCOREExchangeFailed && !current.exchange.expired(now) {
			if head == nil {
				head = current
			} else {
				tail.previous = current
			}
			tail = current
			count++
		}
		current = next
	}
	if tail != nil {
		tail.previous = nil
	}
	return head, count
}

func (cc *Conn) finishOSCOREExchange(key string, record *udpOSCOREExchangeRecord, sent bool) {
	cc.oscoreMu.Lock()
	defer cc.oscoreMu.Unlock()
	if sent {
		if record.state == udpOSCOREExchangePending {
			previous := record.previous
			record.state = udpOSCOREExchangeSent
			record.previous = nil
			for previous != nil {
				cc.removeUnreachableOSCORERequirement(key, previous)
				previous = previous.previous
			}
			cc.removeUnreachableOSCORERequirement(key, record)
		}
		return
	}
	record.state = udpOSCOREExchangeFailed
	current, exists := cc.oscoreExchanges[key]
	if !exists || current.record != record {
		cc.oscoreRequiredResponses.Remove(key, record.requestExchange)
		return
	}
	cc.oscoreRequiredResponses.Remove(key, record.requestExchange)
	previous := record.previous
	now := time.Now()
	for previous != nil && !restorableOSCOREExchangeRecord(previous, now) {
		previous = previous.previous
	}
	if previous == nil {
		delete(cc.oscoreExchanges, key)
		return
	}
	cc.oscoreExchanges[key] = previous.exchange
}

func (cc *Conn) removeUnreachableOSCORERequirement(key string, record *udpOSCOREExchangeRecord) {
	current, exists := cc.oscoreExchanges[key]
	if exists && (current.exchange == record.requestExchange ||
		current.cancelExchange == record.requestExchange ||
		oscoreExchangeRecordReachable(current.record, record)) {
		return
	}
	cc.oscoreRequiredResponses.Remove(key, record.requestExchange)
}

func oscoreExchangeRecordReachable(head, target *udpOSCOREExchangeRecord) bool {
	for current := head; current != nil; current = current.previous {
		if current == target {
			return true
		}
	}
	return false
}

func (cc *Conn) unprotectIncomingResponse(resp *pool.Message) error {
	_, err := cc.unprotectResponse(resp, false, nil)
	return err
}

// unprotectResponseOfSender is unprotectIncomingResponse. It returns also the
// security context that verified resp, or nil if it came unprotected. If check
// is not nil and returns an error for that context, resp is refused with it and
// the exchange stays as it is.
func (cc *Conn) unprotectResponseOfSender(resp *pool.Message, check func(sender *oscore.Context) error) (*oscore.Context, error) {
	return cc.unprotectResponse(resp, false, check)
}

// unprotectReassembledResponse unprotects resp after Outer Block-wise, which saw
// only its outer options. A block of an Inner Block2 transfer is refused, as
// nothing asks for the other ones. Its exchange stays, so the token still needs
// a protected response. A Q-Block transfer takes its blocks itself (see
// takeVerifiedQBlockResponse).
func (cc *Conn) unprotectReassembledResponse(resp *pool.Message) error {
	_, err := cc.unprotectResponse(resp, true, nil)
	return err
}

// refusedResponseError is the error of a response that OSCORE verified, and that
// is refused all the same.
type refusedResponseError struct {
	err error
	// observed tells whether the response carries Observe.
	observed bool
	// registration is the Observe registration that the response answers, and
	// owner its observation, as udpOSCOREExchange has them.
	registration *udpOSCORERegistration
	owner        any
	// exchange is that of the token when the response was verified, with its
	// cancelExchange if cancellation is set.
	exchange     udpOSCOREExchange
	cancellation bool
}

func (e *refusedResponseError) Error() string {
	return e.err.Error()
}

func (e *refusedResponseError) Unwrap() error {
	return e.err
}

// responseRefusalContextKey is the key of an error in the context of a message that
// takes the place of a refused response for the request that waits for it.
type responseRefusalContextKey struct{ connctx.MessageKey }

// responseRefusalOf returns the error with which the response that resp stands for
// was refused, or nil if resp is a response.
func responseRefusalOf(resp *pool.Message) error {
	if resp.Context() == nil {
		return nil
	}
	refusal, _ := resp.Context().Value(responseRefusalContextKey{}).(error)
	return refusal
}

// endWaitForRefusedResponse ends the wait for resp, which was refused, with err:
// OSCORE takes no other response to the same request, so none would end it. What
// waits is found as for a response that is accepted. Nothing does if another
// request took over the token since resp was verified. It reports whether resp is
// a notification for an observation that goes on.
func (cc *Conn) endWaitForRefusedResponse(resp *pool.Message, refused *refusedResponseError, err error) (goesOn bool) {
	goesOn = cc.failRefusedRegistration(resp.Token(), refused, err)
	if !cc.isAnswerOfCurrentRequest(resp.Token(), refused) {
		return goesOn
	}
	refusal := cc.AcquireMessage(context.WithValue(resp.Context(), responseRefusalContextKey{}, err))
	refusal.SetToken(resp.Token())
	refusal.SetMatchedByMessageID(resp.MatchedByMessageID())
	if refused.observed {
		refusal.SetObserve(0)
	}
	if refused.registration != nil {
		refused.registration.markAnswer(refusal, refused.observed)
	}
	cc.failQBlockRequest(refusal, err)
	if !cc.handleTokenlessResponse(nil, refusal) && !cc.handleTokenResponse(nil, refusal) {
		cc.ReleaseMessage(refusal)
	}
	return goesOn
}

// isAnswerOfCurrentRequest reports whether the request that refused answers still
// has the token, as updateOSCOREExchangeResponse checks it for an accepted response.
func (cc *Conn) isAnswerOfCurrentRequest(token message.Token, refused *refusedResponseError) bool {
	cc.oscoreMu.Lock()
	defer cc.oscoreMu.Unlock()
	current, ok := cc.oscoreExchanges[string(token)]
	return ok && current.exchange == refused.exchange.exchange &&
		(!refused.cancellation || current.cancelExchange == refused.exchange.cancelExchange)
}

// failRefusedRegistration ends the wait of an observation for the first response to
// its registration. Another response that is still fetched may complete it, unless
// the refused one has no Observe option: then no notification follows (see
// observationinstance.Registration). It reports whether the refused response is a
// notification for an observation that goes on.
func (cc *Conn) failRefusedRegistration(token message.Token, refused *refusedResponseError, err error) bool {
	if refused.owner == nil {
		return false
	}
	req, ok := cc.observationHandler.GetObservationRequest(token)
	if !ok {
		return false
	}
	defer cc.ReleaseMessage(req)
	if instance, _ := observationinstance.From(req.Context()); instance != refused.owner {
		return false
	}
	registration := observationinstance.RegistrationOf(req.Context())
	if registration == nil {
		return refused.observed && observationinstance.IsRegistered(req.Context())
	}
	if !refused.observed {
		registration.Fail(err)
		return false
	}
	registration.Refuse(err)
	return !registration.Failed()
}

// isBlockOfTransfer reports whether the block option id in options tells that the
// payload is only a part of the body, or asks for such a part. The M bit of a
// Block2 option in a request means nothing (RFC 7959 section 2.2).
func isBlockOfTransfer(options message.Options, id message.OptionID, inRequest bool) bool {
	value, err := options.GetUint32(id)
	if err != nil {
		return !errors.Is(err, message.ErrOptionNotFound)
	}
	_, num, more, err := blockwise.DecodeBlockOption(value)
	return err != nil || num != 0 || more && (id == message.Block1 || !inRequest)
}

func (cc *Conn) unprotectResponse(
	resp *pool.Message, reassembled bool, check func(sender *oscore.Context) error,
) (*oscore.Context, error) {
	key := oscore.ExchangeTrackerKey(resp.Token())
	exchange, ok := cc.oscoreExchangeForResponse(key)
	if !resp.HasOption(message.OSCORE) {
		return nil, cc.acceptUnprotectedResponse(resp, exchange, ok)
	}
	if !ok {
		return nil, oscore.ErrNoSecurityContext
	}
	outer, err := udpPoolMessageToOSCOREMessage(resp)
	if err != nil {
		return nil, fmt.Errorf("read OSCORE response: %w", err)
	}
	plaintext, usedCancelExchange, err := cc.unprotectResponseWithExchange(outer, exchange, reassembled, check)
	if err != nil {
		if errors.Is(err, oscore.ErrReplayTrackingLimit) {
			cc.failQBlockRoute(resp.Token(), err)
		}
		return nil, err
	}
	responseOption, err := oscore.UnmarshalOption(findOSCOREOption(resp.Options()))
	if err != nil {
		return nil, fmt.Errorf("decode OSCORE response option: %w", err)
	}
	hasObserve := plaintext.Options.HasOption(message.Observe)
	if hasObserve && exchange.registration != nil && !usedCancelExchange {
		// Before the exchange is updated, so that a final response handled
		// concurrently, which ends that exchange, finds the registration
		// accepted.
		exchange.registration.accepted.Store(true)
	}
	if err := cc.updateOSCOREExchangeResponse(key, exchange, usedCancelExchange, hasObserve, plaintext.Options); err != nil {
		return nil, err
	}
	if hasObserve && len(responseOption.PartialIV) > 0 {
		observation.SetAuthenticatedSequenceNumber(resp, oscore.PartialIVNumber(responseOption.PartialIV))
	}
	setMessagePreservingControlMessage(resp, plaintext)
	if exchange.registration != nil && !usedCancelExchange {
		exchange.registration.markAnswer(resp, hasObserve)
		resp.SetContext(context.WithValue(
			observationinstance.WithRegistrationAnswer(resp.Context()),
			oscoreRegistrationContextKey{}, exchange.registration,
		))
	}
	cc.setResponseProtection(resp, responseprotection.Verified)
	return exchange.verifiedBy(usedCancelExchange), nil
}

// plaintextResponseContextKey is the key of the responseprotection.State, in the
// context of a response that was accepted without OSCORE protection although
// it answers no protected request.
type plaintextResponseContextKey struct{ connctx.MessageKey }

// plaintextResponseOf returns how resp was accepted without protection, or
// responseprotection.Undecided for any other response. Such a response is given
// only to the UnmatchedResponseHandler, never to a request or an observation of
// the connection: they are all protected.
func plaintextResponseOf(resp *pool.Message) responseprotection.State {
	if resp.Context() == nil {
		return responseprotection.Undecided
	}
	accepted, _ := resp.Context().Value(plaintextResponseContextKey{}).(responseprotection.State)
	return accepted
}

// isOSCOREResponseDecided reports whether resp needs no further OSCORE
// processing: it was verified, or accepted without protection.
func isOSCOREResponseDecided(resp *pool.Message) bool {
	return isOSCOREResponseAlreadyProcessed(resp) || oscore.IsUnprotectedError(resp.Context()) || plaintextResponseOf(resp).Plaintext()
}

// setResponseProtection records in resp how it was accepted, and in its
// context, which a message that block-wise transfer assembles takes over.
func (cc *Conn) setResponseProtection(resp *pool.Message, state responseprotection.State) {
	resp.SetResponseProtection(state)
	cc.markResponseProtection(resp)
	// A response in outer blocks was recorded before.
	receivedcontext.Update(resp)
}

// markResponseProtection marks the context of resp with how resp was accepted,
// unless it is marked so already. It is called again once resp is handled, as
// the processor set by WithProcessReceivedMessageFunc may have replaced the
// context.
func (cc *Conn) markResponseProtection(resp *pool.Message) {
	ctx := resp.Context()
	if ctx == nil {
		ctx = context.Background()
	}
	switch state := resp.ResponseProtection(); state {
	case responseprotection.Undecided:
	case responseprotection.Verified:
		if verifiedBy(ctx) != cc {
			resp.SetContext(context.WithValue(ctx, oscoreResponseAlreadyProcessedContextKey{}, cc))
		}
	case responseprotection.UnprotectedError:
		if !oscore.IsUnprotectedError(ctx) {
			resp.SetContext(oscore.ContextWithUnprotectedProcessingError(ctx))
		}
	case responseprotection.UnprotectedProxyError:
		if !oscore.IsUnprotectedError(ctx) {
			resp.SetContext(oscore.ContextWithUnprotectedProxyError(ctx))
		}
	case responseprotection.UnsolicitedPlaintext, responseprotection.ExpectedPlaintext:
		if plaintextResponseOf(resp) != state {
			resp.SetContext(context.WithValue(ctx, plaintextResponseContextKey{}, state))
		}
	}
}

// acceptUnprotectedResponse decides whether resp, which carries no OSCORE
// option, may be handled. For an exchange only the unprotected error responses
// RFC 8613 section 8.3 allows (and, for a proxied exchange, proxy errors) are
// accepted; their context records that. Without an exchange see
// acceptPlaintextResponse.
func (cc *Conn) acceptUnprotectedResponse(resp *pool.Message, exchange udpOSCOREExchange, hasExchange bool) error {
	if !hasExchange {
		return cc.acceptPlaintextResponse(resp)
	}
	if exchange.proxied && oscore.IsUnprotectedProxyErrorCode(resp.Code()) {
		cc.setResponseProtection(resp, responseprotection.UnprotectedProxyError)
		return nil
	}
	if oscore.IsUnprotectedProcessingErrorCode(resp.Code()) {
		cc.setResponseProtection(resp, responseprotection.UnprotectedError)
		return nil
	}
	return oscore.ErrOSCORERequired
}

// errPlaintextResponseInBlocks refuses a part of an expected plaintext response.
var errPlaintextResponseInBlocks = fmt.Errorf("%w: plaintext response in several blocks", oscore.ErrOSCORERequired)

// errUnexpectedPlaintextResponse refuses a plaintext response whose token is
// that of no request, or no longer.
var errUnexpectedPlaintextResponse = fmt.Errorf("%w: plaintext response to no request", oscore.ErrOSCORERequired)

// acceptPlaintextResponse decides whether resp, a plaintext response whose
// token has no exchange, may be handled, and marks it with the reason. This is
// the one place that tells which tokens expect a plaintext response. A
// protected request may still wait with the token: it has no exchange from the
// time a response to it was verified until that is delivered, or until the
// request for the next block is protected.
//
// A part of a response to a request that was sent without protection is
// refused, as the UnmatchedResponseHandler would take it for the whole response:
// the connection protects every request, so it cannot ask for the rest.
func (cc *Conn) acceptPlaintextResponse(resp *pool.Message) error {
	var accepted responseprotection.State
	switch {
	case cc.requiresOSCOREResponse(resp.Token()):
		return oscore.ErrOSCORERequired
	case cc.awaitsPlaintextResponse != nil && cc.awaitsPlaintextResponse(resp.Token()):
		if isPartOfResponse(resp) {
			return errPlaintextResponseInBlocks
		}
		accepted = responseprotection.ExpectedPlaintext
	case cc.oscoreProcessor.PlaintextPolicy() != oscore.PlaintextDisabled:
		accepted = responseprotection.UnsolicitedPlaintext
	default:
		return errUnexpectedPlaintextResponse
	}
	cc.setResponseProtection(resp, accepted)
	return nil
}

// isAcknowledgedMessageID reports whether the message received with mid was
// answered with an Empty ACK that is still cached, or known to be evicted.
func (cc *Conn) isAcknowledgedMessageID(mid int32) bool {
	if cc.tracksResponses() {
		return isEmptyAckState(cc.responseStateOf(mid, time.Now()))
	}
	// A custom cache tells only by a lookup.
	cached := cc.AcquireMessage(cc.Context())
	defer cc.ReleaseMessage(cached)
	ok, err := cc.getResponseFromCache(mid, cached)
	return ok && err == nil && cached.Type() == message.Acknowledgement && cached.Code() == codes.Empty
}

// rejectRefusedPlaintextResponse sends a Reset for resp, a plaintext response
// that was refused, if it is Confirmable, as for any other response that matches
// nothing (RFC 7252 section 5.3.2). The peer stops retransmitting it, and ends an
// observation it still notifies, such as one registered without protection
// before a restart (RFC 7641 section 3.6). No Reset is sent when the peer could
// take it for the rejection of a protected exchange: the token is in use, or
// the Message ID is that of a message received before. It returns the error of
// the write.
func (cc *Conn) rejectRefusedPlaintextResponse(resp *pool.Message) error {
	if resp.Type() != message.Confirmable || resp.HasOption(message.OSCORE) || resp.ControlMessage().IsGroup() ||
		cc.isTokenInUse(resp.Token()) || cc.isMessageIDReceived(resp.MessageID()) {
		return nil
	}
	reset := cc.AcquireMessage(cc.Context())
	defer cc.ReleaseMessage(reset)
	reset.SetCode(codes.Empty)
	reset.SetType(message.Reset)
	reset.SetMessageID(resp.MessageID())
	reset.SetControlMessage(cc.responseControlMessage(resp.ControlMessage()))
	return cc.session.WriteMessage(reset)
}

// isTokenInUse reports whether a request, an observation or a transfer of the
// connection has token, also while it has no OSCORE exchange. Without a token
// it is not known, so an empty one counts as in use.
func (cc *Conn) isTokenInUse(token message.Token) bool {
	if len(token) == 0 || cc.requiresOSCOREResponse(token) || cc.observationHandler.TokenInUse(token) {
		return true
	}
	if _, waits := cc.tokenHandlerContainer.Load(string(token)); waits {
		return true
	}
	if cc.blockWise != nil && cc.blockWise.TokenInUse(token) {
		return true
	}
	cc.qRoutesMu.Lock()
	defer cc.qRoutesMu.Unlock()
	return cc.qRoutes[string(token)] != nil
}

// isMessageIDReceived reports whether a message with mid is being handled, or
// was handled and is still known.
func (cc *Conn) isMessageIDReceived(mid int32) bool {
	return cc.isKnownMessage(mid, time.Now()) || cc.isVerifiedMessageIDReceived(mid)
}

// isKnownMessage reports whether the message id, a number that receivedMessageID
// returned, is being handled, or its response is still known.
func (cc *Conn) isKnownMessage(id int32, now time.Time) bool {
	// A custom cache tells only by a lookup.
	if cc.responseStateOf(id, now) != responseUnknown || cc.hasCachedResponse(id) {
		return true
	}
	cc.pendingMessagesMutex.Lock()
	defer cc.pendingMessagesMutex.Unlock()
	pending, ok := cc.pendingMessages[id]
	return ok && now.Before(pending.expires)
}

// isVerifiedMessageIDReceived is isMessageIDReceived for the messages that
// OSCORE verified.
func (cc *Conn) isVerifiedMessageIDReceived(mid int32) bool {
	now := time.Now()
	if cc.isKnownMessage(verifiedMessageID(mid), now) || cc.isKnownMessage(verifiedResponseID(mid), now) {
		return true
	}
	cc.oscoreMu.Lock()
	defer cc.oscoreMu.Unlock()
	return cc.oscoreResponses.isKnown(mid, now) || cc.oscoreRequests.isKnown(mid, now)
}

func (cc *Conn) oscoreExchangeForResponse(key string) (udpOSCOREExchange, bool) {
	cc.oscoreMu.Lock()
	exchange, ok := cc.oscoreExchanges[key]
	if ok && exchange.expired(time.Now()) && !cc.hasPendingOSCOREObservation(key, exchange) {
		delete(cc.oscoreExchanges, key)
		ok = false
	}
	cc.oscoreMu.Unlock()
	return exchange, ok
}

func (cc *Conn) completeOSCOREQBlock2Representation(token message.Token, highestPartialIV uint64) error {
	cc.oscoreMu.Lock()
	exchange, ok := cc.oscoreExchanges[string(token)]
	cc.oscoreMu.Unlock()
	if !ok || !exchange.observe || !exchange.qBlock2 {
		return nil
	}
	return exchange.exchange.CompleteQBlock2Representation(highestPartialIV)
}

func (cc *Conn) unprotectResponseWithExchange(
	outer message.Message, exchange udpOSCOREExchange, reassembled bool, check func(sender *oscore.Context) error,
) (message.Message, bool, error) {
	var plaintext message.Message
	err := errOSCOREExchangeAnswered
	if !exchange.answered {
		plaintext, err = cc.oscoreProcessor.UnprotectResponse(outer, exchange.context, exchange.exchange)
	}
	usedCancelExchange := false
	if err != nil && exchange.pendingCancellation(time.Now()) {
		var errCancel error
		plaintext, errCancel = cc.oscoreProcessor.UnprotectResponse(outer, exchange.cancelContext, exchange.cancelExchange)
		usedCancelExchange = errCancel == nil
		if usedCancelExchange || !errors.Is(err, oscore.ErrReplay) && !errors.Is(err, errOSCOREExchangeAnswered) {
			// Otherwise it may be a copy of a notification (see
			// acknowledgeEvictedOSCOREResponse).
			err = errCancel
		}
	}
	if err != nil {
		return message.Message{}, false, err
	}
	if check != nil {
		if err = check(exchange.verifiedBy(usedCancelExchange)); err != nil {
			return message.Message{}, false, err
		}
	}
	if reassembled && isBlockOfTransfer(plaintext.Options, message.Block2, false) {
		refused := &refusedResponseError{
			err:      fmt.Errorf("%w: block of an Inner Block-wise transfer in Outer Block-wise blocks", blockwise.ErrRequestEntityIncomplete),
			observed: plaintext.Options.HasOption(message.Observe),
			exchange: exchange, cancellation: usedCancelExchange,
		}
		if !usedCancelExchange {
			refused.registration, refused.owner = exchange.registration, exchange.owner
		}
		return message.Message{}, false, refused
	}
	return plaintext, usedCancelExchange, nil
}

func (cc *Conn) updateOSCOREExchangeResponse(
	key string,
	exchange udpOSCOREExchange,
	usedCancelExchange,
	hasObserve bool,
	options message.Options,
) error {
	cc.oscoreMu.Lock()
	defer cc.oscoreMu.Unlock()
	current, err := cc.oscoreExchanges.Match(
		key,
		exchange.exchange,
		func(current udpOSCOREExchange) oscore.Exchange { return current.exchange },
	)
	if err != nil {
		return err
	}
	if usedCancelExchange && current.cancelExchange != exchange.cancelExchange {
		return oscore.ErrInvalidOSCOREMessage
	}
	if !usedCancelExchange && hasObserve && cc.isOSCOREObservationExchangeActive(key, current) {
		current.expires = time.Time{}
	}
	final := !usedCancelExchange && isFinalOSCOREResponse(current, hasObserve, options)
	if final && current.pendingCancellation(time.Now()) {
		// The final response of the exchange: the entry stays for the
		// response to the pending Observe cancellation, which must still be
		// verified, together with its requirement.
		cc.markOSCOREExchangeAnsweredLocked(key, current)
		return nil
	}
	if usedCancelExchange && isPartOfQBlock2Response(options) {
		// The other payloads of the response, which come in any order, are
		// verified with the same exchange, until it expires.
		cc.markOSCOREExchangeAnsweredLocked(key, current)
		return nil
	}
	if usedCancelExchange || final {
		delete(cc.oscoreExchanges, key)
		cc.oscoreRequiredResponses.Remove(key, current.exchange)
		if usedCancelExchange {
			cc.oscoreRequiredResponses.Remove(key, current.cancelExchange)
		}
		return nil
	}
	cc.storeOSCOREExchangeLocked(key, current)
	return nil
}

// isFinalOSCOREResponse reports whether a response verified with the
// exchange of current ends it: it is no notification, and no Q-Block2
// response of which more blocks follow.
func isFinalOSCOREResponse(current udpOSCOREExchange, hasObserve bool, options message.Options) bool {
	return !hasObserve && !current.qBlock2 && !qBlockResponseHasMore(options)
}

// isPartOfQBlock2Response reports whether a response with options is one of
// several payloads of a Q-Block2 response.
func isPartOfQBlock2Response(options message.Options) bool {
	value, err := options.GetUint32(message.QBlock2)
	if err != nil {
		return false
	}
	_, num, more, err := blockwise.DecodeQBlockOption(value)
	return err == nil && (num != 0 || more)
}

// markOSCOREExchangeAnsweredLocked marks current answered, also in the
// records a failed write would restore, so that none brings the exchange
// back once the pending cancellation ends.
func (cc *Conn) markOSCOREExchangeAnsweredLocked(key string, current udpOSCOREExchange) {
	current.answered = true
	cc.oscoreRequiredResponses.Remove(key, current.exchange)
	cc.storeOSCOREExchangeLocked(key, current)
	for record := current.record; record != nil; record = record.previous {
		if record.exchange.exchange == current.exchange {
			record.exchange.answered = true
		}
	}
}

// restorableOSCOREExchangeRecord reports whether a failed write may restore
// the entry of record at now.
func restorableOSCOREExchangeRecord(record *udpOSCOREExchangeRecord, now time.Time) bool {
	switch {
	case record.state == udpOSCOREExchangeFailed:
		return false
	case record.exchange.expired(now):
		return false
	case record.exchange.answered && !record.exchange.pendingCancellation(now):
		return false
	}
	return true
}

// storeOSCOREExchangeLocked stores current as the entry for key, also in its
// record.
func (cc *Conn) storeOSCOREExchangeLocked(key string, current udpOSCOREExchange) {
	cc.oscoreExchanges[key] = current
	if current.record != nil {
		current.record.exchange = current
	}
}

func qBlockResponseHasMore(options message.Options) bool {
	for _, option := range options {
		if option.ID != message.QBlock2 {
			continue
		}
		value, _, err := message.DecodeUint32(option.Value)
		if err != nil {
			return false
		}
		_, _, more, err := blockwise.DecodeQBlockOption(value)
		if err != nil {
			return false
		}
		if more {
			return true
		}
	}
	return false
}

func (cc *Conn) processIncomingOSCORERequest(req *pool.Message, datagram []byte) (bool, error) {
	return cc.processOSCORERequest(req, datagram, verifiedMessageID(req.MessageID()))
}

// processOSCORERequest is processIncomingOSCORERequest for a request whose
// copies are recognized by the number id (see receivedMessageID).
func (cc *Conn) processOSCORERequest(req *pool.Message, datagram []byte, id int32) (bool, error) {
	if cc.oscoreProcessor == nil ||
		!req.HasOption(message.OSCORE) && !codes.IsRequestClassCode(req.Code()) {
		return false, nil
	}
	digest := sha256.Sum256(datagram)
	arrival := cc.oscoreRequestArrivals.Add(1)
	protected := req.HasOption(message.OSCORE)
	processed := false
	var received *udpOSCOREMessage
	if protected {
		var handled bool
		var err error
		received, handled, err = cc.beginOSCORERequest(req, digest, arrival)
		if handled || err != nil {
			return handled, err
		}
		defer func() {
			cc.finishOSCORERequest(received, processed)
		}()
	}

	outer, err := udpPoolMessageToOSCOREMessage(req)
	if err != nil {
		return false, fmt.Errorf("read incoming request: %w", err)
	}
	plaintext, securityContext, exchange, err := cc.oscoreProcessor.ProcessIncomingRequest(outer)
	if err != nil {
		refused := receipt{id: id}
		if isVerifiedByOSCORE(id) {
			refused.arrival = arrival
		}
		var handled bool
		processed, handled, err = cc.refuseOSCORERequest(req, received, refused, err)
		return handled, err
	}
	requestInfo := oscore.RequestInfo{}
	if securityContext != nil {
		if err := cc.setOSCORERequestSender(received, securityContext); err != nil {
			return false, err
		}
		processed = protected
		requestInfo = securityContext.RequestInfo()
		ctx := observationidentity.WithRequestArrival(req.Context(), arrival)
		binding := udpOSCORERequestContext{
			context:  securityContext,
			exchange: exchange,
			code:     plaintext.Code,
			options:  observationidentity.NewRequestOptions(plaintext.Options),
			payload:  observationidentity.NewPayload(plaintext),
			handled:  &observationidentity.Handled{},
			arrival:  arrival,
			conn:     cc,
			token:    oscore.ExchangeTrackerKey(req.Token()),
		}
		ctx = observationidentity.WithReceivedRequest(ctx, binding.request())
		req.SetContext(context.WithValue(ctx, udpOSCORERequestContextKey{}, binding))
	}
	if securityContext == nil {
		req.SetContext(context.WithValue(req.Context(), udpPlaintextRequestContextKey{}, udpOSCORERequestContext{
			code:    plaintext.Code,
			options: observationidentity.NewRequestOptions(plaintext.Options),
			payload: observationidentity.NewPayload(plaintext),
			arrival: arrival,
			conn:    cc,
			token:   oscore.ExchangeTrackerKey(req.Token()),
		}))
	}
	req.SetContext(oscore.ContextWithRequestInfo(req.Context(), requestInfo))
	setMessagePreservingControlMessage(req, plaintext)
	return false, nil
}

// lostReceivedContext reports whether req, a request with ctx, came to a
// connection that accepts only protected requests without the context of a
// received one, as the application built it: nothing tells how to protect its
// response, so it gets none.
func (cc *Conn) lostReceivedContext(ctx context.Context, req *pool.Message) bool {
	if cc.oscoreProcessor == nil || cc.oscoreProcessor.PlaintextPolicy() != oscore.PlaintextDisabled ||
		req.HasOption(message.OSCORE) || hasOSCOREContext(ctx) {
		return false
	}
	// A received request that is neither protected nor plaintext yet is one in
	// outer blocks, which is verified after the block-wise transfer.
	return req.ReceivedContext() == nil
}

// beginOSCORERequest answers or drops req if it is a copy of a known request, and
// reports whether it did. Otherwise it returns the record of req, which is to be
// verified then, for finishOSCORERequest. A known request with the same message
// ID does not refuse req: only OSCORE tells which sender it comes from.
func (cc *Conn) beginOSCORERequest(req *pool.Message, digest [sha256.Size]byte, arrival uint64) (*udpOSCOREMessage, bool, error) {
	cc.oscoreMu.Lock()
	known := cc.oscoreRequests.copyOf(req.MessageID(), digest, time.Now())
	if known == nil {
		received := &udpOSCOREMessage{mid: req.MessageID(), digest: digest, arrival: arrival, inFlight: true}
		cc.oscoreRequests.add(received)
		cc.oscoreMu.Unlock()
		return received, false, nil
	}
	cached := *known
	cc.oscoreMu.Unlock()
	if cached.rejected {
		return nil, true, cc.repeatReset(req)
	}
	if !cached.replied {
		// It is still being verified or handled, or gets no reply.
		return nil, true, nil
	}
	return nil, true, cc.retransmitOSCOREResponse(req, cached)
}

// setOSCORERequestSender records that OSCORE verified received with the context
// sender. It returns an error when sender already used the message ID for another
// request (RFC 7252 section 4.4).
func (cc *Conn) setOSCORERequestSender(received *udpOSCOREMessage, sender *oscore.Context) error {
	if received == nil {
		return nil
	}
	cc.oscoreMu.Lock()
	defer cc.oscoreMu.Unlock()
	if cc.oscoreRequests.ofSender(received.mid, sender, time.Now()) != nil {
		return errOSCOREMessageIDReused
	}
	received.sender = sender
	return nil
}

var errOSCOREMessageIDReused = fmt.Errorf("%w: Message ID reused for different protected request", oscore.ErrInvalidOSCOREMessage)

// finishOSCORERequest ends the verification of received. Its copies are
// recognized from now on if it was processed.
func (cc *Conn) finishOSCORERequest(received *udpOSCOREMessage, processed bool) {
	cc.oscoreMu.Lock()
	defer cc.oscoreMu.Unlock()
	if processed {
		cc.oscoreRequests.keep(received, time.Now())
		return
	}
	cc.oscoreRequests.remove(received)
}

// refuseOSCORERequest answers req, which OSCORE refused with err, if it needs an
// answer. received is its record, or nil if it is not protected. It reports
// whether copies of req are to be recognized, and whether req was handled.
func (cc *Conn) refuseOSCORERequest(req *pool.Message, received *udpOSCOREMessage, refused receipt, err error) (processed, handled bool, _ error) {
	if received != nil && errors.Is(err, oscore.ErrReplay) {
		if known, handled, ackErr := cc.ignoreKnownOSCORERequest(req, received); known {
			if handled {
				return false, true, ackErr
			}
			return false, false, err
		}
	}
	responded, responseErr := cc.respondToOSCOREProcessingError(req, refused, err)
	if !responded {
		return false, false, err
	}
	_, isEchoChallenge := oscore.ReplayRecoveryEcho(err)
	// A copy of a challenged Non-confirmable request is ignored: it is not a
	// retransmission.
	processed = responseErr == nil && isEchoChallenge
	cc.errors(fmt.Errorf("cannot process incoming OSCORE request: %w", err))
	return processed, true, responseErr
}

// ignoreKnownOSCORERequest reports whether the message ID of req, which OSCORE
// refused as a replay, is that of another known request. No error response is
// sent then. A copy of a request that is no longer recorded, as too many followed
// it, was handled already: the peer must not take it for refused. It gets an
// Empty ACK again if that was its reply, and counts as handled.
func (cc *Conn) ignoreKnownOSCORERequest(req *pool.Message, received *udpOSCOREMessage) (known, handled bool, _ error) {
	now := time.Now()
	cc.oscoreMu.Lock()
	state := cc.oscoreRequests.evictedState(received.mid, now)
	other := cc.oscoreRequests.find(received.mid, now, func(message *udpOSCOREMessage) bool { return message != received })
	cc.oscoreMu.Unlock()
	if state == responseUnknown {
		return other != nil, false, nil
	}
	if state == responseEvictedEmptyAck && req.Type() == message.Confirmable {
		return true, true, cc.retransmitCachedOSCOREAcknowledgment(req, true)
	}
	return true, true, nil
}

// respondToOSCOREProcessingError answers req, whose response is cached for
// received, if processingErr is to be reported to the peer.
func (cc *Conn) respondToOSCOREProcessingError(req *pool.Message, received receipt, processingErr error) (bool, error) {
	_, requiresEchoRecovery := oscore.ReplayRecoveryEcho(processingErr)
	if !shouldRespondToOSCOREProcessingError(req, processingErr, cc.oscoreErrorResponses, requiresEchoRecovery) {
		return false, nil
	}
	responseType, responseMID := cc.oscoreProcessingErrorResponseType(req)
	resp := cc.AcquireMessage(req.Context())
	defer cc.ReleaseMessage(resp)
	handled, err := cc.setProtectedReplayRecoveryResponse(req, processingErr, resp, responseType, responseMID)
	if err != nil {
		return true, err
	}
	if handled {
		return true, cc.sendOSCOREProcessingErrorResponse(req, received, resp, true)
	}
	resp.SetCode(oscore.ProcessingErrorCode(processingErr))
	resp.SetType(responseType)
	resp.SetMessageID(responseMID)
	resp.SetToken(req.Token())
	if err := setReplayRecoveryEcho(processingErr, resp); err != nil {
		return true, err
	}
	if err := cc.sendOSCOREProcessingErrorResponse(req, received, resp, false); err != nil {
		return true, err
	}
	return true, nil
}

func shouldRespondToOSCOREProcessingError(
	req *pool.Message,
	processingErr error,
	sendProcessingErrors,
	requiresEchoRecovery bool,
) bool {
	if oscore.IsInternalProcessingError(processingErr) ||
		!req.HasOption(message.OSCORE) ||
		!sendProcessingErrors && !requiresEchoRecovery {
		return false
	}
	return req.Type() == message.Confirmable ||
		requiresEchoRecovery && req.Type() == message.NonConfirmable
}

func (cc *Conn) oscoreProcessingErrorResponseType(req *pool.Message) (message.Type, int32) {
	if req.Type() == message.NonConfirmable {
		return message.NonConfirmable, cc.GetMessageID()
	}
	return message.Acknowledgement, req.MessageID()
}

func (cc *Conn) setProtectedReplayRecoveryResponse(
	req *pool.Message,
	processingErr error,
	resp *pool.Message,
	responseType message.Type,
	responseMID int32,
) (bool, error) {
	peer := ""
	if addr := cc.RemoteAddr(); addr != nil {
		peer = addr.String()
	}
	protected, handled, err := oscore.ProtectReplayRecoveryResponseForPeer(processingErr, message.Message{
		Type: responseType, MessageID: responseMID, Token: req.Token(),
	}, peer)
	if err != nil {
		return handled, fmt.Errorf("protect replay recovery response: %w", err)
	}
	if handled {
		resp.SetMessage(protected)
	}
	return handled, nil
}

func setReplayRecoveryEcho(processingErr error, resp *pool.Message) error {
	echo, ok := oscore.ReplayRecoveryEcho(processingErr)
	if !ok {
		return nil
	}
	if err := resp.SetEcho(echo); err != nil {
		return fmt.Errorf("set replay recovery Echo: %w", err)
	}
	return nil
}

func (cc *Conn) sendOSCOREProcessingErrorResponse(req *pool.Message, received receipt, resp *pool.Message, protected bool) error {
	resp.SetControlMessage(cc.responseControlMessage(req.ControlMessage()))
	if protected {
		return cc.sendReplayRecoveryResponse(req, received, resp)
	}
	if err := cc.session.WriteMessage(resp); err != nil {
		return fmt.Errorf("send OSCORE processing-error response: %w", err)
	}
	return nil
}

// sendReplayRecoveryResponse sends resp, the protected Echo challenge for req.
// The replay window refuses req from now on, so one failure must not leave its
// sender without the challenge: it is sent also when it cannot be cached, and
// when only the write fails, no error is returned, as with a lost datagram: a
// retransmission of req gets the challenge again (see retransmitOSCOREResponse).
func (cc *Conn) sendReplayRecoveryResponse(req *pool.Message, received receipt, resp *pool.Message) error {
	var cacheErr error
	cached := false
	if req.Type() == message.Confirmable {
		if err := cc.addOrderedResponseToCache(received.id, received.arrival, resp); err != nil {
			cacheErr = fmt.Errorf("cache protected replay recovery response: %w", err)
		}
		cached = cacheErr == nil
	}
	if err := cc.session.WriteMessage(resp); err != nil {
		err = fmt.Errorf("send protected replay recovery response: %w", err)
		if !cached {
			return errors.Join(cacheErr, err)
		}
		cc.errors(err)
	}
	return cacheErr
}

// retransmitOSCOREResponse answers a copy of the protected request cached with its
// cached response. If the cache has evicted it, or holds the one to a request of
// another sender with the same message ID, a confirmable request that was
// answered with an Empty ACK is acknowledged again with an Empty ACK built anew
// (RFC 7252 §4.5), and any other one is ignored; the handler is not invoked
// again. The response to another request with its message ID, which OSCORE does
// not protect, is never sent for it (see verifiedMessageID). A request that was
// answered with an Echo challenge gets that again also without the cache.
func (cc *Conn) retransmitOSCOREResponse(req *pool.Message, cached udpOSCOREMessage) error {
	resp := cc.AcquireMessage(req.Context())
	defer cc.ReleaseMessage(resp)
	ok := false
	if cached.cached {
		var err error
		ok, err = cc.getResponseFromCache(verifiedMessageID(req.MessageID()), resp)
		if err != nil {
			return fmt.Errorf("load cached OSCORE response: %w", err)
		}
	}
	if ok {
		reply, err := cc.replyDigest(resp)
		if err != nil {
			return err
		}
		ok = reply == cached.reply
	}
	if !ok || !cc.isOSCOREReplyCached(cached) {
		if cached.sender == nil {
			// Only a challenged request is recorded without a verified sender.
			return cc.repeatReplayRecoveryChallenge(req, cached)
		}
		if !cached.acknowledged || req.Type() != message.Confirmable {
			return nil
		}
		return cc.retransmitCachedOSCOREAcknowledgment(req, true)
	}
	if req.Type() == message.Confirmable {
		resp.SetType(message.Acknowledgement)
		resp.SetMessageID(req.MessageID())
	} else {
		// It keeps its own message ID, as in repeatCachedResponse.
		resp.SetType(message.NonConfirmable)
	}
	resp.SetControlMessage(cc.responseControlMessage(req.ControlMessage()))
	return cc.session.WriteMessage(resp)
}

// repeatReplayRecoveryChallenge answers a copy of the challenged request cached
// whose challenge is not in the response cache. The security context keeps the
// challenge until the recovery. Afterwards it refuses the copy, which is ignored.
func (cc *Conn) repeatReplayRecoveryChallenge(req *pool.Message, cached udpOSCOREMessage) error {
	outer, err := udpPoolMessageToOSCOREMessage(req)
	if err != nil {
		return fmt.Errorf("read incoming request: %w", err)
	}
	_, _, _, err = cc.oscoreProcessor.ProcessIncomingRequest(outer) //nolint:dogsled // only the error is needed
	if _, isEchoChallenge := oscore.ReplayRecoveryEcho(err); !isEchoChallenge {
		return nil
	}
	_, err = cc.respondToOSCOREProcessingError(req, receipt{id: verifiedMessageID(req.MessageID()), arrival: cached.arrival}, err)
	return err
}

// isOSCOREReplyCached reports whether the cache still holds the reply to
// request. It may have been replaced while it was loaded.
func (cc *Conn) isOSCOREReplyCached(request udpOSCOREMessage) bool {
	cc.oscoreMu.Lock()
	defer cc.oscoreMu.Unlock()
	known := cc.oscoreRequests.ofArrival(request.mid, request.arrival)
	return known != nil && known.cached
}

func (cc *Conn) protectResponseForRequest(req, resp *pool.Message) error {
	observeValue, observeErr := req.Observe()
	return cc.protectResponseForRequestData(req.Context(), req.Token(), observeValue, observeErr == nil, resp)
}

func (cc *Conn) protectResponseForRequestData(
	reqContext context.Context,
	reqToken message.Token,
	reqObserve uint32,
	hasObserve bool,
	resp *pool.Message,
) error {
	if cc.oscoreProcessor == nil || reqContext == nil {
		return nil
	}
	if resp.HasOption(message.OSCORE) {
		return nil
	}
	binding, ok := reqContext.Value(udpOSCORERequestContextKey{}).(udpOSCORERequestContext)
	if !ok || !codes.IsResponseClassCode(resp.Code()) {
		return nil
	}
	first, hasFirst := cc.firstPayloadAnswered(resp, binding)
	registration := binding
	if hasFirst {
		registration = first
		if first.isOf(cc, resp.Token()) {
			binding = first
		}
	}
	removeObserveOfContinuedQBlock(resp, binding.exchange)
	cc.limitObservations(resp, registration, !observationidentity.IsRepeatedAnswer(resp.Context()))
	answer := binding.handled.AnswerOr(resp.Code())
	deregistered := acceptsDeregistration(answer, reqObserve, hasObserve)
	refused := refusesDeregistration(answer, reqObserve, hasObserve)
	if err := protectPoolResponse(binding, resp); err != nil {
		return err
	}
	if observationidentity.IsRepeatedAnswer(resp.Context()) {
		return nil
	}
	if hasFirst {
		binding, reqToken = first, message.Token(first.token)
	}
	if !refused {
		if err := cc.updateOSCOREObservationForResponseData(reqToken, reqObserve, hasObserve, resp, binding); err != nil {
			return err
		}
	}
	if deregistered {
		cc.forgetRegistrationOf(binding)
	}
	if hasFirst {
		cc.endPendingOSCOREResponse(reqToken, binding.exchange, true)
	}
	return nil
}

// protectPoolResponse replaces resp with the response protected for the request
// of binding.
func protectPoolResponse(binding udpOSCORERequestContext, resp *pool.Message) error {
	response, err := udpPoolMessageToOSCOREMessage(resp)
	if err != nil {
		return fmt.Errorf("read response for OSCORE: %w", err)
	}
	protected, err := protectOSCOREResponse(binding, response)
	if err != nil {
		return fmt.Errorf("protect OSCORE response: %w", err)
	}
	setMessagePreservingControlMessage(resp, protected)
	return nil
}

// acceptsDeregistration reports whether answer, the code of a response before its
// protection, accepts the request with the Observe value observe, if hasObserve,
// as a deregistration.
func acceptsDeregistration(answer codes.Code, observe uint32, hasObserve bool) bool {
	return hasObserve && observe == 1 && answer < codes.BadRequest
}

// refusesDeregistration reports whether answer, as in acceptsDeregistration,
// tells that the request was a deregistration that was not processed: the
// observation of its token goes on.
func refusesDeregistration(answer codes.Code, observe uint32, hasObserve bool) bool {
	return hasObserve && observe == 1 && deregistration.IsRefusal(answer)
}

// firstPayloadAnswered returns the first payload of the Q-Block1 body that the
// request of binding completed, when resp is the response to a registration or
// deregistration sent in several payloads, each with its own token: the
// observation has the token and exchange of the first one.
func (cc *Conn) firstPayloadAnswered(resp *pool.Message, binding udpOSCORERequestContext) (udpOSCORERequestContext, bool) {
	firstContext := observationidentity.FirstPayload(resp.Context())
	if firstContext == nil {
		return udpOSCORERequestContext{}, false
	}
	// A handler may set a response with the context of another request.
	completed, ok := resp.Context().Value(udpOSCORERequestContextKey{}).(udpOSCORERequestContext)
	if !ok || completed.exchange != binding.exchange {
		return udpOSCORERequestContext{}, false
	}
	first, ok := firstContext.Value(udpOSCORERequestContextKey{}).(udpOSCORERequestContext)
	return first, ok && first.token != completed.token
}

// rememberingHandledRequests returns handler, that of the configuration, wrapped
// so that a request is known to be handled once the application gets it (see
// rememberHandledRequest), and how the application answered it. Block-wise
// passes only whole requests to it, and may answer one without it.
func (cc *Conn) rememberingHandledRequests(handler HandlerFunc) HandlerFunc {
	if handler == nil || cc.oscoreProcessor == nil {
		return handler
	}
	return func(w *responsewriter.ResponseWriter[*Conn], r *pool.Message) {
		cc.rememberHandledRequest(r)
		// The handler may take over r.
		var handled *observationidentity.Handled
		if ctx := r.Context(); ctx != nil {
			if binding, ok := ctx.Value(udpOSCORERequestContextKey{}).(udpOSCORERequestContext); ok {
				handled = binding.handled
			}
		}
		handler(w, r)
		handled.SetAnswer(deregistration.AnswerCode(w))
	}
}

// registrationOf returns the protected request that names the observation which
// r, a request that the application gets, registers.
func (cc *Conn) registrationOf(r *pool.Message) (udpOSCORERequestContext, bool) {
	if r.Context() == nil {
		return udpOSCORERequestContext{}, false
	}
	binding, ok := r.Context().Value(udpOSCORERequestContextKey{}).(udpOSCORERequestContext)
	if !ok {
		return binding, false
	}
	if first, hasFirst := cc.firstPayloadAnswered(r, binding); hasFirst {
		return first, true
	}
	return binding, true
}

// rememberHandledRequest records that the application gets r, and the payload of
// a FETCH, in the bindings of the messages that carried r: a payload sent in
// blocks is only known now.
func (cc *Conn) rememberHandledRequest(r *pool.Message) {
	if r.Context() == nil {
		return
	}
	for _, ctx := range []context.Context{r.Context(), observationidentity.FirstPayload(r.Context())} {
		if ctx == nil {
			continue
		}
		if binding, ok := ctx.Value(udpOSCORERequestContextKey{}).(udpOSCORERequestContext); ok {
			cc.rememberHandledRegistration(binding, r)
		}
	}
}

// rememberHandledRegistration records that the application gets the request of
// binding: if that is a registration that a later request with its token followed,
// the application may notify its observer from now on, also if arrivesWith did not
// know its payload or the observation of the later one is over already.
func (cc *Conn) rememberHandledRegistration(binding udpOSCORERequestContext, r *pool.Message) {
	binding.handled.Set(binding.arrival)
	if r.Code() == codes.FETCH {
		binding.payload.Set(r)
	}
	if observe, err := binding.options.Observe(); err != nil || observe != 0 {
		return
	}
	cc.oscoreMu.Lock()
	defer cc.oscoreMu.Unlock()
	_, record := cc.protectedTokensLocked().Get(binding.token, time.Now())
	observation, observed := cc.oscoreObservations[binding.token]
	followed := record.follows(binding) || observed && binding.arrival < observation.arrival
	if !followed {
		return
	}
	others := record.others.Union(observation.others).With(binding.request())
	cc.protectedTokensLocked().Update(binding.token, func(record *udpPendingOSCOREResponse) { record.others = others })
	cc.shareObservationLocked(binding.token, others)
}

// requestOf returns the protected request in the context of resp. When a
// Q-Block1 body was sent in several payloads and resp has the token of the
// first one, it is that payload rather than the one that completed the body.
func (cc *Conn) requestOf(resp *pool.Message) (udpOSCORERequestContext, bool) {
	ctx := resp.Context()
	if ctx == nil {
		return udpOSCORERequestContext{}, false
	}
	binding, ok := ctx.Value(udpOSCORERequestContextKey{}).(udpOSCORERequestContext)
	if !ok {
		return binding, false
	}
	if first, hasFirst := cc.firstPayloadAnswered(resp, binding); hasFirst && first.isOf(cc, resp.Token()) {
		return first, true
	}
	return binding, true
}

// protectBadOptionResponse protects resp, a 4.02 Bad Option reply, when req
// was an OSCORE-protected request that was unprotected successfully: its
// response must be protected (RFC 8613 section 8.3). Only OSCORE processing
// errors may be sent unprotected (sections 7.4 and 8.2). The reply carries no
// diagnostic payload, as the options it would list were encrypted; this also
// keeps the reply about the size of the request.
//
// The request never reached the handler, so the reply deliberately leaves the
// observation state of its token as it is: an Observe registration that is
// rejected does not remove the binding of an earlier registration with the
// same token. Removing it without the application knowing would let its next
// notifications go out in plaintext. The client will likely take the 4.02 on
// the token as the end of the observation (RFC 7641), and drop
// the notifications that follow.
//
// It reports whether req was protected. On an error, resp is left unchanged
// and must not be sent.
func (cc *Conn) protectBadOptionResponse(req, resp *pool.Message) (bool, error) {
	if cc.oscoreProcessor == nil || req.Context() == nil {
		return false, nil
	}
	binding, ok := req.Context().Value(udpOSCORERequestContextKey{}).(udpOSCORERequestContext)
	if !ok {
		return false, nil
	}
	response, err := udpPoolMessageToOSCOREMessage(resp)
	if err != nil {
		return true, fmt.Errorf("read response for OSCORE: %w", err)
	}
	protected, err := protectOSCOREResponse(binding, response)
	if err != nil {
		return true, fmt.Errorf("protect OSCORE response: %w", err)
	}
	setMessagePreservingControlMessage(resp, protected)
	return true, nil
}

func (cc *Conn) oscoreResponseExceedsOuterBlockwiseLimit(reqContext context.Context, resp *pool.Message) (bool, error) {
	limit := int64(cc.oscoreOuterBlockwiseMaxReassembledPayloadSize)
	if limit <= 0 {
		return false, nil
	}
	if reqContext == nil {
		return false, nil
	}
	binding, ok := reqContext.Value(udpOSCORERequestContextKey{}).(udpOSCORERequestContext)
	if !ok {
		return false, nil
	}
	// The body is not read, as one over the limit may be of any size.
	size, err := resp.BodySize()
	if err != nil {
		return false, fmt.Errorf("measure response body: %w", err)
	}
	split, err := oscore.SplitOptions(resp.Options())
	if err != nil {
		return false, fmt.Errorf("split response options: %w", err)
	}
	for i := range split.Inner {
		if split.Inner[i].ID == message.Observe {
			split.Inner[i].Value = nil
		}
	}
	header, err := oscore.EncodeInner(resp.Code(), split.Inner, nil)
	if err != nil {
		return false, fmt.Errorf("encode response inner message: %w", err)
	}
	overhead := len(header) + binding.context.TagSize()
	if size > 0 {
		overhead++ // payload marker
	}
	return size > limit-int64(overhead), nil
}

func protectOSCOREResponse(binding udpOSCORERequestContext, response message.Message) (message.Message, error) {
	if binding.exchange.IsObserve() || response.Options.HasOption(message.Observe) ||
		response.Options.HasOption(message.QBlock1) || response.Options.HasOption(message.QBlock2) {
		return binding.context.ProtectResponseWithPartialIV(response, binding.exchange)
	}
	return binding.context.ProtectResponse(response, binding.exchange)
}

func (cc *Conn) updateOSCOREObservationForResponse(
	req, resp *pool.Message,
	binding udpOSCORERequestContext,
) error {
	observeValue, observeErr := req.Observe()
	return cc.updateOSCOREObservationForResponseData(req.Token(), observeValue, observeErr == nil, resp, binding)
}

func (cc *Conn) updateOSCOREObservationForResponseData(
	reqToken message.Token,
	reqObserve uint32,
	hasObserve bool,
	resp *pool.Message,
	binding udpOSCORERequestContext,
) error {
	cc.oscoreMu.Lock()
	defer cc.oscoreMu.Unlock()
	key := oscore.ExchangeTrackerKey(reqToken)
	if !cc.handlerResponseOwnsTokenLocked(key, binding) {
		return nil
	}
	cc.updateOSCOREObservationForResponseDataLocked(key, reqObserve, hasObserve, resp, binding)
	return nil
}

// handlerResponseOwnsTokenLocked reports whether the response of a handler,
// or a late separate response, protected for binding, the request with key,
// may still change the record and observation of key. The request may have
// been answered by a separate response already, and the peer may then have
// reused the token for a later request: the record of that request, which
// waits for its answer or was answered, and an observation that it registered,
// stay. While the request itself waits, it owns the token. Otherwise the
// arrival of the request that set the record or registered the observation
// tells whether that request came later: an observation of an earlier request,
// such as one that a registration refreshes or a deregistration ends, is
// replaced or ended.
// oscoreMu must be held.
func (cc *Conn) handlerResponseOwnsTokenLocked(key string, binding udpOSCORERequestContext) bool {
	state, record := cc.protectedTokensLocked().Get(key, time.Now())
	switch state {
	case protectedtokens.Pending:
		return record.binding.exchange == binding.exchange
	case protectedtokens.PlaintextPending:
		// A plaintext request waits. Once it was answered, it leaves no
		// record, so the late answer may still register its observation,
		// and later plaintext requests with the token are then not
		// handled. Nothing protected is sent in plaintext.
		return false
	}
	if max(record.binding.arrival, record.plaintextArrival) > binding.arrival {
		// A later request was answered or ended the observation, or a later
		// plaintext one came since.
		return false
	}
	observation, observed := cc.oscoreObservations[key]
	return !observed || observation.exchange == binding.exchange || observation.arrival < binding.arrival
}

// removeObservationOfLocked removes the observation of the token key if it is for
// the same resource and OSCORE identity as binding, whose response ends it.
// oscoreMu must be held.
func (cc *Conn) removeObservationOfLocked(key string, binding udpOSCORERequestContext) {
	if current, exists := cc.oscoreObservations[key]; exists && current.request().Same(binding.request()) {
		cc.removeObservationLocked(key, current, binding)
	}
}

// isLatePayloadOf reports whether binding is a payload that the client sent again
// in Q-Block1 after current registered, of a request that the application got
// before: its answer tells nothing of current.
func isLatePayloadOf(binding, current udpOSCORERequestContext) bool {
	return binding.handled.Done() &&
		current.arrival > binding.handled.Until(binding.arrival) && current.arrival < binding.arrival
}

// updateOSCOREObservationForResponseDataLocked is
// updateOSCOREObservationForResponseData with oscoreMu held.
func (cc *Conn) updateOSCOREObservationForResponseDataLocked(
	key string,
	reqObserve uint32,
	hasObserve bool,
	resp *pool.Message,
	binding udpOSCORERequestContext,
) {
	current, exists := cc.oscoreObservations[key]
	if exists && isLatePayloadOf(binding, current) {
		return
	}
	switch {
	case hasObserve && reqObserve == 1:
		cc.removeObservationOfLocked(key, binding)
	case hasObserve && reqObserve == 0 &&
		resp.Code() >= codes.Created && resp.Code() < codes.BadRequest && resp.HasOption(message.Observe):
		cc.registerObservationLocked(key, binding)
		cc.protectedTokensLocked().Remove(key)
	case binding.exchange.IsObserve() && !resp.HasOption(message.Observe):
		// A request of another OSCORE identity, or for another resource, does
		// not end it.
		cc.removeObservationOfLocked(key, binding)
	}
}

// observationGoesOnLocked reports whether the token of key is observed, once its
// deregistration was refused. That request is then answered without ending the
// observation, and leaves no record. oscoreMu must be held.
func (cc *Conn) observationGoesOnLocked(key string) bool {
	_, observed := cc.oscoreObservations[key]
	if observed {
		cc.protectedTokensLocked().Remove(key)
	}
	return observed
}

// withObservationRequestInfo decides which OSCORE identity resp, a response that
// starts to be written, is for (see observationidentity.Recipient), and gives an
// Observe notification the OSCORE request metadata of its registration: also a
// final one, as blockwise forgets the registration of that identity. It returns
// a function that restores the context of resp.
//
// The context may be that of another protected request, e.g. when the handler
// of that request made the application write resp. The payloads of a Q-Block
// notification are protected for the request in their context (see
// protectContextQBlockResponse), so another request is removed from it: they
// are then protected for the observation of their token. A final notification
// gets the request that registered the observation, as its first payload ends
// the observation; Q-Block refuses it if the observer has registered again by
// then. A response to a request that is not known to be protected loses the
// metadata of the other request too, which may have come over another
// transport: it is not protected for it, so blockwise must not store it for the
// peer that sent it.
//
// The context of an earlier request with the token whose answer resp is, and
// not a notification of the observation, stays as it is, so that resp is
// refused (see refuseAnswerToAnotherRequest).
func (cc *Conn) withObservationRequestInfo(resp *pool.Message) func() {
	original := resp.Context()
	if original == nil || !codes.IsResponseClassCode(resp.Code()) {
		return keepContext
	}
	restore := func() { resp.SetContext(original) }
	target, err := cc.decideRecipient(resp)
	if err != nil {
		return restore
	}
	ctx := target.contextOf(resp)
	resp.SetContext(ctx)
	// observed tells that resp is a notification.
	observation, observed := target.observation, target.observed && !target.waits
	carries, own := cc.carriesRequest(resp, observation, observed)
	info, _ := oscore.RequestInfoFromContext(ctx)
	switch {
	case observed && !resp.HasOption(message.Observe):
		observation.final = true
		final := observationidentity.WithRequestArrival(ctx, observation.arrival)
		resp.SetContext(context.WithValue(final, udpOSCORERequestContextKey{}, observation))
	case own || !carries && !info.Protected:
		// It has no other request.
	case observed && cc.hasContextOfProtectedRequest(resp):
		// The request that registered the observation last takes the place of
		// an earlier one of the observer: without either, resp would no longer
		// be known to be for this observer.
		resp.SetContext(context.WithValue(ctx, udpOSCORERequestContextKey{}, observation))
	default:
		without := context.WithValue(ctx, udpOSCORERequestContextKey{}, nil)
		if !target.known() {
			without = oscore.ContextWithRequestInfo(without, oscore.RequestInfo{})
		}
		resp.SetContext(without)
	}
	return restore
}

// decideRecipient returns what the token of resp belongs to, and sets the
// recipient of resp in its context, or returns the error with which it is
// refused.
func (cc *Conn) decideRecipient(resp *pool.Message) (udpResponseTarget, error) {
	if cc.oscoreProcessor == nil {
		return udpResponseTarget{}, nil
	}
	target, err := cc.startedTargetOf(resp)
	if !resp.HasOption(message.OSCORE) {
		resp.SetContext(observationidentity.WithRecipient(resp.Context(), cc, resp.Token(),
			observationidentity.Recipient{Context: target.binding().context, Request: target.binding().request(), Err: err}))
	}
	return target, err
}

// carriesRequest reports whether the context of resp has a protected request,
// and whether that is the request that registered observation, if observed, or
// else one that came on cc with the token of resp.
func (cc *Conn) carriesRequest(resp *pool.Message, observation udpOSCORERequestContext, observed bool) (carries, own bool) {
	carried, carries := cc.requestOf(resp)
	if !carries {
		return false, false
	}
	if observed {
		return true, carried.exchange == observation.exchange
	}
	return true, carried.isOf(cc, resp.Token())
}

func keepContext() {
	// The context was not changed.
}

// withoutOtherRequest removes from the context of resp a protected request
// that resp does not answer, so that resp, which has a Q-Block option set by
// the application, is not protected for it (see protectContextQBlockResponse).
// It returns a function that restores the context of resp.
func (cc *Conn) withoutOtherRequest(resp *pool.Message) func() {
	ctx := resp.Context()
	if ctx == nil {
		return keepContext
	}
	carried, ok := cc.requestOf(resp)
	if !ok || !codes.IsResponseClassCode(resp.Code()) || carried.isOf(cc, resp.Token()) {
		return keepContext
	}
	resp.SetContext(context.WithValue(ctx, udpOSCORERequestContextKey{}, nil))
	return func() { resp.SetContext(ctx) }
}

// hasContextOfProtectedRequest reports whether resp has the context of a
// protected request that came on cc with the token of resp.
func (cc *Conn) hasContextOfProtectedRequest(resp *pool.Message) bool {
	carried, ok := cc.requestOf(resp)
	return ok && carried.isOf(cc, resp.Token())
}

// udpResponseTarget is what the token of a response belongs to at one moment.
type udpResponseTarget struct {
	state       protectedtokens.State
	pending     udpPendingOSCOREResponse
	observation udpOSCORERequestContext
	observed    bool
	// waits tells that the response answers pending, rather than being a
	// notification of observation.
	waits bool
}

// binding returns the request that the response is protected for, or the zero
// value.
func (t udpResponseTarget) binding() udpOSCORERequestContext {
	if t.waits {
		return t.pending.binding
	}
	return t.observation
}

// known reports whether the token is that of a protected request or observation.
func (t udpResponseTarget) known() bool {
	return t.waits || t.observed
}

// contextOf returns the context of resp, the response to t, with what
// block-wise needs to know of t.
func (t udpResponseTarget) contextOf(resp *pool.Message) context.Context {
	ctx := resp.Context()
	if t.known() {
		ctx = oscore.ContextWithRequestInfo(ctx, t.binding().context.RequestInfo())
		ctx = observationidentity.WithAnsweredRequest(ctx, t.binding().request())
	}
	switch {
	case t.answersOther():
		return responseadmission.WithAnswerToOther(ctx)
	case t.waits:
		return responseadmission.WithAnswer(ctx)
	}
	return ctx
}

// answersOther reports whether the response answers a request that asks for
// something else than the observation with its token. Block-wise may still have
// an observation that is over for the connection: only a request with Observe
// may be for that one.
func (t udpResponseTarget) answersOther() bool {
	if !t.observed {
		return t.waits && !t.pending.hasObserve
	}
	return t.waits && !t.pending.binding.request().Same(t.observation.request())
}

// targetOf returns what the token of resp belongs to now, or the error with
// which resp is refused for it (see answersPending).
func (cc *Conn) targetOf(resp *pool.Message) (udpResponseTarget, error) {
	var target udpResponseTarget
	key := oscore.ExchangeTrackerKey(resp.Token())
	cc.oscoreMu.Lock()
	target.observation, target.observed = cc.oscoreObservations[key]
	target.state, target.pending = cc.protectedTokensLocked().Get(key, time.Now())
	cc.oscoreMu.Unlock()
	var err error
	target.waits, err = cc.answersPending(resp, target.state, target.pending, target.observation, target.observed)
	return target, err
}

// startedTargetOf is targetOf for resp before it is protected. It also refuses
// resp when its token belongs to an exchange that has ended.
func (cc *Conn) startedTargetOf(resp *pool.Message) (udpResponseTarget, error) {
	target, err := cc.targetOf(resp)
	if err != nil || target.observed || resp.HasOption(message.OSCORE) {
		return target, err
	}
	switch {
	case cc.exchangeEnded(resp, target.state, target.pending):
		err = errOSCOREExchangeEnded(resp)
	case target.state == protectedtokens.Pending && !target.waits:
		// Q-Block must not take a notification of no observation for the
		// answer to the request that waits, whose context it may have.
		err = errOSCOREObservationEnded(resp)
	case target.state != protectedtokens.Pending && responseadmission.RequiresProtection(resp.Context()):
		err = errNoProtectedExchange(resp)
	}
	return target, err
}

// checkRecipient returns the error with which resp, for recipient, is refused as
// its token belongs to target by now, or nil.
func checkRecipient(resp *pool.Message, recipient observationidentity.Recipient, target udpResponseTarget) error {
	if err := recipient.CheckRequest(target.binding().request()); err != nil {
		return fmt.Errorf("cannot send a response with token %v: %w", resp.Token(), err)
	}
	return nil
}

// checkAnsweredRequest returns the error with which protectObservationResponse
// refuses resp for what its token belongs to now: a later request, an
// exchange that has ended, or one of another OSCORE identity than when the
// write of resp started. Block-wise then leaves the transfers and the
// registration of the token as they are.
func (cc *Conn) checkAnsweredRequest(resp *pool.Message) error {
	if cc.oscoreProcessor == nil || !codes.IsResponseClassCode(resp.Code()) || resp.HasOption(message.OSCORE) {
		return nil
	}
	target, err := cc.startedTargetOf(resp)
	if recipient, decided := observationidentity.RecipientOf(resp, cc); err == nil && decided {
		err = checkRecipient(resp, recipient, target)
	}
	if err != nil {
		return &client.RequestNotSentError{Err: err}
	}
	return nil
}

// exchangeEnded reports whether resp is refused as record, that of its token
// in state, tells that the protected exchange of the token has ended. It is
// not when resp has the context of a plaintext request that came with the
// token once the protected request was answered. After an observation, and for a
// notification, it is refused also then: it may be a late one, written with
// the context of the request that made the application notify the observer.
func (cc *Conn) exchangeEnded(resp *pool.Message, state protectedtokens.State, record udpPendingOSCOREResponse) bool {
	if !state.Refused() {
		return false
	}
	if state != protectedtokens.Answered || resp.HasOption(message.Observe) {
		return true
	}
	request := plaintextRequestOf(resp)
	return !request.isOf(cc, resp.Token()) || request.arrival < record.binding.arrival
}

// plaintextRequestOf returns the plaintext request in the context of resp, or
// the zero value.
func plaintextRequestOf(resp *pool.Message) udpOSCORERequestContext {
	if resp.Context() == nil {
		return udpOSCORERequestContext{}
	}
	request, _ := resp.Context().Value(udpPlaintextRequestContextKey{}).(udpOSCORERequestContext)
	return request
}

// errNoProtectedExchange is the error for resp, which the handler of a
// protected request set with a token that belongs to no protected exchange: it
// may be the answer to that request, so it is not sent in plaintext.
func errNoProtectedExchange(resp *pool.Message) error {
	return fmt.Errorf("%w: the handler of a protected request set a response with token %v, which belongs to no protected exchange", oscore.ErrOSCORERequired, resp.Token())
}

// hasProtectedExchange reports whether token belongs to a protected exchange,
// also one that ended.
func (cc *Conn) hasProtectedExchange(token message.Token) bool {
	key := oscore.ExchangeTrackerKey(token)
	cc.oscoreMu.Lock()
	defer cc.oscoreMu.Unlock()
	_, observed := cc.oscoreObservations[key]
	state, _ := cc.protectedTokensLocked().Get(key, time.Now())
	return observed || state == protectedtokens.Pending || state.Refused()
}

func errOSCOREExchangeEnded(resp *pool.Message) error {
	return fmt.Errorf("%w: the protected exchange of token %v has ended", oscore.ErrOSCORERequired, resp.Token())
}

func errOSCOREObservationEnded(resp *pool.Message) error {
	return fmt.Errorf("%w: the observation of token %v has ended", oscore.ErrOSCORERequired, resp.Token())
}

// answersPending reports whether resp answers pending, the record in state of
// its token, rather than being a notification of observation, if observed, or
// returns the error with which resp is refused (see also
// refuseAnswerToAnotherRequest). A response to one request is never protected
// for one of another OSCORE identity or for another resource: when the token
// came to belong to such a request while it belonged to an observation, the
// context of resp tells for which it is, also once the later request has
// replaced the observation, as the application may not know that. Without the
// context of a request with the token, resp is not sent then, but may be
// written again with it. Nor is one with Observe sent with the context of a
// waiting request that registers nothing.
func (cc *Conn) answersPending(resp *pool.Message, state protectedtokens.State, pending udpPendingOSCOREResponse, observation udpOSCORERequestContext, observed bool) (bool, error) {
	carried, protected := cc.requestOf(resp)
	own := protected && carried.isOf(cc, resp.Token())
	waits := pending.answers(resp, state) && (!observed || pending.mayHaveAnswer(carried, own))
	ambiguous := pending.ambiguous(resp, waits, observation, observed)
	var err error
	if !own {
		if err = pending.checkWithoutContext(resp, waits, ambiguous); err != nil {
			return false, err
		}
	} else if state == protectedtokens.Pending {
		waits, err = pending.answersCarried(resp, waits, carried, observation, observed)
	}
	if err == nil {
		err = cc.refuseAnswerToAnotherRequest(resp, waits, pending, observation, observed)
	}
	if err != nil {
		return waits, err
	}
	current := observation
	if waits {
		current = pending.binding
	}
	if ambiguous && protected && carried.exchange != current.exchange && !carried.options.HasObserve() {
		// The request made the application write resp for either observer.
		return false, errAmbiguousToken(resp)
	}
	return waits, nil
}

// ambiguous reports whether resp, written without the context of a request with
// the token of p, may be for more than one of them. waits tells whether resp
// answers p rather than being a notification of observation, if observed.
func (p udpPendingOSCOREResponse) ambiguous(resp *pool.Message, waits bool, observation udpOSCORERequestContext, observed bool) bool {
	if waits {
		return p.sharesToken(resp)
	}
	return observed && observation.sharesToken()
}

// answersCarried returns whether resp, written with the context of carried, a
// request with the token of p, still answers p, a request that waits for its
// answer, if waits, or the error with which resp is refused.
func (p udpPendingOSCOREResponse) answersCarried(resp *pool.Message, waits bool, carried, observation udpOSCORERequestContext, observed bool) (bool, error) {
	switch {
	case !observationidentity.Same(carried.context, p.binding.context):
		if waits && !observed {
			return false, errAnotherRequest(resp)
		}
		return false, nil
	case waits && observed && carried.request().Same(observation.request()) &&
		!carried.request().Same(p.binding.request()):
		// The observation goes on until the request that waits replaces it.
		return false, nil
	case !waits && observed && !observationidentity.Same(carried.context, observation.context):
		// The request that waits gets no response with Observe.
		return false, errAmbiguousToken(resp)
	}
	return waits, nil
}

func errAmbiguousToken(resp *pool.Message) error {
	return fmt.Errorf("cannot send a response with token %v: %w", resp.Token(), observationidentity.ErrAmbiguousToken)
}

func errAnotherRequest(resp *pool.Message) error {
	return fmt.Errorf("%w: the response answers another request with token %v than the one that waits for its answer or is observed", oscore.ErrOSCORERequired, resp.Token())
}

// refuseAnswerToAnotherRequest refuses resp when its context has another
// request with its token, protected or not, than the one that the token belongs
// to by now: pending, if it waits for resp, or the one that
// registered current, if observed. The peer reused the token once the exchange
// of the earlier request was over for it, and would take resp for the answer
// to the later request. Notifications are not refused: the context may then be
// that of an earlier registration of the same resource, or of the request that
// made the application notify the observer. That of a plaintext request is only
// taken for it if resp has the Observe option. Nor is the answer to a Q-Block1
// body of which a payload came again (see uploadedSince).
func (cc *Conn) refuseAnswerToAnotherRequest(resp *pool.Message, waits bool, pending udpPendingOSCOREResponse, current udpOSCORERequestContext, observed bool) error {
	carried, protected := cc.requestOf(resp)
	if !protected {
		carried = plaintextRequestOf(resp)
	}
	if !carried.isOf(cc, resp.Token()) {
		return nil
	}
	if waits {
		if carried.arrival >= pending.uploadedSince && pending.uploadedSince != 0 {
			return nil
		}
		current = pending.binding
	}
	if !waits && !observed || carried.exchange == current.exchange ||
		(protected || resp.HasOption(message.Observe)) && carried.mayNotify(resp, current) {
		return nil
	}
	return errAnotherRequest(resp)
}

// mayNotify reports whether resp, with the context of c, may be a notification
// for current, another request with its token that waits for its answer, or
// that registered an observation. The context of a registration may be that of
// its last notification, which also answers its deregistration, and that of a
// deregistration, like that of a request without Observe, may be that of the
// request that made the application notify. Between two Observe requests, the
// resource must be the same, for a FETCH also the payload. The request must be
// of the OSCORE identity that observes; a plaintext one has no identity.
func (c udpOSCORERequestContext) mayNotify(resp *pool.Message, current udpOSCORERequestContext) bool {
	if !current.options.HasObserve() {
		return false
	}
	if c.context != nil && !observationidentity.Same(c.context, current.context) {
		return false
	}
	notification := resp.HasOption(message.Observe)
	observe, err := c.options.Observe()
	if err != nil {
		return notification
	}
	if observe != 0 && !notification {
		return false
	}
	resource := c.request()
	resource.Context = current.context
	return resource.Same(current.request())
}

// request returns what c tells of who asked for what.
func (c udpOSCORERequestContext) request() observationidentity.Request {
	return observationidentity.Request{
		Context: c.context, Code: c.code, Options: c.options, Payload: c.payload, Handled: c.handled, Arrival: c.arrival,
	}
}

// sharesToken reports whether a response written with the token of the
// observation of c, but not with the context of a request with it, may be for
// another observer.
func (c udpOSCORERequestContext) sharesToken() bool {
	return c.others.HasOther(c.request())
}

// isOf reports whether the request came on cc with token.
func (c udpOSCORERequestContext) isOf(cc *Conn, token message.Token) bool {
	return c.conn == cc && c.token == oscore.ExchangeTrackerKey(token)
}

// protectObservationResponse protects resp, a response written outside a
// handler, for the observation or the protected request it answers, or refuses
// it. It returns, unless nil, the function to call when resp is then certainly
// not sent, so that its request may still be answered, or its observation go
// on (see answerLocked). resp is replaced by its protected form, so
// it is a copy of the message of the application (see WriteMessage).
func (cc *Conn) protectObservationResponse(resp *pool.Message) (func() bool, error) {
	if cc.oscoreProcessor == nil || resp.HasOption(message.OSCORE) ||
		!codes.IsResponseClassCode(resp.Code()) {
		return nothingToRestore, nil
	}
	key := oscore.ExchangeTrackerKey(resp.Token())
	if handled, notSent, err := cc.protectContextQBlockResponse(resp); handled {
		return notSent, err
	}
	if isHandlerResponse(resp) {
		// The response of a handler was protected for its request, if that
		// was protected, before it was written (see processHandlerResponse).
		// One that is not protected answers a request that was not, as a
		// block of an Outer Blockwise transfer or an OSCORE error.
		return nothingToRestore, nil
	}
	return cc.protectForToken(resp, key)
}

// protectForToken protects resp for what its token, that of key, belongs to
// (see protectObservationResponse).
func (cc *Conn) protectForToken(resp *pool.Message, key string) (func() bool, error) {
	recipient, decided := observationidentity.RecipientOf(resp, cc)
	for range maxNotificationProtectAttempts {
		target, err := cc.targetOf(resp)
		if err != nil {
			return nil, err
		}
		if !decided {
			recipient, decided = observationidentity.Recipient{Context: target.binding().context, Request: target.binding().request()}, true
		}
		if err = checkRecipient(resp, recipient, target); err != nil {
			return nil, err
		}
		if !target.observed || target.waits {
			return cc.protectSeparateResponse(resp, key, target.state, target.pending)
		}
		notSent, changed, err := cc.protectNotification(resp, key, target.observation)
		if !changed {
			return notSent, err
		}
	}
	return nil, fmt.Errorf("the observation of token %v kept changing while its notification was protected", resp.Token())
}

// maxNotificationProtectAttempts bounds how many times a notification is
// protected again because its observation changed meanwhile.
const maxNotificationProtectAttempts = 3

// protectNotification protects resp, a notification written outside a
// handler, for the observation of key with binding. It reports changed, and
// leaves resp as it is, when the observation ended or changed while resp was
// protected, e.g. as the client registered again with the token or as the
// response that registered it was not sent after all: resp is then protected
// again for what the token has become, never sent for an observation that is
// no longer there. The Partial IV used meanwhile is discarded.
func (cc *Conn) protectNotification(resp *pool.Message, key string, binding udpOSCORERequestContext) (func() bool, bool, error) {
	response, err := udpPoolMessageToOSCOREMessage(resp)
	if err != nil {
		return nil, false, fmt.Errorf("read Observe notification for OSCORE: %w", err)
	}
	protected, err := binding.context.ProtectResponseWithPartialIV(response, binding.exchange)
	if err != nil {
		return nil, false, fmt.Errorf("protect OSCORE Observe notification: %w", err)
	}
	cc.oscoreMu.Lock()
	defer cc.oscoreMu.Unlock()
	if current, observed := cc.oscoreObservations[key]; !observed || current.exchange != binding.exchange {
		return nil, true, nil
	}
	setMessagePreservingControlMessage(resp, protected)
	if !resp.HasOption(message.Observe) {
		return cc.endObservationLocked(key, binding, cc.arrivalKnownTo(resp, binding)), false, nil
	}
	cc.notificationAllowedLocked(key)
	return nothingToRestore, false, nil
}

// limitObservations removes Observe from resp, the response to the request of
// binding, when that registers an observation although the connection has as many
// as it remembers: the client then knows that there is none (RFC
// 7641 section 4.1), and a notification for it is refused. The peer may end an
// observation without the connection noticing, e.g. with a deregistration that
// names the resource differently, so their number needs a limit. The other
// payloads of the response, and the response sent again, tell the same:
// registers is false for one that registers nothing (see Handled.MayObserve).
func (cc *Conn) limitObservations(resp *pool.Message, binding udpOSCORERequestContext, registers bool) {
	limit := cc.oscoreMaxObservations
	if limit <= 0 {
		return
	}
	if observe, err := binding.options.Observe(); err != nil || observe != 0 || !resp.HasOption(message.Observe) {
		return
	}
	cc.oscoreMu.Lock()
	accepted := binding.handled.MayObserve(binding.arrival, registers, func() bool {
		_, observed := cc.oscoreObservations[binding.token]
		return observed || len(cc.oscoreObservations) < limit
	})
	cc.oscoreMu.Unlock()
	if !accepted {
		resp.Remove(message.Observe)
		cc.errors(fmt.Errorf("registration with token %v refused: too many OSCORE observations, limit %d", resp.Token(), limit))
	}
}

// storeObservationLocked stores binding as the observation of key, with a new
// generation, so that the response that registered the observation before is
// no longer undone if it is not sent (see answerLocked). oscoreMu must be
// held.
func (cc *Conn) storeObservationLocked(key string, binding udpOSCORERequestContext) {
	cc.oscoreObservationGeneration++
	binding.generation = cc.oscoreObservationGeneration
	cc.oscoreObservations[key] = binding
}

// registerObservationLocked stores binding, an accepted registration, as the
// observation of key. The application may not know that the registration
// replaced an earlier one with the token, nor that the observation of another
// one ended as the registration that refreshed it was refused, and may go on
// to notify those observers: a response written without the context of its
// registration is then not sent, unless all of them are the same as binding.
// It is so for as long as the token is observed, and for the lifetime of its
// record afterwards. A registration is forgotten earlier once the application
// knows that it ended: it canceled the observation, wrote its final notification
// or accepted the deregistration. oscoreMu must be held.
func (cc *Conn) registerObservationLocked(key string, binding udpOSCORERequestContext) {
	_, record := cc.protectedTokensLocked().Get(key, time.Now())
	others := record.others
	if current, observed := cc.oscoreObservations[key]; observed {
		others = others.Union(current.others)
	}
	binding.others = others
	cc.storeObservationLocked(key, binding)
}

// shareObservationLocked records others, the registrations with key when a request
// came, in the observation of key, if any: a registration that waited for its
// answer has an observer too (see registerObservationLocked), also once that
// request is answered. others has the registration of the observation too, for
// when the record of that request is gone. oscoreMu must be held.
func (cc *Conn) shareObservationLocked(key string, others observationidentity.Requests) {
	if observation, observed := cc.oscoreObservations[key]; observed {
		observation.others = others
		cc.oscoreObservations[key] = observation
	}
}

// forgetRegistrationLocked records that the application knows that the
// observation of request with key ended (see registerObservationLocked), but not
// a registration that came after request.
// oscoreMu must be held.
func (cc *Conn) forgetRegistrationLocked(key string, request observationidentity.Request) {
	cc.protectedTokensLocked().Update(key, func(record *udpPendingOSCOREResponse) {
		record.others = record.others.WithoutUntil(request)
	})
	if observation, observed := cc.oscoreObservations[key]; observed {
		observation.others = observation.others.WithoutUntil(request)
		cc.oscoreObservations[key] = observation
	}
}

// forgetRegistrationOfLocked is forgetRegistrationLocked for binding, a deregistration
// that was accepted, unless block-wise answered it from the response that it had:
// the application then does not know that it came. When binding is a payload that
// the client sent again in Q-Block1, only the registrations before the request
// that the application got are forgotten. oscoreMu must be held.
func (cc *Conn) forgetRegistrationOfLocked(binding udpOSCORERequestContext) {
	if binding.handled.Done() {
		request := binding.request()
		request.Arrival = binding.handled.Until(request.Arrival)
		cc.forgetRegistrationLocked(binding.token, request)
	}
}

// forgetRegistrationOf is forgetRegistrationOfLocked without oscoreMu held.
func (cc *Conn) forgetRegistrationOf(binding udpOSCORERequestContext) {
	cc.oscoreMu.Lock()
	defer cc.oscoreMu.Unlock()
	cc.forgetRegistrationOfLocked(binding)
}

// removeObservationLocked ends observation, that of key, which the request of
// binding ended, and records that. oscoreMu must be held.
func (cc *Conn) removeObservationLocked(key string, observation, binding udpOSCORERequestContext) {
	delete(cc.oscoreObservations, key)
	_, record := cc.protectedTokensLocked().Get(key, time.Now())
	ended := endedRecordOf(record, binding)
	ended.others = ended.others.Union(observation.others)
	last := observation.request()
	ended.last = &last
	cc.protectedTokensLocked().SetEnded(key, ended, time.Now())
}

// notificationAllowedLocked records that a notification of the observation of
// key, if any, is let through: the peer may get it, so the response that
// registered the observation is no longer undone if it is not sent (see
// answerLocked). oscoreMu must be held.
func (cc *Conn) notificationAllowedLocked(key string) {
	if binding, observed := cc.oscoreObservations[key]; observed {
		cc.storeObservationLocked(key, binding)
	}
}

// nothingToRestore is what protectObservationResponse returns for a response
// whose not being sent changes nothing: its exchange has not ended.
func nothingToRestore() bool {
	// Nothing was answered.
	return false
}

// endObservationLocked ends the observation of key with binding, after its
// final notification was protected. The token may have changed hands
// meanwhile: an observation that another request registered stays, and a
// request that waits for its answer keeps its record, so that its answer is
// still protected (see CancelObservation). It returns the function to call
// when the final notification is then certainly not sent, which puts the
// observation back (see answerLocked). known is as for setObservationEndedLocked.
// oscoreMu must be held.
func (cc *Conn) endObservationLocked(key string, binding udpOSCORERequestContext, known uint64) func() bool {
	if current, observed := cc.oscoreObservations[key]; !observed || current.exchange != binding.exchange {
		return nothingToRestore
	}
	return cc.answerLocked(key, binding, func() {
		delete(cc.oscoreObservations, key)
		cc.setObservationEndedLocked(key, binding, known)
	})
}

// arrivalKnownTo returns the arrival of the registration that the application
// ended with resp, a final notification of observation: the one that was current
// when it started to write resp, which another one may have refreshed since.
func (cc *Conn) arrivalKnownTo(resp *pool.Message, observation udpOSCORERequestContext) uint64 {
	if recipient, decided := observationidentity.RecipientOf(resp, cc); decided && recipient.Context != nil {
		return min(recipient.Request.Arrival, observation.arrival)
	}
	return observation.arrival
}

// protectedTokensLocked returns the tokens of protected requests that the
// connection remembers. oscoreMu must be held.
func (cc *Conn) protectedTokensLocked() *protectedtokens.Records[udpPendingOSCOREResponse] {
	if cc.oscoreProtectedTokens == nil {
		cc.oscoreProtectedTokens = protectedtokens.New[udpPendingOSCOREResponse](MaxOSCOREProtectedTokens, ExchangeLifetime)
	}
	return cc.oscoreProtectedTokens
}

// handlerResponseContextKey marks the context of a response that a handler set
// for the request it handled, not of one with the token of another exchange,
// such as a notification.
type handlerResponseContextKey struct{ connctx.MessageKey }

// answersHandled reports whether resp, which the handler of req set, has the
// token of req, or that of the first payload when req completed a Q-Block1 body
// (see firstPayloadAnswered).
func answersHandled(req handlerRequest, resp *pool.Message) bool {
	if bytes.Equal(resp.Token(), req.token) {
		return true
	}
	first := observationidentity.FirstPayload(resp.Context())
	if first == nil {
		return false
	}
	request, ok := first.Value(udpPlaintextRequestContextKey{}).(udpOSCORERequestContext)
	return ok && request.token == oscore.ExchangeTrackerKey(resp.Token())
}

// isHandlerResponse reports whether resp has the context of a response that a
// handler set for the request it handled. One that must be protected (see
// responseadmission.WithProtection) is of another exchange.
func isHandlerResponse(resp *pool.Message) bool {
	if resp.Context() == nil || responseadmission.RequiresProtection(resp.Context()) {
		return false
	}
	handler, _ := resp.Context().Value(handlerResponseContextKey{}).(bool)
	return handler
}

// tokenRecordOf is the record of a token that the request with binding
// answered, or whose observation ended: only the arrival of the request (see
// handlerResponseOwnsTokenLocked) and its security context are kept.
func tokenRecordOf(binding udpOSCORERequestContext) udpPendingOSCOREResponse {
	return udpPendingOSCOREResponse{binding: udpOSCORERequestContext{arrival: binding.arrival, context: binding.context}}
}

// recordOf is tokenRecordOf that keeps what p, the record of the token before,
// tells of other requests and observations with the token.
func (p udpPendingOSCOREResponse) recordOf(binding udpOSCORERequestContext) udpPendingOSCOREResponse {
	record := tokenRecordOf(binding)
	record.ended, record.unanswered, record.others, record.last = p.ended, p.unanswered, p.others, p.last
	return record
}

// endedRecordOf is the record of a token, record before, once the observation
// of binding ended: a later request that was already answered with the token
// stays the latest one (see handlerResponseOwnsTokenLocked).
func endedRecordOf(record udpPendingOSCOREResponse, binding udpOSCORERequestContext) udpPendingOSCOREResponse {
	if record.binding.arrival > binding.arrival {
		binding = record.binding
	}
	return record.recordOf(binding)
}

// setObservationEndedLocked records that the observation of binding with key
// ended (see protectedtokens.Records.EndObservation), and that the application
// knows that of its registrations up to the arrival known. oscoreMu must be held.
func (cc *Conn) setObservationEndedLocked(key string, binding udpOSCORERequestContext, known uint64) {
	records := cc.protectedTokensLocked()
	_, record := records.Get(key, time.Now())
	records.EndObservation(key, endedRecordOf(record, binding), time.Now())
	records.Update(key, func(record *udpPendingOSCOREResponse) {
		record.ended.Add(binding.context)
		record.others = record.others.Union(binding.others)
		if known < binding.arrival {
			record.others = record.others.With(binding.request())
		}
	})
	ended := binding.request()
	ended.Arrival = known
	cc.forgetRegistrationLocked(key, ended)
}

// udpPendingOSCOREResponse is a protected request whose handler may answer
// it with a separate response.
type udpPendingOSCOREResponse struct {
	// otherIdentity tells of a request that, when it came, its token
	// belonged to a waiting request or an observation of another OSCORE
	// identity (see sharesToken).
	otherIdentity bool
	// ended holds the identities whose observation with the token ended since
	// one was last registered, and unanswered those whose request with it was
	// followed by another one before its answer. Requests that are answered
	// with the token since do not change them.
	ended, unanswered observationidentity.Identities
	// others holds the registrations whose observation had the token, or which
	// waited for their answer with it, and whose observers the application may
	// still notify (see registerObservationLocked).
	others observationidentity.Requests
	// last is the registration of the observation that the token had last, if
	// a request ended it, such as one that the application refused to refresh:
	// CancelObservation is then for that observer.
	last       *observationidentity.Request
	binding    udpOSCORERequestContext
	observe    uint32
	hasObserve bool
	code       codes.Code
	// uploadedSince is, for a payload of a Q-Block1 body that came while
	// another payload of the body with the token waited for its answer, the
	// arrival of the first of these payloads, and otherwise 0. The context of
	// the request may be that of any of them, e.g. as the client sent a
	// payload again after the body was complete.
	uploadedSince uint64
	// plaintextArrival is, in the record of a token whose protected exchange is
	// over, the arrival of the latest plaintext request with the token since:
	// the token is no longer that of a protected request (see
	// handlerResponseOwnsTokenLocked).
	plaintextArrival uint64
}

// continuesUpload sets uploadedSince of p when p is a payload of the Q-Block1
// body of previous, a request with the token of p that waits for its answer:
// the requests are of one client and differ in the block number only, so they have the same
// Request-Tag, which the client must not use for two bodies at once. An
// upload that comes when the one before was answered, or is no longer
// remembered, is another request, whatever its options.
func (p *udpPendingOSCOREResponse) continuesUpload(previous udpPendingOSCOREResponse) {
	if p.binding.context != previous.binding.context || p.code != previous.code ||
		!p.binding.options.OfSameUpload(previous.binding.options) {
		return
	}
	p.uploadedSince = previous.uploadedSince
	if p.uploadedSince == 0 {
		p.uploadedSince = previous.binding.arrival
	}
}

// answeredState is the state of the token of p once p is answered: a
// deregistration ends its observation, also one that was already canceled, so
// that answered requests do not push the token out and a late notification is
// still refused.
func (p udpPendingOSCOREResponse) answeredState() protectedtokens.State {
	if p.hasObserve && p.observe == 1 {
		return protectedtokens.Ended
	}
	return protectedtokens.Answered
}

// sharesToken reports whether resp, written with the token of p but not with
// the context of a protected request with it, may be for another OSCORE
// identity than that of p, or for another resource: for its observation, also
// one that ended unknown to the application, or its waiting request.
func (p udpPendingOSCOREResponse) sharesToken(resp *pool.Message) bool {
	return p.otherIdentity || p.others.HasOther(p.binding.request()) ||
		resp.HasOption(message.Observe) && p.ended.HasOther(p.binding.context)
}

// arrivesWith sets what p, a request that just came, tells of the other
// exchanges with its token: observation, if observed, and
// previous, the record in state.
func (p *udpPendingOSCOREResponse) arrivesWith(state protectedtokens.State, previous udpPendingOSCOREResponse, observation udpOSCORERequestContext, observed bool) {
	p.ended, p.unanswered, p.others, p.last = previous.ended, previous.unanswered, previous.others, previous.last
	if observed {
		p.others = p.others.Union(observation.others).With(observation.request())
	}
	if state == protectedtokens.Pending && previous.registers() && previous.binding.payload.Known() {
		// If its payload is not known, the application did not get it yet, and
		// maybe never does (see rememberHandledRegistration).
		p.others = p.others.With(previous.binding.request())
	}
	switch state {
	case protectedtokens.Pending:
		p.otherIdentity = previous.otherIdentity
		p.unanswered.Add(previous.binding.context)
	case protectedtokens.Ended:
		// It ended the observation, or registered one whose response was not
		// sent, unless it only came after the end.
		p.ended.Add(previous.binding.context)
	}
	if !p.unanswered.HasOther(p.binding.context) {
		// The client itself gave up its earlier requests.
		p.unanswered = observationidentity.Identities{}
	}
	p.otherIdentity = p.otherIdentity || p.unanswered.HasOther(p.binding.context) ||
		observed && !observationidentity.Same(observation.context, p.binding.context)
}

// registers reports whether p is an Observe registration.
func (p udpPendingOSCOREResponse) registers() bool {
	return p.hasObserve && p.observe == 0
}

// hasPayloadOf reports whether carried, a request with the token of p, is a
// payload of p, whose body may still arrive: Q-Block answers it itself then.
func (p udpPendingOSCOREResponse) hasPayloadOf(carried udpOSCORERequestContext) bool {
	return carried.arrival >= p.firstArrival()
}

// follows reports whether p came after binding, a request with its token of
// which it is no payload.
func (p udpPendingOSCOREResponse) follows(binding udpOSCORERequestContext) bool {
	return binding.arrival < p.firstArrival()
}

// firstArrival returns the arrival of the first payload of p that is known.
func (p udpPendingOSCOREResponse) firstArrival() uint64 {
	if p.uploadedSince != 0 {
		return p.uploadedSince
	}
	return p.binding.arrival
}

// checkWithoutContext returns the error with which resp, written without the
// context of a request with the token of p, is refused. waits tells that it
// would answer p, and ambiguous that it may be for another request. Until the
// application gets the request of p, resp is for the observation that the token
// had, if one ended.
func (p udpPendingOSCOREResponse) checkWithoutContext(resp *pool.Message, waits, ambiguous bool) error {
	switch {
	case ambiguous:
		return errAmbiguousToken(resp)
	case waits && !p.ended.Empty() && !p.binding.handled.Done():
		return errOSCOREObservationEnded(resp)
	}
	return nil
}

// mayHaveAnswer reports whether the application may answer p while its token has
// an observation. While the payload of p arrives, the application does not have
// that request, and what it writes is for the observation. Only block-wise
// answers p then, with the context carried of p itself; own tells that carried is
// a request with the token of p.
func (p udpPendingOSCOREResponse) mayHaveAnswer(carried udpOSCORERequestContext, own bool) bool {
	return p.binding.payload.Known() || own && p.hasPayloadOf(carried)
}

// answers reports whether resp, written with the token of p, a record in
// state, answers the protected request of p rather than being a notification
// of an observation with the token: a request that waits for its answer, such
// as a deregistration, gets a response without Observe, and a registration
// any response.
func (p udpPendingOSCOREResponse) answers(resp *pool.Message, state protectedtokens.State) bool {
	return state == protectedtokens.Pending &&
		(!resp.HasOption(message.Observe) || p.registers())
}

// rememberOSCORERequest records req, a request about to be handled, so that a
// separate response to it is protected if req was, and sent as it is if not.
// It returns the OSCORE exchange of req and whether req was protected, and
// reports in dispatch whether req is handled. A plaintext request with the
// token of a protected request that waits for its answer, or of a protected
// observation, is not: a response written for the token would be taken for
// the answer to the protected request. When a protected and a plaintext request
// with the token wait for their answers at once, a separate response is
// refused.
//
// A request that still carries the OSCORE option, a block of an Outer
// Block-wise transfer, is recorded only once it is reassembled and unprotected
// (see outerBlockwiseOSCORERequestHandler): until then it is neither plaintext
// nor known to be protected.
func (cc *Conn) rememberOSCORERequest(reqContext context.Context, req handlerRequest, outerProtected bool) (exchange oscore.Exchange, protected, dispatch bool) {
	if cc.oscoreProcessor == nil {
		return oscore.Exchange{}, false, true
	}
	binding, protected := reqContext.Value(udpOSCORERequestContextKey{}).(udpOSCORERequestContext)
	if !protected && outerProtected {
		return oscore.Exchange{}, false, true
	}
	key := oscore.ExchangeTrackerKey(req.token)
	now := time.Now()
	cc.oscoreMu.Lock()
	defer cc.oscoreMu.Unlock()
	state, previous := cc.protectedTokensLocked().Get(key, now)
	if !protected {
		if _, observed := cc.oscoreObservations[key]; observed || state == protectedtokens.Pending {
			return oscore.Exchange{}, false, false
		}
		if state.Refused() {
			plaintext, _ := reqContext.Value(udpPlaintextRequestContextKey{}).(udpOSCORERequestContext)
			cc.protectedTokensLocked().Update(key, func(record *udpPendingOSCOREResponse) {
				record.plaintextArrival = max(record.plaintextArrival, plaintext.arrival)
			})
		} else {
			cc.protectedTokensLocked().SetPlaintextPending(key, now)
		}
		return oscore.Exchange{}, false, true
	}
	if state == protectedtokens.PlaintextPending {
		cc.protectedTokensLocked().SetAnswered(key, tokenRecordOf(binding), now)
		return binding.exchange, true, true
	}
	pending := udpPendingOSCOREResponse{binding: binding, observe: req.observe, hasObserve: req.hasObserve, code: req.code}
	if state == protectedtokens.Pending {
		pending.continuesUpload(previous)
	}
	observation, observed := cc.oscoreObservations[key]
	pending.arrivesWith(state, previous, observation, observed)
	// The response that registered the observation of the token, if any, is no
	// longer undone if it is not sent: the record of this request may be gone
	// by then (see protectedtokens.Answer).
	cc.notificationAllowedLocked(key)
	cc.shareObservationLocked(key, pending.others)
	cc.protectedTokensLocked().SetPending(key, pending, now)
	return binding.exchange, true, true
}

// endPendingOSCOREResponse records that the handler answered the request with
// token, protected with exchange if protected: a later response with the
// token is refused, unless the answer made the request an observation. A
// record of a later request with the token, which the peer may send once it
// has the answer, is kept.
func (cc *Conn) endPendingOSCOREResponse(token message.Token, exchange oscore.Exchange, protected bool) {
	if cc.oscoreProcessor == nil {
		return
	}
	key := oscore.ExchangeTrackerKey(token)
	cc.oscoreMu.Lock()
	defer cc.oscoreMu.Unlock()
	state, pending := cc.protectedTokensLocked().Get(key, time.Now())
	if !protected {
		if state == protectedtokens.PlaintextPending {
			cc.protectedTokensLocked().Remove(key)
		}
		return
	}
	if state != protectedtokens.Pending || pending.binding.exchange != exchange {
		return
	}
	if _, observed := cc.oscoreObservations[key]; observed {
		cc.protectedTokensLocked().Remove(key)
		return
	}
	cc.setAnsweredLocked(key, pending)
}

// setAnsweredLocked records that pending, the request of key, is answered.
// oscoreMu must be held.
func (cc *Conn) setAnsweredLocked(key string, pending udpPendingOSCOREResponse) {
	if pending.answeredState() == protectedtokens.Ended {
		cc.protectedTokensLocked().SetEnded(key, endedRecordOf(pending, pending.binding), time.Now())
		return
	}
	cc.protectedTokensLocked().SetAnswered(key, pending.recordOf(pending.binding), time.Now())
}

// protectSeparateResponse protects resp, a response written outside a handler
// whose token has no observation or belongs to a protected request that waits
// for its answer, with the binding of the protected request it answers (RFC
// 8613 section 8.3). It is never sent in plaintext when that
// request was protected: when the exchange of the request has ended, as an
// observation that was deregistered, or when the endpoint accepts no plaintext
// requests and the request is not known, resp is refused with
// oscore.ErrOSCORERequired.
//
// state and pending are the record of key read together with its observation:
// reading the record again could find it removed because the response of the
// handler has just made the request an observation.
func (cc *Conn) protectSeparateResponse(resp *pool.Message, key string, state protectedtokens.State, pending udpPendingOSCOREResponse) (func() bool, error) {
	switch {
	case state == protectedtokens.Pending && !pending.answers(resp, state):
		// A notification whose observation has ended, while a request that
		// is not a registration, such as its deregistration, waits for its
		// answer: it must not take the place of that answer.
		return nil, errOSCOREObservationEnded(resp)
	case state == protectedtokens.Pending:
	case cc.exchangeEnded(resp, state, pending):
		return nil, errOSCOREExchangeEnded(resp)
	case responseadmission.RequiresProtection(resp.Context()):
		// The cases below send resp as it is.
		return nil, errNoProtectedExchange(resp)
	case cc.hasContextOfProtectedRequest(resp):
		// The record of the request expired or was pushed out, and maybe a
		// plaintext request came with its token since. The exchange may be
		// answered already, so resp is not protected for it either.
		return nil, fmt.Errorf("%w: the protected request with token %v is no longer known", oscore.ErrOSCORERequired, resp.Token())
	case state != protectedtokens.Unknown && cc.oscoreProcessor.PlaintextPolicy() != oscore.PlaintextDisabled:
		// It answers a plaintext request, unless a protected request with
		// the token has come since (see rememberOSCORERequest).
		cc.oscoreMu.Lock()
		defer cc.oscoreMu.Unlock()
		current, record := cc.protectedTokensLocked().Get(key, time.Now())
		if _, observed := cc.oscoreObservations[key]; observed || current == protectedtokens.Pending || cc.exchangeEnded(resp, current, record) {
			return nil, fmt.Errorf("%w: a protected request with token %v came while its plaintext request waited for an answer", oscore.ErrOSCORERequired, resp.Token())
		}
		if current == protectedtokens.PlaintextPending {
			cc.protectedTokensLocked().Remove(key)
		}
		return nothingToRestore, nil
	default:
		if cc.oscoreProcessor.PlaintextPolicy() == oscore.PlaintextDisabled {
			return nil, fmt.Errorf("%w: no protected request with token %v to answer", oscore.ErrOSCORERequired, resp.Token())
		}
		return nothingToRestore, nil
	}
	return cc.answerPendingRequest(resp, key, pending)
}

// answerPendingRequest protects resp, the separate response to the protected
// request of pending, and records that the request is answered (see
// commitSeparateResponse).
func (cc *Conn) answerPendingRequest(resp *pool.Message, key string, pending udpPendingOSCOREResponse) (func() bool, error) {
	cc.limitObservations(resp, pending.binding, true)
	response, err := udpPoolMessageToOSCOREMessage(resp)
	if err != nil {
		return nil, fmt.Errorf("read separate response for OSCORE: %w", err)
	}
	// The nonce of the request may already have protected another response
	// (RFC 8613 section 7.3), so the response gets its own.
	protected, err := pending.binding.context.ProtectResponseWithPartialIV(response, pending.binding.exchange)
	if err != nil {
		return nil, fmt.Errorf("protect OSCORE separate response: %w", err)
	}
	return cc.commitSeparateResponse(resp, protected, key, pending)
}

// commitSeparateResponse replaces resp with protected, its form protected for
// pending, and records that pending is answered, unless the token of key no
// longer allows that (see separateResponseOwnsTokenLocked).
func (cc *Conn) commitSeparateResponse(resp *pool.Message, protected message.Message, key string, pending udpPendingOSCOREResponse) (func() bool, error) {
	// The request is answered: a later response with the token is refused,
	// unless this one makes the request an observation. Both in one step, so
	// that a concurrent notification never finds the token answered without
	// its observation.
	cc.oscoreMu.Lock()
	defer cc.oscoreMu.Unlock()
	commit, notSent, err := cc.separateResponseOwnsTokenLocked(resp, key, pending, pending.registers())
	if err != nil {
		return nil, err
	}
	deregistered := acceptsDeregistration(resp.Code(), pending.observe, pending.hasObserve)
	refused := refusesDeregistration(resp.Code(), pending.observe, pending.hasObserve)
	setMessagePreservingControlMessage(resp, protected)
	if !commit {
		return notSent, nil
	}
	// The request is answered before resp is written, as the peer may reuse
	// the token once it has resp. When resp is then certainly not sent, the
	// request is not answered: its record and observation are put back, so
	// that the response may be sent again, unless the token has changed
	// meanwhile, e.g. for a later request with it (see protectedtokens.Answer).
	return cc.answerLocked(key, pending.binding, func() {
		if refused && cc.observationGoesOnLocked(key) {
			return
		}
		cc.setAnsweredLocked(key, pending)
		cc.updateOSCOREObservationForResponseDataLocked(key, pending.observe, pending.hasObserve, resp, pending.binding)
		if deregistered {
			cc.forgetRegistrationOfLocked(pending.binding)
		}
	}), nil
}

// answerLocked calls answer, which records that a response protected for
// binding answered its request, that of key, or ended its observation, and
// returns the function to call when that response is then certainly not sent
// (see protectedtokens.Answer). That function reports whether the exchange has
// ended all the same: the request or observation was not put back, and the
// token has neither an observation of its OSCORE identity by now nor a
// registration of it that waits for its answer. oscoreMu must be held.
func (cc *Conn) answerLocked(key string, binding udpOSCORERequestContext, answer func()) func() bool {
	restore := protectedtokens.Answer(&cc.oscoreMu, cc.protectedTokensLocked(), cc.oscoreObservations, key, binding.exchange,
		func(a, b udpOSCORERequestContext) bool {
			return a.exchange == b.exchange && a.generation == b.generation
		}, answer)
	return func() bool {
		if restore() {
			return false
		}
		cc.oscoreMu.Lock()
		defer cc.oscoreMu.Unlock()
		if observation, observed := cc.oscoreObservations[key]; observed {
			return !observationidentity.Same(observation.context, binding.context)
		}
		state, pending := cc.protectedTokensLocked().Get(key, time.Now())
		return state != protectedtokens.Pending || !pending.registers() ||
			!observationidentity.Same(pending.binding.context, binding.context)
	}
}

// errNotSentAndEnded returns the error for a response that failed with err, one
// that tells that it was not sent, although its exchange has ended (see
// answerLocked): a later response with the token is refused.
func errNotSentAndEnded(err error) error {
	return &client.RequestNotSentError{
		Err: fmt.Errorf("%w: the exchange of the token ended while its response was written: %w", oscore.ErrOSCORERequired, err),
	}
}

// removeObserveOfContinuedQBlock removes Observe from resp, a payload of a
// Q-Block2 transfer to be protected for exchange, unless exchange is that of a
// registration. The payloads of a notification after its first set answer
// the request of the client to continue, which has no Observe, with its token
// and exchange. RFC 9177 section 4.5 repeats Observe in every payload, but a
// client must reject a protected response with Observe to a request without
// (RFC 8613 section 4.1.3.5.2). It knows the body by its ETag, and that it is a
// notification by the payloads before.
func removeObserveOfContinuedQBlock(resp *pool.Message, exchange oscore.Exchange) {
	if resp.HasOption(message.QBlock2) && !exchange.IsObserve() {
		resp.Remove(message.Observe)
	}
}

// protectContextQBlockResponse protects resp, a payload of a Q-Block transfer
// whose context has the protected request that it answers, for that request. It
// reports whether resp is such a payload, and returns the function to call, as
// protectObservationResponse does.
func (cc *Conn) protectContextQBlockResponse(resp *pool.Message) (bool, func() bool, error) {
	binding, ok := cc.requestOf(resp)
	if !ok || !resp.HasOption(message.QBlock1) && !resp.HasOption(message.QBlock2) {
		return false, nil, nil
	}
	removeObserveOfContinuedQBlock(resp, binding.exchange)
	if !binding.final {
		cc.limitObservations(resp, binding, false)
	}
	response, err := udpPoolMessageToOSCOREMessage(resp)
	if err != nil {
		return true, nil, fmt.Errorf("read Q-Block response for OSCORE: %w", err)
	}
	protected, err := binding.context.ProtectResponseWithPartialIV(response, binding.exchange)
	if err != nil {
		return true, nil, fmt.Errorf("protect Q-Block response: %w", err)
	}
	setMessagePreservingControlMessage(resp, protected)
	cc.oscoreMu.Lock()
	defer cc.oscoreMu.Unlock()
	key := oscore.ExchangeTrackerKey(resp.Token())
	if binding.final {
		// The first payload ends the observation; the others find it ended.
		return true, cc.endObservationLocked(key, binding, cc.arrivalKnownTo(resp, binding)), nil
	}
	// It may be a block of a notification of the observation, so the
	// response that registered the observation is no longer undone (see
	// notificationAllowedLocked). The exchange tells the observation: one
	// stored again with the same exchange is the same registration, whose
	// generation changed only as a response was let through for it, so
	// stamping it again only keeps more answers from being undone. Unlike a
	// notification written without the context, resp is neither checked
	// against the observation again nor refused: it is a block of a
	// handler response or of a notification written with the context of the
	// request. The window in which resp, protected before
	// the undo of a separate response that registered the observation, is
	// stamped after it, is only transient: WriteNotification handles only a
	// token with a registered Q-Block observer, which is registered only
	// after the handler returned an Observe answer, and that answer stores
	// the observation again with a new generation, which no undo of an
	// earlier answer then passes.
	if observation, observed := cc.oscoreObservations[key]; observed && observation.exchange == binding.exchange {
		cc.notificationAllowedLocked(key)
	}
	return true, nil, nil
}

func findOSCOREOption(options message.Options) []byte {
	start, end, err := options.Find(message.OSCORE)
	if err != nil || end-start != 1 {
		return nil
	}
	return options[start].Value
}

func (cc *Conn) expireOSCORERequests(now time.Time) {
	cc.oscoreMu.Lock()
	cc.expireOSCOREExchanges(now)
	cc.expireOSCORERequiredResponses()
	cc.oscoreRequests.expire(now)
	cc.oscoreResponses.expire(now)
	cc.protectedTokensLocked().Expire(now)
	cc.oscoreMu.Unlock()
}

func (cc *Conn) expireOSCOREExchanges(now time.Time) {
	for token, exchange := range cc.oscoreExchanges {
		// An entry outlives its expiry while its Observe cancellation is
		// pending: Observation.Cancel ends the observation before it sends
		// the cancellation, whose response must still be verified.
		if exchange.expired(now) && !cc.hasPendingOSCOREObservation(token, exchange) {
			delete(cc.oscoreExchanges, token)
			continue
		}
		if exchange.cancelContext != nil && !exchange.cancelExpires.IsZero() &&
			!now.Before(exchange.cancelExpires) {
			exchange.cancelContext = nil
			exchange.cancelExchange = oscore.Exchange{}
			exchange.cancelExpires = time.Time{}
			if exchange.answered {
				// Only the cancellation kept the entry.
				delete(cc.oscoreExchanges, token)
				continue
			}
			cc.oscoreExchanges[token] = exchange
		}
	}
}

func (cc *Conn) expireOSCORERequiredResponses() {
	for token := range cc.oscoreRequiredResponses {
		if _, hasExchange := cc.oscoreExchanges[token]; hasExchange {
			continue
		}
		if !cc.hasOSCOREResponseConsumer(token) {
			cc.oscoreRequiredResponses.RemoveToken(token)
		}
	}
}

func (cc *Conn) hasOSCOREResponseConsumer(token string) bool {
	tokenValue := message.Token(token)
	_, hasHandler := cc.tokenHandlerContainer.Load(string(tokenValue))
	_, hasObservation := cc.oscoreObservations[token]
	hasObservationConsumer := false
	if cc.observationHandler != nil {
		_, hasObservationConsumer = cc.observationHandler.GetObservationByToken(tokenValue)
	}
	hasTokenlessHandler := false
	if token == "" {
		_, hasTokenlessHandler = cc.tokenlessHandler.Load(false)
	}
	return hasHandler || hasObservation || hasObservationConsumer || hasTokenlessHandler
}

// separateResponseOwnsTokenLocked reports whether resp, protected for
// pending outside oscoreMu, may still be sent, and whether it then changes the
// state of key as the answer of pending. When resp may be sent but is not
// committed, it also returns the function to call when resp is then certainly
// not sent. registration tells whether pending is an Observe registration.
// oscoreMu must be held.
//
// Meanwhile, the request may have been answered by its handler, and the peer
// may then have reused the token for another request, whose record must stay.
// When the handler's response made the request an observation, resp is sent
// as one of its notifications: one without Observe ends the observation.
// Otherwise, unless the request was a registration, resp is its answer: the
// exchange of the request let resp be protected, so the handler's own answer
// was not, and resp is committed, which for a deregistration ends the
// observation it deregisters. When a later request with the token was answered
// already, or registered an observation, resp is refused as well: the peer no
// longer waits for it, and committing it would replace the state of the later
// request, whose response could then not be undone if it is not sent (see
// answerLocked).
func (cc *Conn) separateResponseOwnsTokenLocked(resp *pool.Message, key string, pending udpPendingOSCOREResponse, registration bool) (bool, func() bool, error) {
	current, currentPending := cc.protectedTokensLocked().Get(key, time.Now())
	if current == protectedtokens.Pending && currentPending.binding.exchange == pending.binding.exchange {
		return true, nil, nil
	}
	if observation, observed := cc.oscoreObservations[key]; observed && observation.exchange == pending.binding.exchange {
		if !resp.HasOption(message.Observe) {
			return false, cc.endObservationLocked(key, observation, cc.arrivalKnownTo(resp, observation)), nil
		}
		cc.notificationAllowedLocked(key)
		return false, nothingToRestore, nil
	}
	if current == protectedtokens.PlaintextPending && !registration {
		// The record of the request expired or was pushed out meanwhile, and
		// a plaintext request came with the token: resp is still the answer
		// of the protected request, but the record stays. A registration is
		// refused: its observation could not be recorded.
		return false, nothingToRestore, nil
	}
	if current != protectedtokens.Pending && !registration && cc.handlerResponseOwnsTokenLocked(key, pending.binding) {
		return true, nil, nil
	}
	return false, nil, fmt.Errorf("%w: the protected exchange of token %v has ended", oscore.ErrOSCORERequired, resp.Token())
}
