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
		{name: "EDHOC option", request: withOption(wellKnownEDHOCRequest(codes.POST, ".well-known", "edhoc"),
			message.EDHOC, "")},
		{name: "Uri-Query", request: withOption(wellKnownEDHOCRequest(codes.POST, ".well-known", "edhoc"),
			message.URIQuery, "x"), want: true},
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

func TestProcessorSelectorDecidesWithOneLiveContext(t *testing.T) {
	selectorErr := errors.New("context A is gone")
	var contextA *Context
	var calls int
	processor, err := NewProcessor(ProcessorConfig{
		SessionContextLimit:    2,
		SessionContextLifetime: time.Minute,
		OutgoingContextSelector: func(_ message.Message, contexts []*Context) (*Context, error) {
			calls++
			for _, context := range contexts {
				if context == contextA {
					return context, nil
				}
			}
			return nil, selectorErr
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	now := time.Unix(1000, 0)
	processor.now = func() time.Time { return now }

	if contextA, err = processor.AddSessionContext(sessionConfig(1)); err != nil {
		t.Fatal(err)
	}
	now = now.Add(30 * time.Second)
	if _, err = processor.AddSessionContext(sessionConfig(2)); err != nil {
		t.Fatal(err)
	}
	now = now.Add(30 * time.Second) // A expires; only B is live

	if _, _, err = processor.ProtectRequest(message.Message{Code: codes.GET, Token: message.Token{1}}); !errors.Is(err, selectorErr) {
		t.Fatalf("ProtectRequest error = %v, want %v", err, selectorErr)
	}
	if calls != 1 {
		t.Fatalf("selector called %d times, want 1", calls)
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
	checkSessionContextsConsistent(t, processor)
	// Every one of the 200 session contexts was removed, by RemoveContext,
	// at the limit or as expired, and its sender key retired.
	if len(processor.sessionExpiry) != 0 || len(processor.retiredOrder) != 200 {
		t.Fatalf("%d session contexts kept, %d sender keys retired; want 0 and 200",
			len(processor.sessionExpiry), len(processor.retiredOrder))
	}
}

// checkSessionContextsConsistent fails unless every session context of
// processor is selectable, counted and ordered once, every context is
// indexed once by recipient and as outgoing, and no sender key is both held
// and retired. It is for processors whose contexts were never removed with
// their sender key kept, as RemoveContext keeps it for an application
// context. The caller holds processor.mu.
func checkSessionContextsConsistent(t *testing.T, processor *Processor) {
	t.Helper()
	if len(processor.outgoingContexts) != len(processor.contexts) {
		t.Fatalf("%d outgoing contexts for %d contexts", len(processor.outgoingContexts), len(processor.contexts))
	}
	indexed := 0
	for recipientID, contexts := range processor.contextsByRecipient {
		if len(contexts) == 0 {
			t.Fatalf("empty recipient index for %x", recipientID)
		}
		for _, context := range contexts {
			if processor.contexts[keyForContext(context)] != context {
				t.Fatalf("indexed context %p is not selectable", context)
			}
		}
		indexed += len(contexts)
	}
	if indexed != len(processor.contexts) {
		t.Fatalf("%d contexts indexed by recipient for %d contexts", indexed, len(processor.contexts))
	}
	seen := make(map[*Context]bool, len(processor.sessionOrder))
	for _, session := range processor.sessionOrder {
		if seen[session] {
			t.Fatalf("session context %p ordered twice", session)
		}
		seen[session] = true
		if _, ok := processor.sessionExpiry[session]; !ok {
			t.Fatalf("ordered session context %p has no expiry", session)
		}
		if processor.contexts[keyForContext(session)] != session {
			t.Fatalf("ordered session context %p is not selectable", session)
		}
	}
	if len(processor.senderContexts) != len(processor.contexts) {
		t.Fatalf("%d sender keys for %d contexts", len(processor.senderContexts), len(processor.contexts))
	}
	for fingerprint := range processor.senderContexts {
		if _, retired := processor.retiredSessions[fingerprint]; retired {
			t.Fatal("a held sender key is also retired")
		}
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

// Removing a session context that is not the oldest keeps the order of the
// others, so the limit still removes the oldest one.
func TestProcessorRemoveSessionContextKeepsOrder(t *testing.T) {
	processor, err := NewProcessor(ProcessorConfig{
		SessionContextLimit:     3,
		SessionContextLifetime:  time.Minute,
		OutgoingContextSelector: func(_ message.Message, contexts []*Context) (*Context, error) { return contexts[0], nil },
	})
	if err != nil {
		t.Fatal(err)
	}
	added := make([]*Context, 0, 4)
	for id := byte(1); id <= 3; id++ {
		context, addErr := processor.AddSessionContext(sessionConfig(id))
		if addErr != nil {
			t.Fatal(addErr)
		}
		added = append(added, context)
	}
	if err = processor.RemoveContext(added[1].RecipientID(), nil); err != nil {
		t.Fatal(err)
	}
	for id := byte(4); id <= 5; id++ {
		context, addErr := processor.AddSessionContext(sessionConfig(id))
		if addErr != nil {
			t.Fatal(addErr)
		}
		added = append(added, context)
	}
	processor.mu.RLock()
	defer processor.mu.RUnlock()
	want := []*Context{added[2], added[3], added[4]}
	if len(processor.sessionOrder) != len(want) {
		t.Fatalf("%d session contexts ordered, want %d", len(processor.sessionOrder), len(want))
	}
	for i, session := range processor.sessionOrder {
		if session != want[i] {
			t.Fatalf("session context %d is %p, want %p", i, session, want[i])
		}
	}
	checkSessionContextsConsistent(t, processor)
	if len(processor.retiredOrder) != 2 {
		t.Fatalf("%d sender keys retired, want 2", len(processor.retiredOrder))
	}
}

// RemoveExpiredSessionContexts removes the expired session contexts and
// keeps the others.
func TestProcessorRemoveExpiredSessionContexts(t *testing.T) {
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
	if _, err = processor.AddSessionContext(sessionConfig(1)); err != nil {
		t.Fatal(err)
	}
	now = now.Add(30 * time.Second)
	kept, err := processor.AddSessionContext(sessionConfig(2))
	if err != nil {
		t.Fatal(err)
	}
	now = now.Add(30 * time.Second)
	processor.RemoveExpiredSessionContexts()
	processor.mu.RLock()
	defer processor.mu.RUnlock()
	if len(processor.sessionOrder) != 1 || processor.sessionOrder[0] != kept || len(processor.retiredOrder) != 1 {
		t.Fatalf("%d session contexts, %d retired; want only the unexpired one kept",
			len(processor.sessionOrder), len(processor.retiredOrder))
	}
	checkSessionContextsConsistent(t, processor)
}

// An expired session context, which is never selected, no longer counts in
// the request overhead.
func TestProcessorMaxRequestOverheadSkipsExpiredSessionContexts(t *testing.T) {
	client, _ := pairedContexts(t, 0, 0)
	processor, err := NewProcessor(ProcessorConfig{
		Contexts:                []*Context{client},
		SessionContextLimit:     1,
		SessionContextLifetime:  time.Minute,
		OutgoingContextSelector: func(_ message.Message, contexts []*Context) (*Context, error) { return contexts[0], nil },
	})
	if err != nil {
		t.Fatal(err)
	}
	now := time.Unix(1000, 0)
	processor.now = func() time.Time { return now }
	base := processor.MaxRequestOverhead(4, false)
	cfg := sessionConfig(1)
	cfg.SenderID = bytes.Repeat([]byte{1}, 7)
	if _, err = processor.AddSessionContext(cfg); err != nil {
		t.Fatal(err)
	}
	if got := processor.MaxRequestOverhead(4, false); got <= base {
		t.Fatalf("overhead with a longer sender ID = %d, want more than %d", got, base)
	}
	now = now.Add(time.Minute)
	if got := processor.MaxRequestOverhead(4, false); got != base {
		t.Fatalf("overhead after the session context expired = %d, want %d", got, base)
	}
}

// An outgoing request with the EDHOC option or the OSCORE option is never
// sent as plaintext by the allowlist: the EDHOC option goes only together
// with the OSCORE option (RFC 9668, Section 3.2).
func TestProcessorPlaintextAllowlistOutgoingSkipsEDHOCAndOSCOREOptions(t *testing.T) {
	client, _ := pairedContexts(t, 0, 0)
	consulted := 0
	processor, err := NewProcessor(ProcessorConfig{
		Contexts: []*Context{client},
		PlaintextAllowlist: func(message.Message) bool {
			consulted++
			return true
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	request := withOption(wellKnownEDHOCRequest(codes.POST, "resource"), message.EDHOC, "")
	protected, context, _, err := processor.ProtectRequestWithContext(request)
	if err != nil {
		t.Fatal(err)
	}
	if context != client || !protected.Options.HasOption(message.OSCORE) {
		t.Fatalf("request with the EDHOC option = %+v, context %p; want it protected", protected, context)
	}
	withOSCORE := wellKnownEDHOCRequest(codes.POST, ".well-known", "edhoc")
	// The OSCORE option (9) goes before Uri-Path (11).
	withOSCORE.Options = append(message.Options{{ID: message.OSCORE}}, withOSCORE.Options...)
	if _, context, _, err = processor.ProtectRequestWithContext(withOSCORE); err == nil && context == nil {
		t.Fatal("request with the OSCORE option was sent as plaintext")
	}
	if consulted != 0 {
		t.Fatalf("allowlist consulted %d times, want 0", consulted)
	}
}

// A request to /.well-known/edhoc with the OSCORE option is not let through
// as plaintext when its context is unknown: the error is returned.
func TestProcessorPlaintextAllowlistIncomingOSCOREUnknownContext(t *testing.T) {
	_, server := pairedContexts(t, 0, 0)
	processor, err := NewProcessor(ProcessorConfig{
		Contexts:           []*Context{server},
		PlaintextAllowlist: IsWellKnownEDHOC,
	})
	if err != nil {
		t.Fatal(err)
	}
	request, _, err := peerOf(t, sessionConfig(9)).ProtectRequest(wellKnownEDHOCRequest(codes.POST, ".well-known", "edhoc"))
	if err != nil {
		t.Fatal(err)
	}
	if _, _, _, err = processor.ProcessIncomingRequest(request); !errors.Is(err, ErrNoSecurityContext) {
		t.Fatalf("request with an unknown kid error = %v, want ErrNoSecurityContext", err)
	}
}

// A session context with an ID Context is not selected by a request that
// names its ID Context once it expires.
func TestProcessorSessionContextWithIDContextExpires(t *testing.T) {
	processor, err := NewProcessor(ProcessorConfig{SessionContextLimit: 2, SessionContextLifetime: time.Minute})
	if err != nil {
		t.Fatal(err)
	}
	now := time.Unix(1000, 0)
	processor.now = func() time.Time { return now }
	for _, idContext := range [][]byte{{0x37, 0xcb}, {}} {
		cfg := sessionConfig(byte(len(idContext) + 1))
		cfg.IDContext = idContext
		added, addErr := processor.AddSessionContext(cfg)
		if addErr != nil {
			t.Fatal(addErr)
		}
		peer := peerOf(t, cfg)
		request, _, protectErr := peer.ProtectRequest(message.Message{Code: codes.GET, Token: message.Token{1}})
		if protectErr != nil {
			t.Fatal(protectErr)
		}
		if _, context, _, processErr := processor.ProcessIncomingRequest(request); processErr != nil || context != added {
			t.Fatalf("ID Context %x: context %p, error %v; want %p", idContext, context, processErr, added)
		}
		now = now.Add(time.Minute)
		request, _, protectErr = peer.ProtectRequest(message.Message{Code: codes.GET, Token: message.Token{2}})
		if protectErr != nil {
			t.Fatal(protectErr)
		}
		if _, _, _, processErr := processor.ProcessIncomingRequest(request); !errors.Is(processErr, ErrNoSecurityContext) {
			t.Fatalf("ID Context %x after expiry: error %v, want ErrNoSecurityContext", idContext, processErr)
		}
	}
}

// The sender keys of removed session contexts are kept up to the retired
// limit only: past it, the processor no longer recognizes the oldest one, so
// avoiding its reuse is up to the caller, as AddSessionContext documents.
func TestProcessorRetiredSessionKeysAreBounded(t *testing.T) {
	processor, err := NewProcessor(ProcessorConfig{SessionContextLimit: 1, SessionContextLifetime: time.Minute})
	if err != nil {
		t.Fatal(err)
	}
	retiredConfig := func(i int) ContextConfig {
		return ContextConfig{
			MasterSecret: []byte{0xee, byte(i >> 8), byte(i), 4, 5, 6, 7, 8, 9, 10, 11, 12, 13, 14, 15, 16},
			SenderID:     []byte{byte(i >> 8), byte(i)},
			RecipientID:  []byte{byte(i >> 8), byte(i), 0xff},
		}
	}
	if _, err = processor.AddSessionContext(retiredConfig(0)); err != nil {
		t.Fatal(err)
	}
	// Each one replaces the previous, so the first sender key is retired
	// first, and forgotten once minRetiredSessionKeys others are retired
	// after it.
	for i := 1; i <= minRetiredSessionKeys+1; i++ {
		if _, err = processor.AddSessionContext(retiredConfig(i)); err != nil {
			t.Fatal(err)
		}
	}
	if _, err = processor.AddSessionContext(retiredConfig(1)); !errors.Is(err, ErrInvalidContext) {
		t.Fatalf("re-adding a retired sender key within the limit: error %v, want ErrInvalidContext", err)
	}
	if _, err = processor.AddSessionContext(retiredConfig(0)); err != nil {
		t.Fatalf("re-adding a sender key past the retired limit: error %v, want it no longer recognized", err)
	}
}

func TestHasRecipientID(t *testing.T) {
	now := time.Unix(1000, 0)
	processor, err := NewProcessor(ProcessorConfig{SessionContextLimit: 4, SessionContextLifetime: time.Minute})
	if err != nil {
		t.Fatal(err)
	}
	processor.now = func() time.Time { return now }
	withIDContext := sessionConfig(2)
	withIDContext.IDContext = []byte{9}
	withIDContext.UnsafeVolatileSenderSequence = true
	withIDContext.AcceptReplayStateLoss = true
	static, err := NewContext(withIDContext)
	if err != nil {
		t.Fatal(err)
	}
	if err = processor.AddContext(static); err != nil {
		t.Fatal(err)
	}
	if _, err = processor.AddSessionContext(sessionConfig(1)); err != nil {
		t.Fatal(err)
	}
	for _, test := range []struct {
		id   []byte
		want bool
	}{
		{[]byte{1, 0xff}, true},
		{[]byte{2, 0xff}, true}, // with an ID Context
		{[]byte{1}, false},      // a Sender ID
		{[]byte{3, 0xff}, false},
		{nil, false},
	} {
		if got := processor.HasRecipientID(test.id); got != test.want {
			t.Errorf("HasRecipientID(%x) = %t, want %t", test.id, got, test.want)
		}
	}
	now = now.Add(time.Minute)
	if processor.HasRecipientID([]byte{1, 0xff}) {
		t.Error("HasRecipientID is true for an expired session context")
	}
	if err = processor.RemoveContext([]byte{2, 0xff}, []byte{9}); err != nil {
		t.Fatal(err)
	}
	if processor.HasRecipientID([]byte{2, 0xff}) {
		t.Error("HasRecipientID is true for a removed context")
	}
}

// RemoveContextInstance removes a context only while it is the one
// configured for its Recipient ID and ID Context.
func TestProcessorRemoveContextInstance(t *testing.T) {
	processor, err := NewProcessor(ProcessorConfig{SessionContextLimit: 4, SessionContextLifetime: time.Minute})
	if err != nil {
		t.Fatal(err)
	}
	added, err := processor.AddSessionContext(sessionConfig(1))
	if err != nil {
		t.Fatal(err)
	}
	if err = processor.RemoveContext(added.RecipientID(), nil); err != nil {
		t.Fatal(err)
	}
	replacementConfig := sessionConfig(2)
	replacementConfig.RecipientID = added.RecipientID()
	replacementConfig.UnsafeVolatileSenderSequence = true
	replacementConfig.AcceptReplayStateLoss = true
	replacement, err := NewContext(replacementConfig)
	if err != nil {
		t.Fatal(err)
	}
	if err = processor.AddContext(replacement); err != nil {
		t.Fatal(err)
	}
	if err = processor.RemoveContextInstance(added); !errors.Is(err, ErrNoSecurityContext) {
		t.Fatalf("RemoveContextInstance of a replaced context error = %v, want ErrNoSecurityContext", err)
	}
	if !processor.HasRecipientID(replacement.RecipientID()) {
		t.Fatal("RemoveContextInstance removed the context that replaced it")
	}
	if err = processor.RemoveContextInstance(replacement); err != nil {
		t.Fatal(err)
	}
	if processor.HasRecipientID(replacement.RecipientID()) {
		t.Fatal("RemoveContextInstance kept the configured context")
	}
	// A session context it removes is retired like one RemoveContext
	// removes: its keys cannot be added again.
	session, err := processor.AddSessionContext(sessionConfig(3))
	if err != nil {
		t.Fatal(err)
	}
	if err = processor.RemoveContextInstance(session); err != nil {
		t.Fatal(err)
	}
	if _, retired := processor.retiredSessions[session.senderContextFingerprint]; !retired {
		t.Fatal("RemoveContextInstance did not retire the session context's sender key")
	}
	if _, err = processor.AddSessionContext(sessionConfig(3)); err == nil {
		t.Fatal("AddSessionContext accepted the keys of a retired session context")
	}
	if err = processor.RemoveContextInstance(nil); !errors.Is(err, ErrNoSecurityContext) {
		t.Fatalf("RemoveContextInstance(nil) error = %v, want ErrNoSecurityContext", err)
	}
}

func TestProcessorRefusesContextGoneWhileSelectorRan(t *testing.T) {
	for _, tt := range []struct {
		name string
		gone func(t *testing.T, processor *Processor, context *Context, now *time.Time)
		want error
	}{
		{name: "still live", gone: func(*testing.T, *Processor, *Context, *time.Time) {}},
		{
			name: "removed",
			gone: func(t *testing.T, processor *Processor, context *Context, _ *time.Time) {
				if err := processor.RemoveContextInstance(context); err != nil {
					t.Error(err)
				}
			},
			want: ErrNoSecurityContext,
		},
		{
			name: "expired",
			gone: func(_ *testing.T, _ *Processor, _ *Context, now *time.Time) {
				*now = now.Add(time.Minute)
			},
			want: ErrNoSecurityContext,
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			var processor *Processor
			now := time.Unix(1000, 0)
			processor, err := NewProcessor(ProcessorConfig{
				SessionContextLimit:    1,
				SessionContextLifetime: time.Minute,
				OutgoingContextSelector: func(_ message.Message, contexts []*Context) (*Context, error) {
					tt.gone(t, processor, contexts[0], &now)
					return contexts[0], nil
				},
			})
			if err != nil {
				t.Fatal(err)
			}
			processor.now = func() time.Time { return now }
			context, err := processor.AddSessionContext(sessionConfig(1))
			if err != nil {
				t.Fatal(err)
			}
			before := context.senderSequence.next
			_, _, err = processor.ProtectRequest(message.Message{Code: codes.GET, Token: message.Token{1}})
			if !errors.Is(err, tt.want) {
				t.Fatalf("ProtectRequest error = %v, want %v", err, tt.want)
			}
			if used := context.senderSequence.next != before; used != (tt.want == nil) {
				t.Fatalf("sender sequence number used = %v", used)
			}
		})
	}
}
