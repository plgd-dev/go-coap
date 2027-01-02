package client

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/plgd-dev/go-coap/v3/message"
	"github.com/plgd-dev/go-coap/v3/message/codes"
	"github.com/plgd-dev/go-coap/v3/message/pool"
	coapNet "github.com/plgd-dev/go-coap/v3/net"
	"github.com/plgd-dev/go-coap/v3/net/blockwise"
	"github.com/plgd-dev/go-coap/v3/net/blockwise/qblock"
	netclient "github.com/plgd-dev/go-coap/v3/net/client"
	"github.com/plgd-dev/go-coap/v3/net/observation"
	"github.com/plgd-dev/go-coap/v3/net/oscore"
	"github.com/plgd-dev/go-coap/v3/net/responsewriter"
	"github.com/plgd-dev/go-coap/v3/udp/coder"
	"github.com/stretchr/testify/require"
)

type qContextSession struct {
	Session
	ctx context.Context
}

func (s qContextSession) Context() context.Context { return s.ctx }
func (s qContextSession) MaxMessageSize() uint32   { return 65536 }

func qControlMessage() *pool.Message {
	msg := pool.NewMessage(context.Background())
	msg.SetCode(codes.GET)
	msg.SetType(message.NonConfirmable)
	msg.SetMessageID(1)
	msg.SetToken([]byte("transfer"))
	msg.SetOptionUint32(message.QBlock2, 0)
	return msg
}

func TestQBlockProbingRateAndPeerProgress(t *testing.T) {
	cc := &Conn{session: qContextSession{ctx: context.Background()}}
	msg := qControlMessage()
	require.NoError(t, cc.qBlockProbeRate(msg))
	require.Greater(t, time.Until(cc.qControlNotBefore), time.Second)
	canceled, cancel := context.WithCancel(context.Background())
	cancel()
	msg.SetContext(canceled)
	require.ErrorIs(t, cc.qBlockProbeRate(msg), context.Canceled)
	cc.qBlockPeerProgress()
	msg.SetContext(context.Background())
	require.NoError(t, cc.qBlockProbeRate(msg), "a response removes the unresponsive-peer gate")

	msg.SetCode(codes.PUT)
	msg.Remove(message.QBlock2)
	msg.SetToken([]byte("body-a"))
	bodyA, err := cc.OpenQBlockExchange(context.Background(), msg.Token())
	require.NoError(t, err)
	defer bodyA.Close()
	msg.SetOptionUint32(message.QBlock1, 8)
	msg.SetOptionUint32(message.Size1, 1024)
	require.NoError(t, msg.SetRequestTag([]byte("body-a")))
	require.NoError(t, cc.qBlockProbeRate(msg))
	require.Greater(t, time.Until(cc.qBodyNotBefore), 246*time.Second)
	require.Less(t, time.Until(cc.qBodyNotBefore), 248*time.Second)
	require.NoError(t, cc.qBlockProbeRate(msg), "a retransmitted NUM0 is not a new body")
	msg.SetOptionUint32(message.QBlock1, 24)
	require.NoError(t, cc.qBlockProbeRate(msg), "individual blocks are not charged as new bodies")
	msg.SetOptionUint32(message.QBlock1, 8)
	require.NoError(t, msg.SetRequestTag([]byte("body-b")))
	msg.SetToken([]byte("body-b"))
	msg.SetContext(canceled)
	require.ErrorIs(t, cc.qBlockProbeRate(msg), context.Canceled)
}

// A response may be handled at the same clock reading as the request it
// answers was charged: the clock of some systems advances in steps longer than
// a round trip. It still removes the unresponsive-peer gate, or a request for
// the missing payloads is held for one second per byte of it. The clock of a
// synctest bubble stands still while the test runs.
func TestQBlockPeerProgressAtTheTimeOfTheCharge(t *testing.T) {
	control := qControlMessage()
	body := qControlMessage()
	body.SetCode(codes.PUT)
	body.Remove(message.QBlock2)
	body.SetOptionUint32(message.QBlock1, 8)
	body.SetOptionUint32(message.Size1, 1024)
	require.NoError(t, body.SetRequestTag([]byte("body")))
	for _, tt := range []struct {
		name string
		msg  *pool.Message
	}{
		{"control", control},
		{"body", body},
	} {
		t.Run(tt.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				cc := &Conn{session: qContextSession{ctx: context.Background()}}
				start := time.Now()
				require.NoError(t, cc.qBlockProbeRate(tt.msg))
				cc.qBlockPeerProgress()
				require.NoError(t, cc.qBlockProbeRate(tt.msg))
				require.Zero(t, time.Since(start), "the peer responded, so the next message is not held")

				require.NoError(t, cc.qBlockProbeRate(tt.msg))
				require.Greater(t, time.Since(start), time.Second, "without a response since, the message is held")
			})
		})
	}
}

func TestQBlockFetchBodyPayloadIsNotChargedAsControl(t *testing.T) {
	msg := pool.NewMessage(context.Background())
	msg.SetCode(codes.FETCH)
	msg.SetType(message.NonConfirmable)
	msg.SetMessageID(123)
	msg.SetOptionUint32(message.QBlock2, 0)
	control, _, charge, err := qBlockRateIdentity(msg)
	require.NoError(t, err)
	require.True(t, control)
	require.True(t, charge)

	// RFC 9177 Figure 15: a request for missing blocks has a Request-Tag and
	// several Q-Block2 options, but no Q-Block1.
	require.NoError(t, msg.SetRequestTag([]byte("fetch")))
	msg.AddOptionUint32(message.QBlock2, 16)
	control, _, charge, err = qBlockRateIdentity(msg)
	require.NoError(t, err)
	require.True(t, control)
	require.True(t, charge)
	msg.Remove(message.QBlock2)
	msg.SetOptionUint32(message.QBlock2, 0)

	msg.SetOptionUint32(message.QBlock1, 8)
	control, _, charge, err = qBlockRateIdentity(msg)
	require.NoError(t, err)
	require.True(t, control, "Q-Block1 without a payload is not a body payload")
	require.True(t, charge)

	msg.SetBody(bytes.NewReader([]byte("fetch body")))
	control, _, charge, err = qBlockRateIdentity(msg)
	require.NoError(t, err)
	require.False(t, control)
	require.True(t, charge, "NUM 0 of a FETCH body is charged once")
	msg.SetOptionUint32(message.QBlock1, 24)
	control, _, charge, err = qBlockRateIdentity(msg)
	require.NoError(t, err)
	require.False(t, control)
	require.False(t, charge, "later FETCH payload blocks are not charged")
}

const (
	overflowReport   = "4.08"
	overflowNewest   = "observe=2"
	overflowNotFound = "4.04"
	overflowPayload  = "payload=1"
	overflowObserve5 = "observe=5"
	overflowObserve6 = "observe=6"
	overflowBody0    = "observe=7/payload=0"
	overflowBody1    = "observe=7/payload=1"
	overflowBody2    = "observe=7/payload=2"
	overflowRecovery = "payload=5"
	overflowObserve1 = "observe=1"
	overflowChanged  = "2.04"
)

func newOverflowRoute(capacity int) (*qBlockRoute, *int) {
	var reported int
	cc := &Conn{
		session:     qContextSession{ctx: context.Background()},
		errors:      func(error) { reported++ },
		messagePool: pool.New(0, 0),
	}
	return &qBlockRoute{cc: cc, messageLimit: int64(capacity), messageReady: make(chan struct{}, 1)}, &reported
}

// reportOverflow reports err as routeQBlockResponse does.
func reportOverflow(route *qBlockRoute, err error) {
	route.cc.reportQBlockRouteError(err)
}

func overflowNotification(observe uint32) *pool.Message {
	msg := pool.NewMessage(context.Background())
	msg.SetCode(codes.Content)
	msg.SetObserve(observe)
	return msg
}

func overflowLabel(msg *pool.Message) string {
	if observe, err := msg.Observe(); err == nil {
		if value, err := msg.GetOptionUint32(message.QBlock2); err == nil {
			return fmt.Sprintf("observe=%d/payload=%d", observe, value>>4)
		}
		return fmt.Sprintf("observe=%d", observe)
	}
	if value, err := msg.GetOptionUint32(message.QBlock2); err == nil {
		return fmt.Sprintf("payload=%d", value>>4)
	}
	return fmt.Sprintf("%d.%02d", msg.Code()>>5, msg.Code()&0x1f)
}

func TestQBlockRouteOverflowOrdersNotificationsAfterObserveTimeout(t *testing.T) {
	// RFC 7641 §3.4: a notification received more than 128 seconds after
	// another is fresher, whatever its Observe value.
	route, reported := newOverflowRoute(2)
	received := time.Now()
	reportOverflow(route, route.enqueueReceivedLocked(overflowNotification(5), received))
	received = received.Add(observation.ObservationSequenceTimeout + time.Second)
	reportOverflow(route, route.enqueueReceivedLocked(overflowNotification(3), received))
	payload := pool.NewMessage(context.Background())
	payload.SetCode(codes.Content)
	payload.SetOptionUint32(message.QBlock2, 1<<4|1<<3|6)
	reportOverflow(route, route.enqueueReceivedLocked(payload, received.Add(time.Second)))
	require.Equal(t, 1, *reported)
	var got []string
	for msg := route.nextMessage(); msg != nil; msg = route.nextMessage() {
		got = append(got, overflowLabel(msg))
		route.cc.ReleaseMessage(msg)
	}
	require.Equal(t, []string{"observe=3", overflowPayload}, got)
}

func overflowUnprotectedError(observe bool) *pool.Message {
	msg := pool.NewMessage(oscore.ContextWithUnprotectedProcessingError(context.Background()))
	msg.SetCode(codes.Unauthorized)
	if observe {
		msg.SetObserve(5 + 1<<22)
	}
	return msg
}

// An unprotected OSCORE error is given up before any other response: its
// forged Observe does not make it the freshest notification, and a flood of
// them does not push out payloads or notifications.
func TestQBlockRouteOverflowGivesUpUnprotectedErrorsFirst(t *testing.T) {
	t.Run("forged Observe", func(t *testing.T) {
		route, reported := newOverflowRoute(2)
		reportOverflow(route, route.enqueueLocked(overflowNotification(5)))
		reportOverflow(route, route.enqueueLocked(overflowUnprotectedError(true)))
		reportOverflow(route, route.enqueueLocked(overflowNotification(6)))
		require.Zero(t, *reported, "giving up an unprotected error is not reported")
		var got []string
		for msg := route.nextMessage(); msg != nil; msg = route.nextMessage() {
			got = append(got, overflowLabel(msg))
			route.cc.ReleaseMessage(msg)
		}
		require.Equal(t, []string{overflowObserve5, overflowObserve6}, got)
	})
	t.Run("flood without Observe", func(t *testing.T) {
		route, reported := newOverflowRoute(2)
		payload := pool.NewMessage(context.Background())
		payload.SetCode(codes.Content)
		payload.SetOptionUint32(message.QBlock2, 1<<4|1<<3|6)
		reportOverflow(route, route.enqueueLocked(overflowNotification(5)))
		reportOverflow(route, route.enqueueLocked(payload))
		for range 8 {
			reportOverflow(route, route.enqueueLocked(overflowUnprotectedError(false)))
		}
		require.Zero(t, *reported, "giving up an unprotected error is not reported")
		var got []string
		for msg := route.nextMessage(); msg != nil; msg = route.nextMessage() {
			got = append(got, overflowLabel(msg))
			route.cc.ReleaseMessage(msg)
		}
		require.Equal(t, []string{overflowObserve5, overflowPayload}, got)
	})
}

