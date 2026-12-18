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

func TestQBlockObserveTerminalWriteCancelsRegistrationAndBody(t *testing.T) {
	bytesBefore, transfersBefore := qRetainedBytes.Load(), qRetainedTransfers.Load()
	cc := &qTestTransport{testClient: newTestClient(), jobs: make(map[string]qBlockTestJob)}
	b := New(cc, nil)
	defer b.CloseQBlockTransfers()

	request := pool.NewMessage(context.Background())
	request.SetCode(codes.GET)
	request.SetToken([]byte("observe"))
	request.SetObserve(0)
	require.NoError(t, b.registerQObservation(request, nil, SZX16, nil))

	notification := pool.NewMessage(context.Background())
	notification.SetCode(codes.Content)
	notification.SetToken(request.Token())
	notification.SetObserve(10)
	notification.SetBody(bytes.NewReader(bytes.Repeat([]byte{1}, 32)))
	handled, err := b.WriteNotification(notification, nil)
	require.True(t, handled)
	require.NoError(t, err)
	require.Len(t, b.q2Senders, 1)
	require.Len(t, cc.jobs, 1)

	terminal := pool.NewMessage(context.Background())
	terminal.SetCode(codes.NotFound)
	terminal.SetToken(request.Token())
	handled, err = b.WriteNotification(terminal, nil)
	require.True(t, handled, "terminal bodies must stay on the Q route")
	require.NoError(t, err)
	require.Empty(t, b.qObservations)
	require.Len(t, b.q2Senders, 1, "retain terminal payloads for bounded recovery")
	require.Empty(t, cc.jobs, "a pending Q body must be canceled before fallthrough")

	for i := range 128 {
		request.SetToken([]byte{byte(i), byte(i >> 8)})
		require.NoError(t, b.registerQObservation(request, nil, SZX16, nil))
		terminal.SetToken(request.Token())
		handled, err = b.WriteNotification(terminal, nil)
		require.True(t, handled)
		require.NoError(t, err)
		b.CheckExpirations(time.Now().Add(b.config.NonPartialTimeout()))
	}
	require.Empty(t, b.qObservations, "repeated terminations must not consume registration capacity")
	b.CloseQBlockTransfers()
	require.Equal(t, bytesBefore, qRetainedBytes.Load())
	require.Equal(t, transfersBefore, qRetainedTransfers.Load())
}

func TestQBlockObserveNotificationContinuesAfterSinglePayloadSet(t *testing.T) {
	cc := &qTestTransport{testClient: newTestClient(), jobs: make(map[string]qBlockTestJob)}
	b := New(cc, nil)
	b.config.MaxPayloads = 1
	defer b.CloseQBlockTransfers()

	request := pool.NewMessage(context.Background())
	request.SetCode(codes.GET)
	request.SetToken([]byte("single-payload-sets"))
	request.SetObserve(0)
	require.NoError(t, b.registerQObservation(request, nil, SZX16, nil))

	notification := pool.NewMessage(context.Background())
	notification.SetCode(codes.Content)
	notification.SetType(message.NonConfirmable)
	notification.SetToken(request.Token())
	notification.SetObserve(10)
	notification.SetBody(bytes.NewReader(bytes.Repeat([]byte{7}, 32)))
	handled, err := b.WriteNotification(notification, nil)
	require.True(t, handled)
	require.NoError(t, err)
	require.Len(t, cc.sent, 1)
	require.Len(t, cc.jobs, 1)
	for key, job := range cc.jobs {
		require.Greater(t, job.deadline, time.Now(), "NON next-set continuation keeps the configured set delay")
		delete(cc.jobs, key)
		require.NoError(t, job.run())
	}

	require.Len(t, cc.sent, 2)
	value, err := cc.sent[1].GetOptionUint32(message.QBlock2)
	require.NoError(t, err)
	_, num, _, err := DecodeQBlockOption(value)
	require.NoError(t, err)
	require.EqualValues(t, 1, num)
}

