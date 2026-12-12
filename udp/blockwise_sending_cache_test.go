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
	"github.com/plgd-dev/go-coap/v3/udp"
	"github.com/plgd-dev/go-coap/v3/udp/client"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// The transfers of responses that a peer may continue with Block2 requests
// (RFC 7959 section 2.4) are limited per connection. At the limit, a response
// that needs a stored transfer is replaced by 5.03, a POST is refused before
// its handler runs, and a GET is sent without storing its transfer, as its
// continuations regenerate it.
func TestServerBoundsBlockwiseSendingMessagesCache(t *testing.T) {
	body := bytes.Repeat([]byte{'x'}, 40)
	exact := bytes.Repeat([]byte{'y'}, int(blockwise.SZX16.Size()))

	ld, err := coapNet.NewListenUDP("udp4", "127.0.0.1:0")
	require.NoError(t, err)
	defer func() {
		errC := ld.Close()
		require.NoError(t, errC)
	}()
	var posts atomic.Int32
	sd := udp.NewServer(
		options.WithBlockwise(true, blockwise.SZX16, time.Minute),
		options.WithBlockwiseSendingMessagesCacheMaxEntries(1),
		options.WithHandlerFunc(func(w *responsewriter.ResponseWriter[*client.Conn], r *pool.Message) {
			path, errP := r.Path()
			require.NoError(t, errP)
			if r.Code() == codes.POST {
				posts.Add(1)
			}
			payload := body
			if path == "/exact" {
				payload = exact
			}
			assert.NoError(t, w.SetResponse(codes.Content, message.TextPlain, bytes.NewReader(payload)))
		}),
	)
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		errS := sd.Serve(ld)
		assert.NoError(t, errS)
	}()
	defer func() {
		sd.Stop()
		wg.Wait()
	}()

	// Without BlockWise the client gets each block as the server sends it.
	cc, err := udp.Dial(ld.LocalAddr().String(), options.WithBlockwise(false, blockwise.SZX16, time.Minute))
	require.NoError(t, err)
	defer func() {
		errC := cc.Close()
		require.NoError(t, errC)
		<-cc.Done()
	}()

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	doWithBody := func(code codes.Code, path string, blockOption message.OptionID, blockValue *uint32, reqBody []byte) (codes.Code, []byte, bool) {
		t.Helper()
		req, errR := cc.NewGetRequest(ctx, path)
		require.NoError(t, errR)
		defer cc.ReleaseMessage(req)
		req.SetCode(code)
		if code != codes.GET {
			req.SetContentFormat(message.TextPlain)
			req.SetBody(bytes.NewReader(reqBody))
		}
		if blockValue != nil {
			req.SetOptionUint32(blockOption, *blockValue)
		}
		resp, errD := cc.Do(req)
		require.NoError(t, errD)
		defer cc.ReleaseMessage(resp)
		var got []byte
		if resp.Body() != nil {
			got, errD = resp.ReadBody()
			require.NoError(t, errD)
		}
		block, errB := resp.GetOptionUint32(message.Block2)
		more := false
		if errB == nil {
			_, _, more, errB = blockwise.DecodeBlockOption(block)
			require.NoError(t, errB)
		}
		return resp.Code(), got, more
	}
	do := func(code codes.Code, path string, block2 *uint32) (codes.Code, []byte, bool) {
		t.Helper()
		return doWithBody(code, path, message.Block2, block2, []byte("q"))
	}

	// The first transfer is stored and takes the only entry.
	code, got, more := do(codes.FETCH, "/a", nil)
	require.Equal(t, codes.Content, code)
	require.Equal(t, body[:16], got)
	require.True(t, more)

	// A FETCH whose continuations cannot be served without its transfer gets
	// 5.03.
	code, _, _ = do(codes.FETCH, "/a", nil)
	require.Equal(t, codes.ServiceUnavailable, code)

	// A POST is refused before its handler applies it.
	code, _, _ = do(codes.POST, "/a", nil)
	require.Equal(t, codes.ServiceUnavailable, code)
	require.Zero(t, posts.Load())

	// An intermediate Block1 block of a POST needs no transfer and gets 2.31
	// Continue; the last one, which the handler would get, is refused.
	block1, err := blockwise.EncodeBlockOption(blockwise.SZX16, 0, true)
	require.NoError(t, err)
	code, _, _ = doWithBody(codes.POST, "/upload", message.Block1, &block1, exact)
	require.Equal(t, codes.Continue, code)
	block1, err = blockwise.EncodeBlockOption(blockwise.SZX16, 1, false)
	require.NoError(t, err)
	code, _, _ = doWithBody(codes.POST, "/upload", message.Block1, &block1, []byte("z"))
	require.Equal(t, codes.ServiceUnavailable, code)
	require.Zero(t, posts.Load())

	// A response that fits in its first block needs no transfer.
	code, got, more = do(codes.FETCH, "/exact", nil)
	require.Equal(t, codes.Content, code)
	require.Equal(t, exact, got)
	require.False(t, more)

	// A GET is answered and its continuations regenerate the representation.
	var received []byte
	for num := uint32(0); ; num++ {
		block, errE := blockwise.EncodeBlockOption(blockwise.SZX16, int64(num), false)
		require.NoError(t, errE)
		code, got, more = do(codes.GET, "/a", &block)
		require.Equal(t, codes.Content, code)
		received = append(received, got...)
		if !more {
			break
		}
	}
	require.Equal(t, body, received)
}
