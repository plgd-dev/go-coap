package udp_test

import (
	"bytes"
	"context"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/plgd-dev/go-coap/v3/message"
	"github.com/plgd-dev/go-coap/v3/message/codes"
	"github.com/plgd-dev/go-coap/v3/message/pool"
	coapNet "github.com/plgd-dev/go-coap/v3/net"
	"github.com/plgd-dev/go-coap/v3/net/blockwise"
	"github.com/plgd-dev/go-coap/v3/net/responsewriter"
	"github.com/plgd-dev/go-coap/v3/options"
	"github.com/plgd-dev/go-coap/v3/options/config"
	"github.com/plgd-dev/go-coap/v3/udp"
	"github.com/plgd-dev/go-coap/v3/udp/client"
	"github.com/plgd-dev/go-coap/v3/udp/server"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

var sendingCacheBody = bytes.Repeat([]byte{'x'}, 40)

type sendingCacheResponse struct {
	code   codes.Code
	body   []byte
	more   bool
	maxAge uint32
}

// sendingCacheClient sends requests whose responses it gets block by block, as
// it does not use BlockWise.
type sendingCacheClient struct {
	t  *testing.T
	cc *client.Conn
}

func (c sendingCacheClient) do(ctx context.Context, code codes.Code, path string, opts ...message.Option) sendingCacheResponse {
	c.t.Helper()
	return c.doWithBody(ctx, code, path, nil, []byte("q"), opts...)
}

// doWithBody sends a request with token, unless it is nil, and body.
func (c sendingCacheClient) doWithBody(ctx context.Context, code codes.Code, path string, token message.Token, body []byte, opts ...message.Option) sendingCacheResponse {
	c.t.Helper()
	req, err := c.cc.NewGetRequest(ctx, path)
	require.NoError(c.t, err)
	defer c.cc.ReleaseMessage(req)
	req.SetCode(code)
	if token != nil {
		req.SetToken(token)
	}
	if code != codes.GET && code != codes.DELETE {
		req.SetContentFormat(message.TextPlain)
		req.SetBody(bytes.NewReader(body))
	}
	for _, o := range opts {
		req.AddOptionBytes(o.ID, o.Value)
	}
	resp, err := c.cc.Do(req)
	require.NoError(c.t, err)
	defer c.cc.ReleaseMessage(resp)
	got := sendingCacheResponse{code: resp.Code()}
	if resp.Body() != nil {
		got.body, err = resp.ReadBody()
		require.NoError(c.t, err)
	}
	if block, errB := resp.GetOptionUint32(message.Block2); errB == nil {
		_, _, got.more, errB = blockwise.DecodeBlockOption(block)
		require.NoError(c.t, errB)
	}
	got.maxAge, _ = resp.GetOptionUint32(message.MaxAge)
	return got
}

func sendingCacheBlockOption(t *testing.T, id message.OptionID, num int64, more bool) message.Option {
	t.Helper()
	value, err := blockwise.EncodeBlockOption(blockwise.SZX16, num, more)
	require.NoError(t, err)
	buf := make([]byte, 4)
	n, err := message.EncodeUint32(buf, value)
	require.NoError(t, err)
	return message.Option{ID: id, Value: buf[:n]}
}

// startSendingCacheServer serves handler with a sending messages cache of
// maxEntries, and returns a client that does not use BlockWise.
func startSendingCacheServer(t *testing.T, maxEntries int, transferTimeout time.Duration, handler func(w *responsewriter.ResponseWriter[*client.Conn], r *pool.Message), opts ...server.Option) sendingCacheClient {
	t.Helper()
	ld, err := coapNet.NewListenUDP("udp4", "127.0.0.1:0")
	require.NoError(t, err)
	t.Cleanup(func() {
		errC := ld.Close()
		require.NoError(t, errC)
	})
	opts = append([]server.Option{
		options.WithBlockwise(true, blockwise.SZX16, transferTimeout),
		options.WithBlockwiseSendingMessagesCacheMaxEntries(maxEntries),
		options.WithHandlerFunc(handler),
	}, opts...)
	sd := udp.NewServer(opts...)
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		errS := sd.Serve(ld)
		assert.NoError(t, errS)
	}()
	t.Cleanup(func() {
		sd.Stop()
		wg.Wait()
	})
	cc, err := udp.Dial(ld.LocalAddr().String(),
		options.WithBlockwise(false, blockwise.SZX16, time.Minute),
		options.WithLimitClientParallelRequest(16),
		options.WithLimitClientEndpointParallelRequest(16),
		// Concurrent requests are outstanding at once (RFC 7252 section 4.7).
		options.WithTransmission(16, 2*time.Second, 4),
	)
	require.NoError(t, err)
	t.Cleanup(func() {
		errC := cc.Close()
		require.NoError(t, errC)
		<-cc.Done()
	})
	return sendingCacheClient{t: t, cc: cc}
}

