package qblock

import (
	"bytes"
	"testing"

	"github.com/plgd-dev/go-coap/v3/message"
	"github.com/plgd-dev/go-coap/v3/message/codes"
	"github.com/plgd-dev/go-coap/v3/message/pool"
	"github.com/plgd-dev/go-coap/v3/net/responsewriter"
	"github.com/stretchr/testify/require"
)

// qTestRegisterQ2 sends a Q-Block2 registration with token "observe" for path
// through engine and returns the response.
func qTestRegisterQ2(t *testing.T, engine *Engine[*qTestTransport], path string) *pool.Message {
	t.Helper()
	// NUM=0 with M set asks for the entire body, which keeps Observe.
	request := qTestRequest(t, "observe", q2Control{num: 0, more: true})
	request.SetType(message.Confirmable)
	require.NoError(t, request.SetPath(path))
	request.SetObserve(0)
	writer := responsewriter.New(engine.cc.AcquireMessage(request.Context()), engine.cc)
	engine.dispatchQBlock2(writer, request, SZX16, nil, qTestObserveHandler(t, 64))
	return writer.Message()
}

// qTestRegisterQ1 uploads a two-block Q-Block1 registration with token
// "observe" and Request-Tag tag through engine and returns the response.
// beforeLast runs before the last block is sent.
func qTestRegisterQ1(t *testing.T, engine *Engine[*qTestTransport], tag string, beforeLast func()) *pool.Message {
	t.Helper()
	transport := engine.cc
	var response *pool.Message
	for num := range 2 {
		if num == 1 && beforeLast != nil {
			beforeLast()
		}
		request := qBlock1Request(t, transport, nil, nil, int64(num), num == 0, bytes.Repeat([]byte("Q"), 16))
		request.SetCode(codes.FETCH)
		request.SetToken([]byte("observe"))
		require.NoError(t, request.SetRequestTag([]byte(tag)))
		request.SetObserve(0)
		writer := responsewriter.New(transport.AcquireMessage(request.Context()), transport)
		engine.Handle(writer, request, SZX16, nil, qTestObserveHandler(t, 48))
		transport.ReleaseMessage(request)
		response = writer.Message()
		if num == 0 {
			transport.ReleaseMessage(response)
		}
	}
	return response
}

// qTestEndObservation sends a terminal notification for the observation of
// token "observe", whose retained body then keeps the observation slot.
func qTestEndObservation(t *testing.T, engine *Engine[*qTestTransport]) *q2SendTransfer {
	t.Helper()
	observation := engine.qObservations[qObservationKey([]byte("observe"), nil)]
	require.NotNil(t, observation)
	handled, err := engine.WriteNotification(qTestNotification(nil, 40), nil)
	require.NoError(t, err)
	require.True(t, handled)
	require.Empty(t, engine.qObservations)
	terminal := engine.q2Senders[observation.key]
	require.NotNil(t, terminal)
	require.True(t, terminal.heldObservationSlot)
	return terminal
}

// A registration with the token of a terminal notification takes over the
// observation slot its retained body holds, whatever resource it observes and,
// on the Q-Block1 path, whatever Request-Tag it carries: the token and the
// remote alone identify the observation. It does not reserve a second slot
// while spare capacity is left, and it stays an observation when the budgets
// are exhausted.
func TestQBlockRegistrationTakesOverTerminalSlotOfOtherResource(t *testing.T) {
	for _, tc := range []struct {
		name     string
		register func(*testing.T, *Engine[*qTestTransport], int) *pool.Message
	}{
		{name: "Q-Block2 other resource", register: func(t *testing.T, engine *Engine[*qTestTransport], i int) *pool.Message {
			return qTestRegisterQ2(t, engine, []string{"/sensor", "/other", "/third"}[i])
		}},
		{name: "Q-Block1 new Request-Tag", register: func(t *testing.T, engine *Engine[*qTestTransport], i int) *pool.Message {
			return qTestRegisterQ1(t, engine, []string{"tag-a", "tag-b", "tag-c"}[i], nil)
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			bytesBefore, transfersBefore := qRetainedBytes.Load(), qRetainedTransfers.Load()
			observationsBefore := qRetainedObservations.Load()
			engine := newQ2ValidationEngine(t)
			transfersBase := engine.qRetainedTransfers.Load()

			response := tc.register(t, engine, 0)
			require.True(t, response.HasOption(message.Observe))
			engine.cc.ReleaseMessage(response)
			terminal := qTestEndObservation(t, engine)
			require.Equal(t, int64(1), engine.qRetainedObservations.Load())

			// Spare capacity: the slot of the terminal body is taken over.
			response = tc.register(t, engine, 1)
			require.True(t, response.HasOption(message.Observe))
			engine.cc.ReleaseMessage(response)
			require.NotNil(t, engine.qObservations[qObservationKey([]byte("observe"), nil)])
			require.Equal(t, int64(1), engine.qRetainedObservations.Load(),
				"the registration must take over the terminal body's slot instead of reserving another")
			qTestRequireRetired(t, engine, terminal)
			require.Empty(t, engine.qTerminalObservations)

			// Full budget: the registration still gets the terminal body's slot.
			terminal = qTestEndObservation(t, engine)
			giveBack := qTestTakeFreeObservationSlots(engine)
			response = tc.register(t, engine, 2)
			giveBack()
			require.Equal(t, codes.Content, response.Code())
			require.True(t, response.HasOption(message.Observe),
				"the registration must stay an observation at full budget")
			engine.cc.ReleaseMessage(response)
			require.NotNil(t, engine.qObservations[qObservationKey([]byte("observe"), nil)])
			qTestRequireRetired(t, engine, terminal)
			require.Equal(t, int64(1), engine.qRetainedObservations.Load())

			engine.CloseQBlockTransfers()
			require.Zero(t, engine.qRetainedObservations.Load())
			require.Equal(t, transfersBase, engine.qRetainedTransfers.Load())
			require.Equal(t, bytesBefore, qRetainedBytes.Load())
			require.Equal(t, transfersBefore, qRetainedTransfers.Load())
			require.Equal(t, observationsBefore, qRetainedObservations.Load())
		})
	}
}

