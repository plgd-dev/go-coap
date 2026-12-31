package client

import (
	"bytes"
	"context"
	"errors"
	"math"
	"strconv"
	"sync"
	"testing"
	"time"

	"github.com/plgd-dev/go-coap/v3/message"
	"github.com/plgd-dev/go-coap/v3/message/codes"
	"github.com/plgd-dev/go-coap/v3/message/pool"
	"github.com/plgd-dev/go-coap/v3/net/responsewriter"
	"github.com/plgd-dev/go-coap/v3/options/config"
	"github.com/plgd-dev/go-coap/v3/pkg/sync/atomic"
	"github.com/plgd-dev/go-coap/v3/udp/coder"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func storeResponse(t *testing.T, m *messageCache, key string, code codes.Code) {
	t.Helper()
	msg := pool.NewMessage(context.Background())
	msg.SetType(message.Acknowledgement)
	msg.SetMessageID(42)
	msg.SetCode(code)
	require.NoError(t, m.Store(key, msg))
}

func loadResponse(t *testing.T, m *messageCache, key string) (*pool.Message, bool) {
	t.Helper()
	msg := pool.NewMessage(context.Background())
	hit, err := m.Load(key, msg)
	require.NoError(t, err)
	return msg, hit
}

func entryExpiration(m *messageCache, key string) time.Time {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.entries[key].expires
}

func setEntryExpiration(m *messageCache, key string, expires time.Time) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.entries[key].expires = expires
}

// evicted reports whether the response to key was evicted and its tombstone
// is live.
func (m *messageCache) evicted(key string, now time.Time) bool {
	state := m.responseState(key, now)
	return state == responseEvicted || state == responseEvictedEmptyAck
}

// checkQueue checks that the queue holds every entry once, in expiration order.
func (m *messageCache) checkQueue() error {
	m.mu.Lock()
	defer m.mu.Unlock()
	queued := 0
	var prev *messageCacheEntry
	for entry := m.front; entry != nil; prev, entry = entry, entry.next {
		queued++
		if entry.prev != prev {
			return errors.New("broken queue link")
		}
		if prev != nil && entry.expires.Before(prev.expires) {
			return errors.New("queue not in expiration order")
		}
		if m.entries[entry.key] != entry {
			return errors.New("queued entry not in the map")
		}
	}
	if prev != m.back || queued != len(m.entries) {
		return errors.New("queue and map differ")
	}
	return nil
}

func TestMessageCacheEvictsOldestAtCapacity(t *testing.T) {
	m := newMessageCacheWithLimit(2)
	storeResponse(t, m, "1", codes.Content)
	storeResponse(t, m, "2", codes.Content)
	// The first response stored for a message ID is kept.
	storeResponse(t, m, "2", codes.NotFound)
	_, hit := loadResponse(t, m, "1")
	require.True(t, hit)
	second, hit := loadResponse(t, m, "2")
	require.True(t, hit)
	require.Equal(t, codes.Content, second.Code())
	require.Nil(t, m.tombstones, "tombstones are allocated only once eviction starts")

	oldestExpires := entryExpiration(m, "1")
	storeResponse(t, m, "3", codes.NotFound)

	_, hit = loadResponse(t, m, "1")
	require.False(t, hit)
	_, hit = loadResponse(t, m, "2")
	require.True(t, hit)
	third, hit := loadResponse(t, m, "3")
	require.True(t, hit)
	require.Equal(t, codes.NotFound, third.Code())
	require.Equal(t, 2, m.length())

	// The evicted message ID is remembered until at most tombstonePeriod
	// before its response would have expired, never after.
	require.True(t, m.evicted("1", time.Now()))
	require.True(t, m.evicted("1", oldestExpires.Add(-tombstonePeriod-time.Second)))
	require.False(t, m.evicted("1", oldestExpires))
	require.False(t, m.evicted("2", time.Now()), "a cached response is not evicted")
	require.False(t, m.evicted("4", time.Now()))
}

