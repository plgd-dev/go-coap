package closeonce_test

import (
	"errors"
	"io"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/plgd-dev/go-coap/v3/internal/closeonce"
	"github.com/stretchr/testify/require"
)

func TestCloseRunsOnceAndEveryCallWaits(t *testing.T) {
	var c closeonce.Closer
	errClose := errors.New("close")
	started := make(chan struct{})
	release := make(chan struct{})
	var calls atomic.Int32
	closeFn := func() error {
		calls.Add(1)
		close(started)
		<-release
		return errClose
	}

	const n = 4
	var returned atomic.Int32
	errs := make(chan error, n)
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		errs <- c.Close(closeFn)
		returned.Add(1)
	}()
	<-started
	for range n - 1 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			errs <- c.Close(closeFn)
			returned.Add(1)
		}()
	}
	// Wait until the later calls are inside Close; none may return before
	// closeFn does.
	require.Eventually(t, func() bool { return closeonce.Calls(&c) == n }, 5*time.Second, time.Millisecond)
	require.Never(t, func() bool { return returned.Load() != 0 }, 50*time.Millisecond, time.Millisecond, "no Close may return before closeFn returns")
	close(release)
	wg.Wait()
	close(errs)

	require.Equal(t, int32(1), calls.Load())
	var got []error
	for err := range errs {
		if err != nil {
			got = append(got, err)
		}
	}
	require.Equal(t, []error{errClose}, got, "exactly one Close returns the error")
	require.NoError(t, c.Close(closeFn))
}

type closerFunc func() error

func (f closerFunc) Close() error { return f() }

func TestStopListenerClosesOnceAndReportsError(t *testing.T) {
	var c closeonce.Closer
	errClose := errors.New("close")
	var closes atomic.Int32
	var reported []error
	take := func() io.Closer {
		return closerFunc(func() error {
			closes.Add(1)
			return errClose
		})
	}
	for range 2 {
		closeonce.StopListener(&c, take, func(err error) { reported = append(reported, err) })
	}
	require.Equal(t, int32(1), closes.Load())
	require.Len(t, reported, 1)
	require.ErrorIs(t, reported[0], errClose)
}

func TestStopListenerWithoutListener(t *testing.T) {
	var c closeonce.Closer
	var reported []error
	closeonce.StopListener(&c, func() io.Closer { return nil }, func(err error) { reported = append(reported, err) })
	require.Empty(t, reported)
}
