package client

import (
	"context"
	"testing"
	"time"

	"github.com/plgd-dev/go-coap/v3/message"
	"github.com/plgd-dev/go-coap/v3/net/oscore"
	"github.com/stretchr/testify/require"
)

// sendDeregisteredBlock sends block num of a response to exchange, a
// deregistration, that has three blocks.
func (p *oscoreObservePeer) sendDeregisteredBlock(t *testing.T, exchange oscore.Exchange, typ message.Type, num int64) {
	t.Helper()
	payload := canceledBlock
	if num == 2 {
		payload = deregistered
	}
	options := blockOptions(t, message.QBlock2, num, num < 2, 2*len(canceledBlock)+len(deregistered))
	p.process(t, p.protect(t, exchange, typ, options, payload))
}

// All payloads of a Q-Block2 response to a deregistration are verified with
// its exchange, in any order, and it is then kept until it expires.
func TestOSCOREDeregistrationResponseInQBlock2Payloads(t *testing.T) {
	for name, order := range map[string][]int64{"in order": {0, 1, 2}, "last first": {2, 0, 1}} {
		t.Run(name, func(t *testing.T) {
			forEachDeregistration(t, func(t *testing.T, deregister deregisterFunc, typ message.Type) {
				p := newOSCOREObservePeer(t, withQBlockwise)
				wait := deregister(t, p)
				request, exchange := p.request(t)
				require.True(t, request.Options.HasOption(message.QBlock2))
				for _, num := range order {
					p.sendDeregisteredBlock(t, exchange, typ, num)
					require.True(t, p.cc.requiresOSCOREResponse(p.token))
				}
				wait(t, canceledBlock+canceledBlock+deregistered)
				p.requireNoErrors(t)

				p.cc.observationHandler.ForgetObservation(p.token)
				p.cc.expireOSCORERequests(time.Now().Add(ExchangeLifetime + time.Second))
				require.False(t, p.cc.requiresOSCOREResponse(p.token))
				require.Empty(t, p.cc.oscoreExchanges)
			})
		})
	}
}

// A response in one Q-Block2 payload is complete: the exchange is not kept.
func TestOSCOREDeregistrationResponseInOneQBlock2Payload(t *testing.T) {
	p := newOSCOREObservePeer(t, withQBlockwise)
	wait := deregisterWithCancel(t, p)
	_, exchange := p.request(t)
	p.process(t, p.protect(t, exchange, message.NonConfirmable, blockOptions(t, message.QBlock2, 0, false, len(deregistered)), deregistered))
	wait(t, deregistered)
	p.cc.oscoreMu.Lock()
	defer p.cc.oscoreMu.Unlock()
	require.Empty(t, p.cc.oscoreExchanges)
}

// A deregistration that was answered in part and given up is repeated, and gets
// the whole response to it.
func TestOSCORERepeatedDeregistrationGetsQBlock2Payloads(t *testing.T) {
	p := newOSCOREObservePeer(t, withQBlockwise)
	ctx, giveUp := context.WithCancel(context.Background())
	canceled := make(chan error, 1)
	go func() { canceled <- p.obs.Cancel(ctx) }()
	_, exchange := p.request(t)
	p.sendDeregisteredBlock(t, exchange, message.NonConfirmable, 0)
	giveUp()
	require.ErrorIs(t, <-canceled, context.Canceled)

	wait := deregisterWithCancel(t, p)
	_, exchange = p.request(t)
	for _, num := range []int64{2, 0, 1} {
		p.sendDeregisteredBlock(t, exchange, message.NonConfirmable, num)
	}
	wait(t, "")
	p.requireNoErrors(t)
}
