package qblock

import (
	"bytes"
	"context"
	"net"
	"testing"
	"time"

	"github.com/plgd-dev/go-coap/v3/message"
	"github.com/plgd-dev/go-coap/v3/message/codes"
	"github.com/plgd-dev/go-coap/v3/message/pool"
	"github.com/plgd-dev/go-coap/v3/net/responsewriter"
	"github.com/stretchr/testify/require"
)

func TestQBlockObserveTerminalWriteCancelsRegistrationAndBody(t *testing.T) {
	bytesBefore, transfersBefore := qRetainedBytes.Load(), qRetainedTransfers.Load()
	cc := &qTestTransport{testClient: newTestClient(), jobs: make(map[string]qBlockTestJob)}
	b := New(cc, nil)
	defer b.CloseQBlockTransfers()

	request := pool.NewMessage(context.Background())
	request.SetCode(codes.GET)
	request.SetToken([]byte("observe"))
	request.SetObserve(0)
	require.NoError(t, b.registerQObservation(request, nil, SZX16))

	notification := pool.NewMessage(context.Background())
	notification.SetCode(codes.Content)
	notification.SetToken(request.Token())
	notification.SetObserve(10)
	notification.SetBody(bytes.NewReader(bytes.Repeat([]byte{1}, 32)))
	handled, err := b.WriteNotification(notification, nil)
	require.True(t, handled)
	require.NoError(t, err)
	require.Len(t, b.q2Senders, 1)
	require.Len(t, cc.jobs, 1)

	terminal := pool.NewMessage(context.Background())
	terminal.SetCode(codes.NotFound)
	terminal.SetToken(request.Token())
	handled, err = b.WriteNotification(terminal, nil)
	require.True(t, handled, "terminal bodies must stay on the Q route")
	require.NoError(t, err)
	require.Empty(t, b.qObservations)
	require.Len(t, b.q2Senders, 1, "retain terminal payloads for bounded recovery")
	require.Empty(t, cc.jobs, "a pending Q body must be canceled before fallthrough")

	for i := range 128 {
		request.SetToken([]byte{byte(i), byte(i >> 8)})
		require.NoError(t, b.registerQObservation(request, nil, SZX16))
		terminal.SetToken(request.Token())
		handled, err = b.WriteNotification(terminal, nil)
		require.True(t, handled)
		require.NoError(t, err)
		b.CheckExpirations(time.Now().Add(b.config.NonPartialTimeout()))
	}
	require.Empty(t, b.qObservations, "repeated terminations must not consume registration capacity")
	b.CloseQBlockTransfers()
	require.Equal(t, bytesBefore, qRetainedBytes.Load())
	require.Equal(t, transfersBefore, qRetainedTransfers.Load())
}

func TestQBlock1StoredPayloadIsNotRefusedWhenScheduleFull(t *testing.T) {
	cc := &qTestTransport{
		testClient:  newTestClient(),
		jobs:        make(map[string]qBlockTestJob),
		scheduleErr: ErrQBlockScheduleFull,
	}
	var reported []error
	b := New(cc, func(err error) { reported = append(reported, err) })
	defer b.CloseQBlockTransfers()
	transfersBefore := qRetainedTransfers.Load()
	remote := &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 5683}
	var delivered [][]byte
	handler := func(w *responsewriter.ResponseWriter[*qTestTransport], r *pool.Message) {
		body, err := r.ReadBody()
		require.NoError(t, err)
		delivered = append(delivered, body)
		require.NoError(t, w.SetResponse(codes.Changed, message.TextPlain, nil))
	}
	send := func(num int64, more bool, value byte) codes.Code {
		req := qBlock1Request(t, cc, nil, nil, num, more, bytes.Repeat([]byte{value}, 16))
		defer cc.ReleaseMessage(req)
		w := responsewriter.New(cc.AcquireMessage(req.Context()), cc)
		defer cc.ReleaseMessage(w.Message())
		require.True(t, b.Handle(w, req, SZX16, remote, handler))
		return w.Message().Code()
	}

	// A payload that is retained must not be refused with 5.03, otherwise the
	// client restarts a body the server later completes and executes.
	require.NotEqual(t, codes.ServiceUnavailable, send(0, true, 'A'))
	require.NotEmpty(t, reported)
	require.ErrorIs(t, reported[0], ErrQBlockScheduleFull)
	require.Empty(t, delivered)

	require.Equal(t, codes.Changed, send(1, false, 'B'))
	require.Equal(t, [][]byte{append(bytes.Repeat([]byte("A"), 16), bytes.Repeat([]byte("B"), 16)...)}, delivered)

	b.CloseQBlockTransfers()
	require.Equal(t, transfersBefore, qRetainedTransfers.Load())
}

func TestQBlockObserveNotificationContinuesAfterSinglePayloadSet(t *testing.T) {
	cc := &qTestTransport{testClient: newTestClient(), jobs: make(map[string]qBlockTestJob)}
	b := New(cc, nil)
	b.config.MaxPayloads = 1
	defer b.CloseQBlockTransfers()

	request := pool.NewMessage(context.Background())
	request.SetCode(codes.GET)
	request.SetToken([]byte("single-payload-sets"))
	request.SetObserve(0)
	require.NoError(t, b.registerQObservation(request, nil, SZX16))

	notification := pool.NewMessage(context.Background())
	notification.SetCode(codes.Content)
	notification.SetType(message.NonConfirmable)
	notification.SetToken(request.Token())
	notification.SetObserve(10)
	notification.SetBody(bytes.NewReader(bytes.Repeat([]byte{7}, 32)))
	handled, err := b.WriteNotification(notification, nil)
	require.True(t, handled)
	require.NoError(t, err)
	require.Len(t, cc.sent, 1)
	require.Len(t, cc.jobs, 1)
	for key, job := range cc.jobs {
		require.Greater(t, job.deadline, time.Now(), "NON next-set continuation keeps the configured set delay")
		delete(cc.jobs, key)
		require.NoError(t, job.run())
	}

	require.Len(t, cc.sent, 2)
	value, err := cc.sent[1].GetOptionUint32(message.QBlock2)
	require.NoError(t, err)
	_, num, _, err := DecodeQBlockOption(value)
	require.NoError(t, err)
	require.EqualValues(t, 1, num)
}
