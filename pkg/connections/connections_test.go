package connections

import (
	"context"
	"net"
	"sync"
	"testing"
	"time"

	"github.com/plgd-dev/go-coap/v3/pkg/sync/atomic"
	"github.com/stretchr/testify/require"
)

type testConn struct {
	remote net.Addr
	checks atomic.Int32
	closes atomic.Int32
	check  func()
}

func (c *testConn) Context() context.Context { return context.Background() }
func (c *testConn) Close() error             { c.closes.Add(1); return nil }
func (c *testConn) RemoteAddr() net.Addr     { return c.remote }
func (c *testConn) CheckExpirations(time.Time) {
	c.checks.Add(1)
	c.check()
}

func TestCheckExpirationsDoesNotWaitForSlowConnections(t *testing.T) {
	c := New()
	release := make(chan struct{})
	var releaseOnce sync.Once
	unblock := func() { releaseOnce.Do(func() { close(release) }) }
	t.Cleanup(unblock)
	slowDone := make(chan struct{})
	slowStarted := make(chan struct{})
	slow := &testConn{
		remote: &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 1},
		check: func() {
			close(slowStarted)
			defer close(slowDone)
			<-release
		},
	}
	c.Store(slow)

	checked := make(chan struct{}, 2)
	fast := &testConn{
		remote: &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 2},
		check:  func() { checked <- struct{}{} },
	}
	c.Store(fast)
	fastValue, ok := c.data.Load(fast)
	require.True(t, ok)
	fastMonitor := fastValue.(*monitored)

	for i := range 2 {
		returned := make(chan struct{})
		go func() {
			c.CheckExpirations(time.Now())
			close(returned)
		}()

		for _, done := range []<-chan struct{}{returned, checked} {
			select {
			case <-done:
			case <-time.After(time.Second):
				t.Fatal("expiration check blocked on another connection")
			}
		}
		require.Eventually(t, func() bool {
			return !fastMonitor.checking.Load()
		}, time.Second, time.Millisecond, "responsive connection check did not finish")
		if i == 0 {
			select {
			case <-slowStarted:
			case <-time.After(time.Second):
				t.Fatal("slow expiration check did not start")
			}
		}
	}

	require.EqualValues(t, 1, slow.checks.Load(), "a pending check must not be started again")

	unblock()
	select {
	case <-slowDone:
	case <-time.After(time.Second):
		t.Fatal("slow expiration check did not finish")
	}
}

func TestConnectionsWithSameRemoteAddressAreTrackedIndependently(t *testing.T) {
	c := New()
	addr := &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 5683}
	firstChecked := make(chan struct{}, 2)
	secondChecked := make(chan struct{}, 2)
	first := &testConn{
		remote: addr,
		check:  func() { firstChecked <- struct{}{} },
	}
	second := &testConn{
		remote: addr,
		check:  func() { secondChecked <- struct{}{} },
	}
	waitChecked := func(ch <-chan struct{}, msg string) {
		t.Helper()
		select {
		case <-ch:
		case <-time.After(time.Second):
			t.Fatal(msg)
		}
	}

	// The peer reconnects from the same address while the previous connection
	// is still being torn down: both must stay tracked.
	c.Store(first)
	c.Store(second)
	require.Equal(t, 2, c.length())
	c.CheckExpirations(time.Now())
	waitChecked(firstChecked, "previous connection is no longer monitored")
	waitChecked(secondChecked, "reconnected connection is not monitored")
	c.Close()
	require.EqualValues(t, 1, first.closes.Load())
	require.EqualValues(t, 1, second.closes.Load())

	// The deferred Delete of the previous connection must not remove its
	// successor.
	c.Delete(first)
	require.Equal(t, 1, c.length())
	c.CheckExpirations(time.Now())
	waitChecked(secondChecked, "deleting one connection removed another connection with the same remote address")
	require.EqualValues(t, 1, first.checks.Load())

	c.Delete(second)
	require.Zero(t, c.length())
}
