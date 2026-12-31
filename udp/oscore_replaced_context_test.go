package udp_test

import (
	"context"
	"net"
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
	"github.com/plgd-dev/go-coap/v3/udp"
	"github.com/plgd-dev/go-coap/v3/udp/client"
	"github.com/plgd-dev/go-coap/v3/udp/coder"
	"github.com/plgd-dev/go-coap/v3/udp/server"
	"github.com/stretchr/testify/require"
)

// rebuildMessage builds a message of cc from the fields of msg, one by one.
func rebuildMessage(cc *client.Conn, msg *pool.Message) *pool.Message {
	rebuilt := cc.AcquireMessage(cc.Context())
	rebuilt.SetCode(msg.Code())
	rebuilt.SetType(msg.Type())
	rebuilt.SetMessageID(msg.MessageID())
	rebuilt.SetToken(msg.Token())
	rebuilt.ResetOptionsTo(msg.Options())
	rebuilt.SetBody(msg.Body())
	rebuilt.SetMatchedByMessageID(msg.MatchedByMessageID())
	return rebuilt
}

// contextReplacingProcessors dispatch a message with a context that does not
// descend from the context the message had when it was received.
var contextReplacingProcessors = map[string]config.ProcessReceivedMessageFunc[*client.Conn]{
	"default processor": nil,
	"replaced": func(req *pool.Message, cc *client.Conn, handler config.HandlerFunc[*client.Conn]) {
		req.SetContext(cc.Context())
		cc.ProcessReceivedMessageWithHandler(req, handler)
	},
	"replaced in wrapped handler": func(req *pool.Message, cc *client.Conn, handler config.HandlerFunc[*client.Conn]) {
		cc.ProcessReceivedMessageWithHandler(req, func(w *responsewriter.ResponseWriter[*client.Conn], r *pool.Message) {
			r.SetContext(cc.Context())
			handler(w, r)
		})
	},
	"cloned": func(req *pool.Message, cc *client.Conn, handler config.HandlerFunc[*client.Conn]) {
		clone := cc.AcquireMessage(cc.Context())
		err := req.Clone(clone)
		clone.SetMatchedByMessageID(req.MatchedByMessageID())
		cc.ReleaseMessage(req)
		if err == nil {
			cc.ProcessReceivedMessageWithHandler(clone, handler)
		}
	},
}

type oscoreBlockwiseMode struct {
	server []server.Option
	client []udp.Option
}

func oscoreBlockwiseModes() map[string]oscoreBlockwiseMode {
	blockwiseOn := options.WithBlockwise(true, blockwise.SZX64, 5*time.Second)
	return map[string]oscoreBlockwiseMode{
		"inner blockwise": {server: []server.Option{blockwiseOn}, client: []udp.Option{blockwiseOn}},
		"outer blockwise": {
			server: []server.Option{blockwiseOn, options.WithOSCOREOuterBlockwise()},
			client: []udp.Option{blockwiseOn, options.WithOSCOREOuterBlockwise()},
		},
		"Q-Block": {
			server: []server.Option{blockwiseOn, options.WithQBlockwise(options.QBlockwiseAuto)},
			client: []udp.Option{blockwiseOn, options.WithQBlockwise(options.QBlockwiseOnly)},
		},
	}
}

// serveOSCOREOnly starts a server that accepts only protected requests from
// the sender "client", unless opts bring an OSCORE processor of their own.
func serveOSCOREOnly(t *testing.T, opts ...server.Option) *coapNet.UDPConn {
	t.Helper()
	listener, err := coapNet.NewListenUDP("udp", "127.0.0.1:0")
	require.NoError(t, err)
	s := udp.NewServer(append([]server.Option{options.WithOSCORE(newUDPOSCOREProcessor(t, "server", "client", false))}, opts...)...)
	serverDone := make(chan error, 1)
	go func() { serverDone <- s.Serve(listener) }()
	t.Cleanup(func() {
		s.Stop()
		require.NoError(t, <-serverDone)
	})
	return listener
}

