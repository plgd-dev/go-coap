package handshake

import (
	"context"
	"errors"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/stretchr/testify/require"
)

// A message that is short and has only visible characters and spaces is kept;
// any other is escaped and cut, and keeps the error chain.
func TestBoundMessage(t *testing.T) {
	kept := errors.New(`certificate is valid for "žilina.example", not a\b`)
	require.Same(t, kept, BoundMessage(kept))

	for _, tt := range []struct {
		name    string
		message string
		want    string
	}{
		{name: "line breaks", message: "valid for a\r\nb, not c", want: `valid for a\r\nb, not c`},
		{name: "terminal escape", message: "valid for \x1b[2Ja", want: `valid for \x1b[2Ja`},
		{name: "Unicode line and direction", message: "valid for a\u2028b\u202ec", want: `valid for a\u2028b\u202ec`},
		{name: "invalid UTF-8", message: "valid for a\xff", want: `valid for a\xff`},
		{name: "long", message: strings.Repeat("a", maxMessageLen+1), want: strings.Repeat("a", maxMessageLen) + "..."},
		{name: "long when escaped", message: strings.Repeat("\n", maxMessageLen), want: strings.Repeat(`\n`, maxMessageLen/2) + "..."},
	} {
		t.Run(tt.name, func(t *testing.T) {
			cause := errors.New(tt.message)
			err := BoundMessage(cause)
			require.ErrorIs(t, err, cause)
			require.Equal(t, tt.want, err.Error())
		})
	}

	// A character at the limit is not cut in half.
	err := BoundMessage(errors.New(strings.Repeat("a", maxMessageLen-1) + "ž"))
	require.True(t, utf8.ValidString(err.Error()))
}

// A server reports a failed handshake with a bounded message on one line.
func TestFailedHandshakeMessageIsBounded(t *testing.T) {
	cause := errors.New("bad certificate a\nb")
	attempt := NewPending(0).Admit(context.Background(), newTestConn(t, func(context.Context) error { return cause }))
	err := run(attempt, 0)
	require.ErrorIs(t, err, cause)
	require.Equal(t, `bad certificate a\nb`, err.Error())
}
