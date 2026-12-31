package dtls_test

import (
	"bytes"
	"context"
	"strconv"
	"testing"
	"time"

	"github.com/plgd-dev/go-coap/v3/dtls"
	"github.com/plgd-dev/go-coap/v3/internal/testutil/plaintextresponse"
	"github.com/plgd-dev/go-coap/v3/message"
	"github.com/plgd-dev/go-coap/v3/message/codes"
	"github.com/plgd-dev/go-coap/v3/message/pool"
	coapNet "github.com/plgd-dev/go-coap/v3/net"
	"github.com/plgd-dev/go-coap/v3/net/blockwise"
	"github.com/plgd-dev/go-coap/v3/net/responsewriter"
	"github.com/plgd-dev/go-coap/v3/options"
	"github.com/plgd-dev/go-coap/v3/udp/client"
	"github.com/stretchr/testify/require"
)

// TestOSCOREDTLSPlaintextResponseWithoutExchangeIsNotDelivered checks that a
// plaintext response that arrives after a response was verified, but before it
// is delivered or the next block is requested, answers no protected request.
func TestOSCOREDTLSPlaintextResponseWithoutExchangeIsNotDelivered(t *testing.T) {
	for _, allow := range []bool{false, true} {
		t.Run("allowed="+strconv.FormatBool(allow), func(t *testing.T) {
			testOSCOREDTLSPlaintextResponseWithoutExchange(t, allow)
		})
	}
}

func testOSCOREDTLSPlaintextResponseWithoutExchange(t *testing.T, allow bool) {
	t.Helper()
	listener, err := coapNet.NewDTLSListener("udp", "127.0.0.1:0", testOSCOREDTLSServerOptions())
	require.NoError(t, err)
	genuine := bytes.Repeat([]byte("genuine "), 320)
	server := dtls.NewServer(
		options.WithOSCORE(newDTLSOSCOREProcessor(t, "server", "client")),
		options.WithBlockwise(true, blockwise.SZX512, 5*time.Second),
		options.WithHandlerFunc(func(w *responsewriter.ResponseWriter[*client.Conn], _ *pool.Message) {
			if errS := w.SetResponse(codes.Content, message.AppOctets, bytes.NewReader(genuine)); errS != nil {
				t.Errorf("set response: %v", errS)
			}
		}),
	)
	serverDone := make(chan error, 1)
	go func() { serverDone <- server.Serve(listener) }()
	defer func() {
		server.Stop()
		require.NoError(t, <-serverDone)
	}()
	injector := &plaintextresponse.Injector{}
	cc, err := dtls.Dial(listener.Addr().String(), testOSCOREDTLSClientOptions(),
		options.WithOSCORE(newDTLSOSCOREProcessor(t, "client", "server", allow)),
		options.WithBlockwise(true, blockwise.SZX512, 5*time.Second),
		options.WithErrors(injector.Errors),
		options.WithProcessReceivedMessageFunc(injector.Process),
	)
	require.NoError(t, err)
	defer func() { require.NoError(t, cc.Close()) }()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	for _, do := range []func() (*pool.Message, error){
		func() (*pool.Message, error) { return cc.Get(ctx, "/large") },
		func() (*pool.Message, error) {
			return cc.Post(ctx, "/large", message.AppOctets, bytes.NewReader(genuine))
		},
	} {
		resp, errD := do()
		require.NoError(t, errD)
		body, errB := resp.ReadBody()
		require.NoError(t, errB)
		require.Equal(t, string(genuine), string(body))
		cc.ReleaseMessage(resp)
	}
	require.Positive(t, injector.Sent())
	if !allow {
		require.Equal(t, injector.Sent(), injector.Refused())
	}
}
