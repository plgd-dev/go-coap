package qblock

import (
	"bytes"
	"context"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/plgd-dev/go-coap/v3/message"
	"github.com/plgd-dev/go-coap/v3/message/codes"
	"github.com/plgd-dev/go-coap/v3/message/pool"
	"github.com/plgd-dev/go-coap/v3/net/oscore"
	"github.com/stretchr/testify/require"
)

func TestQBlockEngineBudgetHoldsMaximumUploadAndResponse(t *testing.T) {
	// The smallest block size yields the most blocks for a body, but an
	// assembly never tracks more than MaxTrackedBlocks of them.
	minBlockSize := SZX16.Size()
	uploadBlocks := min((int64(DefaultMaxBodySize)+minBlockSize-1)/minBlockSize, int64(MaxTrackedBlocks))
	require.Equal(t, int64(MaxTrackedBlocks), uploadBlocks)
	_, err := NewAssembly(SZX16, int64(DefaultMaxBodySize), DefaultMaxBodySize, MaxTrackedBlocks)
	require.ErrorIs(t, err, ErrQBlockTooLarge, "a smaller block size cannot exceed MaxTrackedBlocks")
	_, err = NewAssembly(SZX256, int64(DefaultMaxBodySize), DefaultMaxBodySize, MaxTrackedBlocks)
	require.NoError(t, err, "SZX256 reaches MaxTrackedBlocks for a maximum body")

	bookkeeping := uploadBlocks * qBlockOverhead
	require.Equal(t, int64(6<<20), bookkeeping)
	upload := int64(DefaultMaxBodySize) + bookkeeping
	require.LessOrEqual(t, upload+DefaultMaxBodySize, int64(qEngineMaxBytes),
		"a maximum upload and a maximum cached response must fit in one engine budget")

	maxQ1Body := int64(qEngineMaxBytes) - bookkeeping
	require.Equal(t, qEngineMaxQ1BodySize, maxQ1Body)
	require.Equal(t, int64(34<<20), maxQ1Body)
}

func TestQBlockEngineBudgetIsolation(t *testing.T) {
	bytesBefore, transfersBefore := qRetainedBytes.Load(), qRetainedTransfers.Load()
	first, second := New(newTestClient(), nil), New(newTestClient(), nil)
	require.True(t, first.qReserveBytes(qEngineMaxBytes))
	require.False(t, first.qReserveBytes(1))
	require.True(t, second.qReserveBytes(qEngineMaxBytes))
	for range qEngineMaxTransfers {
		require.True(t, first.qReserveTransfer())
	}
	require.False(t, first.qReserveTransfer())
	require.True(t, second.qReserveTransfer())
	require.Equal(t, bytesBefore+2*qEngineMaxBytes, qRetainedBytes.Load())
	require.Equal(t, transfersBefore+qEngineMaxTransfers+1, qRetainedTransfers.Load())
	first.qReleaseBytes(qEngineMaxBytes)
	second.qReleaseBytes(qEngineMaxBytes)
	for range qEngineMaxTransfers {
		first.qReleaseTransfer()
	}
	second.qReleaseTransfer()
	require.Zero(t, first.qRetainedBytes.Load())
	require.Zero(t, first.qRetainedTransfers.Load())
	require.Zero(t, second.qRetainedBytes.Load())
	require.Zero(t, second.qRetainedTransfers.Load())
	require.Equal(t, bytesBefore, qRetainedBytes.Load())
	require.Equal(t, transfersBefore, qRetainedTransfers.Load())
}

func TestQBlockGlobalBudgetFailureRollsBackEngine(t *testing.T) {
	bytesBefore, transfersBefore := qRetainedBytes.Load(), qRetainedTransfers.Load()
	reservedBytes := int64(qProcessMaxBytes) - bytesBefore
	reservedTransfers := int64(qProcessMaxTransfers) - transfersBefore
	qRetainedBytes.Add(reservedBytes)
	qRetainedTransfers.Add(reservedTransfers)
	defer qRetainedBytes.Add(-reservedBytes)
	defer qRetainedTransfers.Add(-reservedTransfers)
	b := New(newTestClient(), nil)
	require.False(t, b.qReserveBytes(1))
	require.False(t, b.qReserveTransfer())
	require.False(t, b.qReserveBytes(-1))
	require.Zero(t, b.qRetainedBytes.Load())
	require.Zero(t, b.qRetainedTransfers.Load())
	require.Equal(t, int64(qProcessMaxBytes), qRetainedBytes.Load())
	require.Equal(t, int64(qProcessMaxTransfers), qRetainedTransfers.Load())
}

