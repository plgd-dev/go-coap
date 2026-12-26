package oscore

import (
	"bytes"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/plgd-dev/go-coap/v3/internal/oscoreorigin"
	"github.com/plgd-dev/go-coap/v3/message"
	"github.com/plgd-dev/go-coap/v3/message/codes"
)

// testEDHOCMessage3 stands in for EDHOC message_3, a CBOR byte string.
var testEDHOCMessage3 = []byte{0x43, 0x01, 0x02, 0x03}

// combinedRequest builds an RFC 9668 EDHOC + OSCORE request from a request
// protected with client.
func combinedRequest(t *testing.T, client *Context, request message.Message) (message.Message, Exchange) {
	t.Helper()
	protected, exchange, err := client.ProtectRequest(request)
	if err != nil {
		t.Fatal(err)
	}
	protected.Options = protected.Options.Add(message.Option{ID: message.EDHOC})
	protected.Payload = append(append([]byte(nil), testEDHOCMessage3...), protected.Payload...)
	return protected, exchange
}

// edhocHook returns a hook that removes the EDHOC option and message_3 from a
// combined request, as RFC 9668 Section 3.3.1 Steps 6 and 7 do, and adds
// established.
func edhocHook(established *Context) IncomingRequestHook {
	return func(processor *Processor, request message.Message) (message.Message, error) {
		if !request.Options.HasOption(message.EDHOC) {
			return request, nil
		}
		if !bytes.HasPrefix(request.Payload, testEDHOCMessage3) {
			return message.Message{}, errors.New("malformed EDHOC + OSCORE payload")
		}
		if err := processor.AddContext(established); err != nil {
			return message.Message{}, err
		}
		request.Options = request.Options.Remove(message.EDHOC)
		request.Payload = request.Payload[len(testEDHOCMessage3):]
		return request, nil
	}
}

func TestProcessorIncomingRequestHookEstablishesContext(t *testing.T) {
	client, server := pairedContexts(t, 0, 0)
	processor, err := NewProcessor(ProcessorConfig{
		PlaintextPolicy:     PlaintextDisabled,
		IncomingRequestHook: edhocHook(server),
	})
	if err != nil {
		t.Fatalf("NewProcessor with a hook and no contexts: %v", err)
	}

	request, clientExchange := combinedRequest(t, client, message.Message{
		Code: codes.POST, Token: message.Token{1}, Payload: []byte("first request"),
	})
	plaintext, context, serverExchange, err := processor.ProcessIncomingRequest(request)
	if err != nil {
		t.Fatal(err)
	}
	if context != server || plaintext.Code != codes.POST || string(plaintext.Payload) != "first request" {
		t.Fatalf("combined request result = %+v, context %p, want context %p", plaintext, context, server)
	}
	if plaintext.Options.HasOption(message.EDHOC) {
		t.Fatal("EDHOC option reached the application request")
	}
	protectedResponse, err := server.ProtectResponse(message.Message{
		Code: codes.Changed, Token: plaintext.Token, Payload: []byte("first response"),
	}, serverExchange)
	if err != nil {
		t.Fatal(err)
	}
	response, err := client.UnprotectResponse(protectedResponse, clientExchange)
	if err != nil {
		t.Fatal(err)
	}
	if response.Code != codes.Changed || string(response.Payload) != "first response" {
		t.Fatalf("response = %+v", response)
	}

	protected, _, err := client.ProtectRequest(message.Message{Code: codes.GET, Token: message.Token{2}})
	if err != nil {
		t.Fatal(err)
	}
	if _, context, _, err = processor.ProcessIncomingRequest(protected); err != nil || context != server {
		t.Fatalf("request after establishment: context %p, error %v", context, err)
	}
}

