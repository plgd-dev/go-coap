package server

import (
	"context"
	"net"
	"testing"
	"time"

	coapNet "github.com/plgd-dev/go-coap/v3/net"
	"github.com/plgd-dev/go-coap/v3/net/blockwise"
	"github.com/plgd-dev/go-coap/v3/net/blockwise/qblock"
	"github.com/plgd-dev/go-coap/v3/udp/client"
	"github.com/stretchr/testify/require"
)

// A message for a full queue is dropped, so with Q-Block the queue of a
// connection keeps room for a burst of MAX_PAYLOADS payloads.
func TestReceivedMessageQueueSizeFitsQBlockBursts(t *testing.T) {
	newServer := func(mode blockwise.QBlockwiseMode, maxPayloads int64, queueSize int) *Server {
		s := New()
		s.cfg.QBlockwiseMode = mode
		s.cfg.ReceivedMessageQueueSize = queueSize
		if maxPayloads > 0 {
			config := qblock.DefaultConfig()
			config.MaxPayloads = maxPayloads
			s.cfg.QBlockwiseConfig = config
		}
		return s
	}
	require.Equal(t, 16, newServer(blockwise.QBlockwiseDisabled, 256, 16).receivedMessageQueueSize())
	require.Equal(t, 20, newServer(blockwise.QBlockwiseAuto, 0, 16).receivedMessageQueueSize(), "the default MAX_PAYLOADS is 10")
	require.Equal(t, 512, newServer(blockwise.QBlockwiseAuto, 256, 16).receivedMessageQueueSize())
	require.Equal(t, 1000, newServer(blockwise.QBlockwiseAuto, 256, 1000).receivedMessageQueueSize())
}

// Datagrams dropped for a full queue are reported at most once a second, with
// how many were dropped.
func TestSessionReportQueueFullIsRateLimited(t *testing.T) {
	clientSide, serverSide := net.Pipe()
	defer func() {
		_ = clientSide.Close()
		_ = serverSide.Close()
	}()
	var reports []error
	s := newServerSession(context.Background(), coapNet.NewConn(serverSide), 1024, 1024, 0, func(err error) { reports = append(reports, err) })
	for range 3 {
		s.reportQueueFull(client.ErrReceivedMessageQueueFull)
	}
	require.Len(t, reports, 1)
	require.ErrorIs(t, reports[0], client.ErrReceivedMessageQueueFull)
	require.Contains(t, reports[0].Error(), "(1 dropped since the last report)")

	s.queueFullReported = s.queueFullReported.Add(-time.Second)
	s.reportQueueFull(client.ErrReceivedMessageQueueFull)
	require.Len(t, reports, 2)
	require.Contains(t, reports[1].Error(), "(3 dropped since the last report)")
}
