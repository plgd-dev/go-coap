package blockwise

import (
	"bytes"
	"context"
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
	start := num * SZX16.Size()
	end := min(start+SZX16.Size(), int64(len(c.body)))
	block, err := EncodeBlockOption(SZX16, num, end < int64(len(c.body)))
	require.NoError(c.t, err)
	resp := pool.NewMessage(context.Background())
	resp.SetCode(codes.Content)
	resp.SetToken(token)
	resp.SetContentFormat(message.AppOctets)
	resp.SetOptionUint32(message.Block2, block)
	resp.SetObserve(observe)
	resp.SetBody(bytes.NewReader(c.body[start:end]))
	return resp
}

// receive hands resp to the client and returns the request it sends in reply,
// or nil.
func (c *observeBlock2Client) receive(resp *pool.Message) *pool.Message {
	w := responsewriter.New(c.bw.cc.AcquireMessage(context.Background()), c.bw.cc)
	c.bw.Handle(w, resp, SZX16, 1024, c.remote, func(_ *responsewriter.ResponseWriter[*testClient], r *pool.Message) {
		c.delivered = append(c.delivered, r)
	})
	req := w.Message()
	if req.Code() != codes.GET && req.Code() != codes.FETCH {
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
				req := c.receive(c.block(token, num, 5))
				require.Nil(t, req, "no request may be sent for a later block on the observation token")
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
