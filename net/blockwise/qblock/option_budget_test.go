package qblock

import (
	"bytes"
	"context"
	"io"
	"testing"
	"time"
	"unsafe"

	"github.com/plgd-dev/go-coap/v3/message"
	"github.com/plgd-dev/go-coap/v3/message/codes"
	"github.com/plgd-dev/go-coap/v3/message/pool"
	"github.com/plgd-dev/go-coap/v3/net/responsewriter"
	"github.com/stretchr/testify/require"
)

// qTestPaddingCost is a lower bound of the charge for a response padded by
// qTestPad.
const qTestPaddingCost = 30000

// qTestPad gives response 1,000 options without a value. Each is a single byte
// of a datagram and a whole entry of the option table in memory.
func qTestPad(response *pool.Message) *pool.Message {
	for range 1000 {
		response.AddOptionBytes(65000, nil)
	}
	return response
}

func TestQBlock2ResponseChargesOptions(t *testing.T) {
	bytesBefore, transfersBefore := qRetainedBytes.Load(), qRetainedTransfers.Load()
	engine := New(&qTestTransport{testClient: newTestClient(), jobs: make(map[string]qBlockTestJob)}, nil)
	defer engine.CloseQBlockTransfers()
	cache := func(response *pool.Message) error {
		return engine.cacheQBlock2Response(context.Background(), "key", "", response, message.NonConfirmable, SZX16)
	}

	require.NoError(t, cache(qTestPad(qTestNotification(nil, 17))))
	require.Greater(t, engine.qRetainedBytes.Load(), int64(qTestPaddingCost))
	large := qTestNotification(nil, 17)
	large.AddOptionBytes(65000, make([]byte, 2*qTestPaddingCost))
	require.NoError(t, cache(large))
	require.Greater(t, engine.qRetainedBytes.Load(), int64(qTestPaddingCost))
	engine.CheckExpirations(time.Now().Add(time.Hour))
	require.Zero(t, engine.qRetainedBytes.Load())

	unfill := qTestFillBytes(engine, 17)
	err := cache(qTestPad(qTestNotification(nil, 17)))
	qTestRequireSlots(t, engine, 0, 0)
	ordinaryErr := cache(qTestNotification(nil, 17))
	unfill()
	require.ErrorIs(t, err, ErrQBlockTooLarge)
	require.NoError(t, ordinaryErr, "ordinary options come with the slot")
	require.Equal(t, int64(17), engine.qRetainedBytes.Load())
	qTestRequireBudgets(t, engine, bytesBefore, transfersBefore)
}

// For every number of options, the charge is at least the memory of the option
// tables a transfer holds: the table of the retained response and that of a
// payload, each as large as it grew, and for CON the table of the copy the
// transport keeps to retransmit.
func TestQBlock2OptionChargeCoversPayloadCopies(t *testing.T) {
	const entry = int64(unsafe.Sizeof(message.Option{}))
	engine := New(&qTestTransport{testClient: newTestClient(), jobs: make(map[string]qBlockTestJob)}, nil)
	defer engine.CloseQBlockTransfers()
	response := qTestNotification(nil, 17)
	for count := 1; count <= message.MaxDecodedOptions; count++ {
		response.AddOptionBytes(65000, nil)
		response.Remove(message.ETag)
		require.NoError(t, engine.cacheQBlock2Response(context.Background(), "key", "", response, message.Confirmable, SZX16))
		payload, transfer, err := engine.buildQBlock2Response(context.Background(), "key", response.Token(), SZX16, 1)
		require.NoError(t, err)
		retained := entry * int64(cap(transfer.message.Options()))
		pending := entry * int64(cap(payload.Options())+len(payload.Options()))
		engine.cc.ReleaseMessage(payload)
		require.GreaterOrEqual(t, engine.qRetainedBytes.Load()+4*qFreeOptionBytes, retained+pending, "%d options", count)

		response.Remove(message.ETag)
		require.NoError(t, engine.cacheQBlock2Response(context.Background(), "key", "", response, message.NonConfirmable, SZX16))
		require.GreaterOrEqual(t, engine.qRetainedBytes.Load()+2*qFreeOptionBytes, retained, "%d options", count)
	}
}

