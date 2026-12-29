package client

import (
	"bytes"
	"context"
	"testing"
	"time"

	"github.com/plgd-dev/go-coap/v3/message"
	"github.com/plgd-dev/go-coap/v3/message/codes"
	"github.com/plgd-dev/go-coap/v3/message/pool"
	"github.com/plgd-dev/go-coap/v3/net/blockwise"
	netclient "github.com/plgd-dev/go-coap/v3/net/client"
	"github.com/plgd-dev/go-coap/v3/net/oscore"
	"github.com/stretchr/testify/require"
)

func newEDHOCMessage3Conn(t *testing.T) (*Conn, *oscore.Processor, *recordingSession) {
	t.Helper()
	return newEDHOCMessage3ConnWithConfig(t, func(cfg *Config) { cfg.BlockwiseEnable = false })
}

func newEDHOCMessage3ConnWithConfig(t *testing.T, configure func(cfg *Config), opts ...Option) (*Conn, *oscore.Processor, *recordingSession) {
	t.Helper()
	clientContext, err := oscore.NewContext(oscore.ContextConfig{
		UnsafeVolatileSenderSequence: true,
		AcceptReplayStateLoss:        true,
		MasterSecret:                 []byte("combined request not sent"),
		SenderID:                     []byte("client"),
		RecipientID:                  []byte("server"),
		EDHOCMessage3:                []byte{0x58, 0x01, 0x03},
	})
	require.NoError(t, err)
	processor, err := oscore.NewProcessor(oscore.ProcessorConfig{Contexts: []*oscore.Context{clientContext}})
	require.NoError(t, err)
	session := newRecordingSession()
	t.Cleanup(func() { _ = session.Close() })
	cfg := DefaultConfig
	cfg.Errors = func(error) {}
	cfg.OSCORE = processor
	configure(&cfg)
	cc := NewConnWithOpts(session, &cfg, opts...)
	t.Cleanup(func() { _ = cc.Close() })

	return cc, processor, session
}

// TestEDHOCCombinedRequestNotSentKeepsMessage3: a combined request whose
// write fails before the datagram left gives its EDHOC message_3 back, and
// the next request on the context carries it (RFC 9668 §3.2.1).
func TestEDHOCCombinedRequestNotSentKeepsMessage3(t *testing.T) {
	cc, processor, session := newEDHOCMessage3Conn(t)
	get := func(ctx context.Context, token message.Token) error {
		req := cc.AcquireMessage(ctx)
		defer cc.ReleaseMessage(req)
		req.SetType(message.Confirmable)
		req.SetCode(codes.GET)
		req.SetToken(token)
		require.NoError(t, req.SetPath("/a"))
		resp, err := cc.Do(req)
		if resp != nil {
			cc.ReleaseMessage(resp)
		}
		return err
	}

	failNextWrite(session, &netclient.RequestNotSentError{Err: context.Canceled})
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	var notSent *netclient.RequestNotSentError
	require.ErrorAs(t, get(ctx, message.Token{1}), &notSent)
	require.True(t, processor.HasPendingEDHOCMessage3(), "a request that was not sent must give message_3 back")

	ctx, cancel = context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	require.Error(t, get(ctx, message.Token{2}))
	require.False(t, processor.HasPendingEDHOCMessage3())
	session.mu.Lock()
	written := append([]*pool.Message(nil), session.written...)
	session.mu.Unlock()
	require.NotEmpty(t, written)
	require.True(t, written[0].HasOption(message.EDHOC), "the next request must carry message_3")
}

