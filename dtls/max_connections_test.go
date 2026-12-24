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

	// The server is full, so it does not accept the second connection: the
	// client retransmits its handshake until a slot is freed.
	second, err := dtls.Dial(addr, clientCfg)
	require.NoError(t, err)
	defer second.Close()
	pinged := make(chan error, 1)
	go func() { pinged <- pingWithin(second, 15*time.Second) }()
	select {
	case err := <-refused:
		require.ErrorIs(t, err, server.ErrMaxConnectionsReached)
	case <-time.After(5 * time.Second):
		t.Fatal("that the server is full was not reported")
	}
	select {
	case err := <-pinged:
		t.Fatalf("a full server served a connection: %v", err)
	case <-time.After(300 * time.Millisecond):
	}

	// A closed connection frees its slot, and the waiting client is served.
	require.NoError(t, first.Close())
	select {
	case err := <-pinged:
		require.NoError(t, err)
	case <-time.After(20 * time.Second):
		t.Fatal("the waiting client was not served once a slot was freed")
	}
}

// Closing the listener ends Serve also while the server is full and calls no
// Accept.
func TestServerMaxConnectionsListenerClosedWhileFull(t *testing.T) {
	serverCfg, clientCfg, _, err := createDTLSConfig()
	require.NoError(t, err)
	listener, err := coapNet.NewDTLSListener("udp4", "127.0.0.1:0", serverCfg)
	require.NoError(t, err)
	s := dtls.NewServer(options.WithMaxConnections(1))
	defer s.Stop()
	served := make(chan error, 1)
	go func() { served <- s.Serve(listener) }()

	cc, err := dtls.Dial(listener.Addr().String(), clientCfg)
	require.NoError(t, err)
	defer cc.Close()
	require.NoError(t, pingWithin(cc, 5*time.Second))

	require.NoError(t, listener.Close())
	select {
	case err := <-served:
		require.NoError(t, err)
	case <-time.After(5 * time.Second):
		t.Fatal("Serve did not return after the listener of a full server was closed")
	}
}

// At the limit per host the server closes a new connection of the host before
// its handshake: the client retransmits its handshake and is served once a
// connection of the host has closed.
func TestServerMaxConnectionsPerHost(t *testing.T) {
	serverCfg, clientCfg, _, err := createDTLSConfig()
	require.NoError(t, err)
	listener, err := coapNet.NewDTLSListener("udp4", "127.0.0.1:0", serverCfg)
	require.NoError(t, err)
	defer listener.Close()
	refused := make(chan error, 16)
	s := dtls.NewServer(
		options.WithMaxConnectionsPerHost(1),
		options.WithErrors(func(err error) {
			if errors.Is(err, server.ErrMaxConnectionsPerHostReached) {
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

	second, err := dtls.Dial(addr, clientCfg)
	require.NoError(t, err)
	defer second.Close()
	pinged := make(chan error, 1)
	go func() { pinged <- pingWithin(second, 15*time.Second) }()
	select {
	case refusal := <-refused:
		require.ErrorIs(t, refusal, server.ErrMaxConnectionsPerHostReached)
	case err := <-pinged:
		t.Fatalf("a second connection of the host was served: %v", err)
	case <-time.After(5 * time.Second):
		t.Fatal("the refusal was not reported")
	}

	require.NoError(t, first.Close())
	select {
	case err := <-pinged:
		require.NoError(t, err)
	case <-time.After(20 * time.Second):
		t.Fatal("the waiting client was not served once a slot was freed")
	}
}
