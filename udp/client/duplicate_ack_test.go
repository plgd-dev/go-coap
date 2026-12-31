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
	"github.com/plgd-dev/go-coap/v3/net/blockwise"
	"github.com/plgd-dev/go-coap/v3/udp/coder"
	"github.com/stretchr/testify/require"
)

// peerMessage is a message that the peer sends in answer to a request.
type peerMessage struct {
	typ       message.Type
	code      codes.Code
	messageID int32
	block     message.OptionID
	num       int64
	more      bool
	body      []byte
	etag      []byte
	// observe adds the Observe option.
	observe bool
}

// inject delivers m, with the token of req, as the peer would.
func (h *exchangeHarness) inject(t *testing.T, req *pool.Message, m peerMessage) {
	t.Helper()
	msg := pool.NewMessage(context.Background())
	msg.SetType(m.typ)
	msg.SetCode(m.code)
	msg.SetMessageID(m.messageID)
	if m.code != codes.Empty {
		msg.SetToken(req.Token())
		block, err := blockwise.EncodeBlockOption(blockwise.SZX16, m.num, m.more)
		require.NoError(t, err)
		msg.SetOptionUint32(m.block, block)
	}
	if m.etag != nil {
		require.NoError(t, msg.SetETag(m.etag))
	}
	if m.observe {
		msg.SetObserve(2)
	}
	if len(m.body) > 0 {
		msg.SetBody(bytes.NewReader(m.body))
	}
	data, err := msg.MarshalWithEncoder(coder.DefaultCoder)
	require.NoError(t, err)
	require.NoError(t, h.cc.Process(nil, data))
	// Tests that inject messages do not wait for them to be processed, which
	// must not block once processed is full.
	for len(h.processed) > 0 {
		<-h.processed
	}
}

// requireBlock checks that the next datagram written is the request for, or
// with, the block num.
func requireBlock(t *testing.T, h *exchangeHarness, option message.OptionID, num int64) *pool.Message {
	t.Helper()
	req := receiveWrite(t, h)
	value, err := req.GetOptionUint32(option)
	require.NoError(t, err)
	_, got, _, err := blockwise.DecodeBlockOption(value)
	require.NoError(t, err)
	require.Equal(t, num, got)
	return req
}

// requireNothingWritten checks that the messages received before cause no
// datagram, which would follow at once.
func requireNothingWritten(t *testing.T, h *exchangeHarness) {
	t.Helper()
	select {
	case msg := <-h.session.writes:
		require.Failf(t, "unexpected datagram", "%v", msg)
	case <-time.After(50 * time.Millisecond):
	}
}

type exchangeResult struct {
	code codes.Code
	body []byte
	err  error
}

// startExchange runs do, a request, and returns its result.
func startExchange(h *exchangeHarness, do func() (*pool.Message, error)) <-chan exchangeResult {
	result := make(chan exchangeResult, 1)
	go func() {
		resp, err := do()
		if err != nil {
			result <- exchangeResult{err: err}
			return
		}
		body, err := resp.ReadBody()
		result <- exchangeResult{code: resp.Code(), body: body, err: err}
		h.cc.ReleaseMessage(resp)
	}()
	return result
}

func requireResult(t *testing.T, result <-chan exchangeResult, code codes.Code, body []byte) {
	t.Helper()
	select {
	case r := <-result:
		require.NoError(t, r.err)
		require.Equal(t, code, r.code)
		require.Equal(t, body, r.body)
	case <-time.After(5 * time.Second):
		require.FailNow(t, "the request did not complete")
	}
}

// An ACK is matched to its request by the message ID (RFC 7252 section 4.2).
// A copy of the ACK of a Block1 block, received before or after the next
// block is sent, matches no outstanding message, so each block is sent once,
// and the response is that of the first ACK of the last block.
func TestDuplicateACKSendsEachBlock1Once(t *testing.T) {
	for _, nStart := range []uint32{1, 2} {
		t.Run(fmt.Sprintf("NSTART %d", nStart), func(t *testing.T) {
			h := newExchangeHarness(t)
			h.cc.Transmission().SetTransmissionNStart(nStart)
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			result := startExchange(h, func() (*pool.Message, error) {
				return h.cc.Post(ctx, "/a", message.TextPlain, bytes.NewReader(make([]byte, 64)))
			})
			const last = 3
			req := requireBlock(t, h, message.Block1, 0)
			for num := range int64(last) {
				ack := peerMessage{typ: message.Acknowledgement, code: codes.Continue, messageID: req.MessageID(), block: message.Block1, num: num, more: true}
				h.inject(t, req, ack)
				h.inject(t, req, ack)
				next := requireBlock(t, h, message.Block1, num+1)
				h.inject(t, req, ack)
				req = next
			}
			requireNothingWritten(t, h)
			h.inject(t, req, peerMessage{typ: message.Acknowledgement, code: codes.Changed, messageID: req.MessageID(), block: message.Block1, num: last, body: []byte("stored")})
			// The answer to another copy of the last block.
			h.inject(t, req, peerMessage{typ: message.Acknowledgement, code: codes.RequestEntityIncomplete, messageID: req.MessageID(), block: message.Block1, num: last})
			requireResult(t, result, codes.Changed, []byte("stored"))
			requireNothingWritten(t, h)
			require.Empty(t, h.errors())
		})
	}
}

