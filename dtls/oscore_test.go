package dtls_test

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"slices"
	"sync/atomic"
	"testing"
	"time"

	piondtls "github.com/pion/dtls/v3"
	"github.com/plgd-dev/go-coap/v3/dtls"
	"github.com/plgd-dev/go-coap/v3/message"
	"github.com/plgd-dev/go-coap/v3/message/codes"
	"github.com/plgd-dev/go-coap/v3/message/noresponse"
	"github.com/plgd-dev/go-coap/v3/message/pool"
	coapNet "github.com/plgd-dev/go-coap/v3/net"
	"github.com/plgd-dev/go-coap/v3/net/blockwise"
	"github.com/plgd-dev/go-coap/v3/net/oscore"
	"github.com/plgd-dev/go-coap/v3/net/responsewriter"
	"github.com/plgd-dev/go-coap/v3/options"
	"github.com/plgd-dev/go-coap/v3/options/config"
	"github.com/plgd-dev/go-coap/v3/udp/client"
	"github.com/stretchr/testify/require"
)

func TestOSCOREDTLSErrorResponseIsUnprotectedAndDoesNotReachHandler(t *testing.T) {
	listener, err := coapNet.NewDTLSListener("udp", "127.0.0.1:0", testOSCOREDTLSServerOptions())
	require.NoError(t, err)
	var handled atomic.Int32
	serverErrors := make(chan error, 4)
	server := dtls.NewServer(
		options.WithOSCORE(newDTLSOSCOREProcessor(t, "server", "other", false)),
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
			require.Fail(t, "DTLS OSCORE-error server did not stop")
		}
	}()

	cc, err := dtls.Dial(listener.Addr().String(), testOSCOREDTLSClientOptions(),
		options.WithOSCORE(newDTLSOSCOREProcessor(t, "client", "server", false)))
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
		require.FailNow(t, "DTLS server did not report original OSCORE processing error")
	}
}

