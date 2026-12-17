package udp_test

import (
	"context"
	"net"
	"testing"
	"time"

	"github.com/plgd-dev/go-coap/v3/message/codes"
	coapNet "github.com/plgd-dev/go-coap/v3/net"
	"github.com/plgd-dev/go-coap/v3/options"
	"github.com/plgd-dev/go-coap/v3/udp"
	"github.com/plgd-dev/go-coap/v3/udp/client"
	"github.com/stretchr/testify/require"
)

func waitServe(t *testing.T, served <-chan error) {
	t.Helper()
	select {
	case err := <-served:
		require.NoError(t, err)
	case <-time.After(5 * time.Second):
		t.Fatal("Serve did not return after its context was cancelled")
	}
}

// Cancelling the server context, with no peer, stops a Serve that waits for a
// datagram and closes its listener, so that its port can be bound again.
func TestServerStopsWhenContextIsCancelled(t *testing.T) {
	l, err := coapNet.NewListenUDP("udp4", "127.0.0.1:0")
	require.NoError(t, err)
	defer func() { _ = l.Close() }()
	addr := l.LocalAddr().String()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	s := udp.NewServer(options.WithContext(ctx))
	served := make(chan error, 1)
	go func() { served <- s.Serve(l) }()
	// Let Serve block in its read before the cancellation.
	time.Sleep(50 * time.Millisecond)

	cancel()
	waitServe(t, served)
	_, _, err = l.ReadWithContext(context.Background(), make([]byte, 16))
	require.ErrorIs(t, err, coapNet.ErrConnectionIsClosed)
	rebound, err := net.ListenPacket("udp4", addr)
	require.NoError(t, err)
	require.NoError(t, rebound.Close())
}

// Cancelling the server context closes the connections the server serves, and
// Serve returns.
func TestServerClosesConnectionsWhenContextIsCancelled(t *testing.T) {
	l, err := coapNet.NewListenUDP("udp4", "127.0.0.1:0")
	require.NoError(t, err)
	defer func() { _ = l.Close() }()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	serverConnClosed := make(chan struct{})
	s := udp.NewServer(options.WithContext(ctx), options.WithOnNewConn(func(cc *client.Conn) {
		cc.AddOnClose(func() { close(serverConnClosed) })
	}))
	served := make(chan error, 1)
	go func() { served <- s.Serve(l) }()

	cc, err := udp.Dial(l.LocalAddr().String())
	require.NoError(t, err)
	defer func() { _ = cc.Close() }()
	// A request, unlike a ping, makes the server create a connection.
	reqCtx, reqCancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer reqCancel()
	resp, err := cc.Get(reqCtx, "/a")
	require.NoError(t, err)
	require.Equal(t, codes.NotFound, resp.Code())
	select {
	case <-serverConnClosed:
		t.Fatal("the server connection was closed before the cancellation")
	default:
	}

	cancel()
	waitServe(t, served)
	select {
	case <-serverConnClosed:
	case <-time.After(5 * time.Second):
		t.Fatal("the server connection was not closed")
	}
}
