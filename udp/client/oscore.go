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
	// Any other code is protected as a request: a message whose code has a
	// reserved class, which OSCORE does not protect, fails rather than being
	// sent in plaintext.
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
		req.SetContext(context.WithValue(req.Context(), udpOSCORERequestContextKey{}, udpOSCORERequestContext{
			context:  securityContext,
			exchange: exchange,
			options:  oscore.CloneOptions(plaintext.Options),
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
	key := oscore.ExchangeTrackerKey(reqToken)
	cc.oscoreMu.Lock()
	defer cc.oscoreMu.Unlock()
	switch {
	case hasObserve && reqObserve == 1:
		if current, exists := cc.oscoreObservations[key]; exists &&
			oscore.MatchesObserveRegistration(current.options, binding.options) {
			delete(cc.oscoreObservations, key)
		}
	case hasObserve && reqObserve == 0 &&
		resp.Code() >= codes.Created && resp.Code() < codes.BadRequest && resp.HasOption(message.Observe):
		cc.oscoreObservations[key] = binding
	case binding.exchange.IsObserve() && !resp.HasOption(message.Observe):
		delete(cc.oscoreObservations, key)
	}
	return nil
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
		binding, ok := cc.oscoreObservations[oscore.ExchangeTrackerKey(token)]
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
	if resp.Code() == codes.Continue && resp.HasOption(message.Block1) && resp.Body() == nil {
		// It acknowledges a block of a request with the token of the
		// observation, such as one that carries a part of the protected
		// deregistration with Outer Block-wise: it is no notification, and it
		// does not end the observation.
		return nil
	}
	cc.oscoreMu.Lock()
	binding, ok := cc.oscoreObservations[key]
	cc.oscoreMu.Unlock()
	if !ok {
		return nil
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
		delete(cc.oscoreObservations, key)
		cc.oscoreMu.Unlock()
	}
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
