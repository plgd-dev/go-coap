package udp_test

import (
	"bytes"
	"context"
	"net"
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
	"github.com/stretchr/testify/require"
)

// A connection whose handler is still running is not evicted, however long its
// peer has been silent; once the handler has returned and the connection has
// been idle long enough, it makes room for a new peer.
func TestServeDoesNotEvictConnectionWithActiveHandler(t *testing.T) {
	const idle = 100 * time.Millisecond
	l, err := coapNet.NewListenUDP("udp4", "127.0.0.1:0")
	require.NoError(t, err)
	defer l.Close()
	started := make(chan struct{}, 1)
	releaseHandler := make(chan struct{})
	var releaseOnce sync.Once
	release := func() { releaseOnce.Do(func() { close(releaseHandler) }) }
	s := udp.NewServer(
		options.WithMaxConnections(1),
		options.WithEvictIdleConnectionsAfter(idle),
		options.WithHandlerFunc(func(w *responsewriter.ResponseWriter[*client.Conn], r *pool.Message) {
			if p, _ := r.Path(); p == "/block" {
				started <- struct{}{}
				<-releaseHandler
			}
			_ = w.SetResponse(codes.Content, message.TextPlain, nil)
		}),
	)
	served := make(chan error, 1)
	go func() { served <- s.Serve(l) }()
	defer func() {
		s.Stop()
		require.NoError(t, <-served)
	}()
	// Runs before Stop, which waits for the handler.
	defer release()
	addr := l.LocalAddr().String()
	get := func(cc *client.Conn, path string, timeout time.Duration) error {
		ctx, cancel := context.WithTimeout(context.Background(), timeout)
		defer cancel()
		_, getErr := cc.Get(ctx, path)
		return getErr
	}

	first, err := udp.Dial(addr, options.WithTransmission(1, time.Hour, 0))
	require.NoError(t, err)
	defer first.Close()
	go func() { _ = get(first, "/block", 10*time.Second) }()
	select {
	case <-started:
	case <-time.After(5 * time.Second):
		t.Fatal("the handler did not start")
	}
	time.Sleep(2 * idle)

	second, err := udp.Dial(addr, options.WithTransmission(1, 50*time.Millisecond, 2, 1))
	require.NoError(t, err)
	defer second.Close()
	require.Error(t, get(second, "/a", 300*time.Millisecond), "a connection with an active handler was evicted")

	release()
	require.Eventually(t, func() bool {
		return get(second, "/a", 300*time.Millisecond) == nil
	}, 5*time.Second, 10*time.Millisecond)
}

// A connection waiting for the response to a Non-confirmable request, or
// observing a resource, has work in flight, so it is not idle.
func TestConnIdleSeesRequestsAndObservations(t *testing.T) {
	l, err := coapNet.NewListenUDP("udp4", "127.0.0.1:0")
	require.NoError(t, err)
	defer l.Close()
	releaseSlow := make(chan struct{})
	var releaseOnce sync.Once
	release := func() { releaseOnce.Do(func() { close(releaseSlow) }) }
	s := udp.NewServer(options.WithHandlerFunc(func(w *responsewriter.ResponseWriter[*client.Conn], r *pool.Message) {
		path, _ := r.Path()
		switch path {
		case "/slow":
			<-releaseSlow
			_ = w.SetResponse(codes.Content, message.TextPlain, nil)
		case "/obs":
			if obs, obsErr := r.Observe(); obsErr == nil && obs == 0 {
				_ = w.SetResponse(codes.Content, message.TextPlain, nil, message.Option{ID: message.Observe, Value: []byte{2}})
				return
			}
			_ = w.SetResponse(codes.Content, message.TextPlain, nil)
		}
	}))
	served := make(chan error, 1)
	go func() { served <- s.Serve(l) }()
	defer func() {
		s.Stop()
		require.NoError(t, <-served)
	}()
	// Runs before Stop, which waits for the slow handler.
	defer release()
	cc, err := udp.Dial(l.LocalAddr().String())
	require.NoError(t, err)
	defer cc.Close()
	require.True(t, cc.Idle())

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	req, err := cc.NewGetRequest(ctx, "/slow")
	require.NoError(t, err)
	req.SetType(message.NonConfirmable)
	done := make(chan error, 1)
	go func() {
		resp, doErr := cc.Do(req)
		if resp != nil {
			cc.ReleaseMessage(resp)
		}
		done <- doErr
	}()
	require.Eventually(t, func() bool { return !cc.Idle() }, time.Second, time.Millisecond)
	release()
	require.NoError(t, <-done)
	require.Eventually(t, cc.Idle, time.Second, time.Millisecond)

	obs, err := cc.Observe(ctx, "/obs", func(*pool.Message) {})
	require.NoError(t, err)
	require.Eventually(t, func() bool { return !cc.Idle() }, time.Second, time.Millisecond)
	require.Never(t, cc.Idle, 100*time.Millisecond, 10*time.Millisecond)
	require.NoError(t, obs.Cancel(ctx))
	require.Eventually(t, cc.Idle, time.Second, time.Millisecond)
}

// A Q-Block request that was acknowledged and waits for its response keeps the
// connection busy.
func TestConnIdleSeesAcknowledgedQBlockRequest(t *testing.T) {
	for name, do := range map[string]func(context.Context, *client.Conn){
		"Q-Block2": func(ctx context.Context, cc *client.Conn) { _, _ = cc.Get(ctx, "/slow") },
		"Q-Block1": func(ctx context.Context, cc *client.Conn) {
			_, _ = cc.Post(ctx, "/slow", message.TextPlain, bytes.NewReader([]byte("body")))
		},
	} {
		t.Run(name, func(t *testing.T) {
			peer, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
			require.NoError(t, err)
			defer peer.Close()
			cc, err := udp.Dial(peer.LocalAddr().String(), options.WithQBlockwise(options.QBlockwiseOnly))
			require.NoError(t, err)
			defer cc.Close()

			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			go do(ctx, cc)
			require.NoError(t, peer.SetReadDeadline(time.Now().Add(5*time.Second)))
			buf := make([]byte, 1500)
			_, addr, err := peer.ReadFromUDP(buf)
			require.NoError(t, err)
			// Only an Empty ACK: a separate response would follow later.
			_, err = peer.WriteToUDP([]byte{0x60, 0, buf[2], buf[3]}, addr)
			require.NoError(t, err)

			require.Never(t, cc.Idle, 300*time.Millisecond, 10*time.Millisecond)
			cancel()
			require.Eventually(t, cc.Idle, time.Second, time.Millisecond)
		})
	}
}
