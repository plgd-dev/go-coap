// Package qblock implements RFC 9177 datagram transfers independently of the
// legacy RFC 7959 blockwise engine.
package qblock

import (
	"errors"
	"sync"
	"sync/atomic"
	"time"

	"github.com/plgd-dev/go-coap/v3/message"
	"github.com/plgd-dev/go-coap/v3/message/codes"
	"github.com/plgd-dev/go-coap/v3/message/pool"
	"github.com/plgd-dev/go-coap/v3/net/blockwise/internal/blocks"
	"github.com/plgd-dev/go-coap/v3/net/responsewriter"
)

// Client provides pooled messages to the Q-Block engine.
type Client = blocks.Client

// SZX represents a block size exponent shared with RFC 7959.
type SZX = blocks.SZX

const (
	SZX16   = blocks.SZX16
	SZX32   = blocks.SZX32
	SZX64   = blocks.SZX64
	SZX128  = blocks.SZX128
	SZX256  = blocks.SZX256
	SZX512  = blocks.SZX512
	SZX1024 = blocks.SZX1024
	SZXBERT = blocks.SZXBERT
)

const (
	maxBlockValue           = 0xffffff
	moreBlocksFollowingMask = 0x8
	szxMask                 = 0x7
)

// Shared wire errors retain their identity across both blockwise engines.
var (
	ErrBlockNumberExceedLimit = blocks.ErrBlockNumberExceedLimit
	ErrBlockInvalidSize       = blocks.ErrBlockInvalidSize
	ErrInvalidOptionBlock2    = blocks.ErrInvalidOptionBlock2
	ErrInvalidOptionBlock1    = blocks.ErrInvalidOptionBlock1
	ErrInvalidSZX             = blocks.ErrInvalidSZX
	ErrRequestEntityTooLarge  = blocks.ErrRequestEntityTooLarge
)

var errReceivingMessagesCacheFull = errors.New("receiving messages cache is full")

// Engine owns Q-Block transfer and observation state for one connection.
// The transport owns its deadline worker and response-token routing.
type Engine[C Client] struct {
	receivingMessagesCacheMaxEntries atomic.Int64
	qRetainedBytes                   atomic.Int64
	qRetainedTransfers               atomic.Int64
	qRetainedObservations            atomic.Int64

	config                Config
	cc                    C
	errors                func(error)
	debug                 func(format string, args ...any)
	maxReceiveBodySize    int64
	q1ReceiveMu           sync.Mutex
	q1Receivers           map[string]*q1ReceiveTransfer
	q1ReceiveBytes        int64
	q1Closed              bool
	q2SendMu              sync.Mutex
	q2Senders             map[string]*q2SendTransfer
	qObservations         map[string]*qObservation
	qCanceledObservations map[string]qCancellation
	// qRegistrations counts the registrations with Q-Block (see
	// RegistrationOrder).
	qRegistrations atomic.Uint64
	// qRenewals holds, by registration key, the claims of the registrations
	// being handled that replace an observation: its client is still an
	// observer until they end (see endQRenewalLocked).
	qRenewals   map[string]map[*qObservationClaim]struct{}
	q2SendBytes int64
	// q2AsyncRecoveryWaiters counts the recovery jobs parked behind a pending
	// CON payload in all transfers.
	q2AsyncRecoveryWaiters int
	q2Closed               bool
	// q2Loans holds, by key, the retained body whose byte quota a replacement
	// notification borrows while it copies its body, even after that body
	// was retired. It has an entry only while such a copy runs.
	q2Loans map[string]*q2SendTransfer
	// qTerminalObservations holds, by observation key, the retained terminal
	// notification body that keeps the observation slot of its token
	// (heldObservationSlot), so that a new registration with that token takes
	// the slot over whatever resource or Request-Tag it carries.
	qTerminalObservations map[string]qTerminalObservation
}

// qTerminalObservation is a terminal notification body retained under key.
type qTerminalObservation struct {
	key      string
	transfer *q2SendTransfer
	// observation is the registration that the notification ended.
	observation *qObservation
}

// New creates an engine. reportError must be non-nil when using server request
// handling or scheduled operations that report protocol errors through it.
func New[C Client](cc C, reportError func(error)) *Engine[C] {
	b := &Engine[C]{
		config:      DefaultConfig(),
		cc:          cc,
		errors:      reportError,
		q1Receivers: make(map[string]*q1ReceiveTransfer),
		q2Senders:   make(map[string]*q2SendTransfer),
	}
	b.receivingMessagesCacheMaxEntries.Store(4096)
	return b
}

