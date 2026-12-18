package qblock

import (
	"bytes"
	"context"
	"testing"
	"time"

	"github.com/plgd-dev/go-coap/v3/message"
	"github.com/plgd-dev/go-coap/v3/message/codes"
	"github.com/plgd-dev/go-coap/v3/message/pool"
	"github.com/plgd-dev/go-coap/v3/net/responsewriter"
	"github.com/stretchr/testify/require"
)

func TestQBlockObservationsLeaveTransferSlotsToOtherPeers(t *testing.T) {
	transfersBefore := qRetainedTransfers.Load()
	observationsBefore := qRetainedObservations.Load()
	require.Zero(t, observationsBefore, "an earlier test leaked observation slots")
	request := pool.NewMessage(context.Background())
	request.SetCode(codes.GET)
	request.SetObserve(0)

	engines := make([]*Engine[*testClient], 0, qProcessMaxObservations/qEngineMaxObservations)
	defer func() {
		for _, b := range engines {
			b.CloseQBlockTransfers()
		}
	}()
	for peer := range qProcessMaxObservations / qEngineMaxObservations {
		b := New(newTestClient(), nil)
		engines = append(engines, b)
		for i := range qEngineMaxObservations {
			request.SetToken([]byte{byte(peer), byte(i)})
			require.NoError(t, b.registerQObservation(request, nil, SZX16, nil))
		}
		request.SetToken([]byte("one too many"))
		require.ErrorIs(t, b.registerQObservation(request, nil, SZX16, nil), errQObservationLimit,
			"a connection holds at most qEngineMaxObservations observations")
	}
	require.Equal(t, int64(qProcessMaxObservations), qRetainedObservations.Load())
	require.Equal(t, transfersBefore, qRetainedTransfers.Load(), "observations take no transfer slots")

	other := New(newTestClient(), nil)
	defer other.CloseQBlockTransfers()
	request.SetToken([]byte("other"))
	require.ErrorIs(t, other.registerQObservation(request, nil, SZX16, nil), errQObservationLimit,
		"the process-wide observation budget is exhausted")
	require.True(t, other.qReserveTransfer(), "another peer still gets a transfer slot")
	other.qReleaseTransfer()

	for _, b := range engines {
		b.CloseQBlockTransfers()
	}
	require.NoError(t, other.registerQObservation(request, nil, SZX16, nil),
		"closed connections release their observation slots")
	other.CloseQBlockTransfers()
	require.Equal(t, observationsBefore, qRetainedObservations.Load())
	require.Equal(t, transfersBefore, qRetainedTransfers.Load())
}

// qTestFillObservations charges engine's observation budget, so that a new
// registration is refused, and returns the function that removes the charge.
func qTestFillObservations(engine *Engine[*qTestTransport]) func() {
	charge := int64(qEngineMaxObservations) - engine.qRetainedObservations.Load()
	engine.qRetainedObservations.Add(charge)
	return func() { engine.qRetainedObservations.Add(-charge) }
}

// A server that is unwilling to add an observer serves the request as a
// normal request, without Observe (RFC 7641 Section 4.1), instead of failing
// it with an error about the size of the request. The handler gets the
// request without Observe, so the application adds no observer that a later
// notification could reach: the engine does not handle notifications of a
// token it has not registered, and any record it kept would expire.
func TestQBlockObservationLimitServesQBlock2ResponseWithoutObserve(t *testing.T) {
	bytesBefore, transfersBefore := qRetainedBytes.Load(), qRetainedTransfers.Load()
	engine := newQ2ValidationEngine(t)
	// Only the engine's own counter is charged, so a failing test leaks no
	// process-wide slots.
	unfill := qTestFillObservations(engine)

	request := q2ConRequest(t, "observe", 0)
	request.SetObserve(0)
	writer := responsewriter.New(engine.cc.AcquireMessage(request.Context()), engine.cc)
	defer engine.cc.ReleaseMessage(writer.Message())
	calls := 0
	engine.dispatchQBlock2(writer, request, SZX16, nil,
		func(w *responsewriter.ResponseWriter[*qTestTransport], r *pool.Message) {
			calls++
			require.False(t, r.HasOption(message.Observe),
				"the handler must not add an observer that the engine cannot register")
			require.NoError(t, w.SetResponse(codes.Content, message.AppOctets, bytes.NewReader(bytes.Repeat([]byte{1}, 48))))
			// A handler that sets Observe anyway does not announce an
			// observation either.
			w.Message().SetObserve(5)
		})
	require.Equal(t, 1, calls)
	require.Equal(t, codes.Content, writer.Message().Code())
	require.False(t, writer.Message().HasOption(message.Observe), "the response must not announce an observation")
	require.True(t, writer.Message().HasOption(message.QBlock2))
	require.Empty(t, engine.qObservations)

	transfer := engine.q2Senders[q2TransferKey(request, nil)]
	require.NotNil(t, transfer, "the body stays retained for the remaining blocks")
	require.False(t, transfer.message.HasOption(message.Observe), "the remaining blocks must not carry Observe")
	require.False(t, transfer.observationSlot)
	next, _, err := engine.buildQBlock2Response(context.Background(), q2TransferKey(request, nil), request.Token(), SZX16, 1)
	require.NoError(t, err)
	require.False(t, next.HasOption(message.Observe))
	engine.cc.ReleaseMessage(next)

	require.Empty(t, engine.qCanceledObservations,
		"the refusal must not depend on a cancellation record, which expires")

	unfill()
	engine.CloseQBlockTransfers()
	require.Zero(t, engine.qRetainedObservations.Load())
	require.Equal(t, bytesBefore, qRetainedBytes.Load())
	require.Equal(t, transfersBefore, qRetainedTransfers.Load())
}

