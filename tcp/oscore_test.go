package tcp_test

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"sync/atomic"
	"testing"
	"time"

	"github.com/plgd-dev/go-coap/v3/message"
	"github.com/plgd-dev/go-coap/v3/message/codes"
	"github.com/plgd-dev/go-coap/v3/message/noresponse"
	"github.com/plgd-dev/go-coap/v3/message/pool"
	coapNet "github.com/plgd-dev/go-coap/v3/net"
	"github.com/plgd-dev/go-coap/v3/net/blockwise"
	observationNet "github.com/plgd-dev/go-coap/v3/net/observation"
	"github.com/plgd-dev/go-coap/v3/net/oscore"
	"github.com/plgd-dev/go-coap/v3/net/responsewriter"
	"github.com/plgd-dev/go-coap/v3/options"
	"github.com/plgd-dev/go-coap/v3/tcp"
	"github.com/plgd-dev/go-coap/v3/tcp/client"
	tcpserver "github.com/plgd-dev/go-coap/v3/tcp/server"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestOSCOREAndPlaintextTCPExchange(t *testing.T) {
	listener, listenerErr := coapNet.NewTCPListener("tcp", "127.0.0.1:0")
	require.NoError(t, listenerErr)
	server := tcp.NewServer(
		options.WithOSCORE(newTCPOSCOREProcessor(t, "server", "client", true)),
		options.WithHandlerFunc(func(w *responsewriter.ResponseWriter[*client.Conn], req *pool.Message) {
			if req.Code() != codes.GET || req.HasOption(message.OSCORE) {
				if err := w.SetResponse(codes.BadRequest, message.TextPlain, nil); err != nil {
					t.Errorf("set bad-request response: %v", err)
				}
				return
			}
			path, err := req.Path()
			if err != nil {
				t.Errorf("get request path: %v", err)
				return
			}
			if path == "/secure-only" {
				info, ok := oscore.RequestInfoFromContext(req.Context())
				if !ok || !info.Protected || string(info.RecipientID) != "client" {
					if err := w.SetResponse(codes.Unauthorized, message.TextPlain, nil); err != nil {
						t.Errorf("set OSCORE-required response: %v", err)
					}
					return
				}
			}
			if err := w.SetResponse(codes.Content, message.TextPlain, bytes.NewReader([]byte("ok"))); err != nil {
				t.Errorf("set content response: %v", err)
			}
		}),
	)
	serverDone := make(chan error, 1)
	go func() { serverDone <- server.Serve(listener) }()
	defer func() {
		server.Stop()
		select {
		case serverErr := <-serverDone:
			require.NoError(t, serverErr)
		case <-time.After(5 * time.Second):
			require.Fail(t, "TCP server did not stop")
		}
	}()

	secureClient, err := tcp.Dial(listener.Addr().String(),
		options.WithOSCORE(newTCPOSCOREProcessor(t, "client", "server", true)))
	require.NoError(t, err)
	defer func() { require.NoError(t, secureClient.Close()) }()
	plaintextClient, err := tcp.Dial(listener.Addr().String())
	require.NoError(t, err)
	defer func() { require.NoError(t, plaintextClient.Close()) }()

	assertTCPGetResponse(t, secureClient)
	assertTCPGetResponse(t, plaintextClient)
	for _, test := range []struct {
		name string
		conn *client.Conn
		code codes.Code
	}{
		{name: "protected", conn: secureClient, code: codes.Content},
		{name: "plaintext", conn: plaintextClient, code: codes.Unauthorized},
	} {
		t.Run("secure-only/"+test.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
			defer cancel()
			request, err := test.conn.NewGetRequest(ctx, "/secure-only")
			require.NoError(t, err)
			defer test.conn.ReleaseMessage(request)
			response, err := test.conn.Do(request)
			require.NoError(t, err)
			defer test.conn.ReleaseMessage(response)
			require.Equal(t, test.code, response.Code())
		})
	}
}

func TestOSCORELargeResponseReturnsProtectedErrorAndKeepsConnection(t *testing.T) {
	listener, err := coapNet.NewTCPListener("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	server := tcp.NewServer(
		options.WithOSCORE(newTCPOSCOREProcessor(t, "server", "client", false)),
		options.WithHandlerFunc(func(w *responsewriter.ResponseWriter[*client.Conn], req *pool.Message) {
			path, pathErr := req.Path()
			if pathErr != nil {
				t.Errorf("get request path: %v", pathErr)
				return
			}
			body := []byte("ok")
			if path == "/large" {
				body = make([]byte, 70*1024)
			}
			if responseErr := w.SetResponse(codes.Content, message.AppOctets, bytes.NewReader(body)); responseErr != nil {
				t.Errorf("set response: %v", responseErr)
			}
		}),
	)
	serverDone := make(chan error, 1)
	go func() { serverDone <- server.Serve(listener) }()
	defer func() {
		server.Stop()
		select {
		case serverErr := <-serverDone:
			require.NoError(t, serverErr)
		case <-time.After(5 * time.Second):
			require.Fail(t, "TCP OSCORE large-response server did not stop")
		}
	}()

	cc, err := tcp.Dial(listener.Addr().String(),
		options.WithOSCORE(newTCPOSCOREProcessor(t, "client", "server", false)))
	require.NoError(t, err)
	defer func() { require.NoError(t, cc.Close()) }()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	largeResponse, err := cc.Get(ctx, "/large")
	require.NoError(t, err)
	require.Equal(t, codes.RequestEntityTooLarge, largeResponse.Code())
	require.False(t, largeResponse.HasOption(message.OSCORE), "client should receive the unprotected inner response")
	require.False(t, oscore.IsUnprotectedProcessingError(largeResponse.Context()),
		"fallback must be authenticated, not an unprotected processing error")
	cc.ReleaseMessage(largeResponse)

	response, err := cc.Get(ctx, "/valid")
	require.NoError(t, err, "connection should remain usable after the oversized response")
	defer cc.ReleaseMessage(response)
	require.Equal(t, codes.Content, response.Code())
	body, err := response.ReadBody()
	require.NoError(t, err)
	require.Equal(t, []byte("ok"), body)
}

