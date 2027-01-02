package client

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"testing"
	"time"

	"github.com/plgd-dev/go-coap/v3/internal/testutil"
	"github.com/plgd-dev/go-coap/v3/message"
	"github.com/plgd-dev/go-coap/v3/message/codes"
	"github.com/plgd-dev/go-coap/v3/message/pool"
	"github.com/plgd-dev/go-coap/v3/net/blockwise"
	"github.com/plgd-dev/go-coap/v3/net/responsewriter"
	"github.com/plgd-dev/go-coap/v3/udp/coder"
	"github.com/stretchr/testify/require"
)

func rememberQNotification(t *testing.T, cc *Conn, msg *pool.Message) func() {
	t.Helper()
	forget, err := cc.rememberQNotification(msg)
	require.NoError(t, err)
	return forget
}

// expireQNotifications makes every record of cc expired, without moving the
// time of the next periodic sweep.
func expireQNotifications(cc *Conn) {
	cc.qRoutesMu.Lock()
	defer cc.qRoutesMu.Unlock()
	past := time.Now().Add(-time.Second)
	for mid, record := range cc.qNotifications.byMID {
		record.expires = past
		cc.qNotifications.byMID[mid] = record
	}
	cc.qNotifications.earliest = past
}

func TestQBlockNotificationMIDBudget(t *testing.T) {
	before := qBlockRetainedNotificationMIDs.Load()
	tokensBefore := qBlockRetainedTokens.Load()
	cc := &Conn{
		session: qContextSession{ctx: context.Background()}, messagePool: pool.New(0, 0),
		qBlockwiseMode: blockwise.QBlockwiseOnly,
	}
	cc.blockWise = blockwise.New(cc, time.Second, func(error) {}, nil)
	msg := cc.AcquireMessage(context.Background())
	defer cc.ReleaseMessage(msg)
	msg.SetCode(codes.Content)
	msg.SetType(message.NonConfirmable)
	msg.SetMessageID(100)
	msg.SetToken([]byte("observe"))
	msg.SetObserve(10)
	msg.SetOptionUint32(message.QBlock2, 0)
	rememberQNotification(t, cc, msg)
	rememberQNotification(t, cc, msg)
	require.Equal(t, before+1, qBlockRetainedNotificationMIDs.Load(), "MID replacement cannot double-charge metadata")
	require.Equal(t, tokensBefore, qBlockRetainedTokens.Load(), "notification MIDs cannot consume exchange tokens")
	cc.forgetQNotificationToken(msg.Token())
	require.Equal(t, before, qBlockRetainedNotificationMIDs.Load())
	rememberQNotification(t, cc, msg)
	cc.closeQBlocks()
	cc.closeQBlocks()
	require.Equal(t, before, qBlockRetainedNotificationMIDs.Load())
}

func newQNotificationConn(t *testing.T) (*Conn, *recordingSession, *pool.Message) {
	t.Helper()
	session := newRecordingSession()
	cfg := DefaultConfig
	cfg.QBlockwiseMode = blockwise.QBlockwiseOnly
	cc := NewConnWithOpts(session, &cfg, WithBlockWise(func(cc *Conn) *blockwise.BlockWise[*Conn] {
		return blockwise.New(cc, time.Second, func(error) {}, nil)
	}))
	t.Cleanup(func() {
		require.NoError(t, session.Close())
		cc.closeQBlocks()
	})
	msg := cc.AcquireMessage(cc.Context())
	t.Cleanup(func() { cc.ReleaseMessage(msg) })
	msg.SetCode(codes.Content)
	msg.SetType(message.NonConfirmable)
	msg.SetToken([]byte("observe"))
	msg.SetObserve(10)
	msg.SetOptionUint32(message.QBlock2, 0)
	return cc, session, msg
}

