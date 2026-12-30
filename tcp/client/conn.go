package client

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net"
	"sync"
	"time"

	"github.com/plgd-dev/go-coap/v3/internal/deregistration"
	"github.com/plgd-dev/go-coap/v3/internal/observationidentity"
	"github.com/plgd-dev/go-coap/v3/internal/observationinstance"
	"github.com/plgd-dev/go-coap/v3/internal/oscoreorigin"
	"github.com/plgd-dev/go-coap/v3/internal/oscoreregistration"
	"github.com/plgd-dev/go-coap/v3/internal/otherexchange"
	"github.com/plgd-dev/go-coap/v3/internal/protectedtokens"
	"github.com/plgd-dev/go-coap/v3/internal/requestnotsent"
	"github.com/plgd-dev/go-coap/v3/internal/responseadmission"
	"github.com/plgd-dev/go-coap/v3/internal/writecontext"
	"github.com/plgd-dev/go-coap/v3/message"
	"github.com/plgd-dev/go-coap/v3/message/codes"
	"github.com/plgd-dev/go-coap/v3/message/pool"
	coapNet "github.com/plgd-dev/go-coap/v3/net"
	"github.com/plgd-dev/go-coap/v3/net/blockwise"
	"github.com/plgd-dev/go-coap/v3/net/client"
	limitparallelrequests "github.com/plgd-dev/go-coap/v3/net/client/limitParallelRequests"
	"github.com/plgd-dev/go-coap/v3/net/monitor/inactivity"
	"github.com/plgd-dev/go-coap/v3/net/observation"
	"github.com/plgd-dev/go-coap/v3/net/oscore"
	"github.com/plgd-dev/go-coap/v3/net/responsewriter"
	coapErrors "github.com/plgd-dev/go-coap/v3/pkg/errors"
	coapSync "github.com/plgd-dev/go-coap/v3/pkg/sync"
	"github.com/plgd-dev/go-coap/v3/pkg/sync/atomic"
)

type InactivityMonitor interface {
	Notify()
	CheckInactivity(now time.Time, cc *Conn)
}

type TCPSignalReceivedHandler func(codes.Code)

type (
	HandlerFunc                 = func(*responsewriter.ResponseWriter[*Conn], *pool.Message)
	ErrorFunc                   = func(error)
	EventFunc                   = func()
	GetMIDFunc                  = func() int32
	CreateInactivityMonitorFunc = func() InactivityMonitor
	RequestMonitorFunc          = func(cc *Conn, req *pool.Message) (drop bool, err error)
)

type Notifier interface {
	Notify()
}

// Conn represents a virtual connection to a conceptual endpoint, to perform COAPs commands.
type Conn struct {
	// edhocMessage3Carriers holds, by token, the exchanges of requests that
	// carried the EDHOC message_3 of their context until their Do returns
	// (see abandonEDHOCMessage3).
	edhocMessage3Carriers sync.Map
	// deregistrations holds the tokens of deregistrations in flight.
	deregistrations *deregistration.Tracker

	*client.Client[*Conn]
	session                         *Session
	observationHandler              *observation.Handler[*Conn]
	processReceivedMessage          func(req *pool.Message, cc *Conn, handler HandlerFunc)
	tokenHandlerContainer           *coapSync.Map[string, HandlerFunc]
	pongHandlerContainer            *coapSync.Map[string, HandlerFunc]
	tokenlessHandler                client.TokenlessHandler[HandlerFunc]
	blockWise                       *blockwise.BlockWise[*Conn]
	blockwiseSZX                    blockwise.SZX
	peerMaxMessageSize              atomic.Uint32
	disablePeerTCPSignalMessageCSMs bool
	tcpSignalReceivedHandler        TCPSignalReceivedHandler
	handlerMutex                    sync.RWMutex
	peerBlockWiseTranferEnabled     atomic.Bool

	receivedMessageReader *client.ReceivedMessageReader[*Conn]

	oscoreProcessor       *oscore.Processor
	oscoreErrorResponses  bool
	oscoreExchangeTimeout time.Duration
	oscoreNow             func() time.Time
	oscoreMu              sync.Mutex
	oscoreExchanges       oscore.ExchangeTracker[tcpOSCOREExchange]
	// A zero expiry means a live Do or Observe consumer still awaits a response.
	oscoreRequiredResponses oscore.ResponseRequirements
	// oscoreRegistrationOwners holds, by token, the observation that each
	// Observe registration in oscoreRequiredResponses registers, so that the
	// end of an observation releases only its own requirements.
	oscoreRegistrationOwners map[string]map[oscore.Exchange]any
	oscoreObservations       map[string]tcpOSCORERequestContext
	// oscoreWritingCarriers holds the exchanges of requests that carry EDHOC
	// message_3 and are being written, each with whether its exchange was
	// released meanwhile (see releaseEDHOCMessage3CarriersLocked).
	oscoreWritingCarriers map[oscore.Exchange]bool
	// oscoreDoConsumers holds, by token, the doInternal calls that wrote a
	// protected request with the token and still await its response. The
	// token stays in use until each of them ends, also after an unprotected
	// error response has removed the exchange and its response requirement.
	oscoreDoConsumers map[string]map[*tcpOSCOREDoConsumer]struct{}
	// oscorePlaintextWrites counts, by token, the plaintext requests that
	// passed the token check and are being written. A protected request
	// with the token is not written meanwhile, so that it cannot reach the
	// wire before them and await its response while they are sent.
	oscorePlaintextWrites map[string]int
	// oscorePlaintextRequests holds, by token, the last plaintext request
	// that an endpoint with PlaintextDisabled sent as its PlaintextAllowlist
	// permits, until a protected request takes the token: only a response to
	// such a request may come in plaintext.
	oscorePlaintextRequests map[string]*tcpOSCOREPlaintextRequest
	// unmatchedResponseHandler is the handler of the connection that the
	// observation handler passes the responses it does not match to.
	unmatchedResponseHandler HandlerFunc
	// oscoreObservationGeneration is the generation of the observation
	// stored last in oscoreObservations (see storeObservationLocked).
	oscoreObservationGeneration uint64
	// oscoreRequestArrivals numbers the requests in the order
	// they arrive (see tcpOSCORERequestContext.arrival).
	oscoreRequestArrivals atomic.Uint64
	// oscoreProtectedTokens remembers the tokens of protected requests
	// whose responses may still be sent outside the handler's response (see
	// protectObservationResponse).
	oscoreProtectedTokens *protectedtokens.Records[tcpPendingOSCOREResponse]
	// oscoreManagedRegistrations marks the tokens of the registrations that
	// doObserve is sending.
	oscoreManagedRegistrations oscoreRegistrationMarks
	// beforeOSCORERegistrationOwnerLookup and
	// afterOSCORERegistrationOwnerLookup, when set, run before and after the
	// owner of a registration is looked up, before the registration is
	// published. Tests only.
	beforeOSCORERegistrationOwnerLookup func()
	afterOSCORERegistrationOwnerLookup  func()
	// afterOSCORERequestWriteFailed, when set, runs once the write of a
	// protected request failed, before the failure is handled. Tests only.
	afterOSCORERequestWriteFailed func()
	// beforeOSCORERequestUnsent, when set, runs once the failed write of a
	// protected request, whose exchange is given, was rolled back, before
	// the request gives its EDHOC message_3 back or is abandoned. Tests only.
	beforeOSCORERequestUnsent func(exchange oscore.Exchange)
	// beforeOSCOREExchangePublication, when set, runs before a protected
	// request publishes its exchange. Tests only.
	beforeOSCOREExchangePublication func()
	// afterDoCleanup, when set, runs at the end of the cleanup of a Do, as it
	// stops waiting for its response. Tests only.
	afterDoCleanup func()
	// atDoStart, when set, runs as a Do starts, once block-wise transfer
	// shares its request. Tests only.
	atDoStart func()
}

type tcpOSCOREExchange struct {
	context        *oscore.Context
	exchange       oscore.Exchange
	observe        bool
	expires        time.Time
	cancelContext  *oscore.Context
	cancelExchange oscore.Exchange
	cancelExpires  time.Time
	// answered reports that exchange got its final response while an Observe
	// cancellation was pending: the entry is kept only for the response to
	// the cancellation, and responses are no longer verified with exchange.
	answered bool
	// released reports that the observation that exchange registers has
	// ended at the client: the entry is kept only until it expires, for the
	// responses that are still in flight and for an Observe cancellation that
	// may follow, and a notification does not make it active again.
	released bool
	// registration is shared by the copies of the entry of an Observe
	// registration, also those taken before a response is verified, so that
	// they see when the observation ends (see tcpOSCOREResponseWait).
	registration *tcpOSCORERegistrationState
	// cancelWait is the wait of the Do that sent the Observe cancellation
	// exchange, or nil when it was sent without one.
	cancelWait *tcpOSCOREDoWait
	// owner is the observation that the exchange registers, as the
	// observation handler knows it, or nil.
	owner any
	// wait is what a response verified with exchange is bound to when
	// exchange registers no observation (see tcpOSCOREResponseWaitOf), or nil.
	wait *tcpOSCOREResponseWait
}

// tcpOSCORERegistrationState is what the copies of the entry of an Observe
// registration share.
type tcpOSCORERegistrationState struct {
	// released reports that the observation has ended at the client, as
	// tcpOSCOREExchange.released does.
	released atomic.Bool
}

// tcpOSCOREResponseWait tells when a response verified with the exchange of an
// Observe registration, with its cancellation, or with the exchange of another
// request that a Do sent, answers no request in flight (see
// observationinstance.WithExchange). A block-wise continuation has the wait of
// the response it continues. The connection keeps the first two verifiable
// after the observation ended, and after Cancel returned, and the exchange of
// a continuation after its Do returned, while the token is free for the
// caller: a later Do or observation that reuses the token must not take such a
// response. It is checked as the response is dispatched, not as it is
// verified, since a response may wait between the two (see
// WithProcessReceivedMessageFunc).
type tcpOSCOREResponseWait struct {
	// request is the wait of the Do that sent the request, when it neither
	// registers nor cancels an observation, or nil; the fields below are for
	// the others. A plaintext deregistration has owner too: it is the
	// observation that the response ends when the Do has returned.
	request observationinstance.Do
	// deadline is the deadline of the request of that Do, or zero.
	deadline time.Time
	// registration is the state of the registration, or nil.
	registration *tcpOSCORERegistrationState
	// owner is the observation that the registration registers, as
	// tcpOSCOREExchange.owner, or nil. It tells that the observation ended
	// also once the entry is gone, e.g. after a final response, when its
	// release finds nothing to mark.
	owner any
	// cancelWait is the wait of the Do that sent the cancellation, or nil.
	cancelWait *tcpOSCOREDoWait
	// observations is the observation handler of the connection, used to
	// tell whether owner, an observation that has ended, still holds token
	// while Cancel deregisters it, or nil. Cancel may start after the response
	// was verified, so it is not known then.
	observations *observation.Handler[*Conn]
	// token is the token of owner, set with observations.
	token message.Token
	// usedCancelExchange reports that the response was verified with the
	// cancellation.
	usedCancelExchange bool
}

// Returned reports whether the response answers no request in flight. While
// the Do of the cancellation waits, the response may answer it. Otherwise a
// response verified with the registration answers none once the observation
// has ended. One verified with the cancellation answers none once the Do that
// waited for it has returned and the observation has ended. Until then it is
// answered as usual: a cancellation sent without a Do, e.g. with
// WriteMessage, gets its response at the handler of the connection, and a
// late response to a cancellation of an observation that has not ended ends
// it in the observation handler; the token is still in use then, so a later
// Do that reuses it is the error of the caller. The same holds for a
// registration without an owner, e.g. one sent with Do, whose deregistration
// Do timed out: nothing ends at the client then, so a late response to it is
// not counted as returned, and a later Do that reuses the token may take it,
// as the token is still in use. A response verified with the registration
// of an observation that still holds its token while Cancel deregisters it
// may answer that Cancel, also when it was verified before Cancel sent the
// cancellation: no other request may use the token then. Once the token is
// released it reports true; only a repeated Cancel, which reserves the token
// again for the same observation, makes it report false again.
func (w tcpOSCOREResponseWait) Returned() bool {
	if w.request != nil {
		return w.request.Returned() && w.endsNoObservation()
	}
	if w.cancelWait != nil && !w.cancelWait.returned.Load() {
		return false
	}
	if w.usedCancelExchange && w.cancelWait == nil {
		return false
	}
	if !w.usedCancelExchange && w.observations != nil && w.observations.HoldsToken(w.token, w.owner) {
		return false
	}
	return w.observationEnded()
}

// Expired reports whether the deadline of the Do that waits for the response
// has passed, so that Returned reports true once that Do returns (see
// observationinstance.ExpiringDo).
func (w tcpOSCOREResponseWait) Expired() bool {
	if w.request != nil {
		return deadlinePassed(w.deadline) && w.endsNoObservation()
	}
	return w.cancelWait != nil && deadlinePassed(w.cancelWait.deadline) && w.observationEnded()
}

// endsNoObservation reports whether a response to request ends no observation
// that is still active: request deregisters none, or it has ended.
func (w tcpOSCOREResponseWait) endsNoObservation() bool {
	return w.owner == nil || w.observationEnded()
}

// AnswersRegistration reports whether the response was verified with the
// registration, or continues such a response, and not with its cancellation or
// with another request that a Do sent (see
// observationinstance.WithRegistrationAnswer).
func (w tcpOSCOREResponseWait) AnswersRegistration() bool {
	return w.request == nil && !w.usedCancelExchange
}

// deadlinePassed reports whether deadline, if there is one, has passed, as
// the entry of a request in the block-wise layer tells it.
func deadlinePassed(deadline time.Time) bool {
	return !deadline.IsZero() && time.Now().After(deadline)
}

// deadlineOf returns the deadline of ctx, or zero when it has none.
func deadlineOf(ctx context.Context) time.Time {
	deadline, _ := ctx.Deadline()
	return deadline
}

// tcpOSCOREVerifiedObservationKey is the key of the observation, in the
// context of a response, whose registration verified the response.
type tcpOSCOREVerifiedObservationKey struct{}

// verifiedTCPOSCOREObservation returns the observation whose registration
// verified r, if it is known.
func verifiedTCPOSCOREObservation(r *pool.Message) (any, bool) {
	if r.Context() == nil {
		return nil, false
	}
	owner := r.Context().Value(tcpOSCOREVerifiedObservationKey{})
	return owner, owner != nil
}

// observationEnded reports whether the observation of the registration has
// ended at the client.
func (w tcpOSCOREResponseWait) observationEnded() bool {
	return w.registration != nil && w.registration.released.Load() ||
		w.owner == endedOSCORERegistrationOwner || observationinstance.Ended(w.owner)
}

// errTCPOSCOREExchangeAnswered is returned for a response that only the
// answered exchange of an entry could verify.
var errTCPOSCOREExchangeAnswered = fmt.Errorf("%w: OSCORE exchange already answered", oscore.ErrNoSecurityContext)

// activeObservation reports whether e belongs to an observation that has
// received a protected notification and has not been canceled.
func (e tcpOSCOREExchange) activeObservation() bool {
	return e.observe && e.expires.IsZero()
}

// answersLaterRequest reports whether e has neither the exchange of an Observe
// registration nor that of a continuation of a response to one, but that of
// another request, such as the deregistration, that a Do sent.
func (e tcpOSCOREExchange) answersLaterRequest() bool {
	return !e.observe && e.wait != nil && !e.wait.AnswersRegistration()
}

// pendingCancellation reports whether e has an Observe cancellation whose
// response may still arrive at now.
func (e tcpOSCOREExchange) pendingCancellation(now time.Time) bool {
	return e.cancelContext != nil && (e.cancelExpires.IsZero() || now.Before(e.cancelExpires))
}

type (
	// tcpOSCORECancellationWaitKey is the key of the wait of a Do for the
	// response to its Observe cancellation in the context of its request.
	tcpOSCORECancellationWaitKey struct{}
	tcpOSCORERequestContextKey   struct{}
	tcpOSCORERequestConsumerKey  struct{}
	tcpOSCOREDoConsumerKey       struct{}
	// tcpOSCOREDoWaitKey is the key of the *tcpOSCOREDoWait of the Do that
	// sends a request in the context of the request.
	tcpOSCOREDoWaitKey struct{}
	// tcpOSCOREResponseWaitKey is the key of the tcpOSCOREResponseWait of a
	// response in its context.
	tcpOSCOREResponseWaitKey        struct{}
	tcpOSCOREBlockwiseConsumerKey   struct{}
	tcpOSCOREResponseRequirementKey struct{}
)

const tcpOSCOREObserveCancelBackstop = 247 * time.Second

// pingWriteTimeout bounds the write of a Ping when WriteTimeout is disabled.
// The keepalive sends Pings from the periodic expiration check, which a peer
// that stops reading must not stall. A variable, so tests can shorten it.
var pingWriteTimeout = 5 * time.Second

// tcpPlaintextRequestContextKey is the key of a plaintext request in its context:
// a tcpOSCORERequestContext without context and exchange.
type tcpPlaintextRequestContextKey struct{}

type tcpOSCORERequestContext struct {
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
}

type tcpOSCOREBlockwiseConsumer struct {
	mu        sync.Mutex
	exchanges map[string]map[oscore.Exchange]struct{}
}

func (c *tcpOSCOREBlockwiseConsumer) retain(token string, exchange oscore.Exchange) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.exchanges == nil {
		c.exchanges = make(map[string]map[oscore.Exchange]struct{})
	}
	if c.exchanges[token] == nil {
		c.exchanges[token] = make(map[oscore.Exchange]struct{})
	}
	c.exchanges[token][exchange] = struct{}{}
}

func (c *tcpOSCOREBlockwiseConsumer) snapshot() map[string]map[oscore.Exchange]struct{} {
	c.mu.Lock()
	defer c.mu.Unlock()
	exchanges := make(map[string]map[oscore.Exchange]struct{}, len(c.exchanges))
	for token, tracked := range c.exchanges {
		exchanges[token] = make(map[oscore.Exchange]struct{}, len(tracked))
		for exchange := range tracked {
			exchanges[token][exchange] = struct{}{}
		}
	}
	return exchanges
}

