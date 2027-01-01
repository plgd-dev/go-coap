package client

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"math/rand/v2"
	"net"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"github.com/plgd-dev/go-coap/v3/internal/deregistration"
	"github.com/plgd-dev/go-coap/v3/internal/observationinstance"
	"github.com/plgd-dev/go-coap/v3/internal/protectedtokens"
	"github.com/plgd-dev/go-coap/v3/message"
	"github.com/plgd-dev/go-coap/v3/message/codes"
	"github.com/plgd-dev/go-coap/v3/message/pool"
	"github.com/plgd-dev/go-coap/v3/net/blockwise"
	"github.com/plgd-dev/go-coap/v3/net/blockwise/qblock"
	"github.com/plgd-dev/go-coap/v3/net/client"
	"github.com/plgd-dev/go-coap/v3/net/observation"
	"github.com/plgd-dev/go-coap/v3/net/oscore"
	"github.com/plgd-dev/go-coap/v3/udp/coder"
)

func (cc *Conn) qBlockEligible(req *pool.Message) bool {
	if len(req.Token()) == 0 || req.HasOption(message.ProxyURI) || req.HasOption(message.ProxyScheme) {
		return false
	}
	if remote, ok := cc.RemoteAddr().(*net.UDPAddr); ok && remote.IP.IsMulticast() {
		return false
	}
	if req.HasOption(message.Observe) && req.Code() != codes.GET && req.Code() != codes.FETCH {
		return false
	}
	return isQBlockMethod(req.Code()) && (req.Body() == nil || isQBlockBodyMethod(req.Code()))
}

func isQBlockMethod(code codes.Code) bool {
	return code == codes.GET || isQBlockBodyMethod(code)
}

func isQBlockBodyMethod(code codes.Code) bool {
	switch code {
	case codes.POST, codes.PUT, codes.FETCH, codes.PATCH, codes.IPATCH:
		return true
	default:
		return false
	}
}

func (cc *Conn) selectQBlock(req *pool.Message) (bool, error) {
	eligible := cc.qBlockEligible(req)
	if cc.qBlockwiseMode == blockwise.QBlockwiseOnly {
		if !eligible || !cc.qBlockAllowed() {
			return false, blockwise.ErrQBlockUnsupported
		}
		return true, nil
	}
	if cc.qBlockwiseMode != blockwise.QBlockwiseAuto || !cc.qBlockAllowed() || !eligible {
		return false, nil
	}
	supported, err := cc.qBlockCapability(req)
	if errors.Is(err, context.DeadlineExceeded) || errors.Is(err, blockwise.ErrQBlockUnsupported) {
		cc.errors(fmt.Errorf("Q-Block capability probe was inconclusive: %w", err))
		return false, nil
	}
	return supported, err
}

// qBlockMaxRequestBodySize limits a request body that Q-Block1 sends.
const qBlockMaxRequestBodySize = 16 << 20

// checkQBlockRequestBodySize rejects a request body that Q-Block1 would not
// send, without reading it.
func checkQBlockRequestBodySize(req *pool.Message) error {
	if req.Body() == nil {
		return nil
	}
	size, err := req.BodySize()
	if err != nil {
		return fmt.Errorf("cannot get size of payload: %w", err)
	}
	if size < 0 || size > qBlockMaxRequestBodySize {
		return blockwise.ErrQBlockTooLarge
	}
	return nil
}

func (cc *Conn) doQBlock(req *pool.Message) (*pool.Message, error) {
	req.UpsertType(message.Confirmable)
	if req.Body() != nil {
		szx, err := cc.qBlockRequestSZX(req)
		if err != nil {
			return nil, err
		}
		return cc.blockWise.DoQBlock1(req, szx, qBlockMaxRequestBodySize, cc.doInternal)
	}
	szx, err := cc.qBlockResponseSZX()
	if err != nil {
		return nil, err
	}
	return cc.blockWise.DoQBlock2(req, szx, cc.doInternal)
}

func qBlockOrigin(options message.Options) (string, message.Options) {
	var route []byte
	var originOptions message.Options
	for _, option := range options {
		if option.ID != message.URIHost && option.ID != message.URIPort {
			continue
		}
		route = binary.BigEndian.AppendUint16(route, uint16(option.ID))
		route = binary.BigEndian.AppendUint64(route, uint64(len(option.Value)))
		route = append(route, option.Value...)
		originOptions = append(originOptions, message.Option{ID: option.ID, Value: append([]byte(nil), option.Value...)})
	}
	return string(route), originOptions
}

func (cc *Conn) prepareQObservation(req *pool.Message) error {
	if req.Code() == codes.GET && req.Body() != nil || req.Code() != codes.GET && req.Code() != codes.FETCH {
		return blockwise.ErrQBlockUnsupported
	}
	if req.Code() == codes.FETCH && req.Body() == nil {
		return blockwise.ErrQBlockUnsupported
	}
	szx, err := cc.qBlockResponseSZX()
	if err != nil {
		return err
	}
	if cc.oscoreProcessor != nil {
		err = cc.oscoreProcessor.ValidateQBlock2ObserveWindow(cc.qBlockObserveWindowRequired(szx))
		if err != nil {
			return err
		}
	}
	value, err := blockwise.EncodeQBlockOption(szx, 0, true)
	if err != nil {
		return err
	}
	req.SetOptionUint32(message.QBlock2, value)
	if req.HasOption(message.RequestTag) {
		return nil
	}
	tag, err := message.GetToken()
	if err != nil {
		return err
	}
	return req.SetRequestTag(tag)
}

func (cc *Conn) qBlockObserveWindowRequired(szx blockwise.SZX) uint64 {
	parameters := cc.qParameters
	if parameters == (qblock.Config{}) {
		parameters = qblock.DefaultConfig()
	}
	blockSize := szx.Size()
	if blockSize <= 0 {
		return 0
	}
	blocks := (uint64(qblock.DefaultMaxBodySize) + uint64(blockSize) - 1) / uint64(blockSize)
	blocks = min(blocks, uint64(qblock.MaxTrackedBlocks))
	if parameters.NonMaxRetransmit < 0 {
		return ^uint64(0)
	}
	retries := uint64(parameters.NonMaxRetransmit) + 1
	if blocks != 0 && retries > ^uint64(0)/blocks {
		return ^uint64(0)
	}
	return blocks * retries
}

func (cc *Conn) validateQBlockObserveContext(req *pool.Message, securityContext *oscore.Context) error {
	if !req.HasOption(message.Observe) || !req.HasOption(message.QBlock2) {
		return nil
	}
	value, err := req.GetOptionUint32(message.QBlock2)
	if err != nil {
		return fmt.Errorf("read Q-Block2 Observe size: %w", err)
	}
	szx, _, _, err := blockwise.DecodeQBlockOption(value)
	if err != nil {
		return fmt.Errorf("decode Q-Block2 Observe size: %w", err)
	}
	return securityContext.ValidateQBlock2ObserveWindow(cc.qBlockObserveWindowRequired(szx))
}

type qBlockRoute struct {
	cc *Conn
	// bodyCharged is set, under cc.qRateMu, once the Q-Block1 body sent over
	// this route was charged at the probing rate.
	bodyCharged bool
	// tokens holds the token the route was opened with and its aliases, the
	// request tokens of the body; aliases lists the aliases oldest first.
	// Both are guarded by cc.qRoutesMu and mu.
	tokens      map[string]struct{}
	aliases     []string
	maxTokens   int
	mu          sync.Mutex
	closed      bool
	closeErr    error
	contextDone <-chan struct{}
	stopContext func() bool
	// messages holds the responses not yet received, oldest first, at most
	// messageLimit of them, and chargedBytes what they hold of
	// qBlockQueuedBytes (see chargeMessagesLocked). mu guards all three.
	// messageReady wakes a receiver.
	messages     []qBlockQueuedResponse
	messageLimit int64
	chargedBytes int64
	messageReady chan struct{}
	done         chan struct{}
	// observation is the observation instance whose notifications the
	// route receives (see observationinstance), or nil. It does not change
	// once the route is opened.
	observation any
	// observationToken is the observation's token when the route receives
	// the notifications of an observation (see prepareQBlockNotification),
	// and empty for the responses of a request exchange. It is set before the
	// route is published.
	observationToken string
	// deregisters is set, under mu, once a deregistration is sent over the
	// route: a response to the registration does not answer it.
	deregisters bool
}

// qBlockQueuedResponse is a response queued in a qBlockRoute, with the time it
// was received, which tells whether its Observe value is still comparable
// (RFC 7641 §3.4), and its size in memory, see qBlockQueuedSize.
type qBlockQueuedResponse struct {
	msg      *pool.Message
	received time.Time
	size     int64
}

const (
	// qRouteMessageBytes is what each of the messageLimit responses of a queue
	// may take on average: a payload of the largest block size and its options.
	qRouteMessageBytes = 2048
	// qRouteMessageOverhead and qRouteOptionOverhead are what a message and
	// an option take besides their content.
	qRouteMessageOverhead = 512
	qRouteOptionOverhead  = 32
	// qProcessMaxQueuedBytes limits the queues of all routes of the process.
	qProcessMaxQueuedBytes = 64 << 20
)

