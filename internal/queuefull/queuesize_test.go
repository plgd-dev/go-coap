package queuefull_test

import (
	"testing"

	"github.com/plgd-dev/go-coap/v3/internal/queuefull"
	"github.com/plgd-dev/go-coap/v3/net/blockwise"
	"github.com/plgd-dev/go-coap/v3/net/blockwise/qblock"
	"github.com/stretchr/testify/require"
)

func TestReceivedMessageQueueSize(t *testing.T) {
	maxPayloads := func(n int64) blockwise.QBlockwiseConfig {
		config := qblock.DefaultConfig()
		config.MaxPayloads = n
		return config
	}
	require.Equal(t, 16, queuefull.ReceivedMessageQueueSize(16, blockwise.QBlockwiseDisabled, maxPayloads(256)))
	require.Equal(t, 20, queuefull.ReceivedMessageQueueSize(16, blockwise.QBlockwiseAuto, qblock.Config{}), "the default MAX_PAYLOADS is 10")
	require.Equal(t, 512, queuefull.ReceivedMessageQueueSize(16, blockwise.QBlockwiseAuto, maxPayloads(256)))
	require.Equal(t, 1000, queuefull.ReceivedMessageQueueSize(1000, blockwise.QBlockwiseAuto, maxPayloads(256)))
	// An invalid configuration, which Serve refuses, does not widen the queue.
	require.Equal(t, 16, queuefull.ReceivedMessageQueueSize(16, blockwise.QBlockwiseAuto, maxPayloads(1<<62)))
	// A size below 1 is left to the connection, which keeps room for one message.
	require.Equal(t, 0, queuefull.ReceivedMessageQueueSize(0, blockwise.QBlockwiseDisabled, qblock.Config{}))
	require.Equal(t, -1, queuefull.ReceivedMessageQueueSize(-1, blockwise.QBlockwiseDisabled, qblock.Config{}))
	require.Equal(t, 20, queuefull.ReceivedMessageQueueSize(-1, blockwise.QBlockwiseAuto, qblock.Config{}))
}
