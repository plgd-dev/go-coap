package dtls_test

import (
	"bytes"
	"context"
	"sync/atomic"
	"testing"
	"time"

	"github.com/plgd-dev/go-coap/v3/dtls"
	"github.com/plgd-dev/go-coap/v3/message"
	"github.com/plgd-dev/go-coap/v3/message/codes"
	"github.com/plgd-dev/go-coap/v3/message/pool"
	coapNet "github.com/plgd-dev/go-coap/v3/net"
	"github.com/plgd-dev/go-coap/v3/net/blockwise"
	"github.com/plgd-dev/go-coap/v3/net/responsewriter"
	"github.com/plgd-dev/go-coap/v3/options"
	"github.com/plgd-dev/go-coap/v3/udp/client"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestServerRejectsBlock1BodyAboveConfiguredLimit(t *testing.T) {
	listener, err := coapNet.NewDTLSListener("udp", "127.0.0.1:0", testOSCOREDTLSServerOptions())
	require.NoError(t, err)
	var handlerCalls atomic.Int32
	server := dtls.NewServer(
		options.WithBlockwise(true, blockwise.SZX16, time.Second*10),
		options.WithBlockwiseMaxReceiveBodySize(32),
		options.WithHandlerFunc(func(w *responsewriter.ResponseWriter[*client.Conn], _ *pool.Message) {
			handlerCalls.Add(1)
			assert.NoError(t, w.SetResponse(codes.Changed, message.TextPlain, nil))
		}),
	)
	serverDone := make(chan error, 1)
	go func() { serverDone <- server.Serve(listener) }()
	defer func() {
		server.Stop()
		select {
		case serverErr := <-serverDone:
			require.NoError(t, serverErr)
		case <-time.After(5 * time.Second):
			require.Fail(t, "DTLS server did not stop")
		}
	}()

	cc, err := dtls.Dial(listener.Addr().String(), testOSCOREDTLSClientOptions(),
		options.WithBlockwise(true, blockwise.SZX16, time.Second*10))
	require.NoError(t, err)
	defer func() { require.NoError(t, cc.Close()) }()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	resp, err := cc.Post(ctx, "/upload", message.AppOctets, bytes.NewReader(bytes.Repeat([]byte{1}, 64)))
	require.NoError(t, err)
	defer cc.ReleaseMessage(resp)
	require.Equal(t, codes.RequestEntityTooLarge, resp.Code())
	size1, err := resp.GetOptionUint32(message.Size1)
	require.NoError(t, err)
	require.Equal(t, uint32(32), size1, "4.13 must carry the limit in Size1 (RFC 7959 section 2.9.3)")
	require.Zero(t, handlerCalls.Load(), "oversized Block1 body must not reach the application")
}
