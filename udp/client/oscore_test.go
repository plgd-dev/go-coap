package client

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net"
	"strconv"
	"testing"
	"time"

	"github.com/plgd-dev/go-coap/v3/internal/observationidentity"
	"github.com/plgd-dev/go-coap/v3/internal/receivedcontext"
	"github.com/plgd-dev/go-coap/v3/message"
	"github.com/plgd-dev/go-coap/v3/message/codes"
	"github.com/plgd-dev/go-coap/v3/message/pool"
	coapNet "github.com/plgd-dev/go-coap/v3/net"
	"github.com/plgd-dev/go-coap/v3/net/blockwise"
	"github.com/plgd-dev/go-coap/v3/net/observation"
	"github.com/plgd-dev/go-coap/v3/net/oscore"
	"github.com/plgd-dev/go-coap/v3/net/responsewriter"
	"github.com/plgd-dev/go-coap/v3/options/config"
	coapSync "github.com/plgd-dev/go-coap/v3/pkg/sync"
	"github.com/plgd-dev/go-coap/v3/pkg/sync/atomic"
	"github.com/plgd-dev/go-coap/v3/udp/coder"
	"github.com/stretchr/testify/require"
)

type responseRecordingSession struct {
	*recordingSession
	onWrite func(*pool.Message) error
}

type failingOSCOREReplayStore struct {
	saveErr error
}

func (s failingOSCOREReplayStore) Load() (oscore.ReplayWindowState, error) {
	return oscore.ReplayWindowState{}, nil
}

func (s failingOSCOREReplayStore) Save(oscore.ReplayWindowState) error {
	return s.saveErr
}

func (s *responseRecordingSession) WriteMessage(req *pool.Message) error {
	if s.onWrite != nil {
		return s.onWrite(req)
	}
	return s.recordingSession.WriteMessage(req)
}

func TestObserveCancellationRequiresMatchingRegistrationOptions(t *testing.T) {
	const token = "observe-token"
	registrationOptions := message.Options{
		{ID: message.Observe},
		{ID: message.URIPath, Value: []byte("resource")},
	}
	securityContext, err := oscore.NewContext(oscore.ContextConfig{
		UnsafeVolatileSenderSequence: true,
		AcceptReplayStateLoss:        true,
		MasterSecret:                 []byte("observe cancellation test"),
		SenderID:                     []byte("client"),
		RecipientID:                  []byte("server"),
	})
	require.NoError(t, err)
	_, observeExchange, err := securityContext.ProtectRequest(message.Message{
		Code: codes.GET, Options: registrationOptions,
	})
	require.NoError(t, err)
	cc := &Conn{
		oscoreObservations: map[string]udpOSCORERequestContext{
			token: {options: observationidentity.NewRequestOptions(registrationOptions), exchange: observeExchange, arrival: 1},
		},
	}
	req := pool.NewMessage(context.Background())
	resp := pool.NewMessage(context.Background())
	cancellationOptions := message.Options{
		{ID: message.Observe, Value: []byte{1}},
		{ID: message.URIPath, Value: []byte("different-resource")},
	}
	req.SetMessage(message.Message{Code: codes.GET, Token: message.Token(token), Options: cancellationOptions})
	resp.SetCode(codes.Content)
	// The cancellation arrives after the registration.
	binding := udpOSCORERequestContext{options: observationidentity.NewRequestOptions(cancellationOptions), arrival: 2}
	require.NoError(t, cc.updateOSCOREObservationForResponse(req, resp, binding))
	if _, exists := cc.oscoreObservations[token]; !exists {
		t.Fatal("cancellation with different request options removed the Observe registration")
	}

	cancellationOptions[1].Value = []byte("resource")
	req.SetMessage(message.Message{Code: codes.GET, Token: message.Token(token), Options: cancellationOptions})
	binding.options = observationidentity.NewRequestOptions(cancellationOptions)
	require.NoError(t, cc.updateOSCOREObservationForResponse(req, resp, binding))
	if _, exists := cc.oscoreObservations[token]; exists {
		t.Fatal("cancellation with matching request options did not remove the Observe registration")
	}
}

func TestUnprotectedErrorResponseRetainsOSCOREExchange(t *testing.T) {
	for _, test := range []struct {
		name                string
		code                codes.Code
		wantErr             error
		wantRetained        bool
		wantProcessingError bool
		proxied             bool
		wantProxyError      bool
	}{
		{name: "decryption error", code: codes.BadRequest, wantProcessingError: true, wantRetained: true},
		{name: "unknown context", code: codes.Unauthorized, wantProcessingError: true, wantRetained: true},
		{name: "decode error", code: codes.BadOption, wantProcessingError: true, wantRetained: true},
		{name: "application not found", code: codes.NotFound, wantErr: oscore.ErrOSCORERequired, wantRetained: true},
		{name: "application server error", code: codes.InternalServerError, wantErr: oscore.ErrOSCORERequired, wantRetained: true},
		{name: "plaintext success", code: codes.Content, wantErr: oscore.ErrOSCORERequired, wantRetained: true},
		{name: "proxy rejection", code: codes.Forbidden, wantRetained: true, proxied: true, wantProxyError: true},
		{name: "direct rejection", code: codes.Forbidden, wantErr: oscore.ErrOSCORERequired, wantRetained: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			securityContext, err := oscore.NewContext(oscore.ContextConfig{
				UnsafeVolatileSenderSequence: true,
				AcceptReplayStateLoss:        true,
				MasterSecret:                 []byte("processing error response test"),
				SenderID:                     []byte("client"),
				RecipientID:                  []byte("server"),
			})
			require.NoError(t, err)
			request, exchange, err := securityContext.ProtectRequest(message.Message{
				Code: codes.GET, Token: message.Token{1},
			})
			require.NoError(t, err)
			cc := &Conn{oscoreExchanges: oscore.NewExchangeTracker[udpOSCOREExchange]()}
			record := &udpOSCOREExchangeRecord{
				exchange: udpOSCOREExchange{
					context:  securityContext,
					exchange: exchange,
					proxied:  test.proxied,
					expires:  time.Now().Add(time.Minute),
				},
				state: udpOSCOREExchangeSent,
			}
			record.exchange.record = record
			cc.oscoreExchanges[string(request.Token)] = record.exchange
			response := pool.NewMessage(context.Background())
			response.SetMessage(message.Message{Code: test.code, Token: request.Token})

			err = cc.unprotectIncomingResponse(response)
			if test.wantErr != nil {
				require.ErrorIs(t, err, test.wantErr)
			} else {
				require.NoError(t, err)
			}
			_, retained := cc.oscoreExchanges[string(request.Token)]
			require.Equal(t, test.wantRetained, retained)
			require.Equal(t, test.wantProcessingError, oscore.IsUnprotectedProcessingError(response.Context()))
			require.Equal(t, test.wantProxyError, oscore.IsUnprotectedProxyError(response.Context()))
		})
	}
}

func TestSpoofedUnprotectedProcessingErrorDoesNotDiscardProtectedResponse(t *testing.T) {
	secret := []byte("processing error cannot terminate exchange")
	clientContext, err := oscore.NewContext(oscore.ContextConfig{
		UnsafeVolatileSenderSequence: true,
		AcceptReplayStateLoss:        true,
		MasterSecret:                 secret,
		SenderID:                     []byte("client"),
		RecipientID:                  []byte("server"),
	})
	require.NoError(t, err)
	serverContext, err := oscore.NewContext(oscore.ContextConfig{
		UnsafeVolatileSenderSequence: true,
		AcceptReplayStateLoss:        true,
		MasterSecret:                 secret,
		SenderID:                     []byte("server"),
		RecipientID:                  []byte("client"),
	})
	require.NoError(t, err)
	clientProcessor, err := oscore.NewProcessor(oscore.ProcessorConfig{
		Contexts: []*oscore.Context{clientContext},
	})
	require.NoError(t, err)
	request, clientExchange, err := clientContext.ProtectRequest(message.Message{
		Code: codes.GET, Token: message.Token{0x41},
	})
	require.NoError(t, err)
	_, serverExchange, err := serverContext.UnprotectRequest(request)
	require.NoError(t, err)

	expires := time.Now().Add(ExchangeLifetime)
	key := string(request.Token)
	cc := &Conn{
		oscoreProcessor:         clientProcessor,
		oscoreExchanges:         oscore.NewExchangeTracker[udpOSCOREExchange](),
		oscoreRequiredResponses: oscore.NewResponseRequirements(),
	}
	record := &udpOSCOREExchangeRecord{
		exchange: udpOSCOREExchange{
			context:  clientContext,
			exchange: clientExchange,
			expires:  expires,
		},
		state: udpOSCOREExchangeSent,
	}
	record.exchange.record = record
	cc.oscoreExchanges[key] = record.exchange
	cc.oscoreRequiredResponses.Add(key, clientExchange, time.Time{})

	spoofedError := pool.NewMessage(context.Background())
	spoofedError.SetMessage(message.Message{Code: codes.Unauthorized, Token: request.Token})
	require.NoError(t, cc.unprotectIncomingResponse(spoofedError))
	require.True(t, oscore.IsUnprotectedProcessingError(spoofedError.Context()))
	require.Contains(t, cc.oscoreExchanges, key)
	require.True(t, cc.oscoreRequiredResponses.Has(key, time.Now()))
	require.Equal(t, expires, cc.oscoreExchanges[key].expires)

	protected, err := serverContext.ProtectResponse(message.Message{
		Code:    codes.Content,
		Token:   request.Token,
		Payload: []byte("authenticated"),
	}, serverExchange)
	require.NoError(t, err)
	authenticatedResponse := pool.NewMessage(context.Background())
	authenticatedResponse.SetMessage(protected)
	require.NoError(t, cc.unprotectIncomingResponse(authenticatedResponse))
	require.False(t, oscore.IsUnprotectedProcessingError(authenticatedResponse.Context()))
	require.Equal(t, codes.Content, authenticatedResponse.Code())
	payload, err := authenticatedResponse.ReadBody()
	require.NoError(t, err)
	require.Equal(t, []byte("authenticated"), payload)
	require.NotContains(t, cc.oscoreExchanges, key)
}

func TestProtectOutgoingRequestPreservesControlMessage(t *testing.T) {
	securityContext, err := oscore.NewContext(oscore.ContextConfig{
		UnsafeVolatileSenderSequence: true,
		AcceptReplayStateLoss:        true,
		MasterSecret:                 []byte("control message test secret"),
		SenderID:                     []byte("client"),
		RecipientID:                  []byte("server"),
	})
	require.NoError(t, err)
	processor, err := oscore.NewProcessor(oscore.ProcessorConfig{Contexts: []*oscore.Context{securityContext}})
	require.NoError(t, err)

	session := newRecordingSession()
	defer session.Close()
	cfg := DefaultConfig
	cfg.OSCORE = processor
	cc := NewConnWithOpts(session, &cfg)
	defer cc.Close()

	request := cc.AcquireMessage(context.Background())
	defer cc.ReleaseMessage(request)
	request.SetCode(codes.GET)
	request.SetToken(message.Token{0x42})
	request.SetControlMessage(&coapNet.ControlMessage{
		Dst:     net.IPv4(203, 0, 113, 10),
		Src:     net.IPv4(192, 0, 2, 20),
		IfIndex: 7,
	})

	wireRequest, release, err := cc.protectOutgoingRequest(request)
	require.NoError(t, err)
	require.NotNil(t, release)
	defer release(false)

	controlMessage := wireRequest.ControlMessage()
	require.NotNil(t, controlMessage)
	require.True(t, controlMessage.Dst.Equal(request.ControlMessage().Dst))
	require.True(t, controlMessage.Src.Equal(request.ControlMessage().Src))
	require.Equal(t, request.ControlMessage().IfIndex, controlMessage.IfIndex)
}

func TestOSCOREOuterBlockwiseUsesConfiguredMaxReassembledPayloadSize(t *testing.T) {
	for _, test := range []struct {
		name string
		size uint32
		want int64
	}{
		{name: "configured", size: 4096, want: 4096},
		{name: "zero uses default", size: 0, want: oscore.MaxUnfragmentedSize},
	} {
		t.Run(test.name, func(t *testing.T) {
			session := newRecordingSession()
			defer session.Close()
			cfg := DefaultConfig
			securityContext, err := oscore.NewContext(oscore.ContextConfig{
				UnsafeVolatileSenderSequence: true,
				AcceptReplayStateLoss:        true,
				MasterSecret:                 []byte("outer blockwise limit test"),
				SenderID:                     []byte("client"),
				RecipientID:                  []byte("server"),
			})
			require.NoError(t, err)
			cfg.OSCORE, err = oscore.NewProcessor(oscore.ProcessorConfig{Contexts: []*oscore.Context{securityContext}})
			require.NoError(t, err)
			cfg.OSCOREOuterBlockwise = true
			cfg.OSCOREOuterBlockwiseMaxReassembledPayloadSize = test.size
			createBlockWise := func(cc *Conn) *blockwise.BlockWise[*Conn] {
				return blockwise.New(cc, time.Minute, func(error) {}, nil)
			}
			cc := NewConnWithOpts(session, &cfg, WithBlockWise(createBlockWise))
			defer cc.Close()

			request := cc.AcquireMessage(context.Background())
			defer cc.ReleaseMessage(request)
			request.SetCode(codes.POST)
			request.SetToken(message.Token{0x42})
			request.SetType(message.Confirmable)
			request.SetOptionBytes(message.OSCORE, []byte{0})
			block, err := blockwise.EncodeBlockOption(blockwise.SZX1024, 0, true)
			require.NoError(t, err)
			request.SetOptionUint32(message.Block1, block)
			request.SetOptionUint32(message.Size1, uint32(test.want+1))
			request.SetBody(bytes.NewReader(make([]byte, blockwise.SZX1024.Size())))
			response := cc.AcquireMessage(context.Background())
			defer cc.ReleaseMessage(response)
			w := responsewriter.New(response, cc)
			called := false
			cc.blockWise.Handle(w, request, blockwise.SZX1024, 64*1024, &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 5683},
				func(*responsewriter.ResponseWriter[*Conn], *pool.Message) { called = true })
			require.False(t, called)
			require.Equal(t, codes.RequestEntityTooLarge, w.Message().Code())
		})
	}
}

func TestOuterBlockwiseOSCOREUnchangedHandlerResponseRemainsUnmodified(t *testing.T) {
	const masterSecret = "outer blockwise unchanged response"
	clientContext, err := oscore.NewContext(oscore.ContextConfig{
		UnsafeVolatileSenderSequence: true,
		AcceptReplayStateLoss:        true,
		MasterSecret:                 []byte(masterSecret),
		SenderID:                     []byte("client"),
		RecipientID:                  []byte("server"),
	})
	require.NoError(t, err)
	serverContext, err := oscore.NewContext(oscore.ContextConfig{
		UnsafeVolatileSenderSequence: true,
		AcceptReplayStateLoss:        true,
		MasterSecret:                 []byte(masterSecret),
		SenderID:                     []byte("server"),
		RecipientID:                  []byte("client"),
	})
	require.NoError(t, err)
	processor, err := oscore.NewProcessor(oscore.ProcessorConfig{Contexts: []*oscore.Context{serverContext}})
	require.NoError(t, err)
	protected, _, err := clientContext.ProtectRequest(message.Message{
		Code:  codes.GET,
		Token: message.Token{0x47},
		Options: message.Options{
			{ID: message.Observe},
			{ID: message.URIPath, Value: []byte("resource")},
		},
	})
	require.NoError(t, err)

	request := pool.NewMessage(context.Background())
	request.SetMessage(protected)
	request.SetType(message.Confirmable)
	request.SetMessageID(0x1234)
	response := pool.NewMessage(context.Background())
	response.SetToken(request.Token())
	writer := responsewriter.New[*Conn](response, nil)
	cc := &Conn{
		oscoreProcessor:      processor,
		oscoreOuterBlockwise: true,
		errors:               func(error) {},
		responseMsgCache:     newMessageCache(),
	}

	handlerCalled := false
	outerHandler := cc.outerBlockwiseRequestHandler(request, func(_ *responsewriter.ResponseWriter[*Conn], reassembled *pool.Message) {
		handlerCalled = true
		require.True(t, reassembled.HasOption(message.URIPath))
		require.True(t, reassembled.HasOption(message.Observe))
	})
	outerHandler(writer, request)
	require.True(t, handlerCalled)
	require.False(t, response.IsModified(), "request options must not mark an unchanged response modified")
	require.Empty(t, response.Options())

	require.NoError(t, cc.processResponse(responseContext{
		reqType:      request.Type(),
		reqIsRequest: isRequestClassCode(request.Code()),
		reqMessageID: request.MessageID(),
	}, writer))
	require.Equal(t, codes.Empty, response.Code())
	require.Equal(t, message.Acknowledgement, response.Type(),
		"an unchanged response to a confirmable request must produce an empty ACK")
	require.Empty(t, response.Token())
	require.Empty(t, response.Options(),
		"request-only options must not be copied into the empty ACK")
}

func TestOuterBlockwiseOSCORERejectedRequestIsDiscarded(t *testing.T) {
	serverContext, err := oscore.NewContext(oscore.ContextConfig{
		UnsafeVolatileSenderSequence: true,
		AcceptReplayStateLoss:        true,
		MasterSecret:                 []byte("outer blockwise rejected request"),
		SenderID:                     []byte("server"),
		RecipientID:                  []byte("client"),
	})
	require.NoError(t, err)
	processor, err := oscore.NewProcessor(oscore.ProcessorConfig{Contexts: []*oscore.Context{serverContext}})
	require.NoError(t, err)
	forged, err := (oscore.OptionValue{PartialIV: []byte{1}, SenderID: []byte("client"), SenderIDSet: true}).MarshalBinary()
	require.NoError(t, err)

	for name, option := range map[string][]byte{"plaintext": nil, "not authenticated": forged} {
		t.Run(name, func(t *testing.T) {
			request := pool.NewMessage(context.Background())
			request.SetCode(codes.FETCH)
			request.SetType(message.NonConfirmable)
			request.SetMessageID(0x1234)
			request.SetToken(message.Token{0x48})
			request.SetObserve(0)
			request.SetOptionUint32(message.Block2, uint32(blockwise.SZX1024))
			if option != nil {
				request.SetOptionBytes(message.OSCORE, option)
				request.SetBody(bytes.NewReader(make([]byte, 16)))
			}
			writer := responsewriter.New[*Conn](pool.NewMessage(context.Background()), nil)
			var reported error
			cc := &Conn{
				oscoreProcessor:      processor,
				oscoreOuterBlockwise: true,
				errors:               func(err error) { reported = err },
			}

			cc.outerBlockwiseRequestHandler(request, func(*responsewriter.ResponseWriter[*Conn], *pool.Message) {
				t.Error("the handler must not get a request that was rejected")
			})(writer, request)
			require.Error(t, reported)
			code, _, discarded := writer.Discarded()
			require.True(t, discarded, "a rejected request gets no separate response")
			require.Equal(t, codes.Empty, code)
			require.False(t, writer.Message().IsModified())
		})
	}
}

func TestOSCOREOuterBlockwiseRejectsOutgoingPayloadOverLimit(t *testing.T) {
	for _, test := range []struct {
		name string
		run  func(*Conn, *pool.Message) error
	}{
		{
			name: "Do",
			run: func(cc *Conn, request *pool.Message) error {
				_, err := cc.doOuterBlockwise(request)
				return err
			},
		},
		{
			name: "WriteMessage",
			run: func(cc *Conn, request *pool.Message) error {
				request.SetType(message.NonConfirmable)
				return cc.WriteMessage(request)
			},
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			session := newRecordingSession()
			defer session.Close()
			cfg := DefaultConfig
			securityContext, err := oscore.NewContext(oscore.ContextConfig{
				UnsafeVolatileSenderSequence: true,
				AcceptReplayStateLoss:        true,
				MasterSecret:                 []byte("outer blockwise outgoing limit"),
				SenderID:                     []byte("client"),
				RecipientID:                  []byte("server"),
			})
			require.NoError(t, err)
			cfg.OSCORE, err = oscore.NewProcessor(oscore.ProcessorConfig{Contexts: []*oscore.Context{securityContext}})
			require.NoError(t, err)
			cfg.OSCOREOuterBlockwise = true
			cfg.OSCOREOuterBlockwiseMaxReassembledPayloadSize = 4096
			cc := NewConnWithOpts(session, &cfg, WithBlockWise(func(cc *Conn) *blockwise.BlockWise[*Conn] {
				return blockwise.New(cc, time.Minute, func(error) {}, nil)
			}))
			defer cc.Close()

			request := cc.AcquireMessage(context.Background())
			defer cc.ReleaseMessage(request)
			request.SetCode(codes.POST)
			request.SetToken(message.Token{0x42})
			request.SetBody(bytes.NewReader(make([]byte, 4097)))

			require.ErrorIs(t, test.run(cc, request), blockwise.ErrRequestEntityTooLarge)
			session.mu.Lock()
			defer session.mu.Unlock()
			require.Empty(t, session.written, "oversized envelope must be rejected before sending")
		})
	}
}

func TestStaleOSCOREExchangeDoesNotRemoveReplacementOrProtectionRequirement(t *testing.T) {
	makeExchange := func(secret string) (*oscore.Context, oscore.Exchange) {
		securityContext, err := oscore.NewContext(oscore.ContextConfig{
			UnsafeVolatileSenderSequence: true,
			AcceptReplayStateLoss:        true,
			MasterSecret:                 []byte(secret),
			SenderID:                     []byte("client"),
			RecipientID:                  []byte("server"),
		})
		require.NoError(t, err)
		_, exchange, err := securityContext.ProtectRequest(message.Message{
			Code: codes.GET, Token: message.Token{1},
		})
		require.NoError(t, err)
		return securityContext, exchange
	}

	oldContext, oldExchange := makeExchange("old response exchange context")
	newContext, newExchange := makeExchange("replacement response exchange")
	require.Equal(t, oldExchange.RequestPartialIVBytes(), newExchange.RequestPartialIVBytes())
	require.NotEqual(t, oldExchange, newExchange)

	const key = "\x01"
	cc := &Conn{
		oscoreExchanges: oscore.ExchangeTracker[udpOSCOREExchange]{
			key: {
				context:  newContext,
				exchange: newExchange,
				observe:  true,
			},
		},
		oscoreRequiredResponses: oscore.ResponseRequirements{
			key: {newExchange: time.Time{}},
		},
	}
	stale := udpOSCOREExchange{context: oldContext, exchange: oldExchange}

	require.ErrorIs(t, cc.updateOSCOREExchangeResponse(
		key,
		stale,
		false,
		false,
		nil,
	), oscore.ErrInvalidOSCOREMessage)
	spoofedError := pool.NewMessage(context.Background())
	spoofedError.SetMessage(message.Message{Code: codes.Unauthorized, Token: message.Token(key)})
	require.NoError(t, cc.unprotectIncomingResponse(spoofedError))
	require.True(t, oscore.IsUnprotectedProcessingError(spoofedError.Context()))

	current, exists := cc.oscoreExchanges[key]
	require.True(t, exists, "stale response processing must not remove the replacement exchange")
	require.Equal(t, newExchange, current.exchange)
	require.True(t, cc.oscoreRequiredResponses.HasToken(key),
		"stale response processing must not disable the OSCORE response requirement")
	require.Contains(t, cc.oscoreRequiredResponses[key], newExchange,
		"stale response processing must preserve the replacement exchange requirement")
}