func TestQBlockConcurrentEngineBudget(t *testing.T) {
	bytesBefore, transfersBefore := qRetainedBytes.Load(), qRetainedTransfers.Load()
	b := New(newTestClient(), nil)
	var wg sync.WaitGroup
	for range 256 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if b.qReserveBytes(1 << 20) {
				b.qReleaseBytes(1 << 20)
			}
			if b.qReserveTransfer() {
				b.qReleaseTransfer()
			}
		}()
	}
	wg.Wait()
	require.Zero(t, b.qRetainedBytes.Load())
	require.Zero(t, b.qRetainedTransfers.Load())
	require.Equal(t, bytesBefore, qRetainedBytes.Load())
	require.Equal(t, transfersBefore, qRetainedTransfers.Load())
}

func TestQBlockCombinedBudgetLifecycle(t *testing.T) {
	bytesBefore, transfersBefore := qRetainedBytes.Load(), qRetainedTransfers.Load()
	b := New(newTestClient(), nil)
	defer b.CloseQBlockTransfers()
	request := pool.NewMessage(context.Background())
	request.SetType(message.NonConfirmable)
	p := q1Parameters{szx: SZX16, bodySize: 32, num: 0, more: true}
	transfer, err := b.q1TransferLocked(request, "incoming", p)
	require.NoError(t, err)
	transfer.expires = time.Now().Add(time.Hour)
	_, _, err = b.addQ1PayloadLocked(request, "incoming", transfer, transfer.assembly, p, make([]byte, 16))
	require.NoError(t, err)
	_, duplicate, err := b.addQ1PayloadLocked(request, "incoming", transfer, transfer.assembly, p, make([]byte, 16))
	require.NoError(t, err)
	require.True(t, duplicate)
	require.Equal(t, qBlockCost(make([]byte, 16)), b.qRetainedBytes.Load())

	response := pool.NewMessage(context.Background())
	response.SetBody(bytes.NewReader([]byte{1}))
	for i := 1; i < qEngineMaxTransfers; i++ {
		key := fmt.Sprint(i)
		require.NoError(t, b.cacheQBlock2Response(context.Background(), key, key, response, message.NonConfirmable, SZX16))
	}
	require.Equal(t, int64(qEngineMaxTransfers), b.qRetainedTransfers.Load())
	bytesAtLimit := b.qRetainedBytes.Load()
	require.ErrorIs(t, b.cacheQBlock2Response(context.Background(), "overflow", "", response, message.NonConfirmable, SZX16), ErrQBlockTooLarge)
	require.Equal(t, bytesAtLimit, b.qRetainedBytes.Load(), "failed slot reservation releases its bytes")

	b.CheckExpirations(time.Now().Add(2 * time.Hour))
	require.Zero(t, b.qRetainedBytes.Load())
	require.Zero(t, b.qRetainedTransfers.Load())
	require.NoError(t, b.cacheQBlock2Response(context.Background(), "again", "", response, message.NonConfirmable, SZX16))
	b.CloseQBlockTransfers()
	b.CloseQBlockTransfers()
	require.ErrorIs(t, b.cacheQBlock2Response(context.Background(), "closed", "", response, message.NonConfirmable, SZX16), context.Canceled)
	require.Zero(t, b.qRetainedBytes.Load())
	require.Zero(t, b.qRetainedTransfers.Load())
	require.Equal(t, bytesBefore, qRetainedBytes.Load())
	require.Equal(t, transfersBefore, qRetainedTransfers.Load())
}

type clientBodyTestTransport struct {
	*qTestTransport
	exchange *qRefusalExchange
}

func (c *clientBodyTestTransport) OpenQBlockExchange(context.Context, message.Token) (Exchange, error) {
	return c.exchange, nil
}

