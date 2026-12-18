package options_test

import (
	"testing"
	"time"

	"github.com/plgd-dev/go-coap/v3/internal/handshake"
	"github.com/plgd-dev/go-coap/v3/options"
	tcpClient "github.com/plgd-dev/go-coap/v3/tcp/client"
	udpClient "github.com/plgd-dev/go-coap/v3/udp/client"
	"github.com/stretchr/testify/require"
)

func TestHandshakeTimeoutAppliesToClients(t *testing.T) {
	require.Equal(t, handshake.DefaultTimeout, udpClient.DefaultConfig.HandshakeTimeout)
	require.Equal(t, handshake.DefaultTimeout, tcpClient.DefaultConfig.HandshakeTimeout)

	opt := options.WithHandshakeTimeout(time.Minute)
	udpCfg := udpClient.DefaultConfig
	opt.UDPClientApply(&udpCfg)
	require.Equal(t, time.Minute, udpCfg.HandshakeTimeout)
	tcpCfg := tcpClient.DefaultConfig
	opt.TCPClientApply(&tcpCfg)
	require.Equal(t, time.Minute, tcpCfg.HandshakeTimeout)
}
