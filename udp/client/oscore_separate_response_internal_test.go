package client

import (
	"bytes"
	"context"
	"errors"
	"runtime"
	"testing"
	"time"

	"github.com/plgd-dev/go-coap/v3/internal/observationidentity"
	"github.com/plgd-dev/go-coap/v3/internal/protectedtokens"
	"github.com/plgd-dev/go-coap/v3/internal/requestnotsent"
	"github.com/plgd-dev/go-coap/v3/message"
	"github.com/plgd-dev/go-coap/v3/message/codes"
	"github.com/plgd-dev/go-coap/v3/message/pool"
	"github.com/plgd-dev/go-coap/v3/net/oscore"
	"github.com/plgd-dev/go-coap/v3/net/responsewriter"
	"github.com/plgd-dev/go-coap/v3/udp/coder"
	"github.com/stretchr/testify/require"
)

// The peer may reuse a token once it has the answer to the request that used
// it. Ending the answered request must keep the record of the later one, so
// that its separate response is still protected.
func TestEndPendingOSCOREResponseKeepsLaterRequest(t *testing.T) {
	securityContext, err := oscore.NewContext(oscore.ContextConfig{
		UnsafeVolatileSenderSequence: true,
		AcceptReplayStateLoss:        true,
		MasterSecret:                 []byte("separate response test"),
		SenderID:                     []byte("client"),
		RecipientID:                  []byte("server"),
	})
	require.NoError(t, err)
	processor, err := oscore.NewProcessor(oscore.ProcessorConfig{Contexts: []*oscore.Context{securityContext}})
	require.NoError(t, err)
	_, first, err := securityContext.ProtectRequest(message.Message{Code: codes.GET})
	require.NoError(t, err)
	_, second, err := securityContext.ProtectRequest(message.Message{Code: codes.GET})
	require.NoError(t, err)
	cc := &Conn{oscoreProcessor: processor}
	token := message.Token("t")
	state := func() protectedtokens.State {
		cc.oscoreMu.Lock()
		defer cc.oscoreMu.Unlock()
		s, _ := cc.protectedTokensLocked().Get(string(token), time.Now())
		return s
	}
	cc.oscoreMu.Lock()
	cc.protectedTokensLocked().SetPending(string(token), udpPendingOSCOREResponse{binding: udpOSCORERequestContext{context: securityContext, exchange: second}}, time.Now())
	cc.oscoreMu.Unlock()

	cc.endPendingOSCOREResponse(token, first, true)
	require.Equal(t, protectedtokens.Pending, state())
	cc.endPendingOSCOREResponse(token, second, true)
	require.Equal(t, protectedtokens.Answered, state())
}

// The peer may reuse the token of a request once it has the response, so the
// request must no longer wait for its answer when the response is written.
func TestOSCORERequestEndsBeforeItsResponseIsWritten(t *testing.T) {
	peer, cc, session := newOSCOREControlMessageTestConn(t)
	token := message.Token{0x5a}
	protected, _, err := peer.ProtectRequest(message.Message{
		Code: codes.GET, Type: message.Confirmable, MessageID: 0x5a5a, Token: token,
	})
	require.NoError(t, err)
	request := cc.AcquireMessage(context.Background())
	request.SetMessage(protected)
	datagram, err := request.MarshalWithEncoder(coder.DefaultCoder)
	require.NoError(t, err)
	require.False(t, cc.processIncomingOSCOREMessage(request, datagram))
	stateWhenWritten := make(chan protectedtokens.State, 1)
	session.mu.Lock()
	session.writeHook = func(msg *pool.Message) {
		if !bytes.Equal(msg.Token(), token) {
			return
		}
		cc.oscoreMu.Lock()
		state, _ := cc.protectedTokensLocked().Get(string(token), time.Now())
		cc.oscoreMu.Unlock()
		select {
		case stateWhenWritten <- state:
		default:
		}
	}
	session.mu.Unlock()
	cc.ProcessReceivedMessageWithHandler(request, func(w *responsewriter.ResponseWriter[*Conn], _ *pool.Message) {
		if errS := w.SetResponse(codes.Content, message.TextPlain, bytes.NewReader([]byte("state"))); errS != nil {
			t.Errorf("set response: %v", errS)
		}
	})
	select {
	case state := <-stateWhenWritten:
		require.Equal(t, protectedtokens.Answered, state)
	case <-time.After(5 * time.Second):
		require.FailNow(t, "the response was not written")
	}
}

