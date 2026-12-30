package responseadmission

import (
	"errors"
	"testing"

	"github.com/plgd-dev/go-coap/v3/message/codes"
	"github.com/plgd-dev/go-coap/v3/message/pool"
	"github.com/stretchr/testify/require"
)

func TestAnnounce(t *testing.T) {
	require.False(t, Announced(nil)) //nolint:staticcheck // A nil context announces nothing.
	for code, announced := range map[codes.Code]bool{codes.Content: true, codes.GET: false, codes.CSM: false, codes.Empty: false} {
		msg := pool.NewMessage(t.Context())
		msg.SetCode(code)
		restore := Announce(msg, nil)
		require.Equal(t, announced, Announced(msg.Context()))
		restore()
		require.Equal(t, t.Context(), msg.Context())
	}
}

func TestCheck(t *testing.T) {
	require.NoError(t, Check(nil)) //nolint:staticcheck // A nil context is not announced.
	require.NoError(t, Check(t.Context()))
	refused := errors.New("refused")
	for _, test := range []struct {
		check func() error
		want  error
	}{{}, {check: func() error { return nil }}, {check: func() error { return refused }, want: refused}} {
		msg := pool.NewMessage(t.Context())
		msg.SetCode(codes.Content)
		Announce(msg, test.check)
		require.True(t, Announced(msg.Context()))
		require.Equal(t, test.want, Check(msg.Context()))
	}
}

func TestAdmit(t *testing.T) {
	require.NoError(t, Admit(nil)) //nolint:staticcheck // A nil context admits nothing.
	require.NoError(t, Admit(t.Context()))
	refused := errors.New("refused")
	for _, want := range []error{nil, refused} {
		admitted := 0
		ctx := WithAdmit(t.Context(), func() error { admitted++; return want })
		require.Equal(t, want, Admit(ctx))
		require.Equal(t, 1, admitted)
	}
}

func TestRequiresProtection(t *testing.T) {
	require.False(t, RequiresProtection(nil)) //nolint:staticcheck // A nil context requires nothing.
	require.False(t, RequiresProtection(t.Context()))
	require.True(t, RequiresProtection(WithProtection(t.Context())))
}

func TestAnswer(t *testing.T) {
	require.False(t, IsAnswer(nil)) //nolint:staticcheck // A nil context tells nothing.
	require.False(t, IsAnswer(t.Context()))
	require.True(t, IsAnswer(WithAnswer(t.Context())))
	require.False(t, AnswersOther(nil)) //nolint:staticcheck // A nil context tells nothing.
	require.False(t, AnswersOther(WithAnswer(t.Context())))
	require.True(t, AnswersOther(WithAnswerToOther(t.Context())))
	require.True(t, IsAnswer(WithAnswerToOther(t.Context())))
}