// qBlockQueuedSize returns how much memory msg, which has its body in memory,
// takes in a queue. An option without a value is one byte of a datagram, but a
// whole entry of the option table.
func qBlockQueuedSize(msg *pool.Message) int64 {
	size, _ := msg.BodySize()
	size += qRouteMessageOverhead
	for _, option := range msg.Options() {
		size += qRouteOptionOverhead + int64(len(option.Value))
	}
	return size
}

func hasQBlock(msg *pool.Message) bool {
	return msg.HasOption(message.QBlock1) || msg.HasOption(message.QBlock2)
}

type qCapabilityResult struct {
	route     string
	supported bool
	err       error
}

// Q-Block request tokens are bounded per route (one body), per connection and
// per process. A route keeps at most maxTokens tokens (see qRouteMaxTokens):
// its own and the newest request tokens of its body. Once a limit is reached,
// a new request token reuses the reservation of the route's oldest one, which
// stops being routed: a late response to it is of a payload or a set the body
// has already moved past. A body that already has a request token therefore
// never runs out of tokens however many requests it sends: a lossless Q-Block1
// body of 65,536 payloads alone needs 65,535 request tokens, and recovery
// sends more. Only a route that has no request token yet can be refused one,
// and only when the process has none left: a connection holds at most
// qMaxQBlockRoutes routes, so every route has its own share of the connection
// budget and cannot take the share of another route.
const (
	qMaxQBlockRoutes = 128
	// qMaxPayloads is the largest MaxPayloads of a Q-Block configuration.
	qMaxPayloads = 256
	// qRouteMinTokens is the route's own token and 255 request tokens: the
	// requests of about 25 sets of the default MaxPayloads of 10.
	qRouteMinTokens = 256
	// qConnectionMaxTokens is the most qMaxQBlockRoutes routes can hold with
	// the largest MaxPayloads, 128 × 514 = 65,792.
	qConnectionMaxTokens = qMaxQBlockRoutes * (2*qMaxPayloads + 2)
	// qProcessMaxTokens lets 8 connections at the default MaxPayloads use
	// their whole budget; at the largest MaxPayloads, 3 connections fit
	// completely and a fourth shares the rest.
	qProcessMaxTokens = qBlockMetadataLimit
)

// qRouteMaxTokens returns how many tokens a route keeps: its own and the
// request tokens of the current and the previous set of payloads and one more
// request, as a 2.31 (Continue) or 4.08 (Request Entity Incomplete) response
// must carry the token of a request of the latest set (RFC 9177 Section 4.3),
// and at least qRouteMinTokens.
func qRouteMaxTokens(maxPayloads int64) int {
	return max(qRouteMinTokens, int(2*min(maxPayloads, qMaxPayloads)+2))
}

const qBlockMetadataLimit int64 = 262144

var (
	qBlockRetainedTokens atomic.Int64
	// qBlockRetainedNotificationMIDs counts the records of non-confirmable
	// Q-Block2 notifications of the process; see qNotificationRecords.
	qBlockRetainedNotificationMIDs atomic.Int64
	// qBlockQueuedBytes is what the queues of all routes hold beyond the
	// first qRouteMessageBytes of each.
	qBlockQueuedBytes atomic.Int64
)

func reserveQBlockToken() bool {
	return reserveQBlockCounter(&qBlockRetainedTokens, qProcessMaxTokens)
}

func reserveQBlockMetadata(counter *atomic.Int64) bool {
	return reserveQBlockCounter(counter, qBlockMetadataLimit)
}

func reserveQBlockCounter(counter *atomic.Int64, limit int64) bool {
	return reserveQBlockAmount(counter, 1, limit)
}

func reserveQBlockAmount(counter *atomic.Int64, amount, limit int64) bool {
	for {
		current := counter.Load()
		if amount > limit-current {
			return false
		}
		if counter.CompareAndSwap(current, current+amount) {
			return true
		}
	}
}

func (r *qBlockRoute) NewToken() (message.Token, error) {
	token, err := r.cc.GetToken()
	if err != nil {
		return nil, err
	}
	if len(token) == 0 {
		return nil, errors.New("Q-Block token generator returned an empty token")
	}
	r.cc.qRoutesMu.Lock()
	defer r.cc.qRoutesMu.Unlock()
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.closed || r.cc.Context().Err() != nil {
		return nil, context.Canceled
	}
	select {
	case <-r.contextDone:
		return nil, context.Canceled
	default:
	}
	key := string(token)
	if r.cc.qRoutes[key] != nil {
		return nil, errors.New("Q-Block token generator returned an active token")
	}
	// A token past a limit reuses the reservation of the oldest alias.
	// The connection limit is a guard: its routes cannot hold more tokens.
	if len(r.tokens) >= r.maxTokens || len(r.cc.qRoutes) >= qConnectionMaxTokens || !reserveQBlockToken() {
		if len(r.aliases) == 0 {
			return nil, errors.New("Q-Block token capacity exhausted")
		}
		oldest := r.aliases[0]
		r.aliases = slices.Delete(r.aliases, 0, 1)
		delete(r.tokens, oldest)
		delete(r.cc.qRoutes, oldest)
	}
	r.cc.qRoutes[key] = r
	r.tokens[key] = struct{}{}
	r.aliases = append(r.aliases, key)
	return token, nil
}

func (r *qBlockRoute) Send(msg *pool.Message) error {
	r.cc.qRoutesMu.Lock()
	bound := r.cc.qRoutes[string(msg.Token())] == r
	r.cc.qRoutesMu.Unlock()
	if !bound {
		return errors.New("Q-Block request token is not bound to this body")
	}
	if deregistration.IsRequest(msg) {
		r.mu.Lock()
		r.deregisters = true
		r.mu.Unlock()
	}
	return r.cc.SendQBlock(msg)
}

func (r *qBlockRoute) Receive(ctx context.Context) (*pool.Message, error) {
	r.cc.receivedMessageReader.TryToReplaceLoop()
	setReceiveContext := func(msg *pool.Message) {
		responseContext := msg.Context()
		msg.SetContext(ctx)
		observation.CopyOSCOREResponseMarks(responseContext, msg)
	}
	for {
		if msg := r.nextMessage(); msg != nil {
			setReceiveContext(msg)
			return msg, nil
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-r.cc.Context().Done():
			return nil, r.cc.Context().Err()
		case <-r.done:
			r.mu.Lock()
			err := r.closeErr
			r.mu.Unlock()
			return nil, err
		case <-r.messageReady:
		}
	}
}

func (r *qBlockRoute) nextMessage() *pool.Message {
	r.mu.Lock()
	defer r.mu.Unlock()
	if len(r.messages) == 0 {
		return nil
	}
	msg := r.messages[0].msg
	r.messages = slices.Delete(r.messages, 0, 1)
	r.chargeMessagesLocked()
	if len(r.messages) > 0 {
		r.signalMessageLocked()
	}
	return msg
}

func (r *qBlockRoute) signalMessageLocked() {
	select {
	case r.messageReady <- struct{}{}:
	default:
	}
}

func (r *qBlockRoute) CompleteQBlock2Representation(token message.Token, highestPartialIV uint64) error {
	return r.cc.completeOSCOREQBlock2Representation(token, highestPartialIV)
}

func (r *qBlockRoute) Close() {
	r.closeWithError(context.Canceled)
}

func (r *qBlockRoute) closeWithError(err error) {
	r.cc.qRoutesMu.Lock()
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.closed {
		r.cc.qRoutesMu.Unlock()
		return
	}
	r.closed = true
	r.closeErr = err
	r.stopContext()
	close(r.done)
	for token := range r.tokens {
		delete(r.cc.qRoutes, token)
	}
	qBlockRetainedTokens.Add(-int64(len(r.tokens)))
	clear(r.tokens)
	r.aliases = nil
	r.cc.qActiveRoutes--
	r.cc.qRoutesMu.Unlock()
	for _, queued := range r.messages {
		r.cc.ReleaseMessage(queued.msg)
	}
	r.messages = nil
	r.chargeMessagesLocked()
}

// observationEnded reports whether the route receives the notifications of
// an observation that has ended.
func (r *qBlockRoute) observationEnded() bool {
	return r.observation != nil && observationinstance.Ended(r.observation)
}

// hasQBlockRoutes reports whether a Q-Block exchange of this endpoint waits for
// its response, which has no token handler. Requests of the peer open no route.
func (cc *Conn) hasQBlockRoutes() bool {
	cc.qRoutesMu.Lock()
	defer cc.qRoutesMu.Unlock()
	return cc.qActiveRoutes > 0
}

func (cc *Conn) failQBlockRoute(token message.Token, err error) {
	cc.qRoutesMu.Lock()
	route := cc.qRoutes[string(token)]
	cc.qRoutesMu.Unlock()
	if route != nil {
		route.closeWithError(err)
	}
}

