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

// TestQBlock2ParseDoesNotExpandRequestedBlocks checks that validating the
// Q-Block2 options of a request does not build the list of the blocks they
// ask for.
func TestQBlock2ParseDoesNotExpandRequestedBlocks(t *testing.T) {
	engine := q2MaxPayloadsEngine(t)
	options := make([]q2Control, maxQBlockPayloads)
	for i := range options {
		options[i] = q2Control{num: int64(i)*maxQBlockPayloads + 1, more: true}
	}
	request := qTestRequest(t, "a", options...)
	allocs := testing.AllocsPerRun(10, func() {
		_, _, _, err := engine.parseQBlock2(request)
		require.NoError(t, err)
	})
	require.Zero(t, allocs)

	// The same request with one NUM out of order is still rejected.
	options[len(options)/2].num = options[len(options)/2-1].num
	szx, _, _, err := engine.parseQBlock2(qTestRequest(t, "b", options...))
	require.ErrorIs(t, err, ErrInvalidOptionBlock2)
	require.Zero(t, szx)
}

// dispatchQ2Request answers request with a body of blocks 16-byte blocks and
// returns the response and how often the handler ran.
func dispatchQ2Request(t *testing.T, engine *Engine[*qTestTransport], request *pool.Message, blocks int) (*pool.Message, int) {
	t.Helper()
	return dispatchQ2RequestCode(t, engine, request, codes.Content, blocks)
}

// dispatchQ2RequestCode is dispatchQ2Request with a response code.
func dispatchQ2RequestCode(t *testing.T, engine *Engine[*qTestTransport], request *pool.Message, code codes.Code, blocks int) (*pool.Message, int) {
	t.Helper()
	cc := engine.cc
	writer := responsewriter.New(cc.AcquireMessage(request.Context()), cc)
	t.Cleanup(func() { cc.ReleaseMessage(writer.Message()) })
	calls := 0
	engine.dispatchQBlock2(writer, request, SZX16, nil,
		func(w *responsewriter.ResponseWriter[*qTestTransport], _ *pool.Message) {
			calls++
			require.NoError(t, w.SetResponse(code, message.AppOctets,
				bytes.NewReader(bytes.Repeat([]byte{1}, blocks*16))))
		})
	return writer.Message(), calls
}

func newQ2ValidationEngine(t *testing.T) *Engine[*qTestTransport] {
	t.Helper()
	cc := &qTestTransport{testClient: newTestClient(), jobs: make(map[string]qBlockTestJob)}
	engine := New(cc, func(error) {})
	t.Cleanup(engine.CloseQBlockTransfers)
	return engine
}

func q2ConRequest(t *testing.T, token string, nums ...int64) *pool.Message {
	t.Helper()
	return q2TypedRequest(t, message.Confirmable, token, nums...)
}

func q2TypedRequest(t *testing.T, typ message.Type, token string, nums ...int64) *pool.Message {
	t.Helper()
	controls := make([]q2Control, len(nums))
	for i, num := range nums {
		controls[i] = q2Control{num: num}
	}
	request := qTestRequest(t, token, controls...)
	request.SetType(typ)
	request.SetMessageID(7)
	request.SetContext(context.Background())
	return request
}

// q2BlockNum returns the NUM of the Q-Block2 option of msg.
func q2BlockNum(t *testing.T, msg *pool.Message) int64 {
	t.Helper()
	value, err := msg.GetOptionUint32(message.QBlock2)
	require.NoError(t, err)
	_, num, _, err := DecodeQBlockOption(value)
	require.NoError(t, err)
	return num
}

// runQ2Jobs runs the scheduled jobs of cc until none is left and returns the
// NUMs of the payloads they sent.
func runQ2Jobs(t *testing.T, cc *qTestTransport) []int64 {
	t.Helper()
	for range 100 {
		if len(cc.jobs) == 0 {
			break
		}
		for key, job := range cc.jobs {
			delete(cc.jobs, key)
			require.NoError(t, job.run())
		}
	}
	require.Empty(t, cc.jobs, "the scheduled Q-Block2 jobs must finish")
	nums := make([]int64, 0, len(cc.sent))
	for _, msg := range cc.sent {
		nums = append(nums, q2BlockNum(t, msg))
	}
	return nums
}

