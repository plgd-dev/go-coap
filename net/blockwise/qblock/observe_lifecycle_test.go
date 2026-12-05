package qblock

import (
	"bytes"
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/plgd-dev/go-coap/v3/message"
	"github.com/plgd-dev/go-coap/v3/message/codes"
	"github.com/plgd-dev/go-coap/v3/message/pool"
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

func TestQBlockObserveUnacknowledgedConfirmableNotificationRetiresRegistration(t *testing.T) {
	observationsBefore, transfersBefore := qRetainedObservations.Load(), qRetainedTransfers.Load()
	cc := &qTestTransport{testClient: newTestClient(), jobs: make(map[string]qBlockTestJob)}
	b := New(cc, nil)
	defer b.CloseQBlockTransfers()
	timedOut := fmt.Errorf("cannot write request: %w", context.DeadlineExceeded)
	expired, cancel := context.WithCancel(context.Background())
	cancel()

	for _, tc := range []struct {
		name    string
		ctx     context.Context
		mode    message.Type
		err     error
		retired bool
	}{
		{name: "retransmissions exhausted", ctx: context.Background(), mode: message.Confirmable, err: timedOut, retired: true},
		{name: "application context ended", ctx: expired, mode: message.Confirmable, err: timedOut},
		{name: "non-confirmable", ctx: context.Background(), mode: message.NonConfirmable, err: timedOut},
		{name: "other send error", ctx: context.Background(), mode: message.Confirmable, err: ErrQBlockTooLarge},
	} {
		t.Run(tc.name, func(t *testing.T) {
			request := pool.NewMessage(context.Background())
			request.SetCode(codes.GET)
			request.SetToken([]byte(tc.name))
			request.SetObserve(0)
			require.NoError(t, b.registerQObservation(request, nil, SZX16))

			cc.sendErr = tc.err
			notification := pool.NewMessage(tc.ctx)
			notification.SetCode(codes.Content)
			notification.SetType(tc.mode)
			notification.SetToken(request.Token())
			notification.SetObserve(10)
			notification.SetBody(bytes.NewReader([]byte{1}))
			handled, err := b.WriteNotification(notification, nil)
			require.True(t, handled)
			require.ErrorIs(t, err, tc.err)

			_, registered := b.qObservations[qObservationKey(request.Token(), nil)]
			require.Equal(t, !tc.retired, registered)
			if tc.retired {
				cc.sendErr = nil
				_, err = b.WriteNotification(notification, nil)
				require.ErrorIs(t, err, context.Canceled, "later notifications report the removed observer")
			}
		})
	}
	b.CloseQBlockTransfers()
	require.Equal(t, observationsBefore, qRetainedObservations.Load())
	require.Equal(t, transfersBefore, qRetainedTransfers.Load())
}
