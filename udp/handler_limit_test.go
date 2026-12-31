package udp_test

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/plgd-dev/go-coap/v3/message"
	"github.com/plgd-dev/go-coap/v3/message/codes"
	"github.com/plgd-dev/go-coap/v3/message/pool"
	coapNet "github.com/plgd-dev/go-coap/v3/net"
	"github.com/plgd-dev/go-coap/v3/net/responsewriter"
	"github.com/plgd-dev/go-coap/v3/options"
	"github.com/plgd-dev/go-coap/v3/udp"
	"github.com/plgd-dev/go-coap/v3/udp/client"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// A handler that waited for the peer goes on beside those of later requests. So
// many of them are bounded, and further requests are refused until some return.
func TestServerBoundsHandlersThatWaitedForPeer(t *testing.T) {
	const queueSize = 8
	const limit = 256 + queueSize
	listener, err := coapNet.NewListenUDP("udp4", "127.0.0.1:0")
	require.NoError(t, err)
	running, release := make(chan struct{}, 2*limit), make(chan struct{})
	stopHandlers := sync.OnceFunc(func() { close(release) })
	s := udp.NewServer(
		options.WithReceivedMessageQueueSize(queueSize),
		options.WithErrors(func(error) {}),
		options.WithHandlerFunc(func(w *responsewriter.ResponseWriter[*client.Conn], r *pool.Message) {
			if r.Code() != codes.GET {
				// An Empty message that nothing waits for.
				return
			}
			assert.NoError(t, w.Conn().Ping(r.Context()))
			running <- struct{}{}
			<-release
			assert.NoError(t, w.SetResponse(codes.Content, message.TextPlain, nil))
		}),
	)
	var serving sync.WaitGroup
	serving.Go(func() { assert.NoError(t, s.Serve(listener)) })
	defer func() {
		s.Stop()
		serving.Wait()
		require.NoError(t, listener.Close())
	}()

	cc, err := udp.Dial(listener.LocalAddr().String(), options.WithLimitClientParallelRequest(0), options.WithLimitClientEndpointParallelRequest(0))
	require.NoError(t, err)
	defer func() { require.NoError(t, cc.Close()) }()
	defer stopHandlers()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	get := func() (codes.Code, error) {
		req, errR := cc.NewGetRequest(ctx, "/a")
		if errR != nil {
			return codes.Empty, errR
		}
		defer cc.ReleaseMessage(req)
		// The server acknowledges a confirmable one only once it is handled.
		req.SetType(message.NonConfirmable)
		resp, errD := cc.Do(req)
		if errD != nil {
			return codes.Empty, errD
		}
		defer cc.ReleaseMessage(resp)
		return resp.Code(), nil
	}
	type result struct {
		code codes.Code
		err  error
	}
	handled := make(chan result, limit)
	for range limit {
		go func() {
			code, errG := get()
			handled <- result{code: code, err: errG}
		}()
		select {
		case <-running:
		case <-ctx.Done():
			require.FailNow(t, "the handler was not called")
		}
	}
	for range 3 {
		code, errG := get()
		require.NoError(t, errG)
		require.Equal(t, codes.ServiceUnavailable, code)
	}
	// One after the other: the socket of the client would lose some of so many
	// non-confirmable responses at once.
	for range limit {
		release <- struct{}{}
		require.Equal(t, result{code: codes.Content}, <-handled)
	}
	stopHandlers()
	require.Eventually(t, func() bool {
		code, errG := get()
		return errG == nil && code == codes.Content
	}, 10*time.Second, 10*time.Millisecond)
}
