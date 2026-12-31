package udp_test

import (
	"bytes"
	"context"
	"net"
	"sync"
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
	"github.com/stretchr/testify/require"
)

// When a connection is dialled with the context of a protected request, the
// requests it receives get neither the identity nor the exchange of that
// request.
func TestOSCOREUDPRequestStateNotInheritedByDialledConnection(t *testing.T) {
	for _, test := range []struct {
		name     string
		opts     []udp.Option
		rejected bool
	}{
		{name: "no processor"},
		{name: "plaintext allowed", opts: []udp.Option{
			options.WithOSCORE(newUDPOSCOREProcessor(t, "gateway", "sensor", true)),
		}},
		{name: "outer block-wise", rejected: true, opts: []udp.Option{
			options.WithOSCORE(newUDPOSCOREProcessor(t, "gateway", "sensor", false)),
			options.WithOSCOREOuterBlockwise(),
		}},
	} {
		t.Run(test.name, func(t *testing.T) {
			sensor, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
			require.NoError(t, err)
			defer func() { require.NoError(t, sensor.Close()) }()
			listener, err := coapNet.NewListenUDP("udp", "127.0.0.1:0")
			require.NoError(t, err)
			requests := make(chan context.Context, 1)
			release := make(chan struct{})
			server := udp.NewServer(
				options.WithOSCORE(newUDPOSCOREProcessor(t, "server", "client", false)),
				options.WithHandlerFunc(func(w *responsewriter.ResponseWriter[*client.Conn], r *pool.Message) {
					requests <- r.Context()
					<-release
					_ = w.SetResponse(codes.Content, message.TextPlain, bytes.NewReader([]byte("read")))
				}),
			)
			serverDone := make(chan error, 1)
			go func() { serverDone <- server.Serve(listener) }()
			defer func() {
				server.Stop()
				require.NoError(t, <-serverDone)
			}()
			releaseHandler := sync.OnceFunc(func() { close(release) })
			defer releaseHandler()

			operator, err := udp.Dial(listener.LocalAddr().String(),
				options.WithOSCORE(newUDPOSCOREProcessor(t, "client", "server", false)))
			require.NoError(t, err)
			defer func() { require.NoError(t, operator.Close()) }()
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			read := make(chan error, 1)
			go func() {
				_, readErr := operator.Get(ctx, "/read")
				read <- readErr
			}()
			var requestContext context.Context
			select {
			case requestContext = <-requests:
			case <-ctx.Done():
				require.FailNow(t, "protected request was not handled")
			}

			handled := make(chan oscore.RequestInfo, 1)
			errs := make(chan error, 4)
			cc, err := udp.Dial(sensor.LocalAddr().String(), append(test.opts,
				options.WithContext(requestContext),
				options.WithErrors(func(err error) { errs <- err }),
				options.WithHandlerFunc(func(w *responsewriter.ResponseWriter[*client.Conn], r *pool.Message) {
					info, _ := oscore.RequestInfoFromContext(r.Context())
					handled <- info
					_ = w.SetResponse(codes.Forbidden, message.TextPlain, nil)
				}))...)
			require.NoError(t, err)
			defer func() { require.NoError(t, cc.Close()) }()

			// A plaintext CON POST /reset with Block1 NUM 0, M 0, SZX 6 and
			// without an OSCORE option.
			_, err = sensor.WriteTo([]byte("\x41\x02\x00\x01\x07\xb5reset\xd1\x03\x06\xffx"), cc.LocalAddr())
			require.NoError(t, err)
			select {
			case info := <-handled:
				require.False(t, test.rejected, "plaintext request passed PlaintextDisabled")
				require.False(t, info.Protected, "plaintext request labelled as protected")
				require.Empty(t, info.RecipientID)
				require.NoError(t, sensor.SetReadDeadline(time.Now().Add(5*time.Second)))
				reply := make([]byte, 1024)
				_, err = sensor.Read(reply)
				require.NoError(t, err)
				require.Equal(t, codes.Forbidden, codes.Code(reply[1]), "reply protected for another exchange")
			case err = <-errs:
				require.True(t, test.rejected, "unexpected error: %v", err)
				require.ErrorIs(t, err, oscore.ErrPlaintextDisabled)
			case <-ctx.Done():
				require.FailNow(t, "plaintext request was not processed")
			}

			releaseHandler()
			require.NoError(t, <-read)
		})
	}
}
