package client

import (
	"context"
	"sync"
	"testing"

	"github.com/plgd-dev/go-coap/v3/message/pool"
	"github.com/stretchr/testify/require"
)

type (
	testContextKey   int
	testServerCtxKey struct{}
)

func TestSessionSetContextValueReplacesValue(t *testing.T) {
	serverCtx := context.WithValue(context.Background(), testServerCtxKey{}, "server")
	s := NewSession(serverCtx, nil, 1024, nil, true, false, nil, nil, 16, pool.New(0, 0))
	before := s.Context()

	s.SetContextValue(testContextKey(-1), "kept")
	for i := range 1000 {
		s.SetContextValue(testContextKey(0), i)
	}
	require.Equal(t, 999, s.Context().Value(testContextKey(0)))
	require.Equal(t, "kept", s.Context().Value(testContextKey(-1)))
	require.Equal(t, "server", s.Context().Value(testServerCtxKey{}))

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
				ctx := s.Context()
				if ctx.Value(testServerCtxKey{}) != "server" || ctx.Value(testContextKey(-1)) != "kept" {
					panic("context value lost")
				}
				_ = ctx.Value(testContextKey(0))
			}
		}()
	}
	var wg sync.WaitGroup
	for i := 1; i <= 100; i++ {
		wg.Add(2)
		go func(i int) {
			defer wg.Done()
			s.SetContextValue(testContextKey(i), i)
		}(i)
		go func(i int) {
			defer wg.Done()
			s.SetContextValue(testContextKey(0), i)
		}(i)
	}
	wg.Wait()
	close(stop)
	readers.Wait()
	for i := 1; i <= 100; i++ {
		require.Equal(t, i, s.Context().Value(testContextKey(i)))
	}
	require.NotNil(t, s.Context().Value(testContextKey(0)))

	after := s.Context()
	require.NoError(t, before.Err())
	require.NoError(t, s.Close())
	require.Error(t, before.Err())
	require.Error(t, after.Err())
	s.SetContextValue(testContextKey(0), "closed")
	require.Error(t, s.Context().Err())
	require.Equal(t, "server", s.Context().Value(testServerCtxKey{}))
}