// A response written for a plaintext request whose record is gone, because
// the request was answered meanwhile, is sent as it is with PlaintextAllowed;
// it is refused only when a protected request took the token.
func TestOSCOREPlaintextResponseRefusedOnlyForProtectedRequest(t *testing.T) {
	securityContext, err := oscore.NewContext(oscore.ContextConfig{
		UnsafeVolatileSenderSequence: true,
		AcceptReplayStateLoss:        true,
		MasterSecret:                 []byte("separate response test"),
		SenderID:                     []byte("client"),
		RecipientID:                  []byte("server"),
	})
	require.NoError(t, err)
	processor, err := oscore.NewProcessor(oscore.ProcessorConfig{
		Contexts:        []*oscore.Context{securityContext},
		PlaintextPolicy: oscore.PlaintextAllowed,
	})
	require.NoError(t, err)
	_, exchange, err := securityContext.ProtectRequest(message.Message{Code: codes.GET})
	require.NoError(t, err)
	binding := udpOSCORERequestContext{context: securityContext, exchange: exchange}
	for _, test := range []struct {
		name    string
		set     func(cc *Conn, key string)
		refused bool
	}{
		{name: "still waiting", set: func(cc *Conn, key string) {
			cc.protectedTokensLocked().SetPlaintextPending(key, time.Now())
		}},
		{name: "answered meanwhile", set: func(*Conn, string) {}},
		{name: "protected request came", refused: true, set: func(cc *Conn, key string) {
			cc.protectedTokensLocked().SetAnswered(key, udpPendingOSCOREResponse{}, time.Now())
		}},
		{name: "protected request waits", refused: true, set: func(cc *Conn, key string) {
			cc.protectedTokensLocked().SetPending(key, udpPendingOSCOREResponse{binding: binding}, time.Now())
		}},
		{name: "protected observation", refused: true, set: func(cc *Conn, key string) {
			cc.oscoreObservations = map[string]udpOSCORERequestContext{key: binding}
		}},
	} {
		t.Run(test.name, func(t *testing.T) {
			cc := &Conn{oscoreProcessor: processor}
			key := "t"
			cc.oscoreMu.Lock()
			test.set(cc, key)
			cc.oscoreMu.Unlock()
			resp := pool.NewMessage(context.Background())
			resp.SetCode(codes.Content)
			resp.SetToken(message.Token(key))
			_, err := cc.protectSeparateResponse(resp, key, protectedtokens.PlaintextPending, udpPendingOSCOREResponse{})
			if test.refused {
				require.ErrorIs(t, err, oscore.ErrOSCORERequired)
				return
			}
			require.NoError(t, err)
			cc.oscoreMu.Lock()
			state, _ := cc.protectedTokensLocked().Get(key, time.Now())
			cc.oscoreMu.Unlock()
			require.Equal(t, protectedtokens.Unknown, state)
		})
	}
}

