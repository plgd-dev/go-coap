package qblock

import (
	"context"
	"sync/atomic"

	"github.com/plgd-dev/go-coap/v3/message"
	"github.com/plgd-dev/go-coap/v3/message/pool"
)

// Each engine shares one quota across Q1 receivers and Q2 senders. These
// connection-level limits are also charged to the process-wide ceilings.
// Observations have budgets of their own (qEngineMaxObservations), so that
// registrations, which may stay idle for long, cannot take the transfer slots
// that bodies of this or other peers need. Client bodies, the responses and
// notifications received for a request of the application, are charged to
// counters of their own (qReserveClientBytes, qReserveClientTransfer) with
// limits of the same size, in slots and in bytes, per engine and per process:
// a Q1 receiver or a Q2 sender is started by any datagram that carries the
// address of a peer, and must not use up the room that client bodies need.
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
	// qOptionOverhead is what one option costs, besides its value, in each
	// copy of a retained response: a 32-byte entry of the option table, and
	// as much again because the table may double when an option is added to
	// the copy. The first qFreeOptionBytes of every copy are not charged: the
	// slot of the response pays for them (qOptionsCost).
	qOptionOverhead  int64 = 64
	qFreeOptionBytes int64 = 512
	// qMaxETagSize is the size of the longest ETag (RFC 7252 section 5.10).
	qMaxETagSize int64 = 8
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
	qRetainedBytes           atomic.Int64
	qRetainedTransfers       atomic.Int64
	qRetainedObservations    atomic.Int64
	qRetainedClientBytes     atomic.Int64
	qRetainedClientTransfers atomic.Int64
)

func qBlockCost(payload []byte) int64 {
	return int64(len(payload)) + qBlockOverhead
}

// qOptionsCost returns what a single retained copy of the options of response
// is charged. Their count and their sizes are up to the peer whose response a
// handler passes on, and an option without a value, one byte on the wire,
// still occupies an entry of the option table. The options of an ordinary
// response are free.
func qOptionsCost(response *pool.Message) int64 {
	return qOptionsCostWith(response, 0)
}

// qOptionsCostWith is qOptionsCost when options that cost added follow.
func qOptionsCostWith(response *pool.Message, added int64) int64 {
	cost := added
	for _, option := range response.Options() {
		cost += int64(len(option.Value)) + qOptionOverhead
	}
	return max(0, cost-qFreeOptionBytes)
}

// q2Cost returns what response, whose body has size bytes, is charged when it
// is retained as a Q-Block2 transfer sent as mode. An observation slot pays for
// one block: an observation that has no body retained must not need bytes that
// other peers can hold, or its client would not learn of the new state.
func q2Cost(response *pool.Message, size int64, mode message.Type, observationSlot bool) int64 {
	if observationSlot {
		size = max(0, size-qBlockMaxSZX.Size())
	}
	return size + q2OptionsCost(response, mode)
}

// q2OptionsCost returns what the options of response are charged when it is
// retained as a Q-Block2 transfer sent as mode. Each payload carries all of
// them, so one copy is in the retained response and one in the payload on its
// way out. A CON payload is held twice more by the transport, encoded and
// queued for retransmission, until its ACK arrives or its transfer is retired.
// A response without an ETag gets one when it is copied (ensureQ2ETag).
func q2OptionsCost(response *pool.Message, mode message.Type) int64 {
	var added int64
	if !response.HasOption(message.ETag) {
		added = qMaxETagSize + qOptionOverhead
	}
	cost := qOptionsCostWith(response, added)
	if mode == message.NonConfirmable {
		return 2 * cost
	}
	return 4 * cost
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

func (b *Engine[C]) qReserveClientBytes(n int64) bool {
	if !qReserve(&b.qRetainedClientBytes, n, qEngineMaxBytes) {
		return false
	}
	if !qReserve(&qRetainedClientBytes, n, qProcessMaxBytes) {
		b.qRetainedClientBytes.Add(-n)
		return false
	}
	return true
}

func (b *Engine[C]) qReserveClientTransfer() bool {
	if !qReserve(&b.qRetainedClientTransfers, 1, qEngineMaxTransfers) {
		return false
	}
	if !qReserve(&qRetainedClientTransfers, 1, qProcessMaxTransfers) {
		b.qRetainedClientTransfers.Add(-1)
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

func (b *Engine[C]) qReleaseClientBytes(n int64) {
	b.qRetainedClientBytes.Add(-n)
	qRetainedClientBytes.Add(-n)
}

func (b *Engine[C]) qReleaseClientTransfer() {
	b.qRetainedClientTransfers.Add(-1)
	qRetainedClientTransfers.Add(-1)
}

// qReleaseResponse releases the budget of a retired Q-Block2 transfer: its
// bytes, unless a replacement borrows them (quotaLent), and its slot: the
// observation slot it took over from a retired observation (heldObservationSlot),
// none while it shares the slot of its active observation (observationSlot),
// and its transfer slot otherwise. q2SendMu must be held.
func (b *Engine[C]) qReleaseResponse(transfer *q2SendTransfer) {
	if !transfer.quotaLent {
		b.qReleaseBytes(transfer.cost)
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
		b.deleteQ1TransferLocked(key, transfer)
	}
	b.q1ReceiveBytes = 0
	b.q1ReceiveMu.Unlock()
	b.q2SendMu.Lock()
	b.q2Closed = true
	clear(b.qCanceledObservations)
	clear(b.qRenewals)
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