func tcpOSCOREResponseNeedsPartialIV(binding tcpOSCORERequestContext, options message.Options) bool {
	return binding.exchange.IsObserve() || options.HasOption(message.Observe) ||
		options.HasOption(message.QBlock1) || options.HasOption(message.QBlock2)
}

type ConnOptions struct {
	CreateBlockWise   func(cc *Conn) *blockwise.BlockWise[*Conn]
	InactivityMonitor InactivityMonitor
	RequestMonitor    RequestMonitorFunc
}

type Option = func(opts *ConnOptions)

// WithBlockWise enables block-wise transfer for the connection.
func WithBlockWise(createBlockWise func(cc *Conn) *blockwise.BlockWise[*Conn]) Option {
	return func(opts *ConnOptions) {
		opts.CreateBlockWise = createBlockWise
	}
}

// WithInactivityMonitor enables inactivity monitor for the connection.
func WithInactivityMonitor(inactivityMonitor InactivityMonitor) Option {
	return func(opts *ConnOptions) {
		opts.InactivityMonitor = inactivityMonitor
	}
}

// WithRequestMonitor enables request monitoring for the connection.
//
// It is called for each CoAP message received from the peer before it is
// processed, once the message has been decoded and, if it is a protected
// request, OSCORE has unprotected it, so the monitor sees the decrypted
// request. This includes a request that is then rejected because it carries an
// unrecognized critical option (RFC 7252, section 5.4.1): the monitor runs
// before the 4.02 Bad Option response is produced, so its verdict applies to
// that request too. Earlier versions rejected such a request without calling
// the monitor. It is not called for a malformed message, which closes the
// connection, nor for a request that OSCORE processing rejects: a protected
// one, or, with an IncomingRequestHook and a plaintext policy other than
// PlaintextOnly, a request of any request code that carries the EDHOC option
// without the OSCORE option, which gets the 4.00 (Bad Request) that RFC 9668,
// Section 3.3.1 requires whatever the monitor would decide. With PlaintextOnly
// such a request is plaintext and reaches the monitor.
//
// If it returns an error, the connection is closed; this also applies to a
// request with an unrecognized critical option, which was answered with 4.02
// before. If it returns true, the message is dropped and no response is sent
// for it, not even the 4.02 Bad Option for a request with an unrecognized critical option.
//
// The request is borrowed: the monitor must not modify it, and must not keep
// it, or anything that refers to its data, after it returns.
func WithRequestMonitor(requestMonitor RequestMonitorFunc) Option {
	return func(opts *ConnOptions) {
		opts.RequestMonitor = requestMonitor
	}
}

// NewConn creates connection over session and observation.
func NewConn(
	connection *coapNet.Conn,
	createBlockWise func(cc *Conn) *blockwise.BlockWise[*Conn],
	inactivityMonitor InactivityMonitor,
	cfg *Config,
) *Conn {
	return NewConnWithOpts(connection, cfg, WithBlockWise(createBlockWise), WithInactivityMonitor(inactivityMonitor))
}

func NewConnWithOpts(connection *coapNet.Conn, cfg *Config, opts ...Option) *Conn {
	if cfg.GetToken == nil {
		cfg.GetToken = message.GetToken
	}
	cfgOpts := ConnOptions{
		CreateBlockWise: func(*Conn) *blockwise.BlockWise[*Conn] {
			return nil
		},
		InactivityMonitor: inactivity.NewNilMonitor[*Conn](),
		RequestMonitor: func(*Conn, *pool.Message) (bool, error) {
			return false, nil
		},
	}
	for _, o := range opts {
		o(&cfgOpts)
	}
	cc := Conn{
		tokenHandlerContainer:           coapSync.NewMap[string, HandlerFunc](),
		pongHandlerContainer:            coapSync.NewMap[string, HandlerFunc](),
		deregistrations:                 deregistration.NewTracker(),
		blockwiseSZX:                    cfg.BlockwiseSZX,
		disablePeerTCPSignalMessageCSMs: cfg.DisablePeerTCPSignalMessageCSMs,
		oscoreProcessor:                 cfg.OSCORE,
		oscoreErrorResponses:            cfg.OSCOREErrorResponses,
		oscoreExchangeTimeout:           cfg.OSCOREExchangeTimeout,
		oscoreExchanges:                 oscore.NewExchangeTracker[tcpOSCOREExchange](),
		oscoreRequiredResponses:         oscore.NewResponseRequirements(),
		oscoreObservations:              make(map[string]tcpOSCORERequestContext),
		oscoreProtectedTokens:           protectedtokens.New[tcpPendingOSCOREResponse](MaxOSCOREProtectedTokens, tcpOSCOREProtectedTokenLifetime),
	}
	// Copy the processor once: the connection must not follow later changes
	// of cfg, which NewConnWithOpts does not own.
	if process := cfg.ProcessReceivedMessage; process != nil {
		cc.processReceivedMessage = func(req *pool.Message, cc *Conn, handler HandlerFunc) {
			process(req, cc, handler)
		}
	}
	limitParallelRequests := limitparallelrequests.New(cfg.LimitClientParallelRequests, cfg.LimitClientEndpointParallelRequests, cc.do, cc.doObserve,
		limitparallelrequests.WithDestination(cc.RemoteAddr),
		limitparallelrequests.WithBeforeWait(cc.handOffBeforeWait))
	cc.unmatchedResponseHandler = cc.separatingOtherExchanges(cc.replacingReservedClassReplies(cfg.Handler))
	cc.observationHandler = observation.NewHandler(&cc, cc.unmatchedResponseHandler, limitParallelRequests.Do)
	cc.Client = client.New(&cc, cc.observationHandler, cfg.GetToken, limitParallelRequests)
	cc.blockWise = cfgOpts.CreateBlockWise(&cc)
	session := newSession(sessionConfig{
		ctx: cfg.Ctx, connection: connection, maxMessageSize: cfg.MaxMessageSize,
		errors: cfg.Errors, disableTCPSignalMessageCSM: cfg.DisableTCPSignalMessageCSM,
		closeSocket: cfg.CloseSocket, inactivityMonitor: cfgOpts.InactivityMonitor,
		requestMonitor: cfgOpts.RequestMonitor, connectionCacheSize: cfg.ConnectionCacheSize,
		messagePool: cfg.MessagePool, writeTimeout: cfg.WriteTimeout,
	})
	cc.session = session
	if cc.processReceivedMessage == nil {
		cc.processReceivedMessage = processReceivedMessage
	}
	cc.receivedMessageReader = client.NewReceivedMessageReader(&cc, cfg.ReceivedMessageQueueSize)
	// No Pong can arrive once the connection is closed: drop the handlers of
	// the pending Pings, which a caller of AsyncPing may never cancel.
	session.AddOnClose(func() { cc.pongHandlerContainer.LoadAndDeleteAll() })
	return &cc
}

func processReceivedMessage(req *pool.Message, cc *Conn, handler HandlerFunc) {
	cc.ProcessReceivedMessageWithHandler(req, handler)
}

func (cc *Conn) ProcessReceivedMessage(req *pool.Message) {
	// Every code of a response class is checked, 2.00 included: handleResponse
	// gives any of them to the handler of the request with that token, so a
	// response that skipped this check would reach it unauthenticated.
	if cc.oscoreProcessor != nil && codes.IsResponseClassCode(req.Code()) {
		if err := cc.unprotectResponse(req); err != nil {
			cc.session.errors(fmt.Errorf("cannot unprotect OSCORE response: %w", err))
			cc.session.messagePool.ReleaseMessage(req)
			return
		}
	}
	cc.processReceivedMessage(req, cc, cc.handle)
}

func (cc *Conn) Session() *Session {
	return cc.session
}

// Close closes connection without wait of ends Run function.
func (cc *Conn) Close() error {
	err := cc.session.Close()
	if errors.Is(err, net.ErrClosed) {
		return nil
	}
	return err
}

func (cc *Conn) doInternal(req *pool.Message) (_ *pool.Message, err error) {
	if cc.atDoStart != nil {
		cc.atDoStart()
	}
	// A deregistration is recorded before its response handler is registered
	// and until that handler is removed (see
	// deregistration.LoadResponseHandler).
	defer cc.deregistrations.Start(req)()
	respChan, removeHandler, err := client.RegisterResponseHandler(req.Token(), cc.tokenHandlerContainer, &cc.tokenlessHandler)
	if err != nil {
		return nil, err
	}
	originalContext := req.Context()
	consumer := &tcpOSCOREDoConsumer{conn: cc}
	wait := &tcpOSCOREDoWait{}
	doContext := context.WithValue(requestContextOrBackground(req), tcpOSCORERequestConsumerKey{}, true)
	doContext = context.WithValue(doContext, tcpOSCOREDoConsumerKey{}, consumer)
	req.SetContext(context.WithValue(doContext, tcpOSCOREDoWaitKey{}, wait))
	defer func() {
		// A response verified with the exchange of req is not delivered by
		// the token once the handler is removed (see tcpOSCOREResponseWait).
		wait.returned.Store(true)
		consumer.returned.Store(true)
		// The rest of the response that a block-wise continuation fetches
		// is not delivered by the token once the handler is removed (see
		// blockwise.EndResponseWait).
		blockwise.EndResponseWait(req.Context())
		// Likewise, a response verified with an Observe cancellation of req
		// is not delivered by the token once the handler is removed (see
		// tcpOSCOREResponseWait).
		endTCPOSCORECancellationWait(req)
		err = removeHandler(err)
		cc.releaseTCPOSCOREDoConsumer(consumer)
		if !hasTCPOSCOREBlockwiseConsumer(req) {
			cc.releaseTCPOSCOREResponseRequirement(req)
		}
		// req belongs to the caller, who may send it again: it must not
		// stay marked as a request that a Do waits for. Block-wise
		// transfer gives a request it sends back with the context it had
		// itself, once the transfer no longer shares it; changing it here
		// would race with the transfer copying it for a response.
		if !blockwise.SentByDo(originalContext) {
			req.SetContext(originalContext)
		}
		if cc.afterDoCleanup != nil {
			cc.afterDoCleanup()
		}
	}()

	if err = cc.writeMessage(req); err != nil {
		return nil, fmt.Errorf("cannot write request: %w", err)
	}
	cc.retainTCPOSCOREResponseRequirement(req)

	cc.receivedMessageReader.TryToReplaceLoop()

	select {
	case <-req.Context().Done():
		return nil, req.Context().Err()
	case <-cc.session.Context().Done():
		return nil, fmt.Errorf("connection was closed: %w", cc.Context().Err())
	case resp := <-respChan:
		return resp, nil
	case <-blockwise.ResponseFailed(req.Context()):
		return nil, blockwise.ResponseError(req.Context())
	}
}

// Do sends an coap message and returns an coap response.
//
// An error is returned if by failure to speak COAP (such as a network connectivity problem).
// Any status code doesn't cause an error.
//
// Caller is responsible to release request and response.
func (cc *Conn) do(req *pool.Message) (*pool.Message, error) {
	// Once the whole request, all its blocks included, is done, requests
	// held back while it carried EDHOC message_3 unanswered can go.
	defer cc.abandonEDHOCMessage3(req.Token())
	if !cc.peerBlockWiseTranferEnabled.Load() || cc.blockWise == nil {
		return cc.doInternal(req)
	}
	requestContext := req.Context()
	if requestContext == nil {
		requestContext = context.Background()
	}
	consumer := &tcpOSCOREBlockwiseConsumer{}
	req.SetContext(context.WithValue(requestContext, tcpOSCOREBlockwiseConsumerKey{}, consumer))
	defer func() {
		cc.releaseTCPOSCOREBlockwiseConsumer(consumer)
		req.SetContext(requestContext)
	}()
	resp, err := cc.blockWise.Do(req, cc.blockwiseSZX, cc.session.maxMessageSize, cc.RemoteAddr(), cc.doInternal)
	if err != nil {
		return nil, err
	}
	return resp, nil
}

func (cc *Conn) writeMessage(req *pool.Message) error {
	if cc.oscoreProcessor != nil && requiresOSCORERequestProcessing(req.Code()) {
		// A message whose code has a reserved class, which OSCORE does not
		// protect, fails rather than being sent in plaintext.
		return cc.writeProtectedRequest(req)
	}
	if cc.oscoreProcessor != nil && codes.IsResponseClassCode(req.Code()) {
		notSent, err := cc.protectObservationResponse(req)
		if err != nil {
			return &client.RequestNotSentError{Err: err}
		}
		err = cc.writeAdmitted(req)
		// No byte of the frame was written, so the peer did not get req: its
		// request may still be answered (see commitSeparateResponse). A frame
		// whose write has started may have reached the peer.
		var unsent *client.RequestNotSentError
		if notSent != nil && errors.As(err, &unsent) && notSent() {
			err = errNotSentAndEnded(err)
		}
		return err
	}
	return cc.writeAdmitted(req)
}

// writeAdmitted writes req, which is protected if it must be: a continuation
// may read the rest of its Block-wise transfer from now on. A protected one
// whose transfer is gone is not sent (see responseadmission.Admit).
func (cc *Conn) writeAdmitted(req *pool.Message) error {
	if err := responseadmission.Admit(req.Context()); err != nil && req.HasOption(message.OSCORE) {
		return &client.RequestNotSentError{Err: err}
	}
	return cc.session.WriteMessage(req)
}

