package udp_test

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/plgd-dev/go-coap/v3/internal/testutil"
	"github.com/plgd-dev/go-coap/v3/message"
	"github.com/plgd-dev/go-coap/v3/message/codes"
	"github.com/plgd-dev/go-coap/v3/message/noresponse"
	"github.com/plgd-dev/go-coap/v3/message/pool"
	"github.com/plgd-dev/go-coap/v3/mux"
	coapNet "github.com/plgd-dev/go-coap/v3/net"
	"github.com/plgd-dev/go-coap/v3/net/blockwise"
	"github.com/plgd-dev/go-coap/v3/net/observation"
	"github.com/plgd-dev/go-coap/v3/net/oscore"
	"github.com/plgd-dev/go-coap/v3/net/oscore/proxy"
	"github.com/plgd-dev/go-coap/v3/net/responsewriter"
	"github.com/plgd-dev/go-coap/v3/options"
	"github.com/plgd-dev/go-coap/v3/options/config"
	"github.com/plgd-dev/go-coap/v3/udp"
	"github.com/plgd-dev/go-coap/v3/udp/client"
	"github.com/plgd-dev/go-coap/v3/udp/coder"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestOSCOREUDPErrorResponseIsUnprotectedAndDoesNotReachHandler(t *testing.T) {
	listener, err := coapNet.NewListenUDP("udp", "127.0.0.1:0")
	require.NoError(t, err)
	var handled atomic.Int32
	serverErrors := make(chan error, 4)
	server := udp.NewServer(
		options.WithOSCORE(newUDPOSCOREProcessor(t, "server", "other", false)),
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
			require.Fail(t, "UDP OSCORE-error server did not stop")
		}
	}()

	cc, err := udp.Dial(listener.LocalAddr().String(),
		options.WithOSCORE(newUDPOSCOREProcessor(t, "client", "server", false)))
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
		require.FailNow(t, "UDP server did not report original OSCORE processing error")
	}
}

func TestOSCOREUDPAuthenticationFailureDoesNotPoisonSession(t *testing.T) {
	listener, err := coapNet.NewListenUDP("udp", "127.0.0.1:0")
	require.NoError(t, err)
	clientContext, serverContext := newUDPOSCOREContextPair(t, "client", "server")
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
	server := udp.NewServer(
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
			require.Fail(t, "UDP OSCORE server did not stop")
		}
	}()

	cc, err := udp.Dial(listener.LocalAddr().String(), options.WithOSCORE(clientProcessor))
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

func TestOSCOREAndPlaintextUDPExchange(t *testing.T) {
	secureClient, plaintextClient := startOSCOREAndPlaintextUDPExchange(t)
	assertUDPGetResponse(t, secureClient)
	assertUDPGetResponse(t, plaintextClient)
	assertUDPPathCode(t, secureClient, "/secure-only", codes.Content)
	assertUDPPathCode(t, plaintextClient, "/secure-only", codes.Unauthorized)
	assertUDPApplicationErrors(t, secureClient)
}

func TestOSCOREPlaintextAllowedRejectsMixedProtectionBlock1(t *testing.T) {
	listener, err := coapNet.NewListenUDP("udp", "127.0.0.1:0")
	require.NoError(t, err)
	serverErrors := make(chan error, 8)
	handlerRequests := make(chan oscore.RequestInfo, 1)
	server := udp.NewServer(
		options.WithOSCORE(newUDPOSCOREProcessor(t, "server", "client", true)),
		options.WithBlockwise(true, blockwise.SZX1024, 10*time.Second),
		options.WithErrors(func(err error) {
			select {
			case serverErrors <- err:
			default:
			}
		}),
		options.WithHandlerFunc(func(_ *responsewriter.ResponseWriter[*client.Conn], req *pool.Message) {
			info, _ := oscore.RequestInfoFromContext(req.Context())
			select {
			case handlerRequests <- info:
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
			require.Fail(t, "UDP mixed-protection server did not stop")
		}
	}()

	rawConn, err := net.DialUDP("udp", nil, listener.LocalAddr().(*net.UDPAddr))
	require.NoError(t, err)
	defer func() { require.NoError(t, rawConn.Close()) }()
	clientContext, _ := newUDPOSCOREContextPair(t, "client", "server")
	token := message.Token{0x61}
	makeRequest := func(messageID int32, block uint32, payload []byte) message.Message {
		blockValue := make([]byte, 4)
		n, _, marshalErr := (message.Options{}).SetUint32(blockValue, message.Block1, block)
		require.NoError(t, marshalErr)
		return message.Message{
			Code:      codes.PUT,
			Type:      message.NonConfirmable,
			MessageID: messageID,
			Token:     token,
			Options:   append(message.Options{{ID: message.URIPath, Value: []byte("mixed")}}, n...),
			Payload:   payload,
		}
	}
	send := func(req message.Message) {
		size, marshalErr := coder.DefaultCoder.Size(req)
		require.NoError(t, marshalErr)
		datagram := make([]byte, size)
		n, encodeErr := coder.DefaultCoder.Encode(req, datagram)
		require.NoError(t, encodeErr)
		_, writeErr := rawConn.Write(datagram[:n])
		require.NoError(t, writeErr)
	}

	firstBlock, err := blockwise.EncodeBlockOption(blockwise.SZX1024, 0, true)
	require.NoError(t, err)
	send(makeRequest(101, firstBlock, bytes.Repeat([]byte{0x01}, 1024)))
	lastBlock, err := blockwise.EncodeBlockOption(blockwise.SZX1024, 1, false)
	require.NoError(t, err)
	protectedLastBlock, _, err := clientContext.ProtectRequest(makeRequest(102, lastBlock, []byte("last block")))
	require.NoError(t, err)
	send(protectedLastBlock)

	select {
	case serverErr := <-serverErrors:
		require.ErrorIs(t, serverErr, blockwise.ErrRequestEntityIncomplete)
	case info := <-handlerRequests:
		require.Failf(t, "mixed-protection transfer reached handler", "RequestInfo.Protected=%t", info.Protected)
	case <-time.After(3 * time.Second):
		require.FailNow(t, "server neither rejected mixed transfer nor invoked handler")
	}
	select {
	case info := <-handlerRequests:
		require.Failf(t, "mixed-protection transfer reached handler", "RequestInfo.Protected=%t", info.Protected)
	default:
	}
}

func startOSCOREAndPlaintextUDPExchange(t *testing.T) (*client.Conn, *client.Conn) {
	t.Helper()
	listener, listenerErr := coapNet.NewListenUDP("udp", "127.0.0.1:0")
	require.NoError(t, listenerErr)
	server := udp.NewServer(
		options.WithOSCORE(newUDPOSCOREProcessor(t, "server", "client", true)),
		options.WithHandlerFunc(oscoreAndPlaintextUDPExchangeHandler(t)),
	)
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

	secureProcessor := newUDPOSCOREProcessor(t, "client", "server", true)
	secureClient, err := udp.Dial(listener.LocalAddr().String(), options.WithOSCORE(secureProcessor))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, secureClient.Close()) })
	plaintextClient, err := udp.Dial(listener.LocalAddr().String())
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, plaintextClient.Close()) })
	return secureClient, plaintextClient
}

func oscoreAndPlaintextUDPExchangeHandler(t *testing.T) func(*responsewriter.ResponseWriter[*client.Conn], *pool.Message) {
	t.Helper()
	return func(w *responsewriter.ResponseWriter[*client.Conn], req *pool.Message) {
		if req.Code() != codes.GET || req.HasOption(message.OSCORE) {
			setOSCOREAndPlaintextUDPResponse(t, w, codes.BadRequest, nil)
			return
		}
		path, err := req.Path()
		if err != nil {
			setOSCOREAndPlaintextUDPResponse(t, w, codes.BadRequest, nil)
			return
		}
		if path == "/secure-only" && !isOSCOREProtectedRequestFromClient(req) {
			setOSCOREAndPlaintextUDPResponse(t, w, codes.Unauthorized, nil)
			return
		}
		code, body := oscoreAndPlaintextUDPResponse(path)
		setOSCOREAndPlaintextUDPResponse(t, w, code, body)
	}
}

func oscoreAndPlaintextUDPResponse(path string) (codes.Code, []byte) {
	switch path {
	case "/error":
		return codes.BadRequest, nil
	case "/unauthorized":
		return codes.Unauthorized, nil
	case "/server-error":
		return codes.InternalServerError, nil
	default:
		return codes.Content, []byte("ok")
	}
}

func isOSCOREProtectedRequestFromClient(req *pool.Message) bool {
	info, ok := oscore.RequestInfoFromContext(req.Context())
	return ok && info.Protected && string(info.RecipientID) == "client"
}

func setOSCOREAndPlaintextUDPResponse(t *testing.T, w *responsewriter.ResponseWriter[*client.Conn], code codes.Code, body []byte) {
	t.Helper()
	var reader io.ReadSeeker
	if body != nil {
		reader = bytes.NewReader(body)
	}
	if err := w.SetResponse(code, message.TextPlain, reader); err != nil {
		t.Errorf("set OSCORE/plaintext UDP response: %v", err)
	}
}

func assertUDPPathCode(t *testing.T, conn *client.Conn, path string, want codes.Code) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	request, err := conn.NewGetRequest(ctx, path)
	require.NoError(t, err)
	defer conn.ReleaseMessage(request)
	response, err := conn.Do(request)
	require.NoError(t, err)
	defer conn.ReleaseMessage(response)
	require.Equal(t, want, response.Code())
}

func assertUDPApplicationErrors(t *testing.T, secureClient *client.Conn) {
	t.Helper()
	for path, want := range map[string]codes.Code{
		"/error":        codes.BadRequest,
		"/unauthorized": codes.Unauthorized,
		"/server-error": codes.InternalServerError,
	} {
		t.Run(path, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
			defer cancel()
			request, err := secureClient.NewGetRequest(ctx, path)
			require.NoError(t, err)
			defer secureClient.ReleaseMessage(request)
			response, err := secureClient.Do(request)
			require.NoError(t, err)
			defer secureClient.ReleaseMessage(response)
			require.Equal(t, want, response.Code())
			require.False(t, oscore.IsUnprotectedProcessingError(response.Context()),
				"application errors to protected requests must be protected, not treated as OSCORE processing errors")
		})
	}
}

func TestOSCOREUDPReplayRecoveryReturnsEchoBeforeHandler(t *testing.T) {
	listener, err := coapNet.NewListenUDP("udp", "127.0.0.1:0")
	require.NoError(t, err)
	masterSecret := []byte("UDP replay recovery Echo")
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
	server := udp.NewServer(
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
			require.Fail(t, "UDP replay-recovery server did not stop")
		}
	}()

	cc, err := udp.Dial(listener.LocalAddr().String(), options.WithOSCORE(newProcessor("client", "server", false)))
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

