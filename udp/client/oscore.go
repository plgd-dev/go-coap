package client

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/plgd-dev/go-coap/v3/internal/observationidentity"
	"github.com/plgd-dev/go-coap/v3/internal/protectedtokens"
	"github.com/plgd-dev/go-coap/v3/message"
	"github.com/plgd-dev/go-coap/v3/message/codes"
	"github.com/plgd-dev/go-coap/v3/message/pool"
	"github.com/plgd-dev/go-coap/v3/net/blockwise"
	"github.com/plgd-dev/go-coap/v3/net/client"
	"github.com/plgd-dev/go-coap/v3/net/observation"
	"github.com/plgd-dev/go-coap/v3/net/oscore"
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
	// owner is the observation that the exchange registers, as the
	// observation handler knows it, or nil.
	owner any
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

type udpOSCORERequestContextKey struct{}

type udpOSCORERequestContext struct {
	context  *oscore.Context
	exchange oscore.Exchange
	options  message.Options
}

type udpOSCORERequest struct {
	digest   [sha256.Size]byte
	expires  time.Time
	inFlight bool
	// acknowledged is set once an Empty ACK to the request was cached, so
	// that a retransmission is acknowledged also after the cache evicted it.
	acknowledged bool
}

type udpOSCOREResponse struct {
	digest  [sha256.Size]byte
	expires time.Time
	// acknowledged is set once an Empty ACK to the response was cached, so
	// that a retransmission is acknowledged also after the cache evicted it.
	acknowledged bool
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
	matched := msg.MatchedByMessageID()
	msg.SetMessage(replacement)
	msg.SetControlMessage(controlMessage)
	msg.SetMatchedByMessageID(matched)
}

type oscoreOuterBlockwiseContextKey struct{}

type oscoreResponseAlreadyProcessedContextKey struct{}

func isOSCOREResponseAlreadyProcessed(resp *pool.Message) bool {
	if resp.Context() == nil {
		return false
	}
	processed, _ := resp.Context().Value(oscoreResponseAlreadyProcessedContextKey{}).(bool)
	return processed
}

func (cc *Conn) protectOutgoingRequest(req *pool.Message) (*pool.Message, func(bool), error) {
	if cc.oscoreProcessor == nil {
		return req, nil, nil
	}
	if cc.isOuterBlockwiseContinuation(req) {
		return req, nil, nil
	}
	if codes.IsResponseClassCode(req.Code()) {
		if err := cc.protectObservationResponse(req); err != nil {
			return nil, nil, err
		}
		return req, nil, nil
	}
	if req.Code() == codes.Empty {
		return req, nil, nil
	}
	// Any other code is protected as a request: OSCORE protects only GET to
	// iPATCH, so a request with another method code, or a message whose code
	// has a reserved class, fails rather than being sent in plaintext.
	return cc.protectRequestMessage(req)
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
	return ok && (exchange.expires.IsZero() || time.Now().Before(exchange.expires) ||
		cc.hasPendingOSCOREObservation(key, exchange))
}

