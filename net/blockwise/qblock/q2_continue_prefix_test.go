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
	udpcoder "github.com/plgd-dev/go-coap/v3/udp/coder"
	"github.com/stretchr/testify/require"
)

// q2PrefixTestRun answers request through handleQBlock2, runs the payload
// jobs scheduled so far once, so that no NON_TIMEOUT passes, and returns the
// NUMs of every payload sent.
func q2PrefixTestRun(t *testing.T, engine *Engine[*qTestTransport], cc *qTestTransport, request *pool.Message, body []byte) []int64 {
	t.Helper()
	return q2PrefixTestRunAt(t, engine, cc, request, SZX16, body)
}

// q2PrefixTestRunAt is q2PrefixTestRun with maxSZX as the largest block size
// the server sends.
func q2PrefixTestRunAt(t *testing.T, engine *Engine[*qTestTransport], cc *qTestTransport, request *pool.Message, maxSZX SZX,
	body []byte,
) []int64 {
	t.Helper()
	writer := responsewriter.New(cc.AcquireMessage(request.Context()), cc)
	defer func() { cc.ReleaseMessage(writer.Message()) }()
	require.NoError(t, engine.handleQBlock2(writer, request, maxSZX, nil,
		func(w *responsewriter.ResponseWriter[*qTestTransport], _ *pool.Message) {
			require.NoError(t, w.SetResponse(codes.Content, message.TextPlain, bytes.NewReader(body)))
		}))
	var nums []int64
	if value, err := writer.Message().GetOptionUint32(message.QBlock2); err == nil {
		_, num, _, err := DecodeQBlockOption(value)
		require.NoError(t, err)
		nums = append(nums, num)
	}
	jobs := cc.jobs
	cc.jobs = make(map[string]qBlockTestJob)
	for _, job := range jobs {
		require.NoError(t, job.run())
	}
	for _, sent := range cc.sent {
		value, err := sent.GetOptionUint32(message.QBlock2)
		require.NoError(t, err)
		_, num, _, err := DecodeQBlockOption(value)
		require.NoError(t, err)
		nums = append(nums, num)
	}
	cc.sent = nil
	return nums
}

// q2PrefixControl is a Q-Block2 option of a request built by qTestRequest.
type q2PrefixControl = struct {
	num  int64
	more bool
}

// newQ2PrefixTest returns an engine and the body of three sets that
// q2PrefixTestRun answers requests with.
func newQ2PrefixTest(t *testing.T) (*Engine[*qTestTransport], *qTestTransport, []byte) {
	t.Helper()
	cc := &qTestTransport{testClient: newTestClient(), jobs: make(map[string]qBlockTestJob)}
	engine := New(cc, func(err error) { t.Error(err) })
	t.Cleanup(engine.CloseQBlockTransfers)
	return engine, cc, bytes.Repeat([]byte{7}, int(SZX16.Size()*3*engine.config.MaxPayloads))
}

// A client whose Continue was lost asks for the missing set without the M
// bit (RFC 9177 Section 4.4) and then sends a Continue for the set after it.
// That Continue must be served: the payloads of the recovered set were sent.
func TestQBlock2ContinueAfterRecoveredSetIsServed(t *testing.T) {
	engine, cc, body := newQ2PrefixTest(t)
	maxPayloads := engine.config.MaxPayloads
	first := q2PrefixTestRun(t, engine, cc, qTestRequest(t, "t0", q2PrefixControl{0, true}), body)
	require.Len(t, first, int(maxPayloads))
	// Drop the next set that follows after NON_TIMEOUT: only the recovery job
	// below may send the second set.
	cc.jobs = make(map[string]qBlockTestJob)

	var missing []q2PrefixControl
	for num := maxPayloads; num < 2*maxPayloads; num++ {
		missing = append(missing, q2PrefixControl{num, false})
	}
	recovered := q2PrefixTestRun(t, engine, cc, qTestRequest(t, "t1", missing...), body)
	require.Len(t, recovered, int(maxPayloads))
	require.Equal(t, maxPayloads, recovered[0])

	requireQ2DeferredSetServed(t, engine, cc, qTestRequest(t, "t2", q2PrefixControl{2 * maxPayloads, true}))
}