// sendQ2FirstSet runs the jobs scheduled so far once, so that the rest of
// the first set is sent, and drops the next set scheduled after NON_TIMEOUT.
// A Continue is only served for the set after one that was sent.
func sendQ2FirstSet(t *testing.T, cc *qTestTransport) {
	t.Helper()
	jobs := cc.jobs
	cc.jobs = make(map[string]qBlockTestJob)
	for _, job := range jobs {
		require.NoError(t, job.run())
	}
	cc.jobs = make(map[string]qBlockTestJob)
	cc.sent = nil
}

// markQ2SetsSent records the payloads of the transfer under key up to
// through as sent, as their set jobs would.
func markQ2SetsSent(engine *Engine[*qTestTransport], key string, through int64) {
	engine.q2SendMu.Lock()
	defer engine.q2SendMu.Unlock()
	transfer := engine.q2Senders[key]
	for num := transfer.sentPrefix + 1; num <= through; num++ {
		transfer.markSent(SZX16, num)
	}
}

// TestQBlock2MoreOptionsThanMaxPayloads checks that a request with more
// Q-Block2 options than MAX_PAYLOADS is answered: RFC 9177 does not limit
// the options of a request, and 4.02 (Bad Option) would tell the client that
// Q-Block2 is not supported (RFC 9177 Section 4.1). At most MAX_PAYLOADS of
// the requested blocks are sent; the client asks again for the rest (RFC 9177
// Section 7.2).
func TestQBlock2MoreOptionsThanMaxPayloads(t *testing.T) {
	for _, typ := range []message.Type{message.NonConfirmable, message.Confirmable} {
		t.Run(typ.String(), func(t *testing.T) {
			engine := newQ2ValidationEngine(t)
			maxPayloads := DefaultConfig().MaxPayloads
			nums := q2Range(0, maxPayloads)
			request := q2TypedRequest(t, typ, "many", nums...)
			response, calls := dispatchQ2Request(t, engine, request, int(maxPayloads)+5)
			require.Equal(t, codes.Content, response.Code())
			require.Equal(t, 1, calls)
			require.Equal(t, int64(0), q2BlockNum(t, response))

			requested, _, err := engine.q2RequestedBlocks(request, SZX16, maxPayloads+5)
			require.NoError(t, err)
			require.Equal(t, q2Range(0, maxPayloads-1), requested)
			require.Equal(t, q2Range(1, maxPayloads-1), runQ2Jobs(t, engine.cc))
		})
	}
}

// TestQBlock2CoveredOptionsDoNotUseMaxPayloads checks that an option asking
// for a block an earlier M-bit option already implied adds no block, so it
// does not keep a later block out (RFC 9177 Section 4.4).
func TestQBlock2CoveredOptionsDoNotUseMaxPayloads(t *testing.T) {
	engine := newQ2ValidationEngine(t)
	require.Equal(t, int64(10), engine.config.MaxPayloads)
	// 1 and 11 imply the rest of their sets, which 2-9 and 12-19 ask for
	// again. Only 1, 11 and 20-27 add a block: 10 options, so 28 is left out.
	controls := make([]q2Control, 0, 28)
	controls = append(controls, q2Control{num: 1, more: true})
	for _, num := range q2Range(2, 9) {
		controls = append(controls, q2Control{num: num})
	}
	controls = append(controls, q2Control{num: 11, more: true})
	for _, num := range q2Range(12, 28) {
		controls = append(controls, q2Control{num: num})
	}
	requested, wholeBody, err := engine.q2RequestedBlocks(qTestRequest(t, "covered", controls...), SZX16, 40)
	require.NoError(t, err)
	require.False(t, wholeBody)
	require.Equal(t, append(q2Range(1, 9), q2Range(11, 27)...), requested)
}

