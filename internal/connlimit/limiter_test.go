package connlimit

import (
	"context"
	"io"
	"net"
	"sync"
	"testing"
	"time"

	coapNet "github.com/plgd-dev/go-coap/v3/net"
	"github.com/stretchr/testify/require"
)

func TestLimiter(t *testing.T) {
	l := New(2, nil)
	now := time.Now()
	full, _, _ := l.full(now)
	require.False(t, full)
	for range 2 {
		ok, _ := l.acquire(now)
		require.True(t, ok)
	}
	full, report, _ := l.full(now)
	require.True(t, full)
	require.True(t, report)
	ok, report := l.acquire(now.Add(time.Second))
	require.False(t, ok)
	require.False(t, report, "refusals are reported at most once a minute")
	ok, report = l.acquire(now.Add(time.Minute))
	require.False(t, ok)
	require.True(t, report)

	l.Release()
	full, _, _ = l.full(now)
	require.False(t, full)
	ok, _ = l.acquire(now)
	require.True(t, ok)
}

func TestLimiterZeroDisablesLimit(t *testing.T) {
	l := New(0, nil)
	for range 10 {
		ok, _ := l.acquire(time.Now())
		require.True(t, ok)
	}
	full, _, _ := l.full(time.Now())
	require.False(t, full)
	require.True(t, l.WaitFree(context.Background()))
}

type reports struct {
	mu   sync.Mutex
	errs []error
}

func (r *reports) add(err error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.errs = append(r.errs, err)
}

func (r *reports) get() []error {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]error(nil), r.errs...)
}

// While the server is full, WaitFree blocks, reporting it once, and returns as
// soon as a slot is freed, or false when its context ends.
func TestLimiterWaitFree(t *testing.T) {
	var reported reports
	l := New(1, reported.add)
	first, firstPeer := net.Pipe()
	defer firstPeer.Close()
	require.True(t, l.WaitFree(context.Background()))
	require.True(t, l.Acquire(first))

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	require.False(t, l.WaitFree(ctx))

	freed := make(chan bool, 1)
	go func() { freed <- l.WaitFree(context.Background()) }()
	select {
	case <-freed:
		t.Fatal("WaitFree returned while the server was full")
	case <-time.After(20 * time.Millisecond):
	}
	l.Release()
	select {
	case ok := <-freed:
		require.True(t, ok)
	case <-time.After(5 * time.Second):
		t.Fatal("WaitFree did not return once a slot was freed")
	}
	errs := reported.get()
	require.Len(t, errs, 1, "that the server is full is reported at most once a minute")
	require.ErrorIs(t, errs[0], coapNet.ErrMaxConnectionsReached)
}

// Acquire closes and reports a connection that finds no slot free.
func TestLimiterAcquireClosesRefusedConnection(t *testing.T) {
	var reported reports
	l := New(1, reported.add)
	first, firstPeer := net.Pipe()
	defer firstPeer.Close()
	require.True(t, l.Acquire(first))

	conn, peer := net.Pipe()
	defer peer.Close()
	require.False(t, l.Acquire(conn))
	_, err := peer.Read(make([]byte, 1))
	require.ErrorIs(t, err, io.EOF, "the refused connection was not closed")
	errs := reported.get()
	require.Len(t, errs, 1)
	require.ErrorIs(t, errs[0], coapNet.ErrMaxConnectionsReached)

	l.Release()
	second, secondPeer := net.Pipe()
	defer secondPeer.Close()
	require.True(t, l.Acquire(second))
}
