package client

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/plgd-dev/go-coap/v3/internal/oscoreorigin"
	"github.com/plgd-dev/go-coap/v3/message"
	"github.com/plgd-dev/go-coap/v3/message/codes"
	"github.com/plgd-dev/go-coap/v3/message/pool"
	coapNet "github.com/plgd-dev/go-coap/v3/net"
	"github.com/plgd-dev/go-coap/v3/net/blockwise"
	"github.com/plgd-dev/go-coap/v3/net/oscore"
	"github.com/plgd-dev/go-coap/v3/net/responsewriter"
	"github.com/plgd-dev/go-coap/v3/udp/coder"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// outerBlockwiseSubtest names the subtests that run with OSCORE Outer Block-wise.
const outerBlockwiseSubtest = "outer blockwise"

// outerBlockwiseSubtestName names a subtest that runs with or without OSCORE
// Outer Block-wise.
func outerBlockwiseSubtestName(outerBlockwise bool) string {
	if outerBlockwise {
		return outerBlockwiseSubtest
	}
	return "single"
}

// groupListenerSession is a session of a listener that may receive group
// messages, such as one that joined a multicast group.
type groupListenerSession struct {
	*recordingSession
}

func (groupListenerSession) MayBeGroupDestination(cm *coapNet.ControlMessage) bool {
	return cm == nil || len(cm.Dst) == 0 || cm.IsGroup()
}

