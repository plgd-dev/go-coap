package blockwise

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"hash/fnv"
	"io"
	"net"
	"strconv"
	"sync"
	"time"

	"github.com/dsnet/golib/memfile"
	"github.com/plgd-dev/go-coap/v3/internal/deregistration"
	"github.com/plgd-dev/go-coap/v3/message"
	"github.com/plgd-dev/go-coap/v3/message/codes"
	"github.com/plgd-dev/go-coap/v3/message/pool"
	"github.com/plgd-dev/go-coap/v3/net/blockwise/internal/blocks"
	"github.com/plgd-dev/go-coap/v3/net/blockwise/qblock"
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
)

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
	receivingMessagesCache           *cache.Cache[uint64, *messageGuard]
	receivingMessagesCacheMaxEntries *atomic.Int64
	block1Transfers                  *transferIndex[block1Position, *messageGuard]
	// block1Positions supports foreign-identity rejection after an exact miss.
	block1Positions                 *transferIndex[block1PositionWithoutIdentity, *messageGuard]
	sendingMessagesCache            *cache.Cache[uint64, *sendingMessage]
	block2Transfers                 *transferIndex[block2Position, *sendingMessage]
	errors                          func(error)
	getSentRequestFromOutside       func(token message.Token) (*pool.Message, bool)
	expiration                      time.Duration
	rollingExpiration               bool
	maxReceiveBodySize              int64
	maxReassembledPayloadSize       int64
	maxReassembledPayloadSizeOSCORE bool
	qblock                          *qblock.Engine[C]
}

// SetRollingExpiration resets the Block1 transfer expiration on each new block.
func (b *BlockWise[C]) SetRollingExpiration(enabled bool) {
	b.rollingExpiration = enabled
}

// SetMaxReceiveBodySize limits incoming Block1 body size. A nonpositive size
// disables the classic Block1 limit; Q-Block1 then retains its built-in default
// limit. The limit applies to Block1 requests only, not to Block2 responses.
func (b *BlockWise[C]) SetMaxReceiveBodySize(size int64) {
	b.maxReceiveBodySize = max(size, 0)
	b.qblock.SetMaxReceiveBodySize(size)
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
	// mutex protects Message's lifetime and the body's seek position.
	mutex sync.Mutex
	// matchingKey allows a Block2 continuation with a changed token to resume the
	// transfer (RFC 9175 §3.3), 0 disables it.
	matchingKey uint64
	completed   bool
	requestCode codes.Code
	// endpoint identifies the endpoint that owns an outgoing Block2 response,
	// and is used only when invalidating observation transfers.
	endpoint string
	// trackedRequest distinguishes request entries from cached responses.
	trackedRequest bool
	// peerEndpoint records the destination of a request tracked by Do. A reply
	// arriving from another address (for example, through an asymmetric proxy)
	// is not paired by token alone.
	peerEndpoint string
	// identity is the OSCORE protection identity of the request this response
	// answers. A continuation must present the same identity to resume it.
	identity blockProtectionIdentity
}

// sendingMatch describes the request whose response is sent block-wise.
type sendingMatch struct {
	key      uint64
	code     codes.Code
	endpoint string
	identity blockProtectionIdentity
}

func newSendingMessage(msg *pool.Message) *sendingMessage {
	return &sendingMessage{Message: msg}
}

type messageGuard struct {
	received atomic.Int64

	*pool.Message
	*semaphore.Weighted
	// matchingKey (RFC 9175 §3.3) and received are read without the semaphore,
	// so a token-changed continuation never waits for another transfer.
	matchingKey uint64
	identity    blockProtectionIdentity
	sendingKey  uint64
}

type block1Position struct {
	matchingKey uint64
	received    int64
	identity    blockProtectionIdentity
}

type block1PositionWithoutIdentity struct {
	matchingKey uint64
	received    int64
}

type block2Position struct {
	matchingKey uint64
	identity    blockProtectionIdentity
	// observe marks stored notifications, the only transfers that a FETCH
	// continuation can reach through its Observe-less matching key.
	observe bool
}

var (
	errReceivingMessagesCacheFull = errors.New("receiving messages cache is full")
	errNoPairedRequest            = errors.New("cannot request body without paired request")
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
}

