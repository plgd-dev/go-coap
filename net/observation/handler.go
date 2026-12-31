package observation

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"sync"
	"time"

	"github.com/plgd-dev/go-coap/v3/internal/connctx"
	"github.com/plgd-dev/go-coap/v3/internal/deregistration"
	"github.com/plgd-dev/go-coap/v3/internal/observationinstance"
	"github.com/plgd-dev/go-coap/v3/internal/requestnotsent"
	"github.com/plgd-dev/go-coap/v3/message"
	"github.com/plgd-dev/go-coap/v3/message/codes"
	"github.com/plgd-dev/go-coap/v3/message/pool"
	"github.com/plgd-dev/go-coap/v3/net/oscore"
	"github.com/plgd-dev/go-coap/v3/net/responsewriter"
	pkgErrors "github.com/plgd-dev/go-coap/v3/pkg/errors"
	coapSync "github.com/plgd-dev/go-coap/v3/pkg/sync"
	"github.com/plgd-dev/go-coap/v3/pkg/sync/atomic"
)

// deregisterTimeout bounds a deregistration that NewObservation sends after it
// gave up on a registration. It is shorter than MAX_TRANSMIT_WAIT (RFC 7252
// section 4.8.2): such a deregistration is best effort, and it holds a request
// slot of the connection while it waits.
const deregisterTimeout = 30 * time.Second

type DoFunc = func(req *pool.Message) (*pool.Message, error)

type Client interface {
	Context() context.Context
	WriteMessage(req *pool.Message) error
	ReleaseMessage(msg *pool.Message)
	AcquireMessage(ctx context.Context) *pool.Message
}

// The HandlerFunc type is an adapter to allow the use of
// ordinary functions as COAP handlers.
type HandlerFunc[C Client] func(*responsewriter.ResponseWriter[C], *pool.Message)

type Handler[C Client] struct {
	cc C
	// observations is keyed by the token bytes: a notification is matched by
	// its token (RFC 7252 section 5.3.2), and distinct tokens can share a
	// Token.Hash.
	observations *coapSync.Map[string, *Observation[C]]
	next         HandlerFunc[C]
	do           DoFunc
	debug        func(format string, args ...any)
	// peerEndpoint, when set, returns the peer identity an observation
	// records; see SetPeerEndpoint.
	peerEndpoint func() net.Addr
	// beforeCanceledLookup, when set by a test, runs in Canceled between
	// its first check of the active flag and its lookup.
	beforeCanceledLookup func()
	// beforeTokenRelease, when set by a test, runs in releaseToken before
	// the observation is removed from the handler.
	beforeTokenRelease func()
	// beforeHandle, when set by a test, runs in handleNotification between
	// its check of the active flag and handle.
	beforeHandle func()
	// beforeFinalCleanUp, when set by a test, runs in handle after it
	// accepted a response that ends the observation and before it ends it.
	beforeFinalCleanUp func()
}

type authenticatedSequenceNumberKey struct{ connctx.MessageKey }

// SetAuthenticatedSequenceNumber marks a notification with its authenticated,
// non-wrapping sequence number for ordering by the observation handler.
func SetAuthenticatedSequenceNumber(r *pool.Message, sequence uint64) {
	ctx := r.Context()
	if ctx == nil {
		ctx = context.Background()
	}
	r.SetContext(context.WithValue(ctx, authenticatedSequenceNumberKey{}, sequence))
}

// CopyAuthenticatedSequenceNumber copies authenticated ordering metadata onto a message
// without replacing the message's context.
func CopyAuthenticatedSequenceNumber(ctx context.Context, r *pool.Message) {
	if sequence, ok := AuthenticatedSequenceNumber(ctx); ok {
		SetAuthenticatedSequenceNumber(r, sequence)
	}
}

// CopyOSCOREResponseMarks copies what the transport learned about the OSCORE
// protection of a received response, its authenticated sequence number and
// its unprotected-error marks, from ctx onto r without replacing the rest of
// r's context.
func CopyOSCOREResponseMarks(ctx context.Context, r *pool.Message) {
	CopyAuthenticatedSequenceNumber(ctx, r)
	if !oscore.IsUnprotectedError(ctx) {
		return
	}
	r.SetContext(oscore.CopyUnprotectedErrorMarks(messageContext(r), ctx))
}

// messageContext returns the context of r, or the background context when r
// has none.
func messageContext(r *pool.Message) context.Context {
	if ctx := r.Context(); ctx != nil {
		return ctx
	}
	return context.Background()
}

// AuthenticatedSequenceNumber returns the authenticated sequence number attached to a message.
func AuthenticatedSequenceNumber(ctx context.Context) (uint64, bool) {
	if ctx == nil {
		return 0, false
	}
	sequence, ok := ctx.Value(authenticatedSequenceNumberKey{}).(uint64)
	return sequence, ok
}

// NewerAuthenticatedSequence orders OSCORE notification next after previous,
// of the same observation, by their authenticated sequence numbers, the
// Partial IVs (see SetAuthenticatedSequenceNumber). When only one of them has
// one, it is the newer: this is the rule of RFC 8613 §4.1.3.5.2 that an OSCORE
// notification without a Partial IV is older than one with a Partial IV, not
// a general order of messages with and without an authenticated sequence;
// only the OSCORE layer marks a message with one, so a plain observation has
// none. So once an observation has an authenticated sequence, a notification
// without one is older, whatever its Observe value: in an observation
// registered over OSCORE, a notification without a Partial IV can only be the
// response the OSCORE layer accepts first (RFC 8613 §4.1.3.5.2), and an
// unprotected one is not authenticated (RFC 8613 §8.4). ordered is false when
// neither has one; the Observe value then decides (RFC 7641 §3.4).
func NewerAuthenticatedSequence(next uint64, hasNext bool, previous uint64, hasPrevious bool) (newer, ordered bool) {
	switch {
	case hasNext && hasPrevious:
		return next > previous, true
	case hasNext != hasPrevious:
		return hasNext, true
	default:
		return false, false
	}
}

func (h *Handler[C]) Handle(w *responsewriter.ResponseWriter[C], r *pool.Message) {
	h.HandleNotificationOrNext(w, r)
}

// HandleNotificationOrNext delivers a notification to its active observation,
// or forwards the message to the next handler. It reports whether an
// observation handled the message.
func (h *Handler[C]) HandleNotificationOrNext(w *responsewriter.ResponseWriter[C], r *pool.Message) bool {
	code, messageID, token := r.Code(), r.MessageID(), r.Token()
	if h.dropResponseOfRequest(r) {
		return true
	}
	o, ok := h.observations.Load(string(r.Token()))
	if instance, bound := observationinstance.From(r.Context()); bound {
		h.handleBoundNotification(r, o, ok, instance)
		return true
	}
	if ok && o.handleNotification(r) {
		return true
	}
	if h.debug != nil {
		h.debugf("observation: unmatched notification code=%v mid=%d token=%x; forwarding to next handler", code, messageID, token)
	}
	h.next(w, r)
	return false
}