func TestOSCORETCPErrorResponseIsUnprotectedAndDoesNotReachHandler(t *testing.T) {
	listener, err := coapNet.NewTCPListener("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	var handled atomic.Int32
	serverErrors := make(chan error, 4)
	server := tcp.NewServer(
		options.WithOSCORE(newTCPOSCOREProcessor(t, "server", "other", false)),
		options.WithOSCOREErrorResponses(),
		options.WithErrors(func(err error) { serverErrors <- err }),
		options.WithHandlerFunc(func(*responsewriter.ResponseWriter[*client.Conn], *pool.Message) {
			handled.Add(1)
		}),
	)
	serverDone := make(chan error, 1)
	go func() { serverDone <- server.Serve(listener) }()
	defer func() {
		server.Stop()
		select {
		case serverErr := <-serverDone:
			require.NoError(t, serverErr)
		case <-time.After(5 * time.Second):
			require.Fail(t, "TCP OSCORE-error server did not stop")
		}
	}()

	cc, err := tcp.Dial(listener.Addr().String(),
		options.WithOSCORE(newTCPOSCOREProcessor(t, "client", "server", false)))
	require.NoError(t, err)
	defer func() { require.NoError(t, cc.Close()) }()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	response, err := cc.Get(ctx, "/")
	require.NoError(t, err)
	require.Equal(t, codes.Unauthorized, response.Code())
	require.False(t, response.HasOption(message.OSCORE))
	require.Empty(t, response.Options())
	require.True(t, oscore.IsUnprotectedProcessingError(response.Context()))
	body, err := response.ReadBody()
	require.NoError(t, err)
	require.Empty(t, body)
	require.Zero(t, handled.Load())
	select {
	case serverErr := <-serverErrors:
		require.ErrorIs(t, serverErr, oscore.ErrNoSecurityContext)
	case <-ctx.Done():
		require.FailNow(t, "TCP server did not report original OSCORE processing error")
	}
}

func TestOSCOREStreamAuthenticationFailureDoesNotPoisonSession(t *testing.T) {
	t.Run("TCP", func(t *testing.T) {
		listener, err := coapNet.NewTCPListener("tcp", "127.0.0.1:0")
		require.NoError(t, err)
		address := listener.Addr().String()
		testOSCOREStreamAuthenticationFailureDoesNotPoisonSession(t, listener, func(processor *oscore.Processor) (*client.Conn, error) {
			return tcp.Dial(address, options.WithOSCORE(processor))
		})
	})
	t.Run("TLS", func(t *testing.T) {
		serverConfig, clientConfig, _, err := createTLSConfig()
		require.NoError(t, err)
		listener, err := coapNet.NewTLSListener("tcp", "127.0.0.1:0", serverConfig)
		require.NoError(t, err)
		address := listener.Addr().String()
		testOSCOREStreamAuthenticationFailureDoesNotPoisonSession(t, listener, func(processor *oscore.Processor) (*client.Conn, error) {
			return tcp.Dial(address, options.WithTLS(clientConfig),
				options.WithOSCORE(processor))
		})
	})
}

func testOSCOREStreamAuthenticationFailureDoesNotPoisonSession(
	t *testing.T,
	listener tcpserver.Listener,
	dial func(*oscore.Processor) (*client.Conn, error),
) {
	t.Helper()
	clientContext, serverContext := newTCPOSCOREContextPair(t, "client", "server")
	serverProcessor, err := oscore.NewProcessor(oscore.ProcessorConfig{
		Contexts: []*oscore.Context{serverContext},
	})
	require.NoError(t, err)
	clientProcessor, err := oscore.NewProcessor(oscore.ProcessorConfig{
		Contexts: []*oscore.Context{clientContext},
	})
	require.NoError(t, err)
	var handled atomic.Int32
	serverErrors := make(chan error, 4)
	server := tcp.NewServer(
		options.WithOSCORE(serverProcessor),
		options.WithOSCOREErrorResponses(),
		options.WithErrors(func(err error) { serverErrors <- err }),
		options.WithHandlerFunc(func(w *responsewriter.ResponseWriter[*client.Conn], _ *pool.Message) {
			handled.Add(1)
			if responseErr := w.SetResponse(codes.Content, message.TextPlain, bytes.NewReader([]byte("ok"))); responseErr != nil {
				t.Errorf("set response: %v", responseErr)
			}
		}),
	)
	serverDone := make(chan error, 1)
	go func() { serverDone <- server.Serve(listener) }()
	defer func() {
		server.Stop()
		select {
		case serverErr := <-serverDone:
			require.NoError(t, serverErr)
		case <-time.After(5 * time.Second):
			require.Fail(t, "TCP/TLS OSCORE server did not stop")
		}
	}()

	cc, err := dial(clientProcessor)
	require.NoError(t, err)
	defer func() { require.NoError(t, cc.Close()) }()

	protected, _, err := clientContext.ProtectRequest(message.Message{
		Code: codes.GET, Token: message.Token{0x71},
	})
	require.NoError(t, err)
	require.NotEmpty(t, protected.Payload)
	protected.Payload[len(protected.Payload)-1] ^= 0x01
	wireRequest := cc.AcquireMessage(context.Background())
	wireRequest.SetMessage(protected)
	require.NoError(t, cc.Session().WriteMessage(wireRequest))
	cc.ReleaseMessage(wireRequest)

	select {
	case processingErr := <-serverErrors:
		require.Error(t, processingErr)
		require.False(t, oscore.IsInternalProcessingError(processingErr))
	case <-time.After(time.Second):
		t.Fatal("server did not report the authentication failure")
	}
	require.Zero(t, handled.Load(), "authentication failure reached the application")

	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	response, err := cc.Get(ctx, "/valid")
	require.NoError(t, err)
	defer cc.ReleaseMessage(response)
	require.Equal(t, codes.Content, response.Code())
	require.EqualValues(t, 1, handled.Load(), "only the valid request should reach the application")
}

func TestOSCORETCPReplayRecoveryReturnsEchoBeforeHandler(t *testing.T) {
	listener, err := coapNet.NewTCPListener("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	masterSecret := []byte("TCP replay recovery Echo")
	newProcessor := func(senderID, recipientID string, requireRecovery bool) *oscore.Processor {
		t.Helper()
		securityContext, contextErr := oscore.NewContext(oscore.ContextConfig{
			UnsafeVolatileSenderSequence: true,
			AcceptReplayStateLoss:        !requireRecovery,
			RequireEchoRecovery:          requireRecovery,
			MasterSecret:                 masterSecret,
			SenderID:                     []byte(senderID),
			RecipientID:                  []byte(recipientID),
		})
		require.NoError(t, contextErr)
		processor, processorErr := oscore.NewProcessor(oscore.ProcessorConfig{
			Contexts: []*oscore.Context{securityContext},
		})
		require.NoError(t, processorErr)
		return processor
	}

	var handled atomic.Int32
	server := tcp.NewServer(
		options.WithOSCORE(newProcessor("server", "client", true)),
		options.WithHandlerFunc(func(w *responsewriter.ResponseWriter[*client.Conn], _ *pool.Message) {
			handled.Add(1)
			if responseErr := w.SetResponse(codes.Content, message.TextPlain, bytes.NewReader([]byte("recovered"))); responseErr != nil {
				t.Errorf("set recovered response: %v", responseErr)
			}
		}),
	)
	serverDone := make(chan error, 1)
	go func() { serverDone <- server.Serve(listener) }()
	defer func() {
		server.Stop()
		select {
		case serverErr := <-serverDone:
			require.NoError(t, serverErr)
		case <-time.After(5 * time.Second):
			require.Fail(t, "TCP replay-recovery server did not stop")
		}
	}()

	cc, err := tcp.Dial(listener.Addr().String(), options.WithOSCORE(newProcessor("client", "server", false)))
	require.NoError(t, err)
	defer func() { require.NoError(t, cc.Close()) }()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	response, err := cc.Get(ctx, "/")
	require.NoError(t, err)
	defer cc.ReleaseMessage(response)
	require.Equal(t, codes.Unauthorized, response.Code())
	require.False(t, response.HasOption(message.OSCORE))
	echo, err := response.Echo()
	require.NoError(t, err)
	require.Len(t, echo, 16)
	require.False(t, oscore.IsUnprotectedProcessingError(response.Context()),
		"replay-recovery challenge must be protected")
	require.Zero(t, handled.Load())

	retry, err := cc.NewGetRequest(ctx, "/")
	require.NoError(t, err)
	defer cc.ReleaseMessage(retry)
	require.NoError(t, retry.SetEcho(echo))
	recovered, err := cc.Do(retry)
	require.NoError(t, err)
	defer cc.ReleaseMessage(recovered)
	require.Equal(t, codes.Content, recovered.Code())
	body, err := recovered.ReadBody()
	require.NoError(t, err)
	require.Equal(t, "recovered", string(body))
	require.EqualValues(t, 1, handled.Load(), "only the Echo-authenticated retry should be dispatched")
}

func TestOSCORETCPRejectsMalformedTransportMessages(t *testing.T) {
	listener, err := coapNet.NewTCPListener("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	serverErrors := make(chan error, 4)
	handled := make(chan struct{}, 1)
	server := tcp.NewServer(
		options.WithOSCORE(newTCPOSCOREProcessor(t, "server", "client", false)),
		options.WithErrors(func(err error) {
			serverErrors <- err
		}),
		options.WithHandlerFunc(func(_ *responsewriter.ResponseWriter[*client.Conn], _ *pool.Message) {
			handled <- struct{}{}
		}),
	)
	serverDone := make(chan error, 1)
	go func() { serverDone <- server.Serve(listener) }()
	defer func() {
		server.Stop()
		select {
		case serverErr := <-serverDone:
			require.NoError(t, serverErr)
		case <-time.After(5 * time.Second):
			require.Fail(t, "TCP malformed-message server did not stop")
		}
	}()

	cc, err := tcp.Dial(listener.Addr().String())
	require.NoError(t, err)
	defer func() { require.NoError(t, cc.Close()) }()
	testOSCOREMalformedStreamMessages(t, cc, serverErrors, handled)
}

func testOSCOREMalformedStreamMessages(
	t *testing.T,
	cc *client.Conn,
	serverErrors <-chan error,
	handled <-chan struct{},
) {
	t.Helper()
	validOSCOREOption, err := (oscore.OptionValue{
		PartialIV: []byte{1}, SenderID: []byte("client"), SenderIDSet: true,
	}).MarshalBinary()
	require.NoError(t, err)
	wrongKID, err := (oscore.OptionValue{
		PartialIV: []byte{1}, SenderID: []byte("unknown"), SenderIDSet: true,
	}).MarshalBinary()
	require.NoError(t, err)
	wrongIDContext, err := (oscore.OptionValue{
		PartialIV: []byte{1}, IDContext: []byte("wrong"), SenderID: []byte("client"),
		IDContextSet: true, SenderIDSet: true,
	}).MarshalBinary()
	require.NoError(t, err)
	malformedMessages := []struct {
		name    string
		code    codes.Code
		options message.Options
		wantErr error
	}{
		{
			name:    "truncated OSCORE option",
			code:    codes.POST,
			options: message.Options{{ID: message.OSCORE, Value: []byte{0x09}}},
			wantErr: oscore.ErrInvalidOSCOREMessage,
		},
		{
			name: "duplicate OSCORE options",
			code: codes.POST,
			options: message.Options{
				{ID: message.OSCORE, Value: validOSCOREOption},
				{ID: message.OSCORE, Value: validOSCOREOption},
			},
			wantErr: oscore.ErrInvalidOSCOREMessage,
		},
		{
			name:    "invalid Partial IV",
			code:    codes.POST,
			options: message.Options{{ID: message.OSCORE, Value: []byte{0x0a, 0x00, 0x01, 0x00}}},
			wantErr: oscore.ErrInvalidOSCOREMessage,
		},
		{
			name:    "invalid KID",
			code:    codes.POST,
			options: message.Options{{ID: message.OSCORE, Value: wrongKID}},
			wantErr: oscore.ErrNoSecurityContext,
		},
		{
			name:    "invalid KID Context",
			code:    codes.POST,
			options: message.Options{{ID: message.OSCORE, Value: wrongIDContext}},
			wantErr: oscore.ErrNoSecurityContext,
		},
		{
			name:    "oversized OSCORE option",
			code:    codes.POST,
			options: message.Options{{ID: message.OSCORE, Value: bytes.Repeat([]byte{0xff}, 256)}},
			wantErr: oscore.ErrInvalidOSCOREMessage,
		},
	}
	for i, test := range malformedMessages {
		t.Run(test.name, func(t *testing.T) {
			request := cc.AcquireMessage(context.Background())
			request.SetMessage(message.Message{
				Code:    test.code,
				Token:   message.Token{byte(i + 1)},
				Options: test.options,
			})
			require.NoError(t, cc.WriteMessage(request))
			cc.ReleaseMessage(request)

			select {
			case serverErr := <-serverErrors:
				require.ErrorIs(t, serverErr, test.wantErr)
			case <-time.After(time.Second):
				t.Fatal("server did not report malformed OSCORE request")
			}
		})
	}
	select {
	case <-handled:
		t.Fatal("malformed OSCORE request reached application handler")
	default:
	}
}

func TestOSCOREStreamNoResponseAndStrictPlaintextPolicy(t *testing.T) {
	t.Run("TCP", func(t *testing.T) {
		listener, listenerErr := coapNet.NewTCPListener("tcp", "127.0.0.1:0")
		require.NoError(t, listenerErr)
		address := listener.Addr().String()
		testOSCOREStreamNoResponse(t, listener,
			func() (*client.Conn, error) { return tcp.Dial(address) },
			func() (*client.Conn, error) {
				return tcp.Dial(address, options.WithOSCORE(newTCPOSCOREProcessor(t, "client", "server", false)))
			})
	})
	t.Run("TLS", func(t *testing.T) {
		serverConfig, clientConfig, _, err := createTLSConfig()
		require.NoError(t, err)
		listener, err := coapNet.NewTLSListener("tcp", "127.0.0.1:0", serverConfig)
		require.NoError(t, err)
		address := listener.Addr().String()
		testOSCOREStreamNoResponse(t, listener,
			func() (*client.Conn, error) { return tcp.Dial(address, options.WithTLS(clientConfig)) },
			func() (*client.Conn, error) {
				return tcp.Dial(address, options.WithTLS(clientConfig),
					options.WithOSCORE(newTCPOSCOREProcessor(t, "client", "server", false)))
			})
	})
}

func TestOSCORETLSRejectsMalformedTransportMessages(t *testing.T) {
	serverConfig, clientConfig, _, err := createTLSConfig()
	require.NoError(t, err)
	listener, err := coapNet.NewTLSListener("tcp", "127.0.0.1:0", serverConfig)
	require.NoError(t, err)
	serverErrors := make(chan error, 4)
	handled := make(chan struct{}, 1)
	server := tcp.NewServer(
		options.WithOSCORE(newTCPOSCOREProcessor(t, "server", "client", false)),
		options.WithErrors(func(err error) {
			serverErrors <- err
		}),
		options.WithHandlerFunc(func(_ *responsewriter.ResponseWriter[*client.Conn], _ *pool.Message) {
			handled <- struct{}{}
		}),
	)
	serverDone := make(chan error, 1)
	go func() { serverDone <- server.Serve(listener) }()
	defer func() {
		server.Stop()
		select {
		case serverErr := <-serverDone:
			require.NoError(t, serverErr)
		case <-time.After(5 * time.Second):
			require.Fail(t, "TLS malformed-message server did not stop")
		}
	}()

	cc, err := tcp.Dial(listener.Addr().String(), options.WithTLS(clientConfig))
	require.NoError(t, err)
	defer func() { require.NoError(t, cc.Close()) }()
	testOSCOREMalformedStreamMessages(t, cc, serverErrors, handled)
}

func testOSCOREStreamNoResponse(
	t *testing.T,
	listener tcpserver.Listener,
	dialPlain,
	dialProtected func() (*client.Conn, error),
) {
	t.Helper()
	handled := make(chan struct{}, 2)
	server := tcp.NewServer(
		options.WithOSCORE(newTCPOSCOREProcessor(t, "server", "client", false)),
		options.WithHandlerFunc(func(w *responsewriter.ResponseWriter[*client.Conn], _ *pool.Message) {
			handled <- struct{}{}
			if err := w.SetResponse(codes.Content, message.TextPlain, bytes.NewReader([]byte("suppressed"))); !errors.Is(err, noresponse.ErrMessageNotInterested) {
				t.Errorf("expected No-Response suppression, got %v", err)
			}
		}),
	)
	serverDone := make(chan error, 1)
	go func() { serverDone <- server.Serve(listener) }()
	defer func() {
		server.Stop()
		select {
		case serverErr := <-serverDone:
			require.NoError(t, serverErr)
		case <-time.After(5 * time.Second):
			require.Fail(t, "TCP/TLS server did not stop")
		}
	}()

	plaintextClient, err := dialPlain()
	require.NoError(t, err)
	defer func() { require.NoError(t, plaintextClient.Close()) }()
	protectedClient, err := dialProtected()
	require.NoError(t, err)
	defer func() { require.NoError(t, protectedClient.Close()) }()

	sendSuppressedRequest := func(cc *client.Conn) error {
		ctx, cancel := context.WithTimeout(context.Background(), 250*time.Millisecond)
		defer cancel()
		request, err := cc.NewGetRequest(ctx, "/oscore-noresponse")
		if err != nil {
			return err
		}
		request.SetOptionUint32(message.NoResponse, 2)
		defer cc.ReleaseMessage(request)
		_, err = cc.Do(request)
		return err
	}
	require.ErrorIs(t, sendSuppressedRequest(plaintextClient), context.DeadlineExceeded)
	select {
	case <-handled:
		t.Fatal("strict OSCORE policy dispatched a plaintext request")
	case <-time.After(30 * time.Millisecond):
	}

	require.ErrorIs(t, sendSuppressedRequest(protectedClient), context.DeadlineExceeded)
	select {
	case <-handled:
	case <-time.After(time.Second):
		t.Fatal("protected No-Response request was not dispatched")
	}
}

// An error that replaces a response that cannot be protected follows the
// No-Response option of the request (RFC 7967), as any other response does.
func TestOSCORENoResponseSuppressesReplacementError(t *testing.T) {
	listener, err := coapNet.NewTCPListener("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	server := tcp.NewServer(
		options.WithOSCORE(newTCPOSCOREProcessor(t, "server", "client", false)),
		options.WithHandlerFunc(func(w *responsewriter.ResponseWriter[*client.Conn], r *pool.Message) {
			if !r.HasOption(message.NoResponse) {
				assert.NoError(t, w.SetResponse(codes.Changed, message.TextPlain, nil))
				return
			}
			// OSCORE refuses this value.
			assert.NoError(t, w.SetResponse(codes.Content, message.TextPlain, nil, message.Option{ID: message.HopLimit, Value: []byte{0}}))
		}),
	)
	serverDone := make(chan error, 1)
	go func() { serverDone <- server.Serve(listener) }()
	t.Cleanup(func() {
		server.Stop()
		require.NoError(t, <-serverDone)
	})
	// The responses to a written request are for no Do, so the handler gets them.
	type answer struct {
		code  codes.Code
		token string
	}
	unmatched := make(chan answer, 2)
	cc, err := tcp.Dial(listener.Addr().String(),
		options.WithOSCORE(newTCPOSCOREProcessor(t, "client", "server", false)),
		options.WithHandlerFunc(func(_ *responsewriter.ResponseWriter[*client.Conn], r *pool.Message) {
			unmatched <- answer{code: r.Code(), token: string(r.Token())}
		}),
	)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, cc.Close()) })
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()

	// 4.xx and 5.xx. Only the first one still gets the 5.00.
	tokens := make([]string, 0, 2)
	for _, noResponse := range []uint32{8, 16} {
		request, errR := cc.NewGetRequest(ctx, "/")
		require.NoError(t, errR)
		tokens = append(tokens, string(request.Token()))
		request.SetOptionUint32(message.NoResponse, noResponse)
		require.NoError(t, cc.WriteMessage(request))
		cc.ReleaseMessage(request)
	}
	// The requests are answered in order.
	response, err := cc.Get(ctx, "/")
	require.NoError(t, err)
	require.Equal(t, codes.Changed, response.Code())
	cc.ReleaseMessage(response)
	select {
	case got := <-unmatched:
		require.Equal(t, answer{code: codes.InternalServerError, token: tokens[0]}, got)
	case <-ctx.Done():
		require.FailNow(t, "no response to the request that suppresses only 4.xx")
	}
	require.Empty(t, unmatched)
}

