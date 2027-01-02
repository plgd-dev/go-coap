package client

import (
	"context"
	"errors"
	"fmt"
	"net"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/plgd-dev/go-coap/v3/internal/responseprotection"
	"github.com/plgd-dev/go-coap/v3/message"
	"github.com/plgd-dev/go-coap/v3/message/codes"
	"github.com/plgd-dev/go-coap/v3/message/pool"
	coapNet "github.com/plgd-dev/go-coap/v3/net"
	"github.com/plgd-dev/go-coap/v3/net/blockwise"
	"github.com/plgd-dev/go-coap/v3/net/oscore"
	"github.com/plgd-dev/go-coap/v3/net/responsewriter"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func newPlaintextResponseConn(t *testing.T, policy oscore.PlaintextPolicy, outer bool, expected message.Token) (cc *Conn, unmatched, refused *atomic.Int32) {
	t.Helper()
	securityContext, err := oscore.NewContext(oscore.ContextConfig{
		UnsafeVolatileSenderSequence: true,
		AcceptReplayStateLoss:        true,
		MasterSecret:                 []byte("plaintext response test"),
		SenderID:                     []byte("client"),
		RecipientID:                  []byte("server"),
	})
	require.NoError(t, err)
	cfg := DefaultConfig
	cfg.OSCORE, err = oscore.NewProcessor(oscore.ProcessorConfig{
		Contexts: []*oscore.Context{securityContext}, PlaintextPolicy: policy,
	})
	require.NoError(t, err)
	cfg.OSCOREOuterBlockwise = outer
	unmatched, refused = new(atomic.Int32), new(atomic.Int32)
	cfg.Errors = func(err error) {
		if errors.Is(err, oscore.ErrOSCORERequired) {
			refused.Add(1)
		}
	}
	cfg.AwaitsPlaintextResponse = func(token message.Token) bool { return string(token) == string(expected) }
	cfg.UnmatchedResponseHandler = func(*responsewriter.ResponseWriter[*Conn], *pool.Message) bool {
		unmatched.Add(1)
		return true
	}
	cc = NewConnWithOpts(newRecordingSession(), &cfg, WithBlockWise(func(cc *Conn) *blockwise.BlockWise[*Conn] {
		return blockwise.New(cc, time.Minute, cfg.Errors, func(token message.Token) (*pool.Message, bool) {
			return cc.GetObservationRequest(token)
		})
	}))
	t.Cleanup(func() { require.NoError(t, cc.Close()) })
	return cc, unmatched, refused
}

func newPlaintextResponse(cc *Conn, code codes.Code, token message.Token, options ...message.OptionID) *pool.Message {
	resp := cc.AcquireMessage(cc.Context())
	resp.SetCode(code)
	resp.SetType(message.NonConfirmable)
	resp.SetMessageID(cc.GetMessageID())
	resp.SetToken(token)
	resp.SetBody(strings.NewReader("plaintext"))
	for _, id := range options {
		resp.SetOptionUint32(id, 0)
	}
	return resp
}

// TestAcceptedPlaintextResponseIsGivenToNoRequest checks that a plaintext
// response that is accepted reaches only the UnmatchedResponseHandler, although
// a protected request, or its Q-Block transfer, waits with the same token.
func TestAcceptedPlaintextResponseIsGivenToNoRequest(t *testing.T) {
	token := message.Token{1, 2, 3}
	for _, test := range []struct {
		name     string
		policy   oscore.PlaintextPolicy
		expected message.Token
		required bool
		accepted bool
	}{
		{name: "expected", expected: token, accepted: true},
		{name: "unsolicited", policy: oscore.PlaintextAllowed, accepted: true},
		{name: "not expected"},
		{name: "protected response required", policy: oscore.PlaintextAllowed, expected: token, required: true},
	} {
		for i := range 16 {
			outer, route, block2, qBlock2 := i&1 != 0, i&2 != 0, i&4 != 0, i&8 != 0
			t.Run(fmt.Sprintf("%v, outer %v, Q-Block transfer %v, Block2 %v, Q-Block2 %v", test.name, outer, route, block2, qBlock2), func(t *testing.T) {
				cc, unmatched, refused := newPlaintextResponseConn(t, test.policy, outer, test.expected)
				cc.tokenHandlerContainer.Store(string(token), func(*responsewriter.ResponseWriter[*Conn], *pool.Message) {
					t.Error("the plaintext response answered a protected request")
				})
				if test.required {
					cc.oscoreRequiredResponses.Add(string(token), oscore.Exchange{}, time.Time{})
				}
				if route {
					_, err := cc.openQBlockExchange(context.Background(), token, nil, false)
					require.NoError(t, err)
				}
				var options []message.OptionID
				if block2 {
					options = append(options, message.Block2)
				}
				if qBlock2 {
					options = append(options, message.QBlock2)
				}
				resp := newPlaintextResponse(cc, codes.Content, token, options...)
				released := cc.processIncomingOSCOREMessage(resp, nil)
				// A response that is expected must fit in one message, which one
				// with both block options does not tell.
				accepted := test.accepted && (len(test.expected) == 0 || !block2 || !qBlock2)
				// With Block2, Outer Block-wise gets it before OSCORE does.
				require.Equal(t, !accepted && (!outer || !block2), released)
				if !released {
					cc.ProcessReceivedMessageWithHandler(resp, cc.handleReq)
				}
				if !accepted {
					require.Zero(t, unmatched.Load())
					require.Equal(t, int32(1), refused.Load())
					return
				}
				require.Equal(t, int32(1), unmatched.Load())
				require.Zero(t, refused.Load())
			})
		}
	}
}

// startObservationWithoutExchange registers an observation with token, whose
// exchange has ended although no response to it is delivered yet.
func startObservationWithoutExchange(t *testing.T, cc *Conn, token message.Token) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	req := cc.AcquireMessage(ctx)
	req.SetCode(codes.GET)
	req.SetType(message.NonConfirmable)
	req.SetToken(token)
	req.SetObserve(0)
	done := make(chan struct{})
	go func() {
		defer close(done)
		_, err := cc.doObserve(req, func(*pool.Message) {
			t.Error("the plaintext response notified a protected observation")
		})
		if err == nil {
			t.Error("the plaintext response answered a protected registration")
		}
	}()
	t.Cleanup(func() {
		cancel()
		<-done
	})
	require.Eventually(t, func() bool { return cc.hasOSCOREExchange(token) }, 5*time.Second, time.Millisecond)
	cc.oscoreMu.Lock()
	delete(cc.oscoreExchanges, string(token))
	cc.oscoreRequiredResponses.RemoveToken(string(token))
	cc.oscoreMu.Unlock()
}

