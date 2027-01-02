package client

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"sync/atomic"
	"testing"
	"time"

	"github.com/plgd-dev/go-coap/v3/message"
	"github.com/plgd-dev/go-coap/v3/message/codes"
	"github.com/plgd-dev/go-coap/v3/message/pool"
	"github.com/plgd-dev/go-coap/v3/net/blockwise"
	"github.com/plgd-dev/go-coap/v3/options/config"
	"github.com/plgd-dev/go-coap/v3/udp/coder"
	"github.com/stretchr/testify/require"
)

// unansweredClient is a client connection whose peer is the test. The test
// also runs its retransmissions.
type unansweredClient struct {
	t        *testing.T
	cc       *Conn
	session  *recordingSession
	reported chan error
	// processed counts the received messages whose processing has ended.
	processed atomic.Int32
}

func newUnansweredClient(t *testing.T) *unansweredClient {
	c := &unansweredClient{t: t, session: newRecordingSession(), reported: make(chan error, 16)}
	cfg := DefaultConfig
	cfg.Errors = func(err error) { c.reported <- err }
	cfg.ProcessReceivedMessage = func(req *pool.Message, cc *Conn, handler config.HandlerFunc[*Conn]) {
		cc.ProcessReceivedMessageWithHandler(req, handler)
		c.processed.Add(1)
	}
	cfg.TransmissionAcknowledgeTimeout = time.Minute
	cfg.TransmissionAcknowledgeRandomFactor = 1
	cfg.TransmissionMaxRetransmit = 1
	// A request for a block does not wait for the one before.
	cfg.TransmissionNStart = 4
	c.cc = NewConnWithOpts(c.session, &cfg, WithBlockWise(func(cc *Conn) *blockwise.BlockWise[*Conn] {
		return blockwise.New(cc, time.Hour, cfg.Errors, func(token message.Token) (*pool.Message, bool) {
			return cc.GetObservationRequest(token)
		})
	}))
	t.Cleanup(func() {
		_ = c.cc.Close()
		_ = c.session.Close()
	})
	return c
}

// start calls send with a request in the background, with a body of three blocks
// if upload is set, and returns the channel that gets its error.
func (c *unansweredClient) start(token byte, upload bool, send func(req *pool.Message) error) <-chan error {
	done := make(chan error, 1)
	req := c.cc.AcquireMessage(c.t.Context())
	req.SetToken(message.Token{token})
	req.SetCode(codes.GET)
	if upload {
		req.SetCode(codes.FETCH)
		req.SetBody(bytes.NewReader(make([]byte, 2500)))
	}
	go func() { done <- send(req) }()
	return done
}

func (c *unansweredClient) do(req *pool.Message) error {
	resp, err := c.cc.Do(req)
	if err == nil {
		c.cc.ReleaseMessage(resp)
	}
	return err
}

func (c *unansweredClient) observe(req *pool.Message) error {
	req.SetObserve(0)
	_, err := c.cc.DoObserve(req, func(*pool.Message) {})
	return err
}

func (c *unansweredClient) result(done <-chan error) error {
	c.t.Helper()
	select {
	case err := <-done:
		return err
	case <-time.After(5 * time.Second):
		require.FailNow(c.t, "the request still waits")
		return nil
	}
}

// written waits for the message that is the count-th one written, once its
// write has ended.
func (c *unansweredClient) written(count int) *pool.Message {
	c.t.Helper()
	require.Eventually(c.t, func() bool { return c.session.writtenCount() >= count }, 5*time.Second, time.Millisecond)
	msg := c.session.writtenAt(count - 1)
	require.Eventually(c.t, func() bool {
		element, ok := c.cc.midHandlerContainer.Load(msg.MessageID())
		if !ok {
			return true
		}
		element.retransmitMu.Lock()
		defer element.retransmitMu.Unlock()
		return !element.retransmitting
	}, 5*time.Second, time.Millisecond)
	return msg
}

func (c *unansweredClient) reply(req *pool.Message, typ message.Type, set func(resp *pool.Message)) {
	c.t.Helper()
	resp := pool.NewMessage(context.Background())
	resp.SetType(typ)
	resp.SetMessageID(req.MessageID())
	set(resp)
	datagram, err := resp.MarshalWithEncoder(coder.DefaultCoder)
	require.NoError(c.t, err)
	require.NoError(c.t, c.cc.Process(nil, datagram))
}

// replyBlock answers req, the first request, so that the client sends the
// request for the next block, and returns that one.
func (c *unansweredClient) replyBlock(req *pool.Message, upload bool) *pool.Message {
	c.t.Helper()
	return c.replyBlockWith(req, upload, false)
}

