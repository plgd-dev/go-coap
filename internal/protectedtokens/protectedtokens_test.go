package protectedtokens

import (
	"sync"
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

	r.SetAnswered("a", 4, now)
	state, binding = r.Get("a", now)
	require.Equal(t, Answered, state)
	require.Equal(t, 4, binding, "an answered record keeps its binding")

	r.SetEnded("a", 5, now)
	state, binding = r.Get("a", now)
	require.Equal(t, Ended, state)
	require.Equal(t, 5, binding, "an ended record keeps its binding")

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
	r.SetEnded("ended", 0, now)
	r.SetPlaintextPending("plain", now)
	for _, token := range []string{"a", "b", "c", "d"} {
		r.SetAnswered(token, 0, now)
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

// A record is restored only by the one who changed it: a record set again in
// the same state, as for a later request with the token, is a change.
func TestRecordsSnapshotRestore(t *testing.T) {
	now := time.Now()
	r := New[int](4, time.Minute)
	r.SetPending("a", 1, now)
	before := r.Snapshot("a", now)
	r.SetAnswered("a", 0, now.Add(time.Second))
	after := r.Snapshot("a", now.Add(time.Second))
	require.True(t, r.Unchanged("a", after, now.Add(time.Second)))
	require.False(t, r.Unchanged("a", before, now.Add(time.Second)))

	r.SetPending("a", 2, now.Add(2*time.Second))
	r.SetAnswered("a", 0, now.Add(2*time.Second))
	require.False(t, r.Unchanged("a", after, now.Add(2*time.Second)))

	r.Restore("a", before, now.Add(3*time.Second))
	state, binding := r.Get("a", now.Add(3*time.Second))
	require.Equal(t, Pending, state)
	require.Equal(t, 1, binding)
	// It keeps its expiry, and expires in order before a later record.
	r.SetPending("b", 3, now.Add(4*time.Second))
	r.Expire(now.Add(time.Minute))
	state, _ = r.Get("a", now)
	require.Equal(t, Unknown, state)
	state, _ = r.Get("b", now)
	require.Equal(t, Pending, state)

	// Restoring a record that was not held forgets the token; one that has
	// expired is not put back, and the record is left as it is.
	require.True(t, r.Restore("b", r.Snapshot("none", now), now))
	require.Zero(t, r.Len())
	r.SetPending("c", 4, now)
	expired := r.Snapshot("c", now)
	r.SetAnswered("c", 0, now.Add(time.Second))
	require.False(t, r.Restore("c", expired, now.Add(time.Minute)))
	state, _ = r.Get("c", now.Add(time.Minute))
	require.Equal(t, Answered, state)
}

// Restoring a record does not push out that of another token: when its place
// was taken meanwhile, it is not put back.
func TestRecordsRestoreWhenFull(t *testing.T) {
	now := time.Now()
	for _, test := range []struct {
		name string
		// others is the number of tokens that take a place meanwhile, set at.
		others int
		at     time.Time
		// again sets the token again in its state.
		again bool
		want  bool
	}{
		{name: "place left", others: 1, at: now, want: true},
		{name: "full", others: 2, at: now},
		{name: "full of expired records", others: 2, at: now.Add(-time.Minute), want: true},
		{name: "full with the token", others: 1, at: now, again: true, want: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			r := New[int](2, time.Minute)
			r.SetPending("a", 1, now)
			before := r.Snapshot("a", now)
			r.SetAnswered("a", 0, now)
			others := []string{"b", "c"}[:test.others]
			for _, token := range others {
				r.SetPending(token, 2, test.at)
			}
			if test.again {
				r.SetPending("a", 3, now)
			}
			require.Equal(t, test.want, r.Restore("a", before, now))
			state, binding := r.Get("a", now)
			if test.want {
				require.Equal(t, Pending, state)
				require.Equal(t, 1, binding)
			} else {
				require.Equal(t, Answered, state)
			}
			for _, token := range others {
				state, _ = r.Get(token, now)
				require.Equal(t, test.at.Equal(now), state == Pending)
			}
		})
	}
}

type testExchange struct {
	notSent int
}

func (e *testExchange) ResponseNotSent() { e.notSent++ }

// The answer of a response that was certainly not sent is undone only while
// the token is as the answer left it, no other response was protected for its
// exchange and something still protects a later response with the token.
func TestAnswerUndo(t *testing.T) {
	const token = "t"
	same := func(a, b int) bool { return a == b }
	for _, test := range []struct {
		name string
		// set is the record and observation of the token before the answer.
		set func(r *Records[int], observations map[string]int, now time.Time)
		// answer is what the response changes.
		answer func(r *Records[int], observations map[string]int)
		// meanwhile changes things after the answer and before the response
		// is known to be not sent.
		meanwhile func(r *Records[int], observations map[string]int, exchange *testExchange)
		// wait is how long the response is known to be not sent after the
		// answer.
		wait         time.Duration
		undone       bool
		wantState    State
		wantObserved int
	}{
		{
			name:      "answer undone",
			set:       func(r *Records[int], _ map[string]int, now time.Time) { r.SetPending(token, 1, now) },
			answer:    func(r *Records[int], _ map[string]int) { r.SetAnswered(token, 0, time.Now()) },
			undone:    true,
			wantState: Pending,
		},
		{
			name: "registration undone",
			set:  func(r *Records[int], _ map[string]int, now time.Time) { r.SetPending(token, 1, now) },
			answer: func(r *Records[int], observations map[string]int) {
				r.Remove(token)
				observations[token] = 1
			},
			undone:    true,
			wantState: Pending,
		},
		{
			name: "final notification undone",
			set:  func(_ *Records[int], observations map[string]int, _ time.Time) { observations[token] = 1 },
			answer: func(r *Records[int], observations map[string]int) {
				delete(observations, token)
				r.SetEnded(token, 0, time.Now())
			},
			undone:       true,
			wantState:    Unknown,
			wantObserved: 1,
		},
		{
			// A notification let through for the observation stores it
			// anew.
			name: "notification let through meanwhile",
			set:  func(r *Records[int], _ map[string]int, now time.Time) { r.SetPending(token, 1, now) },
			answer: func(r *Records[int], observations map[string]int) {
				r.Remove(token)
				observations[token] = 1
			},
			meanwhile:    func(_ *Records[int], observations map[string]int, _ *testExchange) { observations[token] = 3 },
			wantState:    Unknown,
			wantObserved: 3,
		},
		{
			name:   "token reused meanwhile",
			set:    func(r *Records[int], _ map[string]int, now time.Time) { r.SetPending(token, 1, now) },
			answer: func(r *Records[int], _ map[string]int) { r.SetAnswered(token, 0, time.Now()) },
			meanwhile: func(r *Records[int], _ map[string]int, _ *testExchange) {
				r.SetPending(token, 2, time.Now())
				r.SetAnswered(token, 0, time.Now())
			},
			wantState: Answered,
		},
		{
			name:   "observation registered meanwhile",
			set:    func(r *Records[int], _ map[string]int, now time.Time) { r.SetPending(token, 1, now) },
			answer: func(r *Records[int], _ map[string]int) { r.SetAnswered(token, 0, time.Now()) },
			meanwhile: func(_ *Records[int], observations map[string]int, _ *testExchange) {
				observations[token] = 2
			},
			wantState:    Answered,
			wantObserved: 2,
		},
		{
			name: "observation replaced meanwhile",
			set:  func(r *Records[int], _ map[string]int, now time.Time) { r.SetPending(token, 1, now) },
			answer: func(r *Records[int], observations map[string]int) {
				r.Remove(token)
				observations[token] = 1
			},
			meanwhile: func(_ *Records[int], observations map[string]int, _ *testExchange) {
				observations[token] = 2
			},
			wantState:    Unknown,
			wantObserved: 2,
		},
		{
			name: "record of the request expired meanwhile",
			// It expires 100ms after now, its answer a lifetime after the
			// answer.
			set: func(r *Records[int], _ map[string]int, now time.Time) {
				r.SetPending(token, 1, now.Add(-4900*time.Millisecond))
			},
			answer:    func(r *Records[int], _ map[string]int) { r.SetAnswered(token, 0, time.Now()) },
			wait:      300 * time.Millisecond,
			wantState: Answered,
		},
		{
			name:   "place of the record taken meanwhile",
			set:    func(r *Records[int], _ map[string]int, now time.Time) { r.SetPending(token, 1, now) },
			answer: func(r *Records[int], _ map[string]int) { r.SetAnswered(token, 0, time.Now()) },
			meanwhile: func(r *Records[int], _ map[string]int, _ *testExchange) {
				for _, other := range []string{"a", "b", "c", "d"} {
					r.SetPending(other, 2, time.Now())
				}
			},
			wantState: Answered,
		},
		{
			name: "final notification undone, record of an answered request expired meanwhile",
			set: func(r *Records[int], observations map[string]int, now time.Time) {
				r.SetAnswered(token, 1, now.Add(-4900*time.Millisecond))
				observations[token] = 1
			},
			answer: func(r *Records[int], observations map[string]int) {
				delete(observations, token)
				r.SetEnded(token, 0, time.Now())
			},
			wait:         300 * time.Millisecond,
			undone:       true,
			wantState:    Unknown,
			wantObserved: 1,
		},
		{
			name: "final notification, record of a waiting request expired meanwhile",
			set: func(r *Records[int], observations map[string]int, now time.Time) {
				r.SetPending(token, 1, now.Add(-4900*time.Millisecond))
				observations[token] = 1
			},
			answer: func(r *Records[int], observations map[string]int) {
				delete(observations, token)
				r.SetEnded(token, 0, time.Now())
			},
			wait:      300 * time.Millisecond,
			wantState: Ended,
		},
		{
			// Nothing would tell a later request with the token, whose
			// record is gone again.
			name:      "no record nor observation after",
			set:       func(r *Records[int], _ map[string]int, now time.Time) { r.SetPending(token, 1, now) },
			answer:    func(r *Records[int], _ map[string]int) { r.Remove(token) },
			wantState: Unknown,
		},
		{
			name:      "no record nor observation before",
			set:       func(*Records[int], map[string]int, time.Time) {},
			answer:    func(r *Records[int], _ map[string]int) { r.SetAnswered(token, 0, time.Now()) },
			wantState: Answered,
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			var mu sync.Mutex
			r := New[int](4, 5*time.Second)
			observations := map[string]int{}
			exchange := &testExchange{}
			now := time.Now()
			test.set(r, observations, now)
			mu.Lock()
			notSent := Answer(&mu, r, observations, token, exchange, same, func() { test.answer(r, observations) })
			if test.meanwhile != nil {
				test.meanwhile(r, observations, exchange)
			}
			mu.Unlock()
			time.Sleep(test.wait)
			require.Equal(t, test.undone, notSent())
			mu.Lock()
			defer mu.Unlock()
			state, _ := r.Get(token, time.Now())
			require.Equal(t, test.wantState, state)
			require.Equal(t, test.wantObserved, observations[token])
			want := 0
			if test.undone {
				want = 1
			}
			require.Equal(t, want, exchange.notSent, "the exchange is released only when the answer is undone")
		})
	}
}

func TestRecordsUpdate(t *testing.T) {
	now := time.Now()
	r := New[int](2, time.Minute)
	r.Update("a", func(binding *int) { *binding = 1 })
	require.Zero(t, r.Len())
	r.SetAnswered("a", 1, now)
	r.SetAnswered("b", 1, now.Add(time.Second))
	snapshot := r.Snapshot("a", now)
	r.Update("a", func(binding *int) { *binding = 2 })
	state, binding := r.Get("a", now)
	require.Equal(t, Answered, state)
	require.Equal(t, 2, binding)
	require.False(t, r.Unchanged("a", snapshot, now))
	state, _ = r.Get("a", now.Add(time.Minute))
	require.Equal(t, Unknown, state, "its expiry stays")
}
