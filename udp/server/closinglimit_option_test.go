package server_test

import (
	"testing"

	"github.com/plgd-dev/go-coap/v3/options"
	"github.com/plgd-dev/go-coap/v3/udp"
	"github.com/plgd-dev/go-coap/v3/udp/server"
	"github.com/stretchr/testify/require"
)

// options.WithClosingConnectionsLimit reaches the server that udp.NewServer
// creates; zero fields select the defaults.
func TestServerClosingConnectionsLimitOptionReachesServer(t *testing.T) {
	srv := udp.NewServer(options.WithClosingConnectionsLimit(options.ClosingConnectionsLimitConfig{MaxTotal: 7, MaxPerPeer: 3}))
	defer srv.Stop()
	maxTotal, maxPerPeer := server.ClosingConnectionsLimits(srv)
	require.Equal(t, 7, maxTotal)
	require.Equal(t, 3, maxPerPeer)

	srv = udp.NewServer(options.WithClosingConnectionsLimit(options.ClosingConnectionsLimitConfig{MaxPerPeer: 1}))
	defer srv.Stop()
	maxTotal, maxPerPeer = server.ClosingConnectionsLimits(srv)
	require.Equal(t, options.DefaultMaxClosingConns, maxTotal)
	require.Equal(t, 1, maxPerPeer)
}
