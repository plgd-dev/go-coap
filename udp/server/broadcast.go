package server

import (
	"net"
	"sync/atomic"
	"time"
)

// broadcastAddrsRefreshInterval bounds how often the local IPv4 broadcast addresses are re-read
// from the interfaces, so classifying the destination of a datagram stays cheap.
const broadcastAddrsRefreshInterval = time.Second

// broadcastAddrsSnapshot is the set of directed broadcast addresses read at refreshed.
type broadcastAddrsSnapshot struct {
	addrs     map[[net.IPv4len]byte]struct{}
	refreshed time.Time
}

// broadcastAddrs caches the directed broadcast addresses of the local IPv4 networks. Readers load
// the current snapshot without locking; one of them at a time re-reads the interfaces when it is
// stale, while the others keep using the stale snapshot.
type broadcastAddrs struct {
	snapshot   atomic.Pointer[broadcastAddrsSnapshot]
	refreshing atomic.Bool
	// interfaceAddrs is net.InterfaceAddrs; replaceable in tests.
	interfaceAddrs func() ([]net.Addr, error)
}

func newBroadcastAddrs() *broadcastAddrs {
	return &broadcastAddrs{interfaceAddrs: net.InterfaceAddrs}
}

// isBroadcast reports whether ip is the limited broadcast address or the directed broadcast
// address of a local IPv4 network. Such a destination does not identify a local address
// of the server, so it must not be used as a connection key or as a source address.
// When the local networks overlap, an address that is the broadcast address of any of them counts.
func (b *broadcastAddrs) isBroadcast(ip net.IP) bool {
	ip4 := ip.To4()
	if ip4 == nil {
		return false
	}
	if ip4.Equal(net.IPv4bcast) {
		return true
	}
	_, ok := b.current()[[net.IPv4len]byte(ip4)]
	return ok
}

// current returns the cached broadcast addresses, re-reading them when they are stale.
func (b *broadcastAddrs) current() map[[net.IPv4len]byte]struct{} {
	now := time.Now()
	snap := b.snapshot.Load()
	if snap != nil {
		if now.Sub(snap.refreshed) < broadcastAddrsRefreshInterval || !b.refreshing.CompareAndSwap(false, true) {
			return snap.addrs
		}
		defer b.refreshing.Store(false)
	}
	// Without a snapshot every caller reads the interfaces, so the first datagrams are never
	// classified against an empty set; that happens once.
	addrs, err := b.read()
	next := &broadcastAddrsSnapshot{addrs: addrs, refreshed: now}
	switch {
	case err == nil:
		b.snapshot.Store(next)
	case snap != nil:
		next.addrs = snap.addrs
		b.snapshot.Store(next)
	default:
		// A failed first read never replaces the snapshot of a concurrent
		// first read that succeeded.
		next.addrs = map[[net.IPv4len]byte]struct{}{}
		if !b.snapshot.CompareAndSwap(nil, next) {
			return b.snapshot.Load().addrs
		}
	}
	return next.addrs
}

func (b *broadcastAddrs) read() (map[[net.IPv4len]byte]struct{}, error) {
	ifaceAddrs, err := b.interfaceAddrs()
	if err != nil {
		return nil, err
	}
	addrs := make(map[[net.IPv4len]byte]struct{}, len(ifaceAddrs))
	for _, a := range ifaceAddrs {
		ipNet, ok := a.(*net.IPNet)
		if !ok {
			continue
		}
		ip4 := ipNet.IP.To4()
		if ip4 == nil {
			continue
		}
		ones, bits := ipNet.Mask.Size()
		if bits != 8*net.IPv4len || ones >= 8*net.IPv4len-1 {
			// /31 and /32 networks have no broadcast address (RFC 3021)
			continue
		}
		mask := net.IP(ipNet.Mask).To4()
		var bcast [net.IPv4len]byte
		for i := range bcast {
			bcast[i] = ip4[i] | ^mask[i]
		}
		addrs[bcast] = struct{}{}
	}
	return addrs, nil
}
