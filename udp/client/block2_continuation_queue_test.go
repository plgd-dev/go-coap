package client

import (
	"bytes"
	"context"
	"runtime"
	"sync"
	"testing"
	"time"

	"github.com/plgd-dev/go-coap/v3/message"
	"github.com/plgd-dev/go-coap/v3/message/codes"
	"github.com/plgd-dev/go-coap/v3/message/pool"
	"github.com/plgd-dev/go-coap/v3/net/blockwise"
	"github.com/plgd-dev/go-coap/v3/options/config"
	"github.com/plgd-dev/go-coap/v3/udp/coder"
	"github.com/stretchr/testify/require"
)

// takeOutstandingSlot occupies the single outstanding slot, the way a request
// does that the peer leaves unacknowledged. The returned function frees it.
func takeOutstandingSlot(t *testing.T, cc *Conn) func() {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	require.NoError(t, cc.acquireOutstandingInteraction(ctx))
	return cc.releaseOutstandingInteraction
}

func queuedBlock2Continuations(cc *Conn) int {
	cc.block2Continuations.mutex.Lock()
	defer cc.block2Continuations.mutex.Unlock()
	return len(cc.block2Continuations.writing)
}

func processMessage(t *testing.T, cc *Conn, m *pool.Message) {
	t.Helper()
	data, err := m.MarshalWithEncoder(coder.DefaultCoder)
	require.NoError(t, err)
	require.NoError(t, cc.Process(nil, data))
}

// newBlock2Response builds a non-confirmable response that carries one Block2
// block.
func newBlock2Response(t *testing.T, cc *Conn, token message.Token, code codes.Code, num int64, more bool, payload []byte) *pool.Message {
	t.Helper()
	m := pool.NewMessage(context.Background())
	m.SetType(message.NonConfirmable)
	m.SetMessageID(cc.GetMessageID())
	m.SetToken(token)
	m.SetCode(code)
	block, err := blockwise.EncodeBlockOption(blockwise.SZX16, num, more)
	require.NoError(t, err)
	m.SetOptionUint32(message.Block2, block)
	m.SetBody(bytes.NewReader(payload))
	return m
}

// injectBlock2 hands the connection a 2.05 Block2 block and returns once it
// was processed. A non-zero observe makes the block one of a notification.
func injectBlock2(t *testing.T, h *exchangeHarness, token message.Token, observe uint32, num int64, more bool, payload []byte) {
	t.Helper()
	m := newBlock2Response(t, h.cc, token, codes.Content, num, more, payload)
	if observe != 0 {
		m.SetObserve(observe)
	}
	processMessage(t, h.cc, m)
	waitProcessed(t, h)
}

func injectEmptyAck(t *testing.T, h *exchangeHarness, req *pool.Message) {
	t.Helper()
	ack := pool.NewMessage(context.Background())
	setEmptyAcknowledgementMessage(ack, req.MessageID())
	processMessage(t, h.cc, ack)
}

// startGet sends a GET and has the peer acknowledge it. It returns the GET
// and a channel that receives the body of the response; an error closes the
// channel without a body.
func startGet(ctx context.Context, t *testing.T, h *exchangeHarness) (*pool.Message, <-chan []byte) {
	t.Helper()
	body := make(chan []byte, 1)
	go func() {
		defer close(body)
		resp, err := h.cc.Get(ctx, "/a")
		if err != nil {
			return
		}
		defer h.cc.ReleaseMessage(resp)
		if b, err := resp.ReadBody(); err == nil {
			body <- b
		}
	}()
	get := receiveWrite(t, h)
	injectEmptyAck(t, h, get)
	return get, body
}

func registerObservation(t *testing.T, h *exchangeHarness, observeFunc func(*pool.Message)) message.Token {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	registered := make(chan error, 1)
	go func() {
		_, err := h.cc.Observe(ctx, "/a", observeFunc)
		registered <- err
	}()
	registration := receiveWrite(t, h)
	injectEmptyAck(t, h, registration)
	injectBlock2(t, h, registration.Token(), 1, 0, false, []byte("a"))
	require.NoError(t, <-registered)
	return registration.Token()
}

func requireBlock2Num(t *testing.T, want int64, req *pool.Message) {
	t.Helper()
	block, err := req.GetOptionUint32(message.Block2)
	require.NoError(t, err)
	_, num, _, err := blockwise.DecodeBlockOption(block)
	require.NoError(t, err)
	require.Equal(t, want, num)
}

