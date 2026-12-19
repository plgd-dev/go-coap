package oscore

import (
	"bytes"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/plgd-dev/go-coap/v3/message"
	"github.com/plgd-dev/go-coap/v3/message/codes"
)

func wellKnownEDHOCRequest(code codes.Code, path ...string) message.Message {
	request := message.Message{Code: code, Token: message.Token{7}, Payload: []byte{0xf5}}
	for _, segment := range path {
		request.Options = append(request.Options, message.Option{ID: message.URIPath, Value: []byte(segment)})
	}
	return request
}

func withOption(request message.Message, id message.OptionID, value string) message.Message {
	request.Options = append(request.Options, message.Option{ID: id, Value: []byte(value)})
	return request
}

func TestIsWellKnownEDHOC(t *testing.T) {
	for _, test := range []struct {
		name    string
		request message.Message
		want    bool
	}{
		{name: "POST", request: wellKnownEDHOCRequest(codes.POST, ".well-known", "edhoc"), want: true},
		{name: "GET", request: wellKnownEDHOCRequest(codes.GET, ".well-known", "edhoc")},
		{name: "other path", request: wellKnownEDHOCRequest(codes.POST, "edhoc")},
		{name: "longer path", request: wellKnownEDHOCRequest(codes.POST, ".well-known", "edhoc", "x")},
		{name: "no path", request: wellKnownEDHOCRequest(codes.POST)},
		{name: "Proxy-Uri", request: withOption(wellKnownEDHOCRequest(codes.POST, ".well-known", "edhoc"),
			message.ProxyURI, "coap://other/secret")},
		{name: "Proxy-Scheme", request: withOption(wellKnownEDHOCRequest(codes.POST, ".well-known", "edhoc"),
			message.ProxyScheme, "coap")},
	} {
		if got := IsWellKnownEDHOC(test.request); got != test.want {
			t.Errorf("%s: IsWellKnownEDHOC = %t, want %t", test.name, got, test.want)
		}
	}
}

func TestProcessorPlaintextAllowlistIncoming(t *testing.T) {
	_, server := pairedContexts(t, 0, 0)
	processor, err := NewProcessor(ProcessorConfig{
		Contexts:           []*Context{server},
		PlaintextAllowlist: IsWellKnownEDHOC,
	})
	if err != nil {
		t.Fatal(err)
	}
	allowed := wellKnownEDHOCRequest(codes.POST, ".well-known", "edhoc")
	got, context, exchange, err := processor.ProcessIncomingRequest(allowed)
	if err != nil {
		t.Fatalf("allowlisted request error = %v", err)
	}
	if context != nil || len(exchange.RequestPartialIVBytes()) != 0 || got.Code != codes.POST ||
		!bytes.Equal(got.Payload, allowed.Payload) || len(got.Options) != 2 {
		t.Fatalf("allowlisted request = %+v, context %p, exchange %+v", got, context, exchange)
	}
	for _, request := range []message.Message{
		wellKnownEDHOCRequest(codes.GET, ".well-known", "edhoc"),
		wellKnownEDHOCRequest(codes.POST, "resource"),
	} {
		if _, _, _, err := processor.ProcessIncomingRequest(request); !errors.Is(err, ErrPlaintextDisabled) {
			t.Fatalf("request %+v error = %v, want ErrPlaintextDisabled", request, err)
		}
	}
}