func poolMessageToOSCOREMessage(msg *pool.Message) (message.Message, error) {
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

// writeProtectedRequest protects req and writes it. An error before the write,
// such as oscore.ErrTokenInUse, is a client.RequestNotSentError, so a
// tokenless Do that gets it does not block later tokenless requests.
func (cc *Conn) writeProtectedRequest(req *pool.Message) error {
	original, err := poolMessageToOSCOREMessage(req)
	if err != nil {
		return &client.RequestNotSentError{Err: fmt.Errorf("read request for OSCORE: %w", err)}
	}
	protected, securityContext, exchange, err := cc.protectTCPRequest(req, original)
	if err != nil {
		return &client.RequestNotSentError{Err: err}
	}
	key := oscore.ExchangeTrackerKey(req.Token())
	if securityContext == nil {
		return cc.writePlaintextRequest(req, key)
	}
	observeValue, observeErr := req.Options().Observe()
	isObserveRequest := observeErr == nil
	observe := isObserveRequest && observeValue == 0
	owner := cc.oscoreRegistrationOwner(req, observe)
	expires := cc.oscoreExpiry()
	requestContext := req.Context()
	if requestContext == nil {
		requestContext = context.Background()
	}
	req.SetContext(context.WithValue(requestContext, tcpOSCOREResponseRequirementKey{}, exchange))
	isContinuation, err := cc.lockOSCOREExchangesToPublish(req)
	if err != nil {
		// The request took the pending EDHOC message_3 of its context, if
		// any: the next request must carry it.
		exchange.Unsent()
		cc.forgetEDHOCMessage3Carrier(req.Token(), exchange)
		return &client.RequestNotSentError{Err: err}
	}
	delete(cc.oscorePlaintextRequests, key)
	previous, hadPrevious := cc.oscoreExchanges[key]
	next := tcpOSCOREExchange{
		context:  securityContext,
		exchange: exchange,
		observe:  observe,
		expires:  expires,
		owner:    owner,
		wait:     tcpOSCOREResponseWaitOf(req),
	}
	if observe {
		next.registration = &tcpOSCORERegistrationState{}
	}
	cancellation := isObserveRequest && observeValue == 1
	next, restorePrevious := cc.withTCPOSCORECancellationLocked(
		req, next, previous, hadPrevious, cancellation, isContinuation && !isObserveRequest,
	)
	cc.oscoreExchanges[key] = next
	cc.startTCPOSCORECarrierWriteLocked(exchange)
	// Protect responses from the moment the exchange is published, including
	// while WriteMessage is blocked. The expiry is applied only after the write.
	cc.oscoreRequiredResponses.Add(key, exchange, time.Time{})
	cc.addOSCORERegistrationOwnerLocked(key, exchange, owner)
	// The deregistration of owner must use the context of its registration.
	registrationSettled := oscoreregistration.Protected(owner, securityContext)
	cc.releaseOSCORERegistrationOfEndedOwnerLocked(key, owner)
	consumer := cc.recordTCPOSCOREDoConsumerLocked(req, key)
	cc.oscoreMu.Unlock()

	wireMessage := cc.AcquireMessage(req.Context())
	wireMessage.SetMessage(protected)
	defer cc.ReleaseMessage(wireMessage)
	err = cc.session.WriteMessage(wireMessage)
	registrationSettled(!requestnotsent.NothingSent(err))
	if err != nil {
		cc.failTCPOSCOREWrite(req.Token(), exchange, previous, hadPrevious, restorePrevious, consumer, err)
		return err
	}
	cc.endTCPOSCORECarrierWrite(req.Token(), exchange, true)
	requirementExpiry := expires
	if hasTCPOSCORERequestConsumer(req) {
		requirementExpiry = time.Time{}
	}
	cc.completeTCPOSCOREWrite(key, exchange, requirementExpiry, previous, hadPrevious)
	cc.retainTCPOSCOREBlockwiseExchange(req, key, exchange)
	return nil
}

// failTCPOSCOREWrite handles err, the failed write of a protected request
// with token, whose exchange is exchange.
func (cc *Conn) failTCPOSCOREWrite(
	token message.Token,
	exchange oscore.Exchange,
	previous tcpOSCOREExchange,
	hadPrevious,
	restorePrevious bool,
	consumer *tcpOSCOREDoConsumer,
	err error,
) {
	if cc.afterOSCORERequestWriteFailed != nil {
		cc.afterOSCORERequestWriteFailed()
	}
	cc.rollbackTCPOSCOREWrite(oscore.ExchangeTrackerKey(token), exchange, previous, hadPrevious, restorePrevious, consumer)
	if cc.beforeOSCORERequestUnsent != nil {
		cc.beforeOSCORERequestUnsent(exchange)
	}
	var notSent *client.RequestNotSentError
	if errors.As(err, &notSent) {
		// Only a request that was certainly not sent gives its EDHOC
		// message_3 back: a TLS write can fail after the frame was
		// delivered, and the Responder then has the session.
		exchange.Unsent()
	} else {
		// No answer can follow on a connection whose write failed.
		exchange.Abandoned()
	}
	// The carrier stays marked as written until Unsent or Abandoned ran: a
	// release meanwhile, such as by the end of its observation, would let
	// held requests go before message_3 is given back.
	cc.endTCPOSCORECarrierWrite(token, exchange, false)
	cc.forgetEDHOCMessage3Carrier(token, exchange)
}

// tcpOSCOREDoConsumer marks one doInternal call, which awaits the response
// to the protected requests it writes. It records the tokens they used.
type tcpOSCOREDoConsumer struct {
	// conn runs the call and releases its tokens. A request written on
	// another connection with a context derived from the call's is not
	// recorded: nothing would release it there.
	conn *Conn
	// keys counts, by token, the requests the call has written, so that a
	// write that fails gives up only its own use of the token.
	keys map[string]int
	// released is set when the call has ended, so that a request derived
	// from its context and written later does not keep a token in use.
	released bool
	// returned reports that the call no longer waits for a response. It is
	// set before the response handler of the call is removed, so before
	// another call can wait with the token, and released after it.
	returned atomic.Bool
}

// tcpOSCOREDoConsumerOf returns the doInternal call that writes req, or nil.
// A request whose context derives from that of req has the same consumer,
// so whatever it writes is released when that call ends. A doInternal call
// started with such a context is a consumer of its own: it alone awaits the
// response to its request, so the token is free again when it ends, even if
// the outer call goes on.
func tcpOSCOREDoConsumerOf(req *pool.Message) *tcpOSCOREDoConsumer {
	if req.Context() == nil {
		return nil
	}
	consumer, _ := req.Context().Value(tcpOSCOREDoConsumerKey{}).(*tcpOSCOREDoConsumer)
	return consumer
}

// recordTCPOSCOREDoConsumerLocked records that the doInternal call that
// writes req, if any, uses key, and returns that call if it was recorded.
func (cc *Conn) recordTCPOSCOREDoConsumerLocked(req *pool.Message, key string) *tcpOSCOREDoConsumer {
	consumer := tcpOSCOREDoConsumerOf(req)
	if consumer == nil || !cc.addTCPOSCOREDoConsumerLocked(key, consumer) {
		return nil
	}
	return consumer
}

// addTCPOSCOREDoConsumerLocked records that consumer writes a protected
// request with key, and reports whether it did.
func (cc *Conn) addTCPOSCOREDoConsumerLocked(key string, consumer *tcpOSCOREDoConsumer) bool {
	if consumer.conn != cc || consumer.released {
		return false
	}
	if cc.oscoreDoConsumers == nil {
		cc.oscoreDoConsumers = make(map[string]map[*tcpOSCOREDoConsumer]struct{})
	}
	if cc.oscoreDoConsumers[key] == nil {
		cc.oscoreDoConsumers[key] = make(map[*tcpOSCOREDoConsumer]struct{})
	}
	cc.oscoreDoConsumers[key][consumer] = struct{}{}
	if consumer.keys == nil {
		consumer.keys = make(map[string]int)
	}
	consumer.keys[key]++
	return true
}

// removeTCPOSCOREDoConsumerWriteLocked undoes one addTCPOSCOREDoConsumerLocked
// of key by consumer, for a request that was not sent. The call keeps the
// token in use while another request it wrote with key awaits a response.
func (cc *Conn) removeTCPOSCOREDoConsumerWriteLocked(key string, consumer *tcpOSCOREDoConsumer) {
	if consumer.released || consumer.keys[key] == 0 {
		return
	}
	consumer.keys[key]--
	if consumer.keys[key] > 0 {
		return
	}
	delete(consumer.keys, key)
	consumers := cc.oscoreDoConsumers[key]
	delete(consumers, consumer)
	if len(consumers) == 0 {
		delete(cc.oscoreDoConsumers, key)
	}
}

// releaseTCPOSCOREDoConsumer ends the use of the tokens that the doInternal
// call consumer wrote protected requests with, as it no longer awaits their
// responses.
func (cc *Conn) releaseTCPOSCOREDoConsumer(consumer *tcpOSCOREDoConsumer) {
	cc.oscoreMu.Lock()
	defer cc.oscoreMu.Unlock()
	for key := range consumer.keys {
		consumers := cc.oscoreDoConsumers[key]
		delete(consumers, consumer)
		if len(consumers) == 0 {
			delete(cc.oscoreDoConsumers, key)
		}
	}
	consumer.keys = nil
	consumer.released = true
	consumer.returned.Store(true)
}

// withTCPOSCORECancellationLocked returns next, the entry that req, a
// protected request, publishes over previous, with the Observe cancellation
// it keeps, and whether a failed write of req restores previous. An Observe
// cancellation of a registration is attached to it. A block-wise continuation
// sent without Observe keeps the cancellation pending in previous, e.g. one
// that fetches the rest of a Block2 final response to the registration while
// Cancel waits: the response to the cancellation must still be verified.
func (cc *Conn) withTCPOSCORECancellationLocked(
	req *pool.Message, next, previous tcpOSCOREExchange, hadPrevious, cancellation, continuation bool,
) (tcpOSCOREExchange, bool) {
	if cancellation {
		if !hadPrevious || !previous.observe {
			return next, true
		}
		attached := previous
		attached.cancelContext = next.context
		attached.cancelExchange = next.exchange
		attached.cancelExpires = cc.oscoreObserveCancelExpiry()
		attached.cancelWait = nil
		if hasTCPOSCORERequestConsumer(req) {
			// The cancellation does not expire while a Do waits for its
			// response: its expiry starts when the Do ends (see
			// startTCPOSCORECancellationExpiryLocked).
			attached.cancelExpires = time.Time{}
			attached.cancelWait = &tcpOSCOREDoWait{deadline: deadlineOf(req.Context())}
			req.SetContext(context.WithValue(req.Context(), tcpOSCORECancellationWaitKey{}, attached.cancelWait))
		}
		// Otherwise it is sent without a Do, e.g. with WriteMessage.
		return attached, true
	}
	if continuation && hadPrevious && previous.pendingCancellation(cc.now()) {
		next.cancelContext = previous.cancelContext
		next.cancelExchange = previous.cancelExchange
		next.cancelExpires = previous.cancelExpires
		next.cancelWait = previous.cancelWait
		// So is what tells when the response to the cancellation answers no
		// request in flight (see tcpOSCOREResponseWait): the registration
		// and the observation it registers. A response verified with next
		// itself has the wait of the response that req continues.
		next.registration = previous.registration
		next.owner = previous.owner
		return next, true
	}
	return next, false
}

// lockOSCOREExchangesToPublish takes oscoreMu for req, a protected request,
// to publish its exchange, and reports whether req is a block-wise
// continuation of a received response (see blockwise.ContinuationOf).
// It fails, without oscoreMu held, while a plaintext request with the token is
// written (see writePlaintextRequest), for a continuation of a response that
// answers no request in flight anymore, and for the next block of a request
// whose Do no longer waits for the response: a response to a block of a
// registration sent with Do does not tell that the Do returned. That is checked under
// oscoreMu, where a later request that reuses the token publishes its
// exchange: once that request may have done so, the response has been released
// and the wait has ended already, and the continuation would replace the
// exchange of that request.
// It fails likewise for a continuation of a response to the registration of an
// observation once a request of the deregistration published its exchange as
// the only one of the token, i.e. the rest of the response to the
// deregistration or, once the peer answered the first block of its body, the
// next block of that body. Both are sent with the same token while the Do of
// the deregistration waits, maybe by two goroutines: the continuation would
// replace the exchange that verifies the response the Do waits for, while
// block-wise transfer drops the reply to the continuation. An entry that still
// has the exchange of the registration keeps a pending cancellation beside the
// one of the continuation (see withTCPOSCORECancellationLocked). There is no
// entry from the time a response to the deregistration was verified until it is
// continued: blockwise.ContinuationReplaced tells then, once block-wise
// transfer has handled a Block2 response. Before that, and after a 2.31
// response to a block of the deregistration, a late continuation can still be
// sent, and so can one that asks for the response again from its first block,
// as it belongs to no transfer. This is harmless: it costs one needless
// request, and the next request of the deregistration, if any, replaces its
// exchange, so that the reply to it is refused.
func (cc *Conn) lockOSCOREExchangesToPublish(req *pool.Message) (bool, error) {
	if cc.beforeOSCOREExchangePublication != nil {
		cc.beforeOSCOREExchangePublication()
	}
	cc.oscoreMu.Lock()
	if cc.oscorePlaintextWrites[oscore.ExchangeTrackerKey(req.Token())] > 0 {
		cc.oscoreMu.Unlock()
		return false, oscore.ErrTokenInUse
	}
	continuation, isContinuation := blockwise.ContinuationOf(req.Context())
	wait := tcpOSCOREDoWaitOf(req.Context())
	if isContinuation && (answersNoRequestInFlight(continuation) || wait != nil && wait.Returned()) {
		cc.oscoreMu.Unlock()
		return false, errTCPOSCOREContinuationOfReleasedExchange
	}
	if isContinuation && observationinstance.AnswersRegistration(continuation) &&
		(cc.oscoreExchanges[oscore.ExchangeTrackerKey(req.Token())].answersLaterRequest() ||
			blockwise.ContinuationReplaced(req.Context())) {
		cc.oscoreMu.Unlock()
		return false, errTCPOSCOREContinuationOfReleasedExchange
	}
	return isContinuation, nil
}

// errTCPOSCOREContinuationOfReleasedExchange is returned for a block-wise
// continuation that is not sent, as the response it continues answers no
// request in flight anymore, its Do no longer waits for the response, or the
// response to the deregistration took the place of the response to the
// registration that it continues (see lockOSCOREExchangesToPublish).
var errTCPOSCOREContinuationOfReleasedExchange = errors.New("continuation of a released OSCORE exchange")

// endTCPOSCORECancellationWait reports that the Do of req, if it sent an
// Observe cancellation, has stopped waiting for its response.
func endTCPOSCORECancellationWait(req *pool.Message) {
	if req.Context() == nil {
		return
	}
	if wait, ok := req.Context().Value(tcpOSCORECancellationWaitKey{}).(*tcpOSCOREDoWait); ok {
		wait.returned.Store(true)
	}
}

func hasTCPOSCORERequestConsumer(req *pool.Message) bool {
	if req.Context() == nil {
		return false
	}
	consumer, _ := req.Context().Value(tcpOSCORERequestConsumerKey{}).(bool)
	return consumer || hasTCPOSCOREBlockwiseConsumer(req)
}

func (cc *Conn) completeTCPOSCOREWrite(
	key string, exchange oscore.Exchange, expires time.Time, previous tcpOSCOREExchange, hadPrevious bool,
) {
	cc.oscoreMu.Lock()
	defer cc.oscoreMu.Unlock()
	if requirements := cc.oscoreRequiredResponses[key]; requirements != nil {
		if _, exists := requirements[exchange]; exists {
			requirements[exchange] = expires
		}
	}
	if hadPrevious {
		cc.releaseReplacedEDHOCMessage3CarriersLocked(key, previous)
	}
}

// releaseReplacedEDHOCMessage3CarriersLocked is called with oscoreMu held for
// previous, the entry with key that a protected request with the token
// replaced, once it is not restored: an entry replaced so, such as one that
// expired and was not removed yet, is gone with no delete of its exchanges.
// Those that the entry with key no longer holds are released as by
// releaseEDHOCMessage3CarriersLocked; an Observe cancellation keeps the
// registration it cancels.
func (cc *Conn) releaseReplacedEDHOCMessage3CarriersLocked(key string, previous tcpOSCOREExchange) {
	current, exists := cc.oscoreExchanges[key]
	for _, exchange := range [...]oscore.Exchange{previous.exchange, previous.cancelExchange} {
		if !exists || exchange != current.exchange && exchange != current.cancelExchange {
			cc.releaseEDHOCMessage3CarriersLocked(key, exchange)
		}
	}
}

func (cc *Conn) now() time.Time {
	if cc.oscoreNow != nil {
		return cc.oscoreNow()
	}
	return time.Now()
}

func (cc *Conn) oscoreExpiry() time.Time {
	if cc.oscoreExchangeTimeout <= 0 {
		return cc.now().Add(tcpOSCOREObserveCancelBackstop)
	}
	return cc.now().Add(cc.oscoreExchangeTimeout)
}

func (cc *Conn) oscoreObserveCancelExpiry() time.Time {
	if cc.oscoreExchangeTimeout > 0 {
		return cc.oscoreExpiry()
	}
	return cc.now().Add(tcpOSCOREObserveCancelBackstop)
}

func (cc *Conn) rollbackTCPOSCOREWrite(
	key string,
	exchange oscore.Exchange,
	previous tcpOSCOREExchange,
	hadPrevious,
	restorePrevious bool,
	consumer *tcpOSCOREDoConsumer,
) {
	cc.oscoreMu.Lock()
	defer cc.oscoreMu.Unlock()
	if consumer != nil {
		// No response to the request is awaited, so the token stays in use
		// only for the other requests of the call.
		cc.removeTCPOSCOREDoConsumerWriteLocked(key, consumer)
	}
	if current, exists := cc.oscoreExchanges[key]; exists &&
		(current.exchange == exchange || current.cancelExchange == exchange) {
		previous = withLaterTCPOSCOREState(previous, current)
		if restorePrevious && hadPrevious &&
			(!previous.answered || previous.pendingCancellation(cc.now())) {
			cc.restoreTCPOSCOREExchangeLocked(key, previous)
			cc.clearTCPOSCOREResponseRequirementLocked(key, exchange)
			return
		}
		delete(cc.oscoreExchanges, key)
	}
	cc.clearTCPOSCOREResponseRequirementLocked(key, exchange)
	if hadPrevious {
		cc.releaseReplacedEDHOCMessage3CarriersLocked(key, previous)
	}
}

// acceptResponseWithoutExchange decides whether response, which matches no
// OSCORE exchange of key, may be handled.
func (cc *Conn) acceptResponseWithoutExchange(response *pool.Message, key string) error {
	if response.HasOption(message.OSCORE) {
		return oscore.ErrNoSecurityContext
	}
	if !cc.requiresTCPOSCOREResponse(key) {
		if cc.oscoreProcessor.PlaintextPolicy() == oscore.PlaintextDisabled && !cc.takeTCPPlaintextResponse(response, key) {
			// It answers no request that this endpoint sent in plaintext, so
			// it would only reach the handler of requests, which accepts no
			// plaintext. A Do whose protected request is not yet written
			// does not take it either.
			return fmt.Errorf("%w: plaintext response to no request", oscore.ErrOSCORERequired)
		}
		return nil
	}
	if !oscore.IsUnprotectedProcessingErrorCode(response.Code()) {
		return oscore.ErrOSCORERequired
	}
	cc.clearAllTCPOSCOREResponseRequirements(key)
	response.SetContext(oscore.ContextWithUnprotectedProcessingError(response.Context()))
	return nil
}

// withLaterTCPOSCOREState returns previous, the entry taken before a write,
// with what happened to its exchange since then, as current shows it.
func withLaterTCPOSCOREState(previous, current tcpOSCOREExchange) tcpOSCOREExchange {
	if previous.exchange != current.exchange {
		return previous
	}
	if current.answered {
		// The final response arrived after previous was taken: an earlier
		// pending cancellation alone may keep the entry.
		previous.answered = true
	}
	if current.released {
		// The observation was released after previous was taken: it must not
		// become active again.
		previous.released = true
		previous.expires = current.expires
	}
	if current.observe && current.expires.IsZero() && !previous.released {
		// A notification arrived after previous was taken: the observation
		// is active, so its exchange must not expire again.
		previous.expires = time.Time{}
	}
	return previous
}

// restoreTCPOSCOREExchangeLocked stores previous again for key after a failed
// write of an Observe cancellation.
func (cc *Conn) restoreTCPOSCOREExchangeLocked(key string, previous tcpOSCOREExchange) {
	cc.oscoreExchanges[key] = previous
	if !cc.isTCPOSCOREResponseAwaitedLocked(key, previous.cancelExchange) {
		// The Do of the earlier cancellation may have ended already.
		cc.startTCPOSCORECancellationExpiryLocked(key, previous.cancelExchange)
	}
}

// isTCPOSCOREResponseAwaitedLocked reports whether a Do waits for the
// response to exchange: its requirement does not expire while the Do waits
// (see completeTCPOSCOREWrite).
func (cc *Conn) isTCPOSCOREResponseAwaitedLocked(key string, exchange oscore.Exchange) bool {
	if exchange == (oscore.Exchange{}) {
		return false
	}
	expires, exists := cc.oscoreRequiredResponses[key][exchange]
	return exists && expires.IsZero()
}

// startTCPOSCORECancellationExpiryLocked starts the expiry of the Observe
// cancellation exchange of the entry with key, which a Do kept from expiring
// while it waited for the response (see writeProtectedRequest).
func (cc *Conn) startTCPOSCORECancellationExpiryLocked(key string, exchange oscore.Exchange) {
	current, ok := cc.oscoreExchanges[key]
	if !ok || current.cancelContext == nil || current.cancelExchange != exchange {
		return
	}
	if current.cancelWait != nil {
		// The Do has ended.
		current.cancelWait.returned.Store(true)
	}
	if !current.cancelExpires.IsZero() {
		return
	}
	current.cancelExpires = cc.oscoreObserveCancelExpiry()
	cc.oscoreExchanges[key] = current
}

// withTCPOSCOREResponseWait returns ctx, of a response with key verified with
// the registration of exchange or with its cancellation, marked with when it
// answers no request in flight (see tcpOSCOREResponseWait), and with the
// observation it was verified for, if known.
func (cc *Conn) withTCPOSCOREResponseWait(
	ctx context.Context, key string, exchange tcpOSCOREExchange, usedCancelExchange bool,
) context.Context {
	wait := tcpOSCOREResponseWait{
		registration:       exchange.registration,
		owner:              exchange.owner,
		cancelWait:         exchange.cancelWait,
		usedCancelExchange: usedCancelExchange,
	}
	if exchange.owner != nil && exchange.owner != endedOSCORERegistrationOwner {
		wait.observations = cc.observationHandler
		wait.token = message.Token(key)
	}
	return wait.bind(ctx)
}

// bind returns ctx, of a response, bound to w.
func (w tcpOSCOREResponseWait) bind(ctx context.Context) context.Context {
	ctx = observationinstance.WithExchange(ctx, w)
	ctx = context.WithValue(ctx, tcpOSCOREResponseWaitKey{}, w)
	if w.AnswersRegistration() {
		ctx = observationinstance.WithRegistrationAnswer(ctx)
	}
	if w.observations != nil && !w.usedCancelExchange {
		// Only the observation it was verified for takes it (see
		// handleResponse).
		ctx = context.WithValue(ctx, tcpOSCOREVerifiedObservationKey{}, w.owner)
	}
	return ctx
}

// tcpOSCOREDoWait is the wait of a Do for the response to its request.
type tcpOSCOREDoWait struct {
	// returned reports that the Do has stopped waiting. It is set before the
	// Do removes its response handler.
	returned atomic.Bool
	// deadline is the deadline of an Observe cancellation, or zero; that of
	// another request is in tcpOSCOREResponseWait.
	deadline time.Time
}

func (w *tcpOSCOREDoWait) Returned() bool { return w.returned.Load() }

// tcpOSCOREDoWaitOf returns the wait of the Do that sends the request with
// ctx, or the next block of it, or nil.
func tcpOSCOREDoWaitOf(ctx context.Context) observationinstance.Do {
	if ctx == nil {
		return nil
	}
	if wait, ok := ctx.Value(tcpOSCOREDoWaitKey{}).(*tcpOSCOREDoWait); ok {
		return wait
	}
	// A later block of an upload has the context of the whole request.
	return blockwise.ResponseWait(ctx)
}

// tcpOSCOREResponseWaitOf returns the wait of the responses to req, which
// registers no observation: that of the Do that sends req or, for a block-wise
// continuation of a response, that of the response. It returns nil when there
// is none, e.g. for a request sent with WriteMessage.
func tcpOSCOREResponseWaitOf(req *pool.Message) *tcpOSCOREResponseWait {
	if do := tcpOSCOREDoWaitOf(req.Context()); do != nil {
		return &tcpOSCOREResponseWait{request: do, deadline: deadlineOf(req.Context())}
	}
	response, ok := blockwise.ContinuationOf(req.Context())
	if !ok {
		return nil
	}
	wait, ok := response.Value(tcpOSCOREResponseWaitKey{}).(tcpOSCOREResponseWait)
	if !ok {
		return nil
	}
	return &wait
}

func (cc *Conn) unprotectResponse(response *pool.Message) error {
	key := oscore.ExchangeTrackerKey(response.Token())
	exchange, ok := cc.oscoreExchangeForResponse(key)
	if !ok {
		return cc.acceptResponseWithoutExchange(response, key)
	}
	if !response.HasOption(message.OSCORE) {
		// An EDHOC error message or a 5.xx ends a session context whose
		// EDHOC message_3 the request carried, also that of an Observe
		// cancellation (see oscore.Exchange.UnprotectedResponse). A response
		// that ended it answers the request: no protected one can follow.
		ended := exchange.exchange.UnprotectedResponse(response.Code(), response.Options())
		ended = exchange.cancelExchange.UnprotectedResponse(response.Code(), response.Options()) || ended
		if ended || oscore.IsUnprotectedProcessingErrorCode(response.Code()) {
			cc.removeTCPOSCOREExchangeForProcessingError(key, exchange.exchange)
			response.SetContext(oscore.ContextWithUnprotectedProcessingError(response.Context()))
			return nil
		}
		return oscore.ErrOSCORERequired
	}
	outer, err := poolMessageToOSCOREMessage(response)
	if err != nil {
		return fmt.Errorf("read OSCORE response: %w", err)
	}
	plaintext, usedCancelExchange, err := cc.unprotectTCPResponseWithExchange(outer, exchange)
	if err != nil {
		return err
	}
	responseOption, err := oscore.UnmarshalOption(findTCPOSCOREOption(response.Options()))
	if err != nil {
		return fmt.Errorf("decode OSCORE response option: %w", err)
	}
	hasObserve := plaintext.Options.HasOption(message.Observe)
	if err := cc.updateTCPOSCOREExchangeResponse(key, exchange, usedCancelExchange, hasObserve); err != nil {
		return err
	}
	response.SetMessage(plaintext)
	if exchange.observe || usedCancelExchange {
		response.SetContext(cc.withTCPOSCOREResponseWait(response.Context(), key, exchange, usedCancelExchange))
	} else if exchange.wait != nil {
		response.SetContext(exchange.wait.bind(response.Context()))
	}
	if hasObserve && len(responseOption.PartialIV) > 0 {
		observation.SetAuthenticatedSequenceNumber(response, oscore.PartialIVNumber(responseOption.PartialIV))
	}
	return nil
}

func (cc *Conn) oscoreExchangeForResponse(key string) (tcpOSCOREExchange, bool) {
	cc.oscoreMu.Lock()
	exchange, ok := cc.oscoreExchanges[key]
	if ok {
		now := cc.now()
		if !exchange.expires.IsZero() && now.After(exchange.expires) && !exchange.pendingCancellation(now) &&
			!cc.hasUnexpiredTCPOSCOREResponseRequirementLocked(key, exchange.exchange, now) &&
			!cc.hasUnexpiredTCPOSCOREResponseRequirementLocked(key, exchange.cancelExchange, now) {
			delete(cc.oscoreExchanges, key)
			cc.releaseEDHOCMessage3CarriersLocked(key, exchange.exchange, exchange.cancelExchange)
			ok = false
		}
	}
	cc.oscoreMu.Unlock()
	return exchange, ok
}

func (cc *Conn) unprotectTCPResponseWithExchange(
	outer message.Message,
	exchange tcpOSCOREExchange,
) (message.Message, bool, error) {
	var plaintext message.Message
	err := errTCPOSCOREExchangeAnswered
	if !exchange.answered {
		plaintext, err = cc.oscoreProcessor.UnprotectResponse(outer, exchange.context, exchange.exchange)
	}
	usedCancelExchange := false
	if err != nil && exchange.pendingCancellation(cc.now()) {
		plaintext, err = cc.oscoreProcessor.UnprotectResponse(outer, exchange.cancelContext, exchange.cancelExchange)
		usedCancelExchange = err == nil
	}
	if err != nil {
		return message.Message{}, false, err
	}
	return plaintext, usedCancelExchange, nil
}

// removeTCPOSCOREExchangeForProcessingError ends the exchange that an
// unprotected OSCORE processing error answered. The exchange of an active
// observation is kept: anyone on the path could have sent the error (RFC 8613
// Appendix D.5.3), which does not end the observation, so the protected
// notifications that follow must still be verified with it. So is an
// answered exchange, and any exchange with a pending Observe cancellation:
// the entry waits for the response to the cancellation, which must be
// protected.
func (cc *Conn) removeTCPOSCOREExchangeForProcessingError(key string, exchange oscore.Exchange) {
	cc.oscoreMu.Lock()
	defer cc.oscoreMu.Unlock()
	if current, exists := cc.oscoreExchanges[key]; exists && current.exchange == exchange &&
		!current.activeObservation() && !current.answered && !current.pendingCancellation(cc.now()) {
		delete(cc.oscoreExchanges, key)
		cc.releaseEDHOCMessage3CarriersLocked(key, current.exchange, current.cancelExchange)
		cc.clearTCPOSCOREResponseRequirementLocked(key, current.exchange)
		cc.clearTCPOSCOREResponseRequirementLocked(key, current.cancelExchange)
	}
}

func (cc *Conn) updateTCPOSCOREExchangeResponse(
	key string,
	exchange tcpOSCOREExchange,
	usedCancelExchange,
	hasObserve bool,
) error {
	cc.oscoreMu.Lock()
	defer cc.oscoreMu.Unlock()
	// The entry must still have the exchange that verified the response. For
	// the cancellation, a continuation of the final response to the
	// registration may have replaced the other exchange of the entry since
	// (see withTCPOSCORECancellationLocked).
	verified, exchangeOf := exchange.exchange, func(current tcpOSCOREExchange) oscore.Exchange { return current.exchange }
	if usedCancelExchange {
		verified, exchangeOf = exchange.cancelExchange, func(current tcpOSCOREExchange) oscore.Exchange { return current.cancelExchange }
	}
	current, err := cc.oscoreExchanges.Match(key, verified, exchangeOf)
	if err != nil {
		return err
	}
	if current.observe && !current.released && !usedCancelExchange && hasObserve {
		current.expires = time.Time{}
	}
	if !usedCancelExchange && !hasObserve && current.pendingCancellation(cc.now()) {
		// The final response of the exchange: the entry stays for the
		// response to the pending Observe cancellation, which must still be
		// verified, together with its requirement.
		current.answered = true
		cc.oscoreExchanges[key] = current
		cc.releaseEDHOCMessage3CarriersLocked(key, current.exchange)
		cc.clearTCPOSCOREResponseRequirementLocked(key, current.exchange)
		return nil
	}
	if usedCancelExchange || !hasObserve {
		delete(cc.oscoreExchanges, key)
		cc.releaseEDHOCMessage3CarriersLocked(key, current.exchange, current.cancelExchange)
		cc.clearTCPOSCOREResponseRequirementLocked(key, current.exchange)
		if usedCancelExchange {
			cc.clearTCPOSCOREResponseRequirementLocked(key, current.cancelExchange)
		}
		return nil
	}
	cc.oscoreExchanges[key] = current
	return nil
}

func (cc *Conn) requiresTCPOSCOREResponse(key string) bool {
	cc.oscoreMu.Lock()
	defer cc.oscoreMu.Unlock()
	return cc.oscoreRequiredResponses.Has(key, cc.now())
}

func (cc *Conn) clearTCPOSCOREResponseRequirementLocked(key string, exchange oscore.Exchange) {
	cc.oscoreRequiredResponses.Remove(key, exchange)
}

// writePlaintextRequest writes req, which the processor left unprotected,
// once its token is free (see supersedeTCPOSCOREExchanges). Until the write
// returns, a protected request with the token is refused, so that it cannot
// be written after the check and before req.
func (cc *Conn) writePlaintextRequest(req *pool.Message, key string) (err error) {
	if err = cc.supersedeTCPOSCOREExchanges(key); err != nil {
		return &client.RequestNotSentError{Err: err}
	}
	_, continuation := blockwise.ContinuationOf(req.Context())
	unsent := cc.recordTCPPlaintextRequest(req, key, continuation)
	defer func() {
		cc.oscoreMu.Lock()
		defer cc.oscoreMu.Unlock()
		cc.oscorePlaintextWrites[key]--
		if cc.oscorePlaintextWrites[key] == 0 {
			delete(cc.oscorePlaintextWrites, key)
		}
		if err != nil {
			unsent()
		}
	}()
	return cc.session.WriteMessage(req)
}

// tcpOSCOREPlaintextRequest is what may still be received in plaintext for the
// last plaintext request with a token.
type tcpOSCOREPlaintextRequest struct {
	// consumer is the doInternal call that awaits the response, or nil. A
	// block-wise continuation has that of the request it continues.
	consumer *tcpOSCOREDoConsumer
	// owner is the observation that the request, or the one it continues,
	// registers, as the observation handler knows it, or nil.
	owner any
	// wait is what the response is bound to, so that it does not answer a
	// later call once the one that awaits it has returned, or nil. A
	// response to a registration, which may come after that, is bound to
	// owner instead (see bindTCPPlaintextResponse).
	wait *tcpOSCOREResponseWait
	// observe reports that the request, or the one it continues, registers
	// an observation, and observed that a notification of it was accepted:
	// one without an owner, e.g. registered with WriteMessage, then lasts
	// until a final response or a later request with the token.
	observe, observed bool
	// deregistration reports that the request ends an observation, whose
	// notifications may still come before the response.
	deregistration bool
	// continuation reports that the response to a block-wise continuation is
	// awaited, whose missing Observe option does not end the observation.
	continuation bool
	// expires ends the wait for the response when no call awaits it. It is
	// zero once the response came, and for a request of an observation with an
	// owner, which is awaited as long as that observation is active.
	expires time.Time
}

// follow takes over from previous, the request that r replaces, or nil, what
// is still awaited: a continuation awaits the response for the same call, and
// the notifications of the same observation.
func (r *tcpOSCOREPlaintextRequest) follow(previous *tcpOSCOREPlaintextRequest) {
	if r.continuation && previous != nil {
		if r.consumer == nil {
			r.consumer = previous.consumer
		}
		r.owner, r.observe, r.observed = previous.owner, previous.observe, previous.observed
	}
	if r.owner != nil {
		r.expires = time.Time{}
	}
	if r.deregistration && previous != nil {
		// The observation stays active when the deregistration fails, unless
		// it ended before, as Observation.Cancel ends it.
		r.owner = previous.owner
	}
}

// recordTCPPlaintextRequest records req, which is about to be written in
// plaintext, when the policy accepts no other plaintext response. continuation
// tells that req is a block-wise continuation of a response. The returned
// function, called with oscoreMu held, undoes that when req was not sent.
func (cc *Conn) recordTCPPlaintextRequest(req *pool.Message, key string, continuation bool) (unsent func()) {
	if cc.oscoreProcessor.PlaintextPolicy() != oscore.PlaintextDisabled {
		return func() {
			// Nothing was recorded.
		}
	}
	observe, err := req.Options().Observe()
	registration := err == nil && observe == 0
	next := &tcpOSCOREPlaintextRequest{
		consumer: tcpOSCOREDoConsumerOf(req),
		owner:    cc.oscoreRegistrationOwner(req, registration),
		observe:  registration,
		// The next block of a registration registers the observation itself.
		continuation:   continuation && !registration,
		deregistration: err == nil && observe == 1,
		wait:           tcpOSCOREResponseWaitOf(req),
		expires:        cc.oscoreExpiry(),
	}
	cc.oscoreMu.Lock()
	defer cc.oscoreMu.Unlock()
	if next.consumer != nil && (next.consumer.conn != cc || next.consumer.returned.Load()) {
		// The context derives from that of a call that does not await req.
		next.consumer = nil
	}
	previous := cc.oscorePlaintextRequests[key]
	next.follow(previous)
	if cc.oscorePlaintextRequests == nil {
		cc.oscorePlaintextRequests = make(map[string]*tcpOSCOREPlaintextRequest)
	}
	cc.oscorePlaintextRequests[key] = next
	return func() {
		if cc.oscorePlaintextRequests[key] != next {
			return
		}
		if previous == nil {
			delete(cc.oscorePlaintextRequests, key)
			return
		}
		cc.oscorePlaintextRequests[key] = previous
	}
}

// bindTCPPlaintextResponse returns ctx, of a response with key to request, bound
// to what it answers: the observation of a registration, if it is known, or the
// Do that sent request. notification tells that the response is a notification.
func (cc *Conn) bindTCPPlaintextResponse(
	ctx context.Context, key string, request *tcpOSCOREPlaintextRequest, notification bool,
) context.Context {
	if request.owner != nil && (notification || request.observe || request.wait == nil) {
		return cc.withTCPOSCOREResponseWait(ctx, key, tcpOSCOREExchange{owner: request.owner}, false)
	}
	if notification || request.wait == nil {
		return ctx
	}
	wait := *request.wait
	if wait.request != nil && request.deregistration {
		wait.owner = request.owner
	}
	return wait.bind(ctx)
}

// takeTCPPlaintextResponse reports whether response, received in plaintext,
// may answer a plaintext request with key, and records that it does: once a
// request that no call awaits got its final response, another plaintext
// response is not accepted, as a later protected request may use the token.
// The response to a request that a call awaits is bound to that call.
func (cc *Conn) takeTCPPlaintextResponse(response *pool.Message, key string) bool {
	cc.oscoreMu.Lock()
	defer cc.oscoreMu.Unlock()
	if !cc.awaitsTCPPlaintextResponseLocked(key, cc.now()) {
		return false
	}
	request := cc.oscorePlaintextRequests[key]
	notification := response.HasOption(message.Observe) && (request.observe || request.deregistration)
	response.SetContext(cc.bindTCPPlaintextResponse(response.Context(), key, request, notification))
	if notification {
		request.observed = request.observed || request.observe
		return true
	}
	if !request.continuation {
		request.observe, request.observed = false, false
	}
	request.continuation = false
	request.expires = time.Time{}
	if !cc.awaitsTCPPlaintextResponseLocked(key, cc.now()) {
		delete(cc.oscorePlaintextRequests, key)
	}
	return true
}

// awaitsTCPPlaintextResponseLocked reports whether a plaintext request with
// key may still get a response, or a notification.
func (cc *Conn) awaitsTCPPlaintextResponseLocked(key string, now time.Time) bool {
	request, ok := cc.oscorePlaintextRequests[key]
	if !ok {
		return false
	}
	if request.owner == nil && request.observed || request.owner != nil && cc.isActiveObservation(key, request.owner) {
		return true
	}
	if request.consumer != nil {
		return !request.consumer.returned.Load()
	}
	return now.Before(request.expires)
}

func (cc *Conn) expireTCPPlaintextRequestsLocked(now time.Time) {
	for key := range cc.oscorePlaintextRequests {
		if !cc.awaitsTCPPlaintextResponseLocked(key, now) {
			delete(cc.oscorePlaintextRequests, key)
		}
	}
}

// supersedeTCPOSCOREExchanges drops the OSCORE state that earlier protected
// requests with the token of a plaintext request left, so that the plaintext
// response is not rejected as one that must be protected, and a late
// protected response to an earlier request is not accepted. A protected
// response that ends an exchange, and an unprotected processing error that
// answers it, remove the exchange, so an exchange that has not expired
// belongs to a request that is still being written or awaits its response,
// or to an observation that is being registered or is active. A token is not
// reused while a request with it is outstanding (RFC 7252, Section 5.3.1):
// ErrTokenInUse is returned for it, and the state is kept. Otherwise the
// plaintext request is counted in oscorePlaintextWrites, under the same
// lock, until its write returns.
func (cc *Conn) supersedeTCPOSCOREExchanges(key string) error {
	cc.oscoreMu.Lock()
	defer cc.oscoreMu.Unlock()
	now := cc.now()
	// The entry of an ended observation is kept only for late responses, and
	// one that got its final response only for that to an Observe
	// cancellation. The checks below tell whether the latter is awaited: its
	// requirement ends once the Do that sent it returns, or it expires.
	current, hadExchange := cc.oscoreExchanges[key]
	released := current.released || current.registration != nil && current.registration.released.Load()
	if hadExchange && !released && !current.answered {
		if current.expires.IsZero() || !now.After(current.expires) ||
			cc.hasUnexpiredTCPOSCOREResponseRequirementLocked(key, current.exchange, now) ||
			cc.hasUnexpiredTCPOSCOREResponseRequirementLocked(key, current.cancelExchange, now) {
			return oscore.ErrTokenInUse
		}
	}
	// A requirement of another exchange, or one left without its exchange,
	// such as one that a live Do consumer retains with no time limit until
	// it is released, still awaits a protected response.
	// That of the current exchange was checked above: when the observation
	// has ended, nothing awaits the continuation of a response to it.
	if cc.hasOtherTCPOSCOREResponseRequirementLocked(key, current.exchange, now) {
		return oscore.ErrTokenInUse
	}
	// A Do consumer still awaits the response to a protected request with
	// the token, also when an unprotected error response has already
	// removed its exchange and requirement.
	if len(cc.oscoreDoConsumers[key]) > 0 {
		return oscore.ErrTokenInUse
	}
	if hadExchange {
		delete(cc.oscoreExchanges, key)
		cc.releaseEDHOCMessage3CarriersLocked(key, current.exchange, current.cancelExchange)
	}
	cc.oscoreRequiredResponses.RemoveToken(key)
	delete(cc.oscoreRegistrationOwners, key)
	if cc.oscorePlaintextWrites == nil {
		cc.oscorePlaintextWrites = make(map[string]int)
	}
	cc.oscorePlaintextWrites[key]++
	return nil
}

func (cc *Conn) clearAllTCPOSCOREResponseRequirements(key string) {
	cc.oscoreMu.Lock()
	cc.oscoreRequiredResponses.RemoveToken(key)
	cc.oscoreMu.Unlock()
}

func hasTCPOSCOREBlockwiseConsumer(req *pool.Message) bool {
	if req.Context() == nil {
		return false
	}
	_, ok := req.Context().Value(tcpOSCOREBlockwiseConsumerKey{}).(*tcpOSCOREBlockwiseConsumer)
	return ok
}

func (cc *Conn) retainTCPOSCOREBlockwiseExchange(req *pool.Message, key string, exchange oscore.Exchange) {
	if req.Context() == nil {
		return
	}
	consumer, _ := req.Context().Value(tcpOSCOREBlockwiseConsumerKey{}).(*tcpOSCOREBlockwiseConsumer)
	if consumer != nil {
		consumer.retain(key, exchange)
	}
}

func (cc *Conn) releaseTCPOSCOREBlockwiseConsumer(consumer *tcpOSCOREBlockwiseConsumer) {
	if consumer == nil {
		return
	}
	cc.oscoreMu.Lock()
	defer cc.oscoreMu.Unlock()
	for token, exchanges := range consumer.snapshot() {
		for exchange := range exchanges {
			cc.clearTCPOSCOREResponseRequirementLocked(token, exchange)
			cc.startTCPOSCORECancellationExpiryLocked(token, exchange)
		}
		if current, exists := cc.oscoreExchanges[token]; exists {
			if _, isConsumerExchange := exchanges[current.exchange]; isConsumerExchange && !current.observe {
				delete(cc.oscoreExchanges, token)
				cc.releaseEDHOCMessage3CarriersLocked(token, current.exchange, current.cancelExchange)
				cc.clearTCPOSCOREResponseRequirementLocked(token, current.cancelExchange)
			}
		}
	}
}

func (cc *Conn) tcpOSCORERequirement(req *pool.Message) (oscore.Exchange, bool) {
	if req.Context() == nil {
		return oscore.Exchange{}, false
	}
	exchange, ok := req.Context().Value(tcpOSCOREResponseRequirementKey{}).(oscore.Exchange)
	return exchange, ok
}

func (cc *Conn) retainTCPOSCOREResponseRequirement(req *pool.Message) {
	exchange, ok := cc.tcpOSCORERequirement(req)
	if !ok {
		return
	}
	cc.oscoreMu.Lock()
	cc.oscoreRequiredResponses.Retain(oscore.ExchangeTrackerKey(req.Token()), exchange)
	cc.oscoreMu.Unlock()
}

func (cc *Conn) releaseTCPOSCOREResponseRequirement(req *pool.Message) {
	exchange, ok := cc.tcpOSCORERequirement(req)
	if !ok {
		return
	}
	key := oscore.ExchangeTrackerKey(req.Token())
	cc.oscoreMu.Lock()
	cc.clearTCPOSCOREResponseRequirementLocked(key, exchange)
	cc.startTCPOSCORECancellationExpiryLocked(key, exchange)
	if current, exists := cc.oscoreExchanges[key]; exists &&
		current.exchange == exchange && !current.observe {
		delete(cc.oscoreExchanges, key)
		cc.releaseEDHOCMessage3CarriersLocked(key, current.exchange, current.cancelExchange)
	}
	cc.oscoreMu.Unlock()
}

func (cc *Conn) unprotectIncomingRequest(req *pool.Message) error {
	if cc.oscoreProcessor == nil {
		return nil
	}
	outer, err := poolMessageToOSCOREMessage(req)
	if err != nil {
		return fmt.Errorf("read incoming request: %w", err)
	}
	plaintext, securityContext, exchange, err := cc.oscoreProcessor.ProcessIncomingRequest(outer)
	if err != nil {
		return err
	}
	requestInfo := oscore.RequestInfo{}
	if securityContext != nil {
		requestInfo = securityContext.RequestInfo()
		req.SetContext(context.WithValue(req.Context(), tcpOSCORERequestContextKey{}, tcpOSCORERequestContext{
			context:  securityContext,
			exchange: exchange,
			options:  oscore.CloneOptions(plaintext.Options),
			arrival:  cc.oscoreRequestArrivals.Add(1),
			conn:     cc,
			token:    oscore.ExchangeTrackerKey(req.Token()),
		}))
	}
	if securityContext == nil {
		req.SetContext(context.WithValue(req.Context(), tcpPlaintextRequestContextKey{}, tcpOSCORERequestContext{
			options: oscore.CloneOptions(plaintext.Options),
			arrival: cc.oscoreRequestArrivals.Add(1),
			conn:    cc,
			token:   oscore.ExchangeTrackerKey(req.Token()),
		}))
	}
	req.SetContext(oscore.ContextWithRequestInfo(req.Context(), requestInfo))
	req.SetMessage(plaintext)
	return nil
}

// sendHookErrorResponse sends the unprotected response an
// IncomingRequestHook attached to its error with oscore.WithErrorResponse.
func (cc *Conn) sendHookErrorResponse(req *pool.Message, response oscore.ErrorResponse) error {
	resp := cc.AcquireMessage(req.Context())
	defer cc.ReleaseMessage(resp)
	resp.SetCode(response.Code)
	resp.SetToken(req.Token())
	if len(response.Payload) > 0 {
		resp.SetContentFormat(response.ContentFormat)
		resp.SetBody(bytes.NewReader(response.Payload))
	}
	if err := cc.session.WriteMessage(resp); err != nil {
		return fmt.Errorf("send IncomingRequestHook error response: %w", err)
	}
	return nil
}

// hookErrorResponse returns the response an IncomingRequestHook attached to
// processingErr. One attached to an error of an application adapter, such as
// a replay window store, that the Processor wrapped is ignored: such an
// error is handled as an internal fault.
func hookErrorResponse(processingErr error) (oscore.ErrorResponse, bool) {
	return oscore.ErrorResponseFrom(oscoreorigin.Trusted(processingErr))
}

func (cc *Conn) respondToOSCOREProcessingError(req *pool.Message, processingErr error) error {
	if response, ok := hookErrorResponse(processingErr); ok && req.HasOption(message.OSCORE) {
		return cc.sendHookErrorResponse(req, response)
	}
	return cc.sendOSCOREProcessingErrorResponse(req, processingErr)
}

func (cc *Conn) sendOSCOREProcessingErrorResponse(req *pool.Message, processingErr error) error {
	_, requiresEchoRecovery := oscore.ReplayRecoveryEcho(processingErr)
	if oscore.IsInternalProcessingError(processingErr) ||
		(!req.HasOption(message.OSCORE) && !errors.Is(processingErr, oscore.ErrEDHOCWithoutOSCORE)) ||
		(!cc.oscoreErrorResponses && !requiresEchoRecovery && !errors.Is(processingErr, oscore.ErrEDHOCWithoutOSCORE)) {
		return nil
	}
	resp := cc.AcquireMessage(req.Context())
	defer cc.ReleaseMessage(resp)
	peer := ""
	if addr := cc.RemoteAddr(); addr != nil {
		peer = addr.String()
	}
	if protected, ok, err := oscore.ProtectReplayRecoveryResponseForPeer(processingErr, message.Message{
		Token: req.Token(),
	}, peer); ok {
		if err != nil {
			return fmt.Errorf("protect replay recovery response: %w", err)
		}
		resp.SetMessage(protected)
		if err := cc.session.WriteMessage(resp); err != nil {
			return fmt.Errorf("send protected replay recovery response: %w", err)
		}
		return nil
	}
	resp.SetCode(oscore.ProcessingErrorCode(processingErr))
	resp.SetToken(req.Token())
	if echo, ok := oscore.ReplayRecoveryEcho(processingErr); ok {
		if err := resp.SetEcho(echo); err != nil {
			return fmt.Errorf("set replay recovery Echo: %w", err)
		}
	}
	if err := cc.session.WriteMessage(resp); err != nil {
		return fmt.Errorf("send OSCORE processing-error response: %w", err)
	}
	return nil
}

// withObservationRequestInfo decides which OSCORE identity resp, a response that
// starts to be written, is for (see observationidentity.Recipient), and gives an
// Observe notification the OSCORE request metadata of its registration: also a
// final one, as blockwise forgets the registration of that identity. It returns
// a function that restores the context of resp.
//
// A response to a request that is not known to be protected may have the
// context of a protected request of another exchange, e.g. when the handler of
// that request, which may have come over another transport, made the
// application write it. It loses the metadata of that request: it is not
// protected for it, so blockwise must not store it for the peer that sent it.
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
	if info, _ := oscore.RequestInfoFromContext(ctx); !known && info.Protected && !cc.hasContextOfProtectedRequest(resp) {
		ctx = oscore.ContextWithRequestInfo(ctx, oscore.RequestInfo{})
	}
	resp.SetContext(ctx)
	return restore
}

