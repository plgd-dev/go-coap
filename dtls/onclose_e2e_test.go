package dtls_test

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/plgd-dev/go-coap/v3/dtls"
	"github.com/plgd-dev/go-coap/v3/message/pool"
	coapNet "github.com/plgd-dev/go-coap/v3/net"
	"github.com/plgd-dev/go-coap/v3/net/responsewriter"
	"github.com/plgd-dev/go-coap/v3/options"
	"github.com/plgd-dev/go-coap/v3/udp/client"
	"github.com/stretchr/testify/require"
)

// When the peer disconnects while a handler runs, the OnClose callbacks of
// the connection run only after the handler has returned.
func TestOnCloseWaitsForActiveHandlerAfterPeerDisconnect(t *testing.T) {
	serverCfg, clientCfg, _, err := createDTLSConfig()
	require.NoError(t, err)
	listener, err := coapNet.NewDTLSListener("udp4", "127.0.0.1:0", serverCfg)
	require.NoError(t, err)
	defer listener.Close()

	handlerDone := make(chan (<-chan struct{}), 1)
	releaseHandler := make(chan struct{})
	var releaseOnce sync.Once
	release := func() { releaseOnce.Do(func() { close(releaseHandler) }) }
	onClose := make(chan struct{})
	server := dtls.NewServer(options.WithHandlerFunc(func(w *responsewriter.ResponseWriter[*client.Conn], _ *pool.Message) {
		w.Conn().AddOnClose(func() { close(onClose) })
		handlerDone <- w.Conn().Done()
		<-releaseHandler
	}))
	serverDone := make(chan error, 1)
	go func() { serverDone <- server.Serve(listener) }()
	defer func() {
		server.Stop()
		require.NoError(t, <-serverDone)
	}()
	defer release()

	cc, err := dtls.Dial(listener.Addr().String(), clientCfg)
	require.NoError(t, err)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() { _, _ = cc.Get(ctx, "/resource") }()
	var done <-chan struct{}
	select {
	case done = <-handlerDone:
	case <-time.After(5 * time.Second):
		t.Fatal("request handler did not start")
	}
	cancel()
	require.NoError(t, cc.Close())
	select {
	case <-cc.Done():
	case <-time.After(5 * time.Second):
		t.Fatal("the client connection did not signal its shutdown")
	}
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("connection shutdown did not start")
	}
	select {
	case <-onClose:
		t.Fatal("OnClose ran before the active handler finished")
	case <-time.After(50 * time.Millisecond):
	}

	release()
	select {
	case <-onClose:
	case <-time.After(5 * time.Second):
		t.Fatal("OnClose was not called after the handler finished")
	}
}
