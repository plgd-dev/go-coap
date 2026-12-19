package writecontext_test

import (
	"context"
	"testing"

	"github.com/plgd-dev/go-coap/v3/internal/writecontext"
	"github.com/stretchr/testify/require"
)

func TestHeldCancelWaitsForHeldWrites(t *testing.T) {
	ctx, cancel := writecontext.WithHeldCancel(context.Background())
	derived, stop := context.WithCancel(ctx)
	defer stop()
	release := writecontext.HoldCancel(derived)
	cancel()
	require.NoError(t, ctx.Err(), "a held write is not interrupted")
	release()
	release()
	require.ErrorIs(t, ctx.Err(), context.Canceled, "the cancel takes effect once the write ended")
}

func TestHeldCancelWithoutWrite(t *testing.T) {
	ctx, cancel := writecontext.WithHeldCancel(context.Background())
	cancel()
	require.ErrorIs(t, ctx.Err(), context.Canceled)
	writecontext.HoldCancel(ctx)()
	writecontext.HoldCancel(context.Background())()
}

func TestHeldCancelParentEndsHeldWrite(t *testing.T) {
	parent, cancelParent := context.WithCancel(context.Background())
	ctx, cancel := writecontext.WithHeldCancel(parent)
	defer cancel()
	release := writecontext.HoldCancel(ctx)
	defer release()
	cancelParent()
	require.ErrorIs(t, ctx.Err(), context.Canceled, "the parent still ends a held write")
}

func TestHeldCancelRequested(t *testing.T) {
	ctx, cancel := writecontext.WithHeldCancel(context.Background())
	require.NoError(t, writecontext.CancelRequested(ctx))
	release := writecontext.HoldCancel(ctx)
	cancel()
	require.NoError(t, ctx.Err(), "a held write is not interrupted")
	require.ErrorIs(t, writecontext.CancelRequested(ctx), context.Canceled, "a write that has not started is not sent")
	release()
	require.ErrorIs(t, writecontext.CancelRequested(ctx), context.Canceled)
	require.NoError(t, writecontext.CancelRequested(context.Background()))
}
