package net

import (
	"context"
	"net"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestWriteMulticastFailsOnlyWhenNothingWasSent(t *testing.T) {
	c, err := NewListenUDP(udp4Network, ":0")
	require.NoError(t, err)
	defer func() { require.NoError(t, c.Close()) }()
	lo, err := net.InterfaceByName("lo")
	require.NoError(t, err)
	group := &net.UDPAddr{IP: net.IPv4(224, 0, 1, 187), Port: 5683}
	// Linux refuses to send from an address that the host does not own.
	usable, unusable := net.IPv4(127, 0, 0, 1), net.IPv4(192, 0, 2, 99)
	target := func(sources ...*net.IP) multicastTarget {
		return multicastTarget{iface: lo, sources: sources}
	}

	for _, tt := range []struct {
		name     string
		mode     MulticastInterfaceMode
		targets  []multicastTarget
		wantErr  bool
		failures int
	}{
		{name: "specific, one source fails", mode: MulticastSpecificInterface, targets: []multicastTarget{target(&unusable, &usable)}, failures: 1},
		{name: "specific, every source fails", mode: MulticastSpecificInterface, targets: []multicastTarget{target(&unusable, &unusable)}, wantErr: true, failures: 1},
		{name: "all, one source fails", targets: []multicastTarget{target(&usable, &unusable)}, failures: 1},
		{name: "all, one interface fails", targets: []multicastTarget{target(&unusable), target(&usable)}, failures: 1},
		{name: "all, first interface sends", targets: []multicastTarget{target(&usable), target(&unusable)}, failures: 1},
		{name: "all, every interface fails", targets: []multicastTarget{target(&unusable), target(&unusable)}, wantErr: true, failures: 2},
		{name: "all, other interface has no source", targets: []multicastTarget{target(), target(&unusable)}, wantErr: true, failures: 1},
	} {
		t.Run(tt.name, func(t *testing.T) {
			opt := MulticastOptions{IFaceMode: tt.mode, Iface: lo, HopLimit: 1}
			err := c.writeMulticast(context.Background(), group, []byte{0}, opt, tt.targets)
			require.Equal(t, tt.wantErr, err != nil, "error: %v", err)

			failures := 0
			opt.InterfaceError = func(*net.Interface, error) { failures++ }
			require.NoError(t, c.writeMulticast(context.Background(), group, []byte{0}, opt, tt.targets))
			require.Equal(t, tt.failures, failures)
		})
	}
}