func TestMessageCacheReclaimsExpiredBeforeEvicting(t *testing.T) {
	m := newMessageCacheWithLimit(2)
	storeResponse(t, m, "1", codes.Content)
	storeResponse(t, m, "2", codes.Content)
	setEntryExpiration(m, "1", time.Now().Add(-time.Second))

	storeResponse(t, m, "3", codes.Content)

	_, hit := loadResponse(t, m, "2")
	require.True(t, hit)
	_, hit = loadResponse(t, m, "3")
	require.True(t, hit)
	require.Equal(t, 2, m.length())
	require.False(t, m.evicted("1", time.Now()), "an expired response is not a tombstone")
	require.Nil(t, m.tombstones)
}

// A message ID whose response expired, but was not yet removed, can be
// reused: the new response replaces the expired one.
func TestMessageCacheReplacesExpiredResponse(t *testing.T) {
	m := newMessageCacheWithLimit(2)
	storeResponse(t, m, "1", codes.Content)
	setEntryExpiration(m, "1", time.Now().Add(-time.Second))
	_, hit := loadResponse(t, m, "1")
	require.False(t, hit, "an expired response must not be loaded")

	storeResponse(t, m, "1", codes.NotFound)
	resp, hit := loadResponse(t, m, "1")
	require.True(t, hit)
	require.Equal(t, codes.NotFound, resp.Code())
	require.Equal(t, 1, m.length())
}

func TestMessageCacheTombstonesExpire(t *testing.T) {
	m := newMessageCacheWithLimit(1)
	storeResponse(t, m, "1", codes.Content)
	expires := entryExpiration(m, "1")
	storeResponse(t, m, "2", codes.Content)
	require.NotNil(t, m.tombstones)

	m.CheckExpirations(time.Now())
	require.True(t, m.evicted("1", time.Now()))
	require.NotNil(t, m.tombstones)

	// The tombstone of "1" ends no later than its response would have expired.
	m.CheckExpirations(expires)
	require.False(t, m.evicted("1", expires))
	m.CheckExpirations(entryExpiration(m, "2").Add(time.Nanosecond))
	require.Zero(t, m.length())
	require.Nil(t, m.tombstones, "tombstones are freed once all have expired")
	require.False(t, m.evicted("1", time.Now()))
}

// A response is cached whatever its size: MaxMessageSize bounds only incoming
// messages, so a larger response is still sent and must be repeated.
func TestMessageCacheKeepsLargeResponse(t *testing.T) {
	m := newMessageCacheWithLimit(4)
	msg := pool.NewMessage(context.Background())
	msg.SetType(message.Acknowledgement)
	msg.SetMessageID(42)
	msg.SetCode(codes.Content)
	msg.SetBody(bytes.NewReader(make([]byte, 4096)))
	require.NoError(t, m.Store("7", msg))
	_, hit := loadResponse(t, m, "7")
	require.True(t, hit)
	require.False(t, m.evicted("7", time.Now()))
}

// A response that is too large for a datagram is never sent, so the cache does
// not hold it. Its message ID is remembered, so a duplicate of the request is
// not processed again.
func TestMessageCacheSkipsResponseLargerThanDatagram(t *testing.T) {
	const overhead = 4 + 1 // header and payload marker
	for _, tt := range []struct {
		size int
		want responseState
	}{
		{size: math.MaxUint16, want: responseCached},
		{size: math.MaxUint16 + 1, want: responseEvicted},
	} {
		t.Run(strconv.Itoa(tt.size), func(t *testing.T) {
			m := newMessageCacheWithLimit(4)
			msg := pool.NewMessage(context.Background())
			msg.SetType(message.Acknowledgement)
			msg.SetMessageID(42)
			msg.SetCode(codes.Content)
			msg.SetBody(bytes.NewReader(make([]byte, tt.size-overhead)))
			require.NoError(t, m.Store("7", msg))
			require.Equal(t, tt.want, m.responseState("7", time.Now()))
			_, hit := loadResponse(t, m, "7")
			require.Equal(t, tt.want == responseCached, hit)
		})
	}
}

