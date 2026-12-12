package client

import (
	"strconv"
	"sync"
	"time"

	"github.com/plgd-dev/go-coap/v3/message/pool"
	"github.com/plgd-dev/go-coap/v3/udp/coder"
)

// MessageCache is a cache of CoAP messages.
type MessageCache interface {
	Load(key string, msg *pool.Message) (bool, error)
	// Store must retain an independent representation; the message may be released
	// or reused as soon as Store returns.
	Store(key string, msg *pool.Message) error
	CheckExpirations(time.Time)
}

// evictionTracker is implemented by the default cache only: a duplicate of a
// message whose response it dropped before the response expired is ignored
// instead of processed again (RFC 7252 §4.5).
type evictionTracker interface {
	evicted(key string, now time.Time) bool
}

type messageCacheEntry struct {
	key        string
	data       []byte
	expires    time.Time
	prev, next *messageCacheEntry
}

// messageCache is the default CoAP response cache of a connection. Its keys
// are the peer's message IDs. It keeps at most maxEntries responses, each for
// ExchangeLifetime. All entries have the same lifetime and are inserted under
// mu, so insertion order is expiration order and the entries form a FIFO
// queue: front always expires first, which makes expiry and eviction O(1).
//
// When the cache is full, the front entry is evicted: its response is
// dropped, but its message ID is kept in tombstones until shortly before the
// response would have expired, so that a late duplicate is ignored rather
// than processed again.
type messageCache struct {
	mu         sync.Mutex
	maxEntries uint32
	entries    map[string]*messageCacheEntry
	// front and back of the FIFO queue of entries; front expires first.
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
	if entry, ok := m.entries[key]; ok && !isExpired(entry.expires, time.Now()) {
		data = entry.data
	}
	m.mu.Unlock()
	// data is never modified after Store, so it is unmarshaled without the lock.
	if len(data) == 0 {
		return false, nil
	}
	if _, err := msg.UnmarshalWithDecoder(coder.DefaultCoder, data); err != nil {
		return false, err
	}
	return true, nil
}

// Store stores a message in the cache. The first response stored for a key
// is kept until it expires.
func (m *messageCache) Store(key string, msg *pool.Message) error {
	marshaledResp, err := msg.MarshalWithEncoder(coder.DefaultCoder)
	if err != nil {
		return err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	// Read under mu: insertion order must be expiration order.
	now := time.Now()
	if entry, ok := m.entries[key]; ok {
		if !isExpired(entry.expires, now) {
			return nil
		}
		m.remove(entry)
	}
	m.expire(now)
	expires := now.Add(ExchangeLifetime)
	for m.front != nil && uint64(len(m.entries)) >= uint64(m.maxEntries) {
		evicted := m.front
		m.remove(evicted)
		m.addTombstone(evicted.key, evicted.expires, now)
	}
	cacheMsg := make([]byte, len(marshaledResp))
	copy(cacheMsg, marshaledResp)
	entry := &messageCacheEntry{key: key, data: cacheMsg, expires: expires, prev: m.back}
	if m.back != nil {
		m.back.next = entry
	} else {
		m.front = entry
	}
	m.back = entry
	m.entries[key] = entry
	return nil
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
func (m *messageCache) addTombstone(key string, expires, now time.Time) {
	mid, err := strconv.ParseUint(key, 10, 16)
	if err != nil || isExpired(expires, now) {
		return
	}
	if m.tombstones == nil {
		m.tombstones = newMessageIDTombstones(now)
	}
	m.tombstones.add(uint16(mid), expires, now)
}

// evicted reports whether the response stored under key was evicted before
// it expired and its tombstone is still live.
func (m *messageCache) evicted(key string, now time.Time) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.tombstones == nil {
		return false
	}
	if entry, ok := m.entries[key]; ok && !isExpired(entry.expires, now) {
		return false
	}
	mid, err := strconv.ParseUint(key, 10, 16)
	if err != nil {
		return false
	}
	return m.tombstones.contains(uint16(mid), now)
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
	// tombstonePeriod early, never late, so it never outlives
	// EXCHANGE_LIFETIME and never blocks a message ID the peer may reuse
	// (RFC 7252 §4.4). A duplicate stays protected for at least
	// ExchangeLifetime - tombstonePeriod (185 s) after the response was
	// stored, more than MAX_TRANSMIT_WAIT (93 s).
	tombstoneGenerations = 4
	tombstonePeriod      = ExchangeLifetime / tombstoneGenerations
	messageIDBitmapWords = (1 << 16) / 64
)

type messageIDBitmap struct {
	generation int64
	used       bool
	bits       [messageIDBitmapWords]uint64
}

// messageIDTombstones records message IDs until an expiration time, with a
// granularity of tombstonePeriod. A message ID expiring at time t is set in
// the bitmap of generation g = (t-base)/tombstonePeriod, which is live while
// the current generation is below g. Expirations are at most ExchangeLifetime
// ahead, so live generations are current+1 to current+tombstoneGenerations,
// one per bitmap, and the memory is fixed: tombstoneGenerations × 8 KiB.
type messageIDTombstones struct {
	base    time.Time
	bitmaps [tombstoneGenerations]messageIDBitmap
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
// expires in [now, now+ExchangeLifetime], the lifetime of a cached response.
func (t *messageIDTombstones) add(mid uint16, expires, now time.Time) {
	if expires.After(now.Add(ExchangeLifetime)) {
		// A later expiration could share a bitmap with a live generation.
		expires = now.Add(ExchangeLifetime)
	}
	g := t.generation(expires)
	if g <= t.generation(now) {
		// The tombstone would already have ended.
		return
	}
	b := &t.bitmaps[g%tombstoneGenerations]
	if !b.used || b.generation != g {
		// The generation that used this bitmap has ended: g is at most
		// tombstoneGenerations ahead of now, so g-tombstoneGenerations is not.
		clear(b.bits[:])
		b.generation = g
		b.used = true
	}
	b.bits[mid/64] |= 1 << (mid % 64)
}

func (t *messageIDTombstones) contains(mid uint16, now time.Time) bool {
	current := t.generation(now)
	for i := range t.bitmaps {
		b := &t.bitmaps[i]
		if b.used && b.generation > current && b.bits[mid/64]&(1<<(mid%64)) != 0 {
			return true
		}
	}
	return false
}

// expire clears the bitmaps of ended generations and reports whether none is
// in use.
func (t *messageIDTombstones) expire(now time.Time) bool {
	current := t.generation(now)
	empty := true
	for i := range t.bitmaps {
		b := &t.bitmaps[i]
		if b.used && b.generation <= current {
			clear(b.bits[:])
			b.used = false
		}
		if b.used {
			empty = false
		}
	}
	return empty
}