// A body that expires while its final notification is written leaves only the
// charge for its options, until the transfer is dropped.
func TestQBlockExpiredFinalBodyKeepsOptionCharge(t *testing.T) {
	engine := New(&qTestTransport{testClient: newTestClient(), jobs: make(map[string]qBlockTestJob)}, nil)
	defer engine.CloseQBlockTransfers()
	require.NoError(t, engine.cacheQBlock2Response(context.Background(), "key", "", qTestPad(qTestNotification(nil, 17)),
		message.NonConfirmable, SZX16))
	charged := engine.qRetainedBytes.Load()
	transfer := engine.q2Senders["key"]
	transfer.finalPending = true
	expired := time.Now().Add(time.Hour)
	for range 2 {
		engine.CheckExpirations(expired)
		require.Greater(t, engine.qRetainedBytes.Load(), int64(qTestPaddingCost))
		require.LessOrEqual(t, engine.qRetainedBytes.Load(), charged)
	}
	transfer.finalPending = false
	engine.CheckExpirations(expired)
	require.Zero(t, engine.qRetainedBytes.Load())
}

func TestQBlockNotificationReplacementBorrowsOptionQuota(t *testing.T) {
	bytesBefore, transfersBefore := qRetainedBytes.Load(), qRetainedTransfers.Load()
	engine, generation, old := qTestNotificationEngine(t)
	notify := func(response *pool.Message, free int64) error {
		defer qTestFillBytes(engine, free)()
		handled, err := engine.WriteNotification(response, nil)
		require.True(t, handled)
		return err
	}
	sequence := uint32(2)

	require.ErrorIs(t, notify(qTestPad(qTestNotification(&sequence, qTestSlotBytes+10)), 0), ErrQBlockTooLarge)
	require.Same(t, old, engine.q2Senders[generation.key])
	require.Equal(t, int64(10), engine.qRetainedBytes.Load())

	require.NoError(t, notify(qTestPad(qTestNotification(&sequence, qTestSlotBytes+10)), 1<<20))
	charged := engine.qRetainedBytes.Load()
	require.Greater(t, charged, int64(qTestPaddingCost))
	require.NoError(t, notify(qTestPad(qTestNotification(&sequence, qTestSlotBytes+10)), 0), "no growth")
	require.Equal(t, charged, engine.qRetainedBytes.Load())
	require.NoError(t, notify(qTestPad(qTestNotification(&sequence, qTestSlotBytes+15)), 5), "only the growth is reserved")
	require.Equal(t, charged+5, engine.qRetainedBytes.Load())
	require.NoError(t, notify(qTestNotification(&sequence, qTestSlotBytes+100), 0))
	require.Equal(t, int64(100), engine.qRetainedBytes.Load())
	qTestRequireBudgets(t, engine, bytesBefore, transfersBefore)
}