// HandleNotification delivers a complete notification only while its
// observation exists. A response to a registration that failed is matched to
// its observation, and so not passed on, but it is not delivered.
func (h *Handler[C]) HandleNotification(r *pool.Message) bool {
	return h.handleNotification(r, nil, false)
}

// HandleNotificationFrom delivers a notification only when the observation
// has a known peer endpoint that matches remoteAddr. An unknown endpoint or nil
// remoteAddr fails closed. Use HandleNotification when endpoint validation is
// not available for the transport.
func (h *Handler[C]) HandleNotificationFrom(r *pool.Message, remoteAddr net.Addr) bool {
	return h.handleNotification(r, remoteAddr, true)
}

func (h *Handler[C]) handleNotification(r *pool.Message, remoteAddr net.Addr, checkPeer bool) bool {
	code, messageID, token := r.Code(), r.MessageID(), r.Token()
	if h.dropResponseOfRequest(r) {
		return true
	}
	o, ok := h.observations.Load(string(r.Token()))
	if instance, bound := observationinstance.From(r.Context()); bound {
		if ok && checkPeer && !o.matchesPeerEndpoint(remoteAddr) {
			ok = false
		}
		h.handleBoundNotification(r, o, ok, instance)
		return true
	}
	if !ok {
		if h.debug != nil {
			h.debugf("observation: unknown token code=%v mid=%d token=%x", code, messageID, token)
		}
		return false
	}
	if checkPeer && !o.matchesPeerEndpoint(remoteAddr) {
		if h.debug != nil {
			h.debugf("observation: notification rejected for peer mismatch code=%v mid=%d token=%x", code, messageID, token)
		}
		return false
	}
	if h.debug != nil {
		h.debugf("observation: notification dispatch code=%v mid=%d token=%x", code, messageID, token)
	}
	matched := o.handleNotification(r)
	if h.debug != nil {
		h.debugf("observation: notification matched=%t code=%v mid=%d token=%x", matched, code, messageID, token)
	}
	return matched
}

// handleBoundNotification delivers r, a notification bound to the
// observation instance (see observationinstance), only to that instance, and
// handle delivers it only while that instance is active: it was fetched for
// that observation, by a block-wise continuation of a notification (RFC 7959
// section 2.6). o, when ok, is the observation registered with the token of
// r. Once the instance has ended, a later observation may have reused the
// token; r is then dropped, and it is not passed on either, as it answers a
// request of this client.
func (h *Handler[C]) handleBoundNotification(r *pool.Message, o *Observation[C], ok bool, instance any) {
	if ok && any(o) == instance && o.handleNotification(r) {
		return
	}
	if h.debug != nil {
		h.debugf("observation: drop notification code=%v mid=%d token=%x: its observation ended", r.Code(), r.MessageID(), r.Token())
	}
}

// dropResponseOfRequest reports whether r is the response to a request of a
// Do that a block-wise continuation fetched (see
// observationinstance.WithoutObservation), and drops it: no Do waits for it
// any longer, and it is not a notification of any observation, also not of a
// later one that reuses its token. It is not passed on either, as it answers
// a request of this client.
func (h *Handler[C]) dropResponseOfRequest(r *pool.Message) bool {
	if !observationinstance.ForNoObservation(r.Context()) {
		return false
	}
	if h.debug != nil {
		h.debugf("observation: drop response code=%v mid=%d token=%x: its request ended", r.Code(), r.MessageID(), r.Token())
	}
	return true
}

func (h *Handler[C]) client() C {
	return h.cc
}

// SetDebug enables protocol diagnostics for observation matching.
func (h *Handler[C]) SetDebug(debug func(format string, args ...any)) {
	h.debug = debug
}

func (h *Handler[C]) debugf(format string, args ...any) {
	if h.debug != nil {
		h.debug(format, args...)
	}
}

// registration returns req as Cancel repeats it to deregister (RFC 7641
// section 3.6): its code, token, options and payload, copied so that later
// changes of req do not affect it.
func registration(req *pool.Message) (message.Message, error) {
	options, err := req.Options().Clone()
	if err != nil {
		return message.Message{}, fmt.Errorf("cannot clone options: %w", err)
	}
	payload, err := readBodyKeepingOffset(req)
	if err != nil {
		return message.Message{}, fmt.Errorf("cannot read payload: %w", err)
	}
	return message.Message{
		Token:   req.Token(),
		Code:    req.Code(),
		Options: options,
		// ReadBody may return a slice of a larger buffer.
		Payload: bytes.Clone(payload),
	}, nil
}

// readBodyKeepingOffset reads the payload of req and leaves its body at the
// offset where it was, also when reading fails.
func readBodyKeepingOffset(req *pool.Message) (payload []byte, err error) {
	body := req.Body()
	if body == nil {
		return nil, nil
	}
	offset, err := body.Seek(0, io.SeekCurrent)
	if err != nil {
		return nil, err
	}
	defer func() {
		if _, errS := body.Seek(offset, io.SeekStart); errS != nil {
			payload = nil
			err = errors.Join(err, errS)
		}
	}()
	return req.ReadBody()
}

// addFetchObservationRequestTag gives a FETCH registration without a
// Request-Tag a unique one, so that the block-wise continuations of its
// notifications, which carry no payload, stay scoped to its query (RFC 9175
// section 3.3). It returns the tag it added, or nil.
func addFetchObservationRequestTag(req *pool.Message) ([]byte, error) {
	if req.Code() != codes.FETCH || req.HasOption(message.RequestTag) {
		return nil, nil
	}
	requestTag, err := message.GetToken()
	if err != nil {
		return nil, fmt.Errorf("cannot generate Request-Tag for FETCH observation: %w", err)
	}
	if err = req.SetRequestTag(requestTag); err != nil {
		return nil, fmt.Errorf("cannot set Request-Tag for FETCH observation: %w", err)
	}
	return requestTag, nil
}

// NewObservation registers an observation with req, which Cancel repeats to
// deregister. A FETCH request without a Request-Tag is registered with a
// unique one: it is sent, kept for the block-wise continuations of the
// notifications and repeated by Cancel, but not left in req. The body of req is
// not read after NewObservation returned.
func (h *Handler[C]) NewObservation(req *pool.Message, observeFunc func(req *pool.Message)) (*Observation[C], error) {
	return h.NewObservationWithPrepare(req, nil, observeFunc)
}

