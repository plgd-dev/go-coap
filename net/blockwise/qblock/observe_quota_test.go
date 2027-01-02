package qblock

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/plgd-dev/go-coap/v3/internal/requestnotsent"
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

// qTestSlotBytes is how much of the body of a notification its observation slot
// pays for: only the rest is charged.
const qTestSlotBytes = 1024

func qTestNotificationEngine(t *testing.T) (*Engine[*qTestTransport], *qObservation, *q2SendTransfer) {
	t.Helper()
	transport := &qTestTransport{testClient: newTestClient(), jobs: make(map[string]qBlockTestJob)}
	engine := New(transport, nil)
	t.Cleanup(engine.CloseQBlockTransfers)
	generation := qTestRegisteredObservation(t, engine)
	sequence := uint32(1)
	handled, err := engine.WriteNotification(qTestNotification(&sequence, qTestSlotBytes+10), nil)
	require.NoError(t, err)
	require.True(t, handled)
	return engine, generation, engine.q2Senders[generation.key]
}

// qTestNotificationReading returns notification 2 of size bytes that calls
// onRead when its body is first read.
func qTestNotificationReading(size int, onRead func()) *pool.Message {
	sequence := uint32(2)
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
	observationsBefore := qRetainedObservations.Load() - engine.qRetainedObservations.Load()
	engine.CloseQBlockTransfers()
	require.Equal(t, bytesBefore, qRetainedBytes.Load())
	require.Equal(t, transfersBefore, qRetainedTransfers.Load())
	require.Zero(t, engine.qRetainedObservations.Load())
	require.Equal(t, observationsBefore, qRetainedObservations.Load())
}

// qTestRequireSlots checks the transfer and observation slots that engine
// holds.
func qTestRequireSlots(t *testing.T, engine *Engine[*qTestTransport], transfers, observations int64, msgAndArgs ...any) {
	t.Helper()
	require.Equal(t, transfers, engine.qRetainedTransfers.Load(), msgAndArgs...)
	require.Equal(t, observations, engine.qRetainedObservations.Load(), msgAndArgs...)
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
		qTransferKey(request, nil, nil, true), response, message.Confirmable,
		q2RequestOrigin{messageID: 7, hasMessageID: true, szx: SZX16}))
	require.Equal(t, transfersBefore+1, qRetainedTransfers.Load())

	require.NoError(t, engine.registerQObservation(request, nil, SZX16, nil))
	require.Equal(t, transfersBefore, qRetainedTransfers.Load())
	qTestRequireSlots(t, engine, 0, 1,
		"the registration response gives up its transfer slot and shares the observation's slot")
	require.True(t, engine.q2Senders[key].observationSlot)

	engine.CheckExpirations(time.Now().Add(time.Hour))
	require.Empty(t, engine.q2Senders)
	require.Equal(t, bytesBefore, qRetainedBytes.Load())
	qTestRequireSlots(t, engine, 0, 1, "expiring the registration response keeps the observation's slot")

	sequence := uint32(1)
	handled, err := engine.WriteNotification(qTestNotification(&sequence, qTestSlotBytes+10), nil)
	require.NoError(t, err)
	require.True(t, handled)
	qTestRequireSlots(t, engine, 0, 1)

	engine.CancelQBlockObservation([]byte("observe"), nil)
	require.Equal(t, bytesBefore, qRetainedBytes.Load())
	require.Equal(t, transfersBefore, qRetainedTransfers.Load())
	qTestRequireSlots(t, engine, 0, 0)
}

