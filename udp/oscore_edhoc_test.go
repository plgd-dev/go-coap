package udp_test

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net"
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
	"github.com/plgd-dev/go-coap/v3/udp"
	"github.com/plgd-dev/go-coap/v3/udp/client"
	udpServer "github.com/plgd-dev/go-coap/v3/udp/server"
	"github.com/stretchr/testify/require"
)

// udpTestEDHOCMessage3 stands in for EDHOC message_3, a CBOR byte string.
var udpTestEDHOCMessage3 = []byte{0x43, 0x01, 0x02, 0x03}

type udpEDHOCHandledRequest struct {
	hasEDHOC    bool
	requestInfo oscore.RequestInfo
}

func startUDPEDHOCServer(t *testing.T, processor *oscore.Processor) (string, <-chan udpEDHOCHandledRequest) {
	t.Helper()
	listener, err := coapNet.NewListenUDP("udp", "127.0.0.1:0")
	require.NoError(t, err)
	handled := make(chan udpEDHOCHandledRequest, 4)
	server := udp.NewServer(
		options.WithOSCORE(processor),
		options.WithOSCOREErrorResponses(),
		options.WithHandlerFunc(func(w *responsewriter.ResponseWriter[*client.Conn], r *pool.Message) {
			requestInfo, _ := oscore.RequestInfoFromContext(r.Context())
			handled <- udpEDHOCHandledRequest{hasEDHOC: r.HasOption(message.EDHOC), requestInfo: requestInfo}
			if err := w.SetResponse(codes.Content, message.TextPlain, bytes.NewReader([]byte("protected"))); err != nil {
				t.Errorf("set response: %v", err)
			}
		}),
	)
	serverDone := make(chan error, 1)
	go func() { serverDone <- server.Serve(listener) }()
	t.Cleanup(func() {
		server.Stop()
		select {
		case serverErr := <-serverDone:
			require.NoError(t, serverErr)
		case <-time.After(5 * time.Second):
			require.Fail(t, "UDP EDHOC server did not stop")
		}
	})
	return listener.LocalAddr().String(), handled
}

// sendUDPCombinedRequest sends an RFC 9668 EDHOC + OSCORE request built from
// a request protected with clientContext over a connection without OSCORE.
func sendUDPCombinedRequest(
	ctx context.Context, t *testing.T, addr string, clientContext *oscore.Context,
) (*pool.Message, oscore.Exchange) {
	t.Helper()
	cc, err := udp.Dial(addr)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, cc.Close()) })
	protected, exchange, err := clientContext.ProtectRequest(message.Message{Code: codes.GET, Token: message.Token{0x21}})
	require.NoError(t, err)
	request := cc.AcquireMessage(ctx)
	t.Cleanup(func() { cc.ReleaseMessage(request) })
	request.SetCode(protected.Code)
	request.SetToken(protected.Token)
	request.SetType(message.Confirmable)
	request.SetMessageID(cc.GetMessageID())
	request.ResetOptionsTo(protected.Options.Add(message.Option{ID: message.EDHOC}))
	request.SetBody(bytes.NewReader(append(append([]byte(nil), udpTestEDHOCMessage3...), protected.Payload...)))
	response, err := cc.Do(request)
	require.NoError(t, err)
	t.Cleanup(func() { cc.ReleaseMessage(response) })
	return response, exchange
}

