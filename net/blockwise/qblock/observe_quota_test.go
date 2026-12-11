package qblock

import (
	"bytes"
	"context"
	"errors"
	"testing"
	"time"

	"github.com/plgd-dev/go-coap/v3/message"
	"github.com/plgd-dev/go-coap/v3/message/codes"
	"github.com/plgd-dev/go-coap/v3/message/pool"
	"github.com/stretchr/testify/require"
)

// qTestFillBytes charges the engine and process byte budgets so that only free
// bytes remain in each, and returns the function that removes the charge.
func qTestFillBytes(engine *Engine[*qTestTransport], free int64) func() {
	processBytes := int64(qProcessMaxBytes) - qRetainedBytes.Load() - free
	engineBytes := int64(qEngineMaxBytes) - engine.qRetainedBytes.Load() - free
	qRetainedBytes.Add(processBytes)
	engine.qRetainedBytes.Add(engineBytes)
	return func() {
		qRetainedBytes.Add(-processBytes)
		engine.qRetainedBytes.Add(-engineBytes)
	}
}

func qTestNotificationEngine(t *testing.T) (*Engine[*qTestTransport], *qObservation, *q2SendTransfer) {
	t.Helper()
	transport := &qTestTransport{testClient: newTestClient(), jobs: make(map[string]qBlockTestJob)}
	engine := New(transport, nil)
	t.Cleanup(engine.CloseQBlockTransfers)
	generation := qTestRegisteredObservation(t, engine)
	sequence := uint32(1)
	handled, err := engine.WriteNotification(qTestNotification(&sequence, 10), nil)
	require.NoError(t, err)
	require.True(t, handled)
	return engine, generation, engine.q2Senders[generation.key]
}

// qTestNotificationReading returns a notification of size bytes that calls
// onRead when its body is first read.
func qTestNotificationReading(sequence uint32, size int, onRead func()) *pool.Message {
	response := qTestNotification(&sequence, size)
	response.SetBody(&qCancelingReader{Reader: bytes.NewReader(bytes.Repeat([]byte{2}, size)), onRead: onRead})
	return response
}

var errQTestRead = errors.New("read failed")

type qFailingReader struct {
	*bytes.Reader
}

func (r *qFailingReader) Read([]byte) (int, error) {
	return 0, errQTestRead
}

func qTestRequireBudgets(t *testing.T, engine *Engine[*qTestTransport], bytesBefore, transfersBefore int64) {
	t.Helper()
	engine.CloseQBlockTransfers()
	require.Equal(t, bytesBefore, qRetainedBytes.Load())
	require.Equal(t, transfersBefore, qRetainedTransfers.Load())
}

func TestQBlockObservationAdoptsRegistrationResponseSlot(t *testing.T) {
	bytesBefore, transfersBefore := qRetainedBytes.Load(), qRetainedTransfers.Load()
	transport := &qTestTransport{testClient: newTestClient(), jobs: make(map[string]qBlockTestJob)}
	engine := New(transport, nil)
	defer engine.CloseQBlockTransfers()

	request := pool.NewMessage(context.Background())
	request.SetCode(codes.GET)
	request.SetType(message.Confirmable)
	request.SetToken([]byte("observe"))
	require.NoError(t, request.SetPath("/sensor"))
	request.SetObserve(0)
	key := q2TransferKey(request, nil)
	response := qTestNotification(new(uint32), 40)
	require.NoError(t, engine.cacheQBlock2ResponseForRequest(context.Background(), key,
		qTransferKey(request, nil, nil, true), response, message.Confirmable, 7))
	require.Equal(t, transfersBefore+1, qRetainedTransfers.Load())

	require.NoError(t, engine.registerQObservation(request, nil, SZX16))
	require.Equal(t, transfersBefore+1, qRetainedTransfers.Load(),
		"the observation adopts the slot of its registration response")
	require.True(t, engine.q2Senders[key].observationSlot)

	engine.CheckExpirations(time.Now().Add(time.Hour))
	require.Empty(t, engine.q2Senders)
	require.Equal(t, bytesBefore, qRetainedBytes.Load())
	require.Equal(t, transfersBefore+1, qRetainedTransfers.Load(),
		"expiring the registration response keeps the observation's slot")

	sequence := uint32(1)
	handled, err := engine.WriteNotification(qTestNotification(&sequence, 10), nil)
	require.NoError(t, err)
	require.True(t, handled)
	require.Equal(t, transfersBefore+1, qRetainedTransfers.Load())

	engine.CancelQBlockObservation([]byte("observe"), nil)
	require.Equal(t, bytesBefore, qRetainedBytes.Load())
	require.Equal(t, transfersBefore, qRetainedTransfers.Load())
}

func TestQBlockNotificationReplacementReleasesResponseSlot(t *testing.T) {
	bytesBefore, transfersBefore := qRetainedBytes.Load(), qRetainedTransfers.Load()
	engine, generation, _ := qTestNotificationEngine(t)
	// A response retained under the observation's key holds a slot of its own.
	require.NoError(t, engine.cacheQBlock2Response(context.Background(), generation.key, generation.identity,
		qTestNotification(nil, 10), message.Confirmable))
	old := engine.q2Senders[generation.key]
	require.False(t, old.observationSlot)
	require.Equal(t, transfersBefore+2, qRetainedTransfers.Load())

	unfill := qTestFillBytes(engine, 0)
	handled, err := engine.WriteNotification(qTestNotification(new(uint32), 10), nil)
	unfill()
	require.NoError(t, err)
	require.True(t, handled)
	require.NotSame(t, old, engine.q2Senders[generation.key])
	require.True(t, engine.q2Senders[generation.key].observationSlot)
	require.Equal(t, transfersBefore+1, qRetainedTransfers.Load(),
		"the replacement releases the slot of the response it replaces")
	require.Equal(t, bytesBefore+10, qRetainedBytes.Load())
	qTestRequireBudgets(t, engine, bytesBefore, transfersBefore)
}

