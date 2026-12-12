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
	go func() {
		for {
			c, errA := l.Accept()
			if errA != nil {
				return
			}
			mu.Lock()
			accepted = append(accepted, c) // never read
			mu.Unlock()
		}
	}()
	defer func() {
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
	finished := make(chan struct{})
	go func() {
		defer close(finished)
		for range 64 {
			ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
			_, _ = cc.Post(ctx, "/a", message.TextPlain, bytes.NewReader(payload))
			cancel()
			select {
			case <-cc.Done():
				return
			default:
			}
		}
	}()
	select {
	case <-finished:
	case <-time.After(30 * time.Second):
		t.Fatal("a request to a peer that stopped reading did not return")
	}
	select {
	case <-cc.Done():
	case <-time.After(5 * time.Second):
		t.Fatal("the connection to a peer that stopped reading was not closed")
	}
}
