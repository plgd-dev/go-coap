package blockwise

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net"
	"testing"
	"time"

	"github.com/plgd-dev/go-coap/v3/message"
	"github.com/plgd-dev/go-coap/v3/message/codes"
	"github.com/plgd-dev/go-coap/v3/message/pool"
	"github.com/plgd-dev/go-coap/v3/net/observation"
	"github.com/plgd-dev/go-coap/v3/net/responsewriter"
	"github.com/stretchr/testify/require"
)

// observeBlock2Client drives the client side of an observation whose
// notifications are sent in Block2 blocks by a server that repeats Observe in
// every block.
type observeBlock2Client struct {
	t            *testing.T
	bw           *BlockWise[*testClient]
	registration *pool.Message
	remote       net.Addr
	body         []byte
	delivered    []*pool.Message
	// handled is what the last receive reported: a confirmable response
	// that is handled is acknowledged, otherwise it is reset.
	handled bool
}

func newObserveBlock2Client(t *testing.T, code codes.Code, token message.Token, body []byte) *observeBlock2Client {
	c := &observeBlock2Client{
		t:      t,
		remote: &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 5683},
		body:   body,
	}
	c.registration = pool.NewMessage(context.Background())
	c.registration.SetCode(code)
	c.registration.SetToken(token)
	require.NoError(t, c.registration.SetPath("/resource"))
	c.registration.SetObserve(0)
	// The observation is tracked outside the blockwise layer, as by the
	// observation handler of a connection.
	c.bw = New(newTestClient(), time.Hour, func(err error) { t.Error(err) }, func(tok message.Token) (*pool.Message, bool) {
		if !bytes.Equal(tok, token) {
			return nil, false
		}
		msg := pool.NewMessage(context.Background())
		msg.SetCode(c.registration.Code())
		msg.SetToken(c.registration.Token())
		msg.ResetOptionsTo(c.registration.Options())
		return msg, true
	})
	return c
}

// block returns block num of body in SZX16 blocks with the given token and Observe value.
func (c *observeBlock2Client) block(token message.Token, num int64, observe uint32) *pool.Message {
	resp := c.blockWithoutObserve(token, num)
	resp.SetObserve(observe)
	return resp
}

// blockWithoutObserve returns block num of body, as a server sends it in reply
// to a continuation (RFC 7959 section 2.6).
func (c *observeBlock2Client) blockWithoutObserve(token message.Token, num int64) *pool.Message {
	return blockOf(c.t, c.body, token, num)
}

func blockOf(t *testing.T, body []byte, token message.Token, num int64) *pool.Message {
	start := num * SZX16.Size()
	end := min(start+SZX16.Size(), int64(len(body)))
	block, err := EncodeBlockOption(SZX16, num, end < int64(len(body)))
	require.NoError(t, err)
	resp := pool.NewMessage(context.Background())
	resp.SetCode(codes.Content)
	resp.SetToken(token)
	resp.SetContentFormat(message.AppOctets)
	resp.SetOptionUint32(message.Block2, block)
	resp.SetBody(bytes.NewReader(body[start:end]))
	return resp
}

// acquired counts the messages taken from the pool and not returned. Compared
// before and after a reply is handled, it shows that handling the reply
// returns what it takes, such as the copy of the request it answers and the
// message of its response writer. The messages of cache entries that the
// reply ends, such as the request of a continuation or a partial body, are
// left to the garbage collector, as for every entry the block-wise layer
// drops once it was published: a block handled at the same time may still
// read them.
func (c *observeBlock2Client) acquired() int {
	n := 0
	c.bw.cc.acquired.Range(func(any, any) bool {
		n++
		return true
	})
	return n
}

// requireDelivered checks that the i-th delivered message is the notification
// of the observation with the given Observe value and body.
func (c *observeBlock2Client) requireDelivered(i int, observe uint32, body []byte) {
	c.t.Helper()
	require.Greater(c.t, len(c.delivered), i)
	msg := c.delivered[i]
	require.Equal(c.t, c.registration.Token(), msg.Token())
	got, err := msg.Observe()
	require.NoError(c.t, err, "a notification must keep Observe, or it ends the observation")
	require.Equal(c.t, observe, got)
	_, err = msg.Body().Seek(0, io.SeekStart)
	require.NoError(c.t, err)
	data, err := msg.ReadBody()
	require.NoError(c.t, err)
	require.Equal(c.t, body, data)
}

// receive hands resp to the client and returns the request it sends in reply,
// or nil.
func (c *observeBlock2Client) receive(resp *pool.Message) *pool.Message {
	return c.receiveWithMaxSZX(resp, SZX16)
}

func (c *observeBlock2Client) receiveWithMaxSZX(resp *pool.Message, maxSZX SZX) *pool.Message {
	w := responsewriter.New(c.bw.cc.AcquireMessage(context.Background()), c.bw.cc)
	c.handled = c.bw.HandleWithResult(w, resp, maxSZX, 1024, c.remote, func(_ *responsewriter.ResponseWriter[*testClient], r *pool.Message) {
		c.delivered = append(c.delivered, r)
	})
	req := w.Message()
	if req.Code() != codes.GET && req.Code() != codes.FETCH {
		c.bw.cc.ReleaseMessage(req)
		return nil
	}
	return req
}

func requestedBlock(t *testing.T, req *pool.Message) int64 {
	t.Helper()
	v, err := req.GetOptionUint32(message.Block2)
	require.NoError(t, err)
	_, num, _, err := DecodeBlockOption(v)
	require.NoError(t, err)
	return num
}

// A Block2 block after the first that carries Observe and arrives on the
// observation token is not a notification (RFC 7959 §2.6), and the rest of the
// representation is never fetched with the observation token (RFC 7252 §5.3.1).
func TestObserveBlock2LaterBlockOnObservationTokenIsDropped(t *testing.T) {
	for _, code := range []codes.Code{codes.GET, codes.FETCH} {
		t.Run(code.String(), func(t *testing.T) {
			token := message.Token{0x42}
			c := newObserveBlock2Client(t, code, token, bytes.Repeat([]byte("0123456789abcdef"), 4))
			for _, num := range []int64{1, 3} {
				acquired := c.acquired()
				req := c.receive(c.block(token, num, 5))
				require.Nil(t, req, "no request may be sent for a later block on the observation token")
				require.True(t, c.handled, "a confirmable block must be acknowledged, not reset")
				require.Equal(t, acquired, c.acquired(), "a dropped block must not leak pooled messages")
			}
			require.Empty(t, c.delivered)

			// The observation goes on: the next notification is reassembled.
			req := c.receive(c.block(token, 0, 6))
			require.NotNil(t, req)
			require.NotEqual(t, token, req.Token())
			for req != nil {
				req = c.receive(c.block(req.Token(), requestedBlock(t, req), 6))
			}
			require.Len(t, c.delivered, 1)
			require.Equal(t, token, c.delivered[0].Token())
			body, err := c.delivered[0].ReadBody()
			require.NoError(t, err)
			require.Equal(t, c.body, body)
		})
	}
}

