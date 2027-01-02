package client

import (
	"bytes"
	"math"
	"strconv"
	"sync"
	"time"

	"github.com/plgd-dev/go-coap/v3/message"
	"github.com/plgd-dev/go-coap/v3/message/codes"
	"github.com/plgd-dev/go-coap/v3/message/pool"
	"github.com/plgd-dev/go-coap/v3/udp/coder"
)

// MessageCache is a cache of CoAP messages.
type MessageCache interface {
	Load(key string, msg *pool.Message) (bool, error)
	// Store must retain an independent representation; the message may be released
	// or reused as soon as Store returns.
	// It may be called with a lock of the connection held, so it must not call
	// methods of the connection, nor wait for anything that does.
	Store(key string, msg *pool.Message) error
	CheckExpirations(time.Time)
}

// responseState is what the default cache knows of a response to a peer's
// message ID.
type responseState uint8

const (
	// responseUnknown: no response is cached and none was evicted.
	responseUnknown responseState = iota
	// responseCached: a response is cached.
	responseCached
	// responseCachedEmptyAck: an Empty ACK is cached.
	responseCachedEmptyAck
	// responseEvicted: a response was evicted before it expired.
	responseEvicted
	// responseEvictedEmptyAck: an Empty ACK was evicted before it expired.
	responseEvictedEmptyAck
)

// isEmptyAckState reports whether state is that of a cached or evicted Empty
// ACK.
func isEmptyAckState(state responseState) bool {
	return state == responseCachedEmptyAck || state == responseEvictedEmptyAck
}

// responseTracker is implemented by the default cache only. It lets Conn
// recognise a duplicate whose response was evicted (RFC 7252 §4.5) and
// anchor the lifetime of a response at the receipt of its request.
type responseTracker interface {
	// answeredRequest returns the state of the response, and the digest of the
	// request that it answers. The digest is zero if it is not known, or if no
	// response is cached.
	answeredRequest(key string, now time.Time) (responseState, uint64)
	// storeReceived stores msg as Store does, but it expires ExchangeLifetime
	// after receivedAt, the time the request was received; zero means now. It
	// takes the place of a response stored earlier with the same or a lower
	// order, unless order is zero. It reports whether msg was stored: not when
	// it keeps the earlier response, or when msg has expired already.
	// request is the digest of the request, zero if it is not known.
	storeReceived(key string, msg *pool.Message, receivedAt time.Time, order, request uint64) (bool, error)
}

type messageCacheEntry struct {
	key        string
	data       []byte
	options    int // number of options in data
	expires    time.Time
	order      uint64
	emptyAck   bool
	request    uint64 // digest of the request, zero if not known
	prev, next *messageCacheEntry
}

// messageCache is the default CoAP response cache of a connection. Its keys
// are the peer's message IDs. It keeps at most maxEntries responses, each for
// ExchangeLifetime after its request was received. The entries form a queue
// ordered by expiration: front expires first. A response is stored after its
// request was handled, so it is inserted from the back past the entries that
// expire later; only the responses stored while its handler ran are passed,
// so expiry, eviction and a store of a promptly handled request are O(1).
//
// When the cache is full, the front entry is evicted: its response is
// dropped, but its message ID is kept in tombstones until shortly before the
// response would have expired, so that a late duplicate is ignored rather
// than processed again.
type messageCache struct {
	mu         sync.Mutex
	maxEntries uint32
	entries    map[string]*messageCacheEntry
	// front and back of the queue of entries; front expires first.
	front, back *messageCacheEntry
	tombstones  *messageIDTombstones
}

// newMessageCache constructs a new CoAP message cache.
func newMessageCache() *messageCache {
	return newMessageCacheWithLimit(DefaultResponseMessageCacheMaxEntries)
}

// newMessageCacheWithLimit constructs a cache of at most maxEntries responses;
// zero selects DefaultResponseMessageCacheMaxEntries.
func newMessageCacheWithLimit(maxEntries uint32) *messageCache {
	if maxEntries == 0 {
		maxEntries = DefaultResponseMessageCacheMaxEntries
	}
	return &messageCache{
		maxEntries: maxEntries,
		entries:    make(map[string]*messageCacheEntry),
	}
}

func isExpired(expires, now time.Time) bool {
	return now.After(expires)
}

// Load loads a message from the cache if one exists with key.
func (m *messageCache) Load(key string, msg *pool.Message) (bool, error) {
	m.mu.Lock()
	var data []byte
	var options int
	if entry, ok := m.entries[key]; ok && !isExpired(entry.expires, time.Now()) {
		data, options = entry.data, entry.options
	}
	m.mu.Unlock()
	// data is never modified after Store, so it is unmarshaled without the lock.
	if len(data) == 0 {
		return false, nil
	}
	// msg.UnmarshalWithDecoder refuses more than message.MaxDecodedOptions
	// options. That limit is for received messages, and data was encoded by this
	// endpoint. msg refers to a copy of data.
	cached := message.Message{Options: make(message.Options, 0, options)}
	if _, err := coder.DefaultCoder.Decode(bytes.Clone(data), &cached); err != nil {
		return false, err
	}
	setMessagePreservingControlMessage(msg, cached)
	return true, nil
}

