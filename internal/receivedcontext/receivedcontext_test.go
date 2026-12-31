package receivedcontext_test

import (
	"context"
	"testing"

	"github.com/plgd-dev/go-coap/v3/internal/receivedcontext"
	"github.com/plgd-dev/go-coap/v3/message/pool"
	"github.com/stretchr/testify/require"
)

type key string

func record(values ...key) *pool.Message {
	ctx := context.Background()
	for _, k := range values {
		ctx = context.WithValue(ctx, k, "received")
	}
	msg := pool.NewMessage(ctx)
	receivedcontext.Record(msg)
	return msg
}

func TestRestore(t *testing.T) {
	msg := record("transport", "both")
	derived, cancel := context.WithCancel(msg.Context())
	defer cancel()
	msg.SetContext(derived)
	receivedcontext.Restore(msg)
	require.Equal(t, derived, msg.Context(), "a derived context has the values")

	replaced, cancelReplaced := context.WithCancel(context.WithValue(context.Background(), key("both"), "application"))
	msg.SetContext(replaced)
	receivedcontext.Restore(msg)
	ctx := msg.Context()
	require.Equal(t, "received", ctx.Value(key("transport")))
	require.Equal(t, "application", ctx.Value(key("both")))
	child, cancelChild := context.WithCancel(ctx)
	defer cancelChild()
	cancelReplaced()
	<-child.Done()
	require.ErrorIs(t, ctx.Err(), context.Canceled)
	receivedcontext.Restore(msg)
	require.Equal(t, ctx, msg.Context(), "it is restored once")
}

// The values of another message are not taken for those of this one, not even
// one that only the other message has.
func TestRestoreFromContextOfAnotherMessage(t *testing.T) {
	msg, other := record("transport"), record("other")
	msg.SetContext(other.Context())
	receivedcontext.Restore(msg)
	require.Equal(t, "received", msg.Context().Value(key("transport")))
	require.Nil(t, msg.Context().Value(key("other")))
}

func TestUpdateAndAdopt(t *testing.T) {
	msg := record()
	msg.SetContext(context.WithValue(msg.Context(), key("later"), "received"))
	receivedcontext.Update(msg)
	reassembled := pool.NewMessage(msg.Context())
	receivedcontext.Adopt(reassembled)
	for _, m := range []*pool.Message{msg, reassembled} {
		m.SetContext(context.Background())
		receivedcontext.Restore(m)
		require.Equal(t, "received", m.Context().Value(key("later")))
	}

	plain := pool.NewMessage(context.Background())
	receivedcontext.Update(plain)
	receivedcontext.Adopt(plain)
	require.Nil(t, plain.ReceivedContext())
	receivedcontext.Restore(plain)
	require.Equal(t, context.Background(), plain.Context())
}

// A context that the application kept from before Update lacks the values
// added since: they are restored, and what the application added stays.
func TestRestoreFromEarlierContextOfMessage(t *testing.T) {
	msg := record("transport")
	earlier := context.WithValue(msg.Context(), key("application"), "application")
	msg.SetContext(context.WithValue(msg.Context(), key("later"), "received"))
	receivedcontext.Update(msg)

	msg.SetContext(earlier)
	receivedcontext.Restore(msg)
	ctx := msg.Context()
	for k, want := range map[key]string{"transport": "received", "later": "received", "application": "application"} {
		require.Equal(t, want, ctx.Value(k))
	}
	receivedcontext.Restore(msg)
	require.Equal(t, ctx, msg.Context(), "it is restored once")
	receivedcontext.Update(msg)
	receivedcontext.Restore(msg)
	require.Equal(t, "received", msg.Context().Value(key("later")))
}

// The context of a block lacks the values that the message reassembled from it
// got before Adopt.
func TestRestoreFromContextOfBlock(t *testing.T) {
	block := record("transport")
	assembled := pool.NewMessage(context.WithValue(block.Context(), key("later"), "received"))
	receivedcontext.Adopt(assembled)
	assembled.SetContext(context.WithValue(block.Context(), key("application"), "application"))
	receivedcontext.Restore(assembled)
	require.Equal(t, "received", assembled.Context().Value(key("later")))
	require.Equal(t, "application", assembled.Context().Value(key("application")))
}

// A message without a context gets the remembered one, with its cancellation.
func TestRestoreOfNilContext(t *testing.T) {
	ctx, cancel := context.WithCancel(context.WithValue(t.Context(), key("transport"), "value"))
	msg := pool.NewMessage(ctx)
	receivedcontext.Record(msg)
	msg.SetContext(nil) //nolint:staticcheck
	receivedcontext.Restore(msg)
	require.Equal(t, "value", msg.Context().Value(key("transport")))
	cancel()
	require.ErrorIs(t, msg.Context().Err(), context.Canceled)
}