// dialOSCOREOnly returns a client that takes a 2.05 only when it is protected.
func dialOSCOREOnly(t *testing.T, listener *coapNet.UDPConn, opts ...udp.Option) *client.Conn {
	t.Helper()
	cc, err := udp.Dial(listener.LocalAddr().String(),
		append([]udp.Option{options.WithOSCORE(newUDPOSCOREProcessor(t, "client", "server", false))}, opts...)...)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, cc.Close()) })
	return cc
}

func requirePostResponse(t *testing.T, cc *client.Conn, payload, want string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	response, err := cc.Post(ctx, "/", message.TextPlain, strings.NewReader(payload))
	require.NoError(t, err)
	defer cc.ReleaseMessage(response)
	body, err := response.ReadBody()
	require.NoError(t, err)
	require.Equal(t, want, string(body))
}

func respondWith(t *testing.T, body string) client.HandlerFunc {
	return func(w *responsewriter.ResponseWriter[*client.Conn], req *pool.Message) {
		if !isOSCOREProtectedRequestFromClient(req) {
			t.Error("the handler did not get the OSCORE request metadata")
		}
		if err := w.SetResponse(codes.Content, message.TextPlain, strings.NewReader(body)); err != nil {
			t.Errorf("set response: %v", err)
		}
	}
}

func TestOSCOREUDPProcessorReplacingContextKeepsResponseProtected(t *testing.T) {
	for mode, test := range oscoreBlockwiseModes() {
		secret := strings.Repeat("secret", 40)
		if mode == "outer blockwise" {
			// The rest of a response in inner blocks is not requested in
			// outer ones.
			secret = "secret"
		}
		for name, processor := range contextReplacingProcessors {
			t.Run(mode+"/"+name, func(t *testing.T) {
				listener := serveOSCOREOnly(t, append([]server.Option{
					options.WithOSCORE(newUDPOSCOREProcessor(t, "server", "client", true)),
					options.WithProcessReceivedMessageFunc(processor),
					options.WithHandlerFunc(respondWith(t, secret)),
				}, test.server...)...)
				cc := dialOSCOREOnly(t, listener,
					append([]udp.Option{options.WithProcessReceivedMessageFunc(processor)}, test.client...)...)
				requirePostResponse(t, cc, "small", secret)
				requirePostResponse(t, cc, strings.Repeat("large", 40), secret)
			})
		}
	}
}

// By the time a request reaches the handler, it may have been reassembled,
// copied or unprotected, all of which happens after the processor has run.
func TestOSCOREUDPHandlerReplacingContextKeepsResponseProtected(t *testing.T) {
	respond := respondWith(t, "secret")
	respondSeparately := func(w *responsewriter.ResponseWriter[*client.Conn], req *pool.Message) {
		respond(w, req)
		w.Message().SetType(message.Confirmable)
		w.Message().SetMessageID(w.Conn().GetMessageID())
	}
	for name, handler := range map[string]client.HandlerFunc{
		"replaced": func(w *responsewriter.ResponseWriter[*client.Conn], req *pool.Message) {
			respond(w, req)
			req.SetContext(w.Conn().Context())
		},
		"released": func(w *responsewriter.ResponseWriter[*client.Conn], req *pool.Message) {
			respond(w, req)
			req.Hijack()
			w.Conn().ReleaseMessage(req)
		},
		"dispatched again": func(w *responsewriter.ResponseWriter[*client.Conn], req *pool.Message) {
			req.Hijack()
			req.SetContext(w.Conn().Context())
			w.Conn().ProcessReceivedMessageWithHandler(req, respondSeparately)
		},
		"clone dispatched": func(w *responsewriter.ResponseWriter[*client.Conn], req *pool.Message) {
			clone := w.Conn().AcquireMessage(w.Conn().Context())
			if err := req.Clone(clone); err != nil {
				t.Errorf("clone request: %v", err)
			}
			w.Conn().ProcessReceivedMessageWithHandler(clone, respondSeparately)
		},
	} {
		for mode, test := range oscoreBlockwiseModes() {
			t.Run(mode+"/"+name, func(t *testing.T) {
				listener := serveOSCOREOnly(t,
					append([]server.Option{options.WithHandlerFunc(handler)}, test.server...)...)
				cc := dialOSCOREOnly(t, listener, test.client...)
				requirePostResponse(t, cc, "small", "secret")
				requirePostResponse(t, cc, strings.Repeat("large", 40), "secret")
			})
		}
	}
}