// TestQBlock2WholeBodyWithCoveredOptions checks that a first option asking
// for the entire body (NUM 0, M bit set) does so whatever options follow
// (RFC 9177 Section 4.4), and that each block is sent once.
func TestQBlock2WholeBodyWithCoveredOptions(t *testing.T) {
	for _, tc := range []struct {
		name     string
		controls []q2Control
	}{
		{"single", []q2Control{{num: 0, more: true}}},
		{"covered", []q2Control{{num: 0, more: true}, {num: 1}}},
		{"later set", []q2Control{{num: 0, more: true}, {num: 1}, {num: 15, more: true}, {num: 22}}},
	} {
		for _, typ := range []message.Type{message.NonConfirmable, message.Confirmable} {
			t.Run(tc.name+"/"+typ.String(), func(t *testing.T) {
				engine := newQ2ValidationEngine(t)
				const blocks = 25
				request := qTestRequest(t, "whole", tc.controls...)
				request.SetType(typ)
				request.SetMessageID(7)
				response, calls := dispatchQ2Request(t, engine, request, blocks)
				require.Equal(t, 1, calls)
				require.Equal(t, codes.Content, response.Code())
				require.Equal(t, int64(0), q2BlockNum(t, response))
				require.Equal(t, q2Range(1, blocks-1), runQ2Jobs(t, engine.cc))
			})
		}
	}
}

// TestQBlock2InvalidOptionAfterMaxPayloadsRejected checks that an option
// beyond the first MaxPayloads ones is still validated before the handler
// runs (RFC 9177 Section 4.4).
func TestQBlock2InvalidOptionAfterMaxPayloadsRejected(t *testing.T) {
	engine := newQ2ValidationEngine(t)
	maxPayloads := DefaultConfig().MaxPayloads
	nums := append(q2Range(0, maxPayloads+1), maxPayloads+1)
	response, calls := dispatchQ2Request(t, engine, q2ConRequest(t, "late", nums...), int(maxPayloads)+5)
	require.Zero(t, calls)
	require.Equal(t, codes.BadRequest, response.Code())
}

// TestQBlock2MalformedFirstOptionRejected checks that a reserved SZX in the
// first option and Observe on a request for missing blocks are answered with
// 4.00 (RFC 7959 Section 2.2, RFC 9177 Section 4.5), not with 4.02, which
// would tell the client that Q-Block2 is not supported (RFC 9177 Section 4.1).
func TestQBlock2MalformedFirstOptionRejected(t *testing.T) {
	reserved := q2ConRequest(t, "szx")
	reserved.AddOptionUint32(message.QBlock2, 7)
	missing := q2ConRequest(t, "observe-missing", 3)
	missing.SetObserve(0)
	several := q2ConRequest(t, "observe-several", 0, 1)
	several.SetObserve(0)
	for _, tc := range []struct {
		name    string
		request *pool.Message
	}{
		{"reserved SZX", reserved},
		{"Observe with missing block", missing},
		{"Observe with several options", several},
	} {
		t.Run(tc.name, func(t *testing.T) {
			engine := newQ2ValidationEngine(t)
			response, calls := dispatchQ2Request(t, engine, tc.request, 3)
			require.Zero(t, calls)
			require.Equal(t, codes.BadRequest, response.Code())
		})
	}
}

// TestQBlock2InvalidRequestRejectedBeforeHandler checks that Q-Block2 options
// whose NUMs do not increase, or that mix SZX values, are answered with 4.00
// before the handler runs (RFC 9177 Section 4.4).
func TestQBlock2InvalidRequestRejectedBeforeHandler(t *testing.T) {
	mixed := q2ConRequest(t, "mixed", 0)
	value, err := EncodeQBlockOption(SZX32, 1, false)
	require.NoError(t, err)
	mixed.AddOptionUint32(message.QBlock2, value)
	for _, tc := range []struct {
		name    string
		request *pool.Message
	}{
		{"descending", q2ConRequest(t, "descending", 0, 2, 1)},
		{"duplicate", q2ConRequest(t, "duplicate", 0, 1, 1)},
		{"mixed SZX", mixed},
	} {
		t.Run(tc.name, func(t *testing.T) {
			engine := newQ2ValidationEngine(t)
			response, calls := dispatchQ2Request(t, engine, tc.request, 3)
			require.Zero(t, calls)
			require.Equal(t, codes.BadRequest, response.Code())
		})
	}
}

