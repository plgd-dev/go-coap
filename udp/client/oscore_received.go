package client

import (
	"crypto/sha256"
	"slices"
	"time"

	"github.com/plgd-dev/go-coap/v3/net/oscore"
)

// oscoreReplyDigest is what Conn.replyDigest returns.
type oscoreReplyDigest [sha256.Size]byte

// udpOSCOREMessage is what is known of a protected request or a protected
// confirmable response of the peer, to recognize its copies.
type udpOSCOREMessage struct {
	mid int32
	// digest is that of the datagram. OSCORE protects every message anew, so a
	// message with another digest is no copy.
	digest  [sha256.Size]byte
	expires time.Time
	// arrival is that of the request (see udpOSCORERequestContext), or numbers
	// the response among the confirmable ones that OSCORE verified on the
	// connection, in the order in which they arrive.
	arrival uint64
	// sender is the security context that verified the message. A connection
	// may serve several ones, and each counts its message IDs on its own. It is
	// nil until the message is verified.
	sender *oscore.Context
	// inFlight is set while the message is being verified.
	inFlight bool
	// replied is set once the reply to this message was cached. Until then a
	// copy gets none.
	replied bool
	// cached is set while the response cache holds that reply, unless it was
	// evicted there, and not the one to another message with this message ID.
	cached bool
	// reply is the digest of the cached reply (see Conn.replyDigest).
	reply oscoreReplyDigest
	// acknowledged is set if that reply is an Empty ACK, so that a copy is
	// acknowledged also when the cache no longer holds it.
	acknowledged bool
	// rejected is set once the message, a confirmable one, was rejected with a
	// Reset, which a copy gets again.
	rejected bool
}

// udpOSCOREMessages holds the protected messages received within
// ExchangeLifetime. Their number is limited. Once one is evicted, only its
// message ID is remembered: OSCORE refuses a copy as a replay, and it is then
// not taken for an attack. A message ID alone never refuses a message, as
// another sender may use it too. The zero value is ready to use.
type udpOSCOREMessages struct {
	// maxEntries limits the verified messages; zero is the default limit.
	maxEntries uint32
	// byMessageID holds the messages with a message ID, the newest last. There
	// is usually one, and at most one verified message of each sender.
	byMessageID map[int32][]*udpOSCOREMessage
	// queue holds those that are not in flight, the one that expires first at
	// the front.
	queue   []*udpOSCOREMessage
	evicted *udpOSCOREEvicted
	// expired is the highest arrival of the messages that are forgotten, as they
	// or the tombstones of their message IDs expired.
	expired uint64
}

// udpOSCOREEvicted remembers the message IDs of evicted messages. An Empty ACK
// is remembered only if all those with the message ID got one: a sender that
// lost another reply would wait for a separate response in vain.
type udpOSCOREEvicted struct {
	*messageIDTombstones
	// several tells that more than one message with the message ID was evicted.
	several messageIDBitmap
	// latest is the highest arrival of the messages in each generation.
	latest [tombstoneGenerations]uint64
}

// addMessage reports whether the message ID of message is remembered.
func (e *udpOSCOREEvicted) addMessage(message *udpOSCOREMessage, now time.Time) bool {
	mid := uint16(message.mid) //nolint:gosec
	state := e.state(mid, now)
	e.several.set(mid, state != responseUnknown)
	index, added := e.add(mid, message.expires, now, message.acknowledged && (state == responseUnknown || isEmptyAckState(state)))
	if added {
		e.latest[index] = max(e.latest[index], message.arrival)
	}
	return added
}

// expireMessages removes the ended generations. It returns the highest arrival of
// their messages, and whether no generation is left.
func (e *udpOSCOREEvicted) expireMessages(now time.Time) (latest uint64, empty bool) {
	empty = e.expire(now)
	for i := range e.generations {
		if !e.generations[i].used {
			latest = max(latest, e.latest[i])
			e.latest[i] = 0
		}
	}
	return latest, empty
}

// acknowledge records that the evicted message mid got an Empty ACK only now. It
// does nothing when it is not clear which one with that message ID it is.
func (e *udpOSCOREEvicted) acknowledge(mid uint16, now time.Time) {
	if e.state(mid, now) != responseUnknown && !e.several.has(mid) {
		e.emptyAck.set(mid, true)
	}
}

func (m *udpOSCOREMessages) add(message *udpOSCOREMessage) {
	if m.byMessageID == nil {
		m.byMessageID = make(map[int32][]*udpOSCOREMessage)
	}
	m.byMessageID[message.mid] = append(m.byMessageID[message.mid], message)
}