func TestQBlockNotificationReplacementReleasesResponseSlot(t *testing.T) {
	bytesBefore, transfersBefore := qRetainedBytes.Load(), qRetainedTransfers.Load()
	engine, generation, _ := qTestNotificationEngine(t)
	// A response retained under the observation's key holds a slot of its own.
	require.NoError(t, engine.cacheQBlock2Response(context.Background(), generation.key, generation.identity,
		qTestNotification(nil, qTestSlotBytes+10), message.Confirmable, SZX16))
	old := engine.q2Senders[generation.key]
	require.False(t, old.observationSlot)
	require.Equal(t, transfersBefore+1, qRetainedTransfers.Load())
	qTestRequireSlots(t, engine, 1, 1)

	unfill := qTestFillBytes(engine, 0)
	handled, err := engine.WriteNotification(qTestNotification(new(uint32), qTestSlotBytes+10), nil)
	unfill()
	require.NoError(t, err)
	require.True(t, handled)
	require.NotSame(t, old, engine.q2Senders[generation.key])
	require.True(t, engine.q2Senders[generation.key].observationSlot)
	require.Equal(t, transfersBefore, qRetainedTransfers.Load(),
		"the replacement releases the slot of the response it replaces")
	qTestRequireSlots(t, engine, 0, 1)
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
			response := qTestNotification(&sequence, qTestSlotBytes+12)
			response.SetBody(&qFailingReader{Reader: bytes.NewReader(make([]byte, qTestSlotBytes+12))})
			handled, err := engine.WriteNotification(response, nil)
			require.True(t, handled)
			require.ErrorIs(t, err, ErrQBlockInvalidSize)
			require.Same(t, old, engine.q2Senders[generation.key],
				"a body that cannot be read must leave the retained body in place")
			require.False(t, old.quotaLent)
			require.Equal(t, retained, engine.qRetainedBytes.Load(), "the reserved bytes are returned")
			unfill()
			require.Equal(t, int64(qTestSlotBytes+10), engine.q2SendBytes)
			qTestRequireBudgets(t, engine, bytesBefore, transfersBefore)
		})
	}
}