func TestQBlockNotificationSentWithoutMIDBudget(t *testing.T) {
	t.Run("process", func(t *testing.T) {
		UseUpQNotificationBudget(t)
		cc, session, msg := newQNotificationConn(t)
		require.NoError(t, cc.WriteMessage(msg))
		require.Equal(t, 1, session.writtenCount())
		require.Zero(t, cc.qNotifications.len())

		exchange, err := cc.OpenQBlockExchange(context.Background(), []byte("request"))
		require.NoError(t, err)
		exchange.Close()
	})

	t.Run("connection", func(t *testing.T) {
		cc, _, msg := newQNotificationConn(t)
		for i := range qNotificationNonLimit + 1 {
			msg.SetMessageID(int32(i))
			rememberQNotification(t, cc, msg)
		}
		require.Equal(t, qNotificationNonLimit, cc.qNotifications.len())
	})
}

// TestQBlockConfirmableNotificationRecordedWithoutMIDBudget checks that a
// confirmable notification is recorded although the budget of
// non-confirmable ones is used up, so that a Reset to it removes the observer
// as RFC 7641 section 4.5 requires.
func TestQBlockConfirmableNotificationRecordedWithoutMIDBudget(t *testing.T) {
	UseUpQNotificationBudget(t)
	cc, _, msg := newQNotificationConn(t)
	msg.SetMessageID(6)
	rememberQNotification(t, cc, msg)
	require.Zero(t, cc.qNotifications.len(), "the process budget is used up")
	msg.SetType(message.Confirmable)
	msg.SetMessageID(7)
	rememberQNotification(t, cc, msg)
	require.Equal(t, 1, cc.qNotifications.len())

	reset := cc.AcquireMessage(context.Background())
	defer cc.ReleaseMessage(reset)
	reset.SetType(message.Reset)
	reset.SetCode(codes.Empty)
	reset.SetMessageID(7)
	cc.handleQNotificationAcknowledgement(reset)
	require.Zero(t, cc.qNotifications.len())
}

func TestQBlockConfirmableNotificationLimit(t *testing.T) {
	cc, session, msg := newQNotificationConn(t)
	msg.SetType(message.Confirmable)
	for i := range qNotificationConLimit {
		msg.SetMessageID(int32(i))
		rememberQNotification(t, cc, msg)
	}
	msg.SetMessageID(qNotificationConLimit)
	_, err := cc.rememberQNotification(msg)
	require.ErrorIs(t, err, blockwise.ErrQBlockTooLarge)
	require.ErrorIs(t, cc.writeMessageAsync(msg), blockwise.ErrQBlockTooLarge,
		"a confirmable notification whose Reset cannot be matched is not sent")
	require.Zero(t, session.writtenCount())
}

func TestQBlockNotificationMIDsExpire(t *testing.T) {
	before := qBlockRetainedNotificationMIDs.Load()
	cc, _, msg := newQNotificationConn(t)
	rememberQNotification(t, cc, msg)
	require.Equal(t, before+1, qBlockRetainedNotificationMIDs.Load())

	expireQNotifications(cc)
	cc.CheckExpirations(time.Now())
	require.Zero(t, cc.qNotifications.len())
	require.Equal(t, before, qBlockRetainedNotificationMIDs.Load())
}

// TestQBlockNotificationRecordedOnceFullRecordsExpire checks that expired
// records give their room to a new one at once, although the periodic sweep
// is not due, and that records which are all live are not scanned for every
// notification.
func TestQBlockNotificationRecordedOnceFullRecordsExpire(t *testing.T) {
	cc, _, msg := newQNotificationConn(t)
	for i := range qNotificationNonLimit {
		msg.SetMessageID(int32(i))
		msg.SetToken([]byte(fmt.Sprintf("t%d", i)))
		rememberQNotification(t, cc, msg)
	}
	nextSweep := cc.qNotifications.nextSweep
	require.True(t, nextSweep.After(time.Now()), "the periodic sweep is not due")

	msg.SetMessageID(qNotificationNonLimit)
	msg.SetToken([]byte("new"))
	rememberQNotification(t, cc, msg)
	require.Equal(t, qNotificationNonLimit, cc.qNotifications.len())
	require.NotContains(t, cc.qNotifications.byMID, int32(qNotificationNonLimit))
	require.Equal(t, nextSweep, cc.qNotifications.nextSweep, "live records are not scanned")

	expireQNotifications(cc)
	rememberQNotification(t, cc, msg)
	require.Equal(t, 1, cc.qNotifications.len())
	require.Contains(t, cc.qNotifications.byMID, int32(qNotificationNonLimit))
}