// TestQBlock2NonIdempotentBlocksBeyondBody checks that a POST asking also
// for a block beyond the body gets the handler's response, and that a
// retransmission with the same message ID is answered from the retained
// response without running the handler again.
func TestQBlock2NonIdempotentBlocksBeyondBody(t *testing.T) {
	engine := newQ2ValidationEngine(t)
	post := func() *pool.Message {
		request := q2ConRequest(t, "post", 0, 1, 50)
		request.SetCode(codes.POST)
		request.SetBody(bytes.NewReader([]byte("payload")))
		return request
	}
	response, calls := dispatchQ2RequestCode(t, engine, post(), codes.Changed, 3)
	require.Equal(t, codes.Changed, response.Code())
	require.Equal(t, 1, calls)
	require.Equal(t, int64(0), q2BlockNum(t, response))
	require.Equal(t, []int64{1}, runQ2Jobs(t, engine.cc))

	response, calls = dispatchQ2RequestCode(t, engine, post(), codes.Changed, 3)
	require.Equal(t, codes.Changed, response.Code())
	require.Zero(t, calls, "a retransmitted request must not run the handler again")
}

// TestQBlock2BlocksBeyondBodyAfterHandler checks that once the handler has
// produced the response, requested blocks beyond its body are left out
// rather than discarding the response with an error.
func TestQBlock2BlocksBeyondBodyAfterHandler(t *testing.T) {
	engine := newQ2ValidationEngine(t)
	request := q2ConRequest(t, "beyond", 0, 2, 50)
	response, calls := dispatchQ2Request(t, engine, request, 3)
	require.Equal(t, 1, calls)
	require.Equal(t, codes.Content, response.Code())
	require.Equal(t, int64(0), q2BlockNum(t, response))
	require.Equal(t, []int64{2}, runQ2Jobs(t, engine.cc))

	// The requested blocks must still increase (RFC 9177 Section 4.4).
	_, _, err := engine.q2RequestedBlocks(q2ConRequest(t, "order", 0, 50, 2), SZX16, 3)
	require.ErrorIs(t, err, ErrInvalidOptionBlock2)

	// A block beyond a retained representation is rejected before the
	// handler would run.
	response, calls = dispatchQ2Request(t, engine, q2ConRequest(t, "beyond", 50), 3)
	require.Zero(t, calls)
	require.Equal(t, codes.BadRequest, response.Code())
}

// TestQBlock2EmptyBodyIgnoresBlocksBeyondBody checks that an empty body has
// one block, NUM 0, and that further requested blocks are left out.
func TestQBlock2EmptyBodyIgnoresBlocksBeyondBody(t *testing.T) {
	engine := newQ2ValidationEngine(t)
	request := q2ConRequest(t, "empty", 0, 1)
	response, calls := dispatchQ2Request(t, engine, request, 0)
	require.Equal(t, 1, calls)
	require.Equal(t, codes.Content, response.Code())
	require.Equal(t, int64(0), q2BlockNum(t, response))
	require.Empty(t, runQ2Jobs(t, engine.cc))
}

