package qblock

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"net"
	"slices"
	"time"

	"github.com/plgd-dev/go-coap/v3/message"
	"github.com/plgd-dev/go-coap/v3/message/codes"
	"github.com/plgd-dev/go-coap/v3/message/pool"
	"github.com/plgd-dev/go-coap/v3/net/blockwise/internal/blocks"
	"github.com/plgd-dev/go-coap/v3/net/responsewriter"
)

type q2SendTransfer struct {
	message                *pool.Message
	cancelPendingSend      context.CancelFunc
	expires                time.Time
	size                   int64
	sentThrough            int64
	delay                  time.Duration
	asyncSendPending       bool
	asyncWaiters           map[string]q2AsyncWaiter
	asyncRecoveryWaiters   int
	recoveryJobs           map[string]*q2RecoveryJob
	identity               string
	mode                   message.Type
	observationSlot        bool
	hasRequestMessageID    bool
	requestMessageID       int32
	terminalObservationKey string
	// heldObservationSlot marks a transfer that holds an observation slot of
	// its own instead of sharing that of its observation (observationSlot): a
	// terminal notification that took over the slot of the observation it
	// ended, or a registration response retained with the slot its
	// registration claimed until the registration takes the slot over.
	// Retiring the transfer releases that slot.
	heldObservationSlot bool
	// observation is the registration whose notification, with an Observe
	// option, the transfer carries, or nil.
	observation *qObservation
	// observationCanceled marks a transfer ended because its observation was
	// canceled, so that its WriteNotification returns
	// ErrQBlockObservationCanceled.
	observationCanceled bool
	recoveryUntil       time.Time
	// superseded marks a transfer whose resource was answered again by an
	// unretained single-block response, or whose bodyless request was
	// answered again by a newer retained transfer. Only a request with the token of the
	// transfer still reaches it; the go-coap client recovers with new tokens.
	superseded bool
	// bodylessRequest marks a transfer created for a body-method request
	// without a payload. Its identity then covers the whole request, so a
	// newer transfer of the same identity only holds a newer representation
	// and supersedes it (markQ2BodylessRequestLocked).
	bodylessRequest bool
	// replaced marks a transfer replaced by a newer response or notification
	// for the same key, as opposed to one that expired or whose observation
	// was canceled.
	replaced bool
	// loanSuperseded marks a lent quota whose replacement must not be
	// committed, because a newer notification arrived while it was copied.
	loanSuperseded bool
	// quotaLent marks a transfer whose byte quota a replacement notification
	// borrows while it copies its body outside q2SendMu. Retiring the transfer
	// then leaves its bytes charged until that replacement settles.
	quotaLent bool
	// setClaims holds the pending claims of whole-body NON requests on their
	// sets (claimQ2Set).
	setClaims map[*q2SetClaim]struct{}
}

// q2AsyncWaiter is a CON payload job parked on its transfer while another
// payload of the transfer awaits its ACK.
type q2AsyncWaiter struct {
	transport Transport
	run       func() error
	recovery  bool
}

// cancelQ2JobLocked removes the scheduled body job of a retired transfer, so
// that it cannot keep the scheduler slot, and its earlier deadline, of the
// next transfer with the same key. q2SendMu must be held; the connection
// scheduler lock is taken after it.
func (b *Engine[C]) cancelQ2JobLocked(key string) {
	if transport, ok := any(b.cc).(Transport); ok {
		transport.CancelQBlock("q2:" + key)
	}
}

// cancelQ2PendingSendsLocked cancels the CON payload awaiting an ACK, drops
// the jobs parked behind it and removes its scheduled recovery jobs. q2SendMu
// must be held.
func (b *Engine[C]) cancelQ2PendingSendsLocked(transfer *q2SendTransfer) {
	if transfer.cancelPendingSend != nil {
		transfer.cancelPendingSend()
		transfer.cancelPendingSend = nil
	}
	b.q2AsyncRecoveryWaiters -= transfer.asyncRecoveryWaiters
	transfer.asyncRecoveryWaiters = 0
	transfer.asyncWaiters = nil
	for jobKey, tracked := range transfer.recoveryJobs {
		tracked.transport.CancelQBlock(jobKey)
	}
	transfer.recoveryJobs = nil
}

type q2ResponseLoadContext struct {
	remote   net.Addr
	key      string
	identity string
	szx      SZX
	num      int64
	more     bool
	// bodyless marks a body-method request without a payload
	// (isQ2BodylessRequest).
	bodyless bool
	// recovery marks a bodyless request that asks for blocks of an earlier
	// response (isQ2BodylessRecovery).
	recovery bool
	// claim holds the observation slot of a registration (Observe 0).
	claim *qObservationClaim
}

// q2RequestOrigin describes the request whose response a transfer retains.
type q2RequestOrigin struct {
	// messageID is the message ID of the request, if hasMessageID.
	messageID    int32
	hasMessageID bool
	// bodyless marks a body-method request without a payload
	// (isQ2BodylessRequest).
	bodyless bool
	// claim holds the observation slot of a registration, which retains its
	// response when that response has Observe (observationClaim).
	claim *qObservationClaim
}

// observationClaim returns the claim of the registration whose response, an
// Observe response, is retained with the claimed observation slot instead of
// a transfer slot, or nil: the registration takes the slot over from the
// retained response (registerQObservation), so a registration needs no free
// transfer slot. Other responses, those of a registration served without
// Observe included, use a transfer slot, and notifications (generation) the
// slot of their observation.
func (o *q2RequestOrigin) observationClaim(generation *qObservation, response *pool.Message) *qObservationClaim {
	if generation != nil || o == nil || o.claim == nil || !o.claim.held || !response.HasOption(message.Observe) {
		return nil
	}
	return o.claim
}

func q2TransferKey(r *pool.Message, remoteAddr net.Addr) string {
	key := bytes.NewBufferString(qTransferKey(r, remoteAddr, nil, true))
	blocks.WriteExchangeKeyPart(key, r.Token())
	return key.String()
}