// replyBlockWith is replyBlock with a reply that is a notification if observe
// is set.
func (c *unansweredClient) replyBlockWith(req *pool.Message, upload, observe bool) *pool.Message {
	c.t.Helper()
	count := c.session.writtenCount()
	c.reply(req, message.Acknowledgement, func(resp *pool.Message) {
		resp.SetToken(req.Token())
		if observe {
			resp.SetObserve(2)
		}
		value, err := blockwise.EncodeBlockOption(blockwise.SZX1024, 0, true)
		require.NoError(c.t, err)
		if upload {
			resp.SetCode(codes.Continue)
			resp.SetOptionUint32(message.Block1, value)
			return
		}
		resp.SetCode(codes.Content)
		resp.SetOptionUint32(message.Block2, value)
		resp.SetBody(bytes.NewReader(make([]byte, 1024)))
	})
	return c.written(count + 1)
}

// loseAll lets the retransmissions of the last request end.
func (c *unansweredClient) loseAll() {
	c.cc.CheckExpirations(time.Now().Add(61 * time.Second))
	c.cc.CheckExpirations(time.Now().Add(10 * time.Minute))
}

// requireUsable requires that a request, which is the count-th message written,
// gets its response. It has the token of the failed request, unless that one
// was the registration of an observation: then the deregistration, which the
// client sends before, holds that token.
func (c *unansweredClient) requireUsable(count int, observe bool) {
	c.t.Helper()
	require.NoError(c.t, c.cc.Context().Err(), "the connection was closed")
	respond := func(req *pool.Message) {
		c.reply(req, message.Acknowledgement, func(resp *pool.Message) {
			resp.SetCode(codes.Content)
			resp.SetToken(req.Token())
		})
	}
	token := byte(0x01)
	if observe {
		deregistration := c.written(count)
		value, err := deregistration.Observe()
		require.NoError(c.t, err)
		require.Equal(c.t, uint32(1), value)
		respond(deregistration)
		token++
		count++
	}
	done := c.start(token, false, c.do)
	respond(c.written(count))
	require.NoError(c.t, c.result(done))
}

// When the peer does not acknowledge the request for the next block, or
// rejects it with a Reset, only the request that the block belongs to fails,
// at once and as it does at its first block: the connection goes on.
func TestUnansweredContinuationKeepsConnection(t *testing.T) {
	for _, tc := range []struct {
		name   string
		upload bool
		// observe registers an observation in place of Do.
		observe bool
		// notification makes the first response a notification.
		notification bool
	}{
		{name: message.Block1.String(), upload: true},
		{name: message.Block2.String()},
		{name: "Block1 of a registration", upload: true, observe: true},
		{name: "Block2 of a registration", observe: true},
		{name: "notification of a registration", observe: true, notification: true},
	} {
		send := func(c *unansweredClient) func(*pool.Message) error {
			if tc.observe {
				return c.observe
			}
			return c.do
		}
		t.Run(tc.name+" not acknowledged", func(t *testing.T) {
			c := newUnansweredClient(t)
			done := c.start(0x01, tc.upload, send(c))
			next := c.replyBlockWith(c.written(1), tc.upload, tc.notification)
			c.loseAll()
			require.Equal(t, next.MessageID(), c.written(3).MessageID())
			require.ErrorIs(t, c.result(done), ErrMessageNotAcknowledged)
			require.ErrorIs(t, <-c.reported, ErrMessageNotAcknowledged)
			c.requireUsable(4, tc.observe)
			require.Empty(t, c.reported, "the error is reported once")
		})
		t.Run(tc.name+" reset", func(t *testing.T) {
			c := newUnansweredClient(t)
			done := c.start(0x01, tc.upload, send(c))
			next := c.replyBlockWith(c.written(1), tc.upload, tc.notification)
			c.reset(next)
			require.ErrorIs(t, c.result(done), ErrMessageReset)
			c.requireUsable(3, tc.observe)
		})
	}
}

// The ACK of the first block of a registration may be lost when a separate
// Continue already asked for the next one. Once that one fails, so does the
// registration, without waiting for the ACK, and the first block is not sent
// again.
func TestUnansweredBlockOfRegistrationWithoutAcknowledgement(t *testing.T) {
	c := newUnansweredClient(t)
	done := c.start(0x01, true, c.observe)
	c.written(1)
	c.separate(blockReply{code: codes.Continue, option: message.Block1, more: true})
	c.reset(c.written(2))
	require.ErrorIs(t, c.result(done), ErrMessageReset)
	c.requireUsable(3, true)
	sent := c.session.writtenCount()
	c.loseAll()
	require.Equal(t, sent, c.session.writtenCount())
}

// A notification to the peer can have the token of a registration of our own
// that failed, and Observe 0: it still waits for its ACK.
func TestNotificationWithTokenOfFailedRegistration(t *testing.T) {
	c := newUnansweredClient(t)
	done := c.start(0x01, true, c.observe)
	c.written(1)
	c.separate(blockReply{code: codes.Continue, option: message.Block1, more: true})

	msg := pool.NewMessage(t.Context())
	msg.SetToken(message.Token{0x01})
	msg.SetCode(codes.POST)
	msg.SetObserve(0)
	require.NotNil(t, c.cc.registrationEnd(msg).Done())
	msg.SetCode(codes.Content)
	require.Nil(t, c.cc.registrationEnd(msg).Done())
	msg.SetCode(codes.POST)
	msg.SetObserve(1)
	require.Nil(t, c.cc.registrationEnd(msg).Done())

	c.reset(c.written(2))
	require.ErrorIs(t, c.result(done), ErrMessageReset)
}