// TestAcceptedPlaintextResponseIsGivenToNoObservation checks that an accepted
// plaintext response does not reach an observation with its token, also while
// that has no exchange.
func TestAcceptedPlaintextResponseIsGivenToNoObservation(t *testing.T) {
	token := message.Token{1, 2, 3}
	for _, policy := range []oscore.PlaintextPolicy{oscore.PlaintextDisabled, oscore.PlaintextAllowed} {
		var expected message.Token
		if policy == oscore.PlaintextDisabled {
			expected = token
		}
		cc, unmatched, _ := newPlaintextResponseConn(t, policy, false, expected)
		startObservationWithoutExchange(t, cc, token)
		resp := newPlaintextResponse(cc, codes.Content, token, message.Observe)
		require.False(t, cc.processIncomingOSCOREMessage(resp, nil))
		cc.ProcessReceivedMessageWithHandler(resp, cc.handleReq)
		require.Equal(t, int32(1), unmatched.Load())
	}
}

// TestAcceptedUnprotectedErrorStaysAccepted checks that an unprotected error
// that was accepted for its exchange is not refused in Outer Block-wise mode
// once a protected response ended the exchange.
func TestAcceptedUnprotectedErrorStaysAccepted(t *testing.T) {
	cc, _, _ := newPlaintextResponseConn(t, oscore.PlaintextDisabled, true, nil)
	resp := newPlaintextResponse(cc, codes.Unauthorized, message.Token{1}, message.Block2)
	require.Error(t, cc.refuseUnprotectedOSCOREResponse(resp))
	accepted, handled := cc.unprotectIncomingOSCOREResponse(resp)
	require.False(t, accepted)
	require.False(t, handled)
	resp.SetContext(oscore.ContextWithUnprotectedProcessingError(resp.Context()))
	require.NoError(t, cc.refuseUnprotectedOSCOREResponse(resp))
	accepted, _ = cc.unprotectIncomingOSCOREResponse(resp)
	require.True(t, accepted)
	require.True(t, cc.awaitsOSCOREVerification(resp), "it is not verified")
}

// TestAcceptedResponseKeepsProtection checks that how a response was accepted
// is still known when a processor of received messages replaced its context, or
// handles a copy of it, or replaced the message in place.
func TestAcceptedResponseKeepsProtection(t *testing.T) {
	for _, state := range []responseprotection.State{
		responseprotection.Verified, responseprotection.UnprotectedError, responseprotection.UnprotectedProxyError,
		responseprotection.UnsolicitedPlaintext, responseprotection.ExpectedPlaintext,
	} {
		cc, _, _ := newPlaintextResponseConn(t, oscore.PlaintextDisabled, true, nil)
		resp := newPlaintextResponse(cc, codes.Unauthorized, message.Token{1})
		cc.setResponseProtection(resp, state)
		requireState := func(r *pool.Message) {
			t.Helper()
			require.False(t, isOSCOREResponseDecided(r))
			cc.markResponseProtection(r)
			require.True(t, isOSCOREResponseDecided(r))
			require.Equal(t, state == responseprotection.Verified, isOSCOREResponseAlreadyProcessed(r))
			require.Equal(t, state == responseprotection.UnprotectedError || state == responseprotection.UnprotectedProxyError,
				oscore.IsUnprotectedError(r.Context()))
			require.Equal(t, state == responseprotection.UnprotectedProxyError, oscore.IsUnprotectedProxyError(r.Context()))
			require.Equal(t, state.Plaintext(), plaintextResponseOf(r) == state)
			marked := r.Context()
			cc.markResponseProtection(r)
			require.Equal(t, marked, r.Context(), "marked only once")
		}
		clone := cc.AcquireMessage(cc.Context())
		require.NoError(t, resp.Clone(clone))
		requireState(clone)
		resp.SetMessage(message.Message{Code: codes.Unauthorized, Token: message.Token{1}})
		resp.SetContext(cc.Context())
		requireState(resp)
		resp.SetContext(nil) //nolint:staticcheck
		requireState(resp)
	}
}