func TestStaleOSCORECancellationResponseDoesNotRemoveReplacement(t *testing.T) {
	makeExchange := func(secret string) (*oscore.Context, oscore.Exchange) {
		securityContext, err := oscore.NewContext(oscore.ContextConfig{
			UnsafeVolatileSenderSequence: true,
			AcceptReplayStateLoss:        true,
			MasterSecret:                 []byte(secret),
			SenderID:                     []byte("client"),
			RecipientID:                  []byte("server"),
		})
		require.NoError(t, err)
		_, exchange, err := securityContext.ProtectRequest(message.Message{
			Code: codes.GET, Token: message.Token{1},
		})
		require.NoError(t, err)
		return securityContext, exchange
	}

	context, primary := makeExchange("Observe primary exchange")
	_, oldCancel := makeExchange("old Observe cancellation")
	_, newCancel := makeExchange("replacement Observe cancellation")
	require.NotEqual(t, oldCancel, newCancel)

	const key = "\x01"
	cc := &Conn{
		oscoreExchanges: oscore.ExchangeTracker[udpOSCOREExchange]{
			key: {
				context:        context,
				exchange:       primary,
				observe:        true,
				cancelContext:  context,
				cancelExchange: newCancel,
			},
		},
		oscoreRequiredResponses: oscore.ResponseRequirements{
			key: {
				primary:   time.Time{},
				oldCancel: time.Time{},
				newCancel: time.Time{},
			},
		},
	}
	responseExchange := udpOSCOREExchange{
		context:        context,
		exchange:       primary,
		observe:        true,
		cancelContext:  context,
		cancelExchange: oldCancel,
	}

	require.ErrorIs(t, cc.updateOSCOREExchangeResponse(
		key,
		responseExchange,
		true,
		false,
		nil,
	), oscore.ErrInvalidOSCOREMessage)
	current := cc.oscoreExchanges[key]
	require.Equal(t, newCancel, current.cancelExchange,
		"stale cancellation response must not remove the replacement cancellation")
	require.True(t, cc.oscoreRequiredResponses.HasToken(key),
		"stale cancellation response must not remove response requirements")
	require.Contains(t, cc.oscoreRequiredResponses[key], newCancel,
		"replacement cancellation must remain required")
}

// An observation can end with a final protected response (no Observe option)
// to its registration while its Observe cancellation, a request with the same
// token, is still in flight. The entry of the token must stay for the
// cancellation: its protected response is still verified and delivered, and
// until then a plaintext response on the token is refused.
func TestOSCOREFinalResponseKeepsPendingObserveCancellation(t *testing.T) {
	const masterSecret = "UDP OSCORE final response before cancellation response"
	token := message.Token("udp-final")
	key := oscore.ExchangeTrackerKey(token)

	type fixture struct {
		cc                    *Conn
		serverContext         *oscore.Context
		serverObserveExchange oscore.Exchange
		serverCancelExchange  oscore.Exchange
		// finishCancel reports the result of the write of the cancellation
		// when setup left it pending.
		finishCancel func(sent bool)
	}
	protectedResponse := func(t *testing.T, f fixture, exchange oscore.Exchange, observe *uint32, payload string) *pool.Message {
		var options message.Options
		if observe != nil {
			var err error
			options, _, err = options.SetObserve(make([]byte, 4), *observe)
			require.NoError(t, err)
		}
		response, err := f.serverContext.ProtectResponse(message.Message{
			Code:    codes.Content,
			Token:   token,
			Options: options,
			Payload: []byte(payload),
			Type:    message.NonConfirmable,
		}, exchange)
		require.NoError(t, err)
		r := pool.NewMessage(context.Background())
		r.SetMessage(response)
		return r
	}
	// setup establishes an observation and publishes its cancellation, whose
	// write stays pending when cancelWritePending is set.
	setup := func(t *testing.T, cancelWritePending bool) fixture {
		clientContext, err := oscore.NewContext(oscore.ContextConfig{
			UnsafeVolatileSenderSequence: true,
			AcceptReplayStateLoss:        true,
			MasterSecret:                 []byte(masterSecret),
			SenderID:                     []byte("client"),
			RecipientID:                  []byte("server"),
		})
		require.NoError(t, err)
		serverContext, err := oscore.NewContext(oscore.ContextConfig{
			UnsafeVolatileSenderSequence: true,
			AcceptReplayStateLoss:        true,
			MasterSecret:                 []byte(masterSecret),
			SenderID:                     []byte("server"),
			RecipientID:                  []byte("client"),
		})
		require.NoError(t, err)
		processor, err := oscore.NewProcessor(oscore.ProcessorConfig{
			Contexts:        []*oscore.Context{clientContext},
			PlaintextPolicy: oscore.PlaintextAllowed,
		})
		require.NoError(t, err)
		cc := &Conn{
			oscoreProcessor:         processor,
			oscoreExchanges:         oscore.NewExchangeTracker[udpOSCOREExchange](),
			oscoreRequiredResponses: oscore.NewResponseRequirements(),
			tokenHandlerContainer:   coapSync.NewMap[string, HandlerFunc](),
		}
		// send tracks a protected request with token as the connection does
		// when it writes it, and returns the exchange of the server for it
		// and the report of the result of the write.
		send := func(observe uint32) (oscore.Exchange, func(bool)) {
			req := pool.NewMessage(context.Background())
			req.SetCode(codes.GET)
			req.SetToken(token)
			req.SetObserve(observe)
			original, err := udpPoolMessageToOSCOREMessage(req)
			require.NoError(t, err)
			protected, clientExchange, err := clientContext.ProtectRequest(original)
			require.NoError(t, err)
			finish, err := cc.trackOSCOREExchange(req, clientContext, clientExchange)
			require.NoError(t, err)
			_, serverExchange, err := serverContext.UnprotectRequest(protected)
			require.NoError(t, err)
			return serverExchange, finish
		}
		f := fixture{cc: cc, serverContext: serverContext}
		var finishRegistration func(bool)
		f.serverObserveExchange, finishRegistration = send(0)
		finishRegistration(true)
		notification := uint32(2)
		require.NoError(t, cc.unprotectIncomingResponse(
			protectedResponse(t, f, f.serverObserveExchange, &notification, "notification")))
		require.True(t, cc.oscoreExchanges[key].expires.IsZero(), "the observation must be established")
		f.serverCancelExchange, f.finishCancel = send(1)
		if !cancelWritePending {
			f.finishCancel(true)
		}
		require.NotNil(t, cc.oscoreExchanges[key].cancelContext, "the cancellation must be pending")
		return f
	}
	finalResponse := func(t *testing.T, f fixture) {
		final := protectedResponse(t, f, f.serverObserveExchange, nil, "final")
		require.NoError(t, f.cc.unprotectIncomingResponse(final))
		payload, err := final.ReadBody()
		require.NoError(t, err)
		require.Equal(t, []byte("final"), payload)
	}
	plaintextResponse := func() *pool.Message {
		r := pool.NewMessage(context.Background())
		r.SetMessage(message.Message{
			Code: codes.Content, Token: token, Payload: []byte("forged"), Type: message.NonConfirmable,
		})
		return r
	}

	t.Run("cancellation response", func(t *testing.T) {
		f := setup(t, false)
		finalResponse(t, f)

		require.ErrorIs(t, f.cc.unprotectIncomingResponse(plaintextResponse()), oscore.ErrOSCORERequired,
			"a plaintext response must be refused while the cancellation is pending")
		require.Error(t, f.cc.unprotectIncomingResponse(
			protectedResponse(t, f, f.serverObserveExchange, nil, "again")),
			"the answered exchange must no longer verify responses")

		cancelResponse := protectedResponse(t, f, f.serverCancelExchange, nil, "deregistered")
		require.NoError(t, f.cc.unprotectIncomingResponse(cancelResponse),
			"the protected response to the pending cancellation must be verified")
		payload, err := cancelResponse.ReadBody()
		require.NoError(t, err)
		require.Equal(t, []byte("deregistered"), payload)
		require.NotContains(t, f.cc.oscoreExchanges, key)
		require.False(t, f.cc.oscoreRequiredResponses.HasToken(key))
	})

	t.Run("cancellation expires", func(t *testing.T) {
		f := setup(t, false)
		finalResponse(t, f)
		require.Contains(t, f.cc.oscoreExchanges, key,
			"the final response must not end the entry while the cancellation is pending")

		f.cc.oscoreMu.Lock()
		f.cc.expireOSCOREExchanges(time.Now().Add(ExchangeLifetime + time.Second))
		f.cc.expireOSCORERequiredResponses()
		f.cc.oscoreMu.Unlock()
		require.NotContains(t, f.cc.oscoreExchanges, key,
			"the entry kept only for the cancellation must end with it")
		require.False(t, f.cc.oscoreRequiredResponses.HasToken(key),
			"the requirement of the cancellation must end with it")
	})

	t.Run("registration expires before cancellation response", func(t *testing.T) {
		f := setup(t, false)
		// Observation.Cancel ends the observation before it sends the
		// cancellation, so the registration may expire first.
		f.cc.oscoreMu.Lock()
		entry := f.cc.oscoreExchanges[key]
		entry.expires = time.Now().Add(-time.Second)
		f.cc.oscoreExchanges[key] = entry
		f.cc.expireOSCOREExchanges(time.Now())
		f.cc.oscoreMu.Unlock()
		require.Contains(t, f.cc.oscoreExchanges, key,
			"the entry must outlive its expiry while the cancellation is pending")
		require.True(t, f.cc.hasOSCOREExchange(token),
			"the entry must still be found while the cancellation is pending")

		finalResponse(t, f)
		cancelResponse := protectedResponse(t, f, f.serverCancelExchange, nil, "deregistered")
		require.NoError(t, f.cc.unprotectIncomingResponse(cancelResponse),
			"the response to the pending cancellation must be verified after the registration expired")
		require.NotContains(t, f.cc.oscoreExchanges, key)
	})

	t.Run("cancellation write fails after final response", func(t *testing.T) {
		f := setup(t, true)
		finalResponse(t, f)
		require.Contains(t, f.cc.oscoreExchanges, key,
			"the final response must not end the entry while the cancellation is pending")

		f.finishCancel(false)
		require.NotContains(t, f.cc.oscoreExchanges, key,
			"a failed cancellation must not restore the answered exchange")
		require.False(t, f.cc.oscoreRequiredResponses.HasToken(key))

		f.cc.oscoreMu.Lock()
		f.cc.expireOSCOREExchanges(time.Now().Add(1000 * ExchangeLifetime))
		f.cc.expireOSCORERequiredResponses()
		f.cc.oscoreMu.Unlock()
		require.NotContains(t, f.cc.oscoreExchanges, key)
		require.False(t, f.cc.oscoreRequiredResponses.HasToken(key))
	})
}

func TestOSCOREOuterBlockwiseResponseRequiresProtection(t *testing.T) {
	for _, test := range []struct {
		name                string
		code                codes.Code
		wantDelivered       bool
		wantProcessingError bool
	}{
		{name: "plaintext success is rejected", code: codes.Content},
		{name: "plaintext application error is rejected", code: codes.InternalServerError},
		{name: "plaintext oversized-response replacement is rejected", code: codes.RequestEntityTooLarge},
		{name: "plaintext processing error is delivered", code: codes.BadRequest, wantDelivered: true, wantProcessingError: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			session := newRecordingSession()
			defer session.Close()
			cfg := DefaultConfig
			securityContext, err := oscore.NewContext(oscore.ContextConfig{
				UnsafeVolatileSenderSequence: true,
				AcceptReplayStateLoss:        true,
				MasterSecret:                 []byte("outer blockwise response policy"),
				SenderID:                     []byte("client"),
				RecipientID:                  []byte("server"),
			})
			require.NoError(t, err)
			cfg.OSCORE, err = oscore.NewProcessor(oscore.ProcessorConfig{
				Contexts:        []*oscore.Context{securityContext},
				PlaintextPolicy: oscore.PlaintextDisabled,
			})
			require.NoError(t, err)
			cfg.OSCOREOuterBlockwise = true
			cc := NewConnWithOpts(session, &cfg)
			defer cc.Close()

			request := cc.AcquireMessage(context.Background())
			defer cc.ReleaseMessage(request)
			request.SetCode(codes.GET)
			request.SetToken(message.Token{0x43})
			_, finish, err := cc.protectOutgoingRequest(request)
			require.NoError(t, err)
			require.NotNil(t, finish)
			finish(true)

			delivered := false
			processingError := false
			cc.tokenHandlerContainer.Store(string(request.Token()), func(_ *responsewriter.ResponseWriter[*Conn], response *pool.Message) {
				delivered = true
				processingError = oscore.IsUnprotectedProcessingError(response.Context())
			})
			response := cc.AcquireMessage(context.Background())
			defer cc.ReleaseMessage(response)
			response.SetCode(test.code)
			response.SetToken(request.Token())
			writer := responsewriter.New(cc.AcquireMessage(context.Background()), cc)
			defer cc.ReleaseMessage(writer.Message())

			cc.handleResponse(writer, response)
			require.Equal(t, test.wantDelivered, delivered)
			if test.wantProcessingError {
				require.True(t, processingError)
			}
		})
	}
}

func TestOSCOREOuterBlockwiseRequiresProtectionAfterExchangeExpiry(t *testing.T) {
	session := newRecordingSession()
	defer session.Close()
	cfg := DefaultConfig
	securityContext, err := oscore.NewContext(oscore.ContextConfig{
		UnsafeVolatileSenderSequence: true,
		AcceptReplayStateLoss:        true,
		MasterSecret:                 []byte("expired outer blockwise exchange"),
		SenderID:                     []byte("client"),
		RecipientID:                  []byte("server"),
	})
	require.NoError(t, err)
	cfg.OSCORE, err = oscore.NewProcessor(oscore.ProcessorConfig{
		Contexts:        []*oscore.Context{securityContext},
		PlaintextPolicy: oscore.PlaintextDisabled,
	})
	require.NoError(t, err)
	cfg.OSCOREOuterBlockwise = true
	cc := NewConnWithOpts(session, &cfg)
	defer cc.Close()

	const token = "expired-token"
	cc.oscoreExchanges[token] = udpOSCOREExchange{
		context: securityContext,
		expires: time.Now().Add(-time.Second),
	}
	cc.oscoreRequiredResponses.Add(token, oscore.Exchange{}, time.Time{})
	delivered := false
	cc.tokenHandlerContainer.Store(string(message.Token(token)), func(*responsewriter.ResponseWriter[*Conn], *pool.Message) {
		delivered = true
	})
	var reported error
	cc.errors = func(err error) { reported = err }
	cc.expireOSCORERequests(time.Now())
	require.NotContains(t, cc.oscoreExchanges, token, "expired cryptographic exchange should be removed")
	require.True(t, cc.oscoreRequiredResponses.HasToken(token), "active response handler should keep OSCORE required")

	response := cc.AcquireMessage(context.Background())
	defer cc.ReleaseMessage(response)
	response.SetCode(codes.Content)
	response.SetToken(message.Token(token))
	writer := responsewriter.New(cc.AcquireMessage(context.Background()), cc)
	defer cc.ReleaseMessage(writer.Message())

	cc.handleResponse(writer, response)
	require.False(t, delivered, "plaintext response was delivered after OSCORE exchange expiry")
	require.ErrorIs(t, reported, oscore.ErrOSCORERequired)
}

func TestOSCORETokenlessHandlerRetainsEmptyTokenRequirement(t *testing.T) {
	session := newRecordingSession()
	defer session.Close()
	cc := NewConnWithOpts(session, &DefaultConfig)
	defer cc.Close()

	cc.oscoreRequiredResponses.Add("", oscore.Exchange{}, time.Time{})
	cleanup, err := cc.tokenlessHandler.Register(func(*responsewriter.ResponseWriter[*Conn], *pool.Message) {})
	require.NoError(t, err)
	defer cleanup(true)

	cc.expireOSCORERequiredResponses()
	require.True(t, cc.oscoreRequiredResponses.HasToken(""),
		"a pending tokenless request must keep the empty-token OSCORE requirement")
	_, ok := cc.tokenlessHandler.Load(false)
	require.True(t, ok, "checking the response consumer must not consume the pending handler")
}

func TestOSCOREPendingObservationRetainsExchangeAfterExchangeLifetime(t *testing.T) {
	session := &responseRecordingSession{recordingSession: newRecordingSession()}
	defer session.Close()

	cfg := DefaultConfig
	const masterSecret = "expired observe exchange"
	securityContext, err := oscore.NewContext(oscore.ContextConfig{
		UnsafeVolatileSenderSequence: true,
		AcceptReplayStateLoss:        true,
		MasterSecret:                 []byte(masterSecret),
		SenderID:                     []byte("client"),
		RecipientID:                  []byte("server"),
	})
	require.NoError(t, err)
	serverContext, err := oscore.NewContext(oscore.ContextConfig{
		UnsafeVolatileSenderSequence: true,
		AcceptReplayStateLoss:        true,
		MasterSecret:                 []byte(masterSecret),
		SenderID:                     []byte("server"),
		RecipientID:                  []byte("client"),
	})
	require.NoError(t, err)
	cfg.OSCORE, err = oscore.NewProcessor(oscore.ProcessorConfig{
		Contexts:        []*oscore.Context{securityContext},
		PlaintextPolicy: oscore.PlaintextDisabled,
	})
	require.NoError(t, err)
	cfg.OSCOREOuterBlockwise = true
	cc := NewConnWithOpts(session, &cfg, WithBlockWise(func(cc *Conn) *blockwise.BlockWise[*Conn] {
		return blockwise.New(cc, time.Minute, func(error) {}, nil)
	}))
	defer cc.Close()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	const token = "pending-observe-token"
	request := cc.AcquireMessage(ctx)
	defer cc.ReleaseMessage(request)
	request.SetCode(codes.GET)
	request.SetToken(message.Token(token))
	request.SetOptionUint32(message.Observe, 0)

	var serverExchange oscore.Exchange
	writeResult := make(chan error, 1)
	session.onWrite = func(req *pool.Message) (writeErr error) {
		defer func() { writeResult <- writeErr }()
		var wireRequest message.Message
		wireRequest, err = udpPoolMessageToOSCOREMessage(req)
		if err != nil {
			return err
		}
		_, serverExchange, err = serverContext.UnprotectRequest(wireRequest)
		if err != nil {
			return err
		}
		ack := cc.AcquireMessage(context.Background())
		defer cc.ReleaseMessage(ack)
		ack.SetType(message.Acknowledgement)
		ack.SetMessageID(req.MessageID())
		cc.handleSpecialMessages(ack)
		return nil
	}

	type notification struct {
		code    codes.Code
		payload []byte
		observe bool
		err     error
	}
	callback := make(chan notification, 1)
	observationResult := make(chan error, 1)
	go func() {
		_, observeErr := cc.doObserve(request, func(response *pool.Message) {
			payload, readErr := response.ReadBody()
			callback <- notification{
				code:    response.Code(),
				payload: payload,
				observe: response.HasOption(message.Observe),
				err:     readErr,
			}
		})
		observationResult <- observeErr
	}()
	require.Eventually(t, func() bool {
		_, exists := cc.observationHandler.GetObservationByToken(message.Token(token))
		cc.oscoreMu.Lock()
		_, hasExchange := cc.oscoreExchanges[token]
		cc.oscoreMu.Unlock()
		return exists && hasExchange
	}, time.Second, time.Millisecond)
	require.NoError(t, <-writeResult)

	cc.oscoreMu.Lock()
	exchange, exists := cc.oscoreExchanges[token]
	if exists {
		exchange.expires = time.Now().Add(-time.Second)
		cc.oscoreExchanges[token] = exchange
	}
	cc.oscoreMu.Unlock()
	require.True(t, exists, "OSCORE Observe request should create an exchange")

	alreadyAuthenticatedResponse, err := serverContext.ProtectResponseWithPartialIV(message.Message{
		Code:    codes.Content,
		Token:   message.Token(token),
		Options: message.Options{{ID: message.Observe}},
		Payload: []byte("response being committed"),
	}, serverExchange)
	require.NoError(t, err)
	_, err = securityContext.UnprotectResponse(alreadyAuthenticatedResponse, exchange.exchange)
	if err != nil {
		t.Fatalf("authenticate response before commit: %v", err)
	}
	require.True(t, exchange.exchange.HasResponse(), "response should be authenticated before expiration")

	cc.expireOSCORERequests(time.Now())
	require.Contains(t, cc.oscoreExchanges, token,
		"pending observation should keep its exchange alive while an authenticated response is being committed")
	require.True(t, cc.oscoreRequiredResponses.HasToken(token), "pending observation should keep OSCORE required")

	var reported error
	cc.errors = func(err error) { reported = err }
	response := cc.AcquireMessage(context.Background())
	defer cc.ReleaseMessage(response)
	response.SetCode(codes.Content)
	response.SetToken(message.Token(token))
	writer := responsewriter.New(cc.AcquireMessage(context.Background()), cc)
	defer cc.ReleaseMessage(writer.Message())

	cc.handleResponse(writer, response)
	require.ErrorIs(t, reported, oscore.ErrOSCORERequired)
	select {
	case <-callback:
		t.Fatal("plaintext response was delivered to pending observation")
	default:
	}

	protectedResponse, err := serverContext.ProtectResponseWithPartialIV(message.Message{
		Code:    codes.Content,
		Token:   message.Token(token),
		Options: message.Options{{ID: message.Observe}},
		Payload: []byte("initial notification"),
	}, serverExchange)
	require.NoError(t, err)
	response.SetMessage(protectedResponse)
	cc.handleResponse(writer, response)
	require.NoError(t, <-observationResult)
	select {
	case got := <-callback:
		require.NoError(t, got.err)
		require.Equal(t, codes.Content, got.code)
		require.Equal(t, []byte("initial notification"), got.payload)
		require.True(t, got.observe)
	default:
		t.Fatal("authenticated delayed initial response was not delivered")
	}

	activeObservation, exists := cc.observationHandler.GetObservationByToken(message.Token(token))
	require.True(t, exists, "successful initial Observe response should keep the registration active")

	processingError := cc.AcquireMessage(context.Background())
	defer cc.ReleaseMessage(processingError)
	processingError.SetCode(codes.Unauthorized)
	processingError.SetToken(message.Token(token))
	require.NoError(t, cc.unprotectIncomingResponse(processingError))
	require.True(t, oscore.IsUnprotectedProcessingError(processingError.Context()))
	require.Contains(t, cc.oscoreExchanges, token,
		"an unprotected processing error must preserve the active Observe exchange")
	require.True(t, cc.oscoreRequiredResponses.HasToken(token),
		"an unprotected processing error must preserve the active Observe response requirement")
	// handleResponse runs the callback of the observation before it returns.
	cc.handleResponse(writer, processingError)
	select {
	case got := <-callback:
		t.Fatalf("unprotected processing error was delivered to the active observation: %v", got.code)
	default:
	}
	_, observationStillActive := cc.observationHandler.GetObservationByToken(message.Token(token))
	require.True(t, observationStillActive, "an unprotected processing error must not cancel the observation")

	nextNotification, err := serverContext.ProtectResponseWithPartialIV(message.Message{
		Code:    codes.Content,
		Token:   message.Token(token),
		Options: message.Options{{ID: message.Observe}},
		Payload: []byte("notification after processing error"),
	}, serverExchange)
	require.NoError(t, err)
	nextResponse := cc.AcquireMessage(context.Background())
	defer cc.ReleaseMessage(nextResponse)
	nextResponse.SetMessage(nextNotification)
	require.NoError(t, cc.unprotectIncomingResponse(nextResponse),
		"the notification following an unprotected processing error must authenticate")
	cc.handleResponse(writer, nextResponse)
	select {
	case got := <-callback:
		require.NoError(t, got.err)
		require.Equal(t, codes.Content, got.code)
		require.Equal(t, []byte("notification after processing error"), got.payload)
		require.True(t, got.observe)
	case <-time.After(time.Second):
		t.Fatal("authenticated notification after unprotected processing error was not delivered")
	}

	cancelObservationCtx, cancelObservation := context.WithCancel(context.Background())
	cancelObservation()
	require.ErrorIs(t, activeObservation.Cancel(cancelObservationCtx), context.Canceled)
	cancel()
	cc.oscoreMu.Lock()
	exchange = cc.oscoreExchanges[token]
	exchange.expires = time.Now().Add(-time.Second)
	cc.oscoreExchanges[token] = exchange
	cc.oscoreMu.Unlock()
	cc.expireOSCORERequests(time.Now())
	require.NotContains(t, cc.oscoreExchanges, token, "canceled observation should release its expired exchange")
	require.False(t, cc.oscoreRequiredResponses.HasToken(token), "canceled observation should release its response guard")
}

