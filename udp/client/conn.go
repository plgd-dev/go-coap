package client

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"fmt"
	"hash/maphash"
	"math"
	"net"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/plgd-dev/go-coap/v3/internal/blockoptions"
	"github.com/plgd-dev/go-coap/v3/internal/connctx"
	"github.com/plgd-dev/go-coap/v3/internal/deregistration"
	"github.com/plgd-dev/go-coap/v3/internal/handlerlimit"
	"github.com/plgd-dev/go-coap/v3/internal/messageid"
	"github.com/plgd-dev/go-coap/v3/internal/observationinstance"
	"github.com/plgd-dev/go-coap/v3/internal/otherexchange"
	"github.com/plgd-dev/go-coap/v3/internal/postwrite"
	"github.com/plgd-dev/go-coap/v3/internal/protectedtokens"
	"github.com/plgd-dev/go-coap/v3/internal/receivedcontext"
	"github.com/plgd-dev/go-coap/v3/internal/requestnotsent"
	"github.com/plgd-dev/go-coap/v3/internal/responseadmission"
	"github.com/plgd-dev/go-coap/v3/internal/responsecopy"
	"github.com/plgd-dev/go-coap/v3/internal/unverifiedresponse"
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
	"github.com/plgd-dev/go-coap/v3/options/config"
	coapErrors "github.com/plgd-dev/go-coap/v3/pkg/errors"
	"github.com/plgd-dev/go-coap/v3/pkg/fn"
	pkgMath "github.com/plgd-dev/go-coap/v3/pkg/math"
	pkgRand "github.com/plgd-dev/go-coap/v3/pkg/rand"
	coapSync "github.com/plgd-dev/go-coap/v3/pkg/sync"
	"github.com/plgd-dev/go-coap/v3/pkg/sync/atomic"
	"github.com/plgd-dev/go-coap/v3/udp/coder"
	"golang.org/x/sync/semaphore"
)

// https://datatracker.ietf.org/doc/html/rfc7252#section-4.8.2
const ExchangeLifetime = 247 * time.Second

// MaxOSCOREProtectedTokens bounds the tokens of protected requests that a
// connection remembers so that a response sent outside the handler's own
// response, such as a separate response or a late notification, is protected
// or refused rather than sent in plaintext (see WriteMessage): up to this many
// requests that wait for a separate response, and as many whose exchange
// ended. When more are needed, the oldest of that kind is forgotten; with
// oscore.PlaintextDisabled, a response whose token is not remembered is
// refused.
const MaxOSCOREProtectedTokens = 1024

var retransmissionRNG = pkgRand.NewRand(time.Now().UnixNano())

type (
	HandlerFunc                 = func(*responsewriter.ResponseWriter[*Conn], *pool.Message)
	ErrorFunc                   = func(error)
	EventFunc                   = func()
	GetMIDFunc                  = func() int32
	CreateInactivityMonitorFunc = func() InactivityMonitor
	RequestMonitorFunc          = func(cc *Conn, req *pool.Message) (drop bool, err error)
	// UnmatchedResponseHandlerFunc claims a response-class message by returning
	// true; see Config.UnmatchedResponseHandler.
	UnmatchedResponseHandlerFunc = func(w *responsewriter.ResponseWriter[*Conn], resp *pool.Message) bool
)

type InactivityMonitor interface {
	Notify()
	CheckInactivity(now time.Time, cc *Conn)
}

type pendingConfirmableInactivityMonitor struct {
	InactivityMonitor
	// clock returns the time against which the window is measured. It must
	// match time.Now, which stamps midElement.created; tests replace it.
	clock func() time.Time

	mu sync.Mutex
	// since is when the deferral window opened; zero when it is closed.
	since time.Time
	// length is MAX_TRANSMIT_WAIT when the window opened.
	length time.Duration
}

// DeferInactivityWhileConfirmableMessagesPending postpones inactivity checks
// of monitor while Confirmable messages are outstanding, within a bound, as
// long as the peer sends nothing.
//
// The deferral window opens at the first check that sees an outstanding
// Confirmable message and lasts MAX_TRANSMIT_WAIT (RFC 7252 §4.8.2) of the
// transmission settings at that check; changing the settings later does not
// move its end. After it, checks stay deferred only while a Confirmable
// message registered no later than the end of the window is outstanding, so
// an exchange started within the window runs its whole retransmission
// schedule and ends by its own expiration (RFC 7252 §4.2). A message
// registered after the window does not extend the deferral. A message from
// the peer (Notify), a check that sees no outstanding Confirmable message or
// a nonpositive MAX_TRANSMIT_WAIT closes the window.
//
// Whatever messages stay outstanding and however the settings change, checks
// are never deferred for 3 × MAX_TRANSMIT_WAIT or more after the window
// opened (see deferralCap), so the deferral since the last message from the
// peer is bounded by that.
//
// The window, its cap and the registration of messages are measured on the
// wall clock (time.Now), whatever time the caller passes to CheckInactivity;
// the given time is passed on to monitor. A periodic runner whose time lags
// can delay the expiration of messages, but not beyond the cap.
//
// The returned monitor is stateful and belongs to one connection: create one
// per connection.
func DeferInactivityWhileConfirmableMessagesPending(monitor InactivityMonitor) InactivityMonitor {
	return &pendingConfirmableInactivityMonitor{InactivityMonitor: monitor, clock: time.Now}
}

// Idle reports whether the connection has no work in flight: no active
// handler, no received message waiting to be dispatched, no confirmable
// message waiting for its acknowledgement, no request waiting for its
// response, sent with Q-Block or without, and no observation. A blockwise
// transfer between its blocks is counted only while such a request waits for
// it. The answer may be stale as soon as it is returned.
//
// Idle only takes the internal locks of the connection's handler containers
// and Q-Block routes briefly and calls out to nothing, so a server may call it
// while holding its own locks; nothing that holds those internal locks calls
// back into the server.
func (cc *Conn) Idle() bool {
	if cc.midHandlerContainer.Length() > 0 || cc.tokenHandlerContainer.Length() > 0 ||
		cc.tokenlessHandler.Pending() || cc.observationHandler.Observing() || cc.hasQBlockRoutes() {
		return false
	}
	return cc.receivedMessageReader == nil || cc.receivedMessageReader.Idle()
}

func (m *pendingConfirmableInactivityMonitor) Notify() {
	// Record the activity first, so a concurrent check that sees the window
	// closed also sees the activity.
	m.InactivityMonitor.Notify()
	m.closeWindow()
}

func (m *pendingConfirmableInactivityMonitor) CheckInactivity(now time.Time, cc *Conn) {
	if m.deferCheck(cc) {
		return
	}
	m.InactivityMonitor.CheckInactivity(now, cc)
}

func (m *pendingConfirmableInactivityMonitor) closeWindow() {
	m.mu.Lock()
	m.since = time.Time{}
	m.length = 0
	m.mu.Unlock()
}

// deferCheck reports whether the inactivity check is deferred.
func (m *pendingConfirmableInactivityMonitor) deferCheck(cc *Conn) bool {
	if cc.midHandlerContainer.Length() == 0 {
		m.closeWindow()
		return false
	}
	maxTransmitWait := cc.transmission.maxTransmitWait()
	if maxTransmitWait <= 0 {
		m.closeWindow()
		return false
	}
	now := m.clock()
	m.mu.Lock()
	if m.since.IsZero() {
		m.since = now
		m.length = maxTransmitWait
		m.mu.Unlock()
		return true
	}
	since, length := m.since, m.length
	m.mu.Unlock()
	elapsed := now.Sub(since)
	if elapsed < length {
		return true
	}
	if elapsed >= deferralCap(length) {
		return false
	}
	return cc.hasConfirmableRegisteredBy(since.Add(length))
}

// deferralCap returns how long after the window opened checks may be
// deferred at most, for a window of length MAX_TRANSMIT_WAIT: 3 × length,
// saturated. A message registered by the end of the window, at length, waits
// for its acknowledgements at most MAX_TRANSMIT_WAIT more, as its randomized
// ACK timeout is at most ACK_TIMEOUT × ACK_RANDOM_FACTOR. Each of its
// MAX_RETRANSMIT + 1 waits can end up to one expiration check interval plus
// one write late, as the next wait counts from the end of the write of the
// retransmission, which can block up to the write timeout. The third length
// covers that while the check interval plus the write timeout stays under
// length / (MAX_RETRANSMIT + 1), about 18.6 s with the default settings:
// with the default 4 s interval and 5 s write timeout, the delay is at most
// 5 × (4 s + 5 s) = 45 s of the 93 s. The cap also ends the deferral when
// messages do not expire in time, as when the time given to the expiration
// checks lags or MAX_RETRANSMIT is raised during an exchange.
func deferralCap(length time.Duration) time.Duration {
	if length > math.MaxInt64/3 {
		return time.Duration(math.MaxInt64)
	}
	return 3 * length
}

// hasConfirmableRegisteredBy reports whether a Confirmable message registered
// no later than deadline is still outstanding.
func (cc *Conn) hasConfirmableRegisteredBy(deadline time.Time) bool {
	found := false
	cc.midHandlerContainer.Range(func(_ int32, value *midElement) bool {
		if !value.created.After(deadline) {
			found = true
			return false
		}
		return true
	})
	return found
}

// ErrMessageReset is returned by WriteMessage when the peer rejects a confirmable
// message with a Reset message (RFC 7252 section 4.2).
var ErrMessageReset = coapNet.ErrMessageReset

// ErrMessageIDsInUse is returned, wrapped in client.RequestNotSentError, when a
// message is not sent because the next message ID was used for the same peer less
// than ExchangeLifetime ago (RFC 7252 section 4.4). That leaves about 260 messages
// per second in the long run. See options.WithMessageIDReuse.
var ErrMessageIDsInUse = errors.New("message IDs are in use: too many messages within the exchange lifetime")

// ErrMessageNotAcknowledged is returned by WriteMessage when a confirmable
// message gets neither an ACK nor a Reset after its last retransmission (RFC
// 7252 section 4.2). It wraps context.DeadlineExceeded.
var ErrMessageNotAcknowledged = coapNet.ErrMessageNotAcknowledged

// ErrReceivedMessageQueueFull is returned when a non-blocking receive queue
// enqueue cannot accept a message.
var ErrReceivedMessageQueueFull = errors.New("received message queue is full")

// ErrMalformedEmptyMessage is wrapped by the MalformedMessageError that
// Process returns for a Confirmable message with code 0.00 that carries a
// token, options or a payload, which is not an Empty message (RFC 7252 §4.1).
var ErrMalformedEmptyMessage = errors.New("message with code 0.00 is not Empty")

// ErrReservedCodeClass is the error of the MalformedMessageError that
// Process returns for a Confirmable message whose code has a reserved class,
// 1.xx, 6.xx or 7.xx (RFC 7252 §12.1): it is neither a request nor a response.
var ErrReservedCodeClass = errors.New("message code has a reserved class")

// MalformedMessageError contains best-effort CoAP header metadata extracted
// during decode failure. HasHeader indicates whether Type and MessageID are
// valid and can be used by callers for protocol-level decisions.
type MalformedMessageError struct {
	Type           message.Type
	MessageID      int32
	HasHeader      bool
	InvalidVersion bool
	Err            error
}

func (e *MalformedMessageError) Error() string {
	return e.Err.Error()
}

func (e *MalformedMessageError) Unwrap() error {
	return e.Err
}

type Session interface {
	Context() context.Context
	Close() error
	MaxMessageSize() uint32
	RemoteAddr() net.Addr
	LocalAddr() net.Addr
	// NetConn returns the underlying connection that is wrapped by Session. The Conn returned is shared by all invocations of NetConn, so do not modify it.
	NetConn() net.Conn
	WriteMessage(req *pool.Message) error
	// WriteMulticast sends multicast to the remote multicast address.
	// By default it is sent over all network interfaces and all compatible source IP addresses with hop limit 1.
	// Via opts you can specify the network interface, source IP address, and hop limit.
	WriteMulticastMessage(req *pool.Message, address *net.UDPAddr, opts ...coapNet.MulticastOption) error
	Run(cc *Conn) error
	AddOnClose(f EventFunc)
	// SetContextValue stores the value associated with key to context of connection.
	// Setting a key again replaces its value.
	SetContextValue(key interface{}, val interface{})
	Done() <-chan struct{}
}

// RequestsMap maps a Token.Hash to a request.
//
// Deprecated: distinct tokens can share a Token.Hash; key requests by the
// token bytes instead. RequestsMap will be removed in the next major version.
type RequestsMap = coapSync.Map[uint64, *pool.Message]

const (
	errFmtWriteRequest  = "cannot write request: %w"
	errFmtWriteResponse = "cannot write response: %w"
)

type midElement struct {
	handler HandlerFunc
	// created is when the message was registered; start, unlike it, moves
	// with each transmission.
	created            time.Time
	start              time.Time
	deadline           time.Time
	acknowledgeTimeout time.Duration
	retransmit         atomic.Uint32
	retransmitMu       sync.Mutex
	retransmitting     bool
	retransmitFailures uint32
	// retransmitTimer runs the check of the message when its ACK timeout ends;
	// retransmitTimerStopped is set once the exchange has ended. Both are
	// guarded by retransmitMu.
	retransmitTimer        *time.Timer
	retransmitTimerStopped bool
	waitForAcknowledge     chan error

	private struct {
		sync.Mutex
		msg *pool.Message
	}
	cleanupMu        sync.Mutex
	cleanup          func()
	cleanupRequested bool
	cleanupDone      bool
}

func (m *midElement) setCleanup(cleanup func()) {
	m.cleanupMu.Lock()
	m.cleanup = cleanup
	runCleanup := cleanup != nil && m.cleanupRequested && !m.cleanupDone
	if runCleanup {
		m.cleanupDone = true
	}
	m.cleanupMu.Unlock()
	if runCleanup {
		cleanup()
	}
}

func (m *midElement) runCleanup() {
	m.cleanupMu.Lock()
	m.cleanupRequested = true
	cleanup := m.cleanup
	runCleanup := cleanup != nil && !m.cleanupDone
	if runCleanup {
		m.cleanupDone = true
	}
	m.cleanupMu.Unlock()
	if runCleanup {
		cleanup()
	}
}

// carriesTokenOf reports whether r, matched to the request of m by message
// ID, is an Empty ACK or RST or carries the token of that request. An Empty
// message has no token: process ignores an ACK or RST with code 0.00 that
// carries anything after its Message ID (RFC 7252 sections 4.1 and 4.2). A
// piggybacked response with another token, or with none where the request had
// one, does not answer the request (RFC 7252 section 5.3.2).
func (m *midElement) carriesTokenOf(r *pool.Message) bool {
	if r.Code() == codes.Empty {
		return true
	}
	m.private.Lock()
	defer m.private.Unlock()
	return m.private.msg != nil && bytes.Equal(m.private.msg.Token(), r.Token())
}

// markAnswer records on r, which has the message ID of m, whether the message
// of m is a registration, or asks for the next block of the response to one,
// so that a deregistration sent since does not take r (see
// deregistration.IsLateNotification). It keeps the mark of a response that
// OSCORE verified as such: its message ID is not protected.
func (m *midElement) markAnswer(r *pool.Message) {
	m.private.Lock()
	defer m.private.Unlock()
	msg := m.private.msg
	if msg != nil && (deregistration.IsRegistration(msg) || blockwise.ContinuationAnswersRegistration(msg.Context())) {
		r.SetAnswersRegistration(true)
	}
}

// answeredByPiggybackedResponse reports whether r, an ACK with a response
// code matched to m by message ID, is a piggybacked response to the message of
// m: that message is a request (RFC 7252 section 5.2.1), not a confirmable
// response such as a notification or a separate response, and r carries its
// token.
func (m *midElement) answeredByPiggybackedResponse(r *pool.Message) bool {
	m.private.Lock()
	defer m.private.Unlock()
	msg := m.private.msg
	return msg != nil && msg.Code() != codes.Empty && isRequestClassCode(msg.Code()) &&
		bytes.Equal(msg.Token(), r.Token())
}

// sentBlock2WithMore reports whether the message of m is a response, such as
// a notification, with a Block2 option announcing more blocks.
func (m *midElement) sentBlock2WithMore() bool {
	m.private.Lock()
	defer m.private.Unlock()
	msg := m.private.msg
	// Request (0.xx) and Empty codes are below 2.01.
	if msg == nil || msg.Code() < codes.Created {
		return false
	}
	block, err := msg.GetOptionUint32(message.Block2)
	if err != nil {
		return false
	}
	_, _, more, err := blockwise.DecodeBlockOption(block)
	return err == nil && more
}

// endContinuation ends the block-wise transfer that the message continues, if
// it is a request for the next block, with err, the reason why the message
// failed. The caller that waits for the response of the transfer returns err.
func (m *midElement) endContinuation(err error) {
	var ctx context.Context
	m.private.Lock()
	if m.private.msg != nil {
		ctx = m.private.msg.Context()
	}
	m.private.Unlock()
	blockwise.EndContinuation(ctx, err)
}

// linkAnsweredRequest marks r, an ACK matched to m by message ID, as the answer to the
// message of m when it is a piggybacked response to it.
func (m *midElement) linkAnsweredRequest(r *pool.Message) {
	if r.Code() == codes.Empty || !m.answeredByPiggybackedResponse(r) {
		return
	}
	m.private.Lock()
	defer m.private.Unlock()
	if m.private.msg != nil {
		r.SetContext(blockwise.WithAnsweredRequest(r.Context(), m.private.msg.Context()))
	}
}

func (m *midElement) ReleaseMessage(cc *Conn) {
	m.private.Lock()
	defer m.private.Unlock()
	if m.private.msg != nil {
		cc.ReleaseMessage(m.private.msg)
		m.private.msg = nil
	}
}

func (m *midElement) IsExpired(now time.Time, maxRetransmit uint32) bool {
	if !m.deadline.IsZero() && now.After(m.deadline) {
		// remove element if deadline is exceeded
		return true
	}
	return m.retransmissionsExhausted(now, maxRetransmit)
}

// notAcknowledged reports whether an expired message ended because it got no
// ACK within the timeout of its last retransmission (RFC 7252 Section 4.2),
// and not because its context deadline passed before that timeout. The times
// themselves are compared, so a late expiration check that finds both passed
// still tells which came first.
func (m *midElement) notAcknowledged(now time.Time, maxRetransmit uint32) bool {
	m.retransmitMu.Lock()
	defer m.retransmitMu.Unlock()
	if !m.retransmissionsExhaustedLocked(now, maxRetransmit) {
		return false
	}
	if m.deadline.IsZero() {
		return true
	}
	// With more retransmissions than maxRetransmit, possible only after
	// maxRetransmit was lowered, the last one already ended the exchange.
	exhaustedAt := m.start
	if m.retransmit.Load() == maxRetransmit {
		exhaustedAt = m.start.Add(retransmissionDelay(m.acknowledgeTimeout, maxRetransmit))
	}
	return !m.deadline.Before(exhaustedAt)
}

// retransmissionsExhausted reports whether the message got no ACK within the
// timeout of its last retransmission (RFC 7252 Section 4.2). The timeout
// counts from the end of the write of that transmission, so a first
// transmission still being written, the last one when maxRetransmit is 0, has
// not timed out yet.
func (m *midElement) retransmissionsExhausted(now time.Time, maxRetransmit uint32) bool {
	m.retransmitMu.Lock()
	defer m.retransmitMu.Unlock()
	return m.retransmissionsExhaustedLocked(now, maxRetransmit)
}

// retransmissionsExhaustedLocked is retransmissionsExhausted with
// retransmitMu held.
func (m *midElement) retransmissionsExhaustedLocked(now time.Time, maxRetransmit uint32) bool {
	retransmit := m.retransmit.Load()
	if retransmit > maxRetransmit {
		return true
	}
	return retransmit == maxRetransmit && !m.retransmitting &&
		now.After(m.start.Add(retransmissionDelay(m.acknowledgeTimeout, retransmit)))
}

func (m *midElement) Retransmit(now time.Time) bool {
	m.retransmitMu.Lock()
	defer m.retransmitMu.Unlock()
	if m.retransmitting || !now.After(m.start.Add(retransmissionDelay(m.acknowledgeTimeout, m.retransmit.Load()))) {
		return false
	}
	m.retransmitting = true
	return true
}

func (m *midElement) MarkRetransmitted(now time.Time) {
	m.retransmitMu.Lock()
	m.start = now
	m.retransmit.Add(1)
	m.retransmitting = false
	m.retransmitMu.Unlock()
}

// firstTransmissionWritten starts the first ACK timeout at now, when the
// write of the first transmission has ended, and lets expiration checks
// retransmit the message from then on. It does not count a retransmission.
func (m *midElement) firstTransmissionWritten(now time.Time) {
	m.retransmitMu.Lock()
	m.start = now
	m.retransmitting = false
	m.retransmitMu.Unlock()
}

func (m *midElement) MarkRetransmissionFailed(maxRetransmit uint32) bool {
	m.retransmitMu.Lock()
	m.retransmitFailures++
	exhausted := m.retransmitFailures >= maxRetransmit
	m.retransmitting = false
	m.retransmitMu.Unlock()
	return exhausted
}

// startRetransmitTimer calls check once the ACK timeout that starts now has
// ended, unless the exchange has ended. Without a positive ACK timeout there is
// nothing to wait for, and the message is left to the periodic expiration
// checks, which space its retransmissions.
func (m *midElement) startRetransmitTimer(check func()) {
	m.retransmitMu.Lock()
	defer m.retransmitMu.Unlock()
	if m.retransmitTimerStopped || m.acknowledgeTimeout <= 0 {
		return
	}
	delay := retransmissionDelay(m.acknowledgeTimeout, m.retransmit.Load())
	if delay < math.MaxInt64 {
		// The timeout has ended only after delay, not at it (see Retransmit).
		delay++
	}
	if m.retransmitTimer == nil {
		m.retransmitTimer = time.AfterFunc(delay, check)
		return
	}
	m.retransmitTimer.Reset(delay)
}

// stopRetransmitTimer stops the timer for good: the exchange has ended.
func (m *midElement) stopRetransmitTimer() {
	m.retransmitMu.Lock()
	defer m.retransmitMu.Unlock()
	m.retransmitTimerStopped = true
	if m.retransmitTimer != nil {
		m.retransmitTimer.Stop()
	}
}

func (m *midElement) isRetransmitTimerStopped() bool {
	m.retransmitMu.Lock()
	defer m.retransmitMu.Unlock()
	return m.retransmitTimerStopped
}

func retransmissionDelay(acknowledgeTimeout time.Duration, retransmit uint32) time.Duration {
	if acknowledgeTimeout <= 0 {
		return acknowledgeTimeout
	}
	if retransmit >= 63 {
		return time.Duration(math.MaxInt64)
	}
	multiplier := int64(1) << retransmit
	if int64(acknowledgeTimeout) > math.MaxInt64/multiplier {
		return time.Duration(math.MaxInt64)
	}
	return acknowledgeTimeout * time.Duration(multiplier)
}

func (m *midElement) GetMessage(cc *Conn) (*pool.Message, bool, error) {
	m.private.Lock()
	defer m.private.Unlock()
	if m.private.msg == nil {
		return nil, false, nil
	}
	msg := cc.AcquireMessage(m.private.msg.Context())
	if err := m.private.msg.Clone(msg); err != nil {
		cc.ReleaseMessage(msg)
		return nil, false, err
	}
	return msg, true, nil
}

type pendingMessage struct {
	sequence uint64
	digest   uint64
	expires  time.Time
}

// Conn represents a virtual connection to a conceptual endpoint, to perform COAPs commands.
type Conn struct {
	// This field needs to be the first in the struct to ensure proper word alignment on 32-bit platforms.
	// See: https://golang.org/pkg/sync/atomic/#pkg-note-BUG
	sequence       atomic.Uint64
	interfaceIndex atomic.Int64

	session Session
	*client.Client[*Conn]
	inactivityMonitor InactivityMonitor
	requestMonitor    RequestMonitorFunc

	blockWise          *blockwise.BlockWise[*Conn]
	observationHandler *observation.Handler[*Conn]
	// association, when set, is the peer identity of matching; see peerEndpoint.
	association  *associationAddr
	transmission *Transmission
	messagePool  *pool.Pool

	processReceivedMessage   config.ProcessReceivedMessageFunc[*Conn]
	unmatchedResponseHandler func(*responsewriter.ResponseWriter[*Conn], *pool.Message) bool
	awaitsPlaintextResponse  func(message.Token) bool
	errors                   ErrorFunc
	debug                    config.DebugFunc
	responseMsgCache         MessageCache
	msgIDMutex               *MutexMap

	// deregistrations holds the tokens of deregistrations in flight.
	deregistrations *deregistration.Tracker

	tokenHandlerContainer *coapSync.Map[string, HandlerFunc]
	midHandlerContainer   *coapSync.Map[int32, *midElement]
	block2Continuations   block2Continuations
	// fullQueueBypasses counts the piggybacked responses handled outside a
	// full received message queue (see reserveFullQueueBypass).
	fullQueueBypasses    atomic.Int32
	pendingMessagesMutex sync.Mutex
	pendingMessages      map[int32]pendingMessage
	maxPendingMessages   uint32
	tokenlessHandler     client.TokenlessHandler[HandlerFunc]
	msgID                *atomic.Uint32
	sharedMessageID      bool
	// messageIDs hands out the values of msgID.
	messageIDs *messageid.Sequence
	// messageIDLifetime is how long a message ID is not used again for a
	// message that this endpoint starts; see Config.MessageIDReuse.
	messageIDLifetime time.Duration
	blockwiseSZX      blockwise.SZX
	qBlockwiseMode    blockwise.QBlockwiseMode
	qParameters       blockwise.QBlockwiseConfig
	qProbeMu          sync.Mutex
	qProbeWait        chan struct{}
	qProbeSupported   bool
	qProbeExpires     time.Time
	qProbeRetry       time.Time
	qProbeRoute       string
	qProbeResult      *qCapabilityResult
	qConfigErr        error
	qDatagramLimit    uint32
	qRateMu           sync.Mutex
	qRateWake         chan struct{}
	qPeerProgress     uint64
	qControlProgress  uint64
	qControlNotBefore time.Time
	qBodyProgress     uint64
	qBodyNotBefore    time.Time
	qRoutesMu         sync.Mutex
	qRoutes           map[string]*qBlockRoute
	qNotifications    qNotificationRecords
	qActiveRoutes     int
	qJobsMu           sync.Mutex
	qJobs             map[string]qBlockJob
	qJobsWake         chan struct{}
	qAsyncSends       int

	oscoreProcessor                               *oscore.Processor
	oscoreProxy                                   bool
	oscoreErrorResponses                          bool
	oscoreOuterBlockwise                          bool
	oscoreOuterBlockwiseMaxReassembledPayloadSize uint32
	oscoreMaxObservations                         int
	oscoreOuterBlockwiseErr                       error
	oscoreMu                                      sync.Mutex
	oscoreExchanges                               oscore.ExchangeTracker[udpOSCOREExchange]
	oscoreRequiredResponses                       oscore.ResponseRequirements
	oscoreRequests                                udpOSCOREMessages
	oscoreResponses                               udpOSCOREMessages
	oscoreResponseArrivals                        uint64
	oscoreObservations                            map[string]udpOSCORERequestContext
	// oscoreObservationGeneration is the generation of the observation
	// stored last in oscoreObservations (see storeObservationLocked).
	oscoreObservationGeneration uint64
	// oscoreRequestArrivals numbers the requests in the order
	// they arrive (see udpOSCORERequestContext.arrival).
	oscoreRequestArrivals atomic.Uint64
	// oscoreProtectedTokens remembers the tokens of protected requests
	// whose responses may still be sent outside the handler's response (see
	// protectObservationResponse).
	oscoreProtectedTokens *protectedtokens.Records[udpPendingOSCOREResponse]
	// oscoreManagedRegistrations marks the tokens of the registrations that
	// doObserve is sending.
	oscoreManagedRegistrations oscoreRegistrationMarks
	// beforeOSCOREExchangePublication, when set, runs before a protected
	// request publishes its exchange. It is used by tests.
	beforeOSCOREExchangePublication func()
	// beforeOSCORERegistrationOwnerLookup and
	// afterOSCORERegistrationOwnerLookup, when set, run before and after the
	// owner of a registration is looked up, before the registration is
	// published. Tests only.
	beforeOSCORERegistrationOwnerLookup func()
	afterOSCORERegistrationOwnerLookup  func()

	localAddr atomic.Pointer[net.IP]

	// legacyACKBlock2Continuation enables processing of next-block requests
	// carried by an ACK; see Config.LegacyACKBlock2Continuation.
	legacyACKBlock2Continuation bool

	/*
		An outstanding interaction is either a CON for which an ACK has not
		yet been received but is still expected (message layer) or a request
		for which neither a response nor an Acknowledgment message has yet
		been received but is still expected (which may both occur at the same
		time, counting as one outstanding interaction).
	*/
	numOutstandingInteraction *semaphore.Weighted
	receivedMessageReader     *client.ReceivedMessageReader[*Conn]
}

// Transmission is a threadsafe container for transmission related parameters
type Transmission struct {
	acknowledgeRandomFactor *atomic.Float64
	acknowledgeTimeout      *atomic.Duration
	nStart                  *atomic.Uint32
	maxRetransmit           *atomic.Uint32
}

// SetTransmissionNStart changing the nStart value will only effect requests queued after the change. The requests waiting here already before the change will get unblocked when enough weight has been released.
func (t *Transmission) SetTransmissionNStart(d uint32) {
	t.nStart.Store(d)
}

func (t *Transmission) SetTransmissionAcknowledgeTimeout(d time.Duration) {
	t.acknowledgeTimeout.Store(d)
}

func (t *Transmission) SetTransmissionAcknowledgeRandomFactor(factor float64) {
	t.acknowledgeRandomFactor.Store(factor)
}

func (t *Transmission) SetTransmissionMaxRetransmit(d uint32) {
	t.maxRetransmit.Store(d)
}

func (cc *Conn) Transmission() *Transmission {
	return cc.transmission
}