// A separate response is committed only if the token still belongs to the
// request it was protected for: the request may have been answered meanwhile
// and the peer may have reused the token for another request.
func TestOSCORESeparateResponseKeepsLaterRequestWithToken(t *testing.T) {
	const secret = "separate response ownership test"
	peer, err := oscore.NewContext(oscore.ContextConfig{
		UnsafeVolatileSenderSequence: true,
		AcceptReplayStateLoss:        true,
		MasterSecret:                 []byte(secret),
		SenderID:                     []byte("client"),
		RecipientID:                  []byte("server"),
	})
	require.NoError(t, err)
	server, err := oscore.NewContext(oscore.ContextConfig{
		UnsafeVolatileSenderSequence: true,
		AcceptReplayStateLoss:        true,
		MasterSecret:                 []byte(secret),
		SenderID:                     []byte("server"),
		RecipientID:                  []byte("client"),
	})
	require.NoError(t, err)
	processor, err := oscore.NewProcessor(oscore.ProcessorConfig{Contexts: []*oscore.Context{server}})
	require.NoError(t, err)
	observeResource := message.Options{{ID: message.URIPath, Value: []byte("observe")}}
	// exchangeOf returns the exchange of a request with the Observe value
	// observe, or with no Observe option if observe is negative.
	exchangeOf := func(observe int) oscore.Exchange {
		request := message.Message{Code: codes.GET, Token: message.Token("t"), Options: observeResource}
		if observe >= 0 {
			request.Options, _, err = request.Options.SetObserve(make([]byte, 4), uint32(observe))
			require.NoError(t, err)
		}
		protected, _, errP := peer.ProtectRequest(request)
		require.NoError(t, errP)
		_, exchange, errU := server.UnprotectRequest(protected)
		require.NoError(t, errU)
		return exchange
	}
	pendingOf := func(observe int) udpPendingOSCOREResponse {
		return udpPendingOSCOREResponse{
			binding:    udpOSCORERequestContext{context: server, exchange: exchangeOf(observe), options: observationidentity.NewRequestOptions(observeResource)},
			observe:    uint32(max(observe, 0)),
			hasObserve: observe >= 0,
		}
	}
	key := "t"
	for _, test := range []struct {
		name         string
		observe      int
		notification bool
		set          func(cc *Conn, first, second udpPendingOSCOREResponse)
		refused      bool
		want         protectedtokens.State
		observed     bool
		keepsFirst   bool
	}{
		{name: "still waiting", observe: -1, want: protectedtokens.Answered, set: func(cc *Conn, first, _ udpPendingOSCOREResponse) {
			cc.protectedTokensLocked().SetPending(key, first, time.Now())
		}},
		{name: "token reused", observe: -1, refused: true, want: protectedtokens.Pending, set: func(cc *Conn, _, second udpPendingOSCOREResponse) {
			cc.protectedTokensLocked().SetPending(key, second, time.Now())
		}},
		// The handler's own answer could not be protected, as the exchange
		// allows one response: this one is the only answer.
		{name: "answered", observe: -1, want: protectedtokens.Answered, set: func(cc *Conn, _, _ udpPendingOSCOREResponse) {
			cc.protectedTokensLocked().SetAnswered(key, udpPendingOSCOREResponse{}, time.Now())
		}},
		{name: "plaintext request came", observe: -1, want: protectedtokens.PlaintextPending, set: func(cc *Conn, _, _ udpPendingOSCOREResponse) {
			cc.protectedTokensLocked().SetPlaintextPending(key, time.Now())
		}},
		{name: "plaintext request came during registration", observe: 0, refused: true, want: protectedtokens.PlaintextPending, set: func(cc *Conn, _, _ udpPendingOSCOREResponse) {
			cc.protectedTokensLocked().SetPlaintextPending(key, time.Now())
		}},
		{name: "registration ended", observe: 0, refused: true, want: protectedtokens.Ended, set: func(cc *Conn, _, _ udpPendingOSCOREResponse) {
			cc.protectedTokensLocked().SetEnded(key, udpPendingOSCOREResponse{}, time.Now())
		}},
		{name: "became its observation", observe: 0, notification: true, want: protectedtokens.Unknown, observed: true, set: func(cc *Conn, first, _ udpPendingOSCOREResponse) {
			cc.oscoreObservations = map[string]udpOSCORERequestContext{key: first.binding}
		}},
		{name: "became its observation, final response", observe: 0, want: protectedtokens.Ended, set: func(cc *Conn, first, _ udpPendingOSCOREResponse) {
			cc.oscoreObservations = map[string]udpOSCORERequestContext{key: first.binding}
		}},
		// The handler's own answer to the deregistration could not be
		// protected: this one ends the observation.
		{name: "deregistration answered twice, record ended", observe: 1, want: protectedtokens.Ended, set: func(cc *Conn, _, second udpPendingOSCOREResponse) {
			cc.protectedTokensLocked().SetEnded(key, udpPendingOSCOREResponse{}, time.Now())
			cc.oscoreObservations = map[string]udpOSCORERequestContext{key: second.binding}
		}},
		// The observation was ended, by the server or by its final
		// notification, while its deregistration waits for its answer.
		{name: "notification after its observation ended", observe: 1, notification: true, refused: true, want: protectedtokens.Pending, keepsFirst: true, set: func(cc *Conn, first, _ udpPendingOSCOREResponse) {
			cc.protectedTokensLocked().SetPending(key, first, time.Now())
		}},
		{name: "deregistration answered twice, record removed", observe: 1, want: protectedtokens.Ended, set: func(cc *Conn, _, second udpPendingOSCOREResponse) {
			cc.oscoreObservations = map[string]udpOSCORERequestContext{key: second.binding}
		}},
	} {
		t.Run(test.name, func(t *testing.T) {
			first := pendingOf(test.observe)
			first.binding.arrival = 2
			second := pendingOf(-1)
			second.binding.arrival = 3
			if test.observe == 1 {
				// The observation the deregistration ends.
				second = pendingOf(0)
				second.binding.arrival = 1
			}
			cc := &Conn{oscoreProcessor: processor}
			cc.oscoreMu.Lock()
			test.set(cc, first, second)
			cc.oscoreMu.Unlock()
			resp := pool.NewMessage(context.Background())
			resp.SetCode(codes.Content)
			resp.SetToken(message.Token(key))
			if test.notification {
				resp.SetObserve(3)
			}
			_, err := cc.protectSeparateResponse(resp, key, protectedtokens.Pending, first)
			if test.refused {
				require.ErrorIs(t, err, oscore.ErrOSCORERequired)
				require.False(t, resp.HasOption(message.OSCORE), "a refused response is left unprotected")
			} else {
				require.NoError(t, err)
				require.True(t, resp.HasOption(message.OSCORE), "a response that is sent is protected")
			}
			cc.oscoreMu.Lock()
			state, current := cc.protectedTokensLocked().Get(key, time.Now())
			_, observed := cc.oscoreObservations[key]
			cc.oscoreMu.Unlock()
			require.Equal(t, test.want, state)
			require.Equal(t, test.observed, observed)
			if state == protectedtokens.Pending {
				kept := second
				if test.keepsFirst {
					kept = first
				}
				require.Equal(t, kept.binding.exchange, current.binding.exchange)
			}
		})
	}
}

