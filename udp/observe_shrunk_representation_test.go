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
	"github.com/plgd-dev/go-coap/v3/net/responsewriter"
	"github.com/plgd-dev/go-coap/v3/options"
	"github.com/plgd-dev/go-coap/v3/udp"
	"github.com/plgd-dev/go-coap/v3/udp/client"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// The resource changes to a representation shorter than a block after the first
// block of the registration response was sent. The client gets the new one.
func TestObserveOfRepresentationThatShrinksDuringTransfer(t *testing.T) {
	listener, err := coapNet.NewListenUDP("udp", "127.0.0.1:0")
	require.NoError(t, err)
	var handled atomic.Int32
	s := udp.NewServer(options.WithHandlerFunc(func(w *responsewriter.ResponseWriter[*client.Conn], r *pool.Message) {
		body := make([]byte, 3000)
		if handled.Add(1) > 1 {
			body = []byte("short")
		}
		if errS := w.SetResponse(codes.Content, message.TextPlain, bytes.NewReader(body)); errS != nil {
			t.Errorf("set response: %v", errS)
		}
		if observe, errO := r.Observe(); errO == nil && observe == 0 {
			w.Message().SetObserve(2)
		}
	}))
	serverDone := make(chan error, 1)
	go func() { serverDone <- s.Serve(listener) }()
	defer func() {
		s.Stop()
		require.NoError(t, <-serverDone)
	}()
	cc, err := udp.Dial(listener.LocalAddr().String())
	require.NoError(t, err)
	defer func() { require.NoError(t, cc.Close()) }()

	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	notifications := make(chan []byte, 1)
	obs, err := cc.Observe(ctx, "/state", func(notification *pool.Message) {
		body, errR := notification.ReadBody()
		assert.NoError(t, errR)
		notifications <- body
	})
	require.NoError(t, err)
	require.Equal(t, []byte("short"), <-notifications)
	require.NoError(t, obs.Cancel(ctx))
}