func TestProcessIncomingOSCOREMessageUsesOSCOREOptionDirection(t *testing.T) {
	const masterSecret = "outer code direction"

	t.Run("request outer code changed to response", func(t *testing.T) {
		clientContext, err := oscore.NewContext(oscore.ContextConfig{
			UnsafeVolatileSenderSequence: true,
			AcceptReplayStateLoss:        true,
			MasterSecret:                 []byte(masterSecret),
			SenderID:                     []byte("client"),
			RecipientID:                  []byte("server"),
		})
		require.NoError(t, err)
		serverContext, err := oscore.NewContext(oscore.ContextConfig{
			UnsafeVolatileSenderSequence: true,
			AcceptReplayStateLoss:        true,
			MasterSecret:                 []byte(masterSecret),
			SenderID:                     []byte("server"),
			RecipientID:                  []byte("client"),
		})
		require.NoError(t, err)
		processor, err := oscore.NewProcessor(oscore.ProcessorConfig{Contexts: []*oscore.Context{serverContext}})
		require.NoError(t, err)
		session := newRecordingSession()
		defer session.Close()
		cfg := DefaultConfig
		cfg.OSCORE = processor
		cc := NewConnWithOpts(session, &cfg)
		defer cc.Close()

		protected, _, err := clientContext.ProtectRequest(message.Message{
			Code: codes.GET, Token: message.Token{0x44},
		})
		require.NoError(t, err)
		req := cc.AcquireMessage(context.Background())
		defer cc.ReleaseMessage(req)
		req.SetMessage(protected)
		req.SetCode(codes.Content)
		datagram, err := req.MarshalWithEncoder(coder.DefaultCoder)
		require.NoError(t, err)

		require.False(t, cc.processIncomingOSCOREMessage(req, datagram))
		require.Equal(t, codes.GET, req.Code())
	})

	t.Run("response outer code changed to request", func(t *testing.T) {
		clientContext, err := oscore.NewContext(oscore.ContextConfig{
			UnsafeVolatileSenderSequence: true,
			AcceptReplayStateLoss:        true,
			MasterSecret:                 []byte(masterSecret),
			SenderID:                     []byte("client"),
			RecipientID:                  []byte("server"),
		})
		require.NoError(t, err)
		serverContext, err := oscore.NewContext(oscore.ContextConfig{
			UnsafeVolatileSenderSequence: true,
			AcceptReplayStateLoss:        true,
			MasterSecret:                 []byte(masterSecret),
			SenderID:                     []byte("server"),
			RecipientID:                  []byte("client"),
		})
		require.NoError(t, err)
		processor, err := oscore.NewProcessor(oscore.ProcessorConfig{Contexts: []*oscore.Context{clientContext}})
		require.NoError(t, err)
		session := newRecordingSession()
		defer session.Close()
		cfg := DefaultConfig
		cfg.OSCORE = processor
		cc := NewConnWithOpts(session, &cfg)
		defer cc.Close()

		request := cc.AcquireMessage(context.Background())
		defer cc.ReleaseMessage(request)
		request.SetCode(codes.GET)
		request.SetToken(message.Token{0x45})
		wireRequest, finish, err := cc.protectOutgoingRequest(request)
		require.NoError(t, err)
		require.NotNil(t, finish)
		outerRequest, err := udpPoolMessageToOSCOREMessage(wireRequest)
		require.NoError(t, err)
		finish(true)
		_, exchange, err := serverContext.UnprotectRequest(outerRequest)
		require.NoError(t, err)
		protectedResponse, err := serverContext.ProtectResponse(message.Message{
			Code: codes.Content, Token: request.Token(), Payload: []byte("ok"),
		}, exchange)
		require.NoError(t, err)

		response := cc.AcquireMessage(context.Background())
		defer cc.ReleaseMessage(response)
		response.SetMessage(protectedResponse)
		response.SetCode(codes.GET)
		datagram, err := response.MarshalWithEncoder(coder.DefaultCoder)
		require.NoError(t, err)

		require.False(t, cc.processIncomingOSCOREMessage(response, datagram))
		require.Equal(t, codes.Content, response.Code())
		body, err := response.ReadBody()
		require.NoError(t, err)
		require.Equal(t, []byte("ok"), body)
	})
}

// The plaintext policy must refuse a plaintext request even while its token
// awaits a protected response. That state may end during classification, and
// a request left to the response path would then reach the handler.
func TestOSCOREPlaintextRequestWithPendingTokenIsSubjectToPolicy(t *testing.T) {
	for _, outerBlockwise := range []bool{false, true} {
		for _, block := range []message.OptionID{0, message.Block1, message.Block2} {
			for _, code := range []codes.Code{codes.GET, codes.PUT, codes.IPATCH, 31} {
				t.Run(fmt.Sprintf("outerBlockwise=%v/block=%v/%v", outerBlockwise, block, code), func(t *testing.T) {
					_, pending, session := newOSCOREControlMessageTestConn(t)
					var reported error
					cfg := DefaultConfig
					cfg.OSCORE = pending.oscoreProcessor
					cfg.OSCOREOuterBlockwise = outerBlockwise
					cfg.Errors = func(err error) { reported = err }
					cfg.Handler = func(*responsewriter.ResponseWriter[*Conn], *pool.Message) {
						t.Error("the handler got a plaintext request")
					}
					cc := NewConnWithOpts(session, &cfg, WithBlockWise(func(cc *Conn) *blockwise.BlockWise[*Conn] {
						return blockwise.New(cc, time.Minute, cfg.Errors, nil)
					}))
					defer func() { _ = cc.Close() }()

					const token = "pending"
					cc.oscoreRequiredResponses.Add(token, oscore.Exchange{}, time.Time{})
					req := cc.AcquireMessage(context.Background())
					req.SetCode(code)
					req.SetType(message.Confirmable)
					req.SetMessageID(1)
					req.SetToken(message.Token(token))
					if block != 0 {
						value, err := blockwise.EncodeBlockOption(blockwise.SZX16, 0, false)
						require.NoError(t, err)
						req.SetOptionUint32(block, value)
					}

					// As Process does before the message is processed.
					receivedcontext.Record(req)
					dropped := cc.processIncomingOSCOREMessage(req, nil)
					require.Equal(t, !outerBlockwise || block == 0, dropped, "with Outer Blockwise the policy runs once the body is reassembled")
					if !dropped {
						require.Equal(t, code, req.Code())
						cc.ProcessReceivedMessageWithHandler(req, cc.handleReq)
					}
					if block == message.Block2 && code > codes.IPATCH && outerBlockwise {
						// Block-wise refuses it before the policy.
						require.Error(t, reported)
						return
					}
					require.ErrorIs(t, reported, oscore.ErrPlaintextDisabled)
				})
			}
		}
	}
}

// With plaintext allowed, such a request is served.
func TestOSCOREPlaintextRequestWithPendingTokenIsServedWhenAllowed(t *testing.T) {
	for _, outerBlockwise := range []bool{false, true} {
		for _, block := range []message.OptionID{0, message.Block1, message.Block2} {
			t.Run(fmt.Sprintf("outerBlockwise=%v/block=%v", outerBlockwise, block), func(t *testing.T) {
				tc := newBadOptionTestConn(t, oscore.PlaintextAllowed)
				session := newRecordingSession()
				cfg := DefaultConfig
				cfg.OSCORE = tc.cc.oscoreProcessor
				cfg.OSCOREOuterBlockwise = outerBlockwise
				cfg.Errors = func(err error) { t.Error(err) }
				cfg.Handler = func(w *responsewriter.ResponseWriter[*Conn], _ *pool.Message) {
					if err := w.SetResponse(codes.Changed, message.TextPlain, nil); err != nil {
						t.Error(err)
					}
				}
				cc := NewConnWithOpts(session, &cfg, WithBlockWise(func(cc *Conn) *blockwise.BlockWise[*Conn] {
					return blockwise.New(cc, time.Minute, cfg.Errors, nil)
				}))
				defer func() { _ = cc.Close() }()

				const token = "pending"
				cc.oscoreRequiredResponses.Add(token, oscore.Exchange{}, time.Time{})
				req := pool.NewMessage(context.Background())
				req.SetCode(codes.PUT)
				req.SetType(message.Confirmable)
				req.SetMessageID(1)
				req.SetToken(message.Token(token))
				if block != 0 {
					req.SetOptionUint32(block, uint32(blockwise.SZX16))
				}
				datagram, err := req.MarshalWithEncoder(coder.DefaultCoder)
				require.NoError(t, err)
				require.NoError(t, cc.Process(nil, datagram))
				require.Eventually(t, func() bool { return session.writtenCount() == 1 }, 5*time.Second, time.Millisecond)
				require.Equal(t, codes.Changed, session.lastWritten().Code())
			})
		}
	}
}

func TestOSCOREOuterBlockwiseProxyRejectsOversizedResponse(t *testing.T) {
	option, err := (oscore.OptionValue{
		PartialIV:   []byte{1},
		SenderID:    []byte("client"),
		SenderIDSet: true,
	}).MarshalBinary()
	require.NoError(t, err)
	cc := &Conn{
		oscoreProxy:          true,
		oscoreOuterBlockwise: true,
		oscoreOuterBlockwiseMaxReassembledPayloadSize: 4096,
	}
	var reported error
	cc.errors = func(err error) { reported = err }
	request := pool.NewMessage(context.Background())
	request.SetCode(codes.POST)
	request.SetOptionBytes(message.OSCORE, option)
	response := pool.NewMessage(context.Background())
	writer := responsewriter.New(response, cc)
	next := cc.outerBlockwiseRequestHandler(request, func(w *responsewriter.ResponseWriter[*Conn], _ *pool.Message) {
		w.Message().SetCode(codes.Content)
		w.Message().SetOptionBytes(message.OSCORE, nil)
		w.Message().SetBody(bytes.NewReader(make([]byte, 4097)))
	})

	next(writer, request)
	require.Equal(t, codes.Empty, response.Code())
	require.ErrorIs(t, reported, blockwise.ErrRequestEntityTooLarge)
}

// Nothing is sent in plaintext when the handler does not answer, or when the
// error that replaces its response cannot be protected either.
func TestOSCOREOuterBlockwiseResponseThatIsNotReplaced(t *testing.T) {
	for _, test := range []struct {
		name    string
		handler func(*testing.T, *Conn, *responsewriter.ResponseWriter[*Conn], *pool.Message)
		errors  int
	}{
		{name: "Empty", handler: func(t *testing.T, _ *Conn, w *responsewriter.ResponseWriter[*Conn], _ *pool.Message) {
			require.NoError(t, w.SetResponse(codes.Empty, message.TextPlain, nil, message.Option{ID: message.HopLimit, Value: []byte{0}}))
		}},
		{name: "exchange answered before", errors: 2, handler: func(t *testing.T, cc *Conn, w *responsewriter.ResponseWriter[*Conn], r *pool.Message) {
			answer := pool.NewMessage(context.Background())
			answer.SetCode(codes.Content)
			require.NoError(t, cc.protectResponseForRequest(r, answer))
			require.NoError(t, w.SetResponse(codes.Content, message.TextPlain, bytes.NewReader([]byte("content"))))
		}},
	} {
		t.Run(test.name, func(t *testing.T) {
			tc := newBadOptionTestConn(t, oscore.PlaintextDisabled)
			tc.cc.oscoreOuterBlockwise = true
			tc.cc.oscoreOuterBlockwiseMaxReassembledPayloadSize = 4096
			reported := 0
			tc.cc.errors = func(error) { reported++ }
			datagram, _ := tc.protectedDatagram(t, message.Message{
				Code: codes.GET, Token: message.Token{0x4e}, Type: message.Confirmable, MessageID: 1,
			})
			request := pool.NewMessage(context.Background())
			_, err := request.UnmarshalWithDecoder(coder.DefaultCoder, datagram)
			require.NoError(t, err)
			writer := responsewriter.New(pool.NewMessage(context.Background()), tc.cc)
			tc.cc.outerBlockwiseRequestHandler(request, func(w *responsewriter.ResponseWriter[*Conn], r *pool.Message) {
				test.handler(t, tc.cc, w, r)
			})(writer, request)
			require.Equal(t, codes.Empty, writer.Message().Code())
			require.Nil(t, writer.Message().Body())
			require.Equal(t, test.errors, reported)
		})
	}
}

func TestOSCOREOuterBlockwiseObserveResponseIsUnprotectedOnce(t *testing.T) {
	const masterSecret = "outer blockwise observe response"
	clientContext, err := oscore.NewContext(oscore.ContextConfig{
		UnsafeVolatileSenderSequence: true,
		AcceptReplayStateLoss:        true,
		MasterSecret:                 []byte(masterSecret),
		SenderID:                     []byte("client"),
		RecipientID:                  []byte("server"),
	})
	require.NoError(t, err)
	serverContext, err := oscore.NewContext(oscore.ContextConfig{
		UnsafeVolatileSenderSequence: true,
		AcceptReplayStateLoss:        true,
		MasterSecret:                 []byte(masterSecret),
		SenderID:                     []byte("server"),
		RecipientID:                  []byte("client"),
	})
	require.NoError(t, err)
	processor, err := oscore.NewProcessor(oscore.ProcessorConfig{Contexts: []*oscore.Context{clientContext}})
	require.NoError(t, err)
	session := newRecordingSession()
	defer session.Close()
	cfg := DefaultConfig
	cfg.OSCORE = processor
	cfg.OSCOREOuterBlockwise = true
	cc := NewConnWithOpts(session, &cfg, WithBlockWise(func(cc *Conn) *blockwise.BlockWise[*Conn] {
		return blockwise.New(cc, time.Minute, func(error) {}, nil)
	}))
	defer cc.Close()

	request := cc.AcquireMessage(context.Background())
	defer cc.ReleaseMessage(request)
	request.SetCode(codes.GET)
	request.SetToken(message.Token{0x46})
	request.SetOptionUint32(message.Observe, 0)
	wireRequest, finish, err := cc.protectOutgoingRequest(request)
	require.NoError(t, err)
	require.NotNil(t, finish)
	outerRequest, err := udpPoolMessageToOSCOREMessage(wireRequest)
	require.NoError(t, err)
	finish(true)
	_, exchange, err := serverContext.UnprotectRequest(outerRequest)
	require.NoError(t, err)
	protectedResponse, err := serverContext.ProtectResponse(message.Message{
		Code:  codes.Content,
		Token: request.Token(),
		Options: message.Options{
			{ID: message.Observe},
		},
		Payload: []byte("observe"),
	}, exchange)
	require.NoError(t, err)

	response := cc.AcquireMessage(context.Background())
	defer cc.ReleaseMessage(response)
	response.SetMessage(protectedResponse)
	response.SetCode(codes.Content)
	datagram, err := response.MarshalWithEncoder(coder.DefaultCoder)
	require.NoError(t, err)
	require.False(t, cc.processIncomingOSCOREMessage(response, datagram))
	require.True(t, isOSCOREResponseAlreadyProcessed(response))

	delivered := false
	cc.tokenHandlerContainer.Store(string(request.Token()), func(_ *responsewriter.ResponseWriter[*Conn], got *pool.Message) {
		delivered = true
		observe, observeErr := got.Observe()
		require.NoError(t, observeErr)
		require.Zero(t, observe)
	})
	writer := responsewriter.New(cc.AcquireMessage(context.Background()), cc)
	defer cc.ReleaseMessage(writer.Message())

	cc.handleResponse(writer, response)
	require.True(t, delivered, "authenticated Observe response must be delivered")
}

func TestOSCOREUnmatchedBlock2ResponseDoesNotUnprotectTwice(t *testing.T) {
	serverContext, cc, _ := newOSCOREControlMessageTestConn(t)
	cc.blockWise = blockwise.New(cc, time.Minute, func(err error) { t.Error(err) }, nil)
	cc.oscoreOuterBlockwise = true

	request := cc.AcquireMessage(context.Background())
	defer cc.ReleaseMessage(request)
	request.SetCode(codes.GET)
	request.SetToken(message.Token{0x47})
	wireRequest, finish, err := cc.protectOutgoingRequest(request)
	require.NoError(t, err)
	require.NotNil(t, finish)
	outerRequest, err := udpPoolMessageToOSCOREMessage(wireRequest)
	require.NoError(t, err)
	finish(true)
	_, exchange, err := serverContext.UnprotectRequest(outerRequest)
	require.NoError(t, err)

	block, err := blockwise.EncodeBlockOption(blockwise.SZX16, 0, false)
	require.NoError(t, err)
	responseOptions, _, err := (message.Options{}).SetUint32(nil, message.Block2, block)
	require.NoError(t, err)
	protectedResponse, err := serverContext.ProtectResponse(message.Message{
		Code:      codes.Content,
		Type:      message.Confirmable,
		MessageID: 0x4569,
		Token:     request.Token(),
		Options:   responseOptions,
		Payload:   []byte("block"),
	}, exchange)
	require.NoError(t, err)
	response := cc.AcquireMessage(context.Background())
	response.SetMessage(protectedResponse)
	datagram, err := response.MarshalWithEncoder(coder.DefaultCoder)
	require.NoError(t, err)
	require.False(t, cc.processIncomingOSCOREMessage(response, datagram))
	require.True(t, isOSCOREResponseAlreadyProcessed(response))
	require.False(t, response.HasOption(message.OSCORE))
	require.True(t, response.HasOption(message.Block2))

	var delivered atomic.Int32
	cc.unmatchedResponseHandler = func(_ *responsewriter.ResponseWriter[*Conn], got *pool.Message) bool {
		require.True(t, isOSCOREResponseAlreadyProcessed(got),
			"the unmatched Block2 dispatch must preserve the already-unprotected marker")
		require.False(t, got.HasOption(message.OSCORE))
		require.True(t, got.HasOption(message.Block2))
		delivered.Add(1)
		return true
	}
	cc.ProcessReceivedMessageWithHandler(response, cc.handleReq)
	require.EqualValues(t, 1, delivered.Load(),
		"the unmatched-response handler should receive it without a second OSCORE unprotect")
}

// Block-wise saw only the outer options of a response in Outer Block-wise blocks,
// so a block of an Inner transfer must not be taken for the whole response, and
// its token still needs a protected one.
func TestOSCOREOuterBlockwiseRefusesInnerBlockOfResponse(t *testing.T) {
	for _, test := range []struct {
		name      string
		option    message.Option
		delivered bool
	}{
		{name: "no block", option: message.Option{ID: message.MaxAge}, delivered: true},
		{name: "only Block2", option: message.Option{ID: message.Block2}, delivered: true},
		{name: "first Block2", option: message.Option{ID: message.Block2, Value: []byte{0x08}}},
		{name: "last Block2", option: message.Option{ID: message.Block2, Value: []byte{0x10}}},
	} {
		t.Run(test.name, func(t *testing.T) {
			serverContext, cc, _ := newOSCOREControlMessageTestConn(t)
			cc.blockWise = blockwise.New(cc, time.Minute, func(error) {}, nil)
			cc.oscoreOuterBlockwise = true

			request := cc.AcquireMessage(context.Background())
			defer cc.ReleaseMessage(request)
			request.SetCode(codes.GET)
			request.SetToken(message.Token{0x48})
			wireRequest, finish, err := cc.protectOutgoingRequest(request)
			require.NoError(t, err)
			outerRequest, err := udpPoolMessageToOSCOREMessage(wireRequest)
			require.NoError(t, err)
			finish(true)
			_, exchange, err := serverContext.UnprotectRequest(outerRequest)
			require.NoError(t, err)
			protectedResponse, err := serverContext.ProtectResponse(message.Message{
				Code:      codes.Content,
				Type:      message.NonConfirmable,
				MessageID: 0x4570,
				Token:     request.Token(),
				Options:   message.Options{test.option},
				Payload:   make([]byte, 16),
			}, exchange)
			require.NoError(t, err)
			response := cc.AcquireMessage(context.Background())
			response.SetMessage(protectedResponse)
			response.SetOptionUint32(message.Block1, 0)
			datagram, err := response.MarshalWithEncoder(coder.DefaultCoder)
			require.NoError(t, err)
			require.False(t, cc.processIncomingOSCOREMessage(response, datagram))
			require.False(t, isOSCOREResponseAlreadyProcessed(response))

			delivered := false
			cc.tokenHandlerContainer.Store(string(request.Token()), func(_ *responsewriter.ResponseWriter[*Conn], r *pool.Message) {
				// A refused response only ends the wait for it.
				delivered = responseRefusalOf(r) == nil
			})
			cc.ProcessReceivedMessageWithHandler(response, cc.handleReq)
			require.Equal(t, test.delivered, delivered)
			require.Equal(t, !test.delivered, cc.hasOSCOREExchange(request.Token()))
		})
	}
}