// Uploads and retained responses are started by any datagram that carries the
// address of a peer. With every slot and every byte of their budgets taken,
// per engine and per process, a request of the application, the response to
// a request sent with Q-Block1, and a notification are still received whole.
func TestQBlockClientBodiesDoNotCompeteWithPeerBodies(t *testing.T) {
	bytesBefore, transfersBefore := qRetainedClientBytes.Load(), qRetainedClientTransfers.Load()
	cc := &clientBodyTestTransport{
		qTestTransport: &qTestTransport{testClient: newTestClient(), jobs: make(map[string]qBlockTestJob)},
	}
	b := New(cc, nil)
	defer b.CloseQBlockTransfers()
	upload := pool.NewMessage(context.Background())
	upload.SetType(message.NonConfirmable)
	for i := range qEngineMaxTransfers {
		_, err := b.q1TransferLocked(upload, fmt.Sprint(i), q1Parameters{szx: SZX16, bodySize: 32, more: true})
		require.NoError(t, err)
	}
	require.True(t, b.qReserveBytes(qEngineMaxBytes))
	defer b.qReleaseBytes(qEngineMaxBytes)
	processBytes := qProcessMaxBytes - qRetainedBytes.Load()
	processTransfers := qProcessMaxTransfers - qRetainedTransfers.Load()
	qRetainedBytes.Add(processBytes)
	qRetainedTransfers.Add(processTransfers)
	defer qRetainedBytes.Add(-processBytes)
	defer qRetainedTransfers.Add(-processTransfers)

	sequence := uint32(10)
	for name, receive := range map[string]func(*pool.Message) (*pool.Message, error){
		"request": func(req *pool.Message) (*pool.Message, error) {
			return b.DoQBlock2(req, SZX16, nil)
		},
		"request with body": func(req *pool.Message) (*pool.Message, error) {
			req.SetCode(codes.POST)
			req.SetBody(bytes.NewReader([]byte{1}))
			return b.DoQBlock1(req, SZX16, 1024, nil)
		},
		"notification": func(req *pool.Message) (*pool.Message, error) {
			req.SetObserve(0)
			return b.ReceiveQBlock2(req, SZX16, cc.exchange, qObservePayload(t, SZX16, 0, 32, 1, &sequence))
		},
	} {
		t.Run(name, func(t *testing.T) {
			cc.exchange = &qRefusalExchange{t: t, steps: []qRefusalStep{
				{msg: qObservePayload(t, SZX16, 0, 32, 1, nil)},
				{msg: qObservePayload(t, SZX16, 1, 32, 1, nil)},
			}}
			req := pool.NewMessage(context.Background())
			req.SetCode(codes.GET)
			req.SetToken([]byte("request"))
			req.SetType(message.NonConfirmable)
			response, err := receive(req)
			require.NoError(t, err)
			defer cc.ReleaseMessage(response)
			body, err := response.ReadBody()
			require.NoError(t, err)
			require.Equal(t, bytes.Repeat([]byte{1}, 32), body)
			require.Equal(t, bytesBefore, qRetainedClientBytes.Load())
			require.Equal(t, transfersBefore, qRetainedClientTransfers.Load())
		})
	}
}