// As TestDuplicateACKSendsEachBlock1Once, for a request written with
// WriteMessage, whose upload stays after the last block was sent.
func TestDuplicateACKSendsEachBlock1OfWrittenRequestOnce(t *testing.T) {
	h := newExchangeHarness(t)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	written, err := h.cc.NewPostRequest(ctx, "/a", message.TextPlain, bytes.NewReader(make([]byte, 32)))
	require.NoError(t, err)
	writeErr := make(chan error, 1)
	go func() { writeErr <- h.cc.WriteMessage(written) }()
	first := requireBlock(t, h, message.Block1, 0)
	ack := peerMessage{typ: message.Acknowledgement, code: codes.Continue, messageID: first.MessageID(), block: message.Block1, more: true}
	h.inject(t, first, ack)
	require.NoError(t, <-writeErr)
	requireBlock(t, h, message.Block1, 1)
	h.inject(t, first, ack)
	requireNothingWritten(t, h)
}

// A copy of the ACK with a Block2 block does not request the next block
// again.
func TestDuplicateACKRequestsEachBlock2Once(t *testing.T) {
	for _, nStart := range []uint32{1, 2} {
		t.Run(fmt.Sprintf("NSTART %d", nStart), func(t *testing.T) {
			h := newExchangeHarness(t)
			h.cc.Transmission().SetTransmissionNStart(nStart)
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			result := startExchange(h, func() (*pool.Message, error) { return h.cc.Get(ctx, "/a") })
			req := receiveWrite(t, h)
			const last = 3
			var body []byte
			var acks []peerMessage
			for num := range int64(last + 1) {
				block := bytes.Repeat([]byte{'0' + byte(num)}, 16)
				body = append(body, block...)
				ack := peerMessage{typ: message.Acknowledgement, code: codes.Content, messageID: req.MessageID(), block: message.Block2, num: num, more: num < last, body: block}
				h.inject(t, req, ack)
				h.inject(t, req, ack)
				acks = append(acks, ack)
				if num == last {
					break
				}
				next := requireBlock(t, h, message.Block2, num+1)
				// Late copies, also of the ACKs before the last one.
				for _, late := range acks {
					h.inject(t, req, late)
				}
				req = next
			}
			requireResult(t, result, codes.Content, body)
			requireNothingWritten(t, h)
		})
	}
}

// A 2.31 (Continue) that is not an ACK has a message ID of the peer. One in a
// message of its own continues the upload, and one repeated in a new message
// gets the last block again: a peer that sends it still waits for that block.
func TestRepeatedContinueWithOwnMessageIDGetsLastBlockAgain(t *testing.T) {
	for _, tt := range []struct {
		name     string
		req, typ message.Type
	}{
		{name: "Non-confirmable request", req: message.NonConfirmable, typ: message.NonConfirmable},
		{name: "separate confirmable response", req: message.Confirmable, typ: message.Confirmable},
		{name: "separate non-confirmable response", req: message.Confirmable, typ: message.NonConfirmable},
	} {
		t.Run(tt.name, func(t *testing.T) {
			h := newExchangeHarness(t)
			h.cc.Transmission().SetTransmissionNStart(2)
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			result := startExchange(h, func() (*pool.Message, error) {
				req, err := h.cc.NewPostRequest(ctx, "/a", message.TextPlain, bytes.NewReader(make([]byte, 32)))
				if err != nil {
					return nil, err
				}
				req.SetType(tt.req)
				return h.cc.Do(req)
			})
			// nextBlock returns the next request written; an Empty ACK of a
			// separate response may come before it.
			nextBlock := func(num int64) *pool.Message {
				for {
					msg := receiveWrite(t, h)
					if msg.Code() == codes.Empty {
						continue
					}
					value, err := msg.GetOptionUint32(message.Block1)
					require.NoError(t, err)
					_, got, _, err := blockwise.DecodeBlockOption(value)
					require.NoError(t, err)
					require.Equal(t, num, got)
					return msg
				}
			}
			first := nextBlock(0)
			if tt.req == message.Confirmable {
				h.inject(t, first, peerMessage{typ: message.Acknowledgement, code: codes.Empty, messageID: first.MessageID()})
			}
			cont := peerMessage{typ: tt.typ, code: codes.Continue, messageID: 100, block: message.Block1, more: true}
			h.inject(t, first, cont)
			nextBlock(1)
			cont.messageID = 101
			h.inject(t, first, cont)
			last := nextBlock(1)
			final := peerMessage{typ: message.Acknowledgement, code: codes.Changed, messageID: last.MessageID(), block: message.Block1, num: 1}
			if tt.req == message.NonConfirmable {
				final.typ, final.messageID = message.NonConfirmable, 102
			}
			h.inject(t, last, final)
			requireResult(t, result, codes.Changed, nil)
		})
	}
}