func (t *Transmission) nextAcknowledgeTimeout() time.Duration {
	timeout := t.acknowledgeTimeout.Load()
	factor := t.acknowledgeRandomFactor.Load()
	if timeout <= 0 || factor <= 1 {
		return timeout
	}
	if math.IsNaN(factor) || math.IsInf(factor, 0) {
		return timeout
	}
	random := float64(retransmissionRNG.Uint32()) / (1 << 32)
	randomizedTimeout := float64(timeout) * (1 + random*(factor-1))
	if randomizedTimeout >= float64(math.MaxInt64) {
		return time.Duration(math.MaxInt64)
	}
	return time.Duration(randomizedTimeout)
}

// maxTransmitWait returns MAX_TRANSMIT_WAIT from RFC 7252 section 4.8.2.
func (t *Transmission) maxTransmitWait() time.Duration {
	timeout := t.acknowledgeTimeout.Load()
	if timeout <= 0 {
		return 0
	}
	factor := t.acknowledgeRandomFactor.Load()
	if factor > 1 && !math.IsInf(factor, 0) {
		randomizedTimeout := float64(timeout) * factor
		if randomizedTimeout >= float64(math.MaxInt64) {
			return time.Duration(math.MaxInt64)
		}
		timeout = time.Duration(randomizedTimeout)
	}
	maxRetransmit := t.maxRetransmit.Load()
	if maxRetransmit >= 62 {
		return time.Duration(math.MaxInt64)
	}
	spans := (int64(1) << (maxRetransmit + 1)) - 1
	if int64(timeout) > math.MaxInt64/spans {
		return time.Duration(math.MaxInt64)
	}
	return time.Duration(int64(timeout) * spans)
}

type ConnOptions struct {
	createBlockWise   func(cc *Conn) *blockwise.BlockWise[*Conn]
	inactivityMonitor InactivityMonitor
	requestMonitor    RequestMonitorFunc
	responseMsgCache  MessageCache
	messageIDs        *messageid.Sequence
	// associationIdentity: see WithAssociationPeerIdentity.
	associationIdentity bool
}

type Option = func(opts *ConnOptions)

// WithBlockWise enables block-wise transfer for the connection.
func WithBlockWise(createBlockWise func(cc *Conn) *blockwise.BlockWise[*Conn]) Option {
	return func(opts *ConnOptions) {
		opts.createBlockWise = createBlockWise
	}
}

// WithInactivityMonitor enables inactivity monitor for the connection.
func WithInactivityMonitor(inactivityMonitor InactivityMonitor) Option {
	return func(opts *ConnOptions) {
		opts.inactivityMonitor = inactivityMonitor
	}
}

// WithRequestMonitor enables request monitoring for the connection.
//
// It is called for each CoAP message received from the peer before it is
// processed, once the message has been parsed and, if it is protected, OSCORE
// has unprotected it, so the monitor sees the decrypted message. In OSCORE
// proxy mode, and for a block of an OSCORE Outer Block-wise transfer, which is
// unprotected only once the whole message is reassembled, the monitor sees the
// protected outer message instead. This includes
// a request that is then rejected because it carries an unrecognized critical
// option (RFC 7252, section 5.4.1): the monitor runs before the 4.02 Bad Option
// response is produced, so its verdict applies to that request too. Earlier
// versions rejected such a request without calling the monitor.
//
// It is not called for a message that the connection disposes of before that
// point: a malformed or otherwise invalid message, a request carried in an
// Acknowledgement or Reset that is ignored, a Q-Block request sent to a
// multicast address, a message dropped because the received message queue is
// full, and a protected message that OSCORE processing rejects or handles
// itself, such as a retransmission of a protected request answered from the
// OSCORE response cache. So a retransmission of a dropped request that is not
// protected reaches the monitor each time, while one of a protected request
// may not.
//
// If it returns an error, the connection is closed; this also applies to a
// request with an unrecognized critical option, which was answered with 4.02
// before. If it returns true, the message is dropped and no response is sent
// for it, not even the 4.02 Bad Option that RFC 7252, section 5.4.1 requires for a
// Confirmable request with an unrecognized critical option.
//
// The request is borrowed: the monitor must not modify it, and must not keep
// it, or anything that refers to its data, after it returns.
//
// It runs as an active handler (see Conn.StopReceivedMessageProcessing). A nil
// function, the default, means no monitor.
func WithRequestMonitor(requestMonitor RequestMonitorFunc) Option {
	return func(opts *ConnOptions) {
		opts.requestMonitor = requestMonitor
	}
}

// WithResponseMessageCache sets the cache used for response messages. All
// response messages are submitted to the cache, but it is up to the cache
// implementation to determine which messages are stored and for how long.
// Caching responses enables sending the same Acknowledgment for retransmitted
// confirmable messages within an EXCHANGE_LIFETIME. It may be desirable to
// relax this behavior in some scenarios.
// https://datatracker.ietf.org/doc/html/rfc7252#section-4.5
// The default response message cache stores responses with an expiration of
// 247 seconds, which is EXCHANGE_LIFETIME when using default CoAP transmission
// parameters, and holds at most Config.ResponseMessageCacheMaxEntries of them.
// When it evicts a response before it expires, it remembers the message ID
// for most of the remaining lifetime, so that a duplicate is still ignored
// instead of processed again. A cache set by this option replaces the default
// cache and must bound its own memory. With it, a duplicate that arrives while
// the original is still being processed is ignored unless the cache already
// holds its response, and a duplicate admitted for its cached response is
// ignored if the cache drops the response before the duplicate is dispatched.
// The key of a response is the message ID of the message it answers in decimal,
// plus 65536 for a request and plus 131072 for a response that OSCORE verified:
// such a message and another one with the same message ID are no duplicates of
// each other. A response stored under the key of an earlier one is to take its
// place.
// Any other message whose response the cache does not hold is processed as a
// new message. A message that is not a request but reuses the Message ID of a
// request whose response the cache holds is not processed: a NON one is
// ignored, and a CON one gets an Empty ACK. To tell, the cache is looked up for
// every NON message that is not a request, such as every NON notification and
// Q-Block2 block, and a hit unmarshals the cached response.
// https://datatracker.ietf.org/doc/html/rfc7252#section-4.8.2
func WithResponseMessageCache(cache MessageCache) Option {
	return func(opts *ConnOptions) {
		opts.responseMsgCache = cache
	}
}

// WithAssociationPeerIdentity makes BlockWise and Observe matching identify
// the peer by the connection's security association instead of its
// RemoteAddr: a reply then matches an exchange of the connection even when
// the session reports a new remote address, as a DTLS connection does after a
// DTLS Connection ID peer address update (RFC 9146, Section 6). Use it only
// for a session that carries the messages of exactly one authenticated
// association, such as one DTLS connection. Whether the new address is
// accepted, and its return path validated, is up to the DTLS layer.
// RemoteAddr still returns the current address. The DTLS client (dtls.Client,
// dtls.Dial) and server enable it. NewConn takes no options and never
// enables it; to build such a connection over DTLS yourself, pass this option
// to NewConnWithOpts.
func WithAssociationPeerIdentity() Option {
	return func(opts *ConnOptions) {
		opts.associationIdentity = true
	}
}

// WithMessageIDCounter shares the outgoing message ID sequence with other
// connections. Incoming peer message IDs do not change this sequence.
// The caller must initialize the counter before passing it to this option.
// The counter type is sync/atomic.Uint32 from the Go standard library.
// When supplied, Config.GetMID is not used to initialize the connection.
// The connection knows only when it used a message ID itself, not when others
// that share the counter did (see ErrMessageIDsInUse).
func WithMessageIDCounter(counter *atomic.Uint32) Option {
	return func(opts *ConnOptions) {
		// One per connection, also when the option is used for several.
		opts.messageIDs = messageid.New(counter)
	}
}

// WithMessageIDSequence is WithMessageIDCounter for the connections that a
// server has with one endpoint: they also share when each message ID was used.
func WithMessageIDSequence(sequence *messageid.Sequence) Option {
	return func(opts *ConnOptions) {
		opts.messageIDs = sequence
	}
}

func NewConnWithOpts(session Session, cfg *Config, opts ...Option) *Conn {
	normalizeConnConfig(cfg)
	cfgOpts := resolveConnOptions(opts, cfg.ResponseMessageCacheMaxEntries)
	cc := newConn(session, cfg, cfgOpts)
	cc.initializeBlockwise()
	cc.initializeQBlockwise(cfg)
	cc.qDatagramLimit = session.MaxMessageSize()
	if cfg.MTU != 0 {
		cc.qDatagramLimit = min(cc.qDatagramLimit, uint32(cfg.MTU))
		if cfg.QBlockwiseSecure {
			// Reserve a conservative DTLS record/header/MAC allowance; cipher
			// suites have different record expansion, unlike plain UDP.
			cc.qDatagramLimit -= min(cc.qDatagramLimit, 128)
		}
	}
	cc.AddOnClose(func() {
		cc.closeQBlocks()
		cc.stopRetransmitTimers()
	})
	return cc
}

func normalizeConnConfig(cfg *Config) {
	if cfg.Errors == nil {
		cfg.Errors = func(error) {
			// default no-op
		}
	}
	if cfg.GetMID == nil {
		cfg.GetMID = message.GetMID
	}
	if cfg.GetToken == nil {
		cfg.GetToken = message.GetToken
	}
	if cfg.ReceivedMessageQueueSize < 1 {
		// ProcessNonBlocking checks for free queue capacity before it commits
		// receive state (OSCORE records, message ID handlers); an unbuffered
		// queue cannot report that, so keep room for at least one message.
		// This applies to every UDP and DTLS connection, also to one that
		// uses only the blocking Process.
		cfg.ReceivedMessageQueueSize = 1
	}
}

func resolveConnOptions(opts []Option, responseMessageCacheMaxEntries uint32) ConnOptions {
	cfgOpts := ConnOptions{
		createBlockWise: func(*Conn) *blockwise.BlockWise[*Conn] {
			return nil
		},
		inactivityMonitor: inactivity.NewNilMonitor[*Conn](),
	}
	for _, o := range opts {
		o(&cfgOpts)
	}
	// Only construct cache if one was not set via options.
	if cfgOpts.responseMsgCache == nil {
		cfgOpts.responseMsgCache = newMessageCacheWithLimit(responseMessageCacheMaxEntries)
	}
	return cfgOpts
}

func newConn(session Session, cfg *Config, cfgOpts ConnOptions) *Conn {
	cc := Conn{
		session: session,
		transmission: &Transmission{
			nStart:                  atomic.NewUint32(cfg.TransmissionNStart),
			acknowledgeTimeout:      atomic.NewDuration(cfg.TransmissionAcknowledgeTimeout),
			acknowledgeRandomFactor: atomic.NewFloat64(cfg.TransmissionAcknowledgeRandomFactor),
			maxRetransmit:           atomic.NewUint32(cfg.TransmissionMaxRetransmit),
		},
		blockwiseSZX:   cfg.BlockwiseSZX,
		qBlockwiseMode: cfg.QBlockwiseMode,

		tokenHandlerContainer:                         coapSync.NewMap[string, HandlerFunc](),
		midHandlerContainer:                           coapSync.NewMap[int32, *midElement](),
		processReceivedMessage:                        cfg.ProcessReceivedMessage,
		unmatchedResponseHandler:                      cfg.UnmatchedResponseHandler,
		awaitsPlaintextResponse:                       cfg.AwaitsPlaintextResponse,
		oscoreProcessor:                               cfg.OSCORE,
		oscoreProxy:                                   cfg.OSCOREProxy,
		oscoreErrorResponses:                          cfg.OSCOREErrorResponses,
		oscoreMaxObservations:                         cfg.OSCOREMaxObservations,
		oscoreOuterBlockwise:                          cfg.OSCOREOuterBlockwise,
		oscoreOuterBlockwiseMaxReassembledPayloadSize: cfg.OSCOREOuterBlockwiseMaxReassembledPayloadSize,
		oscoreExchanges:                               oscore.NewExchangeTracker[udpOSCOREExchange](),
		oscoreRequiredResponses:                       oscore.NewResponseRequirements(),
		oscoreRequests:                                udpOSCOREMessages{maxEntries: cfg.ResponseMessageCacheMaxEntries},
		oscoreResponses:                               udpOSCOREMessages{maxEntries: cfg.ResponseMessageCacheMaxEntries},
		oscoreObservations:                            make(map[string]udpOSCORERequestContext),
		oscoreProtectedTokens:                         protectedtokens.New[udpPendingOSCOREResponse](MaxOSCOREProtectedTokens, ExchangeLifetime),
		errors:                                        cfg.Errors,
		debug:                                         cfg.Debug,
		msgIDMutex:                                    NewMutexMap(),
		responseMsgCache:                              cfgOpts.responseMsgCache,
		inactivityMonitor:                             cfgOpts.inactivityMonitor,
		requestMonitor:                                cfgOpts.requestMonitor,
		messagePool:                                   cfg.MessagePool,
		maxPendingMessages:                            cfg.MaxPendingMessages,
		numOutstandingInteraction:                     semaphore.NewWeighted(math.MaxInt64),
	}
	cc.deregistrations = deregistration.NewTracker()
	cc.legacyACKBlock2Continuation = cfg.LegacyACKBlock2Continuation
	if cfgOpts.associationIdentity {
		cc.association = newAssociationAddr()
	}
	cc.messageIDs = cfgOpts.messageIDs
	cc.sharedMessageID = cc.messageIDs != nil
	if cc.messageIDs == nil {
		cc.messageIDs = messageid.New(atomic.NewUint32(pkgMath.CastTo[uint32](cfg.GetMID() - 0xffff/2)))
	}
	cc.msgID = cc.messageIDs.Counter
	if !cfg.MessageIDReuse {
		cc.messageIDLifetime = ExchangeLifetime
	}
	cc.blockWise = cfgOpts.createBlockWise(&cc)
	if cc.blockWise != nil {
		cc.blockWise.SetDebug(cc.debug)
	}
	return &cc
}

func (cc *Conn) initializeBlockwise() {
	if cc.oscoreOuterBlockwise {
		switch {
		case cc.oscoreProcessor == nil && !cc.oscoreProxy:
			cc.oscoreOuterBlockwiseErr = errors.New("OSCORE Outer Blockwise requires OSCORE or OSCORE proxy mode")
		case cc.blockWise == nil:
			cc.oscoreOuterBlockwiseErr = errors.New("OSCORE Outer Blockwise requires Blockwise")
		default:
			if cc.oscoreOuterBlockwiseMaxReassembledPayloadSize == 0 {
				cc.oscoreOuterBlockwiseMaxReassembledPayloadSize = oscore.MaxUnfragmentedSize
			}
			cc.blockWise.SetMaxOSCOREReassembledPayloadSize(int64(cc.oscoreOuterBlockwiseMaxReassembledPayloadSize))
		}
		if cc.oscoreOuterBlockwiseErr != nil {
			cc.errors(cc.oscoreOuterBlockwiseErr)
		}
	}
}

func (cc *Conn) initializeQBlockwise(cfg *Config) {
	limitParallelRequests := limitparallelrequests.New(cfg.LimitClientParallelRequests, cfg.LimitClientEndpointParallelRequests, cc.do, cc.doObserve,
		limitparallelrequests.WithDestination(cc.RemoteAddr),
		limitparallelrequests.WithBeforeWait(cc.handOffBeforeWait))
	cc.observationHandler = observation.NewHandler(cc, cc.separatingOtherExchanges(cc.limitingHandlers(cc.rememberingHandledRequests(cc.replacingReservedClassReplies(cfg.Handler)))), limitParallelRequests.Do)
	cc.observationHandler.SetDebug(cc.debug)
	cc.observationHandler.SetPeerEndpoint(cc.peerEndpoint)
	cc.Client = client.New(cc, cc.observationHandler, cfg.GetToken, limitParallelRequests)
	if cc.processReceivedMessage == nil {
		cc.processReceivedMessage = processReceivedMessage
	}
	cc.receivedMessageReader = client.NewReceivedMessageReader(cc, cfg.ReceivedMessageQueueSize)
	cc.qConfigErr = blockwise.ValidateQBlockwiseConfig(cfg.QBlockwiseMode, cfg.BlockwiseEnable)
	parameters, parametersErr := cfg.QBlockwiseConfig.Resolve()
	if parametersErr != nil {
		cc.qConfigErr = parametersErr
	} else {
		cc.qParameters = parameters
		if cc.blockWise != nil {
			cc.qConfigErr = errors.Join(cc.qConfigErr, cc.blockWise.SetQBlockwiseConfig(parameters))
		}
	}
}

// NewConn creates connection over session and observation.
func NewConn(
	session Session,
	createBlockWise func(cc *Conn) *blockwise.BlockWise[*Conn],
	inactivityMonitor InactivityMonitor,
	cfg *Config,
) *Conn {
	return NewConnWithOpts(session, cfg, WithBlockWise(createBlockWise), WithInactivityMonitor(inactivityMonitor))
}

func processReceivedMessage(req *pool.Message, cc *Conn, handler config.HandlerFunc[*Conn]) {
	cc.ProcessReceivedMessageWithHandler(req, handler)
}

// ProcessReceivedMessage tracks in-flight duplicates until the configured
// processor returns. Processors dispatching asynchronous work must either wait
// for completion before returning or manage subsequent deduplication themselves.
// They must also run the handler through ProcessReceivedMessageWithHandler, so
// that connection shutdown waits for it before running OnClose callbacks;
// shutdown does not wait for other work that a processor starts.
func (cc *Conn) ProcessReceivedMessage(req *pool.Message) {
	// Decided, and the mark removed, before the processor runs: it may
	// replace the context of req or derive other contexts from it.
	received, sequence := cc.receiptOf(req), req.Sequence()
	defer cc.deletePendingMessage(received.id, sequence)
	received.mark, _ = takeDuplicateMark(req)
	if cc.oscoreProcessor != nil {
		receivedcontext.Record(req)
	}
	cc.processReceivedMessage(req, cc, func(w *responsewriter.ResponseWriter[*Conn], r *pool.Message) {
		cc.handleRequest(w, r, received)
	})
}

// StopReceivedMessageProcessing stops dispatching received messages and waits
// for any active handler to return. Active handlers are the reader loop's
// dispatch of a received message (the processor and the handlers it runs),
// handlers run by ProcessReceivedMessageWithHandler from another goroutine,
// Observe notification callbacks, callbacks registered with
// responsewriter.AfterWrite, a request monitor set with WithRequestMonitor and
// AsyncPing callbacks. Once processing has stopped, the reader loop passes no
// further message to the processor, even if an active handler waits for one:
// messages received but not dispatched yet are released without processing
// once the active handlers have returned. The other active handlers are
// skipped if none was active when processing stopped; otherwise they still run
// while another one runs, because it may be waiting for them. None of them
// runs after StopReceivedMessageProcessing returns. It waits for the active
// handlers, so it must not be called from one (it would wait for itself): use
// StopReceivedMessageProcessingAndThen there.
func (cc *Conn) StopReceivedMessageProcessing() {
	if cc.receivedMessageReader != nil {
		cc.receivedMessageReader.StopAndWait()
	}
}

// StopReceivedMessageProcessingAndThen stops dispatching received messages and
// calls f once active handlers (see StopReceivedMessageProcessing) have
// returned. It does not block while a handler is active, so it may be called
// from a handler. f may run before it returns, in the calling goroutine, so f
// must not wait for anything the caller holds.
func (cc *Conn) StopReceivedMessageProcessingAndThen(f func()) {
	if cc.receivedMessageReader == nil {
		f()
		return
	}
	cc.receivedMessageReader.StopAndThen(f)
}

// runReceivedMessageHandler calls f as an active handler, unless received
// message processing has stopped (see client.ReceivedMessageReader.RunHandler),
// and reports whether it called f. Stopping received message processing waits
// for f, and OnClose callbacks run only after that, so f does not run
// concurrently with them.
func (cc *Conn) runReceivedMessageHandler(f func()) bool {
	if cc.receivedMessageReader == nil {
		f()
		return true
	}
	return cc.receivedMessageReader.RunHandler(f)
}

// GoReceivedMessageHandler starts f in a new goroutine as an active handler,
// unless received message processing has stopped (see
// client.ReceivedMessageReader.GoHandler), and reports whether it started f.
// A handler for a received message can hand work over to f and return:
// stopping received message processing waits for f as it waits for the
// handler. The Observe handler uses it to deliver notifications kept while a
// callback ran, so that the acknowledgement of the message that started the
// callback is not delayed by the callbacks that follow it.
func (cc *Conn) GoReceivedMessageHandler(f func()) bool {
	if cc.receivedMessageReader == nil {
		// Only a zero Conn has no reader (NewConn always sets one): nothing
		// stops its dispatch, so there is nothing to wait for f.
		go f()
		return true
	}
	return cc.receivedMessageReader.GoHandler(f)
}

func (cc *Conn) Session() Session {
	return cc.session
}

// GetMessageID returns the next message ID. It does not tell whether the ID was
// used within ExchangeLifetime (see ErrMessageIDsInUse).
func (cc *Conn) GetMessageID() int32 {
	cc.advanceMessageIDSeed()
	return int32(cc.messageIDs.Next(time.Now()))
}

func (cc *Conn) advanceMessageIDSeed() {
	if !cc.sharedMessageID {
		// Advance the seed used by independently created connections.
		message.GetMID()
	}
}

// setUnusedMessageID gives msg, which starts an exchange, the next message ID.
// It fails when that ID was used within ExchangeLifetime: the peer would take
// msg for a duplicate (RFC 7252 sections 4.4 and 4.5).
//
// A reply gets its ID from GetMessageID instead. It is lost at worst if the peer
// takes it for a duplicate, as it would be if it was not sent. So does a ping, see
// AsyncPing.
func (cc *Conn) setUnusedMessageID(msg *pool.Message) error {
	id, ok := cc.messageIDs.NextUnused(time.Now(), cc.messageIDLifetime)
	if !ok {
		return &client.RequestNotSentError{Err: ErrMessageIDsInUse}
	}
	cc.advanceMessageIDSeed()
	msg.SetMessageID(int32(id))
	return nil
}

func (cc *Conn) upsertMessageID(msg *pool.Message) error {
	if message.ValidateMID(msg.MessageID()) {
		return nil
	}
	return cc.setUnusedMessageID(msg)
}

// Close closes connection without waiting for the end of the Run function.
func (cc *Conn) Close() error {
	err := cc.session.Close()
	cc.midHandlerContainer.Range(func(key int32, value *midElement) bool {
		if cc.removeMidHandlerIfCurrent(key, value) {
			value.runCleanup()
			value.ReleaseMessage(cc)
			notifyWaitForAcknowledge(value.waitForAcknowledge, net.ErrClosed)
		}
		return true
	})
	cc.pendingMessagesMutex.Lock()
	clear(cc.pendingMessages)
	cc.pendingMessagesMutex.Unlock()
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
	defer func() {
		// The rest of the response that a block-wise continuation fetches
		// is not delivered by the token once the handler is removed (see
		// blockwise.EndResponseWait).
		blockwise.EndResponseWait(req.Context())
		err = removeHandler(err)
	}()

	err = cc.writeMessage(req)
	if err != nil {
		return nil, fmt.Errorf(errFmtWriteRequest, err)
	}
	cc.receivedMessageReader.TryToReplaceLoop()
	select {
	case <-req.Context().Done():
		return nil, req.Context().Err()
	case <-cc.Context().Done():
		return nil, closedError(req, cc.session.Context().Err())
	case resp := <-respChan:
		return resp, nil
	case <-blockwise.ResponseFailed(req.Context()):
		return nil, blockwise.ResponseError(req.Context())
	}
}

// closedError returns the error of req, a request sent with Do that waits as
// the connection is closed with the reason err. The error that ended its
// transfer before, which may also have closed the connection, takes precedence.
func closedError(req *pool.Message, err error) error {
	if failed := blockwise.ResponseError(req.Context()); failed != nil {
		return failed
	}
	return fmt.Errorf("connection was closed: %w", err)
}

func requestMayHaveBeenSent(err error) bool {
	var notSent *client.RequestNotSentError
	return !errors.As(err, &notSent)
}

// Do sends an coap message and returns an coap response.
//
// An error is returned if by failure to speak COAP (such as a network connectivity problem).
// Any status code doesn't cause an error.
//
// Caller is responsible to release request and response.
func (cc *Conn) do(req *pool.Message) (*pool.Message, error) {
	defer keepControlMessage(req)()
	if cc.oscoreOuterBlockwiseErr != nil {
		return nil, cc.oscoreOuterBlockwiseErr
	}
	if cc.qConfigErr != nil {
		return nil, cc.qConfigErr
	}
	hasQOption := req.HasOption(message.QBlock1) || req.HasOption(message.QBlock2)
	if hasQOption && !cc.qBlockAllowed() {
		return nil, blockwise.ErrQBlockDisabled
	}
	if hasQOption && (req.HasOption(message.Block1) || req.HasOption(message.Block2)) {
		return nil, blockwise.ErrInvalidOptionBlock1
	}
	if hasQOption {
		return cc.doInternal(req)
	}
	if cc.blockWise == nil {
		return cc.doInternal(req)
	}
	useQ, selectErr := cc.selectQBlock(req)
	if selectErr != nil {
		return nil, selectErr
	}
	if useQ {
		return cc.doQBlock(req)
	}
	if cc.oscoreOuterBlockwise {
		return cc.doOuterBlockwise(req)
	}
	return cc.doBlockwise(req)
}

func (cc *Conn) doOuterBlockwise(req *pool.Message) (*pool.Message, error) {
	wireReq, finish, err := cc.protectOutgoingRequest(req)
	if err != nil {
		return nil, err
	}
	err = cc.checkOuterBlockwisePayloadSize(wireReq)
	if err != nil {
		if finish != nil {
			finish(false)
		}
		return nil, err
	}
	wireReq.SetContext(context.WithValue(wireReq.Context(), oscoreOuterBlockwiseContextKey{}, true))
	sent := false
	if finish != nil {
		defer func() { finish(sent) }()
	}
	resp, blockwiseErr := cc.blockWise.Do(wireReq, cc.blockwiseSZX, cc.session.MaxMessageSize(), cc.peerEndpoint(), func(bwReq *pool.Message) (*pool.Message, error) {
		if bwReq.Options().HasOption(message.Block1) || bwReq.Options().HasOption(message.Block2) {
			if errID := cc.setUnusedMessageID(bwReq); errID != nil {
				return nil, errID
			}
		}
		response, requestErr := cc.doInternal(bwReq)
		sent = sent || requestMayHaveBeenSent(requestErr)
		return response, requestErr
	})
	if blockwiseErr != nil {
		return nil, blockwiseErr
	}
	if cc.oscoreProcessor != nil && !isOSCOREResponseDecided(resp) {
		if err = cc.unprotectIncomingResponse(resp); err != nil {
			cc.ReleaseMessage(resp)
			return nil, fmt.Errorf("cannot unprotect reassembled OSCORE response: %w", err)
		}
	}
	if plaintextResponseOf(resp).Plaintext() {
		// The request was protected.
		cc.ReleaseMessage(resp)
		return nil, fmt.Errorf("%w: plaintext response to a protected request", oscore.ErrOSCORERequired)
	}
	return resp, nil
}

func (cc *Conn) doBlockwise(req *pool.Message) (*pool.Message, error) {
	resp, err := cc.blockWise.Do(req, cc.blockwiseSZX, cc.session.MaxMessageSize(), cc.peerEndpoint(), func(bwReq *pool.Message) (*pool.Message, error) {
		if bwReq.Options().HasOption(message.Block1) || bwReq.Options().HasOption(message.Block2) {
			if errID := cc.setUnusedMessageID(bwReq); errID != nil {
				return nil, errID
			}
		}
		return cc.doInternal(bwReq)
	})
	if err != nil {
		return nil, err
	}
	return resp, nil
}

func (cc *Conn) qBlockCapability(request *pool.Message) (bool, error) {
	ctx := request.Context()
	routeKey, originOptions := qBlockOrigin(request.Options())
	for {
		cc.qProbeMu.Lock()
		if cc.qProbeRoute == routeKey && time.Now().Before(cc.qProbeExpires) {
			supported := cc.qProbeSupported
			cc.qProbeMu.Unlock()
			return supported, nil
		}
		if cc.qProbeRoute == routeKey && time.Now().Before(cc.qProbeRetry) {
			cc.qProbeMu.Unlock()
			return false, nil
		}
		wait, result := cc.qProbeWait, cc.qProbeResult
		if wait == nil {
			wait = make(chan struct{})
			result = &qCapabilityResult{route: routeKey}
			cc.qProbeWait, cc.qProbeResult = wait, result
			cc.qProbeRoute = routeKey
			cc.qProbeExpires, cc.qProbeRetry = time.Time{}, time.Time{}
			// A caller does not own the lifetime of the shared probe.
			go cc.runQBlockProbe(originOptions, result, wait)
		}
		cc.qProbeMu.Unlock()
		if err := cc.waitQBlockCapability(ctx, wait); err != nil {
			return false, err
		}
		if result.route != routeKey {
			continue
		}
		return result.supported, result.err
	}
}

func (cc *Conn) runQBlockProbe(originOptions message.Options, result *qCapabilityResult, wait chan struct{}) {
	supported, err := cc.probeQBlock(cc.Context(), originOptions)
	cc.qProbeMu.Lock()
	cc.qProbeSupported = supported
	result.supported, result.err = supported, err
	if err == nil {
		cc.qProbeExpires = time.Now().Add(10 * time.Minute)
	} else {
		cc.qProbeRetry = time.Now().Add(time.Second)
	}
	cc.qProbeWait = nil
	close(wait)
	cc.qProbeMu.Unlock()
}

func (cc *Conn) waitQBlockCapability(ctx context.Context, wait <-chan struct{}) error {
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-cc.Context().Done():
		return cc.Context().Err()
	case <-wait:
		return nil
	}
}

