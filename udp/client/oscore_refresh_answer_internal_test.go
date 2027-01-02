package client

import (
	"bytes"
	"context"
	"strings"
	"testing"
	"time"

	"github.com/plgd-dev/go-coap/v3/message"
	"github.com/plgd-dev/go-coap/v3/message/codes"
	"github.com/plgd-dev/go-coap/v3/message/pool"
	"github.com/plgd-dev/go-coap/v3/net/blockwise"
	"github.com/plgd-dev/go-coap/v3/net/oscore"
	"github.com/plgd-dev/go-coap/v3/options/config"
	"github.com/plgd-dev/go-coap/v3/udp/coder"
	"github.com/stretchr/testify/require"
)

const (
	// refusedRest is the second block of a refusal of a refresh.
	refusedRest = "REFUSED"
	// deregistered is the response to a deregistration.
	deregistered = "DEREGISTERED"
)

// refresh sends the registration of the observation of p again, changed by set,
// and returns its exchange. The request is acknowledged with an Empty ACK.
func (p *oscoreObservePeer) refresh(t *testing.T, set ...func(req *pool.Message)) oscore.Exchange {
	t.Helper()
	// The rest of a request in blocks is sent after refresh returned.
	req, err := p.cc.NewObserveRequest(context.Background(), "/owned")
	require.NoError(t, err)
	defer p.cc.ReleaseMessage(req)
	req.SetToken(p.token)
	for _, f := range set {
		f(req)
	}
	written := make(chan error, 1)
	go func() { written <- p.cc.WriteMessage(req) }()
	request, exchange := p.request(t)
	observe, err := request.Options.Observe()
	require.NoError(t, err)
	require.Zero(t, observe)
	require.NoError(t, <-written)
	return exchange
}

// refreshUpload is refresh with a FETCH request that is sent in three Block1
// blocks. It returns the exchange of the last one.
func (p *oscoreObservePeer) refreshUpload(t *testing.T) oscore.Exchange {
	t.Helper()
	exchange := p.refresh(t, func(req *pool.Message) {
		req.SetCode(codes.FETCH)
		req.SetContentFormat(message.TextPlain)
		req.SetBody(strings.NewReader(strings.Repeat("x", 40)))
	})
	for num := range int64(2) {
		value, err := blockwise.EncodeBlockOption(blockwise.SZX16, num, true)
		require.NoError(t, err)
		acknowledged := pool.NewMessage(context.Background())
		acknowledged.SetOptionUint32(message.Block1, value)
		p.process(t, p.respond(t, exchange, codes.Continue, message.NonConfirmable, acknowledged.Options(), ""))
		var request message.Message
		request, exchange = p.request(t)
		value, err = request.Options.GetUint32(message.Block1)
		require.NoError(t, err)
		_, got, _, err := blockwise.DecodeBlockOption(value)
		require.NoError(t, err)
		require.Equal(t, num+1, got)
	}
	return exchange
}

// refuse returns the datagram of a separate response to exchange that refuses
// it: an error without Observe.
func (p *oscoreObservePeer) refuse(t *testing.T, exchange oscore.Exchange, typ message.Type, options message.Options, payload string) []byte {
	t.Helper()
	return p.respond(t, exchange, codes.NotFound, typ, options, payload)
}

// respond returns the datagram of a separate response to exchange.
func (p *oscoreObservePeer) respond(
	t *testing.T, exchange oscore.Exchange, code codes.Code, typ message.Type, options message.Options, payload string,
) []byte {
	t.Helper()
	p.messageID++
	protected, err := p.server.ProtectResponseWithPartialIV(message.Message{
		Code: code, Type: typ, MessageID: p.messageID, Token: p.token, Options: options, Payload: []byte(payload),
	}, exchange)
	require.NoError(t, err)
	wire := pool.NewMessage(context.Background())
	wire.SetMessage(protected)
	data, err := wire.MarshalWithEncoder(coder.DefaultCoder)
	require.NoError(t, err)
	return data
}

// requireNoErrors requires that nothing was reported, and that the connection
// is open. A confirmable response that came too late for a canceled observation
// is rejected with a Reset.
func (p *oscoreObservePeer) requireNoErrors(t *testing.T) {
	t.Helper()
	require.NoError(t, p.cc.Context().Err(), "the connection was closed")
	require.Empty(t, p.errors())
}

