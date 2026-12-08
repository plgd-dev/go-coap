package limitparallelrequests

import (
	"context"
	"errors"
	"math"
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

func TestEndpointKeyCanonicalization(t *testing.T) {
	opt := func(id message.OptionID, value string) message.Option {
		return message.Option{ID: id, Value: []byte(value)}
	}
	port := func(value ...byte) message.Option {
		return message.Option{ID: message.URIPort, Value: value}
	}
	path := opt(message.URIPath, "x")
	tests := []struct {
		name   string
		first  message.Options
		second message.Options
		equal  bool
	}{
		{name: "absent port equals default port 5683", first: message.Options{path}, second: message.Options{port(0x16, 0x33), path}, equal: true},
		{name: "3-byte default port differs from absent port", first: message.Options{path}, second: message.Options{port(0x00, 0x16, 0x33), path}},
		{name: "port with leading zero", first: message.Options{port(0x50), path}, second: message.Options{port(0x00, 0x50), path}, equal: true},
		{name: "port 5683 differs from 5684", first: message.Options{port(0x16, 0x33), path}, second: message.Options{port(0x16, 0x34), path}},
		{name: "absent port differs from 5684", first: message.Options{path}, second: message.Options{port(0x16, 0x34), path}},
		{name: "absent port differs from port 0", first: message.Options{path}, second: message.Options{port(), path}},
		{name: "empty port equals port 0", first: message.Options{port(), path}, second: message.Options{port(0x00), path}, equal: true},
		{name: "3-byte port differs from its truncated value", first: message.Options{port(0x01, 0x16, 0x33), path}, second: message.Options{port(0x16, 0x33), path}},
		{name: "3-byte port differs from valid port", first: message.Options{port(0x00, 0x00, 0x50), path}, second: message.Options{port(0x50), path}},
		{name: "3-byte zero port differs from port 0", first: message.Options{port(0x00, 0x00, 0x00), path}, second: message.Options{port(), path}},
		{name: "3-byte zero port differs from absent port", first: message.Options{port(0x00, 0x00, 0x00), path}, second: message.Options{path}},
		{name: "5-byte port differs from its truncated value", first: message.Options{port(0x00, 0x00, 0x00, 0x16, 0x34), path}, second: message.Options{port(0x16, 0x34), path}},
		{name: "invalid port raw value tag differs from valid port", first: message.Options{port(0x01, 0x16, 0x34)}, second: message.Options{port(0x16, 0x34)}},
		{name: "different invalid ports differ", first: message.Options{port(0x00, 0x00, 0x50), path}, second: message.Options{port(0x00, 0x00, 0x00, 0x50), path}},
		{name: "different invalid ports of equal length differ", first: message.Options{port(0x00, 0x00, 0x50), path}, second: message.Options{port(0x00, 0x00, 0x51), path}},
		{name: "same invalid port", first: message.Options{port(0x00, 0x00, 0x50), path}, second: message.Options{port(0x00, 0x00, 0x50), path}, equal: true},
		{name: "host case-insensitive", first: message.Options{opt(message.URIHost, "Example.COM"), path}, second: message.Options{opt(message.URIHost, "example.com"), path}, equal: true},
		{name: "host IP literal", first: message.Options{opt(message.URIHost, "[FE80::1]")}, second: message.Options{opt(message.URIHost, "[fe80::1]")}, equal: true},
		{name: "different hosts", first: message.Options{opt(message.URIHost, "example.com")}, second: message.Options{opt(message.URIHost, "example.org")}},
		{name: "host non-ASCII bytes kept", first: message.Options{opt(message.URIHost, "\u00c4.example")}, second: message.Options{opt(message.URIHost, "\u00e4.example")}},
		{name: "path case-sensitive", first: message.Options{opt(message.URIPath, "X")}, second: message.Options{opt(message.URIPath, "x")}},
		{name: "Uri-Query ignored", first: message.Options{path, opt(message.URIQuery, "a=1")}, second: message.Options{path, opt(message.URIQuery, "b=2")}, equal: true},
		{name: "Proxy-Uri query ignored", first: message.Options{opt(message.ProxyURI, "coap://h/p?a=1")}, second: message.Options{opt(message.ProxyURI, "coap://h/p?b=2")}, equal: true},
		{name: "Proxy-Uri query and no query", first: message.Options{opt(message.ProxyURI, "coap://h/p?a=1")}, second: message.Options{opt(message.ProxyURI, "coap://h/p")}, equal: true},
		{name: "Proxy-Uri different path", first: message.Options{opt(message.ProxyURI, "coap://h/p?a=1")}, second: message.Options{opt(message.ProxyURI, "coap://h/q")}},
		{name: "Proxy-Uri fragment ignored", first: message.Options{opt(message.ProxyURI, "coap://h/p#f")}, second: message.Options{opt(message.ProxyURI, "coap://h/p")}, equal: true},
		{name: "Proxy-Uri query and fragment ignored", first: message.Options{opt(message.ProxyURI, "coap://h/p?a=1#f?g")}, second: message.Options{opt(message.ProxyURI, "coap://h/p#x")}, equal: true},
		{name: "Proxy-Uri differs from Uri-Path", first: message.Options{opt(message.ProxyURI, "p")}, second: message.Options{opt(message.URIPath, "p")}},
		{name: "option order matters", first: message.Options{opt(message.URIPath, "a"), opt(message.URIPath, "b")}, second: message.Options{opt(message.URIPath, "b"), opt(message.URIPath, "a")}},
		{name: "duplicate options are counted", first: message.Options{opt(message.URIHost, "h")}, second: message.Options{opt(message.URIHost, "h"), opt(message.URIHost, "h")}},
		{name: "duplicate valid ports are counted", first: message.Options{port(0x50)}, second: message.Options{port(0x50), port(0x50)}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			first := endpointKey(tt.first)
			second := endpointKey(tt.second)
			if tt.equal {
				require.Equal(t, first, second)
				return
			}
			require.NotEqual(t, first, second)
		})
	}
}

