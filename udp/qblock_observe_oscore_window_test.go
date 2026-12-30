package udp_test

import (
	"bytes"
	"context"
	"sync/atomic"
	"testing"
	"time"

	"github.com/plgd-dev/go-coap/v3/message"
	"github.com/plgd-dev/go-coap/v3/message/codes"
	"github.com/plgd-dev/go-coap/v3/message/pool"
	coapNet "github.com/plgd-dev/go-coap/v3/net"
	"github.com/plgd-dev/go-coap/v3/net/blockwise"
	"github.com/plgd-dev/go-coap/v3/net/blockwise/qblock"
	"github.com/plgd-dev/go-coap/v3/net/oscore"
	"github.com/plgd-dev/go-coap/v3/net/responsewriter"
	"github.com/plgd-dev/go-coap/v3/options"
	"github.com/plgd-dev/go-coap/v3/udp"
	"github.com/plgd-dev/go-coap/v3/udp/client"
	"github.com/plgd-dev/go-coap/v3/udp/server"
	"github.com/stretchr/testify/require"
)

// serveQBlockObserveWindow starts a Q-Block server that answers an Observe
// registration with one notification and counts the requests it receives, and
// those of them that carry the OSCORE option once the server processed OSCORE.
// They are counted in the request monitor: a server without an OSCORE
// processor rejects a protected request before its handler runs.
func serveQBlockObserveWindow(t *testing.T, qConfig qblock.Config, opts ...server.Option) (addr string, requests, protected *atomic.Int32) {
	t.Helper()
	listener, err := coapNet.NewListenUDP("udp", "127.0.0.1:0")
	require.NoError(t, err)
	requests, protected = new(atomic.Int32), new(atomic.Int32)
	opts = append(opts,
		options.WithQBlockwise(options.QBlockwiseAuto),
		options.WithQBlockwiseConfig(qConfig),
		options.WithBlockwise(true, blockwise.SZX128, time.Second),
		options.WithRequestMonitor(func(_ *client.Conn, req *pool.Message) (bool, error) {
			if codes.IsRequestClassCode(req.Code()) {
				requests.Add(1)
				if req.HasOption(message.OSCORE) {
					protected.Add(1)
				}
			}
			return false, nil
		}),
		options.WithHandlerFunc(func(w *responsewriter.ResponseWriter[*client.Conn], req *pool.Message) {
			if responseErr := w.SetResponse(codes.Content, message.AppOctets, bytes.NewReader([]byte("state"))); responseErr != nil {
				t.Errorf("set response: %v", responseErr)
				return
			}
			if observe, observeErr := req.Observe(); observeErr == nil && observe == 0 {
				w.Message().SetObserve(0)
			}
		}),
	)
	s := udp.NewServer(opts...)
	serverDone := make(chan error, 1)
	go func() { serverDone <- s.Serve(listener) }()
	t.Cleanup(func() {
		s.Stop()
		require.NoError(t, listener.Close())
		select {
		case serverErr := <-serverDone:
			require.NoError(t, serverErr)
		case <-time.After(5 * time.Second):
			require.Fail(t, "Q-Block Observe server did not stop")
		}
	})
	return listener.LocalAddr().String(), requests, protected
}

func observeQBlockWindow(ctx context.Context, t *testing.T, cc *client.Conn, path string) error {
	t.Helper()
	received := make(chan struct{}, 1)
	obs, err := cc.Observe(ctx, path, func(*pool.Message) {
		select {
		case received <- struct{}{}:
		default:
		}
	})
	if err != nil {
		return err
	}
	select {
	case <-received:
	case <-ctx.Done():
		require.FailNow(t, "no Observe notification", ctx.Err())
	}
	cancelCtx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	require.NoError(t, obs.Cancel(cancelCtx))
	return nil
}

