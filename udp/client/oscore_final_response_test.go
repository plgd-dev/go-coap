package client

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"strings"
	"testing"
	"time"

	"github.com/plgd-dev/go-coap/v3/message"
	"github.com/plgd-dev/go-coap/v3/message/codes"
	"github.com/plgd-dev/go-coap/v3/message/pool"
	"github.com/plgd-dev/go-coap/v3/net/blockwise"
	"github.com/plgd-dev/go-coap/v3/net/client"
	"github.com/plgd-dev/go-coap/v3/net/oscore"
	"github.com/plgd-dev/go-coap/v3/options/config"
	"github.com/plgd-dev/go-coap/v3/pkg/sync/atomic"
	"github.com/plgd-dev/go-coap/v3/udp/coder"
	"github.com/stretchr/testify/require"
)

const (
	finalBlock        = "final-final-fina"
	canceledBlock     = "canceled-cancele"
	deregisterTimeout = 2 * time.Second
)

// oscoreObservePeer is the peer of an OSCORE client connection with an
// observation.
type oscoreObservePeer struct {
	*exchangeHarness
	server *oscore.Context
	token  message.Token
	obs    client.Observation
	// registration is the exchange of the registration.
	registration oscore.Exchange
	messageID    int32
	// hold makes received messages wait in held, verified but not handled.
	hold atomic.Bool
	held chan func()
	// dropped gets a value for each request for a block that is not sent.
	dropped chan struct{}
	// received gets the body of each message that an observation gets.
	received chan string
}

func newOSCOREObservePeer(t *testing.T, configure ...func(*Config)) *oscoreObservePeer {
	t.Helper()
	newContext := func(sender, recipient string) *oscore.Context {
		securityContext, err := oscore.NewContext(oscore.ContextConfig{
			UnsafeVolatileSenderSequence: true,
			AcceptReplayStateLoss:        true,
			MasterSecret:                 []byte("UDP OSCORE final response"),
			SenderID:                     []byte(sender),
			RecipientID:                  []byte(recipient),
		})
		require.NoError(t, err)
		return securityContext
	}
	processor, err := oscore.NewProcessor(oscore.ProcessorConfig{Contexts: []*oscore.Context{newContext("client", "server")}})
	require.NoError(t, err)
	p := &oscoreObservePeer{
		exchangeHarness: &exchangeHarness{session: newGatedSession()},
		server:          newContext("server", "client"),
		messageID:       5000,
		held:            make(chan func(), 4),
		dropped:         make(chan struct{}, 4),
		received:        make(chan string, 8),
	}
	cfg := DefaultConfig
	cfg.OSCORE = processor
	cfg.BlockwiseEnable = true
	cfg.BlockwiseSZX = blockwise.SZX16
	cfg.Errors = func(err error) {
		p.errsMu.Lock()
		defer p.errsMu.Unlock()
		p.errs = append(p.errs, err)
	}
	cfg.Debug = func(format string, _ ...any) {
		if strings.HasPrefix(format, "udp: Block2 continuation dropped") {
			p.dropped <- struct{}{}
		}
	}
	cfg.ProcessReceivedMessage = func(req *pool.Message, cc *Conn, handler config.HandlerFunc[*Conn]) {
		if p.hold.Load() {
			p.held <- func() { cc.ProcessReceivedMessageWithHandler(req, handler) }
			return
		}
		cc.ProcessReceivedMessageWithHandler(req, handler)
	}
	for _, c := range configure {
		c(&cfg)
	}
	var opts []Option
	if cfg.BlockwiseEnable {
		opts = append(opts, WithBlockWise(func(cc *Conn) *blockwise.BlockWise[*Conn] {
			return blockwise.New(cc, time.Minute, cfg.Errors, func(token message.Token) (*pool.Message, bool) {
				return cc.GetObservationRequest(token)
			})
		}))
	}
	p.cc = NewConnWithOpts(p.session, &cfg, opts...)
	t.Cleanup(func() { _ = p.session.Close() })

	type result struct {
		obs client.Observation
		err error
	}
	registered := make(chan result, 1)
	go func() {
		obs, errO := p.cc.Observe(context.Background(), "/owned", p.receive)
		registered <- result{obs: obs, err: errO}
	}()
	var request message.Message
	request, p.registration = p.request(t)
	p.token = bytes.Clone(request.Token)
	options, _, err := message.Options{}.SetObserve(make([]byte, 4), 2)
	require.NoError(t, err)
	p.process(t, p.protect(t, p.registration, message.NonConfirmable, options, "state"))
	r := <-registered
	require.NoError(t, r.err)
	p.obs = r.obs
	p.requireReceived(t, "state")
	return p
}

