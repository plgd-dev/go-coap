package client

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/plgd-dev/go-coap/v3/message"
	"github.com/plgd-dev/go-coap/v3/message/codes"
	"github.com/plgd-dev/go-coap/v3/message/pool"
	coapNet "github.com/plgd-dev/go-coap/v3/net"
	"github.com/plgd-dev/go-coap/v3/net/blockwise"
	"github.com/plgd-dev/go-coap/v3/options/config"
	"github.com/plgd-dev/go-coap/v3/pkg/sync/atomic"
	"github.com/plgd-dev/go-coap/v3/udp/coder"
	"github.com/stretchr/testify/require"
)

// gatedSession publishes every written datagram on writes and can hold the
// writer of a chosen datagram (by write index) after it was "sent", emulating
// a goroutine that is descheduled between its write and its wait for the ACK.
type gatedSession struct {
	*recordingSession
	writes chan *pool.Message
	gateMu sync.Mutex
	gates  map[int]chan struct{}
	count  int
}

func newGatedSession() *gatedSession {
	return &gatedSession{
		recordingSession: newRecordingSession(),
		writes:           make(chan *pool.Message, 64),
		gates:            make(map[int]chan struct{}),
	}
}

func (s *gatedSession) holdWrite(index int, gate chan struct{}) {
	s.gateMu.Lock()
	s.gates[index] = gate
	s.gateMu.Unlock()
}

func (s *gatedSession) WriteMessage(req *pool.Message) error {
	if err := s.recordingSession.WriteMessage(req); err != nil {
		return err
	}
	snapshot := pool.NewMessage(context.Background())
	if err := req.Clone(snapshot); err != nil {
		return err
	}
	s.gateMu.Lock()
	gate := s.gates[s.count]
	s.count++
	s.gateMu.Unlock()
	s.writes <- snapshot
	if gate != nil {
		<-gate
	}
	return nil
}

type exchangeHarness struct {
	cc        *Conn
	session   *gatedSession
	processed chan struct{}
	errsMu    sync.Mutex
	errs      []error
}

func newExchangeHarness(t *testing.T) *exchangeHarness {
	t.Helper()
	h := &exchangeHarness{session: newGatedSession(), processed: make(chan struct{}, 64)}
	cfg := DefaultConfig
	cfg.BlockwiseEnable = true
	cfg.BlockwiseSZX = blockwise.SZX16
	cfg.Errors = func(err error) {
		h.errsMu.Lock()
		h.errs = append(h.errs, err)
		h.errsMu.Unlock()
	}
	cfg.ProcessReceivedMessage = func(req *pool.Message, cc *Conn, handler config.HandlerFunc[*Conn]) {
		cc.ProcessReceivedMessageWithHandler(req, handler)
		h.processed <- struct{}{}
	}
	h.cc = NewConnWithOpts(h.session, &cfg, WithBlockWise(func(cc *Conn) *blockwise.BlockWise[*Conn] {
		return blockwise.New(cc, time.Minute, cfg.Errors, func(token message.Token) (*pool.Message, bool) {
			return cc.GetObservationRequest(token)
		})
	}))
	t.Cleanup(func() { _ = h.session.Close() })
	return h
}

func (h *exchangeHarness) errors() []error {
	h.errsMu.Lock()
	defer h.errsMu.Unlock()
	return append([]error(nil), h.errs...)
}

// injectAck delivers a piggybacked response for an outgoing CON as the peer would.
func (h *exchangeHarness) injectAck(t *testing.T, req *pool.Message, code codes.Code, block1Num int64, block1More bool) {
	t.Helper()
	m := pool.NewMessage(context.Background())
	m.SetType(message.Acknowledgement)
	m.SetMessageID(req.MessageID())
	m.SetToken(req.Token())
	m.SetCode(code)
	block, err := blockwise.EncodeBlockOption(blockwise.SZX16, block1Num, block1More)
	require.NoError(t, err)
	m.SetOptionUint32(message.Block1, block)
	data, err := m.MarshalWithEncoder(coder.DefaultCoder)
	require.NoError(t, err)
	require.NoError(t, h.cc.Process(nil, data))
}

