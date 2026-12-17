package client

import (
	"bytes"
	"context"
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