func TestQBlockObservationLimitServesQBlock1ResponseWithoutObserve(t *testing.T) {
	for _, size := range []int{8, 48} {
		t.Run(map[int]string{8: "single block", 48: "Q-Block2 body"}[size], func(t *testing.T) {
			transport := &qTestTransport{testClient: newTestClient(), jobs: make(map[string]qBlockTestJob)}
			engine := New(transport, func(error) {})
			defer engine.CloseQBlockTransfers()
			unfill := qTestFillObservations(engine)
			defer unfill()

			var response *pool.Message
			for num := range 2 {
				request := qBlock1Request(t, transport, nil, nil, int64(num), num == 0, bytes.Repeat([]byte("Q"), 16))
				request.SetCode(codes.FETCH)
				request.SetToken([]byte("observe" + string(rune('0'+num))))
				request.SetObserve(0)
				writer := responsewriter.New(transport.AcquireMessage(request.Context()), transport)
				engine.Handle(writer, request, SZX16, nil, func(w *responsewriter.ResponseWriter[*qTestTransport], r *pool.Message) {
					require.False(t, r.HasOption(message.Observe),
						"the handler must not add an observer that the engine cannot register")
					require.NoError(t, w.SetResponse(codes.Content, message.AppOctets, bytes.NewReader(bytes.Repeat([]byte{1}, size))))
					w.Message().SetObserve(5)
				})
				transport.ReleaseMessage(request)
				response = writer.Message()
				if num == 0 {
					transport.ReleaseMessage(response)
				}
			}
			defer transport.ReleaseMessage(response)
			require.Equal(t, codes.Content, response.Code(), "the upload must not be refused as too large")
			require.False(t, response.HasOption(message.Observe), "the response must not announce an observation")
			require.Empty(t, engine.qObservations)
			require.Empty(t, engine.qCanceledObservations)
			for _, transfer := range engine.q2Senders {
				require.False(t, transfer.message.HasOption(message.Observe))
			}
		})
	}
}

// A terminal notification keeps the observation slot until its body is
// retired. A new registration with its token takes that slot back instead of
// reserving another one or giving up a transfer slot it never held.
func TestQBlockRegistrationAdoptsTerminalNotificationSlot(t *testing.T) {
	bytesBefore, transfersBefore := qRetainedBytes.Load(), qRetainedTransfers.Load()
	observationsBefore := qRetainedObservations.Load()
	transport := &qTestTransport{testClient: newTestClient(), jobs: make(map[string]qBlockTestJob)}
	engine := New(transport, nil)
	defer engine.CloseQBlockTransfers()

	generation := qTestRegisteredObservation(t, engine)
	handled, err := engine.WriteNotification(qTestNotification(nil, 40), nil)
	require.NoError(t, err)
	require.True(t, handled)
	require.Empty(t, engine.qObservations)
	terminal := engine.q2Senders[generation.key]
	require.True(t, terminal.heldObservationSlot)
	qTestRequireSlots(t, engine, 0, 1, "the terminal body holds the observation's slot")

	reregistered := qTestRegisteredObservation(t, engine)
	require.Same(t, terminal, engine.q2Senders[reregistered.key])
	require.False(t, terminal.heldObservationSlot)
	require.True(t, terminal.observationSlot)
	qTestRequireSlots(t, engine, 0, 1, "the new registration takes over the terminal body's slot")

	engine.CheckExpirations(time.Now().Add(time.Hour))
	require.Empty(t, engine.q2Senders)
	qTestRequireSlots(t, engine, 0, 1, "the active registration keeps its slot")

	engine.CancelQBlockObservation([]byte("observe"), nil)
	qTestRequireSlots(t, engine, 0, 0)
	require.Equal(t, bytesBefore, qRetainedBytes.Load())
	require.Equal(t, transfersBefore, qRetainedTransfers.Load())
	require.Equal(t, observationsBefore, qRetainedObservations.Load())
}

