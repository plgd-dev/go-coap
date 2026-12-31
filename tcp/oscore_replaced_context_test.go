package tcp_test

import (
	"context"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/plgd-dev/go-coap/v3/message"
	"github.com/plgd-dev/go-coap/v3/message/codes"
	"github.com/plgd-dev/go-coap/v3/message/pool"
	coapNet "github.com/plgd-dev/go-coap/v3/net"
	"github.com/plgd-dev/go-coap/v3/net/blockwise"
	"github.com/plgd-dev/go-coap/v3/net/oscore"
	"github.com/plgd-dev/go-coap/v3/net/responsewriter"
	"github.com/plgd-dev/go-coap/v3/options"
	"github.com/plgd-dev/go-coap/v3/options/config"
	"github.com/plgd-dev/go-coap/v3/tcp"
	"github.com/plgd-dev/go-coap/v3/tcp/client"
	"github.com/plgd-dev/go-coap/v3/tcp/server"
	"github.com/stretchr/testify/require"
)

// serveOSCOREOnly starts a server that accepts only protected requests, unless
// opts bring an OSCORE processor of their own. It returns the server address.
func serveOSCOREOnly(t *testing.T, opts ...server.Option) string {
	t.Helper()
	listener, err := coapNet.NewTCPListener("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	s := tcp.NewServer(append([]server.Option{options.WithOSCORE(newTCPOSCOREProcessor(t, "server", "client", false))}, opts...)...)
	serverDone := make(chan error, 1)
	go func() { serverDone <- s.Serve(listener) }()
	t.Cleanup(func() {
		s.Stop()
		require.NoError(t, <-serverDone)
	})
	return listener.Addr().String()
}

// dialOSCOREOnly returns a client that takes a 2.05 only when it is protected.
func dialOSCOREOnly(t *testing.T, addr, senderID string, opts ...tcp.Option) *client.Conn {
	t.Helper()
	cc, err := tcp.Dial(addr, append([]tcp.Option{options.WithOSCORE(newTCPOSCOREProcessor(t, senderID, "server", false))}, opts...)...)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, cc.Close()) })
	return cc
}

// rebuildMessage builds a message of cc from the fields of msg, one by one.
func rebuildMessage(cc *client.Conn, msg *pool.Message) *pool.Message {
	rebuilt := cc.AcquireMessage(cc.Context())
	rebuilt.SetCode(msg.Code())
	rebuilt.SetToken(msg.Token())
	rebuilt.ResetOptionsTo(msg.Options())
	rebuilt.SetBody(msg.Body())
	return rebuilt
}

func announceBlockwise(cc *client.Conn) error {
	csm := cc.AcquireMessage(cc.Context())
	defer cc.ReleaseMessage(csm)
	csm.SetCode(codes.CSM)
	csm.SetOptionBytes(message.TCPBlockWiseTransfer, nil)
	return cc.WriteMessage(csm)
}

func respondOK(t *testing.T) client.HandlerFunc {
	return func(w *responsewriter.ResponseWriter[*client.Conn], req *pool.Message) {
		if info, ok := oscore.RequestInfoFromContext(req.Context()); !ok || !info.Protected {
			t.Error("the handler did not get the OSCORE request metadata")
		}
		if err := w.SetResponse(codes.Content, message.TextPlain, strings.NewReader("ok")); err != nil {
			t.Errorf("set response: %v", err)
		}
	}
}