// startTransferBetweenBlocks starts a block-wise transfer with token that waits
// between two blocks.
func startTransferBetweenBlocks(t *testing.T, cc *Conn, token message.Token) {
	t.Helper()
	req := cc.AcquireMessage(cc.Context())
	req.SetCode(codes.GET)
	req.SetToken(token)
	between, done := make(chan struct{}), make(chan struct{})
	ctx, cancel := context.WithCancel(cc.Context())
	go func() {
		defer close(done)
		_, err := cc.blockWise.Do(req, cc.blockwiseSZX, 1024, cc.peerEndpoint(), func(*pool.Message) (*pool.Message, error) {
			close(between)
			<-ctx.Done()
			return nil, ctx.Err()
		})
		assert.Error(t, err)
	}()
	<-between
	t.Cleanup(func() {
		cancel()
		<-done
	})
}

// acknowledgeMessageID records that the message received with mid got an Empty
// ACK.
func acknowledgeMessageID(t *testing.T, cc *Conn, mid int32) {
	t.Helper()
	ack := cc.AcquireMessage(cc.Context())
	defer cc.ReleaseMessage(ack)
	setEmptyAcknowledgementMessage(ack, mid)
	require.NoError(t, cc.addResponseToCache(mid, ack))
}

// receiveConfirmablePlaintext handles a Confirmable plaintext response with mid
// and returns the only message sent for it.
func receiveConfirmablePlaintext(t *testing.T, cc *Conn, token message.Token, mid int32, block2 []byte) *pool.Message {
	t.Helper()
	session, ok := cc.session.(*recordingSession)
	require.True(t, ok)
	before := session.writtenCount()
	resp := newPlaintextResponse(cc, codes.Content, token)
	resp.SetType(message.Confirmable)
	resp.SetMessageID(mid)
	if block2 != nil {
		resp.SetOptionBytes(message.Block2, block2)
	}
	if !cc.processIncomingOSCOREMessage(resp, nil) {
		cc.ProcessReceivedMessageWithHandler(resp, cc.handleReq)
	}
	require.Equal(t, before+1, session.writtenCount())
	reply := session.lastWritten()
	require.Equal(t, codes.Empty, reply.Code())
	require.Equal(t, mid, reply.MessageID())
	require.Empty(t, reply.Token())
	return reply
}

// TestRepeatedPlaintextResponseIsAcknowledged checks that a plaintext response
// that was accepted gets its Empty ACK again when it is repeated once it is no
// longer expected, and is neither delivered again nor reported.
func TestRepeatedPlaintextResponseIsAcknowledged(t *testing.T) {
	const mid = 4242
	token := message.Token{1, 2, 3}
	for _, test := range []struct {
		name  string
		cache MessageCache
		evict bool
	}{
		{name: "cached"},
		{name: "evicted", cache: newMessageCacheWithLimit(1), evict: true},
		{name: "custom cache", cache: newMapResponseCache()},
	} {
		t.Run(test.name, func(t *testing.T) {
			cc, unmatched, refused := newPlaintextResponseConn(t, oscore.PlaintextDisabled, false, token)
			if test.cache != nil {
				cc.responseMsgCache = test.cache
			}
			require.Equal(t, message.Acknowledgement, receiveConfirmablePlaintext(t, cc, token, mid, nil).Type())
			if test.evict {
				acknowledgeMessageID(t, cc, mid+1)
				require.Equal(t, responseEvictedEmptyAck, cc.responseStateOf(mid, time.Now()))
			}
			cc.awaitsPlaintextResponse = nil
			for range 2 {
				require.Equal(t, message.Acknowledgement, receiveConfirmablePlaintext(t, cc, token, mid, nil).Type())
			}
			require.Equal(t, int32(1), unmatched.Load())
			require.Zero(t, refused.Load())

			// Another message is no repeat.
			require.Equal(t, message.Reset, receiveConfirmablePlaintext(t, cc, token, mid+2, nil).Type())
			require.Equal(t, int32(1), unmatched.Load())
			require.Equal(t, int32(1), refused.Load())
		})
	}
}

