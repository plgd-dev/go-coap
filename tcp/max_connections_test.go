package tcp_test

import (
	"context"
	"errors"
	"net"
	"testing"
	"time"

	coapNet "github.com/plgd-dev/go-coap/v3/net"
	"github.com/plgd-dev/go-coap/v3/options"
	"github.com/plgd-dev/go-coap/v3/tcp"
	"github.com/plgd-dev/go-coap/v3/tcp/client"
	"github.com/plgd-dev/go-coap/v3/tcp/server"
	"github.com/stretchr/testify/require"
)

func serveWithMaxConnections(t *testing.T, l server.Listener, limit uint32) <-chan error {
	t.Helper()
	refused := make(chan error, 16)
	s := tcp.NewServer(
		options.WithMaxConnections(limit),
		options.WithErrors(func(err error) {
			if errors.Is(err, server.ErrMaxConnectionsReached) {
				select {
				case refused <- err:
				default:
				}
			}
		}),
	)
	served := make(chan error, 1)
	go func() { served <- s.Serve(l) }()
	t.Cleanup(func() {
		s.Stop()
		require.NoError(t, <-served)
	})
	return refused
}

func ping(t *testing.T, cc interface {
	Ping(context.Context) error
}, timeout time.Duration,
) error {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	return cc.Ping(ctx)
}

func requireReported(t *testing.T, refused <-chan error) {
	t.Helper()
	select {
	case err := <-refused:
		require.ErrorIs(t, err, server.ErrMaxConnectionsReached)
	case <-time.After(5 * time.Second):
		t.Fatal("that the server is full was not reported")
	}
}

// A full server accepts no connection: a new one waits in the listener's
// backlog and is served once a slot is freed.
func TestServerMaxConnections(t *testing.T) {
	listener, err := coapNet.NewTCPListener("tcp4", "127.0.0.1:0")
	require.NoError(t, err)
	refused := serveWithMaxConnections(t, listener, 1)
	addr := listener.Addr().String()

	first, err := tcp.Dial(addr)
	require.NoError(t, err)
	require.NoError(t, ping(t, first, 5*time.Second))

	// The kernel completes the TCP handshake, but the server does not accept
	// the connection, so it is not served.
	second, err := tcp.Dial(addr)
	require.NoError(t, err)
	defer second.Close()
	require.Error(t, ping(t, second, 300*time.Millisecond))
	requireReported(t, refused)

	// A closed connection frees its slot, and the waiting one is accepted.
	require.NoError(t, first.Close())
	require.Eventually(t, func() bool {
		return ping(t, second, time.Second) == nil
	}, 10*time.Second, 10*time.Millisecond)
}

// A TLS connection takes a slot only once its handshake has completed, so a
// handshake in progress does not keep a client from being served; and a full
// server starts no further handshake until a slot is freed.
func TestTLSServerMaxConnectionsCountsHandshakedConnections(t *testing.T) {
	serverCfg, clientCfg, _, err := createTLSConfig()
	require.NoError(t, err)
	listener, err := coapNet.NewTLSListener("tcp4", "127.0.0.1:0", serverCfg)
	require.NoError(t, err)
	refused := serveWithMaxConnections(t, listener, 1)
	addr := listener.Addr().String()

	// Never starts its handshake.
	idle, err := net.Dial("tcp4", addr)
	require.NoError(t, err)
	defer idle.Close()

	first, err := tcp.Dial(addr, options.WithTLS(clientCfg))
	require.NoError(t, err)
	defer first.Close()
	require.NoError(t, ping(t, first, 5*time.Second))

	// The server is full, so the second client's handshake does not start.
	type dialed struct {
		cc  *client.Conn
		err error
	}
	secondDialed := make(chan dialed, 1)
	go func() {
		cc, dialErr := tcp.Dial(addr, options.WithTLS(clientCfg.Clone()))
		secondDialed <- dialed{cc, dialErr}
	}()
	requireReported(t, refused)
	select {
	case d := <-secondDialed:
		if d.cc != nil {
			_ = d.cc.Close()
		}
		t.Fatal("a full server completed a TLS handshake")
	case <-time.After(300 * time.Millisecond):
	}

	require.NoError(t, first.Close())
	select {
	case d := <-secondDialed:
		require.NoError(t, d.err)
		defer d.cc.Close()
		require.NoError(t, ping(t, d.cc, 5*time.Second))
	case <-time.After(10 * time.Second):
		t.Fatal("the waiting TLS client was not served once a slot was freed")
	}
}