func TestOSCORETCPMultipleOutgoingContexts(t *testing.T) {
	listener, listenerErr := coapNet.NewTCPListener("tcp", "127.0.0.1:0")
	require.NoError(t, listenerErr)
	clientA, serverA := newTCPOSCOREContextPair(t, "ca", "sa")
	clientB, serverB := newTCPOSCOREContextPair(t, "cb", "sb")

	serverProcessor, err := oscore.NewProcessor(oscore.ProcessorConfig{
		Contexts: []*oscore.Context{serverA, serverB},
	})
	require.NoError(t, err)
	server := tcp.NewServer(
		options.WithOSCORE(serverProcessor),
		options.WithHandlerFunc(func(w *responsewriter.ResponseWriter[*client.Conn], req *pool.Message) {
			path, pathErr := req.Options().GetString(message.URIPath)
			if pathErr != nil {
				t.Errorf("get request path: %v", pathErr)
				return
			}
			if responseErr := w.SetResponse(codes.Content, message.TextPlain, bytes.NewReader([]byte(path))); responseErr != nil {
				t.Errorf("set content response: %v", responseErr)
			}
		}),
	)
	serverDone := make(chan error, 1)
	go func() { serverDone <- server.Serve(listener) }()
	defer func() {
		server.Stop()
		select {
		case serverErr := <-serverDone:
			require.NoError(t, serverErr)
		case <-time.After(5 * time.Second):
			require.Fail(t, "TCP multi-context server did not stop")
		}
	}()

	processor, err := oscore.NewProcessor(oscore.ProcessorConfig{
		Contexts: []*oscore.Context{clientA, clientB},
		OutgoingContextSelector: func(request message.Message, _ []*oscore.Context) (*oscore.Context, error) {
			path, pathErr := request.Options.GetString(message.URIPath)
			if pathErr != nil {
				return nil, pathErr
			}
			switch path {
			case "peer-a":
				return clientA, nil
			case "peer-b":
				return clientB, nil
			default:
				return nil, oscore.ErrNoSecurityContext
			}
		},
	})
	require.NoError(t, err)
	cc, err := tcp.Dial(listener.Addr().String(), options.WithOSCORE(processor))
	require.NoError(t, err)
	defer func() { require.NoError(t, cc.Close()) }()

	for _, path := range []string{"peer-a", "peer-b"} {
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		request, err := cc.NewGetRequest(ctx, "/"+path)
		require.NoError(t, err)
		response, err := cc.Do(request)
		cancel()
		require.NoError(t, err)
		require.Equal(t, codes.Content, response.Code())
		body, err := response.ReadBody()
		require.NoError(t, err)
		require.Equal(t, []byte(path), body)
		cc.ReleaseMessage(request)
		cc.ReleaseMessage(response)
	}
}