func TestProcessorPlaintextAllowlistKeepsEDHOCOptionRejection(t *testing.T) {
	processor, err := NewProcessor(ProcessorConfig{
		PlaintextAllowlist: IsWellKnownEDHOC,
		IncomingRequestHook: func(_ *Processor, request message.Message) (message.Message, error) {
			return request, nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	request := wellKnownEDHOCRequest(codes.POST, ".well-known", "edhoc")
	request.Options = append(request.Options, message.Option{ID: message.EDHOC})
	if _, _, _, err := processor.ProcessIncomingRequest(request); !errors.Is(err, ErrEDHOCWithoutOSCORE) {
		t.Fatalf("EDHOC option without OSCORE error = %v, want ErrEDHOCWithoutOSCORE", err)
	}
}

func TestProcessorPlaintextAllowlistOutgoing(t *testing.T) {
	client, server := pairedContexts(t, 0, 0)
	processor, err := NewProcessor(ProcessorConfig{
		Contexts:           []*Context{client},
		PlaintextAllowlist: IsWellKnownEDHOC,
	})
	if err != nil {
		t.Fatal(err)
	}
	message1 := wellKnownEDHOCRequest(codes.POST, ".well-known", "edhoc")
	sent, context, exchange, err := processor.ProtectRequestWithContext(message1)
	if err != nil {
		t.Fatal(err)
	}
	if context != nil || len(exchange.RequestPartialIVBytes()) != 0 || sent.Options.HasOption(message.OSCORE) ||
		!bytes.Equal(sent.Payload, message1.Payload) {
		t.Fatalf("allowlisted request = %+v, context %p, exchange %+v; want it unchanged", sent, context, exchange)
	}

	protected, context, _, err := processor.ProtectRequestWithContext(wellKnownEDHOCRequest(codes.POST, "resource"))
	if err != nil {
		t.Fatal(err)
	}
	if context != client || !protected.Options.HasOption(message.OSCORE) {
		t.Fatalf("other request = %+v, context %p; want it protected with the client context", protected, context)
	}
	serverProcessor, err := NewProcessor(ProcessorConfig{Contexts: []*Context{server}})
	if err != nil {
		t.Fatal(err)
	}
	if _, _, _, err := serverProcessor.ProcessIncomingRequest(protected); err != nil {
		t.Fatalf("server rejected the protected request: %v", err)
	}
}

func TestProcessorSessionContextConfiguration(t *testing.T) {
	for _, cfg := range []ProcessorConfig{
		{SessionContextLimit: 1},
		{SessionContextLifetime: time.Minute},
		{SessionContextLimit: -1, SessionContextLifetime: time.Minute},
		{SessionContextLimit: 1, SessionContextLifetime: -time.Minute},
	} {
		if _, err := NewProcessor(cfg); !errors.Is(err, ErrInvalidContext) {
			t.Errorf("NewProcessor(%+v) error = %v, want ErrInvalidContext", cfg, err)
		}
	}
	if _, err := NewProcessor(ProcessorConfig{SessionContextLimit: 1, SessionContextLifetime: time.Minute}); err != nil {
		t.Fatalf("PlaintextDisabled with session contexts only: %v", err)
	}
	// A processor that exchanges EDHOC through the allowlist gets its contexts
	// later.
	if _, err := NewProcessor(ProcessorConfig{PlaintextAllowlist: IsWellKnownEDHOC}); err != nil {
		t.Fatalf("PlaintextDisabled with an allowlist only: %v", err)
	}

	_, server := pairedContexts(t, 0, 0)
	disabled, err := NewProcessor(ProcessorConfig{Contexts: []*Context{server}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := disabled.AddSessionContext(sessionConfig(1)); !errors.Is(err, ErrInvalidContext) {
		t.Fatalf("AddSessionContext without a limit error = %v, want ErrInvalidContext", err)
	}
}

func sessionConfig(id byte) ContextConfig {
	return ContextConfig{
		MasterSecret: []byte{0xee, id, 3, 4, 5, 6, 7, 8, 9, 10, 11, 12, 13, 14, 15, 16},
		SenderID:     []byte{id},
		RecipientID:  []byte{id, 0xff},
	}
}

// peerOf returns the peer's context for a session configuration.
func peerOf(t *testing.T, cfg ContextConfig) *Context {
	t.Helper()
	cfg.SenderID, cfg.RecipientID = cfg.RecipientID, cfg.SenderID
	cfg.UnsafeVolatileSenderSequence = true
	cfg.AcceptReplayStateLoss = true
	context, err := NewContext(cfg)
	if err != nil {
		t.Fatal(err)
	}
	return context
}

func TestProcessorAddSessionContextRejectsPersistentState(t *testing.T) {
	processor, err := NewProcessor(ProcessorConfig{SessionContextLimit: 1, SessionContextLifetime: time.Minute})
	if err != nil {
		t.Fatal(err)
	}
	withSequenceStore := sessionConfig(1)
	withSequenceStore.SenderSequenceStore = &testSenderSequenceStore{}
	withReplayStore := sessionConfig(1)
	withReplayStore.ReplayWindowStore = &testReplayWindowStore{}
	withEcho := sessionConfig(1)
	withEcho.RequireEchoRecovery = true
	for _, cfg := range []ContextConfig{withSequenceStore, withReplayStore, withEcho} {
		if _, err := processor.AddSessionContext(cfg); !errors.Is(err, ErrInvalidContext) {
			t.Errorf("AddSessionContext(%+v) error = %v, want ErrInvalidContext", cfg, err)
		}
	}
	if _, err := processor.AddSessionContext(sessionConfig(1)); err != nil {
		t.Fatalf("rejected configurations used the limit: %v", err)
	}
}

func TestProcessorSessionContextLimitAndExpiry(t *testing.T) {
	_, server := pairedContexts(t, 0, 0)
	processor, err := NewProcessor(ProcessorConfig{
		Contexts:                []*Context{server},
		SessionContextLimit:     2,
		SessionContextLifetime:  time.Minute,
		OutgoingContextSelector: func(_ message.Message, contexts []*Context) (*Context, error) { return contexts[len(contexts)-1], nil },
	})
	if err != nil {
		t.Fatal(err)
	}
	now := time.Unix(1000, 0)
	processor.now = func() time.Time { return now }

	first, err := processor.AddSessionContext(sessionConfig(1))
	if err != nil {
		t.Fatal(err)
	}
	now = now.Add(30 * time.Second)
	if _, err = processor.AddSessionContext(sessionConfig(2)); err != nil {
		t.Fatal(err)
	}

	firstPeer := peerOf(t, sessionConfig(1))
	request, _, err := firstPeer.ProtectRequest(message.Message{Code: codes.GET, Token: message.Token{1}})
	if err != nil {
		t.Fatal(err)
	}
	_, context, _, err := processor.ProcessIncomingRequest(request)
	if err != nil || context != first {
		t.Fatalf("session context request: context %p, error %v; want %p", context, err, first)
	}

	now = now.Add(30 * time.Second) // first expires; second has 30 s left
	request, _, err = firstPeer.ProtectRequest(message.Message{Code: codes.GET, Token: message.Token{2}})
	if err != nil {
		t.Fatal(err)
	}
	if _, _, _, err = processor.ProcessIncomingRequest(request); !errors.Is(err, ErrNoSecurityContext) {
		t.Fatalf("expired session context request error = %v, want ErrNoSecurityContext", err)
	}
	if _, context, _, err = processor.ProtectRequestWithContext(message.Message{Code: codes.GET}); err != nil || context == first {
		t.Fatalf("outgoing selection after expiry: context %p, error %v; want not %p", context, err, first)
	}
	if _, err = processor.AddSessionContext(sessionConfig(3)); err != nil {
		t.Fatal(err)
	}
	if len(processor.sessionExpiry) != 2 {
		t.Fatalf("expired session context was not removed: %d session contexts, want 2", len(processor.sessionExpiry))
	}
	if err = processor.RemoveContext(first.RecipientID(), nil); !errors.Is(err, ErrNoSecurityContext) {
		t.Fatalf("RemoveContext of expired session context error = %v, want ErrNoSecurityContext", err)
	}
	if err := processor.RemoveContext(server.RecipientID(), nil); err != nil {
		t.Fatalf("application context was removed with the session contexts: %v", err)
	}
}

func TestProcessorSessionContextRemovalForgetsSenderKey(t *testing.T) {
	processor, err := NewProcessor(ProcessorConfig{SessionContextLimit: 1, SessionContextLifetime: time.Minute})
	if err != nil {
		t.Fatal(err)
	}
	cfg := sessionConfig(1)
	context, err := processor.AddSessionContext(cfg)
	if err != nil {
		t.Fatal(err)
	}
	if len(processor.senderContexts) != 1 || len(processor.sessionExpiry) != 1 {
		t.Fatalf("before removal: %d sender keys, %d session contexts; want 1 and 1",
			len(processor.senderContexts), len(processor.sessionExpiry))
	}
	if err = processor.RemoveContext(context.RecipientID(), nil); err != nil {
		t.Fatal(err)
	}
	if len(processor.senderContexts) != 0 || len(processor.sessionExpiry) != 0 {
		t.Fatalf("after removal: %d sender keys, %d session contexts; want none",
			len(processor.senderContexts), len(processor.sessionExpiry))
	}
	if _, err = processor.AddSessionContext(cfg); !errors.Is(err, ErrInvalidContext) {
		t.Fatalf("re-adding a removed session context's keys error = %v, want ErrInvalidContext", err)
	}
	sameKeys := cfg
	sameKeys.UnsafeVolatileSenderSequence = true
	sameKeys.AcceptReplayStateLoss = true
	sameKeysContext, err := NewContext(sameKeys)
	if err != nil {
		t.Fatal(err)
	}
	if err = processor.AddContext(sameKeysContext); !errors.Is(err, ErrInvalidContext) {
		t.Fatalf("AddContext with a removed session context's keys error = %v, want ErrInvalidContext", err)
	}
	// The session limit is 1, but later removals do not push cfg's sender key
	// out: removed keys are kept up to minRetiredSessionKeys.
	for i := byte(3); i < 6; i++ {
		later, addErr := processor.AddSessionContext(sessionConfig(i))
		if addErr != nil {
			t.Fatal(addErr)
		}
		if err = processor.RemoveContext(later.RecipientID(), nil); err != nil {
			t.Fatal(err)
		}
	}
	if _, err = processor.AddSessionContext(cfg); !errors.Is(err, ErrInvalidContext) {
		t.Fatalf("re-adding keys after later removals error = %v, want ErrInvalidContext", err)
	}
	if len(processor.retiredSessions) != 4 || len(processor.retiredOrder) != 4 {
		t.Fatalf("retired sender keys = %d (%d ordered), want 4", len(processor.retiredSessions), len(processor.retiredOrder))
	}
	// Past retiredLimit removals, the oldest retired key is dropped.
	processor.retiredLimit = 4
	extra, err := processor.AddSessionContext(sessionConfig(6))
	if err != nil {
		t.Fatal(err)
	}
	if err = processor.RemoveContext(extra.RecipientID(), nil); err != nil {
		t.Fatal(err)
	}
	if _, retired := processor.retiredSessions[sameKeysContext.senderContextFingerprint]; retired ||
		len(processor.retiredOrder) != 4 {
		t.Fatalf("oldest retired sender key kept: %d ordered, want 4", len(processor.retiredOrder))
	}

	// An application context keeps its sender key after removal.
	application := peerOf(t, sessionConfig(2))
	if err := processor.AddContext(application); err != nil {
		t.Fatal(err)
	}
	if err := processor.RemoveContext(application.RecipientID(), nil); err != nil {
		t.Fatal(err)
	}
	if len(processor.senderContexts) != 1 {
		t.Fatalf("application context removal left %d sender keys, want 1", len(processor.senderContexts))
	}
}

func TestProcessorSessionContextLimitRemovesOldest(t *testing.T) {
	// With a clock that does not move, the order of the AddSessionContext
	// calls still decides which session context is the oldest.
	for _, step := range []time.Duration{time.Second, 0} {
		t.Run(step.String(), func(t *testing.T) {
			testSessionContextLimitRemovesOldest(t, step)
		})
	}
}

func testSessionContextLimitRemovesOldest(t *testing.T, step time.Duration) {
	processor, err := NewProcessor(ProcessorConfig{
		SessionContextLimit:     2,
		SessionContextLifetime:  time.Minute,
		OutgoingContextSelector: func(_ message.Message, contexts []*Context) (*Context, error) { return contexts[0], nil },
	})
	if err != nil {
		t.Fatal(err)
	}
	now := time.Unix(1000, 0)
	processor.now = func() time.Time { return now }
	var added []*Context
	for id := byte(1); id <= 3; id++ {
		context, addErr := processor.AddSessionContext(sessionConfig(id))
		if addErr != nil {
			t.Fatal(addErr)
		}
		added = append(added, context)
		now = now.Add(step)
	}
	if len(processor.sessionExpiry) != 2 || len(processor.senderContexts) != 2 {
		t.Fatalf("at the limit: %d session contexts, %d sender keys; want 2 and 2",
			len(processor.sessionExpiry), len(processor.senderContexts))
	}
	for i, peerID := range []byte{1, 2, 3} {
		request, _, protectErr := peerOf(t, sessionConfig(peerID)).ProtectRequest(message.Message{Code: codes.GET, Token: message.Token{peerID}})
		if protectErr != nil {
			t.Fatal(protectErr)
		}
		_, context, _, processErr := processor.ProcessIncomingRequest(request)
		if i == 0 {
			if !errors.Is(processErr, ErrNoSecurityContext) {
				t.Fatalf("oldest session context error = %v, want ErrNoSecurityContext", processErr)
			}
			continue
		}
		if processErr != nil || context != added[i] {
			t.Fatalf("session context %d: context %p, error %v; want %p", peerID, context, processErr, added[i])
		}
	}
}

func TestProcessorSessionContextRejectsDuplicates(t *testing.T) {
	application := peerOf(t, sessionConfig(1))
	processor, err := NewProcessor(ProcessorConfig{
		Contexts:               []*Context{application},
		SessionContextLimit:    4,
		SessionContextLifetime: time.Minute,
	})
	if err != nil {
		t.Fatal(err)
	}
	sameIDs := sessionConfig(2)
	sameIDs.SenderID, sameIDs.RecipientID = application.SenderID(), application.RecipientID()
	if _, err := processor.AddSessionContext(sameIDs); !errors.Is(err, ErrInvalidContext) {
		t.Fatalf("session context with an existing recipient ID error = %v, want ErrInvalidContext", err)
	}
	if len(processor.sessionExpiry) != 0 {
		t.Fatalf("rejected session context was counted: %d", len(processor.sessionExpiry))
	}
}

func TestProcessorSessionContextsConcurrentWithProcessing(t *testing.T) {
	processor, err := NewProcessor(ProcessorConfig{
		SessionContextLimit:     4,
		SessionContextLifetime:  time.Millisecond,
		OutgoingContextSelector: func(_ message.Message, contexts []*Context) (*Context, error) { return contexts[0], nil },
	})
	if err != nil {
		t.Fatal(err)
	}
	// The peers are made here: t.Fatal must not be called from a worker.
	peers := make([]*Context, 200)
	for id := range peers {
		peers[id] = peerOf(t, sessionConfig(byte(id)))
	}
	var wg sync.WaitGroup
	for worker := byte(0); worker < 4; worker++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := byte(0); i < 50; i++ {
				id := worker*50 + i
				context, err := processor.AddSessionContext(sessionConfig(id))
				if err != nil {
					t.Errorf("AddSessionContext: %v", err)
					return
				}
				request, _, err := peers[id].ProtectRequest(message.Message{Code: codes.GET, Token: message.Token{i}})
				if err != nil {
					t.Errorf("protect: %v", err)
					return
				}
				_, _, _, _ = processor.ProcessIncomingRequest(request)
				_, _, _, _ = processor.ProtectRequestWithContext(message.Message{Code: codes.GET})
				if context != nil {
					_ = processor.RemoveContext(context.RecipientID(), nil)
				}
			}
		}()
	}
	wg.Wait()
	processor.mu.RLock()
	defer processor.mu.RUnlock()
	if len(processor.sessionExpiry) > 4 || len(processor.sessionOrder) != len(processor.sessionExpiry) ||
		len(processor.retiredOrder) != len(processor.retiredSessions) {
		t.Fatalf("%d session contexts (%d ordered), %d retired sender keys (%d ordered); want at most 4 and matching orders",
			len(processor.sessionExpiry), len(processor.sessionOrder), len(processor.retiredSessions), len(processor.retiredOrder))
	}
}

// A session context is removed when it expires, so RemoveContext then reports
// ErrNoSecurityContext and the context is gone.
func TestProcessorRemoveExpiredSessionContext(t *testing.T) {
	processor, err := NewProcessor(ProcessorConfig{SessionContextLimit: 2, SessionContextLifetime: time.Minute})
	if err != nil {
		t.Fatal(err)
	}
	now := time.Unix(1000, 0)
	processor.now = func() time.Time { return now }
	context, err := processor.AddSessionContext(sessionConfig(1))
	if err != nil {
		t.Fatal(err)
	}
	now = now.Add(time.Minute)
	if err = processor.RemoveContext(context.RecipientID(), nil); !errors.Is(err, ErrNoSecurityContext) {
		t.Fatalf("RemoveContext of an expired session context error = %v, want ErrNoSecurityContext", err)
	}
	if len(processor.sessionExpiry) != 0 || len(processor.sessionOrder) != 0 || len(processor.contexts) != 0 ||
		len(processor.senderContexts) != 0 || len(processor.retiredOrder) != 1 {
		t.Fatalf("expired session context kept")
	}
}