func TestQBlockRouteOverflowGivesUpTheLeastNeededResponse(t *testing.T) {
	payload := func(num uint32) *pool.Message {
		msg := pool.NewMessage(context.Background())
		msg.SetCode(codes.Content)
		msg.SetOptionUint32(message.QBlock2, num<<4|1<<3|6)
		return msg
	}
	control := func(code codes.Code) *pool.Message {
		msg := pool.NewMessage(context.Background())
		msg.SetCode(code)
		return msg
	}
	deregistered := func(observe uint32) *pool.Message {
		msg := overflowNotification(observe)
		msg.SetMatchedByMessageID(true)
		return msg
	}
	// refreshed is the piggybacked response to a refresh of the registration.
	refreshed := func(observe uint32) *pool.Message {
		msg := deregistered(observe)
		msg.SetAnswersRegistration(true)
		return msg
	}
	deregisteredPayload := func(num uint32) *pool.Message {
		msg := payload(num)
		msg.SetMatchedByMessageID(true)
		return msg
	}
	// protected marks msg as an OSCORE message, as enqueueCopy does.
	protected := func(msg *pool.Message) *pool.Message {
		msg.SetContext(context.WithValue(msg.Context(), oscoreResponseAlreadyProcessedContextKey{}, &Conn{}))
		return msg
	}
	authenticated := func(observe uint32, sequence uint64) *pool.Message {
		msg := protected(overflowNotification(observe))
		observation.SetAuthenticatedSequenceNumber(msg, sequence)
		return msg
	}
	// bodyPayload is payload num of a Q-Block2 notification body; every
	// payload of a body carries the same Observe value (RFC 9177 §4.5).
	bodyPayload := func(etag string, num uint32) *pool.Message {
		msg := overflowNotification(7)
		msg.SetOptionUint32(message.QBlock2, num<<4|1<<3|6)
		msg.SetOptionUint32(message.Size2, 4096)
		msg.SetOptionBytes(message.ETag, []byte(etag))
		return msg
	}
	// oscoreBodyPayload is that payload as an OSCORE message, with its own
	// Partial IV sequence when hasPartialIV.
	oscoreBodyPayload := func(etag string, num uint32, hasPartialIV bool, sequence uint64) *pool.Message {
		msg := protected(bodyPayload(etag, num))
		if hasPartialIV {
			observation.SetAuthenticatedSequenceNumber(msg, sequence)
		}
		return msg
	}
	withOption := func(msg *pool.Message, id message.OptionID, value uint32) *pool.Message {
		msg.SetOptionUint32(id, value)
		return msg
	}
	withSequence := func(msg *pool.Message, sequence uint64) *pool.Message {
		observation.SetAuthenticatedSequenceNumber(msg, sequence)
		return msg
	}
	withCode := func(msg *pool.Message, code codes.Code) *pool.Message {
		msg.SetCode(code)
		return msg
	}
	withETag := func(msg *pool.Message, etag string) *pool.Message {
		msg.SetOptionBytes(message.ETag, []byte(etag))
		return msg
	}
	freshestBody := []string{overflowBody0, overflowBody1, overflowBody2}
	withObserve := func(msg *pool.Message, observe uint32) *pool.Message {
		msg.SetObserve(observe)
		return msg
	}
	// refused is the piggybacked response of a server that refused a refresh
	// or, on the route of the registration, the registration.
	refused := func() *pool.Message {
		msg := control(codes.NotFound)
		msg.SetMatchedByMessageID(true)
		msg.SetAnswersRegistration(true)
		return msg
	}
	tests := []struct {
		name     string
		capacity int
		// deregisters is set for the route of a deregistration.
		deregisters bool
		queued      []*pool.Message
		incoming    *pool.Message
		// gap is how much later than the queued responses the incoming one
		// is received.
		gap  time.Duration
		want []string
	}{
		{
			name: "response to a refresh gives way to the response to a deregistration", capacity: 1,
			queued:   []*pool.Message{refreshed(5)},
			incoming: deregistered(6),
			want:     []string{overflowObserve6},
		},
		{
			name: "refusal of a refresh gives way to the response to a deregistration", capacity: 2, deregisters: true,
			queued:   []*pool.Message{control(codes.RequestEntityIncomplete), refused()},
			incoming: control(codes.Changed),
			want:     []string{overflowReport, overflowChanged},
		},
		{
			name: "refusal of a refresh gives way to a payload of the response to a deregistration", capacity: 1, deregisters: true,
			queued:   []*pool.Message{refused()},
			incoming: payload(1),
			want:     []string{overflowPayload},
		},
		{
			name: "refusal of a registration outlives a payload", capacity: 2,
			queued:   []*pool.Message{payload(1), refused()},
			incoming: control(codes.RequestEntityIncomplete),
			want:     []string{overflowNotFound, overflowReport},
		},
		{
			name: "refusal of a registration is not given up before a report", capacity: 1,
			queued:   []*pool.Message{refused()},
			incoming: control(codes.RequestEntityIncomplete),
			want:     []string{overflowNotFound},
		},
		{
			name: "newest unmatched response is dropped on the route of a deregistration", capacity: 1, deregisters: true,
			queued:   []*pool.Message{control(codes.RequestEntityIncomplete)},
			incoming: control(codes.Changed),
			want:     []string{overflowReport},
		},
		{
			name: "recovery payload gives way to the payloads of the freshest body", capacity: 3,
			queued:   []*pool.Message{bodyPayload("a", 0), bodyPayload("a", 1), bodyPayload("a", 2)},
			incoming: payload(5),
			want:     freshestBody,
		},
		{
			name: "recovery payload gives way to the OSCORE payloads of the freshest body", capacity: 3,
			queued:   []*pool.Message{oscoreBodyPayload("a", 0, true, 10), oscoreBodyPayload("a", 1, true, 11), oscoreBodyPayload("a", 2, true, 12)},
			incoming: payload(5),
			want:     freshestBody,
		},
		{
			name: "recovery payload gives way to OSCORE payloads of a body whose first has no Partial IV", capacity: 3,
			queued:   []*pool.Message{oscoreBodyPayload("a", 0, false, 0), oscoreBodyPayload("a", 1, true, 11), oscoreBodyPayload("a", 2, true, 12)},
			incoming: payload(5),
			want:     freshestBody,
		},
		{
			name: "recovery payload gives way to OSCORE payloads of the freshest body with their own Observe values", capacity: 3,
			queued: []*pool.Message{
				withObserve(oscoreBodyPayload("a", 0, true, 10), 10), withObserve(oscoreBodyPayload("a", 1, true, 11), 11),
				withObserve(oscoreBodyPayload("a", 2, true, 12), 12),
			},
			incoming: payload(5),
			want:     []string{"observe=10/payload=0", "observe=11/payload=1", "observe=12/payload=2"},
		},
		{
			name: "OSCORE payload with Partial IV 0 supersedes one of another body without a Partial IV", capacity: 2,
			queued:   []*pool.Message{oscoreBodyPayload("a", 1, false, 0), oscoreBodyPayload("b", 0, true, 0)},
			incoming: payload(5),
			want:     []string{overflowBody0, overflowRecovery},
		},
		{
			name: "plain payload of an older notification of an unchanged representation gives way first", capacity: 2,
			queued:   []*pool.Message{withObserve(bodyPayload("a", 0), 100), withObserve(bodyPayload("a", 1), 101)},
			incoming: payload(5),
			want:     []string{"observe=101/payload=1", overflowRecovery},
		},
		{
			name: "OSCORE payload of a body of another Size2 is superseded", capacity: 2,
			queued: []*pool.Message{
				withOption(oscoreBodyPayload("a", 1, true, 10), message.Size2, 2048), oscoreBodyPayload("a", 0, true, 11),
			},
			incoming: payload(5),
			want:     []string{overflowBody0, overflowRecovery},
		},
		{
			name: "OSCORE payload of a body of another code is superseded", capacity: 2,
			queued: []*pool.Message{
				withCode(oscoreBodyPayload("a", 1, true, 10), codes.Valid), oscoreBodyPayload("a", 0, true, 11),
			},
			incoming: payload(5),
			want:     []string{overflowBody0, overflowRecovery},
		},
		{
			name: "OSCORE payloads with an ETag longer than 8 bytes are of no body", capacity: 3,
			queued: []*pool.Message{
				withETag(oscoreBodyPayload("a", 0, true, 10), "123456789"), withETag(oscoreBodyPayload("a", 1, true, 11), "123456789"),
				withETag(oscoreBodyPayload("a", 2, true, 12), "123456789"),
			},
			incoming: payload(5),
			want:     []string{overflowBody1, overflowBody2, overflowRecovery},
		},
		{
			name: "older OSCORE copy of a payload of the freshest body gives way first", capacity: 3,
			queued: []*pool.Message{
				oscoreBodyPayload("a", 1, true, 10), oscoreBodyPayload("a", 2, true, 11), oscoreBodyPayload("a", 1, true, 12),
			},
			incoming: payload(5),
			want:     []string{overflowBody2, overflowBody1, overflowRecovery},
		},
		{
			name: "OSCORE copy of a payload with the older Partial IV gives way first", capacity: 3,
			queued: []*pool.Message{
				oscoreBodyPayload("a", 1, true, 12), oscoreBodyPayload("a", 2, true, 11), oscoreBodyPayload("a", 1, true, 10),
			},
			incoming: payload(5),
			want:     []string{overflowBody1, overflowBody2, overflowRecovery},
		},
		{
			name: "older plain copy of a payload of the freshest body gives way first", capacity: 3,
			queued:   []*pool.Message{bodyPayload("a", 1), bodyPayload("a", 2), bodyPayload("a", 1)},
			incoming: payload(5),
			want:     []string{overflowBody2, overflowBody1, overflowRecovery},
		},
		{
			name: "OSCORE notification is fresher than a plain one", capacity: 1,
			queued: []*pool.Message{protected(overflowNotification(5))}, incoming: overflowNotification(6),
			gap: observation.ObservationSequenceTimeout + time.Second, want: []string{overflowObserve5},
		},
		{
			name: "error response with Observe is no notification", capacity: 2,
			queued:   []*pool.Message{withCode(overflowNotification(2), codes.NotFound), payload(1)},
			incoming: overflowNotification(1),
			want:     []string{overflowNewest, overflowObserve1},
		},
		{
			name: "redirection response with Observe is no notification", capacity: 2,
			queued:   []*pool.Message{withCode(overflowNotification(2), codes.Code(3<<5)), payload(1)},
			incoming: overflowNotification(1),
			want:     []string{overflowNewest, overflowObserve1},
		},
		{
			name: "continue with Observe is no notification", capacity: 2,
			queued:   []*pool.Message{withCode(overflowNotification(2), codes.Continue), payload(1)},
			incoming: overflowNotification(1),
			want:     []string{overflowNewest, overflowObserve1},
		},
		{
			name: "plain notifications are not ordered by an authenticated sequence", capacity: 1,
			queued: []*pool.Message{withSequence(overflowNotification(5), 9)}, incoming: overflowNotification(6),
			want: []string{"observe=6"},
		},
		{
			name: "OSCORE notification with Partial IV 0 is fresher than one without a Partial IV", capacity: 1,
			queued: []*pool.Message{authenticated(5, 0)}, incoming: protected(overflowNotification(6)),
			want: []string{overflowObserve5},
		},
		{
			name: "OSCORE payload of a superseded body gives way first", capacity: 2,
			queued:   []*pool.Message{oscoreBodyPayload("a", 1, true, 10), oscoreBodyPayload("b", 0, true, 11)},
			incoming: payload(5),
			want:     []string{overflowBody0, overflowRecovery},
		},
		{
			name: "OSCORE notification without Partial IV is older than an authenticated one", capacity: 1,
			queued: []*pool.Message{authenticated(5, 9)}, incoming: protected(overflowNotification(6)),
			want: []string{overflowObserve5},
		},
		{
			name: "authenticated OSCORE notification supersedes one without Partial IV", capacity: 1,
			queued: []*pool.Message{protected(overflowNotification(6))}, incoming: authenticated(5, 9),
			want: []string{overflowObserve5},
		},
		{
			name: "OSCORE notification without Partial IV is older even after the Observe timeout", capacity: 1,
			queued: []*pool.Message{authenticated(5, 9)}, incoming: protected(overflowNotification(6)),
			gap: observation.ObservationSequenceTimeout + time.Second, want: []string{overflowObserve5},
		},
		{
			name: "authenticated OSCORE notification supersedes one without Partial IV after the Observe timeout", capacity: 1,
			queued: []*pool.Message{protected(overflowNotification(6))}, incoming: authenticated(5, 9),
			gap: observation.ObservationSequenceTimeout + time.Second, want: []string{overflowObserve5},
		},
		{name: "newer notification", capacity: 1, queued: []*pool.Message{overflowNotification(1)}, incoming: overflowNotification(2), want: []string{overflowNewest}},
		{name: "reordered older notification", capacity: 1, queued: []*pool.Message{overflowNotification(102)}, incoming: overflowNotification(101), want: []string{"observe=102"}},
		{name: "stalest of several notifications", capacity: 2, queued: []*pool.Message{overflowNotification(5), overflowNotification(3)}, incoming: overflowNotification(4), want: []string{overflowObserve5, "observe=4"}},
		{name: "notification after a wrap", capacity: 1, queued: []*pool.Message{overflowNotification(1<<24 - 1)}, incoming: overflowNotification(2), want: []string{overflowNewest}},
		{name: "authenticated sequence decides", capacity: 1, queued: []*pool.Message{authenticated(1, 9)}, incoming: authenticated(2, 8), want: []string{overflowObserve1}},
		{name: "missing-blocks report outlives a notification", capacity: 2, queued: []*pool.Message{control(codes.RequestEntityIncomplete), overflowNotification(1)}, incoming: overflowNotification(2), want: []string{overflowReport, overflowNewest}},
		{name: "notification gives way to a final response", capacity: 1, queued: []*pool.Message{overflowNotification(1)}, incoming: control(codes.NotFound), want: []string{overflowNotFound}},
		{name: "newest notification is dropped when only reports are queued", capacity: 1, queued: []*pool.Message{control(codes.RequestEntityIncomplete)}, incoming: overflowNotification(1), want: []string{overflowReport}},
		{name: "freshest notification outlives payloads", capacity: 2, queued: []*pool.Message{overflowNotification(7), payload(1)}, incoming: payload(2), want: []string{"observe=7", overflowPayload}},
		{name: "payload gives way to the freshest notification", capacity: 2, queued: []*pool.Message{payload(1), payload(2)}, incoming: overflowNotification(7), want: []string{overflowPayload, "observe=7"}},
		{name: "freshest notification gives way to a report", capacity: 1, queued: []*pool.Message{overflowNotification(1)}, incoming: control(codes.RequestEntityIncomplete), want: []string{overflowReport}},
		{name: "piggybacked deregistration payload outlives a late notification", capacity: 1, queued: []*pool.Message{deregisteredPayload(0)}, incoming: overflowNotification(5), want: []string{"payload=0"}},
		{name: "deregistration response is no notification", capacity: 1, queued: []*pool.Message{deregistered(1)}, incoming: overflowNotification(2), want: []string{overflowObserve1}},
		{name: "payload gives way to a report", capacity: 2, queued: []*pool.Message{payload(1), payload(2)}, incoming: control(codes.RequestEntityIncomplete), want: []string{overflowPayload, overflowReport}},
		{name: "newest payload is dropped", capacity: 2, queued: []*pool.Message{payload(1), payload(2)}, incoming: payload(3), want: []string{overflowPayload, "payload=2"}},
		{name: "continue gives way to a final response", capacity: 1, queued: []*pool.Message{control(codes.Continue)}, incoming: control(codes.Changed), want: []string{overflowChanged}},
		{name: "newest continue is dropped", capacity: 1, queued: []*pool.Message{control(codes.Changed)}, incoming: control(codes.Continue), want: []string{overflowChanged}},
		{name: "newest report is dropped", capacity: 1, queued: []*pool.Message{control(codes.RequestEntityIncomplete)}, incoming: control(codes.Content), want: []string{overflowReport}},
		{name: "no capacity", capacity: 0, incoming: overflowNotification(1), want: nil},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			route, reported := newOverflowRoute(tt.capacity)
			route.deregisters = tt.deregisters
			received := time.Now()
			for _, msg := range tt.queued {
				reportOverflow(route, route.enqueueReceivedLocked(msg, received))
			}
			require.Zero(t, *reported)
			reportOverflow(route, route.enqueueReceivedLocked(tt.incoming, received.Add(tt.gap)))
			require.Equal(t, 1, *reported)
			var got []string
			for msg := route.nextMessage(); msg != nil; msg = route.nextMessage() {
				got = append(got, overflowLabel(msg))
				route.cc.ReleaseMessage(msg)
			}
			require.Equal(t, tt.want, got)
		})
	}
}