func TestOSCORETCPObserveNotificationsAndCancellation(t *testing.T) {
	listener, err := coapNet.NewTCPListener("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	masterSecret := []byte{1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11, 12, 13, 14, 15, 16}
	clientContext, err := oscore.NewContext(oscore.ContextConfig{
		UnsafeVolatileSenderSequence: true,
		AcceptReplayStateLoss:        true,
		MasterSecret:                 masterSecret,
		SenderID:                     []byte("client"),
		RecipientID:                  []byte("server"),
	})
	require.NoError(t, err)
	serverContext, err := oscore.NewContext(oscore.ContextConfig{
		UnsafeVolatileSenderSequence: true,
		AcceptReplayStateLoss:        true,
		MasterSecret:                 masterSecret,
		SenderID:                     []byte("server"),
		RecipientID:                  []byte("client"),
		SenderSequenceNumber:         0xffffff,
	})
	require.NoError(t, err)
	serverProcessor, err := oscore.NewProcessor(oscore.ProcessorConfig{Contexts: []*oscore.Context{serverContext}})
	require.NoError(t, err)
	sendNotifications := make(chan struct{})
	notificationsSent := make(chan error, 1)
	server := tcp.NewServer(
		options.WithOSCORE(serverProcessor),
		options.WithHandlerFunc(func(w *responsewriter.ResponseWriter[*client.Conn], req *pool.Message) {
			observe, observeErr := req.Observe()
			if observeErr != nil {
				t.Errorf("get Observe request option: %v", observeErr)
				return
			}
			switch observe {
			case 0:
				if responseErr := w.SetResponse(codes.Content, message.TextPlain, bytes.NewReader([]byte("initial"))); responseErr != nil {
					t.Errorf("set initial response: %v", responseErr)
					return
				}
				w.Message().SetObserve(0)
				cc, token := w.Conn(), append(message.Token(nil), req.Token()...)
				go func() {
					<-sendNotifications
					for sequence := uint32(1); sequence <= 2; sequence++ {
						notification := cc.AcquireMessage(cc.Context())
						notification.SetCode(codes.Content)
						notification.SetToken(token)
						notification.SetObserve(sequence)
						notification.SetBody(bytes.NewReader([]byte(fmt.Sprintf("notification-%d", sequence))))
						writeErr := cc.WriteMessage(notification)
						cc.ReleaseMessage(notification)
						if writeErr != nil {
							notificationsSent <- fmt.Errorf("write Observe notification: %w", writeErr)
							return
						}
					}
					notificationsSent <- nil
				}()
			case 1:
				if responseErr := w.SetResponse(codes.Content, message.TextPlain, nil); responseErr != nil {
					t.Errorf("set cancellation response: %v", responseErr)
				}
			default:
				t.Errorf("unexpected Observe value %d", observe)
			}
		}),
	)
	serverDone := make(chan error, 1)
	go func() { serverDone <- server.Serve(listener) }()
	defer func() {
		server.Stop()
		select {
		case serverErr := <-serverDone:
			require.NoError(t, serverErr)
		case <-time.After(5 * time.Second):
			require.Fail(t, "TCP Observe server did not stop")
		}
	}()

	processor, err := oscore.NewProcessor(oscore.ProcessorConfig{Contexts: []*oscore.Context{clientContext}})
	require.NoError(t, err)
	cc, err := tcp.Dial(listener.Addr().String(), options.WithOSCORE(processor))
	require.NoError(t, err)
	defer func() { require.NoError(t, cc.Close()) }()

	type observedResponse struct {
		body     string
		sequence uint64
		ok       bool
	}
	received := make(chan observedResponse, 3)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	observation, err := cc.Observe(ctx, "/oscore-observe", func(response *pool.Message) {
		body, readErr := response.ReadBody()
		if readErr != nil {
			t.Errorf("read Observe response: %v", readErr)
			return
		}
		if response.HasOption(message.OSCORE) {
			t.Errorf("Observe callback received an OSCORE envelope")
		}
		sequence, ok := observationNet.AuthenticatedSequenceNumber(response.Context())
		received <- observedResponse{body: string(body), sequence: sequence, ok: ok}
	})
	require.NoError(t, err)
	waitForResponse := func(expected string, sequence uint64) {
		t.Helper()
		for {
			select {
			case response := <-received:
				require.Equal(t, expected, response.body)
				require.True(t, response.ok)
				require.Equal(t, sequence, response.sequence)
				return
			case sendErr := <-notificationsSent:
				if sendErr != nil {
					require.NoError(t, sendErr)
				}
				notificationsSent = nil
			case <-ctx.Done():
				select {
				case sendErr := <-notificationsSent:
					if sendErr != nil {
						require.NoError(t, sendErr)
					}
				default:
				}
				t.Fatalf("timed out waiting for Observe body %q: %v", expected, ctx.Err())
			}
		}
	}
	waitForResponse("initial", 0xffffff)
	close(sendNotifications)
	waitForResponse("notification-1", 0x1000000)
	waitForResponse("notification-2", 0x1000001)
	if notificationsSent != nil {
		select {
		case sendErr := <-notificationsSent:
			require.NoError(t, sendErr)
		case <-ctx.Done():
			t.Fatalf("TCP Observe notifications were not written before deadline: %v", ctx.Err())
		}
	}
	require.NoError(t, observation.Cancel(ctx))
}

func TestOSCORETLSObserveNotificationsAndCancellation(t *testing.T) {
	serverConfig, clientConfig, _, tlsConfigErr := createTLSConfig()
	require.NoError(t, tlsConfigErr)
	listener, listenerErr := coapNet.NewTLSListener("tcp", "127.0.0.1:0", serverConfig)
	require.NoError(t, listenerErr)
	sendNotification := make(chan struct{}, 1)
	cancelReceived := make(chan struct{}, 1)
	server := tcp.NewServer(
		options.WithOSCORE(newTCPOSCOREProcessor(t, "server", "client", false)),
		options.WithHandlerFunc(func(w *responsewriter.ResponseWriter[*client.Conn], req *pool.Message) {
			observe, observeErr := req.Observe()
			if observeErr != nil {
				t.Errorf("get Observe request option: %v", observeErr)
				return
			}
			switch observe {
			case 0:
				if err := w.SetResponse(codes.Content, message.TextPlain, bytes.NewReader([]byte("initial"))); err != nil {
					t.Errorf("set initial response: %v", err)
					return
				}
				w.Message().SetObserve(0)
				cc, token := w.Conn(), append(message.Token(nil), req.Token()...)
				go func() {
					<-sendNotification
					notification := cc.AcquireMessage(cc.Context())
					notification.SetCode(codes.Content)
					notification.SetToken(token)
					notification.SetObserve(1)
					notification.SetBody(bytes.NewReader([]byte("notification")))
					err := cc.WriteMessage(notification)
					cc.ReleaseMessage(notification)
					if err != nil {
						t.Errorf("write Observe notification: %v", err)
					}
				}()
			case 1:
				cancelReceived <- struct{}{}
				if err := w.SetResponse(codes.Content, message.TextPlain, nil); err != nil {
					t.Errorf("set cancellation response: %v", err)
				}
			default:
				t.Errorf("unexpected Observe value %d", observe)
			}
		}),
	)
	serverDone := make(chan error, 1)
	go func() { serverDone <- server.Serve(listener) }()
	defer func() {
		server.Stop()
		select {
		case err := <-serverDone:
			require.NoError(t, err)
		case <-time.After(5 * time.Second):
			require.Fail(t, "TLS Observe server did not stop")
		}
	}()

	cc, err := tcp.Dial(
		listener.Addr().String(),
		options.WithTLS(clientConfig),
		options.WithOSCORE(newTCPOSCOREProcessor(t, "client", "server", false)),
	)
	require.NoError(t, err)
	defer func() { require.NoError(t, cc.Close()) }()

	received := make(chan string, 2)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	observation, err := cc.Observe(ctx, "/oscore-observe", func(response *pool.Message) {
		body, readErr := response.ReadBody()
		if readErr != nil {
			t.Errorf("read Observe response: %v", readErr)
			return
		}
		if response.HasOption(message.OSCORE) {
			t.Errorf("Observe callback received an OSCORE envelope")
		}
		received <- string(body)
	})
	require.NoError(t, err)
	receive := func(want string) {
		t.Helper()
		select {
		case got := <-received:
			require.Equal(t, want, got)
		case <-ctx.Done():
			require.FailNow(t, "timed out waiting for TLS Observe response", "wanted %q", want)
		}
	}
	receive("initial")
	sendNotification <- struct{}{}
	receive("notification")
	if err := observation.Cancel(ctx); err != nil {
		select {
		case <-cancelReceived:
			require.NoError(t, err, "cancellation request reached the server")
		default:
			require.NoError(t, err, "cancellation request did not reach the server")
		}
	}
}

func TestOSCORETCPClassicBlockwise(t *testing.T) {
	listener, listenerErr := coapNet.NewTCPListener("tcp", "127.0.0.1:0")
	require.NoError(t, listenerErr)
	requestBody := bytes.Repeat([]byte("request-block-"), 500)
	responseBody := bytes.Repeat([]byte("response-block-"), 500)
	server := tcp.NewServer(
		options.WithOSCORE(newTCPOSCOREProcessor(t, "server", "client", false)),
		options.WithBlockwise(true, blockwise.SZX1024, 5*time.Second),
		options.WithHandlerFunc(func(w *responsewriter.ResponseWriter[*client.Conn], req *pool.Message) {
			got, readErr := req.ReadBody()
			if readErr != nil {
				t.Errorf("read assembled request: %v", readErr)
				return
			}
			if !bytes.Equal(requestBody, got) {
				t.Errorf("request body length %d, want %d", len(got), len(requestBody))
			}
			if err := w.SetResponse(codes.Changed, message.AppOctets, bytes.NewReader(responseBody)); err != nil {
				t.Errorf("set response body: %v", err)
			}
		}),
	)
	serverDone := make(chan error, 1)
	go func() { serverDone <- server.Serve(listener) }()
	defer func() {
		server.Stop()
		select {
		case err := <-serverDone:
			require.NoError(t, err)
		case <-time.After(5 * time.Second):
			require.Fail(t, "TCP blockwise server did not stop")
		}
	}()

	cc, err := tcp.Dial(listener.Addr().String(),
		options.WithOSCORE(newTCPOSCOREProcessor(t, "client", "server", false)),
		options.WithBlockwise(true, blockwise.SZX1024, 5*time.Second),
	)
	require.NoError(t, err)
	defer func() { require.NoError(t, cc.Close()) }()

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	request, err := cc.NewPutRequest(ctx, "/oscore-blockwise", message.AppOctets, bytes.NewReader(requestBody))
	require.NoError(t, err)
	defer cc.ReleaseMessage(request)
	response, err := cc.Do(request)
	require.NoError(t, err)
	defer cc.ReleaseMessage(response)
	require.Equal(t, codes.Changed, response.Code())
	got, err := response.ReadBody()
	require.NoError(t, err)
	require.Equal(t, responseBody, got)
}

// A CSM is not protected by OSCORE, so the two peers may not agree on who
// announced block-wise transfer: a body sent in blocks is still whole.
func TestOSCORETCPCSMAtOnePeerKeepsBodiesWhole(t *testing.T) {
	csm := []byte{0x10, 0xe1, 0x40} // Block-Wise-Transfer
	body := bytes.Repeat([]byte("0123456789"), 300)
	for _, toClient := range []bool{true, false} {
		t.Run(fmt.Sprintf("to client %t", toClient), func(t *testing.T) {
			listener, err := coapNet.NewTCPListener("tcp", "127.0.0.1:0")
			require.NoError(t, err)
			server := tcp.NewServer(
				options.WithOSCORE(newTCPOSCOREProcessor(t, "server", "client", false)),
				options.WithOnNewConn(func(cc *client.Conn) {
					if toClient {
						_, errW := cc.NetConn().Write(csm)
						assert.NoError(t, errW)
					}
				}),
				options.WithHandlerFunc(func(w *responsewriter.ResponseWriter[*client.Conn], r *pool.Message) {
					if r.Code() == codes.GET {
						_ = w.SetResponse(codes.Content, message.TextPlain, bytes.NewReader(body))
						if observe, errO := r.Observe(); errO == nil && observe == 0 {
							w.Message().SetObserve(2)
						}
						return
					}
					got, _ := r.ReadBody()
					assert.Equal(t, body, got)
					_ = w.SetResponse(codes.Changed, message.TextPlain, bytes.NewReader(got))
				}),
			)
			serverDone := make(chan error, 1)
			go func() { serverDone <- server.Serve(listener) }()
			defer func() {
				server.Stop()
				require.NoError(t, <-serverDone)
			}()
			conn, err := tcp.Dial(listener.Addr().String(), options.WithOSCORE(newTCPOSCOREProcessor(t, "client", "server", false)))
			require.NoError(t, err)
			defer func() { _ = conn.Close() }()
			if !toClient {
				_, err = conn.NetConn().Write(csm)
				require.NoError(t, err)
			}
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			// The Pong comes after the CSM.
			require.NoError(t, conn.Ping(ctx))

			resp, err := conn.Post(ctx, "/a", message.TextPlain, bytes.NewReader(body))
			require.NoError(t, err)
			require.Equal(t, codes.Changed, resp.Code())
			got, err := resp.ReadBody()
			require.NoError(t, err)
			require.Equal(t, body, got)

			resp, err = conn.Get(ctx, "/a")
			require.NoError(t, err)
			got, err = resp.ReadBody()
			require.NoError(t, err)
			require.Equal(t, body, got)

			notifications := make(chan []byte, 1)
			_, err = conn.Observe(ctx, "/a", func(r *pool.Message) {
				got, errR := r.ReadBody()
				assert.NoError(t, errR)
				notifications <- got
			})
			require.NoError(t, err)
			require.Equal(t, body, <-notifications)
		})
	}
}

func TestOSCORETLSExchange(t *testing.T) {
	serverConfig, clientConfig, _, tlsConfigErr := createTLSConfig()
	require.NoError(t, tlsConfigErr)
	listener, listenerErr := coapNet.NewTLSListener("tcp", "127.0.0.1:0", serverConfig)
	require.NoError(t, listenerErr)
	server := tcp.NewServer(
		options.WithOSCORE(newTCPOSCOREProcessor(t, "server", "client", true)),
		options.WithHandlerFunc(func(w *responsewriter.ResponseWriter[*client.Conn], _ *pool.Message) {
			if err := w.SetResponse(codes.Content, message.TextPlain, bytes.NewReader([]byte("ok"))); err != nil {
				t.Errorf("set content response: %v", err)
			}
		}),
	)
	serverDone := make(chan error, 1)
	go func() { serverDone <- server.Serve(listener) }()
	defer func() {
		server.Stop()
		select {
		case err := <-serverDone:
			require.NoError(t, err)
		case <-time.After(5 * time.Second):
			require.Fail(t, "TLS server did not stop")
		}
	}()

	secureClient, err := tcp.Dial(
		listener.Addr().String(),
		options.WithTLS(clientConfig),
		options.WithOSCORE(newTCPOSCOREProcessor(t, "client", "server", true)),
	)
	require.NoError(t, err)
	defer func() { require.NoError(t, secureClient.Close()) }()
	plaintextClient, err := tcp.Dial(listener.Addr().String(), options.WithTLS(clientConfig))
	require.NoError(t, err)
	defer func() { require.NoError(t, plaintextClient.Close()) }()
	assertTCPGetResponse(t, secureClient)
	assertTCPGetResponse(t, plaintextClient)
}

func assertTCPGetResponse(t *testing.T, cc *client.Conn) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	request, err := cc.NewGetRequest(ctx, "/oscore")
	require.NoError(t, err)
	defer cc.ReleaseMessage(request)
	response, err := cc.Do(request)
	require.NoError(t, err)
	defer cc.ReleaseMessage(response)
	require.Equal(t, codes.Content, response.Code())
	require.False(t, response.HasOption(message.OSCORE))
	body, err := response.ReadBody()
	require.NoError(t, err)
	require.Equal(t, []byte("ok"), body)
}