func requireNoQueuedBlock2Continuation(t *testing.T, cc *Conn) {
	t.Helper()
	require.Eventually(t, func() bool { return queuedBlock2Continuations(cc) == 0 }, 5*time.Second, 5*time.Millisecond)
}

// While the outstanding slot is taken, received blocks start no goroutine
// each: only the request that waits for the slot and the newest one are sent.
func TestBlock2ContinuationsOfRequestAreBounded(t *testing.T) {
	h := newExchangeHarness(t)
	h.cc.transmission.SetTransmissionAcknowledgeTimeout(time.Minute)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	get, body := startGet(ctx, t, h)
	releaseSlot := takeOutstandingSlot(t, h.cc)

	want := bytes.Repeat([]byte("x"), 40)
	before := runtime.NumGoroutine()
	for range 200 {
		// A final block that has no transfer restarts it at block 0.
		injectBlock2(t, h, get.Token(), 0, 2, false, want[32:])
	}
	for range 200 {
		// A block seen before requests the one after it once more.
		injectBlock2(t, h, get.Token(), 0, 0, true, want[:16])
	}
	injectBlock2(t, h, get.Token(), 0, 1, true, want[16:32])
	require.Less(t, runtime.NumGoroutine()-before, 50)
	require.Equal(t, 1, queuedBlock2Continuations(h.cc))

	releaseSlot()
	first := receiveWrite(t, h)
	requireBlock2Num(t, 0, first)
	injectEmptyAck(t, h, first)
	newest := receiveWrite(t, h)
	requireBlock2Num(t, 2, newest)
	requireNoQueuedBlock2Continuation(t, h.cc)
	injectBlock2Ack(t, h, newest, 2, false, want[32:])
	require.Equal(t, want, <-body)
	require.Empty(t, h.session.writes)
	require.Empty(t, h.errors())
}

// An upload that asks for a Block2 size sends its blocks with a Block2
// option, so they take the path of the continuation requests, and every
// repeated 2.31 Continue makes another one.
func TestBlock2ContinuationsOfUploadAreBounded(t *testing.T) {
	h := newExchangeHarness(t)
	h.cc.transmission.SetTransmissionAcknowledgeTimeout(time.Minute)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	putDone := make(chan struct{})
	go func() {
		defer close(putDone)
		resp, err := h.cc.Put(ctx, "/a", message.TextPlain, bytes.NewReader(make([]byte, 48)),
			message.Option{ID: message.Block2, Value: []byte{}})
		if err == nil {
			h.cc.ReleaseMessage(resp)
		}
	}()
	block0 := receiveWrite(t, h)
	injectEmptyAck(t, h, block0)
	releaseSlot := takeOutstandingSlot(t, h.cc)

	// Separate responses: a copy of an ACK makes no request.
	respond := func(code codes.Code, more bool) {
		m := pool.NewMessage(context.Background())
		m.SetType(message.NonConfirmable)
		m.SetMessageID(h.cc.GetMessageID())
		m.SetToken(block0.Token())
		m.SetCode(code)
		block, err := blockwise.EncodeBlockOption(blockwise.SZX16, 0, more)
		require.NoError(t, err)
		m.SetOptionUint32(message.Block1, block)
		processMessage(t, h.cc, m)
		waitProcessed(t, h)
	}
	before := runtime.NumGoroutine()
	for range 200 {
		respond(codes.Continue, true)
	}
	require.Less(t, runtime.NumGoroutine()-before, 50)
	require.Equal(t, 1, queuedBlock2Continuations(h.cc))

	// A final response is the end of the upload.
	respond(codes.RequestEntityTooLarge, false)
	<-putDone
	releaseSlot()
	injectEmptyAck(t, h, receiveWrite(t, h))
	injectEmptyAck(t, h, receiveWrite(t, h))
	requireNoQueuedBlock2Continuation(t, h.cc)
	require.Empty(t, h.session.writes)
	require.Empty(t, h.errors())
}

// A response to a continuation request may be handled while the write of that
// request has not returned yet. The request it causes is sent after the write.
func TestBlock2ContinuationFollowsWriteOfEarlierOne(t *testing.T) {
	h := newExchangeHarness(t)
	gate := make(chan struct{})
	release := sync.OnceFunc(func() { close(gate) })
	t.Cleanup(release)
	h.session.holdWrite(1, gate)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	get, body := startGet(ctx, t, h)

	want := bytes.Repeat([]byte("x"), 40)
	injectBlock2(t, h, get.Token(), 0, 0, true, want[:16])
	injectBlock2Ack(t, h, receiveWrite(t, h), 1, true, want[16:32])
	waitProcessed(t, h)
	release()
	injectBlock2Ack(t, h, receiveWrite(t, h), 2, false, want[32:])
	require.Equal(t, want, <-body)
	require.Empty(t, h.errors())
}

