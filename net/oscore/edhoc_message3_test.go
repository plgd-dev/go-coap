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

// TestProtectRequestEDHOCMessage3: the first request protected with a context
// that has a pending EDHOC message_3, other than a later inner block, carries
// the EDHOC option and message_3 before the ciphertext (RFC 9668, Section
// 3.2.1), and no later request does.
func TestProtectRequestEDHOCMessage3(t *testing.T) {
	message3 := []byte{0x43, 'm', '_', '3'}
	_, server := pairedContexts(t, 0, 0)
	config := ContextConfig{
		UnsafeVolatileSenderSequence: true,
		AcceptReplayStateLoss:        true,
		MasterSecret:                 mustHex(t, "0102030405060708090a0b0c0d0e0f10"),
		SenderID:                     []byte{0},
		RecipientID:                  []byte{1},
		EDHOCMessage3:                message3,
	}
	client, err := NewContext(config)
	if err != nil {
		t.Fatal(err)
	}
	// The context keeps its own copy.
	config.EDHOCMessage3[1] = 'x'
	processor, err := NewProcessor(ProcessorConfig{Contexts: []*Context{client}})
	if err != nil {
		t.Fatal(err)
	}
	pendingOverhead := processor.MaxRequestOverhead(2, false)

	request := func(options ...message.Option) message.Message {
		return message.Message{
			Code:    codes.POST,
			Token:   message.Token{1},
			Options: append(message.Options{{ID: message.URIPath, Value: []byte("r")}}, options...),
			Payload: []byte("body"),
		}
	}
	protect := func(name string, request message.Message, want bool) {
		t.Helper()
		protected, _, err := client.ProtectRequest(request)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if got := protected.Options.HasOption(message.EDHOC); got != want {
			t.Fatalf("%s: EDHOC option %t, want %t", name, got, want)
		}
		if want {
			if !bytes.HasPrefix(protected.Payload, []byte{0x43, 'm', '_', '3'}) {
				t.Fatalf("%s: payload %x does not start with message_3", name, protected.Payload)
			}
			protected.Payload = protected.Payload[len(message3):]
			protected.Options = protected.Options.Remove(message.EDHOC)
		}
		inner, _, err := server.UnprotectRequest(protected)
		if err != nil {
			t.Fatalf("%s: unprotect: %v", name, err)
		}
		if !bytes.Equal(inner.Payload, request.Payload) {
			t.Fatalf("%s: inner payload %q, want %q", name, inner.Payload, request.Payload)
		}
	}

	protect("later Block1", request(message.Option{ID: message.Block1, Value: []byte{0x16}}), false)
	for _, value := range []byte{0x0e, 0x16} {
		if _, _, err := client.ProtectRequest(request(message.Option{ID: message.QBlock1, Value: []byte{value}})); !errors.Is(err, ErrEDHOCMessage3QBlock1) {
			t.Fatalf("Q-Block1 %#x with message_3 pending: %v, want ErrEDHOCMessage3QBlock1", value, err)
		}
	}
	protect("first Block1", request(message.Option{ID: message.Block1, Value: []byte{0x0e}}), true)
	if got, want := processor.MaxRequestOverhead(2, false), pendingOverhead-uint32(len(message3)+2); got != want {
		t.Fatalf("MaxRequestOverhead after message_3 was taken = %d, want %d", got, want)
	}
	protect("second request", request(), false)
}

// TestExchangeUnsentEDHOCMessage3: a request that took the pending message_3
// but was not sent gives it back, so the next request carries it; a second
// Unsent, or one after another request has taken it, changes nothing.
func TestExchangeUnsentEDHOCMessage3(t *testing.T) {
	client, err := NewContext(ContextConfig{
		UnsafeVolatileSenderSequence: true,
		AcceptReplayStateLoss:        true,
		MasterSecret:                 mustHex(t, "0102030405060708090a0b0c0d0e0f10"),
		SenderID:                     []byte{0},
		RecipientID:                  []byte{1},
		EDHOCMessage3:                []byte{0x41, 3},
	})
	if err != nil {
		t.Fatal(err)
	}
	request := message.Message{Code: codes.GET, Token: message.Token{1}}
	protect := func(name string, want bool) Exchange {
		t.Helper()
		protected, exchange, err := client.ProtectRequest(request)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if got := protected.Options.HasOption(message.EDHOC); got != want {
			t.Fatalf("%s: EDHOC option %t, want %t", name, got, want)
		}
		return exchange
	}
	unsent := protect("first", true)
	unsent.Unsent()
	sent := protect("after Unsent", true)
	unsent.Unsent()
	protect("after a second Unsent", false)
	sent.Unsent()
	taken := protect("given back again", true)
	sent.Unsent()
	protect("Unsent after another request took it", false)
	taken.Unsent()
	protect("given back by the last taker", true)
	Exchange{}.Unsent()
}

