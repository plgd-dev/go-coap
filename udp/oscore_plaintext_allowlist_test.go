package udp_test

import (
	"bytes"
	"context"
	"fmt"
	"io"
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
	"github.com/plgd-dev/go-coap/v3/udp"
	"github.com/plgd-dev/go-coap/v3/udp/client"
	udpServer "github.com/plgd-dev/go-coap/v3/udp/server"
	"github.com/stretchr/testify/require"
)

// TestOSCOREUDPPlaintextAllowlist sends an EDHOC message_1 without OSCORE
// between endpoints that hold a context and require OSCORE for everything
// else.
func TestOSCOREUDPPlaintextAllowlist(t *testing.T) {
	t.Run("blockwise", func(t *testing.T) { testOSCOREUDPPlaintextAllowlist(t, false) })
	t.Run("outer blockwise", func(t *testing.T) { testOSCOREUDPPlaintextAllowlist(t, true) })
}

func testOSCOREUDPPlaintextAllowlist(t *testing.T, outerBlockwise bool) {
	clientContext, serverContext := newUDPOSCOREContextPair(t, "client", "server")
	newProcessor := func(securityContext *oscore.Context) *oscore.Processor {
		processor, err := oscore.NewProcessor(oscore.ProcessorConfig{
			Contexts:           []*oscore.Context{securityContext},
			PlaintextAllowlist: oscore.IsWellKnownEDHOC,
		})
		require.NoError(t, err)
		return processor
	}
	listener, err := coapNet.NewListenUDP("udp", "127.0.0.1:0")
	require.NoError(t, err)
	serverOptions := []udpServer.Option{options.WithOSCORE(newProcessor(serverContext))}
	clientOptions := []udp.Option{options.WithOSCORE(newProcessor(clientContext))}
	if outerBlockwise {
		serverOptions = append(serverOptions, options.WithOSCOREOuterBlockwise())
		clientOptions = append(clientOptions, options.WithOSCOREOuterBlockwise())
	}
	server := udp.NewServer(append(serverOptions,
		options.WithHandlerFunc(func(w *responsewriter.ResponseWriter[*client.Conn], r *pool.Message) {
			info, _ := oscore.RequestInfoFromContext(r.Context())
			body, _ := r.ReadBody()
			reply := []byte("protected")
			if !info.Protected {
				reply = append([]byte("plaintext:"), body...)
			}
			if setErr := w.SetResponse(codes.Changed, message.AppOctets, bytes.NewReader(reply)); setErr != nil {
				t.Errorf("set response: %v", setErr)
			}
		}),
	)...)
	serverDone := make(chan error, 1)
	go func() { serverDone <- server.Serve(listener) }()
	t.Cleanup(func() {
		server.Stop()
		select {
		case serverErr := <-serverDone:
			require.NoError(t, serverErr)
		case <-time.After(5 * time.Second):
			require.Fail(t, "UDP server did not stop")
		}
	})
	cc, err := udp.Dial(listener.LocalAddr().String(), clientOptions...)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, cc.Close()) })

	for _, test := range []struct {
		path string
		want string
	}{
		{path: "/.well-known/edhoc", want: "plaintext:message_1"},
		{path: "/resource", want: "protected"},
	} {
		t.Run(test.path, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
			defer cancel()
			resp, err := cc.Post(ctx, test.path, message.AppCBOR, bytes.NewReader([]byte("message_1")))
			require.NoError(t, err)
			require.Equal(t, codes.Changed, resp.Code())
			body, err := io.ReadAll(resp.Body())
			require.NoError(t, err)
			require.Equal(t, test.want, string(body))
		})
	}

	t.Run("reused message", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		request, err := cc.NewPostRequest(ctx, "/.well-known/edhoc", message.AppCBOR, bytes.NewReader([]byte("message_1")))
		require.NoError(t, err)
		defer cc.ReleaseMessage(request)
		resp, err := cc.Do(request)
		require.NoError(t, err)
		cc.ReleaseMessage(resp)
		require.NoError(t, request.SetPath("/resource"))
		request.SetBody(bytes.NewReader([]byte("reused")))
		token, err := message.GetToken()
		require.NoError(t, err)
		request.SetToken(token)
		request.SetMessageID(cc.GetMessageID())
		resp, err = cc.Do(request)
		require.NoError(t, err)
		defer cc.ReleaseMessage(resp)
		body, err := io.ReadAll(resp.Body())
		require.NoError(t, err)
		require.Equal(t, "protected", string(body))
	})
}

