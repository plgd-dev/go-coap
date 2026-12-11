package observation

import (
	"context"
	"testing"

	"github.com/plgd-dev/go-coap/v3/message"
	"github.com/plgd-dev/go-coap/v3/message/codes"
	"github.com/plgd-dev/go-coap/v3/message/pool"
	"github.com/stretchr/testify/require"
)

// A notification is matched to its observation by the token bytes (RFC 7252
// section 5.3.2, RFC 7641 section 3.2): a distinct token sharing the hash of
// the observation token must not reach the observation.
func TestNotificationWithTokenSharingHashIsNotDelivered(t *testing.T) {
	token := message.Token{0x01, 0x02, 0x03, 0x04, 0x05, 0x06, 0x07}
	other := message.Token{0x42, 0x01, 0x02, 0x03, 0x04, 0x05, 0x06, 0xf7}
	require.Equal(t, token.Hash(), other.Hash(), "the tokens must share a hash")

	notification := func(tok message.Token, observe uint32) *pool.Message {
		r := pool.NewMessage(context.Background())
		r.SetCode(codes.Content)
		r.SetToken(tok)
		r.SetObserve(observe)
		return r
	}
	cc := &deregisterClient{ctx: context.Background()}
	handler, _ := newDeregisterHandler(cc)
	cc.onWrite = func() {
		require.True(t, handler.HandleNotification(notification(token, 10)))
	}
	var delivered []uint32
	req := newObserveRequest(context.Background(), t)
	req.SetToken(token)
	o, err := handler.NewObservation(req, func(r *pool.Message) {
		observe, err := r.Observe()
		require.NoError(t, err)
		delivered = append(delivered, observe)
	})
	require.NoError(t, err)
	require.NotNil(t, o)
	require.Equal(t, []uint32{10}, delivered)

	require.False(t, handler.HandleNotification(notification(other, 11)))
	require.Equal(t, []uint32{10}, delivered, "a notification with another token must not be delivered")
	_, ok := handler.GetObservationRequest(other)
	require.False(t, ok, "another token must not find the observation")
	require.False(t, handler.ForgetObservation(other), "another token must not end the observation")
	require.False(t, o.Canceled())
	found, ok := handler.GetObservationByToken(token)
	require.True(t, ok)
	require.Same(t, o, found)
	_, ok = handler.GetObservationByToken(other)
	require.False(t, ok)

	require.True(t, handler.HandleNotification(notification(token, 12)))
	require.Equal(t, []uint32{10, 12}, delivered)
}
