package client

import (
	"context"
	"sync"
	"testing"

	"github.com/plgd-dev/go-coap/v3/message/pool"
	"github.com/stretchr/testify/require"
)

type testContextKey int

func TestSessionSetContextValueReplacesValue(t *testing.T) {
	s := NewSession(context.Background(), nil, 1024, nil, true, false, nil, nil, 16, pool.New(0, 0))

	s.SetContextValue(testContextKey(-1), "kept")
	for i := range 1000 {
		s.SetContextValue(testContextKey(0), i)
	}
	require.Equal(t, 999, s.Context().Value(testContextKey(0)))
	require.Equal(t, "kept", s.Context().Value(testContextKey(-1)))

	var wg sync.WaitGroup
	for i := 1; i <= 100; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			s.SetContextValue(testContextKey(i), i)
		}(i)
	}
	wg.Wait()
	for i := 1; i <= 100; i++ {
		require.Equal(t, i, s.Context().Value(testContextKey(i)))
	}

	ctx := s.Context()
	require.NoError(t, s.Close())
	require.Error(t, ctx.Err())
}
