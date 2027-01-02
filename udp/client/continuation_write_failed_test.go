package client

import (
	"bytes"
	"context"
	"net"
	"testing"
	"time"

	"github.com/plgd-dev/go-coap/v3/message"
	"github.com/plgd-dev/go-coap/v3/message/codes"
	"github.com/plgd-dev/go-coap/v3/message/pool"
	"github.com/plgd-dev/go-coap/v3/net/blockwise"
	"github.com/plgd-dev/go-coap/v3/net/client"
	"github.com/stretchr/testify/require"
)

// answerFirstBlock is replyBlock when the request for the next block is not
// written.
func (c *unansweredClient) answerFirstBlock(upload bool) {
	c.t.Helper()
	reply := blockReply{code: codes.Content, option: message.Block2, more: true, size: 1024}
	if upload {
		reply = blockReply{code: codes.Continue, option: message.Block1, more: true}
	}
	c.piggybacked(c.written(1), reply)
}

func (c *unansweredClient) requireClosed() {
	c.t.Helper()
	require.Eventually(c.t, func() bool { return c.cc.Context().Err() != nil }, 5*time.Second, time.Millisecond)
}

// requireMaybeSent requires that err does not tell that the request was not
// sent: its first block was.
func requireMaybeSent(t *testing.T, err error) {
	t.Helper()
	var notSent *client.RequestNotSentError
	require.NotErrorAs(t, err, &notSent)
}

// A request returns the error with which the first write of its next block
// failed, although the connection is closed for it.
func TestFailedFirstWriteOfContinuation(t *testing.T) {
	for _, tc := range []struct {
		name    string
		upload  bool
		observe bool
		// block2 makes the request ask for the size of the response blocks.
		block2 bool
	}{
		{name: message.Block1.String(), upload: true},
		{name: message.Block2.String()},
		{name: "Block1 of a registration", upload: true, observe: true},
		{name: "Block2 of a registration", observe: true},
		{name: "Block1 of a request with Block2", upload: true, block2: true},
	} {
		run := func(name string, fail func(c *unansweredClient), check func(t *testing.T, err error)) {
			t.Run(tc.name+" "+name, func(t *testing.T) {
				c := newUnansweredClient(t)
				send := c.do
				if tc.observe {
					send = c.observe
				}
				if tc.block2 {
					send = withBlock2(send)
				}
				done := c.start(0x01, tc.upload, send)
				c.written(1)
				fail(c)
				c.answerFirstBlock(tc.upload)
				err := c.result(done)
				check(t, err)
				requireMaybeSent(t, err)
				c.requireClosed()
			})
		}
		isWriteError := func(t *testing.T, err error) { require.ErrorIs(t, err, errUnansweredTestWrite) }
		run("failed", func(c *unansweredClient) { c.session.setWriteError(errUnansweredTestWrite) }, isWriteError)
		run("not sent", func(c *unansweredClient) {
			c.session.setWriteError(&client.RequestNotSentError{Err: errUnansweredTestWrite})
		}, isWriteError)
		run("closed socket", func(c *unansweredClient) { c.session.setWriteError(net.ErrClosed) },
			func(t *testing.T, err error) { require.ErrorIs(t, err, net.ErrClosed) })
		run("not registered", func(c *unansweredClient) { c.cc.Transmission().SetTransmissionNStart(0) },
			func(t *testing.T, err error) { require.ErrorContains(t, err, "invalid NStart") })
	}
}

// withBlock2 returns send for a request that also carries Block2: then its next
// Block1 blocks are written asynchronously, as the requests for Block2 blocks.
func withBlock2(send func(*pool.Message) error) func(*pool.Message) error {
	return func(req *pool.Message) error {
		value, err := blockwise.EncodeBlockOption(blockwise.SZX1024, 0, false)
		if err != nil {
			return err
		}
		req.SetOptionUint32(message.Block2, value)
		return send(req)
	}
}

// The next block that is too large to be sent fails only its request.
func TestTooLargeBlockFailsRequest(t *testing.T) {
	if !errMessageSizeKeepsConn {
		t.Skip("the error of a too large datagram is not recognized")
	}
	for _, tc := range []struct {
		name   string
		upload bool
		block2 bool
	}{
		{name: message.Block1.String(), upload: true},
		{name: message.Block2.String()},
		{name: "Block1 of a request with Block2", upload: true, block2: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := newUnansweredClient(t)
			send := c.do
			if tc.block2 {
				send = withBlock2(send)
			}
			done := c.start(0x01, tc.upload, send)
			c.written(1)
			c.session.setWriteError(errMessageSize)
			c.answerFirstBlock(tc.upload)
			require.ErrorIs(t, c.result(done), errMessageSize)
			// The connection would be closed before the error is reported.
			require.ErrorIs(t, <-c.reported, errMessageSize)
			c.session.setWriteError(nil)
			c.requireUsable(2, false)
			require.Empty(t, c.reported, "the error is reported once")
		})
	}
}

