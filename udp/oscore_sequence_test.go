package udp_test

import (
	"bytes"
	"context"
	"testing"
	"time"

	"github.com/plgd-dev/go-coap/v3/message"
	"github.com/plgd-dev/go-coap/v3/message/codes"
	"github.com/plgd-dev/go-coap/v3/message/pool"
	coapNet "github.com/plgd-dev/go-coap/v3/net"
	"github.com/plgd-dev/go-coap/v3/net/responsewriter"
	"github.com/plgd-dev/go-coap/v3/options"
	"github.com/plgd-dev/go-coap/v3/udp"
	"github.com/plgd-dev/go-coap/v3/udp/client"
	"github.com/stretchr/testify/require"
)

// An OSCORE request and response are replaced by their plaintext on receipt;
// they keep the sequence number the transport gave them, so two requests on
// one connection reach the handler, and their responses reach the client,
// with strictly increasing sequence numbers.
func TestOSCOREUDPMessagesKeepSequence(t *testing.T) {
	listener, err := coapNet.NewListenUDP("udp", "127.0.0.1:0")
	require.NoError(t, err)
	requestSequence := make(chan uint64, 2)
	server := udp.NewServer(
		options.WithOSCORE(newUDPOSCOREProcessor(t, "server", "client", false)),
		options.WithHandlerFunc(func(w *responsewriter.ResponseWriter[*client.Conn], req *pool.Message) {
			select {
			case requestSequence <- req.Sequence():
			default:
			}
			if errS := w.SetResponse(codes.Content, message.TextPlain, bytes.NewReader([]byte("ok"))); errS != nil {
				t.Errorf("set response: %v", errS)
			}
		}),
	)
	serverDone := make(chan error, 1)
	go func() { serverDone <- server.Serve(listener) }()
	t.Cleanup(func() {
		server.Stop()
		select {
		case errS := <-serverDone:
			require.NoError(t, errS)
		case <-time.After(5 * time.Second):
			require.Fail(t, "server did not stop")
		}
	})

	cc, err := udp.Dial(listener.LocalAddr().String(), options.WithOSCORE(newUDPOSCOREProcessor(t, "client", "server", false)))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, cc.Close()) })

	responseSequences := make([]uint64, 0, 2)
	for range 2 {
		func() {
			ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
			defer cancel()
			req, errR := cc.NewGetRequest(ctx, "/a")
			require.NoError(t, errR)
			defer cc.ReleaseMessage(req)
			resp, errR := cc.Do(req)
			require.NoError(t, errR)
			defer cc.ReleaseMessage(resp)
			require.Equal(t, codes.Content, resp.Code())
			responseSequences = append(responseSequences, resp.Sequence())
		}()
	}
	require.Positive(t, responseSequences[0], "the response keeps its sequence number")
	require.Greater(t, responseSequences[1], responseSequences[0], "the responses keep increasing sequence numbers")

	requestSequences := make([]uint64, 0, 2)
	for range 2 {
		select {
		case seq := <-requestSequence:
			requestSequences = append(requestSequences, seq)
		case <-time.After(5 * time.Second):
			require.Fail(t, "the handler did not run")
		}
	}
	require.Positive(t, requestSequences[0], "the request keeps its sequence number")
	require.Greater(t, requestSequences[1], requestSequences[0], "the requests keep increasing sequence numbers")
}