// NewObservationWithPrepare registers an observation with req, for a
// transport that adds options of its own to the registration, such as
// Q-Block2 and the Request-Tag of a Q-Block1 body. prepare, if not nil, adds
// them to req after the registration is copied: Cancel repeats the
// registration without them, as the transport adds its own options to the
// deregistration again, while notifications continue with req as sent. They
// stay in req. prepare must not change the code, token or payload of req.
//
// A FETCH request still without a Request-Tag after prepare is registered
// with a generated one, as by NewObservation: it is part of the registration,
// which Cancel repeats with all its options but ETag (RFC 7641 section 3.6),
// and it is not left in req.
func (h *Handler[C]) NewObservationWithPrepare(req *pool.Message, prepare func(req *pool.Message) error, observeFunc func(req *pool.Message)) (*Observation[C], error) {
	reg, err := registration(req)
	if err != nil {
		return nil, err
	}
	if prepare != nil {
		if err = prepare(req); err != nil {
			return nil, err
		}
	}
	requestTag, err := addFetchObservationRequestTag(req)
	if err != nil {
		return nil, err
	}
	if requestTag != nil {
		reg.Options = reg.Options.Set(message.Option{ID: message.RequestTag, Value: requestTag})
		// This runs once the registration is answered or given up: the
		// transport does not keep req, and the observation keeps its own
		// copies of the options.
		defer req.Remove(message.RequestTag)
	}
	if prepare == nil {
		return h.newObservation(req, reg, reg, observeFunc)
	}
	options, err := req.Options().Clone()
	if err != nil {
		return nil, fmt.Errorf("cannot clone options: %w", err)
	}
	// prepare keeps the payload: both copies share it.
	sent := reg
	sent.Options = options
	return h.newObservation(req, sent, reg, observeFunc)
}

// newObservation registers an observation with req; sent is req as sent, and
// Cancel repeats registration.
func (h *Handler[C]) newObservation(req *pool.Message, sent, registration message.Message, observeFunc func(req *pool.Message)) (_ *Observation[C], err error) {
	observe, err := req.Observe()
	if err != nil {
		return nil, fmt.Errorf("cannot get observe option: %w", err)
	}
	if observe != 0 {
		return nil, fmt.Errorf("invalid value of observe(%v): expected 0", observe)
	}
	token := req.Token()
	if len(token) == 0 {
		return nil, errors.New("empty token")
	}
	respObservationChan := make(chan respObservationMessage, 1)
	o := newObservation(sent, h, observeFunc, respObservationChan)
	o.registration = registration
	if remoteAddr := h.registrationPeer(); remoteAddr != nil {
		o.peerEndpoint = remoteAddr.String()
	}
	defer func(err *error) {
		if *err != nil {
			o.cleanUp()
		}
	}(&err)
	if _, loaded := h.observations.LoadOrStore(string(token), o); loaded {
		err = pkgErrors.ErrKeyAlreadyExists
		return nil, err
	}

	resp, err := h.sendRegistration(req, o, respObservationChan)
	if err != nil {
		return nil, err
	}
	if resp.err != nil {
		// The first response was refused, as one over the size limit of
		// received responses, or as a response without Observe whose
		// blocks did not reassemble: the server may have registered the
		// observation, which the client does not keep.
		o.deregister()
		err = resp.err
		return nil, err
	}
	if !registrationAccepted(resp.code) {
		if resp.unprotected {
			// Anyone on the path could have sent it: the server may have
			// registered the observation.
			o.deregister()
		}
		err = fmt.Errorf("unexpected return code(%v)", resp.code)
		return nil, err
	}
	if resp.notSupported {
		o.cleanUp()
	}
	return o, nil
}

// sendRegistration writes the Observe registration and waits for its first
// response. When it gives up before the response arrives, the callback is
// never invoked, and, if the request may have reached the server, the
// registration is ended there too (RFC 7641 section 3.6, RFC 8323 section 7.4).
// A response that arrives as the wait ends is taken, so the registration is
// either accepted with its callback or given up without it.
func (h *Handler[C]) sendRegistration(req *pool.Message, o *Observation[C], respObservationChan <-chan respObservationMessage) (respObservationMessage, error) {
	err := h.writeRegistration(req, o.req.Payload)
	if err == nil {
		var resp respObservationMessage
		resp, err = waitForInitialResponse(req.Context(), h.cc.Context(), respObservationChan)
		if err == nil {
			return resp, nil
		}
	}
	if !o.registrationState.CompareAndSwap(registrationPending, registrationFailed) {
		// The response won: handle sends it right after it changes the
		// state, and its callback may already have run, so the
		// registration is reported as its response decided.
		return <-respObservationChan, nil
	}
	var notSent *requestnotsent.Error
	if !errors.As(err, &notSent) {
		o.deregister()
	}
	if refusal := o.keptRefusal(); refusal != nil {
		// The rest of another response did not arrive in time: tell also
		// that a notification was refused.
		err = errors.Join(refusal, err)
	}
	return respObservationMessage{}, err
}

// RegistrationEnd returns a context that is canceled, with the error as its
// cause, once the registration with token failed without a response, e.g. as
// the request for its next block failed. What waits for the peer to acknowledge
// the registration then stops: the ACK may have been lost when the rest of the
// request was sent for a response that came without it. Without such a
// registration, the context is never canceled.
func (h *Handler[C]) RegistrationEnd(token message.Token) context.Context {
	if o, ok := h.observations.Load(string(token)); ok {
		return o.registrationEnd()
	}
	return context.Background()
}

// writeRegistration writes req with payload, the copy of its body that the
// observation keeps: a Block1 upload may still read the body it was given after
// NewObservation returned, when the caller already uses its own for other data.
func (h *Handler[C]) writeRegistration(req *pool.Message, payload []byte) error {
	if body := req.Body(); body != nil {
		req.SetBody(bytes.NewReader(payload))
		defer req.SetBody(body)
	}
	return h.cc.WriteMessage(req)
}

func registrationAccepted(code codes.Code) bool {
	return code == codes.Content || code == codes.Valid
}

func waitForInitialResponse(requestContext, connectionContext context.Context, respObservationChan <-chan respObservationMessage) (respObservationMessage, error) {
	select {
	case <-requestContext.Done():
		return respObservationMessage{}, requestContext.Err()
	case <-connectionContext.Done():
		return respObservationMessage{}, fmt.Errorf("connection was closed: %w", connectionContext.Err())
	case resp := <-respObservationChan:
		return resp, nil
	}
}

// Observing reports whether the client observes any resource. It only reads
// the size of the observation map under the map's lock, so it may be called
// while holding other locks, such as a server's lock around client.Conn.Idle.
func (h *Handler[C]) Observing() bool {
	return h.observations.Length() > 0
}

// GetObservation returns the active observation whose token has the
// Token.Hash key. It scans all observations, so it takes O(N) time. When
// several active observations have tokens with the same Token.Hash, it is
// ambiguous which one key means, so none is returned. The result is a
// best-effort snapshot: an observation can end while or after it is found.
//
// Deprecated: distinct tokens can share a Token.Hash, so key does not
// identify an observation. Use GetObservationByToken. GetObservation will be
// removed in the next major version.
func (h *Handler[C]) GetObservation(key uint64) (*Observation[C], bool) {
	var found *Observation[C]
	ambiguous := false
	h.observations.Range2(func(_ string, o *Observation[C]) bool {
		if !o.active.Load() || o.req.Token.Hash() != key {
			return true
		}
		if found != nil {
			ambiguous = true
			return false
		}
		found = o
		return true
	})
	if ambiguous || found == nil || !found.active.Load() {
		return nil, false
	}
	return found, true
}

