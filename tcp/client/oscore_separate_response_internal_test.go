package client

import (
	"bytes"
	"context"
	"errors"
	"io"
	"runtime"
	"testing"
	"time"

	"github.com/plgd-dev/go-coap/v3/internal/connctx"
	"github.com/plgd-dev/go-coap/v3/internal/protectedtokens"
	"github.com/plgd-dev/go-coap/v3/internal/requestnotsent"
	"github.com/plgd-dev/go-coap/v3/message"
	"github.com/plgd-dev/go-coap/v3/message/codes"
	"github.com/plgd-dev/go-coap/v3/message/pool"
	"github.com/plgd-dev/go-coap/v3/net/oscore"
	"github.com/plgd-dev/go-coap/v3/net/responsewriter"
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
	token := "t"
	state := func() protectedtokens.State {
		cc.oscoreMu.Lock()
		defer cc.oscoreMu.Unlock()
		s, _ := cc.protectedTokensLocked().Get(token, time.Now())
		return s
	}
	cc.oscoreMu.Lock()
	cc.protectedTokensLocked().SetPending(token, tcpPendingOSCOREResponse{binding: tcpOSCORERequestContext{context: securityContext, exchange: second}}, time.Now())
	cc.oscoreMu.Unlock()

	cc.endPendingOSCOREResponse(token, first, true)
	require.Equal(t, protectedtokens.Pending, state())
	cc.endPendingOSCOREResponse(token, second, true)
	require.Equal(t, protectedtokens.Answered, state())
}

