package client

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/plgd-dev/go-coap/v3/internal/observationidentity"
	"github.com/plgd-dev/go-coap/v3/internal/protectedtokens"
	"github.com/plgd-dev/go-coap/v3/message"
	"github.com/plgd-dev/go-coap/v3/message/codes"
	"github.com/plgd-dev/go-coap/v3/message/pool"
	"github.com/plgd-dev/go-coap/v3/net/oscore"
	"github.com/plgd-dev/go-coap/v3/options/config"
	"github.com/stretchr/testify/require"
)

// A connection that remembers as many observations as it may registers no other
// one: the response to its registration has no Observe. An observation that it
// has may be refreshed.
func TestOSCOREObservationsAreLimited(t *testing.T) {
	peer, server, processor := newNotSentTestContexts(t)
	type registration struct {
		binding tcpOSCORERequestContext
		peer    oscore.Exchange
	}
	register := func(token string) registration {
		request := message.Message{Code: codes.GET, Token: message.Token(token), Options: message.Options{{ID: message.Observe}}}
		protected, peerExchange, err := peer.ProtectRequest(request)
		require.NoError(t, err)
		_, exchange, err := server.UnprotectRequest(protected)
		require.NoError(t, err)
		return registration{binding: tcpOSCORERequestContext{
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
	protectors := map[string]func(cc *Conn, response *pool.Message, binding tcpOSCORERequestContext) error{
		"handler": func(cc *Conn, response *pool.Message, binding tcpOSCORERequestContext) error {
			return cc.protectTCPResponseForRequest(response, binding, binding.token, 0, nil)
		},
		"separate response": func(cc *Conn, response *pool.Message, binding tcpOSCORERequestContext) error {
			pending := tcpPendingOSCOREResponse{binding: binding}
			cc.protectedTokensLocked().SetPending(binding.token, pending, time.Now())
			_, err := cc.protectSeparateResponse(response, binding.token, protectedtokens.Pending, pending)
			return err
		},
	}
	testLimit := func(t *testing.T, limit int, protect func(cc *Conn, response *pool.Message, binding tcpOSCORERequestContext) error) {
		t.Helper()
		var reported []error
		cc := &Conn{
			oscoreMaxObservations: limit,
			oscoreProcessor:       processor, oscoreObservations: map[string]tcpOSCORERequestContext{},
			session: &Session{errors: func(err error) { reported = append(reported, err) }},
		}
		for i := range limit - 1 {
			cc.oscoreObservations[fmt.Sprint(i)] = tcpOSCORERequestContext{context: server}
		}
		answered := func(token string) bool {
			t.Helper()
			r := register(token)
			response := newResponse(token)
			require.NoError(t, protect(cc, response, r.binding))
			wire, err := poolMessageToOSCOREMessage(response)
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

// A registration whose separate response is not sent keeps the decision about it
// when the response is sent again, whatever registered or ended meanwhile.
func TestOSCOREObservationLimitOfUnsentAnswer(t *testing.T) {
	for _, accepted := range []bool{true, false} {
		t.Run(fmt.Sprintf("accepted=%v", accepted), func(t *testing.T) {
			peer, server, processor := newNotSentTestContexts(t)
			request := message.Message{Code: codes.GET, Token: message.Token("t"), Options: message.Options{{ID: message.Observe}}}
			protected, _, err := peer.ProtectRequest(request)
			require.NoError(t, err)
			_, exchange, err := server.UnprotectRequest(protected)
			require.NoError(t, err)
			cc := &Conn{
				oscoreMaxObservations: 1, oscoreProcessor: processor,
				session: &Session{errors: func(error) {}},
			}
			pending := tcpPendingOSCOREResponse{binding: tcpOSCORERequestContext{
				context: server, exchange: exchange, code: request.Code, token: "t", arrival: 1,
				options: observationidentity.NewRequestOptions(request.Options), handled: &observationidentity.Handled{},
			}}
			for _, other := range []bool{!accepted, accepted} {
				cc.oscoreObservations = map[string]tcpOSCORERequestContext{}
				if other {
					cc.oscoreObservations["other"] = tcpOSCORERequestContext{context: server}
				}
				cc.protectedTokensLocked().SetPending("t", pending, time.Now())
				response := pool.NewMessage(context.Background())
				response.SetCode(codes.Content)
				response.SetToken(message.Token("t"))
				response.SetObserve(2)
				undo, err := cc.protectSeparateResponse(response, "t", protectedtokens.Pending, pending)
				require.NoError(t, err)
				require.Equal(t, accepted, response.HasOption(message.Observe))
				require.False(t, undo(), "the request is not put back")
				require.NotContains(t, cc.oscoreObservations, "t")
			}
		})
	}
}

// Zero and a negative value disable the limit.
func TestOSCOREObservationsAreUnlimited(t *testing.T) {
	for _, limit := range []int{0, -1} {
		cc := &Conn{oscoreMaxObservations: limit, oscoreObservations: map[string]tcpOSCORERequestContext{"observed": {}}}
		response := pool.NewMessage(context.Background())
		response.SetObserve(2)
		cc.limitObservations(response, tcpOSCORERequestContext{
			token: "another", options: observationidentity.NewRequestOptions(message.Options{{ID: message.Observe}}),
		})
		require.True(t, response.HasOption(message.Observe))
	}
}
