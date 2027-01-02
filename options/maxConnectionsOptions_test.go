package options_test

import (
	"testing"

	dtlsServer "github.com/plgd-dev/go-coap/v3/dtls/server"
	"github.com/plgd-dev/go-coap/v3/options"
	tcpServer "github.com/plgd-dev/go-coap/v3/tcp/server"
	udpServer "github.com/plgd-dev/go-coap/v3/udp/server"
	"github.com/stretchr/testify/require"
)

func TestMaxConnectionsPerHostOption(t *testing.T) {
	udpCfg := udpServer.DefaultConfig
	tcpCfg := tcpServer.DefaultConfig
	dtlsCfg := dtlsServer.DefaultConfig
	require.Zero(t, udpCfg.MaxConnectionsPerHost)
	require.Zero(t, tcpCfg.MaxConnectionsPerHost)
	require.Zero(t, dtlsCfg.MaxConnectionsPerHost)

	opt := options.WithMaxConnectionsPerHost(12)
	opt.UDPServerApply(&udpCfg)
	opt.TCPServerApply(&tcpCfg)
	opt.DTLSServerApply(&dtlsCfg)
	require.Equal(t, uint32(12), udpCfg.MaxConnectionsPerHost)
	require.Equal(t, uint32(12), tcpCfg.MaxConnectionsPerHost)
	require.Equal(t, uint32(12), dtlsCfg.MaxConnectionsPerHost)
	// The server-wide limit is not touched.
	require.Equal(t, udpServer.DefaultMaxConnections, udpCfg.MaxConnections)
	require.Equal(t, tcpServer.DefaultMaxConnections, tcpCfg.MaxConnections)
	require.Equal(t, dtlsServer.DefaultMaxConnections, dtlsCfg.MaxConnections)
}

func TestHostIPv6PrefixLengthOption(t *testing.T) {
	udpCfg := udpServer.DefaultConfig
	tcpCfg := tcpServer.DefaultConfig
	dtlsCfg := dtlsServer.DefaultConfig
	require.Zero(t, udpCfg.HostIPv6PrefixLength)
	require.Zero(t, tcpCfg.HostIPv6PrefixLength)
	require.Zero(t, dtlsCfg.HostIPv6PrefixLength)

	opt := options.WithHostIPv6PrefixLength(64)
	opt.UDPServerApply(&udpCfg)
	opt.TCPServerApply(&tcpCfg)
	opt.DTLSServerApply(&dtlsCfg)
	require.Equal(t, uint8(64), udpCfg.HostIPv6PrefixLength)
	require.Equal(t, uint8(64), tcpCfg.HostIPv6PrefixLength)
	require.Equal(t, uint8(64), dtlsCfg.HostIPv6PrefixLength)
}
