package client

import (
	"bytes"
	"context"
	"sync/atomic"
	"testing"
	"time"

	"github.com/plgd-dev/go-coap/v3/internal/connctx"
	"github.com/plgd-dev/go-coap/v3/internal/responseadmission"
	"github.com/plgd-dev/go-coap/v3/message"
	"github.com/plgd-dev/go-coap/v3/message/codes"
	"github.com/plgd-dev/go-coap/v3/message/pool"
	"github.com/plgd-dev/go-coap/v3/net/oscore"
	"github.com/plgd-dev/go-coap/v3/net/responsewriter"
	"github.com/stretchr/testify/require"
)

// A response written outside the handler is admitted, so that a continuation
// may read the rest of its Block-wise transfer, once OSCORE protected it and
// before it is written; a refused one is never admitted. Without OSCORE it is
// admitted before it is written too.
func TestOSCOREResponseAdmittedOnlyWhenProtected(t *testing.T) {
	for _, test := range []struct {
		name    string
		refused bool
		// withoutOSCORE writes the response on a connection without OSCORE.
		withoutOSCORE bool
	}{
		{name: "protected"},
		{name: "refused", refused: true},
		{name: "without OSCORE", withoutOSCORE: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			tc := newTCPBadOptionTestConn(t, oscore.PlaintextDisabled)
			tc.session.ctx = connctx.New(context.Background())
			token := message.Token{0x26}
			request, _, _ := tc.protectedRequest(t, message.Message{Code: codes.GET, Token: token})
			require.NoError(t, tc.cc.unprotectIncomingRequest(request))
			// The handler leaves the answer to a separate response.
			tc.cc.processReceivedMessageWithHandler(request, func(*responsewriter.ResponseWriter[*Conn], *pool.Message) {})
			if test.refused {
				tc.cc.oscoreMu.Lock()
				tc.cc.protectedTokensLocked().SetAnswered(string(token), tcpPendingOSCOREResponse{}, time.Now())
				tc.cc.oscoreMu.Unlock()
			}
			if test.withoutOSCORE {
				tc.cc.oscoreProcessor = nil
			}
			var admitted atomic.Bool
			admittedWhenWritten := make(chan bool, 1)
			go func() {
				// A write to the pipe blocks until it is read: the first byte
				// arrives while the response is being written.
				first := make([]byte, 1)
				if _, err := tc.peerConn.Read(first); err == nil {
					admittedWhenWritten <- admitted.Load()
				}
				buf := make([]byte, 256)
				_, _ = tc.peerConn.Read(buf)
			}()
			resp := pool.NewMessage(responseadmission.WithAdmit(context.Background(), func() error { admitted.Store(true); return nil }))
			resp.SetCode(codes.Content)
			resp.SetToken(token)
			resp.SetBody(bytes.NewReader([]byte("separate")))
			err := tc.cc.writeMessage(resp)
			if test.refused {
				require.ErrorIs(t, err, oscore.ErrOSCORERequired)
				require.False(t, admitted.Load(), "a refused response is not admitted")
				return
			}
			require.NoError(t, err)
			select {
			case written := <-admittedWhenWritten:
				require.True(t, written, "the response is admitted before it is written")
			case <-time.After(5 * time.Second):
				require.FailNow(t, "the response was not written")
			}
		})
	}
}
