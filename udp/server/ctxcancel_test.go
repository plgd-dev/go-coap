package server

import (
	"context"
	"fmt"
	"net"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/plgd-dev/go-coap/v3/message"
	"github.com/plgd-dev/go-coap/v3/message/codes"
	"github.com/plgd-dev/go-coap/v3/message/pool"
	coapNet "github.com/plgd-dev/go-coap/v3/net"
	"github.com/plgd-dev/go-coap/v3/udp/client"
	"github.com/plgd-dev/go-coap/v3/udp/coder"
	"github.com/stretchr/testify/require"
)

// readBlocked reports whether the read loop of s waits in the socket read, as
// its goroutine's stack shows. The context check that precedes the read cannot
// see a cancellation that comes later, so only a closed listener wakes it.
func readBlocked(s *Server) bool {
	buf := make([]byte, 1<<20)
	buf = buf[:runtime.Stack(buf, true)]
	frame := fmt.Sprintf("(*Server).readIncomingDatagram(%p", s)
	for _, g := range strings.Split(string(buf), "\n\n") {
		// pollDesc.wait is on the stack of a blocked socket read on every
		// platform; waitRead, which calls it, is not used on Windows.
		if strings.Contains(g, frame) && strings.Contains(g, "internal/poll.(*pollDesc).wait(") {
			return true
		}
	}
	return false
}

func waitServeAfterCancel(t *testing.T, served <-chan error) {
	t.Helper()
	select {
	case err := <-served:
		require.NoError(t, err)
	case <-time.After(5 * time.Second):
		t.Fatal("Serve did not return after its context was cancelled")
	}
}

// Cancelling the server context, with no peer, stops a running Serve and
// closes its listener, so that its port can be bound again.
func TestServerStopsWhenContextIsCancelled(t *testing.T) {
	l, err := coapNet.NewListenUDP("udp4", "127.0.0.1:0")
	require.NoError(t, err)
	defer func() { _ = l.Close() }()
	addr := l.LocalAddr().String()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	s := New(configOption(func(cfg *Config) { cfg.Ctx = ctx }))
	served := make(chan error, 1)
	go func() { served <- s.Serve(l) }()
	// Serve has taken the listener, so the cancellation cannot make it return
	// ErrServerClosed, and its read loop waits in the socket read.
	<-s.serverStartedChan
	require.Eventually(t, func() bool { return readBlocked(s) }, 5*time.Second, time.Millisecond)

	cancel()
	waitServeAfterCancel(t, served)
	_, _, err = l.ReadWithContext(context.Background(), make([]byte, 16))
	require.ErrorIs(t, err, coapNet.ErrConnectionIsClosed)
	rebound, err := net.ListenPacket("udp4", addr)
	require.NoError(t, err)
	require.NoError(t, rebound.Close())
}

// Cancelling the server context closes the connections the server serves, and
// Serve returns only once their OnClose callbacks have finished.
func TestServerClosesConnectionsWhenContextIsCancelled(t *testing.T) {
	l, err := coapNet.NewListenUDP("udp4", "127.0.0.1:0")
	require.NoError(t, err)
	defer func() { _ = l.Close() }()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	onCloseStarted := make(chan struct{})
	releaseOnClose := make(chan struct{})
	var releaseOnce sync.Once
	release := func() { releaseOnce.Do(func() { close(releaseOnClose) }) }
	defer release()
	created := make(chan struct{})
	s := New(configOption(func(cfg *Config) {
		cfg.Ctx = ctx
		cfg.OnNewConn = func(cc *client.Conn) {
			cc.AddOnClose(func() {
				close(onCloseStarted)
				<-releaseOnClose
			})
			close(created)
		}
	}))
	served := make(chan error, 1)
	go func() { served <- s.Serve(l) }()
	<-s.serverStartedChan

	peer, err := net.Dial("udp4", l.LocalAddr().String())
	require.NoError(t, err)
	defer peer.Close()
	// A request, unlike a ping, makes the server create a connection.
	get := pool.NewMessage(context.Background())
	get.SetType(message.NonConfirmable)
	get.SetCode(codes.GET)
	get.SetMessageID(1)
	data, err := get.MarshalWithEncoder(coder.DefaultCoder)
	require.NoError(t, err)
	_, err = peer.Write(data)
	require.NoError(t, err)
	select {
	case <-created:
	case <-time.After(5 * time.Second):
		t.Fatal("the server did not create a connection")
	}
	require.Eventually(t, func() bool { return readBlocked(s) }, 5*time.Second, time.Millisecond)

	cancel()
	select {
	case <-onCloseStarted:
	case <-time.After(5 * time.Second):
		t.Fatal("the server connection was not closed")
	}
	select {
	case err := <-served:
		t.Fatalf("Serve returned (%v) before the OnClose callback finished", err)
	case <-time.After(50 * time.Millisecond):
	}
	release()
	waitServeAfterCancel(t, served)
}