var _ qblock.AliasRetirer = (*qBlockRoute)(nil)

// RetireAliases stops routing every token of the route but token, and
// releases their reservations.
func (r *qBlockRoute) RetireAliases(token message.Token) {
	r.cc.qRoutesMu.Lock()
	defer r.cc.qRoutesMu.Unlock()
	r.mu.Lock()
	defer r.mu.Unlock()
	for key := range r.tokens {
		if key != string(token) {
			delete(r.tokens, key)
			delete(r.cc.qRoutes, key)
			qBlockRetainedTokens.Add(-1)
		}
	}
	r.aliases = slices.DeleteFunc(r.aliases, func(key string) bool { return key != string(token) })
}

// OpenQBlockExchange reserves a full token for the lifetime of a Q body.
func (cc *Conn) OpenQBlockExchange(ctx context.Context, token message.Token) (blockwise.QBlockExchange, error) {
	route, err := cc.openQBlockExchange(ctx, token, nil, false)
	if err != nil {
		// Not a nil *qBlockRoute in a non-nil interface.
		return nil, err
	}
	return route, nil
}

// openQBlockExchange is OpenQBlockExchange for a route that receives the
// notifications of the observation instance, if not nil. With notifications
// the route receives the notifications of the observation with the token.
func (cc *Conn) openQBlockExchange(ctx context.Context, token message.Token, instance any, notifications bool) (*qBlockRoute, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if len(token) == 0 {
		return nil, errors.New("Q-Block requires a nonempty transfer token")
	}
	key := string(token)
	cc.qRoutesMu.Lock()
	defer cc.qRoutesMu.Unlock()
	if err := cc.Context().Err(); err != nil {
		return nil, err
	}
	if cc.qRoutes == nil {
		cc.qRoutes = make(map[string]*qBlockRoute)
	}
	if cc.qRoutes[key] != nil || cc.qActiveRoutes >= qMaxQBlockRoutes {
		return nil, errors.New("Q-Block transfer token is active or route capacity exhausted")
	}
	// A guard: qMaxQBlockRoutes routes cannot hold more tokens.
	if len(cc.qRoutes) >= qConnectionMaxTokens {
		return nil, errors.New("Q-Block token capacity exhausted")
	}
	if !reserveQBlockToken() {
		return nil, errors.New("Q-Block token capacity exhausted")
	}
	route := &qBlockRoute{
		cc: cc, contextDone: ctx.Done(), tokens: map[string]struct{}{key: {}},
		maxTokens:    qRouteMaxTokens(cc.qParameters.MaxPayloads),
		messageLimit: max(32, 2*cc.qParameters.MaxPayloads), messageReady: make(chan struct{}, 1), done: make(chan struct{}),
		observation: instance,
	}
	if notifications {
		route.observationToken = key
	}
	route.stopContext = context.AfterFunc(ctx, func() { route.closeWithError(ctx.Err()) })
	cc.qRoutes[key] = route
	cc.qActiveRoutes++
	return route, nil
}

func (cc *Conn) routeQBlockResponse(msg *pool.Message) bool {
	if msg.Code() < codes.Created {
		return false
	}
	cc.qRoutesMu.Lock()
	route := cc.qRoutes[string(msg.Token())]
	cc.qRoutesMu.Unlock()
	if route == nil {
		return false
	}
	if route.observationEnded() {
		// The observation has ended, and CancelObservationInstance is
		// about to close its route. The response may answer a later
		// request or registration with the token, so the route does not
		// take it: it is closed now, and the response is dispatched by its
		// token.
		route.Close()
		return false
	}
	// A response on the observation's token with a valid RFC 7959 Block2 and
	// without Q-Block2 belongs to the legacy blockwise reassembly, not to the
	// Q-Block2 body of the observation's route: a notification, or a
	// response without Observe that ends the observation (RFC 7641 §3.2). The
	// route still receives such a response on the tokens of its block
	// requests, which only the route matches, and a request exchange on the
	// token, such as the Q-Block1 body of a FETCH registration, receives it
	// too: the receiver rejects a partial body. So does the observation's
	// route for an invalid Block2 (see receiveQNotification), which the
	// legacy reassembly could take as a whole body.
	// The bypass does not tell the route that a newer notification arrived:
	// the route keeps recovering an older Q-Block2 body until it completes or
	// gives up. The observation handler then orders that body by RFC 7641
	// §3.4: it drops it as older unless 128 seconds passed since it accepted
	// the newer notification.
	// An unauthenticated response to an OSCORE request stays on the route,
	// which ignores or rejects it: anyone on the path could have sent it (RFC
	// 8613 Appendix D.5.3), so it must not start a legacy reassembly either.
	if route.observationToken != "" && string(msg.Token()) == route.observationToken && validLegacyBlock2(msg) &&
		!cc.unauthenticatedOSCOREResponse(msg) {
		// The peer answered all the same.
		cc.qBlockPeerProgress()
		return false
	}
	// The route takes a response without block-wise reassembly, after which
	// Outer Block-wise verifies it otherwise, so it is verified here. It is
	// dropped when that fails: the request still waits for its response.
	if msg.HasOption(message.OSCORE) && !cc.unprotectIncomingOSCOREResponse(msg) {
		return true
	}
	cc.qBlockPeerProgress()
	// The error and debug callbacks may receive from the route or close it:
	// they are called without route.mu.
	cc.reportQBlockRouteError(route.enqueueCopy(msg))
	return true
}

// errQBlockRouteUnprotectedErrorGivenUp tells that a full route gave up an
// unprotected OSCORE error. It is only logged for debugging: reporting it
// would let anyone on the path fill the error log.
var errQBlockRouteUnprotectedErrorGivenUp = errors.New("Q-Block route full: unprotected OSCORE error given up")

// reportQBlockRouteError reports an error of enqueueing a response on a
// route. The caller must not hold the route's mutex.
func (cc *Conn) reportQBlockRouteError(err error) {
	switch {
	case err == nil:
	case errors.Is(err, errQBlockRouteUnprotectedErrorGivenUp):
		cc.debugf("udp: %v", err)
	default:
		cc.errors(err)
	}
}

// enqueueCopy queues a copy of msg unless the route is closed. It returns the
// error to report, if any, for the caller to report without holding r.mu.
func (r *qBlockRoute) enqueueCopy(msg *pool.Message) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.closed {
		return nil
	}
	copyMsg := r.cc.AcquireMessage(r.cc.Context())
	if err := msg.Clone(copyMsg); err != nil {
		r.cc.ReleaseMessage(copyMsg)
		return fmt.Errorf("clone Q-Block response: %w", err)
	}
	observation.CopyOSCOREResponseMarks(msg.Context(), copyMsg)
	if isOSCOREResponseAlreadyProcessed(msg) {
		// Tells an OSCORE notification without a Partial IV from a plain one
		// (see qBlockNotificationFresher).
		copyMsg.SetContext(context.WithValue(copyMsg.Context(), oscoreResponseAlreadyProcessedContextKey{}, verifiedBy(msg.Context())))
	}
	// A piggybacked response to a deregistration is told by them (see
	// deregistration.IsLateNotification).
	copyMsg.SetMatchedByMessageID(msg.MatchedByMessageID())
	copyMsg.SetAnswersRegistration(msg.AnswersRegistration())
	return r.enqueueLocked(copyMsg)
}

// enqueueLocked queues a response of the transfer. While the queue is full (see
// chargeMessagesLocked) it gives up the response the transfer needs least: first an unprotected OSCORE
// error, which anyone on the path could have sent (RFC 8613 Appendix D.5.3)
// and which is only logged for debugging, then a notification that a
// fresher queued notification of another body supersedes (RFC 7641 §3.4), or
// an older copy of a payload of which a newer copy is queued too, then a
// Q-Block2 payload or a 2.31 (Continue), whose loss the transfer recovers from
// like a lost datagram (RFC 9177 §4.4 and §7.2), then a payload of the
// freshest notification's body. Only a success (2.xx) response other than a
// 2.31 (Continue) is a notification (RFC 7641 §4.2), and an OSCORE
// notification is fresher than a plain one. A response that is no
// notification, such as a missing-blocks report (RFC 9177 §5), an error, the
// final response or any response piggybacked on an ACK, such as the one to a
// deregistration, is given up only for lack of anything else; a separate
// payload of such a response counts as a Q-Block2 payload. On the route of a
// deregistration, a response that answers the registration or its refresh goes
// with the superseded notifications. The responses kept stay in the order they
// came.
// It returns an error when it gave up a response, for the caller to report
// with reportQBlockRouteError once it has released r.mu;
// errQBlockRouteUnprotectedErrorGivenUp if only unprotected OSCORE errors were.
func (r *qBlockRoute) enqueueLocked(msg *pool.Message) error {
	return r.enqueueReceivedLocked(msg, time.Now())
}