// TestOSCOREUDPPlaintextAllowlistSeparateResponse answers a plaintext request
// that the allowlist accepted after its handler returned: the response is sent
// only with the context of the request.
func TestOSCOREUDPPlaintextAllowlistSeparateResponse(t *testing.T) {
	newProcessor := func(securityContext *oscore.Context) *oscore.Processor {
		processor, err := oscore.NewProcessor(oscore.ProcessorConfig{
			Contexts:           []*oscore.Context{securityContext},
			PlaintextAllowlist: oscore.IsWellKnownEDHOC,
		})
		require.NoError(t, err)
		return processor
	}
	clientContext, serverContext := newUDPOSCOREContextPair(t, "client", "server")
	listener, err := coapNet.NewListenUDP("udp", "127.0.0.1:0")
	require.NoError(t, err)
	written := make(chan error, 2)
	server := udp.NewServer(
		options.WithOSCORE(newProcessor(serverContext)),
		options.WithHandlerFunc(func(w *responsewriter.ResponseWriter[*client.Conn], r *pool.Message) {
			cc, token := w.Conn(), append(message.Token(nil), r.Token()...)
			ctx := context.WithoutCancel(r.Context())
			go func() {
				time.Sleep(20 * time.Millisecond)
				for _, ctx := range []context.Context{cc.Context(), ctx} {
					resp := cc.AcquireMessage(ctx)
					resp.SetCode(codes.Changed)
					resp.SetToken(token)
					resp.SetBody(bytes.NewReader([]byte("separate")))
					written <- cc.WriteMessage(resp)
					cc.ReleaseMessage(resp)
				}
			}()
		}),
	)
	serverDone := make(chan error, 1)
	go func() { serverDone <- server.Serve(listener) }()
	t.Cleanup(func() {
		server.Stop()
		require.NoError(t, <-serverDone)
	})
	cc, err := udp.Dial(listener.LocalAddr().String(), options.WithOSCORE(newProcessor(clientContext)))
	require.NoError(t, err)
	defer func() { require.NoError(t, cc.Close()) }()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	resp, err := cc.Post(ctx, "/.well-known/edhoc", message.AppOctets, bytes.NewReader([]byte("message_1")))
	require.ErrorIs(t, <-written, oscore.ErrOSCORERequired)
	require.NoError(t, <-written)
	require.NoError(t, err)
	defer cc.ReleaseMessage(resp)
	body, err := resp.ReadBody()
	require.NoError(t, err)
	require.Equal(t, "separate", string(body))
}

// TestOSCOREUDPPlaintextAllowlistSplitFETCHObserve registers an observation in
// plaintext with a FETCH body in several Q-Block1 payloads: the response, also
// one in several blocks, and a notification with the context of the
// registration are sent.
func TestOSCOREUDPPlaintextAllowlistSplitFETCHObserve(t *testing.T) {
	for _, size := range []int{10, 1000} {
		t.Run(fmt.Sprintf("size=%d", size), func(t *testing.T) {
			newProcessor := func(securityContext *oscore.Context) *oscore.Processor {
				processor, err := oscore.NewProcessor(oscore.ProcessorConfig{
					Contexts: []*oscore.Context{securityContext},
					PlaintextAllowlist: func(request message.Message) bool {
						return request.Code == codes.FETCH
					},
				})
				require.NoError(t, err)
				return processor
			}
			clientContext, serverContext := newUDPOSCOREContextPair(t, "client", "server")
			listener, err := coapNet.NewListenUDP("udp", "127.0.0.1:0")
			require.NoError(t, err)
			written := make(chan error, 1)
			registered := make(chan struct{})
			server := udp.NewServer(
				options.WithQBlockwise(options.QBlockwiseOnly),
				options.WithBlockwise(true, blockwise.SZX128, 5*time.Second),
				options.WithOSCORE(newProcessor(serverContext)),
				options.WithHandlerFunc(func(w *responsewriter.ResponseWriter[*client.Conn], r *pool.Message) {
					observe, errObserve := r.Observe()
					if errSet := w.SetResponse(codes.Content, message.AppOctets, bytes.NewReader(make([]byte, size))); errSet != nil {
						t.Errorf("set response: %v", errSet)
					}
					if errObserve != nil || observe != 0 {
						return
					}
					w.Message().SetObserve(1)
					cc, token := w.Conn(), bytes.Clone(r.Token())
					ctx := context.WithoutCancel(r.Context())
					go func() {
						<-registered
						notification := cc.AcquireMessage(ctx)
						defer cc.ReleaseMessage(notification)
						notification.SetCode(codes.Content)
						notification.SetToken(token)
						notification.SetObserve(2)
						notification.SetBody(bytes.NewReader(make([]byte, size+1)))
						written <- cc.WriteMessage(notification)
					}()
				}),
			)
			serverDone := make(chan error, 1)
			go func() { serverDone <- server.Serve(listener) }()
			t.Cleanup(func() {
				server.Stop()
				require.NoError(t, <-serverDone)
			})
			cc, err := udp.Dial(listener.LocalAddr().String(),
				options.WithOSCORE(newProcessor(clientContext)),
				options.WithQBlockwise(options.QBlockwiseOnly),
				options.WithBlockwise(true, blockwise.SZX128, 5*time.Second))
			require.NoError(t, err)
			defer func() { require.NoError(t, cc.Close()) }()
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			req := cc.AcquireMessage(ctx)
			defer cc.ReleaseMessage(req)
			token, err := message.GetToken()
			require.NoError(t, err)
			req.SetType(message.Confirmable)
			req.SetCode(codes.FETCH)
			req.SetToken(token)
			require.NoError(t, req.SetPath("/plain"))
			req.SetObserve(0)
			req.SetContentFormat(message.AppOctets)
			req.SetBody(bytes.NewReader(make([]byte, 300)))
			sizes := make(chan int, 4)
			obs, err := cc.DoObserve(req, func(notification *pool.Message) {
				body, errRead := notification.ReadBody()
				if errRead != nil {
					t.Errorf("read notification: %v", errRead)
				}
				sizes <- len(body)
			})
			require.NoError(t, err)
			require.Equal(t, size, <-sizes)
			close(registered)
			require.NoError(t, <-written)
			select {
			case got := <-sizes:
				require.Equal(t, size+1, got)
			case <-ctx.Done():
				require.FailNow(t, "no notification")
			}
			require.NoError(t, obs.Cancel(ctx))
		})
	}
}
