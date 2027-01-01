package blockwise

import (
	"crypto/sha256"
	"encoding/binary"
	"sync"
	"time"

	"github.com/plgd-dev/go-coap/v3/message"
	"github.com/plgd-dev/go-coap/v3/message/pool"
)

// The ACK messages that a connection remembers are bounded. Those with block 0
// have a memory of their own, which the blocks of large bodies cannot fill: a
// copy of the response to a registration, block 0 with Observe, would else be
// taken for a new notification. A forgotten copy of a later block is told by
// what its transfer has, see isForgottenDuplicate.
const (
	maxHandledFirstBlocks = 1024
	maxHandledLaterBlocks = 64
)

// handledACKLifetime is EXCHANGE_LIFETIME with the default transmission
// parameters (RFC 7252 section 4.8.2): after it, a message ID may be used
// again.
const handledACKLifetime = 247 * time.Second

// overtakenACKLifetime bounds how long after a copy the ACK that it overtook,
// as messages may be handled concurrently, is still taken for that ACK. It is
// MAX_TRANSMIT_SPAN (RFC 7252 section 4.8.2): EXCHANGE_LIFETIME less MAX_RTT,
// the time an ACK of the first transmission may take. An ACK that matches a
// message later than that is taken for one of a new message. A copy that
// answers a retransmission may come later still, so this is not exact, but an
// overtaken ACK is handled at once.
const overtakenACKLifetime = 45 * time.Second

// ackIdentity identifies an ACK message with a Block2 block. A duplicate has
// the message ID and the token of the message it repeats (RFC 7252 section
// 4.2). digest is that of its options and payload when OSCORE has not verified
// it yet, and zero otherwise: a forged message must not make the authentic one
// a duplicate.
type ackIdentity struct {
	token     string
	messageID int32
	digest    [sha256.Size]byte
}

type handledACK struct {
	identity ackIdentity
	// matched tells that a copy matched an outstanding message.
	matched bool
	// at is when the first copy was handled.
	at time.Time
}

// handledACKs remembers the last ACK messages with a Block2 block that were
// handled, so that a duplicate changes nothing, whatever became of the
// transfer since: it may have ended, or started again for another
// representation.
type handledACKs struct {
	mutex sync.Mutex
	// limit bounds acks.
	limit int
	acks  []handledACK
	// next is the index of the oldest one once acks is full.
	next int
}

// last returns the ACK with identity that was remembered last, or nil. Others
// with it are an expired one or an empty place, which has no time and the
// identity of an ACK with message ID 0 and no token. The caller holds the
// mutex.
func (h *handledACKs) last(identity ackIdentity) *handledACK {
	var last *handledACK
	for i := range h.acks {
		ack := &h.acks[i]
		if ack.identity == identity && (last == nil || ack.at.After(last.at)) {
			last = ack
		}
	}
	return last
}

// repeated reports whether an ACK with identity was handled before, less than
// handledACKLifetime before now, and remembers it. matched tells whether it
// matched an outstanding message. As messages may be handled concurrently, a
// duplicate may be handled before the ACK that matched, which is then the
// repeated one, unless it comes much later (see overtakenACKLifetime). Two that
// matched are no duplicates: the first one ended the message, so its message ID
// was used again since.
func (h *handledACKs) repeated(identity ackIdentity, matched bool, now time.Time) bool {
	h.mutex.Lock()
	defer h.mutex.Unlock()
	if known := h.last(identity); known != nil && now.Sub(known.at) < handledACKLifetime {
		overtaken := matched && !known.matched && now.Sub(known.at) < overtakenACKLifetime
		if !matched || overtaken {
			known.matched = known.matched || matched
			return true
		}
		// Another message has the message ID now. It is remembered below in
		// place of this one, for a lifetime of its own.
		*known = handledACK{}
	}
	ack := handledACK{identity: identity, matched: matched, at: now}
	if len(h.acks) < h.limit {
		h.acks = append(h.acks, ack)
		return false
	}
	h.acks[h.next] = ack
	h.next = (h.next + 1) % h.limit
	return false
}

// forget removes the ACK with identity, so that a copy of it is handled. Its
// place stays empty until it is the oldest one: an ACK without a time is
// expired.
func (h *handledACKs) forget(identity ackIdentity) {
	h.mutex.Lock()
	defer h.mutex.Unlock()
	for i := range h.acks {
		if h.acks[i].identity == identity {
			h.acks[i] = handledACK{}
		}
	}
}

// forgetUnmatched is forget for an ACK that was dropped as it matched no
// outstanding message. When the ACK that it overtook has come since, which was
// taken for its duplicate, it forgets nothing and reports true: the caller is
// to handle the ACK as that one.
func (h *handledACKs) forgetUnmatched(identity ackIdentity) (overtook bool) {
	h.mutex.Lock()
	defer h.mutex.Unlock()
	known := h.last(identity)
	if known == nil {
		return false
	}
	if known.matched {
		return true
	}
	*known = handledACK{}
	return false
}

// receivedACK is an ACK with a Block2 block, and the memory that it belongs
// to. That is nil for any other message.
type receivedACK struct {
	handled  *handledACKs
	identity ackIdentity
}

// receivedACKOf returns the receivedACK of r, whose block is a response to
// sentRequest.
func (b *BlockWise[C]) receivedACKOf(r, sentRequest *pool.Message, block receivedBlock) receivedACK {
	if block.blockType != message.Block2 || r.Type() != message.Acknowledgement {
		return receivedACK{}
	}
	identity := ackIdentity{token: string(r.Token()), messageID: r.MessageID()}
	if isUnverifiedBlock(r, sentRequest) {
		identity.digest = messageDigest(r)
	}
	if block.num == 0 {
		return receivedACK{handled: &b.handledFirstBlocks, identity: identity}
	}
	return receivedACK{handled: &b.handledLaterBlocks, identity: identity}
}

// forget forgets the ACK. Its block was not stored and requested no other, as
// a cache was full, so a copy that comes once there is room is to be handled.
func (a receivedACK) forget() {
	if a.handled != nil {
		a.handled.forget(a.identity)
	}
}

// forgetUnmatched forgets the ACK, see handledACKs.forgetUnmatched.
func (a receivedACK) forgetUnmatched() (overtook bool) {
	return a.handled != nil && a.handled.forgetUnmatched(a.identity)
}

// repeatsHandledACK reports whether r, whose block has the receivedACK of r,
// came in a duplicate of an ACK that was handled before. A first response is
// never one, also in an ACK that matches no outstanding message as the request
// got an Empty ACK before.
func (b *BlockWise[C]) repeatsHandledACK(r *pool.Message, block receivedBlock) bool {
	if block.ack.handled == nil || !block.ack.handled.repeated(block.ack.identity, r.MatchedByMessageID(), time.Now()) {
		return false
	}
	if b.debug != nil {
		b.debugf("blockwise: drop duplicate ACK num=%d mid=%d token=%x", block.num, r.MessageID(), block.token)
	}
	return true
}

// messageDigest returns the digest of the code, options and payload of r.
func messageDigest(r *pool.Message) [sha256.Size]byte {
	payload := fetchBodyPayload(r)
	buf := binary.BigEndian.AppendUint32(nil, uint32(r.Code()))
	for _, option := range r.Options() {
		buf = binary.BigEndian.AppendUint32(buf, uint32(option.ID))
		buf = binary.BigEndian.AppendUint32(buf, uint32(len(option.Value))) //nolint:gosec
		buf = append(buf, option.Value...)
	}
	return sha256.Sum256(append(buf, payload.digest[:]...))
}