func TestOSCOREUDPIncomingRequestHookEstablishesContext(t *testing.T) {
	clientContext, serverContext := newUDPOSCOREContextPair(t, "client", "server")
	processor, err := oscore.NewProcessor(oscore.ProcessorConfig{
		PlaintextPolicy: oscore.PlaintextDisabled,
		IncomingRequestHook: func(processor *oscore.Processor, request message.Message) (message.Message, error) {
			if !request.Options.HasOption(message.EDHOC) {
				return request, nil
			}
			if !bytes.HasPrefix(request.Payload, udpTestEDHOCMessage3) {
				return message.Message{}, errors.New("malformed EDHOC + OSCORE payload")
			}
			if err := processor.AddContext(serverContext); err != nil {
				return message.Message{}, err
			}
			request.Options = request.Options.Remove(message.EDHOC)
			request.Payload = request.Payload[len(udpTestEDHOCMessage3):]
			return request, nil
		},
	})
	require.NoError(t, err)
	addr, handled := startUDPEDHOCServer(t, processor)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	response, exchange := sendUDPCombinedRequest(ctx, t, addr, clientContext)
	require.True(t, response.HasOption(message.OSCORE), "combined request response must be OSCORE-protected")
	body, err := response.ReadBody()
	require.NoError(t, err)
	plaintextResponse, err := clientContext.UnprotectResponse(message.Message{
		Code:    response.Code(),
		Token:   response.Token(),
		Options: response.Options(),
		Payload: body,
	}, exchange)
	require.NoError(t, err)
	require.Equal(t, codes.Content, plaintextResponse.Code)
	require.Equal(t, []byte("protected"), plaintextResponse.Payload)
	select {
	case request := <-handled:
		require.False(t, request.hasEDHOC, "EDHOC option reached the handler")
		require.True(t, request.requestInfo.Protected)
		require.Equal(t, []byte("client"), request.requestInfo.RecipientID)
	case <-ctx.Done():
		require.FailNow(t, "combined request did not reach the handler")
	}

	clientProcessor, err := oscore.NewProcessor(oscore.ProcessorConfig{
		Contexts:        []*oscore.Context{clientContext},
		PlaintextPolicy: oscore.PlaintextDisabled,
	})
	require.NoError(t, err)
	secureClient, err := udp.Dial(addr, options.WithOSCORE(clientProcessor))
	require.NoError(t, err)
	defer func() { require.NoError(t, secureClient.Close()) }()
	getResponse, err := secureClient.Get(ctx, "/")
	require.NoError(t, err)
	require.Equal(t, codes.Content, getResponse.Code())
}

func TestOSCOREUDPUnprocessedEDHOCOptionIsBadOption(t *testing.T) {
	clientContext, serverContext := newUDPOSCOREContextPair(t, "client", "server")
	processor, err := oscore.NewProcessor(oscore.ProcessorConfig{
		Contexts:        []*oscore.Context{serverContext},
		PlaintextPolicy: oscore.PlaintextDisabled,
	})
	require.NoError(t, err)
	addr, handled := startUDPEDHOCServer(t, processor)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	response, _ := sendUDPCombinedRequest(ctx, t, addr, clientContext)
	require.Equal(t, codes.BadOption, response.Code())
	require.False(t, response.HasOption(message.OSCORE))
	select {
	case <-handled:
		require.FailNow(t, "request with an unprocessed EDHOC option reached the handler")
	default:
	}
}