// The upload of a request written with WriteMessage ends with its block that
// got no answer: its token can be used again.
func TestUnansweredBlockOfWrittenRequestEndsUpload(t *testing.T) {
	for _, reset := range []bool{false, true} {
		t.Run(map[bool]string{false: "not acknowledged", true: "rejected"}[reset], func(t *testing.T) {
			c := newUnansweredClient(t)
			write := func() *pool.Message {
				count := c.session.writtenCount()
				done := c.start(0x01, true, c.cc.WriteMessage)
				first := c.written(count + 1)
				next := c.replyBlock(first, true)
				require.NoError(t, c.result(done))
				return next
			}
			next := write()
			want := ErrMessageNotAcknowledged
			if reset {
				want = ErrMessageReset
				c.reply(next, message.Reset, func(*pool.Message) {})
			} else {
				c.loseAll()
			}
			select {
			case err := <-c.reported:
				require.ErrorIs(t, err, want)
			case <-time.After(5 * time.Second):
				require.FailNow(t, "the error was not reported")
			}
			require.NoError(t, c.cc.Context().Err(), "the connection was closed")
			write()
		})
	}
}

var errUnansweredTestWrite = errors.New("write failed")

// A write that the transport fails still closes the connection when it is that
// of the next Block1 block, and the request fails at once also when it is a
// retransmission of the request for the next Block2 block.
func TestFailedRetransmissionOfContinuation(t *testing.T) {
	for _, upload := range []bool{false, true} {
		t.Run(map[bool]string{false: message.Block2.String(), true: message.Block1.String()}[upload], func(t *testing.T) {
			c := newUnansweredClient(t)
			done := c.start(0x01, upload, c.do)
			c.replyBlock(c.written(1), upload)
			c.session.setWriteError(errUnansweredTestWrite)
			for i := range 3 {
				c.cc.CheckExpirations(time.Now().Add(time.Duration(i+1) * 61 * time.Second))
			}
			require.ErrorIs(t, c.result(done), errUnansweredTestWrite)
			if upload {
				require.Eventually(t, func() bool { return c.cc.Context().Err() != nil }, 5*time.Second, time.Millisecond)
				return
			}
			require.NoError(t, c.cc.Context().Err())
		})
	}
}

// blockReply is a response to a request in blocks, not matched to one of its
// messages by the message ID, as the server sends it after an Empty ACK that
// got lost, or repeats it.
type blockReply struct {
	code   codes.Code
	option message.OptionID
	num    int64
	more   bool
	etag   byte
	// size is that of the payload.
	size int
	// szx is the size of the block in the option, SZX1024 when zero.
	szx blockwise.SZX
}

func (c *unansweredClient) separate(replies ...blockReply) {
	c.t.Helper()
	for _, reply := range replies {
		resp := pool.NewMessage(context.Background())
		resp.SetType(message.NonConfirmable)
		resp.SetMessageID(message.GetMID())
		c.setReply(resp, reply)
		datagram, err := resp.MarshalWithEncoder(coder.DefaultCoder)
		require.NoError(c.t, err)
		require.NoError(c.t, c.cc.Process(nil, datagram))
	}
}

// setReply sets reply on resp, with the token of the first request.
func (c *unansweredClient) setReply(resp *pool.Message, reply blockReply) {
	c.t.Helper()
	resp.SetToken(message.Token{0x01})
	resp.SetCode(reply.code)
	if reply.option != 0 {
		szx := reply.szx
		if szx == 0 {
			szx = blockwise.SZX1024
		}
		value, err := blockwise.EncodeBlockOption(szx, reply.num, reply.more)
		require.NoError(c.t, err)
		resp.SetOptionUint32(reply.option, value)
	}
	if reply.etag != 0 {
		require.NoError(c.t, resp.SetETag([]byte{reply.etag}))
	}
	if reply.size > 0 {
		resp.SetBody(bytes.NewReader(make([]byte, reply.size)))
	}
}

// piggybacked sends reply in the ACK of req.
func (c *unansweredClient) piggybacked(req *pool.Message, reply blockReply) {
	c.t.Helper()
	c.reply(req, message.Acknowledgement, func(resp *pool.Message) { c.setReply(resp, reply) })
}

func (c *unansweredClient) reset(req *pool.Message) {
	c.t.Helper()
	c.reply(req, message.Reset, func(*pool.Message) {})
	select {
	case err := <-c.reported:
		require.ErrorIs(c.t, err, ErrMessageReset)
	case <-time.After(5 * time.Second):
		require.FailNow(c.t, "the error was not reported")
	}
}

// requireReported waits for the error of a block that was dropped.
func (c *unansweredClient) requireReported() {
	c.t.Helper()
	select {
	case err := <-c.reported:
		require.ErrorIs(c.t, err, blockwise.ErrRequestEntityIncomplete)
	case <-time.After(5 * time.Second):
		require.FailNow(c.t, "the error was not reported")
	}
}

