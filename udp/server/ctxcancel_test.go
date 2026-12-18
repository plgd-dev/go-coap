package server

import (
	"context"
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

// signalReads makes s report, on the returned channel, each time its read loop
// reads the listener. The read waits in the socket for a datagram, and the
// context check that precedes it cannot see a cancellation that comes later,
// so from then on only closing the listener ends it.
func signalReads(s *Server) <-chan struct{} {
	reads := make(chan struct{}, 16)
	s.beforeRead = func() {
		select {
		case reads <- struct{}{}:
		default:
		}
	}
	return reads
}

// waitRead waits until the read loop of the server reads the listener once
// more and that read waits in the socket for a datagram. A goroutine waiting
// in the socket has passed the context check that precedes the read, so from
// then on only closing the listener ends the read: a cancellation before that
// check would end the read without closing the listener and could let the
// test pass without the fix.
func waitRead(t *testing.T, reads <-chan struct{}) {
	t.Helper()
	select {
	case <-reads:
	case <-time.After(5 * time.Second):
		t.Fatal("Serve did not read the listener")
	}
	require.Eventually(t, readWaitsInSocket, 5*time.Second, time.Millisecond,
		"the read loop did not wait in the socket read")
}

var (
	stacksMu sync.Mutex
	// stacks is reused by readWaitsInSocket, which polls every millisecond.
	stacks = make([]byte, 64<<10)
)

// readWaitsInSocket reports whether the read loop of a server waits in a UDP
// socket read. A client connection's reads do not count. Each test in the
// package stops its own server, so the test's server is the only one.
func readWaitsInSocket() bool {
	stacksMu.Lock()
	defer stacksMu.Unlock()
	n := runtime.Stack(stacks, true)
	for n == len(stacks) {
		// The stacks were cut short: grow the buffer and take them again.
		stacks = make([]byte, 2*len(stacks))
		n = runtime.Stack(stacks, true)
	}
	for _, g := range strings.Split(string(stacks[:n]), "\n\n") {
		header, _, _ := strings.Cut(g, "\n")
		if strings.Contains(header, "[IO wait") && strings.Contains(g, "(*Server).readIncomingDatagram") {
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
	reads := signalReads(s)
	served := make(chan error, 1)
	go func() { served <- s.Serve(l) }()
	// Serve has taken the listener, so the cancellation cannot make it return
	// ErrServerClosed, and its read loop waits in the socket read.
	waitRead(t, reads)

	cancel()
	waitServeAfterCancel(t, served)
	_, _, err = l.ReadWithContext(context.Background(), make([]byte, 16))
	require.ErrorIs(t, err, coapNet.ErrConnectionIsClosed)
	rebound, err := net.ListenPacket("udp4", addr)
	require.NoError(t, err)
	require.NoError(t, rebound.Close())
}

// Cancelling the server context closes the connections the server serves, and
// Serve returns only once their OnClose callbacks have finished. The
// connections were closed on cancellation already before Serve watched the
// context; the test fails without that only because Serve stays in the read.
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
	reads := signalReads(s)
	served := make(chan error, 1)
	go func() { served <- s.Serve(l) }()
	waitRead(t, reads)

	peer, err := net.Dial("udp4", l.LocalAddr().String())
	require.NoError(t, err)
	defer func() { _ = peer.Close() }()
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
	// The read loop has handled the request and waits in the next read.
	waitRead(t, reads)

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