// The repeat of an accepted response is acknowledged also when a protected
// request uses its token by now. That request does not get it.
func TestRepeatedPlaintextResponseIsAcknowledgedAfterTokenReuse(t *testing.T) {
	const mid = 4242
	token := message.Token{1, 2, 3}
	for _, test := range []struct {
		name  string
		reuse func(cc *Conn)
	}{
		{name: "request with an exchange", reuse: func(cc *Conn) {
			cc.oscoreExchanges[string(token)] = udpOSCOREExchange{}
		}},
		{name: "response must be protected", reuse: func(cc *Conn) {
			cc.oscoreRequiredResponses.Add(string(token), oscore.Exchange{}, time.Time{})
		}},
	} {
		t.Run(test.name, func(t *testing.T) {
			cc, unmatched, refused := newPlaintextResponseConn(t, oscore.PlaintextDisabled, false, token)
			require.Equal(t, message.Acknowledgement, receiveConfirmablePlaintext(t, cc, token, mid, nil).Type())
			cc.awaitsPlaintextResponse = nil
			test.reuse(cc)
			var delivered atomic.Int32
			cc.tokenHandlerContainer.Store(string(token), func(*responsewriter.ResponseWriter[*Conn], *pool.Message) { delivered.Add(1) })

			ack := receiveConfirmablePlaintext(t, cc, token, mid, nil)
			require.Equal(t, message.Acknowledgement, ack.Type())
			require.Equal(t, codes.Empty, ack.Code())
			require.Equal(t, int32(mid), ack.MessageID())
			require.Equal(t, int32(1), unmatched.Load())
			require.Zero(t, delivered.Load())
			require.Equal(t, int32(1), refused.Load())
		})
	}
}

// TestRepeatedPlaintextBlockIsAcknowledged is
// TestRepeatedPlaintextResponseIsAcknowledged for a response with Block2, which
// Outer Block-wise gets before OSCORE does.
func TestRepeatedPlaintextBlockIsAcknowledged(t *testing.T) {
	const mid = 4242
	token := message.Token{1, 2, 3}
	for _, outer := range []bool{false, true} {
		for _, reused := range []bool{false, true} {
			t.Run(fmt.Sprintf("outer %v, token reused %v", outer, reused), func(t *testing.T) {
				cc, unmatched, refused := newPlaintextResponseConn(t, oscore.PlaintextDisabled, outer, token)
				for range 2 {
					require.Equal(t, message.Acknowledgement, receiveConfirmablePlaintext(t, cc, token, mid, []byte{0x02}).Type())
					cc.awaitsPlaintextResponse = nil
					if reused {
						cc.oscoreRequiredResponses.Add(string(token), oscore.Exchange{}, time.Time{})
					}
				}
				require.Equal(t, int32(1), unmatched.Load())
				reported := int32(0)
				if reused && !outer {
					reported = 1
				}
				require.Equal(t, reported, refused.Load())
			})
		}
	}
}

// TestRepeatedAcknowledgmentWriteErrorIsReported checks that a failed write of
// the repeated Empty ACK is reported.
func TestRepeatedAcknowledgmentWriteErrorIsReported(t *testing.T) {
	const mid = 4242
	cc, _, refused := newPlaintextResponseConn(t, oscore.PlaintextDisabled, false, nil)
	acknowledgeMessageID(t, cc, mid)
	session, ok := cc.session.(*recordingSession)
	require.True(t, ok)
	writeErr := errors.New("write failed")
	session.setWriteError(writeErr)
	var reported []error
	cc.errors = func(err error) { reported = append(reported, err) }
	resp := newPlaintextResponse(cc, codes.Content, message.Token{1})
	resp.SetType(message.Confirmable)
	resp.SetMessageID(mid)
	require.True(t, cc.processIncomingOSCOREMessage(resp, nil))
	require.Len(t, reported, 1)
	require.ErrorIs(t, reported[0], writeErr)
	require.Zero(t, refused.Load())
}