func TestProcessorIncomingRequestHookOwnsOptionsCopy(t *testing.T) {
	client, server := pairedContexts(t, 0, 0)
	processor, err := NewProcessor(ProcessorConfig{
		PlaintextPolicy:     PlaintextDisabled,
		IncomingRequestHook: edhocHook(server),
	})
	if err != nil {
		t.Fatal(err)
	}
	request, _ := combinedRequest(t, client, message.Message{Code: codes.GET, Token: message.Token{1}})
	request.Options = request.Options.Add(message.Option{ID: message.Size1, Value: []byte{1}})
	options := CloneOptions(request.Options)
	if _, _, _, err := processor.ProcessIncomingRequest(request); err != nil {
		t.Fatal(err)
	}
	for i := range options {
		if request.Options[i].ID != options[i].ID || !bytes.Equal(request.Options[i].Value, options[i].Value) {
			t.Fatalf("caller option %d = %+v, want %+v", i, request.Options[i], options[i])
		}
	}
}

func TestProcessorRejectsUnprocessedEDHOCOption(t *testing.T) {
	client, server := pairedContexts(t, 0, 0)
	single := func(t *testing.T) message.Message {
		request, _ := combinedRequest(t, client, message.Message{Code: codes.GET, Token: message.Token{1}})
		return request
	}
	repeated := func(t *testing.T) message.Message {
		request := single(t)
		request.Options = request.Options.Add(message.Option{ID: message.EDHOC})
		return request
	}
	tests := []struct {
		name    string
		hook    IncomingRequestHook
		request func(*testing.T) message.Message
	}{
		{name: "no hook", request: single},
		{
			name: "hook ignores EDHOC",
			hook: func(_ *Processor, request message.Message) (message.Message, error) {
				return request, nil
			},
			request: single,
		},
		{
			name: "hook returns unsorted options",
			hook: func(_ *Processor, request message.Message) (message.Message, error) {
				for range 4 {
					request.Options = append(request.Options, message.Option{ID: message.URIPath, Value: []byte("a")})
				}
				return request, nil
			},
			request: single,
		},
		{name: "repeated EDHOC option", hook: edhocHook(newTestContext(t, []byte{3}, []byte{4})), request: repeated},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			processor, err := NewProcessor(ProcessorConfig{
				Contexts:            []*Context{server},
				PlaintextPolicy:     PlaintextDisabled,
				IncomingRequestHook: test.hook,
			})
			if err != nil {
				t.Fatal(err)
			}
			plaintext, context, exchange, err := processor.ProcessIncomingRequest(test.request(t))
			if !errors.Is(err, ErrUnprocessedEDHOCOption) {
				t.Fatalf("ProcessIncomingRequest error = %v, want ErrUnprocessedEDHOCOption", err)
			}
			if plaintext.Code != codes.Empty || context != nil || len(exchange.RequestPartialIVBytes()) != 0 {
				t.Fatalf("rejected request result = %+v, context %p, exchange %+v", plaintext, context, exchange)
			}
			if got := ProcessingErrorCode(err); got != codes.BadOption {
				t.Fatalf("ProcessingErrorCode = %v, want %v", got, codes.BadOption)
			}
		})
	}
}

func TestProcessorIncomingRequestHookErrors(t *testing.T) {
	errEDHOC := errors.New("EDHOC message_3 verification failed")
	tests := []struct {
		name         string
		hookErr      error
		wantCode     codes.Code
		wantInternal bool
	}{
		{name: "peer error", hookErr: errEDHOC, wantCode: codes.BadRequest},
		{name: "unknown session", hookErr: ErrNoSecurityContext, wantCode: codes.Unauthorized},
		{name: "local fault", hookErr: ErrInternalProcessing, wantCode: codes.InternalServerError, wantInternal: true},
		{name: "AddContext failure", hookErr: ErrInvalidContext, wantCode: codes.InternalServerError, wantInternal: true},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			client, _ := pairedContexts(t, 0, 0)
			processor, err := NewProcessor(ProcessorConfig{
				PlaintextPolicy: PlaintextDisabled,
				IncomingRequestHook: func(*Processor, message.Message) (message.Message, error) {
					return message.Message{}, test.hookErr
				},
			})
			if err != nil {
				t.Fatal(err)
			}
			request, _ := combinedRequest(t, client, message.Message{Code: codes.GET, Token: message.Token{1}})
			_, context, _, err := processor.ProcessIncomingRequest(request)
			if !errors.Is(err, test.hookErr) || context != nil {
				t.Fatalf("ProcessIncomingRequest = context %p, error %v, want %v", context, err, test.hookErr)
			}
			if got := ProcessingErrorCode(err); got != test.wantCode {
				t.Fatalf("ProcessingErrorCode = %v, want %v", got, test.wantCode)
			}
			if IsInternalProcessingError(err) != test.wantInternal {
				t.Fatalf("IsInternalProcessingError = %v, want %v", !test.wantInternal, test.wantInternal)
			}
		})
	}
}

