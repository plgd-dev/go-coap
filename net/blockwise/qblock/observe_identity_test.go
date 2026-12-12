package qblock

import (
	"context"
	"testing"

	"github.com/plgd-dev/go-coap/v3/message"
	"github.com/plgd-dev/go-coap/v3/message/codes"
	"github.com/plgd-dev/go-coap/v3/message/pool"
	"github.com/stretchr/testify/require"
)

// TestQBlockCancelObservationOfOnlyCurrent checks that a registration is
// canceled by its identity only while it is still the registration of its
// token: a newer registration with the same token replaced it (RFC 7641
// Section 4.1) and is left alone.
func TestQBlockCancelObservationOfOnlyCurrent(t *testing.T) {
	cc := &qTestTransport{testClient: newTestClient(), jobs: make(map[string]qBlockTestJob)}
	b := New(cc, nil)
	defer b.CloseQBlockTransfers()
	request := pool.NewMessage(context.Background())
	request.SetCode(codes.GET)
	request.SetType(message.NonConfirmable)
	request.SetToken([]byte("observe"))
	request.SetObserve(0)
	require.NoError(t, request.SetPath("/observe"))
	key := qObservationKey(request.Token(), nil)

	require.NoError(t, b.registerQObservation(request, nil, SZX16))
	earlier := b.qObservations[key]
	require.NoError(t, b.registerQObservation(request, nil, SZX16))
	newer := b.qObservations[key]
	require.NotSame(t, earlier, newer)

	require.Nil(t, ObservationOf(nil)) //nolint:staticcheck // a message may have no context
	require.Nil(t, ObservationOf(context.Background()))
	require.Same(t, earlier, ObservationOf(withQObservation(nil, earlier))) //nolint:staticcheck // as above
	require.Equal(t, context.Background(), withQObservation(context.Background(), nil))

	require.False(t, b.CancelQBlockObservationOf(nil))
	require.False(t, b.CancelQBlockObservationOf("foreign"))
	require.False(t, b.CancelQBlockObservationOf(earlier))
	require.Same(t, newer, b.qObservations[key])
	require.True(t, b.CancelQBlockObservationOf(newer))
	require.Empty(t, b.qObservations)
	require.False(t, b.CancelQBlockObservationOf(newer))
}