// TestRefusedPlaintextResponseIsRejected checks that a refused Confirmable
// plaintext response gets a Reset, so that the peer stops retransmitting it and
// notifying, unless the peer could take the Reset for that of a protected
// exchange.
func TestRefusedPlaintextResponseIsRejected(t *testing.T) {
	const mid = 4242
	token := message.Token{1, 2, 3}
	for _, test := range []struct {
		name  string
		setup func(cc *Conn, resp *pool.Message)
		reset bool
	}{
		{name: "matches nothing", reset: true},
		{name: "notification that matches nothing", reset: true, setup: func(_ *Conn, resp *pool.Message) { resp.SetObserve(2) }},
		{name: "Non-confirmable", setup: func(_ *Conn, resp *pool.Message) { resp.SetType(message.NonConfirmable) }},
		{name: "with the OSCORE option", setup: func(_ *Conn, resp *pool.Message) { resp.SetOptionBytes(message.OSCORE, nil) }},
		{name: "sent to a group", setup: func(_ *Conn, resp *pool.Message) {
			resp.SetControlMessage(&coapNet.ControlMessage{Dst: net.IPv4(224, 0, 1, 187)})
		}},
		{name: "no token", setup: func(_ *Conn, resp *pool.Message) { resp.SetToken(nil) }},
		{name: "protected response required", setup: func(cc *Conn, _ *pool.Message) {
			cc.oscoreRequiredResponses.Add(string(token), oscore.Exchange{}, time.Time{})
		}},
		{name: "request waits", setup: func(cc *Conn, _ *pool.Message) {
			cc.tokenHandlerContainer.Store(string(token), func(*responsewriter.ResponseWriter[*Conn], *pool.Message) {})
		}},
		{name: "Q-Block transfer", setup: func(cc *Conn, _ *pool.Message) {
			_, err := cc.openQBlockExchange(context.Background(), token, nil, false)
			require.NoError(t, err)
		}},
		{name: "block-wise transfer", setup: func(cc *Conn, _ *pool.Message) {
			startTransferBetweenBlocks(t, cc, token)
		}},
		{name: "observation", setup: func(cc *Conn, _ *pool.Message) {
			startObservationWithoutExchange(t, cc, token)
			cc.tokenHandlerContainer.Delete(string(token))
		}},
		{name: "Message ID of a protected response", setup: func(cc *Conn, _ *pool.Message) {
			protected := newPlaintextResponse(cc, codes.Content, token)
			defer cc.ReleaseMessage(protected)
			protected.SetMessageID(mid)
			cc.recordIncomingOSCOREResponse(protected, nil, []byte("protected"))
		}},
		{name: "Message ID of a protected request", setup: func(cc *Conn, _ *pool.Message) {
			cc.oscoreRequests.add(&udpOSCOREMessage{mid: mid, expires: time.Now().Add(time.Minute)})
		}},
		{name: "Message ID of a message being handled", setup: func(cc *Conn, _ *pool.Message) {
			_, err := cc.addPendingMessage(mid, 1, time.Now())
			require.NoError(t, err)
		}},
		{name: "Message ID of a verified response being handled", setup: func(cc *Conn, _ *pool.Message) {
			_, err := cc.addPendingMessage(verifiedResponseID(mid), 1, time.Now())
			require.NoError(t, err)
		}},
		{name: "Message ID of a verified request being handled", setup: func(cc *Conn, _ *pool.Message) {
			_, err := cc.addPendingMessage(verifiedMessageID(mid), 1, time.Now())
			require.NoError(t, err)
		}},
		{name: "Message ID of an answered verified response", setup: func(cc *Conn, _ *pool.Message) {
			answer := newPlaintextResponse(cc, codes.Content, token)
			defer cc.ReleaseMessage(answer)
			require.NoError(t, cc.addResponseToCache(verifiedResponseID(mid), answer))
		}},
		{name: "Message ID of an answered message", setup: func(cc *Conn, _ *pool.Message) {
			answer := newPlaintextResponse(cc, codes.Content, token)
			defer cc.ReleaseMessage(answer)
			answer.SetType(message.Acknowledgement)
			answer.SetMessageID(mid)
			require.NoError(t, cc.addResponseToCache(mid, answer))
		}},
		{name: "Non-confirmable with the Message ID of an acknowledged message", setup: func(cc *Conn, resp *pool.Message) {
			resp.SetType(message.NonConfirmable)
			acknowledgeMessageID(t, cc, mid)
		}},
		{name: "with the OSCORE option and the Message ID of an acknowledged message", setup: func(cc *Conn, resp *pool.Message) {
			resp.SetOptionBytes(message.OSCORE, nil)
			acknowledgeMessageID(t, cc, mid)
		}},
		{name: "Message ID of an answered message, custom cache", setup: func(cc *Conn, _ *pool.Message) {
			cc.responseMsgCache = newMapResponseCache()
			answer := newPlaintextResponse(cc, codes.Content, token)
			defer cc.ReleaseMessage(answer)
			answer.SetType(message.Acknowledgement)
			answer.SetMessageID(mid)
			require.NoError(t, cc.addResponseToCache(mid, answer))
		}},
		{name: "custom cache that cannot be read", reset: true, setup: func(cc *Conn, _ *pool.Message) {
			cc.responseMsgCache = failingResponseCache{MessageCache: newMessageCache(), err: errors.New("cache read failed")}
		}},
	} {
		t.Run(test.name, func(t *testing.T) {
			cc, unmatched, refused := newPlaintextResponseConn(t, oscore.PlaintextDisabled, false, message.Token{9})
			resp := newPlaintextResponse(cc, codes.Content, token)
			resp.SetType(message.Confirmable)
			resp.SetMessageID(mid)
			if test.setup != nil {
				test.setup(cc, resp)
			}
			session, ok := cc.session.(*recordingSession)
			require.True(t, ok)
			before := session.writtenCount()
			var wantRefused int32 = 1
			if resp.HasOption(message.OSCORE) {
				// It is reported with another error.
				wantRefused = 0
			}
			require.True(t, cc.processIncomingOSCOREMessage(resp, nil))
			require.Zero(t, unmatched.Load())
			require.Equal(t, wantRefused, refused.Load())
			if !test.reset {
				require.Equal(t, before, session.writtenCount())
				return
			}
			require.Equal(t, before+1, session.writtenCount())
			reset := session.lastWritten()
			require.Equal(t, message.Reset, reset.Type())
			require.Equal(t, codes.Empty, reset.Code())
			require.Equal(t, int32(mid), reset.MessageID())
			require.Empty(t, reset.Token())
		})
	}
}

