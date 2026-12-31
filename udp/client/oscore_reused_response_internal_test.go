package client

import (
	"context"
	"fmt"
	"io"
	"strings"
	"testing"
	"time"

	"github.com/plgd-dev/go-coap/v3/internal/observationidentity"
	"github.com/plgd-dev/go-coap/v3/message"
	"github.com/plgd-dev/go-coap/v3/message/codes"
	"github.com/plgd-dev/go-coap/v3/message/pool"
	"github.com/plgd-dev/go-coap/v3/net/blockwise"
	"github.com/plgd-dev/go-coap/v3/net/client"
	"github.com/plgd-dev/go-coap/v3/net/oscore"
	"github.com/plgd-dev/go-coap/v3/net/responsewriter"
	"github.com/plgd-dev/go-coap/v3/udp/coder"
	"github.com/stretchr/testify/require"
)

// reusedResponseTest is a server that has accepted a registration.
type reusedResponseTest struct {
	badOptionTestConn
	exchange oscore.Exchange
	// request is the context of the registration.
	request context.Context
}

func newReusedResponseTest(t *testing.T, opts ...Option) *reusedResponseTest {
	t.Helper()
	r := &reusedResponseTest{badOptionTestConn: newBadOptionTestConn(t, oscore.PlaintextDisabled, opts...)}
	r.cc.qBlockwiseMode = blockwise.QBlockwiseAuto
	plain := pool.NewMessage(context.Background())
	plain.SetObserve(0)
	datagram, exchange := r.protectedDatagram(t, message.Message{
		Code: codes.GET, Token: message.Token{0x51}, Type: message.NonConfirmable, MessageID: 1, Options: plain.Options(),
	})
	r.exchange = exchange
	requests := make(chan context.Context, 1)
	request := r.cc.AcquireMessage(r.cc.Context())
	_, err := request.UnmarshalWithDecoder(coder.DefaultCoder, datagram)
	require.NoError(t, err)
	require.False(t, r.cc.processIncomingOSCOREMessage(request, datagram))
	r.cc.ProcessReceivedMessageWithHandler(request, func(w *responsewriter.ResponseWriter[*Conn], req *pool.Message) {
		requests <- context.WithoutCancel(req.Context())
		_ = w.SetResponse(codes.Content, message.TextPlain, nil, message.Option{ID: message.Observe, Value: []byte{1}})
	})
	r.request = <-requests
	require.Eventually(t, func() bool { return r.session.writtenCount() == 1 }, 5*time.Second, time.Millisecond)
	return r
}

func (r *reusedResponseTest) newResponse(ctx context.Context) *pool.Message {
	resp := pool.NewMessage(ctx)
	resp.SetCode(codes.Content)
	resp.SetToken(message.Token{0x51})
	resp.SetType(message.NonConfirmable)
	resp.SetObserve(2)
	return resp
}

func (r *reusedResponseTest) requireLastWritten(t *testing.T, body string) {
	t.Helper()
	protected, err := udpPoolMessageToOSCOREMessage(r.session.lastWritten())
	require.NoError(t, err)
	plain, err := r.client.UnprotectResponse(protected, r.exchange)
	require.NoError(t, err, "the response was not protected again")
	require.Equal(t, body, string(plain.Payload))
}

var reusedResponseModes = map[string][]Option{
	"without blockwise": nil,
	"blockwise": {WithBlockWise(func(cc *Conn) *blockwise.BlockWise[*Conn] {
		return blockwise.New(cc, time.Minute, func(error) {}, nil)
	})},
}

// The application may change a response it wrote and write it again.
func TestOSCOREReusedResponseIsProtected(t *testing.T) {
	for name, opts := range reusedResponseModes {
		t.Run(name, func(t *testing.T) {
			r := newReusedResponseTest(t, opts...)
			resp := r.newResponse(context.Background())
			for i, body := range []string{"state 1", "state 2", "state 3"} {
				resp.SetObserve(uint32(i + 2))
				resp.SetMessageID(r.cc.GetMessageID())
				resp.SetBody(strings.NewReader(body))
				require.NoError(t, r.cc.WriteMessage(resp))
				require.False(t, resp.HasOption(message.OSCORE), "the message of the application was replaced")
				r.requireLastWritten(t, body)
			}

			// The final one is not protected again: the exchange has ended.
			resp.Remove(message.Observe)
			require.NoError(t, r.cc.WriteMessage(resp))
			written := r.session.writtenCount()
			require.ErrorIs(t, r.cc.WriteMessage(resp), oscore.ErrOSCORERequired)
			require.Equal(t, written, r.session.writtenCount())
		})
	}
}

