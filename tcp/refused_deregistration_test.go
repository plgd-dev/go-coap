package tcp_test

import (
	"bytes"
	"context"
	"testing"
	"time"

	"github.com/plgd-dev/go-coap/v3/message"
	"github.com/plgd-dev/go-coap/v3/message/codes"
	"github.com/plgd-dev/go-coap/v3/message/pool"
	"github.com/plgd-dev/go-coap/v3/net/oscore"
	"github.com/plgd-dev/go-coap/v3/net/responsewriter"
	"github.com/plgd-dev/go-coap/v3/options"
	"github.com/plgd-dev/go-coap/v3/tcp"
	"github.com/plgd-dev/go-coap/v3/tcp/client"
	"github.com/stretchr/testify/require"
)

// The observation goes on if the handler refused its deregistration. It is over
// if the handler accepted it, also if the connection replaces the response, as
// it is too large for OSCORE, with 4.13.
func TestOSCORENotificationAfterAnswerToDeregistration(t *testing.T) {
	for _, test := range []struct {
		name string
		code codes.Code
		size int
		want error
	}{
		{name: "refused", code: codes.ServiceUnavailable},
		{name: "accepted with a response too large", code: codes.Content, size: 70000, want: oscore.ErrOSCORERequired},
	} {
		t.Run(test.name, func(t *testing.T) {
			observer := make(chan func() error, 1)
			addr := startOSCORESeparateResponseServer(t, false, func(w *responsewriter.ResponseWriter[*client.Conn], r *pool.Message) {
				code, size := codes.Content, 16
				observe, err := r.Observe()
				if err == nil && observe == 1 {
					code, size = test.code, test.size
				}
				if errS := w.SetResponse(code, message.AppOctets, bytes.NewReader(make([]byte, size))); errS != nil {
					t.Errorf("set response: %v", errS)
				}
				if err == nil && observe == 0 {
					w.Message().SetObserve(8)
					cc, token := w.Conn(), bytes.Clone(r.Token())
					observer <- func() error {
						notification := cc.AcquireMessage(cc.Context())
						defer cc.ReleaseMessage(notification)
						notification.SetCode(codes.Content)
						notification.SetToken(token)
						notification.SetObserve(9)
						return cc.WriteMessage(notification)
					}
				}
			}, options.WithBlockwise(false, 0, 0))
			cc, err := tcp.Dial(addr, options.WithOSCORE(newTCPOSCOREProcessor(t, "client", "server", false)))
			require.NoError(t, err)
			defer func() { require.NoError(t, cc.Close()) }()
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			observation, err := cc.Observe(ctx, "/observe", func(*pool.Message) {})
			require.NoError(t, err)
			require.ErrorContains(t, observation.Cancel(ctx), "unexpected return code")
			require.ErrorIs(t, (<-observer)(), test.want)
		})
	}
}
