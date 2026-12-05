package server

import (
	"net"
	"sync"
	"time"
)

// broadcastAddrsRefreshInterval bounds how often the local IPv4 broadcast addresses are re-read
// from the interfaces, so classifying the destination of a datagram stays cheap.
const broadcastAddrsRefreshInterval = time.Second

// broadcastAddrs caches the directed broadcast addresses of the local IPv4 networks.
type broadcastAddrs struct {
	mutex     sync.Mutex
	addrs     map[[net.IPv4len]byte]struct{}
	refreshed time.Time
	// interfaceAddrs is net.InterfaceAddrs; replaceable in tests.
	interfaceAddrs func() ([]net.Addr, error)
}

func newBroadcastAddrs() *broadcastAddrs {
	return &broadcastAddrs{interfaceAddrs: net.InterfaceAddrs}
}

// isBroadcast reports whether ip is the limited broadcast address or the directed broadcast
// address of a local IPv4 network. Such a destination does not identify a local address
// of the server, so it must not be used as a connection key or as a source address.
func (b *broadcastAddrs) isBroadcast(ip net.IP) bool {
	ip4 := ip.To4()
	if ip4 == nil {
		return false
	}
	if ip4.Equal(net.IPv4bcast) {
		return true
	}
	b.mutex.Lock()
	defer b.mutex.Unlock()
	if now := time.Now(); b.addrs == nil || now.Sub(b.refreshed) >= broadcastAddrsRefreshInterval {
		b.refresh(now)
	}
	_, ok := b.addrs[[net.IPv4len]byte(ip4)]
	return ok
}

// Caller holds mutex.
func (b *broadcastAddrs) refresh(now time.Time) {
	b.refreshed = now
	ifaceAddrs, err := b.interfaceAddrs()
	if err != nil {
		if b.addrs == nil {
			b.addrs = make(map[[net.IPv4len]byte]struct{})
		}
		return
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
	b.addrs = addrs
}