// TestQBlock2RejectedNonContinueStaysRetryable checks that a NON Continue
// whose set the scheduler rejects does not leave the set marked as sent, so
// that the client can ask for it again.
func TestQBlock2RejectedNonContinueStaysRetryable(t *testing.T) {
	engine := newQ2ValidationEngine(t)
	cc := engine.cc
	const blocks = 25
	request := qTestRequest(t, "continue", q2Control{num: 0, more: true})
	request.SetMessageID(1)
	response, calls := dispatchQ2Request(t, engine, request, blocks)
	require.Equal(t, 1, calls)
	require.Equal(t, codes.Content, response.Code())
	sendQ2FirstSet(t, cc)

	// A recovery request delays the next set (RFC 9177 Section 7.2).
	recovery := qTestRequest(t, "continue", q2Control{num: 3})
	recovery.SetMessageID(2)
	response, calls = dispatchQ2Request(t, engine, recovery, blocks)
	require.Zero(t, calls)
	require.Equal(t, codes.Content, response.Code())
	cc.jobs = make(map[string]qBlockTestJob)

	continueRequest := func(messageID int32, extra ...q2Control) *pool.Message {
		request := qTestRequest(t, "continue", append([]q2Control{{num: 10, more: true}}, extra...)...)
		request.SetMessageID(messageID)
		return request
	}
	cc.scheduleErr = ErrQBlockScheduleFull
	response, calls = dispatchQ2Request(t, engine, continueRequest(3, q2Control{num: 11}), blocks)
	require.Zero(t, calls)
	require.Equal(t, codes.ServiceUnavailable, response.Code())
	require.Empty(t, cc.jobs)

	cc.scheduleErr = nil
	_, calls = dispatchQ2Request(t, engine, continueRequest(4), blocks)
	require.Zero(t, calls)
	require.Len(t, cc.jobs, 1, "the rejected Continue must be scheduled when asked again")
}

// TestQBlock2DeferredRejectedContinueStaysRetryable checks that a NON
// Continue whose set is scheduled only after its first payload is written,
// and then rejected, can be asked for again.
func TestQBlock2DeferredRejectedContinueStaysRetryable(t *testing.T) {
	engine := newQ2ValidationEngine(t)
	cc := engine.cc
	const blocks = 25
	request := qTestRequest(t, "deferred", q2Control{num: 0, more: true})
	request.SetMessageID(1)
	_, calls := dispatchQ2Request(t, engine, request, blocks)
	require.Equal(t, 1, calls)
	sendQ2FirstSet(t, cc)

	continueRequest := qTestRequest(t, "deferred", q2Control{num: 10, more: true}, q2Control{num: 11})
	continueRequest.SetMessageID(2)
	ctx, afterWrite := responsewriter.WithPostWriteCallbacks(continueRequest.Context())
	continueRequest.SetContext(ctx)
	cc.scheduleErr = ErrQBlockScheduleFull
	response, calls := dispatchQ2Request(t, engine, continueRequest, blocks)
	require.Zero(t, calls)
	require.Equal(t, int64(10), q2BlockNum(t, response))
	afterWrite()
	require.Empty(t, cc.jobs)

	cc.scheduleErr = nil
	retry := qTestRequest(t, "deferred", q2Control{num: 10, more: true})
	retry.SetMessageID(3)
	_, calls = dispatchQ2Request(t, engine, retry, blocks)
	require.Zero(t, calls)
	require.Len(t, cc.jobs, 1, "the rejected Continue must be scheduled when asked again")
}

// TestQBlock2SetClaims checks that a claimed set suppresses a delayed
// Continue while it is scheduled and once it is sent, and that failed claims
// release only themselves, even when they overlap.
func TestQBlock2SetClaims(t *testing.T) {
	engine := newQ2ValidationEngine(t)
	request := qTestRequest(t, "claims", q2Control{num: 0, more: true})
	_, calls := dispatchQ2Request(t, engine, request, 40)
	require.Equal(t, 1, calls)
	sendQ2FirstSet(t, engine.cc)
	require.Len(t, engine.q2Senders, 1)
	var key string
	for key = range engine.q2Senders {
		break
	}
	// The set from 10 is sent by its job while its claim is still pending.
	markQ2SetsSent(engine, key, 19)

	finish10, sent := engine.claimQ2Set(key, SZX16, 10, message.NonConfirmable)
	require.False(t, sent)
	finish20, sent := engine.claimQ2Set(key, SZX16, 20, message.NonConfirmable)
	require.False(t, sent)
	_, sent = engine.claimQ2Set(key, SZX16, 20, message.NonConfirmable)
	require.True(t, sent, "a set being scheduled is not claimed twice")
	finish10.end(ErrQBlockScheduleFull)
	finish20.end(ErrQBlockScheduleFull)

	finish, sent := engine.claimQ2Set(key, SZX16, 10, message.NonConfirmable)
	require.False(t, sent, "failed claims must leave the earlier progress")
	// The job of the set sends it in full while the claim is still pending,
	// as schedule.go records it; the claim then completes.
	engine.q2SendMu.Lock()
	transfer := engine.q2Senders[key]
	transfer.sentThrough = max(transfer.sentThrough, 19)
	engine.q2SendMu.Unlock()
	finish.end(nil)
	engine.q2SendMu.Lock()
	sentThrough := transfer.sentThrough
	engine.q2SendMu.Unlock()
	require.EqualValues(t, 19, sentThrough, "a completed claim must not lower the progress its set job made")
	_, sent = engine.claimQ2Set(key, SZX16, 10, message.NonConfirmable)
	require.True(t, sent, "a scheduled set is not sent again")
}

