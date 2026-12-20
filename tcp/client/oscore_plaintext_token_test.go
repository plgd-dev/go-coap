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
	"github.com/plgd-dev/go-coap/v3/net/oscore"
	"github.com/stretchr/testify/require"
)

func newTCPPlaintextTokenConn(t *testing.T) *Conn {
	t.Helper()
	clientContext, err := oscore.NewContext(oscore.ContextConfig{
		UnsafeVolatileSenderSequence: true,
		AcceptReplayStateLoss:        true,
		MasterSecret:                 []byte("TCP plaintext request reuses a token"),
		SenderID:                     []byte("client"),
		RecipientID:                  []byte("server"),
	})
	require.NoError(t, err)
	processor, err := oscore.NewProcessor(oscore.ProcessorConfig{
		Contexts:           []*oscore.Context{clientContext},
		PlaintextAllowlist: oscore.IsWellKnownEDHOC,
	})
	require.NoError(t, err)
	cfg := DefaultConfig
	cfg.OSCORE = processor
	cfg.DisableTCPSignalMessageCSM = true
	cc := NewConnWithOpts(coapNet.NewConn(&tcpFrameConn{
		tcpClientWriteRecorder: &tcpClientWriteRecorder{},
		frames:                 make(chan []byte, 16),
	}), &cfg)
	t.Cleanup(func() { _ = cc.Close() })
	return cc
}

func writeTCPRequest(t *testing.T, cc *Conn, code codes.Code, path string, token message.Token) {
	t.Helper()
	req := cc.AcquireMessage(context.Background())
	defer cc.ReleaseMessage(req)
	req.SetCode(code)
	req.SetToken(token)
	require.NoError(t, req.SetPath(path))
	if code == codes.POST {
		req.SetBody(bytes.NewReader([]byte{0xf5}))
	}
	require.NoError(t, cc.writeMessage(req))
}

func tcpPlaintextResponse(cc *Conn, token message.Token) error {
	resp := pool.NewMessage(context.Background())
	resp.SetCode(codes.Changed)
	resp.SetToken(token)
	return cc.unprotectResponse(resp)
}

// TestTCPPlaintextRequestSupersedesProtectedExchange: a plaintext request
// that reuses the token of an earlier protected request gets its plaintext
// response, instead of having it rejected until the earlier exchange expires.
func TestTCPPlaintextRequestSupersedesProtectedExchange(t *testing.T) {
	cc := newTCPPlaintextTokenConn(t)
	token := message.Token{0x61}
	writeTCPRequest(t, cc, codes.GET, "/resource", token)
	require.ErrorIs(t, tcpPlaintextResponse(cc, token), oscore.ErrOSCORERequired)
	writeTCPRequest(t, cc, codes.POST, "/.well-known/edhoc", token)
	require.NoError(t, tcpPlaintextResponse(cc, token))
}

// TestTCPPlaintextRequestKeepsObservationExchange: the exchange of an active
// observation with the token keeps its requirement.
func TestTCPPlaintextRequestKeepsObservationExchange(t *testing.T) {
	cc := newTCPPlaintextTokenConn(t)
	token := message.Token{0x62}
	writeTCPRequest(t, cc, codes.GET, "/resource", token)
	key := string(token)
	cc.oscoreMu.Lock()
	exchange := cc.oscoreExchanges[key]
	exchange.observe = true
	exchange.expires = time.Time{}
	cc.oscoreExchanges[key] = exchange
	cc.oscoreMu.Unlock()
	writeTCPRequest(t, cc, codes.POST, "/.well-known/edhoc", token)
	require.ErrorIs(t, tcpPlaintextResponse(cc, token), oscore.ErrOSCORERequired)
}
