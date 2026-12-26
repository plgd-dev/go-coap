package tcp

import (
	"bytes"
	"context"
	"errors"
	"io"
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
	"github.com/plgd-dev/go-coap/v3/tcp/client"
	"github.com/plgd-dev/go-coap/v3/tcp/server"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestServerRejectsBlock1BodyAboveConfiguredLimit(t *testing.T) {
	l, err := coapNet.NewTCPListener("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	defer func() {
		require.NoError(t, l.Close())
	}()
	var handlerCalls atomic.Int32
	s := NewServer(
		options.WithBlockwise(true, blockwise.SZX16, time.Second*10),
		options.WithBlockwiseMaxReceiveBodySize(32),
		options.WithHandlerFunc(func(w *responsewriter.ResponseWriter[*client.Conn], _ *pool.Message) {
			handlerCalls.Add(1)
			assert.NoError(t, w.SetResponse(codes.Changed, message.TextPlain, nil))
		}),
	)
	var wg sync.WaitGroup
	defer wg.Wait()
	defer s.Stop()
	wg.Add(1)
	go func() {
		defer wg.Done()
		assert.NoError(t, s.Serve(l))
	}()

	cc, err := Dial(l.Addr().String(), options.WithBlockwise(true, blockwise.SZX16, time.Second*10))
	require.NoError(t, err)
	defer func() {
		require.NoError(t, cc.Close())
	}()
	ctx, cancel := context.WithTimeout(context.Background(), time.Second*10)
	defer cancel()

	require.NoError(t, writeBlockwiseCSM(cc))
	// The blocks of one transfer, as the peer sends them (RFC 7959 section 2.5).
	sendBlock := func(num int64, more bool) (codes.Code, uint32) {
		blockValue, errE := blockwise.EncodeBlockOption(blockwise.SZX16, num, more)
		require.NoError(t, errE)
		req, errR := cc.NewPostRequest(ctx, "/upload", message.AppOctets, bytes.NewReader(bytes.Repeat([]byte{1}, 16)))
		require.NoError(t, errR)
		defer cc.ReleaseMessage(req)
		req.SetToken(message.Token{0x01})
		req.SetOptionUint32(message.Block1, blockValue)
		resp, errD := cc.Do(req)
		require.NoError(t, errD)
		defer cc.ReleaseMessage(resp)
		size1, _ := resp.GetOptionUint32(message.Size1)
		return resp.Code(), size1
	}
	code, _ := sendBlock(0, true)
	require.Equal(t, codes.Continue, code)
	code, _ = sendBlock(1, true)
	require.Equal(t, codes.Continue, code)
	code, size1 := sendBlock(2, false)
	require.Equal(t, codes.RequestEntityTooLarge, code)
	require.Equal(t, uint32(32), size1, "4.13 must carry the limit in Size1 (RFC 7959 section 2.9.3)")
	require.Zero(t, handlerCalls.Load(), "oversized Block1 body must not reach the application")
}

// zeroBody is a body of size zero bytes that is never held in memory, so a
// response can announce a Size2 above the default limit of received responses
// cheaply.
type zeroBody struct {
	size, off int64
}

func (z *zeroBody) Read(p []byte) (int, error) {
	if z.off >= z.size {
		return 0, io.EOF
	}
	n := min(int64(len(p)), z.size-z.off)
	clear(p[:n])
	z.off += n
	return int(n), nil
}

func (z *zeroBody) Seek(offset int64, whence int) (int64, error) {
	switch whence {
	case io.SeekStart:
	case io.SeekCurrent:
		offset += z.off
	case io.SeekEnd:
		offset += z.size
	default:
		return 0, errors.New("invalid whence")
	}
	if offset < 0 {
		return 0, errors.New("negative offset")
	}
	z.off = offset
	return offset, nil
}

// TestBlock2ResponseLimitWiring checks that the limit of received responses,
// configured or the default one, applies to the requests of a client and to
// the requests that a server sends to a connected client.
func TestBlock2ResponseLimitWiring(t *testing.T) {
	const limit = 4096
	for _, tc := range []struct {
		name              string
		requesterIsServer bool
		limit             int64
		bodySize          int64
	}{
		{name: "client configured", limit: limit, bodySize: 8 * limit},
		{name: "server configured", requesterIsServer: true, limit: limit, bodySize: 8 * limit},
		{name: "client default", bodySize: config.DefaultBlockwiseMaxReceiveResponseBodySize + 1},
		{name: "server default", requesterIsServer: true, bodySize: config.DefaultBlockwiseMaxReceiveResponseBodySize + 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			testBlock2ResponseLimitWiring(t, tc.requesterIsServer, tc.limit, tc.bodySize)
		})
	}
}