func (c *unansweredClient) requireWaits(done <-chan error) {
	c.t.Helper()
	select {
	case err := <-done:
		require.FailNow(c.t, "the request ended", "%v", err)
	case <-time.After(20 * time.Millisecond):
	}
}

// A request for a block that fails does not end the transfer when that went on
// meanwhile, or when another request may still get the same block. The last
// request that may ends it.
func TestUnansweredContinuationOfTransferThatGoesOn(t *testing.T) {
	const blockSize = 1024
	content := func(num int64, more bool, etag byte) blockReply {
		return blockReply{code: codes.Content, option: message.Block2, num: num, more: more, etag: etag, size: blockSize}
	}
	next := func(num int64) blockReply {
		return blockReply{code: codes.Continue, option: message.Block1, num: num, more: true}
	}
	changed := blockReply{code: codes.Changed}
	for _, tc := range []struct {
		name string
		// blocks is the number of blocks of the body to upload.
		blocks int
		// replies make the client send one request each.
		replies []blockReply
		// rejected are the requests rejected first, by their number.
		rejected []int
		// last is then rejected and ends the transfer, unless zero: then
		// complete completes it.
		last     int
		complete []blockReply
	}{
		{name: "upload went on", blocks: 3, replies: []blockReply{next(0), next(1)}, rejected: []int{2}, complete: []blockReply{changed}},
		{name: "upload went on, then the last block", blocks: 3, replies: []blockReply{next(0), next(1)}, rejected: []int{2}, last: 3},
		{name: "later block of an upload", blocks: 3, replies: []blockReply{next(0), next(1)}, last: 3},
		{name: "block uploaded twice", blocks: 2, replies: []blockReply{next(0), next(0)}, rejected: []int{2}, complete: []blockReply{changed}},
		{name: "block uploaded twice, both rejected", blocks: 2, replies: []blockReply{next(0), next(0)}, rejected: []int{3}, last: 2},
		{name: "upload answered", blocks: 2, replies: []blockReply{next(0), content(0, true, 1)}, rejected: []int{2}, complete: []blockReply{content(1, false, 1)}},
		{name: "download went on", replies: []blockReply{content(0, true, 1), content(1, true, 1)}, rejected: []int{2}, complete: []blockReply{content(2, false, 1)}},
		{name: "later block of a download", replies: []blockReply{content(0, true, 1), content(1, true, 1)}, last: 3},
		{name: "block requested twice", replies: []blockReply{content(0, true, 1), content(0, true, 1)}, rejected: []int{2}, complete: []blockReply{content(1, false, 1)}},
		{name: "block requested twice, both rejected", replies: []blockReply{content(0, true, 1), content(0, true, 1)}, rejected: []int{3}, last: 2},
		{name: "representation changed", replies: []blockReply{content(0, true, 1), content(0, true, 2)}, rejected: []int{2}, complete: []blockReply{content(1, false, 2)}},
		{name: "representation changed, then rejected", replies: []blockReply{content(0, true, 1), content(0, true, 2)}, last: 3},
		{name: "transfer started later", replies: []blockReply{content(1, false, 1), content(0, true, 1)}, rejected: []int{2}, complete: []blockReply{content(1, false, 1)}},
		{name: "transfer not started, then the response", replies: []blockReply{content(1, false, 1), content(1, false, 1)}, rejected: []int{2}, complete: []blockReply{{code: codes.Content}}},
		{name: "transfer not started, both rejected", replies: []blockReply{content(1, false, 1), content(1, false, 1)}, rejected: []int{2}, last: 3},
		{name: "transfer not started", replies: []blockReply{content(1, false, 1)}, last: 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := newUnansweredClient(t)
			req := c.cc.AcquireMessage(t.Context())
			req.SetToken(message.Token{0x01})
			req.SetCode(codes.GET)
			if tc.blocks > 0 {
				req.SetCode(codes.POST)
				req.SetBody(bytes.NewReader(make([]byte, tc.blocks*blockSize)))
			}
			done := make(chan error, 1)
			go func() { done <- c.do(req) }()
			c.reply(c.written(1), message.Acknowledgement, func(*pool.Message) {})
			for i, reply := range tc.replies {
				c.separate(reply)
				c.written(i + 2)
			}
			for _, number := range tc.rejected {
				c.reset(c.session.writtenAt(number - 1))
				c.requireWaits(done)
			}
			if tc.last > 0 {
				c.reset(c.session.writtenAt(tc.last - 1))
				require.ErrorIs(t, c.result(done), ErrMessageReset)
			} else {
				c.separate(tc.complete...)
				require.NoError(t, c.result(done))
			}
			require.NoError(t, c.cc.Context().Err(), "the connection was closed")
		})
	}
}