// A TLS connection takes the slot of its host only once its handshake has
// completed, and a host at its limit gets no handshake until one of its
// connections has closed.
func TestTLSServerMaxConnectionsPerHost(t *testing.T) {
	serverCfg, clientCfg, _, err := createTLSConfig()
	require.NoError(t, err)
	listener, err := coapNet.NewTLSListener("tcp4", "127.0.0.1:0", serverCfg)
	require.NoError(t, err)
	refused := make(chan error, 16)
	s := tcp.NewServer(
		options.WithMaxConnectionsPerHost(1),
		options.WithErrors(func(err error) {
			if errors.Is(err, server.ErrMaxConnectionsPerHostReached) {
				refused <- err
			}
		}),
	)
	served := make(chan error, 1)
	go func() { served <- s.Serve(listener) }()
	t.Cleanup(func() {
		s.Stop()
		require.NoError(t, <-served)
	})
	addr := listener.Addr().String()

	// Never starts its handshake.
	idle, err := net.Dial("tcp4", addr)
	require.NoError(t, err)
	defer idle.Close()

	first, err := tcp.Dial(addr, options.WithTLS(clientCfg))
	require.NoError(t, err)
	defer first.Close()
	require.NoError(t, ping(t, first, 5*time.Second))

	second, err := tcp.Dial(addr, options.WithTLS(clientCfg))
	if err == nil {
		_ = second.Close()
	}
	require.Error(t, err, "a host at its limit completed a TLS handshake")
	select {
	case refusal := <-refused:
		require.ErrorIs(t, refusal, server.ErrMaxConnectionsPerHostReached)
	case <-time.After(5 * time.Second):
		t.Fatal("the refusal was not reported")
	}

	// A closed connection frees its slot once the server has noticed it.
	require.NoError(t, first.Close())
	require.Eventually(t, func() bool {
		cc, dialErr := tcp.Dial(addr, options.WithTLS(clientCfg))
		if dialErr != nil {
			return false
		}
		defer cc.Close()
		return ping(t, cc, time.Second) == nil
	}, 10*time.Second, 10*time.Millisecond)
}

// Closing the listener ends Serve also while the server is full and calls no
// Accept.
func TestServerMaxConnectionsListenerClosedWhileFull(t *testing.T) {
	listener, err := coapNet.NewTCPListener("tcp4", "127.0.0.1:0")
	require.NoError(t, err)
	s := tcp.NewServer(options.WithMaxConnections(1))
	defer s.Stop()
	served := make(chan error, 1)
	go func() { served <- s.Serve(listener) }()

	cc, err := tcp.Dial(listener.Addr().String())
	require.NoError(t, err)
	defer cc.Close()
	require.NoError(t, ping(t, cc, 5*time.Second))

	require.NoError(t, listener.Close())
	select {
	case err := <-served:
		require.NoError(t, err)
	case <-time.After(5 * time.Second):
		t.Fatal("Serve did not return after the listener of a full server was closed")
	}
}

// Closing the listener of a full server stops it before it waits for its
// connections, so a pending handshake does not hold Serve until the handshake
// times out.
func TestTLSServerMaxConnectionsListenerClosedWhileHandshaking(t *testing.T) {
	serverCfg, clientCfg, _, err := createTLSConfig()
	require.NoError(t, err)
	listener, err := coapNet.NewTLSListener("tcp4", "127.0.0.1:0", serverCfg)
	require.NoError(t, err)
	s := tcp.NewServer(options.WithMaxConnections(1), options.WithHandshakeTimeout(time.Minute))
	defer s.Stop()
	served := make(chan error, 1)
	go func() { served <- s.Serve(listener) }()
	addr := listener.Addr().String()

	// Accepted first; never starts its handshake.
	idle, err := net.Dial("tcp4", addr)
	require.NoError(t, err)
	defer idle.Close()

	cc, err := tcp.Dial(addr, options.WithTLS(clientCfg))
	require.NoError(t, err)
	defer cc.Close()
	require.NoError(t, ping(t, cc, 5*time.Second))

	require.NoError(t, listener.Close())
	select {
	case err := <-served:
		require.NoError(t, err)
	case <-time.After(5 * time.Second):
		t.Fatal("a pending handshake kept Serve from returning")
	}
}
