package connections

import (
	"context"
	"math"
	"net"
	"runtime"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

const (
	firstTag  = "first"
	secondTag = "second"
)

// nonComparableConn is a Connection whose dynamic value cannot be a map key.
type nonComparableConn struct {
	remote net.Addr
	tags   []string
}

func (c nonComparableConn) Context() context.Context   { return context.Background() }
func (c nonComparableConn) Close() error               { return nil }
func (c nonComparableConn) RemoteAddr() net.Addr       { return c.remote }
func (c nonComparableConn) CheckExpirations(time.Time) {}

func loadMonitor(t *testing.T, c *Connections, conn Connection) *monitored {
	t.Helper()
	v, ok := c.data.Load(key(conn))
	require.True(t, ok, "connection is not tracked")
	m, ok := v.(*monitored)
	require.True(t, ok)
	return m
}

func waitSignal(t *testing.T, ch <-chan struct{}, msg string) {
	t.Helper()
	select {
	case <-ch:
	case <-time.After(time.Second):
		t.Fatal(msg)
	}
}

// waitCheckDone waits until the check of conn started by CheckExpirations has
// returned, so that the next CheckExpirations starts a new one.
func waitCheckDone(t *testing.T, c *Connections, conn Connection) {
	t.Helper()
	m := loadMonitor(t, c, conn)
	require.Eventually(t, func() bool {
		return !m.checking.Load()
	}, time.Second, time.Millisecond, "expiration check did not finish")
}

// blockingConn returns a connection whose check signals started and then
// blocks until release is called.
func blockingConn(t *testing.T, addr net.Addr) (*testConn, <-chan struct{}, func()) {
	t.Helper()
	started := make(chan struct{}, 1)
	releaseCh := make(chan struct{})
	var once sync.Once
	release := func() { once.Do(func() { close(releaseCh) }) }
	t.Cleanup(release)
	conn := &testConn{
		remote: addr,
		check: func() {
			started <- struct{}{}
			<-releaseCh
		},
	}
	return conn, started, release
}

func TestThreeConnectionsWithSameRemoteAddress(t *testing.T) {
	c := New()
	addr := &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 5684}
	conns := make([]*testConn, 3)
	checked := make([]chan struct{}, 3)
	for i := range conns {
		ch := make(chan struct{}, 2)
		checked[i] = ch
		conns[i] = &testConn{remote: addr, check: func() { ch <- struct{}{} }}
		c.Store(conns[i])
	}
	require.Equal(t, 3, c.length())
	c.CheckExpirations(time.Now())
	for i, conn := range conns {
		waitSignal(t, checked[i], "connection is not monitored")
		waitCheckDone(t, c, conn)
	}

	c.Delete(conns[1])
	require.Equal(t, 2, c.length())
	c.CheckExpirations(time.Now())
	waitSignal(t, checked[0], "first connection is not monitored after deleting the second one")
	waitSignal(t, checked[2], "third connection is not monitored after deleting the second one")
	waitCheckDone(t, c, conns[0])
	waitCheckDone(t, c, conns[2])
	require.EqualValues(t, 1, conns[1].checks.Load())

	c.Close()
	require.EqualValues(t, 1, conns[0].closes.Load())
	require.Zero(t, conns[1].closes.Load(), "a deleted connection must not be closed")
	require.EqualValues(t, 1, conns[2].closes.Load())
}

func TestStoreOfTrackedConnectionKeepsItsState(t *testing.T) {
	c := New()
	conn, started, release := blockingConn(t, &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 5683})
	c.Store(conn)
	c.CheckExpirations(time.Now())
	waitSignal(t, started, "expiration check did not start")

	// Storing the connection again must neither add an entry nor forget the
	// check in progress.
	m := loadMonitor(t, c, conn)
	c.Store(conn)
	require.Equal(t, 1, c.length())
	require.Same(t, m, loadMonitor(t, c, conn))
	require.True(t, m.checking.Load())
	c.CheckExpirations(time.Now())
	require.EqualValues(t, 1, conn.checks.Load(), "a pending check must not be started again")

	release()
	waitCheckDone(t, c, conn)
	c.Delete(conn)
	require.Zero(t, c.length())
}

func TestDeleteOfUntrackedConnectionDoesNothing(t *testing.T) {
	c := New()
	addr := &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 5683}
	tracked := &testConn{remote: addr}
	c.Store(tracked)

	// A different connection with the same remote address is not tracked.
	c.Delete(&testConn{remote: addr})
	require.Equal(t, 1, c.length())
	loadMonitor(t, c, tracked)

	c.Delete(tracked)
	c.Delete(tracked)
	require.Zero(t, c.length())
}

func TestDeleteDuringExpirationCheck(t *testing.T) {
	c := New()
	conn, started, release := blockingConn(t, &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 5683})
	c.Store(conn)
	m := loadMonitor(t, c, conn)
	c.CheckExpirations(time.Now())
	waitSignal(t, started, "expiration check did not start")

	c.Delete(conn)
	require.Zero(t, c.length())
	release()
	require.Eventually(t, func() bool {
		return !m.checking.Load()
	}, time.Second, time.Millisecond, "expiration check of a deleted connection did not finish")

	c.CheckExpirations(time.Now())
	require.EqualValues(t, 1, conn.checks.Load(), "a deleted connection must not be checked")
}