// protectedExchangeForTest sends no request, but returns the exchange that cc
// keeps for one with token.
func protectedExchangeForTest(t *testing.T, cc *Conn, token message.Token) udpOSCOREExchange {
	t.Helper()
	request := cc.AcquireMessage(t.Context())
	defer cc.ReleaseMessage(request)
	request.SetCode(codes.GET)
	request.SetToken(token)
	_, finish, err := cc.protectOutgoingRequest(request)
	require.NoError(t, err)
	finish(true)
	exchange, ok := cc.oscoreExchangeForResponse(string(token))
	require.True(t, ok)
	return exchange
}

// A refused response ends the Q-Block transfer of the request that it answers, and
// no other one with its token.
func TestOSCORERefusedResponseEndsQBlockRequest(t *testing.T) {
	errRefused := errors.New("refused")
	token := message.Token{0x48}
	_, other, _ := newOSCOREControlMessageTestConn(t)
	otherExchange := protectedExchangeForTest(t, other, token)
	for _, test := range []struct {
		name    string
		refused refusedResponseError
		prepare func(*qBlockRoute)
		ends    bool
	}{
		{name: "response to an earlier request with the token", refused: refusedResponseError{exchange: otherExchange}},
		{name: "response to an earlier deregistration", refused: refusedResponseError{
			exchange: udpOSCOREExchange{cancelExchange: otherExchange.exchange}, cancellation: true,
		}},
		{name: "response to a request", ends: true},
		{name: "response to a registration", refused: refusedResponseError{registration: &udpOSCORERegistration{}}, ends: true},
		{
			name:    "late notification for a deregistration",
			refused: refusedResponseError{observed: true, registration: &udpOSCORERegistration{}},
			prepare: func(r *qBlockRoute) { r.deregisters = true },
		},
		{name: "response to a deregistration", prepare: func(r *qBlockRoute) { r.deregisters = true }, ends: true},
		{name: "notifications", prepare: func(r *qBlockRoute) { r.observationToken = string(token) }},
	} {
		t.Run(test.name, func(t *testing.T) {
			_, cc, _ := newOSCOREControlMessageTestConn(t)
			route, err := cc.openQBlockExchange(t.Context(), token, nil, false)
			require.NoError(t, err)
			if test.prepare != nil {
				test.prepare(route)
			}
			current := protectedExchangeForTest(t, cc, token)
			if test.refused.exchange.exchange == (oscore.Exchange{}) {
				test.refused.exchange.exchange = current.exchange
			}
			response := cc.AcquireMessage(t.Context())
			defer cc.ReleaseMessage(response)
			response.SetToken(token)
			cc.endWaitForRefusedResponse(response, &test.refused, errRefused)
			if test.ends {
				ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
				defer cancel()
				_, err = route.Receive(ctx)
				require.ErrorIs(t, err, errRefused)
				return
			}
			require.False(t, route.closed)
			route.closeWithError(nil)
		})
	}
}

func TestOSCOREOuterBlockwiseProxyWithoutProcessorDoesNotPanic(t *testing.T) {
	for _, test := range []struct {
		name string
		run  func(*Conn, *pool.Message) error
	}{
		{
			name: "WriteMessage",
			run: func(cc *Conn, request *pool.Message) error {
				request.SetType(message.NonConfirmable)
				return cc.WriteMessage(request)
			},
		},
		{
			name: "Do",
			run: func(cc *Conn, request *pool.Message) error {
				ctx, cancel := context.WithCancel(request.Context())
				cancel()
				request.SetContext(ctx)
				_, err := cc.doOuterBlockwise(request)
				return err
			},
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			session := newRecordingSession()
			defer session.Close()
			cfg := DefaultConfig
			cfg.OSCOREProxy = true
			cfg.OSCOREOuterBlockwise = true
			createBlockWise := func(cc *Conn) *blockwise.BlockWise[*Conn] {
				return blockwise.New(cc, time.Minute, func(error) {}, nil)
			}
			cc := NewConnWithOpts(session, &cfg, WithBlockWise(createBlockWise))
			defer cc.Close()

			request := cc.AcquireMessage(context.Background())
			defer cc.ReleaseMessage(request)
			request.SetType(message.NonConfirmable)
			request.SetCode(codes.GET)
			request.SetToken(message.Token{0x42})

			err := test.run(cc, request)
			if test.name == "Do" {
				require.Error(t, err)
			} else {
				require.NoError(t, err)
			}
		})
	}
}

func TestOSCOREOuterBlockwiseProxyResponseDoesNotUnprotectWithoutProcessor(t *testing.T) {
	recording := newRecordingSession()
	defer recording.Close()
	session := &responseRecordingSession{recordingSession: recording}
	cfg := DefaultConfig
	cfg.OSCOREProxy = true
	cfg.OSCOREOuterBlockwise = true
	cc := NewConnWithOpts(session, &cfg, WithBlockWise(func(cc *Conn) *blockwise.BlockWise[*Conn] {
		return blockwise.New(cc, time.Minute, func(error) {}, nil)
	}))
	defer cc.Close()
	session.onWrite = func(req *pool.Message) error {
		response := pool.NewMessage(req.Context())
		response.SetCode(codes.Content)
		response.SetToken(req.Token())
		response.SetOptionBytes(message.OSCORE, nil)
		handler, ok := cc.tokenHandlerContainer.Load(string(req.Token()))
		if !ok {
			return fmt.Errorf("response handler is not registered")
		}
		handler(responsewriter.New(response, cc), response)
		return nil
	}

	request := cc.AcquireMessage(context.Background())
	defer cc.ReleaseMessage(request)
	request.SetType(message.NonConfirmable)
	request.SetCode(codes.GET)
	request.SetToken(message.Token{0x47})
	response, err := cc.doOuterBlockwise(request)
	require.NoError(t, err)
	defer cc.ReleaseMessage(response)
	require.True(t, response.HasOption(message.OSCORE))
}

func TestFailedOSCOREWriteRemovesExchange(t *testing.T) {
	securityContext, err := oscore.NewContext(oscore.ContextConfig{
		UnsafeVolatileSenderSequence: true,
		AcceptReplayStateLoss:        true,
		MasterSecret:                 []byte("failed OSCORE write test"),
		SenderID:                     []byte("client"),
		RecipientID:                  []byte("server"),
	})
	require.NoError(t, err)
	processor, err := oscore.NewProcessor(oscore.ProcessorConfig{Contexts: []*oscore.Context{securityContext}})
	require.NoError(t, err)
	session := newRecordingSession()
	defer session.Close()
	writeErr := errors.New("write failed")
	session.writeErr = writeErr
	cfg := DefaultConfig
	cfg.OSCORE = processor
	cc := NewConnWithOpts(session, &cfg)
	defer cc.Close()

	request := cc.AcquireMessage(context.Background())
	defer cc.ReleaseMessage(request)
	request.SetCode(codes.GET)
	request.SetToken(message.Token{0x73})
	require.ErrorIs(t, cc.WriteMessage(request), writeErr)
	cc.oscoreMu.Lock()
	_, exists := cc.oscoreExchanges[string(request.Token())]
	cc.oscoreMu.Unlock()
	require.False(t, exists, "failed writes must not retain an OSCORE exchange")
}

func TestOSCOREExchangeSurvivesEndOfAcknowledgmentWait(t *testing.T) {
	securityContext, err := oscore.NewContext(oscore.ContextConfig{
		UnsafeVolatileSenderSequence: true,
		AcceptReplayStateLoss:        true,
		MasterSecret:                 []byte("OSCORE acknowledgment timeout test"),
		SenderID:                     []byte("client"),
		RecipientID:                  []byte("server"),
	})
	require.NoError(t, err)
	processor, err := oscore.NewProcessor(oscore.ProcessorConfig{Contexts: []*oscore.Context{securityContext}})
	require.NoError(t, err)
	session := newRecordingSession()
	defer session.Close()
	cfg := DefaultConfig
	cfg.TransmissionAcknowledgeTimeout = time.Hour // no retransmission
	cfg.OSCORE = processor
	cc := NewConnWithOpts(session, &cfg)
	defer cc.Close()

	requestCtx, cancel := context.WithCancel(context.Background())
	defer cancel()
	request := cc.AcquireMessage(requestCtx)
	defer cc.ReleaseMessage(request)
	request.SetCode(codes.GET)
	request.SetToken(message.Token{0x75})
	written := make(chan error, 1)
	go func() { written <- cc.WriteMessage(request) }()
	// The wait for the ACK ends only once the request is sent.
	require.Eventually(t, func() bool { return session.writtenCount() == 1 }, 10*time.Second, time.Millisecond)
	cancel()
	require.ErrorIs(t, <-written, context.Canceled)
	require.Equal(t, 1, session.writtenCount(), "the protected request was sent once")
	cc.oscoreMu.Lock()
	_, exists := cc.oscoreExchanges[string(request.Token())]
	cc.oscoreMu.Unlock()
	require.True(t, exists, "the end of the ACK wait must not roll back an exchange for a request already sent")
}

func TestFailedOSCOREWriteDoesNotRemoveReplacementExchange(t *testing.T) {
	securityContext, err := oscore.NewContext(oscore.ContextConfig{
		UnsafeVolatileSenderSequence: true,
		AcceptReplayStateLoss:        true,
		MasterSecret:                 []byte("replacement OSCORE exchange test"),
		SenderID:                     []byte("client"),
		RecipientID:                  []byte("server"),
	})
	require.NoError(t, err)
	processor, err := oscore.NewProcessor(oscore.ProcessorConfig{Contexts: []*oscore.Context{securityContext}})
	require.NoError(t, err)
	session := newRecordingSession()
	defer session.Close()
	cfg := DefaultConfig
	cfg.OSCORE = processor
	cc := NewConnWithOpts(session, &cfg)
	defer cc.Close()

	makeRequest := func() *pool.Message {
		request := cc.AcquireMessage(context.Background())
		request.SetCode(codes.GET)
		request.SetToken(message.Token{0x74})
		return request
	}
	firstRequest := makeRequest()
	defer cc.ReleaseMessage(firstRequest)
	_, finishFirst, err := cc.protectOutgoingRequest(firstRequest)
	require.NoError(t, err)
	finishFirst(true)
	cc.oscoreMu.Lock()
	firstExchange := cc.oscoreExchanges[string(message.Token{0x74})].exchange
	cc.oscoreMu.Unlock()
	secondRequest := makeRequest()
	defer cc.ReleaseMessage(secondRequest)
	_, finishSecond, err := cc.protectOutgoingRequest(secondRequest)
	require.NoError(t, err)

	cc.oscoreMu.Lock()
	secondExchange := cc.oscoreExchanges[string(message.Token{0x74})].exchange
	cc.oscoreMu.Unlock()
	finishSecond(false)
	cc.oscoreMu.Lock()
	current := cc.oscoreExchanges[string(message.Token{0x74})].exchange
	cc.oscoreMu.Unlock()
	require.Equal(t, firstExchange.RequestPartialIVBytes(), current.RequestPartialIVBytes(),
		"failed replacement must restore the earlier request that was sent")
	require.True(t, cc.oscoreRequiredResponses.Has(string(message.Token{0x74}), time.Now()),
		"rollback must retain the earlier exchange's response requirement")
	require.NotEqual(t, firstExchange.RequestPartialIVBytes(), secondExchange.RequestPartialIVBytes())
}

func TestFailedConcurrentOSCOREExchangesDoNotRestoreFailedEntry(t *testing.T) {
	securityContext, err := oscore.NewContext(oscore.ContextConfig{
		UnsafeVolatileSenderSequence: true,
		AcceptReplayStateLoss:        true,
		MasterSecret:                 []byte("failed concurrent OSCORE exchanges test"),
		SenderID:                     []byte("client"),
		RecipientID:                  []byte("server"),
	})
	require.NoError(t, err)
	processor, err := oscore.NewProcessor(oscore.ProcessorConfig{Contexts: []*oscore.Context{securityContext}})
	require.NoError(t, err)
	session := newRecordingSession()
	defer session.Close()
	cfg := DefaultConfig
	cfg.OSCORE = processor
	cc := NewConnWithOpts(session, &cfg)
	defer cc.Close()

	makeRequest := func() *pool.Message {
		request := cc.AcquireMessage(context.Background())
		request.SetCode(codes.GET)
		request.SetToken(message.Token{0x76})
		return request
	}
	firstRequest := makeRequest()
	defer cc.ReleaseMessage(firstRequest)
	_, finishFirst, err := cc.protectOutgoingRequest(firstRequest)
	require.NoError(t, err)
	secondRequest := makeRequest()
	defer cc.ReleaseMessage(secondRequest)
	_, finishSecond, err := cc.protectOutgoingRequest(secondRequest)
	require.NoError(t, err)

	cc.oscoreMu.Lock()
	_, exists := cc.oscoreExchanges[string(message.Token{0x76})]
	cc.oscoreMu.Unlock()
	require.True(t, exists, "the newer pending exchange must be tracked before rollback")
	finishFirst(false)
	finishSecond(false)
	cc.oscoreMu.Lock()
	_, exists = cc.oscoreExchanges[string(message.Token{0x76})]
	cc.oscoreMu.Unlock()
	require.False(t, exists, "rolling back a newer failed request must not restore an older failed request")
}

func TestThreeConcurrentOSCOREExchangeRollbacksRestoreLatestSentEntry(t *testing.T) {
	tests := []struct {
		name        string
		finishOrder func(finish [3]func(bool))
		wantIndex   int
	}{
		{
			name: "first sent, second and third fail",
			finishOrder: func(finish [3]func(bool)) {
				finish[0](true)
				finish[1](false)
				finish[2](false)
			},
			wantIndex: 0,
		},
		{
			name: "second sent, first and third fail",
			finishOrder: func(finish [3]func(bool)) {
				finish[1](true)
				finish[0](false)
				finish[2](false)
			},
			wantIndex: 1,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			securityContext, err := oscore.NewContext(oscore.ContextConfig{
				UnsafeVolatileSenderSequence: true,
				AcceptReplayStateLoss:        true,
				MasterSecret:                 []byte("three concurrent OSCORE exchanges test"),
				SenderID:                     []byte("client"),
				RecipientID:                  []byte("server"),
			})
			require.NoError(t, err)
			processor, err := oscore.NewProcessor(oscore.ProcessorConfig{Contexts: []*oscore.Context{securityContext}})
			require.NoError(t, err)
			session := newRecordingSession()
			defer session.Close()
			cfg := DefaultConfig
			cfg.OSCORE = processor
			cc := NewConnWithOpts(session, &cfg)
			defer cc.Close()

			var finish [3]func(bool)
			var piv [3][]byte
			for i := range finish {
				request := cc.AcquireMessage(context.Background())
				defer cc.ReleaseMessage(request)
				request.SetCode(codes.GET)
				request.SetToken(message.Token{0x77})
				_, release, protectErr := cc.protectOutgoingRequest(request)
				require.NoError(t, protectErr)
				finish[i] = release
				cc.oscoreMu.Lock()
				piv[i] = cc.oscoreExchanges[string(request.Token())].exchange.RequestPartialIVBytes()
				cc.oscoreMu.Unlock()
			}

			tt.finishOrder(finish)
			cc.oscoreMu.Lock()
			current, exists := cc.oscoreExchanges[string(message.Token{0x77})]
			cc.oscoreMu.Unlock()
			require.True(t, exists)
			require.Equal(t, piv[tt.wantIndex], current.exchange.RequestPartialIVBytes())
		})
	}
}

func TestOSCOREExchangeChainIsBoundedPerToken(t *testing.T) {
	securityContext, err := oscore.NewContext(oscore.ContextConfig{
		UnsafeVolatileSenderSequence: true,
		AcceptReplayStateLoss:        true,
		MasterSecret:                 []byte("bounded OSCORE exchange chain test"),
		SenderID:                     []byte("client"),
		RecipientID:                  []byte("server"),
	})
	require.NoError(t, err)
	processor, err := oscore.NewProcessor(oscore.ProcessorConfig{Contexts: []*oscore.Context{securityContext}})
	require.NoError(t, err)
	session := newRecordingSession()
	defer session.Close()
	cfg := DefaultConfig
	cfg.OSCORE = processor
	cc := NewConnWithOpts(session, &cfg)
	defer cc.Close()

	finish := make([]func(bool), 0, maxOSCOREExchangeRecordsPerToken)
	for range maxOSCOREExchangeRecordsPerToken {
		request := cc.AcquireMessage(context.Background())
		request.SetCode(codes.GET)
		request.SetToken(message.Token{0x78})
		_, release, protectErr := cc.protectOutgoingRequest(request)
		cc.ReleaseMessage(request)
		require.NoError(t, protectErr)
		finish = append(finish, release)
	}

	finish[0](false)
	request := cc.AcquireMessage(context.Background())
	request.SetCode(codes.GET)
	request.SetToken(message.Token{0x78})
	_, release, err := cc.protectOutgoingRequest(request)
	cc.ReleaseMessage(request)
	require.NoError(t, err, "failed ancestors must be pruned to make room")
	finish = append(finish, release)

	request = cc.AcquireMessage(context.Background())
	request.SetCode(codes.GET)
	request.SetToken(message.Token{0x78})
	_, release, err = cc.protectOutgoingRequest(request)
	cc.ReleaseMessage(request)
	require.ErrorContains(t, err, "too many pending OSCORE exchanges")
	require.Nil(t, release)

	cc.oscoreMu.Lock()
	record := cc.oscoreExchanges[string(message.Token{0x78})].record
	count := 0
	for ; record != nil; record = record.previous {
		count++
	}
	cc.oscoreMu.Unlock()
	require.Equal(t, maxOSCOREExchangeRecordsPerToken, count)

	for i := len(finish) - 1; i >= 0; i-- {
		finish[i](false)
	}
	cc.oscoreMu.Lock()
	_, exists := cc.oscoreExchanges[string(message.Token{0x78})]
	cc.oscoreMu.Unlock()
	require.False(t, exists)
}

func TestSuccessfulOSCOREWritesKeepOnlyReachableResponseRequirements(t *testing.T) {
	securityContext, err := oscore.NewContext(oscore.ContextConfig{
		UnsafeVolatileSenderSequence: true,
		AcceptReplayStateLoss:        true,
		MasterSecret:                 []byte("bounded OSCORE response requirements"),
		SenderID:                     []byte("client"),
		RecipientID:                  []byte("server"),
	})
	require.NoError(t, err)
	processor, err := oscore.NewProcessor(oscore.ProcessorConfig{Contexts: []*oscore.Context{securityContext}})
	require.NoError(t, err)
	session := newRecordingSession()
	defer session.Close()
	cfg := DefaultConfig
	cfg.OSCORE = processor
	cc := NewConnWithOpts(session, &cfg)
	defer cc.Close()

	const token = "\x79"
	cc.oscoreObservations[token] = udpOSCORERequestContext{}
	for range 100 {
		request := cc.AcquireMessage(context.Background())
		request.SetCode(codes.GET)
		request.SetToken(message.Token(token))
		request.SetOptionUint32(message.Observe, 0)
		_, finish, protectErr := cc.protectOutgoingRequest(request)
		cc.ReleaseMessage(request)
		require.NoError(t, protectErr)
		finish(true)

		cc.oscoreMu.Lock()
		requirementCount := len(cc.oscoreRequiredResponses[token])
		current := cc.oscoreExchanges[token]
		_, currentRequired := cc.oscoreRequiredResponses[token][current.exchange]
		cc.oscoreMu.Unlock()
		require.Equal(t, 1, requirementCount,
			"superseded exchanges must not retain response requirements")
		require.True(t, currentRequired, "the current exchange must remain protected")
	}
}

func TestOSCOREMessageTransformsPreserveControlMessage(t *testing.T) {
	masterSecret := []byte("OSCORE control message preservation test")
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
	processor, err := oscore.NewProcessor(oscore.ProcessorConfig{
		Contexts:        []*oscore.Context{serverContext},
		PlaintextPolicy: oscore.PlaintextDisabled,
	})
	require.NoError(t, err)
	session := newRecordingSession()
	defer session.Close()
	cfg := DefaultConfig
	cfg.OSCORE = processor
	cc := NewConnWithOpts(session, &cfg)
	defer cc.Close()

	requestOptions, _, err := (message.Options{}).SetObserve(nil, 0)
	require.NoError(t, err)
	protectedRequest, _, err := clientContext.ProtectRequest(message.Message{
		Code:      codes.GET,
		Token:     message.Token{0x51},
		Options:   requestOptions,
		Type:      message.Confirmable,
		MessageID: 51,
	})
	require.NoError(t, err)
	request := cc.AcquireMessage(context.Background())
	defer cc.ReleaseMessage(request)
	request.SetMessage(protectedRequest)
	requestControl := &coapNet.ControlMessage{
		Dst:     net.IPv4(203, 0, 113, 51),
		IfIndex: 5,
	}
	request.SetControlMessage(requestControl)
	wireRequest := pool.NewMessage(context.Background())
	wireRequest.SetMessage(protectedRequest)
	datagram, err := wireRequest.MarshalWithEncoder(coder.DefaultCoder)
	require.NoError(t, err)

	drop, err := cc.processIncomingOSCORERequest(request, datagram)
	require.NoError(t, err)
	require.False(t, drop)
	require.Same(t, requestControl, request.ControlMessage(), "request decryption must preserve receive metadata")

	responseOptions, _, err := (message.Options{}).SetObserve(nil, 0)
	require.NoError(t, err)
	response := cc.AcquireMessage(context.Background())
	defer cc.ReleaseMessage(response)
	response.SetCode(codes.Content)
	response.SetToken(request.Token())
	response.ResetOptionsTo(responseOptions)
	responseControl := &coapNet.ControlMessage{
		Src:     net.IPv4(203, 0, 113, 52),
		IfIndex: 6,
	}
	response.SetControlMessage(responseControl)
	require.NoError(t, cc.protectResponseForRequest(request, response))
	require.Same(t, responseControl, response.ControlMessage(), "response protection must preserve selected egress metadata")

	notificationOptions, _, err := (message.Options{}).SetObserve(make([]byte, 4), 1)
	require.NoError(t, err)
	notification := cc.AcquireMessage(context.Background())
	defer cc.ReleaseMessage(notification)
	notification.SetCode(codes.Content)
	notification.SetToken(request.Token())
	notification.ResetOptionsTo(notificationOptions)
	notificationControl := &coapNet.ControlMessage{
		Src:     net.IPv4(203, 0, 113, 53),
		IfIndex: 7,
	}
	notification.SetControlMessage(notificationControl)
	_, err = cc.protectObservationResponse(notification)
	require.NoError(t, err)
	require.Same(t, notificationControl, notification.ControlMessage(), "notification protection must preserve selected egress metadata")
}