// A request that got no challenge, as the budget was used up, is not run yet: a
// retransmission of it is run once after another request completed the recovery.
func TestOSCOREUDPReplayRecoveryOverBudgetRequestIsHandledOnce(t *testing.T) {
	newContext := func(senderID, recipientID string, requireRecovery bool) *oscore.Context {
		securityContext, err := oscore.NewContext(oscore.ContextConfig{
			UnsafeVolatileSenderSequence: true,
			AcceptReplayStateLoss:        !requireRecovery,
			RequireEchoRecovery:          requireRecovery,
			MasterSecret:                 []byte("UDP replay recovery over budget"),
			SenderID:                     []byte(senderID),
			RecipientID:                  []byte(recipientID),
		})
		require.NoError(t, err)
		return securityContext
	}
	processor, err := oscore.NewProcessor(oscore.ProcessorConfig{
		Contexts: []*oscore.Context{newContext("server", "client", true)},
	})
	require.NoError(t, err)
	listener, err := coapNet.NewListenUDP("udp", "127.0.0.1:0")
	require.NoError(t, err)
	var handled atomic.Int32
	var overBudget atomic.Bool
	server := udp.NewServer(
		options.WithOSCORE(processor),
		options.WithErrors(func(err error) {
			if errors.Is(err, oscore.ErrReplayRecoveryRateLimited) {
				overBudget.Store(true)
			}
		}),
		options.WithHandlerFunc(func(w *responsewriter.ResponseWriter[*client.Conn], _ *pool.Message) {
			handled.Add(1)
			assert.NoError(t, w.SetResponse(codes.Content, message.TextPlain, nil))
		}),
	)
	serverDone := make(chan error, 1)
	go func() { serverDone <- server.Serve(listener) }()
	defer func() {
		server.Stop()
		require.NoError(t, <-serverDone)
	}()

	peer, err := net.Dial("udp", listener.LocalAddr().String())
	require.NoError(t, err)
	defer func() { require.NoError(t, peer.Close()) }()
	clientContext := newContext("client", "server", false)
	type wireRequest struct {
		datagram []byte
		exchange oscore.Exchange
	}
	nextMID := int32(0)
	protect := func(opts message.Options) wireRequest {
		nextMID++
		protected, exchange, errP := clientContext.ProtectRequest(message.Message{
			Code: codes.POST, Token: message.Token{1}, Options: opts,
			Type: message.Confirmable, MessageID: nextMID,
		})
		require.NoError(t, errP)
		datagram := make([]byte, 1024)
		n, errP := coder.DefaultCoder.Encode(protected, datagram)
		require.NoError(t, errP)
		return wireRequest{datagram: datagram[:n], exchange: exchange}
	}
	// send sends request and returns the datagram of its response, or nil when
	// the server reports that the budget is used up.
	send := func(request wireRequest) []byte {
		_, errS := peer.Write(request.datagram)
		require.NoError(t, errS)
		buf := make([]byte, 1024)
		for range 250 {
			require.NoError(t, peer.SetReadDeadline(time.Now().Add(20*time.Millisecond)))
			n, errR := peer.Read(buf)
			if errors.Is(errR, os.ErrDeadlineExceeded) {
				if overBudget.Swap(false) {
					return nil
				}
				continue
			}
			require.NoError(t, errR)
			return buf[:n]
		}
		require.Fail(t, "no response")
		return nil
	}
	unprotect := func(request wireRequest, datagram []byte) message.Message {
		response := message.Message{Options: make(message.Options, 0, 16)}
		_, errU := coder.DefaultCoder.Decode(datagram, &response)
		require.NoError(t, errU)
		plaintext, errU := clientContext.UnprotectResponse(response, request.exchange)
		require.NoError(t, errU)
		return plaintext
	}

	first := protect(nil)
	challenge := unprotect(first, send(first))
	echo, err := challenge.Options.GetBytes(message.Echo)
	require.NoError(t, err)
	var held, refused wireRequest
	for answered := true; answered; {
		held, refused = protect(message.Options{{ID: message.Echo, Value: echo}}), protect(nil)
		answered = send(refused) != nil
	}
	require.Zero(t, handled.Load())

	require.Equal(t, codes.Content, unprotect(held, send(held)).Code)
	response := send(refused)
	require.Equal(t, codes.Content, unprotect(refused, response).Code)
	require.Equal(t, response, send(refused), "a retransmission gets the cached response")
	require.EqualValues(t, 2, handled.Load(), "each request is handled once")
}

