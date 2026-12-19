package client

import (
	"bytes"
	"net"
	"testing"
	"time"

	"github.com/plgd-dev/go-coap/v3/message"
	"github.com/plgd-dev/go-coap/v3/message/codes"
	"github.com/plgd-dev/go-coap/v3/message/pool"
	coapNet "github.com/plgd-dev/go-coap/v3/net"
	"github.com/plgd-dev/go-coap/v3/net/oscore"
	"github.com/stretchr/testify/require"
)

// EDHOC without OSCORE gets a 4.00 for a unicast request, Confirmable or not,
// and no response for a request sent to a group.
func TestShouldRespondToEDHOCWithoutOSCORE(t *testing.T) {
	for _, test := range []struct {
		name string
		typ  message.Type
		dst  net.IP
		want bool
	}{
		{"unicast CON", message.Confirmable, net.IPv4(127, 0, 0, 1), true},
		{"unicast NON", message.NonConfirmable, net.IPv4(127, 0, 0, 1), true},
		{"no control message", message.NonConfirmable, nil, true},
		{"multicast NON", message.NonConfirmable, net.IPv4(224, 0, 1, 187), false},
		{"broadcast NON", message.NonConfirmable, net.IPv4(255, 255, 255, 255), false},
	} {
		t.Run(test.name, func(t *testing.T) {
			req := pool.NewMessage(t.Context())
			req.SetCode(codes.POST)
			req.SetType(test.typ)
			req.ResetOptionsTo(message.Options{{ID: message.EDHOC}})
			if test.dst != nil {
				req.SetControlMessage(&coapNet.ControlMessage{Dst: test.dst})
			}
			for _, sendErrors := range []bool{false, true} {
				got := shouldRespondToOSCOREProcessingError(req, oscore.ErrEDHOCWithoutOSCORE, sendErrors, false)
				require.Equal(t, test.want, got, "OSCORE error responses %v", sendErrors)
			}
		})
	}
}

// TestEDHOCWithoutOSCOREMatchingOwnToken: an EDHOC request without OSCORE is
// a request even when its token matches an exchange this side has
// outstanding, so it gets the 4.00 instead of being taken for an unprotected
// response.
func TestEDHOCWithoutOSCOREMatchingOwnToken(t *testing.T) {
	session := newRecordingSession()
	t.Cleanup(func() { _ = session.Close() })
	processor, err := oscore.NewProcessor(oscore.ProcessorConfig{
		IncomingRequestHook: func(_ *oscore.Processor, request message.Message) (message.Message, error) {
			return request, nil
		},
	})
	require.NoError(t, err)
	cfg := DefaultConfig
	cfg.Errors = func(error) {}
	cfg.BlockwiseEnable = false
	cfg.OSCORE = processor
	cc := NewConnWithOpts(session, &cfg)
	defer func() { require.NoError(t, cc.Close()) }()

	token := message.Token{0x22}
	cc.oscoreMu.Lock()
	cc.oscoreExchanges[string(token)] = udpOSCOREExchange{}
	cc.oscoreMu.Unlock()
	require.True(t, cc.requiresOSCOREResponse(token))

	req := cc.AcquireMessage(cc.Context())
	req.SetType(message.Confirmable)
	req.SetCode(codes.POST)
	req.SetToken(token)
	req.SetMessageID(0x1234)
	req.ResetOptionsTo(message.Options{{ID: message.EDHOC}})
	req.SetBody(bytes.NewReader([]byte{0x58, 0x01, 0x00}))
	require.True(t, cc.processIncomingOSCOREMessage(req, nil))
	require.Eventually(t, func() bool { return session.writtenCount() == 1 }, 5*time.Second, 10*time.Millisecond)
	resp := session.writtenAt(0)
	require.Equal(t, codes.BadRequest, resp.Code())
	require.Equal(t, token, resp.Token())
	// Piggybacked on the ACK of the request.
	require.Equal(t, message.Acknowledgement, resp.Type())
	require.Equal(t, int32(0x1234), resp.MessageID())
}