// TestExchangeUnprotectedResponseEDHOCMessage3: an unprotected 4.xx or 5.xx
// to the request that carried message_3 removes its session context, but
// neither another code nor an error after a verified protected response does.
func TestExchangeUnprotectedResponseEDHOCMessage3(t *testing.T) {
	_, server := pairedContexts(t, 0, 0)
	newSession := func(t *testing.T) (*Processor, *Context) {
		t.Helper()
		processor, err := NewProcessor(ProcessorConfig{SessionContextLimit: 4, SessionContextLifetime: time.Hour})
		if err != nil {
			t.Fatal(err)
		}
		client, err := processor.AddSessionContext(ContextConfig{
			MasterSecret:  mustHex(t, "0102030405060708090a0b0c0d0e0f10"),
			SenderID:      []byte{0},
			RecipientID:   []byte{1},
			EDHOCMessage3: []byte{0x41, 3},
		})
		if err != nil {
			t.Fatal(err)
		}
		return processor, client
	}
	request := message.Message{Code: codes.GET, Token: message.Token{1}}

	t.Run("5.00 removes", func(t *testing.T) {
		processor, client := newSession(t)
		_, exchange, err := client.ProtectRequest(request)
		if err != nil {
			t.Fatal(err)
		}
		if exchange.UnprotectedResponse(codes.Changed) || !processor.HasRecipientID([]byte{1}) {
			t.Fatal("an unprotected 2.04 removed the context")
		}
		if !exchange.UnprotectedResponse(codes.InternalServerError) || processor.HasRecipientID([]byte{1}) {
			t.Fatal("an unprotected 5.00 did not remove the context")
		}
		if exchange.UnprotectedResponse(codes.InternalServerError) {
			t.Fatal("a second unprotected 5.00 reported that it ended the context")
		}
	})
	t.Run("after a verified response", func(t *testing.T) {
		processor, client := newSession(t)
		protected, exchange, err := client.ProtectRequest(request)
		if err != nil {
			t.Fatal(err)
		}
		protected.Payload = protected.Payload[2:]
		protected.Options = protected.Options.Remove(message.EDHOC)
		_, serverExchange, err := server.UnprotectRequest(protected)
		if err != nil {
			t.Fatal(err)
		}
		response, err := server.ProtectResponse(message.Message{Code: codes.Content, Token: request.Token}, serverExchange)
		if err != nil {
			t.Fatal(err)
		}
		if _, err = client.UnprotectResponse(response, exchange); err != nil {
			t.Fatal(err)
		}
		if exchange.UnprotectedResponse(codes.BadRequest) || !processor.HasRecipientID([]byte{1}) {
			t.Fatal("an unprotected 4.00 after a verified response removed the context")
		}
	})
	// The request that carried message_3 is still open when another request
	// with the context gets a verified response: the server has the context,
	// so an unprotected error, which may be spoofed or come from a proxy,
	// does not remove it.
	t.Run("after a verified response to another request", func(t *testing.T) {
		processor, client := newSession(t)
		_, carrying, err := client.ProtectRequest(request)
		if err != nil {
			t.Fatal(err)
		}
		other := message.Message{Code: codes.GET, Token: message.Token{2}}
		protected, exchange, err := client.ProtectRequest(other)
		if err != nil {
			t.Fatal(err)
		}
		if protected.Options.HasOption(message.EDHOC) {
			t.Fatal("the second request carries message_3")
		}
		_, serverExchange, err := server.UnprotectRequest(protected)
		if err != nil {
			t.Fatal(err)
		}
		response, err := server.ProtectResponse(message.Message{Code: codes.Content, Token: other.Token}, serverExchange)
		if err != nil {
			t.Fatal(err)
		}
		if _, err = client.UnprotectResponse(response, exchange); err != nil {
			t.Fatal(err)
		}
		if carrying.UnprotectedResponse(codes.GatewayTimeout) || !processor.HasRecipientID([]byte{1}) {
			t.Fatal("an unprotected 5.04 removed a context the server has confirmed")
		}
	})
	// A request of the peer that verifies with the context also shows that
	// the peer holds it.
	t.Run("after a verified request of the peer", func(t *testing.T) {
		processor, client := newSession(t)
		_, carrying, err := client.ProtectRequest(request)
		if err != nil {
			t.Fatal(err)
		}
		protected, _, err := server.ProtectRequest(message.Message{Code: codes.GET, Token: message.Token{3}})
		if err != nil {
			t.Fatal(err)
		}
		if _, _, err = client.UnprotectRequest(protected); err != nil {
			t.Fatal(err)
		}
		if carrying.UnprotectedResponse(codes.BadRequest) || !processor.HasRecipientID([]byte{1}) {
			t.Fatal("an unprotected 4.00 removed a context the peer used")
		}
	})
}

