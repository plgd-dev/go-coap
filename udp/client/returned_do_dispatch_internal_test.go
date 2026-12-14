package client

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"github.com/plgd-dev/go-coap/v3/internal/observationinstance"
	"github.com/plgd-dev/go-coap/v3/message"
	"github.com/plgd-dev/go-coap/v3/message/codes"
	"github.com/plgd-dev/go-coap/v3/message/pool"
	"github.com/plgd-dev/go-coap/v3/net/blockwise"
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
// The same holds for a tokenless Do, whose handler is the tokenless one.
func TestRestOfReturnedDoNotDeliveredToLaterDo(t *testing.T) {
	t.Run("token", func(t *testing.T) {
		testRestOfReturnedDoNotDeliveredToLaterDo(t, message.Token("reused-token"))
	})
	t.Run("tokenless", func(t *testing.T) {
		testRestOfReturnedDoNotDeliveredToLaterDo(t, nil)
	})
}

func testRestOfReturnedDoNotDeliveredToLaterDo(t *testing.T, token message.Token) {
	cfg := DefaultConfig
	session := newRecordingSession()
	cc := NewConnWithOpts(session, &cfg)
	t.Cleanup(func() {
		_ = cc.Close()
		_ = session.Close()
	})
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

// A Do whose request timed out stops waiting for its response before it
// removes its handler for the token, not only once it returns. The entry that
// reserves the token for the Do expired with its request, so it does not keep
// a later Do with the token from registering a handler before the earlier Do
// returns; the rest of the response to the earlier Do that a continuation
// fetches is then already bound to a Do that returned, and is not delivered
// to that later handler (see observationinstance.ReturnedDo).
func TestDoEndsResponseWaitBeforeHandlerRemoved(t *testing.T) {
	cfg := DefaultConfig
	session := newRecordingSession()
	cc := NewConnWithOpts(session, &cfg)
	t.Cleanup(func() {
		_ = cc.Close()
		_ = session.Close()
	})
	bw := blockwise.New(cc, time.Minute, func(error) {}, nil)
	token := message.Token("reused-token")
	newRequest := func(ctx context.Context) *pool.Message {
		r := cc.AcquireMessage(ctx)
		r.SetCode(codes.GET)
		r.SetType(message.NonConfirmable)
		r.SetMessageID(cc.GetMessageID())
		r.SetToken(token)
		require.NoError(t, r.SetPath("/resource"))
		return r
	}
	expired, cancel := context.WithDeadline(context.Background(), time.Now().Add(-time.Second))
	defer cancel()
	earlier := newRequest(expired)
	defer cc.ReleaseMessage(earlier)

	errLater := errors.New("later Do")
	checked := false
	_, err := bw.Do(earlier, cc.blockwiseSZX, session.MaxMessageSize(), cc.RemoteAddr(), func(bwReq *pool.Message) (*pool.Message, error) {
		resp, doErr := cc.doInternal(bwReq)
		// The handler of the earlier Do is removed, and it has not returned.
		require.Nil(t, blockwise.ResponseFailed(bwReq.Context()), "the Do still waits for its response after it removed its handler")
		later := newRequest(context.Background())
		defer cc.ReleaseMessage(later)
		_, laterErr := bw.Do(later, cc.blockwiseSZX, session.MaxMessageSize(), cc.RemoteAddr(), func(*pool.Message) (*pool.Message, error) {
			_, removeLater, regErr := netclient.RegisterResponseHandler(token, cc.tokenHandlerContainer, &cc.tokenlessHandler)
			require.NoError(t, regErr)
			_ = removeLater(nil)
			return nil, errLater
		})
		require.ErrorIs(t, laterErr, errLater, "a later Do registers a handler for the token before the earlier Do returns")
		checked = true
		return resp, doErr
	})
	require.Error(t, err)
	require.True(t, checked)
}