// requireQ2DeferredSetServed checks that request, a Continue for the last set
// of body sent within the recovery window, claims its set instead of being
// dropped as one for a set never sent, and that its deferred job sends the set.
// The recovery window is set before the Continue is checked, so that it is
// still open however long the test is paused, and the claim and the deferred
// job are checked before any job runs. The context of request ends before its
// set is sent.
func requireQ2DeferredSetServed(t *testing.T, engine *Engine[*qTestTransport], cc *qTestTransport, request *pool.Message) {
	t.Helper()
	maxPayloads := engine.config.MaxPayloads
	transfer := q2OnlyTransfer(t, engine)
	recoveryUntil := time.Now().Add(time.Hour)
	engine.q2SendMu.Lock()
	transfer.recoveryUntil = recoveryUntil
	engine.q2SendMu.Unlock()
	cc.sent = nil
	ctx, cancel := context.WithCancel(request.Context())
	defer cancel()
	request.SetContext(ctx)

	writer := responsewriter.New(cc.AcquireMessage(request.Context()), cc)
	defer func() { cc.ReleaseMessage(writer.Message()) }()
	require.NoError(t, engine.handleQBlock2(writer, request, SZX16, nil,
		func(*responsewriter.ResponseWriter[*qTestTransport], *pool.Message) {
			t.Error("a Continue is answered from the retained body")
		}))
	require.False(t, writer.Message().HasOption(message.QBlock2), "a deferred set is sent by its job only")
	require.Empty(t, cc.sent)
	engine.q2SendMu.Lock()
	sentThrough := transfer.sentThrough
	engine.q2SendMu.Unlock()
	require.Equal(t, 2*maxPayloads, sentThrough, "the Continue after a recovered set must be served")
	require.Len(t, cc.jobs, 1)
	for _, job := range cc.jobs {
		require.Equal(t, recoveryUntil, job.deadline, "the set must wait for the recovery window")
	}

	engine.q2SendMu.Lock()
	transfer.recoveryUntil = time.Time{}
	engine.q2SendMu.Unlock()
	cancel()
	require.Equal(t, q2Range(2*maxPayloads, 3*maxPayloads-1), runQ2Jobs(t, cc))
	for _, sent := range cc.sentContexts[len(cc.sentContexts)-int(maxPayloads):] {
		require.NoError(t, sent.Err())
	}
}

// A client that asks for the missing blocks of a set out of order and then
// continues after the set must be served: every payload of the set was sent.
func TestQBlock2ContinueAfterOutOfOrderRecoveryIsServed(t *testing.T) {
	engine, cc, body := newQ2PrefixTest(t)
	maxPayloads := engine.config.MaxPayloads
	require.Len(t, q2PrefixTestRun(t, engine, cc, qTestRequest(t, "t0", q2PrefixControl{0, true}), body), int(maxPayloads))
	// Only the missing-block requests send the next set.
	cc.jobs = make(map[string]qBlockTestJob)

	var later []q2PrefixControl
	for num := maxPayloads + 1; num < 2*maxPayloads; num++ {
		later = append(later, q2PrefixControl{num, false})
	}
	require.Equal(t, q2Range(maxPayloads+1, 2*maxPayloads-1), q2PrefixTestRun(t, engine, cc, qTestRequest(t, "t1", later...), body))
	require.Equal(t, []int64{maxPayloads}, q2PrefixTestRun(t, engine, cc, qTestRequest(t, "t2", q2PrefixControl{maxPayloads, false}), body))

	requireQ2DeferredSetServed(t, engine, cc, qTestRequest(t, "t3", q2PrefixControl{2 * maxPayloads, true}))
}