func (b *Engine[C]) handleQBlock2(
	w *responsewriter.ResponseWriter[C],
	r *pool.Message,
	maxSZX SZX,
	remoteAddr net.Addr,
	next func(w *responsewriter.ResponseWriter[C], r *pool.Message),
) error {
	szx, num, more, negotiated, err := b.negotiateQBlock2(r, maxSZX)
	if err != nil {
		return err
	}
	// claim holds the observation slot of a registration until it is
	// registered (loadQ2Response).
	var claim qObservationClaim
	defer b.releaseQObservationClaim(&claim)
	b.prepareQ2ObservationRequest(r, remoteAddr, num, &claim)
	// Capture all cache and recovery identity inputs before next can transfer
	// ownership of r or mutate its OSCORE context.
	request := b.cloneMessage(r)
	request.SetBody(r.Body())
	defer b.releaseUnlessHijacked(request, request.Generation())
	if negotiated {
		value, _ := EncodeQBlockOption(szx, num, more)
		request.SetOptionUint32(message.QBlock2, value)
	}
	bodyless := isQ2BodylessRequest(request)
	ctx := q2ResponseLoadContext{
		remote: remoteAddr, identity: qTransferKey(request, remoteAddr, nil, true), szx: szx, num: num, more: more,
		bodyless: bodyless, recovery: isQ2BodylessRecovery(request, more, bodyless), claim: &claim,
	}
	key, err := b.q2ResponseKey(request, ctx)
	if err != nil {
		return err
	}
	ctx.key = key
	response, single, err := b.loadQ2Response(w, request, ctx, next)
	if err != nil {
		return err
	}
	if response.Code() < codes.Created {
		return nil
	}
	size, _ := response.GetOptionUint32(message.Size2)
	count := max(int64(1), (int64(size)+szx.Size()-1)/szx.Size())
	nums, wholeBody, err := b.q2RequestedBlocks(request, szx, count)
	if err != nil || !validQ2First(nums, num) {
		b.cc.ReleaseMessage(response)
		return ErrInvalidOptionBlock2
	}
	var finish func(error)
	if request.Type() == message.NonConfirmable {
		var handled bool
		var prepareErr error
		handled, finish, prepareErr = b.prepareQ2NonSend(request, key, szx, nums, count, wholeBody)
		if handled || prepareErr != nil {
			b.cc.ReleaseMessage(response)
			return prepareErr
		}
	}
	if !wholeBody {
		response.Remove(message.Observe)
	}
	if single {
		// Only a newer representation that is sent supersedes retained ones.
		// A single-block response is never retained, so normally no transfer
		// exists under key and prepareQ2NonSend does not hold it back: it is
		// sent.
		b.supersedeQ2Responses(ctx.identity)
	}
	w.SetMessage(response)
	return b.continueQ2Response(request, key, szx, nums, count, wholeBody, finish)
}

func (b *Engine[C]) negotiateQBlock2(r *pool.Message, maxSZX SZX) (SZX, int64, bool, bool, error) {
	szx, num, more, err := b.parseQBlock2(r)
	if err != nil {
		return 0, 0, false, false, err
	}
	if szx <= maxSZX {
		return szx, num, more, false, nil
	}
	if num != 0 || optionCount(r, message.QBlock2) != 1 {
		return 0, 0, false, false, ErrQBlockTooLarge
	}
	return maxSZX, num, more, true, nil
}

// prepareQ2ObservationRequest ends the observation of r's token when r
// carries Observe. A registration (Observe 0) passes its observation slot, and
// for NUM=0 that of a terminal notification body of the token, to claim
// (takeOverQObservationSlotLocked).
func (b *Engine[C]) prepareQ2ObservationRequest(r *pool.Message, remoteAddr net.Addr, num int64, claim *qObservationClaim) {
	if !r.HasOption(message.Observe) {
		return
	}
	observe, err := r.Observe()
	if err != nil {
		return
	}
	if observe != 0 {
		b.CancelQBlockObservation(r.Token(), remoteAddr)
		return
	}
	b.q2SendMu.Lock()
	b.takeOverQObservationSlotLocked(r, remoteAddr, num == 0, claim)
	b.q2SendMu.Unlock()
}

// invalidateTerminalQ2ObservationLocked drops the terminal notification body
// of the token of the registration r and passes its observation slot to
// claim. The body is found by the token and remote alone, so a registration
// for another resource, or a Q-Block1 registration with a new Request-Tag,
// takes the slot over as well. q2SendMu must be held.
func (b *Engine[C]) invalidateTerminalQ2ObservationLocked(r *pool.Message, remoteAddr net.Addr, claim *qObservationClaim) {
	registrationKey := qObservationKey(r.Token(), remoteAddr)
	terminal, ok := b.qTerminalObservations[registrationKey]
	if !ok {
		return
	}
	delete(b.qTerminalObservations, registrationKey)
	transfer := terminal.transfer
	if b.q2Senders[terminal.key] != transfer || !transfer.heldObservationSlot {
		return
	}
	// The slot passes to claim, so retiring the transfer releases its bytes
	// but no slot, as for a transfer that shares its observation's slot.
	transfer.heldObservationSlot = false
	transfer.observationSlot = true
	b.passQObservationSlotLocked(claim)
	b.removeQ2SenderLocked(terminal.key)
}

// isQ2BodylessRecovery reports whether r, a request that isQ2BodylessRequest
// reports as bodyless, has the shape of a request for blocks of the response
// to an earlier request rather than of a new request. Such a request is never
// a new request (isQ2NewRequest): it is answered from a retained transfer,
// found by its token or its identity, and with 4.00 instead of reaching the
// handler when none is retained (loadQ2Response). Missing blocks of a
// body-method response are requested with the same method (RFC 9177 Section
// 4.4) and the client need not repeat its payload: the go-coap client repeats
// it only for FETCH, and libcoap sends such requests with a new token, no
// payload and M unset. Running the handler for such a request would process a
// request the client never sent, with an empty body, and serve its answer as
// the missing blocks.
//
// The shape alone cannot tell such a request from a new bodyless request, so
// the policy is:
//   - several Q-Block2 options, or a Size1 option announcing a request body
//     (RFC 7959 Section 4; RFC 9177 Section 4.6 sends it with Q-Block1, and
//     the go-coap client keeps it on its block requests after a Q-Block1
//     upload), are never sent by a new bodyless request: a recovery, even
//     with M set and no Request-Tag;
//   - NUM=0 with M unset asks for block 0 only. It is the shape of a request
//     for a lost block 0, and a new request asks for the entire body with M
//     set (libcoap sets M on a new request for NUM=0), so it is a recovery.
//     RFC 9177 Section 4.4 allows a new request to ask for block 0 only this
//     way; refusing such a new bodyless request when nothing is retained is a
//     deliberate interoperability restriction, not an RFC 9177 requirement,
//     chosen so that a handler that may not be idempotent never runs for a
//     request that was never sent;
//   - a single Q-Block2 option with NUM=0 and M set and no Size1 asks for the
//     entire body, which is also how a new bodyless request asks for it, so
//     it is not a recovery and, without a Request-Tag, reaches the handler. A
//     client that re-requests a lost or changed body (RFC 9177 Section 4.4)
//     this way without its payload gets the handler's answer to a bodyless
//     request: the server cannot tell, so such a client must resend its
//     payload or not re-request. The go-coap client re-requests the entire
//     body of a body-method request only when it is Non-confirmable, neither
//     observes nor is conditional, and is a bodyless PUT or iPATCH or a FETCH
//     with its payload;
//   - a request with an Observe option is never a recovery: a request for
//     missing blocks must not carry Observe (RFC 9177 Section 4.5), so such a
//     request is a registration or a deregistration of its own and reaches
//     the handler when no retained response answers it.
func isQ2BodylessRecovery(r *pool.Message, more, bodyless bool) bool {
	if !bodyless || r.HasOption(message.Observe) {
		return false
	}
	requestSize, _ := r.GetOptionUint32(message.Size1)
	return !more || optionCount(r, message.QBlock2) != 1 || requestSize != 0
}

func validQ2First(nums []int64, first int64) bool {
	return len(nums) > 0 && nums[0] == first
}

