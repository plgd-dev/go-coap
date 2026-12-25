// Package connlimit bounds the connections a TCP or DTLS server serves at once,
// in all and per remote host. A UDP server counts its connections itself and
// uses only HostOf.
package connlimit

import (
	"context"
	"fmt"
	"net"
	"sync"
	"time"

	coapNet "github.com/plgd-dev/go-coap/v3/net"
)

// warningInterval is how often a refusal is reported at most.
const warningInterval = time.Minute

// Limiter counts the connections a server serves. A zero limit disables it.
type Limiter struct {
	limit  uint64
	errors func(error)

	mu          sync.Mutex
	active      uint64
	nextWarning time.Time
	// released is closed and replaced whenever a slot is freed.
	released chan struct{}
}

// New creates a limiter for at most limit connections; zero means no limit.
// Refusals are reported through errors, at most once per minute.
func New(limit uint32, errors func(error)) *Limiter {
	return &Limiter{limit: uint64(limit), errors: errors, released: make(chan struct{})}
}

// WaitFree returns once a slot is free, or false if ctx ends first. A server
// calls it before accepting a connection, so while it is full it accepts none
// and new connections wait in the listener's backlog instead of being
// accepted, handshaken and closed. That the server is full is reported when it
// starts waiting, at most once per minute.
func (l *Limiter) WaitFree(ctx context.Context) bool {
	for {
		full, report, released := l.full(time.Now())
		if !full {
			return true
		}
		if report {
			l.errors(fmt.Errorf("cannot accept connections: %w", coapNet.ErrMaxConnectionsReached))
		}
		select {
		case <-released:
		case <-ctx.Done():
			return false
		}
	}
}

// Acquire takes a slot for conn, which Release frees, and reports whether it
// did. If none is free, which happens when connections accepted while a slot
// was free complete their handshakes together, it closes conn and reports the
// refusal.
func (l *Limiter) Acquire(conn net.Conn) bool {
	acquired, report := l.acquire(time.Now())
	if !acquired {
		l.refuse(conn, report)
	}
	return acquired
}

// refuse closes conn, which found no slot free, and reports it if report is
// set.
func (l *Limiter) refuse(conn net.Conn, report bool) {
	_ = conn.Close()
	if report {
		l.errors(fmt.Errorf("%v: cannot accept connection: %w", conn.RemoteAddr(), coapNet.ErrMaxConnectionsReached))
	}
}

// Release frees a slot taken by Acquire.
func (l *Limiter) Release() {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.active--
	close(l.released)
	l.released = make(chan struct{})
}

// full reports whether no slot is free, and if so whether that should be
// reported, which it is at most once per minute, and a channel that is closed
// once a slot is freed.
func (l *Limiter) full(now time.Time) (full, report bool, released <-chan struct{}) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.limit == 0 || l.active < l.limit {
		return false, false, nil
	}
	return true, l.shouldReport(now), l.released
}

// acquire takes a slot. Without a free slot it returns false, and whether the
// refusal should be reported as for full.
func (l *Limiter) acquire(now time.Time) (acquired, report bool) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.limit != 0 && l.active >= l.limit {
		return false, l.shouldReport(now)
	}
	l.active++
	return true, false
}

// shouldReport rate-limits refusal reports. Caller holds mu.
func (l *Limiter) shouldReport(now time.Time) bool {
	if now.Before(l.nextWarning) {
		return false
	}
	l.nextWarning = now.Add(warningInterval)
	return true
}
