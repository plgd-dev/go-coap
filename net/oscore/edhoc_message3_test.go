package oscore

import (
	"bytes"
	"context"
	"errors"
	"sync"
	"sync/atomic"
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
	if _, _, err := client.ProtectRequest(request()); !errors.Is(err, ErrEDHOCMessage3InFlight) {
		t.Fatalf("second request while message_3 is in flight: %v, want ErrEDHOCMessage3InFlight", err)
	}
	// A message of the server verified: it has the context.
	client.confirmPeer()
	protect("second request", request(), false)
}

// TestExchangeUnsentEDHOCMessage3: a request that took the pending message_3
// but was not sent gives it back, so the next request carries it; a second
// Unsent, or one after another request has taken it, changes nothing, and
// another request is held back while message_3 is in flight.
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
	held := func(name string) {
		t.Helper()
		if _, _, err := client.ProtectRequest(request); !errors.Is(err, ErrEDHOCMessage3InFlight) {
			t.Fatalf("%s: %v, want ErrEDHOCMessage3InFlight", name, err)
		}
	}
	unsent := protect("first", true)
	unsent.Unsent()
	sent := protect("after Unsent", true)
	unsent.Unsent()
	held("after a second Unsent")
	sent.Unsent()
	taken := protect("given back again", true)
	sent.Unsent()
	held("Unsent after another request took it")
	taken.Unsent()
	protect("given back by the last taker", true)
	Exchange{}.Unsent()
}

// edhocErrorOptions are the options of a response that carries an EDHOC
// error message (RFC 9668, Section 3.3.1).
var edhocErrorOptions = message.Options{{ID: message.ContentFormat, Value: []byte{byte(message.AppEDHOCCBORSeq)}}}