func (b *Engine[C]) parseQBlock2(r *pool.Message) (SZX, int64, bool, error) {
	if r.Code() != codes.GET && !qBodyMethod(r.Code()) {
		return 0, 0, false, errQBlockBadOption
	}
	if !b.validQ2Family(r) {
		return 0, 0, false, errQBlockBadOption
	}
	value, err := r.GetOptionUint32(message.QBlock2)
	if err != nil {
		return 0, 0, false, ErrInvalidOptionBlock2
	}
	// A reserved SZX of 7 leads to 4.00 (RFC 7959 Section 2.2), as in any
	// later option; 4.02 would tell the client that Q-Block2 is not supported
	// (RFC 9177 Section 4.1).
	szx, num, more, err := DecodeQBlockOption(value)
	if err != nil || szx > qBlockMaxSZX {
		return 0, 0, false, ErrInvalidOptionBlock2
	}
	if requestedErr := validQ2RequestedOptions(r, szx); requestedErr != nil {
		return 0, 0, false, requestedErr
	}
	if r.HasOption(message.Observe) {
		observe, observeErr := r.Observe()
		// A request for missing blocks must not carry Observe (RFC 9177
		// Section 4.5): the request is malformed, so 4.00, not 4.02.
		if observeErr != nil || observe > 1 || num != 0 || optionCount(r, message.QBlock2) != 1 {
			return 0, 0, false, ErrInvalidOptionBlock2
		}
	}
	return szx, num, more, nil
}

// validQ2Family reports whether the Q-Block2 options of r may be combined
// with its other block options. RFC 9177 does not limit how many Q-Block2
// options a request has, so their number is not checked here:
// q2RequestedBlocks answers at most MAX_PAYLOADS of them.
func (b *Engine[C]) validQ2Family(r *pool.Message) bool {
	return !r.HasOption(message.Block1) && !r.HasOption(message.Block2) && !r.HasOption(message.QBlock1)
}

// validQ2RequestedOptions checks that every Q-Block2 option of r uses szx and
// that their NUMs increase with no duplicates (RFC 9177 Section 4.4), without
// building the list of the blocks they ask for.
func validQ2RequestedOptions(r *pool.Message, szx SZX) error {
	previous := int64(-1)
	for _, option := range r.Options() {
		if option.ID != message.QBlock2 {
			continue
		}
		num, _, err := decodeQ2RequestedOption(option, szx, previous)
		if err != nil {
			return err
		}
		previous = num
	}
	return nil
}

func (b *Engine[C]) q2ResponseKey(r *pool.Message, ctx q2ResponseLoadContext) (string, error) {
	key := q2TransferKey(r, ctx.remote)
	b.q2SendMu.Lock()
	defer b.q2SendMu.Unlock()
	newRequest := isQ2NewRequest(r, ctx)
	if newRequest {
		if transfer := b.q2Senders[key]; transfer != nil &&
			transfer.hasRequestMessageID && transfer.mode == r.Type() &&
			transfer.requestMessageID == r.MessageID() {
			newRequest = false
		}
	}
	if newRequest {
		b.removeQ2SenderLocked(key)
	}
	if shouldFindQ2Response(r, ctx, newRequest, b.q2Senders[key] != nil) {
		found, err := b.findQ2ResponseLocked(ctx.identity, r.Type())
		if err != nil {
			return "", err
		}
		if found != "" {
			key = found
		}
	}
	if transfer := b.q2Senders[key]; transfer != nil && transfer.mode != r.Type() {
		return "", errQBlockBadOption
	}
	return key, nil
}

// isQ2NewRequest identifies a NUM=0 body-method request that must be answered
// by its own handler invocation rather than by a cached transfer: a request
// whose own payload may change the response, or a bodyless request for the
// entire body (RFC 9177 Section 4.4, NUM=0 with M set) that is not bound to an
// earlier body by a Request-Tag and that isQ2BodylessRecovery does not take
// for a request for blocks of an earlier response. A bodyless NUM=0 request
// without M asks only for block 0, like a request for a missing block, so it
// may still be answered from a cached transfer.
func isQ2NewRequest(r *pool.Message, ctx q2ResponseLoadContext) bool {
	if !qBodyMethod(r.Code()) || ctx.num != 0 {
		return false
	}
	if !ctx.bodyless {
		return true
	}
	return ctx.more && !ctx.recovery && !r.HasOption(message.RequestTag)
}

func shouldFindQ2Response(r *pool.Message, ctx q2ResponseLoadContext, newRequest, hasSender bool) bool {
	if hasSender || newRequest {
		return false
	}
	return ctx.num != 0 || !ctx.more || ctx.recovery || r.HasOption(message.RequestTag)
}

// findQ2ResponseLocked selects the retained transfer of identity that answers
// a request without its token. Only a transfer of the request's mode can
// answer it, so a transfer of the other mode is considered only when there is
// none of the mode, which q2ResponseKey then rejects.
func (b *Engine[C]) findQ2ResponseLocked(identity string, mode message.Type) (string, error) {
	found, err := b.findQ2ResponseMatchingLocked(identity, func(transfer *q2SendTransfer) bool {
		return transfer.mode == mode
	})
	if found != "" || err != nil {
		return found, err
	}
	return b.findQ2ResponseMatchingLocked(identity, func(*q2SendTransfer) bool { return true })
}

func (b *Engine[C]) findQ2ResponseMatchingLocked(identity string, candidate func(*q2SendTransfer) bool) (string, error) {
	found := ""
	for key, transfer := range b.q2Senders {
		if transfer.identity != identity || transfer.superseded || !transfer.expires.After(time.Now()) || !candidate(transfer) {
			continue
		}
		if found != "" {
			return "", ErrInvalidOptionBlock2
		}
		found = key
	}
	return found, nil
}

func (b *Engine[C]) removeQ2SenderLocked(key string) {
	transfer := b.q2Senders[key]
	if transfer == nil {
		return
	}
	b.cancelQ2JobLocked(key)
	delete(b.q2Senders, key)
	b.cancelQ2PendingSendsLocked(transfer)
	b.q2SendBytes -= transfer.size
	b.qReleaseResponse(transfer)
	b.cc.ReleaseMessage(transfer.message)
}

