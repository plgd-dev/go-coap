package client

import (
	"context"
	"sync/atomic"
	"testing"

	"github.com/plgd-dev/go-coap/v3/internal/observationinstance"
	"github.com/plgd-dev/go-coap/v3/message"
	"github.com/plgd-dev/go-coap/v3/message/codes"
	"github.com/plgd-dev/go-coap/v3/message/pool"
	netclient "github.com/plgd-dev/go-coap/v3/net/client"
	"github.com/plgd-dev/go-coap/v3/net/responsewriter"
	"github.com/stretchr/testify/require"
)

// waitingDo is the wait of a Do, as the rest of its response is bound to it.
type waitingDo struct {
	returned atomic.Bool
}

func (d *waitingDo) Returned() bool { return d.returned.Load() }

// The blockwise layer passes on the rest of the response to a Do, such as a
// deregistration, as the Do still waits for it. Before the rest is dispatched
// by its token, the Do returns and a later Do registers a handler for the same
// token. The rest is bound to the earlier Do: it is dropped as handled, and
// the later Do neither receives it nor loses its handler.
func TestRestOfReturnedDoNotDeliveredToLaterDo(t *testing.T) {
	cfg := DefaultConfig
	session := newRecordingSession()
	cc := NewConnWithOpts(session, &cfg)
	t.Cleanup(func() {
		_ = cc.Close()
		_ = session.Close()
	})
	token := message.Token("reused-token")
	dispatch := func(r *pool.Message) bool {
		return cc.handleResponseClass(responsewriter.New(cc.AcquireMessage(context.Background()), cc), r)
	}

	earlier := &waitingDo{}
	_, removeEarlier, err := netclient.RegisterResponseHandler(token, cc.tokenHandlerContainer, &cc.tokenlessHandler)
	require.NoError(t, err)
	rest := cc.AcquireMessage(observationinstance.WithoutObservation(context.Background(), earlier))
	defer cc.ReleaseMessage(rest)
	rest.SetCode(codes.Content)
	rest.SetToken(token)

	// The earlier Do returns, and the later one registers its handler.
	require.NoError(t, removeEarlier(nil))
	earlier.returned.Store(true)
	responses, removeLater, err := netclient.RegisterResponseHandler(token, cc.tokenHandlerContainer, &cc.tokenlessHandler)
	require.NoError(t, err)
	defer func() { _ = removeLater(nil) }()

	require.True(t, dispatch(rest), "the rest of the response to a Do that returned is dropped as handled")
	select {
	case r := <-responses:
		require.Failf(t, "the later Do received the rest of the response to the earlier Do", "code=%v", r.Code())
	default:
	}

	response := cc.AcquireMessage(context.Background())
	defer cc.ReleaseMessage(response)
	response.SetCode(codes.Valid)
	response.SetToken(token)
	require.True(t, dispatch(response))
	select {
	case r := <-responses:
		require.Equal(t, codes.Valid, r.Code(), "the later Do receives its own response")
	default:
		require.Fail(t, "the later Do lost its handler")
	}
}
