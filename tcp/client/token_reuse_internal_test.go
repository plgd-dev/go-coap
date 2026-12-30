package client

import (
	"bytes"
	"context"
	"testing"
	"time"

	"github.com/plgd-dev/go-coap/v3/message"
	"github.com/plgd-dev/go-coap/v3/message/codes"
	"github.com/plgd-dev/go-coap/v3/message/pool"
	coapNet "github.com/plgd-dev/go-coap/v3/net"
	"github.com/plgd-dev/go-coap/v3/net/blockwise"
	"github.com/plgd-dev/go-coap/v3/net/responsewriter"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// blockingWriteRecorder calls beforeReturn, if set, after it recorded a frame.
type blockingWriteRecorder struct {
	tcpClientWriteRecorder
	beforeReturn func()
}

func (c *blockingWriteRecorder) Write(p []byte) (int, error) {
	n, err := c.tcpClientWriteRecorder.Write(p)
	if c.beforeReturn != nil {
		c.beforeReturn()
	}
	return n, err
}

// A client that got the final response of a FETCH observation may reuse the
// token before the write of that response returned: the answer to the new
// request is sent once it did, also one written in the handler.
func TestTokenReusedBeforeFinalFetchNotificationWriteReturns(t *testing.T) {
	for _, protect := range []bool{false, true} {
		for _, code := range []codes.Code{codes.POST, codes.GET, codes.FETCH} {
			for _, inside := range []bool{false, true} {
				name := code.String()
				if protect {
					name += ", OSCORE"
				}
				if inside {
					name += ", answered in its handler"
				}
				t.Run(name, func(t *testing.T) { testTokenReusedBeforeWriteReturns(t, code, protect, inside) })
			}
		}
	}
}

func testTokenReusedBeforeWriteReturns(t *testing.T, code codes.Code, protect, inside bool) {
	t.Helper()
	token := message.Token("t")
	peer, _, processor := newNotSentTestContexts(t)
	transport := &blockingWriteRecorder{}
	cfg := DefaultConfig
	if protect {
		cfg.OSCORE = processor
	}
	write := func(cc *Conn, ctx context.Context, fill byte) error {
		resp := cc.AcquireMessage(ctx)
		defer cc.ReleaseMessage(resp)
		resp.SetCode(codes.Content)
		resp.SetToken(token)
		resp.SetBody(bytes.NewReader(bytes.Repeat([]byte{fill}, 100)))
		return cc.WriteMessage(resp)
	}
	handled := make(chan struct{}, 2)
	answered := make(chan error, 1)
	registered := false
	cfg.Handler = func(w *responsewriter.ResponseWriter[*Conn], r *pool.Message) {
		defer func() { handled <- struct{}{} }()
		if !registered {
			registered = true
			assert.NoError(t, w.SetResponse(codes.Content, message.TextPlain, bytes.NewReader([]byte("initial")),
				message.Option{ID: message.Observe, Value: []byte{1}}))
			return
		}
		conn, ctx := w.Conn(), context.WithoutCancel(r.Context())
		answer := func() { answered <- write(conn, ctx, 'N') }
		if inside {
			answer()
			return
		}
		go func() {
			// Once the handler returned and its response was handled.
			time.Sleep(10 * time.Millisecond)
			answer()
		}()
	}
	cc := NewConnWithOpts(coapNet.NewConn(transport), &cfg, WithBlockWise(func(cc *Conn) *blockwise.BlockWise[*Conn] {
		return blockwise.New(cc, time.Minute, func(error) {}, nil)
	}))
	defer func() { require.NoError(t, cc.Close()) }()
	cc.peerBlockWiseTranferEnabled.Store(true)
	transport.writes = nil
	newRequest := func(code codes.Code, options message.Options, payload []byte) *pool.Message {
		req := message.Message{Code: code, Token: token, Options: options, Payload: payload}
		if protect {
			var err error
			req, _, err = peer.ProtectRequest(req)
			require.NoError(t, err)
		}
		request := cc.AcquireMessage(context.Background())
		request.SetMessage(req)
		require.NoError(t, cc.unprotectIncomingRequest(request))
		return request
	}
	cc.ProcessReceivedMessage(newRequest(codes.FETCH, message.Options{{ID: message.Observe, Value: []byte{}}}, []byte("query")))
	<-handled
	require.Len(t, transport.writes, 1)

	var payload []byte
	if code != codes.GET {
		payload = []byte("other")
	}
	request := newRequest(code, nil, payload)
	received := make(chan struct{})
	transport.beforeReturn = func() {
		transport.beforeReturn = nil
		go func() {
			defer close(received)
			cc.ProcessReceivedMessage(request)
		}()
		// The answer is refused, or waits for this write.
		select {
		case err := <-answered:
			answered <- err
		case <-time.After(50 * time.Millisecond):
		}
	}
	require.NoError(t, write(cc, context.Background(), 'F'))
	require.NoError(t, <-answered)
	<-received
	require.Len(t, transport.writes, 3)
}