// The final notification of an observation ends it only while the token
// still belongs to it: a request that came with the token meanwhile keeps its
// record, and an observation that replaced it stays.
func TestOSCOREFinalNotificationKeepsLaterRequestWithToken(t *testing.T) {
	securityContext, err := oscore.NewContext(oscore.ContextConfig{
		UnsafeVolatileSenderSequence: true,
		AcceptReplayStateLoss:        true,
		MasterSecret:                 []byte("final notification test"),
		SenderID:                     []byte("client"),
		RecipientID:                  []byte("server"),
	})
	require.NoError(t, err)
	processor, err := oscore.NewProcessor(oscore.ProcessorConfig{Contexts: []*oscore.Context{securityContext}})
	require.NoError(t, err)
	bindingOf := func() udpOSCORERequestContext {
		_, exchange, errP := securityContext.ProtectRequest(message.Message{Code: codes.GET})
		require.NoError(t, errP)
		return udpOSCORERequestContext{context: securityContext, exchange: exchange}
	}
	key := "t"
	for _, test := range []struct {
		name     string
		set      func(cc *Conn, ended, later udpOSCORERequestContext)
		want     protectedtokens.State
		observed bool
	}{
		{name: "still its token", want: protectedtokens.Ended, set: func(cc *Conn, ended, _ udpOSCORERequestContext) {
			cc.oscoreObservations[key] = ended
		}},
		{name: "request came meanwhile", want: protectedtokens.Pending, set: func(cc *Conn, ended, later udpOSCORERequestContext) {
			cc.oscoreObservations[key] = ended
			cc.protectedTokensLocked().SetPending(key, udpPendingOSCOREResponse{binding: later}, time.Now())
		}},
		{name: "replaced by another observation", want: protectedtokens.Unknown, observed: true, set: func(cc *Conn, _, later udpOSCORERequestContext) {
			cc.oscoreObservations[key] = later
		}},
	} {
		t.Run(test.name, func(t *testing.T) {
			ended, later := bindingOf(), bindingOf()
			cc := &Conn{oscoreProcessor: processor, oscoreObservations: map[string]udpOSCORERequestContext{}}
			cc.oscoreMu.Lock()
			defer cc.oscoreMu.Unlock()
			test.set(cc, ended, later)
			cc.endObservationLocked(key, ended, ended.arrival)
			state, _ := cc.protectedTokensLocked().Get(key, time.Now())
			require.Equal(t, test.want, state)
			_, observed := cc.oscoreObservations[key]
			require.Equal(t, test.observed, observed)
		})
	}
}