func TestQBlockContinueDoesNotSkipOrUseNeverSentSet(t *testing.T) {
	cc := &qTestTransport{testClient: newTestClient(), jobs: make(map[string]qBlockTestJob)}
	b := New(cc, nil)
	defer b.CloseQBlockTransfers()

	key := "replacement"
	b.q2SendMu.Lock()
	b.q2Senders[key] = &q2SendTransfer{
		message:     pool.NewMessage(context.Background()),
		mode:        message.NonConfirmable,
		sentThrough: 9,
		sentPrefix:  9,
		sentSZX:     SZX16,
		hasSentSZX:  true,
		delay:       time.Millisecond,
	}
	b.q2SendMu.Unlock()

	request := pool.NewMessage(context.Background())
	request.SetType(message.NonConfirmable)

	handled, _, err := b.prepareQ2NonSend(request, key, SZX16, []int64{50}, 100, true, q2OnlyTransfer(t, b))
	require.NoError(t, err)
	require.True(t, handled, "a Continue beyond the sent prefix must be ignored")

	handled, _, err = b.prepareQ2NonSend(request, key, SZX16, []int64{9}, 100, true, q2OnlyTransfer(t, b))
	require.NoError(t, err)
	require.True(t, handled, "an already sent set must not be retransmitted")

	handled, claim, err := b.prepareQ2NonSend(request, key, SZX16, []int64{10}, 100, true, q2OnlyTransfer(t, b))
	require.NoError(t, err)
	require.False(t, handled, "the next set in the sent prefix may be requested")
	claim.end(nil)
}

func TestQBlockNotificationContinueAcceptedAfterFirstSet(t *testing.T) {
	f := newQ2NotifyFixture(t, "notification-continue")
	key := f.notify(10, 3, false)
	next := f.b.config.MaxPayloads

	handled, _, err := f.b.prepareQ2NonSend(f.continueRequest(), key, SZX16, []int64{next + 1}, f.count, true, q2OnlyTransfer(t, f.b))
	require.NoError(t, err)
	require.True(t, handled, "a Continue beyond the sent prefix must be ignored")

	handled, claim, err := f.b.prepareQ2NonSend(f.continueRequest(), key, SZX16, []int64{next}, f.count, true, q2OnlyTransfer(t, f.b))
	require.NoError(t, err)
	require.False(t, handled, "a Continue for the set after the notification's first set must be served")
	claim.end(nil)
}

// A Continue for a later set of a notification that a newer one replaced
// (RFC 7641 Section 4.2) must not make the server skip sets of the newer
// body, nor keep the client's own Continue for its next set from being
// served (RFC 9177 Section 4.4).
func TestQBlockStaleContinueOfReplacedNotificationIsDropped(t *testing.T) {
	f := newQ2NotifyFixture(t, "stale-continue")
	maxPayloads := f.b.config.MaxPayloads
	f.notify(10, 1, false)
	key := f.notify(11, 2, false)

	stale := f.continueRequest()
	handled, claim, err := f.b.prepareQ2NonSend(stale, key, SZX16, []int64{2 * maxPayloads}, f.count, true, q2OnlyTransfer(t, f.b))
	require.NoError(t, err)
	require.True(t, handled, "a Continue for a set after one never sent must be dropped")
	require.Nil(t, claim.finish)
	require.Empty(t, f.cc.jobs)

	handled, claim, err = f.b.prepareQ2NonSend(stale, key, SZX16, []int64{maxPayloads}, f.count, true, q2OnlyTransfer(t, f.b))
	require.NoError(t, err)
	require.False(t, handled, "the Continue for the next set of the new body must be served")
	require.NotNil(t, claim.finish)
	claim.end(nil)
}

// A Continue checked against a notification that a newer one replaces before
// the rest of its set is scheduled must not send that set from the newer body,
// which skips the newer body's sets before it (RFC 7641 Section 4.2, RFC 9177
// Section 4.4).
func TestQBlockContinueClaimedBeforeReplacementSendsNoSetOfNewBody(t *testing.T) {
	f := newQ2NotifyFixture(t, "claimed-continue")
	maxPayloads := f.b.config.MaxPayloads
	key := f.notify(10, 1, false)

	request := f.continueRequest()
	handled, claim, err := f.b.prepareQ2NonSend(request, key, SZX16, []int64{maxPayloads}, f.count, true, q2OnlyTransfer(t, f.b))
	require.NoError(t, err)
	require.False(t, handled, "the Continue is valid for the body it was checked against")
	require.Equal(t, key, f.notify(11, 2, false))

	// handleQBlock2 then records the first payload and schedules the rest.
	// It has no hook between the claim and these steps, so they are replayed
	// here with the replacement in between.
	claim.transfer = f.b.pinQ2FirstPayload(key, SZX16, maxPayloads, claim.transfer, request.Type(), true)
	require.NoError(t, f.b.continueQ2Response(request, key, SZX16, []int64{maxPayloads}, f.count, true, claim))
	require.Empty(t, f.cc.jobs, "no set of the newer body may be scheduled for the replaced one")
	require.Empty(t, runQ2Jobs(t, f.cc))
	transfer := q2OnlyTransfer(t, f.b)
	f.b.q2SendMu.Lock()
	sentPrefix, sentThrough := transfer.sentPrefix, transfer.sentThrough
	f.b.q2SendMu.Unlock()
	require.Equal(t, maxPayloads-1, sentPrefix)
	require.Equal(t, maxPayloads-1, sentThrough)

	handled, claim, err = f.b.prepareQ2NonSend(request, key, SZX16, []int64{maxPayloads}, f.count, true, q2OnlyTransfer(t, f.b))
	require.NoError(t, err)
	require.False(t, handled, "the Continue for the next set of the newer body must be served")
	claim.end(nil)
}