func TestQBlockNotificationReplacementAfterOldBodyExpires(t *testing.T) {
	bytesBefore, transfersBefore := qRetainedBytes.Load(), qRetainedTransfers.Load()
	engine, generation, old := qTestNotificationEngine(t)
	unfill := qTestFillBytes(engine, 2)
	handled, err := engine.WriteNotification(qTestNotificationReading(qTestSlotBytes+12, func() {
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
	require.Equal(t, int64(qTestSlotBytes+12), engine.q2SendBytes)
	require.Equal(t, bytesBefore+12, qRetainedBytes.Load())
	require.Equal(t, transfersBefore, qRetainedTransfers.Load())
	qTestRequireSlots(t, engine, 0, 1)
	qTestRequireBudgets(t, engine, bytesBefore, transfersBefore)
}

func TestQBlockNotificationReplacementSupersededDuringCopy(t *testing.T) {
	bytesBefore, transfersBefore := qRetainedBytes.Load(), qRetainedTransfers.Load()
	engine, generation, old := qTestNotificationEngine(t)
	unfill := qTestFillBytes(engine, 0)
	var newer *q2SendTransfer
	handled, err := engine.WriteNotification(qTestNotificationReading(qTestSlotBytes+10, func() {
		require.Same(t, old, engine.q2Senders[generation.key])
		unfill()
		sequence := uint32(3)
		concurrentHandled, concurrentErr := engine.WriteNotification(qTestNotification(&sequence, qTestSlotBytes+6), nil)
		require.NoError(t, concurrentErr)
		require.True(t, concurrentHandled)
		newer = engine.q2Senders[generation.key]
		unfill = qTestFillBytes(engine, 0)
	}), nil)
	unfill()
	require.True(t, handled)
	require.ErrorIs(t, err, ErrQBlockNotificationSuperseded)
	require.Same(t, newer, engine.q2Senders[generation.key])
	require.Equal(t, int64(qTestSlotBytes+6), engine.q2SendBytes)
	require.Equal(t, bytesBefore+6, qRetainedBytes.Load())
	require.Equal(t, transfersBefore, qRetainedTransfers.Load())
	qTestRequireSlots(t, engine, 0, 1)
	qTestRequireBudgets(t, engine, bytesBefore, transfersBefore)
}

// A notification that is overtaken while its body is copied, with the budget for
// it reserved, does not take the place of the newer one.
func TestQBlockReservedNotificationSupersededDuringCopy(t *testing.T) {
	for _, tt := range []struct {
		name    string
		final   bool
		expired bool
	}{
		{name: "by a notification"},
		{name: "by a notification that expired", expired: true},
		{name: "by a final notification", final: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			bytesBefore, transfersBefore := qRetainedBytes.Load(), qRetainedTransfers.Load()
			engine, generation, _ := qTestNotificationEngine(t)
			var newer *q2SendTransfer
			handled, err := engine.WriteNotification(qTestNotificationReading(qTestSlotBytes+12, func() {
				sequence := new(uint32(3))
				if tt.final {
					sequence = nil
				}
				_, newerErr := engine.WriteNotification(qTestNotification(sequence, qTestSlotBytes+6), nil)
				require.NoError(t, newerErr)
				if tt.expired {
					engine.CheckExpirations(time.Now().Add(time.Hour))
				}
				newer = engine.q2Senders[generation.key]
			}), nil)
			require.True(t, handled)
			require.ErrorIs(t, err, ErrQBlockNotificationSuperseded)
			require.Equal(t, tt.expired, newer == nil)
			require.Same(t, newer, engine.q2Senders[generation.key])
			qTestRequireBudgets(t, engine, bytesBefore, transfersBefore)
		})
	}
}

// A final notification ends the observation also when another one was written
// while its body was copied.
func TestQBlockFinalNotificationOvertakenDuringCopy(t *testing.T) {
	bytesBefore, transfersBefore := qRetainedBytes.Load(), qRetainedTransfers.Load()
	engine, generation, _ := qTestNotificationEngine(t)
	final := qTestNotificationReading(qTestSlotBytes+12, func() {
		_, err := engine.WriteNotification(qTestNotification(new(uint32(3)), qTestSlotBytes+6), nil)
		require.NoError(t, err)
	})
	final.Remove(message.Observe)
	_, err := engine.WriteNotification(final, nil)
	require.NoError(t, err)
	require.Empty(t, engine.qObservations)
	require.Equal(t, int64(qTestSlotBytes+12), engine.q2Senders[generation.key].size)
	qTestRequireBudgets(t, engine, bytesBefore, transfersBefore)
}

// The observation goes on when its final notification was not sent. A
// notification that was overtaken before is still refused.
func TestQBlockUnsentFinalNotificationKeepsTheOrder(t *testing.T) {
	bytesBefore, transfersBefore := qRetainedBytes.Load(), qRetainedTransfers.Load()
	engine, _, _ := qTestNotificationEngine(t)
	copying, resume, overtaken := make(chan struct{}), make(chan struct{}), make(chan error, 1)
	notSent := &requestnotsent.Error{Err: context.DeadlineExceeded}
	final := qTestNotificationReading(qTestSlotBytes+12, func() {
		go func() {
			_, err := engine.WriteNotification(qTestNotificationReading(qTestSlotBytes+10, func() {
				close(copying)
				<-resume
			}), nil)
			overtaken <- err
		}()
		<-copying
		_, err := engine.WriteNotification(qTestNotification(new(uint32(3)), qTestSlotBytes+6), nil)
		require.NoError(t, err)
		engine.cc.sendErr = notSent
	})
	final.Remove(message.Observe)
	_, err := engine.WriteNotification(final, nil)
	require.ErrorIs(t, err, notSent)
	require.Len(t, engine.qObservations, 1)
	engine.cc.sendErr = nil
	close(resume)
	require.ErrorIs(t, <-overtaken, ErrQBlockNotificationSuperseded)
	qTestRequireBudgets(t, engine, bytesBefore, transfersBefore)
}

// A notification whose copy ends while a newer one copies its body with
// borrowed quota gives way to it.
func TestQBlockReservedNotificationKeepsNewerCopy(t *testing.T) {
	bytesBefore, transfersBefore := qRetainedBytes.Load(), qRetainedTransfers.Load()
	engine, generation, old := qTestNotificationEngine(t)
	unfill := qTestFillBytes(engine, 0)
	copying, resume, newerErr := make(chan struct{}), make(chan struct{}), make(chan error, 1)
	// Its body fits in the observation slot, so it needs no other budget.
	_, err := engine.WriteNotification(qTestNotificationReading(6, func() {
		go func() {
			_, errN := engine.WriteNotification(qTestNotificationReading(qTestSlotBytes+10, func() {
				close(copying)
				<-resume
			}), nil)
			newerErr <- errN
		}()
		<-copying
	}), nil)
	require.ErrorIs(t, err, ErrQBlockNotificationSuperseded)
	require.Same(t, old, engine.q2Senders[generation.key])
	close(resume)
	require.NoError(t, <-newerErr)
	unfill()
	require.NotSame(t, old, engine.q2Senders[generation.key])
	require.Equal(t, int64(qTestSlotBytes+10), engine.q2Senders[generation.key].size)
	qTestRequireBudgets(t, engine, bytesBefore, transfersBefore)
}

func TestQBlockNotificationReplacementConnectionClosedDuringCopy(t *testing.T) {
	bytesBefore, transfersBefore := qRetainedBytes.Load(), qRetainedTransfers.Load()
	engine, _, _ := qTestNotificationEngine(t)
	unfill := qTestFillBytes(engine, 2)
	handled, err := engine.WriteNotification(qTestNotificationReading(qTestSlotBytes+12, engine.CloseQBlockTransfers), nil)
	unfill()
	require.True(t, handled)
	require.ErrorIs(t, err, context.Canceled)
	require.Empty(t, engine.q2Senders)
	require.Zero(t, engine.qRetainedBytes.Load())
	require.Equal(t, bytesBefore, qRetainedBytes.Load())
	require.Equal(t, transfersBefore, qRetainedTransfers.Load())
}

func TestQBlockNotificationDuringCopySupersedesIt(t *testing.T) {
	bytesBefore, transfersBefore := qRetainedBytes.Load(), qRetainedTransfers.Load()
	engine, generation, old := qTestNotificationEngine(t)
	unfill := qTestFillBytes(engine, 0)
	handled, err := engine.WriteNotification(qTestNotificationReading(qTestSlotBytes+10, func() {
		sequence := uint32(3)
		concurrentHandled, concurrentErr := engine.WriteNotification(qTestNotification(&sequence, qTestSlotBytes+10), nil)
		require.True(t, concurrentHandled)
		require.ErrorIs(t, concurrentErr, ErrQBlockTooLarge,
			"only one replacement at a time borrows a retained body's quota")
		require.Same(t, old, engine.q2Senders[generation.key])
	}), nil)
	require.True(t, handled)
	require.ErrorIs(t, err, ErrQBlockNotificationSuperseded,
		"an older copy must not be retained after a newer notification was refused")
	require.Same(t, old, engine.q2Senders[generation.key])
	require.False(t, old.quotaLent)
	require.False(t, old.loanSuperseded)

	// The application retries the current state, which now borrows the quota.
	sequence := uint32(3)
	handled, err = engine.WriteNotification(qTestNotification(&sequence, qTestSlotBytes+10), nil)
	unfill()
	require.NoError(t, err)
	require.True(t, handled)
	require.NotSame(t, old, engine.q2Senders[generation.key])
	require.Equal(t, bytesBefore+10, qRetainedBytes.Load())
	require.Equal(t, transfersBefore, qRetainedTransfers.Load())
	qTestRequireSlots(t, engine, 0, 1)
	qTestRequireBudgets(t, engine, bytesBefore, transfersBefore)
}

func TestQBlockNotificationCopyAfterNewerBodyExpired(t *testing.T) {
	bytesBefore, transfersBefore := qRetainedBytes.Load(), qRetainedTransfers.Load()
	engine, generation, _ := qTestNotificationEngine(t)
	unfill := qTestFillBytes(engine, 0)
	handled, err := engine.WriteNotification(qTestNotificationReading(qTestSlotBytes+10, func() {
		unfill()
		sequence := uint32(3)
		concurrentHandled, concurrentErr := engine.WriteNotification(qTestNotification(&sequence, qTestSlotBytes+6), nil)
		require.NoError(t, concurrentErr)
		require.True(t, concurrentHandled)
		engine.CheckExpirations(time.Now().Add(time.Hour))
		require.Empty(t, engine.q2Senders)
		unfill = qTestFillBytes(engine, 0)
	}), nil)
	unfill()
	require.True(t, handled)
	require.ErrorIs(t, err, ErrQBlockNotificationSuperseded,
		"an older copy must not take the place of a newer body that expired")
	require.Nil(t, engine.q2Senders[generation.key])
	require.Equal(t, bytesBefore, qRetainedBytes.Load())
	require.Equal(t, transfersBefore, qRetainedTransfers.Load())
	qTestRequireSlots(t, engine, 0, 1)
	qTestRequireBudgets(t, engine, bytesBefore, transfersBefore)
}

func TestQBlockReregistrationAdoptsResponseSlotOnce(t *testing.T) {
	bytesBefore, transfersBefore := qRetainedBytes.Load(), qRetainedTransfers.Load()
	engine, generation, _ := qTestNotificationEngine(t)
	require.Equal(t, transfersBefore, qRetainedTransfers.Load())
	qTestRequireSlots(t, engine, 0, 1)

	// A response for another resource retained under the same token holds a
	// slot of its own; re-registering the token for that resource adopts it.
	request := pool.NewMessage(context.Background())
	request.SetCode(codes.GET)
	request.SetType(message.Confirmable)
	request.SetToken([]byte("observe"))
	require.NoError(t, request.SetPath("/other"))
	request.SetObserve(0)
	key := q2TransferKey(request, nil)
	require.NotEqual(t, generation.key, key)
	require.NoError(t, engine.cacheQBlock2ResponseForRequest(context.Background(), key,
		qTransferKey(request, nil, nil, true), qTestNotification(new(uint32), qTestSlotBytes+10), message.Confirmable,
		q2RequestOrigin{messageID: 7, hasMessageID: true, szx: SZX16}))
	require.Equal(t, transfersBefore+1, qRetainedTransfers.Load())
	qTestRequireSlots(t, engine, 1, 1)

	require.NoError(t, engine.registerQObservation(request, nil, SZX16, nil))
	require.Nil(t, engine.q2Senders[generation.key])
	require.True(t, engine.q2Senders[key].observationSlot)
	require.Equal(t, transfersBefore, qRetainedTransfers.Load())
	qTestRequireSlots(t, engine, 0, 1,
		"the previous observation's slot passes to the new one, and the response's own slot is released once")

	engine.CancelQBlockObservation([]byte("observe"), nil)
	require.Equal(t, bytesBefore, qRetainedBytes.Load())
	require.Equal(t, transfersBefore, qRetainedTransfers.Load())
	qTestRequireBudgets(t, engine, bytesBefore, transfersBefore)
}

func TestQBlockNotificationAfterOldBodyExpiredSupersedesCopy(t *testing.T) {
	bytesBefore, transfersBefore := qRetainedBytes.Load(), qRetainedTransfers.Load()
	engine, generation, _ := qTestNotificationEngine(t)
	unfill := qTestFillBytes(engine, 0)
	handled, err := engine.WriteNotification(qTestNotificationReading(qTestSlotBytes+10, func() {
		engine.CheckExpirations(time.Now().Add(time.Hour))
		require.Empty(t, engine.q2Senders)
		sequence := uint32(3)
		concurrentHandled, concurrentErr := engine.WriteNotification(qTestNotification(&sequence, qTestSlotBytes+10), nil)
		require.True(t, concurrentHandled)
		require.ErrorIs(t, concurrentErr, ErrQBlockTooLarge)
	}), nil)
	unfill()
	require.True(t, handled)
	require.ErrorIs(t, err, ErrQBlockNotificationSuperseded,
		"an older copy must not take the place of an expired body after a newer notification was refused")
	require.Nil(t, engine.q2Senders[generation.key])
	require.Empty(t, engine.q2Loans)
	require.Equal(t, bytesBefore, qRetainedBytes.Load())
	require.Equal(t, transfersBefore, qRetainedTransfers.Load())
	qTestRequireSlots(t, engine, 0, 1)
	qTestRequireBudgets(t, engine, bytesBefore, transfersBefore)
}

type qPanickingReader struct {
	*bytes.Reader
}

func (r *qPanickingReader) Read([]byte) (int, error) {
	panic("body reader panic")
}

func TestQBlockNotificationReaderPanicReleasesBudget(t *testing.T) {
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
			response := qTestNotification(&sequence, qTestSlotBytes+12)
			response.SetBody(&qPanickingReader{Reader: bytes.NewReader(make([]byte, qTestSlotBytes+12))})
			require.Panics(t, func() { _, _ = engine.WriteNotification(response, nil) })
			require.Equal(t, retained, engine.qRetainedBytes.Load(), "a panicking reader must not leak budget")
			require.Same(t, old, engine.q2Senders[generation.key])
			require.False(t, old.quotaLent)
			require.Empty(t, engine.q2Loans)

			sequence = 3
			handled, err := engine.WriteNotification(qTestNotification(&sequence, qTestSlotBytes+12), nil)
			require.NoError(t, err, "a later replacement can borrow the quota again")
			require.True(t, handled)
			unfill()
			qTestRequireBudgets(t, engine, bytesBefore, transfersBefore)
		})
	}
}