// The reassembled notification carries the Observe value of its first block,
// whatever the server repeats in the later ones.
func TestObserveBlock2NotificationKeepsFirstBlockObserve(t *testing.T) {
	token := message.Token{0x42}
	c := newObserveBlock2Client(t, codes.GET, token, bytes.Repeat([]byte("0123456789abcdef"), 3))
	req := c.receive(c.block(token, 0, 7))
	require.NotNil(t, req)
	continuation := req.Token()
	observe := uint32(8)
	for req != nil {
		require.Equal(t, continuation, req.Token())
		req = c.receive(c.block(req.Token(), requestedBlock(t, req), observe))
		observe++
	}
	require.Len(t, c.delivered, 1)
	require.Equal(t, token, c.delivered[0].Token())
	got, err := c.delivered[0].Observe()
	require.NoError(t, err)
	require.Equal(t, uint32(7), got)
}

// A continuation whose transfer was lost is restarted at block 0 with the
// same token. The block 0 answers the continuation, even when the server
// repeats Observe in it, so it starts no notification, and the representation
// is delivered under the observation token (RFC 7959 §2.6).
func TestObserveBlock2RestartedContinuationIsDeliveredToObservation(t *testing.T) {
	token := message.Token{0x42}
	c := newObserveBlock2Client(t, codes.GET, token, bytes.Repeat([]byte("0123456789abcdef"), 2))
	req := c.receive(c.block(token, 0, 7))
	require.NotNil(t, req)
	continuation := req.Token()
	require.NotEqual(t, token, continuation)
	require.Equal(t, int64(1), requestedBlock(t, req))

	// The transfer is lost, as when it expires.
	_, loaded := c.bw.receivingMessagesCache.LoadAndDelete(tokenExchangeKey(continuation))
	require.True(t, loaded)

	// Its last block then restarts it at block 0 on the continuation token.
	req = c.receive(c.block(continuation, 1, 8))
	require.NotNil(t, req)
	require.Equal(t, continuation, req.Token())
	require.Equal(t, int64(0), requestedBlock(t, req))

	req = c.receive(c.block(continuation, 0, 9))
	require.NotNil(t, req)
	require.Equal(t, continuation, req.Token(), "a restarted continuation must not start a notification")
	require.Equal(t, int64(1), requestedBlock(t, req))
	require.Nil(t, c.receive(c.block(continuation, 1, 10)))

	require.Len(t, c.delivered, 1)
	require.Equal(t, token, c.delivered[0].Token())
	body, err := c.delivered[0].ReadBody()
	require.NoError(t, err)
	require.Equal(t, c.body, body)
	require.Nil(t, c.bw.sendingMessagesCache.Load(tokenExchangeKey(continuation)), "the continuation ends with its transfer")
}

// A first block without Observe establishes no observation (RFC 7641 §3.1):
// its transfer goes on with the token of the request, also when the server
// sets Observe in a later block.
func TestObserveBlock2TransferWithoutObservationContinues(t *testing.T) {
	token := message.Token{0x42}
	c := newObserveBlock2Client(t, codes.GET, token, bytes.Repeat([]byte("0123456789abcdef"), 2))
	first := c.block(token, 0, 0)
	first.Remove(message.Observe)
	req := c.receive(first)
	require.NotNil(t, req)
	require.Equal(t, token, req.Token())
	require.Equal(t, int64(1), requestedBlock(t, req))
	require.Nil(t, c.receive(c.block(token, 1, 3)))
	require.Len(t, c.delivered, 1)
	require.Equal(t, token, c.delivered[0].Token())
	require.False(t, c.delivered[0].HasOption(message.Observe))
	body, err := c.delivered[0].ReadBody()
	require.NoError(t, err)
	require.Equal(t, c.body, body)
}

// A conforming server omits Observe in the replies to the continuation (RFC
// 7959 section 2.6). The notification keeps the Observe value of its first
// block also when the continuation was restarted, so the observation does not
// take it for the response that ends it (RFC 7641 section 3.2).
func TestObserveBlock2ContinuationRepliesWithoutObserve(t *testing.T) {
	token := message.Token{0x42}
	body := bytes.Repeat([]byte("0123456789abcdef"), 3)

	t.Run("in order", func(t *testing.T) {
		c := newObserveBlock2Client(t, codes.GET, token, body)
		req := c.receive(c.block(token, 0, 7))
		for req != nil {
			req = c.receive(c.blockWithoutObserve(req.Token(), requestedBlock(t, req)))
		}
		require.Len(t, c.delivered, 1)
		c.requireDelivered(0, 7, body)
		require.Zero(t, c.bw.sendingMessagesCache.Length())
	})

	// The lost transfer is restarted by the next block: block 1 does not end
	// the representation (M=1) and opens the transfer again, block 2 ends it
	// (M=0) and makes the client ask for block 0 again.
	for _, lostAt := range []int64{1, 2} {
		t.Run(fmt.Sprintf("restarted by block %d", lostAt), func(t *testing.T) {
			c := newObserveBlock2Client(t, codes.GET, token, body)
			req := c.receive(c.block(token, 0, 7))
			continuation := req.Token()
			if lostAt == 2 {
				req = c.receive(c.blockWithoutObserve(continuation, 1))
				require.Equal(t, int64(2), requestedBlock(t, req))
			}
			_, loaded := c.bw.receivingMessagesCache.LoadAndDelete(tokenExchangeKey(continuation))
			require.True(t, loaded)
			req = c.receive(c.blockWithoutObserve(continuation, lostAt))
			for req != nil {
				require.Equal(t, continuation, req.Token())
				req = c.receive(c.blockWithoutObserve(req.Token(), requestedBlock(t, req)))
			}
			require.Len(t, c.delivered, 1)
			c.requireDelivered(0, 7, body)
			require.Zero(t, c.bw.sendingMessagesCache.Length())
		})
	}
}

