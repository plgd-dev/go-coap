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
