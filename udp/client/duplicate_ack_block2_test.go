package client

import (
	"bytes"
	"context"
	"strconv"
	"testing"
	"time"

	"github.com/plgd-dev/go-coap/v3/message"
	"github.com/plgd-dev/go-coap/v3/message/codes"
	"github.com/plgd-dev/go-coap/v3/message/pool"
	"github.com/plgd-dev/go-coap/v3/net/blockwise"
	"github.com/stretchr/testify/require"
)

// block2Peer answers requests for the blocks of a body in ACKs, and sends
// every ACK twice.
type block2Peer struct {
	h *exchangeHarness
	// blocks is the number of blocks of a body.
	blocks int64
	// changeAt is the index of the request from which on the peer serves
	// another representation, or 0.
	changeAt int
	// observe adds Observe to the first response.
	observe bool
	// late, when set, returns the indexes of the ACKs that arrive again once
	// the client has sent the request after the one with index i.
	late func(i int) []int
	acks []sentACK
}

type sentACK struct {
	req *pool.Message
	ack peerMessage
}

func block2Body(representation byte, blocks int64) []byte {
	return bytes.Repeat([]byte{representation}, int(blocks)*16)
}

// repeat sends the ACK with index i again.
func (p *block2Peer) repeat(t *testing.T, i int) {
	t.Helper()
	p.h.inject(t, p.acks[i].req, p.acks[i].ack)
}

// serve answers the requests of the client, which must be for the blocks nums.
func (p *block2Peer) serve(t *testing.T, nums ...int64) {
	t.Helper()
	for i, num := range nums {
		req := receiveWrite(t, p.h)
		var got int64
		if value, err := req.GetOptionUint32(message.Block2); err == nil {
			_, got, _, err = blockwise.DecodeBlockOption(value)
			require.NoError(t, err)
		}
		require.Equal(t, num, got, "request %d of %v", i, nums)
		if p.late != nil && i > 0 {
			for _, n := range p.late(i - 1) {
				p.repeat(t, n)
			}
		}
		representation := byte('a')
		if p.changeAt > 0 && i >= p.changeAt {
			representation = 'b'
		}
		p.acks = append(p.acks, sentACK{req: req, ack: peerMessage{
			typ: message.Acknowledgement, code: codes.Content, messageID: req.MessageID(),
			block: message.Block2, num: num, more: num < p.blocks-1,
			body: block2Body(representation, 1), etag: []byte{representation}, observe: p.observe && i == 0,
		}})
		p.repeat(t, i)
		p.repeat(t, i)
	}
}

// A duplicate ACK with the first block of a notification, the response to a
// registration, does not fetch the rest of it again, neither at once nor once
// the rest has come.
func TestDuplicateACKOfRegistrationFetchesRestOnce(t *testing.T) {
	for _, nStart := range []uint32{1, 2} {
		t.Run("NSTART "+strconv.Itoa(int(nStart)), func(t *testing.T) {
			h := newExchangeHarness(t)
			h.cc.Transmission().SetTransmissionNStart(nStart)
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			notifications := make(chan []byte, 8)
			registered := make(chan error, 1)
			go func() {
				_, err := h.cc.Observe(ctx, "/a", func(r *pool.Message) {
					body, err := r.ReadBody()
					if err != nil {
						t.Errorf("read notification: %v", err)
					}
					notifications <- body
				})
				registered <- err
			}()
			peer := &block2Peer{h: h, blocks: 4, observe: true, late: func(int) []int { return []int{0} }}
			peer.serve(t, 0, 1, 2, 3)
			require.NoError(t, <-registered)
			require.Equal(t, block2Body('a', 4), <-notifications)
			for i := range peer.acks {
				peer.repeat(t, i)
			}
			requireNothingWritten(t, h)
			require.Empty(t, notifications)
			require.Empty(t, h.errors())
		})
	}
}

// firstBlocks returns the numbers of the first n blocks.
func firstBlocks(n int64) []int64 {
	nums := make([]int64, 0, n)
	for num := range n {
		nums = append(nums, num)
	}
	return nums
}

// The same for a late copy after a notification of many blocks.
func TestDuplicateACKOfRegistrationAfterManyBlocks(t *testing.T) {
	const blocks = 70
	h := newExchangeHarness(t)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	notifications := make(chan []byte, 8)
	registered := make(chan error, 1)
	go func() {
		_, err := h.cc.Observe(ctx, "/a", func(r *pool.Message) {
			body, err := r.ReadBody()
			if err != nil {
				t.Errorf("read notification: %v", err)
			}
			notifications <- body
		})
		registered <- err
	}()
	peer := &block2Peer{h: h, blocks: blocks, observe: true}
	peer.serve(t, firstBlocks(blocks)...)
	require.NoError(t, <-registered)
	require.Equal(t, block2Body('a', blocks), <-notifications)
	peer.repeat(t, 0)
	requireNothingWritten(t, h)
	require.Empty(t, notifications)
}