// The transfers of responses that a peer may continue with Block2 requests
// (RFC 7959 section 2.4) are limited per connection. At the limit, a request
// that must not be repeated is refused before its handler runs, a GET 2.05
// response is sent without storing its transfer, as its continuations
// regenerate it, and another response that needs a transfer gets 5.03.
func TestServerBoundsBlockwiseSendingMessagesCache(t *testing.T) {
	exact := bytes.Repeat([]byte{'y'}, int(blockwise.SZX16.Size()))
	var handled sync.Map
	var uploaded atomic.Value
	c := startSendingCacheServer(t, 1, time.Minute, func(w *responsewriter.ResponseWriter[*client.Conn], r *pool.Message) {
		path, errP := r.Path()
		if errP != nil {
			t.Errorf("cannot get path: %v", errP)
			return
		}
		if path == "/upload" {
			body, errB := r.ReadBody()
			if errB != nil {
				t.Errorf("cannot read body: %v", errB)
				return
			}
			uploaded.Store(string(body))
		}
		count, _ := handled.LoadOrStore(r.Code().String()+path, new(atomic.Int32))
		count.(*atomic.Int32).Add(1)
		code, payload := codes.Content, sendingCacheBody
		switch {
		case path == "/exact":
			payload = exact
		case path == "/missing":
			code = codes.NotFound
		case r.Code() == codes.DELETE:
			code = codes.Deleted
		}
		assert.NoError(t, w.SetResponse(code, message.TextPlain, bytes.NewReader(payload)))
	})
	handledCount := func(code codes.Code, path string) int32 {
		count, ok := handled.Load(code.String() + path)
		if !ok {
			return 0
		}
		return count.(*atomic.Int32).Load()
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	refused := func(got sendingCacheResponse) {
		t.Helper()
		require.Equal(t, codes.ServiceUnavailable, got.code)
		require.Equal(t, uint32(1), got.maxAge)
	}

	// The first transfer is stored and takes the only entry.
	fillToken := message.Token("fill")
	got := c.doWithBody(ctx, codes.FETCH, "/a", fillToken, []byte("q"))
	require.Equal(t, codes.Content, got.code)
	require.Equal(t, sendingCacheBody[:16], got.body)
	require.True(t, got.more)

	// A FETCH whose continuations cannot be served without its transfer gets
	// 5.03; it is safe, so its handler may run.
	refused(c.do(ctx, codes.FETCH, "/a"))

	// A response that fits in its first block needs no transfer.
	got = c.do(ctx, codes.FETCH, "/exact")
	require.Equal(t, codes.Content, got.code)
	require.Equal(t, exact, got.body)
	require.False(t, got.more)

	// A POST, a PATCH and a FETCH Observe registration are refused before
	// their handler runs.
	refused(c.do(ctx, codes.POST, "/a"))
	refused(c.do(ctx, codes.POST, "/exact"))
	refused(c.do(ctx, codes.PATCH, "/a"))
	refused(c.do(ctx, codes.FETCH, "/obs", message.Option{ID: message.Observe, Value: []byte{}}))
	require.Zero(t, handledCount(codes.POST, "/a"))
	require.Zero(t, handledCount(codes.POST, "/exact"))
	require.Zero(t, handledCount(codes.PATCH, "/a"))
	require.Zero(t, handledCount(codes.FETCH, "/obs"))

	// An intermediate Block1 block of a POST needs no transfer and gets 2.31
	// Continue; the last one, which the handler would get, is refused.
	uploadToken := message.Token("upload")
	got = c.doWithBody(ctx, codes.POST, "/upload", uploadToken, exact, sendingCacheBlockOption(t, message.Block1, 0, true))
	require.Equal(t, codes.Continue, got.code)
	lastBlock := func() sendingCacheResponse {
		return c.doWithBody(ctx, codes.POST, "/upload", uploadToken, []byte("q"), sendingCacheBlockOption(t, message.Block1, 1, false))
	}
	refused(lastBlock())
	require.Zero(t, handledCount(codes.POST, "/upload"))

	// Once the client retrieved the last block of the stored transfer with
	// its token, which ends it, it repeats the refused block, whose transfer was kept, and the
	// handler gets the whole body (RFC 7959 section 2.3).
	for num := int64(1); ; num++ {
		got = c.doWithBody(ctx, codes.FETCH, "/a", fillToken, []byte("q"), sendingCacheBlockOption(t, message.Block2, num, false))
		require.Equal(t, codes.Content, got.code)
		if !got.more {
			break
		}
	}
	got = lastBlock()
	require.Equal(t, codes.Content, got.code)
	require.True(t, got.more)
	require.Equal(t, int32(1), handledCount(codes.POST, "/upload"))
	require.Equal(t, string(exact)+"q", uploaded.Load())

	// The transfer of the response to the POST takes the entry again. A
	// DELETE is refused before its handler runs: a retry after the deletion
	// would not get the response that reports it.
	refused(c.do(ctx, codes.DELETE, "/a"))
	require.Zero(t, handledCount(codes.DELETE, "/a"))

	// A PUT or a GET without 2.05 is handled, as the client may repeat it,
	// but its response in blocks cannot be resumed: a continuation would not
	// regenerate it from the block it asks for.
	refused(c.do(ctx, codes.PUT, "/a"))
	refused(c.do(ctx, codes.GET, "/missing"))
	require.Equal(t, int32(1), handledCount(codes.PUT, "/a"))
	require.Equal(t, int32(1), handledCount(codes.GET, "/missing"))

	// A GET 2.05 response is sent, and its continuations regenerate it.
	var received []byte
	for num := int64(0); ; num++ {
		got = c.do(ctx, codes.GET, "/a", sendingCacheBlockOption(t, message.Block2, num, false))
		require.Equal(t, codes.Content, got.code)
		received = append(received, got.body...)
		if !got.more {
			break
		}
	}
	require.Equal(t, sendingCacheBody, received)
}

// A request that must not be repeated reaches its handler only with an entry
// reserved for the transfer of its response, so concurrent requests cannot
// all pass the check and get 5.03 after their handler applied them.
func TestServerReservesBlockwiseSendingEntryBeforeHandler(t *testing.T) {
	const limit, requests = 2, 8
	release := make(chan struct{})
	var inHandler atomic.Int32
	c := startSendingCacheServer(t, limit, time.Minute, func(w *responsewriter.ResponseWriter[*client.Conn], _ *pool.Message) {
		inHandler.Add(1)
		<-release
		assert.NoError(t, w.SetResponse(codes.Changed, message.TextPlain, bytes.NewReader(sendingCacheBody)))
	}, options.WithProcessReceivedMessageFunc(func(req *pool.Message, cc *client.Conn, handler config.HandlerFunc[*client.Conn]) {
		go cc.ProcessReceivedMessageWithHandler(req, handler)
	}))
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	var refused, changed atomic.Int32
	var wg sync.WaitGroup
	for range requests {
		wg.Add(1)
		go func() {
			defer wg.Done()
			got := c.do(ctx, codes.POST, "/a")
			switch got.code {
			case codes.ServiceUnavailable:
				refused.Add(1)
			case codes.Changed:
				assert.True(t, got.more)
				changed.Add(1)
			default:
				assert.Failf(t, "unexpected response", "%v", got.code)
			}
		}()
	}
	// Each request is either refused or waits in its handler.
	assert.Eventually(t, func() bool {
		return inHandler.Load()+refused.Load() == requests
	}, 5*time.Second, time.Millisecond, "in handler %d, refused %d", inHandler.Load(), refused.Load())
	close(release)
	wg.Wait()
	require.Equal(t, int32(limit), inHandler.Load())
	require.Equal(t, int32(limit), changed.Load())
	require.Equal(t, int32(requests-limit), refused.Load())
}

// A store into the full cache reclaims the transfers that expired, without
// waiting for the periodic check.
func TestServerReclaimsExpiredBlockwiseSendingEntries(t *testing.T) {
	c := startSendingCacheServer(t, 1, time.Second, func(w *responsewriter.ResponseWriter[*client.Conn], _ *pool.Message) {
		assert.NoError(t, w.SetResponse(codes.Content, message.TextPlain, bytes.NewReader(sendingCacheBody)))
	}, options.WithPeriodicRunner(func(func(time.Time) bool) {
		// The periodic check never runs.
	}))
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	got := c.do(ctx, codes.FETCH, "/a")
	require.Equal(t, codes.Content, got.code)
	require.True(t, got.more)
	require.Eventually(t, func() bool {
		return c.do(ctx, codes.FETCH, "/a").code == codes.Content
	}, 5*time.Second, 50*time.Millisecond)
}