// TestQBlockAutoUsesBlock1WhilePendingEDHOCMessage3: in Auto mode a request
// with a body does not use Q-Block1 while a context still has its EDHOC
// message_3 to send, since a Q-Block1 request cannot carry it
// (oscore.ErrEDHOCMessage3QBlock1); Block1 is used instead.
func TestQBlockAutoUsesBlock1WhilePendingEDHOCMessage3(t *testing.T) {
	cc, processor, _ := newEDHOCMessage3Conn(t)
	cc.qBlockwiseMode = blockwise.QBlockwiseAuto
	cc.blockWise = blockwise.New(cc, time.Second, func(error) {}, nil)
	newRequest := func(code codes.Code, body bool) *pool.Message {
		req := cc.AcquireMessage(context.Background())
		t.Cleanup(func() { cc.ReleaseMessage(req) })
		req.SetCode(code)
		req.SetToken(message.Token{3})
		require.NoError(t, req.SetPath("/q"))
		if body {
			req.SetBody(bytes.NewReader([]byte("payload")))
		}
		return req
	}
	put := newRequest(codes.PUT, true)
	route, _ := qBlockOrigin(put.Options())
	cc.qProbeMu.Lock()
	cc.qProbeRoute = route
	cc.qProbeExpires = time.Now().Add(time.Hour)
	cc.qProbeSupported = true
	cc.qProbeMu.Unlock()

	require.True(t, processor.HasPendingEDHOCMessage3())
	useQ, err := cc.selectQBlock(put)
	require.NoError(t, err)
	require.False(t, useQ, "a request with a body must not use Q-Block1 while message_3 is pending")
	useQ, err = cc.selectQBlock(newRequest(codes.GET, false))
	require.NoError(t, err)
	require.True(t, useQ, "a request without a body may still use Q-Block2")

	// The request that takes message_3 may still give it back as not sent,
	// and a Q-Block1 request protected after that would fail.
	_, _, exchange, err := processor.ProtectRequestWithContext(message.Message{Code: codes.GET, Token: message.Token{4}})
	require.NoError(t, err)
	require.True(t, exchange.CarriesEDHOCMessage3())
	useQ, err = cc.selectQBlock(put)
	require.NoError(t, err)
	require.False(t, useQ, "a request with a body must not use Q-Block1 while message_3 may be given back")
	exchange.Abandoned()
	useQ, err = cc.selectQBlock(put)
	require.NoError(t, err)
	require.True(t, useQ, "once the request that took message_3 is abandoned, Q-Block1 is used again")
}

func edhocMessage3Carriers(cc *Conn) int {
	n := 0
	cc.edhocMessage3Carriers.Range(func(any, any) bool {
		n++
		return true
	})
	return n
}

// TestEDHOCCombinedWriteMessageCarrierReleasedWithExchange: a combined
// request written with WriteMessage has no Do to drop its EDHOC message_3
// carrier record, so the record goes with its exchange once a verified
// response ends the exchange. Otherwise it would keep the exchange and its
// context until the connection closes.
func TestEDHOCCombinedWriteMessageCarrierReleasedWithExchange(t *testing.T) {
	cc, _, _ := newEDHOCMessage3Conn(t)
	token := message.Token{2}
	req := cc.AcquireMessage(context.Background())
	defer cc.ReleaseMessage(req)
	req.SetType(message.Confirmable)
	req.SetCode(codes.GET)
	req.SetToken(token)
	require.NoError(t, req.SetPath("/a"))
	wire, finish, err := cc.protectRequestMessage(req)
	require.NoError(t, err)
	request, err := udpPoolMessageToOSCOREMessage(wire)
	require.NoError(t, err)
	finish(true)
	require.True(t, request.Options.HasOption(message.EDHOC))
	require.Equal(t, 1, edhocMessage3Carriers(cc))

	serverContext, err := oscore.NewContext(oscore.ContextConfig{
		UnsafeVolatileSenderSequence: true,
		AcceptReplayStateLoss:        true,
		MasterSecret:                 []byte("combined request not sent"),
		SenderID:                     []byte("server"),
		RecipientID:                  []byte("client"),
	})
	require.NoError(t, err)
	// Strip message_3 (a 3-byte CBOR byte string) to get the OSCORE request
	// the server processes (RFC 9668 §3.3.1).
	request.Options = request.Options.Remove(message.EDHOC)
	request.Payload = request.Payload[3:]
	_, serverExchange, err := serverContext.UnprotectRequest(request)
	require.NoError(t, err)
	protected, err := serverContext.ProtectResponse(message.Message{
		Code:  codes.Content,
		Token: token,
	}, serverExchange)
	require.NoError(t, err)
	response := pool.NewMessage(context.Background())
	response.SetMessage(protected)
	response.SetType(message.Acknowledgement)
	require.NoError(t, cc.unprotectIncomingResponse(response))
	cc.oscoreMu.Lock()
	_, exists := cc.oscoreExchanges[oscore.ExchangeTrackerKey(token)]
	cc.oscoreMu.Unlock()
	require.False(t, exists)
	require.Zero(t, edhocMessage3Carriers(cc), "the carrier record must go with its exchange")
}

