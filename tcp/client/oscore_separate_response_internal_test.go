package client

import (
	"bytes"
	"context"
	"io"
	"testing"
	"time"

	"github.com/plgd-dev/go-coap/v3/internal/connctx"
	"github.com/plgd-dev/go-coap/v3/internal/protectedtokens"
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
			cc.protectedTokensLocked().SetAnswered(key, time.Now())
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
			err := cc.protectSeparateResponse(resp, key, protectedtokens.PlaintextPending, tcpPendingOSCOREResponse{})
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
			cc.protectedTokensLocked().SetAnswered(key, time.Now())
		}},
		{name: "plaintext request came", observe: -1, want: protectedtokens.PlaintextPending, set: func(cc *Conn, _, _ tcpPendingOSCOREResponse) {
			cc.protectedTokensLocked().SetPlaintextPending(key, time.Now())
		}},
		{name: "plaintext request came during registration", observe: 0, refused: true, want: protectedtokens.PlaintextPending, set: func(cc *Conn, _, _ tcpPendingOSCOREResponse) {
			cc.protectedTokensLocked().SetPlaintextPending(key, time.Now())
		}},
		{name: "registration ended", observe: 0, refused: true, want: protectedtokens.Ended, set: func(cc *Conn, _, _ tcpPendingOSCOREResponse) {
			cc.protectedTokensLocked().SetEnded(key, time.Now())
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
			cc.protectedTokensLocked().SetEnded(key, time.Now())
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
			second := pendingOf(-1)
			if test.observe == 1 {
				// The observation the deregistration ends.
				second = pendingOf(0)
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
			err := cc.protectSeparateResponse(resp, key, protectedtokens.Pending, first)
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
