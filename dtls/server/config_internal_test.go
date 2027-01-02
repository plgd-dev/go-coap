package server

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestServeConfigHostLimits(t *testing.T) {
	cfg := DefaultConfig
	cfg.MaxConnectionsPerHost = 3
	cfg.HostIPv6PrefixLength = 64
	limits := cfg.serveConfig().Limits
	require.Equal(t, uint32(3), limits.MaxConnectionsPerHost)
	require.Equal(t, uint8(64), limits.HostIPv6PrefixLength)
}
