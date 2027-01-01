package qblock

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"fmt"
	"maps"
	"net"
	"time"

	"github.com/plgd-dev/go-coap/v3/internal/observationidentity"
	"github.com/plgd-dev/go-coap/v3/internal/writecontext"
	"github.com/plgd-dev/go-coap/v3/message"
	"github.com/plgd-dev/go-coap/v3/message/codes"
	"github.com/plgd-dev/go-coap/v3/message/pool"
	"github.com/plgd-dev/go-coap/v3/net/blockwise/internal/blocks"
	"github.com/plgd-dev/go-coap/v3/net/oscore"
	"github.com/plgd-dev/go-coap/v3/net/responsewriter"
)

const (
	// MaxTrackedBlocks bounds the number of Q-Block payloads retained per body.
	MaxTrackedBlocks = 1 << 16
	// DefaultMaxBodySize is the default maximum assembled Q-Block body size.
	DefaultMaxBodySize   = 16 << 20
	q1DefaultMaxBodySize = DefaultMaxBodySize
	q1MaxTrackedBlocks   = MaxTrackedBlocks
)

var errQBlockBadOption = errors.New("invalid Q-Block option semantics")

type q1ReceiveTransfer struct {
	assembly           *Assembly
	expires            time.Time
	completed          bool
	bytes              int64
	bodySize           int64
	szx                SZX
	response           *pool.Message
	token              message.Token
	initialToken       message.Token
	mode               message.Type
	lastValue          uint32
	retries            int
	updated            time.Time
	reportedMissing    []uint32
	reportedAt         time.Time
	continuedThrough   int64
	continues          map[int64]uint32
	completionSequence uint64
	completionToken    string
	// payload is what the connection keeps of the whole body for the request
	// of the first payload that came: the requests of all payloads share it.
	payload *observationidentity.Payload
	// handled tells whether the application got the body, shared as payload is.
	handled *observationidentity.Handled
	// reportContext gives the context of the last payload received, set
	// with token and lastValue: the missing-payload report answers that
	// payload (RFC 9177 section 4.4), so an OSCORE report is protected for
	// the request its token names (RFC 8613 section 8.3). Completion clears
	// it, so a transfer kept to replay its response does not keep the
	// request's values alive.
	reportContext q1ReportContext
	// initialContext gives the context of the payload of initialToken, kept
	// as reportContext is, until the body is delivered or the transfer ends.
	initialContext q1ReportContext
	// reportAttempt counts the attempts to schedule the report. Only the
	// latest one records its result, so an attempt that finishes after the
	// report it armed has run and rearmed does not overwrite the rearm's.
	reportAttempt uint64
	// unscheduled is set when the deadline scheduler refused the report, and
	// unscheduledErr is the refusal; CheckExpirations retries it while the
	// transfer lives.
	unscheduled    bool
	unscheduledErr error
	// notifiedGen is scheduledGen plus one once a payload has reported,
	// through the error callback, that a full scheduler refused the report
	// while scheduledGen had that value. Each accepted job starts a new
	// episode of refusals, when its attempt records the acceptance or, if
	// earlier, when the job runs, so the first payload that meets a refusal
	// after it reports it again, whichever attempt records its result last.
	// The report job and the expiration pass, which record such a refusal
	// silently, leave it alone.
	notifiedGen uint64
	// reportDue makes the report due at once, whatever its deadline; it is
	// set for the report an expired transfer owes (armOwedQ1ReportLocked)
	// and cleared when a report is sent.
	reportDue bool
	// retriesGen counts the resets of retries by a payload, so a report that
	// failed to send undoes its count only if no reset happened meanwhile
	// (q1ReportFailed).
	retriesGen uint64
	// progressGen counts the payloads that set updated as progress, and
	// expiresGen the payloads and passes that set expires. Code that
	// releases q1ReceiveMu compares them, not the times, to tell whether a
	// payload made progress or arrived meanwhile: two readings of the clock
	// may be equal where it is coarse.
	progressGen uint64
	expiresGen  uint64
	// sentGen counts the reports claimed for sending (sendQ1ReportUnlock),
	// so a failed attempt to schedule an owed report does not release the
	// transfer once a job has sent that report meanwhile.
	sentGen uint64
	// scheduledGen counts the accepted jobs, so a refusal recorded after a
	// later attempt's job was accepted does not claim the notification of a
	// refusal (notifiedGen) for an episode that has already ended.
	scheduledGen uint64
	// reportJobs holds, by attempt number, the attempts to schedule the
	// report whose job may still run (q1ReportJobPendingLocked): zero while
	// the attempt is in flight (scheduleQ1MissingAttempt), as the scheduler
	// may already hold its job, and then the scheduledGen its acceptance
	// set (setQ1UnscheduledReport). Each job carries its attempt number and
	// removes it when it starts to run (runQ1MissingReport). A job may run
	// before its attempt records the acceptance; it then marks the entry
	// (q1ReportJobRan), which no longer counts and which the record removes
	// without adding it again. A refused or kept job is removed when its
	// attempt records the result.
	// Attempts register their jobs in no fixed order, so a job counts as
	// replaced only by one whose attempt started after it was accepted; a
	// job the worker took before that runs before the replacing one, on the
	// connection's single worker. What remains of the accepted jobs is then
	// at most the attempts that were in flight together. A cancellation
	// (cancelQ1ReportLocked), which comes only once the transfer stops
	// receiving its body, clears them all. A job the scheduler drops unrun,
	// as when the connection closes, or an attempt whose scheduler panics,
	// may leave an entry for a job that is not there; the transfer is then
	// not released early, but still when it expires.
	reportJobs map[uint64]uint64
	// keptBody is set when a payload kept the expired transfer owing its
	// report (removeExpiredQ1TransferLocked), until that payload, still
	// under q1ReceiveMu, takes it into its parameters (q1Parameters).
	keptBody bool
	// owedArmed is set once an expiration pass has armed the report the
	// transfer owed, which it does once per transfer.
	owedArmed bool
	// owedRelease is set when a failed attempt to schedule the owed report
	// would have released the transfer but for a job that may still run
	// (releaseOwedQ1Transfer); the attempt whose result removes the last
	// such job checks the release again (setQ1UnscheduledReport).
	owedRelease *q1OwedRelease
	// endErr is the error that ended the body (endQ1TransferLocked). It is
	// set with completed, under q1ReceiveMu, so a later payload of the body
	// is answered with that error from the moment the body ends.
	endErr error
}

// q1ReportContext returns the context a missing-payload report is sent with.
// It keeps the values of the request the report answers, such as the OSCORE
// binding the report must be protected for, but not its cancellation, which a
// processor may end once the payload is handled; the transport stops the
// report when the connection closes. The transfer therefore retains that
// request's context on purpose until it completes, when completeQ1 releases
// it, or until it expires.
type q1ReportContext func() context.Context

func newQ1ReportContext(ctx context.Context) q1ReportContext {
	ctx = context.WithoutCancel(ctx)
	return func() context.Context { return ctx }
}

// context returns the context, or context.Background() when there is none.
func (c q1ReportContext) context() context.Context {
	if c == nil {
		return context.Background()
	}
	return c()
}

// withOSCOREIdentity scopes a transfer key to the OSCORE identity that
// authenticated r, so a request protected under another identity, or not
// protected at all, cannot continue or resume that transfer. An identity that
// the raw OSCORE option of r only claims, as OSCORE has not verified r yet,
// differs from the verified one. The identity is hashed, so that the size of a
// key does not depend on the OSCORE options that the peer sent.
func withOSCOREIdentity(r *pool.Message, key string) string {
	info, ok := oscore.RequestInfoFromContext(r.Context())
	if ok && info.Protected {
		return appendOSCOREIdentity(key, true, true, info.RecipientID, info.IDContext, info.IDContextSet)
	}
	if !r.HasOption(message.OSCORE) {
		return key
	}

	options := r.Options()
	start, end, err := options.Find(message.OSCORE)
	if err != nil || end-start != 1 {
		return appendRawOSCOREIdentity(key, options)
	}
	option, err := oscore.UnmarshalOption(options[start].Value)
	if err != nil {
		return appendRawOSCOREIdentity(key, options[start:end])
	}
	return appendOSCOREIdentity(key, false, option.SenderIDSet, option.SenderID, option.IDContext, option.IDContextSet)
}

func appendOSCOREIdentity(key string, verified, senderIDSet bool, senderID, idContext []byte, idContextSet bool) string {
	h := sha256.New()
	blocks.WriteExchangeKeyPart(h, []byte(key))
	// 2 is the kind of appendRawOSCOREIdentity.
	kind := byte(1)
	if verified {
		kind = 3
	}
	_, _ = h.Write([]byte{kind})
	if senderIDSet {
		_, _ = h.Write([]byte{1})
	} else {
		_, _ = h.Write([]byte{0})
	}
	blocks.WriteExchangeKeyPart(h, senderID)
	if idContextSet {
		_, _ = h.Write([]byte{1})
	} else {
		_, _ = h.Write([]byte{0})
	}
	blocks.WriteExchangeKeyPart(h, idContext)
	return string(h.Sum(nil))
}

func appendRawOSCOREIdentity(key string, options message.Options) string {
	h := sha256.New()
	blocks.WriteExchangeKeyPart(h, []byte(key))
	_, _ = h.Write([]byte{2})
	count := 0
	for _, option := range options {
		if option.ID == message.OSCORE {
			count++
		}
	}
	var countBytes [8]byte
	binary.BigEndian.PutUint64(countBytes[:], uint64(count))
	_, _ = h.Write(countBytes[:])
	for _, option := range options {
		if option.ID == message.OSCORE {
			blocks.WriteExchangeKeyPart(h, option.Value)
		}
	}
	return string(h.Sum(nil))
}