// TestQBlockNotificationSupersededBodiesDropped checks that the records of the
// non-confirmable payloads of a body are dropped when a body with another
// Observe value is sent on the token (RFC 9177 section 4.5), so that the
// latest body is recorded even at the limit.
func TestQBlockNotificationSupersededBodiesDropped(t *testing.T) {
	t.Run("records", func(t *testing.T) {
		cc, _, msg := newQNotificationConn(t)
		other := cc.AcquireMessage(context.Background())
		defer cc.ReleaseMessage(other)
		require.NoError(t, msg.Clone(other))
		other.SetToken([]byte("other"))
		other.SetMessageID(100)
		rememberQNotification(t, cc, other)
		for mid := range int32(3) {
			msg.SetMessageID(mid)
			rememberQNotification(t, cc, msg)
		}
		msg.SetType(message.Confirmable)
		msg.SetMessageID(3)
		rememberQNotification(t, cc, msg)

		msg.SetType(message.NonConfirmable)
		msg.SetObserve(11)
		msg.SetMessageID(4)
		rememberQNotification(t, cc, msg)
		require.Len(t, cc.qNotifications.byMID, 3)
		require.Contains(t, cc.qNotifications.byMID, int32(3), "a confirmable payload is kept until its exchange ends")
		require.Contains(t, cc.qNotifications.byMID, int32(4))
		require.Contains(t, cc.qNotifications.byMID, int32(100), "another token is not affected")
	})

	t.Run("limit", func(t *testing.T) {
		cc, _, msg := newQNotificationConn(t)
		for i := range qNotificationNonLimit {
			msg.SetMessageID(int32(i))
			rememberQNotification(t, cc, msg)
		}
		msg.SetObserve(11)
		msg.SetMessageID(qNotificationNonLimit)
		rememberQNotification(t, cc, msg)
		require.Equal(t, 1, cc.qNotifications.len())
		require.Contains(t, cc.qNotifications.byMID, int32(qNotificationNonLimit))
	})
}

// TestQBlockNotificationForgottenWhenNotSent checks that the record of a
// notification that is not sent is removed at once.
func TestQBlockNotificationForgottenWhenNotSent(t *testing.T) {
	errWrite := errors.New("write failed")
	for _, tc := range []struct {
		name  string
		typ   message.Type
		write func(*Conn, *pool.Message) error
	}{
		{name: "non-confirmable", typ: message.NonConfirmable, write: (*Conn).writeMessage},
		{name: "confirmable", typ: message.Confirmable, write: (*Conn).writeMessage},
		{name: "confirmable async", typ: message.Confirmable, write: (*Conn).writeMessageAsync},
	} {
		t.Run(tc.name, func(t *testing.T) {
			before := qBlockRetainedNotificationMIDs.Load()
			cc, session, msg := newQNotificationConn(t)
			msg.SetType(tc.typ)
			session.setWriteError(errWrite)
			require.ErrorIs(t, tc.write(cc, msg), errWrite)
			require.Zero(t, cc.qNotifications.len())
			require.Equal(t, before, qBlockRetainedNotificationMIDs.Load())
		})
	}
}

// TestQBlockConfirmableNotificationForgottenAfterExchange checks that the
// record of a confirmable notification is kept while its exchange runs and is
// removed when it is acknowledged.
func TestQBlockConfirmableNotificationForgottenAfterExchange(t *testing.T) {
	cc, _, msg := newQNotificationConn(t)
	msg.SetType(message.Confirmable)
	msg.SetMessageID(9)
	require.NoError(t, cc.writeMessageAsync(msg))
	require.Equal(t, 1, cc.qNotifications.len())

	ack := cc.AcquireMessage(context.Background())
	defer cc.ReleaseMessage(ack)
	ack.SetType(message.Acknowledgement)
	ack.SetCode(codes.Empty)
	ack.SetMessageID(9)
	wire, err := ack.MarshalWithEncoder(coder.DefaultCoder)
	require.NoError(t, err)
	require.NoError(t, cc.Process(nil, wire))
	require.Zero(t, cc.qNotifications.len())
}