func (b *Engine[C]) loadQ2Response(w *responsewriter.ResponseWriter[C], request *pool.Message,
	ctx q2ResponseLoadContext, next func(*responsewriter.ResponseWriter[C], *pool.Message),
) (*pool.Message, bool, error) {
	response, err := b.buildQBlock2Response(request.Context(), ctx.key, request.Token(), ctx.szx, ctx.num)
	if !errors.Is(err, errQBlock2ResponseNotFound) {
		return response, false, err
	}
	if ctx.num != 0 || ctx.recovery {
		return nil, false, ErrQBlockInvalidNUM
	}
	handlerRequest := b.cloneMessage(request)
	defer b.releaseUnlessHijacked(handlerRequest, handlerRequest.Generation())
	if request.Body() != nil {
		if copyErr := copyRequestBody(request, handlerRequest); copyErr != nil {
			return nil, false, copyErr
		}
	}
	registration := b.prepareQ2HandlerObservation(handlerRequest, ctx.claim)
	next(w, handlerRequest)
	if w.Message().Code() < codes.Created {
		return w.Message(), false, nil
	}
	prepareQ2HandlerResponse(w.Message(), registration && !ctx.claim.held)
	response, single, err := b.singleQBlock2Response(request, w.Message(), ctx.szx)
	if err != nil || single {
		return response, single, err
	}
	if cacheErr := b.cacheQBlock2ResponseForRequest(request.Context(), ctx.key, ctx.identity, w.Message(),
		request.Type(), q2RequestOrigin{
			messageID: request.MessageID(), hasMessageID: true, bodyless: ctx.bodyless, claim: ctx.claim,
		}); cacheErr != nil {
		return nil, false, cacheErr
	}
	// A refused registration lost Observe (prepareQ2HandlerResponse); the
	// claimed slot of any other is held by ctx.claim or, after
	// cacheQBlock2ResponseForRequest, by the retained response.
	if registration && w.Message().HasOption(message.Observe) {
		if registerErr := b.registerQObservation(request, ctx.remote, ctx.szx, ctx.claim); registerErr != nil {
			return nil, false, registerErr
		}
	}
	response, err = b.buildQBlock2Response(request.Context(), ctx.key, request.Token(), ctx.szx, ctx.num)
	return response, false, err
}

// prepareQ2HandlerResponse prepares the handler's response to be retained.
// A registration that got no observation slot (refused) is a normal request
// whose handler got no Observe option and added no observer, so its response
// announces no observation either.
func prepareQ2HandlerResponse(response *pool.Message, refused bool) {
	if refused {
		response.Remove(message.Observe)
	}
	if response.Body() == nil {
		response.SetBody(bytes.NewReader(nil))
	}
}

// prepareQ2HandlerObservation claims the observation slot of a registration
// (Observe 0) before its handler runs, unless prepareQ2ObservationRequest
// passed it one already. When no slot is left, it removes Observe from r, the
// request the handler gets, so that the handler serves it as a normal request
// and adds no observer (RFC 7641 Section 4.1). It reports whether r was a
// registration.
func (b *Engine[C]) prepareQ2HandlerObservation(r *pool.Message, claim *qObservationClaim) bool {
	if !isQObservationRegistration(r) {
		return false
	}
	if !claim.held {
		claim.held = b.qReserveObservation()
	}
	if !claim.held {
		r.Remove(message.Observe)
	}
	return true
}

// isQ2BodylessRequest reports whether r is a body-method request without a
// payload, whose transfer identity therefore covers the whole request. An
// empty body is no payload; a body whose size cannot be determined counts as
// one.
func isQ2BodylessRequest(r *pool.Message) bool {
	if !qBodyMethod(r.Code()) {
		return false
	}
	size, err := r.BodySize()
	return err == nil && size == 0
}

// markQ2BodylessRequestLocked records whether transfer, just retained under
// key, answers a bodyless body-method request, in the
// same critical section that retains it, so that the order in which
// concurrent requests go on to send their responses cannot leave a newer
// transfer superseded by an older one.
//
// Such a transfer supersedes the transfers retained earlier for the same
// bodyless request under other tokens: they hold older representations of
// the same response, so a request for missing blocks without the token of a
// transfer (RFC 9177 Section 4.4) gets the newest one instead of failing as
// ambiguous. The newer transfer is retained and answers such a request itself
// even if its own first payload is never sent. Transfers of requests with a
// payload stay as they are, since the identity does not cover their payloads,
// and so do transfers of the other mode, since only a request of their own
// mode selects them (findQ2ResponseLocked) and the newer transfer cannot
// answer it.
//
// A notification of an observation registered by a bodyless request holds a
// newer representation of the same request, so it is marked and supersedes in
// the same way.
func (b *Engine[C]) markQ2BodylessRequestLocked(key string, transfer *q2SendTransfer, origin *q2RequestOrigin,
	generation *qObservation,
) {
	bodyless := origin != nil && origin.bodyless
	if generation != nil {
		bodyless = generation.bodylessRequest
	}
	if !bodyless {
		return
	}
	transfer.bodylessRequest = true
	for other, older := range b.q2Senders {
		if other != key && older.bodylessRequest && older.identity == transfer.identity && older.mode == transfer.mode {
			older.superseded = true
		}
	}
}

// supersedeQ2Responses keeps the retained transfers of identity from answering
// a request without their token, since a newer representation was sent. Unlike
// markQ2BodylessRequestLocked it supersedes transfers of either mode: nothing
// is retained in their place, so it does not choose among candidates but stops
// every older representation from being served without its token.
func (b *Engine[C]) supersedeQ2Responses(identity string) {
	b.q2SendMu.Lock()
	defer b.q2SendMu.Unlock()
	for _, transfer := range b.q2Senders {
		if transfer.identity == identity {
			transfer.superseded = true
		}
	}
}

// singleQBlock2Response answers a non-Observe response that fits into one
// block without retaining it. A retransmitted request runs the handler again
// unless the transport deduplicates it, as the UDP response cache does.
func (b *Engine[C]) singleQBlock2Response(request, response *pool.Message, szx SZX) (*pool.Message, bool, error) {
	size, err := response.BodySize()
	if err != nil {
		return nil, false, err
	}
	if size > szx.Size() || response.HasOption(message.Observe) {
		return nil, false, nil
	}
	single := b.cc.AcquireMessage(request.Context())
	if err := response.Clone(single); err != nil {
		b.cc.ReleaseMessage(single)
		return nil, false, err
	}
	if clonedSize, sizeErr := single.BodySize(); sizeErr != nil || clonedSize != size {
		b.cc.ReleaseMessage(single)
		return nil, false, ErrQBlockInvalidSize
	}
	if err := b.buildSingleQBlock2Response(request, single, szx, size); err != nil {
		b.cc.ReleaseMessage(single)
		return nil, false, err
	}
	return single, true, nil
}

func (b *Engine[C]) buildSingleQBlock2Response(request, response *pool.Message, szx SZX, size int64) error {
	// RFC 9177 Section 4.4: Q-Block2 payloads carry the ETag of their body,
	// even when the body fits into one block and is not retained.
	if err := ensureQ2ETag(response); err != nil {
		return err
	}
	sender, err := NewSender(response.Body(), szx, size)
	if err != nil {
		return err
	}
	payload, more, err := sender.Block(0)
	if err != nil {
		return err
	}
	option, err := EncodeQBlockOption(szx, 0, more)
	if err != nil {
		return err
	}
	response.SetToken(request.Token())
	response.SetType(request.Type())
	response.Remove(message.QBlock2)
	response.Remove(message.Size2)
	response.SetOptionUint32(message.QBlock2, option)
	response.SetOptionUint32(message.Size2, uint32(size)) // #nosec G115 -- size is at most one block.
	response.SetBody(bytes.NewReader(payload))
	return nil
}

// finishQ2Claim calls finish, the finish of a set claim, with err. A nil
// finish means that the request claimed no set.
func finishQ2Claim(finish func(error), err error) {
	if finish != nil {
		finish(err)
	}
}

// q2SetClaim is the pending claim of a whole-body NON request on the set
// from num. It lapses at until, so that a claim whose response is never
// written, or whose finish is otherwise never called, does not keep
// suppressing the set until the transfer expires.
type q2SetClaim struct {
	num   int64
	until time.Time
}

