package client

import (
	"context"
	"testing"
	"time"

	"github.com/plgd-dev/go-coap/v3/message"
	"github.com/plgd-dev/go-coap/v3/message/codes"
	"github.com/plgd-dev/go-coap/v3/message/pool"
	"github.com/plgd-dev/go-coap/v3/net/blockwise"
	coapClient "github.com/plgd-dev/go-coap/v3/net/client"
	"github.com/plgd-dev/go-coap/v3/net/responsewriter"
	"github.com/stretchr/testify/require"
)

func TestReceivedMessageMetadataCapturedBeforeDelivery(t *testing.T) {
	session := newRecordingSession()
	defer session.Close()
	cfg := DefaultConfig
	cfg.BlockwiseEnable = false
	cfg.Errors = func(err error) { t.Error(err) }
	cfg.Handler = func(w *responsewriter.ResponseWriter[*Conn], req *pool.Message) {
		require.NoError(t, w.SetResponse(codes.Content, message.TextPlain, nil))
		// Simulate immediate reuse after transferring ownership to a handler.
		req.Reset()
		req.SetOptionUint32(message.QBlock2, 0)
	}
	cc := NewConnWithOpts(session, &cfg)
	cc.qDatagramLimit = 1
	req := pool.NewMessage(context.Background())
	req.SetCode(codes.GET)
	req.SetType(message.NonConfirmable)
	req.SetMessageID(123)
	req.SetToken([]byte("owner"))
	cc.ProcessReceivedMessageWithHandler(req, cc.handleReq)

	written := session.lastWritten()
	require.NotNil(t, written)
	require.Equal(t, codes.Content, written.Code(),
		"reused input options must not enable Q datagram validation")
	require.Equal(t, message.Confirmable, written.Type(),
		"reused input options must not change the original response mode")
}

func TestHijackedResponseCanBeReleasedImmediately(t *testing.T) {
	session := newRecordingSession()
	defer session.Close()
	cfg := DefaultConfig
	cfg.BlockwiseEnable = true
	cfg.Errors = func(err error) { t.Error(err) }
	cc := NewConnWithOpts(session, &cfg, WithBlockWise(func(cc *Conn) *blockwise.BlockWise[*Conn] {
		return blockwise.New(cc, time.Minute, func(err error) { t.Error(err) }, nil)
	}))
	defer func() { require.NoError(t, cc.Close()) }()

	for i := 0; i < 100; i++ {
		token := message.Token{byte(i + 1)}
		responses, removeHandler, err := coapClient.RegisterRequestHandler(
			token, cc.tokenHandlerContainer, &cc.tokenlessHandler,
		)
		require.NoError(t, err)
		released := make(chan struct{})
		go func() {
			response := <-responses
			cc.ReleaseMessage(response)
			close(released)
		}()

		response := cc.AcquireMessage(context.Background())
		response.SetType(message.Confirmable)
		response.SetCode(codes.Content)
		response.SetMessageID(int32(i + 1))
		response.SetToken(token)
		cc.ProcessReceivedMessageWithHandler(response, cc.handleReq)

		<-released
		require.NoError(t, removeHandler(nil))
	}
}