// blockOptions returns the options of block num of a body of size bytes in
// blocks of 16 bytes, with the block option id.
func blockOptions(t *testing.T, id message.OptionID, num int64, more bool, size int) message.Options {
	t.Helper()
	encode := blockwise.EncodeBlockOption
	if id == message.QBlock2 {
		encode = blockwise.EncodeQBlockOption
	}
	value, err := encode(blockwise.SZX16, num, more)
	require.NoError(t, err)
	msg := pool.NewMessage(context.Background())
	msg.SetOptionUint32(id, value)
	if id == message.QBlock2 {
		msg.SetOptionUint32(message.Size2, uint32(size))
		msg.SetOptionBytes(message.ETag, []byte("etag"))
	}
	return msg.Options()
}

// outerBlocks returns datagram, a protected response, in two blocks. They do
// not repeat Observe, which is not protected outside of the ciphertext.
func (p *oscoreObservePeer) outerBlocks(t *testing.T, datagram []byte) [][]byte {
	t.Helper()
	whole := pool.NewMessage(context.Background())
	_, err := whole.UnmarshalWithDecoder(coder.DefaultCoder, datagram)
	require.NoError(t, err)
	whole.Remove(message.Observe)
	body, err := whole.ReadBody()
	require.NoError(t, err)
	size := int(blockwise.SZX64.Size())
	require.Greater(t, len(body), size)
	blocks := make([][]byte, 0, 2)
	for num, payload := range [][]byte{body[:size], body[size:]} {
		value, err := blockwise.EncodeBlockOption(blockwise.SZX64, int64(num), num == 0)
		require.NoError(t, err)
		whole.SetOptionUint32(message.Block2, value)
		p.messageID++
		whole.SetMessageID(p.messageID)
		whole.SetBody(bytes.NewReader(payload))
		data, err := whole.MarshalWithEncoder(coder.DefaultCoder)
		require.NoError(t, err)
		blocks = append(blocks, bytes.Clone(data))
	}
	return blocks
}

// waitAnswered waits until the exchange of the refresh got its final response.
// A response in outer blocks is verified by the goroutine that handles its last
// block, after process returned.
func (p *oscoreObservePeer) waitAnswered(t *testing.T) {
	t.Helper()
	require.Eventually(t, func() bool {
		p.cc.oscoreMu.Lock()
		defer p.cc.oscoreMu.Unlock()
		return p.cc.oscoreExchanges[oscore.ExchangeTrackerKey(p.token)].answered
	}, 10*time.Second, time.Millisecond, "the refusal of the refresh was not handled")
}

func withoutBlockwise(cfg *Config) { cfg.BlockwiseEnable = false }

func withOuterBlockwise(cfg *Config) {
	cfg.OSCOREOuterBlockwise = true
	// A protected request fits in one block.
	cfg.BlockwiseSZX = blockwise.SZX64
}

func withQBlockwise(cfg *Config) { cfg.QBlockwiseMode = blockwise.QBlockwiseOnly }

// withNewContext lets a processor replace the context of received messages.
func withNewContext(cfg *Config) {
	cfg.ProcessReceivedMessage = func(req *pool.Message, cc *Conn, handler config.HandlerFunc[*Conn]) {
		req.SetContext(context.Background())
		cc.ProcessReceivedMessageWithHandler(req, handler)
	}
}

