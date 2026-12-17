package dtls_test

import (
	"context"
	"net"
	"sync"
	"testing"
	"time"

	"github.com/plgd-dev/go-coap/v3/dtls"
	dtlsServer "github.com/plgd-dev/go-coap/v3/dtls/server"
	coapNet "github.com/plgd-dev/go-coap/v3/net"
	"github.com/plgd-dev/go-coap/v3/options"
	"github.com/plgd-dev/go-coap/v3/udp/client"
	"github.com/stretchr/testify/require"
)

// acceptSignalListener reports when Serve first waits in AcceptWithContext.
// It accepts with a context that is never cancelled, so only closing the
// listener can end a pending accept.
type acceptSignalListener struct {
	dtlsServer.Listener
	once     sync.Once
	accepted chan struct{}
}

func (l *acceptSignalListener) AcceptWithContext(context.Context) (net.Conn, error) {
	l.once.Do(func() { close(l.accepted) })
	return l.Listener.AcceptWithContext(context.Background())
}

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
	l, err := coapNet.NewDTLSListener("udp4", "127.0.0.1:0", newPSKConfig())
	require.NoError(t, err)
	defer func() { _ = l.Close() }()
	addr := l.Addr().String()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	s := dtls.NewServer(options.WithContext(ctx))
	served := make(chan error, 1)
	sl := &acceptSignalListener{Listener: l, accepted: make(chan struct{})}
	go func() { served <- s.Serve(sl) }()
	// Serve has taken the listener and waits in Accept: from now on only the
	// cancellation can wake it.
	<-sl.accepted

	cancel()
	waitServe(t, served)
	_, err = l.AcceptWithContext(context.Background())
	require.ErrorIs(t, err, coapNet.ErrListenerIsClosed)
	rebound, err := net.ListenPacket("udp4", addr)
	require.NoError(t, err)
	require.NoError(t, rebound.Close())
}

// Cancelling the server context closes the connections the server serves, and
// Serve returns only once their OnClose callbacks have finished.
// Before Serve watched the context, a cancellation closed neither the
// connections nor the listener, and Serve stayed in Accept.
func TestServerClosesConnectionsWhenContextIsCancelled(t *testing.T) {
	l, err := coapNet.NewDTLSListener("udp4", "127.0.0.1:0", newPSKConfig())
	require.NoError(t, err)
	defer func() { _ = l.Close() }()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	onCloseStarted := make(chan struct{})
	releaseOnClose := make(chan struct{})
	var releaseOnce sync.Once
	release := func() { releaseOnce.Do(func() { close(releaseOnClose) }) }
	defer release()
	s := dtls.NewServer(options.WithContext(ctx), options.WithOnNewConn(func(cc *client.Conn) {
		cc.AddOnClose(func() {
			close(onCloseStarted)
			<-releaseOnClose
		})
	}))
	served := make(chan error, 1)
	go func() { served <- s.Serve(l) }()

	cc, err := dtls.Dial(l.Addr().String(), newPSKConfig())
	require.NoError(t, err)
	defer func() { _ = cc.Close() }()
	pingCtx, pingCancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer pingCancel()
	require.NoError(t, cc.Ping(pingCtx))

	cancel()
	select {
	case <-onCloseStarted:
	case <-time.After(5 * time.Second):
		t.Fatal("the server connection was not closed")
	}
	// Serve returns once the connections it accepted have finished, which
	// includes their OnClose callbacks.
	select {
	case err := <-served:
		t.Fatalf("Serve returned (%v) before the OnClose callback finished", err)
	case <-time.After(50 * time.Millisecond):
	}
	release()
	waitServe(t, served)
	select {
	case <-cc.Done():
	case <-time.After(5 * time.Second):
		t.Fatal("the client did not see its connection closed")
	}
}
