package client

import (
	"runtime"
	"testing"
	"time"

	"github.com/plgd-dev/go-coap/v3/message"
	"github.com/plgd-dev/go-coap/v3/message/codes"
	"github.com/plgd-dev/go-coap/v3/message/pool"
	"github.com/plgd-dev/go-coap/v3/net/blockwise"
	"github.com/plgd-dev/go-coap/v3/net/responsewriter"
	"github.com/plgd-dev/go-coap/v3/udp/coder"
	"github.com/stretchr/testify/require"
)

// discardingSession drops what is written, so it keeps no memory for it.
type discardingSession struct {
	*recordingSession
}

func (discardingSession) WriteMessage(*pool.Message) error { return nil }

// newIdleConn returns a connection that has handled one request, a POST, as a
// GET makes no reservation for its response.
func newIdleConn(tb testing.TB, cfg *Config) *Conn {
	tb.Helper()
	cc := NewConnWithOpts(discardingSession{newRecordingSession()}, cfg, WithBlockWise(func(cc *Conn) *blockwise.BlockWise[*Conn] {
		return blockwise.New(cc, time.Second, func(error) {}, nil)
	}))
	req := pool.NewMessage(tb.Context())
	req.SetCode(codes.POST)
	req.SetType(message.Confirmable)
	req.SetMessageID(1)
	req.SetToken(message.Token{1, 2, 3, 4})
	require.NoError(tb, req.SetPath("/a"))
	datagram, err := req.MarshalWithEncoder(coder.DefaultCoder)
	require.NoError(tb, err)
	require.NoError(tb, cc.Process(nil, datagram))
	require.Eventually(tb, cc.Idle, 5*time.Second, 10*time.Microsecond)
	return cc
}

func idleConnConfig() *Config {
	cfg := DefaultConfig
	cfg.MessagePool = pool.New(0, 0)
	cfg.Handler = func(w *responsewriter.ResponseWriter[*Conn], _ *pool.Message) {
		_ = w.SetResponse(codes.Changed, message.TextPlain, nil)
	}
	return &cfg
}

// The expiration pass releases the map of in-flight messages once it is empty,
// and keeps it while a message is in flight.
func TestCheckExpirationsReleasesEmptyPendingMessages(t *testing.T) {
	cc := newIdleConn(t, idleConnConfig())
	defer func() { require.NoError(t, cc.Close()) }()
	now := time.Now()

	_, err := cc.addPendingMessage(7, 1, 0, now)
	require.NoError(t, err)
	cc.CheckExpirations(now)
	require.Equal(t, 1, pendingMessageCount(cc))

	cc.deletePendingMessage(7, 1)
	cc.CheckExpirations(now)
	cc.pendingMessagesMutex.Lock()
	released := cc.pendingMessages == nil
	cc.pendingMessagesMutex.Unlock()
	require.True(t, released)

	duplicate, err := cc.addPendingMessage(7, 2, 0, now)
	require.NoError(t, err)
	require.False(t, duplicate)
	require.Equal(t, 1, pendingMessageCount(cc))
}

// BenchmarkIdleConnMemory reports the heap that a connection keeps once it has
// handled a request and an expiration pass has run, as for the peers of a
// server that seldom send.
func BenchmarkIdleConnMemory(b *testing.B) {
	const count = 1000
	cfg := idleConnConfig()
	var kept uint64
	for b.Loop() {
		conns := make([]*Conn, count)
		before := liveHeap()
		for i := range conns {
			conns[i] = newIdleConn(b, cfg)
			conns[i].CheckExpirations(time.Now())
		}
		kept += liveHeap() - before
		for _, cc := range conns {
			require.NoError(b, cc.Close())
			cc.StopReceivedMessageProcessing()
		}
	}
	b.ReportMetric(float64(kept)/float64(b.N*count), "heap-B/conn")
}

func liveHeap() uint64 {
	// The second collection frees what the first one moved out of sync.Pool.
	runtime.GC()
	runtime.GC()
	var stats runtime.MemStats
	runtime.ReadMemStats(&stats)
	return stats.HeapAlloc
}