// TestQBlockRouteIsThatOfTheDeregistrationItSends checks that a route is that
// of a deregistration once it sends one, and stays so for the later requests of
// the body, which carry no Observe.
func TestQBlockRouteIsThatOfTheDeregistrationItSends(t *testing.T) {
	cc := newQRouteContextConn(t)
	exchange, err := cc.OpenQBlockExchange(context.Background(), []byte("transfer"))
	require.NoError(t, err)
	defer exchange.Close()
	route, ok := exchange.(*qBlockRoute)
	require.True(t, ok)
	// The message is not sent, as its context has ended.
	canceled, cancel := context.WithCancel(context.Background())
	cancel()
	send := func(observe int) bool {
		msg := qControlMessage()
		msg.SetContext(canceled)
		if observe >= 0 {
			msg.SetObserve(uint32(observe))
		}
		require.Error(t, exchange.Send(msg))
		return route.deregisters
	}
	require.False(t, send(0), "a registration")
	require.False(t, send(-1), "a request without Observe")
	require.True(t, send(1), "a deregistration")
	require.True(t, send(-1), "a request for the rest of its response")
}

func TestQBlockRouteOverflowKeepsTheOSCOREMarkOfACopy(t *testing.T) {
	// The route queues copies; an OSCORE notification without a Partial IV
	// must still be told from a plain one (RFC 8613 §4.1.3.5.2).
	route, reported := newOverflowRoute(1)
	oscoreNotification := func(observe uint32) *pool.Message {
		msg := overflowNotification(observe)
		msg.SetContext(context.WithValue(msg.Context(), oscoreResponseAlreadyProcessedContextKey{}, &Conn{}))
		return msg
	}
	authenticated := oscoreNotification(5)
	observation.SetAuthenticatedSequenceNumber(authenticated, 9)
	reportOverflow(route, route.enqueueCopy(authenticated))
	reportOverflow(route, route.enqueueCopy(oscoreNotification(6)))
	require.Equal(t, 1, *reported)
	var got []string
	for msg := route.nextMessage(); msg != nil; msg = route.nextMessage() {
		got = append(got, overflowLabel(msg))
		route.cc.ReleaseMessage(msg)
	}
	require.Equal(t, []string{overflowObserve5}, got)
}

func TestQBlockRouteOverflowReportsWithoutHoldingTheRoute(t *testing.T) {
	cc := newQRouteContextConn(t)
	exchange, err := cc.OpenQBlockExchange(context.Background(), []byte("overflow"))
	require.NoError(t, err)
	defer exchange.Close()
	route, ok := exchange.(*qBlockRoute)
	require.True(t, ok)
	route.messageLimit = 1
	// The error callback receives from the route it is reported for.
	var drained []string
	var receiveErr error
	cc.errors = func(error) {
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		msg, err := exchange.Receive(ctx)
		if err != nil {
			receiveErr = err
			return
		}
		drained = append(drained, overflowLabel(msg))
		cc.ReleaseMessage(msg)
	}
	routed := make(chan bool, 2)
	go func() {
		for i := range 2 {
			msg := overflowNotification(uint32(i + 1))
			msg.SetToken([]byte("overflow"))
			routed <- cc.routeQBlockResponse(msg)
		}
	}()
	for range 2 {
		select {
		case ok := <-routed:
			require.True(t, ok)
		case <-time.After(5 * time.Second):
			t.Fatal("the overflow report deadlocked on the route")
		}
	}
	require.NoError(t, receiveErr)
	require.Equal(t, []string{"observe=2"}, drained)
}

func TestQBlockRouteOverflowWithAConcurrentReceiver(t *testing.T) {
	cc := newQRouteContextConn(t)
	var dropped atomic.Int64
	cc.errors = func(error) { dropped.Add(1) }
	exchange, err := cc.OpenQBlockExchange(context.Background(), []byte("overflow"))
	require.NoError(t, err)
	defer exchange.Close()

	const notifications = 2000
	received := make(chan []string, 1)
	go func() {
		var got []string
		for {
			msg, err := exchange.Receive(context.Background())
			if err != nil {
				received <- got
				return
			}
			got = append(got, overflowLabel(msg))
			final := msg.Code() == codes.NotFound
			cc.ReleaseMessage(msg)
			if final {
				received <- got
				return
			}
		}
	}()
	send := func(msg *pool.Message) {
		msg.SetToken([]byte("overflow"))
		require.True(t, cc.routeQBlockResponse(msg))
	}
	for i := range notifications {
		if i == notifications/2 {
			report := pool.NewMessage(context.Background())
			report.SetCode(codes.RequestEntityIncomplete)
			send(report)
		}
		send(overflowNotification(uint32(i)))
	}
	final := pool.NewMessage(context.Background())
	final.SetCode(codes.NotFound)
	send(final)

	got := <-received
	require.Contains(t, got, overflowReport)
	require.Equal(t, overflowNotFound, got[len(got)-1])
	require.Equal(t, "observe=1999", got[len(got)-2], "the newest notification is never given up")
	require.Equal(t, notifications+2, len(got)+int(dropped.Load()))
	last := -1
	for _, label := range got {
		var observe int
		if _, err := fmt.Sscanf(label, "observe=%d", &observe); err == nil {
			require.Greater(t, observe, last, "%v", got)
			last = observe
		}
	}
}

func TestQBlockConfiguredProbingCapAndRouteCapacity(t *testing.T) {
	parameters := qblock.DefaultConfig()
	parameters.MaxPayloads, parameters.NonMaxRetransmit, parameters.MaxLatency = 64, 0, time.Second
	cc := &Conn{session: qContextSession{ctx: context.Background()}, qParameters: parameters}
	for range 100 {
		delay := cc.qBlockProbingDelay(1000)
		require.GreaterOrEqual(t, delay, 4*time.Second)
		require.Less(t, delay, 5*time.Second)
	}
	require.Equal(t, time.Second, cc.qBlockProbingDelay(1))
	exchange, err := cc.OpenQBlockExchange(context.Background(), []byte("configured"))
	require.NoError(t, err)
	defer exchange.Close()
	route, ok := exchange.(*qBlockRoute)
	require.True(t, ok)
	require.Equal(t, int64(128), route.messageLimit)
}

func TestQBlockAuthenticatedNotificationOrdering(t *testing.T) {
	now := time.Now()
	sequence := qBlockNotificationSequence{
		observe:          0x800000,
		authenticated:    0x800000,
		hasAuthenticated: true,
		lastEvent:        now,
	}
	response := pool.NewMessage(context.Background())
	response.SetObserve(0)
	observation.SetAuthenticatedSequenceNumber(response, 0x1000000)

	require.True(t, sequence.validNotification(response, now),
		"authenticated ordering accepts the next full-width sequence across the Observe wrap")

	response.SetContext(context.Background())
	response.SetObserve(0x800001)
	require.False(t, sequence.validNotification(response, now),
		"a notification without a Partial IV is older than an authenticated one, whatever its Observe value")
}

func TestQBlockNotificationWithoutPartialIVIsTheOldest(t *testing.T) {
	// RFC 8613 §4.1.3.5.2: an OSCORE notification without a Partial IV is
	// older than any with one, whatever their Observe values.
	now := time.Now()
	response := pool.NewMessage(context.Background())
	response.SetObserve(0x900000)
	observation.SetAuthenticatedSequenceNumber(response, 0x900000)
	initial := qBlockNotificationSequence{lastEvent: now}
	require.True(t, initial.validNotification(response, now),
		"an authenticated notification follows one without a Partial IV")

	authenticated := qBlockNotificationSequence{observe: 5, authenticated: 5, hasAuthenticated: true, lastEvent: now}
	response.SetContext(context.Background())
	response.SetObserve(6)
	require.False(t, authenticated.validNotification(response, now),
		"a notification without a Partial IV does not follow an authenticated one")
}

func TestQBlockPlainNotificationDoesNotFollowAnAuthenticatedOne(t *testing.T) {
	// A plain notification is not authenticated (RFC 8613 §8.4): after an
	// OSCORE notification with Partial IV 9 it is rejected, although its
	// Observe value is newer in serial arithmetic (RFC 7641 §3.4).
	now := time.Now()
	sequence := qBlockNotificationSequence{observe: 9, authenticated: 9, hasAuthenticated: true, lastEvent: now}
	response := pool.NewMessage(context.Background())
	response.SetCode(codes.Content)
	response.SetObserve(0x800001)
	require.True(t, observation.ValidSequenceNumber(9, 0x800001, now, now))
	require.False(t, sequence.validNotification(response, now))
}

func TestQBlockObserveRejectsUndersizedOSCOREReplayWindow(t *testing.T) {
	securityContext, err := oscore.NewContext(oscore.ContextConfig{
		UnsafeVolatileSenderSequence: true,
		AcceptReplayStateLoss:        true,
		MasterSecret:                 []byte("undersized Q-Block Observe replay window"),
		SenderID:                     []byte("client"),
		RecipientID:                  []byte("server"),
		QBlock2ObserveWindowSize:     64,
	})
	require.NoError(t, err)
	processor, err := oscore.NewProcessor(oscore.ProcessorConfig{Contexts: []*oscore.Context{securityContext}})
	require.NoError(t, err)
	cc := newQRouteContextConn(t)
	cc.oscoreProcessor = processor
	cc.blockwiseSZX = blockwise.SZX1024
	cc.qDatagramLimit = 65535
	cc.qParameters = qblock.DefaultConfig()
	request := qControlMessage()
	require.ErrorIs(t, cc.prepareQObservation(request), oscore.ErrInvalidContext)
}

func TestQBlockDatagramBudgetIncludesOptionsAndToken(t *testing.T) {
	msg := qControlMessage()
	require.NoError(t, msg.SetPath("/long/option/path"))
	msg.SetBody(bytes.NewReader(bytes.Repeat([]byte{7}, 16)))
	wire, err := msg.MarshalWithEncoder(coder.DefaultCoder)
	require.NoError(t, err)
	cc := &Conn{qDatagramLimit: uint32(len(wire) - 1)}
	require.ErrorIs(t, cc.validateQBlockDatagram(msg), blockwise.ErrQBlockTooLarge)
	cc.qDatagramLimit++
	require.NoError(t, cc.validateQBlockDatagram(msg))
}

func TestQBlockSZXAccountsForHeaderAndRecordBudget(t *testing.T) {
	cc := &Conn{
		session:        qContextSession{ctx: context.Background()},
		messagePool:    pool.New(0, 0),
		blockwiseSZX:   blockwise.SZX1024,
		qDatagramLimit: 512,
	}
	msg := qControlMessage()
	msg.SetCode(codes.PUT)
	msg.Remove(message.QBlock2)
	require.NoError(t, msg.SetPath("/"+string(bytes.Repeat([]byte{'a'}, 240))))
	szx, err := cc.qBlockRequestSZX(msg)
	require.NoError(t, err)
	require.LessOrEqual(t, szx, blockwise.SZX128)
	szx, err = cc.qBlockResponseSZX()
	require.NoError(t, err)
	require.Equal(t, blockwise.SZX256, szx)
	cc.qDatagramLimit = 12
	_, err = cc.qBlockRequestSZX(msg)
	require.ErrorIs(t, err, blockwise.ErrQBlockTooLarge)
	_, err = cc.qBlockResponseSZX()
	require.ErrorIs(t, err, blockwise.ErrQBlockTooLarge)
}

