package tcp_test

import (
	"bytes"
	"testing"
	"time"

	"github.com/plgd-dev/go-coap/v3/internal/testutil/oscorederegistration"
	"github.com/plgd-dev/go-coap/v3/message"
	"github.com/plgd-dev/go-coap/v3/message/codes"
	"github.com/plgd-dev/go-coap/v3/message/pool"
	coapNet "github.com/plgd-dev/go-coap/v3/net"
	"github.com/plgd-dev/go-coap/v3/net/blockwise"
	"github.com/plgd-dev/go-coap/v3/net/oscore"
	"github.com/plgd-dev/go-coap/v3/net/responsewriter"
	"github.com/plgd-dev/go-coap/v3/options"
	"github.com/plgd-dev/go-coap/v3/tcp"
	"github.com/plgd-dev/go-coap/v3/tcp/client"
	"github.com/stretchr/testify/require"
)

// The deregistration of an observation is protected with the context that
// protected its registration, in every message it is sent in.
func TestOSCORETCPDeregistrationUsesContextOfRegistration(t *testing.T) {
	// A body of 5 blocks, and a response of 2.
	body, response := bytes.Repeat([]byte("q"), 300), bytes.Repeat([]byte("r"), 100)
	t.Run("GET", func(t *testing.T) {
		oscorederegistration.Run(t, oscorederegistration.Config{
			Response: response, Messages: 2, Start: startOSCOREDeregistrationTCP,
		})
	})
	t.Run("FETCH in Block1 blocks", func(t *testing.T) {
		oscorederegistration.Run(t, oscorederegistration.Config{
			Body: body, Response: response, Messages: 6, Start: startOSCOREDeregistrationTCP,
		})
	})
}

// announceBlockwise tells the peer of cc in a CSM that cc supports block-wise
// transfers (RFC 8323 section 5.3.2), which the peer then uses.
func announceBlockwise(t *testing.T, cc *client.Conn) {
	csm := cc.AcquireMessage(cc.Context())
	defer cc.ReleaseMessage(csm)
	csm.SetCode(codes.CSM)
	csm.SetOptionBytes(message.TCPBlockWiseTransfer, nil)
	if err := cc.Session().WriteMessage(csm); err != nil {
		t.Errorf("write CSM: %v", err)
	}
}

func startOSCOREDeregistrationTCP(t *testing.T, peer *oscorederegistration.Peer, serverProcessor, clientProcessor *oscore.Processor) oscorederegistration.Conn {
	listener, err := coapNet.NewTCPListener("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	server := tcp.NewServer(
		options.WithOSCORE(serverProcessor),
		options.WithBlockwise(true, blockwise.SZX64, 5*time.Second),
		options.WithOnNewConn(func(cc *client.Conn) { announceBlockwise(t, cc) }),
		options.WithRequestMonitor(func(_ *client.Conn, req *pool.Message) (bool, error) {
			peer.Monitor(req)
			return false, nil
		}),
		options.WithHandlerFunc(func(w *responsewriter.ResponseWriter[*client.Conn], req *pool.Message) {
			oscorederegistration.Handle(t, peer, w, req)
		}),
	)
	serverDone := make(chan error, 1)
	go func() { serverDone <- server.Serve(listener) }()
	t.Cleanup(func() {
		server.Stop()
		select {
		case serverErr := <-serverDone:
			require.NoError(t, serverErr)
		case <-time.After(5 * time.Second):
			require.Fail(t, "TCP server did not stop")
		}
	})
	cc, err := tcp.Dial(listener.Addr().String(),
		options.WithOSCORE(clientProcessor),
		options.WithBlockwise(true, blockwise.SZX64, 5*time.Second),
	)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, cc.Close()) })
	announceBlockwise(t, cc)
	// The pong follows the CSM of the server.
	require.NoError(t, cc.Ping(t.Context()))
	return cc
}