func TestQBlockTerminalNotificationDuringCopySupersedesIt(t *testing.T) {
	bytesBefore, transfersBefore := qRetainedBytes.Load(), qRetainedTransfers.Load()
	engine, generation, _ := qTestNotificationEngine(t)
	unfill := qTestFillBytes(engine, 0)
	var terminal *q2SendTransfer
	handled, err := engine.WriteNotification(qTestNotificationReading(qTestSlotBytes+10, func() {
		// A zero-byte terminal notification fits the exhausted budgets.
		concurrentHandled, concurrentErr := engine.WriteNotification(qTestNotification(nil, 0), nil)
		require.NoError(t, concurrentErr)
		require.True(t, concurrentHandled)
		require.Empty(t, engine.qObservations)
		terminal = engine.q2Senders[generation.key]
	}), nil)
	unfill()
	require.True(t, handled)
	require.ErrorIs(t, err, ErrQBlockNotificationSuperseded,
		"a copy overtaken by a terminal notification is superseded, not canceled")
	require.Same(t, terminal, engine.q2Senders[generation.key])
	require.Empty(t, engine.q2Loans)
	require.Equal(t, bytesBefore, qRetainedBytes.Load())
	require.Equal(t, transfersBefore, qRetainedTransfers.Load())
	qTestRequireSlots(t, engine, 0, 1, "the terminal body keeps the observation's slot")
	qTestRequireBudgets(t, engine, bytesBefore, transfersBefore)
}

