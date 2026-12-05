package observation

import (
	"context"
	"errors"
	"fmt"
	"net"
	"sync"
	"time"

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
	cc           C
	observations *coapSync.Map[uint64, *Observation[C]]
	next         HandlerFunc[C]
	do           DoFunc
	debug        func(format string, args ...any)
}

type authenticatedSequenceNumberKey struct{}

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

// AuthenticatedSequenceNumber returns the authenticated sequence number attached to a message.
func AuthenticatedSequenceNumber(ctx context.Context) (uint64, bool) {
	if ctx == nil {
		return 0, false
	}
	sequence, ok := ctx.Value(authenticatedSequenceNumberKey{}).(uint64)
	return sequence, ok
}

func (h *Handler[C]) Handle(w *responsewriter.ResponseWriter[C], r *pool.Message) {
	h.HandleNotificationOrNext(w, r)
}

// HandleNotificationOrNext delivers a notification to its active observation,
// or forwards the message to the next handler. It reports whether an
// observation handled the message.
func (h *Handler[C]) HandleNotificationOrNext(w *responsewriter.ResponseWriter[C], r *pool.Message) bool {
	code, messageID, token := r.Code(), r.MessageID(), r.Token()
	if o, ok := h.observations.Load(r.Token().Hash()); ok {
		if o.handleNotification(r) {
			return true
		}
	}
	if h.debug != nil {
		h.debugf("observation: unmatched notification code=%v mid=%d token=%x; forwarding to next handler", code, messageID, token)
	}
	h.next(w, r)
	return false
}

// HandleNotification delivers a complete notification only while its observation exists.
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
	o, ok := h.observations.Load(r.Token().Hash())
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

func (h *Handler[C]) NewObservation(req *pool.Message, observeFunc func(req *pool.Message)) (*Observation[C], error) {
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
	options, err := req.Options().Clone()
	if err != nil {
		return nil, fmt.Errorf("cannot clone options: %w", err)
	}
	respObservationChan := make(chan respObservationMessage, 1)
	o := newObservation(message.Message{
		Token:   req.Token(),
		Code:    req.Code(),
		Options: options,
	}, h, observeFunc, respObservationChan)
	if peerClient, ok := any(h.cc).(interface{ RemoteAddr() net.Addr }); ok {
		if remoteAddr := peerClient.RemoteAddr(); remoteAddr != nil {
			o.peerEndpoint = remoteAddr.String()
		}
	}
	defer func(err *error) {
		if *err != nil {
			o.cleanUp()
		}
	}(&err)
	if _, loaded := h.observations.LoadOrStore(token.Hash(), o); loaded {
		err = pkgErrors.ErrKeyAlreadyExists
		return nil, err
	}

	resp, err := h.sendRegistration(req, o, respObservationChan)
	if err != nil {
		return nil, err
	}
	if resp.code != codes.Content && resp.code != codes.Valid {
		err = fmt.Errorf("unexpected return code(%v)", resp.code)
		return nil, err
	}
	if resp.notSupported {
		o.cleanUp()
	}
	return o, nil
}

