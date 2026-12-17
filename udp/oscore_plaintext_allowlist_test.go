package udp_test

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
	"github.com/plgd-dev/go-coap/v3/udp"
	"github.com/plgd-dev/go-coap/v3/udp/client"
	udpServer "github.com/plgd-dev/go-coap/v3/udp/server"
	"github.com/stretchr/testify/require"
)

// TestOSCOREUDPPlaintextAllowlist sends an EDHOC message_1 without OSCORE
// between endpoints that hold a context and require OSCORE for everything
// else.
func TestOSCOREUDPPlaintextAllowlist(t *testing.T) {
	t.Run("blockwise", func(t *testing.T) { testOSCOREUDPPlaintextAllowlist(t, false) })
	t.Run("outer blockwise", func(t *testing.T) { testOSCOREUDPPlaintextAllowlist(t, true) })
}

func testOSCOREUDPPlaintextAllowlist(t *testing.T, outerBlockwise bool) {
	clientContext, serverContext := newUDPOSCOREContextPair(t, "client", "server")
	newProcessor := func(securityContext *oscore.Context) *oscore.Processor {
		processor, err := oscore.NewProcessor(oscore.ProcessorConfig{
			Contexts:           []*oscore.Context{securityContext},
			PlaintextAllowlist: oscore.IsWellKnownEDHOC,
		})
		require.NoError(t, err)
		return processor
	}
	listener, err := coapNet.NewListenUDP("udp", "127.0.0.1:0")
	require.NoError(t, err)
	serverOptions := []udpServer.Option{options.WithOSCORE(newProcessor(serverContext))}
	clientOptions := []udp.Option{options.WithOSCORE(newProcessor(clientContext))}
	if outerBlockwise {
		serverOptions = append(serverOptions, options.WithOSCOREOuterBlockwise())
		clientOptions = append(clientOptions, options.WithOSCOREOuterBlockwise())
	}
	server := udp.NewServer(append(serverOptions,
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
	)...)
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

	t.Run("reused message", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		request, err := cc.NewPostRequest(ctx, "/.well-known/edhoc", message.AppCBOR, bytes.NewReader([]byte("message_1")))
		require.NoError(t, err)
		defer cc.ReleaseMessage(request)
		resp, err := cc.Do(request)
		require.NoError(t, err)
		cc.ReleaseMessage(resp)
		require.NoError(t, request.SetPath("/resource"))
		request.SetBody(bytes.NewReader([]byte("reused")))
		token, err := message.GetToken()
		require.NoError(t, err)
		request.SetToken(token)
		request.SetMessageID(cc.GetMessageID())
		resp, err = cc.Do(request)
		require.NoError(t, err)
		defer cc.ReleaseMessage(resp)
		body, err := io.ReadAll(resp.Body())
		require.NoError(t, err)
		require.Equal(t, "protected", string(body))
	})
}