// The separate response that refuses a refresh of the registration arrives
// while the observation is deregistered. It has neither Observe nor a message
// ID that the client knows, but it is verified with the exchange of the
// refresh, so the deregistration does not take it: it gets its own response.
func TestOSCORESeparateRefusalOfRefreshDoesNotAnswerDeregistration(t *testing.T) {
	whole := func(t *testing.T, p *oscoreObservePeer, refreshed oscore.Exchange, typ message.Type) {
		t.Helper()
		p.process(t, p.refuse(t, refreshed, typ, nil, finalBlock))
	}
	for _, tt := range []struct {
		name      string
		configure func(*Config)
		refuse    func(t *testing.T, p *oscoreObservePeer, refreshed oscore.Exchange, typ message.Type)
		// qBlock2 sends the response to the deregistration with Q-Block2.
		qBlock2 bool
	}{
		{name: "plain", configure: withoutBlockwise, refuse: whole},
		{name: "context replaced", configure: withNewContext, refuse: whole},
		{name: "block-wise", refuse: whole},
		{
			name: "block-wise in blocks",
			refuse: func(t *testing.T, p *oscoreObservePeer, refreshed oscore.Exchange, typ message.Type) {
				p.process(t, p.refuse(t, refreshed, typ, blockOptions(t, message.Block2, 0, true, len(finalBlock+refusedRest)), finalBlock))
			},
		},
		{name: "outer block-wise", configure: withOuterBlockwise, refuse: whole},
		{
			name: "outer block-wise in blocks", configure: withOuterBlockwise,
			refuse: func(t *testing.T, p *oscoreObservePeer, refreshed oscore.Exchange, typ message.Type) {
				blocks := p.outerBlocks(t, p.refuse(t, refreshed, typ, nil, strings.Repeat("r", 80)))
				p.process(t, blocks[0])
				wire := receiveWrite(t, p.exchangeHarness)
				for wire.Code() == codes.Empty {
					wire = receiveWrite(t, p.exchangeHarness)
				}
				require.True(t, wire.HasOption(message.Block2), "the rest of the refusal was not requested")
				p.process(t, blocks[1])
				p.waitAnswered(t)
			},
		},
		{name: "Q-Block", configure: withQBlockwise, refuse: whole, qBlock2: true},
		{
			name: "Q-Block in blocks", configure: withQBlockwise, qBlock2: true,
			refuse: func(t *testing.T, p *oscoreObservePeer, refreshed oscore.Exchange, typ message.Type) {
				p.process(t, p.refuse(t, refreshed, typ, blockOptions(t, message.QBlock2, 0, true, len(finalBlock+refusedRest)), finalBlock))
				p.process(t, p.refuse(t, refreshed, typ, blockOptions(t, message.QBlock2, 1, false, len(finalBlock+refusedRest)), refusedRest))
			},
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			forEachDeregistration(t, func(t *testing.T, deregister deregisterFunc, typ message.Type) {
				var configure []func(*Config)
				if tt.configure != nil {
					configure = append(configure, tt.configure)
				}
				p := newOSCOREObservePeer(t, configure...)
				refreshed := p.refresh(t, func(req *pool.Message) {
					if !tt.qBlock2 {
						return
					}
					value, err := blockwise.EncodeQBlockOption(blockwise.SZX16, 0, true)
					require.NoError(t, err)
					req.SetOptionUint32(message.QBlock2, value)
				})
				wait := deregister(t, p)
				request, exchange := p.request(t)
				require.Equal(t, tt.qBlock2, request.Options.HasOption(message.QBlock2))
				tt.refuse(t, p, refreshed, typ)
				// Give a wrong response time to end the deregistration.
				time.Sleep(20 * time.Millisecond)
				var options message.Options
				if tt.qBlock2 {
					options = blockOptions(t, message.QBlock2, 0, false, len(deregistered))
				}
				p.process(t, p.protect(t, exchange, typ, options, deregistered))
				wait(t, deregistered)
				p.requireNoErrors(t)
			})
		})
	}
}

// The deregistration does not take the refusal of the refresh either when that
// was verified before the deregistration was sent and is handled after it, when
// the response to the deregistration comes in blocks, or when the refresh was
// sent in blocks.
func TestOSCOREDeregistrationAfterRefusalOfRefreshGetsItsResponse(t *testing.T) {
	for _, tt := range []struct {
		name string
		// early verifies the refusal before the deregistration is sent.
		early bool
		// blocks sends the response to the deregistration in blocks.
		blocks  bool
		refresh func(p *oscoreObservePeer, t *testing.T) oscore.Exchange
	}{
		{name: "refusal verified before", early: true},
		{name: "response in blocks", blocks: true},
		{name: "refresh in blocks", refresh: (*oscoreObservePeer).refreshUpload},
	} {
		t.Run(tt.name, func(t *testing.T) {
			forEachDeregistration(t, func(t *testing.T, deregister deregisterFunc, typ message.Type) {
				p := newOSCOREObservePeer(t)
				var refreshed oscore.Exchange
				if tt.refresh != nil {
					refreshed = tt.refresh(p, t)
				} else {
					refreshed = p.refresh(t)
				}
				refusal := p.refuse(t, refreshed, typ, nil, refusedRest)
				var handle func()
				if tt.early {
					handle = p.verify(t, refusal)
				}
				wait := deregister(t, p)
				_, exchange := p.request(t)
				if !tt.early {
					handle = p.verify(t, refusal)
				}
				handle()
				body := deregistered
				if tt.blocks {
					p.process(t, p.block(t, exchange, typ, canceledBlock, 0, true))
					p.process(t, p.block(t, p.requestBlock(t, 1), typ, canceledBlock, 1, true))
					p.process(t, p.block(t, p.requestBlock(t, 2), typ, deregistered, 2, false))
					body = canceledBlock + canceledBlock + deregistered
				} else {
					p.process(t, p.protect(t, exchange, typ, nil, deregistered))
				}
				wait(t, body)
				p.requireNoErrors(t)
			})
		})
	}
}

