package blockwise

import (
	"bytes"
	"testing"
	"time"

	"github.com/plgd-dev/go-coap/v3/message"
	"github.com/plgd-dev/go-coap/v3/message/codes"
	"github.com/plgd-dev/go-coap/v3/message/pool"
	"github.com/plgd-dev/go-coap/v3/net/responsewriter"
	"github.com/stretchr/testify/require"
)

// handleWithLargeReply handles a received message of code with a handler that
// sets a message of replyCode with a body of several blocks, and reports
// whether the message to send has the option block.
func handleWithLargeReply(t *testing.T, r *block1Receiver, code, replyCode codes.Code, block message.OptionID) bool {
	t.Helper()
	msg := r.cc.AcquireMessage(t.Context())
	defer r.cc.ReleaseMessage(msg)
	msg.SetCode(code)
	msg.SetToken(r.token)
	reply := r.cc.AcquireMessage(t.Context())
	reply.SetToken(r.token)
	w := responsewriter.New(reply, r.cc)
	defer func() { r.cc.ReleaseMessage(w.Message()) }()
	r.bw.Handle(w, msg, SZX1024, 64*1024, r.remote, func(w *responsewriter.ResponseWriter[*testClient], _ *pool.Message) {
		require.NoError(t, w.SetResponse(replyCode, message.TextPlain, bytes.NewReader(make([]byte, 2*testBlock1Size+100))))
	})
	return w.Message().HasOption(block)
}

func TestReplyToNonRequestIsNotStored(t *testing.T) {
	const reserved1xx, reserved6xx, unknownSignal = codes.Code(0x25), codes.Code(0xc5), codes.Code(0xe6)
	for _, code := range []codes.Code{codes.Content, codes.NotFound, codes.InternalServerError, reserved1xx, reserved6xx, unknownSignal} {
		t.Run(code.String(), func(t *testing.T) {
			r := newBlock1Receiver(t, time.Minute)
			require.False(t, handleWithLargeReply(t, r, code, codes.Content, message.Block2))
			require.Zero(t, r.bw.sendingMessagesCache.Length())

			_, payload, handlerCalls := continueWriteMessageBlock2(t, r, codes.GET, r.token, r.remote, nil)
			require.Empty(t, payload)
			require.Equal(t, 1, handlerCalls)
		})
	}
}

func TestRequestSetForResponseIsSentInBlocks(t *testing.T) {
	r := newBlock1Receiver(t, time.Minute)
	require.True(t, handleWithLargeReply(t, r, codes.Content, codes.POST, message.Block1))
	require.Equal(t, 1, r.bw.sendingMessagesCache.Length())
}