// The continuation of a FETCH notification has no payload, so asking for block
// 0 again would query another representation: when its transfer is lost, the
// notification is dropped, and the next one starts a new continuation.
func TestObserveBlock2FetchContinuationIsNotRestarted(t *testing.T) {
	token := message.Token{0x42}
	body := bytes.Repeat([]byte("0123456789abcdef"), 3)
	for _, lostAt := range []int64{1, 2} {
		t.Run(fmt.Sprintf("lost before block %d", lostAt), func(t *testing.T) {
			c := newObserveBlock2Client(t, codes.FETCH, token, body)
			var errs []error
			c.bw.errors = func(err error) { errs = append(errs, err) }
			req := c.receive(c.block(token, 0, 7))
			continuation := req.Token()
			if lostAt == 2 {
				req = c.receive(c.blockWithoutObserve(continuation, 1))
				require.Equal(t, int64(2), requestedBlock(t, req))
			}
			_, loaded := c.bw.receivingMessagesCache.LoadAndDelete(tokenExchangeKey(continuation))
			require.True(t, loaded)
			require.Nil(t, c.receive(c.blockWithoutObserve(continuation, lostAt)))
			require.Len(t, errs, 1)
			require.ErrorIs(t, errs[0], ErrRequestEntityIncomplete)
			require.Empty(t, c.delivered)
			require.Zero(t, c.bw.sendingMessagesCache.Length(), "the continuation ends")
			require.Zero(t, c.bw.receivingMessagesCache.Length())

			req = c.receive(c.block(token, 0, 8))
			for req != nil {
				req = c.receive(c.blockWithoutObserve(req.Token(), requestedBlock(t, req)))
			}
			require.Len(t, c.delivered, 1)
			c.requireDelivered(0, 8, body)
		})
	}

	t.Run("larger block", func(t *testing.T) {
		c := newObserveBlock2Client(t, codes.FETCH, token, body)
		var errs []error
		c.bw.errors = func(err error) { errs = append(errs, err) }
		req := c.receive(c.block(token, 0, 7))
		large := c.blockWithoutObserve(req.Token(), 1)
		value, err := EncodeBlockOption(SZX64, 1, true)
		require.NoError(t, err)
		large.SetOptionUint32(message.Block2, value)
		large.SetBody(bytes.NewReader(make([]byte, 64)))
		require.Nil(t, c.receiveWithMaxSZX(large, SZX64))
		for num := int64(1); num < 3; num++ {
			c.receive(c.blockWithoutObserve(req.Token(), num))
		}
		require.Len(t, errs, 1)
		require.ErrorIs(t, errs[0], ErrRequestEntityIncomplete)
		require.Len(t, c.delivered, 1, "the transfer goes on")
		c.requireDelivered(0, 7, body)
	})

	t.Run("empty first block", func(t *testing.T) {
		c := newObserveBlock2Client(t, codes.FETCH, token, body)
		var errs []error
		c.bw.errors = func(err error) { errs = append(errs, err) }
		first := c.block(token, 0, 7)
		first.SetBody(bytes.NewReader(nil))
		require.Nil(t, c.receive(first))
		require.Len(t, errs, 1)
		require.ErrorIs(t, errs[0], ErrRequestEntityIncomplete)
		require.Empty(t, c.delivered)
		require.Zero(t, c.bw.sendingMessagesCache.Length())
		require.Zero(t, c.bw.receivingMessagesCache.Length())
	})
}

// A restarted continuation that the server answers in one block, as when the
// representation shrank, is delivered as the notification and ends.
func TestObserveBlock2RestartedContinuationAnsweredInOneBlock(t *testing.T) {
	token := message.Token{0x42}
	c := newObserveBlock2Client(t, codes.GET, token, bytes.Repeat([]byte("0123456789abcdef"), 2))
	req := c.receive(c.block(token, 0, 7))
	continuation := req.Token()
	_, loaded := c.bw.receivingMessagesCache.LoadAndDelete(tokenExchangeKey(continuation))
	require.True(t, loaded)
	req = c.receive(c.blockWithoutObserve(continuation, 1))
	require.Equal(t, int64(0), requestedBlock(t, req))

	short := []byte("short")
	require.Nil(t, c.receive(blockOf(t, short, continuation, 0)))
	require.Len(t, c.delivered, 1)
	c.requireDelivered(0, 7, short)
	require.Zero(t, c.bw.sendingMessagesCache.Length(), "the continuation ends with its reply")
}

// A restarted continuation that the server answers in one block is delivered
// as the notification and ends, also while the transfer it restarted is still
// there: the block completes the representation, it is not a block of that
// transfer.
func TestObserveBlock2ContinuationAnsweredInOneBlockDuringTransfer(t *testing.T) {
	token := message.Token{0x42}
	c := newObserveBlock2Client(t, codes.GET, token, bytes.Repeat([]byte("0123456789abcdef"), 2))
	req := c.receive(c.block(token, 0, 7))
	require.NotNil(t, req)
	continuation := req.Token()
	short := []byte("short")
	require.Nil(t, c.receive(blockOf(t, short, continuation, 0)))
	require.Len(t, c.delivered, 1)
	c.requireDelivered(0, 7, short)
	require.Zero(t, c.bw.sendingMessagesCache.Length(), "the continuation ends with its reply")
	require.Zero(t, c.bw.receivingMessagesCache.Length(), "the restarted transfer ends with the continuation")
}

// A notification in one block is complete: it is delivered also while a
// transfer that a response without Observe started is under the observation
// token, and that transfer goes on.
func TestObserveBlock2SingleBlockNotificationDuringTransferWithoutObserve(t *testing.T) {
	token := message.Token{0x42}
	c := newObserveBlock2Client(t, codes.GET, token, bytes.Repeat([]byte("0123456789abcdef"), 2))
	first := c.block(token, 0, 0)
	first.Remove(message.Observe)
	req := c.receive(first)
	require.NotNil(t, req)
	require.Equal(t, int64(1), requestedBlock(t, req))

	short := []byte("short")
	notification := blockOf(t, short, token, 0)
	notification.SetObserve(7)
	require.Nil(t, c.receive(notification), "a complete notification needs no further block")
	require.Len(t, c.delivered, 1)
	c.requireDelivered(0, 7, short)

	require.Nil(t, c.receive(c.blockWithoutObserve(token, 1)))
	require.Len(t, c.delivered, 2)
	require.False(t, c.delivered[1].HasOption(message.Observe))
	body, err := c.delivered[1].ReadBody()
	require.NoError(t, err)
	require.Equal(t, c.body, body)
}