// claimQ2Set claims the set from num for a whole-body NON request until its
// first payload is written and the rest scheduled, and reports whether the
// set was already sent or claimed, so that a delayed Continue does not
// retransmit it. A Continue for NUM confirms every block before NUM (RFC
// 9177 Section 4.4), so a set at or below the progress or a pending claim is
// a delayed request. The returned finish must be called with the result: on
// success the set counts as sent; on failure only this claim is released, so
// the request stays retryable and other claims and the progress already made
// are kept. A claim whose finish is not called lapses after NonTimeout.
// Without a retained transfer there is nothing to claim, and finish is nil.
// Success means that the payloads were handed to the scheduler, not that
// they were sent: a later send error does not make the set retryable.
func (b *Engine[C]) claimQ2Set(key string, num int64) (func(error), bool) {
	b.q2SendMu.Lock()
	defer b.q2SendMu.Unlock()
	transfer := b.q2Senders[key]
	if transfer == nil {
		return nil, false
	}
	now := time.Now()
	// A delayed Continue must not retransmit a set already sent.
	// Prune lapsed claims on every request, NUM 0 included, so that claims
	// whose finish never runs do not accumulate.
	pending := maxQ2Claim(transfer.setClaims, now)
	if num != 0 && (num <= transfer.sentThrough || num <= pending) {
		return nil, true
	}
	if transfer.setClaims == nil {
		transfer.setClaims = make(map[*q2SetClaim]struct{})
	}
	claim := &q2SetClaim{num: num, until: now.Add(b.config.NonTimeout)}
	transfer.setClaims[claim] = struct{}{}
	return func(err error) {
		b.q2SendMu.Lock()
		defer b.q2SendMu.Unlock()
		delete(transfer.setClaims, claim)
		if err == nil && b.q2Senders[key] == transfer {
			transfer.sentThrough = max(transfer.sentThrough, num)
		}
	}, false
}

// maxQ2Claim removes the lapsed claims and returns the largest NUM of the
// others, or -1.
func maxQ2Claim(claims map[*q2SetClaim]struct{}, now time.Time) int64 {
	largest := int64(-1)
	for claim := range claims {
		if !claim.until.After(now) {
			delete(claims, claim)
			continue
		}
		largest = max(largest, claim.num)
	}
	return largest
}

// prepareQ2NonSend prepares the payloads of a NON request and reports
// whether it handled them. When it did not, the caller sends them and calls
// the returned finish, if not nil, with the result of scheduling them. A nil
// finish means that the request claimed no set.
func (b *Engine[C]) prepareQ2NonSend(r *pool.Message, key string, szx SZX, nums []int64, count int64, wholeBody bool) (bool, func(error), error) {
	var finish func(error)
	if wholeBody {
		var sent bool
		if finish, sent = b.claimQ2Set(key, nums[0]); sent {
			return true, nil, nil
		}
	}
	transport, ok := any(b.cc).(Transport)
	if !ok {
		err := errors.New("Q-Block burst transport is unavailable")
		finishQ2Claim(finish, err)
		return false, nil, err
	}
	b.q2SendMu.Lock()
	transfer := b.q2Senders[key]
	if transfer != nil && !wholeBody {
		deadline := time.Now().Add(transfer.delay)
		if deadline.After(transfer.recoveryUntil) {
			transfer.recoveryUntil = deadline
		}
	}
	var recoveryUntil time.Time
	if transfer != nil {
		recoveryUntil = transfer.recoveryUntil
	}
	b.q2SendMu.Unlock()
	transport.DelayQBlock("q2:"+key, recoveryUntil)
	if wholeBody && recoveryUntil.After(time.Now()) {
		err := b.scheduleQ2Set(r.Context(), &q2SetJob[C]{
			transport: transport, key: key, token: r.Token(), szx: szx, mode: r.Type(),
			nums: nums, count: count, wholeBody: true,
		}, recoveryUntil)
		finishQ2Claim(finish, err)
		return true, nil, err
	}
	return false, finish, nil
}

// continueQ2Response schedules the payloads after the first one and calls
// finish with the result, also when scheduling is deferred until the first
// payload is written. When there is nothing more to schedule, finish is
// called once the first payload is written.
func (b *Engine[C]) continueQ2Response(r *pool.Message, key string, szx SZX, nums []int64, count int64, wholeBody bool,
	finish func(error),
) error {
	if len(nums) <= 1 && (!wholeBody || nums[len(nums)-1]+1 >= count) {
		if finish != nil && !responsewriter.AfterWrite(r.Context(), func() { finish(nil) }) {
			finish(nil)
		}
		return nil
	}
	return b.scheduleQ2Continuation(r, key, szx, nums, count, wholeBody, finish)
}

func (b *Engine[C]) scheduleQ2Continuation(r *pool.Message, key string, szx SZX, nums []int64, count int64, wholeBody bool,
	finish func(error),
) error {
	transport, ok := any(b.cc).(Transport)
	if !ok {
		err := errors.New("Q-Block burst transport is unavailable")
		finishQ2Claim(finish, err)
		return err
	}
	// The first payload is piggybacked by the caller. Subsequent payloads
	// share its reliability mode and pass through the connection worker.
	token := r.Token()
	mode := r.Type()
	ctx := r.Context()
	remaining := slices.Clone(nums[1:])
	delay := time.Duration(0)
	if len(remaining) == 0 && wholeBody {
		next := nums[0] + 1
		for num := next; num <= b.config.setLast(next, count); num++ {
			remaining = append(remaining, num)
		}
	}
	if mode == message.NonConfirmable && len(remaining) > 0 && remaining[0]/b.config.MaxPayloads != nums[0]/b.config.MaxPayloads {
		delay = b.q2SetDelay(key)
	}
	job := &q2SetJob[C]{
		transport: transport, key: key, token: token, szx: szx, mode: mode, nums: remaining,
		count: count, wholeBody: wholeBody, recovery: !wholeBody,
	}
	schedule := func() error {
		err := b.scheduleQ2Set(ctx, job, time.Now().Add(delay))
		finishQ2Claim(finish, err)
		return err
	}
	if responsewriter.AfterWrite(r.Context(), func() {
		if err := schedule(); err != nil {
			b.errors(err)
		}
	}) {
		return nil
	}
	return schedule()
}

