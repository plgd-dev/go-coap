package limitparallelrequests

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/plgd-dev/go-coap/v3/message"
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

func TestLimitParallelRequestsEndpointsAreIndependent(t *testing.T) {
	type endpoint struct {
		path   string
		option message.Option
	}
	tests := []struct {
		name   string
		first  endpoint
		second endpoint
	}{
		{
			name:   "path segment boundaries",
			first:  endpoint{path: "/t1/23"},
			second: endpoint{path: "/t12/3"},
		},
		{
			name:   "CRC64 collision",
			first:  endpoint{path: "/mallory/AAEGCCAEIIOEMAMCAAAIIECC"},
			second: endpoint{path: "/acme/pump"},
		},
		{
			name:   "URI host",
			first:  endpoint{path: "/x", option: message.Option{ID: message.URIHost, Value: []byte("a")}},
			second: endpoint{path: "/x", option: message.Option{ID: message.URIHost, Value: []byte("b")}},
		},
		{
			name:   "URI port",
			first:  endpoint{path: "/x", option: message.Option{ID: message.URIPort, Value: []byte{0x16, 0x33}}},
			second: endpoint{path: "/x", option: message.Option{ID: message.URIPort, Value: []byte{0x16, 0x34}}},
		},
		{
			name:   "Proxy-URI",
			first:  endpoint{option: message.Option{ID: message.ProxyURI, Value: []byte("coap://a/x")}},
			second: endpoint{option: message.Option{ID: message.ProxyURI, Value: []byte("coap://b/x")}},
		},
		{
			name:   "Proxy-Scheme",
			first:  endpoint{path: "/x", option: message.Option{ID: message.ProxyScheme, Value: []byte("coap")}},
			second: endpoint{path: "/x", option: message.Option{ID: message.ProxyScheme, Value: []byte("coaps")}},
		},
	}
	newRequest := func(target endpoint, messageID int32) *pool.Message {
		req := pool.NewMessage(context.Background())
		req.SetCode(codes.GET)
		if target.path != "" {
			require.NoError(t, req.SetPath(target.path))
		}
		if target.option.ID != 0 {
			req.SetOptionBytes(target.option.ID, target.option.Value)
		}
		req.SetMessageID(messageID)
		return req
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			releaseFirst := make(chan struct{})
			var releaseOnce sync.Once
			release := func() {
				releaseOnce.Do(func() { close(releaseFirst) })
			}
			started := make(chan int32, 2)
			do := func(req *pool.Message) (*pool.Message, error) {
				started <- req.MessageID()
				if req.MessageID() == 1 {
					<-releaseFirst
				}
				return nil, errors.New("request completed")
			}
			c := New(2, 1, do, (&mockClient{}).doObserve)
			var wg sync.WaitGroup
			run := func(req *pool.Message) {
				wg.Add(1)
				go func() {
					defer wg.Done()
					_, _ = c.Do(req)
				}()
			}
			defer func() {
				release()
				wg.Wait()
			}()

			run(newRequest(tt.first, 1))
			select {
			case messageID := <-started:
				require.Equal(t, int32(1), messageID)
			case <-time.After(time.Second):
				t.Fatal("first request did not start")
			}
			run(newRequest(tt.second, 2))
			select {
			case messageID := <-started:
				require.Equal(t, int32(2), messageID)
			case <-time.After(time.Second):
				t.Fatal("independent endpoint was blocked by the first request")
			}

			release()
			wg.Wait()
			require.Zero(t, c.endpointQueues.Length())
		})
	}
}

func TestLimitParallelRequestsEquivalentURIPortEncodingsShareEndpointLimit(t *testing.T) {
	newRequest := func(port []byte, messageID int32) *pool.Message {
		req := pool.NewMessage(context.Background())
		req.SetCode(codes.GET)
		require.NoError(t, req.SetPath("/x"))
		req.SetOptionBytes(message.URIPort, port)
		req.SetMessageID(messageID)
		return req
	}

	first := newRequest([]byte{0x50}, 1)
	second := newRequest([]byte{0x00, 0x50}, 2)
	require.Equal(t, endpointKey(first.Options()), endpointKey(second.Options()))

	releaseFirst := make(chan struct{})
	var releaseOnce sync.Once
	release := func() { releaseOnce.Do(func() { close(releaseFirst) }) }
	started := make(chan int32, 2)
	do := func(req *pool.Message) (*pool.Message, error) {
		started <- req.MessageID()
		if req.MessageID() == 1 {
			<-releaseFirst
		}
		return nil, errors.New("request completed")
	}
	c := New(2, 1, do, (&mockClient{}).doObserve)
	var wg sync.WaitGroup
	run := func(req *pool.Message) {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, _ = c.Do(req)
		}()
	}
	defer func() {
		release()
		wg.Wait()
	}()

	run(first)
	select {
	case messageID := <-started:
		require.Equal(t, int32(1), messageID)
	case <-time.After(time.Second):
		t.Fatal("first request did not start")
	}

	run(second)
	select {
	case messageID := <-started:
		t.Fatalf("equivalent port encoding bypassed endpoint limit: request %d started", messageID)
	case <-time.After(25 * time.Millisecond):
	}

	release()
	select {
	case messageID := <-started:
		require.Equal(t, int32(2), messageID)
	case <-time.After(time.Second):
		t.Fatal("queued request did not start after the first request completed")
	}
	wg.Wait()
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