// receive is the handler of the observations. It must not block.
func (p *oscoreObservePeer) receive(n *pool.Message) {
	body, err := n.ReadBody()
	if err != nil {
		body = []byte(err.Error())
	}
	select {
	case p.received <- string(body):
	default:
	}
}

// requireReceived requires that the next message an observation gets has body.
func (p *oscoreObservePeer) requireReceived(t *testing.T, body string) {
	t.Helper()
	select {
	case got := <-p.received:
		require.Equal(t, body, got)
	case <-time.After(time.Second):
		require.FailNow(t, "the observation received nothing", "%v", p.errors())
	}
}

// request returns the next request of the client, acknowledged when it is
// confirmable, and its exchange.
func (p *oscoreObservePeer) request(t *testing.T) (message.Message, oscore.Exchange) {
	t.Helper()
	wire := receiveWrite(t, p.exchangeHarness)
	for wire.Code() == codes.Empty {
		wire = receiveWrite(t, p.exchangeHarness)
	}
	outer, err := udpPoolMessageToOSCOREMessage(wire)
	require.NoError(t, err)
	request, exchange, err := p.server.UnprotectRequest(outer)
	require.NoError(t, err)
	if wire.Type() == message.Confirmable {
		ack := pool.NewMessage(context.Background())
		ack.SetCode(codes.Empty)
		ack.SetType(message.Acknowledgement)
		ack.SetMessageID(wire.MessageID())
		data, err := ack.MarshalWithEncoder(coder.DefaultCoder)
		require.NoError(t, err)
		p.process(t, data)
	}
	return request, exchange
}

// requestBlock returns the exchange of the request for block want.
func (p *oscoreObservePeer) requestBlock(t *testing.T, want int64) oscore.Exchange {
	t.Helper()
	request, exchange := p.request(t)
	value, err := request.Options.GetUint32(message.Block2)
	require.NoError(t, err, "no block was requested")
	_, num, _, err := blockwise.DecodeBlockOption(value)
	require.NoError(t, err)
	require.Equal(t, want, num)
	return exchange
}

func (p *oscoreObservePeer) protect(t *testing.T, exchange oscore.Exchange, typ message.Type, options message.Options, payload string) []byte {
	t.Helper()
	p.messageID++
	protected, err := p.server.ProtectResponseWithPartialIV(message.Message{
		Code: codes.Content, Type: typ, MessageID: p.messageID, Token: p.token, Options: options, Payload: []byte(payload),
	}, exchange)
	require.NoError(t, err)
	wire := pool.NewMessage(context.Background())
	wire.SetMessage(protected)
	data, err := wire.MarshalWithEncoder(coder.DefaultCoder)
	require.NoError(t, err)
	return bytes.Clone(data)
}

// block returns the datagram of block num of a response to exchange.
func (p *oscoreObservePeer) block(t *testing.T, exchange oscore.Exchange, typ message.Type, payload string, num int64, more bool) []byte {
	t.Helper()
	value, err := blockwise.EncodeBlockOption(blockwise.SZX16, num, more)
	require.NoError(t, err)
	options, _, err := message.Options{}.SetUint32(make([]byte, 4), message.Block2, value)
	require.NoError(t, err)
	return p.protect(t, exchange, typ, options, payload)
}

func (p *oscoreObservePeer) process(t *testing.T, datagram []byte) {
	t.Helper()
	require.NoError(t, p.cc.Process(nil, bytes.Clone(datagram)))
}

// verify processes datagram up to its handling, which the returned function
// does.
func (p *oscoreObservePeer) verify(t *testing.T, datagram []byte) (handle func()) {
	t.Helper()
	p.hold.Store(true)
	defer p.hold.Store(false)
	p.process(t, datagram)
	return receiveFunc(t, p.held, "the response was not verified")
}

func receiveFunc(t *testing.T, funcs <-chan func(), failure string) func() {
	t.Helper()
	select {
	case f := <-funcs:
		return f
	case <-time.After(time.Second):
		require.FailNow(t, failure)
		return nil
	}
}

// countWritten returns how many of the messages the client has sent match.
func (p *oscoreObservePeer) countWritten(match func(m *pool.Message) bool) int {
	p.session.mu.Lock()
	defer p.session.mu.Unlock()
	count := 0
	for _, m := range p.session.written {
		if match(m) {
			count++
		}
	}
	return count
}

