package blockwise

import (
	"bytes"
	"sync"
	"testing"

	"github.com/plgd-dev/go-coap/v3/message"
	"github.com/plgd-dev/go-coap/v3/message/codes"
	"github.com/plgd-dev/go-coap/v3/message/pool"
	"github.com/stretchr/testify/require"
)

// collectErrors makes c record the errors its block-wise layer reports.
func (c *observeBlock2Client) collectErrors() func() []error {
	var mu sync.Mutex
	var errs []error
	c.bw.errors = func(err error) {
		mu.Lock()
		defer mu.Unlock()
		errs = append(errs, err)
	}
	return func() []error {
		mu.Lock()
		defer mu.Unlock()
		return append([]error(nil), errs...)
	}
}

// A reply to the continuation of a notification that is rejected as too large
// ends the continuation, and its transfer, and the Do that waits for the first
// notification learns of the rejection: a later block of the old
// representation must neither complete the transfer and be delivered as the
// notification, nor restart it. The reply is the whole new representation in
// block 0 (RFC 7959 section 2.4), or a later block of the transfer.
func TestObserveBlock2OversizedReplyEndsContinuation(t *testing.T) {
	body := bytes.Repeat([]byte("0123456789abcdef"), 3)
	for _, tc := range []struct {
		name  string
		reply func(c *observeBlock2Client, continuation message.Token) *pool.Message
	}{
		{name: "single block reply", reply: func(c *observeBlock2Client, continuation message.Token) *pool.Message {
			return blockOf(c.t, []byte("new"), continuation, 0)
		}},
		{name: "later block", reply: func(c *observeBlock2Client, continuation message.Token) *pool.Message {
			return c.blockWithoutObserve(continuation, 1)
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			token := message.Token{0x42}
			c := newObserveBlock2Client(t, codes.GET, token, body)
			errs := c.collectErrors()
			c.bw.SetMaxReassembledPayloadSize(1024)
			req := c.receive(c.block(token, 0, 7))
			require.NotNil(t, req)
			continuation := req.Token()
			require.Equal(t, int64(1), requestedBlock(t, req))
			element := c.bw.sendingMessagesCache.Load(tokenExchangeKey(continuation))
			require.NotNil(t, element)
			var failed []error
			element.Data().fail = func(err error) { failed = append(failed, err) }

			reply := tc.reply(c, continuation)
			reply.SetOptionUint32(message.Size2, 4096)
			require.Nil(t, c.receive(reply))
			require.NotEmpty(t, errs())
			require.ErrorIs(t, errs()[0], ErrRequestEntityTooLarge)
			require.Len(t, failed, 1, "the Do waiting for the first notification learns of the rejection")
			require.ErrorIs(t, failed[0], ErrRequestEntityTooLarge)
			require.Empty(t, c.delivered)
			require.Zero(t, c.bw.sendingMessagesCache.Length(), "the rejected reply ends the continuation")
			require.Zero(t, c.bw.receivingMessagesCache.Length(), "the transfer ends with its continuation")

			// The last block of the old representation completes nothing,
			// and restarts nothing.
			require.Nil(t, c.receive(c.blockWithoutObserve(continuation, 2)))
			require.Empty(t, c.delivered, "the old representation must not be delivered")

			// The observation goes on: the next notification is reassembled.
			req = c.receive(c.block(token, 0, 8))
			require.NotNil(t, req)
			for req != nil {
				req = c.receive(c.blockWithoutObserve(req.Token(), requestedBlock(t, req)))
			}
			require.Len(t, c.delivered, 1)
			c.requireDelivered(0, 8, body)
		})
	}
}

// A Block2 block rejected for its representation ends the continuation, and
// the Do that waits for the first notification learns of the rejection only
// when the rejection is the first reply to end the continuation. Here a
// success reply comes while the rejection is reported: either the rejection
// is reported and the reply dropped, or the reply is delivered and Do is not
// failed, never both.
func TestObserveBlock2RejectedBlockFailsDoOnlyWhenItEndsContinuation(t *testing.T) {
	token := message.Token{0x42}
	body := bytes.Repeat([]byte("0123456789abcdef"), 3)
	c := newObserveBlock2Client(t, codes.FETCH, token, body)
	errs := c.collectErrors()
	first := c.taggedBlock(token, 0, []byte("v1"))
	first.SetObserve(7)
	req := c.receive(first)
	require.NotNil(t, req)
	continuation := req.Token()

	element := c.bw.sendingMessagesCache.Load(tokenExchangeKey(continuation))
	require.NotNil(t, element)
	var failed []error
	element.Data().fail = func(err error) {
		failed = append(failed, err)
		// A success reply to the continuation, handled meanwhile.
		require.Nil(t, c.receive(continuationReply(continuation, codes.Content, []byte("whole"))))
	}

	require.Nil(t, c.receive(c.taggedBlock(continuation, 1, []byte("v2"))))
	require.NotEmpty(t, errs())
	require.ErrorIs(t, errs()[0], ErrBlock2ETagMismatch)
	require.Len(t, failed, 1, "the rejection ends the continuation, so Do learns of it")
	require.ErrorIs(t, failed[0], ErrBlock2ETagMismatch)
	for _, msg := range c.delivered {
		// A reply that answers no continuation is passed on with its own
		// token, which no request uses any more.
		require.NotEqual(t, token, msg.Token(), "a reply to a continuation that was rejected must not be delivered as the notification")
	}
	require.Zero(t, c.bw.sendingMessagesCache.Length())
	require.Zero(t, c.bw.receivingMessagesCache.Length())
}
