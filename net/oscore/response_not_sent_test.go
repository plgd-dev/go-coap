package oscore

import (
	"errors"
	"testing"

	"github.com/plgd-dev/go-coap/v3/message"
	"github.com/plgd-dev/go-coap/v3/message/codes"
)

// A response that was certainly not sent lets an ordinary Exchange protect
// another one with its own Partial IV, but not one under the nonce of the
// request, which would reuse that nonce.
func TestExchangeResponseNotSent(t *testing.T) {
	const masterSecret = "response not sent"
	newContext := func(sender, recipient string) *Context {
		c, err := NewContext(ContextConfig{
			UnsafeVolatileSenderSequence: true,
			AcceptReplayStateLoss:        true,
			MasterSecret:                 []byte(masterSecret),
			SenderID:                     []byte(sender),
			RecipientID:                  []byte(recipient),
		})
		if err != nil {
			t.Fatal(err)
		}
		return c
	}
	client, server := newContext("client", "server"), newContext("server", "client")
	exchangeOf := func() Exchange {
		request, _, err := client.ProtectRequest(message.Message{Code: codes.GET, Token: message.Token("t")})
		if err != nil {
			t.Fatal(err)
		}
		_, exchange, err := server.UnprotectRequest(request)
		if err != nil {
			t.Fatal(err)
		}
		return exchange
	}
	response := message.Message{Code: codes.Content, Token: message.Token("t"), Payload: []byte("r")}

	exchange := exchangeOf()
	if _, err := server.ProtectResponseWithPartialIV(response, exchange); err != nil {
		t.Fatal(err)
	}
	if _, err := server.ProtectResponseWithPartialIV(response, exchange); !errors.Is(err, ErrReplay) {
		t.Fatalf("second response error = %v, want ErrReplay", err)
	}
	exchange.ResponseNotSent()
	if _, err := server.ProtectResponseWithPartialIV(response, exchange); err != nil {
		t.Fatalf("response after one not sent: %v", err)
	}

	exchange = exchangeOf()
	if _, err := server.ProtectResponse(response, exchange); err != nil {
		t.Fatal(err)
	}
	exchange.ResponseNotSent()
	if _, err := server.ProtectResponseWithPartialIV(response, exchange); !errors.Is(err, ErrReplay) {
		t.Fatalf("response after one under the request nonce error = %v, want ErrReplay", err)
	}
}
