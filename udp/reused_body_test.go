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
	"github.com/stretchr/testify/require"
)

// A server that reuses the buffer of a response as soon as it was written still
// sends all blocks of that response.
func TestBlock2ResponseFromReusedBuffer(t *testing.T) {
	want := bytes.Repeat([]byte("0123456789abcde"), 300)
	for _, test := range []struct {
		name    string
		respond func(w *responsewriter.ResponseWriter[*client.Conn], req *pool.Message, body []byte) error
	}{
		{
			name: "WriteMessage",
			respond: func(w *responsewriter.ResponseWriter[*client.Conn], req *pool.Message, body []byte) error {
				defer clear(body)
				resp := w.Conn().AcquireMessage(req.Context())
				defer w.Conn().ReleaseMessage(resp)
				resp.SetCode(codes.Content)
				resp.SetToken(req.Token())
				resp.SetContentFormat(message.AppOctets)
				resp.SetBody(bytes.NewReader(body))
				return w.Conn().WriteMessage(resp)
			},
		},
		{
			name: "AfterWrite",
			respond: func(w *responsewriter.ResponseWriter[*client.Conn], req *pool.Message, body []byte) error {
				responsewriter.AfterWrite(req.Context(), func() { clear(body) })
				return w.SetResponse(codes.Content, message.AppOctets, bytes.NewReader(body))
			},
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			listener, err := coapNet.NewListenUDP("udp", "127.0.0.1:0")
			require.NoError(t, err)
			defer func() { require.NoError(t, listener.Close()) }()
			server := udp.NewServer(
				options.WithBlockwise(true, blockwise.SZX1024, 5*time.Second),
				options.WithHandlerFunc(func(w *responsewriter.ResponseWriter[*client.Conn], req *pool.Message) {
					if errR := test.respond(w, req, bytes.Clone(want)); errR != nil {
						t.Errorf("cannot respond: %v", errR)
					}
				}),
			)
			served := make(chan error, 1)
			go func() { served <- server.Serve(listener) }()
			defer func() {
				server.Stop()
				require.NoError(t, <-served)
			}()

			cc, err := udp.Dial(listener.LocalAddr().String(), options.WithBlockwise(true, blockwise.SZX1024, 5*time.Second))
			require.NoError(t, err)
			defer func() { require.NoError(t, cc.Close()) }()
			ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
			defer cancel()
			resp, err := cc.Get(ctx, "/state")
			require.NoError(t, err)
			defer cc.ReleaseMessage(resp)
			got, err := resp.ReadBody()
			require.NoError(t, err)
			require.Equal(t, want, got)
		})
	}
}