// TestOuterBlockwiseReturnsNoPlaintextResponse checks that a request sent with
// Outer Block-wise is not answered by a plaintext response that the plaintext
// policy accepts, once the request has no exchange.
func TestOuterBlockwiseReturnsNoPlaintextResponse(t *testing.T) {
	cc, _, _ := newPlaintextResponseConn(t, oscore.PlaintextAllowed, true, nil)
	recording, ok := cc.session.(*recordingSession)
	require.True(t, ok)
	recording.mu.Lock()
	recording.writeHook = func(req *pool.Message) {
		cc.oscoreMu.Lock()
		delete(cc.oscoreExchanges, string(req.Token()))
		cc.oscoreRequiredResponses.RemoveToken(string(req.Token()))
		cc.oscoreMu.Unlock()
		handler, exists := cc.tokenHandlerContainer.Load(string(req.Token()))
		if !exists {
			t.Error("no request waits")
			return
		}
		resp := newPlaintextResponse(cc, codes.Content, req.Token())
		handler(responsewriter.New(resp, cc), resp)
	}
	recording.mu.Unlock()
	req := cc.AcquireMessage(context.Background())
	defer cc.ReleaseMessage(req)
	req.SetType(message.NonConfirmable)
	req.SetCode(codes.GET)
	req.SetToken(message.Token{1})
	_, err := cc.doOuterBlockwise(req)
	require.ErrorIs(t, err, oscore.ErrOSCORERequired)
}

// TestExpectedPlaintextBlockIsRefused checks that a block of a plaintext response
// that is expected is neither passed on as the whole response nor taken by the
// transfer of a protected request with the same token. One of an unsolicited
// response is passed on as it was received.
func TestExpectedPlaintextBlockIsRefused(t *testing.T) {
	token := message.Token{1, 2, 3}
	for _, test := range []struct {
		name     string
		option   message.OptionID
		value    []byte
		repeated []byte
		// other is a second block option with the same value.
		other    message.OptionID
		expected message.Token
		accepted bool
	}{
		{name: "unsolicited first block", option: message.Block2, value: []byte{0x0a}, expected: message.Token{9}, accepted: true},
		{name: "whole", option: message.Block2, value: []byte{0x02}, accepted: true},
		{name: "first block", option: message.Block2, value: []byte{0x0a}},
		{name: "last block", option: message.Block2, value: []byte{0x12}},
		{name: "invalid block", option: message.Block2, value: []byte{1, 2, 3, 4}},
		{name: "reserved size", option: message.Block2, value: []byte{0x07}},
		{name: "reserved Q-Block2 size", option: message.QBlock2, value: []byte{0x07}},
		{name: "block option too long", option: message.Block2, value: []byte{0, 0, 0, 0}},
		{name: "repeated block option", option: message.Block2, value: []byte{0x02}, repeated: []byte{0x0a}},
		{name: "whole with Q-Block2", option: message.QBlock2, value: []byte{0x02}, accepted: true},
		{name: "first Q-Block2 block", option: message.QBlock2, value: []byte{0x0a}},
		{name: "last Q-Block2 block", option: message.QBlock2, value: []byte{0x12}},
		{name: "both block options", option: message.Block2, value: []byte{0x02}, other: message.QBlock2},
		{name: "Q-Block option too long", option: message.QBlock2, value: []byte{0, 0, 0, 0}},
		{name: "repeated Q-Block option", option: message.QBlock2, value: []byte{0x02}, repeated: []byte{0x0a}},
	} {
		for _, outer := range []bool{false, true} {
			t.Run(fmt.Sprintf("%v, outer %v", test.name, outer), func(t *testing.T) {
				expected := token
				if test.expected != nil {
					expected = test.expected
				}
				cc, unmatched, refused := newPlaintextResponseConn(t, oscore.PlaintextAllowed, outer, expected)
				startTransferBetweenBlocks(t, cc, token)
				session, ok := cc.session.(*recordingSession)
				require.True(t, ok)
				before := session.writtenCount()
				resp := newPlaintextResponse(cc, codes.Content, token)
				resp.SetOptionBytes(test.option, test.value)
				if test.other != 0 {
					resp.SetOptionBytes(test.other, test.value)
				}
				if test.repeated != nil {
					resp.AddOptionBytes(test.option, test.repeated)
				}
				// With Block2, Outer Block-wise gets it before OSCORE does.
				late := outer && resp.HasOption(message.Block2)
				released := cc.processIncomingOSCOREMessage(resp, nil)
				require.Equal(t, !test.accepted && !late, released)
				if !released {
					cc.ProcessReceivedMessageWithHandler(resp, cc.handleReq)
				}
				require.Equal(t, before, session.writtenCount())
				if test.accepted {
					require.Equal(t, int32(1), unmatched.Load())
					require.Zero(t, refused.Load())
					return
				}
				require.Zero(t, unmatched.Load())
				require.Equal(t, int32(1), refused.Load())
			})
		}
	}
}