// A separate response that is certainly not sent leaves its request waiting
// for its answer, so that the response can be sent again; one that may have
// reached the peer answers the request.
func TestOSCORESeparateResponseNotSentKeepsRequestPending(t *testing.T) {
	const messageID = 0x2468
	for _, test := range []struct {
		name string
		// fail makes the write of the response fail, and returns the
		// function that lets the next write succeed.
		fail    func(cc *Conn, session *recordingSession) func()
		notSent bool
		// nonConfirmable makes the first response non-confirmable.
		nonConfirmable bool
	}{
		{name: "not registered for its acknowledgement", notSent: true, fail: func(cc *Conn, _ *recordingSession) func() {
			cc.midHandlerContainer.Store(messageID, &midElement{})
			return func() { cc.midHandlerContainer.Delete(messageID) }
		}},
		{name: "write not sent", notSent: true, fail: func(_ *Conn, session *recordingSession) func() {
			session.setWriteError(&requestnotsent.Error{Err: context.Canceled})
			return func() { session.setWriteError(nil) }
		}},
		{name: "non-confirmable write not sent", notSent: true, nonConfirmable: true, fail: func(_ *Conn, session *recordingSession) func() {
			session.setWriteError(&requestnotsent.Error{Err: context.Canceled})
			return func() { session.setWriteError(nil) }
		}},
		{name: "write failed", fail: func(_ *Conn, session *recordingSession) func() {
			session.setWriteError(errors.New("write failed"))
			return func() { session.setWriteError(nil) }
		}},
		{name: "non-confirmable write failed", nonConfirmable: true, fail: func(_ *Conn, session *recordingSession) func() {
			session.setWriteError(errors.New("write failed"))
			return func() { session.setWriteError(nil) }
		}},
	} {
		t.Run(test.name, func(t *testing.T) {
			peer, cc, session := newOSCOREControlMessageTestConn(t)
			token := message.Token{0x24}
			protected, _, err := peer.ProtectRequest(message.Message{
				Code: codes.GET, Type: message.NonConfirmable, MessageID: 0x2424, Token: token,
			})
			require.NoError(t, err)
			request := cc.AcquireMessage(context.Background())
			request.SetMessage(protected)
			datagram, err := request.MarshalWithEncoder(coder.DefaultCoder)
			require.NoError(t, err)
			require.False(t, cc.processIncomingOSCOREMessage(request, datagram))
			// The handler leaves the answer to a separate response.
			cc.ProcessReceivedMessageWithHandler(request, func(*responsewriter.ResponseWriter[*Conn], *pool.Message) {})
			state := func() protectedtokens.State {
				cc.oscoreMu.Lock()
				defer cc.oscoreMu.Unlock()
				s, _ := cc.protectedTokensLocked().Get(string(token), time.Now())
				return s
			}
			require.Equal(t, protectedtokens.Pending, state())
			// A confirmable response first, so that it is registered for its
			// acknowledgement; it is sent again non-confirmable, so that the
			// write does not wait for an ACK that never comes.
			typ := message.Confirmable
			if test.nonConfirmable {
				typ = message.NonConfirmable
			}
			writeResponse := func() error {
				resp := cc.AcquireMessage(context.Background())
				defer cc.ReleaseMessage(resp)
				resp.SetCode(codes.Content)
				resp.SetToken(token)
				resp.SetType(typ)
				resp.SetMessageID(messageID)
				resp.SetBody(bytes.NewReader([]byte("separate")))
				return cc.WriteMessage(resp)
			}
			restore := test.fail(cc, session)
			err = writeResponse()
			require.Error(t, err)
			restore()
			typ = message.NonConfirmable
			if !test.notSent {
				require.Equal(t, protectedtokens.Answered, state())
				require.ErrorIs(t, writeResponse(), oscore.ErrOSCORERequired)
				return
			}
			var notSent *requestnotsent.Error
			require.ErrorAs(t, err, &notSent)
			require.Equal(t, protectedtokens.Pending, state())
			require.NoError(t, writeResponse())
			require.Equal(t, protectedtokens.Answered, state())
			session.mu.Lock()
			defer session.mu.Unlock()
			require.NotEmpty(t, session.written)
			require.True(t, session.written[len(session.written)-1].HasOption(message.OSCORE))
		})
	}
}

