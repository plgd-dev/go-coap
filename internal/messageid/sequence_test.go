package messageid_test

import (
	"testing"
	"time"

	"github.com/plgd-dev/go-coap/v3/internal/messageid"
	"github.com/plgd-dev/go-coap/v3/pkg/sync/atomic"
	"github.com/stretchr/testify/require"
)

const lifetime = 247 * time.Second

// An ID is handed out again only once its lifetime has passed, wherever the
// sequence starts, and almost all IDs can be used within one lifetime.
func TestSequenceHoldsBackUsedIDs(t *testing.T) {
	for _, start := range []uint32{0, 1000, 2047, 2048, 65535, 1<<32 - 10} {
		s := messageid.New(atomic.NewUint32(start))
		now := time.Now()
		lastUse := make(map[uint16]time.Time)
		refused := 0
		for range 4 * 65536 {
			now = now.Add(time.Millisecond)
			id, ok := s.NextUnused(now, lifetime)
			if !ok {
				if refused == 0 {
					require.GreaterOrEqual(t, len(lastUse), 65536-2048, "start %d", start)
				}
				refused++
				continue
			}
			if used, repeated := lastUse[id]; repeated {
				require.GreaterOrEqual(t, now.Sub(used), lifetime, "start %d: ID %d", start, id)
			}
			lastUse[id] = now
		}
		require.NotZero(t, refused)
		require.Len(t, lastUse, 65536)
	}
}

// A rate that stays below the limit is never refused.
func TestSequenceKeepsUpWithRate(t *testing.T) {
	s := messageid.New(atomic.NewUint32(5))
	now := time.Now()
	for i := range 3 * 65536 {
		now = now.Add(time.Second / 250)
		_, ok := s.NextUnused(now, lifetime)
		require.True(t, ok, "message %d", i)
	}
}

// Next does not hold back an ID, but counts as its use.
func TestSequenceNext(t *testing.T) {
	s := messageid.New(atomic.NewUint32(0))
	now := time.Now()
	for i := range 2 * 65536 {
		require.Equal(t, uint16((i+1)%65536), s.Next(now))
	}
	_, ok := s.NextUnused(now.Add(lifetime-time.Nanosecond), lifetime)
	require.False(t, ok)
	id, ok := s.NextUnused(now.Add(lifetime), lifetime)
	require.True(t, ok)
	require.Equal(t, uint16(1), id)
}

// Others that share the counter may take it through a whole pass, after which the
// next ID is in the group of the last one again.
func TestSequenceNoticesPassOfOthers(t *testing.T) {
	counter := atomic.NewUint32(100)
	s := messageid.New(counter)
	now := time.Now()
	_, ok := s.NextUnused(now, lifetime)
	require.True(t, ok)
	counter.Add(65535)
	_, ok = s.NextUnused(now, lifetime)
	require.False(t, ok)
	id, ok := s.NextUnused(now.Add(lifetime), lifetime)
	require.True(t, ok)
	require.Equal(t, uint16(101), id)
}

// A caller that took the time before a faster one does not make the IDs of a
// group free earlier.
func TestSequenceKeepsLaterUse(t *testing.T) {
	s := messageid.New(atomic.NewUint32(65535))
	start := time.Now()
	s.Next(start.Add(time.Minute))
	for range 65535 {
		s.Next(start)
	}
	_, ok := s.NextUnused(start.Add(time.Minute+lifetime-time.Second), lifetime)
	require.False(t, ok)
	_, ok = s.NextUnused(start.Add(time.Minute+lifetime), lifetime)
	require.True(t, ok)
}

// Without a lifetime each ID is free, also for a caller that took the time
// before the last use.
func TestSequenceWithoutLifetimeNeverRefuses(t *testing.T) {
	counter := atomic.NewUint32(100)
	s := messageid.New(counter)
	now := time.Now()
	require.Equal(t, uint16(101), s.Next(now))
	counter.Add(65535)
	require.Equal(t, uint16(101), s.Next(now.Add(-time.Millisecond)))
	require.Equal(t, uint32(65536+101), counter.Load())
}