func TestConcurrentDuplicateOSCORERequestIsProcessedOnce(t *testing.T) {
	const mid = 0x4321
	clientContext, err := oscore.NewContext(oscore.ContextConfig{
		UnsafeVolatileSenderSequence: true,
		AcceptReplayStateLoss:        true,
		MasterSecret:                 []byte("concurrent duplicate OSCORE request"),
		SenderID:                     []byte("client"),
		RecipientID:                  []byte("server"),
	})
	require.NoError(t, err)
	serverContext, err := oscore.NewContext(oscore.ContextConfig{
		UnsafeVolatileSenderSequence: true,
		AcceptReplayStateLoss:        true,
		MasterSecret:                 []byte("concurrent duplicate OSCORE request"),
		SenderID:                     []byte("server"),
		RecipientID:                  []byte("client"),
	})
	require.NoError(t, err)
	processor, err := oscore.NewProcessor(oscore.ProcessorConfig{
		Contexts:        []*oscore.Context{serverContext},
		PlaintextPolicy: oscore.PlaintextDisabled,
	})
	require.NoError(t, err)
	protected, _, err := clientContext.ProtectRequest(message.Message{
		Code:      codes.GET,
		Token:     message.Token{0x43},
		Type:      message.Confirmable,
		MessageID: mid,
	})
	require.NoError(t, err)
	wireMessage := pool.NewMessage(context.Background())
	wireMessage.SetMessage(protected)
	datagram, err := wireMessage.MarshalWithEncoder(coder.DefaultCoder)
	require.NoError(t, err)

	session := newRecordingSession()
	defer session.Close()
	cfg := DefaultConfig
	cfg.OSCORE = processor
	cfg.OSCOREErrorResponses = true
	cc := NewConnWithOpts(session, &cfg)
	defer cc.Close()

	type result struct {
		drop bool
		err  error
	}
	start := make(chan struct{})
	results := make(chan result, 2)
	for range 2 {
		go func() {
			req := cc.AcquireMessage(context.Background())
			req.SetMessage(protected)
			<-start
			drop, processErr := cc.processIncomingOSCORERequest(req, datagram)
			cc.ReleaseMessage(req)
			results <- result{drop: drop, err: processErr}
		}()
	}
	close(start)

	processed, suppressed := 0, 0
	for range 2 {
		got := <-results
		require.NoError(t, got.err)
		if got.drop {
			suppressed++
		} else {
			processed++
		}
	}
	require.Equal(t, 1, processed, "exactly one copy should be decrypted")
	require.Equal(t, 1, suppressed, "the concurrent duplicate should be suppressed")
	require.Zero(t, session.writtenCount(), "a duplicate must not cause an OSCORE 4.01 response")
}

func TestDuplicateOSCOREReplayRecoveryChallengeRetransmitsCachedResponse(t *testing.T) {
	const mid = 0x4322
	masterSecret := []byte("duplicate OSCORE replay-recovery challenge")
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
		RequireEchoRecovery:          true,
		MasterSecret:                 masterSecret,
		SenderID:                     []byte("server"),
		RecipientID:                  []byte("client"),
	})
	require.NoError(t, err)
	processor, err := oscore.NewProcessor(oscore.ProcessorConfig{Contexts: []*oscore.Context{serverContext}})
	require.NoError(t, err)
	protected, _, err := clientContext.ProtectRequest(message.Message{
		Code: codes.GET, Token: message.Token{0x44},
		Type: message.Confirmable, MessageID: mid,
	})
	require.NoError(t, err)
	wireRequest := pool.NewMessage(context.Background())
	wireRequest.SetMessage(protected)
	datagram, err := wireRequest.MarshalWithEncoder(coder.DefaultCoder)
	require.NoError(t, err)

	session := newRecordingSession()
	defer session.Close()
	cfg := DefaultConfig
	cfg.OSCORE = processor
	cc := NewConnWithOpts(session, &cfg)
	defer cc.Close()

	// The cache still holds the response to an earlier request.
	earlier := cc.AcquireMessage(context.Background())
	earlier.SetMessage(message.Message{Code: codes.Content, Type: message.Acknowledgement, MessageID: mid})
	require.NoError(t, cc.addResponseToCache(verifiedMessageID(mid), earlier))
	cc.ReleaseMessage(earlier)
	for range 2 {
		request := cc.AcquireMessage(context.Background())
		request.SetMessage(protected)
		handled, processErr := cc.processIncomingOSCORERequest(request, datagram)
		cc.ReleaseMessage(request)
		require.NoError(t, processErr)
		require.True(t, handled)
	}
	require.Equal(t, 2, session.writtenCount())

	session.mu.Lock()
	first, second := session.written[0], session.written[1]
	firstWire, firstErr := first.MarshalWithEncoder(coder.DefaultCoder)
	secondWire, secondErr := second.MarshalWithEncoder(coder.DefaultCoder)
	session.mu.Unlock()
	require.NoError(t, firstErr)
	require.NoError(t, secondErr)
	require.Equal(t, firstWire, secondWire, "duplicate request must retransmit the identical protected Echo challenge")
	require.True(t, second.HasOption(message.OSCORE))
	require.Equal(t, message.Acknowledgement, second.Type(),
		"a duplicate Confirmable request must receive an ACK response")
}

// failingStoreCache fails to store a response.
type failingStoreCache struct{ MessageCache }

func (failingStoreCache) Store(string, *pool.Message) error { return errors.New("cache store failed") }

// The replay window refuses a challenged request after the recovery, so its
// sender must get the challenge also when it cannot be cached, or from the
// cache when the write failed.
func TestOSCOREReplayRecoveryChallengeSurvivesOneFailure(t *testing.T) {
	const mid = 0x4325
	newContext := func(senderID, recipientID string, requireRecovery bool) *oscore.Context {
		securityContext, err := oscore.NewContext(oscore.ContextConfig{
			UnsafeVolatileSenderSequence: true,
			AcceptReplayStateLoss:        !requireRecovery,
			RequireEchoRecovery:          requireRecovery,
			MasterSecret:                 []byte("failed OSCORE replay-recovery challenge"),
			SenderID:                     []byte(senderID),
			RecipientID:                  []byte(recipientID),
		})
		require.NoError(t, err)
		return securityContext
	}
	for _, test := range []struct {
		name     string
		cache    MessageCache
		writeErr error
	}{
		{name: "write", cache: newMessageCache(), writeErr: errors.New("write failed")},
		{name: "cache", cache: failingStoreCache{newMessageCache()}},
	} {
		t.Run(test.name, func(t *testing.T) {
			clientContext, serverContext := newContext("client", "server", false), newContext("server", "client", true)
			processor, err := oscore.NewProcessor(oscore.ProcessorConfig{Contexts: []*oscore.Context{serverContext}})
			require.NoError(t, err)
			cfg := DefaultConfig
			cfg.OSCORE = processor
			cc, session := newCustomCacheConn(t, &cfg, test.cache)
			protect := func(options message.Options) (message.Message, oscore.Exchange) {
				protected, exchange, errP := clientContext.ProtectRequest(message.Message{
					Code: codes.GET, Token: message.Token{0x47}, Options: options,
					Type: message.Confirmable, MessageID: mid,
				})
				require.NoError(t, errP)
				return protected, exchange
			}
			first, _ := protect(nil)
			_, _, err = serverContext.UnprotectRequest(first)
			echo, ok := oscore.ReplayRecoveryEcho(err)
			require.True(t, ok)
			recovery, _ := protect(message.Options{{ID: message.Echo, Value: echo}})
			challenged, exchange := protect(nil)
			receive := func() {
				request := cc.AcquireMessage(context.Background())
				defer cc.ReleaseMessage(request)
				request.SetMessage(challenged)
				handled, _ := cc.processIncomingOSCORERequest(request, challenged.Payload)
				require.True(t, handled)
			}

			session.setWriteError(test.writeErr)
			receive()
			session.setWriteError(nil)
			_, _, err = serverContext.UnprotectRequest(recovery)
			require.NoError(t, err)
			if test.writeErr != nil {
				require.Zero(t, session.writtenCount())
				receive()
			}

			require.Equal(t, 1, session.writtenCount())
			response, err := udpPoolMessageToOSCOREMessage(session.lastWritten())
			require.NoError(t, err)
			plaintext, err := clientContext.UnprotectResponse(response, exchange)
			require.NoError(t, err)
			require.Equal(t, codes.Unauthorized, plaintext.Code)
			require.True(t, plaintext.Options.HasOption(message.Echo))
		})
	}
}

// forgettingCache keeps a stored response only while keeps is set.
type forgettingCache struct {
	MessageCache
	keeps bool
}

func (c *forgettingCache) Store(key string, msg *pool.Message) error {
	if !c.keeps {
		return nil
	}
	return c.MessageCache.Store(key, msg)
}

func (c *forgettingCache) evict() { c.MessageCache = newMessageCache() }

// A response cache may keep no response, or evict it. A retransmission of a
// challenged request gets the same challenge also then, and takes nothing from the
// budget. After the recovery only the cache has the challenge.
func TestOSCOREReplayRecoveryChallengeIsRepeatedWithoutCache(t *testing.T) {
	for _, evicts := range []bool{false, true} {
		t.Run(fmt.Sprintf("evicts=%v", evicts), func(t *testing.T) {
			newContext := func(senderID, recipientID string, requireRecovery bool) *oscore.Context {
				securityContext, err := oscore.NewContext(oscore.ContextConfig{
					UnsafeVolatileSenderSequence: true,
					AcceptReplayStateLoss:        !requireRecovery,
					RequireEchoRecovery:          requireRecovery,
					MasterSecret:                 []byte("repeated OSCORE replay-recovery challenge"),
					SenderID:                     []byte(senderID),
					RecipientID:                  []byte(recipientID),
				})
				require.NoError(t, err)
				return securityContext
			}
			clientContext, serverContext := newContext("client", "server", false), newContext("server", "client", true)
			processor, err := oscore.NewProcessor(oscore.ProcessorConfig{Contexts: []*oscore.Context{serverContext}})
			require.NoError(t, err)
			cfg := DefaultConfig
			cfg.OSCORE = processor
			cfg.OSCOREErrorResponses = true
			cache := &forgettingCache{MessageCache: newMessageCache(), keeps: evicts}
			cc, session := newCustomCacheConn(t, &cfg, cache)
			receive := func(typ message.Type, mid int32, options message.Options) (func(handled bool), oscore.Exchange) {
				protected, exchange, errP := clientContext.ProtectRequest(message.Message{
					Code: codes.GET, Token: message.Token{0x48}, Options: options,
					Type: typ, MessageID: mid,
				})
				require.NoError(t, errP)
				return func(handled bool) {
					request := cc.AcquireMessage(context.Background())
					defer cc.ReleaseMessage(request)
					request.SetMessage(protected)
					got, errP := cc.processIncomingOSCORERequest(request, protected.Payload)
					require.NoError(t, errP)
					require.Equal(t, handled, got)
				}, exchange
			}
			send, exchange := receive(message.Confirmable, 1, nil)

			session.setWriteError(errors.New("write failed"))
			send(true)
			session.setWriteError(nil)
			require.Zero(t, session.writtenCount())
			if evicts {
				send(true)
				require.Equal(t, 1, session.writtenCount())
				cache.keeps = false
				cache.evict()
			}
			before := session.writtenCount()
			var first, echo []byte
			// More than the budget of a peer.
			const copies = 20
			for i := range copies {
				send(true)
				require.Equal(t, before+i+1, session.writtenCount())
				response, errR := udpPoolMessageToOSCOREMessage(session.lastWritten())
				require.NoError(t, errR)
				require.Equal(t, message.Acknowledgement, response.Type)
				require.EqualValues(t, 1, response.MessageID)
				if i > 0 {
					require.Equal(t, first, response.Payload, "another challenge")
					continue
				}
				first = bytes.Clone(response.Payload)
				plaintext, errR := clientContext.UnprotectResponse(response, exchange)
				require.NoError(t, errR)
				require.Equal(t, codes.Unauthorized, plaintext.Code)
				echo, errR = plaintext.Options.GetBytes(message.Echo)
				require.NoError(t, errR)
			}

			// A Non-confirmable request is not retransmitted: a copy is ignored.
			sendNon, _ := receive(message.NonConfirmable, 3, nil)
			sendNon(true)
			before++
			require.Equal(t, before+copies, session.writtenCount())
			sendNon(true)
			require.Equal(t, before+copies, session.writtenCount(), "a copy of a Non-confirmable request was answered")

			// It is cached again when the cache keeps it.
			cache.keeps = true
			send(true)
			recovery, _ := receive(message.Confirmable, 2, message.Options{{ID: message.Echo, Value: bytes.Clone(echo)}})
			recovery(false)
			send(true)
			require.Equal(t, before+copies+2, session.writtenCount())
			response, err := udpPoolMessageToOSCOREMessage(session.lastWritten())
			require.NoError(t, err)
			require.Equal(t, first, response.Payload)
			cache.evict()
			send(true)
			require.Equal(t, before+copies+2, session.writtenCount(), "a request was answered after the recovery")
		})
	}
}

func TestDuplicateOSCOREProcessingErrorRetransmitsCachedResponse(t *testing.T) {
	const mid = 0x4324
	clientContext, err := oscore.NewContext(oscore.ContextConfig{
		UnsafeVolatileSenderSequence: true,
		AcceptReplayStateLoss:        true,
		MasterSecret:                 []byte("duplicate OSCORE processing error"),
		SenderID:                     []byte("client"),
		RecipientID:                  []byte("server"),
	})
	require.NoError(t, err)
	processor, err := oscore.NewProcessor(oscore.ProcessorConfig{
		PlaintextPolicy: oscore.PlaintextAllowed,
	})
	require.NoError(t, err)
	protected, _, err := clientContext.ProtectRequest(message.Message{
		Code: codes.GET, Token: message.Token{0x46},
		Type: message.Confirmable, MessageID: mid,
	})
	require.NoError(t, err)
	wireRequest := pool.NewMessage(context.Background())
	wireRequest.SetMessage(protected)
	datagram, err := wireRequest.MarshalWithEncoder(coder.DefaultCoder)
	require.NoError(t, err)

	session := newRecordingSession()
	defer session.Close()
	cfg := DefaultConfig
	cfg.OSCORE = processor
	cfg.OSCOREErrorResponses = true
	cc := NewConnWithOpts(session, &cfg)
	defer cc.Close()

	for range 2 {
		request := cc.AcquireMessage(context.Background())
		request.SetMessage(protected)
		handled, processErr := cc.processIncomingOSCORERequest(request, datagram)
		cc.ReleaseMessage(request)
		require.NoError(t, processErr)
		require.True(t, handled)
	}
	require.Equal(t, 2, session.writtenCount())

	session.mu.Lock()
	first, second := session.written[0], session.written[1]
	firstWire, firstErr := first.MarshalWithEncoder(coder.DefaultCoder)
	secondWire, secondErr := second.MarshalWithEncoder(coder.DefaultCoder)
	session.mu.Unlock()
	require.NoError(t, firstErr)
	require.NoError(t, secondErr)
	require.Equal(t, firstWire, secondWire, "ordinary duplicate error must replay the cached response")
	require.Equal(t, codes.Unauthorized, second.Code())
	require.False(t, second.HasOption(message.OSCORE), "ordinary processing error remains unprotected")
	require.Equal(t, message.Acknowledgement, second.Type(),
		"a duplicate Confirmable request must receive an ACK response")
}

func TestUDPOSCOREResponseProtectionFailureSendsProtectedErrorWithoutClosing(t *testing.T) {
	const masterSecret = "UDP OSCORE response protection fallback"
	clientContext, err := oscore.NewContext(oscore.ContextConfig{
		UnsafeVolatileSenderSequence: true,
		AcceptReplayStateLoss:        true,
		MasterSecret:                 []byte(masterSecret),
		SenderID:                     []byte("client"),
		RecipientID:                  []byte("server"),
	})
	require.NoError(t, err)
	serverContext, err := oscore.NewContext(oscore.ContextConfig{
		UnsafeVolatileSenderSequence: true,
		AcceptReplayStateLoss:        true,
		MasterSecret:                 []byte(masterSecret),
		SenderID:                     []byte("server"),
		RecipientID:                  []byte("client"),
	})
	require.NoError(t, err)
	processor, err := oscore.NewProcessor(oscore.ProcessorConfig{Contexts: []*oscore.Context{serverContext}})
	require.NoError(t, err)
	protectedRequest, clientExchange, err := clientContext.ProtectRequest(message.Message{
		Code: codes.GET, Token: message.Token{0x45},
		Type: message.Confirmable, MessageID: 0x4323,
	})
	require.NoError(t, err)
	wireRequest := pool.NewMessage(context.Background())
	wireRequest.SetMessage(protectedRequest)
	datagram, err := wireRequest.MarshalWithEncoder(coder.DefaultCoder)
	require.NoError(t, err)

	session := newRecordingSession()
	defer session.Close()
	cfg := DefaultConfig
	cfg.OSCORE = processor
	cc := NewConnWithOpts(session, &cfg)
	defer cc.Close()
	request := cc.AcquireMessage(context.Background())
	request.SetMessage(protectedRequest)
	handled, err := cc.processIncomingOSCORERequest(request, datagram)
	require.NoError(t, err)
	require.False(t, handled)

	cc.ProcessReceivedMessageWithHandler(request, func(w *responsewriter.ResponseWriter[*Conn], _ *pool.Message) {
		setErr := w.SetResponse(codes.Content, message.AppOctets, bytes.NewReader(make([]byte, 1<<20)))
		require.NoError(t, setErr)
	})
	require.Equal(t, 1, session.writtenCount())
	require.NoError(t, session.ctx.Err())

	wireResponse := session.lastWritten()
	require.NotNil(t, wireResponse)
	require.True(t, wireResponse.HasOption(message.OSCORE), "fallback error must remain protected")
	responseMessage, err := udpPoolMessageToOSCOREMessage(wireResponse)
	require.NoError(t, err)
	plaintext, err := clientContext.UnprotectResponse(responseMessage, clientExchange)
	require.NoError(t, err)
	require.Equal(t, codes.RequestEntityTooLarge, plaintext.Code)
	require.Empty(t, plaintext.Payload)
}

func TestRetransmitCachedOSCOREResponse(t *testing.T) {
	const mid = 1234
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
	processor, err := oscore.NewProcessor(oscore.ProcessorConfig{
		Contexts:        []*oscore.Context{serverContext},
		PlaintextPolicy: oscore.PlaintextDisabled,
	})
	require.NoError(t, err)

	outerRequest, clientExchange, err := clientContext.ProtectRequest(message.Message{
		Code:      codes.GET,
		Token:     message.Token{1},
		Type:      message.Confirmable,
		MessageID: mid,
	})
	require.NoError(t, err)
	_, serverExchange, err := serverContext.UnprotectRequest(outerRequest)
	require.NoError(t, err)
	response, err := serverContext.ProtectResponse(message.Message{
		Code:      codes.Content,
		Token:     outerRequest.Token,
		Type:      message.Acknowledgement,
		MessageID: mid,
		Payload:   []byte("cached"),
	}, serverExchange)
	require.NoError(t, err)

	session := newRecordingSession()
	defer session.Close()
	cfg := DefaultConfig
	cfg.OSCORE = processor
	cc := NewConnWithOpts(session, &cfg)
	cachedResponse := cc.AcquireMessage(context.Background())
	cachedResponse.SetMessage(response)
	received := &udpOSCOREMessage{mid: mid, arrival: 1}
	cc.oscoreRequests.add(received)
	cc.oscoreRequests.keep(received, time.Now())
	require.NoError(t, cc.addOrderedResponseToCache(verifiedMessageID(mid), 1, cachedResponse))
	cc.ReleaseMessage(cachedResponse)

	retransmittedRequest := cc.AcquireMessage(context.Background())
	retransmittedRequest.SetMessage(outerRequest)
	localAddress := net.ParseIP("203.0.113.42").To4()
	retransmittedRequest.SetControlMessage(&coapNet.ControlMessage{Dst: localAddress, IfIndex: 9})
	require.NoError(t, cc.retransmitOSCOREResponse(retransmittedRequest, *received))
	cc.ReleaseMessage(retransmittedRequest)

	got := session.lastWritten()
	require.NotNil(t, got)
	require.Equal(t, codes.Changed, got.Code())
	require.Equal(t, message.Acknowledgement, got.Type())
	require.Equal(t, int32(mid), got.MessageID())
	require.True(t, got.ControlMessage().Src.Equal(localAddress))
	require.Zero(t, got.ControlMessage().IfIndex, "a cached response to a routable peer follows routing, not the arrival interface")
	require.True(t, got.HasOption(message.OSCORE))
	body, err := got.ReadBody()
	require.NoError(t, err)
	require.True(t, bytes.Equal(response.Payload, body), "retransmitted ciphertext differs")

	opened, err := clientContext.UnprotectResponse(message.Message{
		Code:      got.Code(),
		Token:     got.Token(),
		Options:   got.Options(),
		Payload:   body,
		Type:      got.Type(),
		MessageID: got.MessageID(),
	}, clientExchange)
	require.NoError(t, err)
	require.Equal(t, []byte("cached"), opened.Payload)
}

func TestOSCOREObserveNotificationNumberRejectsOutOfOrder(t *testing.T) {
	const masterSecret = "oscore observe replay test secret"
	clientContext, err := oscore.NewContext(oscore.ContextConfig{
		UnsafeVolatileSenderSequence: true,
		AcceptReplayStateLoss:        true,
		MasterSecret:                 []byte(masterSecret),
		SenderID:                     []byte("client"),
		RecipientID:                  []byte("server"),
	})
	require.NoError(t, err)
	serverContext, err := oscore.NewContext(oscore.ContextConfig{
		UnsafeVolatileSenderSequence: true,
		AcceptReplayStateLoss:        true,
		MasterSecret:                 []byte(masterSecret),
		SenderID:                     []byte("server"),
		RecipientID:                  []byte("client"),
		SenderSequenceNumber:         10,
	})
	require.NoError(t, err)
	processor, err := oscore.NewProcessor(oscore.ProcessorConfig{Contexts: []*oscore.Context{clientContext}})
	require.NoError(t, err)
	observeOptions, _, err := (message.Options{}).SetObserve(nil, 0)
	require.NoError(t, err)
	request, exchange, err := clientContext.ProtectRequest(message.Message{
		Code:    codes.GET,
		Token:   message.Token{1},
		Options: observeOptions,
	})
	require.NoError(t, err)
	_, serverExchange, err := serverContext.UnprotectRequest(request)
	require.NoError(t, err)

	var notifications []message.Message
	for sequence := uint32(1); sequence <= 2; sequence++ {
		options, _, err := (message.Options{}).SetObserve(make([]byte, 4), sequence)
		require.NoError(t, err)
		notification, err := serverContext.ProtectResponseWithPartialIV(message.Message{
			Code:    codes.Content,
			Token:   request.Token,
			Options: options,
		}, serverExchange)
		require.NoError(t, err)
		notifications = append(notifications, notification)
	}

	cc := Conn{
		oscoreProcessor: processor,
		oscoreExchanges: oscore.ExchangeTracker[udpOSCOREExchange]{
			string(request.Token): {
				context:  clientContext,
				exchange: exchange,
				observe:  true,
			},
		},
	}
	deliver := func(notification message.Message) error {
		response := &pool.Message{}
		response.SetMessage(notification)
		return cc.unprotectIncomingResponse(response)
	}
	require.NoError(t, deliver(notifications[1]))
	require.ErrorIs(t, deliver(notifications[0]), oscore.ErrReplay)
	require.ErrorIs(t, deliver(notifications[1]), oscore.ErrReplay)
}

