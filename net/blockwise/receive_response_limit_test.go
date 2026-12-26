package blockwise

import (
	"bytes"
	"context"
	"testing"

	"github.com/plgd-dev/go-coap/v3/message"
	"github.com/plgd-dev/go-coap/v3/message/codes"
	"github.com/plgd-dev/go-coap/v3/message/pool"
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
