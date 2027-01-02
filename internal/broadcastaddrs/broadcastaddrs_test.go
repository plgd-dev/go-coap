package broadcastaddrs

import (
	"errors"
	"net"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestIsBroadcast(t *testing.T) {
	b := New(nil)
	b.interfaceAddrs = func() ([]net.Addr, error) {
		return []net.Addr{
			&net.IPNet{IP: net.IPv4(192, 168, 1, 10).To4(), Mask: net.CIDRMask(25, 32)},
			&net.IPNet{IP: net.IPv4(10, 0, 3, 4).To4(), Mask: net.CIDRMask(16, 32)},
			&net.IPNet{IP: net.IPv4(198, 51, 100, 0).To4(), Mask: net.CIDRMask(31, 32)},
			&net.IPNet{IP: net.IPv4(203, 0, 113, 7).To4(), Mask: net.CIDRMask(32, 32)},
			&net.IPNet{IP: net.ParseIP("2001:db8::1"), Mask: net.CIDRMask(64, 128)},
		}, nil
	}
	for _, ip := range []net.IP{
		net.IPv4bcast,
		// Also without a local link-local network.
		net.IPv4(169, 254, 255, 255),
		net.IPv4(169, 254, 255, 255).To4(),
		net.IPv4(192, 168, 1, 127),
		net.IPv4(192, 168, 1, 127).To4(),
		net.IPv4(10, 0, 255, 255),
	} {
		require.True(t, b.IsBroadcast(ip), ip)
	}
	for _, ip := range []net.IP{
		net.IPv4(192, 168, 1, 10),
		net.IPv4(192, 168, 1, 255),
		net.IPv4(10, 0, 1, 255),
		net.IPv4(169, 254, 1, 255),
		net.IPv4(198, 51, 100, 1),
		net.IPv4(203, 0, 113, 7),
		net.ParseIP("2001:db8::ffff:ffff:ffff:ffff"),
	} {
		require.False(t, b.IsBroadcast(ip), ip)
	}
}

func TestAddrsRefresh(t *testing.T) {
	b := New(nil)
	var reads int
	var readErr error
	b.interfaceAddrs = func() ([]net.Addr, error) {
		reads++
		if readErr != nil {
			return nil, readErr
		}
		return []net.Addr{&net.IPNet{IP: net.IPv4(192, 168, 1, 10).To4(), Mask: net.CIDRMask(24, 32)}}, nil
	}
	bcast := net.IPv4(192, 168, 1, 255)
	require.True(t, b.IsBroadcast(bcast))
	require.True(t, b.IsBroadcast(bcast))
	require.Equal(t, 1, reads, "a fresh snapshot is not re-read")

	stale := func() {
		snap := *b.snapshot.Load()
		snap.refreshed = snap.refreshed.Add(-refreshInterval)
		b.snapshot.Store(&snap)
	}
	// While another reader refreshes the stale snapshot, it is used as it is.
	stale()
	b.refreshing.Store(true)
	require.True(t, b.IsBroadcast(bcast))
	require.Equal(t, 1, reads)
	b.refreshing.Store(false)

	// A failed read keeps the addresses read before.
	readErr = errors.New("interfaces unavailable")
	require.True(t, b.IsBroadcast(bcast))
	require.Equal(t, 2, reads)
	require.False(t, b.refreshing.Load())
	require.True(t, b.IsBroadcast(bcast))
	require.Equal(t, 2, reads, "a failed read is not retried before the interval")

	// A failed first read does not replace the snapshot of a concurrent one that succeeded.
	b = New(nil)
	b.interfaceAddrs = func() ([]net.Addr, error) {
		// The concurrent first read succeeds while this one is failing.
		b.snapshot.Store(&snapshot{
			addrs:     map[[net.IPv4len]byte]struct{}{[net.IPv4len]byte(bcast.To4()): {}},
			refreshed: time.Now(),
		})
		return nil, readErr
	}
	require.True(t, b.IsBroadcast(bcast))
	require.True(t, b.IsBroadcast(bcast))

	// Without any snapshot, a failed read classifies nothing but the limited broadcast address.
	b = New(nil)
	b.interfaceAddrs = func() ([]net.Addr, error) { return nil, readErr }
	require.False(t, b.IsBroadcast(bcast))
	require.True(t, b.IsBroadcast(net.IPv4bcast))
}