func newRequestGuard(request *pool.Message, matchingKey, sendingKey uint64, identity blockProtectionIdentity) *messageGuard {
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
	receivingMessagesCache := cache.NewCache[uint64, *messageGuard]()
	sendingMessagesCache := cache.NewCache[uint64, *sendingMessage]()
	return &BlockWise[C]{
		cc:                               cc,
		receivingMessagesCache:           receivingMessagesCache,
		receivingMessagesCacheMaxEntries: atomic.NewInt64(DefaultReceivingMessagesCacheMaxEntries),
		block1Transfers:                  newTransferIndex[block1Position](receivingMessagesCache),
		block1Positions:                  newTransferIndex[block1PositionWithoutIdentity](receivingMessagesCache),
		sendingMessagesCache:             sendingMessagesCache,
		block2Transfers:                  newTransferIndex[block2Position](sendingMessagesCache),
		errors:                           errors,
		getSentRequestFromOutside:        getSentRequestFromOutside,
		expiration:                       expiration,
		qblock:                           qblock.New(cc, errors),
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

func bufferSize(szx SZX, maxMessageSize uint32) int64 {
	if szx < SZXBERT {
		return szx.Size()
	}
	return (int64(maxMessageSize) / szx.Size()) * szx.Size()
}

// CheckExpirations iterates over caches and remove expired items.
func (b *BlockWise[C]) CheckExpirations(now time.Time) {
	b.receivingMessagesCache.CheckExpirations(now)
	b.sendingMessagesCache.CheckExpirations(now)
	b.qblock.CheckExpirations(now)
}

// storeSendingMessage stores a transfer that onExpire unindexes. The cache has
// no limit; LoadOrStoreWithLimit is used because, unlike LoadOrStore, it calls
// onExpire for an expired entry that it replaces.
func (b *BlockWise[C]) storeSendingMessage(exchangeKey uint64, sending *sendingMessage, expire time.Time) (*cache.Element[*sendingMessage], bool, error) {
	return b.sendingMessagesCache.LoadOrStoreWithLimit(exchangeKey, cache.NewElement(sending, expire, func(d *sendingMessage) {
		b.block2Transfers.remove(exchangeKey, d)
	}), 0)
}

func (b *BlockWise[C]) deleteSendingMessage(exchangeKey uint64) {
	if element, loaded := b.sendingMessagesCache.LoadAndDelete(exchangeKey); loaded {
		b.block2Transfers.remove(exchangeKey, element.Data())
	}
}

func (b *BlockWise[C]) deleteSendingMessageIfCurrent(exchangeKey uint64, expected *cache.Element[*sendingMessage]) {
	removed := false
	b.sendingMessagesCache.ReplaceWithFunc(exchangeKey, func(current *cache.Element[*sendingMessage], loaded bool) (*cache.Element[*sendingMessage], bool) {
		removed = loaded && current == expected
		return current, !loaded || removed
	})
	if removed {
		b.block2Transfers.remove(exchangeKey, expected.Data())
	}
}

// setReceived publishes the received offset of a transfer and moves its index
// entries to it. Change the offset only here: a lookup for the new offset does
// not find an entry still indexed under the old one.
func (b *BlockWise[C]) setReceived(exchangeKey uint64, mg *messageGuard, received int64) {
	mg.received.Store(received)
	if mg.matchingKey == 0 {
		return
	}
	b.block1Transfers.move(exchangeKey, mg, block1Position{
		matchingKey: mg.matchingKey,
		received:    received,
		identity:    mg.identity,
	})
	b.block1Positions.move(exchangeKey, mg, block1PositionWithoutIdentity{
		matchingKey: mg.matchingKey,
		received:    received,
	})
}

func (b *BlockWise[C]) deleteReceivedMessage(exchangeKey uint64) {
	if element, loaded := b.receivingMessagesCache.LoadAndDelete(exchangeKey); loaded {
		b.block1Transfers.remove(exchangeKey, element.Data())
		b.block1Positions.remove(exchangeKey, element.Data())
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
func addBlock1RequestTagIfRequired(r *pool.Message, maxSZX SZX) (func(), error) {
	if r.HasOption(message.RequestTag) || !isRequestCode(r.Code()) || !isBodyMethod(r.Code()) {
		return func() {
			// Nothing to clean up: no Request-Tag was added by this function.
		}, nil
	}
	payloadSize, err := r.BodySize()
	if err != nil {
		return nil, payloadSizeError(err)
	}
	if payloadSize <= maxSZX.Size() {
		return func() {
			// Nothing to clean up: single-block requests do not get a Request-Tag.
		}, nil
	}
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
	cleanupRequestTag, err := addBlock1RequestTagIfRequired(r, maxSzx)
	if err != nil {
		return nil, err
	}
	defer cleanupRequestTag()
	exchangeKey, err := getExchangeKey(r.Token(), remoteAddr)
	if err != nil {
		return nil, err
	}

	expire, _ := r.Context().Deadline()
	sending := newSendingMessage(r)
	sending.trackedRequest = true
	if remoteAddr != nil {
		sending.peerEndpoint = remoteAddr.String()
	}
	sending.mutex.Lock()
	_, loaded, err := b.storeSendingMessage(exchangeKey, sending, expire)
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
		sending.mutex.Lock()
		defer sending.mutex.Unlock()
		b.deleteSendingMessage(exchangeKey)
		// A partial response is no longer useful after the request returns.
		b.deleteReceivedMessage(exchangeKey)
		// A continuation may have loaded this entry before it was removed.
		sending.Message = nil
	}()
	req, err := b.prepareSendingRequest(r, maxSzx, maxMessageSize)
	sending.mutex.Unlock()
	if err != nil {
		return nil, err
	}
	if req != r {
		defer b.cc.ReleaseMessage(req)
	}
	return do(req)
}

func getExchangeKey(token message.Token, remoteAddr net.Addr) (uint64, error) {
	if len(token) != 0 {
		return token.Hash(), nil
	}
	if remoteAddr == nil {
		return 0, errors.New("cannot get exchange key: remoteAddr is nil")
	}
	h := fnv.New64a()
	_, _ = h.Write([]byte(remoteAddr.String()))
	return h.Sum64(), nil
}

// isRequestCode reports whether code is a request method code (class 0, RFC 7252 §12.1.1).
func isRequestCode(code codes.Code) bool {
	return blocks.IsRequestCode(code)
}

func getMessageExchangeKey(r *pool.Message, remoteAddr net.Addr) (uint64, error) {
	if remoteAddr == nil || !isRequestCode(r.Code()) {
		return getExchangeKey(r.Token(), remoteAddr)
	}
	if len(r.Token()) == 0 {
		// Without a token, the request itself identifies the transfer, so tokenless
		// requests for different resources from one endpoint do not share state.
		return getRequestMatchingKey(r, remoteAddr), nil
	}
	if !isBodyMethod(r.Code()) {
		return getExchangeKey(r.Token(), remoteAddr)
	}
	requestKey := getRequestExchangeMatchingKey(r, remoteAddr)
	h := fnv.New64a()
	var key [8]byte
	binary.BigEndian.PutUint64(key[:], requestKey)
	_, _ = h.Write(key[:])
	_, _ = h.Write(r.Token())
	return h.Sum64(), nil
}

// getRequestMatchingKey identifies "matchable" requests (RFC 9175 §3.3): same endpoint,
// code and options, ignoring block-wise options, OSCORE's per-message option, and elective
// NoCacheKey options. The authenticated OSCORE identity is scoped separately.
func getRequestMatchingKey(r *pool.Message, remoteAddr net.Addr) uint64 {
	return getRequestMatchingKeyWithObserve(r, remoteAddr, true)
}

func getRequestMatchingKeyWithObserve(r *pool.Message, remoteAddr net.Addr, includeObserve bool) uint64 {
	return getRequestMatchingKeyForOptions(r.Code(), r.Options(), remoteAddr, includeObserve)
}

func getRequestMatchingKeyForOptions(code codes.Code, options message.Options, remoteAddr net.Addr, includeObserve bool) uint64 {
	return getRequestKeyForOptions(code, options, remoteAddr, includeObserve, false)
}

func getRequestExchangeMatchingKey(r *pool.Message, remoteAddr net.Addr) uint64 {
	// Block1 exchange state is scoped by the authenticated OSCORE identity.
	// Partial IV belongs to an individual message and is not part of that
	// identity, while Sender/Recipient ID and ID Context remain transfer keys.
	base := getRequestKeyForOptions(r.Code(), r.Options(), remoteAddr, true, false)
	return scopeExchangeKeyToIdentity(base, blockProtectionIdentityFor(r))
}

func getRequestKeyForOptions(code codes.Code, options message.Options, remoteAddr net.Addr, includeObserve, includeOSCORE bool) uint64 {
	h := fnv.New64a()
	writeExchangeKeyPart(h, []byte(remoteAddr.String()))
	var codeBytes [2]byte
	binary.BigEndian.PutUint16(codeBytes[:], uint16(code))
	_, _ = h.Write(codeBytes[:])
	for _, option := range options {
		if !includeObserve && option.ID == message.Observe {
			continue
		}
		if option.ID == message.Block1 || option.ID == message.Block2 ||
			option.ID == message.QBlock1 || option.ID == message.QBlock2 ||
			(!includeOSCORE && option.ID == message.OSCORE) {
			continue
		}
		// RFC 9175 §3.3 matches requests without elective NoCacheKey options (RFC 7252 §5.4.6).
		if option.ID&0x1f == 0x1c {
			continue
		}
		var optionHeader [10]byte
		binary.BigEndian.PutUint16(optionHeader[:2], uint16(option.ID))
		binary.BigEndian.PutUint64(optionHeader[2:], uint64(len(option.Value)))
		_, _ = h.Write(optionHeader[:])
		_, _ = h.Write(option.Value)
	}
	return h.Sum64()
}

// scopeExchangeKeyToIdentity keeps server-side Block2 response state separate
// for protected requests that share an endpoint and token.
func scopeExchangeKeyToIdentity(exchangeKey uint64, identity blockProtectionIdentity) uint64 {
	if !identity.protected {
		return exchangeKey
	}
	h := fnv.New64a()
	var key [8]byte
	binary.BigEndian.PutUint64(key[:], exchangeKey)
	_, _ = h.Write(key[:])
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
	_, _ = h.Write([]byte{flags})
	writeExchangeKeyPart(h, []byte(identity.recipientID))
	writeExchangeKeyPart(h, []byte(identity.idContext))
	writeExchangeKeyPart(h, []byte(identity.rawOption))
	return h.Sum64()
}

func exchangeKeyForIdentity(code codes.Code, exchangeKey uint64, identity blockProtectionIdentity) uint64 {
	if !isRequestCode(code) {
		return exchangeKey
	}
	return scopeExchangeKeyToIdentity(exchangeKey, identity)
}

func getSendingMatchForOptions(code codes.Code, options message.Options, response *pool.Message, requestCode codes.Code, remoteAddr net.Addr, identity blockProtectionIdentity) sendingMatch {
	if remoteAddr == nil || (requestCode != codes.GET && !isBodyMethod(requestCode)) {
		return sendingMatch{identity: identity}
	}
	matchKey := getRequestMatchingKeyForOptions(code, options, remoteAddr, true)
	if requestCode == codes.FETCH && isObserveResponse(response) {
		// Block2 continuation requests omit Observe; key FETCH notifications
		// the same way so a changed-token continuation finds its response.
		matchKey = getRequestMatchingKeyForOptions(code, options, remoteAddr, false)
	}
	return sendingMatch{key: matchKey, code: requestCode, endpoint: remoteAddr.String(), identity: identity}
}

func (b *BlockWise[C]) resolveBlock1ExchangeKey(r *pool.Message, remoteAddr net.Addr, exchangeKey uint64) (uint64, error) {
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
	if num == 0 {
		return exchangeKey, nil
	}
	expectedOffset := num * szx.Size()
	requestKey := getRequestMatchingKey(r, remoteAddr)
	if r.HasOption(message.RequestTag) {
		matchingKey, matches := b.findMatchingBlock1Transfer(requestKey, expectedOffset, blockProtectionIdentityFor(r))
		if matches > 1 {
			return 0, errors.New("cannot identify Block1 continuation: multiple transfers match")
		}
		if matches == 1 {
			return matchingKey, nil
		}
	}
	foreignKey, foreignMatches := b.findForeignBlock1Transfer(requestKey, expectedOffset, blockProtectionIdentityFor(r))
	if foreignMatches > 1 {
		return 0, errors.New("cannot identify foreign Block1 continuation: multiple transfers match")
	}
	if foreignMatches == 1 {
		// Route the foreign block to the existing guard so processReceivedBlock
		// rejects its identity without discarding the original transfer.
		return foreignKey, nil
	}
	return exchangeKey, nil
}

// findMatchingBlock1Transfer does not lock the transfers: the received offset is
// published before the 2.31 response is sent, so it is current for the next block.
func (b *BlockWise[C]) findMatchingBlock1Transfer(
	requestKey uint64,
	expectedOffset int64,
	identity blockProtectionIdentity,
) (uint64, int) {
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

func (b *BlockWise[C]) findForeignBlock1Transfer(
	requestKey uint64,
	expectedOffset int64,
	identity blockProtectionIdentity,
) (uint64, int) {
	// Only route a foreign fragment to an existing guard when it targets the
	// guard's next expected offset. Other offsets are ordinary missing-block
	// requests and must not be used to select (or disturb) another transfer.
	// A transfer of the request's own identity is never foreign: an untagged
	// continuation must not join it (RFC 9175 §3).
	return b.block1Positions.findAcceptedWithCurrentPosition(block1PositionWithoutIdentity{
		matchingKey: requestKey,
		received:    expectedOffset,
	}, func(guard *messageGuard) block1PositionWithoutIdentity {
		return block1PositionWithoutIdentity{
			matchingKey: guard.matchingKey,
			received:    guard.received.Load(),
		}
	}, func(guard *messageGuard) bool {
		return guard.identity != identity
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

func (b *BlockWise[C]) removeCompletedResponseForInitialRequest(r *pool.Message, exchangeKey uint64) {
	if !isInitialBlockRequest(r) {
		return
	}
	element := b.sendingMessagesCache.Load(exchangeKey)
	if element == nil {
		return
	}
	sending := element.Data()
	sending.mutex.Lock()
	defer sending.mutex.Unlock()
	if !sending.completed {
		return
	}
	b.deleteSendingMessageIfCurrent(exchangeKey, element)
}

// mayResumeBlock2 reports whether r can continue a stored Block2 response.
// An Observe request with Block2 num 0 starts a new transfer.
func mayResumeBlock2(r *pool.Message) bool {
	switch r.Code() {
	case codes.POST, codes.PUT, codes.PATCH, codes.IPATCH:
		return isBlock2Continuation(r)
	case codes.GET:
		return !r.HasOption(message.Observe) && isBlock2Continuation(r)
	case codes.FETCH:
		return isBlock2Continuation(r)
	}
	return false
}

func matchesBlock2Request(sending *sendingMessage, requestKey, fetchObserveKey uint64, isFetch bool, identity blockProtectionIdentity) bool {
	sending.mutex.Lock()
	defer sending.mutex.Unlock()
	if sending.Message == nil || sending.identity != identity {
		return false
	}
	return sending.matchingKey == requestKey ||
		(isFetch && isObserveResponse(sending.Message) && sending.matchingKey == fetchObserveKey)
}

// resolveBlock2ExchangeKey finds the Block2 transfer continued by a request with a
// changed token. GET continuations can regenerate the representation when they cannot
// be resolved unambiguously (RFC 7959 §2.4); methods with bodies cannot.
func (b *BlockWise[C]) resolveBlock2ExchangeKey(r *pool.Message, remoteAddr net.Addr, exchangeKey uint64) (uint64, error) {
	if !mayResumeBlock2(r) || b.sendingMessagesCache.Load(exchangeKey) != nil || remoteAddr == nil {
		return exchangeKey, nil
	}
	isGet := r.Code() == codes.GET
	requestKey := getRequestMatchingKey(r, remoteAddr)
	fetchObserveKey := uint64(0)
	if r.Code() == codes.FETCH {
		fetchObserveKey = getRequestMatchingKeyWithObserve(r, remoteAddr, false)
	}
	identity := blockProtectionIdentityFor(r)
	matchingKey, matches := b.findBlock2Continuation(requestKey, fetchObserveKey, identity)
	if matches > 1 {
		if isGet {
			return exchangeKey, nil
		}
		return 0, errors.New("cannot identify Block2 continuation: multiple transfers match")
	}
	if matches == 1 && b.confirmBlock2Continuation(matchingKey, requestKey, fetchObserveKey, r.Code() == codes.FETCH, identity) {
		return matchingKey, nil
	}
	return exchangeKey, nil
}

// findBlock2Continuation looks up stored responses matching the request key and,
// for FETCH, stored notifications matching the Observe-less key, counting at most
// two matches. It looks at all positions in one snapshot of the index, so a
// transfer that leaves the index while another enters it is not counted twice.
func (b *BlockWise[C]) findBlock2Continuation(requestKey, fetchObserveKey uint64, identity blockProtectionIdentity) (uint64, int) {
	positions := []block2Position{
		{matchingKey: requestKey, identity: identity, observe: true},
		{matchingKey: requestKey, identity: identity},
	}
	if fetchObserveKey != 0 && fetchObserveKey != requestKey {
		positions = append(positions, block2Position{matchingKey: fetchObserveKey, identity: identity, observe: true})
	}
	return b.block2Transfers.find(positions...)
}

// confirmBlock2Continuation reports whether the cached transfer under matchingKey
// still matches the request. It does not touch the index: the entry may already
// belong to a transfer that replaced the one the lookup found.
func (b *BlockWise[C]) confirmBlock2Continuation(matchingKey, requestKey, fetchObserveKey uint64, isFetch bool, identity blockProtectionIdentity) bool {
	element := b.sendingMessagesCache.Load(matchingKey)
	if element == nil {
		return false
	}
	return matchesBlock2Request(element.Data(), requestKey, fetchObserveKey, isFetch, identity)
}

func writeExchangeKeyPart(h io.Writer, value []byte) {
	blocks.WriteExchangeKeyPart(h, value)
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
		return nil, fmt.Errorf("unsupported command(%v)", r.Code())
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
	block, err := EncodeBlockOption(maxSzx, 0, true)
	if err != nil {
		return nil, fmt.Errorf("cannot encode block option(%v, %v, %v) to bw request: %w", maxSzx, 0, true, err)
	}
	req.SetOptionUint32(message.Block1, block)
	newBufLen := bufferSize(maxSzx, maxMessageSize)
	buf := make([]byte, newBufLen)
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
	req.SetBody(bytes.NewReader(buf))
	return req, nil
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
func (b *BlockWise[C]) WriteMessage(request *pool.Message, maxSZX SZX, maxMessageSize uint32, remoteAddr net.Addr, writeMessage func(r *pool.Message) error) error {
	if handled, err := b.qblock.WriteNotification(request, remoteAddr); handled {
		return err
	}
	startSendingMessageBlock, err := EncodeBlockOption(maxSZX, 0, true)
	if err != nil {
		return fmt.Errorf("cannot encode start sending message block option(%v,%v,%v): %w", maxSZX, 0, true, err)
	}
	cleanupRequestTag, err := addBlock1RequestTagIfRequired(request, maxSZX)
	if err != nil {
		return err
	}
	defer cleanupRequestTag()
	exchangeKey, err := getExchangeKey(request.Token(), remoteAddr)
	if err != nil {
		return fmt.Errorf("cannot get exchange key from request(%v): %w", request, err)
	}
	identity := blockProtectionIdentity{}
	if !isRequestCode(request.Code()) {
		// On an outgoing response the raw OSCORE option identifies its sender,
		// not the authenticated request identity; only RequestInfo is authoritative.
		if info, ok := oscore.RequestInfoFromContext(request.Context()); ok {
			identity = blockProtectionIdentityFromRequestInfo(info)
		}
		exchangeKey = scopeExchangeKeyToIdentity(exchangeKey, identity)
	}

	if isObserveResponse(request) && remoteAddr != nil {
		b.invalidateObservationTransfers(remoteAddr.String(), nil, true, identity)
	}
	w := newWriteRequestResponse(b.cc, request)
	err = b.startSendingMessage(w, maxSZX, maxMessageSize, startSendingMessageBlock, exchangeKey, sendingMatch{identity: identity})
	if err != nil {
		return fmt.Errorf("cannot start writing request: %w", err)
	}
	return writeMessage(w.Message())
}

// invalidateObservationTransfers invalidates cached transfers for an endpoint and
// OSCORE identity. When matchingKey is non-nil, it further restricts by request key.
func (b *BlockWise[C]) invalidateObservationTransfers(endpoint string, matchingKey *uint64, includeFETCH bool, identity blockProtectionIdentity) {
	var drop []uint64
	b.sendingMessagesCache.Range(func(key uint64, element *cache.Element[*sendingMessage]) bool {
		sending := element.Data()
		sending.mutex.Lock()
		invalidate := (sending.requestCode == codes.GET || (includeFETCH && sending.requestCode == codes.FETCH)) &&
			sending.endpoint == endpoint && sending.matchingKey != 0 &&
			sending.identity == identity &&
			(matchingKey == nil || sending.matchingKey == *matchingKey)
		if invalidate {
			if key == sending.matchingKey {
				drop = append(drop, key)
			}
			sending.matchingKey = 0
			// Unindex before unlocking so that no lookup counts the transfer
			// once it cannot be continued.
			b.block2Transfers.remove(key, sending)
		}
		sending.mutex.Unlock()
		return true
	})
	for _, key := range drop {
		b.deleteSendingMessage(key)
	}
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
	sendMessage := b.cc.AcquireMessage(w.Message().Context())
	sendMessage.SetCode(codes.RequestEntityIncomplete)
	sendMessage.SetToken(token)
	sendMessage.SetType(message.NonConfirmable)
	w.SetMessage(sendMessage)
}

func (b *BlockWise[C]) sendServiceUnavailable(w *responsewriter.ResponseWriter[C], token message.Token) {
	blocks.SendServiceUnavailable(b.cc, w, token)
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
func (b *BlockWise[C]) getSendingMessageCode(token uint64, identity blockProtectionIdentity) (codes.Code, bool) {
	v := b.sendingMessagesCache.Load(token)
	if v == nil {
		return codes.Empty, false
	}
	sending := v.Data()
	sending.mutex.Lock()
	defer sending.mutex.Unlock()
	if sending.Message == nil || sending.identity != identity {
		return codes.Empty, false
	}
	return sending.Code(), true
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
}

type incomingMessageContext[C Client] struct {
	maxSZX             SZX
	maxMessageSize     uint32
	remoteAddr         net.Addr
	exchangeKey        uint64
	sendingExchangeKey uint64
	identity           blockProtectionIdentity
	next               func(w *responsewriter.ResponseWriter[C], r *pool.Message)
	unpairedResponse   func(w *responsewriter.ResponseWriter[C], r *pool.Message)
}

type incomingExchangeKeys struct {
	exchange        uint64
	sendingExchange uint64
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
		maxSZX:             maxSZX,
		maxMessageSize:     maxMessageSize,
		remoteAddr:         remoteAddr,
		exchangeKey:        keys.exchange,
		sendingExchangeKey: keys.sendingExchange,
		identity:           identity,
		next:               next,
		unpairedResponse:   unpairedResponse,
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
	if b.qblock.Handle(w, r, maxSZX, remoteAddr, next) {
		return false
	}
	token := received.token

	exchangeKey, err := getMessageExchangeKey(r, remoteAddr)
	if err != nil {
		b.errors(fmt.Errorf("cannot get exchange key from request(%v): %w", r, err))
		return false
	}
	exchangeKey, err = b.resolveBlock1ExchangeKey(r, remoteAddr, exchangeKey)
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
	b.removeCompletedResponseForInitialRequest(r, sendingExchangeKey)
	sendingExchangeKey, err = b.resolveBlock2ExchangeKey(r, remoteAddr, sendingExchangeKey)
	if err != nil {
		b.sendEntityIncomplete(w, token)
		b.errors(fmt.Errorf("cannot resolve Block2 exchange key for request(%v): %w", r, err))
		return false
	}

	sendingMessageCode, sendingMessageExist := b.getSendingMessageCode(sendingExchangeKey, identity)
	if !sendingMessageExist || wantsToBeReceived(r) {
		return b.handleIncomingMessage(w, r, received, newIncomingMessageContext(
			maxSZX, maxMessageSize, remoteAddr,
			incomingExchangeKeys{exchange: exchangeKey, sendingExchange: sendingExchangeKey},
			identity, next, unpairedResponse,
		))
	}
	more, element, continued, matched := b.continueSendingMessageOrRegenerate(
		w, r, received, newIncomingMessageContext(
			maxSZX, maxMessageSize, remoteAddr,
			incomingExchangeKeys{exchange: exchangeKey, sendingExchange: sendingExchangeKey},
			identity, next, unpairedResponse,
		), sendingMessageCode,
	)
	if !continued {
		return matched
	}
	// Keep request transfers until their paired response completes; clean up completed responses.
	if !more && !isRequestCode(sendingMessageCode) {
		if requestExchangeKey != sendingExchangeKey {
			sending := element.Data()
			sending.mutex.Lock()
			sending.matchingKey = 0
			sending.completed = true
			// Unindex before unlocking so that no lookup counts the transfer
			// once it cannot be continued.
			b.block2Transfers.remove(sendingExchangeKey, sending)
			sending.mutex.Unlock()
		} else {
			b.deleteSendingMessageIfCurrent(sendingExchangeKey, element)
		}
	}
	return codes.IsResponseClassCode(received.code)
}

func (b *BlockWise[C]) continueSendingMessageOrRegenerate(
	w *responsewriter.ResponseWriter[C],
	r *pool.Message,
	received receivedMessageSnapshot,
	ctx incomingMessageContext[C],
	sendingMessageCode codes.Code,
) (bool, *cache.Element[*sendingMessage], bool, bool) {
	more, element, err := b.continueSendingMessage(w, r, ctx.maxSZX, ctx.maxMessageSize,
		sendingMessageCode, ctx.sendingExchangeKey, ctx.identity)
	if err == nil {
		return more, element, true, false
	}
	if errors.Is(err, ErrBlock2TransferIdentityMismatch) {
		return false, nil, false, b.handleIncomingMessage(w, r, received, ctx)
	}
	b.errors(fmt.Errorf("continueSendingMessage(%v): %w", r, err))
	return false, nil, false, false
}

func (b *BlockWise[C]) handleIncomingMessage(
	w *responsewriter.ResponseWriter[C],
	r *pool.Message,
	received receivedMessageSnapshot,
	ctx incomingMessageContext[C],
) bool {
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
	case errors.Is(err, errReceivingMessagesCacheFull):
		b.sendServiceUnavailable(w, r.token)
	case errors.Is(err, ErrRequestEntityTooLarge) && r.hasBlock1:
		b.sendEntityTooLarge(w, r.token, r.options.HasOption(message.OSCORE))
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

func (b *BlockWise[C]) handleReceivedMessage(
	w *responsewriter.ResponseWriter[C],
	r *pool.Message,
	received receivedMessageSnapshot,
	ctx incomingMessageContext[C],
) (bool, error) {
	startSendingMessageBlock, err := EncodeBlockOption(ctx.maxSZX, 0, true)
	if err != nil {
		return false, fmt.Errorf("cannot encode start sending message block option(%v,%v,%v): %w", ctx.maxSZX, 0, true, err)
	}
	receivedCode := received.code
	matchedResponse := false
	switch receivedCode {
	case codes.Empty, codes.CSM, codes.Ping, codes.Pong, codes.Release, codes.Abort:
		ctx.next(w, r)
		return false, nil
	case codes.GET, codes.DELETE:
		ctx.maxSZX = fitSZX(r, message.Block2, ctx.maxSZX)
		startSendingMessageBlock = handleBlock2Request(w, r, ctx.next, startSendingMessageBlock)
	case codes.POST, codes.PUT, codes.FETCH, codes.PATCH, codes.IPATCH:
		if isBlock2Continuation(r) && !r.HasOption(message.Block1) {
			return false, fmt.Errorf("cannot resume Block2 response: %w", ErrRequestEntityIncomplete)
		}
		ctx.maxSZX = fitSZX(r, message.Block1, ctx.maxSZX)
		matchedRequest, errP := b.processReceivedMessage(w, r, ctx.maxSZX, ctx.next, ctx.remoteAddr,
			transferKeys{
				exchange: ctx.exchangeKey, matching: requestMatchingKey(r, ctx.remoteAddr),
				sendingKey: ctx.sendingExchangeKey,
			},
			receivedBlockOptions{block: message.Block1, size: message.Size1})
		if errP != nil {
			return matchedRequest, errP
		}
		matchedResponse = isMatchedResponse(matchedRequest, receivedCode)
	default:
		if r.Code() >= codes.Created {
			// Block1 in a response only acknowledges the request transfer (RFC 7959 §2.3).
			r.Remove(message.Block1)
		}
		ctx.maxSZX = fitSZX(r, message.Block2, ctx.maxSZX)
		matchedRequest, errP := b.processReceivedMessage(w, r, ctx.maxSZX, ctx.next, ctx.remoteAddr,
			transferKeys{exchange: ctx.exchangeKey, sendingKey: ctx.sendingExchangeKey},
			receivedBlockOptions{block: message.Block2, size: message.Size2})
		if errP != nil {
			return matchedRequest, errP
		}
		matchedResponse = isMatchedResponse(matchedRequest, receivedCode)
	}
	match := getSendingMatchForOptions(received.code, received.options, w.Message(), receivedCode, ctx.remoteAddr, ctx.identity)
	if receivedCode == codes.GET && isObserveResponse(w.Message()) && match.endpoint != "" {
		matchingKey := getRequestMatchingKeyForOptions(received.code, received.options, ctx.remoteAddr, false)
		b.invalidateObservationTransfers(match.endpoint, &matchingKey, false, ctx.identity)
	}
	if err = b.startSendingMessage(w, ctx.maxSZX, ctx.maxMessageSize, startSendingMessageBlock, ctx.sendingExchangeKey, match); err != nil {
		return matchedResponse, err
	}
	echoFinalBlock1(w.Message(), received.block1, received.block1Valid, receivedCode)
	return matchedResponse, nil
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

func (b *BlockWise[C]) createSendingMessage(sendingMessage *pool.Message, maxSZX SZX, maxMessageSize uint32, block uint32) (sendMessage *pool.Message, more bool, err error) {
	blockType := message.Block2
	sizeType := message.Size2
	token := sendingMessage.Token()
	if isBodyMethod(sendingMessage.Code()) {
		blockType = message.Block1
		sizeType = message.Size1
	}

	szx, num, _, err := DecodeBlockOption(block)
	if err != nil {
		return nil, false, fmt.Errorf("cannot decode %v option: %w", blockType, err)
	}

	sendMessage = b.cc.AcquireMessage(sendingMessage.Context())
	sendMessage.SetCode(sendingMessage.Code())
	sendMessage.ResetOptionsTo(sendingMessage.Options())
	sendMessage.SetToken(token)
	sendMessage.SetType(sendingMessage.Type())
	payloadSize, body, err := getSendingMessageBody(sendingMessage)
	if err != nil {
		b.cc.ReleaseMessage(sendMessage)
		return nil, false, err
	}
	szx = getSzx(szx, maxSZX)
	newBufLen := bufferSize(szx, maxMessageSize)
	off := num * szx.Size()
	if blockType == message.Block1 {
		// For block1, we need to skip the already sent bytes.
		off += newBufLen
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
	buf := make([]byte, 1024)
	if int64(len(buf)) < newBufLen {
		buf = make([]byte, newBufLen)
	}
	buf = buf[:newBufLen]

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
	num = offSeek / szx.Size()
	block, err = EncodeBlockOption(szx, num, more)
	if err != nil {
		b.cc.ReleaseMessage(sendMessage)
		return nil, false, fmt.Errorf("cannot encode block option(%v,%v,%v): %w", szx, num, more, err)
	}
	sendMessage.SetOptionUint32(blockType, block)
	return sendMessage, more, nil
}

func getSendingMessageBody(sendingMessage *pool.Message) (int64, io.ReadSeeker, error) {
	payloadSize, err := sendingMessage.BodySize()
	if err != nil {
		return 0, nil, payloadSizeError(err)
	}
	body := sendingMessage.Body()
	if body == nil {
		return 0, nil, errors.New("cannot create sending message: body is nil")
	}
	return payloadSize, body, nil
}

func (b *BlockWise[C]) continueSendingMessage(w *responsewriter.ResponseWriter[C], r *pool.Message, maxSZX SZX, maxMessageSize uint32, sendingMessageCode codes.Code, exchangeKey uint64, identity blockProtectionIdentity) (bool, *cache.Element[*sendingMessage], error) {
	blockType := message.Block2
	if isBodyMethod(sendingMessageCode) {
		blockType = message.Block1
	}

	block, err := r.GetOptionUint32(blockType)
	if err != nil {
		return false, nil, fmt.Errorf("cannot get %v option: %w", blockType, err)
	}
	value := b.sendingMessagesCache.Load(exchangeKey)
	if value == nil {
		return false, nil, fmt.Errorf("handleSendingMessage: cannot find sending message for token(%v)", r.Token())
	}
	sending := value.Data()
	// Do not hold the cache lock while waiting for or reading a body.
	sending.mutex.Lock()
	defer sending.mutex.Unlock()
	if sending.Message == nil {
		return false, nil, fmt.Errorf("handleSendingMessage: cannot find sending message for token(%v)", r.Token())
	}
	// The cache entry may have been replaced after Handle's precheck; revalidate
	// identity before reading the cached body.
	if sending.identity != identity {
		return false, nil, fmt.Errorf("handleSendingMessage: cannot continue sending message for token(%v): %w", r.Token(), ErrBlock2TransferIdentityMismatch)
	}
	sendMessage, more, err := b.createSendingMessage(sending.Message, maxSZX, maxMessageSize, block)
	if err != nil {
		return false, nil, fmt.Errorf("handleSendingMessage: cannot create sending message: %w", err)
	}
	if isRequestCode(r.Code()) {
		// the continuation may use a new token, the response must echo it (RFC 7252 §5.3.2)
		sendMessage.SetToken(r.Token())
	}
	w.SetMessage(sendMessage)
	return more, value, nil
}

func isObserveResponse(msg *pool.Message) bool {
	_, err := msg.GetOptionUint32(message.Observe)
	if err != nil {
		return false
	}
	return msg.Code() >= codes.Created
}

func (b *BlockWise[C]) startSendingMessage(w *responsewriter.ResponseWriter[C], maxSZX SZX, maxMessageSize uint32, block uint32, exchangeKey uint64, match sendingMatch) error {
	payloadSize, err := w.Message().BodySize()
	if err != nil {
		return payloadSizeError(err)
	}

	if payloadSize < maxSZX.Size() {
		return nil
	}
	if requiresBlock2ETag(w.Message().Code()) && !w.Message().HasOption(message.ETag) {
		etag, errE := message.GetETag(w.Message().Body())
		if errE != nil {
			return fmt.Errorf("cannot calculate Block2 response ETag: %w", errE)
		}
		w.Message().SetOptionBytes(message.ETag, etag)
	}
	sendingMessage, _, err := b.createSendingMessage(w.Message(), maxSZX, maxMessageSize, block)
	if err != nil {
		return fmt.Errorf("handleSendingMessage: cannot create sending message: %w", err)
	}
	originalSendingMessage := w.Swap(sendingMessage)
	if isObserveResponse(w.Message()) && match.code != codes.FETCH {
		b.cc.ReleaseMessage(originalSendingMessage)
		// GET Observe clients can retrieve a notification representation with a new GET.
		// FETCH continuations need the response body because they do not repeat the FETCH payload.
		return nil
	}
	expire, ok := sendingMessage.Context().Deadline()
	if !ok {
		expire = time.Now().Add(b.expiration)
	}
	sending := newSendingMessage(originalSendingMessage)
	sending.matchingKey = match.key
	sending.requestCode = match.code
	sending.endpoint = match.endpoint
	sending.identity = match.identity
	el, loaded, err := b.storeSendingMessage(exchangeKey, sending, expire)
	if err != nil {
		b.cc.ReleaseMessage(originalSendingMessage)
		return fmt.Errorf("cannot store sending message: %w", err)
	}
	if loaded {
		defer b.cc.ReleaseMessage(originalSendingMessage)
		existing := el.Data()
		existing.mutex.Lock()
		defer existing.mutex.Unlock()
		if existing.identity != match.identity {
			// Identity comparison is the security boundary; the scoped exchange
			// key is only a lookup optimization, so a hash collision cannot resume
			// or overwrite another identity's transfer.
			// The transfer stored under this key answers a request of another
			// OSCORE identity, so it must neither be replaced nor resumed. The
			// response already in w is a freshly generated representation
			// (RFC 7959 section 2.4); send it without storing the transfer.
			if isBodyMethod(match.code) {
				// Continuation of a method with a request body cannot regenerate
				// its representation safely: replaying a later block would repeat
				// the application operation. Reject instead of announcing a partial
				// response that cannot be completed.
				return ErrBlock2TransferIdentityMismatch
			}
			return nil
		}
		return fmt.Errorf("cannot add message (%v) to sending message cache: message(%v) with token(%v) already exist", originalSendingMessage, existing.Message, sendingMessage.Token())
	}
	sending.mutex.Lock()
	if sending.matchingKey != 0 {
		b.block2Transfers.insert(exchangeKey, sending, block2Position{
			matchingKey: sending.matchingKey,
			identity:    sending.identity,
			observe:     isObserveResponse(sending.Message),
		})
	}
	sending.mutex.Unlock()
	return nil
}

func (b *BlockWise[C]) getSentRequest(exchangeKey uint64, token message.Token, remoteAddr net.Addr) *pool.Message {
	request, _ := b.getSentRequestWithEndpointStatus(exchangeKey, token, remoteAddr)
	return request
}

// getSentRequestWithEndpointStatus pairs tracked requests by exchange and peer.
// The peer check intentionally rejects a response whose observed source differs
// from the request destination, which can happen when a proxy changes the return
// path or source address.
func (b *BlockWise[C]) getSentRequestWithEndpointStatus(exchangeKey uint64, token message.Token, remoteAddr net.Addr) (*pool.Message, bool) {
	value := b.sendingMessagesCache.Load(exchangeKey)
	if value == nil {
		return b.getSentRequestFromOutsideOrEmpty(token)
	}
	sending := value.Data()
	sending.mutex.Lock()
	if sending.Message != nil && sending.trackedRequest {
		// The same cache also stores outgoing Block2 responses, which must not
		// match incoming replies.
		if sending.peerEndpoint != "" && (remoteAddr == nil || sending.peerEndpoint != remoteAddr.String()) {
			sending.mutex.Unlock()
			return nil, true
		}
		msg := b.cloneMessage(sending.Message)
		sending.mutex.Unlock()
		return msg, false
	}
	sending.mutex.Unlock()
	return b.getSentRequestFromOutsideOrEmpty(token)
}

func (b *BlockWise[C]) getSentRequestFromOutsideOrEmpty(token message.Token) (*pool.Message, bool) {
	if len(token) == 0 {
		return nil, false
	}
	globalRequest, ok := b.getSentRequestFromOutside(token)
	if !ok {
		return nil, false
	}
	return globalRequest, false
}

func (b *BlockWise[C]) handleObserveResponse(sentRequest *pool.Message, remoteAddr net.Addr) (message.Token, time.Time, error) {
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
	if remoteAddr != nil {
		sending.peerEndpoint = remoteAddr.String()
	}
	_, loaded, err := b.storeSendingMessage(token.Hash(), sending, validUntil)
	if err != nil {
		b.cc.ReleaseMessage(bwSentRequest)
		return nil, time.Time{}, fmt.Errorf("cannot store observation request: %w", err)
	}
	if loaded {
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
	if sentRequest != nil {
		if deadline, ok := sentRequest.Context().Deadline(); ok {
			return deadline
		}
	}
	return validUntil
}

func (b *BlockWise[C]) isWaitingWithoutDeadline(exchangeKey uint64) bool {
	value := b.sendingMessagesCache.Load(exchangeKey)
	return value != nil && value.ValidUntil.Load().IsZero()
}

func getSzx(szx, maxSzx SZX) SZX {
	if szx > maxSzx {
		return maxSzx
	}
	return szx
}

func (b *BlockWise[C]) getPayloadFromCachedReceivedMessage(r, cachedReceivedMessage *pool.Message) (*memfile.File, int64, error) {
	payloadFile, ok := cachedReceivedMessage.Body().(*memfile.File)
	if !ok {
		return nil, 0, fmt.Errorf("invalid body type(%T) stored in receivingMessagesCache", cachedReceivedMessage.Body())
	}
	rETAG, errETAG := r.GetOptionBytes(message.ETag)
	cachedReceivedMessageETAG, errCachedReceivedMessageETAG := cachedReceivedMessage.GetOptionBytes(message.ETag)
	switch {
	case errETAG == nil && errCachedReceivedMessageETAG != nil:
		if len(cachedReceivedMessageETAG) > 0 { // make sure there is an etag there
			return nil, 0, fmt.Errorf("received message doesn't contains ETAG but cached received message contains it(%v)", cachedReceivedMessageETAG)
		}
	case errETAG != nil && errCachedReceivedMessageETAG == nil:
		if len(rETAG) > 0 { // make sure there is an etag there
			return nil, 0, fmt.Errorf("received message contains ETAG(%v) but cached received message doesn't", rETAG)
		}
	case !bytes.Equal(rETAG, cachedReceivedMessageETAG):
		// ETAG was changed - drop data and set new ETAG
		cachedReceivedMessage.SetOptionBytes(message.ETag, rETAG)
		if err := payloadFile.Truncate(0); err != nil {
			return nil, 0, fmt.Errorf("cannot truncate cached request: %w", err)
		}
	}

	payloadSize, err := cachedReceivedMessage.BodySize()
	if err != nil {
		return nil, 0, payloadSizeError(err)
	}
	return payloadFile, payloadSize, nil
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

func acquireMessageGuard(mg *messageGuard) error {
	if err := mg.Acquire(mg.Context(), 1); err != nil {
		return fmt.Errorf("processReceivedMessage: cannot lock message: %w", err)
	}
	return nil
}

func cachedReceivedMessageGuardByToken[C Client](b *BlockWise[C], exchangeKey uint64) *messageGuard {
	if e := b.receivingMessagesCache.Load(exchangeKey); e != nil {
		return e.Data()
	}
	return nil
}

func receivedMessageSendingKey(exchangeKey, sendingKey uint64) uint64 {
	if sendingKey == 0 {
		return exchangeKey
	}
	return sendingKey
}

func (b *BlockWise[C]) getOrCreateReceivedMessageGuard(
	r *pool.Message,
	exchangeKey, matchingKey, sendingKey uint64,
	validUntil time.Time,
) (*messageGuard, bool, error) {
	if mg := cachedReceivedMessageGuardByToken(b, exchangeKey); mg != nil {
		return mg, false, nil
	}
	msg := b.cc.AcquireMessage(r.Context())
	msg.ResetOptionsTo(r.Options())
	msg.SetToken(r.Token())
	msg.SetSequence(r.Sequence())
	msg.SetBody(memfile.New(make([]byte, 0, 1024)))
	msg.SetCode(r.Code())
	// The reassembled response is a piggybacked response if its first block
	// is (see deregistration.IsLateNotification); it takes the type of its
	// last block.
	msg.SetMatchedByMessageID(r.MatchedByMessageID())
	identity := blockProtectionIdentityFor(r)
	mg := newRequestGuard(msg, matchingKey, receivedMessageSendingKey(exchangeKey, sendingKey), identity)
	// Lock before publishing so later blocks cannot overtake the first block.
	if err := acquireMessageGuard(mg); err != nil {
		b.cc.ReleaseMessage(msg)
		return nil, false, err
	}
	element, loaded, err := b.receivingMessagesCache.LoadOrStoreWithLimit(exchangeKey, cache.NewElement(mg, validUntil, func(d *messageGuard) {
		if d == nil {
			return
		}
		b.block1Transfers.remove(exchangeKey, d)
		b.block1Positions.remove(exchangeKey, d)
		b.deleteSendingMessage(d.sendingKey)
	}), int(b.receivingMessagesCacheMaxEntries.Load()))
	if err != nil || loaded {
		mg.Release(1)
		b.cc.ReleaseMessage(msg)
		if errors.Is(err, cache.ErrCacheFull) {
			return nil, false, errReceivingMessagesCacheFull
		}
		if err != nil {
			return nil, false, err
		}
		return element.Data(), false, nil
	}
	if matchingKey != 0 {
		b.block1Transfers.insert(exchangeKey, mg, block1Position{
			matchingKey: matchingKey,
			received:    mg.received.Load(),
			identity:    identity,
		})
		b.block1Positions.insert(exchangeKey, mg, block1PositionWithoutIdentity{
			matchingKey: matchingKey,
			received:    mg.received.Load(),
		})
	}
	return mg, true, nil
}

func (b *BlockWise[C]) getCachedReceivedMessage(mg *messageGuard, r *pool.Message, block receivedBlock, validUntil time.Time) (*messageGuard, func(), error) {
	locked := false
	if mg == nil {
		var err error
		mg, locked, err = b.getOrCreateReceivedMessageGuard(
			r, block.exchangeKey, block.matchingKey, block.sendingKey, validUntil,
		)
		if err != nil {
			return nil, nil, err
		}
	}
	if !locked {
		if err := acquireMessageGuard(mg); err != nil {
			return nil, nil, err
		}
	}
	if block.blockType == message.Block2 && validUntil.IsZero() && !b.isWaitingWithoutDeadline(block.exchangeKey) {
		b.deleteReceivedMessage(block.exchangeKey)
		mg.Release(1)
		return nil, nil, errNoPairedRequest
	}
	return mg, func() { mg.Release(1) }, nil
}

type receivedBlock struct {
	exchangeKey uint64
	matchingKey uint64
	sendingKey  uint64
	remoteAddr  net.Addr
	token       message.Token
	blockType   message.OptionID
	sizeType    message.OptionID
	identity    blockProtectionIdentity
	szx         SZX
	reqSzx      SZX
	maxSzx      SZX
	num         int64
	more        bool
}

// transferKeys identify a received transfer: exchange is the cache key, matching
// (RFC 9175 §3.3) finds it for a continuation with a changed token, 0 disables it.
type transferKeys struct {
	exchange   uint64
	matching   uint64
	sendingKey uint64
}

type receivedBlockOptions struct {
	block message.OptionID
	size  message.OptionID
}

func requestMatchingKey(r *pool.Message, remoteAddr net.Addr) uint64 {
	if remoteAddr == nil {
		return 0
	}
	return getRequestMatchingKey(r, remoteAddr)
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
	block, err := r.GetOptionUint32(options.block)
	if err != nil {
		if errors.Is(err, message.ErrOptionNotFound) {
			next(w, r)
			return false, nil
		}
		return false, fmt.Errorf("cannot get Block(optionID=%d) option: %w", options.block, err)
	}
	szx, num, more, err := DecodeBlockOption(block)
	if err != nil {
		return false, fmt.Errorf("cannot decode block option: %w", err)
	}
	return b.processReceivedBlock(w, r, next, receivedBlock{
		exchangeKey: keys.exchange, matchingKey: keys.matching, sendingKey: keys.sendingKey, remoteAddr: remoteAddr,
		token: token, blockType: options.block, sizeType: options.size,
		identity: blockProtectionIdentityFor(r),
		szx:      szx, reqSzx: szx, maxSzx: maxSzx, num: num, more: more,
	})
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
				protected: true, identityKnown: true, rawOption: rawOSCOREOptions(options),
			}
		}
		if end-start != 1 {
			return blockProtectionIdentity{
				protected: true, identityKnown: true, rawOption: rawOSCOREOptions(options[start:end]),
			}
		}
		value := options[start].Value
		option, err := oscore.UnmarshalOption(value)
		if err != nil {
			return blockProtectionIdentity{protected: true, identityKnown: true, rawOption: string(value)}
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
	}
}

func rawOSCOREOptions(options message.Options) string {
	var raw []byte
	for _, option := range options {
		if option.ID != message.OSCORE {
			continue
		}
		raw = strconv.AppendInt(raw, int64(len(option.Value)), 10)
		raw = append(raw, ':')
		raw = append(raw, option.Value...)
	}
	return string(raw)
}

func (b *BlockWise[C]) processReceivedBlock(w *responsewriter.ResponseWriter[C], r *pool.Message, next func(w *responsewriter.ResponseWriter[C], r *pool.Message), block receivedBlock) (bool, error) {
	sentRequest, endpointMismatch := b.getSentRequestWithEndpointStatus(block.exchangeKey, block.token, block.remoteAddr)
	if sentRequest != nil && deregistration.IsLateNotification(sentRequest, r) {
		// Not a block of the response to the deregistration.
		b.cc.ReleaseMessage(sentRequest)
		sentRequest = nil
	}
	if sentRequest != nil {
		defer b.cc.ReleaseMessage(sentRequest)
	}
	matchedRequest := sentRequest != nil
	if b.debug != nil {
		b.debugf("blockwise: process block=%v block_type=%v num=%d more=%t matched_request=%t code=%v token=%x", r.MessageID(), block.blockType, block.num, block.more, matchedRequest, r.Code(), r.Token())
	}
	validUntil := b.getValidUntil(block, sentRequest)
	if block.blockType == message.Block2 && sentRequest == nil {
		if endpointMismatch {
			return false, errBlock2PeerEndpointMismatch
		}
		return false, errNoPairedRequest
	}
	if isObserveResponse(r) {
		token, deadline, err := b.handleObserveResponse(sentRequest, block.remoteAddr)
		if err != nil {
			return matchedRequest, fmt.Errorf("cannot process message: %w", err)
		}
		block.token, validUntil = token, deadline
		block.exchangeKey = token.Hash()
	}

	cachedReceivedMessageGuard, err := b.validateReceivedBlockBeforeProcessing(r, block)
	if err != nil {
		return matchedRequest, err
	}
	if cachedReceivedMessageGuard == nil {
		handled, handleErr := b.handleUncachedReceivedBlock(w, r, next, block, sentRequest)
		if handled || handleErr != nil {
			return matchedRequest, handleErr
		}
		block.szx = getSzx(block.szx, block.maxSzx)
	}
	cachedReceivedMessageGuard, closeCachedReceivedMessage, err := b.getCachedReceivedMessage(cachedReceivedMessageGuard, r, block, validUntil)
	if err != nil {
		return matchedRequest, err
	}
	defer closeCachedReceivedMessage()

	return matchedRequest, b.processCachedReceivedBlock(w, r, cachedReceivedMessageGuard, next, block, sentRequest)
}

func (b *BlockWise[C]) handleUncachedReceivedBlock(
	w *responsewriter.ResponseWriter[C], r *pool.Message, next func(*responsewriter.ResponseWriter[C], *pool.Message),
	block receivedBlock, sentRequest *pool.Message,
) (bool, error) {
	forward, err := forwardUncachedBlock(sentRequest, block)
	if err != nil {
		return true, err
	}
	if forward {
		if tooLarge, errS := b.rejectTooLarge(w, r, block.blockType, block.token, 0); tooLarge || errS != nil {
			return true, errS
		}
		if block.blockType == message.Block1 {
			// A body sent in one block has no other blocks to tie together
			// (RFC 9175 section 3.2): the handler does not see Request-Tag.
			r.Remove(message.RequestTag)
		}
		next(w, r)
		return true, nil
	}
	if block.blockType == message.Block2 && block.num != 0 && !block.more {
		// Restart without retaining metadata from the discarded final block.
		return true, b.sendReceivedBlockContinue(w, r, block, sentRequest, 0)
	}
	return false, nil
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

func (b *BlockWise[C]) validateReceivedBlockBeforeProcessing(
	r *pool.Message,
	block receivedBlock,
) (*messageGuard, error) {
	var cachedReceivedMessageGuard *messageGuard
	if e := b.receivingMessagesCache.Load(block.exchangeKey); e != nil {
		cachedReceivedMessageGuard = e.Data()
	}
	if cachedReceivedMessageGuard != nil && block.blockType == message.Block1 {
		if err := validateBlock1ProtectionIdentity(cachedReceivedMessageGuard, block); err != nil {
			return nil, err
		}
	}
	if err := b.checkReassembledPayloadSize(r, block.num*block.szx.Size(), block.sizeType); err != nil {
		b.deleteReceivedMessage(block.exchangeKey)
		return nil, err
	}
	return cachedReceivedMessageGuard, nil
}

func (b *BlockWise[C]) processCachedReceivedBlock(w *responsewriter.ResponseWriter[C], r *pool.Message, mg *messageGuard, next func(w *responsewriter.ResponseWriter[C], r *pool.Message), block receivedBlock, sentRequest *pool.Message) (err error) {
	defer func() {
		if err != nil &&
			!errors.Is(err, ErrMixedProtectionBlock1Transfer) &&
			!errors.Is(err, ErrBlock1TransferIdentityMismatch) {
			b.deleteReceivedMessage(block.exchangeKey)
		}
	}()
	if block.blockType == message.Block2 && codes.IsResponseClassCode(r.Code()) {
		if err = validateBlock2ResponseETag(r, mg.Message, block.more); err != nil {
			return err
		}
	}
	payloadFile, payloadSize, err := b.getPayloadFromCachedReceivedMessage(r, mg.Message)
	if err != nil {
		return fmt.Errorf("cannot get payload: %w", err)
	}
	off := block.num * block.szx.Size()
	if err = b.validateCachedReceivedBlock(r, mg, block, payloadSize, off); err != nil {
		return err
	}

	if tooLarge, errS := b.rejectTooLarge(w, r, block.blockType, block.token, off); tooLarge || errS != nil {
		b.deleteReceivedMessage(block.exchangeKey)
		return errS
	}
	return b.appendReceivedBlock(w, r, mg, next, block, sentRequest, payloadFile, payloadSize, off)
}

// requiresBlock2ETag reports whether a multi-block response carries a tagged
// representation in its payload. Only then does an ETag identify the body
// (RFC 7252 §5.10.6.1); it is not meaningful in error responses and in
// 2.01/2.04 it tags the target resource, not the payload.
func requiresBlock2ETag(code codes.Code) bool {
	return code == codes.Content
}

// validateBlock2ResponseETag ensures all blocks come from the same representation
// (RFC 7959 §2.4). A 2.05 transfer must carry an ETag; other responses must
// keep the ETag, or its absence, unchanged.
func validateBlock2ResponseETag(response, cachedResponse *pool.Message, more bool) error {
	responseETag, responseErr := response.GetOptionBytes(message.ETag)
	cachedETag, cachedErr := cachedResponse.GetOptionBytes(message.ETag)
	hasResponseETag := responseErr == nil && len(responseETag) > 0
	hasCachedETag := cachedErr == nil && len(cachedETag) > 0

	if more && !hasResponseETag && requiresBlock2ETag(response.Code()) {
		return fmt.Errorf("%w: non-final Block2 response has no ETag", ErrRequestEntityIncomplete)
	}
	if hasResponseETag != hasCachedETag || hasResponseETag && !bytes.Equal(responseETag, cachedETag) {
		return fmt.Errorf("%w: Block2 response ETag changed", ErrRequestEntityIncomplete)
	}
	return nil
}

func (b *BlockWise[C]) validateCachedReceivedBlock(
	r *pool.Message,
	mg *messageGuard,
	block receivedBlock,
	payloadSize, off int64,
) error {
	if block.blockType == message.Block1 {
		if err := validateCachedBlock1(r, mg, block, payloadSize, off); err != nil {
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
	mg *messageGuard,
	block receivedBlock,
	payloadSize, off int64,
) error {
	if err := validateBlock1ProtectionIdentity(mg, block); err != nil {
		return err
	}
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

func (b *BlockWise[C]) checkReassembledPayloadSize(r *pool.Message, off int64, sizeOption message.OptionID) error {
	if b.maxReassembledPayloadSize <= 0 ||
		b.maxReassembledPayloadSizeOSCORE && !r.HasOption(message.OSCORE) {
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
	if size > b.maxReassembledPayloadSize {
		return fmt.Errorf("%w: reassembled payload size %d exceeds limit %d",
			ErrRequestEntityTooLarge, size, b.maxReassembledPayloadSize)
	}
	return nil
}

func (b *BlockWise[C]) appendReceivedBlock(w *responsewriter.ResponseWriter[C], r *pool.Message, mg *messageGuard, next func(w *responsewriter.ResponseWriter[C], r *pool.Message), block receivedBlock, sentRequest *pool.Message, payloadFile *memfile.File, payloadSize, off int64) error {
	if off != payloadSize {
		return b.sendReceivedBlockContinue(w, r, block, sentRequest, payloadSize)
	}
	payloadSize, err := copyToPayloadFromOffset(r, payloadFile, off)
	if err != nil {
		return fmt.Errorf("cannot copy data to payload: %w", err)
	}
	b.setReceived(block.exchangeKey, mg, payloadSize)
	cachedReceivedMessage := mg.Message
	b.refreshReceiveExpiration(block, payloadSize > off)
	if block.more {
		return b.sendReceivedBlockContinue(w, r, block, sentRequest, payloadSize)
	}
	b.deleteReceivedMessage(block.exchangeKey)
	if block.blockType == message.Block1 {
		// Options excluded from the matching key can change between blocks.
		// The handler must see those of the request that completes the transfer.
		cachedReceivedMessage.ResetOptionsTo(r.Options())
	}
	cachedReceivedMessage.Remove(block.blockType)
	cachedReceivedMessage.Remove(block.sizeType)
	if block.blockType == message.Block1 {
		// Request-Tag only ties the blocks of the body together (RFC 9175
		// section 3.2); the reassembled request does not carry it.
		cachedReceivedMessage.Remove(message.RequestTag)
	}
	cachedReceivedMessage.SetType(r.Type())
	if !bytes.Equal(cachedReceivedMessage.Token(), block.token) {
		b.deleteSendingMessage(receivedMessageSendingKey(block.exchangeKey, block.sendingKey))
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

func (b *BlockWise[C]) refreshReceiveExpiration(block receivedBlock, newData bool) {
	if !block.more || block.blockType != message.Block1 || !b.rollingExpiration || !newData {
		return
	}
	if e := b.receivingMessagesCache.Load(block.exchangeKey); e != nil {
		e.ValidUntil.Store(time.Now().Add(b.expiration))
	}
}

func (b *BlockWise[C]) sendReceivedBlockContinue(w *responsewriter.ResponseWriter[C], r *pool.Message, block receivedBlock, sentRequest *pool.Message, payloadSize int64) error {
	szx := getSzx(block.szx, block.maxSzx)
	num := block.num
	sendMessage := b.cc.AcquireMessage(r.Context())
	sendMessage.SetToken(block.token)
	if block.blockType == message.Block2 {
		num = payloadSize / szx.Size()
		sendMessage.ResetOptionsTo(sentRequest.Options())
		sendMessage.SetCode(sentRequest.Code())
		sendMessage.Remove(message.Observe)
		sendMessage.Remove(message.Block1)
		sendMessage.Remove(message.Size1)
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
