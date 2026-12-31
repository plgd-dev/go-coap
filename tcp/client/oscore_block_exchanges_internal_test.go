package client

import (
	"bytes"
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/plgd-dev/go-coap/v3/message"
	"github.com/plgd-dev/go-coap/v3/message/codes"
	"github.com/plgd-dev/go-coap/v3/message/pool"
	"github.com/plgd-dev/go-coap/v3/net/oscore"
	"github.com/stretchr/testify/require"
)

// respondWith passes cc a protected response to exchange with options.
func (p *tcpOSCOREObservePeer) respondWith(t *testing.T, exchange oscore.Exchange, code codes.Code, options message.Options, payload []byte) {
	t.Helper()
	response, err := p.server.ProtectResponseWithPartialIV(message.Message{
		Code: code, Token: p.token, Options: options, Payload: payload,
	}, exchange)
	require.NoError(t, err)
	msg := p.cc.AcquireMessage(context.Background())
	msg.SetMessage(response)
	p.cc.ProcessReceivedMessage(msg)
}

func (p *tcpOSCOREObservePeer) requirePlaintextRefused(t *testing.T) {
	t.Helper()
	plaintext := pool.NewMessage(context.Background())
	plaintext.SetMessage(message.Message{Code: codes.Content, Token: p.token})
	require.ErrorIs(t, p.cc.unprotectResponse(plaintext), oscore.ErrOSCORERequired)
}

// withObserve returns options after an Observe option if observe is set.
func withObserve(options message.Options, observe bool) message.Options {
	if !observe {
		return options
	}
	return append(message.Options{{ID: message.Observe}}, options...)
}

// The peer decides how many blocks an upload is sent in. The connection keeps
// the OSCORE state of the current block only, and the token goes on to require
// a protected response.
func TestTCPOSCOREUploadKeepsStateOfCurrentBlockOnly(t *testing.T) {
	const noObserve = -1
	do := func(p *tcpOSCOREObservePeer, req *pool.Message, blocks *tcpOSCOREBlockwiseConsumer) {
		// As Conn.do, with a consumer that the test can look into.
		req.SetContext(context.WithValue(req.Context(), tcpOSCOREBlockwiseConsumerKey{}, blocks))
		_, _ = p.cc.blockWise.Do(req, p.cc.blockwiseSZX, p.cc.session.maxMessageSize, p.cc.RemoteAddr(), p.cc.doInternal)
	}
	doObserve := func(p *tcpOSCOREObservePeer, req *pool.Message, _ *tcpOSCOREBlockwiseConsumer) {
		_, _ = p.cc.DoObserve(req, func(*pool.Message) {})
	}
	write := func(p *tcpOSCOREObservePeer, req *pool.Message, _ *tcpOSCOREBlockwiseConsumer) {
		_ = p.cc.WriteMessage(req)
	}
	for _, tc := range []struct {
		name    string
		send    func(*tcpOSCOREObservePeer, *pool.Message, *tcpOSCOREBlockwiseConsumer)
		code    codes.Code
		observe int
		// ackObserve gives each acknowledgement an Observe option.
		ackObserve bool
		// block2 answers each block with a block of a response, so that the
		// exchange of its continuation replaces that of the block.
		block2 bool
	}{
		{name: "Do", send: do, code: codes.PUT, observe: noObserve},
		{name: "Do registration, acknowledged with Observe", send: do, code: codes.FETCH, ackObserve: true},
		{name: "Do registration, block of a response", send: do, code: codes.FETCH, block2: true},
		{name: "Do deregistration, acknowledged with Observe", send: do, code: codes.FETCH, observe: 1, ackObserve: true},
		{name: "DoObserve", send: doObserve, code: codes.FETCH},
		{name: "DoObserve, acknowledged with Observe", send: doObserve, code: codes.FETCH, ackObserve: true},
		{name: "WriteMessage, acknowledged with Observe", send: write, code: codes.FETCH, ackObserve: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p, _ := newTCPOSCOREBlockwisePeer(t)
			if tc.observe == 1 {
				p.observe(t)
			}
			ctx, cancel := context.WithCancel(context.Background())
			req := p.cc.AcquireMessage(ctx)
			req.SetCode(tc.code)
			req.SetToken(p.token)
			req.SetBody(bytes.NewReader(make([]byte, 64)))
			if tc.observe != noObserve {
				req.SetObserve(uint32(tc.observe))
			}
			blocks := &tcpOSCOREBlockwiseConsumer{}
			done := make(chan struct{})
			go func() {
				defer close(done)
				tc.send(p, req, blocks)
			}()
			t.Cleanup(func() {
				cancel()
				<-done
			})

			for num := range int64(20) {
				request, exchange := p.request(t)
				require.True(t, request.Options.HasOption(message.Block1))
				if tc.observe == 1 {
					exchange = p.registration
				}
				if tc.block2 {
					// Its continuation keeps the token.
					p.respondWith(t, exchange, codes.ResponseClassMin, blockNOptions(t, num, true), make([]byte, 16))
					request, exchange = p.request(t)
					require.True(t, request.Options.HasOption(message.Block2))
				}
				// The acknowledgement of block 0 asks for the next block again.
				p.respondWith(t, exchange, codes.Continue, withObserve(block1Options(t, 0), tc.ackObserve), nil)
			}
			// Written once the state of the block is recorded.
			p.request(t)

			// The current block, the one before if its writer was late to
			// record it, and the registration that a deregistration ends.
			const limit = 3
			require.LessOrEqual(t, len(blocks.snapshot()[string(p.token)]), limit)
			p.cc.oscoreMu.Lock()
			requirements, owners := len(p.cc.oscoreRequiredResponses[string(p.token)]), len(p.cc.oscoreRegistrationOwners[string(p.token)])
			p.cc.oscoreMu.Unlock()
			require.LessOrEqual(t, requirements, limit)
			require.LessOrEqual(t, owners, limit)
			p.requirePlaintextRefused(t)
		})
	}
}