// A protected request gets a protected response, and an unprotected error does
// not lose its mark.
func TestOSCORETCPProcessorReplacingContextKeepsOSCOREValues(t *testing.T) {
	for name, processor := range map[string]config.ProcessReceivedMessageFunc[*client.Conn]{
		"replaced": func(req *pool.Message, cc *client.Conn, handler config.HandlerFunc[*client.Conn]) {
			req.SetContext(cc.Context())
			cc.ProcessReceivedMessageWithHandler(req, client.HandlerFunc(handler))
		},
		"cloned": func(req *pool.Message, cc *client.Conn, handler config.HandlerFunc[*client.Conn]) {
			clone := cc.AcquireMessage(cc.Context())
			err := req.Clone(clone)
			cc.ReleaseMessage(req)
			if err == nil {
				cc.ProcessReceivedMessageWithHandler(clone, client.HandlerFunc(handler))
			}
		},
		"replaced in wrapped handler": func(req *pool.Message, cc *client.Conn, handler config.HandlerFunc[*client.Conn]) {
			cc.ProcessReceivedMessageWithHandler(req, func(w *responsewriter.ResponseWriter[*client.Conn], r *pool.Message) {
				r.SetContext(cc.Context())
				handler(w, r)
			})
		},
	} {
		t.Run(name, func(t *testing.T) {
			addr := serveOSCOREOnly(t,
				options.WithOSCOREErrorResponses(),
				options.WithErrors(func(error) {}),
				options.WithProcessReceivedMessageFunc(processor),
				options.WithHandlerFunc(respondOK(t)))
			assertTCPGetResponse(t, dialOSCOREOnly(t, addr, "client"))

			unknown := dialOSCOREOnly(t, addr, "unknown", options.WithProcessReceivedMessageFunc(processor))
			ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
			defer cancel()
			response, err := unknown.Get(ctx, "/oscore")
			require.NoError(t, err)
			defer unknown.ReleaseMessage(response)
			require.Equal(t, codes.Unauthorized, response.Code())
			require.True(t, oscore.IsUnprotectedError(response.Context()))
		})
	}
}

func TestOSCORETCPReassembledRequestDispatchedAgainKeepsResponseProtected(t *testing.T) {
	blockwiseOn := options.WithBlockwise(true, blockwise.SZX64, 5*time.Second)
	var blocks atomic.Int32
	addr := serveOSCOREOnly(t, blockwiseOn,
		options.WithRequestMonitor(func(_ *client.Conn, req *pool.Message) (bool, error) {
			if req.HasOption(message.Block1) {
				blocks.Add(1)
			}
			return false, nil
		}),
		options.WithHandlerFunc(func(w *responsewriter.ResponseWriter[*client.Conn], req *pool.Message) {
			if err := announceBlockwise(w.Conn()); err != nil {
				t.Errorf("write CSM: %v", err)
			}
			req.Hijack()
			req.SetContext(w.Conn().Context())
			w.Conn().ProcessReceivedMessageWithHandler(req, respondOK(t))
		}))
	cc := dialOSCOREOnly(t, addr, "client", blockwiseOn)
	require.NoError(t, announceBlockwise(cc))
	// The server sends its CSM ahead of the response.
	assertTCPGetResponse(t, cc)

	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	response, err := cc.Post(ctx, "/oscore", message.TextPlain, strings.NewReader(strings.Repeat("large", 40)))
	require.NoError(t, err)
	defer cc.ReleaseMessage(response)
	require.Equal(t, codes.Content, response.Code())
	require.Greater(t, blocks.Load(), int32(1))
}

// A request that a processor builds itself does not tell that the received one
// was protected. A connection that accepts only protected requests drops it.
func TestOSCORETCPRebuiltRequestIsDropped(t *testing.T) {
	serverErrors := make(chan error, 4)
	var handled atomic.Bool
	addr := serveOSCOREOnly(t,
		options.WithErrors(func(err error) { serverErrors <- err }),
		options.WithProcessReceivedMessageFunc(func(req *pool.Message, cc *client.Conn, handler config.HandlerFunc[*client.Conn]) {
			cc.ProcessReceivedMessageWithHandler(rebuildMessage(cc, req), client.HandlerFunc(handler))
			cc.ReleaseMessage(req)
		}),
		options.WithHandlerFunc(func(*responsewriter.ResponseWriter[*client.Conn], *pool.Message) { handled.Store(true) }))
	cc := dialOSCOREOnly(t, addr, "client")
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() {
		_, err := cc.Get(ctx, "/oscore")
		done <- err
	}()
	select {
	case err := <-serverErrors:
		require.ErrorIs(t, err, oscore.ErrOSCORERequired)
	case <-time.After(5 * time.Second):
		t.Fatal("the dropped request was not reported")
	}
	cancel()
	require.ErrorIs(t, <-done, context.Canceled)
	require.False(t, handled.Load())
}