// After a stale Continue is dropped, the newer notification still completes
// without another Continue: its next set follows after NON_TIMEOUT.
func TestQBlockNotificationCompletesAfterDroppedStaleContinue(t *testing.T) {
	f := newQ2NotifyFixture(t, "dropped-continue")
	maxPayloads := f.b.config.MaxPayloads
	f.notify(10, 1, false)
	key := f.notify(11, 2, true)
	fallback, ok := f.cc.jobs["q2:"+key]
	require.True(t, ok, "the next set of the newer notification is scheduled")

	handled, _, err := f.b.prepareQ2NonSend(f.continueRequest(), key, SZX16, []int64{2 * maxPayloads}, f.count, true, q2OnlyTransfer(t, f.b))
	require.NoError(t, err)
	require.True(t, handled)
	require.Empty(t, f.cc.sent, "a dropped Continue must not send payloads before the scheduled set")
	job, ok := f.cc.jobs["q2:"+key]
	require.True(t, ok, "a dropped Continue must keep the scheduled set")
	require.Equal(t, fallback.deadline, job.deadline, "a dropped Continue must not postpone the scheduled set")
	require.Equal(t, q2Range(maxPayloads, f.count-1), runQ2Jobs(t, f.cc))
	for _, sent := range f.cc.sent {
		payload, err := sent.ReadBody()
		require.NoError(t, err)
		require.Equal(t, bytes.Repeat([]byte{2}, int(SZX16.Size())), payload)
	}
}

// q2NotifyFixture is an engine with a NON observation whose notifications
// have bodies of three sets.
type q2NotifyFixture struct {
	t       *testing.T
	b       *Engine[*qTestTransport]
	cc      *qTestTransport
	request *pool.Message
	count   int64
}

func newQ2NotifyFixture(t *testing.T, token string) *q2NotifyFixture {
	t.Helper()
	cc := &qTestTransport{testClient: newTestClient(), jobs: make(map[string]qBlockTestJob)}
	b := New(cc, func(err error) { t.Error(err) })
	t.Cleanup(b.CloseQBlockTransfers)
	request := pool.NewMessage(context.Background())
	request.SetCode(codes.GET)
	request.SetType(message.NonConfirmable)
	request.SetToken([]byte(token))
	request.SetObserve(0)
	require.NoError(t, b.registerQObservation(request, nil, SZX16, nil))
	return &q2NotifyFixture{t: t, b: b, cc: cc, request: request, count: 3 * b.config.MaxPayloads}
}

// notify writes a NON notification filled with fill, sends the rest of its
// first set and returns the key of its transfer. The next set, which waits
// for a Continue or NON_TIMEOUT, is kept only if keepNext is set.
func (f *q2NotifyFixture) notify(observe uint32, fill byte, keepNext bool) string {
	f.t.Helper()
	return f.notifyAs(message.NonConfirmable, observe, fill, keepNext)
}

// notifyAs is notify for a notification of type mode.
func (f *q2NotifyFixture) notifyAs(mode message.Type, observe uint32, fill byte, keepNext bool) string {
	t := f.t
	t.Helper()
	notification := pool.NewMessage(context.Background())
	notification.SetCode(codes.Content)
	notification.SetType(mode)
	notification.SetToken(f.request.Token())
	notification.SetObserve(observe)
	notification.SetBody(bytes.NewReader(bytes.Repeat([]byte{fill}, int(SZX16.Size()*f.count))))
	handled, err := f.b.WriteNotification(notification, nil)
	require.True(t, handled)
	require.NoError(t, err)
	jobs := f.cc.jobs
	f.cc.jobs = make(map[string]qBlockTestJob)
	for _, job := range jobs {
		require.NoError(t, job.run())
	}
	if !keepNext {
		f.cc.jobs = make(map[string]qBlockTestJob)
	}
	require.Len(t, f.cc.sent, int(f.b.config.MaxPayloads))
	f.cc.sent = nil
	f.b.q2SendMu.Lock()
	keys := make([]string, 0, len(f.b.q2Senders))
	for key := range f.b.q2Senders {
		keys = append(keys, key)
	}
	f.b.q2SendMu.Unlock()
	require.Len(t, keys, 1)
	return keys[0]
}

// continueRequest returns a NON request with the token of the observation.
func (f *q2NotifyFixture) continueRequest() *pool.Message {
	request := pool.NewMessage(context.Background())
	request.SetType(message.NonConfirmable)
	request.SetToken(f.request.Token())
	return request
}