// A refused Confirmable block is reset, so that the peer does not repeat it.
func TestRefusedConfirmablePlaintextBlockIsReset(t *testing.T) {
	token := message.Token{1, 2, 3}
	for _, test := range []struct {
		policy   oscore.PlaintextPolicy
		expected message.Token
		option   message.OptionID
	}{
		{oscore.PlaintextAllowed, token, message.Block2},
		{oscore.PlaintextDisabled, token, message.Block2},
		{oscore.PlaintextDisabled, nil, message.Block2},
		{oscore.PlaintextDisabled, nil, message.Block1},
	} {
		for _, outer := range []bool{false, true} {
			// Block-wise drops a 2.31 that continues no upload.
			for _, code := range []codes.Code{codes.Content, codes.Continue} {
				t.Run(fmt.Sprintf("policy %v, expected %v, %v, outer %v, %v", test.policy, test.expected, test.option, outer, code), func(t *testing.T) {
					cc, unmatched, refused := newPlaintextResponseConn(t, test.policy, outer, test.expected)
					session, ok := cc.session.(*recordingSession)
					require.True(t, ok)
					before := session.writtenCount()
					resp := newPlaintextResponse(cc, code, token)
					resp.SetType(message.Confirmable)
					resp.SetOptionBytes(test.option, []byte{0x0a})
					messageID := resp.MessageID()
					released := cc.processIncomingOSCOREMessage(resp, nil)
					require.Equal(t, !outer, released)
					if !released {
						cc.ProcessReceivedMessageWithHandler(resp, cc.handleReq)
					}
					require.Zero(t, unmatched.Load())
					require.Equal(t, int32(1), refused.Load())
					require.Equal(t, before+1, session.writtenCount())
					reply := session.lastWritten()
					require.Equal(t, message.Reset, reply.Type())
					require.Equal(t, codes.Empty, reply.Code())
					require.Equal(t, messageID, reply.MessageID())
				})
			}
		}
	}
}

// TestRefusedPlaintextBlockWithTokenInUseIsNotReset checks that a refused block
// of an expected response gets no Reset, nor an ACK, when a protected transfer
// has its token: the peer could take the Reset for that of the transfer.
func TestRefusedPlaintextBlockWithTokenInUseIsNotReset(t *testing.T) {
	token := message.Token{1, 2, 3}
	for _, option := range []message.OptionID{message.Block2, message.QBlock2} {
		t.Run(option.String(), func(t *testing.T) {
			cc, unmatched, refused := newPlaintextResponseConn(t, oscore.PlaintextDisabled, false, token)
			startTransferBetweenBlocks(t, cc, token)
			session, ok := cc.session.(*recordingSession)
			require.True(t, ok)
			before := session.writtenCount()
			resp := newPlaintextResponse(cc, codes.Content, token)
			resp.SetType(message.Confirmable)
			resp.SetOptionBytes(option, []byte{0x0a})
			require.True(t, cc.processIncomingOSCOREMessage(resp, nil))
			require.Equal(t, before, session.writtenCount())
			require.Zero(t, unmatched.Load())
			require.Equal(t, int32(1), refused.Load())
		})
	}
}

// TestRepeatedRefusedPlaintextBlockIsResetAgain checks that a refused block gets
// a Reset each time it is received, also once the response is no longer expected.
func TestRepeatedRefusedPlaintextBlockIsResetAgain(t *testing.T) {
	const mid = 4242
	token := message.Token{1, 2, 3}
	for _, outer := range []bool{false, true} {
		t.Run(fmt.Sprintf("outer %v", outer), func(t *testing.T) {
			cc, unmatched, refused := newPlaintextResponseConn(t, oscore.PlaintextDisabled, outer, token)
			for i := range 3 {
				if i == 2 {
					cc.awaitsPlaintextResponse = nil
				}
				require.Equal(t, message.Reset, receiveConfirmablePlaintext(t, cc, token, mid, []byte{0x0a}).Type())
				require.Equal(t, int32(i)+1, refused.Load())
			}
			require.Zero(t, unmatched.Load())
		})
	}
}

// TestRefusedPlaintextBlockWithAcknowledgedMessageIDIsReported checks that a
// refused block is reported also when its Message ID got an Empty ACK before,
// which it then gets again.
func TestRefusedPlaintextBlockWithAcknowledgedMessageIDIsReported(t *testing.T) {
	const mid = 4242
	token := message.Token{1, 2, 3}
	cc, unmatched, refused := newPlaintextResponseConn(t, oscore.PlaintextDisabled, false, token)
	acknowledgeMessageID(t, cc, mid)
	require.Equal(t, message.Acknowledgement, receiveConfirmablePlaintext(t, cc, token, mid, []byte{0x0a}).Type())
	require.Zero(t, unmatched.Load())
	require.Equal(t, int32(1), refused.Load())
}

