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

	"github.com/plgd-dev/go-coap/v3/internal/requestnotsent"
	"github.com/plgd-dev/go-coap/v3/message"
	"github.com/plgd-dev/go-coap/v3/message/codes"
	"github.com/plgd-dev/go-coap/v3/message/pool"
	"github.com/plgd-dev/go-coap/v3/net/blockwise"
	netclient "github.com/plgd-dev/go-coap/v3/net/client"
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
		{name: "peer-unreachable", writeErr: os.NewSyscallError("sendmsg", errPeerUnreachable), keepsConn: errPeerUnreachableIsLost},
		{name: "message-size", writeErr: os.NewSyscallError("sendmsg", errMessageSize), keepsConn: errMessageSizeKeepsConn},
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
	for _, errno := range lostDatagramErrnos() {
		t.Run(errno.Error(), func(t *testing.T) {
			for _, tc := range confirmableWrites() {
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
					writeErr := os.NewSyscallError("sendmsg", errno)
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
					// The error is reported before the first transmission ends;
					// until then, an expiration check does not retransmit it.
					waitFirstTransmissionEnded(t, cc, mid)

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
		})
	}
}

// TestResponseToNonConfirmableRequestIsNotRetransmitted checks that the
// response to a non-confirmable request is sent as a non-confirmable message
// (RFC 7252 §5.2.3) that holds no retransmission state, so a request from a
// spoofed address yields one datagram (RFC 7252 §11.3). A transient send
// error loses it, as a lost datagram would, and keeps the connection.
func TestResponseToNonConfirmableRequestIsNotRetransmitted(t *testing.T) {
	for _, tc := range []struct {
		name     string
		writeErr error
		written  int
	}{
		{name: "sent", written: 1},
		{name: "transient-error", writeErr: os.NewSyscallError("sendmsg", errTransientSend)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if tc.writeErr != nil && !errTransientSendIsTransient {
				t.Skip("platform has no transient send errno")
			}
			session := newRecordingSession()
			defer func() { require.NoError(t, session.Close()) }()
			completed := make(chan struct{}, 1)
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

			start := time.Now()
			req := cc.AcquireMessage(context.Background())
			defer cc.ReleaseMessage(req)
			req.SetType(message.NonConfirmable)
			req.SetCode(codes.GET)
			req.SetMessageID(0x2000)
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
			require.Equal(t, tc.written, session.writtenCount())
			require.NoError(t, session.Context().Err())
			if tc.written > 0 {
				resp := session.lastWritten()
				require.Equal(t, message.NonConfirmable, resp.Type())
				require.Equal(t, codes.Content, resp.Code())
			}
			require.Zero(t, midHandlerCount(cc), "a NON response must hold no retransmission state")

			cc.CheckExpirations(start.Add(time.Minute))
			require.Equal(t, tc.written, session.writtenCount(), "a NON response must not be retransmitted")
		})
	}
}

// waitFirstTransmissionEnded waits until the first transmission of the
// confirmable message mid has ended, so that an expiration check may
// retransmit it.
func waitFirstTransmissionEnded(t *testing.T, cc *Conn, mid int32) {
	t.Helper()
	require.Eventually(t, func() bool {
		value, ok := cc.midHandlerContainer.Load(mid)
		if !ok {
			return false
		}
		value.retransmitMu.Lock()
		defer value.retransmitMu.Unlock()
		return !value.retransmitting
	}, time.Second, time.Millisecond)
}

// confirmableWrite is a way to write a confirmable message: waiting for its
// ACK or leaving its response pending.
type confirmableWrite struct {
	name  string
	write func(cc *Conn, req *pool.Message) error
}

func confirmableWrites() []confirmableWrite {
	return []confirmableWrite{
		{name: "awaiting-ack", write: (*Conn).writeMessage},
		{name: "pending-response", write: (*Conn).writeMessageAsync},
	}
}

// lostDatagramErrnos returns the write errors handled as a lost datagram on
// this platform: a transient send error and a peer-unreachable error the
// retry did not clear.
func lostDatagramErrnos() []error {
	var errs []error
	if errTransientSendIsTransient {
		errs = append(errs, errTransientSend)
	}
	if errPeerUnreachableIsLost {
		errs = append(errs, errPeerUnreachable)
	}
	return errs
}

