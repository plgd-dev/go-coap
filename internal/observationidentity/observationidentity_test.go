package observationidentity

import (
	"context"
	"testing"

	"github.com/plgd-dev/go-coap/v3/message"
	"github.com/plgd-dev/go-coap/v3/message/codes"
	"github.com/plgd-dev/go-coap/v3/message/pool"
	"github.com/plgd-dev/go-coap/v3/net/oscore"
	"github.com/stretchr/testify/require"
)

func TestWithRequestInfo(t *testing.T) {
	securityContext, err := oscore.NewContext(oscore.ContextConfig{
		UnsafeVolatileSenderSequence: true,
		AcceptReplayStateLoss:        true,
		MasterSecret:                 []byte("observation identity"),
		SenderID:                     []byte("server"),
		RecipientID:                  []byte("client"),
	})
	require.NoError(t, err)
	registered := message.Token{0x7a}
	registration := func(token message.Token) (*oscore.Context, bool) {
		if string(token) == string(registered) {
			return securityContext, true
		}
		return nil, false
	}
	other := oscore.RequestInfo{Protected: true, RecipientID: []byte("other")}
	tests := []struct {
		name      string
		code      codes.Code
		token     message.Token
		ctx       context.Context
		want      []byte
		wantFound bool
	}{
		{name: "notification", code: codes.Content, token: registered, want: []byte("client"), wantFound: true},
		{name: "response ending the observation", code: codes.NotFound, token: registered, want: []byte("client"), wantFound: true},
		{name: "request", code: codes.GET, token: registered},
		{name: "signal", code: codes.CSM, token: registered},
		{name: "no registration", code: codes.Content, token: message.Token{0x7b}},
		{
			name: "metadata already set", code: codes.Content, token: registered,
			ctx: oscore.ContextWithRequestInfo(context.Background(), other), want: []byte("other"), wantFound: true,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx := tt.ctx
			if ctx == nil {
				ctx = context.Background()
			}
			msg := pool.NewMessage(ctx)
			msg.SetCode(tt.code)
			msg.SetToken(tt.token)
			restore := WithRequestInfo(msg, registration)
			info, ok := oscore.RequestInfoFromContext(msg.Context())
			require.Equal(t, tt.wantFound, ok)
			require.Equal(t, tt.want, info.RecipientID)
			restore()
			require.Equal(t, ctx, msg.Context())
		})
	}
}