func TestOSCOREObserveNotificationPreservesFullPartialIVForOrdering(t *testing.T) {
	const masterSecret = "OSCORE Observe full Partial IV test"
	clientContext, err := oscore.NewContext(oscore.ContextConfig{
		UnsafeVolatileSenderSequence: true,
		AcceptReplayStateLoss:        true,
		MasterSecret:                 []byte(masterSecret),
		SenderID:                     []byte("client"),
		RecipientID:                  []byte("server"),
	})
	require.NoError(t, err)
	serverContext, err := oscore.NewContext(oscore.ContextConfig{
		UnsafeVolatileSenderSequence: true,
		AcceptReplayStateLoss:        true,
		MasterSecret:                 []byte(masterSecret),
		SenderID:                     []byte("server"),
		RecipientID:                  []byte("client"),
		SenderSequenceNumber:         0x1000000,
	})
	require.NoError(t, err)
	processor, err := oscore.NewProcessor(oscore.ProcessorConfig{Contexts: []*oscore.Context{clientContext}})
	require.NoError(t, err)
	requestOptions, _, err := (message.Options{}).SetObserve(nil, 0)
	require.NoError(t, err)
	request, clientExchange, err := clientContext.ProtectRequest(message.Message{
		Code:    codes.GET,
		Token:   message.Token{0x72},
		Options: requestOptions,
	})
	require.NoError(t, err)
	_, serverExchange, err := serverContext.UnprotectRequest(request)
	require.NoError(t, err)
	protected, err := serverContext.ProtectResponseWithPartialIV(message.Message{
		Code:    codes.Content,
		Token:   request.Token,
		Options: message.Options{{ID: message.Observe}},
	}, serverExchange)
	require.NoError(t, err)

	cc := Conn{
		oscoreProcessor: processor,
		oscoreExchanges: oscore.ExchangeTracker[udpOSCOREExchange]{
			string(request.Token): {context: clientContext, exchange: clientExchange, observe: true},
		},
	}
	response := pool.NewMessage(context.Background())
	response.SetMessage(protected)
	require.NoError(t, cc.unprotectIncomingResponse(response))
	sequence, ok := observation.AuthenticatedSequenceNumber(response.Context())
	require.True(t, ok)
	require.Equal(t, uint64(0x1000000), sequence)
	observeValue, err := response.Observe()
	require.NoError(t, err)
	require.Zero(t, observeValue, "the on-wire Observe sequence remains the low 24 bits")
}

func TestOSCOREQBlockRecoveryExchangeSurvivesFinalBlockFirst(t *testing.T) {
	const masterSecret = "OSCORE Q-Block recovery exchange test"
	clientContext, err := oscore.NewContext(oscore.ContextConfig{
		UnsafeVolatileSenderSequence: true,
		AcceptReplayStateLoss:        true,
		MasterSecret:                 []byte(masterSecret),
		SenderID:                     []byte("client"),
		RecipientID:                  []byte("server"),
	})
	require.NoError(t, err)
	serverContext, err := oscore.NewContext(oscore.ContextConfig{
		UnsafeVolatileSenderSequence: true,
		AcceptReplayStateLoss:        true,
		MasterSecret:                 []byte(masterSecret),
		SenderID:                     []byte("server"),
		RecipientID:                  []byte("client"),
	})
	require.NoError(t, err)
	processor, err := oscore.NewProcessor(oscore.ProcessorConfig{Contexts: []*oscore.Context{clientContext}})
	require.NoError(t, err)
	session := newRecordingSession()
	defer session.Close()
	cfg := DefaultConfig
	cfg.OSCORE = processor
	cc := NewConnWithOpts(session, &cfg)
	defer cc.Close()

	request := cc.AcquireMessage(context.Background())
	defer cc.ReleaseMessage(request)
	request.SetCode(codes.GET)
	request.SetToken(message.Token{0x71})
	requestOption, err := blockwise.EncodeQBlockOption(blockwise.SZX16, 0, true)
	require.NoError(t, err)
	request.SetOptionUint32(message.QBlock2, requestOption)
	wireRequest, releaseWireRequest, err := cc.protectOutgoingRequest(request)
	require.NoError(t, err)
	defer releaseWireRequest(false)
	cc.oscoreMu.Lock()
	qBlock2Tracked := cc.oscoreExchanges[string(request.Token())].qBlock2
	cc.oscoreMu.Unlock()
	require.True(t, qBlock2Tracked)

	requestPayload, err := wireRequest.ReadBody()
	require.NoError(t, err)
	_, serverExchange, err := serverContext.UnprotectRequest(message.Message{
		Code:    wireRequest.Code(),
		Token:   wireRequest.Token(),
		Options: wireRequest.Options(),
		Payload: requestPayload,
	})
	require.NoError(t, err)
	deliver := func(num int64, more bool) {
		responseOptions := message.Options{}
		option, encodeErr := blockwise.EncodeQBlockOption(blockwise.SZX16, num, more)
		require.NoError(t, encodeErr)
		responseOptions, _, encodeErr = responseOptions.SetUint32(make([]byte, 4), message.QBlock2, option)
		require.NoError(t, encodeErr)
		protected, protectErr := serverContext.ProtectResponseWithPartialIV(message.Message{
			Code:    codes.Content,
			Token:   request.Token(),
			Options: responseOptions,
			Payload: []byte{byte(num)},
		}, serverExchange)
		require.NoError(t, protectErr)
		response := pool.NewMessage(context.Background())
		response.SetMessage(protected)
		require.NoError(t, cc.unprotectIncomingResponse(response))
	}

	deliver(4, false)
	cc.oscoreMu.Lock()
	_, retained := cc.oscoreExchanges[string(request.Token())]
	cc.oscoreMu.Unlock()
	require.True(t, retained, "final Q-Block2 response must not retire the recovery exchange")

	deliver(2, true)
	cc.oscoreMu.Lock()
	_, retained = cc.oscoreExchanges[string(request.Token())]
	cc.oscoreMu.Unlock()
	require.True(t, retained, "recovery exchange remains available for all requested blocks")
}

func TestDuplicateOSCOREConfirmableResponseIsAcknowledged(t *testing.T) {
	const mid = 1234
	masterSecret := []byte("duplicate OSCORE response test secret")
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
	processor, err := oscore.NewProcessor(oscore.ProcessorConfig{Contexts: []*oscore.Context{clientContext}})
	require.NoError(t, err)
	observeOptions, _, err := (message.Options{}).SetObserve(nil, 0)
	require.NoError(t, err)
	outerRequest, exchange, err := clientContext.ProtectRequest(message.Message{
		Code:      codes.GET,
		Token:     message.Token{1},
		Options:   observeOptions,
		Type:      message.Confirmable,
		MessageID: 1,
	})
	require.NoError(t, err)
	_, serverExchange, err := serverContext.UnprotectRequest(outerRequest)
	require.NoError(t, err)
	notificationOptions, _, err := (message.Options{}).SetObserve(make([]byte, 4), 1)
	require.NoError(t, err)
	notification, err := serverContext.ProtectResponseWithPartialIV(message.Message{
		Code:      codes.Content,
		Token:     outerRequest.Token,
		Options:   notificationOptions,
		Type:      message.Confirmable,
		MessageID: mid,
	}, serverExchange)
	require.NoError(t, err)
	wireMessage := pool.NewMessage(context.Background())
	wireMessage.SetMessage(notification)
	datagram, err := wireMessage.MarshalWithEncoder(coder.DefaultCoder)
	require.NoError(t, err)

	session := newRecordingSession()
	defer session.Close()
	var reportedErrors []error
	cfg := DefaultConfig
	cfg.OSCORE = processor
	cfg.Errors = func(err error) { reportedErrors = append(reportedErrors, err) }
	cc := NewConnWithOpts(session, &cfg)
	cc.oscoreExchanges[string(outerRequest.Token)] = udpOSCOREExchange{
		context:  clientContext,
		exchange: exchange,
		observe:  true,
	}
	first := cc.AcquireMessage(context.Background())
	first.SetMessage(notification)
	require.False(t, cc.processIncomingOSCOREMessage(first, datagram),
		"the first protected notification must continue to normal processing")
	received := cc.receiptOf(first)
	cc.ReleaseMessage(first)

	ack := cc.AcquireMessage(context.Background())
	ack.SetCode(codes.Empty)
	ack.SetType(message.Acknowledgement)
	ack.SetMessageID(mid)
	require.NoError(t, cc.addOrderedResponseToCache(received.id, received.arrival, ack))
	cc.ReleaseMessage(ack)

	duplicate := cc.AcquireMessage(context.Background())
	duplicate.SetMessage(notification)
	localAddress := net.ParseIP("203.0.113.12").To4()
	duplicate.SetControlMessage(&coapNet.ControlMessage{Dst: localAddress, IfIndex: 6})
	require.True(t, cc.processIncomingOSCOREMessage(duplicate, datagram),
		"an exact retransmission must be handled before application delivery")
	require.Equal(t, 1, session.writtenCount())
	written := session.lastWritten()
	require.NotNil(t, written)
	require.Equal(t, codes.Empty, written.Code())
	require.Equal(t, message.Acknowledgement, written.Type())
	require.Equal(t, int32(mid), written.MessageID())
	controlMessage := written.ControlMessage()
	require.NotNil(t, controlMessage)
	require.True(t, controlMessage.Src.Equal(localAddress))
	require.Zero(t, controlMessage.IfIndex, "routing picks the interface of a reply to a routable peer")
	cc.ReleaseMessage(duplicate)

	changedOptions, _, err := (message.Options{}).SetObserve(make([]byte, 4), 2)
	require.NoError(t, err)
	changedNotification, err := serverContext.ProtectResponseWithPartialIV(message.Message{
		Code:      codes.Content,
		Token:     outerRequest.Token,
		Options:   changedOptions,
		Type:      message.Confirmable,
		MessageID: mid,
		Payload:   []byte("different PIV"),
	}, serverExchange)
	require.NoError(t, err)
	changedWireMessage := pool.NewMessage(context.Background())
	changedWireMessage.SetMessage(changedNotification)
	changedDatagram, err := changedWireMessage.MarshalWithEncoder(coder.DefaultCoder)
	require.NoError(t, err)

	conflictingResponse := cc.AcquireMessage(context.Background())
	conflictingResponse.SetMessage(changedNotification)
	require.True(t, cc.processIncomingOSCOREMessage(conflictingResponse, changedDatagram),
		"reuse of an active Message ID with a different response must not reach the application")
	require.Len(t, reportedErrors, 1)
	require.ErrorIs(t, reportedErrors[0], oscore.ErrInvalidOSCOREMessage)
	require.Equal(t, 2, session.writtenCount(), "the cached ACK must also be retransmitted")
	cc.ReleaseMessage(conflictingResponse)
	require.NoError(t, cc.Close())
}

func TestProtectedRequestCachesProtectedResponseForRetransmission(t *testing.T) {
	const mid = 2345
	masterSecret := []byte("protected response cache test secret")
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
	processor, err := oscore.NewProcessor(oscore.ProcessorConfig{
		Contexts:        []*oscore.Context{serverContext},
		PlaintextPolicy: oscore.PlaintextDisabled,
	})
	require.NoError(t, err)
	const secret = "sensitive protected response"
	var handlerCalls atomic.Int32
	callbackErrors := make(chan error, 4)
	session := newRecordingSession()
	defer session.Close()
	cfg := DefaultConfig
	cfg.OSCORE = processor
	cfg.Errors = func(err error) { callbackErrors <- err }
	cfg.Handler = func(w *responsewriter.ResponseWriter[*Conn], _ *pool.Message) {
		handlerCalls.Add(1)
		if setResponseErr := w.SetResponse(codes.Content, message.TextPlain, bytes.NewReader([]byte(secret))); setResponseErr != nil {
			callbackErrors <- setResponseErr
		}
	}
	cc := NewConnWithOpts(session, &cfg)
	defer cc.Close()

	protectedRequest, exchange, err := clientContext.ProtectRequest(message.Message{
		Code:      codes.GET,
		Token:     message.Token{0x42},
		Type:      message.Confirmable,
		MessageID: mid,
	})
	require.NoError(t, err)
	wireRequest := pool.NewMessage(context.Background())
	wireRequest.SetMessage(protectedRequest)
	datagram, err := wireRequest.MarshalWithEncoder(coder.DefaultCoder)
	require.NoError(t, err)
	require.NoError(t, cc.Process(nil, datagram))
	require.Eventually(t, func() bool { return session.writtenCount() == 1 }, time.Second, time.Millisecond)

	cachedResponse := cc.AcquireMessage(context.Background())
	ok, err := cc.getResponseFromCache(verifiedMessageID(mid), cachedResponse)
	require.NoError(t, err)
	require.True(t, ok, "the protected response should be cached")
	require.True(t, cachedResponse.HasOption(message.OSCORE), "cache must contain the protected response")
	cachedBody, err := cachedResponse.ReadBody()
	require.NoError(t, err)
	require.NotEqual(t, []byte(secret), cachedBody, "plaintext response must never enter the retransmission cache")

	firstResponse := session.lastWritten()
	require.NotNil(t, firstResponse)
	require.True(t, firstResponse.HasOption(message.OSCORE))
	firstBody, err := firstResponse.ReadBody()
	require.NoError(t, err)
	opened, err := clientContext.UnprotectResponse(message.Message{
		Code:      firstResponse.Code(),
		Token:     firstResponse.Token(),
		Options:   firstResponse.Options(),
		Payload:   firstBody,
		Type:      firstResponse.Type(),
		MessageID: firstResponse.MessageID(),
	}, exchange)
	require.NoError(t, err)
	require.Equal(t, []byte(secret), opened.Payload)

	require.NoError(t, cc.Process(nil, datagram))
	require.Eventually(t, func() bool { return session.writtenCount() == 2 }, time.Second, time.Millisecond)
	assertNoCallbackErrors(t, callbackErrors)
	require.EqualValues(t, 1, handlerCalls.Load(), "retransmitted request must not invoke the handler again")
	retransmittedResponse := session.lastWritten()
	require.NotNil(t, retransmittedResponse)
	require.True(t, retransmittedResponse.HasOption(message.OSCORE))
	retransmittedBody, err := retransmittedResponse.ReadBody()
	require.NoError(t, err)
	require.Equal(t, firstBody, retransmittedBody, "retransmission must return the original ciphertext")
	cc.ReleaseMessage(cachedResponse)
}

func TestProtectedRequestCachesEmptyAcknowledgementForRetransmission(t *testing.T) {
	const mid = 3456
	masterSecret := []byte("protected empty ACK cache test secret")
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
	processor, err := oscore.NewProcessor(oscore.ProcessorConfig{
		Contexts:        []*oscore.Context{serverContext},
		PlaintextPolicy: oscore.PlaintextDisabled,
	})
	require.NoError(t, err)

	var handlerCalls atomic.Int32
	callbackErrors := make(chan error, 4)
	session := newRecordingSession()
	defer session.Close()
	cfg := DefaultConfig
	cfg.OSCORE = processor
	cfg.Errors = func(err error) { callbackErrors <- err }
	cfg.Handler = func(_ *responsewriter.ResponseWriter[*Conn], _ *pool.Message) {
		handlerCalls.Add(1)
	}
	cc := NewConnWithOpts(session, &cfg)
	defer cc.Close()

	protectedRequest, _, err := clientContext.ProtectRequest(message.Message{
		Code:      codes.GET,
		Token:     message.Token{0x43},
		Type:      message.Confirmable,
		MessageID: mid,
	})
	require.NoError(t, err)
	wireRequest := pool.NewMessage(context.Background())
	wireRequest.SetMessage(protectedRequest)
	datagram, err := wireRequest.MarshalWithEncoder(coder.DefaultCoder)
	require.NoError(t, err)

	require.NoError(t, cc.Process(nil, datagram))
	require.Eventually(t, func() bool { return session.writtenCount() == 1 }, time.Second, time.Millisecond)
	firstAck := session.lastWritten()
	require.NotNil(t, firstAck)
	require.Equal(t, codes.Empty, firstAck.Code())
	require.Equal(t, message.Acknowledgement, firstAck.Type())

	require.NoError(t, cc.Process(nil, datagram))
	require.Eventually(t, func() bool { return session.writtenCount() == 2 }, time.Second, time.Millisecond)
	assertNoCallbackErrors(t, callbackErrors)
	retransmittedAck := session.lastWritten()
	require.NotNil(t, retransmittedAck)
	require.Equal(t, codes.Empty, retransmittedAck.Code())
	require.Equal(t, message.Acknowledgement, retransmittedAck.Type())
	require.Equal(t, int32(mid), retransmittedAck.MessageID())
	require.EqualValues(t, 1, handlerCalls.Load(), "duplicate protected request must not invoke the handler again")
}

// TestProtectedRequestAcknowledgedAfterEmptyAckEviction checks that a
// retransmitted protected CON request, whose handler sent no response, is
// acknowledged again after the response cache no longer holds its Empty ACK,
// and that the handler is not invoked again (RFC 7252 §4.5).
func TestProtectedRequestAcknowledgedAfterEmptyAckEviction(t *testing.T) {
	for _, test := range []struct {
		name string
		opts []Option
		// evict removes the Empty ACK of the request from the response cache.
		evict bool
	}{
		{name: "bounded-cache-evicts", evict: true},
		{name: "response-not-kept", opts: []Option{WithResponseMessageCache(discardingResponseCache{})}},
	} {
		t.Run(test.name, func(t *testing.T) {
			testProtectedRequestAcknowledgedAfterEmptyAckEviction(t, test.opts, test.evict)
		})
	}
}

func testProtectedRequestAcknowledgedAfterEmptyAckEviction(t *testing.T, opts []Option, evict bool) {
	const mid = 3457
	masterSecret := []byte("protected empty ACK eviction test secret")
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
	processor, err := oscore.NewProcessor(oscore.ProcessorConfig{
		Contexts:        []*oscore.Context{serverContext},
		PlaintextPolicy: oscore.PlaintextDisabled,
	})
	require.NoError(t, err)

	var handlerCalls atomic.Int32
	callbackErrors := make(chan error, 4)
	session := newRecordingSession()
	defer session.Close()
	cfg := DefaultConfig
	cfg.OSCORE = processor
	cfg.Errors = func(err error) { callbackErrors <- err }
	cfg.ResponseMessageCacheMaxEntries = 1
	cfg.Handler = func(_ *responsewriter.ResponseWriter[*Conn], _ *pool.Message) {
		handlerCalls.Add(1)
	}
	cc := NewConnWithOpts(session, &cfg, opts...)
	defer cc.Close()

	protectedRequest, _, err := clientContext.ProtectRequest(message.Message{
		Code:      codes.GET,
		Token:     message.Token{0x44},
		Type:      message.Confirmable,
		MessageID: mid,
	})
	require.NoError(t, err)
	wireRequest := pool.NewMessage(context.Background())
	wireRequest.SetMessage(protectedRequest)
	datagram, err := wireRequest.MarshalWithEncoder(coder.DefaultCoder)
	require.NoError(t, err)

	require.NoError(t, cc.Process(nil, datagram))
	require.Eventually(t, func() bool { return session.writtenCount() == 1 }, time.Second, time.Millisecond)
	firstAck := session.lastWritten()
	require.NotNil(t, firstAck)
	require.Equal(t, codes.Empty, firstAck.Code())
	require.Equal(t, message.Acknowledgement, firstAck.Type())

	if evict {
		// Another response evicts the Empty ACK from the cache of one entry.
		other := cc.AcquireMessage(context.Background())
		other.SetCode(codes.Changed)
		other.SetType(message.Acknowledgement)
		other.SetMessageID(7)
		require.NoError(t, cc.addResponseToCache(7, other))
		cc.ReleaseMessage(other)
	}
	hit, err := cc.getResponseFromCache(verifiedMessageID(mid), pool.NewMessage(context.Background()))
	require.NoError(t, err)
	require.False(t, hit, "the Empty ACK is still cached")

	require.NoError(t, cc.Process(nil, datagram))
	require.Eventually(t, func() bool { return session.writtenCount() == 2 }, time.Second, time.Millisecond)
	assertNoCallbackErrors(t, callbackErrors)
	retransmittedAck := session.lastWritten()
	require.NotNil(t, retransmittedAck)
	require.Equal(t, codes.Empty, retransmittedAck.Code())
	require.Equal(t, message.Acknowledgement, retransmittedAck.Type())
	require.Equal(t, int32(mid), retransmittedAck.MessageID())
	require.Empty(t, retransmittedAck.Token())
	require.Empty(t, retransmittedAck.Options())
	require.EqualValues(t, 1, handlerCalls.Load(), "duplicate protected request must not invoke the handler again")
}

