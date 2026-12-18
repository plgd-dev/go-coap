package qblock

import (
	"bytes"
	"context"
	"testing"

	"github.com/plgd-dev/go-coap/v3/message"
	"github.com/plgd-dev/go-coap/v3/message/codes"
	"github.com/plgd-dev/go-coap/v3/message/pool"
	"github.com/stretchr/testify/require"
)

func newQ2DeregistrationPayload(t *testing.T, client *testClient, num int64, etag string, piggybacked bool) *pool.Message {
	t.Helper()
	response := client.AcquireMessage(context.Background())
	response.SetCode(codes.Content)
	response.SetToken(message.Token("observe"))
	response.SetObserve(10)
	if piggybacked {
		response.SetType(message.Acknowledgement)
		response.SetMatchedByMessageID(true)
	} else {
		response.SetType(message.NonConfirmable)
	}
	value, err := EncodeQBlockOption(SZX16, num, num < 2)
	require.NoError(t, err)
	response.SetOptionUint32(message.QBlock2, value)
	response.SetOptionUint32(message.Size2, 48)
	require.NoError(t, response.SetETag([]byte(etag)))
	response.SetBody(bytes.NewReader(bytes.Repeat([]byte{byte(num)}, 16)))
	return response
}

// TestQBlock2DeregistrationAcceptsPayloadsOfPiggybackedRepresentation checks
// that after a piggybacked first payload with Observe answers a
// deregistration, the later payloads of that representation, sent with the
// same Observe option, are accepted, and a payload of another representation
// is still a late notification.
func TestQBlock2DeregistrationAcceptsPayloadsOfPiggybackedRepresentation(t *testing.T) {
	client := newTestClient()
	engine := New(client, nil)
	defer engine.CloseQBlockTransfers()
	request := client.AcquireMessage(context.Background())
	defer client.ReleaseMessage(request)
	request.SetCode(codes.FETCH)
	request.SetToken(message.Token("observe"))
	request.SetObserve(1)
	receiver := q2BodyReceiver[*testClient]{
		b: engine, req: request, exchange: &qObserveExchange{}, szx: SZX16, maxSZX: SZX16, requestedSet: -1,
	}

	late := newQ2DeregistrationPayload(t, client, 1, "etag", false)
	defer client.ReleaseMessage(late)
	require.True(t, receiver.isLateNotification(late), "before a piggybacked payload")

	first := newQ2DeregistrationPayload(t, client, 0, "etag", true)
	defer client.ReleaseMessage(first)
	require.False(t, receiver.isLateNotification(first))
	outcome, err := receiver.accept(first)
	require.NoError(t, err)
	require.Equal(t, q2Added, outcome)

	require.False(t, receiver.isLateNotification(late), "a later payload of the piggybacked representation")
	other := newQ2DeregistrationPayload(t, client, 1, "other", false)
	defer client.ReleaseMessage(other)
	require.True(t, receiver.isLateNotification(other), "a payload of another representation")
	newer := newQ2DeregistrationPayload(t, client, 1, "etag", false)
	defer client.ReleaseMessage(newer)
	newer.SetObserve(11)
	require.True(t, receiver.isLateNotification(newer), "a payload of another notification of the same representation")
}
