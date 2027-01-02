package connlimit

import (
	"fmt"
	"net"
	"net/netip"
	"sync"
	"time"

	coapNet "github.com/plgd-dev/go-coap/v3/net"
)

// HostOf returns the host that the per-host limit counts a connection from the
// remote address for: its IP address, with the zone if it has one, without the
// port. An address without a port counts as it is, so connections that have the
// same one, as all unnamed clients of a Unix socket do, share one limit. The UDP
// server, which counts its connections itself, uses HostOf too.
//
// If ipv6Prefix is less than 128, the host of an IPv6 address is the network with
// this prefix length. Zero means the whole address. A link-local address is never
// shortened, because all hosts of a link have the same prefix.
func HostOf(address string, ipv6Prefix uint8) string {
	host, _, err := net.SplitHostPort(address)
	if err != nil {
		return address
	}
	if ipv6Prefix == 0 || ipv6Prefix >= 128 {
		return host
	}
	addr, err := netip.ParseAddr(host)
	if err != nil || !addr.Is6() || addr.Is4In6() || addr.IsLinkLocalUnicast() {
		return host
	}
	// Without the zone, which the system reports for link-local peers only.
	prefix, err := addr.Prefix(int(ipv6Prefix))
	if err != nil {
		return host
	}
	return prefix.String()
}

// Hosts counts the connections a server serves per remote host (HostOf). A zero
// limit disables it.
type Hosts struct {
	limit      uint32
	ipv6Prefix uint8
	errors     func(error)

	mu sync.Mutex
	// active holds only hosts that have connections.
	active      map[string]uint32
	nextWarning time.Time
}

// NewHosts creates a limiter for at most limit connections of one remote host;
// zero means no limit. See HostOf for ipv6Prefix. Refusals are reported through
// errors, at most once per minute for all hosts together.
func NewHosts(limit uint32, ipv6Prefix uint8, errors func(error)) *Hosts {
	return &Hosts{limit: limit, ipv6Prefix: ipv6Prefix, errors: errors, active: make(map[string]uint32)}
}

// RemoteHost returns the host to count conn for, which is empty without a limit.
// A server calls it before the handshake of conn, which verifies the address
// conn has then: a DTLS connection ID allows the peer to move to another one as
// soon as the handshake has completed.
func (h *Hosts) RemoteHost(conn net.Conn) string {
	if h.limit == 0 {
		return ""
	}
	addr := conn.RemoteAddr()
	if addr == nil {
		return ""
	}
	return HostOf(addr.String(), h.ipv6Prefix)
}

// Admit reports whether host, the RemoteHost of conn, has a free slot, without
// taking it. If it has none, Admit closes conn and reports the refusal. A server
// calls it before the handshake of conn, so that a host at its limit costs none.
func (h *Hosts) Admit(conn net.Conn, host string) bool {
	if h.limit == 0 {
		return true
	}
	h.mu.Lock()
	full := h.active[host] >= h.limit
	h.mu.Unlock()
	if full {
		h.refuse(conn)
	}
	return !full
}

// Acquire takes a slot of host, the RemoteHost of conn, and one of server, both
// or neither, and returns the function that frees them, to be called once. If
// one of them is not free, Acquire closes conn, reports the refusal and returns
// nil.
func (h *Hosts) Acquire(conn net.Conn, host string, server *Limiter) (release func()) {
	if h.limit == 0 {
		if !server.Acquire(conn) {
			return nil
		}
		return server.Release
	}
	h.mu.Lock()
	if h.active[host] >= h.limit {
		h.mu.Unlock()
		h.refuse(conn)
		return nil
	}
	// h.mu is held while the slot of the server is taken, so the host is never
	// counted for a connection the server refuses. Nothing takes the two locks
	// in the other order.
	acquired, report := server.acquire(time.Now())
	if acquired {
		h.active[host]++
	}
	h.mu.Unlock()
	if !acquired {
		server.refuse(conn, report)
		return nil
	}
	return func() {
		// The host first: freeing the slot of the server may let the next
		// connection of the same host in.
		h.release(host)
		server.Release()
	}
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