// TestExchangeUnprotectedResponseRacesVerifiedResponse: an unprotected error
// to the request that carried message_3 and a verified response to another
// request race; the context is removed only if the error came first, and a
// response that verifies after that does not count.
func TestExchangeUnprotectedResponseRacesVerifiedResponse(t *testing.T) {
	for range 50 {
		_, server := pairedContexts(t, 0, 0)
		processor, err := NewProcessor(ProcessorConfig{SessionContextLimit: 4, SessionContextLifetime: time.Hour})
		if err != nil {
			t.Fatal(err)
		}
		client, err := processor.AddSessionContext(ContextConfig{
			MasterSecret:  mustHex(t, "0102030405060708090a0b0c0d0e0f10"),
			SenderID:      []byte{0},
			RecipientID:   []byte{1},
			EDHOCMessage3: []byte{0x41, 3},
		})
		if err != nil {
			t.Fatal(err)
		}
		_, carrying, err := client.ProtectRequest(message.Message{Code: codes.GET, Token: message.Token{1}})
		if err != nil {
			t.Fatal(err)
		}
		other := message.Message{Code: codes.GET, Token: message.Token{2}}
		protected, exchange, err := client.ProtectRequest(other)
		if err != nil {
			t.Fatal(err)
		}
		_, serverExchange, err := server.UnprotectRequest(protected)
		if err != nil {
			t.Fatal(err)
		}
		response, err := server.ProtectResponse(message.Message{Code: codes.Content, Token: other.Token}, serverExchange)
		if err != nil {
			t.Fatal(err)
		}
		var wg sync.WaitGroup
		var ended bool
		wg.Add(2)
		go func() {
			defer wg.Done()
			ended = carrying.UnprotectedResponse(codes.BadRequest)
		}()
		go func() {
			defer wg.Done()
			_, _ = client.UnprotectResponse(response, exchange)
		}()
		wg.Wait()
		if ended == processor.HasRecipientID([]byte{1}) {
			t.Fatalf("ended %t, but the context is still in the processor: %t", ended, !ended)
		}
		if ended && client.peerState.Load() != peerEnded || !ended && client.peerState.Load() != peerConfirmed {
			t.Fatalf("ended %t, peer state %d", ended, client.peerState.Load())
		}
	}
}

// TestProtectRequestEDHOCCombinedPayloadTooLarge: a request whose combined
// payload, message_3 and the OSCORE payload, would exceed MaxUnfragmentedSize
// fails without taking message_3 (RFC 9668, Section 3.2.2, Step 3.1), and the
// next request carries it.
func TestProtectRequestEDHOCCombinedPayloadTooLarge(t *testing.T) {
	message3 := bytes.Repeat([]byte{3}, 64)
	client, err := NewContext(ContextConfig{
		UnsafeVolatileSenderSequence: true,
		AcceptReplayStateLoss:        true,
		MasterSecret:                 mustHex(t, "0102030405060708090a0b0c0d0e0f10"),
		SenderID:                     []byte{0},
		RecipientID:                  []byte{1},
		EDHOCMessage3:                message3,
	})
	if err != nil {
		t.Fatal(err)
	}
	large := message.Message{
		Code:    codes.POST,
		Token:   message.Token{1},
		Payload: make([]byte, MaxUnfragmentedSize-len(message3)),
	}
	if _, _, err = client.ProtectRequest(large); !errors.Is(err, ErrEDHOCCombinedPayloadTooLarge) {
		t.Fatalf("combined payload over the limit: %v, want ErrEDHOCCombinedPayloadTooLarge", err)
	}
	if got := client.pendingEDHOCMessage3Size(); got != len(message3) {
		t.Fatalf("pending message_3 size %d, want %d", got, len(message3))
	}
	// The same payload without message_3 is not limited here.
	protected, _, err := client.ProtectRequest(message.Message{Code: codes.POST, Token: message.Token{2}, Payload: []byte("small")})
	if err != nil {
		t.Fatal(err)
	}
	if !protected.Options.HasOption(message.EDHOC) || !bytes.HasPrefix(protected.Payload, message3) {
		t.Fatal("the next request does not carry message_3")
	}
	if _, _, err = client.ProtectRequest(large); err != nil {
		t.Fatalf("a large request without message_3: %v", err)
	}
}

// TestProcessorHasPendingEDHOCMessage3 reports a pending message_3 of an
// outgoing context until a request takes it.
func TestProcessorHasPendingEDHOCMessage3(t *testing.T) {
	processor, err := NewProcessor(ProcessorConfig{SessionContextLimit: 4, SessionContextLifetime: time.Hour})
	if err != nil {
		t.Fatal(err)
	}
	if processor.HasPendingEDHOCMessage3() {
		t.Fatal("an empty processor has a pending message_3")
	}
	client, err := processor.AddSessionContext(ContextConfig{
		MasterSecret:  mustHex(t, "0102030405060708090a0b0c0d0e0f10"),
		SenderID:      []byte{0},
		RecipientID:   []byte{1},
		EDHOCMessage3: []byte{0x41, 3},
	})
	if err != nil {
		t.Fatal(err)
	}
	if !processor.HasPendingEDHOCMessage3() {
		t.Fatal("the pending message_3 is not reported")
	}
	if _, _, err = client.ProtectRequest(message.Message{Code: codes.GET, Token: message.Token{1}}); err != nil {
		t.Fatal(err)
	}
	if processor.HasPendingEDHOCMessage3() {
		t.Fatal("message_3 is reported after a request took it")
	}
}
