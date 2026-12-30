package client

import (
	"bytes"
	"context"
	"testing"
	"time"

	"github.com/plgd-dev/go-coap/v3/internal/responseadmission"
	"github.com/plgd-dev/go-coap/v3/message"
	"github.com/plgd-dev/go-coap/v3/message/codes"
	"github.com/plgd-dev/go-coap/v3/message/pool"
	"github.com/plgd-dev/go-coap/v3/net/responsewriter"
	"github.com/plgd-dev/go-coap/v3/udp/coder"
	"github.com/stretchr/testify/require"
)

// A response written outside the handler is admitted, so that a continuation
// may read the rest of its Block-wise transfer, once OSCORE protected it and
// before it is written; a refused one is never admitted.
func TestOSCOREResponseAdmittedOnlyWhenProtected(t *testing.T) {
	for _, test := range []struct {
		name    string
		refused bool
	}{
		{name: "protected"},
		{name: "refused", refused: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			peer, cc, session := newOSCOREControlMessageTestConn(t)
			token := message.Token{0x26}
			protected, _, err := peer.ProtectRequest(message.Message{
				Code: codes.GET, Type: message.NonConfirmable, MessageID: 0x2626, Token: token,
			})
			require.NoError(t, err)
			request := cc.AcquireMessage(context.Background())
			request.SetMessage(protected)
			datagram, err := request.MarshalWithEncoder(coder.DefaultCoder)
			require.NoError(t, err)
			require.False(t, cc.processIncomingOSCOREMessage(request, datagram))
			// The handler leaves the answer to a separate response.
			cc.ProcessReceivedMessageWithHandler(request, func(*responsewriter.ResponseWriter[*Conn], *pool.Message) {})
			if test.refused {
				cc.oscoreMu.Lock()
				cc.protectedTokensLocked().SetAnswered(string(token), udpPendingOSCOREResponse{}, time.Now())
				cc.oscoreMu.Unlock()
			}
			admitted := false
			admittedWhenWritten := false
			session.mu.Lock()
			session.writeHook = func(msg *pool.Message) {
				if bytes.Equal(msg.Token(), token) {
					admittedWhenWritten = admitted
				}
			}
			session.mu.Unlock()
			resp := cc.AcquireMessage(responseadmission.WithAdmit(context.Background(), func() error { admitted = true; return nil }))
			defer cc.ReleaseMessage(resp)
			resp.SetCode(codes.Content)
			resp.SetToken(token)
			resp.SetType(message.NonConfirmable)
			resp.SetBody(bytes.NewReader([]byte("separate")))
			err = cc.writeMessage(resp)
			if test.refused {
				require.Error(t, err)
				require.False(t, admitted, "a refused response is not admitted")
				return
			}
			require.NoError(t, err)
			require.True(t, admittedWhenWritten, "the response is admitted before it is written")
		})
	}
}