// protectEDHOCTestRequest protects a GET with token and ctx as WriteMessage
// does, an Observe registration (0) or cancellation (1) when observe is not
// negative, and returns the OSCORE request on the wire and the function that
// records whether it was sent.
func protectEDHOCTestRequest(
	ctx context.Context, t *testing.T, cc *Conn, token message.Token, observe int,
) (message.Message, func(sent bool)) {
	t.Helper()
	req := cc.AcquireMessage(ctx)
	defer cc.ReleaseMessage(req)
	req.SetType(message.Confirmable)
	req.SetCode(codes.GET)
	req.SetToken(token)
	require.NoError(t, req.SetPath("/a"))
	if observe >= 0 {
		req.SetObserve(uint32(observe))
	}
	wire, finish, err := cc.protectRequestMessage(req)
	require.NoError(t, err)
	request, err := udpPoolMessageToOSCOREMessage(wire)
	require.NoError(t, err)
	return request, finish
}

// sendEDHOCTestRequest protects a GET with token as WriteMessage does,
// records it as sent and returns the OSCORE request on the wire.
func sendEDHOCTestRequest(t *testing.T, cc *Conn, token message.Token) message.Message {
	t.Helper()
	request, finish := protectEDHOCTestRequest(context.Background(), t, cc, token, -1)
	finish(true)
	return request
}

// sendAbandonedEDHOCCarrier sends a combined request with token whose ctx
// then ends: requests held back by it can go, while its carrier record and
// exchange stay.
func sendAbandonedEDHOCCarrier(t *testing.T, cc *Conn, processor *oscore.Processor, token message.Token) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	request, finish := protectEDHOCTestRequest(ctx, t, cc, token, -1)
	finish(true)
	require.True(t, request.Options.HasOption(message.EDHOC))
	cancel()
	require.Eventually(t, func() bool { return !processor.HasPendingEDHOCMessage3() }, time.Second, time.Millisecond)
	require.Equal(t, 1, edhocMessage3Carriers(cc))
}

// expireOSCOREExchangeRecords makes each record of the exchange with token
// expired, also those of requests it superseded.
func expireOSCOREExchangeRecords(cc *Conn, token message.Token, entry bool) {
	key := oscore.ExchangeTrackerKey(token)
	past := time.Now().Add(-time.Second)
	cc.oscoreMu.Lock()
	defer cc.oscoreMu.Unlock()
	current := cc.oscoreExchanges[key]
	records := current.record
	if !entry {
		// Leave the entry itself, the newest record, unexpired.
		records = records.previous
	}
	for record := records; record != nil; record = record.previous {
		record.exchange.expires = past
	}
	if entry {
		current.expires = past
		cc.oscoreExchanges[key] = current
	}
}

func unauthorizedEDHOCResponse(token message.Token) *pool.Message {
	response := pool.NewMessage(context.Background())
	response.SetMessage(message.Message{Code: codes.Unauthorized, Token: token})
	response.SetType(message.Acknowledgement)
	return response
}

func hasOSCOREExchange(cc *Conn, token message.Token) bool {
	cc.oscoreMu.Lock()
	defer cc.oscoreMu.Unlock()
	_, exists := cc.oscoreExchanges[oscore.ExchangeTrackerKey(token)]
	return exists
}

// TestEDHOCCombinedWriteMessageCarrierReleasedWhenSuperseded: an unprotected
// 4.01 answers a combined request written with WriteMessage, and its exchange
// stays for a late protected response. A protected request that then reuses
// the token supersedes that exchange without deleting it, so its EDHOC
// message_3 carrier record goes once the request is sent, rather than stay
// after the exchange is gone, where no expiry finds it.
func TestEDHOCCombinedWriteMessageCarrierReleasedWhenSuperseded(t *testing.T) {
	cc, _, _ := newEDHOCMessage3Conn(t)
	token := message.Token{2}
	request := sendEDHOCTestRequest(t, cc, token)
	require.True(t, request.Options.HasOption(message.EDHOC))
	require.Equal(t, 1, edhocMessage3Carriers(cc))

	unauthorized := pool.NewMessage(context.Background())
	unauthorized.SetMessage(message.Message{Code: codes.Unauthorized, Token: token})
	unauthorized.SetType(message.Acknowledgement)
	require.NoError(t, cc.unprotectIncomingResponse(unauthorized))
	require.True(t, hasOSCOREExchange(cc, token), "an answered exchange stays for a late protected response")

	request = sendEDHOCTestRequest(t, cc, token)
	require.False(t, request.Options.HasOption(message.EDHOC))
	require.Zero(t, edhocMessage3Carriers(cc), "the carrier record must go with its superseded exchange")

	serverContext, err := oscore.NewContext(oscore.ContextConfig{
		UnsafeVolatileSenderSequence: true,
		AcceptReplayStateLoss:        true,
		MasterSecret:                 []byte("combined request not sent"),
		SenderID:                     []byte("server"),
		RecipientID:                  []byte("client"),
	})
	require.NoError(t, err)
	_, serverExchange, err := serverContext.UnprotectRequest(request)
	require.NoError(t, err)
	protected, err := serverContext.ProtectResponse(message.Message{
		Code:  codes.Content,
		Token: token,
	}, serverExchange)
	require.NoError(t, err)
	response := pool.NewMessage(context.Background())
	response.SetMessage(protected)
	response.SetType(message.Acknowledgement)
	require.NoError(t, cc.unprotectIncomingResponse(response))
	require.False(t, hasOSCOREExchange(cc, token))
	require.Zero(t, edhocMessage3Carriers(cc))
}