// Store stores a message in the cache. The first response stored for a key
// is kept until it expires.
func (m *messageCache) Store(key string, msg *pool.Message) error {
	_, err := m.storeReceived(key, msg, time.Time{}, 0, 0)
	return err
}

func (m *messageCache) storeReceived(key string, msg *pool.Message, receivedAt time.Time, order, request uint64) (bool, error) {
	marshaledResp, err := msg.MarshalWithEncoder(coder.DefaultCoder)
	if err != nil {
		return false, err
	}
	emptyAck := msg.Code() == codes.Empty && msg.Type() == message.Acknowledgement
	m.mu.Lock()
	defer m.mu.Unlock()
	now := time.Now()
	if receivedAt.IsZero() || receivedAt.After(now) {
		receivedAt = now
	}
	expires := receivedAt.Add(ExchangeLifetime)
	if isExpired(expires, now) {
		// Handling took longer than the exchange lifetime: a duplicate can
		// no longer arrive.
		return false, nil
	}
	if entry, ok := m.entries[key]; ok {
		if !isExpired(entry.expires, now) && (order == 0 || order < entry.order) {
			return false, nil
		}
		m.remove(entry)
	}
	m.expire(now)
	if len(marshaledResp) > math.MaxUint16 {
		// No UDP datagram carries it, so it is not sent and cannot be repeated.
		// Only its message ID is kept, as for an evicted response.
		m.addTombstone(&messageCacheEntry{key: key, expires: expires, emptyAck: emptyAck}, now)
		return false, nil
	}
	cacheMsg := make([]byte, len(marshaledResp))
	copy(cacheMsg, marshaledResp)
	// Insert first: the response of a late store may itself be the one that
	// expires first, and then it is the one evicted.
	m.insert(&messageCacheEntry{key: key, data: cacheMsg, options: len(msg.Options()), expires: expires, order: order, emptyAck: emptyAck, request: request})
	for uint64(len(m.entries)) > uint64(m.maxEntries) {
		evicted := m.front
		m.remove(evicted)
		m.addTombstone(evicted, now)
	}
	return true, nil
}

// insert links entry into the queue by its expiration. It requires mu to be
// held.
func (m *messageCache) insert(entry *messageCacheEntry) {
	prev := m.back
	for prev != nil && prev.expires.After(entry.expires) {
		prev = prev.prev
	}
	entry.prev = prev
	if prev != nil {
		entry.next = prev.next
		prev.next = entry
	} else {
		entry.next = m.front
		m.front = entry
	}
	if entry.next != nil {
		entry.next.prev = entry
	} else {
		m.back = entry
	}
	m.entries[entry.key] = entry
}

// remove unlinks entry from the queue. It requires mu to be held.
func (m *messageCache) remove(entry *messageCacheEntry) {
	delete(m.entries, entry.key)
	if entry.prev != nil {
		entry.prev.next = entry.next
	} else {
		m.front = entry.next
	}
	if entry.next != nil {
		entry.next.prev = entry.prev
	} else {
		m.back = entry.prev
	}
	entry.prev, entry.next = nil, nil
}

// expire removes expired entries from the front of the queue. It requires mu
// to be held.
func (m *messageCache) expire(now time.Time) {
	for m.front != nil && isExpired(m.front.expires, now) {
		m.remove(m.front)
	}
}

// addTombstone requires mu to be held. Only keys that are message IDs, as
// Conn uses, are recorded.
func (m *messageCache) addTombstone(entry *messageCacheEntry, now time.Time) {
	mid, err := strconv.ParseUint(entry.key, 10, 16)
	if err != nil || isExpired(entry.expires, now) {
		return
	}
	if m.tombstones == nil {
		m.tombstones = newMessageIDTombstones(now)
	}
	m.tombstones.add(uint16(mid), entry.expires, now, entry.emptyAck)
}

// responseState reports whether a response to the message ID key is cached,
// or was evicted before it expired and its tombstone is still live.
func (m *messageCache) responseState(key string, now time.Time) responseState {
	state, _ := m.answeredRequest(key, now)
	return state
}

func (m *messageCache) answeredRequest(key string, now time.Time) (responseState, uint64) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if entry, ok := m.entries[key]; ok && !isExpired(entry.expires, now) {
		if entry.emptyAck {
			return responseCachedEmptyAck, entry.request
		}
		return responseCached, entry.request
	}
	if m.tombstones == nil {
		return responseUnknown, 0
	}
	mid, err := strconv.ParseUint(key, 10, 16)
	if err != nil {
		return responseUnknown, 0
	}
	return m.tombstones.state(uint16(mid), now), 0
}