// TestQBlockConfirmableNotificationRecordDoesNotExpire checks that the record
// of a confirmable notification outlives EXCHANGE_LIFETIME, as its
// retransmissions may when they are configured longer, and that a Reset to it
// then still removes the observer (RFC 7641 section 4.5).
func TestQBlockConfirmableNotificationRecordDoesNotExpire(t *testing.T) {
	cc, _, msg := newQNotificationConn(t)
	msg.SetMessageID(1)
	rememberQNotification(t, cc, msg)
	msg.SetType(message.Confirmable)
	msg.SetMessageID(2)
	rememberQNotification(t, cc, msg)

	cc.qRoutesMu.Lock()
	cc.qNotifications.sweep(time.Now().Add(10*ExchangeLifetime), true)
	cc.qRoutesMu.Unlock()
	require.Equal(t, 1, cc.qNotifications.len())
	require.Contains(t, cc.qNotifications.byMID, int32(2))

	msg.SetType(message.NonConfirmable)
	msg.SetMessageID(3)
	rememberQNotification(t, cc, msg)
	reset := cc.AcquireMessage(context.Background())
	defer cc.ReleaseMessage(reset)
	reset.SetType(message.Reset)
	reset.SetCode(codes.Empty)
	reset.SetMessageID(2)
	cc.handleQNotificationAcknowledgement(reset)
	require.Zero(t, cc.qNotifications.len(), "the Reset cancels the observation and forgets its token")
}

// TestQBlockNotificationLateOlderBody checks that a payload of an older body
// sent after a newer body, with Observe values compared as in RFC 7641
// section 3.4, neither drops the records of the newer body nor makes it look
// superseded.
func TestQBlockNotificationLateOlderBody(t *testing.T) {
	for _, tc := range []struct {
		name         string
		older, newer uint32
	}{
		{name: "plain", older: 10, newer: 11},
		{name: "wrapped", older: 1<<24 - 1, newer: 0},
		{name: "bits above 24 ignored", older: 10, newer: 1<<24 | 11},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cc, _, msg := newQNotificationConn(t)
			msg.SetObserve(tc.older)
			msg.SetMessageID(1)
			rememberQNotification(t, cc, msg)
			msg.SetObserve(tc.newer)
			msg.SetMessageID(2)
			rememberQNotification(t, cc, msg)
			require.Equal(t, []int32{2}, slices.Collect(maps.Keys(cc.qNotifications.byMID)))

			msg.SetObserve(tc.older)
			msg.SetMessageID(3)
			rememberQNotification(t, cc, msg)
			require.Contains(t, cc.qNotifications.byMID, int32(2), "a late older payload does not drop the newer body")
			require.Contains(t, cc.qNotifications.byMID, int32(3))

			msg.SetObserve(tc.newer)
			msg.SetMessageID(4)
			rememberQNotification(t, cc, msg)
			require.Len(t, cc.qNotifications.byMID, 3, "the newer body is still the latest one")
		})
	}
}

// TestQBlockNotificationForgetAfterMIDReuse checks that forgetting the record
// of a notification whose message ID has since been reused keeps the record
// of the later notification.
func TestQBlockNotificationForgetAfterMIDReuse(t *testing.T) {
	cc, _, msg := newQNotificationConn(t)
	msg.SetMessageID(5)
	forgetFirst := rememberQNotification(t, cc, msg)
	msg.SetToken([]byte("later"))
	rememberQNotification(t, cc, msg)
	forgetFirst()
	require.Equal(t, 1, cc.qNotifications.len())
	require.Equal(t, message.Token("later"), cc.qNotifications.byMID[5].token)
}

