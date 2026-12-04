package udp_test

import (
	"context"
	"fmt"
	"net"
	"sync/atomic"
	"testing"
	"time"

	"github.com/plgd-dev/go-coap/v3/message"
	"github.com/plgd-dev/go-coap/v3/message/codes"
	"github.com/plgd-dev/go-coap/v3/message/pool"
	coapNet "github.com/plgd-dev/go-coap/v3/net"
	"github.com/plgd-dev/go-coap/v3/net/oscore"
	"github.com/plgd-dev/go-coap/v3/net/responsewriter"
	"github.com/plgd-dev/go-coap/v3/options"
	"github.com/plgd-dev/go-coap/v3/udp"
	"github.com/plgd-dev/go-coap/v3/udp/client"
	"github.com/plgd-dev/go-coap/v3/udp/coder"
	udpServer "github.com/plgd-dev/go-coap/v3/udp/server"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// A plaintext request with an unassigned request-class code (0.08-0.31) must
// not reach the handler when the processor's policy is PlaintextDisabled.
func TestOSCOREStrictPolicyRejectsPlaintextUnassignedRequestCodes(t *testing.T) {
	for _, outerBlockwise := range []bool{false, true} {
		t.Run(fmt.Sprintf("OuterBlockwise=%v", outerBlockwise), func(t *testing.T) {
			listener, err := coapNet.NewListenUDP("udp", "127.0.0.1:0")
			require.NoError(t, err)
			var handled atomic.Int32
			serverErrors := make(chan error, 8)
			serverOptions := []udpServer.Option{
				options.WithOSCORE(newUDPOSCOREProcessor(t, "server", "client", false)),
				options.WithErrors(func(err error) {
					select {
					case serverErrors <- err:
					default:
					}
				}),
				options.WithHandlerFunc(func(*responsewriter.ResponseWriter[*client.Conn], *pool.Message) {
					handled.Add(1)
				}),
			}
			if outerBlockwise {
				serverOptions = append(serverOptions, options.WithOSCOREOuterBlockwise())
			}
			server := udp.NewServer(serverOptions...)
			serverDone := make(chan error, 1)
			go func() { serverDone <- server.Serve(listener) }()
			defer func() {
				server.Stop()
				require.NoError(t, <-serverDone)
			}()

			conn, err := net.Dial("udp", listener.LocalAddr().String())
			require.NoError(t, err)
			defer conn.Close()

			send := func(code codes.Code, mid uint16) {
				msg := message.Message{
					Code:      code,
					Token:     message.Token{byte(mid)},
					Type:      message.NonConfirmable,
					MessageID: int32(mid),
					Options:   message.Options{{ID: message.URIPath, Value: []byte("a")}},
				}
				if outerBlockwise {
					// Block1 NUM 0, M 0, SZX 2: a single-block request.
					msg.Options = msg.Options.Add(message.Option{ID: message.Block1, Value: []byte{0x02}})
				}
				datagram := make([]byte, 64)
				n, err := coder.DefaultCoder.Encode(msg, datagram)
				require.NoError(t, err)
				_, err = conn.Write(datagram[:n])
				require.NoError(t, err)
			}

			rejected := func(code codes.Code) {
				t.Helper()
				select {
				case err := <-serverErrors:
					require.ErrorIs(t, err, oscore.ErrPlaintextDisabled, "code %v", code)
				case <-time.After(3 * time.Second):
					t.Fatalf("server did not reject plaintext code %v", code)
				}
			}

			// Known answer: a plaintext GET is rejected under PlaintextDisabled.
			send(codes.GET, 1)
			rejected(codes.GET)

			for i, code := range []codes.Code{8, 16, 31} {
				send(code, uint16(10+i))
				rejected(code)
			}
			require.Zero(t, handled.Load(), "a plaintext request reached the handler")
		})
	}
}

// An OSCORE client protects a request with an unassigned request-class code,
// so it reaches the handler of a server that refuses plaintext.
func TestOSCOREProtectsUnassignedRequestCodes(t *testing.T) {
	listener, err := coapNet.NewListenUDP("udp", "127.0.0.1:0")
	require.NoError(t, err)
	handled := make(chan codes.Code, 4)
	server := udp.NewServer(
		options.WithOSCORE(newUDPOSCOREProcessor(t, "server", "client", false)),
		options.WithHandlerFunc(func(w *responsewriter.ResponseWriter[*client.Conn], r *pool.Message) {
			handled <- r.Code()
			assert.NoError(t, w.SetResponse(codes.Content, message.TextPlain, nil))
		}),
	)
	serverDone := make(chan error, 1)
	go func() { serverDone <- server.Serve(listener) }()
	defer func() {
		server.Stop()
		require.NoError(t, <-serverDone)
	}()

	cc, err := udp.Dial(listener.LocalAddr().String(),
		options.WithOSCORE(newUDPOSCOREProcessor(t, "client", "server", false)))
	require.NoError(t, err)
	defer func() { require.NoError(t, cc.Close()) }()

	for _, code := range []codes.Code{codes.GET, 8} {
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		request, err := cc.NewGetRequest(ctx, "/a")
		require.NoError(t, err)
		request.SetCode(code)
		response, err := cc.Do(request)
		cancel()
		cc.ReleaseMessage(request)
		require.NoError(t, err, "code %v", code)
		require.Equal(t, codes.Content, response.Code(), "code %v", code)
		cc.ReleaseMessage(response)
		select {
		case got := <-handled:
			require.Equal(t, code, got)
		case <-time.After(3 * time.Second):
			t.Fatalf("code %v did not reach the handler", code)
		}
	}
}