func TestNonComparableConnectionsAreTrackedByRemoteAddress(t *testing.T) {
	c := New()
	addr := &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 5683}
	first := nonComparableConn{remote: addr, tags: []string{firstTag}}
	second := nonComparableConn{remote: addr, tags: []string{secondTag}}
	other := nonComparableConn{remote: &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 5684}}

	require.NotPanics(t, func() {
		c.Store(first)
		c.Store(second)
		c.Store(other)
	})
	require.Equal(t, 2, c.length())
	tracked, ok := loadMonitor(t, c, first).Connection.(nonComparableConn)
	require.True(t, ok)
	require.Equal(t, []string{secondTag}, tracked.tags, "the newest connection must be tracked")
	c.CheckExpirations(time.Now())
	c.Close()

	require.NotPanics(t, func() { c.Delete(first) })
	require.Equal(t, 1, c.length())
	c.Delete(other)
	require.Zero(t, c.length())
}

func TestNonComparableConnectionWithoutRemoteAddress(t *testing.T) {
	c := New()
	first := nonComparableConn{tags: []string{firstTag}}
	second := nonComparableConn{tags: []string{secondTag}}

	require.NotPanics(t, func() {
		c.Store(first)
		c.Store(second)
	})
	require.Equal(t, 1, c.length())
	require.NotPanics(t, func() { c.Delete(first) })
	require.Zero(t, c.length())
}

// comparableValueConn is a comparable Connection that is not a pointer.
type comparableValueConn struct {
	id int
}

func (c comparableValueConn) Context() context.Context   { return context.Background() }
func (c comparableValueConn) Close() error               { return nil }
func (c comparableValueConn) RemoteAddr() net.Addr       { return nil }
func (c comparableValueConn) CheckExpirations(time.Time) {}

func TestEqualComparableValuesAreOneConnection(t *testing.T) {
	c := New()
	c.Store(comparableValueConn{id: 1})
	c.Store(comparableValueConn{id: 1})
	c.Store(comparableValueConn{id: 2})
	require.Equal(t, 2, c.length())

	c.Delete(comparableValueConn{id: 1})
	require.Equal(t, 1, c.length())
	loadMonitor(t, c, comparableValueConn{id: 2})
}

// nanValueConn is a comparable Connection that is not a pointer and, holding
// a NaN, is not equal to itself.
type nanValueConn struct {
	remote net.Addr
	value  float64
}

func (c nanValueConn) Context() context.Context   { return context.Background() }
func (c nanValueConn) Close() error               { return nil }
func (c nanValueConn) RemoteAddr() net.Addr       { return c.remote }
func (c nanValueConn) CheckExpirations(time.Time) {}

func TestConnectionNotEqualToItselfIsTrackedByRemoteAddress(t *testing.T) {
	c := New()
	addr := &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 5683}
	conn := nanValueConn{remote: addr, value: math.NaN()}
	other := nanValueConn{remote: &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 5684}, value: math.NaN()}

	c.Store(conn)
	c.Store(conn)
	c.Store(other)
	require.Equal(t, 2, c.length(), "storing a connection again must not add an entry")
	loadMonitor(t, c, conn)

	c.Delete(conn)
	require.Equal(t, 1, c.length(), "deleting a connection must remove it")
	c.Delete(other)
	require.Zero(t, c.length())
}

// Connections stored concurrently from the same remote address are all
// tracked: in each round every worker keeps its connection stored until a
// concurrent CheckExpirations has checked it, and only then deletes it.
func TestConcurrentStoreDeleteAndCheckExpirations(t *testing.T) {
	c := New()
	addr := &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 5683}
	const workers = 8
	const rounds = 20
	stop := make(chan struct{})
	var checker sync.WaitGroup
	checker.Add(1)
	go func() {
		defer checker.Done()
		for {
			select {
			case <-stop:
				return
			default:
			}
			c.CheckExpirations(time.Now())
			c.Close()
			runtime.Gosched()
		}
	}()
	defer func() {
		close(stop)
		checker.Wait()
	}()

	for round := range rounds {
		var stored, done sync.WaitGroup
		stored.Add(workers)
		allStored := make(chan struct{})
		for range workers {
			done.Add(1)
			go func() {
				defer done.Done()
				checked := make(chan struct{})
				var once sync.Once
				conn := &testConn{remote: addr, check: func() { once.Do(func() { close(checked) }) }}
				c.Store(conn)
				c.Store(conn)
				stored.Done()
				<-allStored
				select {
				case <-checked:
				case <-time.After(5 * time.Second):
					t.Errorf("round %v: a connection sharing its remote address was not checked", round)
				}
				c.Delete(conn)
				// Churn a short-lived connection with the same address too.
				churn := &testConn{remote: addr}
				c.Store(churn)
				c.Delete(churn)
			}()
		}
		stored.Wait()
		n := c.length()
		// Release the workers before asserting, so that a failure does not
		// leave them blocked.
		close(allStored)
		done.Wait()
		require.Equal(t, workers, n, "round %v: connections sharing a remote address replaced each other", round)
		if t.Failed() {
			return
		}
		require.Zero(t, c.length())
	}
}