func (p *oscoreObservePeer) countRequests() int {
	return p.countWritten(func(m *pool.Message) bool { return m.Code() != codes.Empty })
}

// requireAcknowledged requires that the client sends count Empty ACKs of
// messageID, and no Reset.
func (p *oscoreObservePeer) requireAcknowledged(t *testing.T, messageID int32, count int) {
	t.Helper()
	require.Eventually(t, func() bool {
		return p.countWritten(func(m *pool.Message) bool {
			return m.Code() == codes.Empty && m.Type() == message.Acknowledgement && m.MessageID() == messageID
		}) == count
	}, time.Second, time.Millisecond, "the block was not acknowledged %d times", count)
}

// requireHealthy requires that nothing was rejected or reported, and that the
// connection is open.
func (p *oscoreObservePeer) requireHealthy(t *testing.T) {
	t.Helper()
	require.NoError(t, p.cc.Context().Err(), "the connection was closed")
	require.Empty(t, p.errors())
	require.Zero(t, p.countWritten(func(m *pool.Message) bool { return m.Type() == message.Reset }), "a block was rejected")
}

// holdPublications makes each protected request wait before it publishes its
// exchange, and returns the channel of the functions that let them go on.
func (p *oscoreObservePeer) holdPublications() <-chan func() {
	waiting := make(chan func(), 4)
	p.cc.beforeOSCOREExchangePublication = func() {
		publish := make(chan struct{})
		waiting <- func() { close(publish) }
		<-publish
	}
	return waiting
}

// deregisterFunc deregisters the observation of p. The returned function waits
// until that ended, and checks the body of the response when it is known.
type deregisterFunc func(t *testing.T, p *oscoreObservePeer) (wait func(t *testing.T, body string))

func deregisterWithDo(t *testing.T, p *oscoreObservePeer) func(t *testing.T, body string) {
	t.Helper()
	type result struct {
		body []byte
		err  error
	}
	done := make(chan result, 1)
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), deregisterTimeout)
		defer cancel()
		req, err := p.cc.NewGetRequest(ctx, "/owned")
		if err != nil {
			done <- result{err: err}
			return
		}
		defer p.cc.ReleaseMessage(req)
		req.SetToken(p.token)
		req.SetObserve(1)
		resp, err := p.cc.Do(req)
		if err != nil {
			done <- result{err: err}
			return
		}
		defer p.cc.ReleaseMessage(resp)
		body, err := resp.ReadBody()
		done <- result{body: body, err: err}
	}()
	return func(t *testing.T, body string) {
		t.Helper()
		r := <-done
		require.NoError(t, r.err)
		require.Equal(t, body, string(r.body))
	}
}

// deregisterWithCancel uses Cancel, which does not return the response: only
// its success is checked.
func deregisterWithCancel(t *testing.T, p *oscoreObservePeer) func(t *testing.T, body string) {
	t.Helper()
	done := make(chan error, 1)
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), deregisterTimeout)
		defer cancel()
		done <- p.obs.Cancel(ctx)
	}()
	return func(t *testing.T, _ string) {
		t.Helper()
		require.NoError(t, <-done)
	}
}

func forEachDeregistration(t *testing.T, run func(t *testing.T, deregister deregisterFunc, typ message.Type)) {
	t.Helper()
	for _, with := range []struct {
		name       string
		deregister deregisterFunc
	}{{"Do", deregisterWithDo}, {"Cancel", deregisterWithCancel}} {
		for _, typ := range []message.Type{message.NonConfirmable, message.Confirmable} {
			t.Run(with.name+" "+typ.String(), func(t *testing.T) { run(t, with.deregister, typ) })
		}
	}
}

// requireDropped requires that publish, which lets the request for the next
// block of the final response publish its exchange, does not lead to the
// request being sent. It returns once that is decided.
func (p *oscoreObservePeer) requireDropped(t *testing.T, publish func()) {
	t.Helper()
	sent := p.countRequests()
	publish()
	select {
	case <-p.dropped:
	case <-time.After(time.Second):
		require.FailNow(t, "the request for the next block of the final response was not dropped")
	}
	require.Equal(t, sent, p.countRequests(), "the final response was continued")
}