// With outer blocks, the handler that a processor wraps gets the context of a
// block, before OSCORE verified the request. A handler that puts it back, e.g.
// to answer later, still gets a protected response.
func TestOSCOREUDPContextOfBlockKeepsResponseProtected(t *testing.T) {
	type keptContext struct{}
	keep := func(req *pool.Message, cc *client.Conn, handler config.HandlerFunc[*client.Conn]) {
		cc.ProcessReceivedMessageWithHandler(req, func(w *responsewriter.ResponseWriter[*client.Conn], r *pool.Message) {
			r.SetContext(context.WithValue(r.Context(), keptContext{}, r.Context()))
			handler(w, r)
		})
	}
	for mode, test := range oscoreBlockwiseModes() {
		t.Run(mode, func(t *testing.T) {
			listener := serveOSCOREOnly(t, append([]server.Option{
				options.WithOSCORE(newUDPOSCOREProcessor(t, "server", "client", true)),
				options.WithProcessReceivedMessageFunc(keep),
				options.WithHandlerFunc(func(w *responsewriter.ResponseWriter[*client.Conn], req *pool.Message) {
					kept, ok := req.Context().Value(keptContext{}).(context.Context)
					if !ok {
						return // not a request of the client
					}
					req.Hijack()
					req.SetContext(kept)
					w.Conn().ProcessReceivedMessageWithHandler(req, func(w *responsewriter.ResponseWriter[*client.Conn], req *pool.Message) {
						respondWith(t, "secret")(w, req)
						w.Message().SetType(message.Confirmable)
						w.Message().SetMessageID(w.Conn().GetMessageID())
					})
				}),
			}, test.server...)...)
			cc := dialOSCOREOnly(t, listener, test.client...)
			requirePostResponse(t, cc, "small", "secret")
			requirePostResponse(t, cc, strings.Repeat("large", 40), "secret")
		})
	}
}