// A refresh does not take the requirement of the observation with it when it
// ends without an answer to the registration.
func TestTCPOSCORERefreshKeepsRequirementOfObservation(t *testing.T) {
	p, _ := newTCPOSCOREBlockwisePeer(t)
	p.observe(t)
	registration, ok := p.exchange(t)
	require.True(t, ok)
	ctx, cancel := context.WithCancel(context.Background())
	req, err := p.cc.NewGetRequest(ctx, "/owned")
	require.NoError(t, err)
	defer p.cc.ReleaseMessage(req)
	req.SetObserve(0)
	done := make(chan error, 1)
	go func() {
		_, doErr := p.cc.Do(req)
		done <- doErr
	}()
	p.request(t)
	cancel()
	require.ErrorIs(t, <-done, context.Canceled)
	p.cc.oscoreMu.Lock()
	defer p.cc.oscoreMu.Unlock()
	require.Contains(t, p.cc.oscoreRequiredResponses[string(p.token)], registration.exchange)
}

// A block whose writer is late to record it does not drop the state of the
// later one, which verifies the next response.
func TestTCPOSCORELateBlockKeepsStateOfCurrentBlock(t *testing.T) {
	for _, deregistration := range []bool{false, true} {
		t.Run(fmt.Sprintf("deregistration %v", deregistration), func(t *testing.T) {
			p, _ := newTCPOSCOREBlockwisePeer(t)
			key := string(p.token)
			protect := func() oscore.Exchange {
				_, _, exchange, err := p.cc.oscoreProcessor.ProtectRequestWithContext(message.Message{Code: codes.PUT, Token: p.token})
				require.NoError(t, err)
				p.cc.oscoreRequiredResponses.Add(key, exchange, time.Time{})
				return exchange
			}
			late, current := protect(), protect()
			entry := tcpOSCOREExchange{exchange: current}
			if deregistration {
				entry = tcpOSCOREExchange{exchange: protect(), cancelExchange: current}
			}
			p.cc.oscoreExchanges[key] = entry
			blocks := &tcpOSCOREBlockwiseConsumer{}
			blocks.retain(key, current)

			p.cc.completeTCPOSCOREWrite(key, late, time.Time{}, blocks)
			require.Contains(t, p.cc.oscoreRequiredResponses[key], current)
			require.Contains(t, blocks.snapshot()[key], current)
		})
	}
}
