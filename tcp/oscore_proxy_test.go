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
	"github.com/plgd-dev/go-coap/v3/net/responsewriter"
	"github.com/plgd-dev/go-coap/v3/options"
	"github.com/plgd-dev/go-coap/v3/tcp"
	"github.com/plgd-dev/go-coap/v3/tcp/client"
	tcpServer "github.com/plgd-dev/go-coap/v3/tcp/server"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// With WithOSCOREProxy the handler gets a protected request as it was received,
// and its response, here with an OSCORE option of its own, is sent unchanged.
// Another unknown critical option is still refused, and so is the OSCORE option
// without WithOSCOREProxy.
func TestOSCOREProxyPassesProtectedRequestToHandler(t *testing.T) {
	requestOption := []byte{0x09, 0x00, 'x'}
	ciphertext := []byte("ciphertext")
	for _, test := range []struct {
		name    string
		opts    []tcpServer.Option
		unknown bool
		want    codes.Code
	}{
		{name: "proxy", opts: []tcpServer.Option{options.WithOSCOREProxy()}, want: codes.Changed},
		{name: "proxy, other critical option", opts: []tcpServer.Option{options.WithOSCOREProxy()}, unknown: true, want: codes.BadOption},
		{name: "no proxy", want: codes.BadOption},
	} {
		t.Run(test.name, func(t *testing.T) {
			listener, err := coapNet.NewTCPListener("tcp", "127.0.0.1:0")
			require.NoError(t, err)
			defer func() { _ = listener.Close() }()
			server := tcp.NewServer(append(test.opts, options.WithHandlerFunc(func(w *responsewriter.ResponseWriter[*client.Conn], r *pool.Message) {
				option, errO := r.GetOptionBytes(message.OSCORE)
				if errO != nil {
					t.Errorf("unexpected error: %v", errO)
					return
				}
				assert.Equal(t, requestOption, option)
				body, errB := r.ReadBody()
				if errB != nil {
					t.Errorf("unexpected error: %v", errB)
					return
				}
				assert.NoError(t, w.SetResponse(codes.Changed, message.AppOctets, bytes.NewReader(body),
					message.Option{ID: message.OSCORE, Value: []byte{}}))
			}))...)
			served := make(chan error, 1)
			go func() { served <- server.Serve(listener) }()
			defer func() {
				server.Stop()
				require.NoError(t, <-served)
			}()
			cc, err := tcp.Dial(listener.Addr().String())
			require.NoError(t, err)
			defer func() { require.NoError(t, cc.Close()) }()

			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			req, err := cc.NewPostRequest(ctx, "/", message.AppOctets, bytes.NewReader(ciphertext))
			require.NoError(t, err)
			defer cc.ReleaseMessage(req)
			req.SetOptionBytes(message.OSCORE, requestOption)
			if test.unknown {
				req.AddOptionBytes(message.OptionID(1001), nil)
			}
			resp, err := cc.Do(req)
			require.NoError(t, err)
			defer cc.ReleaseMessage(resp)
			require.Equal(t, test.want, resp.Code())
			if test.want != codes.Changed {
				return
			}
			require.True(t, resp.HasOption(message.OSCORE))
			body, err := resp.ReadBody()
			require.NoError(t, err)
			require.Equal(t, ciphertext, body)
		})
	}
}