// decideRecipient returns what the token of resp belongs to, and sets the
// recipient of resp in its context, or returns the error with which it is
// refused.
func (cc *Conn) decideRecipient(resp *pool.Message) (tcpResponseTarget, error) {
	if cc.oscoreProcessor == nil {
		return tcpResponseTarget{}, nil
	}
	target, err := cc.startedTargetOf(resp)
	if !resp.HasOption(message.OSCORE) {
		resp.SetContext(observationidentity.WithRecipient(resp.Context(), cc, resp.Token(),
			observationidentity.Recipient{Context: target.binding().context, Err: err}))
	}
	return target, err
}

func keepContext() {
	// The context was not changed.
}

// hasContextOfProtectedRequest reports whether resp has the context of a
// protected request that came on cc with the token of resp.
func (cc *Conn) hasContextOfProtectedRequest(resp *pool.Message) bool {
	carried, ok := requestOf(resp)
	return ok && carried.isOf(cc, resp.Token())
}

// requestOf returns the protected request in the context of resp.
func requestOf(resp *pool.Message) (tcpOSCORERequestContext, bool) {
	if resp.Context() == nil {
		return tcpOSCORERequestContext{}, false
	}
	carried, ok := resp.Context().Value(tcpOSCORERequestContextKey{}).(tcpOSCORERequestContext)
	return carried, ok
}

