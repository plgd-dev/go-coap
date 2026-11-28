package tcp_test

import (
	"context"
	"testing"
	"time"

	"github.com/plgd-dev/go-coap/v3/message"
	"github.com/plgd-dev/go-coap/v3/message/codes"
	"github.com/plgd-dev/go-coap/v3/message/pool"
	coapNet "github.com/plgd-dev/go-coap/v3/net"
	"github.com/plgd-dev/go-coap/v3/net/oscore"
	"github.com/plgd-dev/go-coap/v3/net/responsewriter"
	"github.com/plgd-dev/go-coap/v3/options"
	"github.com/plgd-dev/go-coap/v3/tcp"
	"github.com/plgd-dev/go-coap/v3/tcp/client"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// A plaintext request with an unassigned request-class code (0.08-0.31) must
// not reach the handler when the processor's policy is PlaintextDisabled.
func TestOSCOREStrictPolicyRejectsPlaintextUnassignedRequestCodesTCP(t *testing.T) {
	listener, err := coapNet.NewTCPListener("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	handled := make(chan codes.Code, 8)
	serverErrors := make(chan error, 8)
	server := tcp.NewServer(
		options.WithOSCORE(newTCPOSCOREProcessor(t, "server", "client", false)),
		options.WithErrors(func(err error) {
			select {
			case serverErrors <- err:
			default:
			}
		}),
		options.WithHandlerFunc(func(_ *responsewriter.ResponseWriter[*client.Conn], r *pool.Message) {
			handled <- r.Code()
		}),
	)
	serverDone := make(chan error, 1)
	go func() { serverDone <- server.Serve(listener) }()
	defer func() {
		server.Stop()
		require.NoError(t, <-serverDone)
	}()

	cc, err := tcp.Dial(listener.Addr().String())
	require.NoError(t, err)
	defer func() { _ = cc.Close() }()

	send := func(code codes.Code) {
		ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
		defer cancel()
		req, err := cc.NewGetRequest(ctx, "/a")
		require.NoError(t, err)
		defer cc.ReleaseMessage(req)
		req.SetCode(code)
		_, _ = cc.Do(req)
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
	for _, code := range []codes.Code{codes.GET, 8, 16, 31} {
		send(code)
		rejected(code)
	}
	select {
	case c := <-handled:
		t.Fatalf("plaintext code %v reached the handler under PlaintextDisabled", c)
	default:
	}
}

// An OSCORE client protects a request with an unassigned request-class code,
// so it reaches the handler of a server that refuses plaintext.
func TestOSCOREProtectsUnassignedRequestCodesTCP(t *testing.T) {
	listener, err := coapNet.NewTCPListener("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	handled := make(chan codes.Code, 4)
	server := tcp.NewServer(
		options.WithOSCORE(newTCPOSCOREProcessor(t, "server", "client", false)),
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

	cc, err := tcp.Dial(listener.Addr().String(),
		options.WithOSCORE(newTCPOSCOREProcessor(t, "client", "server", false)))
	require.NoError(t, err)
	defer func() { _ = cc.Close() }()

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