// A copy of an ACK with a block of the old representation that comes many
// blocks later does not discard blocks of the new one either, also while its
// block 0 is awaited.
func TestDuplicateACKOfOldRepresentationAfterManyBlocks(t *testing.T) {
	const blocks, changeAt = 75, 70
	h := newExchangeHarness(t)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	result := startExchange(h, func() (*pool.Message, error) { return h.cc.Get(ctx, "/a") })
	peer := &block2Peer{h: h, blocks: blocks, changeAt: changeAt, late: func(i int) []int {
		if i < changeAt {
			return nil
		}
		return []int{0, 1, 2, 1}
	}}
	peer.serve(t, append(firstBlocks(changeAt+1), firstBlocks(blocks)...)...)
	requireResult(t, result, codes.Content, block2Body('b', blocks))
	requireNothingWritten(t, h)
	require.Empty(t, h.errors())
}

// When the representation changes in a transfer, a duplicate of the ACK that
// tells so requests block 0 of the new one once, and a late copy of an ACK
// with a block of the old one does not discard blocks of the new one.
func TestDuplicateACKWhenRepresentationChanges(t *testing.T) {
	for _, tt := range []struct {
		name string
		late func(i int) []int
	}{
		{name: "immediate copies"},
		{name: "late copies of old block 0", late: func(int) []int { return []int{0} }},
		{name: "late copies of old block 1", late: func(i int) []int {
			if i < 3 {
				return nil
			}
			return []int{1, 1}
		}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			h := newExchangeHarness(t)
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			result := startExchange(h, func() (*pool.Message, error) { return h.cc.Get(ctx, "/a") })
			peer := &block2Peer{h: h, blocks: 6, changeAt: 2, late: tt.late}
			peer.serve(t, 0, 1, 2, 0, 1, 2, 3, 4, 5)
			requireResult(t, result, codes.Content, block2Body('b', 6))
			requireNothingWritten(t, h)
			require.Empty(t, h.errors())
		})
	}
}

// A request for a later block fetches the whole body when more blocks follow
// it; a duplicate of its ACK does not do so again.
func TestDuplicateACKOfRequestedBlock(t *testing.T) {
	h := newExchangeHarness(t)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	result := startExchange(h, func() (*pool.Message, error) {
		req, err := h.cc.NewGetRequest(ctx, "/a")
		if err != nil {
			return nil, err
		}
		value, err := blockwise.EncodeBlockOption(blockwise.SZX16, 2, false)
		if err != nil {
			return nil, err
		}
		req.SetOptionUint32(message.Block2, value)
		return h.cc.Do(req)
	})
	peer := &block2Peer{h: h, blocks: 6}
	peer.serve(t, 2, 0, 1, 2, 3, 4, 5)
	requireResult(t, result, codes.Content, block2Body('a', 6))
	requireNothingWritten(t, h)
}

// The first response may come in an ACK after an Empty ACK, which matches no
// outstanding message any more. It is no duplicate, as no response came
// before: a registration fetches the rest of it, and an upload written with
// WriteMessage goes on.
func TestLateFirstResponseAfterEmptyACKIsHandled(t *testing.T) {
	t.Run("DoObserve", func(t *testing.T) {
		h := newExchangeHarness(t)
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		notifications := make(chan []byte, 8)
		registered := make(chan error, 1)
		go func() {
			_, err := h.cc.Observe(ctx, "/a", func(r *pool.Message) {
				body, err := r.ReadBody()
				if err != nil {
					t.Errorf("read notification: %v", err)
				}
				notifications <- body
			})
			registered <- err
		}()
		req := receiveWrite(t, h)
		h.inject(t, req, peerMessage{typ: message.Acknowledgement, code: codes.Empty, messageID: req.MessageID()})
		first := peerMessage{typ: message.Acknowledgement, code: codes.Content, messageID: req.MessageID(), block: message.Block2, more: true, body: block2Body('a', 1), observe: true}
		h.inject(t, req, first)
		h.inject(t, req, first)
		rest := requireBlock(t, h, message.Block2, 1)
		h.inject(t, rest, peerMessage{typ: message.Acknowledgement, code: codes.Content, messageID: rest.MessageID(), block: message.Block2, num: 1, body: block2Body('b', 1)})
		require.NoError(t, <-registered)
		require.Equal(t, append(block2Body('a', 1), block2Body('b', 1)...), <-notifications)
		requireNothingWritten(t, h)
	})
	t.Run("WriteMessage", func(t *testing.T) {
		h := newExchangeHarness(t)
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		written, err := h.cc.NewObserveRequest(ctx, "/a")
		require.NoError(t, err)
		written.SetCode(codes.FETCH)
		written.SetContentFormat(message.TextPlain)
		written.SetBody(bytes.NewReader(make([]byte, 32)))
		writeErr := make(chan error, 1)
		go func() { writeErr <- h.cc.WriteMessage(written) }()
		first := requireBlock(t, h, message.Block1, 0)
		h.inject(t, first, peerMessage{typ: message.Acknowledgement, code: codes.Empty, messageID: first.MessageID()})
		require.NoError(t, <-writeErr)
		h.inject(t, first, peerMessage{typ: message.Acknowledgement, code: codes.Continue, messageID: first.MessageID(), block: message.Block1, more: true})
		requireBlock(t, h, message.Block1, 1)
	})
}
