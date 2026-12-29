package oscore

import (
	"testing"

	"github.com/plgd-dev/go-coap/v3/message"
	"github.com/plgd-dev/go-coap/v3/message/codes"
	"github.com/stretchr/testify/require"
)

// TestResponseNonceAfterReplayStateLoss: a server whose replay window does not
// survive a restart may answer a request again. When it is known that its sender
// sequence goes on, the two responses do not have the same nonce.
func TestResponseNonceAfterReplayStateLoss(t *testing.T) {
	secret := mustHex(t, "0102030405060708090a0b0c0d0e0f10")
	sequence := &testSenderSequenceStore{}
	for _, tt := range []struct {
		name string
		// configure configures the server that starts for the given time.
		configure func(cfg *ContextConfig, start int)
		// accepted reports that the server answers the request again after
		// its restart, and ownNonce that its responses do not use the nonce
		// of the request.
		accepted, ownNonce bool
	}{
		{
			name: "sender sequence store", accepted: true, ownNonce: true,
			configure: func(cfg *ContextConfig, _ int) {
				cfg.AcceptReplayStateLoss = true
				cfg.SenderSequenceStore = sequence
			},
		},
		{
			name: "restored sender sequence number", accepted: true, ownNonce: true,
			configure: func(cfg *ContextConfig, start int) {
				cfg.AcceptReplayStateLoss = true
				cfg.UnsafeVolatileSenderSequence = true
				cfg.FreshResponsePartialIV = true
				cfg.SenderSequenceNumber = uint64(start - 1)
			},
		},
		{
			// The application may not know that responses use numbers.
			name: "sender sequence number alone", accepted: true,
			configure: func(cfg *ContextConfig, _ int) {
				cfg.AcceptReplayStateLoss = true
				cfg.UnsafeVolatileSenderSequence = true
				cfg.SenderSequenceNumber = 10
			},
		},
		{
			name: "volatile sender sequence", accepted: true,
			configure: func(cfg *ContextConfig, _ int) {
				cfg.AcceptReplayStateLoss = true
				cfg.UnsafeVolatileSenderSequence = true
			},
		},
		{
			name: "Echo recovery",
			configure: func(cfg *ContextConfig, start int) {
				cfg.AcceptReplayStateLoss = true
				cfg.RequireEchoRecovery = start > 1
				cfg.SenderSequenceStore = sequence
			},
			ownNonce: true,
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			// The exchange of each client awaits the response to the same
			// request, as if the response before the restart was lost.
			protect := func() (*Context, message.Message, Exchange) {
				client, err := NewContext(ContextConfig{
					MasterSecret: secret, SenderID: []byte{0}, RecipientID: []byte{1},
					UnsafeVolatileSenderSequence: true, AcceptReplayStateLoss: true,
				})
				require.NoError(t, err)
				request, exchange, err := client.ProtectRequest(message.Message{Code: codes.GET, Token: message.Token{1}})
				require.NoError(t, err)
				return client, request, exchange
			}

			var partialIVs [][]byte
			for start := 1; start <= 2; start++ {
				cfg := ContextConfig{MasterSecret: secret, SenderID: []byte{1}, RecipientID: []byte{0}}
				tt.configure(&cfg, start)
				client, request, clientExchange := protect()
				server, err := NewContext(cfg)
				require.NoError(t, err)
				_, exchange, err := server.UnprotectRequest(request)
				if start == 2 && !tt.accepted {
					require.Error(t, err)
					break
				}
				require.NoError(t, err)
				want := []byte{'r', byte(start)}
				response := message.Message{Code: codes.Content, Token: request.Token, Payload: want}
				protected, err := server.ProtectResponse(response, exchange)
				require.NoError(t, err)
				_, err = server.ProtectResponse(response, exchange)
				require.ErrorIs(t, err, ErrReplay, "the response is protected once")
				option, _, err := parseOSCOREOuter(protected.Options)
				require.NoError(t, err)
				require.Equal(t, tt.ownNonce, len(option.PartialIV) > 0)
				partialIVs = append(partialIVs, option.PartialIV)

				got, err := client.UnprotectResponse(protected, clientExchange)
				require.NoError(t, err)
				require.Equal(t, want, got.Payload)
			}
			if tt.accepted && tt.ownNonce {
				require.NotEqual(t, partialIVs[0], partialIVs[1])
			}
		})
	}
}

// TestResponseNonceWithReplayWindowStore: a server that keeps its replay window
// answers no request twice, so its response has the nonce of the request and
// uses no sequence number.
func TestResponseNonceWithReplayWindowStore(t *testing.T) {
	secret := mustHex(t, "0102030405060708090a0b0c0d0e0f10")
	client, err := NewContext(ContextConfig{
		MasterSecret: secret, SenderID: []byte{0}, RecipientID: []byte{1},
		UnsafeVolatileSenderSequence: true, AcceptReplayStateLoss: true,
	})
	require.NoError(t, err)
	server, err := NewContext(ContextConfig{
		MasterSecret: secret, SenderID: []byte{1}, RecipientID: []byte{0},
		SenderSequenceStore: &testSenderSequenceStore{},
		ReplayWindowStore:   &testReplayWindowStore{}, AcceptReplayStateLoss: true,
	})
	require.NoError(t, err)
	request, _, err := client.ProtectRequest(message.Message{Code: codes.GET, Token: message.Token{1}})
	require.NoError(t, err)
	_, exchange, err := server.UnprotectRequest(request)
	require.NoError(t, err)
	protected, err := server.ProtectResponse(message.Message{Code: codes.Content, Token: request.Token}, exchange)
	require.NoError(t, err)
	option, _, err := parseOSCOREOuter(protected.Options)
	require.NoError(t, err)
	require.Empty(t, option.PartialIV)
}

// TestResponseNonceWithEchoRecovery: a server that starts with Echo recovery
// accepts no request again, so its responses keep the nonce of the request.
func TestResponseNonceWithEchoRecovery(t *testing.T) {
	cfg := ContextConfig{
		MasterSecret: mustHex(t, "0102030405060708090a0b0c0d0e0f10"), SenderID: []byte{1}, RecipientID: []byte{0},
		SenderSequenceStore: &testSenderSequenceStore{}, AcceptReplayStateLoss: true,
	}
	server, err := NewContext(cfg)
	require.NoError(t, err)
	require.True(t, server.freshResponseNonce)
	cfg.RequireEchoRecovery = true
	server, err = NewContext(cfg)
	require.NoError(t, err)
	require.False(t, server.freshResponseNonce)
}

// TestResponseNonceKeepsOrdinaryResponseOneShot: ProtectResponse succeeds once
// also for an exchange that ProtectResponseWithPartialIV may answer with several
// messages, when it uses a sender Partial IV on its own account.
func TestResponseNonceKeepsOrdinaryResponseOneShot(t *testing.T) {
	client, server := pairedContexts(t, 0, 5)
	server.freshResponseNonce = true
	request, _, err := client.ProtectRequest(message.Message{
		Code: codes.GET, Token: message.Token{1},
		Options: message.Options{{ID: message.QBlock2, Value: []byte{0x06}}},
	})
	require.NoError(t, err)
	_, exchange, err := server.UnprotectRequest(request)
	require.NoError(t, err)
	require.True(t, exchange.responseState.multipleResponses)
	response := message.Message{Code: codes.Content, Token: request.Token, Payload: []byte("r")}
	_, err = server.ProtectResponse(response, exchange)
	require.NoError(t, err)
	_, err = server.ProtectResponse(response, exchange)
	require.ErrorIs(t, err, ErrReplay)
}
