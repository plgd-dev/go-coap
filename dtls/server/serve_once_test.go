package server

import (
	"context"
	"net"
	"sync"
	"testing"
	"time"

	coapNet "github.com/plgd-dev/go-coap/v3/net"
	"github.com/stretchr/testify/require"
)

// blockingListener accepts nothing until its context ends or it is closed.
type blockingListener struct {
	closeOnce sync.Once
	closed    chan struct{}
}

func newBlockingListener() *blockingListener {
	return &blockingListener{closed: make(chan struct{})}
}

func (l *blockingListener) Close() error {
	l.closeOnce.Do(func() { close(l.closed) })
	return nil
}

func (l *blockingListener) AcceptWithContext(ctx context.Context) (net.Conn, error) {
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case <-l.closed:
		return nil, coapNet.ErrListenerIsClosed
	}
}

// A server serves once: a second Serve, whether the first one still runs or
// has returned, and a Serve after Stop return ErrServerClosed.
func TestServerServesOnce(t *testing.T) {
	serve := func(t *testing.T, s *Server, l Listener) <-chan error {
		t.Helper()
		served := make(chan error, 1)
		go func() { served <- s.Serve(l) }()
		require.Eventually(t, func() bool {
			s.listenMutex.Lock()
			defer s.listenMutex.Unlock()
			return s.served
		}, time.Second, time.Millisecond)
		return served
	}
	t.Run("second Serve while serving", func(t *testing.T) {
		s := New()
		served := serve(t, s, newBlockingListener())
		require.ErrorIs(t, s.Serve(newBlockingListener()), ErrServerClosed)
		// The refused Serve must leave the running one untouched.
		require.NoError(t, s.ctx.Err())
		s.listenMutex.Lock()
		require.NotNil(t, s.listen)
		s.listenMutex.Unlock()
		select {
		case err := <-served:
			t.Fatalf("the running Serve returned %v", err)
		default:
		}
		s.Stop()
		require.NoError(t, <-served)
	})
	t.Run("Serve after Serve returned", func(t *testing.T) {
		s := New()
		l := newBlockingListener()
		served := serve(t, s, l)
		require.NoError(t, l.Close())
		require.NoError(t, <-served)
		require.ErrorIs(t, s.Serve(newBlockingListener()), ErrServerClosed)
	})
	t.Run("Serve after Stop", func(t *testing.T) {
		s := New()
		s.Stop()
		require.ErrorIs(t, s.Serve(newBlockingListener()), ErrServerClosed)
	})
}