// A request whose connection the application closes during the transfer tells
// that, not that the write of a block failed.
func TestClosedConnectionDuringTransfer(t *testing.T) {
	for _, upload := range []bool{false, true} {
		t.Run(map[bool]string{false: message.Block2.String(), true: message.Block1.String()}[upload], func(t *testing.T) {
			c := newUnansweredClient(t)
			done := c.start(0x01, upload, c.do)
			c.replyBlock(c.written(1), upload)
			require.NoError(t, c.cc.Close())
			// The request may see the end of the connection while it still waits
			// for its acknowledgement, which adds to the message.
			require.ErrorContains(t, c.result(done), "connection was closed: context canceled")
		})
	}
}

// When the connection is closed for the write of a block that failed, no other
// request for a block of the transfer is answered: the request returns the error
// of that write.
func TestFailedWriteOfOneOfTwoContinuations(t *testing.T) {
	for _, upload := range []bool{false, true} {
		t.Run(map[bool]string{false: message.Block2.String(), true: message.Block1.String()}[upload], func(t *testing.T) {
			reply := blockReply{code: codes.Content, option: message.Block2, more: true, size: 1024}
			if upload {
				reply = blockReply{code: codes.Continue, option: message.Block1, more: true}
			}
			c := newUnansweredClient(t)
			done := c.start(0x01, upload, c.do)
			c.reply(c.written(1), message.Acknowledgement, func(*pool.Message) {})
			c.separate(reply)
			c.written(2)
			c.session.setWriteError(errUnansweredTestWrite)
			c.separate(reply)
			require.ErrorIs(t, c.result(done), errUnansweredTestWrite)
			c.requireClosed()
		})
	}
}

// As above, for a retransmission of an earlier block of the body.
func TestFailedRetransmissionOfEarlierBlock(t *testing.T) {
	c := newUnansweredClient(t)
	done := c.start(0x01, true, c.do)
	c.reply(c.written(1), message.Acknowledgement, func(*pool.Message) {})
	next := blockReply{code: codes.Continue, option: message.Block1, more: true}
	c.separate(next)
	earlier := c.written(2)
	next.num = 1
	c.separate(next)
	c.written(3)
	element, ok := c.cc.midHandlerContainer.Load(earlier.MessageID())
	require.True(t, ok)
	c.cc.removeFailedMidHandler(earlier.MessageID(), element, errUnansweredTestWrite)
	require.ErrorIs(t, c.result(done), errUnansweredTestWrite)
	c.requireClosed()
}

// A retransmission that was not sent does not tell that the request was not:
// another request for the same block may still be answered, and the request
// fails with the last one, without that mark.
func TestUnsentRetransmissionOfContinuation(t *testing.T) {
	content := blockReply{code: codes.Content, option: message.Block2, more: true, size: 1024}
	for _, answered := range []bool{false, true} {
		t.Run(map[bool]string{false: "both fail", true: "other answered"}[answered], func(t *testing.T) {
			c := newUnansweredClient(t)
			done := c.start(0x01, false, c.do)
			c.reply(c.written(1), message.Acknowledgement, func(*pool.Message) {})
			c.separate(content)
			first := c.written(2)
			c.separate(content)
			second := c.written(3)
			fail := func(msg *pool.Message) {
				element, ok := c.cc.midHandlerContainer.Load(msg.MessageID())
				require.True(t, ok)
				c.session.setWriteError(&client.RequestNotSentError{Err: errUnansweredTestWrite})
				now := time.Now().Add(61 * time.Second)
				require.True(t, element.Retransmit(now))
				c.cc.retransmitMidHandler(newExpirationClock(now), msg.MessageID(), 1, element)
				c.session.setWriteError(nil)
				require.ErrorIs(t, <-c.reported, errUnansweredTestWrite)
				c.requireNotRegistered(msg)
			}
			fail(first)
			c.requireWaits(done)
			if answered {
				last := content
				last.num, last.more = 1, false
				c.piggybacked(second, last)
				require.NoError(t, c.result(done))
			} else {
				fail(second)
				err := c.result(done)
				require.ErrorIs(t, err, errUnansweredTestWrite)
				requireMaybeSent(t, err)
			}
			require.NoError(t, c.cc.Context().Err(), "the connection was closed")
		})
	}
}

