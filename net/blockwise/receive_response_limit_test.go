package blockwise

import (
	"bytes"
	"context"
	"errors"
	"net"
	"sync"
	"testing"
	"time"

	"github.com/plgd-dev/go-coap/v3/message"
	"github.com/plgd-dev/go-coap/v3/message/codes"
	"github.com/plgd-dev/go-coap/v3/message/pool"
	"github.com/plgd-dev/go-coap/v3/net/responsewriter"
	"github.com/stretchr/testify/require"
)

// A Block2 response is not reassembled beyond the limit of received
// responses: a block whose Size2, or whose payload at its offset, exceeds it
// ends the transfer before the next block is requested. Received Block1
// requests are not subject to it.
func TestMaxReceiveResponseBodySize(t *testing.T) {
	block := bytes.Repeat([]byte{1}, 16)
	t.Run("Size2 of the first block", func(t *testing.T) {
		s := newStaleGuardTransfer(t, codes.Content, message.Block2)
		s.bw.SetMaxReceiveResponseBodySize(20)
		s.handle(t.Context(), 0, true, bytes.NewReader(block), 1024)
		require.Len(t, s.errs, 1)
		require.ErrorIs(t, s.errs[0], ErrRequestEntityTooLarge)
		require.Zero(t, s.bw.receivingMessagesCache.Length())
		require.Empty(t, s.delivered)
	})
	t.Run("payload at the offset of a later block", func(t *testing.T) {
		s := newStaleGuardTransfer(t, codes.Content, message.Block2)
		s.bw.SetMaxReceiveResponseBodySize(20)
		s.handle(t.Context(), 0, true, bytes.NewReader(block), 0)
		require.Empty(t, s.errs)
		require.Equal(t, 1, s.bw.receivingMessagesCache.Length())
		s.handle(t.Context(), 1, true, bytes.NewReader(block), 0)
		require.Len(t, s.errs, 1)
		require.ErrorIs(t, s.errs[0], ErrRequestEntityTooLarge)
		require.Zero(t, s.bw.receivingMessagesCache.Length())
		require.Empty(t, s.delivered)
	})
	t.Run("within the limit", func(t *testing.T) {
		s := newStaleGuardTransfer(t, codes.Content, message.Block2)
		s.bw.SetMaxReceiveResponseBodySize(int64(len(staleGuardBody)))
		s.first()
		s.last()
		require.Empty(t, s.errs)
		require.Equal(t, [][]byte{staleGuardBody}, s.delivered)
	})
	t.Run("no limit", func(t *testing.T) {
		for _, size := range []int64{0, -1} {
			s := newStaleGuardTransfer(t, codes.Content, message.Block2)
			s.bw.SetMaxReceiveResponseBodySize(size)
			s.handle(t.Context(), 0, true, bytes.NewReader(staleGuardFirst), 1<<30)
			s.last()
			require.Empty(t, s.errs)
			require.Equal(t, [][]byte{staleGuardBody}, s.delivered)
		}
	})
	t.Run("lower reassembled payload limit", func(t *testing.T) {
		s := newStaleGuardTransfer(t, codes.Content, message.Block2)
		s.bw.SetMaxReceiveResponseBodySize(1024)
		s.bw.SetMaxReassembledPayloadSize(20)
		s.handle(t.Context(), 0, true, bytes.NewReader(block), 0)
		s.handle(t.Context(), 1, true, bytes.NewReader(block), 0)
		require.Len(t, s.errs, 1)
		require.ErrorIs(t, s.errs[0], ErrRequestEntityTooLarge)
	})
	t.Run("Block1 request", func(t *testing.T) {
		s := newStaleGuardTransfer(t, codes.PUT, message.Block1)
		s.bw.SetMaxReceiveResponseBodySize(1)
		s.first()
		s.last()
		require.Empty(t, s.errs)
		require.Equal(t, [][]byte{staleGuardBody}, s.delivered)
	})
}

