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

// closingInterruptedWriteSession is a gatedSession that, like the session of
// a DTLS server connection, closes itself when its held write, which has
// already sent the message, is interrupted because the context of the message
// has ended (see net.Conn.WriteWithContext).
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
// that write: on a DTLS server connection the interrupted write closes the
// connection. Both the first payload, which the notifier sends, and a later
// one, which the engine sends asynchronously, are checked.
func TestQBlockNotificationResetDuringWriteKeepsConnection(t *testing.T) {
	t.Run("first payload", func(t *testing.T) {
		testQBlockNotificationResetDuringWrite(t, 0)
	})
	t.Run("later payload", func(t *testing.T) {
		testQBlockNotificationResetDuringWrite(t, 1)
	})
}

// testQBlockNotificationResetDuringWrite resets payload num of a
// notification of two payloads while its write is held.
func testQBlockNotificationResetDuringWrite(t *testing.T, num int) {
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
	session.holdWrite(num, gate) // hold the write of the notification payload after it was "sent"

	token := message.Token("observe")
	request := cc.AcquireMessage(cc.Context())
	defer cc.ReleaseMessage(request)
	request.SetCode(codes.GET)
	request.SetType(message.NonConfirmable)
	request.SetMessageID(1)
	request.SetToken(token)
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

	notify := func(observe uint32) error {
		notification := cc.AcquireMessage(cc.Context())
		defer cc.ReleaseMessage(notification)
		notification.SetCode(codes.Content)
		notification.SetType(message.Confirmable)
		notification.SetToken(token)
		notification.SetObserve(observe)
		notification.SetBody(bytes.NewReader(bytes.Repeat([]byte("n"), 32)))
		return cc.WriteMessage(notification)
	}
	written := make(chan error, 1)
	go func() { written <- notify(11) }()

	var payload *pool.Message
	for i := 0; i <= num; i++ {
		select {
		case payload = <-session.writes:
		case <-time.After(5 * time.Second):
			require.FailNow(t, "no notification payload written")
		}
		if i < num {
			ack := pool.NewMessage(context.Background())
			ack.SetCode(codes.Empty)
			ack.SetType(message.Acknowledgement)
			ack.SetMessageID(payload.MessageID())
			data, ackErr := ack.MarshalWithEncoder(coder.DefaultCoder)
			require.NoError(t, ackErr)
			require.NoError(t, cc.Process(nil, data))
		}
	}
	require.Equal(t, message.Confirmable, payload.Type())
	require.True(t, payload.HasOption(message.QBlock2))
	reset := pool.NewMessage(context.Background())
	reset.SetCode(codes.Empty)
	reset.SetType(message.Reset)
	reset.SetMessageID(payload.MessageID())
	data, err := reset.MarshalWithEncoder(coder.DefaultCoder)
	require.NoError(t, err)
	require.NoError(t, cc.Process(nil, data))
	release()

	select {
	case err = <-written:
		if num == 0 {
			require.Error(t, err, "a Reset is not an acknowledgement")
		}
	case <-time.After(5 * time.Second):
		require.FailNow(t, "the notification write did not return")
	}
	// The write of a later payload returns on its own.
	require.Never(t, func() bool { return session.Context().Err() != nil }, 100*time.Millisecond, 5*time.Millisecond,
		"the Reset to a notification payload being written closed the connection")
	require.ErrorIs(t, notify(12), blockwise.ErrQBlockObservationCanceled,
		"the Reset to the notification ends its observation")
}