// sentPrefix returns the sent prefix of the only transfer of the fixture.
func (f *q2NotifyFixture) sentPrefix() int64 {
	f.t.Helper()
	transfer := q2OnlyTransfer(f.t, f.b)
	f.b.q2SendMu.Lock()
	defer f.b.q2SendMu.Unlock()
	return transfer.sentPrefix
}

// A NON request checked against a NON notification that a CON one replaces
// before it is claimed (RFC 7641 Section 4.5) is dropped: no set of the CON
// body may be sent as NON payloads, whether a Continue or a missing-block
// request asks for it.
func TestQBlockNonRequestDroppedAfterConNotificationReplacesNon(t *testing.T) {
	f := newQ2NotifyFixture(t, "non-then-con")
	maxPayloads := f.b.config.MaxPayloads
	f.notify(10, 1, false)
	// The NON notification the request was checked against and built from.
	built := q2OnlyTransfer(t, f.b)
	key := f.notifyAs(message.Confirmable, 11, 2, false)
	require.Equal(t, maxPayloads-1, f.sentPrefix())

	claim, sent := f.b.claimQ2Set(key, SZX16, maxPayloads, message.NonConfirmable)
	require.True(t, sent, "a NON Continue must not claim a set of a CON body")
	require.Nil(t, claim.finish)

	for _, wholeBody := range []bool{true, false} {
		handled, claim, err := f.b.prepareQ2NonSend(f.continueRequest(), key, SZX16, []int64{maxPayloads}, f.count, wholeBody, built)
		require.NoError(t, err)
		require.True(t, handled, "a NON request must not be answered from a CON body")
		require.Nil(t, claim.finish)
		require.Nil(t, claim.transfer)
	}
	require.Empty(t, f.cc.jobs)
	require.Empty(t, f.cc.sent)
}

// A CON Continue checked against a CON notification that a NON one replaces
// before the rest of its set is scheduled (RFC 7641 Section 4.5) sends no
// payload of the NON body as CON, nor counts its first payload as sent.
func TestQBlockConContinueSendsNoSetOfNonReplacement(t *testing.T) {
	f := newQ2NotifyFixture(t, "con-then-non")
	maxPayloads := f.b.config.MaxPayloads
	key := f.notifyAs(message.Confirmable, 10, 1, false)
	built := q2OnlyTransfer(t, f.b)
	request := f.continueRequest()
	request.SetType(message.Confirmable)
	require.Equal(t, key, f.notify(11, 2, false))

	// handleQBlock2 has no hook between building the first payload and these
	// steps, so they are replayed here after the replacement.
	transfer := f.b.pinQ2FirstPayload(key, SZX16, maxPayloads, built, request.Type(), true)
	require.NoError(t, f.b.continueQ2Response(request, key, SZX16, []int64{maxPayloads}, f.count, true, q2Claim{transfer: transfer}))
	require.Empty(t, f.cc.jobs, "no payload of the NON body may be scheduled as CON")
	require.Equal(t, maxPayloads-1, f.sentPrefix())
}

// A Continue whose first payload is built from a notification that a newer
// one of the same type replaces before the rest of its set is scheduled
// (RFC 7641 Section 4.2) gets no set of the newer body, and its first payload
// does not count as sent for the newer body (RFC 9177 Section 4.4).
// The same holds for a request for missing blocks.
func TestQBlockContinueBuiltBeforeSameModeReplacementSendsNoSetOfNewBody(t *testing.T) {
	for _, tc := range []struct {
		name    string
		mode    message.Type
		missing bool
	}{
		{name: "CON", mode: message.Confirmable},
		{name: "NON", mode: message.NonConfirmable},
		{name: "CON-missing", mode: message.Confirmable, missing: true},
		{name: "NON-missing", mode: message.NonConfirmable, missing: true},
	} {
		mode := tc.mode
		t.Run(tc.name, func(t *testing.T) {
			f := newQ2NotifyFixture(t, "built-continue-"+tc.name)
			maxPayloads := f.b.config.MaxPayloads
			key := f.notifyAs(mode, 10, 1, false)
			request := f.continueRequest()
			request.SetType(mode)
			first := maxPayloads
			if tc.missing {
				// Blocks 1 and 2 of the first set, which the client missed.
				first = 1
				value, err := EncodeQBlockOption(SZX16, 1, false)
				require.NoError(t, err)
				request.AddOptionUint32(message.QBlock2, value)
				value, err = EncodeQBlockOption(SZX16, 2, false)
				require.NoError(t, err)
				request.AddOptionUint32(message.QBlock2, value)
			} else {
				value, err := EncodeQBlockOption(SZX16, maxPayloads, true)
				require.NoError(t, err)
				request.SetOptionUint32(message.QBlock2, value)
			}
			writer := responsewriter.New(f.cc.AcquireMessage(request.Context()), f.cc)
			defer func() { f.cc.ReleaseMessage(writer.Message()) }()

			// handleQBlock2 has no hook between loading the first payload and
			// answering with it, so the replacement is injected between the two.
			load := q2ResponseLoadContext{key: key, szx: SZX16, num: first}
			response, built, single, err := f.b.loadQ2Response(writer, request, load, nil)
			require.NoError(t, err)
			require.Equal(t, key, f.notifyAs(mode, 11, 2, false))
			require.NoError(t, f.b.respondQBlock2(writer, request, load, response, built, single))

			payload, err := writer.Message().ReadBody()
			require.NoError(t, err)
			require.Equal(t, bytes.Repeat([]byte{1}, int(SZX16.Size())), payload)
			require.Empty(t, f.cc.jobs, "no set of the newer body may be scheduled for the replaced one")
			transfer := q2OnlyTransfer(t, f.b)
			f.b.q2SendMu.Lock()
			sentPrefix, sentThrough := transfer.sentPrefix, transfer.sentThrough
			f.b.q2SendMu.Unlock()
			require.Equal(t, maxPayloads-1, sentPrefix)
			require.Equal(t, maxPayloads-1, sentThrough)
		})
	}
}