func (r *qBlockRoute) enqueueReceivedLocked(msg *pool.Message, received time.Time) error {
	r.messages = append(r.messages, qBlockQueuedResponse{msg: msg, received: received, size: qBlockQueuedSize(msg)})
	var err error
	for !r.chargeMessagesLocked() {
		victim := qBlockRouteUnprotectedError(r.messages)
		unprotected := victim >= 0
		if !unprotected {
			victim = qBlockRouteVictim(r.messages, r.deregisters)
		}
		given := r.messages[victim].msg
		r.messages = slices.Delete(r.messages, victim, victim+1)
		r.cc.ReleaseMessage(given)
		switch {
		case !unprotected:
			err = errors.New("Q-Block response route capacity exhausted")
		case err == nil:
			err = errQBlockRouteUnprotectedErrorGivenUp
		}
	}
	if len(r.messages) > 0 {
		r.signalMessageLocked()
	}
	return err
}

// chargeMessagesLocked reserves what the queue holds and reports whether it
// fits: how long a response waits there is up to the peer, as the receiver may
// wait for an ACK. A queue has at most messageLimit responses, which take at
// most messageLimit * qRouteMessageBytes unless there is only one. The first
// qRouteMessageBytes are free, so that a transfer still gets an ordinary
// response when other queues hold all of qProcessMaxQueuedBytes. It never fails
// once a response left a queue that fitted.
func (r *qBlockRoute) chargeMessagesLocked() bool {
	var size int64
	for _, queued := range r.messages {
		size += queued.size
	}
	count := int64(len(r.messages))
	if count > r.messageLimit || count > 1 && size > r.messageLimit*qRouteMessageBytes {
		return false
	}
	growth := max(size-qRouteMessageBytes, 0) - r.chargedBytes
	if growth > 0 && !reserveQBlockAmount(&qBlockQueuedBytes, growth, qProcessMaxQueuedBytes) {
		return false
	}
	if growth < 0 {
		qBlockQueuedBytes.Add(growth)
	}
	r.chargedBytes += growth
	return true
}

// qBlockRouteUnprotectedError returns the index of the newest unprotected
// OSCORE error, or -1. Anyone on the path could have sent it (RFC 8613
// Appendix D.5.3), so it is given up before any other response: its Observe,
// which may make it the freshest notification, does not count, and a flood
// of them does not push out payloads or notifications.
func qBlockRouteUnprotectedError(queued []qBlockQueuedResponse) int {
	for i := len(queued) - 1; i >= 0; i-- {
		if oscore.IsUnprotectedError(queued[i].msg.Context()) {
			return i
		}
	}
	return -1
}

// isQBlockRouteNotification tells a notification, also one piggybacked on the
// ACK of a registration or of its refresh, from a response to the
// deregistration, which may carry Observe too (see
// deregistration.IsLateNotification), and from any other response: only a
// success (2.xx) response is a notification (RFC 7641 §4.2), and a 2.31
// (Continue) is a step of a Q-Block1 transfer (RFC 9177 §3.3).
func isQBlockRouteNotification(msg *pool.Message) bool {
	code := msg.Code()
	return msg.HasOption(message.Observe) &&
		(!msg.MatchedByMessageID() || msg.AnswersRegistration()) &&
		code>>5 == 2 && code != codes.Continue
}

// qBlockRouteVictim returns the index of the response to give up: the stalest
// superseded notification, or else the newest of the least needed responses.
// deregisters tells that the route is that of a deregistration.
func qBlockRouteVictim(queued []qBlockQueuedResponse, deregisters bool) int {
	freshest := -1
	for i, q := range queued {
		if isQBlockRouteNotification(q.msg) && (freshest < 0 || qBlockNotificationFresher(q, queued[freshest])) {
			freshest = i
		}
	}
	duplicates := qBlockRouteDuplicates(queued)
	keep := func(i int) int {
		if deregisters && queued[i].msg.AnswersRegistration() {
			// The receiver skips it (see deregistration.IsLateNotification).
			return 0
		}
		return qBlockRouteKeep(queued, freshest, duplicates[i], queued[i])
	}
	victim := len(queued) - 1
	victimKeep := keep(victim)
	for i := len(queued) - 2; i >= 0; i-- {
		switch k := keep(i); {
		case k < victimKeep:
			victim, victimKeep = i, k
		case k == 0 && victimKeep == 0 && !qBlockNotificationFresher(queued[i], queued[victim]):
			victim = i
		}
	}
	return victim
}

// qBlockRouteKeep tells how much the transfer needs the queued response q,
// from 0, a notification superseded by queued[freshest], the freshest queued
// notification, or by a newer copy of the same payload, to 3, a response given
// up only for lack of anything else.
func qBlockRouteKeep(queued []qBlockQueuedResponse, freshest int, duplicate bool, q qBlockQueuedResponse) int {
	msg := q.msg
	switch {
	case isQBlockRouteNotification(msg) && (duplicate || !qBlockSameNotificationBody(queued[freshest].msg, msg) &&
		qBlockNotificationFresher(queued[freshest], q)):
		return 0
	case isQBlockRouteNotification(msg):
		return 2
	case msg.MatchedByMessageID():
		// A response piggybacked on the ACK of a request of this exchange,
		// such as the first payload of the response to a deregistration. At
		// most NSTART of them are queued.
		return 3
	case msg.HasOption(message.QBlock2), msg.Code() == codes.Continue:
		return 1
	default:
		return 3
	}
}

// qBlockRouteDuplicates marks each queued notification payload of which a
// newer copy, the same payload of the same body, is queued too. As a plain
// body is identified by its Observe value too (see qBlockNotificationBody),
// payloads of one plain body that, against RFC 9177 §4.5, carry different
// Observe values are no copies of each other. A payload whose Q-Block2 option
// does not decode, which the receiver rejects, is no copy of any.
func qBlockRouteDuplicates(queued []qBlockQueuedResponse) []bool {
	type payloadKey struct {
		szx  blockwise.SZX
		num  int64
		body string
	}
	duplicates := make([]bool, len(queued))
	newest := make(map[payloadKey]int)
	for i, q := range queued {
		if !isQBlockRouteNotification(q.msg) {
			continue
		}
		body, ok := qBlockNotificationBody(q.msg)
		if !ok {
			continue
		}
		value, err := q.msg.GetOptionUint32(message.QBlock2)
		if err != nil {
			continue
		}
		szx, num, _, err := blockwise.DecodeQBlockOption(value)
		if err != nil {
			continue
		}
		key := payloadKey{szx: szx, num: num, body: body}
		j, ok := newest[key]
		switch {
		case !ok:
			newest[key] = i
		case qBlockNewerCopy(q, queued[j]):
			duplicates[j], newest[key] = true, i
		default:
			duplicates[i] = true
		}
	}
	return duplicates
}

// qBlockNewerCopy reports whether copy a of a payload is newer than copy b,
// queued before it: by the authenticated sequence, else as received. Copies of
// a payload are both OSCORE messages or both plain (see
// qBlockNotificationBody).
func qBlockNewerCopy(a, b qBlockQueuedResponse) bool {
	if newer, ordered := qBlockNewerAuthenticated(a, b); ordered {
		return newer
	}
	return !a.received.Before(b.received)
}

// qBlockSameNotificationBody reports whether notifications a and b are
// payloads of one Q-Block2 body (see qBlockNotificationBody).
func qBlockSameNotificationBody(a, b *pool.Message) bool {
	bodyA, okA := qBlockNotificationBody(a)
	bodyB, okB := qBlockNotificationBody(b)
	return okA && okB && bodyA == bodyB
}

// qBlockNotificationBody identifies the Q-Block2 body a notification payload
// belongs to by its code and by the Size2 and ETag the receiver identifies a
// representation by (see qblock.Q2RepresentationIdentity). It is stricter than
// the receiver, which takes a payload of another Observe value as one of the
// same representation and rejects one of another block size: as all payloads
// of a body carry the same Observe value (RFC 9177 §4.5), the Observe value
// identifies the body too, unless the payload is an OSCORE message. Each
// payload of an OSCORE body is a message of its own, with its own Partial IV
// and possibly Observe value (RFC 8613 §4.1.3.5), so neither tells its body.
// An OSCORE payload and a plain one are never of one body.
func qBlockNotificationBody(msg *pool.Message) (string, bool) {
	if !msg.HasOption(message.QBlock2) {
		return "", false
	}
	size, etag, err := qblock.Q2RepresentationIdentity(msg)
	if err != nil {
		return "", false
	}
	// The ETag comes last, after fields of a fixed length.
	body := binary.BigEndian.AppendUint32(binary.BigEndian.AppendUint16(nil, uint16(msg.Code())), size)
	if isOSCOREResponseAlreadyProcessed(msg) {
		body = append(body, 1)
	} else {
		observe, err := msg.Observe()
		if err != nil {
			return "", false
		}
		body = binary.BigEndian.AppendUint32(append(body, 0), observe)
	}
	return string(append(body, etag...)), true
}

