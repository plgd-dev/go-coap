package client

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/plgd-dev/go-coap/v3/message"
	"github.com/plgd-dev/go-coap/v3/message/codes"
	"github.com/plgd-dev/go-coap/v3/message/pool"
	"github.com/plgd-dev/go-coap/v3/net/blockwise"
	"github.com/plgd-dev/go-coap/v3/net/responsewriter"
	"github.com/plgd-dev/go-coap/v3/options/config"
	"github.com/plgd-dev/go-coap/v3/udp/coder"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestBlock1TransferSurvivesTransientResponseWriteError checks that a
// transient local send error (ENOBUFS / WSAENOBUFS) while writing the 2.31 Continue of a
// Block1 transfer is treated as a lost datagram (RFC 7252 §4.2): the
// connection, its deduplication cache and the Block1 transfer state are kept,
// so the retransmitted CON is answered from the cache (RFC 7252 §4.5) and the
// transfer completes with 2.04 (RFC 7959 §2.5).
func TestBlock1TransferSurvivesTransientResponseWriteError(t *testing.T) {
	if !errTransientSendIsTransient {
		t.Skip("platform has no transient send errno")
	}
	session := newRecordingSession()
	defer func() { require.NoError(t, session.Close()) }()

	payload := bytes.Repeat([]byte("0123456789abcdef"), 3)
	var errsMu sync.Mutex
	var errs []error
	completed := make(chan struct{}, 8)
	received := make(chan []byte, 1)

	cfg := DefaultConfig
	cfg.BlockwiseEnable = true
	cfg.BlockwiseSZX = blockwise.SZX16
	cfg.Errors = func(err error) {
		errsMu.Lock()
		errs = append(errs, err)
		errsMu.Unlock()
	}
	cfg.Handler = func(w *responsewriter.ResponseWriter[*Conn], req *pool.Message) {
		if req.Code() != codes.POST {
			return
		}
		var body []byte
		if req.Body() != nil {
			var err error
			body, err = io.ReadAll(req.Body())
			if err != nil {
				// Reported through cfg.Errors; the error count is asserted below.
				cfg.Errors(err)
				return
			}
		}
		received <- body
		assert.NoError(t, w.SetResponse(codes.Changed, message.TextPlain, nil))
	}
	cfg.ProcessReceivedMessage = func(req *pool.Message, cc *Conn, handler config.HandlerFunc[*Conn]) {
		cc.ProcessReceivedMessageWithHandler(req, handler)
		completed <- struct{}{}
	}
	cc := NewConnWithOpts(session, &cfg, WithBlockWise(func(cc *Conn) *blockwise.BlockWise[*Conn] {
		return blockwise.New(cc, time.Minute, cfg.Errors, nil)
	}))

	send := func(mid int32, num int64, more bool) {
		t.Helper()
		req := cc.AcquireMessage(context.Background())
		defer cc.ReleaseMessage(req)
		req.SetType(message.Confirmable)
		req.SetCode(codes.POST)
		req.SetMessageID(mid)
		req.SetToken([]byte("block1"))
		require.NoError(t, req.SetPath("/upload"))
		req.SetContentFormat(message.TextPlain)
		block, err := blockwise.EncodeBlockOption(blockwise.SZX16, num, more)
		require.NoError(t, err)
		req.SetOptionUint32(message.Block1, block)
		req.SetBody(bytes.NewReader(payload[num*16 : (num+1)*16]))
		datagram, err := req.MarshalWithEncoder(coder.DefaultCoder)
		require.NoError(t, err)
		require.NoError(t, cc.Process(nil, datagram))
		select {
		case <-completed:
		case <-time.After(time.Second):
			require.FailNow(t, "request was not processed")
		}
		waitForNoPendingMessages(t, cc)
	}
	requireLastResponse := func(mid int32, code codes.Code) {
		t.Helper()
		resp := session.lastWritten()
		require.NotNil(t, resp)
		require.Equal(t, message.Acknowledgement, resp.Type())
		require.Equal(t, mid, resp.MessageID())
		require.Equal(t, code, resp.Code())
	}

	// The 2.31 Continue for block 0 is dropped by the local stack.
	session.mu.Lock()
	session.writeErr = os.NewSyscallError("sendmsg", errTransientSend)
	session.writeErrorHook = func() { session.setWriteError(nil) }
	session.mu.Unlock()
	send(100, 0, true)
	require.Equal(t, 0, session.writtenCount())
	require.NoError(t, session.Context().Err(), "transient send error must not close the connection")

	// The peer retransmits block 0 with the same MID and gets the cached reply.
	send(100, 0, true)
	requireLastResponse(100, codes.Continue)

	send(101, 1, true)
	requireLastResponse(101, codes.Continue)
	send(102, 2, false)
	requireLastResponse(102, codes.Changed)

	select {
	case body := <-received:
		require.Equal(t, payload, body)
	case <-time.After(time.Second):
		require.FailNow(t, "handler did not receive the assembled body")
	}

	errsMu.Lock()
	defer errsMu.Unlock()
	require.Len(t, errs, 1)
	require.ErrorIs(t, errs[0], errTransientSend)
}