// tcpResponseTarget is what the token of a response belongs to at one moment.
type tcpResponseTarget struct {
	state       protectedtokens.State
	pending     tcpPendingOSCOREResponse
	observation tcpOSCORERequestContext
	observed    bool
	// waits tells that the response answers pending, rather than being a
	// notification of observation.
	waits bool
}

// binding returns the request that the response is protected for, or the zero
// value.
func (t tcpResponseTarget) binding() tcpOSCORERequestContext {
	if t.waits {
		return t.pending.binding
	}
	return t.observation
}

// targetOf returns what the token of resp belongs to now, or the error with
// which resp is refused for it (see answersPending).
func (cc *Conn) targetOf(resp *pool.Message) (tcpResponseTarget, error) {
	var target tcpResponseTarget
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
func (cc *Conn) startedTargetOf(resp *pool.Message) (tcpResponseTarget, error) {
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
func checkRecipient(resp *pool.Message, recipient observationidentity.Recipient, target tcpResponseTarget) error {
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
func (cc *Conn) exchangeEnded(resp *pool.Message, state protectedtokens.State, record tcpPendingOSCOREResponse) bool {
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
func plaintextRequestOf(resp *pool.Message) tcpOSCORERequestContext {
	if resp.Context() == nil {
		return tcpOSCORERequestContext{}
	}
	request, _ := resp.Context().Value(tcpPlaintextRequestContextKey{}).(tcpOSCORERequestContext)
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
func (cc *Conn) answersPending(resp *pool.Message, state protectedtokens.State, pending tcpPendingOSCOREResponse, observation tcpOSCORERequestContext, observed bool) (bool, error) {
	waits := pending.answers(resp, state)
	carried, protected := requestOf(resp)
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
// taken for it if resp has the Observe option.
func (cc *Conn) refuseAnswerToAnotherRequest(resp *pool.Message, waits bool, pending tcpPendingOSCOREResponse, current tcpOSCORERequestContext, observed bool) error {
	carried, protected := requestOf(resp)
	if !protected {
		carried = plaintextRequestOf(resp)
	}
	if !carried.isOf(cc, resp.Token()) {
		return nil
	}
	if waits {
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
func (c tcpOSCORERequestContext) mayNotify(resp *pool.Message, current tcpOSCORERequestContext) bool {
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
func (c tcpOSCORERequestContext) isOf(cc *Conn, token message.Token) bool {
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
	if cc.oscoreProcessor == nil || resp.HasOption(message.OSCORE) {
		return nothingToRestore, nil
	}
	key := oscore.ExchangeTrackerKey(resp.Token())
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
func (cc *Conn) protectNotification(resp *pool.Message, key string, binding tcpOSCORERequestContext) (func() bool, bool, error) {
	response, err := poolMessageToOSCOREMessage(resp)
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
	resp.SetMessage(protected)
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
func (cc *Conn) storeObservationLocked(key string, binding tcpOSCORERequestContext) {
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
func (cc *Conn) endObservationLocked(key string, binding tcpOSCORERequestContext) func() bool {
	if current, observed := cc.oscoreObservations[key]; !observed || current.exchange != binding.exchange {
		return nothingToRestore
	}
	return cc.answerLocked(key, binding, func() {
		delete(cc.oscoreObservations, key)
		cc.setObservationEndedLocked(key, binding)
	})
}

func findTCPOSCOREOption(options message.Options) []byte {
	start, end, err := options.Find(message.OSCORE)
	if err != nil || end-start != 1 {
		return nil
	}
	return options[start].Value
}

// WriteMessage sends an coap message. A tokenless request cannot register an
// observation (limitparallelrequests.ErrTokenlessObserve).
//
// A request whose body does not fit in one block is sent in Block1 blocks
// after WriteMessage returns, each once the peer acknowledged the one before,
// only while the context of req is not done: cancel it only once the request
// is no longer needed, e.g. when the observation it registers ends.
// Its body is read again for each block, so do not change, read or close it
// until the final response came or the context is done.
//
// The error of a response, such as a notification, tells whether it was sent and
// whether to write it again: see the table in docs/oscore/oscore.md. One wrapping
// client.RequestNotSentError was not sent and may be written again from a new
// message, unless it also wraps oscore.ErrOSCORERequired.
func (cc *Conn) WriteMessage(req *pool.Message) error {
	if codes.IsRequestClassCode(req.Code()) {
		if err := limitparallelrequests.ValidateTokenlessObserve(req); err != nil {
			return err
		}
	}
	if !cc.peerBlockWiseTranferEnabled.Load() || cc.blockWise == nil {
		return cc.writeMessage(req)
	}
	defer cc.withObservationRequestInfo(req)()
	// Before the transfer of the later request could be replaced.
	check := func() error { return cc.checkAnsweredRequest(req) }
	if err := check(); err != nil {
		return err
	}
	// Block-wise checks again once it found what the response supersedes.
	defer responseadmission.Announce(req, check)()
	return cc.blockWise.WriteMessage(req, cc.blockwiseSZX, cc.Session().maxMessageSize, cc.RemoteAddr(), cc.writeMessage)
}

// Context returns the client's context.
//
// If connections was closed context is cancelled.
func (cc *Conn) Context() context.Context {
	return cc.session.Context()
}

// AsyncPing sends ping and receivedPong will be called when pong arrives. It returns cancellation of ping operation.
// The Ping write uses WriteTimeout, or 5 seconds when WriteTimeout is
// disabled, twice: once for waiting for other writes and for the TLS
// handshake, and once more for the write itself from its start, so it may
// take up to twice that in all. A write that times out after it has started
// closes the connection.
func (cc *Conn) AsyncPing(receivedPong func()) (func(), error) {
	token, err := message.GetToken()
	if err != nil {
		return nil, fmt.Errorf("cannot get token: %w", err)
	}
	writeTimeout := cc.session.writeTimeout
	if writeTimeout <= 0 {
		writeTimeout = pingWriteTimeout
	}
	req := cc.session.messagePool.AcquireMessage(cc.Context())
	req.SetToken(token)
	req.SetCode(codes.Ping)
	defer cc.ReleaseMessage(req)

	if _, loaded := cc.pongHandlerContainer.LoadOrStore(string(token), func(_ *responsewriter.ResponseWriter[*Conn], r *pool.Message) {
		if r.Code() == codes.Pong {
			receivedPong()
		}
	}); loaded {
		return nil, fmt.Errorf("cannot add token handler: %w", coapErrors.ErrKeyAlreadyExists)
	}
	removeTokenHandler := func() {
		_, _ = cc.pongHandlerContainer.LoadAndDelete(string(token))
	}
	err = cc.session.writeMessage(req, writeTimeout)
	if err != nil {
		removeTokenHandler()
		return nil, fmt.Errorf("cannot write request: %w", err)
	}
	return removeTokenHandler, nil
}

// Ping sends a PING and waits for PONG. Called from a handler, it first hands
// the received message queue to a new loop, so messages that the peer sends
// while it waits cannot fill the queue and stop the reader, which also reads
// the pong. Called elsewhere while a handler runs, it does the same, so later
// messages of the connection are handled alongside that handler.
func (cc *Conn) Ping(ctx context.Context) error {
	cc.receivedMessageReader.TryToReplaceLoop()
	return cc.Client.Ping(ctx)
}

// Run reads and process requests from a connection, until the connection is not closed.
func (cc *Conn) Run() (err error) {
	return cc.session.Run(cc)
}

func (cc *Conn) SetTCPSignalReceivedHandler(handler TCPSignalReceivedHandler) {
	cc.handlerMutex.Lock()
	defer cc.handlerMutex.Unlock()
	cc.tcpSignalReceivedHandler = handler
}

// AddOnClose calls f when connection processing ends. If close callbacks have
// already run, f is called immediately.
func (cc *Conn) AddOnClose(f EventFunc) {
	cc.session.AddOnClose(f)
}

// RemoteAddr gets remote address.
func (cc *Conn) RemoteAddr() net.Addr {
	return cc.session.RemoteAddr()
}

func (cc *Conn) LocalAddr() net.Addr {
	return cc.session.LocalAddr()
}

// Sequence acquires sequence number.
func (cc *Conn) Sequence() uint64 {
	return cc.session.Sequence()
}

// SetContextValue stores the value associated with key to context of connection.
// Setting a key again replaces its value. Each call copies the stored values,
// so the number of distinct keys is meant to stay small.
func (cc *Conn) SetContextValue(key interface{}, val interface{}) {
	cc.session.SetContextValue(key, val)
}

// Done signalizes that connection is not more processed.
func (cc *Conn) Done() <-chan struct{} {
	return cc.session.Done()
}

// CheckExpirations checks and remove expired items from caches.
func (cc *Conn) CheckExpirations(now time.Time) {
	cc.session.CheckExpirations(now, cc)
	if cc.blockWise != nil {
		cc.blockWise.CheckExpirations(now)
	}
	cc.oscoreMu.Lock()
	cc.expireTCPOSCOREExchangesLocked(now)
	cc.protectedTokensLocked().Expire(now)
	cc.expireTCPOSCOREResponseRequirementsLocked(now)
	cc.expireTCPPlaintextRequestsLocked(now)
	cc.oscoreMu.Unlock()
}

func (cc *Conn) expireTCPOSCOREExchangesLocked(now time.Time) {
	for token, exchange := range cc.oscoreExchanges {
		if exchange.cancelContext != nil && !exchange.cancelExpires.IsZero() &&
			!now.Before(exchange.cancelExpires) {
			cc.oscoreRequiredResponses.Remove(token, exchange.cancelExchange)
			// The cancellation may still be written.
			cc.releaseEDHOCMessage3CarriersLocked(token, exchange.cancelExchange)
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
		if !exchange.expires.IsZero() && !now.Before(exchange.expires) && !exchange.pendingCancellation(now) &&
			!cc.hasUnexpiredTCPOSCOREResponseRequirementLocked(token, exchange.exchange, now) &&
			!cc.hasUnexpiredTCPOSCOREResponseRequirementLocked(token, exchange.cancelExchange, now) {
			exchange.exchange.Abandoned()
			exchange.cancelExchange.Abandoned()
			cc.edhocMessage3Carriers.Delete(token)
			delete(cc.oscoreExchanges, token)
		}
	}
}

// hasOtherTCPOSCOREResponseRequirementLocked reports whether a protected
// response with key other than that to exchange is still required at now.
func (cc *Conn) hasOtherTCPOSCOREResponseRequirementLocked(key string, exchange oscore.Exchange, now time.Time) bool {
	if !cc.oscoreRequiredResponses.Has(key, now) {
		return false
	}
	_, ok := cc.oscoreRequiredResponses[key][exchange]
	return !ok || len(cc.oscoreRequiredResponses[key]) > 1
}

func (cc *Conn) hasUnexpiredTCPOSCOREResponseRequirementLocked(
	key string,
	exchange oscore.Exchange,
	now time.Time,
) bool {
	if exchange == (oscore.Exchange{}) {
		return false
	}
	requirements := cc.oscoreRequiredResponses[key]
	expires, exists := requirements[exchange]
	return exists && (expires.IsZero() || now.Before(expires))
}

func (cc *Conn) expireTCPOSCOREResponseRequirementsLocked(now time.Time) {
	cc.oscoreRequiredResponses.Expire(now)
}

func (cc *Conn) AcquireMessage(ctx context.Context) *pool.Message {
	return cc.session.AcquireMessage(ctx)
}

func (cc *Conn) ReleaseMessage(m *pool.Message) {
	cc.session.ReleaseMessage(m)
}

// ReleaseMessageIfNotHijacked releases only the captured message acquisition
// when the handler did not take ownership of it.
func (cc *Conn) ReleaseMessageIfNotHijacked(m *pool.Message, generation uint64) {
	cc.session.ReleaseMessageIfNotHijacked(m, generation)
}

// NetConn returns the underlying connection that is wrapped by cc. The Conn returned is shared by all invocations of NetConn, so do not modify it.
func (cc *Conn) NetConn() net.Conn {
	return cc.session.NetConn()
}

// requestContextOrBackground returns the context of req, or
// context.Background when req has none.
func requestContextOrBackground(req *pool.Message) context.Context {
	if ctx := req.Context(); ctx != nil {
		return ctx
	}
	return context.Background()
}

// DoObserve subscribes for every change with request.
func (cc *Conn) doObserve(req *pool.Message, observeFunc func(req *pool.Message)) (client.Observation, error) {
	// The registration is answered, or failed, once this returns: see do.
	defer cc.abandonEDHOCMessage3(req.Token())
	originalContext := req.Context()
	req.SetContext(context.WithValue(requestContextOrBackground(req), tcpOSCORERequestConsumerKey{}, true))
	// The observation does not keep req, which belongs to the caller, who
	// may send it again: it must not stay marked as a request that a
	// consumer waits for.
	defer req.SetContext(originalContext)
	return cc.observeManaged(req, func() (client.Observation, error) {
		obs, err := cc.observationHandler.NewObservation(req, observeFunc)
		if err != nil {
			cc.releaseTCPOSCOREResponseRequirement(req)
			// A nil interface, not a typed nil.
			return nil, err
		}
		return obs, nil
	})
}

// CancelObservation releases what the connection keeps for the observation
// with token that has ended. See CancelObservationInstance.
func (cc *Conn) CancelObservation(token message.Token) {
	cc.CancelObservationInstance(token, nil)
}

// CancelObservationInstance releases what the connection keeps for the
// observation with token that has ended: observation is that observation, as
// the observation handler passes it, or nil when it is not known. The
// block-wise transfers of its notifications end, but not those of a later
// observation or Do that reuses the token. Likewise, a known observation
// releases only the OSCORE exchange and the requirements of protected
// responses of its own registration, or of a registration with the token
// that has no owner (see releasedWithOSCOREObservation), not those of a later
// observation or request with the token, and no OSCORE binding of an
// observation that the peer registered: those belong to the peer, not to this
// observation.
func (cc *Conn) CancelObservationInstance(token message.Token, observation any) {
	if cc.blockWise != nil {
		// A later observation may reuse the token: no continuation of a
		// notification of this one may deliver to it.
		cc.blockWise.CancelNotificationContinuations(token, observation)
	}
	cc.oscoreMu.Lock()
	defer cc.oscoreMu.Unlock()
	cc.releaseOSCOREObservationLocked(string(token), observation)
}

// cancelPeerObservationLocked ends the protected observation of key that the
// peer registered, as CancelObservation does. oscoreMu must be held.
func (cc *Conn) cancelPeerObservationLocked(key string) {
	state, record := cc.protectedTokensLocked().Get(key, time.Now())
	if observation, observed := cc.oscoreObservations[key]; observed {
		delete(cc.oscoreObservations, key)
		// A notification written afterwards is refused, not sent in
		// plaintext. A request that waits for its answer, such as a
		// deregistration or another registration, keeps its record.
		cc.setObservationEndedLocked(key, observation)
		return
	}
	// A final notification may be being written: the record is set again,
	// so that the observation is not put back if that notification is not
	// sent (see answerLocked). The record of a deregistration that waits
	// for its answer, e.g. as it came while the final notification was
	// protected, is put back as it is, binding and expiry included: put back,
	// it is still a record set since.
	switch state {
	case protectedtokens.Ended:
		cc.protectedTokensLocked().SetEnded(key, record, time.Now())
	case protectedtokens.Pending:
		now := time.Now()
		cc.protectedTokensLocked().Restore(key, cc.protectedTokensLocked().Snapshot(key, now), now)
	}
}

// releaseOSCOREObservationLocked releases the OSCORE state that the ended
// observation with key keeps, as CancelObservationInstance describes it.
func (cc *Conn) releaseOSCOREObservationLocked(key string, observation any) {
	if observation == nil {
		cc.forgetOSCOREObservationsLocked(key)
	} else {
		cc.removeOSCORERegistrationRequirementsLocked(key, observation)
	}
	exchange, ok := cc.oscoreExchanges[key]
	if !ok || !exchange.observe || observation != nil && !releasedWithOSCOREObservation(exchange.owner, observation) {
		return
	}
	// The entry is kept until it expires, not deleted: Observation.Cancel
	// releases the observation before it sends the Observe cancellation,
	// which must find the registration (see writeProtectedRequest), so that
	// the final response of the registration that may still arrive before the
	// response to the cancellation is verified, and leaves the entry for that
	// response (see updateTCPOSCOREExchangeResponse).
	// Requests held back while the registration carries EDHOC message_3 do
	// not wait for that expiry.
	cc.releaseEDHOCMessage3CarriersLocked(key, exchange.exchange)
	expires := cc.oscoreObserveCancelExpiry()
	exchange.released = true
	if exchange.registration != nil && (exchange.owner != nil || observation == nil) {
		// A registration without an owner, e.g. one sent with Do, is not
		// marked for the release of a known observation, which may come late,
		// after that registration took the token: the responses to it would
		// be dropped, while its caller waits for them.
		exchange.registration.released.Store(true)
	}
	exchange.expires = expires
	if exchange.cancelContext != nil {
		// A cancellation that a Do still waits for does not expire before the
		// Do ends (see startTCPOSCORECancellationExpiryLocked).
		if !exchange.cancelExpires.IsZero() || !cc.isTCPOSCOREResponseAwaitedLocked(key, exchange.cancelExchange) {
			exchange.cancelExpires = expires
		}
	} else {
		cc.oscoreRequiredResponses.Remove(key, exchange.exchange)
	}
	cc.oscoreExchanges[key] = exchange
}

// forgetOSCOREObservationsLocked removes what is recorded for the observations
// with key, whichever observation it belongs to. It is called with oscoreMu
// held.
func (cc *Conn) forgetOSCOREObservationsLocked(key string) {
	cc.cancelPeerObservationLocked(key)
	cc.oscoreRequiredResponses.RemoveMatching(key, func(exchange oscore.Exchange) bool {
		return exchange.IsObserve()
	})
	delete(cc.oscoreRegistrationOwners, key)
	if request, ok := cc.oscorePlaintextRequests[key]; ok && request.observe && request.owner == nil {
		// An observation registered in plaintext with WriteMessage.
		delete(cc.oscorePlaintextRequests, key)
	}
}

// releasedWithOSCOREObservation reports whether the OSCORE state of an Observe
// registration whose owner is owner is released with observation, an ended
// observation with the token of the registration: when observation owns it,
// or when it has no owner. Every registration of the observation handler has
// an owner (see oscoreRegistrationOwner), so a registration without one was
// sent with Do: the release goes by the token for it, as it did before owners
// were recorded.
func releasedWithOSCOREObservation(owner, observation any) bool {
	return owner == nil || owner == observation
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

// releaseOSCORERegistrationOfEndedOwnerLocked releases what a registration
// with key has just published for owner, the observation that it registers,
// when owner has already ended. The owner is looked up before oscoreMu is
// taken, so it can end, and its release run and find nothing, before its
// registration is published. The observation handler makes an observation
// inactive before it lets the connection release it under oscoreMu: if owner
// is still active here, that release runs after this and finds what is
// published; otherwise it may have run already, and the release is done here.
func (cc *Conn) releaseOSCORERegistrationOfEndedOwnerLocked(key string, owner any) {
	if owner == nil || cc.isActiveObservation(key, owner) {
		return
	}
	cc.releaseOSCOREObservationLocked(key, owner)
}

// isActiveObservation reports whether observation is the active observation
// of the observation handler with key. The handler does not call the
// connection while it looks the observation up, so oscoreMu may be held.
func (cc *Conn) isActiveObservation(key string, observation any) bool {
	o, ok := cc.observationHandler.GetObservationByToken(message.Token(key))
	return ok && any(o) == observation
}

// addOSCORERegistrationOwnerLocked records that the requirement of a
// protected response to exchange, the Observe registration with key, belongs
// to owner. Nothing is recorded for a nil owner.
func (cc *Conn) addOSCORERegistrationOwnerLocked(key string, exchange oscore.Exchange, owner any) {
	if owner == nil {
		return
	}
	if cc.oscoreRegistrationOwners == nil {
		cc.oscoreRegistrationOwners = make(map[string]map[oscore.Exchange]any)
	}
	owners := cc.oscoreRegistrationOwners[key]
	if owners == nil {
		owners = make(map[oscore.Exchange]any)
		cc.oscoreRegistrationOwners[key] = owners
	}
	owners[exchange] = owner
}

// removeOSCORERegistrationRequirementsLocked removes the requirements of
// protected responses to the Observe registrations with key that are released
// with observation (see releasedWithOSCOREObservation). It forgets as well the
// owners of requirements that are gone.
func (cc *Conn) removeOSCORERegistrationRequirementsLocked(key string, observation any) {
	owners := cc.oscoreRegistrationOwners[key]
	cc.oscoreRequiredResponses.RemoveMatching(key, func(exchange oscore.Exchange) bool {
		return exchange.IsObserve() && releasedWithOSCOREObservation(owners[exchange], observation)
	})
	for exchange := range owners {
		if _, required := cc.oscoreRequiredResponses[key][exchange]; !required {
			delete(owners, exchange)
		}
	}
	if len(owners) == 0 {
		delete(cc.oscoreRegistrationOwners, key)
	}
}

// ProcessReceivedMessageWithHandler calls handler for req and writes the
// response. Connection shutdown waits for it to return before running OnClose
// callbacks, also when it runs in another goroutine than the reader loop. Once
// received message processing has stopped, it releases req without calling
// handler, unless another handler is still running, as it may be waiting for
// this call. A processor set by WithProcessReceivedMessageFunc that hands
// messages to other goroutines must run their handlers through it.
func (cc *Conn) ProcessReceivedMessageWithHandler(req *pool.Message, handler HandlerFunc) {
	if cc.receivedMessageReader == nil {
		cc.processReceivedMessageWithHandler(req, handler)
		return
	}
	if !cc.receivedMessageReader.RunHandler(func() { cc.processReceivedMessageWithHandler(req, handler) }) {
		cc.session.messagePool.ReleaseMessage(req)
	}
}

func (cc *Conn) processReceivedMessageWithHandler(req *pool.Message, handler HandlerFunc) {
	generation := req.Generation()
	// As the session classified it: a message of a reserved class is
	// handled as a request, see requiresOSCORERequestProcessing.
	reqIsRequest := requiresOSCORERequestProcessing(req.Code())
	requestObserve, requestObserveErr := req.Observe()
	requestToken := oscore.ExchangeTrackerKey(req.Token())
	reqContext := req.Context()
	origResp := cc.AcquireMessage(cc.Context())
	origResp.SetToken(req.Token())
	w := responsewriter.New(origResp, cc, req.Options()...)
	var (
		requestBinding    tcpOSCORERequestContext
		hasRequestBinding bool
	)
	if reqContext != nil {
		requestBinding, hasRequestBinding = reqContext.Value(tcpOSCORERequestContextKey{}).(tcpOSCORERequestContext)
		if !hasRequestBinding {
			requestBinding, _ = reqContext.Value(tcpPlaintextRequestContextKey{}).(tcpOSCORERequestContext)
		}
	}
	// Before the handler runs, so that a separate response that it starts is
	// protected also when it is sent before the handler returns.
	if reqIsRequest && !cc.rememberOSCORERequest(requestToken, requestBinding, hasRequestBinding, requestObserve, requestObserveErr) {
		cc.Session().errors(fmt.Errorf("%v: dropped a plaintext request with the token of a protected exchange", cc.RemoteAddr()))
		cc.ReleaseMessage(origResp)
		cc.session.messagePool.ReleaseMessageIfNotHijacked(req, generation)
		return
	}
	// Also for a handler that is not that of the configuration, or that
	// replaces its response.
	cc.separatingOtherExchanges(handler)(w, req)
	defer cc.ReleaseMessage(w.Message())
	cc.session.messagePool.ReleaseMessageIfNotHijacked(req, generation)
	// A response with code Empty is no response: over TCP nothing is sent,
	// and a separate response may follow.
	// The request stays pending until its response is protected and the
	// observation that the response registers, ends or keeps is updated, so
	// that a notification written meanwhile never finds the request answered
	// without its observation. It ends before the response is written, as
	// the peer may reuse the token once it has the response.
	ended := !reqIsRequest || !w.Message().IsModified() || w.Message().Code() == codes.Empty
	endPending := func() {
		if !ended {
			ended = true
			cc.endPendingOSCOREResponse(requestToken, requestBinding.exchange, hasRequestBinding)
		}
	}
	defer endPending()
	if !w.Message().IsModified() {
		return
	}
	if !cc.shouldWriteHandlerMessage(reqIsRequest, w.Message().Code()) {
		return
	}
	if cc.oscoreProcessor != nil && hasRequestBinding {
		if err := cc.protectTCPResponseWithFallback(
			w.Message(), requestBinding, requestToken, requestObserve, requestObserveErr,
		); err != nil {
			cc.session.errors(err)
			return
		}
	}
	endPending()
	cc.writeHandlerMessage(w.Message(), reqIsRequest, hasRequestBinding)
}

// shouldWriteHandlerMessage reports whether the message with code that a
// handler set is written. Handling a received response, only a request (the
// next block of a block-wise transfer) or a signal is. Handling a request, a
// message with a request code is not a response (RFC 7252 §5.2), so it is
// reported and not sent; a reply with a code of a reserved class is replaced
// with 5.00 before. Nor is a message with code 0.00: over TCP there is no
// acknowledgement for it to be (RFC 8323 §2), and the peer ignores it (RFC
// 8323 §3.4), so a response the No-Response option suppressed sends nothing
// even if the handler modified the message afterwards.
func (cc *Conn) shouldWriteHandlerMessage(reqIsRequest bool, code codes.Code) bool {
	if !reqIsRequest {
		return codes.IsRequestClassCode(code) || isTCPSignalCode(code)
	}
	if code == codes.Empty {
		return false
	}
	if !codes.IsResponseClassCode(code) && !isTCPSignalCode(code) {
		// A request code, or a code of a reserved class, is not a response
		// code.
		cc.Session().errors(fmt.Errorf("cannot reply to %v with %v: a response needs a response code", cc.RemoteAddr(), code))
		return false
	}
	return true
}

// isReservedCodeClass reports whether code has a reserved class, 1.xx, 6.xx
// or 7.xx (RFC 7252 §12.1), and is not an assigned signal (RFC 8323 §5).
func isReservedCodeClass(code codes.Code) bool {
	return code != codes.Empty && !codes.IsRequestClassCode(code) && !codes.IsResponseClassCode(code) && !isTCPSignalCode(code)
}

// replacingReservedClassReplies returns handler, wrapped so that a reply to a
// request with a code of a reserved class, which is not a response (RFC 7252
// §12.1), is reported and replaced with 5.00 (Internal Server Error) without
// options or payload, as the handler had set it with SetResponse. It is
// replaced before block-wise and OSCORE process the reply, so the peer gets an
// answer, protected as any response to an OSCORE request, unless its
// No-Response option suppresses 5.xx; the connection goes on. Only the
// handler of the configuration is wrapped: a handler passed to
// ProcessReceivedMessageWithHandler gets no replacement.
func (cc *Conn) replacingReservedClassReplies(handler HandlerFunc) HandlerFunc {
	if handler == nil {
		return nil
	}
	return func(w *responsewriter.ResponseWriter[*Conn], r *pool.Message) {
		reqIsRequest := requiresOSCORERequestProcessing(r.Code())
		handler(w, r)
		replaceReservedClassReply(w, reqIsRequest, cc.RemoteAddr(), func(err error) { cc.Session().errors(err) })
	}
}

// separatingOtherExchanges returns handler, wrapped so that a response to a
// request which has the token of another exchange, such as a notification that
// the handler set with SetMessage, is written as with WriteMessage: it is
// protected for the exchange of its token, or refused, and its blocks are
// served to that exchange. This happens before block-wise takes it for the
// response to the request, which the handler has then not answered. An error is
// reported and keeps the connection. A response without a token answers the
// request. One that the handler of a protected request set is refused, never
// sent in plaintext, when its token belongs to no protected exchange: it may be
// the answer to that request with a wrong token. As any response of a handler, it is
// written before the next message is handled. Without OSCORE, a response is
// sent as the handler set it.
func (cc *Conn) separatingOtherExchanges(handler HandlerFunc) HandlerFunc {
	if handler == nil {
		return nil
	}
	return func(w *responsewriter.ResponseWriter[*Conn], r *pool.Message) {
		if cc.oscoreProcessor == nil || !requiresOSCORERequestProcessing(r.Code()) {
			handler(w, r)
			return
		}
		exchange := otherexchange.Of(w, r, hasOSCORERequestContext(r))
		handler(w, r)
		msg := otherexchange.Take(cc, w, exchange, func() bool { return cc.hasProtectedExchange(nil) })
		if msg == nil {
			return
		}
		defer cc.ReleaseMessage(msg)
		err := otherexchange.Check(msg)
		if err == nil {
			err = cc.WriteMessage(msg)
		}
		if err != nil {
			cc.Session().errors(fmt.Errorf("cannot write response to %v: %w", cc.RemoteAddr(), err))
		}
	}
}

// hasOSCORERequestContext reports whether req was protected with OSCORE.
func hasOSCORERequestContext(req *pool.Message) bool {
	if req.Context() == nil {
		return false
	}
	_, ok := req.Context().Value(tcpOSCORERequestContextKey{}).(tcpOSCORERequestContext)
	return ok
}

// replaceReservedClassReply replaces the reply in w; see
// replacingReservedClassReplies.
func replaceReservedClassReply(w *responsewriter.ResponseWriter[*Conn], reqIsRequest bool, peer net.Addr, report func(error)) {
	msg := w.Message()
	if !reqIsRequest || !msg.IsModified() || !isReservedCodeClass(msg.Code()) {
		return
	}
	code := msg.Code()
	// An error only reports that No-Response suppresses the 5.00, which
	// SetResponse then discards.
	if err := w.SetResponse(codes.InternalServerError, message.TextPlain, nil); err != nil {
		report(fmt.Errorf("cannot reply to %v with %v: a response needs a response code, and No-Response suppresses %v: nothing is sent", peer, code, codes.InternalServerError))
		return
	}
	report(fmt.Errorf("cannot reply to %v with %v: a response needs a response code, %v is sent instead", peer, code, codes.InternalServerError))
}

// writeHandlerMessage writes the message a handler set and closes the
// connection when that write fails, unless only the exchange of a request
// continuation has ended.
func (cc *Conn) writeHandlerMessage(msg *pool.Message, reqIsRequest, hasRequestBinding bool) {
	// Only a request written while handling a received response (the next
	// block of a block-wise transfer) continues an exchange of this endpoint;
	// shouldWriteHandlerMessage drops a request set as a reply to a request.
	continuesExchange := !reqIsRequest && codes.IsRequestClassCode(msg.Code())
	if !continuesExchange {
		// The handler may replace the reply with a message from another
		// connection. Only this connection's context may interrupt its write.
		msg.SetContext(cc.Context())
	}
	// A continuation keeps the context of its exchange, so ending that
	// exchange abandons only it.
	exchangeContext := msg.Context()
	var err error
	if cc.oscoreProcessor != nil && !hasRequestBinding &&
		requiresOSCORERequestProcessing(msg.Code()) {
		err = cc.writeMessage(msg)
	} else {
		err = cc.Session().WriteMessage(msg)
	}
	if err != nil {
		if continuesExchange && exchangeAbandonedBeforeWrite(exchangeContext, err) {
			return
		}
		if continuesExchange && errors.Is(err, errTCPOSCOREContinuationOfReleasedExchange) {
			// Nothing was written.
			return
		}
		if errors.Is(err, coapNet.ErrWriteShutdown) {
			// An Abort was the last frame; Run drains and closes the
			// connection, and closing it here would cut the drain short.
			return
		}
		if errC := cc.Close(); errC != nil {
			cc.Session().errors(fmt.Errorf("cannot close connection: %w", errC))
		}
		cc.Session().errors(fmt.Errorf("cannot write response to %v: %w", cc.RemoteAddr(), err))
	}
}

// exchangeAbandonedBeforeWrite reports whether a request continuation was not
// written at all because ctx, the context of its exchange, was canceled or
// passed its deadline (see writecontext.ExchangeEnded). Giving up on a request
// is the application's choice; keeping the connection afterwards is ours, and
// is safe only because no byte of the frame reached the stream. A server write
// timeout, or a write that had started, still closes the connection.
func exchangeAbandonedBeforeWrite(ctx context.Context, err error) bool {
	var notSent *client.RequestNotSentError
	return errors.As(err, &notSent) && writecontext.ExchangeEnded(ctx, err)
}

func isTCPSignalCode(code codes.Code) bool {
	switch code {
	case codes.CSM, codes.Ping, codes.Pong, codes.Release, codes.Abort:
		return true
	default:
		return false
	}
}

func (cc *Conn) protectTCPResponseWithFallback(
	response *pool.Message,
	binding tcpOSCORERequestContext,
	token string,
	observeValue uint32,
	observeErr error,
) error {
	err := cc.protectTCPResponseForRequest(response, binding, token, observeValue, observeErr)
	if err == nil {
		return nil
	}
	cc.session.errors(err)
	errorCode := codes.InternalServerError
	if errors.Is(err, oscore.ErrPlaintextTooLarge) {
		errorCode = codes.RequestEntityTooLarge
	}
	response.SetMessage(message.Message{
		Code:  errorCode,
		Token: message.Token(token),
	})
	if fallbackErr := cc.protectTCPResponseForRequest(
		response, binding, token, observeValue, observeErr,
	); fallbackErr != nil {
		return fmt.Errorf("cannot protect OSCORE error response: %w (initial response protection failed: %w)",
			fallbackErr, err)
	}
	return nil
}

// protectTCPResponse replaces response with its protected form for the
// request binding.
func protectTCPResponse(response *pool.Message, binding tcpOSCORERequestContext) error {
	outer, err := poolMessageToOSCOREMessage(response)
	if err != nil {
		return fmt.Errorf("read response for OSCORE: %w", err)
	}
	var protected message.Message
	if tcpOSCOREResponseNeedsPartialIV(binding, outer.Options) {
		protected, err = binding.context.ProtectResponseWithPartialIV(outer, binding.exchange)
	} else {
		protected, err = binding.context.ProtectResponse(outer, binding.exchange)
	}
	if err != nil {
		return fmt.Errorf("protect OSCORE response: %w", err)
	}
	response.SetMessage(protected)
	return nil
}

func (cc *Conn) protectTCPResponseForRequest(
	response *pool.Message,
	binding tcpOSCORERequestContext,
	token string,
	observeValue uint32,
	observeErr error,
) error {
	if err := protectTCPResponse(response, binding); err != nil {
		return err
	}
	cc.oscoreMu.Lock()
	defer cc.oscoreMu.Unlock()
	if !cc.handlerResponseOwnsTokenLocked(token, binding) {
		return nil
	}
	cc.updateTCPOSCOREObservationLocked(response, binding, token, observeValue, observeErr)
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
func (cc *Conn) handlerResponseOwnsTokenLocked(key string, binding tcpOSCORERequestContext) bool {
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

// updateTCPOSCOREObservationLocked updates the observation of token after
// response, protected for the request binding, which had the Observe value
// observeValue unless observeErr, was written. An observation that ends is
// remembered as ended, so that a later notification is refused.
func (cc *Conn) updateTCPOSCOREObservationLocked(
	response *pool.Message,
	binding tcpOSCORERequestContext,
	token string,
	observeValue uint32,
	observeErr error,
) {
	switch {
	case observeErr == nil && observeValue == 1:
		if current, exists := cc.oscoreObservations[token]; exists &&
			observationidentity.Same(current.context, binding.context) &&
			oscore.MatchesObserveRegistration(current.options, binding.options) {
			delete(cc.oscoreObservations, token)
			_, record := cc.protectedTokensLocked().Get(token, time.Now())
			cc.protectedTokensLocked().SetEnded(token, endedRecordOf(record, binding), time.Now())
		}
	case observeErr == nil && observeValue == 0 &&
		response.Code() >= codes.Created && response.Code() < codes.BadRequest &&
		response.HasOption(message.Observe):
		cc.storeObservationLocked(token, binding)
		cc.protectedTokensLocked().Remove(token)
	case binding.exchange.IsObserve() && !response.HasOption(message.Observe):
		// The request of another OSCORE identity does not end it.
		if current, exists := cc.oscoreObservations[token]; exists &&
			observationidentity.Same(current.context, binding.context) {
			delete(cc.oscoreObservations, token)
			_, record := cc.protectedTokensLocked().Get(token, time.Now())
			cc.protectedTokensLocked().SetEnded(token, endedRecordOf(record, binding), time.Now())
		}
	}
}

// protectedTokensLocked returns the tokens of protected requests that the
// connection remembers. oscoreMu must be held.
func (cc *Conn) protectedTokensLocked() *protectedtokens.Records[tcpPendingOSCOREResponse] {
	if cc.oscoreProtectedTokens == nil {
		cc.oscoreProtectedTokens = protectedtokens.New[tcpPendingOSCOREResponse](MaxOSCOREProtectedTokens, tcpOSCOREProtectedTokenLifetime)
	}
	return cc.oscoreProtectedTokens
}

// tokenRecordOf is the record of a token that the request with binding
// answered, or whose observation ended: only the arrival of the request (see
// handlerResponseOwnsTokenLocked) and its security context are kept.
func tokenRecordOf(binding tcpOSCORERequestContext) tcpPendingOSCOREResponse {
	return tcpPendingOSCOREResponse{binding: tcpOSCORERequestContext{arrival: binding.arrival, context: binding.context}}
}

// recordOf is tokenRecordOf that keeps what p, the record of the token before,
// tells of other requests and observations with the token.
func (p tcpPendingOSCOREResponse) recordOf(binding tcpOSCORERequestContext) tcpPendingOSCOREResponse {
	record := tokenRecordOf(binding)
	record.ended, record.unanswered = p.ended, p.unanswered
	return record
}

// endedRecordOf is the record of a token, record before, once the observation
// of binding ended: a later request that was already answered with the token
// stays the latest one (see handlerResponseOwnsTokenLocked).
func endedRecordOf(record tcpPendingOSCOREResponse, binding tcpOSCORERequestContext) tcpPendingOSCOREResponse {
	if record.binding.arrival > binding.arrival {
		binding = record.binding
	}
	return record.recordOf(binding)
}

// setObservationEndedLocked records that the observation of binding with key
// ended (see protectedtokens.Records.EndObservation). oscoreMu must be held.
func (cc *Conn) setObservationEndedLocked(key string, binding tcpOSCORERequestContext) {
	records := cc.protectedTokensLocked()
	_, record := records.Get(key, time.Now())
	records.EndObservation(key, endedRecordOf(record, binding), time.Now())
	records.Update(key, func(record *tcpPendingOSCOREResponse) { record.ended.Add(binding.context) })
}

// tcpPendingOSCOREResponse is a protected request whose handler may answer
// it with a separate response.
type tcpPendingOSCOREResponse struct {
	// otherIdentity tells of a request that, when it came, its token
	// belonged to a waiting request or an observation of another OSCORE
	// identity (see sharesToken).
	otherIdentity bool
	// ended holds the identities whose observation with the token ended since
	// one was last registered, and unanswered those whose request with it was
	// followed by another one before its answer. Requests that are answered
	// with the token since do not change them.
	ended, unanswered observationidentity.Identities
	binding           tcpOSCORERequestContext
	observeValue      uint32
	observeErr        error
	// plaintextArrival is, in the record of a token whose protected exchange is
	// over, the arrival of the latest plaintext request with the token since:
	// the token is no longer that of a protected request (see
	// handlerResponseOwnsTokenLocked).
	plaintextArrival uint64
}

// setAnsweredLocked records that pending, the request of token, is answered:
// a deregistration ends its observation, also one that was already canceled,
// so that answered requests do not push the token out and a late notification
// is still refused. oscoreMu must be held.
func (cc *Conn) setAnsweredLocked(token string, pending tcpPendingOSCOREResponse) {
	if pending.observeErr == nil && pending.observeValue == 1 {
		cc.protectedTokensLocked().SetEnded(token, endedRecordOf(pending, pending.binding), time.Now())
		return
	}
	cc.protectedTokensLocked().SetAnswered(token, pending.recordOf(pending.binding), time.Now())
}

// sharesToken reports whether resp, written with the token of p but not with
// the context of a protected request with it, may be for another OSCORE
// identity than that of p: for its observation or waiting request, or, with
// Observe, as a late notification of its observation that ended.
func (p tcpPendingOSCOREResponse) sharesToken(resp *pool.Message) bool {
	return p.otherIdentity || resp.HasOption(message.Observe) && p.ended.HasOther(p.binding.context)
}

// arrivesWith sets what p, a request that just came, tells of the exchanges of
// other OSCORE identities with its token: observation, if observed, and
// previous, the record in state.
func (p *tcpPendingOSCOREResponse) arrivesWith(state protectedtokens.State, previous tcpPendingOSCOREResponse, observation tcpOSCORERequestContext, observed bool) {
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
func (p tcpPendingOSCOREResponse) registers() bool {
	return p.observeErr == nil && p.observeValue == 0
}

// answers reports whether resp, written with the token of p, a record in
// state, answers the protected request of p rather than being a notification
// of an observation with the token: a request that waits for its answer, such
// as a deregistration, gets a response without Observe, and a registration
// any response.
func (p tcpPendingOSCOREResponse) answers(resp *pool.Message, state protectedtokens.State) bool {
	return state == protectedtokens.Pending &&
		(!resp.HasOption(message.Observe) || p.registers())
}

// MaxOSCOREProtectedTokens bounds the tokens of protected requests that a
// connection remembers so that a response sent outside the handler's own
// response, such as a separate response or a late notification, is protected
// or refused rather than sent in plaintext (see WriteMessage): up to this many
// requests that wait for a separate response, and as many whose exchange
// ended. When more are needed, the oldest of that kind is forgotten; with
// oscore.PlaintextDisabled, a response whose token is not remembered is
// refused.
const MaxOSCOREProtectedTokens = 1024

// tcpOSCOREProtectedTokenLifetime is how long a token is remembered, the
// EXCHANGE_LIFETIME of RFC 7252 section 4.8.2.
const tcpOSCOREProtectedTokenLifetime = 247 * time.Second

// rememberOSCORERequest records a request about to be handled, so that a
// separate response to it is protected if it was, and sent as it is if not.
// It reports whether the request is handled. A plaintext request with the
// token of a protected request that waits for its answer, or of a protected
// observation, is not: a response written for the token would be taken for
// the answer to the protected request. When a protected and a plaintext request
// with the token wait for their answers at once, a separate response is
// refused. binding is that of the request, also of a plaintext one.
func (cc *Conn) rememberOSCORERequest(token string, binding tcpOSCORERequestContext, protected bool, observeValue uint32, observeErr error) bool {
	if cc.oscoreProcessor == nil {
		return true
	}
	now := time.Now()
	cc.oscoreMu.Lock()
	defer cc.oscoreMu.Unlock()
	state, previous := cc.protectedTokensLocked().Get(token, now)
	if !protected {
		if _, observed := cc.oscoreObservations[token]; observed || state == protectedtokens.Pending {
			return false
		}
		if state.Refused() {
			cc.protectedTokensLocked().Update(token, func(record *tcpPendingOSCOREResponse) {
				record.plaintextArrival = max(record.plaintextArrival, binding.arrival)
			})
		} else {
			cc.protectedTokensLocked().SetPlaintextPending(token, now)
		}
		return true
	}
	if state == protectedtokens.PlaintextPending {
		cc.protectedTokensLocked().SetAnswered(token, tokenRecordOf(binding), now)
		return true
	}
	// The response that registered the observation of the token, if any, is no
	// longer undone if it is not sent: the record of this request may be gone
	// by then (see protectedtokens.Answer).
	cc.notificationAllowedLocked(token)
	pending := tcpPendingOSCOREResponse{binding: binding, observeValue: observeValue, observeErr: observeErr}
	observation, observed := cc.oscoreObservations[token]
	pending.arrivesWith(state, previous, observation, observed)
	cc.protectedTokensLocked().SetPending(token, pending, now)
	return true
}

// endPendingOSCOREResponse records that the handler answered the request with
// token, protected with exchange if protected: a later response with the
// token is refused, unless the answer makes the request an observation (see
// updateTCPOSCOREObservationLocked). A record of a later request with the
// token is kept.
func (cc *Conn) endPendingOSCOREResponse(token string, exchange oscore.Exchange, protected bool) {
	if cc.oscoreProcessor == nil {
		return
	}
	cc.oscoreMu.Lock()
	defer cc.oscoreMu.Unlock()
	state, pending := cc.protectedTokensLocked().Get(token, time.Now())
	if !protected {
		if state == protectedtokens.PlaintextPending {
			cc.protectedTokensLocked().Remove(token)
		}
		return
	}
	if state != protectedtokens.Pending || pending.binding.exchange != exchange {
		return
	}
	cc.setAnsweredLocked(token, pending)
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
func (cc *Conn) protectSeparateResponse(resp *pool.Message, key string, state protectedtokens.State, pending tcpPendingOSCOREResponse) (func() bool, error) {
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
func (cc *Conn) answerPendingRequest(resp *pool.Message, key string, pending tcpPendingOSCOREResponse) (func() bool, error) {
	response, err := poolMessageToOSCOREMessage(resp)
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
func (cc *Conn) commitSeparateResponse(resp *pool.Message, protected message.Message, key string, pending tcpPendingOSCOREResponse) (func() bool, error) {
	cc.oscoreMu.Lock()
	defer cc.oscoreMu.Unlock()
	commit, notSent, err := cc.separateResponseOwnsTokenLocked(resp, key, pending, pending.registers())
	if err != nil {
		return nil, err
	}
	resp.SetMessage(protected)
	if !commit {
		return notSent, nil
	}
	// The request is answered: a later response with the token is refused,
	// unless this one makes the request an observation. It is answered
	// before resp is written, as the peer may reuse the token once it has
	// resp. When resp is then certainly not sent, the request is not
	// answered: its record and observation are put back, so that the response
	// may be sent again, unless the token has changed meanwhile, e.g. for a
	// later request with it (see protectedtokens.Answer).
	return cc.answerLocked(key, pending.binding, func() {
		cc.setAnsweredLocked(key, pending)
		cc.updateTCPOSCOREObservationLocked(resp, pending.binding, key, pending.observeValue, pending.observeErr)
	}), nil
}

// answerLocked calls answer, which records that a response protected for
// binding answered its request, that of key, or ended its observation, and
// returns the function to call when that response is then certainly not sent
// (see protectedtokens.Answer). That function reports whether the exchange has
// ended all the same: the request or observation was not put back, and the
// token has neither an observation of its OSCORE identity by now nor a
// registration of it that waits for its answer. oscoreMu must be held.
func (cc *Conn) answerLocked(key string, binding tcpOSCORERequestContext, answer func()) func() bool {
	restore := protectedtokens.Answer(&cc.oscoreMu, cc.protectedTokensLocked(), cc.oscoreObservations, key, binding.exchange,
		func(a, b tcpOSCORERequestContext) bool {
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

// protectBadOptionResponse protects resp, a 4.02 Bad Option reply, when req
// was an OSCORE-protected request that was unprotected successfully, without
// changing the observation state of its token. See protectBadOptionResponse in
// udp/client for the reasons. It reports whether req was protected. On an
// error, resp is left unchanged and must not be sent.
func (cc *Conn) protectBadOptionResponse(req, resp *pool.Message) (bool, error) {
	if cc == nil || cc.oscoreProcessor == nil || req.Context() == nil {
		return false, nil
	}
	binding, ok := req.Context().Value(tcpOSCORERequestContextKey{}).(tcpOSCORERequestContext)
	if !ok {
		return false, nil
	}
	if err := protectTCPResponse(resp, binding); err != nil {
		return true, err
	}
	return true, nil
}

func (cc *Conn) blockwiseHandle(w *responsewriter.ResponseWriter[*Conn], r *pool.Message) {
	cc.handleResponse(w, r, false)
	// Give a response the handler set the context of this connection, as
	// writeHandlerMessage does, before block-wise splits it: the blocks and
	// the stored transfer, which expires with the deadline of that context,
	// must not depend on a context the message brought from elsewhere. A
	// request continuation keeps the context of its exchange.
	if !codes.IsRequestClassCode(w.Message().Code()) {
		w.Message().SetContext(cc.Context())
	}
}

func (cc *Conn) handleResponse(w *responsewriter.ResponseWriter[*Conn], r *pool.Message, removeHandler bool) {
	if !codes.IsResponseClassCode(r.Code()) {
		cc.observationHandler.Handle(w, r)
		return
	}
	if _, bound := observationinstance.From(r.Context()); bound {
		// A notification that a block-wise continuation fetched answers
		// no request with its token: only its observation takes it.
		cc.observationHandler.Handle(w, r)
		return
	}
	if len(r.Token()) == 0 {
		// The rest of the response to a tokenless Do that returned is
		// not delivered to a later tokenless Do.
		if h, ok := cc.tokenlessHandler.LoadForResponse(r, removeHandler); ok {
			h(w, r)
			return
		}
	} else if h, ok := deregistration.LoadResponseHandler(cc.deregistrations, cc.tokenHandlerContainer, r, removeHandler); ok {
		// A late notification on the token of a deregistration is not its
		// response: it is handled as unmatched.
		h(w, r)
		return
	}
	if answersNoRequestInFlight(r.Context()) {
		// It answers no request in flight, and no observation (see
		// tcpOSCOREResponseWait): a later observation that reuses the
		// token must not take it either. The rest of a response to a Do
		// that returned, which block-wise transfer fetched, is not passed
		// on: the observation handler drops it.
		cc.handleUnmatchedResponse(w, r)
		return
	}
	if owner, ok := verifiedTCPOSCOREObservation(r); ok {
		// A later observation that took the token since the check above
		// does not take it either.
		cc.observationHandler.HandleNotificationOfOrNext(w, r, owner)
		return
	}
	cc.observationHandler.Handle(w, r)
}

// answersNoRequestInFlight reports whether ctx, the context of a received
// response, marks it as answering no request in flight (see
// tcpOSCOREResponseWait), excluding the rest of a response to a Do that
// returned, as handle does.
func answersNoRequestInFlight(ctx context.Context) bool {
	return observationinstance.ReturnedDo(ctx) && !observationinstance.ForNoObservation(ctx)
}

// handleUnmatchedResponse passes r, a response that answers no request in
// flight and no observation, to the handler of the connection, as the
// observation handler passes on a response it does not match.
func (cc *Conn) handleUnmatchedResponse(w *responsewriter.ResponseWriter[*Conn], r *pool.Message) {
	if cc.unmatchedResponseHandler != nil {
		cc.unmatchedResponseHandler(w, r)
	}
}

func (cc *Conn) handle(w *responsewriter.ResponseWriter[*Conn], r *pool.Message) {
	if codes.IsResponseClassCode(r.Code()) && answersNoRequestInFlight(r.Context()) {
		// A response that answers no request in flight goes to the handler
		// of the connection before block-wise transfer pairs it with the
		// request of a later Do that reuses the token (see
		// tcpOSCOREResponseWait). handleResponse checks again as it takes the
		// handler, and block-wise transfer as it looks up the request. It is
		// delivered as received, unassembled: a block of a Block2 response
		// fetches no other block, as no request in flight owns the rest.
		cc.handleUnmatchedResponse(w, r)
		return
	}
	if cc.blockWise != nil && cc.peerBlockWiseTranferEnabled.Load() {
		cc.blockWise.Handle(w, r, cc.blockwiseSZX, cc.Session().maxMessageSize, cc.RemoteAddr(), cc.blockwiseHandle)
		return
	}
	cc.handleResponse(w, r, true)
}

func (cc *Conn) sendPong(token message.Token) error {
	req := cc.AcquireMessage(cc.Context())
	defer cc.ReleaseMessage(req)
	req.SetCode(codes.Pong)
	req.SetToken(token)
	return cc.Session().WriteMessage(req)
}

func (cc *Conn) handleTCPSignalReceived(code codes.Code) {
	cc.handlerMutex.RLock()
	defer cc.handlerMutex.RUnlock()
	if cc.tcpSignalReceivedHandler != nil {
		cc.tcpSignalReceivedHandler(code)
	}
}

func (cc *Conn) handleSignals(r *pool.Message) bool {
	switch r.Code() {
	case codes.CSM:
		if cc.disablePeerTCPSignalMessageCSMs {
			return true
		}
		if size, err := r.GetOptionUint32(message.TCPMaxMessageSize); err == nil {
			cc.peerMaxMessageSize.Store(size)
		}
		if r.HasOption(message.TCPBlockWiseTransfer) {
			cc.peerBlockWiseTranferEnabled.Store(true)
		}

		// signal CSM message is received.
		cc.handleTCPSignalReceived(codes.CSM)
		return true
	case codes.Ping:
		// if r.HasOption(message.TCPCustody) {
		// TODO
		// }
		if err := cc.sendPong(r.Token()); err != nil && !coapNet.IsConnectionBrokenError(err) {
			cc.Session().errors(fmt.Errorf("cannot handle ping signal: %w", err))
		}

		cc.handleTCPSignalReceived(codes.Ping)
		return true
	case codes.Pong:
		// A Pong is a signal of the transport (RFC 8323 section 5.4) that
		// answers a Ping of this endpoint, so only a Ping that is still
		// waiting may consume it; an outstanding request keeps its response
		// handler. Like the other signals, and like the reply to a CoAP ping
		// on UDP, it bypasses the processor set by
		// WithProcessReceivedMessageFunc, which is for messages of the
		// application, so the processor cannot drop or delay a Pong it would
		// otherwise see. This does not prevent back-pressure: a processor
		// that blocks stalls the queue of received messages, and once the
		// queue is full the socket is not read, signals included.
		if h, ok := cc.pongHandlerContainer.LoadAndDelete(string(r.Token())); ok {
			cc.ProcessReceivedMessageWithHandler(r, h)
		}

		cc.handleTCPSignalReceived(codes.Pong)
		return true
	case codes.Release:
		// if r.HasOption(message.TCPAlternativeAddress) {
		// TODO
		// }

		cc.handleTCPSignalReceived(codes.Release)
		return true
	case codes.Abort:
		// if r.HasOption(message.TCPBadCSMOption) {
		// TODO
		// }

		cc.handleTCPSignalReceived(codes.Abort)
		return true
	}
	return false
}

func (cc *Conn) pushToReceivedMessageQueue(r *pool.Message) {
	if cc.handleSignals(r) {
		return
	}
	if !cc.receivedMessageReader.Push(cc.Context(), r) {
		cc.ReleaseMessage(r)
	}
}

// handOffBeforeWait hands the reader of received messages over before
// a request waits for a slot (see client.ReceivedMessageReader.HandOffBeforeWait).
// The reader is set after the request limiter is created, so it may be nil.
func (cc *Conn) handOffBeforeWait() (afterWait func()) {
	if cc.receivedMessageReader == nil {
		return func() {
			// There is no reader to hand over, so there is nothing to undo.
		}
	}
	return cc.receivedMessageReader.HandOffBeforeWait()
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
// A carrier that is still being written keeps its wait and record until the
// write ends (endTCPOSCORECarrierWrite), such as when the owner of its
// Observe registration ended before or while it was written: a request
// released earlier could be written before message_3 and be rejected.
func (cc *Conn) releaseEDHOCMessage3CarriersLocked(key string, exchanges ...oscore.Exchange) {
	for _, exchange := range exchanges {
		if _, writing := cc.oscoreWritingCarriers[exchange]; writing {
			cc.oscoreWritingCarriers[exchange] = true
			continue
		}
		exchange.Abandoned()
		cc.forgetEDHOCMessage3Carrier(message.Token(key), exchange)
	}
}

// startTCPOSCORECarrierWriteLocked is called with oscoreMu held when the
// exchange of a request is published before the request is written: if the
// request carries EDHOC message_3, its release is held back until the write
// ends (see releaseEDHOCMessage3CarriersLocked).
func (cc *Conn) startTCPOSCORECarrierWriteLocked(exchange oscore.Exchange) {
	if !exchange.CarriesEDHOCMessage3() {
		return
	}
	if cc.oscoreWritingCarriers == nil {
		cc.oscoreWritingCarriers = make(map[oscore.Exchange]bool)
	}
	cc.oscoreWritingCarriers[exchange] = false
}

// endTCPOSCORECarrierWrite records that the write of a request with token,
// whose exchange is exchange, ended. If the request carries EDHOC message_3
// and its exchange was released while it was written, the release that
// releaseEDHOCMessage3CarriersLocked held back is done once the request was
// written; a failed write releases the exchange itself, with Unsent or
// Abandoned, before it ends the write.
func (cc *Conn) endTCPOSCORECarrierWrite(token message.Token, exchange oscore.Exchange, written bool) {
	cc.oscoreMu.Lock()
	defer cc.oscoreMu.Unlock()
	released, writing := cc.oscoreWritingCarriers[exchange]
	if !writing {
		return
	}
	delete(cc.oscoreWritingCarriers, exchange)
	if released && written {
		exchange.Abandoned()
		cc.forgetEDHOCMessage3Carrier(token, exchange)
	}
}

// sessionDone returns the Done channel of the context of session, nil when
// there is none.
func sessionDone(session *Session) <-chan struct{} {
	if session == nil || session.ctx == nil {
		return nil
	}
	return session.Context().Done()
}

// protectTCPRequest protects original, the message of req. A request held
// back while another one carries the EDHOC message_3 of the context waits as
// long as req may: written before it, it could reach the server before the
// server has the context. Requests held back until a request that carries
// EDHOC message_3 is answered wait no longer than it can be: until its context
// ends, the connection closes, its Do returns (abandonEDHOCMessage3), its
// write fails or its exchange expires.
func (cc *Conn) protectTCPRequest(req *pool.Message, original message.Message) (message.Message, *oscore.Context, oscore.Exchange, error) {
	protected, securityContext, exchange, err := cc.oscoreProcessor.ProtectRequestWithContextWhenReady(req.Context(), original, oscore.EDHOCMessage3Wait{
		Done:       sessionDone(cc.session),
		BeforeWait: cc.handOffBeforeWait,
	})
	if err != nil {
		return message.Message{}, nil, oscore.Exchange{}, err
	}
	exchange.AbandonWhenDone(req.Context())
	cc.trackEDHOCMessage3Carrier(req.Token(), exchange)
	if cc.session != nil && cc.session.ctx != nil {
		exchange.AbandonWhenDone(cc.session.Context())
	}
	return protected, securityContext, exchange, nil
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
func (cc *Conn) separateResponseOwnsTokenLocked(resp *pool.Message, key string, pending tcpPendingOSCOREResponse, registration bool) (bool, func() bool, error) {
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
