package client

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"slices"
	"sync"
	"time"

	"github.com/plgd-dev/go-coap/v3/internal/observationidentity"
	"github.com/plgd-dev/go-coap/v3/internal/observationinstance"
	"github.com/plgd-dev/go-coap/v3/internal/oscoreorigin"
	"github.com/plgd-dev/go-coap/v3/internal/oscoreregistration"
	"github.com/plgd-dev/go-coap/v3/internal/protectedtokens"
	"github.com/plgd-dev/go-coap/v3/internal/responseadmission"
	"github.com/plgd-dev/go-coap/v3/message"
	"github.com/plgd-dev/go-coap/v3/message/codes"
	"github.com/plgd-dev/go-coap/v3/message/pool"
	coapNet "github.com/plgd-dev/go-coap/v3/net"
	"github.com/plgd-dev/go-coap/v3/net/blockwise"
	"github.com/plgd-dev/go-coap/v3/net/client"
	"github.com/plgd-dev/go-coap/v3/net/observation"
	"github.com/plgd-dev/go-coap/v3/net/oscore"
	"github.com/plgd-dev/go-coap/v3/udp/coder"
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
	// cancelDo is the mark of the Do call that sent the Observe cancellation,
	// or nil (see markDoRequest).
	cancelDo *udpDoMark
	// endedBy is the exchange of the newest Observe cancellation for which a
	// payload of a Q-Block2 response was verified, or zero. The registration
	// has ended then, so neither a late notification nor the observation, which
	// can still be active locally, keeps the exchange from expiring.
	endedBy oscore.Exchange
	// answered reports that exchange got its final response while an Observe
	// cancellation was pending: the entry is kept only for the response to
	// the cancellation, and responses are no longer verified with exchange.
	answered bool
	// owner is the observation that the exchange registers, as the
	// observation handler knows it, or nil.
	owner any
	// errorAnswered reports that an unprotected error response, which leaves
	// the exchange in place, was accepted for the exchange.
	errorAnswered bool
	// registration identifies the Observe registration that exchange belongs
	// to: exchange is that of the registration itself, or of a block-wise
	// continuation of a response to it. It is nil for any other request. A
	// response verified with exchange, and not with cancelExchange, answers
	// the registration (see observationinstance.WithRegistrationAnswer).
	registration *udpOSCORERegistration
}

// udpOSCORERegistration identifies an Observe registration by its address, so
// it must not be of size zero.
type udpOSCORERegistration struct{ _ byte }

// oscoreRegistrationContextKey is the key of the *udpOSCORERegistration that a
// response answers, in the context of the response.
type oscoreRegistrationContextKey struct{}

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