// The budgets of client bodies are limits too: at each of them, in slots or
// in bytes, of the engine or of the process, a further body is refused before
// anything is sent, its first message is released once, and nothing stays
// charged. A notification was acknowledged when it came, so it needs no slot.
func TestQBlockClientBodyBudgets(t *testing.T) {
	bytesBefore, transfersBefore := qRetainedClientBytes.Load(), qRetainedClientTransfers.Load()
	cc := newQReleaseTracker()
	b := New(cc, nil)
	defer b.CloseQBlockTransfers()
	sequence := uint32(10)
	for _, test := range []struct {
		name    string
		counter *atomic.Int64
		limit   int64
		slots   bool
	}{
		{"engine slots", &b.qRetainedClientTransfers, qEngineMaxTransfers, true},
		{"process slots", &qRetainedClientTransfers, qProcessMaxTransfers, true},
		{"engine bytes", &b.qRetainedClientBytes, qEngineMaxBytes, false},
		{"process bytes", &qRetainedClientBytes, qProcessMaxBytes, false},
	} {
		t.Run(test.name, func(t *testing.T) {
			reserved := test.limit - test.counter.Load()
			test.counter.Add(reserved)
			exchange := &qRefusalExchange{t: t}
			initial := qObservePayload(t, SZX16, 0, 32, 1, &sequence)
			if test.slots {
				notification, errN := b.ReceiveQBlock2(qRefusalObserveRequest(), SZX16, exchange, qObservePayload(t, SZX16, 0, 10, 1, &sequence))
				require.NoError(t, errN)
				cc.ReleaseMessage(notification)
				cc.ReleaseMessage(initial)
				// A request that is not sent yet.
				response, err := b.ReceiveQBlock2(qRefusalObserveRequest(), SZX16, exchange, nil)
				test.counter.Add(-reserved)
				require.ErrorIs(t, err, ErrQBlockTooLarge)
				require.Nil(t, response)
				require.Empty(t, exchange.sent)
				return
			}
			response, err := b.ReceiveQBlock2(qRefusalObserveRequest(), SZX16, exchange, initial)
			test.counter.Add(-reserved)
			require.ErrorIs(t, err, ErrQBlockTooLarge)
			require.Nil(t, response)
			require.Empty(t, exchange.sent)
			require.Equal(t, 1, cc.released[initial])
		})
		require.Zero(t, b.qRetainedClientBytes.Load())
		require.Zero(t, b.qRetainedClientTransfers.Load())
		require.Equal(t, bytesBefore, qRetainedClientBytes.Load())
		require.Equal(t, transfersBefore, qRetainedClientTransfers.Load())
	}
}

func TestQBlockBudgetValidationFailureCleanup(t *testing.T) {
	bytesBefore, transfersBefore := qRetainedBytes.Load(), qRetainedTransfers.Load()
	b := New(newTestClient(), nil)
	defer b.CloseQBlockTransfers()
	request := pool.NewMessage(context.Background())
	request.SetType(message.NonConfirmable)
	p := q1Parameters{szx: SZX16, bodySize: 32, num: 0, more: true}
	transfer, err := b.q1TransferLocked(request, "incoming", p)
	require.NoError(t, err)
	_, _, err = b.addQ1PayloadLocked(request, "incoming", transfer, transfer.assembly, p, make([]byte, 16))
	require.NoError(t, err)
	p.num = 2
	p.more = false
	_, _, err = b.addQ1PayloadLocked(request, "incoming", transfer, transfer.assembly, p, nil)
	require.ErrorIs(t, err, ErrQBlockInvalidNUM)
	// The error ends the body: its payloads are released at once, and the
	// ended transfer, kept to answer later payloads of the body, until it
	// expires.
	require.Len(t, b.q1Receivers, 1)
	require.True(t, transfer.completed)
	require.Nil(t, transfer.assembly)
	require.Zero(t, b.qRetainedBytes.Load())
	require.Equal(t, int64(1), b.qRetainedTransfers.Load())
	b.CheckExpirations(time.Now().Add(b.q1EndedWindow()))
	require.Empty(t, b.q1Receivers)
	require.Zero(t, b.qRetainedTransfers.Load())

	response := pool.NewMessage(context.Background())
	response.SetBody(bytes.NewReader([]byte{1}))
	response.SetOptionBytes(message.ETag, make([]byte, 9))
	require.ErrorIs(t, b.cacheQBlock2Response(context.Background(), "invalid", "", response, message.NonConfirmable, SZX16), ErrQBlockInvalidSize)
	require.Zero(t, b.qRetainedBytes.Load())
	require.Zero(t, b.qRetainedTransfers.Load())
	require.Equal(t, bytesBefore, qRetainedBytes.Load())
	require.Equal(t, transfersBefore, qRetainedTransfers.Load())
}

