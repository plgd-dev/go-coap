package udp_test

import (
	"bytes"
	"context"
	"testing"
	"time"

	"github.com/plgd-dev/go-coap/v3/message"
	"github.com/plgd-dev/go-coap/v3/message/codes"
	"github.com/plgd-dev/go-coap/v3/message/pool"
	"github.com/plgd-dev/go-coap/v3/net/blockwise"
	"github.com/plgd-dev/go-coap/v3/net/oscore"
	"github.com/plgd-dev/go-coap/v3/net/responsewriter"
	"github.com/plgd-dev/go-coap/v3/options"
	"github.com/plgd-dev/go-coap/v3/udp"
	"github.com/plgd-dev/go-coap/v3/udp/client"
	"github.com/plgd-dev/go-coap/v3/udp/server"
	"github.com/stretchr/testify/require"
)

// endpointOption is an option for a client and a server.
type endpointOption interface {
	udp.Option
	server.Option
}

// A server that refuses a deregistration can still notify the client, also
// before it has answered, and the client can deregister again. Once the handler
// accepted it, the observation is over, also if the connection replaces the
// response, as it is too large, with 4.13.
func TestNotificationAfterAnswerToDeregistration(t *testing.T) {
	protection := func(opts ...endpointOption) func(string, string) []endpointOption {
		return func(sender, recipient string) []endpointOption {
			return append([]endpointOption{options.WithOSCORE(newUDPOSCOREProcessor(t, sender, recipient, false))}, opts...)
		}
	}
	qBlock := options.WithQBlockwise(options.QBlockwiseAuto)
	for _, test := range []struct {
		name string
		opts func(sender, recipient string) []endpointOption
		// answer and size are those of the response to the first deregistration.
		answer codes.Code
		size   int
		ended  error
	}{
		{name: "with Q-Block", answer: codes.ServiceUnavailable, ended: blockwise.ErrQBlockObservationCanceled, opts: func(string, string) []endpointOption {
			return []endpointOption{qBlock}
		}},
		{name: "with OSCORE", answer: codes.TooManyRequests, ended: oscore.ErrOSCORERequired, opts: protection()},
		{name: "with OSCORE and Q-Block", answer: codes.ServiceUnavailable, ended: oscore.ErrOSCORERequired, opts: protection(qBlock)},
		{name: "with Outer Block-wise", answer: codes.ServiceUnavailable, ended: oscore.ErrOSCORERequired, opts: protection(options.WithOSCOREOuterBlockwise())},
		{
			name: "with Outer Block-wise, accepted with a response too large", answer: codes.Content, size: 3000, ended: oscore.ErrOSCORERequired,
			opts: protection(options.WithOSCOREOuterBlockwise(), options.WithOSCOREOuterBlockwiseMaxReassembledPayloadSize(2500)),
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
			defer cancel()
			notify := func(cc *client.Conn, token message.Token) error {
				notification := cc.AcquireMessage(cc.Context())
				defer cc.ReleaseMessage(notification)
				notification.SetCode(codes.Content)
				notification.SetType(message.NonConfirmable)
				notification.SetToken(token)
				notification.SetObserve(9)
				notification.SetBody(bytes.NewReader(make([]byte, 2048)))
				return cc.WriteMessage(notification)
			}
			refused := test.answer != codes.Content
			observer := make(chan func() error, 1)
			deregistrations := 0
			var serverOpts []server.Option
			for _, opt := range test.opts("server", "client") {
				serverOpts = append(serverOpts, opt)
			}
			_, addr := startOSCOREUDPServer(t, append(serverOpts, options.WithHandlerFunc(
				func(w *responsewriter.ResponseWriter[*client.Conn], r *pool.Message) {
					observe, err := r.Observe()
					if err != nil {
						t.Errorf("get Observe request option: %v", err)
						return
					}
					cc, token := w.Conn(), bytes.Clone(r.Token())
					code, size := codes.Content, 16
					switch {
					case observe == 0:
						observer <- func() error { return notify(cc, token) }
					case deregistrations == 0:
						code, size = test.answer, test.size
						if refused {
							if err := notify(cc, token); err != nil {
								t.Errorf("notify before the answer: %v", err)
							}
						}
						fallthrough
					default:
						deregistrations++
					}
					if err := w.SetResponse(code, message.AppOctets, bytes.NewReader(make([]byte, size))); err != nil {
						t.Errorf("set response: %v", err)
					}
					if observe == 0 {
						w.Message().SetObserve(8)
					}
				}))...)
			var clientOpts []udp.Option
			for _, opt := range test.opts("client", "server") {
				clientOpts = append(clientOpts, opt)
			}
			cc, err := udp.Dial(addr, clientOpts...)
			require.NoError(t, err)
			defer func() { require.NoError(t, cc.Close()) }()
			observation, err := cc.Observe(ctx, "/observe", func(*pool.Message) {})
			require.NoError(t, err)
			write := <-observer

			require.ErrorContains(t, observation.Cancel(ctx), "unexpected return code")
			if refused {
				require.NoError(t, write())
				require.NoError(t, observation.Cancel(ctx))
			}
			require.ErrorIs(t, write(), test.ended)
		})
	}
}