// A tombstone never outlives the response it stands for, whenever in the
// period the response was evicted: a message ID reused after
// EXCHANGE_LIFETIME is processed (RFC 7252 §4.4).
func TestMessageIDTombstonesNeverOutliveResponse(t *testing.T) {
	base := time.Now()
	for _, offset := range []time.Duration{0, time.Second, tombstonePeriod / 2, tombstonePeriod - time.Nanosecond, tombstonePeriod, 3 * tombstonePeriod} {
		tombstones := newMessageIDTombstones(base)
		now := base.Add(offset)
		for _, remaining := range []time.Duration{0, time.Second, tombstonePeriod, ExchangeLifetime / 2, ExchangeLifetime} {
			expires := now.Add(remaining)
			mid := uint16(remaining / time.Second)
			tombstones.add(mid, expires, now, false)
			require.Equal(t, responseUnknown, tombstones.state(mid, expires), "offset %v remaining %v", offset, remaining)
			if remaining > tombstonePeriod {
				require.NotEqual(t, responseUnknown, tombstones.state(mid, expires.Add(-tombstonePeriod)), "offset %v remaining %v", offset, remaining)
			}
		}
	}
}

// Keys are 16-bit message IDs, so a limit of 65536 never evicts.
func TestMessageCacheFullMessageIDSpaceNeverEvicts(t *testing.T) {
	m := newMessageCacheWithLimit(1 << 16)
	for mid := 0; mid < 1<<16; mid++ {
		storeResponse(t, m, strconv.Itoa(mid), codes.Content)
	}
	storeResponse(t, m, "0", codes.Content)
	require.Equal(t, 1<<16, m.length())
	require.Nil(t, m.tombstones)
}

func TestMessageCacheConcurrentStoreRespectsLimit(t *testing.T) {
	const limit = 8
	m := newMessageCacheWithLimit(limit)
	var wg sync.WaitGroup
	errs := make(chan string, 64)
	for w := 0; w < 16; w++ {
		wg.Add(1)
		go func(w int) {
			defer wg.Done()
			msg := pool.NewMessage(context.Background())
			msg.SetType(message.Acknowledgement)
			msg.SetCode(codes.Content)
			resp := pool.NewMessage(context.Background())
			for i := 0; i < 500; i++ {
				key := strconv.Itoa((w*500 + i) % 1000)
				msg.SetMessageID(int32(i))
				if err := m.Store(key, msg); err != nil {
					errs <- err.Error()
					return
				}
				if _, err := m.Load(key, resp); err != nil {
					errs <- err.Error()
					return
				}
				m.evicted(key, time.Now())
				if i%50 == 0 {
					m.CheckExpirations(time.Now())
				}
				if err := m.checkQueue(); err != nil {
					errs <- err.Error()
					return
				}
				if n := m.length(); n > limit {
					errs <- "cache size " + strconv.Itoa(n) + " exceeds the limit"
					return
				}
			}
		}(w)
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		require.Fail(t, err)
	}
	require.LessOrEqual(t, m.length(), limit)
	require.NoError(t, m.checkQueue())
}

func TestMessageCacheLimitFromConfig(t *testing.T) {
	for _, test := range []struct {
		name       string
		configured uint32
		expected   uint32
	}{
		{name: "default", configured: 0, expected: DefaultResponseMessageCacheMaxEntries},
		{name: "custom", configured: 7, expected: 7},
	} {
		t.Run(test.name, func(t *testing.T) {
			session := newRecordingSession()
			defer func() { require.NoError(t, session.Close()) }()
			cfg := DefaultConfig
			cfg.ResponseMessageCacheMaxEntries = test.configured
			cc := NewConnWithOpts(session, &cfg)
			messageCache, ok := cc.responseMsgCache.(*messageCache)
			require.True(t, ok)
			require.Equal(t, test.expected, messageCache.maxEntries)
		})
	}
}

func marshalPOST(t *testing.T, typ message.Type, mid int32) []byte {
	t.Helper()
	m := pool.NewMessage(context.Background())
	m.SetType(typ)
	m.SetCode(codes.POST)
	m.SetMessageID(mid)
	m.SetToken(message.Token{byte(mid)})
	data, err := m.MarshalWithEncoder(coder.DefaultCoder)
	require.NoError(t, err)
	return data
}

// A duplicate of a request whose response the cache evicted before it
// expired is ignored: it does not reach the handler again (RFC 7252 §4.5).
// With room for the response, the duplicate is answered from the cache.
func TestConnDuplicateAfterEvictionNotProcessedAgain(t *testing.T) {
	for _, typ := range []message.Type{message.Confirmable, message.NonConfirmable} {
		for _, tc := range []struct {
			name       string
			maxEntries uint32
			answered   bool
		}{
			{name: "evicted", maxEntries: 1},
			{name: "cached", maxEntries: 2, answered: true},
		} {
			t.Run(typ.String()+"/"+tc.name, func(t *testing.T) {
				testConnDuplicateAfterEviction(t, typ, tc.maxEntries, tc.answered)
			})
		}
	}
}