// TestResponseWriteErrorClosesConnectionOnlyIfNotTransient checks both
// outcomes of a failed response write, for a response set by the handler and
// for the empty ACK the connection writes when the handler leaves a
// request-class code: a transient local send error keeps the connection, any
// other error closes it, and either is reported to Errors.
func TestResponseWriteErrorClosesConnectionOnlyIfNotTransient(t *testing.T) {
	writeFailed := errors.New("write failed")
	for _, tc := range []struct {
		name      string
		writeErr  error
		keepsConn bool
	}{
		{name: "transient", writeErr: os.NewSyscallError("sendmsg", errTransientSend), keepsConn: errTransientSendIsTransient},
		{name: "permanent", writeErr: writeFailed, keepsConn: false},
	} {
		for _, respond := range []bool{true, false} {
			name := tc.name + "/empty-ack"
			if respond {
				name = tc.name + "/handler-response"
			}
			t.Run(name, func(t *testing.T) {
				session := newRecordingSession()
				defer func() { require.NoError(t, session.Close()) }()
				var errsMu sync.Mutex
				var errs []error
				completed := make(chan struct{}, 1)
				cfg := DefaultConfig
				cfg.Errors = func(err error) {
					errsMu.Lock()
					errs = append(errs, err)
					errsMu.Unlock()
				}
				cfg.Handler = func(w *responsewriter.ResponseWriter[*Conn], _ *pool.Message) {
					if respond {
						assert.NoError(t, w.SetResponse(codes.Content, message.TextPlain, nil))
						return
					}
					w.Message().SetCode(codes.GET)
				}
				cfg.ProcessReceivedMessage = func(req *pool.Message, cc *Conn, handler config.HandlerFunc[*Conn]) {
					cc.ProcessReceivedMessageWithHandler(req, handler)
					completed <- struct{}{}
				}
				cc := NewConnWithOpts(session, &cfg)
				session.setWriteError(tc.writeErr)

				req := cc.AcquireMessage(context.Background())
				defer cc.ReleaseMessage(req)
				req.SetType(message.Confirmable)
				req.SetCode(codes.GET)
				req.SetMessageID(200)
				req.SetToken([]byte("token"))
				require.NoError(t, req.SetPath("/a"))
				datagram, err := req.MarshalWithEncoder(coder.DefaultCoder)
				require.NoError(t, err)
				require.NoError(t, cc.Process(nil, datagram))
				select {
				case <-completed:
				case <-time.After(time.Second):
					require.FailNow(t, "request was not processed")
				}

				if tc.keepsConn {
					require.NoError(t, session.Context().Err(), "a transient send error must not close the connection")
				} else {
					require.Error(t, session.Context().Err(), "a permanent write error must close the connection")
				}
				errsMu.Lock()
				defer errsMu.Unlock()
				require.NotEmpty(t, errs)
				require.ErrorIs(t, errs[len(errs)-1], tc.writeErr)
			})
		}
	}
}

