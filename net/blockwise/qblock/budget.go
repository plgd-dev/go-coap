package qblock

import (
	"context"
	"sync/atomic"
)

// Each engine shares one quota across Q1 receivers, Q2 senders, and client
// bodies. These connection-level limits are also charged to the process-wide
// ceilings. Observations have budgets of their own (qEngineMaxObservations),
// so that registrations, which may stay idle for long, cannot take the
// transfer slots that bodies of this or other peers need.
//
// A retained assembly block costs its payload plus qBlockOverhead. A body has
// at most MaxTrackedBlocks blocks, so a DefaultMaxBodySize (16 MiB) upload
// costs at most 16 MiB + 65,536 * 96 B (6 MiB) of bookkeeping. qEngineMaxBytes
// (40 MiB) still holds that upload together with a DefaultMaxBodySize response
// cached for Q-Block2 (16 + 6 + 16 = 38 MiB).
const (
	qProcessMaxBytes           = 256 << 20
	qProcessMaxTransfers       = 8192
	qEngineMaxBytes            = 40 << 20
	qEngineMaxTransfers        = 128
	qBlockOverhead       int64 = 96
	// qEngineMaxQ1BodySize caps the Q-Block1 body size the engine admits and
	// advertises in the Size1 of a 4.13 response (34 MiB). It is a conservative
	// bound: it reserves bookkeeping for MaxTrackedBlocks blocks, although a
	// 34 MiB body has at most 34,816 blocks at SZX1024, and NewAssembly rejects
	// it at block sizes that would need more than MaxTrackedBlocks.
	qEngineMaxQ1BodySize = qEngineMaxBytes - MaxTrackedBlocks*qBlockOverhead
)

// The budget must leave room for a Q-Block1 body: this conversion of a
// constant fails to compile if qEngineMaxQ1BodySize is not positive.
const _ = uint64(qEngineMaxQ1BodySize - 1)

// An observation slot is held by a registered Q-Block2 observation together
// with its latest notification body, and after a terminal notification by that
// body alone until it is retired, so retained terminal bodies count towards
// these limits too. A registration claims its slot before its handler runs.
// Its bytes are charged to the byte budgets.
const (
	qProcessMaxObservations = 8192
	qEngineMaxObservations  = 128
)

// These process-wide ceilings also bound aggregate retention across server
// connections, not just the per-peer limits. They do not affect legacy bodies.
var (
	qRetainedBytes        atomic.Int64
	qRetainedTransfers    atomic.Int64
	qRetainedObservations atomic.Int64
)

func qBlockCost(payload []byte) int64 {
	return int64(len(payload)) + qBlockOverhead
}

func qReserve(counter *atomic.Int64, amount, limit int64) bool {
	if amount < 0 {
		return false
	}
	for {
		current := counter.Load()
		if amount > limit-current {
			return false
		}
		if counter.CompareAndSwap(current, current+amount) {
			return true
		}
	}
}

func (b *Engine[C]) qReserveBytes(n int64) bool {
	if !qReserve(&b.qRetainedBytes, n, qEngineMaxBytes) {
		return false
	}
	if !qReserve(&qRetainedBytes, n, qProcessMaxBytes) {
		b.qRetainedBytes.Add(-n)
		return false
	}
	return true
}

func (b *Engine[C]) qReserveTransfer() bool {
	if !qReserve(&b.qRetainedTransfers, 1, qEngineMaxTransfers) {
		return false
	}
	if !qReserve(&qRetainedTransfers, 1, qProcessMaxTransfers) {
		b.qRetainedTransfers.Add(-1)
		return false
	}
	return true
}

func (b *Engine[C]) qReserveObservation() bool {
	if !qReserve(&b.qRetainedObservations, 1, qEngineMaxObservations) {
		return false
	}
	if !qReserve(&qRetainedObservations, 1, qProcessMaxObservations) {
		b.qRetainedObservations.Add(-1)
		return false
	}
	return true
}

func (b *Engine[C]) qReleaseObservation() {
	b.qRetainedObservations.Add(-1)
	qRetainedObservations.Add(-1)
}

func (b *Engine[C]) qReleaseBytes(n int64) {
	b.qRetainedBytes.Add(-n)
	qRetainedBytes.Add(-n)
}

func (b *Engine[C]) qReleaseTransfer() {
	b.qRetainedTransfers.Add(-1)
	qRetainedTransfers.Add(-1)
}

// qReleaseResponse releases the budget of a retired Q-Block2 transfer: its
// bytes, unless a replacement borrows them (quotaLent), and its slot: the
// observation slot it took over from a retired observation (heldObservationSlot),
// none while it shares the slot of its active observation (observationSlot),
// and its transfer slot otherwise. q2SendMu must be held.
func (b *Engine[C]) qReleaseResponse(transfer *q2SendTransfer) {
	if !transfer.quotaLent {
		b.qReleaseBytes(transfer.size)
	}
	switch {
	case transfer.heldObservationSlot:
		b.forgetQTerminalObservationLocked(transfer)
		b.qReleaseObservation()
	case !transfer.observationSlot:
		b.qReleaseTransfer()
	}
}

// CloseQBlockTransfers releases datagram body state when its owning connection
// closes. It is idempotent and prevents new Q state from being retained.
func (b *Engine[C]) CloseQBlockTransfers() {
	b.q1ReceiveMu.Lock()
	b.q1Closed = true
	for key, transfer := range b.q1Receivers {
		delete(b.q1Receivers, key)
		b.qReleaseBytes(transfer.bytes)
		b.qReleaseTransfer()
		if transfer.response != nil {
			b.cc.ReleaseMessage(transfer.response)
		}
	}
	b.q1ReceiveBytes = 0
	b.q1ReceiveMu.Unlock()
	b.q2SendMu.Lock()
	b.q2Closed = true
	clear(b.qCanceledObservations)
	for key := range b.qObservations {
		b.qReleaseObservation()
		delete(b.qObservations, key)
	}
	for key, transfer := range b.q2Senders {
		delete(b.q2Senders, key)
		b.cancelQ2PendingSendsLocked(transfer)
		b.cancelQ2JobLocked(key)
		b.qReleaseResponse(transfer)
		b.cc.ReleaseMessage(transfer.message)
	}
	clear(b.qTerminalObservations)
	b.q2SendBytes = 0
	b.q2SendMu.Unlock()
}

func qClosedError(closed bool) error {
	if closed {
		return context.Canceled
	}
	return nil
}