func testConnDuplicateAfterEviction(t *testing.T, typ message.Type, maxEntries uint32, answered bool) {
	handled := make(chan int32, 8)
	cfg := DefaultConfig
	cfg.Errors = func(error) {}
	cfg.ResponseMessageCacheMaxEntries = maxEntries
	cfg.Handler = func(w *responsewriter.ResponseWriter[*Conn], r *pool.Message) {
		handled <- r.MessageID()
		assert.NoError(t, w.SetResponse(codes.Changed, message.TextPlain, nil))
	}
	session := newRecordingSession()
	defer func() { require.NoError(t, session.Close()) }()
	cc := NewConnWithOpts(session, &cfg)
	defer func() { require.NoError(t, cc.Close()) }()
	receive := func() int32 {
		select {
		case mid := <-handled:
			return mid
		case <-time.After(time.Second):
			require.FailNow(t, "no message was handled")
			return 0
		}
	}

	require.NoError(t, cc.Process(nil, marshalPOST(t, typ, 1)))
	require.Equal(t, int32(1), receive())
	require.NoError(t, cc.Process(nil, marshalPOST(t, typ, 2)))
	require.Equal(t, int32(2), receive())
	waitForNoPendingMessages(t, cc)
	require.Equal(t, 2, session.writtenCount())

	// The late duplicate of message 1, then message 3 to know when the
	// duplicate was dispatched.
	require.NoError(t, cc.Process(nil, marshalPOST(t, typ, 1)))
	require.NoError(t, cc.Process(nil, marshalPOST(t, message.NonConfirmable, 3)))
	require.Equal(t, int32(3), receive(), "the duplicate was processed again")
	waitForNoPendingMessages(t, cc)
	if !answered {
		require.Equal(t, 3, session.writtenCount(), "the ignored duplicate was answered")
		return
	}
	require.Equal(t, 4, session.writtenCount())
	answer := session.writtenAt(2)
	require.Equal(t, codes.Changed, answer.Code(), "the duplicate was not answered from the cache")
	require.Equal(t, message.Token{1}, answer.Token())
}

// A confirmable duplicate whose evicted response was an Empty ACK gets an
// Empty ACK again, without reaching the handler; a duplicate whose evicted
// response was piggybacked is ignored.
func TestConnDuplicateAfterEmptyAckEvictionAcknowledged(t *testing.T) {
	handled := make(chan int32, 8)
	cfg := DefaultConfig
	cfg.Errors = func(error) {}
	cfg.ResponseMessageCacheMaxEntries = 1
	cfg.Handler = func(w *responsewriter.ResponseWriter[*Conn], r *pool.Message) {
		handled <- r.MessageID()
		if r.MessageID() != 1 {
			assert.NoError(t, w.SetResponse(codes.Changed, message.TextPlain, nil))
		}
	}
	session := newRecordingSession()
	defer func() { require.NoError(t, session.Close()) }()
	cc := NewConnWithOpts(session, &cfg)
	defer func() { require.NoError(t, cc.Close()) }()
	receive := func() int32 {
		select {
		case mid := <-handled:
			return mid
		case <-time.After(time.Second):
			require.FailNow(t, "no message was handled")
			return 0
		}
	}

	// Message 1 is answered with an Empty ACK, message 2 with a piggybacked
	// response that evicts it.
	require.NoError(t, cc.Process(nil, marshalPOST(t, message.Confirmable, 1)))
	require.Equal(t, int32(1), receive())
	require.NoError(t, cc.Process(nil, marshalPOST(t, message.Confirmable, 2)))
	require.Equal(t, int32(2), receive())
	waitForNoPendingMessages(t, cc)
	require.Equal(t, 2, session.writtenCount())
	require.Equal(t, codes.Empty, session.writtenAt(0).Code())

	// Message 3 evicts the response to message 2.
	require.NoError(t, cc.Process(nil, marshalPOST(t, message.Confirmable, 3)))
	require.Equal(t, int32(3), receive())
	require.NoError(t, cc.Process(nil, marshalPOST(t, message.Confirmable, 1)))
	require.NoError(t, cc.Process(nil, marshalPOST(t, message.Confirmable, 2)))
	require.NoError(t, cc.Process(nil, marshalPOST(t, message.NonConfirmable, 4)))
	require.Equal(t, int32(4), receive(), "a duplicate was processed again")
	waitForNoPendingMessages(t, cc)
	require.Equal(t, 5, session.writtenCount(), "only the duplicate of message 1 is answered")
	ack := session.writtenAt(3)
	require.Equal(t, codes.Empty, ack.Code())
	require.Equal(t, message.Acknowledgement, ack.Type())
	require.Equal(t, int32(1), ack.MessageID())
}