func TestOSCOREUDPEDHOCWithoutOSCORE(t *testing.T) {
	for _, test := range []struct {
		policy         oscore.PlaintextPolicy
		errorResponses bool
		requestType    message.Type
		registered     bool       // EDHOC option registered in message.CoapOptionDefs
		want           codes.Code // codes.Empty: no response
	}{
		{oscore.PlaintextAllowed, false, message.Confirmable, false, codes.BadRequest},
		{oscore.PlaintextAllowed, false, message.Confirmable, true, codes.BadRequest},
		{oscore.PlaintextAllowed, true, message.Confirmable, false, codes.BadRequest},
		{oscore.PlaintextDisabled, false, message.Confirmable, false, codes.BadRequest},
		{oscore.PlaintextDisabled, true, message.Confirmable, false, codes.BadRequest},
		{oscore.PlaintextOnly, false, message.Confirmable, false, codes.BadOption},
		{oscore.PlaintextOnly, true, message.Confirmable, false, codes.BadOption},
		{oscore.PlaintextAllowed, false, message.NonConfirmable, false, codes.BadRequest},
		{oscore.PlaintextAllowed, true, message.NonConfirmable, false, codes.BadRequest},
		{oscore.PlaintextDisabled, false, message.NonConfirmable, false, codes.BadRequest},
		{oscore.PlaintextDisabled, true, message.NonConfirmable, false, codes.BadRequest},
	} {
		errorResponses := test.errorResponses
		name := fmt.Sprintf("policy %d error responses %v %v registered %v", test.policy, errorResponses, test.requestType, test.registered)
		t.Run(name, func(t *testing.T) {
			if test.registered {
				registerEDHOCOption(t)
			}
			processor, err := oscore.NewProcessor(oscore.ProcessorConfig{
				PlaintextPolicy: test.policy,
				IncomingRequestHook: func(_ *oscore.Processor, request message.Message) (message.Message, error) {
					return request, nil
				},
			})
			require.NoError(t, err)
			listener, err := coapNet.NewListenUDP("udp", "127.0.0.1:0")
			require.NoError(t, err)
			var handled atomic.Int32
			serverOptions := []udpServer.Option{
				options.WithOSCORE(processor),
				options.WithHandlerFunc(func(*responsewriter.ResponseWriter[*client.Conn], *pool.Message) {
					handled.Add(1)
				}),
			}
			if errorResponses {
				serverOptions = append(serverOptions, options.WithOSCOREErrorResponses())
			}
			server := udp.NewServer(serverOptions...)
			serverDone := make(chan error, 1)
			go func() { serverDone <- server.Serve(listener) }()
			defer func() {
				server.Stop()
				require.NoError(t, <-serverDone)
			}()
			wantResponse := test.want != codes.Empty
			timeout := 500 * time.Millisecond
			if wantResponse {
				timeout = 5 * time.Second
			}
			ctx, cancel := context.WithTimeout(context.Background(), timeout)
			defer cancel()

			cc, err := udp.Dial(listener.LocalAddr().String())
			require.NoError(t, err)
			defer func() { require.NoError(t, cc.Close()) }()
			request := cc.AcquireMessage(ctx)
			defer cc.ReleaseMessage(request)
			request.SetCode(codes.POST)
			request.SetToken(message.Token{0x22})
			request.SetType(test.requestType)
			request.SetMessageID(cc.GetMessageID())
			request.ResetOptionsTo(message.Options{{ID: message.EDHOC}})
			request.SetBody(bytes.NewReader(udpTestEDHOCMessage3))
			response, err := cc.Do(request)
			require.Zero(t, handled.Load())
			if !wantResponse {
				require.ErrorIs(t, err, context.DeadlineExceeded)
				return
			}
			require.NoError(t, err)
			defer cc.ReleaseMessage(response)
			require.Equal(t, test.want, response.Code())
			wantType := message.Acknowledgement
			if test.requestType == message.NonConfirmable {
				wantType = message.NonConfirmable
			}
			require.Equal(t, wantType, response.Type())
		})
	}
}

// registerEDHOCOption registers the EDHOC option in message.CoapOptionDefs
// until the test ends, so the request is not rejected as an unrecognized
// critical option.
func registerEDHOCOption(t *testing.T) {
	t.Helper()
	message.CoapOptionDefs[message.EDHOC] = message.OptionDef{ValueFormat: message.ValueEmpty}
	t.Cleanup(func() { delete(message.CoapOptionDefs, message.EDHOC) })
}