// GetObservationByToken returns the active observation with token. An
// observation that has ended is not returned, also while its token stays
// reserved for its deregistration.
func (h *Handler[C]) GetObservationByToken(token message.Token) (*Observation[C], bool) {
	o, ok := h.observations.Load(string(token))
	if !ok || !o.active.Load() {
		return nil, false
	}
	return o, true
}

// HoldsToken reports whether instance, an observation as From of package
// observationinstance returns it, holds token in h: it is active, or it has
// ended and keeps its token while Cancel deregisters it.
func (h *Handler[C]) HoldsToken(token message.Token, instance any) bool {
	o, ok := h.observations.Load(string(token))
	return ok && any(o) == instance
}

// TokenInUse reports whether an observation holds token: it is active, or it
// has ended and keeps its token while Cancel deregisters it.
func (h *Handler[C]) TokenInUse(token message.Token) bool {
	_, ok := h.observations.Load(string(token))
	return ok
}

// HandleNotificationOfOrNext is HandleNotificationOrNext for r, which the
// transport has verified as a message of the observation instance: only
// instance takes it. When another observation holds its token, e.g. a later
// one that took the token once instance ended, or none does, r is forwarded
// to the next handler. The observation is looked up only once, so the check
// and the delivery cannot see different observations.
func (h *Handler[C]) HandleNotificationOfOrNext(w *responsewriter.ResponseWriter[C], r *pool.Message, instance any) bool {
	if _, bound := observationinstance.From(r.Context()); bound {
		return h.HandleNotificationOrNext(w, r)
	}
	if h.dropResponseOfRequest(r) {
		return true
	}
	o, ok := h.observations.Load(string(r.Token()))
	if ok && any(o) == instance && o.handleNotification(r) {
		return true
	}
	if h.debug != nil {
		h.debugf("observation: notification of another observation code=%v mid=%d token=%x; forwarding to next handler", r.Code(), r.MessageID(), r.Token())
	}
	h.next(w, r)
	return false
}

// ForgetObservation removes a local observation without sending a cancellation request.
func (h *Handler[C]) ForgetObservation(token message.Token) bool {
	o, ok := h.GetObservationByToken(token)
	return ok && o.cancel()
}

// GetObservationRequest returns the observation request for token as sent,
// without its payload: a request for further blocks of a notification carries
// no payload, also for FETCH (RFC 7959 section 2.7, RFC 9177 section 10.3.3).
// An observation that has ended, also one whose deregistration still reserves
// the token, has no request.
func (h *Handler[C]) GetObservationRequest(token message.Token) (*pool.Message, bool) {
	obs, ok := h.GetObservationByToken(token)
	if !ok {
		return nil, false
	}
	req := obs.Request()
	// The lookup may be keyed by a hash of the token: the observation of
	// another token that shares it is not the one asked for (RFC 7252 section
	// 5.3.2), and the caller tries its next source instead.
	if !bytes.Equal(req.Token, token) {
		return nil, false
	}
	// The request is bound to the observation instance: a block-wise
	// continuation of a notification then delivers the representation it
	// fetches to this observation only, not to a later one that reuses the
	// token.
	ctx := observationinstance.With(h.cc.Context(), obs)
	switch obs.registrationState.Load() {
	case registrationPending:
		// The block-wise layer that refuses the first response ends the
		// wait of the registration for it, see failRegistration.
		ctx = observationinstance.WithRegistration(ctx, registrationWait[C]{o: obs})
	case registrationSucceeded:
		ctx = observationinstance.WithRegistered(ctx)
	}
	msg := h.cc.AcquireMessage(ctx)
	msg.ResetOptionsTo(req.Options)
	msg.SetCode(req.Code)
	msg.SetToken(req.Token)
	return msg, true
}

func (h *Handler[C]) removeObservation(key string, expected *Observation[C]) bool {
	removed := false
	h.observations.ReplaceWithFunc(key, func(current *Observation[C], loaded bool) (*Observation[C], bool) {
		if loaded && current == expected {
			removed = true
			return current, true
		}
		return current, !loaded
	})
	return removed
}

// SetPeerEndpoint sets the function that returns the peer identity an
// observation records when it is registered; HandleNotificationFrom accepts a
// notification only from that identity. Without it, the identity is the
// RemoteAddr of the connection. It must be called before the handler is used.
func (h *Handler[C]) SetPeerEndpoint(peerEndpoint func() net.Addr) {
	h.peerEndpoint = peerEndpoint
}

// registrationPeer returns the peer identity a new observation records, or nil.
func (h *Handler[C]) registrationPeer() net.Addr {
	if h.peerEndpoint != nil {
		return h.peerEndpoint()
	}
	if peerClient, ok := any(h.cc).(interface{ RemoteAddr() net.Addr }); ok {
		return peerClient.RemoteAddr()
	}
	return nil
}

func NewHandler[C Client](cc C, next HandlerFunc[C], do DoFunc) *Handler[C] {
	return &Handler[C]{
		cc:           cc,
		observations: coapSync.NewMap[string, *Observation[C]](),
		next:         next,
		do:           do,
	}
}

type respObservationMessage struct {
	// err, when set, ends the registration with it: the first response was
	// refused before it could be delivered, see failRegistration.
	err          error
	code         codes.Code
	notSupported bool
	// unprotected marks an OSCORE error response without OSCORE protection:
	// anyone on the path could have sent it (RFC 8613 section 8.3 and
	// Appendix D.5.3).
	unprotected bool
}

// The state of an Observe registration. It leaves registrationPending once,
// to the state decided by whichever comes first: the first response to the
// registration (handle), its refusal by the block-wise layer
// (failRegistration), or the end of the wait for it (sendRegistration). The
// callback of the observation runs only in registrationSucceeded.
const (
	registrationPending int32 = iota
	registrationSucceeded
	registrationFailed
)

// Observation represents subscription to resource on the server
type Observation[C Client] struct {
	// req is the registration request as sent, with the options the
	// transport added: block-wise and Q-Block transfers of notifications
	// continue with it.
	req message.Message
	// registration is the registration request as the caller made it: Cancel
	// repeats it to deregister.
	registration message.Message
	// peerEndpoint is the peer identity captured when the Observe request was
	// sent: the remote address, or the identity set with SetPeerEndpoint.
	// Notifications from a different peer are not accepted on endpoint-
	// validated dispatch paths, even when their token matches.
	peerEndpoint        string
	observeFunc         func(req *pool.Message)
	respObservationChan chan respObservationMessage
	active              atomic.Bool
	registrationState   atomic.Int32
	// registrationEnd returns the context that endRegistration cancels once
	// the registration failed without a response (see
	// Handler.RegistrationEnd).
	registrationEnd func() context.Context
	endRegistration context.CancelCauseFunc
	// refusal tells whether the refusal of a notification ends the
	// registration (see registrationWait). A refusal fails the registration
	// under its mutex, so that no fetch begins between the two; the mutex is
	// not held while the failure is reported.
	refusal struct {
		mutex sync.Mutex
		// fetching counts the responses to the registration whose rest is
		// fetched, or that are delivered after that.
		fetching int
		// err is the first refusal. It ends the registration once fetching is
		// zero, or is reported when the wait ends before that.
		err error
	}
	cancelFailed       atomic.Bool
	observationHandler *Handler[C]

	// callbacks orders observeFunc calls; see enqueue.
	callbacks struct {
		mutex   sync.Mutex
		running bool
		// ended is set once a response that ends the observation is accepted.
		ended bool
		// canceled is set once the observation is canceled locally, by Cancel
		// or ForgetObservation, before a response ended it.
		canceled bool
		// pending is a copy of the newest notification that arrived while a
		// callback ran; pendingGeneration is its generation when kept, and
		// pendingFinal tells whether it ends the observation.
		pending           *pool.Message
		pendingGeneration uint64
		pendingFinal      bool
	}

	private struct { // members guarded by mutex
		mutex                    sync.Mutex
		obsSequence              uint32
		lastEvent                time.Time
		authenticatedSequence    uint64
		hasAuthenticatedSequence bool
		etag                     []byte
	}
}