// TestEDHOCCombinedWriteMessageCarrierReleasedOnExpiryLookup: a response
// that finds the exchange of a combined request written with WriteMessage
// expired removes it together with its EDHOC message_3 carrier record.
func TestEDHOCCombinedWriteMessageCarrierReleasedOnExpiryLookup(t *testing.T) {
	cc, _, _ := newEDHOCMessage3Conn(t)
	token := message.Token{2}
	key := oscore.ExchangeTrackerKey(token)
	require.True(t, sendEDHOCTestRequest(t, cc, token).Options.HasOption(message.EDHOC))
	require.Equal(t, 1, edhocMessage3Carriers(cc))
	cc.oscoreMu.Lock()
	exchange := cc.oscoreExchanges[key]
	exchange.expires = time.Now().Add(-time.Second)
	cc.oscoreExchanges[key] = exchange
	cc.oscoreMu.Unlock()

	response := pool.NewMessage(context.Background())
	response.SetMessage(message.Message{Code: codes.Unauthorized, Token: token})
	response.SetType(message.Acknowledgement)
	_ = cc.unprotectIncomingResponse(response)
	require.False(t, hasOSCOREExchange(cc, token))
	require.Zero(t, edhocMessage3Carriers(cc), "the carrier record must go with its expired exchange")
}

// TestEDHOCCombinedWriteMessageCarrierReleasedByPlaintextSupersede: a
// plaintext request that reuses the token of an answered combined request
// written with WriteMessage drops its exchange together with its EDHOC
// message_3 carrier record.
func TestEDHOCCombinedWriteMessageCarrierReleasedByPlaintextSupersede(t *testing.T) {
	cc, _, _ := newEDHOCMessage3Conn(t)
	token := message.Token{2}
	require.True(t, sendEDHOCTestRequest(t, cc, token).Options.HasOption(message.EDHOC))
	unauthorized := pool.NewMessage(context.Background())
	unauthorized.SetMessage(message.Message{Code: codes.Unauthorized, Token: token})
	unauthorized.SetType(message.Acknowledgement)
	require.NoError(t, cc.unprotectIncomingResponse(unauthorized))
	require.Equal(t, 1, edhocMessage3Carriers(cc))

	finish, err := cc.supersedeOSCOREExchanges(oscore.ExchangeTrackerKey(token), false)
	require.NoError(t, err)
	finish(true)
	require.False(t, hasOSCOREExchange(cc, token))
	require.Zero(t, edhocMessage3Carriers(cc), "the carrier record must go with its dropped exchange")
}

// TestEDHOCCombinedWriteMessageCarrierReleaseLetsHeldRequestGo: removing the
// exchange of an unanswered combined request written with WriteMessage also
// lets the requests it holds back go, not only drops its carrier record.
func TestEDHOCCombinedWriteMessageCarrierReleaseLetsHeldRequestGo(t *testing.T) {
	cc, processor, _ := newEDHOCMessage3Conn(t)
	token := message.Token{2}
	require.True(t, sendEDHOCTestRequest(t, cc, token).Options.HasOption(message.EDHOC))
	require.True(t, processor.HasPendingEDHOCMessage3(), "an unanswered carrier holds requests back")
	expireOSCOREExchangeRecords(cc, token, true)
	_ = cc.unprotectIncomingResponse(unauthorizedEDHOCResponse(token))
	require.False(t, hasOSCOREExchange(cc, token))
	require.Zero(t, edhocMessage3Carriers(cc))
	require.False(t, processor.HasPendingEDHOCMessage3(), "requests held back by the removed carrier must go")
}