func TestProcessorIncomingRequestHookSkipsUnprotectedRequests(t *testing.T) {
	_, server := pairedContexts(t, 0, 0)
	var calls atomic.Int32
	hook := func(_ *Processor, request message.Message) (message.Message, error) {
		calls.Add(1)
		return request, nil
	}
	for _, policy := range []PlaintextPolicy{PlaintextAllowed, PlaintextOnly} {
		processor, err := NewProcessor(ProcessorConfig{
			Contexts:            []*Context{server},
			PlaintextPolicy:     policy,
			IncomingRequestHook: hook,
		})
		if err != nil {
			t.Fatal(err)
		}
		if _, _, _, err := processor.ProcessIncomingRequest(message.Message{Code: codes.GET}); err != nil {
			t.Fatalf("policy %d plaintext request: %v", policy, err)
		}
	}
	processor, err := NewProcessor(ProcessorConfig{
		Contexts:            []*Context{server},
		PlaintextPolicy:     PlaintextOnly,
		IncomingRequestHook: hook,
	})
	if err != nil {
		t.Fatal(err)
	}
	optionValue, err := (OptionValue{PartialIV: []byte{1}, SenderID: []byte{0}, SenderIDSet: true}).MarshalBinary()
	if err != nil {
		t.Fatal(err)
	}
	plaintext, _, _, err := processor.ProcessIncomingRequest(message.Message{
		Code: codes.POST, Options: message.Options{{ID: message.OSCORE, Value: optionValue}},
	})
	if !errors.Is(err, ErrOSCOREDisabled) || plaintext.Code != codes.Empty {
		t.Fatalf("PlaintextOnly protected request error = %v, want ErrOSCOREDisabled", err)
	}
	if got := calls.Load(); got != 0 {
		t.Fatalf("hook called %d times for requests the policy decides", got)
	}
}

func TestProcessorRejectsEDHOCWithoutOSCORE(t *testing.T) {
	_, server := pairedContexts(t, 0, 0)
	var calls atomic.Int32
	hook := func(_ *Processor, request message.Message) (message.Message, error) {
		calls.Add(1)
		return request, nil
	}
	request := message.Message{Code: codes.POST, Options: message.Options{{ID: message.EDHOC}}}
	for _, test := range []struct {
		name    string
		policy  PlaintextPolicy
		hook    IncomingRequestHook
		wantErr error
	}{
		{name: "hook, plaintext allowed", policy: PlaintextAllowed, hook: hook, wantErr: ErrEDHOCWithoutOSCORE},
		{name: "hook, plaintext disabled", policy: PlaintextDisabled, hook: hook, wantErr: ErrEDHOCWithoutOSCORE},
		{name: "hook, plaintext only", policy: PlaintextOnly, hook: hook},
		{name: "no hook", policy: PlaintextAllowed},
	} {
		t.Run(test.name, func(t *testing.T) {
			processor, err := NewProcessor(ProcessorConfig{
				Contexts:            []*Context{server},
				PlaintextPolicy:     test.policy,
				IncomingRequestHook: test.hook,
			})
			if err != nil {
				t.Fatal(err)
			}
			_, _, _, err = processor.ProcessIncomingRequest(request)
			if (test.wantErr == nil && err != nil) || (test.wantErr != nil && !errors.Is(err, test.wantErr)) {
				t.Fatalf("ProcessIncomingRequest error = %v, want %v", err, test.wantErr)
			}
			if disabled := errors.Is(err, ErrPlaintextDisabled); disabled != (test.policy == PlaintextDisabled && test.hook != nil) {
				t.Fatalf("ProcessIncomingRequest error = %v, wraps ErrPlaintextDisabled = %v", err, disabled)
			}
		})
	}
	if got := calls.Load(); got != 0 {
		t.Fatalf("hook called %d times for requests without the OSCORE option", got)
	}
}