// TestExchangeUnprotectedResponseEDHOCMessage3: an unprotected 5.xx, or a
// 4.xx with an EDHOC error message, to the request that carried message_3
// removes its session context, but neither another code, a 4.xx without an
// EDHOC error message, which a server sends when only OSCORE processing
// failed and it holds the context, nor an error after a verified protected
// response does.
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
		if exchange.UnprotectedResponse(codes.Changed, nil) || !processor.HasRecipientID([]byte{1}) {
			t.Fatal("an unprotected 2.04 removed the context")
		}
		if !exchange.UnprotectedResponse(codes.InternalServerError, nil) || processor.HasRecipientID([]byte{1}) {
			t.Fatal("an unprotected 5.00 did not remove the context")
		}
		if exchange.UnprotectedResponse(codes.InternalServerError, nil) {
			t.Fatal("a second unprotected 5.00 reported that it ended the context")
		}
	})
	t.Run("4.xx removes only with an EDHOC error message", func(t *testing.T) {
		processor, client := newSession(t)
		_, exchange, err := client.ProtectRequest(request)
		if err != nil {
			t.Fatal(err)
		}
		cbor := message.Options{{ID: message.ContentFormat, Value: []byte{byte(message.AppCBOR)}}}
		for _, code := range []codes.Code{codes.BadRequest, codes.Unauthorized, codes.BadOption} {
			if exchange.UnprotectedResponse(code, nil) || exchange.UnprotectedResponse(code, cbor) || !processor.HasRecipientID([]byte{1}) {
				t.Fatalf("an unprotected %v without an EDHOC error message removed the context", code)
			}
		}
		if !exchange.UnprotectedResponse(codes.BadRequest, edhocErrorOptions) || processor.HasRecipientID([]byte{1}) {
			t.Fatal("an unprotected 4.00 with an EDHOC error message did not remove the context")
		}
	})
	// A 4.13 refuses an Outer Block-wise upload before the server has
	// reassembled message_3, so the server never made the context.
	t.Run("other 4.xx removes", func(t *testing.T) {
		processor, client := newSession(t)
		_, exchange, err := client.ProtectRequest(request)
		if err != nil {
			t.Fatal(err)
		}
		if !exchange.UnprotectedResponse(codes.RequestEntityTooLarge, nil) || processor.HasRecipientID([]byte{1}) {
			t.Fatal("an unprotected 4.13 did not remove the context")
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
		if exchange.UnprotectedResponse(codes.BadRequest, edhocErrorOptions) || !processor.HasRecipientID([]byte{1}) {
			t.Fatal("an unprotected 4.00 after a verified response removed the context")
		}
	})
	// While the request that carried message_3 is open, another request is
	// held back: sent before it, it could reach the server before the server
	// has the context. An unprotected 4.01, which a server sends when only
	// OSCORE processing failed, answers the request: the other request can
	// go, and the context stays.
	t.Run("another request is held back until an answer", func(t *testing.T) {
		processor, client := newSession(t)
		_, carrying, err := client.ProtectRequest(request)
		if err != nil {
			t.Fatal(err)
		}
		other := message.Message{Code: codes.GET, Token: message.Token{2}}
		_, _, err = client.ProtectRequest(other)
		var inFlight *EDHOCMessage3InFlightError
		if !errors.As(err, &inFlight) {
			t.Fatalf("the other request: %v, want EDHOCMessage3InFlightError", err)
		}
		select {
		case <-inFlight.Done():
			t.Fatal("Done is closed before the request is answered")
		default:
		}
		if carrying.UnprotectedResponse(codes.Unauthorized, nil) || !processor.HasRecipientID([]byte{1}) {
			t.Fatal("an unprotected 4.01 removed the context")
		}
		select {
		case <-inFlight.Done():
		default:
			t.Fatal("Done is not closed after the request was answered")
		}
		protected, _, err := client.ProtectRequest(other)
		if err != nil {
			t.Fatal(err)
		}
		if protected.Options.HasOption(message.EDHOC) {
			t.Fatal("the other request carries message_3")
		}
	})
	t.Run("another request is held back until the request is abandoned", func(t *testing.T) {
		_, client := newSession(t)
		_, carrying, err := client.ProtectRequest(request)
		if err != nil {
			t.Fatal(err)
		}
		other := message.Message{Code: codes.GET, Token: message.Token{2}}
		ctx, cancel := context.WithCancel(context.Background())
		carrying.AbandonWhenDone(ctx)
		if _, _, err = client.ProtectRequest(other); !errors.Is(err, ErrEDHOCMessage3InFlight) {
			t.Fatalf("the other request: %v, want ErrEDHOCMessage3InFlight", err)
		}
		processor := client.sessionProcessor
		done := make(chan error, 1)
		go func() {
			waitCtx, waitCancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer waitCancel()
			_, _, _, waitErr := processor.ProtectRequestWithContextWhenReady(waitCtx, other, EDHOCMessage3Wait{})
			done <- waitErr
		}()
		select {
		case err = <-done:
			t.Fatalf("the other request was not held back: %v", err)
		case <-time.After(50 * time.Millisecond):
		}
		cancel()
		if err = <-done; err != nil {
			t.Fatal(err)
		}
		protected, _, err := client.ProtectRequest(message.Message{Code: codes.GET, Token: message.Token{3}})
		if err != nil {
			t.Fatal(err)
		}
		if protected.Options.HasOption(message.EDHOC) {
			t.Fatal("the other request carries message_3")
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
		if carrying.UnprotectedResponse(codes.BadRequest, edhocErrorOptions) || !processor.HasRecipientID([]byte{1}) {
			t.Fatal("an unprotected 4.00 removed a context the peer used")
		}
	})
}

// TestExchangeUnprotectedResponseRacesVerifiedResponse: an EDHOC error
// message to the request that carried message_3 and a verified request of
// the peer race; the context is removed only if the error came first, and a
// request that verifies after that does not count.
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
		peerRequest, _, err := server.ProtectRequest(message.Message{Code: codes.GET, Token: message.Token{2}})
		if err != nil {
			t.Fatal(err)
		}
		var wg sync.WaitGroup
		var ended bool
		wg.Add(2)
		go func() {
			defer wg.Done()
			ended = carrying.UnprotectedResponse(codes.BadRequest, edhocErrorOptions)
		}()
		go func() {
			defer wg.Done()
			_, _, _ = client.UnprotectRequest(peerRequest)
		}()
		wg.Wait()
		if ended == processor.HasRecipientID([]byte{1}) {
			t.Fatalf("ended %t, but the context is still in the processor: %t", ended, !ended)
		}
		if ended && client.peerState.Load() != peerEnded || !ended && client.peerState.Load() != peerConfirmed {
			t.Fatalf("ended %t, peer state %d", ended, client.peerState.Load())
		}
		if client.edhocMessage3Busy.Load() != nil {
			t.Fatal("requests are still held back after the request was answered")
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
	client.confirmPeer()
	if _, _, err = client.ProtectRequest(large); err != nil {
		t.Fatalf("a large request without message_3: %v", err)
	}
}

// TestProcessorHasPendingEDHOCMessage3 reports a pending message_3 of an
// outgoing context until the request that took it is answered: until then it
// can be given back.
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
	_, exchange, err := client.ProtectRequest(message.Message{Code: codes.GET, Token: message.Token{1}})
	if err != nil {
		t.Fatal(err)
	}
	if !processor.HasPendingEDHOCMessage3() {
		t.Fatal("message_3 is not reported while the request that took it may give it back")
	}
	exchange.Abandoned()
	if processor.HasPendingEDHOCMessage3() {
		t.Fatal("message_3 is reported after the request that took it was abandoned")
	}
}

