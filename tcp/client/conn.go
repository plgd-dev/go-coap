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
	"github.com/plgd-dev/go-coap/v3/internal/requestnotsent"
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
}

type tcpOSCOREExchange struct {
	context        *oscore.Context
	exchange       oscore.Exchange
	observe        bool
	expires        time.Time
	cancelContext  *oscore.Context
	cancelExchange oscore.Exchange
	cancelExpires  time.Time
	// owner is the observation that the exchange registers, as the
	// observation handler knows it, or nil.
	owner any
}

// activeObservation reports whether e belongs to an observation that has
// received a protected notification and has not been canceled.
func (e tcpOSCOREExchange) activeObservation() bool {
	return e.observe && e.expires.IsZero()
}

type (
	tcpOSCORERequestContextKey      struct{}
	tcpOSCORERequestConsumerKey     struct{}
	tcpOSCOREDoConsumerKey          struct{}
	tcpOSCOREBlockwiseConsumerKey   struct{}
	tcpOSCOREResponseRequirementKey struct{}
)

const tcpOSCOREObserveCancelBackstop = 247 * time.Second

// pingWriteTimeout bounds the write of a Ping when WriteTimeout is disabled.
// The keepalive sends Pings from the periodic expiration check, which a peer
// that stops reading must not stall. A variable, so tests can shorten it.
var pingWriteTimeout = 5 * time.Second

