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
// they keep the sequence number the transport gave them.
func TestOSCOREUDPMessagesKeepSequence(t *testing.T) {
	listener, err := coapNet.NewListenUDP("udp", "127.0.0.1:0")
	require.NoError(t, err)
	requestSequence := make(chan uint64, 1)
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

	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	req, err := cc.NewGetRequest(ctx, "/a")
	require.NoError(t, err)
	defer cc.ReleaseMessage(req)
	resp, err := cc.Do(req)
	require.NoError(t, err)
	defer cc.ReleaseMessage(resp)
	require.Equal(t, codes.Content, resp.Code())
	require.Positive(t, resp.Sequence(), "the response keeps its sequence number")
	select {
	case seq := <-requestSequence:
		require.Positive(t, seq, "the request keeps its sequence number")
	case <-time.After(5 * time.Second):
		require.Fail(t, "the handler did not run")
	}
}