// NotificationSequence is the state that orders the notifications of an
// observation (RFC 7641 §3.4).
type NotificationSequence struct {
	// Observe is the Observe value of the newest accepted notification.
	Observe uint32
	// LastEvent is when it was accepted; zero before the first notification.
	LastEvent time.Time
	// AuthenticatedSequence is the newest authenticated sequence number, if
	// HasAuthenticatedSequence is set.
	AuthenticatedSequence    uint64
	HasAuthenticatedSequence bool
}

// NotificationSequence returns the state that orders the observation's
// notifications.
func (o *Observation[C]) NotificationSequence() NotificationSequence {
	o.private.mutex.Lock()
	defer o.private.mutex.Unlock()
	return NotificationSequence{
		Observe:                  o.private.obsSequence,
		LastEvent:                o.private.lastEvent,
		AuthenticatedSequence:    o.private.authenticatedSequence,
		HasAuthenticatedSequence: o.private.hasAuthenticatedSequence,
	}
}

func (o *Observation[C]) matchesPeerEndpoint(remoteAddr net.Addr) bool {
	return o.peerEndpoint != "" && remoteAddr != nil && o.peerEndpoint == remoteAddr.String()
}

// Canceled reports whether the observation has ended locally: it was canceled,
// or a response without an Observe option told the client that it is not on
// the server's list of observers (RFC 7641 §3.2). Cleanup is committed by the
// active flag before the observation is removed from the handler, so the flag
// is checked again after the lookup; otherwise a cleanup committed during the
// lookup could be observed as an active observation.
func (o *Observation[C]) Canceled() bool {
	if !o.active.Load() {
		return true
	}
	if hook := o.observationHandler.beforeCanceledLookup; hook != nil {
		hook()
	}
	current, ok := o.observationHandler.GetObservationByToken(o.req.Token)
	return !ok || current != o || !o.active.Load()
}

func newObservation[C Client](req message.Message, observationHandler *Handler[C], observeFunc func(req *pool.Message), respObservationChan chan respObservationMessage) *Observation[C] {
	o := &Observation[C]{
		req:                 req,
		registration:        req,
		respObservationChan: respObservationChan,
		observeFunc:         observeFunc,
		observationHandler:  observationHandler,
	}
	registrationEnd, endRegistration := context.WithCancelCause(context.Background())
	o.registrationEnd = func() context.Context { return registrationEnd }
	o.endRegistration = endRegistration
	o.active.Store(true)
	return o
}

func (o *Observation[C]) handleNotification(r *pool.Message) bool {
	if !codes.IsResponseClassCode(r.Code()) {
		return false
	}
	if !o.active.Load() {
		return false
	}
	if hook := o.observationHandler.beforeHandle; hook != nil {
		hook()
	}
	return o.handle(r)
}

// handle delivers r to observeFunc and reports whether r was matched to the
// observation. It returns false, without delivering r, when a response that
// ended the observation was accepted before r, or when r does not end the
// observation and the observation was canceled since r was admitted. A
// response that ends the observation after a local cancellation, such as a
// response the server sent before it saw the deregistration, is matched but
// not delivered.
func (o *Observation[C]) handle(r *pool.Message) bool {
	hasObserve := r.HasOption(message.Observe)
	unprotected := isUnprotectedError(r)
	if !o.settleRegistration(r, hasObserve, unprotected) {
		// Matched, so not passed on, but not delivered.
		return true
	}
	shouldCleanUp := !hasObserve && !unprotected
	o.callbacks.mutex.Lock()
	if matched, admitted := o.admit(shouldCleanUp); !admitted {
		o.callbacks.mutex.Unlock()
		return matched
	}
	// The sequence check and the hand-off share the lock, so callbacks run in
	// the order the check accepted the notifications.
	notify := o.wantBeNotified(r)
	if shouldCleanUp {
		o.callbacks.ended = true
	}
	logged := o.acceptedLogger(r, notify, unprotected, shouldCleanUp)
	var run bool
	var copyErr error
	if notify {
		run, copyErr = o.enqueue(r, shouldCleanUp)
	}
	o.callbacks.mutex.Unlock()
	if logged != nil {
		logged(copyErr)
	}
	if shouldCleanUp {
		if hook := o.observationHandler.beforeFinalCleanUp; hook != nil {
			hook()
		}
		// End the observation before its last callback runs, which may block.
		o.cleanUp()
	}
	if run {
		o.runCallbacks(r)
	}
	return true
}

// settleRegistration decides the registration with r if it is its first
// response, and reports whether the registration succeeded, so that r may be
// delivered.
func (o *Observation[C]) settleRegistration(r *pool.Message, hasObserve, unprotected bool) bool {
	registration := registrationFailed
	if registrationAccepted(r.Code()) {
		registration = registrationSucceeded
	}
	if o.registrationState.CompareAndSwap(registrationPending, registration) {
		o.respObservationChan <- respObservationMessage{
			code:         r.Code(),
			notSupported: !hasObserve,
			unprotected:  unprotected,
		}
		o.respObservationChan = nil
	}
	return o.registrationState.Load() != registrationFailed
}

// failRegistration ends, with err, the wait of the registration for its first
// response, if it still waits: the block-wise layer refused that response, as
// one over the size limit of received responses, or a response without
// Observe whose blocks did not reassemble, after which no notification comes,
// so it will not be delivered and the wait would otherwise last until the
// context of the request or the connection ends. The registration then fails,
// and a later notification is not delivered. It does nothing once a response
// or the end of the wait decided the registration, and a response that comes
// after it is matched but not delivered (see settleRegistration).
func (o *Observation[C]) failRegistration(err error) {
	if o.claimFailure(err) {
		o.reportFailure(err)
	}
}

// claimFailure decides that the registration fails with err, if there is an
// error and nothing decided the registration before. The caller then calls
// reportFailure.
func (o *Observation[C]) claimFailure(err error) bool {
	return err != nil && o.registrationState.CompareAndSwap(registrationPending, registrationFailed)
}

// reportFailure ends the wait of a registration with err, see claimFailure.
func (o *Observation[C]) reportFailure(err error) {
	o.respObservationChan <- respObservationMessage{err: err}
	o.respObservationChan = nil
	o.endRegistration(err)
}