// A block that does not continue the transfer, in the ACK of the request for
// the next block, answers that request. The transfer goes on only while
// another request may still get the block.
func TestDroppedBlockAnswersContinuation(t *testing.T) {
	const small, large = blockwise.SZX64, blockwise.SZX1024
	for _, num := range []int64{0, 1} {
		for _, tc := range []struct {
			name string
			// requests is the number of requests for the block.
			requests int
			// resetFirst rejects the last request before the other is
			// answered, and resetLast after it.
			resetFirst, resetLast bool
		}{
			{name: "only request", requests: 1},
			{name: "other request rejected before", requests: 2, resetFirst: true},
			{name: "other request rejected after", requests: 2, resetLast: true},
			{name: "other request answered", requests: 2},
		} {
			t.Run(fmt.Sprintf("%v/%v", num, tc.name), func(t *testing.T) {
				c := newUnansweredClient(t)
				req := c.cc.AcquireMessage(t.Context())
				req.SetToken(message.Token{0x01})
				req.SetCode(codes.POST)
				done := make(chan error, 1)
				go func() { done <- c.do(req) }()
				c.reply(c.written(1), message.Acknowledgement, func(*pool.Message) {})
				first := blockReply{code: codes.Content, option: message.Block2, more: true, size: 64, szx: small}
				for i := range tc.requests {
					c.separate(first)
					c.written(i + 2)
				}
				if tc.resetFirst {
					c.reset(c.session.writtenAt(2))
					c.requireWaits(done)
				}
				c.piggybacked(c.session.writtenAt(1), blockReply{code: codes.Content, option: message.Block2, num: num, more: true, size: 1024, szx: large})
				if tc.requests == 1 || tc.resetFirst {
					require.ErrorIs(t, c.result(done), blockwise.ErrRequestEntityIncomplete)
				} else {
					c.requireWaits(done)
					if tc.resetLast {
						c.requireReported()
						c.reset(c.session.writtenAt(2))
						require.ErrorIs(t, c.result(done), ErrMessageReset)
					} else {
						c.piggybacked(c.session.writtenAt(2), blockReply{code: codes.Content, option: message.Block2, num: 1, size: 64, szx: small})
						require.NoError(t, c.result(done))
					}
				}
				require.NoError(t, c.cc.Context().Err(), "the connection was closed")
			})
		}
	}
}

// An incomplete block 0 that OSCORE has yet to verify, in the ACK of a request
// for the next block, does not end the transfer, but answers that request: the
// transfer ends with the other one.
func TestUnverifiedBlockAnswersContinuation(t *testing.T) {
	c := newUnansweredClient(t)
	req := c.cc.AcquireMessage(t.Context())
	req.SetToken(message.Token{0x01})
	req.SetCode(codes.POST)
	// The request is protected, the responses are not.
	req.SetOptionBytes(message.OSCORE, []byte{0x09, 0x01})
	done := make(chan error, 1)
	go func() { done <- c.do(req) }()
	c.reply(c.written(1), message.Acknowledgement, func(*pool.Message) {})
	for i := range 2 {
		c.separate(blockReply{code: codes.Content, option: message.Block2, more: true, size: 64, szx: blockwise.SZX64})
		c.written(i + 2)
	}
	c.piggybacked(c.session.writtenAt(1), blockReply{code: codes.Content, option: message.Block2, more: true, size: 32})
	c.requireReported()
	c.requireWaits(done)
	c.reset(c.session.writtenAt(2))
	require.ErrorIs(t, c.result(done), ErrMessageReset)
	require.NoError(t, c.cc.Context().Err(), "the connection was closed")
}

// The answer to a request for a block does not end the wait for the response
// when it no longer matters: another transfer waits for its next block, or the
// response was delivered.
func TestDroppedBlockOfOtherTransfer(t *testing.T) {
	small := func(num int64, more bool) blockReply {
		return blockReply{code: codes.Content, option: message.Block2, num: num, more: more, size: 64, szx: blockwise.SZX64}
	}
	large := blockReply{code: codes.Content, option: message.Block2, more: true, size: 1024}
	post := func(c *unansweredClient, blocks int) <-chan error {
		req := c.cc.AcquireMessage(c.t.Context())
		req.SetToken(message.Token{0x01})
		req.SetCode(codes.POST)
		if blocks > 0 {
			req.SetBody(bytes.NewReader(make([]byte, blocks*1024)))
		}
		done := make(chan error, 1)
		go func() { done <- c.do(req) }()
		return done
	}

	t.Run("last block of the request", func(t *testing.T) {
		c := newUnansweredClient(t)
		done := post(c, 2)
		c.reply(c.written(1), message.Acknowledgement, func(*pool.Message) {})
		c.separate(blockReply{code: codes.Continue, option: message.Block1, more: true})
		upload := c.written(2)
		c.separate(small(0, true))
		next := c.written(3)
		c.piggybacked(upload, large)
		c.requireWaits(done)
		c.piggybacked(next, small(1, false))
		require.NoError(t, c.result(done))
	})

	t.Run("response complete", func(t *testing.T) {
		c := newUnansweredClient(t)
		// The request takes the response only after the late block.
		writing, written := make(chan struct{}), make(chan struct{})
		var hooked atomic.Bool
		c.session.writeHook = func(*pool.Message) {
			if hooked.CompareAndSwap(false, true) {
				close(writing)
				<-written
			}
		}
		done := post(c, 0)
		<-writing
		c.separate(small(0, true))
		next := c.written(1)
		c.separate(small(1, false))
		c.piggybacked(next, small(1, false))
		close(written)
		c.reply(c.written(2), message.Acknowledgement, func(*pool.Message) {})
		require.NoError(t, c.result(done))
	})
}