// sendRegistration writes the Observe registration and waits for its first
// response. When it gives up after the request may have reached the server, the
// registration is ended there too (RFC 7641 section 3.6, RFC 8323 section 7.4).
func (h *Handler[C]) sendRegistration(req *pool.Message, o *Observation[C], respObservationChan <-chan respObservationMessage) (respObservationMessage, error) {
	if err := h.cc.WriteMessage(req); err != nil {
		var notSent *requestnotsent.Error
		if !errors.As(err, &notSent) {
			o.deregister()
		}
		return respObservationMessage{}, err
	}
	resp, err := waitForInitialResponse(req.Context(), h.cc.Context(), respObservationChan)
	if err != nil {
		o.deregister()
	}
	return resp, err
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

func (h *Handler[C]) GetObservation(key uint64) (*Observation[C], bool) {
	return h.observations.Load(key)
}

// ForgetObservation removes a local observation without sending a cancellation request.
func (h *Handler[C]) ForgetObservation(token message.Token) bool {
	o, ok := h.GetObservation(token.Hash())
	return ok && o.cleanUp()
}

// GetObservationRequest returns observation request for token
func (h *Handler[C]) GetObservationRequest(token message.Token) (*pool.Message, bool) {
	obs, ok := h.GetObservation(token.Hash())
	if !ok {
		return nil, false
	}
	req := obs.Request()
	msg := h.cc.AcquireMessage(h.cc.Context())
	msg.ResetOptionsTo(req.Options)
	msg.SetCode(req.Code)
	msg.SetToken(req.Token)
	return msg, true
}

func (h *Handler[C]) removeObservation(key uint64, expected *Observation[C]) bool {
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

func NewHandler[C Client](cc C, next HandlerFunc[C], do DoFunc) *Handler[C] {
	return &Handler[C]{
		cc:           cc,
		observations: coapSync.NewMap[uint64, *Observation[C]](),
		next:         next,
		do:           do,
	}
}

type respObservationMessage struct {
	code         codes.Code
	notSupported bool
}

// Observation represents subscription to resource on the server
type Observation[C Client] struct {
	req message.Message
	// peerEndpoint is the remote address captured when the Observe request was
	// sent. Notifications from a different source are not accepted on endpoint-
	// validated dispatch paths, even when their token matches.
	peerEndpoint        string
	observeFunc         func(req *pool.Message)
	respObservationChan chan respObservationMessage
	waitForResponse     atomic.Bool
	active              atomic.Bool
	observationHandler  *Handler[C]

	private struct { // members guarded by mutex
		mutex                    sync.Mutex
		obsSequence              uint32
		lastEvent                time.Time
		authenticatedSequence    uint64
		hasAuthenticatedSequence bool
		etag                     []byte
	}
}

func (o *Observation[C]) matchesPeerEndpoint(remoteAddr net.Addr) bool {
	return o.peerEndpoint != "" && remoteAddr != nil && o.peerEndpoint == remoteAddr.String()
}

func (o *Observation[C]) Canceled() bool {
	_, ok := o.observationHandler.GetObservation(o.req.Token.Hash())
	return !ok
}

func newObservation[C Client](req message.Message, observationHandler *Handler[C], observeFunc func(req *pool.Message), respObservationChan chan respObservationMessage) *Observation[C] {
	o := &Observation[C]{
		req:                 req,
		waitForResponse:     *atomic.NewBool(true),
		respObservationChan: respObservationChan,
		observeFunc:         observeFunc,
		observationHandler:  observationHandler,
	}
	o.active.Store(true)
	return o
}

func (o *Observation[C]) handleNotification(r *pool.Message) bool {
	if !o.active.Load() {
		return false
	}
	// A notification admitted before cleanup may finish after cancellation.
	shouldCleanUp := o.handle(r)
	if shouldCleanUp {
		o.cleanUp()
	}
	return true
}

func (o *Observation[C]) handle(r *pool.Message) bool {
	hasObserve := r.HasOption(message.Observe)
	unprotectedProcessingError := oscore.IsUnprotectedProcessingError(r.Context())
	if o.waitForResponse.CompareAndSwap(true, false) {
		select {
		case o.respObservationChan <- respObservationMessage{
			code:         r.Code(),
			notSupported: !hasObserve,
		}:
		default:
		}
		o.respObservationChan = nil
	}
	notify := o.wantBeNotified(r)
	if o.observationHandler.debug != nil {
		observeValue, observeErr := r.Observe()
		if observeErr != nil {
			observeValue = 0
		}
		o.observationHandler.debugf("observation: callback accepted=%t code=%v mid=%d token=%x observe=%v", notify, r.Code(), r.MessageID(), r.Token(), observeValue)
	}
	if notify {
		o.observeFunc(r)
	}
	return !hasObserve && !unprotectedProcessingError
}

func (o *Observation[C]) cleanUp() bool {
	if !o.active.CompareAndSwap(true, false) {
		return false
	}
	removed := o.observationHandler.removeObservation(o.req.Token.Hash(), o)
	if !removed {
		return false
	}
	if client, supports := any(o.client()).(interface{ CancelObservation(message.Token) }); supports {
		client.CancelObservation(o.req.Token)
	}
	return true
}

func (o *Observation[C]) client() C {
	return o.observationHandler.client()
}

func (o *Observation[C]) Request() message.Message {
	return o.req
}

func (o *Observation[C]) etag() []byte {
	o.private.mutex.Lock()
	defer o.private.mutex.Unlock()
	return o.private.etag
}

// deregister ends a registration that NewObservation gave up on at the server.
// Nothing is sent once the connection is closed.
func (o *Observation[C]) deregister() {
	o.cleanUp()
	cc := o.client()
	if cc.Context().Err() != nil {
		return
	}
	go func() {
		ctx, cancel := context.WithTimeout(cc.Context(), deregisterTimeout)
		defer cancel()
		req := cc.AcquireMessage(ctx)
		defer cc.ReleaseMessage(req)
		req.ResetOptionsTo(o.req.Options)
		req.SetCode(o.req.Code)
		req.SetObserve(1)
		req.SetToken(o.req.Token)
		if resp, err := o.observationHandler.do(req); err == nil {
			cc.ReleaseMessage(resp)
		}
	}()
}

// Cancel remove observation from server. For recreate observation use Observe.
func (o *Observation[C]) Cancel(ctx context.Context, opts ...message.Option) error {
	if !o.cleanUp() {
		// observation was already cleanup
		return nil
	}

	req := o.client().AcquireMessage(ctx)
	defer o.client().ReleaseMessage(req)
	req.ResetOptionsTo(opts)
	req.SetCode(codes.GET)
	req.SetObserve(1)
	if path, err := o.req.Options.Path(); err == nil {
		if err := req.SetPath(path); err != nil {
			return fmt.Errorf("cannot set path(%v): %w", path, err)
		}
	}
	req.SetToken(o.req.Token)
	etag := o.etag()
	if len(etag) > 0 {
		_ = req.SetETag(etag) // ignore invalid etag
	}
	resp, err := o.observationHandler.do(req)
	if err != nil {
		return err
	}
	defer o.client().ReleaseMessage(resp)
	if resp.Code() != codes.Content && resp.Code() != codes.Valid {
		return fmt.Errorf("unexpected return code(%v)", resp.Code())
	}
	return nil
}

func (o *Observation[C]) wantBeNotified(r *pool.Message) bool {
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