func midHandlerCount(cc *Conn) int {
	n := 0
	cc.midHandlerContainer.Range(func(int32, *midElement) bool {
		n++
		return true
	})
	return n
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
	cc.tokenHandlerContainer.Store(string(token), func(w *responsewriter.ResponseWriter[*Conn], _ *pool.Message) {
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
	for _, errno := range lostDatagramErrnos() {
		t.Run(errno.Error(), func(t *testing.T) {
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
			writeErr := os.NewSyscallError("sendmsg", errno)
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
			// doubled timeout at the time of the check that sent it. The first
			// retransmission is due within [2 s, 3 s] of start and is sent by the
			// check at 3.5 s; the second is due within [4 s, 6 s] of that check,
			// [7.5 s, 9.5 s] of start, and is sent by the check at 9.6 s; the third is
			// due within [8 s, 12 s] of that check, [17.6 s, 21.6 s] of start.
			for _, step := range []struct {
				after    time.Duration
				attempts int32
				written  int
			}{
				{after: 1900 * time.Millisecond, attempts: 1},
				{after: 3500 * time.Millisecond, attempts: 2},
				{after: 3500 * time.Millisecond, attempts: 2},
				{after: 7400 * time.Millisecond, attempts: 2},
				{after: 9600 * time.Millisecond, attempts: 3},
				{after: 17500 * time.Millisecond, attempts: 3},
				{after: 21700 * time.Millisecond, attempts: 3, written: 1},
			} {
				cc.CheckExpirations(start.Add(step.after))
				require.Equal(t, step.attempts, attempts.Load(), "failed attempts at %v", step.after)
				require.Equal(t, step.written, session.writtenCount(), "transmissions at %v", step.after)
				_, ok := cc.midHandlerContainer.Load(mid)
				require.True(t, ok, "the exchange must stay at %v", step.after)
			}
			require.Equal(t, mid, session.lastWritten().MessageID())
			errsMu.Lock()
			defer errsMu.Unlock()
			require.Len(t, errs, failedAttempts)
			for _, err := range errs {
				require.ErrorIs(t, err, writeErr)
			}
		})
	}
}

// TestRetransmissionBackOffCountsFromWriteEnd checks that the next
// retransmission timeout counts from the end of a write that blocked, not
// from the check that started it, so a slow write does not shorten the
// back-off.
func TestRetransmissionBackOffCountsFromWriteEnd(t *testing.T) {
	if !errTransientSendIsTransient {
		t.Skip("platform has no transient send errno")
	}
	const blocked = 500 * time.Millisecond
	session := newRecordingSession()
	defer func() { require.NoError(t, session.Close()) }()
	cfg := DefaultConfig
	cfg.Errors = func(error) {}
	// ACK_TIMEOUT is exactly 2 s.
	cfg.TransmissionAcknowledgeRandomFactor = 1
	cc := NewConnWithOpts(session, &cfg)
	var attempts atomic.Int32
	session.mu.Lock()
	session.writeErr = os.NewSyscallError("sendmsg", errTransientSend)
	session.writeErrorHook = func() {
		if attempts.Add(1) == 2 {
			time.Sleep(blocked)
		}
	}
	session.mu.Unlock()

	const mid = int32(0x1237)
	req := cc.AcquireMessage(context.Background())
	defer cc.ReleaseMessage(req)
	req.SetType(message.Confirmable)
	req.SetCode(codes.GET)
	req.SetMessageID(mid)
	req.SetToken([]byte("token"))
	require.NoError(t, req.SetPath("/a"))
	start := time.Now()
	require.NoError(t, cc.writeMessageAsync(req))

	// The retransmission at 3.5 s blocks for 0.5 s, so it ends at 4 s and the
	// next one is due 4 s later, at 8 s, not at 7.5 s.
	cc.CheckExpirations(start.Add(3500 * time.Millisecond))
	require.Equal(t, int32(2), attempts.Load())
	cc.CheckExpirations(start.Add(7800 * time.Millisecond))
	require.Equal(t, int32(2), attempts.Load(), "the back-off must count from the end of the blocked write")
	cc.CheckExpirations(start.Add(8200 * time.Millisecond))
	require.Equal(t, int32(3), attempts.Load())
}

// TestRetransmissionBackOffIncludesEarlierBlockedWrites checks that when one
// expiration pass retransmits two messages and the first write blocks, the
// back-off of the second one also counts from the end of its own write,
// which came after the blocked one.
func TestRetransmissionBackOffIncludesEarlierBlockedWrites(t *testing.T) {
	if !errTransientSendIsTransient {
		t.Skip("platform has no transient send errno")
	}
	const blocked = 500 * time.Millisecond
	session := newRecordingSession()
	defer func() { require.NoError(t, session.Close()) }()
	cfg := DefaultConfig
	cfg.Errors = func(error) {}
	// ACK_TIMEOUT is exactly 2 s, and both messages can be outstanding.
	cfg.TransmissionAcknowledgeRandomFactor = 1
	cfg.TransmissionNStart = 2
	cc := NewConnWithOpts(session, &cfg)
	var attempts atomic.Int32
	session.mu.Lock()
	session.writeErr = os.NewSyscallError("sendmsg", errTransientSend)
	session.writeErrorHook = func() {
		// Attempts 1 and 2 are the first transmissions; attempt 3 is the first
		// write of the expiration pass, whichever message it is.
		if attempts.Add(1) == 3 {
			time.Sleep(blocked)
		}
	}
	session.mu.Unlock()

	start := time.Now()
	for i, mid := range []int32{0x1238, 0x1239} {
		req := cc.AcquireMessage(context.Background())
		req.SetType(message.Confirmable)
		req.SetCode(codes.GET)
		req.SetMessageID(mid)
		req.SetToken([]byte{byte('a' + i)})
		require.NoError(t, req.SetPath("/a"))
		require.NoError(t, cc.writeMessageAsync(req))
		cc.ReleaseMessage(req)
	}
	require.Equal(t, int32(2), attempts.Load())

	// Both retransmissions are due at 3.5 s. The first write blocks until
	// 4 s, so both end at about 4 s and the next ones are due at 8 s.
	cc.CheckExpirations(start.Add(3500 * time.Millisecond))
	require.Equal(t, int32(4), attempts.Load())
	cc.CheckExpirations(start.Add(7800 * time.Millisecond))
	require.Equal(t, int32(4), attempts.Load(), "the back-off must include the earlier blocked write of the pass")
	cc.CheckExpirations(start.Add(8200 * time.Millisecond))
	require.Equal(t, int32(6), attempts.Load())
}

// TestFirstAckTimeoutCountsFromFirstWriteEnd checks that a message whose
// first write blocks is not retransmitted while that write is in progress,
// and that its first ACK timeout counts from the end of the write (RFC 7252
// §4.2), for a write that waits for the ACK and for one that does not.
func TestFirstAckTimeoutCountsFromFirstWriteEnd(t *testing.T) {
	if !errTransientSendIsTransient {
		t.Skip("platform has no transient send errno")
	}
	for _, tc := range []struct {
		name  string
		write func(cc *Conn, req *pool.Message) error
	}{
		{name: "awaiting-ack", write: (*Conn).writeMessage},
		{name: "async", write: (*Conn).writeMessageAsync},
	} {
		t.Run(tc.name, func(t *testing.T) {
			const blocked = 500 * time.Millisecond
			session := newRecordingSession()
			defer func() { require.NoError(t, session.Close()) }()
			cfg := DefaultConfig
			cfg.Errors = func(error) {}
			// ACK_TIMEOUT is exactly 2 s.
			cfg.TransmissionAcknowledgeRandomFactor = 1
			cc := NewConnWithOpts(session, &cfg)
			var attempts atomic.Int32
			firstWriteStarted := make(chan struct{})
			session.mu.Lock()
			session.writeErr = os.NewSyscallError("sendmsg", errTransientSend)
			session.writeErrorHook = func() {
				if attempts.Add(1) == 1 {
					close(firstWriteStarted)
					time.Sleep(blocked)
				}
			}
			session.mu.Unlock()

			const mid = int32(0x123a)
			req := cc.AcquireMessage(context.Background())
			defer cc.ReleaseMessage(req)
			req.SetType(message.Confirmable)
			req.SetCode(codes.GET)
			req.SetMessageID(mid)
			req.SetToken([]byte("token"))
			require.NoError(t, req.SetPath("/a"))
			start := time.Now()
			written := make(chan struct{})
			go func() {
				defer close(written)
				_ = tc.write(cc, req)
			}()
			// The write must end before req is released.
			defer func() {
				require.NoError(t, cc.Close())
				<-written
			}()

			<-firstWriteStarted
			// The first write is in progress, so a check, even one long past
			// the ACK timeout, must not retransmit the message.
			cc.CheckExpirations(start.Add(10 * time.Second))
			require.Equal(t, int32(1), attempts.Load(), "a message must not be retransmitted while its first write is in progress")
			require.Eventually(t, func() bool {
				elem, ok := cc.midHandlerContainer.Load(mid)
				if !ok {
					return false
				}
				elem.retransmitMu.Lock()
				defer elem.retransmitMu.Unlock()
				return !elem.retransmitting
			}, 2*time.Second, time.Millisecond)

			// The first write ended at about 0.5 s, so the first
			// retransmission is due at about 2.5 s, not at 2 s.
			cc.CheckExpirations(start.Add(2300 * time.Millisecond))
			require.Equal(t, int32(1), attempts.Load(), "the first ACK timeout must count from the end of the first write")
			cc.CheckExpirations(start.Add(2700 * time.Millisecond))
			require.Equal(t, int32(2), attempts.Load())
		})
	}
}

// TestConfirmableNotSentWriteIsNotRetransmitted checks that a confirmable
// message whose write was not sent because its context ended fails at once
// as not sent, even when the error of a failed peer-unreachable or transient
// attempt is joined to it: it is not left to retransmission as a lost
// datagram would be.
func TestConfirmableNotSentWriteIsNotRetransmitted(t *testing.T) {
	for _, attemptErr := range []error{errPeerUnreachable, errTransientSend} {
		for _, tc := range confirmableWrites() {
			t.Run(attemptErr.Error()+"/"+tc.name, func(t *testing.T) {
				session := newRecordingSession()
				defer func() { require.NoError(t, session.Close()) }()
				cfg := DefaultConfig
				cfg.Errors = func(error) {}
				cc := NewConnWithOpts(session, &cfg)
				writeErr := &netclient.RequestNotSentError{Err: errors.Join(context.Canceled, os.NewSyscallError("sendmsg", attemptErr))}
				failNextWrite(session, writeErr)

				const mid = int32(0x1240)
				req := cc.AcquireMessage(context.Background())
				defer cc.ReleaseMessage(req)
				req.SetType(message.Confirmable)
				req.SetCode(codes.GET)
				req.SetMessageID(mid)
				req.SetToken([]byte("token"))
				require.NoError(t, req.SetPath("/a"))
				written := make(chan error, 1)
				go func() { written <- tc.write(cc, req) }()
				select {
				case err := <-written:
					var notSent *netclient.RequestNotSentError
					require.ErrorAs(t, err, &notSent)
				case <-time.After(time.Second):
					require.FailNow(t, "the write did not fail at once")
				}
				_, ok := cc.midHandlerContainer.Load(mid)
				require.False(t, ok, "a message that was not sent must not stay queued for retransmission")
				cc.CheckExpirations(time.Now().Add(time.Minute))
				require.Zero(t, session.writtenCount())
			})
		}
	}
}

// TestRetransmissionNotSentKeepsFirstSend checks that a confirmable message
// whose first datagram was sent, and whose retransmissions then all fail
// before they are sent, does not fail as a message of which nothing was sent.
// The error of the last attempt stays in the chain.
func TestRetransmissionNotSentKeepsFirstSend(t *testing.T) {
	session := newRecordingSession()
	defer func() { require.NoError(t, session.Close()) }()
	cfg := DefaultConfig
	cfg.Errors = func(error) {}
	cc := NewConnWithOpts(session, &cfg)

	const mid = int32(0x1241)
	req := cc.AcquireMessage(context.Background())
	defer cc.ReleaseMessage(req)
	req.SetType(message.Confirmable)
	req.SetCode(codes.GET)
	req.SetMessageID(mid)
	req.SetToken([]byte("token"))
	require.NoError(t, req.SetPath("/a"))
	written := make(chan error, 1)
	go func() { written <- cc.writeMessage(req) }()
	require.Eventually(t, func() bool { return session.writtenCount() == 1 }, time.Second, time.Millisecond)
	waitFirstTransmissionEnded(t, cc, mid)

	refused := &netclient.RequestNotSentError{Err: errors.New("refused before it was sent")}
	session.setWriteError(refused)
	now := time.Now()
	for range 100 {
		now = now.Add(time.Minute)
		cc.CheckExpirations(now)
	}
	select {
	case err := <-written:
		require.Equal(t, 1, session.writtenCount())
		require.ErrorIs(t, err, refused)
		require.False(t, requestnotsent.NothingSent(err), "the first datagram was sent")
	case <-time.After(time.Second):
		require.FailNow(t, "the write did not end")
	}
}