// A Q-Block2 Observe registration that the PlaintextAllowlist sends without
// OSCORE uses no context, so the replay window of a live context does not
// refuse it; a protected registration still is refused, before anything is
// sent.
func TestQBlockObservePlaintextIgnoresOSCOREReplayWindow(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	qConfig := qblock.DefaultConfig()
	addr, requests, protected := serveQBlockObserveWindow(t, qConfig)

	securityContext, err := oscore.NewContext(oscore.ContextConfig{
		UnsafeVolatileSenderSequence: true,
		AcceptReplayStateLoss:        true,
		MasterSecret:                 []byte("undersized Q-Block Observe replay window"),
		SenderID:                     []byte("client"),
		RecipientID:                  []byte("server"),
		QBlock2ObserveWindowSize:     64,
	})
	require.NoError(t, err)
	processor, err := oscore.NewProcessor(oscore.ProcessorConfig{
		Contexts: []*oscore.Context{securityContext},
		PlaintextAllowlist: func(request message.Message) bool {
			path, pathErr := request.Options.Path()
			return pathErr == nil && request.Code == codes.GET && path == plainPath
		},
	})
	require.NoError(t, err)
	cc, err := udp.Dial(addr,
		options.WithOSCORE(processor),
		options.WithQBlockwise(options.QBlockwiseOnly),
		options.WithQBlockwiseConfig(qConfig),
		options.WithBlockwise(true, blockwise.SZX128, time.Second))
	require.NoError(t, err)
	defer func() { require.NoError(t, cc.Close()) }()

	require.NoError(t, observeQBlockWindow(ctx, t, cc, "/plain"))
	require.Positive(t, requests.Load())
	require.Zero(t, protected.Load(), "the allowlisted registration must be sent without OSCORE")

	sent := requests.Load()
	require.ErrorIs(t, observeQBlockWindow(ctx, t, cc, "/protected"), oscore.ErrInvalidContext)
	requireNoMoreRequests(t, requests, sent)

	// Every payload of a split FETCH registration is protected with the only
	// context, so the first one is refused already.
	require.ErrorIs(t, observeSplitFETCH(ctx, t, cc, "/protected"), oscore.ErrInvalidContext)
	requireNoMoreRequests(t, requests, sent)
}

// requireNoMoreRequests gives a request that was sent although it must not be
// time to arrive and be counted.
func requireNoMoreRequests(t *testing.T, requests *atomic.Int32, want int32) {
	t.Helper()
	require.Never(t, func() bool { return requests.Load() != want }, 300*time.Millisecond, 10*time.Millisecond,
		"the refused registration must not be sent")
}

// observeSplitFETCH registers an observation with a FETCH request whose body
// takes three Q-Block1 payloads.
func observeSplitFETCH(ctx context.Context, t *testing.T, cc *client.Conn, path string) error {
	t.Helper()
	req := cc.AcquireMessage(ctx)
	defer cc.ReleaseMessage(req)
	token, err := message.GetToken()
	require.NoError(t, err)
	req.SetType(message.Confirmable)
	req.SetCode(codes.FETCH)
	req.SetToken(token)
	require.NoError(t, req.SetPath(path))
	req.SetObserve(0)
	req.SetContentFormat(message.AppOctets)
	req.SetBody(bytes.NewReader(make([]byte, 300)))
	_, err = cc.DoObserve(req, func(*pool.Message) {})
	return err
}