// Every way a terminal body is retired releases the observation slot it held.
func TestQBlockTerminalNotificationReleasesObservationSlot(t *testing.T) {
	for name, retire := range map[string]func(*Engine[*qTestTransport], *qObservation){
		"expiry": func(engine *Engine[*qTestTransport], _ *qObservation) {
			engine.CheckExpirations(time.Now().Add(time.Hour))
		},
		"connection close": func(engine *Engine[*qTestTransport], _ *qObservation) {
			engine.CloseQBlockTransfers()
		},
		"replacing response": func(engine *Engine[*qTestTransport], generation *qObservation) {
			require.NoError(t, engine.cacheQBlock2Response(context.Background(), generation.key, generation.identity,
				qTestNotification(nil, 10), message.Confirmable, SZX16))
			engine.CloseQBlockTransfers()
		},
	} {
		t.Run(name, func(t *testing.T) {
			bytesBefore, transfersBefore := qRetainedBytes.Load(), qRetainedTransfers.Load()
			observationsBefore := qRetainedObservations.Load()
			transport := &qTestTransport{testClient: newTestClient(), jobs: make(map[string]qBlockTestJob)}
			engine := New(transport, nil)
			defer engine.CloseQBlockTransfers()
			generation := qTestRegisteredObservation(t, engine)
			handled, err := engine.WriteNotification(qTestNotification(nil, 40), nil)
			require.NoError(t, err)
			require.True(t, handled)
			require.Equal(t, observationsBefore+1, qRetainedObservations.Load())

			require.Len(t, engine.qTerminalObservations, 1)

			retire(engine, generation)
			qTestRequireSlots(t, engine, 0, 0)
			require.Empty(t, engine.qTerminalObservations, "a retired terminal body leaves no index entry")
			require.Equal(t, bytesBefore, qRetainedBytes.Load())
			require.Equal(t, transfersBefore, qRetainedTransfers.Load())
			require.Equal(t, observationsBefore, qRetainedObservations.Load())
		})
	}
}

// qTestTakeFreeObservationSlots makes every message that engine acquires from
// now on first take all observation slots left free, as other peers would
// when the budgets are exhausted, and returns the function that stops it and
// gives the slots back.
func qTestTakeFreeObservationSlots(engine *Engine[*qTestTransport]) func() {
	var taken int64
	engine.cc.acquireHook = func() {
		free := int64(qEngineMaxObservations) - engine.qRetainedObservations.Load()
		engine.qRetainedObservations.Add(free)
		taken += free
	}
	return func() {
		engine.cc.acquireHook = nil
		engine.qRetainedObservations.Add(-taken)
	}
}

func qTestObserveHandler(t *testing.T, size int) func(*responsewriter.ResponseWriter[*qTestTransport], *pool.Message) {
	return func(w *responsewriter.ResponseWriter[*qTestTransport], r *pool.Message) {
		require.True(t, r.HasOption(message.Observe), "the registration must reach the handler with Observe")
		require.NoError(t, w.SetResponse(codes.Content, message.AppOctets, bytes.NewReader(bytes.Repeat([]byte{1}, size))))
		w.Message().SetObserve(5)
	}
}