// failNextWrite makes the next write of session fail with err and lets later
// writes through.
func failNextWrite(session *recordingSession, err error) {
	session.mu.Lock()
	session.writeErr = err
	session.writeErrorHook = func() { session.setWriteError(nil) }
	session.mu.Unlock()
}

// TestConfirmableTransientSendErrorIsRetransmitted checks that a confirmable
// message whose first transmission fails with a transient local send error
// stays in the retransmission queue: it is sent again after ACK_TIMEOUT with
// the same message ID, and the exchange completes on its ACK (RFC 7252 §4.2),
// instead of being abandoned while the connection stays open.
func TestConfirmableTransientSendErrorIsRetransmitted(t *testing.T) {
	if !errTransientSendIsTransient {
		t.Skip("platform has no transient send errno")
	}
	for _, tc := range []struct {
		name  string
		write func(cc *Conn, req *pool.Message) error
	}{
		{name: "awaiting-ack", write: (*Conn).writeMessage},
		{name: "pending-response", write: func(cc *Conn, req *pool.Message) error {
			return cc.writeMessageAsync(req)
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			session := newRecordingSession()
			defer func() { require.NoError(t, session.Close()) }()
			var errsMu sync.Mutex
			var errs []error
			cfg := DefaultConfig
			cfg.Errors = func(err error) {
				errsMu.Lock()
				errs = append(errs, err)
				errsMu.Unlock()
			}
			cc := NewConnWithOpts(session, &cfg)
			writeErr := os.NewSyscallError("sendmsg", errTransientSend)
			failNextWrite(session, writeErr)

			const mid = int32(0x1234)
			req := cc.AcquireMessage(context.Background())
			defer cc.ReleaseMessage(req)
			req.SetType(message.Confirmable)
			req.SetCode(codes.GET)
			req.SetMessageID(mid)
			req.SetToken([]byte("token"))
			require.NoError(t, req.SetPath("/a"))
			written := make(chan error, 1)
			go func() { written <- tc.write(cc, req) }()

			require.Eventually(t, func() bool {
				errsMu.Lock()
				defer errsMu.Unlock()
				return len(errs) == 1
			}, time.Second, time.Millisecond)
			require.Zero(t, session.writtenCount())
			require.NoError(t, session.Context().Err())

			cc.CheckExpirations(time.Now().Add(time.Minute))
			require.Equal(t, 1, session.writtenCount(), "the message must be retransmitted")
			require.Equal(t, mid, session.lastWritten().MessageID())
			require.Equal(t, message.Confirmable, session.lastWritten().Type())

			ack := cc.AcquireMessage(context.Background())
			defer cc.ReleaseMessage(ack)
			ack.SetType(message.Acknowledgement)
			ack.SetCode(codes.Empty)
			ack.SetMessageID(mid)
			datagram, err := ack.MarshalWithEncoder(coder.DefaultCoder)
			require.NoError(t, err)
			require.NoError(t, cc.Process(nil, datagram))
			select {
			case err := <-written:
				require.NoError(t, err)
			case <-time.After(time.Second):
				require.FailNow(t, "the write did not complete on the ACK")
			}
			errsMu.Lock()
			defer errsMu.Unlock()
			require.Len(t, errs, 1)
			require.ErrorIs(t, errs[0], writeErr)
		})
	}
}

