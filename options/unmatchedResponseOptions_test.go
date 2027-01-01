package options_test

import (
	"testing"

	dtlsServer "github.com/plgd-dev/go-coap/v3/dtls/server"
	"github.com/plgd-dev/go-coap/v3/message/pool"
	"github.com/plgd-dev/go-coap/v3/net/responsewriter"
	"github.com/plgd-dev/go-coap/v3/options"
	"github.com/plgd-dev/go-coap/v3/udp/client"
	udpServer "github.com/plgd-dev/go-coap/v3/udp/server"
	"github.com/stretchr/testify/require"
)

func TestUnmatchedResponseHandlerOption(t *testing.T) {
	opt := options.WithUnmatchedResponseHandler(func(*responsewriter.ResponseWriter[*client.Conn], *pool.Message) bool { return true })
	udpCfg := udpServer.Config{}
	dtlsCfg := dtlsServer.Config{}
	clientCfg := client.Config{}
	opt.UDPServerApply(&udpCfg)
	opt.DTLSServerApply(&dtlsCfg)
	opt.UDPClientApply(&clientCfg)
	require.True(t, udpCfg.UnmatchedResponseHandler(nil, nil))
	require.True(t, dtlsCfg.UnmatchedResponseHandler(nil, nil))
	require.True(t, clientCfg.UnmatchedResponseHandler(nil, nil))
}
