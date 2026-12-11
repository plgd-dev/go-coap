package client_test

import (
	"bytes"
	"context"
	"sync"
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

// TestConnObserveCallbackWaitingForResponseKeepsOrder checks that an Observe
// callback can wait for a response while the server sends further
// notifications: the response is processed, and the callbacks for the later
// notifications neither overlap the waiting callback nor run out of order.
func TestConnObserveCallbackWaitingForResponseKeepsOrder(t *testing.T) {
	for _, tt := range []struct {
		name string
		// wait sends a request from the first callback and waits for its response.
		wait func(ctx context.Context, cc *client.Conn) error
	}{
		{name: "get", wait: func(ctx context.Context, cc *client.Conn) error {
			resp, err := cc.Get(ctx, "/other")
			if err == nil {
				cc.ReleaseMessage(resp)
			}
			return err
		}},
		{name: "observe", wait: func(ctx context.Context, cc *client.Conn) error {
			// Closing the connection ends the observation.
			_, err := cc.Observe(ctx, "/other", func(*pool.Message) {
				// no-op
			})
			return err
		}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			testConnObserveCallbackWaitingForResponseKeepsOrder(t, tt.wait)
		})
	}
}

func testConnObserveCallbackWaitingForResponseKeepsOrder(t *testing.T, wait func(ctx context.Context, cc *client.Conn) error) {
	l, err := coapNet.NewListenUDP("udp", "")
	require.NoError(t, err)
	defer func() {
		errC := l.Close()
		require.NoError(t, errC)
	}()
	var wg sync.WaitGroup
	defer wg.Wait()

	var observeToken atomic.Value
	serverErrs := make(chan error, 4)
	s := udp.NewServer(options.WithHandlerFunc(func(w *responsewriter.ResponseWriter[*client.Conn], r *pool.Message) {
		path, errP := r.Path()
		if errP != nil {
			serverErrs <- errP
			return
		}
		if path == testObservePath {
			observeToken.Store(r.Token())
			errS := w.SetResponse(codes.Content, message.TextPlain, bytes.NewReader([]byte("1")))
			if errS == nil {
				w.Message().SetObserve(1)
			}
			if errS != nil {
				serverErrs <- errS
			}
			return
		}
		// The callback waits for this response: send notifications 2 and 3
		// before it.
		token, _ := observeToken.Load().(message.Token)
		for _, seq := range []uint32{2, 3} {
			notification := w.Conn().AcquireMessage(r.Context())
			notification.SetCode(codes.Content)
			notification.SetType(message.NonConfirmable)
			notification.SetMessageID(w.Conn().GetMessageID())
			notification.SetToken(token)
			notification.SetObserve(seq)
			notification.SetContentFormat(message.TextPlain)
			notification.SetBody(bytes.NewReader([]byte{byte('0' + seq)}))
			errW := w.Conn().WriteMessage(notification)
			w.Conn().ReleaseMessage(notification)
			if errW != nil {
				serverErrs <- errW
				return
			}
		}
		errS := w.SetResponse(codes.Content, message.TextPlain, bytes.NewReader([]byte("other")))
		if errS == nil && r.HasOption(message.Observe) {
			w.Message().SetObserve(1)
		}
		if errS != nil {
			serverErrs <- errS
		}
	}))
	defer s.Stop()

	wg.Add(1)
	go func() {
		defer wg.Done()
		errS := s.Serve(l)
		assert.NoError(t, errS)
	}()

	cc, err := udp.Dial(l.LocalAddr().String())
	require.NoError(t, err)
	defer func() {
		errC := cc.Close()
		require.NoError(t, errC)
	}()

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	var running atomic.Int32
	var mutex sync.Mutex
	var seen []uint32
	overlapped := atomic.Bool{}
	waitErr := make(chan error, 1)
	last := make(chan struct{})
	_, err = cc.Observe(ctx, testObservePath, func(n *pool.Message) {
		if running.Add(1) != 1 {
			overlapped.Store(true)
		}
		defer running.Add(-1)
		seq, errO := n.Observe()
		if errO != nil {
			return
		}
		mutex.Lock()
		seen = append(seen, seq)
		mutex.Unlock()
		switch seq {
		case 1:
			waitErr <- wait(ctx, cc)
		case 3:
			close(last)
		}
	})
	require.NoError(t, err)

	select {
	case errW := <-waitErr:
		require.NoError(t, errW)
	case <-ctx.Done():
		require.FailNow(t, "the callback did not receive its response")
	}
	select {
	case <-last:
	case <-ctx.Done():
		require.FailNow(t, "the last notification was not delivered")
	}
	require.False(t, overlapped.Load(), "Observe callbacks overlapped")
	mutex.Lock()
	defer mutex.Unlock()
	// Notification 2 arrived while the first callback ran and was superseded
	// by notification 3 before that callback returned.
	require.Equal(t, []uint32{1, 3}, seen)
	require.Empty(t, serverErrs)
}