func TestQBlockNotificationReadErrorKeepsRetainedBody(t *testing.T) {
	for _, fullBudget := range []bool{false, true} {
		t.Run(map[bool]string{false: "reserved", true: "borrowed"}[fullBudget], func(t *testing.T) {
			bytesBefore, transfersBefore := qRetainedBytes.Load(), qRetainedTransfers.Load()
			engine, generation, old := qTestNotificationEngine(t)
			unfill := func() {}
			if fullBudget {
				unfill = qTestFillBytes(engine, 2)
			}
			retained := engine.qRetainedBytes.Load()
			sequence := uint32(2)
			response := qTestNotification(&sequence, 12)
			response.SetBody(&qFailingReader{Reader: bytes.NewReader(make([]byte, 12))})
			handled, err := engine.WriteNotification(response, nil)
			require.True(t, handled)
			require.ErrorIs(t, err, ErrQBlockInvalidSize)
			require.Same(t, old, engine.q2Senders[generation.key],
				"a body that cannot be read must leave the retained body in place")
			require.False(t, old.quotaLent)
			require.Equal(t, retained, engine.qRetainedBytes.Load(), "the reserved bytes are returned")
			unfill()
			require.Equal(t, int64(10), engine.q2SendBytes)
			qTestRequireBudgets(t, engine, bytesBefore, transfersBefore)
		})
	}
}

func TestQBlockNotificationReplacementAfterOldBodyExpires(t *testing.T) {
	bytesBefore, transfersBefore := qRetainedBytes.Load(), qRetainedTransfers.Load()
	engine, generation, old := qTestNotificationEngine(t)
	unfill := qTestFillBytes(engine, 2)
	handled, err := engine.WriteNotification(qTestNotificationReading(2, 12, func() {
		engine.CheckExpirations(time.Now().Add(time.Hour))
		require.Empty(t, engine.q2Senders)
		require.Equal(t, int64(qEngineMaxBytes), engine.qRetainedBytes.Load(),
			"the expired body's bytes stay charged while the replacement copies its body")
	}), nil)
	unfill()
	require.NoError(t, err)
	require.True(t, handled)
	current := engine.q2Senders[generation.key]
	require.NotNil(t, current)
	require.NotSame(t, old, current)
	require.True(t, current.observationSlot)
	require.Equal(t, int64(12), engine.q2SendBytes)
	require.Equal(t, bytesBefore+12, qRetainedBytes.Load())
	require.Equal(t, transfersBefore+1, qRetainedTransfers.Load())
	qTestRequireBudgets(t, engine, bytesBefore, transfersBefore)
}

func TestQBlockNotificationReplacementSupersededDuringCopy(t *testing.T) {
	bytesBefore, transfersBefore := qRetainedBytes.Load(), qRetainedTransfers.Load()
	engine, generation, old := qTestNotificationEngine(t)
	unfill := qTestFillBytes(engine, 0)
	var newer *q2SendTransfer
	handled, err := engine.WriteNotification(qTestNotificationReading(2, 10, func() {
		concurrentHandled, concurrentErr := engine.WriteNotification(qTestNotification(new(uint32), 10), nil)
		require.True(t, concurrentHandled)
		require.ErrorIs(t, concurrentErr, ErrQBlockTooLarge,
			"only one replacement at a time borrows a retained body's quota")
		require.Same(t, old, engine.q2Senders[generation.key])

		unfill()
		sequence := uint32(3)
		concurrentHandled, concurrentErr = engine.WriteNotification(qTestNotification(&sequence, 6), nil)
		require.NoError(t, concurrentErr)
		require.True(t, concurrentHandled)
		newer = engine.q2Senders[generation.key]
		unfill = qTestFillBytes(engine, 0)
	}), nil)
	unfill()
	require.True(t, handled)
	require.ErrorIs(t, err, ErrQBlockNotificationSuperseded)
	require.Same(t, newer, engine.q2Senders[generation.key])
	require.Equal(t, int64(6), engine.q2SendBytes)
	require.Equal(t, bytesBefore+6, qRetainedBytes.Load())
	require.Equal(t, transfersBefore+1, qRetainedTransfers.Load())
	qTestRequireBudgets(t, engine, bytesBefore, transfersBefore)
}

func TestQBlockNotificationReplacementConnectionClosedDuringCopy(t *testing.T) {
	bytesBefore, transfersBefore := qRetainedBytes.Load(), qRetainedTransfers.Load()
	engine, _, _ := qTestNotificationEngine(t)
	unfill := qTestFillBytes(engine, 2)
	handled, err := engine.WriteNotification(qTestNotificationReading(2, 12, engine.CloseQBlockTransfers), nil)
	unfill()
	require.True(t, handled)
	require.ErrorIs(t, err, context.Canceled)
	require.Empty(t, engine.q2Senders)
	require.Zero(t, engine.qRetainedBytes.Load())
	require.Equal(t, bytesBefore, qRetainedBytes.Load())
	require.Equal(t, transfersBefore, qRetainedTransfers.Load())
}