// The registration response is the first notification of the observation, so
// a CON payload of its body that the client does not acknowledge removes the
// observer as for any other notification (RFC 7641 Section 4.5).
func TestQBlockRegistrationResponseBodyFailureRemovesObserver(t *testing.T) {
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
	require.NoError(t, engine.cacheQBlock2ResponseForRequest(context.Background(), key,
		qTransferKey(request, nil, nil, true), qTestNotification(new(uint32), 40), message.Confirmable,
		q2RequestOrigin{messageID: 7, hasMessageID: true, szx: SZX16}))
	require.NoError(t, engine.registerQObservation(request, nil, SZX16, nil))
	registrationKey := qObservationKey(request.Token(), nil)
	observation := engine.qObservations[registrationKey]
	transfer := engine.q2Senders[key]
	require.Same(t, observation, transfer.observation, "the adopted registration response carries the observation")

	engine.q2SendMu.Lock()
	transfer.asyncSendPending = true
	engine.q2SendMu.Unlock()
	require.True(t, engine.endQ2AsyncSend(key, transfer, fmt.Errorf("cannot write request: %w", ErrMessageNotAcknowledged), true))
	require.NotContains(t, engine.qObservations, registrationKey)
	require.Empty(t, engine.q2Senders)
}

// An observation whose body expired holds no bytes, but can still be notified
// while other bodies use all of them, as its slot pays for one block.
func TestQBlockIdleObserverIsNotifiedAtFullByteBudgets(t *testing.T) {
	bytesBefore, transfersBefore := qRetainedBytes.Load(), qRetainedTransfers.Load()
	engine, generation, _ := qTestNotificationEngine(t)
	engine.CheckExpirations(time.Now().Add(time.Hour))
	require.Empty(t, engine.q2Senders)

	unfill := qTestFillBytes(engine, 0)
	notify := func(size int) error {
		sequence := uint32(2)
		handled, err := engine.WriteNotification(qTestNotification(&sequence, size), nil)
		require.True(t, handled)
		return err
	}
	tooLarge, fits := notify(qTestSlotBytes+1), notify(qTestSlotBytes)
	unfill()
	require.ErrorIs(t, tooLarge, ErrQBlockTooLarge)
	require.NoError(t, fits)
	require.NotNil(t, engine.q2Senders[generation.key])
	qTestRequireBudgets(t, engine, bytesBefore, transfersBefore)
}
