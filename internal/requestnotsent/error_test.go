package requestnotsent_test

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"testing"

	"github.com/plgd-dev/go-coap/v3/internal/requestnotsent"
	"github.com/stretchr/testify/require"
)

func TestMaybeSent(t *testing.T) {
	require.NoError(t, requestnotsent.MaybeSent(nil))
	other := errors.New("other")
	require.Same(t, other, requestnotsent.MaybeSent(other))

	cause := fmt.Errorf("%w: %w", context.DeadlineExceeded, &fs.PathError{Op: "write", Err: other})
	mark := &requestnotsent.Error{Err: cause}
	for _, err := range []error{
		mark,
		fmt.Errorf("cannot write: %w", mark),
		errors.Join(other, fmt.Errorf("cannot write: %w", &requestnotsent.Error{Err: mark})),
	} {
		got := fmt.Errorf("wrapped: %w", requestnotsent.MaybeSent(err))
		var notSent *requestnotsent.Error
		require.NotErrorAs(t, got, &notSent)
		require.ErrorIs(t, got, context.DeadlineExceeded)
		require.ErrorIs(t, got, other)
		var path *fs.PathError
		require.ErrorAs(t, got, &path)
		require.Equal(t, "write", path.Op)
		require.EqualError(t, got, "wrapped: "+err.Error())
	}
}
