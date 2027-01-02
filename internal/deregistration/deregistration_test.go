package deregistration

import (
	"context"
	"testing"

	"github.com/plgd-dev/go-coap/v3/message"
	"github.com/plgd-dev/go-coap/v3/message/codes"
	"github.com/plgd-dev/go-coap/v3/message/pool"
	coapSync "github.com/plgd-dev/go-coap/v3/pkg/sync"
	"github.com/stretchr/testify/require"
)

func newMessage(token string, observe int, typ message.Type, matched bool) *pool.Message {
	msg := pool.NewMessage(context.Background())
	msg.SetCode(codes.GET)
	msg.SetToken([]byte(token))
	if observe >= 0 {
		msg.SetObserve(uint32(observe))
	}
	msg.SetType(typ)
	msg.SetMatchedByMessageID(matched)
	return msg
}

func TestIsRequest(t *testing.T) {
	require.True(t, IsRequest(newMessage("t", 1, message.Confirmable, false)))
	require.False(t, IsRequest(newMessage("t", 0, message.Confirmable, false)))
	require.False(t, IsRequest(newMessage("t", -1, message.Confirmable, false)))
	require.False(t, IsRequest(newMessage("", 1, message.Confirmable, false)))
	require.True(t, IsReceivedRequest(newMessage("", 1, message.Confirmable, false)))
	notification := newMessage("t", 1, message.Confirmable, false)
	notification.SetCode(codes.Content)
	require.False(t, IsRequest(notification))
}

var responseCases = []struct {
	name     string
	response *pool.Message
	late     bool
}{
	{name: "without Observe", response: newMessage("t", -1, message.NonConfirmable, false)},
	{name: "piggybacked with Observe", response: newMessage("t", 5, message.Acknowledgement, true)},
	// Reassembled by block-wise transfer: matched by its first block, with
	// the type of its last block.
	{name: "reassembled from a piggybacked first block", response: newMessage("t", 5, message.Confirmable, true)},
	{name: "unmatched ACK with Observe", response: newMessage("t", 5, message.Acknowledgement, false), late: true},
	{name: "CON with Observe", response: newMessage("t", 5, message.Confirmable, false), late: true},
	{name: "NON with Observe", response: newMessage("t", 5, message.NonConfirmable, false), late: true},
	// TCP messages have no type and are never matched by message ID.
	{name: "TCP with Observe", response: newMessage("t", 5, message.Unset, false), late: true},
}

func TestIsLateNotification(t *testing.T) {
	for _, tt := range responseCases {
		t.Run(tt.name, func(t *testing.T) {
			require.Equal(t, tt.late, IsLateNotification(newMessage("t", 1, message.Confirmable, false), tt.response))
			require.False(t, IsLateNotification(newMessage("t", 0, message.Confirmable, false), tt.response), "not a deregistration")
		})
	}
}

func TestIsRegistration(t *testing.T) {
	for _, tt := range []struct {
		name    string
		code    codes.Code
		observe int
		want    bool
	}{
		{name: "registration", code: codes.GET, observe: 0, want: true},
		{name: "deregistration", code: codes.GET, observe: 1},
		{name: "request without Observe", code: codes.GET, observe: -1},
		{name: "notification with Observe 0", code: codes.Content, observe: 0},
	} {
		t.Run(tt.name, func(t *testing.T) {
			msg := newMessage("t", tt.observe, message.Confirmable, false)
			msg.SetCode(tt.code)
			require.Equal(t, tt.want, IsRegistration(msg))
		})
	}
}

// A response to a registration never answers a deregistration, with or
// without Observe.
func TestAnswerToRegistrationIsLateNotification(t *testing.T) {
	for _, observe := range []int{-1, 5} {
		response := newMessage("t", observe, message.Acknowledgement, true)
		response.SetAnswersRegistration(true)
		require.True(t, IsLateNotification(newMessage("t", 1, message.Confirmable, false), response))
		require.False(t, IsLateNotification(newMessage("t", 0, message.Confirmable, false), response))
	}
}

func TestTrackerIsLateNotification(t *testing.T) {
	for _, tt := range responseCases {
		t.Run(tt.name, func(t *testing.T) {
			tracker := NewTracker()
			require.False(t, tracker.IsLateNotification(tt.response))
			done := tracker.Start(newMessage("t", 1, message.Confirmable, false))
			require.Equal(t, tt.late, tracker.IsLateNotification(tt.response))
			require.False(t, tracker.IsLateNotification(newMessage("other", 5, message.NonConfirmable, false)))
			require.False(t, tracker.IsLateNotification(newMessage("", 5, message.NonConfirmable, false)))
			done()
			require.False(t, tracker.IsLateNotification(tt.response))
		})
	}
}

func TestTrackerIgnoresOtherRequests(t *testing.T) {
	tracker := NewTracker()
	done := tracker.Start(newMessage("t", 0, message.Confirmable, false))
	defer done()
	require.False(t, tracker.IsLateNotification(newMessage("t", 5, message.NonConfirmable, false)))
}

func TestTrackerKeepsEachDeregistrationOfAToken(t *testing.T) {
	tracker := NewTracker()
	notification := newMessage("t", 5, message.NonConfirmable, false)
	doneFirst := tracker.Start(newMessage("t", 1, message.Confirmable, false))
	doneSecond := tracker.Start(newMessage("t", 1, message.Confirmable, false))
	doneFirst()
	require.True(t, tracker.IsLateNotification(notification), "the second deregistration is still in flight")
	doneSecond()
	require.False(t, tracker.IsLateNotification(notification))
}

func TestLoadResponseHandler(t *testing.T) {
	tracker := NewTracker()
	handlers := coapSync.NewMap[string, string]()
	deregistration := newMessage("t", 1, message.Confirmable, false)
	notification := newMessage("t", 5, message.NonConfirmable, false)
	response := newMessage("t", -1, message.Acknowledgement, true)

	_, ok := LoadResponseHandler(tracker, handlers, response, true)
	require.False(t, ok, "no handler")

	// As in doInternal: the deregistration is recorded before its handler.
	done := tracker.Start(deregistration)
	defer done()
	handlers.Store(string(deregistration.Token()), "deregistration")

	_, ok = LoadResponseHandler(tracker, handlers, notification, true)
	require.False(t, ok, "a late notification must not take the handler")
	_, ok = handlers.Load(string(deregistration.Token()))
	require.True(t, ok, "a late notification must not remove the handler")

	handler, ok := LoadResponseHandler(tracker, handlers, response, false)
	require.True(t, ok)
	require.Equal(t, "deregistration", handler)
	_, ok = handlers.Load(string(deregistration.Token()))
	require.True(t, ok, "kept without remove")

	handler, ok = LoadResponseHandler(tracker, handlers, response, true)
	require.True(t, ok)
	require.Equal(t, "deregistration", handler)
	_, ok = handlers.Load(string(deregistration.Token()))
	require.False(t, ok, "removed with remove")
}