// The decision that a message is a duplicate is taken when it is received: a
// duplicate queued behind a slow handler is not processed again, even if its
// tombstone ends before it is dispatched.
func TestConnEvictedDuplicateDecidedAtAdmission(t *testing.T) {
	handled := make(chan int32, 8)
	release := make(chan struct{})
	cfg := DefaultConfig
	cfg.Errors = func(error) {}
	cfg.ResponseMessageCacheMaxEntries = 1
	cfg.Handler = func(w *responsewriter.ResponseWriter[*Conn], r *pool.Message) {
		handled <- r.MessageID()
		if r.MessageID() == 10 {
			<-release
		}
		assert.NoError(t, w.SetResponse(codes.Changed, message.TextPlain, nil))
	}
	session := newRecordingSession()
	defer func() { require.NoError(t, session.Close()) }()
	cc := NewConnWithOpts(session, &cfg)
	defer func() { require.NoError(t, cc.Close()) }()
	receive := func() int32 {
		select {
		case mid := <-handled:
			return mid
		case <-time.After(time.Second):
			require.FailNow(t, "no message was handled")
			return 0
		}
	}
	require.NoError(t, cc.Process(nil, marshalPOST(t, message.Confirmable, 1)))
	require.Equal(t, int32(1), receive())
	require.NoError(t, cc.Process(nil, marshalPOST(t, message.Confirmable, 2)))
	require.Equal(t, int32(2), receive())
	waitForNoPendingMessages(t, cc)

	// Message 10 holds the reader while the duplicate of 1 is queued.
	require.NoError(t, cc.Process(nil, marshalPOST(t, message.Confirmable, 10)))
	require.Equal(t, int32(10), receive())
	require.NoError(t, cc.Process(nil, marshalPOST(t, message.Confirmable, 1)))
	// The tombstone of message 1 ends before the duplicate is dispatched.
	cache, ok := cc.responseMsgCache.(*messageCache)
	require.True(t, ok)
	cache.CheckExpirations(time.Now().Add(2 * ExchangeLifetime))
	require.False(t, cache.evicted("1", time.Now()))
	close(release)
	require.NoError(t, cc.Process(nil, marshalPOST(t, message.NonConfirmable, 3)))
	require.Equal(t, int32(3), receive(), "the queued duplicate was processed again")
}

// A response expires ExchangeLifetime after its request was received, not
// after it was handled, and the queue stays in expiration order.
func TestMessageCacheAnchorsExpirationAtReceipt(t *testing.T) {
	session := newRecordingSession()
	defer func() { require.NoError(t, session.Close()) }()
	cfg := DefaultConfig
	cc := NewConnWithOpts(session, &cfg)
	cache, ok := cc.responseMsgCache.(*messageCache)
	require.True(t, ok)
	resp := pool.NewMessage(context.Background())
	resp.SetType(message.Acknowledgement)
	resp.SetCode(codes.Changed)
	resp.SetMessageID(1)

	require.NoError(t, cc.addResponseToCache(1, resp))
	receivedAt := time.Now().Add(-100 * time.Second)
	_, err := cc.addPendingMessage(2, 1, 0, receivedAt)
	require.NoError(t, err)
	require.NoError(t, cc.addResponseToCache(2, resp))
	require.Equal(t, receivedAt.Add(ExchangeLifetime), entryExpiration(cache, "2"))
	require.NoError(t, cache.checkQueue())
	cache.mu.Lock()
	front := cache.front.key
	cache.mu.Unlock()
	require.Equal(t, "2", front, "the response to the earlier request expires first")

	// A request handled for longer than the exchange lifetime is not cached.
	stored, err := cache.storeReceived("3", resp, time.Now().Add(-ExchangeLifetime-time.Second), 0, 0)
	require.NoError(t, err)
	require.False(t, stored)
	require.Equal(t, responseUnknown, cache.responseState("3", time.Now()))
}