// qBlockNewerAuthenticated orders a after b by their authenticated sequences
// when both are OSCORE messages (see observation.NewerAuthenticatedSequence).
// Only a message the OSCORE layer unprotected carries an authenticated
// sequence, so the check of both being OSCORE messages only keeps a plain
// message from ever being ordered by one.
func qBlockNewerAuthenticated(a, b qBlockQueuedResponse) (newer, ordered bool) {
	if !isOSCOREResponseAlreadyProcessed(a.msg) || !isOSCOREResponseAlreadyProcessed(b.msg) {
		return false, false
	}
	sa, aok := observation.AuthenticatedSequenceNumber(a.msg.Context())
	sb, bok := observation.AuthenticatedSequenceNumber(b.msg.Context())
	return observation.NewerAuthenticatedSequence(sa, aok, sb, bok)
}

// qBlockNotificationFresher reports whether notification a is fresher than b:
// an OSCORE notification is fresher than a plain one; of two OSCORE
// notifications, the authenticated sequence decides, and one without a
// Partial IV is the older (RFC 8613 §4.1.3.5.2), as the receiver orders them
// (see observation.NewerAuthenticatedSequence); otherwise as RFC 7641 §3.4
// orders them: a notification received more than 128 seconds after the other
// is fresher, else the Observe value decides in serial arithmetic. The
// receiver orders notifications by the time it receives them from the route,
// not by the time they were queued, so this order only approximates which one
// it accepts. Nor is it transitive: with the 128-second rule and serial
// arithmetic, a may be fresher than b and b fresher than c while c is fresher
// than a; the victim is then a notification the chosen freshest one
// supersedes, if not the stalest.
func qBlockNotificationFresher(a, b qBlockQueuedResponse) bool {
	if protectedA := isOSCOREResponseAlreadyProcessed(a.msg); protectedA != isOSCOREResponseAlreadyProcessed(b.msg) {
		return protectedA
	}
	if newer, ordered := qBlockNewerAuthenticated(a, b); ordered {
		return newer
	}
	switch {
	case a.received.Sub(b.received) > observation.ObservationSequenceTimeout:
		return true
	case b.received.Sub(a.received) > observation.ObservationSequenceTimeout:
		return false
	}
	va, errA := a.msg.Observe()
	vb, errB := b.msg.Observe()
	if errA != nil || errB != nil {
		return false
	}
	return observeNewer(va, vb)
}

// CancelObservation releases any partial notification and its recovery
// aliases. See CancelObservationInstance.
func (cc *Conn) CancelObservation(token message.Token) {
	cc.CancelObservationInstance(token, nil)
}

// CancelObservationInstance releases any partial notification of the
// observation with token that has ended, and its recovery aliases:
// observation is that observation, as the observation handler passes it, or
// nil when it is not known. The token is free once the observation ended, so
// only what the observation owns is released, not the transfers or the
// Q-Block route of a later observation or request that reuses the token, and
// neither their OSCORE exchanges (see expireOSCOREObservationExchangesLocked).
func (cc *Conn) CancelObservationInstance(token message.Token, observation any) {
	if cc.blockWise != nil {
		// A later observation may reuse the token: no continuation of a
		// notification of this one may deliver to it.
		cc.blockWise.CancelNotificationContinuations(token, observation)
	}
	cc.qRoutesMu.Lock()
	route := cc.qRoutes[string(token)]
	cc.qRoutesMu.Unlock()
	if route != nil && (observation == nil || route.observation == observation) {
		route.Close()
	}
	cc.oscoreMu.Lock()
	defer cc.oscoreMu.Unlock()
	key := string(token)
	if observation == nil {
		cc.cancelPeerObservationLocked(key)
		if exchange, ok := cc.oscoreExchanges[key]; ok && exchange.observe {
			exchange.expires = time.Now().Add(ExchangeLifetime)
			cc.oscoreExchanges[key] = exchange
		}
		return
	}
	cc.expireOSCOREObservationExchangesLocked(key, observation)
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
		cc.setObservationEndedLocked(key, observation, observation.arrival)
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
	if record.last != nil {
		cc.forgetRegistrationLocked(key, *record.last)
	}
}

// expireOSCOREObservationExchangesLocked lets the OSCORE exchanges of the
// registration of observation with key expire, the current one and those
// that a request still pending would restore if it is not sent, and so the
// exchanges of a registration with the token that has no owner (see
// releasedWith). The exchange of a later observation or request with the
// token is kept, and so is any
// OSCORE binding of an observation that the peer registered: those belong to
// the peer, not to this observation.
func (cc *Conn) expireOSCOREObservationExchangesLocked(key string, observation any) {
	current, ok := cc.oscoreExchanges[key]
	if !ok {
		return
	}
	expires := time.Now().Add(ExchangeLifetime)
	if current.releasedWith(observation) {
		current.expires = expires
		cc.oscoreExchanges[key] = current
	}
	for record := current.record; record != nil; record = record.previous {
		if record.exchange.releasedWith(observation) {
			record.exchange.expires = expires
		}
	}
}

// takeVerifiedQBlockResponse gives msg, a response that OSCORE verified only
// after block-wise handled it, to the Q-Block transfer that it belongs to. Its
// Q-Block2 option could not be read before. Without this, a block with an outer
// Block option, which anyone on the path can add, would be taken for the whole
// representation.
func (cc *Conn) takeVerifiedQBlockResponse(msg *pool.Message) bool {
	return msg.HasOption(message.QBlock2) && (cc.routeQBlockResponse(msg) || cc.startQBlockNotification(msg))
}

func (cc *Conn) startQBlockNotification(msg *pool.Message) bool {
	if !cc.qBlockAllowed() || msg.Code() < codes.Created || !msg.HasOption(message.QBlock2) ||
		oscore.IsUnprotectedError(msg.Context()) || cc.awaitsOSCOREVerification(msg) {
		// An unprotected OSCORE error starts no transfer: the observation
		// ignores it. Nor does a response that is not verified yet, as only an
		// inner Q-Block2 option counts (see takeVerifiedQBlockResponse).
		return false
	}
	req, szx, consume := cc.qBlockNotificationRequest(msg)
	if !consume {
		return false
	}
	if req == nil {
		return true
	}
	exchange, initial := cc.prepareQBlockNotification(req, msg)
	if exchange == nil {
		return true
	}
	cc.receivedMessageReader.TryToReplaceLoop()
	go cc.runQBlockObservation(req, szx, exchange, initial)
	return true
}

func (cc *Conn) qBlockNotificationRequest(msg *pool.Message) (*pool.Message, blockwise.SZX, bool) {
	req, ok := cc.observationHandler.GetObservationRequest(msg.Token())
	if !ok {
		return nil, 0, false
	}
	if !req.HasOption(message.QBlock2) {
		cc.ReleaseMessage(req)
		return nil, 0, false
	}
	value, err := req.GetOptionUint32(message.QBlock2)
	if err != nil {
		cc.ReleaseMessage(req)
		return nil, 0, true
	}
	szx, _, _, err := blockwise.DecodeQBlockOption(value)
	if err != nil {
		cc.ReleaseMessage(req)
		return nil, 0, true
	}
	return req, szx, true
}

func (cc *Conn) prepareQBlockNotification(req, msg *pool.Message) (blockwise.QBlockExchange, *pool.Message) {
	req.SetType(message.Confirmable)
	if msg.Type() == message.NonConfirmable {
		req.SetType(message.NonConfirmable)
	}
	// An observation that has ended does not take the token of the Q-Block
	// exchange, which a later observation with the same token may need.
	if cc.qBlockObservationEnded(req) {
		cc.ReleaseMessage(req)
		return nil, nil
	}
	instance, _ := observationinstance.From(req.Context())
	exchange, err := cc.openQBlockExchange(cc.Context(), req.Token(), instance, true)
	if err != nil {
		cc.ReleaseMessage(req)
		cc.errors(err)
		return nil, nil
	}
	// The observation may end while the exchange is opened.
	if cc.qBlockObservationEnded(req) {
		exchange.Close()
		cc.ReleaseMessage(req)
		return nil, nil
	}
	initial := cc.AcquireMessage(cc.Context())
	if err := msg.Clone(initial); err != nil {
		exchange.Close()
		cc.ReleaseMessage(initial)
		cc.ReleaseMessage(req)
		cc.errors(err)
		return nil, nil
	}
	observation.CopyOSCOREResponseMarks(msg.Context(), initial)
	return exchange, initial
}

func (cc *Conn) runQBlockObservation(req *pool.Message, szx blockwise.SZX, exchange blockwise.QBlockExchange, initial *pool.Message) {
	defer cc.ReleaseMessage(req)
	defer exchange.Close()
	var sequence qBlockNotificationSequence
	for {
		setQObservationRequestType(req, initial.Type())
		var keepRunning bool
		initial, sequence, keepRunning = cc.advanceQBlockObservation(req, szx, exchange, initial, sequence)
		if !keepRunning {
			return
		}
	}
}

