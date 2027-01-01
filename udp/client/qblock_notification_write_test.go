package client

import (
	"bytes"
	"context"
	"sync"
	"testing"
	"time"

	"github.com/plgd-dev/go-coap/v3/message"
	"github.com/plgd-dev/go-coap/v3/message/codes"
	"github.com/plgd-dev/go-coap/v3/message/pool"
	"github.com/plgd-dev/go-coap/v3/net/blockwise"
	"github.com/plgd-dev/go-coap/v3/net/responsewriter"
	"github.com/plgd-dev/go-coap/v3/udp/coder"
	"github.com/stretchr/testify/require"
)

// closingInterruptedWriteSession is a gatedSession that closes itself when its
// held write, which has already sent the message, is interrupted because the
// context of the message has ended. So the test sees such a write, which would
// be reported as failed although its message was sent.
type closingInterruptedWriteSession struct {
	*gatedSession
}

func (s closingInterruptedWriteSession) WriteMessage(req *pool.Message) error {
	if err := s.gatedSession.WriteMessage(req); err != nil {
		return err
	}
	if err := req.Context().Err(); err != nil {
		_ = s.Close()
		return err
	}
	return nil
}

// A Reset to a confirmable Q-Block2 notification payload can arrive and
// cancel the observation before the write of the payload returns, as with a
// DTLS 1.3 write of pion/dtls/v4. Retiring the transfer must not interrupt
// that write, which would then fail although its payload was sent. Both the
// first payload, which the notifier sends, and a later one, which the engine
// sends asynchronously, are checked.
func TestQBlockNotificationResetDuringWriteKeepsConnection(t *testing.T) {
	t.Run("first payload", func(t *testing.T) {
		testQBlockNotificationResetDuringWrite(t, 0)
	})
	t.Run("later payload", func(t *testing.T) {
		testQBlockNotificationResetDuringWrite(t, 1)
	})
}

// heldNotificationWrite is a connection with an observer, which closes when a
// write of it is interrupted.
type heldNotificationWrite struct {
	cc      *Conn
	session closingInterruptedWriteSession
	// release ends the held write.
	release func()
}

// holdNotificationWrite holds the write of payload num of the next
// notification after it was "sent".
func holdNotificationWrite(t *testing.T, num int) heldNotificationWrite {
	t.Helper()
	session := closingInterruptedWriteSession{newGatedSession()}
	cfg := DefaultConfig
	cfg.QBlockwiseMode = blockwise.QBlockwiseOnly
	cc := NewConnWithOpts(session, &cfg, WithBlockWise(func(cc *Conn) *blockwise.BlockWise[*Conn] {
		return blockwise.New(cc, time.Minute, func(error) {}, nil)
	}))
	t.Cleanup(func() {
		_ = session.Close()
		cc.closeQBlocks()
	})
	gate := make(chan struct{})
	release := sync.OnceFunc(func() { close(gate) })
	t.Cleanup(release)
	session.holdWrite(num, gate)

	request := cc.AcquireMessage(cc.Context())
	defer cc.ReleaseMessage(request)
	request.SetCode(codes.GET)
	request.SetType(message.NonConfirmable)
	request.SetMessageID(1)
	request.SetToken(message.Token("observe"))
	request.SetObserve(0)
	require.NoError(t, request.SetPath("/observe"))
	value, err := blockwise.EncodeQBlockOption(blockwise.SZX16, 0, true)
	require.NoError(t, err)
	request.SetOptionUint32(message.QBlock2, value)
	w := responsewriter.New(cc.AcquireMessage(cc.Context()), cc)
	defer cc.ReleaseMessage(w.Message())
	cc.blockWise.Handle(w, request, blockwise.SZX16, session.MaxMessageSize(), cc.RemoteAddr(),
		func(w *responsewriter.ResponseWriter[*Conn], _ *pool.Message) {
			require.NoError(t, w.SetResponse(codes.Content, message.TextPlain, bytes.NewReader([]byte("initial"))))
			w.Message().SetObserve(10)
		})
	require.Equal(t, codes.Content, w.Message().Code())
	return heldNotificationWrite{cc: cc, session: session, release: release}
}