func TestUnprotectResponseDropsOuterEDHOCOption(t *testing.T) {
	client, server := pairedContexts(t, 0, 0)
	protected, clientExchange, err := client.ProtectRequest(message.Message{Code: codes.GET, Token: message.Token{1}})
	if err != nil {
		t.Fatal(err)
	}
	_, serverExchange, err := server.UnprotectRequest(protected)
	if err != nil {
		t.Fatal(err)
	}
	response, err := server.ProtectResponse(message.Message{Code: codes.Content, Token: message.Token{1}}, serverExchange)
	if err != nil {
		t.Fatal(err)
	}
	response.Options = response.Options.Add(message.Option{ID: message.EDHOC})
	opened, err := client.UnprotectResponse(response, clientExchange)
	if err != nil {
		t.Fatal(err)
	}
	if opened.Options.HasOption(message.EDHOC) {
		t.Fatal("unauthenticated outer EDHOC option reached the response")
	}
}

func TestProcessorIncomingRequestHookSkipsInvalidOSCOREOption(t *testing.T) {
	_, server := pairedContexts(t, 0, 0)
	var calls atomic.Int32
	hooked, err := NewProcessor(ProcessorConfig{
		Contexts:        []*Context{server},
		PlaintextPolicy: PlaintextDisabled,
		IncomingRequestHook: func(_ *Processor, request message.Message) (message.Message, error) {
			calls.Add(1)
			return request, nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	plain, err := NewProcessor(ProcessorConfig{Contexts: []*Context{server}, PlaintextPolicy: PlaintextDisabled})
	if err != nil {
		t.Fatal(err)
	}
	withKID, err := (OptionValue{PartialIV: []byte{1}, SenderID: []byte{0}, SenderIDSet: true}).MarshalBinary()
	if err != nil {
		t.Fatal(err)
	}
	withoutKID, err := (OptionValue{PartialIV: []byte{1}}).MarshalBinary()
	if err != nil {
		t.Fatal(err)
	}
	for name, options := range map[string]message.Options{
		"duplicate OSCORE option":            {{ID: message.OSCORE, Value: withKID}, {ID: message.OSCORE, Value: withKID}},
		"duplicate OSCORE option with EDHOC": {{ID: message.OSCORE, Value: withKID}, {ID: message.OSCORE, Value: withKID}, {ID: message.EDHOC}},
		"no KID":                             {{ID: message.OSCORE, Value: withoutKID}},
		"no KID with EDHOC":                  {{ID: message.OSCORE, Value: withoutKID}, {ID: message.EDHOC}},
		"malformed OSCORE option":            {{ID: message.OSCORE, Value: []byte{0xff}}},
		"unsorted duplicate OSCORE option":   {{ID: message.OSCORE, Value: withKID}, {ID: message.URIPath, Value: []byte("a")}, {ID: message.OSCORE, Value: withKID}},
		"invalid Hop-Limit with EDHOC":       {{ID: message.OSCORE, Value: withKID}, {ID: message.HopLimit, Value: []byte{0}}, {ID: message.EDHOC}},
		"invalid Hop-Limit":                  {{ID: message.OSCORE, Value: withKID}, {ID: message.HopLimit, Value: []byte{0}}},
	} {
		t.Run(name, func(t *testing.T) {
			request := message.Message{Code: codes.POST, Options: options}
			_, _, _, hookErr := hooked.ProcessIncomingRequest(request)
			_, _, _, plainErr := plain.ProcessIncomingRequest(request)
			if hookErr == nil || plainErr == nil || hookErr.Error() != plainErr.Error() {
				t.Fatalf("error with hook = %v, without hook = %v, want the same error", hookErr, plainErr)
			}
			if got, want := ProcessingErrorCode(hookErr), ProcessingErrorCode(plainErr); got != want {
				t.Fatalf("ProcessingErrorCode with hook = %v, without hook = %v", got, want)
			}
		})
	}
	if got := calls.Load(); got != 0 {
		t.Fatalf("hook called %d times for requests with an invalid OSCORE option", got)
	}
}

func TestProcessorIncomingRequestHookUsesOnlyOptionsAndPayload(t *testing.T) {
	client, server := pairedContexts(t, 0, 0)
	established := edhocHook(server)
	processor, err := NewProcessor(ProcessorConfig{
		PlaintextPolicy: PlaintextDisabled,
		IncomingRequestHook: func(processor *Processor, request message.Message) (message.Message, error) {
			request, err := established(processor, request)
			request.Code = codes.DELETE
			request.Token = message.Token{9, 9}
			request.MessageID = 99
			request.Type = message.Reset
			return request, err
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	request, _ := combinedRequest(t, client, message.Message{Code: codes.PUT, Token: message.Token{1}, Payload: []byte("body")})
	request.MessageID = 7
	request.Type = message.Confirmable
	plaintext, _, _, err := processor.ProcessIncomingRequest(request)
	if err != nil {
		t.Fatal(err)
	}
	if plaintext.Code != codes.PUT || !bytes.Equal(plaintext.Token, message.Token{1}) ||
		plaintext.MessageID != 7 || plaintext.Type != message.Confirmable || string(plaintext.Payload) != "body" {
		t.Fatalf("plaintext = %+v, want the request's code, token, message ID and type", plaintext)
	}
}

func TestProcessorIncomingRequestHookContextLookupFails(t *testing.T) {
	client, _ := pairedContexts(t, 0, 0)
	tests := []struct {
		name  string
		added *Context
	}{
		{name: "hook adds no context"},
		{name: "hook adds a context for another KID", added: newTestContext(t, []byte{7}, []byte{8})},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			processor, err := NewProcessor(ProcessorConfig{
				PlaintextPolicy: PlaintextDisabled,
				IncomingRequestHook: func(processor *Processor, request message.Message) (message.Message, error) {
					if test.added != nil {
						if err := processor.AddContext(test.added); err != nil {
							return message.Message{}, err
						}
					}
					request.Options = request.Options.Remove(message.EDHOC)
					request.Payload = request.Payload[len(testEDHOCMessage3):]
					return request, nil
				},
			})
			if err != nil {
				t.Fatal(err)
			}
			request, _ := combinedRequest(t, client, message.Message{Code: codes.GET, Token: message.Token{1}})
			_, context, _, err := processor.ProcessIncomingRequest(request)
			if !errors.Is(err, ErrNoSecurityContext) || context != nil {
				t.Fatalf("ProcessIncomingRequest = context %p, error %v, want ErrNoSecurityContext", context, err)
			}
			if got := ProcessingErrorCode(err); got != codes.Unauthorized {
				t.Fatalf("ProcessingErrorCode = %v, want %v", got, codes.Unauthorized)
			}
		})
	}
}

func TestProcessorIncomingRequestHookContextStaysAfterFailedUnprotect(t *testing.T) {
	client, server := pairedContexts(t, 0, 0)
	processor, err := NewProcessor(ProcessorConfig{
		PlaintextPolicy:     PlaintextDisabled,
		IncomingRequestHook: edhocHook(server),
	})
	if err != nil {
		t.Fatal(err)
	}
	request, _ := combinedRequest(t, client, message.Message{Code: codes.GET, Token: message.Token{1}})
	request.Payload[len(request.Payload)-1] ^= 0x01
	_, context, _, err := processor.ProcessIncomingRequest(request)
	if err == nil || context != nil {
		t.Fatalf("tampered combined request: context %p, error %v, want an error", context, err)
	}
	if got := ProcessingErrorCode(err); got != codes.BadRequest {
		t.Fatalf("tampered combined request: ProcessingErrorCode(%v) = %v, want %v", err, got, codes.BadRequest)
	}

	protected, _, err := client.ProtectRequest(message.Message{Code: codes.GET, Token: message.Token{2}})
	if err != nil {
		t.Fatal(err)
	}
	if _, context, _, err = processor.ProcessIncomingRequest(protected); err != nil || context != server {
		t.Fatalf("request after the failed combined request: context %p, error %v, want context %p", context, err, server)
	}

	if err = processor.RemoveContext(server.RecipientID(), nil); err != nil {
		t.Fatal(err)
	}
	if protected, _, err = client.ProtectRequest(message.Message{Code: codes.GET, Token: message.Token{3}}); err != nil {
		t.Fatal(err)
	}
	if _, _, _, err = processor.ProcessIncomingRequest(protected); !errors.Is(err, ErrNoSecurityContext) {
		t.Fatalf("request after RemoveContext error = %v, want ErrNoSecurityContext", err)
	}
}

func TestProcessorIncomingRequestHookDuplicateContext(t *testing.T) {
	client, server := pairedContexts(t, 0, 0)
	processor, err := NewProcessor(ProcessorConfig{
		Contexts:            []*Context{server},
		PlaintextPolicy:     PlaintextDisabled,
		IncomingRequestHook: edhocHook(newTestContext(t, []byte{2}, server.RecipientID())),
	})
	if err != nil {
		t.Fatal(err)
	}
	request, _ := combinedRequest(t, client, message.Message{Code: codes.GET, Token: message.Token{1}})
	_, context, _, err := processor.ProcessIncomingRequest(request)
	if !errors.Is(err, ErrInvalidContext) || !IsInternalProcessingError(err) || context != nil {
		t.Fatalf("ProcessIncomingRequest = context %p, error %v, want internal ErrInvalidContext", context, err)
	}
	if got := ProcessingErrorCode(err); got != codes.InternalServerError {
		t.Fatalf("ProcessingErrorCode = %v, want %v", got, codes.InternalServerError)
	}

	protected, _, err := client.ProtectRequest(message.Message{Code: codes.GET, Token: message.Token{2}})
	if err != nil {
		t.Fatal(err)
	}
	if _, context, _, err := processor.ProcessIncomingRequest(protected); err != nil || context != server {
		t.Fatalf("request after the duplicate: context %p, error %v, want the configured context %p", context, err, server)
	}
}

func TestProcessorIncomingRequestHookConcurrent(t *testing.T) {
	const peers = 16
	clients := make([]*Context, peers)
	servers := make(map[string]*Context, peers)
	for i := range peers {
		clientID, serverID := []byte{byte(i)}, []byte{byte(0x80 + i)}
		clients[i] = newTestContext(t, clientID, serverID)
		servers[string(clientID)] = newTestContext(t, serverID, clientID)
	}
	processor, err := NewProcessor(ProcessorConfig{
		PlaintextPolicy: PlaintextDisabled,
		IncomingRequestHook: func(processor *Processor, request message.Message) (message.Message, error) {
			if !request.Options.HasOption(message.EDHOC) {
				return request, nil
			}
			oscoreOption, err := request.Options.GetBytes(message.OSCORE)
			if err != nil {
				return message.Message{}, err
			}
			option, err := UnmarshalOption(oscoreOption)
			if err != nil {
				return message.Message{}, err
			}
			return edhocHook(servers[string(option.SenderID)])(processor, request)
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	requests := make([][]message.Message, peers)
	for i, client := range clients {
		combined, _ := combinedRequest(t, client, message.Message{Code: codes.GET, Token: message.Token{byte(i)}})
		requests[i] = append(requests[i], combined)
		for range 8 {
			protected, _, err := client.ProtectRequest(message.Message{Code: codes.GET, Token: message.Token{byte(i)}})
			if err != nil {
				t.Fatal(err)
			}
			requests[i] = append(requests[i], protected)
		}
	}
	errs := make(chan error, peers)
	var wg sync.WaitGroup
	for i := range peers {
		wg.Go(func() {
			for _, request := range requests[i] {
				_, context, _, err := processor.ProcessIncomingRequest(request)
				if err == nil && context != servers[string([]byte{byte(i)})] {
					err = errors.New("request matched another peer's context")
				}
				if err != nil {
					errs <- err
					return
				}
			}
		})
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Error(err)
	}
}

// An application that removes a peer's earlier context once a request under
// the peer's new context is verified leaves one context: the old session's
// keys no longer authenticate, and outgoing requests still find a context.
func TestIncomingRequestHookReplacesPeerContext(t *testing.T) {
	newPair := func(cR, cI, secret byte) (*Context, *Context) {
		t.Helper()
		master := []byte{secret, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11, 12, 13, 14, 15, 16}
		c, err := NewContext(ContextConfig{
			UnsafeVolatileSenderSequence: true, AcceptReplayStateLoss: true,
			MasterSecret: master, SenderID: []byte{cR}, RecipientID: []byte{cI},
		})
		if err != nil {
			t.Fatal(err)
		}
		s, err := NewContext(ContextConfig{
			UnsafeVolatileSenderSequence: true, AcceptReplayStateLoss: true,
			MasterSecret: master, SenderID: []byte{cI}, RecipientID: []byte{cR},
		})
		if err != nil {
			t.Fatal(err)
		}
		return c, s
	}
	// The same peer runs EDHOC twice; each session has its own C_R (the
	// server's recipient ID), as RFC 9528 requires for concurrent sessions.
	oldClient, oldServer := newPair(0x10, 0x20, 1)
	newClient, newServer := newPair(0x11, 0x20, 2)
	var next, previous *Context
	processor, err := NewProcessor(ProcessorConfig{
		PlaintextPolicy: PlaintextDisabled,
		IncomingRequestHook: func(p *Processor, request message.Message) (message.Message, error) {
			if !request.Options.HasOption(message.EDHOC) {
				return request, nil
			}
			if err := p.AddContext(next); err != nil {
				return message.Message{}, err
			}
			request.Options = request.Options.Remove(message.EDHOC)
			request.Payload = request.Payload[len(testEDHOCMessage3):]
			return request, nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	for i, pair := range []struct{ client, server *Context }{{oldClient, oldServer}, {newClient, newServer}} {
		next = pair.server
		request, _ := combinedRequest(t, pair.client, message.Message{Code: codes.POST, Token: message.Token{byte(i)}})
		if _, _, _, errP := processor.ProcessIncomingRequest(request); errP != nil {
			t.Fatalf("handshake %d: %v", i, errP)
		}
		// Verified: the application knows both sessions are the same peer's.
		if previous != nil {
			if errR := processor.RemoveContext(previous.RecipientID(), nil); errR != nil {
				t.Fatal(errR)
			}
		}
		previous = pair.server
	}

	processor.mu.RLock()
	held := len(processor.contexts)
	outgoing := len(processor.outgoingContexts)
	processor.mu.RUnlock()
	if held != 1 || outgoing != 1 {
		t.Errorf("after the peer's second handshake the processor holds %d contexts, %d outgoing; want 1, 1", held, outgoing)
	}
	// The superseded session's keys no longer authenticate requests.
	stale, _, err := oldClient.ProtectRequest(message.Message{Code: codes.GET, Token: message.Token{9}})
	if err != nil {
		t.Fatal(err)
	}
	if _, _, _, errS := processor.ProcessIncomingRequest(stale); !errors.Is(errS, ErrNoSecurityContext) {
		t.Errorf("request under the superseded session's context: %v, want ErrNoSecurityContext", errS)
	}
	// Server-initiated requests still pick a context.
	if _, _, err := processor.ProtectRequest(message.Message{Code: codes.GET, Token: message.Token{8}}); err != nil {
		t.Errorf("outgoing request after two handshakes: %v", err)
	}
}

type errorReplayStore struct {
	saveErr error
}

func (s errorReplayStore) Load() (ReplayWindowState, error) { return ReplayWindowState{}, nil }

func (s errorReplayStore) Save(ReplayWindowState) error { return s.saveErr }

// The transports trust only an error response attached by the hook, and the
// Processor's own ErrCombinedRequestFailed, not ones carried by an error of
// an application adapter such as a replay window store.
func TestProcessorMarksOnlyHookErrorsAsTrusted(t *testing.T) {
	response := ErrorResponse{Code: codes.Forbidden}
	t.Run("hook error", func(t *testing.T) {
		client, _ := pairedContexts(t, 0, 0)
		processor, err := NewProcessor(ProcessorConfig{
			PlaintextPolicy: PlaintextDisabled,
			IncomingRequestHook: func(*Processor, message.Message) (message.Message, error) {
				return message.Message{}, WithErrorResponse(errors.New("x"), response)
			},
		})
		if err != nil {
			t.Fatal(err)
		}
		request, _ := combinedRequest(t, client, message.Message{Code: codes.GET, Token: message.Token{1}})
		_, _, _, err = processor.ProcessIncomingRequest(request)
		trusted := oscoreorigin.Trusted(err)
		if trusted == nil {
			t.Fatalf("hook error %v is not trusted", err)
		}
		if got, ok := ErrorResponseFrom(trusted); !ok || got.Code != response.Code {
			t.Fatalf("ErrorResponseFrom(trusted) = %v, %v, want %v", got, ok, response.Code)
		}
	})
	t.Run("replay store error in a combined request", func(t *testing.T) {
		client, _ := pairedContexts(t, 0, 0)
		established, err := NewContext(ContextConfig{
			UnsafeVolatileSenderSequence: true,
			MasterSecret:                 mustHex(t, "0102030405060708090a0b0c0d0e0f10"),
			SenderID:                     []byte{1},
			RecipientID:                  []byte{0},
			ReplayWindowStore: errorReplayStore{saveErr: WithErrorResponse(
				fmt.Errorf("%w", ErrCombinedRequestFailed), response)},
		})
		if err != nil {
			t.Fatal(err)
		}
		processor, err := NewProcessor(ProcessorConfig{
			PlaintextPolicy:     PlaintextDisabled,
			IncomingRequestHook: edhocHook(established),
		})
		if err != nil {
			t.Fatal(err)
		}
		request, _ := combinedRequest(t, client, message.Message{Code: codes.GET, Token: message.Token{1}})
		_, _, _, err = processor.ProcessIncomingRequest(request)
		if !IsInternalProcessingError(err) {
			t.Fatalf("ProcessIncomingRequest error %v is not an internal fault", err)
		}
		trusted := oscoreorigin.Trusted(err)
		if !errors.Is(trusted, ErrCombinedRequestFailed) {
			t.Fatalf("Trusted(%v) = %v, want ErrCombinedRequestFailed", err, trusted)
		}
		if _, ok := ErrorResponseFrom(trusted); ok {
			t.Fatalf("replay store error response of %v is trusted", err)
		}
	})
	t.Run("replay store error", func(t *testing.T) {
		client, _ := pairedContexts(t, 0, 0)
		server, err := NewContext(ContextConfig{
			UnsafeVolatileSenderSequence: true,
			MasterSecret:                 mustHex(t, "0102030405060708090a0b0c0d0e0f10"),
			SenderID:                     []byte{1},
			RecipientID:                  []byte{0},
			ReplayWindowStore: errorReplayStore{saveErr: WithErrorResponse(
				fmt.Errorf("%w", ErrCombinedRequestFailed), response)},
		})
		if err != nil {
			t.Fatal(err)
		}
		processor, err := NewProcessor(ProcessorConfig{PlaintextPolicy: PlaintextDisabled, Contexts: []*Context{server}})
		if err != nil {
			t.Fatal(err)
		}
		request, _, err := client.ProtectRequest(message.Message{Code: codes.GET, Token: message.Token{1}})
		if err != nil {
			t.Fatal(err)
		}
		_, _, _, err = processor.ProcessIncomingRequest(request)
		if err == nil {
			t.Fatal("ProcessIncomingRequest succeeded with a failing replay store")
		}
		if trusted := oscoreorigin.Trusted(err); trusted != nil {
			t.Fatalf("replay store error %v is trusted as %v", err, trusted)
		}
	})
}
