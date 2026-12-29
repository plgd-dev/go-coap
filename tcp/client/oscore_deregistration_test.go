package client

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/plgd-dev/go-coap/v3/message"
	"github.com/plgd-dev/go-coap/v3/message/codes"
	"github.com/plgd-dev/go-coap/v3/message/pool"
	"github.com/plgd-dev/go-coap/v3/net/oscore"
	"github.com/stretchr/testify/require"
)

// An unprotected OSCORE error to a protected registration completes its
// exchange, so a plaintext request may use the token again. The deregistration
// that follows is protected all the same, also when the PlaintextAllowlist
// accepts it.
func TestTCPOSCOREDeregistrationAfterUnprotectedErrorIsProtected(t *testing.T) {
	p := newTCPOSCOREObservePeer(t, func(cfg *Config) {
		clientContext, err := oscore.NewContext(oscore.ContextConfig{
			UnsafeVolatileSenderSequence: true,
			AcceptReplayStateLoss:        true,
			MasterSecret:                 []byte("TCP OSCORE observation owner"),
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
	response := p.cc.AcquireMessage(context.Background())
	response.SetCode(codes.Unauthorized)
	response.SetToken(p.token)
	p.cc.ProcessReceivedMessage(response)
	var err error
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

// A refresh whose write failed may have reached the server all the same: the
// deregistration must use its context, not that of the registration before it.
func TestTCPOSCOREDeregistrationAfterAmbiguousWriteUsesContextOfRefresh(t *testing.T) {
	newContext := func(senderID, recipientID string) *oscore.Context {
		c, err := oscore.NewContext(oscore.ContextConfig{
			UnsafeVolatileSenderSequence: true,
			AcceptReplayStateLoss:        true,
			MasterSecret:                 []byte("TCP OSCORE observation owner"),
			SenderID:                     []byte(senderID),
			RecipientID:                  []byte(recipientID),
		})
		require.NoError(t, err)
		return c
	}
	first, refreshed := newContext("client", "server"), newContext("client2", "server2")
	selected := first
	processor, err := oscore.NewProcessor(oscore.ProcessorConfig{
		Contexts: []*oscore.Context{first, refreshed},
		OutgoingContextSelector: func(message.Message, []*oscore.Context) (*oscore.Context, error) {
			return selected, nil
		},
	})
	require.NoError(t, err)
	p := newTCPOSCOREObservePeer(t, func(cfg *Config) { cfg.OSCORE = processor })
	obs := p.observe(t)

	selected = refreshed
	errWrite := errors.New("write failed")
	failWrite := func() error { return errWrite }
	p.conn.failWrite.Store(&failWrite)
	refresh := p.cc.AcquireMessage(context.Background())
	defer p.cc.ReleaseMessage(refresh)
	refresh.SetCode(codes.GET)
	refresh.SetToken(p.token)
	refresh.SetObserve(0)
	require.ErrorIs(t, p.cc.WriteMessage(refresh), errWrite)

	// The connection cannot be used any more. Which context the
	// deregistration needs shows once it is removed.
	require.NoError(t, processor.RemoveContextInstance(refreshed))
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	require.ErrorIs(t, obs.Cancel(ctx), oscore.ErrNoSecurityContext)
}
