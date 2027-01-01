package udp_test

import (
	"bytes"
	"context"
	"sync"
	"testing"
	"time"

	"github.com/plgd-dev/go-coap/v3/message"
	"github.com/plgd-dev/go-coap/v3/message/codes"
	"github.com/plgd-dev/go-coap/v3/message/pool"
	coapNet "github.com/plgd-dev/go-coap/v3/net"
	"github.com/plgd-dev/go-coap/v3/net/blockwise"
	"github.com/plgd-dev/go-coap/v3/net/responsewriter"
	"github.com/plgd-dev/go-coap/v3/options"
	"github.com/plgd-dev/go-coap/v3/udp"
	"github.com/plgd-dev/go-coap/v3/udp/client"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// The requests for the next blocks of the GETs and registrations of an
// application wait for the outstanding slot (NSTART) however many of them it
// started: the limit of waiting continuation requests is only for further
// notifications of an observation.
func TestParallelRequestsWithResponsesInBlocks(t *testing.T) {
	for name, request := range map[string]func(context.Context, *client.Conn) error{
		"Get": func(ctx context.Context, cc *client.Conn) error {
			response, err := cc.Get(ctx, "/")
			if err == nil {
				cc.ReleaseMessage(response)
			}
			return err
		},
		"Observe": func(ctx context.Context, cc *client.Conn) error {
			_, err := cc.Observe(ctx, "/", func(*pool.Message) {})
			return err
		},
	} {
		t.Run(name, func(t *testing.T) { testParallelRequestsWithResponsesInBlocks(t, request) })
	}
}

func testParallelRequestsWithResponsesInBlocks(t *testing.T, request func(context.Context, *client.Conn) error) {
	const requests = 1300 // more than the limit of notifications
	body := bytes.Repeat([]byte{'x'}, 40)
	listener, err := coapNet.NewListenUDP("udp4", "127.0.0.1:0")
	require.NoError(t, err)
	s := udp.NewServer(
		options.WithBlockwise(true, blockwise.SZX16, time.Minute),
		options.WithHandlerFunc(func(w *responsewriter.ResponseWriter[*client.Conn], r *pool.Message) {
			var opts []message.Option
			if r.HasOption(message.Observe) {
				opts = append(opts, message.Option{ID: message.Observe, Value: []byte{1}})
			}
			assert.NoError(t, w.SetResponse(codes.Content, message.TextPlain, bytes.NewReader(body), opts...))
		}))
	served := make(chan error, 1)
	go func() { served <- s.Serve(listener) }()
	defer func() {
		s.Stop()
		require.NoError(t, <-served)
		require.NoError(t, listener.Close())
	}()
	cc, err := udp.Dial(listener.LocalAddr().String(),
		options.WithBlockwise(true, blockwise.SZX16, time.Minute),
		options.WithLimitClientParallelRequest(0),
		options.WithLimitClientEndpointParallelRequest(0))
	require.NoError(t, err)
	defer func() { require.NoError(t, cc.Close()) }()

	ctx, cancel := context.WithTimeout(context.Background(), 40*time.Second)
	defer cancel()
	results := make(chan error, requests)
	var wg sync.WaitGroup
	for range requests {
		wg.Go(func() {
			results <- request(ctx, cc)
		})
	}
	wg.Wait()
	close(results)
	for err := range results {
		require.NoError(t, err)
	}
}