func TestQBlockRequestBudgetIncludesOSCOREIDContext(t *testing.T) {
	newProcessor := func(idContext []byte) *oscore.Processor {
		t.Helper()
		securityContext, err := oscore.NewContext(oscore.ContextConfig{
			UnsafeVolatileSenderSequence: true,
			AcceptReplayStateLoss:        true,
			MasterSecret:                 []byte("Q-Block OSCORE sizing test"),
			IDContext:                    idContext,
			SenderID:                     []byte("client"),
			RecipientID:                  []byte("server"),
		})
		require.NoError(t, err)
		processor, err := oscore.NewProcessor(oscore.ProcessorConfig{Contexts: []*oscore.Context{securityContext}})
		require.NoError(t, err)
		return processor
	}

	msg := qControlMessage()
	msg.SetCode(codes.PUT)
	msg.Remove(message.QBlock2)
	require.NoError(t, msg.SetPath("/data"))
	shortContext := &Conn{
		session:         qContextSession{ctx: context.Background()},
		messagePool:     pool.New(0, 0),
		blockwiseSZX:    blockwise.SZX1024,
		qDatagramLimit:  400,
		oscoreProcessor: newProcessor([]byte{1}),
	}
	longContext := &Conn{
		session:         qContextSession{ctx: context.Background()},
		messagePool:     pool.New(0, 0),
		blockwiseSZX:    blockwise.SZX1024,
		qDatagramLimit:  400,
		oscoreProcessor: newProcessor(bytes.Repeat([]byte{2}, 128)),
	}
	shortSZX, err := shortContext.qBlockRequestSZX(msg)
	require.NoError(t, err)
	longSZX, err := longContext.qBlockRequestSZX(msg)
	require.NoError(t, err)
	require.Less(t, longSZX, shortSZX, "long ID Context must reduce the request block size")

	msg.SetOptionUint32(message.QBlock1, 0)
	msg.SetOptionUint32(message.Size1, 128)
	require.NoError(t, msg.SetRequestTag([]byte("tag")))
	msg.SetBody(bytes.NewReader(bytes.Repeat([]byte{7}, 128)))
	wire, err := msg.MarshalWithEncoder(coder.DefaultCoder)
	require.NoError(t, err)
	longContext.qDatagramLimit = uint32(len(wire) + 32)
	require.ErrorIs(t, longContext.validateQBlockDatagram(msg), blockwise.ErrQBlockTooLarge,
		"validation must include the selected context's larger OSCORE request option")

	longContext.qDatagramLimit = shortContext.qDatagramLimit
	shortResponseSZX, err := shortContext.qBlockResponseSZX()
	require.NoError(t, err)
	longResponseSZX, err := longContext.qBlockResponseSZX()
	require.NoError(t, err)
	require.Equal(t, shortResponseSZX, longResponseSZX, "response sizing must not include request ID Context")
}

func TestQBlockScheduleReportsKeptJob(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	cc := &Conn{session: qContextSession{ctx: ctx}}
	noop := func() error { return nil }
	kept, err := cc.ScheduleQBlockKept("job", time.Now().Add(time.Hour), noop)
	require.NoError(t, err)
	require.False(t, kept)
	kept, err = cc.ScheduleQBlockKept("job", time.Now().Add(2*time.Hour), noop)
	require.NoError(t, err)
	require.True(t, kept, "an earlier job with the same key is kept")
	kept, err = cc.ScheduleQBlockKept("job", time.Now().Add(time.Minute), noop)
	require.NoError(t, err)
	require.False(t, kept, "a later job is replaced by an earlier deadline")
}

func TestQBlockConnectionDeadlineCapacityAndClose(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	cc := &Conn{session: qContextSession{ctx: ctx}}
	for i := 0; i < 128; i++ {
		require.NoError(t, cc.ScheduleQBlock(fmt.Sprint(i), time.Now().Add(time.Hour), func() error {
			t.Error("canceled job ran")
			return nil
		}))
	}
	require.ErrorIs(t, cc.ScheduleQBlock("overflow", time.Now(), func() error { return nil }), blockwise.ErrQBlockScheduleFull)
	cancel()
	require.Eventually(t, func() bool {
		cc.qJobsMu.Lock()
		defer cc.qJobsMu.Unlock()
		return len(cc.qJobs) == 0
	}, time.Second, time.Millisecond)
}

func TestQBlockBodyTokenLifetime(t *testing.T) {
	before := qBlockRetainedTokens.Load()
	cc := &Conn{session: qContextSession{ctx: context.Background()}, messagePool: pool.New(0, 0)}
	cc.Client = netclient.New[*Conn](cc, nil, message.GetToken, nil)
	exchange, err := cc.OpenQBlockExchange(context.Background(), []byte("original"))
	require.NoError(t, err)
	token, err := exchange.NewToken()
	require.NoError(t, err)
	require.NotEqual(t, message.Token("original"), token)
	require.Len(t, cc.qRoutes, 2)
	require.Equal(t, 1, cc.qActiveRoutes)
	require.Equal(t, before+2, qBlockRetainedTokens.Load())
	exchange.Close()
	exchange.Close()
	require.Empty(t, cc.qRoutes)
	require.Zero(t, cc.qActiveRoutes)
	require.Equal(t, before, qBlockRetainedTokens.Load())
}

func newQTokenConn(t *testing.T) *Conn {
	t.Helper()
	cc := &Conn{session: qContextSession{ctx: context.Background()}, messagePool: pool.New(0, 0)}
	cc.Client = netclient.New[*Conn](cc, nil, message.GetToken, nil)
	t.Cleanup(cc.closeQBlocks)
	return cc
}

func qRouted(cc *Conn, token message.Token) bool {
	cc.qRoutesMu.Lock()
	defer cc.qRoutesMu.Unlock()
	return cc.qRoutes[string(token)] != nil
}

func TestQBlockTokenBudgetIsSharedPerConnection(t *testing.T) {
	before := qBlockRetainedTokens.Load()
	t.Cleanup(func() { require.Equal(t, before, qBlockRetainedTokens.Load()) })
	greedy := newQTokenConn(t)
	temperature, err := greedy.OpenQBlockExchange(context.Background(), []byte("temperature"))
	require.NoError(t, err)
	humidity, err := greedy.OpenQBlockExchange(context.Background(), []byte("humidity"))
	require.NoError(t, err)

	perRoute := qRouteMaxTokens(greedy.qParameters.MaxPayloads)
	require.Equal(t, qRouteMinTokens, perRoute)
	// A body never runs out of tokens: past its share, a new token takes the
	// place of its oldest one.
	first, err := temperature.NewToken()
	require.NoError(t, err)
	var last message.Token
	for range 4 * perRoute {
		last, err = temperature.NewToken()
		require.NoError(t, err)
	}
	require.False(t, qRouted(greedy, first))
	require.True(t, qRouted(greedy, last))
	require.True(t, qRouted(greedy, []byte("temperature")))
	require.Len(t, greedy.qRoutes, perRoute+1)
	require.Equal(t, before+int64(perRoute)+1, qBlockRetainedTokens.Load())

	// Another body of the connection keeps its own share.
	for range perRoute - 1 {
		_, err = humidity.NewToken()
		require.NoError(t, err)
	}
	for i := len(greedy.qRoutes); i < qMaxQBlockRoutes*perRoute; i += perRoute {
		route, openErr := greedy.OpenQBlockExchange(context.Background(), []byte(fmt.Sprint("route", i)))
		require.NoError(t, openErr)
		for range perRoute - 1 {
			_, err = route.NewToken()
			require.NoError(t, err)
		}
	}
	require.Len(t, greedy.qRoutes, qMaxQBlockRoutes*perRoute)
	require.Equal(t, qMaxQBlockRoutes, greedy.qActiveRoutes)
	_, err = greedy.OpenQBlockExchange(context.Background(), []byte("pressure"))
	require.Error(t, err)
	_, err = humidity.NewToken()
	require.NoError(t, err)
	require.Len(t, greedy.qRoutes, qMaxQBlockRoutes*perRoute)

	other := newQTokenConn(t)
	exchange, err := other.OpenQBlockExchange(context.Background(), []byte("valve"))
	require.NoError(t, err)
	_, err = exchange.NewToken()
	require.NoError(t, err)
	_, ok := exchange.(qblock.AliasRetirer)
	require.True(t, ok)
}

// TestQBlockRouteKeepsTheTokensOfTwoSetsAndOneRequest checks that a route keeps
// the request tokens of the current and the previous set of the largest
// MaxPayloads and one more request: a 2.31 or 4.08 response carries the token
// of a request of the latest set.
func TestQBlockRouteKeepsTheTokensOfTwoSetsAndOneRequest(t *testing.T) {
	config := qblock.DefaultConfig()
	config.MaxPayloads = qMaxPayloads
	_, err := config.Resolve()
	require.NoError(t, err)
	config.MaxPayloads = qMaxPayloads + 1
	_, err = config.Resolve()
	require.Error(t, err, "qMaxPayloads must be the largest valid MaxPayloads")
	require.Equal(t, qConnectionMaxTokens, qMaxQBlockRoutes*qRouteMaxTokens(qMaxPayloads))
	require.LessOrEqual(t, qConnectionMaxTokens, int(qProcessMaxTokens))

	cc := newQTokenConn(t)
	cc.qParameters.MaxPayloads = qMaxPayloads
	exchange, err := cc.OpenQBlockExchange(context.Background(), []byte("upload"))
	require.NoError(t, err)
	tokens := make([]message.Token, 0, 3*qMaxPayloads)
	for range cap(tokens) {
		token, tokenErr := exchange.NewToken()
		require.NoError(t, tokenErr)
		tokens = append(tokens, token)
	}
	kept := 2*qMaxPayloads + 1
	require.Len(t, cc.qRoutes, kept+1)
	for i, token := range tokens {
		require.Equal(t, i >= len(tokens)-kept, qRouted(cc, token), "token %d", i)
	}
}

// TestQBlockTokenProcessCeiling changes the process-wide token counter, so it
// must not run in parallel with a test that uses Q-Block tokens: no test of
// the package calls t.Parallel.
func TestQBlockTokenProcessCeiling(t *testing.T) {
	before := qBlockRetainedTokens.Load()
	used := qProcessMaxTokens - before - 1
	qBlockRetainedTokens.Add(used)
	t.Cleanup(func() {
		qBlockRetainedTokens.Add(-used)
		require.Equal(t, before, qBlockRetainedTokens.Load())
	})
	cc := newQTokenConn(t)
	exchange, err := cc.OpenQBlockExchange(context.Background(), []byte("last"))
	require.NoError(t, err)
	require.Equal(t, qProcessMaxTokens, qBlockRetainedTokens.Load())
	_, err = cc.OpenQBlockExchange(context.Background(), []byte("refused"))
	require.Error(t, err)
	_, err = newQTokenConn(t).OpenQBlockExchange(context.Background(), []byte("refused"))
	require.Error(t, err)
	_, err = exchange.NewToken()
	require.Error(t, err, "a body without a request token has none to reuse")

	qBlockRetainedTokens.Add(-1)
	first, err := exchange.NewToken()
	require.NoError(t, err)
	require.Equal(t, qProcessMaxTokens, qBlockRetainedTokens.Load())
	second, err := exchange.NewToken()
	require.NoError(t, err, "a body at the ceiling reuses its oldest request token")
	require.Equal(t, qProcessMaxTokens, qBlockRetainedTokens.Load())
	require.False(t, qRouted(cc, first))
	require.True(t, qRouted(cc, second))
	require.Len(t, cc.qRoutes, 2, "the reused reservation is still counted once")
	qBlockRetainedTokens.Add(1)
	exchange.Close()
	require.Equal(t, qProcessMaxTokens-1, qBlockRetainedTokens.Load())
}

func qObserveRepresentation(t *testing.T, cc *Conn, token message.Token, num int64, size int, etag byte, observe uint32) *pool.Message {
	t.Helper()
	szx := blockwise.SZX16
	msg := cc.AcquireMessage(cc.Context())
	msg.SetCode(codes.Content)
	msg.SetType(message.NonConfirmable)
	msg.SetToken(token)
	value, err := blockwise.EncodeQBlockOption(szx, num, (num+1)*szx.Size() < int64(size))
	require.NoError(t, err)
	msg.SetOptionUint32(message.QBlock2, value)
	msg.SetOptionUint32(message.Size2, uint32(size))
	msg.SetOptionBytes(message.ETag, []byte{etag})
	msg.SetObserve(observe)
	msg.SetBody(bytes.NewReader(bytes.Repeat([]byte{etag}, int(min(szx.Size(), int64(size)-num*szx.Size())))))
	return msg
}

func TestQBlockObserveReplacementRetiresRecoveryTokensOfTheConnection(t *testing.T) {
	before := qBlockRetainedTokens.Load()
	cc, session, _ := newQNotificationConn(t)
	token := message.Token("observe")
	exchange, err := cc.OpenQBlockExchange(cc.Context(), token)
	require.NoError(t, err)
	req := cc.AcquireMessage(cc.Context())
	defer cc.ReleaseMessage(req)
	req.SetCode(codes.GET)
	req.SetToken(token)
	req.SetType(message.NonConfirmable)
	req.SetObserve(0)
	maxPayloads := cc.qParameters.MaxPayloads
	size := int(maxPayloads+2) * 16
	initial := qObserveRepresentation(t, cc, token, 0, size, 1, 11)
	received := make(chan error, 1)
	go func() {
		_, receiveErr := cc.blockWise.ReceiveQBlock2(req, blockwise.SZX16, exchange, initial)
		received <- receiveErr
	}()
	deliver := func(msg *pool.Message) {
		defer cc.ReleaseMessage(msg)
		require.True(t, cc.routeQBlockResponse(msg))
	}
	// The first set of the old representation makes the client ask for the
	// next set with a new request token.
	for num := int64(1); num < maxPayloads; num++ {
		deliver(qObserveRepresentation(t, cc, token, num, size, 1, 11))
	}
	var alias message.Token
	require.Eventually(t, func() bool {
		cc.qRoutesMu.Lock()
		defer cc.qRoutesMu.Unlock()
		for key := range cc.qRoutes {
			if key != string(token) {
				alias = message.Token(key)
			}
		}
		return len(cc.qRoutes) == 2 && session.writtenCount() == 1
	}, 5*time.Second, time.Millisecond)
	require.Equal(t, before+2, qBlockRetainedTokens.Load())

	// A newer notification replaces the partial body: its request token is
	// released, and the observation keeps its own.
	deliver(qObserveRepresentation(t, cc, token, 0, size, 2, 12))
	require.Eventually(t, func() bool {
		cc.qRoutesMu.Lock()
		defer cc.qRoutesMu.Unlock()
		return len(cc.qRoutes) == 1 && qBlockRetainedTokens.Load() == before+1
	}, 5*time.Second, time.Millisecond)
	require.True(t, qRouted(cc, token))
	// A late response to the old representation's request is not routed.
	late := qObserveRepresentation(t, cc, alias, maxPayloads, size, 1, 11)
	late.Remove(message.Observe)
	require.False(t, cc.routeQBlockResponse(late))
	cc.ReleaseMessage(late)

	exchange.Close()
	require.ErrorIs(t, <-received, context.Canceled)
	require.Empty(t, cc.qRoutes)
	require.Equal(t, before, qBlockRetainedTokens.Load())
}