// keep ends the verification of message, which was added before: it is kept for
// ExchangeLifetime, and the oldest message is evicted for it at the limit.
func (m *udpOSCOREMessages) keep(message *udpOSCOREMessage, now time.Time) {
	m.expire(now)
	message.inFlight = false
	message.expires = now.Add(ExchangeLifetime)
	m.queue = append(m.queue, message)
	limit := m.maxEntries
	if limit == 0 {
		limit = DefaultResponseMessageCacheMaxEntries
	}
	for uint64(len(m.queue)) > uint64(limit) {
		oldest := m.queue[0]
		m.removeOldest()
		if m.evicted == nil {
			m.evicted = &udpOSCOREEvicted{messageIDTombstones: newMessageIDTombstones(now)}
		}
		if !m.evicted.addMessage(oldest, now) {
			m.expired = max(m.expired, oldest.arrival)
		}
	}
}

func (m *udpOSCOREMessages) removeOldest() {
	m.remove(m.queue[0])
	m.queue[0] = nil
	m.queue = m.queue[1:]
}

// remove forgets message, which is in flight or the oldest one.
func (m *udpOSCOREMessages) remove(message *udpOSCOREMessage) {
	messages := slices.DeleteFunc(m.byMessageID[message.mid], func(other *udpOSCOREMessage) bool { return other == message })
	if len(messages) == 0 {
		delete(m.byMessageID, message.mid)
		return
	}
	m.byMessageID[message.mid] = messages
}

func (m *udpOSCOREMessages) expire(now time.Time) {
	for len(m.queue) > 0 && !now.Before(m.queue[0].expires) {
		m.expired = max(m.expired, m.queue[0].arrival)
		m.removeOldest()
	}
	if len(m.queue) == 0 {
		m.queue = nil
	}
	if m.evicted != nil {
		latest, empty := m.evicted.expireMessages(now)
		m.expired = max(m.expired, latest)
		if empty {
			m.evicted = nil
		}
	}
}

// find returns the newest message with the message ID mid that matches, or nil.
func (m *udpOSCOREMessages) find(mid int32, now time.Time, matches func(*udpOSCOREMessage) bool) *udpOSCOREMessage {
	messages := m.byMessageID[mid]
	for _, message := range slices.Backward(messages) {
		if (message.inFlight || now.Before(message.expires)) && matches(message) {
			return message
		}
	}
	return nil
}

func (m *udpOSCOREMessages) copyOf(mid int32, digest [sha256.Size]byte, now time.Time) *udpOSCOREMessage {
	return m.find(mid, now, func(message *udpOSCOREMessage) bool { return message.digest == digest })
}

// ofSender returns a verified message of sender with the message ID mid.
func (m *udpOSCOREMessages) ofSender(mid int32, sender *oscore.Context, now time.Time) *udpOSCOREMessage {
	return m.find(mid, now, func(message *udpOSCOREMessage) bool { return sender != nil && message.sender == sender })
}

func (m *udpOSCOREMessages) ofArrival(mid int32, arrival uint64) *udpOSCOREMessage {
	return m.find(mid, time.Now(), func(message *udpOSCOREMessage) bool { return message.arrival == arrival })
}

// evictedState tells whether a message with the message ID mid was evicted, and
// whether it got an Empty ACK.
func (m *udpOSCOREMessages) evictedState(mid int32, now time.Time) responseState {
	if m.evicted == nil {
		return responseUnknown
	}
	return m.evicted.state(uint16(mid), now) //nolint:gosec
}

// isKnown reports whether a message with the message ID mid was received.
func (m *udpOSCOREMessages) isKnown(mid int32, now time.Time) bool {
	return m.evictedState(mid, now) != responseUnknown ||
		m.find(mid, now, func(*udpOSCOREMessage) bool { return true }) != nil
}

// repliedAfter reports whether the cached reply to the messages with the message
// ID mid is that of one that arrived after arrival.
func (m *udpOSCOREMessages) repliedAfter(mid int32, arrival uint64) bool {
	return m.find(mid, time.Now(), func(message *udpOSCOREMessage) bool {
		return message.cached && arrival < message.arrival
	}) != nil
}

// recordReply records that the message mid with arrival was replied to. cached
// tells whether the cache holds the reply, in place of the one to another message
// with that message ID. The message may have been evicted while it was handled.
func (m *udpOSCOREMessages) recordReply(mid int32, arrival uint64, emptyAck, cached bool, reply oscoreReplyDigest) {
	if cached {
		for _, message := range m.byMessageID[mid] {
			message.cached = false
		}
	}
	if message := m.ofArrival(mid, arrival); message != nil {
		message.replied = true
		message.cached = cached
		message.reply = reply
		message.acknowledged = emptyAck
		return
	}
	if emptyAck && m.evicted != nil && arrival > m.expired {
		m.evicted.acknowledge(uint16(mid), time.Now()) //nolint:gosec
	}
}