func newTCPOSCOREProcessor(t *testing.T, senderID, recipientID string, allowPlaintext bool) *oscore.Processor {
	t.Helper()
	securityContext, err := oscore.NewContext(oscore.ContextConfig{
		UnsafeVolatileSenderSequence: true,
		AcceptReplayStateLoss:        true,
		MasterSecret:                 []byte{1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11, 12, 13, 14, 15, 16},
		SenderID:                     []byte(senderID),
		RecipientID:                  []byte(recipientID),
	})
	require.NoError(t, err)
	policy := oscore.PlaintextDisabled
	if allowPlaintext {
		policy = oscore.PlaintextAllowed
	}
	processor, err := oscore.NewProcessor(oscore.ProcessorConfig{
		Contexts:        []*oscore.Context{securityContext},
		PlaintextPolicy: policy,
	})
	require.NoError(t, err)
	return processor
}

func newTCPOSCOREContextPair(t *testing.T, clientID, serverID string) (*oscore.Context, *oscore.Context) {
	t.Helper()
	masterSecret := []byte{1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11, 12, 13, 14, 15, 16}
	clientContext, err := oscore.NewContext(oscore.ContextConfig{
		UnsafeVolatileSenderSequence: true,
		AcceptReplayStateLoss:        true,
		MasterSecret:                 masterSecret,
		SenderID:                     []byte(clientID),
		RecipientID:                  []byte(serverID),
	})
	require.NoError(t, err)
	serverContext, err := oscore.NewContext(oscore.ContextConfig{
		UnsafeVolatileSenderSequence: true,
		AcceptReplayStateLoss:        true,
		MasterSecret:                 masterSecret,
		SenderID:                     []byte(serverID),
		RecipientID:                  []byte(clientID),
	})
	require.NoError(t, err)
	return clientContext, serverContext
}

