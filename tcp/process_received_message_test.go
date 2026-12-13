package tcp

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/plgd-dev/go-coap/v3/message"
	"github.com/plgd-dev/go-coap/v3/message/codes"
	"github.com/plgd-dev/go-coap/v3/message/pool"
	coapNet "github.com/plgd-dev/go-coap/v3/net"
	"github.com/plgd-dev/go-coap/v3/net/responsewriter"
	"github.com/plgd-dev/go-coap/v3/options"
	"github.com/plgd-dev/go-coap/v3/options/config"
	"github.com/plgd-dev/go-coap/v3/tcp/client"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// processedCodes records the codes of the messages a processor sees.
type processedCodes struct {
	mu    sync.Mutex
	codes []codes.Code
}

func (p *processedCodes) add(code codes.Code) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.codes = append(p.codes, code)
}

func (p *processedCodes) get() []codes.Code {
	p.mu.Lock()
	defer p.mu.Unlock()
	return append([]codes.Code(nil), p.codes...)
}

// startContentServer serves 2.05 Content for every request until the test
// ends and returns its address.
func startContentServer(t *testing.T) string {
	t.Helper()
	listener, err := coapNet.NewTCPListener("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	server := NewServer(options.WithHandlerFunc(func(w *responsewriter.ResponseWriter[*client.Conn], _ *pool.Message) {
		assert.NoError(t, w.SetResponse(codes.Content, message.TextPlain, nil))
	}))
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		assert.NoError(t, server.Serve(listener))
	}()
	t.Cleanup(func() {
		server.Stop()
		wg.Wait()
		_ = listener.Close()
	})
	return listener.Addr().String()
}

// The processor set on a dialed TCP client sees the response matched to a
// request, also when it hands the message to another goroutine; signals of
// the transport, such as the CSM of the server, bypass it.
func TestProcessReceivedMessageFuncRunsOnTCPClient(t *testing.T) {
	addr := startContentServer(t)
	for _, test := range []struct {
		name    string
		handOff bool
	}{
		{name: "inline"},
		{name: "handed off to a goroutine", handOff: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			var processed processedCodes
			cc, err := Dial(addr, options.WithProcessReceivedMessageFunc(func(req *pool.Message, cc *client.Conn, handler config.HandlerFunc[*client.Conn]) {
				processed.add(req.Code())
				if test.handOff {
					go cc.ProcessReceivedMessageWithHandler(req, handler)
					return
				}
				cc.ProcessReceivedMessageWithHandler(req, handler)
			}))
			require.NoError(t, err)
			defer func() { require.NoError(t, cc.Close()) }()

			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			response, err := cc.Get(ctx, "/resource")
			require.NoError(t, err)
			defer cc.ReleaseMessage(response)
			require.Equal(t, codes.Content, response.Code())
			require.Equal(t, []codes.Code{codes.Content}, processed.get())
		})
	}
}

// A processor that drops every message, as an application limit may, does
// not see the Pong of a Ping over a live session, so the Ping completes.
func TestPingCompletesWithDropAllProcessorOnTCPClient(t *testing.T) {
	addr := startContentServer(t)
	var processed processedCodes
	cc, err := Dial(addr, options.WithProcessReceivedMessageFunc(func(req *pool.Message, cc *client.Conn, _ config.HandlerFunc[*client.Conn]) {
		processed.add(req.Code())
		cc.ReleaseMessage(req)
	}))
	require.NoError(t, err)
	defer func() { require.NoError(t, cc.Close()) }()

	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	require.NoError(t, cc.Ping(ctx))

	pong := make(chan struct{})
	cancelPing, err := cc.AsyncPing(func() { close(pong) })
	require.NoError(t, err)
	defer cancelPing()
	select {
	case <-pong:
	case <-ctx.Done():
		t.Fatal("the Pong of AsyncPing was not received")
	}
	require.Empty(t, processed.get(), "a signal went through the processor")
}