// q2RequestedBlocks returns the block numbers below count a Q-Block2 request
// asks for, in increasing order, and whether it asks for the whole body.
// Every option is validated. The NUMs of the first MaxPayloads options that
// add a block not already implied by an earlier option are included; RFC 9177
// does not limit the options of a request, but at most MAX_PAYLOADS payloads
// are sent at a time (RFC 9177 Section 7.2). Blocks beyond the body are left
// out: the body is known only once the handler has produced it, and its
// response is still sent. Only the blocks implied by an M bit, the rest of
// the MAX_PAYLOADS_SET after NUM (RFC 9177 Section 4.4), are bounded by
// q2MaxImpliedBlocks, so a request yields at most MaxPayloads+256 numbers.
// The client asks again for the blocks left out (RFC 9177 Section 7.2).
// A first option with the M bit set and NUM a multiple of MAX_PAYLOADS asks
// for the entire body, or for the rest of it from NUM on (Continue), whatever
// other options follow (RFC 9177 Section 4.4). Their NUMs are larger, so the
// blocks they ask for are part of it: they are validated but select nothing,
// and each block is sent once.
// The first requested block is always below count when this is reached: the
// handler runs only for NUM 0 and a body has at least one block, and a
// retained representation fails to build a block beyond its body earlier.
func (b *Engine[C]) q2RequestedBlocks(r *pool.Message, szx SZX, count int64) ([]int64, bool, error) {
	var selection q2Selection
	previous := int64(-1)
	wholeBody := false
	for _, option := range r.Options() {
		if option.ID != message.QBlock2 {
			continue
		}
		num, more, err := decodeQ2RequestedOption(option, szx, previous)
		if err != nil {
			return nil, false, err
		}
		first := previous < 0
		previous = num
		if wholeBody || num >= count {
			continue
		}
		if !selection.admit(num, b.config.MaxPayloads) || !more {
			continue
		}
		wholeBody = first && num%b.config.MaxPayloads == 0
		selection.nums, selection.implied = appendQ2Implied(selection.nums, b.config.setLast(num, count), selection.implied)
	}
	return selection.nums, wholeBody, nil
}

// q2Selection collects the block numbers a Q-Block2 request asks for.
type q2Selection struct {
	nums     []int64
	explicit int64 // options that added a block
	implied  int   // blocks added by M bits
}

// admit adds num unless an earlier option already implied it, and reports
// whether num is selected. An option that adds a block counts against
// maxPayloads; one whose block is already selected does not.
func (s *q2Selection) admit(num, maxPayloads int64) bool {
	if q2Covered(s.nums, num) {
		return true
	}
	if s.explicit >= maxPayloads {
		return false
	}
	s.explicit++
	s.nums = append(s.nums, num)
	return true
}

// decodeQ2RequestedOption decodes one Q-Block2 option of a request and checks
// that it uses szx and that its NUM is above previous, so the NUMs increase
// with no duplicates (RFC 9177 Section 4.4).
func decodeQ2RequestedOption(option message.Option, szx SZX, previous int64) (int64, bool, error) {
	value, _, err := message.DecodeUint32(option.Value)
	if err != nil {
		return 0, false, err
	}
	optionSZX, num, more, err := DecodeQBlockOption(value)
	if err != nil || optionSZX != szx || num <= previous {
		return 0, false, ErrInvalidOptionBlock2
	}
	return num, more, nil
}

// q2MaxImpliedBlocks bounds the blocks one request implies by M bits to a
// single maximum-sized MAX_PAYLOADS_SET. A whole-body or Continue request
// implies at most one set, so the bound applies only to recovery requests with
// several M-bit options and MaxPayloads of 17 or more.
const q2MaxImpliedBlocks = maxQBlockPayloads

// q2Covered reports whether an earlier option already implied num, so a
// block requested twice is sent once (RFC 9177 Section 4.4). Such an option
// adds no block, so it does not count against MaxPayloads. nums is strictly
// increasing and NUMs that do not increase are rejected before this
// (decodeQ2RequestedOption), so num is above every explicit NUM in nums and
// can only fall within blocks an earlier M bit implied.
func q2Covered(nums []int64, num int64) bool {
	return len(nums) > 0 && num <= nums[len(nums)-1]
}

// appendQ2Implied appends the blocks after the last number in nums up to last,
// while fewer than q2MaxImpliedBlocks were implied, and returns the new count.
// nums is not empty: the option's own NUM was selected before (admit).
// For an option covered by an earlier M bit, last is the end of the same
// MAX_PAYLOADS_SET, which that M bit already reached unless the bound stopped
// it, so nothing more is appended.
func appendQ2Implied(nums []int64, last int64, implied int) ([]int64, int) {
	for num := nums[len(nums)-1] + 1; num <= last && implied < q2MaxImpliedBlocks; num++ {
		nums = append(nums, num)
		implied++
	}
	return nums, implied
}

func (b *Engine[C]) q2SetDelay(key string) time.Duration {
	b.q2SendMu.Lock()
	defer b.q2SendMu.Unlock()
	if transfer := b.q2Senders[key]; transfer != nil {
		return transfer.delay
	}
	return b.config.NonTimeout
}

var errQBlock2ResponseNotFound = errors.New("Q-Block2 response representation not found")

func (b *Engine[C]) buildQBlock2Response(ctx context.Context, key string, token message.Token, szx SZX, num int64) (*pool.Message, error) {
	return b.buildQBlock2ResponseFrom(ctx, key, token, szx, num, nil)
}

func (b *Engine[C]) buildQBlock2ResponseFrom(ctx context.Context, key string, token message.Token, szx SZX, num int64, expected *q2SendTransfer) (*pool.Message, error) {
	b.q2SendMu.Lock()
	defer b.q2SendMu.Unlock()
	transfer := b.q2Senders[key]
	if transfer == nil || expected != nil && transfer != expected {
		return nil, errQBlock2ResponseNotFound
	}
	if !transfer.expires.After(time.Now()) {
		b.removeQ2SenderLocked(key)
		return nil, errQBlock2ResponseNotFound
	}
	// A payload of a notification carries its registration, so that a Reset
	// to it cancels that registration only, not a newer one with the same
	// token.
	response := b.cc.AcquireMessage(withQObservation(ctx, transfer.observation))
	response.SetCode(transfer.message.Code())
	response.SetToken(token)
	response.SetType(transfer.message.Type())
	response.SetMessageID(transfer.message.MessageID())
	response.ResetOptionsTo(transfer.message.Options())
	size, err := transfer.message.BodySize()
	if err != nil {
		b.cc.ReleaseMessage(response)
		return nil, err
	}
	sender, err := NewSender(transfer.message.Body(), szx, size)
	if err != nil {
		b.cc.ReleaseMessage(response)
		return nil, err
	}
	payload, more, err := sender.Block(num)
	if err != nil {
		b.cc.ReleaseMessage(response)
		return nil, err
	}
	option, err := EncodeQBlockOption(szx, num, more)
	if err != nil {
		b.cc.ReleaseMessage(response)
		return nil, err
	}
	response.SetOptionUint32(message.QBlock2, option)
	response.SetOptionUint32(message.Size2, uint32(size)) // #nosec G115 -- cached representation is bounded to 16 MiB.
	response.SetBody(bytes.NewReader(payload))
	return response, nil
}

func (b *Engine[C]) cacheQBlock2Response(ctx context.Context, key, identity string, response *pool.Message, mode message.Type) error {
	_, err := b.cacheQBlock2Notification(ctx, key, identity, response, mode, nil, nil)
	return err
}

// cacheQBlock2ResponseForRequest retains the response to the request origin.
// The response of a registration whose claim holds an observation slot takes
// that slot from the claim once it is retained (observationClaim); on failure
// the claim keeps it.
func (b *Engine[C]) cacheQBlock2ResponseForRequest(ctx context.Context, key, identity string, response *pool.Message,
	mode message.Type, origin q2RequestOrigin,
) error {
	_, err := b.cacheQBlock2Notification(ctx, key, identity, response, mode, nil, &origin)
	return err
}

