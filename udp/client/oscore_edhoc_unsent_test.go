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
	netclient "github.com/plgd-dev/go-coap/v3/net/client"
	"github.com/plgd-dev/go-coap/v3/net/oscore"
	"github.com/stretchr/testify/require"
)

func newEDHOCMessage3Conn(t *testing.T) (*Conn, *oscore.Processor, *recordingSession) {
	t.Helper()
	clientContext, err := oscore.NewContext(oscore.ContextConfig{
		UnsafeVolatileSenderSequence: true,
		AcceptReplayStateLoss:        true,
		MasterSecret:                 []byte("combined request not sent"),
		SenderID:                     []byte("client"),
		RecipientID:                  []byte("server"),
		EDHOCMessage3:                []byte{0x58, 0x01, 0x03},
	})
	require.NoError(t, err)
	processor, err := oscore.NewProcessor(oscore.ProcessorConfig{Contexts: []*oscore.Context{clientContext}})
	require.NoError(t, err)
	session := newRecordingSession()
	t.Cleanup(func() { _ = session.Close() })
	cfg := DefaultConfig
	cfg.Errors = func(error) {}
	cfg.BlockwiseEnable = false
	cfg.OSCORE = processor
	cc := NewConnWithOpts(session, &cfg)
	t.Cleanup(func() { _ = cc.Close() })

	return cc, processor, session
}

// TestEDHOCCombinedRequestNotSentKeepsMessage3: a combined request whose
// write fails before the datagram left gives its EDHOC message_3 back, and
// the next request on the context carries it (RFC 9668 §3.2.1).
func TestEDHOCCombinedRequestNotSentKeepsMessage3(t *testing.T) {
	cc, processor, session := newEDHOCMessage3Conn(t)
	get := func(ctx context.Context, token message.Token) error {
		req := cc.AcquireMessage(ctx)
		defer cc.ReleaseMessage(req)
		req.SetType(message.Confirmable)
		req.SetCode(codes.GET)
		req.SetToken(token)
		require.NoError(t, req.SetPath("/a"))
		resp, err := cc.Do(req)
		if resp != nil {
			cc.ReleaseMessage(resp)
		}
		return err
	}

	failNextWrite(session, &netclient.RequestNotSentError{Err: context.Canceled})
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	var notSent *netclient.RequestNotSentError
	require.ErrorAs(t, get(ctx, message.Token{1}), &notSent)
	require.True(t, processor.HasPendingEDHOCMessage3(), "a request that was not sent must give message_3 back")

	ctx, cancel = context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	require.Error(t, get(ctx, message.Token{2}))
	require.False(t, processor.HasPendingEDHOCMessage3())
	session.mu.Lock()
	written := append([]*pool.Message(nil), session.written...)
	session.mu.Unlock()
	require.NotEmpty(t, written)
	require.True(t, written[0].HasOption(message.EDHOC), "the next request must carry message_3")
}

// TestQBlockAutoUsesBlock1WhilePendingEDHOCMessage3: in Auto mode a request
// with a body does not use Q-Block1 while a context still has its EDHOC
// message_3 to send, since a Q-Block1 request cannot carry it
// (oscore.ErrEDHOCMessage3QBlock1); Block1 is used instead.
func TestQBlockAutoUsesBlock1WhilePendingEDHOCMessage3(t *testing.T) {
	cc, processor, _ := newEDHOCMessage3Conn(t)
	cc.qBlockwiseMode = blockwise.QBlockwiseAuto
	cc.blockWise = blockwise.New(cc, time.Second, func(error) {}, nil)
	newRequest := func(code codes.Code, body bool) *pool.Message {
		req := cc.AcquireMessage(context.Background())
		t.Cleanup(func() { cc.ReleaseMessage(req) })
		req.SetCode(code)
		req.SetToken(message.Token{3})
		require.NoError(t, req.SetPath("/q"))
		if body {
			req.SetBody(bytes.NewReader([]byte("payload")))
		}
		return req
	}
	put := newRequest(codes.PUT, true)
	route, _ := qBlockOrigin(put.Options())
	cc.qProbeMu.Lock()
	cc.qProbeRoute = route
	cc.qProbeExpires = time.Now().Add(time.Hour)
	cc.qProbeSupported = true
	cc.qProbeMu.Unlock()

	require.True(t, processor.HasPendingEDHOCMessage3())
	useQ, err := cc.selectQBlock(put)
	require.NoError(t, err)
	require.False(t, useQ, "a request with a body must not use Q-Block1 while message_3 is pending")
	useQ, err = cc.selectQBlock(newRequest(codes.GET, false))
	require.NoError(t, err)
	require.True(t, useQ, "a request without a body may still use Q-Block2")

	// The request that takes message_3 may still give it back as not sent,
	// and a Q-Block1 request protected after that would fail.
	_, _, exchange, err := processor.ProtectRequestWithContext(message.Message{Code: codes.GET, Token: message.Token{4}})
	require.NoError(t, err)
	require.True(t, exchange.CarriesEDHOCMessage3())
	useQ, err = cc.selectQBlock(put)
	require.NoError(t, err)
	require.False(t, useQ, "a request with a body must not use Q-Block1 while message_3 may be given back")
	exchange.Abandoned()
	useQ, err = cc.selectQBlock(put)
	require.NoError(t, err)
	require.True(t, useQ, "once the request that took message_3 is abandoned, Q-Block1 is used again")
}