func qTransferKey(r *pool.Message, remoteAddr net.Addr, tag []byte, response bool) string {
	h := sha256.New()
	endpoint := ""
	if remoteAddr != nil {
		endpoint = remoteAddr.String()
	}
	blocks.WriteExchangeKeyPart(h, []byte(endpoint))
	var code [2]byte
	binary.BigEndian.PutUint16(code[:], uint16(r.Code()))
	_, _ = h.Write(code[:])
	for _, option := range r.Options() {
		if option.ID == message.QBlock1 || option.ID == message.QBlock2 ||
			option.ID == message.Size1 || option.ID == message.Block1 || option.ID == message.Block2 ||
			option.ID == message.OSCORE {
			continue
		}
		if response && (option.ID == message.Observe || option.ID == message.ETag) {
			continue
		}
		if option.ID&0x1f == 0x1c {
			continue
		}
		var optionHeader [10]byte
		binary.BigEndian.PutUint16(optionHeader[:2], uint16(option.ID))
		binary.BigEndian.PutUint64(optionHeader[2:], uint64(len(option.Value)))
		_, _ = h.Write(optionHeader[:])
		_, _ = h.Write(option.Value)
	}
	blocks.WriteExchangeKeyPart(h, tag)
	// SHA-256 provides a fixed-length base key; withOSCOREIdentity hashes it with
	// the identity markers and the length-prefixed identity fields.
	return withOSCOREIdentity(r, string(h.Sum(nil)))
}

func optionCount(r *pool.Message, id message.OptionID) int {
	count := 0
	for _, option := range r.Options() {
		if option.ID == id {
			count++
		}
	}
	return count
}

func validateQBlock1(r *pool.Message) error {
	if !qBodyMethod(r.Code()) {
		return errQBlockBadOption
	}
	if optionCount(r, message.QBlock1) != 1 || r.HasOption(message.Block1) || r.HasOption(message.Block2) {
		return fmt.Errorf("%w: illegal Q-Block1 option set", errQBlockBadOption)
	}
	if r.HasOption(message.QBlock2) {
		if optionCount(r, message.QBlock2) != 1 {
			return fmt.Errorf("%w: illegal Q-Block2 capability indication", errQBlockBadOption)
		}
		q2Value, q2Err := r.GetOptionUint32(message.QBlock2)
		q2SZX, q2NUM, _, decodeErr := DecodeQBlockOption(q2Value)
		if q2Err != nil || decodeErr != nil || q2SZX > qBlockMaxSZX || q2NUM != 0 {
			return fmt.Errorf("%w: invalid Q-Block2 capability indication", errQBlockBadOption)
		}
	}
	if !r.HasOption(message.RequestTag) || !r.HasOption(message.Size1) {
		return fmt.Errorf("%w: one Request-Tag and Size1 are required", ErrInvalidOptionBlock1)
	}
	if optionCount(r, message.RequestTag) != 1 || optionCount(r, message.Size1) != 1 {
		return errQBlockBadOption
	}
	return nil
}

type q1Parameters struct {
	tag      []byte
	value    uint32
	szx      SZX
	num      int64
	more     bool
	bodySize uint32
	// keptBody is set when this payload kept its expired body, owing its
	// report (removeExpiredQ1TransferLocked).
	keptBody bool
}

func parseQBlock1(r *pool.Message) (q1Parameters, error) {
	var p q1Parameters
	if err := validateQBlock1(r); err != nil {
		return p, err
	}
	tags := make([][]byte, 1)
	count, err := r.RequestTags(tags)
	if err != nil || count != 1 {
		return p, fmt.Errorf("%w: exactly one Request-Tag required", ErrInvalidOptionBlock1)
	}
	p.tag, err = r.RequestTag()
	if err != nil || len(p.tag) > 8 {
		return p, fmt.Errorf("%w: invalid Request-Tag", ErrInvalidOptionBlock1)
	}
	p.value, err = r.GetOptionUint32(message.QBlock1)
	if err != nil {
		return p, fmt.Errorf("%w: invalid Q-Block1 value", ErrInvalidOptionBlock1)
	}
	p.szx, p.num, p.more, err = DecodeQBlockOption(p.value)
	if err != nil || p.szx > qBlockMaxSZX {
		return p, fmt.Errorf("%w: invalid SZX or NUM", errQBlockBadOption)
	}
	p.bodySize, err = r.GetOptionUint32(message.Size1)
	if err != nil {
		return p, fmt.Errorf("%w: invalid Size1", errQBlockBadOption)
	}
	return p, nil
}

// q1TransferLocked creates or validates a transfer while q1ReceiveMu is held.
func (b *Engine[C]) q1TransferLocked(r *pool.Message, key string, p q1Parameters) (*q1ReceiveTransfer, error) {
	now := time.Now()
	if b.q1Closed {
		return nil, context.Canceled
	}
	transfer := b.q1Receivers[key]
	if b.removeExpiredQ1TransferLocked(r, key, transfer, p, now) {
		transfer = nil
	}
	if transfer == nil {
		if !b.canCreateQ1TransferLocked() {
			return nil, errReceivingMessagesCacheFull
		}
		return b.newQ1TransferLocked(r, key, p)
	}
	if !q1BodyMatches(r, transfer, p) {
		return nil, ErrInvalidOptionBlock1
	}
	return transfer, nil
}

// q1BodyMatches reports whether r, with parameters p, is a payload of the
// body that transfer receives.
func q1BodyMatches(r *pool.Message, transfer *q1ReceiveTransfer, p q1Parameters) bool {
	return transfer.bodySize == int64(p.bodySize) && transfer.szx == p.szx && transfer.mode == r.Type()
}

func (b *Engine[C]) newQ1TransferLocked(r *pool.Message, key string, p q1Parameters) (*q1ReceiveTransfer, error) {
	maxBodySize := b.q1MaxBodySize()
	if !b.canCreateQ1TransferLocked() {
		return nil, errReceivingMessagesCacheFull
	}
	assembly, err := NewAssembly(p.szx, int64(p.bodySize), maxBodySize, q1MaxTrackedBlocks)
	if err != nil {
		return nil, err
	}
	if !b.qReserveTransfer() {
		return nil, errReceivingMessagesCacheFull
	}
	transfer := &q1ReceiveTransfer{
		assembly: assembly, bodySize: int64(p.bodySize), szx: p.szx, mode: r.Type(),
		initialToken: bytes.Clone(r.Token()), initialContext: newQ1ReportContext(r.Context()), continuedThrough: -1,
		payload: observationidentity.ReceivedPayload(r.Context()),
		handled: observationidentity.ReceivedHandled(r.Context()),
	}
	b.q1Receivers[key] = transfer
	return transfer, nil
}

// removeExpiredQ1TransferLocked forgets transfer at key if it expired before
// now, and reports whether it did. An expired transfer that still owes its
// report (owesQ1ReportLocked) is kept instead when r, with parameters p, is a
// payload of its body, so such a payload, maybe the one the report would ask
// for, joins the stored payloads whether it comes before or after an
// expiration pass or the report job keeps the transfer. The transfer is kept
// once, by a payload, a pass or the job: this uses up its owed report
// (owedArmed). The report is not made due at once, as the payload is
// progress: the payload extends the transfer's expiration, and the report it
// leads to follows NonReceiveTimeout after it (RFC 9177 section 4.4), unless
// that delay ends after the lifetime the payload gives the transfer
// (addQ1PayloadLocked).
func (b *Engine[C]) removeExpiredQ1TransferLocked(r *pool.Message, key string, transfer *q1ReceiveTransfer,
	p q1Parameters, now time.Time,
) bool {
	if transfer == nil || transfer.expires.After(now) {
		return false
	}
	if b.owesQ1ReportLocked(transfer) && q1BodyMatches(r, transfer, p) {
		// The payload's arrival is the progress the report is timed from.
		// It is recorded before q1ReceiveMu is released for reading the
		// payload, so an expiration pass meanwhile, which now finds the
		// transfer alive with its report pending, does not arm the report
		// for the earlier progress time, already past.
		transfer.updated = now
		transfer.progressGen++
		transfer.keptBody = true
		// Keeping the transfer uses up its owed report whether or not the
		// report's delay fits the lifetime the payload gives it, so neither
		// another payload nor a pass keeps the expired transfer again. When
		// the delay does not fit, the payload makes the report due at once
		// (addQ1PayloadLocked), so it is still sent within that lifetime.
		transfer.owedArmed = true
		return false
	}
	b.deleteQ1TransferLocked(key, transfer)
	return true
}

// deleteQ1TransferLocked forgets the transfer at key and releases its budget.
// It also drops the transfer's payloads and request context: a report job
// armed for the transfer still refers to it until the scheduler runs or
// drops the job, and must not keep them reachable outside the budget.
func (b *Engine[C]) deleteQ1TransferLocked(key string, transfer *q1ReceiveTransfer) {
	if b.q1Receivers[key] == transfer {
		// The report job armed for the transfer would only hold its
		// scheduler slot until it runs and finds nothing. A job scheduled
		// for it after this, by an attempt still in flight, is cancelled
		// when that attempt records its result, unless a new NON transfer
		// at key takes it over (setQ1UnscheduledReport).
		b.cancelQ1ReportLocked(key)
	}
	delete(b.q1Receivers, key)
	b.q1ReceiveBytes -= transfer.bytes
	b.qReleaseBytes(transfer.bytes)
	b.qReleaseTransfer()
	if transfer.response != nil {
		b.cc.ReleaseMessage(transfer.response)
	}
	transfer.bytes = 0
	transfer.assembly, transfer.continues, transfer.response = nil, nil, nil
	transfer.reportContext, transfer.initialContext = nil, nil
}