// TestEDHOCMessage3TakeAndGiveBackRace: while no message of the peer has
// verified, a request either carries message_3 or is held back, also when it
// races with the request that took message_3 giving it back (Unsent); none is
// sent without message_3 before the server can have the context.
func TestEDHOCMessage3TakeAndGiveBackRace(t *testing.T) {
	request := message.Message{Code: codes.GET, Token: message.Token{1}}
	for range 2000 {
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
		results := make(chan error, 3)
		var carried atomic.Int32
		var wg sync.WaitGroup
		var taken Exchange
		takenSet := make(chan struct{})
		protect := func() {
			defer wg.Done()
			protected, exchange, err := client.ProtectRequest(request)
			if err == nil && protected.Options.HasOption(message.EDHOC) {
				if carried.Add(1) == 1 {
					taken = exchange
					close(takenSet)
				}
				return
			}
			if err == nil {
				err = errors.New("a request was sent without message_3 and not held back")
			}
			if !errors.Is(err, ErrEDHOCMessage3InFlight) {
				results <- err
			}
		}
		wg.Add(3)
		go protect()
		go protect()
		go func() {
			defer wg.Done()
			<-takenSet
			taken.Unsent()
			wg.Add(1)
			protect()
		}()
		wg.Wait()
		close(results)
		for err := range results {
			t.Fatal(err)
		}
	}
}

// TestEDHOCMessage3WaitHooks: ProtectRequestWithContextWhenReady calls
// BeforeWait before it waits and the function it returns after, and ends the
// wait when Done is closed.
func TestEDHOCMessage3WaitHooks(t *testing.T) {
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
	if _, _, err = client.ProtectRequest(message.Message{Code: codes.GET, Token: message.Token{1}}); err != nil {
		t.Fatal(err)
	}
	var before, after atomic.Int32
	done := make(chan struct{})
	result := make(chan error, 1)
	go func() {
		_, _, _, waitErr := processor.ProtectRequestWithContextWhenReady(context.Background(), message.Message{Code: codes.GET, Token: message.Token{2}}, EDHOCMessage3Wait{
			Done: done,
			BeforeWait: func() func() {
				before.Add(1)
				return func() { after.Add(1) }
			},
		})
		result <- waitErr
	}()
	select {
	case err = <-result:
		t.Fatalf("the request was not held back: %v", err)
	case <-time.After(50 * time.Millisecond):
	}
	if before.Load() != 1 || after.Load() != 0 {
		t.Fatalf("BeforeWait called %d times, afterWait %d times, while waiting", before.Load(), after.Load())
	}
	close(done)
	if err = <-result; !errors.Is(err, ErrEDHOCMessage3InFlight) {
		t.Fatalf("the wait ended by Done: %v, want ErrEDHOCMessage3InFlight", err)
	}
	if after.Load() != 1 {
		t.Fatalf("afterWait called %d times after the wait", after.Load())
	}
}

