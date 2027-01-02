package tcp

import (
	"bytes"
	"context"
	"net"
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
	"github.com/plgd-dev/go-coap/v3/tcp/client"
	"github.com/plgd-dev/go-coap/v3/tcp/coder"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// rawTCPClient exchanges CoAP over TCP messages one at a time, and gets the
// blocks of a response as the server sends them.
type rawTCPClient struct {
	t    *testing.T
	conn net.Conn
	buf  []byte
}

func (c *rawTCPClient) write(m *pool.Message) {
	c.t.Helper()
	data, err := m.MarshalWithEncoder(coder.DefaultCoder)
	require.NoError(c.t, err)
	_, err = c.conn.Write(data)
	require.NoError(c.t, err)
}

// read returns the next message that is not a signal.
func (c *rawTCPClient) read(ctx context.Context) *pool.Message {
	c.t.Helper()
	for {
		m := pool.NewMessage(ctx)
		n, err := m.UnmarshalWithDecoder(coder.DefaultCoder, c.buf)
		if err == nil {
			c.buf = c.buf[n:]
			if m.Code() >= codes.CSM && m.Code() <= codes.Abort {
				continue
			}
			return m
		}
		require.ErrorIs(c.t, err, message.ErrShortRead)
		chunk := make([]byte, 1024)
		require.NoError(c.t, c.conn.SetReadDeadline(time.Now().Add(5*time.Second)))
		n, err = c.conn.Read(chunk)
		require.NoError(c.t, err)
		c.buf = append(c.buf, chunk[:n]...)
	}
}

// The transfers of responses that a peer may continue with Block2 requests are
// limited per TCP connection too; see the UDP test of the same name.
func TestServerBoundsBlockwiseSendingMessagesCache(t *testing.T) {
	body := bytes.Repeat([]byte{'x'}, 40)
	l, err := coapNet.NewTCPListener("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	defer func() {
		errC := l.Close()
		require.NoError(t, errC)
	}()
	var posts atomic.Int32
	s := NewServer(
		options.WithBlockwise(true, blockwise.SZX16, time.Minute),
		options.WithBlockwiseSendingMessagesCacheMaxEntries(1),
		options.WithHandlerFunc(func(w *responsewriter.ResponseWriter[*client.Conn], r *pool.Message) {
			if r.Code() == codes.POST {
				posts.Add(1)
			}
			assert.NoError(t, w.SetResponse(codes.Content, message.TextPlain, bytes.NewReader(body)))
		}),
	)
	var wg sync.WaitGroup
	defer func() {
		s.Stop()
		wg.Wait()
	}()
	wg.Add(1)
	go func() {
		defer wg.Done()
		errS := s.Serve(l)
		assert.NoError(t, errS)
	}()

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	conn, err := net.Dial("tcp", l.Addr().String())
	require.NoError(t, err)
	defer func() {
		_ = conn.Close()
	}()
	c := &rawTCPClient{t: t, conn: conn}
	csm := pool.NewMessage(ctx)
	csm.SetCode(codes.CSM)
	csm.SetOptionBytes(message.TCPBlockWiseTransfer, nil)
	c.write(csm)

	var token byte
	do := func(code codes.Code) *pool.Message {
		token++
		req := pool.NewMessage(ctx)
		req.SetCode(code)
		req.SetToken(message.Token{token})
		require.NoError(t, req.SetPath("/a"))
		if code != codes.GET {
			req.SetContentFormat(message.TextPlain)
			req.SetBody(bytes.NewReader([]byte("q")))
		}
		c.write(req)
		resp := c.read(ctx)
		require.Equal(t, message.Token{token}, resp.Token())
		return resp
	}
	refused := func(resp *pool.Message) {
		require.Equal(t, codes.ServiceUnavailable, resp.Code())
		maxAge, errM := resp.GetOptionUint32(message.MaxAge)
		require.NoError(t, errM)
		require.Equal(t, uint32(1), maxAge)
	}
	firstBlock := func(resp *pool.Message) {
		require.Equal(t, codes.Content, resp.Code())
		got, errR := resp.ReadBody()
		require.NoError(t, errR)
		require.Equal(t, body[:16], got)
	}
	more := func(resp *pool.Message) bool {
		block, errB := resp.GetOptionUint32(message.Block2)
		require.NoError(t, errB)
		_, _, m, errB := blockwise.DecodeBlockOption(block)
		require.NoError(t, errB)
		return m
	}

	// The first transfer is stored and takes the only entry.
	resp := do(codes.FETCH)
	firstBlock(resp)
	require.True(t, more(resp))

	// A POST is refused before its handler runs; a FETCH is handled, but its
	// transfer cannot be stored.
	refused(do(codes.POST))
	require.Zero(t, posts.Load())
	refused(do(codes.FETCH))

	// A GET 2.05 response is sent without storing its transfer.
	resp = do(codes.GET)
	firstBlock(resp)
	require.True(t, more(resp))
}

// The Block option of a message, not the CSM of its peer, tells that it is
// only a part of a transfer. This CSM does not announce block-wise transfer.
func TestServerRefusesContinuationOfNoTransferWithoutPeerBlockwise(t *testing.T) {
	l, err := coapNet.NewTCPListener("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	defer func() { _ = l.Close() }()
	var handled atomic.Int32
	s := NewServer(options.WithHandlerFunc(func(w *responsewriter.ResponseWriter[*client.Conn], _ *pool.Message) {
		handled.Add(1)
		_ = w.SetResponse(codes.Changed, message.TextPlain, nil)
	}))
	defer s.Stop()
	go func() { _ = s.Serve(l) }()

	conn, err := net.Dial("tcp", l.Addr().String())
	require.NoError(t, err)
	defer func() { _ = conn.Close() }()
	c := &rawTCPClient{t: t, conn: conn}
	csm := pool.NewMessage(context.Background())
	csm.SetCode(codes.CSM)
	c.write(csm)
	block, err := blockwise.EncodeBlockOption(blockwise.SZX1024, 1, false)
	require.NoError(t, err)
	for _, option := range []message.OptionID{message.Block1, message.Block2} {
		for _, code := range []codes.Code{codes.POST, codes.PUT, codes.FETCH, codes.PATCH, codes.IPATCH} {
			req := pool.NewMessage(context.Background())
			req.SetCode(code)
			req.SetToken(message.Token{byte(code)})
			require.NoError(t, req.SetPath("/a"))
			req.SetOptionUint32(option, block)
			c.write(req)
			require.Equal(t, codes.RequestEntityIncomplete, c.read(context.Background()).Code(), "%v %v", code, option)
		}
	}
	require.Zero(t, handled.Load())
}

// Without the CSM of the server: the reply that ends the fetch of the rest of
// a notification has no Block2 option when the representation got smaller.
func TestClientTakesUnsplitRestOfNotificationWithoutPeerCSM(t *testing.T) {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	defer func() { _ = l.Close() }()
	accepted := make(chan net.Conn, 1)
	go func() {
		conn, errA := l.Accept()
		if errA == nil {
			accepted <- conn
		}
	}()
	cc, err := Dial(l.Addr().String())
	require.NoError(t, err)
	defer func() { _ = cc.Close() }()
	conn := <-accepted
	defer func() { _ = conn.Close() }()
	server := &rawTCPClient{t: t, conn: conn}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	notifications := make(chan string, 2)
	observeDone := make(chan error, 1)
	go func() {
		_, errO := cc.Observe(ctx, "/a", func(r *pool.Message) {
			got, _ := r.ReadBody()
			notifications <- string(got)
		})
		observeDone <- errO
	}()
	reply := func(req *pool.Message, body string, block2 int64, observe uint32) {
		resp := pool.NewMessage(ctx)
		resp.SetCode(codes.Content)
		resp.SetToken(req.Token())
		if observe != 0 {
			resp.SetObserve(observe)
		}
		if block2 >= 0 {
			block, errE := blockwise.EncodeBlockOption(blockwise.SZX16, block2, true)
			require.NoError(t, errE)
			resp.SetOptionUint32(message.Block2, block)
		}
		resp.SetBody(bytes.NewReader([]byte(body)))
		server.write(resp)
	}
	registration := server.read(ctx)
	reply(registration, "first", -1, 2)
	require.NoError(t, <-observeDone)
	require.Equal(t, "first", <-notifications)

	reply(registration, "0123456789abcdef", 0, 3)
	rest := server.read(ctx)
	require.True(t, rest.HasOption(message.Block2))
	require.NotEqual(t, registration.Token(), rest.Token())
	reply(rest, "small", -1, 0)
	select {
	case got := <-notifications:
		require.Equal(t, "small", got)
	case <-ctx.Done():
		require.Fail(t, "the notification was not delivered")
	}
}

// Without the CSM of the server: a response in a single block is whole, so it
// needs no request that block-wise transfer knows.
func TestClientHandlerGetsSingleBlockResponseWithoutPeerCSM(t *testing.T) {
	l, err := coapNet.NewTCPListener("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	defer func() { _ = l.Close() }()
	block, err := blockwise.EncodeBlockOption(blockwise.SZX1024, 0, false)
	require.NoError(t, err)
	s := NewServer(options.WithHandlerFunc(func(w *responsewriter.ResponseWriter[*client.Conn], _ *pool.Message) {
		_ = w.SetResponse(codes.Content, message.TextPlain, bytes.NewReader([]byte("whole")))
		w.Message().SetOptionUint32(message.Block2, block)
	}))
	defer s.Stop()
	go func() { _ = s.Serve(l) }()

	responses := make(chan string, 1)
	cc, err := Dial(l.Addr().String(), options.WithHandlerFunc(func(_ *responsewriter.ResponseWriter[*client.Conn], r *pool.Message) {
		got, _ := r.ReadBody()
		responses <- string(got)
	}))
	require.NoError(t, err)
	defer func() { _ = cc.Close() }()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	req, err := cc.NewGetRequest(ctx, "/a")
	require.NoError(t, err)
	defer cc.ReleaseMessage(req)
	require.NoError(t, cc.WriteMessage(req))
	select {
	case got := <-responses:
		require.Equal(t, "whole", got)
	case <-ctx.Done():
		require.Fail(t, "the response was not delivered")
	}
}