// Every first payload counts as sent, also that of a CON response, whose
// Continues are not checked against the sent prefix. A NON Continue cannot
// reach a transfer that a CON request started: the reliability mode of a body
// does not change (RFC 9177 Section 4.4).
func TestQBlock2ConTransferRecordsFirstPayloadAndRejectsNonContinue(t *testing.T) {
	engine, cc, body := newQ2PrefixTest(t)
	maxPayloads := engine.config.MaxPayloads
	start := qTestRequest(t, "con", q2PrefixControl{0, true})
	start.SetType(message.Confirmable)
	require.Equal(t, q2Range(0, maxPayloads-1), q2PrefixTestRun(t, engine, cc, start, body))
	cc.jobs = make(map[string]qBlockTestJob)
	transfer := q2OnlyTransfer(t, engine)
	engine.q2SendMu.Lock()
	sentPrefix := transfer.sentPrefix
	engine.q2SendMu.Unlock()
	require.Equal(t, maxPayloads-1, sentPrefix)

	request := qTestRequest(t, "con", q2PrefixControl{maxPayloads, true})
	writer := responsewriter.New(cc.AcquireMessage(request.Context()), cc)
	defer func() { cc.ReleaseMessage(writer.Message()) }()
	err := engine.handleQBlock2(writer, request, SZX16, nil, func(*responsewriter.ResponseWriter[*qTestTransport], *pool.Message) {
		t.Error("a Continue is answered from the retained body")
	})
	require.ErrorIs(t, err, errQBlockBadOption)
	require.Empty(t, cc.jobs)
	require.Empty(t, cc.sent)
}

// q2OnlyTransfer returns the single retained transfer of engine. Its fields
// are read with q2SendMu held, and checked once it is released, so that a
// failed check does not leave the lock held for the cleanup.
func q2OnlyTransfer(t *testing.T, engine *Engine[*qTestTransport]) *q2SendTransfer {
	t.Helper()
	engine.q2SendMu.Lock()
	transfers := make([]*q2SendTransfer, 0, len(engine.q2Senders))
	for _, transfer := range engine.q2Senders {
		transfers = append(transfers, transfer)
	}
	engine.q2SendMu.Unlock()
	require.Len(t, transfers, 1)
	return transfers[0]
}

// markSent advances the prefix only over payloads sent without a gap at the
// block size of the first payload, keeps those sent ahead of it within
// maxQBlockPayloads and catches up over them once the gap is filled.
func TestQBlock2MarkSentPrefix(t *testing.T) {
	transfer := &q2SendTransfer{sentPrefix: -1}
	transfer.markSent(SZX16, 0)
	require.Equal(t, int64(0), transfer.sentPrefix)
	transfer.markSent(SZX16, 0)
	require.Equal(t, int64(0), transfer.sentPrefix, "a NUM in the prefix changes nothing")
	require.False(t, transfer.markSent(SZX1024, 1), "the first payload fixes the block size the prefix counts in")
	require.Equal(t, int64(0), transfer.sentPrefix, "a payload at another block size is not recorded")

	transfer.markSent(SZX16, maxQBlockPayloads+1)
	transfer.markSent(SZX16, maxQBlockPayloads)
	require.Equal(t, map[int64]struct{}{maxQBlockPayloads: {}}, transfer.sentAhead,
		"a NUM more than maxQBlockPayloads ahead is not recorded")
	for num := int64(2); num < maxQBlockPayloads; num++ {
		transfer.markSent(SZX16, num)
	}
	require.Equal(t, int64(0), transfer.sentPrefix, "the prefix stops at the gap")

	transfer.markSent(SZX16, 1)
	require.Equal(t, int64(maxQBlockPayloads), transfer.sentPrefix, "the prefix catches up over the payloads sent ahead")
	require.Empty(t, transfer.sentAhead)
}

// q2PrefixRequestAt is qTestRequest with its Q-Block2 options at szx.
func q2PrefixRequestAt(t *testing.T, token string, szx SZX, controls ...q2PrefixControl) *pool.Message {
	t.Helper()
	request := qTestRequest(t, token)
	for _, control := range controls {
		value, err := EncodeQBlockOption(szx, control.num, control.more)
		require.NoError(t, err)
		request.AddOptionUint32(message.QBlock2, value)
	}
	return request
}

