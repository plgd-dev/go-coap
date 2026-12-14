package deregistration

import (
	"testing"

	"github.com/plgd-dev/go-coap/v3/internal/testutil"
	"github.com/plgd-dev/go-coap/v3/message"
	"github.com/stretchr/testify/require"
)

// A deregistration in flight concerns its own token only: a notification on
// a distinct token sharing its hash is not a late notification of it.
func TestTrackerIgnoresTokenSharingHash(t *testing.T) {
	token := string([]byte{0x01, 0x02, 0x03, 0x04, 0x05, 0x06, 0x07})
	other := string([]byte{0x42, 0x01, 0x02, 0x03, 0x04, 0x05, 0x06, 0xf7})
	require.Equal(t, testutil.TokenHash([]byte(token)), testutil.TokenHash([]byte(other)), "the tokens must share a hash")

	tracker := NewTracker()
	done := tracker.Start(newMessage(token, 1, message.Confirmable, false))
	defer done()
	require.True(t, tracker.IsLateNotification(newMessage(token, 5, message.NonConfirmable, false)))
	require.False(t, tracker.IsLateNotification(newMessage(other, 5, message.NonConfirmable, false)))
}