func TestOSCOREUDPEDHOCWithoutOSCOREKeepsPlaintextDisabled(t *testing.T) {
	processor, err := oscore.NewProcessor(oscore.ProcessorConfig{
		PlaintextPolicy: oscore.PlaintextDisabled,
		IncomingRequestHook: func(_ *oscore.Processor, request message.Message) (message.Message, error) {
			return request, nil
		},
	})
	require.NoError(t, err)
	listener, err := coapNet.NewListenUDP("udp", "127.0.0.1:0")
	require.NoError(t, err)
	var handled atomic.Int32
	server := udp.NewServer(
		options.WithOSCORE(processor),
		options.WithHandlerFunc(func(*responsewriter.ResponseWriter[*client.Conn], *pool.Message) {
			handled.Add(1)
		}),
	)
	serverDone := make(chan error, 1)
	go func() { serverDone <- server.Serve(listener) }()
	defer func() {
		server.Stop()
		require.NoError(t, <-serverDone)
	}()

	conn, err := net.Dial("udp", listener.LocalAddr().String())
	require.NoError(t, err)
	defer func() { require.NoError(t, conn.Close()) }()
	// POST with token 0x24 and an empty EDHOC option (21), typed ACK and RST.
	for _, datagram := range [][]byte{
		{0x61, byte(codes.POST), 0x12, 0x34, 0x24, 0xd0, 0x08},
		{0x71, byte(codes.POST), 0x12, 0x35, 0x24, 0xd0, 0x08},
	} {
		_, err = conn.Write(datagram)
		require.NoError(t, err)
	}
	require.Never(t, func() bool { return handled.Load() != 0 }, 500*time.Millisecond, 10*time.Millisecond)
}

type udpEDHOCHookCall struct {
	hasEDHOC   bool
	payloadLen int
}

// startUDPOuterBlockwiseEDHOCServer starts an Outer Blockwise server whose
// hook establishes serverContext from a combined request.
func startUDPOuterBlockwiseEDHOCServer(
	t *testing.T, serverContext *oscore.Context,
) (string, <-chan udpEDHOCHookCall, <-chan []byte) {
	t.Helper()
	hookCalls := make(chan udpEDHOCHookCall, 4)
	processor, err := oscore.NewProcessor(oscore.ProcessorConfig{
		PlaintextPolicy: oscore.PlaintextDisabled,
		IncomingRequestHook: func(processor *oscore.Processor, request message.Message) (message.Message, error) {
			hookCalls <- udpEDHOCHookCall{hasEDHOC: request.Options.HasOption(message.EDHOC), payloadLen: len(request.Payload)}
			if !request.Options.HasOption(message.EDHOC) {
				return request, nil
			}
			if !bytes.HasPrefix(request.Payload, udpTestEDHOCMessage3) {
				return message.Message{}, errors.New("malformed EDHOC + OSCORE payload")
			}
			if err := processor.AddContext(serverContext); err != nil {
				return message.Message{}, err
			}
			request.Options = request.Options.Remove(message.EDHOC)
			request.Payload = request.Payload[len(udpTestEDHOCMessage3):]
			return request, nil
		},
	})
	require.NoError(t, err)
	listener, err := coapNet.NewListenUDP("udp", "127.0.0.1:0")
	require.NoError(t, err)
	handled := make(chan []byte, 1)
	server := udp.NewServer(
		options.WithOSCORE(processor),
		options.WithOSCOREOuterBlockwise(),
		options.WithErrors(func(error) {}),
		options.WithHandlerFunc(func(w *responsewriter.ResponseWriter[*client.Conn], r *pool.Message) {
			body, readErr := r.ReadBody()
			if readErr != nil {
				t.Errorf("read reassembled request body: %v", readErr)
			}
			if r.HasOption(message.EDHOC) {
				t.Error("EDHOC option reached the handler")
			}
			handled <- body
			if err := w.SetResponse(codes.Changed, message.TextPlain, nil); err != nil {
				t.Errorf("set response: %v", err)
			}
		}),
	)
	serverDone := make(chan error, 1)
	go func() { serverDone <- server.Serve(listener) }()
	t.Cleanup(func() {
		server.Stop()
		require.NoError(t, <-serverDone)
	})
	return listener.LocalAddr().String(), hookCalls, handled
}