// The upload of a request written with WriteMessage goes on when a block of it that the peer has acknowledged otherwise fails.
func TestUnansweredBlockOfWrittenRequestThatGoesOn(t *testing.T) {
	c := newUnansweredClient(t)
	req := c.cc.AcquireMessage(t.Context())
	req.SetToken(message.Token{0x01})
	req.SetCode(codes.POST)
	req.SetBody(bytes.NewReader(make([]byte, 4*1024)))
	done := make(chan error, 1)
	go func() { done <- c.cc.WriteMessage(req) }()
	c.reply(c.written(1), message.Acknowledgement, func(*pool.Message) {})
	require.NoError(t, c.result(done))
	next := blockReply{code: codes.Continue, option: message.Block1, more: true}
	c.separate(next)
	stale := c.written(2)
	next.num = 1
	c.separate(next)
	c.written(3)
	c.reset(stale)
	next.num = 2
	c.separate(next)
	c.written(4)
}

// The upload of an earlier request does not end the registration of an
// observation that has taken its token.
func TestUnansweredBlockOfEarlierRegistration(t *testing.T) {
	c := newUnansweredClient(t)
	earlier := c.start(0x01, true, func(req *pool.Message) error {
		req.SetObserve(0)
		return c.cc.WriteMessage(req)
	})
	c.reply(c.written(1), message.Acknowledgement, func(*pool.Message) {})
	require.NoError(t, c.result(earlier))
	registration := c.start(0x01, false, c.observe)
	registered := c.written(2)
	c.separate(blockReply{code: codes.Continue, option: message.Block1, more: true})
	c.reset(c.written(3))
	c.requireWaits(registration)
	c.reply(registered, message.Acknowledgement, func(resp *pool.Message) {
		resp.SetCode(codes.Content)
		resp.SetToken(registered.Token())
		resp.SetObserve(2)
	})
	require.NoError(t, c.result(registration))
}

// The first block of a request may still be written when the request is answered
// and an observation takes its token. The failure of that registration does not
// end the wait for the ACK of the block.
func TestFailedRegistrationWithTokenOfRequestBeingWritten(t *testing.T) {
	c := newUnansweredClient(t)
	first, release := make(chan int32, 1), make(chan struct{})
	var writes atomic.Int32
	c.session.writeHook = func(msg *pool.Message) {
		if writes.Add(1) == 1 {
			first <- msg.MessageID()
			<-release
		}
	}
	earlier := c.start(0x01, true, func(req *pool.Message) error {
		req.SetObserve(0)
		return c.cc.WriteMessage(req)
	})
	block := pool.NewMessage(t.Context())
	block.SetMessageID(<-first)
	c.separate(blockReply{code: codes.NotFound})
	// Until then, the response may reach the next exchange with the token.
	require.Eventually(t, func() bool { return c.processed.Load() == 1 }, 5*time.Second, time.Millisecond)
	require.False(t, c.cc.isTokenInUse(message.Token{0x01}))

	registration := c.start(0x01, true, c.observe)
	c.written(1)
	close(release)
	require.Equal(t, block.MessageID(), c.written(2).MessageID())
	c.requireWaits(earlier)
	c.separate(blockReply{code: codes.Continue, option: message.Block1, more: true})
	c.reset(c.written(3))
	require.ErrorIs(t, c.result(registration), ErrMessageReset)
	c.requireWaits(earlier)
	c.reply(block, message.Acknowledgement, func(*pool.Message) {})
	require.NoError(t, c.result(earlier))
}

// A Reset of the next block is reported also for a request that asks for the
// size of the blocks of its response, whose blocks are written asynchronously.
func TestResetBlockOfWrittenRequestWithBlock2IsReported(t *testing.T) {
	c := newUnansweredClient(t)
	done := c.start(0x01, true, func(req *pool.Message) error {
		value, err := blockwise.EncodeBlockOption(blockwise.SZX1024, 0, false)
		if err != nil {
			return err
		}
		req.SetOptionUint32(message.Block2, value)
		return c.cc.WriteMessage(req)
	})
	next := c.replyBlock(c.written(1), true)
	require.NoError(t, c.result(done))
	require.True(t, next.HasOption(message.Block2))
	c.reset(next)
	require.NoError(t, c.cc.Context().Err(), "the connection was closed")
}

// The upload of a request written with WriteMessage whose first block is not
// acknowledged ends with it: its token can be used again.
func TestUnansweredFirstBlockOfWrittenRequestEndsUpload(t *testing.T) {
	c := newUnansweredClient(t)
	done := c.start(0x01, true, c.cc.WriteMessage)
	c.written(1)
	c.loseAll()
	require.ErrorIs(t, c.result(done), ErrMessageNotAcknowledged)
	c.requireUsable(3, false)
}