// A Block2 response refused for its size ends the Do that waits for it, but
// only when OSCORE does not still have to verify who sent it: a forged block
// of an OSCORE Outer Block-wise transfer, or a forged block that answers a
// protected request, is dropped and reported but changes nothing else, so the
// authentic blocks still complete the response.
func TestMaxReceiveResponseBodySizeEndsDoOnlyForVerifiedResponse(t *testing.T) {
	block := bytes.Repeat([]byte{1}, 16)
	for _, tc := range []struct {
		name             string
		protectedBlock   bool
		protectedRequest bool
		wantFailed       bool
	}{
		{name: "plaintext", wantFailed: true},
		{name: "outer block-wise block", protectedBlock: true},
		{name: "plaintext block to a protected request", protectedRequest: true},
	} {
		for _, later := range []bool{false, true} {
			name := tc.name + " first block"
			if later {
				name = tc.name + " later block"
			}
			t.Run(name, func(t *testing.T) {
				s := newStaleGuardTransfer(t, codes.Content, message.Block2)
				s.bw.SetMaxReceiveResponseBodySize(40)
				failure := newResponseFailure()
				s.requestCtx = withResponseFailure(context.Background(), failure)
				s.protectedRequest = tc.protectedRequest
				if tc.protectedBlock {
					s.decorate = func(_ int64, msg *pool.Message) {
						msg.SetOptionBytes(message.OSCORE, []byte{0x09, 0x02})
					}
				}
				forged := int64(0)
				if later {
					s.handle(t.Context(), 0, true, bytes.NewReader(block), 0)
					forged = 1
				}
				// A forged block announces a size over the limit.
				s.handle(t.Context(), forged, true, bytes.NewReader(block), 1024)
				require.Len(t, s.errs, 1)
				require.ErrorIs(t, s.errs[0], ErrRequestEntityTooLarge)
				require.Empty(t, s.delivered)
				if tc.wantFailed {
					require.ErrorIs(t, failure.error(), ErrRequestEntityTooLarge)
					require.Zero(t, s.bw.receivingMessagesCache.Length())
					return
				}
				require.NoError(t, failure.error(), "an unverified block must not end the Do")
				require.Equal(t, int(forged), s.bw.receivingMessagesCache.Length(), "an unverified block must not end the transfer")
				// The authentic blocks complete the response.
				if !later {
					s.handle(t.Context(), 0, true, bytes.NewReader(block), 0)
				}
				s.handle(t.Context(), 1, false, bytes.NewReader(block), 0)
				require.Len(t, s.errs, 1)
				require.Equal(t, [][]byte{bytes.Repeat([]byte{1}, 32)}, s.delivered)
				require.NoError(t, failure.error())
			})
		}
	}
}

// deadlineHookContext runs onDeadline, once it is armed, the first time
// Deadline is called. A Block2 block reads the deadline of the request it
// answers after it found that request, before it looks up its transfer.
type deadlineHookContext struct {
	context.Context
	mutex      sync.Mutex
	onDeadline func()
}

func (c *deadlineHookContext) arm(onDeadline func()) {
	c.mutex.Lock()
	defer c.mutex.Unlock()
	c.onDeadline = onDeadline
}

func (c *deadlineHookContext) Deadline() (time.Time, bool) {
	c.mutex.Lock()
	hook := c.onDeadline
	c.onDeadline = nil
	c.mutex.Unlock()
	if hook != nil {
		hook()
	}
	return c.Context.Deadline()
}