// EDHOC without OSCORE gets a 4.00 for a unicast request, Confirmable or not,
// and no response for a request that may have been sent to a group.
func TestShouldRespondToEDHOCWithoutOSCORE(t *testing.T) {
	for _, test := range []struct {
		name          string
		typ           message.Type
		dst           net.IP
		groupListener bool
		want          bool
	}{
		{"unicast CON", message.Confirmable, net.IPv4(127, 0, 0, 1), false, true},
		{"unicast NON", message.NonConfirmable, net.IPv4(127, 0, 0, 1), false, true},
		{"no control message", message.NonConfirmable, nil, false, true},
		{"multicast NON", message.NonConfirmable, net.IPv4(224, 0, 1, 187), false, false},
		{"broadcast NON", message.NonConfirmable, net.IPv4(255, 255, 255, 255), false, false},
		{"unicast NON on a group listener", message.NonConfirmable, net.IPv4(127, 0, 0, 1), true, true},
		{"no control message on a group listener", message.NonConfirmable, nil, true, false},
	} {
		t.Run(test.name, func(t *testing.T) {
			var session Session = newRecordingSession()
			if test.groupListener {
				session = groupListenerSession{session.(*recordingSession)}
			}
			t.Cleanup(func() { _ = session.Close() })
			cfg := DefaultConfig
			cfg.Errors = func(error) {}
			cc := NewConnWithOpts(session, &cfg)
			defer func() { require.NoError(t, cc.Close()) }()
			req := pool.NewMessage(t.Context())
			req.SetCode(codes.POST)
			req.SetType(test.typ)
			req.ResetOptionsTo(message.Options{{ID: message.EDHOC}})
			if test.dst != nil {
				req.SetControlMessage(&coapNet.ControlMessage{Dst: test.dst})
			}
			for _, sendErrors := range []bool{false, true} {
				got := shouldRespondToOSCOREProcessingError(req, oscore.ErrEDHOCWithoutOSCORE, sendErrors, false, cc.mayBeGroupRequest)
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

// TestPlaintextRequestMatchingOwnToken: a plaintext request is a request even
// when its token matches an exchange this side has outstanding, since the peer
// chooses the tokens of its requests. Under PlaintextAllowed it is passed on
// to the handlers, also as a block under Outer Block-wise, instead of being
// taken for an unprotected response and dropped.
func TestPlaintextRequestMatchingOwnToken(t *testing.T) {
	for _, outerBlockwise := range []bool{false, true} {
		t.Run(outerBlockwiseSubtestName(outerBlockwise), func(t *testing.T) {
			session := newRecordingSession()
			t.Cleanup(func() { _ = session.Close() })
			processor, err := oscore.NewProcessor(oscore.ProcessorConfig{PlaintextPolicy: oscore.PlaintextAllowed})
			require.NoError(t, err)
			var processingErrors []error
			cfg := DefaultConfig
			cfg.Errors = func(err error) { processingErrors = append(processingErrors, err) }
			cfg.BlockwiseEnable = false
			cfg.OSCORE = processor
			cc := NewConnWithOpts(session, &cfg)
			defer func() { require.NoError(t, cc.Close()) }()
			cc.oscoreOuterBlockwise = outerBlockwise

			token := message.Token{0x23}
			cc.oscoreMu.Lock()
			cc.oscoreExchanges[string(token)] = udpOSCOREExchange{}
			cc.oscoreMu.Unlock()
			require.True(t, cc.requiresOSCOREResponse(token))

			req := cc.AcquireMessage(cc.Context())
			defer cc.ReleaseMessage(req)
			req.SetType(message.Confirmable)
			req.SetCode(codes.PUT)
			req.SetToken(token)
			req.SetMessageID(0x1235)
			if outerBlockwise {
				block, err := blockwise.EncodeBlockOption(blockwise.SZX16, 0, true)
				require.NoError(t, err)
				req.SetOptionUint32(message.Block1, block)
				req.SetBody(bytes.NewReader(make([]byte, 16)))
			}
			require.False(t, cc.processIncomingOSCOREMessage(req, nil))
			require.Equal(t, codes.PUT, req.Code())
			require.Empty(t, processingErrors)
			require.Zero(t, session.writtenCount())
		})
	}
}

// TestPlaintextRequestMatchingOwnTokenReachesHandler: a plaintext request
// whose token matches a request this side has outstanding reaches the
// request handler, not the response handler of that request, which only
// takes response-class codes. Under Outer Block-wise, a request in one Block1
// block reaches it too, rather than being taken for a reassembled response
// that should have been protected.
func TestPlaintextRequestMatchingOwnTokenReachesHandler(t *testing.T) {
	for _, outerBlockwise := range []bool{false, true} {
		t.Run(outerBlockwiseSubtestName(outerBlockwise), func(t *testing.T) {
			processor, err := oscore.NewProcessor(oscore.ProcessorConfig{PlaintextPolicy: oscore.PlaintextAllowed})
			require.NoError(t, err)
			handled := make(chan codes.Code, 1)
			var processingErrors atomic.Int32
			cfg := DefaultConfig
			cfg.Errors = func(error) { processingErrors.Add(1) }
			cfg.OSCORE = processor
			cfg.OSCOREOuterBlockwise = outerBlockwise
			cfg.Handler = func(w *responsewriter.ResponseWriter[*Conn], r *pool.Message) {
				handled <- r.Code()
				assert.NoError(t, w.SetResponse(codes.Changed, message.TextPlain, nil))
			}
			session := newRecordingSession()
			defer func() { require.NoError(t, session.Close()) }()
			cc := NewConnWithOpts(session, &cfg, WithBlockWise(func(cc *Conn) *blockwise.BlockWise[*Conn] {
				return blockwise.New(cc, time.Minute, func(error) {}, nil)
			}))
			defer func() { require.NoError(t, cc.Close()) }()
			require.NoError(t, cc.oscoreOuterBlockwiseErr)

			token := message.Token{0x24}
			cc.oscoreMu.Lock()
			cc.oscoreExchanges[string(token)] = udpOSCOREExchange{}
			cc.oscoreMu.Unlock()
			responses := make(chan struct{}, 1)
			cc.tokenHandlerContainer.Store(string(token), func(*responsewriter.ResponseWriter[*Conn], *pool.Message) {
				responses <- struct{}{}
			})

			req := pool.NewMessage(context.Background())
			req.SetType(message.Confirmable)
			req.SetCode(codes.PUT)
			req.SetMessageID(0x1236)
			req.SetToken(token)
			if outerBlockwise {
				block, encodeErr := blockwise.EncodeBlockOption(blockwise.SZX16, 0, false)
				require.NoError(t, encodeErr)
				req.SetOptionUint32(message.Block1, block)
				req.SetBody(bytes.NewReader(make([]byte, 16)))
			}
			data, err := req.MarshalWithEncoder(coder.DefaultCoder)
			require.NoError(t, err)
			require.NoError(t, cc.Process(nil, data))
			select {
			case code := <-handled:
				require.Equal(t, codes.PUT, code)
			case <-time.After(time.Second):
				require.FailNow(t, "the request did not reach the handler")
			}
			select {
			case <-responses:
				require.FailNow(t, "the request was taken for the response to an own request")
			default:
			}
			_, stillWaiting := cc.tokenHandlerContainer.Load(string(token))
			require.True(t, stillWaiting)
			require.Zero(t, processingErrors.Load())
		})
	}
}

// TestPlaintextRequestMatchingOwnTokenRejectedWhenPlaintextDisabled checks
// that a plaintext request is still subject to the plaintext policy when its
// token matches an own exchange: under PlaintextDisabled it reaches neither
// the request handler nor the response handler of that exchange, with or
// without Outer Block-wise.
func TestPlaintextRequestMatchingOwnTokenRejectedWhenPlaintextDisabled(t *testing.T) {
	for _, outerBlockwise := range []bool{false, true} {
		t.Run(outerBlockwiseSubtestName(outerBlockwise), func(t *testing.T) {
			serverContext, err := oscore.NewContext(oscore.ContextConfig{
				UnsafeVolatileSenderSequence: true,
				AcceptReplayStateLoss:        true,
				MasterSecret:                 []byte("0123456789abcdef"),
				SenderID:                     []byte("server"),
				RecipientID:                  []byte("client"),
			})
			require.NoError(t, err)
			processor, err := oscore.NewProcessor(oscore.ProcessorConfig{
				Contexts:        []*oscore.Context{serverContext},
				PlaintextPolicy: oscore.PlaintextDisabled,
			})
			require.NoError(t, err)
			handled := make(chan codes.Code, 1)
			var debugMu sync.Mutex
			var debugLines []string
			t.Cleanup(func() {
				if t.Failed() {
					debugMu.Lock()
					defer debugMu.Unlock()
					for _, line := range debugLines {
						t.Log(line)
					}
				}
			})
			cfg := DefaultConfig
			cfg.Debug = func(format string, args ...any) {
				debugMu.Lock()
				defer debugMu.Unlock()
				debugLines = append(debugLines, fmt.Sprintf(format, args...))
			}
			cfg.Errors = func(error) {}
			cfg.OSCORE = processor
			cfg.OSCOREOuterBlockwise = outerBlockwise
			cfg.Handler = func(w *responsewriter.ResponseWriter[*Conn], r *pool.Message) {
				handled <- r.Code()
				assert.NoError(t, w.SetResponse(codes.Changed, message.TextPlain, nil))
			}
			session := newRecordingSession()
			defer func() { require.NoError(t, session.Close()) }()
			cc := NewConnWithOpts(session, &cfg, WithBlockWise(func(cc *Conn) *blockwise.BlockWise[*Conn] {
				return blockwise.New(cc, time.Minute, func(error) {}, nil)
			}))
			defer func() { require.NoError(t, cc.Close()) }()
			require.NoError(t, cc.oscoreOuterBlockwiseErr)

			token := message.Token{0x25}
			cc.oscoreMu.Lock()
			cc.oscoreExchanges[string(token)] = udpOSCOREExchange{}
			cc.oscoreMu.Unlock()
			responses := make(chan struct{}, 1)
			cc.tokenHandlerContainer.Store(string(token), func(*responsewriter.ResponseWriter[*Conn], *pool.Message) {
				responses <- struct{}{}
			})

			req := pool.NewMessage(context.Background())
			req.SetType(message.Confirmable)
			req.SetCode(codes.PUT)
			req.SetMessageID(0x1237)
			req.SetToken(token)
			if outerBlockwise {
				block, encodeErr := blockwise.EncodeBlockOption(blockwise.SZX16, 0, false)
				require.NoError(t, encodeErr)
				req.SetOptionUint32(message.Block1, block)
				req.SetBody(bytes.NewReader(make([]byte, 16)))
			}
			data, err := req.MarshalWithEncoder(coder.DefaultCoder)
			require.NoError(t, err)
			require.NoError(t, cc.Process(nil, data))
			select {
			case <-handled:
				require.FailNow(t, "a plaintext request reached the handler under PlaintextDisabled")
			case <-responses:
				require.FailNow(t, "a plaintext request was taken for the response to an own request")
			case <-time.After(200 * time.Millisecond):
			}
			_, stillWaiting := cc.tokenHandlerContainer.Load(string(token))
			require.True(t, stillWaiting)
			session.mu.Lock()
			defer session.mu.Unlock()
			for _, written := range session.written {
				require.Equal(t, codes.Empty, written.Code(), "only an empty ACK may answer the rejected request")
			}
		})
	}
}

// TestHookErrorResponseNotSentToGroup: the response an IncomingRequestHook
// attaches to its error is not sent for a request that may have been sent to
// a group.
func TestHookErrorResponseNotSentToGroup(t *testing.T) {
	for _, test := range []struct {
		name          string
		dst           net.IP
		groupListener bool
		want          bool
	}{
		{"unicast", net.IPv4(127, 0, 0, 1), false, true},
		{"multicast", net.IPv4(224, 0, 1, 187), false, false},
		{"no destination on a group listener", nil, true, false},
	} {
		t.Run(test.name, func(t *testing.T) {
			recording := newRecordingSession()
			var session Session = recording
			if test.groupListener {
				session = groupListenerSession{recording}
			}
			t.Cleanup(func() { _ = session.Close() })
			cfg := DefaultConfig
			cfg.Errors = func(error) {}
			cc := NewConnWithOpts(session, &cfg)
			defer func() { require.NoError(t, cc.Close()) }()
			req := cc.AcquireMessage(cc.Context())
			defer cc.ReleaseMessage(req)
			req.SetCode(codes.POST)
			req.SetType(message.NonConfirmable)
			req.SetMessageID(0x4321)
			req.ResetOptionsTo(message.Options{{ID: message.OSCORE, Value: []byte{0x09, 0x00, 0x01}}, {ID: message.EDHOC}})
			if test.dst != nil {
				req.SetControlMessage(&coapNet.ControlMessage{Dst: test.dst})
			}
			// The Processor marks the error of an IncomingRequestHook.
			err := oscoreorigin.Mark(oscore.WithErrorResponse(errors.New("message_3 failed"), oscore.ErrorResponse{
				Code: codes.BadRequest, ContentFormat: message.AppEDHOCCBORSeq, Payload: []byte{0x01},
			}))
			sent, _, err := cc.respondToOSCOREProcessingError(req, err)
			require.NoError(t, err)
			require.Equal(t, test.want, sent)
			require.Equal(t, test.want, recording.writtenCount() == 1)
		})
	}
}

// TestHookErrorResponseContentFormat: the hook's response has a
// Content-Format option only when it has a payload.
func TestHookErrorResponseContentFormat(t *testing.T) {
	for _, payload := range [][]byte{nil, {0x01}} {
		recording := newRecordingSession()
		t.Cleanup(func() { _ = recording.Close() })
		cfg := DefaultConfig
		cfg.Errors = func(error) {}
		cc := NewConnWithOpts(recording, &cfg)
		req := cc.AcquireMessage(cc.Context())
		req.SetCode(codes.POST)
		req.SetType(message.NonConfirmable)
		req.SetMessageID(0x4322)
		req.ResetOptionsTo(message.Options{{ID: message.OSCORE, Value: []byte{0x09, 0x00, 0x01}}})
		// The Processor marks the error of an IncomingRequestHook.
		err := oscoreorigin.Mark(oscore.WithErrorResponse(errors.New("rejected"), oscore.ErrorResponse{
			Code: codes.BadRequest, ContentFormat: message.AppEDHOCCBORSeq, Payload: payload,
		}))
		sent, _, err := cc.respondToOSCOREProcessingError(req, err)
		require.NoError(t, err)
		require.True(t, sent)
		cc.ReleaseMessage(req)
		require.Equal(t, 1, recording.writtenCount())
		recording.mu.Lock()
		written := recording.written[0]
		recording.mu.Unlock()
		require.Equal(t, len(payload) > 0, written.HasOption(message.ContentFormat), "payload %x", payload)
		require.NoError(t, cc.Close())
	}
}