func (cc *Conn) requiresOSCOREResponse(token message.Token) bool {
	cc.oscoreMu.Lock()
	defer cc.oscoreMu.Unlock()
	if cc.oscoreRequiredResponses.Has(string(token), time.Now()) {
		return true
	}
	key := string(token)
	exchange, ok := cc.oscoreExchanges[key]
	return ok && (exchange.expires.IsZero() || time.Now().Before(exchange.expires) ||
		cc.hasPendingOSCOREObservation(key, exchange))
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
	next := udpOSCOREExchange{
		context:  context,
		exchange: exchange,
		observe:  isObserveRequest,
		qBlock2:  req.HasOption(message.QBlock2),
		proxied:  req.HasOption(message.ProxyURI),
		expires:  expires,
		owner:    owner,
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

func pruneOSCOREExchangeRecords(
	record *udpOSCOREExchangeRecord,
	now time.Time,
) (*udpOSCOREExchangeRecord, int) {
	var head, tail *udpOSCOREExchangeRecord
	count := 0
	for current := record; current != nil; {
		next := current.previous
		expired := !current.exchange.expires.IsZero() && !now.Before(current.exchange.expires)
		if current.state != udpOSCOREExchangeFailed && !expired {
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
	for previous != nil && (previous.state == udpOSCOREExchangeFailed ||
		!previous.exchange.expires.IsZero() && now.After(previous.exchange.expires)) {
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
	key := oscore.ExchangeTrackerKey(resp.Token())
	exchange, ok := cc.oscoreExchangeForResponse(key)
	if !resp.HasOption(message.OSCORE) {
		return cc.acceptUnprotectedResponse(resp, exchange, ok)
	}
	if !ok {
		return oscore.ErrNoSecurityContext
	}
	outer, err := udpPoolMessageToOSCOREMessage(resp)
	if err != nil {
		return fmt.Errorf("read OSCORE response: %w", err)
	}
	plaintext, usedCancelExchange, err := cc.unprotectResponseWithExchange(outer, exchange)
	if err != nil {
		if errors.Is(err, oscore.ErrReplayTrackingLimit) {
			cc.failQBlockRoute(resp.Token(), err)
		}
		return err
	}
	responseOption, err := oscore.UnmarshalOption(findOSCOREOption(resp.Options()))
	if err != nil {
		return fmt.Errorf("decode OSCORE response option: %w", err)
	}
	hasObserve := plaintext.Options.HasOption(message.Observe)
	if err := cc.updateOSCOREExchangeResponse(key, exchange, usedCancelExchange, hasObserve, plaintext.Options); err != nil {
		return err
	}
	if hasObserve && len(responseOption.PartialIV) > 0 {
		observation.SetAuthenticatedSequenceNumber(resp, oscore.PartialIVNumber(responseOption.PartialIV))
	}
	setMessagePreservingControlMessage(resp, plaintext)
	resp.SetContext(context.WithValue(resp.Context(), oscoreResponseAlreadyProcessedContextKey{}, true))
	return nil
}

// acceptUnprotectedResponse decides whether resp, which carries no OSCORE
// option, may be handled. Without an exchange it is accepted unless its token
// still requires a protected response. For an exchange only the unprotected
// error responses RFC 8613 section 8.3 allows (and, for a proxied exchange,
// proxy errors) are accepted; their context records that.
func (cc *Conn) acceptUnprotectedResponse(resp *pool.Message, exchange udpOSCOREExchange, hasExchange bool) error {
	if !hasExchange {
		if cc.requiresOSCOREResponse(resp.Token()) {
			return oscore.ErrOSCORERequired
		}
		return nil
	}
	if exchange.proxied && oscore.IsUnprotectedProxyErrorCode(resp.Code()) {
		resp.SetContext(oscore.ContextWithUnprotectedProxyError(resp.Context()))
		return nil
	}
	if oscore.IsUnprotectedProcessingErrorCode(resp.Code()) {
		resp.SetContext(oscore.ContextWithUnprotectedProcessingError(resp.Context()))
		return nil
	}
	return oscore.ErrOSCORERequired
}

func (cc *Conn) oscoreExchangeForResponse(key string) (udpOSCOREExchange, bool) {
	cc.oscoreMu.Lock()
	exchange, ok := cc.oscoreExchanges[key]
	if ok && !exchange.expires.IsZero() && !time.Now().Before(exchange.expires) &&
		!cc.hasPendingOSCOREObservation(key, exchange) {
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

func (cc *Conn) unprotectResponseWithExchange(outer message.Message, exchange udpOSCOREExchange) (message.Message, bool, error) {
	plaintext, err := cc.oscoreProcessor.UnprotectResponse(outer, exchange.context, exchange.exchange)
	usedCancelExchange := false
	if err != nil && exchange.cancelContext != nil &&
		(exchange.cancelExpires.IsZero() || time.Now().Before(exchange.cancelExpires)) {
		plaintext, err = cc.oscoreProcessor.UnprotectResponse(outer, exchange.cancelContext, exchange.cancelExchange)
		usedCancelExchange = err == nil
	}
	if err != nil {
		return message.Message{}, false, err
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
	qBlock2More := !usedCancelExchange && !hasObserve && qBlockResponseHasMore(options)
	if usedCancelExchange || !hasObserve && !current.qBlock2 && !qBlock2More {
		delete(cc.oscoreExchanges, key)
		cc.oscoreRequiredResponses.Remove(key, current.exchange)
		if usedCancelExchange {
			cc.oscoreRequiredResponses.Remove(key, current.cancelExchange)
		}
		return nil
	}
	cc.oscoreExchanges[key] = current
	if current.record != nil {
		current.record.exchange = current
	}
	return nil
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
	if cc.oscoreProcessor == nil ||
		!req.HasOption(message.OSCORE) && !codes.IsRequestClassCode(req.Code()) {
		return false, nil
	}
	digest := sha256.Sum256(datagram)
	protected := req.HasOption(message.OSCORE)
	processed := false
	if protected {
		handled, err := cc.beginOSCORERequest(req, digest)
		if handled || err != nil {
			return handled, err
		}
		defer func() {
			cc.finishOSCORERequest(req.MessageID(), digest, processed)
		}()
	}

	outer, err := udpPoolMessageToOSCOREMessage(req)
	if err != nil {
		return false, fmt.Errorf("read incoming request: %w", err)
	}
	plaintext, securityContext, exchange, err := cc.oscoreProcessor.ProcessIncomingRequest(outer)
	if err != nil {
		responded, responseErr := cc.respondToOSCOREProcessingError(req, err)
		if responded {
			_, isEchoChallenge := oscore.ReplayRecoveryEcho(err)
			processed = responseErr == nil && isEchoChallenge &&
				req.Type() == message.Confirmable
			cc.errors(fmt.Errorf("cannot process incoming OSCORE request: %w", err))
			return true, responseErr
		}
		return false, err
	}
	requestInfo := oscore.RequestInfo{}
	if securityContext != nil {
		processed = protected
		requestInfo = securityContext.RequestInfo()
		req.SetContext(context.WithValue(req.Context(), udpOSCORERequestContextKey{}, udpOSCORERequestContext{
			context:  securityContext,
			exchange: exchange,
			options:  oscore.CloneOptions(plaintext.Options),
		}))
	}
	req.SetContext(oscore.ContextWithRequestInfo(req.Context(), requestInfo))
	setMessagePreservingControlMessage(req, plaintext)
	return false, nil
}

func (cc *Conn) beginOSCORERequest(req *pool.Message, digest [sha256.Size]byte) (bool, error) {
	cc.oscoreMu.Lock()
	cached, exists := cc.oscoreRequests[req.MessageID()]
	if exists && !cached.inFlight && !time.Now().Before(cached.expires) {
		delete(cc.oscoreRequests, req.MessageID())
		exists = false
	}
	if !exists {
		cc.oscoreRequests[req.MessageID()] = udpOSCORERequest{
			digest:   digest,
			expires:  time.Now().Add(ExchangeLifetime),
			inFlight: true,
		}
		cc.oscoreMu.Unlock()
		return false, nil
	}
	cc.oscoreMu.Unlock()
	if cached.digest != digest {
		return false, fmt.Errorf("%w: Message ID reused for different protected request",
			oscore.ErrInvalidOSCOREMessage)
	}
	if cached.inFlight {
		return true, nil
	}
	return true, cc.retransmitOSCOREResponse(req, cached.acknowledged)
}

func (cc *Conn) finishOSCORERequest(mid int32, digest [sha256.Size]byte, processed bool) {
	cc.oscoreMu.Lock()
	defer cc.oscoreMu.Unlock()
	if request, exists := cc.oscoreRequests[mid]; exists && request.digest == digest {
		if !processed {
			delete(cc.oscoreRequests, mid)
			return
		}
		request.inFlight = false
		request.expires = time.Now().Add(ExchangeLifetime)
		cc.oscoreRequests[mid] = request
	}
}

func (cc *Conn) respondToOSCOREProcessingError(req *pool.Message, processingErr error) (bool, error) {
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
		return true, cc.sendOSCOREProcessingErrorResponse(req, resp, true)
	}
	resp.SetCode(oscore.ProcessingErrorCode(processingErr))
	resp.SetType(responseType)
	resp.SetMessageID(responseMID)
	resp.SetToken(req.Token())
	if err := setReplayRecoveryEcho(processingErr, resp); err != nil {
		return true, err
	}
	if err := cc.sendOSCOREProcessingErrorResponse(req, resp, false); err != nil {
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

func (cc *Conn) sendOSCOREProcessingErrorResponse(req, resp *pool.Message, protected bool) error {
	resp.SetControlMessage(cc.responseControlMessage(req.ControlMessage()))
	if protected && req.Type() == message.Confirmable {
		if err := cc.addResponseToCache(req.MessageID(), resp); err != nil {
			return fmt.Errorf("cache OSCORE processing-error response: %w", err)
		}
	}
	if err := cc.session.WriteMessage(resp); err != nil {
		if protected {
			return fmt.Errorf("send protected replay recovery response: %w", err)
		}
		return fmt.Errorf("send OSCORE processing-error response: %w", err)
	}
	return nil
}

// retransmitOSCOREResponse answers a retransmitted protected request with its
// cached response. If the bounded cache has evicted it, a confirmable request
// whose Empty ACK was cached (acknowledged) is acknowledged again with an Empty
// ACK built anew (RFC 7252 §4.5); the handler is not invoked again.
func (cc *Conn) retransmitOSCOREResponse(req *pool.Message, acknowledged bool) error {
	resp := cc.AcquireMessage(req.Context())
	defer cc.ReleaseMessage(resp)
	ok, err := cc.getResponseFromCache(req.MessageID(), resp)
	if err != nil {
		return fmt.Errorf("load cached OSCORE response: %w", err)
	}
	if !ok {
		if !acknowledged || req.Type() != message.Confirmable {
			return nil
		}
		resp.SetCode(codes.Empty)
	}
	resp.SetMessageID(req.MessageID())
	if req.Type() == message.Confirmable {
		resp.SetType(message.Acknowledgement)
	} else {
		resp.SetType(message.NonConfirmable)
	}
	resp.SetControlMessage(cc.responseControlMessage(req.ControlMessage()))
	return cc.session.WriteMessage(resp)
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
	response, err := udpPoolMessageToOSCOREMessage(resp)
	if err != nil {
		return fmt.Errorf("read response for OSCORE: %w", err)
	}
	protected, err := protectOSCOREResponse(binding, response)
	if err != nil {
		return fmt.Errorf("protect OSCORE response: %w", err)
	}
	setMessagePreservingControlMessage(resp, protected)
	return cc.updateOSCOREObservationForResponseData(reqToken, reqObserve, hasObserve, resp, binding)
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

func (cc *Conn) oscoreResponseExceedsOuterBlockwiseLimit(req, resp *pool.Message) (bool, error) {
	limit := int64(cc.oscoreOuterBlockwiseMaxReassembledPayloadSize)
	if limit <= 0 {
		return false, nil
	}
	if req.Context() == nil {
		return false, nil
	}
	binding, ok := req.Context().Value(udpOSCORERequestContextKey{}).(udpOSCORERequestContext)
	if !ok {
		return false, nil
	}
	response, err := udpPoolMessageToOSCOREMessage(resp)
	if err != nil {
		return false, fmt.Errorf("read response: %w", err)
	}
	split, err := oscore.SplitOptions(response.Options)
	if err != nil {
		return false, fmt.Errorf("split response options: %w", err)
	}
	for i := range split.Inner {
		if split.Inner[i].ID == message.Observe {
			split.Inner[i].Value = nil
		}
	}
	plaintext, err := oscore.EncodeInner(response.Code, split.Inner, response.Payload)
	if err != nil {
		return false, fmt.Errorf("encode response inner message: %w", err)
	}
	return int64(len(plaintext)+binding.context.TagSize()) > limit, nil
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
	cc.updateOSCOREObservationForResponseDataLocked(oscore.ExchangeTrackerKey(reqToken), reqObserve, hasObserve, resp, binding)
	return nil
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
	switch {
	case hasObserve && reqObserve == 1:
		if current, exists := cc.oscoreObservations[key]; exists &&
			oscore.MatchesObserveRegistration(current.options, binding.options) {
			delete(cc.oscoreObservations, key)
			cc.protectedTokensLocked().SetEnded(key, time.Now())
		}
	case hasObserve && reqObserve == 0 &&
		resp.Code() >= codes.Created && resp.Code() < codes.BadRequest && resp.HasOption(message.Observe):
		cc.oscoreObservations[key] = binding
		cc.protectedTokensLocked().Remove(key)
	case binding.exchange.IsObserve() && !resp.HasOption(message.Observe):
		if _, exists := cc.oscoreObservations[key]; exists {
			delete(cc.oscoreObservations, key)
			cc.protectedTokensLocked().SetEnded(key, time.Now())
		}
	}
}

// withObservationRequestInfo gives an Observe notification the OSCORE request
// metadata of its registration (see observationidentity.WithRequestInfo). It
// returns a function that restores the context of resp.
func (cc *Conn) withObservationRequestInfo(resp *pool.Message) func() {
	return observationidentity.WithRequestInfo(resp, func(token message.Token) (*oscore.Context, bool) {
		if cc.oscoreProcessor == nil {
			// Without OSCORE there is no metadata to set.
			return nil, false
		}
		cc.oscoreMu.Lock()
		defer cc.oscoreMu.Unlock()
		key := oscore.ExchangeTrackerKey(token)
		if state, pending := cc.protectedTokensLocked().Get(key, time.Now()); pending.answers(resp, state) {
			return pending.binding.context, true
		}
		binding, ok := cc.oscoreObservations[key]
		return binding.context, ok
	})
}

func (cc *Conn) protectObservationResponse(resp *pool.Message) error {
	if cc.oscoreProcessor == nil || resp.HasOption(message.OSCORE) ||
		!codes.IsResponseClassCode(resp.Code()) {
		return nil
	}
	key := oscore.ExchangeTrackerKey(resp.Token())
	if handled, err := cc.protectContextQBlockResponse(resp); handled {
		return err
	}
	cc.oscoreMu.Lock()
	binding, ok := cc.oscoreObservations[key]
	state, pending := cc.protectedTokensLocked().Get(key, time.Now())
	cc.oscoreMu.Unlock()
	if !ok || pending.answers(resp, state) {
		return cc.protectSeparateResponse(resp, key, state, pending)
	}
	response, err := udpPoolMessageToOSCOREMessage(resp)
	if err != nil {
		return fmt.Errorf("read Observe notification for OSCORE: %w", err)
	}
	protected, err := binding.context.ProtectResponseWithPartialIV(response, binding.exchange)
	if err != nil {
		return fmt.Errorf("protect OSCORE Observe notification: %w", err)
	}
	setMessagePreservingControlMessage(resp, protected)
	if !resp.HasOption(message.Observe) {
		cc.oscoreMu.Lock()
		cc.endObservationLocked(key, binding)
		cc.oscoreMu.Unlock()
	}
	return nil
}

// endObservationLocked ends the observation of key with binding, after its
// final notification was protected. The token may have changed hands
// meanwhile: an observation that another request registered stays, and a
// request that waits for its answer keeps its record, so that its answer is
// still protected (see CancelObservation). oscoreMu must be held.
func (cc *Conn) endObservationLocked(key string, binding udpOSCORERequestContext) {
	if current, observed := cc.oscoreObservations[key]; !observed || current.exchange != binding.exchange {
		return
	}
	delete(cc.oscoreObservations, key)
	if state, _ := cc.protectedTokensLocked().Get(key, time.Now()); state != protectedtokens.Pending {
		cc.protectedTokensLocked().SetEnded(key, time.Now())
	}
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
// for the request it handled.
type handlerResponseContextKey struct{}

func isHandlerResponse(resp *pool.Message) bool {
	if resp.Context() == nil {
		return false
	}
	handler, _ := resp.Context().Value(handlerResponseContextKey{}).(bool)
	return handler
}

// udpPendingOSCOREResponse is a protected request whose handler may answer
// it with a separate response.
type udpPendingOSCOREResponse struct {
	binding    udpOSCORERequestContext
	observe    uint32
	hasObserve bool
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

// answers reports whether resp, written with the token of p, a record in
// state, answers the protected request of p rather than being a notification
// of an observation with the token: a request that waits for its answer, such
// as a deregistration, gets a response without Observe, and a registration
// any response.
func (p udpPendingOSCOREResponse) answers(resp *pool.Message, state protectedtokens.State) bool {
	return state == protectedtokens.Pending &&
		(!resp.HasOption(message.Observe) || p.hasObserve && p.observe == 0)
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
	state, _ := cc.protectedTokensLocked().Get(key, now)
	if !protected {
		if _, observed := cc.oscoreObservations[key]; observed || state == protectedtokens.Pending {
			return oscore.Exchange{}, false, false
		}
		if state == protectedtokens.Unknown || state == protectedtokens.PlaintextPending {
			cc.protectedTokensLocked().SetPlaintextPending(key, now)
		}
		return oscore.Exchange{}, false, true
	}
	if state == protectedtokens.PlaintextPending {
		cc.protectedTokensLocked().SetAnswered(key, now)
		return binding.exchange, true, true
	}
	cc.protectedTokensLocked().SetPending(key, udpPendingOSCOREResponse{
		binding: binding, observe: req.observe, hasObserve: req.hasObserve,
	}, now)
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
		cc.protectedTokensLocked().SetEnded(key, time.Now())
		return
	}
	cc.protectedTokensLocked().SetAnswered(key, time.Now())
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
func (cc *Conn) protectSeparateResponse(resp *pool.Message, key string, state protectedtokens.State, pending udpPendingOSCOREResponse) error {
	if isHandlerResponse(resp) {
		// The response of a handler was protected for its request, if that
		// was protected, before it was written (see processHandlerResponse).
		// One that is not protected answers a request that was not, as a
		// block of an Outer Blockwise transfer or an OSCORE error.
		return nil
	}
	switch {
	case state == protectedtokens.Pending && !pending.answers(resp, state):
		// A notification whose observation has ended, while a request that
		// is not a registration, such as its deregistration, waits for its
		// answer: it must not take the place of that answer.
		return fmt.Errorf("%w: the observation of token %v has ended", oscore.ErrOSCORERequired, resp.Token())
	case state == protectedtokens.Pending:
	case state.Refused():
		return fmt.Errorf("%w: the protected exchange of token %v has ended", oscore.ErrOSCORERequired, resp.Token())
	case state == protectedtokens.PlaintextPending && cc.oscoreProcessor.PlaintextPolicy() != oscore.PlaintextDisabled:
		// It answers a plaintext request, unless a protected request with
		// the token has come since (see rememberOSCORERequest).
		cc.oscoreMu.Lock()
		defer cc.oscoreMu.Unlock()
		current, _ := cc.protectedTokensLocked().Get(key, time.Now())
		if _, observed := cc.oscoreObservations[key]; observed || current == protectedtokens.Pending || current.Refused() {
			return fmt.Errorf("%w: a protected request with token %v came while its plaintext request waited for an answer", oscore.ErrOSCORERequired, resp.Token())
		}
		if current == protectedtokens.PlaintextPending {
			cc.protectedTokensLocked().Remove(key)
		}
		return nil
	default:
		if cc.oscoreProcessor.PlaintextPolicy() == oscore.PlaintextDisabled {
			return fmt.Errorf("%w: no protected request with token %v to answer", oscore.ErrOSCORERequired, resp.Token())
		}
		return nil
	}
	response, err := udpPoolMessageToOSCOREMessage(resp)
	if err != nil {
		return fmt.Errorf("read separate response for OSCORE: %w", err)
	}
	// The nonce of the request may already have protected another response
	// (RFC 8613 section 7.3), so the response gets its own.
	protected, err := pending.binding.context.ProtectResponseWithPartialIV(response, pending.binding.exchange)
	if err != nil {
		return fmt.Errorf("protect OSCORE separate response: %w", err)
	}
	return cc.commitSeparateResponse(resp, protected, key, pending)
}

// commitSeparateResponse replaces resp with protected, its form protected for
// pending, and records that pending is answered, unless the token of key no
// longer allows that (see separateResponseOwnsTokenLocked).
func (cc *Conn) commitSeparateResponse(resp *pool.Message, protected message.Message, key string, pending udpPendingOSCOREResponse) error {
	// The request is answered: a later response with the token is refused,
	// unless this one makes the request an observation. Both in one step, so
	// that a concurrent notification never finds the token answered without
	// its observation.
	cc.oscoreMu.Lock()
	defer cc.oscoreMu.Unlock()
	commit, err := cc.separateResponseOwnsTokenLocked(resp, key, pending, pending.hasObserve && pending.observe == 0)
	if err != nil {
		return err
	}
	setMessagePreservingControlMessage(resp, protected)
	if !commit {
		return nil
	}
	cc.setAnsweredLocked(key, pending)
	cc.updateOSCOREObservationForResponseDataLocked(key, pending.observe, pending.hasObserve, resp, pending.binding)
	return nil
}

func (cc *Conn) protectContextQBlockResponse(resp *pool.Message) (bool, error) {
	if resp.Context() == nil {
		return false, nil
	}
	binding, ok := resp.Context().Value(udpOSCORERequestContextKey{}).(udpOSCORERequestContext)
	if !ok || !resp.HasOption(message.QBlock1) && !resp.HasOption(message.QBlock2) {
		return false, nil
	}
	response, err := udpPoolMessageToOSCOREMessage(resp)
	if err != nil {
		return true, fmt.Errorf("read Q-Block response for OSCORE: %w", err)
	}
	protected, err := binding.context.ProtectResponseWithPartialIV(response, binding.exchange)
	if err != nil {
		return true, fmt.Errorf("protect Q-Block response: %w", err)
	}
	setMessagePreservingControlMessage(resp, protected)
	return true, nil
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
	cc.expireOSCORERequestCache(now)
	cc.expireOSCOREResponseCache(now)
	cc.protectedTokensLocked().Expire(now)
	cc.oscoreMu.Unlock()
}

func (cc *Conn) expireOSCOREExchanges(now time.Time) {
	for token, exchange := range cc.oscoreExchanges {
		if !exchange.expires.IsZero() && !now.Before(exchange.expires) {
			if !cc.hasPendingOSCOREObservation(token, exchange) {
				delete(cc.oscoreExchanges, token)
			}
		}
		if exchange.cancelContext != nil && !exchange.cancelExpires.IsZero() &&
			!now.Before(exchange.cancelExpires) {
			exchange.cancelContext = nil
			exchange.cancelExchange = oscore.Exchange{}
			exchange.cancelExpires = time.Time{}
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

func (cc *Conn) expireOSCORERequestCache(now time.Time) {
	for mid, request := range cc.oscoreRequests {
		if !request.inFlight && !now.Before(request.expires) {
			delete(cc.oscoreRequests, mid)
		}
	}
}

func (cc *Conn) expireOSCOREResponseCache(now time.Time) {
	for mid, response := range cc.oscoreResponses {
		if !now.Before(response.expires) {
			delete(cc.oscoreResponses, mid)
		}
	}
}

// separateResponseOwnsTokenLocked reports whether resp, protected for
// pending outside oscoreMu, may still be sent, and whether it then changes the
// state of key as the answer of pending. registration tells whether pending is
// an Observe registration. oscoreMu must be held.
//
// Meanwhile, the request may have been answered by its handler, and the peer
// may then have reused the token for another request, whose record must stay.
// When the handler's response made the request an observation, resp is sent
// as one of its notifications: one without Observe ends the observation.
// Otherwise, unless the request was a registration, resp is its answer: the
// exchange of the request let resp be protected, so the handler's own answer
// was not, and resp is committed, which for a deregistration ends the
// observation it deregisters.
func (cc *Conn) separateResponseOwnsTokenLocked(resp *pool.Message, key string, pending udpPendingOSCOREResponse, registration bool) (bool, error) {
	current, currentPending := cc.protectedTokensLocked().Get(key, time.Now())
	if current == protectedtokens.Pending && currentPending.binding.exchange == pending.binding.exchange {
		return true, nil
	}
	if observation, observed := cc.oscoreObservations[key]; observed && observation.exchange == pending.binding.exchange {
		if !resp.HasOption(message.Observe) {
			cc.endObservationLocked(key, observation)
		}
		return false, nil
	}
	if current == protectedtokens.PlaintextPending && !registration {
		// The record of the request expired or was pushed out meanwhile, and
		// a plaintext request came with the token: resp is still the answer
		// of the protected request, but the record stays. A registration is
		// refused: its observation could not be recorded.
		return false, nil
	}
	if current != protectedtokens.Pending && !registration {
		return true, nil
	}
	return false, fmt.Errorf("%w: the protected exchange of token %v has ended", oscore.ErrOSCORERequired, resp.Token())
}
