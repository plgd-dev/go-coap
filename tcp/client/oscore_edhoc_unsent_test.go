package client

import (
	"context"
	"net"
	"testing"

	"github.com/plgd-dev/go-coap/v3/message"
	"github.com/plgd-dev/go-coap/v3/message/codes"
	coapNet "github.com/plgd-dev/go-coap/v3/net"
	netClient "github.com/plgd-dev/go-coap/v3/net/client"
	"github.com/plgd-dev/go-coap/v3/net/oscore"
	"github.com/plgd-dev/go-coap/v3/tcp/coder"
	"github.com/stretchr/testify/require"
)

func newTCPEDHOCMessage3Conn(t *testing.T, transport net.Conn) (*Conn, *oscore.Processor) {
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
	cfg := DefaultConfig
	cfg.DisableTCPSignalMessageCSM = true
	cfg.OSCORE = processor
	cc := NewConnWithOpts(coapNet.NewConn(transport), &cfg)
	t.Cleanup(func() { _ = cc.Close() })
	return cc, processor
}

func writeTCPEDHOCRequest(ctx context.Context, t *testing.T, cc *Conn, token message.Token) error {
	t.Helper()
	req := cc.AcquireMessage(ctx)
	defer cc.ReleaseMessage(req)
	req.SetCode(codes.GET)
	req.SetToken(token)
	require.NoError(t, req.SetPath("/a"))
	return cc.writeProtectedRequest(req)
}

// TestTCPEDHOCCombinedRequestNotSentKeepsMessage3: a combined request that was
// certainly not written gives its EDHOC message_3 back, and the next request
// on the context carries it (RFC 9668 §3.2.1).
func TestTCPEDHOCCombinedRequestNotSentKeepsMessage3(t *testing.T) {
	transport := &tcpClientWriteRecorder{}
	cc, processor := newTCPEDHOCMessage3Conn(t, transport)
	canceled, cancel := context.WithCancel(context.Background())
	cancel()
	var notSent *netClient.RequestNotSentError
	require.ErrorAs(t, writeTCPEDHOCRequest(canceled, t, cc, message.Token{1}), &notSent)
	require.Empty(t, transport.writes)
	require.True(t, processor.HasPendingEDHOCMessage3(), "a request that was not sent must give message_3 back")

	require.NoError(t, writeTCPEDHOCRequest(context.Background(), t, cc, message.Token{2}))
	require.True(t, processor.HasPendingEDHOCMessage3(), "an unanswered request may still give message_3 back")
	cc.abandonEDHOCMessage3(message.Token{2})
	require.False(t, processor.HasPendingEDHOCMessage3())
	require.Len(t, transport.writes, 1)
	written := message.Message{Options: make(message.Options, 0, 16)}
	_, err := coder.DefaultCoder.Decode(transport.writes[0], &written)
	require.NoError(t, err)
	require.True(t, written.Options.HasOption(message.EDHOC), "the next request must carry message_3")
}

// TestTCPEDHOCCombinedRequestWriteFailedDropsMessage3: a write that may have
// delivered the frame does not give message_3 back, since the Responder may
// already hold the session.
func TestTCPEDHOCCombinedRequestWriteFailedDropsMessage3(t *testing.T) {
	cc, processor := newTCPEDHOCMessage3Conn(t, &tcpClientWriteDeadlineFailure{})
	err := writeTCPEDHOCRequest(context.Background(), t, cc, message.Token{1})
	require.Error(t, err)
	var notSent *netClient.RequestNotSentError
	require.NotErrorAs(t, err, &notSent)
	require.False(t, processor.HasPendingEDHOCMessage3())
}