// TestSeparateResponseIsRetransmittedUntilAcknowledged checks that the
// separate response to a non-confirmable request, sent as a confirmable
// message, is retransmitted until it is acknowledged (RFC 7252 §4.2), also
// when its first transmission fails with a transient send error.
func TestSeparateResponseIsRetransmittedUntilAcknowledged(t *testing.T) {
	for _, tc := range []struct {
		name      string
		writeErr  error
		firstSent int
	}{
		{name: "sent", firstSent: 1},
		{name: "transient-error", writeErr: os.NewSyscallError("sendmsg", errTransientSend)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if tc.writeErr != nil && !errTransientSendIsTransient {
				t.Skip("platform has no transient send errno")
			}
			session := newRecordingSession()
			defer func() { require.NoError(t, session.Close()) }()
			completed := make(chan struct{}, 2)
			cfg := DefaultConfig
			cfg.Errors = func(error) {}
			cfg.Handler = func(w *responsewriter.ResponseWriter[*Conn], _ *pool.Message) {
				assert.NoError(t, w.SetResponse(codes.Content, message.TextPlain, bytes.NewReader([]byte("payload"))))
			}
			cfg.ProcessReceivedMessage = func(req *pool.Message, cc *Conn, handler config.HandlerFunc[*Conn]) {
				cc.ProcessReceivedMessageWithHandler(req, handler)
				completed <- struct{}{}
			}
			cc := NewConnWithOpts(session, &cfg)
			if tc.writeErr != nil {
				failNextWrite(session, tc.writeErr)
			}
			process := func(msg *pool.Message) {
				t.Helper()
				datagram, err := msg.MarshalWithEncoder(coder.DefaultCoder)
				require.NoError(t, err)
				require.NoError(t, cc.Process(nil, datagram))
			}

			start := time.Now()
			req := cc.AcquireMessage(context.Background())
			defer cc.ReleaseMessage(req)
			req.SetType(message.NonConfirmable)
			req.SetCode(codes.GET)
			req.SetMessageID(0x2000)
			req.SetToken([]byte("token"))
			require.NoError(t, req.SetPath("/a"))
			process(req)
			select {
			case <-completed:
			case <-time.After(time.Second):
				require.FailNow(t, "request was not processed")
			}
			require.Equal(t, tc.firstSent, session.writtenCount())
			require.NoError(t, session.Context().Err())
			firstMID := int32(-1)
			if tc.firstSent > 0 {
				firstMID = session.lastWritten().MessageID()
			}

			// ACK_TIMEOUT is at most 3 s, so a retransmission is due 3.5 s
			// after the start.
			cc.CheckExpirations(start.Add(3500 * time.Millisecond))
			require.Equal(t, tc.firstSent+1, session.writtenCount(), "the separate response must be retransmitted")
			resp := session.lastWritten()
			require.Equal(t, message.Confirmable, resp.Type())
			require.Equal(t, codes.Content, resp.Code())
			if firstMID >= 0 {
				require.Equal(t, firstMID, resp.MessageID())
			}

			ack := cc.AcquireMessage(context.Background())
			defer cc.ReleaseMessage(ack)
			ack.SetType(message.Acknowledgement)
			ack.SetCode(codes.Empty)
			ack.SetMessageID(resp.MessageID())
			process(ack)
			require.Eventually(t, func() bool {
				_, ok := cc.midHandlerContainer.Load(resp.MessageID())
				return !ok
			}, time.Second, time.Millisecond, "the ACK must end the retransmission")
			cc.CheckExpirations(start.Add(time.Minute))
			require.Equal(t, tc.firstSent+1, session.writtenCount(), "an acknowledged response must not be retransmitted")
		})
	}
}

// TestRequestAfterTransientAckErrorIsNormalized checks that when the empty ACK
// for a confirmable response fails with a transient send error, the request
// the response's handler made is still sent as a new confirmable message with
// a message ID of this connection (RFC 7252 §4.4), not with the type and
// message ID it was left with.
func TestRequestAfterTransientAckErrorIsNormalized(t *testing.T) {
	if !errTransientSendIsTransient {
		t.Skip("platform has no transient send errno")
	}
	session := newRecordingSession()
	cfg := DefaultConfig
	cc := NewConnWithOpts(session, &cfg)
	defer func() { require.NoError(t, cc.Close()) }()

	const responseMID = int32(0x4570)
	token := message.Token{0xa2}
	cc.tokenHandlerContainer.Store(token.Hash(), func(w *responsewriter.ResponseWriter[*Conn], _ *pool.Message) {
		w.Message().SetCode(codes.GET)
		w.Message().SetType(message.NonConfirmable)
		w.Message().SetMessageID(responseMID)
	})
	writeErr := os.NewSyscallError("sendmsg", errTransientSend)
	failNextWrite(session, writeErr)

	response := cc.AcquireMessage(context.Background())
	response.SetType(message.Confirmable)
	response.SetCode(codes.Content)
	response.SetMessageID(responseMID)
	response.SetToken(token)
	processed := make(chan struct{})
	go func() {
		defer close(processed)
		cc.ProcessReceivedMessageWithHandler(response, cc.handleReq)
	}()

	require.Eventually(t, func() bool { return session.writtenCount() == 1 }, time.Second, time.Millisecond)
	req := session.lastWritten()
	require.Equal(t, codes.GET, req.Code())
	require.Equal(t, message.Confirmable, req.Type())
	require.NotEqual(t, responseMID, req.MessageID())
	require.NoError(t, session.Context().Err())

	require.NoError(t, cc.Close())
	select {
	case <-processed:
	case <-time.After(time.Second):
		require.FailNow(t, "processing did not end once the connection closed")
	}
}