// The peer may reuse the token of a request once it has the response, so the
// request must no longer wait for its answer when the response is written.
func TestOSCORERequestEndsBeforeItsResponseIsWritten(t *testing.T) {
	tc := newTCPBadOptionTestConn(t, oscore.PlaintextDisabled)
	tc.session.ctx = connctx.New(context.Background())
	token := message.Token{0x5a}
	request, _, _ := tc.protectedRequest(t, message.Message{Code: codes.GET, Token: token})
	require.NoError(t, tc.cc.unprotectIncomingRequest(request))
	stateWhenWritten := make(chan protectedtokens.State, 1)
	go func() {
		// A write to the pipe blocks until it is read: the first byte arrives
		// while the response is being written.
		first := make([]byte, 1)
		if _, err := io.ReadFull(tc.peerConn, first); err != nil {
			return
		}
		tc.cc.oscoreMu.Lock()
		state, _ := tc.cc.protectedTokensLocked().Get(string(token), time.Now())
		tc.cc.oscoreMu.Unlock()
		stateWhenWritten <- state
		_, _ = io.Copy(io.Discard, tc.peerConn)
	}()
	processed := make(chan struct{})
	go func() {
		defer close(processed)
		tc.cc.processReceivedMessageWithHandler(request, func(w *responsewriter.ResponseWriter[*Conn], _ *pool.Message) {
			if errS := w.SetResponse(codes.Content, message.TextPlain, bytes.NewReader([]byte("state"))); errS != nil {
				t.Errorf("set response: %v", errS)
			}
		})
	}()
	select {
	case state := <-stateWhenWritten:
		require.Equal(t, protectedtokens.Answered, state)
	case <-time.After(5 * time.Second):
		require.FailNow(t, "the response was not written")
	}
	select {
	case <-processed:
	case <-time.After(5 * time.Second):
		require.FailNow(t, "the request was not processed")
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
	binding := tcpOSCORERequestContext{context: securityContext, exchange: exchange}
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
			cc.protectedTokensLocked().SetAnswered(key, tcpPendingOSCOREResponse{}, time.Now())
		}},
		{name: "protected request waits", refused: true, set: func(cc *Conn, key string) {
			cc.protectedTokensLocked().SetPending(key, tcpPendingOSCOREResponse{binding: binding}, time.Now())
		}},
		{name: "protected observation", refused: true, set: func(cc *Conn, key string) {
			cc.oscoreObservations = map[string]tcpOSCORERequestContext{key: binding}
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
			_, err := cc.protectSeparateResponse(resp, key, protectedtokens.PlaintextPending, tcpPendingOSCOREResponse{})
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
	pendingOf := func(observe int) tcpPendingOSCOREResponse {
		p := tcpPendingOSCOREResponse{
			binding:      tcpOSCORERequestContext{context: server, exchange: exchangeOf(observe), options: observeResource},
			observeValue: uint32(max(observe, 0)),
		}
		if observe < 0 {
			p.observeErr = message.ErrOptionNotFound
		}
		return p
	}
	key := "t"
	for _, test := range []struct {
		name         string
		observe      int
		notification bool
		set          func(cc *Conn, first, second tcpPendingOSCOREResponse)
		refused      bool
		want         protectedtokens.State
		observed     bool
		keepsFirst   bool
	}{
		{name: "still waiting", observe: -1, want: protectedtokens.Answered, set: func(cc *Conn, first, _ tcpPendingOSCOREResponse) {
			cc.protectedTokensLocked().SetPending(key, first, time.Now())
		}},
		{name: "token reused", observe: -1, refused: true, want: protectedtokens.Pending, set: func(cc *Conn, _, second tcpPendingOSCOREResponse) {
			cc.protectedTokensLocked().SetPending(key, second, time.Now())
		}},
		// The handler's own answer could not be protected, as the exchange
		// allows one response: this one is the only answer.
		{name: "answered", observe: -1, want: protectedtokens.Answered, set: func(cc *Conn, _, _ tcpPendingOSCOREResponse) {
			cc.protectedTokensLocked().SetAnswered(key, tcpPendingOSCOREResponse{}, time.Now())
		}},
		{name: "plaintext request came", observe: -1, want: protectedtokens.PlaintextPending, set: func(cc *Conn, _, _ tcpPendingOSCOREResponse) {
			cc.protectedTokensLocked().SetPlaintextPending(key, time.Now())
		}},
		{name: "plaintext request came during registration", observe: 0, refused: true, want: protectedtokens.PlaintextPending, set: func(cc *Conn, _, _ tcpPendingOSCOREResponse) {
			cc.protectedTokensLocked().SetPlaintextPending(key, time.Now())
		}},
		{name: "registration ended", observe: 0, refused: true, want: protectedtokens.Ended, set: func(cc *Conn, _, _ tcpPendingOSCOREResponse) {
			cc.protectedTokensLocked().SetEnded(key, tcpPendingOSCOREResponse{}, time.Now())
		}},
		{name: "became its observation", observe: 0, notification: true, want: protectedtokens.Unknown, observed: true, set: func(cc *Conn, first, _ tcpPendingOSCOREResponse) {
			cc.oscoreObservations = map[string]tcpOSCORERequestContext{key: first.binding}
		}},
		{name: "became its observation, final response", observe: 0, want: protectedtokens.Ended, set: func(cc *Conn, first, _ tcpPendingOSCOREResponse) {
			cc.oscoreObservations = map[string]tcpOSCORERequestContext{key: first.binding}
		}},
		// The handler's own answer to the deregistration could not be
		// protected: this one ends the observation.
		{name: "deregistration answered twice, record ended", observe: 1, want: protectedtokens.Ended, set: func(cc *Conn, _, second tcpPendingOSCOREResponse) {
			cc.protectedTokensLocked().SetEnded(key, tcpPendingOSCOREResponse{}, time.Now())
			cc.oscoreObservations = map[string]tcpOSCORERequestContext{key: second.binding}
		}},
		// The observation was ended, by the server or by its final
		// notification, while its deregistration waits for its answer.
		{name: "notification after its observation ended", observe: 1, notification: true, refused: true, want: protectedtokens.Pending, keepsFirst: true, set: func(cc *Conn, first, _ tcpPendingOSCOREResponse) {
			cc.protectedTokensLocked().SetPending(key, first, time.Now())
		}},
		{name: "deregistration answered twice, record removed", observe: 1, want: protectedtokens.Ended, set: func(cc *Conn, _, second tcpPendingOSCOREResponse) {
			cc.oscoreObservations = map[string]tcpOSCORERequestContext{key: second.binding}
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
	bindingOf := func() tcpOSCORERequestContext {
		_, exchange, errP := securityContext.ProtectRequest(message.Message{Code: codes.GET})
		require.NoError(t, errP)
		return tcpOSCORERequestContext{context: securityContext, exchange: exchange}
	}
	key := "t"
	for _, test := range []struct {
		name     string
		set      func(cc *Conn, ended, later tcpOSCORERequestContext)
		want     protectedtokens.State
		observed bool
	}{
		{name: "still its token", want: protectedtokens.Ended, set: func(cc *Conn, ended, _ tcpOSCORERequestContext) {
			cc.oscoreObservations[key] = ended
		}},
		{name: "request came meanwhile", want: protectedtokens.Pending, set: func(cc *Conn, ended, later tcpOSCORERequestContext) {
			cc.oscoreObservations[key] = ended
			cc.protectedTokensLocked().SetPending(key, tcpPendingOSCOREResponse{binding: later}, time.Now())
		}},
		{name: "replaced by another observation", want: protectedtokens.Unknown, observed: true, set: func(cc *Conn, _, later tcpOSCORERequestContext) {
			cc.oscoreObservations[key] = later
		}},
	} {
		t.Run(test.name, func(t *testing.T) {
			ended, later := bindingOf(), bindingOf()
			cc := &Conn{oscoreProcessor: processor, oscoreObservations: map[string]tcpOSCORERequestContext{}}
			cc.oscoreMu.Lock()
			defer cc.oscoreMu.Unlock()
			test.set(cc, ended, later)
			cc.endObservationLocked(key, ended)
			state, _ := cc.protectedTokensLocked().Get(key, time.Now())
			require.Equal(t, test.want, state)
			_, observed := cc.oscoreObservations[key]
			require.Equal(t, test.observed, observed)
		})
	}
}

// A separate response that is certainly not sent, as no byte of its frame was
// written, leaves its request waiting for its answer, so that the response
// can be sent again; one whose write failed may have reached the peer, so it
// answers the request.
func TestOSCORESeparateResponseNotSentKeepsRequestPending(t *testing.T) {
	for _, test := range []struct {
		name    string
		notSent bool
	}{
		{name: "context ended before the write", notSent: true},
		{name: "write failed"},
	} {
		t.Run(test.name, func(t *testing.T) {
			tc := newTCPBadOptionTestConn(t, oscore.PlaintextDisabled)
			tc.session.ctx = connctx.New(context.Background())
			token := message.Token{0x24}
			request, _, _ := tc.protectedRequest(t, message.Message{Code: codes.GET, Token: token})
			require.NoError(t, tc.cc.unprotectIncomingRequest(request))
			// The handler leaves the answer to a separate response.
			tc.cc.processReceivedMessageWithHandler(request, func(*responsewriter.ResponseWriter[*Conn], *pool.Message) {})
			state := func() protectedtokens.State {
				tc.cc.oscoreMu.Lock()
				defer tc.cc.oscoreMu.Unlock()
				s, _ := tc.cc.protectedTokensLocked().Get(string(token), time.Now())
				return s
			}
			require.Equal(t, protectedtokens.Pending, state())
			writeResponse := func(ctx context.Context) error {
				resp := pool.NewMessage(ctx)
				resp.SetCode(codes.Content)
				resp.SetToken(token)
				resp.SetBody(bytes.NewReader([]byte("separate")))
				return tc.cc.WriteMessage(resp)
			}
			if !test.notSent {
				// The peer gets only the first byte of the response.
				closed := make(chan error, 1)
				go func() {
					_, errRead := tc.peerConn.Read(make([]byte, 1))
					closed <- errors.Join(errRead, tc.peerConn.Close())
				}()
				err := writeResponse(context.Background())
				require.Error(t, err)
				require.NoError(t, <-closed)
				var notSent *requestnotsent.Error
				require.NotErrorAs(t, err, &notSent)
				require.Equal(t, protectedtokens.Answered, state())
				require.ErrorIs(t, writeResponse(context.Background()), oscore.ErrOSCORERequired)
				return
			}
			canceled, cancel := context.WithCancel(context.Background())
			cancel()
			err := writeResponse(canceled)
			var notSent *requestnotsent.Error
			require.ErrorAs(t, err, &notSent)
			require.Equal(t, protectedtokens.Pending, state())
			read := make(chan []byte, 1)
			go func() {
				buf := make([]byte, 256)
				n, _ := tc.peerConn.Read(buf)
				read <- buf[:n]
			}()
			require.NoError(t, writeResponse(context.Background()))
			require.Equal(t, protectedtokens.Answered, state())
			select {
			case frame := <-read:
				require.NotEmpty(t, frame)
			case <-time.After(5 * time.Second):
				require.FailNow(t, "the response was not written")
			}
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
func notSentTestPendingOf(t *testing.T, peer, server *oscore.Context, observe int) tcpPendingOSCOREResponse {
	t.Helper()
	pending, _ := notSentTestExchangeOf(t, peer, server, observe)
	return pending
}

// notSentTestExchangeOf is notSentTestPendingOf that also returns the exchange
// with which peer unprotects the response.
func notSentTestExchangeOf(t *testing.T, peer, server *oscore.Context, observe int) (tcpPendingOSCOREResponse, oscore.Exchange) {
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
	p := tcpPendingOSCOREResponse{
		binding:      tcpOSCORERequestContext{context: server, exchange: exchange, options: observeResource},
		observeValue: uint32(max(observe, 0)),
	}
	if observe < 0 {
		p.observeErr = message.ErrOptionNotFound
	}
	return p, clientExchange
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
		meanwhile func(t *testing.T, cc *Conn, other tcpPendingOSCOREResponse)
		want      protectedtokens.State
		// observed tells whether an observation is recorded after the
		// response is known to be not sent: other's if otherObserved, else
		// that of the request.
		observed      bool
		otherObserved bool
	}{
		{name: "answer", observe: -1, want: protectedtokens.Pending},
		{name: "first response to a registration", observe: 0, notification: true, want: protectedtokens.Pending},
		{name: "deregistration", observe: 1, want: protectedtokens.Pending, observed: true, otherObserved: true},
		{name: "token reused meanwhile", observe: -1, want: protectedtokens.Answered, meanwhile: func(_ *testing.T, cc *Conn, other tcpPendingOSCOREResponse) {
			cc.oscoreMu.Lock()
			defer cc.oscoreMu.Unlock()
			cc.protectedTokensLocked().SetPending(key, other, time.Now())
			cc.protectedTokensLocked().SetAnswered(key, tcpPendingOSCOREResponse{}, time.Now())
		}},
		{name: "registered again meanwhile", observe: -1, want: protectedtokens.Answered, observed: true, otherObserved: true, meanwhile: func(_ *testing.T, cc *Conn, other tcpPendingOSCOREResponse) {
			cc.oscoreMu.Lock()
			defer cc.oscoreMu.Unlock()
			cc.oscoreObservations[key] = other.binding
		}},
		{name: "observation replaced meanwhile", observe: 0, notification: true, want: protectedtokens.Unknown, observed: true, otherObserved: true, meanwhile: func(_ *testing.T, cc *Conn, other tcpPendingOSCOREResponse) {
			cc.oscoreMu.Lock()
			defer cc.oscoreMu.Unlock()
			cc.oscoreObservations[key] = other.binding
		}},
		{name: "notification protected meanwhile", observe: 0, notification: true, want: protectedtokens.Unknown, observed: true, meanwhile: func(t *testing.T, cc *Conn, _ tcpPendingOSCOREResponse) {
			notification := newNotSentTestResponse(3)
			_, err := cc.protectObservationResponse(notification)
			require.NoError(t, err)
			require.True(t, notification.HasOption(message.OSCORE))
		}},
		{name: "record of the request expired meanwhile", observe: -1, recordAge: recordLifetime - 300*time.Millisecond, want: protectedtokens.Answered, meanwhile: func(*testing.T, *Conn, tcpPendingOSCOREResponse) {
			time.Sleep(500 * time.Millisecond)
		}},
		{name: "no record of the request", observe: -1, noRecord: true, want: protectedtokens.Answered},
	} {
		t.Run(test.name, func(t *testing.T) {
			pending := notSentTestPendingOf(t, peer, server, test.observe)
			other := notSentTestPendingOf(t, peer, server, 0)
			cc := &Conn{oscoreProcessor: processor, oscoreObservations: map[string]tcpOSCORERequestContext{}}
			cc.oscoreMu.Lock()
			cc.oscoreProtectedTokens = protectedtokens.New[tcpPendingOSCOREResponse](MaxOSCOREProtectedTokens, recordLifetime)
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
		meanwhile func(cc *Conn, other tcpPendingOSCOREResponse)
		observed  bool
		want      protectedtokens.State
	}{
		{name: "not sent", observed: true, want: protectedtokens.Unknown},
		{name: "registered again meanwhile", observed: true, want: protectedtokens.Unknown, meanwhile: func(cc *Conn, other tcpPendingOSCOREResponse) {
			cc.protectedTokensLocked().Remove(key)
			cc.oscoreObservations[key] = other.binding
		}},
		{name: "request came meanwhile", want: protectedtokens.Pending, meanwhile: func(cc *Conn, other tcpPendingOSCOREResponse) {
			cc.protectedTokensLocked().SetPending(key, other, time.Now())
		}},
	} {
		t.Run(test.name, func(t *testing.T) {
			registration := notSentTestPendingOf(t, peer, server, 0)
			other := notSentTestPendingOf(t, peer, server, 0)
			cc := &Conn{oscoreProcessor: processor, oscoreObservations: map[string]tcpOSCORERequestContext{key: registration.binding}}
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
		cc := &Conn{oscoreProcessor: processor, oscoreObservations: map[string]tcpOSCORERequestContext{}}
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