// TestEDHOCCombinedWriteMessageCarrierKeptByObserveCancellation: an Observe
// cancellation keeps the registration it cancels, so the carrier record of a
// combined registration stays while the cancellation is sent.
func TestEDHOCCombinedWriteMessageCarrierKeptByObserveCancellation(t *testing.T) {
	cc, _, _ := newEDHOCMessage3Conn(t)
	token := message.Token{2}
	request, finish := protectEDHOCTestRequest(context.Background(), t, cc, token, 0)
	finish(true)
	require.True(t, request.Options.HasOption(message.EDHOC))
	require.NoError(t, cc.unprotectIncomingResponse(unauthorizedEDHOCResponse(token)))
	require.Equal(t, 1, edhocMessage3Carriers(cc))

	request, finish = protectEDHOCTestRequest(context.Background(), t, cc, token, 1)
	finish(true)
	require.False(t, request.Options.HasOption(message.EDHOC))
	require.True(t, hasOSCOREExchange(cc, token))
	require.Equal(t, 1, edhocMessage3Carriers(cc), "the cancelled registration is still reachable")
}

// TestEDHOCCombinedWriteMessageCarrierReleasedWithDroppedRecords: the record
// of a combined request written with WriteMessage that a later protected
// request with the token drops from its chain without a delete, as expired or
// once the later request fails unsent, goes with its carrier record.
func TestEDHOCCombinedWriteMessageCarrierReleasedWithDroppedRecords(t *testing.T) {
	token := message.Token{2}
	tests := []struct {
		name string
		run  func(t *testing.T, cc *Conn, processor *oscore.Processor)
	}{
		{
			name: "pruned when the next request is tracked",
			run: func(t *testing.T, cc *Conn, processor *oscore.Processor) {
				sendAbandonedEDHOCCarrier(t, cc, processor, token)
				expireOSCOREExchangeRecords(cc, token, true)
				_, finish := protectEDHOCTestRequest(context.Background(), t, cc, token, -1)
				require.Zero(t, edhocMessage3Carriers(cc))
				finish(true)
			},
		},
		{
			name: "skipped when the next request fails unsent",
			run: func(t *testing.T, cc *Conn, processor *oscore.Processor) {
				sendAbandonedEDHOCCarrier(t, cc, processor, token)
				_, finish := protectEDHOCTestRequest(context.Background(), t, cc, token, -1)
				expireOSCOREExchangeRecords(cc, token, false)
				require.Equal(t, 1, edhocMessage3Carriers(cc))
				finish(false)
				require.False(t, hasOSCOREExchange(cc, token))
				require.Zero(t, edhocMessage3Carriers(cc))
			},
		},
		{
			name: "superseded by a request whose entry is gone when it fails unsent",
			run: func(t *testing.T, cc *Conn, _ *oscore.Processor) {
				require.True(t, sendEDHOCTestRequest(t, cc, token).Options.HasOption(message.EDHOC))
				require.NoError(t, cc.unprotectIncomingResponse(unauthorizedEDHOCResponse(token)))
				_, finish := protectEDHOCTestRequest(context.Background(), t, cc, token, -1)
				// The entry of the later request expires and a lookup
				// removes it before it fails.
				cc.oscoreMu.Lock()
				key := oscore.ExchangeTrackerKey(token)
				current := cc.oscoreExchanges[key]
				current.expires = time.Now().Add(-time.Second)
				cc.oscoreExchanges[key] = current
				cc.oscoreMu.Unlock()
				_ = cc.unprotectIncomingResponse(unauthorizedEDHOCResponse(token))
				require.False(t, hasOSCOREExchange(cc, token))
				require.Equal(t, 1, edhocMessage3Carriers(cc))
				finish(false)
				require.Zero(t, edhocMessage3Carriers(cc))
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cc, processor, _ := newEDHOCMessage3Conn(t)
			tt.run(t, cc, processor)
		})
	}
}