type tcpOSCORERequestContext struct {
	context  *oscore.Context
	exchange oscore.Exchange
	options  message.Options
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
	cc.observationHandler = observation.NewHandler(&cc, cfg.Handler, limitParallelRequests.Do)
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
	// A deregistration is recorded before its response handler is registered
	// and until that handler is removed (see
	// deregistration.LoadResponseHandler).
	defer cc.deregistrations.Start(req)()
	respChan, removeHandler, err := client.RegisterResponseHandler(req.Token(), cc.tokenHandlerContainer, &cc.tokenlessHandler)
	if err != nil {
		return nil, err
	}
	requestContext := req.Context()
	if requestContext == nil {
		requestContext = context.Background()
	}
	consumer := &tcpOSCOREDoConsumer{conn: cc}
	requestContext = context.WithValue(requestContext, tcpOSCORERequestConsumerKey{}, true)
	req.SetContext(context.WithValue(requestContext, tcpOSCOREDoConsumerKey{}, consumer))
	defer func() {
		// The rest of the response that a block-wise continuation fetches
		// is not delivered by the token once the handler is removed (see
		// blockwise.EndResponseWait).
		blockwise.EndResponseWait(req.Context())
		err = removeHandler(err)
		cc.releaseTCPOSCOREDoConsumer(consumer)
		if !hasTCPOSCOREBlockwiseConsumer(req) {
			cc.releaseTCPOSCOREResponseRequirement(req)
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
	if cc.oscoreProcessor != nil && codes.IsRequestClassCode(req.Code()) {
		return cc.writeProtectedRequest(req)
	}
	if cc.oscoreProcessor != nil && codes.IsResponseClassCode(req.Code()) {
		if err := cc.protectObservationResponse(req); err != nil {
			return err
		}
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
	cc.oscoreMu.Lock()
	if cc.oscorePlaintextWrites[key] > 0 {
		cc.oscoreMu.Unlock()
		// The request took the pending EDHOC message_3 of its context, if
		// any: the next request must carry it.
		exchange.Unsent()
		cc.forgetEDHOCMessage3Carrier(req.Token(), exchange)
		return &client.RequestNotSentError{Err: oscore.ErrTokenInUse}
	}
	previous, hadPrevious := cc.oscoreExchanges[key]
	next := tcpOSCOREExchange{
		context:  securityContext,
		exchange: exchange,
		observe:  observe,
		expires:  expires,
		owner:    owner,
	}
	if isObserveRequest && observeValue == 1 {
		if previousExchange, ok := cc.oscoreExchanges[key]; ok && previousExchange.observe {
			next = previous
			next.cancelContext = securityContext
			next.cancelExchange = exchange
			next.cancelExpires = cc.oscoreObserveCancelExpiry()
		}
	}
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
		cc.failTCPOSCOREWrite(req.Token(), exchange, previous, hadPrevious, isObserveRequest && observeValue == 1, consumer, err)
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
	observeCancellation bool,
	consumer *tcpOSCOREDoConsumer,
	err error,
) {
	if cc.afterOSCORERequestWriteFailed != nil {
		cc.afterOSCORERequestWriteFailed()
	}
	cc.rollbackTCPOSCOREWrite(oscore.ExchangeTrackerKey(token), exchange, previous, hadPrevious, observeCancellation, consumer)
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
	observeCancellation bool,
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
		if observeCancellation && hadPrevious {
			cc.oscoreExchanges[key] = previous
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

func (cc *Conn) unprotectResponse(response *pool.Message) error {
	key := oscore.ExchangeTrackerKey(response.Token())
	exchange, ok := cc.oscoreExchangeForResponse(key)
	if !ok {
		if response.HasOption(message.OSCORE) {
			return oscore.ErrNoSecurityContext
		}
		if !cc.requiresTCPOSCOREResponse(key) {
			return nil
		}
		if !oscore.IsUnprotectedProcessingErrorCode(response.Code()) {
			return oscore.ErrOSCORERequired
		}
		cc.clearAllTCPOSCOREResponseRequirements(key)
		response.SetContext(oscore.ContextWithUnprotectedProcessingError(response.Context()))
		return nil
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
		if !exchange.expires.IsZero() && now.After(exchange.expires) &&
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
	plaintext, err := cc.oscoreProcessor.UnprotectResponse(outer, exchange.context, exchange.exchange)
	usedCancelExchange := false
	if err != nil && exchange.cancelContext != nil &&
		(exchange.cancelExpires.IsZero() || cc.now().Before(exchange.cancelExpires)) {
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
// notifications that follow must still be verified with it.
func (cc *Conn) removeTCPOSCOREExchangeForProcessingError(key string, exchange oscore.Exchange) {
	cc.oscoreMu.Lock()
	defer cc.oscoreMu.Unlock()
	if current, exists := cc.oscoreExchanges[key]; exists && current.exchange == exchange &&
		!current.activeObservation() {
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
	current, err := cc.oscoreExchanges.Match(
		key,
		exchange.exchange,
		func(current tcpOSCOREExchange) oscore.Exchange { return current.exchange },
	)
	if err != nil {
		return err
	}
	if current.observe && !usedCancelExchange && hasObserve {
		current.expires = time.Time{}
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
func (cc *Conn) writePlaintextRequest(req *pool.Message, key string) error {
	if err := cc.supersedeTCPOSCOREExchanges(key); err != nil {
		return &client.RequestNotSentError{Err: err}
	}
	defer func() {
		cc.oscoreMu.Lock()
		defer cc.oscoreMu.Unlock()
		cc.oscorePlaintextWrites[key]--
		if cc.oscorePlaintextWrites[key] == 0 {
			delete(cc.oscorePlaintextWrites, key)
		}
	}()
	return cc.session.WriteMessage(req)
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
	if current, ok := cc.oscoreExchanges[key]; ok {
		if current.expires.IsZero() || !now.After(current.expires) ||
			cc.hasUnexpiredTCPOSCOREResponseRequirementLocked(key, current.exchange, now) ||
			cc.hasUnexpiredTCPOSCOREResponseRequirementLocked(key, current.cancelExchange, now) {
			return oscore.ErrTokenInUse
		}
	}
	// A requirement of another exchange, or one left without its exchange,
	// such as one that a live Do consumer retains with no time limit until
	// it is released, still awaits a protected response.
	if cc.oscoreRequiredResponses.Has(key, now) {
		return oscore.ErrTokenInUse
	}
	// A Do consumer still awaits the response to a protected request with
	// the token, also when an unprotected error response has already
	// removed its exchange and requirement.
	if len(cc.oscoreDoConsumers[key]) > 0 {
		return oscore.ErrTokenInUse
	}
	if current, ok := cc.oscoreExchanges[key]; ok {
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
	if cc.oscoreProcessor == nil || resp.HasOption(message.OSCORE) {
		return nil
	}
	key := oscore.ExchangeTrackerKey(resp.Token())
	cc.oscoreMu.Lock()
	binding, ok := cc.oscoreObservations[key]
	cc.oscoreMu.Unlock()
	if !ok {
		return nil
	}
	response, err := poolMessageToOSCOREMessage(resp)
	if err != nil {
		return fmt.Errorf("read Observe notification for OSCORE: %w", err)
	}
	protected, err := binding.context.ProtectResponseWithPartialIV(response, binding.exchange)
	if err != nil {
		return fmt.Errorf("protect OSCORE Observe notification: %w", err)
	}
	resp.SetMessage(protected)
	if !resp.HasOption(message.Observe) {
		cc.oscoreMu.Lock()
		delete(cc.oscoreObservations, key)
		cc.oscoreMu.Unlock()
	}
	return nil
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
	cc.expireTCPOSCOREResponseRequirementsLocked(now)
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
			cc.oscoreExchanges[token] = exchange
		}
		if !exchange.expires.IsZero() && !now.Before(exchange.expires) &&
			!cc.hasUnexpiredTCPOSCOREResponseRequirementLocked(token, exchange.exchange, now) &&
			!cc.hasUnexpiredTCPOSCOREResponseRequirementLocked(token, exchange.cancelExchange, now) {
			exchange.exchange.Abandoned()
			exchange.cancelExchange.Abandoned()
			cc.edhocMessage3Carriers.Delete(token)
			delete(cc.oscoreExchanges, token)
		}
	}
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

// DoObserve subscribes for every change with request.
func (cc *Conn) doObserve(req *pool.Message, observeFunc func(req *pool.Message)) (client.Observation, error) {
	// The registration is answered, or failed, once this returns: see do.
	defer cc.abandonEDHOCMessage3(req.Token())
	requestContext := req.Context()
	if requestContext == nil {
		requestContext = context.Background()
	}
	req.SetContext(context.WithValue(requestContext, tcpOSCORERequestConsumerKey{}, true))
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

// releaseOSCOREObservationLocked releases the OSCORE state that the ended
// observation with key keeps, as CancelObservationInstance describes it.
func (cc *Conn) releaseOSCOREObservationLocked(key string, observation any) {
	if observation == nil {
		delete(cc.oscoreObservations, key)
		cc.oscoreRequiredResponses.RemoveMatching(key, func(exchange oscore.Exchange) bool {
			return exchange.IsObserve()
		})
		delete(cc.oscoreRegistrationOwners, key)
	} else {
		cc.removeOSCORERegistrationRequirementsLocked(key, observation)
	}
	exchange, ok := cc.oscoreExchanges[key]
	if !ok || !exchange.observe || observation != nil && !releasedWithOSCOREObservation(exchange.owner, observation) {
		return
	}
	if exchange.cancelContext == nil {
		delete(cc.oscoreExchanges, key)
		cc.releaseEDHOCMessage3CarriersLocked(key, exchange.exchange)
		cc.oscoreRequiredResponses.Remove(key, exchange.exchange)
		return
	}
	expires := cc.oscoreObserveCancelExpiry()
	exchange.expires = expires
	exchange.cancelExpires = expires
	cc.oscoreExchanges[key] = exchange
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
	reqIsRequest := codes.IsRequestClassCode(req.Code())
	requestObserve, requestObserveErr := req.Observe()
	requestToken := oscore.ExchangeTrackerKey(req.Token())
	reqContext := req.Context()
	origResp := cc.AcquireMessage(cc.Context())
	origResp.SetToken(req.Token())
	w := responsewriter.New(origResp, cc, req.Options()...)
	handler(w, req)
	defer cc.ReleaseMessage(w.Message())
	var (
		requestBinding    tcpOSCORERequestContext
		hasRequestBinding bool
	)
	if reqContext != nil {
		requestBinding, hasRequestBinding = reqContext.Value(tcpOSCORERequestContextKey{}).(tcpOSCORERequestContext)
	}
	cc.session.messagePool.ReleaseMessageIfNotHijacked(req, generation)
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
	cc.writeHandlerMessage(w.Message(), reqIsRequest, hasRequestBinding)
}

// shouldWriteHandlerMessage reports whether the message with code that a
// handler set is written. Handling a received response, only a request (the
// next block of a block-wise transfer) or a signal is. Handling a request, a
// message with a request code is not a response (RFC 7252 §5.2), so, as over
// UDP, it is reported and not sent. Nor is a message with code 0.00: over TCP
// there is no acknowledgement for it to be (RFC 8323 §2), and the peer ignores
// it (RFC 8323 §3.4), so a response the No-Response option suppressed sends
// nothing even if the handler modified the message afterwards.
func (cc *Conn) shouldWriteHandlerMessage(reqIsRequest bool, code codes.Code) bool {
	if !reqIsRequest {
		return codes.IsRequestClassCode(code) || isTCPSignalCode(code)
	}
	if code == codes.Empty {
		return false
	}
	if codes.IsRequestClassCode(code) {
		cc.Session().errors(fmt.Errorf("cannot reply to %v with %v: a response needs a response code", cc.RemoteAddr(), code))
		return false
	}
	return true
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
		codes.IsRequestClassCode(msg.Code()) {
		err = cc.writeMessage(msg)
	} else {
		err = cc.Session().WriteMessage(msg)
	}
	if err != nil {
		if continuesExchange && exchangeAbandonedBeforeWrite(exchangeContext, err) {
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
	switch {
	case observeErr == nil && observeValue == 1:
		if current, exists := cc.oscoreObservations[token]; exists &&
			oscore.MatchesObserveRegistration(current.options, binding.options) {
			delete(cc.oscoreObservations, token)
		}
	case observeErr == nil && observeValue == 0 &&
		response.Code() >= codes.Created && response.Code() < codes.BadRequest &&
		response.HasOption(message.Observe):
		cc.oscoreObservations[token] = binding
	case binding.exchange.IsObserve() && !response.HasOption(message.Observe):
		delete(cc.oscoreObservations, token)
	}
	return nil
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
	cc.observationHandler.Handle(w, r)
}

func (cc *Conn) handle(w *responsewriter.ResponseWriter[*Conn], r *pool.Message) {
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
