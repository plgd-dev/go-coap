package tcp_test

import (
	"context"
	"net"
	"testing"
	"time"

	coapNet "github.com/plgd-dev/go-coap/v3/net"
	"github.com/plgd-dev/go-coap/v3/options"
	"github.com/plgd-dev/go-coap/v3/tcp"
	"github.com/plgd-dev/go-coap/v3/tcp/client"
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

// Cancelling the server context, with no peer connected, stops a Serve that
// waits in Accept and closes its listener, so that its port can be bound again.
func TestServerStopsWhenContextIsCancelled(t *testing.T) {
	l, err := coapNet.NewTCPListener("tcp4", "127.0.0.1:0")
	require.NoError(t, err)
	defer func() { _ = l.Close() }()
	addr := l.Addr().String()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	s := tcp.NewServer(options.WithContext(ctx))
	served := make(chan error, 1)
	go func() { served <- s.Serve(l) }()
	// Let Serve block in Accept before the cancellation.
	time.Sleep(50 * time.Millisecond)

	cancel()
	waitServe(t, served)
	_, err = l.AcceptWithContext(context.Background())
	require.ErrorIs(t, err, coapNet.ErrListenerIsClosed)
	rebound, err := net.Listen("tcp4", addr)
	require.NoError(t, err)
	require.NoError(t, rebound.Close())
}

// Cancelling the server context closes the connections the server serves, and
// Serve returns.
func TestServerClosesConnectionsWhenContextIsCancelled(t *testing.T) {
	l, err := coapNet.NewTCPListener("tcp4", "127.0.0.1:0")
	require.NoError(t, err)
	defer func() { _ = l.Close() }()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	serverConnClosed := make(chan struct{})
	s := tcp.NewServer(options.WithContext(ctx), options.WithOnNewConn(func(cc *client.Conn) {
		cc.AddOnClose(func() { close(serverConnClosed) })
	}))
	served := make(chan error, 1)
	go func() { served <- s.Serve(l) }()

	cc, err := tcp.Dial(l.Addr().String())
	require.NoError(t, err)
	defer func() { _ = cc.Close() }()
	pingCtx, pingCancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer pingCancel()
	require.NoError(t, cc.Ping(pingCtx))

	cancel()
	waitServe(t, served)
	select {
	case <-serverConnClosed:
	case <-time.After(5 * time.Second):
		t.Fatal("the server connection was not closed")
	}
	select {
	case <-cc.Done():
	case <-time.After(5 * time.Second):
		t.Fatal("the client did not see its connection closed")
	}
}