// A client may ask for missing blocks at a smaller block size than the one
// the body is sent at (RFC 7959 Section 2.4). Those payloads cover fewer
// bytes than the same NUMs at the size of the body, so they must not count
// for its sent prefix: a later Continue at the size of the body for a set
// whose bytes in front were never sent is dropped, while the Continue for the
// set right after the sent prefix is still served.
func TestQBlock2SmallerSZXRecoveryDoesNotAdvancePrefix(t *testing.T) {
	engine, cc, _ := newQ2PrefixTest(t)
	maxPayloads := engine.config.MaxPayloads
	body := bytes.Repeat([]byte{7}, int(SZX1024.Size()*3*maxPayloads))
	require.Equal(t, q2Range(0, maxPayloads-1),
		q2PrefixTestRunAt(t, engine, cc, q2PrefixRequestAt(t, "t0", SZX1024, q2PrefixControl{0, true}), SZX1024, body))
	// Only the requests below send the next sets.
	cc.jobs = make(map[string]qBlockTestJob)

	var missing []q2PrefixControl
	for num := maxPayloads; num < 2*maxPayloads; num++ {
		missing = append(missing, q2PrefixControl{num, false})
	}
	require.Equal(t, q2Range(maxPayloads, 2*maxPayloads-1),
		q2PrefixTestRunAt(t, engine, cc, q2PrefixRequestAt(t, "t1", SZX16, missing...), SZX1024, body))
	transfer := q2OnlyTransfer(t, engine)
	engine.q2SendMu.Lock()
	sentPrefix := transfer.sentPrefix
	engine.q2SendMu.Unlock()
	require.Equal(t, maxPayloads-1, sentPrefix, "payloads at a smaller SZX must not advance the prefix")

	skipping := q2PrefixRequestAt(t, "t2", SZX1024, q2PrefixControl{2 * maxPayloads, true})
	require.Empty(t, q2PrefixTestRunAt(t, engine, cc, skipping, SZX1024, body),
		"a Continue past sets never sent at the size of the body must be dropped")
	require.Empty(t, cc.jobs)

	// The Continue is deferred while the recovery window of the
	// missing-block request is open, and served at once after it: the
	// window is closed before the jobs run, so that the set is sent in
	// either case.
	next := q2PrefixRequestAt(t, "t3", SZX1024, q2PrefixControl{maxPayloads, true})
	writer := responsewriter.New(cc.AcquireMessage(next.Context()), cc)
	defer func() { cc.ReleaseMessage(writer.Message()) }()
	require.NoError(t, engine.handleQBlock2(writer, next, SZX1024, nil,
		func(w *responsewriter.ResponseWriter[*qTestTransport], _ *pool.Message) {
			require.NoError(t, w.SetResponse(codes.Content, message.TextPlain, bytes.NewReader(body)))
		}))
	engine.q2SendMu.Lock()
	sentThrough := transfer.sentThrough
	transfer.recoveryUntil = time.Time{}
	engine.q2SendMu.Unlock()
	require.Equal(t, maxPayloads, sentThrough, "the Continue right after the sent prefix must be served")
	var sent []*pool.Message
	if _, err := writer.Message().GetOptionUint32(message.QBlock2); err == nil {
		sent = append(sent, writer.Message())
	}
	runQ2Jobs(t, cc)
	sent = append(sent, cc.sent...)
	require.GreaterOrEqual(t, len(sent), int(maxPayloads))
	nums := make([]int64, 0, maxPayloads)
	for _, msg := range sent[:maxPayloads] {
		value, err := msg.GetOptionUint32(message.QBlock2)
		require.NoError(t, err)
		szx, num, _, err := DecodeQBlockOption(value)
		require.NoError(t, err)
		require.Equal(t, SZX1024, szx, "the set must be sent at the size of the body")
		nums = append(nums, num)
	}
	require.Equal(t, q2Range(maxPayloads, 2*maxPayloads-1), nums)
}