// endQ1TransferLocked ends the body of transfer, the transfer at key, after
// r, one of its payloads, fails with err, which ends the body for the client.
// The transfer stays at its key for q1EndedWindow and counts against the
// receive limits as a completed one does, but releases its payloads, report
// and request context, and its report job is cancelled. Later payloads of the
// body then get the response for err again (replayQ1CompletedUnlock) and
// cannot start the body over and ask the client for missing payloads; a body
// with another Request-Tag has another key and is not affected. This holds
// for NON bodies only. A CON body is deleted instead, freeing its slot at
// once: its payloads are acknowledged one by one and get no missing-payload
// report, so the client sends no more after the error, and the connection
// answers a retransmission of the failed payload from its response cache.
func (b *Engine[C]) endQ1TransferLocked(r *pool.Message, key string, transfer *q1ReceiveTransfer, err error) {
	if transfer.mode != message.NonConfirmable {
		b.deleteQ1TransferLocked(key, transfer)
		return
	}
	transfer.completed = true
	transfer.endErr = err
	transfer.expires = time.Now().Add(b.q1EndedWindow())
	transfer.expiresGen++
	transfer.completionSequence = r.Sequence()
	transfer.completionToken = string(r.Token())
	transfer.unscheduled, transfer.unscheduledErr = false, nil
	b.cancelQ1ReportLocked(key)
	transfer.reportContext, transfer.initialContext = nil, nil
	b.q1ReceiveBytes -= transfer.bytes
	b.qReleaseBytes(transfer.bytes)
	transfer.bytes = 0
	transfer.assembly, transfer.continues = nil, nil
}

// cancelQ1ReportLocked cancels the missing-payload report job armed under
// key. q1ReceiveMu must be held, so the job cancelled is the one of the
// transfer at key and not one that a new transfer under the same key arms
// once the lock is released. Transport.CancelQBlock only takes the
// transport's own job lock, never q1ReceiveMu.
func (b *Engine[C]) cancelQ1ReportLocked(key string) {
	if transfer := b.q1Receivers[key]; transfer != nil {
		clear(transfer.reportJobs)
	}
	if transport, ok := any(b.cc).(Transport); ok {
		transport.CancelQBlock("q1:" + key)
	}
}

// q1EndedWindow is how long the transfer of a body ended with an error is
// kept to answer the body's later payloads with that error. The marker holds
// only the error but counts against the receive limits, so a refused upload
// must not keep a corrected one out for the body's NonPartialTimeout. It
// must still cover the payloads in flight and the client's first
// retransmission when the NON error response is lost: the client resends its
// last payload (NonReceiveTimeout + 1 s) after sending it (q1BodySender), and
// Resolve has NonReceiveTimeout exceed 1.5 * NonTimeout + 1 s, so twice
// NonReceiveTimeout leaves at least 1.5 * NonTimeout for that payload to
// arrive.
//
// The client's NonReceiveTimeout may differ from the server's, as each side
// sets its own Q-Block configuration. The window therefore also covers a
// client with the default one (DefaultConfig), so a server configured with a
// shorter timeout still answers a default client's retransmission with the
// error rather than starting the body over; with a NonPartialTimeout shorter
// than that, the window is not cut to the body's expiration. A client with a
// longer timeout than both is not covered: its retransmission starts a new
// body.
//
// The marker holds a transfer slot, so the window never exceeds the longer
// of NonPartialTimeout, how long a body still receiving would hold it, and
// the default client's window. Resolve accepts a NonReceiveTimeout up to the
// largest duration whose backoff does not overflow, so without that bound a
// large one would keep the slot of every refused upload almost forever; a
// retransmission arriving after the bound starts a new body, as one after a
// body still receiving expired does. Twice that NonReceiveTimeout, which
// with NonMaxRetransmit 0 cannot be doubled, saturates at the largest
// duration before the bound applies, rather than wrapping around.
func (b *Engine[C]) q1EndedWindow() time.Duration {
	const maxDuration = time.Duration(1<<63 - 1)
	window := maxDuration
	if timeout := max(b.config.NonReceiveTimeout, DefaultConfig().NonReceiveTimeout); timeout <= maxDuration/2 {
		window = 2 * timeout
	}
	return min(window, b.q1SlotBound())
}

// q1SlotBound is the longest a transfer that no longer receives payloads on
// its own schedule keeps its transfer slot: an ended body's marker
// (q1EndedWindow) or an expired body kept for the report it owes
// (armOwedQ1ReportLocked). It is the longer of NonPartialTimeout, how long a
// body still receiving would hold the slot, and twice the default
// NonReceiveTimeout, which covers the default client's retransmission, so a
// large NonReceiveTimeout, which Resolve accepts up to the largest duration,
// does not keep the slot for that long.
func (b *Engine[C]) q1SlotBound() time.Duration {
	return max(b.config.NonPartialTimeout(), 2*DefaultConfig().NonReceiveTimeout)
}

func (b *Engine[C]) canCreateQ1TransferLocked() bool {
	count := int64(len(b.q1Receivers))
	maxEntries := b.receivingMessagesCacheMaxEntries.Load()
	return count < 4096 && (maxEntries <= 0 || count < maxEntries)
}

func (b *Engine[C]) handleQBlock1(
	w *responsewriter.ResponseWriter[C],
	r *pool.Message,
	maxSZX SZX,
	remoteAddr net.Addr,
	next func(w *responsewriter.ResponseWriter[C], r *pool.Message),
) error {
	p, err := parseQBlock1(r)
	if err != nil {
		return err
	}
	value := p.value
	key := qTransferKey(r, remoteAddr, p.tag, false)
	b.q1ReceiveMu.Lock()
	transfer, err := b.q1TransferLocked(r, key, p)
	if err != nil {
		b.q1ReceiveMu.Unlock()
		return err
	}
	observationidentity.SharePayload(r.Context(), transfer.payload)
	observationidentity.ShareHandled(r.Context(), transfer.handled)
	p.keptBody, transfer.keptBody = transfer.keptBody, false
	if transfer.completed {
		return b.replayQ1CompletedUnlock(w, r, transfer)
	}
	// A payload gives the transfer NonPartialTimeout from its arrival, but
	// never less than it has: a payload, maybe a copy of a stored one, that
	// arrives while an owed report keeps the transfer for NonReceiveTimeout
	// (armOwedQ1ReportLocked) must not end that window early, as the
	// transfer is kept only once.
	if expires := time.Now().Add(b.config.NonPartialTimeout()); expires.After(transfer.expires) {
		transfer.expires = expires
	}
	transfer.expiresGen++
	transfer.token = bytes.Clone(r.Token())
	if p.num == 0 {
		transfer.initialToken = bytes.Clone(r.Token())
		transfer.initialContext = newQ1ReportContext(r.Context())
	}
	transfer.lastValue = value
	transfer.reportContext = newQ1ReportContext(r.Context())
	b.q1ReceiveMu.Unlock()

	payload, err := readQBody(r)
	if err != nil {
		// The error response ends the body for the client, so the transfer,
		// already updated with this payload's token, must not report later.
		return b.settleQ1Payload(w, r, key, transfer, err)
	}
	b.q1ReceiveMu.Lock()
	if !b.q1Closed && b.q1Receivers[key] == transfer && transfer.completed {
		return b.replayQ1CompletedUnlock(w, r, transfer)
	}
	if b.q1Closed || b.q1Receivers[key] != transfer || transfer.assembly == nil {
		b.q1ReceiveMu.Unlock()
		return context.Canceled
	}
	assembly := transfer.assembly
	complete, duplicate, err := b.storeQ1PayloadLocked(r, key, transfer, assembly, p, payload)
	b.q1ReceiveMu.Unlock()
	if err != nil {
		return err
	}
	if !complete {
		// A payload answered with an error ends the body for the client, so
		// the transfer and its report are not kept either.
		err := b.respondQ1Incomplete(w, r, key, transfer, assembly, p, duplicate)
		return b.settleQ1Payload(w, r, key, transfer, err)
	}
	return b.completeQ1(w, r, key, transfer, maxSZX, remoteAddr, next)
}

// storeQ1PayloadLocked stores payload as addQ1PayloadLocked does and, when
// it completes the body, claims the completion for r in the same critical
// section (claimQ1CompletionLocked). Another payload of the body, such as a
// copy of the final one, then finds the body completed before it reserves
// bytes, so it cannot end the body that r is about to deliver.
func (b *Engine[C]) storeQ1PayloadLocked(r *pool.Message, key string, transfer *q1ReceiveTransfer, assembly *Assembly,
	p q1Parameters, payload []byte,
) (bool, bool, error) {
	complete, duplicate, err := b.addQ1PayloadLocked(r, key, transfer, assembly, p, payload)
	if complete {
		b.claimQ1CompletionLocked(r, key, transfer)
	}
	return complete, duplicate, err
}

// claimQ1CompletionLocked marks the body of transfer at key completed by r,
// whose request then delivers it (completeQ1). q1ReceiveMu must be held.
func (b *Engine[C]) claimQ1CompletionLocked(r *pool.Message, key string, transfer *q1ReceiveTransfer) {
	transfer.completed = true
	transfer.unscheduled, transfer.unscheduledErr = false, nil
	transfer.reportContext = nil
	transfer.completionSequence = r.Sequence()
	transfer.completionToken = string(r.Token())
	b.cancelQ1ReportLocked(key)
}

