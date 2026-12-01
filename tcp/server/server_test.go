package server

import (
	"context"
	"net"
	"testing"

	coapNet "github.com/plgd-dev/go-coap/v3/net"
	"github.com/stretchr/testify/require"
)

type closedTestListener struct{}

func (closedTestListener) Close() error { return nil }

func (closedTestListener) AcceptWithContext(context.Context) (net.Conn, error) {
	return nil, coapNet.ErrListenerIsClosed
}

func TestServerAllowsDisabledWriteTimeout(t *testing.T) {
	s := New()
	s.cfg.WriteTimeout = 0
	require.NoError(t, s.Serve(closedTestListener{}))
}