// The final response to the registration and the response to its
// deregistration arrive one right after the other, in Block2 blocks, with the
// same token and code and no ETag, so both are verified before the first is
// handled. The requests for their next blocks are written by a goroutine each.
// Whenever the one for the final response publishes its exchange, the
// deregistration gets the response to it, whole. Once that response was
// handled, the request is not sent: neither while the exchange of a request for
// a block of that response is stored, nor while none is, as the block was
// received and the next one is still to be requested.
func TestOSCOREFinalAndDeregistrationResponsesAreNotMixed(t *testing.T) {
	const (
		beforeResponse = iota
		beforeRequest1
		afterRequest1
		beforeRequest2
		afterRequest2
		afterDeregistration
	)
	for _, tc := range []struct {
		name string
		// continued is when the final response is continued.
		continued int
	}{
		{"before the response is handled", beforeResponse},
		{"before block 1 is requested", beforeRequest1},
		{"after block 1 is requested", afterRequest1},
		{"before block 2 is requested", beforeRequest2},
		{"after block 2 is requested", afterRequest2},
		{"after the deregistration", afterDeregistration},
	} {
		t.Run(tc.name, func(t *testing.T) {
			forEachDeregistration(t, func(t *testing.T, deregister deregisterFunc, typ message.Type) {
				p := newOSCOREObservePeer(t)
				wait := deregister(t, p)
				_, exchange := p.request(t)
				waiting := p.holdPublications()
				final := p.verify(t, p.block(t, p.registration, typ, finalBlock, 0, true))
				response := p.verify(t, p.block(t, exchange, typ, canceledBlock, 0, true))
				final()
				publishFinal := receiveFunc(t, waiting, "the final response was not continued")
				// The registration, the deregistration and two blocks.
				requests := 4
				if tc.continued == beforeResponse {
					publishFinal()
					p.requestBlock(t, 1)
					requests++
				}
				reached := func(step int) {
					if tc.continued == step {
						p.requireDropped(t, publishFinal)
					}
				}
				response()
				publish := receiveFunc(t, waiting, "the response to the deregistration was not continued")
				reached(beforeRequest1)
				publish()
				exchange = p.requestBlock(t, 1)
				reached(afterRequest1)
				p.process(t, p.block(t, exchange, typ, canceledBlock, 1, true))
				publish = receiveFunc(t, waiting, "the response to the deregistration was not continued")
				reached(beforeRequest2)
				publish()
				exchange = p.requestBlock(t, 2)
				reached(afterRequest2)
				p.process(t, p.block(t, exchange, typ, "CANCELED", 2, false))
				wait(t, canceledBlock+canceledBlock+"CANCELED")
				reached(afterDeregistration)
				require.Equal(t, requests, p.countRequests())
				p.requireHealthy(t)
			})
		})
	}
}

// As above when the final response is handled after the response to the
// deregistration: it is dropped. Confirmable blocks of both are acknowledged,
// also when they are repeated.
func TestOSCOREFinalResponseHandledAfterDeregistrationResponse(t *testing.T) {
	forEachDeregistration(t, func(t *testing.T, deregister deregisterFunc, typ message.Type) {
		p := newOSCOREObservePeer(t)
		wait := deregister(t, p)
		_, exchange := p.request(t)
		finalDatagram := p.block(t, p.registration, typ, finalBlock, 0, true)
		finalID := p.messageID
		responseDatagram := p.block(t, exchange, typ, canceledBlock, 0, true)
		responseID := p.messageID
		final := p.verify(t, finalDatagram)
		response := p.verify(t, responseDatagram)
		response()
		exchange = p.requestBlock(t, 1)
		final()
		if typ == message.Confirmable {
			p.requireAcknowledged(t, finalID, 1)
			p.requireAcknowledged(t, responseID, 1)
			p.process(t, finalDatagram)
			p.process(t, responseDatagram)
			p.requireAcknowledged(t, finalID, 2)
			p.requireAcknowledged(t, responseID, 2)
		}
		p.process(t, p.block(t, exchange, typ, "CANCELED", 1, false))
		wait(t, canceledBlock+"CANCELED")
		require.Equal(t, 3, p.countRequests())
		p.requireHealthy(t)
	})
}

