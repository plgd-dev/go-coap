package protectedtokens

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestRecords(t *testing.T) {
	now := time.Now()
	r := New[int](2, time.Minute)
	state, _ := r.Get("a", now)
	require.Equal(t, Unknown, state)

	r.SetPending("a", 1, now)
	state, binding := r.Get("a", now)
	require.Equal(t, Pending, state)
	require.Equal(t, 1, binding)

	r.SetEnded("a", now)
	state, _ = r.Get("a", now)
	require.Equal(t, Ended, state)

	// Pending records do not push out Ended ones, and the oldest record of
	// a state is dropped when the records of that state are full.
	r.SetPending("b", 2, now.Add(time.Second))
	r.SetPending("c", 3, now.Add(2*time.Second))
	require.Equal(t, 3, r.Len())
	state, _ = r.Get("a", now)
	require.Equal(t, Ended, state)
	r.Remove("a")

	// A record expires after its lifetime.
	state, _ = r.Get("b", now.Add(time.Second+time.Minute))
	require.Equal(t, Unknown, state)
	r.Expire(now.Add(2*time.Second + time.Minute))
	require.Zero(t, r.Len())

	r.SetPending("d", 4, now)
	r.Remove("d")
	require.Zero(t, r.Len())
}

// Answered requests must push out neither a request that still waits for its
// separate response nor an observation that ended.
func TestRecordsAnsweredDoNotEvictOtherStates(t *testing.T) {
	now := time.Now()
	r := New[int](2, time.Minute)
	r.SetPending("waiting", 1, now)
	r.SetEnded("ended", now)
	r.SetPlaintextPending("plain", now)
	for _, token := range []string{"a", "b", "c", "d"} {
		r.SetAnswered(token, now)
	}
	state, binding := r.Get("waiting", now)
	require.Equal(t, Pending, state)
	require.Equal(t, 1, binding)
	state, _ = r.Get("ended", now)
	require.Equal(t, Ended, state)
	state, _ = r.Get("plain", now)
	require.Equal(t, PlaintextPending, state)
	state, _ = r.Get("a", now)
	require.Equal(t, Unknown, state)
	state, _ = r.Get("d", now)
	require.Equal(t, Answered, state)
	require.True(t, state.Refused())
	require.False(t, Pending.Refused())
	require.False(t, PlaintextPending.Refused())
}
