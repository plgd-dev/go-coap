package limitparallelrequests

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/plgd-dev/go-coap/v3/message/codes"
	"github.com/plgd-dev/go-coap/v3/message/pool"
	"github.com/plgd-dev/go-coap/v3/pkg/sync/atomic"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func newReq(ctx context.Context, t *testing.T) *pool.Message {
	m := pool.NewMessage(ctx)
	m.SetCode(codes.GET)
	err := m.SetPath("/a")
	require.NoError(t, err)
	return m
}

type mockClient struct {
	num atomic.Int32
}

func (c *mockClient) do(*pool.Message) (*pool.Message, error) {
	c.num.Add(1)
	return nil, errors.New("not implemented")
}

func (c *mockClient) doObserve(*pool.Message, func(req *pool.Message)) (Observation, error) {
	c.num.Add(1)
	return nil, errors.New("not implemented")
}

func TestLimitParallelRequestsDo(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), time.Second*8)
	defer cancel()
	canceledCtx, cancel := context.WithCancel(ctx)
	cancel()
	type args struct {
		limit         int64
		endpointLimit int64
		req           []*pool.Message
	}
	tests := []struct {
		name string
		args args
	}{
		{
			name: "limit 1 endpointLimit 1",
			args: args{
				limit:         1,
				endpointLimit: 1,
				req: []*pool.Message{
					newReq(ctx, t), newReq(ctx, t), newReq(ctx, t),
					newReq(ctx, t), newReq(ctx, t), newReq(ctx, t),
					newReq(ctx, t), newReq(ctx, t), newReq(ctx, t),
					newReq(ctx, t), newReq(ctx, t), newReq(ctx, t),
					newReq(ctx, t), newReq(ctx, t), newReq(ctx, t),
					newReq(ctx, t), newReq(ctx, t), newReq(ctx, t),
					newReq(ctx, t), newReq(ctx, t), newReq(ctx, t),
					newReq(ctx, t), newReq(ctx, t), newReq(ctx, t),
				},
			},
		},
		{
			name: "limit n endpointLimit 1",
			args: args{
				limit:         0,
				endpointLimit: 1,
				req: []*pool.Message{
					newReq(ctx, t), newReq(ctx, t), newReq(ctx, t),
					newReq(ctx, t), newReq(ctx, t), newReq(ctx, t),
					newReq(ctx, t), newReq(ctx, t), newReq(ctx, t),
					newReq(ctx, t), newReq(ctx, t), newReq(ctx, t),
					newReq(ctx, t), newReq(ctx, t), newReq(ctx, t),
					newReq(ctx, t), newReq(ctx, t), newReq(ctx, t),
					newReq(ctx, t), newReq(ctx, t), newReq(ctx, t),
					newReq(ctx, t), newReq(ctx, t), newReq(ctx, t),
				},
			},
		},
		{
			name: "limit 1 endpointLimit n",
			args: args{
				limit:         1,
				endpointLimit: 0,
				req: []*pool.Message{
					newReq(ctx, t), newReq(ctx, t), newReq(ctx, t),
					newReq(ctx, t), newReq(ctx, t), newReq(ctx, t),
					newReq(ctx, t), newReq(ctx, t), newReq(ctx, t),
					newReq(ctx, t), newReq(ctx, t), newReq(ctx, t),
					newReq(ctx, t), newReq(ctx, t), newReq(ctx, t),
					newReq(ctx, t), newReq(ctx, t), newReq(ctx, t),
					newReq(ctx, t), newReq(ctx, t), newReq(ctx, t),
					newReq(ctx, t), newReq(ctx, t), newReq(ctx, t),
				},
			},
		},
		{
			name: "limit n endpointLimit n",
			args: args{
				limit:         0,
				endpointLimit: 0,
				req: []*pool.Message{
					newReq(ctx, t), newReq(ctx, t), newReq(ctx, t),
					newReq(ctx, t), newReq(ctx, t), newReq(ctx, t),
					newReq(ctx, t), newReq(ctx, t), newReq(ctx, t),
					newReq(ctx, t), newReq(ctx, t), newReq(ctx, t),
					newReq(ctx, t), newReq(ctx, t), newReq(ctx, t),
					newReq(ctx, t), newReq(ctx, t), newReq(ctx, t),
					newReq(ctx, t), newReq(ctx, t), newReq(ctx, t),
					newReq(ctx, t), newReq(ctx, t), newReq(ctx, t),
				},
			},
		},
		{
			name: "context canceled",
			args: args{
				limit:         1,
				endpointLimit: 1,
				req: []*pool.Message{
					newReq(ctx, t), newReq(canceledCtx, t), newReq(ctx, t),
					newReq(ctx, t), newReq(canceledCtx, t), newReq(ctx, t),
					newReq(ctx, t), newReq(canceledCtx, t), newReq(ctx, t),
					newReq(ctx, t), newReq(canceledCtx, t), newReq(ctx, t),
					newReq(ctx, t), newReq(canceledCtx, t), newReq(ctx, t),
					newReq(ctx, t), newReq(canceledCtx, t), newReq(ctx, t),
					newReq(ctx, t), newReq(canceledCtx, t), newReq(ctx, t),
					newReq(ctx, t), newReq(canceledCtx, t), newReq(ctx, t),
				},
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var mockedClient mockClient
			c := New(tt.args.endpointLimit, tt.args.limit, mockedClient.do, mockedClient.doObserve)
			var wg sync.WaitGroup
			wg.Add(len(tt.args.req))
			for idx, req := range tt.args.req {
				req.SetMessageID(int32(idx))
				go func(r *pool.Message) {
					defer wg.Done()
					_, err := c.Do(r)
					assert.Error(t, err)
				}(req)
			}
			wg.Wait()
			require.GreaterOrEqual(t, len(tt.args.req), int(mockedClient.num.Load()))
			require.Equal(t, 0, c.endpointQueues.Length())
		})
	}
}