// The rest of the response that refuses the refresh is requested before the
// deregistration is sent, and arrives after it. It is verified with the
// exchange of that request, and does not answer the deregistration either.
func TestOSCORERestOfRefusalOfRefreshDoesNotAnswerDeregistration(t *testing.T) {
	forEachDeregistration(t, func(t *testing.T, deregister deregisterFunc, typ message.Type) {
		p := newOSCOREObservePeer(t)
		refreshed := p.refresh(t)
		p.process(t, p.refuse(t, refreshed, typ, blockOptions(t, message.Block2, 0, true, len(finalBlock+refusedRest)), finalBlock))
		rest := p.verify(t, p.refuse(t, p.requestBlock(t, 1), typ, blockOptions(t, message.Block2, 1, false, len(finalBlock+refusedRest)), refusedRest))
		wait := deregister(t, p)
		_, exchange := p.request(t)
		rest()
		time.Sleep(20 * time.Millisecond)
		p.process(t, p.protect(t, exchange, typ, nil, deregistered))
		wait(t, deregistered)
		p.requireNoErrors(t)
	})
}

// The type and the message ID of a protected response are not protected. The
// refusal of the refresh does not answer the deregistration either when it
// comes in an acknowledgement of that.
func TestOSCORERefusalOfRefreshInAcknowledgementOfDeregistration(t *testing.T) {
	for name, deregister := range map[string]deregisterFunc{"Do": deregisterWithDo, "Cancel": deregisterWithCancel} {
		t.Run(name, func(t *testing.T) {
			p := newOSCOREObservePeer(t)
			refreshed := p.refresh(t)
			wait := deregister(t, p)
			wire := receiveWrite(t, p.exchangeHarness)
			require.Equal(t, message.Confirmable, wire.Type())
			outer, err := udpPoolMessageToOSCOREMessage(wire)
			require.NoError(t, err)
			_, exchange, err := p.server.UnprotectRequest(outer)
			require.NoError(t, err)
			next := p.messageID
			p.messageID = wire.MessageID() - 1
			p.process(t, p.refuse(t, refreshed, message.Acknowledgement, nil, refusedRest))
			time.Sleep(20 * time.Millisecond)
			p.messageID = next
			p.process(t, p.protect(t, exchange, message.NonConfirmable, nil, deregistered))
			wait(t, deregistered)
			p.requireNoErrors(t)
		})
	}
}

// asAcknowledgement returns datagram, a protected response, with the type and
// the message ID of an acknowledgement of messageID.
func asAcknowledgement(datagram []byte, messageID int32) []byte {
	datagram = bytes.Clone(datagram)
	datagram[0] = datagram[0]&^0x30 | byte(message.Acknowledgement)<<4
	datagram[2], datagram[3] = byte(messageID>>8), byte(messageID)
	return datagram
}