// A single-payload response from the handler is built from no retained
// transfer: a transfer that appears under its key before it is answered, such
// as a newer notification, gets nothing recorded or claimed for it (RFC 9177
// Section 4.4).
func TestQBlockSinglePayloadResponseRecordsNothingOnNewTransfer(t *testing.T) {
	for _, tc := range []struct {
		name       string
		mode       message.Type
		recovering bool
	}{
		{name: "CON", mode: message.Confirmable},
		{name: "NON", mode: message.NonConfirmable},
		{name: "NON-recovering", mode: message.NonConfirmable, recovering: true},
	} {
		mode := tc.mode
		t.Run(tc.name, func(t *testing.T) {
			cc := &qTestTransport{testClient: newTestClient(), jobs: make(map[string]qBlockTestJob)}
			b := New(cc, func(err error) { t.Error(err) })
			t.Cleanup(b.CloseQBlockTransfers)
			key := "single-" + tc.name
			request := pool.NewMessage(context.Background())
			request.SetCode(codes.GET)
			request.SetType(mode)
			request.SetToken([]byte(key))
			value, err := EncodeQBlockOption(SZX16, 0, true)
			require.NoError(t, err)
			request.SetOptionUint32(message.QBlock2, value)
			writer := responsewriter.New(cc.AcquireMessage(request.Context()), cc)
			defer func() { cc.ReleaseMessage(writer.Message()) }()

			// handleQBlock2 has no hook between loading the response and
			// answering with it, so the newer transfer is injected between the two.
			load := q2ResponseLoadContext{key: key, szx: SZX16, num: 0}
			response, built, single, err := b.loadQ2Response(writer, request, load,
				func(w *responsewriter.ResponseWriter[*qTestTransport], _ *pool.Message) {
					require.NoError(t, w.SetResponse(codes.Content, message.TextPlain, bytes.NewReader([]byte("a"))))
				})
			require.NoError(t, err)
			require.True(t, single)
			require.Nil(t, built)
			newer := &q2SendTransfer{
				message: pool.NewMessage(context.Background()), mode: mode,
				sentThrough: -1, sentPrefix: -1, delay: time.Millisecond,
				expires: time.Now().Add(time.Hour),
			}
			if tc.recovering {
				newer.recoveryUntil = time.Now().Add(time.Hour)
			}
			b.q2SendMu.Lock()
			b.q2Senders[key] = newer
			b.q2SendMu.Unlock()
			require.NoError(t, b.respondQBlock2(writer, request, load, response, built, single))

			payload, err := writer.Message().ReadBody()
			require.NoError(t, err)
			require.Equal(t, []byte("a"), payload, "the handler's response must be sent")
			require.Empty(t, cc.jobs, "nothing of the newer transfer may be scheduled for it")
			b.q2SendMu.Lock()
			sentPrefix, sentThrough, claims := newer.sentPrefix, newer.sentThrough, len(newer.setClaims)
			b.q2SendMu.Unlock()
			require.EqualValues(t, -1, sentPrefix, "the single payload must not count as sent for the newer transfer")
			require.EqualValues(t, -1, sentThrough)
			require.Zero(t, claims)
		})
	}
}