// newEDHOCMessage3TestContext returns a context with a pending EDHOC
// message_3.
func newEDHOCMessage3TestContext(t *testing.T) *Context {
	t.Helper()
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
	return client
}

// TestEDHOCMessage3LateEndKeepsLaterWait: the end of the wait for a request
// that carried message_3, such as its abandonment that read the request as a
// carrier before Unsent gave message_3 back, does not end the wait for a
// later request that took message_3 since.
func TestEDHOCMessage3LateEndKeepsLaterWait(t *testing.T) {
	client := newEDHOCMessage3TestContext(t)
	request := message.Message{Code: codes.GET, Token: message.Token{1}}
	_, first, err := client.ProtectRequest(request)
	if err != nil {
		t.Fatal(err)
	}
	firstWait, carried := first.edhocMessage3Wait()
	if !carried {
		t.Fatal("the first request did not carry message_3")
	}
	first.Unsent()
	if protected, _, err := client.ProtectRequest(request); err != nil || !protected.Options.HasOption(message.EDHOC) {
		t.Fatalf("the request after Unsent did not carry message_3: %v", err)
	}
	client.endEDHOCMessage3Wait(firstWait)
	if _, _, err := client.ProtectRequest(request); !errors.Is(err, ErrEDHOCMessage3InFlight) {
		t.Fatalf("%v, want ErrEDHOCMessage3InFlight: the late end released the wait for the later request", err)
	}
}

// afterFuncRecordingContext records the callbacks context.AfterFunc
// registers with it and unregisters, and never ends.
type afterFuncRecordingContext struct {
	context.Context
	done       chan struct{}
	registered atomic.Int32
	stopped    atomic.Int32
}

func newAfterFuncRecordingContext() *afterFuncRecordingContext {
	return &afterFuncRecordingContext{Context: context.Background(), done: make(chan struct{})}
}

func (c *afterFuncRecordingContext) Done() <-chan struct{} { return c.done }

func (c *afterFuncRecordingContext) AfterFunc(func()) func() bool {
	c.registered.Add(1)
	return func() bool { return c.stopped.Add(1) == 1 }
}

// TestAbandonWhenDoneUnregistersOnceWaitEnds: the callback AbandonWhenDone
// registers with a context that outlives the request, such as that of a
// connection, is unregistered once the wait for the request ends, however it
// ends, and none is registered after that.
func TestAbandonWhenDoneUnregistersOnceWaitEnds(t *testing.T) {
	for _, test := range []struct {
		name string
		end  func(client *Context, exchange Exchange)
	}{
		{name: "not sent", end: func(_ *Context, exchange Exchange) { exchange.Unsent() }},
		{name: "abandoned", end: func(_ *Context, exchange Exchange) { exchange.Abandoned() }},
		{name: "answered", end: func(_ *Context, exchange Exchange) {
			exchange.UnprotectedResponse(codes.BadRequest, nil)
		}},
		{name: "peer confirmed", end: func(client *Context, _ Exchange) { client.confirmPeer() }},
	} {
		t.Run(test.name, func(t *testing.T) {
			client := newEDHOCMessage3TestContext(t)
			_, exchange, err := client.ProtectRequest(message.Message{Code: codes.GET, Token: message.Token{1}})
			if err != nil {
				t.Fatal(err)
			}
			connection := newAfterFuncRecordingContext()
			exchange.AbandonWhenDone(connection)
			if connection.registered.Load() != 1 || connection.stopped.Load() != 0 {
				t.Fatalf("registered %d, stopped %d before the wait ended", connection.registered.Load(), connection.stopped.Load())
			}
			test.end(client, exchange)
			if connection.stopped.Load() != 1 {
				t.Fatalf("stopped %d times after the wait ended, want 1", connection.stopped.Load())
			}
			exchange.AbandonWhenDone(connection)
			if connection.registered.Load() != 1 {
				t.Fatalf("registered %d times after the wait ended, want 1", connection.registered.Load())
			}
		})
	}
}

