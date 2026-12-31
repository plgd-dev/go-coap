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
	"github.com/plgd-dev/go-coap/v3/net/blockwise"
	"github.com/plgd-dev/go-coap/v3/net/responsewriter"
	"github.com/plgd-dev/go-coap/v3/options"
	"github.com/plgd-dev/go-coap/v3/udp"
	"github.com/plgd-dev/go-coap/v3/udp/client"
	"github.com/plgd-dev/go-coap/v3/udp/server"
	"github.com/stretchr/testify/require"
)

// Block-wise transfer acknowledges the last block of a request. A Block1 that
// the handler put in its response, e.g. as it copied the options of another
// one, does not take its place (RFC 7959 section 2.3).
func TestResponseBlock1OfHandlerDoesNotHideFinalResponse(t *testing.T) {
	copied := message.Option{ID: message.Block1, Value: []byte{0x0e}} // NUM 0, M 1, 1024 bytes
	for _, test := range []struct {
		name                     string
		size                     int
		separate                 bool
		oscore                   bool
		serverOuter, clientOuter bool
	}{
		{name: "one message"},
		{name: "large", size: 2500},
		{name: "separate", separate: true},
		{name: "separate Block2", size: 2500, separate: true},
		{name: "OSCORE inner", oscore: true},
		{name: "OSCORE inner Block2", oscore: true, size: 2500},
		{name: "OSCORE outer", oscore: true, serverOuter: true, clientOuter: true},
		{name: "OSCORE outer Block2", oscore: true, size: 2500, serverOuter: true, clientOuter: true},
		{name: "OSCORE inner to outer", oscore: true, serverOuter: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			body := bytes.Repeat([]byte{'x'}, test.size)
			serverOpts := []server.Option{
				options.WithHandlerFunc(func(w *responsewriter.ResponseWriter[*client.Conn], r *pool.Message) {
					if !test.separate {
						if errS := w.SetResponse(codes.Changed, message.AppOctets, bytes.NewReader(body), copied); errS != nil {
							t.Errorf("set response: %v", errS)
						}
						return
					}
					resp := w.Conn().AcquireMessage(w.Conn().Context())
					defer w.Conn().ReleaseMessage(resp)
					resp.SetCode(codes.Changed)
					resp.SetToken(r.Token())
					resp.SetType(message.NonConfirmable)
					resp.ResetOptionsTo(message.Options{copied})
					resp.SetBody(bytes.NewReader(body))
					if errW := w.Conn().WriteMessage(resp); errW != nil {
						t.Errorf("write response: %v", errW)
					}
				}),
			}
			var clientOpts []udp.Option
			if test.oscore {
				serverOpts = append(serverOpts, options.WithOSCORE(newUDPOSCOREProcessor(t, "server", "client", false)))
				clientOpts = append(clientOpts, options.WithOSCORE(newUDPOSCOREProcessor(t, "client", "server", false)))
			}
			if test.serverOuter {
				serverOpts = append(serverOpts, options.WithOSCOREOuterBlockwise())
			}
			if test.clientOuter {
				clientOpts = append(clientOpts, options.WithOSCOREOuterBlockwise())
			}
			listener, err := coapNet.NewListenUDP("udp", "127.0.0.1:0")
			require.NoError(t, err)
			s := udp.NewServer(serverOpts...)
			serverDone := make(chan error, 1)
			go func() { serverDone <- s.Serve(listener) }()
			defer func() {
				s.Stop()
				require.NoError(t, <-serverDone)
			}()
			cc, err := udp.Dial(listener.LocalAddr().String(), clientOpts...)
			require.NoError(t, err)
			defer func() { require.NoError(t, cc.Close()) }()
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()

			response, err := cc.Put(ctx, "/", message.AppOctets, bytes.NewReader(make([]byte, 2500)))
			require.NoError(t, err)
			defer cc.ReleaseMessage(response)
			require.Equal(t, codes.Changed, response.Code())
			require.False(t, response.HasOption(message.Block1))
			got, err := response.ReadBody()
			require.NoError(t, err)
			require.Len(t, got, test.size)
		})
	}
}

func TestReceivedResponseCarriesNoBlock1(t *testing.T) {
	for _, code := range []codes.Code{codes.ResponseClassMin, codes.Changed, codes.BadRequest} {
		t.Run(code.String(), func(t *testing.T) {
			listener, err := coapNet.NewListenUDP("udp", "127.0.0.1:0")
			require.NoError(t, err)
			// Block-wise is off on the peer, so the option its handler sets is sent as is.
			s := udp.NewServer(
				options.WithBlockwise(false, blockwise.SZX1024, time.Second),
				options.WithHandlerFunc(func(w *responsewriter.ResponseWriter[*client.Conn], _ *pool.Message) {
					if errS := w.SetResponse(code, message.TextPlain, nil, message.Option{ID: message.Block1, Value: []byte{0x0e}}); errS != nil {
						t.Errorf("set response: %v", errS)
					}
				}),
			)
			serverDone := make(chan error, 1)
			go func() { serverDone <- s.Serve(listener) }()
			defer func() {
				s.Stop()
				require.NoError(t, <-serverDone)
			}()
			cc, err := udp.Dial(listener.LocalAddr().String())
			require.NoError(t, err)
			defer func() { require.NoError(t, cc.Close()) }()
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()

			response, err := cc.Post(ctx, "/", message.TextPlain, nil)
			require.NoError(t, err)
			defer cc.ReleaseMessage(response)
			require.Equal(t, code, response.Code())
			require.False(t, response.HasOption(message.Block1))
		})
	}
}
