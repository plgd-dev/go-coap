package tcp_test

import (
	"bytes"
	"context"
	"io"
	"testing"
	"time"

	"github.com/plgd-dev/go-coap/v3/message"
	"github.com/plgd-dev/go-coap/v3/message/codes"
	"github.com/plgd-dev/go-coap/v3/message/pool"
	coapNet "github.com/plgd-dev/go-coap/v3/net"
	"github.com/plgd-dev/go-coap/v3/net/oscore"
	"github.com/plgd-dev/go-coap/v3/net/responsewriter"
	"github.com/plgd-dev/go-coap/v3/options"
	"github.com/plgd-dev/go-coap/v3/tcp"
	"github.com/plgd-dev/go-coap/v3/tcp/client"
	"github.com/stretchr/testify/require"
)

// TestOSCORETCPPlaintextAllowlist sends an EDHOC message_1 without OSCORE
// between endpoints that hold a context and require OSCORE for everything
// else.
func TestOSCORETCPPlaintextAllowlist(t *testing.T) {
	clientContext, serverContext := newTCPOSCOREContextPair(t, "client", "server")
	newProcessor := func(securityContext *oscore.Context) *oscore.Processor {
		processor, err := oscore.NewProcessor(oscore.ProcessorConfig{
			Contexts:           []*oscore.Context{securityContext},
			PlaintextAllowlist: oscore.IsWellKnownEDHOC,
		})
		require.NoError(t, err)
		return processor
	}
	listener, err := coapNet.NewTCPListener("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	server := tcp.NewServer(
		options.WithOSCORE(newProcessor(serverContext)),
		options.WithHandlerFunc(func(w *responsewriter.ResponseWriter[*client.Conn], r *pool.Message) {
			info, _ := oscore.RequestInfoFromContext(r.Context())
			body, _ := r.ReadBody()
			reply := []byte("protected")
			if !info.Protected {
				reply = append([]byte("plaintext:"), body...)
			}
			if setErr := w.SetResponse(codes.Changed, message.AppOctets, bytes.NewReader(reply)); setErr != nil {
				t.Errorf("set response: %v", setErr)
			}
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
	cc, err := tcp.Dial(listener.Addr().String(), options.WithOSCORE(newProcessor(clientContext)))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, cc.Close()) })

	for _, test := range []struct {
		path string
		want string
	}{
		{path: "/.well-known/edhoc", want: "plaintext:message_1"},
		{path: "/resource", want: "protected"},
	} {
		t.Run(test.path, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
			defer cancel()
			resp, err := cc.Post(ctx, test.path, message.AppCBOR, bytes.NewReader([]byte("message_1")))
			require.NoError(t, err)
			require.Equal(t, codes.Changed, resp.Code())
			body, err := io.ReadAll(resp.Body())
			require.NoError(t, err)
			require.Equal(t, test.want, string(body))
		})
	}
}