// A CON request checked against a CON notification that a NON one replaces
// before its first payload is built (RFC 7641 Section 4.5) is rejected like
// a request that finds a NON transfer: no payload of the NON body answers it.
func TestQBlockConRequestBuiltFromNonReplacementIsRejected(t *testing.T) {
	f := newQ2NotifyFixture(t, "con-built-non")
	maxPayloads := f.b.config.MaxPayloads
	key := f.notifyAs(message.Confirmable, 10, 1, false)
	request := f.continueRequest()
	request.SetType(message.Confirmable)
	value, err := EncodeQBlockOption(SZX16, maxPayloads, true)
	require.NoError(t, err)
	request.SetOptionUint32(message.QBlock2, value)
	writer := responsewriter.New(f.cc.AcquireMessage(request.Context()), f.cc)
	defer func() { f.cc.ReleaseMessage(writer.Message()) }()
	require.Equal(t, key, f.notify(11, 2, false))

	// handleQBlock2 has no hook between q2ResponseKey and loading the first
	// payload, so the replacement is injected before the load.
	load := q2ResponseLoadContext{key: key, szx: SZX16, num: maxPayloads}
	response, built, single, err := f.b.loadQ2Response(writer, request, load, nil)
	require.NoError(t, err)
	err = f.b.respondQBlock2(writer, request, load, response, built, single)
	require.ErrorIs(t, err, errQBlockBadOption)
	require.False(t, writer.Message().HasOption(message.QBlock2), "no payload of the NON body may answer a CON request")
	require.Empty(t, f.cc.jobs)
	require.Equal(t, maxPayloads-1, f.sentPrefix())
}

// A NON Continue whose first payload was built from a notification that a
// newer one replaced while the newer one is in recovery must not queue the
// deferred set on the newer body with the block count of the older one.
func TestQBlockDeferredContinueBuiltFromReplacedNotificationQueuesNothing(t *testing.T) {
	f := newQ2NotifyFixture(t, "deferred-built")
	maxPayloads := f.b.config.MaxPayloads
	f.count = 2 * maxPayloads
	key := f.notify(10, 1, false)
	request := f.continueRequest()
	value, err := EncodeQBlockOption(SZX16, maxPayloads, true)
	require.NoError(t, err)
	request.SetOptionUint32(message.QBlock2, value)
	writer := responsewriter.New(f.cc.AcquireMessage(request.Context()), f.cc)
	defer func() { f.cc.ReleaseMessage(writer.Message()) }()

	load := q2ResponseLoadContext{key: key, szx: SZX16, num: maxPayloads}
	response, built, single, err := f.b.loadQ2Response(writer, request, load, nil)
	require.NoError(t, err)
	f.count = 3 * maxPayloads
	require.Equal(t, key, f.notify(11, 2, true))
	// The newer body's own next set, which follows after NON_TIMEOUT.
	fallback, ok := f.cc.jobs["q2:"+key]
	require.True(t, ok)
	require.Len(t, f.cc.jobs, 1)
	transfer := q2OnlyTransfer(t, f.b)
	recoveryUntil := time.Now().Add(time.Hour)
	f.b.q2SendMu.Lock()
	transfer.recoveryUntil = recoveryUntil
	f.b.q2SendMu.Unlock()

	require.NoError(t, f.b.respondQBlock2(writer, request, load, response, built, single))
	require.Len(t, f.cc.jobs, 1, "no set of the newer body may be queued for a response built from the older one")
	job, ok := f.cc.jobs["q2:"+key]
	require.True(t, ok, "the newer body's next set must stay scheduled")
	require.Equal(t, fallback.deadline, job.deadline, "the newer body's next set must not be replaced")
	f.b.q2SendMu.Lock()
	sentPrefix, sentThrough, until := transfer.sentPrefix, transfer.sentThrough, transfer.recoveryUntil
	f.b.q2SendMu.Unlock()
	require.Equal(t, maxPayloads-1, sentPrefix)
	require.Equal(t, maxPayloads-1, sentThrough)
	require.Equal(t, recoveryUntil, until)
	// The claim taken on the newer body was released, so its own Continue
	// for the same set is still served.
	claim, sent := f.b.claimQ2Set(key, SZX16, maxPayloads, message.NonConfirmable)
	require.False(t, sent, "the newer body's own Continue must not be blocked by the released claim")
	claim.end(errQBlock2ResponseNotFound)

	// Once the recovery window ends, the retained job sends the rest of the
	// newer body.
	f.b.q2SendMu.Lock()
	transfer.recoveryUntil = time.Time{}
	f.b.q2SendMu.Unlock()
	require.Equal(t, q2Range(maxPayloads, f.count-1), runQ2Jobs(t, f.cc))
	for _, sent := range f.cc.sent {
		payload, err := sent.ReadBody()
		require.NoError(t, err)
		require.Equal(t, bytes.Repeat([]byte{2}, int(SZX16.Size())), payload)
	}
}

