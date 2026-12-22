package server

import (
	"context"
	"fmt"
	"io"
	"net"
	"testing"

	"github.com/plgd-dev/go-coap/v3/internal/acceptloop"
	coapNet "github.com/plgd-dev/go-coap/v3/net"
	"github.com/stretchr/testify/require"
)

type closedTestListener struct{}

func (closedTestListener) Close() error { return nil }

func (closedTestListener) AcceptWithContext(context.Context) (net.Conn, error) {
	return nil, coapNet.ErrListenerIsClosed
}

func TestCheckAcceptErrorClosedListener(t *testing.T) {
	for _, err := range []error{io.EOF, fmt.Errorf("listener: %w", io.EOF)} {
		s := New()
		require.Equal(t, acceptloop.Stop, s.checkAcceptError(err))
		require.ErrorIs(t, s.ctx.Err(), context.Canceled)
	}
}

func TestServerAllowsDisabledWriteTimeout(t *testing.T) {
	s := New()
	s.cfg.WriteTimeout = 0
	require.NoError(t, s.Serve(closedTestListener{}))
}
