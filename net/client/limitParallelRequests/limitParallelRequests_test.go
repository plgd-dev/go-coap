package limitparallelrequests

import (
	"context"
	"errors"
	"math"
	"net"
	"net/netip"
	"runtime"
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

// processClient runs process for each request.
type processClient struct {
	process func() error
}

func (c processClient) do(*pool.Message) (*pool.Message, error) {
	return nil, c.process()
}

func (c processClient) doObserve(*pool.Message, func(req *pool.Message)) (Observation, error) {
	return nil, c.process()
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
	coaps := netip.MustParseAddrPort("192.0.2.1:5684")
	ipv6 := netip.MustParseAddrPort("[2001:db8::1]:5683")
	tests := []struct {
		name       string
		first      message.Options
		second     message.Options
		dst        netip.AddrPort
		unknownDst bool
		equal      bool
	}{
		{name: "absent port equals destination port 5683", first: message.Options{path}, second: message.Options{port(0x16, 0x33), path}, equal: true},
		{name: "absent port equals destination port 5684", first: message.Options{path}, second: message.Options{port(0x16, 0x34), path}, dst: coaps, equal: true},
		{name: "absent port differs from 5683 on destination port 5684", first: message.Options{path}, second: message.Options{port(0x16, 0x33), path}, dst: coaps},
		{name: "absent port differs from 5683 on unknown destination", first: message.Options{path}, second: message.Options{port(0x16, 0x33), path}, unknownDst: true},
		{name: "absent host equals destination IPv4 address", first: message.Options{path}, second: message.Options{opt(message.URIHost, "192.0.2.1"), path}, equal: true},
		{name: "absent host equals destination IP-literal", first: message.Options{path}, second: message.Options{opt(message.URIHost, "[2001:DB8:0::1]"), path}, dst: ipv6, equal: true},
		{name: "absent host differs from another IP address", first: message.Options{path}, second: message.Options{opt(message.URIHost, "192.0.2.2"), path}},
		{name: "absent host differs from destination on unknown destination", first: message.Options{path}, second: message.Options{opt(message.URIHost, "192.0.2.1"), path}, unknownDst: true},
		{name: "IP-literal in RFC 5952 form", first: message.Options{opt(message.URIHost, "[fe80:0::1]")}, second: message.Options{opt(message.URIHost, "[FE80::1]")}, equal: true},
		{name: "IP-literal with zone in RFC 5952 form", first: message.Options{opt(message.URIHost, "[fe80:0::1%eth0]")}, second: message.Options{opt(message.URIHost, "[FE80::1%eth0]")}, equal: true},
		{name: "IP-literal zones differ in case", first: message.Options{opt(message.URIHost, "[fe80::1%eth0]")}, second: message.Options{opt(message.URIHost, "[fe80::1%ETH0]")}},
		{name: "IP-literal with zone is not the destination", first: message.Options{path}, second: message.Options{opt(message.URIHost, "[2001:db8::1%eth0]"), path}, dst: ipv6},
		{name: "Proxy-Uri scheme and host case-insensitive", first: message.Options{opt(message.ProxyURI, "COAP://Example.COM/p")}, second: message.Options{opt(message.ProxyURI, "coap://example.com/p")}, equal: true},
		{name: "Proxy-Uri coap default port", first: message.Options{opt(message.ProxyURI, "coap://h:5683/p")}, second: message.Options{opt(message.ProxyURI, "coap://h/p")}, equal: true},
		{name: "Proxy-Uri coaps default port", first: message.Options{opt(message.ProxyURI, "coaps://h:5684/p")}, second: message.Options{opt(message.ProxyURI, "coaps://h/p")}, equal: true},
		{name: "Proxy-Uri coaps with port 5683", first: message.Options{opt(message.ProxyURI, "coaps://h:5683/p")}, second: message.Options{opt(message.ProxyURI, "coaps://h/p")}},
		{name: "Proxy-Uri empty path", first: message.Options{opt(message.ProxyURI, "coap://h")}, second: message.Options{opt(message.ProxyURI, "coap://h/")}, equal: true},
		{name: "Proxy-Uri percent-encoding case-insensitive", first: message.Options{opt(message.ProxyURI, "coap://h/a%2fb%c3%a4")}, second: message.Options{opt(message.ProxyURI, "coap://h/a%2Fb%C3%A4")}, equal: true},
		{name: "Proxy-Uri percent-encoded slash differs from slash", first: message.Options{opt(message.ProxyURI, "coap://h/a%2Fb")}, second: message.Options{opt(message.ProxyURI, "coap://h/a/b")}},
		{name: "Proxy-Uri IPv6 with zone", first: message.Options{opt(message.ProxyURI, "coap://[fe80::1%25eth0]:5683/p")}, second: message.Options{opt(message.ProxyURI, "coap://[FE80:0::1%25eth0]/p")}, equal: true},
		{name: "Proxy-Uri IPv6 zones differ", first: message.Options{opt(message.ProxyURI, "coap://[fe80::1%25eth0]/p")}, second: message.Options{opt(message.ProxyURI, "coap://[fe80::1%25eth1]/p")}},
		{name: "Proxy-Uri IPvFuture literal differs from reg-name", first: message.Options{opt(message.ProxyURI, "coap://[v1.x]/p")}, second: message.Options{opt(message.ProxyURI, "coap://v1.x/p")}},
		{name: "Proxy-Uri IPv4-mapped address with zone", first: message.Options{opt(message.ProxyURI, "coap://[::ffff:1.2.3.4%25eth0]/p")}, second: message.Options{opt(message.ProxyURI, "coap://1.2.3.4/p")}},
		{name: "Proxy-Uri non-ASCII path", first: message.Options{opt(message.ProxyURI, "coap://h/\u00e4")}, second: message.Options{opt(message.ProxyURI, "coap://h/%C3%A4")}, equal: true},
		{name: "Proxy-Uri non-ASCII path with percent-encoded slash", first: message.Options{opt(message.ProxyURI, "coap://h/\u00e4{!/a%2fb")}, second: message.Options{opt(message.ProxyURI, "coap://h/%C3%A4%7B!/a%2Fb")}, equal: true},
		{name: "Proxy-Uri non-ASCII path with brackets", first: message.Options{opt(message.ProxyURI, "coap://h/\u00e4[]")}, second: message.Options{opt(message.ProxyURI, "coap://h/%C3%A4%5B%5D")}, equal: true},
		{name: "Proxy-Uri path with brackets", first: message.Options{opt(message.ProxyURI, "coap://h/a[]")}, second: message.Options{opt(message.ProxyURI, "coap://h/a%5B%5D")}, equal: true},
		{name: "Proxy-Uri non-ASCII path percent-encoded slash differs from slash", first: message.Options{opt(message.ProxyURI, "coap://h/\u00e4/a%2Fb")}, second: message.Options{opt(message.ProxyURI, "coap://h/\u00e4/a/b")}},
		{name: "Proxy-Uri IPv6 with zone differs from host and port", first: message.Options{opt(message.ProxyURI, "coap://[fe80::1%25eth0]/p")}, second: message.Options{opt(message.ProxyURI, "coap://fe80::1%eth0/p")}},
		{name: "Proxy-Uri port with leading zero", first: message.Options{opt(message.ProxyURI, "coap://h:05683/p")}, second: message.Options{opt(message.ProxyURI, "coap://h/p")}, equal: true},
		{name: "Proxy-Uri IPv4-mapped IPv6", first: message.Options{opt(message.ProxyURI, "coap://[::ffff:192.0.2.1]/p")}, second: message.Options{opt(message.ProxyURI, "coap://192.0.2.1/p")}, equal: true},
		{name: "Proxy-Scheme case-insensitive", first: message.Options{opt(message.ProxyScheme, "COAP"), path}, second: message.Options{opt(message.ProxyScheme, "coap"), path}, equal: true},
		{name: "Proxy-Uri path case-sensitive", first: message.Options{opt(message.ProxyURI, "coap://h/P")}, second: message.Options{opt(message.ProxyURI, "coap://h/p")}},
		{name: "Proxy-Uri IP-literal port", first: message.Options{opt(message.ProxyURI, "coap://[fe80::1]:5684/p")}, second: message.Options{opt(message.ProxyURI, "coap://[fe80::1:5684]/p")}},
		{name: "Proxy-Uri IP-literal", first: message.Options{opt(message.ProxyURI, "coap://[FE80:0::1]:5683/p")}, second: message.Options{opt(message.ProxyURI, "coap://[fe80::1]/p")}, equal: true},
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
		{name: "host non-ASCII letters are not case-folded", first: message.Options{opt(message.URIHost, "\u00c4.example")}, second: message.Options{opt(message.URIHost, "\u00e4.example")}},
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
			dst := netip.MustParseAddrPort("192.0.2.1:5683")
			if tt.dst.IsValid() {
				dst = tt.dst
			}
			if tt.unknownDst {
				dst = netip.AddrPort{}
			}
			first := endpointKey(tt.first, dst)
			second := endpointKey(tt.second, dst)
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
	const dstPort = 5683
	dst := netip.AddrPortFrom(netip.MustParseAddr("192.0.2.1"), dstPort)
	validKeys := map[string]uint32{endpointKey(message.Options{path}, dst): dstPort}
	for p := uint32(0); p <= math.MaxUint16; p++ {
		buf := make([]byte, 4)
		n, err := message.EncodeUint32(buf, p)
		require.NoError(t, err)
		key := endpointKey(message.Options{{ID: message.URIPort, Value: buf[:n]}, path}, dst)
		if prev, ok := validKeys[key]; ok {
			require.Equal(t, uint32(dstPort), p, "ports %d and %d share key", prev, p)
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
		key := endpointKey(message.Options{{ID: message.URIPort, Value: raw}, path}, dst)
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
			name:   "absent URI port and destination port",
			second: []message.Option{{ID: message.URIPort, Value: []byte{0x16, 0x33}}},
		},
		{
			name:   "absent URI host and destination IP address",
			second: []message.Option{{ID: message.URIHost, Value: []byte("192.0.2.1")}},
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
	c := New(2, 1, do, (&mockClient{}).doObserve, WithDestination(func() net.Addr {
		return &net.UDPAddr{IP: net.IPv4(192, 0, 2, 1), Port: 5683}
	}))
	require.Equal(t, c.endpointKey(first.Options()), c.endpointKey(second.Options()))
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

func TestLimitParallelRequestsDoRejectsTokenlessObserve(t *testing.T) {
	req := newReq(context.Background(), t)
	req.SetObserve(0)

	var mockedClient mockClient
	c := New(0, 0, mockedClient.do, mockedClient.doObserve)
	_, err := c.Do(req)

	require.ErrorIs(t, err, ErrTokenlessObserve)
	require.Zero(t, mockedClient.num.Load())
	require.Zero(t, c.endpointQueues.Length())
}

func TestLimitParallelRequestsDoAllowsTokenlessObserveCancellation(t *testing.T) {
	req := newReq(context.Background(), t)
	req.SetObserve(1)

	var mockedClient mockClient
	c := New(0, 0, mockedClient.do, mockedClient.doObserve)
	_, err := c.Do(req)

	require.Error(t, err)
	require.NotErrorIs(t, err, ErrTokenlessObserve)
	require.EqualValues(t, 1, mockedClient.num.Load())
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

type testAddr string

func (a testAddr) Network() string { return "test" }
func (a testAddr) String() string  { return string(a) }

func TestDestinationAddrPort(t *testing.T) {
	tests := []struct {
		name string
		addr net.Addr
		want netip.AddrPort
		ok   bool
	}{
		{name: "UDP", addr: &net.UDPAddr{IP: net.IPv4(192, 0, 2, 1), Port: 5684}, want: netip.MustParseAddrPort("192.0.2.1:5684"), ok: true},
		{name: "TCP", addr: &net.TCPAddr{IP: net.ParseIP("2001:db8::1"), Port: 5683}, want: netip.MustParseAddrPort("[2001:db8::1]:5683"), ok: true},
		{name: "IPv4-mapped IPv6", addr: &net.UDPAddr{IP: net.ParseIP("::ffff:192.0.2.1"), Port: 5683}, want: netip.MustParseAddrPort("192.0.2.1:5683"), ok: true},
		{name: "zone dropped", addr: &net.UDPAddr{IP: net.ParseIP("fe80::1"), Port: 5683, Zone: "eth0"}, want: netip.MustParseAddrPort("[fe80::1]:5683"), ok: true},
		{name: "other address type", addr: testAddr("192.0.2.1:5683"), want: netip.MustParseAddrPort("192.0.2.1:5683"), ok: true},
		{name: "unparsable address", addr: testAddr("host:5683")},
		{name: "nil address"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			c := New(0, 0, nil, nil, WithDestination(func() net.Addr { return tt.addr }))
			got, ok := c.destinationAddrPort()
			require.Equal(t, tt.ok, ok)
			require.Equal(t, tt.want, got)
		})
	}
	_, ok := New(0, 0, nil, nil).destinationAddrPort()
	require.False(t, ok, "no destination is set")
}

func TestValidateTokenlessObserve(t *testing.T) {
	tests := []struct {
		name    string
		prepare func(req *pool.Message)
		wantErr bool
	}{
		{name: "no Observe", prepare: func(*pool.Message) {
			// A tokenless request without Observe is allowed.
		}},
		{name: "Observe 1", prepare: func(req *pool.Message) { req.SetObserve(1) }},
		{name: "FETCH Observe 1", prepare: func(req *pool.Message) {
			req.SetCode(codes.FETCH)
			req.SetObserve(1)
		}},
		{name: "Observe 0 with token", prepare: func(req *pool.Message) {
			req.SetToken([]byte{1})
			req.SetObserve(0)
		}},
		{name: "Observe 0", prepare: func(req *pool.Message) { req.SetObserve(0) }, wantErr: true},
		{name: "FETCH Observe 0", prepare: func(req *pool.Message) {
			req.SetCode(codes.FETCH)
			req.SetObserve(0)
		}, wantErr: true},
		{name: "empty Observe", prepare: func(req *pool.Message) {
			req.SetOptionBytes(message.Observe, nil)
		}, wantErr: true},
		{name: "Observe 2", prepare: func(req *pool.Message) { req.SetObserve(2) }, wantErr: true},
		{name: "Observe longer than 3 bytes", prepare: func(req *pool.Message) {
			req.SetOptionBytes(message.Observe, []byte{0, 0, 0, 1})
		}, wantErr: true},
		{name: "two Observe options", prepare: func(req *pool.Message) {
			req.SetObserve(1)
			req.AddOptionBytes(message.Observe, []byte{1})
		}, wantErr: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			req := newReq(context.Background(), t)
			tt.prepare(req)
			err := ValidateTokenlessObserve(req)
			if tt.wantErr {
				require.ErrorIs(t, err, ErrTokenlessObserve)
				return
			}
			require.NoError(t, err)
		})
	}
}

func TestLimitParallelRequestsDoObserveRejectsTokenlessRequest(t *testing.T) {
	req := newReq(context.Background(), t)
	req.SetObserve(0)

	var mockedClient mockClient
	c := New(0, 0, mockedClient.do, mockedClient.doObserve)
	_, err := c.DoObserve(req, func(*pool.Message) {
		// No notification is expected.
	})

	require.ErrorIs(t, err, ErrTokenlessObserve)
	require.Zero(t, mockedClient.num.Load())
}

func TestLimitParallelRequestsCanceledWaitingRequestKeepsEndpointLimit(t *testing.T) {
	t.Run("Do", func(t *testing.T) { testCanceledWaitingRequestKeepsEndpointLimit(t, false) })
	t.Run("DoObserve", func(t *testing.T) { testCanceledWaitingRequestKeepsEndpointLimit(t, true) })
}

func testCanceledWaitingRequestKeepsEndpointLimit(t *testing.T, observe bool) {
	release := make(chan struct{})
	var releaseOnce sync.Once
	releaseAll := func() {
		releaseOnce.Do(func() { close(release) })
	}

	var activeMu sync.Mutex
	active, maxActive := 0, 0
	started := make(chan struct{}, 2)
	process := func() error {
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
		return errors.New("request completed")
	}
	client := processClient{process: process}
	c := New(100, 1, client.do, client.doObserve)
	call := func(req *pool.Message) {
		if observe {
			// An Observe registration needs a token.
			req.SetToken(message.Token("observe"))
			_, _ = c.DoObserve(req, func(*pool.Message) {
				// No notification is expected.
			})
			return
		}
		_, _ = c.Do(req)
	}
	first := newReq(context.Background(), t)
	key := c.endpointKey(first.Options())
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
			call(req)
		}()
	}
	queueLength := func() int {
		length := 0
		c.endpointQueues.LoadWithFunc(key, func(value *endpointQueue) *endpointQueue {
			length = value.waiters.Len()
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
			call(req)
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

func TestLimitParallelRequestsCanceledRequestReleasesGrantedSlot(t *testing.T) {
	c := New(0, 1, (&mockClient{}).do, (&mockClient{}).doObserve)
	key := c.endpointKey(newReq(context.Background(), t).Options())
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	canceled := 0
	for range 100 {
		// The slot is free, so it is granted at once; the canceled context may
		// still win the select, and then the slot must be released.
		if err := c.acquireEndpoint(ctx, key, func() {}); err == nil {
			c.releaseEndpoint(key)
		} else {
			require.ErrorIs(t, err, context.Canceled)
			canceled++
		}
		require.Zero(t, c.endpointQueues.Length())
	}
	require.Positive(t, canceled)
}

func TestLimitParallelRequestsDequeueKeepsGrantedWaiter(t *testing.T) {
	c := New(0, 1, (&mockClient{}).do, (&mockClient{}).doObserve)
	key := c.endpointKey(newReq(context.Background(), t).Options())
	require.NoError(t, c.acquireEndpoint(context.Background(), key, func() {}))

	granted := &endpointWaiter{ready: make(chan struct{})}
	granted.grant()
	require.False(t, c.dequeueEndpoint(key, granted), "a granted waiter holds a slot that its caller must release")
	require.Equal(t, 1, c.endpointQueues.Length())
	c.releaseEndpoint(key)
	require.Zero(t, c.endpointQueues.Length())
}

func TestLimitParallelRequestsCanceledWaitersStress(t *testing.T) {
	const endpointLimit = 2
	var active, maxActive, completed, canceled, unexpected atomic.Int32
	errCompleted := errors.New("request completed")
	do := func(*pool.Message) (*pool.Message, error) {
		first := completed.Add(1) <= endpointLimit
		n := active.Add(1)
		for {
			m := maxActive.Load()
			if n <= m || maxActive.CompareAndSwap(m, n) {
				break
			}
		}
		// The first requests hold all slots until a waiter is canceled, so there
		// is one also when the scheduler runs the requests one after another.
		for deadline := time.Now().Add(10 * time.Second); first && canceled.Load() == 0 && time.Now().Before(deadline); {
			time.Sleep(time.Millisecond)
		}
		time.Sleep(100 * time.Microsecond)
		active.Add(-1)
		return nil, errCompleted
	}
	c := New(0, endpointLimit, do, (&mockClient{}).doObserve)
	start := time.Now()
	debugf := func(format string, args ...any) {
		t.Logf("%v: "+format, append([]any{time.Since(start)}, args...)...)
	}
	var wg sync.WaitGroup
	for i := range 500 {
		req := newReq(context.Background(), t)
		wg.Add(1)
		go func() {
			defer wg.Done()
			// The timeout starts with the request, so a slow scheduler does not
			// expire every request before it is queued.
			ctx, cancel := context.WithTimeout(context.Background(), time.Duration(i%7+1)*100*time.Microsecond)
			defer cancel()
			req.SetContext(ctx)
			_, err := c.Do(req)
			switch {
			case errors.Is(err, context.DeadlineExceeded):
				canceled.Add(1)
			case !errors.Is(err, errCompleted):
				debugf("request %d: unexpected error: %v", i, err)
				unexpected.Add(1)
			}
		}()
	}
	debugf("all requests started, GOMAXPROCS %d", runtime.GOMAXPROCS(0))
	wg.Wait()
	debugf("completed %d, canceled %d, unexpected %d, at most %d at once, %d queues left", completed.Load(), canceled.Load(),
		unexpected.Load(), maxActive.Load(), c.endpointQueues.Length())
	// The test is only meaningful if some waiters were canceled.
	require.Positive(t, canceled.Load())
	require.Positive(t, completed.Load())
	require.Zero(t, unexpected.Load())
	require.LessOrEqual(t, maxActive.Load(), int32(endpointLimit))
	require.Zero(t, c.endpointQueues.Length())
}

// beforeWait is called only when a request has to wait for a slot, once per
// request, and its afterWait once the request stops waiting.
func TestLimitParallelRequestsBeforeWait(t *testing.T) {
	tests := []struct {
		name          string
		limit         int64
		endpointLimit int64
	}{
		{name: "limit", limit: 1},
		{name: "endpointLimit", endpointLimit: 1},
		{name: "both", limit: 1, endpointLimit: 1},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var mutex sync.Mutex
			var before, after int
			release := make(chan struct{})
			started := make(chan struct{}, 2)
			do := func(*pool.Message) (*pool.Message, error) {
				started <- struct{}{}
				<-release
				return pool.NewMessage(context.Background()), nil
			}
			c := New(tt.limit, tt.endpointLimit, do, (&mockClient{}).doObserve, WithBeforeWait(func() func() {
				mutex.Lock()
				defer mutex.Unlock()
				before++
				return func() {
					mutex.Lock()
					defer mutex.Unlock()
					after++
				}
			}))
			counts := func() (int, int) {
				mutex.Lock()
				defer mutex.Unlock()
				return before, after
			}

			var wg sync.WaitGroup
			defer wg.Wait()
			// release before waiting, even if an assertion fails
			releaseAll := sync.OnceFunc(func() { close(release) })
			defer releaseAll()
			req1 := newReq(context.Background(), t)
			req2 := newReq(context.Background(), t)
			wg.Add(1)
			go func() {
				defer wg.Done()
				_, err := c.Do(req1)
				assert.NoError(t, err)
			}()
			<-started
			b, a := counts()
			require.Equal(t, 0, b, "beforeWait called although a slot was free")
			require.Equal(t, 0, a)

			wg.Add(1)
			go func() {
				defer wg.Done()
				_, err := c.Do(req2)
				assert.NoError(t, err)
			}()
			require.Eventually(t, func() bool {
				calls, _ := counts()
				return calls == 1
			}, time.Second, time.Millisecond)
			_, a = counts()
			require.Equal(t, 0, a, "afterWait called while the request waits")

			releaseAll()
			<-started
			wg.Wait()
			b, a = counts()
			require.Equal(t, 1, b)
			require.Equal(t, 1, a)
		})
	}
}

// A request whose wait is canceled calls afterWait too.
func TestLimitParallelRequestsBeforeWaitCanceled(t *testing.T) {
	release := make(chan struct{})
	started := make(chan struct{})
	do := func(*pool.Message) (*pool.Message, error) {
		close(started)
		<-release
		return pool.NewMessage(context.Background()), nil
	}
	var before, after atomic.Int32
	c := New(1, 1, do, (&mockClient{}).doObserve, WithBeforeWait(func() func() {
		before.Add(1)
		return func() { after.Add(1) }
	}))
	done := make(chan struct{})
	defer func() { <-done }()
	releaseAll := sync.OnceFunc(func() { close(release) })
	defer releaseAll()
	req := newReq(context.Background(), t)
	go func() {
		defer close(done)
		_, err := c.Do(req)
		assert.NoError(t, err)
	}()
	<-started
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	_, err := c.Do(newReq(ctx, t))
	require.ErrorIs(t, err, context.DeadlineExceeded)
	require.Equal(t, int32(1), before.Load())
	require.Equal(t, int32(1), after.Load())
	releaseAll()
}
