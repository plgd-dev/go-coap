package client

import (
	"bytes"
	"context"
	"runtime"
	"strings"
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

// interruptibleWriteSession is a gatedSession whose held write, like a
// transport write interrupted through its deadline, fails once the context of
// the message has ended, although the message has already been sent.
type interruptibleWriteSession struct {
	*gatedSession
}

func (s interruptibleWriteSession) WriteMessage(req *pool.Message) error {
	if err := s.gatedSession.WriteMessage(req); err != nil {
		return err
	}
	return req.Context().Err()
}

func newInterruptibleWriteHarness(t *testing.T) *exchangeHarness {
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
	h.cc = NewConnWithOpts(interruptibleWriteSession{h.session}, &cfg, WithBlockWise(func(cc *Conn) *blockwise.BlockWise[*Conn] {
		return blockwise.New(cc, time.Minute, cfg.Errors, func(token message.Token) (*pool.Message, bool) {
			return cc.GetObservationRequest(token)
		})
	}))
	t.Cleanup(func() { _ = h.session.Close() })
	return h
}

// injectBlock2Ack delivers a piggybacked 2.05 response with a Block2 block of
// payload for an outgoing CON, as the peer would.
func injectBlock2Ack(t *testing.T, h *exchangeHarness, req *pool.Message, num int64, more bool, payload []byte) {
	t.Helper()
	m := pool.NewMessage(context.Background())
	m.SetType(message.Acknowledgement)
	m.SetMessageID(req.MessageID())
	m.SetToken(req.Token())
	m.SetCode(codes.Content)
	m.SetContentFormat(message.TextPlain)
	block, err := blockwise.EncodeBlockOption(blockwise.SZX16, num, more)
	require.NoError(t, err)
	m.SetOptionUint32(message.Block2, block)
	m.SetBody(bytes.NewReader(payload))
	data, err := m.MarshalWithEncoder(coder.DefaultCoder)
	require.NoError(t, err)
	require.NoError(t, h.cc.Process(nil, data))
}

// The response to a Block2 continuation request can arrive and end its
// exchange before the write of the request returns, as with a DTLS 1.3 write
// of pion/dtls/v4. The end of the exchange must not interrupt that write: the
// failed write would close the connection.
func TestBlock2ContinuationAnsweredDuringWriteKeepsConnection(t *testing.T) {
	h := newInterruptibleWriteHarness(t)
	gate := make(chan struct{})
	release := sync.OnceFunc(func() { close(gate) })
	t.Cleanup(release)
	h.session.holdWrite(1, gate) // hold the write of the continuation request after it was "sent"

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	body := make(chan []byte, 1)
	getErr := make(chan error, 1)
	go func() {
		resp, err := h.cc.Get(ctx, "/a")
		if err != nil {
			getErr <- err
			return
		}
		defer h.cc.ReleaseMessage(resp)
		b, err := resp.ReadBody()
		getErr <- err
		body <- b
	}()

	want := bytes.Repeat([]byte("x"), 24)
	block0 := receiveWrite(t, h)
	injectBlock2Ack(t, h, block0, 0, true, want[:16])
	block1 := receiveWrite(t, h) // the continuation request, its write is held
	require.True(t, block1.HasOption(message.Block2))
	injectBlock2Ack(t, h, block1, 1, false, want[16:])
	release()

	require.NoError(t, <-getErr)
	require.Equal(t, want, <-body)

	// A next exchange works: the connection was not closed.
	go func() {
		resp, err := h.cc.Get(ctx, "/b")
		if err == nil {
			h.cc.ReleaseMessage(resp)
		}
		getErr <- err
	}()
	next := receiveWrite(t, h)
	injectBlock2Ack(t, h, next, 0, false, []byte("b"))
	require.NoError(t, <-getErr)
	require.NoError(t, h.session.Context().Err(), "the answered continuation closed the connection: %v", h.errors())
}

// continuationWriteRunning reports whether the goroutine that writes the first
// transmission of a Block2 continuation request is still running.
func continuationWriteRunning() bool {
	buf := make([]byte, 1<<20)
	n := runtime.Stack(buf, true)
	for n == len(buf) {
		// The dump was cut off: retry with a larger buffer.
		buf = make([]byte, 2*len(buf))
		n = runtime.Stack(buf, true)
	}
	return strings.Contains(string(buf[:n]), "(*Conn).writeBlock2Continuation.func")
}

// The ACK of a Block2 continuation request can end its exchange while a
// retransmission of that request is being written. The end of the exchange
// must not interrupt that write, which has already sent the request: the
// failed write would be reported as an error of an acknowledged exchange.
func TestBlock2ContinuationAnsweredDuringRetransmissionReportsNoError(t *testing.T) {
	h := newInterruptibleWriteHarness(t)
	gate := make(chan struct{})
	release := sync.OnceFunc(func() { close(gate) })
	t.Cleanup(release)
	h.session.holdWrite(2, gate) // hold the retransmission of the continuation request
	// Only the retransmission below is sent: the retransmission timer stays out.
	h.cc.transmission.SetTransmissionAcknowledgeTimeout(time.Minute)

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	getErr := make(chan error, 1)
	go func() {
		resp, err := h.cc.Get(ctx, "/a")
		if err == nil {
			h.cc.ReleaseMessage(resp)
		}
		getErr <- err
	}()

	want := bytes.Repeat([]byte("x"), 24)
	block0 := receiveWrite(t, h)
	injectBlock2Ack(t, h, block0, 0, true, want[:16])
	block1 := receiveWrite(t, h) // the first transmission of the continuation request
	require.True(t, block1.HasOption(message.Block2))
	// The first transmission has released its share of the continuation context.
	require.Eventually(t, func() bool { return !continuationWriteRunning() }, 5*time.Second, time.Millisecond)

	element, ok := h.cc.midHandlerContainer.Load(block1.MessageID())
	require.True(t, ok)
	retransmitted := make(chan struct{})
	go func() {
		defer close(retransmitted)
		h.cc.retransmitMidHandler(newExpirationClock(time.Now()), block1.MessageID(), h.cc.transmission.maxRetransmit.Load(), element)
	}()
	retransmission := receiveWrite(t, h) // its write is held after it was "sent"
	require.Equal(t, block1.MessageID(), retransmission.MessageID())
	injectBlock2Ack(t, h, block1, 1, false, want[16:])
	release()
	<-retransmitted

	require.NoError(t, <-getErr)
	for _, err := range h.errors() {
		require.NotErrorIs(t, err, context.Canceled, "the acknowledged retransmission reported it")
	}
	require.NoError(t, h.session.Context().Err())
}
