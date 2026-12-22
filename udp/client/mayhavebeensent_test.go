package client

import (
	"context"
	"errors"
	"fmt"
	"testing"

	"github.com/plgd-dev/go-coap/v3/net/client"
	"github.com/stretchr/testify/require"
)

// TestMayHaveBeenSentSkipsNotSent: the error of a request whose first
// datagram was sent, e.g. a retransmission refused before it was written,
// does not say that nothing reached the peer, and keeps its cause.
func TestMayHaveBeenSentSkipsNotSent(t *testing.T) {
	err := fmt.Errorf("retransmission: %w", &client.RequestNotSentError{Err: context.DeadlineExceeded})
	got := mayHaveBeenSent(err)
	var notSent *client.RequestNotSentError
	require.NotErrorAs(t, got, &notSent)
	require.ErrorIs(t, got, context.DeadlineExceeded)
	require.Equal(t, err.Error(), got.Error())

	other := errors.New("not acknowledged")
	require.Same(t, other, mayHaveBeenSent(other))
}
