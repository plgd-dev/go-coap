package tcp_test

import (
	"bytes"
	"context"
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
	tcpserver "github.com/plgd-dev/go-coap/v3/tcp/server"
	"github.com/stretchr/testify/require"
)

// When a connection is dialled with the context of a protected request, the
// requests it receives get neither the identity nor the exchange of that
// request.
func TestOSCORETCPRequestStateNotInheritedByDialledConnection(t *testing.T) {
	serve := func(t *testing.T, opts ...tcpserver.Option) string {
		t.Helper()
		listener, err := coapNet.NewTCPListener("tcp", "127.0.0.1:0")
		require.NoError(t, err)
		server := tcp.NewServer(opts...)
		serverDone := make(chan error, 1)
		go func() { serverDone <- server.Serve(listener) }()
		t.Cleanup(func() {
			server.Stop()
			require.NoError(t, <-serverDone)
		})
		return listener.Addr().String()
	}
	for _, test := range []struct {
		name string
		opts []tcp.Option
	}{
		{name: "no processor"},
		{name: "plaintext allowed", opts: []tcp.Option{
			options.WithOSCORE(newTCPOSCOREProcessor(t, "gateway", "sensor", true)),
		}},
	} {
		t.Run(test.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			sensors := make(chan *client.Conn, 1)
			sensorAddr := serve(t, options.WithOnNewConn(func(cc *client.Conn) { sensors <- cc }))
			handled := make(chan oscore.RequestInfo, 1)
			reset := make(chan codes.Code, 1)
			gatewayAddr := serve(t,
				options.WithOSCORE(newTCPOSCOREProcessor(t, "server", "client", false)),
				options.WithHandlerFunc(func(w *responsewriter.ResponseWriter[*client.Conn], r *pool.Message) {
					defer close(reset)
					cc, err := tcp.Dial(sensorAddr, append(test.opts,
						options.WithContext(r.Context()),
						options.WithHandlerFunc(func(w *responsewriter.ResponseWriter[*client.Conn], r *pool.Message) {
							info, _ := oscore.RequestInfoFromContext(r.Context())
							handled <- info
							_ = w.SetResponse(codes.Forbidden, message.TextPlain, nil)
						}))...)
					if err != nil {
						t.Errorf("dial sensor: %v", err)
						return
					}
					defer func() { _ = cc.Close() }()
					resp, err := (<-sensors).Post(ctx, "/reset", message.TextPlain, nil)
					if err != nil {
						t.Errorf("plaintext request: %v", err)
						return
					}
					reset <- resp.Code()
					_ = w.SetResponse(codes.Content, message.TextPlain, bytes.NewReader([]byte("read")))
				}),
			)

			operator, err := tcp.Dial(gatewayAddr,
				options.WithOSCORE(newTCPOSCOREProcessor(t, "client", "server", false)))
			require.NoError(t, err)
			defer func() { require.NoError(t, operator.Close()) }()
			resp, err := operator.Get(ctx, "/read")
			require.NoError(t, err)
			require.Equal(t, codes.Content, resp.Code())
			require.Equal(t, codes.Forbidden, <-reset, "reply protected for another exchange")
			info := <-handled
			require.False(t, info.Protected, "plaintext request labelled as protected")
			require.Empty(t, info.RecipientID)
		})
	}
}
