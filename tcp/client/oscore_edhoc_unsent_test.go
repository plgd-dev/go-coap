package client

import (
	"context"
	"errors"
	"net"
	"testing"
	"time"

	"github.com/plgd-dev/go-coap/v3/message"
	"github.com/plgd-dev/go-coap/v3/message/codes"
	"github.com/plgd-dev/go-coap/v3/message/pool"
	coapNet "github.com/plgd-dev/go-coap/v3/net"
	netClient "github.com/plgd-dev/go-coap/v3/net/client"
	"github.com/plgd-dev/go-coap/v3/net/oscore"
	"github.com/plgd-dev/go-coap/v3/tcp/coder"
	"github.com/stretchr/testify/require"
)

var tcpEDHOCMessage3Secret = []byte("combined request not sent")

func newTCPEDHOCMessage3Conn(t *testing.T, transport net.Conn) (*Conn, *oscore.Processor) {
	t.Helper()
	clientContext, err := oscore.NewContext(oscore.ContextConfig{
		UnsafeVolatileSenderSequence: true,
		AcceptReplayStateLoss:        true,
		MasterSecret:                 tcpEDHOCMessage3Secret,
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

// TestTCPEDHOCCombinedRequestTokenInUseKeepsMessage3: a combined request that
// is refused because a plaintext request with its token is being written gives
// its EDHOC message_3 back, and the next request on the context carries it.
func TestTCPEDHOCCombinedRequestTokenInUseKeepsMessage3(t *testing.T) {
	transport := &tcpClientWriteRecorder{}
	cc, processor := newTCPEDHOCMessage3Conn(t, transport)
	token := message.Token{1}
	key := oscore.ExchangeTrackerKey(token)
	cc.oscorePlaintextWrites = map[string]int{key: 1}

	err := writeTCPEDHOCRequest(context.Background(), t, cc, token)
	var notSent *netClient.RequestNotSentError
	require.ErrorAs(t, err, &notSent)
	require.ErrorIs(t, err, oscore.ErrTokenInUse)
	require.Empty(t, transport.writes)
	require.True(t, processor.HasPendingEDHOCMessage3(), "a refused request must give message_3 back")
	_, tracked := cc.edhocMessage3Carriers.Load(key)
	require.False(t, tracked, "a refused request must not stay recorded as the carrier")

	delete(cc.oscorePlaintextWrites, key)
	require.NoError(t, writeTCPEDHOCRequest(context.Background(), t, cc, token))
	// Until the carrier is answered or abandoned, it may give message_3 back.
	cc.abandonEDHOCMessage3(token)
	require.False(t, processor.HasPendingEDHOCMessage3())
	require.Len(t, transport.writes, 1)
	written := message.Message{Options: make(message.Options, 0, 16)}
	_, err = coder.DefaultCoder.Decode(transport.writes[0], &written)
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

func tcpEDHOCMessage3Carriers(cc *Conn) int {
	n := 0
	cc.edhocMessage3Carriers.Range(func(any, any) bool {
		n++
		return true
	})
	return n
}

// TestTCPEDHOCCombinedWriteMessageCarrierReleasedWithExchange: a combined
// request written with WriteMessage has no Do to drop its EDHOC message_3
// carrier record, so the record goes with its exchange once a response ends
// the exchange, whether a verified 2.xx or an unprotected processing error.
// Otherwise it would keep the exchange and its context until the connection
// closes.
func TestTCPEDHOCCombinedWriteMessageCarrierReleasedWithExchange(t *testing.T) {
	token := message.Token{2}
	key := oscore.ExchangeTrackerKey(token)
	tests := []struct {
		name     string
		response func(t *testing.T, request message.Message) message.Message
	}{
		{
			name: "verified response",
			response: func(t *testing.T, request message.Message) message.Message {
				serverContext, err := oscore.NewContext(oscore.ContextConfig{
					UnsafeVolatileSenderSequence: true,
					AcceptReplayStateLoss:        true,
					MasterSecret:                 tcpEDHOCMessage3Secret,
					SenderID:                     []byte("server"),
					RecipientID:                  []byte("client"),
				})
				require.NoError(t, err)
				// Strip message_3 (a 3-byte CBOR byte string) to get the
				// OSCORE request the server processes (RFC 9668 §3.3.1).
				request.Options = request.Options.Remove(message.EDHOC)
				request.Payload = request.Payload[3:]
				_, serverExchange, err := serverContext.UnprotectRequest(request)
				require.NoError(t, err)
				response, err := serverContext.ProtectResponse(message.Message{
					Code:  codes.Content,
					Token: request.Token,
				}, serverExchange)
				require.NoError(t, err)
				return response
			},
		},
		{
			name: "unprotected processing error",
			response: func(_ *testing.T, request message.Message) message.Message {
				return message.Message{Code: codes.Unauthorized, Token: request.Token}
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			transport := &tcpClientWriteRecorder{}
			cc, _ := newTCPEDHOCMessage3Conn(t, transport)
			require.NoError(t, writeTCPEDHOCRequest(context.Background(), t, cc, token))
			require.Equal(t, 1, tcpEDHOCMessage3Carriers(cc))
			require.Len(t, transport.writes, 1)
			written := message.Message{Options: make(message.Options, 0, 16)}
			_, err := coder.DefaultCoder.Decode(transport.writes[0], &written)
			require.NoError(t, err)
			require.True(t, written.Options.HasOption(message.EDHOC))

			response := pool.NewMessage(context.Background())
			response.SetMessage(tt.response(t, written))
			require.NoError(t, cc.unprotectResponse(response))
			cc.oscoreMu.Lock()
			_, exists := cc.oscoreExchanges[key]
			cc.oscoreMu.Unlock()
			require.False(t, exists)
			require.Zero(t, tcpEDHOCMessage3Carriers(cc), "the carrier record must go with its exchange")
		})
	}
}

func hasTCPOSCOREExchange(cc *Conn, token message.Token) bool {
	cc.oscoreMu.Lock()
	defer cc.oscoreMu.Unlock()
	_, exists := cc.oscoreExchanges[oscore.ExchangeTrackerKey(token)]
	return exists
}

// tcpClientWriteHook records writes like tcpClientWriteRecorder and calls
// onWrite, when set, at the start of each, which may fail it.
type tcpClientWriteHook struct {
	tcpClientWriteRecorder
	onWrite func(n int) error
}

func (c *tcpClientWriteHook) Write(p []byte) (int, error) {
	if c.onWrite != nil {
		if err := c.onWrite(len(c.writes)); err != nil {
			return 0, err
		}
	}
	return c.tcpClientWriteRecorder.Write(p)
}

// writeTCPEDHOCTestRequest writes a protected GET with token and ctx, an
// Observe registration (0) or cancellation (1) when observe is not negative.
// The request is released with the test.
func writeTCPEDHOCTestRequest(
	ctx context.Context, t *testing.T, cc *Conn, token message.Token, observe int,
) (*pool.Message, error) {
	t.Helper()
	req := cc.AcquireMessage(ctx)
	t.Cleanup(func() { cc.ReleaseMessage(req) })
	req.SetCode(codes.GET)
	req.SetToken(token)
	require.NoError(t, req.SetPath("/a"))
	if observe >= 0 {
		req.SetObserve(uint32(observe))
	}
	return req, cc.writeProtectedRequest(req)
}

// TestTCPEDHOCCombinedWriteMessageCarrierReleasedWithoutResponse: the
// exchange of a combined request written with WriteMessage can also end
// without a response that removes it; its EDHOC message_3 carrier record
// goes with it at each such site, and requests it held back can go.
func TestTCPEDHOCCombinedWriteMessageCarrierReleasedWithoutResponse(t *testing.T) {
	token := message.Token{2}
	errWrite := errors.New("write failed")
	tests := []struct {
		name string
		// abandon ends the ctx of the combined request once it is
		// written, which lets the next request go and keeps its carrier
		// record and exchange.
		abandon bool
		// observe makes the combined request an Observe registration.
		observe bool
		// replaced reports that end leaves an exchange with the token,
		// that of another request.
		replaced bool
		// ctx returns the context of the combined request.
		ctx func() context.Context
		// end ends the exchange of the combined request; now moves the
		// clock of the connection, and failWrite fails the next write.
		end func(t *testing.T, cc *Conn, req *pool.Message, now *time.Time, failWrite *bool)
	}{
		{
			name: "expiry on lookup",
			end: func(t *testing.T, cc *Conn, _ *pool.Message, now *time.Time, _ *bool) {
				*now = now.Add(time.Hour)
				response := pool.NewMessage(context.Background())
				response.SetMessage(message.Message{Code: codes.Content, Token: token})
				require.ErrorIs(t, cc.unprotectResponse(response), oscore.ErrOSCORERequired)
			},
		},
		{
			name:     "superseded by a protected request",
			abandon:  true,
			replaced: true,
			end: func(t *testing.T, cc *Conn, _ *pool.Message, now *time.Time, _ *bool) {
				// The exchange expires, and a protected request reuses
				// the token and replaces it before any lookup or expiry
				// removes it.
				*now = now.Add(time.Hour)
				_, err := writeTCPEDHOCTestRequest(context.Background(), t, cc, token, -1)
				require.NoError(t, err)
			},
		},
		{
			name:    "replaced by a protected request whose write fails",
			abandon: true,
			end: func(t *testing.T, cc *Conn, _ *pool.Message, now *time.Time, failWrite *bool) {
				*now = now.Add(time.Hour)
				*failWrite = true
				_, err := writeTCPEDHOCTestRequest(context.Background(), t, cc, token, -1)
				require.ErrorIs(t, err, errWrite)
			},
		},
		{
			name: "superseded by a plaintext request",
			end: func(t *testing.T, cc *Conn, _ *pool.Message, now *time.Time, _ *bool) {
				*now = now.Add(time.Hour)
				require.NoError(t, cc.supersedeTCPOSCOREExchanges(oscore.ExchangeTrackerKey(token)))
			},
		},
		{
			name: "response requirement release",
			end: func(_ *testing.T, cc *Conn, req *pool.Message, _ *time.Time, _ *bool) {
				cc.releaseTCPOSCOREResponseRequirement(req)
			},
		},
		{
			name: "blockwise consumer release",
			ctx: func() context.Context {
				return context.WithValue(context.Background(), tcpOSCOREBlockwiseConsumerKey{}, &tcpOSCOREBlockwiseConsumer{})
			},
			end: func(_ *testing.T, cc *Conn, req *pool.Message, _ *time.Time, _ *bool) {
				consumer, _ := req.Context().Value(tcpOSCOREBlockwiseConsumerKey{}).(*tcpOSCOREBlockwiseConsumer)
				cc.releaseTCPOSCOREBlockwiseConsumer(consumer)
			},
		},
		{
			// The exchange stays for an Observe cancellation that may follow.
			name:     "observation release",
			observe:  true,
			replaced: true,
			end: func(_ *testing.T, cc *Conn, _ *pool.Message, _ *time.Time, _ *bool) {
				cc.CancelObservationInstance(token, nil)
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			failWrite := false
			transport := &tcpClientWriteHook{onWrite: func(int) error {
				if failWrite {
					return errWrite
				}
				return nil
			}}
			cc, processor := newTCPEDHOCMessage3Conn(t, transport)
			now := time.Now()
			cc.oscoreNow = func() time.Time { return now }
			ctx := context.Background()
			if tt.ctx != nil {
				ctx = tt.ctx()
			}
			ctx, cancel := context.WithCancel(ctx)
			defer cancel()
			observe := -1
			if tt.observe {
				observe = 0
			}
			req, err := writeTCPEDHOCTestRequest(ctx, t, cc, token, observe)
			require.NoError(t, err)
			require.Equal(t, 1, tcpEDHOCMessage3Carriers(cc))
			require.True(t, hasTCPOSCOREExchange(cc, token))
			if tt.abandon {
				cancel()
				require.Eventually(t, func() bool { return !processor.HasPendingEDHOCMessage3() }, time.Second, time.Millisecond)
			} else {
				require.True(t, processor.HasPendingEDHOCMessage3(), "an unanswered carrier holds requests back")
			}

			tt.end(t, cc, req, &now, &failWrite)
			require.Equal(t, tt.replaced, hasTCPOSCOREExchange(cc, token))
			require.Zero(t, tcpEDHOCMessage3Carriers(cc), "the carrier record must go with its exchange")
			require.False(t, processor.HasPendingEDHOCMessage3(), "requests held back by the carrier must go")
		})
	}
}

// TestTCPEDHOCCombinedWriteMessageCarrierKeptByObserveCancellation: an Observe
// cancellation keeps the registration it cancels, so the carrier record of a
// combined registration stays once the cancellation is written.
func TestTCPEDHOCCombinedWriteMessageCarrierKeptByObserveCancellation(t *testing.T) {
	token := message.Token{2}
	cc, processor := newTCPEDHOCMessage3Conn(t, &tcpClientWriteRecorder{})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	_, err := writeTCPEDHOCTestRequest(ctx, t, cc, token, 0)
	require.NoError(t, err)
	cancel()
	require.Eventually(t, func() bool { return !processor.HasPendingEDHOCMessage3() }, time.Second, time.Millisecond)
	_, err = writeTCPEDHOCTestRequest(context.Background(), t, cc, token, 1)
	require.NoError(t, err)
	require.True(t, hasTCPOSCOREExchange(cc, token))
	require.Equal(t, 1, tcpEDHOCMessage3Carriers(cc), "the cancelled registration is still reachable")

	// The final response of the registration ends that, not the cancellation.
	key := oscore.ExchangeTrackerKey(token)
	current, ok := cc.oscoreExchangeForResponse(key)
	require.True(t, ok)
	require.NoError(t, cc.updateTCPOSCOREExchangeResponse(key, current, false, false))
	require.True(t, hasTCPOSCOREExchange(cc, token))
	require.Zero(t, tcpEDHOCMessage3Carriers(cc))
}

// TestTCPEDHOCCombinedRegistrationReleasedWhileWrittenHoldsRequestsBack: the
// observation of a combined registration can end while the registration is
// written; its exchange stays only for late responses. Requests it holds back must not go
// before it is written, as they could reach the server before message_3; its
// wait and carrier record end once the write does.
func TestTCPEDHOCCombinedRegistrationReleasedWhileWrittenHoldsRequestsBack(t *testing.T) {
	token := message.Token{2}
	transport := &tcpClientWriteHook{}
	cc, processor := newTCPEDHOCMessage3Conn(t, transport)
	var protectErr error
	transport.onWrite = func(n int) error {
		if n == 0 {
			cc.CancelObservationInstance(token, nil)
			_, _, _, protectErr = processor.ProtectRequestWithContext(message.Message{Code: codes.GET, Token: message.Token{3}})
		}
		return nil
	}
	_, err := writeTCPEDHOCTestRequest(context.Background(), t, cc, token, 0)
	require.NoError(t, err)
	var inFlight *oscore.EDHOCMessage3InFlightError
	require.ErrorAs(t, protectErr, &inFlight, "a request must not overtake the carrier being written")
	require.True(t, hasTCPOSCOREExchange(cc, token))
	require.Zero(t, tcpEDHOCMessage3Carriers(cc))
	require.False(t, processor.HasPendingEDHOCMessage3())
}

// TestTCPEDHOCCombinedObserveCancellationExpiredWhileWrittenHoldsRequestsBack:
// an Observe cancellation that carries EDHOC message_3 can expire while it is
// still written. Requests it holds back must not go before it is written.
func TestTCPEDHOCCombinedObserveCancellationExpiredWhileWrittenHoldsRequestsBack(t *testing.T) {
	token := message.Token{2}
	key := oscore.ExchangeTrackerKey(token)
	transport := &tcpClientWriteHook{}
	cc, processor := newTCPEDHOCMessage3Conn(t, transport)
	now := time.Now()
	cc.oscoreNow = func() time.Time { return now }
	// The registration was protected with a context that had no message_3
	// to send, so the cancellation carries it.
	cc.oscoreMu.Lock()
	cc.oscoreExchanges[key] = tcpOSCOREExchange{observe: true, expires: now.Add(time.Hour)}
	cc.oscoreMu.Unlock()
	var protectErr error
	transport.onWrite = func(n int) error {
		if n == 0 {
			now = now.Add(time.Hour)
			cc.oscoreMu.Lock()
			cc.expireTCPOSCOREExchangesLocked(now)
			cancelled := cc.oscoreExchanges[key].cancelContext == nil
			cc.oscoreMu.Unlock()
			require.True(t, cancelled, "the cancellation must have expired")
			_, _, _, protectErr = processor.ProtectRequestWithContext(message.Message{Code: codes.GET, Token: message.Token{3}})
		}
		return nil
	}
	_, err := writeTCPEDHOCTestRequest(context.Background(), t, cc, token, 1)
	require.NoError(t, err)
	require.NotEmpty(t, transport.writes)
	written := message.Message{Options: make(message.Options, 0, 16)}
	_, err = coder.DefaultCoder.Decode(transport.writes[0], &written)
	require.NoError(t, err)
	require.True(t, written.Options.HasOption(message.EDHOC), "the cancellation must carry message_3")
	var inFlight *oscore.EDHOCMessage3InFlightError
	require.ErrorAs(t, protectErr, &inFlight, "a request must not overtake the cancellation being written")
	require.Zero(t, tcpEDHOCMessage3Carriers(cc))
	require.False(t, processor.HasPendingEDHOCMessage3())
}

// TestTCPEDHOCCarrierReleasedWhileWrittenFailedWriteKeepsWait: a carrier
// released while it is written leaves its wait alone when the write fails, so
// that a request it holds back does not go before the failed write gives
// message_3 back (Unsent) and is protected without it.
func TestTCPEDHOCCarrierReleasedWhileWrittenFailedWriteKeepsWait(t *testing.T) {
	token := message.Token{2}
	key := oscore.ExchangeTrackerKey(token)
	cc, processor := newTCPEDHOCMessage3Conn(t, &tcpClientWriteRecorder{})
	_, _, exchange, err := processor.ProtectRequestWithContext(message.Message{Code: codes.GET, Token: token})
	require.NoError(t, err)
	require.True(t, exchange.CarriesEDHOCMessage3())
	cc.trackEDHOCMessage3Carrier(token, exchange)
	cc.oscoreMu.Lock()
	cc.startTCPOSCORECarrierWriteLocked(exchange)
	cc.releaseEDHOCMessage3CarriersLocked(key, exchange)
	cc.oscoreMu.Unlock()

	cc.endTCPOSCORECarrierWrite(token, exchange, false)
	_, heldContext, _, err := processor.ProtectRequestWithContext(message.Message{Code: codes.GET, Token: message.Token{3}})
	var inFlight *oscore.EDHOCMessage3InFlightError
	require.ErrorAs(t, err, &inFlight, "requests stay held back until the failed write gives message_3 back")
	require.Nil(t, heldContext)
	exchange.Unsent()
	cc.forgetEDHOCMessage3Carrier(token, exchange)
	next, _, _, err := processor.ProtectRequestWithContext(message.Message{Code: codes.GET, Token: message.Token{3}})
	require.NoError(t, err)
	require.True(t, next.Options.HasOption(message.EDHOC), "the next request carries the message_3 given back")
	require.Zero(t, tcpEDHOCMessage3Carriers(cc))
}

// tcpClientWriteDeadlineRefused records writes like tcpClientWriteRecorder,
// but refuses to set a write deadline, so a write with a cancellable ctx hands
// no byte to the connection and is certainly not sent.
type tcpClientWriteDeadlineRefused struct {
	tcpClientWriteRecorder
}

func (c *tcpClientWriteDeadlineRefused) SetWriteDeadline(time.Time) error {
	return errors.New("write deadline refused")
}

// TestTCPEDHOCCombinedRegistrationReleasedBeforeUnsentHoldsRequestsBack: the
// observation of a combined registration can end after its write failed
// unsent, before message_3 is given back. Requests it holds back must not go
// until then, or they are protected without message_3 and rejected.
func TestTCPEDHOCCombinedRegistrationReleasedBeforeUnsentHoldsRequestsBack(t *testing.T) {
	token := message.Token{2}
	cc, processor := newTCPEDHOCMessage3Conn(t, &tcpClientWriteDeadlineRefused{})
	var protectErr error
	cc.afterOSCORERequestWriteFailed = func() {
		cc.CancelObservationInstance(token, nil)
		_, _, _, protectErr = processor.ProtectRequestWithContext(message.Message{Code: codes.GET, Token: message.Token{3}})
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	_, err := writeTCPEDHOCTestRequest(ctx, t, cc, token, 0)
	var notSent *netClient.RequestNotSentError
	require.ErrorAs(t, err, &notSent)
	var inFlight *oscore.EDHOCMessage3InFlightError
	require.ErrorAs(t, protectErr, &inFlight, "a request must not go before message_3 is given back")
	require.False(t, hasTCPOSCOREExchange(cc, token))
	require.Zero(t, tcpEDHOCMessage3Carriers(cc))
	next, _, _, err := processor.ProtectRequestWithContext(message.Message{Code: codes.GET, Token: message.Token{3}})
	require.NoError(t, err)
	require.True(t, next.Options.HasOption(message.EDHOC), "the next request carries the message_3 given back")
}

// TestTCPEDHOCCombinedCarrierReleasedAfterRollbackHoldsRequestsBack: the
// failed write of a combined request stays marked also after its rollback,
// until Unsent gave message_3 back, so that a release that still reaches its
// exchange then does not let a request it holds back go without message_3.
func TestTCPEDHOCCombinedCarrierReleasedAfterRollbackHoldsRequestsBack(t *testing.T) {
	token := message.Token{2}
	key := oscore.ExchangeTrackerKey(token)
	cc, processor := newTCPEDHOCMessage3Conn(t, &tcpClientWriteDeadlineRefused{})
	var protectErr error
	cc.beforeOSCORERequestUnsent = func(exchange oscore.Exchange) {
		cc.oscoreMu.Lock()
		cc.releaseEDHOCMessage3CarriersLocked(key, exchange)
		cc.oscoreMu.Unlock()
		_, _, _, protectErr = processor.ProtectRequestWithContext(message.Message{Code: codes.GET, Token: message.Token{3}})
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	_, err := writeTCPEDHOCTestRequest(ctx, t, cc, token, -1)
	var notSent *netClient.RequestNotSentError
	require.ErrorAs(t, err, &notSent)
	var inFlight *oscore.EDHOCMessage3InFlightError
	require.ErrorAs(t, protectErr, &inFlight, "a request must not go before message_3 is given back")
	require.Zero(t, tcpEDHOCMessage3Carriers(cc))
	next, _, _, err := processor.ProtectRequestWithContext(message.Message{Code: codes.GET, Token: message.Token{3}})
	require.NoError(t, err)
	require.True(t, next.Options.HasOption(message.EDHOC), "the next request carries the message_3 given back")
}