func TestOSCOREOuterBlockwiseStrictRejectsPlaintextRequests(t *testing.T) {
	listener, err := coapNet.NewListenUDP("udp", "127.0.0.1:0")
	require.NoError(t, err)
	var handled atomic.Int32
	serverErrors := make(chan error, 8)
	server := udp.NewServer(
		options.WithOSCORE(newUDPOSCOREProcessor(t, "server", "client", false)),
		options.WithOSCOREOuterBlockwise(),
		options.WithErrors(func(err error) {
			select {
			case serverErrors <- err:
			default:
			}
		}),
		options.WithHandlerFunc(func(_ *responsewriter.ResponseWriter[*client.Conn], _ *pool.Message) {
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
			require.Fail(t, "strict OSCORE Outer Blockwise server did not stop")
		}
	}()

	rawClient, err := udp.Dial(listener.LocalAddr().String())
	require.NoError(t, err)
	defer func() { require.NoError(t, rawClient.Close()) }()
	for i, test := range []struct {
		name     string
		code     codes.Code
		optionID message.OptionID
	}{
		{name: "Block1", code: codes.POST, optionID: message.Block1},
		{name: "Block2", code: codes.GET, optionID: message.Block2},
	} {
		t.Run(test.name, func(t *testing.T) {
			request := rawClient.AcquireMessage(context.Background())
			defer rawClient.ReleaseMessage(request)
			request.SetCode(test.code)
			request.SetType(message.NonConfirmable)
			request.SetToken(message.Token{byte(i + 1)})
			block, encodeErr := blockwise.EncodeBlockOption(blockwise.SZX1024, 0, false)
			require.NoError(t, encodeErr)
			request.SetOptionUint32(test.optionID, block)
			if test.optionID == message.Block1 {
				request.SetBody(bytes.NewReader([]byte("plaintext")))
			}
			require.NoError(t, rawClient.WriteMessage(request))

			select {
			case serverErr := <-serverErrors:
				require.ErrorIs(t, serverErr, oscore.ErrPlaintextDisabled)
			case <-time.After(2 * time.Second):
				require.Fail(t, "strict OSCORE policy did not reject plaintext "+test.name)
			}
			require.Zero(t, handled.Load(), "plaintext request reached the application")
		})
	}
}

func TestOSCOREOuterBlockwiseUDPExchange(t *testing.T) {
	listener, err := coapNet.NewListenUDP("udp", "127.0.0.1:0")
	require.NoError(t, err)
	payload := bytes.Repeat([]byte("outer-blockwise-"), 512)
	var handlerCalls atomic.Int32
	server := udp.NewServer(
		options.WithOSCORE(newUDPOSCOREProcessor(t, "server", "client", false)),
		options.WithOSCOREOuterBlockwise(),
		options.WithHandlerFunc(func(w *responsewriter.ResponseWriter[*client.Conn], req *pool.Message) {
			handlerCalls.Add(1)
			if req.HasOption(message.OSCORE) || req.HasOption(message.Block1) || req.HasOption(message.Block2) {
				t.Errorf("handler received outer OSCORE or Blockwise options: %v", req.Options())
				return
			}
			body, readErr := req.ReadBody()
			if readErr != nil {
				t.Errorf("read reassembled OSCORE request body: %v", readErr)
				return
			}
			if !bytes.Equal(body, payload) {
				t.Errorf("request body length %d, want %d", len(body), len(payload))
				return
			}
			if responseErr := w.SetResponse(codes.Content, message.AppOctets, bytes.NewReader(payload)); responseErr != nil {
				t.Errorf("set large OSCORE response: %v", responseErr)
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
			require.Fail(t, "UDP Outer Blockwise server did not stop")
		}
	}()

	cc, err := udp.Dial(listener.LocalAddr().String(),
		options.WithOSCORE(newUDPOSCOREProcessor(t, "client", "server", false)),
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

// finalBlockAcks records the final Block1 block that a client sends and the
// Empty ACKs of the server.
type finalBlockAcks struct {
	mutex sync.Mutex
	sent  bool
	final int32
	empty map[int32]struct{}
}

func (a *finalBlockAcks) inspect(fromClient bool, datagram []byte) {
	msg := message.Message{Options: make(message.Options, 0, 32)}
	if _, err := coder.DefaultCoder.Decode(datagram, &msg); err != nil {
		return
	}
	a.mutex.Lock()
	defer a.mutex.Unlock()
	if !fromClient {
		if msg.Type == message.Acknowledgement && msg.Code == codes.Empty {
			a.empty[msg.MessageID] = struct{}{}
		}
		return
	}
	block, err := msg.Options.GetUint32(message.Block1)
	if err != nil || msg.Type != message.Confirmable {
		return
	}
	if _, num, more, err := blockwise.DecodeBlockOption(block); err == nil && num > 0 && !more {
		a.sent, a.final = true, msg.MessageID
	}
}

// acknowledged reports whether an Empty ACK acknowledged the final block.
func (a *finalBlockAcks) acknowledged() bool {
	a.mutex.Lock()
	defer a.mutex.Unlock()
	_, ok := a.empty[a.final]
	return a.sent && ok
}

// No-Response is carried in the encrypted part of an OSCORE request (RFC 8613
// Section 4.1). A request sent in several Outer Block-wise blocks is decrypted
// only once it is reassembled, after the response writer was created from the
// outer request: the writer must still take No-Response from the decrypted
// request and suppress the response class it names.
func TestOSCOREOuterBlockwiseNoResponseSuppressesResponse(t *testing.T) {
	listener, err := coapNet.NewListenUDP("udp", "127.0.0.1:0")
	require.NoError(t, err)
	payload := bytes.Repeat([]byte("outer-blockwise-no-response-"), 256)
	const noResponse4xx = 8
	handlerErrors := make(chan error, 4)
	server := udp.NewServer(
		options.WithOSCORE(newUDPOSCOREProcessor(t, "server", "client", false)),
		options.WithOSCOREOuterBlockwise(),
		options.WithHandlerFunc(func(w *responsewriter.ResponseWriter[*client.Conn], req *pool.Message) {
			body, readErr := req.ReadBody()
			if readErr != nil {
				handlerErrors <- fmt.Errorf("read reassembled OSCORE request body: %w", readErr)
				return
			}
			if !bytes.Equal(body, payload) {
				handlerErrors <- fmt.Errorf("request body length %d, want %d", len(body), len(payload))
				return
			}
			if v, optErr := req.Options().GetUint32(message.NoResponse); optErr != nil || v != noResponse4xx {
				handlerErrors <- fmt.Errorf("decrypted request No-Response %v, %w", v, optErr)
				return
			}
			handlerErrors <- w.SetResponse(codes.NotFound, message.TextPlain, bytes.NewReader([]byte("not found")))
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
			require.Fail(t, "UDP Outer Blockwise server did not stop")
		}
	}()

	acks := &finalBlockAcks{empty: make(map[int32]struct{})}
	relay := newContinuationRelay(t, listener.LocalAddr().String())
	relay.setInspect(acks.inspect)
	cc, err := udp.Dial(relay.addr(),
		options.WithOSCORE(newUDPOSCOREProcessor(t, "client", "server", false)),
		options.WithOSCOREOuterBlockwise(),
	)
	require.NoError(t, err)
	defer func() { require.NoError(t, cc.Close()) }()

	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	request, err := cc.NewPostRequest(ctx, "/outer-blockwise-no-response", message.AppOctets, bytes.NewReader(payload))
	require.NoError(t, err)
	defer cc.ReleaseMessage(request)
	request.SetOptionUint32(message.NoResponse, noResponse4xx)
	response, err := cc.Do(request)
	if err == nil {
		defer cc.ReleaseMessage(response)
		require.Failf(t, "suppressed response was delivered", "code %v", response.Code())
	}
	require.ErrorIs(t, err, context.DeadlineExceeded)

	select {
	case handlerErr := <-handlerErrors:
		require.ErrorIs(t, handlerErr, noresponse.ErrMessageNotInterested,
			"No-Response of the decrypted request must suppress the 4.xx response")
	case <-time.After(5 * time.Second):
		require.Fail(t, "handler did not run")
	}
	require.Eventually(t, acks.acknowledged, 5*time.Second, 10*time.Millisecond,
		"an Empty ACK must acknowledge the final block, whose response is suppressed")
	require.Empty(t, handlerErrors, "the multi-block request must reach the handler once")
}

// A request sent in outer Block1 blocks is unprotected only after block-wise
// has handled it. A Block2 continuation among its inner options must then be
// refused with a protected 4.08 and not handed to the handler.
func TestOSCOREOuterBlockwiseRefusesInnerBlock2Continuation(t *testing.T) {
	listener, err := coapNet.NewListenUDP("udp", "127.0.0.1:0")
	require.NoError(t, err)
	var handlerCalls atomic.Int32
	server := udp.NewServer(
		options.WithOSCORE(newUDPOSCOREProcessor(t, "server", "client", false)),
		options.WithOSCOREOuterBlockwise(),
		options.WithHandlerFunc(func(w *responsewriter.ResponseWriter[*client.Conn], _ *pool.Message) {
			handlerCalls.Add(1)
			_ = w.SetResponse(codes.Changed, message.AppOctets, nil)
		}),
	)
	serverDone := make(chan error, 1)
	go func() { serverDone <- server.Serve(listener) }()
	defer func() {
		server.Stop()
		require.NoError(t, <-serverDone)
	}()

	cc, err := udp.Dial(listener.LocalAddr().String(),
		options.WithOSCORE(newUDPOSCOREProcessor(t, "client", "server", false)),
		options.WithOSCOREOuterBlockwise(),
	)
	require.NoError(t, err)
	defer func() { require.NoError(t, cc.Close()) }()

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	// Two blocks of body force outer Block1; the Block2 option (NUM 1) passed
	// here is encrypted with the request and so is an inner option.
	response, err := cc.Post(ctx, "/outer-blockwise", message.AppOctets, bytes.NewReader(make([]byte, 2048)),
		message.Option{ID: message.Block2, Value: []byte{0x16}})
	require.NoError(t, err)
	defer cc.ReleaseMessage(response)
	require.Equal(t, codes.RequestEntityIncomplete, response.Code())
	require.Zero(t, handlerCalls.Load())
}

func TestOSCOREOuterBlockwiseProtectsApplicationErrorResponses(t *testing.T) {
	for _, test := range []struct {
		name string
		code codes.Code
	}{
		{name: "BadRequest", code: codes.BadRequest},
		{name: "Unauthorized", code: codes.Unauthorized},
		{name: "BadOption", code: codes.BadOption},
		{name: "NotFound", code: codes.NotFound},
		{name: "RequestEntityTooLarge", code: codes.RequestEntityTooLarge},
		{name: "InternalServerError", code: codes.InternalServerError},
	} {
		t.Run(test.name, func(t *testing.T) {
			listener, err := coapNet.NewListenUDP("udp", "127.0.0.1:0")
			require.NoError(t, err)
			server := udp.NewServer(
				options.WithOSCORE(newUDPOSCOREProcessor(t, "server", "client", false)),
				options.WithOSCOREOuterBlockwise(),
				options.WithHandlerFunc(func(w *responsewriter.ResponseWriter[*client.Conn], _ *pool.Message) {
					if responseErr := w.SetResponse(test.code, message.TextPlain, bytes.NewReader([]byte("application error"))); responseErr != nil {
						t.Errorf("set application-error response: %v", responseErr)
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
					require.Fail(t, "UDP Outer Blockwise server did not stop")
				}
			}()

			cc, err := udp.Dial(listener.LocalAddr().String(),
				options.WithOSCORE(newUDPOSCOREProcessor(t, "client", "server", false)),
				options.WithOSCOREOuterBlockwise(),
			)
			require.NoError(t, err)
			defer func() { require.NoError(t, cc.Close()) }()

			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			request, err := cc.NewGetRequest(ctx, "/application-error")
			require.NoError(t, err)
			defer cc.ReleaseMessage(request)
			response, err := cc.Do(request)
			require.NoError(t, err)
			defer cc.ReleaseMessage(response)
			require.Equal(t, test.code, response.Code())
			require.False(t, response.HasOption(message.OSCORE), "client should return decrypted response")
			require.False(t, oscore.IsUnprotectedProcessingError(response.Context()),
				"application errors to authenticated OSCORE requests must not be treated as processing errors")
			body, err := response.ReadBody()
			require.NoError(t, err)
			require.Equal(t, []byte("application error"), body)
		})
	}
}

// TestOSCOREOuterBlockwiseReservedClassReplyIsProtected checks that a reply
// with a code of a reserved class to a reassembled OSCORE request is replaced
// with a protected 5.00, not sent as a plaintext 5.00 the client rejects.
func TestOSCOREOuterBlockwiseReservedClassReplyIsProtected(t *testing.T) {
	listener, err := coapNet.NewListenUDP("udp", "127.0.0.1:0")
	require.NoError(t, err)
	payload := bytes.Repeat([]byte("outer-blockwise-"), 192)
	serverErrors := make(chan error, 8)
	server := udp.NewServer(
		options.WithOSCORE(newUDPOSCOREProcessor(t, "server", "client", false)),
		options.WithOSCOREOuterBlockwise(),
		options.WithErrors(func(err error) {
			select {
			case serverErrors <- err:
			default:
			}
		}),
		options.WithHandlerFunc(func(w *responsewriter.ResponseWriter[*client.Conn], _ *pool.Message) {
			if responseErr := w.SetResponse(codes.Code(32), message.TextPlain, bytes.NewReader([]byte("reserved"))); responseErr != nil {
				t.Errorf("set reserved-class reply: %v", responseErr)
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
			require.Fail(t, "UDP Outer Blockwise server did not stop")
		}
	}()

	cc, err := udp.Dial(listener.LocalAddr().String(),
		options.WithOSCORE(newUDPOSCOREProcessor(t, "client", "server", false)),
		options.WithOSCOREOuterBlockwise(),
	)
	require.NoError(t, err)
	defer func() { require.NoError(t, cc.Close()) }()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	request, err := cc.NewPostRequest(ctx, "/reserved", message.AppOctets, bytes.NewReader(payload))
	require.NoError(t, err)
	defer cc.ReleaseMessage(request)
	response, err := cc.Do(request)
	require.NoError(t, err, "the client must get the replacement at once")
	defer cc.ReleaseMessage(response)
	require.Equal(t, codes.InternalServerError, response.Code())
	require.False(t, response.HasOption(message.OSCORE), "client should return decrypted response")
	require.False(t, oscore.IsUnprotectedProcessingError(response.Context()),
		"the replacement must be protected")
	body, err := response.ReadBody()
	require.NoError(t, err)
	require.Empty(t, body)
	select {
	case serverErr := <-serverErrors:
		require.ErrorContains(t, serverErr, "a response needs a response code")
	case <-time.After(2 * time.Second):
		require.Fail(t, "the reserved-class reply was not reported")
	}
}

func TestOSCOREOuterBlockwiseRejectsOversizedProtectedResponse(t *testing.T) {
	listener, err := coapNet.NewListenUDP("udp", "127.0.0.1:0")
	require.NoError(t, err)
	const maxPayloadSize = 4096
	server := udp.NewServer(
		options.WithOSCORE(newUDPOSCOREProcessor(t, "server", "client", false)),
		options.WithOSCOREOuterBlockwise(),
		options.WithOSCOREOuterBlockwiseMaxReassembledPayloadSize(maxPayloadSize),
		options.WithHandlerFunc(func(w *responsewriter.ResponseWriter[*client.Conn], _ *pool.Message) {
			if responseErr := w.SetResponse(codes.Content, message.AppOctets, bytes.NewReader(make([]byte, maxPayloadSize+1))); responseErr != nil {
				t.Errorf("set oversized OSCORE response: %v", responseErr)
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
			require.Fail(t, "UDP Outer Blockwise server did not stop")
		}
	}()

	cc, err := udp.Dial(listener.LocalAddr().String(),
		options.WithOSCORE(newUDPOSCOREProcessor(t, "client", "server", false)),
		options.WithOSCOREOuterBlockwise(),
		options.WithOSCOREOuterBlockwiseMaxReassembledPayloadSize(maxPayloadSize),
	)
	require.NoError(t, err)
	defer func() { require.NoError(t, cc.Close()) }()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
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
	require.False(t, oscore.IsUnprotectedProcessingError(response.Context()))
}

func TestOSCOREOuterBlockwisePayloadLimitDoesNotAffectPlaintextRequest(t *testing.T) {
	listener, err := coapNet.NewListenUDP("udp", "127.0.0.1:0")
	require.NoError(t, err)
	const maxPayloadSize = 64 * 1024
	requestBody := bytes.Repeat([]byte{0x5a}, int(maxPayloadSize)+int(blockwise.SZX1024.Size()))
	received := make(chan []byte, 1)
	server := udp.NewServer(
		options.WithOSCORE(newUDPOSCOREProcessor(t, "server", "client", true)),
		options.WithOSCOREOuterBlockwise(),
		options.WithOSCOREOuterBlockwiseMaxReassembledPayloadSize(maxPayloadSize),
		options.WithBlockwise(true, blockwise.SZX1024, 10*time.Second),
		options.WithHandlerFunc(func(w *responsewriter.ResponseWriter[*client.Conn], req *pool.Message) {
			body, readErr := req.ReadBody()
			if readErr != nil {
				t.Errorf("read plaintext blockwise request: %v", readErr)
				return
			}
			if req.HasOption(message.OSCORE) {
				t.Error("plaintext request unexpectedly has OSCORE option")
				return
			}
			received <- body
			if responseErr := w.SetResponse(codes.Changed, message.TextPlain, bytes.NewReader([]byte("ok"))); responseErr != nil {
				t.Errorf("set response to plaintext request: %v", responseErr)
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
			require.Fail(t, "UDP Outer Blockwise server did not stop")
		}
	}()

	cc, err := udp.Dial(listener.LocalAddr().String(),
		options.WithBlockwise(true, blockwise.SZX1024, 10*time.Second))
	require.NoError(t, err)
	defer func() { require.NoError(t, cc.Close()) }()

	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	request, err := cc.NewPostRequest(ctx, "/plaintext-blockwise", message.TextPlain, bytes.NewReader(requestBody))
	require.NoError(t, err)
	defer cc.ReleaseMessage(request)
	response, err := cc.Do(request)
	require.NoError(t, err)
	defer cc.ReleaseMessage(response)
	require.Equal(t, codes.Changed, response.Code())
	responseBody, err := response.ReadBody()
	require.NoError(t, err)
	require.Equal(t, []byte("ok"), responseBody)

	select {
	case got := <-received:
		require.Equal(t, requestBody, got)
	case <-ctx.Done():
		require.Fail(t, "server did not receive complete plaintext blockwise request")
	}
}

func TestOSCOREOuterBlockwiseClientRejectsPlaintextBlock2Responses(t *testing.T) {
	listener, err := coapNet.NewListenUDP("udp", "127.0.0.1:0")
	require.NoError(t, err)
	payload := bytes.Repeat([]byte("plaintext-block2-"), 128)
	var handled atomic.Int32
	server := udp.NewServer(
		options.WithOSCOREProxy(),
		options.WithOSCOREOuterBlockwise(),
		options.WithHandlerFunc(func(w *responsewriter.ResponseWriter[*client.Conn], _ *pool.Message) {
			requestNumber := handled.Add(1)
			code := codes.Content
			if requestNumber == 2 {
				code = codes.InternalServerError
			}
			if responseErr := w.SetResponse(code, message.AppOctets, bytes.NewReader(payload)); responseErr != nil {
				t.Errorf("set plaintext Block2 response: %v", responseErr)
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
			require.Fail(t, "plaintext-response server did not stop")
		}
	}()

	for _, test := range []struct {
		name string
		path string
	}{
		{name: "success", path: "/success"},
		{name: "application error", path: "/application-error"},
	} {
		t.Run(test.name, func(t *testing.T) {
			clientErrors := make(chan error, 8)
			cc, dialErr := udp.Dial(listener.LocalAddr().String(),
				options.WithOSCORE(newUDPOSCOREProcessor(t, "client", "server", false)),
				options.WithOSCOREOuterBlockwise(),
				options.WithErrors(func(err error) {
					select {
					case clientErrors <- err:
					default:
					}
				}),
			)
			require.NoError(t, dialErr)
			defer func() { require.NoError(t, cc.Close()) }()

			ctx, cancel := context.WithTimeout(context.Background(), time.Second)
			defer cancel()
			request, requestErr := cc.NewGetRequest(ctx, test.path)
			require.NoError(t, requestErr)
			defer cc.ReleaseMessage(request)

			response, doErr := cc.Do(request)
			if response != nil {
				cc.ReleaseMessage(response)
			}
			require.ErrorIs(t, doErr, context.DeadlineExceeded,
				"plaintext Block2 response must not complete the protected request")
			select {
			case clientErr := <-clientErrors:
				require.ErrorIs(t, clientErr, oscore.ErrOSCORERequired)
			case <-time.After(time.Second):
				require.Fail(t, "strict OSCORE client did not report the plaintext response")
			}
		})
	}
	require.Equal(t, int32(2), handled.Load(), "both requests should reach the test server")
}

type outerBlockwiseProxyRoundTripper struct {
	context         *oscore.Context
	expectedPayload []byte
	called          atomic.Bool
}

func (r *outerBlockwiseProxyRoundTripper) RoundTrip(
	_ context.Context, target oscore.ProxyTarget, request message.Message,
) (message.Message, error) {
	r.called.Store(true)
	if target.Host != "origin.example" {
		return message.Message{}, fmt.Errorf("unexpected origin target %q", target.Host)
	}
	plaintext, exchange, err := r.context.UnprotectRequest(request)
	if err != nil {
		return message.Message{}, err
	}
	if !bytes.Equal(plaintext.Payload, r.expectedPayload) {
		return message.Message{}, fmt.Errorf("origin received %d bytes, want %d", len(plaintext.Payload), len(r.expectedPayload))
	}
	return r.context.ProtectResponse(message.Message{
		Code:    codes.Content,
		Token:   append(message.Token(nil), request.Token...),
		Payload: append([]byte(nil), r.expectedPayload...),
	}, exchange)
}

func TestOSCOREOuterBlockwiseUDPProxy(t *testing.T) {
	listener, err := coapNet.NewListenUDP("udp", "127.0.0.1:0")
	require.NoError(t, err)
	clientContext, originContext := newUDPOSCOREContextPair(t, "client", "origin")
	processor, err := oscore.NewProcessor(oscore.ProcessorConfig{Contexts: []*oscore.Context{clientContext}})
	require.NoError(t, err)
	payload := bytes.Repeat([]byte("proxied-outer-blockwise-"), 384)
	origin := &outerBlockwiseProxyRoundTripper{context: originContext, expectedPayload: payload}
	forwarder := &proxy.Forwarder{
		RoundTripper: origin,
		AllowTarget: func(_ context.Context, target oscore.ProxyTarget) bool {
			return target.Host == "origin.example"
		},
	}
	server := udp.NewServer(
		options.WithOSCOREProxy(),
		options.WithOSCOREOuterBlockwise(),
		options.WithHandlerFunc(func(w *responsewriter.ResponseWriter[*client.Conn], req *pool.Message) {
			requestBody, readErr := req.ReadBody()
			if readErr != nil {
				t.Errorf("read reassembled proxy request: %v", readErr)
				return
			}
			response, forwardErr := forwarder.Forward(req.Context(), message.Message{
				Token:   append(message.Token(nil), req.Token()...),
				Code:    req.Code(),
				Type:    req.Type(),
				Options: req.Options(),
				Payload: requestBody,
			})
			if forwardErr != nil {
				t.Errorf("forward reassembled OSCORE request: %v", forwardErr)
				return
			}
			w.Message().SetCode(response.Code)
			w.Message().ResetOptionsTo(response.Options)
			w.Message().SetBody(bytes.NewReader(response.Payload))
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
			require.Fail(t, "UDP OSCORE proxy did not stop")
		}
	}()

	cc, err := udp.Dial(listener.LocalAddr().String(),
		options.WithOSCORE(processor),
		options.WithOSCOREOuterBlockwise(),
	)
	require.NoError(t, err)
	defer func() { require.NoError(t, cc.Close()) }()

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	request := cc.AcquireMessage(ctx)
	defer cc.ReleaseMessage(request)
	request.SetCode(codes.POST)
	request.SetOptionBytes(message.ProxyURI, []byte("coap://origin.example/resource"))
	request.SetBody(bytes.NewReader(payload))
	response, err := cc.Do(request)
	require.NoError(t, err)
	defer cc.ReleaseMessage(response)
	require.True(t, origin.called.Load(), "proxy did not forward the reassembled request")
	require.Equal(t, codes.Content, response.Code())
	body, err := response.ReadBody()
	require.NoError(t, err)
	require.Equal(t, payload, body)
	require.False(t, response.HasOption(message.OSCORE))
	require.False(t, response.HasOption(message.Block2))
}

func TestOSCOREUDPProxyRejectionIsDeliveredAsUnprotectedProxyError(t *testing.T) {
	listener, err := coapNet.NewListenUDP("udp", "127.0.0.1:0")
	require.NoError(t, err)
	clientContext, _ := newUDPOSCOREContextPair(t, "client", "origin")
	processor, err := oscore.NewProcessor(oscore.ProcessorConfig{Contexts: []*oscore.Context{clientContext}})
	require.NoError(t, err)
	var originCalled atomic.Bool
	forwarder := &proxy.Forwarder{
		RoundTripper: proxy.RoundTripperFunc(func(
			context.Context, oscore.ProxyTarget, message.Message,
		) (message.Message, error) {
			originCalled.Store(true)
			return message.Message{}, nil
		}),
		AllowTarget: func(context.Context, oscore.ProxyTarget) bool { return false },
	}
	server := udp.NewServer(
		options.WithOSCOREProxy(),
		options.WithMux(mux.HandlerFunc(forwarder.ServeCOAP)),
	)
	serverDone := make(chan error, 1)
	go func() { serverDone <- server.Serve(listener) }()
	defer func() {
		server.Stop()
		select {
		case serverErr := <-serverDone:
			require.NoError(t, serverErr)
		case <-time.After(5 * time.Second):
			require.Fail(t, "UDP OSCORE proxy did not stop")
		}
	}()

	cc, err := udp.Dial(listener.LocalAddr().String(), options.WithOSCORE(processor))
	require.NoError(t, err)
	defer func() { require.NoError(t, cc.Close()) }()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	request := cc.AcquireMessage(ctx)
	defer cc.ReleaseMessage(request)
	request.SetCode(codes.POST)
	request.SetOptionBytes(message.ProxyURI, []byte("coap://blocked.example/resource"))
	response, err := cc.Do(request)
	require.NoError(t, err)
	defer cc.ReleaseMessage(response)
	require.Equal(t, codes.Forbidden, response.Code())
	require.True(t, oscore.IsUnprotectedProxyError(response.Context()))
	require.False(t, oscore.IsUnprotectedProcessingError(response.Context()))
	require.False(t, response.HasOption(message.OSCORE))
	require.False(t, originCalled.Load(), "disallowed target must not reach the origin")
}

func TestOSCOREUDPObserveWithPOSTIsRejectedBeforeDispatch(t *testing.T) {
	listener, err := coapNet.NewListenUDP("udp", "127.0.0.1:0")
	require.NoError(t, err)
	serverErrors := make(chan error, 1)
	var handled atomic.Int32
	server := udp.NewServer(
		options.WithOSCORE(newUDPOSCOREProcessor(t, "server", "client", false)),
		options.WithErrors(func(err error) { serverErrors <- err }),
		options.WithHandlerFunc(func(_ *responsewriter.ResponseWriter[*client.Conn], _ *pool.Message) {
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
			require.Fail(t, "UDP Observe validation server did not stop")
		}
	}()

	rawClient, err := udp.Dial(listener.LocalAddr().String())
	require.NoError(t, err)
	defer func() { require.NoError(t, rawClient.Close()) }()
	senderContext, _ := newUDPOSCOREContextPair(t, "client", "server")
	innerOptions, _, err := (message.Options{}).SetObserve(nil, 0)
	require.NoError(t, err)
	inner, err := oscore.EncodeInner(codes.POST, innerOptions, nil)
	require.NoError(t, err)
	partialIV, ciphertext, err := senderContext.Seal(inner, func(partialIV []byte) ([]byte, error) {
		return oscore.BuildAADWithAlgorithm(senderContext.Algorithm(), senderContext.SenderID(), partialIV, nil)
	})
	require.NoError(t, err)
	oscoreOption, err := (oscore.OptionValue{
		PartialIV:   partialIV,
		SenderID:    []byte("client"),
		SenderIDSet: true,
	}).MarshalBinary()
	require.NoError(t, err)
	outerOptions, _, err := (message.Options{}).SetObserve(nil, 0)
	require.NoError(t, err)
	request := rawClient.AcquireMessage(context.Background())
	request.SetMessage(message.Message{
		Code:  codes.FETCH,
		Type:  message.NonConfirmable,
		Token: message.Token{0x71},
		Options: append(outerOptions, message.Option{
			ID:    message.OSCORE,
			Value: oscoreOption,
		}),
		Payload: ciphertext,
	})
	require.NoError(t, rawClient.WriteMessage(request))
	rawClient.ReleaseMessage(request)

	select {
	case serverErr := <-serverErrors:
		require.ErrorIs(t, serverErr, oscore.ErrUnsupportedOption)
	case <-time.After(time.Second):
		t.Fatal("server did not reject Observe on POST")
	}
	require.Zero(t, handled.Load(), "invalid Observe+POST request reached the application")
}

func TestOSCOREUDPRejectsMalformedTransportMessages(t *testing.T) {
	listener, err := coapNet.NewListenUDP("udp", "127.0.0.1:0")
	require.NoError(t, err)
	serverErrors := make(chan error, 4)
	handled := make(chan struct{}, 1)
	server := udp.NewServer(
		options.WithOSCORE(newUDPOSCOREProcessor(t, "server", "client", false)),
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
			require.Fail(t, "UDP malformed-message server did not stop")
		}
	}()

	cc, err := udp.Dial(listener.LocalAddr().String())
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
				Code:      test.code,
				Type:      message.NonConfirmable,
				MessageID: int32(i + 1),
				Token:     message.Token{byte(i + 1)},
				Options:   test.options,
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

func TestOSCOREUDPNoResponse(t *testing.T) {
	listener, listenerErr := coapNet.NewListenUDP("udp", "127.0.0.1:0")
	require.NoError(t, listenerErr)
	var handled atomic.Int32
	server := udp.NewServer(
		options.WithOSCORE(newUDPOSCOREProcessor(t, "server", "client", false)),
		options.WithHandlerFunc(func(w *responsewriter.ResponseWriter[*client.Conn], req *pool.Message) {
			handled.Add(1)
			err := w.SetResponse(codes.Content, message.TextPlain, bytes.NewReader([]byte("ok")))
			if req.HasOption(message.NoResponse) {
				if !errors.Is(err, noresponse.ErrMessageNotInterested) {
					t.Errorf("expected No-Response suppression, got %v", err)
				}
			} else if err != nil {
				t.Errorf("set response: %v", err)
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
			require.Fail(t, "UDP server did not stop")
		}
	}()

	processor := newUDPOSCOREProcessor(t, "client", "server", false)
	cc, err := udp.Dial(listener.LocalAddr().String(), options.WithOSCORE(processor))
	require.NoError(t, err)
	defer func() { require.NoError(t, cc.Close()) }()
	plaintextClient, err := udp.Dial(listener.LocalAddr().String())
	require.NoError(t, err)
	defer func() { require.NoError(t, plaintextClient.Close()) }()

	sendNoResponseRequest := func(requestClient *client.Conn) error {
		ctx, cancel := context.WithTimeout(context.Background(), 150*time.Millisecond)
		defer cancel()
		request, err := requestClient.NewGetRequest(ctx, "/oscore-noresponse")
		if err != nil {
			return err
		}
		request.SetOptionUint32(message.NoResponse, 2)
		defer requestClient.ReleaseMessage(request)
		_, err = requestClient.Do(request)
		return err
	}
	require.ErrorIs(t, sendNoResponseRequest(plaintextClient), context.DeadlineExceeded)
	require.EqualValues(t, 0, handled.Load(), "strict OSCORE policy dispatched plaintext")

	require.ErrorIs(t, sendNoResponseRequest(cc), context.DeadlineExceeded)
	require.EqualValues(t, 1, handled.Load())

	assertUDPGetResponse(t, cc)
	require.EqualValues(t, 2, handled.Load())
}

func TestOSCOREUDPMultipleOutgoingContexts(t *testing.T) {
	listener, listenerErr := coapNet.NewListenUDP("udp", "127.0.0.1:0")
	require.NoError(t, listenerErr)
	clientA, serverA := newUDPOSCOREContextPair(t, "ca", "sa")
	clientB, serverB := newUDPOSCOREContextPair(t, "cb", "sb")

	serverProcessor, err := oscore.NewProcessor(oscore.ProcessorConfig{
		Contexts: []*oscore.Context{serverA, serverB},
	})
	require.NoError(t, err)
	server := udp.NewServer(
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
			require.Fail(t, "UDP multi-context server did not stop")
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
	cc, err := udp.Dial(listener.LocalAddr().String(), options.WithOSCORE(processor))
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

func TestOSCOREUDPObserveNotificationsAndCancellation(t *testing.T) {
	listener, err := coapNet.NewListenUDP("udp", "127.0.0.1:0")
	require.NoError(t, err)
	clientContext, serverContext := newUDPOSCOREContextPair(t, "client", "server")
	serverProcessor, err := oscore.NewProcessor(oscore.ProcessorConfig{Contexts: []*oscore.Context{serverContext}})
	require.NoError(t, err)
	sendNotifications := make(chan struct{})
	notificationsSent := make(chan error, 1)
	server := udp.NewServer(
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
			require.Fail(t, "UDP Observe server did not stop")
		}
	}()

	processor, err := oscore.NewProcessor(oscore.ProcessorConfig{Contexts: []*oscore.Context{clientContext}})
	require.NoError(t, err)
	cc, err := udp.Dial(listener.LocalAddr().String(), options.WithOSCORE(processor))
	require.NoError(t, err)
	defer func() { require.NoError(t, cc.Close()) }()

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
		case sendErr := <-notificationsSent:
			require.NoError(t, sendErr)
		case <-ctx.Done():
			t.Fatalf("UDP Observe notifications were not written before deadline: %v", ctx.Err())
		}
	}
	require.NoError(t, observation.Cancel(ctx))
}

func TestOSCOREUDPClassicBlockwise(t *testing.T) {
	listener, err := coapNet.NewListenUDP("udp", "127.0.0.1:0")
	require.NoError(t, err)
	requestBody := bytes.Repeat([]byte("request-block-"), 500)
	responseBody := bytes.Repeat([]byte("response-block-"), 500)
	server := udp.NewServer(
		options.WithOSCORE(newUDPOSCOREProcessor(t, "server", "client", false)),
		options.WithBlockwise(true, blockwise.SZX256, 5*time.Second),
		options.WithHandlerFunc(func(w *responsewriter.ResponseWriter[*client.Conn], req *pool.Message) {
			got, readErr := req.ReadBody()
			if readErr != nil {
				t.Errorf("read assembled request: %v", readErr)
				return
			}
			if !bytes.Equal(requestBody, got) {
				t.Errorf("request body length %d, want %d", len(got), len(requestBody))
			}
			if responseErr := w.SetResponse(codes.Changed, message.AppOctets, bytes.NewReader(responseBody)); responseErr != nil {
				t.Errorf("set response body: %v", responseErr)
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
			require.Fail(t, "UDP blockwise server did not stop")
		}
	}()

	cc, err := udp.Dial(listener.LocalAddr().String(),
		options.WithOSCORE(newUDPOSCOREProcessor(t, "client", "server", false)),
		options.WithBlockwise(true, blockwise.SZX256, 5*time.Second),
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

func TestOSCOREOuterBlockwiseRejectsAuthenticationFailureDuringTransfer(t *testing.T) {
	listener, err := coapNet.NewListenUDP("udp", "127.0.0.1:0")
	require.NoError(t, err)
	masterSecret := []byte("outer blockwise authentication failure")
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
	server := udp.NewServer(
		options.WithOSCORE(serverProcessor),
		options.WithOSCOREOuterBlockwise(),
		options.WithErrors(func(err error) {
			select {
			case serverErrors <- err:
			default:
			}
		}),
		options.WithHandlerFunc(func(_ *responsewriter.ResponseWriter[*client.Conn], r *pool.Message) {
			// The blocks are written directly to the session, so the client has
			// no exchange for the server's 2.31 (Continue) responses and may
			// reject them with Reset (RFC 7252 §4.3). Those Resets are passed to
			// the handler as well; only a request reaching it is a failure.
			if codes.IsRequestClassCode(r.Code()) {
				handled.Add(1)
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
			require.Fail(t, "UDP Outer Blockwise OSCORE server did not stop")
		}
	}()

	cc, err := udp.Dial(listener.LocalAddr().String())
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
		request.SetType(message.NonConfirmable)
		request.SetMessageID(int32(0x7200 + num))
		request.SetToken(protected.Token)
		request.SetOptionBytes(message.OSCORE, oscoreOption.Value)
		request.SetOptionUint32(message.Block1, block)
		request.SetOptionUint32(message.Size1, uint32(len(protected.Payload)))
		request.SetBody(bytes.NewReader(protected.Payload[offset:end]))
		err = cc.Session().WriteMessage(request)
		cc.ReleaseMessage(request)
		require.NoError(t, err)
		offset = end
	}

	select {
	case processingErr := <-serverErrors:
		require.Error(t, processingErr)
		require.False(t, oscore.IsInternalProcessingError(processingErr))
	case <-time.After(time.Second):
		t.Fatal("server did not report the fragmented request authentication failure")
	}
	require.Zero(t, handled.Load(), "unauthenticated reassembled request reached the application")
}

func TestOSCOREUDPQBlock(t *testing.T) {
	listener, err := coapNet.NewListenUDP("udp", "127.0.0.1:0")
	require.NoError(t, err)
	requestBody := bytes.Repeat([]byte("qblock-oscore-request-"), 240)
	responseBody := bytes.Repeat([]byte("qblock-oscore-response-"), 240)
	var handledUpload atomic.Bool
	server := udp.NewServer(
		options.WithOSCORE(newUDPOSCOREProcessor(t, "server", "client", false)),
		options.WithQBlockwise(options.QBlockwiseAuto),
		options.WithBlockwise(true, blockwise.SZX1024, 5*time.Second),
		options.WithHandlerFunc(func(w *responsewriter.ResponseWriter[*client.Conn], req *pool.Message) {
			switch req.Code() {
			case codes.PUT:
				got, readErr := req.ReadBody()
				if readErr != nil {
					t.Errorf("read assembled Q-Block OSCORE upload: %v", readErr)
					return
				}
				if !bytes.Equal(requestBody, got) {
					t.Errorf("Q-Block OSCORE upload length %d, want %d", len(got), len(requestBody))
				}
				handledUpload.Store(true)
				if responseErr := w.SetResponse(codes.Changed, message.TextPlain, bytes.NewReader([]byte("uploaded"))); responseErr != nil {
					t.Errorf("set upload response: %v", responseErr)
				}
			case codes.GET:
				if responseErr := w.SetResponse(codes.Content, message.AppOctets, bytes.NewReader(responseBody)); responseErr != nil {
					t.Errorf("set Q-Block OSCORE download response: %v", responseErr)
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
		case serverErr := <-serverDone:
			require.NoError(t, serverErr)
		case <-time.After(5 * time.Second):
			require.Fail(t, "UDP Q-Block OSCORE server did not stop")
		}
	}()

	cc, err := udp.Dial(listener.LocalAddr().String(),
		options.WithOSCORE(newUDPOSCOREProcessor(t, "client", "server", false)),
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

func assertUDPGetResponse(t *testing.T, cc *client.Conn) {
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

func TestOSCOREQBlock2ObserveReordersRecoversAndRejectsDuplicate(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	listener, err := coapNet.NewListenUDP("udp", "127.0.0.1:0")
	require.NoError(t, err)
	clientContext, serverContext := newUDPOSCOREContextPair(t, "client", "server")
	serverProcessor, err := oscore.NewProcessor(oscore.ProcessorConfig{Contexts: []*oscore.Context{serverContext}})
	require.NoError(t, err)
	notify := make(chan func([]byte) error, 1)
	server := udp.NewServer(
		options.WithOSCORE(serverProcessor),
		options.WithQBlockwise(options.QBlockwiseAuto),
		options.WithBlockwise(true, blockwise.SZX128, time.Second),
		options.WithHandlerFunc(func(w *responsewriter.ResponseWriter[*client.Conn], req *pool.Message) {
			observe, observeErr := req.Observe()
			if observeErr != nil {
				return
			}
			if observe == 1 {
				if responseErr := w.SetResponse(codes.Content, message.AppOctets, nil); responseErr != nil {
					t.Errorf("set Observe cancellation response: %v", responseErr)
				}
				return
			}
			if responseErr := w.SetResponse(codes.Content, message.AppOctets, bytes.NewReader([]byte("initial"))); responseErr != nil {
				t.Errorf("set initial response: %v", responseErr)
				return
			}
			w.Message().SetObserve(0)
			conn, token := w.Conn(), bytes.Clone(req.Token())
			notify <- func(body []byte) error {
				response := conn.AcquireMessage(conn.Context())
				defer conn.ReleaseMessage(response)
				response.SetCode(codes.Content)
				response.SetToken(token)
				response.SetType(message.NonConfirmable)
				response.SetObserve(1)
				response.SetContentFormat(message.AppOctets)
				response.SetBody(bytes.NewReader(body))
				return conn.WriteMessage(response)
			}
		}),
	)
	serverDone := make(chan error, 1)
	go func() { serverDone <- server.Serve(listener) }()
	defer func() {
		server.Stop()
		require.NoError(t, listener.Close())
		select {
		case serverErr := <-serverDone:
			require.NoError(t, serverErr)
		case <-time.After(5 * time.Second):
			require.Fail(t, "OSCORE Q-Block2 Observe server did not stop")
		}
	}()

	relayAddr, relay := newQDropRelay(t, listener.LocalAddr().String(), message.QBlock2, -1)
	processor, err := oscore.NewProcessor(oscore.ProcessorConfig{Contexts: []*oscore.Context{clientContext}})
	require.NoError(t, err)
	cc, err := udp.Dial(relayAddr,
		options.WithOSCORE(processor),
		options.WithQBlockwise(options.QBlockwiseOnly),
		options.WithBlockwise(true, blockwise.SZX128, time.Second))
	require.NoError(t, err)
	defer func() { require.NoError(t, cc.Close()) }()

	received := make(chan struct {
		body []byte
		seq  uint64
		ok   bool
	}, 2)
	observation, err := cc.Observe(ctx, "/oscore-qblock-observe", func(response *pool.Message) {
		body, readErr := response.ReadBody()
		if readErr != nil {
			t.Errorf("read Observe body: %v", readErr)
			return
		}
		sequence, ok := observation.AuthenticatedSequenceNumber(response.Context())
		received <- struct {
			body []byte
			seq  uint64
			ok   bool
		}{body: body, seq: sequence, ok: ok}
	})
	require.NoError(t, err)
	defer func() {
		cancelCtx, cancelObservation := context.WithTimeout(context.Background(), time.Second)
		defer cancelObservation()
		require.NoError(t, observation.Cancel(cancelCtx))
	}()
	waitForBody := func(want []byte) uint64 {
		t.Helper()
		select {
		case got := <-received:
			require.Equal(t, want, got.body)
			require.True(t, got.ok, "assembled response must retain an authenticated Partial IV")
			return got.seq
		case <-ctx.Done():
			t.Fatalf("timed out waiting for Q-Block2 Observe body: %v", ctx.Err())
			return 0
		}
	}
	waitForBody([]byte("initial"))

	relay.mu.Lock()
	relay.reorderOSCOREObserve = true
	relay.dropOSCOREObserve = 1
	relay.duplicateOSCOREObserve = true
	relay.mu.Unlock()
	body := bytes.Repeat([]byte("qblock-oscore-observe-"), 51)
	write := <-notify
	require.NoError(t, write(body))
	sequence := waitForBody(body)
	require.Positive(t, sequence, "assembled notification retains an authenticated Partial IV")

	relay.mu.Lock()
	defer relay.mu.Unlock()
	require.True(t, relay.reordered, "the relay must reorder protected notification fragments")
	require.True(t, relay.duplicatedOSCOREObserve, "the relay must duplicate a protected notification fragment")
	require.Zero(t, relay.dropOSCOREObserve, "the relay must drop one protected notification fragment")
}

// An active OSCORE Q-Block2 observation ignores an unprotected OSCORE error,
// which anyone on the path could have sent: it is not delivered, does not end
// the observation and does not change the order of later notifications.
func TestOSCOREQBlock2ObserveIgnoresUnprotectedError(t *testing.T) {
	for _, during := range []bool{false, true} {
		for _, withObserve := range []bool{false, true} {
			t.Run(fmt.Sprintf("during=%t/observe=%t", during, withObserve), func(t *testing.T) {
				testOSCOREQBlock2ObserveIgnoresUnprotectedError(t, withObserve, during)
			})
		}
	}
}

// testOSCOREQBlock2ObserveIgnoresUnprotectedError sends the unprotected error
// between notifications or, when during is set, right after the first payload
// of a notification of several payloads, with a Q-Block2 option of a later one.
func testOSCOREQBlock2ObserveIgnoresUnprotectedError(t *testing.T, withObserve, during bool) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	listener, err := coapNet.NewListenUDP("udp", "127.0.0.1:0")
	require.NoError(t, err)
	clientContext, serverContext := newUDPOSCOREContextPair(t, "client", "server")
	serverProcessor, err := oscore.NewProcessor(oscore.ProcessorConfig{Contexts: []*oscore.Context{serverContext}})
	require.NoError(t, err)
	initialBody := bytes.Repeat([]byte("initial-"), 40)
	notify := make(chan func([]byte) error, 1)
	server := udp.NewServer(
		options.WithOSCORE(serverProcessor),
		options.WithQBlockwise(options.QBlockwiseAuto),
		options.WithBlockwise(true, blockwise.SZX128, time.Second),
		options.WithHandlerFunc(func(w *responsewriter.ResponseWriter[*client.Conn], req *pool.Message) {
			observe, observeErr := req.Observe()
			if observeErr != nil {
				return
			}
			if observe == 1 {
				if responseErr := w.SetResponse(codes.Content, message.AppOctets, nil); responseErr != nil {
					t.Errorf("set Observe cancellation response: %v", responseErr)
				}
				return
			}
			if responseErr := w.SetResponse(codes.Content, message.AppOctets, bytes.NewReader(initialBody)); responseErr != nil {
				t.Errorf("set initial response: %v", responseErr)
				return
			}
			w.Message().SetObserve(0)
			conn, token := w.Conn(), bytes.Clone(req.Token())
			notify <- func(body []byte) error {
				response := conn.AcquireMessage(conn.Context())
				defer conn.ReleaseMessage(response)
				response.SetCode(codes.Content)
				response.SetToken(token)
				response.SetType(message.NonConfirmable)
				response.SetObserve(1)
				response.SetContentFormat(message.AppOctets)
				response.SetBody(bytes.NewReader(body))
				return conn.WriteMessage(response)
			}
		}),
	)
	serverDone := make(chan error, 1)
	go func() { serverDone <- server.Serve(listener) }()
	defer func() {
		server.Stop()
		require.NoError(t, listener.Close())
		select {
		case serverErr := <-serverDone:
			require.NoError(t, serverErr)
		case <-time.After(5 * time.Second):
			require.Fail(t, "OSCORE Q-Block2 Observe server did not stop")
		}
	}()

	relayAddr, relay := newQDropRelay(t, listener.LocalAddr().String(), message.QBlock2, -1)
	processor, err := oscore.NewProcessor(oscore.ProcessorConfig{Contexts: []*oscore.Context{clientContext}})
	require.NoError(t, err)
	cc, err := udp.Dial(relayAddr,
		options.WithOSCORE(processor),
		options.WithQBlockwise(options.QBlockwiseOnly),
		options.WithBlockwise(true, blockwise.SZX128, time.Second))
	require.NoError(t, err)
	defer func() { require.NoError(t, cc.Close()) }()

	type notification struct {
		code codes.Code
		body []byte
		seq  uint64
	}
	received := make(chan notification, 4)
	req, err := cc.NewObserveRequest(ctx, "/oscore-qblock-observe")
	require.NoError(t, err)
	token := bytes.Clone(req.Token())
	obs, err := cc.DoObserve(req, func(response *pool.Message) {
		body, readErr := response.ReadBody()
		if readErr != nil {
			t.Errorf("read Observe body: %v", readErr)
			return
		}
		sequence, _ := observation.AuthenticatedSequenceNumber(response.Context())
		received <- notification{code: response.Code(), body: body, seq: sequence}
	})
	cc.ReleaseMessage(req)
	require.NoError(t, err)
	defer func() {
		cancelCtx, cancelObservation := context.WithTimeout(context.Background(), time.Second)
		defer cancelObservation()
		require.NoError(t, obs.Cancel(cancelCtx))
	}()
	waitFor := func(want []byte) notification {
		t.Helper()
		select {
		case got := <-received:
			require.Equal(t, codes.Content, got.code, "only authenticated notifications are delivered")
			require.Equal(t, want, got.body)
			return got
		case <-ctx.Done():
			t.Fatalf("timed out waiting for Q-Block2 Observe body: %v", ctx.Err())
			return notification{}
		}
	}
	first := waitFor(initialBody)

	// An unprotected 4.01 sent to the client on the token of the observation.
	spoofed := pool.NewMessage(context.Background())
	spoofed.SetCode(codes.Unauthorized)
	spoofed.SetType(message.NonConfirmable)
	spoofed.SetMessageID(0x7abc)
	spoofed.SetToken(token)
	if withObserve {
		// Newer than any Observe value of the server for the next 128 s.
		spoofed.SetObserve(1<<23 - 1)
	}
	if during {
		option, encodeErr := blockwise.EncodeQBlockOption(blockwise.SZX128, 1, true)
		require.NoError(t, encodeErr)
		spoofed.SetOptionUint32(message.QBlock2, option)
	}
	datagram, err := spoofed.MarshalWithEncoder(coder.DefaultCoder)
	require.NoError(t, err)
	relay.mu.Lock()
	peer := relay.peer
	if during {
		relay.injectOSCOREObserve = datagram
	}
	relay.mu.Unlock()
	require.NotNil(t, peer)
	if !during {
		_, err = relay.local.WriteToUDP(datagram, peer)
		require.NoError(t, err)
	}

	relay.mu.Lock()
	requests := relay.requests
	relay.mu.Unlock()
	body := bytes.Repeat([]byte("next-notification-"), 30)
	write := <-notify
	require.NoError(t, write(body))
	next := waitFor(body)
	if during {
		relay.mu.Lock()
		injected := relay.injectOSCOREObserve == nil
		relay.mu.Unlock()
		require.True(t, injected, "the relay must inject the error during the notification")
	}
	relay.mu.Lock()
	requestsAfter := relay.requests
	relay.mu.Unlock()
	require.Equal(t, requests, requestsAfter,
		"the notification must be received without recovering a payload the error disturbed")
	// Each payload of a Q-Block2 body takes a Partial IV of its own.
	require.Greater(t, next.seq, first.seq, "the next protected notification is delivered")
	require.False(t, obs.Canceled(), "an unprotected error must not end the observation")
	select {
	case got := <-received:
		require.Failf(t, "unexpected delivery", "code=%v", got.code)
	default:
	}
}

func newUDPOSCOREProcessor(t *testing.T, senderID, recipientID string, allowPlaintext bool) *oscore.Processor {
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

func newUDPOSCOREContextPair(t *testing.T, clientID, serverID string) (*oscore.Context, *oscore.Context) {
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

// TestOSCOREUDPClassicBlock2RequiresETag reads a 2.05 response and Observe
// notifications sent in Block2 blocks inside OSCORE, with the ETag required:
// every block keeps the protection and identity of block 0, and the server
// tags every block.
func TestOSCOREUDPClassicBlock2RequiresETag(t *testing.T) {
	listener, err := coapNet.NewListenUDP("udp", "127.0.0.1:0")
	require.NoError(t, err)
	body := func(name string) []byte { return bytes.Repeat([]byte(name+"-block-"), 200) }
	notificationSent := make(chan error, 1)
	sendNotification := make(chan struct{})
	// The observed resource answers every GET with its current
	// representation, as the client may ask for the blocks of a notification
	// without Observe (RFC 7959 section 2.6).
	var current atomic.Pointer[[]byte]
	initial := body("initial")
	current.Store(&initial)
	server := udp.NewServer(
		options.WithOSCORE(newUDPOSCOREProcessor(t, "server", "client", false)),
		options.WithBlockwise(true, blockwise.SZX256, 5*time.Second),
		options.WithBlockwiseRequireBlock2ETag(true),
		options.WithHandlerFunc(func(w *responsewriter.ResponseWriter[*client.Conn], req *pool.Message) {
			path, pathErr := req.Path()
			if pathErr != nil || path != "/oscore-block2-observe" {
				if responseErr := w.SetResponse(codes.Content, message.AppOctets, bytes.NewReader(body("get"))); responseErr != nil {
					t.Errorf("set response: %v", responseErr)
				}
				return
			}
			observe, observeErr := req.Observe()
			if observeErr != nil || observe != 0 {
				if responseErr := w.SetResponse(codes.Content, message.AppOctets, bytes.NewReader(*current.Load())); responseErr != nil {
					t.Errorf("set response: %v", responseErr)
				}
				return
			}
			if responseErr := w.SetResponse(codes.Content, message.AppOctets, bytes.NewReader(*current.Load())); responseErr != nil {
				t.Errorf("set initial response: %v", responseErr)
				return
			}
			w.Message().SetObserve(0)
			cc, token := w.Conn(), append(message.Token(nil), req.Token()...)
			go func() {
				<-sendNotification
				next := body("notification")
				current.Store(&next)
				notification := cc.AcquireMessage(cc.Context())
				defer cc.ReleaseMessage(notification)
				notification.SetCode(codes.Content)
				notification.SetToken(token)
				notification.SetObserve(1)
				notification.SetContentFormat(message.AppOctets)
				notification.SetBody(bytes.NewReader(next))
				notificationSent <- cc.WriteMessage(notification)
			}()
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
			require.Fail(t, "UDP blockwise server did not stop")
		}
	}()

	cc, err := udp.Dial(listener.LocalAddr().String(),
		options.WithOSCORE(newUDPOSCOREProcessor(t, "client", "server", false)),
		options.WithBlockwise(true, blockwise.SZX256, 5*time.Second),
		options.WithBlockwiseRequireBlock2ETag(true),
	)
	require.NoError(t, err)
	defer func() { require.NoError(t, cc.Close()) }()

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	response, err := cc.Get(ctx, "/oscore-block2")
	require.NoError(t, err)
	got, err := response.ReadBody()
	cc.ReleaseMessage(response)
	require.NoError(t, err)
	require.Equal(t, body("get"), got)

	received := make(chan []byte, 4)
	observation, err := cc.Observe(ctx, "/oscore-block2-observe", func(notification *pool.Message) {
		b, readErr := notification.ReadBody()
		if readErr != nil {
			t.Errorf("read notification: %v", readErr)
			return
		}
		received <- b
	})
	require.NoError(t, err)
	for i, want := range [][]byte{body("initial"), body("notification")} {
		select {
		case b := <-received:
			require.Equal(t, want, b)
		case <-ctx.Done():
			t.Fatalf("notification %d not received: %v", i, ctx.Err())
		}
		if i == 0 {
			close(sendNotification)
		}
	}
	require.NoError(t, <-notificationSent)
	require.NoError(t, observation.Cancel(ctx))
}

// A peer sees the token of a protected request in the clear, so an unprotected
// response carrying a different token must not answer that request (RFC 7252
// section 5.3.2), even when both tokens share the deprecated Token.Hash.
func TestOSCOREUDPUnprotectedResponseWithCollidingTokenIsRejected(t *testing.T) {
	peer, err := net.ListenUDP("udp", &net.UDPAddr{IP: net.ParseIP("127.0.0.1")})
	require.NoError(t, err)
	defer func() { require.NoError(t, peer.Close()) }()

	requestToken := message.Token{0x01, 0x02, 0x03, 0x04, 0x05, 0x06, 0x07}
	forgedToken := message.Token{0x42, 0x01, 0x02, 0x03, 0x04, 0x05, 0x06, 0xf7}
	require.Equal(t, testutil.TokenHash(requestToken), testutil.TokenHash(forgedToken), "the tokens must share a hash")

	// The peer sends the positive control only once the client refused the
	// forged response. The diagnostics report a response that was matched to a
	// request handler: the forged one must not be.
	forgedRefused := make(chan struct{})
	var forgedRefusedOnce sync.Once
	var forgedMatched atomic.Bool
	forgedTokenField := fmt.Sprintf("token=%x", forgedToken)
	debug := func(format string, args ...any) {
		line := fmt.Sprintf(format, args...)
		if strings.Contains(line, forgedTokenField) && strings.Contains(line, "response matched token handler") {
			forgedMatched.Store(true)
		}
	}

	cc, err := udp.Dial(peer.LocalAddr().String(),
		options.WithOSCORE(newUDPOSCOREProcessor(t, "client", "server", false)),
		options.WithErrors(func(err error) {
			if errors.Is(err, oscore.ErrOSCORERequired) {
				forgedRefusedOnce.Do(func() { close(forgedRefused) })
			}
		}),
		options.WithDebug(debug))
	require.NoError(t, err)
	defer func() { require.NoError(t, cc.Close()) }()

	peerDone := make(chan error, 1)
	require.NoError(t, peer.SetReadDeadline(time.Now().Add(5*time.Second)))
	go func() {
		peerDone <- func() error {
			buffer := make([]byte, 1500)
			read, addr, readErr := peer.ReadFromUDP(buffer)
			if readErr != nil {
				return readErr
			}
			protected := message.Message{Options: make(message.Options, 0, 16)}
			if _, decodeErr := coder.DefaultCoder.Decode(buffer[:read], &protected); decodeErr != nil {
				return decodeErr
			}
			if !protected.Options.HasOption(message.OSCORE) {
				return errors.New("request was not protected")
			}
			if !bytes.Equal(protected.Token, requestToken) {
				return fmt.Errorf("request carried token %v", protected.Token)
			}
			send := func(response message.Message) error {
				size, sizeErr := coder.DefaultCoder.Size(response)
				if sizeErr != nil {
					return sizeErr
				}
				datagram := make([]byte, size)
				written, encodeErr := coder.DefaultCoder.Encode(response, datagram)
				if encodeErr != nil {
					return encodeErr
				}
				_, writeErr := peer.WriteToUDP(datagram[:written], addr)
				return writeErr
			}
			if sendErr := send(message.Message{
				Code:      codes.Content,
				Type:      message.NonConfirmable,
				MessageID: 1,
				Token:     forgedToken,
				Payload:   []byte("forged"),
			}); sendErr != nil {
				return sendErr
			}
			select {
			case <-forgedRefused:
			case <-time.After(5 * time.Second):
				return errors.New("the forged response was not refused")
			}
			// Positive control: an unprotected OSCORE processing error with
			// the request token answers the request (RFC 8613 section 8.3),
			// so the client still waits for the response after it refused
			// the forged one.
			return send(message.Message{
				Code:      codes.Unauthorized,
				Type:      message.NonConfirmable,
				MessageID: 2,
				Token:     requestToken,
				Payload:   []byte("unprotected error"),
			})
		}()
	}()

	// A safety net only: the peer answers the request right away.
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	req, err := cc.NewGetRequest(ctx, "/secret")
	require.NoError(t, err)
	defer cc.ReleaseMessage(req)
	req.SetToken(requestToken)
	req.SetType(message.NonConfirmable)

	response, err := cc.Do(req)
	require.NoError(t, <-peerDone)
	require.NoError(t, err)
	defer cc.ReleaseMessage(response)
	body, err := response.ReadBody()
	require.NoError(t, err)
	require.False(t, forgedMatched.Load(), "unprotected response with another token was matched to a protected request")
	require.NotEqual(t, []byte("forged"), body, "unprotected response with another token answered a protected request")
	require.Equal(t, codes.Unauthorized, response.Code())
	require.Equal(t, requestToken, response.Token())
	require.Equal(t, []byte("unprotected error"), body)
	require.True(t, oscore.IsUnprotectedProcessingError(response.Context()))
}

// TestOSCOREStrictPolicyRejectsPlaintextRequestOfAnyMethodCode checks that a
// plaintext request with an unassigned method code (RFC 7252 §12.1.1) is
// subject to oscore.PlaintextDisabled like GET..iPATCH and never reaches the
// handler.
func TestOSCOREStrictPolicyRejectsPlaintextRequestOfAnyMethodCode(t *testing.T) {
	listener, err := coapNet.NewListenUDP("udp", "127.0.0.1:0")
	require.NoError(t, err)
	var handled atomic.Int32
	serverErrors := make(chan error, 8)
	server := udp.NewServer(
		options.WithOSCORE(newUDPOSCOREProcessor(t, "server", "client", false)),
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

	rawClient, err := udp.Dial(listener.LocalAddr().String())
	require.NoError(t, err)
	defer func() { require.NoError(t, rawClient.Close()) }()
	tokenID := byte(0)
	for _, code := range []codes.Code{codes.GET, codes.IPATCH + 1, 31} {
		for _, typ := range []message.Type{message.Confirmable, message.NonConfirmable} {
			tokenID++
			t.Run(fmt.Sprintf("%v/%v", code, typ), func(t *testing.T) {
				// The server sends no acknowledgement for a rejected
				// request, so a confirmable write ends with its context.
				ctx, cancel := context.WithTimeout(context.Background(), 500*time.Millisecond)
				defer cancel()
				request := rawClient.AcquireMessage(ctx)
				defer rawClient.ReleaseMessage(request)
				request.SetCode(code)
				request.SetType(typ)
				request.SetToken(message.Token{tokenID})
				require.NoError(t, request.SetPath("/secret"))
				writeErr := rawClient.WriteMessage(request)
				if typ == message.NonConfirmable {
					require.NoError(t, writeErr)
				} else {
					require.ErrorIs(t, writeErr, context.DeadlineExceeded)
				}

				select {
				case serverErr := <-serverErrors:
					require.ErrorIs(t, serverErr, oscore.ErrPlaintextDisabled)
				case <-time.After(2 * time.Second):
					require.Fail(t, "strict OSCORE policy did not reject the plaintext request")
				}
				require.Zero(t, handled.Load(), "plaintext request reached the application")
			})
		}
	}
}

// TestOSCOREPlaintextAllowedStillHandlesUnassignedMethodCode checks that an
// endpoint whose plaintext policy allows plaintext still hands a plaintext
// request with an unassigned method code to its handler.
func TestOSCOREPlaintextAllowedStillHandlesUnassignedMethodCode(t *testing.T) {
	listener, err := coapNet.NewListenUDP("udp", "127.0.0.1:0")
	require.NoError(t, err)
	handled := make(chan codes.Code, 1)
	server := udp.NewServer(
		options.WithOSCORE(newUDPOSCOREProcessor(t, "server", "client", true)),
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
	rawClient, err := udp.Dial(listener.LocalAddr().String())
	require.NoError(t, err)
	defer func() { require.NoError(t, rawClient.Close()) }()
	request := rawClient.AcquireMessage(context.Background())
	defer rawClient.ReleaseMessage(request)
	request.SetCode(codes.IPATCH + 1)
	request.SetType(message.NonConfirmable)
	request.SetToken(message.Token{0x08})
	require.NoError(t, request.SetPath("/plain"))
	require.NoError(t, rawClient.WriteMessage(request))
	select {
	case code := <-handled:
		require.Equal(t, codes.IPATCH+1, code)
	case <-time.After(2 * time.Second):
		require.Fail(t, "the plaintext request was not handled")
	}
}

// TestOSCOREStrictPolicyNeverDeliversReservedClassToHandler checks that over
// UDP a plaintext message of the reserved classes (1.xx, 6.xx, 7.xx), which is
// neither a request nor a response, does not reach the handler either, also on
// a connection that exists: it is rejected as a message format error.
func TestOSCOREStrictPolicyNeverDeliversReservedClassToHandler(t *testing.T) {
	listener, err := coapNet.NewListenUDP("udp", "127.0.0.1:0")
	require.NoError(t, err)
	var handled atomic.Int32
	server := udp.NewServer(
		options.WithOSCORE(newUDPOSCOREProcessor(t, "server", "client", false)),
		options.WithHandlerFunc(func(_ *responsewriter.ResponseWriter[*client.Conn], _ *pool.Message) {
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
			require.Fail(t, "strict OSCORE server did not stop")
		}
	}()

	rawClient, err := udp.Dial(listener.LocalAddr().String())
	require.NoError(t, err)
	defer func() { require.NoError(t, rawClient.Close()) }()
	// The server creates a connection for the first request, which it then
	// rejects; the messages that follow reach that connection.
	first := rawClient.AcquireMessage(context.Background())
	first.SetCode(codes.GET)
	first.SetType(message.NonConfirmable)
	first.SetToken(message.Token{0xff})
	require.NoError(t, first.SetPath("/secret"))
	require.NoError(t, rawClient.WriteMessage(first))
	rawClient.ReleaseMessage(first)
	for i, code := range []codes.Code{32, 63, 192, 224, 234} {
		t.Run(code.String(), func(t *testing.T) {
			// The non-confirmable message is sent first and is dropped
			// silently; the confirmable one that follows is answered with a
			// Reset.
			for _, typ := range []message.Type{message.NonConfirmable, message.Confirmable} {
				ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
				request := rawClient.AcquireMessage(ctx)
				request.SetCode(code)
				request.SetType(typ)
				request.SetToken(message.Token{byte(i), byte(typ)})
				require.NoError(t, request.SetPath("/secret"))
				writeErr := rawClient.WriteMessage(request)
				rawClient.ReleaseMessage(request)
				cancel()
				if typ == message.Confirmable {
					require.ErrorIs(t, writeErr, client.ErrMessageReset, "the server must reset the message")
				} else {
					require.NoError(t, writeErr)
				}
			}
			require.Zero(t, handled.Load(), "a message of a reserved class reached the application")
		})
	}
	// A handler started for any of the messages would run by now.
	require.Never(t, func() bool { return handled.Load() != 0 }, 200*time.Millisecond, 10*time.Millisecond,
		"a message of a reserved class reached the application")
}

// TestOSCORERefusesToSendRequestOfUnassignedMethodCode checks that a request
// with an unassigned method code is not sent in plaintext by an endpoint with
// OSCORE: OSCORE protects only GET..iPATCH, so such a request fails, as does
// a message whose code has a reserved class.
func TestOSCORERefusesToSendRequestOfUnassignedMethodCode(t *testing.T) {
	listener, err := coapNet.NewListenUDP("udp", "127.0.0.1:0")
	require.NoError(t, err)
	var handled atomic.Int32
	server := udp.NewServer(
		options.WithOSCORE(newUDPOSCOREProcessor(t, "server", "client", true)),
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

	cc, err := udp.Dial(listener.LocalAddr().String(),
		options.WithOSCORE(newUDPOSCOREProcessor(t, "client", "server", false)))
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

// TestReservedClassReplyIsReplacedAndConnectionGoesOn checks that a handler
// reply with a code of a reserved class, which is not a response, is reported
// and replaced with 5.00, and that the connection keeps serving requests.
func TestReservedClassReplyIsReplacedAndConnectionGoesOn(t *testing.T) {
	listener, err := coapNet.NewListenUDP("udp", "127.0.0.1:0")
	require.NoError(t, err)
	serverErrors := make(chan error, 8)
	var reservedCalls atomic.Int32
	server := udp.NewServer(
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
				reservedCalls.Add(1)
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
	cc, err := udp.Dial(listener.LocalAddr().String())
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

	// No block-wise transfer of the replaced reply was kept: a request for
	// its second block reaches the handler again.
	ctxBlock, cancelBlock := context.WithTimeout(context.Background(), time.Second)
	defer cancelBlock()
	blockReq, err := cc.NewGetRequest(ctxBlock, "/reserved")
	require.NoError(t, err)
	block, err := blockwise.EncodeBlockOption(blockwise.SZX1024, 1, false)
	require.NoError(t, err)
	blockReq.SetOptionUint32(message.Block2, block)
	resp, err = cc.Do(blockReq)
	cc.ReleaseMessage(blockReq)
	require.NoError(t, err)
	require.Equal(t, codes.InternalServerError, resp.Code())
	cc.ReleaseMessage(resp)
	require.EqualValues(t, 2, reservedCalls.Load(), "the second block was served from a kept transfer")

	// The connection goes on.
	ctx2, cancel2 := context.WithTimeout(context.Background(), time.Second)
	defer cancel2()
	resp, err = cc.Get(ctx2, "/ok")
	require.NoError(t, err)
	require.Equal(t, codes.Content, resp.Code())
	cc.ReleaseMessage(resp)
}

// TestReservedClassReplyOfProcessorHandlerKeepsConnection checks that a reply
// with a code of a reserved class, set by a handler that a processor passes to
// ProcessReceivedMessageWithHandler in place of the configured one, is
// replaced with 5.00 as well. On an endpoint with OSCORE that accepts a
// plaintext request, sending it would fail as an unprotected request, and that
// failure closed the connection with every exchange on it.
func TestReservedClassReplyOfProcessorHandlerKeepsConnection(t *testing.T) {
	listener, err := coapNet.NewListenUDP("udp", "127.0.0.1:0")
	require.NoError(t, err)
	serverErrors := make(chan error, 8)
	var closed atomic.Bool
	reservedHandler := func(w *responsewriter.ResponseWriter[*client.Conn], _ *pool.Message) {
		if errS := w.SetResponse(codes.Code(32), message.TextPlain, bytes.NewReader([]byte("reserved"))); errS != nil {
			t.Errorf("cannot set response: %v", errS)
		}
	}
	server := udp.NewServer(
		options.WithOSCORE(newUDPOSCOREProcessor(t, "server", "client", true)),
		options.WithErrors(func(err error) {
			select {
			case serverErrors <- err:
			default:
			}
		}),
		options.WithOnNewConn(func(cc *client.Conn) {
			cc.AddOnClose(func() { closed.Store(true) })
		}),
		options.WithHandlerFunc(func(w *responsewriter.ResponseWriter[*client.Conn], _ *pool.Message) {
			if errS := w.SetResponse(codes.Content, message.TextPlain, bytes.NewReader([]byte("ok"))); errS != nil {
				t.Errorf("cannot set response: %v", errS)
			}
		}),
		options.WithProcessReceivedMessageFunc(func(req *pool.Message, cc *client.Conn, handler config.HandlerFunc[*client.Conn]) {
			if path, errP := req.Path(); errP == nil && path == "/reserved" {
				cc.ProcessReceivedMessageWithHandler(req, reservedHandler)
				return
			}
			cc.ProcessReceivedMessageWithHandler(req, handler)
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
	cc, err := udp.Dial(listener.LocalAddr().String())
	require.NoError(t, err)
	defer func() { require.NoError(t, cc.Close()) }()

	request, err := cc.NewGetRequest(context.Background(), "/reserved")
	require.NoError(t, err)
	request.SetType(message.NonConfirmable)
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	request.SetContext(ctx)
	resp, err := cc.Do(request)
	cc.ReleaseMessage(request)
	require.NoError(t, err)
	require.Equal(t, codes.InternalServerError, resp.Code())
	cc.ReleaseMessage(resp)
	select {
	case serverErr := <-serverErrors:
		require.ErrorContains(t, serverErr, "a response needs a response code")
	case <-time.After(2 * time.Second):
		require.Fail(t, "the reserved-class reply was not reported")
	}

	// No-Response 16 suppresses 5.xx (RFC 7967 §2.1): the replacement 5.00 is
	// not sent either, and the reply is still reported.
	suppressed, err := cc.NewGetRequest(context.Background(), "/reserved")
	require.NoError(t, err)
	suppressed.SetType(message.NonConfirmable)
	suppressed.SetOptionUint32(message.NoResponse, 16)
	ctxSuppressed, cancelSuppressed := context.WithTimeout(context.Background(), 300*time.Millisecond)
	defer cancelSuppressed()
	suppressed.SetContext(ctxSuppressed)
	_, err = cc.Do(suppressed)
	cc.ReleaseMessage(suppressed)
	require.ErrorIs(t, err, context.DeadlineExceeded)
	select {
	case serverErr := <-serverErrors:
		require.ErrorContains(t, serverErr, "No-Response suppresses InternalServerError: nothing is sent")
	case <-time.After(2 * time.Second):
		require.Fail(t, "the suppressed reserved-class reply was not reported")
	}

	ctx2, cancel2 := context.WithTimeout(context.Background(), time.Second)
	defer cancel2()
	resp, err = cc.Get(ctx2, "/ok")
	require.NoError(t, err)
	require.Equal(t, codes.Content, resp.Code())
	cc.ReleaseMessage(resp)
	require.False(t, closed.Load(), "the server closed the connection")
}

// The payloads of an OSCORE Q-Block notification after its first set of
// MAX_PAYLOADS answer the request of the client to continue: the client gets
// the whole notification, in every set, and the observation goes on.
func TestOSCOREQBlock2ObserveNotificationInSeveralSets(t *testing.T) {
	for _, typ := range []message.Type{message.NonConfirmable, message.Confirmable} {
		for _, final := range []bool{false, true} {
			t.Run(fmt.Sprintf("type=%v/final=%v", typ, final), func(t *testing.T) {
				testOSCOREQBlock2ObserveNotificationInSeveralSets(t, typ, final)
			})
		}
	}
}

// The server ends an observation that a FETCH in several Q-Block1 payloads
// registered: OSCORE takes the first payload for the registration, Q-Block the
// one that completes the body.
func TestOSCOREQBlock1ObserveFinalNotification(t *testing.T) {
	for _, typ := range []message.Type{message.NonConfirmable, message.Confirmable} {
		for _, answer := range []int{7, 3000} {
			t.Run(fmt.Sprintf("type=%v/answer=%d", typ, answer), func(t *testing.T) {
				testOSCOREQBlock1ObserveFinalNotification(t, typ, answer)
			})
		}
	}
}

func testOSCOREQBlock1ObserveFinalNotification(t *testing.T, typ message.Type, answer int) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	listener, err := coapNet.NewListenUDP("udp", "127.0.0.1:0")
	require.NoError(t, err)
	registered := make(chan func(code codes.Code, observe int, body []byte) error, 1)
	logErrors := options.WithErrors(func(err error) { t.Logf("error: %v", err) })
	server := udp.NewServer(
		logErrors,
		options.WithOSCORE(newUDPOSCOREProcessor(t, "server", "client", false)),
		options.WithQBlockwise(options.QBlockwiseAuto),
		options.WithBlockwise(true, blockwise.SZX64, 5*time.Second),
		options.WithHandlerFunc(func(w *responsewriter.ResponseWriter[*client.Conn], req *pool.Message) {
			if errS := w.SetResponse(codes.Content, message.AppOctets, bytes.NewReader(bytes.Repeat([]byte("i"), answer))); errS != nil {
				t.Errorf("set response: %v", errS)
			}
			if observe, errO := req.Observe(); errO != nil || observe != 0 {
				return
			}
			w.Message().SetObserve(1)
			conn, token := w.Conn(), bytes.Clone(req.Token())
			registered <- func(code codes.Code, observe int, body []byte) error {
				notification := conn.AcquireMessage(conn.Context())
				defer conn.ReleaseMessage(notification)
				notification.SetCode(code)
				notification.SetToken(token)
				notification.SetType(typ)
				if observe >= 0 {
					notification.SetObserve(uint32(observe))
				}
				notification.SetContentFormat(message.AppOctets)
				notification.SetBody(bytes.NewReader(body))
				return conn.WriteMessage(notification)
			}
		}),
	)
	serverDone := make(chan error, 1)
	go func() { serverDone <- server.Serve(listener) }()
	defer func() {
		server.Stop()
		require.NoError(t, <-serverDone)
	}()
	cc, err := udp.Dial(listener.LocalAddr().String(),
		logErrors,
		options.WithOSCORE(newUDPOSCOREProcessor(t, "client", "server", false)),
		options.WithQBlockwise(options.QBlockwiseOnly),
		options.WithBlockwise(true, blockwise.SZX64, 5*time.Second),
	)
	require.NoError(t, err)
	defer func() { require.NoError(t, cc.Close()) }()

	received := make(chan string, 4)
	req, err := cc.NewObserveRequest(ctx, "/observe")
	require.NoError(t, err)
	defer cc.ReleaseMessage(req)
	req.SetCode(codes.FETCH)
	req.SetType(typ)
	req.SetContentFormat(message.AppOctets)
	req.SetBody(bytes.NewReader(bytes.Repeat([]byte("q"), 300)))
	_, err = cc.DoObserve(req, func(resp *pool.Message) {
		body, errR := resp.ReadBody()
		if errR != nil {
			t.Errorf("read notification: %v", errR)
		}
		received <- fmt.Sprintf("%v %v %s", resp.Code(), resp.HasOption(message.Observe), body)
	})
	require.NoError(t, err)
	next := func(code codes.Code, observe bool, body string) {
		t.Helper()
		select {
		case got := <-received:
			require.Equal(t, fmt.Sprintf("%v %v %s", code, observe, body), got)
		case <-ctx.Done():
			require.Fail(t, "the notification did not arrive")
		}
	}
	next(codes.Content, true, strings.Repeat("i", answer))
	write := <-registered
	for i, body := range []string{"small", strings.Repeat("n", 200)} {
		require.NoError(t, write(codes.Content, 2+i, []byte(body)))
		next(codes.Content, true, body)
	}
	body := strings.Repeat("final", 40)
	require.NoError(t, write(codes.NotFound, -1, []byte(body)))
	next(codes.NotFound, false, body)
}

func testOSCOREQBlock2ObserveNotificationInSeveralSets(t *testing.T, typ message.Type, final bool) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	listener, err := coapNet.NewListenUDP("udp", "127.0.0.1:0")
	require.NoError(t, err)
	registered := make(chan func(code codes.Code, observe int, body []byte) error, 1)
	server := udp.NewServer(
		options.WithOSCORE(newUDPOSCOREProcessor(t, "server", "client", false)),
		options.WithQBlockwise(options.QBlockwiseAuto),
		options.WithBlockwise(true, blockwise.SZX1024, 5*time.Second),
		options.WithHandlerFunc(func(w *responsewriter.ResponseWriter[*client.Conn], req *pool.Message) {
			if errS := w.SetResponse(codes.Content, message.AppOctets, bytes.NewReader([]byte("initial"))); errS != nil {
				t.Errorf("set response: %v", errS)
			}
			if observe, errO := req.Observe(); errO != nil || observe != 0 {
				return
			}
			w.Message().SetObserve(1)
			conn, token := w.Conn(), bytes.Clone(req.Token())
			registered <- func(code codes.Code, observe int, body []byte) error {
				notification := conn.AcquireMessage(conn.Context())
				defer conn.ReleaseMessage(notification)
				notification.SetCode(code)
				notification.SetToken(token)
				notification.SetType(typ)
				if observe >= 0 {
					notification.SetObserve(uint32(observe))
				}
				notification.SetContentFormat(message.AppOctets)
				notification.SetBody(bytes.NewReader(body))
				return conn.WriteMessage(notification)
			}
		}),
	)
	serverDone := make(chan error, 1)
	go func() { serverDone <- server.Serve(listener) }()
	defer func() {
		server.Stop()
		require.NoError(t, <-serverDone)
	}()
	cc, err := udp.Dial(listener.LocalAddr().String(),
		options.WithOSCORE(newUDPOSCOREProcessor(t, "client", "server", false)),
		options.WithQBlockwise(options.QBlockwiseOnly),
		options.WithBlockwise(true, blockwise.SZX1024, 5*time.Second),
	)
	require.NoError(t, err)
	defer func() { require.NoError(t, cc.Close()) }()

	type notification struct {
		code    codes.Code
		observe bool
		body    []byte
	}
	received := make(chan notification, 4)
	req, err := cc.NewObserveRequest(ctx, "/observe")
	require.NoError(t, err)
	defer cc.ReleaseMessage(req)
	req.SetType(typ)
	_, err = cc.DoObserve(req, func(resp *pool.Message) {
		body, errR := resp.ReadBody()
		if errR != nil {
			t.Errorf("read notification: %v", errR)
		}
		received <- notification{code: resp.Code(), observe: resp.HasOption(message.Observe), body: body}
	})
	require.NoError(t, err)
	next := func(want notification) {
		t.Helper()
		select {
		case got := <-received:
			require.Equal(t, want.code, got.code)
			require.Equal(t, want.observe, got.observe)
			require.True(t, bytes.Equal(want.body, got.body), "length %d, want %d", len(got.body), len(want.body))
		case <-ctx.Done():
			require.Fail(t, "the notification did not arrive")
		}
	}
	next(notification{code: codes.Content, observe: true, body: []byte("initial")})
	write := <-registered
	// 25 payloads are three sets, 12 payloads are two.
	if final {
		body := bytes.Repeat([]byte("final"), 2300)
		require.NoError(t, write(codes.NotFound, -1, body))
		next(notification{code: codes.NotFound, body: body})
		return
	}
	for i, size := range []int{25 * 1024, 11000, 10} {
		body := bytes.Repeat([]byte{byte('a' + i)}, size)
		require.NoError(t, write(codes.Content, 2+i, body))
		next(notification{code: codes.Content, observe: true, body: body})
	}
}