// The rest of the final response, verified before the response to the
// deregistration arrives but handled after it, is dropped.
func TestOSCORELastBlockOfFinalResponseIsNotAddedToDeregistrationResponse(t *testing.T) {
	forEachDeregistration(t, func(t *testing.T, deregister deregisterFunc, typ message.Type) {
		p := newOSCOREObservePeer(t)
		wait := deregister(t, p)
		_, exchange := p.request(t)
		waiting := p.holdPublications()
		final := p.verify(t, p.block(t, p.registration, typ, finalBlock, 0, true))
		response := p.verify(t, p.block(t, exchange, typ, canceledBlock, 0, true))
		final()
		receiveFunc(t, waiting, "the final response was not continued")()
		last := p.verify(t, p.block(t, p.requestBlock(t, 1), typ, "FINAL", 1, false))
		lastID := p.messageID
		response()
		receiveFunc(t, waiting, "the response to the deregistration was not continued")()
		exchange = p.requestBlock(t, 1)
		last()
		if typ == message.Confirmable {
			p.requireAcknowledged(t, lastID, 1)
		}
		p.process(t, p.block(t, exchange, typ, "CANCELED", 1, false))
		wait(t, canceledBlock+"CANCELED")
		p.requireHealthy(t)
	})
}

// A final response whose next block was requested before the response to the
// deregistration arrives completes the deregistration, whole: the request
// replaced the exchange that would verify the other response.
func TestOSCOREFinalResponseContinuedBeforeDeregistrationResponseArrives(t *testing.T) {
	forEachDeregistration(t, func(t *testing.T, deregister deregisterFunc, typ message.Type) {
		p := newOSCOREObservePeer(t)
		wait := deregister(t, p)
		_, exchange := p.request(t)
		p.process(t, p.block(t, p.registration, typ, finalBlock, 0, true))
		continuation := p.requestBlock(t, 1)
		p.process(t, p.block(t, exchange, typ, canceledBlock, 0, true))
		require.Len(t, p.errors(), 1, "the response to the deregistration was not refused")
		p.process(t, p.block(t, continuation, typ, finalBlock, 1, true))
		p.process(t, p.block(t, p.requestBlock(t, 2), typ, "FINAL", 2, false))
		wait(t, finalBlock+finalBlock+"FINAL")
		require.Len(t, p.errors(), 1)
		require.NoError(t, p.cc.Context().Err())
	})
}

// The request for the next block of a final response that was handled before the
// deregistration is sent does not replace the exchange of the deregistration,
// the only one that can verify the response to it.
func TestOSCOREFinalResponseHandledBeforeDeregistrationIsSent(t *testing.T) {
	forEachDeregistration(t, func(t *testing.T, deregister deregisterFunc, typ message.Type) {
		p := newOSCOREObservePeer(t)
		waiting := p.holdPublications()
		p.process(t, p.block(t, p.registration, typ, finalBlock, 0, true))
		publishFinal := receiveFunc(t, waiting, "the final response was not continued")
		wait := deregister(t, p)
		receiveFunc(t, waiting, "the deregistration was not sent")()
		_, exchange := p.request(t)
		p.requireDropped(t, publishFinal)
		p.process(t, p.block(t, exchange, typ, canceledBlock, 0, true))
		receiveFunc(t, waiting, "the response to the deregistration was not continued")()
		p.process(t, p.block(t, p.requestBlock(t, 1), typ, "CANCELED", 1, false))
		wait(t, canceledBlock+"CANCELED")
		p.requireHealthy(t)
	})
}

// A continuation that was not sent, as a later request superseded it, does not
// fail the connection on the path of the Block1 continuations either.
func TestOSCORESupersededContinuationIsAbandoned(t *testing.T) {
	continuation := pool.NewMessage(context.Background())
	require.True(t, continuationAbandoned(continuation, fmt.Errorf("write: %w", errOSCOREContinuationSuperseded)))
	require.False(t, continuationAbandoned(continuation, io.ErrClosedPipe))
}