// A response that is one block of a Q-Block transfer does not go through
// block-wise.
func TestOSCOREReusedQBlockResponseIsProtected(t *testing.T) {
	r := newReusedResponseTest(t, reusedResponseModes["blockwise"]...)
	block, err := blockwise.EncodeQBlockOption(blockwise.SZX1024, 0, false)
	require.NoError(t, err)
	resp := r.newResponse(r.request)
	resp.SetOptionUint32(message.QBlock2, block)
	for i, body := range []string{"state 1", "state 2"} {
		resp.SetObserve(uint32(i + 2))
		resp.SetMessageID(r.cc.GetMessageID())
		resp.SetBody(strings.NewReader(body))
		require.NoError(t, r.cc.WriteMessage(resp))
		require.False(t, resp.HasOption(message.OSCORE), "the message of the application was replaced")
		r.requireLastWritten(t, body)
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
	for name, blockwise := range map[string]bool{"blockwise": true, "without blockwise": false} {
		t.Run(name, func(t *testing.T) {
			s := newIdentitiesScope(t)
			if !blockwise {
				s.cc.blockWise = nil
			}
			s.receive(s.a, codes.GET, sharedToken, 0)
			resp := s.newResponse(context.Background(), 2, 0)
			before := 0
			resp.SetBody(&readHook{ReadSeeker: strings.NewReader("for a"), hook: func() {
				s.receive(s.b, codes.GET, sharedToken, 0)
				before = len(s.written())
			}})
			require.ErrorIs(t, s.cc.WriteMessage(resp), observationidentity.ErrAmbiguousToken)
			require.Len(t, s.written(), before)
			require.NotZero(t, before, "the body was not read")
		})
	}
}

// That holds for a final response with a Q-Block option of the application too:
// it is not protected for the observation that ended meanwhile.
func TestOSCOREQBlockResponseKeepsRecipientWhileBodyIsRead(t *testing.T) {
	block, err := blockwise.EncodeQBlockOption(blockwise.SZX1024, 0, false)
	require.NoError(t, err)
	for _, another := range []bool{false, true} {
		t.Run(fmt.Sprintf("another=%v", another), func(t *testing.T) {
			s := newIdentitiesScope(t)
			s.receive(s.a, codes.GET, sharedToken, 0)
			resp := s.newResponse(context.Background(), noObserve, 0)
			resp.SetOptionUint32(message.QBlock2, block)
			before := 0
			var registration oscore.Exchange
			resp.SetBody(&readHook{ReadSeeker: strings.NewReader("final"), hook: func() {
				peer := s.a
				if another {
					peer = s.b
				}
				registration = s.receive(peer, codes.GET, sharedToken, 0)
				before = len(s.written())
			}})
			err := s.cc.WriteMessage(resp)
			require.NotZero(t, before, "the body was not read")
			if another {
				require.ErrorIs(t, err, observationidentity.ErrAmbiguousToken)
				require.Len(t, s.written(), before)
				require.Equal(t, "b", s.observer())
				return
			}
			require.NoError(t, err)
			require.Equal(t, "final", string(s.requireFor(s.a, registration, before, 1)))
			require.Empty(t, s.observer(), "the observation goes on after its final response")
		})
	}
}

// A payload with a Q-Block option that answers a later request with the token of
// an observation is protected for that request, and is no notification.
func TestOSCOREQBlockResponseToRequestWithTokenOfObservation(t *testing.T) {
	block, err := blockwise.EncodeQBlockOption(blockwise.SZX1024, 0, false)
	require.NoError(t, err)
	s := newIdentitiesScope(t)
	s.receive(s.a, codes.GET, sharedToken, 0)
	s.handle = func(*responsewriter.ResponseWriter[*Conn], *pool.Message) {
		// The application writes the response later.
	}
	request := pool.NewMessage(context.Background())
	request.SetOptionUint32(message.QBlock2, block)
	exchange := s.receive(s.a, codes.GET, sharedToken, noObserve, request.Options()...)
	require.Len(t, s.received, 2)
	resp := s.newResponse(s.received[1], 2, 7)
	resp.SetOptionUint32(message.QBlock2, block)
	before := len(s.written())
	require.NoError(t, s.cc.WriteMessage(resp))
	require.Len(t, s.written(), before+1)
	outer, err := udpPoolMessageToOSCOREMessage(s.written()[before])
	require.NoError(t, err)
	plain, err := s.a.UnprotectResponse(outer, exchange)
	require.NoError(t, err)
	require.False(t, plain.Options.HasOption(message.Observe))
}

// Nothing tells that a response with the OSCORE option is protected.
func TestOSCOREResponseWithOptionIsRefused(t *testing.T) {
	for name, opts := range reusedResponseModes {
		t.Run(name, func(t *testing.T) {
			r := newReusedResponseTest(t, opts...)
			resp := r.newResponse(context.Background())
			resp.SetBody(strings.NewReader("state"))
			resp.SetOptionBytes(message.OSCORE, []byte{1, 6})
			written := r.session.writtenCount()
			err := r.cc.WriteMessage(resp)
			require.ErrorIs(t, err, oscore.ErrNestedOSCOREOption)
			var notSent *client.RequestNotSentError
			require.ErrorAs(t, err, &notSent)
			require.Equal(t, written, r.session.writtenCount())
		})
	}
}
