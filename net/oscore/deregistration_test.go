package oscore

import (
	"context"
	"errors"
	"testing"

	"github.com/plgd-dev/go-coap/v3/internal/oscoreregistration"
	"github.com/plgd-dev/go-coap/v3/message"
	"github.com/plgd-dev/go-coap/v3/message/codes"
)

// TestDeregistrationIsProtectedWithContextOfRegistration: the deregistration
// of a protected registration is protected with the context of that
// registration, without asking the selector or the allowlist, also after it
// waited for the answer to EDHOC message_3, and with no other context once
// that one is removed.
func TestDeregistrationIsProtectedWithContextOfRegistration(t *testing.T) {
	contextA := newEDHOCMessage3TestContext(t)
	contextB := newTestContext(t, []byte{2}, []byte{3})
	processor, err := NewProcessor(ProcessorConfig{
		Contexts: []*Context{contextA, contextB},
		OutgoingContextSelector: func(message.Message, []*Context) (*Context, error) {
			t.Error("the selector was asked")
			return contextB, nil
		},
		PlaintextAllowlist: func(message.Message) bool {
			t.Error("the allowlist was asked")
			return true
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	record := &oscoreregistration.Record{}
	oscoreregistration.Protected(record, contextA)
	ctx := oscoreregistration.ForDeregistration(context.Background(), record)
	protect := func(wait EDHOCMessage3Wait) (*Context, error) {
		_, selected, _, protectErr := processor.ProtectRequestWithContextWhenReady(ctx,
			message.Message{Code: codes.GET, Token: message.Token{2}}, wait)
		return selected, protectErr
	}

	// Another request takes message_3 of A and is answered during the wait.
	if _, _, err = contextA.ProtectRequest(message.Message{Code: codes.GET, Token: message.Token{1}}); err != nil {
		t.Fatal(err)
	}
	waits := 0
	selected, err := protect(EDHOCMessage3Wait{
		BeforeWait: func() func() {
			waits++
			contextA.endEDHOCMessage3Wait(nil)
			return func() {}
		},
	})
	if err != nil || selected != contextA {
		t.Fatalf("protected with context %p, error %v, want A %p", selected, err, contextA)
	}
	if waits != 1 {
		t.Fatalf("the request waited %d times, want 1", waits)
	}

	refused := errors.New("refused")
	_, err = protect(EDHOCMessage3Wait{
		CheckContext: func(checked *Context) error {
			if checked != contextA {
				t.Errorf("checked context %p, want A %p", checked, contextA)
			}
			return refused
		},
	})
	if !errors.Is(err, refused) {
		t.Fatalf("error = %v, want that of CheckContext", err)
	}

	if err = processor.RemoveContextInstance(contextA); err != nil {
		t.Fatal(err)
	}
	if _, err = protect(EDHOCMessage3Wait{}); !errors.Is(err, ErrNoSecurityContext) {
		t.Fatalf("error = %v, want ErrNoSecurityContext", err)
	}
}
