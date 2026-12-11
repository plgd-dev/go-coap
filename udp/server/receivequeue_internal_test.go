package server

import (
	"testing"

	"github.com/plgd-dev/go-coap/v3/net/blockwise"
	"github.com/plgd-dev/go-coap/v3/net/blockwise/qblock"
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