// claimQ2Set checks a NUM other than 0 against the progress at sentSZX only:
// at another block size, or before sentSZX is fixed, it is dropped. A request
// for NUM 0 at another block size is claimed, but its set does not count
// for sentThrough, which counts blocks of sentSZX.
func TestQBlock2ClaimSetChecksSentSZX(t *testing.T) {
	cc := &qTestTransport{testClient: newTestClient(), jobs: make(map[string]qBlockTestJob)}
	engine := New(cc, func(err error) { t.Error(err) })
	t.Cleanup(engine.CloseQBlockTransfers)
	const key = "claim"
	transfer := &q2SendTransfer{
		message: pool.NewMessage(context.Background()), mode: message.NonConfirmable,
		sentThrough: -1, sentPrefix: 9, sentSZX: SZX1024, hasSentSZX: true,
		delay: time.Millisecond, expires: time.Now().Add(time.Hour),
	}
	engine.q2SendMu.Lock()
	engine.q2Senders[key] = transfer
	engine.q2SendMu.Unlock()
	state := func() (int64, int) {
		engine.q2SendMu.Lock()
		defer engine.q2SendMu.Unlock()
		return transfer.sentThrough, len(transfer.setClaims)
	}

	claim, handled := engine.claimQ2Set(key, SZX16, 1, message.NonConfirmable)
	require.True(t, handled, "a Continue at another block size than sentSZX must be dropped")
	require.Nil(t, claim.transfer)
	require.Nil(t, claim.finish)
	_, claims := state()
	require.Zero(t, claims)

	claim, handled = engine.claimQ2Set(key, SZX16, 0, message.NonConfirmable)
	require.False(t, handled, "NUM 0 starts at the first byte at any block size")
	require.Same(t, transfer, claim.transfer)
	claim.end(nil)
	sentThrough, claims := state()
	require.Equal(t, int64(-1), sentThrough, "a set at another block size must not count for sentThrough")
	require.Zero(t, claims)

	claim, handled = engine.claimQ2Set(key, SZX1024, 0, message.NonConfirmable)
	require.False(t, handled)
	claim.end(nil)
	sentThrough, _ = state()
	require.Equal(t, int64(0), sentThrough, "a set at sentSZX counts for sentThrough")

	// sentSZX keeps a value that the request matches, SZX16 being the zero
	// value, so that only hasSentSZX drops it.
	engine.q2SendMu.Lock()
	transfer.sentSZX, transfer.hasSentSZX = SZX16, false
	engine.q2SendMu.Unlock()
	claim, handled = engine.claimQ2Set(key, SZX16, 1, message.NonConfirmable)
	require.True(t, handled, "a Continue before sentSZX is fixed must be dropped, whatever its block size")
	require.Nil(t, claim.finish)
}

