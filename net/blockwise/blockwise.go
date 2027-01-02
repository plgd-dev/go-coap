package blockwise

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"runtime"
	"slices"
	"sync"
	"time"

	"github.com/dsnet/golib/memfile"
	"github.com/plgd-dev/go-coap/v3/internal/blockoptions"
	"github.com/plgd-dev/go-coap/v3/internal/connctx"
	"github.com/plgd-dev/go-coap/v3/internal/deregistration"
	"github.com/plgd-dev/go-coap/v3/internal/observationidentity"
	"github.com/plgd-dev/go-coap/v3/internal/observationinstance"
	"github.com/plgd-dev/go-coap/v3/internal/postwrite"
	"github.com/plgd-dev/go-coap/v3/internal/requestnotsent"
	"github.com/plgd-dev/go-coap/v3/internal/responseadmission"
	"github.com/plgd-dev/go-coap/v3/internal/unverifiedresponse"
	"github.com/plgd-dev/go-coap/v3/message"
	"github.com/plgd-dev/go-coap/v3/message/codes"
	"github.com/plgd-dev/go-coap/v3/message/pool"
	"github.com/plgd-dev/go-coap/v3/net/blockwise/internal/blocks"
	"github.com/plgd-dev/go-coap/v3/net/blockwise/qblock"
	"github.com/plgd-dev/go-coap/v3/net/observation"
	"github.com/plgd-dev/go-coap/v3/net/oscore"
	"github.com/plgd-dev/go-coap/v3/net/responsewriter"
	"github.com/plgd-dev/go-coap/v3/pkg/cache"
	"github.com/plgd-dev/go-coap/v3/pkg/math"
	"github.com/plgd-dev/go-coap/v3/pkg/sync/atomic"
	"golang.org/x/sync/semaphore"
)

// Block Option value is represented: https://tools.ietf.org/html/rfc7959#section-2.2
//  0
//  0 1 2 3 4 5 6 7
// +-+-+-+-+-+-+-+-+
// |  NUM  |M| SZX |
// +-+-+-+-+-+-+-+-+
//  0                   1
//  0 1 2 3 4 5 6 7 8 9 0 1 2 3 4 5
// +-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+
// |          NUM          |M| SZX |
// +-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+
//  0                   1                   2
//  0 1 2 3 4 5 6 7 8 9 0 1 2 3 4 5 6 7 8 9 0 1 2 3
// +-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+
// |                   NUM                 |M| SZX |
// +-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+-+

const (
	// max block size is 3bytes: https://tools.ietf.org/html/rfc7959#section-2.1
	maxBlockValue = 0xffffff
	// maxBlockNumber is 20bits (NUM)
	maxBlockNumber = 0xffff7
	// moreBlocksFollowingMask is represented by one bit (M)
	moreBlocksFollowingMask = 0x8
	// szxMask last 3bits represents SZX (SZX)
	szxMask                                 = 0x7
	DefaultReceivingMessagesCacheMaxEntries = 4096
	// DefaultSendingMessagesCacheMaxEntries is the default limit of outgoing
	// block-wise transfers kept per BlockWise instance.
	DefaultSendingMessagesCacheMaxEntries = 4096
	// maxFetchObservations bounds the FETCH Observe registrations remembered
	// per connection to resume their notifications.
	maxFetchObservations = 4096
	// maxPendingFetchObservations bounds the pending registrations, which
	// are counted apart from those: see sendingMatch.pendingUntil. All but
	// keptPendingFetchObservations of them are forgotten once they are older
	// than pendingFetchObservationLifetime, which is EXCHANGE_LIFETIME (RFC
	// 7252 section 4.8.2), so a few first notifications may take longer.
	maxPendingFetchObservations     = 1024
	keptPendingFetchObservations    = 32
	pendingFetchObservationLifetime = 247 * time.Second
)

// ErrSendingMessagesCacheFull reports that an outgoing block-wise transfer
// cannot be stored, as the limit of SetSendingMessagesCacheMaxEntries is
// reached.
var ErrSendingMessagesCacheFull = errors.New("sending messages cache is full")

// sendingReclaimInterval is the least time between two scans for expired
// transfers that a store into the full sending messages cache makes, so a
// peer that keeps it full does not get a scan of the whole cache per request.
// The periodic CheckExpirations reclaims them too.
const sendingReclaimInterval = 100 * time.Millisecond

// sendingReservationRetries is how many times reserveSendingTransfer tries
// again when an entry is free but racing reservations, which then backed off,
// were counted. A request that still gets none is refused with 5.03, which the
// client may repeat.
const sendingReservationRetries = 3

// SZX enum representation for the size of the block: https://tools.ietf.org/html/rfc7959#section-2.2
type SZX = blocks.SZX

const (
	// SZX16 block of size 16bytes
	SZX16 = blocks.SZX16
	// SZX32 block of size 32bytes
	SZX32 = blocks.SZX32
	// SZX64 block of size 64bytes
	SZX64 = blocks.SZX64
	// SZX128 block of size 128bytes
	SZX128 = blocks.SZX128
	// SZX256 block of size 256bytes
	SZX256 = blocks.SZX256
	// SZX512 block of size 512bytes
	SZX512 = blocks.SZX512
	// SZX1024 block of size 1024bytes
	SZX1024 = blocks.SZX1024
	// SZXBERT block of size n*1024bytes
	SZXBERT = blocks.SZXBERT
)

// EncodeBlockOption encodes block values to coap option.
func EncodeBlockOption(szx SZX, blockNumber int64, moreBlocksFollowing bool) (uint32, error) {
	if szx > SZXBERT {
		return 0, ErrInvalidSZX
	}
	if blockNumber < 0 {
		return 0, ErrBlockNumberExceedLimit
	}
	if blockNumber > maxBlockNumber {
		return 0, ErrBlockNumberExceedLimit
	}
	blockVal := math.CastTo[uint32](blockNumber << 4)
	m := uint32(0)
	if moreBlocksFollowing {
		m = 1
	}
	blockVal += m << 3
	blockVal += math.CastTo[uint32](szx)
	return blockVal, nil
}

func isUnpairedBlock2ResponseSnapshot(r receivedMessageSnapshot, err error) bool {
	return (errors.Is(err, errNoPairedRequest) || errors.Is(err, errBlock2PeerEndpointMismatch)) && r.hasBlock2 &&
		codes.IsResponseClassCode(r.code)
}

// DecodeBlockOption decodes coap block option to block values.
func DecodeBlockOption(blockVal uint32) (szx SZX, blockNumber int64, moreBlocksFollowing bool, err error) {
	if blockVal > maxBlockValue {
		err = ErrBlockInvalidSize
		return
	}

	szx = math.CastTo[SZX](blockVal & szxMask)     // masking for the SZX
	if (blockVal & moreBlocksFollowingMask) != 0 { // masking for the "M"
		moreBlocksFollowing = true
	}
	blockNumber = int64(blockVal) >> 4 // shifting out the SZX and M vals. leaving the block number behind
	if blockNumber > maxBlockNumber {
		err = ErrBlockNumberExceedLimit
	}
	return
}

type Client interface {
	// create message from pool
	AcquireMessage(ctx context.Context) *pool.Message
	// return back the message to the pool for next use
	ReleaseMessage(m *pool.Message)
}

type BlockWise[C Client] struct {
	cc                               C
	debug                            func(format string, args ...any)
	receivingMessagesCache           *cache.Cache[blockwiseKey, *messageGuard]
	receivingMessagesCacheMaxEntries *atomic.Int64
	sendingMessagesCacheMaxEntries   *atomic.Int64
	// sendingReservations counts the entries reserved for the transfers of
	// responses whose handlers run; see reserveSendingTransfer.
	sendingReservations atomic.Int64
	// sendingReclaimedAt is when a store last scanned the sending messages
	// cache for expired entries, in Unix nanoseconds.
	sendingReclaimedAt atomic.Int64
	// sendingTracked counts the stored requests that the application sent,
	// which do not count against the limit; see sendingMessage.local.
	sendingTracked       atomic.Int64
	block1Transfers      *transferIndex[block1Position, *messageGuard]
	sendingMessagesCache *cache.Cache[blockwiseKey, *sendingMessage]
	block2Transfers      *transferIndex[block2Position, *sendingMessage]
	// block2PayloadTransfers indexes the same transfers by the FETCH payload
	// they answer, for continuations that carry it.
	block2PayloadTransfers *transferIndex[block2PayloadPosition, *sendingMessage]
	// block2SelectorTransfers indexes them by the token or the Request-Tag they
	// were stored with, for continuations that select their transfer by it.
	block2SelectorTransfers *transferIndex[block2SelectorPosition, *sendingMessage]
	// block2PayloadSelectorTransfers indexes the responses to a FETCH by both,
	// for continuations that carry the payload and select by the Request-Tag.
	block2PayloadSelectorTransfers  *transferIndex[block2PayloadSelectorPosition, *sendingMessage]
	errors                          func(error)
	getSentRequestFromOutside       func(token message.Token) (*pool.Message, bool)
	expiration                      time.Duration
	rollingExpiration               bool
	maxReceiveBodySize              int64
	maxReceiveResponseBodySize      int64
	maxReassembledPayloadSize       int64
	maxReassembledPayloadSizeOSCORE bool
	qblock                          *qblock.Engine[C]
	fetchObservationsMutex          sync.Mutex
	fetchObservations               map[fetchObservation]fetchObservationEntry
	fetchObservationsClock          uint64
	// endingFetchObservations holds the registrations that a final response,
	// being written, ended; see settleEndingFetchObservation. It is guarded by
	// fetchObservationsMutex.
	endingFetchObservations map[fetchObservation]*endingFetchObservation
	// pendingFetchObservations is the number of pending registrations in
	// fetchObservations; see fetchObservationEntry.pending. It is guarded by
	// fetchObservationsMutex.
	pendingFetchObservations int
	// fetchObservationTransfers holds the keys of the stored transfers of each
	// FETCH observation, so dropping them takes no scan of the cache. It is
	// guarded by fetchObservationsMutex.
	fetchObservationTransfers map[fetchObservation]map[blockwiseKey]*cache.Element[*sendingMessage]
	// fetchNotificationsMutex makes storing a FETCH notification under one key
	// and dropping the older transfer of its observation under the other one
	// a single step for the lookup of Block2 continuations.
	fetchNotificationsMutex sync.RWMutex
	// handlerReservations holds the reservations of the requests whose
	// handlers run, by endpoint, token and identity; see
	// handlerReservations.take.
	handlerReservations handlerReservations
	// requireBlock2ETag makes every block but the last of a 2.05 response
	// carry an ETag; see SetRequireBlock2ETag.
	requireBlock2ETag bool
	// handledFirstBlocks and handledLaterBlocks hold the last ACKs that were
	// handled with a Block2 block 0 and with a later one.
	handledFirstBlocks handledACKs
	handledLaterBlocks handledACKs
}

// exchangeIdentity identifies an exchange with a peer: its endpoint, the token
// and the OSCORE identity. It is the key of a FETCH observation too.
type exchangeIdentity = fetchObservation

// handlerReservation is the reservation of a request whose handler runs.
type handlerReservation struct {
	// release releases the reservation.
	release func()
	// used reports that a separate response of the handler took it, with
	// release: the response releases it once its transfer is stored, or
	// not. It is set under handlerReservations.mutex.
	used atomic.Bool
	// written tells which response with the token of the request was written
	// last with WriteMessage; see handlerReservations.writing.
	written atomic.Int32
	// notifications is the number of notifications that were written with it,
	// without those that were not sent, and sent tells that one was sent.
	notifications atomic.Int32
	sent          atomic.Bool
	// acceptance is that of the registration of the request, which was accepted
	// for such a notification; see settleAcceptedReservation.
	acceptance atomic.Pointer[fetchObservationAcceptance]
}

// handlerReservations holds the reservations of the requests whose handlers
// run, so a separate response that a handler writes with WriteMessage, with
// the token of its request, is stored against the reservation of the request
// rather than refused because of it.
type handlerReservations struct {
	mutex sync.Mutex
	held  map[exchangeIdentity][]*handlerReservation
}

// add holds release, the reservation of the request of exchange, and returns
// it, with the function that stops holding it. That function reports whether
// a separate response took the reservation, which then releases it instead.
func (h *handlerReservations) add(exchange exchangeIdentity, release func()) (*handlerReservation, func() bool) {
	reservation := &handlerReservation{release: release}
	h.mutex.Lock()
	defer h.mutex.Unlock()
	if h.held == nil {
		h.held = make(map[exchangeIdentity][]*handlerReservation)
	}
	h.held[exchange] = append(h.held[exchange], reservation)
	return reservation, func() bool {
		h.mutex.Lock()
		defer h.mutex.Unlock()
		held := slices.DeleteFunc(h.held[exchange], func(r *handlerReservation) bool { return r == reservation })
		if len(held) == 0 {
			delete(h.held, exchange)
		} else {
			h.held[exchange] = held
		}
		return reservation.used.Load()
	}
}

// releaseEmpty drops the map when it holds nothing, as deleting its entries
// does not free it, about 1 KB. Doing so after each request would allocate the
// map again for the next one.
func (h *handlerReservations) releaseEmpty() {
	h.mutex.Lock()
	defer h.mutex.Unlock()
	if len(h.held) == 0 {
		h.held = nil
	}
}

// take takes a reservation of a request of exchange whose handler runs for a
// response the handler writes, once, and returns the function that releases
// it once the transfer of the response is stored, or not. It reports false
// when there is none, or each one was taken. The handler's own response is
// then stored within the limit, so one reservation covers one transfer, and
// it is counted until the response that took it is stored, also when the
// handler returns meanwhile.
func (h *handlerReservations) take(exchange exchangeIdentity) (func(), bool) {
	h.mutex.Lock()
	defer h.mutex.Unlock()
	for _, reservation := range h.held[exchange] {
		if reservation.used.CompareAndSwap(false, true) {
			return reservation.release, true
		}
	}
	return nil, false
}

// The responses of handlerReservation.written; 0 is none.
const (
	writtenNotification int32 = iota + 1
	writtenFinalResponse
)

// writingNotification records, on the reservations of the requests of exchange
// whose handlers run now, that a notification is written with WriteMessage,
// and returns the function to call once it was written, or not: it calls settle
// with each of them.
func (h *handlerReservations) writingNotification(exchange exchangeIdentity, settle func(*handlerReservation)) (written func(notSent bool)) {
	h.mutex.Lock()
	defer h.mutex.Unlock()
	reservations := slices.Clone(h.held[exchange])
	for _, reservation := range reservations {
		reservation.notifications.Add(1)
		reservation.written.Store(writtenNotification)
	}
	return func(notSent bool) {
		for _, reservation := range reservations {
			if notSent {
				reservation.notifications.Add(-1)
			} else {
				reservation.sent.Store(true)
			}
			settle(reservation)
		}
	}
}

// writing returns a function that records, on the reservations of the requests
// of exchange whose handlers run now, that response was written with
// WriteMessage. A FETCH Observe registration is remembered only after its
// handler returned, so a response written before that does not find it.
func (h *handlerReservations) writing(exchange exchangeIdentity) (written func(response int32)) {
	h.mutex.Lock()
	defer h.mutex.Unlock()
	reservations := slices.Clone(h.held[exchange])
	return func(response int32) {
		for _, reservation := range reservations {
			reservation.written.Store(response)
		}
	}
}

// fetchObservationEntry is the match of a FETCH Observe registration and when
// it was last used, to evict the least recently used registration.
type fetchObservationEntry struct {
	match sendingMatch
	used  uint64
	// acceptance is set while the registration is accepted only for
	// notifications that are still being written.
	acceptance *fetchObservationAcceptance
}

// pending reports whether the registration counts as a pending one: no
// notification was sent for it yet, though one may be being written.
func (e fetchObservationEntry) pending() bool {
	return !e.match.pendingUntil.IsZero() || e.acceptance != nil
}

// settle makes the registration accepted once one of the notifications that it
// was accepted for was sent, and pending again with the deadline it had once
// none was.
func (e *fetchObservationEntry) settle() {
	acceptance := e.acceptance
	if acceptance == nil || !acceptance.sent && acceptance.writing > 0 {
		return
	}
	e.acceptance = nil
	if !acceptance.sent {
		e.match.pendingUntil = acceptance.pendingUntil
	}
}

// fetchObservationAcceptance tells that notifications being written made the
// pending registration of observation an accepted one: writing is their number,
// and pendingUntil is the deadline that the registration had. It is used under
// fetchObservationsMutex.
type fetchObservationAcceptance struct {
	observation  fetchObservation
	pendingUntil time.Time
	writing      int
	// sent tells that one of them was sent, also while a final response that
	// ends the registration is being written.
	sent bool
}

// endingFetchObservation is a FETCH Observe registration that a final response
// ended. It is put back when that response is not sent, unless a request with
// the token came meanwhile (see settleEndingFetchObservation).
type endingFetchObservation struct {
	observation fetchObservation
	entry       fetchObservationEntry
}

// fetchObservation identifies a FETCH Observe registration: the endpoint, the
// token and the OSCORE identity of the observer.
type fetchObservation struct {
	endpoint string
	token    string
	identity blockProtectionIdentity
}

func newFetchObservation(endpoint string, token message.Token, identity blockProtectionIdentity) fetchObservation {
	return fetchObservation{endpoint: endpoint, token: string(token), identity: identity}
}

// fetchObservationOf returns the observation whose response sending stores.
// The fields it reads are set before sending is stored and never change.
func fetchObservationOf(sending *sendingMessage) fetchObservation {
	return fetchObservation{endpoint: sending.endpoint, token: sending.observationToken, identity: sending.identity}
}

// SetRollingExpiration resets the Block1 transfer expiration on each new block.
func (b *BlockWise[C]) SetRollingExpiration(enabled bool) {
	b.rollingExpiration = enabled
}

// SetMaxReceiveBodySize limits incoming Block1 body size. A nonpositive size
// disables the classic Block1 limit; Q-Block1 then retains its built-in default
// limit. The limit applies to Block1 requests only; SetMaxReceiveResponseBodySize
// limits Block2 responses.
func (b *BlockWise[C]) SetMaxReceiveBodySize(size int64) {
	b.maxReceiveBodySize = max(size, 0)
	b.qblock.SetMaxReceiveBodySize(size)
}

// SetMaxReceiveResponseBodySize limits the total size of a response or a
// notification received in Block2 blocks, including the reply without Block2
// that the server sends to the continuation of a notification (RFC 7959
// section 2.6), which is refused as a block is. A block whose payload, at its
// offset, or whose Size2 exceeds size is rejected before the next block is
// requested: a Do waiting for the response returns ErrRequestEntityTooLarge
// (with OSCORE Outer Block-wise, whose blocks are verified only once
// reassembled, the block is dropped and the Do waits until its context ends),
// and a notification is reported and dropped, but acknowledged, so the
// observation goes on; a Do that sent an Observe registration also returns
// ErrRequestEntityTooLarge, and so does the Observe of a connection whose
// registration is answered with a response over the limit, which then ends
// the observation at the server; a notification over the limit that comes
// while the rest of an earlier response to the registration is still fetched
// is dropped instead, and that response completes the registration, or, if
// it fails or is not completed in time, the Observe returns the refusal.
// The limit bounds each transfer, not the sum of the transfers of a
// connection, and it also applies to a single block that the application
// requests with its own Block2 option. A nonpositive size disables the limit. Q-Block2 responses
// keep their own limit.
func (b *BlockWise[C]) SetMaxReceiveResponseBodySize(size int64) {
	b.maxReceiveResponseBodySize = max(size, 0)
}

// SetRequireBlock2ETag makes a 2.05 (Content) response received in Block2
// blocks carry an ETag in every block but the last; see
// options.WithBlockwiseRequireBlock2ETag. Without it, blocks that consistently
// carry no ETag are assembled. Call it before the BlockWise is used.
func (b *BlockWise[C]) SetRequireBlock2ETag(require bool) {
	b.requireBlock2ETag = require
}

// SetMaxReassembledPayloadSize limits the payload size of any reassembled
// Block1 or Block2 message, including plaintext and OSCORE messages. A value
// of 0 means unlimited.
func (b *BlockWise[C]) SetMaxReassembledPayloadSize(size int64) {
	b.maxReassembledPayloadSize = max(size, 0)
	b.maxReassembledPayloadSizeOSCORE = false
}

// SetMaxOSCOREReassembledPayloadSize limits reassembled messages carrying the
// OSCORE option. Plaintext messages are unaffected. A value of 0 means unlimited.
func (b *BlockWise[C]) SetMaxOSCOREReassembledPayloadSize(size int64) {
	b.maxReassembledPayloadSize = max(size, 0)
	b.maxReassembledPayloadSizeOSCORE = true
}

type sendingMessage struct {
	*pool.Message
	// originalToken remains stable when a continuation changes Message's token.
	originalToken message.Token
	// payloadOptions are the options that describe the payload of the request
	// the transfer answers, see requestPayloadOptions. It does not change once
	// the transfer is stored.
	payloadOptions requestPayloadOptions
	// mutex protects Message's lifetime and the body's seek position.
	mutex sync.Mutex
	// matchingKey allows a Block2 continuation with a changed token to resume the
	// transfer of a matchable request (RFC 9175 §1.1) with the same Request-Tag
	// (RFC 9175 §3.3); the zero key disables it. It changes only under
	// mutex and is read without it by lookups, which must not wait for a body read.
	matchingKey atomicBlockwiseKey
	completed   bool
	requestCode codes.Code
	// endpoint identifies the endpoint that owns an outgoing Block2 response,
	// and is used only when invalidating observation transfers.
	endpoint string
	// trackedRequest distinguishes request entries from cached responses.
	trackedRequest bool
	// fail, set by Do before the request is stored, ends the wait of Do
	// with the error that rejected the Block2 response to the request (see
	// ResponseFailed).
	fail func(error)
	// peerEndpoint records the peer identity of a request tracked by Do: the
	// remote address, or the identity of the connection's association. A reply
	// from another peer (for example, through an asymmetric proxy) is not
	// paired by token alone.
	peerEndpoint string
	// identity is the OSCORE protection identity of the request this response
	// answers. A continuation must present the same identity to resume it.
	identity blockProtectionIdentity
	// observation is set when this transfer sends a response or notification
	// of a FETCH observation, and observationToken is then its token, which
	// may be empty (RFC 7252 section 5.3.1).
	observation      bool
	observationToken string
	// continuationOf is set when this request entry fetches the rest of a
	// notification (RFC 7959 section 2.6). Responses to it answer the
	// continuation and never start a notification; the completed
	// representation is delivered as that notification. It does not change
	// once the entry is stored.
	continuationOf *observeContinuation
	// continuationAnswered is set, under mutex, by the first reply that ends
	// the continuation and is delivered or dropped for it; a concurrent
	// reply to the same continuation is then dropped, so the notification is
	// delivered at most once.
	continuationAnswered bool
	// generation is the generation of the FETCH Observe registration whose
	// response this transfer sends. A transfer of an older registration never
	// replaces it.
	generation uint64
	// payload identifies the payload of the FETCH request this transfer
	// answers, when that request was sent in one message.
	payload fetchPayload
	// requestTag is the Request-Tag of the FETCH Observe registration whose
	// response this transfer sends, as requestTagOf returns it. It is set
	// before the transfer is stored and does not change.
	requestTag string
	// superseded is set, without taking mutex, when a newer response of its
	// FETCH observation replaces this transfer: no continuation with a changed
	// token selects it afterwards.
	superseded atomic.Bool
	// local marks a request that the application sent, with Do or
	// WriteMessage: it is stored without the limit of
	// SetSendingMessagesCacheMaxEntries and counted in sendingTracked while
	// localCounted is set, which the first of its failed store and its removal
	// from the cache clears.
	local        bool
	localCounted atomic.Bool
	// tokenless marks the response to a request without a token. Such a
	// transfer is stored under a key derived from the request itself, so
	// invalidateObservationTransfers drops it rather than only unindexing it.
	// It is set before the transfer is stored and does not change.
	tokenless bool
	// awaitingAdmission marks the transfer of a response written with
	// WriteMessage whose first block the transport has not admitted yet (see
	// responseadmission): the transport may still refuse it, e.g. as OSCORE
	// requires its protection, and then the peer must get no part of it, so
	// no continuation reads it meanwhile. It changes only under mutex.
	awaitingAdmission bool
	// requestKey is the matching key that the transfer was stored with, which
	// omits Observe; unlike matchingKey, it does not change, so a tokenless
	// transfer is matched by it also once it is no longer indexed.
	requestKey blockwiseKey
	// block1 is the progress of the upload of a request sent in Block1
	// blocks. It changes only under mutex.
	block1 block1Progress
	// answered tells which requests the later blocks of a response written with
	// WriteMessage are for. It is set before the transfer is stored.
	answered answeredRequest
	// responded is set once a final response to a request of ours arrived: its
	// upload is over, whatever becomes of the blocks not acknowledged yet (see
	// failedUploadEnder). It changes only under mutex.
	responded bool
	// failRegistration ends the wait of the Observe registration that this
	// request is the upload of, or is nil. It is set before the transfer is
	// stored.
	failRegistration func(error)
	// protectedRequest marks a request that carries the OSCORE option; see
	// continuesUpload. It is set before the transfer is stored.
	protectedRequest bool
	// lent is set while a request that replaces this response of WriteMessage
	// uses its entry; see reserveReplacedTransfer.
	lent atomic.Bool
	// stopContext unregisters the function that removes a request written
	// with WriteMessage once its context is done; see bindWrittenRequest.
	// forgetSendingMessage sets it to stopContextRemoved.
	stopContext atomic.Pointer[func() bool]
}

// fetchPayload is the digest of the payload of a FETCH request sent in one
// message. The payload selects the representation and is part of the cache
// key (RFC 8132 section 2), but a later Block2 request carries no payload
// (RFC 7959 sections 2.7 and 3.3), so it only tells apart transfers that a
// continuation with a changed token matches otherwise, and excludes those of
// another payload. The digest is SHA-256, so a client cannot make two payloads
// look the same.
type fetchPayload struct {
	digest [sha256.Size]byte
	// valid reports that the payload is known: the request is a FETCH sent in
	// one message.
	valid bool
	// empty reports a FETCH without a payload.
	empty bool
}

// fetchPayloadOf returns the digest of the payload of r when r is a FETCH
// request without Block1, keeping the body position.
func fetchPayloadOf(r *pool.Message) fetchPayload {
	if r.Code() != codes.FETCH || r.HasOption(message.Block1) {
		return fetchPayload{}
	}
	return fetchBodyPayload(r)
}

// fetchBodyPayload returns the digest of the body of r, keeping the body
// position. For a request reassembled from Block1 blocks, the body is the
// whole payload.
func fetchBodyPayload(r *pool.Message) fetchPayload {
	h := sha256.New()
	body := r.Body()
	empty := body == nil
	if body != nil {
		position, err := body.Seek(0, io.SeekCurrent)
		if err != nil {
			return fetchPayload{}
		}
		defer func() { _, _ = body.Seek(position, io.SeekStart) }()
		if _, err = body.Seek(0, io.SeekStart); err != nil {
			return fetchPayload{}
		}
		n, err := io.Copy(h, body)
		if err != nil {
			return fetchPayload{}
		}
		empty = n == 0
	}
	payload := fetchPayload{valid: true, empty: empty}
	h.Sum(payload.digest[:0])
	return payload
}

// continuationPayload returns the payload a Block2 continuation selects its
// transfer by: none when it carries no payload, as it need not.
func continuationPayload(r *pool.Message) fetchPayload {
	return continuationPayloadOf(fetchPayloadOf(r))
}

// continuationPayloadOf is continuationPayload for payload, the
// fetchPayloadOf of the continuation.
func continuationPayloadOf(payload fetchPayload) fetchPayload {
	if payload.empty {
		return fetchPayload{}
	}
	return payload
}

// answersAnotherRequest reports whether a request of method must not read s:
// s is a request this endpoint sent, or it answers a request of another
// method with the same token, e.g. a FETCH notification for a GET (RFC 8132
// section 2). method is codes.Empty for responses, which read any transfer.
// The fields it reads are set before s is stored and never change.
func (s *sendingMessage) answersAnotherRequest(method codes.Code) bool {
	if method == codes.Empty {
		return false
	}
	return s.trackedRequest || (s.requestCode != codes.Empty && s.requestCode != method)
}

// hasOtherPayload reports whether s answers a request with a payload other
// than payload. The payload of s is set before s is stored and never changes.
func (s *sendingMessage) hasOtherPayload(payload fetchPayload) bool {
	return payload.valid && s.payload.valid && s.payload != payload
}

// sendingMatch describes the request whose response is sent block-wise.
type sendingMatch struct {
	key      blockwiseKey
	code     codes.Code
	endpoint string
	identity blockProtectionIdentity
	payload  fetchPayload
	// endsObservation marks the final response of a FETCH observation.
	endsObservation bool
	// supersedesObservation marks a response written for a remembered FETCH
	// observation: storing it drops the older transfers of the observation in
	// the same step, and they are dropped also when it is not stored.
	supersedesObservation bool
	// ending is the registration that the final response of a FETCH
	// observation ended.
	ending *endingFetchObservation
	// acceptance, unless nil, tells that the notification accepted a pending
	// registration; see settleAcceptedFetchObservation.
	acceptance *fetchObservationAcceptance
	// generation identifies the registration a notification is sent for; a
	// notification is stored only while that registration is remembered.
	generation uint64
	// requestTag is the Request-Tag of a FETCH Observe registration, as
	// requestTagOf returns it.
	requestTag string
	// pendingUntil, unless it is zero, marks a FETCH Observe registration
	// that no response with Observe answered yet, so the application may hold
	// no observer for it, and tells when the registration expires.
	pendingUntil time.Time
	// payloadOptions are the options that describe the payload of the
	// request, see requestPayloadOptions.
	payloadOptions requestPayloadOptions
	// reserved marks a response for whose transfer an entry is reserved, so
	// it is stored without the limit; see reserveSendingTransfer.
	reserved bool
	// local marks a request that the application sent with WriteMessage; see
	// sendingMessage.local.
	local bool
	// tokenless marks the response to a request without a token; see
	// sendingMessage.tokenless.
	tokenless bool
	// awaitAdmission marks a response written with WriteMessage, whose
	// transfer awaits the admission of its first block; see
	// sendingMessage.awaitingAdmission.
	awaitAdmission bool
	// answered is the request that a response written with WriteMessage
	// answers, as far as it is known; see sendingMessage.answered.
	answered answeredRequest
	// bodyReused marks a response whose body the application may reuse or
	// close once its first block is written: its transfer keeps a copy.
	bodyReused bool
}

// answeredRequest describes the request that a response written with WriteMessage
// answers, when the connection tells it (see
// observationidentity.WithAnsweredRequest). The zero value describes none.
type answeredRequest struct {
	// options is nil when the request is not known.
	options  *observationidentity.RequestOptions
	code     codes.Code
	endpoint string
	// payload is that of a FETCH, or nil.
	payload *observationidentity.Payload
}

// answeredRequestOf returns the request that response, which is written to
// remoteAddr, answers.
func answeredRequestOf(response *pool.Message, remoteAddr net.Addr) answeredRequest {
	request, ok := observationidentity.AnsweredRequest(response.Context())
	if !ok || request.Options == nil || remoteAddr == nil {
		return answeredRequest{}
	}
	return answeredRequest{
		options:  request.Options,
		code:     request.Code,
		endpoint: remoteAddr.String(),
		payload:  request.Payload,
	}
}

// admits reports whether received, a request from remoteAddr, may continue the
// response to a: it names the same resource, or a is not known. A continuation
// need not carry the payload of a FETCH, but one that does names the resource
// with it, nor the options that describe the payload of another method (see
// stripsRequestPayloadOptions).
func (a answeredRequest) admits(received receivedMessageSnapshot, remoteAddr net.Addr) bool {
	if a.options == nil || remoteAddr == nil {
		return true
	}
	if payload := continuationPayloadOf(received.payload); payload.valid && a.payload.IsOther(payload.digest) {
		return false
	}
	if a.code != received.code || a.endpoint != remoteAddr.String() {
		return false
	}
	continuation := observationidentity.NewRequestOptions(received.options)
	if stripsRequestPayloadOptions(a.code) {
		return a.options.NameSameButPayload(continuation)
	}
	return a.options.NameSame(continuation)
}

// answersOther reports whether received, which selected the transfer of s, is a
// request for another resource than the one that s, a response, answers. s is
// nil when received selected none.
func (s *sendingMessage) answersOther(received receivedMessageSnapshot, remoteAddr net.Addr) bool {
	return s != nil && isRequestCode(received.code) && !s.answered.admits(received, remoteAddr)
}

func newSendingMessage(msg *pool.Message) *sendingMessage {
	return &sendingMessage{
		Message:       msg,
		originalToken: append(message.Token(nil), msg.Token()...),
	}
}

type messageGuard struct {
	received atomic.Int64
	// completed is set, under the semaphore, by the block that completes
	// the transfer and hands its message to the handler.
	completed atomic.Bool

	*pool.Message
	*semaphore.Weighted
	// matchingKey (matchable request, RFC 9175 §1.1, with the same Request-Tag,
	// §3.3) and received are read without the semaphore,
	// so a token-changed continuation never waits for another transfer.
	matchingKey blockwiseKey
	identity    blockProtectionIdentity
	sendingKey  blockwiseKey
	// refusalExtended is set once the transfer was kept longer after its last
	// block was refused; see keepRefusedTransfer.
	refusalExtended atomic.Bool
	// representationRestarts counts how often a Block2 transfer started
	// again from block 0 because its representation changed, and
	// awaitingBlock0 is set while it waits for block 0 of the new one. They
	// change only under the semaphore.
	representationRestarts int
	awaitingBlock0         bool
	// fetchEnded is set, before the transfer is stored, when its response may
	// complete the registration of an observation (see beginRegistrationFetch).
	fetchEnded func()
	// firstBlockReleased reports whether the block that started the transfer
	// answers no request in flight anymore (see answersNoRequestInFlight), or
	// is nil. Once it does, the transfer belongs to no request in flight
	// either, and a block of a later request that reuses the token does not
	// continue it (see adoptableReceivedMessageGuard). It does not change.
	firstBlockReleased func() bool
	// answersRegistration reports whether the block that started the transfer
	// answers the registration of an observation (see
	// observationinstance.AnswersRegistration). It does not change.
	answersRegistration bool
	// matchedToRegistration is pool.Message.AnswersRegistration of the block
	// that started the transfer. It does not change.
	matchedToRegistration bool
	// replaced is set once the response to the deregistration of the
	// observation took the place of the transfer (see
	// adoptableReceivedMessageGuard and ContinuationReplaced).
	replaced atomic.Bool
	// sending is the entry that the transfer belongs to, or nil (see
	// sendingOfBlock). It does not change.
	sending *cache.Element[*sendingMessage]
	// requests counts our requests for the next Block2 block.
	requests blockRequests
}

// blockRequests counts the requests that continue a transfer from the same
// offset: a repeated response of the peer makes the client send another one.
// Any of them may still get the answer that goes on with the transfer, so the
// transfer ends only when all of them failed (see EndContinuation), or one of
// them was not sent, and not for those of an offset it has left.
type blockRequests struct {
	mutex sync.Mutex
	turn  *blockTurn
	// added tells that a request was counted.
	added bool
	// ended tells that a failed request ended the transfer (see failed).
	ended bool
}

// blockTurn holds the requests that continue a transfer from offset.
type blockTurn struct {
	offset int64
	// waiting is the number of requests that neither failed nor were answered.
	waiting int
}

// blockRequest is a request that blockRequests counts.
type blockRequest struct {
	requests *blockRequests
	turn     *blockTurn
	ended    bool
}

// add counts a request that continues the transfer from offset, sent in reply
// to a response with ctx. The request that this response answers, if known (see
// WithAnsweredRequest), no longer counts: its answer did not go on with the
// transfer.
func (q *blockRequests) add(ctx context.Context, offset int64) *blockRequest {
	q.mutex.Lock()
	if q.turn == nil || q.turn.offset != offset {
		q.turn = &blockTurn{offset: offset}
	}
	q.turn.waiting++
	q.added = true
	request := &blockRequest{requests: q, turn: q.turn}
	q.mutex.Unlock()
	endAnsweredRequest(ctx)
	return request
}

// endAnsweredRequest ends the request that the response with ctx answers, if
// known (see WithAnsweredRequest), and reports whether nothing continues the
// transfer any longer.
func endAnsweredRequest(ctx context.Context) bool {
	if ctx == nil {
		return false
	}
	answered, ok := ctx.Value(answeredRequestKey{}).(*blockRequest)
	if !ok {
		return false
	}
	last, current := answered.end()
	return last && current
}

// end tells that nothing waits for the answer to the request any longer, and
// reports whether it was the last one of its turn, and whether the transfer has
// not left that turn. Both are false when the request had ended before.
func (r *blockRequest) end() (last, current bool) {
	r.requests.mutex.Lock()
	defer r.requests.mutex.Unlock()
	return r.endLocked()
}

// endLocked is end for a caller that holds the mutex of the requests.
func (r *blockRequest) endLocked() (last, current bool) {
	if r.ended {
		return false, false
	}
	r.ended = true
	r.turn.waiting--
	return r.turn.waiting == 0, r.turn == r.requests.turn
}

// failed tells that the request failed with err, and reports whether the
// transfer ends: nothing continues it any longer, or the request was not sent.
// The latter happens, for example, when too many of them are pending: with
// OSCORE, a response to one of those sent before may then not verify.
func (r *blockRequest) failed(err error) bool {
	var notSent *requestnotsent.Error
	r.requests.mutex.Lock()
	defer r.requests.mutex.Unlock()
	last, current := r.endLocked()
	if !current || !last && !errors.As(err, &notSent) {
		return false
	}
	r.requests.ended = true
	return true
}

// advance tells that the transfer goes on with a received block, so requests
// sent before no longer continue it, and reports whether it does: false if one
// of them failed and ended it before.
func (q *blockRequests) advance() bool {
	q.mutex.Lock()
	defer q.mutex.Unlock()
	if q.ended {
		return false
	}
	q.turn = nil
	return true
}

// continued reports whether any request continued the transfer.
func (q *blockRequests) continued() bool {
	q.mutex.Lock()
	defer q.mutex.Unlock()
	return q.added
}

// restart tells that the transfer starts anew: requests sent before do not
// continue it, also when it gets to their offset again.
func (q *blockRequests) restart() {
	q.mutex.Lock()
	defer q.mutex.Unlock()
	q.turn = nil
}

// endFetch tells the registration that waits for the response in mg, if any,
// that the response was delivered or will not be, see
// observeContinuation.endFetch.
func (mg *messageGuard) endFetch() {
	if mg != nil && mg.fetchEnded != nil {
		mg.fetchEnded()
	}
}

// endRemovedFetch is endFetch for a transfer that was removed from the cache,
// unless a block completed it: that block calls endFetch, once it delivered the
// response.
func (mg *messageGuard) endRemovedFetch() {
	if mg != nil && !mg.completed.Load() {
		mg.endFetch()
	}
}

// answersNoRequestInFlight reports whether the transfer of mg was started by
// a response that answers no request in flight anymore.
func (mg *messageGuard) answersNoRequestInFlight() bool {
	return mg.firstBlockReleased != nil && mg.firstBlockReleased()
}

type block1Position struct {
	matchingKey blockwiseKey
	received    int64
	identity    blockProtectionIdentity
}

type block2Position struct {
	matchingKey blockwiseKey
	identity    blockProtectionIdentity
	// observe marks stored responses of a FETCH observation, notifications
	// and the final response that ended it, the only transfers that a FETCH
	// continuation can reach through its Observe-less matching key.
	observe bool
}

// block2PayloadPosition is a block2Position with the payload of the FETCH
// request that the transfer answers, zero when it is not known.
type block2PayloadPosition struct {
	block2Position
	payload fetchPayload
}

// block2PositionOf returns the index position of sending. The caller holds
// sending.mutex or has not stored sending yet.
func block2PositionOf(sending *sendingMessage) block2Position {
	return block2Position{
		matchingKey: sending.matchingKey.Load(),
		identity:    sending.identity,
		observe:     isFetchObservationResponse(sending),
	}
}

// block2SelectorPosition is a block2Position with the value that selects one of
// the transfers there: the Request-Tag of the registration for a response of a
// FETCH observation, none for another response to a FETCH, and the token of the
// request for the other methods.
type block2SelectorPosition struct {
	block2Position
	selector string
}

func block2SelectorPositionOf(position block2Position, isFetch bool, token message.Token, requestTag string) block2SelectorPosition {
	selector := string(token)
	if isFetch {
		selector = ""
		if position.observe {
			selector = requestTag
		}
	}
	return block2SelectorPosition{block2Position: position, selector: selector}
}

// block2PayloadSelectorPosition is a block2PayloadPosition with the selector of
// block2SelectorPosition.
type block2PayloadSelectorPosition struct {
	block2PayloadPosition
	selector string
}

func block2PayloadPositionOf(position block2Position, payload fetchPayload) block2PayloadPosition {
	if !payload.valid {
		payload = fetchPayload{}
	}
	return block2PayloadPosition{block2Position: position, payload: payload}
}

var (
	errNoRemoteAddr               = errors.New("cannot get exchange key: remoteAddr is nil")
	errReceivingMessagesCacheFull = errors.New("receiving messages cache is full")
	// errReceivedBlockWaitAbandoned reports that a block stopped waiting for
	// its transfer because its own context ended; any transfer it waited for
	// is intact.
	errReceivedBlockWaitAbandoned = errors.New("block stopped waiting for its transfer")
	errNoPairedRequest            = errors.New("cannot request body without paired request")
	// errContinuationEnded reports that the continuation a block answers
	// has ended; see getCurrentSentRequest.
	errContinuationEnded = errors.New("continuation ended")
	// errReceivedTransferEnded reports that a block waited for a transfer
	// that ended in the meantime: it expired or was dropped.
	errReceivedTransferEnded = fmt.Errorf("%w: transfer ended while the block waited for it", ErrRequestEntityIncomplete)
	// errReceivedTransferCompleted is errReceivedTransferEnded for a transfer
	// that another block completed.
	errReceivedTransferCompleted  = fmt.Errorf("%w: it was completed", errReceivedTransferEnded)
	errBlock2PeerEndpointMismatch = errors.New("block2 response peer endpoint does not match request")
)

type blockProtectionIdentity struct {
	protected     bool
	identityKnown bool
	senderIDSet   bool
	recipientID   string
	idContext     string
	idContextSet  bool
	rawOption     string
	// verified is set only for an identity OSCORE has authenticated. An
	// identity taken from the raw OSCORE option is merely claimed, since any
	// sender can write that option: it groups outer blocks of ciphertext and
	// must never compare equal to a verified one, which may guard plaintext.
	verified bool
}

func newRequestGuard(request *pool.Message, matchingKey, sendingKey blockwiseKey, identity blockProtectionIdentity) *messageGuard {
	return &messageGuard{
		Message:     request,
		Weighted:    semaphore.NewWeighted(1),
		matchingKey: matchingKey,
		identity:    identity,
		sendingKey:  sendingKey,
	}
}

// New provides blockwise.
// getSentRequestFromOutside must returns a copy of request which will be released after use.
func New[C Client](
	cc C,
	expiration time.Duration,
	errors func(error),
	getSentRequestFromOutside func(token message.Token) (*pool.Message, bool),
) *BlockWise[C] {
	if getSentRequestFromOutside == nil {
		getSentRequestFromOutside = func(message.Token) (*pool.Message, bool) { return nil, false }
	}
	receivingMessagesCache := cache.NewCache[blockwiseKey, *messageGuard]()
	sendingMessagesCache := cache.NewCache[blockwiseKey, *sendingMessage]()
	return &BlockWise[C]{
		cc:                               cc,
		receivingMessagesCache:           receivingMessagesCache,
		receivingMessagesCacheMaxEntries: atomic.NewInt64(DefaultReceivingMessagesCacheMaxEntries),
		block1Transfers:                  newTransferIndex[block1Position](receivingMessagesCache),
		sendingMessagesCache:             sendingMessagesCache,
		sendingMessagesCacheMaxEntries:   atomic.NewInt64(DefaultSendingMessagesCacheMaxEntries),
		block2Transfers:                  newTransferIndex[block2Position](sendingMessagesCache),
		block2PayloadTransfers:           newTransferIndex[block2PayloadPosition](sendingMessagesCache),
		block2SelectorTransfers:          newTransferIndex[block2SelectorPosition](sendingMessagesCache),
		block2PayloadSelectorTransfers:   newTransferIndex[block2PayloadSelectorPosition](sendingMessagesCache),
		errors:                           errors,
		getSentRequestFromOutside:        getSentRequestFromOutside,
		expiration:                       expiration,
		qblock:                           qblock.New(cc, errors),
		handledFirstBlocks:               handledACKs{limit: maxHandledFirstBlocks},
		handledLaterBlocks:               handledACKs{limit: maxHandledLaterBlocks},
	}
}

// SetDebug enables protocol diagnostics for BlockWise processing.
func (b *BlockWise[C]) SetDebug(debug func(format string, args ...any)) {
	b.debug = debug
}

func (b *BlockWise[C]) debugf(format string, args ...any) {
	if b.debug != nil {
		b.debug(format, args...)
	}
}

// SetReceivingMessagesCacheMaxEntries sets max entries for in-flight incoming
// block-wise assemblies per connection, including concurrent transfers.
// Value 0 means unlimited.
func (b *BlockWise[C]) SetReceivingMessagesCacheMaxEntries(maxEntries int) {
	b.receivingMessagesCacheMaxEntries.Store(int64(max(maxEntries, 0)))
	b.qblock.SetReceivingMessagesCacheMaxEntries(maxEntries)
}

// SetSendingMessagesCacheMaxEntries sets max entries for outgoing block-wise
// transfers per connection that a peer can make this endpoint keep: responses
// whose remaining blocks the peer may still request (RFC 7959 section 2.4),
// including FETCH Observe registrations and notifications, and the requests
// that retrieve the rest of a notification sent in blocks (RFC 7959 section
// 2.6). A zero or negative value means unlimited. Requests that the
// application sends, with Do or WriteMessage, are stored, but neither limited
// nor counted: the application bounds them. Q-Block transfers have their own
// limits.
//
// A DELETE or a request with a body reserves an entry for the transfer of its
// response before its handler gets it; for a request in Block1 blocks, when
// its last block arrives. The reservation also covers one separate response
// that the handler writes with WriteMessage, with the token of the request and,
// under OSCORE, the context of the request, which carries its identity, before
// it returns; the handler's own response is then stored within the limit. A
// separate response written after the handler returned is limited like any
// other response written with WriteMessage: when the cache is full,
// WriteMessage returns ErrSendingMessagesCacheFull, and the application
// decides whether to send it again later or drop it. For a POST or a PATCH,
// which the handler applied, retry it rather than drop it. Write a separate
// response that must not be refused before the handler returns, and size the
// limit for the separate responses expected to be outstanding at once. A
// separate response that took the reservation keeps it until its transfer is
// stored, also when the handler returns meanwhile.
//
// A POST, a PATCH, a DELETE or a FETCH Observe registration is not handled
// without a reservation: it gets 5.03 Service Unavailable with Max-Age (RFC
// 7252 section 5.9.3.4). A refused last Block1 block leaves the received blocks
// in place, for the transfer timeout from the first refusal, so the client can
// repeat that block. Another request is handled anyway, as is a GET: when its
// 2.05 response cannot be stored, its block is sent without storing the
// transfer, as a continuation regenerates it (RFC 7959 section 2.4), but
// another response in more than one block gets 5.03 after the handler ran, e.g.
// after a PUT applied the change, which the client may safely repeat. An
// intermediate Block1 block, answered with 2.31 Continue, needs no entry.
// WriteMessage returns ErrSendingMessagesCacheFull, without sending anything,
// for a response in more than one block that it cannot store, including a
// notification of a FETCH observation that has no transfer to replace; the
// transfers of the observation are then kept. A final response that would end a
// FETCH observation leaves it registered.
//
// The limit bounds the number of transfers, not their size: each keeps the
// whole response, so the memory they take also grows with the size of the
// responses, and the limit alone does not bound it.
func (b *BlockWise[C]) SetSendingMessagesCacheMaxEntries(maxEntries int) {
	b.sendingMessagesCacheMaxEntries.Store(int64(max(maxEntries, 0)))
}

// reclaimExpiredSendingMessages removes the expired transfers, unless a scan
// ran less than sendingReclaimInterval ago.
func (b *BlockWise[C]) reclaimExpiredSendingMessages(now time.Time) {
	last := b.sendingReclaimedAt.Load()
	if now.UnixNano()-last < int64(sendingReclaimInterval) || !b.sendingReclaimedAt.CompareAndSwap(last, now.UnixNano()) {
		return
	}
	b.sendingMessagesCache.CheckExpirations(now)
}

// sendingStoreLimit returns the limit, on all entries, of a store that holds
// no reservation: the entries that are not reserved, plus those of local
// requests, sent with Do or WriteMessage, which are not counted. full reports
// that no entry is free.
func (b *BlockWise[C]) sendingStoreLimit() (limit int, full bool) {
	maxEntries := int(b.sendingMessagesCacheMaxEntries.Load())
	if maxEntries <= 0 {
		return 0, false
	}
	free := maxEntries - int(b.sendingReservations.Load())
	return free + int(b.sendingTracked.Load()), free <= 0
}

// sendingEntriesUsed returns the entries of the cache that count against its
// limit: all but those of local requests, sent with Do or WriteMessage.
func (b *BlockWise[C]) sendingEntriesUsed() int {
	return max(b.sendingMessagesCache.Length()-int(b.sendingTracked.Load()), 0)
}

// reserveSendingTransfer reserves an entry for the transfer of a response
// before it is stored, e.g. before the handler of the request runs, so a
// request is refused before it is applied rather than after. The transfer is
// then stored without the limit. Besides the responses to requests, a FETCH
// notification that needs a new entry (see
// reserveFetchNotificationEntryLocked) and a final response that ends a FETCH
// observation (see forgetFetchObservationOrDrop) take one.
//
// A reservation is granted only while the used and reserved entries are
// within the limit, so at most limit of them are outstanding, and stores
// without a reservation keep the used entries below the limit: the cache
// holds at most twice the limit, plus the local requests, sent with Do or
// WriteMessage, even when they race. It reports false when no entry is free;
// otherwise the caller calls release once the response is stored or sent.
func (b *BlockWise[C]) reserveSendingTransfer() (release func(), ok bool) {
	maxEntries := int(b.sendingMessagesCacheMaxEntries.Load())
	if maxEntries <= 0 {
		return func() {
			// Nothing is reserved without a limit.
		}, true
	}
	release = func() { b.sendingReservations.Add(-1) }
	reclaimed := false
	for retries := 0; ; {
		// The reservation is taken before the used entries are read: a
		// transfer is stored before its reservation is released, so the
		// entries counted here include those of every reservation taken
		// earlier, even one released meanwhile. Racing reservations never
		// both get the last entry, but they may all back off.
		reserved := b.sendingReservations.Add(1)
		used := b.sendingEntriesUsed()
		if used+int(reserved) <= maxEntries {
			return release, true
		}
		release()
		if used < maxEntries && retries < sendingReservationRetries && b.sendingReservations.Load() < reserved-1 {
			// An entry is free, and another reservation counted here backed
			// off or was released meanwhile: try again. Reservations held by
			// handlers that still run cause no retry, as it cannot succeed;
			// it may run under fetchNotificationsMutex or the lock of a
			// received transfer, so it is kept short.
			retries++
			runtime.Gosched()
			continue
		}
		if reclaimed {
			return nil, false
		}
		b.reclaimExpiredSendingMessages(time.Now())
		reclaimed = true
	}
}

// reserveReplacedTransfer is reserveSendingTransfer for a request in outer
// block-wise blocks, which the transport verifies as one of identity only after
// the reservation. With no free entry, it may use the entry of the response
// that WriteMessage stored for that identity with token: once verified, the
// request removes it before its handler runs (see RequestAccepted). Only one
// request at a time uses the entry, and one that fails the verification stores
// nothing, so the number of stored transfers keeps the limit.
func (b *BlockWise[C]) reserveReplacedTransfer(remoteAddr net.Addr, token message.Token, identity blockProtectionIdentity) (release func(), ok bool) {
	if release, ok = b.reserveSendingTransfer(); ok {
		return release, true
	}
	key, element, ok := b.findWriteMessageTransfer(token, remoteAddr, blockwiseKey{}, identity)
	if !ok {
		return nil, false
	}
	return b.lendSendingEntry(key, element)
}

// lendSendingEntry reserves the entry element, found with key, for a request
// that replaces it, unless another request has it or already replaced it.
func (b *BlockWise[C]) lendSendingEntry(key blockwiseKey, element *cache.Element[*sendingMessage]) (release func(), ok bool) {
	replaced := element.Data()
	if !replaced.lent.CompareAndSwap(false, true) {
		return nil, false
	}
	b.sendingReservations.Add(1)
	release = func() {
		b.sendingReservations.Add(-1)
		replaced.lent.Store(false)
	}
	// The request that had the entry before may have removed it since it was
	// found. This is checked once the reservation is counted: from then on no
	// other request gets the place of element when it is removed.
	if b.sendingMessagesCache.Load(key) != element {
		release()
		return nil, false
	}
	return release, true
}

// sendingReservation is the entry reserved for the transfer of the response
// to a request; see reserveSendingTransfer.
type sendingReservation struct {
	reserve func() (func(), bool)
	release func()
	// track, if set, makes the reservation, released by its argument, cover
	// a response the handler writes with WriteMessage until done; it returns
	// the reservation it holds and the function that ends that, which
	// reports whether such a response took the reservation.
	track     func(release func()) (*handlerReservation, func() bool)
	held      *handlerReservation
	untrack   func() bool
	attempted bool
	// refused reports that no entry was free for a request that
	// requiresSendingReservation, so the handler does not get it.
	refused bool
}

// acquire reserves an entry, once, for the transfer of the response to r: the
// request that the handler gets, or the last Block1 block that completes it,
// which carries its code and options. It reports whether r may be handled.
func (reservation *sendingReservation) acquire(r *pool.Message) bool {
	if !reservation.attempted {
		reservation.attempted = true
		if release, ok := reservation.reserve(); ok {
			reservation.release = release
			if reservation.track != nil {
				reservation.held, reservation.untrack = reservation.track(release)
			}
		} else {
			reservation.refused = requiresSendingReservation(r)
		}
	}
	return !reservation.refused
}

// newSendingReservation returns the reservation for the transfer of the
// response to a request from remoteAddr with token, which covers a separate
// response its handler writes with that token; see handlerReservations.
func (b *BlockWise[C]) newSendingReservation(remoteAddr net.Addr, token message.Token, identity blockProtectionIdentity) sendingReservation {
	reservation := sendingReservation{reserve: b.reserveSendingTransfer}
	if remoteAddr != nil {
		// The identity of an outer block-wise request is taken before the
		// transport verifies it, and its handler runs only once it did, so the
		// separate response of the handler is written for the verified one.
		if identity.protected && !identity.verified {
			identity.verified = true
			reservation.reserve = func() (func(), bool) {
				return b.reserveReplacedTransfer(remoteAddr, token, identity)
			}
		}
		exchange := newFetchObservation(remoteAddr.String(), token, identity)
		reservation.track = func(release func()) (*handlerReservation, func() bool) {
			return b.handlerReservations.add(exchange, release)
		}
	}
	return reservation
}

// reservedHandler returns next, which gets the request only once
// reservation.acquire allows it.
func reservedHandler[C Client](reservation *sendingReservation, next func(*responsewriter.ResponseWriter[C], *pool.Message)) func(*responsewriter.ResponseWriter[C], *pool.Message) {
	return func(w *responsewriter.ResponseWriter[C], r *pool.Message) {
		if reservation.acquire(r) {
			next(w, r)
		}
	}
}

// requiresSendingReservation reports whether r must not be handled without an
// entry reserved for the transfer of its response, as a 5.03 sent once its
// handler applied it would do harm. A POST or PATCH is not idempotent (RFC
// 7252 section 5.8.2, RFC 8132 section 3), so a client that retries it would
// repeat the change. A DELETE is idempotent, but a retry after the deletion
// would not get the response that reports it. A FETCH Observe registration
// adds an observer whose notifications in blocks could not be retrieved (RFC
// 7959 section 2.6). Another request, safe or idempotent, is handled anyway: a
// 5.03 sent instead of its response tells the client to retry it, which
// repeats nothing.
func requiresSendingReservation(r *pool.Message) bool {
	switch r.Code() {
	case codes.POST, codes.PATCH, codes.DELETE:
		return true
	case codes.FETCH:
		observe, err := r.Observe()
		return err == nil && observe == 0
	default:
		return false
	}
}

// coversOwnResponse reports whether the reservation covers the transfer of the
// handler's own response: it holds an entry that no separate response of the
// handler took. It is called once the handler returned, and stops covering
// separate responses first, so none takes the entry afterwards: one written
// later is limited, and the entry covers one transfer.
func (reservation *sendingReservation) coversOwnResponse() bool {
	reservation.stopCovering()
	return reservation.release != nil
}

// stopCovering stops the reservation from covering the separate responses of
// the handler. When one took it, that response releases it.
func (reservation *sendingReservation) stopCovering() {
	if reservation.untrack == nil {
		return
	}
	if reservation.untrack() {
		reservation.release = nil
	}
	reservation.untrack = nil
}

// done releases the reserved entry, if any.
func (reservation *sendingReservation) done() {
	reservation.stopCovering()
	if reservation.release != nil {
		reservation.release()
		reservation.release = nil
	}
}

// sendingRetryAfter is the Max-Age, in seconds, of the 5.03 response to a
// request refused as the sending messages cache is full (RFC 7252 section
// 5.9.3.4). It is the shortest one, for every refusal, rather than the
// transfer timeout: an entry is freed whenever a transfer completes, not only
// when one expires, and the received blocks of a refused last Block1 block are
// kept only for the transfer timeout (see keepRefusedTransfer), which a retry
// after a Max-Age as long would miss.
const sendingRetryAfter = 1

func bufferSize(szx SZX, maxMessageSize uint32) int64 {
	if szx < SZXBERT {
		return szx.Size()
	}
	return (int64(maxMessageSize) / szx.Size()) * szx.Size()
}

const (
	// messageHeaderOverhead is the most that the header of a message over a
	// reliable transport takes without the token, with an extended length (RFC
	// 8323 section 3.2), and the payload marker.
	messageHeaderOverhead = 6 + 1
	// addedBlockOverhead is the most that sending a message in blocks over a
	// reliable transport adds to its token and options: the header, the payload
	// marker, and a Block and a Size option.
	addedBlockOverhead = messageHeaderOverhead + 6 + 7
	// addedProtectionOverhead is left for OSCORE, which protects a block only
	// after it was made: the OSCORE option, with an ID Context of up to 28
	// bytes, the inner code and payload marker, and the tag.
	addedProtectionOverhead = 64
)

// blockBufferSize returns how many of the remaining bytes of the body of msg
// a block of the size szx takes at most. A BERT block takes as many units of
// 1024 bytes as fit in maxMessageSize, less the ones that would leave no room
// for the header, the token, the options and the protection of msg; it takes at
// least one.
func blockBufferSize(msg *pool.Message, szx SZX, maxMessageSize uint32, remaining int64) (int64, error) {
	size := bufferSize(szx, maxMessageSize)
	if szx < SZXBERT {
		return size, nil
	}
	optionsSize, err := msg.Options().Marshal(nil)
	if err != nil && !errors.Is(err, message.ErrTooSmall) {
		return 0, fmt.Errorf("cannot get size of options: %w", err)
	}
	room := int64(maxMessageSize) - addedBlockOverhead - addedProtectionOverhead - int64(len(msg.Token())) - int64(optionsSize)
	if min(size, remaining) <= room {
		return size, nil
	}
	return max(room/szx.Size(), 1) * szx.Size(), nil
}

// fitsInOneBlock reports whether the whole body of msg, of payloadSize bytes,
// is sent in one block of the size szx.
func fitsInOneBlock(msg *pool.Message, payloadSize int64, szx SZX, maxMessageSize uint32) (bool, error) {
	if payloadSize <= szx.Size() {
		return true, nil
	}
	size, err := blockBufferSize(msg, szx, maxMessageSize, payloadSize)
	return payloadSize <= size, err
}

// CheckExpirations iterates over caches and remove expired items.
func (b *BlockWise[C]) CheckExpirations(now time.Time) {
	b.receivingMessagesCache.CheckExpirations(now)
	b.sendingMessagesCache.CheckExpirations(now)
	b.expirePendingFetchObservations(now)
	b.qblock.CheckExpirations(now)
	b.handlerReservations.releaseEmpty()
}

// storeSendingMessage stores a transfer that onExpire unindexes, within the
// limit of SetSendingMessagesCacheMaxEntries; see storeSendingMessageLimited.
func (b *BlockWise[C]) storeSendingMessage(exchangeKey blockwiseKey, sending *sendingMessage, expire time.Time) (*cache.Element[*sendingMessage], bool, error) {
	return b.storeSendingMessageLimited(exchangeKey, sending, expire, true)
}

// storeSendingMessageLimited stores a transfer that onExpire unindexes. A
// limited store keeps within the limit of SetSendingMessagesCacheMaxEntries
// and the entries reserved; it returns ErrSendingMessagesCacheFull when the
// cache is full, but loads an existing entry under exchangeKey, or replaces an
// expired one, even then.
func (b *BlockWise[C]) storeSendingMessageLimited(exchangeKey blockwiseKey, sending *sendingMessage, expire time.Time, limited bool) (*cache.Element[*sendingMessage], bool, error) {
	if sending.local {
		// It is counted before it is stored, so it never counts against the
		// limit, and uncounted unless it is stored.
		b.countLocalSendingMessage(sending)
	}
	el, loaded, err := b.storeSendingMessageWithLimit(exchangeKey, sending, expire, limited)
	if err != nil || loaded {
		// Do uncounts its request again when it returns, which the CAS in
		// uncountLocalSendingMessage makes a no-op; a WriteMessage request
		// has no such step.
		b.uncountLocalSendingMessage(sending)
	}
	return el, loaded, err
}

// countLocalSendingMessage counts sending, a local request, in
// sendingTracked.
func (b *BlockWise[C]) countLocalSendingMessage(sending *sendingMessage) {
	if sending.localCounted.CompareAndSwap(false, true) {
		b.sendingTracked.Add(1)
	}
}

// uncountLocalSendingMessage stops counting sending in sendingTracked, once.
func (b *BlockWise[C]) uncountLocalSendingMessage(sending *sendingMessage) {
	if sending.local && sending.localCounted.CompareAndSwap(true, false) {
		b.sendingTracked.Add(-1)
	}
}

// storeSendingMessageWithLimit is storeSendingMessageLimited without the
// accounting of local requests.
func (b *BlockWise[C]) storeSendingMessageWithLimit(exchangeKey blockwiseKey, sending *sendingMessage, expire time.Time, limited bool) (*cache.Element[*sendingMessage], bool, error) {
	limit, full := 0, false
	if limited {
		limit, full = b.sendingStoreLimit()
		if full || (limit > 0 && b.sendingMessagesCache.Length() >= limit) {
			b.reclaimExpiredSendingMessages(time.Now())
			// The scan may have removed local requests, which the limit
			// excludes.
			limit, full = b.sendingStoreLimit()
		}
	}
	element := cache.NewElement(sending, expire, func(d *sendingMessage) {
		b.forgetSendingMessage(exchangeKey, d)
	})
	if full {
		actual, loaded, stored := b.sendingMessagesCache.LoadOrReplaceExpired(exchangeKey, element)
		if !loaded && !stored {
			return nil, false, ErrSendingMessagesCacheFull
		}
		return actual, loaded, nil
	}
	// LoadOrStoreWithLimitNoReclaim calls onExpire for an expired entry that
	// it replaces, unlike LoadOrStore.
	el, loaded, err := b.sendingMessagesCache.LoadOrStoreWithLimitNoReclaim(exchangeKey, element, limit)
	if errors.Is(err, cache.ErrCacheFull) {
		return nil, false, ErrSendingMessagesCacheFull
	}
	return el, loaded, err
}

// indexBlock2Transfer indexes sending, stored under exchangeKey, at position.
// A transfer that is no longer stored is not indexed.
//
// The response to a GET replaces the older ones at position: an endpoint cannot
// run several transfers of one request (RFC 7959 section 2.4). If they stayed, a
// continuation with another token could not select the newest one. It would
// generate the representation again, with another ETag when it changed, and the
// client would start again without end. A continuation with the token of an older
// one still reads it from the cache.
func (b *BlockWise[C]) indexBlock2Transfer(exchangeKey blockwiseKey, sending *sendingMessage, position block2Position) {
	payloadPosition := block2PayloadPositionOf(position, sending.payload)
	if sending.requestCode == codes.GET {
		b.block2Transfers.replace(exchangeKey, sending, position)
		b.block2PayloadTransfers.replace(exchangeKey, sending, payloadPosition)
	} else {
		b.block2Transfers.insert(exchangeKey, sending, position)
		b.block2PayloadTransfers.insert(exchangeKey, sending, payloadPosition)
	}
	isFetch := sending.requestCode == codes.FETCH
	selectorPosition := block2SelectorPositionOf(position, isFetch, sending.originalToken, sending.requestTag)
	b.block2SelectorTransfers.insert(exchangeKey, sending, selectorPosition)
	if isFetch {
		b.block2PayloadSelectorTransfers.insert(exchangeKey, sending,
			block2PayloadSelectorPosition{block2PayloadPosition: payloadPosition, selector: selectorPosition.selector})
	}
}

// unindexBlock2Transfer removes sending, indexed under exchangeKey, from the
// Block2 indexes. An entry of another transfer under exchangeKey is kept.
func (b *BlockWise[C]) unindexBlock2Transfer(exchangeKey blockwiseKey, sending *sendingMessage) {
	b.block2Transfers.remove(exchangeKey, sending)
	b.block2PayloadTransfers.remove(exchangeKey, sending)
	b.block2SelectorTransfers.remove(exchangeKey, sending)
	b.block2PayloadSelectorTransfers.remove(exchangeKey, sending)
}

// forgetSendingMessage drops the state kept about sending, which was removed
// from the cache under exchangeKey.
func (b *BlockWise[C]) forgetSendingMessage(exchangeKey blockwiseKey, sending *sendingMessage) {
	if stop := sending.stopContext.Swap(stopContextRemoved); stop != nil && stop != stopContextRemoved {
		(*stop)()
	}
	b.uncountLocalSendingMessage(sending)
	b.unindexBlock2Transfer(exchangeKey, sending)
	b.untrackFetchObservationTransfer(exchangeKey, sending)
	sending.endUnclaimedContinuation()
}

// deleteSendingMessageIfCurrent removes the transfer stored under exchangeKey
// only while it is still expected, so a newer transfer stored at the same key
// after expected expired is preserved.
func (b *BlockWise[C]) deleteSendingMessageIfCurrent(exchangeKey blockwiseKey, expected *cache.Element[*sendingMessage]) {
	removed := false
	b.sendingMessagesCache.ReplaceWithFunc(exchangeKey, func(current *cache.Element[*sendingMessage], loaded bool) (*cache.Element[*sendingMessage], bool) {
		removed = loaded && current == expected
		return current, !loaded || removed
	})
	if removed {
		b.forgetSendingMessage(exchangeKey, expected.Data())
	}
}

// setReceived publishes the received offset of a transfer and moves its index
// entries to it. Change the offset only here: a lookup for the new offset does
// not find an entry still indexed under the old one.
func (b *BlockWise[C]) setReceived(exchangeKey blockwiseKey, mg *messageGuard, received int64) {
	mg.received.Store(received)
	if mg.matchingKey.isZero() {
		return
	}
	b.block1Transfers.move(exchangeKey, mg, block1Position{
		matchingKey: mg.matchingKey,
		received:    received,
		identity:    mg.identity,
	})
}

func (b *BlockWise[C]) deleteReceivedMessage(exchangeKey blockwiseKey) {
	if element, loaded := b.receivingMessagesCache.LoadAndDelete(exchangeKey); loaded {
		b.block1Transfers.remove(exchangeKey, element.Data())
		element.Data().endRemovedFetch()
	}
}

// deleteReceivedMessageIfCurrent deletes the transfer of mg, but not a newer
// transfer that replaced it under the same key after it expired.
func (b *BlockWise[C]) deleteReceivedMessageIfCurrent(exchangeKey blockwiseKey, mg *messageGuard) {
	b.deleteReceivedMessageIf(exchangeKey, func(current *messageGuard) bool { return current == mg })
}

// deleteReceivedMessageOfRequest deletes the transfer under exchangeKey once
// the request of element has ended, but not that of the response to a later
// request, which can reuse the token as soon as element has expired.
func (b *BlockWise[C]) deleteReceivedMessageOfRequest(exchangeKey blockwiseKey, element *cache.Element[*sendingMessage]) {
	b.deleteReceivedMessageIf(exchangeKey, func(current *messageGuard) bool {
		return current.sending == nil || current.sending == element || !current.sending.Data().trackedRequest
	})
}

// deleteReceivedMessageIf deletes the transfer under exchangeKey if remove
// returns true for it.
func (b *BlockWise[C]) deleteReceivedMessageIf(exchangeKey blockwiseKey, remove func(*messageGuard) bool) {
	var removed *messageGuard
	b.receivingMessagesCache.ReplaceWithFunc(exchangeKey, func(current *cache.Element[*messageGuard], loaded bool) (*cache.Element[*messageGuard], bool) {
		if loaded && remove(current.Data()) {
			removed = current.Data()
		}
		return current, !loaded || removed != nil
	})
	if removed != nil {
		b.block1Transfers.remove(exchangeKey, removed)
		removed.endRemovedFetch()
	}
}

func (b *BlockWise[C]) cloneMessage(r *pool.Message) *pool.Message {
	return blocks.CloneMessage(b.cc, r)
}

func payloadSizeError(err error) error {
	return fmt.Errorf("cannot get size of payload: %w", err)
}

func isBodyMethod(code codes.Code) bool {
	switch code {
	case codes.POST, codes.PUT, codes.FETCH, codes.PATCH, codes.IPATCH:
		return true
	default:
		return false
	}
}

// addBlock1RequestTagIfRequired gives client-created multi-block uploads a stable
// identity for continuations that use different CoAP tokens.
func addBlock1RequestTagIfRequired(r *pool.Message, maxSZX SZX, maxMessageSize uint32) (func(), error) {
	if r.HasOption(message.RequestTag) || !isRequestCode(r.Code()) || !isBodyMethod(r.Code()) {
		return func() {
			// Nothing to clean up: no Request-Tag was added by this function.
		}, nil
	}
	payloadSize, err := r.BodySize()
	if err != nil {
		return nil, payloadSizeError(err)
	}
	fits, err := fitsInOneBlock(r, payloadSize, maxSZX, maxMessageSize)
	if err != nil {
		return nil, err
	}
	if fits {
		return func() {
			// Nothing to clean up: single-block requests, also those in one
			// BERT block, do not get a Request-Tag.
		}, nil
	}
	return addRequestTag(r)
}

// AddBlock2RequestTagIfRequired sets a unique Request-Tag in r when r is a
// request of a method with a body that has none yet, and returns the function
// that removes the tag again. The Block2 response to such a request is
// continued with the options of r and without its payload (RFC 7959 section
// 3.3). Without the tag, a continuation also matches the response to another
// request that differs only in its payload, and the server serves that one
// once the response of r itself is gone (RFC 7959 section 2.4, RFC 9175
// section 3.5.2). A continuation that the application sends itself is left
// alone, as it has to repeat the options of the request it continues. A
// request with the OSCORE option is left alone as well: the server discards
// its outer options when it removes the protection, and OSCORE verifies the
// reassembled response.
func AddBlock2RequestTagIfRequired(r *pool.Message) (func(), error) {
	if r.HasOption(message.RequestTag) || !isBodyMethod(r.Code()) || isBlock2Continuation(r) || r.HasOption(message.OSCORE) {
		return func() {
			// Nothing to clean up: no Request-Tag was added by this function.
		}, nil
	}
	return addRequestTag(r)
}

// addBlock2RequestTagWithin is AddBlock2RequestTagIfRequired, but leaves the
// Request-Tag out of a request in one block that is larger than maxMessageSize
// with it and with the protection that OSCORE may add: a peer with that limit
// would refuse the request.
func addBlock2RequestTagWithin(r *pool.Message, maxSZX SZX, maxMessageSize uint32) (func(), error) {
	cleanup, err := AddBlock2RequestTagIfRequired(r)
	if err != nil {
		return nil, err
	}
	payloadSize, err := r.BodySize()
	if err != nil {
		cleanup()
		return nil, payloadSizeError(err)
	}
	optionsSize, err := r.Options().Marshal(nil)
	if err != nil && !errors.Is(err, message.ErrTooSmall) {
		cleanup()
		return nil, fmt.Errorf("cannot get size of options: %w", err)
	}
	size := messageHeaderOverhead + addedProtectionOverhead + int64(len(r.Token())) + int64(optionsSize) + payloadSize
	if payloadSize <= maxSZX.Size() && size > int64(maxMessageSize) {
		cleanup()
	}
	return cleanup, nil
}

// addRequestTag sets a random Request-Tag in r and returns the function that
// removes it from r.
func addRequestTag(r *pool.Message) (func(), error) {
	tag, err := message.GetToken()
	if err != nil {
		return nil, fmt.Errorf("cannot generate Request-Tag: %w", err)
	}
	if err := r.SetRequestTag(tag); err != nil {
		return nil, fmt.Errorf("cannot set Request-Tag: %w", err)
	}
	return func() { r.Remove(message.RequestTag) }, nil
}

// Do sends an coap message and returns an coap response via blockwise transfer.
func (b *BlockWise[C]) Do(r *pool.Message, maxSzx SZX, maxMessageSize uint32, remoteAddr net.Addr, do func(req *pool.Message) (*pool.Message, error)) (*pool.Message, error) {
	if maxSzx > SZXBERT {
		return nil, errors.New("invalid szx")
	}
	cleanupBlock2RequestTag, err := addBlock2RequestTagWithin(r, maxSzx, maxMessageSize)
	if err != nil {
		return nil, err
	}
	defer cleanupBlock2RequestTag()
	cleanupRequestTag, err := addBlock1RequestTagIfRequired(r, maxSzx, maxMessageSize)
	if err != nil {
		return nil, err
	}
	defer cleanupRequestTag()
	return b.doPrepared(r, remoteAddr, func() (*pool.Message, error) {
		return b.prepareSendingRequest(r, maxSzx, maxMessageSize)
	}, do)
}

// DoUnsplit is Do for a peer that is not known to take a request in blocks: r
// is sent in one message, whatever its size. Its response may come in blocks.
func (b *BlockWise[C]) DoUnsplit(r *pool.Message, remoteAddr net.Addr, do func(req *pool.Message) (*pool.Message, error)) (*pool.Message, error) {
	return b.doPrepared(r, remoteAddr, func() (*pool.Message, error) { return r, nil }, do)
}

// doPrepared tracks r while do sends the message that prepare makes of it,
// and waits for the response.
func (b *BlockWise[C]) doPrepared(r *pool.Message, remoteAddr net.Addr, prepare func() (*pool.Message, error), do func(req *pool.Message) (*pool.Message, error)) (*pool.Message, error) {
	exchangeKey, err := getExchangeKey(r.Token(), remoteAddr)
	if err != nil {
		return nil, err
	}

	// A rejected Block2 response ends the wait for the response at once, by
	// the channel ResponseFailed finds in the context of the request. The
	// context is only given a value, not a cancellation, so nothing that
	// keeps a copy of the request after Do returns is ended by it.
	failure := newResponseFailure()
	defer r.SetContext(r.Context())
	r.SetContext(withResponseFailure(r.Context(), failure))
	defer failure.finish()
	expire, _ := r.Context().Deadline()
	// A request that fits in one message is given to do itself, which reads and
	// changes it without the mutex of the transfer. So the transfer keeps a copy,
	// released once the cleanup below has taken it from the transfer.
	stored := b.cloneMessage(r)
	defer b.cc.ReleaseMessage(stored)
	sending := newSendingMessage(stored)
	sending.trackedRequest = true
	sending.fail = failure.fail
	sending.local = true
	sending.protectedRequest = r.HasOption(message.OSCORE)
	if remoteAddr != nil {
		sending.peerEndpoint = remoteAddr.String()
	}
	sending.mutex.Lock()
	// The application bounds its own requests, so they are not limited.
	element, loaded, err := b.storeSendingTransfer(exchangeKey, sending, expire, sendingMatch{local: true})
	if err != nil {
		sending.mutex.Unlock()
		return nil, fmt.Errorf("cannot store sending request: %w", err)
	}
	if loaded {
		sending.mutex.Unlock()
		if len(r.Token()) == 0 {
			return nil, errors.New("tokenless request already in progress")
		}
		return nil, errors.New("invalid token")
	}
	defer func() {
		// The wait is done before the token is free for another Do: the rest
		// of the response that a continuation fetches is bound to it, and is
		// not delivered to a Do that reuses the token (see
		// observationinstance.ReturnedDo). A do function that registers a
		// response handler for the token ends the wait already before it
		// removes that handler (see EndResponseWait): the entry that reserves
		// the token expires with the context of the request, so it does not
		// keep a later Do from registering a handler for the token before
		// this one returns.
		failure.finish()
		sending.mutex.Lock()
		defer sending.mutex.Unlock()
		// Not one that replaced it once it expired with the context of r.
		b.deleteSendingMessageIfCurrent(exchangeKey, element)
		// A partial response is no longer useful after the request returns.
		b.deleteReceivedMessageOfRequest(exchangeKey, element)
		// A continuation may have loaded this entry before it was removed.
		sending.Message = nil
		// It is no longer counted, also when another entry replaced it.
		b.uncountLocalSendingMessage(sending)
	}()
	req, err := prepare()
	if err == nil && req != r {
		// Only a body sent in more than one block is uploaded in blocks. req
		// has its own copy of the first one, so only the transfer reads the body.
		stored.SetBody(r.Body())
		sending.block1.recordFirst(req)
	}
	sending.mutex.Unlock()
	if err != nil {
		return nil, err
	}
	if req != r {
		defer b.cc.ReleaseMessage(req)
	}
	return do(req)
}

// responseFailure is the value of responseFailureKey in the context Do gives
// its request while it waits for the response. It takes the first error that
// rejects the response and closes failed, so every receiver sees it, such as
// the wait for the response and the wait for the ACK of the request. Copies
// of the request made during Do keep it, so once Do returns it is done: it
// takes no more errors, and ResponseFailed returns its channel only if it took
// one before.
type responseFailure struct {
	once   sync.Once
	failed chan struct{}
	err    error
	done   atomic.Bool
	// restarts counts the requests for the first block sent while no transfer
	// is stored, see continuingRequests.
	restarts blockRequests
}

func newResponseFailure() *responseFailure {
	return &responseFailure{failed: make(chan struct{})}
}

type responseFailureKey struct{ connctx.MessageKey }

// withResponseFailure returns ctx, or the background context when it is nil,
// with failure as the value of responseFailureKey.
func withResponseFailure(ctx context.Context, failure *responseFailure) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	return context.WithValue(ctx, responseFailureKey{}, failure)
}

func (f *responseFailure) fail(err error) {
	if err == nil || f.done.Load() {
		return
	}
	f.once.Do(func() {
		f.err = err
		close(f.failed)
	})
}

// finish makes f done.
func (f *responseFailure) finish() {
	f.done.Store(true)
}

// Returned reports whether the Do that waits with f has returned, or has
// stopped waiting for its response (see EndResponseWait). It makes f the
// observationinstance.Do that the rest of the response to the request of that
// Do is bound to (see observeContinuation.markNotification).
func (f *responseFailure) Returned() bool {
	return f.done.Load()
}

// EndResponseWait ends the wait of the Do that sends the request with ctx, if
// a Do sends it: the do function given to Do calls it once it no longer waits
// for the response, before it removes its response handler for the token of
// the request. The rest of the response that a continuation fetches is then
// no longer delivered by that token (see observationinstance.ReturnedDo), so
// it never takes the handler that another request with the token registers
// once that handler is removed. Do itself returns only later, and the entry
// that reserves the token for Do does not keep another Do from the token
// meanwhile once it expired with the context of the request.
func EndResponseWait(ctx context.Context) {
	if f := responseFailureOf(ctx); f != nil {
		f.finish()
	}
}

// ResponseWait returns the wait of the Do that sends the request with ctx, or
// a block of it, for the response, or nil when no Do sends it. Returned
// reports whether the Do no longer waits (see EndResponseWait).
func ResponseWait(ctx context.Context) interface{ Returned() bool } {
	if f := responseFailureOf(ctx); f != nil {
		return f
	}
	return nil
}

// continuationOfKey is the key of the context of a received response in the
// context of a request that block-wise transfer sends in reply to it.
type continuationOfKey struct{ connctx.MessageKey }

// continuationContext returns the context of base, or the background context
// when it has none, marked as the context of a request that continues the
// received response.
func continuationContext(base, response *pool.Message) context.Context {
	ctx := base.Context()
	if ctx == nil {
		ctx = context.Background()
	}
	return context.WithValue(ctx, continuationOfKey{}, response.Context())
}

// ContinuationOf returns the context of the received response that a request
// with ctx continues, if block-wise transfer set the request as the reply to
// that response: to fetch its next Block2 block, or to send the next Block1
// block of the request it acknowledges. The transport may check that response
// again as it sends the request (see observationinstance.ReturnedDo).
// A request that another handler sets as the reply to a response is not
// marked.
func ContinuationOf(ctx context.Context) (context.Context, bool) {
	if ctx == nil {
		return nil, false
	}
	response, ok := ctx.Value(continuationOfKey{}).(context.Context)
	return response, ok && response != nil
}

// continuationTransferKey is the key of the transfer that a request continues,
// in the context of a request for the next Block2 block.
type continuationTransferKey struct{ connctx.MessageKey }

// continuationEndKey is the key of the function that EndContinuation calls,
// in the context of a request that block-wise transfer sends in reply to a
// received response.
type continuationEndKey struct{ connctx.MessageKey }

// continuationEnd is the value of continuationEndKey.
type continuationEnd struct {
	// request is the request, or nil when it is not counted.
	request *blockRequest
	end     func(error)
	// fail ends only the wait for the response, for FailContinuation, or is nil
	// when nothing waits.
	fail func(error)
}

// answeredRequestKey is the key of the blockRequest that a received response
// answers, in the context of that response.
type answeredRequestKey struct{ connctx.MessageKey }

// WithAnsweredRequest returns ctx, the context of a received response, marked
// as the answer to the request with the context request, which the transport
// matched it to by more than its token, e.g. by the message ID. When the
// response makes block-wise transfer send another request for the same block, the
// answered one no longer counts as one that may get it (see EndContinuation).
func WithAnsweredRequest(ctx, request context.Context) context.Context {
	if ctx == nil || request == nil {
		return ctx
	}
	// Not the context of the request itself: the next request has one derived
	// from ctx, and would keep those of all the requests before.
	if end, ok := request.Value(continuationEndKey{}).(continuationEnd); ok && end.request != nil {
		return context.WithValue(ctx, answeredRequestKey{}, end.request)
	}
	return ctx
}

// withContinuationEnd returns ctx, that of a request that continues a received
// response, with end for EndContinuation.
func withContinuationEnd(ctx context.Context, end continuationEnd) context.Context {
	return context.WithValue(ctx, continuationEndKey{}, end)
}

// EndContinuation ends with err the transfer that a request with ctx
// continues, if block-wise transfer set the request as the reply to a received
// response (see ContinuationOf). The transport calls it when that request
// failed, so that its response will not come, e.g. as it was not sent or not
// acknowledged. The Do that waits for the response, if any, returns err at
// once. So does the registration of an observation, but not for a response
// that may not be authentic, and only once the rest of no other response to it
// is fetched: that one may still complete it. While another request for the same
// block may still be answered, the transfer goes on, unless err tells that the
// request was not sent, as a client.RequestNotSentError. The error returned
// does not wrap that one, as the requests before were sent.
func EndContinuation(ctx context.Context, err error) {
	if ctx == nil || err == nil {
		return
	}
	if end, ok := ctx.Value(continuationEndKey{}).(continuationEnd); ok {
		end.end(err)
	}
}

// ReplaceContinuation tells that the transport does not send the request with
// ctx, which continues a transfer, as a later one of the transfer takes its
// place. The transfer goes on with that one, and the replaced request no longer
// counts as one that may be answered (see EndContinuation).
func ReplaceContinuation(ctx context.Context) {
	if ctx == nil {
		return
	}
	if end, ok := ctx.Value(continuationEndKey{}).(continuationEnd); ok && end.request != nil {
		end.request.end()
	}
}

// FailContinuation is EndContinuation for a transport that closes the
// connection as the request with ctx failed. No other request will be answered
// then, so the Do or the registration that waits for the response returns err
// also when the transfer went on, another request for the block is pending, or
// the response may not be authentic. The transport calls it before it closes
// the connection.
func FailContinuation(ctx context.Context, err error) {
	if ctx == nil || err == nil {
		return
	}
	if end, ok := ctx.Value(continuationEndKey{}).(continuationEnd); ok && end.fail != nil {
		end.fail(requestnotsent.MaybeSent(err))
	}
}

// ContinuationReplaced reports whether a request with ctx fetches the next
// Block2 block of the final response to the registration of an observation
// whose transfer the response to the deregistration has replaced since. The
// rest of the final response is dropped then, so the request must not be sent:
// it has the token of the requests for the rest of the other response. These
// are sent only after the transfer was replaced, so a transport that checks
// this under the lock under which it stores the exchange of a request never
// replaces the exchange of one of them.
func ContinuationReplaced(ctx context.Context) bool {
	transfer := continuedTransfer(ctx)
	return transfer != nil && transfer.replaced.Load()
}

// ContinuationAnswersRegistration reports whether a request with ctx fetches
// the next Block2 block of a response that answers the registration of an
// observation or its refresh (see pool.Message.AnswersRegistration): so does
// the response to that request.
func ContinuationAnswersRegistration(ctx context.Context) bool {
	transfer := continuedTransfer(ctx)
	return transfer != nil && transfer.matchedToRegistration
}

// continuedTransfer returns the transfer that a request with ctx continues, or
// nil.
func continuedTransfer(ctx context.Context) *messageGuard {
	if ctx == nil {
		return nil
	}
	transfer, _ := ctx.Value(continuationTransferKey{}).(*messageGuard)
	return transfer
}

// SentByDo reports whether ctx is the context of a request that Do sends, as
// the do function given to Do gets it. Do shares such a request with the
// transfer, which copies it under its lock for each Block2 response with its
// token, and gives it back with the context it had when Do was called, once
// the transfer no longer shares it: the do function must not change the
// context of the request after it sent it.
func SentByDo(ctx context.Context) bool {
	return responseFailureOf(ctx) != nil
}

// error returns the error that failed f, or nil when nothing failed it.
func (f *responseFailure) error() error {
	select {
	case <-f.failed:
		return f.err
	default:
		return nil
	}
}

func responseFailureOf(ctx context.Context) *responseFailure {
	if ctx == nil {
		return nil
	}
	f, _ := ctx.Value(responseFailureKey{}).(*responseFailure)
	return f
}

// responseFailureCallback returns the fail function of the Do that sends the
// request with ctx, or nil when no Do sends it.
func responseFailureCallback(ctx context.Context) func(error) {
	if f := responseFailureOf(ctx); f != nil {
		return f.fail
	}
	return nil
}

// rejectedResponse describes a rejected response for responseWaitFailer.
type rejectedResponse struct {
	// observed tells whether the response carries Observe.
	observed bool
	// unverified tells whether OSCORE has not verified who sent the rejected
	// block yet (see isUnverifiedBlock).
	unverified bool
}

// responseWaitFailer returns the function that ends, with an error, the wait
// for the response to the request with ctx: the fail function of the Do that
// sends it, see responseFailureCallback, or, for the request of an
// observation whose registration the observation handler of a connection sent
// and that still waits for its first response, a function that ends that
// wait. It returns nil when nothing waits.
//
// A rejected response without Observe registered no observation (RFC 7641
// section 3.1), and no notification follows, so any rejection ends the wait,
// as it ends the wait of a Do, unless the rejected block is not verified yet:
// anyone who can send to the client with the token of the request could have
// sent it, as for a refusal for size (see refusesUnverifiedSize), and
// authentic blocks may still answer the registration. Without OSCORE, a delayed
// block of an earlier response cannot be told from one of the current response
// when the application reuses the token, so it ends the wait too, as a delayed
// response in one message does. An application that sets its own tokens avoids
// that by not reusing one, also of a canceled observation, while a response to
// its earlier use may still arrive; the tokens that the library generates are
// random.
//
// A rejected response with Observe ends the wait only when refused for its
// size (ErrRequestEntityTooLarge) or when the request for its next block failed
// (unansweredContinuationError), and only once the rest of no other response
// to the registration is fetched, by a continuation or, for a response without
// Observe, with the token of the registration, or delivered: that response may
// still complete the registration. The refusal is then kept (see
// observationinstance.Registration.Refuse), and the last of these
// transfers to end, also by its expiration, ends the wait with it unless
// it delivered its response (see beginRegistrationFetch). Another
// rejection of a notification otherwise leaves the wait for the next
// notification, as when the server sends a notification that does not fit and
// then one that does.
func (b *BlockWise[C]) responseWaitFailer(ctx context.Context, rejected rejectedResponse) func(error) {
	if fail := responseFailureCallback(ctx); fail != nil {
		return fail
	}
	registration := observationinstance.RegistrationOf(ctx)
	if registration == nil {
		return nil
	}
	if !rejected.observed {
		if rejected.unverified {
			return nil
		}
		return registration.Fail
	}
	return func(err error) {
		var unanswered *unansweredContinuationError
		if errors.Is(err, ErrRequestEntityTooLarge) || errors.As(err, &unanswered) {
			if !registration.Refuse(err) {
				return
			}
			// A transfer or a continuation that expired, but that no cleanup
			// removed yet, fetches nothing any longer: its removal ends the
			// wait. A later refusal leaves that to the cleanup, so that the
			// caches are searched once for a registration at most.
			b.receivingMessagesCache.CheckExpirations(time.Now())
			b.sendingMessagesCache.CheckExpirations(time.Now())
		}
	}
}

// ResponseFailed returns the channel that is closed when the Block2 response
// to the request with ctx, a request that Do sends, is rejected, or nil for
// another request or once Do returned or its wait ended (see
// EndResponseWait) without a rejection. ResponseError then returns the error
// that rejected it, such as ErrBlock2ETagMismatch. The do function given to
// Do returns that error when the channel is closed, rather than waiting for a
// response that will not be delivered; any number of waits may select on it.
// The wait for the ACK of a block of the request may begin only after Do
// returned that error, and still has to end.
func ResponseFailed(ctx context.Context) <-chan struct{} {
	if f := responseFailureOf(ctx); f != nil && (!f.done.Load() || f.error() != nil) {
		return f.failed
	}
	return nil
}

// ResponseError returns the error that rejected the Block2 response to the
// request with ctx once ResponseFailed is closed, and nil otherwise.
func ResponseError(ctx context.Context) error {
	if f := responseFailureOf(ctx); f != nil {
		return f.error()
	}
	return nil
}

// blockwiseKey identifies blockwise transfer state. It is a SHA-256 digest so
// that a peer cannot choose distinct tokens or requests that share a key and
// thereby alias another exchange's state (RFC 7252 §5.3.1, RFC 7959 §2.4).
type blockwiseKey [sha256.Size]byte

// isZero reports whether k is the zero key, which marks a disabled or missing
// key. SHA-256 does not produce it for any input in practice.
func (k blockwiseKey) isZero() bool {
	return k == blockwiseKey{}
}

// atomicBlockwiseKey is a blockwiseKey that is read and written atomically.
// Its zero value holds the zero key. Load and storing the zero key do not
// allocate; storing another key allocates one 32-byte copy, which happens once
// when a transfer is created with a matching key.
type atomicBlockwiseKey struct {
	p atomic.Pointer[blockwiseKey]
}

func (a *atomicBlockwiseKey) Load() blockwiseKey {
	if k := a.p.Load(); k != nil {
		return *k
	}
	return blockwiseKey{}
}

func (a *atomicBlockwiseKey) Store(key blockwiseKey) {
	if key.isZero() {
		a.p.Store(nil)
		return
	}
	// Only this copy escapes, so storing the zero key does not move key to
	// the heap.
	stored := key
	a.p.Store(&stored)
}

// keyBufferSize is the stack buffer for hashed key input. Deriving a key whose
// input fits does not allocate; a request with larger options, e.g. a long
// endpoint string or URI, makes append move the input to the heap.
const keyBufferSize = 256

// appendKeyPart appends a length-prefixed key component, so that no two
// sequences of components encode to the same input.
func appendKeyPart(buf, value []byte) []byte {
	buf = binary.BigEndian.AppendUint64(buf, uint64(len(value)))
	return append(buf, value...)
}

func appendKeyPartString(buf []byte, value string) []byte {
	buf = binary.BigEndian.AppendUint64(buf, uint64(len(value)))
	return append(buf, value...)
}

// exchangeKeyDigest hashes length-prefixed parts under a domain label, so keys
// derived for different purposes never collide with each other.
func exchangeKeyDigest(domain string, parts ...[]byte) blockwiseKey {
	var stack [keyBufferSize]byte
	buf := appendKeyPartString(stack[:0], domain)
	for _, part := range parts {
		buf = appendKeyPart(buf, part)
	}
	return sha256.Sum256(buf)
}

func tokenExchangeKey(token message.Token) blockwiseKey {
	return exchangeKeyDigest("token", token)
}

func endpointExchangeKey(endpoint string) blockwiseKey {
	var stack [keyBufferSize]byte
	buf := appendKeyPartString(stack[:0], "endpoint")
	buf = appendKeyPartString(buf, endpoint)
	return sha256.Sum256(buf)
}

func getExchangeKey(token message.Token, remoteAddr net.Addr) (blockwiseKey, error) {
	if len(token) != 0 {
		return tokenExchangeKey(token), nil
	}
	if remoteAddr == nil {
		return blockwiseKey{}, errNoRemoteAddr
	}
	return endpointExchangeKey(remoteAddr.String()), nil
}

// isRequestCode reports whether code is a request method code (class 0, RFC 7252 §12.1.1).
func isRequestCode(code codes.Code) bool {
	return blocks.IsRequestCode(code)
}

// requestKeys computes the keys of a request at most once while it is handled.
// Built from a receivedMessageSnapshot, it hashes a copy of the request's
// options, so the keys stay valid after the handler has taken ownership of the
// request. It memoizes the keys in place, so it is not safe for concurrent
// use; it is kept by value in the context of the message it belongs to, and
// handling the message does not allocate it.
type requestKeys struct {
	code       codes.Code
	options    message.Options
	remoteAddr net.Addr
	// valid is set by newRequestKeys; the zero value holds no keys.
	valid bool

	endpoint                           string
	matching                           blockwiseKey
	matchingWithoutObserve             blockwiseKey
	continuation                       blockwiseKey
	continuationWithoutObserve         blockwiseKey
	fetchObservation                   blockwiseKey
	endpointComputed                   bool
	matchingComputed                   bool
	withoutObserveComputed             bool
	continuationComputed               bool
	continuationWithoutObserveComputed bool
	fetchObservationComputed           bool
}

func newRequestKeys(code codes.Code, options message.Options, remoteAddr net.Addr) requestKeys {
	return requestKeys{code: code, options: options, remoteAddr: remoteAddr, valid: true}
}

// ensure makes k the keys of received unless it already holds keys.
func (k *requestKeys) ensure(received receivedMessageSnapshot, remoteAddr net.Addr) {
	if !k.valid {
		*k = newRequestKeys(received.code, received.options, remoteAddr)
	}
}

// endpointString returns the remote address as a string, or "" without one.
func (k *requestKeys) endpointString() string {
	if k.remoteAddr == nil {
		return ""
	}
	if !k.endpointComputed {
		k.endpoint = k.remoteAddr.String()
		k.endpointComputed = true
	}
	return k.endpoint
}

// matchingKey returns the request matching key: matchable requests (RFC 9175
// §1.1) with the same Request-Tag (RFC 9175 §3.3) share it. It is the zero
// key without a remote address.
func (k *requestKeys) matchingKey() blockwiseKey {
	if k.remoteAddr == nil {
		return blockwiseKey{}
	}
	if !k.matchingComputed {
		k.matching = getRequestKeyForOptions(k.code, k.options, k.endpointString(), true, true)
		k.matchingComputed = true
	}
	return k.matching
}

// matchingKeyWithoutObserve returns the request matching key without Observe,
// which Block2 continuations omit (RFC 7959 §2.4), or the zero key without a
// remote address. It equals matchingKey for a request without Observe.
func (k *requestKeys) matchingKeyWithoutObserve() blockwiseKey {
	if k.remoteAddr == nil {
		return blockwiseKey{}
	}
	if !k.options.HasOption(message.Observe) {
		return k.matchingKey()
	}
	if !k.withoutObserveComputed {
		k.matchingWithoutObserve = getRequestKeyForOptions(k.code, k.options, k.endpointString(), false, true)
		k.withoutObserveComputed = true
	}
	return k.matchingWithoutObserve
}

// hasRequestPayloadOptions reports whether the request carries options that
// describe its payload which its Block2 continuations may omit (see
// stripsRequestPayloadOptions).
func (k *requestKeys) hasRequestPayloadOptions() bool {
	return stripsRequestPayloadOptions(k.code) &&
		(k.options.HasOption(message.ContentFormat) || k.options.HasOption(message.OCFContentFormatVersion))
}

// continuationKey returns the key that a Block2 continuation of the request
// selects a stored response by: matchingKey without the options that
// describe the payload of a method with a body other than FETCH, which such a
// continuation may omit (see stripsRequestPayloadOptions). It is the zero key
// without a remote address.
func (k *requestKeys) continuationKey() blockwiseKey {
	if !k.hasRequestPayloadOptions() {
		return k.matchingKey()
	}
	if !k.continuationComputed {
		k.continuation = hashRequestKey(k.code, k.options, k.endpointString(), true, true, false)
		k.continuationComputed = true
	}
	return k.continuation
}

// continuationKeyWithoutObserve is continuationKey without Observe, which
// Block2 continuations omit (RFC 7959 §2.4): the key a response is stored
// with for them.
func (k *requestKeys) continuationKeyWithoutObserve() blockwiseKey {
	if !k.hasRequestPayloadOptions() {
		return k.matchingKeyWithoutObserve()
	}
	if !k.continuationWithoutObserveComputed {
		k.continuationWithoutObserve = hashRequestKey(k.code, k.options, k.endpointString(), false, true, false)
		k.continuationWithoutObserveComputed = true
	}
	return k.continuationWithoutObserve
}

// fetchObservationKey returns getFetchObservationMatchingKey of the request,
// or the zero key without a remote address.
func (k *requestKeys) fetchObservationKey() blockwiseKey {
	if k.remoteAddr == nil {
		return blockwiseKey{}
	}
	if !k.fetchObservationComputed {
		k.fetchObservation = getFetchObservationMatchingKey(k.code, k.options, k.endpointString())
		k.fetchObservationComputed = true
	}
	return k.fetchObservation
}

// exchangeKey returns the token key, or without a token the endpoint key.
func (k *requestKeys) exchangeKey(token message.Token) (blockwiseKey, error) {
	if len(token) != 0 {
		return tokenExchangeKey(token), nil
	}
	if k.remoteAddr == nil {
		return blockwiseKey{}, errNoRemoteAddr
	}
	return endpointExchangeKey(k.endpointString()), nil
}

// getMessageExchangeKeyWithKeys returns the exchange key of r, whose keys
// are keys: r gives its token and OSCORE identity, keys its code, options and
// remote address.
func getMessageExchangeKeyWithKeys(r *pool.Message, keys *requestKeys) (blockwiseKey, error) {
	if keys.remoteAddr == nil || !isRequestCode(keys.code) {
		return keys.exchangeKey(r.Token())
	}
	if len(r.Token()) == 0 {
		// Without a token, the request itself identifies the transfer, so tokenless
		// requests for different resources from one endpoint do not share state.
		requestKey := keys.matchingKey()
		if isBodyMethod(keys.code) {
			// The key also identifies Block1 state, see getRequestExchangeMatchingKey.
			requestKey = scopeExchangeKeyToIdentity(requestKey, blockProtectionIdentityFor(r))
		}
		return requestKey, nil
	}
	// Token reuse must not alias cached responses for different requests.
	// Block2 continuations omit Observe (RFC 7959 §2.4), so it is not part of
	// the key of a GET or DELETE with a token; an initial request never
	// resumes a stored response (see dropStoredResponseForInitialRequest). The
	// tokenless key above keeps Observe: a tokenless response cannot be told
	// apart from a notification, so this package's clients do not register
	// observations without a token, and a continuation that omits Observe is
	// still found through the Block2 index.
	requestKey := keys.matchingKeyWithoutObserve()
	if isBodyMethod(keys.code) {
		requestKey = getRequestExchangeMatchingKey(r, keys)
	}
	return exchangeKeyDigest("request-token-exchange", requestKey[:], r.Token()), nil
}

// getRequestExchangeMatchingKey returns the request key of a method with a
// body that its token exchange key is derived from.
func getRequestExchangeMatchingKey(r *pool.Message, keys *requestKeys) blockwiseKey {
	// Block2 continuations omit Observe, so it is not part of the key. The key
	// also identifies Block1 state, which therefore does not distinguish
	// requests that differ only in Observe; such requests from one endpoint
	// with one token are concurrent requests with the same token (RFC 7252
	// §5.3.1), and Request-Tag still separates their bodies (RFC 9175 §3).
	// Block1 exchange state is scoped by the authenticated OSCORE identity.
	// Partial IV belongs to an individual message and is not part of that
	// identity, while Sender/Recipient ID and ID Context remain transfer keys.
	return scopeExchangeKeyToIdentity(keys.matchingKeyWithoutObserve(), blockProtectionIdentityFor(r))
}

// getRequestKeyForOptions identifies "matchable" requests (RFC 9175 §1.1): same endpoint,
// code and options, ignoring block-wise options, OSCORE's per-message option, and elective
// NoCacheKey options. With includeRequestTag, requests also need the same Request-Tag
// options to share the key (RFC 9175 §3.3). The authenticated OSCORE identity is scoped separately. Without
// includeObserve it ignores Observe, and without includeRequestTag Request-Tag.
func getRequestKeyForOptions(code codes.Code, options message.Options, endpoint string, includeObserve, includeRequestTag bool) blockwiseKey {
	return hashRequestKey(code, options, endpoint, includeObserve, includeRequestTag, true)
}

// hashRequestKey is getRequestKeyForOptions that, without
// includePayloadOptions, also leaves out the options that describe the
// payload of a request of a method with a body other than FETCH (see
// stripsRequestPayloadOptions).
func hashRequestKey(code codes.Code, options message.Options, endpoint string, includeObserve, includeRequestTag, includePayloadOptions bool) blockwiseKey {
	stripPayloadOptions := !includePayloadOptions && stripsRequestPayloadOptions(code)
	var stack [keyBufferSize]byte
	buf := appendKeyPartString(stack[:0], "request-matching")
	buf = appendKeyPartString(buf, endpoint)
	buf = binary.BigEndian.AppendUint16(buf, uint16(code))
	for _, option := range options {
		if (!includeObserve && option.ID == message.Observe) ||
			(!includeRequestTag && option.ID == message.RequestTag) ||
			(stripPayloadOptions && isRequestPayloadOption(option.ID)) {
			continue
		}
		if option.ID == message.Block1 || option.ID == message.Block2 ||
			option.ID == message.QBlock1 || option.ID == message.QBlock2 ||
			option.ID == message.OSCORE {
			continue
		}
		// Matchable requests may differ in elective NoCacheKey options (RFC 9175 §1.1).
		// A critical NoCacheKey option, e.g. 29, stays in the key.
		if observationidentity.IsElectiveNoCacheKey(option.ID) {
			continue
		}
		buf = binary.BigEndian.AppendUint16(buf, uint16(option.ID))
		buf = appendKeyPart(buf, option.Value)
	}
	return sha256.Sum256(buf)
}

// scopeExchangeKeyToIdentity keeps server-side Block2 response state separate
// for protected requests that share an endpoint and token.
func scopeExchangeKeyToIdentity(exchangeKey blockwiseKey, identity blockProtectionIdentity) blockwiseKey {
	if !identity.protected {
		return exchangeKey
	}
	flags := byte(0)
	if identity.identityKnown {
		flags |= 1
	}
	if identity.senderIDSet {
		flags |= 2
	}
	if identity.idContextSet {
		flags |= 4
	}
	if identity.verified {
		flags |= 8
	}
	var stack [keyBufferSize]byte
	buf := appendKeyPartString(stack[:0], "oscore-identity")
	buf = appendKeyPart(buf, exchangeKey[:])
	buf = append(buf, flags)
	buf = appendKeyPartString(buf, identity.recipientID)
	buf = appendKeyPartString(buf, identity.idContext)
	buf = appendKeyPartString(buf, identity.rawOption)
	return sha256.Sum256(buf)
}

func exchangeKeyForIdentity(code codes.Code, exchangeKey blockwiseKey, identity blockProtectionIdentity) blockwiseKey {
	if !isRequestCode(code) {
		return exchangeKey
	}
	return scopeExchangeKeyToIdentity(exchangeKey, identity)
}

// getFetchObservationMatchingKey returns the key that the responses of a
// FETCH observation are matched by: without Observe, which the continuations
// of a notification omit (RFC 7959 section 2.6), and without Request-Tag,
// which a client may add only to a query sent in blocks (RFC 9175 section
// 3.4) and not repeat in the continuations, sent without a body. Accepting
// such an untagged continuation of a registration with a Request-Tag is a
// known, deliberate deviation from RFC 9175 section 3.4, kept for those
// clients: it is taken only when no transfer of a registration without a
// Request-Tag matches, and only when one transfer of a tagged registration
// does, so an untagged continuation whose own transfer is gone may still be
// served the only tagged one. A continuation that does carry a Request-Tag
// selects only the transfers of the registration with the same Request-Tag:
// see requestTagScope.
func getFetchObservationMatchingKey(code codes.Code, options message.Options, endpoint string) blockwiseKey {
	return getRequestKeyForOptions(code, options, endpoint, false, false)
}

// stripsRequestPayloadOptions reports whether a Block2 continuation of a
// request of code may omit the options that describe the request payload:
// one of a method with a body other than FETCH. Such a continuation carries no
// payload (RFC 7959 section 3.3), so a client may leave out Content-Format and
// OCF-Content-Format-Version, as IoTivity-Lite does. The payload of a FETCH is
// part of its request (RFC 8132 section 2), so its options are kept.
func stripsRequestPayloadOptions(code codes.Code) bool {
	return code != codes.FETCH && isBodyMethod(code)
}

// isRequestPayloadOption reports whether id describes the payload of a
// request: Content-Format or OCF-Content-Format-Version.
func isRequestPayloadOption(id message.OptionID) bool {
	return id == message.ContentFormat || id == message.OCFContentFormatVersion
}

// requestPayloadOptions holds the options that describe the payload of a
// request of a method with a body other than FETCH, see
// stripsRequestPayloadOptions: for Content-Format and for
// OCF-Content-Format-Version, what optionValuesDigest returns for that option.
type requestPayloadOptions struct {
	contentFormat string
	version       string
}

func requestPayloadOptionsOf(code codes.Code, options message.Options) requestPayloadOptions {
	if !stripsRequestPayloadOptions(code) {
		return requestPayloadOptions{}
	}
	return requestPayloadOptions{
		contentFormat: optionValuesDigest(options, message.ContentFormat),
		version:       optionValuesDigest(options, message.OCFContentFormatVersion),
	}
}

// optionValuesDigest returns the digest of the values of the option id in
// options, each with its length, in order, or "" when there is none. A present
// option with an empty value differs from none. The result is stored with
// transfers and registrations and is only ever compared, so its size is fixed
// and not chosen by the peer, which may repeat the option.
func optionValuesDigest(options message.Options, id message.OptionID) string {
	if !options.HasOption(id) {
		return ""
	}
	var stack [keyBufferSize]byte
	buf := stack[:0]
	for _, option := range options {
		if option.ID == id {
			buf = appendKeyPart(buf, option.Value)
		}
	}
	digest := sha256.Sum256(buf)
	return string(digest[:])
}

// admitsContinuation reports whether a continuation whose options that
// describe the payload are c continues a transfer whose request had o. A
// continuation may omit each of them, but one it carries must be the
// request's.
func (o requestPayloadOptions) admitsContinuation(c requestPayloadOptions) bool {
	return (c.contentFormat == "" || c.contentFormat == o.contentFormat) &&
		(c.version == "" || c.version == o.version)
}

// getSendingMatch returns how a Block2 continuation finds the response to the
// request whose keys are keys. The options that describe the payload of the
// request, which the key leaves out (see stripsRequestPayloadOptions), are
// recorded with it.
func getSendingMatch(keys *requestKeys, response *pool.Message, identity blockProtectionIdentity) sendingMatch {
	requestCode := keys.code
	if keys.remoteAddr == nil || (requestCode != codes.GET && !isBodyMethod(requestCode)) {
		return sendingMatch{identity: identity}
	}
	// Block2 continuation requests omit Observe (RFC 7959 §2.4), also after a
	// declined registration, so key the response without it.
	matchKey := keys.continuationKeyWithoutObserve()
	var requestTag string
	if requestCode == codes.FETCH && isObserveResponse(response) {
		// The response to a FETCH registration is continued as its
		// notifications are: by the key without Observe and Request-Tag, and
		// by the Request-Tag of the registration.
		matchKey = keys.fetchObservationKey()
		requestTag = requestTagOf(keys.options)
	}
	return sendingMatch{
		key: matchKey, code: requestCode, endpoint: keys.endpointString(), identity: identity, requestTag: requestTag,
		payloadOptions: requestPayloadOptionsOf(requestCode, keys.options),
	}
}

// resolveBlock1ExchangeKey returns the key of the transfer that r, a Block1
// block, belongs to. It only looks for transfers of the identity of r: the key
// is derived from the decrypted method and options, so the answer to a block of
// another identity must not depend on whether such a transfer exists.
func (b *BlockWise[C]) resolveBlock1ExchangeKey(r *pool.Message, remoteAddr net.Addr, exchangeKey blockwiseKey, keys *requestKeys) (blockwiseKey, error) {
	if !isBodyMethod(r.Code()) || !r.HasOption(message.Block1) {
		return exchangeKey, nil
	}
	if b.receivingMessagesCache.Load(exchangeKey) != nil || len(r.Token()) == 0 || remoteAddr == nil {
		return exchangeKey, nil
	}
	block, err := r.GetOptionUint32(message.Block1)
	if err != nil {
		return exchangeKey, err
	}
	szx, num, _, err := DecodeBlockOption(block)
	if err != nil {
		return exchangeKey, err
	}
	if num == 0 || !r.HasOption(message.RequestTag) {
		// A continuation without a Request-Tag must not join a transfer of another
		// token (RFC 9175 §3).
		return exchangeKey, nil
	}
	foundKey, matches := b.findMatchingBlock1Transfer(keys.matchingKey(), num*szx.Size(), blockProtectionIdentityFor(r))
	if matches > 1 {
		return blockwiseKey{}, errors.New("cannot identify Block1 continuation: multiple transfers match")
	}
	if matches == 1 {
		return foundKey, nil
	}
	return exchangeKey, nil
}

// findMatchingBlock1Transfer does not lock the transfers: the received offset is
// published before the 2.31 response is sent, so it is current for the next block.
func (b *BlockWise[C]) findMatchingBlock1Transfer(
	requestKey blockwiseKey,
	expectedOffset int64,
	identity blockProtectionIdentity,
) (blockwiseKey, int) {
	return b.block1Transfers.findWithCurrentPosition(block1Position{
		matchingKey: requestKey,
		received:    expectedOffset,
		identity:    identity,
	}, func(guard *messageGuard) block1Position {
		return block1Position{
			matchingKey: guard.matchingKey,
			received:    guard.received.Load(),
			identity:    guard.identity,
		}
	})
}

// isBlock2Continuation reports whether r requests a later block of a representation (RFC 7959 §2.4).
// Block2 num 0 starts a new request, e.g. early block size negotiation.
func isBlock2Continuation(r *pool.Message) bool {
	block, err := r.GetOptionUint32(message.Block2)
	if err != nil {
		return false
	}
	_, num, _, err := DecodeBlockOption(block)
	return err == nil && num > 0
}

func isInitialBlockRequest(r *pool.Message) bool {
	if !isRequestCode(r.Code()) {
		return false
	}
	for _, option := range []message.OptionID{message.Block1, message.Block2} {
		block, err := r.GetOptionUint32(option)
		if errors.Is(err, message.ErrOptionNotFound) {
			continue
		}
		if err != nil {
			return false
		}
		_, num, _, err := DecodeBlockOption(block)
		if err != nil || num != 0 {
			return false
		}
	}
	return true
}

// dropStoredResponseForInitialRequest drops the stored response under
// exchangeKey for a request that starts a new transfer. An initial request
// starts a new exchange: the client has ended the previous one with this
// token (RFC 7252 §5.3.1), possibly after fetching only some blocks, so a
// stored response of the same OSCORE identity is abandoned and the request
// reaches the handler for a fresh representation (RFC 7959 §2.4). A completed
// response is dropped for any identity. A transfer of a FETCH observation is
// not dropped here: handling the request replaces or ends the observation
// (RFC 7641 §4.1), which drops it in one step with the registration and the
// other notifications of the observation.
//
// It reports whether the request must not read a transfer stored there: an
// Observe registration or deregistration is handled by the handler (RFC 7641
// sections 3.6 and 4.1), a FETCH with another payload asks for another
// representation (RFC 8132 section 2), and a request without Observe must not
// get a notification of a FETCH observation. payload is fetchPayloadOf(r).
//
// A response sent by WriteMessage with the request's token is dropped too: it
// carries no request, so a later request reusing the token must not resume it.
func (b *BlockWise[C]) dropStoredResponseForInitialRequest(r *pool.Message, remoteAddr net.Addr, exchangeKey blockwiseKey, payload fetchPayload) bool {
	if !isInitialBlockRequest(r) {
		return false
	}
	identity := blockProtectionIdentityFor(r)
	b.removeWriteMessageTransfer(r.Token(), remoteAddr, exchangeKey, identity)
	element := b.sendingMessagesCache.Load(exchangeKey)
	if element == nil {
		return false
	}
	sending := element.Data()
	if sending.trackedRequest {
		return false
	}
	// A request without Observe that reuses the token of a FETCH observation
	// is a new request (RFC 7252 §5.3.1); it must not get a notification
	// (RFC 7641 §2), so it does not read the observation's transfer. The
	// transfer is left here: handling the request ends the observation
	// (RFC 7641 §4.1), which drops it with the registration in one step.
	answersAnother := r.HasOption(message.Observe) || sending.hasOtherPayload(payload) || sending.observation
	sending.mutex.Lock()
	defer sending.mutex.Unlock()
	abandoned := sending.Message != nil && !isRequestCode(sending.Code()) && sending.identity == identity
	if sending.completed || ((abandoned || answersAnother) && !sending.observation) {
		b.deleteSendingMessageIfCurrent(exchangeKey, element)
	}
	return answersAnother
}

// writeMessageTransferKey returns the key under which WriteMessage stores a
// response with token for identity, unless it is exchangeKey.
func writeMessageTransferKey(token message.Token, remoteAddr net.Addr, exchangeKey blockwiseKey, identity blockProtectionIdentity) (blockwiseKey, bool) {
	if len(token) == 0 {
		return blockwiseKey{}, false
	}
	key, err := getExchangeKey(token, remoteAddr)
	if err != nil {
		return blockwiseKey{}, false
	}
	key = scopeExchangeKeyToIdentity(key, identity)
	return key, key != exchangeKey
}

// isWriteMessageResponse reports whether sending is a response stored by
// WriteMessage for identity outside an observation. It has no request, so it
// is never indexed, and it is never this endpoint's own outgoing request.
// sending.mutex must be held.
func isWriteMessageResponse(sending *sendingMessage, identity blockProtectionIdentity) bool {
	return sending.Message != nil && !sending.trackedRequest && !isRequestCode(sending.Code()) &&
		sending.requestCode == codes.Empty && sending.matchingKey.Load().isZero() &&
		!sending.observation && sending.identity == identity
}

// findWriteMessageTransfer loads the response WriteMessage stored with token
// for identity, unless it is stored under exchangeKey. The stored response
// must carry token itself, not only share its key (RFC 7252 §5.3.1).
func (b *BlockWise[C]) findWriteMessageTransfer(token message.Token, remoteAddr net.Addr, exchangeKey blockwiseKey, identity blockProtectionIdentity) (blockwiseKey, *cache.Element[*sendingMessage], bool) {
	key, ok := writeMessageTransferKey(token, remoteAddr, exchangeKey, identity)
	if !ok {
		return blockwiseKey{}, nil, false
	}
	element := b.sendingMessagesCache.Load(key)
	if element == nil || element.IsExpired(time.Now()) {
		return blockwiseKey{}, nil, false
	}
	sending := element.Data()
	sending.mutex.Lock()
	defer sending.mutex.Unlock()
	return key, element, isWriteMessageResponse(sending, identity) && bytes.Equal(sending.originalToken, token)
}

func (b *BlockWise[C]) removeWriteMessageTransfer(token message.Token, remoteAddr net.Addr, exchangeKey blockwiseKey, identity blockProtectionIdentity) {
	if key, element, ok := b.findWriteMessageTransfer(token, remoteAddr, exchangeKey, identity); ok {
		b.deleteSendingMessageIfCurrent(key, element)
	}
}

// writeMessageBlock2ExchangeKey finds a response stored by WriteMessage that a
// continuation with the response's token resumes: a GET or DELETE
// continuation, or one of a method with a body other than FETCH. A server that
// handles a request asynchronously answers it with WriteMessage, so the Block2
// continuation of a POST, PUT, PATCH or iPATCH request can be served only from
// that response; the handler is never run again for it. The payload of a FETCH
// is part of its request (RFC 8132 section 2), which a response stored by
// WriteMessage does not record.
//
// Only the token and the peer select such a response. It is then served only to
// a continuation that names the resource of its request, when the connection
// told that request (see answeredRequest), as with OSCORE, which does not
// protect the token. Otherwise a client that reuses the token for another
// request with a Block2 number above 0 reads the response. A continuation that
// asks for smaller blocks with Block2 number 0 (RFC 7959 section 2.4) is an
// initial request and runs the handler again.
func (b *BlockWise[C]) writeMessageBlock2ExchangeKey(r *pool.Message, remoteAddr net.Addr, exchangeKey blockwiseKey) (blockwiseKey, bool) {
	if !resumesWriteMessageBlock2(r) || remoteAddr == nil {
		return blockwiseKey{}, false
	}
	key, _, ok := b.findWriteMessageTransfer(r.Token(), remoteAddr, exchangeKey, blockProtectionIdentityFor(r))
	return key, ok
}

// resumesWriteMessageBlock2 reports whether r may resume a response stored by
// WriteMessage with r's token (see writeMessageBlock2ExchangeKey).
func resumesWriteMessageBlock2(r *pool.Message) bool {
	switch r.Code() {
	case codes.GET, codes.DELETE:
		return true
	case codes.POST, codes.PUT, codes.PATCH, codes.IPATCH:
		return mayResumeBlock2(r)
	}
	return false
}

// mayResumeBlock2 reports whether r can continue a stored Block2 response.
// An Observe request with Block2 num 0 starts a new transfer. A request of a
// method with a body that carries Block1 transfers its own body and is handled
// as a new request: the requests that continue a Block2 response carry no
// Block1 (RFC 7959 §2.7).
func mayResumeBlock2(r *pool.Message) bool {
	if isBodyMethod(r.Code()) && r.HasOption(message.Block1) {
		return false
	}
	switch r.Code() {
	case codes.POST, codes.PUT, codes.PATCH, codes.IPATCH:
		// A continuation carries no payload (RFC 7959 section 3.3). One that
		// does is a new request: the payload is not dropped silently.
		return isBlock2Continuation(r) && !hasRequestPayload(r)
	case codes.GET:
		return !r.HasOption(message.Observe) && isBlock2Continuation(r)
	case codes.FETCH:
		return isBlock2Continuation(r)
	}
	return false
}

// hasRequestPayload reports whether r carries a payload.
func hasRequestPayload(r *pool.Message) bool {
	size, err := r.BodySize()
	return err != nil || size > 0
}

// block2Lookup is what a Block2 continuation with a changed token selects its
// transfer by.
type block2Lookup struct {
	requestKey blockwiseKey
	// payloadOptions are the options that describe the payload that the
	// continuation carries, which the request of the transfer must have had.
	payloadOptions requestPayloadOptions
	// token, when sameToken is set, is the token the transfer must have been
	// stored with: it tells apart transfers that the continuation, without
	// the options that describe the payload, matches all of.
	token           message.Token
	sameToken       bool
	fetchObserveKey blockwiseKey
	isFetch         bool
	identity        blockProtectionIdentity
	// payload, when valid, excludes transfers answering another payload.
	payload fetchPayload
	// selected is the payload of the transfer the lookup selected, when it is
	// known: a transfer that replaces it must answer the same payload, also
	// for a continuation that carries none.
	selected fetchPayload
	// direct is set when the transfer was found under the key of the
	// continuation, so only its payload is checked again.
	direct bool
	// requestTag is the Request-Tag of a FETCH continuation, as requestTagOf
	// returns it, and tagScope which responses of FETCH observations the
	// continuation may select by it (see requestTagScope).
	requestTag string
	tagScope   requestTagScope
}

// requestTagScope selects the responses of FETCH observations that a FETCH
// continuation may continue by the Request-Tag of their registration. A
// continuation without a payload, which repeats the Request-Tag of its
// registration, is so told apart from those of the other FETCH observations
// of the resource (RFC 9175 section 3.3).
type requestTagScope uint8

const (
	// anyRequestTag selects them whatever their Request-Tag.
	anyRequestTag requestTagScope = iota
	// sameRequestTag selects only those registered with the Request-Tag of
	// the continuation: never one registered with another Request-Tag or
	// without one, which is another request.
	sameRequestTag
	// noRequestTag selects only those registered without a Request-Tag.
	noRequestTag
)

func newBlock2Lookup(r *pool.Message, keys *requestKeys, payload fetchPayload) *block2Lookup {
	l := &block2Lookup{
		requestKey:     keys.continuationKey(),
		payloadOptions: requestPayloadOptionsOf(keys.code, keys.options),
		token:          append(message.Token(nil), r.Token()...),
		isFetch:        r.Code() == codes.FETCH,
		identity:       blockProtectionIdentityFor(r),
		// A continuation that carries the payload of its FETCH does not
		// resume a transfer of another payload.
		payload: payload,
	}
	if l.isFetch {
		l.fetchObserveKey = keys.fetchObservationKey()
		l.requestTag = requestTagOf(r.Options())
	}
	return l
}

// requestTagOf returns the digest of the list of Request-Tag options in
// options, or "" when there is none. Request-Tag is repeatable, and two
// requests are matchable only with the same list (RFC 9175 sections 3.2 and
// 3.3).
func requestTagOf(options message.Options) string {
	return optionValuesDigest(options, message.RequestTag)
}

// accepts reports, without taking the transfer's lock, whether the
// continuation may select sending, apart from its matching key.
func (l *block2Lookup) accepts(sending *sendingMessage) bool {
	return isContinuableBlock2Transfer(sending) && l.acceptsRequestTag(sending) && l.acceptsRequest(sending)
}

// acceptsRequest reports whether sending answers the options that describe
// the payload the continuation carries and, when sameToken is set, its token.
// It reads only fields that do not change once the transfer is stored.
func (l *block2Lookup) acceptsRequest(sending *sendingMessage) bool {
	if !sending.payloadOptions.admitsContinuation(l.payloadOptions) {
		return false
	}
	return !l.sameToken || bytes.Equal(sending.originalToken, l.token)
}

// acceptsRequestTag reports whether sending answers the Request-Tag of a
// tag-scoped continuation. It reads only fields that do not change once the
// transfer is stored.
func (l *block2Lookup) acceptsRequestTag(sending *sendingMessage) bool {
	if !isFetchObservationResponse(sending) {
		return true
	}
	switch l.tagScope {
	case sameRequestTag:
		return sending.requestTag == l.requestTag
	case noRequestTag:
		return sending.requestTag == ""
	default:
		return true
	}
}

// matchesLocked reports whether the continuation selects sending, whose mutex
// the caller holds, so its message is still there.
func (l *block2Lookup) matchesLocked(sending *sendingMessage) bool {
	return sending.Message != nil && l.matches(sending)
}

// matches reports whether the continuation selects sending, apart from its
// message, which continueSelectedSendingMessage checks under the mutex of the
// transfer. It takes no lock: a lookup does not wait for a continuation that
// reads the body of the transfer.
func (l *block2Lookup) matches(sending *sendingMessage) bool {
	if sending.superseded.Load() || sending.identity != l.identity || sending.hasOtherPayload(l.payload) {
		return false
	}
	if l.selected.valid && sending.payload != l.selected {
		return false
	}
	if !l.acceptsRequestTag(sending) || !l.acceptsRequest(sending) {
		return false
	}
	if l.direct {
		return true
	}
	// A response of a FETCH observation, its notifications and its final
	// response, is matched with or without Observe in the continuation.
	matchingKey := sending.matchingKey.Load()
	return matchingKey == l.requestKey ||
		(l.isFetch && isFetchObservationResponse(sending) && matchingKey == l.fetchObserveKey)
}

// resolveBlock2ExchangeKeyWithPayload finds the Block2 transfer continued by a
// request with a changed token. GET continuations can regenerate the
// representation when no transfer matches them (RFC 7959 §2.4);
// methods with bodies cannot. When it selects a transfer, it returns the lookup
// that selected it, so that the continuation checks that the transfer it reads
// is still that one. payload is the fetchPayloadOf the request and keys its
// requestKeys, which it does not compute again.
//
// A continuation with a changed token and one whose own transfer has expired
// look the same here. It is therefore the client that keeps its concurrent
// requests apart, with Request-Tag (see AddBlock2RequestTagIfRequired).
//
// A response stored by WriteMessage is resumed by a continuation with its
// token only when no transfer of the request matches: it carries no request to
// match against (see writeMessageBlock2ExchangeKey). Without OSCORE, a
// transfer that answers a request with another token does not match then.
func (b *BlockWise[C]) resolveBlock2ExchangeKeyWithPayload(r *pool.Message, remoteAddr net.Addr, exchangeKey blockwiseKey, keys *requestKeys, payload fetchPayload) (blockwiseKey, *block2Lookup, error) {
	key, lookup, resolved, err := b.resolveIndexedBlock2ExchangeKey(r, remoteAddr, exchangeKey, keys, payload)
	if resolved || err != nil {
		return key, lookup, err
	}
	// DELETE continuations resume only a WriteMessage response, with its token.
	isDeleteContinuation := r.Code() == codes.DELETE && isBlock2Continuation(r)
	if !mayResumeBlock2(r) && !isDeleteContinuation {
		return exchangeKey, nil, nil
	}
	if b.sendingMessagesCache.Load(exchangeKey) != nil {
		return exchangeKey, nil, nil
	}
	if key, ok := b.writeMessageBlock2ExchangeKey(r, remoteAddr, exchangeKey); ok {
		return key, nil, nil
	}
	return exchangeKey, nil, nil
}

// resolveIndexedBlock2ExchangeKey is resolveBlock2ExchangeKeyWithPayload
// without the WriteMessage fallback. It reports whether it resolved the key.
func (b *BlockWise[C]) resolveIndexedBlock2ExchangeKey(r *pool.Message, remoteAddr net.Addr, exchangeKey blockwiseKey, keys *requestKeys, payload fetchPayload) (blockwiseKey, *block2Lookup, bool, error) {
	if !mayResumeBlock2(r) {
		return exchangeKey, nil, false, nil
	}
	payload = continuationPayloadOf(payload)
	if found, lookup, err := b.hasDirectBlock2TransferWithPayload(r, exchangeKey, payload); found || err != nil {
		return exchangeKey, lookup, true, err
	}
	if remoteAddr == nil {
		return exchangeKey, nil, true, nil
	}
	lookup := newBlock2Lookup(r, keys, payload)
	if !payload.valid && !lookup.identity.protected && !r.HasOption(message.RequestTag) {
		// A response that WriteMessage stored with the token of the
		// continuation is the one it continues, not that of another request
		// with the same options. A Request-Tag tells the requests apart
		// without the token. OSCORE does not protect the token, so with it a
		// transfer of the same request goes first.
		_, _, lookup.sameToken = b.findWriteMessageTransfer(r.Token(), remoteAddr, exchangeKey, lookup.identity)
	}
	// Storing a FETCH notification and dropping the older transfer of its
	// observation is one step for this lookup.
	b.fetchNotificationsMutex.RLock()
	defer b.fetchNotificationsMutex.RUnlock()
	// A FETCH continuation with a Request-Tag selects only the responses of
	// the observation registered with it. One without a Request-Tag selects
	// those of an observation registered without one and, only when there
	// is none, those of one registered with a Request-Tag, as a client that
	// added it only to the blocks of its query continues them. Two such
	// candidates leave the continuation ambiguous.
	switch {
	case !lookup.isFetch:
	case lookup.requestTag != "":
		lookup.tagScope = sameRequestTag
	default:
		lookup.tagScope = noRequestTag
	}
	matchingKey, matching, matches := b.findBlock2Continuation(lookup)
	if matches == 0 && lookup.tagScope == noRequestTag {
		lookup.tagScope = anyRequestTag
		matchingKey, matching, matches = b.findBlock2Continuation(lookup)
	}
	if matches > 1 {
		return b.resolveAmbiguousBlock2Continuation(r, lookup)
	}
	if matches == 1 && b.confirmBlock2Continuation(matchingKey, matching, lookup) {
		// The selected transfer is replaced only by one answering its payload.
		lookup.selected = matching.payload
		return matchingKey, lookup, true, nil
	}
	return exchangeKey, nil, false, nil
}

// resolveAmbiguousBlock2Continuation resolves a continuation that matches
// several transfers, which a GET never does (see indexBlock2Transfer). It
// selects the transfer answering its payload or, without one, the transfer
// stored with its token; it is rejected when neither selects one, as methods
// with bodies cannot be run again.
func (b *BlockWise[C]) resolveAmbiguousBlock2Continuation(r *pool.Message, lookup *block2Lookup) (blockwiseKey, *block2Lookup, bool, error) {
	if key, ok := b.findBlock2TransferByPayload(lookup); ok {
		return key, lookup, true, nil
	}
	if key, ok := b.findBlock2TransferByToken(lookup, r.Code()); ok {
		return key, lookup, true, nil
	}
	return blockwiseKey{}, nil, true, errors.New("cannot identify Block2 continuation: multiple transfers match")
}

// hasDirectBlock2Transfer reports whether the transfer under the key of the
// continuation is cached. The payload of a FETCH is part of the request (RFC
// 8132 section 2): a continuation with another payload does not continue the
// transfer of its token, and one that does continue it reads it only while it
// answers the same payload, which the returned lookup checks again.
func (b *BlockWise[C]) hasDirectBlock2Transfer(r *pool.Message, exchangeKey blockwiseKey) (bool, *block2Lookup, error) {
	return b.hasDirectBlock2TransferWithPayload(r, exchangeKey, continuationPayload(r))
}

// hasDirectBlock2TransferWithPayload is hasDirectBlock2Transfer for a
// continuation whose continuationPayload is payload.
func (b *BlockWise[C]) hasDirectBlock2TransferWithPayload(r *pool.Message, exchangeKey blockwiseKey, payload fetchPayload) (bool, *block2Lookup, error) {
	direct := b.sendingMessagesCache.Load(exchangeKey)
	if direct == nil {
		return false, nil, nil
	}
	sending := direct.Data()
	if sending.answersAnotherRequest(r.Code()) {
		// The transfer is not the one continued, which is looked up by its
		// own request.
		return false, nil, nil
	}
	if r.Code() != codes.FETCH {
		return true, nil, nil
	}
	// The key of a FETCH continuation covers its Request-Tag list (see
	// getRequestExchangeMatchingKey), so the transfer found under it answers
	// a request with the same list; a continuation with another list, or
	// without one, is looked up in the index by requestTagScope instead.
	if sending.hasOtherPayload(payload) {
		return true, nil, errors.New("cannot identify Block2 continuation: the transfer answers another payload")
	}
	if !sending.payload.valid {
		return true, nil, nil
	}
	return true, &block2Lookup{direct: true, identity: blockProtectionIdentityFor(r), selected: sending.payload}, nil
}

// newRequestSendingKey returns the key that the response of a request handled
// as a new one is stored under: its own when the transfer that a lookup
// selected is gone, not the key of that transfer, which another may take.
func newRequestSendingKey(resolved, own blockwiseKey, lookup *block2Lookup, exists bool) blockwiseKey {
	if !exists && lookup != nil {
		return own
	}
	return resolved
}

// findBlock2TransferByPayload picks, among the transfers that a FETCH
// continuation matches, the only one answering a request with the payload of
// the continuation. A continuation without a payload picks none. The lookup
// then requires that payload of the transfer it continues.
func (b *BlockWise[C]) findBlock2TransferByPayload(lookup *block2Lookup) (blockwiseKey, bool) {
	if !lookup.isFetch || !lookup.payload.valid {
		return blockwiseKey{}, false
	}
	lookup.selected = lookup.payload
	matchingKey, matching, matches := b.findBlock2ContinuationByPayload(lookup, lookup.positions())
	return matchingKey, matches == 1 && b.confirmBlock2Continuation(matchingKey, matching, lookup)
}

// findBlock2TransferByToken selects, among the transfers that a continuation
// of a method with a body other than FETCH matches, the one stored with the
// token of the continuation. Without the options that describe the payload,
// requests that differ only in them match it all, and its token, which the
// client keeps for the transfer of its request, is left to tell them apart.
func (b *BlockWise[C]) findBlock2TransferByToken(lookup *block2Lookup, code codes.Code) (blockwiseKey, bool) {
	if !stripsRequestPayloadOptions(code) || len(lookup.token) == 0 {
		return blockwiseKey{}, false
	}
	lookup.sameToken = true
	matchingKey, matching, matches := b.findBlock2Continuation(lookup)
	if matches == 1 && b.confirmBlock2Continuation(matchingKey, matching, lookup) {
		return matchingKey, true
	}
	lookup.sameToken = false
	return blockwiseKey{}, false
}

// positions returns the index positions of the transfers that the
// continuation may select: stored responses under its request key and, for a
// FETCH, responses of a FETCH observation under its Observe-less key: a
// request for the rest of a notification carries no Observe (RFC 7959
// section 2.6).
func (l *block2Lookup) positions() []block2Position {
	positions := []block2Position{
		{matchingKey: l.requestKey, identity: l.identity, observe: true},
		{matchingKey: l.requestKey, identity: l.identity},
	}
	if l.isFetch && !l.fetchObserveKey.isZero() && l.fetchObserveKey != l.requestKey {
		positions = append(positions, block2Position{matchingKey: l.fetchObserveKey, identity: l.identity, observe: true})
	}
	return positions
}

// hasSelector reports whether the continuation accepts only the transfers of one
// block2SelectorPosition at each of its positions.
func (l *block2Lookup) hasSelector() bool {
	if l.isFetch {
		return l.tagScope != anyRequestTag
	}
	return l.sameToken
}

// isContinuableBlock2Transfer filters index candidates without taking their
// locks: a superseded transfer leaves the index right after it is marked.
func isContinuableBlock2Transfer(sending *sendingMessage) bool {
	return !sending.superseded.Load()
}

// findBlock2Continuation counts, up to two, the transfers that the
// continuation may select, and returns one of them. The index positions hold
// the matching key, identity and kind of each transfer; a continuation with a
// payload looks only at transfers answering that payload or an unknown one
// (RFC 8132 section 2), and one bound to its token or Request-Tag only at the
// transfers stored with it, however many share the position. The positions of an
// index are counted in one snapshot, so a transfer that leaves it while another
// enters is not counted twice.
func (b *BlockWise[C]) findBlock2Continuation(lookup *block2Lookup) (blockwiseKey, *sendingMessage, int) {
	positions := lookup.positions()
	if !lookup.payload.valid && lookup.hasSelector() {
		selectorPositions := make([]block2SelectorPosition, 0, len(positions))
		for _, position := range positions {
			selectorPositions = append(selectorPositions, block2SelectorPositionOf(position, lookup.isFetch, lookup.token, lookup.requestTag))
		}
		return b.block2SelectorTransfers.findAccepted(lookup.accepts, selectorPositions...)
	}
	if !lookup.payload.valid {
		return b.block2Transfers.findAccepted(lookup.accepts, positions...)
	}
	return b.findBlock2ContinuationByPayload(lookup, positions)
}

// findBlock2ContinuationByPayload is findBlock2Continuation at positions for a
// continuation with a payload. With lookup.selected, it leaves out the transfers
// answering an unknown payload.
func (b *BlockWise[C]) findBlock2ContinuationByPayload(lookup *block2Lookup, positions []block2Position) (blockwiseKey, *sendingMessage, int) {
	payloadPositions := make([]block2PayloadPosition, 0, 2*len(positions))
	for _, position := range positions {
		payloadPositions = append(payloadPositions, block2PayloadPositionOf(position, lookup.payload))
		if !lookup.selected.valid {
			payloadPositions = append(payloadPositions, block2PayloadPositionOf(position, fetchPayload{}))
		}
	}
	if !lookup.isFetch || !lookup.hasSelector() {
		return b.block2PayloadTransfers.findAccepted(lookup.accepts, payloadPositions...)
	}
	selectorPositions := make([]block2PayloadSelectorPosition, 0, len(payloadPositions))
	for _, position := range payloadPositions {
		selectorPositions = append(selectorPositions, block2PayloadSelectorPosition{
			block2PayloadPosition: position,
			selector:              block2SelectorPositionOf(position.block2Position, true, lookup.token, lookup.requestTag).selector,
		})
	}
	return b.block2PayloadSelectorTransfers.findAccepted(lookup.accepts, selectorPositions...)
}

// confirmBlock2Continuation reports whether the cache still holds the found
// transfer under matchingKey and the continuation selects it. It does not touch
// the index: the entry may already belong to a transfer that replaced it.
func (b *BlockWise[C]) confirmBlock2Continuation(matchingKey blockwiseKey, found *sendingMessage, lookup *block2Lookup) bool {
	element := b.sendingMessagesCache.Load(matchingKey)
	if element == nil || element.Data() != found {
		return false
	}
	return lookup.matches(found)
}

func (b *BlockWise[C]) prepareSendingRequest(r *pool.Message, maxSzx SZX, maxMessageSize uint32) (_ *pool.Message, err error) {
	if r.Body() == nil {
		return r, nil
	}
	payloadSize, err := r.BodySize()
	if err != nil {
		return nil, payloadSizeError(err)
	}
	if payloadSize <= maxSzx.Size() {
		return r, nil
	}

	if !isBodyMethod(r.Code()) {
		return withoutBlock1(r, payloadSize, maxSzx, maxMessageSize)
	}
	req := b.cloneMessage(r)
	defer func() {
		if err != nil {
			b.cc.ReleaseMessage(req)
		}
	}()
	payloadSizeUint32, err := math.SafeCastTo[uint32](payloadSize)
	if err != nil {
		return nil, fmt.Errorf("cannot set payload size: %w", err)
	}
	req.SetOptionUint32(message.Size1, payloadSizeUint32)
	newBufLen, err := blockBufferSize(r, maxSzx, maxMessageSize, payloadSize)
	if err != nil {
		return nil, err
	}
	// A BERT block may be as large as a message, the body may be far smaller.
	buf := make([]byte, min(newBufLen, payloadSize))
	newOff, err := r.Body().Seek(0, io.SeekStart)
	if err != nil {
		return nil, fmt.Errorf("cannot seek in payload: %w", err)
	}
	readed, err := io.ReadFull(r.Body(), buf)
	if errors.Is(err, io.ErrUnexpectedEOF) {
		if newOff+int64(readed) == payloadSize {
			err = nil
		}
	}
	if err != nil {
		return nil, fmt.Errorf("cannot read payload: %w", err)
	}
	buf = buf[:readed]
	// A BERT block may hold the whole body: M is set only when bytes remain
	// (RFC 7959 section 2.2, RFC 8323 section 6).
	more := newOff+int64(readed) < payloadSize
	block, err := EncodeBlockOption(maxSzx, 0, more)
	if err != nil {
		return nil, fmt.Errorf("cannot encode block option(%v, %v, %v) to bw request: %w", maxSzx, 0, more, err)
	}
	req.SetOptionUint32(message.Block1, block)
	req.SetBody(bytes.NewReader(buf))
	return req, nil
}

// withoutBlock1 returns r, a request of a method without a body, whose body
// of payloadSize bytes is sent as it is when it fits in one message of blocks
// of maxSZX, also one BERT message, and fails otherwise: Block1 is for
// methods with a body. Do and WriteMessage decide alike.
func withoutBlock1(r *pool.Message, payloadSize int64, maxSZX SZX, maxMessageSize uint32) (*pool.Message, error) {
	if payloadSize <= maxSZX.Size() || payloadSize <= bufferSize(maxSZX, maxMessageSize) {
		return r, nil
	}
	return nil, fmt.Errorf("unsupported command(%v)", r.Code())
}

func newWriteRequestResponse[C Client](cc C, request *pool.Message) *responsewriter.ResponseWriter[C] {
	req := cc.AcquireMessage(request.Context())
	req.SetCode(request.Code())
	req.SetToken(request.Token())
	req.ResetOptionsTo(request.Options())
	req.SetBody(request.Body())
	if request.Type() == message.Confirmable || request.Type() == message.NonConfirmable {
		req.SetType(request.Type())
	}
	return responsewriter.New(req, cc, request.Options()...)
}

// WriteMessage sends an coap message via blockwise transfer.
//
// A notification sent in blocks replaces the representation that its
// observation was transferring, so a client resuming the transfer gets blocks
// of the newer representation. To let the client detect the change, a 2.05
// notification sent in blocks carries an ETag (RFC 7959 section 2.6): one
// derived from its body when the application set none.
//
// The errors of a Q-Block2 notification are those of
// qblock.Engine.WriteNotification. One that cannot be retained within the Q-Block
// budgets returns qblock.ErrQBlockTooLarge and leaves the observation registered, so
// the client may lack the current state. The application should soon send the
// current state again, or end the observation with a non-2.xx notification,
// which carries no Observe option (RFC 7641 section 3.2).
//
// A request whose body does not fit in one block is sent in Block1 blocks,
// each after the peer acknowledged the one before, while the context of
// request is not done: once it is, no more blocks are sent. So a caller that
// cancels the context as soon as WriteMessage returns sends only the first
// block. Its transfer stays until its final response, its context is done or
// it expires; a later request under the same key, e.g. another tokenless one
// to the same peer, replaces it once its last block was sent. A late response
// to the replaced request then reaches the request that replaced it, as
// responses are matched by token (RFC 7252 section 5.3.2, RFC 7641 section
// 3.6). The body of request is read again for each block after WriteMessage
// returns, so the caller must neither change, read nor close it until the
// final response came or the context is done. The body of a response is not
// read after WriteMessage returns: when it is sent in blocks, a copy of it is
// kept for the next ones until the transfer expires. With
// block-wise, this package drives Block1: a 2.31 Continue that continues no
// upload of it is not passed on, also to an application that set Block1
// itself. A 2.xx response that acknowledges a block before the last one asks
// for the next block, as a 2.31 Continue does (RFC 7959 section 2.3), and is
// not passed on to the application.
//
// For a response, the OSCORE identity of the request it answers comes only
// from the oscore.RequestInfo in request's context. Without it the response is
// treated as unprotected, so it neither replaces nor drops a transfer of a
// protected exchange. With an error of writeMessage wrapping
// client.RequestNotSentError, the transfer of a response is withdrawn, and a
// FETCH observation that the response would have ended goes on, unless the
// error also wraps oscore.ErrOSCORERequired; only the transfer of its last
// notification is not put back. The observation goes on
// too when the blocks of the response cannot be prepared, e.g. as its body
// cannot be read: writeMessage is then not called. The transfer of a
// response written by a connection of this module, over UDP, DTLS or TCP,
// serves continuations only once the connection admitted its first block: as
// soon as it is protected or found to need no protection, before it is sent.
// One that comes before gets 4.08 Request Entity Incomplete.
// A continuation that came between the admission and such an error may have
// been served: it is a request of its own, whose response is not recalled. One
// with the token of the response is a later request with that token, so with
// OSCORE the connections of this module then refuse the response written again.
// With another writeMessage, the transfer serves continuations as soon as it is
// stored, also while writeMessage waits, e.g. for the acknowledgement of the
// first block. A transport that may refuse a response, e.g. as it requires its
// protection, must therefore do so before it calls WriteMessage: a
// continuation that comes until writeMessage refuses it would be served.
//
// An error of a response that comes before writeMessage is called, such as this
// one, wraps client.RequestNotSentError.
func (b *BlockWise[C]) WriteMessage(request *pool.Message, maxSZX SZX, maxMessageSize uint32, remoteAddr net.Addr, writeMessage func(r *pool.Message) error) error {
	replaceQBlockObservation := b.qBlockObservationReplacedBy(request, remoteAddr)
	if handled, err := b.qblock.WriteNotification(request, remoteAddr); handled {
		return err
	}
	startSendingMessageBlock, err := EncodeBlockOption(maxSZX, 0, true)
	if err != nil {
		return errStartWriting(request, fmt.Errorf("cannot encode start sending message block option(%v,%v,%v): %w", maxSZX, 0, true, err))
	}
	cleanupRequestTag, err := addBlock1RequestTagIfRequired(request, maxSZX, maxMessageSize)
	if err != nil {
		return err
	}
	defer cleanupRequestTag()
	exchangeKey, err := getExchangeKey(request.Token(), remoteAddr)
	if err != nil {
		return errStartWriting(request, fmt.Errorf("cannot get exchange key from request(%v): %w", request, err))
	}
	identity := writtenProtectionIdentity(request)
	exchangeKey = scopeExchangeKeyToIdentity(exchangeKey, identity)

	match := sendingMatch{identity: identity, local: isRequestCode(request.Code())}
	release := func() {
		// Nothing is reserved.
	}
	// refused is notSent, also when what the response ended is not put back.
	notSent, refused := true, true
	// Recorded before the registration is looked up: the notification then
	// either finds it, or is seen once it is remembered.
	notificationWritten := b.writingNotification(request, remoteAddr, identity)
	defer func() {
		b.settleEndingFetchObservation(match, notSent)
		b.settleAcceptedFetchObservation(match, refused)
		notificationWritten(refused)
	}()
	if remoteAddr != nil && !isRequestCode(request.Code()) {
		match, release, err = b.writtenResponseMatch(request, remoteAddr.String(), identity, exchangeKey, needsSendingTransfer(request, maxSZX, maxMessageSize))
		if err != nil {
			return errStartWriting(request, err)
		}
	}
	match.awaitAdmission = !isRequestCode(request.Code()) && responseadmission.Announced(request.Context())
	if !isRequestCode(request.Code()) {
		match.answered = answeredRequestOf(request, remoteAddr)
		match.bodyReused = true
	}
	w := newWriteRequestResponse(b.cc, request)
	withdraw, err := b.startSendingMessageWithdrawable(w, maxSZX, maxMessageSize, startSendingMessageBlock, exchangeKey, match)
	// The transfer is stored, or not: the reservation is released before
	// writeMessage, which may wait for the peer, e.g. for an ACK.
	release()
	if err != nil {
		// The message in w is not sent, and nothing else refers to it.
		b.cc.ReleaseMessage(w.Message())
		return errStartWriting(request, err)
	}
	first := w.Message().Context()
	finalResponseWritten := b.writingFinalResponse(request, remoteAddr, identity)
	notSent, refused = false, false
	err = writeFirstBlock(w.Message(), writeMessage, withdraw)
	var errNotSent *requestnotsent.Error
	if !isRequestCode(request.Code()) && errors.As(err, &errNotSent) {
		// With OSCORE, the connection may not have put back what the response
		// ended: later notifications would then be refused.
		refused = true
		notSent = !errors.Is(err, oscore.ErrOSCORERequired)
		if withdraw != nil {
			// The first block of the response was not sent, e.g. as OSCORE
			// refused it: a continuation must not get the rest of it.
			withdraw()
		}
		return err
	}
	// Not before this point: a final response that was not sent ends nothing. A
	// registration whose handler returned in the meantime stays pending.
	finalResponseWritten()
	replaceQBlockObservation()
	// The first block may have been sent, also when the transport did not
	// admit it itself: its continuations are served.
	_ = responseadmission.Admit(first)
	return err
}

// writeFirstBlock writes first, a message or its first block, with writeMessage.
// A request that fails is withdrawn, if withdraw is not nil: the caller of
// WriteMessage gives up on it, so its upload does not keep the token from a
// later one.
func writeFirstBlock(first *pool.Message, writeMessage func(r *pool.Message) error, withdraw func()) error {
	isRequest := isRequestCode(first.Code())
	err := writeMessage(first)
	if err != nil && isRequest && withdraw != nil {
		withdraw()
	}
	return err
}

// errStartWriting returns the error of WriteMessage for msg when its first block
// cannot be prepared: a response was then certainly not sent.
func errStartWriting(msg *pool.Message, err error) error {
	err = fmt.Errorf("cannot start writing message: %w", err)
	if isRequestCode(msg.Code()) {
		return err
	}
	return &requestnotsent.Error{Err: err}
}

// writingNotification records that msg is written with WriteMessage, when it
// is a notification, and returns the function to call once it was written, or
// not; see handlerReservations.writingNotification.
func (b *BlockWise[C]) writingNotification(msg *pool.Message, remoteAddr net.Addr, identity blockProtectionIdentity) (written func(notSent bool)) {
	if remoteAddr == nil || !isObserveResponse(msg) {
		return func(bool) {
			// Nothing is recorded.
		}
	}
	return b.handlerReservations.writingNotification(newFetchObservation(remoteAddr.String(), msg.Token(), identity), b.settleAcceptedReservation)
}

// answersNoRegistration reports whether the response with ctx answers a request
// for something else than the observation with its token that is no FETCH
// Observe registration. responseadmission.AnswersOther alone does not tell: it
// also holds for a registration that replaces an observation with its token.
func answersNoRegistration(ctx context.Context) bool {
	if !responseadmission.AnswersOther(ctx) {
		return false
	}
	request, known := observationidentity.AnsweredRequest(ctx)
	if !known || request.Code != codes.FETCH {
		return true
	}
	observe, err := request.Options.Observe()
	return err != nil || observe != 0
}

// writingFinalResponse returns a function that records that msg was written
// with WriteMessage, when it is a response that ends an observation; see
// handlerReservations.writing. One that answers a request for something else
// than the observation with its token ends none (see
// trackWrittenResponseReserving), and no registration whose handler runs.
func (b *BlockWise[C]) writingFinalResponse(msg *pool.Message, remoteAddr net.Addr, identity blockProtectionIdentity) (written func()) {
	if remoteAddr == nil || !codes.IsResponseClassCode(msg.Code()) || isObserveResponse(msg) || answersNoRegistration(msg.Context()) {
		return func() {
			// Nothing is recorded.
		}
	}
	record := b.handlerReservations.writing(newFetchObservation(remoteAddr.String(), msg.Token(), identity))
	return func() { record(writtenFinalResponse) }
}

// writtenResponseMatch returns the match to store the transfer of response,
// written with WriteMessage to endpoint, under exchangeKey; see
// trackWrittenResponseReserving. A separate response of a handler that runs
// with a reservation is stored against it: the reservation was taken so the
// response to the request is not refused once it was applied. The caller
// calls release once the transfer is stored, or not.
func (b *BlockWise[C]) writtenResponseMatch(response *pool.Message, endpoint string, identity blockProtectionIdentity, exchangeKey blockwiseKey, needsEntry bool) (match sendingMatch, release func(), err error) {
	exchange := newFetchObservation(endpoint, response.Token(), identity)
	var needsEntryUnder *blockwiseKey
	if needsEntry {
		needsEntryUnder = &exchangeKey
	}
	match, release, err = b.trackWrittenResponseReserving(response, endpoint, identity, needsEntryUnder)
	if err != nil || match.reserved {
		return match, release, err
	}
	handlerRelease, ok := b.handlerReservations.take(exchange)
	if !ok {
		return match, release, nil
	}
	match.reserved = true
	trackRelease := release
	return match, func() {
		trackRelease()
		handlerRelease()
	}, nil
}

// needsSendingTransfer reports whether msg, sent from its first block, takes
// more than one block, so its transfer is stored; see startSendingTransfer
// and createSendingMessage.
func needsSendingTransfer(msg *pool.Message, maxSZX SZX, maxMessageSize uint32) bool {
	payloadSize, err := msg.BodySize()
	if err != nil {
		// startSendingTransfer fails on it.
		return false
	}
	fits, err := fitsInOneBlock(msg, payloadSize, maxSZX, maxMessageSize)
	// startSendingTransfer fails on an error.
	return err == nil && !fits
}

// trackWrittenResponse is trackWrittenResponseReserving for a response whose
// transfer needs no entry.
func (b *BlockWise[C]) trackWrittenResponse(response *pool.Message, endpoint string, identity blockProtectionIdentity) sendingMatch {
	match, release, _ := b.trackWrittenResponseReserving(response, endpoint, identity, nil)
	release()
	b.settleEndingFetchObservation(match, false)
	return match
}

// trackWrittenResponseReserving invalidates the transfers that a response
// written outside a request handler supersedes, and returns the match to
// store its transfer under. It changes nothing and returns the error of
// responseadmission.Check when the transport would refuse the response, as
// its token belongs to a later request, and errFetchObservationEnding for a
// notification in blocks, or a final response, whose observation a final
// response being written ends. A final response that ends a FETCH observation
// and takes more than one block, whose transfer is stored under the exchange
// key exchangeKey points to, needs an entry for its transfer first; see
// forgetFetchObservationOrDrop. Without one, the observation goes on, and it
// returns ErrSendingMessagesCacheFull. The caller calls release once the
// transfer is stored, or not, and settleEndingFetchObservation once response
// was written, or not.
func (b *BlockWise[C]) trackWrittenResponseReserving(response *pool.Message, endpoint string, identity blockProtectionIdentity, exchangeKey *blockwiseKey) (match sendingMatch, release func(), err error) {
	release = func() {
		// Nothing is reserved.
	}
	if !isObserveResponse(response) && responseadmission.AnswersOther(response.Context()) {
		// It does not end the observation with its token.
		return sendingMatch{identity: identity}, release, nil
	}
	observation := newFetchObservation(endpoint, response.Token(), identity)
	if !isObserveResponse(response) {
		// A notification without Observe ends the observation (RFC 7641
		// section 3.2), with the transfer of its last notification, which
		// the response would otherwise collide with. The client retrieves
		// the rest of the response as of a notification.
		// The transfers of the observation are dropped when the response is
		// stored, in the same step, so a continuation finds either them or
		// the response.
		registered, reservation, reserved, ok, errCheck := b.forgetFetchObservationOrDrop(response.Context(), observation, exchangeKey)
		if errCheck != nil {
			return sendingMatch{}, release, errCheck
		}
		if reservation == nil {
			return sendingMatch{}, release, ErrSendingMessagesCacheFull
		}
		if ok {
			registered.endsObservation = true
			registered.supersedesObservation = true
			// Without a reservation, it only replaces a transfer under its
			// keys, or reserves an entry when that one is gone.
			registered.reserved = reserved
			return registered, reservation, nil
		}
		return sendingMatch{identity: identity}, reservation, nil
	}
	// The client retrieves the rest of the notification with Block2
	// continuations of its FETCH (RFC 7959 section 2.6), which carry no
	// payload, so the notification is stored under the match of the
	// registration, read once: its generation keeps a newer registration
	// from taking the notification. The older transfers of the observation
	// are dropped when the notification is stored, in the same step, so a
	// continuation finds either them or the notification.
	registered, ok, fetchToken, err := b.fetchObservationMatchOrDrop(response.Context(), observation)
	if err != nil && (exchangeKey != nil || !errors.Is(err, errFetchObservationEnding)) {
		return sendingMatch{}, release, err
	}
	if ok {
		registered.supersedesObservation = true
		return registered, release, nil
	}
	if fetchToken {
		// The transfer of an earlier notification shows that the token names
		// a FETCH observation whose registration was evicted, or a newer
		// registration took the token meanwhile: the notification is sent
		// without being resumable.
		return sendingMatch{identity: identity}, release, nil
	}
	// The token names no FETCH observation (RFC 7641 section 4.1), so this may
	// be a GET notification of a resource whose transfer is cached: drop those,
	// a GET continuation regenerates them.
	b.invalidateObservationTransfers(endpoint, nil, identity)
	return sendingMatch{identity: identity}, release, nil
}

// invalidateObservationTransfers invalidates the cached transfers of responses
// to GET requests of an endpoint and OSCORE identity, so that a Block2
// continuation does not combine blocks of two representations (RFC 7959
// sections 2.4 and 2.6). When matchingKey is non-nil, as for an Observe
// registration, only the transfers of that request are invalidated. When it is
// nil, as for a notification written with WriteMessage, which does not say
// which resource it belongs to, the transfers of every resource of that
// endpoint and identity are invalidated; transfers of other OSCORE identities,
// or of unprotected requests when the notification is protected and the other
// way round, are kept.
//
// The transfer of a request without a token is stored under a key derived
// from the request (scoped to its OSCORE identity), which a later request of
// the same resource maps to again, so it is dropped, also when it was
// completed through a changed token and is no longer indexed. The transfer of
// a request with a token is only unindexed: a continuation with another token
// no longer finds it, while one with the original token still does.
func (b *BlockWise[C]) invalidateObservationTransfers(endpoint string, matchingKey *blockwiseKey, identity blockProtectionIdentity) {
	var drop map[blockwiseKey]*cache.Element[*sendingMessage]
	b.sendingMessagesCache.Range(func(key blockwiseKey, element *cache.Element[*sendingMessage]) bool {
		sending := element.Data()
		// requestCode, endpoint, identity, tokenless and requestKey are set
		// before the transfer is stored, so other transfers are skipped
		// without taking their lock.
		if sending.requestCode != codes.GET || sending.endpoint != endpoint || sending.identity != identity {
			return true
		}
		if b.invalidateObservationTransfer(key, sending, matchingKey) {
			if drop == nil {
				drop = make(map[blockwiseKey]*cache.Element[*sendingMessage])
			}
			drop[key] = element
		}
		return true
	})
	for key, element := range drop {
		b.deleteSendingMessageIfCurrent(key, element)
	}
}

// invalidateObservationTransfer unindexes the transfer sending, stored under
// key, when it answers the request of matchingKey, or any request when
// matchingKey is nil; see invalidateObservationTransfers. It reports whether
// the transfer is to be dropped: a tokenless one of that request, or of any
// request, also when it is no longer indexed.
func (b *BlockWise[C]) invalidateObservationTransfer(key blockwiseKey, sending *sendingMessage, matchingKey *blockwiseKey) bool {
	sending.mutex.Lock()
	sendingMatchingKey := sending.matchingKey.Load()
	if !sendingMatchingKey.isZero() && (matchingKey == nil || sendingMatchingKey == *matchingKey) {
		sending.matchingKey.Store(blockwiseKey{})
		// Unindex before unlocking so that no lookup counts the transfer
		// once it cannot be continued.
		b.unindexBlock2Transfer(key, sending)
	}
	sending.mutex.Unlock()
	return sending.tokenless && (matchingKey == nil || sending.requestKey == *matchingKey)
}

// invalidateFetchObservationTransfers drops cached responses of the FETCH
// observation (endpoint, token and OSCORE identity) that a newer response
// supersedes, so a Block2 continuation cannot combine blocks of two
// representations (RFC 7959 §2.4, §2.6). Unrelated FETCH transfers are kept,
// and their locks are not taken. It reports whether it dropped a transfer.
func (b *BlockWise[C]) invalidateFetchObservationTransfers(endpoint string, token message.Token, identity blockProtectionIdentity) bool {
	return b.invalidateFetchObservationTransfersUpTo(newFetchObservation(endpoint, token, identity), 0)
}

// invalidateFetchObservationTransfersUpTo is invalidateFetchObservationTransfers
// keeping the transfers of a registration newer than generation; 0 drops all.
// A response of registration generation that is sent without a transfer drops
// only what it supersedes, not the transfer of a newer registration.
func (b *BlockWise[C]) invalidateFetchObservationTransfersUpTo(observation fetchObservation, generation uint64) bool {
	// Most notifications and responses belong to no FETCH observation.
	if !b.hasFetchObservationState(observation) {
		return false
	}
	b.fetchNotificationsMutex.Lock()
	dropped := b.unlinkFetchObservationTransfersUpTo(observation, generation)
	b.fetchNotificationsMutex.Unlock()
	disableFetchObservationTransfers(dropped)
	return len(dropped) > 0
}

// unlinkFetchObservationTransfers removes the transfers of the FETCH
// observation from the cache and marks them superseded, without taking their
// locks: a continuation holds the lock of its transfer while it reads the
// body, which the application provides. It runs under fetchNotificationsMutex,
// and returns the removed transfers for disableFetchObservationTransfers,
// which is called after that lock is released.
func (b *BlockWise[C]) unlinkFetchObservationTransfers(observation fetchObservation) map[blockwiseKey]*cache.Element[*sendingMessage] {
	return b.unlinkFetchObservationTransfersUpTo(observation, 0)
}

// unlinkFetchObservationTransfersUpTo is unlinkFetchObservationTransfers
// keeping the transfers of a registration newer than generation; 0 removes
// all. A transfer without a generation is removed.
func (b *BlockWise[C]) unlinkFetchObservationTransfersUpTo(observation fetchObservation, generation uint64) map[blockwiseKey]*cache.Element[*sendingMessage] {
	var drop map[blockwiseKey]*cache.Element[*sendingMessage]
	b.fetchObservationsMutex.Lock()
	for key, element := range b.fetchObservationTransfers[observation] {
		if generation != 0 && element.Data().generation > generation {
			continue
		}
		if drop == nil {
			drop = make(map[blockwiseKey]*cache.Element[*sendingMessage])
		}
		drop[key] = element
		delete(b.fetchObservationTransfers[observation], key)
	}
	if len(b.fetchObservationTransfers[observation]) == 0 {
		delete(b.fetchObservationTransfers, observation)
	}
	b.fetchObservationsMutex.Unlock()
	for key, element := range drop {
		element.Data().superseded.Store(true)
		b.deleteSendingMessageIfCurrent(key, element)
		// Unindexed also when another transfer has replaced it under key.
		b.unindexBlock2Transfer(key, element.Data())
	}
	return drop
}

// trackFetchObservationTransfer records that sending, a transfer of a FETCH
// observation, is stored under key. The caller holds fetchNotificationsMutex.
func (b *BlockWise[C]) trackFetchObservationTransfer(key blockwiseKey, element *cache.Element[*sendingMessage]) {
	observation := fetchObservationOf(element.Data())
	b.fetchObservationsMutex.Lock()
	defer b.fetchObservationsMutex.Unlock()
	if b.fetchObservationTransfers == nil {
		b.fetchObservationTransfers = make(map[fetchObservation]map[blockwiseKey]*cache.Element[*sendingMessage])
	}
	keys := b.fetchObservationTransfers[observation]
	if keys == nil {
		keys = make(map[blockwiseKey]*cache.Element[*sendingMessage])
		b.fetchObservationTransfers[observation] = keys
	}
	keys[key] = element
}

// trackStoredFetchObservationTransfer tracks element, which was stored under
// key, and reports whether the cache still holds it. The cache may drop it,
// e.g. as expired, before it is tracked: its removal then did not untrack it,
// so it is untracked here, or the entry would keep its body alive. The caller
// holds fetchNotificationsMutex.
func (b *BlockWise[C]) trackStoredFetchObservationTransfer(key blockwiseKey, element *cache.Element[*sendingMessage]) bool {
	b.trackFetchObservationTransfer(key, element)
	if current, ok := b.sendingMessagesCache.Map.Load(key); !ok || current != element {
		b.untrackFetchObservationTransfer(key, element.Data())
		return false
	}
	return true
}

// untrackFetchObservationTransfer forgets sending, a transfer removed from
// the cache under key, if it belongs to a FETCH observation.
func (b *BlockWise[C]) untrackFetchObservationTransfer(key blockwiseKey, sending *sendingMessage) {
	if !sending.observation {
		return
	}
	observation := fetchObservationOf(sending)
	b.fetchObservationsMutex.Lock()
	defer b.fetchObservationsMutex.Unlock()
	keys := b.fetchObservationTransfers[observation]
	if element, ok := keys[key]; !ok || element.Data() != sending {
		return
	}
	delete(keys, key)
	if len(keys) == 0 {
		delete(b.fetchObservationTransfers, observation)
	}
}

// fetchObservationTransfersLocked returns the stored transfers of the
// observation. The caller holds fetchNotificationsMutex, which every change of
// the stored transfers of an observation takes, apart from their removal.
func (b *BlockWise[C]) fetchObservationTransfersLocked(observation fetchObservation) []*cache.Element[*sendingMessage] {
	b.fetchObservationsMutex.Lock()
	defer b.fetchObservationsMutex.Unlock()
	transfers := make([]*cache.Element[*sendingMessage], 0, len(b.fetchObservationTransfers[observation]))
	for _, element := range b.fetchObservationTransfers[observation] {
		transfers = append(transfers, element)
	}
	return transfers
}

// hasFetchObservationState reports whether the observation is remembered, is
// being ended by a final response or has stored transfers. Ending one without
// any of these changes nothing, so most requests and responses skip the
// exclusive fetchNotificationsMutex.
func (b *BlockWise[C]) hasFetchObservationState(observation fetchObservation) bool {
	b.fetchObservationsMutex.Lock()
	defer b.fetchObservationsMutex.Unlock()
	_, registered := b.fetchObservations[observation]
	return registered || b.endingFetchObservations[observation] != nil || len(b.fetchObservationTransfers[observation]) > 0
}

// disableFetchObservationTransfers clears the matching key of transfers that
// unlinkFetchObservationTransfers removed. It waits for continuations reading
// them, so it is called without fetchNotificationsMutex.
func disableFetchObservationTransfers(dropped map[blockwiseKey]*cache.Element[*sendingMessage]) {
	for _, element := range dropped {
		sending := element.Data()
		sending.mutex.Lock()
		sending.matchingKey.Store(blockwiseKey{})
		sending.mutex.Unlock()
	}
}

// rememberFetchObservation records the match of a FETCH Observe registration,
// so its notifications can be resumed with Block2 continuations. A connection
// remembers at most maxFetchObservations registrations: a new one evicts the
// registration used least recently, which may be one that the client cancelled
// without telling the server (RFC 7641 section 3.6). The registrations that a
// final response being written ended do not count (see
// settleEndingFetchObservation). Pending registrations are limited on their
// own, so requests that the application may never accept do not evict a
// registration that it did accept.
//
// The caller holds fetchNotificationsMutex, so no notification is stored while
// the registration changes: see replaceFetchObservation.
func (b *BlockWise[C]) rememberFetchObservationLocked(observation fetchObservation, match sendingMatch) uint64 {
	b.fetchObservationsMutex.Lock()
	defer b.fetchObservationsMutex.Unlock()
	if b.fetchObservations == nil {
		b.fetchObservations = make(map[fetchObservation]fetchObservationEntry)
	}
	delete(b.endingFetchObservations, observation)
	b.removeFetchObservation(observation)
	pending := !match.pendingUntil.IsZero()
	b.makeRoomForFetchObservation(pending)
	if pending {
		b.pendingFetchObservations++
	}
	b.fetchObservationsClock++
	match.generation = b.fetchObservationsClock
	// The reservation of the registration covers only its own response: the
	// notifications written later with this match take their own.
	match.reserved = false
	b.fetchObservations[observation] = fetchObservationEntry{match: match, used: b.fetchObservationsClock}
	return match.generation
}

// makeRoomForFetchObservation evicts registrations when a new one, pending or
// not, finds the limit of its kind reached. Accepted registrations that were
// put back (see settleEndingFetchObservation) may have exceeded it, and pending
// ones that were accepted in the meantime may take the accepted ones over
// maxFetchObservations; a pending one evicts only that excess, and only once
// both limits together are reached. There are never more pending ones than
// maxPendingFetchObservations, so an accepted one is then left to evict. The
// caller holds fetchObservationsMutex.
func (b *BlockWise[C]) makeRoomForFetchObservation(pending bool) {
	for pending && b.pendingFetchObservations >= maxPendingFetchObservations {
		b.evictLeastRecentlyUsedFetchObservation(true)
	}
	for len(b.fetchObservations) >= maxFetchObservations+maxPendingFetchObservations ||
		(!pending && len(b.fetchObservations)-b.pendingFetchObservations >= maxFetchObservations) {
		b.evictLeastRecentlyUsedFetchObservation(false)
	}
}

// removeFetchObservation removes the registration of observation, and returns
// its match if it was remembered. The caller holds fetchObservationsMutex.
func (b *BlockWise[C]) removeFetchObservation(observation fetchObservation) (sendingMatch, bool) {
	entry, ok := b.fetchObservations[observation]
	if entry.pending() {
		b.pendingFetchObservations--
	}
	delete(b.fetchObservations, observation)
	return entry.match, ok
}

// isCurrentFetchObservationTransfer reports whether the registration that
// sending answers is current: for a notification, its registration is still
// remembered; for the final response that ended it, no newer registration of
// the observation is. A transfer without a generation is current. It does not
// mark the registration as used.
func (b *BlockWise[C]) isCurrentFetchObservationTransfer(sending *sendingMessage, endsObservation bool) bool {
	if sending.generation == 0 {
		return true
	}
	observation := fetchObservationOf(sending)
	b.fetchObservationsMutex.Lock()
	defer b.fetchObservationsMutex.Unlock()
	entry, ok := b.fetchObservations[observation]
	if endsObservation {
		return !ok || entry.match.generation <= sending.generation
	}
	return ok && entry.match.generation == sending.generation
}

// errFetchObservationReplaced reports that the client registered its FETCH
// observation again since the transfer of a notification was stored, which
// dropped the transfer.
var errFetchObservationReplaced = errors.New("the FETCH observation was registered again while its notification was prepared")

// admitTransfer lets continuations read sending, whose first block is about to
// be written, unless its FETCH observation was registered again since.
func (b *BlockWise[C]) admitTransfer(sending *sendingMessage) error {
	if !b.isCurrentFetchObservationTransfer(sending, true) {
		return errFetchObservationReplaced
	}
	sending.mutex.Lock()
	defer sending.mutex.Unlock()
	sending.awaitingAdmission = false
	return nil
}

// evictLeastRecentlyUsedFetchObservation drops the registration used least
// recently among the pending ones, or among the accepted ones. A pending one
// whose first notification is being written is dropped only when there is no
// other: the peer may have that notification already, as the write of a
// confirmable one lasts until its acknowledgement comes. The caller holds
// fetchObservationsMutex, and fetchNotificationsMutex too: it scans all
// registrations, which happens only when a new registration finds a limit
// reached.
func (b *BlockWise[C]) evictLeastRecentlyUsedFetchObservation(pending bool) {
	var oldest fetchObservation
	oldestUsed := uint64(0)
	oldestNotified := false
	found := false
	for observation, entry := range b.fetchObservations {
		if entry.pending() != pending {
			continue
		}
		notified := entry.acceptance != nil
		if !found || oldestNotified && !notified || oldestNotified == notified && entry.used < oldestUsed {
			oldest, oldestUsed, oldestNotified, found = observation, entry.used, notified, true
		}
	}
	if found {
		b.removeFetchObservation(oldest)
	}
}

// expirePendingFetchObservations drops the pending registrations that expired,
// for as long as more than keptPendingFetchObservations of them remain.
func (b *BlockWise[C]) expirePendingFetchObservations(now time.Time) {
	b.fetchNotificationsMutex.Lock()
	defer b.fetchNotificationsMutex.Unlock()
	b.fetchObservationsMutex.Lock()
	defer b.fetchObservationsMutex.Unlock()
	for observation, entry := range b.fetchObservations {
		if b.pendingFetchObservations <= keptPendingFetchObservations {
			return
		}
		if !entry.match.pendingUntil.IsZero() && now.After(entry.match.pendingUntil) {
			b.removeFetchObservation(observation)
		}
	}
}

// forgetFetchObservationLocked drops a FETCH Observe registration that ended
// or that a request with the same token replaced (RFC 7641 section 4.1), and
// returns its match. The caller holds fetchNotificationsMutex.
func (b *BlockWise[C]) forgetFetchObservationLocked(observation fetchObservation) (sendingMatch, bool) {
	b.fetchObservationsMutex.Lock()
	defer b.fetchObservationsMutex.Unlock()
	delete(b.endingFetchObservations, observation)
	return b.removeFetchObservation(observation)
}

// endFetchObservationLocked is forgetFetchObservationLocked for a final
// response: the match it returns has the registration as ending, until
// settleEndingFetchObservation is called.
func (b *BlockWise[C]) endFetchObservationLocked(observation fetchObservation) (sendingMatch, bool) {
	b.fetchObservationsMutex.Lock()
	defer b.fetchObservationsMutex.Unlock()
	entry, ok := b.fetchObservations[observation]
	if !ok {
		return sendingMatch{}, false
	}
	b.removeFetchObservation(observation)
	if b.endingFetchObservations == nil {
		b.endingFetchObservations = make(map[fetchObservation]*endingFetchObservation)
	}
	ending := &endingFetchObservation{observation: observation, entry: entry}
	b.endingFetchObservations[observation] = ending
	match := entry.match
	match.ending = ending
	return match, true
}

// settleEndingFetchObservation is called once the final response with match,
// for which the registration in match.ending, if any, ended, was written, or
// not. When it was not sent, the observation goes on: its registration is put
// back, so that the blocks of later notifications can be retrieved, unless a
// request with the token came meanwhile (see RequestAccepted). When
// others took its place among the pending ones meanwhile, the one used least
// recently is dropped, which may be the one put back; an accepted one evicts no
// other registration (see rememberFetchObservationLocked).
//
// The transfer of the last notification before is not put back: as with a
// notification that was not sent, a client still retrieving it gets 4.08
// Request Entity Incomplete, and the next notification can be retrieved.
func (b *BlockWise[C]) settleEndingFetchObservation(match sendingMatch, notSent bool) {
	ending := match.ending
	if ending == nil {
		return
	}
	b.fetchNotificationsMutex.Lock()
	defer b.fetchNotificationsMutex.Unlock()
	b.fetchObservationsMutex.Lock()
	defer b.fetchObservationsMutex.Unlock()
	if b.endingFetchObservations[ending.observation] != ending {
		return
	}
	delete(b.endingFetchObservations, ending.observation)
	if notSent {
		// Its notifications may have been written meanwhile.
		ending.entry.settle()
		b.fetchObservations[ending.observation] = ending.entry
		if ending.entry.pending() {
			b.pendingFetchObservations++
			if b.pendingFetchObservations > maxPendingFetchObservations {
				b.evictLeastRecentlyUsedFetchObservation(true)
			}
		}
	}
}

// RequestAccepted tells that the handler is about to get r, a request from
// remoteAddr that a transport unprotected only once block-wise reassembled it
// (OSCORE Outer Block-wise). Only then is it known which client sent it, so
// what a new request of that client ends is ended here: the response that
// WriteMessage stored with its token, the FETCH observation of its token (RFC
// 7641 section 4.1) and, for a deregistration, the Q-Block one. Handling the
// blocks did none of it, as anyone could have sent them.
//
// It returns the function to call with the code of the response that the handler
// set: a deregistration ends its observation only then, and not if the code
// refuses it (see deregistration.IsRefusal).
func (b *BlockWise[C]) RequestAccepted(r *pool.Message, remoteAddr net.Addr) (answered func(code codes.Code)) {
	answered = func(codes.Code) { /* Nothing waits for the answer. */ }
	if remoteAddr != nil && !r.HasOption(message.OSCORE) && isRequestCode(r.Code()) {
		// Whatever its Block2 option asks for: r goes to the handler and not to
		// that response, whose entry it may have reserved (see
		// reserveReplacedTransfer).
		b.removeWriteMessageTransfer(r.Token(), remoteAddr, blockwiseKey{}, blockProtectionIdentityFor(r))
	}
	// Before newestFetchObservation: a registration that is newer than what it
	// returns keeps its state.
	b.requestAccepted(r, remoteAddr)
	if remoteAddr != nil && !r.HasOption(message.OSCORE) && isInitialBlockRequest(r) {
		observation := newFetchObservation(remoteAddr.String(), r.Token(), blockProtectionIdentityFor(r))
		replaces := r.Code() == codes.GET || r.Code() == codes.FETCH
		if deregistration.IsReceivedRequest(r) {
			endQBlock := b.qblock.Deregistration(r, remoteAddr)
			generation := b.newestFetchObservation()
			answered = func(code codes.Code) {
				endQBlock(code)
				if replaces && !deregistration.IsRefusal(code) {
					b.endFetchObservationUpTo(observation, generation)
				}
			}
		} else if replaces {
			b.endFetchObservation(observation)
		}
	}
	return answered
}

// requestAccepted tells that the handler is about to get r, which came from
// remoteAddr: it was not refused, and is no continuation served from a stored
// transfer. The peer may reuse the token of a FETCH observation as soon as it
// has the final response, before the write of that response returns, e.g. as
// its ACK was lost. The token then belongs to r: the responses written with it
// are not refused with errFetchObservationEnding, and the registration is not
// put back when the final response was not sent. Handling a message calls it,
// except for a request with the OSCORE option, for which the transport calls
// RequestAccepted.
func (b *BlockWise[C]) requestAccepted(r *pool.Message, remoteAddr net.Addr) {
	if remoteAddr == nil || !isRequestCode(r.Code()) || r.HasOption(message.OSCORE) || !b.hasEndingFetchObservations() {
		return
	}
	observation := newFetchObservation(remoteAddr.String(), r.Token(), blockProtectionIdentityFor(r))
	b.fetchNotificationsMutex.Lock()
	defer b.fetchNotificationsMutex.Unlock()
	b.fetchObservationsMutex.Lock()
	defer b.fetchObservationsMutex.Unlock()
	delete(b.endingFetchObservations, observation)
}

func (b *BlockWise[C]) hasEndingFetchObservations() bool {
	b.fetchObservationsMutex.Lock()
	defer b.fetchObservationsMutex.Unlock()
	return len(b.endingFetchObservations) > 0
}

// acceptingRequests returns next, preceded by requestAccepted. A deregistration
// ends the Q-Block observation of its token once the handler has answered it,
// unless the answer refuses it.
func (b *BlockWise[C]) acceptingRequests(remoteAddr net.Addr, next func(*responsewriter.ResponseWriter[C], *pool.Message)) func(*responsewriter.ResponseWriter[C], *pool.Message) {
	return func(w *responsewriter.ResponseWriter[C], r *pool.Message) {
		b.requestAccepted(r, remoteAddr)
		answered := b.qblock.Deregistration(r, remoteAddr)
		next(w, r)
		answered(deregistration.AnswerCode(w))
	}
}

// fetchObservationLocked returns the match of the FETCH Observe registration
// of observation, if it is remembered. The caller holds
// fetchNotificationsMutex, under which registrations are remembered and
// forgotten.
func (b *BlockWise[C]) fetchObservationLocked(observation fetchObservation) (sendingMatch, bool) {
	b.fetchObservationsMutex.Lock()
	defer b.fetchObservationsMutex.Unlock()
	entry, ok := b.fetchObservations[observation]
	return entry.match, ok
}

// finalResponseProbe returns a transfer of the final response that ends the
// FETCH observation registered with match, with only the fields that
// sameFetchObservation compares, as startSendingTransfer sets them.
func finalResponseProbe(observation fetchObservation, match sendingMatch) *sendingMessage {
	return &sendingMessage{
		observation:      true,
		observationToken: observation.token,
		requestCode:      match.code,
		endpoint:         match.endpoint,
		identity:         match.identity,
	}
}

// rememberFetchObservation records a FETCH Observe registration; see
// rememberFetchObservationLocked.
func (b *BlockWise[C]) rememberFetchObservation(observation fetchObservation, match sendingMatch) {
	b.fetchNotificationsMutex.Lock()
	defer b.fetchNotificationsMutex.Unlock()
	_ = b.rememberFetchObservationLocked(observation, match)
}

// forgetFetchObservation drops a FETCH Observe registration; see
// forgetFetchObservationLocked.
func (b *BlockWise[C]) forgetFetchObservation(observation fetchObservation) (sendingMatch, bool) {
	// Most responses written outside a handler end no FETCH observation.
	if !b.hasFetchObservationState(observation) {
		return sendingMatch{}, false
	}
	b.fetchNotificationsMutex.Lock()
	defer b.fetchNotificationsMutex.Unlock()
	return b.forgetFetchObservationLocked(observation)
}

// replaceFetchObservation records a FETCH Observe registration and drops the
// transfers of the registration it replaces. Both run in one step under
// fetchNotificationsMutex, under which storeFetchNotification checks the
// registration and stores a notification: a notification of the replaced
// registration is stored before and dropped, or refused, and one of the new
// registration is stored after the transfers are dropped. Only removing the
// transfers from the cache is part of that step: waiting for a continuation
// that reads one of them happens after fetchNotificationsMutex is released, so
// a slow body does not hold up requests that look up other transfers.
func (b *BlockWise[C]) replaceFetchObservation(observation fetchObservation, match sendingMatch) uint64 {
	b.fetchNotificationsMutex.Lock()
	generation := b.rememberFetchObservationLocked(observation, match)
	dropped := b.unlinkFetchObservationTransfers(observation)
	b.fetchNotificationsMutex.Unlock()
	disableFetchObservationTransfers(dropped)
	return generation
}

// endFetchObservation forgets a FETCH Observe registration and drops its
// transfers in one step, as replaceFetchObservation does, and returns the
// match of the registration, if it was remembered.
func (b *BlockWise[C]) endFetchObservation(observation fetchObservation) (sendingMatch, bool) {
	// Every handled GET and FETCH without Observe ends the observation of its
	// token; usually there is none.
	if !b.hasFetchObservationState(observation) {
		return sendingMatch{}, false
	}
	b.fetchNotificationsMutex.Lock()
	match, ok := b.forgetFetchObservationLocked(observation)
	dropped := b.unlinkFetchObservationTransfers(observation)
	b.fetchNotificationsMutex.Unlock()
	disableFetchObservationTransfers(dropped)
	return match, ok
}

// endFetchObservationUpTo is endFetchObservation that keeps a registration newer
// than generation, and its transfers.
func (b *BlockWise[C]) endFetchObservationUpTo(observation fetchObservation, generation uint64) {
	if generation == 0 || !b.hasFetchObservationState(observation) {
		return
	}
	b.fetchNotificationsMutex.Lock()
	b.forgetFetchObservationUpToLocked(observation, generation)
	dropped := b.unlinkFetchObservationTransfersUpTo(observation, generation)
	b.fetchNotificationsMutex.Unlock()
	disableFetchObservationTransfers(dropped)
}

// forgetFetchObservationUpToLocked is forgetFetchObservationLocked that keeps a
// registration newer than generation. The caller holds fetchNotificationsMutex.
func (b *BlockWise[C]) forgetFetchObservationUpToLocked(observation fetchObservation, generation uint64) {
	b.fetchObservationsMutex.Lock()
	defer b.fetchObservationsMutex.Unlock()
	if ending := b.endingFetchObservations[observation]; ending != nil && ending.entry.match.generation <= generation {
		delete(b.endingFetchObservations, observation)
	}
	if entry, ok := b.fetchObservations[observation]; ok && entry.match.generation <= generation {
		b.removeFetchObservation(observation)
	}
}

// newestFetchObservation returns a generation that those of all registrations
// made so far do not exceed, while that of each later one does; 0 if none was
// made.
func (b *BlockWise[C]) newestFetchObservation() uint64 {
	b.fetchObservationsMutex.Lock()
	defer b.fetchObservationsMutex.Unlock()
	return b.fetchObservationsClock
}

// fetchObservationMatch returns the match of a FETCH Observe registration for
// a notification, and marks the registration as used and as accepted.
func (b *BlockWise[C]) fetchObservationMatch(observation fetchObservation) (sendingMatch, bool) {
	match, ok, _ := b.fetchObservationMatchOrEnding(observation)
	return match, ok
}

// fetchObservationMatchOrEnding is fetchObservationMatch that also reports
// whether, instead, a final response being written ended the registration.
func (b *BlockWise[C]) fetchObservationMatchOrEnding(observation fetchObservation) (match sendingMatch, ok, ending bool) {
	b.fetchObservationsMutex.Lock()
	defer b.fetchObservationsMutex.Unlock()
	entry, ok := b.fetchObservations[observation]
	if !ok {
		return sendingMatch{}, false, b.endingFetchObservations[observation] != nil
	}
	b.fetchObservationsClock++
	entry.used = b.fetchObservationsClock
	if pendingUntil := entry.match.pendingUntil; !pendingUntil.IsZero() {
		entry.match.pendingUntil = time.Time{}
		entry.acceptance = &fetchObservationAcceptance{observation: observation, pendingUntil: pendingUntil}
	}
	b.fetchObservations[observation] = entry
	match = entry.match
	if entry.acceptance != nil {
		entry.acceptance.writing++
		match.acceptance = entry.acceptance
	}
	return match, true, false
}

// settleAcceptedFetchObservation is called once the notification with match was
// written, or not, when its registration was accepted only for notifications
// being written; see fetchObservationAcceptance. Once one was sent, the
// registration stays accepted. When none was, it is pending again with the
// deadline it had. It counts as a pending one until then, so a notification
// that is not sent takes no room of the accepted ones.
func (b *BlockWise[C]) settleAcceptedFetchObservation(match sendingMatch, notSent bool) {
	acceptance := match.acceptance
	if acceptance == nil {
		return
	}
	b.fetchObservationsMutex.Lock()
	defer b.fetchObservationsMutex.Unlock()
	acceptance.writing--
	acceptance.sent = acceptance.sent || !notSent
	entry, ok := b.fetchObservations[acceptance.observation]
	if !ok || entry.acceptance != acceptance {
		return
	}
	entry.settle()
	b.fetchObservations[acceptance.observation] = entry
	if !entry.pending() {
		b.pendingFetchObservations--
	}
}

// settleAcceptedReservation settles the registration of reservation, if it was
// accepted for notifications that were still being written when its handler
// returned: once one of them was sent, or none was (see
// settleAcceptedFetchObservation).
func (b *BlockWise[C]) settleAcceptedReservation(reservation *handlerReservation) {
	for reservation.sent.Load() || reservation.notifications.Load() == 0 {
		acceptance := reservation.acceptance.Swap(nil)
		if acceptance == nil {
			return
		}
		// Another notification may have been recorded before the acceptance
		// was, so it is checked again.
		sent := reservation.sent.Load()
		if sent || reservation.notifications.Load() == 0 {
			b.settleAcceptedFetchObservation(sendingMatch{acceptance: acceptance}, !sent)
			return
		}
		reservation.acceptance.Store(acceptance)
	}
}

// errFetchObservationEnding reports that a notification or final response was
// not sent as another final response being written ends its FETCH observation:
// its blocks could not be retrieved, or it would replace those of the other
// one. The observation goes on when that response is not sent. The
// transport may take it as going on before its registration is put back, so
// that it would send the message.
var errFetchObservationEnding = &requestnotsent.Error{Err: errors.New("a final response that ends the FETCH observation is being written")}

// isEndingFetchObservationLocked reports whether a final response being
// written ended the registration of observation. The caller holds
// fetchNotificationsMutex.
func (b *BlockWise[C]) isEndingFetchObservationLocked(observation fetchObservation) bool {
	b.fetchObservationsMutex.Lock()
	defer b.fetchObservationsMutex.Unlock()
	return b.endingFetchObservations[observation] != nil
}

// fetchObservationMatchOrDrop returns the match of the FETCH Observe
// registration of observation, as fetchObservationMatch. Without one, the
// transfers of the observation belong to no remembered registration, so it
// drops them. It reports whether the token names a FETCH observation without
// returning its match: it dropped a transfer, or a registration was made
// after the first lookup. The second check and the drop are one step under
// fetchNotificationsMutex, under which a registration is remembered and its
// transfers are stored, so a notification of an older registration does not
// drop the transfer of the newer one (RFC 7641 section 4.1). Nor is it stored
// as a notification of the newer registration, which may have another
// payload: it answers the registration that the first lookup missed.
//
// ctx is that of the notification: once the registration was looked up, and
// before anything is dropped, responseadmission.Check tells whether the
// transport still takes the notification for it. While a final response being
// written ends the registration, nothing is dropped, as the client retrieves
// the rest of that response, and the error is errFetchObservationEnding.
func (b *BlockWise[C]) fetchObservationMatchOrDrop(ctx context.Context, observation fetchObservation) (match sendingMatch, ok, fetchToken bool, err error) {
	// Most notifications belong to a remembered registration or to none, and
	// are matched without fetchNotificationsMutex.
	match, ok, ending := b.fetchObservationMatchOrEnding(observation)
	if ok {
		err := responseadmission.Check(ctx)
		if err != nil {
			b.settleAcceptedFetchObservation(match, true)
		}
		return match, true, false, err
	}
	if afterFetchObservationMiss != nil {
		afterFetchObservationMiss()
	}
	if !b.hasFetchObservationState(observation) {
		return sendingMatch{}, false, false, nil
	}
	b.fetchNotificationsMutex.Lock()
	if err := responseadmission.Check(ctx); err != nil {
		b.fetchNotificationsMutex.Unlock()
		return sendingMatch{}, false, false, err
	}
	// Not marked as used: the notification does not belong to it.
	b.fetchObservationsMutex.Lock()
	_, newer := b.fetchObservations[observation]
	// Also when the registration was put back since the lookup.
	ending = ending || b.endingFetchObservations[observation] != nil
	b.fetchObservationsMutex.Unlock()
	if ending {
		b.fetchNotificationsMutex.Unlock()
		return sendingMatch{}, false, true, errFetchObservationEnding
	}
	var dropped map[blockwiseKey]*cache.Element[*sendingMessage]
	if !newer {
		dropped = b.unlinkFetchObservationTransfers(observation)
	}
	b.fetchNotificationsMutex.Unlock()
	disableFetchObservationTransfers(dropped)
	return sendingMatch{}, false, newer || len(dropped) > 0, nil
}

// afterFetchNotificationReservation, set only by tests, runs after a FETCH
// notification decided whether it needs a reservation, before it is stored.
var afterFetchNotificationReservation func()

// afterFetchObservationMiss, set only by tests, runs after a lookup of a
// notification written outside a handler found no FETCH registration, before
// the registration is checked again under fetchNotificationsMutex.
var afterFetchObservationMiss func()

// forgetFetchObservationOrDrop forgets the FETCH Observe registration of
// observation and returns its match, for a final response that ends it (RFC
// 7641 section 3.2); its transfers are dropped when the response is stored.
// Without a registration it drops the transfers of the observation. Both
// happen in one step under fetchNotificationsMutex, so a registration made
// meanwhile is neither forgotten nor loses its transfers. When the response
// takes more than one block, exchangeKey points to the key of its transfer:
// the registration is then forgotten only once the transfer has an entry. An
// entry is reserved, and reserved reports it; when none is free, the
// registration is forgotten only when the keys of the transfer hold an
// expired transfer or one of the observation, which it replaces in one step
// (see storeFetchNotificationOrReserveLocked), and release is nil otherwise.
// Should the transfer it replaces be removed before, e.g. as it completes or
// expires, the response then needs an entry that may not be free: it is not
// sent. The caller calls release once the transfer is stored, or not, and
// settleEndingFetchObservation once the response was written, or not. In the
// same step, before anything changes, responseadmission.Check tells whether
// the transport still takes the response, whose context is ctx, for the
// registration; err is its error, or errFetchObservationEnding while another
// final response being written ends the observation.
func (b *BlockWise[C]) forgetFetchObservationOrDrop(ctx context.Context, observation fetchObservation, exchangeKey *blockwiseKey) (match sendingMatch, release func(), reserved, ok bool, err error) {
	release = func() {
		// Nothing is reserved.
	}
	// Most responses written outside a handler end no FETCH observation.
	// A registration remembered right after this check does not need the
	// lock: the response is then stored as a plain transfer under the key of
	// its token, without a matching key, so it is not indexed. A FETCH
	// continuation is looked up under a key derived from its request (see
	// getMessageExchangeKeyWithKeys) or through the index, so it never selects that
	// response, and the transfers of the registration stay reachable.
	if !b.hasFetchObservationState(observation) {
		return sendingMatch{}, release, false, false, nil
	}
	b.fetchNotificationsMutex.Lock()
	if err := responseadmission.Check(ctx); err != nil {
		b.fetchNotificationsMutex.Unlock()
		return sendingMatch{}, release, false, false, err
	}
	if b.isEndingFetchObservationLocked(observation) {
		b.fetchNotificationsMutex.Unlock()
		return sendingMatch{}, release, false, false, errFetchObservationEnding
	}
	if registration, registered := b.fetchObservationLocked(observation); registered && exchangeKey != nil {
		if reservation, taken := b.reserveSendingTransfer(); taken {
			release, reserved = reservation, true
		} else if b.fetchNotificationNeedsNewEntry([2]blockwiseKey{*exchangeKey, notificationExchangeKey(*exchangeKey)}, finalResponseProbe(observation, registration), time.Now()) {
			b.fetchNotificationsMutex.Unlock()
			return sendingMatch{}, nil, false, false, nil
		}
	}
	match, ok = b.endFetchObservationLocked(observation)
	var dropped map[blockwiseKey]*cache.Element[*sendingMessage]
	if !ok {
		dropped = b.unlinkFetchObservationTransfers(observation)
	}
	b.fetchNotificationsMutex.Unlock()
	disableFetchObservationTransfers(dropped)
	return match, release, reserved, ok, nil
}

// notificationExchangeKey returns the key under which a FETCH notification is
// stored when its own key holds a request or a transfer of another observation
// with the same token. A continuation with a new token finds it by its match.
func notificationExchangeKey(exchangeKey blockwiseKey) blockwiseKey {
	return exchangeKeyDigest("fetch-notification", exchangeKey[:])
}

// sameFetchObservation reports whether two transfers send responses of the
// same FETCH observation. It reads only fields set before a transfer is stored;
// a request belongs to no observation.
func sameFetchObservation(a, b *sendingMessage) bool {
	return a.observation && b.observation &&
		a.observationToken == b.observationToken && a.requestCode == b.requestCode &&
		a.endpoint == b.endpoint && a.identity == b.identity
}

// storeFetchNotification stores the transfer of a FETCH Observe response, so
// the client can retrieve the rest with Block2 continuations (RFC 7959 section
// 2.6). It replaces a transfer of the same observation, such as one of a
// notification sent concurrently, so the client never gets blocks of an older
// representation. When the key holds anything else, such as a local request
// with the same token, the transfer is stored under notificationExchangeKey.
// A transfer of the same observation under the other key is removed, so a
// continuation with a new token matches only one. An expired entry is
// replaced.
//
// The transfer of a registration of generation g (sendingMessage.generation;
// 0 skips the checks) is not stored when it would answer a registration that
// is no longer current: a notification is stored only while registration g is
// remembered, e.g. not after a final response ended it while the notification
// was prepared, and the final response that ended registration g
// (endsObservation) only while no newer registration of the observation is
// remembered. Neither replaces the transfer of a newer registration. The
// registration changes and invalidates the transfers of the observation in one
// step under fetchNotificationsMutex, as the check and the store are here. It
// reports whether the transfer was stored.
func (b *BlockWise[C]) storeFetchNotification(exchangeKey blockwiseKey, element *cache.Element[*sendingMessage], endsObservation bool) bool {
	stored, _ := b.storeFetchNotificationFor(exchangeKey, element, sendingMatch{endsObservation: endsObservation})
	return stored
}

// storeFetchNotificationFor is storeFetchNotification for a response written
// with match. When match supersedes the observation, the older transfers of
// the observation are dropped in the same step. Unless match is reserved, a
// transfer that needs a new entry is stored within the limit of
// SetSendingMessagesCacheMaxEntries; it returns ErrSendingMessagesCacheFull
// when the transfer is not stored only because no entry is free, and
// errFetchObservationEnding for a notification written with WriteMessage when a
// final response being written has ended the observation since the match was
// read.
func (b *BlockWise[C]) storeFetchNotificationFor(exchangeKey blockwiseKey, element *cache.Element[*sendingMessage], match sendingMatch) (bool, error) {
	b.fetchNotificationsMutex.Lock()
	notification := match.supersedesObservation && !match.endsObservation
	if notification && b.isEndingFetchObservationLocked(fetchObservationOf(element.Data())) {
		b.fetchNotificationsMutex.Unlock()
		return false, errFetchObservationEnding
	}
	stored, full, dropped := b.storeFetchNotificationLocked(exchangeKey, element, match)
	b.fetchNotificationsMutex.Unlock()
	disableFetchObservationTransfers(dropped)
	if full {
		return false, ErrSendingMessagesCacheFull
	}
	return stored, nil
}

// storeFetchNotificationLocked is storeFetchNotificationFor under
// fetchNotificationsMutex. full reports that the transfer is not stored only
// because no entry is free. It returns the transfers it dropped for
// disableFetchObservationTransfers.
func (b *BlockWise[C]) storeFetchNotificationLocked(exchangeKey blockwiseKey, element *cache.Element[*sendingMessage], match sendingMatch) (stored, full bool, dropped map[blockwiseKey]*cache.Element[*sendingMessage]) {
	keys := [2]blockwiseKey{exchangeKey, notificationExchangeKey(exchangeKey)}
	now := time.Now()
	sending := element.Data()
	if !b.isCurrentFetchObservationTransfer(sending, match.endsObservation) {
		return false, false, nil
	}
	observation := fetchObservationOf(sending)
	if b.hasNewerFetchObservationTransferLocked(observation, sending, now) {
		return false, false, nil
	}
	release, covered, ok := b.reserveFetchNotificationEntryLocked(keys, sending, now, match.reserved)
	if !ok {
		// Nothing is dropped: the client may still retrieve the transfers of
		// the observation, as the notification is not sent.
		return false, true, nil
	}
	// The reservation is released once the transfer is stored, or not: it
	// then counts as a used entry.
	defer func() { release() }()
	if afterFetchNotificationReservation != nil {
		afterFetchNotificationReservation()
	}
	if element.IsExpired(now) {
		// A notification whose transfer expired before it is stored, e.g. as
		// its context deadline passed, is not stored: the caller releases it.
		// It still supersedes the older transfers: its first block is sent,
		// so a continuation must not get a later block of the representation
		// it replaces (RFC 7959 section 2.6).
		if match.supersedesObservation {
			dropped = b.unlinkFetchObservationTransfers(observation)
		}
		return false, false, dropped
	}
	// Without an entry of its own, the transfer only replaces one under keys,
	// in one step, as the one it replaces may be removed meanwhile, e.g. as it
	// expires or completes, without fetchNotificationsMutex: storing it under
	// a key freed so would take an entry that another store counts on.
	key, stored, retryRelease, ok := b.storeFetchNotificationOrReserveLocked(keys, element, now, covered)
	defer retryRelease()
	if !ok {
		return false, true, nil
	}
	if match.supersedesObservation {
		// Dropped once the transfer is stored, so the entries they free are
		// not counted on before; the transfer is not tracked yet, so it is
		// kept. Lookups hold fetchNotificationsMutex for reading, so they see
		// the index without the replaced transfers and with this one at once.
		dropped = b.unlinkFetchObservationTransfers(observation)
	}
	if !stored {
		return false, false, dropped
	}
	if !b.trackStoredFetchObservationTransfer(key, element) {
		// It expired just after it was stored and was removed. It was
		// published, so a continuation may have loaded it before it expired
		// and still read its message, which is not released.
		return true, false, dropped
	}
	// The transfer is not published to other stores' lookups before it is
	// indexed, so its position is read without its lock.
	if position := block2PositionOf(sending); !position.matchingKey.isZero() {
		b.indexBlock2Transfer(key, sending, position)
	}
	return true, false, dropped
}

// hasNewerFetchObservationTransferLocked reports whether observation has a
// transfer of a registration newer than the one sending answers, which is
// current, so sending is not stored. An expired one is free, as for
// LoadOrStore. The caller holds fetchNotificationsMutex.
func (b *BlockWise[C]) hasNewerFetchObservationTransferLocked(observation fetchObservation, sending *sendingMessage, now time.Time) bool {
	if sending.generation == 0 {
		return false
	}
	for _, current := range b.fetchObservationTransfersLocked(observation) {
		if !current.IsExpired(now) && current.Data().generation > sending.generation {
			return true
		}
	}
	return false
}

// storeFetchNotificationOrReserveLocked is storeFetchNotificationUnderKeysLocked
// with mayTakeFree set to covered. When the transfer is not covered and the
// one it was to replace was removed meanwhile, it reserves an entry and stores
// it again; ok is false when none is free. The caller calls release once the
// transfer is stored, or not.
func (b *BlockWise[C]) storeFetchNotificationOrReserveLocked(keys [2]blockwiseKey, element *cache.Element[*sendingMessage], now time.Time, covered bool) (key blockwiseKey, stored bool, release func(), ok bool) {
	release = func() {
		// Nothing is reserved.
	}
	key, stored = b.storeFetchNotificationUnderKeysLocked(keys, element, now, covered)
	if stored || covered || !b.fetchNotificationNeedsNewEntry(keys, element.Data(), now) {
		return key, stored, release, true
	}
	reservation, reserved := b.reserveSendingTransfer()
	if !reserved {
		return blockwiseKey{}, false, release, false
	}
	key, stored = b.storeFetchNotificationUnderKeysLocked(keys, element, now, true)
	return key, stored, reservation, true
}

// storeFetchNotificationUnderKeysLocked stores element under the first of keys
// that fetchNotificationMayTake, and drops a transfer of its observation under
// the other one; unless mayTakeFree, it takes only a key that holds a
// transfer, which it replaces in one step, so it takes no new entry. It
// returns the key it stored element under. The caller holds
// fetchNotificationsMutex.
func (b *BlockWise[C]) storeFetchNotificationUnderKeysLocked(keys [2]blockwiseKey, element *cache.Element[*sendingMessage], now time.Time, mayTakeFree bool) (blockwiseKey, bool) {
	for i, key := range keys {
		if !b.replaceFetchNotificationLocked(key, element, now, mayTakeFree) {
			continue
		}
		b.dropFetchNotificationLocked(keys[1-i], element.Data())
		return key, true
	}
	return blockwiseKey{}, false
}

// reserveFetchNotificationEntryLocked reserves an entry for the transfer of
// sending, to be stored under keys, when it needs a new one: neither key holds
// an expired transfer or one of its observation, which it would replace, and
// one is free. A transfer that is reserved already, or that replaces one,
// needs none. The reservation is taken as by reserveSendingTransfer, so the
// notification, stored without the limit, never takes an entry that another
// store or reservation counts on. It reports false when no entry is free. It
// is called before the transfers of the observation are dropped: dropping
// them frees no entry under keys, and they are kept when the notification is
// refused. A notification that would replace transfers of its observation
// under other keys only is still refused when no entry is free, although the
// total would not grow: it is stored before they are dropped, and they stay
// retrievable when it is refused. covered reports that the transfer may take
// a new entry: it is reserved, or the cache has no limit; otherwise it may
// only replace a transfer, see storeFetchNotificationUnderKeysLocked. The
// caller holds fetchNotificationsMutex and calls release once the transfer is
// stored or not.
func (b *BlockWise[C]) reserveFetchNotificationEntryLocked(keys [2]blockwiseKey, sending *sendingMessage, now time.Time, reserved bool) (release func(), covered, ok bool) {
	release = func() {
		// Nothing is reserved.
	}
	if reserved || b.sendingMessagesCacheMaxEntries.Load() <= 0 {
		return release, true, true
	}
	if !b.fetchNotificationNeedsNewEntry(keys, sending, now) {
		if !b.fetchNotificationTakesFreeKey(keys, sending, now) {
			return release, false, true
		}
		// It would take the free first key and drop the transfer of its
		// observation under the other one. That takes an entry until then,
		// so it does with a reservation; without one, it replaces that
		// transfer under the other key instead.
		if reservation, reserved := b.reserveSendingTransfer(); reserved {
			return reservation, true, true
		}
		return release, false, true
	}
	release, ok = b.reserveSendingTransfer()
	return release, ok, ok
}

// fetchNotificationTakesFreeKey reports whether the first of keys that
// fetchNotificationMayTake for the transfer of sending is free.
func (b *BlockWise[C]) fetchNotificationTakesFreeKey(keys [2]blockwiseKey, sending *sendingMessage, now time.Time) bool {
	for _, key := range keys {
		current, loaded := b.sendingMessagesCache.Map.Load(key)
		if fetchNotificationMayTake(current, loaded, sending, now) {
			return !loaded
		}
	}
	return false
}

// fetchNotificationNeedsNewEntry reports whether the transfer of sending
// takes a new entry when storeFetchNotificationLocked stores it under keys: it
// takes the first key that fetchNotificationMayTake, as
// replaceFetchNotificationLocked does, and then drops a transfer of its
// observation under the other key. So it takes a new entry when that key is
// free and the other one holds no transfer of its observation; an expired
// transfer of anything else under the other key stays until it is reclaimed.
// When no key may be taken, the transfer is not stored at all.
func (b *BlockWise[C]) fetchNotificationNeedsNewEntry(keys [2]blockwiseKey, sending *sendingMessage, now time.Time) bool {
	for i, key := range keys {
		current, loaded := b.sendingMessagesCache.Map.Load(key)
		if !fetchNotificationMayTake(current, loaded, sending, now) {
			continue
		}
		if loaded {
			// It replaces the transfer under key.
			return false
		}
		other, ok := b.sendingMessagesCache.Map.Load(keys[1-i])
		return !ok || !sameFetchObservation(other.Data(), sending)
	}
	return false
}

// fetchNotificationMayTake reports whether the transfer of sending may be
// stored under a key that holds current, if loaded: when the key is free, or
// holds an expired transfer, or one of the observation of sending, which it
// replaces.
func fetchNotificationMayTake(current *cache.Element[*sendingMessage], loaded bool, sending *sendingMessage, now time.Time) bool {
	return !loaded || current.IsExpired(now) || sameFetchObservation(current.Data(), sending)
}

// replaceFetchNotificationLocked stores element under key when the key is
// free, expired or holds a transfer of the same observation, which it
// unindexes. The caller holds fetchNotificationsMutex.
func (b *BlockWise[C]) replaceFetchNotificationLocked(key blockwiseKey, element *cache.Element[*sendingMessage], now time.Time, mayTakeFree bool) bool {
	stored := false
	var replaced *cache.Element[*sendingMessage]
	b.sendingMessagesCache.ReplaceWithFunc(key, func(current *cache.Element[*sendingMessage], loaded bool) (*cache.Element[*sendingMessage], bool) {
		// An expired entry is free, as for LoadOrStore.
		if !fetchNotificationMayTake(current, loaded, element.Data(), now) || (!loaded && !mayTakeFree) {
			return current, !loaded
		}
		stored = true
		if loaded {
			replaced = current
		}
		return element, false
	})
	if replaced != nil {
		b.forgetSendingMessage(key, replaced.Data())
	}
	return stored
}

// dropFetchNotificationLocked removes and unindexes the transfer under key if
// it belongs to the FETCH observation of sending. The caller holds
// fetchNotificationsMutex.
func (b *BlockWise[C]) dropFetchNotificationLocked(key blockwiseKey, sending *sendingMessage) {
	var deleted *cache.Element[*sendingMessage]
	b.sendingMessagesCache.ReplaceWithFunc(key, func(current *cache.Element[*sendingMessage], loaded bool) (*cache.Element[*sendingMessage], bool) {
		if loaded && sameFetchObservation(current.Data(), sending) {
			deleted = current
			return current, true
		}
		return current, !loaded
	})
	if deleted != nil {
		b.forgetSendingMessage(key, deleted.Data())
	}
}

// newFetchNotificationElement returns the cache element of a FETCH
// notification, which storeFetchNotification stores under exchangeKey or
// notificationExchangeKey(exchangeKey); its expiration unindexes it from both.
func (b *BlockWise[C]) newFetchNotificationElement(exchangeKey blockwiseKey, sending *sendingMessage, expire time.Time) *cache.Element[*sendingMessage] {
	notificationKey := notificationExchangeKey(exchangeKey)
	return cache.NewElement(sending, expire, func(d *sendingMessage) {
		b.forgetSendingMessage(exchangeKey, d)
		b.forgetSendingMessage(notificationKey, d)
	})
}

func fitSZX(r *pool.Message, blockType message.OptionID, maxSZX SZX) SZX {
	block, err := r.GetOptionUint32(blockType)
	if err != nil {
		return maxSZX
	}

	szx, _, _, err := DecodeBlockOption(block)
	if err != nil {
		return maxSZX
	}

	if maxSZX > szx {
		return szx
	}
	return maxSZX
}

func (b *BlockWise[C]) sendEntityIncomplete(w *responsewriter.ResponseWriter[C], token message.Token) {
	b.sendErrorCode(w, token, codes.RequestEntityIncomplete)
}

// sendErrorCode responds with code and no payload.
func (b *BlockWise[C]) sendErrorCode(w *responsewriter.ResponseWriter[C], token message.Token, code codes.Code) {
	sendMessage := b.cc.AcquireMessage(w.Message().Context())
	sendMessage.SetCode(code)
	sendMessage.SetToken(token)
	sendMessage.SetType(message.NonConfirmable)
	w.SetMessage(sendMessage)
}

func (b *BlockWise[C]) sendServiceUnavailable(w *responsewriter.ResponseWriter[C], token message.Token) {
	blocks.SendServiceUnavailable(b.cc, w, token)
}

// receivedBlockRetryAfter is the Max-Age, in seconds, of the 5.03 response to
// a block that stopped waiting for its transfer.
const receivedBlockRetryAfter = 1

func (b *BlockWise[C]) sendServiceUnavailableRetryAfter(w *responsewriter.ResponseWriter[C], token message.Token, maxAge uint32) {
	b.sendServiceUnavailable(w, token)
	w.Message().SetOptionUint32(message.MaxAge, maxAge)
}

// sendEntityTooLarge responds with 4.13 and the size limit in Size1 (RFC 7959
// §4): the smaller of the limits the request is subject to. The reassembled
// payload limit applies to a request without OSCORE only if it is not limited
// to OSCORE.
func (b *BlockWise[C]) sendEntityTooLarge(w *responsewriter.ResponseWriter[C], token message.Token, hasOSCORE bool) {
	limit := b.maxReceiveBodySize
	reassembledLimit := b.maxReassembledPayloadSize
	if b.maxReassembledPayloadSizeOSCORE && !hasOSCORE {
		reassembledLimit = 0
	}
	if limit <= 0 || (reassembledLimit > 0 && reassembledLimit < limit) {
		limit = reassembledLimit
	}
	blocks.SendEntityTooLarge(b.cc, w, token, limit)
}

func wantsToBeReceived(r *pool.Message) bool {
	hasBlock1 := r.HasOption(message.Block1)
	hasBlock2 := r.HasOption(message.Block2)
	if hasBlock1 && isBodyMethod(r.Code()) {
		// r contains payload which we received
		return true
	}
	if hasBlock2 && isRequestCode(r.Code()) {
		// r is command to get next block
		return false
	}
	if r.Code() == codes.Continue {
		return false
	}
	return true
}

// getSendingMessageCode reports the stored response of a transfer that identity
// may continue. A request authenticated under another OSCORE identity, or none,
// must not resume it, so its continuation regenerates the representation
// (RFC 7959 section 2.4) instead of reading the stored body.
// getSendingMessageCode returns the code of the transfer stored under exchangeKey
// that a message of identity may continue. A request of method continues only
// a transfer answering a request of that method: a transfer of another method
// with the same token, e.g. a FETCH notification stored under its token for a
// GET, is treated as missing, so the request is handled as a new one. method
// is codes.Empty for responses.
func (b *BlockWise[C]) getSendingMessageCode(exchangeKey blockwiseKey, identity blockProtectionIdentity, method codes.Code) (codes.Code, bool) {
	_, code, ok := b.findSendingTransfer(exchangeKey, identity, method)
	return code, ok
}

// findSendingTransfer is getSendingMessageCode, and also returns the transfer
// whose code it reports. A continuation reads that transfer, so one stored
// under the same key after it was found is not read in its place, except a
// newer notification of the same FETCH observation (see
// selectedTransfer.replacedBy).
func (b *BlockWise[C]) findSendingTransfer(exchangeKey blockwiseKey, identity blockProtectionIdentity, method codes.Code) (*sendingMessage, codes.Code, bool) {
	v := b.sendingMessagesCache.Load(exchangeKey)
	if v == nil {
		return nil, codes.Empty, false
	}
	sending := v.Data()
	if sending.answersAnotherRequest(method) {
		return nil, codes.Empty, false
	}
	sending.mutex.Lock()
	defer sending.mutex.Unlock()
	if sending.Message == nil || sending.identity != identity {
		return nil, codes.Empty, false
	}
	return sending, sending.Code(), true
}

// receivedMessageSnapshot preserves metadata needed after next may transfer ownership.
type receivedMessageSnapshot struct {
	code        codes.Code
	typ         message.Type
	messageID   int32
	token       message.Token
	options     message.Options
	hasBlock1   bool
	hasBlock2   bool
	block1      uint32
	block1Valid bool
	payload     fetchPayload
}

type incomingMessageContext[C Client] struct {
	maxSZX             SZX
	maxMessageSize     uint32
	remoteAddr         net.Addr
	exchangeKey        blockwiseKey
	sendingExchangeKey blockwiseKey
	lookup             *block2Lookup
	// ownSendingExchangeKey is the key of the request's own transfer, which
	// differs from sendingExchangeKey when a lookup selected another one.
	ownSendingExchangeKey blockwiseKey
	// found is the transfer that was matched under sendingExchangeKey, when
	// one was: a continuation reads it and not another one stored under the
	// same key since.
	found *sendingMessage
	// requestKeys computes the keys of the request; handleReceivedMessage
	// fills it when it is not valid.
	requestKeys      requestKeys
	identity         blockProtectionIdentity
	next             func(w *responsewriter.ResponseWriter[C], r *pool.Message)
	unpairedResponse func(w *responsewriter.ResponseWriter[C], r *pool.Message)
}

type incomingExchangeKeys struct {
	exchange        blockwiseKey
	sendingExchange blockwiseKey
	// lookup selected the transfer under sendingExchange, if a lookup did.
	lookup *block2Lookup
	// ownSendingExchange is the key of the request's own transfer.
	ownSendingExchange blockwiseKey
	// found is the transfer matched under sendingExchange, if one was.
	found   *sendingMessage
	request requestKeys
}

func newIncomingMessageContext[C Client](
	maxSZX SZX,
	maxMessageSize uint32,
	remoteAddr net.Addr,
	keys incomingExchangeKeys,
	identity blockProtectionIdentity,
	next, unpairedResponse func(w *responsewriter.ResponseWriter[C], r *pool.Message),
) incomingMessageContext[C] {
	return incomingMessageContext[C]{
		maxSZX:                maxSZX,
		maxMessageSize:        maxMessageSize,
		remoteAddr:            remoteAddr,
		exchangeKey:           keys.exchange,
		sendingExchangeKey:    keys.sendingExchange,
		lookup:                keys.lookup,
		ownSendingExchangeKey: keys.ownSendingExchange,
		found:                 keys.found,
		requestKeys:           keys.request,
		identity:              identity,
		next:                  next,
		unpairedResponse:      unpairedResponse,
	}
}

func snapshotReceivedMessage(r *pool.Message) receivedMessageSnapshot {
	options := r.Options()
	optionsCopy := make(message.Options, len(options))
	for i, option := range options {
		optionsCopy[i] = message.Option{
			ID:    option.ID,
			Value: append([]byte(nil), option.Value...),
		}
	}
	block1, block1Err := r.GetOptionUint32(message.Block1)
	token := append(message.Token(nil), r.Token()...)
	return receivedMessageSnapshot{
		code:        r.Code(),
		typ:         r.Type(),
		messageID:   r.MessageID(),
		token:       token,
		options:     optionsCopy,
		hasBlock1:   r.HasOption(message.Block1),
		hasBlock2:   r.HasOption(message.Block2),
		block1:      block1,
		block1Valid: block1Err == nil,
		payload:     fetchPayloadOf(r),
	}
}

func isUnpairedConfirmableResponseSnapshot(r receivedMessageSnapshot, err error) bool {
	return (errors.Is(err, errNoPairedRequest) || errors.Is(err, errBlock2PeerEndpointMismatch)) &&
		r.typ == message.Confirmable &&
		codes.IsResponseClassCode(r.code)
}

// Handle middleware which constructs COAP request from blockwise transfer and send COAP response via blockwise.
// For a reassembled Block1 request, the handler receives the completing block's
// options. Applications must authorize the reassembled request in the handler.
// Block2 continuations of methods with request bodies require a cached response;
// otherwise they receive 4.08 instead of being delivered to the handler.
// Server-side Block2 response entries are scoped by the request's OSCORE
// identity, so a same-token request from another identity gets its own transfer.
func (b *BlockWise[C]) Handle(w *responsewriter.ResponseWriter[C], r *pool.Message, maxSZX SZX, maxMessageSize uint32, remoteAddr net.Addr, next func(w *responsewriter.ResponseWriter[C], r *pool.Message)) {
	b.HandleWithResult(w, r, maxSZX, maxMessageSize, remoteAddr, next)
}

// HandleWithResult processes a message and reports whether a tracked blockwise
// response was matched. Responses delivered through next are not classified here;
// the caller can determine whether its handler matched them.
func (b *BlockWise[C]) HandleWithResult(w *responsewriter.ResponseWriter[C], r *pool.Message, maxSZX SZX, maxMessageSize uint32, remoteAddr net.Addr, next func(w *responsewriter.ResponseWriter[C], r *pool.Message)) bool {
	return b.HandleWithResultAndUnpairedResponse(w, r, maxSZX, maxMessageSize, remoteAddr, next, nil)
}

// HandleWithResultAndUnpairedResponse handles blockwise messages while allowing
// callers to route Block2 responses rejected for missing or mismatched request
// context separately.
func (b *BlockWise[C]) HandleWithResultAndUnpairedResponse(
	w *responsewriter.ResponseWriter[C],
	r *pool.Message,
	maxSZX SZX,
	maxMessageSize uint32,
	remoteAddr net.Addr,
	next,
	unpairedResponse func(w *responsewriter.ResponseWriter[C], r *pool.Message),
) bool {
	received := snapshotReceivedMessage(r)
	if maxSZX > SZXBERT {
		panic("invalid maxSZX")
	}
	next = b.acceptingRequests(remoteAddr, next)
	if b.qblock.Handle(w, r, maxSZX, remoteAddr, next) {
		return false
	}
	token := received.token

	keys := newRequestKeys(received.code, received.options, remoteAddr)
	exchangeKey, err := getMessageExchangeKeyWithKeys(r, &keys)
	if err != nil {
		b.errors(fmt.Errorf("cannot get exchange key from request(%v): %w", r, err))
		return false
	}
	exchangeKey, err = b.resolveBlock1ExchangeKey(r, remoteAddr, exchangeKey, &keys)
	if err != nil {
		b.sendEntityIncomplete(w, token)
		b.errors(fmt.Errorf("cannot resolve exchange key for request(%v): %w", r, err))
		return false
	}
	identity := blockProtectionIdentityFor(r)
	requestExchangeKey := exchangeKey
	sendingExchangeKey := exchangeKey
	if isRequestCode(r.Code()) {
		requestExchangeKey = scopeExchangeKeyToIdentity(exchangeKey, identity)
		sendingExchangeKey = requestExchangeKey
	}
	// Capture identity before the handler or a waiting request can take ownership
	// of r. Client-side response pairing keeps its original token-only key.
	initialSkipsStored := b.dropStoredResponseForInitialRequest(r, remoteAddr, sendingExchangeKey, received.payload)
	ownSendingExchangeKey := sendingExchangeKey
	sendingExchangeKey, lookup, err := b.resolveBlock2ExchangeKeyWithPayload(r, remoteAddr, sendingExchangeKey, &keys, received.payload)
	if err != nil {
		b.sendEntityIncomplete(w, token)
		b.errors(fmt.Errorf("cannot resolve Block2 exchange key for request(%v): %w", r, err))
		return false
	}

	// A request reads only a stored transfer answering its own method, also
	// one with Block2 num 0 that mayResumeBlock2 does not treat as a
	// continuation: a FETCH notification stored under its token is not a
	// response to a GET (RFC 8132 section 2), so the GET is a new request.
	continuedMethod := codes.Empty
	if isRequestCode(r.Code()) {
		continuedMethod = r.Code()
	}
	sendingTransfer, sendingMessageCode, sendingMessageExist := b.findSendingTransfer(sendingExchangeKey, identity, continuedMethod)
	if initialSkipsStored {
		sendingTransfer, sendingMessageExist = nil, false
	}
	if sendingTransfer.answersOther(received, remoteAddr) {
		// It is handled as a request whose transfer is gone.
		sendingTransfer, sendingMessageExist = nil, false
	}
	continuesUpload := b.continuesUpload(received, sendingExchangeKey, identity)
	if !sendingMessageExist || (wantsToBeReceived(r) && !continuesUpload) {
		return b.handleIncomingMessage(w, r, received, newIncomingMessageContext(
			maxSZX, maxMessageSize, remoteAddr,
			incomingExchangeKeys{exchange: exchangeKey, sendingExchange: newRequestSendingKey(sendingExchangeKey, ownSendingExchangeKey, lookup, sendingMessageExist), request: keys},
			identity, next, unpairedResponse,
		))
	}
	more, element, continued, matched := b.continueSendingMessageOrRegenerate(
		w, r, received, newIncomingMessageContext(
			maxSZX, maxMessageSize, remoteAddr,
			incomingExchangeKeys{exchange: exchangeKey, sendingExchange: sendingExchangeKey, lookup: lookup, ownSendingExchange: ownSendingExchangeKey, found: sendingTransfer, request: keys},
			identity, next, unpairedResponse,
		), sendingMessageCode, continuedMethod,
	)
	if !continued {
		return matched
	}
	if !more {
		b.finishSentTransfer(sendingMessageCode, requestExchangeKey, sendingExchangeKey, token, element)
	}
	return codes.IsResponseClassCode(received.code)
}

// continuesUpload handles a response to a request sent with Do or written
// with WriteMessage whose Block1 transfer is stored under exchangeKey. It
// reports whether the response, with a 2.xx code and Block1, acknowledges a
// block before the last one: the peer, which may process the blocks one by
// one, takes the next block (RFC 7959 section 2.3), so the transfer goes on as
// on a 2.31 Continue, and the response is not delivered to the application.
// An acknowledgement of a block whose next block was already sent, or of a
// block not sent yet, continues it too: the continuation sends that block
// again, or nothing. Any other final response ends the transfer of a written
// request: no more blocks are sent, and its token is free for a later request,
// e.g. a new registration. Do returns such a response and removes its own
// transfer.
//
// Only a response under the identity of the transfer continues it, as only
// such a response continues it in getSendingMessageCode. Ending it is not
// gated on that identity: the identity of a request, taken when it is stored,
// cannot be compared with that of its responses. With inner block-wise the
// request is protected below this package, so its identity here is empty, as
// is that of its unprotected responses; the transport refuses an unprotected
// response to a protected request, except an OSCORE processing error, which
// ends the exchange. A request that carries the OSCORE option, e.g. with outer
// block-wise, carries its sender ID there, which its responses do not carry
// (RFC 8613 section 6.1). So a request with the OSCORE option is ended only
// by a protected response or by an unprotected OSCORE processing error
// (RFC 8613 section 8.4): another unprotected response, which anybody on the
// path could send, is ignored. Others end on any final response, as before.
// An ignored response is still passed on: the transport, which verifies
// responses after block-wise, refuses it (RFC 8613 section 8.4). "Protected"
// here only means that the response carries the OSCORE option, which the
// transport authenticates, not this package. The errors of the block-wise
// layer of the server for an outer block-wise upload, e.g. 4.08 or 4.13, are
// unprotected, so they do not end it: the upload keeps its token until a
// protected response, its context is done or it expires.
//
// A response with Observe ends it only once its last block was sent: the peer
// answers a registration with Observe only once it got the whole body, so
// such a response before is a notification of the observation that a
// registration with the same token refreshes (RFC 7641 section 3.3.1). A
// final notification of that observation, without Observe, cannot be told
// apart from a response that ends the upload, and ends it.
func (b *BlockWise[C]) continuesUpload(received receivedMessageSnapshot, exchangeKey blockwiseKey, identity blockProtectionIdentity) bool {
	if !codes.IsResponseClassCode(received.code) || received.code == codes.Continue {
		return false
	}
	element := b.sendingMessagesCache.Load(exchangeKey)
	if element == nil {
		return false
	}
	sending := element.Data()
	continues, ends := sending.answerUpload(received, identity)
	// trackedRequest is set before the transfer is stored and does not
	// change, so it is read without the mutex.
	if ends && !sending.trackedRequest {
		b.dropWrittenRequest(exchangeKey, element)
	}
	return continues
}

// answerUpload reports whether received, a final response with the identity
// identity, continues the upload s, or ends it; see continuesUpload.
func (s *sendingMessage) answerUpload(received receivedMessageSnapshot, identity blockProtectionIdentity) (continues, ends bool) {
	observe := received.options.HasOption(message.Observe)
	s.mutex.Lock()
	defer s.mutex.Unlock()
	uploading := s.Message != nil && s.local && isRequestCode(s.Code())
	continues = !observe && uploading && s.identity == identity && acknowledgesBlockBeforeLast(s, received)
	ends = uploading && !continues && (!observe || s.block1.lastSent) && mayEndProtectedUpload(s, received, identity)
	if ends {
		s.responded = true
	}
	return continues, ends
}

// mayEndProtectedUpload reports whether received, a final response with the
// OSCORE identity identity, may end the upload of sending; see
// continuesUpload. The caller holds sending.mutex.
func mayEndProtectedUpload(sending *sendingMessage, received receivedMessageSnapshot, identity blockProtectionIdentity) bool {
	if !sending.protectedRequest {
		return true
	}
	return identity.protected || oscore.IsUnprotectedProcessingErrorCode(received.code)
}

// acknowledgesBlockBeforeLast reports whether received, a response with a
// 2.xx code, carries the Block1 option of a block of sending other than the
// last one; see continuesUpload. Once the last block was sent, a response
// that acknowledges it or a block after it is final, whatever its number:
// e.g. a BERT peer may number the last 1024 bytes it got. A final response
// whose number is of an earlier block, e.g. one that repeats 0, cannot be told
// apart from a delayed 2.xx of a peer that processes the blocks one by one,
// so it is dropped as that is: Do then waits for its timeout. The caller holds
// sending.mutex.
func acknowledgesBlockBeforeLast(sending *sendingMessage, received receivedMessageSnapshot) bool {
	if !isSuccessCode(received.code) || !received.hasBlock1 || !received.block1Valid || !sending.block1.set {
		return false
	}
	kind, _ := sending.block1.classify(received.block1)
	switch kind {
	case block1AckRepeated, block1AckStale:
		return true
	case block1AckLast, block1AckAhead:
		return !sending.block1.lastSent
	default:
		// Not an acknowledgement of a block: the response is final.
		return false
	}
}

// isSuccessCode reports whether code is of the class 2.xx, Success (RFC 7252
// section 5.9.1); the class is in the top 3 bits of a code.
func isSuccessCode(code codes.Code) bool {
	return code>>5 == 2
}

// dropWrittenRequest removes the transfer of a request written with
// WriteMessage, stored in element under exchangeKey. A continuation that
// loaded it before finds no message, so it sends no block after the transfer
// ended.
func (b *BlockWise[C]) dropWrittenRequest(exchangeKey blockwiseKey, element *cache.Element[*sendingMessage]) {
	sending := element.Data()
	sending.mutex.Lock()
	defer sending.mutex.Unlock()
	b.dropWrittenRequestLocked(exchangeKey, element)
}

// dropWrittenRequestLocked is dropWrittenRequest for a caller that holds the
// mutex of the transfer.
func (b *BlockWise[C]) dropWrittenRequestLocked(exchangeKey blockwiseKey, element *cache.Element[*sendingMessage]) {
	sending := element.Data()
	if sending.Message == nil {
		return
	}
	b.deleteSendingMessageIfCurrent(exchangeKey, element)
	sending.Message = nil
}

// finishSentTransfer finishes a transfer whose last block was just sent.
// Request transfers stay until their final response: Do removes its own, and
// continuesUpload one written with WriteMessage, e.g. an Observe registration,
// so a repeated acknowledgement of the block before in a separate response,
// e.g. after the last block was lost, gets it again. Its context or
// expiration ends it otherwise.
// A response is finished by finishBlock2Transfer.
func (b *BlockWise[C]) finishSentTransfer(
	sendingMessageCode codes.Code,
	requestExchangeKey, sendingExchangeKey blockwiseKey,
	token message.Token,
	element *cache.Element[*sendingMessage],
) {
	if isRequestCode(sendingMessageCode) {
		return
	}
	b.finishBlock2Transfer(requestExchangeKey, sendingExchangeKey, token, element)
}

// finishBlock2Transfer releases a Block2 response after its last block was sent.
// A transfer resumed through a changed token is kept, completed, so a repeated
// last-block request still finds it; it is removed when the request carried the
// token the transfer was stored with.
func (b *BlockWise[C]) finishBlock2Transfer(
	requestExchangeKey, sendingExchangeKey blockwiseKey,
	token message.Token,
	element *cache.Element[*sendingMessage],
) {
	if requestExchangeKey != sendingExchangeKey {
		sending := element.Data()
		sending.mutex.Lock()
		if sending.Message == nil || !bytes.Equal(sending.originalToken, token) {
			sending.matchingKey.Store(blockwiseKey{})
			sending.completed = true
			// Unindex before unlocking so that no lookup counts the transfer
			// once it cannot be continued.
			b.unindexBlock2Transfer(sendingExchangeKey, sending)
			sending.mutex.Unlock()
			return
		}
		sending.mutex.Unlock()
	}
	b.deleteSendingMessageIfCurrent(sendingExchangeKey, element)
}

func (b *BlockWise[C]) continueSendingMessageOrRegenerate(
	w *responsewriter.ResponseWriter[C],
	r *pool.Message,
	received receivedMessageSnapshot,
	ctx incomingMessageContext[C],
	sendingMessageCode, continuedMethod codes.Code,
) (bool, *cache.Element[*sendingMessage], bool, bool) {
	more, element, err := b.continueSelectedSendingMessage(w, r, ctx.maxSZX, ctx.maxMessageSize,
		sendingMessageCode, selectedTransfer{exchangeKey: ctx.sendingExchangeKey, identity: ctx.identity, lookup: ctx.lookup, method: continuedMethod, found: ctx.found})
	if err == nil {
		return more, element, true, false
	}
	if errors.Is(err, errAnswersNoRequestInFlight) {
		// As in processReceivedBlock.
		ctx.next(w, r)
		return false, nil, false, false
	}
	if errors.Is(err, errBlock1AckIgnored) || errors.Is(err, errBlock1NotSent) {
		// The peer may repeat or reorder acknowledgements: not reported.
		return false, nil, false, false
	}
	if errors.Is(err, ErrBlock2TransferIdentityMismatch) || errors.Is(err, errBlock2TransferReplaced) {
		// The request is handled as a new one: its response is stored under its
		// own key, not under the key of the transfer a lookup selected.
		if ctx.lookup != nil {
			ctx.sendingExchangeKey = ctx.ownSendingExchangeKey
			ctx.lookup = nil
		}
		return false, nil, false, b.handleIncomingMessage(w, r, received, ctx)
	}
	b.answerFailedContinuation(w, received, fmt.Errorf("continueSendingMessage(%v): %w", r, err))
	return false, nil, false, false
}

// answerFailedContinuation answers a continuation request that the stored
// transfer cannot serve with an error: an Empty ACK would make the client wait
// for a separate response that never comes. A block that is not in the stored
// response is a bad request; a transfer that is gone is answered with 4.08, so
// the client starts again (RFC 7959 section 2.9.2); any other failure is the
// server's. A failed continuation of a response is only reported.
func (b *BlockWise[C]) answerFailedContinuation(w *responsewriter.ResponseWriter[C], r receivedMessageSnapshot, err error) {
	b.errors(fmt.Errorf("handleReceivedMessage(code=%v, mid=%d, token=%x): %w", r.code, r.messageID, r.token, err))
	if codes.IsResponseClassCode(r.code) {
		return
	}
	switch {
	case errors.Is(err, errBlockOutOfRange):
		b.sendErrorCode(w, r.token, codes.BadRequest)
	case errors.Is(err, errBlock2TransferMissing):
		b.sendEntityIncomplete(w, r.token)
	default:
		b.sendErrorCode(w, r.token, codes.InternalServerError)
	}
}

func (b *BlockWise[C]) handleIncomingMessage(
	w *responsewriter.ResponseWriter[C],
	r *pool.Message,
	received receivedMessageSnapshot,
	ctx incomingMessageContext[C],
) bool {
	if received.code == codes.Continue {
		// A 2.31 Continue that continues no upload, e.g. a late or duplicated
		// one for an upload that ended, is dropped: it is never a final
		// response (RFC 7959 section 2.3), so the application, e.g. an
		// observation waiting for its registration response, must not take
		// it as the response. An application that sets Block1 itself does
		// not get it either: with block-wise enabled, this package drives
		// Block1. It is reported as handled, so the UDP client acknowledges a
		// confirmable one instead of resetting it, which is intended: the
		// peer is not to repeat it.
		return true
	}
	matchedResponse, err := b.handleReceivedMessage(w, r, received, ctx)
	if b.debug != nil {
		b.debugf("blockwise: incoming result matched=%t code=%v mid=%d token=%x exchange=%x err=%v", matchedResponse, received.code, received.messageID, received.token, ctx.exchangeKey, err)
	}
	if err != nil {
		if ctx.unpairedResponse != nil && isUnpairedBlock2ResponseSnapshot(received, err) {
			ctx.unpairedResponse(w, r)
			return false
		}
		if isUnpairedConfirmableResponseSnapshot(received, err) {
			ctx.next(w, r)
			return false
		}
		b.handleReceiveError(w, received, err)
		return false
	}
	return matchedResponse
}

func (b *BlockWise[C]) handleReceiveError(w *responsewriter.ResponseWriter[C], r receivedMessageSnapshot, err error) {
	if codes.IsResponseClassCode(r.code) {
		b.errors(fmt.Errorf("handleReceivedMessage(code=%v, mid=%d, token=%x): %w", r.code, r.messageID, r.token, err))
		return
	}
	switch {
	case errors.Is(err, ErrSendingMessagesCacheFull):
		// The client may retry once a stored transfer expired (RFC 7252
		// section 5.9.3.4).
		b.sendServiceUnavailableRetryAfter(w, r.token, sendingRetryAfter)
	case errors.Is(err, errReceivingMessagesCacheFull):
		b.sendServiceUnavailable(w, r.token)
	case errors.Is(err, errReceivedBlockWaitAbandoned):
		// Any transfer the block waited for is intact, so 4.08 (RFC 7959
		// section 2.9.2) would wrongly tell the client that blocks are
		// missing. Leaving the response empty is no better: UDP would answer
		// a CON block with an Empty ACK and the client would wait for a
		// response that never comes. 5.03 with Max-Age lets the client retry
		// the block after Max-Age (RFC 7252 section 5.9.3.4).
		b.sendServiceUnavailableRetryAfter(w, r.token, receivedBlockRetryAfter)
	case errors.Is(err, ErrRequestEntityTooLarge) && r.hasBlock1:
		b.sendEntityTooLarge(w, r.token, r.options.HasOption(message.OSCORE))
	case errors.Is(err, errReservedSZX), errors.Is(err, errBlockOutOfRange):
		// SZX 7 is reserved on datagram transports (RFC 7959 section 2.2).
		// E.g. a GET continuation whose transfer is gone regenerates a
		// representation that ends before the block it asks for.
		b.sendErrorCode(w, r.token, codes.BadRequest)
	default:
		b.sendEntityIncomplete(w, r.token)
	}
	b.errors(fmt.Errorf("handleReceivedMessage(code=%v, mid=%d, token=%x): %w", r.code, r.messageID, r.token, err))
}

func handleBlock2Request[C Client](w *responsewriter.ResponseWriter[C], r *pool.Message, next func(*responsewriter.ResponseWriter[C], *pool.Message), startBlock uint32) uint32 {
	block, err := r.GetOptionUint32(message.Block2)
	next(w, r)
	if w.Message().Code() == codes.Content && err == nil {
		return block
	}
	return startBlock
}

var errReservedSZX = errors.New("reserved SZX")

func reservedDatagramSZX(r *pool.Message, maxSZX SZX) bool {
	if maxSZX >= SZXBERT {
		return false
	}
	for _, blockType := range []message.OptionID{message.Block1, message.Block2} {
		block, err := r.GetOptionUint32(blockType)
		if err != nil {
			continue
		}
		szx, _, _, err := DecodeBlockOption(block)
		if err == nil && szx == SZXBERT {
			return true
		}
	}
	return false
}

func (b *BlockWise[C]) handleReceivedMessage(
	w *responsewriter.ResponseWriter[C],
	r *pool.Message,
	received receivedMessageSnapshot,
	ctx incomingMessageContext[C],
) (bool, error) {
	if !codes.IsResponseClassCode(received.code) && reservedDatagramSZX(r, ctx.maxSZX) {
		return false, errReservedSZX
	}
	startSendingMessageBlock, err := EncodeBlockOption(ctx.maxSZX, 0, true)
	if err != nil {
		return false, fmt.Errorf("cannot encode start sending message block option(%v,%v,%v): %w", ctx.maxSZX, 0, true, err)
	}
	ctx.requestKeys.ensure(received, ctx.remoteAddr)
	receivedCode := received.code
	// Taken now: the handler may keep r or pass it on.
	receivedCtx := r.Context()
	order := b.qblock.RegistrationOrder(observationidentity.RequestArrival(receivedCtx))
	matchedResponse := false
	var assembledPayload fetchPayload
	// handled reports that the handler got the request; it does not get an
	// incomplete Block1 transfer, which is acknowledged with 2.31 Continue.
	handled := false
	reservation := b.newSendingReservation(ctx.remoteAddr, received.token, ctx.identity)
	defer reservation.done()
	handler := b.requestHandler(receivedCode, &reservation, ctx.next)
	switch receivedCode {
	case codes.Empty, codes.CSM, codes.Ping, codes.Pong, codes.Release, codes.Abort:
		ctx.next(w, r)
		return false, nil
	case codes.GET, codes.DELETE:
		ctx.maxSZX = fitSZX(r, message.Block2, ctx.maxSZX)
		handled = true
		startSendingMessageBlock = handleBlock2Request(w, r, handler, startSendingMessageBlock)
	case codes.POST, codes.PUT, codes.FETCH, codes.PATCH, codes.IPATCH:
		// A FETCH is safe and idempotent (RFC 8132 section 2), so a
		// continuation that carries its payload could regenerate the
		// representation as a GET does (RFC 7959 section 2.4), e.g. after a
		// newer notification replaced its transfer. It gets 4.08 instead, as
		// the other methods with a body do: one without the payload cannot
		// regenerate it, and the handler would see a FETCH with Block2 NUM > 0.
		if blockoptions.RequiresStoredResponse(r) {
			return false, fmt.Errorf("cannot resume Block2 response: %w", ErrRequestEntityIncomplete)
		}
		ctx.maxSZX = fitSZX(r, message.Block1, ctx.maxSZX)
		next := func(w *responsewriter.ResponseWriter[C], req *pool.Message) {
			handled = true
			if receivedCode == codes.FETCH && received.hasBlock1 {
				// The payload of a FETCH sent in Block1 blocks is known only
				// once they are reassembled; its digest identifies the transfer
				// of the response, and of the notifications of an observation.
				assembledPayload = fetchBodyPayload(req)
			}
			handler(w, req)
		}
		matchedRequest, errP := b.processReceivedMessage(w, r, ctx.maxSZX, next, ctx.remoteAddr,
			transferKeys{
				exchange: ctx.exchangeKey, matching: ctx.requestKeys.matchingKey(),
				sendingKey: ctx.sendingExchangeKey,
			},
			receivedBlockOptions{block: message.Block1, size: message.Size1, beforeComplete: reservation.acquire})
		if errP != nil {
			return matchedRequest, errP
		}
		matchedResponse = isMatchedResponse(matchedRequest, receivedCode)
	default:
		removeNonBodyBlocks(r)
		ctx.maxSZX = fitSZX(r, message.Block2, ctx.maxSZX)
		matchedRequest, errP := b.processReceivedMessage(w, r, ctx.maxSZX, ctx.next, ctx.remoteAddr,
			transferKeys{exchange: ctx.exchangeKey, sendingKey: ctx.sendingExchangeKey},
			receivedBlockOptions{block: message.Block2, size: message.Size2})
		if errP != nil {
			return matchedRequest, errP
		}
		matchedResponse = isMatchedResponse(matchedRequest, receivedCode)
	}
	if reservation.refused {
		return matchedResponse, ErrSendingMessagesCacheFull
	}
	match := getSendingMatch(&ctx.requestKeys, w.Message(), ctx.identity)
	match.payload = received.payload.or(assembledPayload)
	match.tokenless = len(received.token) == 0
	match.bodyReused = postwrite.Registered(receivedCtx)
	// The response to a FETCH registration is stored as a notification of
	// the registration: only while it is current. A request replaces or ends
	// an observation with its token (RFC 7641 section 4.1) only once the
	// handler got it: not on an interim 2.31 Continue of its Block1 transfer
	// (RFC 7959 section 2.3).
	if handled {
		match.generation = b.trackObservationRegistration(received, w, reservation.held, match, ctx)
		b.endReplacedQBlockObservation(received, w, ctx, order)
	}
	// Not earlier: until the registration is remembered, the reservation
	// records the responses that the handler writes.
	match.reserved = reservation.coversOwnResponse()
	if err = b.startSendingResponse(w, ctx, startSendingMessageBlock, match, receivedCode); err != nil {
		return matchedResponse, err
	}
	echoFinalBlock1(w.Message(), received.block1, received.block1Valid, receivedCode)
	return matchedResponse, nil
}

// or returns payload, unless it is not valid, and other otherwise.
func (payload fetchPayload) or(other fetchPayload) fetchPayload {
	if payload.valid {
		return payload
	}
	return other
}

// removeNonBodyBlocks removes the Block options of r that carry no
// block of a response body.
func removeNonBodyBlocks(r *pool.Message) {
	if codes.IsResponseClassCode(r.Code()) {
		// Block1 in a response only acknowledges the request transfer (RFC 7959 §2.3).
		r.Remove(message.Block1)
	}
	if oscore.IsUnprotectedError(r.Context()) {
		// An unprotected error is not authenticated (RFC 8613 Appendix
		// D.5.3): whoever is on the path may have written it. It is
		// delivered as the one message it is and starts no transfer,
		// because fetching its next block would repeat the request under
		// a new Partial IV.
		r.Remove(message.Block2)
	}
}

// requestHandler returns the handler of a request of code. A DELETE or a
// request with a body may be applied, so it reserves an entry in reservation
// for the transfer of its response before its handler gets it. One that
// requiresSendingReservation is refused without a reservation, before it is
// applied; another one, such as a PUT, is handled anyway, and its response
// gets 5.03 after the handler applied it when it needs a transfer that cannot
// be stored.
func (b *BlockWise[C]) requestHandler(code codes.Code, reservation *sendingReservation, next func(*responsewriter.ResponseWriter[C], *pool.Message)) func(*responsewriter.ResponseWriter[C], *pool.Message) {
	if code == codes.DELETE || isBodyMethod(code) {
		return reservedHandler(reservation, next)
	}
	return next
}

// startSendingResponse is startSendingMessage for the response to a request
// of requestCode. When the transfer of a 2.05 response to a GET cannot be
// stored, its block is sent anyway: a continuation, which handleBlock2Request
// passes to the handler, regenerates the representation from the block it
// asks for (RFC 7959 section 2.4).
//
// The transports do not send what a handler replies to a message that is not a
// request, so no transfer is stored for it: a continuation with its token would
// read it. A request in w is sent also then.
func (b *BlockWise[C]) startSendingResponse(w *responsewriter.ResponseWriter[C], ctx incomingMessageContext[C], block uint32, match sendingMatch, requestCode codes.Code) error {
	if !isRequestCode(requestCode) && !isRequestCode(w.Message().Code()) {
		return nil
	}
	err := b.startSendingMessage(w, ctx.maxSZX, ctx.maxMessageSize, block, ctx.sendingExchangeKey, match)
	if errors.Is(err, ErrSendingMessagesCacheFull) && requestCode == codes.GET && w.Message().Code() == codes.Content {
		return nil
	}
	return err
}

// trackObservationRegistration drops the transfers that the response to an
// Observe registration replaces and remembers a FETCH registration for its
// notifications. A request with the token of a FETCH observation replaces it
// (RFC 7641 section 4.1), including a transfer of its earlier response; a
// response without Observe ends it, unless it refuses a deregistration. A
// registration that the handler answers later, in a separate response (RFC 7252
// section 5.2.2), is remembered too,
// but as pending until a notification is written for it. The same holds for
// one whose response with Observe was discarded, e.g. by No-Response: the
// handler may have added the observer, or not. A discarded response without
// Observe ends the observation just as if it had been sent, and a request
// that was discarded without any response changes nothing. reservation is the
// one the handler ran with, if any. It returns the generation of a remembered
// FETCH registration when the response carries its token, and 0 otherwise.
func (b *BlockWise[C]) trackObservationRegistration(received receivedMessageSnapshot, w *responsewriter.ResponseWriter[C], reservation *handlerReservation, match sendingMatch, ctx incomingMessageContext[C]) uint64 {
	discardedCode, _, discarded := w.Discarded()
	if match.endpoint == "" || (discarded && discardedCode == codes.Empty) {
		return 0
	}
	observation := newFetchObservation(match.endpoint, received.token, ctx.identity)
	if value, err := received.options.Observe(); err == nil && value == 1 && deregistration.IsRefusal(deregistration.AnswerCode(w)) {
		// The application still has the observer.
		return 0
	}
	response := w.Message()
	observe := isObserveResponse(response)
	switch received.code {
	case codes.GET:
		// A GET with the token of a FETCH observation replaces it (RFC 7641
		// section 4.1), so its notifications are not stored as FETCH ones.
		// The transfer of its last notification is dropped too, also when
		// the registration was evicted earlier. This also holds for a GET
		// without Observe, which RFC 7641 section 4.1 does not cover: only
		// the Block2 state of the observation ends here, and the
		// application keeps its observer until it ends the observation.
		b.endFetchObservation(observation)
		if observe {
			matchingKey := ctx.requestKeys.matchingKeyWithoutObserve()
			b.invalidateObservationTransfers(match.endpoint, &matchingKey, ctx.identity)
		}
	case codes.FETCH:
		pending := awaitsNotification(received, w, reservation)
		if !observe && !pending {
			b.endFetchObservation(observation)
			return 0
		}
		// Notifications are keyed without Observe, as their continuations
		// carry none.
		match.key = ctx.requestKeys.fetchObservationKey()
		match.requestTag = requestTagOf(received.options)
		generation := b.registerFetchObservation(observation, match, pending, reservation)
		if bytes.Equal(response.Token(), received.token) {
			return generation
		}
	}
	return 0
}

// registerFetchObservation remembers the registration of observation, whose
// handler ran with reservation, if any, and returns its generation. A pending
// one is accepted at once if the handler wrote a notification for it.
func (b *BlockWise[C]) registerFetchObservation(observation fetchObservation, match sendingMatch, pending bool, reservation *handlerReservation) uint64 {
	if pending {
		match.pendingUntil = time.Now().Add(pendingFetchObservationLifetime)
	}
	generation := b.replaceFetchObservation(observation, match)
	if pending && reservation != nil && reservation.written.Load() == writtenNotification && reservation.notifications.Load() > 0 {
		b.acceptNotifiedFetchObservation(observation, generation, reservation)
	}
	return generation
}

// acceptNotifiedFetchObservation accepts the registration of observation with
// generation for the notifications that its handler wrote with reservation.
func (b *BlockWise[C]) acceptNotifiedFetchObservation(observation fetchObservation, generation uint64, reservation *handlerReservation) {
	accepted, _ := b.fetchObservationMatch(observation)
	if accepted.generation != generation {
		// A later request registered the observation again meanwhile: the
		// notifications were not written for that registration.
		b.settleAcceptedFetchObservation(accepted, true)
		return
	}
	reservation.acceptance.Store(accepted.acceptance)
	// They may have been written meanwhile.
	b.settleAcceptedReservation(reservation)
}

// awaitsNotification reports whether the handler of received left w empty, and
// may have added an observer that is notified later: see
// trackObservationRegistration.
func awaitsNotification[C Client](received receivedMessageSnapshot, w *responsewriter.ResponseWriter[C], reservation *handlerReservation) bool {
	registration, err := received.options.Observe()
	if err != nil || registration != 0 {
		return false
	}
	response := w.Message()
	if response.Code() != codes.Empty || response.Type() == message.Reset {
		return false
	}
	if _, observe, discarded := w.Discarded(); discarded && !observe {
		return false
	}
	return reservation == nil || reservation.written.Load() != writtenFinalResponse
}

// endReplacedQBlockObservation ends the Q-Block observation that received, a
// request without Q-Block, replaced when response registered it. A registration
// that the handler answers later, in a separate response, replaces it then. One
// whose response without Observe was discarded replaces nothing.
func (b *BlockWise[C]) endReplacedQBlockObservation(received receivedMessageSnapshot, w *responsewriter.ResponseWriter[C], ctx incomingMessageContext[C], order qblock.RegistrationOrder) {
	observe, err := received.options.Observe()
	_, discardedObserve, discarded := w.Discarded()
	response := w.Message()
	switch {
	case err != nil || observe != 0 || (discarded && !discardedObserve):
	case response.Code() == codes.Empty:
		b.qblock.AwaitReplacement(received.token, ctx.remoteAddr, order)
	case registersObservation(response) && bytes.Equal(response.Token(), received.token):
		b.qblock.EndReplacedQBlockObservation(received.token, ctx.remoteAddr, order)
	}
}

func isMatchedResponse(matchedRequest bool, code codes.Code) bool {
	return matchedRequest && codes.IsResponseClassCode(code)
}

// echoFinalBlock1 adds the Block1 option of the last request block to the final
// response (RFC 7959 §2.3, §3.2). It is set after startSendingMessage so the
// stored Block2 response body does not carry Block1 in follow-up blocks.
func echoFinalBlock1(resp *pool.Message, block uint32, valid bool, receivedCode codes.Code) {
	if !isBodyMethod(receivedCode) {
		return
	}
	if !valid {
		return
	}
	_, _, more, err := DecodeBlockOption(block)
	if err != nil || more {
		return
	}
	switch resp.Code() {
	case codes.Empty, codes.Continue, codes.RequestEntityIncomplete, codes.RequestEntityTooLarge:
		return
	}
	if resp.HasOption(message.Block1) {
		return
	}
	resp.SetOptionUint32(message.Block1, block)
}

// newBlockMessage returns a message with the header and options of
// sendingMessage, to carry its block num.
func (b *BlockWise[C]) newBlockMessage(sendingMessage *pool.Message, blockType message.OptionID, num int64) *pool.Message {
	sendMessage := b.cc.AcquireMessage(sendingMessage.Context())
	sendMessage.SetCode(sendingMessage.Code())
	sendMessage.ResetOptionsTo(sendingMessage.Options())
	if blockType == message.Block2 && num != 0 {
		// Only the first block of a notification is a notification: the
		// observer fetches the rest with Block2 continuations, whose responses
		// carry no Observe (RFC 7959 section 2.6, RFC 7641 section 3.2).
		sendMessage.Remove(message.Observe)
	}
	sendMessage.SetToken(sendingMessage.Token())
	sendMessage.SetType(sendingMessage.Type())
	return sendMessage
}

func (b *BlockWise[C]) createSendingMessage(sendingMessage *pool.Message, maxSZX SZX, maxMessageSize uint32, block uint32) (sendMessage *pool.Message, more bool, err error) {
	blockType := message.Block2
	if isBodyMethod(sendingMessage.Code()) {
		blockType = message.Block1
	}

	szx, num, _, err := DecodeBlockOption(block)
	if err != nil {
		return nil, false, fmt.Errorf("cannot decode %v option: %w: %w", blockType, errBlockOutOfRange, err)
	}
	szx = getSzx(szx, maxSZX)
	off := num * szx.Size()
	if blockType == message.Block1 {
		// For block1, we need to skip the already sent bytes.
		payloadSize, err := sendingMessage.BodySize()
		if err != nil {
			return nil, false, payloadSizeError(err)
		}
		sent, err := blockBufferSize(sendingMessage, szx, maxMessageSize, payloadSize-off)
		if err != nil {
			return nil, false, err
		}
		off += sent
	}
	return b.createBlockMessage(sendingMessage, szx, off, maxMessageSize)
}

// createBlockMessage creates the block of sendingMessage of the size szx that
// starts at off.
func (b *BlockWise[C]) createBlockMessage(sendingMessage *pool.Message, szx SZX, off int64, maxMessageSize uint32) (sendMessage *pool.Message, more bool, err error) {
	blockType := message.Block2
	sizeType := message.Size2
	if isBodyMethod(sendingMessage.Code()) {
		blockType = message.Block1
		sizeType = message.Size1
	}

	sendMessage = b.newBlockMessage(sendingMessage, blockType, off/szx.Size())
	payloadSize, body, err := getSendingMessageBodyAt(sendingMessage, blockType, off)
	if err != nil {
		b.cc.ReleaseMessage(sendMessage)
		return nil, false, err
	}
	newBufLen, err := blockBufferSize(sendingMessage, szx, maxMessageSize, payloadSize-off)
	if err != nil {
		b.cc.ReleaseMessage(sendMessage)
		return nil, false, err
	}
	offSeek, err := body.Seek(off, io.SeekStart)
	if err != nil {
		b.cc.ReleaseMessage(sendMessage)
		return nil, false, fmt.Errorf("cannot seek in response: %w", err)
	}
	if off != offSeek {
		b.cc.ReleaseMessage(sendMessage)
		return nil, false, fmt.Errorf("cannot seek to requested offset(%v != %v)", off, offSeek)
	}
	// As in prepareSendingRequest. The one byte past the end of the body makes
	// the read there fail with io.EOF.
	buf := make([]byte, min(newBufLen, max(payloadSize-off, 1)))

	readed, err := io.ReadFull(body, buf)
	if errors.Is(err, io.ErrUnexpectedEOF) || errors.Is(err, io.EOF) {
		if offSeek+int64(readed) == payloadSize {
			err = nil
		}
	}
	if err != nil {
		b.cc.ReleaseMessage(sendMessage)
		return nil, false, fmt.Errorf("cannot read response: %w", err)
	}

	payloadSizeUint32, err := math.SafeCastTo[uint32](payloadSize)
	if err != nil {
		b.cc.ReleaseMessage(sendMessage)
		return nil, false, fmt.Errorf("cannot set payload size: %w", err)
	}
	sendMessage.SetOptionUint32(sizeType, payloadSizeUint32)

	buf = buf[:readed]
	sendMessage.SetBody(bytes.NewReader(buf))
	more = true
	if offSeek+int64(readed) == payloadSize {
		more = false
	}
	num := offSeek / szx.Size()
	block, err := EncodeBlockOption(szx, num, more)
	if err != nil {
		b.cc.ReleaseMessage(sendMessage)
		return nil, false, fmt.Errorf("cannot encode block option(%v,%v,%v): %w", szx, num, more, err)
	}
	sendMessage.SetOptionUint32(blockType, block)
	return sendMessage, more, nil
}

// getSendingMessageBodyAt returns the size and the body of sendingMessage, of
// which a block of blockType at off is sent. A Block2 block past the end of
// the body is not in it: only the first block of an empty body is empty.
func getSendingMessageBodyAt(sendingMessage *pool.Message, blockType message.OptionID, off int64) (int64, io.ReadSeeker, error) {
	payloadSize, err := sendingMessage.BodySize()
	if err != nil {
		return 0, nil, payloadSizeError(err)
	}
	if blockType == message.Block2 && off > 0 && off >= payloadSize {
		return 0, nil, fmt.Errorf("block at offset %v of a body of %v bytes: %w", off, payloadSize, errBlockOutOfRange)
	}
	body := sendingMessage.Body()
	if body == nil {
		return 0, nil, errors.New("cannot create sending message: body is nil")
	}
	return payloadSize, body, nil
}

func (b *BlockWise[C]) continueSendingMessage(w *responsewriter.ResponseWriter[C], r *pool.Message, maxSZX SZX, maxMessageSize uint32, sendingMessageCode codes.Code, exchangeKey blockwiseKey, identity blockProtectionIdentity) (bool, *cache.Element[*sendingMessage], error) {
	return b.continueSelectedSendingMessage(w, r, maxSZX, maxMessageSize, sendingMessageCode, selectedTransfer{exchangeKey: exchangeKey, identity: identity})
}

// selectedTransfer names the transfer a continuation reads: its exchange key,
// the identity of the peer, and the lookup that selected it, if any.
type selectedTransfer struct {
	exchangeKey blockwiseKey
	identity    blockProtectionIdentity
	lookup      *block2Lookup
	// method is the method of a request, which continues only a transfer
	// answering that method; codes.Empty for responses.
	method codes.Code
	// found is the transfer that handleReceivedMessage matched, when it
	// matched one: the continuation reads that transfer and not another one
	// stored under the same key since.
	found *sendingMessage
}

// replacedBy reports whether sending, now stored under the key, replaced the
// transfer that handleReceivedMessage matched. The matched transfer may have
// completed and another request of the same peer stored its own response under
// the key since: that response answers another request, so the continuation
// must not read it. A newer notification of the same FETCH observation is the
// exception: storeFetchNotification stores it in place of the older one, so
// that the client never gets blocks of an older representation.
//
// It compares only fields that are set before a transfer is stored and do not
// change afterwards, so it needs neither transfer's mutex, and found may have
// completed since. A transfer is a new allocation each time it is stored, so
// one stored later never has the address of found.
func (s selectedTransfer) replacedBy(sending *sendingMessage) bool {
	return s.found != nil && sending != s.found && !sameFetchObservation(sending, s.found)
}

// missing reports that the transfer is gone. One that a lookup selected was
// replaced, so the request is handled as one that selects no transfer.
func (s selectedTransfer) missing(r *pool.Message) error {
	if s.lookup != nil {
		return fmt.Errorf("handleSendingMessage: cannot continue sending message for token(%v): %w", r.Token(), errBlock2TransferReplaced)
	}
	return fmt.Errorf("handleSendingMessage: cannot find sending message for token(%v): %w", r.Token(), errBlock2TransferMissing)
}

// unreadableLocked returns the error of a continuation r that must not read
// sending, the transfer now stored under the key of selected, or nil.
// sending.mutex must be held.
func (s selectedTransfer) unreadableLocked(sending *sendingMessage, r *pool.Message) error {
	// A transfer whose first block the transport may still refuse is as one
	// that is not there, until the transport admits that block.
	if sending.Message == nil || sending.awaitingAdmission {
		return s.missing(r)
	}
	// The cache entry may have been replaced after Handle's precheck; revalidate
	// identity before reading the cached body.
	if sending.identity != s.identity {
		return fmt.Errorf("handleSendingMessage: cannot continue sending message for token(%v): %w", r.Token(), ErrBlock2TransferIdentityMismatch)
	}
	if s.lookup != nil && !s.lookup.matchesLocked(sending) {
		return fmt.Errorf("handleSendingMessage: cannot continue sending message for token(%v): %w", r.Token(), errBlock2TransferReplaced)
	}
	// The transfer checked before may have been replaced by one answering
	// another method with the same token, e.g. a FETCH notification, or by a
	// request sent with Do: the continuation is then handled as a new request.
	if sending.answersAnotherRequest(s.method) {
		return fmt.Errorf("handleSendingMessage: cannot continue sending message for token(%v): %w", r.Token(), errBlock2TransferReplaced)
	}
	return nil
}

// errBlock2TransferMissing reports that the transfer a continuation reads is
// gone.
var errBlock2TransferMissing = errors.New("the Block2 transfer is gone")

// errBlockOutOfRange reports a block option that does not select a block of
// the stored message: one that cannot be decoded, or one past its end.
var errBlockOutOfRange = errors.New("the block is not in the message")

// errBlock2TransferReplaced reports that the transfer a lookup selected was
// replaced before the continuation read it.
var errBlock2TransferReplaced = errors.New("the selected Block2 transfer was replaced")

// continueSelectedSendingMessage continues the transfer under exchangeKey. It
// must still be the transfer that was found there: a request run concurrently
// may have stored another under the same key, and when a lookup selected the
// transfer, that one must still be one the lookup selects.
func (b *BlockWise[C]) continueSelectedSendingMessage(w *responsewriter.ResponseWriter[C], r *pool.Message, maxSZX SZX, maxMessageSize uint32, sendingMessageCode codes.Code, selected selectedTransfer) (bool, *cache.Element[*sendingMessage], error) {
	blockType := message.Block2
	if isBodyMethod(sendingMessageCode) {
		blockType = message.Block1
	}

	block, err := r.GetOptionUint32(blockType)
	if err != nil {
		return false, nil, fmt.Errorf("cannot get %v option: %w", blockType, err)
	}
	value := b.sendingMessagesCache.Load(selected.exchangeKey)
	if value == nil {
		return false, nil, selected.missing(r)
	}
	sending := value.Data()
	if selected.replacedBy(sending) {
		if selected.lookup != nil {
			// As when the lookup no longer selects the transfer: the request
			// is handled as a new one, under its own key.
			return false, nil, fmt.Errorf("handleSendingMessage: cannot continue sending message for token(%v): %w", r.Token(), errBlock2TransferReplaced)
		}
		// The matched transfer is gone: answered as one that is missing,
		// with 4.08, and not handled again. The regenerated representation
		// could not be stored under the key that the other transfer holds,
		// and a continuation of a request with a body need not repeat the
		// body, so the handler could repeat the request without it.
		return false, nil, fmt.Errorf("handleSendingMessage: cannot continue replaced sending message for token(%v): %w", r.Token(), errBlock2TransferMissing)
	}
	// Do not hold the cache lock while waiting for or reading a body.
	sending.mutex.Lock()
	defer sending.mutex.Unlock()
	if err = selected.unreadableLocked(sending, r); err != nil {
		return false, nil, err
	}
	sendMessage, more, err := b.createContinuation(sending, r, blockType, block, maxSZX, maxMessageSize)
	if err != nil {
		return false, nil, err
	}
	if blockType == message.Block1 && !isRequestCode(r.Code()) {
		fail := responseFailureCallback(sendMessage.Context())
		if fail == nil {
			fail = sending.failRegistration
		}
		sendMessage.SetContext(withContinuationEnd(sendMessage.Context(), b.failedUploadEnder(r, selected.exchangeKey, value, fail)))
	}
	w.SetMessage(sendMessage)
	return more, value, nil
}

// registrationWaitFailer returns the function that ends the wait of the Observe
// registration with token for its first response, or nil if none waits. It is
// called as the registration is written: a later one with the token is not
// that of the upload.
func (b *BlockWise[C]) registrationWaitFailer(token message.Token) func(error) {
	request, _ := b.getSentRequestFromOutsideOrEmpty(token)
	if request == nil {
		return nil
	}
	defer b.cc.ReleaseMessage(request)
	return b.responseWaitFailer(request.Context(), rejectedResponse{})
}

// failedUploadEnder returns what ends the upload stored in element under
// exchangeKey when the request with its next block, sent in reply to r,
// fails (see EndContinuation), and the wait for its response with fail,
// unless nil. It does nothing when the upload went on, as the peer
// acknowledged the block otherwise, is answered, or another request with the
// block may get the answer. A Do removes the upload itself as it returns:
// until then, it keeps the token from another Do. The caller holds the mutex
// of the upload.
func (b *BlockWise[C]) failedUploadEnder(r *pool.Message, exchangeKey blockwiseKey, element *cache.Element[*sendingMessage], fail func(error)) continuationEnd {
	sending := element.Data()
	request := sending.block1.requests.add(r.Context(), sending.block1.start)
	return continuationEnd{request: request, fail: fail, end: func(err error) {
		sending.mutex.Lock()
		ends := request.failed(err) && !sending.responded
		if ends && sending.local && !sending.trackedRequest {
			b.dropWrittenRequestLocked(exchangeKey, element)
		}
		sending.mutex.Unlock()
		if ends && fail != nil {
			fail(requestnotsent.MaybeSent(err))
		}
	}}
}

// createContinuation creates the block of sending that block, the option
// blockType of r, asks for. The caller holds sending.mutex.
func (b *BlockWise[C]) createContinuation(sending *sendingMessage, r *pool.Message, blockType message.OptionID, block uint32, maxSZX SZX, maxMessageSize uint32) (*pool.Message, bool, error) {
	if answersNoRequestInFlight(r) {
		// As in getSentRequestOfResponse: the transfer found may be the one
		// of a later Do that reuses the token, which r must not advance.
		return nil, false, fmt.Errorf("handleSendingMessage: cannot continue sending message for token(%v): %w", r.Token(), errAnswersNoRequestInFlight)
	}
	if sending.trackedRequest && !sending.block1.set {
		// A request sent in one message has no next block.
		return nil, false, fmt.Errorf("handleSendingMessage: cannot continue sending message for token(%v): %w", r.Token(), errBlock1NotSent)
	}
	var sendMessage *pool.Message
	var more bool
	var err error
	if sending.block1.set {
		sendMessage, more, err = b.continueBlock1(sending, r, block, maxSZX, maxMessageSize)
		if err != nil {
			return nil, false, fmt.Errorf("handleSendingMessage: cannot continue sending message for token(%v): %w", r.Token(), err)
		}
	} else {
		sendMessage, more, err = b.createSendingMessage(sending.Message, maxSZX, maxMessageSize, block)
		if err != nil {
			return nil, false, fmt.Errorf("handleSendingMessage: cannot create sending message: %w", err)
		}
	}
	if isRequestCode(r.Code()) {
		// the continuation may use a new token, the response must echo it (RFC 7252 §5.3.2)
		sendMessage.SetToken(r.Token())
	}
	if blockType == message.Block1 {
		sendMessage.SetContext(continuationContext(sendMessage, r))
	}
	return sendMessage, more, nil
}

// block1Progress is the progress of the upload of a request in Block1 blocks:
// the last block prepared, sent or about to be, and the block before it.
// Blocks follow the bytes actually sent, never an offset that an
// acknowledgement claims (RFC 7959 section 2.3).
type block1Progress struct {
	// set marks a request sent in more than one block.
	set bool
	// szx is the size of the last block, which spans the bytes [start, end)
	// of the body; for BERT, end-start is the number of bytes it held.
	szx        SZX
	start, end int64
	// lastSent marks that the last block is the last one of the body.
	lastSent bool
	// answeredACK is the message ID of the ACK that the last block answered,
	// when answeredACKSet.
	answeredACK    int32
	answeredACKSet bool
	// prev is the block before the last one, when prevSet: the last block
	// answered its acknowledgement.
	prev    block1Block
	prevSet bool
	// requests counts the requests sent with the last block.
	requests blockRequests
}

// block1Block is a Block1 block sent of a size szx, which spans the bytes
// [start, end) of the body.
type block1Block struct {
	szx        SZX
	start, end int64
}

// identifiedBy reports whether an acknowledgement with the size szx and the
// number num refers to the block. A Block1 acknowledgement is always of a
// whole block that was sent: RFC 7959 has no acknowledgement of a part of a
// block. Its number counts blocks of the size the block was sent with, also
// when the acknowledgement asks for smaller blocks: 0/1/32 acknowledges
// 0/1/128 (RFC 7959 section 2.5, figure 9). A peer may instead count blocks
// of the smaller size it asks for, numbering the block by its first unit,
// 8/1/32 for 2/1/128, or by its last one, 11/1/32 for 2/1/128, as a BERT peer
// may number the last 1024 bytes of a BERT block.
func (blk block1Block) identifiedBy(szx SZX, num int64) bool {
	if num*blk.szx.Size() == blk.start {
		return true
	}
	// The order of SZX values is that of their sizes; SZXBERT, last, has the
	// units of SZX1024, so a BERT acknowledgement of an SZX1024 block is
	// only taken by the first form, which is the same for it.
	if szx > blk.szx || (szx == blk.szx && blk.szx != SZXBERT) {
		// Larger units, or the same: only the number in the size sent.
		return false
	}
	unit := szx.Size()
	return num*unit == blk.start || (num+1)*unit == blk.end
}

// block1AckKind is what an acknowledgement of a Block1 block refers to.
type block1AckKind int

const (
	// block1AckInvalid is an option that is not a valid block.
	block1AckInvalid block1AckKind = iota
	// block1AckLast acknowledges the last block prepared.
	block1AckLast
	// block1AckRepeated repeats the acknowledgement that the last block
	// answered, e.g. after that block was lost.
	block1AckRepeated
	// block1AckStale acknowledges a block before.
	block1AckStale
	// block1AckAhead acknowledges a block not sent yet.
	block1AckAhead
)

// isDuplicateACK reports whether r, which acknowledges the block before the
// last one, is a duplicate ACK: it matches no outstanding message, or, as
// messages may be handled concurrently and the duplicate may come first, it
// has the message ID of the ACK that the last block answered.
func (p *block1Progress) isDuplicateACK(r *pool.Message) bool {
	return isUnmatchedACK(r) ||
		r.Type() == message.Acknowledgement && p.answeredACKSet && p.answeredACK == r.MessageID()
}

// last returns the last block.
func (p *block1Progress) last() block1Block {
	return block1Block{szx: p.szx, start: p.start, end: p.end}
}

// recordFirst records block, the first block of the upload.
func (p *block1Progress) recordFirst(block *pool.Message) {
	value, err := block.GetOptionUint32(message.Block1)
	if err != nil {
		return
	}
	szx, num, more, err := DecodeBlockOption(value)
	if err != nil || !more {
		// A block that holds the whole body, e.g. a BERT one, is no upload.
		return
	}
	size, err := block.BodySize()
	if err != nil {
		return
	}
	p.set, p.szx, p.start, p.end = true, szx, num*szx.Size(), num*szx.Size()+size
}

// classify reports what ack, the Block1 option of an acknowledgement, refers
// to, and the size it asks for; see block1Block.identifiedBy. One that refers
// to no block sent is placed by the offset its number gives in its own size.
func (p *block1Progress) classify(ack uint32) (block1AckKind, SZX) {
	szx, num, _, err := DecodeBlockOption(ack)
	if err != nil {
		return block1AckInvalid, 0
	}
	switch {
	case p.last().identifiedBy(szx, num):
		return block1AckLast, szx
	case p.prevSet && p.prev.identifiedBy(szx, num):
		return block1AckRepeated, szx
	case num*szx.Size() < p.start:
		return block1AckStale, szx
	default:
		return block1AckAhead, szx
	}
}

// continueBlock1 creates the block of sending, a request uploaded in blocks,
// that ack asks for: the block after the last one, of the size ack asks for
// when it is smaller, or, for a repeated acknowledgement, the last block
// again, unless r, the message with ack, is a duplicate ACK message. The
// progress is recorded only once the block is created, so an acknowledgement
// whose block could not be read from the body may be repeated. The caller
// holds sending.mutex.
func (b *BlockWise[C]) continueBlock1(sending *sendingMessage, r *pool.Message, ack uint32, maxSZX SZX, maxMessageSize uint32) (*pool.Message, bool, error) {
	p := &sending.block1
	kind, askedSZX := p.classify(ack)
	off := p.end
	switch kind {
	case block1AckLast:
	case block1AckRepeated:
		if p.isDuplicateACK(r) {
			// A duplicate ACK, or the ACK of a retransmission. The ACK it
			// repeats got the last block, a Confirmable message, which the
			// transport retransmits if it is lost (RFC 7252 section 4.2).
			// The last block sent again, as a new message, would get an ACK
			// of its own, which would repeat the block after it too, and so
			// each block of the rest. The ACK of the last block itself
			// ended its retransmission, so that block is sent again.
			return nil, false, errBlock1AckIgnored
		}
		// The last block again.
		off = p.start
	case block1AckStale:
		return nil, false, errBlock1AckIgnored
	case block1AckAhead:
		return nil, false, errBlock1NotSent
	default:
		return nil, false, fmt.Errorf("invalid Block1 option(%v)", ack)
	}
	// In the size the peer asks for: a peer may only ask for smaller blocks.
	szx := min(getSzx(askedSZX, maxSZX), p.szx)
	size, err := sending.BodySize()
	if err != nil {
		return nil, false, payloadSizeError(err)
	}
	if off >= size {
		// The last block of the body was acknowledged: nothing follows it.
		return nil, false, errBlock1AckIgnored
	}
	sendMessage, more, err := b.createBlockMessage(sending.Message, szx, off, maxMessageSize)
	if err != nil {
		return nil, false, fmt.Errorf("cannot create sending message: %w", err)
	}
	sent, err := sendMessage.BodySize()
	if err != nil {
		b.cc.ReleaseMessage(sendMessage)
		return nil, false, payloadSizeError(err)
	}
	if kind == block1AckLast {
		p.prev, p.prevSet = p.last(), true
		p.answeredACK, p.answeredACKSet = r.MessageID(), r.Type() == message.Acknowledgement
	}
	p.szx, p.start, p.end, p.lastSent = szx, off, off+sent, !more
	return sendMessage, more, nil
}

// errBlock1AckIgnored reports an acknowledgement of a Block1 block that
// selects no block: one of a block before the last one, whose next block was
// already sent, one in a duplicate ACK message, or one of the last block of
// the body. It is not an error of the peer, so it is not reported.
var errBlock1AckIgnored = errors.New("the Block1 acknowledgement selects no block")

// errBlock1NotSent reports an acknowledgement of a Block1 block that was not
// sent yet. No block is sent, and the upload stays where it is. A peer can
// send it at will, so it is not reported.
var errBlock1NotSent = errors.New("the acknowledged Block1 block was not sent")

// isFetchObservationResponse reports whether sending is a response of a FETCH
// observation: a notification or the final response that ended it. Only those
// are stored with Observe; the field is set before the transfer is stored.
func isFetchObservationResponse(sending *sendingMessage) bool {
	return sending.observation
}

// observeContinuation identifies the notification that a continuation request
// fetches the rest of: the token of its observation, the observation instance
// the request for the token was bound to when the notification arrived (see
// observationinstance), the Observe value of its first block and its
// authenticated sequence number, if any (see
// observation.SetAuthenticatedSequenceNumber), and whether the transport
// matched that block by message ID to a request of its own. It is
// immutable once created, except for restarts, which has a lock of its own, so
// it is shared without a lock by the entry of the continuation and the blocks
// of its transfer.
type observeContinuation struct {
	token              message.Token
	observation        any
	observe            uint32
	matchedByMessageID bool
	// answersRegistration is that of the first block.
	answersRegistration bool
	authenticated       bool
	sequence            uint64
	// ofRequest is set when the continuation fetches the rest of the
	// response to a request of a Do, such as a deregistration, rather than
	// of a notification of an observation: it is the wait of that Do, done
	// once the Do returned.
	ofRequest *responseFailure
	// fetchEnded is set when the response may complete the registration of
	// its observation: it tells the registration, at most once, that the
	// response was delivered or will not be (see endFetch).
	fetchEnded func()
	// restarts counts the requests for the first block sent while no transfer
	// is stored, see continuingRequests.
	restarts blockRequests
}

// endFetch tells the registration that waits for the response whose rest the
// continuation c, if any, fetches that the response was delivered or will not
// be; a refusal kept meanwhile then ends the wait (see
// observationinstance.Registration). Whoever claims the continuation calls
// it, after it delivered the response, if it does.
func (c *observeContinuation) endFetch() {
	if c != nil && c.fetchEnded != nil {
		c.fetchEnded()
	}
}

// beginRegistrationFetch tells the registration that waits for the response to
// sentRequest, if any, that the rest of the response whose first block is r is
// fetched. It returns the function that tells it, at most once, that the
// response was delivered or will not be, or nil when no registration counts
// the response. It is called before the transfer is stored, so that a refusal
// never misses a response that may still complete the registration. A block
// that OSCORE has not verified yet counts too, as an authentic one of OSCORE
// Outer Block-wise looks the same; its transfer expires, and one that starts
// after a refusal does not count (see
// observationinstance.Registration.BeginFetch).
func beginRegistrationFetch(r, sentRequest *pool.Message) func() {
	if sentRequest == nil {
		return nil
	}
	registration := observationinstance.RegistrationOf(sentRequest.Context())
	if registration == nil || !registration.BeginFetch(isUnverifiedBlock(r, sentRequest)) {
		return nil
	}
	return sync.OnceFunc(registration.EndFetch)
}

// answersReturnedDo reports whether the continuation fetches the rest of the
// response to a request of a Do that has returned. Nothing waits for that
// response any longer, and a later request or observation may reuse its
// token, so it is dropped rather than delivered by the token.
func (c *observeContinuation) answersReturnedDo() bool {
	return c.ofRequest != nil && c.ofRequest.Returned()
}

// markNotification gives msg, the representation fetched by the continuation,
// the token of its observation and the Observe value of the notification's
// first block (RFC 7959 section 2.6), and binds it to the observation
// instance, if known. The responses to the continuation need not carry
// Observe, and without it the observation would take msg for the response
// that ends it (RFC 7641 section 3.2). The binding keeps msg from a later
// observation that reuses the token: the observation handler delivers it only
// to that instance, and only while it is active. Like a reassembled response,
// msg is matched by message ID if the first block is, whichever reply to the
// continuation completes it: a piggybacked response to a deregistration that
// carries Observe is not taken for a late notification (see
// deregistration.IsLateNotification), and a notification still is. Like a
// reassembled response, msg also keeps the authenticated sequence number of
// the first block, if any: a reply to the continuation has none of its own,
// and an observation over OSCORE orders its notifications by it. The rest of
// the response to a request of a Do is marked as such (see
// observationinstance.WithoutObservation) and bound to the wait of that Do:
// it goes to that Do only, and is dropped once the Do returned, rather than
// delivered to an observation or a later Do that reuses the token since. The
// check of answersReturnedDo before msg is passed on only spares the work: the
// Do may return right after it, so the handler that takes msg by its token
// checks the binding again in the same step (see
// observationinstance.ReturnedDo). The Do counts as returned already once it
// stops waiting, before it removes its handler (see EndResponseWait).
func (c *observeContinuation) markNotification(msg *pool.Message) {
	msg.SetToken(c.token)
	msg.SetObserve(c.observe)
	msg.SetMatchedByMessageID(c.matchedByMessageID)
	msg.SetAnswersRegistration(c.answersRegistration)
	if c.authenticated {
		observation.SetAuthenticatedSequenceNumber(msg, c.sequence)
	}
	switch {
	case c.observation != nil:
		msg.SetContext(observationinstance.With(msg.Context(), c.observation))
	case c.ofRequest != nil:
		msg.SetContext(observationinstance.WithoutObservation(msg.Context(), c.ofRequest))
	}
}

// deliverAsNotification makes msg, the representation fetched by the
// continuation of a notification, that notification; see markNotification.
func deliverAsNotification(msg *pool.Message, block receivedBlock) {
	if block.blockType != message.Block2 || block.continuation == nil {
		return
	}
	block.continuation.markNotification(msg)
}

// isObserveRegistration reports whether req registers an observation
// (RFC 7641 section 3.1).
func isObserveRegistration(req *pool.Message) bool {
	if req == nil {
		return false
	}
	obs, err := req.Observe()
	return err == nil && obs == 0
}

func isObserveResponse(msg *pool.Message) bool {
	_, err := msg.GetOptionUint32(message.Observe)
	if err != nil {
		return false
	}
	return codes.IsResponseClassCode(msg.Code())
}

// qBlockObservationReplacedBy returns the function to call once response, a
// separate one that is about to be written, was sent. If response registers an
// observation without Q-Block, it ends the Q-Block observation of the token,
// but not one that is registered while response is written.
func (b *BlockWise[C]) qBlockObservationReplacedBy(response *pool.Message, remoteAddr net.Addr) func() {
	order := b.qblock.RegistrationOrder(0)
	if !registersObservation(response) || !b.qblock.AnswersRegistration(response, remoteAddr) {
		return func() {
			// Nothing is replaced.
		}
	}
	token := response.Token()
	return func() { b.qblock.EndReplacedQBlockObservation(token, remoteAddr, order) }
}

// registersObservation reports whether response, that to an Observe
// registration, registers the observation (RFC 7641 section 4.1).
func registersObservation(response *pool.Message) bool {
	return isObserveResponse(response) && response.Code() < codes.BadRequest
}

func (b *BlockWise[C]) startSendingMessage(w *responsewriter.ResponseWriter[C], maxSZX SZX, maxMessageSize, block uint32, exchangeKey blockwiseKey, match sendingMatch) error {
	_, err := b.startSendingMessageWithdrawable(w, maxSZX, maxMessageSize, block, exchangeKey, match)
	return err
}

// startSendingMessageWithdrawable is startSendingMessage that also returns,
// unless nil, the function that removes the transfer it stored, while it is
// still stored.
func (b *BlockWise[C]) startSendingMessageWithdrawable(w *responsewriter.ResponseWriter[C], maxSZX SZX, maxMessageSize, block uint32, exchangeKey blockwiseKey, match sendingMatch) (func(), error) {
	// No block of the response carries it: echoFinalBlock1 adds the right one.
	blockoptions.RemoveResponseBlock1(w.Message())
	if !match.supersedesObservation {
		_, withdraw, err := b.startSendingTransferWithdrawable(w, maxSZX, maxMessageSize, block, exchangeKey, match)
		return withdraw, err
	}
	token := append(message.Token(nil), w.Message().Token()...)
	attempted, withdraw, err := b.startSendingTransferWithdrawable(w, maxSZX, maxMessageSize, block, exchangeKey, match)
	if !attempted {
		// The response is sent without a transfer, e.g. in one message, so
		// the transfers it supersedes go now: those of its registration and
		// older ones, not those of a registration made meanwhile, as when
		// it is stored.
		b.invalidateFetchObservationTransfersUpTo(newFetchObservation(match.endpoint, token, match.identity), match.generation)
	}
	return withdraw, err
}

// storedTransferCollision returns the error of a response whose transfer
// cannot be stored because the key holds existing.
func storedTransferCollision(existing *sendingMessage, match sendingMatch, original, first *pool.Message) error {
	if existing.trackedRequest {
		// The key holds a request this endpoint sent with the same token,
		// which must neither be replaced nor resumed. The response already in
		// w is a freshly generated representation (RFC 7959 section 2.4):
		// a GET or DELETE sends it without storing the transfer, as its
		// continuations regenerate it. A continuation of a method with a
		// body, FETCH included, gets 4.08 instead of regenerating, so its
		// response is refused rather than announcing blocks that cannot be
		// served.
		if isBodyMethod(match.code) {
			return errBlock2TransferKeyHeldByRequest
		}
		return nil
	}
	existing.mutex.Lock()
	defer existing.mutex.Unlock()
	if existing.identity != match.identity {
		// Identity comparison is the security boundary; the scoped exchange
		// key is only a lookup optimization, so a hash collision cannot resume
		// or overwrite another identity's transfer.
		// The transfer stored under this key answers a request of another
		// OSCORE identity, so it must neither be replaced nor resumed. The
		// response already in w is a freshly generated representation (RFC
		// 7959 section 2.4); send it without storing the transfer.
		if isBodyMethod(match.code) {
			// Continuation of a method with a request body cannot regenerate
			// its representation safely: replaying a later block would repeat
			// the application operation. Reject instead of announcing a partial
			// response that cannot be completed.
			return ErrBlock2TransferIdentityMismatch
		}
		return nil
	}
	return fmt.Errorf("cannot add message (%v) to sending message cache: message(%v) with token(%v) already exist", original, existing.Message, first.Token())
}

// errBlock2TransferKeyHeldByRequest reports that the response of a method
// with a body cannot be stored for its Block2 continuations because its key holds
// a request this endpoint sent: its later blocks could be served only by
// repeating the request.
var errBlock2TransferKeyHeldByRequest = errors.New("Block2 transfer key holds a request sent by this endpoint")

// createFirstSendingMessage returns the first block of msg, and whether more
// blocks follow, or nil when msg fits in one block and is sent as it is. For a
// response, block is the Block2 option of the request, and protected tells
// whether OSCORE protects the exchange. A request with a body
// starts with its Block1 block 0 (RFC 7959 section 2.3): createSendingMessage
// gives the block after the one a 2.31 Continue acknowledged, so it is used
// only for the later blocks.
func (b *BlockWise[C]) createFirstSendingMessage(msg *pool.Message, maxSZX SZX, maxMessageSize, block uint32, protected bool) (*pool.Message, bool, error) {
	payloadSize, err := msg.BodySize()
	if err != nil {
		return nil, false, payloadSizeError(err)
	}
	if payloadSize < maxSZX.Size() {
		return nil, false, nil
	}
	if isRequestCode(msg.Code()) && !isBodyMethod(msg.Code()) {
		// As in Do: it is sent as it is, or refused.
		_, errW := withoutBlock1(msg, payloadSize, maxSZX, maxMessageSize)
		return nil, false, errW
	}
	if !isRequestCode(msg.Code()) {
		return b.createFirstResponseBlock(msg, maxSZX, maxMessageSize, block, protected)
	}
	first, err := b.prepareSendingRequest(msg, maxSZX, maxMessageSize)
	if err != nil {
		return nil, false, fmt.Errorf("handleSendingMessage: cannot create sending message: %w", err)
	}
	if first == msg {
		return nil, false, nil
	}
	// A BERT block 0 may hold the whole body.
	block1, err := first.GetOptionUint32(message.Block1)
	if err != nil {
		b.cc.ReleaseMessage(first)
		return nil, false, fmt.Errorf("handleSendingMessage: cannot get Block1 option: %w", err)
	}
	_, _, more, err := DecodeBlockOption(block1)
	if err != nil {
		b.cc.ReleaseMessage(first)
		return nil, false, fmt.Errorf("handleSendingMessage: cannot decode Block1 option: %w", err)
	}
	return first, more, nil
}

// createFirstResponseBlock returns the block of the response msg that block
// asks for, and whether more blocks follow. A 2.05 response that is sent in
// more than one block, and with OSCORE any response, gets an ETag (see
// ensureBlock2ETag); one that fits in the block asked for is sent without one,
// as it is not a transfer.
func (b *BlockWise[C]) createFirstResponseBlock(msg *pool.Message, maxSZX SZX, maxMessageSize, block uint32, protected bool) (*pool.Message, bool, error) {
	first, more, err := b.createSendingMessage(msg, maxSZX, maxMessageSize, block)
	if err != nil {
		return nil, false, fmt.Errorf("handleSendingMessage: cannot create sending message: %w", err)
	}
	if !more {
		if _, num, _, errD := DecodeBlockOption(block); errD == nil && num == 0 {
			return first, more, nil
		}
	}
	added, err := ensureBlock2ETag(msg, protected)
	if err != nil || !added {
		if err != nil {
			b.cc.ReleaseMessage(first)
			return nil, false, err
		}
		return first, more, nil
	}
	// The ETag takes room in each block, so the block is created again.
	b.cc.ReleaseMessage(first)
	first, more, err = b.createSendingMessage(msg, maxSZX, maxMessageSize, block)
	if err != nil {
		return nil, false, fmt.Errorf("handleSendingMessage: cannot create sending message: %w", err)
	}
	return first, more, nil
}

// startSendingTransfer is startSendingMessage. It reports whether it tried to
// store the response as a transfer of a FETCH observation.
func (b *BlockWise[C]) startSendingTransfer(w *responsewriter.ResponseWriter[C], maxSZX SZX, maxMessageSize, block uint32, exchangeKey blockwiseKey, match sendingMatch) (bool, error) {
	attempted, _, err := b.startSendingTransferWithdrawable(w, maxSZX, maxMessageSize, block, exchangeKey, match)
	return attempted, err
}

// startSendingTransferWithdrawable is startSendingTransfer that also returns,
// unless nil, the function that removes the transfer it stored, while it is
// still stored: a newer transfer stored under its key meanwhile stays.
func (b *BlockWise[C]) startSendingTransferWithdrawable(w *responsewriter.ResponseWriter[C], maxSZX SZX, maxMessageSize, block uint32, exchangeKey blockwiseKey, match sendingMatch) (bool, func(), error) {
	sendingMessage, more, err := b.createFirstSendingMessage(w.Message(), maxSZX, maxMessageSize, block, match.identity.protected)
	if err != nil || sendingMessage == nil {
		return false, nil, err
	}
	// The first block answers the same request as the response, so it keeps a
	// control message the handler set; later blocks answer other requests.
	sendingMessage.SetControlMessage(w.Message().ControlMessage())
	originalSendingMessage := w.Swap(sendingMessage)
	if sentWithoutTransfer(w.Message(), more, match) {
		b.cc.ReleaseMessage(originalSendingMessage)
		return false, nil, nil
	}
	if err = keepBodyOfTransfer(originalSendingMessage, match); err != nil {
		b.cc.ReleaseMessage(originalSendingMessage)
		return false, nil, err
	}
	expire := b.transferExpiration(sendingMessage.Context())
	sending := newSendingMessage(originalSendingMessage)
	sending.matchingKey.Store(match.key)
	sending.payload = match.payload
	sending.requestTag = match.requestTag
	sending.payloadOptions = match.payloadOptions
	sending.requestCode = match.code
	sending.endpoint = match.endpoint
	sending.identity = match.identity
	sending.local = match.local
	sending.tokenless = match.tokenless
	sending.requestKey = match.key
	sending.answered = match.answered
	if match.awaitAdmission {
		// Until the transport admits the first block in w, which carries
		// the function that admits the transfer.
		sending.awaitingAdmission = true
		sendingMessage.SetContext(responseadmission.WithAdmit(sendingMessage.Context(), func() error {
			return b.admitTransfer(sending)
		}))
	}
	if isRequestCode(sendingMessage.Code()) {
		b.recordRequest(sending, sendingMessage)
	}
	if isObserveResponse(w.Message()) || match.endsObservation {
		// A FETCH Observe response, GET ones returned above, or the final
		// response of a FETCH observation, which is stored as a notification.
		sending.observation = true
		sending.observationToken = string(w.Message().Token())
		sending.generation = match.generation
		element := b.newFetchNotificationElement(exchangeKey, sending, expire)
		stored, errStore := b.storeNotificationTransferElement(exchangeKey, element, match, more)
		if !stored {
			return true, nil, errStore
		}
		return true, func() {
			// It is stored under one of the two keys.
			b.deleteSendingMessageIfCurrent(exchangeKey, element)
			b.deleteSendingMessageIfCurrent(notificationExchangeKey(exchangeKey), element)
		}, errStore
	}
	el, loaded, err := b.storeSendingTransfer(exchangeKey, sending, expire, match)
	if err != nil {
		b.cc.ReleaseMessage(originalSendingMessage)
		if !more && errors.Is(err, ErrSendingMessagesCacheFull) {
			// The block in w is the last one: there is nothing to resume.
			return false, nil, nil
		}
		return false, nil, fmt.Errorf("cannot store sending message: %w", err)
	}
	if loaded {
		defer b.cc.ReleaseMessage(originalSendingMessage)
		return false, nil, storedTransferCollision(el.Data(), match, originalSendingMessage, sendingMessage)
	}
	sending.mutex.Lock()
	if !sending.matchingKey.Load().isZero() {
		b.indexBlock2Transfer(exchangeKey, sending, block2PositionOf(sending))
	}
	sending.mutex.Unlock()
	b.bindWrittenRequest(exchangeKey, el)
	return false, func() { b.deleteSendingMessageIfCurrent(exchangeKey, el) }, nil
}

// recordRequest records in sending, before it is stored, what the upload of its
// request starts with: first, its first block, and the registration it is of.
func (b *BlockWise[C]) recordRequest(sending *sendingMessage, first *pool.Message) {
	sending.block1.recordFirst(first)
	sending.protectedRequest = sending.HasOption(message.OSCORE)
	if observe, err := sending.Observe(); err == nil && observe == 0 {
		sending.failRegistration = b.registrationWaitFailer(sending.Token())
	}
}

// transferExpiration returns when the transfer of a message with ctx expires.
func (b *BlockWise[C]) transferExpiration(ctx context.Context) time.Time {
	if expire, ok := ctx.Deadline(); ok {
		return expire
	}
	return time.Now().Add(b.expiration)
}

// keepBodyOfTransfer gives msg, which is about to be stored for its next
// blocks, a copy of its body when the application may reuse the body before
// they are sent. Another body is not copied: many clients may each start the
// transfer of a large one.
func keepBodyOfTransfer(msg *pool.Message, match sendingMatch) error {
	if !match.bodyReused {
		return nil
	}
	body, err := msg.ReadBody()
	if err != nil {
		return fmt.Errorf("cannot copy body of response: %w", err)
	}
	msg.SetBody(bytes.NewReader(body))
	return nil
}

// storeSendingTransfer stores sending under exchangeKey; see
// storeSendingMessageLimited. A local request replaces the transfer of a
// request written with WriteMessage whose last block was sent and that waits
// only for its final response: e.g. a tokenless request, whose key is that of
// its peer, or a token the application reused, does not wait for one that
// got no response, e.g. a non-confirmable one, until it expires.
func (b *BlockWise[C]) storeSendingTransfer(exchangeKey blockwiseKey, sending *sendingMessage, expire time.Time, match sendingMatch) (*cache.Element[*sendingMessage], bool, error) {
	limited := !match.reserved && !match.local
	el, loaded, err := b.storeSendingMessageLimited(exchangeKey, sending, expire, limited)
	if err == nil && loaded && match.local && b.dropFinishedUpload(exchangeKey, el) {
		return b.storeSendingMessageLimited(exchangeKey, sending, expire, limited)
	}
	return el, loaded, err
}

// dropFinishedUpload removes the transfer in el, stored under exchangeKey,
// when it is of a request written with WriteMessage whose last block was
// sent, and reports whether it did.
func (b *BlockWise[C]) dropFinishedUpload(exchangeKey blockwiseKey, el *cache.Element[*sendingMessage]) bool {
	existing := el.Data()
	// local and trackedRequest are set before the transfer is stored and do
	// not change, so they are read without the mutex.
	if !existing.local || existing.trackedRequest {
		return false
	}
	existing.mutex.Lock()
	finished := existing.Message != nil && isRequestCode(existing.Code()) && existing.block1.lastSent
	existing.mutex.Unlock()
	if !finished {
		return false
	}
	b.dropWrittenRequest(exchangeKey, el)
	return true
}

// bindWrittenRequest ties the transfer of a request written with WriteMessage,
// stored in el under exchangeKey, to the context of the request: once the
// application gives up on the request, e.g. it cancels the registration of an
// observation or closes the connection, no more blocks of it are sent on a
// 2.31 Continue. forgetSendingMessage unregisters it.
func (b *BlockWise[C]) bindWrittenRequest(exchangeKey blockwiseKey, el *cache.Element[*sendingMessage]) {
	sending := el.Data()
	if !sending.local || sending.trackedRequest {
		return
	}
	sending.mutex.Lock()
	defer sending.mutex.Unlock()
	if sending.Message == nil {
		return
	}
	// The function runs in its own goroutine, so it may wait for the mutex.
	stop := context.AfterFunc(sending.Context(), func() {
		b.dropWrittenRequest(exchangeKey, el)
	})
	if !sending.stopContext.CompareAndSwap(nil, &stop) {
		// The transfer was removed meanwhile, e.g. it expired.
		stop()
	}
}

// stopContextRemoved marks in sendingMessage.stopContext a transfer that was
// removed, so no function is registered for it afterwards.
var stopContextRemoved = new(func() bool)

// sentWithoutTransfer reports whether first, the first block of a message, is
// sent without storing its transfer. GET Observe clients can retrieve a
// notification representation with a new GET, while FETCH continuations need
// the response body because they do not repeat the FETCH payload. A request
// whose first block is its last one, e.g. a BERT block that holds the whole
// body, has nothing more to send: storing it would only keep its token from a
// later request, such as the deregistration of an observation.
func sentWithoutTransfer(first *pool.Message, more bool, match sendingMatch) bool {
	if isRequestCode(first.Code()) {
		return !more
	}
	return isObserveResponse(first) && match.code != codes.FETCH
}

// storeNotificationTransfer stores the transfer of sending, a FETCH
// notification or final response of a FETCH observation, which more blocks
// follow when more is set. When it is not stored because both keys hold
// requests or transfers of other observations with the same token, the
// notification is sent without being resumable, as a GET notification is.
// When only no entry is free, one in more than one block is not sent: its
// blocks could not be retrieved (RFC 7959 section 2.6).
func (b *BlockWise[C]) storeNotificationTransfer(exchangeKey blockwiseKey, sending *sendingMessage, expire time.Time, match sendingMatch, more bool) error {
	_, err := b.storeNotificationTransferElement(exchangeKey, b.newFetchNotificationElement(exchangeKey, sending, expire), match, more)
	return err
}

// storeNotificationTransferElement is storeNotificationTransfer of the
// transfer in element, made by newFetchNotificationElement. It also reports
// whether element was stored.
func (b *BlockWise[C]) storeNotificationTransferElement(exchangeKey blockwiseKey, element *cache.Element[*sendingMessage], match sendingMatch, more bool) (bool, error) {
	sending := element.Data()
	stored, err := b.storeFetchNotificationFor(exchangeKey, element, match)
	if !stored {
		b.cc.ReleaseMessage(sending.Message)
	}
	if err != nil && more {
		return stored, fmt.Errorf("cannot store notification: %w", err)
	}
	if errors.Is(err, ErrSendingMessagesCacheFull) && match.supersedesObservation {
		// It is sent whole, so a continuation must not get a later block of
		// the representation it replaces (RFC 7959 section 2.6).
		b.invalidateFetchObservationTransfersUpTo(fetchObservationOf(sending), match.generation)
	}
	return stored, nil
}

func (b *BlockWise[C]) getSentRequest(exchangeKey blockwiseKey, token message.Token, remoteAddr net.Addr) *pool.Message {
	request, _, _ := b.getSentRequestWithEndpointStatus(exchangeKey, token, remoteAddr)
	return request
}

// getSentRequestWithEndpointStatus pairs tracked requests by exchange and peer.
// The peer check intentionally rejects a response whose observed source differs
// from the request destination, which can happen when a proxy changes the return
// path or source address. When the request fetches the rest of a notification,
// that notification is returned too.
func (b *BlockWise[C]) getSentRequestWithEndpointStatus(exchangeKey blockwiseKey, token message.Token, remoteAddr net.Addr) (*pool.Message, bool, *observeContinuation) {
	sent := b.getSentRequestOfResponse(nil, exchangeKey, token, remoteAddr)
	return sent.request, sent.endpointMismatch, sent.continuation
}

// sentRequestLookup is the result of looking up the request of ours that a
// received response answers.
type sentRequestLookup struct {
	// request is a copy of the request, or nil. The caller releases it.
	request *pool.Message
	// endpointMismatch is set when a request was found for another peer.
	endpointMismatch bool
	// continuation is the notification whose rest the request fetches, or nil.
	continuation *observeContinuation
	// entry is the entry of the sending cache whose request was copied, nil
	// for a request found outside of it: it identifies that request, also once
	// another request reuses its exchange key (see currentRequestEntry).
	entry *sendingMessage
	// released is set when the response answers no request in flight.
	released bool
	// partial is set when the response is a block of a late notification that
	// cannot be completed (see requestOfLateBlock).
	partial bool
}

// getSentRequestOfResponse is getSentRequestWithEndpointStatus for r, a
// received response, or nil. When r answers no request in flight (see
// answersNoRequestInFlight), it returns no request and reports released, also
// when none is found, as when the Do that r answers returned after the
// transport dispatched r. That is checked after the lookup, so if it finds
// the request of a later Do that reuses the token, or none as the Do removed
// it, r is found released already (see releasedWithoutRequest for a Do whose
// request expired).
func (b *BlockWise[C]) getSentRequestOfResponse(
	r *pool.Message, exchangeKey blockwiseKey, token message.Token, remoteAddr net.Addr,
) sentRequestLookup {
	if value := b.sendingMessagesCache.Load(exchangeKey); value != nil {
		if sent, tracked := b.trackedSentRequestOfResponse(r, value.Data(), remoteAddr); tracked {
			return sent
		}
	}
	msg, mismatch := b.getSentRequestFromOutsideOrEmpty(token)
	if msg == nil {
		return sentRequestLookup{endpointMismatch: mismatch, released: r != nil && releasedWithoutRequest(r)}
	}
	if r != nil && answersNoRequestInFlight(r) {
		b.cc.ReleaseMessage(msg)
		return sentRequestLookup{released: true}
	}
	return sentRequestLookup{request: msg, endpointMismatch: mismatch}
}

// currentRequestEntry returns the entry of the request tracked under
// exchangeKey now, nil when there is none. trackedRequest is set before the
// entry is stored and never changes, so it is read without the mutex, which
// a body read may hold.
func (b *BlockWise[C]) currentRequestEntry(exchangeKey blockwiseKey) *sendingMessage {
	value := b.sendingMessagesCache.Load(exchangeKey)
	if value == nil || !value.Data().trackedRequest {
		return nil
	}
	return value.Data()
}

// releasedWithoutRequest reports whether r, for which no request was found,
// answers no request in flight. That includes a response whose Do has passed
// the deadline of its request but has not returned yet, as its goroutine is
// still to wake up: its entry, which expires at that deadline, is gone, so r
// cannot be paired. The Do still has its response handler then, so r is marked
// as answering no request in flight: the Do must not take a single block for
// the whole response. A response that needs no pairing is not affected: the Do
// may still take it.
func releasedWithoutRequest(r *pool.Message) bool {
	if answersNoRequestInFlight(r) {
		return true
	}
	if observationinstance.ForNoObservation(r.Context()) || !observationinstance.ExpiredDo(r.Context()) {
		return false
	}
	r.SetContext(observationinstance.WithReturnedExchange(r.Context()))
	return true
}

// trackedSentRequestOfResponse is getSentRequestOfResponse for sending, the
// entry found under the key of r. It reports tracked when sending is a request
// that we track: the result is then that of the lookup.
func (b *BlockWise[C]) trackedSentRequestOfResponse(
	r *pool.Message, sending *sendingMessage, remoteAddr net.Addr,
) (_ sentRequestLookup, tracked bool) {
	sending.mutex.Lock()
	defer sending.mutex.Unlock()
	if sending.Message == nil || !sending.trackedRequest {
		return sentRequestLookup{}, false
	}
	// The same cache also stores outgoing Block2 responses, which must not
	// match incoming replies.
	if sending.peerEndpoint != "" && (remoteAddr == nil || sending.peerEndpoint != remoteAddr.String()) {
		return sentRequestLookup{endpointMismatch: true}, true
	}
	if r != nil && answersNoRequestInFlight(r) {
		return sentRequestLookup{released: true}, true
	}
	return sentRequestLookup{
		request:      b.cloneMessage(sending.Message),
		continuation: sending.continuationOf,
		entry:        sending,
	}, true
}

func (b *BlockWise[C]) getSentRequestFromOutsideOrEmpty(token message.Token) (*pool.Message, bool) {
	if len(token) == 0 {
		return nil, false
	}
	globalRequest, ok := b.getSentRequestFromOutside(token)
	if !ok || globalRequest == nil {
		return nil, false
	}
	// The outside lookup may be keyed by a token hash; pair only a request that
	// carries exactly this token (RFC 7252 §5.3.2).
	if !bytes.Equal(globalRequest.Token(), token) {
		b.cc.ReleaseMessage(globalRequest)
		return nil, false
	}
	return globalRequest, false
}

func (b *BlockWise[C]) handleObserveResponse(sentRequest, first *pool.Message, remoteAddr net.Addr) (message.Token, time.Time, error) {
	// https://tools.ietf.org/html/rfc7959#section-2.6 - performs GET with new token.
	if sentRequest == nil {
		return nil, time.Time{}, errors.New("observation is not registered")
	}
	token, err := message.GetToken()
	if err != nil {
		return nil, time.Time{}, fmt.Errorf("cannot get token for create GET request: %w", err)
	}
	validUntil := time.Now().Add(b.expiration) // context of observation can be expired.
	bwSentRequest := b.cloneMessage(sentRequest)
	bwSentRequest.SetToken(token)
	sending := newSendingMessage(bwSentRequest)
	sending.trackedRequest = true
	// A Do, or the registration of an observation, waiting for the first
	// notification still learns of its rejection under the new token.
	sending.fail = b.responseWaitFailer(bwSentRequest.Context(), rejectedResponse{observed: true})
	instance, _ := observationinstance.From(sentRequest.Context())
	observe, _ := first.Observe()
	sequence, authenticated := observation.AuthenticatedSequenceNumber(first.Context())
	sending.continuationOf = &observeContinuation{
		token:               append(message.Token{}, sentRequest.Token()...),
		observation:         instance,
		observe:             observe,
		matchedByMessageID:  first.MatchedByMessageID(),
		answersRegistration: first.AnswersRegistration(),
		authenticated:       authenticated,
		sequence:            sequence,
	}
	if instance == nil {
		sending.continuationOf.ofRequest = responseFailureOf(bwSentRequest.Context())
	}
	sending.continuationOf.fetchEnded = beginRegistrationFetch(first, sentRequest)
	if remoteAddr != nil {
		sending.peerEndpoint = remoteAddr.String()
	}
	_, loaded, err := b.storeSendingMessage(tokenExchangeKey(token), sending, validUntil)
	if err != nil {
		sending.continuationOf.endFetch()
		b.cc.ReleaseMessage(bwSentRequest)
		return nil, time.Time{}, fmt.Errorf("cannot store observation request: %w", err)
	}
	if loaded {
		sending.continuationOf.endFetch()
		b.cc.ReleaseMessage(bwSentRequest)
		return nil, time.Time{}, errors.New("cannot process message: message with token already exist")
	}
	return token, validUntil, nil
}

func (b *BlockWise[C]) getValidUntil(block receivedBlock, sentRequest *pool.Message) time.Time {
	if block.blockType == message.Block2 && b.isWaitingWithoutDeadline(block.exchangeKey) {
		return time.Time{}
	}
	validUntil := time.Now().Add(b.expiration)
	// Block1 blocks come in a request of the peer: a request of ours that
	// happens to use the same token does not bound its transfer, which
	// belongs to the peer's request (RFC 7959 section 2.5) and expires after
	// the configured transfer timeout.
	if sentRequest != nil && block.blockType != message.Block1 {
		if deadline, ok := sentRequest.Context().Deadline(); ok {
			return deadline
		}
	}
	return validUntil
}

func (b *BlockWise[C]) isWaitingWithoutDeadline(exchangeKey blockwiseKey) bool {
	value := b.sendingMessagesCache.Load(exchangeKey)
	return value != nil && value.ValidUntil.Load().IsZero()
}

func getSzx(szx, maxSzx SZX) SZX {
	if szx > maxSzx {
		return maxSzx
	}
	return szx
}

func getPayloadFromCachedReceivedMessage(cachedReceivedMessage *pool.Message) (*memfile.File, int64, error) {
	payloadFile, ok := cachedReceivedMessage.Body().(*memfile.File)
	if !ok {
		return nil, 0, fmt.Errorf("invalid body type(%T) stored in receivingMessagesCache", cachedReceivedMessage.Body())
	}
	payloadSize, err := cachedReceivedMessage.BodySize()
	if err != nil {
		return nil, 0, payloadSizeError(err)
	}
	return payloadFile, payloadSize, nil
}

// checkReceivedBlock2Match checks that Block2 block r, whose code is not of
// the response class and which checkBlock2Representation therefore does not
// check, belongs to the response of the blocks received before it, held in
// cached: it must have its code and its ETag (see checkReceivedBlock2ETag).
// checkBlock2Representation checks a block of a response-class code, also
// one that follows blocks of another code, and rejects a change of the code
// after block 0 the same way. The exchange key of a response is its token, so it
// does not separate responses with different codes. A mismatch wraps
// ErrBlock2ETagMismatch.
func checkReceivedBlock2Match(r, cached *pool.Message) error {
	if r.Code() != cached.Code() {
		return fmt.Errorf("%w: response code changed from %v to %v", ErrBlock2ETagMismatch, cached.Code(), r.Code())
	}
	return checkReceivedBlock2ETag(r, cached)
}

// checkReceivedBlock2ETag checks that Block2 block r, which
// checkBlock2Representation did not check, has the ETag of the blocks
// received before it, held in cached: both have none, or both have the same
// one, compared as checkBlock2Representation compares them (see block2ETag).
// Blocks of different representations must not be combined (RFC 7959 section
// 2.4), and a mismatch ends the transfer with ErrBlock2ETagMismatch rather
// than starting it again: only checkBlock2Representation restarts a
// transfer, and only within its bounds. A block with the OSCORE option is not
// checked: its ETag is protected inside it, and OSCORE verifies the
// reassembled message.
func checkReceivedBlock2ETag(r, cached *pool.Message) error {
	if r.HasOption(message.OSCORE) {
		return nil
	}
	etag, has := block2ETag(r)
	cachedETag, cachedHas := block2ETag(cached)
	if has == cachedHas && bytes.Equal(etag, cachedETag) {
		return nil
	}
	switch {
	case !cachedHas:
		return fmt.Errorf("%w: block has ETag %x, previous blocks have none", ErrBlock2ETagMismatch, etag)
	case !has:
		return fmt.Errorf("%w: block has no ETag, previous blocks have ETag %x", ErrBlock2ETagMismatch, cachedETag)
	default:
		return fmt.Errorf("%w: block has ETag %x, previous blocks have ETag %x", ErrBlock2ETagMismatch, etag, cachedETag)
	}
}

// checkReceivedBlock1Match checks that Block1 block r may be appended to the
// blocks received before it, held in cached. It must be matchable with them
// (RFC 9175 section 1.1): the same code and the same options, such as
// Uri-Path and ETag, but for Observe, the block-wise options, the OSCORE
// option and the elective NoCacheKey options. It must also have the same
// Request-Tag options, as messages with different lists of them never belong
// to the same operation (RFC 9175 section 3.3). They are compared as the
// exchange key of a Block1 transfer compares them (see
// getRequestExchangeMatchingKey). A mismatch ends the transfer with
// ErrRequestEntityIncomplete. The exchange key of a transfer with a remote
// address already separates such requests, so this matters only for a
// transfer keyed by its token alone.
func checkReceivedBlock1Match(r, cached *pool.Message) error {
	if block1MatchKey(r) == block1MatchKey(cached) {
		return nil
	}
	return fmt.Errorf("%w: block is not matchable with the blocks before it", ErrRequestEntityIncomplete)
}

// block1MatchKey returns the key of the code and options of the Block1 block
// r that getRequestExchangeMatchingKey derives the exchange key from, without
// the remote address.
func block1MatchKey(r *pool.Message) blockwiseKey {
	return getRequestKeyForOptions(r.Code(), r.Options(), "", false, true)
}

// receiveBodySize returns the body size after appending r at off, or Size1 if larger.
func receiveBodySize(r *pool.Message, off int64) (int64, error) {
	size := off
	if r.Body() != nil {
		n, err := r.BodySize()
		if err != nil {
			return 0, payloadSizeError(err)
		}
		size += n
	}
	if size1, err := r.GetOptionUint32(message.Size1); err == nil {
		size = max(size, int64(size1))
	}
	return size, nil
}

// rejectTooLarge responds with 4.13 if appending the Block1 request r at off exceeds
// maxReceiveBodySize, and reports whether it did.
func (b *BlockWise[C]) rejectTooLarge(w *responsewriter.ResponseWriter[C], r *pool.Message, blockType message.OptionID, token message.Token, off int64) (bool, error) {
	if blockType != message.Block1 || b.maxReceiveBodySize <= 0 {
		return false, nil
	}
	size, err := receiveBodySize(r, off)
	if err != nil {
		return false, err
	}
	if size <= b.maxReceiveBodySize {
		return false, nil
	}
	b.sendEntityTooLarge(w, token, r.HasOption(message.OSCORE))
	b.errors(fmt.Errorf("handleReceivedMessage(%v): %w: %v bytes", r, ErrRequestEntityTooLarge, size))
	return true, nil
}

// checkFullBlock verifies that a non-final block carries a full block (RFC 7959 §2.2, RFC 8323 §6).
func checkFullBlock(r *pool.Message, szx SZX) error {
	n, err := r.BodySize()
	if err != nil {
		return payloadSizeError(err)
	}
	if n == szx.Size() || (szx == SZXBERT && n > 0 && n%szx.Size() == 0) {
		return nil
	}
	return fmt.Errorf("%w: non-final block has %v bytes, expected %v", ErrRequestEntityIncomplete, n, szx.Size())
}

func copyToPayloadFromOffset(r *pool.Message, payloadFile *memfile.File, offset int64) (int64, error) {
	copyn, err := payloadFile.Seek(offset, io.SeekStart)
	if err != nil {
		return 0, fmt.Errorf("cannot seek to off(%v) of cached request: %w", offset, err)
	}
	written := int64(0)
	if r.Body() != nil {
		_, err = r.Body().Seek(0, io.SeekStart)
		if err != nil {
			return 0, fmt.Errorf("cannot seek to start of request: %w", err)
		}
		written, err = io.Copy(payloadFile, r.Body())
		if err != nil {
			return 0, fmt.Errorf("cannot copy to cached request: %w", err)
		}
	}
	payloadSize := copyn + written
	err = payloadFile.Truncate(payloadSize)
	if err != nil {
		return 0, fmt.Errorf("cannot truncate cached request: %w", err)
	}
	return payloadSize, nil
}

// acquireMessageGuard waits for mg on behalf of the block that ctx belongs to.
// It does not use the context of the cached message: the block that completes
// a Block1 transfer replaces it, and the block that created it may already
// have finished its exchange.
func acquireMessageGuard(ctx context.Context, mg *messageGuard) error {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := mg.Acquire(ctx, 1); err != nil {
		return fmt.Errorf("processReceivedMessage: cannot lock message: %w: %w", errReceivedBlockWaitAbandoned, err)
	}
	return nil
}

func cachedReceivedMessageGuardByToken[C Client](b *BlockWise[C], exchangeKey blockwiseKey) *messageGuard {
	if e := b.receivingMessagesCache.Load(exchangeKey); e != nil {
		return e.Data()
	}
	return nil
}

// adoptableReceivedMessageGuard returns the transfer under exchangeKey that a
// received block may continue, if it is found. A transfer that a response which
// answers no request in flight anymore started is left behind, e.g. when
// its continuation was not sent, and belongs to no request: it is dropped,
// so that a block of a later request that reuses the token, which looks it
// up by the token, starts a transfer of its own. Any other transfer found
// belongs to a later request when r, the block, answers no request in flight
// anymore: r must not touch it, and errAnswersNoRequestInFlight is returned.
// r was released before that request could start the transfer, so a check once
// the transfer is found is enough.
//
// The final response to the registration of an observation and the response to
// its deregistration may both arrive while Cancel waits, with the same token,
// and their blocks do not belong together. The response to the deregistration
// is the one that Cancel waits for, and the transport may no longer accept the
// rest of the other: it takes the place of a transfer of the other, whose
// blocks that come later are dropped, with errOtherResponseInTransfer.
//
// So it does with a transfer that a response matched by message ID to the
// registration or its refresh started, once r starts the response to the
// deregistration, as startsDeregistration tells: their blocks do not mix, also
// with the same ETag or none.
func (b *BlockWise[C]) adoptableReceivedMessageGuard(r *pool.Message, exchangeKey blockwiseKey, startsDeregistration bool) (_ *messageGuard, found bool, _ error) {
	mg := cachedReceivedMessageGuardByToken(b, exchangeKey)
	if mg == nil {
		return nil, false, nil
	}
	if mg.answersNoRequestInFlight() {
		b.deleteReceivedMessageIfCurrent(exchangeKey, mg)
		return nil, false, nil
	}
	if answersNoRequestInFlight(r) {
		return nil, false, errAnswersNoRequestInFlight
	}
	if !startsDeregistration || !mg.matchedToRegistration {
		if mg.answersRegistration == observationinstance.AnswersRegistration(r.Context()) {
			return mg, true, nil
		}
		if !mg.answersRegistration {
			return nil, false, errOtherResponseInTransfer
		}
	}
	mg.replaced.Store(true)
	b.deleteReceivedMessageIfCurrent(exchangeKey, mg)
	return nil, false, nil
}

func receivedMessageSendingKey(exchangeKey, sendingKey blockwiseKey) blockwiseKey {
	if sendingKey.isZero() {
		return exchangeKey
	}
	return sendingKey
}

// getOrCreateReceivedMessageGuard returns the transfer that r, with block,
// continues, or starts one with r. block.sending is the entry that the started
// transfer belongs to, or nil (see sendingOfBlock): it is removed when the
// transfer expires, unless another entry, e.g. of a later request with the
// token, replaced it.
func (b *BlockWise[C]) getOrCreateReceivedMessageGuard(r *pool.Message, block receivedBlock, validUntil time.Time) (*messageGuard, bool, error) {
	exchangeKey, matchingKey, sending := block.exchangeKey, block.matchingKey, block.sending
	mg, found, errA := b.adoptableReceivedMessageGuard(r, exchangeKey, block.startsDeregistration)
	if errA != nil {
		return nil, false, errA
	}
	if found {
		return mg, false, nil
	}
	msg := b.cc.AcquireMessage(r.Context())
	msg.ResetOptionsTo(r.Options())
	msg.SetToken(r.Token())
	msg.SetSequence(r.Sequence())
	msg.SetBody(memfile.New(make([]byte, 0, 1024)))
	msg.SetCode(r.Code())
	// The reassembled message starts with the metadata of its first block.
	// A reassembled response keeps it, except for the type, which it takes
	// from its last block; it is a piggybacked response if its first block is
	// (see deregistration.IsLateNotification), and its context keeps values
	// that only the first block of a notification carries, such as its
	// authenticated sequence number. A reassembled Block1 request takes the
	// options, token, type, message ID, sequence, context and control message
	// of the block that completes it (see appendReceivedBlock).
	msg.SetMatchedByMessageID(r.MatchedByMessageID())
	msg.SetAnswersRegistration(r.AnswersRegistration())
	identity := blockProtectionIdentityFor(r)
	mg = newRequestGuard(msg, matchingKey, receivedMessageSendingKey(exchangeKey, block.sendingKey), identity)
	firstBlock := r.Context()
	mg.firstBlockReleased = func() bool { return answersNoRequestInFlightContext(firstBlock) }
	mg.answersRegistration = observationinstance.AnswersRegistration(firstBlock)
	mg.matchedToRegistration = r.AnswersRegistration()
	mg.sending = sending
	// Lock before publishing so later blocks cannot overtake the first block.
	if err := acquireMessageGuard(r.Context(), mg); err != nil {
		b.cc.ReleaseMessage(msg)
		return nil, false, err
	}
	mg.fetchEnded = beginRegistrationFetch(r, block.registrationRequest)
	_, loaded, err := b.receivingMessagesCache.LoadOrStoreWithLimit(exchangeKey, cache.NewElement(mg, validUntil, func(d *messageGuard) {
		if d == nil {
			return
		}
		b.block1Transfers.remove(exchangeKey, d)
		if sending != nil {
			b.deleteSendingMessageIfCurrent(d.sendingKey, sending)
		}
		d.endRemovedFetch()
	}), int(b.receivingMessagesCacheMaxEntries.Load()))
	if err != nil || loaded {
		mg.endFetch()
		mg.Release(1)
		b.cc.ReleaseMessage(msg)
		if errors.Is(err, cache.ErrCacheFull) {
			return nil, false, errReceivingMessagesCacheFull
		}
		if err != nil {
			return nil, false, err
		}
		// Another block stored a transfer since the lookup above: look it
		// up again, as it may not be one that r continues.
		return b.getOrCreateReceivedMessageGuard(r, block, validUntil)
	}
	if !matchingKey.isZero() {
		b.block1Transfers.insert(exchangeKey, mg, block1Position{
			matchingKey: matchingKey,
			received:    mg.received.Load(),
			identity:    identity,
		})
	}
	return mg, true, nil
}

func (b *BlockWise[C]) getCachedReceivedMessage(mg *messageGuard, r *pool.Message, block receivedBlock, validUntil time.Time) (*messageGuard, func(), error) {
	locked := false
	if mg == nil {
		var err error
		mg, locked, err = b.getOrCreateReceivedMessageGuard(r, block, validUntil)
		if err != nil {
			return nil, nil, err
		}
	}
	if !locked {
		if err := acquireMessageGuard(r.Context(), mg); err != nil {
			return nil, nil, err
		}
	}
	// While this block waited for the guard, another block may have completed
	// the transfer and handed its message to the handler, or the transfer may
	// have expired or been dropped: its message is no longer the transfer's
	// to use. A guard that is not current never becomes current again, and
	// mg.Message is read only under the guard after this check.
	if cachedReceivedMessageGuardByToken(b, block.exchangeKey) != mg {
		ended := errReceivedTransferEnded
		if mg.completed.Load() {
			ended = errReceivedTransferCompleted
		}
		if locked {
			// This block created the transfer, and it never got to use it:
			// its deadline has already passed, or another block dropped it
			// (see validateReceivedBlockBeforeProcessing). Nobody else reads
			// its message, so return it to the pool.
			b.deleteReceivedMessageIfCurrent(block.exchangeKey, mg)
			b.cc.ReleaseMessage(mg.Message)
		}
		mg.Release(1)
		return nil, nil, fmt.Errorf("block %v: %w", block.num, ended)
	}
	if block.blockType == message.Block2 && validUntil.IsZero() && !b.isWaitingWithoutDeadline(block.exchangeKey) {
		b.deleteReceivedMessageIfCurrent(block.exchangeKey, mg)
		mg.Release(1)
		return nil, nil, errNoPairedRequest
	}
	return mg, func() { mg.Release(1) }, nil
}

type receivedBlock struct {
	exchangeKey blockwiseKey
	matchingKey blockwiseKey
	sendingKey  blockwiseKey
	// sending is the entry under sendingKey that the block belongs to, or
	// nil; see sendingOfBlock.
	sending    *cache.Element[*sendingMessage]
	remoteAddr net.Addr
	token      message.Token
	blockType  message.OptionID
	sizeType   message.OptionID
	identity   blockProtectionIdentity
	szx        SZX
	reqSzx     SZX
	maxSzx     SZX
	num        int64
	more       bool
	// beforeComplete, when set, reports whether the last block of a transfer,
	// which it gets, may complete it; see receivedBlockOptions.
	beforeComplete func(r *pool.Message) bool

	// continuation, when set, is the notification whose rest this Block2
	// transfer fetches; the completed representation is delivered as it.
	continuation *observeContinuation
	// onlyInTransfer is set for a later Block2 block with Observe on the
	// observation token that classifyObserveBlock let through because a
	// transfer started without Observe was there: it is the guard of that
	// transfer, and the block may only continue it. Found without it, as
	// when no transfer or a newer one is under the token, the block is
	// dropped, as it would have been had it come once the transfer had ended.
	onlyInTransfer *messageGuard
	// requestEntry is the entry of the request of ours that this Block2
	// block was found to answer, nil for none or for a request found outside
	// of the sending cache.
	requestEntry *sendingMessage
	// registrationRequest is the request of ours that a Block2 transfer
	// started by this block answers, whose registration, if any, waits for
	// it; nil for the transfer of a continuation, which tells the
	// registration itself (see beginRegistrationFetch).
	registrationRequest *pool.Message
	// startsDeregistration is set for a Block2 block 0 that answers a
	// deregistration. A late notification is told before (see
	// sentRequestOfBlock).
	startsDeregistration bool
	// ack is the ACK that a Block2 block came in, if it did.
	ack receivedACK
}

// transferKeys identify a received transfer: exchange is the cache key, matching
// (RFC 9175 §1.1 and §3.3) finds it for a continuation with a changed token; the zero key disables it.
type transferKeys struct {
	exchange   blockwiseKey
	matching   blockwiseKey
	sendingKey blockwiseKey
}

type receivedBlockOptions struct {
	block message.OptionID
	size  message.OptionID
	// beforeComplete, when set, is called with the last block of a transfer
	// before it completes it. When it reports false, the block is refused with
	// ErrSendingMessagesCacheFull and the transfer is kept as it was, so the
	// peer can repeat the block.
	beforeComplete func(r *pool.Message) bool
}

func (b *BlockWise[C]) processReceivedMessage(
	w *responsewriter.ResponseWriter[C],
	r *pool.Message,
	maxSzx SZX,
	next func(w *responsewriter.ResponseWriter[C], r *pool.Message),
	remoteAddr net.Addr,
	keys transferKeys,
	options receivedBlockOptions,
) (bool, error) {
	token := r.Token()
	if r.Code() == codes.GET || r.Code() == codes.DELETE {
		next(w, r)
		return false, nil
	}
	if options.block == message.Block2 && unverifiedresponse.Refused(r.Context()) {
		// Anyone could have sent it: it starts, continues or ends no
		// transfer and no continuation, of any size or code. next reports it.
		next(w, r)
		return false, nil
	}
	block, err := r.GetOptionUint32(options.block)
	if err != nil {
		if errors.Is(err, message.ErrOptionNotFound) {
			return b.handleMessageWithoutBlockOption(w, r, next, keys.exchange, remoteAddr, options.block)
		}
		err = fmt.Errorf("cannot get Block(optionID=%d) option: %w", options.block, err)
		b.endContinuationOfUndecodableReply(r, keys, remoteAddr, options.block, err)
		return false, err
	}
	szx, num, more, err := DecodeBlockOption(block)
	if err != nil {
		err = fmt.Errorf("cannot decode block option: %w", err)
		b.endContinuationOfUndecodableReply(r, keys, remoteAddr, options.block, err)
		return false, err
	}
	return b.processReceivedBlock(w, r, next, receivedBlock{
		exchangeKey: keys.exchange, matchingKey: keys.matching, sendingKey: keys.sendingKey, remoteAddr: remoteAddr,
		token: token, blockType: options.block, sizeType: options.size,
		identity: blockProtectionIdentityFor(r),
		szx:      szx, reqSzx: szx, maxSzx: maxSzx, num: num, more: more,
		beforeComplete: options.beforeComplete,
	})
}

// endContinuationOfUndecodableReply ends the continuation of a notification
// that r, a response whose Block2 option does not decode, answers, as
// endRejectedContinuation does for a rejected block: the continuation and its
// transfer end, rather than wait to expire, and a Do waiting for the first
// notification gets err. A response that answers no continuation is left as
// it is. blockType is the block option of r; only Block2 is read from a
// response.
func (b *BlockWise[C]) endContinuationOfUndecodableReply(
	r *pool.Message, keys transferKeys, remoteAddr net.Addr, blockType message.OptionID, err error,
) {
	if blockType != message.Block2 || !codes.IsResponseClassCode(r.Code()) {
		return
	}
	sending := b.endClaimedContinuation(receivedMessageSendingKey(keys.exchange, keys.sendingKey), remoteAddr)
	if sending == nil {
		return
	}
	b.deleteReceivedMessage(keys.exchange)
	sending.failWait(err)
	if b.debug != nil {
		b.debugf("blockwise: end continuation token=%x: its reply has a Block2 option that does not decode", r.Token())
	}
}

// handleMessageWithoutBlockOption handles r, which has no blockType option:
// a reply to the continuation of a notification, see
// handleContinuationReplyWithoutBlock2, or a message that next handles.
func (b *BlockWise[C]) handleMessageWithoutBlockOption(
	w *responsewriter.ResponseWriter[C], r *pool.Message, next func(w *responsewriter.ResponseWriter[C], r *pool.Message),
	exchangeKey blockwiseKey, remoteAddr net.Addr, blockType message.OptionID,
) (bool, error) {
	if blockType == message.Block2 {
		if answered, err := b.handleContinuationReplyWithoutBlock2(w, r, next, exchangeKey, remoteAddr); answered {
			return true, err
		}
	}
	next(w, r)
	return false, nil
}

// handleContinuationReplyWithoutBlock2 handles r, a response without Block2,
// when it answers the continuation of a notification (RFC 7959 section 2.6),
// as when the server answers it with an error or answers a restarted one in a
// single message. The continuation ends with it, and so does the transfer it
// continued. A success response is the representation, delivered as the
// notification; any other response is dropped: it answers the continuation,
// not the observation, and delivered with the observation token but without
// Observe it would end the observation (RFC 7641 section 3.2); a Do that waits
// for the first notification returns an error at once instead, as the
// representation will not come. A success response is dropped too when it
// answers a request of a Do that returned (see answersReturnedDo). A success
// response over the size limit of received responses is refused as a block
// of the representation is (see SetMaxReceiveResponseBodySize): it returns
// ErrRequestEntityTooLarge, and a Do that waits for the first notification
// returns it, unless OSCORE has not verified r yet (see
// refusesUnverifiedSize), which leaves the continuation as it is. It reports
// whether r answered a continuation.
func (b *BlockWise[C]) handleContinuationReplyWithoutBlock2(
	w *responsewriter.ResponseWriter[C], r *pool.Message, next func(w *responsewriter.ResponseWriter[C], r *pool.Message),
	exchangeKey blockwiseKey, remoteAddr net.Addr,
) (bool, error) {
	if !codes.IsResponseClassCode(r.Code()) {
		return false, nil
	}
	element := b.sendingMessagesCache.Load(exchangeKey)
	if element == nil {
		return false, nil
	}
	unverified, sizeErr := b.checkContinuationReplySize(r, element.Data())
	if unverified {
		if !element.Data().continuationReplyFrom(remoteAddr) {
			return false, nil
		}
		return true, sizeErr
	}
	continuation, first := element.Data().claimContinuationReply(remoteAddr)
	if continuation == nil {
		return false, nil
	}
	if !first {
		// Another reply to the continuation, handled at the same time,
		// ends it and is the one delivered.
		if b.debug != nil {
			b.debugf("blockwise: drop reply code=%v to continuation token=%x of observation token=%x: answered already", r.Code(), r.Token(), continuation.token)
		}
		return true, nil
	}
	b.deleteSendingMessageIfCurrent(exchangeKey, element)
	b.deleteReceivedMessage(exchangeKey)
	if isSuccessResponse(r.Code()) {
		if continuation.answersReturnedDo() {
			b.debugReturnedDo(r.Token(), continuation)
			return true, nil
		}
		if sizeErr != nil {
			element.Data().failWait(sizeErr)
			return true, sizeErr
		}
		defer continuation.endFetch()
		continuation.markNotification(r)
		next(w, r)
		return true, nil
	}
	element.Data().failWait(continuationReplyError(r.Code()))
	if b.debug != nil {
		b.debugf("blockwise: drop reply code=%v to continuation token=%x of observation token=%x", r.Code(), r.Token(), continuation.token)
	}
	return true, nil
}

// checkContinuationReplySize checks r, a success response without Block2 to
// s, the continuation of a notification, against the size limit of received
// responses. It reports whether a refusal concerns a response that OSCORE has
// not verified yet, see refusesUnverifiedSize.
func (b *BlockWise[C]) checkContinuationReplySize(r *pool.Message, s *sendingMessage) (bool, error) {
	if !isSuccessResponse(r.Code()) {
		return false, nil
	}
	err := b.checkReassembledPayloadSize(r, 0, message.Size2)
	if err == nil {
		return false, nil
	}
	return r.HasOption(message.OSCORE) || s.continuationSentProtected() || unverifiedresponse.Is(r.Context()), err
}

// continuationSentProtected reports whether s is the continuation of a
// notification and its request is protected with OSCORE.
func (s *sendingMessage) continuationSentProtected() bool {
	s.mutex.Lock()
	defer s.mutex.Unlock()
	return s.continuationOf != nil && s.Message != nil && s.HasOption(message.OSCORE)
}

// continuationReplyFrom reports whether a reply from remoteAddr would answer
// s, the continuation of a notification, see claimContinuationReply, without
// claiming it.
func (s *sendingMessage) continuationReplyFrom(remoteAddr net.Addr) bool {
	s.mutex.Lock()
	defer s.mutex.Unlock()
	return s.continuationOf != nil && s.Message != nil && s.trackedRequest &&
		(s.peerEndpoint == "" || remoteAddr != nil && s.peerEndpoint == remoteAddr.String())
}

// claimContinuationReply returns the notification whose continuation sending
// is, if a reply from remoteAddr answers it, and reports whether this reply
// is the first to claim it. Only the first one ends the continuation and is
// delivered or dropped for it.
func (s *sendingMessage) claimContinuationReply(remoteAddr net.Addr) (*observeContinuation, bool) {
	s.mutex.Lock()
	defer s.mutex.Unlock()
	if s.continuationOf == nil || s.Message == nil || !s.trackedRequest ||
		s.peerEndpoint != "" && (remoteAddr == nil || s.peerEndpoint != remoteAddr.String()) {
		return nil, false
	}
	first := !s.continuationAnswered
	s.continuationAnswered = true
	return s.continuationOf, first
}

// claimContinuation claims the continuation stored under key for a reply from
// remoteAddr that ends it, see claimContinuationReply, and returns its entry.
// It returns nil when the continuation is gone or another reply claimed it.
func (b *BlockWise[C]) claimContinuation(key blockwiseKey, remoteAddr net.Addr) *cache.Element[*sendingMessage] {
	element := b.sendingMessagesCache.Load(key)
	if element == nil {
		return nil
	}
	if continuation, first := element.Data().claimContinuationReply(remoteAddr); continuation == nil || !first {
		return nil
	}
	return element
}

// endClaimedContinuation claims the continuation stored under key, see
// claimContinuation, and removes its entry, but no entry stored under key
// since. It returns the continuation, or nil when it was not claimed.
func (b *BlockWise[C]) endClaimedContinuation(key blockwiseKey, remoteAddr net.Addr) *sendingMessage {
	element := b.claimContinuation(key, remoteAddr)
	if element == nil {
		return nil
	}
	b.deleteSendingMessageIfCurrent(key, element)
	return element.Data()
}

// failWait ends, with err, the wait of the Do, if any, for the response
// whose rest the continuation s fetches, or whose request s is. For the
// registration of an observation, err is kept or dropped as responseWaitFailer
// tells before the continuation counts as ended.
func (s *sendingMessage) failWait(err error) {
	if s.fail != nil {
		s.fail(err)
	}
	s.continuationOf.endFetch()
}

// endUnclaimedContinuation ends s, which was removed from the cache, as when
// it or its transfer expired, if it is a continuation that no reply claimed: a
// later reply is dropped, and the registration, if any, no longer waits for
// its response. A continuation claimed before is ended by the reply that
// claimed it, which may still be delivering the response.
func (s *sendingMessage) endUnclaimedContinuation() {
	if s.continuationOf == nil {
		return
	}
	s.mutex.Lock()
	first := !s.continuationAnswered
	s.continuationAnswered = true
	s.mutex.Unlock()
	if first {
		s.continuationOf.endFetch()
	}
}

// continuationReplyError is the error that a Do waiting for the first
// notification gets when the continuation that fetches the rest of it is
// answered with code, not with the representation: the representation will
// not be delivered.
func continuationReplyError(code codes.Code) error {
	return fmt.Errorf("%w: continuation of the notification answered with %v", ErrRequestEntityIncomplete, code)
}

// isSuccessResponse reports whether code is a 2.xx response code: only a
// success response to a continuation is the representation of its
// notification; a 3.xx one, like an error, ends the continuation undelivered.
func isSuccessResponse(code codes.Code) bool {
	return code>>5 == 2
}

// writtenProtectionIdentity returns the identity that r, a message about to be
// written, is for: that of its request for a response, none for a request.
func writtenProtectionIdentity(r *pool.Message) blockProtectionIdentity {
	if isRequestCode(r.Code()) {
		return blockProtectionIdentity{}
	}
	// On an outgoing response the raw OSCORE option identifies its sender, not
	// the authenticated request identity; only RequestInfo is authoritative.
	if info, ok := oscore.RequestInfoFromContext(r.Context()); ok {
		return blockProtectionIdentityFromRequestInfo(info)
	}
	return blockProtectionIdentity{}
}

func blockProtectionIdentityFor(r *pool.Message) blockProtectionIdentity {
	info, ok := oscore.RequestInfoFromContext(r.Context())
	if ok && info.Protected {
		return blockProtectionIdentityFromRequestInfo(info)
	}
	if r.HasOption(message.OSCORE) {
		options := r.Options()
		start, end, err := options.Find(message.OSCORE)
		if err != nil {
			return blockProtectionIdentity{
				protected: true, identityKnown: true, rawOption: optionValuesDigest(options, message.OSCORE),
			}
		}
		if end-start != 1 {
			return blockProtectionIdentity{
				protected: true, identityKnown: true, rawOption: optionValuesDigest(options, message.OSCORE),
			}
		}
		option, err := oscore.UnmarshalOption(options[start].Value)
		if err != nil {
			return blockProtectionIdentity{
				protected: true, identityKnown: true, rawOption: optionValuesDigest(options, message.OSCORE),
			}
		}
		return blockProtectionIdentity{
			protected:     true,
			identityKnown: true,
			senderIDSet:   option.SenderIDSet,
			recipientID:   string(option.SenderID),
			idContext:     string(option.IDContext),
			idContextSet:  option.IDContextSet,
		}
	}
	return blockProtectionIdentity{}
}

func blockProtectionIdentityFromRequestInfo(info oscore.RequestInfo) blockProtectionIdentity {
	if !info.Protected {
		return blockProtectionIdentity{}
	}
	return blockProtectionIdentity{
		protected:     true,
		identityKnown: true,
		senderIDSet:   true,
		recipientID:   string(info.RecipientID),
		idContext:     string(info.IDContext),
		idContextSet:  info.IDContextSet,
		verified:      true,
	}
}

// sendingOfBlock returns the entry of the sending cache that the transfer of
// block belongs to, or nil. A Block2 response belongs to the request of ours
// that it answers, not to a response that WriteMessage stored for the peer
// under the same key, as each endpoint chooses its own tokens.
func (b *BlockWise[C]) sendingOfBlock(block receivedBlock) *cache.Element[*sendingMessage] {
	element := b.sendingMessagesCache.Load(receivedMessageSendingKey(block.exchangeKey, block.sendingKey))
	if element == nil {
		return nil
	}
	// These are set before the entry is stored and do not change.
	if block.blockType == message.Block2 && !element.Data().trackedRequest && !element.Data().local {
		return nil
	}
	return element
}

// sentRequestOfBlock returns a copy of the request of ours that block r
// answers, or nil, whether a request was found for another peer, the
// notification whose rest the request fetches, the entry of the request, and
// whether r was found to answer no request in flight; see
// getSentRequestOfResponse.
func (b *BlockWise[C]) sentRequestOfBlock(r *pool.Message, block receivedBlock) sentRequestLookup {
	if block.blockType == message.Block1 {
		// Block1 blocks come in a request of the peer, never in a response to
		// a request of ours, even one that happens to use the same token.
		return sentRequestLookup{}
	}
	sent := b.getSentRequestOfResponse(r, block.exchangeKey, block.token, block.remoteAddr)
	if isLateNotification(sent.request, sent.continuation, r) {
		// Not a block of the response to the deregistration.
		b.cc.ReleaseMessage(sent.request)
		return b.requestOfLateBlock(r, block)
	}
	return sent
}

// requestOfLateBlock looks up the request that r, a block of a late
// notification on the token of a deregistration, answers: the registration of
// the observation, if it is still active, as when the application deregisters
// with a Do. The rest of a notification is fetched with a token of its own, so
// it does not concern the deregistration. The rest of a response without
// Observe would be fetched with the token that the deregistration uses, and a
// block other than the first starts no transfer, so these are partial. Without
// an observation, or for a whole response without Observe, it returns no
// request, and r goes on unpaired.
func (b *BlockWise[C]) requestOfLateBlock(r *pool.Message, block receivedBlock) sentRequestLookup {
	request, _ := b.getSentRequestFromOutsideOrEmpty(block.token)
	if request == nil {
		return sentRequestLookup{}
	}
	if answersNoRequestInFlight(r) {
		// As in getSentRequestOfResponse: the observation may be a later one.
		b.cc.ReleaseMessage(request)
		return sentRequestLookup{released: true}
	}
	if block.num == 0 && isObserveResponse(r) {
		return sentRequestLookup{request: request}
	}
	b.cc.ReleaseMessage(request)
	return sentRequestLookup{partial: block.num != 0 || block.more}
}

// answersNoRequestInFlight reports whether r, whose request was looked up just
// before, answers no request in flight (see observationinstance.ReturnedDo):
// the request it was verified for has been released, possibly after the
// transport dispatched r, so the request found by its token may be a later
// one that reuses the token. Such a response must not be paired with it, or
// drive a continuation sent with it. The rest of a response to a Do that
// returned, which a continuation fetched, is not covered: it is bound to
// that Do, and the transport drops it. Checked after the request is looked up,
// it finds the request released already if the lookup might have found a
// later one (see getSentRequestOfResponse).
func answersNoRequestInFlight(r *pool.Message) bool {
	return answersNoRequestInFlightContext(r.Context())
}

// answersNoRequestInFlightContext is answersNoRequestInFlight for ctx, the
// context of a received response.
func answersNoRequestInFlightContext(ctx context.Context) bool {
	return observationinstance.ReturnedDo(ctx) && !observationinstance.ForNoObservation(ctx)
}

// isLateNotification reports whether r, a response to sentRequest, is a late
// notification on the token of a deregistration (see
// deregistration.IsLateNotification). A response to the continuation of a
// notification never is: the continuation has a token of its own and is sent
// without Observe, even when it fetches the rest of the response to a
// deregistration, whose copy it keeps; a server may still repeat Observe in
// its response (RFC 7959 section 2.6).
func isLateNotification(sentRequest *pool.Message, continuation *observeContinuation, r *pool.Message) bool {
	return sentRequest != nil && continuation == nil && deregistration.IsLateNotification(sentRequest, r)
}

func (b *BlockWise[C]) processReceivedBlock(w *responsewriter.ResponseWriter[C], r *pool.Message, next func(w *responsewriter.ResponseWriter[C], r *pool.Message), block receivedBlock) (bool, error) {
	// Before the request is looked up: an entry stored later may be that of a
	// later request with the token.
	block.sending = b.sendingOfBlock(block)
	sent := b.sentRequestOfBlock(r, block)
	if sent.released {
		// The block goes on as received, unassembled, as when the
		// transport finds that before block-wise transfer.
		next(w, r)
		return false, nil
	}
	if sent.partial {
		// Handled, so that a confirmable one is acknowledged, not reset.
		if b.debug != nil {
			b.debugf("blockwise: drop block num=%d of a late notification token=%x", block.num, block.token)
		}
		return true, nil
	}
	sentRequest, endpointMismatch, continuation := sent.request, sent.endpointMismatch, sent.continuation
	if sentRequest != nil {
		defer b.cc.ReleaseMessage(sentRequest)
	}
	block.requestEntry = sent.entry
	matchedRequest := sentRequest != nil
	if b.debug != nil {
		b.debugf("blockwise: process block=%v block_type=%v num=%d more=%t matched_request=%t code=%v token=%x", r.MessageID(), block.blockType, block.num, block.more, matchedRequest, r.Code(), r.Token())
	}
	validUntil := b.getValidUntil(block, sentRequest)
	if err := pairingError(block, sentRequest, endpointMismatch); err != nil {
		return false, err
	}
	block.startsDeregistration = startsResponseToDeregistration(block, sentRequest)
	block.ack = b.receivedACKOf(r, sentRequest, block)
	if b.repeatsHandledACK(r, block) {
		// Before it changes anything: the transfer it belongs to may have
		// ended, or started again.
		return matchedRequest, nil
	}
	matched, err := b.processNewBlock(w, r, next, block, sentRequest, continuation, validUntil)
	if errors.Is(err, errReceivingMessagesCacheFull) {
		block.ack.forget()
	}
	return matched, err
}

// processNewBlock processes block of r, which repeats no ACK handled before.
// sentRequest is the request it responds to, or nil for a block of a request,
// and continuation the one sent with sentRequest, if any.
func (b *BlockWise[C]) processNewBlock(
	w *responsewriter.ResponseWriter[C], r *pool.Message, next func(w *responsewriter.ResponseWriter[C], r *pool.Message),
	block receivedBlock, sentRequest *pool.Message, continuation *observeContinuation, validUntil time.Time,
) (bool, error) {
	matchedRequest := sentRequest != nil
	notification, drop := b.classifyObserveBlock(r, &block, sentRequest, continuation)
	if drop {
		return matchedRequest, nil
	}
	if completesInOneBlock(notification, block) {
		err := b.handleSingleBlockRepresentation(w, r, next, block, sentRequest)
		return b.dropOversizedNotification(notification, matchedRequest, r, err)
	}
	// A notification in one block has no rest to fetch, so it needs no
	// continuation.
	startsTransfer := notification && block.more
	if startsTransfer {
		started, err := b.startNotificationTransfer(r, &block, sentRequest, &validUntil)
		if !started || err != nil {
			return b.dropOversizedNotification(notification, matchedRequest, r, err)
		}
	}

	err := b.processReceivedBlockRetryingEndedTransfer(w, r, next, block, sentRequest, validUntil, startsTransfer)
	if startsTransfer && err != nil {
		// The first block did not get the transfer of the continuation, e.g.
		// as the receive cache is full, so the next block is not requested:
		// the continuation ends, rather than hold its entry until it
		// expires, and a Do waiting for the first notification gets err.
		b.endRejectedContinuation(block, err)
	}
	return b.dropOversizedNotification(notification, matchedRequest, r, err)
}

// startsResponseToDeregistration reports whether block, which answers
// sentRequest, if not nil, is the first one of the response to a
// deregistration.
func startsResponseToDeregistration(block receivedBlock, sentRequest *pool.Message) bool {
	return block.num == 0 && sentRequest != nil && deregistration.IsRequest(sentRequest)
}

// dropOversizedNotification returns the result of processing a block of a
// notification, or of another response when notification is false. A
// notification over the size limit of received responses is reported and
// dropped as handled, so a confirmable one is acknowledged, not reset, which
// would cancel the observation at the server (RFC 7641 section 3.6) while the
// client still observes: the next notification brings the representation
// again, and is delivered if it fits. A later block of a notification is the
// response to the request of a continuation, which fails as any response.
func (b *BlockWise[C]) dropOversizedNotification(notification, matchedRequest bool, r *pool.Message, err error) (bool, error) {
	if !notification || !errors.Is(err, ErrRequestEntityTooLarge) {
		return matchedRequest, err
	}
	// block.token is already the token of a continuation that fetches the
	// rest, so the token of the observation is taken from r.
	b.errors(fmt.Errorf("drop notification token=%x: %w", []byte(r.Token()), err))
	return matchedRequest, nil
}

// pairingError returns the error for block, a Block2 block for which no
// request of ours was found, or nil for any other block. endpointMismatch
// tells that a request was found, but for another peer.
func pairingError(block receivedBlock, sentRequest *pool.Message, endpointMismatch bool) error {
	switch {
	case block.blockType != message.Block2 || sentRequest != nil:
		return nil
	case endpointMismatch:
		return errBlock2PeerEndpointMismatch
	default:
		return errNoPairedRequest
	}
}

// completesInOneBlock reports whether block, block 0 of a Block2 response
// with no more blocks, is a whole representation: a notification (RFC 7959
// section 2.6), or the reply to the continuation of one that the server
// restarted, as when the representation now fits one block. It belongs to no
// transfer found under its token, such as one that a response without Observe
// started on the observation token, or the one the continuation restarted.
func completesInOneBlock(notification bool, block receivedBlock) bool {
	return block.blockType == message.Block2 && block.num == 0 && !block.more &&
		(notification || block.continuation != nil)
}

// handleSingleBlockRepresentation handles r, see completesInOneBlock, as it
// is handled when no transfer is under its token, after the same payload
// checks. A reply to a continuation ends it and the transfer it restarted;
// another transfer under the token goes on. A notification is bound to the
// observation that sentRequest belongs to, see bindToObservation.
func (b *BlockWise[C]) handleSingleBlockRepresentation(
	w *responsewriter.ResponseWriter[C], r *pool.Message, next func(w *responsewriter.ResponseWriter[C], r *pool.Message),
	block receivedBlock, sentRequest *pool.Message,
) error {
	if err := b.validateReceivedBlockBeforeProcessing(r, nil, block, sentRequest); err != nil {
		// A rejected reply to a continuation ends it, and the transfer it
		// restarted, as when it is rejected within that transfer: no later
		// block of the old representation may complete it. A Do waiting for
		// a rejected response gets err, see rejectBlock2Transfer. A response
		// that is not yet verified changes nothing (see refusesUnverifiedSize).
		if !refusesUnverifiedSize(r, sentRequest, err) {
			b.rejectBlock2Transfer(r, block, sentRequest, err)
		}
		return err
	}
	if block.continuation == nil {
		bindToObservation(r, sentRequest)
	}
	_, err := b.handleUncachedReceivedBlock(w, r, next, block, sentRequest)
	return err
}

// bindToObservation binds r, a notification in one block, to the observation
// instance that sentRequest is bound to (see observationinstance), as the
// lookup of an observation by its token returns it: the observation handler
// then delivers r to that observation only, and only while it is active, not
// to a later one that reuses the token after this one ended, as for a
// notification that a continuation fetched. A request of a Do, such as a
// deregistration, is not bound, and its reply goes on as any reply does.
func bindToObservation(r, sentRequest *pool.Message) {
	if observation, bound := observationinstance.From(sentRequest.Context()); bound {
		r.SetContext(observationinstance.With(r.Context(), observation))
	}
}

// startNotificationTransfer starts the continuation of the notification whose
// first block is r, see startNotificationContinuation. A first block over the
// size limit starts none, also when the sending cache could not store one: it
// returns ErrRequestEntityTooLarge, so the notification is reported and
// dropped, and a Do waiting for it gets the error, as when the reply to the
// continuation is rejected.
func (b *BlockWise[C]) startNotificationTransfer(r *pool.Message, block *receivedBlock, sentRequest *pool.Message, validUntil *time.Time) (bool, error) {
	if err := b.checkReassembledPayloadSize(r, block.num*block.szx.Size(), block.sizeType); err != nil {
		if fail := b.responseWaitFailer(sentRequest.Context(), rejectedResponse{observed: true}); fail != nil && !refusesUnverifiedSize(r, sentRequest, err) {
			fail(err)
		}
		return false, err
	}
	return b.startNotificationContinuation(r, block, sentRequest, validUntil)
}

// refusesUnverifiedSize reports whether err refuses r for its size before
// OSCORE has verified who sent it: r is still protected, as a block of an
// OSCORE Outer Block-wise transfer is, or it answers a protected request
// unprotected. Anyone who can send to the client with the token of the
// request could have sent such a block, so it is dropped and reported, but it
// changes nothing else: the Do that waits for the response, its transfer and a
// continuation go on, and authentic blocks can still complete the response.
// An authentic response over the limit is refused in the same way, so that Do
// then waits until its context ends.
func refusesUnverifiedSize(r, sentRequest *pool.Message, err error) bool {
	return errors.Is(err, ErrRequestEntityTooLarge) && isUnverifiedBlock(r, sentRequest)
}

// isUnverifiedBlock reports whether OSCORE has not verified who sent r, a
// response to sentRequest, yet: r is still protected, as a block of an OSCORE
// Outer Block-wise transfer is, or it answers a protected request
// unprotected. The request of an observation is kept as it was before it was
// protected, so for a response to it the transport tells the latter (see
// unverifiedresponse.With).
func isUnverifiedBlock(r, sentRequest *pool.Message) bool {
	return r.HasOption(message.OSCORE) || sentRequest != nil && sentRequest.HasOption(message.OSCORE) ||
		unverifiedresponse.Is(r.Context())
}

// startNotificationContinuation stores the continuation that fetches the rest
// of the notification whose first block is r, and moves block to its token.
// It reports false, with no error, when the notification is dropped because
// the continuation cannot be stored, or because the observation that
// sentRequest belongs to ended since sentRequest was looked up.
func (b *BlockWise[C]) startNotificationContinuation(r *pool.Message, block *receivedBlock, sentRequest *pool.Message, validUntil *time.Time) (bool, error) {
	token, deadline, err := b.handleObserveResponse(sentRequest, r, block.remoteAddr)
	if errors.Is(err, ErrSendingMessagesCacheFull) {
		// Nothing is kept for the notification. It is reported as handled,
		// so a confirmable one is acknowledged, not reset, which would
		// cancel the observation (RFC 7641 section 3.6): the next
		// notification brings the representation again. A Do waiting for
		// this response returns err, as the rest of it is not fetched: the
		// Do that sent sentRequest, not one that took its token since it
		// returned, and only while it waits (see responseFailure.fail). A
		// copy of the ACK that brought it is handled as this one.
		block.ack.forget()
		if fail := responseFailureCallback(sentRequest.Context()); fail != nil {
			fail(err)
		}
		if b.debug != nil {
			b.debugf("blockwise: drop notification token=%x: %v", block.token, err)
		}
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("cannot process message: %w", err)
	}
	key := tokenExchangeKey(token)
	element := b.sendingMessagesCache.Load(key)
	if observation, bound := observationinstance.From(sentRequest.Context()); bound && observationinstance.Ended(observation) {
		// The observation ended after its request was looked up, and its end
		// may have missed the continuation, stored only now: end it here,
		// and drop the notification as handled. An observation ends before
		// it ends its continuations (see CancelNotificationContinuations),
		// so one that ends after this check finds the continuation.
		b.cancelNotificationContinuation(key, element)
		if b.debug != nil {
			b.debugf("blockwise: drop notification token=%x: its observation ended", block.token)
		}
		return false, nil
	}
	block.token, *validUntil = token, deadline
	// The transfer is the continuation's: its entry is under the new token.
	block.exchangeKey, block.sendingKey, block.sending = key, key, element
	if element != nil {
		// The first block requests the next one only while the continuation
		// has not ended (see sendReceivedBlockContinue).
		block.continuation = element.Data().continuationOf
	}
	return true, nil
}

// CancelNotificationContinuations ends the continuations that fetch the rest
// of notifications of the observation with token (RFC 7959 section 2.6), and
// their transfers. Call it once that observation has ended, with observation,
// the instance it ended (see observationinstance), or nil when it is not
// known: a reply to such a continuation is then dropped and no further block
// is fetched for it. Only the continuations that observation owns end (see
// observeContinuation.endsWith): a later observation that reuses the token
// keeps its own, and so does a Do, whose continuation is dropped once the Do
// returned (see observeContinuation.answersReturnedDo). A representation that a reply completes as the observation ends is
// bound to the observation instance, so it is not delivered to a later
// observation either.
func (b *BlockWise[C]) CancelNotificationContinuations(token message.Token, observation any) {
	type continuationEntry struct {
		key     blockwiseKey
		element *cache.Element[*sendingMessage]
	}
	var ended []continuationEntry
	b.sendingMessagesCache.Range2(func(key blockwiseKey, element *cache.Element[*sendingMessage]) bool {
		// continuationOf does not change once the entry is stored.
		if c := element.Data().continuationOf; c != nil && bytes.Equal(c.token, token) {
			ended = append(ended, continuationEntry{key: key, element: element})
		}
		return true
	})
	for _, e := range ended {
		// Checked outside Range2: Ended may look the observation up.
		if e.element.Data().continuationOf.endsWith(observation) {
			b.cancelNotificationContinuation(e.key, e.element)
		}
	}
}

// FetchesNotification reports whether a request with token fetches the rest of
// a notification (RFC 7959 section 2.6). With OSCORE Outer Block-wise, the
// connection verifies a protected response without Block2 to it before Handle
// gets it, as that response ends the request.
func (b *BlockWise[C]) FetchesNotification(token message.Token) bool {
	element := b.sendingMessagesCache.Load(tokenExchangeKey(token))
	// continuationOf does not change once the entry is stored.
	return element != nil && element.Data().continuationOf != nil
}

// FetchedNotificationOf returns the token of the observation whose notification
// a request with token fetches the rest of, also of the response to the
// registration, and whether it fetches one at all (see FetchesNotification). The
// peer may also send notifications for a request without a token.
func (b *BlockWise[C]) FetchedNotificationOf(token message.Token) (observation message.Token, ok bool) {
	element := b.sendingMessagesCache.Load(tokenExchangeKey(token))
	if element == nil || element.Data().continuationOf == nil {
		return nil, false
	}
	return element.Data().continuationOf.token, true
}

// TokenInUse reports whether a transfer with token, which must not be empty, is
// in progress, also between two of its blocks.
func (b *BlockWise[C]) TokenInUse(token message.Token) bool {
	return b.sendingMessagesCache.Load(tokenExchangeKey(token)) != nil
}

// endsWith reports whether the continuation ends with the observation
// instance that ended, or, when that is nil, with whichever observation of
// its token ended. The rest of the response to a request of a Do belongs to
// that Do, not to an observation, also when the response carries Observe,
// and it ends with the Do (see answersReturnedDo). A known observation owns only the
// continuations of its own notifications, not those of a later observation
// that reuses the token. Without it, a continuation of an observation that
// has not ended is kept, and one bound to no observation ends.
func (c *observeContinuation) endsWith(observation any) bool {
	switch {
	case c.ofRequest != nil:
		return false
	case observation != nil:
		return c.observation == observation
	default:
		return c.observation == nil || observationinstance.Ended(c.observation)
	}
}

// cancelNotificationContinuation ends the continuation stored as element
// under key, and its transfer, unless a reply ended it already.
func (b *BlockWise[C]) cancelNotificationContinuation(key blockwiseKey, element *cache.Element[*sendingMessage]) {
	if element == nil {
		return
	}
	s := element.Data()
	s.mutex.Lock()
	first := s.continuationOf != nil && !s.continuationAnswered
	s.continuationAnswered = true
	s.mutex.Unlock()
	if !first {
		return
	}
	b.deleteSendingMessageIfCurrent(key, element)
	b.deleteReceivedMessage(key)
	s.continuationOf.endFetch()
}

// continuationEnded reports whether the continuation that block, a Block2
// response to it, answers has ended, by a reply, the end of its observation
// or its expiration.
func (b *BlockWise[C]) continuationEnded(block receivedBlock) bool {
	if block.blockType != message.Block2 || block.continuation == nil {
		return false
	}
	element := b.sendingMessagesCache.Load(receivedMessageSendingKey(block.exchangeKey, block.sendingKey))
	if element == nil {
		return true
	}
	s := element.Data()
	s.mutex.Lock()
	defer s.mutex.Unlock()
	return s.continuationOf != block.continuation || s.continuationAnswered
}

// endContinuation ends the continuation that r, a response that is not the
// representation of its notification, answers, and the transfer the
// continuation continued, and drops r. A Do that waits for the first
// notification returns an error at once, as the representation will not come.
func (b *BlockWise[C]) endContinuation(r *pool.Message, block receivedBlock) {
	key := receivedMessageSendingKey(block.exchangeKey, block.sendingKey)
	if sending := b.endClaimedContinuation(key, block.remoteAddr); sending != nil {
		b.deleteReceivedMessage(block.exchangeKey)
		sending.failWait(continuationReplyError(r.Code()))
	}
	if b.debug != nil {
		b.debugf("blockwise: drop reply code=%v num=%d to continuation token=%x of observation token=%x", r.Code(), block.num, block.token, block.continuation.token)
	}
}

// classifyObserveBlock reports whether the Block2 response r starts a
// notification, and whether it is to be dropped. Which request r answers
// decides it.
func (b *BlockWise[C]) classifyObserveBlock(r *pool.Message, block *receivedBlock, sentRequest *pool.Message, continuation *observeContinuation) (notification, drop bool) {
	if continuation != nil {
		// RFC 7959 §2.6: a response to a request that fetches the rest of a
		// notification answers that request, even when the server repeats
		// Observe in it or restarts the transfer at block 0. It is never a
		// notification, and the representation goes to the observation.
		block.continuation = continuation
		if !isSuccessResponse(r.Code()) {
			// An error with Block2, such as 4.08, answers the continuation,
			// not the observation: its payload is no block of the
			// representation, and delivered under the observation token it
			// would end the observation (RFC 7641 section 3.2). The
			// continuation ends, as with an error without Block2.
			b.endContinuation(r, *block)
			return false, true
		}
		return false, false
	}
	if block.blockType != message.Block2 || !isObserveResponse(r) {
		return false, false
	}
	if block.num == 0 {
		// Also the first block with Observe of the response to a
		// deregistration: its rest is fetched with a token of its own too,
		// since replies with Observe on the token of a deregistration in
		// flight are taken for late notifications. The response is still
		// delivered with the token of the deregistration.
		return true, false
	}
	if !isObserveRegistration(sentRequest) {
		return false, false
	}
	if mg := cachedReceivedMessageGuardByToken(b, block.exchangeKey); mg != nil {
		// The transfer may end before the block gets to it, and another
		// may start under the token; then processReceivedBlockOfTransfer
		// drops the block, as below.
		block.onlyInTransfer = mg
		return false, false
	}
	// A notification carries only the first block (RFC 7959 §2.6), and the
	// observation token stays in use, so the rest is never fetched with it
	// (RFC 7252 §5.3.1). Unless it continues a transfer that a response
	// without Observe started on this token, which established no
	// observation (RFC 7641 §3.1), drop the block: the next notification
	// brings the representation again. It is reported as handled, so a
	// confirmable one is acknowledged, not reset, which would cancel the
	// observation (RFC 7641 §3.6).
	if b.debug != nil {
		b.debugf("blockwise: drop Observe block num=%d on observation token=%x", block.num, block.token)
	}
	return false, true
}

// processReceivedBlockRetryingEndedTransfer processes a block of a transfer.
// A block that waited for a transfer that ended in the meantime is processed
// again, once, if it would have started a new transfer had it come a moment
// later.
func (b *BlockWise[C]) processReceivedBlockRetryingEndedTransfer(
	w *responsewriter.ResponseWriter[C], r *pool.Message, next func(w *responsewriter.ResponseWriter[C], r *pool.Message),
	block receivedBlock, sentRequest *pool.Message, validUntil time.Time, notification bool,
) error {
	err := b.processReceivedBlockOfTransfer(w, r, next, block, sentRequest, validUntil)
	if errors.Is(err, errReceivedTransferEnded) {
		err = b.retryReceivedBlockOfEndedTransfer(w, r, next, block, sentRequest, notification, err)
	}
	if errors.Is(err, errAnswersNoRequestInFlight) {
		// As in processReceivedBlock.
		next(w, r)
		return nil
	}
	if errors.Is(err, errOtherResponseInTransfer) {
		if b.debug != nil {
			b.debugf("blockwise: drop block num=%d token=%x: %v", block.num, block.token, err)
		}
		return nil
	}
	return err
}

// retryReceivedBlockOfEndedTransfer is the retry of
// processReceivedBlockRetryingEndedTransfer after a block failed with err, as
// its transfer ended.
func (b *BlockWise[C]) retryReceivedBlockOfEndedTransfer(
	w *responsewriter.ResponseWriter[C], r *pool.Message, next func(w *responsewriter.ResponseWriter[C], r *pool.Message),
	block receivedBlock, sentRequest *pool.Message, notification bool, err error,
) error {
	// The failed attempt did not touch w: errReceivedTransferEnded is
	// returned before anything is written to it.
	switch {
	case block.blockType == message.Block2 && errors.Is(err, errReceivedTransferCompleted):
		// The response this block belongs to was reassembled already: the
		// block is a duplicate that needs at most an ACK. Neither request
		// the body again nor report an error, which would also make a
		// confirmable block be rejected with RST.
		if b.debug != nil {
			b.debugf("blockwise: drop block num=%d token=%x: %v", block.num, block.token, err)
		}
		return nil
	case block.blockType == message.Block2 || block.blockType == message.Block1 && block.num == 0:
		// Had it come a moment later, the block would have started a new
		// transfer (RFC 7959 sections 2.4 and 2.5); let it.
		if notification {
			// The first block of a notification gets a new token and so a
			// transfer of its own, locked before it is published: no other
			// block can complete or drop it. It ends only if it was created
			// expired, which a retry would repeat.
			return err
		}
		if block.blockType == message.Block2 {
			// The request may have ended while the block waited, as when
			// its Do returned: look it up again, as a later block would.
			// This is not atomic with the end of the request, no more than
			// the lookup in processReceivedBlock is: a request that ends
			// right after it leaves a transfer that nobody completes, until
			// it expires.
			fresh, freshEntry, errS := b.getCurrentSentRequest(r, block)
			if errS != nil {
				return dropIfContinuationEnded(errS)
			}
			defer b.cc.ReleaseMessage(fresh)
			sentRequest = fresh
			block.requestEntry = freshEntry
		}
		// The waiting may have taken longer than the expiration, so it is
		// counted anew, except, for Block2 only, for an explicit deadline of
		// the request, which may have passed already.
		validUntil := b.getValidUntil(block, sentRequest)
		if !validUntil.IsZero() && !time.Now().Before(validUntil) {
			return err
		}
		return b.processReceivedBlockOfTransfer(w, r, next, block, sentRequest, validUntil)
	default:
		return err
	}
}

// errAnswersNoRequestInFlight is returned by getCurrentSentRequest for a
// response that answers no request in flight.
var errAnswersNoRequestInFlight = errors.New("response answers no request in flight")

// errOtherResponseInTransfer is returned for a block of a response to the
// registration of an observation when the transfer under its token is that of
// the response to its deregistration (see adoptableReceivedMessageGuard).
var errOtherResponseInTransfer = errors.New("the response to the deregistration is being received")

// dropIfContinuationEnded returns err, or nil when err is
// errContinuationEnded: a block whose continuation ended, while it waited for
// its transfer, is dropped as handled, as when that happens while the block is
// appended. A confirmable one is acknowledged, not reset.
func dropIfContinuationEnded(err error) error {
	if errors.Is(err, errContinuationEnded) {
		return nil
	}
	return err
}

// getCurrentSentRequest looks up the request that the Block2 response r
// answers, and its entry, as processReceivedBlock does. The caller releases
// it. Like there,
// the context of the request does not matter: the request of an observation
// may have ended while the observation, and so its transfers, go on. It
// returns errContinuationEnded when a reply or the end of the observation
// ended the continuation that r answers, and errAnswersNoRequestInFlight when
// r answers no request in flight (see getSentRequestOfResponse).
func (b *BlockWise[C]) getCurrentSentRequest(r *pool.Message, block receivedBlock) (*pool.Message, *sendingMessage, error) {
	if b.continuationEnded(block) {
		if b.debug != nil {
			b.debugf("blockwise: drop block num=%d token=%x: its continuation ended", block.num, block.token)
		}
		return nil, nil, errContinuationEnded
	}
	sent := b.getSentRequestOfResponse(r, block.exchangeKey, block.token, block.remoteAddr)
	if sent.released {
		return nil, nil, errAnswersNoRequestInFlight
	}
	sentRequest := sent.request
	if isLateNotification(sentRequest, sent.continuation, r) {
		b.cc.ReleaseMessage(sentRequest)
		sentRequest = nil
	}
	if sentRequest != nil {
		return sentRequest, sent.entry, nil
	}
	if b.continuationEnded(block) {
		// It ended since the check above.
		return nil, nil, errContinuationEnded
	}
	if sent.endpointMismatch {
		return nil, nil, errBlock2PeerEndpointMismatch
	}
	return nil, nil, errNoPairedRequest
}

func (b *BlockWise[C]) processReceivedBlockOfTransfer(
	w *responsewriter.ResponseWriter[C], r *pool.Message, next func(w *responsewriter.ResponseWriter[C], r *pool.Message),
	block receivedBlock, sentRequest *pool.Message, validUntil time.Time,
) error {
	cachedReceivedMessageGuard, _, errA := b.adoptableReceivedMessageGuard(r, block.exchangeKey, block.startsDeregistration)
	if errA != nil {
		return errA
	}
	if block.onlyInTransfer != nil && cachedReceivedMessageGuard != block.onlyInTransfer {
		// The transfer it continued ended after classifyObserveBlock found
		// it, also while the block waited for it: never fetch the rest with
		// the observation token (RFC 7252 section 5.3.1), nor append the
		// block to a transfer that started on the token since. This is
		// checked before anything else: the block must not touch a newer
		// transfer, as the validation does when it drops one.
		if b.debug != nil {
			b.debugf("blockwise: drop Observe block num=%d on observation token=%x: its transfer ended", block.num, block.token)
		}
		return nil
	}
	if err := b.validateReceivedBlockBeforeProcessing(r, cachedReceivedMessageGuard, block, sentRequest); err != nil {
		// A rejected block of a continuation ends it, as in
		// handleSingleBlockRepresentation: the client asks for no more
		// blocks, and a Do waiting for the first notification gets err. A
		// rejected Block2 block of another response ends the request that
		// waits for it with err, for no more blocks are asked for. A Block2
		// block that is not yet verified changes nothing: it is dropped, and
		// the transfer goes on with the authentic blocks (see
		// refusesUnverifiedSize).
		switch {
		case block.blockType != message.Block2:
			b.endRejectedContinuation(block, err)
		case !refusesUnverifiedSize(r, sentRequest, err):
			b.rejectBlock2Transfer(r, block, sentRequest, err)
		}
		return err
	}
	if cachedReceivedMessageGuard == nil {
		handled, handleErr := b.handleUncachedReceivedBlock(w, r, next, block, sentRequest)
		if handled || handleErr != nil {
			return handleErr
		}
		block.szx = getSzx(block.szx, block.maxSzx)
		if block.blockType == message.Block2 && block.continuation == nil {
			block.registrationRequest = sentRequest
		}
	}
	cachedReceivedMessageGuard, closeCachedReceivedMessage, err := b.getCachedReceivedMessage(cachedReceivedMessageGuard, r, block, validUntil)
	if err != nil {
		return err
	}
	defer closeCachedReceivedMessage()

	return b.processCachedReceivedBlock(w, r, cachedReceivedMessageGuard, next, block, sentRequest)
}

func (b *BlockWise[C]) handleUncachedReceivedBlock(
	w *responsewriter.ResponseWriter[C], r *pool.Message, next func(*responsewriter.ResponseWriter[C], *pool.Message),
	block receivedBlock, sentRequest *pool.Message,
) (bool, error) {
	if block.blockType == message.Block1 && block.num == 0 {
		// Refuse a first block that is too large (RFC 7959 section 2.9.3), by
		// its payload or its Size1, or not a full block though more follow
		// (section 2.2), before it takes an entry of the receive cache.
		if tooLarge, err := b.rejectTooLarge(w, r, block.blockType, block.token, 0); tooLarge || err != nil {
			return true, err
		}
		if block.more {
			if err := checkFullBlock(r, block.reqSzx); err != nil {
				return true, err
			}
		}
	}
	forward, err := forwardUncachedBlock(sentRequest, block)
	if err != nil {
		return true, err
	}
	if forward {
		if block.blockType == message.Block1 {
			// A body sent in one block has no other blocks to tie together
			// (RFC 9175 section 3.2): the handler does not see Request-Tag.
			r.Remove(message.RequestTag)
		}
		if block.continuation != nil && !b.endContinuationWithBlock(r, block) {
			return true, nil
		}
		// Only once r is delivered: it may complete a registration.
		defer block.continuation.endFetch()
		next(w, r)
		return true, nil
	}
	if block.blockType == message.Block2 && block.num != 0 {
		return b.handleBlock2WithoutTransfer(w, r, block, sentRequest)
	}
	return false, nil
}

// handleBlock2WithoutTransfer handles r, a Block2 block after the first one
// for which there is no transfer, and reports whether that is all there is to
// do. A duplicate ACK of a transfer that has just ended, which
// handledLaterBlocks no longer holds, must not start it again, which would
// repeat the request, but a late response with the block that sentRequest asked
// for is no duplicate.
func (b *BlockWise[C]) handleBlock2WithoutTransfer(
	w *responsewriter.ResponseWriter[C], r *pool.Message, block receivedBlock, sentRequest *pool.Message,
) (bool, error) {
	if isUnmatchedACK(r) {
		requested, err := requestedBlock2(sentRequest, block)
		if err != nil {
			return true, err
		}
		// A copy may be handled before the ACK that it repeats, which still
		// starts the transfer again, here if it came meanwhile.
		if !requested && !block.ack.forgetUnmatched() {
			return true, nil
		}
	}
	if block.more {
		return false, nil
	}
	// Restart without retaining metadata from the discarded final block.
	return true, b.sendReceivedBlockContinue(w, r, nil, block, sentRequest, 0)
}

// isUnmatchedACK reports whether r is an ACK that matches no outstanding
// message by its message ID, as a duplicate does not (RFC 7252 section 4.2).
// It may also be a late response to a request that got an Empty ACK before,
// so it is a duplicate only if it brings nothing new.
func isUnmatchedACK(r *pool.Message) bool {
	return r.Type() == message.Acknowledgement && !r.MatchedByMessageID()
}

// endContinuationWithBlock ends the continuation that r answers in one block,
// as when the continuation was restarted and the representation now fits one,
// and the transfer it restarted, and makes r its notification. It reports false, for r to be dropped, when
// another reply ended the continuation: only the first is delivered, or when
// r answers a request of a Do that returned (see answersReturnedDo).
func (b *BlockWise[C]) endContinuationWithBlock(r *pool.Message, block receivedBlock) bool {
	key := receivedMessageSendingKey(block.exchangeKey, block.sendingKey)
	if b.endClaimedContinuation(key, block.remoteAddr) == nil {
		if b.debug != nil {
			b.debugf("blockwise: drop block num=%d to continuation token=%x: answered already", block.num, block.token)
		}
		return false
	}
	b.deleteReceivedMessage(block.exchangeKey)
	if block.continuation.answersReturnedDo() {
		b.debugReturnedDo(block.token, block.continuation)
		return false
	}
	deliverAsNotification(r, block)
	return true
}

func forwardUncachedBlock(request *pool.Message, block receivedBlock) (bool, error) {
	if block.blockType == message.Block1 && block.num != 0 {
		return false, fmt.Errorf("%w: block %v received without transfer context", ErrRequestEntityIncomplete, block.num)
	}
	if block.more {
		return false, nil
	}
	if block.blockType == message.Block2 && block.num != 0 {
		return requestedBlock2(request, block)
	}
	return true, nil
}

func requestedBlock2(request *pool.Message, block receivedBlock) (bool, error) {
	value, err := request.GetOptionUint32(message.Block2)
	if errors.Is(err, message.ErrOptionNotFound) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("cannot get requested Block2 option: %w", err)
	}
	szx, num, _, err := DecodeBlockOption(value)
	if err != nil {
		return false, fmt.Errorf("cannot decode requested Block2 option: %w", err)
	}
	return num*szx.Size() == block.num*block.szx.Size(), nil
}

// validateReceivedBlockBeforeProcessing validates block against
// cachedReceivedMessageGuard, the transfer found under its key, if any. A
// block whose reassembled payload would be too large drops that transfer,
// unless it is a Block2 block that is not yet verified (see
// refusesUnverifiedSize): sentRequest is the request it answers. A Block2
// block also leaves the transfer alone when that request is no longer the one
// tracked under its key: it ended, and the transfer found is the response to
// another request that reuses the key since, which the size decision made
// for the ended request must not drop (see refusesForCurrentRequest).
func (b *BlockWise[C]) validateReceivedBlockBeforeProcessing(
	r *pool.Message,
	cachedReceivedMessageGuard *messageGuard,
	block receivedBlock,
	sentRequest *pool.Message,
) error {
	if cachedReceivedMessageGuard != nil && block.blockType == message.Block1 {
		if err := validateBlock1ProtectionIdentity(cachedReceivedMessageGuard, block); err != nil {
			return err
		}
	}
	if err := b.checkReassembledPayloadSize(r, block.num*block.szx.Size(), block.sizeType); err != nil {
		if cachedReceivedMessageGuard != nil &&
			(block.blockType != message.Block2 || b.refusesForCurrentRequest(r, block, sentRequest, err)) {
			b.deleteReceivedMessageIfCurrent(block.exchangeKey, cachedReceivedMessageGuard)
		}
		return err
	}
	return nil
}

// refusesForCurrentRequest reports whether err, which refuses the Block2
// block r for its size, may drop the transfer found under the key of block:
// r is verified (see refusesUnverifiedSize), and sentRequest, the request it
// was found to answer, is still the one tracked under the key. The transfer
// is looked up after the request, so when the request ended in between and
// another request reused the key, the transfer may be the partial response to
// that one, which r was never checked against. A request is tracked before
// it is sent, so its response can start a transfer only once it is tracked:
// when the transfer, found before this check, belongs to a later request,
// the check finds that request, or a still later one, tracked under the key.
// A request found outside of the sending cache, that of an observation, has
// no entry, so its observation tells instead: it ends before another one
// reuses its token, so while it has not ended, the transfer found before is
// not that of a later one.
//
// Only the size refusal is checked this way. A block of the ended request
// rejected for another reason after the transfer was looked up, such as an
// in-limit block 1 without the ETag of the transfer, still ends the transfer
// of the request that reuses the key: processCachedReceivedBlock ends its
// wait, and rejectBlock2Transfer drops it when it is a continuation. A block
// of the ended request, oversized or not, that arrives once the later
// request is tracked is found to answer that request and is handled as its
// block; guarding
// the rest needs the entry kept in step with the key, which
// startNotificationContinuation moves to the token of a continuation.
func (b *BlockWise[C]) refusesForCurrentRequest(r *pool.Message, block receivedBlock, sentRequest *pool.Message, err error) bool {
	if refusesUnverifiedSize(r, sentRequest, err) || b.currentRequestEntry(block.exchangeKey) != block.requestEntry {
		return false
	}
	if block.requestEntry != nil || sentRequest == nil {
		return true
	}
	observation, _ := observationinstance.From(sentRequest.Context())
	return !observationinstance.Ended(observation)
}

func (b *BlockWise[C]) processCachedReceivedBlock(w *responsewriter.ResponseWriter[C], r *pool.Message, mg *messageGuard, next func(w *responsewriter.ResponseWriter[C], r *pool.Message), block receivedBlock, sentRequest *pool.Message) (err error) {
	defer func() {
		if err != nil &&
			!errors.Is(err, ErrMixedProtectionBlock1Transfer) &&
			!errors.Is(err, ErrBlock1TransferIdentityMismatch) &&
			!errors.Is(err, ErrSendingMessagesCacheFull) {
			b.deleteReceivedMessageIfCurrent(block.exchangeKey, mg)
		}
	}()
	if isForgottenDuplicate(r, mg, block) {
		// Before the representation is checked: it may be one of an older
		// representation, which must not discard the blocks of this one.
		if b.debug != nil {
			b.debugf("blockwise: drop repeated block num=%d token=%x", block.num, block.token)
		}
		return nil
	}
	if err = b.checkReceivedBlockRepresentation(r, mg, block, sentRequest); err != nil {
		return err
	}
	payloadFile, payloadSize, err := getPayloadFromCachedReceivedMessage(mg.Message)
	if err != nil {
		return fmt.Errorf("cannot get payload: %w", err)
	}
	off := block.num * block.szx.Size()
	// The first block that started this transfer passed these checks in
	// handleUncachedReceivedBlock already; they run again for every later
	// block, and for a first block that reaches the transfer again, which is
	// answered as a duplicate if it passes them. A block that is too large is
	// refused with 4.13 and Size1 (RFC 7959 section 2.9.3), ending the
	// transfer, before it is checked for its position or for being a full
	// block, as in handleUncachedReceivedBlock. The identity is checked first
	// so that a block of another identity cannot end the transfer.
	if tooLarge, errS := b.rejectTooLarge(w, r, block.blockType, block.token, off); tooLarge || errS != nil {
		b.deleteReceivedMessageIfCurrent(block.exchangeKey, mg)
		return errS
	}
	if err = b.validateCachedReceivedBlock(r, block, payloadSize, off); err != nil {
		return err
	}
	return b.appendReceivedBlock(w, r, mg, next, block, sentRequest, payloadFile, payloadSize, off)
}

// checkReceivedBlockRepresentation checks that block r may be appended to the
// transfer in mg: that it has the protection and identity of the transfer,
// and that it comes from the same representation. A Block1 block of another
// identity is rejected first, so that it cannot end the transfer. A rejected
// Block2 block ends the wait of the request it answers (see
// rejectBlock2Transfer).
func (b *BlockWise[C]) checkReceivedBlockRepresentation(r *pool.Message, mg *messageGuard, block receivedBlock, sentRequest *pool.Message) error {
	if block.blockType == message.Block1 {
		if err := validateBlock1ProtectionIdentity(mg, block); err != nil {
			return err
		}
		return checkReceivedBlock1Match(r, mg.Message)
	}
	var err error
	if codes.IsResponseClassCode(r.Code()) {
		err = b.checkBlock2Representation(r, mg, block, sentRequest)
	} else if err = checkBlock2Protection(mg, block); err == nil {
		err = checkReceivedBlock2Match(r, mg.Message)
	}
	if err != nil {
		b.rejectBlock2Transfer(r, block, sentRequest, err)
	}
	return err
}

// maxBlock2RepresentationRestarts bounds how often a Block2 transfer starts
// again from block 0 because the representation changed, so a peer whose
// representation keeps changing cannot keep the transfer going forever.
const maxBlock2RepresentationRestarts = 3

// isTaggedRepresentation reports whether the payload of a response with code
// is the tagged representation, so that its ETag identifies the payload (RFC
// 7252 section 5.10.6.1): only for 2.05 (Content). An ETag is not meaningful
// in an error response, and in a 2.01 or 2.04 response it tags the target
// resource, not the payload.
func isTaggedRepresentation(code codes.Code) bool {
	return code == codes.Content
}

// requiresBlock2ETag reports whether every block but the last of a response
// with code received in Block2 blocks must carry an ETag: only a 2.05
// response, and only when SetRequireBlock2ETag asked for it. The checks of
// consistency between blocks apply either way.
func (b *BlockWise[C]) requiresBlock2ETag(code codes.Code) bool {
	return b.requireBlock2ETag && isTaggedRepresentation(code)
}

// block2ETag returns the ETag of msg, and whether it has one. Like the
// decoder, which drops an ETag whose length is outside 1 to 8 bytes as an
// elective option with an illegal length (RFC 7252 section 5.4.3), it treats
// such an ETag as absent, and of repeated ETags, which a response must not
// carry (RFC 7252 section 5.10.6.1), it takes the first (section 5.4.5).
func block2ETag(msg *pool.Message) ([]byte, bool) {
	options := msg.Options()
	start, _, err := options.Find(message.ETag)
	if err != nil {
		return nil, false
	}
	etag := options[start].Value
	if len(etag) == 0 || len(etag) > 8 {
		return nil, false
	}
	return etag, true
}

// ensureBlock2ETag gives a 2.05 response that is sent in more than one block
// one valid ETag, so the receiver can tell that all blocks come from the same
// representation (RFC 7959 section 2.4). An ETag the application set is kept,
// or its first one when it set several; when it set none, or one with an
// illegal length, the response gets message.GetETag of its body, as
// applications that tag their notifications with it get for the
// continuations of a transfer. A response with the OSCORE option is the outer
// message: its ETag is protected inside it (RFC 8613 section 4.1.1), and its
// integrity covers all blocks.
//
// With OSCORE (protected), a response with any other code gets an ETag too.
// OSCORE protects each block but not the token that ties a continuation to its
// response, so only the ETag tells the receiver that a block belongs to
// another response (RFC 9175 section 3.8).
func ensureBlock2ETag(response *pool.Message, protected bool) (bool, error) {
	if (!protected && !isTaggedRepresentation(response.Code())) || response.HasOption(message.OSCORE) {
		return false, nil
	}
	etag, ok := block2ETag(response)
	if ok && optionCount(response, message.ETag) == 1 {
		return false, nil
	}
	if !ok {
		var err error
		if etag, err = message.GetETag(response.Body()); err != nil {
			return false, fmt.Errorf("cannot calculate Block2 response ETag: %w", err)
		}
	}
	etag = bytes.Clone(etag)
	response.Remove(message.ETag)
	response.SetOptionBytes(message.ETag, etag)
	return true, nil
}

func optionCount(msg *pool.Message, id message.OptionID) int {
	start, end, err := msg.Options().Find(id)
	if err != nil {
		return 0
	}
	return end - start
}

// isRestartableBlock2Request reports whether a Block2 transfer that answers
// request may start again from block 0, e.g. if its representation changes. Its
// continuation repeats the request without a payload, so only a GET, which
// is safe and has none, is repeated (RFC 7959 section 2.4). A continuation of
// FETCH would be a new FETCH without its payload.
func isRestartableBlock2Request(request *pool.Message) bool {
	return request != nil && request.Code() == codes.GET
}

// checkBlock2Representation checks that block r of a response received in
// Block2 blocks comes from the representation of the blocks received before
// it, held in mg (RFC 7959 section 2.4). Every block must keep the OSCORE
// protection and identity of the transfer; with SetRequireBlock2ETag, every
// block but the last of a 2.05 response must carry an ETag. Block 0 defines
// the representation: a block 0 whose response code or ETag differs, also in
// the presence of the ETag, replaces the transfer. Every later block must keep
// the response code, the ETag and its presence. When the ETag of a later block
// of a response to GET changes, the transfer starts again from block 0 (see
// restartBlock2Transfer). Otherwise it returns ErrBlock2ETagMismatch. A block
// with the OSCORE option is not checked for its ETag: that is protected inside
// it, and OSCORE verifies the reassembled message.
//
// A block 0 with the Observe option starts a transfer of its own (see
// handleObserveResponse), so a block 0 that reaches an existing transfer is
// one the client asked for and carries no newer notification.
func (b *BlockWise[C]) checkBlock2Representation(r *pool.Message, mg *messageGuard, block receivedBlock, sentRequest *pool.Message) error {
	if err := checkBlock2Protection(mg, block); err != nil {
		return err
	}
	oscore := r.HasOption(message.OSCORE)
	etag, has := block2ETag(r)
	if !oscore && block.more && !has && b.requiresBlock2ETag(r.Code()) {
		return fmt.Errorf("%w: non-final block has no ETag", ErrBlock2ETagMismatch)
	}
	cached := mg.Message
	cachedETag, cachedHas := block2ETag(cached)
	sameCode := r.Code() == cached.Code()
	sameETag := oscore || (has == cachedHas && bytes.Equal(etag, cachedETag))
	if block.num == 0 {
		return b.acceptBlock2Block0(r, mg, block, sameCode && sameETag)
	}
	if !sameCode {
		return fmt.Errorf("%w: response code changed from %v to %v", ErrBlock2ETagMismatch, cached.Code(), r.Code())
	}
	if sameETag {
		return nil
	}
	if has != cachedHas {
		return fmt.Errorf("%w: ETag added or removed", ErrBlock2ETagMismatch)
	}
	if !isRestartableBlock2Request(sentRequest) || mg.representationRestarts >= maxBlock2RepresentationRestarts {
		return fmt.Errorf("%w: ETag changed", ErrBlock2ETagMismatch)
	}
	return b.restartBlock2Transfer(r, mg, block)
}

// acceptBlock2Block0 takes block 0 r into the transfer in mg. Block 0 defines
// the representation: one that is not the same, by its response code or its
// ETag, also in the presence of the ETag, replaces the transfer, and the block
// 0 the transfer restarted for gives it its options.
func (b *BlockWise[C]) acceptBlock2Block0(r *pool.Message, mg *messageGuard, block receivedBlock, same bool) error {
	if !same {
		return b.replaceBlock2Representation(r, mg, block)
	}
	if mg.awaitingBlock0 {
		adoptBlock0Options(r, mg)
	}
	return nil
}

// checkBlock2Protection checks that block is protected like the blocks of the
// transfer in mg: by OSCORE or not, and then under the same identity. A
// mismatch of identities wraps ErrBlock2TransferIdentityMismatch. The
// transport already refuses an unprotected response to a protected request
// and verifies a protected one with the security context of its request, so
// this is defense in depth: the transfer is keyed by token alone, and must not
// combine blocks that the transport would not pair the same way.
func checkBlock2Protection(mg *messageGuard, block receivedBlock) error {
	if mg.identity.protected != block.identity.protected {
		return ErrMixedProtectionBlock2Transfer
	}
	if mg.identity != block.identity {
		return fmt.Errorf("%w: %w", ErrBlock2TransferIdentityMismatch, ErrRequestEntityIncomplete)
	}
	return nil
}

// adoptBlock0Options gives the transfer in mg the options of block 0 r of its
// representation, as its metadata, such as Content-Format or Max-Age, is that
// of block 0. It keeps the Observe option of a notification, which r, a block
// the client asked for, does not carry (RFC 7959 section 2.6).
func adoptBlock0Options(r *pool.Message, mg *messageGuard) {
	observe, observeErr := mg.Observe()
	mg.ResetOptionsTo(r.Options())
	if observeErr == nil && !r.HasOption(message.Observe) {
		mg.SetObserve(observe)
	}
	mg.awaitingBlock0 = false
}

// truncateBlock2Transfer drops the blocks mg holds.
func (b *BlockWise[C]) truncateBlock2Transfer(mg *messageGuard, block receivedBlock) error {
	payloadFile, ok := mg.Body().(*memfile.File)
	if !ok {
		return fmt.Errorf("invalid body type(%T) stored in receivingMessagesCache", mg.Body())
	}
	if err := payloadFile.Truncate(0); err != nil {
		return fmt.Errorf("cannot truncate cached response: %w", err)
	}
	b.setReceived(block.exchangeKey, mg, 0)
	mg.requests.restart()
	return nil
}

// replaceBlock2Representation makes block 0 r, whose representation is not
// that of the blocks mg holds, start the transfer anew. It does not count as
// a restart: it costs the client no request it would not send anyway.
func (b *BlockWise[C]) replaceBlock2Representation(r *pool.Message, mg *messageGuard, block receivedBlock) error {
	if err := b.truncateBlock2Transfer(mg, block); err != nil {
		return err
	}
	mg.SetCode(r.Code())
	adoptBlock0Options(r, mg)
	if b.debug != nil {
		b.debugf("blockwise: representation changed, replace block2 transfer token=%x", block.token)
	}
	return nil
}

// restartBlock2Transfer drops the blocks mg holds of a representation that
// changed at block r, a block after block 0, and makes the client ask for
// block 0 of the new one: r is not appended. The transfer takes the ETag of r
// at once and the other options of the new representation from its block 0
// (see adoptBlock0Options). At most maxBlock2RepresentationRestarts restarts
// are made per transfer.
func (b *BlockWise[C]) restartBlock2Transfer(r *pool.Message, mg *messageGuard, block receivedBlock) error {
	if err := b.truncateBlock2Transfer(mg, block); err != nil {
		return err
	}
	mg.representationRestarts++
	etag, _ := block2ETag(r)
	mg.Remove(message.ETag)
	mg.SetOptionBytes(message.ETag, bytes.Clone(etag))
	mg.awaitingBlock0 = true
	if b.debug != nil {
		b.debugf("blockwise: representation changed, restart block2 transfer num=%d token=%x", block.num, block.token)
	}
	return nil
}

// rejectBlock2Transfer ends the wait, with err, of the Do whose request the
// rejected Block2 block answers, so it returns err rather than waiting for its
// context. That is the Do that sent sentRequest, the request the block was
// validated against, not one that took its token since it returned, and only
// while it waits (see responseFailure.fail). For the request of an
// observation, the rejection ends the wait of its registration for the first
// response as responseWaitFailer tells: a rejected response without Observe
// ends it whatever the error, unless the block is not verified yet, one with
// Observe only when refused for its size. A block that answers a continuation ends it first, see
// endRejectedContinuation.
func (b *BlockWise[C]) rejectBlock2Transfer(r *pool.Message, block receivedBlock, sentRequest *pool.Message, err error) {
	if block.continuation != nil {
		b.endRejectedContinuation(block, err)
		return
	}
	if sentRequest == nil {
		return
	}
	if fail := b.responseWaitFailer(sentRequest.Context(), rejectedResponse{
		observed:   rejectedResponseObserved(r, block),
		unverified: isUnverifiedBlock(r, sentRequest),
	}); fail != nil {
		fail(err)
	}
}

// rejectedResponseObserved reports whether the response that block r, a
// Block2 block that answers no continuation, belongs to carries Observe. Only
// its block 0 tells: a notification whose rest is fetched has a continuation,
// so a later block on the token of the request belongs to a response whose
// block 0 had no Observe, even if the server repeats Observe in it.
func rejectedResponseObserved(r *pool.Message, block receivedBlock) bool {
	return block.num == 0 && r.HasOption(message.Observe)
}

// endRejectedContinuation ends the continuation of a notification whose
// transfer was rejected at block with err, and the transfer: the client asks
// for no more blocks of it, so it would only hold its entry until it expires,
// and a later block of the rejected representation would open or complete the
// transfer again. Only when the rejection is the first reply to end the
// continuation does a Do waiting for the first notification return err: when
// another reply ended it, that reply decides the outcome.
func (b *BlockWise[C]) endRejectedContinuation(block receivedBlock, err error) {
	if block.continuation == nil {
		return
	}
	sending := b.dropContinuation(block)
	if sending == nil {
		return
	}
	sending.failWait(err)
	if b.debug != nil {
		b.debugf("blockwise: end continuation token=%x of observation token=%x: its transfer was rejected", block.token, block.continuation.token)
	}
}

// dropContinuation ends the continuation that block answers, if any, and its
// transfer. It returns the entry of the continuation, or nil when there is none
// or another reply ended it. The caller tells the registration that waits for
// the response that it will not be fetched (see observeContinuation.endFetch).
func (b *BlockWise[C]) dropContinuation(block receivedBlock) *sendingMessage {
	if block.continuation == nil {
		return nil
	}
	sending := b.endClaimedContinuation(receivedMessageSendingKey(block.exchangeKey, block.sendingKey), block.remoteAddr)
	if sending != nil {
		b.deleteReceivedMessage(block.exchangeKey)
	}
	return sending
}

func (b *BlockWise[C]) validateCachedReceivedBlock(
	r *pool.Message,
	block receivedBlock,
	payloadSize, off int64,
) error {
	if block.blockType == message.Block1 {
		if err := validateCachedBlock1(r, block, payloadSize, off); err != nil {
			return err
		}
	}
	return b.checkReassembledPayloadSize(r, off, block.sizeType)
}

func validateBlock1ProtectionIdentity(mg *messageGuard, block receivedBlock) error {
	if mg.identity.protected != block.identity.protected {
		return ErrMixedProtectionBlock1Transfer
	}
	if mg.identity != block.identity {
		return ErrBlock1TransferIdentityMismatch
	}
	return nil
}

func validateCachedBlock1(
	r *pool.Message,
	block receivedBlock,
	payloadSize, off int64,
) error {
	// processCachedReceivedBlock checked the identity of the block already.
	if block.more {
		if err := checkFullBlock(r, block.reqSzx); err != nil {
			return err
		}
	}
	if off > payloadSize || off < payloadSize && !block.more {
		return fmt.Errorf("%w: block %v at offset %v, have %v bytes",
			ErrRequestEntityIncomplete, block.num, off, payloadSize)
	}
	return nil
}

// reassembledPayloadLimit returns the largest payload that a message
// reassembled from r and the blocks that come with it may have, zero for no
// limit. sizeOption is Size2 for a Block2 transfer, which the limit of
// received responses also bounds.
func (b *BlockWise[C]) reassembledPayloadLimit(r *pool.Message, sizeOption message.OptionID) int64 {
	limit := b.maxReassembledPayloadSize
	if b.maxReassembledPayloadSizeOSCORE && !r.HasOption(message.OSCORE) {
		limit = 0
	}
	if sizeOption == message.Size2 && b.maxReceiveResponseBodySize > 0 &&
		(limit <= 0 || b.maxReceiveResponseBodySize < limit) {
		limit = b.maxReceiveResponseBodySize
	}
	return limit
}

func (b *BlockWise[C]) checkReassembledPayloadSize(r *pool.Message, off int64, sizeOption message.OptionID) error {
	limit := b.reassembledPayloadLimit(r, sizeOption)
	if limit <= 0 {
		return nil
	}
	size := off
	if r.Body() != nil {
		bodySize, err := r.BodySize()
		if err != nil {
			return payloadSizeError(err)
		}
		size += bodySize
	}
	if expectedSize, err := r.GetOptionUint32(sizeOption); err == nil {
		size = max(size, int64(expectedSize))
	}
	if size > limit {
		return fmt.Errorf("%w: reassembled payload size %d exceeds limit %d",
			ErrRequestEntityTooLarge, size, limit)
	}
	return nil
}

// isForgottenDuplicate reports whether r is a Block2 block after block 0 in a
// duplicate ACK that handledLaterBlocks no longer holds: it matches no
// outstanding message, and it is not the next block of the transfer in mg, which
// may be that of a newer representation, or the transfer waits for block 0. The
// ACK it repeats has requested the next block, in a Confirmable message, which
// the transport retransmits. A transfer without any block tells nothing: r may
// be what started it.
func isForgottenDuplicate(r *pool.Message, mg *messageGuard, block receivedBlock) bool {
	if block.num == 0 || !isUnmatchedACK(r) {
		return false
	}
	payloadSize, err := mg.BodySize()
	if err != nil {
		return false
	}
	return mg.awaitingBlock0 || (payloadSize > 0 && block.num*block.szx.Size() != payloadSize)
}

// admitNextBlock reports, as an error, why block r, the next one of the transfer
// of mg, is not appended to it.
func (b *BlockWise[C]) admitNextBlock(r *pool.Message, mg *messageGuard, block receivedBlock) error {
	if !block.more && block.beforeComplete != nil && !block.beforeComplete(r) {
		b.keepRefusedTransfer(block.exchangeKey, mg)
		return ErrSendingMessagesCacheFull
	}
	if !mg.requests.advance() {
		// The request for this block failed just before, which ends the
		// transfer and the wait for the response: the block must not start
		// another transfer (see errReceivedTransferEnded), or that would
		// seem to go on.
		return fmt.Errorf("%w: block %v came as the request for it failed", ErrRequestEntityIncomplete, block.num)
	}
	return nil
}

func (b *BlockWise[C]) appendReceivedBlock(w *responsewriter.ResponseWriter[C], r *pool.Message, mg *messageGuard, next func(w *responsewriter.ResponseWriter[C], r *pool.Message), block receivedBlock, sentRequest *pool.Message, payloadFile *memfile.File, payloadSize, off int64) error {
	if off != payloadSize {
		return b.sendReceivedBlockContinue(w, r, mg, block, sentRequest, payloadSize)
	}
	if err := b.admitNextBlock(r, mg, block); err != nil {
		return err
	}
	payloadSize, err := copyToPayloadFromOffset(r, payloadFile, off)
	if err != nil {
		return fmt.Errorf("cannot copy data to payload: %w", err)
	}
	b.setReceived(block.exchangeKey, mg, payloadSize)
	cachedReceivedMessage := mg.Message
	b.refreshReceiveExpiration(block, mg, payloadSize > off)
	if block.more {
		return b.sendReceivedBlockContinue(w, r, mg, block, sentRequest, payloadSize)
	}
	mg.completed.Store(true)
	// Only once the response is delivered: it may complete a registration.
	defer mg.endFetch()
	b.deleteReceivedMessageIfCurrent(block.exchangeKey, mg)
	if !b.claimCompletedContinuation(block) {
		return nil
	}
	defer block.continuation.endFetch()
	if block.blockType == message.Block1 {
		// Options excluded from the matching key can change between blocks.
		// The handler must see those of the request that completes the transfer.
		cachedReceivedMessage.ResetOptionsTo(r.Options())
	}
	cachedReceivedMessage.Remove(block.blockType)
	cachedReceivedMessage.Remove(block.sizeType)
	cachedReceivedMessage.SetType(r.Type())
	if block.blockType == message.Block1 {
		// Request-Tag only ties the blocks of the body together (RFC 9175
		// section 3.2); the reassembled request does not carry it.
		cachedReceivedMessage.Remove(message.RequestTag)
		// The handler answers the request that completes the transfer (RFC
		// 7959 section 2.5), so it sees that exchange: its context with the
		// callbacks run after its response is written, the path it arrived
		// on, its message ID and its order of receipt. A reassembled Block2
		// response keeps the context of its first block, which carries
		// values such as the authenticated sequence number of a notification.
		cachedReceivedMessage.SetContext(r.Context())
		cachedReceivedMessage.SetControlMessage(r.ControlMessage())
		cachedReceivedMessage.SetMessageID(r.MessageID())
		cachedReceivedMessage.SetSequence(r.Sequence())
	}
	deliverAsNotification(cachedReceivedMessage, block)
	if !bytes.Equal(cachedReceivedMessage.Token(), block.token) && block.sending != nil {
		b.deleteSendingMessageIfCurrent(receivedMessageSendingKey(block.exchangeKey, block.sendingKey), block.sending)
	}
	if block.blockType == message.Block1 {
		// The completed request belongs to the final block's exchange.
		cachedReceivedMessage.SetToken(block.token)
	}
	_, err = cachedReceivedMessage.Body().Seek(0, io.SeekStart)
	if err != nil {
		return fmt.Errorf("cannot seek to start of cachedReceivedMessage request: %w", err)
	}
	if b.debug != nil {
		b.debugf("blockwise: reassembly complete block_type=%v code=%v mid=%d token=%x payload_size=%d", block.blockType, cachedReceivedMessage.Code(), r.MessageID(), block.token, payloadSize)
	}
	next(w, cachedReceivedMessage)
	return nil
}

// claimCompletedContinuation claims the continuation whose transfer block, the
// last block, completes, as any other reply that ends it does. It reports
// false, for the reassembled representation to be dropped, when another reply
// to the continuation, such as one without Block2 or an error, ended it while
// the block was being appended: only the first reply is delivered, and none
// when the first one is an error. It also reports false, and ends the
// continuation, when the continuation fetches the rest of the response to a
// request of a Do that returned (see answersReturnedDo). A transfer that
// continues no notification has nothing to claim.
func (b *BlockWise[C]) claimCompletedContinuation(block receivedBlock) bool {
	if block.blockType != message.Block2 || block.continuation == nil {
		return true
	}
	key := receivedMessageSendingKey(block.exchangeKey, block.sendingKey)
	element := b.claimContinuation(key, block.remoteAddr)
	if element == nil {
		if b.debug != nil {
			b.debugf("blockwise: drop reassembled notification token=%x of observation token=%x: its continuation was answered already", block.token, block.continuation.token)
		}
		return false
	}
	if block.continuation.answersReturnedDo() {
		b.deleteSendingMessageIfCurrent(key, element)
		b.debugReturnedDo(block.token, block.continuation)
		return false
	}
	return true
}

// debugReturnedDo logs that the response with token, completed by the
// continuation, is dropped because the Do whose request it answers returned.
func (b *BlockWise[C]) debugReturnedDo(token message.Token, continuation *observeContinuation) {
	if b.debug != nil {
		b.debugf("blockwise: drop response token=%x to the request token=%x: its Do returned", token, continuation.token)
	}
}

// keepRefusedTransfer keeps the transfer of mg, whose last block was refused
// with 5.03, for the transfer timeout from now, so the client can repeat that
// block after Max-Age even late in the transfer. It does so once per transfer:
// a peer that keeps the sending messages cache full cannot keep the received
// blocks for longer than twice the timeout.
func (b *BlockWise[C]) keepRefusedTransfer(exchangeKey blockwiseKey, mg *messageGuard) {
	if !mg.refusalExtended.CompareAndSwap(false, true) {
		return
	}
	if e := b.receivingMessagesCache.Load(exchangeKey); e != nil && e.Data() == mg {
		e.ValidUntil.Store(time.Now().Add(b.expiration))
	}
}

func (b *BlockWise[C]) refreshReceiveExpiration(block receivedBlock, mg *messageGuard, newData bool) {
	if !block.more || block.blockType != message.Block1 || !b.rollingExpiration || !newData {
		return
	}
	// An expired transfer stays expired: a newer transfer may have replaced it.
	if e := b.receivingMessagesCache.Load(block.exchangeKey); e != nil && e.Data() == mg {
		e.ValidUntil.Store(time.Now().Add(b.expiration))
	}
}

// refuseBlock2Restart handles Block2 block r of the response to sentRequest,
// received while less than one block of the body is held. Only block 0 could
// follow, but the server takes a request for block 0 as a new request and runs
// it once more, this time without the payload, so it is made only for a GET
// (see isRestartableBlock2Request).
//
// A block 0 that is not a full block though more follow, and any block of a
// continuation whose transfer was lost, end the wait for the response or the
// continuation. Only the former does not end the wait when OSCORE has yet to
// verify it, as the authentic response may still come. Another
// block may be a late copy of one of a response that was already delivered: it
// is dropped without an error, which would reject a confirmable block with RST.
// It ends the transfer only when it answers the last request that may get the
// next block (see EndContinuation).
func (b *BlockWise[C]) refuseBlock2Restart(r *pool.Message, mg *messageGuard, block receivedBlock, sentRequest *pool.Message, payloadSize int64) error {
	err := fmt.Errorf("%w: not asking again for block 0 of the response to %v", ErrRequestEntityIncomplete, sentRequest.Code())
	// A full block 0 while a transfer waits for its next block is only of a
	// larger size than that one, and is dropped as any other such block.
	incomplete := block.num == 0 && (payloadSize == 0 || checkFullBlock(r, block.reqSzx) != nil)
	unverified := isUnverifiedBlock(r, sentRequest)
	lastAnswer := endAnsweredRequest(r.Context()) && !unverified
	if incomplete && unverified {
		if sending := b.dropContinuation(block); sending != nil {
			sending.continuationOf.endFetch()
		}
		return err
	}
	rejected := incomplete || block.continuation != nil && payloadSize == 0
	if rejected {
		b.rejectBlock2Transfer(r, block, sentRequest, err)
	}
	if incomplete {
		return err
	}
	if mg != nil && payloadSize == 0 {
		// The transfer that the block itself opened, not one that waits for
		// its next block, of a smaller size than this one.
		b.deleteReceivedMessageIfCurrent(block.exchangeKey, mg)
	}
	if lastAnswer && !rejected {
		// Not a late copy, but the answer to our last request for the block.
		b.endAnsweredBlock2Transfer(r, mg, block, sentRequest, err)
	}
	b.errors(err)
	return nil
}

// endAnsweredBlock2Transfer ends the transfer of mg with err, as block r
// answers the last request that continues it. Another transfer that is stored
// now has requests of its own and goes on.
func (b *BlockWise[C]) endAnsweredBlock2Transfer(r *pool.Message, mg *messageGuard, block receivedBlock, sentRequest *pool.Message, err error) {
	answered, ok := r.Context().Value(answeredRequestKey{}).(*blockRequest)
	current := cachedReceivedMessageGuardByToken(b, block.exchangeKey)
	if ok && current != nil && answered.requests != &current.requests {
		return
	}
	b.rejectBlock2Transfer(r, block, sentRequest, err)
	if mg != nil {
		b.deleteReceivedMessageIfCurrent(block.exchangeKey, mg)
	}
}

// unansweredContinuationError marks the error with which the request for the
// next block of a notification failed, for responseWaitFailer.
type unansweredContinuationError struct {
	err error
}

func (e *unansweredContinuationError) Error() string {
	return e.err.Error()
}

func (e *unansweredContinuationError) Unwrap() error {
	return e.err
}

// failedContinuationEnder returns what ends the transfer of mg when the
// request for its next block, at offset, sent in reply to block r, fails
// (see EndContinuation). It does nothing when that request no longer
// matters: the transfer went on or started anew, another request for the
// block may get the answer, or the transfer is complete or was replaced. mg
// is nil when r started no transfer: then a transfer started meanwhile goes
// on. It ends the wait for the response as the rejection of r does (see
// rejectBlock2Transfer), except that r may be any block of the transfer: one
// that answers no continuation belongs to a response without Observe.
func (b *BlockWise[C]) failedContinuationEnder(r *pool.Message, mg *messageGuard, block receivedBlock, sentRequest *pool.Message, offset int64) continuationEnd {
	unverified := isUnverifiedBlock(r, sentRequest)
	fail := b.responseWaitFailer(sentRequest.Context(), rejectedResponse{unverified: unverified})
	var request *blockRequest
	if requests := continuingRequests(mg, block, sentRequest); requests != nil {
		request = requests.add(r.Context(), offset)
	}
	// Once the connection is closed, no verified response will come either.
	failClosed := b.responseWaitFailer(sentRequest.Context(), rejectedResponse{})
	return continuationEnd{request: request, fail: failClosed, end: func(err error) {
		if request != nil && !request.failed(err) || b.receivedTransferWentOn(mg, block) {
			return
		}
		err = requestnotsent.MaybeSent(err)
		if block.continuation == nil {
			b.endReceivedTransfer(mg, block, fail, err)
			return
		}
		if !unverified {
			err = &unansweredContinuationError{err: err}
		}
		b.endRejectedContinuation(block, err)
	}}
}

// receivedTransferWentOn reports whether a failed request for the next block of
// the transfer of mg, or for the first one when mg is nil, no longer matters:
// the transfer is complete, or another one took its place. One that no request
// continued did not: it may be that of a block that is about to be refused.
func (b *BlockWise[C]) receivedTransferWentOn(mg *messageGuard, block receivedBlock) bool {
	if mg != nil && (mg.completed.Load() || mg.replaced.Load()) {
		return true
	}
	current := cachedReceivedMessageGuardByToken(b, block.exchangeKey)
	return current != nil && current != mg && !current.answersNoRequestInFlight() && current.requests.continued()
}

// endReceivedTransfer removes the transfer of mg, unless nil, and ends the wait
// for its response with fail, unless nil.
func (b *BlockWise[C]) endReceivedTransfer(mg *messageGuard, block receivedBlock, fail func(error), err error) {
	if mg != nil {
		b.deleteReceivedMessageIfCurrent(block.exchangeKey, mg)
	}
	if fail != nil {
		fail(err)
	}
}

// continuingRequests returns the requests that a request for the next block of
// the transfer of mg counts to. Without a transfer, when mg is nil, it is one
// that asks for the first block again: these are counted for the Do or the
// continuation of a notification that waits for the response. It returns nil
// for the registration of an observation, which has no such place.
func continuingRequests(mg *messageGuard, block receivedBlock, sentRequest *pool.Message) *blockRequests {
	switch {
	case mg != nil:
		return &mg.requests
	case block.continuation != nil:
		return &block.continuation.restarts
	}
	if wait := responseFailureOf(sentRequest.Context()); wait != nil {
		return &wait.restarts
	}
	return nil
}

// sendReceivedBlockContinue asks for the next block of the transfer of mg, or for
// the first one when mg is nil, as r started no transfer.
func (b *BlockWise[C]) sendReceivedBlockContinue(w *responsewriter.ResponseWriter[C], r *pool.Message, mg *messageGuard, block receivedBlock, sentRequest *pool.Message, payloadSize int64) error {
	if b.continuationEnded(block) {
		// Another reply or the end of the observation ended the
		// continuation while the block was processed: request no more of
		// its representation with the retired token, and drop its
		// transfer, which the end of the continuation may have missed.
		// Nothing else uses the retired token.
		b.deleteReceivedMessage(block.exchangeKey)
		if b.debug != nil {
			b.debugf("blockwise: drop block num=%d token=%x: its continuation ended", block.num, block.token)
		}
		return nil
	}
	szx := getSzx(block.szx, block.maxSzx)
	if block.blockType == message.Block2 && payloadSize < szx.Size() && !isRestartableBlock2Request(sentRequest) {
		return b.refuseBlock2Restart(r, mg, block, sentRequest, payloadSize)
	}
	num := block.num
	sendMessage := b.cc.AcquireMessage(r.Context())
	sendMessage.SetToken(block.token)
	if block.blockType == message.Block2 {
		sendMessage.SetContext(withContinuationEnd(
			context.WithValue(continuationContext(r, r), continuationTransferKey{}, mg),
			b.failedContinuationEnder(r, mg, block, sentRequest, payloadSize),
		))
		num = payloadSize / szx.Size()
		sendMessage.ResetOptionsTo(sentRequest.Options())
		sendMessage.SetCode(sentRequest.Code())
		sendMessage.Remove(message.Observe)
		sendMessage.Remove(message.Block1)
		sendMessage.Remove(message.Size1)
		sendMessage.Remove(message.QBlock1)
		sendMessage.Remove(message.QBlock2)
	} else {
		sendMessage.SetCode(codes.Continue)
	}
	respBlock, err := EncodeBlockOption(szx, num, block.more)
	if err != nil {
		b.cc.ReleaseMessage(sendMessage)
		return fmt.Errorf("cannot encode block option(%v,%v,%v): %w", szx, num, block.more, err)
	}
	sendMessage.SetOptionUint32(block.blockType, respBlock)
	w.SetMessage(sendMessage)
	return nil
}