// TestExpectedPlaintextBlockAcceptedLateIsRefused checks that a block of an
// expected plaintext response is refused, not passed on as the whole response,
// also when the response is accepted only after block-wise transfer handled it.
func TestExpectedPlaintextBlockAcceptedLateIsRefused(t *testing.T) {
	token := message.Token{1, 2, 3}
	for _, unpaired := range []bool{false, true} {
		for _, test := range []struct {
			name     string
			value    []byte
			accepted bool
		}{
			{name: "whole", value: []byte{0x02}, accepted: true},
			{name: "first of several", value: []byte{0x0a}},
			{name: "last of several", value: []byte{0x12}},
		} {
			t.Run(fmt.Sprintf("%v, unpaired %v", test.name, unpaired), func(t *testing.T) {
				cc, unmatched, refused := newPlaintextResponseConn(t, oscore.PlaintextDisabled, true, token)
				resp := newPlaintextResponse(cc, codes.Content, token)
				defer cc.ReleaseMessage(resp)
				resp.SetOptionBytes(message.Block2, test.value)
				handle := cc.handleResponse
				if unpaired {
					handle = cc.handleUnpairedBlock2Response
				}
				require.Equal(t, test.accepted, handle(responsewriter.New(cc.AcquireMessage(cc.Context()), cc), resp))
				if test.accepted {
					require.Equal(t, int32(1), unmatched.Load())
					require.Zero(t, refused.Load())
					return
				}
				require.Zero(t, unmatched.Load())
				require.Equal(t, int32(1), refused.Load())
			})
		}
	}
}

// TestPlaintextResponseAcceptedLateIsGivenToNoRequest checks that a response
// that is accepted as a plaintext one only after block-wise transfer handled it
// answers no protected request.
func TestPlaintextResponseAcceptedLateIsGivenToNoRequest(t *testing.T) {
	token := message.Token{1, 2, 3}
	cc, unmatched, _ := newPlaintextResponseConn(t, oscore.PlaintextAllowed, true, nil)
	cc.tokenHandlerContainer.Store(string(token), func(*responsewriter.ResponseWriter[*Conn], *pool.Message) {
		t.Error("the plaintext response answered a protected request")
	})
	resp := newPlaintextResponse(cc, codes.Content, token)
	defer cc.ReleaseMessage(resp)
	require.True(t, cc.handleResponse(responsewriter.New(cc.AcquireMessage(cc.Context()), cc), resp))
	require.Equal(t, int32(1), unmatched.Load())
}

// TestPlaintextBlockAcceptedLateIsGivenToNoObservation is
// TestPlaintextResponseAcceptedLateIsGivenToNoRequest for a block of a
// notification.
func TestPlaintextBlockAcceptedLateIsGivenToNoObservation(t *testing.T) {
	token := message.Token{1, 2, 3}
	cc, unmatched, _ := newPlaintextResponseConn(t, oscore.PlaintextAllowed, true, nil)
	startObservationWithoutExchange(t, cc, token)
	resp := newPlaintextResponse(cc, codes.Content, token, message.Observe, message.Block2)
	defer cc.ReleaseMessage(resp)
	require.True(t, cc.handleUnpairedBlock2Response(responsewriter.New(cc.AcquireMessage(cc.Context()), cc), resp))
	require.Equal(t, int32(1), unmatched.Load())
}

// A plaintext response that is refused or matches nothing only once it is
// handled gets no Reset either when it has the Message ID of a verified one,
// which is still handled: the peer could take the Reset for that of the
// verified one.
func TestPlaintextResponseWithMessageIDOfVerifiedResponseIsNotReset(t *testing.T) {
	const mid = 4242
	token := message.Token{1, 2, 3}
	for _, test := range []struct {
		name   string
		policy oscore.PlaintextPolicy
		outer  bool
		block2 []byte
	}{
		{name: "block in Outer Block-wise", policy: oscore.PlaintextDisabled, outer: true, block2: []byte{0x0a}},
		{name: "plaintext allowed", policy: oscore.PlaintextAllowed},
	} {
		for _, known := range []bool{false, true} {
			t.Run(fmt.Sprintf("%v, known %v", test.name, known), func(t *testing.T) {
				cc, _, _ := newPlaintextResponseConn(t, test.policy, test.outer, message.Token{9})
				cc.unmatchedResponseHandler = nil
				if !known {
					require.Equal(t, message.Reset, receiveConfirmablePlaintext(t, cc, token, mid, test.block2).Type())
					return
				}
				_, err := cc.addPendingMessage(verifiedResponseID(mid), 1, time.Now())
				require.NoError(t, err)
				session, ok := cc.session.(*recordingSession)
				require.True(t, ok)
				resp := newPlaintextResponse(cc, codes.Content, token)
				resp.SetType(message.Confirmable)
				resp.SetMessageID(mid)
				if test.block2 != nil {
					resp.SetOptionBytes(message.Block2, test.block2)
				}
				require.False(t, cc.processIncomingOSCOREMessage(resp, nil))
				cc.ProcessReceivedMessageWithHandler(resp, cc.handleReq)
				require.Zero(t, session.writtenCount())
			})
		}
	}
}
