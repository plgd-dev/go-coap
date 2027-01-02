// Package broadcastaddrs tells the broadcast addresses of the local IPv4
// networks. Like a multicast address, such a destination of a datagram addresses
// a group of endpoints (RFC 7252 section 8).
package broadcastaddrs

import (
	"net"
	"sync/atomic"
	"time"
)

// refreshInterval bounds how often the local IPv4 broadcast addresses are re-read
// from the interfaces, so classifying the destination of a datagram stays cheap.
const refreshInterval = time.Second

// snapshot is the set of directed broadcast addresses read at refreshed.
type snapshot struct {
	addrs     map[[net.IPv4len]byte]struct{}
	refreshed time.Time
}

// Addrs caches the directed broadcast addresses of the local IPv4 networks. Readers load
// the current snapshot without locking; one of them at a time re-reads the interfaces when it is
// stale, while the others keep using the stale snapshot.
type Addrs struct {
	snapshot       atomic.Pointer[snapshot]
	refreshing     atomic.Bool
	interfaceAddrs func() ([]net.Addr, error)
}

// New returns an empty cache that reads the addresses of the local interfaces
// with interfaceAddrs, which is net.InterfaceAddrs except in tests.
func New(interfaceAddrs func() ([]net.Addr, error)) *Addrs {
	return &Addrs{interfaceAddrs: interfaceAddrs}
}

// IsWellKnown reports whether ip is a broadcast address known without the local
// networks: the limited broadcast address 255.255.255.255, or 169.254.255.255, the
// broadcast address of the IPv4 link-local network (RFC 3927 section 2.1), which
// net.IP.IsLinkLocalUnicast reports as unicast.
func IsWellKnown(ip net.IP) bool {
	ip4 := ip.To4()
	if ip4 == nil {
		return false
	}
	return ip4.Equal(net.IPv4bcast) || [net.IPv4len]byte(ip4) == [net.IPv4len]byte{169, 254, 255, 255}
}

// IsBroadcast reports whether ip is a well-known broadcast address or the directed broadcast
// address of a local IPv4 network. Such a destination does not identify a local address
// of the server, so it must not be used as a connection key or as a source address.
// When the local networks overlap, an address that is the broadcast address of any of them counts.
func (b *Addrs) IsBroadcast(ip net.IP) bool {
	ip4 := ip.To4()
	if ip4 == nil {
		return false
	}
	if IsWellKnown(ip4) {
		return true
	}
	_, ok := b.current()[[net.IPv4len]byte(ip4)]
	return ok
}

// IsGroup reports whether ip is a multicast address or a broadcast address as of
// IsBroadcast. No endpoint sends from one (RFC 1122 section 3.2.1.3, RFC 4291
// section 2.7), and a reply to it would reach every host of the group.
func (b *Addrs) IsGroup(ip net.IP) bool {
	return ip.IsMulticast() || b.IsBroadcast(ip)
}

// current returns the cached broadcast addresses, re-reading them when they are stale.
func (b *Addrs) current() map[[net.IPv4len]byte]struct{} {
	now := time.Now()
	snap := b.snapshot.Load()
	if snap != nil {
		if now.Sub(snap.refreshed) < refreshInterval || !b.refreshing.CompareAndSwap(false, true) {
			return snap.addrs
		}
		defer b.refreshing.Store(false)
	}
	// Without a snapshot every caller reads the interfaces, so the first datagrams are never
	// classified against an empty set; that happens once.
	addrs, err := b.read()
	next := &snapshot{addrs: addrs, refreshed: now}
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

func (b *Addrs) read() (map[[net.IPv4len]byte]struct{}, error) {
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