func (b *Engine[C]) cacheQBlock2Notification(ctx context.Context, key, identity string, response *pool.Message,
	mode message.Type, generation *qObservation, origin *q2RequestOrigin,
) (*q2SendTransfer, error) {
	claim := origin.observationClaim(generation, response)
	reserveTransfer := generation == nil && claim == nil
	stored, size, err := b.snapshotQ2NotificationBody(ctx, response, reserveTransfer)
	if err != nil {
		if generation != nil && errors.Is(err, ErrQBlockTooLarge) {
			return b.cacheQBlock2NotificationWithExistingBody(ctx, key, identity, response, mode, generation,
				origin)
		}
		return nil, err
	}
	retained := false
	defer func() {
		if !retained {
			b.qReleaseBytes(size)
			if reserveTransfer {
				b.qReleaseTransfer()
			}
		}
	}()
	etag, _ := stored.GetOptionBytes(message.ETag)
	response.SetOptionBytes(message.ETag, etag)
	stored.SetType(mode)
	b.q2SendMu.Lock()
	if err := qClosedError(b.q2Closed); err != nil {
		b.q2SendMu.Unlock()
		b.cc.ReleaseMessage(stored)
		return nil, err
	}
	if err := b.validateQNotificationLocked(generation); err != nil {
		b.q2SendMu.Unlock()
		b.cc.ReleaseMessage(stored)
		return nil, err
	}
	if previous := b.q2Senders[key]; previous != nil {
		previous.replaced = true
		b.removeQ2SenderLocked(key)
	} else if len(b.q2Senders) >= q2MaxSenders {
		b.q2SendMu.Unlock()
		b.cc.ReleaseMessage(stored)
		return nil, ErrQBlockTooLarge
	}
	b.supersedeQ2LoanLocked(key)
	b.q2SendBytes += size
	transfer := b.newQ2SendTransfer(response, stored, size, identity, mode, generation, origin)
	b.q2Senders[key] = transfer
	b.markQ2BodylessRequestLocked(key, transfer, origin, generation)
	retained = true
	claim.passTo(transfer)
	b.finishQNotificationLocked(key, generation, transfer, response.HasOption(message.Observe))
	b.q2SendMu.Unlock()
	return transfer, nil
}

// cacheQBlock2NotificationWithExistingBody retains a notification that could
// not reserve its whole body alongside the body it replaces. It borrows the
// old body's byte quota (quotaLent) and reserves only the growth, so at most
// one such replacement per retained body copies a body at a time. The body is
// read without q2SendMu; the borrowed quota stays charged until the copy
// settles, even when the old body is retired meanwhile.
func (b *Engine[C]) cacheQBlock2NotificationWithExistingBody(ctx context.Context, key, identity string,
	response *pool.Message, mode message.Type, generation *qObservation, origin *q2RequestOrigin,
) (*q2SendTransfer, error) {
	size, err := q2NotificationBodySize(response)
	if err != nil {
		return nil, err
	}

	b.q2SendMu.Lock()
	if closedErr := qClosedError(b.q2Closed); closedErr != nil {
		b.q2SendMu.Unlock()
		return nil, closedErr
	}
	if validateErr := b.validateQNotificationLocked(generation); validateErr != nil {
		b.q2SendMu.Unlock()
		return nil, validateErr
	}
	if b.supersedeQ2LoanLocked(key) {
		// The notification being copied is older than this one; it will not
		// be retained, so the application's retry of this state is not
		// overtaken by stale state.
		b.q2SendMu.Unlock()
		return nil, ErrQBlockTooLarge
	}
	old := b.q2Senders[key]
	if old == nil {
		b.q2SendMu.Unlock()
		return nil, ErrQBlockTooLarge
	}
	growth := max(int64(0), size-old.size)
	if !b.qReserveBytes(growth) {
		b.q2SendMu.Unlock()
		return nil, ErrQBlockTooLarge
	}
	old.quotaLent = true
	if b.q2Loans == nil {
		b.q2Loans = make(map[string]*q2SendTransfer)
	}
	b.q2Loans[key] = old
	b.q2SendMu.Unlock()

	// Read the application body without holding q2SendMu. If the reader
	// panics, the loan still ends and its bytes are released.
	copied := false
	defer func() {
		if !copied {
			b.q2SendMu.Lock()
			b.abandonQ2LoanLocked(key, old, growth)
			b.q2SendMu.Unlock()
		}
	}()
	stored, err := b.snapshotQ2Body(ctx, response, size)
	copied = true
	if err == nil {
		etag, _ := stored.GetOptionBytes(message.ETag)
		response.SetOptionBytes(message.ETag, etag)
		stored.SetType(mode)
	}

	b.q2SendMu.Lock()
	defer b.q2SendMu.Unlock()
	attached := b.q2Senders[key] == old
	// charged covers the copy: the borrowed quota of old plus the growth.
	charged := old.size + growth
	if err == nil {
		err = b.validateQNotificationReplacementLocked(key, generation, old)
	}
	if err != nil {
		b.abandonQ2LoanLocked(key, old, growth)
		if stored != nil {
			b.cc.ReleaseMessage(stored)
		}
		return nil, err
	}
	if attached {
		// old's bytes now belong to the replacement; removing it releases only
		// a transfer slot of its own.
		old.replaced = true
		b.removeQ2SenderLocked(key)
	}
	b.endQ2LoanLocked(key, old)
	b.qReleaseBytes(charged - size)
	b.q2SendBytes += size
	transfer := b.newQ2SendTransfer(response, stored, size, identity, mode, generation, origin)
	b.q2Senders[key] = transfer
	b.markQ2BodylessRequestLocked(key, transfer, origin, generation)
	b.finishQNotificationLocked(key, generation, transfer, response.HasOption(message.Observe))
	return transfer, nil
}

// supersedeQ2LoanLocked keeps a replacement that is copying its body for key
// from being retained, because a newer notification arrived, and reports
// whether there was one.
func (b *Engine[C]) supersedeQ2LoanLocked(key string) bool {
	loan := b.q2Loans[key]
	if loan == nil {
		return false
	}
	loan.loanSuperseded = true
	return true
}

// endQ2LoanLocked ends the loan of old's quota once its replacement settled.
// The caller has already released or taken over the borrowed bytes.
func (b *Engine[C]) endQ2LoanLocked(key string, old *q2SendTransfer) {
	if b.q2Loans[key] == old {
		delete(b.q2Loans, key)
	}
	old.quotaLent = false
	old.loanSuperseded = false
}

// abandonQ2LoanLocked ends a loan whose replacement is not retained and
// releases the bytes charged for its copy: the growth, and the borrowed quota
// too unless old is still retained and keeps it.
func (b *Engine[C]) abandonQ2LoanLocked(key string, old *q2SendTransfer, growth int64) {
	charged := growth
	if b.q2Senders[key] != old {
		charged += old.size
	}
	b.endQ2LoanLocked(key, old)
	b.qReleaseBytes(charged)
}

// q2MaxSenders bounds the retained Q-Block2 response transfers of a connection.
const q2MaxSenders = 4096

