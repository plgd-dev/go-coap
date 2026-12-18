package observation

import (
	"testing"

	"github.com/plgd-dev/go-coap/v3/internal/testutil"
	"github.com/plgd-dev/go-coap/v3/message"
	"github.com/plgd-dev/go-coap/v3/message/codes"
	"github.com/plgd-dev/go-coap/v3/message/pool"
	"github.com/stretchr/testify/require"
)

// GetObservationRequest returns the request of an observation only for its own
// token, not for another token with the same Token.Hash.
func TestGetObservationRequestRequiresItsToken(t *testing.T) {
	tokenA := message.Token{0x01}
	tokenB := message.Token{0x42, 0x2f, 0xf4, 0x42, 0x2f, 0xf4, 0x42, 0xf1}
	require.Equal(t, testutil.TokenHash(tokenA), testutil.TokenHash(tokenB), "the tokens collide under the CRC64 hash")

	cc := &registeringClient{sent: make(chan message.Options, 1)}
	cc.handler = NewHandler(cc, nil, func(req *pool.Message) (*pool.Message, error) {
		resp := pool.NewMessage(req.Context())
		resp.SetCode(codes.Content)
		return resp, nil
	})
	req := pool.NewMessage(t.Context())
	req.SetCode(codes.GET)
	req.SetToken(tokenA)
	require.NoError(t, req.SetPath("/observe"))
	req.SetObserve(0)
	observation, err := cc.handler.NewObservation(req, func(*pool.Message) {})
	require.NoError(t, err)
	<-cc.sent
	t.Cleanup(func() { _ = observation.Cancel(t.Context()) })

	_, ok := cc.handler.GetObservationRequest(tokenB)
	require.False(t, ok, "the observation of another token is not returned")
	got, ok := cc.handler.GetObservationRequest(tokenA)
	require.True(t, ok)
	require.Equal(t, tokenA, got.Token())
	cc.ReleaseMessage(got)
}
