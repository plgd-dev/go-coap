package udp_test

import (
	"bytes"
	"testing"
	"time"

	"github.com/plgd-dev/go-coap/v3/internal/testutil/oscorederegistration"
	"github.com/plgd-dev/go-coap/v3/message/pool"
	coapNet "github.com/plgd-dev/go-coap/v3/net"
	"github.com/plgd-dev/go-coap/v3/net/blockwise"
	"github.com/plgd-dev/go-coap/v3/net/oscore"
	"github.com/plgd-dev/go-coap/v3/net/responsewriter"
	"github.com/plgd-dev/go-coap/v3/options"
	"github.com/plgd-dev/go-coap/v3/udp"
	"github.com/plgd-dev/go-coap/v3/udp/client"
	udpServer "github.com/plgd-dev/go-coap/v3/udp/server"
	"github.com/stretchr/testify/require"
)

// The deregistration of an observation is protected with the context that
// protected its registration, in every message it is sent in.
func TestOSCOREUDPDeregistrationUsesContextOfRegistration(t *testing.T) {
	// A body of 5 blocks, and a response of 2.
	body, response := bytes.Repeat([]byte("q"), 300), bytes.Repeat([]byte("r"), 100)
	for _, test := range []struct {
		name string
		cfg  oscorederegistration.Config
	}{
		{name: "GET", cfg: oscorederegistration.Config{
			Response: response, Messages: 2,
			Start: startOSCOREDeregistrationUDP(options.QBlockwiseDisabled, false),
		}},
		{name: "FETCH in Block1 blocks", cfg: oscorederegistration.Config{
			Body: body, Response: response, Messages: 6,
			Start: startOSCOREDeregistrationUDP(options.QBlockwiseDisabled, false),
		}},
		{name: "FETCH with Outer Block-wise", cfg: oscorederegistration.Config{
			Body: body[:10], Messages: 1,
			Start: startOSCOREDeregistrationUDP(options.QBlockwiseDisabled, true),
		}},
		{name: "FETCH in Q-Block1 blocks", cfg: oscorederegistration.Config{
			Body: body, Messages: 5,
			Start: startOSCOREDeregistrationUDP(options.QBlockwiseOnly, false),
		}},
	} {
		t.Run(test.name, func(t *testing.T) { oscorederegistration.Run(t, test.cfg) })
	}
}

func startOSCOREDeregistrationUDP(clientQBlock options.QBlockwiseMode, outerBlockwise bool) oscorederegistration.Transport {
	return func(t *testing.T, peer *oscorederegistration.Peer, serverProcessor, clientProcessor *oscore.Processor) oscorederegistration.Conn {
		listener, err := coapNet.NewListenUDP("udp", "127.0.0.1:0")
		require.NoError(t, err)
		serverQBlock := options.QBlockwiseDisabled
		if clientQBlock != options.QBlockwiseDisabled {
			serverQBlock = options.QBlockwiseAuto
		}
		serverOptions := []udpServer.Option{
			options.WithOSCORE(serverProcessor),
			options.WithQBlockwise(serverQBlock),
			options.WithBlockwise(true, blockwise.SZX64, 5*time.Second),
			options.WithRequestMonitor(func(_ *client.Conn, req *pool.Message) (bool, error) {
				peer.Monitor(req)
				return false, nil
			}),
			options.WithHandlerFunc(func(w *responsewriter.ResponseWriter[*client.Conn], req *pool.Message) {
				oscorederegistration.Handle(t, peer, w, req)
			}),
		}
		clientOptions := []udp.Option{
			options.WithOSCORE(clientProcessor),
			options.WithQBlockwise(clientQBlock),
			options.WithBlockwise(true, blockwise.SZX64, 5*time.Second),
		}
		if outerBlockwise {
			serverOptions = append(serverOptions, options.WithOSCOREOuterBlockwise())
			clientOptions = append(clientOptions, options.WithOSCOREOuterBlockwise())
		}
		server := udp.NewServer(serverOptions...)
		serverDone := make(chan error, 1)
		go func() { serverDone <- server.Serve(listener) }()
		t.Cleanup(func() {
			server.Stop()
			select {
			case serverErr := <-serverDone:
				require.NoError(t, serverErr)
			case <-time.After(5 * time.Second):
				require.Fail(t, "UDP server did not stop")
			}
		})
		cc, err := udp.Dial(listener.LocalAddr().String(), clientOptions...)
		require.NoError(t, err)
		t.Cleanup(func() { require.NoError(t, cc.Close()) })
		return cc
	}
}