// CheckExpirations removes expired responses and tombstones.
func (m *messageCache) CheckExpirations(now time.Time) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.expire(now)
	if m.tombstones != nil && m.tombstones.expire(now) {
		// Free the tombstones until the next eviction.
		m.tombstones = nil
	}
}

// length returns the number of responses held, expired or not.
func (m *messageCache) length() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return len(m.entries)
}

const (
	// tombstoneGenerations is the number of message ID bitmaps, and
	// tombstonePeriod the time each covers. A tombstone ends at the start of
	// the period in which its response would have expired: up to
	// tombstonePeriod (about 31 s) early, never late, so it never outlives
	// EXCHANGE_LIFETIME and never blocks a message ID the peer may reuse
	// (RFC 7252 §4.4). A duplicate stays recognised for at least
	// ExchangeLifetime - tombstonePeriod (about 216 s) after its request was
	// received, more than MAX_TRANSMIT_SPAN + MAX_LATENCY (145 s), the
	// latest a duplicate can arrive with the default transmission parameters.
	tombstoneGenerations = 8
	tombstonePeriod      = ExchangeLifetime / tombstoneGenerations
	messageIDBitmapWords = (1 << 16) / 64
)

type messageIDBitmap [messageIDBitmapWords]uint64

func (b *messageIDBitmap) has(mid uint16) bool {
	return b[mid/64]&(1<<(mid%64)) != 0
}

func (b *messageIDBitmap) set(mid uint16, value bool) {
	if value {
		b[mid/64] |= 1 << (mid % 64)
	} else {
		b[mid/64] &^= 1 << (mid % 64)
	}
}

type messageIDGeneration struct {
	generation int64
	used       bool
	mids       messageIDBitmap
}

// messageIDTombstones records message IDs until an expiration time, with a
// granularity of tombstonePeriod. A message ID expiring at time t is set in
// the bitmap of generation g = (t-base)/tombstonePeriod, which is live while
// the current generation is below g. Expirations are at most ExchangeLifetime
// ahead, so live generations are current+1 to current+tombstoneGenerations,
// one per bitmap. emptyAck tells, for the last message ID recorded, whether
// its response was an Empty ACK. The memory is fixed:
// (tombstoneGenerations+1) × 8 KiB.
type messageIDTombstones struct {
	base        time.Time
	generations [tombstoneGenerations]messageIDGeneration
	emptyAck    messageIDBitmap
}

func newMessageIDTombstones(base time.Time) *messageIDTombstones {
	return &messageIDTombstones{base: base}
}

func (t *messageIDTombstones) generation(at time.Time) int64 {
	d := at.Sub(t.base)
	if d < 0 {
		return 0
	}
	return int64(d / tombstonePeriod)
}

// add records mid until the start of the generation of expires. Callers pass
// expires in [now, now+ExchangeLifetime], the lifetime of a cached response. It
// returns the index of the bitmap that holds mid, or false if none does.
func (t *messageIDTombstones) add(mid uint16, expires, now time.Time, emptyAck bool) (int, bool) {
	if expires.After(now.Add(ExchangeLifetime)) {
		// A later expiration could share a bitmap with a live generation.
		expires = now.Add(ExchangeLifetime)
	}
	g := t.generation(expires)
	if g <= t.generation(now) {
		// The tombstone would already have ended.
		return 0, false
	}
	index := int(g % tombstoneGenerations)
	b := &t.generations[index]
	if !b.used || b.generation != g {
		// The generation that used this bitmap has ended: g is at most
		// tombstoneGenerations ahead of now, so g-tombstoneGenerations is not.
		clear(b.mids[:])
		b.generation = g
		b.used = true
	}
	b.mids.set(mid, true)
	t.emptyAck.set(mid, emptyAck)
	return index, true
}

func (t *messageIDTombstones) state(mid uint16, now time.Time) responseState {
	current := t.generation(now)
	for i := range t.generations {
		b := &t.generations[i]
		if b.used && b.generation > current && b.mids.has(mid) {
			if t.emptyAck.has(mid) {
				return responseEvictedEmptyAck
			}
			return responseEvicted
		}
	}
	return responseUnknown
}

// expire clears the bitmaps of ended generations and reports whether none is
// in use.
func (t *messageIDTombstones) expire(now time.Time) bool {
	current := t.generation(now)
	empty := true
	for i := range t.generations {
		b := &t.generations[i]
		if b.used && b.generation <= current {
			clear(b.mids[:])
			b.used = false
		}
		if b.used {
			empty = false
		}
	}
	return empty
}
