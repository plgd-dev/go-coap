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
// dropped, but its message ID is kept in tombstones until the response would
// have expired, so that a late duplicate is ignored rather than processed
// again. A response larger than maxEntrySize is not kept either; its message
// ID is recorded the same way.
type messageCache struct {
	mu           sync.Mutex
	maxEntries   uint32
	maxEntrySize uint32 // zero means no limit
	entries      map[string]*messageCacheEntry
	// front and back of the FIFO queue of entries; front expires first.
	front, back *messageCacheEntry
	tombstones  *messageIDTombstones
}

// newMessageCache constructs a new CoAP message cache.
func newMessageCache() *messageCache {
	return newMessageCacheWithLimit(DefaultResponseMessageCacheMaxEntries, 0)
}

// newMessageCacheWithLimit constructs a cache of at most maxEntries responses
// (zero selects DefaultResponseMessageCacheMaxEntries) of at most maxEntrySize
// bytes each (zero means no limit).
func newMessageCacheWithLimit(maxEntries, maxEntrySize uint32) *messageCache {
	if maxEntries == 0 {
		maxEntries = DefaultResponseMessageCacheMaxEntries
	}
	return &messageCache{
		maxEntries:   maxEntries,
		maxEntrySize: maxEntrySize,
		entries:      make(map[string]*messageCacheEntry),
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
	now := time.Now()
	m.mu.Lock()
	defer m.mu.Unlock()
	if entry, ok := m.entries[key]; ok {
		if !isExpired(entry.expires, now) {
			return nil
		}
		m.remove(entry)
	}
	m.expire(now)
	expires := now.Add(ExchangeLifetime)
	if m.maxEntrySize > 0 && uint64(len(marshaledResp)) > uint64(m.maxEntrySize) {
		// The response cannot be sent anyway; do not keep it, but do not
		// process a duplicate of its request again either.
		m.addTombstone(key, expires, now)
		return nil
	}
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
	m.tombstones.add(uint16(mid), expires)
}

// evicted reports whether the response stored under key was dropped before
// it expired, and the time it would have expired has not passed yet.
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
	// tombstoneGenerations is the number of message ID bitmaps. A tombstone
	// expires up to ExchangeLifetime/(tombstoneGenerations-1) after the
	// response it stands for would have expired.
	tombstoneGenerations = 5
	tombstonePeriod      = ExchangeLifetime / (tombstoneGenerations - 1)
	messageIDBitmapWords = (1 << 16) / 64
)

type messageIDBitmap struct {
	generation int64
	used       bool
	bits       [messageIDBitmapWords]uint64
}

// messageIDTombstones records message IDs until an expiration time, with a
// granularity of tombstonePeriod. A message ID expiring at time t is set in
// the bitmap of generation (t-base)/tombstonePeriod, and that bitmap is
// cleared once the generation has passed. Expirations are at most
// ExchangeLifetime ahead, so at most tombstoneGenerations generations are
// live at once and the memory is fixed: tombstoneGenerations × 8 KiB.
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

func (t *messageIDTombstones) add(mid uint16, expires time.Time) {
	g := t.generation(expires)
	b := &t.bitmaps[g%tombstoneGenerations]
	if !b.used || b.generation != g {
		// The generation that used this bitmap has passed: expires is at most
		// ExchangeLifetime ahead, so g-tombstoneGenerations is in the past.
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
		if b.used && b.generation >= current && b.bits[mid/64]&(1<<(mid%64)) != 0 {
			return true
		}
	}
	return false
}

// expire clears the bitmaps of past generations and reports whether none is
// in use.
func (t *messageIDTombstones) expire(now time.Time) bool {
	current := t.generation(now)
	empty := true
	for i := range t.bitmaps {
		b := &t.bitmaps[i]
		if b.used && b.generation < current {
			clear(b.bits[:])
			b.used = false
		}
		if b.used {
			empty = false
		}
	}
	return empty
}
