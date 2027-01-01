package client

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/plgd-dev/go-coap/v3/message"
	"github.com/plgd-dev/go-coap/v3/message/codes"
	"github.com/plgd-dev/go-coap/v3/message/pool"
	"github.com/plgd-dev/go-coap/v3/net/oscore"
	"github.com/plgd-dev/go-coap/v3/options/config"
	"github.com/stretchr/testify/require"
)

const (
	// deregisteredBody is the response to a deregistration, and
	// deregisteredBlock the first block of one in blocks.
	deregisteredBody  = "deregistered"
	deregisteredBlock = "deregistered-der"
)

// refresh sends the registration of the observation of p again, changed by
// set, and returns its exchange.
func (p *tcpOSCOREObservePeer) refresh(t *testing.T, set ...func(req *pool.Message)) oscore.Exchange {
	t.Helper()
	req, err := p.cc.NewObserveRequest(context.Background(), "/owned")
	require.NoError(t, err)
	defer p.cc.ReleaseMessage(req)
	req.SetToken(p.token)
	for _, f := range set {
		f(req)
	}
	require.NoError(t, p.cc.WriteMessage(req))
	request, exchange := p.request(t)
	observe, err := request.Options.Observe()
	require.NoError(t, err)
	require.Zero(t, observe)
	return exchange
}

// refuse passes cc a response to exchange that refuses it: an error without
// Observe.
func (p *tcpOSCOREObservePeer) refuse(t *testing.T, exchange oscore.Exchange, options message.Options) {
	t.Helper()
	response, err := p.server.ProtectResponseWithPartialIV(message.Message{
		Code: codes.NotFound, Token: p.token, Options: options, Payload: []byte("refused-refused-"),
	}, exchange)
	require.NoError(t, err)
	msg := p.cc.AcquireMessage(context.Background())
	msg.SetMessage(response)
	msg.SetType(message.Unset)
	p.cc.ProcessReceivedMessage(msg)
}

// The response that refuses a refresh of the registration arrives while the
// observation is deregistered. It has no Observe, but it is verified with the
// exchange of the refresh, so the deregistration does not take it: it gets its
// own response.
func TestTCPOSCORERefusalOfRefreshDoesNotAnswerDeregistration(t *testing.T) {
	for _, tt := range []struct {
		name    string
		newPeer func(t *testing.T) *tcpOSCOREObservePeer
		// blocks sends the refusal in blocks, the first of which arrives.
		blocks bool
	}{
		{name: "plain", newPeer: func(t *testing.T) *tcpOSCOREObservePeer { return newTCPOSCOREObservePeer(t) }},
		{name: "context replaced", newPeer: func(t *testing.T) *tcpOSCOREObservePeer {
			return newTCPOSCOREObservePeer(t, func(cfg *Config) {
				// A processor replaces the context of received messages.
				cfg.ProcessReceivedMessage = func(req *pool.Message, cc *Conn, handler config.HandlerFunc[*Conn]) {
					req.SetContext(context.Background())
					cc.ProcessReceivedMessageWithHandler(req, handler)
				}
			})
		}},
		{name: "block-wise", newPeer: func(t *testing.T) *tcpOSCOREObservePeer {
			p, _ := newTCPOSCOREBlockwisePeer(t)
			return p
		}},
		{name: "block-wise in blocks", blocks: true, newPeer: func(t *testing.T) *tcpOSCOREObservePeer {
			p, _ := newTCPOSCOREBlockwisePeer(t)
			return p
		}},
	} {
		for _, with := range []struct {
			name       string
			deregister deregisterFunc
		}{{"Do", deregisterWithDo}, {"Cancel", deregisterWithCancel}} {
			t.Run(tt.name+"/"+with.name, func(t *testing.T) {
				p := tt.newPeer(t)
				obs := p.observeWith(t, func(*pool.Message) {})
				refreshed := p.refresh(t)
				ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
				defer cancel()
				wait := with.deregister(ctx, t, p, obs)
				_, exchange := p.request(t)
				var options message.Options
				if tt.blocks {
					options = block2Options(t, true)
				}
				p.refuse(t, refreshed, options)
				p.requireNoFrame(t, "the refusal was continued")
				msg, err := p.lateResponse(exchange, deregisteredBody, nil)
				require.NoError(t, err)
				p.cc.ProcessReceivedMessage(msg)
				wait(t, deregisteredBody)
			})
		}
	}
}

