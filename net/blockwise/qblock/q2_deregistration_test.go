package qblock

import (
	"bytes"
	"context"
	"fmt"
	"strings"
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

	refreshed := newQ2DeregistrationPayload(t, client, 0, "etag", true)
	defer client.ReleaseMessage(refreshed)
	refreshed.SetAnswersRegistration(true)
	outcome, err := receiver.accept(refreshed)
	require.NoError(t, err)
	require.Equal(t, q2Skipped, outcome, "the response to a refresh of the registration")
	require.False(t, receiver.piggybacked)

	first := newQ2DeregistrationPayload(t, client, 0, "etag", true)
	defer client.ReleaseMessage(first)
	require.False(t, receiver.isLateNotification(first))
	outcome, err = receiver.accept(first)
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

// TestQBlockDeregistrationSkipsRestOfResponseToRefresh covers a refresh of a
// registration answered without Observe in Q-Block2 payloads, of which only the
// first is matched by message ID to the refresh. The others come on the token
// of the deregistration: they are not mixed with its response and do not make
// it fail.
func TestQBlockDeregistrationSkipsRestOfResponseToRefresh(t *testing.T) {
	client := newTestClient()
	payload := func(body string, num int64) *pool.Message {
		msg := newQ2DeregistrationPayload(t, client, num, body, false)
		msg.Remove(message.Observe)
		// All payloads of a body have the type of the first one.
		msg.SetType(message.Confirmable)
		msg.SetBody(bytes.NewReader(bytes.Repeat([]byte(body), 16)))
		return msg
	}
	first := func(body string, answersRegistration bool) *pool.Message {
		msg := payload(body, 0)
		msg.SetType(message.Acknowledgement)
		msg.SetMatchedByMessageID(true)
		msg.SetAnswersRegistration(answersRegistration)
		return msg
	}
	separate := func(body string) *pool.Message { return payload(body, 0) }
	inOneMessage := func(code codes.Code, token string) *pool.Message {
		msg := client.AcquireMessage(context.Background())
		msg.SetCode(code)
		msg.SetType(message.NonConfirmable)
		msg.SetToken(message.Token(token))
		return msg
	}
	for _, tt := range []struct {
		name string
		// notDeregistration sends a request without Observe.
		notDeregistration bool
		responses         func() []*pool.Message
		want              string
		wantErr           error
		// onlyQBlock1 and onlyQBlock2 limit the test to a request sent in
		// Q-Block1 payloads or in one message.
		onlyQBlock1, onlyQBlock2 bool
	}{
		{
			name: "of another representation", want: "b",
			responses: func() []*pool.Message {
				return []*pool.Message{
					first("a", true), payload("a", 1), payload("a", 2),
					first("b", false), payload("a", 1), payload("b", 1), payload("b", 2),
				}
			},
		},
		{
			name: "of the same representation", want: "b",
			responses: func() []*pool.Message {
				return []*pool.Message{first("b", true), payload("b", 1), first("b", false), payload("b", 1), payload("b", 2)}
			},
		},
		{
			name: "before a separate response", want: "b",
			responses: func() []*pool.Message {
				return []*pool.Message{first("a", true), payload("a", 1), separate("b"), payload("b", 1), payload("b", 2)}
			},
		},
		{
			name: "before a reordered response", want: "b",
			responses: func() []*pool.Message {
				return []*pool.Message{payload("a", 1), payload("b", 1), separate("b"), payload("b", 2), payload("b", 1)}
			},
		},
		{
			name: "a separate one, after the first payload of the response", want: "b",
			responses: func() []*pool.Message {
				return []*pool.Message{first("b", false), separate("a"), payload("b", 1), payload("b", 2)}
			},
		},
		{
			name: "before an error on another token", want: "b", onlyQBlock2: true,
			responses: func() []*pool.Message {
				return []*pool.Message{
					payload("a", 1), inOneMessage(codes.ServiceUnavailable, "other"), first("b", false), payload("b", 1), payload("b", 2),
				}
			},
		},
		{
			name: "before the end of the upload", want: "b", onlyQBlock1: true,
			responses: func() []*pool.Message {
				return []*pool.Message{
					payload("a", 1), inOneMessage(codes.Continue, "observe"), first("b", false), payload("b", 1), payload("b", 2),
				}
			},
		},
		{
			name: "before a later payload of another representation", want: "a", onlyQBlock2: true,
			responses: func() []*pool.Message {
				return []*pool.Message{payload("a", 1), payload("b", 1), separate("a"), payload("a", 2)}
			},
		},
		{
			name: "none before a response in one message", wantErr: ErrQBlockUnsupported, onlyQBlock2: true,
			responses: func() []*pool.Message {
				return []*pool.Message{inOneMessage(codes.Content, "observe")}
			},
		},
		{
			name: "before a response in one message", wantErr: ErrQBlockUnsupported, onlyQBlock2: true,
			responses: func() []*pool.Message {
				return []*pool.Message{payload("a", 1), inOneMessage(codes.Content, "observe")}
			},
		},
		{
			name: "response in one message after the first payload", wantErr: ErrInvalidOptionBlock2,
			responses: func() []*pool.Message {
				return []*pool.Message{first("b", false), inOneMessage(codes.Content, "observe")}
			},
		},
		{
			name: "another representation for no deregistration", notDeregistration: true, wantErr: ErrQBlockConflict,
			responses: func() []*pool.Message {
				return []*pool.Message{payload("a", 1), separate("b")}
			},
		},
		{
			name: "response in one message for no deregistration", notDeregistration: true, wantErr: ErrInvalidOptionBlock2,
			responses: func() []*pool.Message {
				return []*pool.Message{payload("a", 1), inOneMessage(codes.Content, "observe")}
			},
		},
	} {
		for _, qBlock1 := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/Q-Block1=%t", tt.name, qBlock1), func(t *testing.T) {
				if qBlock1 && tt.onlyQBlock2 || !qBlock1 && tt.onlyQBlock1 {
					t.Skip("not for this request")
				}
				cc := &q1IncompleteTestTransport{
					qTestTransport: &qTestTransport{testClient: client, jobs: make(map[string]qBlockTestJob)},
					exchange:       &q1IncompleteTestExchange{responses: tt.responses()},
				}
				engine := New(cc, nil)
				defer engine.CloseQBlockTransfers()
				request := client.AcquireMessage(context.Background())
				defer client.ReleaseMessage(request)
				request.SetCode(codes.FETCH)
				request.SetType(message.Confirmable)
				request.SetToken(message.Token("observe"))
				if !tt.notDeregistration {
					request.SetObserve(1)
				}
				request.SetBody(bytes.NewReader([]byte("selector")))

				var response *pool.Message
				var err error
				if qBlock1 {
					response, err = engine.DoQBlock1(request, SZX16, 1024, nil)
				} else {
					response, err = engine.DoQBlock2(request, SZX16, nil)
				}
				if tt.wantErr != nil {
					require.ErrorIs(t, err, tt.wantErr)
					return
				}
				require.NoError(t, err)
				defer client.ReleaseMessage(response)
				body, err := response.ReadBody()
				require.NoError(t, err)
				require.Equal(t, strings.Repeat(tt.want, 48), string(body))
			})
		}
	}
}