// A request that waits as the connection is closed returns the error that ended
// its transfer before, if any.
func TestClosedConnectionReturnsErrorOfFailedTransfer(t *testing.T) {
	c := newUnansweredClient(t)
	errClosed := errors.New("closed")
	req := c.cc.AcquireMessage(t.Context())
	defer c.cc.ReleaseMessage(req)
	req.SetToken(message.Token{0x01})
	req.SetCode(codes.GET)
	_, err := c.cc.blockWise.Do(req, blockwise.SZX1024, 1024, c.cc.peerEndpoint(), func(sent *pool.Message) (*pool.Message, error) {
		c.separate(blockReply{code: codes.Content, option: message.Block2, more: true, size: 1024})
		next := c.written(1)
		require.ErrorIs(t, closedError(sent, errClosed), errClosed)
		c.reset(next)
		return nil, closedError(sent, errClosed)
	})
	require.ErrorIs(t, err, ErrMessageReset)
	require.NotErrorIs(t, err, errClosed)
}

// A response that the client rejects ends the request, also while the last
// block of its body is not acknowledged: the connection stays open.
func TestRejectedResponseBeforeAcknowledgementKeepsConnection(t *testing.T) {
	c := newUnansweredClient(t)
	c.cc.blockWise.SetMaxReceiveResponseBodySize(512)
	done := c.start(0x01, true, c.do)
	second := c.replyBlock(c.written(1), true)
	c.piggybacked(second, blockReply{code: codes.Continue, option: message.Block1, num: 1, more: true})
	last := c.written(3)
	c.separate(blockReply{code: codes.Content, option: message.Block2, more: true, size: 1024})
	require.ErrorIs(t, c.result(done), blockwise.ErrRequestEntityTooLarge)
	c.requireNotRegistered(last)
	c.requireUsable(4, false)
	time.Sleep(20 * time.Millisecond)
	require.NoError(t, c.cc.Context().Err(), "the connection was closed")
}

// The wait for the acknowledgement of a block may begin only after the response
// was rejected and the request returned: it ends at once then, too.
func TestBlockWrittenAsRequestReturnsIsNotAwaited(t *testing.T) {
	c := newUnansweredClient(t)
	c.cc.blockWise.SetMaxReceiveResponseBodySize(512)
	block := c.cc.AcquireMessage(t.Context())
	defer c.cc.ReleaseMessage(block)
	block.SetToken(message.Token{0x01})
	block.SetCode(codes.FETCH)
	req := c.cc.AcquireMessage(t.Context())
	defer c.cc.ReleaseMessage(req)
	req.SetToken(block.Token())
	req.SetCode(codes.FETCH)
	_, err := c.cc.blockWise.Do(req, blockwise.SZX1024, 1024, c.cc.peerEndpoint(), func(sent *pool.Message) (*pool.Message, error) {
		block.SetContext(sent.Context())
		c.separate(blockReply{code: codes.Content, option: message.Block2, more: true, size: 1024})
		return c.cc.doInternal(sent)
	})
	require.ErrorIs(t, err, blockwise.ErrRequestEntityTooLarge)

	done := make(chan error, 1)
	go func() { done <- c.cc.writeMessage(block) }()
	err = c.result(done)
	require.ErrorIs(t, err, blockwise.ErrRequestEntityTooLarge)
	require.True(t, continuationAbandoned(block, err), "the connection stays open")
	c.requireNotRegistered(block)
}

// requireNotRegistered waits for the end of the exchange of msg.
func (c *unansweredClient) requireNotRegistered(msg *pool.Message) {
	c.t.Helper()
	require.Eventually(c.t, func() bool {
		_, ok := c.cc.midHandlerContainer.Load(msg.MessageID())
		return !ok
	}, 5*time.Second, time.Millisecond)
}

// An error is reported once, also when an earlier block of the body is not
// acknowledged yet as a later one is rejected.
func TestResetBlockIsReportedOnce(t *testing.T) {
	c := newUnansweredClient(t)
	done := c.start(0x01, true, c.do)
	c.reply(c.written(1), message.Acknowledgement, func(*pool.Message) {})
	next := blockReply{code: codes.Continue, option: message.Block1, more: true}
	c.separate(next)
	earlier := c.written(2)
	next.num = 1
	c.separate(next)
	c.reset(c.written(3))
	require.ErrorIs(t, c.result(done), ErrMessageReset)
	c.requireNotRegistered(earlier)
	select {
	case err := <-c.reported:
		require.FailNow(t, "reported again", "%v", err)
	case <-time.After(20 * time.Millisecond):
	}
	require.NoError(t, c.cc.Context().Err(), "the connection was closed")
}

