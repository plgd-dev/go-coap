// Package connlimit bounds the connections a TCP or DTLS server serves at once.
package connlimit

import (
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
	limit       uint64
	errors      func(error)
	mu          sync.Mutex
	active      uint64
	nextWarning time.Time
}

// New creates a limiter for at most limit connections; zero means no limit.
// Refusals are reported through errors, at most once per minute.
func New(limit uint32, errors func(error)) *Limiter {
	return &Limiter{limit: uint64(limit), errors: errors}
}

// Admit reports whether a slot is free for conn, which the server has just
// accepted. If none is, it closes conn and reports the refusal, so the server
// does not even start its handshake.
func (l *Limiter) Admit(conn net.Conn) bool {
	full, report := l.full(time.Now())
	if full {
		l.refuse(conn, report)
	}
	return !full
}

// Acquire takes a slot for conn, which Release frees, and reports whether it
// did. If none is free, it closes conn and reports the refusal.
func (l *Limiter) Acquire(conn net.Conn) bool {
	acquired, report := l.acquire(time.Now())
	if !acquired {
		l.refuse(conn, report)
	}
	return acquired
}

// Release frees a slot taken by Acquire.
func (l *Limiter) Release() {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.active--
}

func (l *Limiter) refuse(conn net.Conn, report bool) {
	_ = conn.Close()
	if report {
		l.errors(fmt.Errorf("%v: cannot accept connection: %w", conn.RemoteAddr(), coapNet.ErrMaxConnectionsReached))
	}
}

// full reports whether no slot is free, and if so whether the refusal should
// be reported, which it is at most once per minute.
func (l *Limiter) full(now time.Time) (full, report bool) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.limit == 0 || l.active < l.limit {
		return false, false
	}
	return true, l.shouldReport(now)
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