func TestOSCOREUDPOuterBlockwiseCombinedRequest(t *testing.T) {
	clientContext, serverContext := newUDPOSCOREContextPair(t, "client", "server")
	addr, hookCalls, handled := startUDPOuterBlockwiseEDHOCServer(t, serverContext)
	payload := bytes.Repeat([]byte("combined-outer-blockwise-"), 120)
	protected, _, err := clientContext.ProtectRequest(message.Message{
		Code: codes.POST, Token: message.Token{0x25},
		Options: message.Options{{ID: message.URIPath, Value: []byte("upload")}},
		Payload: payload,
	})
	require.NoError(t, err)
	combined := append(append([]byte(nil), udpTestEDHOCMessage3...), protected.Payload...)
	require.Greater(t, len(combined), 2*1024, "message_3 and the ciphertext must span several blocks")

	// The client's Blockwise layer fragments the combined request and repeats
	// its options, including the EDHOC option, in every block.
	cc, err := udp.Dial(addr, options.WithBlockwise(true, blockwise.SZX1024, 5*time.Second))
	require.NoError(t, err)
	defer func() { require.NoError(t, cc.Close()) }()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	request := cc.AcquireMessage(ctx)
	defer cc.ReleaseMessage(request)
	request.SetCode(protected.Code)
	request.SetToken(protected.Token)
	request.SetType(message.Confirmable)
	request.ResetOptionsTo(protected.Options.Add(message.Option{ID: message.EDHOC}))
	request.SetBody(bytes.NewReader(combined))
	response, err := cc.Do(request)
	require.NoError(t, err)
	defer cc.ReleaseMessage(response)
	require.True(t, response.HasOption(message.OSCORE), "combined request response must be OSCORE-protected")

	select {
	case call := <-hookCalls:
		require.True(t, call.hasEDHOC, "reassembled request lost the EDHOC option")
		require.Equal(t, len(combined), call.payloadLen)
	default:
		require.FailNow(t, "hook did not run for the reassembled combined request")
	}
	select {
	case body := <-handled:
		require.Equal(t, payload, body)
	default:
		require.FailNow(t, "reassembled combined request did not reach the handler")
	}
}

// RFC 9668 Section 3.2.2 puts the EDHOC option only in the first inner block.
// Outer Block1 blocks are matched by their options (RFC 9175 Section 3.3), so
// later outer blocks without it do not continue the transfer.
func TestOSCOREUDPOuterBlockwiseEDHOCOnlyInFirstBlock(t *testing.T) {
	clientContext, serverContext := newUDPOSCOREContextPair(t, "client", "server")
	addr, hookCalls, handled := startUDPOuterBlockwiseEDHOCServer(t, serverContext)
	protected, _, err := clientContext.ProtectRequest(message.Message{
		Code: codes.POST, Token: message.Token{0x26},
		Payload: bytes.Repeat([]byte("combined-outer-blockwise-"), 120),
	})
	require.NoError(t, err)
	oscoreOption, err := protected.Options.GetBytes(message.OSCORE)
	require.NoError(t, err)
	combined := append(append([]byte(nil), udpTestEDHOCMessage3...), protected.Payload...)

	cc, err := udp.Dial(addr, options.WithBlockwise(false, blockwise.SZX1024, time.Second))
	require.NoError(t, err)
	defer func() { require.NoError(t, cc.Close()) }()
	const blockSize = 1024
	var codesReceived []codes.Code
	for offset, num := 0, int64(0); offset < len(combined); num++ {
		end := min(offset+blockSize, len(combined))
		block, encodeErr := blockwise.EncodeBlockOption(blockwise.SZX1024, num, end < len(combined))
		require.NoError(t, encodeErr)
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		request := cc.AcquireMessage(ctx)
		request.SetCode(protected.Code)
		request.SetType(message.Confirmable)
		request.SetMessageID(cc.GetMessageID())
		request.SetToken(protected.Token)
		requestOptions := message.Options{{ID: message.OSCORE, Value: oscoreOption}}
		if num == 0 {
			requestOptions = requestOptions.Add(message.Option{ID: message.EDHOC})
		}
		request.ResetOptionsTo(requestOptions)
		request.SetOptionUint32(message.Block1, block)
		request.SetBody(bytes.NewReader(combined[offset:end]))
		response, doErr := cc.Do(request)
		cc.ReleaseMessage(request)
		cancel()
		require.NoError(t, doErr)
		codesReceived = append(codesReceived, response.Code())
		cc.ReleaseMessage(response)
		offset = end
	}
	require.Equal(t, []codes.Code{codes.Continue, codes.RequestEntityIncomplete, codes.RequestEntityIncomplete}, codesReceived)
	require.Never(t, func() bool { return len(hookCalls) != 0 || len(handled) != 0 }, 200*time.Millisecond, 10*time.Millisecond)
}

