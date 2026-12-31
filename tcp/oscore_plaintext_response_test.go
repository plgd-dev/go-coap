package tcp_test

import (
	"bytes"
	"context"
	"errors"
	"fmt"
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
	"github.com/stretchr/testify/require"
)

// TestOSCOREPlaintextResponseWithoutExchangeIsNotDelivered checks that a
// plaintext response that arrives after a response was verified, but before it
// is delivered or the next block is requested, answers no protected request
// with either plaintext policy. The connection handler gets it when the policy
// allows plaintext.
func TestOSCOREPlaintextResponseWithoutExchangeIsNotDelivered(t *testing.T) {
	const plaintext = "plaintext"
	genuine := bytes.Repeat([]byte("genuine "), 320)
	for i := range 4 {
		allow, replaceContext := i&1 != 0, i&2 != 0
		t.Run(fmt.Sprintf("allowed=%v, context replaced=%v", allow, replaceContext), func(t *testing.T) {
			listener, err := coapNet.NewTCPListener("tcp", "127.0.0.1:0")
			require.NoError(t, err)
			type registration struct {
				conn  *client.Conn
				token message.Token
			}
			registered := make(chan registration, 1)
			server := tcp.NewServer(
				options.WithOSCORE(newTCPOSCOREProcessor(t, "server", "client", false)),
				options.WithBlockwise(true, blockwise.SZX512, 5*time.Second),
				options.WithHandlerFunc(func(w *responsewriter.ResponseWriter[*client.Conn], r *pool.Message) {
					body, opts := genuine, message.Options(nil)
					if path, errP := r.Path(); errP == nil && path == "/small" {
						body = body[:8]
					}
					if observe, errO := r.Observe(); errO == nil && observe == 0 {
						registered <- registration{conn: w.Conn(), token: append(message.Token(nil), r.Token()...)}
						opts = message.Options{{ID: message.Observe, Value: []byte{1}}}
					}
					if r.Code() == codes.POST {
						got, errB := r.ReadBody()
						if errB != nil || !bytes.Equal(got, genuine) {
							t.Errorf("request body of %d bytes: %v", len(got), errB)
						}
					}
					if errS := w.SetResponse(codes.Content, message.AppOctets, bytes.NewReader(body), opts...); errS != nil {
						t.Errorf("set response: %v", errS)
					}
				}),
			)
			serverDone := make(chan error, 1)
			go func() { serverDone <- server.Serve(listener) }()
			defer func() {
				server.Stop()
				require.NoError(t, <-serverDone)
			}()

			isPlaintext := func(r *pool.Message) bool {
				body, errB := r.ReadBody()
				return errB == nil && string(body) == plaintext
			}
			var sent, refused, unsolicited atomic.Int32
			cc, err := tcp.Dial(listener.Addr().String(),
				options.WithOSCORE(newTCPOSCOREProcessor(t, "client", "server", allow)),
				options.WithBlockwise(true, blockwise.SZX512, 5*time.Second),
				options.WithErrors(func(err error) {
					if errors.Is(err, oscore.ErrOSCORERequired) {
						refused.Add(1)
					}
				}),
				options.WithHandlerFunc(func(_ *responsewriter.ResponseWriter[*client.Conn], r *pool.Message) {
					if isPlaintext(r) {
						unsolicited.Add(1)
					}
				}),
				options.WithProcessReceivedMessageFunc(func(req *pool.Message, conn *client.Conn, handler config.HandlerFunc[*client.Conn]) {
					if codes.IsResponseClassCode(req.Code()) && !isPlaintext(req) {
						// OSCORE has verified req, which is not delivered yet.
						msg := conn.AcquireMessage(conn.Context())
						msg.SetCode(codes.Content)
						msg.SetToken(req.Token())
						msg.SetBody(bytes.NewReader([]byte(plaintext)))
						sent.Add(1)
						conn.ProcessReceivedMessage(msg)
					}
					if replaceContext {
						req.SetContext(conn.Context())
					}
					conn.ProcessReceivedMessageWithHandler(req, handler)
				}),
			)
			require.NoError(t, err)
			defer func() { require.NoError(t, cc.Close()) }()
			ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
			defer cancel()

			requireGenuine := func(resp *pool.Message, want []byte) {
				body, errB := resp.ReadBody()
				require.NoError(t, errB)
				require.Equal(t, string(want), string(body))
			}
			t.Run("GET of one block", func(t *testing.T) {
				resp, errD := cc.Get(ctx, "/small")
				require.NoError(t, errD)
				requireGenuine(resp, genuine[:8])
			})
			t.Run("GET with Block2", func(t *testing.T) {
				resp, errD := cc.Get(ctx, "/large")
				require.NoError(t, errD)
				requireGenuine(resp, genuine)
			})
			t.Run("POST with Block1", func(t *testing.T) {
				resp, errD := cc.Post(ctx, "/small", message.AppOctets, bytes.NewReader(genuine))
				require.NoError(t, errD)
				requireGenuine(resp, genuine[:8])
			})
			t.Run("notifications in blocks", func(t *testing.T) {
				bodies := make(chan string, 16)
				_, errO := cc.Observe(ctx, "/small", func(n *pool.Message) {
					body, errB := n.ReadBody()
					if errB != nil {
						t.Errorf("read notification: %v", errB)
					}
					bodies <- string(body)
				})
				require.NoError(t, errO)
				require.Equal(t, string(genuine[:8]), <-bodies)
				observation := <-registered
				for sequence := uint32(2); sequence < 5; sequence++ {
					n := observation.conn.AcquireMessage(ctx)
					n.SetCode(codes.Content)
					n.SetToken(observation.token)
					n.SetObserve(sequence)
					require.NoError(t, n.AddETag([]byte{byte(sequence)}))
					n.SetBody(bytes.NewReader(genuine))
					require.NoError(t, observation.conn.WriteMessage(n))
					select {
					case body := <-bodies:
						require.Equal(t, string(genuine), body)
					case <-ctx.Done():
						require.Fail(t, "no notification")
					}
				}
			})
			require.Positive(t, sent.Load())
			if allow {
				require.Positive(t, unsolicited.Load())
			} else {
				require.Zero(t, unsolicited.Load())
				require.Equal(t, sent.Load(), refused.Load())
			}
		})
	}
}