// A client that refreshes its registration with the same token (RFC 7641
// Section 3.3.1) keeps its observation slot while the handler runs, so that
// other peers cannot take it when the budgets are exhausted and the existing
// observer is not dropped.
func TestQBlockRegistrationRefreshKeepsSlotAtFullBudget(t *testing.T) {
	bytesBefore, transfersBefore := qRetainedBytes.Load(), qRetainedTransfers.Load()
	observationsBefore := qRetainedObservations.Load()
	engine := newQ2ValidationEngine(t)
	key := qObservationKey([]byte("observe"), nil)
	register := func() *pool.Message {
		// NUM=0 with M set asks for the entire body, which keeps Observe.
		request := qTestRequest(t, "observe", q2Control{num: 0, more: true})
		request.SetType(message.Confirmable)
		request.SetObserve(0)
		writer := responsewriter.New(engine.cc.AcquireMessage(request.Context()), engine.cc)
		engine.dispatchQBlock2(writer, request, SZX16, nil, qTestObserveHandler(t, 48))
		return writer.Message()
	}
	response := register()
	require.True(t, response.HasOption(message.Observe))
	engine.cc.ReleaseMessage(response)
	first := engine.qObservations[key]
	require.NotNil(t, first)
	qTestRequireSlots(t, engine, 0, 1)

	giveBack := qTestTakeFreeObservationSlots(engine)
	response = register()
	defer engine.cc.ReleaseMessage(response)
	require.True(t, response.HasOption(message.Observe), "the refreshed registration must stay an observation")
	refreshed := engine.qObservations[key]
	require.NotNil(t, refreshed)
	require.NotSame(t, first, refreshed)
	giveBack()
	qTestRequireSlots(t, engine, 0, 1, "the refreshed registration holds the slot of the one it replaced")

	engine.CloseQBlockTransfers()
	require.Equal(t, bytesBefore, qRetainedBytes.Load())
	require.Equal(t, transfersBefore, qRetainedTransfers.Load())
	require.Equal(t, observationsBefore, qRetainedObservations.Load())
}