func receiveWrite(t *testing.T, h *exchangeHarness) *pool.Message {
	t.Helper()
	select {
	case m := <-h.session.writes:
		return m
	case <-time.After(5 * time.Second):
		require.FailNow(t, "no datagram written")
		return nil
	}
}

func waitProcessed(t *testing.T, h *exchangeHarness) {
	t.Helper()
	select {
	case <-h.processed:
	case <-time.After(5 * time.Second):
		require.FailNow(t, "received message was not processed")
	}
}

// Canceling one block-wise PUT while its Block1 continuation waits for the ACK
// must fail only that exchange (RFC 7252 §4.2: the requester MAY give up when
// the application canceled the request), not close the whole connection.
func TestCanceledBlock1TransferKeepsConnection(t *testing.T) {
	h := newExchangeHarness(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	putErr := make(chan error, 1)
	go func() {
		resp, err := h.cc.Put(ctx, "/a", message.TextPlain, bytes.NewReader(make([]byte, 48)))
		if resp != nil {
			h.cc.ReleaseMessage(resp)
		}
		putErr <- err
	}()
	block0 := receiveWrite(t, h)
	h.injectAck(t, block0, codes.Continue, 0, true)
	block1 := receiveWrite(t, h) // written by the receive path; it now waits for its ACK
	require.True(t, block1.HasOption(message.Block1))

	cancel() // the application abandons this one exchange
	require.ErrorIs(t, <-putErr, context.Canceled)
	waitProcessed(t, h) // receive-path processing of the 2.31 (incl. processHandlerResponse) returned

	for _, err := range h.errors() {
		t.Logf("reported error: %v (IsCancelOrCloseError=%v, hidden by udp.Client)", err, coapNet.IsCancelOrCloseError(err))
	}
	require.NoError(t, h.session.Context().Err(), "abandoning one exchange closed the connection")
}

// Replica of the CI interleaving: the ACK of a Block1 continuation is delivered
// while the receive goroutine that wrote it has not reached its select yet, the
// exchange completes successfully, the caller's deferred cancel() runs, and only
// then the receive goroutine resumes.
func TestCompletedBlock1ExchangeLateCancelKeepsConnection(t *testing.T) {
	const runs = 32
	closed := 0
	var reported []error
	for i := 0; i < runs; i++ {
		c, errs := lateCancelAfterCompletedExchange(t)
		if c {
			closed++
			reported = errs
		}
	}
	for _, err := range reported {
		t.Logf("reported error: %v (IsCancelOrCloseError=%v, hidden by udp.Client)", err, coapNet.IsCancelOrCloseError(err))
	}
	require.Zero(t, closed, "connection closed after a successfully completed exchange in %d/%d runs", closed, runs)
}

func lateCancelAfterCompletedExchange(t *testing.T) (bool, []error) {
	t.Helper()
	h := newExchangeHarness(t)
	gate := make(chan struct{})
	release := sync.OnceFunc(func() { close(gate) })
	// Never leave the receive goroutine held when the test fails early.
	t.Cleanup(release)
	h.session.holdWrite(1, gate) // hold the receive goroutine right after it "sent" PUT Block1 1
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	type result struct {
		code codes.Code
		err  error
	}
	putDone := make(chan result, 1)
	go func() {
		resp, err := h.cc.Put(ctx, "/a", message.TextPlain, bytes.NewReader(make([]byte, 32)))
		r := result{err: err}
		if resp != nil {
			r.code = resp.Code()
			h.cc.ReleaseMessage(resp)
		}
		putDone <- r
	}()
	block0 := receiveWrite(t, h)
	h.injectAck(t, block0, codes.Continue, 0, true)
	block1 := receiveWrite(t, h) // receive goroutine is now held inside WriteMessage
	// The held goroutine would already have replaced the reader loop (doInternal of
	// the caller does the same); make sure a reader is available either way.
	h.cc.receivedMessageReader.TryToReplaceLoop()
	h.injectAck(t, block1, codes.Changed, 1, false) // final piggybacked response
	var r result
	select {
	case r = <-putDone:
	case <-time.After(5 * time.Second):
		require.FailNow(t, "Put did not complete")
	}
	require.NoError(t, r.err)
	require.Equal(t, codes.Changed, r.code)
	waitProcessed(t, h) // final response processed by the replacement reader loop
	cancel()            // conn_test.go: defer cancel() after Put returned
	release()           // the descheduled receive goroutine resumes
	waitProcessed(t, h) // ... and finishes processHandlerResponse
	return h.session.Context().Err() != nil, h.errors()
}

// deadlineOnlyContext has a deadline but is never canceled: it stands for a
// request context whose deadline has passed while its timer has not fired yet.
// Its copies share the deadline, so a test can move it into the past once the
// exchange has reached the state under test.
type deadlineOnlyContext struct {
	context.Context
	deadline *atomic.Time
}

func (c deadlineOnlyContext) Deadline() (time.Time, bool) {
	return c.deadline.Load(), true
}

// When the deadline of a block-wise PUT passes while its Block1 continuation
// waits for the ACK, CheckExpirations fails that continuation with
// context.DeadlineExceeded, possibly before the context itself is canceled.
// Only that exchange ends; the connection stays open.
func TestExpiredBlock1TransferKeepsConnection(t *testing.T) {
	h := newExchangeHarness(t)
	// blockwise.Do keeps the transfer only until this deadline, so it must not
	// pass before block 1 has been written.
	deadline := time.Now().Add(time.Hour)
	ctx := deadlineOnlyContext{Context: context.Background(), deadline: atomic.NewTime(deadline)}
	go func() {
		// Without cancellation, Put returns when the harness closes the session.
		resp, err := h.cc.Put(ctx, "/a", message.TextPlain, bytes.NewReader(make([]byte, 48)))
		if err == nil {
			h.cc.ReleaseMessage(resp)
		}
	}()
	block0 := receiveWrite(t, h)
	h.injectAck(t, block0, codes.Continue, 0, true)
	block1 := receiveWrite(t, h) // written by the receive path; it now waits for its ACK
	require.True(t, block1.HasOption(message.Block1))

	ctx.deadline.Store(time.Now()) // the deadline passes; the context is not canceled
	require.NoError(t, ctx.Err())
	// The MID handler of block 1 expires at the deadline it was written with.
	h.cc.CheckExpirations(deadline.Add(time.Second))
	waitProcessed(t, h)

	for _, err := range h.errors() {
		t.Logf("reported error: %v", err)
	}
	require.NoError(t, h.session.Context().Err(), "an expired exchange closed the connection")
}

// waitForAcknowledge must report an ACK that was already delivered even when the
// request context ended afterwards.
func TestWaitForAcknowledgePrefersDeliveredAck(t *testing.T) {
	h := newExchangeHarness(t)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	req := h.cc.AcquireMessage(ctx)
	defer h.cc.ReleaseMessage(req)
	failures := 0
	for i := 0; i < 64; i++ {
		ack := make(chan error, 1)
		ack <- nil
		if err := h.cc.waitForAcknowledge(context.Background(), req, ack); err != nil {
			failures++
		}
	}
	require.Zero(t, failures, "delivered ACK lost to a later cancellation in %d/64 calls", failures)
}

// A continuation whose exchange has ended still closes the connection when its
// write failed on the server write timeout, which also wraps
// context.DeadlineExceeded but means the socket could not be written.
func TestContinuationAbandonedIgnoresWriteTimeout(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	continuation := pool.NewMessage(ctx)
	require.True(t, continuationAbandoned(continuation, context.Canceled))
	require.True(t, continuationAbandoned(continuation, fmt.Errorf("cannot write request: %w", context.DeadlineExceeded)))
	require.False(t, continuationAbandoned(continuation, fmt.Errorf("cannot write request: %w", coapNet.ErrWriteTimeout)))
	require.False(t, continuationAbandoned(continuation, errors.New("write failed")))
}