// TestEDHOCMessage3WaitKeepsSelectedContext: a request held back behind the
// EDHOC message_3 of context A is not protected with context B when A is
// removed or expires while it waits and only B is left. Without a selector it fails
// with ErrNoSecurityContext; with one, the selector decides again. When A is
// kept and B is added during the wait, the request goes out with A instead
// of failing with ErrAmbiguousContext.
func TestEDHOCMessage3WaitKeepsSelectedContext(t *testing.T) {
	selectorErr := errors.New("context A is gone")
	tests := []struct {
		name     string
		remove   bool
		expire   bool
		addB     bool
		selector bool
		wantErr  error
	}{
		{name: "without selector, A kept", wantErr: nil},
		{name: "without selector, A kept, B added", addB: true, wantErr: nil},
		{name: "without selector, A removed", remove: true, addB: true, wantErr: ErrNoSecurityContext},
		{name: "without selector, A expired", expire: true, addB: true, wantErr: ErrNoSecurityContext},
		{name: "with selector, A removed", remove: true, addB: true, selector: true, wantErr: selectorErr},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var contextA *Context
			cfg := ProcessorConfig{SessionContextLimit: 4, SessionContextLifetime: time.Hour}
			if tt.selector {
				cfg.OutgoingContextSelector = func(_ message.Message, contexts []*Context) (*Context, error) {
					for _, context := range contexts {
						if context == contextA {
							return context, nil
						}
					}
					return nil, selectorErr
				}
			}
			processor, err := NewProcessor(cfg)
			if err != nil {
				t.Fatal(err)
			}
			now := time.Now()
			processor.now = func() time.Time { return now }
			configA := sessionConfig(1)
			configA.EDHOCMessage3 = []byte{0x41, 3}
			if contextA, err = processor.AddSessionContext(configA); err != nil {
				t.Fatal(err)
			}
			// The first request takes message_3 of A.
			if _, _, err = contextA.ProtectRequest(message.Message{Code: codes.GET, Token: message.Token{1}}); err != nil {
				t.Fatal(err)
			}
			waits := 0
			_, selected, _, err := processor.ProtectRequestWithContextWhenReady(context.Background(), message.Message{Code: codes.GET, Token: message.Token{2}}, EDHOCMessage3Wait{
				BeforeWait: func() func() {
					waits++
					if tt.expire {
						now = now.Add(2 * cfg.SessionContextLifetime)
					}
					if tt.remove {
						if removeErr := processor.RemoveContextInstance(contextA); removeErr != nil {
							t.Errorf("RemoveContextInstance: %v", removeErr)
						}
					}
					if tt.addB {
						if _, addErr := processor.AddSessionContext(sessionConfig(2)); addErr != nil {
							t.Errorf("AddSessionContext: %v", addErr)
						}
					}
					// The request that carried message_3 is answered.
					contextA.endEDHOCMessage3Wait(nil)
					return func() {}
				},
			})
			if !errors.Is(err, tt.wantErr) {
				t.Fatalf("ProtectRequestWithContextWhenReady error = %v, want %v", err, tt.wantErr)
			}
			if waits != 1 {
				t.Fatalf("the request waited %d times, want 1", waits)
			}
			if tt.wantErr == nil && selected != contextA {
				t.Fatalf("protected with context %p, want A %p", selected, contextA)
			}
		})
	}
}