// SetDebug sets the printf-style callback that receives Q-Block
// diagnostics, such as recovery decisions. Like SetConfig, it must not run
// concurrently with transfers.
func (b *Engine[C]) SetDebug(debug func(format string, args ...any)) {
	b.debug = debug
}

func (b *Engine[C]) debugf(format string, args ...any) {
	if b.debug != nil {
		b.debug(format, args...)
	}
}

// SetConfig configures RFC 9177 parameters before any transfer is started.
// Like the body/cache limit setters, it must not run concurrently with transfers.
func (b *Engine[C]) SetConfig(config Config) error {
	resolved, err := config.Resolve()
	if err != nil {
		return err
	}
	b.config = resolved
	return nil
}

// SetMaxReceiveBodySize limits incoming Q1 bodies; zero uses the Q default.
func (b *Engine[C]) SetMaxReceiveBodySize(size int64) {
	b.maxReceiveBodySize = max(size, 0)
}

// SetReceivingMessagesCacheMaxEntries limits concurrent incoming Q1 assemblies.
// Zero removes the configured limit, but not the engine's hard resource ceiling.
func (b *Engine[C]) SetReceivingMessagesCacheMaxEntries(maxEntries int) {
	b.receivingMessagesCacheMaxEntries.Store(int64(max(maxEntries, 0)))
}

// CheckExpirations releases expired retained bodies and completed-request state.
func (b *Engine[C]) CheckExpirations(now time.Time) {
	pending, owed := b.expireQ1Receivers(now)
	b.q2SendMu.Lock()
	for key, transfer := range b.q2Senders {
		if !transfer.expires.After(now) {
			b.expireQ2SenderLocked(key, transfer)
		}
	}
	b.q2SendMu.Unlock()
	// The Q-Block2 jobs of the bodies released above have freed their
	// scheduler slots by now. An owed report has no later chance, while a
	// live one may wait for the next pass, so the owed ones take free
	// scheduler slots first.
	b.scheduleOwedQ1Reports(owed)
	b.retryQ1Missing(pending)
}

// expireQ1Receivers releases expired Q1 transfers. It returns the live ones
// whose missing-payload report is not scheduled, and the expired ones that
// still owe their report (owesQ1ReportLocked), which it keeps a little
// longer for scheduleOwedQ1Reports (armOwedQ1ReportLocked).
func (b *Engine[C]) expireQ1Receivers(now time.Time) (pending, owed []q1UnscheduledReport) {
	b.q1ReceiveMu.Lock()
	defer b.q1ReceiveMu.Unlock()
	for key, transfer := range b.q1Receivers {
		report := q1UnscheduledReport{key: key, transfer: transfer, err: transfer.unscheduledErr}
		switch {
		case transfer.expires.After(now):
			if transfer.unscheduled {
				pending = append(pending, report)
			}
		case b.owesQ1ReportLocked(transfer):
			b.armOwedQ1ReportLocked(transfer, now)
			report.expiresGen, report.sentGen = transfer.expiresGen, transfer.sentGen
			owed = append(owed, report)
		default:
			b.deleteQ1TransferLocked(key, transfer)
		}
	}
	return pending, owed
}

func (b *Engine[C]) cloneMessage(r *pool.Message) *pool.Message {
	return blocks.CloneMessage(b.cc, r)
}

// releaseUnlessHijacked releases a request passed to the handler, unless the
// handler took ownership of it with Hijack.
func (b *Engine[C]) releaseUnlessHijacked(r *pool.Message, generation uint64) {
	if r.IsHijacked() {
		return
	}
	if releaser, ok := any(b.cc).(interface {
		ReleaseMessageIfNotHijacked(*pool.Message, uint64)
	}); ok {
		releaser.ReleaseMessageIfNotHijacked(r, generation)
		return
	}
	if r.Generation() != generation {
		return
	}
	b.cc.ReleaseMessage(r)
}

func isRequestCode(code codes.Code) bool {
	return blocks.IsRequestCode(code)
}

func (b *Engine[C]) sendServiceUnavailable(w *responsewriter.ResponseWriter[C], token message.Token) {
	blocks.SendServiceUnavailable(b.cc, w, token)
}

func (b *Engine[C]) sendEntityTooLarge(w *responsewriter.ResponseWriter[C], token message.Token) {
	blocks.SendEntityTooLarge(b.cc, w, token, b.q1MaxBodySize())
}

// q1MaxBodySize is the largest Q-Block1 body the engine admits: the configured
// limit (or the default), but never more than the engine budget can retain.
func (b *Engine[C]) q1MaxBodySize() int64 {
	limit := b.maxReceiveBodySize
	if limit <= 0 {
		limit = q1DefaultMaxBodySize
	}
	return min(limit, qEngineMaxQ1BodySize)
}