// A notification in one block has no rest to fetch: it gets no continuation.
func TestObserveBlock2SingleBlockNotificationHasNoContinuation(t *testing.T) {
	token := message.Token{0x42}
	short := []byte("short")
	c := newObserveBlock2Client(t, codes.GET, token, short)
	resp := blockOf(t, short, token, 0)
	resp.SetObserve(7)
	require.Nil(t, c.receive(resp))
	require.Len(t, c.delivered, 1)
	c.requireDelivered(0, 7, short)
	require.Zero(t, c.bw.sendingMessagesCache.Length())
}

// A new notification while the rest of an earlier one is fetched gets its own
// continuation; each is delivered as its notification, and the observation
// orders them by their Observe values (RFC 7641 section 3.4).
func TestObserveBlock2NewNotificationDuringContinuation(t *testing.T) {
	token := message.Token{0x42}
	body := bytes.Repeat([]byte("0123456789abcdef"), 2)
	c := newObserveBlock2Client(t, codes.GET, token, body)
	first := c.receive(c.block(token, 0, 7))
	second := c.receive(c.block(token, 0, 8))
	require.NotEqual(t, first.Token(), second.Token())
	require.Nil(t, c.receive(c.blockWithoutObserve(second.Token(), requestedBlock(t, second))))
	require.Nil(t, c.receive(c.blockWithoutObserve(first.Token(), requestedBlock(t, first))))
	require.Len(t, c.delivered, 2)
	c.requireDelivered(0, 8, body)
	c.requireDelivered(1, 7, body)
	require.Zero(t, c.bw.sendingMessagesCache.Length())
}