// TestQBlock2DeregistrationFailsWhenBodyChangesDuringRecovery checks that a
// payload of another body, received on the token of a request for the missing
// payloads of the response to a deregistration, fails the transfer at once, as
// for any other request, while one on the token of the deregistration is
// skipped.
func TestQBlock2DeregistrationFailsWhenBodyChangesDuringRecovery(t *testing.T) {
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
	payload := func(num int64, etag, token string) *pool.Message {
		msg := newQ2DeregistrationPayload(t, client, num, etag, false)
		t.Cleanup(func() { client.ReleaseMessage(msg) })
		msg.Remove(message.Observe)
		msg.SetToken(message.Token(token))
		return msg
	}

	outcome, err := receiver.accept(payload(0, "b", "observe"))
	require.NoError(t, err)
	require.Equal(t, q2Added, outcome)
	receiver.rememberBodyToken(message.Token("recovery"))

	for num := range int64(2) {
		outcome, err = receiver.accept(payload(num, "c", "observe"))
		require.NoError(t, err)
		require.Equal(t, q2Skipped, outcome, "payload %d on the token of the deregistration", num)
	}
	outcome, err = receiver.accept(payload(1, "b", "recovery"))
	require.NoError(t, err)
	require.Equal(t, q2Added, outcome, "a payload of the same body")
	for num := range int64(3) {
		_, err = receiver.accept(payload(num, "c", "recovery"))
		require.ErrorIs(t, err, ErrQBlockConflict, "payload %d on the token of a request for blocks", num)
	}
}
