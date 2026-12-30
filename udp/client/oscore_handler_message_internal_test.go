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
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// The handler of a plaintext request may replace its response with a message
// that has the token of another exchange, such as a notification. Such a
// message is protected for that exchange, or refused once it has ended; the
// connection goes on.
func TestOSCOREHandlerMessageOfAnotherExchange(t *testing.T) {
	const requestToken, observeToken = "x", "t"
	for _, test := range []struct {
		name string
		// token is that of the message the handler sets.
		token string
		// state prepares what the connection knows of observeToken.
		state     func(cc *Conn, pending udpPendingOSCOREResponse)
		observe   int
		size      int
		protected bool
		refused   bool
	}{
		{name: "notification", token: observeToken, state: observedToken, observe: 2, size: 10, protected: true},
		{name: "notification in blocks", token: observeToken, state: observedToken, observe: 2, size: 3000, protected: true},
		{name: "final notification", token: observeToken, state: observedToken, observe: -1, size: 10, protected: true},
		{name: "final notification in blocks", token: observeToken, state: observedToken, observe: -1, size: 3000, protected: true},
		{name: "separate response", token: observeToken, state: func(cc *Conn, pending udpPendingOSCOREResponse) {
			cc.protectedTokensLocked().SetPending(observeToken, pending, time.Now())
		}, observe: 2, size: 10, protected: true},
		{name: "observation ended", token: observeToken, state: endedToken, observe: 2, size: 10, refused: true},
		{name: "observation ended, in blocks", token: observeToken, state: endedToken, observe: 2, size: 3000, refused: true},
		{name: "own response", token: requestToken, state: observedToken, observe: -1, size: 10},
		{name: "own response in blocks", token: requestToken, state: observedToken, observe: -1, size: 3000},
		{name: "unknown token", token: "u", state: observedToken, observe: 2, size: 10},
	} {
		t.Run(test.name, func(t *testing.T) {
			peer, server, _ := newNotSentTestContexts(t)
			processor, err := oscore.NewProcessor(oscore.ProcessorConfig{
				Contexts: []*oscore.Context{server}, PlaintextPolicy: oscore.PlaintextAllowed,
			})
			require.NoError(t, err)
			session := newRecordingSession()
			cfg := DefaultConfig
			cfg.OSCORE = processor
			reported := 0
			cfg.Errors = func(error) { reported++ }
			body := bytes.Repeat([]byte{7}, test.size)
			handled := 0
			cfg.Handler = func(w *responsewriter.ResponseWriter[*Conn], _ *pool.Message) {
				handled++
				msg := w.Conn().AcquireMessage(context.Background())
				msg.SetCode(codes.Content)
				msg.SetToken(message.Token(test.token))
				msg.SetType(message.NonConfirmable)
				if test.observe >= 0 {
					msg.SetObserve(uint32(test.observe))
				}
				msg.SetBody(bytes.NewReader(body))
				w.SetMessage(msg)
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
			receive := func(block int64) {
				request := cc.AcquireMessage(context.Background())
				request.SetCode(codes.POST)
				request.SetType(message.NonConfirmable)
				request.SetMessageID(cc.GetMessageID())
				request.SetToken(message.Token(requestToken))
				if block > 0 {
					value, errB := blockwise.EncodeBlockOption(blockwise.SZX1024, block, false)
					require.NoError(t, errB)
					request.SetOptionUint32(message.Block2, value)
				}
				drop, errP := cc.processIncomingOSCORERequest(request, nil)
				require.NoError(t, errP)
				require.False(t, drop)
				cc.ProcessReceivedMessage(request)
			}
			pending, exchange := notSentTestExchangeOf(t, peer, server, 0)
			cc.oscoreMu.Lock()
			test.state(cc, pending)
			cc.oscoreMu.Unlock()

			receive(0)
			require.Equal(t, 1, handled)
			require.NoError(t, cc.Context().Err(), "the connection goes on")
			if test.refused {
				require.Empty(t, written())
				require.Equal(t, 1, reported)
			} else {
				require.Len(t, written(), 1)
				first := written()[0]
				require.Equal(t, test.protected, first.HasOption(message.OSCORE))
				outer, errO := udpPoolMessageToOSCOREMessage(first)
				require.NoError(t, errO)
				if test.protected {
					outer, errO = peer.UnprotectResponse(outer, exchange)
					require.NoError(t, errO)
				}
				require.Equal(t, message.Token(test.token), first.Token())
				require.Equal(t, body[:min(test.size, 1024)], outer.Payload)
			}
			if test.size <= 1024 {
				return
			}
			// The rest is served only to a plaintext request that the
			// message answers.
			before := len(written())
			receive(1)
			require.Equal(t, 1, handled)
			require.Len(t, written(), before+1)
			rest, err := written()[before].ReadBody()
			require.NoError(t, err)
			if test.token == requestToken {
				require.Equal(t, body[1024:2048], rest)
				return
			}
			require.Equal(t, codes.RequestEntityIncomplete, written()[before].Code())
			require.Empty(t, rest)
		})
	}
}

// observedToken makes the request of pending an observation. oscoreMu is held.
func observedToken(cc *Conn, pending udpPendingOSCOREResponse) {
	cc.storeObservationLocked("t", pending.binding)
}

// endedToken records that the observation of pending ended. oscoreMu is held.
func endedToken(cc *Conn, pending udpPendingOSCOREResponse) {
	cc.protectedTokensLocked().SetEnded("t", tokenRecordOf(pending.binding), time.Now())
}

// The response in blocks of the handler of a plaintext registration sent in
// several Q-Block1 payloads has the token of the first one: it answers that request,
// so it is sent as it is, also after a protected observation with that token.
func TestOSCOREHandlerResponseToFirstPlaintextPayload(t *testing.T) {
	const token = "t"
	peer, server, _ := newNotSentTestContexts(t)
	processor, err := oscore.NewProcessor(oscore.ProcessorConfig{
		Contexts: []*oscore.Context{server}, PlaintextPolicy: oscore.PlaintextAllowed,
	})
	require.NoError(t, err)
	session := newRecordingSession()
	cfg := DefaultConfig
	cfg.OSCORE = processor
	cfg.QBlockwiseMode = blockwise.QBlockwiseAuto
	handled := 0
	cfg.Handler = func(w *responsewriter.ResponseWriter[*Conn], _ *pool.Message) {
		handled++
		assert.NoError(t, w.SetResponse(codes.Content, message.TextPlain, bytes.NewReader(bytes.Repeat([]byte{7}, 3000)),
			message.Option{ID: message.Observe, Value: []byte{1}}))
	}
	cc := NewConnWithOpts(session, &cfg, WithBlockWise(func(cc *Conn) *blockwise.BlockWise[*Conn] {
		return blockwise.New(cc, time.Minute, func(error) {}, nil)
	}))
	defer func() { require.NoError(t, cc.Close()) }()
	cc.oscoreMu.Lock()
	endedToken(cc, notSentTestPendingOf(t, peer, server, 0))
	cc.oscoreMu.Unlock()
	for num, payloadToken := range []string{token, "t1"} {
		request := cc.AcquireMessage(context.Background())
		request.SetCode(codes.FETCH)
		request.SetType(message.NonConfirmable)
		request.SetMessageID(cc.GetMessageID())
		request.SetToken(message.Token(payloadToken))
		request.SetObserve(0)
		block, errB := blockwise.EncodeQBlockOption(blockwise.SZX16, int64(num), num == 0)
		require.NoError(t, errB)
		request.SetOptionUint32(message.QBlock1, block)
		request.SetOptionUint32(message.QBlock2, 0)
		request.SetOptionUint32(message.Size1, 32)
		require.NoError(t, request.SetRequestTag([]byte{1}))
		request.SetBody(bytes.NewReader(bytes.Repeat([]byte{1}, 16)))
		drop, errP := cc.processIncomingOSCORERequest(request, nil)
		require.NoError(t, errP)
		require.False(t, drop)
		cc.ProcessReceivedMessage(request)
	}
	require.Equal(t, 1, handled)
	session.mu.Lock()
	defer session.mu.Unlock()
	require.NotEmpty(t, session.written)
	require.Equal(t, message.Token(token), session.written[0].Token())
	require.False(t, session.written[0].HasOption(message.OSCORE))
}