// notify writes a notification of size bytes.
func (h heldNotificationWrite) notify(ctx context.Context, typ message.Type, observe uint32, size int) error {
	notification := h.cc.AcquireMessage(ctx)
	defer h.cc.ReleaseMessage(notification)
	notification.SetCode(codes.Content)
	notification.SetType(typ)
	notification.SetToken(message.Token("observe"))
	notification.SetObserve(observe)
	notification.SetBody(bytes.NewReader(bytes.Repeat([]byte("n"), size)))
	return h.cc.WriteMessage(notification)
}

// next returns the next payload that is written.
func (h heldNotificationWrite) next(t *testing.T) *pool.Message {
	t.Helper()
	select {
	case payload := <-h.session.writes:
		return payload
	case <-time.After(5 * time.Second):
		require.FailNow(t, "no notification payload written")
		return nil
	}
}

// answer lets the connection receive an Empty message of type typ for payload.
func (h heldNotificationWrite) answer(t *testing.T, payload *pool.Message, typ message.Type) {
	t.Helper()
	answer := pool.NewMessage(context.Background())
	answer.SetCode(codes.Empty)
	answer.SetType(typ)
	answer.SetMessageID(payload.MessageID())
	data, err := answer.MarshalWithEncoder(coder.DefaultCoder)
	require.NoError(t, err)
	require.NoError(t, h.cc.Process(nil, data))
}

// testQBlockNotificationResetDuringWrite resets payload num of a
// notification of two payloads while its write is held.
func testQBlockNotificationResetDuringWrite(t *testing.T, num int) {
	h := holdNotificationWrite(t, num)
	written := make(chan error, 1)
	go func() { written <- h.notify(h.cc.Context(), message.Confirmable, 11, 32) }()

	for range num {
		h.answer(t, h.next(t), message.Acknowledgement)
	}
	payload := h.next(t)
	require.Equal(t, message.Confirmable, payload.Type())
	require.True(t, payload.HasOption(message.QBlock2))
	h.answer(t, payload, message.Reset)
	h.release()

	select {
	case err := <-written:
		if num == 0 {
			require.Error(t, err, "a Reset is not an acknowledgement")
		}
	case <-time.After(5 * time.Second):
		require.FailNow(t, "the notification write did not return")
	}
	// The write of a later payload returns on its own.
	require.Never(t, func() bool { return h.session.Context().Err() != nil }, 100*time.Millisecond, 5*time.Millisecond,
		"the Reset to a notification payload being written closed the connection")
	require.ErrorIs(t, h.notify(h.cc.Context(), message.Confirmable, 12, 32), blockwise.ErrQBlockObservationCanceled,
		"the Reset to the notification ends its observation")
}

// The context of a notification usually ends once WriteMessage has returned,
// also while a later payload is being written. That neither interrupts the
// write, which would close the connection, nor ends the body.
func TestQBlockNotificationContextEndsDuringWriteOfLaterPayload(t *testing.T) {
	for _, typ := range []message.Type{message.Confirmable, message.NonConfirmable} {
		t.Run(typ.String(), func(t *testing.T) {
			h := holdNotificationWrite(t, 1)
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			written := make(chan error, 1)
			go func() { written <- h.notify(ctx, typ, 11, 48) }()
			for num := range 3 {
				payload := h.next(t)
				require.Equal(t, typ, payload.Type())
				if num == 1 {
					require.NoError(t, <-written)
					cancel()
					h.release()
				}
				if typ == message.Confirmable {
					h.answer(t, payload, message.Acknowledgement)
				}
			}
			require.NoError(t, h.session.Context().Err())
		})
	}
}
