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
	"github.com/stretchr/testify/require"
)

// What becomes of a response written outside a handler, for each state of its
// token, request in its context and Observe option. Each column of the table is
// the request in the context, and each letter what happens:
//
//	p  it is protected for the request that waits for its answer
//	o  it is protected for the observation
//	-  it is sent as it is, with PlaintextAllowed
//	x  it is refused
//	.  there is no such request
//
// The plaintext requests came before the protected ones that wait or
// registered the observation, and after the one that was answered.
//
// The request that waits for its answer, and the one that registered the
// observation, are for the resource "/a".
func TestOSCOREResponseDecisionTable(t *testing.T) {
	const (
		key  = "t"
		none = -2
		// Observe values of the requests.
		plain, register, deregister = -1, 0, 1
	)
	type request struct {
		path    string
		observe int
	}
	const waitsForAnswer, registeredObservation, noRequest, otherConnection = "waits", "observed", "none", "other connection"
	const asItIs, refused = "--..xxxxxx---", "xx..xxxxxx"
	columns := []struct {
		name string
		// request is that of the context, an earlier one with the token,
		// unless name tells which one it is.
		request request
		// plaintext tells that the request was not protected.
		plaintext bool
	}{
		{name: noRequest},
		{name: otherConnection, request: request{"/a", register}},
		{name: waitsForAnswer},
		{name: registeredObservation},
		{name: "earlier request", request: request{"/a", plain}},
		{name: "request for another resource", request: request{"/b", plain}},
		{name: "register", request: request{"/a", register}},
		{name: "registration for another resource", request: request{"/b", register}},
		{name: "deregistration", request: request{"/a", deregister}},
		{name: "deregistration for another resource", request: request{"/b", deregister}},
		{name: "plaintext request", request: request{"/a", plain}, plaintext: true},
		{name: "plaintext registration", request: request{"/a", register}, plaintext: true},
		{name: "plaintext registration for another resource", request: request{"/b", register}, plaintext: true},
	}
	for _, row := range []struct {
		name string
		// state is that of the token, waits the Observe value of the request
		// in state Pending.
		state    protectedtokens.State
		waits    int
		observed bool
		// response and notification tell what happens to a response without
		// and with Observe.
		response, notification string
	}{
		{name: "unknown", state: protectedtokens.Unknown, waits: none, response: asItIs, notification: asItIs},
		{name: "plaintext request waits", state: protectedtokens.PlaintextPending, waits: none, response: asItIs, notification: asItIs},
		{name: "request answered", state: protectedtokens.Answered, waits: none, response: refused + "---", notification: refused + "xxx"},
		{name: "observation ended", state: protectedtokens.Ended, waits: none, response: refused + "xxx", notification: refused + "xxx"},
		{name: "request waits", state: protectedtokens.Pending, waits: plain, response: "ppp.xxxxxxxxx", notification: "xxx.xxxxxxxxx"},
		{name: "registration waits for its answer", state: protectedtokens.Pending, waits: register, response: "ppp.xxpxxxxxx", notification: "ppp.pppxpxppx"},
		{name: "deregistration waits", state: protectedtokens.Pending, waits: deregister, response: "ppp.xxpxxxxxx", notification: "xxx.xxxxxxxxx"},
		{name: "observed", state: protectedtokens.Unknown, waits: none, observed: true, response: "oo.oxxoxxxxxx", notification: "oo.ooooxoxoox"},
		{name: "observed, later request answered", state: protectedtokens.Answered, waits: none, observed: true, response: "oo.oxxoxxxxxx", notification: "oo.ooooxoxoox"},
		{name: "observed, request waits", state: protectedtokens.Pending, waits: plain, observed: true, response: "pppxxxxxxxxxx", notification: "oooooooxoxoox"},
		{name: "observed, registration waits", state: protectedtokens.Pending, waits: register, observed: true, response: "ppppxxpxxxxxx", notification: "pppppppxpxppx"},
		{name: "observed, deregistration waits", state: protectedtokens.Pending, waits: deregister, observed: true, response: "ppppxxpxxxxxx", notification: "oooooooxoxoox"},
	} {
		for i, column := range columns {
			for _, observe := range []int{-1, 5} {
				want := row.response[i]
				if observe >= 0 {
					want = row.notification[i]
				}
				if want == '.' {
					continue
				}
				// The context is also prepared as for a response in blocks.
				for _, prepared := range []bool{false, true} {
					t.Run(fmt.Sprintf("%s, context %s, Observe %v, prepared %v", row.name, column.name, observe >= 0, prepared), func(t *testing.T) {
						peer, server, _ := newNotSentTestContexts(t)
						processor, err := oscore.NewProcessor(oscore.ProcessorConfig{
							Contexts: []*oscore.Context{server}, PlaintextPolicy: oscore.PlaintextAllowed,
						})
						require.NoError(t, err)
						cc := &Conn{oscoreProcessor: processor, oscoreObservations: map[string]tcpOSCORERequestContext{}}
						arrival := uint64(0)
						receive := func(r request) (tcpOSCORERequestContext, oscore.Exchange) {
							msg := pool.NewMessage(context.Background())
							require.NoError(t, msg.SetPath(r.path))
							if r.observe >= 0 {
								msg.SetObserve(uint32(r.observe))
							}
							protected, clientExchange, errP := peer.ProtectRequest(message.Message{Code: codes.GET, Token: message.Token(key), Options: msg.Options()})
							require.NoError(t, errP)
							unprotected, exchange, errP := server.UnprotectRequest(protected)
							require.NoError(t, errP)
							arrival++
							return tcpOSCORERequestContext{
								context: server, exchange: exchange, code: codes.GET, options: observationidentity.NewRequestOptions(unprotected.Options),
								arrival: arrival, conn: cc, token: key,
							}, clientExchange
						}
						var carried, observation, waiting tcpOSCORERequestContext
						var observationExchange, waitingExchange oscore.Exchange
						var plaintextContext context.Context
						switch {
						case column.plaintext:
							received := pool.NewMessage(context.Background())
							received.SetCode(codes.GET)
							received.SetToken(message.Token(key))
							require.NoError(t, received.SetPath(column.request.path))
							if column.request.observe >= 0 {
								received.SetObserve(uint32(column.request.observe))
							}
							require.NoError(t, cc.unprotectIncomingRequest(received))
							plaintextContext = received.Context()
							arrival = cc.oscoreRequestArrivals.Load()
						case column.request.path != "":
							carried, _ = receive(column.request)
						}
						if row.observed {
							observation, observationExchange = receive(request{"/a", register})
							cc.oscoreObservations[key] = observation
						}
						switch row.state {
						case protectedtokens.PlaintextPending:
							cc.protectedTokensLocked().SetPlaintextPending(key, time.Now())
						case protectedtokens.Answered:
							cc.protectedTokensLocked().SetAnswered(key, tokenRecordOf(carried), time.Now())
						case protectedtokens.Ended:
							cc.protectedTokensLocked().SetEnded(key, tokenRecordOf(carried), time.Now())
						case protectedtokens.Pending:
							waiting, waitingExchange = receive(request{"/a", row.waits})
							pending := tcpPendingOSCOREResponse{binding: waiting, observeValue: uint32(max(row.waits, 0))}
							if row.waits < 0 {
								pending.observeErr = message.ErrOptionNotFound
							}
							cc.protectedTokensLocked().SetPending(key, pending, time.Now())
						}
						switch column.name {
						case waitsForAnswer:
							carried = waiting
						case registeredObservation:
							carried = observation
						case otherConnection:
							carried.conn = &Conn{}
						}
						ctx := context.Background()
						switch {
						case column.plaintext:
							ctx = plaintextContext
						case column.name != noRequest:
							ctx = oscore.ContextWithRequestInfo(context.WithValue(ctx, tcpOSCORERequestContextKey{}, carried), server.RequestInfo())
						}
						resp := newNotSentTestResponse(observe)
						resp.SetContext(ctx)
						if prepared {
							defer cc.withObservationRequestInfo(resp)()
						}
						if want != 'x' {
							require.NoError(t, cc.checkAnsweredRequest(resp))
						}
						_, err = cc.protectObservationResponse(resp)
						if want == 'x' {
							require.ErrorIs(t, err, oscore.ErrOSCORERequired)
							require.False(t, resp.HasOption(message.OSCORE))
							current, observed := cc.oscoreObservations[key]
							require.Equal(t, row.observed, observed)
							require.Equal(t, observation.exchange, current.exchange, "the observation goes on")
							state, _ := cc.protectedTokensLocked().Get(key, time.Now())
							require.Equal(t, row.state, state, "the request still waits for its answer")
							return
						}
						require.NoError(t, err)
						require.Equal(t, want != '-', resp.HasOption(message.OSCORE))
						require.NoError(t, cc.checkAnsweredRequest(resp), "its protected form may be written again")
						if want == '-' {
							return
						}
						exchange := observationExchange
						if want == 'p' {
							exchange = waitingExchange
						}
						outer, err := poolMessageToOSCOREMessage(resp)
						require.NoError(t, err)
						_, err = peer.UnprotectResponse(outer, exchange)
						require.NoError(t, err)
					})
				}
			}
		}
	}
}