func TestOSCOREEmptyControlMessagesWithTokenlessExchange(t *testing.T) {
	for _, test := range []struct {
		name  string
		token message.Token
	}{
		{name: "zero-length token"},
		{name: "non-empty token", token: message.Token{0x42}},
	} {
		t.Run(test.name, func(t *testing.T) {
			serverContext, cc, session := newOSCOREControlMessageTestConn(t)
			const mid = 0x1234
			request := cc.AcquireMessage(context.Background())
			request.SetCode(codes.GET)
			request.SetType(message.Confirmable)
			request.SetMessageID(mid)
			request.SetToken(test.token)

			wireRequest, finish, err := cc.protectRequestMessage(request)
			require.NoError(t, err)
			protectedRequest, err := udpPoolMessageToOSCOREMessage(wireRequest)
			require.NoError(t, err)
			finish(true)

			_, serverExchange, err := serverContext.UnprotectRequest(protectedRequest)
			require.NoError(t, err)
			token := append(message.Token(nil), test.token...)
			var ackHandlerCalled atomic.Int32
			cc.midHandlerContainer.Store(mid, &midElement{
				handler: func(_ *responsewriter.ResponseWriter[*Conn], response *pool.Message) {
					require.Equal(t, codes.Empty, response.Code())
					require.Equal(t, message.Acknowledgement, response.Type())
					require.Equal(t, int32(mid), response.MessageID())
					ackHandlerCalled.Add(1)
				},
			})

			ack := cc.AcquireMessage(context.Background())
			ack.SetCode(codes.Empty)
			ack.SetType(message.Acknowledgement)
			ack.SetMessageID(mid)
			ack.SetToken(nil)
			ackDatagram, err := ack.MarshalWithEncoder(coder.DefaultCoder)
			require.NoError(t, err)
			require.False(t, cc.processIncomingOSCOREMessage(ack, ackDatagram),
				"valid Empty ACK must continue through normal CoAP processing")
			handled := cc.handleSpecialMessages(ack)
			require.False(t, handled,
				"Empty ACK must be matched by Message ID in the transport layer")
			require.True(t, ack.MatchedByMessageID(),
				"the matched state must be recorded on the ACK message")
			cc.ReleaseMessage(ack)
			require.EqualValues(t, 1, ackHandlerCalled.Load())
			require.True(t, cc.requiresOSCOREResponse(token),
				"Empty ACK must not remove the pending OSCORE response requirement")
			require.Contains(t, cc.oscoreExchanges, oscore.ExchangeTrackerKey(token))

			protectedResponse, err := serverContext.ProtectResponse(message.Message{
				Code:      codes.Content,
				Token:     token,
				Type:      message.Confirmable,
				MessageID: mid + 1,
				Payload:   []byte("separate response"),
			}, serverExchange)
			require.NoError(t, err)
			response := cc.AcquireMessage(context.Background())
			response.SetMessage(protectedResponse)
			responseDatagram, err := response.MarshalWithEncoder(coder.DefaultCoder)
			require.NoError(t, err)
			require.False(t, cc.processIncomingOSCOREMessage(response, responseDatagram),
				"protected separate response must continue through normal response delivery")
			body, err := response.ReadBody()
			require.NoError(t, err)
			require.Equal(t, codes.Content, response.Code())
			require.Equal(t, []byte("separate response"), body)
			require.True(t, isOSCOREResponseAlreadyProcessed(response))

			var delivered atomic.Int32
			handler := func(_ *responsewriter.ResponseWriter[*Conn], received *pool.Message) {
				require.Equal(t, codes.Content, received.Code())
				delivered.Add(1)
			}
			var cleanup func(bool)
			if len(token) == 0 {
				cleanup, err = cc.tokenlessHandler.Register(handler)
				require.NoError(t, err)
			} else {
				cc.tokenHandlerContainer.Store(string(token), handler)
			}
			responseWriterMessage := cc.AcquireMessage(context.Background())
			cc.handleResponse(responsewriter.New(responseWriterMessage, cc), response)
			cc.ReleaseMessage(responseWriterMessage)
			if cleanup != nil {
				cleanup(true)
			}
			require.EqualValues(t, 1, delivered.Load())
			require.Equal(t, 0, session.writtenCount(),
				"separate response ACK behavior is independent of request control ACK handling")
			cc.ReleaseMessage(response)
			cc.ReleaseMessage(request)
		})
	}
}

func TestOSCOREEmptyResetUsesNormalControlMessagePath(t *testing.T) {
	_, cc, _ := newOSCOREControlMessageTestConn(t)
	const mid = 0x4321
	request := cc.AcquireMessage(context.Background())
	request.SetCode(codes.GET)
	request.SetType(message.Confirmable)
	request.SetMessageID(mid)
	_, finish, err := cc.protectRequestMessage(request)
	require.NoError(t, err)
	finish(true)

	var rstHandlerCalled atomic.Int32
	cc.midHandlerContainer.Store(mid, &midElement{
		handler: func(_ *responsewriter.ResponseWriter[*Conn], response *pool.Message) {
			require.Equal(t, codes.Empty, response.Code())
			require.Equal(t, message.Reset, response.Type())
			rstHandlerCalled.Add(1)
		},
	})
	reset := cc.AcquireMessage(context.Background())
	reset.SetCode(codes.Empty)
	reset.SetType(message.Reset)
	reset.SetMessageID(mid)
	datagram, err := reset.MarshalWithEncoder(coder.DefaultCoder)
	require.NoError(t, err)
	require.False(t, cc.processIncomingOSCOREMessage(reset, datagram))
	handled := cc.handleSpecialMessages(reset)
	require.False(t, handled)
	require.True(t, reset.MatchedByMessageID(),
		"the matched state must travel with the RST message into the receive queue")
	require.EqualValues(t, 1, rstHandlerCalled.Load())
	cc.ReleaseMessage(reset)
	cc.ReleaseMessage(request)
}

func TestOSCORERejectsMalformedEmptyControlAndUnexpectedPlaintextResponse(t *testing.T) {
	_, cc, session := newOSCOREControlMessageTestConn(t)
	var reported []error
	cc.errors = func(err error) { reported = append(reported, err) }
	// An ACK with code 0.00 and a token is not Empty (RFC 7252 §4.1): it is
	// silently ignored before OSCORE processing (RFC 7252 §4.2).
	malformedACK := cc.AcquireMessage(context.Background())
	malformedACK.SetCode(codes.Empty)
	malformedACK.SetType(message.Acknowledgement)
	malformedACK.SetMessageID(1)
	malformedACK.SetToken(message.Token{1})
	malformedDatagram, err := malformedACK.MarshalWithEncoder(coder.DefaultCoder)
	require.NoError(t, err)
	cc.ReleaseMessage(malformedACK)
	require.NoError(t, cc.Process(nil, malformedDatagram))
	require.Empty(t, reported)
	require.Zero(t, session.writtenCount())

	request := cc.AcquireMessage(context.Background())
	request.SetCode(codes.GET)
	request.SetType(message.Confirmable)
	request.SetMessageID(2)
	request.SetToken(message.Token{2})
	wireRequest, finish, err := cc.protectRequestMessage(request)
	require.NoError(t, err)
	finish(true)
	cc.ReleaseMessage(wireRequest)
	unprotectedResponse := cc.AcquireMessage(context.Background())
	unprotectedResponse.SetCode(codes.Content)
	unprotectedResponse.SetType(message.Acknowledgement)
	unprotectedResponse.SetMessageID(2)
	unprotectedResponse.SetToken(message.Token{2})
	responseDatagram, err := unprotectedResponse.MarshalWithEncoder(coder.DefaultCoder)
	require.NoError(t, err)
	require.True(t, cc.processIncomingOSCOREMessage(unprotectedResponse, responseDatagram))
	require.ErrorIs(t, reported[len(reported)-1], oscore.ErrOSCORERequired)
	cc.ReleaseMessage(request)
}

func TestUnauthenticatedOSCOREProcessingErrorDoesNotReserveMID(t *testing.T) {
	const mid = 0x4325
	masterSecret := []byte("unauthenticated OSCORE error MID reuse")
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
	processor, err := oscore.NewProcessor(oscore.ProcessorConfig{Contexts: []*oscore.Context{serverContext}})
	require.NoError(t, err)
	protected, _, err := clientContext.ProtectRequest(message.Message{
		Code: codes.GET, Token: message.Token{0x47},
		Type: message.Confirmable, MessageID: mid,
	})
	require.NoError(t, err)
	corrupted := protected
	corrupted.Payload = append([]byte(nil), protected.Payload...)
	corrupted.Payload[len(corrupted.Payload)-1] ^= 0xff
	marshalRequest := func(request message.Message) []byte {
		t.Helper()
		wire := pool.NewMessage(context.Background())
		wire.SetMessage(request)
		datagram, marshalErr := wire.MarshalWithEncoder(coder.DefaultCoder)
		require.NoError(t, marshalErr)
		return datagram
	}

	session := newRecordingSession()
	defer session.Close()
	cfg := DefaultConfig
	cfg.OSCORE = processor
	cfg.OSCOREErrorResponses = true
	cc := NewConnWithOpts(session, &cfg)
	defer cc.Close()

	badReq := cc.AcquireMessage(context.Background())
	badReq.SetMessage(corrupted)
	handled, err := cc.processIncomingOSCORERequest(badReq, marshalRequest(corrupted))
	cc.ReleaseMessage(badReq)
	require.NoError(t, err)
	require.True(t, handled, "malformed protected request should receive an error response")
	require.Equal(t, 1, session.writtenCount())

	validReq := cc.AcquireMessage(context.Background())
	validReq.SetMessage(protected)
	handled, err = cc.processIncomingOSCORERequest(validReq, marshalRequest(protected))
	cc.ReleaseMessage(validReq)
	require.NoError(t, err)
	require.False(t, handled, "valid request reusing an unauthenticated MID must be processed")
}

func TestOSCOREProcessingErrorResponseUsesRequestControlMessage(t *testing.T) {
	cc, session := newTestConnWithSession(t)
	cc.oscoreErrorResponses = true

	request := cc.AcquireMessage(context.Background())
	defer cc.ReleaseMessage(request)
	request.SetCode(codes.GET)
	request.SetType(message.Confirmable)
	request.SetMessageID(42)
	request.ResetOptionsTo(message.Options{{ID: message.OSCORE}})
	requestControl := &coapNet.ControlMessage{
		Dst:     net.ParseIP("203.0.113.42").To4(),
		IfIndex: 7,
	}
	request.SetControlMessage(requestControl)

	responded, err := cc.respondToOSCOREProcessingError(request, receipt{id: verifiedMessageID(request.MessageID())}, oscore.ErrNoSecurityContext)
	require.NoError(t, err)
	require.True(t, responded)

	response := session.lastWritten()
	require.NotNil(t, response)
	require.Equal(t, codes.Unauthorized, response.Code())
	responseControl := response.ControlMessage()
	require.NotNil(t, responseControl)
	require.True(t, responseControl.Src.Equal(requestControl.Dst))
	require.Zero(t, responseControl.IfIndex, "routing picks the interface of a reply to a routable peer")
}

// TestOSCORERepliesToLinkLocalPeerUseThePinnedInterface checks that the conn of a link-local peer is
// pinned by the first datagram it processes, before any handler runs, and that the replies OSCORE
// builds from a single later datagram, which may be forged on another link, leave through that pin.
func TestOSCORERepliesToLinkLocalPeerUseThePinnedInterface(t *testing.T) {
	cc, session := newTestConnWithSession(t)
	session.raddr = &net.UDPAddr{IP: net.IPv4(169, 254, 10, 20).To4(), Port: 5683}
	cc.oscoreErrorResponses = true
	local := net.IPv4(169, 254, 1, 1).To4()

	// An empty ACK for an unknown message ID reaches no handler.
	require.NoError(t, cc.ProcessNonBlocking(&coapNet.ControlMessage{Dst: local, IfIndex: 2}, []byte{0x60, 0x00, 0x12, 0x34}))
	require.Equal(t, int64(2), cc.interfaceIndex.Load())
	forged := &coapNet.ControlMessage{Dst: local, IfIndex: 3}
	requireLastWrittenOn := func(msg string) {
		t.Helper()
		written := session.lastWritten()
		require.NotNil(t, written, msg)
		require.Equal(t, 2, written.ControlMessage().GetIfIndex(), msg)
	}

	request := cc.AcquireMessage(context.Background())
	defer cc.ReleaseMessage(request)
	request.SetCode(codes.GET)
	request.SetType(message.Confirmable)
	request.SetMessageID(42)
	request.ResetOptionsTo(message.Options{{ID: message.OSCORE}})
	request.SetControlMessage(forged)
	responded, err := cc.respondToOSCOREProcessingError(request, receipt{id: verifiedMessageID(request.MessageID())}, oscore.ErrNoSecurityContext)
	require.NoError(t, err)
	require.True(t, responded)
	requireLastWrittenOn("processing-error response")

	ack := cc.AcquireMessage(context.Background())
	ack.SetCode(codes.Empty)
	ack.SetType(message.Acknowledgement)
	ack.SetMessageID(43)
	require.NoError(t, cc.addResponseToCache(verifiedResponseID(43), ack))
	cc.ReleaseMessage(ack)
	request.SetMessageID(43)
	require.NoError(t, cc.retransmitCachedOSCOREAcknowledgment(request, true))
	requireLastWrittenOn("cached acknowledgement")

	response := cc.AcquireMessage(context.Background())
	response.SetCode(codes.Changed)
	response.SetType(message.Acknowledgement)
	response.SetMessageID(44)
	received := &udpOSCOREMessage{mid: 44, arrival: 1, replied: true, cached: true}
	cc.oscoreRequests.add(received)
	cc.oscoreRequests.keep(received, time.Now())
	require.NoError(t, cc.addOrderedResponseToCache(verifiedMessageID(44), 1, response))
	cc.ReleaseMessage(response)
	request.SetMessageID(44)
	require.NoError(t, cc.retransmitOSCOREResponse(request, *received))
	requireLastWrittenOn("cached response")
	require.Equal(t, codes.Changed, session.lastWritten().Code())
}

func TestInternalOSCOREReplayStoreFailureIsDropped(t *testing.T) {
	const masterSecret = "UDP internal replay store failure"
	clientContext, err := oscore.NewContext(oscore.ContextConfig{
		UnsafeVolatileSenderSequence: true,
		AcceptReplayStateLoss:        true,
		MasterSecret:                 []byte(masterSecret),
		SenderID:                     []byte("client"),
		RecipientID:                  []byte("server"),
	})
	require.NoError(t, err)
	storeErr := errors.New("replay storage unavailable")
	serverContext, err := oscore.NewContext(oscore.ContextConfig{
		UnsafeVolatileSenderSequence: true,
		MasterSecret:                 []byte(masterSecret),
		SenderID:                     []byte("server"),
		RecipientID:                  []byte("client"),
		ReplayWindowStore:            failingOSCOREReplayStore{saveErr: storeErr},
	})
	require.NoError(t, err)
	processor, err := oscore.NewProcessor(oscore.ProcessorConfig{Contexts: []*oscore.Context{serverContext}})
	require.NoError(t, err)

	reported := make(chan error, 1)
	cfg := DefaultConfig
	cfg.OSCORE = processor
	cfg.OSCOREErrorResponses = true
	cfg.Errors = func(err error) { reported <- err }
	session := newRecordingSession()
	defer session.Close()
	cc := NewConnWithOpts(session, &cfg)
	defer cc.Close()

	protected, _, err := clientContext.ProtectRequest(message.Message{
		Code: codes.GET, Type: message.Confirmable, MessageID: 0x1234,
		Token: message.Token{0x42},
	})
	require.NoError(t, err)
	request := cc.AcquireMessage(context.Background())
	request.SetMessage(protected)
	datagram, err := request.MarshalWithEncoder(coder.DefaultCoder)
	require.NoError(t, err)

	require.True(t, cc.processIncomingOSCORERequestMessage(request, datagram))
	require.Zero(t, session.writtenCount(), "internal replay-store fault must not receive an OSCORE error response")
	select {
	case reportedErr := <-reported:
		require.ErrorIs(t, reportedErr, oscore.ErrInternalProcessing)
		require.ErrorIs(t, reportedErr, storeErr)
	case <-time.After(time.Second):
		require.FailNow(t, "internal replay-store fault was not reported")
	}
}

func newOSCOREControlMessageTestConn(t *testing.T) (*oscore.Context, *Conn, *recordingSession) {
	t.Helper()
	const secret = "OSCORE Empty ACK regression test"
	clientContext, err := oscore.NewContext(oscore.ContextConfig{
		UnsafeVolatileSenderSequence: true,
		AcceptReplayStateLoss:        true,
		MasterSecret:                 []byte(secret),
		SenderID:                     []byte("client"),
		RecipientID:                  []byte("server"),
	})
	require.NoError(t, err)
	serverContext, err := oscore.NewContext(oscore.ContextConfig{
		UnsafeVolatileSenderSequence: true,
		AcceptReplayStateLoss:        true,
		MasterSecret:                 []byte(secret),
		SenderID:                     []byte("server"),
		RecipientID:                  []byte("client"),
	})
	require.NoError(t, err)
	processor, err := oscore.NewProcessor(oscore.ProcessorConfig{Contexts: []*oscore.Context{clientContext}})
	require.NoError(t, err)
	session := newRecordingSession()
	cfg := DefaultConfig
	cfg.OSCORE = processor
	cfg.Errors = func(error) {}
	cc := NewConnWithOpts(session, &cfg)
	t.Cleanup(func() {
		_ = cc.Close()
	})
	return serverContext, cc, session
}

func assertNoCallbackErrors(t *testing.T, callbackErrors <-chan error) {
	t.Helper()
	for {
		select {
		case err := <-callbackErrors:
			t.Errorf("connection callback failed: %v", err)
		default:
			return
		}
	}
}

// TestUnprotectedResponseKeepsMatchedByMessageID checks that replacing an
// OSCORE response by its plaintext keeps what the transport recorded on
// receipt, so that a piggybacked response stays matched to its request.
func TestUnprotectedResponseKeepsMatchedByMessageID(t *testing.T) {
	resp := pool.NewMessage(context.Background())
	resp.SetType(message.Acknowledgement)
	resp.SetCode(codes.Changed)
	resp.SetMatchedByMessageID(true)
	resp.SetAnswersRegistration(true)
	cm := &coapNet.ControlMessage{IfIndex: 3}
	resp.SetControlMessage(cm)

	setMessagePreservingControlMessage(resp, message.Message{
		Code:      codes.Content,
		Type:      message.Acknowledgement,
		MessageID: resp.MessageID(),
	})

	require.Equal(t, codes.Content, resp.Code())
	require.True(t, resp.MatchedByMessageID())
	require.True(t, resp.AnswersRegistration())
	require.Same(t, cm, resp.ControlMessage())
}

func TestOSCOREObservationNotificationCarriesObserverIdentity(t *testing.T) {
	securityContext, err := oscore.NewContext(oscore.ContextConfig{
		UnsafeVolatileSenderSequence: true,
		AcceptReplayStateLoss:        true,
		MasterSecret:                 []byte("observation notification identity"),
		SenderID:                     []byte("server"),
		RecipientID:                  []byte("client"),
	})
	require.NoError(t, err)
	processor, err := oscore.NewProcessor(oscore.ProcessorConfig{Contexts: []*oscore.Context{securityContext}})
	require.NoError(t, err)
	cfg := DefaultConfig
	cfg.OSCORE = processor
	cc := NewConnWithOpts(newRecordingSession(), &cfg)
	defer cc.Close()
	const token = "\x7a"
	cc.oscoreObservations[token] = udpOSCORERequestContext{context: securityContext}

	notification := func(tok string, code codes.Code, observe bool) *pool.Message {
		msg := cc.AcquireMessage(context.Background())
		t.Cleanup(func() { cc.ReleaseMessage(msg) })
		msg.SetCode(code)
		msg.SetToken(message.Token(tok))
		if observe {
			msg.SetObserve(2)
		}
		return msg
	}

	// A notification, and a response without Observe that ends the
	// observation, get the identity of the observer.
	for _, msg := range []*pool.Message{notification(token, codes.Content, true), notification(token, codes.NotFound, false)} {
		ctx := msg.Context()
		restore := cc.withObservationRequestInfo(msg)
		info, ok := oscore.RequestInfoFromContext(msg.Context())
		require.True(t, ok)
		require.True(t, info.Protected)
		require.Equal(t, []byte("client"), info.RecipientID)
		restore()
		require.Equal(t, ctx, msg.Context())
	}

	for name, msg := range map[string]*pool.Message{
		"no observation": notification("\x7b", codes.Content, true),
		"request":        notification(token, codes.FETCH, true),
		"request info set": func() *pool.Message {
			m := notification(token, codes.Content, true)
			m.SetContext(oscore.ContextWithRequestInfo(m.Context(), oscore.RequestInfo{}))
			return m
		}(),
	} {
		t.Run(name, func(t *testing.T) {
			ctx := msg.Context()
			cc.withObservationRequestInfo(msg)()
			require.Equal(t, ctx, msg.Context())
			info, _ := oscore.RequestInfoFromContext(msg.Context())
			require.False(t, info.Protected)
		})
	}
}

// A retransmitted protected confirmable response is acknowledged again also
// after the bounded response cache evicted its Empty ACK.
func TestDuplicateOSCOREConfirmableResponseAcknowledgedAfterEviction(t *testing.T) {
	const mid = 1234
	masterSecret := []byte("duplicate OSCORE response test secret")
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
	processor, err := oscore.NewProcessor(oscore.ProcessorConfig{Contexts: []*oscore.Context{clientContext}})
	require.NoError(t, err)
	observeOptions, _, err := (message.Options{}).SetObserve(nil, 0)
	require.NoError(t, err)
	outerRequest, exchange, err := clientContext.ProtectRequest(message.Message{
		Code:      codes.GET,
		Token:     message.Token{1},
		Options:   observeOptions,
		Type:      message.Confirmable,
		MessageID: 1,
	})
	require.NoError(t, err)
	_, serverExchange, err := serverContext.UnprotectRequest(outerRequest)
	require.NoError(t, err)
	notificationOptions, _, err := (message.Options{}).SetObserve(make([]byte, 4), 1)
	require.NoError(t, err)
	notification, err := serverContext.ProtectResponseWithPartialIV(message.Message{
		Code:      codes.Content,
		Token:     outerRequest.Token,
		Options:   notificationOptions,
		Type:      message.Confirmable,
		MessageID: mid,
	}, serverExchange)
	require.NoError(t, err)
	wireMessage := pool.NewMessage(context.Background())
	wireMessage.SetMessage(notification)
	datagram, err := wireMessage.MarshalWithEncoder(coder.DefaultCoder)
	require.NoError(t, err)

	session := newRecordingSession()
	defer session.Close()
	cfg := DefaultConfig
	cfg.OSCORE = processor
	cfg.Errors = func(error) {}
	cfg.ResponseMessageCacheMaxEntries = 1
	cc := NewConnWithOpts(session, &cfg)
	cc.oscoreExchanges[string(outerRequest.Token)] = udpOSCOREExchange{
		context:  clientContext,
		exchange: exchange,
		observe:  true,
	}
	first := cc.AcquireMessage(context.Background())
	first.SetMessage(notification)
	require.False(t, cc.processIncomingOSCOREMessage(first, datagram))
	received := cc.receiptOf(first)
	require.Equal(t, verifiedResponseID(mid), received.id)
	cc.ReleaseMessage(first)
	ack := cc.AcquireMessage(context.Background())
	ack.SetCode(codes.Empty)
	ack.SetType(message.Acknowledgement)
	ack.SetMessageID(mid)
	require.NoError(t, cc.addOrderedResponseToCache(received.id, received.arrival, ack))
	cc.ReleaseMessage(ack)
	// Another response evicts the Empty ACK from the cache of one entry.
	cachePiggybackedResponse(t, cc, 7)
	hit, err := cc.getResponseFromCache(received.id, pool.NewMessage(context.Background()))
	require.NoError(t, err)
	require.False(t, hit, "the Empty ACK was not evicted")

	duplicate := cc.AcquireMessage(context.Background())
	duplicate.SetMessage(notification)
	localAddress := net.ParseIP("203.0.113.12").To4()
	duplicate.SetControlMessage(&coapNet.ControlMessage{Dst: localAddress, IfIndex: 6})
	require.True(t, cc.processIncomingOSCOREMessage(duplicate, datagram))
	cc.ReleaseMessage(duplicate)
	require.Equal(t, 1, session.writtenCount())
	written := session.lastWritten()
	require.Equal(t, codes.Empty, written.Code())
	require.Equal(t, message.Acknowledgement, written.Type())
	require.Equal(t, int32(mid), written.MessageID())
	require.Empty(t, written.Token())
	controlMessage := written.ControlMessage()
	require.NotNil(t, controlMessage)
	require.True(t, controlMessage.Src.Equal(localAddress))
	require.Zero(t, controlMessage.IfIndex, "routing picks the interface of a reply to a routable peer")
	require.NoError(t, cc.Close())
}