// A request for a block whose answer made the client send another one for the
// same block no longer gets that block: the transfer ends when the other ones
// fail.
func TestUnansweredBlockAfterAnsweredRequest(t *testing.T) {
	for _, tc := range []struct {
		name   string
		upload bool
		reply  blockReply
	}{
		{name: message.Block1.String(), upload: true, reply: blockReply{code: codes.Continue, option: message.Block1, more: true}},
		{name: message.Block2.String(), reply: blockReply{code: codes.Content, option: message.Block2, more: true, size: 1024}},
		{name: "Block2 without a transfer", reply: blockReply{code: codes.Content, option: message.Block2, num: 1, size: 1024}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := newUnansweredClient(t)
			done := c.start(0x01, tc.upload, c.do)
			c.reply(c.written(1), message.Acknowledgement, func(*pool.Message) {})
			c.separate(tc.reply)
			answered := c.written(2)
			c.separate(tc.reply)
			waiting := c.written(3)
			c.piggybacked(answered, tc.reply)
			c.reset(c.written(4))
			c.requireWaits(done)
			c.reset(waiting)
			require.ErrorIs(t, c.result(done), ErrMessageReset)
			require.NoError(t, c.cc.Context().Err(), "the connection was closed")
		})
	}
}

// Once a message is no longer registered, the wait for its acknowledgement
// returns what ended its exchange, not the error that ended its transfer.
func TestWaitForAcknowledgeOfEndedTransfer(t *testing.T) {
	c := newUnansweredClient(t)
	errFailed := errors.New("failed")
	req := c.cc.AcquireMessage(t.Context())
	defer c.cc.ReleaseMessage(req)
	req.SetToken(message.Token{0x01})
	req.SetCode(codes.GET)
	_, err := c.cc.blockWise.Do(req, blockwise.SZX1024, 1024, c.cc.peerEndpoint(), func(sent *pool.Message) (*pool.Message, error) {
		c.separate(blockReply{code: codes.Content, option: message.Block2, more: true, size: 1024})
		c.reset(c.written(1))
		require.ErrorIs(t, blockwise.ResponseError(sent.Context()), ErrMessageReset)
		sent.SetType(message.Confirmable)
		sent.SetMessageID(c.cc.GetMessageID())
		for _, ended := range []error{nil, errFailed} {
			for range 20 {
				acknowledged := make(chan error, 1)
				go func() {
					time.Sleep(time.Millisecond)
					acknowledged <- ended
				}()
				require.Equal(t, ended, c.cc.waitForAcknowledge(context.Background(), sent, acknowledged))
			}
		}
		return nil, errFailed
	})
	require.ErrorIs(t, err, errFailed)
}

// sendBlocksWhileRequestsWait makes the client get the first block of the
// response count times while it cannot write a request, and returns the
// function that lets it.
func (c *unansweredClient) sendBlocksWhileRequestsWait(count int32) func() {
	c.t.Helper()
	c.reply(c.written(1), message.Acknowledgement, func(*pool.Message) {})
	slots := c.cc.Transmission().nStart.Load()
	for range slots {
		takeOutstandingSlot(c.t, c.cc)
	}
	processed := c.processed.Load()
	for range count {
		c.separate(blockReply{code: codes.Content, option: message.Block2, more: true, size: 1024})
	}
	require.Eventually(c.t, func() bool { return c.processed.Load() == processed+count }, 5*time.Second, time.Millisecond)
	require.Equal(c.t, 1, queuedBlock2Continuations(c.cc))
	return func() {
		for range slots {
			c.cc.releaseOutstandingInteraction()
		}
	}
}

// A request for the next block that waits to be written is replaced by a newer
// one, so it gets no answer: once the written ones are rejected, the request of
// the application fails.
func TestUnansweredContinuationAfterReplacedOne(t *testing.T) {
	c := newUnansweredClient(t)
	done := c.start(0x01, false, c.do)
	write := c.sendBlocksWhileRequestsWait(3)
	write()
	last := c.written(3)
	c.reset(c.session.writtenAt(1))
	c.requireWaits(done)
	c.reset(last)
	require.ErrorIs(t, c.result(done), ErrMessageReset)
	require.Equal(t, 3, c.session.writtenCount())
}

// A replaced request no longer counts once the newer one is queued, as that one
// may then be written and fail at any moment.
func TestReplacedContinuationIsNotCountedOnceQueued(t *testing.T) {
	c := newUnansweredClient(t)
	done := c.start(0x01, false, c.do)
	write := c.sendBlocksWhileRequestsWait(2)
	key := block2ContinuationKey{token: string([]byte{0x01})}
	waiting := c.cc.block2Continuations.writing[key].next
	require.NotNil(t, waiting)
	// The newer one is not counted, as it is of no transfer.
	newer := c.cc.AcquireMessage(t.Context())
	require.NoError(t, waiting.request.Clone(newer))
	newer.SetContext(t.Context())
	_, replaced := c.cc.block2Continuations.add(key, &block2Continuation{request: newer, afterWrite: func() {}})
	require.Same(t, waiting, replaced)
	write()
	c.reset(c.written(2))
	require.ErrorIs(t, c.result(done), ErrMessageReset)
}