// addQ1PayloadLocked stores payload, payload p of the body of transfer that
// r carries, at key. A payload that fails is answered with an error, so it
// ends the body (endQ1TransferLocked). A copy of a payload already stored,
// such as a final payload resent with a new message ID, retains no bytes, so
// it reserves none: it is a duplicate even when the budget is exhausted.
func (b *Engine[C]) addQ1PayloadLocked(r *pool.Message, key string, transfer *q1ReceiveTransfer, assembly *Assembly,
	p q1Parameters, payload []byte,
) (bool, bool, error) {
	var cost int64
	if !assembly.has(p.num) {
		cost = qBlockCost(payload)
		if !b.qReserveBytes(cost) {
			b.endQ1TransferLocked(r, key, transfer, ErrQBlockTooLarge)
			return false, false, ErrQBlockTooLarge
		}
	}
	b.q1ReceiveBytes += cost
	transfer.bytes += cost
	firstMissingBefore, _ := assembly.FirstMissing()
	complete, duplicate, err := assembly.Add(p.num, p.more, payload)
	if !duplicate && err == nil {
		// A stored payload is progress: the next report is due
		// NonReceiveTimeout after it, also when an owed report was due at
		// once (armOwedQ1ReportLocked), provided that delay ends before the
		// lifetime the payload gave the transfer. Otherwise, with a
		// NonPartialTimeout shorter than the delay, the report stays due at
		// once, so the report already armed is still sent before the
		// transfer expires, which its owed report has already kept once.
		transfer.updated = time.Now()
		transfer.progressGen++
		if p.num == firstMissingBefore {
			transfer.retries = 0
			transfer.retriesGen++
		}
		if b.q1ReportFitsLocked(transfer) {
			transfer.reportDue = false
		}
	}
	// The payload that kept the expired transfer, and used up its owed
	// report (removeExpiredQ1TransferLocked), makes the report due at once
	// when its delay, from this payload's storage or, for a copy of a
	// stored payload, its arrival, ends after the transfer expires, as no
	// pass keeps the transfer again. Later payloads do not: each would send
	// a report at once and use up NonMaxRetransmit while the client is
	// still sending. The expiration is not moved.
	if p.keptBody && err == nil && !b.q1ReportFitsLocked(transfer) {
		transfer.reportDue = true
	}
	if duplicate || err != nil {
		b.q1ReceiveBytes -= cost
		transfer.bytes -= cost
		b.qReleaseBytes(cost)
	}
	if err != nil {
		b.endQ1TransferLocked(r, key, transfer, err)
		return false, duplicate, err
	}
	return complete, duplicate, nil
}

func (b *Engine[C]) respondQ1Incomplete(w *responsewriter.ResponseWriter[C], r *pool.Message, key string,
	transfer *q1ReceiveTransfer, assembly *Assembly, p q1Parameters, duplicate bool,
) error {
	if _, exists := assembly.FirstMissing(); !exists {
		return nil
	}
	if r.Type() != message.NonConfirmable {
		return nil
	}
	if _, err := b.scheduleQ1MissingAttempt(key, transfer, true); err != nil {
		if !errors.Is(err, ErrQBlockScheduleFull) {
			// The payload is refused; handleQBlock1 releases the transfer.
			return err
		}
		// The payload is stored, so refusing it would tell the client to give
		// up a body the server keeps. The report is armed by the next payload
		// of the body or by CheckExpirations once the scheduler has room. The
		// refusal is reported once per pending report, by the first payload
		// that meets it (notifiedGen).
		if !errors.Is(err, errQ1ScheduleFullRepeated) {
			b.errors(fmt.Errorf("cannot schedule Q-Block1 missing payload report: %w", err))
		}
	}
	if duplicate {
		return b.replayQ1Continue(w, transfer, p.num)
	}
	// Other payloads may have filled the gap while the report was scheduled
	// or the error callback ran, so the answer follows the gap as it is now.
	firstMissing, exists := assembly.FirstMissing()
	if !exists {
		return nil
	}
	if p.num/b.config.MaxPayloads > firstMissing/b.config.MaxPayloads {
		return b.respondQ1Missing(w, key, transfer, assembly, p.num, p.value)
	}
	if firstMissing <= 0 || firstMissing%b.config.MaxPayloads != 0 {
		return nil
	}
	// A NON Continue confirms a complete set even when an earlier lost
	// payload, rather than its last NUM, completed it.
	confirmed, _ := EncodeQBlockOption(p.szx, firstMissing-1, true)
	b.q1ReceiveMu.Lock()
	// A body ended meanwhile keeps no Continue state; settleQ1Payload answers
	// the payload with the error that ended it. A body released meanwhile
	// answers no payload.
	if b.q1Receivers[key] != transfer || transfer.completed || transfer.continuedThrough >= firstMissing-1 {
		b.q1ReceiveMu.Unlock()
		return nil
	}
	transfer.continuedThrough = firstMissing - 1
	if transfer.continues == nil {
		transfer.continues = make(map[int64]uint32)
	}
	transfer.continues[p.num] = confirmed
	b.q1ReceiveMu.Unlock()
	respondQBlock1(w, codes.Continue, confirmed, nil)
	return nil
}

// replayQ1Continue answers a copy of payload num of transfer with the
// Continue its first copy got, if any. A body released or ended meanwhile,
// as by an expiration pass while the error callback ran, keeps no Continue
// state (deleteQ1TransferLocked, endQ1TransferLocked), so it answers none.
func (b *Engine[C]) replayQ1Continue(w *responsewriter.ResponseWriter[C], transfer *q1ReceiveTransfer, num int64) error {
	b.q1ReceiveMu.Lock()
	reply, exists := transfer.continues[num]
	b.q1ReceiveMu.Unlock()
	if !exists {
		return nil
	}
	respondQBlock1(w, codes.Continue, reply, nil)
	return nil
}

// respondQ1Missing answers payload num of a later set than the first
// incomplete one with a 4.08 for the missing payloads of that set.
func (b *Engine[C]) respondQ1Missing(w *responsewriter.ResponseWriter[C], key string, transfer *q1ReceiveTransfer,
	assembly *Assembly, num int64, value uint32,
) error {
	// Another payload may have completed the body since this one was
	// stored. The completion is claimed under q1ReceiveMu together with the
	// payload that fills the last gap, so the missing set read under it is
	// empty only for a completed body, which the application has accepted:
	// this payload then gets no answer, not a report. Payloads are stored
	// under q1ReceiveMu too, so the gap read with the missing set tells
	// whether num is still past the first incomplete set; once another
	// payload filled that set, the missing payloads are num's own set's,
	// which its report deadline asks for, not this answer.
	b.q1ReceiveMu.Lock()
	var missing []uint32
	firstMissing, exists := assembly.FirstMissing()
	if !transfer.completed && exists && num/b.config.MaxPayloads > firstMissing/b.config.MaxPayloads {
		missing = assembly.missingSet(b.config.MaxPayloads)
	}
	b.q1ReceiveMu.Unlock()
	if len(missing) == 0 {
		return nil
	}
	reported, report, err := b.encodeQ1MissingReport(missing, w.Message().Token(), value)
	b.q1ReceiveMu.Lock()
	// A body released meanwhile, as by an expiration pass while the error
	// callback ran, answers no payload: its payloads can no longer join it.
	// Nor does a body another payload completed while the report was built,
	// whatever the report's outcome: the completed transfer stays at its key
	// to replay its response. A body still receiving gets the encoding
	// error.
	if b.q1Receivers[key] != transfer || transfer.completed {
		b.q1ReceiveMu.Unlock()
		return nil
	}
	if err != nil {
		b.q1ReceiveMu.Unlock()
		return err
	}
	sameReport := len(transfer.reportedMissing) == len(reported)
	if sameReport {
		for i := range reported {
			if transfer.reportedMissing[i] != reported[i] {
				sameReport = false
				break
			}
		}
	}
	suppress := sameReport && time.Since(transfer.reportedAt) < b.config.NonReceiveTimeout
	if !suppress {
		transfer.reportedMissing = append(transfer.reportedMissing[:0], reported...)
		transfer.reportedAt = time.Now()
	}
	b.q1ReceiveMu.Unlock()
	if suppress {
		return nil
	}
	respondQBlock1(w, codes.RequestEntityIncomplete, value, report)
	return nil
}

func (b *Engine[C]) encodeQ1MissingReport(missing []uint32, token message.Token, value uint32) ([]uint32, []byte, error) {
	const maxCoAPMessageSize = 1<<16 - 1
	maxDatagramSize := uint32(maxCoAPMessageSize)
	if provider, ok := any(b.cc).(interface{ QBlockMaxDatagramSize() uint32 }); ok {
		if size := provider.QBlockMaxDatagramSize(); size > 0 {
			maxDatagramSize = size
		}
	}
	// CoAP header, token, Content-Format option, Q-Block1 option, and payload
	// marker. The connection's datagram limit already reserves DTLS overhead.
	envelopeSize := uint32(10) + uint32(len(token)) + coapUintSize(value) // #nosec G115 -- CoAP tokens are at most 8 bytes.
	if envelopeSize >= maxDatagramSize {
		return nil, nil, ErrQBlockTooLarge
	}
	payloadLimit := int(maxDatagramSize - envelopeSize)
	reported := make([]uint32, 0, len(missing))
	var report []byte
	for _, block := range missing {
		encoded, err := EncodeMissingBlocks(nil, []uint32{block})
		if err != nil {
			return nil, nil, err
		}
		if len(report)+len(encoded) > payloadLimit {
			break
		}
		report = append(report, encoded...)
		reported = append(reported, block)
	}
	if len(reported) == 0 {
		return nil, nil, ErrQBlockTooLarge
	}
	return reported, report, nil
}