// The next block of a request that cannot be copied closes the connection: the
// request returns the reason. An error that only tells that the connection is
// closed already does not hide why.
func TestFailedCopyOfContinuation(t *testing.T) {
	for _, closed := range []bool{false, true} {
		t.Run(map[bool]string{false: "open", true: "closed before"}[closed], func(t *testing.T) {
			c := newUnansweredClient(t)
			req := c.cc.AcquireMessage(t.Context())
			defer c.cc.ReleaseMessage(req)
			req.SetToken(message.Token{0x01})
			req.SetCode(codes.GET)
			_, err := c.cc.blockWise.Do(req, blockwise.SZX1024, 1024, c.cc.peerEndpoint(), func(sent *pool.Message) (*pool.Message, error) {
				c.separate(blockReply{code: codes.Content, option: message.Block2, more: true, size: 1024})
				next := c.written(1)
				if closed {
					require.NoError(t, c.cc.Close())
					c.cc.handleHandlerWriteError(next.Context(), net.ErrClosed)
					require.NoError(t, blockwise.ResponseError(sent.Context()))
					c.cc.handleHandlerWriteError(next.Context(), errUnansweredTestWrite)
				} else {
					next.SetBody(failingBody{})
					c.cc.handleHandlerWriteError(next.Context(), c.cc.queueBlock2Continuation(next, func() {}))
				}
				return nil, closedError(sent, context.Canceled)
			})
			require.ErrorIs(t, err, errUnansweredTestWrite)
			c.requireClosed()
		})
	}
}

// failingBody is a body that cannot be read.
type failingBody struct{}

func (failingBody) Read([]byte) (int, error)       { return 0, errUnansweredTestWrite }
func (failingBody) Seek(int64, int) (int64, error) { return 0, errUnansweredTestWrite }

// Nothing waits for the response to a request written with WriteMessage: a
// failed write of its next block only closes the connection.
func TestFailedFirstWriteOfBlockOfWrittenRequest(t *testing.T) {
	c := newUnansweredClient(t)
	done := c.start(0x01, true, c.cc.WriteMessage)
	c.written(1)
	c.session.setWriteError(errUnansweredTestWrite)
	c.answerFirstBlock(true)
	require.NoError(t, c.result(done))
	c.requireClosed()
	require.ErrorIs(t, <-c.reported, errUnansweredTestWrite)
}

// The next block of a body that was not sent ends the request, whose first
// block was sent.
func TestEndUploadWithUnsentBlock(t *testing.T) {
	c := newUnansweredClient(t)
	done := c.start(0x01, true, c.do)
	next := c.replyBlock(c.written(1), true)
	blockwise.EndContinuation(next.Context(), &client.RequestNotSentError{Err: errUnansweredTestWrite})
	err := c.result(done)
	require.ErrorIs(t, err, errUnansweredTestWrite)
	requireMaybeSent(t, err)
}

// As the connection stays open then, another request with the same block may
// still be answered.
func TestTooLargeBlockWhileAnotherIsPending(t *testing.T) {
	if !errMessageSizeKeepsConn {
		t.Skip("the error of a too large datagram is not recognized")
	}
	c := newUnansweredClient(t)
	done := c.start(0x01, true, c.do)
	c.reply(c.written(1), message.Acknowledgement, func(*pool.Message) {})
	next := blockReply{code: codes.Continue, option: message.Block1, more: true}
	c.separate(next)
	pending := c.written(2)
	c.session.setWriteError(errMessageSize)
	c.separate(next)
	require.ErrorIs(t, <-c.reported, errMessageSize)
	c.requireWaits(done)
	c.session.setWriteError(nil)
	c.piggybacked(pending, blockReply{code: codes.Changed})
	require.NoError(t, c.result(done))
}

// With OSCORE Outer Block-wise, the first block of a response is not verified
// yet: also then a registration returns the error for which the connection is
// closed.
func TestFailedWriteOfContinuationOfUnverifiedResponse(t *testing.T) {
	for _, notification := range []bool{false, true} {
		t.Run(map[bool]string{false: "without Observe", true: "with Observe"}[notification], func(t *testing.T) {
			c := observeWithOSCOREOuterBlockwise(t, func(*pool.Message) {})
			token, exchange := c.unprotectWritten(1)
			c.session.setWriteError(&client.RequestNotSentError{Err: errUnansweredTestWrite})
			var options []message.Option
			if notification {
				options = append(options, message.Option{ID: message.Observe, Value: []byte{1}})
			}
			protected, err := c.server.ProtectResponseWithPartialIV(message.Message{
				Code: codes.Content, Token: token, Options: options, Payload: make([]byte, 100),
			}, exchange)
			require.NoError(t, err)
			c.handle(func(resp *pool.Message) {
				// The first block of the protected response.
				block, errB := blockwise.EncodeBlockOption(blockwise.SZX64, 0, true)
				require.NoError(t, errB)
				payload := protected.Payload
				protected.Payload = nil
				resp.SetMessage(protected)
				resp.SetOptionUint32(message.Block2, block)
				resp.SetBody(bytes.NewReader(payload[:64]))
			})
			err = <-c.registered
			require.ErrorIs(t, err, errUnansweredTestWrite)
			requireMaybeSent(t, err)
			require.Eventually(t, func() bool { return c.cc.Context().Err() != nil }, 5*time.Second, time.Millisecond)
			require.Empty(t, c.registered)
			require.Empty(t, c.bodies)
		})
	}
}
