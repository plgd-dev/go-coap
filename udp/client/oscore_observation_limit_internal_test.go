package client

import (
	"bytes"
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/plgd-dev/go-coap/v3/internal/observationidentity"
	"github.com/plgd-dev/go-coap/v3/internal/protectedtokens"
	"github.com/plgd-dev/go-coap/v3/message"
	"github.com/plgd-dev/go-coap/v3/message/codes"
	"github.com/plgd-dev/go-coap/v3/message/pool"
	"github.com/plgd-dev/go-coap/v3/net/blockwise"
	"github.com/plgd-dev/go-coap/v3/net/oscore"
	"github.com/plgd-dev/go-coap/v3/net/responsewriter"
	"github.com/plgd-dev/go-coap/v3/options/config"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// A connection that remembers as many observations as it may registers no other
// one: the response to its registration has no Observe. An observation that it
// has may be refreshed.
func TestOSCOREObservationsAreLimited(t *testing.T) {
	peer, server, processor := newNotSentTestContexts(t)
	type registration struct {
		binding udpOSCORERequestContext
		peer    oscore.Exchange
	}
	register := func(token string) registration {
		request := message.Message{Code: codes.GET, Token: message.Token(token), Options: message.Options{{ID: message.Observe}}}
		protected, peerExchange, err := peer.ProtectRequest(request)
		require.NoError(t, err)
		_, exchange, err := server.UnprotectRequest(protected)
		require.NoError(t, err)
		return registration{binding: udpOSCORERequestContext{
			context: server, exchange: exchange, code: request.Code, token: token,
			options: observationidentity.NewRequestOptions(request.Options),
		}, peer: peerExchange}
	}
	newResponse := func(token string) *pool.Message {
		response := pool.NewMessage(context.Background())
		response.SetCode(codes.Content)
		response.SetToken(message.Token(token))
		response.SetObserve(2)
		return response
	}
	protectors := map[string]func(cc *Conn, response *pool.Message, binding udpOSCORERequestContext) error{
		"handler": func(cc *Conn, response *pool.Message, binding udpOSCORERequestContext) error {
			ctx := context.WithValue(context.Background(), udpOSCORERequestContextKey{}, binding)
			return cc.protectResponseForRequestData(ctx, response.Token(), 0, true, response)
		},
		"separate response": func(cc *Conn, response *pool.Message, binding udpOSCORERequestContext) error {
			pending := udpPendingOSCOREResponse{binding: binding, hasObserve: true, code: binding.code}
			cc.protectedTokensLocked().SetPending(binding.token, pending, time.Now())
			_, err := cc.protectSeparateResponse(response, binding.token, protectedtokens.Pending, pending)
			return err
		},
	}
	testLimit := func(t *testing.T, limit int, protect func(cc *Conn, response *pool.Message, binding udpOSCORERequestContext) error) {
		t.Helper()
		var reported []error
		cc := &Conn{
			oscoreMaxObservations: limit,
			oscoreProcessor:       processor, oscoreObservations: map[string]udpOSCORERequestContext{},
			errors: func(err error) { reported = append(reported, err) },
		}
		for i := range limit - 1 {
			cc.oscoreObservations[fmt.Sprint(i)] = udpOSCORERequestContext{context: server}
		}
		answered := func(token string) bool {
			t.Helper()
			r := register(token)
			response := newResponse(token)
			require.NoError(t, protect(cc, response, r.binding))
			wire, err := udpPoolMessageToOSCOREMessage(response)
			require.NoError(t, err)
			plaintext, err := peer.UnprotectResponse(wire, r.peer)
			require.NoError(t, err)
			require.Equal(t, plaintext.Options.HasOption(message.Observe), response.HasOption(message.Observe))
			return plaintext.Options.HasOption(message.Observe)
		}
		require.True(t, answered("last"))
		require.Empty(t, reported)
		require.False(t, answered("refused"))
		require.Len(t, reported, 1)
		require.Len(t, cc.oscoreObservations, limit)
		require.NotContains(t, cc.oscoreObservations, "refused")
		require.True(t, answered("last"), "a refresh is refused")
	}
	for name, protect := range protectors {
		for _, limit := range []int{2, config.DefaultOSCOREMaxObservations + 1} {
			t.Run(fmt.Sprintf("%s/limit=%d", name, limit), func(t *testing.T) { testLimit(t, limit, protect) })
		}
	}
}

// Zero and a negative value disable the limit.
func TestOSCOREObservationsAreUnlimited(t *testing.T) {
	for _, limit := range []int{0, -1} {
		cc := &Conn{oscoreMaxObservations: limit, oscoreObservations: map[string]udpOSCORERequestContext{"observed": {}}}
		response := pool.NewMessage(context.Background())
		response.SetObserve(2)
		cc.limitObservations(response, udpOSCORERequestContext{
			token: "another", options: observationidentity.NewRequestOptions(message.Options{{ID: message.Observe}}),
		}, true)
		require.True(t, response.HasOption(message.Observe))
	}
}

// Each payload of a Q-Block2 response tells the same, and the token of the first
// payload of a Q-Block1 body names its observation.
func TestOSCOREObservationLimitWithQBlock(t *testing.T) {
	peer, server, processor := newNotSentTestContexts(t)
	cc := &Conn{oscoreMaxObservations: 2, oscoreProcessor: processor, oscoreObservations: map[string]udpOSCORERequestContext{}, errors: func(error) {}}
	cc.oscoreObservations["other"] = udpOSCORERequestContext{context: server}
	contextOf := func(token string) context.Context {
		request := message.Message{Code: codes.FETCH, Token: message.Token(token), Options: message.Options{{ID: message.Observe}}}
		protected, _, err := peer.ProtectRequest(request)
		require.NoError(t, err)
		_, exchange, err := server.UnprotectRequest(protected)
		require.NoError(t, err)
		return context.WithValue(context.Background(), udpOSCORERequestContextKey{}, udpOSCORERequestContext{
			context: server, exchange: exchange, code: request.Code, token: token, conn: cc,
			options: observationidentity.NewRequestOptions(request.Options),
		})
	}
	registered, refused := contextOf("registered"), contextOf("refused")
	cc.oscoreObservations["registered"] = udpOSCORERequestContext{context: server}
	for ctx, want := range map[context.Context]bool{registered: true, refused: false} {
		payload := newNotSentTestResponse(2)
		payload.SetOptionUint32(message.QBlock2, 0x18)
		payload.SetContext(ctx)
		handled, _, err := cc.protectContextQBlockResponse(payload)
		require.NoError(t, err)
		require.True(t, handled)
		require.Equal(t, want, payload.HasOption(message.Observe))

		completed := contextOf("completed")
		response := newNotSentTestResponse(2)
		response.SetToken(message.Token("completed"))
		response.SetContext(observationidentity.WithFirstPayload(completed, ctx))
		require.NoError(t, cc.protectResponseForRequestData(completed, response.Token(), 0, true, response))
		require.Equal(t, want, response.HasOption(message.Observe))
	}
	require.NotContains(t, cc.oscoreObservations, "refused")
	require.NotContains(t, cc.oscoreObservations, "completed")
}

// The client may send a payload of a registration in Q-Block1 again when the
// answer is lost. The answer tells again what the first one told, also when the
// connection has room again, or has none left. A payload with the token of the
// registration registers again, but not over the limit.
func TestOSCOREObservationLimitOfRepeatedAnswer(t *testing.T) {
	for _, test := range []struct {
		name string
		// full tells that the connection has no room for the registration.
		full  bool
		token string
		num   int64
		want  bool
	}{
		{name: "refused, new token", full: true, token: "t9", num: 1},
		{name: "refused, last payload", full: true, token: "t2", num: 2},
		{name: "refused, first payload", full: true, token: "t", num: 0},
		{name: "ended, new token", token: "t9", num: 1, want: true},
		{name: "ended, first payload", token: "t", num: 0},
	} {
		t.Run(test.name, func(t *testing.T) {
			peer, server, processor := newNotSentTestContexts(t)
			session := newRecordingSession()
			cfg := DefaultConfig
			cfg.OSCORE = processor
			cfg.OSCOREMaxObservations = 1
			cfg.Errors = func(error) {}
			cfg.QBlockwiseMode = blockwise.QBlockwiseOnly
			cfg.BlockwiseSZX = blockwise.SZX16
			cfg.Handler = func(w *responsewriter.ResponseWriter[*Conn], _ *pool.Message) {
				assert.NoError(t, w.SetResponse(codes.Content, message.TextPlain, bytes.NewReader([]byte("initial")),
					message.Option{ID: message.Observe, Value: []byte{1}}))
			}
			cc := NewConnWithOpts(session, &cfg, WithBlockWise(func(cc *Conn) *blockwise.BlockWise[*Conn] {
				return blockwise.New(cc, time.Minute, func(error) {}, nil)
			}))
			defer func() { require.NoError(t, cc.Close()) }()
			// observe lets another observation take the only place, or end.
			observe := func(other bool) {
				cc.oscoreMu.Lock()
				defer cc.oscoreMu.Unlock()
				clear(cc.oscoreObservations)
				if other {
					cc.oscoreObservations["other"] = udpOSCORERequestContext{context: server}
				}
			}
			answeredWithObserve := func(exchange oscore.Exchange) bool {
				session.mu.Lock()
				defer session.mu.Unlock()
				require.NotEmpty(t, session.written)
				outer, err := udpPoolMessageToOSCOREMessage(session.written[len(session.written)-1])
				require.NoError(t, err)
				plain, err := peer.UnprotectResponse(outer, exchange)
				require.NoError(t, err)
				require.Equal(t, []byte("initial"), plain.Payload)
				return plain.Options.HasOption(message.Observe)
			}

			observe(test.full)
			receiveQBlock1TestPayload(t, cc, peer, "t", 0, 1, 0)
			receiveQBlock1TestPayload(t, cc, peer, "t1", 0, 1, 1)
			require.Equal(t, !test.full, answeredWithObserve(receiveQBlock1TestPayload(t, cc, peer, "t2", 0, 1, 2)))

			observe(!test.full)
			require.Equal(t, test.want, answeredWithObserve(receiveQBlock1TestPayload(t, cc, peer, test.token, 0, 1, test.num)))
			cc.oscoreMu.Lock()
			defer cc.oscoreMu.Unlock()
			require.NotContains(t, cc.oscoreObservations, "t")
			require.NotContains(t, cc.oscoreObservations, test.token)
		})
	}
}

// The payloads of a response tell the same about the observation, also when
// another one ends or registers between them.
func TestOSCOREObservationLimitBetweenPayloads(t *testing.T) {
	for _, full := range []bool{true, false} {
		t.Run(fmt.Sprintf("full=%v", full), func(t *testing.T) {
			server, processor, binding := newObservationLimitTestBinding(t)
			cc := &Conn{oscoreMaxObservations: 1, oscoreProcessor: processor, oscoreObservations: map[string]udpOSCORERequestContext{}, errors: func(error) {}}
			binding.conn = cc
			ctx := context.WithValue(context.Background(), udpOSCORERequestContextKey{}, binding)
			for _, other := range []bool{full, !full} {
				clear(cc.oscoreObservations)
				if other {
					cc.oscoreObservations["other"] = udpOSCORERequestContext{context: server}
				}
				payload := newNotSentTestResponse(2)
				payload.SetToken(message.Token("t"))
				payload.SetOptionUint32(message.QBlock2, 0x18)
				payload.SetContext(ctx)
				handled, _, err := cc.protectContextQBlockResponse(payload)
				require.NoError(t, err)
				require.True(t, handled)
				require.Equal(t, !full, payload.HasOption(message.Observe))
			}
			// The first payload, which registers the observation, may be
			// protected after others.
			response := newNotSentTestResponse(2)
			response.SetToken(message.Token("t"))
			response.SetContext(ctx)
			require.NoError(t, cc.protectResponseForRequestData(ctx, response.Token(), 0, true, response))
			require.Equal(t, !full, response.HasOption(message.Observe))

			// The client registered again with the same body, and that
			// observation is over too.
			binding.handled.MayObserve(2, true, func() bool { return true })
			delete(cc.oscoreObservations, "t")
			cc.oscoreObservations["other"] = udpOSCORERequestContext{context: server}
			last := newNotSentTestResponse(2)
			last.SetToken(message.Token("t"))
			last.SetOptionUint32(message.QBlock2, 0x18)
			last.SetContext(ctx)
			_, _, err := cc.protectContextQBlockResponse(last)
			require.NoError(t, err)
			require.Equal(t, !full, last.HasOption(message.Observe))
		})
	}
}

// The limit is decided when the handler returns, for the token that names the
// observation: an answer to a payload that came again may be protected before
// that of the registration.
func TestOSCOREObservationLimitDecidedByHandlerResponse(t *testing.T) {
	server, processor, binding := newObservationLimitTestBinding(t)
	cc := &Conn{oscoreMaxObservations: 1, oscoreProcessor: processor, errors: func(error) {}}
	binding.conn = cc
	handler := cc.separatingOtherExchanges(func(w *responsewriter.ResponseWriter[*Conn], _ *pool.Message) { w.Message().SetObserve(2) })
	contextOf := func(token string, arrival uint64) context.Context {
		payload := binding
		payload.token, payload.arrival = token, arrival
		return context.WithValue(context.Background(), udpOSCORERequestContextKey{}, payload)
	}
	for token, want := range map[string]bool{"t": true, "other": false} {
		t.Run(token, func(t *testing.T) {
			binding.handled = &observationidentity.Handled{}
			cc.oscoreObservations = map[string]udpOSCORERequestContext{token: {context: server}}
			request := pool.NewMessage(observationidentity.WithFirstPayload(contextOf("t2", 2), contextOf("t", 1)))
			request.SetCode(codes.FETCH)
			w := responsewriter.New(pool.NewMessage(context.Background()), cc)
			handler(w, request)
			require.Equal(t, want, w.Message().HasOption(message.Observe))

			again := contextOf("t9", 3)
			repeated := newNotSentTestResponse(2)
			repeated.SetToken(message.Token("t9"))
			repeated.SetContext(observationidentity.WithRepeatedAnswer(again))
			require.NoError(t, cc.protectResponseForRequestData(again, repeated.Token(), 0, true, repeated))
			require.Equal(t, want, repeated.HasOption(message.Observe))
		})
	}
}

// newObservationLimitTestBinding returns the security context of a server, its
// processor and the binding of a registration with the token t.
func newObservationLimitTestBinding(t *testing.T) (*oscore.Context, *oscore.Processor, udpOSCORERequestContext) {
	t.Helper()
	peer, server, processor := newNotSentTestContexts(t)
	request := message.Message{Code: codes.FETCH, Token: message.Token("t"), Options: message.Options{{ID: message.Observe}}}
	protected, _, err := peer.ProtectRequest(request)
	require.NoError(t, err)
	_, exchange, err := server.UnprotectRequest(protected)
	require.NoError(t, err)
	return server, processor, udpOSCORERequestContext{
		context: server, exchange: exchange, code: request.Code, token: "t", arrival: 1,
		options: observationidentity.NewRequestOptions(request.Options), handled: &observationidentity.Handled{},
	}
}