func coapUintSize(value uint32) uint32 {
	switch {
	case value == 0:
		return 0
	case value <= 0xff:
		return 1
	case value <= 0xffff:
		return 2
	default:
		return 3
	}
}

func (b *Engine[C]) completeQ1(w *responsewriter.ResponseWriter[C], r *pool.Message, key string,
	transfer *q1ReceiveTransfer, maxSZX SZX, remoteAddr net.Addr,
	next func(*responsewriter.ResponseWriter[C], *pool.Message),
) error {
	// r claimed the completion when it stored the final payload
	// (storeQ1PayloadLocked), so the body is r's to deliver.
	b.q1ReceiveMu.Lock()
	current := b.q1Receivers[key] == transfer
	assembly := transfer.assembly
	first := transfer.initialContext
	transfer.initialContext = nil
	b.q1ReceiveMu.Unlock()
	if !current || assembly == nil {
		return context.Canceled
	}

	// claim holds the observation slot of a registration until it is
	// registered (registerCompletedQ1Observation).
	var claim qObservationClaim
	defer b.releaseQObservationClaim(&claim)
	q2Request, err := b.prepareQ1ResponseRequest(w, r, transfer, q1Body{assembly: assembly, first: first}, remoteAddr, &claim, next)
	if err != nil {
		return err
	}
	answered := q2Request.Context()
	if err := b.completeQ1Response(w, r, transfer, q1ResponseRequest{request: q2Request, claim: &claim}, maxSZX, remoteAddr, next); err != nil {
		return err
	}
	if observationidentity.FirstPayload(answered) != nil {
		// The response answers the first payload too, whatever token it has.
		w.Message().SetContext(answered)
	}
	return b.storeQ1Response(w, r, key, transfer)
}

// q1Body is a completed Q-Block1 body with the context of its first payload.
type q1Body struct {
	assembly *Assembly
	first    q1ReportContext
}

func (b *Engine[C]) prepareQ1ResponseRequest(w *responsewriter.ResponseWriter[C], r *pool.Message,
	transfer *q1ReceiveTransfer, received q1Body, remoteAddr net.Addr, claim *qObservationClaim,
	next func(*responsewriter.ResponseWriter[C], *pool.Message),
) (*pool.Message, error) {
	body, err := received.assembly.ReadSeeker()
	if err != nil {
		return nil, err
	}
	request := b.cloneMessage(r)
	request.Remove(message.QBlock1)
	request.Remove(message.Size1)
	// RFC 9177 does not say which token of a Q-Block1 body names the
	// observation of a registration or deregistration (RFC 7641 section 3.6).
	// This library takes the token of the first payload, which its client keeps
	// for that payload; later payloads use new tokens. A deregistration
	// repeats the registration as the client made it, which may have had no
	// Q-Block2 option.
	if restoresInitialToken(r) {
		request.SetToken(transfer.initialToken)
		request.SetContext(observationidentity.WithFirstPayload(request.Context(), received.first.context()))
	}
	request.SetBody(body)
	// The observation slot of a registration is decided before the handler
	// runs. When none is left, neither the handler nor the Q-Block2 response
	// see Observe, so the request is served as a normal request and the
	// handler adds no observer (RFC 7641 Section 4.1).
	refused := isQObservationRegistration(request) && !b.claimQObservationSlot(request, remoteAddr, claim)
	if refused {
		request.Remove(message.Observe)
	}
	q2Request := b.cloneMessage(request)
	q2Request.SetBody(nil)
	generation := request.Generation()
	next(w, request)
	b.releaseUnlessHijacked(request, generation)
	if refused {
		w.Message().Remove(message.Observe)
	}
	return q2Request, nil
}

func restoresInitialToken(r *pool.Message) bool {
	observe, err := r.Observe()
	if err != nil {
		return false
	}
	return observe == 1 || observe == 0 && r.HasOption(message.QBlock2)
}

// q1ResponseRequest is the request that asks for the response of a
// completed Q-Block1 body, with the observation slot its registration
// claimed, if any.
type q1ResponseRequest struct {
	request *pool.Message
	claim   *qObservationClaim
}

func (b *Engine[C]) completeQ1Response(w *responsewriter.ResponseWriter[C], r *pool.Message,
	transfer *q1ReceiveTransfer, q2 q1ResponseRequest, maxSZX SZX, remoteAddr net.Addr,
	next func(*responsewriter.ResponseWriter[C], *pool.Message),
) error {
	q2Request, claim := q2.request, q2.claim
	defer b.releaseUnlessHijacked(q2Request, q2Request.Generation())
	b.ensureQBlock2Capability(q2Request, transfer.szx)
	if b.splitsQ1Response(w.Message(), transfer.szx, maxSZX) {
		if err := b.prepareQBlock2Response(w, r, q2Request, maxSZX, remoteAddr, claim, next); err != nil {
			return err
		}
	}
	return b.registerCompletedQ1Observation(w, q2Request, maxSZX, remoteAddr, claim)
}

// splitsQ1Response reports whether the response to a Q-Block1 body sent at szx
// needs Q-Block2. One that fits whole in a datagram of the connection stays
// whole, even when it is larger than maxSZX, so that it can be repeated whole.
func (b *Engine[C]) splitsQ1Response(response *pool.Message, szx, maxSZX SZX) bool {
	size, err := response.BodySize()
	if err != nil {
		return false
	}
	return size > szx.Size() || size > maxSZX.Size() && b.q2OverDatagramBudget(response)
}

func (b *Engine[C]) ensureQBlock2Capability(request *pool.Message, szx SZX) {
	if request.HasOption(message.QBlock2) {
		return
	}
	capability, _ := EncodeQBlockOption(szx, 0, true)
	request.SetOptionUint32(message.QBlock2, capability)
}

func (b *Engine[C]) prepareQBlock2Response(
	w *responsewriter.ResponseWriter[C], r, q2Request *pool.Message, maxSZX SZX, remoteAddr net.Addr,
	claim *qObservationClaim, next func(*responsewriter.ResponseWriter[C], *pool.Message),
) error {
	if observe, observeErr := q2Request.Observe(); observeErr == nil && observe == 0 {
		b.cancelQObservationOf(q2Request, remoteAddr)
	}
	// The response is sent at the block size handleQBlock2 negotiates.
	szx, err := b.q2ResponseSZX(q2Request, maxSZX)
	if err != nil {
		return err
	}
	// The response of a registration is retained with its claimed
	// observation slot, which registerCompletedQ1Observation takes over.
	if err := b.cacheQBlock2ResponseForRequest(r.Context(), q2TransferKey(q2Request, remoteAddr),
		qTransferKey(q2Request, remoteAddr, nil, true), w.Message(), r.Type(),
		q2RequestOrigin{messageID: q2Request.MessageID(), hasMessageID: true, claim: claim, szx: szx}); err != nil {
		return err
	}
	// q2Request has no payload and, when the upload had no Q-Block2 option,
	// asks for the entire body (ensureQBlock2Capability). It still keeps the
	// Request-Tag that every Q-Block1 request carries (validateQBlock1, RFC
	// 9177 Section 4.3), so isQ2NewRequest does not take it for a new request
	// and handleQBlock2 answers it from the response just cached. That of a
	// deregistration is found by the message ID.
	return b.handleQBlock2(w, q2Request, maxSZX, remoteAddr, next)
}

func (b *Engine[C]) registerCompletedQ1Observation(
	w *responsewriter.ResponseWriter[C], q2Request *pool.Message, maxSZX SZX, remoteAddr net.Addr,
	claim *qObservationClaim,
) error {
	if !w.Message().HasOption(message.Observe) || !q2Request.HasOption(message.Observe) {
		return nil
	}
	observe, err := q2Request.Observe()
	if err != nil {
		return err
	}
	if observe != 0 {
		return nil
	}
	// The notifications are sent at the size of a Q-Block2 response, not at
	// that of the upload, which may not fit in a datagram of this connection.
	szx, err := b.q2ResponseSZX(q2Request, maxSZX)
	if err != nil {
		return err
	}
	return b.registerQObservation(q2Request, remoteAddr, szx, claim)
}

func (b *Engine[C]) storeQ1Response(w *responsewriter.ResponseWriter[C], r *pool.Message, key string,
	transfer *q1ReceiveTransfer,
) error {
	stored := b.cc.AcquireMessage(r.Context())
	if err := w.Message().Clone(stored); err != nil {
		b.cc.ReleaseMessage(stored)
		return err
	}
	b.q1ReceiveMu.Lock()
	if b.q1Receivers[key] != transfer {
		b.q1ReceiveMu.Unlock()
		b.cc.ReleaseMessage(stored)
		return nil
	}
	b.keepQ1ResponseLocked(transfer, stored)
	b.q1ReceiveMu.Unlock()
	return nil
}