func TestMessageCacheRemembersEvictedEmptyAck(t *testing.T) {
	m := newMessageCacheWithLimit(1)
	ack := pool.NewMessage(context.Background())
	ack.SetType(message.Acknowledgement)
	ack.SetCode(codes.Empty)
	ack.SetMessageID(1)
	require.NoError(t, m.Store("1", ack))
	require.Equal(t, responseCachedEmptyAck, m.responseState("1", time.Now()))
	storeResponse(t, m, "2", codes.Content)
	storeResponse(t, m, "3", codes.Content)
	require.Equal(t, responseEvictedEmptyAck, m.responseState("1", time.Now()))
	require.Equal(t, responseEvicted, m.responseState("2", time.Now()))
	require.Equal(t, responseCached, m.responseState("3", time.Now()))
	require.Equal(t, responseUnknown, m.responseState("4", time.Now()))
}

// A full cache evicts the response that expires first, which can be the one
// just stored, if its request was received earlier than the others.
func TestMessageCacheEvictsLateStoreThatExpiresFirst(t *testing.T) {
	m := newMessageCacheWithLimit(1)
	storeResponse(t, m, "1", codes.Content)
	msg := pool.NewMessage(context.Background())
	msg.SetType(message.Acknowledgement)
	msg.SetMessageID(2)
	msg.SetCode(codes.Content)
	stored, err := m.storeReceived("2", msg, time.Now().Add(-100*time.Second), 0, 0)
	require.NoError(t, err)
	require.True(t, stored)
	require.Equal(t, responseCached, m.responseState("1", time.Now()))
	require.Equal(t, responseEvicted, m.responseState("2", time.Now()))
	require.Equal(t, 1, m.length())
	require.NoError(t, m.checkQueue())
}

// Without in-flight tracking, there is no receipt time: the response expires
// ExchangeLifetime after it is stored.
func TestMessageCacheWithoutPendingTrackingAnchorsAtStore(t *testing.T) {
	session := newRecordingSession()
	defer func() { require.NoError(t, session.Close()) }()
	cfg := DefaultConfig
	cfg.MaxPendingMessages = 0
	cc := NewConnWithOpts(session, &cfg)
	cache, ok := cc.responseMsgCache.(*messageCache)
	require.True(t, ok)
	_, err := cc.addPendingMessage(1, 1, 0, time.Now().Add(-100*time.Second))
	require.NoError(t, err)
	resp := pool.NewMessage(context.Background())
	resp.SetType(message.Acknowledgement)
	resp.SetCode(codes.Changed)
	resp.SetMessageID(1)
	before := time.Now()
	require.NoError(t, cc.addResponseToCache(1, resp))
	require.False(t, entryExpiration(cache, "1").Before(before.Add(ExchangeLifetime)))
}

