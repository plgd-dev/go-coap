package deregistration

import (
	"context"
	"testing"

	"github.com/plgd-dev/go-coap/v3/message"
	"github.com/plgd-dev/go-coap/v3/message/pool"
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

var lateNotificationCases = []struct {
	name     string
	request  *pool.Message
	response *pool.Message
	late     bool
}{
	{name: "without Observe", request: newMessage("t", 1, message.Confirmable, 7), response: newMessage("t", -1, message.Acknowledgement, 7)},
	{name: "piggybacked with Observe", request: newMessage("t", 1, message.Confirmable, 7), response: newMessage("t", 5, message.Acknowledgement, 7)},
	{name: "CON with Observe", request: newMessage("t", 1, message.Confirmable, 7), response: newMessage("t", 5, message.Confirmable, 7), late: true},
	{name: "NON with Observe", request: newMessage("t", 1, message.Confirmable, 7), response: newMessage("t", 5, message.NonConfirmable, 9), late: true},
	// TCP messages have no type.
	{name: "TCP with Observe", request: newMessage("t", 1, message.Unset, 0), response: newMessage("t", 5, message.Unset, 0), late: true},
}

func TestIsLateNotification(t *testing.T) {
	for _, tt := range lateNotificationCases {
		t.Run(tt.name, func(t *testing.T) {
			require.Equal(t, tt.late, IsLateNotification(tt.request, tt.response))
			require.False(t, IsLateNotification(newMessage("t", 0, message.Confirmable, 7), tt.response), "not a deregistration")
		})
	}
}

func TestTracker(t *testing.T) {
	for _, tt := range lateNotificationCases {
		t.Run(tt.name, func(t *testing.T) {
			tracker := NewTracker()
			require.False(t, tracker.IsLateNotification(tt.response))
			done := tracker.Start(tt.request)
			require.Equal(t, tt.late, tracker.IsLateNotification(tt.response))
			require.False(t, tracker.IsLateNotification(newMessage("other", 5, message.NonConfirmable, 9)))
			done()
			require.False(t, tracker.IsLateNotification(tt.response))
		})
	}
	tracker := NewTracker()
	done := tracker.Start(newMessage("t", 0, message.Confirmable, 7))
	defer done()
	require.False(t, tracker.IsLateNotification(newMessage("t", 5, message.NonConfirmable, 9)), "a registration is not tracked")
}