// A protected CON response that has the Message ID of a plaintext request whose
// response is cached, or was evicted from the cache, is processed as any other
// one: it matches no observation, so it is rejected.
func TestOSCOREConfirmableResponseReusingRequestMessageIDIsProcessed(t *testing.T) {
	for _, variant := range []reusedMIDCache{reusedMIDCached, reusedMIDEvicted, reusedMIDCustomCache, reusedMIDNone} {
		t.Run(string(variant), func(t *testing.T) {
			testOSCOREConfirmableResponseReusingRequestMessageID(t, variant)
		})
	}
}

// reusedMIDCache is how the response to the request with the same Message ID is
// kept.
type reusedMIDCache string

const (
	reusedMIDCached      reusedMIDCache = "cached"
	reusedMIDEvicted     reusedMIDCache = "evicted"
	reusedMIDCustomCache reusedMIDCache = "custom"
	// reusedMIDNone: no request had the Message ID.
	reusedMIDNone reusedMIDCache = "none"
)

func testOSCOREConfirmableResponseReusingRequestMessageID(t *testing.T, variant reusedMIDCache) {
	const mid = 1234
	masterSecret := []byte("duplicate OSCORE response test secret")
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
	processor, err := oscore.NewProcessor(oscore.ProcessorConfig{Contexts: []*oscore.Context{clientContext}})
	require.NoError(t, err)
	observeOptions, _, err := (message.Options{}).SetObserve(nil, 0)
	require.NoError(t, err)
	outerRequest, exchange, err := clientContext.ProtectRequest(message.Message{
		Code:      codes.GET,
		Token:     message.Token{1},
		Options:   observeOptions,
		Type:      message.Confirmable,
		MessageID: 1,
	})
	require.NoError(t, err)
	_, serverExchange, err := serverContext.UnprotectRequest(outerRequest)
	require.NoError(t, err)
	notificationOptions, _, err := (message.Options{}).SetObserve(make([]byte, 4), 1)
	require.NoError(t, err)
	notification, err := serverContext.ProtectResponseWithPartialIV(message.Message{
		Code:      codes.Content,
		Token:     outerRequest.Token,
		Options:   notificationOptions,
		Type:      message.Confirmable,
		MessageID: mid,
	}, serverExchange)
	require.NoError(t, err)
	wireMessage := pool.NewMessage(context.Background())
	wireMessage.SetMessage(notification)
	datagram, err := wireMessage.MarshalWithEncoder(coder.DefaultCoder)
	require.NoError(t, err)

	session := newRecordingSession()
	defer session.Close()
	completed := make(chan struct{}, 1)
	cfg := DefaultConfig
	cfg.OSCORE = processor
	cfg.Errors = func(error) {}
	cfg.ProcessReceivedMessage = func(req *pool.Message, cc *Conn, handler config.HandlerFunc[*Conn]) {
		cc.ProcessReceivedMessageWithHandler(req, handler)
		completed <- struct{}{}
	}
	var opts []Option
	switch variant {
	case reusedMIDEvicted:
		cfg.ResponseMessageCacheMaxEntries = 1
	case reusedMIDCustomCache:
		opts = append(opts, WithResponseMessageCache(newMapResponseCache()))
	}
	cc := NewConnWithOpts(session, &cfg, opts...)
	defer func() { require.NoError(t, cc.Close()) }()
	cc.oscoreExchanges[string(outerRequest.Token)] = udpOSCOREExchange{
		context:  clientContext,
		exchange: exchange,
		observe:  true,
	}
	if variant != reusedMIDNone {
		cachePiggybackedResponse(t, cc, mid)
	}
	if variant == reusedMIDEvicted {
		cachePiggybackedResponse(t, cc, mid+1)
		require.Equal(t, responseEvicted, cc.responseStateOf(mid, time.Now()))
	}
	processAndWait(t, cc, completed, datagram)
	require.Equal(t, 1, session.writtenCount())
	rejection := session.lastWritten()
	require.Equal(t, message.Reset, rejection.Type())
	require.Equal(t, codes.Empty, rejection.Code())
	require.Equal(t, int32(mid), rejection.MessageID())
	// Its retransmission gets the Reset again, also when a plaintext message
	// with its Message ID was acknowledged.
	requireResetAgain := func(count int) {
		require.NoError(t, cc.Process(nil, datagram))
		require.Equal(t, count, session.writtenCount())
		again := session.lastWritten()
		require.Equal(t, message.Reset, again.Type())
		require.Equal(t, codes.Empty, again.Code())
		require.Equal(t, int32(mid), again.MessageID())
	}
	requireResetAgain(2)
	ack := cc.AcquireMessage(context.Background())
	defer cc.ReleaseMessage(ack)
	setEmptyAcknowledgementMessage(ack, mid)
	require.NoError(t, cc.addResponseToCache(mid, ack))
	requireResetAgain(3)
}

// unknownInnerCriticalOptions are critical options that no layer knows. OSCORE
// treats unknown options as Class E, so they travel encrypted.
var unknownInnerCriticalOptions = []message.OptionID{65001, 65003, 65005}

type badOptionTestConn struct {
	client         *oscore.Context
	cc             *Conn
	session        *recordingSession
	handlerCalls   *atomic.Int32
	callbackErrors chan error
}

func newBadOptionTestConn(t *testing.T, plaintextPolicy oscore.PlaintextPolicy, opts ...Option) badOptionTestConn {
	t.Helper()
	masterSecret := []byte("protected bad option response test")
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
	processor, err := oscore.NewProcessor(oscore.ProcessorConfig{
		Contexts:        []*oscore.Context{serverContext},
		PlaintextPolicy: plaintextPolicy,
	})
	require.NoError(t, err)
	tc := badOptionTestConn{
		client:         clientContext,
		session:        newRecordingSession(),
		handlerCalls:   new(atomic.Int32),
		callbackErrors: make(chan error, 8),
	}
	cfg := DefaultConfig
	cfg.OSCORE = processor
	cfg.Errors = func(err error) { tc.callbackErrors <- err }
	cfg.Handler = func(*responsewriter.ResponseWriter[*Conn], *pool.Message) {
		tc.handlerCalls.Add(1)
	}
	tc.cc = NewConnWithOpts(tc.session, &cfg, opts...)
	t.Cleanup(func() {
		_ = tc.cc.Close()
		tc.session.Close()
	})
	return tc
}

func unknownCriticalOptions(t *testing.T, observe *uint32) message.Options {
	t.Helper()
	options := make(message.Options, 0, len(unknownInnerCriticalOptions)+1)
	if observe != nil {
		var err error
		options, _, err = options.SetObserve(make([]byte, 4), *observe)
		require.NoError(t, err)
	}
	for _, id := range unknownInnerCriticalOptions {
		options = append(options, message.Option{ID: id, Value: []byte{1}})
	}
	return options
}

func (tc badOptionTestConn) protectedDatagram(t *testing.T, request message.Message) ([]byte, oscore.Exchange) {
	t.Helper()
	protectedRequest, exchange, err := tc.client.ProtectRequest(request)
	require.NoError(t, err)
	for _, id := range unknownInnerCriticalOptions {
		require.False(t, protectedRequest.Options.HasOption(id), "option %d must be an inner option", id)
	}
	wireRequest := pool.NewMessage(context.Background())
	wireRequest.SetMessage(protectedRequest)
	datagram, err := wireRequest.MarshalWithEncoder(coder.DefaultCoder)
	require.NoError(t, err)
	return datagram, exchange
}

// requireProtectedBadOption checks that response is a protected 4.02 that
// tells nothing about the inner options, and returns its wire form.
func (tc badOptionTestConn) requireProtectedBadOption(t *testing.T, response *pool.Message, exchange oscore.Exchange) []byte {
	t.Helper()
	require.NotNil(t, response)
	require.True(t, response.HasOption(message.OSCORE), "the Bad Option reply must be protected")
	responseWire, err := response.MarshalWithEncoder(coder.DefaultCoder)
	require.NoError(t, err)
	require.NotContains(t, string(responseWire), "unknown critical option")
	for _, id := range unknownInnerCriticalOptions {
		require.False(t, response.HasOption(id))
		require.NotContains(t, string(responseWire), strconv.Itoa(int(id)))
	}
	outer, err := udpPoolMessageToOSCOREMessage(response)
	require.NoError(t, err)
	plaintext, err := tc.client.UnprotectResponse(outer, exchange)
	require.NoError(t, err)
	require.Equal(t, codes.BadOption, plaintext.Code)
	require.Empty(t, plaintext.Payload)
	return responseWire
}

func TestOSCORERequestWithUnknownInnerCriticalOptionGetsProtectedBadOption(t *testing.T) {
	const mid = 0x4325
	tc := newBadOptionTestConn(t, oscore.PlaintextDisabled)
	datagram, exchange := tc.protectedDatagram(t, message.Message{
		Code:      codes.GET,
		Token:     message.Token{0x47},
		Type:      message.Confirmable,
		MessageID: mid,
		Options:   unknownCriticalOptions(t, nil),
	})

	require.NoError(t, tc.cc.Process(nil, datagram))
	require.Equal(t, 1, tc.session.writtenCount())
	response := tc.session.lastWritten()
	responseWire := tc.requireProtectedBadOption(t, response, exchange)
	require.Equal(t, message.Acknowledgement, response.Type())
	require.Equal(t, int32(mid), response.MessageID())
	require.Equal(t, message.Token{0x47}, response.Token())
	// Without Observe, the reply uses the request's nonce and has no inner
	// options and no payload, so it is no larger than the request.
	require.LessOrEqual(t, len(responseWire), len(datagram))

	// A retransmission of the request gets the same protected reply.
	require.NoError(t, tc.cc.Process(nil, datagram))
	require.Equal(t, 2, tc.session.writtenCount())
	retransmittedWire, err := tc.session.lastWritten().MarshalWithEncoder(coder.DefaultCoder)
	require.NoError(t, err)
	require.Equal(t, responseWire, retransmittedWire)
	require.Zero(t, tc.handlerCalls.Load())
	assertNoCallbackErrors(t, tc.callbackErrors)
}

func TestOSCORENonConfirmableRequestWithUnknownInnerCriticalOptionIsDropped(t *testing.T) {
	tc := newBadOptionTestConn(t, oscore.PlaintextDisabled)
	datagram, _ := tc.protectedDatagram(t, message.Message{
		Code:      codes.GET,
		Token:     message.Token{0x48},
		Type:      message.NonConfirmable,
		MessageID: 0x4326,
		Options:   unknownCriticalOptions(t, nil),
	})

	// RFC 7252 section 5.4.1: a NON message with an unrecognized critical
	// option is rejected silently, as for a plaintext request.
	require.NoError(t, tc.cc.Process(nil, datagram))
	require.Zero(t, tc.session.writtenCount())
	require.Zero(t, tc.handlerCalls.Load())
	assertNoCallbackErrors(t, tc.callbackErrors)
}

// The request monitor runs before the unrecognized critical option check and
// sees the decrypted request, with its inner options.
func TestRequestMonitorSeesProtectedRequestWithUnknownInnerCriticalOption(t *testing.T) {
	for _, drop := range []bool{true, false} {
		t.Run(fmt.Sprintf("drop=%v", drop), func(t *testing.T) {
			var monitorCalls atomic.Int32
			tc := newBadOptionTestConn(t, oscore.PlaintextDisabled, WithRequestMonitor(func(_ *Conn, req *pool.Message) (bool, error) {
				for _, id := range unknownInnerCriticalOptions {
					if !req.HasOption(id) {
						return false, fmt.Errorf("the monitor does not see inner option %d", id)
					}
				}
				monitorCalls.Add(1)
				return drop, nil
			}))
			datagram, exchange := tc.protectedDatagram(t, message.Message{
				Code:      codes.GET,
				Token:     message.Token{0x4b},
				Type:      message.Confirmable,
				MessageID: 0x4328,
				Options:   unknownCriticalOptions(t, nil),
			})

			require.NoError(t, tc.cc.Process(nil, datagram))
			require.Equal(t, int32(1), monitorCalls.Load())
			if drop {
				require.Zero(t, tc.session.writtenCount(), "a dropped request gets no 4.02")
			} else {
				require.Equal(t, 1, tc.session.writtenCount())
				tc.requireProtectedBadOption(t, tc.session.lastWritten(), exchange)
			}
			require.Zero(t, tc.handlerCalls.Load())
			assertNoCallbackErrors(t, tc.callbackErrors)
		})
	}
}

func TestPlaintextRequestWithUnknownCriticalOptionGetsDiagnostic(t *testing.T) {
	tc := newBadOptionTestConn(t, oscore.PlaintextAllowed)
	request := pool.NewMessage(context.Background())
	request.SetMessage(message.Message{
		Code:      codes.GET,
		Token:     message.Token{0x49},
		Type:      message.Confirmable,
		MessageID: 0x4327,
		// The Uri-Path leaves room in the size-bounded reply for the full
		// diagnostic.
		Options: message.Options{
			{ID: message.URIPath, Value: []byte("a-path-long-enough-for-the-diagnostic")},
			{ID: 65001, Value: []byte{1}},
		},
	})
	datagram, err := request.MarshalWithEncoder(coder.DefaultCoder)
	require.NoError(t, err)

	require.NoError(t, tc.cc.Process(nil, datagram))
	require.Equal(t, 1, tc.session.writtenCount())
	response := tc.session.lastWritten()
	require.Equal(t, codes.BadOption, response.Code())
	require.False(t, response.HasOption(message.OSCORE))
	responseWire, err := response.MarshalWithEncoder(coder.DefaultCoder)
	require.NoError(t, err)
	require.LessOrEqual(t, len(responseWire), len(datagram))
	body, err := response.ReadBody()
	require.NoError(t, err)
	require.Equal(t, "unknown critical option(s): 65001", string(body))
	require.Zero(t, tc.handlerCalls.Load())
}

func TestOSCOREBadOptionReregistrationKeepsObservation(t *testing.T) {
	token := message.Token{0x4a}
	tc := newBadOptionTestConn(t, oscore.PlaintextDisabled)
	key := oscore.ExchangeTrackerKey(token)

	// Register the observation.
	observeRegister := uint32(0)
	registerOptions, _, err := (message.Options{}).SetObserve(make([]byte, 4), observeRegister)
	require.NoError(t, err)
	datagram, _ := tc.protectedDatagram(t, message.Message{
		Code: codes.GET, Token: token, Type: message.Confirmable, MessageID: 0x4328,
		Options: registerOptions,
	})
	request := tc.cc.AcquireMessage(context.Background())
	_, err = request.UnmarshalWithDecoder(coder.DefaultCoder, datagram)
	require.NoError(t, err)
	drop, err := tc.cc.processIncomingOSCORERequest(request, datagram)
	require.NoError(t, err)
	require.False(t, drop)
	responseOptions, _, err := (message.Options{}).SetObserve(make([]byte, 4), 1)
	require.NoError(t, err)
	response := tc.cc.AcquireMessage(context.Background())
	response.SetCode(codes.Content)
	response.SetToken(token)
	response.ResetOptionsTo(responseOptions)
	require.NoError(t, tc.cc.protectResponseForRequest(request, response))
	tc.cc.ReleaseMessage(response)
	tc.cc.ReleaseMessage(request)
	tc.cc.oscoreMu.Lock()
	_, observed := tc.cc.oscoreObservations[key]
	tc.cc.oscoreMu.Unlock()
	require.True(t, observed)

	// A re-registration with the same token and an unknown critical option is
	// rejected before the handler, so it must not end the observation.
	datagram, exchange := tc.protectedDatagram(t, message.Message{
		Code: codes.GET, Token: token, Type: message.Confirmable, MessageID: 0x4329,
		Options: unknownCriticalOptions(t, &observeRegister),
	})
	require.NoError(t, tc.cc.Process(nil, datagram))
	require.Equal(t, 1, tc.session.writtenCount())
	tc.requireProtectedBadOption(t, tc.session.lastWritten(), exchange)
	tc.cc.oscoreMu.Lock()
	_, observed = tc.cc.oscoreObservations[key]
	tc.cc.oscoreMu.Unlock()
	require.True(t, observed, "the rejected re-registration must keep the observation")

	// The next notification is still protected.
	notificationOptions, _, err := (message.Options{}).SetObserve(make([]byte, 4), 2)
	require.NoError(t, err)
	notification := tc.cc.AcquireMessage(context.Background())
	defer tc.cc.ReleaseMessage(notification)
	notification.SetCode(codes.Content)
	notification.SetToken(token)
	notification.ResetOptionsTo(notificationOptions)
	notification.SetBody(bytes.NewReader([]byte("representation")))
	protected, _, err := tc.cc.protectOutgoingRequest(notification)
	require.NoError(t, err)
	require.True(t, protected.HasOption(message.OSCORE), "the notification must stay protected")
	body, err := protected.ReadBody()
	require.NoError(t, err)
	require.NotContains(t, string(body), "representation")
	require.Zero(t, tc.handlerCalls.Load())
	assertNoCallbackErrors(t, tc.callbackErrors)
}

type storeFailingResponseCache struct {
	MessageCache
	err error
}

func (c storeFailingResponseCache) Store(string, *pool.Message) error {
	return c.err
}

func TestOSCOREBadOptionReplyIsSentWhenCachingFails(t *testing.T) {
	tc := newBadOptionTestConn(t, oscore.PlaintextDisabled)
	cacheErr := errors.New("response cache unavailable")
	tc.cc.responseMsgCache = storeFailingResponseCache{MessageCache: newMessageCache(), err: cacheErr}
	datagram, exchange := tc.protectedDatagram(t, message.Message{
		Code:      codes.GET,
		Token:     message.Token{0x4b},
		Type:      message.Confirmable,
		MessageID: 0x432a,
		Options:   unknownCriticalOptions(t, nil),
	})

	require.NoError(t, tc.cc.Process(nil, datagram))
	require.Equal(t, 1, tc.session.writtenCount())
	tc.requireProtectedBadOption(t, tc.session.lastWritten(), exchange)
	select {
	case err := <-tc.callbackErrors:
		require.ErrorIs(t, err, cacheErr)
	default:
		require.FailNow(t, "the cache error was not reported")
	}
	require.NoError(t, tc.session.ctx.Err())
}

func TestOSCOREBadOptionProtectionFailureSendsNothing(t *testing.T) {
	tc := newBadOptionTestConn(t, oscore.PlaintextDisabled)
	datagram, _ := tc.protectedDatagram(t, message.Message{
		Code:      codes.GET,
		Token:     message.Token{0x4c},
		Type:      message.Confirmable,
		MessageID: 0x432b,
		Options:   unknownCriticalOptions(t, nil),
	})
	request := tc.cc.AcquireMessage(context.Background())
	_, err := request.UnmarshalWithDecoder(coder.DefaultCoder, datagram)
	require.NoError(t, err)
	drop, err := tc.cc.processIncomingOSCORERequest(request, datagram)
	require.NoError(t, err)
	require.False(t, drop)
	// Use up the single response the exchange allows, so that protecting the
	// 4.02 fails.
	consumed := tc.cc.AcquireMessage(context.Background())
	defer tc.cc.ReleaseMessage(consumed)
	consumed.SetCode(codes.Content)
	consumed.SetToken(request.Token())
	require.NoError(t, tc.cc.protectResponseForRequest(request, consumed))

	handled, err := tc.cc.processUnknownCriticalOptions(request, len(datagram))
	require.True(t, handled)
	require.NoError(t, err, "a protection failure must not end the session")
	require.Zero(t, tc.session.writtenCount(), "nothing may be sent unprotected")
	select {
	case err := <-tc.callbackErrors:
		require.ErrorIs(t, err, oscore.ErrReplay)
	default:
		require.FailNow(t, "the protection error was not reported")
	}
	require.NoError(t, tc.session.ctx.Err())
}

// A 2.00 response (RFC 7252 section 12.1.2 leaves it unassigned) to an OSCORE
// request is protected like any other response (RFC 8613 section 8.3). For an
// Observe registration it registers the observation, and a later notification
// with that code is protected with it (RFC 8613 section 4.1.3.5).
func TestOSCOREObservationWithUnassignedSuccessCodeIsProtected(t *testing.T) {
	token := message.Token{0x4b}
	tc := newBadOptionTestConn(t, oscore.PlaintextDisabled)
	key := oscore.ExchangeTrackerKey(token)

	registerOptions, _, err := (message.Options{}).SetObserve(make([]byte, 4), 0)
	require.NoError(t, err)
	datagram, _ := tc.protectedDatagram(t, message.Message{
		Code: codes.GET, Token: token, Type: message.Confirmable, MessageID: 0x432a,
		Options: registerOptions,
	})
	request := tc.cc.AcquireMessage(context.Background())
	defer tc.cc.ReleaseMessage(request)
	_, err = request.UnmarshalWithDecoder(coder.DefaultCoder, datagram)
	require.NoError(t, err)
	drop, err := tc.cc.processIncomingOSCORERequest(request, datagram)
	require.NoError(t, err)
	require.False(t, drop)
	responseOptions, _, err := (message.Options{}).SetObserve(make([]byte, 4), 1)
	require.NoError(t, err)
	response := tc.cc.AcquireMessage(context.Background())
	defer tc.cc.ReleaseMessage(response)
	response.SetCode(codes.ResponseClassMin)
	response.SetToken(token)
	response.ResetOptionsTo(responseOptions)
	response.SetBody(bytes.NewReader([]byte("registered")))
	require.NoError(t, tc.cc.protectResponseForRequest(request, response))
	require.True(t, response.HasOption(message.OSCORE), "the response was not protected")
	tc.cc.oscoreMu.Lock()
	_, observed := tc.cc.oscoreObservations[key]
	tc.cc.oscoreMu.Unlock()
	require.True(t, observed, "the registration was not recorded")

	notificationOptions, _, err := (message.Options{}).SetObserve(make([]byte, 4), 2)
	require.NoError(t, err)
	notification := tc.cc.AcquireMessage(context.Background())
	defer tc.cc.ReleaseMessage(notification)
	notification.SetCode(codes.ResponseClassMin)
	notification.SetToken(token)
	notification.ResetOptionsTo(notificationOptions)
	notification.SetBody(bytes.NewReader([]byte("representation")))
	protected, _, err := tc.cc.protectOutgoingRequest(notification)
	require.NoError(t, err)
	require.True(t, protected.HasOption(message.OSCORE), "the notification was not protected")
	body, err := protected.ReadBody()
	require.NoError(t, err)
	require.NotContains(t, string(body), "representation")
}