// The response to the deregistration is a single message, so Cancel returns
// while the request for the next block of the final response, or for its first
// one again, is still to be sent. The application then registers again with the
// token, which is free. The late request is not sent, as it would replace the
// exchange of the new registration, whose responses would then fail
// verification.
func TestOSCOREFinalResponseIsNotContinuedAfterCancel(t *testing.T) {
	for _, tc := range []struct {
		name string
		// num and more are those of the block of the final response.
		num  int64
		more bool
		// answered tells whether the new registration was answered before the
		// late request.
		answered bool
	}{
		{"next block, registration pending", 0, true, false},
		{"next block, registration answered", 0, true, true},
		{"first block again, registration pending", 1, false, false},
		{"first block again, registration answered", 1, false, true},
	} {
		for _, typ := range []message.Type{message.NonConfirmable, message.Confirmable} {
			t.Run(tc.name+" "+typ.String(), func(t *testing.T) {
				p := newOSCOREObservePeer(t)
				wait := deregisterWithCancel(t, p)
				_, exchange := p.request(t)
				waiting := p.holdPublications()
				p.process(t, p.block(t, p.registration, typ, finalBlock, tc.num, tc.more))
				publishFinal := receiveFunc(t, waiting, "the final response was not continued")
				p.process(t, p.protect(t, exchange, typ, nil, "CANCELED"))
				wait(t, "CANCELED")

				ctx, cancel := context.WithTimeout(context.Background(), deregisterTimeout)
				defer cancel()
				req, err := p.cc.NewObserveRequest(ctx, "/owned")
				require.NoError(t, err)
				defer p.cc.ReleaseMessage(req)
				req.SetToken(p.token)
				registered := make(chan error, 1)
				go func() {
					_, errO := p.cc.DoObserve(req, p.receive)
					registered <- errO
				}()
				receiveFunc(t, waiting, "the new registration was not sent")()
				_, registration := p.request(t)
				notify := func(sequence uint32, body string) {
					options, _, errS := message.Options{}.SetObserve(make([]byte, 4), sequence)
					require.NoError(t, errS)
					p.process(t, p.protect(t, registration, typ, options, body))
					p.requireReceived(t, body)
				}
				if tc.answered {
					notify(2, "first")
				}
				p.requireDropped(t, publishFinal)
				notify(3, "second")
				require.NoError(t, <-registered)
				p.requireHealthy(t)
			})
		}
	}
}

// A deregistration that the application sends with a Do of its own, which ends
// without a response, leaves the observation active. The final response is
// then still fetched, also when the request for its next block is sent only
// after the Do returned, and is delivered to the observation.
func TestOSCOREFinalResponseIsContinuedAfterFailedDeregistration(t *testing.T) {
	for _, typ := range []message.Type{message.NonConfirmable, message.Confirmable} {
		t.Run(typ.String(), func(t *testing.T) {
			p := newOSCOREObservePeer(t)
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
			waiting := p.holdPublications()
			p.process(t, p.block(t, p.registration, typ, finalBlock, 0, true))
			publishFinal := receiveFunc(t, waiting, "the final response was not continued")
			cancel()
			require.ErrorIs(t, <-done, context.Canceled)

			publishFinal()
			// The Do took the transfer along, so it starts again.
			p.process(t, p.block(t, p.requestBlock(t, 1), typ, "FINAL", 1, false))
			receiveFunc(t, waiting, "the final response was not requested again")()
			p.process(t, p.block(t, p.requestBlock(t, 0), typ, finalBlock, 0, true))
			receiveFunc(t, waiting, "the final response was not continued again")()
			p.process(t, p.block(t, p.requestBlock(t, 1), typ, "FINAL", 1, false))
			p.requireReceived(t, finalBlock+"FINAL")
			p.requireHealthy(t)
		})
	}
}

// When such a deregistration is sent after the first block of the final response
// was received but before the next one is requested, that is not requested, as
// it would replace the exchange that verifies the response to the
// deregistration. The final response is lost
// if the deregistration then fails, but the observation can be canceled again.
func TestOSCOREObservationIsCanceledAfterFailedDeregistration(t *testing.T) {
	for _, typ := range []message.Type{message.NonConfirmable, message.Confirmable} {
		t.Run(typ.String(), func(t *testing.T) {
			p := newOSCOREObservePeer(t)
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			req, err := p.cc.NewGetRequest(ctx, "/owned")
			require.NoError(t, err)
			defer p.cc.ReleaseMessage(req)
			req.SetToken(p.token)
			req.SetObserve(1)
			waiting := p.holdPublications()
			p.process(t, p.block(t, p.registration, typ, finalBlock, 0, true))
			publishFinal := receiveFunc(t, waiting, "the final response was not continued")
			done := make(chan error, 1)
			go func() {
				_, errD := p.cc.Do(req)
				done <- errD
			}()
			receiveFunc(t, waiting, "the deregistration was not sent")()
			p.request(t)
			p.requireDropped(t, publishFinal)
			cancel()
			require.ErrorIs(t, <-done, context.Canceled)

			wait := deregisterWithCancel(t, p)
			receiveFunc(t, waiting, "the observation was not canceled again")()
			_, exchange := p.request(t)
			p.process(t, p.protect(t, exchange, typ, nil, "CANCELED"))
			wait(t, "CANCELED")
			p.requireHealthy(t)
		})
	}
}