// TestEDHOCCombinedObserveCancellationHoldsRequestsBackAfterFinalResponse: a
// final response without Observe that verifies for the registration leaves
// the Observe cancellation that carries EDHOC message_3 and is still being
// sent. That response does not show that the peer has the message_3 of the
// cancellation, so requests it holds back must not go before the cancellation
// is answered, or, if it is not sent, before message_3 is given back.
func TestEDHOCCombinedObserveCancellationHoldsRequestsBackAfterFinalResponse(t *testing.T) {
	token := message.Token{2}
	key := oscore.ExchangeTrackerKey(token)
	for _, sent := range []bool{true, false} {
		name := "sent"
		if !sent {
			name = "not sent"
		}
		t.Run(name, func(t *testing.T) {
			cc, processor, _ := newEDHOCMessage3Conn(t)
			// The registration was protected with a context that had no
			// message_3 to send, so the cancellation carries it.
			cc.oscoreMu.Lock()
			cc.oscoreExchanges[key] = udpOSCOREExchange{observe: true, expires: time.Now().Add(time.Hour)}
			cc.oscoreMu.Unlock()
			request, finish := protectEDHOCTestRequest(context.Background(), t, cc, token, 1)
			require.True(t, request.Options.HasOption(message.EDHOC), "the cancellation must carry message_3")

			// The final response of the registration, verified with its
			// exchange, arrives while the cancellation is sent.
			require.NoError(t, cc.updateOSCOREExchangeResponse(key, udpOSCOREExchange{}, false, false, nil))
			require.True(t, hasOSCOREExchange(cc, token), "the cancellation awaits its response")
			_, heldContext, _, err := processor.ProtectRequestWithContext(message.Message{Code: codes.GET, Token: message.Token{3}})
			var inFlight *oscore.EDHOCMessage3InFlightError
			require.ErrorAs(t, err, &inFlight, "a request must not overtake the cancellation being sent")
			require.Nil(t, heldContext)
			require.Equal(t, 1, edhocMessage3Carriers(cc))

			finish(sent)
			if sent {
				require.Equal(t, 1, edhocMessage3Carriers(cc))
				require.True(t, processor.HasPendingEDHOCMessage3(), "the cancellation is not answered yet")
				current, ok := cc.oscoreExchangeForResponse(key)
				require.True(t, ok)
				require.NoError(t, cc.updateOSCOREExchangeResponse(key, current, true, false, nil))
			}
			require.False(t, hasOSCOREExchange(cc, token))
			require.Zero(t, edhocMessage3Carriers(cc), "the carrier record must go once the cancellation finished")
			next, _, _, err := processor.ProtectRequestWithContext(message.Message{Code: codes.GET, Token: message.Token{3}})
			require.NoError(t, err)
			require.Equal(t, !sent, next.Options.HasOption(message.EDHOC),
				"only a cancellation that was not sent gives message_3 back")
		})
	}
}

// TestEDHOCCombinedCarrierReleasedWhileSentEndsWaitOnExpiry: the finish
// function of an outer block-wise Do runs only once the whole Do returns. A
// response that finds the exchange of such a combined request expired
// removes it while the Do still waits, which only marks the carrier as
// released. The periodic expiry walks oscoreExchanges, which no longer holds
// it, so it must still end the wait once the exchange would have expired, or
// requests held back by the carrier wait until the connection closes.
func TestEDHOCCombinedCarrierReleasedWhileSentEndsWaitOnExpiry(t *testing.T) {
	cc, processor, _ := newEDHOCMessage3Conn(t)
	token := message.Token{2}
	request, finish := protectEDHOCTestRequest(context.Background(), t, cc, token, -1)
	require.True(t, request.Options.HasOption(message.EDHOC))
	expireOSCOREExchangeRecords(cc, token, true)
	_ = cc.unprotectIncomingResponse(unauthorizedEDHOCResponse(token))
	require.False(t, hasOSCOREExchange(cc, token))
	// A periodic cleanup before the carrier's exchange would have expired
	// does not end its wait.
	cc.expireOSCORERequests(time.Now())
	_, heldContext, _, err := processor.ProtectRequestWithContext(message.Message{Code: codes.GET, Token: message.Token{3}})
	var inFlight *oscore.EDHOCMessage3InFlightError
	require.ErrorAs(t, err, &inFlight, "the carrier being sent still holds requests back")
	require.Nil(t, heldContext)

	cc.expireOSCORERequests(time.Now().Add(ExchangeLifetime + time.Hour))
	require.False(t, processor.HasPendingEDHOCMessage3(), "the expiry must end the wait of the released carrier")
	require.Zero(t, edhocMessage3Carriers(cc))
	next, _, _, err := processor.ProtectRequestWithContext(message.Message{Code: codes.GET, Token: message.Token{3}})
	require.NoError(t, err)
	require.False(t, next.Options.HasOption(message.EDHOC))

	finish(true)
	cc.oscoreMu.Lock()
	writing := len(cc.oscoreWritingCarriers)
	cc.oscoreMu.Unlock()
	require.Zero(t, writing, "finish removes the mark")
	require.Zero(t, edhocMessage3Carriers(cc))
}