func TestEndpointKeyInvalidPortNeverCollidesWithValidPort(t *testing.T) {
	path := message.Option{ID: message.URIPath, Value: []byte("x")}
	validKeys := map[string]uint32{endpointKey(message.Options{path}): defaultCoAPPort}
	for p := uint32(0); p <= math.MaxUint16; p++ {
		buf := make([]byte, 4)
		n, err := message.EncodeUint32(buf, p)
		require.NoError(t, err)
		key := endpointKey(message.Options{{ID: message.URIPort, Value: buf[:n]}, path})
		if prev, ok := validKeys[key]; ok {
			require.Equal(t, uint32(defaultCoAPPort), p, "ports %d and %d share key", prev, p)
			continue
		}
		validKeys[key] = p
	}
	invalidPorts := [][]byte{
		{0x00, 0x00, 0x00},
		{0x00, 0x00, 0x50},
		{0x00, 0x16, 0x33},
		{0x01, 0x16, 0x33},
		{0x00, 0x00, 0x00, 0x00},
		{0x00, 0x00, 0x16, 0x33},
		{0xff, 0xff, 0xff, 0xff},
		{0x00, 0x00, 0x00, 0x00, 0x50},
		{0x01, 0x00, 0x00, 0x00, 0x50},
	}
	invalidKeys := make(map[string]struct{}, len(invalidPorts))
	for _, raw := range invalidPorts {
		key := endpointKey(message.Options{{ID: message.URIPort, Value: raw}, path})
		_, ok := validKeys[key]
		require.False(t, ok, "invalid port %x collides with a valid port", raw)
		_, ok = invalidKeys[key]
		require.False(t, ok, "invalid port %x collides with another invalid port", raw)
		invalidKeys[key] = struct{}{}
	}
}

func TestLimitParallelRequestsEquivalentEndpointsShareEndpointLimit(t *testing.T) {
	tests := []struct {
		name   string
		first  []message.Option
		second []message.Option
	}{
		{
			name:   "URI port leading zero",
			first:  []message.Option{{ID: message.URIPort, Value: []byte{0x50}}},
			second: []message.Option{{ID: message.URIPort, Value: []byte{0x00, 0x50}}},
		},
		{
			name:   "absent URI port and default port",
			second: []message.Option{{ID: message.URIPort, Value: []byte{0x16, 0x33}}},
		},
		{
			name:   "URI host case",
			first:  []message.Option{{ID: message.URIHost, Value: []byte("Example.COM")}},
			second: []message.Option{{ID: message.URIHost, Value: []byte("example.com")}},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			testEquivalentEndpointsShareEndpointLimit(t, tt.first, tt.second)
		})
	}
}

func testEquivalentEndpointsShareEndpointLimit(t *testing.T, firstOpts, secondOpts []message.Option) {
	newRequest := func(opts []message.Option, messageID int32) *pool.Message {
		req := pool.NewMessage(context.Background())
		req.SetCode(codes.GET)
		require.NoError(t, req.SetPath("/x"))
		for _, o := range opts {
			req.SetOptionBytes(o.ID, o.Value)
		}
		req.SetMessageID(messageID)
		return req
	}

	first := newRequest(firstOpts, 1)
	second := newRequest(secondOpts, 2)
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
		t.Fatalf("equivalent endpoint bypassed endpoint limit: request %d started", messageID)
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