func TestLimitParallelRequestsCanceledWaitingRequestKeepsEndpointLimit(t *testing.T) {
	release := make(chan struct{})
	var releaseOnce sync.Once
	releaseAll := func() {
		releaseOnce.Do(func() { close(release) })
	}

	var activeMu sync.Mutex
	active, maxActive := 0, 0
	started := make(chan struct{}, 2)
	do := func(*pool.Message) (*pool.Message, error) {
		activeMu.Lock()
		active++
		if active > maxActive {
			maxActive = active
		}
		activeMu.Unlock()

		started <- struct{}{}
		<-release

		activeMu.Lock()
		active--
		activeMu.Unlock()
		return nil, errors.New("request completed")
	}
	c := New(100, 1, do, func(*pool.Message, func(*pool.Message)) (Observation, error) {
		return nil, errors.New("not implemented")
	})
	first := newReq(context.Background(), t)
	key := hash(first.Options())
	var wg sync.WaitGroup
	cancelWaiters := make([]context.CancelFunc, 0, 4)
	defer func() {
		for _, cancel := range cancelWaiters {
			cancel()
		}
		releaseAll()
		wg.Wait()
	}()
	run := func(req *pool.Message) {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, _ = c.Do(req)
		}()
	}
	queueLength := func() int {
		length := 0
		c.endpointQueues.LoadWithFunc(key, func(value *endpointQueue) *endpointQueue {
			length = len(value.orderedRequest)
			return value
		})
		return length
	}

	run(first)
	select {
	case <-started:
	case <-time.After(time.Second):
		t.Fatal("first request did not start")
	}

	liveWaiter := newReq(context.Background(), t)
	run(liveWaiter)
	require.Eventually(t, func() bool { return queueLength() == 1 }, time.Second, time.Millisecond)

	canceledWaiters := make([]chan struct{}, 0, 4)
	for range 4 {
		ctx, cancel := context.WithCancel(context.Background())
		cancelWaiters = append(cancelWaiters, cancel)
		req := newReq(ctx, t)
		done := make(chan struct{})
		canceledWaiters = append(canceledWaiters, done)
		wg.Add(1)
		go func() {
			defer wg.Done()
			defer close(done)
			_, _ = c.Do(req)
		}()
		wantQueueLength := len(cancelWaiters) + 1
		require.Eventually(t, func() bool { return queueLength() == wantQueueLength }, time.Second, time.Millisecond)
	}
	for _, cancel := range cancelWaiters {
		cancel()
	}
	for _, done := range canceledWaiters {
		select {
		case <-done:
		case <-time.After(time.Second):
			t.Fatal("canceled waiter did not return")
		}
	}

	select {
	case <-started:
		t.Fatal("a canceled waiter released the live request before the first request completed")
	case <-time.After(100 * time.Millisecond):
	}

	releaseAll()
	select {
	case <-started:
	case <-time.After(time.Second):
		t.Fatal("live waiter did not start after the first request completed")
	}
	wg.Wait()

	activeMu.Lock()
	require.Equal(t, 1, maxActive)
	activeMu.Unlock()
	require.Zero(t, c.endpointQueues.Length())
}