// A reply without Block2 to a continuation answers it in a single message: as
// a success it is the representation, delivered as the notification; as an
// error it answers the continuation, not the observation, and is dropped, as
// delivered without Observe it would end the observation (RFC 7641 section
// 3.2). Either way the continuation ends.
func TestObserveBlock2ContinuationReplyWithoutBlock2(t *testing.T) {
	token := message.Token{0x42}
	body := bytes.Repeat([]byte("0123456789abcdef"), 2)

	t.Run("restart answered 2.05", func(t *testing.T) {
		c := newObserveBlock2Client(t, codes.GET, token, body)
		req := c.receive(c.block(token, 0, 7))
		continuation := req.Token()
		_, loaded := c.bw.receivingMessagesCache.LoadAndDelete(tokenExchangeKey(continuation))
		require.True(t, loaded)
		req = c.receive(c.blockWithoutObserve(continuation, 1))
		require.Equal(t, int64(0), requestedBlock(t, req))

		short := []byte("short")
		resp := pool.NewMessage(context.Background())
		resp.SetCode(codes.Content)
		resp.SetToken(continuation)
		resp.SetContentFormat(message.AppOctets)
		resp.SetBody(bytes.NewReader(short))
		require.Nil(t, c.receive(resp))
		require.True(t, c.handled)
		require.Len(t, c.delivered, 1)
		c.requireDelivered(0, 7, short)
		require.Zero(t, c.bw.sendingMessagesCache.Length(), "the continuation ends with its reply")
		require.Zero(t, c.bw.receivingMessagesCache.Length(), "the transfer ends with its continuation")
	})

	t.Run("error 4.08", func(t *testing.T) {
		c := newObserveBlock2Client(t, codes.FETCH, token, body)
		req := c.receive(c.block(token, 0, 7))
		continuation := req.Token()
		require.Equal(t, 1, c.bw.sendingMessagesCache.Length())
		require.Equal(t, 1, c.bw.receivingMessagesCache.Length(), "block 0 starts the transfer")

		acquired := c.acquired()
		resp := pool.NewMessage(context.Background())
		resp.SetCode(codes.RequestEntityIncomplete)
		resp.SetToken(continuation)
		require.Nil(t, c.receive(resp))
		require.True(t, c.handled, "a confirmable reply must be acknowledged, not reset")
		require.Empty(t, c.delivered, "an error answers the continuation, not the observation")
		require.Zero(t, c.bw.sendingMessagesCache.Length(), "the continuation ends with its reply")
		require.Zero(t, c.bw.receivingMessagesCache.Length(), "the transfer ends with its continuation")
		require.Equal(t, acquired, c.acquired(), "a dropped reply must not leak pooled messages")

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

// A later block with Observe on the observation token continues a transfer
// that a response without Observe started, but only while that transfer is
// there: when it ends after the block found it, the block is dropped instead
// of fetching the representation again with the observation token (RFC 7252
// section 5.3.1).
func TestObserveBlock2LaterBlockWhoseTransferEndsIsDropped(t *testing.T) {
	token := message.Token{0x42}
	c := newObserveBlock2Client(t, codes.GET, token, bytes.Repeat([]byte("0123456789abcdef"), 2))
	first := c.block(token, 0, 0)
	first.Remove(message.Observe)
	req := c.receive(first)
	require.NotNil(t, req)
	require.Equal(t, token, req.Token())

	ended := false
	late := c.block(token, 1, 5)
	late.SetContext(&onDoneContext{Context: t.Context(), onDone: func() {
		// The block found the transfer, and now waits for it; it ends, as
		// when it expires.
		_, loaded := c.bw.receivingMessagesCache.LoadAndDelete(tokenExchangeKey(token))
		require.True(t, loaded)
		ended = true
	}})
	require.Nil(t, c.receive(late), "no request may be sent with the observation token")
	require.True(t, ended)
	require.True(t, c.handled, "a confirmable block must be acknowledged, not reset")
	require.Empty(t, c.delivered)
	require.Zero(t, c.bw.receivingMessagesCache.Length())
}

// A notification whose continuation cannot be stored is dropped before any
// state is kept for it. It is reported as handled, so a confirmable one is
// acknowledged, not reset, which would cancel the observation (RFC 7641
// section 3.6); the next notification brings the representation again.
func TestObserveBlock2NotificationDroppedWhenSendingCacheIsFull(t *testing.T) {
	token := message.Token{0x42}
	body := bytes.Repeat([]byte("0123456789abcdef"), 2)
	c := newObserveBlock2Client(t, codes.GET, token, body)
	c.bw.SetSendingMessagesCacheMaxEntries(1)
	fillSendingMessagesCache(t, c.bw, testKey(1))

	acquired := c.acquired()
	require.Nil(t, c.receive(c.block(token, 0, 7)))
	require.True(t, c.handled, "a confirmable notification must be acknowledged, not reset")
	require.Empty(t, c.delivered)
	require.Equal(t, 1, c.bw.sendingMessagesCache.Length(), "no continuation is stored")
	require.Zero(t, c.bw.receivingMessagesCache.Length(), "no transfer is started")
	require.Equal(t, acquired, c.acquired(), "a dropped notification must not leak pooled messages")

	// The observation goes on: once there is room, the next notification is
	// reassembled.
	c.bw.deleteSendingMessage(testKey(1))
	req := c.receive(c.block(token, 0, 8))
	require.NotNil(t, req)
	for req != nil {
		req = c.receive(c.blockWithoutObserve(req.Token(), requestedBlock(t, req)))
	}
	require.Len(t, c.delivered, 1)
	c.requireDelivered(0, 8, body)
}

// An error reply that carries Block2, as a 4.08 with the Block2 option of the
// request, answers the continuation, not the observation: its payload is no
// block of the representation, and delivered under the observation token it
// would end the observation (RFC 7641 section 3.2). It is dropped as handled
// and the continuation ends with its transfer, whether the transfer has blocks
// already or not.
func TestObserveBlock2ContinuationErrorWithBlock2(t *testing.T) {
	token := message.Token{0x42}
	body := bytes.Repeat([]byte("0123456789abcdef"), 3)
	errorReply := func(t *testing.T, continuation message.Token, num int64) *pool.Message {
		block, err := EncodeBlockOption(SZX16, num, false)
		require.NoError(t, err)
		resp := pool.NewMessage(context.Background())
		resp.SetCode(codes.RequestEntityIncomplete)
		resp.SetToken(continuation)
		resp.SetContentFormat(message.TextPlain)
		resp.SetOptionUint32(message.Block2, block)
		resp.SetBody(bytes.NewReader([]byte("missing")))
		return resp
	}
	for _, tc := range []struct {
		name string
		// lost removes the transfer of block 0 before the reply comes, so
		// the reply finds none.
		lost bool
		num  int64
	}{
		{name: "in transfer", num: 1},
		{name: "without transfer", lost: true, num: 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := newObserveBlock2Client(t, codes.GET, token, body)
			req := c.receive(c.block(token, 0, 7))
			require.NotNil(t, req)
			continuation := req.Token()
			if tc.lost {
				_, loaded := c.bw.receivingMessagesCache.LoadAndDelete(tokenExchangeKey(continuation))
				require.True(t, loaded)
			}

			acquired := c.acquired()
			require.Nil(t, c.receive(errorReply(t, continuation, tc.num)))
			require.True(t, c.handled, "a confirmable reply must be acknowledged, not reset")
			require.Empty(t, c.delivered, "an error answers the continuation, not the observation")
			require.Zero(t, c.bw.sendingMessagesCache.Length(), "the continuation ends with its reply")
			require.Zero(t, c.bw.receivingMessagesCache.Length(), "the transfer ends with its continuation")
			require.Equal(t, acquired, c.acquired(), "a dropped reply must not leak pooled messages")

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

// Two replies to the same continuation that are handled at the same time
// both find its entry before either ends it. Only the first is delivered as
// the notification; the other is dropped as handled. The second reply is
// handled here with the entry the first one removed put back, as it is when
// the second loaded it before the first removed it.
func TestObserveBlock2ConcurrentRepliesToContinuationDeliverOnce(t *testing.T) {
	token := message.Token{0x42}
	body := bytes.Repeat([]byte("0123456789abcdef"), 2)
	short := []byte("short")
	for _, tc := range []struct {
		name  string
		reply func(t *testing.T, continuation message.Token) *pool.Message
	}{
		{name: withoutBlock2, reply: func(_ *testing.T, continuation message.Token) *pool.Message {
			resp := pool.NewMessage(context.Background())
			resp.SetCode(codes.Content)
			resp.SetToken(continuation)
			resp.SetContentFormat(message.AppOctets)
			resp.SetBody(bytes.NewReader(short))
			return resp
		}},
		{name: "in one block", reply: func(t *testing.T, continuation message.Token) *pool.Message {
			return blockOf(t, short, continuation, 0)
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := newObserveBlock2Client(t, codes.GET, token, body)
			req := c.receive(c.block(token, 0, 7))
			require.NotNil(t, req)
			continuation := req.Token()
			key := tokenExchangeKey(continuation)
			// The transfer was lost, so a reply in one block finds none.
			_, loaded := c.bw.receivingMessagesCache.LoadAndDelete(key)
			require.True(t, loaded)
			element := c.bw.sendingMessagesCache.Load(key)
			require.NotNil(t, element)

			require.Nil(t, c.receive(tc.reply(t, continuation)))
			require.True(t, c.handled)
			require.Len(t, c.delivered, 1)
			c.requireDelivered(0, 7, short)
			require.Nil(t, c.bw.sendingMessagesCache.Load(key), "the first reply ends the continuation")

			_, loaded = c.bw.sendingMessagesCache.LoadOrStore(key, element)
			require.False(t, loaded)
			require.Nil(t, c.receive(tc.reply(t, continuation)))
			require.True(t, c.handled, "a confirmable reply must be acknowledged, not reset")
			require.Len(t, c.delivered, 1, "the notification is delivered once")
			require.Zero(t, c.bw.receivingMessagesCache.Length())
		})
	}
}

// A reply that ends the continuation of a notification, handled while the
// last block of the continued transfer is being appended under its guard,
// claims the continuation first: the reassembled representation is then
// dropped. Only the first reply to the continuation is delivered, and none
// when it is an error.
func TestObserveBlock2ReplyEndsContinuationWhileLastBlockIsAppended(t *testing.T) {
	token := message.Token{0x42}
	body := bytes.Repeat([]byte("0123456789abcdef"), 2)
	short := []byte("short")
	for _, tc := range []struct {
		name  string
		reply func(t *testing.T, continuation message.Token) *pool.Message
		// delivered is the body delivered as the notification, if any.
		delivered []byte
	}{
		{name: "success without Block2", delivered: short, reply: func(_ *testing.T, continuation message.Token) *pool.Message {
			resp := pool.NewMessage(context.Background())
			resp.SetCode(codes.Content)
			resp.SetToken(continuation)
			resp.SetContentFormat(message.AppOctets)
			resp.SetBody(bytes.NewReader(short))
			return resp
		}},
		{name: "error without Block2", reply: func(_ *testing.T, continuation message.Token) *pool.Message {
			resp := pool.NewMessage(context.Background())
			resp.SetCode(codes.ServiceUnavailable)
			resp.SetToken(continuation)
			return resp
		}},
		{name: "error with Block2", reply: func(t *testing.T, continuation message.Token) *pool.Message {
			block, err := EncodeBlockOption(SZX16, 1, false)
			require.NoError(t, err)
			resp := pool.NewMessage(context.Background())
			resp.SetCode(codes.RequestEntityIncomplete)
			resp.SetToken(continuation)
			resp.SetContentFormat(message.TextPlain)
			resp.SetOptionUint32(message.Block2, block)
			resp.SetBody(bytes.NewReader([]byte("missing")))
			return resp
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := newObserveBlock2Client(t, codes.GET, token, body)
			req := c.receive(c.block(token, 0, 7))
			require.NotNil(t, req)
			continuation := req.Token()

			replied := false
			last := c.blockWithoutObserve(continuation, 1)
			last.SetBody(&hookReader{reader: bytes.NewReader(body[SZX16.Size():]), hook: func() {
				// The last block holds the guard of the transfer and is
				// about to complete it.
				require.Nil(t, c.receive(tc.reply(t, continuation)))
				require.True(t, c.handled, "a confirmable reply must be acknowledged, not reset")
				replied = true
			}})
			require.Nil(t, c.receive(last))
			require.True(t, replied)
			require.True(t, c.handled, "a confirmable block must be acknowledged, not reset")
			if tc.delivered == nil {
				require.Empty(t, c.delivered, "an error that ends the continuation first leaves nothing to deliver")
			} else {
				require.Len(t, c.delivered, 1, "the notification is delivered once")
				c.requireDelivered(0, 7, tc.delivered)
			}
			require.Zero(t, c.bw.sendingMessagesCache.Length(), "the continuation ends with its first reply")
			require.Zero(t, c.bw.receivingMessagesCache.Length(), "the transfer ends with its continuation")
		})
	}
}

// When the last block of a continued transfer completes it first, a reply to
// the continuation that is handled at the same time loses the claim and is
// dropped as handled. It is handled here with the entry of the continuation
// put back, as it is when it loaded the entry before the last block removed
// it.
func TestObserveBlock2LastBlockEndsContinuationBeforeReply(t *testing.T) {
	token := message.Token{0x42}
	body := bytes.Repeat([]byte("0123456789abcdef"), 2)
	for _, tc := range []struct {
		name  string
		reply func(t *testing.T, continuation message.Token) *pool.Message
	}{
		{name: "success without Block2", reply: func(_ *testing.T, continuation message.Token) *pool.Message {
			resp := pool.NewMessage(context.Background())
			resp.SetCode(codes.Content)
			resp.SetToken(continuation)
			resp.SetContentFormat(message.AppOctets)
			resp.SetBody(bytes.NewReader([]byte("short")))
			return resp
		}},
		{name: "error with Block2", reply: func(t *testing.T, continuation message.Token) *pool.Message {
			block, err := EncodeBlockOption(SZX16, 1, false)
			require.NoError(t, err)
			resp := pool.NewMessage(context.Background())
			resp.SetCode(codes.RequestEntityIncomplete)
			resp.SetToken(continuation)
			resp.SetOptionUint32(message.Block2, block)
			return resp
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := newObserveBlock2Client(t, codes.GET, token, body)
			req := c.receive(c.block(token, 0, 7))
			require.NotNil(t, req)
			continuation := req.Token()
			key := tokenExchangeKey(continuation)
			element := c.bw.sendingMessagesCache.Load(key)
			require.NotNil(t, element)

			require.Nil(t, c.receive(c.blockWithoutObserve(continuation, 1)))
			require.Len(t, c.delivered, 1)
			c.requireDelivered(0, 7, body)
			require.Nil(t, c.bw.sendingMessagesCache.Load(key), "the last block ends the continuation")
			require.Zero(t, c.bw.receivingMessagesCache.Length())

			_, loaded := c.bw.sendingMessagesCache.LoadOrStore(key, element)
			require.False(t, loaded)
			require.Nil(t, c.receive(tc.reply(t, continuation)))
			require.True(t, c.handled, "a confirmable reply must be acknowledged, not reset")
			require.Len(t, c.delivered, 1, "the notification is delivered once")
			require.Zero(t, c.bw.receivingMessagesCache.Length())
		})
	}
}

// A later block with Observe on the observation token that found a transfer
// started without Observe continues only that transfer. When that transfer
// ends while the block waits for it and another starts on the token, the
// block is dropped instead of being appended to the newer transfer, whose
// representation it is no block of.
func TestObserveBlock2LaterBlockDoesNotJoinNewerTransfer(t *testing.T) {
	token := message.Token{0x42}
	older := bytes.Repeat([]byte("0123456789abcdef"), 2)
	newer := bytes.Repeat([]byte("fedcba9876543210"), 2)
	c := newObserveBlock2Client(t, codes.GET, token, older)
	first := c.block(token, 0, 0)
	first.Remove(message.Observe)
	req := c.receive(first)
	require.NotNil(t, req)
	require.Equal(t, token, req.Token())
	key := tokenExchangeKey(token)
	transfer := cachedReceivedMessageGuardByToken(c.bw, key)
	require.NotNil(t, transfer)

	restarted := false
	late := c.block(token, 1, 5)
	late.SetContext(&onDoneContext{Context: t.Context(), onDone: func() {
		// The block found the transfer, and now waits for it; it ends, as
		// when it expires, and the server starts the response again.
		_, loaded := c.bw.receivingMessagesCache.LoadAndDelete(key)
		require.True(t, loaded)
		req := c.receive(blockOf(t, newer, token, 0))
		require.NotNil(t, req)
		require.Equal(t, int64(1), requestedBlock(t, req))
		c.bw.cc.ReleaseMessage(req)
		restarted = true
	}})
	require.Nil(t, c.receive(late), "no request may be sent with the observation token")
	require.True(t, restarted)
	require.True(t, c.handled, "a confirmable block must be acknowledged, not reset")
	require.Empty(t, c.delivered, "the block is no block of the newer transfer")
	current := cachedReceivedMessageGuardByToken(c.bw, key)
	require.NotNil(t, current, "the newer transfer goes on")
	require.NotSame(t, transfer, current)

	// The newer transfer completes with its own blocks.
	require.Nil(t, c.receive(blockOf(t, newer, token, 1)))
	require.Len(t, c.delivered, 1)
	_, err := c.delivered[0].Body().Seek(0, io.SeekStart)
	require.NoError(t, err)
	data, err := c.delivered[0].ReadBody()
	require.NoError(t, err)
	require.Equal(t, newer, data)
	require.Zero(t, c.bw.receivingMessagesCache.Length())
}

// A later block with Observe whose transfer was replaced by a newer one on
// the token is dropped before it is validated: a Size2 above the limit of the
// reassembled payload, which drops the transfer it is checked against, must
// not drop the newer transfer. The limit is set once the block has found its
// own transfer, so that it is checked only against the newer one, as when
// that replaced the transfer before the block was validated.
func TestObserveBlock2LaterBlockTooLargeDoesNotDropNewerTransfer(t *testing.T) {
	token := message.Token{0x42}
	older := bytes.Repeat([]byte("0123456789abcdef"), 2)
	newer := bytes.Repeat([]byte("fedcba9876543210"), 2)
	c := newObserveBlock2Client(t, codes.GET, token, older)
	first := c.block(token, 0, 0)
	first.Remove(message.Observe)
	req := c.receive(first)
	require.NotNil(t, req)
	key := tokenExchangeKey(token)
	transfer := cachedReceivedMessageGuardByToken(c.bw, key)
	require.NotNil(t, transfer)

	var current *messageGuard
	late := c.block(token, 1, 5)
	late.SetOptionUint32(message.Size2, 4096)
	late.SetContext(&onDoneContext{Context: t.Context(), onDone: func() {
		_, loaded := c.bw.receivingMessagesCache.LoadAndDelete(key)
		require.True(t, loaded)
		req := c.receive(blockOf(t, newer, token, 0))
		require.NotNil(t, req)
		require.Equal(t, int64(1), requestedBlock(t, req))
		c.bw.cc.ReleaseMessage(req)
		current = cachedReceivedMessageGuardByToken(c.bw, key)
		require.NotNil(t, current)
		c.bw.SetMaxReassembledPayloadSize(1024)
	}})
	require.Nil(t, c.receive(late), "no request may be sent with the observation token")
	require.NotNil(t, current, "the transfer was replaced")
	require.True(t, c.handled, "the block is dropped as handled")
	require.Empty(t, c.delivered)
	require.Same(t, current, cachedReceivedMessageGuardByToken(c.bw, key), "the newer transfer stays")
	require.NotSame(t, transfer, current)

	require.Nil(t, c.receive(blockOf(t, newer, token, 1)))
	require.Len(t, c.delivered, 1)
	_, err := c.delivered[0].Body().Seek(0, io.SeekStart)
	require.NoError(t, err)
	data, err := c.delivered[0].ReadBody()
	require.NoError(t, err)
	require.Equal(t, newer, data)
	require.Zero(t, c.bw.receivingMessagesCache.Length())
}

func continuationReply(continuation message.Token, code codes.Code, body []byte) *pool.Message {
	resp := pool.NewMessage(context.Background())
	resp.SetCode(code)
	resp.SetToken(continuation)
	if body != nil {
		resp.SetContentFormat(message.AppOctets)
		resp.SetBody(bytes.NewReader(body))
	}
	return resp
}

// A 3.xx reply to a continuation is no representation of the notification:
// it ends the continuation, and nothing is delivered to the observation.
func TestObserveBlock2ContinuationRedirectIsNotDelivered(t *testing.T) {
	token := message.Token{0x42}
	body := bytes.Repeat([]byte("0123456789abcdef"), 2)
	const redirect = codes.Code(3 << 5)

	t.Run(withoutBlock2, func(t *testing.T) {
		c := newObserveBlock2Client(t, codes.GET, token, body)
		req := c.receive(c.block(token, 0, 7))
		require.NotNil(t, req)
		require.Nil(t, c.receive(continuationReply(req.Token(), redirect, []byte("moved"))))
		require.True(t, c.handled, "a confirmable reply must be acknowledged, not reset")
		require.Empty(t, c.delivered)
		require.Zero(t, c.bw.sendingMessagesCache.Length(), "the continuation ends with its reply")
		require.Zero(t, c.bw.receivingMessagesCache.Length(), "the transfer ends with its continuation")
	})

	t.Run("with Block2", func(t *testing.T) {
		c := newObserveBlock2Client(t, codes.GET, token, body)
		req := c.receive(c.block(token, 0, 7))
		require.NotNil(t, req)
		resp := c.blockWithoutObserve(req.Token(), 1)
		resp.SetCode(redirect)
		require.Nil(t, c.receive(resp))
		require.True(t, c.handled, "a confirmable reply must be acknowledged, not reset")
		require.Empty(t, c.delivered)
		require.Zero(t, c.bw.sendingMessagesCache.Length(), "the continuation ends with its reply")
		require.Zero(t, c.bw.receivingMessagesCache.Length(), "the transfer ends with its continuation")
	})
}

// When the observation ends, so do the continuations of its notifications: a
// later reply to one is never delivered with the observation token, which a
// new observation may reuse.
func TestObserveBlock2ContinuationEndsWithObservation(t *testing.T) {
	token := message.Token{0x42}
	body := bytes.Repeat([]byte("0123456789abcdef"), 2)
	for _, tc := range []struct {
		name  string
		reply func(c *observeBlock2Client, continuation message.Token) *pool.Message
	}{
		{name: contentWithoutBlock2, reply: func(_ *observeBlock2Client, continuation message.Token) *pool.Message {
			return continuationReply(continuation, codes.Content, []byte("short"))
		}},
		{name: lastBlockReply, reply: func(c *observeBlock2Client, continuation message.Token) *pool.Message {
			// A block of no request is unpaired, and reported so.
			c.bw.errors = func(error) {}
			return c.blockWithoutObserve(continuation, 1)
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := newObserveBlock2Client(t, codes.GET, token, body)
			req := c.receive(c.block(token, 0, 7))
			require.NotNil(t, req)
			continuation := req.Token()
			c.bw.CancelNotificationContinuations(message.Token{0x43}, nil)
			require.Equal(t, 1, c.bw.sendingMessagesCache.Length(), "another observation keeps it")

			c.bw.CancelNotificationContinuations(token, nil)
			require.Zero(t, c.bw.sendingMessagesCache.Length())
			require.Zero(t, c.bw.receivingMessagesCache.Length())
			// A new observation reuses the token.
			c.receive(tc.reply(c, continuation))
			for _, msg := range c.delivered {
				require.NotEqual(t, token, msg.Token(), "a reply to the ended continuation must not reach the observation token")
			}
		})
	}
}

// A last block that waits for its transfer while a reply ends the
// continuation is dropped as handled, as when the reply ends it while the
// block is appended: a confirmable block is acknowledged, not reset.
func TestObserveBlock2ReplyEndsContinuationWhileLastBlockWaits(t *testing.T) {
	token := message.Token{0x42}
	body := bytes.Repeat([]byte("0123456789abcdef"), 2)
	c := newObserveBlock2Client(t, codes.GET, token, body)
	req := c.receive(c.block(token, 0, 7))
	require.NotNil(t, req)
	continuation := req.Token()

	replied := false
	last := c.blockWithoutObserve(continuation, 1)
	last.SetContext(&onDoneContext{Context: t.Context(), onDone: func() {
		require.Nil(t, c.receive(continuationReply(continuation, codes.RequestEntityIncomplete, nil)))
		require.True(t, c.handled)
		replied = true
	}})
	require.Nil(t, c.receive(last))
	require.True(t, replied)
	require.True(t, c.handled, "a confirmable block must be acknowledged, not reset")
	require.Empty(t, c.delivered)
	require.Zero(t, c.bw.sendingMessagesCache.Length())
	require.Zero(t, c.bw.receivingMessagesCache.Length())
}

// A block that is not the last requests no further block once a reply has
// ended the continuation while the block was appended.
func TestObserveBlock2ReplyEndsContinuationWhileMiddleBlockIsAppended(t *testing.T) {
	token := message.Token{0x42}
	body := bytes.Repeat([]byte("0123456789abcdef"), 3)
	c := newObserveBlock2Client(t, codes.GET, token, body)
	req := c.receive(c.block(token, 0, 7))
	require.NotNil(t, req)
	continuation := req.Token()

	replied := false
	middle := c.blockWithoutObserve(continuation, 1)
	middle.SetBody(&hookReader{reader: bytes.NewReader(body[SZX16.Size() : 2*SZX16.Size()]), hook: func() {
		require.Nil(t, c.receive(continuationReply(continuation, codes.RequestEntityIncomplete, nil)))
		require.True(t, c.handled)
		replied = true
	}})
	require.Nil(t, c.receive(middle), "no block may be requested with the retired token")
	require.True(t, replied)
	require.True(t, c.handled, "a confirmable block must be acknowledged, not reset")
	require.Empty(t, c.delivered)
	require.Zero(t, c.bw.sendingMessagesCache.Length())
	require.Zero(t, c.bw.receivingMessagesCache.Length())
}

// The representation that a continuation fetches is ordered as its
// notification, by the authenticated sequence number of the notification's
// first block (see observation.SetAuthenticatedSequenceNumber), whichever
// reply completes it: the reply to the continuation answers a request without
// Observe, so it has no authenticated sequence number of its own, and without
// one a notification of an observation over OSCORE is ordered by its Observe
// value only.
func TestObserveBlock2ContinuationKeepsAuthenticatedSequence(t *testing.T) {
	token := message.Token{0x42}
	body := bytes.Repeat([]byte("0123456789abcdef"), 2)
	const sequence = 42
	for _, tc := range []struct {
		name  string
		reply func(c *observeBlock2Client, continuation message.Token) *pool.Message
	}{
		{name: contentWithoutBlock2, reply: func(_ *observeBlock2Client, continuation message.Token) *pool.Message {
			return continuationReply(continuation, codes.Content, body)
		}},
		{name: restartedInOneBlock, reply: func(_ *observeBlock2Client, continuation message.Token) *pool.Message {
			return blockOf(t, []byte(shortBody), continuation, 0)
		}},
		{name: lastBlockReply, reply: func(c *observeBlock2Client, continuation message.Token) *pool.Message {
			return c.blockWithoutObserve(continuation, 1)
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := newObserveBlock2Client(t, codes.GET, token, body)
			first := c.block(token, 0, 7)
			observation.SetAuthenticatedSequenceNumber(first, sequence)
			req := c.receive(first)
			require.NotNil(t, req)
			continuation := append(message.Token(nil), req.Token()...)
			c.bw.cc.ReleaseMessage(req)
			require.Nil(t, c.receive(tc.reply(c, continuation)))
			require.Len(t, c.delivered, 1)
			got, ok := observation.AuthenticatedSequenceNumber(c.delivered[0].Context())
			require.True(t, ok, "the notification must keep the authenticated sequence number of its first block")
			require.Equal(t, uint64(sequence), got)
		})
	}
}

// A reply to a continuation whose Block2 option does not decode answers the
// continuation, which then ends with the transfer it continued, rather than
// wait for them to expire. The reply is refused, as any response whose Block2
// option does not decode.
func TestObserveBlock2ContinuationReplyWithUndecodableBlock2(t *testing.T) {
	token := message.Token{0x42}
	body := bytes.Repeat([]byte("0123456789abcdef"), 2)
	for _, tc := range []struct {
		name  string
		block func(*pool.Message)
	}{
		{
			name:  "block number past the limit",
			block: func(r *pool.Message) { r.SetOptionUint32(message.Block2, 0xffff80) },
		},
		{
			name: "value past the limit",
			// SetOptionUint32 panics on a value too long for Block2, so write
			// the raw bytes that a peer could still send.
			block: func(r *pool.Message) { r.SetOptionBytes(message.Block2, []byte{0x01, 0x00, 0x00, 0x00}) },
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := newObserveBlock2Client(t, codes.GET, token, body)
			var reported []error
			c.bw.errors = func(err error) { reported = append(reported, err) }
			req := c.receive(c.block(token, 0, 7))
			require.NotNil(t, req)
			require.Equal(t, 1, c.bw.sendingMessagesCache.Length())
			require.Equal(t, 1, c.bw.receivingMessagesCache.Length(), "block 0 starts the transfer")

			reply := c.blockWithoutObserve(req.Token(), requestedBlock(t, req))
			tc.block(reply)
			require.Nil(t, c.receive(reply))
			require.Empty(t, c.delivered)
			require.Len(t, reported, 1, "the reply is refused")
			require.Zero(t, c.bw.sendingMessagesCache.Length(), "the continuation ends with its reply")
			require.Zero(t, c.bw.receivingMessagesCache.Length(), "the transfer ends with its continuation")
		})
	}
}
