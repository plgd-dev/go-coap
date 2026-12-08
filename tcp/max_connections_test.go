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

func TestServerMaxConnections(t *testing.T) {
	listener, err := coapNet.NewTCPListener("tcp4", "127.0.0.1:0")
	require.NoError(t, err)
	refused := serveWithMaxConnections(t, listener, 1)
	addr := listener.Addr().String()

	first, err := tcp.Dial(addr)
	require.NoError(t, err)
	require.NoError(t, ping(t, first, 5*time.Second))

	// The server closes a connection over the limit as soon as it accepts it.
	second, err := net.Dial("tcp4", addr)
	require.NoError(t, err)
	defer second.Close()
	require.NoError(t, second.SetReadDeadline(time.Now().Add(5*time.Second)))
	_, err = second.Read(make([]byte, 1))
	require.Error(t, err)
	var netErr net.Error
	require.False(t, errors.As(err, &netErr) && netErr.Timeout(), "the refused connection was not closed")
	select {
	case err := <-refused:
		require.ErrorContains(t, err, second.LocalAddr().String())
	case <-time.After(5 * time.Second):
		t.Fatal("the refusal was not reported")
	}

	// A closed connection frees its slot.
	require.NoError(t, first.Close())
	require.Eventually(t, func() bool {
		cc, dialErr := tcp.Dial(addr)
		if dialErr != nil {
			return false
		}
		defer cc.Close()
		return ping(t, cc, time.Second) == nil
	}, 10*time.Second, 10*time.Millisecond)
}

// A TLS connection takes a slot only once its handshake has completed, so
// handshakes in progress do not keep clients from being served.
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

	second, err := tcp.Dial(addr, options.WithTLS(clientCfg.Clone()))
	if err == nil {
		defer second.Close()
		require.Error(t, ping(t, second, time.Second))
	}
	select {
	case err := <-refused:
		require.ErrorIs(t, err, server.ErrMaxConnectionsReached)
	case <-time.After(5 * time.Second):
		t.Fatal("the refusal was not reported")
	}
}
