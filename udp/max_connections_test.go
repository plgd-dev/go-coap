package udp_test

import (
	"context"
	"errors"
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
	udpServer "github.com/plgd-dev/go-coap/v3/udp/server"
	"github.com/stretchr/testify/require"
)

// Through the Serve loop: the peer that holds the only slot is answered, a
// second peer's requests are dropped, and its refusals are reported once per
// minute, not once per datagram.
func TestServeDropsPeersOverMaxConnections(t *testing.T) {
	l, err := coapNet.NewListenUDP("udp4", "127.0.0.1:0")
	require.NoError(t, err)
	defer l.Close()
	var refusals atomic.Int32
	s := udp.NewServer(
		options.WithMaxConnections(1),
		options.WithErrors(func(err error) {
			if errors.Is(err, udpServer.ErrMaxConnectionsReached) {
				refusals.Add(1)
			}
		}),
		options.WithHandlerFunc(func(w *responsewriter.ResponseWriter[*client.Conn], _ *pool.Message) {
			_ = w.SetResponse(codes.Content, message.TextPlain, nil)
		}),
	)
	served := make(chan error, 1)
	go func() { served <- s.Serve(l) }()
	defer func() {
		s.Stop()
		require.NoError(t, <-served)
	}()
	addr := l.LocalAddr().String()
	get := func(cc *client.Conn, timeout time.Duration) error {
		ctx, cancel := context.WithTimeout(context.Background(), timeout)
		defer cancel()
		_, getErr := cc.Get(ctx, "/a")
		return getErr
	}

	first, err := udp.Dial(addr)
	require.NoError(t, err)
	defer first.Close()
	require.NoError(t, get(first, 5*time.Second))

	second, err := udp.Dial(addr, options.WithTransmission(1, 50*time.Millisecond, 2, 1))
	require.NoError(t, err)
	defer second.Close()
	for range 3 {
		require.Error(t, get(second, 300*time.Millisecond))
	}
	require.Equal(t, int32(1), refusals.Load())

	// The first peer is still served.
	require.NoError(t, get(first, 5*time.Second))
}

// Through the Serve loop: at the limit per host, requests from another port of
// the host are dropped and reported, and its connection is still served.
func TestServeDropsPeersOverMaxConnectionsPerHost(t *testing.T) {
	l, err := coapNet.NewListenUDP("udp4", "127.0.0.1:0")
	require.NoError(t, err)
	defer l.Close()
	var refusals atomic.Int32
	s := udp.NewServer(
		options.WithMaxConnectionsPerHost(1),
		options.WithErrors(func(err error) {
			if errors.Is(err, udpServer.ErrMaxConnectionsPerHostReached) {
				refusals.Add(1)
			}
		}),
		options.WithHandlerFunc(func(w *responsewriter.ResponseWriter[*client.Conn], _ *pool.Message) {
			_ = w.SetResponse(codes.Content, message.TextPlain, nil)
		}),
	)
	served := make(chan error, 1)
	go func() { served <- s.Serve(l) }()
	defer func() {
		s.Stop()
		require.NoError(t, <-served)
	}()
	addr := l.LocalAddr().String()
	get := func(cc *client.Conn, timeout time.Duration) error {
		ctx, cancel := context.WithTimeout(context.Background(), timeout)
		defer cancel()
		_, getErr := cc.Get(ctx, "/a")
		return getErr
	}

	first, err := udp.Dial(addr)
	require.NoError(t, err)
	defer first.Close()
	require.NoError(t, get(first, 5*time.Second))

	second, err := udp.Dial(addr, options.WithTransmission(1, 50*time.Millisecond, 2, 1))
	require.NoError(t, err)
	defer second.Close()
	for range 3 {
		require.Error(t, get(second, 300*time.Millisecond))
	}
	require.Equal(t, int32(1), refusals.Load())
	require.NoError(t, get(first, 5*time.Second))
}