// keepQ1ResponseLocked replaces the body of transfer by stored, its final
// response: once the body is delivered its sparse chunks are dropped, the
// completed marker keeps the application from seeing it again, and stored is
// what later payloads are answered with. One block and the ordinary options of
// stored come with the transfer slot; anything beyond is charged to the byte
// budgets, on top of what the body of the upload holds already: only the growth
// is reserved, so a response that costs no more than the upload did is always
// kept. If the growth does not fit, stored is released instead of kept, and
// later payloads are left unanswered. q1ReceiveMu must be held.
func (b *Engine[C]) keepQ1ResponseLocked(transfer *q1ReceiveTransfer, stored *pool.Message) {
	transfer.assembly = nil
	transfer.continues = nil
	size, err := stored.BodySize()
	growth := max(0, size-qBlockMaxSZX.Size()) + qOptionsCost(stored) - transfer.bytes
	if err != nil || (growth > 0 && !b.qReserveBytes(growth)) {
		b.cc.ReleaseMessage(stored)
		stored, growth = nil, -transfer.bytes
	}
	if growth < 0 {
		b.qReleaseBytes(-growth)
	}
	b.q1ReceiveBytes += growth
	transfer.bytes += growth
	transfer.response = stored
}

// scheduleQ1Missing arms the missing-payload report of transfer, a NON
// transfer at key. It does nothing once transfer has completed or is no
// longer the one at key, so an attempt for a transfer that expired or was
// replaced does not arm a report for a new transfer under the same key.
func (b *Engine[C]) scheduleQ1Missing(key string, transfer *q1ReceiveTransfer) error {
	_, err := b.scheduleQ1MissingAttempt(key, transfer, false)
	return err
}

// scheduleQ1MissingAttempt is scheduleQ1Missing that also returns the number
// of the attempt it made, or zero when it made none. With claim, as for a
// payload, a full scheduler's refusal claims its notification
// (notifiedGen): the error is errQ1ScheduleFullRepeated unless this attempt
// is the one to report it.
func (b *Engine[C]) scheduleQ1MissingAttempt(key string, transfer *q1ReceiveTransfer, claim bool) (uint64, error) {
	transport, ok := any(b.cc).(Transport)
	if !ok {
		return 0, errors.New("Q-Block timer transport unavailable")
	}
	b.q1ReceiveMu.Lock()
	if b.q1Receivers[key] != transfer || transfer.completed || transfer.mode != message.NonConfirmable {
		b.q1ReceiveMu.Unlock()
		return 0, nil
	}
	deadline := b.q1ReportDeadlineLocked(transfer)
	transfer.reportAttempt++
	attempt, scheduledGen := transfer.reportAttempt, transfer.scheduledGen
	if transfer.reportJobs == nil {
		transfer.reportJobs = make(map[uint64]uint64)
	}
	transfer.reportJobs[attempt] = 0
	b.q1ReceiveMu.Unlock()
	kept, err := scheduleQBlockKept(transport, "q1:"+key, deadline, func() error {
		return b.runQ1MissingReport(transport, key, transfer, attempt)
	})
	result := q1ScheduleResult{
		attempt: attempt, deadline: deadline, err: err, kept: kept, claim: claim, scheduledGen: scheduledGen,
	}
	if b.setQ1UnscheduledReport(key, transfer, result) {
		return attempt, err
	}
	if claim && errors.Is(err, ErrQBlockScheduleFull) {
		err = errQ1ScheduleFullRepeated
	}
	return attempt, err
}

// errQ1ScheduleFullRepeated is the refusal of a report by a full scheduler
// that a payload already reported for the pending report (notifiedGen). The
// payload does not report it again through the error callback, as the
// expiration pass and the report job do not either.
var errQ1ScheduleFullRepeated = fmt.Errorf("%w: report already pending", ErrQBlockScheduleFull)

// q1ScheduleResult is the result of an attempt to schedule a report: the
// attempt's number, the report's deadline and the scheduler's error, whether
// the scheduler kept an earlier job in place of the attempt's, and whether a
// full scheduler's refusal claims its notification.
type q1ScheduleResult struct {
	attempt  uint64
	deadline time.Time
	err      error
	kept     bool
	claim    bool
	// scheduledGen is the transfer's count of accepted jobs when the
	// attempt started.
	scheduledGen uint64
}

// runQ1MissingReport runs the report job that the given attempt armed for
// transfer at key: it sends the missing-payload report of the transfer at
// key and arms the next one, or, while that report is not due, arms it
// again.
func (b *Engine[C]) runQ1MissingReport(transport Transport, key string, transfer *q1ReceiveTransfer,
	attempt uint64,
) error {
	b.q1ReceiveMu.Lock()
	// The scheduler no longer holds this job (reportJobs). A job that runs
	// before its attempt records the acceptance was accepted, so it ends the
	// episode of refusals now (scheduledGen), before its rearm can meet a
	// new refusal; the late record does not count it again.
	if accepted, ok := transfer.reportJobs[attempt]; ok && accepted == 0 {
		transfer.scheduledGen++
		transfer.reportJobs[attempt] = q1ReportJobRan
	} else {
		delete(transfer.reportJobs, attempt)
	}
	current := b.q1Receivers[key]
	if current == nil || current.completed || current.mode != message.NonConfirmable {
		b.q1ReceiveMu.Unlock()
		return nil
	}
	// A body that expired owing its report has it armed at once, even when
	// a later payload moved the report's deadline past now: the body is
	// kept only for the owed report, so waiting for that deadline would
	// leave the report to the next expiration pass.
	if current == transfer && !current.expires.After(time.Now()) && b.owesQ1ReportLocked(current) {
		return b.armOwedQ1ReportUnlock(key, current)
	}
	deadline := b.q1ReportDeadlineLocked(current)
	// A job armed for an earlier transfer under key reports nothing for
	// current, but the scheduler may have kept it in place of current's
	// own job, so it arms that job instead.
	if current != transfer || time.Now().Before(deadline) {
		b.q1ReceiveMu.Unlock()
		return b.rearmQ1Missing(key, current)
	}
	if !current.expires.After(time.Now()) || current.retries >= b.config.NonMaxRetransmit {
		if b.owesQ1ReportLocked(current) {
			return b.armOwedQ1ReportUnlock(key, current)
		}
		b.deleteQ1TransferLocked(key, current)
		b.q1ReceiveMu.Unlock()
		return nil
	}
	if err := b.sendQ1ReportUnlock(transport, key, current); err != nil {
		return err
	}
	return b.rearmQ1Missing(key, current)
}

// rearmQ1Missing arms again, from its report job, the report of transfer at
// key. A full scheduler leaves the report pending (setQ1UnscheduledReport),
// for a later payload or expiration pass to arm, as when a payload arms it,
// so the job does not report it as an error.
func (b *Engine[C]) rearmQ1Missing(key string, transfer *q1ReceiveTransfer) error {
	if err := b.scheduleQ1Missing(key, transfer); !errors.Is(err, ErrQBlockScheduleFull) {
		return err
	}
	return nil
}

// q1ReportDeadlineLocked returns when the next report of transfer is due.
// q1ReceiveMu must be held.
func (b *Engine[C]) q1ReportDeadlineLocked(transfer *q1ReceiveTransfer) time.Time {
	if transfer.reportDue {
		return time.Now()
	}
	return transfer.updated.Add(b.config.NonReceiveTimeout << transfer.retries)
}

// q1ReportFitsLocked reports whether the next report of transfer, due
// NonReceiveTimeout after its progress time, is due before the transfer
// expires. q1ReceiveMu must be held.
func (b *Engine[C]) q1ReportFitsLocked(transfer *q1ReceiveTransfer) bool {
	return transfer.updated.Add(b.config.NonReceiveTimeout << transfer.retries).Before(transfer.expires)
}

// sendQ1ReportUnlock sends the missing-payload report of transfer, the NON
// transfer at key still receiving its body, and counts it. q1ReceiveMu must
// be held; it is released before the report is built and sent. A report that
// cannot be built or sent is handled by q1ReportFailed.
func (b *Engine[C]) sendQ1ReportUnlock(transport Transport, key string, transfer *q1ReceiveTransfer) error {
	nums := transfer.assembly.missingSet(b.config.MaxPayloads)
	token := bytes.Clone(transfer.token)
	value := transfer.lastValue
	ctx := transfer.reportContext.context()
	transfer.retries++
	now := time.Now()
	sent := q1ReportMark{
		retries: transfer.retries, retriesGen: transfer.retriesGen, due: transfer.reportDue,
		progressGen: transfer.progressGen,
	}
	transfer.updated = now
	transfer.reportDue = false
	transfer.sentGen++
	b.q1ReceiveMu.Unlock()
	_, report, err := b.encodeQ1MissingReport(nums, token, value)
	if err == nil {
		msg := b.cc.AcquireMessage(ctx)
		msg.SetToken(token)
		msg.SetCode(codes.RequestEntityIncomplete)
		msg.SetType(message.NonConfirmable)
		msg.SetContentFormat(message.AppMissingBlocksCBORSeq)
		msg.SetOptionUint32(message.QBlock1, value)
		msg.SetBody(bytes.NewReader(report))
		err = transport.SendQBlock(msg)
		b.cc.ReleaseMessage(msg)
	}
	if err != nil {
		b.q1ReportFailed(key, transfer, sent, err)
	}
	return err
}

// q1ReportMark is the report count of a transfer as a report that is being
// sent set it, and the generation of its resets then.
type q1ReportMark struct {
	retries    int
	retriesGen uint64
	// due is whether the report was due at once, as an owed report is
	// (armOwedQ1ReportLocked), and progressGen the payloads stored as
	// progress until its send.
	due         bool
	progressGen uint64
}