type qBlockNotificationSequence struct {
	observe          uint32
	authenticated    uint64
	hasAuthenticated bool
	lastEvent        time.Time
}

func (s qBlockNotificationSequence) validNotification(response *pool.Message, now time.Time) bool {
	next, err := response.Observe()
	if err != nil {
		return false
	}
	nextAuthenticated, hasNextAuthenticated := observation.AuthenticatedSequenceNumber(response.Context())
	// Once the observation has an authenticated sequence, a notification
	// without one, such as an unprotected one, is older, whatever its Observe
	// value (see observation.NewerAuthenticatedSequence).
	if newer, ordered := observation.NewerAuthenticatedSequence(nextAuthenticated, hasNextAuthenticated,
		s.authenticated, s.hasAuthenticated); ordered {
		return newer
	}
	return observation.ValidSequenceNumber(s.observe, next, s.lastEvent, now)
}

func setQObservationRequestType(req *pool.Message, notificationType message.Type) {
	requestType := message.Confirmable
	if notificationType == message.NonConfirmable {
		requestType = message.NonConfirmable
	}
	req.SetType(requestType)
}

func (cc *Conn) advanceQBlockObservation(req *pool.Message, szx blockwise.SZX, exchange blockwise.QBlockExchange, initial *pool.Message, sequence qBlockNotificationSequence) (*pool.Message, qBlockNotificationSequence, bool) {
	response, err := cc.receiveQNotification(req, szx, exchange, initial)
	if retirer, ok := exchange.(qblock.AliasRetirer); ok {
		retirer.RetireAliases(req.Token())
	}
	if errors.Is(err, context.Canceled) || cc.Context().Err() != nil {
		return nil, sequence, false
	}
	if err != nil {
		cc.errors(fmt.Errorf("receive Q Observe notification: %w", err))
		if cc.stopQBlockObservationOnError(req.Token(), err) {
			return nil, sequence, false
		}
	} else {
		// An unprotected OSCORE error does not order notifications: the
		// observation handler matches it and ignores it.
		if nextSequence, observeErr := response.Observe(); observeErr == nil && !oscore.IsUnprotectedError(response.Context()) {
			sequence.observe = nextSequence
			sequence.lastEvent = time.Now()
			sequence.authenticated, sequence.hasAuthenticated = observation.AuthenticatedSequenceNumber(response.Context())
		}
		bindQBlockNotification(req, response)
		generation := response.Generation()
		// Notifications are delivered outside the reader loop, so track them
		// like handlers; once processing has stopped the observation ends.
		// After the stop a notification still runs while another handler runs
		// (see client.ReceivedMessageReader.RunHandler), so only a long-running
		// handler, not the stream of notifications, can hold up shutdown.
		// A notification bound to an ended observation is taken and dropped,
		// so the result of HandleNotification does not tell that the loop's
		// observation ended: check it, or the loop would take the
		// notifications of a later observation that reuses the token.
		var active bool
		cc.runReceivedMessageHandler(func() {
			active = cc.observationHandler.HandleNotification(response) && !cc.qBlockObservationEnded(req)
		})
		cc.messagePool.ReleaseMessageIfNotHijacked(response, generation)
		if !active {
			return nil, sequence, false
		}
	}
	next, err := cc.nextQBlockNotification(req.Token(), exchange, sequence)
	if err != nil {
		return nil, sequence, false
	}
	return next, sequence, true
}

// qBlockObservationEnded reports whether the observation that req, as
// GetObservationRequest returns it, belongs to has ended: the observation
// instance req is bound to, not whichever observation now has its token.
func (cc *Conn) qBlockObservationEnded(req *pool.Message) bool {
	if instance, bound := observationinstance.From(req.Context()); bound {
		return observationinstance.Ended(instance)
	}
	_, active := cc.observationHandler.GetObservationByToken(req.Token())
	return !active
}

// bindQBlockNotification binds response, a notification of the observation
// that req, as GetObservationRequest returns it, belongs to, to the
// observation instance req is bound to (see observationinstance). The
// observation handler then delivers it to that observation only, and only
// while it is active, not to a later one that reuses the token after this one
// ended.
func bindQBlockNotification(req, response *pool.Message) {
	if instance, bound := observationinstance.From(req.Context()); bound {
		response.SetContext(observationinstance.With(response.Context(), instance))
	}
}

func (cc *Conn) stopQBlockObservationOnError(token message.Token, err error) bool {
	if !errors.Is(err, oscore.ErrReplayTrackingLimit) {
		return false
	}
	if cc.observationHandler != nil {
		cc.observationHandler.ForgetObservation(token)
	}
	return true
}

// unauthenticatedOSCOREResponse reports whether msg answers an OSCORE request
// without being authenticated: an unprotected error that OSCORE processing
// marked, or a response without the OSCORE option that was not processed,
// such as one with Block2 that OSCORE outer blockwise leaves to the
// reassembly (see processIncomingOSCOREMessage).
func (cc *Conn) unauthenticatedOSCOREResponse(msg *pool.Message) bool {
	if oscore.IsUnprotectedError(msg.Context()) {
		return true
	}
	return cc.oscoreProcessor != nil && !msg.HasOption(message.OSCORE) && !isOSCOREResponseAlreadyProcessed(msg) &&
		cc.requiresOSCOREResponse(msg.Token())
}

// validLegacyBlock2 reports whether msg carries exactly one RFC 7959 Block2
// option with a valid value (RFC 7959 §2.1, §2.2) and no Q-Block2 option.
func validLegacyBlock2(msg *pool.Message) bool {
	if msg.HasOption(message.QBlock2) {
		return false
	}
	var block2 []message.Option
	for _, option := range msg.Options() {
		if option.ID == message.Block2 {
			block2 = append(block2, option)
		}
	}
	if len(block2) != 1 || len(block2[0].Value) > 3 {
		return false
	}
	value, err := msg.GetOptionUint32(message.Block2)
	if err != nil {
		return false
	}
	szx, _, _, err := blockwise.DecodeQBlockOption(value)
	return err == nil && szx <= blockwise.SZX1024
}

func (cc *Conn) receiveQNotification(req *pool.Message, szx blockwise.SZX, exchange blockwise.QBlockExchange, initial *pool.Message) (*pool.Message, error) {
	if !initial.HasOption(message.QBlock2) {
		if initial.HasOption(message.Block2) {
			// A valid Block2 is reassembled by the legacy path (see
			// routeQBlockResponse): this one is invalid, and its body unknown.
			code := initial.Code()
			cc.ReleaseMessage(initial)
			return nil, fmt.Errorf("%w: %v with invalid RFC 7959 Block2", blockwise.ErrInvalidOptionBlock2, code)
		}
		return initial, nil
	}
	return cc.blockWise.ReceiveQBlock2(req, szx, exchange, initial)
}

func (cc *Conn) nextQBlockNotification(token message.Token, exchange blockwise.QBlockExchange, sequence qBlockNotificationSequence) (*pool.Message, error) {
	for {
		response, err := exchange.Receive(cc.Context())
		if err != nil {
			return nil, err
		}
		if string(response.Token()) != string(token) || oscore.IsUnprotectedError(response.Context()) {
			// Anyone on the path could have sent an unprotected OSCORE
			// error, which does not end or change the observation (RFC 8613
			// Appendix D.5.3).
			cc.ReleaseMessage(response)
			continue
		}
		if !response.HasOption(message.Observe) {
			return response, nil
		}
		now := time.Now()
		if sequence.validNotification(response, now) {
			return response, nil
		}
		// A legacy Block2 notification bypasses this worker (see
		// routeQBlockResponse), so the observation may have accepted a newer
		// notification than the worker's sequence knows.
		if accepted, ok := cc.acceptedQBlockNotificationSequence(token); ok && accepted.validNotification(response, now) {
			return response, nil
		}
		cc.ReleaseMessage(response)
	}
}

// acceptedQBlockNotificationSequence returns the sequence of the newest
// notification the observation of token accepted, if it accepted one.
func (cc *Conn) acceptedQBlockNotificationSequence(token message.Token) (qBlockNotificationSequence, bool) {
	obs, ok := cc.observationHandler.GetObservationByToken(token)
	if !ok {
		return qBlockNotificationSequence{}, false
	}
	accepted := obs.NotificationSequence()
	return qBlockNotificationSequence{
		observe: accepted.Observe, lastEvent: accepted.LastEvent,
		authenticated: accepted.AuthenticatedSequence, hasAuthenticated: accepted.HasAuthenticatedSequence,
	}, !accepted.LastEvent.IsZero()
}