// registrationWait is the wait of the registration of o for its first
// response, as the block-wise layer reaches it (see
// observationinstance.Registration).
type registrationWait[C Client] struct {
	o *Observation[C]
}

// Fail ends the wait with err, joined with the refusal kept by Refuse, if any,
// see failRegistration.
func (r registrationWait[C]) Fail(err error) {
	if refusal := r.o.keptRefusal(); refusal != nil && err != nil {
		err = errors.Join(refusal, err)
	}
	r.o.failRegistration(err)
}

// Refuse ends the wait with err, or keeps err while the rest of another
// response is fetched. It reports whether it kept err.
func (r registrationWait[C]) Refuse(err error) bool {
	refusal := &r.o.refusal
	refusal.mutex.Lock()
	first := refusal.err == nil
	if first {
		refusal.err = err
	}
	fetching := refusal.fetching > 0
	failed := !fetching && r.o.claimFailure(err)
	kept := fetching && first && r.o.registrationState.Load() == registrationPending
	refusal.mutex.Unlock()
	if failed {
		r.o.reportFailure(err)
	}
	return kept
}

// BeginFetch counts a response whose rest is fetched, unless it is unverified
// and a refusal is kept, or the registration has failed: it reports whether it
// did.
func (r registrationWait[C]) BeginFetch(unverified bool) bool {
	refusal := &r.o.refusal
	refusal.mutex.Lock()
	defer refusal.mutex.Unlock()
	if unverified && refusal.err != nil || r.o.registrationState.Load() == registrationFailed {
		return false
	}
	refusal.fetching++
	return true
}

// EndFetch ends one counted BeginFetch; the last one ends the wait with the
// refusal kept by Refuse, if any.
func (r registrationWait[C]) EndFetch() {
	refusal := &r.o.refusal
	refusal.mutex.Lock()
	refusal.fetching--
	var err error
	if refusal.fetching == 0 {
		err = refusal.err
	}
	failed := r.o.claimFailure(err)
	refusal.mutex.Unlock()
	if failed {
		r.o.reportFailure(err)
	}
}

// Failed reports whether the registration has failed.
func (r registrationWait[C]) Failed() bool {
	return r.o.registrationState.Load() == registrationFailed
}

// keptRefusal returns the refusal that Refuse was called with first, if any.
func (o *Observation[C]) keptRefusal() error {
	o.refusal.mutex.Lock()
	defer o.refusal.mutex.Unlock()
	return o.refusal.err
}

// admit reports whether a response may be delivered, and if not, whether it
// is matched to the observation all the same. final tells whether the
// response ends the observation. The caller holds callbacks.mutex.
func (o *Observation[C]) admit(final bool) (matched, admitted bool) {
	if o.callbacks.ended {
		// A response that ended the observation was accepted before.
		return false, false
	}
	// The active flag is not checked for a response that ends the
	// observation: NewObservation may end an observation whose first
	// response has no Observe option before handle delivers that response.
	if canceled := o.callbacks.canceled; canceled || (!final && !o.active.Load()) {
		// The observation was canceled since the response was admitted.
		return canceled && final, false
	}
	return true, true
}

// acceptedLogger returns a function that logs whether r was accepted, and an
// error copying it, if any, or nil when debugging is off. It reads r at once,
// before another goroutine may get it; the caller holds callbacks.mutex and
// calls the function after it releases the mutex.
func (o *Observation[C]) acceptedLogger(r *pool.Message, notify, unprotected, final bool) func(copyErr error) {
	if o.observationHandler.debug == nil {
		return nil
	}
	observeValue, observeErr := r.Observe()
	if observeErr != nil {
		observeValue = 0
	}
	code, messageID, token := r.Code(), r.MessageID(), append(message.Token(nil), r.Token()...)
	return func(copyErr error) {
		o.observationHandler.debugf("observation: callback accepted=%t unprotected=%t code=%v mid=%d token=%x observe=%v", notify, unprotected, code, messageID, token, observeValue)
		if copyErr != nil {
			o.observationHandler.debugf("observation: cannot copy notification mid=%d token=%x final=%t: %v", messageID, token, final, copyErr)
		}
	}
}

// enqueue hands r over for observeFunc and reports whether the caller must run
// the callbacks. The caller holds callbacks.mutex.
//
// A callback may wait for a response, for example to a request it sends; the
// transport then dispatches further messages from another goroutine. A
// notification that arrives while a callback runs does not wait for it, which
// could deadlock with that response: a copy of it is kept, and once the
// callback returns, observeFunc is called with the copy. Only the newest such
// notification is kept: it supersedes the ones before it (RFC 7641, Section
// 3.4), and a response that ends the observation is the last one accepted. An
// unprotected OSCORE error is not delivered at all (see wantBeNotified), so it
// never replaces a kept notification. The transport keeps ownership of r;
// the copy is released after its callback unless observeFunc hijacks it. The
// copy, body included, is made under callbacks.mutex, which delays other
// dispatches for this observation only.
//
// When the body of r cannot be copied, the error is returned for the caller
// to log: a notification is dropped and the one kept before stays, while a
// response that ends the observation is kept without its body, so that the end
// of the observation still reaches observeFunc.
func (o *Observation[C]) enqueue(r *pool.Message, final bool) (bool, error) {
	if !o.callbacks.running {
		o.callbacks.running = true
		return true, nil
	}
	kept := o.client().AcquireMessage(r.Context())
	// Clone copies the code, token and options before the body.
	err := r.Clone(kept)
	if err != nil {
		if !final {
			o.client().ReleaseMessage(kept)
			return false, err
		}
		kept.SetBody(nil)
	}
	o.releasePending()
	kept.SetMatchedByMessageID(r.MatchedByMessageID())
	kept.SetAnswersRegistration(r.AnswersRegistration())
	o.callbacks.pending = kept
	o.callbacks.pendingGeneration = kept.Generation()
	o.callbacks.pendingFinal = final
	return false, err
}

// releasePending releases the kept notification, if any. The caller holds
// callbacks.mutex.
func (o *Observation[C]) releasePending() {
	if o.callbacks.pending != nil {
		o.client().ReleaseMessage(o.callbacks.pending)
	}
	o.callbacks.pending = nil
	o.callbacks.pendingFinal = false
}

// runCallbacks calls observeFunc with r and then with each kept notification,
// until none is left. When a notification is kept once observeFunc(r)
// returns and the client can start a handler goroutine, the kept
// notifications are delivered from a new goroutine, so that the transport
// finishes the dispatch of r, for example by acknowledging it, without waiting
// for their callbacks. Callbacks still run one at a time: running stays set
// until no kept notification is left.
func (o *Observation[C]) runCallbacks(r *pool.Message) {
	o.observeFunc(r)
	kept, generation, final := o.takePending()
	if kept == nil {
		return
	}
	run := func() { o.runKept(kept, generation, final) }
	if starter, ok := any(o.client()).(interface{ GoReceivedMessageHandler(func()) bool }); ok {
		if !starter.GoReceivedMessageHandler(run) {
			// Received message processing has stopped.
			o.client().ReleaseMessage(kept)
			o.callbacks.mutex.Lock()
			o.releasePending()
			o.callbacks.running = false
			o.callbacks.mutex.Unlock()
		}
		return
	}
	run()
}