// TestQBlockConfirmableNotificationsOutsideProcessBudget checks that the
// records of confirmable notifications are not charged to the process budget
// of non-confirmable ones: many live confirmable exchanges on one connection
// leave room for a non-confirmable notification on another.
func TestQBlockConfirmableNotificationsOutsideProcessBudget(t *testing.T) {
	before := qBlockRetainedNotificationMIDs.Load()
	free := qBlockMetadataLimit - before - 1
	qBlockRetainedNotificationMIDs.Add(free)
	t.Cleanup(func() { qBlockRetainedNotificationMIDs.Add(-free) })

	busy, _, con := newQNotificationConn(t)
	con.SetType(message.Confirmable)
	for i := range qNotificationConLimit {
		con.SetMessageID(int32(i))
		rememberQNotification(t, busy, con)
	}
	require.Equal(t, qNotificationConLimit, busy.qNotifications.len())
	require.Equal(t, before+free, qBlockRetainedNotificationMIDs.Load())

	other, _, non := newQNotificationConn(t)
	non.SetMessageID(1)
	rememberQNotification(t, other, non)
	require.Equal(t, 1, other.qNotifications.len())

	busy.closeQBlocks()
	other.closeQBlocks()
	require.Equal(t, before+free, qBlockRetainedNotificationMIDs.Load())
}

// TestWriteMessageAsyncCleanupNonConfirmable checks that the cleanup of a
// non-confirmable message runs once it is sent: there is no exchange that
// would run it later (RFC 7252 section 4.3).
func TestWriteMessageAsyncCleanupNonConfirmable(t *testing.T) {
	cc, session, msg := newQNotificationConn(t)
	msg.SetCode(codes.GET)
	msg.Remove(message.Observe)
	msg.Remove(message.QBlock2)
	cleaned := 0
	require.NoError(t, cc.writeMessageAsyncWithCleanup(msg, func() { cleaned++ }))
	require.Equal(t, 1, session.writtenCount())
	require.Equal(t, 1, cleaned)

	msg.SetType(message.Confirmable)
	msg.SetMessageID(7)
	require.NoError(t, cc.writeMessageAsyncWithCleanup(msg, func() { cleaned++ }))
	require.Equal(t, 1, cleaned, "the cleanup of a confirmable message runs when its exchange ends")
	ack := cc.AcquireMessage(context.Background())
	defer cc.ReleaseMessage(ack)
	ack.SetType(message.Acknowledgement)
	ack.SetCode(codes.Empty)
	ack.SetMessageID(7)
	wire, err := ack.MarshalWithEncoder(coder.DefaultCoder)
	require.NoError(t, err)
	require.NoError(t, cc.Process(nil, wire))
	require.Equal(t, 2, cleaned, "the acknowledgement ends the exchange, which runs the cleanup once")
	require.NoError(t, cc.Process(nil, wire))
	require.Equal(t, 2, cleaned, "a duplicate acknowledgement does not run it again")

	// A non-confirmable message whose write fails is cleaned up too, once.
	session.setWriteError(errors.New("write failed"))
	msg.SetType(message.NonConfirmable)
	msg.SetMessageID(8)
	require.Error(t, cc.writeMessageAsyncWithCleanup(msg, func() { cleaned++ }))
	require.Equal(t, 3, cleaned)
}

// TestWriteMessageAsyncCleanupOnPanic checks that a write that panics leaves
// no exchange registered, releases its outstanding interaction and runs the
// cleanup exactly once, for a confirmable and a non-confirmable message.
func TestWriteMessageAsyncCleanupOnPanic(t *testing.T) {
	for _, typ := range []message.Type{message.Confirmable, message.NonConfirmable} {
		t.Run(typ.String(), func(t *testing.T) {
			cc, session, msg := newQNotificationConn(t)
			msg.SetCode(codes.GET)
			msg.Remove(message.Observe)
			msg.Remove(message.QBlock2)
			msg.SetType(typ)
			msg.SetMessageID(9)
			session.setWriteError(errors.New("write failed"))
			session.writeErrorHook = func() { panic("write panicked") }
			cleaned := 0
			require.PanicsWithValue(t, "write panicked", func() {
				_ = cc.writeMessageAsyncWithCleanup(msg, func() { cleaned++ })
			})
			require.Equal(t, 1, cleaned)
			_, registered := cc.midHandlerContainer.Load(9)
			require.False(t, registered, "the exchange of a write that panicked is closed")
			// The NSTART slot (RFC 7252 section 4.7) that the confirmable
			// message took is released, so that another one can be sent.
			ctx, cancel := context.WithTimeout(context.Background(), time.Second)
			defer cancel()
			require.NoError(t, cc.acquireOutstandingInteraction(ctx), "the outstanding interaction is released")
			cc.releaseOutstandingInteraction()
		})
	}
}

