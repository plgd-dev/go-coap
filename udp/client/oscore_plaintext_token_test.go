package client

import (
	"context"
	"testing"

	"github.com/plgd-dev/go-coap/v3/message"
	"github.com/plgd-dev/go-coap/v3/message/codes"
	"github.com/plgd-dev/go-coap/v3/message/pool"
	"github.com/plgd-dev/go-coap/v3/net/oscore"
	"github.com/stretchr/testify/require"
)

const plaintextTokenSecret = "plaintext request reuses a token"

func newPlaintextTokenConn(t *testing.T) *Conn {
	t.Helper()
	clientContext, err := oscore.NewContext(oscore.ContextConfig{
		UnsafeVolatileSenderSequence: true,
		AcceptReplayStateLoss:        true,
		MasterSecret:                 []byte(plaintextTokenSecret),
		SenderID:                     []byte("client"),
		RecipientID:                  []byte("server"),
	})
	require.NoError(t, err)
	processor, err := oscore.NewProcessor(oscore.ProcessorConfig{
		Contexts:           []*oscore.Context{clientContext},
		PlaintextAllowlist: oscore.IsWellKnownEDHOC,
	})
	require.NoError(t, err)
	session := newRecordingSession()
	t.Cleanup(func() { _ = session.Close() })
	cfg := DefaultConfig
	cfg.Errors = func(error) {}
	cfg.BlockwiseEnable = false
	cfg.OSCORE = processor
	cc := NewConnWithOpts(session, &cfg)
	t.Cleanup(func() { _ = cc.Close() })
	return cc
}

// sendRequest protects req as the connection would before sending it and
// returns the function that marks it sent.
func sendRequest(t *testing.T, cc *Conn, code codes.Code, path string, token message.Token) func(bool) {
	t.Helper()
	_, finish := sendWireRequest(t, cc, code, path, token)
	return finish
}

// sendWireRequest is sendRequest that also returns the request as sent.
func sendWireRequest(t *testing.T, cc *Conn, code codes.Code, path string, token message.Token) (message.Message, func(bool)) {
	t.Helper()
	req := cc.AcquireMessage(context.Background())
	defer cc.ReleaseMessage(req)
	req.SetCode(code)
	req.SetToken(token)
	require.NoError(t, req.SetPath(path))
	wire, finish, err := cc.protectRequestMessage(req)
	require.NoError(t, err)
	sent, err := udpPoolMessageToOSCOREMessage(wire)
	require.NoError(t, err)
	return sent, finish
}

func unprotectedResponse(cc *Conn, code codes.Code, token message.Token) error {
	resp := pool.NewMessage(context.Background())
	resp.SetCode(code)
	resp.SetToken(token)
	return cc.unprotectIncomingResponse(resp)
}

// TestPlaintextRequestSupersedesCompletedExchange: a protected request
// completed by an unprotected 4.01 keeps its exchange, so that a late
// authenticated response can still be matched. A plaintext request that
// reuses its token ends it: the plaintext response is accepted instead of
// being dropped as one that must be protected.
func TestPlaintextRequestSupersedesCompletedExchange(t *testing.T) {
	cc := newPlaintextTokenConn(t)
	token := message.Token{0x51}
	protected, finish := sendWireRequest(t, cc, codes.GET, "/resource", token)
	finish(true)
	require.NoError(t, unprotectedResponse(cc, codes.Unauthorized, token))
	require.True(t, cc.requiresOSCOREResponse(token))

	sendRequest(t, cc, codes.POST, "/.well-known/edhoc", token)(true)
	require.False(t, cc.requiresOSCOREResponse(token))
	require.NoError(t, unprotectedResponse(cc, codes.Changed, token))

	// A late authenticated response to the superseded protected request
	// is not delivered as the answer to the plaintext one.
	serverContext, err := oscore.NewContext(oscore.ContextConfig{
		UnsafeVolatileSenderSequence: true,
		AcceptReplayStateLoss:        true,
		MasterSecret:                 []byte(plaintextTokenSecret),
		SenderID:                     []byte("server"),
		RecipientID:                  []byte("client"),
	})
	require.NoError(t, err)
	_, serverExchange, err := serverContext.UnprotectRequest(protected)
	require.NoError(t, err)
	late, err := serverContext.ProtectResponse(message.Message{
		Code: codes.Content, Token: token, Payload: []byte("late"),
	}, serverExchange)
	require.NoError(t, err)
	resp := pool.NewMessage(context.Background())
	resp.SetMessage(late)
	require.ErrorIs(t, cc.unprotectIncomingResponse(resp), oscore.ErrNoSecurityContext)
}

// TestPlaintextRequestKeepsObservation: an active observation with the
// token keeps its requirement.
func TestPlaintextRequestKeepsObservation(t *testing.T) {
	cc := newPlaintextTokenConn(t)
	token := message.Token{0x53}
	sendRequest(t, cc, codes.GET, "/resource", token)(true)
	cc.oscoreMu.Lock()
	cc.oscoreObservations[string(token)] = udpOSCORERequestContext{}
	cc.oscoreMu.Unlock()
	sendRequest(t, cc, codes.POST, "/.well-known/edhoc", token)(true)
	require.True(t, cc.requiresOSCOREResponse(token))
}

// TestPlaintextRequestKeepsPendingExchange: a protected request with the
// token that is still being sent keeps its requirement.
func TestPlaintextRequestKeepsPendingExchange(t *testing.T) {
	cc := newPlaintextTokenConn(t)
	token := message.Token{0x52}
	finish := sendRequest(t, cc, codes.GET, "/resource", token)
	sendRequest(t, cc, codes.POST, "/.well-known/edhoc", token)(true)
	require.True(t, cc.requiresOSCOREResponse(token))
	finish(true)
}
