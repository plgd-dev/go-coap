package tcp

import (
	"bytes"
	"context"
	"net"
	"sync"
	"testing"
	"time"

	"github.com/plgd-dev/go-coap/v3/internal/writecontext"
	"github.com/plgd-dev/go-coap/v3/message"
	"github.com/plgd-dev/go-coap/v3/options"
	"github.com/stretchr/testify/require"
)

// A default client has no write timeout. When a peer stops reading, a request
// whose exchange ends mid-frame must not hold the connection forever: the
// frame completion timeout closes it, so every later request fails fast.
func TestClientPeerStopsReadingClosesConnection(t *testing.T) {
	defer writecontext.SetFrameCompletionTimeout(writecontext.SetFrameCompletionTimeout(200 * time.Millisecond))
	l, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	defer l.Close()
	var accepted []net.Conn
	var mu sync.Mutex
	var acceptWg sync.WaitGroup
	acceptWg.Go(func() {
		for {
			c, errA := l.Accept()
			if errA != nil {
				return
			}
			mu.Lock()
			accepted = append(accepted, c) // never read
			mu.Unlock()
		}
	})
	defer func() {
		// The accept loop ends before the sockets it accepted are closed.
		_ = l.Close()
		acceptWg.Wait()
		mu.Lock()
		defer mu.Unlock()
		for _, c := range accepted {
			_ = c.Close()
		}
	}()

	cc, err := Dial(l.Addr().String(), options.WithBlockwise(false, 0, 0), options.WithMaxMessageSize(1024*1024))
	require.NoError(t, err)
	defer func() { _ = cc.Close() }()
	payload := bytes.Repeat([]byte{'x'}, 512*1024)
	// Post until the connection closes: how many Posts fit in the socket
	// buffers before the peer's window is full depends on the system.
	deadline := time.Now().Add(30 * time.Second)
	for {
		select {
		case <-cc.Done():
			return
		default:
		}
		require.True(t, time.Now().Before(deadline), "the connection to a peer that stopped reading was not closed")
		posted := make(chan struct{})
		go func() {
			defer close(posted)
			ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
			defer cancel()
			_, _ = cc.Post(ctx, "/a", message.TextPlain, bytes.NewReader(payload))
		}()
		select {
		case <-posted:
		case <-time.After(10 * time.Second):
			t.Fatal("a request to a peer that stopped reading did not return")
		}
	}
}