// TestOSCOREStrictPolicyRejectsPlaintextOfAnyNonResponseCode checks that over
// TCP every received message that is not a response, an assigned signal or
// Empty is subject to oscore.PlaintextDisabled: requests with an unassigned
// method code and messages of the reserved classes reach the handler, so they
// must not get there in plaintext.
func TestOSCOREStrictPolicyRejectsPlaintextOfAnyNonResponseCode(t *testing.T) {
	listener, err := coapNet.NewTCPListener("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	var handled atomic.Int32
	serverErrors := make(chan error, 8)
	server := tcp.NewServer(
		options.WithOSCORE(newTCPOSCOREProcessor(t, "server", "client", false)),
		options.WithErrors(func(err error) {
			select {
			case serverErrors <- err:
			default:
			}
		}),
		options.WithHandlerFunc(func(w *responsewriter.ResponseWriter[*client.Conn], _ *pool.Message) {
			handled.Add(1)
			if errS := w.SetResponse(codes.Content, message.TextPlain, bytes.NewReader([]byte("secret"))); errS != nil {
				t.Errorf("cannot set response: %v", errS)
			}
		}),
	)
	serverDone := make(chan error, 1)
	go func() { serverDone <- server.Serve(listener) }()
	defer func() {
		server.Stop()
		select {
		case serverErr := <-serverDone:
			require.NoError(t, serverErr)
		case <-time.After(5 * time.Second):
			require.Fail(t, "strict OSCORE server did not stop")
		}
	}()

	rawClient, err := tcp.Dial(listener.Addr().String())
	require.NoError(t, err)
	defer func() { require.NoError(t, rawClient.Close()) }()
	for i, code := range []codes.Code{
		codes.GET,
		codes.IPATCH + 1, // 0.08, unassigned method
		31,               // 0.31
		32,               // 1.00, reserved class
		192,              // 6.00, reserved class
		234,              // 7.10, unassigned signal
	} {
		t.Run(code.String(), func(t *testing.T) {
			request := rawClient.AcquireMessage(context.Background())
			defer rawClient.ReleaseMessage(request)
			request.SetCode(code)
			request.SetToken(message.Token{byte(i + 1)})
			require.NoError(t, request.SetPath("/secret"))
			require.NoError(t, rawClient.WriteMessage(request))

			select {
			case serverErr := <-serverErrors:
				require.ErrorIs(t, serverErr, oscore.ErrPlaintextDisabled)
			case <-time.After(2 * time.Second):
				require.Fail(t, "strict OSCORE policy did not reject the plaintext message")
			}
			require.Zero(t, handled.Load(), "plaintext message reached the application")
		})
	}
	t.Run("Empty with content", func(t *testing.T) {
		// An Empty message is ignored (RFC 8323 section 3.4), whatever it
		// carries.
		msg := rawClient.AcquireMessage(context.Background())
		defer rawClient.ReleaseMessage(msg)
		msg.SetCode(codes.Empty)
		require.NoError(t, msg.SetPath("/secret"))
		msg.SetBody(bytes.NewReader([]byte("payload")))
		require.NoError(t, rawClient.WriteMessage(msg))
		// A handler started for the message would run by now.
		require.Never(t, func() bool { return handled.Load() != 0 }, 200*time.Millisecond, 10*time.Millisecond,
			"an Empty message reached the application")
	})
	t.Run("unsolicited response", func(t *testing.T) {
		// A plaintext response to no request of the server would reach the
		// handler of requests.
		msg := rawClient.AcquireMessage(context.Background())
		defer rawClient.ReleaseMessage(msg)
		msg.SetCode(codes.Content)
		msg.SetToken(message.Token{0x77})
		require.NoError(t, msg.SetPath("/secret"))
		require.NoError(t, rawClient.WriteMessage(msg))
		select {
		case serverErr := <-serverErrors:
			require.ErrorIs(t, serverErr, oscore.ErrOSCORERequired)
		case <-time.After(2 * time.Second):
			require.Fail(t, "the unsolicited plaintext response was not rejected")
		}
		require.Zero(t, handled.Load(), "a plaintext response reached the application")
	})
	t.Run("signals", func(t *testing.T) {
		// Signals are not requests: a Ping is answered.
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		require.NoError(t, rawClient.Ping(ctx))
		select {
		case serverErr := <-serverErrors:
			require.Fail(t, "unexpected server error", "%v", serverErr)
		default:
		}
		require.Zero(t, handled.Load())
	})
}

// TestOSCOREPlaintextPolicyAcceptsUnsolicitedResponse checks that only an
// endpoint with PlaintextDisabled refuses a plaintext response that answers no
// request: one that allows plaintext takes it as before.
func TestOSCOREPlaintextPolicyAcceptsUnsolicitedResponse(t *testing.T) {
	listener, err := coapNet.NewTCPListener("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	serverErrors := make(chan error, 8)
	handled := make(chan codes.Code, 1)
	server := tcp.NewServer(
		options.WithOSCORE(newTCPOSCOREProcessor(t, "server", "client", true)),
		options.WithErrors(func(err error) {
			select {
			case serverErrors <- err:
			default:
			}
		}),
		options.WithHandlerFunc(func(_ *responsewriter.ResponseWriter[*client.Conn], r *pool.Message) {
			select {
			case handled <- r.Code():
			default:
			}
		}),
	)
	serverDone := make(chan error, 1)
	go func() { serverDone <- server.Serve(listener) }()
	defer func() {
		server.Stop()
		select {
		case serverErr := <-serverDone:
			require.NoError(t, serverErr)
		case <-time.After(5 * time.Second):
			require.Fail(t, "OSCORE server did not stop")
		}
	}()
	rawClient, err := tcp.Dial(listener.Addr().String())
	require.NoError(t, err)
	defer func() { require.NoError(t, rawClient.Close()) }()

	msg := rawClient.AcquireMessage(context.Background())
	defer rawClient.ReleaseMessage(msg)
	msg.SetCode(codes.Content)
	msg.SetToken(message.Token{0x77})
	require.NoError(t, rawClient.WriteMessage(msg))
	select {
	case code := <-handled:
		require.Equal(t, codes.Content, code)
	case serverErr := <-serverErrors:
		require.Fail(t, "the plaintext response was rejected", "%v", serverErr)
	case <-time.After(2 * time.Second):
		require.Fail(t, "the plaintext response was not handled")
	}
}

// TestOSCORERefusesToSendRequestOfUnassignedMethodCode checks that a request
// with an unassigned method code is not sent in plaintext by an endpoint with
// OSCORE: OSCORE protects only GET..iPATCH, so such a request fails, as does
// a message whose code has a reserved class.
func TestOSCORERefusesToSendRequestOfUnassignedMethodCode(t *testing.T) {
	listener, err := coapNet.NewTCPListener("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	var handled atomic.Int32
	server := tcp.NewServer(
		options.WithOSCORE(newTCPOSCOREProcessor(t, "server", "client", true)),
		options.WithHandlerFunc(func(w *responsewriter.ResponseWriter[*client.Conn], _ *pool.Message) {
			handled.Add(1)
			if errS := w.SetResponse(codes.Content, message.TextPlain, nil); errS != nil {
				t.Errorf("cannot set response: %v", errS)
			}
		}),
	)
	serverDone := make(chan error, 1)
	go func() { serverDone <- server.Serve(listener) }()
	defer func() {
		server.Stop()
		select {
		case serverErr := <-serverDone:
			require.NoError(t, serverErr)
		case <-time.After(5 * time.Second):
			require.Fail(t, "OSCORE server did not stop")
		}
	}()

	cc, err := tcp.Dial(listener.Addr().String(),
		options.WithOSCORE(newTCPOSCOREProcessor(t, "client", "server", false)))
	require.NoError(t, err)
	defer func() { require.NoError(t, cc.Close()) }()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	// A protected request that is answered shows that the server runs.
	_, err = cc.Get(ctx, "/ready")
	require.NoError(t, err)
	for _, code := range []codes.Code{
		codes.IPATCH + 1, // 0.08, unassigned method
		32,               // 1.00, reserved class
		192,              // 6.00, reserved class
	} {
		request, errR := cc.NewGetRequest(ctx, "/secret")
		require.NoError(t, errR)
		request.SetCode(code)
		require.ErrorIs(t, cc.WriteMessage(request), oscore.ErrInvalidOSCOREMessage)
		cc.ReleaseMessage(request)
	}
	// The server handles the requests of the connection in order, so none of
	// the refused messages arrived if only the next one is handled.
	_, err = cc.Get(ctx, "/sync")
	require.NoError(t, err)
	require.EqualValues(t, 2, handled.Load(), "a refused message was sent in plaintext")
}

// TestReservedClassReplyIsReplacedAndConnectionGoesOn checks over TCP that a
// handler reply with a code of a reserved class, which is not a response, is
// reported and replaced with 5.00, and that the connection keeps serving
// requests.
func TestReservedClassReplyIsReplacedAndConnectionGoesOn(t *testing.T) {
	listener, err := coapNet.NewTCPListener("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	serverErrors := make(chan error, 8)
	server := tcp.NewServer(
		options.WithErrors(func(err error) {
			select {
			case serverErrors <- err:
			default:
			}
		}),
		options.WithHandlerFunc(func(w *responsewriter.ResponseWriter[*client.Conn], r *pool.Message) {
			path, errP := r.Path()
			if errP != nil {
				t.Errorf("cannot get path: %v", errP)
				return
			}
			code := codes.Content
			var body io.ReadSeeker
			if path == "/reserved" {
				// Large enough for a block-wise transfer, which must not
				// start: the 5.00 that replaces it has no payload.
				code = codes.Code(32)
				body = bytes.NewReader(bytes.Repeat([]byte("r"), 4096))
			}
			if errS := w.SetResponse(code, message.TextPlain, body); errS != nil {
				t.Errorf("cannot set response: %v", errS)
			}
		}),
	)
	serverDone := make(chan error, 1)
	go func() { serverDone <- server.Serve(listener) }()
	defer func() {
		server.Stop()
		select {
		case serverErr := <-serverDone:
			require.NoError(t, serverErr)
		case <-time.After(5 * time.Second):
			require.Fail(t, "server did not stop")
		}
	}()
	cc, err := tcp.Dial(listener.Addr().String())
	require.NoError(t, err)
	defer func() { require.NoError(t, cc.Close()) }()

	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	resp, err := cc.Get(ctx, "/ok")
	require.NoError(t, err)
	require.Equal(t, codes.Content, resp.Code())
	cc.ReleaseMessage(resp)

	ctxReserved, cancelReserved := context.WithTimeout(context.Background(), time.Second)
	defer cancelReserved()
	resp, err = cc.Get(ctxReserved, "/reserved")
	require.NoError(t, err)
	require.Equal(t, codes.InternalServerError, resp.Code())
	cc.ReleaseMessage(resp)
	select {
	case serverErr := <-serverErrors:
		require.ErrorContains(t, serverErr, "a response needs a response code")
	case <-time.After(2 * time.Second):
		require.Fail(t, "the reserved-class reply was not reported")
	}

	// A message of a reserved class reaches the handler as a request, as the
	// session classifies it: the handler answers it as any request.
	for _, tc := range []struct {
		path string
		want codes.Code
	}{
		{path: "/ok", want: codes.Content},
		{path: "/reserved", want: codes.InternalServerError},
	} {
		ctxR, cancelR := context.WithTimeout(context.Background(), time.Second)
		req, errR := cc.NewGetRequest(ctxR, tc.path)
		require.NoError(t, errR)
		req.SetCode(codes.Code(32))
		resp, err = cc.Do(req)
		cc.ReleaseMessage(req)
		cancelR()
		require.NoError(t, err, tc.path)
		require.Equal(t, tc.want, resp.Code(), tc.path)
		cc.ReleaseMessage(resp)
	}

	// Like a GET, a message of a reserved class with an unrecognized critical
	// option gets 4.02 Bad Option and does not reach the handler.
	ctxB, cancelB := context.WithTimeout(context.Background(), time.Second)
	defer cancelB()
	req, err := cc.NewGetRequest(ctxB, "/ok")
	require.NoError(t, err)
	req.SetCode(codes.Code(32))
	req.SetOptionBytes(99, []byte{0x01})
	resp, err = cc.Do(req)
	cc.ReleaseMessage(req)
	require.NoError(t, err)
	require.Equal(t, codes.BadOption, resp.Code())
	cc.ReleaseMessage(resp)

	// The connection goes on.
	ctx2, cancel2 := context.WithTimeout(context.Background(), time.Second)
	defer cancel2()
	resp, err = cc.Get(ctx2, "/ok")
	require.NoError(t, err)
	require.Equal(t, codes.Content, resp.Code())
	cc.ReleaseMessage(resp)
}