func TestQBlockBudgetPreservesMaximumBody(t *testing.T) {
	bytesBefore, transfersBefore := qRetainedBytes.Load(), qRetainedTransfers.Load()
	b := New(newTestClient(), nil)
	defer b.CloseQBlockTransfers()
	response := pool.NewMessage(context.Background())
	response.SetBody(bytes.NewReader(make([]byte, q1DefaultMaxBodySize)))
	for _, key := range []string{"first", "second"} {
		require.NoError(t, b.cacheQBlock2Response(context.Background(), key, "", response, message.NonConfirmable, SZX16))
	}
	require.Equal(t, int64(2*q1DefaultMaxBodySize), b.qRetainedBytes.Load())
	response.SetBody(bytes.NewReader(make([]byte, qEngineMaxBytes-2*q1DefaultMaxBodySize)))
	require.NoError(t, b.cacheQBlock2Response(context.Background(), "third", "", response, message.NonConfirmable, SZX16))
	require.Equal(t, int64(qEngineMaxBytes), b.qRetainedBytes.Load())
	response.SetBody(bytes.NewReader([]byte{1}))
	require.ErrorIs(t, b.cacheQBlock2Response(context.Background(), "overflow", "", response, message.NonConfirmable, SZX16), ErrQBlockTooLarge)
	b.CloseQBlockTransfers()
	require.Zero(t, b.qRetainedBytes.Load())
	require.Zero(t, b.qRetainedTransfers.Load())
	require.Equal(t, bytesBefore, qRetainedBytes.Load())
	require.Equal(t, transfersBefore, qRetainedTransfers.Load())
}