// A block refused for its size, found to answer a request that ends while
// the block waits, must not drop the partial response to the next request,
// which reuses the token once the first one ended: the size decision was made
// for the request that ended, and its failure reaches only that request.
func TestMaxReceiveResponseBodySizeKeepsTransferOfNextRequest(t *testing.T) {
	cc := newTestClient()
	remote := &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 5683}
	var errsMutex sync.Mutex
	var errs []error
	bw := New(cc, time.Minute, func(err error) {
		errsMutex.Lock()
		defer errsMutex.Unlock()
		errs = append(errs, err)
	}, nil)
	bw.SetMaxReceiveResponseBodySize(40)
	token := message.Token{7}
	var deliveredMutex sync.Mutex
	var delivered [][]byte
	receive := func(num int64, more bool, body []byte, size2 uint32) {
		resp := cc.AcquireMessage(context.Background())
		defer cc.ReleaseMessage(resp)
		resp.SetCode(codes.Content)
		resp.SetToken(token)
		resp.SetOptionBytes(message.ETag, []byte("v1"))
		value, err := EncodeBlockOption(SZX16, num, more)
		if err != nil {
			t.Errorf("cannot encode block option: %v", err)
			return
		}
		resp.SetOptionUint32(message.Block2, value)
		if size2 != 0 {
			resp.SetOptionUint32(message.Size2, size2)
		}
		resp.SetBody(bytes.NewReader(body))
		w := responsewriter.New(cc.AcquireMessage(context.Background()), cc)
		defer func() { cc.ReleaseMessage(w.Message()) }()
		bw.Handle(w, resp, SZX16, 1024, remote, func(_ *responsewriter.ResponseWriter[*testClient], r *pool.Message) {
			got, err := r.ReadBody()
			if err != nil {
				t.Errorf("cannot read reassembled body: %v", err)
			}
			deliveredMutex.Lock()
			defer deliveredMutex.Unlock()
			delivered = append(delivered, got)
		})
	}
	do := func(ctx context.Context, exchange func()) {
		req := cc.AcquireMessage(ctx)
		defer cc.ReleaseMessage(req)
		req.SetCode(codes.GET)
		req.SetToken(token)
		_, err := bw.Do(req, SZX16, 1024, remote, func(*pool.Message) (*pool.Message, error) {
			exchange()
			return nil, errAbandoned
		})
		if !errors.Is(err, errAbandoned) {
			t.Errorf("unexpected error of Do: %v", err)
		}
	}

	// The first request has a deadline, so a block reads it.
	deadlineCtx, cancel := context.WithTimeout(t.Context(), time.Minute)
	defer cancel()
	firstCtx := &deadlineHookContext{Context: deadlineCtx}
	firstSent := make(chan struct{})
	endFirst := make(chan struct{})
	firstDone := make(chan struct{})
	go func() {
		defer close(firstDone)
		do(firstCtx, func() {
			close(firstSent)
			<-endFirst
		})
	}()
	<-firstSent

	// A block of the response to the first request, over the limit, waits
	// once it found that request, until the first request ended and the
	// second one buffered block 0 of its response.
	paused := make(chan struct{})
	resume := make(chan struct{})
	firstCtx.arm(func() {
		close(paused)
		<-resume
	})
	staleDone := make(chan struct{})
	go func() {
		defer close(staleDone)
		receive(0, true, bytes.Repeat([]byte{9}, 16), 1024)
	}()
	<-paused
	close(endFirst)
	<-firstDone

	second := append(bytes.Repeat([]byte{1}, 16), bytes.Repeat([]byte{2}, 16)...)
	do(t.Context(), func() {
		receive(0, true, second[:16], 0)
		require.Equal(t, 1, bw.receivingMessagesCache.Length())
		close(resume)
		<-staleDone
		require.Equal(t, 1, bw.receivingMessagesCache.Length(),
			"a size refusal for the request that ended must not drop the transfer of the next one")
		receive(1, false, second[16:], 0)
	})
	deliveredMutex.Lock()
	defer deliveredMutex.Unlock()
	require.Equal(t, [][]byte{second}, delivered)
	errsMutex.Lock()
	defer errsMutex.Unlock()
	require.Len(t, errs, 1)
	require.ErrorIs(t, errs[0], ErrRequestEntityTooLarge)
}