// The deregistration does not take the refusal of the refresh either when that
// was verified before the deregistration was sent and is handled after it, or
// when the response to the deregistration comes in blocks.
func TestTCPOSCOREDeregistrationAfterRefusalOfRefreshGetsItsResponse(t *testing.T) {
	for _, tt := range []struct {
		name string
		// early verifies the refusal before the deregistration is sent,
		// otherwise the response to the deregistration comes in blocks.
		early      bool
		deregister deregisterFunc
	}{
		{"refusal verified before, Do", true, deregisterWithDo},
		{"refusal verified before, Cancel", true, deregisterWithCancel},
		{"response in blocks, Do", false, deregisterWithDo},
		{"response in blocks, Cancel", false, deregisterWithCancel},
	} {
		t.Run(tt.name, func(t *testing.T) {
			p, _, hold, held := newTCPOSCOREHoldingBlockwisePeer(t)
			obs := p.observe(t)
			refreshed := p.refresh(t)
			if tt.early {
				hold.Store(true)
				p.refuse(t, refreshed, nil)
				hold.Store(false)
			}
			ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
			defer cancel()
			wait := tt.deregister(ctx, t, p, obs)
			_, exchange := p.request(t)
			if tt.early {
				p.cc.ProcessReceivedMessageWithHandler(<-held, p.cc.handle)
				msg, err := p.lateResponse(exchange, deregisteredBody, nil)
				require.NoError(t, err)
				p.cc.ProcessReceivedMessage(msg)
				wait(t, deregisteredBody)
				return
			}
			p.refuse(t, refreshed, nil)
			p.dispatchBlock(t, exchange, deregisteredBlock, 0, true)
			p.dispatchBlock(t, p.requestBlock(t, 1), deregisteredBlock, 1, true)
			p.dispatchBlock(t, p.requestBlock(t, 2), deregisteredBody, 2, false)
			wait(t, deregisteredBlock+deregisteredBlock+deregisteredBody)
		})
	}
}

// The refresh of a FETCH observation is sent in Block1 blocks, and so is the
// deregistration by Cancel. The refusal of the refresh, whenever it arrives,
// neither ends that upload nor answers the deregistration.
func TestTCPOSCORERefusalOfRefreshKeepsUploadOfDeregistration(t *testing.T) {
	for uploaded := range int64(3) {
		t.Run(fmt.Sprintf("block %d", uploaded), func(t *testing.T) {
			p, _ := newTCPOSCOREBlockwisePeer(t)
			obs := p.observeFetch(t)
			upload := func(exchange oscore.Exchange, from, to int64) oscore.Exchange {
				for num := from; num < to; num++ {
					p.cc.ProcessReceivedMessage(p.lateContinue(t, exchange, num))
					exchange = p.uploadBlock(t, num+1)
				}
				return exchange
			}
			refreshed := upload(p.refresh(t, func(req *pool.Message) {
				req.SetCode(codes.FETCH)
				req.SetContentFormat(message.TextPlain)
				req.SetBody(strings.NewReader(strings.Repeat("x", 40)))
			}), 0, 2)
			ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
			defer cancel()
			wait := deregisterWithCancel(ctx, t, p, obs)
			exchange := upload(p.uploadBlock(t, 0), 0, uploaded)
			p.refuse(t, refreshed, nil)
			exchange = upload(exchange, uploaded, 2)
			msg, err := p.lateResponse(exchange, deregisteredBody, nil)
			require.NoError(t, err)
			p.cc.ProcessReceivedMessage(msg)
			wait(t, deregisteredBody)
		})
	}
}

// The rest of the response that refuses the refresh is requested before the
// deregistration is sent, and handled after it. It does not answer the
// deregistration either.
func TestTCPOSCORERestOfRefusalOfRefreshDoesNotAnswerDeregistration(t *testing.T) {
	for name, deregister := range map[string]deregisterFunc{"Do": deregisterWithDo, "Cancel": deregisterWithCancel} {
		t.Run(name, func(t *testing.T) {
			p, _, hold, held := newTCPOSCOREHoldingBlockwisePeer(t)
			obs := p.observe(t)
			p.refuse(t, p.refresh(t), block2Options(t, true))
			rest := p.holdLateResponse(t, hold, held, p.requestBlock1(t), "REFUSED", blockNOptions(t, 1, false))
			ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
			defer cancel()
			wait := deregister(ctx, t, p, obs)
			_, exchange := p.request(t)
			p.cc.ProcessReceivedMessageWithHandler(rest, p.cc.handle)
			msg, err := p.lateResponse(exchange, deregisteredBody, nil)
			require.NoError(t, err)
			p.cc.ProcessReceivedMessage(msg)
			wait(t, deregisteredBody)
		})
	}
}

// Once the refresh was accepted, a response without Observe is the final one of
// the observation, and completes the deregistration, as without a refresh.
func TestTCPOSCOREFinalResponseAfterAcceptedRefreshCompletesDeregistration(t *testing.T) {
	p := newTCPOSCOREObservePeer(t)
	obs := p.observe(t)
	refreshed := p.refresh(t)
	p.respond(t, refreshed, codes.Content, true)
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	wait := deregisterWithDo(ctx, t, p, obs)
	p.request(t)
	msg, err := p.lateResponse(refreshed, "final", nil)
	require.NoError(t, err)
	p.cc.ProcessReceivedMessage(msg)
	wait(t, "final")
}

// Without a deregistration the refusal of a refresh ends the observation.
func TestTCPOSCORERefusalOfRefreshEndsObservation(t *testing.T) {
	p := newTCPOSCOREObservePeer(t)
	obs := p.observe(t)
	p.refuse(t, p.refresh(t), nil)
	require.Eventually(t, obs.Canceled, time.Second, time.Millisecond)
}