// A request for blocks of a notification postpones the next set of that
// notification only: when a newer notification replaces it before the
// deadline is changed (RFC 7641 Section 4.2), the rest of the newer body's
// first set is not delayed by a request for the older body. This holds for
// the missing-block request itself and for its recovery job, whether the
// newer notification replaces the older one right before the deadline is
// changed or before the transfer is checked again: after the old response is
// loaded and before it is answered, or after the recovery job sent its last
// block and before it postpones the body.
func TestQBlockRecoveryOfReplacedNotificationDoesNotDelayNewerSet(t *testing.T) {
	for _, tc := range []struct {
		name string
		job  bool
		// window replaces the notification before the transfer is checked
		// again rather than when the deadline is about to be changed.
		window bool
	}{
		{name: "request"},
		{name: "recovery-job", job: true},
		{name: "request-before-check", window: true},
		{name: "recovery-job-before-check", job: true, window: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newQ2NotifyFixture(t, "delay-replaced-"+tc.name)
			key := f.notify(10, 1, false)
			request := f.continueRequest()
			for _, num := range []int64{1, 2} {
				value, err := EncodeQBlockOption(SZX16, num, false)
				require.NoError(t, err)
				request.AddOptionUint32(message.QBlock2, value)
			}
			writer := responsewriter.New(f.cc.AcquireMessage(request.Context()), f.cc)
			defer func() { f.cc.ReleaseMessage(writer.Message()) }()

			r := &q2DelayReplacement{f: f, key: key}
			// The newer notification replaces the older one when the deadline is
			// about to be changed, unless the transfer is still checked then.
			hook := func(string) {
				if r.replaced || !f.b.q2SendMu.TryLock() {
					return
				}
				f.b.q2SendMu.Unlock()
				r.replace()
			}
			if !tc.job {
				f.cc.delayQBlockHook = hook
			}
			load := q2ResponseLoadContext{key: key, szx: SZX16, num: 1}
			response, built, single, err := f.b.loadQ2Response(writer, request, load, nil)
			require.NoError(t, err)
			if tc.window && !tc.job {
				r.replace()
			}
			require.NoError(t, f.b.respondQBlock2(writer, request, load, response, built, single))
			if tc.job {
				f.cc.delayQBlockHook = hook
				r.runRecoveryJob(tc.window)
			}
			f.cc.delayQBlockHook = nil
			if !r.replaced {
				r.replace()
			}
			job, ok := f.cc.jobs["q2:"+key]
			require.True(t, ok, "the newer notification schedules the rest of its first set")
			require.Equal(t, r.deadline, job.deadline,
				"a request for the replaced notification must not delay the newer notification's set")
		})
	}
}

// q2DelayReplacement replaces the notification of a fixture with a newer one.
type q2DelayReplacement struct {
	f        *q2NotifyFixture
	key      string
	replaced bool
	// deadline is that of the newer notification's set job when it was
	// scheduled; nothing may change it after.
	deadline time.Time
}

func (r *q2DelayReplacement) replace() {
	t := r.f.t
	t.Helper()
	r.replaced = true
	notification := pool.NewMessage(context.Background())
	notification.SetCode(codes.Content)
	notification.SetType(message.NonConfirmable)
	notification.SetToken(r.f.request.Token())
	notification.SetObserve(11)
	notification.SetBody(bytes.NewReader(bytes.Repeat([]byte{2}, int(SZX16.Size()*r.f.count))))
	handled, err := r.f.b.WriteNotification(notification, nil)
	require.True(t, handled)
	require.NoError(t, err)
	job, ok := r.f.cc.jobs["q2:"+r.key]
	require.True(t, ok, "the newer notification schedules the rest of its first set")
	r.deadline = job.deadline
}

// runRecoveryJob runs the recovery job of the missing-block request, which
// sends its second block. With window set, the newer notification replaces
// the older one once that block, the last of the job, is sent: before the job
// postpones the body.
func (r *q2DelayReplacement) runRecoveryJob(window bool) {
	t := r.f.t
	t.Helper()
	require.Len(t, r.f.cc.jobs, 1, "the recovery job sends the second missing block")
	jobs := r.f.cc.jobs
	r.f.cc.jobs = make(map[string]qBlockTestJob)
	if window {
		r.f.cc.sendQBlockHook = func(sent *pool.Message) {
			if r.replaced {
				return
			}
			require.EqualValues(t, 2, q2BlockNum(t, sent), "only the last block of the recovery job is sent")
			r.replace()
		}
		defer func() { r.f.cc.sendQBlockHook = nil }()
	}
	for _, job := range jobs {
		require.NoError(t, job.run())
	}
	if window {
		require.True(t, r.replaced, "the newer notification must replace the older one after the last block is sent")
	}
}