// TestEDHOCCombinedCarrierReleasedBeforeUnsentHoldsRequestsBack: a carrier
// that was not sent stays marked until Unsent gave its message_3 back, so a
// release meanwhile does not let a request it holds back go without
// message_3.
func TestEDHOCCombinedCarrierReleasedBeforeUnsentHoldsRequestsBack(t *testing.T) {
	cc, processor, _ := newEDHOCMessage3Conn(t)
	token := message.Token{2}
	key := oscore.ExchangeTrackerKey(token)
	var protectErr error
	cc.beforeOSCORERequestUnsent = func(exchange oscore.Exchange) {
		cc.oscoreMu.Lock()
		cc.releaseEDHOCMessage3CarriersLocked(key, exchange)
		cc.oscoreMu.Unlock()
		_, _, _, protectErr = processor.ProtectRequestWithContext(message.Message{Code: codes.GET, Token: message.Token{3}})
	}
	request, finish := protectEDHOCTestRequest(context.Background(), t, cc, token, -1)
	require.True(t, request.Options.HasOption(message.EDHOC))
	finish(false)
	var inFlight *oscore.EDHOCMessage3InFlightError
	require.ErrorAs(t, protectErr, &inFlight, "a request must not go before message_3 is given back")
	require.Zero(t, edhocMessage3Carriers(cc))
	next, _, _, err := processor.ProtectRequestWithContext(message.Message{Code: codes.GET, Token: message.Token{3}})
	require.NoError(t, err)
	require.True(t, next.Options.HasOption(message.EDHOC), "the next request carries the message_3 given back")
}

// TestEDHOCCombinedOuterBlockwiseRetransmissionNotSentDropsMessage3: with
// OSCORE outer block-wise, a combined request whose first datagram was sent
// does not give its EDHOC message_3 back when its retransmissions are not
// sent, since the Responder may already hold the session.
func TestEDHOCCombinedOuterBlockwiseRetransmissionNotSentDropsMessage3(t *testing.T) {
	cc, processor, session := newEDHOCMessage3ConnWithConfig(t, func(cfg *Config) {
		cfg.BlockwiseEnable = true
		cfg.BlockwiseSZX = blockwise.SZX64
		cfg.OSCOREOuterBlockwise = true
	}, WithBlockWise(func(cc *Conn) *blockwise.BlockWise[*Conn] {
		return blockwise.New(cc, time.Minute, func(error) {}, cc.GetObservationRequest)
	}))
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	req := cc.AcquireMessage(ctx)
	defer cc.ReleaseMessage(req)
	req.SetType(message.Confirmable)
	req.SetCode(codes.POST)
	req.SetToken(message.Token{1})
	require.NoError(t, req.SetPath("/a"))
	req.SetBody(bytes.NewReader(make([]byte, 200)))
	written := make(chan error, 1)
	go func() { written <- cc.WriteMessage(req) }()
	require.Eventually(t, func() bool { return session.writtenCount() == 1 }, time.Second, time.Millisecond)
	first := session.lastWritten()
	require.True(t, first.Options().HasOption(message.OSCORE))
	require.True(t, first.Options().HasOption(message.Block1))
	waitFirstTransmissionEnded(t, cc, first.MessageID())

	refused := &netclient.RequestNotSentError{Err: context.Canceled}
	session.setWriteError(refused)
	now := time.Now()
	for range 100 {
		now = now.Add(time.Minute)
		cc.CheckExpirations(now)
	}
	select {
	case err := <-written:
		require.ErrorIs(t, err, refused)
	case <-time.After(time.Second):
		require.FailNow(t, "the write did not end")
	}
	require.False(t, processor.HasPendingEDHOCMessage3(), "message_3 was sent and must not be sent again")
}