// A response is sent at the block size negotiated with its request, and its
// progress counts in that size from the moment the transfer is published: a
// concurrent request of the same resource for NUM 0 at a smaller size (RFC
// 7959 Section 2.4), answered from the published transfer before the
// response records its first payload, gets its block without making the
// Continue of the response at its own size be dropped (RFC 9177 Section 4.4).
func TestQBlock2ResponseProgressSZXFixedBeforePublish(t *testing.T) {
	engine, cc, _ := newQ2PrefixTest(t)
	maxPayloads := engine.config.MaxPayloads
	body := bytes.Repeat([]byte{7}, int(SZX64.Size()*3*maxPayloads))
	handler := func(w *responsewriter.ResponseWriter[*qTestTransport], _ *pool.Message) {
		require.NoError(t, w.SetResponse(codes.Content, message.TextPlain, bytes.NewReader(body)))
	}
	request := q2PrefixRequestAt(t, "whole", SZX64, q2PrefixControl{0, true})
	key := q2TransferKey(request, nil)
	writer := responsewriter.New(cc.AcquireMessage(request.Context()), cc)
	defer func() { cc.ReleaseMessage(writer.Message()) }()

	// handleQBlock2 has no hook between publishing the transfer and
	// answering with its first payload, so the smaller request is answered
	// between the two.
	load := q2ResponseLoadContext{key: key, identity: qTransferKey(request, nil, nil, true), szx: SZX64, num: 0}
	response, built, single, err := engine.loadQ2Response(writer, request, load, handler)
	require.NoError(t, err)
	require.Equal(t, []int64{0},
		q2PrefixTestRunAt(t, engine, cc, q2PrefixRequestAt(t, "small", SZX16, q2PrefixControl{0, false}), SZX64, body),
		"the smaller request gets its block")
	require.NoError(t, engine.respondQBlock2(writer, request, load, response, built, single))
	engine.q2SendMu.Lock()
	built.recoveryUntil = time.Time{}
	engine.q2SendMu.Unlock()
	sendQ2FirstSet(t, cc)

	claim, dropped := engine.claimQ2Set(key, SZX64, maxPayloads, message.NonConfirmable)
	require.False(t, dropped, "the Continue at the size of the response must be served")
	claim.end(nil)
}

// The response to a Q-Block1 upload is retained at the block size
// negotiated with the Q-Block2 option of the upload, the one its first
// payload is sent at, so that the progress counts the payloads sent and a
// Continue for the next set is served instead of dropped.
func TestQBlock1ResponseProgressUsesNegotiatedSZX(t *testing.T) {
	engine, cc, body := newQ2PrefixTest(t)
	maxPayloads := engine.config.MaxPayloads
	upload := q2PrefixRequestAt(t, "t0", SZX1024, q2PrefixControl{0, true})
	upload.SetCode(codes.POST)
	require.NoError(t, upload.SetRequestTag([]byte("tag")))
	qBlock1, err := EncodeQBlockOption(SZX16, 0, false)
	require.NoError(t, err)
	upload.SetOptionUint32(message.QBlock1, qBlock1)
	payload := []byte("upload")
	upload.SetOptionUint32(message.Size1, uint32(len(payload)))
	upload.SetBody(bytes.NewReader(payload))

	writer := responsewriter.New(cc.AcquireMessage(upload.Context()), cc)
	defer func() { cc.ReleaseMessage(writer.Message()) }()
	require.NoError(t, engine.handleQBlock1(writer, upload, SZX16, nil,
		func(w *responsewriter.ResponseWriter[*qTestTransport], _ *pool.Message) {
			require.NoError(t, w.SetResponse(codes.Changed, message.AppOctets, bytes.NewReader(body)))
		}))
	value, err := writer.Message().GetOptionUint32(message.QBlock2)
	require.NoError(t, err)
	szx, num, _, err := DecodeQBlockOption(value)
	require.NoError(t, err)
	require.Equal(t, SZX16, szx, "the response is sent at the block size the server allows")
	require.Zero(t, num)
	transfer := q2OnlyTransfer(t, engine)
	engine.q2SendMu.Lock()
	sentSZX, hasSentSZX := transfer.sentSZX, transfer.hasSentSZX
	engine.q2SendMu.Unlock()
	require.True(t, hasSentSZX)
	require.Equal(t, szx, sentSZX, "the progress must count blocks of the size the payloads are sent at")

	// Send the rest of the first set; only the Continue below sends the next.
	jobs := cc.jobs
	cc.jobs = make(map[string]qBlockTestJob)
	for _, job := range jobs {
		require.NoError(t, job.run())
	}
	cc.sent = nil
	cc.jobs = make(map[string]qBlockTestJob)

	next := q2PrefixRequestAt(t, "t0", SZX16, q2PrefixControl{maxPayloads, true})
	next.SetCode(codes.POST)
	require.NoError(t, next.SetRequestTag([]byte("tag")))
	nums := q2PrefixTestRun(t, engine, cc, next, body)
	require.Equal(t, q2Range(maxPayloads, 2*maxPayloads-1), nums, "the Continue for the next set must be served")
}

