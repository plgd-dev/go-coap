package connctx

import (
	"context"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/require"
)

type testKey int

func TestValuesSetReplacesValue(t *testing.T) {
	type parentKey struct{}
	base, cancel := context.WithCancel(context.WithValue(context.Background(), parentKey{}, "parent"))
	var ctx atomic.Pointer[context.Context]
	ctx.Store(&base)
	var v Values

	v.Set(&ctx, testKey(-1), "kept")
	for i := range 1000 {
		v.Set(&ctx, testKey(0), i)
	}
	require.Equal(t, 999, (*ctx.Load()).Value(testKey(0)))
	require.Equal(t, "kept", (*ctx.Load()).Value(testKey(-1)))
	require.Equal(t, "parent", (*ctx.Load()).Value(parentKey{}))
	require.Len(t, v.values, 2)

	var wg sync.WaitGroup
	for i := 1; i <= 100; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			v.Set(&ctx, testKey(i), i)
		}(i)
	}
	wg.Wait()
	for i := 1; i <= 100; i++ {
		require.Equal(t, i, (*ctx.Load()).Value(testKey(i)))
	}

	cancel()
	require.Error(t, (*ctx.Load()).Err())
}