// RFC 9668 Section 3.3.1 Step 1: an EDHOC option without the OSCORE option is
// answered with 4.00, with or without a Block1 option under Outer
// Blockwise, already for the first of several blocks. Without an
// IncomingRequestHook nothing processes the critical EDHOC option, so the
// first block gets 4.02 (RFC 7252 Section 5.4.1).
func TestOSCOREEDHOCWithoutOSCOREOuterBlockwise(t *testing.T) {
	hook := func(_ *oscore.Processor, request message.Message) (message.Message, error) {
		return request, nil
	}
	for _, tc := range []struct {
		name   string
		block1 []byte
		hook   oscore.IncomingRequestHook
		policy oscore.PlaintextPolicy
		want   codes.Code
	}{
		{name: "no Block1", hook: hook, policy: oscore.PlaintextDisabled, want: codes.BadRequest},
		// Block1 NUM 0, M 0, SZX 2 (64 bytes): a single-block request.
		{name: "last Block1", block1: []byte{0x02}, hook: hook, policy: oscore.PlaintextDisabled, want: codes.BadRequest},
		// Block1 NUM 0, M 1, SZX 2: the first of several blocks.
		{name: "first of several Block1", block1: []byte{0x0a}, hook: hook, policy: oscore.PlaintextDisabled, want: codes.BadRequest},
		{name: "no hook", block1: []byte{0x0a}, policy: oscore.PlaintextAllowed, want: codes.BadOption},
	} {
		t.Run(tc.name, func(t *testing.T) {
			processor, err := oscore.NewProcessor(oscore.ProcessorConfig{
				PlaintextPolicy:     tc.policy,
				IncomingRequestHook: tc.hook,
			})
			require.NoError(t, err)
			listener, err := coapNet.NewListenUDP("udp", "127.0.0.1:0")
			require.NoError(t, err)
			server := udp.NewServer(
				options.WithOSCORE(processor),
				options.WithOSCOREErrorResponses(),
				options.WithOSCOREOuterBlockwise(),
				options.WithHandlerFunc(func(*responsewriter.ResponseWriter[*client.Conn], *pool.Message) {}),
			)
			serverDone := make(chan error, 1)
			go func() { serverDone <- server.Serve(listener) }()
			defer func() {
				server.Stop()
				require.NoError(t, <-serverDone)
			}()

			ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
			defer cancel()
			cc, err := udp.Dial(listener.LocalAddr().String())
			require.NoError(t, err)
			defer func() { _ = cc.Close() }()
			request := cc.AcquireMessage(ctx)
			defer cc.ReleaseMessage(request)
			request.SetCode(codes.POST)
			request.SetToken(message.Token{0x23})
			request.SetType(message.Confirmable)
			request.SetMessageID(cc.GetMessageID())
			opts := message.Options{{ID: message.EDHOC}}
			body := udpTestEDHOCMessage3
			if tc.block1 != nil {
				opts = opts.Add(message.Option{ID: message.Block1, Value: tc.block1})
				if tc.block1[0]&0x08 != 0 {
					body = bytes.Repeat([]byte{0x5a}, 64)
				}
			}
			request.ResetOptionsTo(opts)
			request.SetBody(bytes.NewReader(body))
			response, err := cc.Do(request)
			require.NoError(t, err)
			defer cc.ReleaseMessage(response)
			require.Equal(t, tc.want, response.Code(), "EDHOC without OSCORE")
		})
	}
}