func testBlock2ResponseLimitWiring(t *testing.T, requesterIsServer bool, limit, bodySize int64) {
	// A handler that answers /large with a body of bodySize, sent in Block2
	// blocks that carry Size2. The server answers /hello after its CSM, for
	// TCP sends block-wise only to a peer that announced it in CSM (RFC 8323
	// section 5.3.2).
	handler := func(conns chan<- *client.Conn) func(*responsewriter.ResponseWriter[*client.Conn], *pool.Message) {
		return func(w *responsewriter.ResponseWriter[*client.Conn], r *pool.Message) {
			path, err := r.Path()
			if err != nil {
				t.Errorf("cannot get path: %v", err)
				return
			}
			var body io.ReadSeeker
			if path == "/large" {
				body = &zeroBody{size: bodySize}
			} else if conns != nil {
				if errW := writeBlockwiseCSM(w.Conn()); errW != nil {
					t.Errorf("cannot write CSM: %v", errW)
				}
				select {
				case conns <- w.Conn():
				default:
				}
			}
			if errS := w.SetResponse(codes.Content, message.AppOctets, body); errS != nil {
				t.Errorf("cannot set response: %v", errS)
			}
		}
	}
	serverConns := make(chan *client.Conn, 1)
	serverOpts := []server.Option{
		options.WithBlockwise(true, blockwise.SZX1024, 5*time.Second),
		options.WithHandlerFunc(handler(serverConns)),
	}
	clientOpts := []Option{
		options.WithBlockwise(true, blockwise.SZX1024, 5*time.Second),
		options.WithHandlerFunc(handler(nil)),
	}
	if limit > 0 {
		if requesterIsServer {
			serverOpts = append(serverOpts, options.WithBlockwiseMaxReceiveResponseBodySize(limit))
		} else {
			clientOpts = append(clientOpts, options.WithBlockwiseMaxReceiveResponseBodySize(limit))
		}
	}

	l, err := coapNet.NewTCPListener("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	defer func() {
		require.NoError(t, l.Close())
	}()
	s := NewServer(serverOpts...)
	var wg sync.WaitGroup
	defer wg.Wait()
	defer s.Stop()
	wg.Add(1)
	go func() {
		defer wg.Done()
		assert.NoError(t, s.Serve(l))
	}()

	cc, err := Dial(l.Addr().String(), clientOpts...)
	require.NoError(t, err)
	defer func() {
		require.NoError(t, cc.Close())
	}()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	require.NoError(t, writeBlockwiseCSM(cc))
	hello, err := cc.Get(ctx, "/hello")
	require.NoError(t, err)
	cc.ReleaseMessage(hello)

	requester := cc
	if requesterIsServer {
		select {
		case requester = <-serverConns:
		case <-ctx.Done():
			require.Fail(t, "server did not see the client")
		}
	}
	start := time.Now()
	response, err := requester.Get(ctx, "/large")
	if err == nil {
		requester.ReleaseMessage(response)
	}
	// The request fails with the rejection, not with its deadline.
	require.ErrorIs(t, err, blockwise.ErrRequestEntityTooLarge)
	require.Less(t, time.Since(start), 3*time.Second)
}
