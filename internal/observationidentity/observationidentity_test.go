package observationidentity

import (
	"context"
	"errors"
	"testing"

	"github.com/plgd-dev/go-coap/v3/message"
	"github.com/plgd-dev/go-coap/v3/message/pool"
	"github.com/plgd-dev/go-coap/v3/net/oscore"
	"github.com/stretchr/testify/require"
)

func TestSame(t *testing.T) {
	newContext := func(secret, recipient string, idContext []byte) *oscore.Context {
		securityContext, err := oscore.NewContext(oscore.ContextConfig{
			UnsafeVolatileSenderSequence: true,
			AcceptReplayStateLoss:        true,
			MasterSecret:                 []byte(secret),
			SenderID:                     []byte("server"),
			RecipientID:                  []byte(recipient),
			IDContext:                    idContext,
		})
		require.NoError(t, err)
		return securityContext
	}
	a := newContext("secret", "a", nil)
	require.True(t, Same(a, a))
	require.True(t, Same(a, newContext("new secret", "a", nil)), "a peer keeps its identity with a new context")
	require.False(t, Same(a, newContext("secret", "b", nil)))
	require.False(t, Same(a, newContext("secret", "a", []byte("id"))))
	require.True(t, Same(nil, nil))
	require.False(t, Same(a, nil))
	require.False(t, Same(nil, a))

	b, c := newContext("secret", "b", nil), newContext("secret", "c", nil)
	var identities Identities
	require.False(t, identities.HasOther(a))
	identities.Add(nil)
	require.True(t, identities.Empty())
	require.False(t, identities.HasOther(a))
	identities.Add(a)
	require.False(t, identities.Empty())
	identities.Add(a)
	identities.Add(nil)
	require.False(t, identities.HasOther(a))
	require.True(t, identities.HasOther(b))
	identities.Add(b)
	for _, securityContext := range []*oscore.Context{a, b, c} {
		require.True(t, identities.HasOther(securityContext))
	}
}

// A response is refused once its token belongs to another OSCORE identity than
// when its write started, or to none.
func TestRecipient(t *testing.T) {
	newContext := func(recipient string) *oscore.Context {
		securityContext, err := oscore.NewContext(oscore.ContextConfig{
			UnsafeVolatileSenderSequence: true,
			AcceptReplayStateLoss:        true,
			MasterSecret:                 []byte("recipient"),
			SenderID:                     []byte("server"),
			RecipientID:                  []byte(recipient),
		})
		require.NoError(t, err)
		return securityContext
	}
	a, b := newContext("a"), newContext("b")
	errRefused := errors.New("refused")
	for _, test := range []struct {
		name      string
		recipient Recipient
		current   *oscore.Context
		want      error
	}{
		{name: "same identity", recipient: Recipient{Context: a}, current: newContext("a")},
		{name: "another identity", recipient: Recipient{Context: a}, current: b, want: ErrAmbiguousToken},
		{name: "protected since", current: b, want: ErrAmbiguousToken},
		{name: "ended", recipient: Recipient{Context: a}, want: oscore.ErrOSCORERequired},
		{name: "not protected"},
		{name: "refused", recipient: Recipient{Err: errRefused}, current: a, want: errRefused},
	} {
		t.Run(test.name, func(t *testing.T) {
			require.ErrorIs(t, test.recipient.Check(test.current), test.want)
		})
	}

	const conn, token = "conn", "token"
	resp := pool.NewMessage(context.Background())
	resp.SetToken(message.Token(token))
	_, decided := RecipientOf(resp, conn)
	require.False(t, decided)
	resp.SetContext(WithRecipient(resp.Context(), conn, message.Token(token), Recipient{Context: a}))
	recipient, decided := RecipientOf(resp, conn)
	require.True(t, decided)
	require.Same(t, a, recipient.Context)
	_, decided = RecipientOf(resp, "another conn")
	require.False(t, decided)
	resp.SetToken(message.Token("another"))
	_, decided = RecipientOf(resp, conn)
	require.False(t, decided)
}