func qTestRequireRetired(t *testing.T, engine *Engine[*qTestTransport], terminal *q2SendTransfer) {
	t.Helper()
	for _, transfer := range engine.q2Senders {
		require.NotSame(t, terminal, transfer, "the terminal body of the token must be retired")
	}
}

// qTestFillTransfers charges engine's transfer budget, so that no response can
// be retained with a transfer slot, and returns the function that removes the
// charge.
func qTestFillTransfers(engine *Engine[*qTestTransport]) func() {
	charge := int64(qEngineMaxTransfers) - engine.qRetainedTransfers.Load()
	engine.qRetainedTransfers.Add(charge)
	return func() { engine.qRetainedTransfers.Add(-charge) }
}

// A registration retains its response with the observation slot it claimed,
// so it needs no free transfer slot: with every transfer slot taken, for
// example by retained ordinary responses, it still succeeds with Observe as
// long as an observation slot is left.
func TestQBlockRegistrationResponseUsesObservationSlot(t *testing.T) {
	for _, tc := range []struct {
		name     string
		register func(*testing.T, *Engine[*qTestTransport], func()) *pool.Message
	}{
		{name: "Q-Block2", register: func(t *testing.T, engine *Engine[*qTestTransport], fill func()) *pool.Message {
			fill()
			return qTestRegisterQ2(t, engine, "/sensor")
		}},
		// The upload itself holds a transfer slot from its first block, so
		// the slots are taken only before its last block.
		{name: "Q-Block1", register: func(t *testing.T, engine *Engine[*qTestTransport], fill func()) *pool.Message {
			return qTestRegisterQ1(t, engine, "tag", fill)
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			bytesBefore, transfersBefore := qRetainedBytes.Load(), qRetainedTransfers.Load()
			observationsBefore := qRetainedObservations.Load()
			engine := newQ2ValidationEngine(t)
			unfill := func() {}

			response := tc.register(t, engine, func() { unfill = qTestFillTransfers(engine) })
			require.Equal(t, codes.Content, response.Code(), "the registration must not need a transfer slot")
			require.True(t, response.HasOption(message.Observe), "the registration must stay an observation")
			engine.cc.ReleaseMessage(response)
			observation := engine.qObservations[qObservationKey([]byte("observe"), nil)]
			require.NotNil(t, observation)
			retained := engine.q2Senders[observation.key]
			require.NotNil(t, retained, "the registration response is retained")
			require.True(t, retained.observationSlot)
			require.False(t, retained.heldObservationSlot)
			require.Equal(t, int64(1), engine.qRetainedObservations.Load())
			require.Equal(t, int64(qEngineMaxTransfers), engine.qRetainedTransfers.Load(),
				"the registration response takes no transfer slot")

			unfill()
			engine.CloseQBlockTransfers()
			require.Zero(t, engine.qRetainedObservations.Load())
			require.Zero(t, engine.qRetainedTransfers.Load())
			require.Equal(t, bytesBefore, qRetainedBytes.Load())
			require.Equal(t, transfersBefore, qRetainedTransfers.Load())
			require.Equal(t, observationsBefore, qRetainedObservations.Load())
		})
	}
}

// A registration served without Observe, because the handler did not
// announce an observation, retains its response with a transfer slot and
// gives its claimed observation slot back; when its response cannot be
// retained, the claim keeps its slot and releases it when the request is done.
func TestQBlockRegistrationResponseWithoutObserveUsesTransferSlot(t *testing.T) {
	bytesBefore, transfersBefore := qRetainedBytes.Load(), qRetainedTransfers.Load()
	observationsBefore := qRetainedObservations.Load()
	engine := newQ2ValidationEngine(t)
	register := func() *pool.Message {
		request := qTestRequest(t, "observe", q2Control{num: 0, more: true})
		request.SetType(message.Confirmable)
		request.SetObserve(0)
		writer := responsewriter.New(engine.cc.AcquireMessage(request.Context()), engine.cc)
		engine.dispatchQBlock2(writer, request, SZX16, nil,
			func(w *responsewriter.ResponseWriter[*qTestTransport], _ *pool.Message) {
				require.NoError(t, w.SetResponse(codes.Content, message.AppOctets, bytes.NewReader(bytes.Repeat([]byte{1}, 48))))
			})
		return writer.Message()
	}

	response := register()
	require.Equal(t, codes.Content, response.Code())
	require.False(t, response.HasOption(message.Observe))
	engine.cc.ReleaseMessage(response)
	require.Empty(t, engine.qObservations)
	qTestRequireSlots(t, engine, 1, 0, "a response without Observe is retained with a transfer slot")
	engine.CloseQBlockTransfers()
	qTestRequireSlots(t, engine, 0, 0)

	engine = newQ2ValidationEngine(t)
	unfill := qTestFillTransfers(engine)
	response = register()
	require.Equal(t, codes.RequestEntityTooLarge, response.Code())
	engine.cc.ReleaseMessage(response)
	unfill()
	qTestRequireSlots(t, engine, 0, 0, "the claimed observation slot is released")

	engine.CloseQBlockTransfers()
	require.Equal(t, bytesBefore, qRetainedBytes.Load())
	require.Equal(t, transfersBefore, qRetainedTransfers.Load())
	require.Equal(t, observationsBefore, qRetainedObservations.Load())
}