func TestQBlockObservationRetainsTokenAcrossBodies(t *testing.T) {
	before := qBlockRetainedTokens.Load()
	cc := &Conn{session: qContextSession{ctx: context.Background()}, messagePool: pool.New(0, 0)}
	cc.Client = netclient.New[*Conn](cc, nil, message.GetToken, nil)
	token := message.Token("observe")
	exchange, err := cc.OpenQBlockExchange(context.Background(), token)
	require.NoError(t, err)
	route, ok := exchange.(*qBlockRoute)
	require.True(t, ok)
	for range 100 {
		_, err := exchange.NewToken()
		require.NoError(t, err)
		nextNotification := cc.AcquireMessage(context.Background())
		nextNotification.SetToken(token)
		route.mu.Lock()
		require.NoError(t, route.enqueueLocked(nextNotification))
		route.mu.Unlock()
		route.RetireAliases(token)
		require.Len(t, cc.qRoutes, 1)
		require.Same(t, route, cc.qRoutes[string(token)])
		require.Equal(t, before+1, qBlockRetainedTokens.Load())
		require.Same(t, nextNotification, route.nextMessage(), "a queued newer notification must survive completion of its predecessor")
		cc.ReleaseMessage(nextNotification)
	}
	cc.CancelObservation(token)
	require.Empty(t, cc.qRoutes)
	require.Zero(t, cc.qActiveRoutes)
	require.Equal(t, before, qBlockRetainedTokens.Load())
}

func TestQBlockMulticastRequestsAreIgnored(t *testing.T) {
	cc := &Conn{session: qContextSession{ctx: context.Background()}, messagePool: pool.New(0, 0)}
	msg := qControlMessage()
	wire, err := msg.MarshalWithEncoder(coder.DefaultCoder)
	require.NoError(t, err)
	require.NoError(t, cc.Process(&coapNet.ControlMessage{Dst: net.IPv4(224, 0, 1, 187)}, wire))
}

// A Q-Block request sent to a group must not reach the handler, whichever
// Q-Block option it has and whether that one is protected or not.
func TestQBlockGroupRequestReachesNoHandler(t *testing.T) {
	qBlock1 := message.Options{
		{ID: message.QBlock1, Value: []byte{0x06}}, {ID: message.Size1}, {ID: message.RequestTag},
	}
	qBlock2 := message.Options{{ID: message.QBlock2, Value: []byte{0x0e}}}
	for _, test := range []struct {
		name       string
		options    message.Options
		protected  bool
		outerBlock message.OptionID
	}{
		{name: "Q-Block1", options: qBlock1},
		{name: "Q-Block2", options: qBlock2},
		{name: "inner Q-Block1", options: qBlock1, protected: true},
		{name: "inner Q-Block2", options: qBlock2, protected: true},
		{name: "inner Q-Block1, outer Block1", options: qBlock1, protected: true, outerBlock: message.Block1},
		{name: "inner Q-Block2, outer Block2", options: qBlock2, protected: true, outerBlock: message.Block2},
	} {
		t.Run(test.name, func(t *testing.T) {
			peer, secured, session := newOSCOREControlMessageTestConn(t)
			type request struct {
				token   string
				written int
			}
			handled := make(chan request, 2)
			cfg := DefaultConfig
			cfg.Errors = func(error) {}
			cfg.QBlockwiseMode = blockwise.QBlockwiseAuto
			cfg.Handler = func(_ *responsewriter.ResponseWriter[*Conn], r *pool.Message) {
				handled <- request{token: string(r.Token()), written: session.writtenCount()}
			}
			if test.protected {
				cfg.OSCORE = secured.oscoreProcessor
				cfg.OSCOREOuterBlockwise = test.outerBlock != 0
			}
			cc := NewConnWithOpts(session, &cfg, WithBlockWise(func(cc *Conn) *blockwise.BlockWise[*Conn] {
				return blockwise.New(cc, time.Minute, func(error) {}, nil)
			}))
			t.Cleanup(func() { _ = cc.Close() })

			send := func(dst net.IP, mid int32, token string) {
				req := message.Message{
					Code: codes.FETCH, Type: message.NonConfirmable, MessageID: mid, Token: []byte(token), Options: test.options,
				}
				if test.protected {
					var err error
					req, _, err = peer.ProtectRequest(req)
					require.NoError(t, err)
				}
				msg := pool.NewMessage(context.Background())
				msg.SetMessage(req)
				if test.outerBlock != 0 {
					msg.SetOptionUint32(test.outerBlock, 0x06)
				}
				datagram, err := msg.MarshalWithEncoder(coder.DefaultCoder)
				require.NoError(t, err)
				require.NoError(t, cc.Process(&coapNet.ControlMessage{Dst: dst}, datagram))
			}
			send(net.IPv4(224, 0, 1, 187), 1, "group")
			send(net.IPv4(10, 0, 0, 2).To4(), 2, "unicast")
			select {
			case got := <-handled:
				// Requests are handled in the order of their arrival.
				require.Equal(t, request{token: "unicast"}, got, "the group request gets no answer")
			case <-time.After(10 * time.Second):
				require.FailNow(t, "the unicast request did not reach the handler")
			}
		})
	}
}

func TestQBlockObservationHijackedNotificationIsNotReleased(t *testing.T) {
	cc, session := newTestConnWithSession(t)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	req, err := cc.NewObserveRequest(ctx, "/q")
	require.NoError(t, err)
	defer cc.ReleaseMessage(req)
	req.SetType(message.NonConfirmable)
	var owned *pool.Message
	registered := make(chan error, 1)
	go func() {
		_, observeErr := cc.DoObserve(req, func(notification *pool.Message) {
			notification.Hijack()
			owned = notification
		})
		registered <- observeErr
	}()
	require.Eventually(t, func() bool { return session.writtenCount() == 1 }, 5*time.Second, time.Millisecond)

	exchange, err := cc.OpenQBlockExchange(ctx, req.Token())
	require.NoError(t, err)
	exchange.Close()
	notification := cc.AcquireMessage(ctx)
	notification.SetCode(codes.Content)
	notification.SetToken(req.Token())
	notification.SetObserve(2)
	notification.SetBody(bytes.NewReader([]byte("notification")))
	_, _, keepRunning := cc.advanceQBlockObservation(req, blockwise.SZX1024, exchange, notification, qBlockNotificationSequence{})
	require.False(t, keepRunning)
	require.NoError(t, <-registered)

	require.Same(t, notification, owned)
	require.Equal(t, codes.Content, owned.Code())
	body, err := owned.ReadBody()
	require.NoError(t, err)
	require.Equal(t, "notification", string(body))
	cc.ReleaseMessage(owned)
}

// A notification that the Q-Block2 observation loop dispatches is bound to the
// observation the loop serves: once that observation has ended and a later one
// reuses the token, the notification is dropped, not delivered to the later
// one.
func TestQBlockObservationNotificationNotDeliveredToLaterObservation(t *testing.T) {
	cc, session := newTestConnWithSession(t)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	token := message.Token("q-reuse")
	response := func(observe uint32, body string) *pool.Message {
		r := cc.AcquireMessage(ctx)
		r.SetCode(codes.Content)
		r.SetToken(token)
		r.SetObserve(observe)
		r.SetBody(bytes.NewReader([]byte(body)))
		return r
	}
	// observe registers an observation with token, and returns the bodies
	// delivered to it; the server accepts it with Observe value observe.
	var mutex sync.Mutex
	bodies := func(delivered *[]string) []string {
		mutex.Lock()
		defer mutex.Unlock()
		return slices.Clone(*delivered)
	}
	observe := func(observe uint32) *[]string {
		var delivered []string
		req, err := cc.NewObserveRequest(ctx, "/q")
		require.NoError(t, err)
		defer cc.ReleaseMessage(req)
		req.SetType(message.NonConfirmable)
		req.SetToken(token)
		written := session.writtenCount()
		registered := make(chan error, 1)
		go func() {
			_, observeErr := cc.DoObserve(req, func(n *pool.Message) {
				body, readErr := n.ReadBody()
				if readErr != nil {
					body = []byte(readErr.Error())
				}
				mutex.Lock()
				defer mutex.Unlock()
				delivered = append(delivered, string(body))
			})
			registered <- observeErr
		}()
		require.Eventually(t, func() bool { return session.writtenCount() > written }, 5*time.Second, time.Millisecond)
		accepted := response(observe, "registered")
		require.True(t, cc.observationHandler.HandleNotification(accepted))
		cc.ReleaseMessage(accepted)
		require.NoError(t, <-registered)
		return &delivered
	}

	first := observe(1)
	// The loop holds the request of the observation it serves.
	req, ok := cc.observationHandler.GetObservationRequest(token)
	require.True(t, ok)
	defer cc.ReleaseMessage(req)

	// The observation ends, and a later one reuses the token, before the loop
	// opens its exchange and dispatches a completed notification. The loop
	// then stops: it would otherwise take the notifications of the later
	// observation, and drop them as notifications of the one it serves.
	require.True(t, cc.observationHandler.ForgetObservation(token))
	later := observe(2)
	exchange, err := cc.OpenQBlockExchange(ctx, token)
	require.NoError(t, err)
	defer exchange.Close()
	keepRunning := make(chan bool, 1)
	go func() {
		_, _, running := cc.advanceQBlockObservation(req, blockwise.SZX1024, exchange, response(3, "of the ended observation"), qBlockNotificationSequence{})
		keepRunning <- running
	}()
	select {
	case running := <-keepRunning:
		require.False(t, running, "the loop of an ended observation must stop")
	case <-time.After(time.Second):
		exchange.Close()
		<-keepRunning
		require.Fail(t, "the loop of an ended observation must stop, not wait for the next notification")
	}

	require.Equal(t, []string{"registered"}, bodies(first))
	require.Equal(t, []string{"registered"}, bodies(later),
		"a notification of the ended observation must not reach the later one")

	// A notification of the ended observation that arrives while the later
	// observation holds the Q-Block exchange of the token neither takes the
	// exchange nor reports it as in use.
	exchange.Close()
	held, err := cc.OpenQBlockExchange(ctx, token)
	require.NoError(t, err)
	defer held.Close()
	var reported atomic.Int32
	cc.errors = func(error) { reported.Add(1) }
	ended := cc.AcquireMessage(req.Context())
	ended.SetToken(token)
	notification := response(4, "of the ended observation")
	defer cc.ReleaseMessage(notification)
	opened, initial := cc.prepareQBlockNotification(ended, notification)
	require.Nil(t, opened)
	require.Nil(t, initial)
	require.Zero(t, reported.Load())
}

func TestHandleResponseDoesNotMatchRequestCodeToPendingToken(t *testing.T) {
	cc, _ := newTestConnWithSession(t)
	ctx := context.Background()
	token := message.Token("pending")
	called, unmatchedCalled := false, false
	cc.unmatchedResponseHandler = func(*responsewriter.ResponseWriter[*Conn], *pool.Message) bool {
		unmatchedCalled = true
		return true
	}
	cc.tokenHandlerContainer.Store(string(token), func(*responsewriter.ResponseWriter[*Conn], *pool.Message) {
		called = true
	})

	writer := responsewriter.New(cc.AcquireMessage(ctx), cc)
	defer cc.ReleaseMessage(writer.Message())
	request := cc.AcquireMessage(ctx)
	defer cc.ReleaseMessage(request)
	request.SetCode(codes.POST)
	request.SetToken(token)
	cc.handleResponse(writer, request)
	require.False(t, called)
	require.False(t, unmatchedCalled, "a request code must not reach the multicast response handler")
	_, exists := cc.tokenHandlerContainer.Load(string(token))
	require.True(t, exists, "a request code must not consume the pending response handler")

	response := cc.AcquireMessage(ctx)
	defer cc.ReleaseMessage(response)
	response.SetCode(codes.Content)
	response.SetToken(token)
	cc.handleResponse(writer, response)
	require.True(t, called, "a response with the matching token must consume the handler")
}