func TestQBlockOSCOREReceiveLimitsAndRetransmission(t *testing.T) {
	bytesBefore, transfersBefore := qRetainedBytes.Load(), qRetainedTransfers.Load()
	b := New(newTestClient(), nil)
	defer b.CloseQBlockTransfers()

	request := pool.NewMessage(context.Background())
	firstInfo := oscore.RequestInfo{Protected: true, RecipientID: []byte("first")}
	request.SetContext(oscore.ContextWithRequestInfo(request.Context(), firstInfo))
	requestInfo, hasRequestInfo := oscore.RequestInfoFromContext(request.Context())
	require.True(t, hasRequestInfo)
	require.True(t, requestInfo.Protected)
	p := q1Parameters{szx: SZX16, bodySize: 32, num: 0, more: true}
	firstKey := qTransferKey(request, nil, []byte("tag"), false)
	transfer, err := b.q1TransferLocked(request, firstKey, p)
	require.NoError(t, err)
	transfer.expires = time.Now().Add(time.Hour)

	secondRequest := pool.NewMessage(context.Background())
	secondRequest.SetContext(oscore.ContextWithRequestInfo(secondRequest.Context(), oscore.RequestInfo{
		Protected:   true,
		RecipientID: []byte("second"),
	}))
	secondKey := qTransferKey(secondRequest, nil, []byte("tag"), false)
	require.NotEqual(t, firstKey, secondKey, "distinct OSCORE identities must not share a Q-Block1 transfer")
	originalTransfer, err := b.q1TransferLocked(request, firstKey, p)
	require.NoError(t, err)
	require.Same(t, transfer, originalTransfer, "the original identity's transfer must remain usable")

	payload := bytes.Repeat([]byte{1}, 16)
	_, duplicate, err := b.addQ1PayloadLocked(request, firstKey, transfer, transfer.assembly, p, payload)
	require.NoError(t, err)
	require.False(t, duplicate)
	_, duplicate, err = b.addQ1PayloadLocked(request, firstKey, transfer, transfer.assembly, p, payload)
	require.NoError(t, err)
	require.True(t, duplicate)
	require.Len(t, b.q1Receivers, 1)
	require.Len(t, transfer.assembly.blocks, 1)
	require.Equal(t, qBlockCost(payload), transfer.bytes)
	require.Equal(t, bytesBefore+qBlockCost(payload), qRetainedBytes.Load())
	require.Equal(t, transfersBefore+1, qRetainedTransfers.Load())

	maxBody := New(newTestClient(), nil)
	defer maxBody.CloseQBlockTransfers()
	maxBodyRequest := pool.NewMessage(context.Background())
	maxBodyRequest.SetContext(oscore.ContextWithRequestInfo(maxBodyRequest.Context(), oscore.RequestInfo{Protected: true}))
	maxBodyParams := q1Parameters{szx: SZX1024, bodySize: q1DefaultMaxBodySize}
	maxBodyTransfer, err := maxBody.q1TransferLocked(maxBodyRequest, "maximum-body", maxBodyParams)
	require.NoError(t, err)
	require.Equal(t, int64(q1DefaultMaxBodySize), maxBodyTransfer.assembly.bodySize)
	overBodyParams := maxBodyParams
	overBodyParams.bodySize++
	_, err = maxBody.q1TransferLocked(maxBodyRequest, "over-body", overBodyParams)
	require.ErrorIs(t, err, ErrQBlockTooLarge)

	trackedBlocks := New(newTestClient(), nil)
	defer trackedBlocks.CloseQBlockTransfers()
	trackedRequest := pool.NewMessage(context.Background())
	trackedRequest.SetContext(oscore.ContextWithRequestInfo(trackedRequest.Context(), oscore.RequestInfo{Protected: true}))
	overTrackedParams := q1Parameters{
		szx: SZX16, bodySize: uint32((q1MaxTrackedBlocks + 1) * int(SZX16.Size())),
	}
	_, err = trackedBlocks.q1TransferLocked(trackedRequest, "over-tracked", overTrackedParams)
	require.ErrorIs(t, err, ErrQBlockTooLarge)
	_, err = NewAssembly(SZX16, int64(q1MaxTrackedBlocks)*SZX16.Size(),
		q1DefaultMaxBodySize, q1MaxTrackedBlocks)
	require.NoError(t, err, "exact tracked-block limit remains supported")

	transferLimit := New(newTestClient(), nil)
	transferLimitRequest := pool.NewMessage(context.Background())
	transferLimitRequest.SetContext(oscore.ContextWithRequestInfo(
		transferLimitRequest.Context(), oscore.RequestInfo{Protected: true}))
	for i := range 4096 {
		transferLimit.q1Receivers[fmt.Sprint(i)] = &q1ReceiveTransfer{}
	}
	_, err = transferLimit.q1TransferLocked(transferLimitRequest, "over-transfers",
		q1Parameters{szx: SZX16, bodySize: 16})
	require.ErrorIs(t, err, errReceivingMessagesCacheFull)
	clear(transferLimit.q1Receivers)
	transferLimit.CloseQBlockTransfers()

	q2TransferLimit := New(newTestClient(), nil)
	for i := range 4096 {
		q2TransferLimit.q2Senders[fmt.Sprint(i)] = &q2SendTransfer{}
	}
	response := pool.NewMessage(context.Background())
	response.SetBody(bytes.NewReader([]byte{1}))
	protectedContext := oscore.ContextWithRequestInfo(context.Background(), oscore.RequestInfo{Protected: true})
	err = q2TransferLimit.cacheQBlock2Response(protectedContext, "over-transfers", "", response, message.NonConfirmable, SZX16)
	require.ErrorIs(t, err, ErrQBlockTooLarge)
	clear(q2TransferLimit.q2Senders)
	q2TransferLimit.CloseQBlockTransfers()
	q2TransferLimit.cc.ReleaseMessage(response)

	maxBody.CloseQBlockTransfers()
	trackedBlocks.CloseQBlockTransfers()
	b.CloseQBlockTransfers()
	require.Equal(t, bytesBefore, qRetainedBytes.Load())
	require.Equal(t, transfersBefore, qRetainedTransfers.Load())
}

// The ETag that a retained response without one gets is charged as its other
// options are.
func TestQ2CostIncludesAddedETag(t *testing.T) {
	for _, mode := range []message.Type{message.Confirmable, message.NonConfirmable} {
		for _, options := range []int{0, 7, 8, 100} {
			response := pool.NewMessage(context.Background())
			for range options {
				response.AddOptionBytes(message.LocationQuery, []byte("a"))
			}
			response.SetBody(bytes.NewReader(make([]byte, 2048)))
			cost := q2Cost(response, 2048, mode, false)
			require.NoError(t, ensureQ2ETag(response))
			require.Equal(t, q2Cost(response, 2048, mode, false), cost, "%v with %d options", mode, options)
		}
	}
}