// lapseQ2Claims makes every pending set claim of engine lapse.
func lapseQ2Claims(engine *Engine[*qTestTransport]) {
	engine.q2SendMu.Lock()
	defer engine.q2SendMu.Unlock()
	for _, transfer := range engine.q2Senders {
		for claim := range transfer.setClaims {
			claim.until = time.Time{}
		}
	}
}

// startQ2Transfer retains a NON whole-body response of blocks blocks for
// token, sends the rest of its first set and drops the next one.
func startQ2Transfer(t *testing.T, engine *Engine[*qTestTransport], token string, blocks int) {
	t.Helper()
	request := qTestRequest(t, token, q2Control{num: 0, more: true})
	request.SetMessageID(1)
	_, calls := dispatchQ2Request(t, engine, request, blocks)
	require.Equal(t, 1, calls)
	sendQ2FirstSet(t, engine.cc)
}

// q2UnwrittenContinue dispatches a NON Continue for num whose response is
// not written, and returns the function that would report the write.
func q2UnwrittenContinue(t *testing.T, engine *Engine[*qTestTransport], token string, num int64, messageID int32, blocks int) func() {
	t.Helper()
	request := qTestRequest(t, token, q2Control{num: num, more: true})
	request.SetMessageID(messageID)
	ctx, afterWrite := responsewriter.WithPostWriteCallbacks(request.Context())
	request.SetContext(ctx)
	response, calls := dispatchQ2Request(t, engine, request, blocks)
	require.Zero(t, calls)
	require.Equal(t, num, q2BlockNum(t, response))
	return afterWrite
}

// TestQBlock2UnwrittenContinueClaimLapses checks that the claim of a NON
// Continue whose response is never written lapses, so that the set can be
// asked for again.
func TestQBlock2UnwrittenContinueClaimLapses(t *testing.T) {
	engine := newQ2ValidationEngine(t)
	cc := engine.cc
	const blocks = 25
	startQ2Transfer(t, engine, "unwritten", blocks)
	q2UnwrittenContinue(t, engine, "unwritten", 10, 2, blocks)
	require.Empty(t, cc.jobs)

	retry := func(messageID int32) {
		request := qTestRequest(t, "unwritten", q2Control{num: 10, more: true})
		request.SetMessageID(messageID)
		_, calls := dispatchQ2Request(t, engine, request, blocks)
		require.Zero(t, calls)
	}
	retry(3)
	require.Empty(t, cc.jobs, "a pending claim suppresses a duplicate Continue")
	lapseQ2Claims(engine)
	retry(4)
	require.Len(t, cc.jobs, 1, "a lapsed claim no longer suppresses the Continue")
}

// TestQBlock2TerminalContinueCountsOnceWritten checks that a NON Continue
// for the last block counts as sent only once its response is written.
func TestQBlock2TerminalContinueCountsOnceWritten(t *testing.T) {
	engine := newQ2ValidationEngine(t)
	const blocks = 11
	startQ2Transfer(t, engine, "terminal", blocks)
	q2UnwrittenContinue(t, engine, "terminal", 10, 2, blocks)

	// The response was not written: once the claim lapses, the Continue is
	// answered again.
	lapseQ2Claims(engine)
	afterWrite := q2UnwrittenContinue(t, engine, "terminal", 10, 3, blocks)
	afterWrite()

	// Once written, a delayed duplicate is not answered.
	request := qTestRequest(t, "terminal", q2Control{num: 10, more: true})
	request.SetMessageID(4)
	response, calls := dispatchQ2Request(t, engine, request, blocks)
	require.Zero(t, calls)
	require.False(t, response.HasOption(message.QBlock2))
}