// The context is selected for each payload of a split FETCH registration, so
// a selector that picks a context with a too small window for a later payload
// fails the registration after the earlier ones were sent, as
// OutgoingContextSelector documents. The deregistration that follows uses the
// context of the payload that was sent, without asking the selector or the
// PlaintextAllowlist.
func TestQBlockObserveSplitFETCHRefusedAfterPartialSend(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	qConfig := qblock.DefaultConfig()
	addr, requests, protected := serveQBlockObserveWindow(t, qConfig)

	newContext := func(senderID, recipientID string, window uint64) *oscore.Context {
		securityContext, err := oscore.NewContext(oscore.ContextConfig{
			UnsafeVolatileSenderSequence: true,
			AcceptReplayStateLoss:        true,
			MasterSecret:                 []byte("split Q-Block Observe replay window"),
			SenderID:                     []byte(senderID),
			RecipientID:                  []byte(recipientID),
			QBlock2ObserveWindowSize:     window,
		})
		require.NoError(t, err)
		return securityContext
	}
	large, small := newContext("client", "server", 0), newContext("client2", "other", 64)
	var selected atomic.Int32
	processor, err := oscore.NewProcessor(oscore.ProcessorConfig{
		Contexts: []*oscore.Context{large, small},
		OutgoingContextSelector: func(message.Message, []*oscore.Context) (*oscore.Context, error) {
			if selected.Add(1) == 1 {
				return large, nil
			}
			return small, nil
		},
		// It accepts only the deregistration, which has the body of the
		// registration.
		PlaintextAllowlist: func(request message.Message) bool {
			observe, observeErr := request.Options.Observe()
			return observeErr == nil && observe == 1
		},
	})
	require.NoError(t, err)
	cc, err := udp.Dial(addr,
		options.WithOSCORE(processor),
		options.WithQBlockwise(options.QBlockwiseOnly),
		options.WithQBlockwiseConfig(qConfig),
		options.WithBlockwise(true, blockwise.SZX128, time.Second))
	require.NoError(t, err)
	defer func() { require.NoError(t, cc.Close()) }()

	require.ErrorIs(t, observeSplitFETCH(ctx, t, cc, "/protected"), oscore.ErrInvalidContext)
	require.Eventually(t, func() bool { return protected.Load() == 4 }, 5*time.Second, 10*time.Millisecond,
		"the first payload and the three of the deregistration are sent")
	requireNoMoreRequests(t, requests, 4)
	require.Equal(t, int32(2), selected.Load(), "only the registration asks the selector")
}

// A protected Q-Block2 Observe registration needs a large enough replay
// window only in the context that protects it: another live context with a
// smaller window does not refuse it.
func TestQBlockObserveChecksOnlySelectedOSCOREContext(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	qConfig := qblock.DefaultConfig()
	// Ten transmissions of each of the 65536 tracked blocks exceed the
	// default window.
	qConfig.NonMaxRetransmit = 9
	newContext := func(senderID, recipientID string, window uint64) *oscore.Context {
		securityContext, err := oscore.NewContext(oscore.ContextConfig{
			UnsafeVolatileSenderSequence: true,
			AcceptReplayStateLoss:        true,
			MasterSecret:                 []byte("selected Q-Block Observe replay window"),
			SenderID:                     []byte(senderID),
			RecipientID:                  []byte(recipientID),
			QBlock2ObserveWindowSize:     window,
		})
		require.NoError(t, err)
		return securityContext
	}
	serverProcessor, err := oscore.NewProcessor(oscore.ProcessorConfig{
		Contexts: []*oscore.Context{newContext("server", "client", 0)},
	})
	require.NoError(t, err)
	// The server refuses plaintext requests before it counts them, so only
	// protected ones are counted.
	addr, requests, _ := serveQBlockObserveWindow(t, qConfig, options.WithOSCORE(serverProcessor))

	large := newContext("client", "server", 1<<20)
	small := newContext("client2", "other", 0)
	processor, err := oscore.NewProcessor(oscore.ProcessorConfig{
		Contexts: []*oscore.Context{small, large},
		OutgoingContextSelector: func(message.Message, []*oscore.Context) (*oscore.Context, error) {
			return large, nil
		},
	})
	require.NoError(t, err)
	cc, err := udp.Dial(addr,
		options.WithOSCORE(processor),
		options.WithQBlockwise(options.QBlockwiseOnly),
		options.WithQBlockwiseConfig(qConfig),
		options.WithBlockwise(true, blockwise.SZX128, time.Second))
	require.NoError(t, err)
	defer func() { require.NoError(t, cc.Close()) }()

	require.NoError(t, observeQBlockWindow(ctx, t, cc, "/protected"))
	require.Positive(t, requests.Load())
}