func TestLimitParallelRequestsDoObserve(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), time.Second*8)
	defer cancel()
	canceledCtx, cancel := context.WithCancel(ctx)
	cancel()
	type args struct {
		limit         int64
		endpointLimit int64
		req           []*pool.Message
	}
	tests := []struct {
		name string
		args args
	}{
		{
			name: "limit 1 endpointLimit 1",
			args: args{
				limit:         1,
				endpointLimit: 1,
				req: []*pool.Message{
					newReq(ctx, t), newReq(ctx, t), newReq(ctx, t),
					newReq(ctx, t), newReq(ctx, t), newReq(ctx, t),
					newReq(ctx, t), newReq(ctx, t), newReq(ctx, t),
					newReq(ctx, t), newReq(ctx, t), newReq(ctx, t),
					newReq(ctx, t), newReq(ctx, t), newReq(ctx, t),
					newReq(ctx, t), newReq(ctx, t), newReq(ctx, t),
					newReq(ctx, t), newReq(ctx, t), newReq(ctx, t),
					newReq(ctx, t), newReq(ctx, t), newReq(ctx, t),
				},
			},
		},
		{
			name: "limit n endpointLimit 1",
			args: args{
				limit:         0,
				endpointLimit: 1,
				req: []*pool.Message{
					newReq(ctx, t), newReq(ctx, t), newReq(ctx, t),
					newReq(ctx, t), newReq(ctx, t), newReq(ctx, t),
					newReq(ctx, t), newReq(ctx, t), newReq(ctx, t),
					newReq(ctx, t), newReq(ctx, t), newReq(ctx, t),
					newReq(ctx, t), newReq(ctx, t), newReq(ctx, t),
					newReq(ctx, t), newReq(ctx, t), newReq(ctx, t),
					newReq(ctx, t), newReq(ctx, t), newReq(ctx, t),
					newReq(ctx, t), newReq(ctx, t), newReq(ctx, t),
				},
			},
		},
		{
			name: "limit 1 endpointLimit n",
			args: args{
				limit:         1,
				endpointLimit: 0,
				req: []*pool.Message{
					newReq(ctx, t), newReq(ctx, t), newReq(ctx, t),
					newReq(ctx, t), newReq(ctx, t), newReq(ctx, t),
					newReq(ctx, t), newReq(ctx, t), newReq(ctx, t),
					newReq(ctx, t), newReq(ctx, t), newReq(ctx, t),
					newReq(ctx, t), newReq(ctx, t), newReq(ctx, t),
					newReq(ctx, t), newReq(ctx, t), newReq(ctx, t),
					newReq(ctx, t), newReq(ctx, t), newReq(ctx, t),
					newReq(ctx, t), newReq(ctx, t), newReq(ctx, t),
				},
			},
		},
		{
			name: "limit n endpointLimit n",
			args: args{
				limit:         0,
				endpointLimit: 0,
				req: []*pool.Message{
					newReq(ctx, t), newReq(ctx, t), newReq(ctx, t),
					newReq(ctx, t), newReq(ctx, t), newReq(ctx, t),
					newReq(ctx, t), newReq(ctx, t), newReq(ctx, t),
					newReq(ctx, t), newReq(ctx, t), newReq(ctx, t),
					newReq(ctx, t), newReq(ctx, t), newReq(ctx, t),
					newReq(ctx, t), newReq(ctx, t), newReq(ctx, t),
					newReq(ctx, t), newReq(ctx, t), newReq(ctx, t),
					newReq(ctx, t), newReq(ctx, t), newReq(ctx, t),
				},
			},
		},
		{
			name: "context canceled",
			args: args{
				limit:         1,
				endpointLimit: 1,
				req: []*pool.Message{
					newReq(ctx, t), newReq(canceledCtx, t), newReq(ctx, t),
					newReq(ctx, t), newReq(canceledCtx, t), newReq(ctx, t),
					newReq(ctx, t), newReq(canceledCtx, t), newReq(ctx, t),
					newReq(ctx, t), newReq(canceledCtx, t), newReq(ctx, t),
					newReq(ctx, t), newReq(canceledCtx, t), newReq(ctx, t),
					newReq(ctx, t), newReq(canceledCtx, t), newReq(ctx, t),
					newReq(ctx, t), newReq(canceledCtx, t), newReq(ctx, t),
					newReq(ctx, t), newReq(canceledCtx, t), newReq(ctx, t),
				},
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var mockedClient mockClient
			c := New(tt.args.endpointLimit, tt.args.limit, mockedClient.do, mockedClient.doObserve)
			var wg sync.WaitGroup
			wg.Add(len(tt.args.req))
			for idx, req := range tt.args.req {
				req.SetMessageID(int32(idx))
				go func(r *pool.Message) {
					defer wg.Done()
					_, err := c.DoObserve(r, func(*pool.Message) {
						// do nothing
					})
					assert.Error(t, err)
				}(req)
			}
			wg.Wait()
			require.GreaterOrEqual(t, len(tt.args.req), int(mockedClient.num.Load()))
			require.Equal(t, 0, c.endpointQueues.Length())
		})
	}
}
