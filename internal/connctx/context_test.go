package connctx

import (
	"context"
	"fmt"
	"runtime"
	"strconv"
	"sync"
	"testing"
	"time"
	"weak"

	"github.com/stretchr/testify/require"
)

type testKey int

type parentKey struct{}

func TestSetReplacesValue(t *testing.T) {
	base, cancel := context.WithCancel(context.WithValue(context.Background(), parentKey{}, "parent"))
	c := New(base)
	before := c.Context()
	require.Equal(t, base, before.(*withoutMessageValues).parentCtx())

	c.Set(testKey(-1), "kept")
	for i := range 1000 {
		c.Set(testKey(0), i)
	}
	ctx := c.Context()
	require.Equal(t, 999, ctx.Value(testKey(0)))
	require.Equal(t, "kept", ctx.Value(testKey(-1)))
	require.Equal(t, "parent", ctx.Value(parentKey{}))
	require.Nil(t, ctx.Value(testKey(1)))

	// The context is a single layer of values directly on top of the parent.
	vc, ok := ctx.(*valuesCtx)
	require.True(t, ok)
	require.Equal(t, before, vc.parentCtx())
	require.Len(t, vc.values, 2)

	child, cancelChild := context.WithCancel(ctx)
	defer cancelChild()
	cancel()
	require.Error(t, before.Err())
	require.ErrorIs(t, ctx.Err(), context.Canceled)
	<-ctx.Done()
	<-child.Done()
	require.ErrorIs(t, child.Err(), context.Canceled)
}

func TestSetKeepsParentDeadline(t *testing.T) {
	deadline := time.Now().Add(time.Hour)
	base, cancel := context.WithDeadline(context.Background(), deadline)
	defer cancel()
	c := New(base)
	c.Set(testKey(0), 0)
	got, ok := c.Context().Deadline()
	require.True(t, ok)
	require.Equal(t, deadline, got)
}

func TestSetReleasesReplacedValue(t *testing.T) {
	c := New(context.Background())
	ref := setReplaceable(c)
	require.NotNil(t, c.Context().Value(testKey(0)))
	for i := range 100 {
		c.Set(testKey(0), i)
	}
	require.Eventually(t, func() bool {
		runtime.GC()
		return ref.Value() == nil
	}, 5*time.Second, 10*time.Millisecond)
	require.Equal(t, 99, c.Context().Value(testKey(0)))
}

// setReplaceable stores a fresh value under testKey(0) and returns a weak
// reference to it, so that only c keeps the value alive.
func setReplaceable(c *Context) weak.Pointer[[1024]byte] {
	v := new([1024]byte)
	c.Set(testKey(0), v)
	return weak.Make(v)
}

func TestSetConcurrent(t *testing.T) {
	base, cancel := context.WithCancel(context.WithValue(context.Background(), parentKey{}, "parent"))
	defer cancel()
	c := New(base)
	const setters = 50
	var wg sync.WaitGroup
	stop := make(chan struct{})
	var readers sync.WaitGroup
	for range 4 {
		readers.Add(1)
		go func() {
			defer readers.Done()
			for {
				select {
				case <-stop:
					return
				default:
				}
				ctx := c.Context()
				if ctx.Value(parentKey{}) != "parent" {
					panic("parent value lost")
				}
				_ = ctx.Value(testKey(0))
				_ = ctx.Err()
			}
		}()
	}
	for i := 1; i <= setters; i++ {
		wg.Add(2)
		go func(i int) {
			defer wg.Done()
			c.Set(testKey(i), i)
		}(i)
		go func(i int) {
			defer wg.Done()
			c.Set(testKey(0), i)
		}(i)
	}
	wg.Wait()
	close(stop)
	readers.Wait()
	ctx := c.Context()
	for i := 1; i <= setters; i++ {
		require.Equal(t, i, ctx.Value(testKey(i)))
	}
	require.NotNil(t, ctx.Value(testKey(0)))
	require.Len(t, ctx.(*valuesCtx).values, setters+1)
}