// An ACK that matches the last block but acknowledges the block before it ends
// the retransmission of the last block, so that block is sent again.
func TestMatchedACKOfBlockBeforeGetsLastBlock1Again(t *testing.T) {
	h := newExchangeHarness(t)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	result := startExchange(h, func() (*pool.Message, error) {
		return h.cc.Post(ctx, "/a", message.TextPlain, bytes.NewReader(make([]byte, 32)))
	})
	req := requireBlock(t, h, message.Block1, 0)
	for range 2 {
		h.inject(t, req, peerMessage{typ: message.Acknowledgement, code: codes.Continue, messageID: req.MessageID(), block: message.Block1, more: true})
		req = requireBlock(t, h, message.Block1, 1)
	}
	h.inject(t, req, peerMessage{typ: message.Acknowledgement, code: codes.Changed, messageID: req.MessageID(), block: message.Block1, num: 1})
	requireResult(t, result, codes.Changed, nil)
}

// Only a duplicate is ignored: a Block2 block that is the answer to the
// request, or that the peer sent again in a message of its own, still
// continues the transfer, and a late one may come in an ACK after an Empty ACK.
func TestBlock2BlockThatIsNoDuplicateIsHandled(t *testing.T) {
	block := bytes.Repeat([]byte{'0'}, 16)
	get := func(ctx context.Context, h *exchangeHarness, num int64) (<-chan exchangeResult, *pool.Message) {
		result := startExchange(h, func() (*pool.Message, error) {
			req, err := h.cc.NewGetRequest(ctx, "/a")
			if err != nil {
				return nil, err
			}
			if num > 0 {
				value, err := blockwise.EncodeBlockOption(blockwise.SZX16, num, false)
				if err != nil {
					return nil, err
				}
				req.SetOptionUint32(message.Block2, value)
			}
			return h.cc.Do(req)
		})
		return result, receiveWrite(t, h)
	}
	run := func(name string, f func(ctx context.Context, t *testing.T, h *exchangeHarness)) {
		t.Run(name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			f(ctx, t, newExchangeHarness(t))
		})
	}
	emptyACK := func(req *pool.Message) peerMessage {
		return peerMessage{typ: message.Acknowledgement, code: codes.Empty, messageID: req.MessageID()}
	}
	run("ACK of the next request with the same block", func(ctx context.Context, t *testing.T, h *exchangeHarness) {
		_, req := get(ctx, h, 0)
		for range 2 {
			h.inject(t, req, peerMessage{typ: message.Acknowledgement, code: codes.Content, messageID: req.MessageID(), block: message.Block2, more: true, body: block})
			req = requireBlock(t, h, message.Block2, 1)
		}
	})
	run("same block in separate responses", func(ctx context.Context, t *testing.T, h *exchangeHarness) {
		h.cc.Transmission().SetTransmissionNStart(2)
		_, req := get(ctx, h, 0)
		h.inject(t, req, emptyACK(req))
		for messageID := range int32(2) {
			h.inject(t, req, peerMessage{typ: message.NonConfirmable, code: codes.Content, messageID: messageID, block: message.Block2, more: true, body: block})
			requireBlock(t, h, message.Block2, 1)
		}
	})
	run("late ACK with the first block", func(ctx context.Context, t *testing.T, h *exchangeHarness) {
		_, req := get(ctx, h, 0)
		h.inject(t, req, emptyACK(req))
		h.inject(t, req, peerMessage{typ: message.Acknowledgement, code: codes.Content, messageID: req.MessageID(), block: message.Block2, more: true, body: block})
		requireBlock(t, h, message.Block2, 1)
	})
	run("late ACK with the first block of another representation", func(ctx context.Context, t *testing.T, h *exchangeHarness) {
		_, req := get(ctx, h, 0)
		h.inject(t, req, peerMessage{typ: message.Acknowledgement, code: codes.Content, messageID: req.MessageID(), block: message.Block2, more: true, body: block, etag: []byte{1}})
		req = requireBlock(t, h, message.Block2, 1)
		h.inject(t, req, emptyACK(req))
		h.inject(t, req, peerMessage{typ: message.Acknowledgement, code: codes.Content, messageID: req.MessageID(), block: message.Block2, more: true, body: block, etag: []byte{2}})
		requireBlock(t, h, message.Block2, 1)
	})
	run("late ACK with the requested last block", func(ctx context.Context, t *testing.T, h *exchangeHarness) {
		result, req := get(ctx, h, 2)
		h.inject(t, req, emptyACK(req))
		h.inject(t, req, peerMessage{typ: message.Acknowledgement, code: codes.Content, messageID: req.MessageID(), block: message.Block2, num: 2, body: block})
		requireResult(t, result, codes.Content, block)
	})
	run("late ACK with the requested block of a longer body", func(ctx context.Context, t *testing.T, h *exchangeHarness) {
		_, req := get(ctx, h, 2)
		h.inject(t, req, emptyACK(req))
		h.inject(t, req, peerMessage{typ: message.Acknowledgement, code: codes.Content, messageID: req.MessageID(), block: message.Block2, num: 2, more: true, body: block})
		// The body is fetched from its start.
		requireBlock(t, h, message.Block2, 0)
	})
}
