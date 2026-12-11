package tcp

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
	"github.com/plgd-dev/go-coap/v3/tcp/client"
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