// The progress of a notification counts blocks of its observation's size
// from the moment it is published: a missing-block request at a smaller size
// that reaches it before NUM 0 is sent cannot make the notification's own
// Continue be dropped (RFC 9177 Section 4.4, RFC 7959 Section 2.4).
func TestQBlockNotificationProgressSZXFixedBeforePublish(t *testing.T) {
	cc := &qTestTransport{testClient: newTestClient(), jobs: make(map[string]qBlockTestJob)}
	b := New(cc, func(err error) { t.Error(err) })
	t.Cleanup(b.CloseQBlockTransfers)
	request := pool.NewMessage(context.Background())
	request.SetCode(codes.GET)
	request.SetType(message.NonConfirmable)
	request.SetToken([]byte("szx-before-publish"))
	request.SetObserve(0)
	require.NoError(t, b.registerQObservation(request, nil, SZX64, nil))
	observation := b.qObservations[qObservationKey(request.Token(), nil)]
	require.NotNil(t, observation)
	maxPayloads := b.config.MaxPayloads

	notification := pool.NewMessage(context.Background())
	notification.SetCode(codes.Content)
	notification.SetType(message.NonConfirmable)
	notification.SetToken(request.Token())
	notification.SetObserve(10)
	notification.SetBody(bytes.NewReader(bytes.Repeat([]byte{1}, int(SZX64.Size()*3*maxPayloads))))
	transfer, err := b.cacheQBlock2Notification(notification.Context(), observation.key, observation.identity,
		notification, message.NonConfirmable, observation, nil)
	require.NoError(t, err)

	// A missing-block request for NUM 0 at SZX16 is answered from the
	// published transfer before the notification sends its own NUM 0.
	require.Same(t, transfer, b.pinQ2FirstPayload(observation.key, SZX16, 0, transfer, message.NonConfirmable, false))
	require.NoError(t, b.sendQ2Notification(notification, cc, observation.key, message.NonConfirmable, transfer))
	jobs := cc.jobs
	cc.jobs = make(map[string]qBlockTestJob)
	for _, job := range jobs {
		require.NoError(t, job.run())
	}
	require.Len(t, cc.sent, int(maxPayloads), "the first set of the notification is sent")

	claim, dropped := b.claimQ2Set(observation.key, SZX64, maxPayloads, message.NonConfirmable)
	require.False(t, dropped, "the Continue at the notification's block size must be served")
	claim.end(nil)
}

// The first payload of a NON notification over the datagram budget of the
// connection is not written. It must not count as sent: the transfer is kept,
// and a Continue for the next set must be dropped rather than served from a
// body whose first set was never sent.
func TestQBlockNotificationFirstPayloadOverDatagramBudgetIsNotRecorded(t *testing.T) {
	f := newQ2NotifyFixture(t, "big-ntf")
	f.b.config.MaxPayloads = 1
	f.count = 3
	notify := func(observe uint32, fill byte) error {
		notification := pool.NewMessage(context.Background())
		notification.SetCode(codes.Content)
		notification.SetType(message.NonConfirmable)
		notification.SetToken(f.request.Token())
		notification.SetObserve(observe)
		notification.SetBody(bytes.NewReader(bytes.Repeat([]byte{fill}, int(SZX16.Size()*f.count))))
		handled, err := f.b.WriteNotification(notification, nil)
		require.True(t, handled)
		return err
	}
	require.NoError(t, notify(10, 1))
	require.Len(t, f.cc.sent, 1)
	f.cc.sent = nil
	require.Zero(t, f.sentPrefix())
	// The next set waits for a Continue.
	require.Len(t, f.cc.jobs, 1)
	f.cc.jobs = make(map[string]qBlockTestJob)

	f.cc.datagramLimit = 1
	require.ErrorIs(t, notify(11, 2), ErrQBlockTooLarge)
	require.Empty(t, f.cc.sent)
	require.Empty(t, f.cc.jobs, "a notification whose first payload was not written must queue no next set")
	require.EqualValues(t, -1, f.sentPrefix(), "a first payload the connection did not write must not count as sent")

	f.cc.datagramLimit = 0
	f.b.q2SendMu.Lock()
	require.Len(t, f.b.q2Senders, 1)
	var key string
	for k := range f.b.q2Senders {
		key = k
	}
	f.b.q2SendMu.Unlock()
	handled, claim, err := f.b.prepareQ2NonSend(f.continueRequest(), key, SZX16, []int64{1}, f.count, true, q2OnlyTransfer(t, f.b))
	require.NoError(t, err)
	claim.end(nil)
	require.True(t, handled, "a Continue after a first payload that was not written must be dropped")
}