// q1ReportFailed handles err, the failure of the report of transfer at key,
// counted as sent, to be built or sent. The report is left pending, so a
// later payload of the body or CheckExpirations arms it again and a lost tail
// is still asked for; the transfer's expiration bounds these retries. The
// attempt is not counted, unless a payload filled the first missing payload
// since the report was counted (the reset generation in sent no longer
// matches): that payload set the count anew. Other payloads, which only move
// the progress time, do not keep the failed report counted. A closed
// connection leaves the transfer to expire; a write timeout does not close it
// (isContextError), so its report stays pending.
func (b *Engine[C]) q1ReportFailed(key string, transfer *q1ReceiveTransfer, sent q1ReportMark, err error) {
	b.q1ReceiveMu.Lock()
	defer b.q1ReceiveMu.Unlock()
	if b.q1Receivers[key] != transfer || !receivesQ1NON(transfer) || isContextError(err) {
		return
	}
	if transfer.retriesGen == sent.retriesGen && transfer.retries > 0 {
		transfer.retries--
	}
	// The job may run before the attempt that scheduled it records its
	// result; a new attempt number makes that result stale, so it cannot
	// clear the pending state set here.
	transfer.reportAttempt++
	transfer.unscheduled, transfer.unscheduledErr = true, err
	// A report that was due at once, such as an owed report, stays due at
	// once unless a payload stored meanwhile (progressGen) set a new
	// progress time, as when a payload is stored (addQ1PayloadLocked). Once
	// the transfer has used up its owed report (owedArmed), whether the
	// report was due at once or delayed by a payload, the retry is also due
	// at once when NonReceiveTimeout from the failed send, or from that
	// payload, ends after the transfer expires: no pass keeps the transfer
	// again, so the retry would otherwise never be sent. The expiration is
	// not moved. The retry is still armed by a payload or an expiration
	// pass, and sent by the report job.
	if (sent.due && transfer.progressGen == sent.progressGen) || (transfer.owedArmed && !b.q1ReportFitsLocked(transfer)) {
		transfer.reportDue = true
	}
}

// owesQ1ReportLocked reports whether transfer, which has expired, still owes
// the client a missing-payload report: a NON transfer still receiving its
// body whose report is pending, that may still send one, and whose owed
// report has not been armed yet. Its report job did not run, so with an
// expiration pass that runs less often than the body expires, the client
// would otherwise get neither a 4.08 nor an error for the payloads it lost.
// q1ReceiveMu must be held.
func (b *Engine[C]) owesQ1ReportLocked(transfer *q1ReceiveTransfer) bool {
	_, hasTransport := any(b.cc).(Transport)
	return hasTransport && transfer.unscheduled && !transfer.owedArmed && receivesQ1NON(transfer) &&
		transfer.retries < b.config.NonMaxRetransmit
}

// armOwedQ1ReportLocked prepares the report that transfer, expired at now,
// owes: the report is due at once, and the transfer is kept for one more
// NonReceiveTimeout, so the report job can run and the payloads it asks for
// can arrive, but no longer than q1SlotBound: the client sends the payloads
// a 4.08 asks for at once, so a large NonReceiveTimeout must not hold the
// transfer slot for that long. This is done once per transfer. The expiration is moved here,
// under q1ReceiveMu and before the report is scheduled, so a payload the
// report asks for finds the transfer alive rather than expired. The window
// starts when the report is armed, not at now: an expiration pass may run
// late after taking its time, and a window from that time could have ended
// already, so the report job would find the transfer expired.
func (b *Engine[C]) armOwedQ1ReportLocked(transfer *q1ReceiveTransfer, now time.Time) {
	transfer.owedArmed = true
	transfer.reportDue = true
	if armed := time.Now(); armed.After(now) {
		now = armed
	}
	transfer.expires = now.Add(min(b.config.NonReceiveTimeout, b.q1SlotBound()))
	transfer.expiresGen++
}

// armOwedQ1ReportUnlock arms, from a report job that found transfer at key
// expired, the report the transfer still owes (owesQ1ReportLocked), as an
// expiration pass would: the transfer is kept, under q1ReceiveMu, before the
// report is scheduled, so a payload of the body that arrives meanwhile finds
// it alive, and the report goes out without waiting for the next pass.
// q1ReceiveMu must be held; it is released before the report is scheduled.
func (b *Engine[C]) armOwedQ1ReportUnlock(key string, transfer *q1ReceiveTransfer) error {
	b.armOwedQ1ReportLocked(transfer, time.Now())
	owed := []q1UnscheduledReport{{
		key: key, transfer: transfer, expiresGen: transfer.expiresGen, sentGen: transfer.sentGen,
	}}
	b.q1ReceiveMu.Unlock()
	b.scheduleOwedQ1Reports(owed)
	return nil
}

// scheduleOwedQ1Reports schedules, due at once, the report each transfer in
// owed owes (armOwedQ1ReportLocked). The report is sent by the connection's
// job worker, never by the expiration pass, which may serve many connections
// in turn and must not wait for a send. A transfer whose report cannot be
// scheduled is released, as it has expired; a payload that kept it alive
// meanwhile (expiresGen) keeps it.
func (b *Engine[C]) scheduleOwedQ1Reports(owed []q1UnscheduledReport) {
	for _, report := range owed {
		attempt, err := b.scheduleQ1MissingAttempt(report.key, report.transfer, false)
		if err == nil {
			continue
		}
		if !errors.Is(err, ErrQBlockScheduleFull) && !isContextError(err) {
			b.errors(fmt.Errorf("cannot schedule Q-Block1 missing payload report: %w", err))
		}
		b.releaseOwedQ1Transfer(report, attempt)
	}
}

// releaseOwedQ1Transfer releases the transfer of report after the given
// attempt to schedule its owed report failed, unless the transfer is no
// longer the one at its key, a payload arrived meanwhile, a later
// attempt, which may have scheduled the report, has started, a job has
// meanwhile sent the report, or a job of the transfer may still run, also
// one an attempt that started earlier registered or that is still in
// flight (q1ReportJobPendingLocked), so the payloads that job asks for must
// find the transfer. When only such a job keeps it, the transfer is
// released once the last of those attempts is refused, unless anything
// else above happened meanwhile (owedRelease); otherwise it is still
// released when it expires again: the window its owed report gave it is
// not extended.
func (b *Engine[C]) releaseOwedQ1Transfer(report q1UnscheduledReport, attempt uint64) {
	b.q1ReceiveMu.Lock()
	defer b.q1ReceiveMu.Unlock()
	release := &q1OwedRelease{expiresGen: report.expiresGen, sentGen: report.sentGen, attempt: attempt}
	if !b.q1OwedReleaseHoldsLocked(report.key, report.transfer, release) {
		return
	}
	if q1ReportJobPendingLocked(report.transfer) {
		report.transfer.owedRelease = release
		return
	}
	b.deleteQ1TransferLocked(report.key, report.transfer)
}

// q1OwedRelease is the state of a transfer when an attempt to schedule its
// owed report failed: the moves of its expiration, the reports claimed for
// sending and the number of that attempt.
type q1OwedRelease struct {
	expiresGen uint64
	sentGen    uint64
	attempt    uint64
}

// q1OwedReleaseHoldsLocked reports whether transfer is still the NON
// transfer receiving its body at key, and neither a payload, a later
// attempt nor a sent report changed it since release was taken.
// q1ReceiveMu must be held.
func (b *Engine[C]) q1OwedReleaseHoldsLocked(key string, transfer *q1ReceiveTransfer, release *q1OwedRelease) bool {
	return release != nil && b.q1Receivers[key] == transfer && receivesQ1NON(transfer) &&
		transfer.expiresGen == release.expiresGen && transfer.sentGen == release.sentGen &&
		transfer.reportAttempt == release.attempt
}

// releaseDeferredQ1TransferLocked releases transfer at key once no job of
// it may run any more, if a failed attempt to schedule its owed report left
// it for such a job and nothing changed it since (owedRelease).
// q1ReceiveMu must be held.
func (b *Engine[C]) releaseDeferredQ1TransferLocked(key string, transfer *q1ReceiveTransfer) {
	if transfer.owedRelease == nil || q1ReportJobPendingLocked(transfer) {
		return
	}
	release := transfer.owedRelease
	transfer.owedRelease = nil
	if b.q1OwedReleaseHoldsLocked(key, transfer, release) {
		b.deleteQ1TransferLocked(key, transfer)
	}
}

// q1ReportJobPendingLocked reports whether a report job of transfer may
// still run: one the scheduler may hold, or the worker may have taken but
// not yet run under q1ReceiveMu (reportJobs). q1ReceiveMu must be held.
func q1ReportJobPendingLocked(transfer *q1ReceiveTransfer) bool {
	for _, accepted := range transfer.reportJobs {
		if accepted != q1ReportJobRan {
			return true
		}
	}
	return false
}

// q1ReportJobRan marks in reportJobs the attempt whose job ran before the
// attempt recorded the acceptance (runQ1MissingReport).
const q1ReportJobRan = ^uint64(0)