// TestQBlock2SetClaimsAreIndependent checks that a failed or lapsed claim
// does not suppress a later claim for its own set, that a claim for the
// next set is not suppressed by a pending one, and that a claim that
// finishes after it lapsed still records its set.
func TestQBlock2SetClaimsAreIndependent(t *testing.T) {
	engine := newQ2ValidationEngine(t)
	startQ2Transfer(t, engine, "independent", 40)
	var key string
	for key = range engine.q2Senders {
		break
	}
	// The set from 10 is sent by its job while its claim is still pending.
	markQ2SetsSent(engine, key, 19)

	failed, sent := engine.claimQ2Set(key, SZX16, 10, message.NonConfirmable)
	require.False(t, sent)
	failed.end(ErrQBlockScheduleFull)
	pending, sent := engine.claimQ2Set(key, SZX16, 10, message.NonConfirmable)
	require.False(t, sent, "a failed claim leaves its set retryable")
	next, sent := engine.claimQ2Set(key, SZX16, 20, message.NonConfirmable)
	require.False(t, sent, "a pending claim does not suppress the next set")
	next.end(ErrQBlockScheduleFull)

	lapseQ2Claims(engine)
	again, sent := engine.claimQ2Set(key, SZX16, 10, message.NonConfirmable)
	require.False(t, sent, "a lapsed claim leaves its set retryable")
	again.end(ErrQBlockScheduleFull)
	// The next set is served and completes before the lapsed claim does.
	next, sent = engine.claimQ2Set(key, SZX16, 20, message.NonConfirmable)
	require.False(t, sent)
	next.end(nil)
	pending.end(nil)
	_, sent = engine.claimQ2Set(key, SZX16, 20, message.NonConfirmable)
	require.True(t, sent, "a lapsed claim that completes late must not reopen a newer set")
	_, sent = engine.claimQ2Set(key, SZX16, 10, message.NonConfirmable)
	require.True(t, sent, "a claim that succeeds after it lapsed still records its set")
}

// TestQBlock2LapsedClaimsArePrunedForNUM0 checks that lapsed claims are
// removed also when only NUM 0 requests follow, so that claims whose finish
// never runs do not accumulate.
func TestQBlock2LapsedClaimsArePrunedForNUM0(t *testing.T) {
	engine := newQ2ValidationEngine(t)
	startQ2Transfer(t, engine, "num0", 40)
	var key string
	for key = range engine.q2Senders {
		break
	}
	for range 3 {
		_, sent := engine.claimQ2Set(key, SZX16, 0, message.NonConfirmable)
		require.False(t, sent)
	}
	lapseQ2Claims(engine)
	_, sent := engine.claimQ2Set(key, SZX16, 0, message.NonConfirmable)
	require.False(t, sent)
	engine.q2SendMu.Lock()
	defer engine.q2SendMu.Unlock()
	require.Len(t, engine.q2Senders[key].setClaims, 1)
}