// sameQObservation reports whether a and b identify the same registration.
// require.Equal would compare the registrations they point to deeply, and two
// registrations of the same request are deeply equal.
func sameQObservation(a, b blockwise.QBlockObservation) bool {
	return a == b
}

// qNotificationRecordOf returns the record of the newest notification payload
// with token and observe written to session, and its message ID.
func qNotificationRecordOf(t *testing.T, cc *Conn, session *recordingSession, observe uint32) (int32, qNotificationRecord) {
	t.Helper()
	for i := session.writtenCount() - 1; i >= 0; i-- {
		written := session.writtenAt(i)
		if value, err := written.Observe(); err != nil || value != observe || !written.HasOption(message.QBlock2) {
			continue
		}
		cc.qRoutesMu.Lock()
		record, ok := cc.qNotifications.byMID[written.MessageID()]
		cc.qRoutesMu.Unlock()
		require.True(t, ok, "the notification payload must be recorded")
		return written.MessageID(), record
	}
	require.FailNow(t, "no notification payload written", "observe %d", observe)
	return 0, qNotificationRecord{}
}

// qRegistrationHarness drives the Q-Block observations of a connection with
// the token "observe".
type qRegistrationHarness struct {
	cc       *Conn
	session  *recordingSession
	register func(mid int32)
	notify   func(observe uint32) error
	reset    func(mid int32)
}

func newQRegistrationHarness(t *testing.T) qRegistrationHarness {
	t.Helper()
	cc, session, _ := newQNotificationConn(t)
	token := message.Token("observe")
	register := func(mid int32) {
		t.Helper()
		request := cc.AcquireMessage(cc.Context())
		defer cc.ReleaseMessage(request)
		request.SetCode(codes.GET)
		request.SetType(message.NonConfirmable)
		request.SetMessageID(mid)
		request.SetToken(token)
		request.SetObserve(0)
		require.NoError(t, request.SetPath("/observe"))
		value, err := blockwise.EncodeQBlockOption(blockwise.SZX16, 0, true)
		require.NoError(t, err)
		request.SetOptionUint32(message.QBlock2, value)
		cc.forgetQNotificationsOnObserveRequest(request)
		w := responsewriter.New(cc.AcquireMessage(cc.Context()), cc)
		defer cc.ReleaseMessage(w.Message())
		cc.blockWise.Handle(w, request, blockwise.SZX16, session.MaxMessageSize(), cc.RemoteAddr(),
			func(w *responsewriter.ResponseWriter[*Conn], _ *pool.Message) {
				require.NoError(t, w.SetResponse(codes.Content, message.TextPlain, bytes.NewReader([]byte("initial"))))
				w.Message().SetObserve(10)
			})
		require.Equal(t, codes.Content, w.Message().Code())
	}
	notify := func(observe uint32) error {
		notification := cc.AcquireMessage(cc.Context())
		defer cc.ReleaseMessage(notification)
		notification.SetCode(codes.Content)
		notification.SetType(message.NonConfirmable)
		notification.SetToken(token)
		notification.SetObserve(observe)
		notification.SetBody(bytes.NewReader([]byte("notification")))
		return cc.WriteMessage(notification)
	}
	reset := func(mid int32) {
		msg := cc.AcquireMessage(cc.Context())
		defer cc.ReleaseMessage(msg)
		msg.SetCode(codes.Empty)
		msg.SetType(message.Reset)
		msg.SetMessageID(mid)
		cc.handleQNotificationAcknowledgement(msg)
	}

	return qRegistrationHarness{cc: cc, session: session, register: register, notify: notify, reset: reset}
}