// newNotSentTestContexts returns the security contexts of a peer and of the
// server it talks to, and the processor of the server.
func newNotSentTestContexts(t *testing.T) (*oscore.Context, *oscore.Context, *oscore.Processor) {
	t.Helper()
	const secret = "separate response not sent test"
	peer, err := oscore.NewContext(oscore.ContextConfig{
		UnsafeVolatileSenderSequence: true,
		AcceptReplayStateLoss:        true,
		MasterSecret:                 []byte(secret),
		SenderID:                     []byte("client"),
		RecipientID:                  []byte("server"),
	})
	require.NoError(t, err)
	server, err := oscore.NewContext(oscore.ContextConfig{
		UnsafeVolatileSenderSequence: true,
		AcceptReplayStateLoss:        true,
		MasterSecret:                 []byte(secret),
		SenderID:                     []byte("server"),
		RecipientID:                  []byte("client"),
	})
	require.NoError(t, err)
	processor, err := oscore.NewProcessor(oscore.ProcessorConfig{Contexts: []*oscore.Context{server}})
	require.NoError(t, err)
	return peer, server, processor
}

// notSentTestPendingOf returns the record of a protected request with token
// "t" and the Observe value observe, or with no Observe option if observe is
// negative.
func notSentTestPendingOf(t *testing.T, peer, server *oscore.Context, observe int) udpPendingOSCOREResponse {
	t.Helper()
	pending, _ := notSentTestExchangeOf(t, peer, server, observe)
	return pending
}

// notSentTestExchangeOf is notSentTestPendingOf that also returns the exchange
// with which peer unprotects the response.
func notSentTestExchangeOf(t *testing.T, peer, server *oscore.Context, observe int) (udpPendingOSCOREResponse, oscore.Exchange) {
	t.Helper()
	observeResource := message.Options{{ID: message.URIPath, Value: []byte("observe")}}
	request := message.Message{Code: codes.GET, Token: message.Token("t"), Options: observeResource}
	if observe >= 0 {
		var err error
		request.Options, _, err = request.Options.SetObserve(make([]byte, 4), uint32(observe))
		require.NoError(t, err)
	}
	protected, clientExchange, err := peer.ProtectRequest(request)
	require.NoError(t, err)
	_, exchange, err := server.UnprotectRequest(protected)
	require.NoError(t, err)
	return udpPendingOSCOREResponse{
		binding:    udpOSCORERequestContext{context: server, exchange: exchange, code: codes.GET, options: observationidentity.NewRequestOptions(observeResource)},
		observe:    uint32(max(observe, 0)),
		hasObserve: observe >= 0,
	}, clientExchange
}

func newNotSentTestResponse(observe int) *pool.Message {
	resp := pool.NewMessage(context.Background())
	resp.SetCode(codes.Content)
	resp.SetToken(message.Token("t"))
	if observe >= 0 {
		resp.SetObserve(uint32(observe))
	}
	resp.SetBody(bytes.NewReader([]byte("representation")))
	return resp
}