// runKept calls observeFunc with kept and then with each notification kept
// meanwhile, until none is left.
func (o *Observation[C]) runKept(kept *pool.Message, generation uint64, final bool) {
	for kept != nil {
		if final {
			// End the observation before its last callback runs: handle,
			// which kept the response, may not have ended it yet.
			o.cleanUp()
		}
		o.observeFunc(kept)
		o.releaseKept(kept, generation)
		kept, generation, final = o.takePending()
	}
}

// takePending takes the kept notification, if any, and clears running when
// none is left. A kept notification is dropped once the observation was
// canceled, unless it ended the observation, or once the connection closed.
func (o *Observation[C]) takePending() (*pool.Message, uint64, bool) {
	o.callbacks.mutex.Lock()
	defer o.callbacks.mutex.Unlock()
	if o.callbacks.pending != nil && (o.client().Context().Err() != nil || o.callbacks.canceled || (!o.active.Load() && !o.callbacks.ended)) {
		o.releasePending()
	}
	kept, generation, final := o.callbacks.pending, o.callbacks.pendingGeneration, o.callbacks.pendingFinal
	o.callbacks.pending = nil
	o.callbacks.pendingFinal = false
	o.callbacks.running = kept != nil
	return kept, generation, final
}

// releaseKept releases a kept notification after its callback, unless the
// callback took it over with Hijack.
func (o *Observation[C]) releaseKept(kept *pool.Message, generation uint64) {
	if releaser, ok := any(o.client()).(interface {
		ReleaseMessageIfNotHijacked(*pool.Message, uint64)
	}); ok {
		releaser.ReleaseMessageIfNotHijacked(kept, generation)
		return
	}
	if !kept.IsHijacked() && kept.Generation() == generation {
		o.client().ReleaseMessage(kept)
	}
}

// cancel ends the observation locally, unless a response already ended it,
// and reports whether it ended it. A response that ends the observation and
// arrives afterwards is not delivered.
func (o *Observation[C]) cancel() bool {
	if !o.markCanceled() {
		return false
	}
	return o.cleanUp()
}

// markCanceled marks the observation canceled locally, so that no response
// is delivered after, unless a response already ended it, and reports
// whether it marked it.
func (o *Observation[C]) markCanceled() bool {
	o.callbacks.mutex.Lock()
	defer o.callbacks.mutex.Unlock()
	if o.callbacks.ended {
		// handle ends the observation before the callback of that response.
		return false
	}
	o.callbacks.canceled = true
	return true
}

// isUnprotectedError reports whether r is an OSCORE error response without
// OSCORE protection: an OSCORE processing error (RFC 8613 section 8.3) or an
// error of a proxy for a proxied OSCORE request. It is not authenticated, so
// a client must not act on it (RFC 8613 Appendix D.5.3).
func isUnprotectedError(r *pool.Message) bool {
	return oscore.IsUnprotectedError(r.Context())
}

func (o *Observation[C]) cleanUp() bool {
	if !o.active.CompareAndSwap(true, false) {
		return false
	}
	removed := o.observationHandler.removeObservation(string(o.req.Token), o)
	if !removed {
		return false
	}
	o.cancelAtClient()
	return true
}

// cancelAtClient lets the client release what it keeps for the observation
// under its token, such as the transfers of its notifications. The token is
// free once the observation is removed, and a later observation, request or
// transfer may reuse it before this runs: a client that implements
// CancelObservationInstance is told which observation ended, and releases
// only what that observation owns.
func (o *Observation[C]) cancelAtClient() {
	switch client := any(o.client()).(type) {
	case interface {
		CancelObservationInstance(message.Token, any)
	}:
		client.CancelObservationInstance(o.req.Token, o)
	case interface{ CancelObservation(message.Token) }:
		client.CancelObservation(o.req.Token)
	}
}

func (o *Observation[C]) client() C {
	return o.observationHandler.client()
}

// Request returns the registration request as sent, with the options the
// transport added. Its Options and Payload are shared with the observation:
// the caller must not modify them.
func (o *Observation[C]) Request() message.Message {
	return o.req
}

func (o *Observation[C]) etag() []byte {
	o.private.mutex.Lock()
	defer o.private.mutex.Unlock()
	return o.private.etag
}

// deregister ends a registration that NewObservation gave up on at the
// server, with the request Cancel sends. Nothing is sent once the connection
// is closed or the observation has already ended, for example because the
// server refused it. The token stays reserved until the deregistration ends,
// so a new registration with the same token can neither take its response nor
// be ended by it.
func (o *Observation[C]) deregister() {
	if !o.active.CompareAndSwap(true, false) {
		return
	}
	cc := o.client()
	o.cancelAtClient()
	key := string(o.req.Token)
	if cc.Context().Err() != nil {
		o.observationHandler.removeObservation(key, o)
		return
	}
	go func() {
		defer o.observationHandler.removeObservation(key, o)
		ctx, cancel := context.WithTimeout(cc.Context(), deregisterTimeout)
		defer cancel()
		req := cc.AcquireMessage(ctx)
		defer cc.ReleaseMessage(req)
		o.setDeregistration(req)
		if resp, err := o.observationHandler.do(req); err == nil {
			cc.ReleaseMessage(resp)
		}
	}()
}

