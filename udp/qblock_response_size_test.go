package udp_test

import (
	"bytes"
	"context"
	"fmt"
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
	"github.com/stretchr/testify/require"
)

type qSizedObserver struct {
	cc    *client.Conn
	token message.Token
}

// startQSizedServer starts a server with the given MTU whose response has as
// many bytes as the body of the request says. It reports each observer.
func startQSizedServer(t *testing.T, mtu uint16) (string, <-chan qSizedObserver) {
	t.Helper()
	observers := make(chan qSizedObserver, 1)
	s := udp.NewServer(options.WithQBlockwise(options.QBlockwiseOnly), options.WithMTU(mtu),
		options.WithHandlerFunc(func(w *responsewriter.ResponseWriter[*client.Conn], r *pool.Message) {
			body, err := r.ReadBody()
			if err != nil {
				return
			}
			var size int
			if _, err = fmt.Sscan(string(body), &size); err != nil {
				return
			}
			_ = w.SetResponse(codes.Content, message.TextPlain, bytes.NewReader(make([]byte, size)))
			if observe, err := r.Observe(); err == nil && observe == 0 {
				w.Message().SetObserve(2)
				observers <- qSizedObserver{cc: w.Conn(), token: bytes.Clone(r.Token())}
			}
		}))
	l, err := coapNet.NewListenUDP("udp4", "127.0.0.1:0")
	require.NoError(t, err)
	done := make(chan error, 1)
	go func() { done <- s.Serve(l) }()
	t.Cleanup(func() {
		s.Stop()
		require.NoError(t, <-done)
		_ = l.Close()
	})
	return l.LocalAddr().String(), observers
}

// A response to a Q-Block1 request that does not fit whole in a datagram of
// the server is split, though it is not larger than a block of the upload. One
// that fits stays whole.
func TestQBlock1ResponseOverServerMTU(t *testing.T) {
	addr, _ := startQSizedServer(t, 576)
	var split atomic.Bool
	cc, err := udp.Dial(addr, options.WithQBlockwise(options.QBlockwiseOnly),
		options.WithRequestMonitor(func(_ *client.Conn, msg *pool.Message) (bool, error) {
			if msg.HasOption(message.QBlock2) {
				split.Store(true)
			}
			return false, nil
		}))
	require.NoError(t, err)
	defer cc.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	// Around the block size, the MTU and the block size of the upload.
	for _, size := range []int{255, 256, 257, 540, 570, 576, 900, 1024, 1025} {
		split.Store(false)
		resp, err := cc.Post(ctx, "/x", message.TextPlain, bytes.NewReader(fmt.Append(nil, size)))
		require.NoError(t, err, "size %d", size)
		require.Equal(t, codes.Content, resp.Code(), "size %d", size)
		body, err := resp.ReadBody()
		require.NoError(t, err)
		require.Len(t, body, size)
		require.Equal(t, size > 560, split.Load(), "size %d", size)
		cc.ReleaseMessage(resp)
	}
}

// The notifications of a FETCH observation have blocks that fit in the
// datagrams of both peers, whatever the block size of the registration is.
func TestQBlockFetchObserveWithSmallMTU(t *testing.T) {
	for _, tt := range []struct {
		name                 string
		serverMTU, clientMTU uint16
		registrationResponse int
	}{
		{name: "small server", serverMTU: 576, clientMTU: 1472, registrationResponse: 5},
		{name: "small server with large response", serverMTU: 576, clientMTU: 1472, registrationResponse: 900},
		{name: "small client", serverMTU: 1472, clientMTU: 576, registrationResponse: 5},
		{name: "both small", serverMTU: 576, clientMTU: 576, registrationResponse: 5},
	} {
		t.Run(tt.name, func(t *testing.T) {
			addr, observers := startQSizedServer(t, tt.serverMTU)
			cc, err := udp.Dial(addr, options.WithQBlockwise(options.QBlockwiseOnly), options.WithMTU(tt.clientMTU))
			require.NoError(t, err)
			defer cc.Close()
			ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
			defer cancel()

			req, err := cc.NewFetchRequest(ctx, "/x", message.TextPlain, bytes.NewReader(fmt.Append(nil, tt.registrationResponse)))
			require.NoError(t, err)
			req.SetObserve(0)
			req.SetType(message.Confirmable)
			sizes := make(chan int64, 2)
			_, err = cc.DoObserve(req, func(r *pool.Message) {
				size, errS := r.BodySize()
				if errS != nil {
					size = -1
				}
				sizes <- size
			})
			require.NoError(t, err)
			receive := func() int64 {
				select {
				case size := <-sizes:
					return size
				case <-ctx.Done():
					require.Fail(t, "no notification")
					return 0
				}
			}
			require.Equal(t, int64(tt.registrationResponse), receive())

			observer := <-observers
			n := observer.cc.AcquireMessage(observer.cc.Context())
			defer observer.cc.ReleaseMessage(n)
			n.SetCode(codes.Content)
			n.SetToken(observer.token)
			n.SetObserve(3)
			n.SetContentFormat(message.TextPlain)
			n.SetBody(bytes.NewReader(make([]byte, 900)))
			require.NoError(t, observer.cc.WriteMessage(n))
			require.Equal(t, int64(900), receive())
		})
	}
}