// SendQBlockAsync retains a message copy and awaits its ACK outside the shared
// deadline worker. Pending writes, including NSTART waiters, are bounded.
func (cc *Conn) SendQBlockAsync(msg *pool.Message, done func(error)) error {
	cc.qJobsMu.Lock()
	if err := cc.Context().Err(); err != nil {
		cc.qJobsMu.Unlock()
		return err
	}
	if cc.qAsyncSends >= 128 {
		cc.qJobsMu.Unlock()
		return blockwise.ErrQBlockScheduleFull
	}
	cc.qAsyncSends++
	cc.qJobsMu.Unlock()
	release := func() {
		cc.qJobsMu.Lock()
		cc.qAsyncSends--
		cc.qJobsMu.Unlock()
	}
	ctx, cancel := context.WithCancel(msg.Context())
	stop := context.AfterFunc(cc.Context(), cancel)
	copyMsg := cc.AcquireMessage(ctx)
	if err := msg.Clone(copyMsg); err != nil {
		cc.ReleaseMessage(copyMsg)
		stop()
		cancel()
		release()
		return err
	}
	copyMsg.SetContext(ctx)
	go func() {
		err := cc.SendQBlock(copyMsg)
		cc.ReleaseMessage(copyMsg)
		stop()
		cancel()
		release()
		done(err)
	}()
	return nil
}

// SendQBlock uses normal CON retransmission and NSTART handling. NON stays NON.
// An error that comes before msg is written wraps client.RequestNotSentError. It
// tells of msg only: earlier messages of its body may have been sent.
// With OSCORE a response is replaced by its protected form.
func (cc *Conn) SendQBlock(msg *pool.Message) error {
	defer keepControlMessage(msg)()
	if err := cc.prepareQBlock(msg); err != nil {
		return &client.RequestNotSentError{Err: err}
	}
	return cc.writeMessage(msg)
}

// prepareQBlock checks that msg can be sent, and waits until its rate allows it.
func (cc *Conn) prepareQBlock(msg *pool.Message) error {
	if !cc.qBlockAllowed() {
		return blockwise.ErrQBlockDisabled
	}
	msg.UpsertType(message.Confirmable)
	msg.SetMessageID(cc.GetMessageID())
	if err := cc.validateQBlockDatagram(msg); err != nil {
		return err
	}
	if msg.Type() == message.NonConfirmable {
		return cc.qBlockProbeRate(msg)
	}
	return nil
}

func (cc *Conn) validateQBlockDatagram(msg *pool.Message) error {
	wire, err := msg.MarshalWithEncoder(coder.DefaultCoder)
	if err != nil {
		return err
	}
	size := uint64(len(wire))
	if cc.oscoreProcessor != nil && isQBlockMethod(msg.Code()) {
		size += uint64(cc.oscoreProcessor.MaxRequestOverhead(len(msg.Options()), msg.HasOption(message.Observe)))
	} else if cc.oscoreProcessor != nil {
		size += 32
	}
	if size > uint64(cc.qDatagramLimit) {
		return fmt.Errorf("%w: Q-Block datagram size %d exceeds %d", blockwise.ErrQBlockTooLarge, size, cc.qDatagramLimit)
	}
	return nil
}

// ValidateQBlockDatagram checks whether a Q-Block message fits the configured
// datagram budget, including conservative OSCORE expansion.
func (cc *Conn) ValidateQBlockDatagram(msg *pool.Message) error {
	return cc.validateQBlockDatagram(msg)
}

// QBlockDatagramBudget estimates a request's encoded size and the per-option
// OSCORE expansion used when appending repeated Q-Block options.
func (cc *Conn) QBlockDatagramBudget(msg *pool.Message) (uint64, uint64, uint64, error) {
	wire, err := msg.MarshalWithEncoder(coder.DefaultCoder)
	if err != nil {
		return 0, 0, 0, err
	}
	size := uint64(len(wire))
	var perOptionOverhead uint64
	if cc.oscoreProcessor != nil && isQBlockMethod(msg.Code()) {
		optionCount := len(msg.Options())
		observe := msg.HasOption(message.Observe)
		overhead := cc.oscoreProcessor.MaxRequestOverhead(optionCount, observe)
		size += uint64(overhead)
		if nextOverhead := cc.oscoreProcessor.MaxRequestOverhead(optionCount+1, observe); nextOverhead > overhead {
			perOptionOverhead = uint64(nextOverhead - overhead)
		}
	} else if cc.oscoreProcessor != nil {
		size += 32
	}
	return size, perOptionOverhead, uint64(cc.qDatagramLimit), nil
}

// QBlockMaxDatagramSize returns the encoded datagram limit used for Q-Block
// request and response sizing, including configured MTU, DTLS, and OSCORE reserves.
func (cc *Conn) QBlockMaxDatagramSize() uint32 {
	size := cc.qDatagramLimit
	if cc.oscoreProcessor != nil {
		size -= min(size, 32)
	}
	return size
}

// qBlockPeerProgress records that the peer sent a Q-Block message, which ends
// the wait for PROBING_RATE. It is counted, not timed: a response can be
// handled at the same reading of a coarse clock as the request it answers was
// charged, and then no time tells that it came later.
func (cc *Conn) qBlockPeerProgress() {
	cc.qRateMu.Lock()
	cc.qPeerProgress++
	if cc.qRateWake != nil {
		select {
		case cc.qRateWake <- struct{}{}:
		default:
		}
	}
	cc.qRateMu.Unlock()
}

func (cc *Conn) qBlockRequestSZX(req *pool.Message) (blockwise.SZX, error) {
	header := cc.AcquireMessage(req.Context())
	defer cc.ReleaseMessage(header)
	header.SetCode(req.Code())
	header.SetToken(req.Token())
	header.SetType(req.Type())
	header.SetMessageID(0)
	header.ResetOptionsTo(req.Options())
	header.SetOptionUint32(message.QBlock1, 0xfffff6)
	header.SetOptionUint32(message.QBlock2, 0xfffff6)
	header.SetOptionUint32(message.Size1, ^uint32(0))
	if !header.HasOption(message.RequestTag) {
		if err := header.SetRequestTag(make([]byte, 8)); err != nil {
			return 0, err
		}
	}
	wire, err := header.MarshalWithEncoder(coder.DefaultCoder)
	if err != nil {
		return 0, err
	}
	wireSize := int64(len(wire))
	if cc.oscoreProcessor != nil {
		wireSize += int64(cc.oscoreProcessor.MaxRequestOverhead(len(header.Options()), header.HasOption(message.Observe)))
	}
	for szx := min(cc.blockwiseSZX, blockwise.SZX1024); ; szx-- {
		if wireSize+1+szx.Size() <= int64(cc.qDatagramLimit) {
			return szx, nil
		}
		if szx == blockwise.SZX16 {
			return 0, blockwise.ErrQBlockTooLarge
		}
	}
}

func (cc *Conn) qBlockResponseSZX() (blockwise.SZX, error) {
	for szx := min(cc.blockwiseSZX, blockwise.SZX1024); ; szx-- {
		if szx.Size()+96 <= int64(cc.qDatagramLimit) {
			return szx, nil
		}
		if szx == blockwise.SZX16 {
			return 0, blockwise.ErrQBlockTooLarge
		}
	}
}

func (cc *Conn) qBlockProbingDelay(size int64) time.Duration {
	parameters := cc.qParameters
	if parameters == (qblock.Config{}) {
		parameters = qblock.DefaultConfig()
	}
	jitter := time.Duration(rand.Int64N(max(int64(1), int64(parameters.NonTimeout/2)))) // #nosec G404 -- protocol pacing jitter, not token generation.
	limit := parameters.NonProbingWait(parameters.NonTimeout + jitter)
	return min(time.Duration(size)*time.Second, limit)
}

// PROBING_RATE is one byte/second to a peer that has stopped responding.
// Charge a Q1 body once (not each payload); charge NON recovery controls
// individually. A received Continue or payload immediately makes the peer
// responsive again. The RFC's jittered NON_PROBING_WAIT caps either wait.
func (cc *Conn) qBlockProbeRate(msg *pool.Message) error {
	control, size, charge, err := qBlockRateIdentity(msg)
	if err != nil || !charge {
		return err
	}
	var route *qBlockRoute
	if !control {
		route = cc.qBlockBodyRoute(msg.Token())
	}
	for {
		deadline, wake := cc.qBlockRateDeadline(control, route, size)
		if deadline.IsZero() {
			return nil
		}
		timer := time.NewTimer(time.Until(deadline))
		select {
		case <-msg.Context().Done():
			timer.Stop()
			return msg.Context().Err()
		case <-cc.Context().Done():
			timer.Stop()
			return cc.Context().Err()
		case <-wake:
			timer.Stop()
		case <-timer.C:
		}
	}
}

// isQBlockRecoveryControl reports a 4.08 or a GET or FETCH for Q-Block2 blocks
// that carries no Q-Block1 body payload (RFC 9177 Section 10.3.3, Figure 15).
// A FETCH payload carries Q-Block1 and Q-Block2 and is charged as its body.
// A 4.08 with Q-Block2 is a payload of a response body, not a report of
// missing payloads (RFC 9177 Section 5).
func isQBlockRecoveryControl(msg *pool.Message) bool {
	if msg.Code() == codes.RequestEntityIncomplete {
		return !msg.HasOption(message.QBlock2)
	}
	if (msg.Code() != codes.GET && msg.Code() != codes.FETCH) || !msg.HasOption(message.QBlock2) {
		return false
	}
	if !msg.HasOption(message.QBlock1) {
		return true
	}
	size, err := msg.BodySize()
	return err != nil || size == 0
}