// setQ1UnscheduledReport records err, the result of the given attempt to
// schedule the report of transfer, unless transfer is no longer the one at
// key or a later attempt has started: attempts are counted per transfer, so
// a result for a transfer that expired or was dropped must not land on a new
// one under the same key. The report is pending when the scheduler refused
// it, and not once it is scheduled or the connection has closed. A report
// scheduled for a deadline that is not before the transfer expires would
// never be sent, so it stays pending, and the expiration pass arms it as the
// report the transfer owes (owesQ1ReportLocked).
//
// The body may have completed or ended, or its transfer been dropped, while
// the job was being scheduled, after the job under key was cancelled. A job
// scheduled then is cancelled again, so it does not hold a scheduler slot
// until its deadline, unless a NON transfer still receiving its body is at
// key: arming that transfer's report is then the job's (runQ1MissingReport).
//
// It reports whether the result claimed the notification of a full
// scheduler's refusal (notifiedGen): the first such refusal a payload meets
// while the transfer is current, for an attempt that started after the last
// job was accepted, until a job is accepted again.
func (b *Engine[C]) setQ1UnscheduledReport(key string, transfer *q1ReceiveTransfer, result q1ScheduleResult) bool {
	b.q1ReceiveMu.Lock()
	defer b.q1ReceiveMu.Unlock()
	// Runs before the unlock, once this result is recorded.
	defer b.releaseDeferredQ1TransferLocked(key, transfer)
	pending, ran := takeQ1ReportJobLocked(transfer, result.attempt)
	err := result.err
	if err == nil && !receivesQ1NON(b.q1Receivers[key]) {
		b.cancelQ1ReportLocked(key)
		return false
	}
	if b.q1Receivers[key] != transfer || transfer.completed {
		return false
	}
	if err == nil {
		recordQ1JobAcceptedLocked(transfer, result, pending, ran)
	}
	// A refusal claims the notification only if no job was accepted since
	// its attempt started: such a job ended the episode of refusals the
	// claim would belong to.
	notify := result.claim && errors.Is(err, ErrQBlockScheduleFull) &&
		transfer.scheduledGen == result.scheduledGen && transfer.notifiedGen != transfer.scheduledGen+1
	if notify {
		transfer.notifiedGen = transfer.scheduledGen + 1
	}
	if transfer.reportAttempt != result.attempt {
		return notify
	}
	transfer.unscheduled, transfer.unscheduledErr = false, nil
	switch {
	case err != nil && !isContextError(err):
		transfer.unscheduled, transfer.unscheduledErr = true, err
	case err == nil:
		if !result.deadline.Before(transfer.expires) {
			transfer.unscheduled = true
		}
	}
	return notify
}

// takeQ1ReportJobLocked removes the given attempt from the report jobs of
// transfer and reports whether its job may still run (pending) or ran
// before the attempt recorded its result (ran). q1ReceiveMu must be held.
func takeQ1ReportJobLocked(transfer *q1ReceiveTransfer, attempt uint64) (pending, ran bool) {
	accepted, ok := transfer.reportJobs[attempt]
	delete(transfer.reportJobs, attempt)
	ran = ok && accepted == q1ReportJobRan
	return ok && !ran, ran
}

// recordQ1JobAcceptedLocked records that the scheduler accepted the job of
// the given attempt for transfer (scheduledGen), unless the job's run, as
// ran tells, already did, and counts it as one that may still run
// (reportJobs) unless it already started to run, as pending tells. A job the
// scheduler kept an earlier one in place of is neither: the kept job's own
// attempt counts that acceptance, so the episode of refusals it ended is
// not ended again. q1ReceiveMu must be held.
func recordQ1JobAcceptedLocked(transfer *q1ReceiveTransfer, result q1ScheduleResult, pending, ran bool) {
	if result.kept {
		return
	}
	if !ran {
		transfer.scheduledGen++
	}
	// The job replaced those accepted before its attempt started; one
	// accepted later may have replaced it instead.
	maps.DeleteFunc(transfer.reportJobs, func(_, accepted uint64) bool {
		return accepted != 0 && accepted <= result.scheduledGen
	})
	if pending {
		transfer.reportJobs[result.attempt] = transfer.scheduledGen
	}
}

// receivesQ1NON reports whether transfer is a NON transfer still receiving
// its body, the only kind whose missing-payload report is armed.
func receivesQ1NON(transfer *q1ReceiveTransfer) bool {
	return transfer != nil && !transfer.completed && transfer.mode == message.NonConfirmable
}

// settleQ1Payload settles the answer to r, a payload of transfer at key that
// failed with err or, when err is nil, was answered as part of an incomplete
// body. If another payload has ended the body with an error meanwhile, r is
// answered with that error instead, as a later payload of the body would be:
// the client must not get a Continue, a report or another error for a body
// that has ended. Otherwise a payload that failed ends the body, unless it
// has completed or the transfer is no longer the one at key.
func (b *Engine[C]) settleQ1Payload(w *responsewriter.ResponseWriter[C], r *pool.Message, key string,
	transfer *q1ReceiveTransfer, err error,
) error {
	b.q1ReceiveMu.Lock()
	current := b.q1Receivers[key] == transfer
	var endErr error
	if current {
		endErr = transfer.endErr
	}
	if endErr == nil && err != nil && current && !transfer.completed {
		b.endQ1TransferLocked(r, key, transfer, err)
	}
	b.q1ReceiveMu.Unlock()
	if b.answerQ1Ended(w, r, endErr) {
		return nil
	}
	return err
}

// retryQ1Missing schedules again the missing-payload reports that the
// scheduler refused, so a body whose last payloads were lost still gets its
// 4.08 before it expires. A refusal keeps the report pending; a full
// scheduler is expected to free up and is not reported, and another error
// is reported only when it differs from the previous refusal.
func (b *Engine[C]) retryQ1Missing(pending []q1UnscheduledReport) {
	for _, report := range pending {
		err := b.scheduleQ1Missing(report.key, report.transfer)
		if err == nil || errors.Is(err, ErrQBlockScheduleFull) || isContextError(err) {
			continue
		}
		if report.err == nil || errors.Is(report.err, ErrQBlockScheduleFull) || report.err.Error() != err.Error() {
			b.errors(fmt.Errorf("cannot schedule Q-Block1 missing payload report: %w", err))
		}
	}
}

// isContextError reports whether err ends with its context, as when the
// connection closes. A write timeout, such as the DTLS server's, also wraps
// context.DeadlineExceeded, but the connection stays open and a later write
// can succeed, so it is not a context error.
func isContextError(err error) bool {
	if errors.Is(err, writecontext.ErrWriteTimeout) {
		return false
	}
	return errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded)
}

// q1UnscheduledReport is a pending report collected by an expiration pass:
// the transfer it belongs to, its key and its last refusal.
type q1UnscheduledReport struct {
	key      string
	transfer *q1ReceiveTransfer
	err      error
	// expiresGen counts the moves of the transfer's expiration up to the
	// one its owed report made (armOwedQ1ReportLocked), and sentGen the
	// reports claimed for sending until then.
	expiresGen uint64
	sentGen    uint64
}

// respondQBlock1 answers the payload block with a 2.31 or 4.08 that controls
// the transfer, with report as the missing blocks. It is no response to the
// request, so No-Response (RFC 7967) does not suppress it: the client would
// send payloads again that arrived, or wait for the report.
func respondQBlock1[C responsewriter.Client](
	w *responsewriter.ResponseWriter[C],
	code codes.Code,
	block uint32,
	report []byte,
) {
	response := w.Message()
	response.SetCode(code)
	response.ResetOptionsTo(nil)
	if report == nil {
		response.SetBody(nil)
	} else {
		response.SetContentFormat(message.AppMissingBlocksCBORSeq)
		response.SetBody(bytes.NewReader(report))
	}
	response.SetOptionUint32(message.QBlock1, block)
}

func (b *Engine[C]) cacheQ1FinalError(r *pool.Message, remoteAddr net.Addr, response *pool.Message) {
	tag, err := r.RequestTag()
	if err != nil {
		return
	}
	key := qTransferKey(r, remoteAddr, tag, false)
	b.q1ReceiveMu.Lock()
	defer b.q1ReceiveMu.Unlock()
	transfer := b.q1Receivers[key]
	// An ended body answers its later payloads from endErr; it stores no
	// response.
	if transfer == nil || !transfer.completed || transfer.response != nil || transfer.endErr != nil ||
		transfer.completionSequence != r.Sequence() || transfer.completionToken != string(r.Token()) {
		return
	}
	stored := b.cc.AcquireMessage(r.Context())
	if err := response.Clone(stored); err != nil {
		b.cc.ReleaseMessage(stored)
		return
	}
	b.keepQ1ResponseLocked(transfer, stored)
}

// replayQ1CompletedUnlock answers r, a payload of the completed or ended body
// of transfer. q1ReceiveMu must be held; it is released before the response
// is set, because setting it may report through the error callback, which
// may call back into the engine. A payload of a body ended by an error gets
// the response for that error, set when the body ended, so it is answered
// even before the payload that ended the body is.
func (b *Engine[C]) replayQ1CompletedUnlock(w *responsewriter.ResponseWriter[C], r *pool.Message,
	transfer *q1ReceiveTransfer,
) error {
	endErr := transfer.endErr
	var replay *pool.Message
	var err error
	if endErr == nil && transfer.response != nil {
		replay = b.cc.AcquireMessage(r.Context())
		// The token that names the observation of a registration (see
		// prepareQ1ResponseRequest).
		named := transfer.completionToken
		if restoresInitialToken(r) {
			named = string(transfer.initialToken)
		}
		if string(r.Token()) != named {
			replay.SetContext(observationidentity.WithRepeatedAnswer(r.Context()))
		}
		err = transfer.response.Clone(replay)
	}
	b.q1ReceiveMu.Unlock()
	if b.answerQ1Ended(w, r, endErr) || replay == nil {
		return nil
	}
	if err != nil {
		b.cc.ReleaseMessage(replay)
		return err
	}
	replay.SetToken(r.Token())
	w.SetMessage(replay)
	return nil
}

// answerQ1Ended answers r with endErr, the error that ended its body, if
// there is one, and reports whether it did. q1ReceiveMu must not be held.
func (b *Engine[C]) answerQ1Ended(w *responsewriter.ResponseWriter[C], r *pool.Message, endErr error) bool {
	if endErr == nil {
		return false
	}
	b.setQ1ErrorResponse(w, r, endErr)
	return true
}