func TestHandleResponseAcceptsSuccessCodeBoundary(t *testing.T) {
	cc, _ := newTestConnWithSession(t)
	ctx := context.Background()
	writer := responsewriter.New(cc.AcquireMessage(ctx), cc)
	defer cc.ReleaseMessage(writer.Message())

	t.Run("token", func(t *testing.T) {
		token := message.Token("pending")
		called := false
		cc.tokenHandlerContainer.Store(string(token), func(*responsewriter.ResponseWriter[*Conn], *pool.Message) {
			called = true
		})

		response := cc.AcquireMessage(ctx)
		defer cc.ReleaseMessage(response)
		response.SetCode(codes.Code(64))
		response.SetToken(token)
		cc.handleResponse(writer, response)

		require.True(t, called, "2.00 must dispatch to the matching pending token")
	})

	t.Run("tokenless", func(t *testing.T) {
		called := false
		remove, err := cc.tokenlessHandler.Register(func(*responsewriter.ResponseWriter[*Conn], *pool.Message) {
			called = true
		})
		require.NoError(t, err)
		defer remove(true)

		response := cc.AcquireMessage(ctx)
		defer cc.ReleaseMessage(response)
		response.SetCode(codes.Code(64))
		cc.handleResponse(writer, response)

		require.True(t, called, "2.00 must dispatch to the tokenless handler")
	})
}

func TestQBlockRequestsInAckOrResetAreIgnored(t *testing.T) {
	tests := []struct {
		name string
		typ  message.Type
		code codes.Code
		opt  message.OptionID
	}{
		{name: "ACK Q-Block2 request", typ: message.Acknowledgement, code: codes.GET, opt: message.QBlock2},
		{name: "RST Q-Block2 request", typ: message.Reset, code: codes.GET, opt: message.QBlock2},
		{name: "ACK Q-Block1 request", typ: message.Acknowledgement, code: codes.PUT, opt: message.QBlock1},
		{name: "RST Q-Block1 request", typ: message.Reset, code: codes.PUT, opt: message.QBlock1},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cc, session := newTestConnWithSession(t)
			processed := false
			cc.requestMonitor = func(*Conn, *pool.Message) (bool, error) {
				processed = true
				return true, nil
			}
			req := qControlSessionMessage(tt.typ, tt.code, tt.opt)
			wire, err := req.MarshalWithEncoder(coder.DefaultCoder)
			require.NoError(t, err)

			require.NoError(t, cc.Process(nil, wire))
			require.False(t, processed, "request must not reach request processing")
			require.Zero(t, session.writtenCount(), "request must not receive a response")
		})
	}

	t.Run("ACK Block2 continuation", func(t *testing.T) {
		cc, session := newTestConnWithSession(t)
		processed := false
		cc.requestMonitor = func(*Conn, *pool.Message) (bool, error) {
			processed = true
			return true, nil
		}
		req := qControlSessionMessage(message.Acknowledgement, codes.GET, message.Block2)
		req.SetOptionUint32(message.Block2, 0x16) // NUM=1, SZX=6
		wire, err := req.MarshalWithEncoder(coder.DefaultCoder)
		require.NoError(t, err)

		require.NoError(t, cc.Process(nil, wire))
		require.False(t, processed, "an ACK carrying a Block2 request must be ignored by default")
		require.Zero(t, session.writtenCount(), "an ignored ACK must not receive a response")
	})
}

// legacyACKHandled counts the requests that reached the handler of a test
// connection, apart from the barrier requests.
type legacyACKHandled struct {
	count   atomic.Int32
	barrier atomic.Int32
}

func newLegacyACKBlock2TestConn(t *testing.T, legacy bool) (*Conn, *recordingSession, *legacyACKHandled) {
	t.Helper()
	session := newRecordingSession()
	handled := &legacyACKHandled{}
	cfg := DefaultConfig
	cfg.Errors = func(error) {}
	cfg.BlockwiseEnable = false
	cfg.LegacyACKBlock2Continuation = legacy
	cfg.Handler = func(_ *responsewriter.ResponseWriter[*Conn], r *pool.Message) {
		if bytes.Equal(r.Token(), []byte("barrier")) {
			handled.barrier.Add(1)
			return
		}
		handled.count.Add(1)
	}
	cc := NewConnWithOpts(session, &cfg)
	t.Cleanup(func() {
		_ = session.Close()
	})
	return cc, session, handled
}

// handledAfterBarrier processes a NON request after everything processed so
// far, waits until it is handled and returns the number of other requests
// handled.
func (h *legacyACKHandled) handledAfterBarrier(t *testing.T, cc *Conn) int32 {
	t.Helper()
	want := h.barrier.Load() + 1
	barrier := pool.NewMessage(context.Background())
	barrier.SetType(message.NonConfirmable)
	barrier.SetCode(codes.GET)
	barrier.SetMessageID(0x7000 + want)
	barrier.SetToken([]byte("barrier"))
	wire, err := barrier.MarshalWithEncoder(coder.DefaultCoder)
	require.NoError(t, err)
	require.NoError(t, cc.Process(nil, wire))
	require.Eventually(t, func() bool { return h.barrier.Load() == want }, 5*time.Second, time.Millisecond)
	return h.count.Load()
}

// legacyACKPendingBlock2 registers, as pending under mid, a Confirmable
// message this endpoint sent, and reports through the returned function
// whether an ACK has confirmed it.
func legacyACKPendingBlock2(t *testing.T, cc *Conn, mid int32, msg *pool.Message) func() bool {
	t.Helper()
	var acknowledged atomic.Bool
	pending := &midElement{
		handler: func(*responsewriter.ResponseWriter[*Conn], *pool.Message) {
			acknowledged.Store(true)
		},
		start:              time.Now(),
		acknowledgeTimeout: time.Hour,
	}
	pending.private.msg = msg
	_, loaded := cc.midHandlerContainer.LoadOrStore(mid, pending)
	require.False(t, loaded)
	return acknowledged.Load
}

// legacyACKSentBlock2 returns a Confirmable 2.05 Content block with token and
// the Block2 option block, as a Block2 response or notification is sent.
func legacyACKSentBlock2(cc *Conn, token []byte, block uint32) *pool.Message {
	msg := cc.AcquireMessage(context.Background())
	msg.SetType(message.Confirmable)
	msg.SetCode(codes.Content)
	msg.SetMessageID(1)
	msg.SetToken(token)
	msg.SetOptionUint32(message.Block2, block)
	msg.SetBody(bytes.NewReader(make([]byte, 1024)))
	return msg
}

// An ACK that carries a request is silently ignored (RFC 7252 §4.2). Only with
// LegacyACKBlock2Continuation enabled is the next-block request that go-coap
// v3.9.1 and older send in the ACK of a Confirmable Block2 block processed: it
// must have a Block2 option asking for a later block, no payload and no unknown
// critical option, and acknowledge a pending Confirmable Block2 block with more
// to come, by message ID and token. It confirms that block exactly when it is
// processed.
func TestRequestInAcknowledgementProcessedOnlyAsLegacyBlock2Continuation(t *testing.T) {
	const (
		block1SZX6     = 0x16 // NUM=1, SZX=6
		block0MoreSZX6 = 0x0e // NUM=0, M=1, SZX=6
		block0LastSZX6 = 0x06 // NUM=0, M=0, SZX=6
	)
	token := []byte("transfer")
	sentBlock := func(cc *Conn) *pool.Message { return legacyACKSentBlock2(cc, token, block0MoreSZX6) }
	tests := []struct {
		name            string
		code            codes.Code
		mid             int32
		setup           func(*pool.Message)
		sent            func(*Conn) *pool.Message
		processedLegacy bool
	}{
		{name: "GET next block", code: codes.GET, processedLegacy: true},
		{name: "FETCH next block", code: codes.FETCH, processedLegacy: true},
		{name: "POST next block", code: codes.POST, processedLegacy: true},
		{name: "M bit set", code: codes.GET, setup: func(m *pool.Message) { m.SetOptionUint32(message.Block2, block1SZX6|0x08) }, processedLegacy: true},
		{name: "first block", code: codes.GET, setup: func(m *pool.Message) { m.SetOptionUint32(message.Block2, 0x06) }},
		{name: "with payload", code: codes.POST, setup: func(m *pool.Message) { m.SetBody(bytes.NewReader([]byte("payload"))) }},
		{name: "unknown critical option", code: codes.GET, setup: func(m *pool.Message) { m.SetOptionBytes(message.OptionID(65001), []byte{1}) }},
		{name: "invalid Block2", code: codes.GET, setup: func(m *pool.Message) { m.SetOptionUint32(message.Block2, 0x0f) }},
		{name: "repeated Block2", code: codes.GET, setup: func(m *pool.Message) { m.AddOptionUint32(message.Block2, 0x26) }},
		{name: "no Block2", code: codes.GET, setup: func(m *pool.Message) { m.Remove(message.Block2) }},
		{name: "with Block1", code: codes.POST, setup: func(m *pool.Message) { m.SetOptionUint32(message.Block1, 0x16) }},
		{name: "no pending message with the message ID", code: codes.GET, mid: 2},
		{name: "foreign token", code: codes.GET, setup: func(m *pool.Message) { m.SetToken([]byte("other")) }},
		{name: "pending last block", code: codes.GET, sent: func(cc *Conn) *pool.Message { return legacyACKSentBlock2(cc, token, block0LastSZX6) }},
		{name: "pending response without Block2", code: codes.GET, sent: func(cc *Conn) *pool.Message {
			msg := legacyACKSentBlock2(cc, token, block0MoreSZX6)
			msg.Remove(message.Block2)
			return msg
		}},
		{name: "pending request", code: codes.GET, sent: func(cc *Conn) *pool.Message {
			msg := legacyACKSentBlock2(cc, token, block0MoreSZX6)
			msg.SetCode(codes.GET)
			return msg
		}},
		{name: "pending ping", code: codes.GET, setup: func(m *pool.Message) { m.SetToken(nil) }, sent: func(cc *Conn) *pool.Message {
			msg := cc.AcquireMessage(context.Background())
			msg.SetType(message.Confirmable)
			msg.SetCode(codes.Empty)
			msg.SetMessageID(1)
			return msg
		}},
	}
	for _, legacy := range []bool{false, true} {
		for _, tt := range tests {
			t.Run(fmt.Sprintf("legacy=%v/%s", legacy, tt.name), func(t *testing.T) {
				cc, session, handled := newLegacyACKBlock2TestConn(t, legacy)
				sent := sentBlock
				if tt.sent != nil {
					sent = tt.sent
				}
				acknowledged := legacyACKPendingBlock2(t, cc, 1, sent(cc))
				// An ACK that is not processed must not reach the request
				// monitor either.
				var monitored atomic.Int32
				cc.requestMonitor = func(_ *Conn, r *pool.Message) (bool, error) {
					if !bytes.Equal(r.Token(), []byte("barrier")) {
						monitored.Add(1)
					}
					return false, nil
				}
				mid := tt.mid
				if mid == 0 {
					mid = 1
				}
				req := pool.NewMessage(context.Background())
				req.SetType(message.Acknowledgement)
				req.SetCode(tt.code)
				req.SetMessageID(mid)
				req.SetToken(token)
				req.SetOptionUint32(message.Block2, block1SZX6)
				if tt.setup != nil {
					tt.setup(req)
				}
				wire, err := req.MarshalWithEncoder(coder.DefaultCoder)
				require.NoError(t, err)

				require.NoError(t, cc.Process(nil, wire))
				want := legacy && tt.processedLegacy
				require.Equal(t, want, handled.handledAfterBarrier(t, cc) == 1, "processed")
				require.Equal(t, want, acknowledged(), "the ACK must confirm the pending CON exactly when it is processed")
				require.Equal(t, want, monitored.Load() == 1, "the request monitor must see the ACK exactly when it is processed")
				_, pendingLeft := cc.midHandlerContainer.Load(1)
				require.Equal(t, !want, pendingLeft)
				require.Zero(t, session.writtenCount(), "an ignored ACK must not receive a response")
				if !want {
					return
				}
				// A duplicate of the ACK finds no pending block and is ignored.
				require.NoError(t, cc.Process(nil, wire))
				require.Equal(t, int32(1), handled.handledAfterBarrier(t, cc), "a duplicate ACK must not be processed again")
				require.Equal(t, int32(1), monitored.Load(), "a duplicate ACK must not reach the request monitor")
			})
		}
	}
}

func TestRequestCodeInAcknowledgementIsIgnored(t *testing.T) {
	cc, session := newTestConnWithSession(t)
	processed := false
	cc.requestMonitor = func(*Conn, *pool.Message) (bool, error) {
		processed = true
		return true, nil
	}
	req := pool.NewMessage(context.Background())
	req.SetType(message.Acknowledgement)
	req.SetCode(codes.POST)
	req.SetMessageID(1)
	req.SetToken([]byte("pending"))
	wire, err := req.MarshalWithEncoder(coder.DefaultCoder)
	require.NoError(t, err)

	require.NoError(t, cc.Process(nil, wire))
	require.False(t, processed, "an ACK with a request code must be dropped")
	require.Zero(t, session.writtenCount(), "an invalid ACK must not receive a response")
}

func qControlSessionMessage(typ message.Type, code codes.Code, option message.OptionID) *pool.Message {
	msg := pool.NewMessage(context.Background())
	msg.SetType(typ)
	msg.SetCode(code)
	msg.SetMessageID(1)
	msg.SetToken([]byte("transfer"))
	msg.SetOptionUint32(option, 0)
	return msg
}