// A confirmable duplicate admitted while its Empty ACK was cached gets an
// Empty ACK even if the ACK leaves the cache, without a tombstone, before the
// duplicate is dispatched.
func TestConnQueuedDuplicateOfCachedEmptyAckAcknowledged(t *testing.T) {
	handled := make(chan int32, 8)
	release := make(chan struct{})
	cfg := DefaultConfig
	cfg.Errors = func(error) {}
	cfg.Handler = func(w *responsewriter.ResponseWriter[*Conn], r *pool.Message) {
		handled <- r.MessageID()
		if r.MessageID() == 10 {
			<-release
		}
		if r.MessageID() != 1 {
			assert.NoError(t, w.SetResponse(codes.Changed, message.TextPlain, nil))
		}
	}
	session := newRecordingSession()
	defer func() { require.NoError(t, session.Close()) }()
	cc := NewConnWithOpts(session, &cfg)
	defer func() { require.NoError(t, cc.Close()) }()
	receive := func() int32 {
		select {
		case mid := <-handled:
			return mid
		case <-time.After(time.Second):
			require.FailNow(t, "no message was handled")
			return 0
		}
	}
	cache, ok := cc.responseMsgCache.(*messageCache)
	require.True(t, ok)

	require.NoError(t, cc.Process(nil, marshalPOST(t, message.Confirmable, 1)))
	require.Equal(t, int32(1), receive())
	waitForNoPendingMessages(t, cc)
	require.Equal(t, responseCachedEmptyAck, cache.responseState("1", time.Now()))

	require.NoError(t, cc.Process(nil, marshalPOST(t, message.Confirmable, 10)))
	require.Equal(t, int32(10), receive())
	require.NoError(t, cc.Process(nil, marshalPOST(t, message.Confirmable, 1)))
	// The Empty ACK leaves the cache with no tombstone before the duplicate
	// is dispatched.
	cache.mu.Lock()
	cache.remove(cache.entries["1"])
	cache.mu.Unlock()
	close(release)
	require.NoError(t, cc.Process(nil, marshalPOST(t, message.NonConfirmable, 3)))
	require.Equal(t, int32(3), receive(), "the queued duplicate was processed again")
	waitForNoPendingMessages(t, cc)
	require.Equal(t, 4, session.writtenCount())
	ack := session.writtenAt(2)
	require.Equal(t, codes.Empty, ack.Code())
	require.Equal(t, message.Acknowledgement, ack.Type())
	require.Equal(t, int32(1), ack.MessageID())
}

// A response may have more options than a received message. A duplicate of its
// request keeps the connection open and is not processed again: the default
// cache repeats the response, a custom cache that cannot load it leaves the
// duplicate unanswered.
func TestConnDuplicateOfResponseOverDecodedOptionLimit(t *testing.T) {
	relayed := make(message.Options, message.MaxDecodedOptions)
	for i := range relayed {
		relayed[i].ID = message.LocationQuery
	}
	for _, tc := range []struct {
		name    string
		cache   func() MessageCache
		written int
	}{
		{name: "default-cache", cache: func() MessageCache { return newMessageCache() }, written: 2},
		{name: "custom-cache", cache: func() MessageCache { return newMapResponseCache() }, written: 1},
	} {
		for _, typ := range []message.Type{message.Confirmable, message.NonConfirmable} {
			t.Run(tc.name+"/"+typ.String(), func(t *testing.T) {
				var handlerCalls atomic.Int32
				completed := make(chan struct{}, 1)
				cfg := DefaultConfig
				cfg.Errors = func(error) {}
				cfg.Handler = func(w *responsewriter.ResponseWriter[*Conn], _ *pool.Message) {
					handlerCalls.Add(1)
					// The body adds Content-Format, the one option too many.
					assert.NoError(t, w.SetResponse(codes.Changed, message.TextPlain, bytes.NewReader([]byte("ok")), relayed...))
				}
				cfg.ProcessReceivedMessage = func(req *pool.Message, cc *Conn, handler config.HandlerFunc[*Conn]) {
					cc.ProcessReceivedMessageWithHandler(req, handler)
					completed <- struct{}{}
				}
				cc, session := newCustomCacheConn(t, &cfg, tc.cache())

				processAndWait(t, cc, completed, marshalPOST(t, typ, 1))
				processAndWait(t, cc, completed, marshalPOST(t, typ, 1))
				require.NoError(t, cc.Context().Err(), "the duplicate closed the connection")
				require.Equal(t, int32(1), handlerCalls.Load(), "the duplicate reached the handler")
				require.Equal(t, tc.written, session.writtenCount())
				first, last := session.firstWritten(), session.lastWritten()
				require.Len(t, first.Options(), message.MaxDecodedOptions+1)
				require.Equal(t, first.String(), last.String())
				require.Equal(t, first.Options(), last.Options())
				body, err := last.ReadBody()
				require.NoError(t, err)
				require.Equal(t, []byte("ok"), body)

				// An Empty ACK is still sent for a CON response with the same Message ID.
				processAndWait(t, cc, completed, marshalNonRequest(t, message.Confirmable, codes.Content, 1))
				require.NoError(t, cc.Context().Err())
				require.Equal(t, tc.written+1, session.writtenCount())
				requireEmptyAck(t, session.lastWritten(), 1)
			})
		}
	}
}
