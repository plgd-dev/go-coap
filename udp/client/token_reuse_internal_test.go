package client

import (
	"bytes"
	"context"
	"testing"
	"time"

	"github.com/plgd-dev/go-coap/v3/message"
	"github.com/plgd-dev/go-coap/v3/message/codes"
	"github.com/plgd-dev/go-coap/v3/message/pool"
	"github.com/plgd-dev/go-coap/v3/net/blockwise"
	"github.com/plgd-dev/go-coap/v3/net/oscore"
	"github.com/plgd-dev/go-coap/v3/net/responsewriter"
	"github.com/plgd-dev/go-coap/v3/udp/coder"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// A client that got the final response of a FETCH observation, but whose ACK
// was lost, may reuse the token: the answer to the new request is sent while
// the server still waits for the ACK, inside the handler and after it.
func TestTokenReusedBeforeFinalFetchNotificationIsAcknowledged(t *testing.T) {
	for _, test := range []struct {
		name          string
		oscore, outer bool
	}{
		{name: "without OSCORE"},
		{name: "OSCORE", oscore: true},
		{name: "OSCORE with Outer Block-wise", oscore: true, outer: true},
	} {
		for _, code := range []codes.Code{codes.POST, codes.GET, codes.FETCH} {
			for _, inside := range []bool{false, true} {
				name := test.name + ", " + code.String() + ", answered after its handler"
				if inside {
					name = test.name + ", " + code.String() + ", answered in its handler"
				}
				t.Run(name, func(t *testing.T) {
					testTokenReusedBeforeAcknowledgement(t, code, test.oscore, test.outer, inside)
				})
			}
		}
	}
}

func testTokenReusedBeforeAcknowledgement(t *testing.T, code codes.Code, protect, outer, inside bool) {
	t.Helper()
	token := message.Token("t")
	peer, _, processor := newNotSentTestContexts(t)
	session := newRecordingSession()
	cfg := DefaultConfig
	if protect {
		cfg.OSCORE = processor
		cfg.OSCOREOuterBlockwise = outer
		cfg.OSCOREOuterBlockwiseMaxReassembledPayloadSize = 64 * 1024
	}
	write := func(cc *Conn, ctx context.Context, typ message.Type, fill byte) error {
		resp := cc.AcquireMessage(ctx)
		defer cc.ReleaseMessage(resp)
		resp.SetCode(codes.Content)
		resp.SetType(typ)
		resp.SetToken(token)
		resp.SetBody(bytes.NewReader(bytes.Repeat([]byte{fill}, 100)))
		return cc.WriteMessage(resp)
	}
	handled := 0
	var requestContext context.Context
	cfg.Handler = func(w *responsewriter.ResponseWriter[*Conn], r *pool.Message) {
		handled++
		if handled == 1 {
			assert.NoError(t, w.SetResponse(codes.Content, message.TextPlain, bytes.NewReader([]byte("initial")),
				message.Option{ID: message.Observe, Value: []byte{1}}))
			return
		}
		requestContext = context.WithoutCancel(r.Context())
		if inside {
			assert.NoError(t, write(w.Conn(), requestContext, message.NonConfirmable, 'N'))
		}
	}
	cc := NewConnWithOpts(session, &cfg, WithBlockWise(func(cc *Conn) *blockwise.BlockWise[*Conn] {
		return blockwise.New(cc, time.Minute, func(error) {}, nil)
	}))
	defer func() { require.NoError(t, cc.Close()) }()
	written := func() []*pool.Message {
		session.mu.Lock()
		defer session.mu.Unlock()
		return append([]*pool.Message(nil), session.written...)
	}
	receive := func(code codes.Code, options message.Options, payload []byte) oscore.Exchange {
		req := message.Message{
			Code: code, Type: message.NonConfirmable, MessageID: cc.GetMessageID(), Token: token, Options: options, Payload: payload,
		}
		var exchange oscore.Exchange
		if protect {
			var err error
			req, exchange, err = peer.ProtectRequest(req)
			require.NoError(t, err)
		}
		request := cc.AcquireMessage(context.Background())
		request.SetMessage(req)
		if protect && !outer {
			datagram, err := request.MarshalWithEncoder(coder.DefaultCoder)
			require.NoError(t, err)
			require.False(t, cc.processIncomingOSCOREMessage(request, datagram))
		}
		cc.ProcessReceivedMessage(request)
		return exchange
	}
	receive(codes.FETCH, message.Options{{ID: message.Observe, Value: []byte{}}}, []byte("query"))
	require.Equal(t, 1, handled)
	require.Len(t, written(), 1)
	final := make(chan error, 1)
	go func() { final <- write(cc, context.Background(), message.Confirmable, 'F') }()
	require.Eventually(t, func() bool { return len(written()) == 2 }, time.Second, time.Millisecond)

	var payload []byte
	if code != codes.GET {
		payload = []byte("other")
	}
	exchange := receive(code, nil, payload)
	require.Equal(t, 2, handled)
	if !inside {
		require.NoError(t, write(cc, requestContext, message.NonConfirmable, 'N'))
	}
	require.Len(t, written(), 3)
	answer, err := udpPoolMessageToOSCOREMessage(written()[2])
	require.NoError(t, err)
	if protect {
		answer, err = peer.UnprotectResponse(answer, exchange)
		require.NoError(t, err)
	}
	require.Equal(t, bytes.Repeat([]byte{'N'}, 100), answer.Payload)

	ack := pool.NewMessage(context.Background())
	ack.SetCode(codes.Empty)
	ack.SetType(message.Acknowledgement)
	ack.SetMessageID(written()[1].MessageID())
	datagram, err := ack.MarshalWithEncoder(coder.DefaultCoder)
	require.NoError(t, err)
	require.NoError(t, cc.Process(nil, datagram))
	require.NoError(t, <-final)
}