// The answer of a request that was not sent is undone only while the token
// is as the answer left it, and something still protects a later response
// with it: a later request with the token, an observation registered
// meanwhile, or a notification protected for the observation that the answer
// registered, stays, and the answer of a request whose record has gone stays.
func TestOSCORESeparateResponseNotSentRestoresOnlyItsOwnAnswer(t *testing.T) {
	peer, server, processor := newNotSentTestContexts(t)
	const key = "t"
	// recordLifetime is short, for the record of a request to expire while
	// its response is written.
	const recordLifetime = 2 * time.Second
	for _, test := range []struct {
		name         string
		observe      int
		notification bool
		// noRecord leaves no record of the request: it has expired or was
		// pushed out before its response was protected.
		noRecord bool
		// recordAge is the age of the record of the request when its
		// response is protected.
		recordAge time.Duration
		// meanwhile changes the token after the answer and before it is
		// known to be not sent.
		meanwhile func(t *testing.T, cc *Conn, other udpPendingOSCOREResponse)
		want      protectedtokens.State
		// observed tells whether an observation is recorded after the
		// response is known to be not sent: other's if otherObserved, else
		// that of the request.
		observed      bool
		otherObserved bool
	}{
		{name: "answer", observe: -1, want: protectedtokens.Pending},
		{name: "registration", observe: 0, notification: true, want: protectedtokens.Pending},
		{name: "deregistration", observe: 1, want: protectedtokens.Pending, observed: true, otherObserved: true},
		{name: "token reused meanwhile", observe: -1, want: protectedtokens.Answered, meanwhile: func(_ *testing.T, cc *Conn, other udpPendingOSCOREResponse) {
			cc.oscoreMu.Lock()
			defer cc.oscoreMu.Unlock()
			cc.protectedTokensLocked().SetPending(key, other, time.Now())
			cc.protectedTokensLocked().SetAnswered(key, udpPendingOSCOREResponse{}, time.Now())
		}},
		{name: "registered again meanwhile", observe: -1, want: protectedtokens.Answered, observed: true, otherObserved: true, meanwhile: func(_ *testing.T, cc *Conn, other udpPendingOSCOREResponse) {
			cc.oscoreMu.Lock()
			defer cc.oscoreMu.Unlock()
			cc.oscoreObservations[key] = other.binding
		}},
		{name: "observation replaced meanwhile", observe: 0, notification: true, want: protectedtokens.Unknown, observed: true, otherObserved: true, meanwhile: func(_ *testing.T, cc *Conn, other udpPendingOSCOREResponse) {
			cc.oscoreMu.Lock()
			defer cc.oscoreMu.Unlock()
			cc.oscoreObservations[key] = other.binding
		}},
		{name: "notification protected meanwhile", observe: 0, notification: true, want: protectedtokens.Unknown, observed: true, meanwhile: func(t *testing.T, cc *Conn, _ udpPendingOSCOREResponse) {
			notification := newNotSentTestResponse(3)
			_, err := cc.protectObservationResponse(notification)
			require.NoError(t, err)
			require.True(t, notification.HasOption(message.OSCORE))
		}},
		{name: "record of the request expired meanwhile", observe: -1, recordAge: recordLifetime - 300*time.Millisecond, want: protectedtokens.Answered, meanwhile: func(*testing.T, *Conn, udpPendingOSCOREResponse) {
			time.Sleep(500 * time.Millisecond)
		}},
		{name: "no record of the request", observe: -1, noRecord: true, want: protectedtokens.Answered},
	} {
		t.Run(test.name, func(t *testing.T) {
			pending := notSentTestPendingOf(t, peer, server, test.observe)
			other := notSentTestPendingOf(t, peer, server, 0)
			cc := &Conn{oscoreProcessor: processor, oscoreObservations: map[string]udpOSCORERequestContext{}}
			cc.oscoreMu.Lock()
			cc.oscoreProtectedTokens = protectedtokens.New[udpPendingOSCOREResponse](MaxOSCOREProtectedTokens, recordLifetime)
			if !test.noRecord {
				cc.protectedTokensLocked().SetPending(key, pending, time.Now().Add(-test.recordAge))
			}
			if test.observe == 1 {
				// The observation that the deregistration ends.
				cc.oscoreObservations[key] = other.binding
			}
			cc.oscoreMu.Unlock()
			observe := -1
			if test.notification {
				observe = 2
			}
			notSent, err := cc.protectSeparateResponse(newNotSentTestResponse(observe), key, protectedtokens.Pending, pending)
			require.NoError(t, err)
			require.NotNil(t, notSent)
			if test.meanwhile != nil {
				test.meanwhile(t, cc, other)
			}
			notSent()
			cc.oscoreMu.Lock()
			defer cc.oscoreMu.Unlock()
			state, current := cc.protectedTokensLocked().Get(key, time.Now())
			require.Equal(t, test.want, state)
			if state == protectedtokens.Pending {
				require.Equal(t, pending.binding.exchange, current.binding.exchange)
			}
			observation, observed := cc.oscoreObservations[key]
			require.Equal(t, test.observed, observed)
			if observed {
				want := pending.binding.exchange
				if test.otherObserved {
					want = other.binding.exchange
				}
				require.Equal(t, want, observation.exchange)
			}
		})
	}
}

