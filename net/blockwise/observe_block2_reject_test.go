package blockwise

import (
	"bytes"
	"context"
	"sync"
	"testing"
	"time"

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

// As TestObserveBlock2OversizedReplyEndsContinuation, for the limit of
// received responses.
func TestObserveBlock2ReplyOverResponseLimitEndsContinuation(t *testing.T) {
	body := bytes.Repeat([]byte("0123456789abcdef"), 3)
	for _, tc := range []struct {
		name  string
		reply func(c *observeBlock2Client, continuation message.Token) *pool.Message
	}{
		{name: contentWithoutBlock2, reply: func(_ *observeBlock2Client, continuation message.Token) *pool.Message {
			return continuationReply(continuation, codes.Content, bytes.Repeat([]byte("x"), 2048))
		}},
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
			c.bw.SetMaxReceiveResponseBodySize(1024)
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

// The first block of a notification whose Size2 is over the limit of received
// responses starts no continuation, also when the sending cache is full: the
// notification is reported and dropped as handled, and the Do waiting for it
// gets ErrRequestEntityTooLarge, not ErrSendingMessagesCacheFull.
func TestObserveBlock2OversizedFirstBlockStartsNoContinuation(t *testing.T) {
	body := bytes.Repeat([]byte("0123456789abcdef"), 3)
	for _, cacheFull := range []bool{false, true} {
		t.Run(map[bool]string{false: "cache free", true: "cache full"}[cacheFull], func(t *testing.T) {
			token := message.Token{0x42}
			c := newObserveBlock2Client(t, codes.GET, token, body)
			errs := c.collectErrors()
			c.bw.SetMaxReceiveResponseBodySize(1024)
			failure := newResponseFailure()
			c.bw.getSentRequestFromOutside = func(tok message.Token) (*pool.Message, bool) {
				if !bytes.Equal(tok, token) {
					return nil, false
				}
				msg := pool.NewMessage(withResponseFailure(context.Background(), failure))
				msg.SetCode(c.registration.Code())
				msg.SetToken(c.registration.Token())
				msg.ResetOptionsTo(c.registration.Options())
				return msg, true
			}
			stored := 0
			if cacheFull {
				c.bw.SetSendingMessagesCacheMaxEntries(1)
				msg := c.bw.cc.AcquireMessage(t.Context())
				msg.SetCode(codes.Content)
				_, _, err := c.bw.storeSendingMessage(testKey(1), newSendingMessage(msg), time.Now().Add(time.Minute))
				require.NoError(t, err)
				stored = 1
			}

			first := c.block(token, 0, 7)
			first.SetOptionUint32(message.Size2, 4096)
			require.Nil(t, c.receive(first), "no continuation is requested")
			require.Len(t, errs(), 1)
			require.ErrorIs(t, errs()[0], ErrRequestEntityTooLarge)
			require.ErrorIs(t, failure.error(), ErrRequestEntityTooLarge)
			require.Empty(t, c.delivered)
			require.Equal(t, stored, c.bw.sendingMessagesCache.Length())
			require.Zero(t, c.bw.receivingMessagesCache.Length())
		})
	}
}

// A notification refused for its size before OSCORE verified it, a block of
// an OSCORE Outer Block-wise transfer, is reported and dropped, but does not
// end the Do that waits for the first notification: in one block, and as the
// first block of a notification in several.
func TestObserveBlock2UnverifiedOversizedNotificationKeepsDo(t *testing.T) {
	body := bytes.Repeat([]byte("0123456789abcdef"), 3)
	for _, tc := range []struct {
		name  string
		block func(c *observeBlock2Client, token message.Token) *pool.Message
	}{
		{name: "one block", block: func(c *observeBlock2Client, token message.Token) *pool.Message {
			msg := blockOf(c.t, []byte("small"), token, 0)
			msg.SetObserve(7)
			return msg
		}},
		{name: "first of several", block: func(c *observeBlock2Client, token message.Token) *pool.Message {
			return c.block(token, 0, 7)
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			token := message.Token{0x42}
			c := newObserveBlock2Client(t, codes.GET, token, body)
			errs := c.collectErrors()
			c.bw.SetMaxReceiveResponseBodySize(1024)
			failure := newResponseFailure()
			c.bw.getSentRequestFromOutside = func(tok message.Token) (*pool.Message, bool) {
				if !bytes.Equal(tok, token) {
					return nil, false
				}
				msg := pool.NewMessage(withResponseFailure(context.Background(), failure))
				msg.SetCode(c.registration.Code())
				msg.SetToken(c.registration.Token())
				msg.ResetOptionsTo(c.registration.Options())
				return msg, true
			}
			notification := tc.block(c, token)
			notification.SetOptionUint32(message.Size2, 4096)
			notification.SetOptionBytes(message.OSCORE, []byte{0x09, 0x02})
			require.Nil(t, c.receive(notification), "no continuation is requested")
			require.Len(t, errs(), 1)
			require.ErrorIs(t, errs()[0], ErrRequestEntityTooLarge)
			require.NoError(t, failure.error(), "an unverified notification must not end the Do")
			require.Empty(t, c.delivered)
			require.Zero(t, c.bw.sendingMessagesCache.Length())
			require.Zero(t, c.bw.receivingMessagesCache.Length())
		})
	}
}

// A reply without Block2 to the continuation of a notification that is over
// the limit of received responses, but not yet verified by OSCORE, is
// reported and dropped and changes nothing: the continuation goes on, the Do
// that waits for the first notification is not failed, and the authentic
// blocks still complete the notification.
func TestObserveBlock2UnverifiedOversizedContinuationReplyKeepsContinuation(t *testing.T) {
	for _, tc := range []struct {
		name          string
		protectedReq  bool
		protectedRepl bool
	}{
		{name: "protected reply", protectedRepl: true},
		{name: "unprotected reply to protected request", protectedReq: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			token := message.Token{0x42}
			body := bytes.Repeat([]byte("0123456789abcdef"), 3)
			c := newObserveBlock2Client(t, codes.GET, token, body)
			errs := c.collectErrors()
			c.bw.SetMaxReceiveResponseBodySize(1024)
			req := c.receive(c.block(token, 0, 7))
			require.NotNil(t, req)
			continuation := req.Token()
			element := c.bw.sendingMessagesCache.Load(tokenExchangeKey(continuation))
			require.NotNil(t, element)
			var failed []error
			element.Data().fail = func(err error) { failed = append(failed, err) }
			if tc.protectedReq {
				element.Data().mutex.Lock()
				element.Data().SetOptionBytes(message.OSCORE, []byte{0x09, 0x01})
				element.Data().mutex.Unlock()
			}

			reply := continuationReply(continuation, codes.Content, bytes.Repeat([]byte("x"), 2048))
			if tc.protectedRepl {
				reply.SetOptionBytes(message.OSCORE, []byte{0x09, 0x02})
			}
			require.Nil(t, c.receive(reply))
			require.Len(t, errs(), 1)
			require.ErrorIs(t, errs()[0], ErrRequestEntityTooLarge)
			require.Empty(t, failed, "an unverified reply must not end the Do")
			require.Empty(t, c.delivered)
			require.Equal(t, 1, c.bw.sendingMessagesCache.Length(), "the continuation goes on")
			if tc.protectedReq {
				// The authentic blocks below answer the protected request.
				element.Data().mutex.Lock()
				element.Data().Remove(message.OSCORE)
				element.Data().mutex.Unlock()
			}

			for req != nil {
				req = c.receive(c.blockWithoutObserve(req.Token(), requestedBlock(t, req)))
			}
			require.Len(t, c.delivered, 1)
			c.requireDelivered(0, 7, body)
			require.Empty(t, failed)
		})
	}
}