// A request that a processor builds itself does not tell that the received one
// was protected. A connection that accepts only protected requests drops it.
func TestOSCOREUDPRebuiltRequestIsDropped(t *testing.T) {
	serverErrors := make(chan error, 4)
	var handled atomic.Bool
	listener := serveOSCOREOnly(t,
		options.WithErrors(func(err error) { serverErrors <- err }),
		options.WithProcessReceivedMessageFunc(func(req *pool.Message, cc *client.Conn, handler config.HandlerFunc[*client.Conn]) {
			cc.ProcessReceivedMessageWithHandler(rebuildMessage(cc, req), handler)
			cc.ReleaseMessage(req)
		}),
		options.WithHandlerFunc(func(*responsewriter.ResponseWriter[*client.Conn], *pool.Message) { handled.Store(true) }))
	cc := dialOSCOREOnly(t, listener)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() {
		_, err := cc.Get(ctx, "/")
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

// A message in outer blocks is verified only after block-wise transfer, also
// when it is a single block that needs no reassembly.
func TestOSCOREUDPSingleOuterBlockKeepsResponseProtected(t *testing.T) {
	block, err := blockwise.EncodeBlockOption(blockwise.SZX1024, 0, false)
	require.NoError(t, err)
	value := make([]byte, 4)
	size, err := message.EncodeUint32(value, block)
	require.NoError(t, err)
	value = value[:size]
	for name, option := range map[string]message.OptionID{"Block1": message.Block1, "Block2": message.Block2} {
		t.Run(name, func(t *testing.T) {
			listener := serveOSCOREOnly(t,
				options.WithOSCORE(newUDPOSCOREProcessor(t, "server", "client", true)),
				options.WithBlockwise(true, blockwise.SZX1024, 5*time.Second),
				options.WithOSCOREOuterBlockwise(),
				options.WithHandlerFunc(func(w *responsewriter.ResponseWriter[*client.Conn], req *pool.Message) {
					req.Hijack()
					req.SetContext(w.Conn().Context())
					w.Conn().ProcessReceivedMessageWithHandler(req, func(w *responsewriter.ResponseWriter[*client.Conn], req *pool.Message) {
						respondWith(t, "secret")(w, req)
						w.Message().SetType(message.Confirmable)
						w.Message().SetMessageID(w.Conn().GetMessageID())
					})
				}))
			clientContext, _ := newUDPOSCOREContextPair(t, "client", "server")
			protected, _, err := clientContext.ProtectRequest(message.Message{
				Code: codes.POST, Type: message.Confirmable, MessageID: 7, Token: message.Token{7}, Payload: []byte("q"),
			})
			require.NoError(t, err)
			protected.Options = protected.Options.Add(message.Option{ID: option, Value: value})
			conn, err := net.Dial("udp", listener.LocalAddr().String())
			require.NoError(t, err)
			defer conn.Close()
			buf := make([]byte, 2048)
			n, err := coder.DefaultCoder.Encode(protected, buf)
			require.NoError(t, err)
			_, err = conn.Write(buf[:n])
			require.NoError(t, err)
			require.NoError(t, conn.SetReadDeadline(time.Now().Add(3*time.Second)))
			for {
				n, err = conn.Read(buf)
				require.NoError(t, err)
				response := message.Message{Options: make(message.Options, 0, 16)}
				_, err = coder.DefaultCoder.Decode(buf[:n], &response)
				require.NoError(t, err)
				if response.Code == codes.Empty {
					continue
				}
				require.True(t, response.Options.HasOption(message.OSCORE), "the response is not protected")
				require.NotContains(t, string(response.Payload), "secret")
				return
			}
		})
	}
}

// unmatchedResponseHandler sets the handler of the client configuration.
type unmatchedResponseHandler func(*responsewriter.ResponseWriter[*client.Conn], *pool.Message) bool

func (h unmatchedResponseHandler) UDPClientApply(cfg *client.Config) {
	cfg.UnmatchedResponseHandler = h
}

// An unprotected error with a Block2 option keeps its mark as well.
func TestOSCOREUDPUnprotectedErrorWithOuterBlock2KeepsMark(t *testing.T) {
	peer, err := net.ListenPacket("udp", "127.0.0.1:0")
	require.NoError(t, err)
	defer peer.Close()
	type marks struct{ first, second bool }
	got := make(chan marks, 1)
	cc, err := udp.Dial(peer.LocalAddr().String(),
		options.WithOSCORE(newUDPOSCOREProcessor(t, "client", "server", false)),
		options.WithBlockwise(true, blockwise.SZX1024, 5*time.Second),
		options.WithOSCOREOuterBlockwise(),
		unmatchedResponseHandler(func(w *responsewriter.ResponseWriter[*client.Conn], r *pool.Message) bool {
			first := oscore.IsUnprotectedError(r.Context())
			r.Hijack()
			r.SetContext(w.Conn().Context())
			w.Conn().ProcessReceivedMessageWithHandler(r, func(_ *responsewriter.ResponseWriter[*client.Conn], r *pool.Message) {
				got <- marks{first: first, second: oscore.IsUnprotectedError(r.Context())}
			})
			return true
		}))
	require.NoError(t, err)
	defer cc.Close()
	req := cc.AcquireMessage(cc.Context())
	defer cc.ReleaseMessage(req)
	req.SetCode(codes.GET)
	req.SetType(message.NonConfirmable)
	req.SetToken(message.Token{7})
	require.NoError(t, cc.WriteMessage(req))
	buf := make([]byte, 2048)
	require.NoError(t, peer.SetReadDeadline(time.Now().Add(3*time.Second)))
	_, addr, err := peer.ReadFrom(buf)
	require.NoError(t, err)
	n, err := coder.DefaultCoder.Encode(message.Message{
		Code: codes.Unauthorized, Type: message.NonConfirmable, MessageID: 9, Token: message.Token{7},
		Options: message.Options{{ID: message.Block2, Value: []byte{0x06}}},
	}, buf)
	require.NoError(t, err)
	_, err = peer.WriteTo(buf[:n], addr)
	require.NoError(t, err)
	select {
	case m := <-got:
		require.Equal(t, marks{first: true, second: true}, m)
	case <-time.After(3 * time.Second):
		t.Fatal("the error was not delivered")
	}
}
