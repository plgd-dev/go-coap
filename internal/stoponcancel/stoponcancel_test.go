package stoponcancel_test

import (
	"context"
	"sync/atomic"
	"testing"
	"time"

	"github.com/plgd-dev/go-coap/v3/internal/stoponcancel"
	"github.com/stretchr/testify/require"
)

func TestStartStopsOnCancel(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	stopped := make(chan struct{})
	release := stoponcancel.Start(ctx, func() { close(stopped) })
	cancel()
	select {
	case <-stopped:
	case <-time.After(5 * time.Second):
		t.Fatal("stop was not called")
	}
	release()
}

func TestStartReleaseBeforeCancel(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	var called atomic.Bool
	release := stoponcancel.Start(ctx, func() { called.Store(true) })
	release()
	cancel()
	time.Sleep(20 * time.Millisecond)
	require.False(t, called.Load())
}

// release waits for a stop that has started.
func TestStartReleaseWaitsForStop(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	started := make(chan struct{})
	unblock := make(chan struct{})
	var done atomic.Bool
	release := stoponcancel.Start(ctx, func() {
		close(started)
		<-unblock
		done.Store(true)
	})
	cancel()
	<-started
	released := make(chan struct{})
	go func() {
		release()
		close(released)
	}()
	select {
	case <-released:
		t.Fatal("release returned while stop was running")
	case <-time.After(20 * time.Millisecond):
	}
	close(unblock)
	<-released
	require.True(t, done.Load())
}

// A context cancelled before Start makes it call stop, and release waits for
// that stop.
func TestStartAlreadyCancelled(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	started := make(chan struct{})
	unblock := make(chan struct{})
	var done atomic.Bool
	release := stoponcancel.Start(ctx, func() {
		close(started)
		<-unblock
		done.Store(true)
	})
	select {
	case <-started:
	case <-time.After(5 * time.Second):
		t.Fatal("stop was not called")
	}
	released := make(chan struct{})
	go func() {
		release()
		close(released)
	}()
	select {
	case <-released:
		t.Fatal("release returned while stop was running")
	case <-time.After(20 * time.Millisecond):
	}
	close(unblock)
	<-released
	require.True(t, done.Load())
}

// release may be called again, after stop has run or after it was released
// before the cancellation.
func TestStartReleaseTwice(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	stopped := make(chan struct{})
	release := stoponcancel.Start(ctx, func() { close(stopped) })
	cancel()
	<-stopped
	release()
	release()

	ctx, cancel = context.WithCancel(context.Background())
	defer cancel()
	var called atomic.Bool
	release = stoponcancel.Start(ctx, func() { called.Store(true) })
	release()
	release()
	cancel()
	require.False(t, called.Load())
}
