package deregistration

import (
	"context"
	"testing"

	"github.com/plgd-dev/go-coap/v3/message"
	"github.com/plgd-dev/go-coap/v3/message/pool"
	coapSync "github.com/plgd-dev/go-coap/v3/pkg/sync"
	"github.com/stretchr/testify/require"
)

func newMessage(token string, observe int, typ message.Type, messageID int32) *pool.Message {
	msg := pool.NewMessage(context.Background())
	msg.SetToken([]byte(token))
	if observe >= 0 {
		msg.SetObserve(uint32(observe))
	}
	msg.SetType(typ)
	msg.SetMessageID(messageID)
	return msg
}

func TestIsRequest(t *testing.T) {
	require.True(t, IsRequest(newMessage("t", 1, message.Confirmable, 1)))
	require.False(t, IsRequest(newMessage("t", 0, message.Confirmable, 1)))
	require.False(t, IsRequest(newMessage("t", -1, message.Confirmable, 1)))
	require.False(t, IsRequest(newMessage("", 1, message.Confirmable, 1)))
}

func TestIsLateNotification(t *testing.T) {
	deregistration := newMessage("t", 1, message.Confirmable, 7)
	require.False(t, IsLateNotification(deregistration, newMessage("t", -1, message.Confirmable, 9)))
	require.False(t, IsLateNotification(deregistration, newMessage("t", 5, message.Acknowledgement, 9)),
		"an acknowledgement of a request for a further block answers the deregistration")
	require.True(t, IsLateNotification(deregistration, newMessage("t", 5, message.Confirmable, 9)))
	require.True(t, IsLateNotification(deregistration, newMessage("t", 5, message.NonConfirmable, 9)))
	require.True(t, IsLateNotification(newMessage("t", 1, message.Unset, 0), newMessage("t", 5, message.Unset, 0)))
	require.False(t, IsLateNotification(newMessage("t", 0, message.Confirmable, 7), newMessage("t", 5, message.Confirmable, 9)),
		"not a deregistration")
}

func TestTrackerIsLateNotification(t *testing.T) {
	for _, tt := range []struct {
		name     string
		request  *pool.Message
		response *pool.Message
		late     bool
	}{
		{name: "without Observe", request: newMessage("t", 1, message.Confirmable, 7), response: newMessage("t", -1, message.Acknowledgement, 7)},
		{name: "piggybacked with Observe", request: newMessage("t", 1, message.Confirmable, 7), response: newMessage("t", 5, message.Acknowledgement, 7)},
		{name: "reassembled by block-wise transfer", request: newMessage("t", 1, message.Confirmable, 7), response: newMessage("t", 5, message.Acknowledgement, -1)},
		{name: "ACK with another message ID", request: newMessage("t", 1, message.Confirmable, 7), response: newMessage("t", 5, message.Acknowledgement, 8), late: true},
		{name: "ACK to a NON request", request: newMessage("t", 1, message.NonConfirmable, 7), response: newMessage("t", 5, message.Acknowledgement, 7), late: true},
		{name: "CON with Observe", request: newMessage("t", 1, message.Confirmable, 7), response: newMessage("t", 5, message.Confirmable, 7), late: true},
		{name: "NON with Observe", request: newMessage("t", 1, message.Confirmable, 7), response: newMessage("t", 5, message.NonConfirmable, 9), late: true},
		// TCP messages have no type.
		{name: "TCP with Observe", request: newMessage("t", 1, message.Unset, 0), response: newMessage("t", 5, message.Unset, 0), late: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			tracker := NewTracker()
			require.False(t, tracker.IsLateNotification(tt.response))
			done := tracker.Start(tt.request)
			require.Equal(t, tt.late, tracker.IsLateNotification(tt.response))
			require.False(t, tracker.IsLateNotification(newMessage("other", 5, message.NonConfirmable, 9)))
			require.False(t, tracker.IsLateNotification(newMessage("", 5, message.NonConfirmable, 9)))
			done()
			require.False(t, tracker.IsLateNotification(tt.response))
		})
	}
}

func TestTrackerIgnoresOtherRequests(t *testing.T) {
	tracker := NewTracker()
	done := tracker.Start(newMessage("t", 0, message.Confirmable, 7))
	defer done()
	require.False(t, tracker.IsLateNotification(newMessage("t", 5, message.NonConfirmable, 9)))
}

func TestTrackerKeepsEachDeregistrationOfAToken(t *testing.T) {
	tracker := NewTracker()
	notification := newMessage("t", 5, message.NonConfirmable, 9)
	doneFirst := tracker.Start(newMessage("t", 1, message.Confirmable, 7))
	doneSecond := tracker.Start(newMessage("t", 1, message.Confirmable, 8))
	require.False(t, tracker.IsLateNotification(newMessage("t", 5, message.Acknowledgement, 7)))
	require.False(t, tracker.IsLateNotification(newMessage("t", 5, message.Acknowledgement, 8)))

	doneFirst()
	require.True(t, tracker.IsLateNotification(notification), "the second deregistration is still in flight")
	require.True(t, tracker.IsLateNotification(newMessage("t", 5, message.Acknowledgement, 7)))
	require.False(t, tracker.IsLateNotification(newMessage("t", 5, message.Acknowledgement, 8)))
	doneSecond()
	require.False(t, tracker.IsLateNotification(notification))
}

func TestLoadResponseHandler(t *testing.T) {
	tracker := NewTracker()
	handlers := coapSync.NewMap[uint64, string]()
	deregistration := newMessage("t", 1, message.Confirmable, 7)
	notification := newMessage("t", 5, message.NonConfirmable, 9)
	response := newMessage("t", -1, message.Acknowledgement, 7)

	_, ok := LoadResponseHandler(tracker, handlers, response, true)
	require.False(t, ok, "no handler")

	// As in doInternal: the deregistration is recorded before its handler.
	done := tracker.Start(deregistration)
	defer done()
	handlers.Store(deregistration.Token().Hash(), "deregistration")

	_, ok = LoadResponseHandler(tracker, handlers, notification, true)
	require.False(t, ok, "a late notification must not take the handler")
	_, ok = handlers.Load(deregistration.Token().Hash())
	require.True(t, ok, "a late notification must not remove the handler")

	handler, ok := LoadResponseHandler(tracker, handlers, response, false)
	require.True(t, ok)
	require.Equal(t, "deregistration", handler)
	_, ok = handlers.Load(deregistration.Token().Hash())
	require.True(t, ok, "kept without remove")

	handler, ok = LoadResponseHandler(tracker, handlers, response, true)
	require.True(t, ok)
	require.Equal(t, "deregistration", handler)
	_, ok = handlers.Load(deregistration.Token().Hash())
	require.False(t, ok, "removed with remove")
}