// A request that reuses the token of one that has ended does not wait for the
// write of a continuation request of that one.
func TestBlock2ContinuationDoesNotWaitForEndedRequest(t *testing.T) {
	h := newExchangeHarness(t)
	h.cc.transmission.SetTransmissionNStart(3)
	h.cc.transmission.SetTransmissionAcknowledgeTimeout(time.Minute)
	get := func(ctx context.Context) <-chan error {
		req := h.cc.AcquireMessage(ctx)
		req.SetCode(codes.GET)
		req.SetToken(message.Token{0x01})
		done := make(chan error, 1)
		go func() {
			resp, err := h.cc.Do(req)
			if err == nil {
				h.cc.ReleaseMessage(resp)
			}
			done <- err
		}()
		injectEmptyAck(t, h, receiveWrite(t, h))
		return done
	}
	want := bytes.Repeat([]byte("x"), 32)

	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	done := get(ctx)
	injectBlock2(t, h, message.Token{0x01}, 0, 0, true, want[:16])
	unanswered := receiveWrite(t, h)
	// The rest comes without an acknowledgement of the request for it.
	injectBlock2(t, h, message.Token{0x01}, 0, 1, false, want[16:])
	require.NoError(t, <-done)

	done = get(ctx)
	injectBlock2(t, h, message.Token{0x01}, 0, 0, true, want[:16])
	continuation := receiveWrite(t, h)
	requireBlock2Num(t, 1, continuation)
	injectBlock2Ack(t, h, continuation, 1, false, want[16:])
	require.NoError(t, <-done)
	injectEmptyAck(t, h, unanswered)
	requireNoQueuedBlock2Continuation(t, h.cc)
}

// Continuation requests of transfers that differ are not merged: each of them
// is sent, however many wait for the slot.
func TestBlock2ContinuationsOfDistinctTransfersAreAllSent(t *testing.T) {
	const notifications = 300
	h := newExchangeHarness(t)
	h.cc.transmission.SetTransmissionAcknowledgeTimeout(time.Minute)
	newest := make(chan struct{})
	token := registerObservation(t, h, func(n *pool.Message) {
		if observe, err := n.Observe(); err == nil && observe == notifications+1 {
			close(newest)
		}
	})
	releaseSlot := takeOutstandingSlot(t, h.cc)
	for i := range uint32(notifications) {
		injectBlock2(t, h, token, 2+i, 0, true, make([]byte, 16))
	}
	require.Equal(t, notifications, queuedBlock2Continuations(h.cc))

	releaseSlot()
	tokens := make(map[string]struct{})
	for range notifications {
		continuation := receiveWrite(t, h)
		tokens[string(continuation.Token())] = struct{}{}
		injectBlock2Ack(t, h, continuation, 1, false, []byte("x"))
		waitProcessed(t, h)
	}
	require.Len(t, tokens, notifications)
	select {
	case <-newest:
	case <-time.After(5 * time.Second):
		require.FailNow(t, "the newest notification was not delivered")
	}
	require.Empty(t, h.errors())
}