// qBlockBodyRoute returns the route of the Q-Block exchange that carries the
// body of a Q-Block1 payload. Every body is sent over its own exchange, whose
// route holds the tokens of all its payloads, so a retransmitted first payload
// is not charged again, even after another body was charged, but a later body
// is, even when it reuses the Request-Tag (RFC 9175 Section 3.4). A payload
// sent outside an exchange cannot be told apart from a new body: it has no
// route and is charged each time.
func (cc *Conn) qBlockBodyRoute(token message.Token) *qBlockRoute {
	cc.qRoutesMu.Lock()
	defer cc.qRoutesMu.Unlock()
	return cc.qRoutes[string(token)]
}

func qBlockRateIdentity(msg *pool.Message) (bool, int64, bool, error) {
	if isQBlockRecoveryControl(msg) {
		wire, err := msg.MarshalWithEncoder(coder.DefaultCoder)
		if err != nil {
			return true, 0, false, err
		}
		return true, int64(len(wire)), true, nil
	}
	if !msg.HasOption(message.QBlock1) || msg.Code() < codes.GET || msg.Code() >= 32 {
		return false, 0, false, nil
	}
	value, _ := msg.GetOptionUint32(message.QBlock1)
	_, num, _, err := blockwise.DecodeQBlockOption(value)
	if err != nil || num != 0 {
		return false, 0, false, err
	}
	// RFC 9177 Section 4.3: every Q-Block1 payload carries a Request-Tag.
	if _, err = msg.RequestTag(); err != nil {
		return false, 0, false, err
	}
	bodySize, _ := msg.GetOptionUint32(message.Size1)
	return false, int64(bodySize), true, nil
}

func (cc *Conn) qBlockRateDeadline(control bool, route *qBlockRoute, size int64) (time.Time, <-chan struct{}) {
	cc.qRateMu.Lock()
	defer cc.qRateMu.Unlock()
	if cc.qRateWake == nil {
		cc.qRateWake = make(chan struct{}, 1)
	}
	// charged is the progress of the peer when the last message was charged.
	charged, deadline := cc.qControlProgress, cc.qControlNotBefore
	if !control {
		if route != nil && route.bodyCharged {
			return time.Time{}, nil
		}
		charged, deadline = cc.qBodyProgress, cc.qBodyNotBefore
	}
	if now := time.Now(); cc.qPeerProgress != charged || !deadline.After(now) {
		if control {
			cc.qControlProgress, cc.qControlNotBefore = cc.qPeerProgress, now.Add(cc.qBlockProbingDelay(size))
		} else {
			cc.qBodyProgress, cc.qBodyNotBefore = cc.qPeerProgress, now.Add(cc.qBlockProbingDelay(size))
			if route != nil {
				route.bodyCharged = true
			}
		}
		return time.Time{}, nil
	}
	return deadline, cc.qRateWake
}

type qBlockJob struct {
	deadline time.Time
	run      func() error
}

func (cc *Conn) closeQBlocks() {
	cc.qRoutesMu.Lock()
	cc.qNotifications.clear()
	routes := make(map[*qBlockRoute]struct{}, cc.qActiveRoutes)
	for _, route := range cc.qRoutes {
		routes[route] = struct{}{}
	}
	cc.qRoutesMu.Unlock()
	for route := range routes {
		route.Close()
	}
	cc.qJobsMu.Lock()
	clear(cc.qJobs)
	cc.qJobsMu.Unlock()
	if cc.blockWise != nil {
		cc.blockWise.CloseQBlockTransfers()
	}
}

// forgetQNotificationsOnObserveRequest forgets the Q-Block notifications sent
// on the token of a registration or a deregistration. A deregistration
// repeats the registration (RFC 7641 section 3.6), so both are a GET or a
// FETCH (RFC 8132 section 2.4). A registration with the token of an existing
// one replaces it (RFC 7641 section 4.1). We choose to keep a late Reset to a
// notification of the earlier registration from ending the newer one, as the
// engine does for a confirmable notification that fails: a record bound to
// its registration cancels only that registration (see
// cancelQNotificationObservation), so forgetting the records here mainly
// covers the records that do not know their registration. Those that do are
// kept: a request of another OSCORE identity ends the observation only once it is
// registered. The records are forgotten before the request is handled,
// even if it then fails; a Reset to a non-confirmable notification may be
// treated as lost anyway (RFC 7641 section 4.5), and the Reset to a
// confirmable one still reaches its own exchange. Of a request sent in
// several Q-Block1 payloads, only the first one carries the token of the
// observation, so the later ones are skipped rather than searched for.
func (cc *Conn) forgetQNotificationsOnObserveRequest(msg *pool.Message) {
	if msg.Code() != codes.GET && msg.Code() != codes.FETCH {
		return
	}
	if observe, err := msg.Observe(); err != nil || observe > 1 {
		return
	}
	if value, err := msg.GetOptionUint32(message.QBlock1); err == nil {
		if _, num, _, errD := blockwise.DecodeQBlockOption(value); errD == nil && num != 0 {
			return
		}
	}
	cc.qRoutesMu.Lock()
	defer cc.qRoutesMu.Unlock()
	cc.qNotifications.removeObservation(msg.Token(), blockwise.QBlockObservation{})
}

// ScheduleQBlock adds or replaces a bounded per-body deadline. One worker and
// one timer serve the connection, irrespective of the number of blocks.
func (cc *Conn) ScheduleQBlock(key string, deadline time.Time, run func() error) error {
	_, err := cc.ScheduleQBlockKept(key, deadline, run)
	return err
}

// ScheduleQBlockKept is ScheduleQBlock that also reports whether an earlier
// job with the same key was kept, in which case run is never called. It is
// meant for the Q-Block engine (see qblock.Transport), not as a general API.
func (cc *Conn) ScheduleQBlockKept(key string, deadline time.Time, run func() error) (bool, error) {
	cc.qJobsMu.Lock()
	defer cc.qJobsMu.Unlock()
	if cc.Context().Err() != nil {
		return false, cc.Context().Err()
	}
	if cc.qJobs == nil {
		cc.qJobs = make(map[string]qBlockJob)
		cc.qJobsWake = make(chan struct{}, 1)
		go cc.runQBlockJobs()
	}
	if _, exists := cc.qJobs[key]; !exists && len(cc.qJobs) >= 128 {
		return false, blockwise.ErrQBlockScheduleFull
	}
	if previous, exists := cc.qJobs[key]; exists && previous.deadline.Before(deadline) {
		return true, nil
	}
	cc.qJobs[key] = qBlockJob{deadline: deadline, run: run}
	select {
	case cc.qJobsWake <- struct{}{}:
	default:
	}
	return false, nil
}

// CancelQBlock removes a pending body deadline.
func (cc *Conn) CancelQBlock(key string) {
	cc.qJobsMu.Lock()
	delete(cc.qJobs, key)
	cc.qJobsMu.Unlock()
}

// DelayQBlock postpones a pending body set after selective recovery.
func (cc *Conn) DelayQBlock(key string, deadline time.Time) {
	cc.qJobsMu.Lock()
	if job, ok := cc.qJobs[key]; ok && job.deadline.Before(deadline) {
		job.deadline = deadline
		cc.qJobs[key] = job
	}
	cc.qJobsMu.Unlock()
}

func (cc *Conn) runQBlockJobs() {
	timer := time.NewTimer(time.Hour)
	defer timer.Stop()
	for {
		cc.qJobsMu.Lock()
		next, job := cc.nextQBlockJobLocked()
		if next != "" && !job.deadline.After(time.Now()) {
			delete(cc.qJobs, next)
			cc.qJobsMu.Unlock()
			if err := job.run(); err != nil && cc.Context().Err() == nil {
				cc.errors(fmt.Errorf("Q-Block scheduled transfer: %w", err))
			}
			continue
		}
		cc.qJobsMu.Unlock()
		delay := time.Hour
		if next != "" {
			delay = max(time.Until(job.deadline), 0)
		}
		timer.Reset(delay)
		select {
		case <-cc.Context().Done():
			cc.qJobsMu.Lock()
			clear(cc.qJobs)
			cc.qJobsMu.Unlock()
			return
		case <-cc.qJobsWake:
			stopQBlockTimer(timer)
		case <-timer.C:
		}
	}
}

func (cc *Conn) nextQBlockJobLocked() (string, qBlockJob) {
	var next string
	var job qBlockJob
	for key, candidate := range cc.qJobs {
		if next == "" || candidate.deadline.Before(job.deadline) {
			next, job = key, candidate
		}
	}
	return next, job
}

func stopQBlockTimer(timer *time.Timer) {
	if !timer.Stop() {
		select {
		case <-timer.C:
		default:
		}
	}
}