// withoutCancellation returns e without its Observe cancellation.
func (e udpOSCOREExchange) withoutCancellation() udpOSCOREExchange {
	e.cancelContext = nil
	e.cancelExchange = oscore.Exchange{}
	e.cancelExpires = time.Time{}
	e.cancelDo = nil
	return e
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

type udpOSCORERequestContextKey struct{}

// udpPlaintextRequestContextKey is the key of a plaintext request in its context:
// a udpOSCORERequestContext without context and exchange.
type udpPlaintextRequestContextKey struct{}

type udpOSCORERequestContext struct {
	context  *oscore.Context
	exchange oscore.Exchange
	options  message.Options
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

type udpOSCORERequest struct {
	digest   [sha256.Size]byte
	expires  time.Time
	inFlight bool
	// acknowledged is set once an Empty ACK to the request was cached, so
	// that a retransmission is acknowledged also after the cache evicted it.
	acknowledged bool
	// silent is set for a rejected request that stays recorded without a
	// cached response, so that a copy of it is ignored instead of answered
	// from the response cache, which can hold a response that another
	// exchange left under the same Message ID.
	silent bool
	// response is the digest of the response cached for a rejected request,
	// when hasResponse is set. A copy of the request gets the cached
	// response only while it is that one, not one that another exchange
	// stored under the same Message ID after the cache dropped it.
	response    [sha256.Size]byte
	hasResponse bool
	// hookResponse is set when the cached response is one that an
	// IncomingRequestHook attached to its error, which a request that may
	// have been sent to a group does not get.
	hookResponse bool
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

// oscoreVerifiedExchangeContextKey holds the oscore.Exchange that a protected
// response was verified for.
type oscoreVerifiedExchangeContextKey struct{}

// oscoreProtectedExchangeContextKey holds the oscore.Exchange that a request
// sent on the wire was protected with. Do reads it only from a request that
// Outer Blockwise protected before Do registered the response handler of its
// token (see outerBlockwiseExchange).
type oscoreProtectedExchangeContextKey struct{}

// udpOSCOREResponseOwner is what the Do that holds the response handler of
// a token learns about how the requests with the token were sent while it
// holds it: the exchanges they were protected with. A plaintext request adds
// none, so a Do that sent only plaintext requests accepts no verified
// response, and a plaintext request with the token that another caller
// writes once Do's exchange is answered does not make Do drop its own
// response. Besides the request of Do, these are the blocks of a block-wise
// transfer that the receive path sends with the token. Its response
// handler is bound to it, not to the token, so that a handler found before
// Do ended does not read the record of a later Do with the token; ended is
// set once Do no longer reads responses.
type udpOSCOREResponseOwner struct {
	mu        sync.Mutex
	exchanges []oscore.Exchange
	ended     bool
	// do is the mark of the Do call whose request the owner's Do sends, if
	// any (see markDoRequest).
	do *udpDoMark
}

// udpDoMark marks the requests of one Do call: the request itself and the
// blocks that block-wise transfer sends from a copy of it, whose contexts
// derive from its context.
type udpDoMark struct {
	// Distinct marks must not compare equal, as pointers to zero-sized
	// values may.
	_ byte
}

type udpDoMarkContextKey struct{}

// doMarkContext is a context with the mark of a Do call. A later Do with
// the same request replaces it instead of adding another layer, unless the
// caller has wrapped the context of the request since: then the new mark is
// a layer over it, and the nearest mark wins.
type doMarkContext struct {
	context.Context
	mark *udpDoMark
}

func (c *doMarkContext) Value(key any) any {
	if key == (udpDoMarkContextKey{}) {
		return c.mark
	}
	return c.Context.Value(key)
}

// markDoRequest puts a new mark in the context of req. The context is not
// restored when Do returns: block-wise transfer may still read it then, and
// a later Do with req puts its own mark over this one.
func markDoRequest(req *pool.Message) {
	ctx := req.Context()
	if ctx == nil {
		ctx = context.Background()
	}
	if marked, ok := ctx.(*doMarkContext); ok {
		ctx = marked.Context
	}
	req.SetContext(&doMarkContext{Context: ctx, mark: &udpDoMark{}})
}

// doMarkOf returns the mark of the Do call req belongs to, or nil.
func doMarkOf(req *pool.Message) *udpDoMark {
	if req.Context() == nil {
		return nil
	}
	mark, _ := req.Context().Value(udpDoMarkContextKey{}).(*udpDoMark)
	return mark
}

// newResponseOwner returns the record of the Do sending req, which starts
// with the exchange Outer Blockwise protected req with, if any.
func newResponseOwner(req *pool.Message) *udpOSCOREResponseOwner {
	owner := &udpOSCOREResponseOwner{do: doMarkOf(req)}
	if exchange, ok := outerBlockwiseExchange(req); ok {
		owner.exchanges = append(owner.exchanges, exchange)
	}
	return owner
}

// markOwnResponseHandler records that req is sent by Do, which has
// registered the response handler of its token bound to owner, until the
// returned function is called, which also ends owner. Registering it fails
// while another handler holds the token, so the handler that is found then
// is the request's own. The request itself is not changed: block-wise
// transfer still reads its context after Do returns.
func (cc *Conn) markOwnResponseHandler(req *pool.Message, owner *udpOSCOREResponseOwner) func() {
	cc.oscoreOwnResponseHandlers.Store(req, struct{}{})
	// A request without a token has its record under "": only one
	// tokenless response handler is registered at a time.
	key := string(req.Token())
	cc.oscoreResponseOwners.Store(key, owner)
	return func() {
		owner.mu.Lock()
		owner.ended = true
		owner.mu.Unlock()
		cc.oscoreOwnResponseHandlers.Delete(req)
		cc.oscoreResponseOwners.CompareAndDelete(key, owner)
	}
}

// outerBlockwiseExchange returns the exchange that Outer Blockwise protected
// req with before Do registered the response handler of its token. The
// exchange of any other request, such as one whose context derives from a
// wire request, is not taken, so that a record starts only with the exchange
// of the transfer the request belongs to.
func outerBlockwiseExchange(req *pool.Message) (oscore.Exchange, bool) {
	ctx := req.Context()
	if ctx == nil {
		return oscore.Exchange{}, false
	}
	if outerBlockwise, _ := ctx.Value(oscoreOuterBlockwiseContextKey{}).(bool); !outerBlockwise {
		return oscore.Exchange{}, false
	}
	exchange, ok := ctx.Value(oscoreProtectedExchangeContextKey{}).(oscore.Exchange)
	return exchange, ok
}

// withProtectedExchange returns ctx with the exchange a request sent on the
// wire was protected with (see oscoreProtectedExchangeContextKey).
func withProtectedExchange(ctx context.Context, exchange oscore.Exchange) context.Context {
	if ctx == nil {
		return nil
	}
	return context.WithValue(ctx, oscoreProtectedExchangeContextKey{}, exchange)
}

// responseOwner returns what the Do that holds the response handler of
// token has recorded about how the requests with it were sent.
func (cc *Conn) responseOwner(token message.Token) (*udpOSCOREResponseOwner, bool) {
	value, ok := cc.oscoreResponseOwners.Load(string(token))
	if !ok {
		return nil, false
	}
	owner, ok := value.(*udpOSCOREResponseOwner)
	return owner, ok
}

// recordOwnRequestProtection records, for the Do that holds the response
// handler of the token of req, that req was protected with exchange, when
// req belongs to that Do: it is the Do's own request (see
// markOwnResponseHandler), it carries the mark of the Do call (see
// markDoRequest), as the Block1 blocks that the receive path sends from the
// stored request do, or it continues a response that was verified for an
// exchange the Do already records, as Block2 continuations do. Another request with the token, such as
// one an application writes with WriteMessage while the Do waits, is not
// recorded, so its response is not taken for the Do's. A plaintext request,
// whose context is nil, is not recorded.
func (cc *Conn) recordOwnRequestProtection(req *pool.Message, context *oscore.Context, exchange oscore.Exchange) {
	if context == nil {
		return
	}
	owner, ok := cc.responseOwner(req.Token())
	if !ok {
		return
	}
	own := cc.hasOwnResponseHandler(req)
	owner.mu.Lock()
	defer owner.mu.Unlock()
	if !own && (owner.do == nil || doMarkOf(req) != owner.do) && !continuesOwnExchange(req, owner.exchanges) {
		return
	}
	owner.exchanges = append(owner.exchanges, exchange)
}

// continuesOwnExchange reports whether req was made from a response that
// was verified for one of exchanges.
func continuesOwnExchange(req *pool.Message, exchanges []oscore.Exchange) bool {
	if req.Context() == nil {
		return false
	}
	verified, ok := req.Context().Value(oscoreVerifiedExchangeContextKey{}).(oscore.Exchange)
	return ok && slices.Contains(exchanges, verified)
}

// answersOwnRequest reports whether resp, which the response handler bound
// to owner received, answers a request of the Do that owner records.
// The handler of a token is looked up after a protected response was
// verified for the exchange of an earlier request with the token, which may
// be over by then, and a later Do with the token may have registered its
// handler in between. A verified response answers only a request that was
// protected with that exchange; before the Do has sent any, or once it has
// ended, it answers none.
func (cc *Conn) answersOwnRequest(owner *udpOSCOREResponseOwner, resp *pool.Message) bool {
	if resp.Context() == nil {
		return true
	}
	verified, ok := resp.Context().Value(oscoreVerifiedExchangeContextKey{}).(oscore.Exchange)
	if !ok {
		return true
	}
	owner.mu.Lock()
	defer owner.mu.Unlock()
	answers := !owner.ended && slices.Contains(owner.exchanges, verified)
	if !answers && cc.debug != nil {
		// TestLateNotificationWhenDeregistrationStartsDuringCheck matches
		// the start of this text.
		cc.debugf("udp do: not accepted a verified response to an earlier request: code=%v mid=%d token=%x",
			resp.Code(), resp.MessageID(), resp.Token())
	}
	return answers
}

// dropsResponseToEarlierRequest reports whether rm is a verified response
// that the Do holding the response handler of its token does not accept (see
// answersOwnRequest). The receive path checks it before the lookup that
// consumes the handler, so that the handler stays registered for the Do's
// own response; the handler checks it again (see
// client.RegisterAcceptingResponseHandler) in case a later Do with the token
// registered its handler before publishing its record.
func (cc *Conn) dropsResponseToEarlierRequest(rm *pool.Message) bool {
	if rm.Context() == nil {
		return false
	}
	if _, ok := rm.Context().Value(oscoreVerifiedExchangeContextKey{}).(oscore.Exchange); !ok {
		return false
	}
	owner, ok := cc.responseOwner(rm.Token())
	return ok && !cc.answersOwnRequest(owner, rm)
}

func (cc *Conn) hasOwnResponseHandler(req *pool.Message) bool {
	_, ok := cc.oscoreOwnResponseHandlers.Load(req)
	return ok
}

func isOSCOREResponseAlreadyProcessed(resp *pool.Message) bool {
	if resp.Context() == nil {
		return false
	}
	processed, _ := resp.Context().Value(oscoreResponseAlreadyProcessedContextKey{}).(bool)
	return processed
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
	// Any other code is protected as a request: a message whose code has a
	// reserved class, which OSCORE does not protect, fails rather than being
	// sent in plaintext.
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
	// A request held back while another one carries the EDHOC message_3 of
	// the context waits as long as the request may (RFC 9668, Section 3.2.1).
	protected, context, exchange, err := cc.oscoreProcessor.ProtectRequestWithContextWhenReady(req.Context(), original, oscore.EDHOCMessage3Wait{
		Done:       cc.Context().Done(),
		BeforeWait: cc.handOffBeforeWait,
		CheckContext: func(selected *oscore.Context) error {
			return cc.validateQBlockObserveContext(req, selected)
		},
	})
	if err != nil {
		return nil, nil, err
	}
	if context == nil {
		finishSupersede, supersedeErr := cc.supersedeOSCOREExchanges(oscore.ExchangeTrackerKey(req.Token()), cc.hasOwnResponseHandler(req))
		if supersedeErr != nil {
			return nil, nil, supersedeErr
		}
		cc.recordOwnRequestProtection(req, nil, exchange)
		// Send a copy so that transport state, such as the outer blockwise
		// flag, is never set on the caller's message.
		wireRequest := cc.AcquireMessage(req.Context())
		wireRequest.SetMessage(protected)
		wireRequest.SetControlMessage(req.ControlMessage())
		return wireRequest, func(sent bool) {
			finishSupersede(sent)
			cc.ReleaseMessage(wireRequest)
		}, nil
	}
	cleanupExchange, err := cc.trackOSCOREExchange(req, context, exchange)
	if err != nil {
		exchange.Unsent()
		return nil, nil, err
	}
	// Requests held back until a request that carries EDHOC message_3 is
	// answered wait no longer than it can be: until its context ends, the
	// connection closes, its Do returns (abandonEDHOCMessage3) or its
	// exchange expires, also once its exchange was released while it is sent
	// (see expireOSCOREExchanges).
	exchange.AbandonWhenDone(req.Context())
	cc.trackEDHOCMessage3Carrier(req.Token(), exchange)
	exchange.AbandonWhenDone(cc.Context())
	cc.recordOwnRequestProtection(req, context, exchange)
	wireRequest := cc.AcquireMessage(withProtectedExchange(req.Context(), exchange))
	wireRequest.SetMessage(protected)
	wireRequest.SetControlMessage(req.ControlMessage())
	// req may be released before finish runs.
	token := message.Token(oscore.ExchangeTrackerKey(req.Token()))
	finish := func(sent bool) {
		cleanupExchange(sent)
		if !sent {
			if cc.beforeOSCORERequestUnsent != nil {
				cc.beforeOSCORERequestUnsent(exchange)
			}
			exchange.Unsent()
		}
		// The carrier stays marked as being sent until Unsent ran: a release
		// meanwhile would let held requests go before message_3 is given
		// back.
		cc.endOSCORECarrierWrite(token, exchange, sent)
		if !sent {
			cc.forgetEDHOCMessage3Carrier(token, exchange)
		}
		cc.ReleaseMessage(wireRequest)
	}
	return wireRequest, finish, nil
}

// udpOSCOREPlaintextSupersede is the OSCORE state of a token that plaintext
// requests with the token dropped, kept until the last of them finishes.
type udpOSCOREPlaintextSupersede struct {
	exchange     udpOSCOREExchange
	hadExchange  bool
	requirements map[oscore.Exchange]time.Time
	// unfinished counts the plaintext requests that have not finished.
	unfinished int
	// sent is set once one of them was sent.
	sent bool
}

// supersedeOSCOREExchanges drops the OSCORE state that earlier protected
// requests with token key left, such as one completed by an unprotected
// error response, when a plaintext request reuses the token, so that the
// plaintext response is not required to be protected and a late protected
// response to an earlier request is not accepted. A token is not reused while
// a request with it is outstanding (RFC 7252, Section 5.3.1): when a protected
// request with the token is still being sent or awaits its response, or an
// observation with it is active, ErrTokenInUse is returned and the state is
// kept. The state is dropped before the send, so that the plaintext response
// cannot arrive first. The returned function is called once the plaintext
// request is sent or not. When the last of the plaintext requests that
// dropped the state finishes and none of them was sent, the state is
// restored, so that a late protected response to the earlier request can
// still be verified, unless a protected request with the token has
// installed state since.
// ownHandler reports that the response handler of the token is the
// plaintext request's own (see markOwnResponseHandler).
func (cc *Conn) supersedeOSCOREExchanges(key string, ownHandler bool) (func(sent bool), error) {
	cc.oscoreMu.Lock()
	defer cc.oscoreMu.Unlock()
	current, hadExchange := cc.oscoreExchanges[key]
	if hadExchange {
		if cc.isOSCOREExchangeOutstanding(key, current, time.Now(), ownHandler) {
			return nil, oscore.ErrTokenInUse
		}
		delete(cc.oscoreExchanges, key)
		cc.releaseEDHOCMessage3CarriersLocked(key, current.exchange, current.cancelExchange)
	} else if cc.oscoreRequiredResponses.HasToken(key) && cc.hasOSCOREClientResponseConsumer(key, ownHandler) {
		// The requirement outlived its exchange, which expired, because a
		// consumer of the response is still waiting (see
		// expireOSCORERequiredResponses).
		return nil, oscore.ErrTokenInUse
	}
	requirements := cc.oscoreRequiredResponses[key]
	cc.oscoreRequiredResponses.RemoveToken(key)
	if cc.oscorePlaintextSupersedes == nil {
		cc.oscorePlaintextSupersedes = make(map[string]*udpOSCOREPlaintextSupersede)
	}
	dropped := cc.oscorePlaintextSupersedes[key]
	if dropped == nil {
		dropped = &udpOSCOREPlaintextSupersede{}
		cc.oscorePlaintextSupersedes[key] = dropped
	}
	if hadExchange || len(requirements) > 0 {
		// State left since an earlier plaintext request dropped it, such
		// as a requirement that outlived its exchange.
		dropped.exchange, dropped.hadExchange, dropped.requirements = current, hadExchange, requirements
	}
	dropped.unfinished++
	return func(sent bool) { cc.finishPlaintextSupersede(key, dropped, sent) }, nil
}

// finishPlaintextSupersede ends one of the plaintext requests that dropped
// the OSCORE state of token key into dropped, and restores the state once
// the last of them has finished and none was sent.
func (cc *Conn) finishPlaintextSupersede(key string, dropped *udpOSCOREPlaintextSupersede, sent bool) {
	cc.oscoreMu.Lock()
	defer cc.oscoreMu.Unlock()
	if cc.oscorePlaintextSupersedes[key] != dropped {
		// A protected request with the token installed state since.
		return
	}
	dropped.unfinished--
	dropped.sent = dropped.sent || sent
	if dropped.unfinished > 0 {
		return
	}
	delete(cc.oscorePlaintextSupersedes, key)
	if dropped.sent {
		// A plaintext request with the token was sent: its response must
		// not be required to be protected.
		return
	}
	if _, ok := cc.oscoreExchanges[key]; ok || cc.oscoreRequiredResponses.HasToken(key) {
		return
	}
	if dropped.hadExchange {
		cc.oscoreExchanges[key] = dropped.exchange
	}
	if len(dropped.requirements) > 0 {
		cc.oscoreRequiredResponses[key] = dropped.requirements
	}
}

// hasOSCOREClientResponseConsumer reports whether a response to a request
// this side sent with token key still has a consumer: a response handler of
// the token or an observation with it. Unlike hasOSCOREResponseConsumer, the
// observations that the peer registered with this side are not counted, as
// their tokens are the peer's. With ownHandler, the response handler of the
// token belongs to the request being sent, so it is not counted.
func (cc *Conn) hasOSCOREClientResponseConsumer(key string, ownHandler bool) bool {
	if !ownHandler {
		if _, ok := cc.tokenHandlerContainer.Load(key); ok {
			return true
		}
		if key == "" {
			if _, ok := cc.tokenlessHandler.Load(false); ok {
				return true
			}
		}
	}
	if cc.observationHandler == nil {
		return false
	}
	_, ok := cc.observationHandler.GetObservationByToken(message.Token(key))
	return ok
}

// isOSCORECancellationOutstanding reports whether the response to the Observe
// cancellation of exchange, which only that cancellation keeps as its request
// is answered, is still awaited: while the Do that sent the cancellation waits
// for it, and without a Do until the cancellation expires.
func (cc *Conn) isOSCORECancellationOutstanding(key string, exchange udpOSCOREExchange, now time.Time, ownHandler bool) bool {
	pending := exchange.pendingCancellation(now)
	if pending && exchange.cancelDo == nil {
		return true
	}
	return (pending || cc.oscoreRequiredResponses.HasToken(key)) && cc.hasOSCOREClientResponseConsumer(key, ownHandler)
}

// isOSCOREExchangeOutstanding reports whether exchange, the OSCORE exchange
// with key, still belongs to a request in progress: a request with the token
// is still being sent, the observation of the exchange has received a
// notification and is active, or the exchange has not expired and has not
// been answered, or has expired while a consumer of its response still
// waits. A protected response that ends the exchange removes it, and
// an accepted unprotected error response marks it answered. A registration
// answered so is not kept for its observation: the error ends it, unless a
// notification has already made it active.
func (cc *Conn) isOSCOREExchangeOutstanding(key string, exchange udpOSCOREExchange, now time.Time, ownHandler bool) bool {
	for record := exchange.record; record != nil; record = record.previous {
		if record.state == udpOSCOREExchangePending {
			return true
		}
	}
	if exchange.answered {
		return cc.isOSCORECancellationOutstanding(key, exchange, now, ownHandler)
	}
	if exchange.observe && exchange.expires.IsZero() && cc.isOSCOREObservationExchangeActive(key, exchange) {
		return true
	}
	if exchange.errorAnswered {
		// An accepted unprotected error answers the request only once its
		// consumer takes it: one that drops it, such as a RequestMonitor or a
		// Q-Block2 transfer that already has a body, still waits.
		return cc.hasOSCOREClientResponseConsumer(key, ownHandler)
	}
	// An expired exchange is still in progress while a consumer of its
	// response waits, as its requirement then outlives it (see
	// expireOSCORERequiredResponses).
	return exchange.expires.IsZero() || now.Before(exchange.expires) ||
		cc.hasPendingOSCOREObservation(key, exchange) ||
		cc.oscoreRequiredResponses.HasToken(key) && cc.hasOSCOREClientResponseConsumer(key, ownHandler)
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

// hasPendingOSCOREObservation reports whether an observation with token keeps
// exchange, the OSCORE exchange with token, past its expiry. None does once the
// peer answered the cancellation of the registration (see endedBy).
func (cc *Conn) hasPendingOSCOREObservation(token string, exchange udpOSCOREExchange) bool {
	if !exchange.observe || exchange.endedBy != (oscore.Exchange{}) || cc.observationHandler == nil {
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
	previousRecord, previousCount, pruned := pruneOSCOREExchangeRecords(previousRecord, time.Now())
	hadPrevious = previousRecord != nil
	if previousCount >= maxOSCOREExchangeRecordsPerToken {
		// Nothing was pruned: a chain holds at most the limit of
		// records, so it reaches the limit only with none dropped.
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
	if hadPrevious {
		next = withOSCORECancellation(req, next, previous)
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
	cc.startOSCORECarrierWriteLocked(key, exchange, expires)
	cc.oscoreRequiredResponses.Add(key, exchange, time.Time{})
	// The plaintext requests with the token that are not finished yet must
	// not restore the state this request replaces, even once this
	// request's own state is gone (see supersedeOSCOREExchanges).
	delete(cc.oscorePlaintextSupersedes, key)
	cc.releaseDroppedEDHOCMessage3CarriersLocked(key, pruned...)
	// The deregistration of owner must use the context of its registration.
	registrationSettled := oscoreregistration.Protected(owner, context)
	cc.oscoreMu.Unlock()
	return func(sent bool) {
		registrationSettled(sent)
		cc.finishOSCOREExchange(key, record, sent)
	}, nil
}

// withOSCORECancellation returns next, the entry that req, a protected request,
// publishes over previous, with the Observe cancellation it keeps. An Observe
// cancellation of a registration is attached to it. The continuation of the
// final response to a registration keeps the cancellation pending beside it:
// the response to the cancellation, which its Do waits for, must still be
// verified.
func withOSCORECancellation(req *pool.Message, next, previous udpOSCOREExchange) udpOSCOREExchange {
	observe, err := req.Options().Observe()
	switch {
	case err == nil && observe == 1 && previous.observe:
		attached := previous
		attached.cancelContext = next.context
		attached.cancelExchange = next.exchange
		attached.cancelExpires = next.expires
		attached.cancelDo = doMarkOf(req)
		attached.errorAnswered = false
		if !attached.expires.IsZero() && attached.expires.Before(next.expires) {
			// The entry lasts as long as the response may take.
			attached.expires = next.expires
		}
		return attached
	case err != nil && next.registration != nil && previous.pendingCancellation(time.Now()):
		next.cancelContext = previous.cancelContext
		next.cancelExchange = previous.cancelExchange
		next.cancelExpires = previous.cancelExpires
		next.cancelDo = previous.cancelDo
		next.endedBy = previous.endedBy
	}
	return next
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

// pruneOSCOREExchangeRecords unlinks the records that failed or expired from
// the chain that starts at record, and returns the remaining chain, its
// length and the records it dropped.
func pruneOSCOREExchangeRecords(
	record *udpOSCOREExchangeRecord,
	now time.Time,
) (*udpOSCOREExchangeRecord, int, []*udpOSCOREExchangeRecord) {
	var head, tail *udpOSCOREExchangeRecord
	var dropped []*udpOSCOREExchangeRecord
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
		} else {
			dropped = append(dropped, current)
		}
		current = next
	}
	if tail != nil {
		tail.previous = nil
	}
	return head, count, dropped
}

// markOSCOREExchangeSentLocked marks the pending record with key as sent and
// drops the records that it superseded. It is called with oscoreMu held.
func (cc *Conn) markOSCOREExchangeSentLocked(key string, record *udpOSCOREExchangeRecord) {
	if record.state != udpOSCOREExchangePending {
		return
	}
	previous := record.previous
	record.state = udpOSCOREExchangeSent
	record.previous = nil
	for previous != nil {
		cc.removeUnreachableOSCORERequirement(key, previous)
		// A record superseded so, such as that of a request answered with an
		// unprotected error whose token a protected request reused, is gone
		// with no delete of its exchange.
		cc.releaseDroppedEDHOCMessage3CarriersLocked(key, previous)
		previous = previous.previous
	}
	cc.removeUnreachableOSCORERequirement(key, record)
}

func (cc *Conn) finishOSCOREExchange(key string, record *udpOSCOREExchangeRecord, sent bool) {
	cc.oscoreMu.Lock()
	defer cc.oscoreMu.Unlock()
	if sent {
		cc.markOSCOREExchangeSentLocked(key, record)
		return
	}
	record.state = udpOSCOREExchangeFailed
	current, exists := cc.oscoreExchanges[key]
	if !exists || current.record != record {
		cc.oscoreRequiredResponses.Remove(key, record.requestExchange)
		if exists && current.cancelExchange == record.requestExchange {
			// The continuation that replaced the record of the cancellation
			// kept it pending, but it was not sent.
			cc.dropOSCORECancellationLocked(key, current)
		}
		// The records this one superseded are dropped with it, such as
		// when its entry expired and was removed before it failed, unless
		// the entry with key still reaches them.
		for previous := record.previous; previous != nil; previous = previous.previous {
			cc.releaseDroppedEDHOCMessage3CarriersLocked(key, previous)
		}
		return
	}
	cc.oscoreRequiredResponses.Remove(key, record.requestExchange)
	previous := record.previous
	now := time.Now()
	var skipped []*udpOSCOREExchangeRecord
	for previous != nil && !restorableOSCOREExchangeRecord(previous, now) {
		skipped = append(skipped, previous)
		previous = previous.previous
	}
	if previous == nil {
		delete(cc.oscoreExchanges, key)
	} else {
		cc.oscoreExchanges[key] = previous.exchange
	}
	cc.releaseDroppedEDHOCMessage3CarriersLocked(key, skipped...)
}

// releaseDroppedEDHOCMessage3CarriersLocked is called with oscoreMu held for
// records with key that were dropped from the chain of the exchange without a
// delete of it, so that no response is handled for them any more: the
// exchanges of each record that no response can still reach (see
// isOSCOREExchangeReachableLocked) are released as by
// releaseEDHOCMessage3CarriersLocked.
func (cc *Conn) releaseDroppedEDHOCMessage3CarriersLocked(key string, records ...*udpOSCOREExchangeRecord) {
	for _, record := range records {
		for _, exchange := range [...]oscore.Exchange{
			record.requestExchange, record.exchange.exchange, record.exchange.cancelExchange,
		} {
			if !cc.isOSCOREExchangeReachableLocked(key, exchange) {
				cc.releaseEDHOCMessage3CarriersLocked(key, exchange)
			}
		}
	}
}

// isOSCOREExchangeReachableLocked reports whether a response with key can
// still reach exchange: when it is the exchange, or the Observe cancellation,
// of the entry with key or of a record in its chain. An Observe cancellation
// keeps the registration it cancels.
func (cc *Conn) isOSCOREExchangeReachableLocked(key string, exchange oscore.Exchange) bool {
	current, exists := cc.oscoreExchanges[key]
	if !exists {
		return false
	}
	if current.exchange == exchange || current.cancelExchange == exchange {
		return true
	}
	for record := current.record; record != nil; record = record.previous {
		if record.requestExchange == exchange || record.exchange.exchange == exchange ||
			record.exchange.cancelExchange == exchange {
			return true
		}
	}
	return false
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
		err := cc.acceptUnprotectedResponse(resp, exchange, ok)
		if cc.debug != nil {
			cc.debugf("udp oscore: unprotected response: code=%v type=%v mid=%d token=%x exchange=%v err=%v",
				resp.Code(), resp.Type(), resp.MessageID(), resp.Token(), ok, err)
		}
		return err
	}
	if !ok {
		if cc.debug != nil {
			cc.debugf("udp oscore: protected response without exchange: code=%v type=%v mid=%d token=%x",
				resp.Code(), resp.Type(), resp.MessageID(), resp.Token())
		}
		return oscore.ErrNoSecurityContext
	}
	outer, err := udpPoolMessageToOSCOREMessage(resp)
	if err != nil {
		return fmt.Errorf("read OSCORE response: %w", err)
	}
	plaintext, usedCancelExchange, err := cc.unprotectResponseWithExchange(outer, exchange)
	if cc.debug != nil {
		cc.debugf("udp oscore: protected response: code=%v type=%v mid=%d token=%x err=%v",
			resp.Code(), resp.Type(), resp.MessageID(), resp.Token(), err)
	}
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
	verified := exchange.exchange
	if usedCancelExchange {
		verified = exchange.cancelExchange
	}
	setMessagePreservingControlMessage(resp, plaintext)
	registration := exchange.registration
	if usedCancelExchange {
		registration = nil
	}
	resp.SetContext(contextOfVerifiedOSCOREResponse(resp.Context(), verified, registration))
	return nil
}

// contextOfVerifiedOSCOREResponse returns ctx, of a response that verified,
// marked so, and as an answer to registration unless that is nil.
func contextOfVerifiedOSCOREResponse(ctx context.Context, verified oscore.Exchange, registration *udpOSCORERegistration) context.Context {
	ctx = context.WithValue(ctx, oscoreResponseAlreadyProcessedContextKey{}, true)
	ctx = context.WithValue(ctx, oscoreVerifiedExchangeContextKey{}, verified)
	if registration == nil {
		return ctx
	}
	return context.WithValue(observationinstance.WithRegistrationAnswer(ctx), oscoreRegistrationContextKey{}, registration)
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
	if oscore.IsUnprotectedProcessingError(resp.Context()) {
		// Accepted already: with Outer Block-wise the response passes here
		// again once reassembled, and the context it ended is gone by then.
		return nil
	}
	// An EDHOC error message or a 5.xx ends a session context whose EDHOC
	// message_3 the request carried, also that of an Observe cancellation.
	ended := endsEDHOCSession(exchange.exchange, exchange.cancelExchange, resp.Code(), resp.Options())
	if exchange.proxied && oscore.IsUnprotectedProxyErrorCode(resp.Code()) {
		cc.markOSCOREExchangeErrorAnswered(oscore.ExchangeTrackerKey(resp.Token()), exchange.exchange)
		resp.SetContext(oscore.ContextWithUnprotectedProxyError(resp.Context()))
		return nil
	}
	if ended || oscore.IsUnprotectedProcessingErrorCode(resp.Code()) {
		// A response that ended the context, such as a 5.00 with an EDHOC
		// error message, answers the request: no protected one can follow.
		cc.markOSCOREExchangeErrorAnswered(oscore.ExchangeTrackerKey(resp.Token()), exchange.exchange)
		resp.SetContext(oscore.ContextWithUnprotectedProcessingError(resp.Context()))
		return nil
	}
	return oscore.ErrOSCORERequired
}

// endsEDHOCSession passes code and options, of an unprotected response, to
// the exchange of the request and to that of its Observe cancellation, either
// of which may have carried the EDHOC message_3 of its context, and reports
// whether that ended the context (see oscore.Exchange.UnprotectedResponse).
func endsEDHOCSession(exchange, cancelExchange oscore.Exchange, code codes.Code, options message.Options) bool {
	ended := exchange.UnprotectedResponse(code, options)
	return cancelExchange.UnprotectedResponse(code, options) || ended
}

// markOSCOREExchangeErrorAnswered records that the exchange with key, when it is
// still exchange, was answered with an unprotected error response. The
// exchange is kept, so that a late protected response can still be verified,
// but a plaintext request may then reuse its token.
func (cc *Conn) markOSCOREExchangeErrorAnswered(key string, exchange oscore.Exchange) {
	cc.oscoreMu.Lock()
	defer cc.oscoreMu.Unlock()
	current, ok := cc.oscoreExchanges[key]
	if !ok || current.exchange != exchange {
		return
	}
	current.errorAnswered = true
	cc.storeOSCOREExchangeLocked(key, current)
}

func (cc *Conn) oscoreExchangeForResponse(key string) (udpOSCOREExchange, bool) {
	cc.oscoreMu.Lock()
	exchange, ok := cc.oscoreExchanges[key]
	if ok && exchange.expired(time.Now()) && !cc.hasPendingOSCOREObservation(key, exchange) {
		delete(cc.oscoreExchanges, key)
		cc.releaseEDHOCMessage3CarriersLocked(key, exchange.exchange, exchange.cancelExchange)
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
	var plaintext message.Message
	err := errOSCOREExchangeAnswered
	if !exchange.answered {
		plaintext, err = cc.oscoreProcessor.UnprotectResponse(outer, exchange.context, exchange.exchange)
	}
	usedCancelExchange := false
	if err != nil && exchange.pendingCancellation(time.Now()) {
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
	// The entry must still have the exchange that verified the response. For
	// the cancellation, a continuation of the final response to the
	// registration may have replaced the other exchange of the entry since
	// (see trackOSCOREExchange).
	verified, exchangeOf := exchange.exchange, func(current udpOSCOREExchange) oscore.Exchange { return current.exchange }
	if usedCancelExchange {
		verified, exchangeOf = exchange.cancelExchange, func(current udpOSCOREExchange) oscore.Exchange { return current.cancelExchange }
	}
	current, err := cc.oscoreExchanges.Match(key, verified, exchangeOf)
	if err != nil {
		return err
	}
	if !usedCancelExchange && hasObserve && current.endedBy == (oscore.Exchange{}) && cc.isOSCOREObservationExchangeActive(key, current) {
		current.expires = time.Time{}
	}
	final := !usedCancelExchange && isFinalOSCOREResponse(current, hasObserve, options)
	if final && current.pendingCancellation(time.Now()) {
		// The final response of the exchange: the entry stays for the
		// response to the pending Observe cancellation, which must still be
		// verified, together with its requirement.
		cc.releaseEDHOCMessage3CarriersLocked(key, current.exchange)
		cc.markOSCOREExchangeAnsweredLocked(key, current)
		return nil
	}
	// The payloads of a Q-Block2 body can arrive in any order, so the one with
	// the last block does not end the response to a cancellation: the exchange
	// is kept until the Do of the cancellation has the whole body (see
	// releaseAnsweredOSCORECancellation), or until it expires.
	if final || usedCancelExchange && !options.HasOption(message.QBlock2) {
		cc.deleteAnsweredOSCOREExchangeLocked(key, current, usedCancelExchange)
		return nil
	}
	if usedCancelExchange {
		current.endedBy = current.cancelExchange
		if current.expires.IsZero() {
			current.expires = current.cancelExpires
		}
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

// dropOSCORECancellationLocked is called with oscoreMu held: it ends the
// Observe cancellation of current, the entry with key, and removes the entry
// when only the cancellation kept it.
func (cc *Conn) dropOSCORECancellationLocked(key string, current udpOSCOREExchange) {
	if current.answered {
		delete(cc.oscoreExchanges, key)
		return
	}
	// Also in the records that a failed write would restore, so that none
	// brings the cancellation back.
	for record := current.record; record != nil; record = record.previous {
		if record.exchange.cancelExchange == current.cancelExchange {
			record.exchange = record.exchange.withoutCancellation()
		}
	}
	cc.storeOSCOREExchangeLocked(key, current.withoutCancellation())
}

// deleteAnsweredOSCOREExchangeLocked is called with oscoreMu held: it removes
// current, the entry with key, once its request is answered, with the Observe
// cancellation when that is what was answered.
func (cc *Conn) deleteAnsweredOSCOREExchangeLocked(key string, current udpOSCOREExchange, canceled bool) {
	delete(cc.oscoreExchanges, key)
	cc.releaseEDHOCMessage3CarriersLocked(key, current.exchange, current.cancelExchange)
	cc.oscoreRequiredResponses.Remove(key, current.exchange)
	if canceled {
		cc.oscoreRequiredResponses.Remove(key, current.cancelExchange)
	}
}

// releaseAnsweredOSCORECancellation releases the exchange of req, an Observe
// cancellation whose Do received the whole Q-Block2 response, and that of the
// registration it ended. The exchange of a request that got no such response is
// left alone, and so is that of a later cancellation with the token, which the
// route of the Do no longer kept from being sent.
func (cc *Conn) releaseAnsweredOSCORECancellation(req *pool.Message) {
	key := oscore.ExchangeTrackerKey(req.Token())
	cc.oscoreMu.Lock()
	defer cc.oscoreMu.Unlock()
	if current, ok := cc.oscoreExchanges[key]; ok && current.cancelDo == doMarkOf(req) &&
		current.endedBy != (oscore.Exchange{}) && current.endedBy == current.cancelExchange {
		cc.deleteAnsweredOSCOREExchangeLocked(key, current, true)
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

// debugOSCORERequestf reports how an incoming OSCORE request is processed,
// after its code, type, Message ID and token.
func (cc *Conn) debugOSCORERequestf(req *pool.Message, format string, args ...any) {
	if cc.debug != nil {
		cc.debugf("udp oscore: "+format+" (code=%v type=%v mid=%d token=%x)",
			append(args, req.Code(), req.Type(), req.MessageID(), req.Token())...)
	}
}

func (cc *Conn) processIncomingOSCORERequest(req *pool.Message, datagram []byte) (bool, error) {
	if cc.oscoreProcessor == nil ||
		!req.HasOption(message.OSCORE) && !codes.IsRequestClassCode(req.Code()) {
		return false, nil
	}
	digest := sha256.Sum256(datagram)
	protected := req.HasOption(message.OSCORE)
	processed, silent := false, false
	if protected {
		handled, err := cc.beginOSCORERequest(req, digest)
		if handled || err != nil {
			return handled, err
		}
		defer func() {
			cc.finishOSCORERequest(req.MessageID(), digest, processed, silent)
		}()
	}

	outer, err := udpPoolMessageToOSCOREMessage(req)
	if err != nil {
		return false, fmt.Errorf("read incoming request: %w", err)
	}
	plaintext, securityContext, exchange, err := cc.oscoreProcessor.ProcessIncomingRequest(outer)
	if err != nil {
		responded, cached, responseErr := cc.respondToOSCOREProcessingError(req, err)
		cc.debugOSCORERequestf(req, "request rejected: protected=%v responded=%v cached=%v err=%v responseErr=%v",
			protected, responded, cached, err, responseErr)
		processed = rejectedRequestProcessed(req.Type(), err, responded, cached, responseErr)
		silent = processed && !cached
		if responded {
			cc.errors(fmt.Errorf("cannot process incoming OSCORE request: %w", err))
			return true, responseErr
		}
		return false, err
	}
	requestInfo := oscore.RequestInfo{}
	if securityContext != nil {
		processed = protected
		requestInfo = securityContext.RequestInfo()
		arrival := cc.oscoreRequestArrivals.Add(1)
		ctx := observationidentity.WithRequestArrival(req.Context(), arrival)
		req.SetContext(context.WithValue(ctx, udpOSCORERequestContextKey{}, udpOSCORERequestContext{
			context:  securityContext,
			exchange: exchange,
			options:  oscore.CloneOptions(plaintext.Options),
			arrival:  arrival,
			conn:     cc,
			token:    oscore.ExchangeTrackerKey(req.Token()),
		}))
	}
	if securityContext == nil {
		req.SetContext(context.WithValue(req.Context(), udpPlaintextRequestContextKey{}, udpOSCORERequestContext{
			options: oscore.CloneOptions(plaintext.Options),
			arrival: cc.oscoreRequestArrivals.Add(1),
			conn:    cc,
			token:   oscore.ExchangeTrackerKey(req.Token()),
		}))
	}
	req.SetContext(oscore.ContextWithRequestInfo(req.Context(), requestInfo))
	cc.debugOSCORERequestf(req, "request accepted: protected=%v", securityContext != nil)
	setMessagePreservingControlMessage(req, plaintext)
	return false, nil
}

// rejectedRequestProcessed reports whether a protected request of type typ
// that failed with processingErr stays recorded, so that its retransmissions
// and duplicates do not run OSCORE processing and the IncomingRequestHook
// again. A cached response is repeated to a retransmission even when its
// first write failed. A failure that is retained, as the hook changed its
// state for the request, always stays recorded: a retransmission gets the
// cached response, or none if the cache does not hold it, and a duplicate of
// a Non-confirmable request is ignored (RFC 7252, Section 4.5), since the
// hook would answer differently.
func rejectedRequestProcessed(typ message.Type, processingErr error, responded, cached bool, responseErr error) bool {
	if cached || retainedProcessingError(processingErr) {
		return true
	}
	_, isEchoChallenge := oscore.ReplayRecoveryEcho(processingErr)
	return responded && responseErr == nil && isEchoChallenge && typ == message.Confirmable
}

// retainedProcessingError reports whether processingErr follows a change of
// the IncomingRequestHook's state for the request: it carries a hook error
// response with Retain, or the OSCORE processing failed after the hook
// processed the EDHOC option. Running the hook again for a retransmission
// would then answer differently.
func retainedProcessingError(processingErr error) bool {
	if response, ok := hookErrorResponse(processingErr); ok {
		return response.Retain
	}
	return errors.Is(oscoreorigin.Trusted(processingErr), oscore.ErrCombinedRequestFailed)
}

// hookErrorResponse returns the response an IncomingRequestHook attached to
// processingErr. One attached to an error of an application adapter, such as
// a replay window store, that the Processor wrapped is ignored: such an
// error is handled as an internal fault.
func hookErrorResponse(processingErr error) (oscore.ErrorResponse, bool) {
	return oscore.ErrorResponseFrom(oscoreorigin.Trusted(processingErr))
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
	if cached.inFlight || cached.silent {
		return true, nil
	}
	if cached.hasResponse {
		return true, cc.retransmitRejectedOSCOREResponse(req, cached.response, cached.hookResponse)
	}
	return true, cc.retransmitOSCOREResponse(req, cached.acknowledged)
}

// finishOSCORERequest ends the processing of the protected request mid: it
// stays recorded for its copies if processed, without being answered from
// the response cache if silent, and is forgotten otherwise.
func (cc *Conn) finishOSCORERequest(mid int32, digest [sha256.Size]byte, processed, silent bool) {
	cc.oscoreMu.Lock()
	defer cc.oscoreMu.Unlock()
	if request, exists := cc.oscoreRequests[mid]; exists && request.digest == digest {
		if !processed {
			delete(cc.oscoreRequests, mid)
			return
		}
		request.inFlight = false
		request.silent = silent
		request.expires = time.Now().Add(ExchangeLifetime)
		cc.oscoreRequests[mid] = request
	}
}

// respondToOSCOREProcessingError reports whether it answered req, and
// whether it cached the response for the retransmissions of req.
func (cc *Conn) respondToOSCOREProcessingError(req *pool.Message, processingErr error) (responded, cached bool, err error) {
	if response, ok := hookErrorResponse(processingErr); ok {
		return cc.sendHookErrorResponse(req, response)
	}
	_, requiresEchoRecovery := oscore.ReplayRecoveryEcho(processingErr)
	if !shouldRespondToOSCOREProcessingError(req, processingErr, cc.oscoreErrorResponses, requiresEchoRecovery, cc.mayBeGroupRequest) {
		if cc.debug != nil {
			cc.debugf("udp oscore: no response to rejected request: code=%v type=%v mid=%d token=%x errorResponses=%v group=%v",
				req.Code(), req.Type(), req.MessageID(), req.Token(), cc.oscoreErrorResponses, cc.mayBeGroupRequest(req))
		}
		return false, false, nil
	}
	responseType, responseMID := cc.oscoreProcessingErrorResponseType(req)
	resp := cc.AcquireMessage(req.Context())
	defer cc.ReleaseMessage(resp)
	handled, err := cc.setProtectedReplayRecoveryResponse(req, processingErr, resp, responseType, responseMID)
	if err != nil {
		return true, false, err
	}
	if handled {
		cached, err = cc.sendOSCOREProcessingErrorResponse(req, resp, true, true)
		return true, cached, err
	}
	resp.SetCode(oscore.ProcessingErrorCode(processingErr))
	resp.SetType(responseType)
	resp.SetMessageID(responseMID)
	resp.SetToken(req.Token())
	if err = setReplayRecoveryEcho(processingErr, resp); err != nil {
		return true, false, err
	}
	cached, err = cc.sendOSCOREProcessingErrorResponse(req, resp, false, retainedProcessingError(processingErr))
	return true, cached, err
}

// groupDestinationSession is implemented by a Session that can tell whether
// a message without a destination in its control message may have been sent
// to a group, such as the session of a server listener that joined a
// multicast group.
type groupDestinationSession interface {
	MayBeGroupDestination(cm *coapNet.ControlMessage) bool
}

// mayBeGroupRequest reports whether req may have been sent to a group: its
// destination is a group, or it is unknown and the session cannot rule out a
// group.
func (cc *Conn) mayBeGroupRequest(req *pool.Message) bool {
	cm := req.ControlMessage()
	if cm.IsGroup() {
		return true
	}
	if cm != nil && len(cm.Dst) > 0 {
		return false
	}
	s, ok := cc.session.(groupDestinationSession)
	return ok && s.MayBeGroupDestination(cm)
}

// sendHookErrorResponse sends the unprotected response an
// IncomingRequestHook attached to its error with oscore.WithErrorResponse,
// to a protected request: in an ACK to a Confirmable request, cached for its
// retransmissions only when response.Retain is set, and as a Non-confirmable
// message otherwise. A request that may have been sent to a group gets none:
// a protected request with the EDHOC option is never sent to one, and a
// server may ignore a group request (RFC 7252, Section 8.2).
func (cc *Conn) sendHookErrorResponse(req *pool.Message, response oscore.ErrorResponse) (responded, cached bool, err error) {
	if !req.HasOption(message.OSCORE) || cc.mayBeGroupRequest(req) {
		return false, false, nil
	}
	responseType, responseMID := cc.oscoreProcessingErrorResponseType(req)
	resp := cc.AcquireMessage(req.Context())
	defer cc.ReleaseMessage(resp)
	resp.SetCode(response.Code)
	resp.SetType(responseType)
	resp.SetMessageID(responseMID)
	resp.SetToken(req.Token())
	if len(response.Payload) > 0 {
		resp.SetContentFormat(response.ContentFormat)
		resp.SetBody(bytes.NewReader(response.Payload))
	}
	cached, err = cc.sendOSCOREProcessingErrorResponse(req, resp, false, response.Retain)
	if cached {
		cc.oscoreMu.Lock()
		if request, exists := cc.oscoreRequests[req.MessageID()]; exists && request.inFlight {
			request.hookResponse = true
			cc.oscoreRequests[req.MessageID()] = request
		}
		cc.oscoreMu.Unlock()
	}
	return true, cached, err
}

func shouldRespondToOSCOREProcessingError(
	req *pool.Message,
	processingErr error,
	sendProcessingErrors,
	requiresEchoRecovery bool,
	mayBeGroupRequest func(*pool.Message) bool,
) bool {
	// RFC 9668 Section 3.3.1 requires 4.00 for EDHOC without OSCORE, also for
	// a Non-confirmable request. An EDHOC + OSCORE request is never sent to a
	// group, and a server may ignore a group request (RFC 7252, Section 8.2),
	// so a request that may have been sent to a group gets no response for it.
	edhocWithoutOSCORE := errors.Is(processingErr, oscore.ErrEDHOCWithoutOSCORE)
	if edhocWithoutOSCORE && mayBeGroupRequest(req) {
		return false
	}
	if oscore.IsInternalProcessingError(processingErr) ||
		(!req.HasOption(message.OSCORE) && !edhocWithoutOSCORE) ||
		(!sendProcessingErrors && !requiresEchoRecovery && !edhocWithoutOSCORE) {
		return false
	}
	return req.Type() == message.Confirmable ||
		(requiresEchoRecovery || edhocWithoutOSCORE) && req.Type() == message.NonConfirmable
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

// sendOSCOREProcessingErrorResponse sends resp and reports whether the
// response cache holds resp for the retransmissions of req, also when the
// write fails.
func (cc *Conn) sendOSCOREProcessingErrorResponse(req, resp *pool.Message, protected, cache bool) (bool, error) {
	resp.SetControlMessage(cc.responseControlMessage(req.ControlMessage()))
	cached := false
	var cacheErr error
	if cache && req.Type() == message.Confirmable {
		if err := cc.addResponseToCache(req.MessageID(), resp); err != nil {
			// The response is still sent once: a retained failure keeps
			// its request recorded, and its retransmissions get nothing.
			cacheErr = fmt.Errorf("cache OSCORE processing-error response: %w", err)
		} else {
			// A cache may choose not to keep a response it stores (see
			// WithResponseMessageCache), and the default cache keeps a
			// response that another exchange left under the Message ID.
			cached = cc.responseCached(req.MessageID(), resp)
		}
	}
	if err := cc.session.WriteMessage(resp); err != nil {
		if protected {
			return cached, errors.Join(cacheErr, fmt.Errorf("send protected replay recovery response: %w", err))
		}
		return cached, errors.Join(cacheErr, fmt.Errorf("send OSCORE processing-error response: %w", err))
	}
	return cached, cacheErr
}

// responseCached reports whether the response cache holds resp as the
// response to the peer's message ID mid, after it stored resp. If it does, it
// records the digest of resp for the protected request mid being processed,
// so that its copies get only that response. When the cache cannot be read,
// it reports resp as held, so that a copy loads and checks it later.
func (cc *Conn) responseCached(mid int32, resp *pool.Message) bool {
	want, err := resp.MarshalWithEncoder(coder.DefaultCoder)
	if err != nil {
		return false
	}
	held := cc.AcquireMessage(cc.Context())
	defer cc.ReleaseMessage(held)
	ok, err := cc.getResponseFromCache(mid, held)
	if err == nil {
		if !ok {
			return false
		}
		got, errM := held.MarshalWithEncoder(coder.DefaultCoder)
		if errM != nil || !bytes.Equal(got, want) {
			return false
		}
	}
	cc.oscoreMu.Lock()
	if request, exists := cc.oscoreRequests[mid]; exists && request.inFlight {
		request.response, request.hasResponse = sha256.Sum256(want), true
		cc.oscoreRequests[mid] = request
	}
	cc.oscoreMu.Unlock()
	return true
}

// retransmitRejectedOSCOREResponse answers a copy of a rejected protected
// request with the response cached for it, whose digest is response. It
// sends nothing when the cache no longer holds that response, also when it
// holds one that another exchange stored under the same Message ID. As for
// the first response, a hook response is not sent to a copy that may have
// been sent to a group.
func (cc *Conn) retransmitRejectedOSCOREResponse(req *pool.Message, response [sha256.Size]byte, hookResponse bool) error {
	if hookResponse && cc.mayBeGroupRequest(req) {
		return nil
	}
	resp := cc.AcquireMessage(req.Context())
	defer cc.ReleaseMessage(resp)
	ok, err := cc.getResponseFromCache(req.MessageID(), resp)
	if err != nil {
		return fmt.Errorf("load cached OSCORE response: %w", err)
	}
	if !ok {
		return nil
	}
	data, err := resp.MarshalWithEncoder(coder.DefaultCoder)
	if err != nil {
		return fmt.Errorf("marshal cached OSCORE response: %w", err)
	}
	if sha256.Sum256(data) != response {
		return nil
	}
	resp.SetControlMessage(cc.responseControlMessage(req.ControlMessage()))
	return cc.session.WriteMessage(resp)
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
	first, hasFirst := cc.firstPayloadAnswered(resp, binding)
	if hasFirst && first.isOf(cc, resp.Token()) {
		binding = first
	}
	removeObserveOfContinuedQBlock(resp, binding.exchange)
	response, err := udpPoolMessageToOSCOREMessage(resp)
	if err != nil {
		return fmt.Errorf("read response for OSCORE: %w", err)
	}
	protected, err := protectOSCOREResponse(binding, response)
	if err != nil {
		return fmt.Errorf("protect OSCORE response: %w", err)
	}
	setMessagePreservingControlMessage(resp, protected)
	if observationidentity.IsRepeatedAnswer(resp.Context()) {
		return nil
	}
	if hasFirst {
		if err := cc.updateOSCOREObservationForResponseData(message.Token(first.token), reqObserve, hasObserve, resp, first); err != nil {
			return err
		}
		cc.endPendingOSCOREResponse(message.Token(first.token), first.exchange, true)
		return nil
	}
	return cc.updateOSCOREObservationForResponseData(reqToken, reqObserve, hasObserve, resp, binding)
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
			observationidentity.Same(current.context, binding.context) &&
			oscore.MatchesObserveRegistration(current.options, binding.options) {
			delete(cc.oscoreObservations, key)
			_, record := cc.protectedTokensLocked().Get(key, time.Now())
			cc.protectedTokensLocked().SetEnded(key, endedRecordOf(record, binding), time.Now())
		}
	case hasObserve && reqObserve == 0 &&
		resp.Code() >= codes.Created && resp.Code() < codes.BadRequest && resp.HasOption(message.Observe):
		cc.storeObservationLocked(key, binding)
		cc.protectedTokensLocked().Remove(key)
	case binding.exchange.IsObserve() && !resp.HasOption(message.Observe):
		// The request of another OSCORE identity does not end it.
		if current, exists := cc.oscoreObservations[key]; exists &&
			observationidentity.Same(current.context, binding.context) {
			delete(cc.oscoreObservations, key)
			_, record := cc.protectedTokensLocked().Get(key, time.Now())
			cc.protectedTokensLocked().SetEnded(key, endedRecordOf(record, binding), time.Now())
		}
	}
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
	ctx := resp.Context()
	// known tells that the token is that of a protected request or
	// observation.
	known := target.waits || target.observed
	if known {
		ctx = oscore.ContextWithRequestInfo(ctx, target.binding().context.RequestInfo())
	}
	if target.waits {
		ctx = responseadmission.WithAnswer(ctx)
	}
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
	default:
		without := context.WithValue(ctx, udpOSCORERequestContextKey{}, nil)
		if !known {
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
			observationidentity.Recipient{Context: target.binding().context, Err: err}))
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
	case target.state != protectedtokens.Pending && responseadmission.RequiresProtection(resp.Context()):
		err = errNoProtectedExchange(resp)
	}
	return target, err
}

// checkRecipient returns the error with which resp, for recipient, is refused as
// its token belongs to target by now, or nil.
func checkRecipient(resp *pool.Message, recipient observationidentity.Recipient, target udpResponseTarget) error {
	if err := recipient.Check(target.binding().context); err != nil {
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
// the zero value. When a Q-Block1 body was sent in several payloads and resp
// has the token of the first one, it is that payload (see requestOf).
func plaintextRequestOf(resp *pool.Message) udpOSCORERequestContext {
	if resp.Context() == nil {
		return udpOSCORERequestContext{}
	}
	if first := observationidentity.FirstPayload(resp.Context()); first != nil {
		request, ok := first.Value(udpPlaintextRequestContextKey{}).(udpOSCORERequestContext)
		if ok && request.token == oscore.ExchangeTrackerKey(resp.Token()) {
			return request
		}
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

// answersPending reports whether resp answers pending, the record in state of
// its token, rather than being a notification of observation, if observed, or
// returns the error with which resp is refused (see also
// refuseAnswerToAnotherRequest). A response of one OSCORE identity is never
// protected for another: while the token belongs to exchanges of two of them,
// e.g. as another identity registers with the token of an observation, the
// context of resp tells for which it is. Without the context of a request with
// the token, resp is not sent then, but may be written again. Nor is one with
// Observe sent with the context of a waiting request that registers nothing.
func (cc *Conn) answersPending(resp *pool.Message, state protectedtokens.State, pending udpPendingOSCOREResponse, observation udpOSCORERequestContext, observed bool) (bool, error) {
	waits := pending.answers(resp, state)
	carried, protected := cc.requestOf(resp)
	switch {
	case !protected || !carried.isOf(cc, resp.Token()):
		if waits && pending.sharesToken(resp) {
			return false, errAmbiguousToken(resp)
		}
	case state != protectedtokens.Pending:
		// Only the observation may be left.
	case !observationidentity.Same(carried.context, pending.binding.context):
		if waits && !observed {
			return false, errAnotherRequest(resp)
		}
		waits = false
	case !waits && observed && !observationidentity.Same(carried.context, observation.context):
		// The request that waits gets no response with Observe.
		return false, errAmbiguousToken(resp)
	}
	return waits, cc.refuseAnswerToAnotherRequest(resp, waits, pending, observation, observed)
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
// resource must be the same: their payloads are not compared. The request must
// be of the OSCORE identity that observes; a plaintext one has no identity.
func (c udpOSCORERequestContext) mayNotify(resp *pool.Message, current udpOSCORERequestContext) bool {
	if !current.options.HasOption(message.Observe) {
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
	return (observe == 0 || notification) && oscore.MatchesObserveRegistration(c.options, current.options)
}

// isOf reports whether the request came on cc with token.
func (c udpOSCORERequestContext) isOf(cc *Conn, token message.Token) bool {
	return c.conn == cc && c.token == oscore.ExchangeTrackerKey(token)
}

// protectObservationResponse protects resp, a response written outside a
// handler, for the observation or the protected request it answers, or refuses
// it. It returns, unless nil, the function to call when resp is then certainly
// not sent, so that its request may still be answered, or its observation go
// on (see answerLocked). resp is replaced by its protected form, which is
// sent as it is if written again, without answering the request again: a
// response that was not sent is written again from a new message.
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
			recipient, decided = observationidentity.Recipient{Context: target.binding().context}, true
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
		return cc.endObservationLocked(key, binding), false, nil
	}
	cc.notificationAllowedLocked(key)
	return nothingToRestore, false, nil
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
// observation back (see answerLocked). oscoreMu must be held.
func (cc *Conn) endObservationLocked(key string, binding udpOSCORERequestContext) func() bool {
	if current, observed := cc.oscoreObservations[key]; !observed || current.exchange != binding.exchange {
		return nothingToRestore
	}
	return cc.answerLocked(key, binding, func() {
		delete(cc.oscoreObservations, key)
		cc.setObservationEndedLocked(key, binding)
	})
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
type handlerResponseContextKey struct{}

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
	record.ended, record.unanswered = p.ended, p.unanswered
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
// ended (see protectedtokens.Records.EndObservation). oscoreMu must be held.
func (cc *Conn) setObservationEndedLocked(key string, binding udpOSCORERequestContext) {
	records := cc.protectedTokensLocked()
	_, record := records.Get(key, time.Now())
	records.EndObservation(key, endedRecordOf(record, binding), time.Now())
	records.Update(key, func(record *udpPendingOSCOREResponse) { record.ended.Add(binding.context) })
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
	binding           udpOSCORERequestContext
	observe           uint32
	hasObserve        bool
	code              codes.Code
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
	if p.binding.context != previous.binding.context || p.code != previous.code || !p.binding.options.HasOption(message.QBlock1) || !previous.binding.options.HasOption(message.QBlock1) ||
		!slices.EqualFunc(withoutQBlock1(p.binding.options), withoutQBlock1(previous.binding.options), func(a, b message.Option) bool {
			return a.ID == b.ID && bytes.Equal(a.Value, b.Value)
		}) {
		return
	}
	p.uploadedSince = previous.uploadedSince
	if p.uploadedSince == 0 {
		p.uploadedSince = previous.binding.arrival
	}
}

func withoutQBlock1(options message.Options) message.Options {
	return slices.DeleteFunc(slices.Clone(options), func(option message.Option) bool { return option.ID == message.QBlock1 })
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
// identity than that of p: for its observation or waiting request, or, with
// Observe, as a late notification of its observation that ended.
func (p udpPendingOSCOREResponse) sharesToken(resp *pool.Message) bool {
	return p.otherIdentity || resp.HasOption(message.Observe) && p.ended.HasOther(p.binding.context)
}

// arrivesWith sets what p, a request that just came, tells of the exchanges of
// other OSCORE identities with its token: observation, if observed, and
// previous, the record in state.
func (p *udpPendingOSCOREResponse) arrivesWith(state protectedtokens.State, previous udpPendingOSCOREResponse, observation udpOSCORERequestContext, observed bool) {
	p.ended, p.unanswered = previous.ended, previous.unanswered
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
// oscore.ErrOSCORERequired. A response to a request that the PlaintextAllowlist
// accepted is sent as it is when it has the context of that request.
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
		return nil, fmt.Errorf("%w: the observation of token %v has ended", oscore.ErrOSCORERequired, resp.Token())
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
	case cc.answersPlaintextRequest(resp, state):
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

// answersPlaintextRequest reports whether resp, whose token has the record
// state, answers a plaintext request that was accepted: with PlaintextDisabled,
// one that the PlaintextAllowlist accepted, which only its context tells.
func (cc *Conn) answersPlaintextRequest(resp *pool.Message, state protectedtokens.State) bool {
	if plaintextRequestOf(resp).isOf(cc, resp.Token()) {
		return true
	}
	return state != protectedtokens.Unknown && cc.oscoreProcessor.PlaintextPolicy() != oscore.PlaintextDisabled
}

// answerPendingRequest protects resp, the separate response to the protected
// request of pending, and records that the request is answered (see
// commitSeparateResponse).
func (cc *Conn) answerPendingRequest(resp *pool.Message, key string, pending udpPendingOSCOREResponse) (func() bool, error) {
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
		cc.setAnsweredLocked(key, pending)
		cc.updateOSCOREObservationForResponseDataLocked(key, pending.observe, pending.hasObserve, resp, pending.binding)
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
		return true, cc.endObservationLocked(key, binding), nil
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
	cc.expireOSCORERequestCache(now)
	cc.expireOSCOREResponseCache(now)
	cc.protectedTokensLocked().Expire(now)
	cc.oscoreMu.Unlock()
}

func (cc *Conn) expireOSCOREExchanges(now time.Time) {
	for token, exchange := range cc.oscoreExchanges {
		// An entry outlives its expiry while its Observe cancellation is
		// pending: Observation.Cancel ends the observation before it sends
		// the cancellation, whose response must still be verified.
		if exchange.expired(now) && !cc.hasPendingOSCOREObservation(token, exchange) {
			exchange.exchange.Abandoned()
			exchange.cancelExchange.Abandoned()
			cc.edhocMessage3Carriers.Delete(token)
			delete(cc.oscoreExchanges, token)
			continue
		}
		if exchange.cancelContext != nil && !exchange.cancelExpires.IsZero() &&
			!now.Before(exchange.cancelExpires) {
			exchange.cancelExchange.Abandoned()
			cc.forgetEDHOCMessage3Carrier(message.Token(token), exchange.cancelExchange)
			cc.dropOSCORECancellationLocked(token, exchange)
		}
	}
	cc.expireReleasedOSCORECarriersLocked(now)
}

// expireReleasedOSCORECarriersLocked is called with oscoreMu held: a carrier
// whose exchange was released while it is sent is no longer in
// oscoreExchanges, and its finish function runs only once the request is
// done, which for an outer block-wise Do is when the whole Do returns. Once
// its exchange would have expired, its wait ends and its record is removed
// here, so that the requests it holds back wait no longer than for an
// exchange that was not released. Its mark stays for finish to remove.
func (cc *Conn) expireReleasedOSCORECarriersLocked(now time.Time) {
	for exchange, carrier := range cc.oscoreWritingCarriers {
		if !carrier.released || now.Before(carrier.expires) {
			continue
		}
		exchange.Abandoned()
		cc.forgetEDHOCMessage3Carrier(message.Token(carrier.key), exchange)
		carrier.released = false
		cc.oscoreWritingCarriers[exchange] = carrier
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

// abandonEDHOCMessage3 records that the Do of a request with token returned:
// if the request carried the EDHOC message_3 of its context and is not
// answered, requests held back until it is answered can go (see
// oscore.Exchange.Abandoned).
func (cc *Conn) abandonEDHOCMessage3(token message.Token) {
	if cc.oscoreProcessor == nil {
		return
	}
	if value, ok := cc.edhocMessage3Carriers.LoadAndDelete(oscore.ExchangeTrackerKey(token)); ok {
		if exchange, isExchange := value.(oscore.Exchange); isExchange {
			exchange.Abandoned()
		}
	}
}

// trackEDHOCMessage3Carrier records exchange, of a request with token, if it
// carried the EDHOC message_3 of its context, for abandonEDHOCMessage3.
func (cc *Conn) trackEDHOCMessage3Carrier(token message.Token, exchange oscore.Exchange) {
	if exchange.CarriesEDHOCMessage3() {
		cc.edhocMessage3Carriers.Store(oscore.ExchangeTrackerKey(token), exchange)
	}
}

// forgetEDHOCMessage3Carrier removes the record of exchange, of a request
// with token, that trackEDHOCMessage3Carrier made, if it is still the record
// for token.
func (cc *Conn) forgetEDHOCMessage3Carrier(token message.Token, exchange oscore.Exchange) {
	cc.edhocMessage3Carriers.CompareAndDelete(oscore.ExchangeTrackerKey(token), exchange)
}

// releaseEDHOCMessage3CarriersLocked is called with oscoreMu held for the
// exchanges of the entry with key that was removed from oscoreExchanges: no
// response is handled for them any more, so requests held back while one of
// them carries EDHOC message_3 can go (a wait that already ended, as for an
// answered exchange, is left alone), and its carrier record is removed. A
// request written with WriteMessage has no Do to remove the record, and the
// expiry walks oscoreExchanges only, so a record left behind would keep the
// exchange and its context until the connection closes.
//
// A carrier that is still being sent, whose finish function has not run,
// keeps its wait and record until it runs (endOSCORECarrierWrite), such as an
// Observe cancellation whose registration got its final response meanwhile: a
// response verified for another exchange does not show that the peer has the
// message_3 of the carrier, and a request released earlier could be sent
// before message_3 and be rejected. Its wait still ends once its exchange
// expires: expireOSCOREExchanges ends the wait of an expired exchange that
// is still in oscoreExchanges regardless of the mark, and that of a released
// one (expireReleasedOSCORECarriersLocked).
func (cc *Conn) releaseEDHOCMessage3CarriersLocked(key string, exchanges ...oscore.Exchange) {
	for _, exchange := range exchanges {
		if carrier, writing := cc.oscoreWritingCarriers[exchange]; writing {
			carrier.released = true
			cc.oscoreWritingCarriers[exchange] = carrier
			continue
		}
		exchange.Abandoned()
		cc.forgetEDHOCMessage3Carrier(message.Token(key), exchange)
	}
}

// udpOSCOREWritingCarrier marks a request that carries EDHOC message_3 and
// whose finish function has not run yet.
type udpOSCOREWritingCarrier struct {
	// key is the exchange tracker key of the token of the request.
	key string
	// expires is when the exchange of the request expires.
	expires time.Time
	// released is set when the exchange was released meanwhile.
	released bool
}

// startOSCORECarrierWriteLocked is called with oscoreMu held when the
// exchange of a request with key, which expires at expires, is published
// before the request is sent: if the request carries EDHOC message_3, its
// release is held back until its finish function runs (see
// releaseEDHOCMessage3CarriersLocked).
func (cc *Conn) startOSCORECarrierWriteLocked(key string, exchange oscore.Exchange, expires time.Time) {
	if !exchange.CarriesEDHOCMessage3() {
		return
	}
	if cc.oscoreWritingCarriers == nil {
		cc.oscoreWritingCarriers = make(map[oscore.Exchange]udpOSCOREWritingCarrier)
	}
	cc.oscoreWritingCarriers[exchange] = udpOSCOREWritingCarrier{key: key, expires: expires}
}

// endOSCORECarrierWrite records that the request with token, whose exchange
// is exchange, was sent or not. If the request carries EDHOC message_3 and
// its exchange was released meanwhile, the release that
// releaseEDHOCMessage3CarriersLocked held back is done once the request was
// sent; a request that was not sent gives message_3 back with Unsent before
// this runs.
func (cc *Conn) endOSCORECarrierWrite(token message.Token, exchange oscore.Exchange, sent bool) {
	cc.oscoreMu.Lock()
	defer cc.oscoreMu.Unlock()
	carrier, writing := cc.oscoreWritingCarriers[exchange]
	if !writing {
		return
	}
	delete(cc.oscoreWritingCarriers, exchange)
	if carrier.released && sent {
		exchange.Abandoned()
		cc.forgetEDHOCMessage3Carrier(token, exchange)
	}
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
			return false, cc.endObservationLocked(key, observation), nil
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