func TestQBlock1FinalResponseIsCharged(t *testing.T) {
	for name, tc := range map[string]struct {
		respond func(*pool.Message)
		// free is room for the upload and its response, but too little for the
		// final response as well.
		free int64
	}{
		"options": {func(response *pool.Message) {
			response.SetCode(codes.Changed)
			qTestPad(response)
		}, qTestPaddingCost},
		// The body of a 2.00 is not cut into Q-Block2 payloads.
		"unsent content": {func(response *pool.Message) {
			response.SetCode(codes.Created - 1)
			response.SetBody(bytes.NewReader(make([]byte, 2*qTestPaddingCost)))
		}, 5 * qTestPaddingCost / 2},
	} {
		t.Run(name, func(t *testing.T) {
			bytesBefore, transfersBefore := qRetainedBytes.Load(), qRetainedTransfers.Load()
			f := newQ1ScheduleFixture(t, nil)
			calls := 0
			upload := func() *pool.Message {
				req := f.request(message.NonConfirmable, 0, false, 16, nil)
				defer f.cc.ReleaseMessage(req)
				w := responsewriter.New(f.cc.AcquireMessage(req.Context()), f.cc)
				require.True(t, f.b.Handle(w, req, SZX16, q1TestRemote,
					func(w *responsewriter.ResponseWriter[*qTestTransport], _ *pool.Message) {
						calls++
						tc.respond(w.Message())
					}))
				return w.Message()
			}

			code := upload().Code()
			require.Greater(t, f.transfer().bytes, int64(qTestPaddingCost))
			require.Equal(t, code, upload().Code())
			require.Equal(t, 1, calls)
			f.b.CheckExpirations(time.Now().Add(time.Hour))
			require.Zero(t, f.b.qRetainedBytes.Load())
			require.Zero(t, f.b.q1ReceiveBytes)

			// Without room to keep it, the response is still sent, but a
			// repeated payload is not answered from it.
			unfill := qTestFillBytes(f.b, tc.free)
			require.Equal(t, code, upload().Code())
			unfill()
			require.Zero(t, f.transfer().bytes)
			f.requireNoResponse(upload())
			require.Equal(t, 2, calls)
			qTestRequireBudgets(t, f.b, bytesBefore, transfersBefore)
		})
	}
}

// sizedBody calls measured when its size is looked up.
type sizedBody struct {
	*bytes.Reader
	measured func()
}

func (b *sizedBody) Seek(offset int64, whence int) (int64, error) {
	if whence == io.SeekEnd {
		b.measured()
	}
	return b.Reader.Seek(offset, whence)
}

// The final response takes over what the upload held. Other connections may use
// up the rest of the budget meanwhile: only the growth has to fit.
func TestQBlock1FinalResponseKeepsTheBytesOfItsUpload(t *testing.T) {
	const held = 100
	for name, tc := range map[string]struct {
		cost, free int64
		kept       bool
	}{
		"smaller":              {cost: held - 1, kept: true},
		"same":                 {cost: held, kept: true},
		"larger":               {cost: held + 1, free: 1, kept: true},
		"larger, without room": {cost: held + 1},
	} {
		t.Run(name, func(t *testing.T) {
			bytesBefore, transfersBefore := qRetainedBytes.Load(), qRetainedTransfers.Load()
			engine := New(&qTestTransport{testClient: newTestClient(), jobs: make(map[string]qBlockTestJob)}, nil)
			defer engine.CloseQBlockTransfers()
			require.True(t, engine.qReserveBytes(held))
			engine.q1ReceiveBytes = held
			transfer := &q1ReceiveTransfer{bytes: held}
			response := engine.cc.AcquireMessage(t.Context())
			response.SetCode(codes.Changed)
			var unfill func()
			response.SetBody(&sizedBody{
				Reader: bytes.NewReader(make([]byte, qBlockMaxSZX.Size()+tc.cost)),
				measured: func() {
					if unfill == nil {
						unfill = qTestFillBytes(engine, tc.free)
					}
				},
			})

			engine.q1ReceiveMu.Lock()
			engine.keepQ1ResponseLocked(transfer, response)
			engine.q1ReceiveMu.Unlock()
			unfill()

			want := int64(0)
			if tc.kept {
				want = tc.cost
				require.Same(t, response, transfer.response)
				engine.cc.ReleaseMessage(response)
			} else {
				require.Nil(t, transfer.response)
			}
			require.Equal(t, want, transfer.bytes)
			require.Equal(t, want, engine.q1ReceiveBytes)
			require.Equal(t, want, engine.qRetainedBytes.Load())
			engine.qReleaseBytes(transfer.bytes)
			qTestRequireBudgets(t, engine, bytesBefore, transfersBefore)
		})
	}
}