// A first payload over the datagram budget of the connection is replaced by
// 4.13 when it is written: no payload of the body reaches the client, so the
// rest of its set is not scheduled, the payload is not recorded as sent, and
// a Continue for the next set is dropped.
func TestQBlock2FirstPayloadOverDatagramBudgetIsNotRecorded(t *testing.T) {
	engine, cc, body := newQ2PrefixTest(t)
	maxPayloads := engine.config.MaxPayloads
	// Room for the first payload only without its options; the type and
	// message ID are not set yet when the engine answers.
	cc.datagramLimit = int(SZX16.Size()) + 4
	require.Equal(t, []int64{0}, q2PrefixTestRun(t, engine, cc, qTestRequest(t, "t0", q2PrefixControl{0, true}), body),
		"only the first payload, which the connection replaces, may be set")
	transfer := q2OnlyTransfer(t, engine)
	engine.q2SendMu.Lock()
	sentPrefix := transfer.sentPrefix
	engine.q2SendMu.Unlock()
	require.Equal(t, int64(-1), sentPrefix, "a first payload replaced by 4.13 must not count as sent")

	cc.datagramLimit = 0
	require.Empty(t, q2PrefixTestRun(t, engine, cc, qTestRequest(t, "t1", q2PrefixControl{maxPayloads, true}), body),
		"a Continue after a first payload replaced by 4.13 must be dropped")
}

// q2PayloadDatagramSize returns the size of the datagram of payload NUM num at
// SZX16 of the only retained body, answered to a request with token.
func q2PayloadDatagramSize(t *testing.T, engine *Engine[*qTestTransport], token string, num int64) int {
	t.Helper()
	engine.q2SendMu.Lock()
	keys := make([]string, 0, len(engine.q2Senders))
	for key := range engine.q2Senders {
		keys = append(keys, key)
	}
	engine.q2SendMu.Unlock()
	require.Len(t, keys, 1)
	payload, _, err := engine.buildQBlock2Response(context.Background(), keys[0], []byte(token), SZX16, num)
	require.NoError(t, err)
	defer engine.cc.ReleaseMessage(payload)
	payload.SetType(message.NonConfirmable)
	payload.SetMessageID(0)
	wire, err := payload.MarshalWithEncoder(udpcoder.DefaultCoder)
	require.NoError(t, err)
	return len(wire)
}

