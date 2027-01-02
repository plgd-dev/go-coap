package qblock

import (
	"context"
	"net"
	"testing"

	"github.com/plgd-dev/go-coap/v3/message"
	"github.com/plgd-dev/go-coap/v3/message/codes"
	"github.com/plgd-dev/go-coap/v3/message/pool"
	"github.com/plgd-dev/go-coap/v3/net/oscore"
	"github.com/plgd-dev/go-coap/v3/net/responsewriter"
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

	require.NoError(t, b.registerQObservation(request, nil, SZX16, nil))
	earlier := b.qObservations[key]
	require.NoError(t, b.registerQObservation(request, nil, SZX16, nil))
	newer := b.qObservations[key]
	require.NotSame(t, earlier, newer)

	require.True(t, ObservationOf(nil).IsZero()) //nolint:staticcheck // a message may have no context
	require.True(t, ObservationOf(context.Background()).IsZero())
	require.Equal(t, context.Background(), withQObservation(context.Background(), nil))
	earlierID := ObservationOf(withQObservation(nil, earlier)) //nolint:staticcheck // as above
	newerID := ObservationOf(withQObservation(context.Background(), newer))
	require.False(t, earlierID.IsZero())
	require.Same(t, earlier, earlierID.registration)
	require.Same(t, newer, newerID.registration)

	require.False(t, b.CancelQBlockObservationOf(Observation{}))
	require.False(t, b.CancelQBlockObservationOf(earlierID))
	require.Same(t, newer, b.qObservations[key])
	require.True(t, b.CancelQBlockObservationOf(newerID))
	require.Empty(t, b.qObservations)
	require.False(t, b.CancelQBlockObservationOf(newerID))
}

// A deregistration in Outer Block-wise blocks comes before OSCORE verifies it,
// so it ends the observation only once the transport reports it as verified.
func TestQBlockUnverifiedDeregistrationKeepsObservation(t *testing.T) {
	cc := &qTestTransport{testClient: newTestClient(), jobs: make(map[string]qBlockTestJob)}
	b := New(cc, nil)
	defer b.CloseQBlockTransfers()
	remote := &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 5683}
	info := oscore.RequestInfo{Protected: true, RecipientID: []byte("client")}
	option, err := (oscore.OptionValue{PartialIV: []byte{1}, SenderID: info.RecipientID, SenderIDSet: true}).MarshalBinary()
	require.NoError(t, err)
	request := func(observe uint32) *pool.Message {
		r := pool.NewMessage(context.Background())
		r.SetCode(codes.FETCH)
		r.SetToken([]byte("observe"))
		r.SetObserve(observe)
		return r
	}
	registration := request(0)
	registration.SetContext(oscore.ContextWithRequestInfo(registration.Context(), info))
	require.NoError(t, b.registerQObservation(registration, remote, SZX16, nil))

	unverified := request(1)
	unverified.SetOptionBytes(message.OSCORE, option)
	unverified.SetOptionUint32(message.Block2, 0)
	w := responsewriter.New(cc.AcquireMessage(context.Background()), cc)
	defer cc.ReleaseMessage(w.Message())
	require.False(t, b.Handle(w, unverified, SZX1024, remote, nil))
	require.Len(t, b.qObservations, 1)

	verified := request(1)
	verified.SetContext(oscore.ContextWithRequestInfo(verified.Context(), info))
	b.Deregistration(verified, remote)(codes.Content)
	require.Empty(t, b.qObservations)
}
