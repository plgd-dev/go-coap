package client

import (
	"context"
	"testing"
	"time"

	"github.com/plgd-dev/go-coap/v3/message"
	"github.com/plgd-dev/go-coap/v3/message/codes"
	"github.com/plgd-dev/go-coap/v3/message/pool"
	"github.com/plgd-dev/go-coap/v3/net/oscore"
	"github.com/plgd-dev/go-coap/v3/udp/coder"
	"github.com/stretchr/testify/require"
)

// An unprotected OSCORE error to a protected registration completes its
// exchange, so a plaintext request may use the token again. The deregistration
// that follows is protected all the same, also when the PlaintextAllowlist
// accepts it.
func TestOSCOREDeregistrationAfterUnprotectedErrorIsProtected(t *testing.T) {
	p := newUDPOSCOREObservePeer(t, func(cfg *Config) {
		clientContext, err := oscore.NewContext(oscore.ContextConfig{
			UnsafeVolatileSenderSequence: true,
			AcceptReplayStateLoss:        true,
			MasterSecret:                 []byte("UDP OSCORE observation owner"),
			SenderID:                     []byte("client"),
			RecipientID:                  []byte("server"),
		})
		require.NoError(t, err)
		cfg.OSCORE, err = oscore.NewProcessor(oscore.ProcessorConfig{
			Contexts: []*oscore.Context{clientContext},
			PlaintextAllowlist: func(request message.Message) bool {
				observe, errO := request.Options.Observe()
				return errO != nil || observe != 0
			},
		})
		require.NoError(t, err)
	})
	failed := make(chan error, 1)
	go func() {
		_, err := p.cc.Observe(context.Background(), "/owned", func(*pool.Message) {})
		failed <- err
	}()
	_, _ = p.request(t)
	response := pool.NewMessage(context.Background())
	response.SetType(message.NonConfirmable)
	response.SetMessageID(0x4001)
	response.SetCode(codes.Unauthorized)
	response.SetToken(p.token)
	datagram, err := response.MarshalWithEncoder(coder.DefaultCoder)
	require.NoError(t, err)
	require.NoError(t, p.cc.Process(nil, datagram))
	select {
	case err = <-failed:
		require.ErrorContains(t, err, "unexpected return code")
	case <-time.After(time.Second):
		require.FailNow(t, "the registration did not fail")
	}
	// The peer accepts only a protected request.
	deregistration, _ := p.request(t)
	observe, err := deregistration.Options.Observe()
	require.NoError(t, err)
	require.Equal(t, uint32(1), observe)
}
