package pool_test

import (
	"context"
	"fmt"
	"math"
	"runtime"
	"sync"
	"testing"

	"github.com/plgd-dev/go-coap/v3/message/pool"
	"github.com/stretchr/testify/require"
)

// TestPoolKeepsReusingAfterGC runs garbage collections between releases. The
// pool must keep its messages through them and go on reusing them: a pool
// whose messages the collector could take, and that counted them against the
// limit anyway, stopped reusing messages for good.
func TestPoolKeepsReusingAfterGC(t *testing.T) {
	p := pool.New(4, 0)
	for range 100 {
		p.ReleaseMessage(p.AcquireMessage(context.Background()))
		runtime.GC()
		runtime.GC()
	}

	msg := p.AcquireMessage(context.Background())
	p.ReleaseMessage(msg)
	require.Same(t, msg, p.AcquireMessage(context.Background()))
}

func TestPoolKeepsAtMostMaxNumMessages(t *testing.T) {
	p := pool.New(4, 0)
	released := make([]*pool.Message, 0, 10)
	for range 10 {
		msg := pool.NewMessage(context.Background())
		released = append(released, msg)
		p.ReleaseMessage(msg)
	}
	require.Equal(t, 4, pool.LenOf(p))

	// The pool kept the first four and returns the last released first.
	for i := 3; i >= 0; i-- {
		require.Same(t, released[i], p.AcquireMessage(context.Background()))
	}
	for range 6 {
		msg := p.AcquireMessage(context.Background())
		for _, r := range released {
			require.NotSame(t, r, msg)
		}
	}
}

func TestPoolWithLargeLimitAllocatesLazily(t *testing.T) {
	// A large limit must not reserve room for that many messages up front.
	// Room for 1<<24 pointers would take 128 MiB, so reserving it fails the
	// check below before the larger limit could exhaust memory.
	for _, limit := range []uint32{1 << 24, math.MaxUint32} {
		ok := t.Run(fmt.Sprint(limit), func(t *testing.T) {
			var before, after runtime.MemStats
			runtime.ReadMemStats(&before)
			p := pool.New(limit, 0)
			msg := p.AcquireMessage(context.Background())
			p.ReleaseMessage(msg)
			runtime.ReadMemStats(&after)
			require.Less(t, after.TotalAlloc-before.TotalAlloc, uint64(1<<20))

			require.Equal(t, 1, pool.LenOf(p))
			require.Same(t, msg, p.AcquireMessage(context.Background()))
		})
		if !ok {
			// Do not try a larger limit that could exhaust memory.
			return
		}
	}
}

func TestPoolWithoutMessagesDoesNotReuse(t *testing.T) {
	p := pool.New(0, 0)
	msg := p.AcquireMessage(context.Background())
	p.ReleaseMessage(msg)
	require.NotSame(t, msg, p.AcquireMessage(context.Background()))
}

func TestPoolWithoutMessagesConcurrently(t *testing.T) {
	p := pool.New(0, 0)
	const goroutines, iterations = 8, 200
	acquired := make([][]*pool.Message, goroutines)
	var wg sync.WaitGroup
	for g := range goroutines {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for range iterations {
				msg := p.AcquireMessage(context.Background())
				acquired[g] = append(acquired[g], msg)
				p.ReleaseMessage(msg)
			}
		}()
	}
	wg.Wait()

	// The acquired messages are all kept alive here, so a repeated one could
	// only come from the pool.
	seen := make(map[*pool.Message]bool)
	for _, messages := range acquired {
		for _, msg := range messages {
			require.False(t, seen[msg], "a pool without messages reused one")
			seen[msg] = true
		}
	}
	require.Zero(t, pool.LenOf(p))
}

// TestPoolConcurrentOwnership acquires and releases messages from many
// goroutines and checks that no message is owned by two of them at once and
// that the pool never keeps more than its limit.
func TestPoolConcurrentOwnership(t *testing.T) {
	const maxNumMessages, goroutines, iterations = 4, 16, 2000
	p := pool.New(maxNumMessages, 0)
	var owners sync.Map
	errs := make(chan error, goroutines)
	var wg sync.WaitGroup
	for g := range goroutines {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for range iterations {
				msg := p.AcquireMessage(context.Background())
				if owner, loaded := owners.LoadOrStore(msg, g); loaded {
					errs <- fmt.Errorf("message owned by goroutines %v and %v", owner, g)
					return
				}
				msg.SetSequence(uint64(g))
				owners.Delete(msg)
				p.ReleaseMessage(msg)
				if n := pool.LenOf(p); n > maxNumMessages {
					errs <- fmt.Errorf("pool keeps %v messages", n)
					return
				}
			}
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		require.NoError(t, err)
	}
}

func TestPoolStaleReleaseIfNotHijackedKeepsReacquiredMessage(t *testing.T) {
	p := pool.New(4, 0)
	msg := p.AcquireMessage(context.Background())
	generation := msg.Generation()
	p.ReleaseMessage(msg)
	reacquired := p.AcquireMessage(context.Background())
	require.Same(t, msg, reacquired)

	// A release for the earlier acquisition must not give the message, now
	// owned again, back to the pool.
	p.ReleaseMessageIfNotHijacked(msg, generation)
	require.Zero(t, pool.LenOf(p))
	require.NotSame(t, msg, p.AcquireMessage(context.Background()))
}

// BenchmarkPoolParallelOverLimit holds more messages in each goroutine than the
// pool keeps, so that acquires find the pool empty and releases find it full.
func BenchmarkPoolParallelOverLimit(b *testing.B) {
	const held = 8
	p := pool.New(4, 2048)
	b.ReportAllocs()
	b.RunParallel(func(pb *testing.PB) {
		messages := make([]*pool.Message, held)
		for pb.Next() {
			for i := range messages {
				messages[i] = p.AcquireMessage(context.Background())
			}
			for _, msg := range messages {
				p.ReleaseMessage(msg)
			}
		}
	})
}

func BenchmarkPoolParallel(b *testing.B) {
	p := pool.New(1024, 2048)
	b.ReportAllocs()
	b.RunParallel(func(pb *testing.PB) {
		for pb.Next() {
			p.ReleaseMessage(p.AcquireMessage(context.Background()))
		}
	})
}
