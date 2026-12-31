package client

import (
	"context"
	"io"
	"strings"
	"testing"

	"github.com/plgd-dev/go-coap/v3/internal/observationidentity"
	"github.com/plgd-dev/go-coap/v3/message"
	"github.com/plgd-dev/go-coap/v3/message/codes"
	"github.com/plgd-dev/go-coap/v3/net/client"
	"github.com/plgd-dev/go-coap/v3/net/oscore"
	"github.com/stretchr/testify/require"
)

// tcpReusedResponseModes tells whether the peer supports block-wise transfer.
var tcpReusedResponseModes = map[string]bool{"blockwise": true, "peer without blockwise": false}

// The application may change a response it wrote and write it again.
func TestOSCOREReusedResponseIsProtected(t *testing.T) {
	for name, blockwise := range tcpReusedResponseModes {
		t.Run(name, func(t *testing.T) {
			s := newIdentitiesScope(t)
			s.cc.peerBlockWiseTranferEnabled.Store(blockwise)
			exchange := s.receive(s.a, codes.GET, sharedToken, 0)
			resp := s.newResponse(context.Background(), 2, 0)
			for i, body := range []string{"state 1", "state 2", "state 3"} {
				resp.SetObserve(uint32(i + 2))
				resp.SetBody(strings.NewReader(body))
				s.transport.writes = nil
				require.NoError(t, s.cc.WriteMessage(resp))
				require.False(t, resp.HasOption(message.OSCORE), "the message of the application was replaced")

				written := s.written()
				require.Len(t, written, 1)
				protected, err := poolMessageToOSCOREMessage(written[0])
				require.NoError(t, err)
				plain, err := s.a.UnprotectResponse(protected, exchange)
				require.NoError(t, err, "the response was not protected again")
				require.Equal(t, body, string(plain.Payload))
			}

			// The final one is not protected again: the exchange has ended.
			resp.Remove(message.Observe)
			require.NoError(t, s.cc.WriteMessage(resp))
			s.transport.writes = nil
			require.ErrorIs(t, s.cc.WriteMessage(resp), oscore.ErrOSCORERequired)
			require.Empty(t, s.transport.writes)
		})
	}
}

// readHook is a body that calls hook before it is first read.
type readHook struct {
	io.ReadSeeker
	hook func()
}

func (r *readHook) Read(p []byte) (int, error) {
	if hook := r.hook; hook != nil {
		r.hook = nil
		hook()
	}
	return r.ReadSeeker.Read(p)
}

// A response is for the client that had the token when it was written, also when
// another one registers an observation with it while the body is read.
func TestOSCOREResponseKeepsRecipientWhileBodyIsRead(t *testing.T) {
	for name, blockwise := range tcpReusedResponseModes {
		t.Run(name, func(t *testing.T) {
			s := newIdentitiesScope(t)
			s.cc.peerBlockWiseTranferEnabled.Store(blockwise)
			s.receive(s.a, codes.GET, sharedToken, 0)
			resp := s.newResponse(context.Background(), 2, 0)
			read := false
			resp.SetBody(&readHook{ReadSeeker: strings.NewReader("for a"), hook: func() {
				s.receive(s.b, codes.GET, sharedToken, 0)
				s.transport.writes = nil
				read = true
			}})
			require.ErrorIs(t, s.cc.WriteMessage(resp), observationidentity.ErrAmbiguousToken)
			require.True(t, read)
			require.Empty(t, s.transport.writes)
		})
	}
}

// Nothing tells that a response with the OSCORE option is protected.
func TestOSCOREResponseWithOptionIsRefused(t *testing.T) {
	for name, blockwise := range tcpReusedResponseModes {
		t.Run(name, func(t *testing.T) {
			s := newIdentitiesScope(t)
			s.cc.peerBlockWiseTranferEnabled.Store(blockwise)
			s.receive(s.a, codes.GET, sharedToken, 0)
			resp := s.newResponse(context.Background(), 2, 8)
			resp.SetOptionBytes(message.OSCORE, []byte{1, 6})
			s.transport.writes = nil
			err := s.cc.WriteMessage(resp)
			require.ErrorIs(t, err, oscore.ErrNestedOSCOREOption)
			var notSent *client.RequestNotSentError
			require.ErrorAs(t, err, &notSent)
			require.Empty(t, s.transport.writes)
		})
	}
}