func TestQBlockQ1RegistrationRefreshKeepsSlotAtFullBudget(t *testing.T) {
	bytesBefore, transfersBefore := qRetainedBytes.Load(), qRetainedTransfers.Load()
	observationsBefore := qRetainedObservations.Load()
	transport := &qTestTransport{testClient: newTestClient(), jobs: make(map[string]qBlockTestJob)}
	engine := New(transport, func(error) {})
	defer engine.CloseQBlockTransfers()
	key := qObservationKey([]byte("observe"), nil)
	register := func(tag string) *pool.Message {
		var response *pool.Message
		for num := range 2 {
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
	response := register("first")
	require.True(t, response.HasOption(message.Observe))
	transport.ReleaseMessage(response)
	first := engine.qObservations[key]
	require.NotNil(t, first)
	require.Equal(t, int64(1), engine.qRetainedObservations.Load())

	giveBack := qTestTakeFreeObservationSlots(engine)
	response = register("second")
	defer transport.ReleaseMessage(response)
	require.Equal(t, codes.Content, response.Code())
	require.True(t, response.HasOption(message.Observe), "the refreshed registration must stay an observation")
	refreshed := engine.qObservations[key]
	require.NotNil(t, refreshed)
	require.NotSame(t, first, refreshed)
	giveBack()
	require.Equal(t, int64(1), engine.qRetainedObservations.Load(),
		"the refreshed registration holds the slot of the one it replaced")

	engine.CloseQBlockTransfers()
	require.Equal(t, bytesBefore, qRetainedBytes.Load())
	require.Equal(t, transfersBefore, qRetainedTransfers.Load())
	require.Equal(t, observationsBefore, qRetainedObservations.Load())
}

// A registration takes over the slot of the active observation of its token
// and of a terminal notification body of that token before its handler runs,
// without releasing it in between, and releases a slot it does not need.
func TestQBlockRegistrationTakesOverSlotBeforeHandler(t *testing.T) {
	bytesBefore, transfersBefore := qRetainedBytes.Load(), qRetainedTransfers.Load()
	observationsBefore := qRetainedObservations.Load()
	transport := &qTestTransport{testClient: newTestClient(), jobs: make(map[string]qBlockTestJob)}
	engine := New(transport, nil)
	defer engine.CloseQBlockTransfers()
	request := pool.NewMessage(context.Background())
	request.SetCode(codes.GET)
	request.SetType(message.Confirmable)
	request.SetToken([]byte("observe"))
	require.NoError(t, request.SetPath("/sensor"))
	request.SetObserve(0)
	takeOver := func(claim *qObservationClaim) {
		engine.q2SendMu.Lock()
		engine.takeOverQObservationSlotLocked(request, nil, true, claim)
		engine.q2SendMu.Unlock()
	}

	qTestRegisteredObservation(t, engine)
	var claim qObservationClaim
	takeOver(&claim)
	require.True(t, claim.held, "the slot of the replaced observation passes to the registration")
	require.Empty(t, engine.qObservations)
	qTestRequireSlots(t, engine, 0, 1, "the slot is never released in between")
	require.NoError(t, engine.registerQObservation(request, nil, SZX16, &claim))
	require.False(t, claim.held)
	qTestRequireSlots(t, engine, 0, 1)

	handled, err := engine.WriteNotification(qTestNotification(nil, 40), nil)
	require.NoError(t, err)
	require.True(t, handled)
	require.NotNil(t, engine.q2Senders[q2TransferKey(request, nil)])
	takeOver(&claim)
	require.True(t, claim.held, "the slot of the terminal body passes to the registration")
	require.Empty(t, engine.q2Senders)
	qTestRequireSlots(t, engine, 0, 1)

	qTestRegisteredObservation(t, engine)
	qTestRequireSlots(t, engine, 0, 2)
	takeOver(&claim)
	require.True(t, claim.held)
	qTestRequireSlots(t, engine, 0, 1, "a claim that holds a slot releases the one it takes over")
	engine.releaseQObservationClaim(&claim)
	require.False(t, claim.held)
	qTestRequireSlots(t, engine, 0, 0)

	engine.CloseQBlockTransfers()
	require.Equal(t, bytesBefore, qRetainedBytes.Load())
	require.Equal(t, transfersBefore, qRetainedTransfers.Load())
	require.Equal(t, observationsBefore, qRetainedObservations.Load())
}

// takeQObservationSlotLocked keeps exactly one of the slots a registration
// brings and reserves one only when it brings none.
func TestQBlockTakeObservationSlot(t *testing.T) {
	for _, tc := range []struct {
		name                           string
		hasSlot, claimed, held, retain bool
		full                           bool
		ok                             bool
		transfers                      int64
	}{
		{name: "reserves a slot", ok: true},
		{name: "fails at full budget", full: true},
		{name: "keeps the replaced registration's slot", hasSlot: true, full: true, ok: true},
		{name: "keeps the claimed slot", claimed: true, full: true, ok: true},
		{name: "takes the terminal body's slot", held: true, full: true, ok: true},
		{name: "releases the terminal body's slot", hasSlot: true, held: true, ok: true},
		{name: "releases the replaced registration's slot", hasSlot: true, claimed: true, ok: true},
		{name: "releases two slots", hasSlot: true, claimed: true, held: true, ok: true},
		{name: "response gives up its transfer slot", claimed: true, retain: true, ok: true},
		{name: "response keeps its transfer slot on failure", retain: true, full: true, transfers: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			observationsBefore, transfersBefore := qRetainedObservations.Load(), qRetainedTransfers.Load()
			transport := &qTestTransport{testClient: newTestClient(), jobs: make(map[string]qBlockTestJob)}
			engine := New(transport, nil)
			brought := qTestReserveObservations(t, engine, tc.hasSlot, tc.claimed, tc.held)
			var response *q2SendTransfer
			if tc.held || tc.retain {
				response = &q2SendTransfer{heldObservationSlot: tc.held}
			}
			if tc.retain {
				require.True(t, engine.qReserveTransfer())
			}
			unfill := func() {}
			if tc.full {
				unfill = qTestFillObservations(engine)
			}
			filled := engine.qRetainedObservations.Load() - brought
			claim := &qObservationClaim{held: tc.claimed}

			engine.q2SendMu.Lock()
			ok := engine.takeQObservationSlotLocked(tc.hasSlot, claim, response)
			engine.q2SendMu.Unlock()
			require.Equal(t, tc.ok, ok)
			want := filled + brought
			if tc.ok {
				want = filled + 1
				require.False(t, claim.held)
				require.False(t, response != nil && response.heldObservationSlot)
			}
			require.Equal(t, want, engine.qRetainedObservations.Load())
			require.Equal(t, tc.transfers, engine.qRetainedTransfers.Load())

			unfill()
			qTestReleaseSlots(engine)
			require.Equal(t, observationsBefore, qRetainedObservations.Load())
			require.Equal(t, transfersBefore, qRetainedTransfers.Load())
		})
	}
}

// qTestReserveObservations reserves an observation slot of engine for each
// set flag and returns how many it reserved.
func qTestReserveObservations(t *testing.T, engine *Engine[*qTestTransport], slots ...bool) int64 {
	t.Helper()
	reserved := int64(0)
	for _, slot := range slots {
		if slot {
			require.True(t, engine.qReserveObservation())
			reserved++
		}
	}
	return reserved
}

// qTestReleaseSlots releases every transfer and observation slot of engine.
func qTestReleaseSlots(engine *Engine[*qTestTransport]) {
	for range engine.qRetainedObservations.Load() {
		engine.qReleaseObservation()
	}
	for range engine.qRetainedTransfers.Load() {
		engine.qReleaseTransfer()
	}
}
