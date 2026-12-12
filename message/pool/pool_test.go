package pool_test

import (
	"context"
	"runtime"
	"testing"

	"github.com/plgd-dev/go-coap/v3/message/pool"
	"github.com/stretchr/testify/require"
)

// TestPoolKeepsReusingAfterGC releases messages that the garbage collector
// may take from the pool meanwhile. Messages lost that way must not count
// against the limit, or the pool stops reusing messages for good.
func TestPoolKeepsReusingAfterGC(t *testing.T) {
	p := pool.New(4, 0)
	for range 100 {
		p.ReleaseMessage(p.AcquireMessage(context.Background()))
		runtime.GC()
		runtime.GC()
	}

	msg := p.AcquireMessage(context.Background())
	p.ReleaseMessage(msg)
	require.Same(t, msg, p.AcquireMessage(context.Background()))
}

func TestPoolKeepsAtMostMaxNumMessages(t *testing.T) {
	p := pool.New(4, 0)
	released := make(map[*pool.Message]bool)
	for range 10 {
		msg := pool.NewMessage(context.Background())
		released[msg] = true
		p.ReleaseMessage(msg)
	}

	reused := 0
	for range 10 {
		if released[p.AcquireMessage(context.Background())] {
			reused++
		}
	}
	require.Equal(t, 4, reused)
}

func TestPoolWithoutMessagesDoesNotReuse(t *testing.T) {
	p := pool.New(0, 0)
	msg := p.AcquireMessage(context.Background())
	p.ReleaseMessage(msg)
	require.NotSame(t, msg, p.AcquireMessage(context.Background()))
}
