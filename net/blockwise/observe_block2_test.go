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
	w := responsewriter.New(c.bw.cc.AcquireMessage(context.Background()), c.bw.cc)
	c.handled = c.bw.HandleWithResult(w, resp, SZX16, 1024, c.remote, func(_ *responsewriter.ResponseWriter[*testClient], r *pool.Message) {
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
	c := newObserveBlock2Client(t, codes.FETCH, token, bytes.Repeat([]byte("0123456789abcdef"), 2))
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
			c := newObserveBlock2Client(t, codes.FETCH, token, body)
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
