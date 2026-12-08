package dtls_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/plgd-dev/go-coap/v3/dtls"
	"github.com/plgd-dev/go-coap/v3/dtls/server"
	coapNet "github.com/plgd-dev/go-coap/v3/net"
	"github.com/plgd-dev/go-coap/v3/options"
	"github.com/plgd-dev/go-coap/v3/udp/client"
	"github.com/stretchr/testify/require"
)

// dialAndPingWithin dials addr and pings it. The timeout bounds the handshake
// as well, which the context of Ping does not: the connection is closed when
// it expires, and the attempt has ended when dialAndPingWithin returns.
func dialAndPingWithin[T dtls.DTLSClientConfig](addr string, cfg T, timeout time.Duration) error {
	cc, err := dtls.Dial(addr, cfg)
	if err != nil {
		return err
	}
	defer cc.Close()
	pinged := make(chan error, 1)
	go func() { pinged <- pingWithin(cc, timeout) }()
	select {
	case err = <-pinged:
		return err
	case <-time.After(timeout):
		_ = cc.Close()
		return <-pinged
	}
}

func pingWithin(cc *client.Conn, timeout time.Duration) error {
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	return cc.Ping(ctx)
}

func TestServerMaxConnections(t *testing.T) {
	serverCfg, clientCfg, _, err := createDTLSConfig()
	require.NoError(t, err)
	listener, err := coapNet.NewDTLSListener("udp4", "127.0.0.1:0", serverCfg)
	require.NoError(t, err)
	defer listener.Close()
	refused := make(chan error, 16)
	s := dtls.NewServer(
		options.WithMaxConnections(1),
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
	go func() { served <- s.Serve(listener) }()
	defer func() {
		s.Stop()
		require.NoError(t, <-served)
	}()
	addr := listener.Addr().String()

	first, err := dtls.Dial(addr, clientCfg)
	require.NoError(t, err)
	require.NoError(t, pingWithin(first, 5*time.Second))

	// The server closes the second connection before its handshake, which the
	// client does not notice until its own handshake times out: stop waiting
	// for it once the refusal is reported.
	second, err := dtls.Dial(addr, clientCfg)
	require.NoError(t, err)
	pinged := make(chan error, 1)
	go func() { pinged <- pingWithin(second, 5*time.Second) }()
	select {
	case err := <-refused:
		require.ErrorIs(t, err, server.ErrMaxConnectionsReached)
	case <-time.After(5 * time.Second):
		t.Fatal("the refusal was not reported")
	}
	_ = second.Close()
	select {
	case err := <-pinged:
		require.Error(t, err)
	case <-time.After(5 * time.Second):
		t.Fatal("the refused client still waits for its handshake")
	}
	// A closed connection frees its slot.
	require.NoError(t, first.Close())
	require.Eventually(t, func() bool {
		return dialAndPingWithin(addr, clientCfg, time.Second) == nil
	}, 15*time.Second, 10*time.Millisecond)
}