func (cc *Conn) probeQBlock(ctx context.Context, originOptions message.Options) (bool, error) {
	probeCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	req := cc.AcquireMessage(probeCtx)
	defer cc.ReleaseMessage(req)
	req.SetCode(codes.GET)
	req.SetType(message.Confirmable)
	token, err := message.GetToken()
	if err != nil {
		return false, err
	}
	req.SetToken(token)
	req.ResetOptionsTo(originOptions)
	if pathErr := req.SetPath("/.well-known/core"); pathErr != nil {
		return false, pathErr
	}
	option, err := blockwise.EncodeQBlockOption(blockwise.SZX16, 0, false)
	if err != nil {
		return false, err
	}
	req.SetOptionUint32(message.QBlock2, option)
	response, err := cc.doInternal(req)
	if err != nil {
		return false, err
	}
	defer cc.ReleaseMessage(response)
	if response.Code() == codes.BadOption {
		if len(originOptions) != 0 && !qProbeBadOptionRelevant(response) {
			return false, blockwise.ErrQBlockUnsupported
		}
		return false, nil
	}
	if response.Code() < codes.Created || response.Code() >= codes.BadRequest {
		return false, blockwise.ErrQBlockUnsupported
	}
	if qOptionCount(response, message.QBlock2) != 1 {
		return false, blockwise.ErrQBlockUnsupported
	}
	responseOption, err := response.GetOptionUint32(message.QBlock2)
	if err != nil {
		return false, blockwise.ErrQBlockUnsupported
	}
	szx, num, _, err := blockwise.DecodeQBlockOption(responseOption)
	if err != nil || szx != blockwise.SZX16 || num != 0 {
		return false, blockwise.ErrQBlockUnsupported
	}
	return true, nil
}

func qProbeBadOptionRelevant(response *pool.Message) bool {
	diagnostic, err := response.ReadBody()
	if err != nil {
		return false
	}
	text := strings.ToLower(string(diagnostic))
	if strings.Contains(text, "q-block2") {
		return true
	}
	// A size-bounded diagnostic may carry only the option numbers.
	if !strings.Contains(text, "option") && !isBareOptionList(text) {
		return false
	}
	for _, number := range strings.FieldsFunc(text, func(r rune) bool { return r < '0' || r > '9' }) {
		if number == "31" {
			return true
		}
	}
	return false
}

// isBareOptionList reports whether text is a comma-separated list of option
// numbers, optionally ending with the ",..." truncation marker.
func isBareOptionList(text string) bool {
	text = strings.TrimSuffix(text, ",...")
	if text == "" {
		return false
	}
	for _, number := range strings.Split(text, ",") {
		if number == "" || strings.Trim(number, "0123456789") != "" {
			return false
		}
	}
	return true
}

func qOptionCount(msg *pool.Message, id message.OptionID) int {
	count := 0
	for _, option := range msg.Options() {
		if option.ID == id {
			count++
		}
	}
	return count
}

// DoObserve subscribes for every change with request.
func (cc *Conn) doObserve(req *pool.Message, observeFunc func(req *pool.Message)) (client.Observation, error) {
	if cc.qConfigErr != nil {
		return nil, cc.qConfigErr
	}
	useQ, err := cc.selectQBlock(req)
	if err != nil {
		return nil, err
	}
	if !useQ {
		return cc.observeManaged(req, func() (client.Observation, error) {
			return observationOrNil(cc.observationHandler.NewObservation(req, observeFunc))
		})
	}
	// Reject a body Q-Block1 would not send before the observation copies it.
	if err = checkQBlockRequestBodySize(req); err != nil {
		return nil, err
	}
	// Cancel repeats the registration as the caller made it, without the
	// Q-Block2 option and the Request-Tag that Q-Block adds.
	return cc.observeManaged(req, func() (client.Observation, error) {
		return observationOrNil(cc.observationHandler.NewObservationWithPrepare(req, cc.prepareQObservation, observeFunc))
	})
}

// observationOrNil returns a nil interface, not a typed nil, when the
// observation was not created.
func observationOrNil(obs *observation.Observation[*Conn], err error) (client.Observation, error) {
	if err != nil {
		return nil, err
	}
	return obs, nil
}

func (cc *Conn) releaseOutstandingInteraction() {
	cc.numOutstandingInteraction.Release(1)
}

func (cc *Conn) acquireOutstandingInteraction(ctx context.Context) error {
	nStart := cc.Transmission().nStart.Load()
	if nStart == 0 {
		return fmt.Errorf("invalid NStart value %v", nStart)
	}
	n := math.MaxInt64 - int64(cc.Transmission().nStart.Load()) + 1
	if err := ctx.Err(); err != nil {
		return err
	}
	if !cc.numOutstandingInteraction.TryAcquire(n) {
		// The ACK that ends an outstanding interaction (RFC 7252 §4.7) is
		// handled by the receive path, but that path blocks while the queue
		// of received messages is full. A handler or callback that waits here
		// on the reader would keep the queue full, so hand the reader over.
		// A server connection does not block: it drops the datagram when the
		// queue is full, and the interaction recovers by retransmission.
		afterWait := cc.handOffBeforeWait()
		err := cc.numOutstandingInteraction.Acquire(ctx, n)
		afterWait()
		if err != nil {
			return err
		}
	}
	cc.numOutstandingInteraction.Release(n - 1)
	return nil
}

func notifyWaitForAcknowledge(waitForAcknowledge chan error, err error) {
	if waitForAcknowledge == nil {
		return
	}
	select {
	case waitForAcknowledge <- err:
	default:
	}
}

// waitForAcknowledge waits for the ACK of req, which waitForResponseChan tells,
// until the transfer or the registration that req belongs to ends (see
// registrationEnd).
func (cc *Conn) waitForAcknowledge(registrationEnd context.Context, req *pool.Message, waitForResponseChan chan error) error {
	cc.receivedMessageReader.TryToReplaceLoop()
	select {
	case err := <-waitForResponseChan:
		return err
	case <-req.Context().Done():
		// select chooses randomly among ready cases: an ACK delivered before
		// this goroutine reached the select must win over a later cancellation.
		select {
		case err := <-waitForResponseChan:
			return err
		default:
		}
		if cc.confirmableNotAcknowledged(req, waitForResponseChan) {
			// The last retransmission timed out before the context ended,
			// but the expiration pass has not reported it yet.
			return ErrMessageNotAcknowledged
		}
		return req.Context().Err()
	case <-cc.Context().Done():
		return closedError(req, cc.Context().Err())
	case <-blockwise.ResponseFailed(req.Context()):
		return cc.endedWaitForAcknowledge(req, waitForResponseChan, blockwise.ResponseError(req.Context()))
	case <-registrationEnd.Done():
		return cc.endedWaitForAcknowledge(req, waitForResponseChan, context.Cause(registrationEnd))
	}
}

// registrationEnd returns the context that ends the wait for the ACK of req, if
// it registers an observation (see observation.Handler.RegistrationEnd). A
// notification can have Observe 0 as well, with a token that the peer chose. It
// is to be called before req is sent: once it is answered, a registration of
// another request may take its token.
func (cc *Conn) registrationEnd(req *pool.Message) context.Context {
	if observe, err := req.Observe(); err != nil || observe != 0 || !isRequestClassCode(req.Code()) {
		return context.Background()
	}
	return cc.observationHandler.RegistrationEnd(req.Token())
}

// transferEndedError is the error of a message that the peer has not
// acknowledged as err ended the transfer it belongs to: the message itself did
// not fail.
type transferEndedError struct {
	err error
}

func (e *transferEndedError) Error() string {
	return e.err.Error()
}

func (e *transferEndedError) Unwrap() error {
	return e.err
}

// endedWaitForAcknowledge returns the result of waitForAcknowledge once the
// transfer of req ended with transferErr. While the exchange of req is registered, only the
// transfer ended: a rejected separate response ends the request even when its
// ACK was lost (RFC 7252 section 5.2.2). Otherwise its ACK or its failure,
// which may have ended the transfer, is about to be told.
func (cc *Conn) endedWaitForAcknowledge(req *pool.Message, waitForResponseChan chan error, transferErr error) error {
	if element, ok := cc.midHandlerContainer.Load(req.MessageID()); ok && element.waitForAcknowledge == waitForResponseChan {
		return &transferEndedError{err: transferErr}
	}
	select {
	case err := <-waitForResponseChan:
		return err
	case <-cc.Context().Done():
		return closedError(req, cc.Context().Err())
	}
}

// confirmableNotAcknowledged reports whether the exchange of req, still
// registered with waitForResponseChan, got no ACK after its last
// retransmission before its context ended (midElement.notAcknowledged): the
// last ACK timeout must have passed by now and not after the context
// deadline, if there is one. This holds for a canceled context too, which
// has no time of its own, so an exchange whose last ACK timeout passed
// before the cancellation is reported as not acknowledged rather than
// canceled (RFC 7641 Section 4.5.2). For a cancellation the reference is the
// time it is observed here, not when it happened: if the last ACK timeout
// passes between the two (only the waiter's wake-up latency, against ACK
// timeouts of seconds), the exchange is reported as not acknowledged.
func (cc *Conn) confirmableNotAcknowledged(req *pool.Message, waitForResponseChan chan error) bool {
	if req.Type() != message.Confirmable {
		return false
	}
	element, ok := cc.midHandlerContainer.Load(req.MessageID())
	if !ok || element.waitForAcknowledge != waitForResponseChan {
		return false
	}
	return element.notAcknowledged(time.Now(), cc.transmission.maxRetransmit.Load())
}

// registerConfirmableMessage stores the message ID handler for a confirmable
// req and returns it with the functions that undo the registration.
func (cc *Conn) registerConfirmableMessage(req *pool.Message, handler HandlerFunc, waitForAcknowledge chan error, midCleanup func()) (*midElement, fn.FuncList, error) {
	var closeFns fn.FuncList
	messageID := req.MessageID()
	msg := cc.AcquireMessage(req.Context())
	if err := req.Clone(msg); err != nil {
		cc.ReleaseMessage(msg)
		return nil, nil, fmt.Errorf("cannot clone message: %w", err)
	}
	if req.Code() >= codes.GET && req.Code() < 32 || req.HasOption(message.QBlock1) || req.HasOption(message.QBlock2) {
		if err := cc.acquireOutstandingInteraction(req.Context()); err != nil {
			cc.ReleaseMessage(msg)
			return nil, nil, err
		}
		closeFns = append(closeFns, func() {
			cc.releaseOutstandingInteraction()
		})
	}
	deadline, _ := req.Context().Deadline()
	created := time.Now()
	element := &midElement{
		handler:            handler,
		created:            created,
		start:              created,
		deadline:           deadline,
		acknowledgeTimeout: cc.transmission.nextAcknowledgeTimeout(),
		waitForAcknowledge: waitForAcknowledge,
		// The first transmission is in progress.
		retransmitting: true,
		private: struct {
			sync.Mutex
			msg *pool.Message
		}{msg: msg},
	}
	if _, loaded := cc.midHandlerContainer.LoadOrStore(messageID, element); loaded {
		closeFns.Execute()
		return nil, nil, fmt.Errorf("cannot insert mid(%v) handler: %w", messageID, coapErrors.ErrKeyAlreadyExists)
	}
	if midCleanup != nil {
		closeFns = append(closeFns, midCleanup)
	}
	closeFns = append(closeFns, func() {
		cc.removeMidHandlerIfCurrent(messageID, element)
	})
	return element, closeFns, nil
}

// prepareWriteMessage registers req for its acknowledgement and returns the
// function that removes it again and the function to call once the write of
// its first transmission has ended, with or without a transient error. Until
// then, expiration checks do not retransmit it; the first ACK timeout counts
// from then (RFC 7252 §4.2), so a write that blocks does not shorten it.
func (cc *Conn) prepareWriteMessage(req *pool.Message, handler HandlerFunc, waitForAcknowledge chan error, midCleanup func()) (func(), func(), error) {
	var closeFns fn.FuncList
	var element *midElement

	// Only confirmable messages ever match an message ID
	switch req.Type() {
	case message.Confirmable:
		var err error
		element, closeFns, err = cc.registerConfirmableMessage(req, handler, waitForAcknowledge, midCleanup)
		if err != nil {
			return nil, nil, err
		}
	case message.NonConfirmable:
		/* TODO need to acquireOutstandingInteraction
		if req.Code() >= codes.GET && req.Code() <= codes.DELETE {
		}
		*/
	}
	executeCloseFns := closeFns.ToFunction()
	var closeOnce sync.Once
	closeFn := func() {
		closeOnce.Do(executeCloseFns)
	}
	firstWriteEnded := func() {}
	if element != nil {
		element.setCleanup(closeFn)
		messageID := req.MessageID()
		firstWriteEnded = func() {
			element.firstTransmissionWritten(time.Now())
			cc.scheduleRetransmission(messageID, element)
		}
	}
	return closeFn, firstWriteEnded, nil
}

// writeMessageAsync writes req without waiting for its acknowledgement. A
// confirmable message stays in the retransmission queue until it is
// acknowledged or reset, or its retransmission ends (RFC 7252 §4.2).
func (cc *Conn) writeMessageAsync(req *pool.Message) error {
	return cc.writeMessageAsyncWithCleanup(req, nil)
}

func (cc *Conn) writeMessageAsyncWithCleanup(req *pool.Message, midCleanup func()) error {
	cleanupTransferred := false
	defer func() {
		if midCleanup != nil && !cleanupTransferred {
			midCleanup()
		}
	}()
	req.UpsertType(message.Confirmable)
	if err := cc.upsertMessageID(req); err != nil {
		return err
	}
	midCleanup, forgetUnsentQNotification, err := cc.rememberAsyncQNotification(req, midCleanup)
	if err != nil {
		return &client.RequestNotSentError{Err: err}
	}
	sent := false
	defer func() {
		if !sent {
			forgetUnsentQNotification()
		}
	}()
	wireReq, releaseWireReq, notSent, err := cc.protectOutgoingMessage(req)
	if err != nil {
		return &client.RequestNotSentError{Err: err}
	}
	if releaseWireReq != nil {
		defer func() { releaseWireReq(sent) }()
	}
	sent, err = cc.writeProtectedMessageAsync(wireReq, midCleanup, &cleanupTransferred)
	return restoreIfNotSent(notSent, err)
}

// restoreIfNotSent calls notSent, the function protectOutgoingMessage returned
// for a response, when err, an error wrapping client.RequestNotSentError,
// tells that the response was certainly not sent: it failed before it was
// registered for its acknowledgement, or before its first transmission was
// written, which no retransmission precedes. Any other failed write may have
// sent it, as may one left to retransmission, which counts as a lost datagram
// (see leaveToRetransmission).
//
// It returns err, which also wraps oscore.ErrOSCORERequired when the exchange of
// the response has ended although the response was not sent.
func restoreIfNotSent(notSent func() bool, err error) error {
	if notSent != nil && err != nil && !requestMayHaveBeenSent(err) && notSent() {
		return errNotSentAndEnded(err)
	}
	return err
}

// writeProtectedMessageAsync registers and writes the protected wireReq and
// reports whether it was sent. It sets cleanupTransferred, as soon as that is
// so, when the exchange of wireReq has taken over midCleanup. Only the
// exchange of a confirmable message takes it over; a non-confirmable message
// has none (RFC 7252 section 4.3), so the caller runs its cleanup once the
// write has ended.
func (cc *Conn) writeProtectedMessageAsync(wireReq *pool.Message, midCleanup func(), cleanupTransferred *bool) (bool, error) {
	ctx := wireReq.Context()
	closeFn, firstWriteEnded, err := cc.prepareWriteMessage(wireReq, func(_ *responsewriter.ResponseWriter[*Conn], response *pool.Message) {
		if response.Type() == message.Reset {
			// As for a request that waits for its acknowledgement: the peer
			// does not answer the request for the next block of a transfer.
			errReset := fmt.Errorf(errFmtWriteRequest, ErrMessageReset)
			blockwise.EndContinuation(ctx, errReset)
			if _, continues := blockwise.ContinuationOf(ctx); continues {
				// As in writeHandlerResponseForCode.
				cc.errors(errReset)
			}
		}
	}, nil, midCleanup)
	if err != nil {
		return false, &client.RequestNotSentError{Err: err}
	}
	*cleanupTransferred = midCleanup != nil && wireReq.Type() == message.Confirmable
	sent := false
	defer func() {
		// Also on a panic, so that the exchange is not left registered.
		if !sent {
			closeFn()
		}
	}()
	if err := cc.writeFirstTransmission(wireReq); err != nil {
		return false, err
	}
	firstWriteEnded()
	sent = true
	return true, nil
}

// rememberAsyncQNotification remembers req if it is a Q-Block notification.
// The record of a confirmable notification lives as long as its exchange, so
// it is joined to midCleanup, which runs when the exchange ends or is not
// started. The record of a non-confirmable one is forgotten by the returned
// function if req is not sent.
func (cc *Conn) rememberAsyncQNotification(req *pool.Message, midCleanup func()) (func(), func(), error) {
	forgetQNotification, err := cc.rememberQNotification(req)
	if err != nil {
		return midCleanup, nil, err
	}
	if req.Type() == message.Confirmable {
		return joinCleanup(midCleanup, forgetQNotification), func() {
			// forgotten by midCleanup
		}, nil
	}
	return midCleanup, forgetQNotification, nil
}

// writeFirstTransmission writes the first transmission of req. A failed
// write of a confirmable message that is left to retransmission (see
// leaveToRetransmission) counts as sent.
func (cc *Conn) writeFirstTransmission(req *pool.Message) error {
	// It is authorized, e.g. protected by OSCORE: a continuation may read
	// the rest of its Block-wise transfer from now on.
	if err := responseadmission.Admit(req.Context()); err != nil && req.HasOption(message.OSCORE) {
		return &client.RequestNotSentError{Err: err}
	}
	err := cc.writeSessionMessage(req)
	if err == nil || req.Type() == message.Confirmable && cc.leaveToRetransmission(req, err) {
		return nil
	}
	return fmt.Errorf(errFmtWriteRequest, err)
}

// writeSessionMessage writes a transmission of msg, a message of an exchange.
// While it writes, a cancel bound to the end of that exchange (see
// writecontext.WithHeldCancel) does not interrupt the write, which may have
// already sent msg.
func (cc *Conn) writeSessionMessage(msg *pool.Message) error {
	defer writecontext.HoldCancel(msg.Context())()
	return cc.session.WriteMessage(msg)
}

// joinCleanup returns a function that calls first, if any, and then second.
func joinCleanup(first, second func()) func() {
	if first == nil {
		return second
	}
	return func() {
		first()
		second()
	}
}

// leaveToRetransmission reports whether the failed first transmission of a
// confirmable message is left to retransmission. A transient local send
// error, or a peer-unreachable error that the write retry did not clear (see
// coapNet.IsLostDatagramError), is the same as a lost datagram (RFC 7252
// §4.2), so the message counts
// as sent: it is sent again after ACK_TIMEOUT, and the exchange fails only
// after MAX_RETRANSMIT, as for a loss. A retransmission that fails the same
// way also counts as sent (see retransmitMidHandler), so the back-off is that
// of a loss throughout. The error is reported to Errors.
func (cc *Conn) leaveToRetransmission(msg *pool.Message, err error) bool {
	if !coapNet.IsLostDatagramError(err) {
		return false
	}
	cc.errors(fmt.Errorf(errFmtWrite(msg), err))
	return true
}

// errFmtWrite returns the format of a write error of msg: a request, or a
// response such as a confirmable notification.
func errFmtWrite(msg *pool.Message) string {
	if isRequestClassCode(msg.Code()) {
		return errFmtWriteRequest
	}
	return errFmtWriteResponse
}