// TestQBlockNotificationsForgottenOnDeregistration checks that a GET or a
// FETCH with Observe 1 (a deregistration, RFC 7641 section 3.6) or Observe 0
// (a registration that replaces one with the same token, RFC 7641 section
// 4.1) forgets the notifications sent on its token, and that another Observe
// value does not.
func TestQBlockNotificationsForgottenOnDeregistration(t *testing.T) {
	for _, code := range []codes.Code{codes.GET, codes.FETCH} {
		for _, tc := range []struct {
			observe uint32
			forgets bool
		}{
			{observe: 0, forgets: true},
			{observe: 1, forgets: true},
			{observe: 2, forgets: false},
		} {
			t.Run(fmt.Sprintf("%v/observe %d", code, tc.observe), func(t *testing.T) {
				before := qBlockRetainedNotificationMIDs.Load()
				cc := &Conn{
					session: qContextSession{ctx: context.Background()}, messagePool: pool.New(0, 0),
					qBlockwiseMode: blockwise.QBlockwiseOnly,
				}
				cc.blockWise = blockwise.New(cc, time.Second, func(error) {}, nil)
				defer cc.closeQBlocks()
				notification := cc.AcquireMessage(context.Background())
				defer cc.ReleaseMessage(notification)
				notification.SetCode(codes.Content)
				notification.SetType(message.NonConfirmable)
				notification.SetMessageID(100)
				notification.SetToken([]byte("observe"))
				notification.SetObserve(10)
				notification.SetOptionUint32(message.QBlock2, 0)
				rememberQNotification(t, cc, notification)
				require.Equal(t, before+1, qBlockRetainedNotificationMIDs.Load())

				request := cc.AcquireMessage(context.Background())
				defer cc.ReleaseMessage(request)
				request.SetCode(code)
				request.SetToken([]byte("observe"))
				request.SetObserve(tc.observe)
				cc.forgetQNotificationsOnObserveRequest(request)
				if !tc.forgets {
					require.Equal(t, before+1, qBlockRetainedNotificationMIDs.Load())
					require.Len(t, cc.qNotifications.byMID, 1)
					return
				}
				require.Equal(t, before, qBlockRetainedNotificationMIDs.Load())
				require.Empty(t, cc.qNotifications.byMID)
			})
		}
	}
}

// TestQBlockNotificationsForgottenOnFirstDeregistrationPayload checks that
// of a deregistration sent in several Q-Block1 payloads only the first one,
// with the token of the observation, forgets the notifications: the later
// ones are not searched for.
func TestQBlockNotificationsForgottenOnFirstDeregistrationPayload(t *testing.T) {
	cc := &Conn{
		session: qContextSession{ctx: context.Background()}, messagePool: pool.New(0, 0),
		qBlockwiseMode: blockwise.QBlockwiseOnly,
	}
	cc.blockWise = blockwise.New(cc, time.Second, func(error) {}, nil)
	defer cc.closeQBlocks()
	notification := cc.AcquireMessage(context.Background())
	defer cc.ReleaseMessage(notification)
	notification.SetCode(codes.Content)
	notification.SetType(message.NonConfirmable)
	notification.SetMessageID(100)
	notification.SetToken([]byte("observe"))
	notification.SetObserve(10)
	notification.SetOptionUint32(message.QBlock2, 0)
	rememberQNotification(t, cc, notification)

	payload := func(num int64) *pool.Message {
		value, err := blockwise.EncodeQBlockOption(blockwise.SZX16, num, true)
		require.NoError(t, err)
		msg := cc.AcquireMessage(context.Background())
		msg.SetCode(codes.FETCH)
		msg.SetToken([]byte("observe"))
		msg.SetObserve(1)
		msg.SetOptionUint32(message.QBlock1, value)
		return msg
	}
	later := payload(1)
	defer cc.ReleaseMessage(later)
	cc.forgetQNotificationsOnObserveRequest(later)
	require.Len(t, cc.qNotifications.byMID, 1)

	first := payload(0)
	defer cc.ReleaseMessage(first)
	cc.forgetQNotificationsOnObserveRequest(first)
	require.Empty(t, cc.qNotifications.byMID)
}

func TestQBlockBodyWithAnEmptyRequestTagIsCharged(t *testing.T) {
	cc := &Conn{session: qContextSession{ctx: context.Background()}}
	msg := pool.NewMessage(context.Background())
	msg.SetCode(codes.PUT)
	msg.SetType(message.NonConfirmable)
	msg.SetOptionUint32(message.QBlock1, 8)
	msg.SetOptionUint32(message.Size1, 1024)
	require.NoError(t, msg.SetRequestTag([]byte{}))
	require.NoError(t, cc.qBlockProbeRate(msg))
	require.Greater(t, time.Until(cc.qBodyNotBefore), time.Second,
		"RFC 9175 allows an empty Request-Tag: its first body is charged")
}

func TestQBlockBodyOutsideAnExchangeIsChargedEachTime(t *testing.T) {
	cc := &Conn{session: qContextSession{ctx: context.Background()}}
	msg := pool.NewMessage(context.Background())
	msg.SetCode(codes.PUT)
	msg.SetType(message.NonConfirmable)
	msg.SetToken([]byte("untracked"))
	msg.SetOptionUint32(message.QBlock1, 8)
	msg.SetOptionUint32(message.Size1, 1024)
	require.NoError(t, msg.SetRequestTag([]byte("tag")))
	require.NoError(t, cc.qBlockProbeRate(msg))
	canceled, cancel := context.WithCancel(context.Background())
	cancel()
	msg.SetContext(canceled)
	require.ErrorIs(t, cc.qBlockProbeRate(msg), context.Canceled,
		"a first payload sent outside an exchange cannot be told apart from a new body")
}

func TestQBlockBodyReusingARequestTagIsChargedAgain(t *testing.T) {
	cc := &Conn{session: qContextSession{ctx: context.Background()}}
	body := func(token string) *pool.Message {
		msg := pool.NewMessage(context.Background())
		msg.SetCode(codes.PUT)
		msg.SetType(message.NonConfirmable)
		msg.SetToken([]byte(token))
		msg.SetOptionUint32(message.QBlock1, 8)
		msg.SetOptionUint32(message.Size1, 1024)
		require.NoError(t, msg.SetRequestTag([]byte{}))
		return msg
	}
	first, err := cc.OpenQBlockExchange(context.Background(), []byte("first"))
	require.NoError(t, err)
	require.NoError(t, cc.qBlockProbeRate(body("first")))
	require.NoError(t, cc.qBlockProbeRate(body("first")), "a retransmitted NUM0 is not a new body")
	first.Close()

	second, err := cc.OpenQBlockExchange(context.Background(), []byte("second"))
	require.NoError(t, err)
	defer second.Close()
	canceled, cancel := context.WithCancel(context.Background())
	cancel()
	msg := body("second")
	msg.SetContext(canceled)
	require.ErrorIs(t, cc.qBlockProbeRate(msg), context.Canceled,
		"a later body that reuses the Request-Tag waits for the probing rate")
}

func TestQBlockChargedBodyIsNotChargedAgainAfterAnotherBody(t *testing.T) {
	cc := &Conn{session: qContextSession{ctx: context.Background()}}
	body := func(token string, ctx context.Context) *pool.Message {
		msg := pool.NewMessage(ctx)
		msg.SetCode(codes.FETCH)
		msg.SetType(message.NonConfirmable)
		msg.SetToken([]byte(token))
		msg.SetOptionUint32(message.QBlock1, 8)
		msg.SetOptionUint32(message.QBlock2, 0)
		msg.SetOptionUint32(message.Size1, 1024)
		msg.SetBody(bytes.NewReader([]byte("body")))
		require.NoError(t, msg.SetRequestTag([]byte(token)))
		return msg
	}
	first, err := cc.OpenQBlockExchange(context.Background(), []byte("first"))
	require.NoError(t, err)
	defer first.Close()
	require.NoError(t, cc.qBlockProbeRate(body("first", context.Background())))
	cc.qBlockPeerProgress()
	second, err := cc.OpenQBlockExchange(context.Background(), []byte("second"))
	require.NoError(t, err)
	defer second.Close()
	require.NoError(t, cc.qBlockProbeRate(body("second", context.Background())))

	canceled, cancel := context.WithCancel(context.Background())
	cancel()
	require.NoError(t, cc.qBlockProbeRate(body("first", canceled)),
		"a retransmitted NUM0 of a charged body does not wait behind a later body")
}

func newUnprotectedQBlockError(cc *Conn, token message.Token, observe bool) *pool.Message {
	msg := cc.AcquireMessage(oscore.ContextWithUnprotectedProcessingError(context.Background()))
	msg.SetCode(codes.Unauthorized)
	msg.SetToken(token)
	if observe {
		msg.SetObserve(1<<23 - 1)
	}
	return msg
}

func TestQBlockNextNotificationSkipsUnprotectedError(t *testing.T) {
	for _, observe := range []bool{false, true} {
		t.Run(fmt.Sprintf("observe=%t", observe), func(t *testing.T) {
			cc, _ := newTestConnWithSession(t)
			token := message.Token("observe")
			exchange, err := cc.OpenQBlockExchange(context.Background(), token)
			require.NoError(t, err)
			defer exchange.Close()
			route, ok := exchange.(*qBlockRoute)
			require.True(t, ok)

			unprotected := newUnprotectedQBlockError(cc, token, observe)
			defer cc.ReleaseMessage(unprotected)
			require.NoError(t, route.enqueueCopy(unprotected))
			notification := cc.AcquireMessage(context.Background())
			defer cc.ReleaseMessage(notification)
			notification.SetCode(codes.Content)
			notification.SetToken(token)
			notification.SetObserve(11)
			require.NoError(t, route.enqueueCopy(notification))

			next, err := cc.nextQBlockNotification(token, exchange, qBlockNotificationSequence{observe: 10, lastEvent: time.Now()})
			require.NoError(t, err)
			defer cc.ReleaseMessage(next)
			require.Equal(t, codes.Content, next.Code(), "an unprotected error must not be taken for the next notification")
		})
	}
}

func TestQBlockObservationUnprotectedErrorKeepsSequence(t *testing.T) {
	cc, _ := newTestConnWithSession(t)
	token := message.Token("observe")
	req := cc.AcquireMessage(context.Background())
	defer cc.ReleaseMessage(req)
	req.SetCode(codes.GET)
	req.SetToken(token)
	exchange, err := cc.OpenQBlockExchange(context.Background(), token)
	require.NoError(t, err)
	exchange.Close()
	sequence := qBlockNotificationSequence{observe: 10, authenticated: 5, hasAuthenticated: true, lastEvent: time.Now()}

	_, got, keepRunning := cc.advanceQBlockObservation(req, blockwise.SZX1024, exchange, newUnprotectedQBlockError(cc, token, true), sequence)
	require.False(t, keepRunning)
	require.Equal(t, sequence, got, "an unprotected error must not change the order of notifications")
}

func TestQBlockUnauthenticatedResponseStartsNoNotificationTransfer(t *testing.T) {
	cc, _ := newTestConnWithSession(t)
	cc.qBlockwiseMode = blockwise.QBlockwiseOnly
	cc.blockWise = blockwise.New(cc, time.Second, func(error) {}, nil)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	req, err := cc.NewObserveRequest(ctx, "/q")
	require.NoError(t, err)
	defer cc.ReleaseMessage(req)
	option, err := blockwise.EncodeQBlockOption(blockwise.SZX1024, 0, false)
	require.NoError(t, err)
	req.SetOptionUint32(message.QBlock2, option)
	req.SetType(message.NonConfirmable)
	var callbacks atomic.Int32
	registered := make(chan error, 1)
	go func() {
		_, observeErr := cc.observationHandler.NewObservation(req, func(*pool.Message) { callbacks.Add(1) })
		registered <- observeErr
	}()
	require.Eventually(t, func() bool {
		registration, ok := cc.observationHandler.GetObservationRequest(req.Token())
		if ok {
			cc.ReleaseMessage(registration)
		}
		return ok
	}, 5*time.Second, time.Millisecond)
	accepted := cc.AcquireMessage(ctx)
	defer cc.ReleaseMessage(accepted)
	accepted.SetCode(codes.Content)
	accepted.SetToken(req.Token())
	accepted.SetObserve(2)
	require.True(t, cc.observationHandler.HandleNotification(accepted))
	require.NoError(t, <-registered)
	require.Equal(t, int32(1), callbacks.Load())

	forged := newUnprotectedQBlockError(cc, req.Token(), true)
	defer cc.ReleaseMessage(forged)
	forged.SetOptionUint32(message.QBlock2, option)
	require.False(t, cc.startQBlockNotification(forged),
		"an unprotected OSCORE error must not start a Q-Block2 notification transfer")

	// Nor does a response that Outer Block-wise has not verified yet.
	_, protected, _ := newOSCOREControlMessageTestConn(t)
	cc.oscoreProcessor, cc.oscoreOuterBlockwise = protected.oscoreProcessor, true
	unverified := cc.AcquireMessage(ctx)
	defer cc.ReleaseMessage(unverified)
	unverified.SetCode(codes.Content)
	unverified.SetToken(req.Token())
	unverified.SetObserve(3)
	unverified.SetOptionBytes(message.OSCORE, nil)
	unverified.SetOptionUint32(message.QBlock2, option)
	require.False(t, cc.startQBlockNotification(unverified),
		"only an inner Q-Block2 option of a verified response counts")
}