// A payload whose NUM takes one more byte than that of the payload before it
// (NUM 16 after NUM 15) may be over the datagram budget that the payload
// before it fits. The connection writes nothing for it, so it must not count
// as sent, whether a Continue or a missing-block request asked for it: the
// sent prefix must stop before it.
func TestQBlock2ScheduledPayloadOverDatagramBudgetIsNotRecorded(t *testing.T) {
	for _, tc := range []struct {
		name     string
		recovery bool
	}{
		{"next-set", false},
		{"recovery", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			engine, cc, body := newQ2PrefixTest(t)
			maxPayloads := engine.config.MaxPayloads
			require.EqualValues(t, 10, maxPayloads, "the second set must hold NUM 15 and NUM 16")
			require.Len(t, q2PrefixTestRun(t, engine, cc, qTestRequest(t, "t0", q2PrefixControl{0, true}), body), int(maxPayloads))
			// The next set follows only the request below.
			cc.jobs = make(map[string]qBlockTestJob)

			// NUM 15 fits in a one-byte option value, NUM 16 takes two.
			cc.datagramLimit = q2PayloadDatagramSize(t, engine, "t1", 15)
			controls := []q2PrefixControl{{maxPayloads, true}}
			if tc.recovery {
				controls = nil
				for num := maxPayloads; num <= 16; num++ {
					controls = append(controls, q2PrefixControl{num, false})
				}
			}
			request := qTestRequest(t, "t1", controls...)
			writer := responsewriter.New(cc.AcquireMessage(request.Context()), cc)
			defer func() { cc.ReleaseMessage(writer.Message()) }()
			require.NoError(t, engine.handleQBlock2(writer, request, SZX16, nil,
				func(*responsewriter.ResponseWriter[*qTestTransport], *pool.Message) {
					t.Error("the request is answered from the retained body")
				}))
			value, err := writer.Message().GetOptionUint32(message.QBlock2)
			require.NoError(t, err)
			_, first, _, err := DecodeQBlockOption(value)
			require.NoError(t, err)
			require.Equal(t, maxPayloads, first)

			jobs := cc.jobs
			cc.jobs = make(map[string]qBlockTestJob)
			require.Len(t, jobs, 1)
			for _, job := range jobs {
				require.ErrorIs(t, job.run(), ErrQBlockTooLarge)
			}
			sent := make([]int64, 0, len(cc.sent))
			for _, payload := range cc.sent {
				value, err := payload.GetOptionUint32(message.QBlock2)
				require.NoError(t, err)
				_, num, _, err := DecodeQBlockOption(value)
				require.NoError(t, err)
				sent = append(sent, num)
			}
			require.Equal(t, q2Range(maxPayloads+1, 15), sent, "NUM 16 must not be written")

			transfer := q2OnlyTransfer(t, engine)
			engine.q2SendMu.Lock()
			sentPrefix, sentAhead := transfer.sentPrefix, len(transfer.sentAhead)
			engine.q2SendMu.Unlock()
			require.Equal(t, int64(15), sentPrefix, "a payload the connection did not write must not count as sent")
			require.Zero(t, sentAhead)
		})
	}
}

// A Continue that arrives while a missing-block request holds the body back
// is deferred until the recovery window ends. When the first payload of its
// set is over the datagram budget, the set is not deferred: the Continue is
// answered with that payload, which the connection replaces with 4.13, and
// the set must not count as served.
func TestQBlock2DeferredContinueOverDatagramBudgetIsNotServed(t *testing.T) {
	engine, cc, body := newQ2PrefixTest(t)
	maxPayloads := engine.config.MaxPayloads
	require.Len(t, q2PrefixTestRun(t, engine, cc, qTestRequest(t, "t0", q2PrefixControl{0, true}), body), int(maxPayloads))
	// Drop the next set that follows after NON_TIMEOUT.
	cc.jobs = make(map[string]qBlockTestJob)
	transfer := q2OnlyTransfer(t, engine)
	engine.q2SendMu.Lock()
	transfer.recoveryUntil = time.Now().Add(time.Hour)
	sentThrough := transfer.sentThrough
	engine.q2SendMu.Unlock()

	cc.datagramLimit = 1
	request := qTestRequest(t, "t1", q2PrefixControl{maxPayloads, true})
	writer := responsewriter.New(cc.AcquireMessage(request.Context()), cc)
	defer func() { cc.ReleaseMessage(writer.Message()) }()
	require.NoError(t, engine.handleQBlock2(writer, request, SZX16, nil,
		func(*responsewriter.ResponseWriter[*qTestTransport], *pool.Message) {
			t.Error("a Continue is answered from the retained body")
		}))
	engine.q2SendMu.Lock()
	sentThroughAfter, sentPrefix, claims := transfer.sentThrough, transfer.sentPrefix, len(transfer.setClaims)
	engine.q2SendMu.Unlock()
	require.Equal(t, sentThrough, sentThroughAfter, "a set whose first payload is over the budget must not count as served")
	require.Equal(t, maxPayloads-1, sentPrefix)
	require.Zero(t, claims)
	require.Empty(t, cc.jobs, "no set may be deferred")
	value, err := writer.Message().GetOptionUint32(message.QBlock2)
	require.NoError(t, err, "the Continue is answered with its first payload, which the connection replaces with 4.13")
	_, num, _, err := DecodeQBlockOption(value)
	require.NoError(t, err)
	require.Equal(t, maxPayloads, num)
}