// TestOSCOREUnprotectedErrorIsMarkedWithReplacedContext checks that a request
// tells an unprotected error response from a protected one also when the
// processor of received messages replaces their context.
func TestOSCOREUnprotectedErrorIsMarkedWithReplacedContext(t *testing.T) {
	listener, err := coapNet.NewTCPListener("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	server := tcp.NewServer(options.WithOSCORE(newTCPOSCOREProcessor(t, "server", "other", false)), options.WithOSCOREErrorResponses())
	serverDone := make(chan error, 1)
	go func() { serverDone <- server.Serve(listener) }()
	defer func() {
		server.Stop()
		require.NoError(t, <-serverDone)
	}()
	cc, err := tcp.Dial(listener.Addr().String(),
		options.WithOSCORE(newTCPOSCOREProcessor(t, "client", "server", false)),
		options.WithProcessReceivedMessageFunc(func(req *pool.Message, conn *client.Conn, handler config.HandlerFunc[*client.Conn]) {
			req.SetContext(conn.Context())
			conn.ProcessReceivedMessageWithHandler(req, handler)
		}),
	)
	require.NoError(t, err)
	defer func() { require.NoError(t, cc.Close()) }()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	resp, err := cc.Get(ctx, "/a")
	require.NoError(t, err)
	defer cc.ReleaseMessage(resp)
	require.Equal(t, codes.Unauthorized, resp.Code())
	require.True(t, oscore.IsUnprotectedError(resp.Context()))
}
