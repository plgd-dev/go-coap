package client

import (
	"bytes"
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/plgd-dev/go-coap/v3/message/codes"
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

type countingInactivityMonitor struct {
	notified int
}

func (m *countingInactivityMonitor) Notify() { m.notified++ }

func (m *countingInactivityMonitor) CheckInactivity(time.Time, *Conn) {}

// TestEmptyMessageIsIgnoredAfterRequestMonitor checks that an Empty message,
// which is never dispatched (RFC 8323 §3.4), counts as activity only when the
// request monitor accepts it: a dropped one does not keep the connection alive,
// and a monitor error ends receive processing.
func TestEmptyMessageIsIgnoredAfterRequestMonitor(t *testing.T) {
	monitorErr := errors.New("monitor refused")
	for _, tt := range []struct {
		name         string
		drop         bool
		err          error
		wantNotified int
	}{
		{name: "accepted", wantNotified: 1},
		{name: "dropped", drop: true},
		{name: "error", err: monitorErr},
	} {
		t.Run(tt.name, func(t *testing.T) {
			inactivity := &countingInactivityMonitor{}
			var monitored int
			s := &Session{
				inactivityMonitor: inactivity,
				requestMonitor: func(*Conn, *pool.Message) (bool, error) {
					monitored++
					return tt.drop, tt.err
				},
				errors: func(error) {},
			}
			req := pool.NewMessage(context.Background())
			req.SetCode(codes.Empty)
			req.SetBody(bytes.NewReader([]byte("payload")))
			handled, err := s.handleReceivedRequest(&Conn{}, req, 0)
			require.Equal(t, 1, monitored)
			if tt.err != nil {
				require.ErrorIs(t, err, monitorErr)
				require.False(t, handled)
			} else {
				require.NoError(t, err)
				require.True(t, handled)
			}
			require.Equal(t, tt.wantNotified, inactivity.notified)
		})
	}
}
