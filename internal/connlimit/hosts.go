package connlimit

import (
	"fmt"
	"net"
	"sync"
	"time"

	coapNet "github.com/plgd-dev/go-coap/v3/net"
)

// HostOf returns the host that the per-host limit counts a connection from the
// remote address for: its IP address, with the zone if it has one, without the
// port. An address without a port counts as it is, so connections that have the
// same one, as all unnamed clients of a Unix socket do, share one limit. The UDP
// server, which counts its connections itself, uses HostOf too.
func HostOf(address string) string {
	host, _, err := net.SplitHostPort(address)
	if err != nil {
		return address
	}
	return host
}

// Hosts counts the connections a server serves per remote host (HostOf). A zero
// limit disables it.
type Hosts struct {
	limit  uint32
	errors func(error)

	mu sync.Mutex
	// active holds only hosts that have connections.
	active      map[string]uint32
	nextWarning time.Time
}

// NewHosts creates a limiter for at most limit connections of one remote host;
// zero means no limit. Refusals are reported through errors, at most once per
// minute for all hosts together.
func NewHosts(limit uint32, errors func(error)) *Hosts {
	return &Hosts{limit: limit, errors: errors, active: make(map[string]uint32)}
}

// Admit reports whether the remote host of conn has a free slot, without taking
// it. If it has none, Admit closes conn and reports the refusal. A server calls
// it before the handshake of conn, so that a host at its limit costs none.
func (h *Hosts) Admit(conn net.Conn) bool {
	if h.limit == 0 {
		return true
	}
	h.mu.Lock()
	full := h.active[remoteHost(conn)] >= h.limit
	h.mu.Unlock()
	if full {
		h.refuse(conn)
	}
	return !full
}

// Acquire takes a slot of the remote host of conn and returns the function that
// frees it, to be called once. If the host has none free, Acquire closes conn,
// reports the refusal and returns nil. The slot stays with the host conn has
// now, also if the remote address of conn changes, as a DTLS connection ID
// allows.
func (h *Hosts) Acquire(conn net.Conn) (release func()) {
	if h.limit == 0 {
		return func() {
			// Nothing is counted without a limit.
		}
	}
	host := remoteHost(conn)
	h.mu.Lock()
	full := h.active[host] >= h.limit
	if !full {
		h.active[host]++
	}
	h.mu.Unlock()
	if full {
		h.refuse(conn)
		return nil
	}
	return func() { h.release(host) }
}

func (h *Hosts) release(host string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.active[host]--; h.active[host] == 0 {
		delete(h.active, host)
	}
}

// refuse closes conn, whose host is at its limit, and reports it.
func (h *Hosts) refuse(conn net.Conn) {
	_ = conn.Close()
	if h.shouldReport(time.Now()) {
		h.errors(fmt.Errorf("%v: cannot accept connection: %w", conn.RemoteAddr(), coapNet.ErrMaxConnectionsPerHostReached))
	}
}

// shouldReport rate-limits refusal reports.
func (h *Hosts) shouldReport(now time.Time) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	if now.Before(h.nextWarning) {
		return false
	}
	h.nextWarning = now.Add(warningInterval)
	return true
}

func remoteHost(conn net.Conn) string {
	addr := conn.RemoteAddr()
	if addr == nil {
		return ""
	}
	return HostOf(addr.String())
}