func TestOSCOREDTLSAuthenticationFailureDoesNotPoisonSession(t *testing.T) {
	listener, err := coapNet.NewDTLSListener("udp", "127.0.0.1:0", testOSCOREDTLSServerOptions())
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
	})
	require.NoError(t, err)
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
	server := dtls.NewServer(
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
			require.Fail(t, "DTLS OSCORE server did not stop")
		}
	}()

	cc, err := dtls.Dial(listener.Addr().String(), testOSCOREDTLSClientOptions(),
		options.WithOSCORE(clientProcessor))
	require.NoError(t, err)
	defer func() { require.NoError(t, cc.Close()) }()
	protected, _, err := clientContext.ProtectRequest(message.Message{
		Code: codes.GET, Type: message.Confirmable, MessageID: 0x7171, Token: message.Token{0x71},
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

func TestOSCOREDTLSExchange(t *testing.T) {
	serverDTLSConfig := testOSCOREDTLSServerOptions()
	listener, listenerErr := coapNet.NewDTLSListener("udp", "127.0.0.1:0", serverDTLSConfig)
	require.NoError(t, listenerErr)
	server := dtls.NewServer(
		options.WithOSCORE(newDTLSOSCOREProcessor(t, "server", "client", true)),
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
		case err := <-serverDone:
			require.NoError(t, err)
		case <-time.After(5 * time.Second):
			require.Fail(t, "DTLS server did not stop")
		}
	}()

	secureClient, err := dtls.Dial(
		listener.Addr().String(),
		testOSCOREDTLSClientOptions(),
		options.WithOSCORE(newDTLSOSCOREProcessor(t, "client", "server", true)),
	)
	require.NoError(t, err)
	defer func() { require.NoError(t, secureClient.Close()) }()
	plaintextClient, err := dtls.Dial(listener.Addr().String(), testOSCOREDTLSClientOptions())
	require.NoError(t, err)
	defer func() { require.NoError(t, plaintextClient.Close()) }()

	for _, cc := range []*client.Conn{secureClient, plaintextClient} {
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		request, err := cc.NewGetRequest(ctx, "/oscore")
		require.NoError(t, err)
		response, err := cc.Do(request)
		cancel()
		require.NoError(t, err)
		require.Equal(t, codes.Content, response.Code())
		require.False(t, response.HasOption(message.OSCORE))
		body, err := response.ReadBody()
		require.NoError(t, err)
		require.Equal(t, []byte("ok"), body)
		cc.ReleaseMessage(request)
		cc.ReleaseMessage(response)
	}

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

func TestOSCOREOuterBlockwiseDTLSExchange(t *testing.T) {
	listener, err := coapNet.NewDTLSListener("udp", "127.0.0.1:0", testOSCOREDTLSServerOptions())
	require.NoError(t, err)
	payload := bytes.Repeat([]byte("dtls-outer-blockwise-"), 384)
	var handlerCalls atomic.Int32
	server := dtls.NewServer(
		options.WithOSCORE(newDTLSOSCOREProcessor(t, "server", "client")),
		options.WithOSCOREOuterBlockwise(),
		options.WithHandlerFunc(func(w *responsewriter.ResponseWriter[*client.Conn], req *pool.Message) {
			handlerCalls.Add(1)
			if req.HasOption(message.OSCORE) || req.HasOption(message.Block1) || req.HasOption(message.Block2) {
				t.Errorf("handler received outer OSCORE or Blockwise options: %v", req.Options())
				return
			}
			body, readErr := req.ReadBody()
			if readErr != nil {
				t.Errorf("read reassembled DTLS OSCORE request body: %v", readErr)
				return
			}
			if !bytes.Equal(body, payload) {
				t.Errorf("request body length %d, want %d", len(body), len(payload))
				return
			}
			if responseErr := w.SetResponse(codes.Content, message.AppOctets, bytes.NewReader(payload)); responseErr != nil {
				t.Errorf("set large DTLS OSCORE response: %v", responseErr)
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
			require.Fail(t, "DTLS Outer Blockwise server did not stop")
		}
	}()

	cc, err := dtls.Dial(
		listener.Addr().String(),
		testOSCOREDTLSClientOptions(),
		options.WithOSCORE(newDTLSOSCOREProcessor(t, "client", "server")),
		options.WithOSCOREOuterBlockwise(),
	)
	require.NoError(t, err)
	defer func() { require.NoError(t, cc.Close()) }()

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	request, err := cc.NewPostRequest(ctx, "/outer-blockwise", message.AppOctets, bytes.NewReader(payload))
	require.NoError(t, err)
	defer cc.ReleaseMessage(request)
	response, err := cc.Do(request)
	require.NoError(t, err)
	defer cc.ReleaseMessage(response)
	require.Equal(t, codes.Content, response.Code())
	body, err := response.ReadBody()
	require.NoError(t, err)
	require.Equal(t, payload, body)
	require.False(t, response.HasOption(message.OSCORE))
	require.False(t, response.HasOption(message.Block2))
	require.EqualValues(t, 1, handlerCalls.Load(),
		"the multi-fragment Outer Block1 upload must reassemble once; each OSCORE fragment advances the authenticated Partial IV")
}

func TestOSCOREOuterBlockwiseDTLSRejectsAuthenticationFailureDuringTransfer(t *testing.T) {
	listener, err := coapNet.NewDTLSListener("udp", "127.0.0.1:0", testOSCOREDTLSServerOptions())
	require.NoError(t, err)
	masterSecret := []byte("DTLS outer blockwise authentication failure")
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
	})
	require.NoError(t, err)
	serverProcessor, err := oscore.NewProcessor(oscore.ProcessorConfig{Contexts: []*oscore.Context{serverContext}})
	require.NoError(t, err)
	var handled atomic.Int32
	serverErrors := make(chan error, 8)
	processedBlocks := make(chan int32, 1)
	server := dtls.NewServer(
		options.WithOSCORE(serverProcessor),
		options.WithOSCOREOuterBlockwise(),
		options.WithProcessReceivedMessageFunc(func(req *pool.Message, cc *client.Conn, handler config.HandlerFunc[*client.Conn]) {
			mid := req.MessageID()
			cc.ProcessReceivedMessageWithHandler(req, handler)
			select {
			case processedBlocks <- mid:
			case <-cc.Context().Done():
			}
		}),
		options.WithErrors(func(err error) {
			select {
			case serverErrors <- err:
			default:
			}
		}),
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
			require.Fail(t, "DTLS Outer Blockwise OSCORE server did not stop")
		}
	}()

	cc, err := dtls.Dial(listener.Addr().String(), testOSCOREDTLSClientOptions())
	require.NoError(t, err)
	defer func() { require.NoError(t, cc.Close()) }()

	protected, _, err := clientContext.ProtectRequest(message.Message{
		Code: codes.POST, Type: message.Confirmable, MessageID: 0x7171, Token: message.Token{0x71},
		Options: message.Options{{ID: message.URIPath, Value: []byte("upload")}},
		Payload: bytes.Repeat([]byte("authenticated-block-"), 200),
	})
	require.NoError(t, err)
	require.NotEmpty(t, protected.Payload)
	protected.Payload[len(protected.Payload)-1] ^= 0x01
	oscoreOptionStart, oscoreOptionEnd, err := protected.Options.Find(message.OSCORE)
	require.NoError(t, err)
	require.Equal(t, oscoreOptionStart+1, oscoreOptionEnd)
	oscoreOption := protected.Options[oscoreOptionStart]
	const blockSize = 1024
	for offset, num := 0, int64(0); offset < len(protected.Payload); num++ {
		end := min(offset+blockSize, len(protected.Payload))
		more := end < len(protected.Payload)
		block, encodeErr := blockwise.EncodeBlockOption(blockwise.SZX1024, num, more)
		require.NoError(t, encodeErr)
		request := cc.AcquireMessage(context.Background())
		request.SetCode(protected.Code)
		request.SetType(message.Confirmable)
		request.SetMessageID(int32(0x7200 + num))
		request.SetToken(protected.Token)
		request.SetOptionBytes(message.OSCORE, oscoreOption.Value)
		request.SetOptionUint32(message.Block1, block)
		request.SetOptionUint32(message.Size1, uint32(len(protected.Payload)))
		request.SetBody(bytes.NewReader(protected.Payload[offset:end]))
		err = cc.Session().WriteMessage(request)
		cc.ReleaseMessage(request)
		require.NoError(t, err)
		select {
		case mid := <-processedBlocks:
			require.Equal(t, int32(0x7200+num), mid)
		case <-time.After(5 * time.Second):
			t.Fatalf("DTLS server did not process Block1 fragment %d", num)
		}
		if more {
			select {
			case serverErr := <-serverErrors:
				t.Fatalf("processing Block1 fragment %d: %v", num, serverErr)
			default:
			}
		}
		offset = end
	}

	select {
	case processingErr := <-serverErrors:
		require.Error(t, processingErr)
		require.False(t, oscore.IsInternalProcessingError(processingErr))
		require.ErrorContains(t, processingErr, "message authentication failed")
	case <-time.After(5 * time.Second):
		t.Fatal("DTLS server did not report the fragmented request authentication failure")
	}
	require.Zero(t, handled.Load(), "unauthenticated reassembled request reached the application")
}

func TestOSCOREOuterBlockwiseDTLSRejectsOversizedProtectedResponse(t *testing.T) {
	listener, err := coapNet.NewDTLSListener("udp", "127.0.0.1:0", testOSCOREDTLSServerOptions())
	require.NoError(t, err)
	const maxPayloadSize = 4096
	server := dtls.NewServer(
		options.WithOSCORE(newDTLSOSCOREProcessor(t, "server", "client")),
		options.WithOSCOREOuterBlockwise(),
		options.WithOSCOREOuterBlockwiseMaxReassembledPayloadSize(maxPayloadSize),
		options.WithHandlerFunc(func(w *responsewriter.ResponseWriter[*client.Conn], _ *pool.Message) {
			if responseErr := w.SetResponse(codes.Content, message.AppOctets, bytes.NewReader(make([]byte, maxPayloadSize+1))); responseErr != nil {
				t.Errorf("set oversized DTLS OSCORE response: %v", responseErr)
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
			require.Fail(t, "DTLS Outer Blockwise server did not stop")
		}
	}()

	cc, err := dtls.Dial(
		listener.Addr().String(),
		testOSCOREDTLSClientOptions(),
		options.WithOSCORE(newDTLSOSCOREProcessor(t, "client", "server")),
		options.WithOSCOREOuterBlockwise(),
		options.WithOSCOREOuterBlockwiseMaxReassembledPayloadSize(maxPayloadSize),
	)
	require.NoError(t, err)
	defer func() { require.NoError(t, cc.Close()) }()

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	request, err := cc.NewGetRequest(ctx, "/oversized-response")
	require.NoError(t, err)
	defer cc.ReleaseMessage(request)
	response, err := cc.Do(request)
	require.NoError(t, err)
	defer cc.ReleaseMessage(response)
	require.Equal(t, codes.RequestEntityTooLarge, response.Code())
	body, err := response.ReadBody()
	require.NoError(t, err)
	require.Empty(t, body)
	require.False(t, response.HasOption(message.OSCORE))
}

func TestOSCOREDTLSRejectsMalformedTransportMessages(t *testing.T) {
	listener, err := coapNet.NewDTLSListener("udp", "127.0.0.1:0", testOSCOREDTLSServerOptions())
	require.NoError(t, err)
	serverErrors := make(chan error, 4)
	handled := make(chan struct{}, 1)
	server := dtls.NewServer(
		options.WithOSCORE(newDTLSOSCOREProcessor(t, "server", "client")),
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
			require.Fail(t, "DTLS malformed-message server did not stop")
		}
	}()

	cc, err := dtls.Dial(listener.Addr().String(), testOSCOREDTLSClientOptions())
	require.NoError(t, err)
	defer func() { require.NoError(t, cc.Close()) }()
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
				Type:    message.NonConfirmable,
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

func TestOSCOREDTLSNoResponseAndStrictPlaintextPolicy(t *testing.T) {
	listener, listenerErr := coapNet.NewDTLSListener("udp", "127.0.0.1:0", testOSCOREDTLSServerOptions())
	require.NoError(t, listenerErr)
	handled := make(chan struct{}, 2)
	server := dtls.NewServer(
		options.WithOSCORE(newDTLSOSCOREProcessor(t, "server", "client")),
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
		case err := <-serverDone:
			require.NoError(t, err)
		case <-time.After(5 * time.Second):
			require.Fail(t, "DTLS server did not stop")
		}
	}()

	plaintextClient, err := dtls.Dial(listener.Addr().String(), testOSCOREDTLSClientOptions())
	require.NoError(t, err)
	defer func() { require.NoError(t, plaintextClient.Close()) }()
	protectedClient, err := dtls.Dial(listener.Addr().String(), testOSCOREDTLSClientOptions(),
		options.WithOSCORE(newDTLSOSCOREProcessor(t, "client", "server")))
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

func TestOSCOREDTLSObserveNotificationsAndCancellation(t *testing.T) {
	listener, listenerErr := coapNet.NewDTLSListener("udp", "127.0.0.1:0", testOSCOREDTLSServerOptions())
	require.NoError(t, listenerErr)
	sendNotifications := make(chan struct{})
	notificationsSent := make(chan error, 1)
	server := dtls.NewServer(
		options.WithOSCORE(newDTLSOSCOREProcessor(t, "server", "client")),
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
					<-sendNotifications
					for sequence := uint32(1); sequence <= 2; sequence++ {
						notification := cc.AcquireMessage(cc.Context())
						notification.SetCode(codes.Content)
						notification.SetToken(token)
						notification.SetObserve(sequence)
						notification.SetBody(bytes.NewReader([]byte(fmt.Sprintf("notification-%d", sequence))))
						err := cc.WriteMessage(notification)
						cc.ReleaseMessage(notification)
						if err != nil {
							notificationsSent <- fmt.Errorf("write Observe notification: %w", err)
							return
						}
					}
					notificationsSent <- nil
				}()
			case 1:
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
			require.Fail(t, "DTLS Observe server did not stop")
		}
	}()

	cc, err := dtls.Dial(
		listener.Addr().String(),
		testOSCOREDTLSClientOptions(),
		options.WithOSCORE(newDTLSOSCOREProcessor(t, "client", "server")),
	)
	require.NoError(t, err)
	defer func() { require.NoError(t, cc.Close()) }()
	waitForDTLSHandshake(t, cc)

	received := make(chan string, 3)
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
	// waitForBody waits for expected, the last of bodies; the bodies before
	// it may be delivered first, in order, or be skipped.
	waitForBody := func(bodies ...string) {
		t.Helper()
		expected := bodies[len(bodies)-1]
		for {
			select {
			case body := <-received:
				require.Contains(t, bodies, body)
				if body == expected {
					return
				}
				i := slices.Index(bodies, body)
				bodies = bodies[i+1:]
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
	waitForBody("initial")
	close(sendNotifications)
	// A notification that arrives while a callback still runs is kept, and
	// a newer one supersedes it (RFC 7641 section 3.4), so notification-1
	// may not be delivered: only the newest notification must be.
	waitForBody("notification-1", "notification-2")
	if notificationsSent != nil {
		select {
		case err := <-notificationsSent:
			require.NoError(t, err)
		case <-ctx.Done():
			t.Fatalf("DTLS Observe notifications were not acknowledged before cancellation: %v", ctx.Err())
		}
	}
	require.NoError(t, observation.Cancel(ctx))
}

func TestOSCOREDTLSQBlock(t *testing.T) {
	requestBody := bytes.Repeat([]byte("dtls-qblock-oscore-request-"), 240)
	responseBody := bytes.Repeat([]byte("dtls-qblock-oscore-response-"), 240)
	listener, listenerErr := coapNet.NewDTLSListener("udp", "127.0.0.1:0", testOSCOREDTLSServerOptions())
	require.NoError(t, listenerErr)
	var handledUpload atomic.Bool
	server := dtls.NewServer(
		options.WithOSCORE(newDTLSOSCOREProcessor(t, "server", "client")),
		options.WithQBlockwise(options.QBlockwiseOnly),
		options.WithBlockwise(true, blockwise.SZX1024, 5*time.Second),
		options.WithHandlerFunc(func(w *responsewriter.ResponseWriter[*client.Conn], req *pool.Message) {
			switch req.Code() {
			case codes.PUT:
				got, readErr := req.ReadBody()
				if readErr != nil {
					t.Errorf("read assembled DTLS Q-Block OSCORE upload: %v", readErr)
					return
				}
				if !bytes.Equal(requestBody, got) {
					t.Errorf("DTLS Q-Block OSCORE upload length %d, want %d", len(got), len(requestBody))
				}
				handledUpload.Store(true)
				if err := w.SetResponse(codes.Changed, message.TextPlain, bytes.NewReader([]byte("uploaded"))); err != nil {
					t.Errorf("set upload response: %v", err)
				}
			case codes.GET:
				if err := w.SetResponse(codes.Content, message.AppOctets, bytes.NewReader(responseBody)); err != nil {
					t.Errorf("set DTLS Q-Block OSCORE download response: %v", err)
				}
			default:
				t.Errorf("unexpected request code %v", req.Code())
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
			require.Fail(t, "DTLS Q-Block OSCORE server did not stop")
		}
	}()

	cc, err := dtls.Dial(
		listener.Addr().String(),
		testOSCOREDTLSClientOptions(),
		options.WithOSCORE(newDTLSOSCOREProcessor(t, "client", "server")),
		options.WithQBlockwise(options.QBlockwiseOnly),
		options.WithBlockwise(true, blockwise.SZX1024, 5*time.Second),
	)
	require.NoError(t, err)
	defer func() { require.NoError(t, cc.Close()) }()

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	putRequest, err := cc.NewPutRequest(ctx, "/qblock", message.AppOctets, bytes.NewReader(requestBody))
	require.NoError(t, err)
	putResponse, err := cc.Do(putRequest)
	cc.ReleaseMessage(putRequest)
	require.NoError(t, err)
	require.Equal(t, codes.Changed, putResponse.Code())
	uploadResponseBody, err := putResponse.ReadBody()
	require.NoError(t, err)
	require.Equal(t, []byte("uploaded"), uploadResponseBody)
	cc.ReleaseMessage(putResponse)
	require.True(t, handledUpload.Load())

	getRequest, err := cc.NewGetRequest(ctx, "/qblock")
	require.NoError(t, err)
	getResponse, err := cc.Do(getRequest)
	cc.ReleaseMessage(getRequest)
	require.NoError(t, err)
	require.Equal(t, codes.Content, getResponse.Code())
	got, err := getResponse.ReadBody()
	require.NoError(t, err)
	require.Equal(t, responseBody, got)
	cc.ReleaseMessage(getResponse)
}

// waitForDTLSHandshake establishes the DTLS session before a test starts the
// time budget of its CoAP exchanges. dtls.Dial does not handshake; the client
// session reader starts it lazily. On a loaded runner a lost loopback datagram
// delays the handshake by the RFC 6347 section 4.2.4.1 retransmission timer
// (1 s, doubled for each further loss), which must not be charged to the CoAP
// exchanges under test. The budget tolerates three consecutive lost flights.
func waitForDTLSHandshake(t *testing.T, cc *client.Conn) {
	t.Helper()
	dtlsConn, ok := cc.NetConn().(*piondtls.Conn)
	require.True(t, ok, "unexpected DTLS client connection %T", cc.NetConn())
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	handshake := make(chan error, 1)
	go func() { handshake <- dtlsConn.HandshakeContext(ctx) }()
	select {
	case err := <-handshake:
		require.NoError(t, err)
	case <-ctx.Done():
		require.Fail(t, "DTLS handshake did not complete", "%v", ctx.Err())
	}
}

func testOSCOREDTLSServerOptions() coapNet.DTLSServerOptions {
	return coapNet.NewDTLSServerOptions(
		piondtls.WithPSK(testOSCOREPSK),
		piondtls.WithPSKIdentityHint([]byte("go-coap OSCORE integration")),
		piondtls.WithCipherSuites(piondtls.TLS_PSK_WITH_AES_128_CCM_8),
	)
}

func testOSCOREDTLSClientOptions() dtls.DTLSClientOptions {
	return dtls.NewDTLSClientOptions(
		piondtls.WithPSK(testOSCOREPSK),
		piondtls.WithPSKIdentityHint([]byte("go-coap OSCORE integration")),
		piondtls.WithCipherSuites(piondtls.TLS_PSK_WITH_AES_128_CCM_8),
	)
}

func testOSCOREPSK([]byte) ([]byte, error) {
	return []byte{0xab, 0xc1, 0x23}, nil
}

func newDTLSOSCOREProcessor(t *testing.T, senderID, recipientID string, allowPlaintext ...bool) *oscore.Processor {
	t.Helper()
	securityContext, err := oscore.NewContext(oscore.ContextConfig{
		UnsafeVolatileSenderSequence: true,
		AcceptReplayStateLoss:        true,
		MasterSecret:                 []byte{1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11, 12, 13, 14, 15, 16},
		SenderID:                     []byte(senderID),
		RecipientID:                  []byte(recipientID),
	})
	require.NoError(t, err)
	config := oscore.ProcessorConfig{
		Contexts:        []*oscore.Context{securityContext},
		PlaintextPolicy: oscore.PlaintextDisabled,
	}
	if len(allowPlaintext) > 0 && allowPlaintext[0] {
		config.PlaintextPolicy = oscore.PlaintextAllowed
	}
	processor, err := oscore.NewProcessor(config)
	require.NoError(t, err)
	return processor
}

// TestOSCOREDTLSStrictPolicyRejectsPlaintextOfReservedAndUnassignedCodes
// checks over DTLS that a plaintext message with an unassigned method code or
// a reserved class never reaches the handler of a strict endpoint: a request
// fails the plaintext policy, and a message of a reserved class is a message
// format error, reset when it is confirmable.
func TestOSCOREDTLSStrictPolicyRejectsPlaintextOfReservedAndUnassignedCodes(t *testing.T) {
	listener, listenerErr := coapNet.NewDTLSListener("udp", "127.0.0.1:0", testOSCOREDTLSServerOptions())
	require.NoError(t, listenerErr)
	var handled atomic.Int32
	server := dtls.NewServer(
		options.WithOSCORE(newDTLSOSCOREProcessor(t, "server", "client")),
		options.WithHandlerFunc(func(*responsewriter.ResponseWriter[*client.Conn], *pool.Message) {
			handled.Add(1)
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
			require.Fail(t, "DTLS server did not stop")
		}
	}()
	plaintextClient, err := dtls.Dial(listener.Addr().String(), testOSCOREDTLSClientOptions())
	require.NoError(t, err)
	defer func() { require.NoError(t, plaintextClient.Close()) }()
	waitForDTLSHandshake(t, plaintextClient)

	write := func(code codes.Code, typ message.Type, token byte) error {
		ctx, cancel := context.WithTimeout(context.Background(), 500*time.Millisecond)
		defer cancel()
		request := plaintextClient.AcquireMessage(ctx)
		defer plaintextClient.ReleaseMessage(request)
		request.SetCode(code)
		request.SetType(typ)
		request.SetToken(message.Token{token})
		if errP := request.SetPath("/secret"); errP != nil {
			return errP
		}
		return plaintextClient.WriteMessage(request)
	}
	for i, code := range []codes.Code{8, 31, 32, 63, 192, 224, 234} {
		require.NoError(t, write(code, message.NonConfirmable, byte(2*i)), "code %v", code)
		errW := write(code, message.Confirmable, byte(2*i+1))
		if code < 32 {
			// A rejected request is not acknowledged.
			require.ErrorIs(t, errW, context.DeadlineExceeded, "code %v", code)
		} else {
			require.ErrorIs(t, errW, client.ErrMessageReset, "code %v", code)
		}
	}
	require.Never(t, func() bool { return handled.Load() != 0 }, 200*time.Millisecond, 10*time.Millisecond,
		"a plaintext message reached the handler of a strict endpoint")
}