// Cancel removes the observation from the server (RFC 7641 section 3.6) by
// repeating the registration request with Observe set to 1: the same code,
// options and payload, as the caller made it, without the options the
// transport added. Only ETag differs: it is the ETag of the last
// notification, if any. opts change that request: an option of opts replaces
// every option of the registration with the same ID, and several options of
// opts with the same ID are all sent; an ETag in opts replaces the ETag of
// the last notification. Options of the registration that opts does not name
// are kept; they cannot be removed. RFC 7641 section 3.6 lets a
// deregistration differ from the registration in ETag only: an option of opts
// with another ID makes it differ, and a server may then not match it to the
// observation. For recreate observation use Observe.
//
// The response to the deregistration carries no Observe option (RFC 7641
// section 4.1): until it arrives, a response with Observe on the token is
// taken for a late notification. Over UDP and DTLS, a piggybacked response,
// an acknowledgement of the deregistration, is accepted even with Observe.
// A separate response with Observe, sent after an empty acknowledgement, and
// any response with Observe over TCP cannot be told from a late
// notification: against a server that sends one, Cancel waits until ctx is
// done, so pass a ctx with a deadline.
//
// While a call deregisters, the token stays held: Observing reports true, and
// NewObservation with the same token fails with ErrKeyAlreadyExists, so a new
// registration can neither take the response of the deregistration nor be
// ended by it at the server. The observation is no longer active then, so no
// notification is delivered, and the transport handles one as unmatched.
//
// When the deregistration request fails, its response is an unprotected
// OSCORE error, or the server refuses it with a code that tells that it did not
// process it (4.02, 4.08, 4.13, 4.29 or 5.03), Cancel returns the error and the
// next call repeats the deregistration. A server that is overloaded may refuse
// that one too, so a caller that repeats it until Cancel returns nil should
// wait between the calls. It should also give up in the end: a server that
// accepted the deregistration with a response that is too large answers each
// repeated one with 4.13. After any other error response the observation has
// ended. Each call sends the request with its own opts, not those of the call
// that failed: a caller that passed opts passes the same opts again to repeat
// the same deregistration. Cancel returns nil without sending anything when it
// has nothing to deregister: the observation already ended, another call is
// deregistering it, or a failed deregistration can no longer be repeated,
// because the connection is closed or a newer observation holds the token,
// which the deregistration would end at the server instead. A call that runs
// while another one deregisters does not wait for it: if that one fails, a
// later call repeats it.
func (o *Observation[C]) Cancel(ctx context.Context, opts ...message.Option) error {
	failed := false
	// Deferred calls run last in, first out: this one runs last, after the
	// token is released. Were the failure visible while the token is still
	// held, a concurrent Cancel could take it, fail to reserve the token and
	// return nil, and no later call would repeat the deregistration.
	defer func() {
		if failed {
			o.cancelFailed.Store(true)
		}
	}()
	release, ok := o.holdToken()
	if !ok {
		return nil
	}
	defer release()

	req := o.client().AcquireMessage(ctx)
	defer o.client().ReleaseMessage(req)
	o.setDeregistration(req, opts...)
	resp, err := o.observationHandler.do(req)
	if err != nil {
		failed = true
		return err
	}
	defer o.client().ReleaseMessage(resp)
	if resp.Code() != codes.Content && resp.Code() != codes.Valid {
		// An unprotected OSCORE error is not authenticated: anyone on the
		// path could have sent it (RFC 8613 Appendix D.5.3, section 8.4), and
		// a proxy that sent one may or may not have forwarded the request.
		// Whether the server processed the deregistration is unknown, and
		// repeating it is harmless, so the next call repeats it. A server that
		// refused the deregistration still has this client as an observer.
		if isUnprotectedError(resp) || deregistration.IsRefusal(resp.Code()) {
			failed = true
		}
		return fmt.Errorf("unexpected return code(%v)", resp.Code())
	}
	return nil
}

// holdToken ends the observation locally and holds its token while Cancel
// deregisters it, as deregister does; for a failed deregistration it
// reserves the token again to repeat it. It reports false when there is
// nothing to deregister. release removes the observation from the handler,
// only if it still holds the token.
func (o *Observation[C]) holdToken() (release func(), ok bool) {
	if o.cancelFailed.CompareAndSwap(true, false) {
		return o.reserveTokenForRepeat()
	}
	return o.endHoldingToken()
}

// endHoldingToken ends the observation as cancel does, but keeps it in the
// handler, inactive, so that its token stays held until release.
func (o *Observation[C]) endHoldingToken() (release func(), ok bool) {
	// An active observation holds its token: every path that removes it
	// from the handler ends it first.
	if !o.markCanceled() || !o.active.CompareAndSwap(true, false) {
		return nil, false
	}
	o.cancelAtClient()
	return o.releaseToken, true
}

// reserveTokenForRepeat holds the token of the ended observation while Cancel
// repeats its failed deregistration. It fails when the connection is closed,
// or when another observation holds the token: the deregistration would end
// that observation at the server instead. While the token is held, a
// registration with it fails with ErrKeyAlreadyExists, so it cannot start
// between the check and the deregistration. The observation stays inactive,
// so it takes no notification.
func (o *Observation[C]) reserveTokenForRepeat() (release func(), ok bool) {
	if o.client().Context().Err() != nil {
		return nil, false
	}
	if _, loaded := o.observationHandler.observations.LoadOrStore(string(o.req.Token), o); loaded {
		return nil, false
	}
	return o.releaseToken, true
}

// releaseToken removes the observation from the handler if it still holds
// its token.
func (o *Observation[C]) releaseToken() {
	if hook := o.observationHandler.beforeTokenRelease; hook != nil {
		hook()
	}
	o.observationHandler.removeObservation(string(o.req.Token), o)
}

// setDeregistration makes req the registration repeated with Observe set to
// 1 (RFC 7641 section 3.6), with the ETag of the last notification and opts
// as Cancel describes.
func (o *Observation[C]) setDeregistration(req *pool.Message, opts ...message.Option) {
	req.ResetOptionsTo(o.registration.Options)
	req.Remove(message.ETag)
	if etag := o.etag(); len(etag) > 0 {
		_ = req.SetETag(etag) // ignore invalid etag
	}
	// Remove every ID opts set before adding any value, so that opts can
	// carry several values of a repeatable option, and an ETag in opts
	// replaces the one of the last notification.
	removed := make(map[message.OptionID]struct{}, len(opts))
	for _, opt := range opts {
		if _, ok := removed[opt.ID]; ok {
			continue
		}
		removed[opt.ID] = struct{}{}
		req.Remove(opt.ID)
	}
	for _, opt := range opts {
		req.AddOptionBytes(opt.ID, opt.Value)
	}
	req.SetCode(o.registration.Code)
	req.SetObserve(1)
	if len(o.registration.Payload) > 0 {
		req.SetBody(bytes.NewReader(o.registration.Payload))
	}
	req.SetToken(o.registration.Token)
}

func (o *Observation[C]) wantBeNotified(r *pool.Message) bool {
	if isUnprotectedError(r) {
		// Once the observation is registered, an unprotected OSCORE error
		// is not delivered: anyone on the path could have sent it, so it
		// neither ends the observation nor reaches the callback (RFC 8613
		// Appendix D.5.3), and its Observe (RFC 8613 section 4.1.3.5.2) and
		// ETag (class E, RFC 8613 Figure 5) do not change its state. The
		// caller holds callbacks.mutex: acceptedLogger logs it after.
		return false
	}
	obsSequence, err := r.Observe()
	if err != nil {
		return true
	}
	now := time.Now()

	o.private.mutex.Lock()
	defer o.private.mutex.Unlock()
	authenticatedSequence, authenticated := AuthenticatedSequenceNumber(r.Context())
	if authenticated {
		if o.private.hasAuthenticatedSequence && authenticatedSequence <= o.private.authenticatedSequence {
			return false
		}
		o.private.authenticatedSequence = authenticatedSequence
		o.private.hasAuthenticatedSequence = true
	} else if !ValidSequenceNumber(o.private.obsSequence, obsSequence, o.private.lastEvent, now) {
		return false
	}

	o.private.obsSequence = obsSequence
	o.private.lastEvent = now
	if etag, err := r.ETag(); err == nil {
		if cap(o.private.etag) < len(etag) {
			o.private.etag = make([]byte, len(etag))
		}
		if len(o.private.etag) != len(etag) {
			o.private.etag = o.private.etag[:len(etag)]
		}
		copy(o.private.etag, etag)
	}
	return true
}