// A final notification that is certainly not sent leaves its observation
// going on, so that it can be sent again, unless the token changed meanwhile.
func TestOSCOREFinalNotificationNotSentKeepsObservation(t *testing.T) {
	peer, server, processor := newNotSentTestContexts(t)
	const key = "t"
	for _, test := range []struct {
		name string
		// meanwhile changes the token after the final notification is
		// protected and before it is known to be not sent.
		meanwhile func(cc *Conn, other udpPendingOSCOREResponse)
		observed  bool
		want      protectedtokens.State
	}{
		{name: "not sent", observed: true, want: protectedtokens.Unknown},
		{name: "registered again meanwhile", observed: true, want: protectedtokens.Unknown, meanwhile: func(cc *Conn, other udpPendingOSCOREResponse) {
			cc.protectedTokensLocked().Remove(key)
			cc.oscoreObservations[key] = other.binding
		}},
		{name: "request came meanwhile", want: protectedtokens.Pending, meanwhile: func(cc *Conn, other udpPendingOSCOREResponse) {
			cc.protectedTokensLocked().SetPending(key, other, time.Now())
		}},
	} {
		t.Run(test.name, func(t *testing.T) {
			registration := notSentTestPendingOf(t, peer, server, 0)
			other := notSentTestPendingOf(t, peer, server, 0)
			cc := &Conn{oscoreProcessor: processor, oscoreObservations: map[string]udpOSCORERequestContext{key: registration.binding}}
			final := newNotSentTestResponse(-1)
			notSent, err := cc.protectObservationResponse(final)
			require.NoError(t, err)
			require.True(t, final.HasOption(message.OSCORE))
			cc.oscoreMu.Lock()
			_, observed := cc.oscoreObservations[key]
			require.False(t, observed, "the final notification ends the observation")
			if test.meanwhile != nil {
				test.meanwhile(cc, other)
			}
			cc.oscoreMu.Unlock()
			notSent()
			cc.oscoreMu.Lock()
			state, _ := cc.protectedTokensLocked().Get(key, time.Now())
			observation, observed := cc.oscoreObservations[key]
			cc.oscoreMu.Unlock()
			require.Equal(t, test.want, state)
			require.Equal(t, test.observed, observed)
			if test.meanwhile != nil {
				if observed {
					require.Equal(t, other.binding.exchange, observation.exchange)
				}
				return
			}
			require.Equal(t, registration.binding.exchange, observation.exchange)
			// It is sent again, and ends the observation.
			_, err = cc.protectObservationResponse(newNotSentTestResponse(-1))
			require.NoError(t, err)
			cc.oscoreMu.Lock()
			defer cc.oscoreMu.Unlock()
			state, _ = cc.protectedTokensLocked().Get(key, time.Now())
			require.Equal(t, protectedtokens.Ended, state)
		})
	}
}

// A notification protected while the response that registered its
// observation is found not sent is either refused, or keeps that response
// answered: the peer never becomes an observer while the registration waits
// for its answer again.
func TestOSCORENotificationRacingRegistrationNotSent(t *testing.T) {
	peer, server, processor := newNotSentTestContexts(t)
	const key = "t"
	for i := range 400 {
		registration := notSentTestPendingOf(t, peer, server, 0)
		cc := &Conn{oscoreProcessor: processor, oscoreObservations: map[string]udpOSCORERequestContext{}}
		cc.oscoreMu.Lock()
		cc.protectedTokensLocked().SetPending(key, registration, time.Now())
		cc.oscoreMu.Unlock()
		notSent, err := cc.protectSeparateResponse(newNotSentTestResponse(2), key, protectedtokens.Pending, registration)
		require.NoError(t, err)
		done := make(chan error, 1)
		started := make(chan struct{})
		go func() {
			close(started)
			_, errN := cc.protectObservationResponse(newNotSentTestResponse(3))
			done <- errN
		}()
		<-started
		// The answer is found not sent at a different moment of the
		// protection of the notification in each round.
		for deadline := time.Now().Add(time.Duration(i%80) * time.Microsecond); time.Now().Before(deadline); {
			runtime.Gosched()
		}
		notSent()
		err = <-done
		cc.oscoreMu.Lock()
		state, _ := cc.protectedTokensLocked().Get(key, time.Now())
		_, observed := cc.oscoreObservations[key]
		cc.oscoreMu.Unlock()
		if err == nil {
			require.True(t, observed, "a notification that is sent keeps its observation")
			require.NotEqual(t, protectedtokens.Pending, state, "a notification that is sent keeps its registration answered")
			continue
		}
		require.ErrorIs(t, err, oscore.ErrOSCORERequired)
	}
}