// TestQBlock2DelayedContinueForRecoveredSetIsDropped checks that a delayed
// Continue for a set that missing-block requests already sent in full is
// dropped rather than answered by sending the set again, while the Continue
// for the next set is still served (RFC 9177 Section 4.4). The set counts as
// sent however the sent prefix came to hold it: by the recovery job of one
// request, by the first payload of a request that lets the prefix catch up
// over payloads sent ahead of it, or by a recovery job payload that lets it
// catch up over several sets.
func TestQBlock2DelayedContinueForRecoveredSetIsDropped(t *testing.T) {
	for _, tc := range []struct {
		name string
		// requests are the NUMs of the missing-block requests, in order.
		requests [][]int64
		// dropped are the Continues dropped afterwards; next is served.
		dropped []int64
		next    int64
	}{
		{name: "whole-set", requests: [][]int64{q2Range(10, 19)}, dropped: []int64{10}, next: 20},
		{name: "first-payload-fills-set", requests: [][]int64{q2Range(11, 19), {10}}, dropped: []int64{10}, next: 20},
		{
			name:     "job-payload-fills-sets",
			requests: [][]int64{q2Range(11, 19), q2Range(20, 29), {9, 10}},
			dropped:  []int64{10, 20}, next: 30,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			engine := newQ2ValidationEngine(t)
			const blocks = 40
			startQ2Transfer(t, engine, "recovered", blocks)
			var key string
			for key = range engine.q2Senders {
				break
			}
			for i, nums := range tc.requests {
				recoverQ2Blocks(t, engine, "recovered", int32(i+2), blocks, nums)
			}
			for _, num := range tc.dropped {
				_, sent := engine.claimQ2Set(key, SZX16, num, message.NonConfirmable)
				require.True(t, sent, "a delayed Continue for %d must not resend a set recovered in full", num)
			}
			next, sent := engine.claimQ2Set(key, SZX16, tc.next, message.NonConfirmable)
			require.False(t, sent, "the Continue for the next set must be served")
			next.end(ErrQBlockScheduleFull)

			// A missing-block request is still answered for blocks already sent.
			again := qTestRequest(t, "recovered", q2Control{num: 12})
			again.SetMessageID(100)
			response, calls := dispatchQ2Request(t, engine, again, blocks)
			require.Zero(t, calls)
			require.Equal(t, int64(12), q2BlockNum(t, response))
		})
	}
}

// recoverQ2Blocks answers a missing-block request for nums of the transfer
// of token and runs its recovery job.
func recoverQ2Blocks(t *testing.T, engine *Engine[*qTestTransport], token string, messageID int32, blocks int, nums []int64) {
	t.Helper()
	controls := make([]q2Control, 0, len(nums))
	for _, num := range nums {
		controls = append(controls, q2Control{num: num})
	}
	request := qTestRequest(t, token, controls...)
	request.SetMessageID(messageID)
	response, calls := dispatchQ2Request(t, engine, request, blocks)
	require.Zero(t, calls)
	require.Equal(t, nums[0], q2BlockNum(t, response))
	cc := engine.cc
	if len(nums) > 1 {
		require.Equal(t, nums[1:], runQ2Jobs(t, cc))
	}
	require.Empty(t, cc.jobs)
	cc.sent = nil
}

// TestQBlock2ContinueCountsSetsItsFirstPayloadCompletes checks that a Continue
// whose first payload lets the sent prefix catch up over sets that
// missing-block requests sent ahead of it counts those sets as sent once its
// claim ends without error, and not before: until then a Continue whose claim
// lapses is served again.
func TestQBlock2ContinueCountsSetsItsFirstPayloadCompletes(t *testing.T) {
	engine := newQ2ValidationEngine(t)
	const blocks = 40
	startQ2Transfer(t, engine, "caught-up", blocks)
	var key string
	for key = range engine.q2Senders {
		break
	}
	recoverQ2Blocks(t, engine, "caught-up", 2, blocks, q2Range(11, 19))
	recoverQ2Blocks(t, engine, "caught-up", 3, blocks, q2Range(20, 29))

	claim, sent := engine.claimQ2Set(key, SZX16, 10, message.NonConfirmable)
	require.False(t, sent)
	require.Same(t, claim.transfer, engine.pinQ2FirstPayload(key, SZX16, 10, claim.transfer, message.NonConfirmable, true))
	engine.q2SendMu.Lock()
	sentPrefix, sentThrough := claim.transfer.sentPrefix, claim.transfer.sentThrough
	engine.q2SendMu.Unlock()
	require.EqualValues(t, 29, sentPrefix)
	require.EqualValues(t, 9, sentThrough, "the first payload of a Continue counts only once its claim ends")
	claim.end(nil)

	_, sent = engine.claimQ2Set(key, SZX16, 20, message.NonConfirmable)
	require.True(t, sent, "a delayed Continue must not resend a set the prefix holds in full")
	next, sent := engine.claimQ2Set(key, SZX16, 30, message.NonConfirmable)
	require.False(t, sent, "the Continue for the next set must be served")
	next.end(ErrQBlockScheduleFull)
}