// TestTransientRetransmissionErrorBacksOff checks that retransmissions that
// fail with a transient local send error count as transmissions: each next one
// waits for the doubled timeout (RFC 7252 §4.2) instead of being tried at the
// next check, the failures do not end the exchange, and the message is sent
// once the error clears.
func TestTransientRetransmissionErrorBacksOff(t *testing.T) {
	if !errTransientSendIsTransient {
		t.Skip("platform has no transient send errno")
	}
	session := newRecordingSession()
	defer func() { require.NoError(t, session.Close()) }()
	var errsMu sync.Mutex
	var errs []error
	cfg := DefaultConfig
	cfg.Errors = func(err error) {
		errsMu.Lock()
		errs = append(errs, err)
		errsMu.Unlock()
	}
	cc := NewConnWithOpts(session, &cfg)
	writeErr := os.NewSyscallError("sendmsg", errTransientSend)
	const failedAttempts = 3
	var attempts atomic.Int32
	session.mu.Lock()
	session.writeErr = writeErr
	session.writeErrorHook = func() {
		if attempts.Add(1) == failedAttempts {
			session.setWriteError(nil)
		}
	}
	session.mu.Unlock()

	const mid = int32(0x1236)
	req := cc.AcquireMessage(context.Background())
	defer cc.ReleaseMessage(req)
	req.SetType(message.Confirmable)
	req.SetCode(codes.GET)
	req.SetMessageID(mid)
	req.SetToken([]byte("token"))
	require.NoError(t, req.SetPath("/a"))
	start := time.Now()
	require.NoError(t, cc.writeMessageAsync(req))
	require.Equal(t, int32(1), attempts.Load())

	// ACK_TIMEOUT is between 2 s and 3 s, and each transmission restarts the
	// timeout, doubled. The checks run in less than a second, so the
	// retransmissions are due within [2 s, 3 s], [4 s, 6 s] and [8 s, 12 s]
	// of start.
	for _, step := range []struct {
		after    time.Duration
		attempts int32
		written  int
	}{
		{after: 1900 * time.Millisecond, attempts: 1},
		{after: 3500 * time.Millisecond, attempts: 2},
		{after: 3500 * time.Millisecond, attempts: 2},
		{after: 3900 * time.Millisecond, attempts: 2},
		{after: 6500 * time.Millisecond, attempts: 3},
		{after: 7900 * time.Millisecond, attempts: 3},
		{after: 12500 * time.Millisecond, attempts: 3, written: 1},
	} {
		cc.CheckExpirations(start.Add(step.after))
		require.Equal(t, step.attempts, attempts.Load(), "failed attempts at %v", step.after)
		require.Equal(t, step.written, session.writtenCount(), "transmissions at %v", step.after)
		_, ok := cc.midHandlerContainer.Load(mid)
		require.True(t, ok, "the exchange must stay at %v", step.after)
	}
	require.Equal(t, mid, session.lastWritten().MessageID())
	require.Less(t, time.Since(start), time.Second, "the timing assumptions need the checks to run in under a second")
	errsMu.Lock()
	defer errsMu.Unlock()
	require.Len(t, errs, failedAttempts)
	for _, err := range errs {
		require.ErrorIs(t, err, writeErr)
	}
}