func TestSetPanics(t *testing.T) {
	c := New(context.WithValue(context.Background(), parentKey{}, "parent"))
	c.Set(testKey(0), 0)
	require.PanicsWithValue(t, "nil key", func() { c.Set(nil, 1) })
	require.PanicsWithValue(t, "key is not comparable", func() { c.Set([]int{1}, 1) })
	type anyKey struct{ v interface{} }
	require.PanicsWithValue(t, "key is not comparable", func() { c.Set(anyKey{v: []int{1}}, 1) })
	require.PanicsWithValue(t, "cannot create context from nil parent", func() {
		//nolint:staticcheck // SA1012: checks the nil parent panic
		New(nil)
	})

	// A panic leaves the stored values intact and Set usable.
	c.Set(testKey(1), 1)
	ctx := c.Context()
	require.Equal(t, 0, ctx.Value(testKey(0)))
	require.Equal(t, 1, ctx.Value(testKey(1)))
	// A key of a non-comparable type is passed to the parent, as with
	// context.WithValue.
	require.Nil(t, ctx.Value([]int{1}))
	require.Nil(t, ctx.Value(nil))
	// A key of a comparable type whose value cannot be compared is passed to
	// the parent too, as no stored key has its type.
	require.Nil(t, ctx.Value(anyKey{v: []int{1}}))
	c.Set(anyKey{v: 1}, 2)
	require.Equal(t, 2, c.Context().Value(anyKey{v: 1}))
	require.Nil(t, c.Context().Value(anyKey{v: 2}))
}

func TestNilContext(t *testing.T) {
	var c *Context
	require.Nil(t, c.Context())
}

func TestString(t *testing.T) {
	c := New(context.Background())
	c.Set(testKey(0), 0)
	require.Equal(t, "context.Background.WithConnValues", fmt.Sprint(c.Context()))
	type plain struct{ context.Context }
	c = New(plain{context.Background()})
	c.Set(testKey(0), 0)
	require.Equal(t, "connctx.plain.WithConnValues", fmt.Sprint(c.Context()))
}

func BenchmarkSetSameKey(b *testing.B) {
	c := New(context.Background())
	b.ReportAllocs()
	for i := 0; b.Loop(); i++ {
		c.Set(testKey(0), i)
	}
}

func BenchmarkSetDistinctKeys(b *testing.B) {
	for _, n := range []int{10, 100, 1000} {
		b.Run(strconv.Itoa(n), func(b *testing.B) {
			b.ReportAllocs()
			for b.Loop() {
				c := New(context.Background())
				for k := range n {
					c.Set(testKey(k), k)
				}
			}
		})
	}
}

func BenchmarkValue(b *testing.B) {
	c := New(context.WithValue(context.Background(), parentKey{}, "parent"))
	for k := range 100 {
		c.Set(testKey(k), k)
	}
	ctx := c.Context()
	b.ReportAllocs()
	for b.Loop() {
		_ = ctx.Value(testKey(50))
		_ = ctx.Value(parentKey{})
	}
}

// A connection may be created with the context of a message.
func TestNewHidesMessageValuesOfParent(t *testing.T) {
	type messageKey struct{ MessageKey }
	base := context.WithValue(context.Background(), parentKey{}, "parent")
	c := New(context.WithValue(base, messageKey{}, "other message"))
	require.Nil(t, c.Context().Value(messageKey{}))
	require.Equal(t, "parent", c.Context().Value(parentKey{}))

	c.Set(testKey(0), 0)
	require.Nil(t, c.Context().Value(messageKey{}))
	require.Equal(t, "parent", c.Context().Value(parentKey{}))
	require.Equal(t, c.Context(), WithoutMessageValues(c.Context()))

	// What a message of the connection sets for itself is still found.
	require.Equal(t, "own", context.WithValue(c.Context(), messageKey{}, "own").Value(messageKey{}))
}

func TestWithoutMessageValuesOfNil(t *testing.T) {
	var c *Context
	require.Nil(t, WithoutMessageValues(c.Context()))
}