// Neither does a notification: it is verified with the exchange of the
// registration.
func TestOSCORENotificationInAcknowledgementOfDeregistration(t *testing.T) {
	whole := func(t *testing.T, p *oscoreObservePeer, notification []byte, messageID int32) {
		t.Helper()
		p.process(t, asAcknowledgement(notification, messageID))
	}
	for _, tt := range []struct {
		name      string
		configure func(*Config)
		qBlock2   bool
		// early verifies the notification before the deregistration is sent.
		early  bool
		notify func(t *testing.T, p *oscoreObservePeer, notification []byte, messageID int32)
	}{
		{name: "block-wise", notify: whole},
		{name: "no block-wise", configure: withoutBlockwise, notify: whole},
		{name: "context replaced", configure: withNewContext, notify: whole},
		{name: "in a Q-Block2 payload", configure: withQBlockwise, qBlock2: true, notify: whole},
		{name: "verified before", early: true},
		{
			name: "outer block-wise in blocks", configure: withOuterBlockwise,
			notify: func(t *testing.T, p *oscoreObservePeer, notification []byte, messageID int32) {
				t.Helper()
				blocks := p.outerBlocks(t, notification)
				p.process(t, asAcknowledgement(blocks[0], messageID))
				require.True(t, receiveWrite(t, p.exchangeHarness).HasOption(message.Block2), "the rest was not requested")
				p.process(t, blocks[1])
			},
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			var configure []func(*Config)
			if tt.configure != nil {
				configure = append(configure, tt.configure)
			}
			p := newOSCOREObservePeer(t, configure...)
			var options message.Options
			if tt.qBlock2 {
				options = blockOptions(t, message.QBlock2, 0, false, 80)
			}
			options, _, err := options.SetObserve(make([]byte, 4), 3)
			require.NoError(t, err)
			notification := p.protect(t, p.registration, message.NonConfirmable, options, strings.Repeat("n", 80))
			messageID := (p.cc.GetMessageID() + 1) & 0xffff
			var wait func(t *testing.T, body string)
			var wire *pool.Message
			deregister := func() {
				wait = deregisterWithDo(t, p)
				wire = receiveWrite(t, p.exchangeHarness)
			}
			if tt.early {
				// The monitor is called once the notification is verified,
				// and before it is matched by its message ID.
				p.cc.requestMonitor = func(*Conn, *pool.Message) (bool, error) {
					deregister()
					return false, nil
				}
				p.process(t, asAcknowledgement(notification, messageID))
				p.cc.requestMonitor = func(*Conn, *pool.Message) (bool, error) { return false, nil }
			} else {
				deregister()
				tt.notify(t, p, notification, messageID)
			}
			require.Equal(t, message.Confirmable, wire.Type())
			require.Equal(t, messageID, wire.MessageID())
			outer, err := udpPoolMessageToOSCOREMessage(wire)
			require.NoError(t, err)
			_, exchange, err := p.server.UnprotectRequest(outer)
			require.NoError(t, err)
			// Give a wrong response time to end the deregistration.
			time.Sleep(20 * time.Millisecond)
			options = nil
			if tt.qBlock2 {
				options = blockOptions(t, message.QBlock2, 0, false, len(deregistered))
			}
			p.process(t, p.protect(t, exchange, message.NonConfirmable, options, deregistered))
			wait(t, deregistered)
			p.requireNoErrors(t)
		})
	}
}

// Without a deregistration the separate refusal of a refresh ends the
// observation, and is passed to it.
func TestOSCORESeparateRefusalOfRefreshEndsObservation(t *testing.T) {
	for _, typ := range []message.Type{message.NonConfirmable, message.Confirmable} {
		t.Run(typ.String(), func(t *testing.T) {
			p := newOSCOREObservePeer(t)
			p.process(t, p.refuse(t, p.refresh(t), typ, nil, refusedRest))
			p.requireReceived(t, refusedRest)
			require.Eventually(t, p.obs.Canceled, time.Second, time.Millisecond)
			p.requireHealthy(t)
		})
	}
}

// Once the refresh was accepted, a response without Observe is the final one of
// the observation, and completes the deregistration, as without a refresh.
func TestOSCOREFinalResponseAfterAcceptedRefreshCompletesDeregistration(t *testing.T) {
	forEachDeregistration(t, func(t *testing.T, deregister deregisterFunc, typ message.Type) {
		p := newOSCOREObservePeer(t)
		refreshed := p.refresh(t)
		options, _, err := message.Options{}.SetObserve(make([]byte, 4), 3)
		require.NoError(t, err)
		p.process(t, p.protect(t, refreshed, typ, options, "refreshed"))
		p.requireReceived(t, "refreshed")
		wait := deregister(t, p)
		p.request(t)
		p.process(t, p.protect(t, refreshed, typ, nil, "FINAL"))
		wait(t, "FINAL")
		p.requireHealthy(t)
	})
}

// The deregistration is sent again, as the first one was given up. The refusal
// of the refresh answers neither.
func TestOSCORERefusalOfRefreshDoesNotAnswerRepeatedDeregistration(t *testing.T) {
	forEachDeregistration(t, func(t *testing.T, deregister deregisterFunc, typ message.Type) {
		p := newOSCOREObservePeer(t)
		refreshed := p.refresh(t)
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		req, err := p.cc.NewGetRequest(ctx, "/owned")
		require.NoError(t, err)
		defer p.cc.ReleaseMessage(req)
		req.SetToken(p.token)
		req.SetObserve(1)
		done := make(chan error, 1)
		go func() {
			_, errD := p.cc.Do(req)
			done <- errD
		}()
		p.request(t)
		cancel()
		require.ErrorIs(t, <-done, context.Canceled)

		wait := deregister(t, p)
		_, exchange := p.request(t)
		p.process(t, p.refuse(t, refreshed, typ, nil, refusedRest))
		time.Sleep(20 * time.Millisecond)
		p.process(t, p.protect(t, exchange, typ, nil, deregistered))
		wait(t, deregistered)
		p.requireNoErrors(t)
	})
}