// TestQBlockLateRecordOfReplacedRegistration checks that the record of a
// notification payload of a registration, made after a newer registration
// with the same token arrived, as by a payload job that was already running,
// cannot end the newer registration with a Reset, while a Reset to a
// notification of the newer registration still ends it (RFC 7641 sections
// 3.6, 4.1 and 4.5).
func TestQBlockLateRecordOfReplacedRegistration(t *testing.T) {
	h := newQRegistrationHarness(t)
	cc, session, register, notify, reset := h.cc, h.session, h.register, h.notify, h.reset
	register(1)
	require.NoError(t, notify(11))
	_, old := qNotificationRecordOf(t, cc, session, 11)
	require.False(t, old.observation.IsZero(), "a payload sent by the engine knows its registration")
	// A payload of the registration built by the engine, as by a payload job
	// that was already running; its context carries the registration.
	late := cc.AcquireMessage(cc.Context())
	defer cc.ReleaseMessage(late)
	written := session.lastWritten()
	require.NoError(t, written.Clone(late))
	late.SetContext(written.Context())
	require.True(t, sameQObservation(old.observation, blockwise.QBlockObservationOf(late.Context())))

	register(2)
	// The payload of the replaced registration is written, and recorded, late.
	require.NoError(t, cc.SendQBlock(late))
	lateMID, lateRecord := qNotificationRecordOf(t, cc, session, 11)
	require.True(t, sameQObservation(old.observation, lateRecord.observation), "the identity is carried to the record")

	reset(lateMID)
	require.NoError(t, notify(12), "a Reset to a notification of a replaced registration must not end the newer one")
	mid, current := qNotificationRecordOf(t, cc, session, 12)
	require.False(t, current.observation.IsZero())
	require.False(t, sameQObservation(old.observation, current.observation), "the newer registration has its own identity")

	reset(mid)
	require.ErrorIs(t, notify(13), blockwise.ErrQBlockObservationCanceled,
		"a Reset to a notification of the registration ends it")
}

// TestQBlockResetKeepsRecordsOfNewerRegistration checks that a Reset that
// cancels a registration forgets only the records of its notifications: a
// newer registration with the same token (RFC 7641 section 4.1) whose
// notification is recorded between the cancellation and the cleanup keeps
// its record, so that a Reset to that notification still ends it (RFC 7641
// section 4.5). The steps of handleQNotificationAcknowledgement are taken
// one by one, with the newer registration in between.
func TestQBlockResetKeepsRecordsOfNewerRegistration(t *testing.T) {
	h := newQRegistrationHarness(t)
	cc := h.cc
	h.register(1)
	require.NoError(t, h.notify(11))
	oldMID, _ := qNotificationRecordOf(t, cc, h.session, 11)

	cc.qRoutesMu.Lock()
	record, ok := cc.qNotifications.remove(oldMID)
	cc.qRoutesMu.Unlock()
	require.True(t, ok)
	require.True(t, cc.cancelQNotificationObservation(record))

	h.register(2)
	require.NoError(t, h.notify(12))
	newMID, current := qNotificationRecordOf(t, cc, h.session, 12)
	require.False(t, sameQObservation(record.observation, current.observation))

	cc.forgetQNotificationsOf(record)
	cc.qRoutesMu.Lock()
	_, kept := cc.qNotifications.byMID[newMID]
	cc.qRoutesMu.Unlock()
	require.True(t, kept, "the record of the newer registration is kept")

	h.reset(newMID)
	require.ErrorIs(t, h.notify(13), blockwise.ErrQBlockObservationCanceled,
		"a Reset to a notification of the newer registration ends it")
}

// The records that were removed give back their memory while others stay.
func TestQNotificationRecordsGiveBackMemory(t *testing.T) {
	before := testutil.LiveHeap()
	cc, _, msg := newQNotificationConn(t)
	msg.SetType(message.Confirmable)
	for i := range qNotificationConLimit {
		msg.SetToken([]byte{byte(i), byte(i >> 8), 1})
		msg.SetMessageID(int32(i))
		rememberQNotification(t, cc, msg)
	}
	require.Equal(t, qNotificationConLimit, cc.qNotifications.len())
	for i := 1; i < qNotificationConLimit; i++ {
		_, ok := cc.qNotifications.remove(int32(i))
		require.True(t, ok)
	}
	require.Less(t, testutil.LiveHeap()-before, int64(128<<10))
	require.Equal(t, 1, cc.qNotifications.len())
}
