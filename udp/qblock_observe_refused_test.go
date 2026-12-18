package udp_test

import (
	"context"
	"testing"
	"time"

	"github.com/plgd-dev/go-coap/v3/message/codes"
	"github.com/plgd-dev/go-coap/v3/message/pool"
	"github.com/plgd-dev/go-coap/v3/mux"
	coapNet "github.com/plgd-dev/go-coap/v3/net"
	"github.com/plgd-dev/go-coap/v3/net/blockwise"
	"github.com/plgd-dev/go-coap/v3/options"
	"github.com/plgd-dev/go-coap/v3/udp"
	"github.com/stretchr/testify/require"
)

// TestQBlockObserveRefusedReturnsNilObservation covers the Q-Block path of
// Observe: a refused registration returns a nil interface, not a typed nil.
func TestQBlockObserveRefusedReturnsNilObservation(t *testing.T) {
	router := mux.NewRouter()
	require.NoError(t, router.Handle("/observe", mux.HandlerFunc(func(w mux.ResponseWriter, _ *mux.Message) {
		if err := w.SetResponse(codes.NotFound, 0, nil); err != nil {
			t.Error(err)
		}
	})))
	l, err := coapNet.NewListenUDP("udp4", "127.0.0.1:0")
	require.NoError(t, err)
	s := udp.NewServer(options.WithMux(router),
		options.WithBlockwise(true, blockwise.SZX128, 30*time.Second),
		options.WithQBlockwise(options.QBlockwiseAuto))
	served := make(chan error, 1)
	go func() { served <- s.Serve(l) }()
	t.Cleanup(func() {
		s.Stop()
		require.NoError(t, l.Close())
		require.NoError(t, <-served)
	})
	cc := qDial(t, l.LocalAddr().String(), false, blockwise.SZX128, options.QBlockwiseOnly, new(qWireCounts))

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	got, err := cc.Observe(ctx, "/observe", func(*pool.Message) {})
	// The refusal ends the registration, not the deadline.
	require.ErrorContains(t, err, "unexpected return code")
	require.NoError(t, ctx.Err())
	// require.Nil also accepts a typed nil; compare the interface directly.
	if got != nil {
		t.Fatalf("expected nil Observation interface, got %#v", got)
	}
}
