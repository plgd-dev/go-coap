package client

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
	"github.com/stretchr/testify/require"
)

// With OSCORE Outer Block-wise, a plaintext response over the size limit does
// not end a protected Observe registration: anyone who can send to the client
// could have sent it. The protected response still completes the registration.
func TestOSCOREOuterBlockwisePlaintextRefusalKeepsRegistration(t *testing.T) {
	for _, observed := range []bool{true, false} {
		t.Run(map[bool]string{true: "with Observe", false: "without Observe"}[observed], func(t *testing.T) {
			newContext := func(sender, recipient string) *oscore.Context {
				c, err := oscore.NewContext(oscore.ContextConfig{
					UnsafeVolatileSenderSequence: true,
					AcceptReplayStateLoss:        true,
					MasterSecret:                 []byte("outer blockwise observe refusal"),
					SenderID:                     []byte(sender),
					RecipientID:                  []byte(recipient),
				})
				require.NoError(t, err)
				return c
			}
			server := newContext("server", "client")
			processor, err := oscore.NewProcessor(oscore.ProcessorConfig{Contexts: []*oscore.Context{newContext("client", "server")}})
			require.NoError(t, err)
			session := newRecordingSession()
			defer session.Close()
			var reported []error
			cfg := DefaultConfig
			cfg.Errors = func(err error) { reported = append(reported, err) }
			cfg.OSCORE = processor
			cfg.OSCOREOuterBlockwise = true
			cc := NewConnWithOpts(session, &cfg, WithBlockWise(func(cc *Conn) *blockwise.BlockWise[*Conn] {
				b := blockwise.New(cc, time.Minute, cfg.Errors, func(token message.Token) (*pool.Message, bool) {
					return cc.GetObservationRequest(token)
				})
				b.SetMaxReceiveResponseBodySize(1024)
				return b
			}))
			defer cc.Close()

			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			request := cc.AcquireMessage(ctx)
			defer cc.ReleaseMessage(request)
			request.SetType(message.NonConfirmable)
			request.SetCode(codes.GET)
			request.SetToken(message.Token{0x47})
			request.SetObserve(0)
			registered := make(chan error, 1)
			go func() {
				_, errO := cc.doObserve(request, func(*pool.Message) {})
				registered <- errO
			}()
			require.Eventually(t, func() bool { return session.writtenCount() == 1 }, time.Second, time.Millisecond)
			wire, err := udpPoolMessageToOSCOREMessage(session.lastWritten())
			require.NoError(t, err)
			_, exchange, err := server.UnprotectRequest(wire)
			require.NoError(t, err)

			handle := func(set func(resp *pool.Message)) {
				resp := cc.AcquireMessage(context.Background())
				defer cc.ReleaseMessage(resp)
				set(resp)
				w := responsewriter.New(cc.AcquireMessage(context.Background()), cc)
				defer func() { cc.ReleaseMessage(w.Message()) }()
				cc.handle(w, resp)
			}
			handle(func(resp *pool.Message) {
				block, errB := blockwise.EncodeBlockOption(blockwise.SZX64, 0, true)
				require.NoError(t, errB)
				resp.SetType(message.NonConfirmable)
				resp.SetCode(codes.Content)
				resp.SetToken(request.Token())
				if observed {
					resp.SetObserve(1)
				}
				resp.SetOptionUint32(message.Block2, block)
				resp.SetOptionUint32(message.Size2, 4096)
				resp.SetBody(bytes.NewReader(make([]byte, 64)))
			})
			require.Len(t, reported, 1)
			require.ErrorIs(t, reported[0], oscore.ErrOSCORERequired)
			protected, err := server.ProtectResponseWithPartialIV(message.Message{
				Code: codes.Content, Token: request.Token(), Options: message.Options{{ID: message.Observe}}, Payload: []byte("own"),
			}, exchange)
			require.NoError(t, err)
			handle(func(resp *pool.Message) {
				resp.SetMessage(protected)
				resp.SetType(message.NonConfirmable)
			})
			require.NoError(t, <-registered)
		})
	}
}