// Anybody on the path can send an unprotected OSCORE error with Block2. Such an
// error ends the request (RFC 8613 section 8.4), but does not remove the exchange
// of the continuation request that waits for the slot, because that exchange
// refuses unprotected success responses.
func TestBlock2ContinuationKeepsOSCOREExchangeWhileWaiting(t *testing.T) {
	h := &exchangeHarness{processed: make(chan struct{}, 1)}
	p := newUDPOSCOREObservePeer(t, func(cfg *Config) {
		cfg.BlockwiseSZX = blockwise.SZX16
		cfg.ProcessReceivedMessage = func(req *pool.Message, cc *Conn, handler config.HandlerFunc[*Conn]) {
			cc.ProcessReceivedMessageWithHandler(req, handler)
			h.processed <- struct{}{}
		}
	})
	p.cc.blockWise = blockwise.New(p.cc, time.Minute, p.cc.errors, p.cc.GetObservationRequest)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	got := make(chan codes.Code, 1)
	go func() {
		resp, err := p.cc.Get(ctx, "/a")
		if err != nil {
			t.Errorf("Get: %v", err)
			got <- codes.Empty
			return
		}
		got <- resp.Code()
	}()
	_, exchange := p.request(t)
	takeOutstandingSlot(t, p.cc)

	block0 := newBlock2Response(t, p.cc, p.token, codes.Content, 0, true, make([]byte, 16))
	plain, err := udpPoolMessageToOSCOREMessage(block0)
	require.NoError(t, err)
	protected, err := p.server.ProtectResponse(plain, exchange)
	require.NoError(t, err)
	block0.SetMessage(protected)
	processMessage(t, p.cc, block0)
	waitProcessed(t, h)
	require.Eventually(t, func() bool { return p.cc.hasOSCOREExchange(p.token) }, 5*time.Second, 5*time.Millisecond)
	waiting, _ := p.exchange(t)

	for range 2 * maxOSCOREExchangeRecordsPerToken {
		processMessage(t, p.cc, newBlock2Response(t, p.cc, p.token, codes.Unauthorized, 0, true, make([]byte, 16)))
		waitProcessed(t, h)
		processMessage(t, p.cc, newBlock2Response(t, p.cc, p.token, codes.Content, 0, false, []byte("forged")))
		current, ok := p.exchange(t)
		require.True(t, ok)
		require.Same(t, waiting.record, current.record)
	}
	require.Equal(t, codes.Unauthorized, <-got)
	require.NoError(t, p.cc.Context().Err())
}

// A peer that makes a continuation request of its own for each notification
// keeps no more than maxBlock2Continuations of them waiting, besides one of the
// observation. Those that wait
// are sent, and the connection stays open.
func TestBlock2ContinuationsOfConnectionAreLimited(t *testing.T) {
	h := newExchangeHarness(t)
	h.cc.transmission.SetTransmissionAcknowledgeTimeout(time.Minute)
	token := registerObservation(t, h, func(*pool.Message) {})
	releaseSlot := takeOutstandingSlot(t, h.cc)
	before := runtime.NumGoroutine()
	const waiting = maxBlock2Continuations + 1
	for i := range uint32(waiting + 100) {
		injectBlock2(t, h, token, 2+i, 0, true, make([]byte, 16))
	}
	require.Equal(t, waiting, queuedBlock2Continuations(h.cc))
	require.Less(t, runtime.NumGoroutine()-before, maxBlock2Continuations+50)

	releaseSlot()
	for range waiting {
		injectEmptyAck(t, h, receiveWrite(t, h))
	}
	requireNoQueuedBlock2Continuation(t, h.cc)
	require.Zero(t, h.cc.block2Continuations.limited)
	require.Empty(t, h.cc.block2Continuations.admitted)
	// There is room for new ones again.
	injectBlock2(t, h, token, maxBlock2Continuations+200, 0, true, make([]byte, 16))
	requireBlock2Num(t, 1, receiveWrite(t, h))
	require.Empty(t, h.errors())
	require.NoError(t, h.session.Context().Err())
}

// The limit holds also for notifications that the peer sends for a request
// without a token, which registers no observation.
func TestBlock2ContinuationsOfTokenlessRequestAreLimited(t *testing.T) {
	h := newExchangeHarness(t)
	h.cc.transmission.SetTransmissionAcknowledgeTimeout(time.Minute)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	req, err := h.cc.NewGetRequest(ctx, "/a")
	require.NoError(t, err)
	req.SetToken(nil)
	done := make(chan error, 1)
	go func() {
		_, errD := h.cc.Do(req)
		done <- errD
	}()
	injectEmptyAck(t, h, receiveWrite(t, h))
	takeOutstandingSlot(t, h.cc)
	const waiting = maxBlock2Continuations + 1
	for i := range uint32(waiting + 100) {
		injectBlock2(t, h, nil, 2+i, 0, true, make([]byte, 16))
	}
	require.Equal(t, waiting, queuedBlock2Continuations(h.cc))
	cancel()
	require.ErrorIs(t, <-done, context.Canceled)
}

// Closing the connection ends the continuation requests that wait.
func TestBlock2ContinuationsEndWithConnection(t *testing.T) {
	h := newExchangeHarness(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	get, _ := startGet(ctx, t, h)
	takeOutstandingSlot(t, h.cc)
	for range 2 {
		injectBlock2(t, h, get.Token(), 0, 0, true, make([]byte, 16))
	}
	require.Equal(t, 1, queuedBlock2Continuations(h.cc))
	require.NoError(t, h.cc.Close())
	requireNoQueuedBlock2Continuation(t, h.cc)
}
