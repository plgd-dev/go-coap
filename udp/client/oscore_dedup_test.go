package client

import (
	"context"
	"sync/atomic"
	"testing"
	"time"

	"github.com/plgd-dev/go-coap/v3/message"
	"github.com/plgd-dev/go-coap/v3/message/codes"
	"github.com/plgd-dev/go-coap/v3/message/pool"
	"github.com/plgd-dev/go-coap/v3/net/oscore"
	"github.com/plgd-dev/go-coap/v3/net/responsewriter"
	"github.com/plgd-dev/go-coap/v3/options/config"
	"github.com/plgd-dev/go-coap/v3/udp/coder"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestOSCOREPendingDuplicateKeepsPendingRecord: copies of a protected
// Confirmable request that arrive while its handler runs are dropped without
// removing the pending record of the request, which keeps the sequence number
// the transport gave the request, and the handler runs once. Once it returns,
// the record is removed and a retransmission gets the cached response. The
// OSCORE duplicate check drops the copies before the pending-message tracking
// sees them.
func TestOSCOREPendingDuplicateKeepsPendingRecord(t *testing.T) {
	const mid = 0x4242
	secret := []byte("pending duplicate OSCORE request")
	clientContext, err := oscore.NewContext(oscore.ContextConfig{
		UnsafeVolatileSenderSequence: true,
		AcceptReplayStateLoss:        true,
		MasterSecret:                 secret,
		SenderID:                     []byte("client"),
		RecipientID:                  []byte("server"),
	})
	require.NoError(t, err)
	serverContext, err := oscore.NewContext(oscore.ContextConfig{
		UnsafeVolatileSenderSequence: true,
		AcceptReplayStateLoss:        true,
		MasterSecret:                 secret,
		SenderID:                     []byte("server"),
		RecipientID:                  []byte("client"),
	})
	require.NoError(t, err)
	processor, err := oscore.NewProcessor(oscore.ProcessorConfig{
		Contexts:        []*oscore.Context{serverContext},
		PlaintextPolicy: oscore.PlaintextDisabled,
	})
	require.NoError(t, err)
	protected, _, err := clientContext.ProtectRequest(message.Message{
		Code:      codes.GET,
		Token:     message.Token{0x42},
		Type:      message.Confirmable,
		MessageID: mid,
	})
	require.NoError(t, err)
	wire := pool.NewMessage(context.Background())
	wire.SetMessage(protected)
	datagram, err := wire.MarshalWithEncoder(coder.DefaultCoder)
	require.NoError(t, err)

	session := newRecordingSession()
	defer func() { require.NoError(t, session.Close()) }()
	started := make(chan uint64, 1)
	release := make(chan struct{})
	var unblock atomic.Bool
	unblockHandler := func() {
		if unblock.CompareAndSwap(false, true) {
			close(release)
		}
	}
	completed := make(chan struct{}, 8)
	var calls atomic.Int32
	cfg := DefaultConfig
	cfg.OSCORE = processor
	cfg.Errors = func(err error) { assert.NoError(t, err) }
	cfg.Handler = func(w *responsewriter.ResponseWriter[*Conn], req *pool.Message) {
		if calls.Add(1) == 1 {
			started <- req.Sequence()
			<-release
		}
		assert.NoError(t, w.SetResponse(codes.Content, message.TextPlain, nil))
	}
	cfg.ProcessReceivedMessage = func(req *pool.Message, cc *Conn, handler config.HandlerFunc[*Conn]) {
		cc.ProcessReceivedMessageWithHandler(req, handler)
		completed <- struct{}{}
	}
	cc := NewConnWithOpts(session, &cfg)
	defer func() { require.NoError(t, cc.Close()) }()
	// Deferred after Close, so that it runs first and a failed check does
	// not leave Close waiting for the blocked handler.
	defer unblockHandler()

	require.NoError(t, cc.Process(nil, datagram))
	var sequence uint64
	select {
	case sequence = <-started:
	case <-time.After(10 * time.Second):
		require.FailNow(t, "handler did not start")
	}
	require.Positive(t, sequence, "the handler sees the sequence number of the request")
	require.Equal(t, map[int32]uint64{mid: sequence}, pendingSequences(cc))

	for range 3 {
		require.NoError(t, cc.Process(nil, datagram))
	}
	require.Equal(t, map[int32]uint64{mid: sequence}, pendingSequences(cc),
		"a copy must not remove or replace the pending record of the request")
	require.Zero(t, session.writtenCount(), "a copy of a request being processed is not answered")

	unblockHandler()
	select {
	case <-completed:
	case <-time.After(10 * time.Second):
		require.FailNow(t, "the request was not processed")
	}
	waitForNoPendingMessages(t, cc)
	require.Equal(t, int32(1), calls.Load())
	require.Equal(t, 1, session.writtenCount())

	require.NoError(t, cc.Process(nil, datagram))
	// The cached response may be written after Process returns.
	require.Eventually(t, func() bool { return session.writtenCount() == 2 }, 10*time.Second, 10*time.Millisecond,
		"a retransmission gets the cached response")
	require.Equal(t, int32(1), calls.Load(), "a retransmission does not run the handler again")
	// The cached response is sent again as it was, OSCORE option and
	// protected payload included.
	first, err := session.writtenAt(0).MarshalWithEncoder(coder.DefaultCoder)
	require.NoError(t, err)
	last, err := session.lastWritten().MarshalWithEncoder(coder.DefaultCoder)
	require.NoError(t, err)
	require.Equal(t, first, last)
}