// validateQNotificationReplacementLocked reports whether a replacement copied
// while q2SendMu was released may still be committed. old, whose quota the
// replacement borrows, may have been retired meanwhile: after it expired, the
// replacement takes its place; after a newer notification replaced it or
// tried to, the replacement is stale.
func (b *Engine[C]) validateQNotificationReplacementLocked(key string, generation *qObservation, old *q2SendTransfer) error {
	if err := qClosedError(b.q2Closed); err != nil {
		return err
	}
	if old.loanSuperseded || old.replaced {
		// A newer notification arrived meanwhile, even if its body has
		// already expired or, being terminal, ended the observation.
		return ErrQBlockNotificationSuperseded
	}
	if err := b.validateQNotificationLocked(generation); err != nil {
		return err
	}
	switch current := b.q2Senders[key]; {
	case current != nil && current != old:
		return ErrQBlockNotificationSuperseded
	case current == nil && len(b.q2Senders) >= q2MaxSenders:
		return ErrQBlockTooLarge
	}
	return nil
}

func (b *Engine[C]) newQ2SendTransfer(response, stored *pool.Message, size int64, identity string, mode message.Type,
	generation *qObservation, origin *q2RequestOrigin,
) *q2SendTransfer {
	maxAge, maxAgeErr := response.GetOptionUint32(message.MaxAge)
	if maxAgeErr != nil {
		maxAge = 60
	}
	lifetime := min(b.config.NonPartialTimeout(), max(b.config.NonReceiveTimeout, time.Duration(maxAge)*time.Second))
	hasRequestMessageID := origin != nil && origin.hasMessageID
	var requestMID int32
	if hasRequestMessageID {
		requestMID = origin.messageID
	}
	transfer := &q2SendTransfer{
		message: stored, expires: time.Now().Add(lifetime),
		size: size, identity: identity, mode: mode, hasRequestMessageID: hasRequestMessageID,
		observationSlot: generation != nil, requestMessageID: requestMID,
		sentThrough: -1, delay: b.config.nonDelay(),
		// WriteNotification sends the first CON payload of a notification
		// itself and ends this claim when it completes.
		asyncSendPending: generation != nil && mode == message.Confirmable,
	}
	observePresent := response.HasOption(message.Observe)
	if generation != nil && !observePresent {
		transfer.terminalObservationKey = generation.registrationKey
	}
	if observePresent {
		transfer.observation = generation
	}
	return transfer
}

func q2NotificationBodySize(response *pool.Message) (int64, error) {
	size, err := response.BodySize()
	if err != nil {
		return 0, err
	}
	if size < 0 {
		return 0, ErrQBlockInvalidSize
	}
	if size > q1DefaultMaxBodySize {
		return 0, ErrQBlockTooLarge
	}
	return size, nil
}

func (b *Engine[C]) snapshotQ2NotificationBody(ctx context.Context, response *pool.Message, reserveTransfer bool) (*pool.Message, int64, error) {
	size, err := q2NotificationBodySize(response)
	if err != nil {
		return nil, 0, err
	}
	if !b.qReserveBytes(size) {
		return nil, 0, ErrQBlockTooLarge
	}
	if reserveTransfer && !b.qReserveTransfer() {
		b.qReleaseBytes(size)
		return nil, 0, ErrQBlockTooLarge
	}
	copied := false
	defer func() {
		// Also release the reservation if the body reader panics.
		if !copied {
			b.qReleaseBytes(size)
			if reserveTransfer {
				b.qReleaseTransfer()
			}
		}
	}()
	stored, err := b.snapshotQ2Body(ctx, response, size)
	if err != nil {
		return nil, 0, err
	}
	copied = true
	return stored, size, nil
}

func (b *Engine[C]) snapshotQ2Body(ctx context.Context, response *pool.Message, size int64) (*pool.Message, error) {
	payload, err := copyQ2Body(response.Body(), size)
	if err != nil {
		return nil, err
	}
	stored := b.cloneMessage(response)
	stored.SetContext(ctx)
	stored.SetMessageID(response.MessageID())
	stored.SetBody(bytes.NewReader(payload))
	if err := ensureQ2ETag(stored); err != nil {
		b.cc.ReleaseMessage(stored)
		return nil, err
	}
	return stored, nil
}

func copyQ2Body(body io.ReadSeeker, size int64) ([]byte, error) {
	if body == nil && size != 0 {
		return nil, ErrQBlockInvalidSize
	}
	payload := make([]byte, int(size))
	if body == nil {
		return payload, nil
	}
	if _, err := body.Seek(0, io.SeekStart); err != nil {
		return nil, err
	}
	_, readErr := io.ReadFull(body, payload)
	var extra [1]byte
	n, extraErr := io.ReadFull(body, extra[:])
	_, seekErr := body.Seek(0, io.SeekStart)
	if readErr != nil || n != 0 || !errors.Is(extraErr, io.EOF) || seekErr != nil {
		return nil, ErrQBlockInvalidSize
	}
	return payload, nil
}

func ensureQ2ETag(response *pool.Message) error {
	if response.HasOption(message.ETag) {
		etag, err := response.GetOptionBytes(message.ETag)
		if err != nil || optionCount(response, message.ETag) != 1 || len(etag) == 0 || len(etag) > 8 {
			return ErrQBlockInvalidSize
		}
		return nil
	}
	if response.Body() == nil {
		response.SetOptionBytes(message.ETag, []byte{0})
		return nil
	}
	body := response.Body()
	if _, err := body.Seek(0, 0); err != nil {
		return err
	}
	size, err := response.BodySize()
	if err != nil {
		return err
	}
	if size > q1DefaultMaxBodySize {
		return ErrQBlockTooLarge
	}
	hash := sha256.New()
	n, readErr := io.Copy(hash, io.LimitReader(body, size+1))
	if _, err := body.Seek(0, 0); err != nil {
		return err
	}
	if readErr != nil {
		return readErr
	}
	if n != size {
		return ErrQBlockInvalidSize
	}
	response.SetOptionBytes(message.ETag, hash.Sum(nil)[:8])
	return nil
}

func (b *Engine[C]) dispatchQBlock2(
	w *responsewriter.ResponseWriter[C],
	r *pool.Message,
	maxSZX SZX,
	remoteAddr net.Addr,
	next func(w *responsewriter.ResponseWriter[C], r *pool.Message),
) {
	err := b.handleQBlock2(w, r, min(maxSZX, qBlockMaxSZX), remoteAddr, next)
	if err != nil {
		w.Message().SetBody(nil)
		code := codes.BadRequest
		switch {
		case errors.Is(err, ErrQBlockTooLarge):
			code = codes.RequestEntityTooLarge
		case errors.Is(err, errQBlockBadOption):
			code = codes.BadOption
		case errors.Is(err, ErrQBlockScheduleFull):
			code = codes.ServiceUnavailable
		}
		if setErr := w.SetResponse(code, message.TextPlain, nil); setErr != nil {
			b.errors(fmt.Errorf("cannot send Q-Block2 error response: %w", setErr))
		}
		b.errors(fmt.Errorf("handle Q-Block2 request(%v): %w", r, err))
	}
}
