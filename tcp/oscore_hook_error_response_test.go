package tcp_test

import (
	"bytes"
	"context"
	"errors"
	"fmt"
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
	"github.com/stretchr/testify/require"
)

// TestOSCORETCPHookErrorResponse: a protected request that the
// IncomingRequestHook rejects with an error carrying a response gets that
// response, unprotected, although OSCORE error responses are disabled.
func TestOSCORETCPHookErrorResponse(t *testing.T) {
	payload := []byte{0x01, 0x60}
	addr := startTCPHookErrorServer(t, errors.New("rejected"), codes.BadRequest, payload)
	clientContext, _ := newTCPOSCOREContextPair(t, "client", "server")
	clientProcessor, err := oscore.NewProcessor(oscore.ProcessorConfig{Contexts: []*oscore.Context{clientContext}})
	require.NoError(t, err)
	cc, err := tcp.Dial(addr, options.WithOSCORE(clientProcessor))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, cc.Close()) })
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	resp, err := cc.Get(ctx, "/")
	require.NoError(t, err)
	require.Equal(t, codes.BadRequest, resp.Code())
	require.False(t, resp.HasOption(message.OSCORE))
	require.True(t, oscore.IsUnprotectedProcessingError(resp.Context()))
	format, err := resp.ContentFormat()
	require.NoError(t, err)
	require.Equal(t, message.AppEDHOCCBORSeq, format)
	body, err := resp.ReadBody()
	require.NoError(t, err)
	require.Equal(t, payload, body)
}

// TestOSCORETCPHookErrorResponseInternal: a 5.00 response carried by a hook
// error that is an internal processing error is sent too. The request is
// protected by hand and sent without OSCORE, as a go-coap OSCORE client
// drops an unprotected 5.00.
func TestOSCORETCPHookErrorResponseInternal(t *testing.T) {
	payload := []byte{0x01, 0x60}
	addr := startTCPHookErrorServer(t, fmt.Errorf("%w: context not added", oscore.ErrInternalProcessing), codes.InternalServerError, payload)
	clientContext, _ := newTCPOSCOREContextPair(t, "client", "server")
	cc, err := tcp.Dial(addr)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, cc.Close()) })
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	protected, _, err := clientContext.ProtectRequest(message.Message{Code: codes.GET, Token: message.Token{0x31}})
	require.NoError(t, err)
	req := cc.AcquireMessage(ctx)
	defer cc.ReleaseMessage(req)
	req.SetCode(protected.Code)
	req.SetToken(protected.Token)
	req.ResetOptionsTo(protected.Options)
	req.SetBody(bytes.NewReader(protected.Payload))
	resp, err := cc.Do(req)
	require.NoError(t, err)
	require.Equal(t, codes.InternalServerError, resp.Code())
	body, err := resp.ReadBody()
	require.NoError(t, err)
	require.Equal(t, payload, body)
}

// startTCPHookErrorServer starts a server whose IncomingRequestHook rejects
// every protected request with cause carrying a response with code and
// payload. OSCORE error responses are disabled.
func startTCPHookErrorServer(t *testing.T, cause error, code codes.Code, payload []byte) string {
	t.Helper()
	processor, err := oscore.NewProcessor(oscore.ProcessorConfig{
		IncomingRequestHook: func(*oscore.Processor, message.Message) (message.Message, error) {
			return message.Message{}, oscore.WithErrorResponse(cause, oscore.ErrorResponse{
				Code: code, ContentFormat: message.AppEDHOCCBORSeq, Payload: payload,
			})
		},
	})
	require.NoError(t, err)
	listener, err := coapNet.NewTCPListener("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	server := tcp.NewServer(
		options.WithOSCORE(processor),
		options.WithHandlerFunc(func(*responsewriter.ResponseWriter[*client.Conn], *pool.Message) {
			t.Error("a rejected request reached the handler")
		}),
	)
	done := make(chan error, 1)
	go func() { done <- server.Serve(listener) }()
	t.Cleanup(func() {
		server.Stop()
		require.NoError(t, <-done)
	})

	return listener.Addr().String()
}