// The debug log of an unprotected OSCORE error that a full route gave up is
// written without the route's mutex: a debug callback may close the route.
func TestQBlockRouteFullOfUnprotectedErrorsDebugsWithoutTheRouteLock(t *testing.T) {
	cc, _ := newTestConnWithSession(t)
	token := message.Token("observe")
	exchange, err := cc.OpenQBlockExchange(context.Background(), token)
	require.NoError(t, err)
	route, ok := exchange.(*qBlockRoute)
	require.True(t, ok)
	var debugged atomic.Int32
	cc.debug = func(string, ...any) {
		debugged.Add(1)
		cc.CancelObservation(token)
	}
	var reported atomic.Int32
	cc.errors = func(error) { reported.Add(1) }

	done := make(chan struct{})
	var routed atomic.Int64
	go func() {
		defer close(done)
		for range route.messageLimit + 1 {
			unprotected := newUnprotectedQBlockError(cc, token, false)
			if cc.routeQBlockResponse(unprotected) {
				routed.Add(1)
			}
			cc.ReleaseMessage(unprotected)
		}
	}()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		// The route stays locked: it is not closed.
		require.FailNow(t, "the debug callback deadlocked with the route")
	}
	exchange.Close()
	require.Equal(t, route.messageLimit+1, routed.Load())
	require.Positive(t, debugged.Load(), "the given-up error must be logged for debugging")
	require.Zero(t, reported.Load(), "the given-up error must not be reported")
}

// By default an ignored ACK carrying a Block2 request is reported through the
// debug log with a reference to the option that accepts it.
func TestRequestInAcknowledgementIgnoredIsLogged(t *testing.T) {
	session := newRecordingSession()
	t.Cleanup(func() { _ = session.Close() })
	var mu sync.Mutex
	var logged []string
	cfg := DefaultConfig
	cfg.Errors = func(error) {}
	cfg.Debug = func(format string, args ...any) {
		mu.Lock()
		defer mu.Unlock()
		logged = append(logged, fmt.Sprintf(format, args...))
	}
	cc := NewConnWithOpts(session, &cfg)
	req := pool.NewMessage(context.Background())
	req.SetType(message.Acknowledgement)
	req.SetCode(codes.GET)
	req.SetMessageID(1)
	req.SetToken([]byte("transfer"))
	req.SetOptionUint32(message.Block2, 0x16)
	wire, err := req.MarshalWithEncoder(coder.DefaultCoder)
	require.NoError(t, err)
	require.NoError(t, cc.Process(nil, wire))
	mu.Lock()
	defer mu.Unlock()
	require.Condition(t, func() bool {
		for _, l := range logged {
			if strings.Contains(l, "WithLegacyACKBlock2Continuation") {
				return true
			}
		}
		return false
	}, "logged: %v", logged)
}

// A legacy ACK Block2 continuation that the request monitor drops is not
// processed and does not confirm the pending block, which stays pending; the
// same ACK, once the monitor keeps it, claims the block.
func TestLegacyACKBlock2ContinuationDroppedByMonitorLeavesBlockPending(t *testing.T) {
	cc, _, handled := newLegacyACKBlock2TestConn(t, true)
	token := []byte("transfer")
	acknowledged := legacyACKPendingBlock2(t, cc, 1, legacyACKSentBlock2(cc, token, 0x0e))
	var drop atomic.Bool
	drop.Store(true)
	cc.requestMonitor = func(*Conn, *pool.Message) (bool, error) {
		return drop.Load(), nil
	}
	req := pool.NewMessage(context.Background())
	req.SetType(message.Acknowledgement)
	req.SetCode(codes.GET)
	req.SetMessageID(1)
	req.SetToken(token)
	req.SetOptionUint32(message.Block2, 0x16)
	wire, err := req.MarshalWithEncoder(coder.DefaultCoder)
	require.NoError(t, err)

	require.NoError(t, cc.Process(nil, wire))
	drop.Store(false)
	require.Zero(t, handled.handledAfterBarrier(t, cc))
	require.False(t, acknowledged(), "a dropped ACK must not confirm the pending block")
	_, pending := cc.midHandlerContainer.Load(1)
	require.True(t, pending, "a dropped ACK must leave the block pending")

	require.NoError(t, cc.Process(nil, wire))
	require.Equal(t, int32(1), handled.handledAfterBarrier(t, cc))
	require.True(t, acknowledged())
	_, pending = cc.midHandlerContainer.Load(1)
	require.False(t, pending)
}

// The Q-Block route of an observation stays open for a while after the
// observation has ended: until CancelObservation closes it. A response with
// the token that arrives meanwhile may answer a later registration with the
// same token: the route does not take it, so it reaches that registration.
func TestQBlockRouteOfEndedObservationDoesNotTakeLaterResponse(t *testing.T) {
	cc, session := newTestConnWithSession(t)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	token := message.Token("q-route")
	register := func(accept func(*pool.Message)) error {
		req, err := cc.NewObserveRequest(ctx, "/q")
		require.NoError(t, err)
		defer cc.ReleaseMessage(req)
		req.SetType(message.NonConfirmable)
		req.SetToken(token)
		written := session.writtenCount()
		registered := make(chan error, 1)
		go func() {
			_, observeErr := cc.DoObserve(req, func(*pool.Message) {})
			registered <- observeErr
		}()
		require.Eventually(t, func() bool { return session.writtenCount() > written }, 5*time.Second, time.Millisecond)
		accepted := cc.AcquireMessage(ctx)
		defer cc.ReleaseMessage(accepted)
		accepted.SetCode(codes.Content)
		accepted.SetType(message.NonConfirmable)
		accepted.SetToken(token)
		accepted.SetObserve(1)
		accepted.SetBody(bytes.NewReader([]byte("registered")))
		accept(accepted)
		select {
		case err = <-registered:
			return err
		case <-time.After(time.Second):
			return errors.New("the registration got no response")
		}
	}
	require.NoError(t, register(func(accepted *pool.Message) {
		require.True(t, cc.observationHandler.HandleNotification(accepted))
	}))
	ended, ok := cc.observationHandler.GetObservationByToken(token)
	require.True(t, ok)
	require.True(t, cc.observationHandler.ForgetObservation(token))
	// The route of the observation that ended is still open.
	route, err := cc.openQBlockExchange(ctx, token, ended, true)
	require.NoError(t, err)
	defer route.Close()

	require.NoError(t, register(func(accepted *pool.Message) {
		w := responsewriter.New(cc.AcquireMessage(ctx), cc)
		defer cc.ReleaseMessage(w.Message())
		cc.handle(w, accepted)
	}), "the route of the ended observation must not take the response to the later registration")
	select {
	case <-route.done:
	default:
		require.Fail(t, "the route of the ended observation is closed")
	}
}

// qTestObservation is an observation instance (see observationinstance) that
// ends when its ended flag is set.
type qTestObservation struct {
	ended atomic.Bool
}

func (o *qTestObservation) Canceled() bool { return o.ended.Load() }

// An observation that ended frees its token, and a later observation or
// request may open a Q-Block route with it before the end of the earlier
// observation is released: that release closes only the route of the ended
// observation, not the route that reuses the token.
func TestQBlockEndOfObservationKeepsRouteThatReusesToken(t *testing.T) {
	for _, tc := range []struct {
		name  string
		later any
	}{
		{name: "later observation", later: &qTestObservation{}},
		{name: "request"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cc := &Conn{session: qContextSession{ctx: context.Background()}, messagePool: pool.New(0, 0)}
			cc.Client = netclient.New[*Conn](cc, nil, message.GetToken, nil)
			token := message.Token("observe")
			earlier := &qTestObservation{}
			_, err := cc.openQBlockExchange(context.Background(), token, earlier, true)
			require.NoError(t, err)
			earlier.ended.Store(true)

			// A response with the token, which the route of the ended
			// observation does not take, closes that route.
			resp := cc.AcquireMessage(context.Background())
			resp.SetCode(codes.Content)
			resp.SetToken(token)
			require.False(t, cc.routeQBlockResponse(resp))
			cc.ReleaseMessage(resp)
			require.Empty(t, cc.qRoutes)

			later, err := cc.openQBlockExchange(context.Background(), token, tc.later, true)
			require.NoError(t, err)
			cc.CancelObservationInstance(token, earlier)
			select {
			case <-later.done:
				require.FailNow(t, "the end of the earlier observation closed the route that reuses its token")
			default:
			}
			require.Same(t, later, cc.qRoutes[string(token)])

			if tc.later != nil {
				// The end of the later observation closes its own route.
				cc.CancelObservationInstance(token, tc.later)
			} else {
				later.Close()
			}
			require.Empty(t, cc.qRoutes)
			require.Zero(t, cc.qActiveRoutes)
		})
	}
}

// A response on the token of an observation's route with a valid RFC 7959
// Block2 goes to the legacy reassembly, and still records the progress of the
// peer; one with an invalid Block2 stays on the route, which rejects it, and
// so does an unprotected OSCORE error, which the route ignores.
func TestQBlockObservationRouteLegacyBlock2(t *testing.T) {
	for _, tc := range []struct {
		name        string
		block2      [][]byte
		unprotected bool
		legacy      bool
	}{
		{name: "valid", block2: [][]byte{{0x0e}}, legacy: true},
		{name: "unprotected OSCORE error", block2: [][]byte{{0x0e}}, unprotected: true},
		{name: "longer than 3 bytes", block2: [][]byte{{0, 0, 0, 0, 0x08}}},
		{name: "repeated", block2: [][]byte{{0x06}, {0x16}}},
		{name: "reserved SZX", block2: [][]byte{{0x07}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cc := newQRouteContextConn(t)
			token := message.Token("observe")
			route, err := cc.openQBlockExchange(context.Background(), token, nil, true)
			require.NoError(t, err)
			defer route.Close()
			ctx := context.Background()
			code := codes.Content
			if tc.unprotected {
				ctx = oscore.ContextWithUnprotectedProcessingError(ctx)
				code = codes.BadOption
			}
			msg := pool.NewMessage(ctx)
			msg.SetCode(code)
			msg.SetToken(token)
			msg.SetObserve(4)
			for _, value := range tc.block2 {
				msg.AddOptionBytes(message.Block2, value)
			}
			require.Equal(t, !tc.legacy, cc.routeQBlockResponse(msg))
			cc.qRateMu.Lock()
			progressed := cc.qPeerProgress > 0
			cc.qRateMu.Unlock()
			require.True(t, progressed, "a response is progress of the peer")
		})
	}
}

// With OSCORE outer blockwise a response with Block2 reaches the routing
// before OSCORE processing (see processIncomingOSCOREMessage). On the token of
// an observation's route that requires an OSCORE response, one without the
// OSCORE option is not authenticated: it stays on the route and must not
// start a legacy reassembly. A protected one, or one already processed, goes
// to the legacy reassembly.
func TestQBlockObservationRouteLegacyBlock2OuterBlockwise(t *testing.T) {
	securityContext, err := oscore.NewContext(oscore.ContextConfig{
		UnsafeVolatileSenderSequence: true,
		AcceptReplayStateLoss:        true,
		MasterSecret:                 []byte("Q-Block outer blockwise routing"),
		SenderID:                     []byte("client"),
		RecipientID:                  []byte("server"),
	})
	require.NoError(t, err)
	processor, err := oscore.NewProcessor(oscore.ProcessorConfig{Contexts: []*oscore.Context{securityContext}})
	require.NoError(t, err)
	for _, tc := range []struct {
		name      string
		protected bool
		processed bool
		legacy    bool
	}{
		{name: "unprotected"},
		{name: "protected", protected: true, legacy: true},
		{name: "processed", processed: true, legacy: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cc := newQRouteContextConn(t)
			cc.oscoreProcessor = processor
			cc.oscoreOuterBlockwise = true
			token := message.Token("observe")
			cc.oscoreExchanges = map[string]udpOSCOREExchange{string(token): {observe: true}}
			route, err := cc.openQBlockExchange(context.Background(), token, nil, true)
			require.NoError(t, err)
			defer route.Close()
			ctx := context.Background()
			if tc.processed {
				ctx = context.WithValue(ctx, oscoreResponseAlreadyProcessedContextKey{}, &Conn{})
			}
			msg := pool.NewMessage(ctx)
			msg.SetCode(codes.Content)
			msg.SetToken(token)
			msg.SetObserve(4)
			msg.SetOptionUint32(message.Block2, 0x0e)
			if tc.protected {
				msg.AddOptionBytes(message.OSCORE, []byte{0x09, 0x01})
			}
			require.Equal(t, !tc.legacy, cc.routeQBlockResponse(msg))
		})
	}
}

func TestQBlock2PayloadWithCode408IsNotChargedAsControl(t *testing.T) {
	msg := pool.NewMessage(context.Background())
	msg.SetCode(codes.RequestEntityIncomplete)
	msg.SetType(message.NonConfirmable)
	msg.SetMessageID(123)
	msg.SetContentFormat(message.AppMissingBlocksCBORSeq)
	msg.SetOptionUint32(message.QBlock1, 8)
	msg.SetBody(bytes.NewReader([]byte{0}))
	control, _, charge, err := qBlockRateIdentity(msg)
	require.NoError(t, err)
	require.True(t, control, "the missing-payload report stays a control")
	require.True(t, charge)

	// A handler chooses the code and may set these options; Q-Block2 alone
	// marks a payload of a response body.
	msg.SetOptionUint32(message.QBlock2, 24)
	_, _, charge, err = qBlockRateIdentity(msg)
	require.NoError(t, err)
	require.False(t, charge, "a body payload with the options of a report is not charged")
	msg.Remove(message.QBlock1)
	msg.SetContentFormat(message.TextPlain)
	_, _, charge, err = qBlockRateIdentity(msg)
	require.NoError(t, err)
	require.False(t, charge, "a body payload with code 4.08 is not charged")
}
