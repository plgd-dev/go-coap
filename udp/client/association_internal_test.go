package client

import (
	"testing"

	"github.com/stretchr/testify/require"
)

// Without WithAssociationPeerIdentity, matching identifies the peer by its
// address; with it, by an identity of the connection that its address does not
// change and that no other connection shares.
func TestPeerEndpointIdentity(t *testing.T) {
	newConn := func(opts ...Option) *Conn {
		cfg := DefaultConfig
		cfg.Errors = func(error) {}
		cc := NewConnWithOpts(newRecordingSession(), &cfg, opts...)
		t.Cleanup(func() { _ = cc.Close() })
		return cc
	}
	byAddress := newConn()
	require.Equal(t, byAddress.RemoteAddr(), byAddress.peerEndpoint())

	a := newConn(WithAssociationPeerIdentity())
	b := newConn(WithAssociationPeerIdentity())
	require.NotEqual(t, a.RemoteAddr().String(), a.peerEndpoint().String())
	require.NotEqual(t, a.peerEndpoint().String(), b.peerEndpoint().String())
	require.Equal(t, a.RemoteAddr().String(), b.RemoteAddr().String(), "both sessions have the same address")
}
