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

// maxETagTestRequests bounds the requests that a test sends to fetch one
// representation, so that a transfer that does not end fails the test.
const maxETagTestRequests = 16

// etagBody returns the body of the representation with etag: three blocks of
// SZX16, made of etag repeated, so that each representation has a body of its
// own and blocks of different ones cannot be assembled unnoticed.
func etagBody(etag []byte) []byte {
	return bytes.Repeat(etag, int(3*SZX16.Size())/len(etag))
}

// taggedBlock returns block num of the representation with etag, see
// etagBody, with the given token and ETag.
func (c *observeBlock2Client) taggedBlock(token message.Token, num int64, etag []byte) *pool.Message {
	resp := blockOf(c.t, etagBody(etag), token, num)
	resp.SetOptionBytes(message.ETag, etag)
	return resp
}

// The blocks that a continuation fetches must come from the representation of
// the notification's first block (RFC 7959 sections 2.4 and 2.6). When the
// ETag changes in a later block of a FETCH observation, whose continuation
// cannot be repeated, the transfer is rejected, the continuation ends with it,
// and the observation goes on with its next notification.
func TestObserveBlock2ContinuationETagMismatchEndsContinuation(t *testing.T) {
	token := message.Token{0x42}
	c := newObserveBlock2Client(t, codes.FETCH, token, etagBody([]byte("v1")))
	var mu sync.Mutex
	var errs []error
	c.bw.errors = func(err error) {
		mu.Lock()
		defer mu.Unlock()
		errs = append(errs, err)
	}
	first := c.taggedBlock(token, 0, []byte("v1"))
	first.SetObserve(7)
	req := c.receive(first)
	require.NotNil(t, req)
	continuation := req.Token()
	require.Equal(t, int64(1), requestedBlock(t, req))

	acquired := c.acquired()
	require.Nil(t, c.receive(c.taggedBlock(continuation, 1, []byte("v2"))))
	require.Empty(t, c.delivered, "blocks of different representations must not be assembled")
	mu.Lock()
	require.NotEmpty(t, errs)
	require.ErrorIs(t, errs[0], ErrBlock2ETagMismatch)
	mu.Unlock()
	require.Zero(t, c.bw.receivingMessagesCache.Length(), "the rejected transfer keeps no partial body")
	require.Zero(t, c.bw.sendingMessagesCache.Length(), "the continuation ends with its rejected transfer")
	require.Equal(t, acquired, c.acquired(), "a rejected block must not leak pooled messages")

	// A late block of the rejected transfer does not open it again.
	require.Nil(t, c.receive(c.taggedBlock(continuation, 2, []byte("v2"))))
	require.Zero(t, c.bw.sendingMessagesCache.Length())
	require.Zero(t, c.bw.receivingMessagesCache.Length())

	// The observation goes on: the next notification is reassembled.
	first = c.taggedBlock(token, 0, []byte("v3"))
	first.SetObserve(8)
	req = c.receive(first)
	for i := 0; req != nil; i++ {
		require.Less(t, i, maxETagTestRequests, "the transfer does not end")
		req = c.receive(c.taggedBlock(req.Token(), requestedBlock(t, req), []byte("v3")))
	}
	require.Len(t, c.delivered, 1)
	c.requireDelivered(0, 8, etagBody([]byte("v3")))
	require.Zero(t, c.bw.sendingMessagesCache.Length())
}

// When the ETag changes in a later block that a continuation of a GET
// observation fetches, the continuation asks for block 0 of the new
// representation on its own token and delivers it as the notification, with
// the Observe value of the notification's first block.
func TestObserveBlock2ContinuationETagChangeRestartsGET(t *testing.T) {
	token := message.Token{0x42}
	c := newObserveBlock2Client(t, codes.GET, token, etagBody([]byte("v1")))
	first := c.taggedBlock(token, 0, []byte("v1"))
	first.SetObserve(7)
	req := c.receive(first)
	require.NotNil(t, req)
	continuation := req.Token()

	req = c.receive(c.taggedBlock(continuation, 1, []byte("v2")))
	require.NotNil(t, req)
	require.Equal(t, continuation, req.Token(), "the restart must not use the observation token")
	require.Zero(t, requestedBlock(t, req))
	require.Nil(t, req.Body(), "the restart asks for blocks without a payload")
	for i := 0; req != nil; i++ {
		require.Less(t, i, maxETagTestRequests, "the transfer does not end")
		require.Equal(t, continuation, req.Token())
		req = c.receive(c.taggedBlock(req.Token(), requestedBlock(t, req), []byte("v2")))
	}
	require.Len(t, c.delivered, 1)
	c.requireDelivered(0, 7, etagBody([]byte("v2")))
	etag, err := c.delivered[0].GetOptionBytes(message.ETag)
	require.NoError(t, err)
	require.Equal(t, []byte("v2"), etag)
	require.Zero(t, c.bw.sendingMessagesCache.Length())
	require.Zero(t, c.bw.receivingMessagesCache.Length())
}

// The representation that a restarted continuation of a GET observation
// fetches reaches the observation handler as the notification of the first
// block: it is accepted with its Observe value, and a later notification is
// still taken as newer.
func TestObserveBlock2ETagRestartDeliveredByObservationHandler(t *testing.T) {
	c := newObservationInstanceClient(t)
	o := c.observe(1)
	tagged := func(token message.Token, num int64, etag string) *pool.Message {
		resp := blockOf(t, etagBody([]byte(etag)), token, num)
		resp.SetOptionBytes(message.ETag, []byte(etag))
		return resp
	}
	first := tagged(c.token, 0, "v1")
	first.SetObserve(7)
	req := c.receive(first)
	require.NotNil(t, req)
	continuation := req.Token()
	req = c.receive(tagged(continuation, 1, "v2"))
	require.NotNil(t, req, "the changed representation is fetched again")
	require.Zero(t, requestedBlock(t, req))
	for i := 0; req != nil; i++ {
		require.Less(t, i, maxETagTestRequests, "the transfer does not end")
		require.Equal(t, continuation, req.Token())
		req = c.receive(tagged(continuation, requestedBlock(t, req), "v2"))
	}

	next := continuationReply(c.token, codes.Content, []byte("next"))
	next.SetObserve(8)
	require.True(t, c.handler.HandleNotification(next))
	require.Equal(t, []observedNotification{
		{observe: 1, body: registered},
		{observe: 7, body: string(etagBody([]byte("v2")))},
		{observe: 8, body: "next"},
	}, c.notifications(o))
	require.Zero(t, c.unmatched)
	require.Zero(t, c.bw.sendingMessagesCache.Length())
	require.Zero(t, c.bw.receivingMessagesCache.Length())
}