func (cc *Conn) writeMessage(req *pool.Message) error {
	req.UpsertType(message.Confirmable)
	if err := cc.upsertMessageID(req); err != nil {
		return err
	}
	cc.upsertControlInformation(req)

	if req.Type() != message.Confirmable {
		return cc.writeMessageAsync(req)
	}
	registrationEnd := cc.registrationEnd(req)
	respChan := make(chan error, 1)
	forgetQNotification, err := cc.rememberQNotification(req)
	if err != nil {
		return &client.RequestNotSentError{Err: err}
	}
	// The exchange ends when this returns, unless the notification is not
	// sent at all; either way its record is no longer needed.
	defer forgetQNotification()
	wireReq, releaseWireReq, notSent, err := cc.protectOutgoingMessage(req)
	if err != nil {
		return &client.RequestNotSentError{Err: err}
	}
	sent := false
	if releaseWireReq != nil {
		defer func() { releaseWireReq(sent) }()
	}
	closeFn, firstWriteEnded, err := cc.prepareWriteMessage(wireReq, func(_ *responsewriter.ResponseWriter[*Conn], response *pool.Message) {
		var responseErr error
		if response.Type() == message.Reset {
			// RFC 7252 section 4.2: a Reset cancels the transmission and the application
			// is informed of failure. For a notification it also tells the server that the
			// peer is no longer an observer (RFC 7641 section 4.5).
			responseErr = ErrMessageReset
		}
		notifyWaitForAcknowledge(respChan, responseErr)
	}, respChan, nil)
	if err != nil {
		return restoreIfNotSent(notSent, &client.RequestNotSentError{Err: err})
	}
	defer closeFn()
	if err := cc.writeFirstTransmission(wireReq); err != nil {
		// It is not retransmitted before its first write has ended, and no
		// longer once this returns.
		return restoreIfNotSent(notSent, err)
	}
	firstWriteEnded()
	sent = true
	if err := cc.waitForAcknowledge(registrationEnd, req, respChan); err != nil {
		// Also when a retransmission was not sent: the first transmission was.
		return fmt.Errorf(errFmtWriteRequest, requestnotsent.MaybeSent(err))
	}
	return nil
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
// The body of a response may be reused or closed once WriteMessage returned:
// when it is sent in blocks, a copy of it is kept for the next ones.
//
// WriteMessage of a Q-Block2 notification does not wait for the payloads after
// the first: they may still be sent once it returned, also when the context of
// req has ended by then. Config.Errors gets the error of one that fails, unless
// the notification was replaced or dropped before the failure was noticed.
//
// The error of a response, such as a notification, tells whether it was sent and
// whether to write it again: see the table in docs/oscore/oscore.md. One wrapping
// client.RequestNotSentError was not sent and may be written again, unless it
// also wraps oscore.ErrOSCORERequired.
//
// With OSCORE a response is protected in a copy: req stays as it is, and may be
// changed and written again, e.g. for the next notification. A response that has
// the OSCORE option already is refused, as nothing tells that it is protected.
//
// Write a response with the context of the request it answers, and a
// notification with that of the registration of its observer, without its
// cancellation (context.WithoutCancel). With OSCORE this is required: it does not
// protect the token, so the token alone does not tell which registration a
// notification is for. A response without that context is not sent once its token
// was used by requests of different clients or for different resources.
func (cc *Conn) WriteMessage(req *pool.Message) error {
	defer keepControlMessage(req)()
	if codes.IsRequestClassCode(req.Code()) {
		if err := limitparallelrequests.ValidateTokenlessObserve(req); err != nil {
			return err
		}
	}
	if cc.isOSCOREResponse(req) && req.HasOption(message.OSCORE) {
		return &client.RequestNotSentError{Err: oscore.ErrNestedOSCOREOption}
	}
	if cc.oscoreOuterBlockwiseErr != nil {
		return cc.oscoreOuterBlockwiseErr
	}
	if cc.qConfigErr != nil {
		return cc.qConfigErr
	}
	if handled, err := cc.writeQBlockMessage(req); handled {
		return err
	}
	if cc.blockWise == nil {
		if cc.isOSCOREResponse(req) {
			return cc.writeResponseCopy(req)
		}
		return cc.writeMessage(req)
	}
	if cc.shouldUseOuterBlockwise(req) {
		return cc.writeOuterBlockwise(req)
	}
	return cc.writeBlockwise(req)
}

// writeResponseCopy writes a copy of resp, a response of the application, with
// OSCORE enabled (see responsecopy). The recipient is decided before the body
// is read: another client may register an observation with the token meanwhile.
// The request in the context of resp stays: a response with a Q-Block option set
// by the application is protected for it (see protectContextQBlockResponse).
func (cc *Conn) writeResponseCopy(resp *pool.Message) error {
	if ctx := resp.Context(); ctx != nil {
		defer resp.SetContext(ctx)
		// A refusal is kept in the context, and returned as resp is protected.
		_, _ = cc.decideRecipient(resp)
	}
	return responsecopy.Write(cc, resp, cc.writeMessage)
}

// isOSCOREResponse reports whether msg is a response on a connection with
// OSCORE enabled.
func (cc *Conn) isOSCOREResponse(msg *pool.Message) bool {
	return cc.oscoreProcessor != nil && codes.IsResponseClassCode(msg.Code())
}

func (cc *Conn) writeQBlockMessage(req *pool.Message) (bool, error) {
	if handled, err := cc.writeQBlockFetchObserve(req); handled {
		return true, err
	}
	if !req.HasOption(message.QBlock1) && !req.HasOption(message.QBlock2) {
		return false, nil
	}
	if !cc.qBlockAllowed() {
		return true, blockwise.ErrQBlockDisabled
	}
	if req.HasOption(message.Block1) || req.HasOption(message.Block2) {
		return true, blockwise.ErrInvalidOptionBlock1
	}
	defer cc.withoutOtherRequest(req)()
	if cc.isOSCOREResponse(req) {
		return true, cc.writeResponseCopy(req)
	}
	return true, cc.writeMessage(req)
}

func (cc *Conn) shouldUseOuterBlockwise(req *pool.Message) bool {
	return cc.oscoreOuterBlockwise && codes.IsRequestClassCode(req.Code())
}

func (cc *Conn) checkOuterBlockwisePayloadSize(req *pool.Message) error {
	size, err := req.BodySize()
	if err != nil {
		return fmt.Errorf("cannot determine OSCORE Outer Blockwise payload size: %w", err)
	}
	limit := int64(cc.oscoreOuterBlockwiseMaxReassembledPayloadSize)
	if limit > 0 && size > limit {
		return fmt.Errorf("%w: OSCORE Outer Blockwise payload size %d exceeds configured limit %d",
			blockwise.ErrRequestEntityTooLarge, size, limit)
	}
	return nil
}

func (cc *Conn) writeOuterBlockwise(req *pool.Message) error {
	wireReq, finish, err := cc.protectOutgoingRequest(req)
	if err != nil {
		return err
	}
	err = cc.checkOuterBlockwisePayloadSize(wireReq)
	if err != nil {
		if finish != nil {
			finish(false)
		}
		return err
	}
	wireReq.SetContext(context.WithValue(wireReq.Context(), oscoreOuterBlockwiseContextKey{}, true))
	sent := false
	if finish != nil {
		defer func() { finish(sent) }()
	}
	err = cc.blockWise.WriteMessage(wireReq, cc.blockwiseSZX, cc.session.MaxMessageSize(), cc.peerEndpoint(), func(bwReq *pool.Message) error {
		if bwReq.Options().HasOption(message.Block1) || bwReq.Options().HasOption(message.Block2) {
			if errID := cc.setUnusedMessageID(bwReq); errID != nil {
				return errID
			}
		}
		writeErr := cc.writeMessage(bwReq)
		sent = sent || requestMayHaveBeenSent(writeErr)
		return writeErr
	})
	return err
}

func (cc *Conn) writeBlockwise(req *pool.Message) error {
	defer cc.withObservationRequestInfo(req)()
	// Before the transfer of the later request could be replaced.
	check := func() error { return cc.checkAnsweredRequest(req) }
	if err := check(); err != nil {
		return err
	}
	// Block-wise checks again once it found what the response supersedes.
	defer responseadmission.Announce(req, check)()
	return cc.blockWise.WriteMessage(req, cc.blockwiseSZX, cc.session.MaxMessageSize(), cc.peerEndpoint(), func(bwReq *pool.Message) error {
		if bwReq.Options().HasOption(message.Block1) || bwReq.Options().HasOption(message.Block2) {
			if errID := cc.setUnusedMessageID(bwReq); errID != nil {
				return errID
			}
		}
		return cc.writeMessage(bwReq)
	})
}

func (cc *Conn) writeQBlockFetchObserve(req *pool.Message) (bool, error) {
	if req.Code() != codes.FETCH || req.Body() == nil || !req.HasOption(message.QBlock2) {
		return false, nil
	}
	observe, err := req.Observe()
	if err != nil || observe != 0 {
		return false, nil
	}
	if !cc.qBlockAllowed() {
		return true, blockwise.ErrQBlockDisabled
	}
	szx, err := cc.qBlockRequestSZX(req)
	if err != nil {
		return true, err
	}
	response, err := cc.blockWise.DoQBlock1(req, szx, qBlockMaxRequestBodySize, cc.doInternal)
	if err != nil {
		return true, err
	}
	// The callback may take the response over with Hijack.
	generation := response.Generation()
	defer cc.messagePool.ReleaseMessageIfNotHijacked(response, generation)
	var active bool
	if !cc.runReceivedMessageHandler(func() { active = cc.observationHandler.HandleNotification(response) }) {
		return true, fmt.Errorf("cannot handle Q-Block FETCH Observe response: %w", net.ErrClosed)
	}
	if !active {
		return true, errors.New("Q-Block FETCH Observe response has no active observation")
	}
	return true, nil
}

// Context returns the client's context.
//
// If connections was closed context is cancelled.
func (cc *Conn) Context() context.Context {
	// The application may supply its own Session, whose context connctx.New
	// did not create.
	return connctx.WithoutMessageValues(cc.session.Context())
}

// AsyncPing sends ping and receivedPong will be called when pong arrives. It returns cancellation of ping operation.
func (cc *Conn) AsyncPing(receivedPong func()) (func(), error) {
	req := cc.AcquireMessage(cc.Context())
	defer cc.ReleaseMessage(req)
	req.SetType(message.Confirmable)
	req.SetCode(codes.Empty)
	// Also when the ID was used recently: the peer answers a repeated ping with a
	// Reset as well (RFC 7252 section 4.2), and a ping that is not sent would count
	// as lost and could close a healthy connection.
	mid := cc.GetMessageID()
	req.SetMessageID(mid)
	// Keepalive pings must reuse the original destination IP as the packet source
	// (e.g. Fly.io public IP), same as regular request/response writes.
	cc.upsertControlInformation(req)
	retained := cc.AcquireMessage(req.Context())
	if err := req.Clone(retained); err != nil {
		cc.ReleaseMessage(retained)
		return nil, fmt.Errorf("cannot clone ping: %w", err)
	}
	created := time.Now()
	element := &midElement{
		handler: func(_ *responsewriter.ResponseWriter[*Conn], r *pool.Message) {
			if r.Type() == message.Reset || r.Type() == message.Acknowledgement {
				// The callback runs on the read path; shutdown waits for it.
				cc.runReceivedMessageHandler(receivedPong)
			}
		},
		created:            created,
		start:              created,
		deadline:           time.Time{}, // no deadline
		acknowledgeTimeout: cc.transmission.nextAcknowledgeTimeout(),
		private: struct {
			sync.Mutex
			msg *pool.Message
		}{msg: retained},
	}
	if _, loaded := cc.midHandlerContainer.LoadOrStore(mid, element); loaded {
		element.ReleaseMessage(cc)
		return nil, fmt.Errorf("cannot insert mid(%v) handler: %w", mid, coapErrors.ErrKeyAlreadyExists)
	}
	removeMidHandler := func() {
		if cc.removeMidHandlerIfCurrent(mid, element) {
			element.ReleaseMessage(cc)
		}
	}
	if err := cc.session.WriteMessage(req); err != nil {
		removeMidHandler()
		return nil, fmt.Errorf(errFmtWriteRequest, err)
	}
	cc.scheduleRetransmission(mid, element)
	return removeMidHandler, nil
}

// Ping sends a PING and waits for PONG. Called from a handler, it first hands
// the received message queue to a new loop, so messages that the peer sends
// while it waits cannot fill the queue and stall the shared UDP reader, which
// also reads the pong. Called elsewhere while a handler runs, it does the same,
// so later messages of the connection are handled alongside that handler.
func (cc *Conn) Ping(ctx context.Context) error {
	cc.receivedMessageReader.TryToReplaceLoop()
	return cc.Client.Ping(ctx)
}

// Run reads and process requests from a connection, until the connection is closed.
func (cc *Conn) Run() error {
	return cc.session.Run(cc)
}

// AddOnClose calls f when connection processing ends. If close callbacks have
// already run, f is called immediately. For UDP server connections, callbacks
// registered before shutdown run asynchronously, after active handlers have
// returned, so they cannot block the server's shared read and periodic loops; a
// new connection for the same peer may be created before they finish.
func (cc *Conn) AddOnClose(f EventFunc) {
	cc.session.AddOnClose(f)
}

func (cc *Conn) RemoteAddr() net.Addr {
	return cc.session.RemoteAddr()
}

func (cc *Conn) LocalAddr() net.Addr {
	return cc.session.LocalAddr()
}

func (cc *Conn) sendPong(w *responsewriter.ResponseWriter[*Conn], r *pool.Message) {
	if err := w.SetResponse(codes.Empty, message.TextPlain, nil); err != nil {
		cc.errors(fmt.Errorf("cannot send pong response: %w", err))
	}
	if r.Type() == message.Confirmable {
		// RFC 7252 §4.2: An Empty Confirmable message (CoAP Ping) is rejected
		// with a matching Reset message.
		w.Message().SetType(message.Reset)
		w.Message().SetMessageID(r.MessageID())
	} else {
		if w.Message().Type() != message.Reset {
			w.Message().SetType(message.NonConfirmable)
		}
		w.Message().SetMessageID(cc.GetMessageID())
	}
}

func (cc *Conn) handle(w *responsewriter.ResponseWriter[*Conn], m *pool.Message) bool {
	setReplyProtected(m.Context())
	cc.markResponseProtection(m)
	cc.forgetQNotificationsOnObserveRequest(m)
	if m.IsSeparateMessage() {
		// msg was processed by token handler - just drop it.
		return true
	}
	refusal := cc.markUnverifiedOSCOREResponse(m)
	if errors.Is(refusal, errPlaintextResponseInBlocks) || errors.Is(refusal, errUnexpectedPlaintextResponse) {
		// It is no block of a transfer of the connection. Block-wise would drop
		// one with code 2.31 without reporting it. One refused as its token
		// requires a protected response may be of an upload in Outer Block-wise,
		// which is answered without protection.
		return cc.handleResponse(w, m)
	}
	if plaintextResponseOf(m).Plaintext() {
		// Its token may be that of a protected request, whose block-wise
		// transfer must not take it.
		return cc.handlePlaintextResponse(w, m)
	}
	if refusal == nil && (cc.routeQBlockResponse(m) || cc.startQBlockNotification(m)) {
		return true
	}
	if probeSZX, ok := cc.qDiscoveryRequestSZX(m); ok && cc.qBlockAllowed() {
		cc.handleQDiscovery(w, probeSZX)
		return false
	}
	var responseHandled bool
	if handled, blockwiseResponseHandled := cc.handleBlockwise(w, m, func(w *responsewriter.ResponseWriter[*Conn], m *pool.Message) {
		receivedcontext.Adopt(m)
		responseHandled = cc.handleResponse(w, m)
		discardEmptyResponseBody(w)
	}); handled {
		return responseHandled || blockwiseResponseHandled
	}
	return cc.handleResponse(w, m)
}

// handlePlaintextResponse passes m, a plaintext response that was accepted, to
// the UnmatchedResponseHandler, as it was received. No request, observation or
// transfer of the connection takes it: they are all protected.
func (cc *Conn) handlePlaintextResponse(w *responsewriter.ResponseWriter[*Conn], m *pool.Message) bool {
	return cc.handleUnmatchedResponse(w, m, false, false)
}

// isPartOfResponse reports whether m is one block of several of a response, or
// has a block option that is invalid or repeated, or both of them, which RFC
// 9177 does not allow in one message.
func isPartOfResponse(m *pool.Message) bool {
	if m.HasOption(message.Block2) && m.HasOption(message.QBlock2) {
		return true
	}
	for id, decode := range map[message.OptionID]func(uint32) (blockwise.SZX, int64, bool, error){
		message.Block2:  blockwise.DecodeBlockOption,
		message.QBlock2: blockwise.DecodeQBlockOption,
	} {
		first, last, err := m.Options().Find(id)
		if err != nil {
			// There is no such option.
			continue
		}
		if last-first != 1 || !message.VerifyOptLen(id, len(m.Options()[first].Value)) {
			return true
		}
		value, err := m.GetOptionUint32(id)
		if err != nil {
			return true
		}
		// SZX 7 is BERT over TCP, and reserved over UDP (RFC 7959 section 2.2).
		if szx, num, more, err := decode(value); err != nil || szx == blockwise.SZXBERT || num != 0 || more {
			return true
		}
	}
	return false
}

// discardEmptyResponseBody drops the body of a response with code 0.00 that
// a handler set. On UDP and DTLS such a response is sent as an Empty ACK or
// not at all (RFC 7252 §4.1, §4.3; see processPongOrResetResponse), so
// blockwise processing must neither read the body nor split it into blocks:
// a body that cannot be read would turn the answer into an error, and a
// large one would start a Block2 transfer that is never used.
func discardEmptyResponseBody(w *responsewriter.ResponseWriter[*Conn]) {
	if w.Message().IsModified() && w.Message().Code() == codes.Empty && w.Message().Body() != nil {
		w.Message().SetBody(nil)
	}
}

func (cc *Conn) handleQDiscovery(w *responsewriter.ResponseWriter[*Conn], probeSZX blockwise.SZX) {
	const discovery = "</>;rt=\"core\""
	if err := w.SetResponse(codes.Content, message.AppLinkFormat, bytes.NewReader([]byte(discovery))); err != nil {
		cc.errors(fmt.Errorf("cannot set Q-Block discovery response: %w", err))
		return
	}
	option, err := blockwise.EncodeQBlockOption(probeSZX, 0, false)
	if err != nil {
		cc.errors(fmt.Errorf("cannot encode Q-Block discovery response: %w", err))
		return
	}
	w.Message().SetOptionUint32(message.QBlock2, option)
	w.Message().SetOptionUint32(message.Size2, uint32(len(discovery)))
	etag := sha256.Sum256([]byte(discovery))
	w.Message().SetOptionBytes(message.ETag, etag[:8])
}

func (cc *Conn) handleResponse(rw *responsewriter.ResponseWriter[*Conn], rm *pool.Message) bool {
	awaited := cc.awaitsOSCOREVerification(rm)
	if !cc.unprotectIncomingOSCOREResponse(rm) {
		return false
	}
	if awaited && cc.takeVerifiedQBlockResponse(rm) {
		return true
	}
	if codes.IsResponseClassCode(rm.Code()) {
		return cc.handleResponseClass(rw, rm)
	}
	if cc.debug != nil {
		cc.debugf("udp receive: request: code=%v type=%v mid=%d token=%x", rm.Code(), rm.Type(), rm.MessageID(), rm.Token())
	}
	return cc.observationHandler.HandleNotificationOrNext(rw, rm)
}

func (cc *Conn) handleResponseClass(rw *responsewriter.ResponseWriter[*Conn], rm *pool.Message) bool {
	if plaintextResponseOf(rm).Plaintext() {
		return cc.handlePlaintextResponse(rw, rm)
	}
	return cc.handleResponseClassWithRequestHandlers(rw, rm, true, false)
}

func (cc *Conn) handleUnpairedBlock2Response(
	rw *responsewriter.ResponseWriter[*Conn],
	rm *pool.Message,
) bool {
	awaited := cc.awaitsOSCOREVerification(rm)
	if !cc.unprotectIncomingOSCOREResponse(rm) {
		return false
	}
	if awaited && cc.takeVerifiedQBlockResponse(rm) {
		return true
	}
	if !codes.IsResponseClassCode(rm.Code()) {
		return cc.observationHandler.HandleNotificationOrNext(rw, rm)
	}
	if plaintextResponseOf(rm).Plaintext() {
		return cc.handlePlaintextResponse(rw, rm)
	}
	// A Block2 response without a matching tracked request must not be claimed by
	// a request handler alone. Keep peer-validated Observe and explicit unmatched
	// response handling available for notifications and multicast.
	return cc.handleUnmatchedResponse(rw, rm, true, true)
}

func (cc *Conn) handleResponseClassWithRequestHandlers(
	rw *responsewriter.ResponseWriter[*Conn],
	rm *pool.Message,
	allowRequestHandlers, checkObservationPeer bool,
) bool {
	if allowRequestHandlers && cc.handleTokenlessResponse(rw, rm) {
		return true
	}
	if allowRequestHandlers && cc.handleTokenResponse(rw, rm) {
		return true
	}
	return cc.handleUnmatchedResponse(rw, rm, checkObservationPeer, allowRequestHandlers)
}

func (cc *Conn) handleTokenlessResponse(rw *responsewriter.ResponseWriter[*Conn], rm *pool.Message) bool {
	if len(rm.Token()) != 0 {
		return false
	}
	// The rest of the response to a tokenless Do that returned is not
	// delivered to a later tokenless Do.
	h, ok := cc.tokenlessHandler.LoadForResponse(rm, true)
	if !ok {
		return false
	}
	if cc.debug != nil {
		cc.debugf("udp receive: response matched tokenless handler: code=%v type=%v mid=%d", rm.Code(), rm.Type(), rm.MessageID())
	}
	h(rw, rm)
	return true
}

func (cc *Conn) handleTokenResponse(rw *responsewriter.ResponseWriter[*Conn], rm *pool.Message) bool {
	if _, bound := observationinstance.From(rm.Context()); bound {
		// A notification that a block-wise continuation fetched answers
		// no request with its token: only its observation takes it.
		return false
	}
	// A late notification on the token of a deregistration is not its
	// response: it is handled as unmatched.
	h, ok := deregistration.LoadResponseHandler(cc.deregistrations, cc.tokenHandlerContainer, rm, true)
	if !ok {
		return false
	}
	if cc.debug != nil {
		// TestOSCOREUDPUnprotectedResponseWithCollidingTokenIsRejected looks for this
		// line (its text and the token=%x format).
		cc.debugf("udp receive: response matched token handler: code=%v type=%v mid=%d token=%x", rm.Code(), rm.Type(), rm.MessageID(), rm.Token())
	}
	h(rw, rm)
	return true
}

func (cc *Conn) handleUnmatchedResponse(
	rw *responsewriter.ResponseWriter[*Conn],
	rm *pool.Message,
	checkObservationPeer, allowObservation bool,
) bool {
	code, typ, messageID, token := rm.Code(), rm.Type(), rm.MessageID(), rm.Token()
	if cc.debug != nil {
		cc.debugf("udp receive: response observation dispatch: code=%v type=%v mid=%d token=%x", code, typ, messageID, token)
	}
	var matched bool
	if checkObservationPeer {
		matched = cc.observationHandler.HandleNotificationFrom(rm, cc.peerEndpoint())
	} else if allowObservation {
		matched = cc.observationHandler.HandleNotification(rm)
	}
	if cc.debug != nil {
		cc.debugf("udp receive: response observation match=%t", matched)
	}
	if !matched && cc.unmatchedResponseHandler != nil {
		if cc.handlerLimitReached() {
			cc.errors(fmt.Errorf("cannot handle unmatched response with code %v: %w", code, handlerlimit.ErrTooManyHandlers))
			return false
		}
		matched = cc.unmatchedResponseHandler(rw, rm)
		if matched && cc.debug != nil {
			cc.debugf("udp receive: response matched external handler: code=%v type=%v mid=%d token=%x", code, typ, messageID, token)
		}
	}
	return matched
}

// awaitsOSCOREVerification reports whether m is a message that OSCORE Outer
// Block-wise handles before it is verified: it is protected, or it is a
// response that comes unprotected.
func (cc *Conn) awaitsOSCOREVerification(m *pool.Message) bool {
	if !m.HasOption(message.OSCORE) && !codes.IsResponseClassCode(m.Code()) {
		return false
	}
	return cc.oscoreOuterBlockwise && cc.oscoreProcessor != nil &&
		!isOSCOREResponseAlreadyProcessed(m) && !plaintextResponseOf(m).Plaintext()
}

// refuseUnprotectedOSCOREResponse returns the error with which
// unprotectIncomingOSCOREResponse refuses m, a response that awaits
// verification, as it is not protected and is not an error that may come so.
func (cc *Conn) refuseUnprotectedOSCOREResponse(m *pool.Message) error {
	if m.HasOption(message.OSCORE) || oscore.IsUnprotectedError(m.Context()) {
		return nil
	}
	exchange, ok := cc.oscoreExchangeForResponse(oscore.ExchangeTrackerKey(m.Token()))
	return cc.acceptUnprotectedResponse(m, exchange, ok)
}

// markUnverifiedOSCOREResponse marks m, if it is a response that awaits
// verification, for block-wise transfer (see unverifiedresponse), unless it is
// accepted without protection, which its context then tells (see
// plaintextResponseOf). It returns the error with which OSCORE refuses m, if it
// does.
func (cc *Conn) markUnverifiedOSCOREResponse(m *pool.Message) error {
	if !codes.IsResponseClassCode(m.Code()) || !cc.awaitsOSCOREVerification(m) {
		return nil
	}
	refusal := cc.refuseUnprotectedOSCOREResponse(m)
	switch {
	case refusal != nil:
		m.SetContext(unverifiedresponse.WithRefused(m.Context()))
	case !plaintextResponseOf(m).Plaintext():
		m.SetContext(unverifiedresponse.With(m.Context()))
	}
	return refusal
}

func (cc *Conn) unprotectIncomingOSCOREResponse(rm *pool.Message) bool {
	if !cc.awaitsOSCOREVerification(rm) || isOSCOREResponseDecided(rm) {
		return true
	}
	if err := cc.unprotectIncomingResponse(rm); err != nil {
		// An unauthenticated response is treated as unmatched rather than
		// accepted as a request/Observe response; unmatched-CON handling
		// rejects it with RST as required by RFC 7252 §5.3.2.
		cc.errors(fmt.Errorf("cannot unprotect reassembled OSCORE response: %w", err))
		return false
	}
	return true
}

func (cc *Conn) handleBlockwise(w *responsewriter.ResponseWriter[*Conn], m *pool.Message, next HandlerFunc) (handled, responseHandled bool) {
	if cc.blockWise == nil {
		return false, false
	}
	code, typ, messageID, token := m.Code(), m.Type(), m.MessageID(), m.Token()
	maxSZX, err := cc.messageBlockwiseSZX(m)
	if err != nil {
		cc.errors(fmt.Errorf("cannot size Q-Block response: %w", err))
		if responseErr := w.SetResponse(codes.RequestEntityTooLarge, message.TextPlain, nil); responseErr != nil {
			cc.errors(responseErr)
		}
		return true, false
	}
	next = cc.withConnectionResponseContext(cc.outerBlockwiseRequestHandler(m, next))
	unpairedResponseHandled := false
	blockwiseResponseHandled := cc.blockWise.HandleWithResultAndUnpairedResponse(
		w, m, maxSZX, cc.session.MaxMessageSize(), cc.peerEndpoint(), next,
		func(w *responsewriter.ResponseWriter[*Conn], m *pool.Message) {
			unpairedResponseHandled = cc.handleUnpairedBlock2Response(w, m)
		},
	)
	responseHandled = blockwiseResponseHandled || unpairedResponseHandled
	if cc.debug != nil {
		cc.debugf("udp blockwise: handled=true response_matched=%t code=%v type=%v mid=%d token=%x", responseHandled, code, typ, messageID, token)
	}
	return true, responseHandled
}

// withConnectionResponseContext returns next followed by giving a response
// the handler set the context of this connection, as processHandlerResponse
// does, before block-wise splits it: the blocks and the stored transfer, which
// expires with the deadline of that context, must not depend on a context
// the message brought from elsewhere. A request continuation keeps the
// context of its exchange.
func (cc *Conn) withConnectionResponseContext(next HandlerFunc) HandlerFunc {
	return func(w *responsewriter.ResponseWriter[*Conn], m *pool.Message) {
		next(w, m)
		if !isRequestClassCode(w.Message().Code()) {
			w.Message().SetContext(cc.Context())
		}
	}
}

func (cc *Conn) messageBlockwiseSZX(m *pool.Message) (blockwise.SZX, error) {
	maxSZX := cc.blockwiseSZX
	if !m.HasOption(message.QBlock1) && !m.HasOption(message.QBlock2) {
		return maxSZX, nil
	}
	responseSZX, err := cc.qBlockResponseSZX()
	if err != nil {
		return 0, err
	}
	return min(maxSZX, responseSZX), nil
}

func (cc *Conn) outerBlockwiseRequestHandler(m *pool.Message, next HandlerFunc) HandlerFunc {
	if !cc.oscoreOuterBlockwise || !cc.isOSCORERequestMessage(m) {
		return next
	}
	if cc.oscoreProcessor == nil {
		return cc.outerBlockwiseProxyRequestHandler(next)
	}
	return cc.outerBlockwiseOSCORERequestHandler(m, next)
}

func (cc *Conn) outerBlockwiseProxyRequestHandler(next HandlerFunc) HandlerFunc {
	if !cc.oscoreProxy {
		return next
	}
	return func(rw *responsewriter.ResponseWriter[*Conn], rm *pool.Message) {
		next(rw, rm)
		if !rw.Message().HasOption(message.OSCORE) {
			return
		}
		if err := cc.checkOuterBlockwisePayloadSize(rw.Message()); err != nil {
			cc.errors(err)
			rw.Discard()
		}
	}
}

func (cc *Conn) outerBlockwiseOSCORERequestHandler(m *pool.Message, next HandlerFunc) HandlerFunc {
	return func(rw *responsewriter.ResponseWriter[*Conn], rm *pool.Message) {
		accepted := func(codes.Code) { /* Nothing waits for the answer. */ }
		if !hasOSCORERequestContext(rm) {
			requestAnswered, answered, ok := cc.unprotectReassembledOuterOSCORERequest(m, rm)
			if !ok {
				// The handler never sees this request, so block-wise must not
				// wait for a separate response to it.
				rw.Discard()
				return
			}
			defer func() { answered(rw) }()
			accepted = requestAnswered
			// The writer was created with the options of the outer request,
			// which cannot carry No-Response: it is in the decrypted request.
			rw.SetRequestOptions(rm.Options()...)
		}
		// The handler may take over rm with Hijack, and release or change it.
		ctx, request := rm.Context(), handlerRequestOf(rm)
		if blockoptions.RequiresStoredResponse(rm) {
			// Block-wise saw only the outer options. The transfer it stores is
			// that of the protected response, so none can match inner ones.
			rw.Message().SetCode(codes.RequestEntityIncomplete)
		} else {
			next(rw, rm)
		}
		accepted(deregistration.AnswerCode(rw))
		if hasOSCOREContext(ctx) {
			blockoptions.RemoveResponseBlock1(rw.Message())
			cc.protectOuterBlockwiseResponse(ctx, rw, request)
		}
		if m != rm {
			m.SetContext(ctx)
		}
	}
}

// replacingReservedClassReplies returns handler, wrapped so that a reply to a
// request with a code of a reserved class, which is not a response (RFC 7252
// §12.1), is reported and replaced with 5.00 (Internal Server Error) without
// options or payload, as the handler had set it with SetResponse. It is
// replaced before block-wise and OSCORE process the reply, so the peer gets an
// answer, protected as any response to an OSCORE request, unless its
// No-Response option suppresses 5.xx; the connection goes on. A handler
// passed to ProcessReceivedMessageWithHandler in place of the configured one
// gets the same replacement when it returns, see
// processReceivedMessageWithHandler.
func (cc *Conn) replacingReservedClassReplies(handler HandlerFunc) HandlerFunc {
	if handler == nil {
		return nil
	}
	return func(w *responsewriter.ResponseWriter[*Conn], r *pool.Message) {
		reqIsRequest := codes.IsRequestClassCode(r.Code())
		handler(w, r)
		replaceReservedClassReply(w, reqIsRequest, cc.RemoteAddr(), cc.errors)
	}
}

// limitingHandlers returns handler, wrapped so that it is not called while too
// many handlers of the connection run (see handlerlimit.Wrap).
func (cc *Conn) limitingHandlers(handler HandlerFunc) HandlerFunc {
	return handlerlimit.Wrap(handler, cc.handlerLimitReached, cc.errors)
}

func (cc *Conn) handlerLimitReached() bool {
	return cc.receivedMessageReader != nil && cc.receivedMessageReader.HandlerLimitReached()
}

// separatingOtherExchanges returns handler, wrapped so that a response to a
// request which has the token of another exchange, such as a notification that
// the handler set with SetMessage, is written as with WriteMessage: it is
// protected for the exchange of its token, or refused, and its blocks are
// served to that exchange. This happens before Q-Block and block-wise take it
// for the response to the request, which the handler has then not answered. An
// error is reported and keeps the connection. A response without a token
// answers the request. One that the handler of a protected request set is
// refused, never sent in plaintext, when its token belongs to no protected
// exchange: it may be the answer to that request with a wrong token. The
// message is sent under a new Message ID, confirmable or not as it says, or else
// as the request. A confirmable one waits for its acknowledgement in another
// goroutine. Without OSCORE, a response is sent as the handler set it.
//
// The response to a protected registration is limited here too (see
// limitObservations), before Q-Block and block-wise store or split it.
func (cc *Conn) separatingOtherExchanges(handler HandlerFunc) HandlerFunc {
	if handler == nil {
		return nil
	}
	return func(w *responsewriter.ResponseWriter[*Conn], r *pool.Message) {
		if cc.oscoreProcessor == nil || !isRequestClassCode(r.Code()) {
			handler(w, r)
			return
		}
		protected, typ := hasOSCORERequestContext(r), r.Type()
		// Taken now: the handler may keep r or pass it on.
		ctx := r.Context()
		exchange := otherexchange.Of(w, r, protected)
		registration, _ := cc.registrationOf(r)
		handler(w, r)
		msg := otherexchange.Take(cc, w, exchange, func() bool { return cc.hasProtectedExchange(nil) })
		if msg == nil {
			if protected {
				replaceReplyWithOSCOREOption(w, cc.errors)
				cc.limitObservations(w.Message(), registration, true)
			}
			return
		}
		cc.writeOtherExchange(msg, typ, postwrite.Registered(ctx))
	}
}

// writeOtherExchange writes and releases msg, a message of another exchange
// that the handler of a request of type typ set; see separatingOtherExchanges.
// bodyReused tells that the handler may reuse the body of msg once the request
// is answered, which may be before msg is written.
func (cc *Conn) writeOtherExchange(msg *pool.Message, typ message.Type, bodyReused bool) {
	if err := otherexchange.Check(msg); err != nil {
		cc.ReleaseMessage(msg)
		cc.errors(fmt.Errorf(errFmtWriteResponse, err))
		return
	}
	if msg.Type() != message.Confirmable && msg.Type() != message.NonConfirmable {
		msg.SetType(message.NonConfirmable)
		if typ == message.Confirmable {
			msg.SetType(message.Confirmable)
		}
	}
	if err := cc.setUnusedMessageID(msg); err != nil {
		cc.ReleaseMessage(msg)
		cc.errors(fmt.Errorf(errFmtWriteResponse, err))
		return
	}
	write := func() {
		defer cc.ReleaseMessage(msg)
		if err := cc.WriteMessage(msg); err != nil {
			cc.errors(fmt.Errorf(errFmtWriteResponse, err))
		}
	}
	if msg.Type() != message.Confirmable {
		write()
		return
	}
	if bodyReused {
		body, err := msg.ReadBody()
		if err != nil {
			cc.ReleaseMessage(msg)
			cc.errors(fmt.Errorf(errFmtWriteResponse, fmt.Errorf("cannot copy body: %w", err)))
			return
		}
		msg.SetBody(bytes.NewReader(body))
	}
	go write()
}

// replyProtectedContextKey is the key of an *atomic.Bool in the context of a
// protected request with Outer Block-wise. It tells that the connection handles
// the request itself, and then protects the reply before processHandlerResponse
// gets it: the OSCORE option of the reply is its own.
type replyProtectedContextKey struct{ connctx.MessageKey }

func setReplyProtected(requestContext context.Context) {
	if mark, ok := requestContext.Value(replyProtectedContextKey{}).(*atomic.Bool); ok {
		mark.Store(true)
	}
}

// repeatedReplyContextKey is the key of a *repeatedReply in the context of a
// request, on a connection with OSCORE.
type repeatedReplyContextKey struct{ connctx.MessageKey }

// repeatedReply is the reply to a request that came from the response cache, as
// it was encoded, or nil. It is sent again as it was: it answers the request it
// was cached for, so it must not be protected for the exchange that its token
// belongs to by now, nor change the state of that exchange. The application may
// change or replace it before it is sent; then it is a message like any other.
type repeatedReply struct{ encoded []byte }

func setRepeatedReply(requestContext context.Context, reply *pool.Message) error {
	repeated, ok := requestContext.Value(repeatedReplyContextKey{}).(*repeatedReply)
	if !ok {
		return nil
	}
	encoded, err := reply.MarshalWithEncoder(coder.DefaultCoder)
	if err != nil {
		return err
	}
	repeated.encoded = bytes.Clone(encoded)
	return nil
}

// isRepeatedReply reports whether reply is still exactly the one that came from
// the response cache. A message that the application set in its place may be equal
// to it, and is still a message like any other.
func isRepeatedReply(requestContext context.Context, reply *pool.Message) bool {
	repeated, ok := requestContext.Value(repeatedReplyContextKey{}).(*repeatedReply)
	if !ok || repeated.encoded == nil {
		return false
	}
	encoded, err := reply.MarshalWithEncoder(coder.DefaultCoder)
	return err == nil && bytes.Equal(repeated.encoded, encoded)
}

func isReplyProtected(requestContext context.Context) bool {
	mark, ok := requestContext.Value(replyProtectedContextKey{}).(*atomic.Bool)
	return ok && mark.Load()
}

// replaceUnprotectedReplyWithOSCOREOption calls replaceReplyWithOSCOREOption
// for the reply to a protected request, unless the connection protected it
// already: the handler may not be that of the configuration.
func (cc *Conn) replaceUnprotectedReplyWithOSCOREOption(requestContext context.Context, w *responsewriter.ResponseWriter[*Conn]) {
	if hasOSCOREContext(requestContext) && !isReplyProtected(requestContext) {
		replaceReplyWithOSCOREOption(w, cc.errors)
	}
}

// replaceReplyWithOSCOREOption reports and replaces with 5.00 (Internal Server
// Error) the reply in w that the handler of a protected request set with the
// OSCORE option, e.g. one that came so from another server: it would be taken
// for a reply that is protected already, and be sent as it is.
func replaceReplyWithOSCOREOption(w *responsewriter.ResponseWriter[*Conn], report func(error)) {
	msg := w.Message()
	if !msg.IsModified() || !codes.IsResponseClassCode(msg.Code()) || !msg.HasOption(message.OSCORE) {
		return
	}
	report(fmt.Errorf(errFmtWriteResponse, oscore.ErrNestedOSCOREOption))
	msg.SetCode(codes.InternalServerError)
	msg.ResetOptionsTo(nil)
	msg.SetBody(nil)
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

// unprotectReassembledOuterOSCORERequest unprotects rm, the request that the
// Outer Block-wise blocks starting with m reassembled, and records it (see
// rememberOSCORERequest). It reports whether rm is handled, and returns two
// functions to call once the handler has run: accepted with the code
// of its response (see blockwise.BlockWise.RequestAccepted), and answered with
// the response writer once the response is protected.
func (cc *Conn) unprotectReassembledOuterOSCORERequest(m, rm *pool.Message) (accepted func(codes.Code), answered func(*responsewriter.ResponseWriter[*Conn]), ok bool) {
	processed, err := cc.processReassembledOuterOSCORERequest(rm, m.MessageID())
	if err != nil {
		cc.errors(err)
		return nil, nil, false
	}
	if !processed {
		return nil, nil, false
	}
	m.SetContext(rm.Context())
	receivedcontext.Update(rm)
	request := handlerRequestOf(rm)
	exchange, protected, dispatch := cc.rememberOSCORERequest(rm.Context(), request, false)
	if !dispatch {
		cc.errors(fmt.Errorf("%v: dropped a plaintext request with the token of a protected exchange", cc.RemoteAddr()))
		return nil, nil, false
	}
	accepted = func(codes.Code) { /* Nothing waits for the answer. */ }
	if cc.blockWise != nil {
		accepted = cc.blockWise.RequestAccepted(rm, cc.peerEndpoint())
	}
	return accepted, func(rw *responsewriter.ResponseWriter[*Conn]) {
		if protected && rw.Message().IsModified() && rw.Message().Code() != codes.Empty {
			cc.endPendingOSCOREResponse(request.token, exchange, true)
		}
	}, true
}

// handlerRequestOf returns what rememberOSCORERequest needs of req.
func handlerRequestOf(req *pool.Message) handlerRequest {
	observe, err := req.Observe()
	return handlerRequest{code: req.Code(), token: req.Token(), observe: observe, hasObserve: err == nil}
}

func (cc *Conn) protectOuterBlockwiseResponse(reqContext context.Context, rw *responsewriter.ResponseWriter[*Conn], req handlerRequest) {
	oversized, err := cc.oscoreResponseExceedsOuterBlockwiseLimit(reqContext, rw.Message())
	if err != nil {
		cc.errors(fmt.Errorf("cannot size OSCORE response: %w", err))
		rw.Discard()
		return
	}
	if oversized {
		cc.errors(fmt.Errorf("%w: protected OSCORE response exceeds configured Outer Blockwise limit",
			blockwise.ErrRequestEntityTooLarge))
		rw.Discard()
		rw.Message().SetCode(codes.RequestEntityTooLarge)
	}
	if err := cc.protectResponseForRequestData(reqContext, req.token, req.observe, req.hasObserve, rw.Message()); err != nil {
		cc.errors(fmt.Errorf("cannot protect response to reassembled OSCORE request: %w", err))
		rw.Discard()
		return
	}
	if err := cc.checkOuterBlockwisePayloadSize(rw.Message()); err != nil {
		cc.errors(err)
		rw.Discard()
	}
}

func (cc *Conn) processReassembledOuterOSCORERequest(
	rm *pool.Message, messageID int32,
) (bool, error) {
	rm.SetMessageID(messageID)
	datagram, err := rm.MarshalWithEncoder(coder.DefaultCoder)
	if err != nil {
		return false, fmt.Errorf("cannot marshal reassembled OSCORE request: %w", err)
	}
	// The peer repeats only the block that completed the request, which is not
	// known as verified (see receivedMessageID).
	drop, err := cc.processOSCORERequest(rm, datagram, messageID)
	if err != nil {
		return false, fmt.Errorf("cannot process reassembled OSCORE request: %w", err)
	}
	if drop {
		return false, nil
	}
	return true, nil
}

func (cc *Conn) qBlockAllowed() bool {
	return cc.qConfigErr == nil && cc.blockWise != nil && cc.qBlockwiseMode != blockwise.QBlockwiseDisabled
}

func (cc *Conn) qDiscoveryRequestSZX(r *pool.Message) (blockwise.SZX, bool) {
	if r.Code() != codes.GET || r.HasOption(message.QBlock1) || r.HasOption(message.Block1) || r.HasOption(message.Block2) {
		return 0, false
	}
	path := make([]string, 0, 2)
	for _, option := range r.Options() {
		if option.ID == message.URIPath {
			path = append(path, string(option.Value))
		}
	}
	if len(path) != 2 || path[0] != ".well-known" || path[1] != "core" {
		return 0, false
	}
	value, err := r.GetOptionUint32(message.QBlock2)
	if err != nil || qOptionCount(r, message.QBlock2) != 1 {
		return 0, false
	}
	szx, num, _, err := blockwise.DecodeQBlockOption(value)
	return szx, err == nil && szx <= blockwise.SZX1024 && num == 0
}

// Sequence acquires sequence number.
func (cc *Conn) Sequence() uint64 {
	return cc.sequence.Add(1)
}

// verifiedMessageID returns the number under which the connection knows the
// request of the peer with the message ID mid that OSCORE verified. OSCORE does
// not protect the message ID, so another message, which anyone may have sent,
// can have the same one. The numbers of the verified requests are those above
// the 16-bit message IDs.
func verifiedMessageID(mid int32) int32 {
	return mid + 1<<16
}

// verifiedResponseID is verifiedMessageID for a response that OSCORE verified.
func verifiedResponseID(mid int32) int32 {
	return mid + 2<<16
}

// receivedMessageID returns the number under which the connection knows req, a
// message of the peer, to recognize its duplicates: verifiedMessageID for a
// request and verifiedResponseID for a response that OSCORE verified, and the
// message ID for any other message, also for a block of an Outer Block-wise
// transfer. Such a block is not verified yet: a number of its own would not tell
// it from any other message with an OSCORE option. Nor does one that has the
// context of a message that another connection verified, as when a handler hands
// a message on with the context of the one it got.
func (cc *Conn) receivedMessageID(req *pool.Message) int32 {
	return cc.receiptOf(req).id
}

// isVerifiedByOSCORE reports whether id, a number that receivedMessageID
// returned, is that of a message that OSCORE verified when it was received.
// Such a message is never a duplicate of another one: an exact copy of a
// confirmable response or of a request was answered or dropped before it was
// verified (see beginOSCORERequest and
// processIncomingOSCOREResponseRetransmission), one of a non-confirmable
// response is refused by OSCORE, and another message with its message ID is a
// different one.
func isVerifiedByOSCORE(id int32) bool {
	return id >= verifiedMessageID(0)
}

// receipt is what is known of a message of the peer from when it was received.
// Its context tells it only until a processor runs, which may replace that.
type receipt struct {
	// id is the number of the message (see receivedMessageID).
	id int32
	// arrival numbers a request that OSCORE verified (see
	// udpOSCORERequestContext), or a confirmable response that it verified (see
	// udpOSCOREMessage), and is zero for any other message.
	arrival uint64
	mark    duplicateMark
}

// receiptContextKey is the key of a *receipt in the context of a message while
// it is handled: handleRequest corrects it if a processor replaced
// the context before.
type receiptContextKey struct{ connctx.MessageKey }

// handledReceipt returns the receipt of the message that was handled with ctx,
// or received if ctx has none.
func handledReceipt(ctx context.Context, received receipt) receipt {
	if handled, ok := ctx.Value(receiptContextKey{}).(*receipt); ok {
		return *handled
	}
	return received
}

// receiptOf returns the receipt of req as its context tells it. The code of req
// tells what to look for: the context of a response may also hold a request, as
// when a processor set the context of one.
func (cc *Conn) receiptOf(req *pool.Message) receipt {
	received := receipt{id: req.MessageID()}
	ctx := req.Context()
	if ctx == nil {
		return received
	}
	if isRequestClassCode(req.Code()) {
		if request, ok := ctx.Value(udpOSCORERequestContextKey{}).(udpOSCORERequestContext); ok && request.conn == cc {
			received.id, received.arrival = verifiedMessageID(req.MessageID()), request.arrival
		}
		return received
	}
	if verifiedBy(ctx) == cc {
		received.id = verifiedResponseID(req.MessageID())
		received.arrival, _ = ctx.Value(udpOSCOREResponseArrivalContextKey{}).(uint64)
	}
	return received
}

// getResponseFromCache uses the number of the peer's message (see
// receivedMessageID), independent of the outgoing sequence. ACK and Reset
// messages are matched separately by outgoing ID.
func (cc *Conn) getResponseFromCache(id int32, resp *pool.Message) (bool, error) {
	return cc.responseMsgCache.Load(strconv.Itoa(int(id)), resp)
}

// addResponseToCache adds a message to the response message cache under the
// number of the request (see receivedMessageID). The default cache keeps it
// for ExchangeLifetime after the request was received, not after it was
// handled.
func (cc *Conn) addResponseToCache(reqID int32, resp *pool.Message) error {
	return cc.addOrderedResponseToCache(reqID, 0, resp)
}

// addVerifiedResponseToCache adds resp, the response to a request that OSCORE
// verified, to the response message cache. requestContext is that of the
// request. When the cache still holds the response to an earlier verified
// request with the message ID mid, also of another sender, resp takes its place,
// and resp is not cached when it holds that to a later one: a copy of a request
// must not get the response to another one.
func (cc *Conn) addVerifiedResponseToCache(requestContext context.Context, mid int32, resp *pool.Message) error {
	request, _ := requestContext.Value(udpOSCORERequestContextKey{}).(udpOSCORERequestContext)
	return cc.addOrderedResponseToCache(verifiedMessageID(mid), request.arrival, resp)
}

// addOrderedResponseToCache is addResponseToCache for the response to a message
// with the arrival order (see receipt).
func (cc *Conn) addOrderedResponseToCache(reqID int32, order uint64, resp *pool.Message) error {
	receivedAt, request := cc.pendingReceipt(reqID, time.Now())
	if cc.oscoreProcessor == nil || !isVerifiedByOSCORE(reqID) {
		// Only a message that OSCORE verified is recorded. The response to any
		// other must not be stored with oscoreMu held: that reads its body,
		// which may be one of the application that blocks.
		_, err := cc.storeResponse(reqID, order, receivedAt, request, resp)
		return err
	}
	// The response is stored and recorded in one step, so that a copy of the
	// message finds both or none (see beginOSCORERequest).
	cc.oscoreMu.Lock()
	defer cc.oscoreMu.Unlock()
	messages, mid := cc.oscoreMessagesOfLocked(reqID)
	emptyAck := resp.Code() == codes.Empty && resp.Type() == message.Acknowledgement
	if messages.repliedAfter(mid, order) {
		// A cache set by the application cannot compare the orders. An Empty ACK
		// is sent again also without the cache.
		messages.recordReply(mid, order, emptyAck, false, oscoreReplyDigest{})
		return nil
	}
	reply, err := cc.replyDigest(resp)
	if err != nil {
		return err
	}
	// The cache may still hold the reply to a later message whose record was
	// evicted, and then keeps it.
	stored, err := cc.storeResponse(reqID, order, receivedAt, request, resp)
	if err != nil {
		return err
	}
	messages.recordReply(mid, order, emptyAck, stored, reply)
	return nil
}

// replyDigest returns the digest that tells reply from others with its key in a
// cache set by the application, which may have kept an earlier one instead. The
// default cache tells that (see responseTracker).
func (cc *Conn) replyDigest(reply *pool.Message) (oscoreReplyDigest, error) {
	if cc.tracksResponses() {
		return oscoreReplyDigest{}, nil
	}
	body, err := reply.ReadBody()
	if err != nil {
		return oscoreReplyDigest{}, fmt.Errorf("read response to cache: %w", err)
	}
	data := binary.BigEndian.AppendUint16(nil, uint16(reply.Code()))
	data = binary.AppendUvarint(data, uint64(len(reply.Token())))
	data = append(data, reply.Token()...)
	return sha256.Sum256(append(data, body...)), nil
}

// storeResponse reports false when the default cache keeps an earlier response
// instead of resp. A cache set by the application cannot tell. request is the
// digest of the request, zero if it is not known.
func (cc *Conn) storeResponse(reqID int32, order uint64, receivedAt time.Time, request uint64, resp *pool.Message) (bool, error) {
	key := strconv.Itoa(int(reqID))
	if tracker, ok := cc.responseMsgCache.(responseTracker); ok {
		return tracker.storeReceived(key, resp, receivedAt, order, request)
	}
	return true, cc.responseMsgCache.Store(key, resp)
}

// pendingReceipt returns when the message mid still being processed was
// received, and its digest, or zeros if it is not tracked, as with in-flight
// tracking disabled (MaxPendingMessages zero): the response then expires
// ExchangeLifetime after it is stored, and it is repeated to any request with
// its message ID.
func (cc *Conn) pendingReceipt(mid int32, now time.Time) (time.Time, uint64) {
	cc.pendingMessagesMutex.Lock()
	defer cc.pendingMessagesMutex.Unlock()
	pending, ok := cc.pendingMessages[mid]
	if !ok || !now.Before(pending.expires) {
		return time.Time{}, 0
	}
	return pending.expires.Add(-ExchangeLifetime), pending.digest
}

// hasCachedResponse reports whether the response cache holds a response to the
// peer's message mid. A cache may choose not to keep a response it was given
// (see WithResponseMessageCache), so only a lookup can tell. The lookup
// unmarshals the cached response only to discard it: MessageCache has no
// cheaper membership check, and adding one would change a public interface.
func (cc *Conn) hasCachedResponse(mid int32) bool {
	resp := cc.AcquireMessage(cc.Context())
	defer cc.ReleaseMessage(resp)
	ok, err := cc.getResponseFromCache(mid, resp)
	return ok && err == nil
}

// tracksResponses reports whether the response cache is the default one.
func (cc *Conn) tracksResponses() bool {
	_, ok := cc.responseMsgCache.(responseTracker)
	return ok
}

// responseStateOf reports what the default response cache knows of a
// response to the peer's message mid; a custom cache reports
// responseUnknown.
func (cc *Conn) responseStateOf(mid int32, now time.Time) responseState {
	state, _ := cc.answeredRequest(mid, now)
	return state
}

// answeredRequest returns responseStateOf mid and the digest of the request
// that the cached response answers, zero if it is not known.
func (cc *Conn) answeredRequest(mid int32, now time.Time) (responseState, uint64) {
	tracker, ok := cc.responseMsgCache.(responseTracker)
	if !ok {
		return responseUnknown, 0
	}
	return tracker.answeredRequest(strconv.Itoa(int(mid)), now)
}

// requestDigestSeed makes a digest that a peer cannot predict.
var requestDigestSeed = maphash.MakeSeed()

// requestDigest returns the digest that tells a copy of a received datagram
// from another one with the same message ID. The type is left out: a copy may
// be sent as CON and as NON. The digest of an empty datagram is not known.
func requestDigest(datagram []byte) uint64 {
	if len(datagram) == 0 {
		return 0
	}
	const typeBits = 0x30
	var h maphash.Hash
	h.SetSeed(requestDigestSeed)
	_ = h.WriteByte(datagram[0] &^ typeBits)
	_, _ = h.Write(datagram[1:])
	return h.Sum64()
}

// isCopy reports whether two requests with the same message ID are copies by
// their digests. A digest that is not known, zero, matches any.
func isCopy(a, b uint64) bool {
	return a == 0 || b == 0 || a == b
}

// duplicateMark is the decision, taken when a message is received, that it
// is a duplicate of a message already processed or being processed: it is
// only answered from the response cache, or with an Empty ACK if that was
// the evicted response, and never processed again (RFC 7252 §4.5).
type duplicateMark struct {
	// duplicate is set for a message marked as a duplicate.
	duplicate bool
	// emptyAck is set if its evicted response was an Empty ACK.
	emptyAck bool
}

// duplicateMarkKey marks a duplicate: the context of the request carries,
// under this key, a duplicateMarkValue that gives back the context the
// request had before. ProcessReceivedMessage takes the mark off before the
// processor runs, so no context that a processor sees or derives carries it.
type duplicateMarkKey struct{ connctx.MessageKey }

type duplicateMarkValue struct {
	mark duplicateMark
	// unmarked returns the context the request had before it was marked.
	unmarked func() context.Context
}

func markDuplicate(req *pool.Message, emptyAck bool) {
	ctx := req.Context()
	req.SetContext(context.WithValue(ctx, duplicateMarkKey{}, duplicateMarkValue{
		mark:     duplicateMark{duplicate: true, emptyAck: emptyAck},
		unmarked: func() context.Context { return ctx },
	}))
}

// takeDuplicateMark returns the mark set by markDuplicate, if any, and gives
// req back the context it had before.
func takeDuplicateMark(req *pool.Message) (duplicateMark, bool) {
	value, ok := req.Context().Value(duplicateMarkKey{}).(duplicateMarkValue)
	if !ok {
		return duplicateMark{}, false
	}
	req.SetContext(value.unmarked())
	return value.mark, true
}

// checkResponseCache answers req from the response cache if it is a duplicate
// (see isVerifiedByOSCORE).
func (cc *Conn) checkResponseCache(id int32, req *pool.Message, w *responsewriter.ResponseWriter[*Conn]) (bool, error) {
	if isVerifiedByOSCORE(id) {
		return false, nil
	}
	if req.Type() != message.Confirmable && req.Type() != message.NonConfirmable {
		return false, nil
	}
	if req.Type() == message.NonConfirmable && !isRequestClassCode(req.Code()) {
		// A NON response or Empty message that reuses the Message ID of a
		// request is a duplicate of it (RFC 7252 §4.5), but the cached response
		// is not repeated: it would answer a message that is not a request
		// (RFC 7252 §4.3).
		return cc.dropNonConfirmableNonRequestDuplicate(req, w), nil
	}
	ok, err := cc.getResponseFromCache(req.MessageID(), w.Message())
	if err != nil {
		return false, fmt.Errorf("cannot unmarshal response from cache: %w", err)
	}
	if !ok {
		return false, nil
	}
	cc.repeatCachedResponse(req, w.Message())
	if err := setRepeatedReply(req.Context(), w.Message()); err != nil {
		return false, fmt.Errorf("cannot marshal response from cache: %w", err)
	}
	return true, nil
}

// dropNonConfirmableNonRequestDuplicate reports whether req, a NON message
// that is not a request, is a duplicate to ignore without a reply. The
// default cache marks such a duplicate when it is received (see
// admitDuplicate), and handleUncachedDuplicate ignores it. A custom cache
// tells only by a lookup; a failed lookup is not a duplicate, and does not
// close the connection, as nothing would be sent anyway. A CON message, request
// or not, is looked up to be answered from the cache, so a failed lookup for
// it closes the connection, except when only the option limit made it fail
// (see handleRequest).
func (cc *Conn) dropNonConfirmableNonRequestDuplicate(req *pool.Message, w *responsewriter.ResponseWriter[*Conn]) bool {
	if cc.tracksResponses() || !cc.hasCachedResponse(req.MessageID()) {
		return false
	}
	w.Message().SetModified(false)
	return true
}

// repeatCachedResponse prepares resp, the cached response to req, to be sent
// again for the duplicate req, or marks it unmodified if nothing is to be
// sent.
func (cc *Conn) repeatCachedResponse(req, resp *pool.Message) {
	if req.Type() == message.Confirmable && !isRequestClassCode(req.Code()) {
		// A CON response reusing the Message ID of a request is acknowledged
		// with an Empty ACK (RFC 7252 §4.5): a response is piggybacked only
		// on the ACK of a CON request (RFC 7252 §5.2.1).
		setEmptyAcknowledgementMessage(resp, req.MessageID())
		return
	}
	if req.Type() == message.Confirmable {
		// req could be changed from NonConfirmation to confirmation message.
		// An ACK carries the message ID of the request it acknowledges.
		resp.SetType(message.Acknowledgement)
		resp.SetMessageID(req.MessageID())
		return
	}
	if resp.Type() == message.Acknowledgement && resp.Code() == codes.Empty {
		// The original CON got an empty ACK. A NON message must not be
		// Empty (RFC 7252 §4.3), so there is nothing to repeat.
		resp.SetModified(false)
		return
	}
	// A NON response carries a message ID of this endpoint (RFC 7252 §4.4):
	// repeat the one it was first sent with, so the peer can detect the
	// repetition as a duplicate (RFC 7252 §4.5). A cached ACK carries the
	// peer's message ID, so it gets a new one.
	if resp.Type() == message.Acknowledgement {
		resp.SetMessageID(cc.GetMessageID())
	}
	resp.SetType(message.NonConfirmable)
}

func isPongOrResetResponse(w *responsewriter.ResponseWriter[*Conn]) bool {
	return w.Message().IsModified() && (w.Message().Type() == message.Reset || w.Message().Code() == codes.Empty)
}

func sendJustAcknowledgeMessage(reqType message.Type, w *responsewriter.ResponseWriter[*Conn]) bool {
	return reqType == message.Confirmable && !w.Message().IsModified()
}

func isRequestClassCode(code codes.Code) bool {
	return codes.IsRequestClassCode(code)
}

// shouldRejectResponseToNonRequest applies RFC 7252 §5.3.2 and §4.2/§4.3
// matching rules: responses that do not match a request must not provoke
// another response. RFC 7641 §3.5 likewise requires an unknown CON Observe
// notification to be rejected with RST, not acknowledged.
//
// The application handler is still called before this check, including for
// unmatched messages. This differs from the "otherwise ignoring it" guidance
// in RFC 7252 §4.2, but is retained for multicast and tokenless handlers.
func shouldRejectResponseToNonRequest(reqIsRequest, responseHandled bool, w *responsewriter.ResponseWriter[*Conn]) bool {
	if w.Message().IsModified() && w.Message().Type() == message.Reset {
		return false
	}
	return !reqIsRequest &&
		!isRequestClassCode(w.Message().Code()) &&
		(w.Message().IsModified() || !responseHandled)
}

// rejectResponseToNonRequest applies RFC 7252 §4.2, §4.3, and §5.3.2:
// an unmatched CON response is rejected with Empty RST, while unmatched NON,
// ACK, and RST messages are dropped. RFC 7641 §3.5 requires the same Empty RST
// for an unknown CON notification. Answering with any other response could
// allow a single datagram to start an endless response loop.
func rejectResponseToNonRequest(reqType message.Type, reqMessageID int32, w *responsewriter.ResponseWriter[*Conn]) {
	if reqType != message.Confirmable {
		w.Message().SetModified(false)
		return
	}
	w.Message().ResetOptionsTo(nil)
	w.Message().SetBody(nil)
	w.Message().SetToken(nil)
	w.Message().SetCode(codes.Empty)
	w.Message().SetType(message.Reset)
	w.Message().SetMessageID(reqMessageID)
}

type responseContext struct {
	reqType      message.Type
	reqCode      codes.Code
	reqIsRequest bool
	reqMessageID int32
	// reqID is the number of the request in the response cache (see
	// receivedMessageID).
	reqID int32
	// arrival is that of the request (see receipt).
	arrival         uint64
	responseHandled bool
	qResponse       bool
	cacheResponse   bool
	// recordsReset is set when only processResponse can tell which message is
	// rejected with a Reset: a processor replaced the context of the request more
	// than once, or runs the handler in its own way.
	recordsReset bool
	// reqControlMessage is the control message of the datagram that carried the request.
	reqControlMessage *coapNet.ControlMessage
}

const cannotCacheResponseError = "cannot cache response"

// processResponse prepares the response in w to a received message.
func (cc *Conn) processResponse(ctx responseContext, w *responsewriter.ResponseWriter[*Conn]) error {
	if err := cc.setResponse(ctx, w); err != nil {
		return err
	}
	if codes.IsResponseClassCode(ctx.reqCode) && isReset(w.Message()) && !isVerifiedByOSCORE(ctx.reqID) &&
		cc.oscoreProcessor != nil && cc.isVerifiedMessageIDReceived(ctx.reqMessageID) {
		// The peer could take the Reset for the rejection of the verified
		// message, such as a notification (see rejectRefusedPlaintextResponse).
		w.Message().SetModified(false)
	}
	if ctx.recordsReset && ctx.reqType == message.Confirmable {
		// Otherwise the final reply is recorded, which a processor may still
		// change (see processReceivedMessageWithHandler).
		cc.recordOSCOREReset(ctx.reqID, ctx.arrival, isReset(w.Message()))
	}
	return nil
}

func (cc *Conn) setResponse(ctx responseContext, w *responsewriter.ResponseWriter[*Conn]) error {
	if isRequestClassCode(w.Message().Code()) {
		return cc.processRequestClassResponse(ctx, w)
	}
	if !ctx.reqIsRequest && ctx.responseHandled {
		return cc.processMatchedNonRequestResponse(ctx, w)
	}
	if shouldRejectResponseToNonRequest(ctx.reqIsRequest, ctx.responseHandled, w) {
		if cc.debug != nil {
			cc.debugf("udp response: reject unmatched: req_type=%v req_code=%v mid=%d response_handled=%t", ctx.reqType, ctx.reqCode, ctx.reqMessageID, ctx.responseHandled)
		}
		rejectResponseToNonRequest(ctx.reqType, ctx.reqMessageID, w)
		return nil
	}
	if isPongOrResetResponse(w) {
		return cc.processPongOrResetResponse(ctx, w)
	}
	if sendJustAcknowledgeMessage(ctx.reqType, w) {
		setEmptyAcknowledgement(ctx.reqMessageID, w)
		// Cache the Empty ACK so retransmission of this CON request is answered
		// without invoking the handler again.
		return cc.cacheResponseIfRequested(true, ctx, cannotCacheResponseError, w.Message())
	}
	if isQNonResponse(ctx.reqType, ctx.qResponse, w.Message()) {
		w.Message().SetType(message.NonConfirmable)
		w.Message().SetMessageID(cc.GetMessageID())
		return cc.cacheResponseIfRequested(ctx.cacheResponse, ctx, "cannot cache Q-Block response", w.Message())
	}
	if !w.Message().IsModified() {
		return nil
	}
	return cc.sendRegularResponse(ctx, w)
}

func (cc *Conn) processMatchedNonRequestResponse(ctx responseContext, w *responsewriter.ResponseWriter[*Conn]) error {
	if cc.debug != nil {
		cc.debugf("udp response: matched response disposition: req_type=%v req_code=%v mid=%d", ctx.reqType, ctx.reqCode, ctx.reqMessageID)
	}
	if w.Message().IsModified() && w.Message().Type() == message.Reset {
		return cc.processPongOrResetResponse(ctx, w)
	}
	if ctx.reqType != message.Confirmable {
		w.Message().SetModified(false)
		return nil
	}
	setEmptyAcknowledgement(ctx.reqMessageID, w)
	return cc.cacheResponseIfRequested(true, ctx, cannotCacheResponseError, w.Message())
}

func (cc *Conn) processRequestClassResponse(ctx responseContext, w *responsewriter.ResponseWriter[*Conn]) error {
	if ctx.reqIsRequest {
		w.Message().SetModified(false)
		if ctx.reqType == message.Confirmable {
			return cc.writeEmptyAcknowledgement(ctx)
		}
		return nil
	}
	if !ctx.responseHandled {
		if cc.debug != nil {
			cc.debugf("udp response: no match, dropping/rejecting: req_type=%v req_code=%v mid=%d", ctx.reqType, ctx.reqCode, ctx.reqMessageID)
		}
		rejectResponseToNonRequest(ctx.reqType, ctx.reqMessageID, w)
		return nil
	}
	if ctx.reqType == message.Confirmable {
		return cc.sendEmptyAcknowledgement(ctx, w)
	}
	cc.startHandlerRequest(w)
	return nil
}

// startHandlerRequest makes the request that the handler of a response set in w,
// such as that for the next block, a new confirmable message. Without a free
// message ID it is not sent, and the transfer it continues fails.
func (cc *Conn) startHandlerRequest(w *responsewriter.ResponseWriter[*Conn]) {
	w.Message().SetType(message.Confirmable)
	if err := cc.setUnusedMessageID(w.Message()); err != nil {
		w.Message().SetModified(false)
		err = fmt.Errorf(errFmtWriteRequest, err)
		blockwise.EndContinuation(w.Message().Context(), err)
		cc.errors(err)
	}
}

func (cc *Conn) sendEmptyAcknowledgement(ctx responseContext, w *responsewriter.ResponseWriter[*Conn]) error {
	// The request the handler made is sent as a new confirmable message even
	// if the ACK cannot be written: a transient send error keeps the
	// connection, and the cached ACK answers the peer's retransmission.
	cc.startHandlerRequest(w)
	return cc.writeEmptyAcknowledgement(ctx)
}

// writeEmptyAcknowledgement acknowledges the message ctx.reqMessageID, which a datagram with the control
// message ctx.reqControlMessage carried.
func (cc *Conn) writeEmptyAcknowledgement(ctx responseContext) error {
	ack := cc.AcquireMessage(cc.Context())
	defer cc.ReleaseMessage(ack)
	ack.SetCode(codes.Empty)
	ack.SetType(message.Acknowledgement)
	ack.SetMessageID(ctx.reqMessageID)
	ack.SetToken(nil)
	ack.ResetOptionsTo(nil)
	ack.SetBody(nil)
	// An Empty ACK is never protected.
	if err := cc.cacheResponseIfRequested(true, ctx, cannotCacheResponseError, ack); err != nil {
		return err
	}
	cc.upsertReplyControlInformation(ack, ctx.reqControlMessage)
	if err := cc.session.WriteMessage(ack); err != nil {
		return fmt.Errorf(errFmtWriteResponse, err)
	}
	return nil
}

func setEmptyAcknowledgement(reqMessageID int32, w *responsewriter.ResponseWriter[*Conn]) {
	setEmptyAcknowledgementMessage(w.Message(), reqMessageID)
}

// setEmptyAcknowledgementMessage turns msg into an Empty ACK of the message
// reqMessageID.
func setEmptyAcknowledgementMessage(msg *pool.Message, reqMessageID int32) {
	msg.SetCode(codes.Empty)
	msg.SetType(message.Acknowledgement)
	msg.SetMessageID(reqMessageID)
	msg.SetToken(nil)
	msg.ResetOptionsTo(nil)
	msg.SetBody(nil)
}

func (cc *Conn) processPongOrResetResponse(ctx responseContext, w *responsewriter.ResponseWriter[*Conn]) error {
	if w.Message().Type() == message.Reset {
		if ctx.reqType != message.Confirmable && ctx.reqType != message.NonConfirmable {
			w.Message().SetModified(false)
			return nil
		}
		w.Message().SetCode(codes.Empty)
		w.Message().SetToken(nil)
		w.Message().ResetOptionsTo(nil)
		w.Message().SetBody(nil)
		w.Message().SetMessageID(ctx.reqMessageID)
		return nil
	}
	if ctx.reqType != message.Confirmable {
		// A Non-confirmable message must not be Empty (RFC 7252 §4.3), so a
		// response with code 0.00 to anything but a CON sends nothing.
		w.Message().SetModified(false)
		return nil
	}
	// An Empty ACK carries nothing after its Message ID (RFC 7252 §4.1), so
	// drop the token, options and payload the handler may have left: the peer
	// silently ignores any other ACK with code 0.00 (RFC 7252 §4.2). Cache it
	// so a retransmission of the CON request gets it again without invoking
	// the handler (RFC 7252 §4.5).
	setEmptyAcknowledgement(ctx.reqMessageID, w)
	return cc.cacheResponseIfRequested(ctx.cacheResponse, ctx, cannotCacheResponseError, w.Message())
}

func (cc *Conn) sendRegularResponse(ctx responseContext, w *responsewriter.ResponseWriter[*Conn]) error {
	switch ctx.reqType {
	case message.Confirmable:
		w.Message().SetType(message.Acknowledgement)
		w.Message().SetMessageID(ctx.reqMessageID)
	case message.Acknowledgement:
		// A legacy ACK Block2 continuation (claimLegacyACKBlock2Continuation)
		// acknowledged a Confirmable block; the next block is Confirmable as
		// well, as go-coap v3.9.1 sends it, so that a lost block is
		// retransmitted instead of stalling the transfer. Its ACK carries the
		// following request. The message ID of the ACK is the peer's
		// acknowledgement of ours, so the response is not cached under it.
		w.Message().SetType(message.Confirmable)
		w.Message().SetMessageID(cc.GetMessageID())
	default:
		// A response to NON is sent as NON with a fresh MID (RFC 7252
		// §5.2.3). As NON it is not retransmitted: a lost response is
		// recovered only if the client repeats its request (RFC 7252 §4.3),
		// and a request from a spoofed address costs one datagram and no
		// state, instead of up to 1 + MAX_RETRANSMIT datagrams over
		// MAX_TRANSMIT_SPAN (RFC 7252 §11.3).
		w.Message().SetType(message.NonConfirmable)
		w.Message().SetMessageID(cc.GetMessageID())
	}
	if ctx.reqType == message.Confirmable || ctx.reqType == message.NonConfirmable {
		return cc.cacheResponseIfRequested(ctx.cacheResponse, ctx, cannotCacheResponseError, w.Message())
	}
	return nil
}

func (cc *Conn) cacheResponseIfRequested(cacheResponse bool, ctx responseContext, errorMessage string, response *pool.Message) error {
	if !cacheResponse {
		return nil
	}
	if ctx.qResponse {
		// Cache what is sent, for a duplicate of the request.
		cc.limitQBlockResponse(response)
	}
	// messageCache.Store serializes the response into an owned byte slice, so
	// callers may safely release or reuse response after this returns.
	if err := cc.addOrderedResponseToCache(ctx.reqID, ctx.arrival, response); err != nil {
		return fmt.Errorf("%s: %w", errorMessage, err)
	}
	return nil
}

func shouldCacheResponse(reqType message.Type, response *pool.Message) bool {
	if reqType != message.Confirmable && reqType != message.NonConfirmable {
		return false
	}
	if response.Code() == codes.Empty {
		return response.Type() == message.Acknowledgement
	}
	return response.Code() >= codes.Created && response.Code() < 192 &&
		response.Type() != message.Reset
}

func hasOSCORERequestContext(req *pool.Message) bool {
	return hasOSCOREContext(req.Context())
}

func hasOSCOREContext(ctx context.Context) bool {
	if ctx == nil {
		return false
	}
	_, ok := ctx.Value(udpOSCORERequestContextKey{}).(udpOSCORERequestContext)
	return ok
}

func isQNonResponse(reqType message.Type, qResponse bool, response *pool.Message) bool {
	return reqType == message.NonConfirmable && response.IsModified() &&
		(qResponse || response.HasOption(message.QBlock1) || response.HasOption(message.QBlock2))
}

func (cc *Conn) handleReq(w *responsewriter.ResponseWriter[*Conn], req *pool.Message) {
	cc.handleRequest(w, req, cc.receiptOf(req))
}

// handleUncachedDuplicate handles req, whose response is not cached, if it is
// a duplicate: marked as one when received (see enqueueIncomingRequest), or
// one whose response was evicted since. The original was processed, so the
// duplicate is not processed again (RFC 7252 §4.5). A confirmable duplicate
// whose evicted response was an Empty ACK gets an Empty ACK again, as does a
// confirmable duplicate that is not a request, such as a CON response reusing
// the Message ID of a request: an Empty ACK is all it can get, and without one
// the peer would retransmit it until it gives up. Any other duplicate is
// ignored: its response may have been piggybacked, and an Empty ACK would make
// the peer wait for a separate response that never comes, instead of its
// retransmissions timing out.
func (cc *Conn) handleUncachedDuplicate(w *responsewriter.ResponseWriter[*Conn], req *pool.Message, received receipt) bool {
	mark := received.mark
	if isVerifiedByOSCORE(received.id) {
		return false
	}
	if req.Type() != message.Confirmable && req.Type() != message.NonConfirmable {
		return mark.duplicate
	}
	state := cc.responseStateOf(req.MessageID(), time.Now())
	if !mark.duplicate && state != responseEvicted && state != responseEvictedEmptyAck {
		return false
	}
	if req.Type() == message.Confirmable && (mark.emptyAck || state == responseEvictedEmptyAck || !isRequestClassCode(req.Code())) {
		setEmptyAcknowledgement(req.MessageID(), w)
	}
	return true
}

func (cc *Conn) handleRequest(w *responsewriter.ResponseWriter[*Conn], req *pool.Message, received receipt) {
	receivedcontext.Restore(req)
	defer cc.inactivityMonitor.Notify()
	reqMid := req.MessageID()
	// The flag stays set: deregistration.IsLateNotification reads it while
	// the message is handled. Reset clears it when the message is reused.
	matchedMessageID := req.MatchedByMessageID()
	// Also for a duplicate, whose reply is recorded after the handler returned.
	recordsReset := cc.receivedMessageID(req) != received.id
	if handled, ok := req.Context().Value(receiptContextKey{}).(*receipt); ok {
		*handled, recordsReset = received, false
	}

	// The same message ID can not be handled concurrently
	// for deduplication to work. An ACK or a Reset carries a message ID of this
	// endpoint, which has nothing to do with the same one of the peer: if it
	// waited for the handler of that message, a handler that itself waits for
	// the response in the ACK, or for a later message, would never return.
	if req.Type() == message.Confirmable || req.Type() == message.NonConfirmable {
		l := cc.msgIDMutex.Lock(received.id)
		defer l.Unlock()
	}

	if ok, err := cc.checkResponseCache(received.id, req, w); errors.Is(err, message.ErrTooManyOptions) {
		// A custom cache can hold a response with more options than
		// UnmarshalWithDecoder accepts. So req is a duplicate, but its response
		// cannot be repeated.
		cc.errors(fmt.Errorf(errFmtWriteResponse, err))
		received.mark.duplicate = true
	} else if err != nil {
		cc.closeConnection()
		cc.errors(fmt.Errorf(errFmtWriteResponse, err))
		return
	} else if ok {
		return
	}

	w.Message().SetModified(false)
	if cc.handleUncachedDuplicate(w, req, received) {
		return
	}
	reqCode := req.Code()
	reqType := req.Type()
	reqIsRequest := isRequestClassCode(reqCode)
	reqMessageID := req.MessageID()
	if cc.debug != nil {
		cc.debugf("udp receive: dispatch: code=%v type=%v mid=%d token=%x matched_mid=%t", reqCode, reqType, reqMid, req.Token(), matchedMessageID)
	}
	qResponse := req.HasOption(message.QBlock1) || req.HasOption(message.QBlock2)
	// The response to a request that OSCORE verified is cached once it is
	// protected (see processHandlerResponse), whatever the context is now.
	cacheResponse := !hasOSCOREContext(req.Context()) && (!reqIsRequest || !isVerifiedByOSCORE(received.id))
	reqControlMessage := req.ControlMessage()
	responseHandled := cc.handle(w, req) || matchedMessageID

	err := cc.processResponse(responseContext{
		reqType:         reqType,
		reqCode:         reqCode,
		reqIsRequest:    reqIsRequest,
		reqMessageID:    reqMessageID,
		reqID:           received.id,
		arrival:         received.arrival,
		responseHandled: responseHandled,
		qResponse:       qResponse,
		cacheResponse:   cacheResponse,
		recordsReset:    recordsReset,

		reqControlMessage: reqControlMessage,
	}, w)
	if err != nil {
		cc.handleResponseWriteError(err)
	}
}

// handleResponseWriteError reports a failed response write and closes the
// connection unless the failure is a transient local send error (e.g. ENOBUFS)
// or a peer-unreachable error (see coapNet.IsLostDatagramError): an
// unauthenticated ICMP error must not end the session (RFC 8085 §5.2). Nor
// does a message size error (see coapNet.IsDroppedResponseError): the write
// retry clears one that an ICMP error left pending, and a response that is
// itself too large fails only its exchange.
// Over UDP such a failure is equivalent to a lost datagram (RFC 7252 §4.2),
// and the loss is recovered as one: a response to a confirmable request is
// already in the deduplication cache (RFC 7252 §4.5), so the peer's
// retransmission is answered from it, and a confirmable message this side
// sends stays in its retransmission queue (see leaveToRetransmission). The
// response to a non-confirmable request is non-confirmable and is lost, as
// a lost datagram would be (RFC 7252 §4.3). Closing the connection would
// instead discard the deduplication cache and any Block1/Block2 transfer
// state (RFC 7959 §2.5), turning a recoverable loss into a failed transfer.
func (cc *Conn) handleResponseWriteError(err error) {
	if !coapNet.IsDroppedResponseError(err) {
		cc.closeConnection()
	}
	cc.errors(fmt.Errorf(errFmtWriteResponse, err))
}

// handleHandlerWriteError handles err, if any, with which the write of the
// message of a handler, with ctx, failed.
func (cc *Conn) handleHandlerWriteError(ctx context.Context, err error) {
	switch {
	case err == nil:
	case errors.Is(err, oscore.ErrOSCORERequired):
		// A message with the token of another, protected exchange, which has
		// ended: only that message is not sent.
		cc.errors(fmt.Errorf(errFmtWriteResponse, err))
	case errors.Is(err, ErrMessageIDsInUse):
		// Only that request is not sent, as in startHandlerRequest.
		blockwise.EndContinuation(ctx, err)
		cc.errors(fmt.Errorf(errFmtWriteRequest, err))
	default:
		if coapNet.IsDroppedResponseError(err) {
			// The connection stays open.
			blockwise.EndContinuation(ctx, err)
		} else {
			cc.failContinuation(ctx, err)
		}
		cc.handleResponseWriteError(err)
	}
}

// failContinuation tells the request whose next block, a request with ctx,
// failed with err that the connection is about to be closed for err. An error
// that only tells that the connection was closed already is not the reason.
func (cc *Conn) failContinuation(ctx context.Context, err error) {
	if cc.Context().Err() != nil && coapNet.IsCancelOrCloseError(err) {
		return
	}
	blockwise.FailContinuation(ctx, err)
}

func (cc *Conn) closeConnection() {
	if errC := cc.Close(); errC != nil {
		cc.errors(fmt.Errorf("cannot close connection: %w", errC))
	}
}

func (cc *Conn) debugf(format string, args ...any) {
	if cc.debug != nil {
		cc.debug(format, args...)
	}
}

func isRequestCode(code codes.Code) bool {
	return codes.IsRequestClassCode(code)
}

func (cc *Conn) protectRequestResponseOrFallback(requestContext context.Context, req handlerRequest, response *pool.Message) bool {
	err := cc.protectResponseForRequestData(requestContext, req.token, req.observe, req.hasObserve, response)
	if err == nil {
		return true
	}
	cc.errors(fmt.Errorf(errFmtWriteResponse, err))
	errorCode := codes.InternalServerError
	if errors.Is(err, oscore.ErrPlaintextTooLarge) {
		errorCode = codes.RequestEntityTooLarge
	}
	response.SetCode(errorCode)
	response.ResetOptionsTo(nil)
	response.SetBody(nil)
	if fallbackErr := cc.protectResponseForRequestData(requestContext, req.token, req.observe, req.hasObserve, response); fallbackErr != nil {
		cc.errors(fmt.Errorf("cannot protect OSCORE error response: %w (initial response protection failed: %w)",
			fallbackErr, err))
		return false
	}
	return true
}

// ProcessReceivedMessageWithHandler calls handler for req and writes the
// response. StopReceivedMessageProcessing waits for it to return, also when it
// runs in another goroutine than the reader loop. Once received message
// processing has stopped, it releases req without calling handler, unless
// another handler is still running, as it may be waiting for this call (see
// StopReceivedMessageProcessing). A hijacked req is left to its owner.
func (cc *Conn) ProcessReceivedMessageWithHandler(req *pool.Message, handler config.HandlerFunc[*Conn]) {
	if !cc.runReceivedMessageHandler(func() { cc.processReceivedMessageWithHandler(req, handler) }) {
		cc.messagePool.ReleaseMessageIfNotHijacked(req, req.Generation())
	}
}

// withReplyRecords returns ctx, that of a received message with received, with
// what records how the message is answered while it is handled, and the receipt
// in it, or nil when it has none.
func (cc *Conn) withReplyRecords(ctx context.Context, received receipt) (context.Context, *receipt) {
	if cc.oscoreOuterBlockwise && hasOSCOREContext(ctx) {
		ctx = context.WithValue(ctx, replyProtectedContextKey{}, new(atomic.Bool))
	}
	if cc.oscoreProcessor != nil {
		ctx = context.WithValue(ctx, repeatedReplyContextKey{}, new(repeatedReply))
	}
	if cc.oscoreProcessor == nil && !hasOSCOREContext(ctx) && ctx.Value(receiptContextKey{}) == nil {
		return ctx, nil
	}
	// Also for a non-confirmable message, and on a connection without
	// OSCORE: the context may be derived from that of another message,
	// whose receipt is to stay as it is.
	handled := &receipt{id: received.id, arrival: received.arrival}
	return context.WithValue(ctx, receiptContextKey{}, handled), handled
}

func (cc *Conn) processReceivedMessageWithHandler(req *pool.Message, handler config.HandlerFunc[*Conn]) {
	receivedcontext.Restore(req)
	generation := req.Generation()
	reqCode := req.Code()
	reqType, reqMessageID := req.Type(), req.MessageID()
	reqToken := req.Token()
	qResponse := req.HasOption(message.QBlock1) || req.HasOption(message.QBlock2)
	reqObserve, reqObserveErr := req.Observe()
	received := cc.receiptOf(req)
	defer func() {
		cc.messagePool.ReleaseMessageIfNotHijacked(req, generation)
	}()
	ctx, afterWrite := responsewriter.WithPostWriteCallbacks(req.Context())
	ctx, handled := cc.withReplyRecords(ctx, received)
	req.SetContext(ctx)
	receivedcontext.Update(req)
	request := handlerRequest{
		code:       reqCode,
		typ:        reqType,
		messageID:  reqMessageID,
		received:   received,
		token:      reqToken,
		qResponse:  qResponse,
		observe:    reqObserve,
		hasObserve: reqObserveErr == nil,
		// The control message belongs to the datagram, not to the pooled message, so it outlives req.
		controlMessage: req.ControlMessage(),
	}
	resp := cc.AcquireMessage(cc.Context())
	resp.SetToken(reqToken)
	cc.setControlInformation(req.ControlMessage())

	w := responsewriter.New(resp, cc, req.Options()...)
	defer func() {
		cc.ReleaseMessage(w.Message())
	}()
	// Before the handler runs, so that a separate response that it starts is
	// protected also when it is sent before the handler returns.
	isRequest := isRequestCode(reqCode)
	var (
		requestExchange  oscore.Exchange
		protectedRequest bool
	)
	if isRequest {
		if cc.lostReceivedContext(ctx, req) {
			cc.errors(fmt.Errorf("%v: dropped a request without the context of the received one: %w", cc.RemoteAddr(), oscore.ErrOSCORERequired))
			return
		}
		var dispatch bool
		requestExchange, protectedRequest, dispatch = cc.rememberOSCORERequest(ctx, request, req.HasOption(message.OSCORE))
		if !dispatch {
			cc.errors(fmt.Errorf("%v: dropped a plaintext request with the token of a protected exchange", cc.RemoteAddr()))
			return
		}
	}
	handler(w, req)
	// A handler that a processor passes in place of the configured one is
	// not wrapped by replacingReservedClassReplies. Its reply with a code of
	// a reserved class would fail to be sent as an unprotected request on an
	// endpoint with OSCORE, and that failure closes the connection.
	replaceReservedClassReply(w, isRequestCode(reqCode), cc.RemoteAddr(), cc.errors)
	if handled != nil && reqType == message.Confirmable {
		// A processor may have set, replaced or dropped a Reset.
		cc.recordOSCOREReset(handled.id, handled.arrival, isReset(w.Message()))
	}
	// A response with code Empty is no response: a Confirmable request is
	// then acknowledged with an Empty ACK, and the response may follow.
	answered := w.Message().IsModified() && w.Message().Code() != codes.Empty
	// The request stays pending until its response is protected and the
	// observation that the response registers, ends or keeps is updated, so
	// that a notification written meanwhile never finds the request answered
	// without its observation. It ends before the response is written, as
	// the peer may reuse the token once it has the response.
	ended := !isRequest || !answered
	endPending := func() {
		if !ended {
			ended = true
			cc.endPendingOSCOREResponse(reqToken, requestExchange, protectedRequest)
		}
	}
	cc.processHandlerResponse(ctx, request, afterWrite, w, endPending)
	endPending()
}

type handlerRequest struct {
	code       codes.Code
	typ        message.Type
	messageID  int32
	received   receipt
	token      message.Token
	qResponse  bool
	observe    uint32
	hasObserve bool
	// controlMessage is the control message of the datagram that carried the request.
	controlMessage *coapNet.ControlMessage
}

// cacheFinalReply caches resp, the reply to req after the processor returned, if
// req was verified by OSCORE: the reply is protected only now. An Empty ACK never
// is, so it is cached also when a processor replaced the context.
func (cc *Conn) cacheFinalReply(requestContext context.Context, req handlerRequest, resp *pool.Message) error {
	received := handledReceipt(requestContext, req.received)
	emptyAck := isVerifiedByOSCORE(received.id) && resp.Code() == codes.Empty
	if !hasOSCOREContext(requestContext) && !emptyAck || !shouldCacheResponse(req.typ, resp) {
		return nil
	}
	resp.UpsertType(message.Confirmable)
	if !message.ValidateMID(resp.MessageID()) {
		resp.SetMessageID(cc.GetMessageID())
	}
	return cc.addOrderedResponseToCache(received.id, received.arrival, resp)
}

// limitQBlockResponse replaces response, to a request with a Q-Block option,
// with 4.13 when it does not fit in a datagram.
func (cc *Conn) limitQBlockResponse(response *pool.Message) {
	err := cc.validateQBlockDatagram(response)
	if err == nil {
		return
	}
	cc.errors(err)
	response.SetCode(codes.RequestEntityTooLarge)
	response.ResetOptionsTo(nil)
	response.SetBody(nil)
}

func (cc *Conn) processHandlerResponse(
	requestContext context.Context,
	req handlerRequest,
	afterWrite func(),
	w *responsewriter.ResponseWriter[*Conn],
	beforeWrite func(),
) {
	select {
	case <-cc.Context().Done():
		return
	default:
	}
	if !w.Message().IsModified() {
		// nothing to send
		return
	}
	if req.qResponse {
		cc.limitQBlockResponse(w.Message())
	}
	if isRequestCode(req.code) {
		cc.replaceUnprotectedReplyWithOSCOREOption(requestContext, w)
		if !cc.protectRequestResponseOrFallback(requestContext, req, w.Message()) {
			return
		}
	}
	if err := cc.cacheFinalReply(requestContext, req, w.Message()); err != nil {
		cc.closeConnection()
		cc.errors(fmt.Errorf("cannot cache protected response: %w", err))
		return
	}
	if !isRequestClassCode(w.Message().Code()) {
		// Only this connection's context may interrupt the write of a
		// response, whatever message the handler set. A request continuation
		// keeps the context of its exchange: ending that exchange abandons
		// only it.
		w.Message().SetContext(context.WithValue(cc.Context(), handlerResponseContextKey{}, answersHandled(req, w.Message())))
		// A processor may have set a message without an ID. It is a reply
		// nevertheless, see setUnusedMessageID.
		if !message.ValidateMID(w.Message().MessageID()) {
			w.Message().SetMessageID(cc.GetMessageID())
		}
	}
	if w.MessageReplaced() {
		// The message may come from another connection: send it from the
		// endpoint the received message was sent to (RFC 7252 §5.3.2 for a
		// response), not with the control message of that connection.
		w.Message().SetControlMessage(nil)
	}
	// Keep a control message the handler set on its own message.
	cc.upsertReplyControlInformation(w.Message(), req.controlMessage)
	beforeWrite()
	if !w.MessageReplaced() && isRepeatedReply(requestContext, w.Message()) {
		err := cc.session.WriteMessage(w.Message())
		if err == nil {
			afterWrite()
		}
		cc.handleHandlerWriteError(w.Message().Context(), err)
		return
	}
	err := cc.writeHandlerResponseForCode(req.code, w.Message(), afterWrite)
	cc.handleHandlerWriteError(w.Message().Context(), err)
}

func (cc *Conn) writeHandlerResponse(req, response *pool.Message, afterWrite func()) error {
	return cc.writeHandlerResponseForCode(req.Code(), response, afterWrite)
}

func (cc *Conn) writeHandlerResponseForCode(reqCode codes.Code, response *pool.Message, afterWrite func()) error {
	if !isRequestClassCode(response.Code()) {
		err := cc.writeMessageAsync(response)
		if err == nil {
			afterWrite()
		}
		return err
	}
	if response.HasOption(message.Block2) && !isRequestClassCode(reqCode) {
		return cc.queueBlock2Continuation(response, afterWrite)
	}
	if response.HasOption(message.Block2) {
		err := cc.writeMessageAsync(response)
		if err == nil {
			afterWrite()
		}
		return err
	}
	err := cc.writeMessage(response)
	if err == nil {
		afterWrite()
		return nil
	}
	if continuationAbandoned(response, err) {
		cc.debugf("udp: request continuation abandoned, its exchange ended: token=%v err=%v", response.Token(), err)
		return nil
	}
	if continuationUnanswered(err) {
		// Only the transfer ends, as a request without blocks does.
		blockwise.EndContinuation(response.Context(), err)
		if errors.Is(err, ErrMessageReset) {
			// The upload may be that of a request written with WriteMessage,
			// which has returned. The end of the retransmissions was reported
			// already (see expireMidHandler).
			cc.errors(err)
		}
		return nil
	}
	return err
}

// maxBlock2Continuations limits the notifications of a connection whose Block2
// continuation requests are being written or wait for it, apart from one of each
// observation.
const maxBlock2Continuations = 1024

// block2Continuation is a request for the next Block2 block that is not
// written yet.
type block2Continuation struct {
	request    *pool.Message
	afterWrite func()
	// notification tells that request fetches the rest of a notification, and
	// observation is then the token of the observation, which may be empty.
	notification bool
	observation  string
}

// block2ContinuationKey names the transfer that a Block2 continuation request
// belongs to. With OSCORE, the final response to an Observe registration and
// the response to its deregistration have the same token, and the requests for
// their next blocks do not wait for each other: registration is that of the
// former, and nil for the latter.
//
// A request may reuse the token of an earlier one that has ended. Its
// continuation does not wait for an acknowledgement or a slot that one of the
// earlier request still waits for: the write of that one ends with its request.
type block2ContinuationKey struct {
	token        string
	registration *udpOSCORERegistration
}

func block2ContinuationKeyOf(request *pool.Message) block2ContinuationKey {
	return block2ContinuationKey{token: string(request.Token()), registration: continuedOSCORERegistration(request)}
}

// block2Continuations holds the Block2 continuation requests of a connection.
// The peer decides how many of them are made, as each block it sends, also a
// repeated one, may cause one, and how long they wait, as an outstanding slot
// (NSTART) stays taken until it acknowledges. So one request of a transfer is
// written at a time, and of those made meanwhile only the newest is kept: it
// asks for the block that the transfer needs now.
//
// The application decides how many requests and observations it has, and one
// transfer of each is always admitted: also a registration waits for its first
// response. The peer decides how many more notifications of an observation are
// fetched, so those are limited.
type block2Continuations struct {
	mutex sync.Mutex
	// writing has the transfers with a request being written.
	writing map[block2ContinuationKey]block2ContinuationWrite
	// admitted has the observations with a transfer in writing that is not
	// limited.
	admitted map[string]struct{}
	// limited is the number of the other transfers of notifications in writing.
	limited int
}

// block2ContinuationWrite is a transfer with a request being written.
type block2ContinuationWrite struct {
	// next is the request to write after that one, or nil.
	next *block2Continuation
	// notification and observation are those of the first request, and
	// limited tells that the transfer counts for the limit.
	notification bool
	observation  string
	limited      bool
}

// add reports whether the caller has to write c now, and returns the request
// that is not written: one that c replaces, or c itself when it is of a
// notification and too many of them have a request.
func (q *block2Continuations) add(key block2ContinuationKey, c *block2Continuation) (bool, *block2Continuation) {
	q.mutex.Lock()
	defer q.mutex.Unlock()
	if write, ok := q.writing[key]; ok {
		replaced := write.next
		if replaced != nil {
			// Before c can be written and fail: only then does its failure
			// end the transfer.
			blockwise.ReplaceContinuation(replaced.request.Context())
		}
		write.next = c
		q.writing[key] = write
		return false, replaced
	}
	if q.writing == nil {
		q.writing = make(map[block2ContinuationKey]block2ContinuationWrite)
		q.admitted = make(map[string]struct{})
	}
	write := block2ContinuationWrite{notification: c.notification, observation: c.observation}
	if c.notification {
		if _, write.limited = q.admitted[c.observation]; !write.limited {
			q.admitted[c.observation] = struct{}{}
		} else {
			if q.limited >= maxBlock2Continuations {
				return false, c
			}
			q.limited++
		}
	}
	q.writing[key] = write
	return true, nil
}

// written tells that the write of a request of a transfer has ended, and
// returns the one to write next, or nil.
func (q *block2Continuations) written(key block2ContinuationKey) *block2Continuation {
	q.mutex.Lock()
	defer q.mutex.Unlock()
	write := q.writing[key]
	if c := write.next; c != nil {
		write.next = nil
		q.writing[key] = write
		return c
	}
	delete(q.writing, key)
	switch {
	case write.limited:
		q.limited--
	case write.notification:
		delete(q.admitted, write.observation)
	}
	return nil
}

// queueBlock2Continuation sends the request for the next Block2 block, after
// an earlier one of its transfer when that is still being written (see
// block2Continuations).
func (cc *Conn) queueBlock2Continuation(response *pool.Message, afterWrite func()) error {
	request := cc.AcquireMessage(response.Context())
	if err := response.Clone(request); err != nil {
		cc.ReleaseMessage(request)
		return fmt.Errorf("cannot clone Block2 continuation request: %w", err)
	}
	c := &block2Continuation{request: request, afterWrite: afterWrite}
	if cc.blockWise != nil {
		observation, notification := cc.blockWise.FetchedNotificationOf(request.Token())
		c.notification, c.observation = notification, string(observation)
	}
	write, dropped := cc.block2Continuations.add(block2ContinuationKeyOf(request), c)
	if dropped != nil {
		if dropped == c {
			cc.debugf("udp: Block2 continuation dropped, too many of them wait: token=%v", request.Token())
		}
		cc.ReleaseMessage(dropped.request)
	}
	if write {
		cc.writeBlock2Continuation(c)
	}
	return nil
}

// writeBlock2Continuation writes c from a goroutine, so that acquiring an
// outstanding slot does not block this receive loop, and then the request
// that follows it.
func (cc *Conn) writeBlock2Continuation(c *block2Continuation) {
	continuation, afterWrite := c.request, c.afterWrite
	// Acquiring an outstanding slot can wait for an ACK handled by this receive loop.
	requestContext := continuation.Context()
	if requestContext == nil {
		requestContext = cc.Context()
	}
	// The cancel is held by every write of a transmission of the
	// continuation (see writeSessionMessage), so that the end of its exchange
	// interrupts no retransmission being written either.
	continuationContext, cancel := writecontext.WithHeldCancel(requestContext)
	stopConnectionCancellation := context.AfterFunc(cc.Context(), cancel)
	continuation.SetContext(continuationContext)
	// The context of the continuation is released only once both its
	// exchange and the write of its first transmission have ended. The
	// response can end the exchange before that write returns, e.g. a DTLS
	// 1.3 write of pion/dtls/v4 returns only after its handshake state machine
	// has handled the record that is already on the wire. Canceling the
	// context then would fail a write that has sent the request, and that
	// failure closes the connection. So a first write that hangs is no
	// longer ended by the end of its exchange, only by the caller's context,
	// the connection closing or a write timeout. This is intended: a write
	// that is slow to return is better than closing a healthy connection.
	pendingCleanups := atomic.NewInt32(2)
	releaseContinuation := func() {
		if pendingCleanups.Add(-1) == 0 {
			cancel()
			stopConnectionCancellation()
		}
	}
	var cleanupOnce sync.Once
	cleanupContinuation := func() {
		cleanupOnce.Do(releaseContinuation)
	}
	// The goroutine owns only the cloned continuation and afterWrite's
	// callback state; the response it was cloned from is not accessed.
	key := block2ContinuationKeyOf(continuation)
	go func() {
		defer cc.ReleaseMessage(continuation)
		// The share of the first write is released, and the next request
		// written, once the write has ended, not after afterWrite, whose
		// callbacks may block.
		releaseFirstWrite := sync.OnceFunc(func() {
			releaseContinuation()
			if next := cc.block2Continuations.written(key); next != nil {
				cc.writeBlock2Continuation(next)
			}
		})
		defer releaseFirstWrite()
		err := cc.writeMessageAsyncWithCleanup(continuation, cleanupContinuation)
		releaseFirstWrite()
		if err != nil {
			if writecontext.ExchangeEnded(requestContext, err) {
				// The application gave up on this transfer, which RFC 7252
				// §4.2 permits for a confirmable request. Ending only this
				// exchange and keeping the connection is our choice.
				cc.debugf("udp: Block2 continuation abandoned, its transfer ended: token=%v err=%v", continuation.Token(), err)
				return
			}
			if errors.Is(err, errOSCOREContinuationSuperseded) {
				// Nothing was sent.
				cc.debugf("udp: Block2 continuation dropped: token=%v err=%v", continuation.Token(), err)
				return
			}
			cc.handleHandlerWriteError(requestContext, fmt.Errorf("cannot write Block2 continuation request: %w", err))
			return
		}
		// The handler has returned, so track the post-write callbacks on their own.
		cc.runReceivedMessageHandler(afterWrite)
	}()
}

// continuationAbandoned reports whether the synchronous request-class write at
// the end of writeHandlerResponseForCode (the next Block1 block) failed only
// because the exchange it continues has ended: its context, see
// writecontext.ExchangeEnded, or its transfer, before the peer acknowledged the
// request, see transferEndedError. A server write timeout never counts. The Block2
// continuation request is written by writeBlock2Continuation, which checks its
// transfer context the same way. A continuation that was not sent, as a later
// request superseded it (see errOSCOREContinuationSuperseded), is abandoned too.
func continuationAbandoned(continuation *pool.Message, err error) bool {
	var ended *transferEndedError
	return errors.As(err, &ended) || errors.Is(err, errOSCOREContinuationSuperseded) || writecontext.ExchangeEnded(continuation.Context(), err)
}

// continuationUnanswered reports whether err, with which the synchronous
// request-class write at the end of writeHandlerResponseForCode failed, tells
// that the peer did not acknowledge the request, or rejected it with a Reset.
// This says nothing about the connection, unlike a failed write.
func continuationUnanswered(err error) bool {
	return errors.Is(err, ErrMessageNotAcknowledged) || errors.Is(err, ErrMessageReset)
}

func (cc *Conn) handlePong(w *responsewriter.ResponseWriter[*Conn], r *pool.Message) {
	cc.sendPong(w, r)
}

// setControlInformation takes in the control message of a datagram that reached the connection: it pins
// the connection to the interface of a link-local exchange (pinInterface), and the destination of its
// first unicast datagram becomes the source of the connection's later messages, such as notifications.
//
// A connection sends from one local address, the destination of the requests it answers (RFC 7252,
// Section 5.3.2), as a notification must come from the destination of its registration (RFC 7641,
// Section 3.2). The server gives a request sent to another local address a connection of its own, so a
// later datagram never changes the source; a datagram sent to a group, which identifies no source, and
// a datagram without a control message leave it as it is.
func (cc *Conn) setControlInformation(cm *coapNet.ControlMessage) {
	cc.pinInterface(cm)
	// The source of a pinned connection is an address of its interface: a datagram that arrived on
	// another one, which the server does not give such a connection, never provides it.
	if pinned := int(cc.interfaceIndex.Load()); pinned != 0 && cm.GetIfIndex() != 0 && cm.GetIfIndex() != pinned {
		return
	}
	if src := cm.ReplySource(); src != nil {
		cc.localAddr.CompareAndSwap(nil, &src)
	}
}

// pinInterface pins a connection whose exchanges are link-local to the interface its first datagram
// arrived on, which then carries every message of the connection. An exchange is link-local when the
// peer, or the local address it is sent to, is a link-local address: such an address is reachable only
// on its own link, so routing cannot pick the interface. The server keys these connections by interface
// (or by the zone of an IPv6 peer), so only datagrams from that interface reach them, except a
// connection created by NewConn, which takes them only until it is pinned. Any datagram pins, well-formed
// or not, as it may get a reply. Messages of any other exchange follow routing, as the sender of a
// datagram chooses the interface it arrives on (see ControlMessage.ReplyIfIndex).
func (cc *Conn) pinInterface(cm *coapNet.ControlMessage) {
	if cm.GetIfIndex() == 0 {
		return
	}
	if ifIndex := cm.ReplyIfIndex(cc.remoteIP()); ifIndex != 0 {
		cc.interfaceIndex.CompareAndSwap(0, int64(ifIndex))
	}
}

// ReplyInterface returns the index of the interface a reply to a datagram received with cm leaves
// through, or 0 when routing chooses it: the interface the connection is pinned to, otherwise the
// arrival interface of a link-local exchange (see ControlMessage.ReplyIfIndex), otherwise 0. With a nil
// cm it returns the pinned interface, which carries the messages that answer no datagram.
func (cc *Conn) ReplyInterface(cm *coapNet.ControlMessage) int {
	if pinned := int(cc.interfaceIndex.Load()); pinned != 0 {
		return pinned
	}
	return cm.ReplyIfIndex(cc.remoteIP())
}

// remoteIP returns the IP address of the peer, or nil when it is unknown.
func (cc *Conn) remoteIP() net.IP {
	if cc.session == nil {
		return nil
	}
	raddr, ok := cc.session.RemoteAddr().(*net.UDPAddr)
	if !ok || raddr == nil {
		return nil
	}
	return raddr.IP
}

// keepControlMessage returns a function that gives msg, a message of the
// caller, back the control message it has now. The one that this connection sends
// it with tells the interface and the source address of this connection only, so
// it must not stay in msg: the caller may send it on another connection.
func keepControlMessage(msg *pool.Message) func() {
	cm := msg.ControlMessage()
	return func() {
		if msg.ControlMessage() != cm {
			msg.SetControlMessage(cm)
		}
	}
}

// upsertControlInformation sets the interface and the source address that msg is
// sent with, unless the caller chose them.
func (cc *Conn) upsertControlInformation(msg *pool.Message) {
	if cm := msg.ControlMessage(); cm != nil && len(cm.Dst) > 0 {
		// Only a received message has a destination. The caller forwards it, and
		// its control message tells how it came, not how to send it.
		msg.SetControlMessage(nil)
	}
	ifIndex := int(cc.interfaceIndex.Load())
	localAddrPtr := cc.localAddr.Load()
	if ifIndex < 1 && localAddrPtr == nil {
		return
	}

	var localAddr net.IP
	if localAddrPtr != nil {
		localAddr = *localAddrPtr
	}

	msg.UpsertControlMessage(&coapNet.ControlMessage{IfIndex: ifIndex, Src: localAddr})
}

func (cc *Conn) handleSpecialMessages(r *pool.Message) bool {
	cc.handleQNotificationAcknowledgement(r)
	// ping request
	if r.IsPing(false) {
		// The reply is library work on the read path, which UDP server
		// connections share, so it does not run as an active handler: counted
		// as one, a reply in progress when the connection closes would defer
		// the connection's OnClose callbacks although no handler of the user
		// runs.
		cc.processReceivedMessageWithHandler(r, cc.handlePong)
		return true
	}

	// if waits for concrete message handler
	if r.Type() != message.Acknowledgement && r.Type() != message.Reset {
		return false
	}
	if elem, ok := cc.midHandlerContainer.LoadAndDelete(r.MessageID()); ok {
		elem.stopRetransmitTimer()
		cc.acknowledgeMidElement(elem, r, elem.carriesTokenOf(r))
		// we just confirmed that message was processed for cc.writeMessage
		// the body of the message is need to be processed by the loopOverReceivedMessageQueue goroutine
		return false
	}
	if r.Type() == message.Reset && r.Code() == codes.Empty {
		cc.ReleaseMessage(r)
		return true
	}
	// separate message
	if r.IsSeparateMessage() {
		// msg was processed by token handler - just drop it.
		return true
	}
	return false
}

// acknowledgeMidElement completes elem, already removed from
// midHandlerContainer, with r, which acknowledges or resets it.
func (cc *Conn) acknowledgeMidElement(elem *midElement, r *pool.Message, matched bool) {
	r.SetMatchedByMessageID(matched)
	elem.markAnswer(r)
	elem.linkAnsweredRequest(r)
	elem.runCleanup()
	elem.ReleaseMessage(cc)
	resp := cc.AcquireMessage(cc.Context())
	resp.SetToken(r.Token())
	w := responsewriter.New(resp, cc, r.Options()...)
	defer func() {
		cc.ReleaseMessage(w.Message())
	}()
	elem.handler(w, r)
}

// claimLegacyACKBlock2Continuation accepts req, an ACK carrying a request that
// passed isLegacyACKBlock2Continuation, only if it acknowledges a pending
// Confirmable Block2 response or notification this endpoint sent: same message
// ID, same token, and a Block2 option with more blocks to come. That is the
// only message go-coap v3.9.1 and older answer with a next-block request in
// the ACK. The pending message is removed atomically, so the ACK confirms it
// and the request is processed at most once: a duplicate or a spoofed ACK
// without such a pending message is ignored and gets no response.
func (cc *Conn) claimLegacyACKBlock2Continuation(req *pool.Message) bool {
	mid := req.MessageID()
	elem, ok := cc.pendingLegacyACKBlock2(req)
	if !ok {
		return false
	}
	if !cc.removeMidHandlerIfCurrent(mid, elem) {
		return false
	}
	cc.acknowledgeMidElement(elem, req, true)
	return true
}

// pendingLegacyACKBlock2 returns the pending Confirmable Block2 block with more
// to come that req, an ACK, acknowledges by message ID and token.
func (cc *Conn) pendingLegacyACKBlock2(req *pool.Message) (*midElement, bool) {
	elem, ok := cc.midHandlerContainer.Load(req.MessageID())
	if !ok || !elem.carriesTokenOf(req) || !elem.sentBlock2WithMore() {
		return nil, false
	}
	return elem, true
}

func (cc *Conn) hasPendingLegacyACKBlock2(req *pool.Message) bool {
	_, ok := cc.pendingLegacyACKBlock2(req)
	return ok
}

func newMalformedMessageError(err error, datagram []byte, req *pool.Message) *MalformedMessageError {
	malformedErr := &MalformedMessageError{Err: err}
	if len(datagram) >= 1 && datagram[0]>>6 != 1 {
		malformedErr.InvalidVersion = true
		return malformedErr
	}
	if len(datagram) >= 4 {
		malformedErr.HasHeader = true
		malformedErr.Type = req.Type()
		malformedErr.MessageID = req.MessageID()
	}
	return malformedErr
}

func (cc *Conn) processUnknownCriticalOptions(req *pool.Message, requestSize int) (bool, error) {
	if (req.Type() != message.Confirmable && req.Type() != message.NonConfirmable) || req.Code() < codes.GET || req.Code() >= 32 {
		return false, nil
	}
	qAllowed := cc.qBlockAllowed() && qBlockCanUseUnknownCriticalOption(req)
	unknownCriticalOpts := client.GetUnknownCriticalOptionsWithQBlock(req.Options(), qAllowed)
	if (cc.oscoreProxy || cc.oscoreOuterBlockwise) && req.HasOption(message.OSCORE) {
		filtered := unknownCriticalOpts[:0]
		for _, optionID := range unknownCriticalOpts {
			if optionID != message.OSCORE {
				filtered = append(filtered, optionID)
			}
		}
		unknownCriticalOpts = filtered
	}
	if len(unknownCriticalOpts) == 0 {
		return false, nil
	}
	var err error
	if req.Type() == message.Confirmable {
		// RFC 7252 section 5.4.1: a NON message with an unrecognized critical
		// option must be rejected (section 4.3), so it is dropped without a reply.
		err = cc.respondUnknownCriticalOptions(req, unknownCriticalOpts, requestSize)
	}
	cc.ReleaseMessage(req)
	return true, err
}

func qBlockCanUseUnknownCriticalOption(req *pool.Message) bool {
	if req.HasOption(message.ProxyURI) || req.HasOption(message.ProxyScheme) ||
		req.HasOption(message.Block1) || req.HasOption(message.Block2) {
		return false
	}
	if !req.HasOption(message.Observe) {
		return true
	}
	if req.Code() != codes.GET && req.Code() != codes.FETCH {
		return false
	}
	return req.Code() != codes.GET || !req.HasOption(message.QBlock1)
}

func (cc *Conn) Process(cm *coapNet.ControlMessage, datagram []byte) error {
	return cc.process(cm, datagram, false)
}

// ProcessNonBlocking processes a datagram without blocking when the received
// message queue is full. In that case the message is dropped and
// ErrReceivedMessageQueueFull is returned. It must not be called concurrently
// with itself or with Process on the same connection: it checks the queue
// before it commits receive state, which relies on being its only producer.
func (cc *Conn) ProcessNonBlocking(cm *coapNet.ControlMessage, datagram []byte) error {
	return cc.process(cm, datagram, true)
}

func (cc *Conn) process(cm *coapNet.ControlMessage, datagram []byte, nonBlocking bool) error {
	if cc.oscoreOuterBlockwiseErr != nil {
		return cc.oscoreOuterBlockwiseErr
	}
	// Pinned before any path answers the datagram, such as an RST to a malformed message or a reply to
	// an OSCORE request that cannot be processed.
	cc.pinInterface(cm)
	if pkgMath.CastTo[uint32](len(datagram)) > cc.session.MaxMessageSize() {
		return fmt.Errorf("max message size(%v) was exceeded %v", cc.session.MaxMessageSize(), len(datagram))
	}
	req := cc.AcquireMessage(cc.Context())
	_, err := req.UnmarshalWithDecoder(coder.DefaultCoder, datagram)
	if err != nil {
		malformedErr := newMalformedMessageError(err, datagram, req)
		cc.ReleaseMessage(req)
		return malformedErr
	}
	req.SetControlMessage(cm)
	req.SetSequence(cc.Sequence())
	if isQMulticastRequest(req, cm) {
		if cc.oscoreProcessor != nil {
			cc.ReleaseMessage(req)
			return oscore.ErrUnsupportedOption
		}
		cc.ReleaseMessage(req)
		return nil
	}
	if cc.ignoresRequestInAcknowledgement(req) {
		cc.ReleaseMessage(req)
		return nil
	}
	if isQRequestInAckOrReset(req) {
		cc.ReleaseMessage(req)
		return nil
	}
	if rejected, rejectErr := cc.rejectInvalidMessage(req); rejected {
		return rejectErr
	}
	bypass, dropped := cc.dropForFullQueue(req, nonBlocking)
	if dropped {
		return ErrReceivedMessageQueueFull
	}
	// A reservation that the message does not take is returned on any path.
	defer bypass.release()
	if cc.processIncomingOSCOREMessage(req, datagram) {
		return nil
	}
	// The monitor runs before the unrecognized critical option check, so its
	// drop or error verdict also applies to a request that would get a 4.02
	// Bad Option (CON) or be dropped silently (NON). A message that ends
	// above never reaches it (see WithRequestMonitor).
	if accepted, err := cc.monitorRequest(req); !accepted {
		return err
	}
	if handled, processErr := cc.processUnknownCriticalOptions(req, len(datagram)); handled {
		return processErr
	}
	return cc.enqueueIncomingRequest(req, requestDigest(datagram), nonBlocking, bypass)
}

// monitorRequest runs the request monitor, if one is set, and reports whether
// req is to be processed; if not, it has released req.
func (cc *Conn) monitorRequest(req *pool.Message) (bool, error) {
	if cc.requestMonitor == nil {
		// Nothing runs here, so the read path, which UDP server connections
		// share, does not count as an active handler.
		return true, nil
	}
	// A monitor is application code, so it runs as an active handler.
	var drop bool
	var monitorErr error
	if !cc.runReceivedMessageHandler(func() { drop, monitorErr = cc.requestMonitor(cc, req) }) {
		cc.ReleaseMessage(req)
		return false, nil
	}
	if monitorErr != nil {
		cc.ReleaseMessage(req)
		return false, fmt.Errorf("request monitor: %w", monitorErr)
	}
	if drop {
		cc.ReleaseMessage(req)
		return false, nil
	}
	return true, nil
}

// dropForFullQueue drops req, if it is processed without blocking and the
// received message queue is full, and reports whether it did. It drops before
// OSCORE replay and response state, message ID handlers or pending message
// records are updated, so that a retransmission of the dropped message is
// processed as new once the queue drains. An empty message (a ping, an ACK or
// a Reset) is handled on the read path, by handleSpecialMessages or its
// message ID handler, so it is never dropped here: otherwise a peer would get
// no answer to its ping and its ACKs of our confirmable messages would be
// lost.
//
// Nor is a piggybacked response to a confirmable request of ours (see
// answersPendingRequest) while a reservation to handle it outside the queue
// is available: dropForFullQueue returns that reservation. Without one, the
// response is dropped too, before its message ID handler is removed, so the
// request is still retransmitted.
func (cc *Conn) dropForFullQueue(req *pool.Message, nonBlocking bool) (*fullQueueBypass, bool) {
	if !nonBlocking || req.Code() == codes.Empty || !cc.receivedMessageQueueFull() {
		return nil, false
	}
	if cc.answersPendingRequest(req) {
		if bypass := cc.reserveFullQueueBypass(); bypass != nil {
			return bypass, false
		}
	}
	cc.ReleaseMessage(req)
	return nil, true
}

// maxFullQueueBypasses bounds the piggybacked responses of a connection that
// are handled outside its full received message queue at once. A response
// beyond it is dropped with its request still pending, so the request is
// retransmitted and its response comes again.
const maxFullQueueBypasses = 8

// fullQueueBypass is a reservation to handle one piggybacked response in a
// goroutine of its own while the received message queue is full.
type fullQueueBypass struct {
	cc   *Conn
	held bool
}

// reserveFullQueueBypass returns a reservation, or nil when
// maxFullQueueBypasses responses are being handled.
func (cc *Conn) reserveFullQueueBypass() *fullQueueBypass {
	if cc.fullQueueBypasses.Add(1) > maxFullQueueBypasses {
		cc.fullQueueBypasses.Add(-1)
		return nil
	}
	return &fullQueueBypass{cc: cc, held: true}
}

// release returns the reservation unless it was taken by takeOver. It may be
// called on a nil reservation and more than once.
func (b *fullQueueBypass) release() {
	if b == nil || !b.held {
		return
	}
	b.held = false
	b.cc.fullQueueBypasses.Add(-1)
}

// takeOver hands the reservation over to the goroutine handling the
// response, which calls the returned function when it is done.
func (b *fullQueueBypass) takeOver() func() {
	b.held = false
	return func() { b.cc.fullQueueBypasses.Add(-1) }
}

// receivedMessageQueueFull reports whether a non-blocking enqueue would fail.
// The connection's receive path is the only producer of the queue, so a queue
// with free capacity cannot become full before the message is enqueued. The
// queue always has a buffer (see ReceivedMessageQueueSize defaults).
func (cc *Conn) receivedMessageQueueFull() bool {
	return cc.receivedMessageReader.QueueFull()
}

// answersPendingRequest reports whether req is a piggybacked response (RFC
// 7252 §5.2.1) to a confirmable request this endpoint sent and still waits
// for: an ACK with a response code, the message ID of that request and its
// token. The peer does not retransmit an ACK, so the response should not be
// dropped for a full received message queue: the peer may have changed state
// and would then have to answer the retransmitted request from its
// deduplication state (RFC 7252 §4.5), which it may not keep, or it may have
// closed the session meanwhile, as a device does after a factory reset. An
// ACK of a confirmable response of ours, such as a notification, carries no
// response, so it does not qualify.
func (cc *Conn) answersPendingRequest(req *pool.Message) bool {
	if req.Type() != message.Acknowledgement || req.Code() == codes.Empty || isRequestClassCode(req.Code()) {
		return false
	}
	elem, ok := cc.midHandlerContainer.Load(req.MessageID())
	return ok && elem.answeredByPiggybackedResponse(req)
}

func (cc *Conn) enqueueIncomingRequest(req *pool.Message, digest uint64, nonBlocking bool, bypass *fullQueueBypass) error {
	if hasQBlock(req) {
		cc.qBlockPeerProgress()
	}
	if isRequestInAcknowledgement(req) && !cc.claimLegacyACKBlock2Continuation(req) {
		if cc.debug != nil {
			cc.debugf("udp receive: ignoring legacy ACK Block2 continuation whose pending Block2 block is gone: code=%v mid=%d token=%x", req.Code(), req.MessageID(), req.Token())
		}
		cc.ReleaseMessage(req)
		return nil
	}
	cc.inactivityMonitor.Notify()
	if cc.handleSpecialMessages(req) {
		return nil
	}
	if req.MatchedByMessageID() && req.IsSeparateMessage() {
		// Its message ID handler has handled the empty ACK and the reader loop
		// would only drop it. Queuing it would count that library work as an
		// active handler: if the connection closed meanwhile, its OnClose
		// callbacks would wait for it, although no handler of the user runs.
		cc.ReleaseMessage(req)
		return nil
	}
	if req.Type() == message.Confirmable || req.Type() == message.NonConfirmable {
		id := cc.receivedMessageID(req)
		duplicate, err := cc.addPendingMessage(id, req.Sequence(), digest, time.Now())
		if err != nil {
			cc.ReleaseMessage(req)
			cc.errors(err)
			return nil
		}
		if !cc.admitDuplicate(req, digest, duplicate) {
			cc.deletePendingMessage(id, req.Sequence())
			cc.ReleaseMessage(req)
			return nil
		}
	}
	return cc.pushReceivedMessage(req, nonBlocking, bypass)
}

// admitDuplicate decides, when req is received, whether it is a duplicate
// (RFC 7252 §4.5), and reports whether to queue it. A duplicate is marked, so
// that it is never processed again, however long it waits in the queue.
//
// A duplicate of a message still being processed (pending) is ignored, unless
// its response is already cached: then it is answered from the cache, as a
// peer that got the response may repeat the request before processing of the
// original returned. With the default cache, a message whose response is
// cached, or was evicted and its tombstone is live, is a duplicate too. Only a
// copy of the request is answered with its response or Empty ACK: another
// request with that message ID is ignored. Once the response was evicted, only
// the message ID is known, and any request with it counts as a copy. A message
// that OSCORE verified never is a duplicate (see isVerifiedByOSCORE).
func (cc *Conn) admitDuplicate(req *pool.Message, digest uint64, pending bool) bool {
	if isVerifiedByOSCORE(cc.receivedMessageID(req)) {
		return true
	}
	state, answered := cc.answeredRequest(req.MessageID(), time.Now())
	if isRequestClassCode(req.Code()) && !isCopy(answered, digest) {
		return false
	}
	if state == responseUnknown && pending && !cc.tracksResponses() && cc.hasCachedResponse(req.MessageID()) {
		// A custom cache tells only by a lookup.
		state = responseCached
	}
	if state != responseUnknown {
		markDuplicate(req, isEmptyAckState(state))
		return true
	}
	return !pending
}

// pushReceivedMessage queues req for the handlers. Without blocking, it
// returns ErrReceivedMessageQueueFull when the queue is full. A message that
// is not queued is released and its pending record removed, so that its
// retransmission is processed as new.
//
// With a bypass reservation (see dropForFullQueue), a piggybacked response
// that its message ID handler matched to our request is handled in a
// goroutine of its own instead, so that the read path still does not wait for
// busy handlers. It may therefore be handled before messages queued earlier.
// Whether it matched is decided by handleSpecialMessages, which removed that
// handler: a response whose handler expired meanwhile is dropped as before.
func (cc *Conn) pushReceivedMessage(req *pool.Message, nonBlocking bool, bypass *fullQueueBypass) error {
	reqID, sequence := cc.receivedMessageID(req), req.Sequence()
	var full bool
	if nonBlocking {
		var queued bool
		if queued, full = cc.receivedMessageReader.TryPush(cc.Context(), req); queued {
			return nil
		}
		if full && bypass != nil && req.MatchedByMessageID() {
			return cc.handleOutsideQueue(req, bypass)
		}
	} else if cc.receivedMessageReader.Push(cc.Context(), req) {
		return nil
	}
	// An empty message, such as a Reset its message ID handler has already
	// handled, only notifies the handlers: losing it is not a dropped message.
	empty := req.Code() == codes.Empty
	cc.deletePendingMessage(reqID, sequence)
	cc.ReleaseMessage(req)
	if full && !empty {
		return ErrReceivedMessageQueueFull
	}
	return nil
}

// handleOutsideQueue handles req, a piggybacked response matched to our
// request, in a goroutine of its own. Its request is already acknowledged, so
// when dispatch has stopped, as the connection closes, req is released
// without an error: it is not a dropped message that the peer would repeat.
func (cc *Conn) handleOutsideQueue(req *pool.Message, bypass *fullQueueBypass) error {
	done := bypass.takeOver()
	if cc.receivedMessageReader.GoHandler(func() {
		defer done()
		cc.ProcessReceivedMessage(req)
	}) {
		return nil
	}
	done()
	cc.ReleaseMessage(req)
	return nil
}

func (cc *Conn) processIncomingOSCOREMessage(req *pool.Message, datagram []byte) bool {
	if cc.oscoreProcessor == nil {
		return false
	}
	if req.Code() == codes.Empty && (req.Type() == message.Acknowledgement || req.Type() == message.Reset) {
		// An Empty ACK or RST is never protected. One with code 0.00 that is
		// not Empty has already been ignored in process.
		return false
	}
	if cc.oscoreOuterBlockwise && (req.HasOption(message.Block1) || req.HasOption(message.Block2)) {
		cc.normalizeOuterBlockwiseCode(req)
		if cc.isWholeContinuationReply(req) {
			return cc.processIncomingOSCOREResponse(req, datagram)
		}
		return false
	}
	if cc.isOSCORERequestMessage(req) {
		return cc.processIncomingOSCORERequestMessage(req, datagram)
	}
	if cc.isOSCOREResponseMessage(req) {
		return cc.processIncomingOSCOREResponse(req, datagram)
	}
	return false
}

// isWholeContinuationReply reports whether req is a protected response without
// Block2 to a request that fetches the rest of a notification. It needs no
// reassembly, as its Block1 option means nothing there, so OSCORE verifies it
// before it ends that request.
func (cc *Conn) isWholeContinuationReply(req *pool.Message) bool {
	return codes.IsResponseClassCode(req.Code()) && req.HasOption(message.OSCORE) && !req.HasOption(message.Block2) &&
		cc.blockWise != nil && cc.blockWise.FetchesNotification(req.Token())
}

func (cc *Conn) isOSCOREResponseMessage(req *pool.Message) bool {
	return codes.IsResponseClassCode(req.Code()) ||
		req.HasOption(message.OSCORE) || cc.requiresOSCOREResponse(req.Token())
}

func (cc *Conn) isOSCORERequestMessage(req *pool.Message) bool {
	if req.HasOption(message.OSCORE) {
		start, end, err := req.Options().Find(message.OSCORE)
		if err != nil || end-start != 1 {
			return codes.IsRequestClassCode(req.Code())
		}
		option, err := oscore.UnmarshalOption(req.Options()[start].Value)
		if err == nil {
			return option.SenderIDSet
		}
		return codes.IsRequestClassCode(req.Code())
	}
	// A message without the OSCORE option is a request by its code alone, so
	// that every one meets the plaintext policy. The peer picks its token, also
	// one that awaits a protected response, and that state may end at any time.
	return codes.IsRequestClassCode(req.Code())
}

func (cc *Conn) normalizeOuterBlockwiseCode(req *pool.Message) {
	if req.HasOption(message.OSCORE) {
		start, end, err := req.Options().Find(message.OSCORE)
		if err != nil || end-start != 1 {
			return
		}
		option, err := oscore.UnmarshalOption(req.Options()[start].Value)
		if err != nil {
			return
		}
		if option.SenderIDSet && req.Code() >= codes.Created && req.Code() < 192 {
			req.SetCode(codes.POST)
		} else if !option.SenderIDSet && req.Code() >= codes.GET && req.Code() <= codes.IPATCH {
			req.SetCode(codes.Content)
		}
	}
}

func (cc *Conn) processIncomingOSCOREResponse(req *pool.Message, datagram []byte) bool {
	protectedConfirmable := req.Type() == message.Confirmable && req.HasOption(message.OSCORE)
	if protectedConfirmable {
		handled, err := cc.processIncomingOSCOREResponseRetransmission(req, datagram)
		if err != nil {
			cc.ReleaseMessage(req)
			cc.errors(fmt.Errorf("cannot acknowledge duplicate OSCORE response: %w", err))
			return true
		}
		if handled {
			cc.ReleaseMessage(req)
			return true
		}
	}
	var reused *udpOSCOREMessage
	sender, err := cc.unprotectResponseOfSender(req, func(sender *oscore.Context) error {
		if protectedConfirmable {
			reused = cc.reusedByOSCOREResponseOf(req, sender)
		}
		if reused != nil {
			return errOSCOREResponseMessageIDReused
		}
		return nil
	})
	if reused != nil {
		cc.errors(cc.refuseReusedOSCOREResponse(req, *reused))
		cc.ReleaseMessage(req)
		return true
	}
	if err != nil {
		cc.refuseIncomingOSCOREResponse(req, err)
		cc.ReleaseMessage(req)
		return true
	}
	if protectedConfirmable {
		cc.recordIncomingOSCOREResponse(req, sender, datagram)
	}
	return false
}

// refuseIncomingOSCOREResponse answers req, a response refused with err, if it
// needs an answer, and reports err, unless req only repeats a plaintext response
// that was accepted. If a protected request uses the token of the repeat by now,
// err is reported too: nothing tells that req is genuine. A repeat recognized
// before OSCORE refuses it does not get here, such as one with a Block option in
// Outer Block-wise or an error that may come unprotected.
func (cc *Conn) refuseIncomingOSCOREResponse(req *pool.Message, err error) {
	if handled, ackErr := cc.acknowledgeEvictedOSCOREResponse(req, err); handled {
		if ackErr != nil {
			cc.errors(fmt.Errorf("cannot acknowledge duplicate OSCORE response: %w", ackErr))
		}
		return
	}
	if !req.HasOption(message.OSCORE) && req.Type() == message.Confirmable && cc.isAcknowledgedMessageID(req.MessageID()) {
		// The Empty ACK of the accepted one was lost: it is sent again (RFC 7252
		// section 4.2). A response with content is not repeated.
		if ackErr := cc.retransmitCachedOSCOREAcknowledgment(req, true); ackErr != nil {
			cc.errors(fmt.Errorf("cannot acknowledge duplicate plaintext response: %w", ackErr))
		}
		if errors.Is(err, errUnexpectedPlaintextResponse) {
			return
		}
	} else if resetErr := cc.rejectRefusedPlaintextResponse(req); resetErr != nil {
		cc.errors(fmt.Errorf("cannot reject plaintext response: %w", resetErr))
	}
	cc.errors(fmt.Errorf("cannot unprotect OSCORE response: %w", err))
}

// acknowledgeEvictedOSCOREResponse sends the Empty ACK again to resp, a
// protected response refused with err, if it is a copy of one that was
// acknowledged but is no longer recorded, as too many followed it. OSCORE refuses
// such a copy as a replay, or as its request has ended.
func (cc *Conn) acknowledgeEvictedOSCOREResponse(resp *pool.Message, err error) (bool, error) {
	if !resp.HasOption(message.OSCORE) || resp.Type() != message.Confirmable ||
		!errors.Is(err, oscore.ErrReplay) && !errors.Is(err, oscore.ErrNoSecurityContext) {
		return false, nil
	}
	cc.oscoreMu.Lock()
	state := cc.oscoreResponses.evictedState(resp.MessageID(), time.Now())
	cc.oscoreMu.Unlock()
	if state != responseEvictedEmptyAck {
		return false, nil
	}
	return true, cc.retransmitCachedOSCOREAcknowledgment(resp, true)
}

func (cc *Conn) processIncomingOSCORERequestMessage(req *pool.Message, datagram []byte) bool {
	drop, err := cc.processIncomingOSCORERequest(req, datagram)
	if err != nil {
		cc.ReleaseMessage(req)
		cc.errors(fmt.Errorf("cannot process incoming OSCORE request: %w", err))
		return true
	}
	if drop || req.Code() == codes.Empty {
		cc.ReleaseMessage(req)
		return true
	}
	return false
}

func (cc *Conn) processIncomingOSCOREResponseRetransmission(req *pool.Message, datagram []byte) (bool, error) {
	digest := sha256.Sum256(datagram)
	now := time.Now()
	cc.oscoreMu.Lock()
	known := cc.oscoreResponses.copyOf(req.MessageID(), digest, now)
	if known == nil {
		known = cc.reusedByOSCOREResponseLocked(req, now)
	}
	if known == nil {
		cc.oscoreMu.Unlock()
		return false, nil
	}
	cached := *known
	cc.oscoreMu.Unlock()
	if cached.digest != digest {
		return true, cc.refuseReusedOSCOREResponse(req, cached)
	}
	if cached.rejected {
		return true, cc.repeatReset(req)
	}
	return true, cc.retransmitCachedOSCOREAcknowledgment(req, cached.replied)
}

// reusedByOSCOREResponseLocked returns the verified response whose message ID
// resp, a different one, reuses, or nil. A response of another sender than the
// one that the request with its token was sent to does not count. If the
// observation with the token is canceled with another context than it was
// registered with, only the verification of resp tells its sender (see
// reusedByOSCOREResponseOf). Without such a request, resp may be a copy of an
// evicted response that got an Empty ACK, which is then sent again once OSCORE
// refuses resp (see acknowledgeEvictedOSCOREResponse). The caller holds oscoreMu.
func (cc *Conn) reusedByOSCOREResponseLocked(resp *pool.Message, now time.Time) *udpOSCOREMessage {
	if exchange, ok := cc.oscoreExchanges[oscore.ExchangeTrackerKey(resp.Token())]; ok {
		if exchange.cancelContext != nil && exchange.cancelContext != exchange.context {
			return nil
		}
		return cc.oscoreResponses.ofSender(resp.MessageID(), exchange.context, now)
	}
	if cc.oscoreResponses.evictedState(resp.MessageID(), now) == responseEvictedEmptyAck {
		return nil
	}
	return cc.oscoreResponses.find(resp.MessageID(), now, func(*udpOSCOREMessage) bool { return true })
}

// reusedByOSCOREResponseOf returns a copy of the verified response of sender whose
// message ID resp, another response that sender protected, reuses, or nil.
func (cc *Conn) reusedByOSCOREResponseOf(resp *pool.Message, sender *oscore.Context) *udpOSCOREMessage {
	cc.oscoreMu.Lock()
	defer cc.oscoreMu.Unlock()
	known := cc.oscoreResponses.ofSender(resp.MessageID(), sender, time.Now())
	if known == nil {
		return nil
	}
	reused := *known
	return &reused
}

// errOSCOREResponseMessageIDReused refuses a response with the message ID of
// another one of its sender.
var errOSCOREResponseMessageIDReused = fmt.Errorf("%w: Message ID reused for different protected response", oscore.ErrInvalidOSCOREMessage)

// refuseReusedOSCOREResponse acknowledges resp if reused, the response whose
// message ID it reuses, was acknowledged, and returns the error to report.
func (cc *Conn) refuseReusedOSCOREResponse(resp *pool.Message, reused udpOSCOREMessage) error {
	return errors.Join(errOSCOREResponseMessageIDReused, cc.retransmitCachedOSCOREAcknowledgment(resp, reused.replied))
}

// repeatReset sends the Reset that rejected the confirmable message req again,
// for a copy of req (RFC 7252 section 4.5).
func (cc *Conn) repeatReset(req *pool.Message) error {
	resp := cc.AcquireMessage(req.Context())
	defer cc.ReleaseMessage(resp)
	resp.SetCode(codes.Empty)
	resp.SetType(message.Reset)
	resp.SetMessageID(req.MessageID())
	resp.SetControlMessage(cc.responseControlMessage(req.ControlMessage()))
	return cc.session.WriteMessage(resp)
}

// retransmitCachedOSCOREAcknowledgment sends the Empty ACK to a retransmitted
// protected CON response req again, if acknowledged reports that the first copy
// got one. The response cache does not tell: it may have evicted the ACK while
// the response is still tracked, or hold that of an earlier response with the
// same message ID.
func (cc *Conn) retransmitCachedOSCOREAcknowledgment(req *pool.Message, acknowledged bool) error {
	if !acknowledged {
		return nil
	}
	resp := cc.AcquireMessage(req.Context())
	defer cc.ReleaseMessage(resp)
	setEmptyAcknowledgementMessage(resp, req.MessageID())
	resp.SetControlMessage(cc.responseControlMessage(req.ControlMessage()))
	return cc.session.WriteMessage(resp)
}

// responseControlMessage returns the control message of a direct reply to a datagram received with request.
func (cc *Conn) responseControlMessage(request *coapNet.ControlMessage) *coapNet.ControlMessage {
	if request == nil {
		return nil
	}
	return &coapNet.ControlMessage{IfIndex: cc.ReplyInterface(request), Src: request.ReplySource()}
}

// upsertReplyControlInformation sets the control message of a direct reply to a datagram received with
// request, unless msg has one. Unlike upsertControlInformation, it leaves through the arrival interface
// of a datagram sent to a link-local address, without pinning the connection to it.
func (cc *Conn) upsertReplyControlInformation(msg *pool.Message, request *coapNet.ControlMessage) {
	if request == nil {
		cc.upsertControlInformation(msg)
		return
	}
	reply := cc.responseControlMessage(request)
	if reply.IfIndex < 1 && reply.Src == nil {
		return
	}
	msg.UpsertControlMessage(reply)
}

// recordIncomingOSCOREResponse remembers resp, a confirmable response that
// OSCORE verified with the context sender, to recognize its copies, and tells
// resp its arrival.
func (cc *Conn) recordIncomingOSCOREResponse(resp *pool.Message, sender *oscore.Context, datagram []byte) {
	cc.oscoreMu.Lock()
	cc.oscoreResponseArrivals++
	arrival := cc.oscoreResponseArrivals
	received := &udpOSCOREMessage{
		mid:     resp.MessageID(),
		digest:  sha256.Sum256(datagram),
		arrival: arrival,
		sender:  sender,
	}
	cc.oscoreResponses.add(received)
	cc.oscoreResponses.keep(received, time.Now())
	cc.oscoreMu.Unlock()
	resp.SetContext(context.WithValue(resp.Context(), udpOSCOREResponseArrivalContextKey{}, arrival))
}

// oscoreMessagesOfLocked returns the records to which the message id, a number
// that receivedMessageID returned for a message that OSCORE verified, belongs,
// and its message ID. The caller holds oscoreMu.
func (cc *Conn) oscoreMessagesOfLocked(id int32) (*udpOSCOREMessages, int32) {
	if id >= verifiedResponseID(0) {
		return &cc.oscoreResponses, id - verifiedResponseID(0)
	}
	return &cc.oscoreRequests, id - verifiedMessageID(0)
}

// isReset reports whether the reply m is a Reset to be sent.
func isReset(m *pool.Message) bool {
	return m.IsModified() && m.Type() == message.Reset && m.Code() == codes.Empty
}

// recordOSCOREReset records, as addOrderedResponseToCache does for a reply,
// whether the confirmable message id is rejected with a Reset. The Reset is not
// cached: it is built anew for a copy of the message. A later message with that
// message ID, which has another arrival, is not rejected with it.
func (cc *Conn) recordOSCOREReset(id int32, arrival uint64, rejected bool) {
	if cc.oscoreProcessor == nil || !isVerifiedByOSCORE(id) {
		return
	}
	cc.oscoreMu.Lock()
	defer cc.oscoreMu.Unlock()
	messages, mid := cc.oscoreMessagesOfLocked(id)
	if received := messages.ofArrival(mid, arrival); received != nil {
		received.rejected = rejected
	}
}

// isQMulticastRequest reports a request with Q-Block2 sent to a group, which
// RFC 9177 section 4.8 requires to ignore for a multicast group. A request
// sent to a broadcast address is treated the same: it reaches a group of
// servers as well, and RFC 7252 section 8 carries multicast requests over
// IPv4 broadcast too.
func isQMulticastRequest(req *pool.Message, cm *coapNet.ControlMessage) bool {
	return req.Code() >= codes.GET && req.Code() < 32 && req.HasOption(message.QBlock2) && cm.IsGroup()
}

// ignoresRequestInAcknowledgement reports whether req is an ACK that carries
// a request and is silently ignored (RFC 7252 §4.2). Only when
// LegacyACKBlock2Continuation is enabled is the next-block request that
// go-coap v3.9.1 and older send in an ACK processed as a request; it must also
// acknowledge a pending Block2 block (see claimLegacyACKBlock2Continuation).
func (cc *Conn) ignoresRequestInAcknowledgement(req *pool.Message) bool {
	if !isRequestInAcknowledgement(req) {
		return false
	}
	if cc.legacyACKBlock2Continuation {
		// The pending block is only looked up here, so that an ACK that
		// cannot be claimed never reaches the request monitor; it is claimed
		// after the monitor, in enqueueIncomingRequest, so that an ACK the
		// monitor drops leaves the block pending.
		if isLegacyACKBlock2Continuation(req) && cc.hasPendingLegacyACKBlock2(req) {
			return false
		}
		if cc.debug != nil {
			cc.debugf("udp receive: ignoring ACK carrying a request that is not a legacy Block2 continuation of a pending Block2 block (RFC 7252 §4.2): code=%v mid=%d token=%x", req.Code(), req.MessageID(), req.Token())
		}
		return true
	}
	if cc.debug != nil && req.HasOption(message.Block2) {
		cc.debugf("udp receive: ignoring ACK carrying a request with Block2 (RFC 7252 §4.2); peers such as go-coap v3.9.1 and older need options.WithLegacyACKBlock2Continuation: code=%v mid=%d token=%x", req.Code(), req.MessageID(), req.Token())
	}
	return true
}

// isRequestInAcknowledgement reports an ACK that carries a request.
func isRequestInAcknowledgement(req *pool.Message) bool {
	return req.Type() == message.Acknowledgement && codes.IsRequestClassCode(req.Code())
}

// isLegacyACKBlock2Continuation reports whether req, an Acknowledgement that
// carries a request, has the shape of the next-block request that go-coap
// v3.9.1 and older send in the ACK of a Confirmable Block2 response or
// notification: a Block2 option that asks for a later block (NUM > 0), no
// Block1 option, no payload and no unknown critical option, which also
// rejects a repeated Block2 option (RFC 7252 §5.4.5). It is consulted only
// when Config.LegacyACKBlock2Continuation is enabled;
// claimLegacyACKBlock2Continuation then checks that it acknowledges a pending
// Block2 block.
func isLegacyACKBlock2Continuation(req *pool.Message) bool {
	if req.HasOption(message.Block1) {
		// go-coap v3.9.1 removes Block1 from the next-block request.
		return false
	}
	block, err := req.GetOptionUint32(message.Block2)
	if err != nil {
		return false
	}
	if _, num, _, err := blockwise.DecodeBlockOption(block); err != nil || num == 0 {
		return false
	}
	if size, err := req.BodySize(); err != nil || size > 0 {
		return false
	}
	return len(client.GetUnknownCriticalOptions(req.Options())) == 0
}

// isQRequestInAckOrReset reports a Q-Block request that is neither CON nor NON.
// The request type selects how the response body is paced, by ACKs or by
// NON_TIMEOUT, so a request carried by an ACK or RST must not start a transfer;
// it is silently ignored (RFC 7252 section 4.2).
func isQRequestInAckOrReset(req *pool.Message) bool {
	return req.Code() >= codes.GET && req.Code() < 32 && hasQBlock(req) &&
		req.Type() != message.Confirmable && req.Type() != message.NonConfirmable
}

// rejectInvalidMessage releases req and reports true if RFC 7252 requires it
// to be rejected before any processing. A Confirmable message with code 0.00
// that is not Empty is returned as a MalformedMessageError, so that the
// session rejects it with an Empty RST, as it does a Confirmable message that
// cannot be decoded (RFC 7252 §4.1, §4.2). The messages of
// isSilentlyIgnoredMessage are dropped without an error.
func (cc *Conn) rejectInvalidMessage(req *pool.Message) (bool, error) {
	if isMalformedEmptyConfirmable(req) || isReservedClassConfirmable(req) {
		err := ErrMalformedEmptyMessage
		if req.Code() != codes.Empty {
			err = ErrReservedCodeClass
		}
		malformedErr := &MalformedMessageError{
			Err:       err,
			Type:      message.Confirmable,
			MessageID: req.MessageID(),
			HasHeader: true,
		}
		cc.ReleaseMessage(req)
		return true, malformedErr
	}
	if isSilentlyIgnoredMessage(req) {
		cc.ReleaseMessage(req)
		return true, nil
	}
	return false, nil
}

// isSilentlyIgnoredMessage reports whether req is a message that RFC 7252
// requires to be rejected by silently ignoring it (§4.2, §4.3):
//   - an Acknowledgement carrying a code with a reserved class: 1.xx, 6.xx or
//     7.xx (§12.1);
//   - a Reset that is not Empty;
//   - an Acknowledgement with code 0.00 that is not Empty;
//   - a Non-confirmable message with code 0.00, as a Non-confirmable message
//     must not be Empty (§4.3);
//   - a Non-confirmable message whose code has a reserved class.
//
// An Empty message is the 4-byte header alone (§4.1): one with code 0.00 that
// has a token, options or a payload is a message format error. Such messages
// must not complete a pending Confirmable message, reach any handler or
// request monitor, or provoke an Acknowledgement or Reset. Acknowledgements
// carrying request-class codes are handled separately in process.
func isSilentlyIgnoredMessage(req *pool.Message) bool {
	code := req.Code()
	switch req.Type() {
	case message.Acknowledgement:
		if code == codes.Empty {
			return !isEmptyMessage(req)
		}
		return !codes.IsRequestClassCode(code) && !codes.IsResponseClassCode(code)
	case message.Reset:
		return code != codes.Empty || !isEmptyMessage(req)
	case message.NonConfirmable:
		return code == codes.Empty || isReservedCodeClass(code)
	default:
		return false
	}
}

// isReservedCodeClass reports whether code has a reserved class, 1.xx, 6.xx or
// 7.xx (RFC 7252 §12.1): a message with it is neither a request, a response
// nor Empty, so it is a message format error (§4.2, §4.3). Such a message
// never reaches a handler, so it cannot bypass the OSCORE plaintext policy,
// which applies to requests.
func isReservedCodeClass(code codes.Code) bool {
	return code != codes.Empty && !codes.IsRequestClassCode(code) && !codes.IsResponseClassCode(code)
}

// isReservedClassConfirmable reports whether req is a Confirmable message
// whose code has a reserved class. It is rejected with a Reset (RFC 7252 §4.2).
func isReservedClassConfirmable(req *pool.Message) bool {
	return req.Type() == message.Confirmable && isReservedCodeClass(req.Code())
}

// isMalformedEmptyConfirmable reports whether req is a Confirmable message
// with code 0.00 that is not Empty. It is not a CoAP ping, and RFC 7252 §4.1
// requires it to be rejected as a message format error, which for a
// Confirmable message is a Reset (§4.2).
func isMalformedEmptyConfirmable(req *pool.Message) bool {
	return req.Type() == message.Confirmable && req.Code() == codes.Empty && !isEmptyMessage(req)
}

// isEmptyMessage reports whether req carries nothing after its Message ID: no
// token, no options and no payload. It is meant for decoded messages: the
// decoder rejects a payload marker that is followed by no payload (RFC 7252
// §3), and a decoded message with no payload has a nil body. A message built
// in memory with a non-nil body of length zero is not reported as Empty.
func isEmptyMessage(req *pool.Message) bool {
	return len(req.Token()) == 0 && len(req.Options()) == 0 && req.Body() == nil
}

// maxBadOptionDiagnosticSize returns the largest diagnostic payload that keeps
// a 4.02 Bad Option reply no larger than its requestSize-byte request.
func maxBadOptionDiagnosticSize(requestSize, tokenLen int) int {
	// Header + Token, then a one-byte Content-Format option and payload marker.
	return requestSize - (4 + tokenLen + 1 + 1)
}

func (cc *Conn) respondUnknownCriticalOptions(req *pool.Message, unknownCriticalOpts []message.OptionID, requestSize int) error {
	resp := cc.AcquireMessage(req.Context())
	defer cc.ReleaseMessage(resp)

	resp.SetCode(codes.BadOption)
	resp.SetToken(req.Token())
	resp.SetType(message.Acknowledgement)
	resp.SetMessageID(req.MessageID())
	protected, err := cc.protectBadOptionResponse(req, resp)
	if err != nil {
		// The response to a protected request must not be sent unprotected, so
		// no reply is sent. The error is only reported: it does not end the
		// session. The request stays marked as processed, so a retransmission
		// gets no reply either; processing it again would only fail as a replay.
		cc.errors(fmt.Errorf("cannot protect bad option response: %w", err))
		return nil
	}
	if !protected {
		// Keep the diagnostic within the triggering datagram to avoid an
		// oversized reply that can exceed the peer's accepted MTU.
		maxDiagnosticSize := maxBadOptionDiagnosticSize(requestSize, len(req.Token()))
		if diagnostic := client.FormatBoundedUnknownCriticalOptionsDiagnostic(unknownCriticalOpts, maxDiagnosticSize); len(diagnostic) > 0 {
			resp.SetContentFormat(message.TextPlain)
			resp.SetBody(bytes.NewReader(diagnostic))
		}
	}

	cc.setControlInformation(req.ControlMessage())
	cc.upsertReplyControlInformation(resp, req.ControlMessage())

	if protected {
		// The request is marked as processed, so a duplicate is answered from the
		// response cache. Store keeps a serialized copy, so resp can be released.
		// Without the cached copy, the reply is still sent once.
		if cacheErr := cc.addVerifiedResponseToCache(req.Context(), req.MessageID(), resp); cacheErr != nil {
			cc.errors(fmt.Errorf("cannot cache bad option response: %w", cacheErr))
		}
	}
	if err = cc.session.WriteMessage(resp); err != nil {
		return fmt.Errorf(errFmtWriteResponse, err)
	}
	return nil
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

func (cc *Conn) checkMidHandlerContainer(now time.Time, maxRetransmit uint32, key int32, value *midElement) {
	cc.checkMidHandlerInPass(newExpirationClock(now), maxRetransmit, key, value)
}

func (cc *Conn) checkMidHandlerInPass(clock expirationClock, maxRetransmit uint32, key int32, value *midElement) {
	now := clock.now
	if value.IsExpired(now, maxRetransmit) {
		cc.expireMidHandler(key, value, value.notAcknowledged(now, maxRetransmit))
		return
	}
	if !value.Retransmit(now) {
		return
	}
	cc.retransmitMidHandler(clock, key, maxRetransmit, value)
}

// scheduleRetransmission checks value when the ACK timeout of the transmission
// that was just written ends (RFC 7252 §4.2), to retransmit it or, after its
// last retransmission, to end its exchange. The periodic expiration checks run
// the same check but only every few seconds; whichever comes first handles the
// timeout, as Retransmit lets one of them through.
func (cc *Conn) scheduleRetransmission(key int32, value *midElement) {
	value.startRetransmitTimer(func() {
		if value.isRetransmitTimerStopped() || cc.Context().Err() != nil {
			return
		}
		cc.checkMidHandlerContainer(time.Now(), cc.transmission.maxRetransmit.Load(), key, value)
	})
}

// stopRetransmitTimers stops the timers of the messages still outstanding when
// the connection ends, so that they do not keep it in memory.
func (cc *Conn) stopRetransmitTimers() {
	cc.midHandlerContainer.Range(func(_ int32, value *midElement) bool {
		value.stopRetransmitTimer()
		return true
	})
}

// retransmitMidHandler retransmits value's message in the expiration pass of
// clock. The next timeout counts from the end of the write, on the clock of
// the pass: the time given to the pass plus the time spent in it up to the
// end of the write, so a write that blocks, such as one waiting for a DTLS
// write, does not shorten the back-off of this or a later message of the
// pass.
func (cc *Conn) retransmitMidHandler(clock expirationClock, key int32, maxRetransmit uint32, value *midElement) {
	msg, ok, err := value.GetMessage(cc)
	if err != nil {
		cc.reportMidHandlerMessageError(key, value, err)
		return
	}
	if !ok {
		value.MarkRetransmitted(clock.current())
		return
	}
	defer cc.ReleaseMessage(msg)
	err = cc.writeSessionMessage(msg)
	sentAt := clock.current()
	if err == nil {
		value.MarkRetransmitted(sentAt)
		cc.scheduleRetransmission(key, value)
		return
	}
	if notSent := new(requestnotsent.Error); writecontext.CancelRequested(msg.Context()) != nil &&
		errors.As(err, &notSent) && errors.Is(err, context.Canceled) {
		// The exchange ended, e.g. by its ACK, while the retransmission
		// waited for its turn, so it was not sent: nothing failed.
		cc.debugf("udp: retransmission not sent, its exchange ended: mid=%d err=%v", key, err)
		return
	}
	if coapNet.IsLostDatagramError(err) {
		// The datagram is lost as if it had been sent: back off as after a
		// transmission (RFC 7252 §4.2), so the exchange ends after
		// MAX_RETRANSMIT with exponential back-off instead of a retry on
		// every check.
		value.MarkRetransmitted(sentAt)
		cc.scheduleRetransmission(key, value)
		cc.errors(fmt.Errorf(errFmtWrite(msg), err))
		return
	}
	// The timeout has already ended, so the timer is not started again: the
	// next periodic check retries the write.
	if value.MarkRetransmissionFailed(maxRetransmit) {
		// These write failures never reached the peer, so they are not
		// reported as ErrMessageNotAcknowledged; a lost datagram is handled
		// above as transmitted and expires as not acknowledged.
		cc.removeFailedMidHandler(key, value, err)
	}
	cc.errors(fmt.Errorf(errFmtWrite(msg), err))
}

// expireMidHandler ends the exchange of value. exhausted tells a message that
// was not acknowledged after its last retransmission, reported with
// ErrMessageNotAcknowledged, from one whose context deadline passed first.
// Both wrap context.DeadlineExceeded.
func (cc *Conn) expireMidHandler(key int32, value *midElement, exhausted bool) {
	if !cc.removeMidHandlerIfCurrent(key, value) {
		return
	}
	value.runCleanup()
	reason := context.DeadlineExceeded
	if exhausted {
		reason = ErrMessageNotAcknowledged
	}
	expired := fmt.Errorf(errFmtWriteRequest, reason)
	value.endContinuation(expired)
	value.ReleaseMessage(cc)
	notifyWaitForAcknowledge(value.waitForAcknowledge, expired)
	cc.errors(expired)
}

func (cc *Conn) reportMidHandlerMessageError(key int32, value *midElement, err error) {
	err = fmt.Errorf(errFmtWriteRequest, err)
	cc.removeFailedMidHandler(key, value, err)
	cc.errors(err)
}

func (cc *Conn) removeFailedMidHandler(key int32, value *midElement, err error) {
	if cc.removeMidHandlerIfCurrent(key, value) {
		value.runCleanup()
		// A transmission before may have reached the peer.
		err = requestnotsent.MaybeSent(err)
		// Before the writer learns of it: it may close the connection, and the
		// request that waits for the response must return err.
		value.endContinuation(err)
		notifyWaitForAcknowledge(value.waitForAcknowledge, err)
		value.ReleaseMessage(cc)
	}
}

func (cc *Conn) removeMidHandlerIfCurrent(key int32, value *midElement) bool {
	removed := false
	cc.midHandlerContainer.ReplaceWithFunc(key, func(current *midElement, loaded bool) (*midElement, bool) {
		if loaded && current == value {
			removed = true
			return current, true
		}
		return current, !loaded
	})
	if removed {
		value.stopRetransmitTimer()
	}
	return removed
}

// CheckExpirations checks and remove expired items from caches.
func (cc *Conn) CheckExpirations(now time.Time) {
	cc.pendingMessagesMutex.Lock()
	cc.expirePendingMessages(now)
	if len(cc.pendingMessages) == 0 {
		// Deleting the entries of a map does not free it.
		cc.pendingMessages = nil
	}
	cc.pendingMessagesMutex.Unlock()
	cc.expireOSCORERequests(now)
	cc.inactivityMonitor.CheckInactivity(now, cc)
	cc.responseMsgCache.CheckExpirations(now)
	cc.sweepQNotifications(now)
	if cc.blockWise != nil {
		cc.blockWise.CheckExpirations(now)
	}
	maxRetransmit := cc.transmission.maxRetransmit.Load()
	clock := newExpirationClock(now)
	cc.midHandlerContainer.Range(func(key int32, value *midElement) bool {
		cc.checkMidHandlerInPass(clock, maxRetransmit, key, value)
		return true
	})
}

// expirationClock is the clock of one expiration pass: the time the pass was
// given, advanced by the wall-clock time spent in the pass, so a write that
// blocks also delays what the pass does after it.
type expirationClock struct {
	now   time.Time
	start time.Time
}

func newExpirationClock(now time.Time) expirationClock {
	return expirationClock{now: now, start: time.Now()}
}

// current returns the time given to the pass plus the time spent in it.
func (c expirationClock) current() time.Time {
	return c.now.Add(time.Since(c.start))
}

func (cc *Conn) AcquireMessage(ctx context.Context) *pool.Message {
	return cc.messagePool.AcquireMessage(ctx)
}

// ReleaseMessage returns m to the message pool. Owners must release hijacked
// messages when they are no longer needed; this does not affect deduplication.
func (cc *Conn) ReleaseMessage(m *pool.Message) {
	cc.messagePool.ReleaseMessage(m)
}

// ReleaseMessageIfNotHijacked releases only the captured message acquisition
// when the handler did not take ownership of it.
func (cc *Conn) ReleaseMessageIfNotHijacked(m *pool.Message, generation uint64) {
	cc.messagePool.ReleaseMessageIfNotHijacked(m, generation)
}

// addPendingMessage records the message mid, a number that receivedMessageID
// returned, as being processed, and reports whether it was recorded already.
func (cc *Conn) addPendingMessage(mid int32, sequence, digest uint64, now time.Time) (bool, error) {
	if cc.maxPendingMessages == 0 {
		return false, nil
	}
	cc.pendingMessagesMutex.Lock()
	defer cc.pendingMessagesMutex.Unlock()
	if pending, ok := cc.pendingMessages[mid]; ok {
		if now.Before(pending.expires) {
			return true, nil
		}
		delete(cc.pendingMessages, mid)
	}
	if uint64(len(cc.pendingMessages)) >= uint64(cc.maxPendingMessages) {
		// Reclaim capacity without scanning on every admission.
		cc.expirePendingMessages(now)
		if uint64(len(cc.pendingMessages)) >= uint64(cc.maxPendingMessages) {
			return false, fmt.Errorf("in-flight message limit (%d) exceeded", cc.maxPendingMessages)
		}
	}
	if cc.pendingMessages == nil {
		cc.pendingMessages = make(map[int32]pendingMessage)
	}
	cc.pendingMessages[mid] = pendingMessage{sequence: sequence, digest: digest, expires: now.Add(ExchangeLifetime)}
	return false, nil
}

// expirePendingMessages requires pendingMessagesMutex to be held.
func (cc *Conn) expirePendingMessages(now time.Time) {
	for mid, pending := range cc.pendingMessages {
		if !now.Before(pending.expires) {
			delete(cc.pendingMessages, mid)
		}
	}
}

func (cc *Conn) deletePendingMessage(mid int32, sequence uint64) {
	cc.pendingMessagesMutex.Lock()
	defer cc.pendingMessagesMutex.Unlock()
	if pending, ok := cc.pendingMessages[mid]; ok && pending.sequence == sequence {
		delete(cc.pendingMessages, mid)
	}
}

// WriteMulticastMessage sends multicast to the remote multicast address.
// A tokenless request cannot register an observation
// (limitparallelrequests.ErrTokenlessObserve).
// By default it is sent over all network interfaces and all compatible source IP addresses with hop limit 1.
// Via opts you can specify the network interface, source IP address, and hop limit.
func (cc *Conn) WriteMulticastMessage(req *pool.Message, address *net.UDPAddr, options ...coapNet.MulticastOption) error {
	if cc.oscoreProcessor != nil {
		return oscore.ErrUnsupportedOption
	}
	if req.Type() == message.Confirmable {
		return errors.New("multicast messages cannot be confirmable")
	}
	if codes.IsRequestClassCode(req.Code()) {
		if err := limitparallelrequests.ValidateTokenlessObserve(req); err != nil {
			return err
		}
	}
	if err := cc.upsertMessageID(req); err != nil {
		return err
	}

	err := cc.session.WriteMulticastMessage(req, address, options...)
	if err != nil {
		return fmt.Errorf(errFmtWriteRequest, err)
	}
	return nil
}

func (cc *Conn) InactivityMonitor() InactivityMonitor {
	return cc.inactivityMonitor
}

// NetConn returns the underlying connection that is wrapped by cc. The Conn returned is shared by all invocations of NetConn, so do not modify it.
func (cc *Conn) NetConn() net.Conn {
	return cc.session.NetConn()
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
