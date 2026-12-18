package observation

import (
	"context"
	"testing"

	"github.com/plgd-dev/go-coap/v3/message/codes"
	"github.com/plgd-dev/go-coap/v3/message/pool"
	"github.com/plgd-dev/go-coap/v3/net/responsewriter"
	"github.com/stretchr/testify/require"
)

// The request GetObservationRequest returns is bound to its observation, and
// so is a notification fetched with it, by a block-wise continuation: it is
// delivered to that observation only, and never passed on, also when a later
// observation reuses the token.
func TestBoundNotificationReachesOnlyItsObservation(t *testing.T) {
	cc := &deregisterClient{ctx: context.Background()}
	handler, _ := newDeregisterHandler(cc)
	passedOn := 0
	handler.next = func(*responsewriter.ResponseWriter[*deregisterClient], *pool.Message) { passedOn++ }
	notification := func(ctx context.Context, observe uint32) *pool.Message {
		r := pool.NewMessage(ctx)
		r.SetCode(codes.Content)
		r.SetToken(newObserveRequest(context.Background(), t).Token())
		r.SetObserve(observe)
		return r
	}
	observe := func(observe uint32, delivered *[]uint32) *Observation[*deregisterClient] {
		cc.onWrite = func() {
			require.True(t, handler.HandleNotification(notification(context.Background(), observe)))
		}
		o, err := handler.NewObservation(newObserveRequest(context.Background(), t), func(r *pool.Message) {
			v, err := r.Observe()
			require.NoError(t, err)
			*delivered = append(*delivered, v)
		})
		require.NoError(t, err)
		return o
	}

	var first, later []uint32
	o := observe(1, &first)
	req, ok := handler.GetObservationRequest(o.Request().Token)
	require.True(t, ok)
	require.True(t, handler.HandleNotification(notification(req.Context(), 2)))
	require.Equal(t, []uint32{1, 2}, first, "a notification bound to the observation is delivered to it")

	require.True(t, handler.ForgetObservation(o.Request().Token))
	observe(3, &later)
	require.True(t, handler.HandleNotification(notification(req.Context(), 4)))
	require.True(t, handler.HandleNotificationOrNext(nil, notification(req.Context(), 5)))
	require.Equal(t, []uint32{1, 2}, first)
	require.Equal(t, []uint32{3}, later, "a notification bound to an ended observation must not reach a later one")
	require.Zero(t, passedOn, "a notification bound to an observation must not be passed on")
}
