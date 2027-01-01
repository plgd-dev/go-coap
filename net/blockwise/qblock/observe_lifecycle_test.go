package qblock

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"testing"
	"time"

	"github.com/plgd-dev/go-coap/v3/internal/deregistration"
	"github.com/plgd-dev/go-coap/v3/internal/observationidentity"
	"github.com/plgd-dev/go-coap/v3/internal/requestnotsent"
	"github.com/plgd-dev/go-coap/v3/internal/responseadmission"
	"github.com/plgd-dev/go-coap/v3/message"
	"github.com/plgd-dev/go-coap/v3/message/codes"
	"github.com/plgd-dev/go-coap/v3/message/pool"
	"github.com/plgd-dev/go-coap/v3/net/oscore"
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

	handled, _, err := b.prepareQ2NonSend(request, q2ResponseLoadContext{key: key, szx: SZX16}, []int64{50}, 100, true, q2OnlyTransfer(t, b), false)
	require.NoError(t, err)
	require.True(t, handled, "a Continue beyond the sent prefix must be ignored")

	handled, _, err = b.prepareQ2NonSend(request, q2ResponseLoadContext{key: key, szx: SZX16}, []int64{9}, 100, true, q2OnlyTransfer(t, b), false)
	require.NoError(t, err)
	require.True(t, handled, "an already sent set must not be retransmitted")

	handled, claim, err := b.prepareQ2NonSend(request, q2ResponseLoadContext{key: key, szx: SZX16}, []int64{10}, 100, true, q2OnlyTransfer(t, b), false)
	require.NoError(t, err)
	require.False(t, handled, "the next set in the sent prefix may be requested")
	claim.end(nil)
}

func TestQBlockNotificationContinueAcceptedAfterFirstSet(t *testing.T) {
	f := newQ2NotifyFixture(t, "notification-continue")
	key := f.notify(10, 3, false)
	next := f.b.config.MaxPayloads

	handled, _, err := f.b.prepareQ2NonSend(f.continueRequest(), q2ResponseLoadContext{key: key, szx: SZX16}, []int64{next + 1}, f.count, true, q2OnlyTransfer(t, f.b), false)
	require.NoError(t, err)
	require.True(t, handled, "a Continue beyond the sent prefix must be ignored")

	handled, claim, err := f.b.prepareQ2NonSend(f.continueRequest(), q2ResponseLoadContext{key: key, szx: SZX16}, []int64{next}, f.count, true, q2OnlyTransfer(t, f.b), false)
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
	handled, claim, err := f.b.prepareQ2NonSend(stale, q2ResponseLoadContext{key: key, szx: SZX16}, []int64{2 * maxPayloads}, f.count, true, q2OnlyTransfer(t, f.b), false)
	require.NoError(t, err)
	require.True(t, handled, "a Continue for a set after one never sent must be dropped")
	require.Nil(t, claim.finish)
	require.Empty(t, f.cc.jobs)

	handled, claim, err = f.b.prepareQ2NonSend(stale, q2ResponseLoadContext{key: key, szx: SZX16}, []int64{maxPayloads}, f.count, true, q2OnlyTransfer(t, f.b), false)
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
	handled, claim, err := f.b.prepareQ2NonSend(request, q2ResponseLoadContext{key: key, szx: SZX16}, []int64{maxPayloads}, f.count, true, q2OnlyTransfer(t, f.b), false)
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

	handled, claim, err = f.b.prepareQ2NonSend(request, q2ResponseLoadContext{key: key, szx: SZX16}, []int64{maxPayloads}, f.count, true, q2OnlyTransfer(t, f.b), false)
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

	handled, _, err := f.b.prepareQ2NonSend(f.continueRequest(), q2ResponseLoadContext{key: key, szx: SZX16}, []int64{2 * maxPayloads}, f.count, true, q2OnlyTransfer(t, f.b), false)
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
		handled, claim, err := f.b.prepareQ2NonSend(f.continueRequest(), q2ResponseLoadContext{key: key, szx: SZX16}, []int64{maxPayloads}, f.count, wholeBody, built, false)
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
	require.NoError(t, b.sendQ2Notification(notification, cc, observation, message.NonConfirmable, transfer))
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
	handled, claim, err := f.b.prepareQ2NonSend(f.continueRequest(), q2ResponseLoadContext{key: key, szx: SZX16}, []int64{1}, f.count, true, q2OnlyTransfer(t, f.b), false)
	require.NoError(t, err)
	claim.end(nil)
	require.True(t, handled, "a Continue after a first payload that was not written must be dropped")
}

// unreadableBody is a body whose size is known but that cannot be read.
type unreadableBody struct {
	io.ReadSeeker
}

func (b unreadableBody) Read([]byte) (int, error) { return 0, errors.New("cannot read") }

// A final notification whose body cannot be read is not sent, so it leaves the
// observation registered, and may be written again.
func TestQBlockObserveTerminalNotificationNotPrepared(t *testing.T) {
	cc := &qTestTransport{testClient: newTestClient(), jobs: make(map[string]qBlockTestJob)}
	b := New(cc, nil)
	defer b.CloseQBlockTransfers()
	request := pool.NewMessage(context.Background())
	request.SetCode(codes.GET)
	request.SetToken([]byte("observe"))
	request.SetObserve(0)
	require.NoError(t, b.registerQObservation(request, nil, SZX16, nil))
	key := qObservationKey(request.Token(), nil)
	registration := b.qObservations[key]
	require.NotNil(t, registration)
	write := func(body io.ReadSeeker) error {
		final := pool.NewMessage(context.Background())
		final.SetCode(codes.NotFound)
		final.SetType(message.NonConfirmable)
		final.SetToken(request.Token())
		final.SetBody(body)
		handled, err := b.WriteNotification(final, nil)
		require.True(t, handled)
		return err
	}
	body := bytes.Repeat([]byte{1}, 32)
	require.ErrorIs(t, write(unreadableBody{bytes.NewReader(body)}), ErrQBlockInvalidSize)
	require.Same(t, registration, b.qObservations[key], "the observation goes on")
	require.NoError(t, write(bytes.NewReader(body)))
	require.NotContains(t, b.qObservations, key, "the final notification written again ends it")
}

// A final notification whose first payload was certainly not sent leaves the
// observation registered, unless the client canceled it or registered again
// meanwhile. The budgets are released with the observation.
func TestQBlockObserveTerminalNotificationNotSent(t *testing.T) {
	notSent := &requestnotsent.Error{Err: context.DeadlineExceeded}
	for _, test := range []struct {
		name      string
		mode      message.Type
		err       error
		meanwhile func(b *Engine[*qTestTransport], request *pool.Message)
		want      error
		// newer tells that a newer registration stays.
		newer bool
	}{
		{name: "not sent, non-confirmable", mode: message.NonConfirmable, err: notSent},
		{name: "not sent, confirmable", mode: message.Confirmable, err: notSent},
		{name: "maybe sent", mode: message.NonConfirmable, err: errors.New("write failed"), want: ErrQBlockObservationCanceled},
		{
			name: "not sent, OSCORE exchange ended", mode: message.NonConfirmable, want: ErrQBlockObservationCanceled,
			err: &requestnotsent.Error{Err: fmt.Errorf("%w: canceled", oscore.ErrOSCORERequired)},
		},
		{
			name: "canceled meanwhile", mode: message.NonConfirmable, err: notSent, want: ErrQBlockObservationCanceled,
			meanwhile: func(b *Engine[*qTestTransport], request *pool.Message) {
				b.CancelQBlockObservation(request.Token(), nil)
			},
		},
		{
			name: "registration canceled meanwhile", mode: message.NonConfirmable, err: notSent, want: ErrQBlockObservationCanceled,
			meanwhile: func(b *Engine[*qTestTransport], request *pool.Message) {
				terminal := b.qTerminalObservations[qObservationKey(request.Token(), nil)]
				require.False(t, b.CancelQBlockObservationOf(Observation{registration: terminal.observation}))
			},
		},
		{
			name: "another resource registered meanwhile", mode: message.NonConfirmable, err: notSent, newer: true,
			meanwhile: func(b *Engine[*qTestTransport], request *pool.Message) {
				other := pool.NewMessage(context.Background())
				other.SetCode(codes.GET)
				require.NoError(t, other.SetPath("/other"))
				other.SetToken(request.Token())
				other.SetObserve(0)
				require.NoError(t, b.registerQObservation(other, nil, SZX16, nil))
			},
		},
		{
			name: "registered again meanwhile", mode: message.NonConfirmable, err: notSent, newer: true,
			meanwhile: func(b *Engine[*qTestTransport], request *pool.Message) {
				require.NoError(t, b.registerQObservation(request, nil, SZX16, nil))
			},
		},
		{
			name: "registered again and ended meanwhile", mode: message.NonConfirmable, err: notSent, want: ErrQBlockObservationCanceled,
			meanwhile: func(b *Engine[*qTestTransport], request *pool.Message) {
				require.NoError(t, b.registerQObservation(request, nil, SZX16, nil))
				sendErr := b.cc.sendErr
				b.cc.sendErr = nil
				final := pool.NewMessage(context.Background())
				final.SetCode(codes.NotFound)
				final.SetType(message.NonConfirmable)
				final.SetToken(request.Token())
				final.SetBody(bytes.NewReader(bytes.Repeat([]byte{2}, 32)))
				_, err := b.WriteNotification(final, nil)
				require.NoError(t, err)
				b.cc.sendErr = sendErr
			},
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			bytesBefore, transfersBefore := qRetainedBytes.Load(), qRetainedTransfers.Load()
			observationsBefore := qRetainedObservations.Load()
			cc := &qTestTransport{testClient: newTestClient(), jobs: make(map[string]qBlockTestJob)}
			b := New(cc, nil)
			defer b.CloseQBlockTransfers()
			request := pool.NewMessage(context.Background())
			request.SetCode(codes.GET)
			request.SetToken([]byte("observe"))
			request.SetObserve(0)
			require.NoError(t, b.registerQObservation(request, nil, SZX16, nil))
			transfersRegistered := qRetainedTransfers.Load()
			registration := b.qObservations[qObservationKey(request.Token(), nil)]

			write := func(code codes.Code, observe int) error {
				notification := pool.NewMessage(context.Background())
				notification.SetCode(code)
				notification.SetType(test.mode)
				notification.SetToken(request.Token())
				if observe >= 0 {
					notification.SetObserve(uint32(observe))
				}
				notification.SetBody(bytes.NewReader(bytes.Repeat([]byte{1}, 32)))
				handled, err := b.WriteNotification(notification, nil)
				require.True(t, handled)
				return err
			}
			cc.sendErr = test.err
			cc.sendHook = func() {
				cc.sendHook = nil
				if test.meanwhile != nil {
					test.meanwhile(b, request)
				}
			}
			require.ErrorIs(t, write(codes.NotFound, -1), test.err)
			cc.sendErr, cc.sendHook = nil, nil
			current := b.qObservations[qObservationKey(request.Token(), nil)]
			if test.newer {
				require.NotNil(t, current)
				require.NotSame(t, registration, current)
			}
			if test.want == nil && test.meanwhile == nil {
				require.Same(t, registration, current)
				require.Empty(t, b.q2Senders, "the body that was not sent is dropped")
				require.Empty(t, b.qTerminalObservations)
				require.Empty(t, b.qCanceledObservations)
				require.Equal(t, bytesBefore, qRetainedBytes.Load())
				require.Equal(t, transfersRegistered, qRetainedTransfers.Load())
				require.Equal(t, int64(1), b.qRetainedObservations.Load())
			}
			require.ErrorIs(t, write(codes.Content, 10), test.want)
			b.CloseQBlockTransfers()
			require.Equal(t, observationsBefore, qRetainedObservations.Load())
			require.Equal(t, bytesBefore, qRetainedBytes.Load())
			require.Equal(t, transfersBefore, qRetainedTransfers.Load())
		})
	}
}

// The body of a notification whose first payload was not sent is dropped, unless
// a newer notification took its place, and the observation goes on.
func TestQBlockObserveNotificationNotSentDropsBody(t *testing.T) {
	notSent := &requestnotsent.Error{Err: context.DeadlineExceeded}
	for _, mode := range []message.Type{message.NonConfirmable, message.Confirmable} {
		for _, newer := range []bool{false, true} {
			t.Run(fmt.Sprintf("%v newer=%t", mode, newer), func(t *testing.T) {
				cc := &qTestTransport{testClient: newTestClient(), jobs: make(map[string]qBlockTestJob)}
				b := New(cc, nil)
				defer b.CloseQBlockTransfers()
				request := pool.NewMessage(context.Background())
				request.SetCode(codes.GET)
				request.SetToken([]byte("observe"))
				request.SetObserve(0)
				require.NoError(t, b.registerQObservation(request, nil, SZX16, nil))
				observationKey := qObservationKey(request.Token(), nil)
				registration := b.qObservations[observationKey]
				key := registration.key
				write := func(observe uint32) error {
					notification := pool.NewMessage(context.Background())
					notification.SetCode(codes.Content)
					notification.SetType(mode)
					notification.SetToken(request.Token())
					notification.SetObserve(observe)
					notification.SetBody(bytes.NewReader(bytes.Repeat([]byte{byte(observe)}, 32)))
					handled, err := b.WriteNotification(notification, nil)
					require.True(t, handled)
					return err
				}
				var current *q2SendTransfer
				cc.sendErr = notSent
				cc.sendHook = func() {
					cc.sendHook = nil
					if newer {
						cc.sendErr = nil
						require.NoError(t, write(3))
						current = b.q2Senders[key]
						require.NotNil(t, current)
						cc.sendErr = notSent
					}
				}
				require.Error(t, write(2))
				require.Same(t, current, b.q2Senders[key])
				require.Same(t, registration, b.qObservations[observationKey])
				cc.sendErr = nil
				require.NoError(t, write(4))
				require.NotNil(t, b.q2Senders[key])
			})
		}
	}
}

// A notification whose observation the client registers again while its first
// payload is written has lost its body: the connection must not admit it. One
// that a newer notification of the same registration replaced is admitted, as is
// one still current.
func TestQBlockObserveNotificationAdmission(t *testing.T) {
	for _, test := range []struct {
		name            string
		register, newer bool
		refused         error
	}{
		{name: "current"},
		{name: "registered again", register: true, refused: errQNotificationDropped},
		{name: "replaced by a newer one", newer: true},
		{name: "replaced, then registered again", newer: true, register: true, refused: errQNotificationDropped},
	} {
		t.Run(test.name, func(t *testing.T) {
			cc := &qTestTransport{testClient: newTestClient(), jobs: make(map[string]qBlockTestJob)}
			b := New(cc, nil)
			defer b.CloseQBlockTransfers()
			request := pool.NewMessage(context.Background())
			request.SetCode(codes.GET)
			request.SetToken([]byte("observe"))
			request.SetObserve(0)
			require.NoError(t, b.registerQObservation(request, nil, SZX16, nil))
			observation := b.qObservations[qObservationKey(request.Token(), nil)]
			newNotification := func(observe uint32) *pool.Message {
				notification := pool.NewMessage(context.Background())
				notification.SetCode(codes.Content)
				notification.SetType(message.NonConfirmable)
				notification.SetToken(request.Token())
				notification.SetObserve(observe)
				notification.SetBody(bytes.NewReader(bytes.Repeat([]byte{byte(observe)}, 32)))
				return notification
			}
			var first context.Context
			transport := admissionTransport{qTestTransport: cc, send: func(msg *pool.Message) { first = msg.Context() }}
			response := newNotification(2)
			transfer, err := b.cacheQBlock2Notification(response.Context(), observation.key, observation.identity,
				response, message.NonConfirmable, observation, nil)
			require.NoError(t, err)
			require.NoError(t, b.sendQ2Notification(response, transport, observation, message.NonConfirmable, transfer))
			if test.newer {
				_, err = b.WriteNotification(newNotification(3), nil)
				require.NoError(t, err)
			}
			if test.register {
				require.NoError(t, b.registerQObservation(request, nil, SZX16, nil))
			}
			err = responseadmission.Admit(first)
			if test.refused == nil {
				require.NoError(t, err)
				return
			}
			require.ErrorIs(t, err, test.refused)
		})
	}
}

// admissionTransport calls send for each payload it sends.
type admissionTransport struct {
	*qTestTransport
	send func(*pool.Message)
}

func (c admissionTransport) SendQBlock(msg *pool.Message) error {
	c.send(msg)
	return c.qTestTransport.SendQBlock(msg)
}

// A final notification that the connection protects for a registration does
// not end a later one, which the client made while it was prepared.
func TestQBlockObserveTerminalNotificationOfEarlierRegistration(t *testing.T) {
	for _, test := range []struct {
		name          string
		registration  uint64
		notification  uint64
		observe, want bool
		// refused lets the connection refuse the notification.
		refused bool
	}{
		{name: "same", registration: 2, notification: 2},
		{name: "earlier", registration: 2, notification: 1, want: true},
		{name: "earlier, not final", registration: 2, notification: 1, observe: true},
		{name: "later", registration: 2, notification: 3},
		{name: "not protected", registration: 2},
		{name: "registration not protected", notification: 1},
		{name: "earlier, not final, refused by the connection", registration: 2, notification: 1, observe: true, refused: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			cc := &qTestTransport{testClient: newTestClient(), jobs: make(map[string]qBlockTestJob)}
			b := New(cc, nil)
			defer b.CloseQBlockTransfers()
			request := pool.NewMessage(observationidentity.WithRequestArrival(context.Background(), test.registration))
			request.SetCode(codes.GET)
			request.SetToken([]byte("observe"))
			request.SetObserve(0)
			require.NoError(t, b.registerQObservation(request, nil, SZX16, nil))
			key := qObservationKey(request.Token(), nil)
			notification := pool.NewMessage(observationidentity.WithRequestArrival(context.Background(), test.notification))
			notification.SetCode(codes.Content)
			notification.SetType(message.NonConfirmable)
			notification.SetToken(request.Token())
			if test.observe {
				notification.SetObserve(2)
			}
			notification.SetBody(bytes.NewReader([]byte("last")))
			errRefused := errors.New("refused")
			defer responseadmission.Announce(notification, func() error {
				if test.refused {
					return errRefused
				}
				return nil
			})()
			handled, err := b.WriteNotification(notification, nil)
			require.True(t, handled)
			if test.refused {
				require.ErrorIs(t, err, errRefused)
				var errNotSent *requestnotsent.Error
				require.ErrorAs(t, err, &errNotSent)
				require.Empty(t, b.q2Senders, "it does not replace the notification of the registration")
				return
			}
			if test.want {
				var errNotSent *requestnotsent.Error
				require.ErrorAs(t, err, &errNotSent)
				require.ErrorIs(t, err, errQNotificationDropped)
			} else {
				require.NoError(t, err)
			}
			require.Equal(t, test.want || test.observe, b.qObservations[key] != nil)
		})
	}
}

// renewTransport calls validate when a payload is checked against the datagram
// budget, before it is sent, and send, if set, to send it.
type renewTransport struct {
	*qTestTransport
	validate func()
	send     func(msg *pool.Message) error
}

func (c *renewTransport) ValidateQBlockDatagram(msg *pool.Message) error {
	if c.validate != nil {
		c.validate()
	}
	return c.qTestTransport.ValidateQBlockDatagram(msg)
}

func (c *renewTransport) SendQBlock(msg *pool.Message) error {
	if c.send != nil {
		return c.send(msg)
	}
	return c.qTestTransport.SendQBlock(msg)
}

// hookedBody calls read when it is read.
type hookedBody struct {
	io.ReadSeeker
	read func()
}

func (b hookedBody) Read(p []byte) (int, error) {
	b.read()
	return b.ReadSeeker.Read(p)
}

// A client that registers again while a notification is prepared or sent is not
// taken for one that canceled its observation: a notification that was not sent
// may be written again, also while the handler of the registration runs, and
// one that may have been sent is superseded.
func TestQBlockObserveNotificationRegisteredAgain(t *testing.T) {
	const (
		reading    = "while the body is read"
		beforeSend = "before the first payload is sent"
		unsent     = "while the first payload waits to be sent"
		pending    = "while the first payload waits for its acknowledgement"
	)
	for _, when := range []string{reading, beforeSend, unsent, pending} {
		for _, handlerRuns := range []bool{false, true} {
			for _, final := range []bool{false, true} {
				t.Run(fmt.Sprintf("%s handlerRuns=%t final=%t", when, handlerRuns, final), func(t *testing.T) {
					cc := &renewTransport{qTestTransport: &qTestTransport{testClient: newTestClient(), jobs: make(map[string]qBlockTestJob)}}
					b := New(cc, nil)
					defer b.CloseQBlockTransfers()
					request := pool.NewMessage(context.Background())
					request.SetCode(codes.GET)
					request.SetToken([]byte("observe"))
					request.SetObserve(0)
					require.NoError(t, b.registerQObservation(request, nil, SZX16, nil))
					claim := &qObservationClaim{}
					defer b.releaseQObservationClaim(claim)
					renewed := false
					registerAgain := func(at string) {
						if renewed || at != when {
							return
						}
						renewed = true
						require.True(t, b.claimQObservationSlot(request, nil, claim))
						if !handlerRuns {
							require.NoError(t, b.registerQObservation(request, nil, SZX16, claim))
						}
					}
					cc.validate = func() { registerAgain(beforeSend) }
					cc.send = func(msg *pool.Message) error {
						registerAgain(unsent)
						registerAgain(pending)
						if err := msg.Context().Err(); err != nil {
							if when == unsent {
								return &requestnotsent.Error{Err: err}
							}
							return err
						}
						return cc.qTestTransport.SendQBlock(msg)
					}
					write := func() error {
						notification := newTestNotification(request, 2)
						if final {
							notification.Remove(message.Observe)
						}
						notification.SetBody(hookedBody{
							ReadSeeker: bytes.NewReader(bytes.Repeat([]byte{2}, 32)), read: func() { registerAgain(reading) },
						})
						handled, err := b.WriteNotification(notification, nil)
						require.True(t, handled)
						return err
					}
					err := write()
					require.True(t, renewed)
					require.Empty(t, cc.sent)
					if when == pending {
						require.ErrorIs(t, err, ErrQBlockNotificationSuperseded)
					} else {
						var notSent *requestnotsent.Error
						require.ErrorAs(t, err, &notSent)
						require.ErrorIs(t, err, errQNotificationDropped)
						require.NotErrorIs(t, err, context.Canceled)
					}
					if handlerRuns {
						require.NoError(t, b.registerQObservation(request, nil, SZX16, claim))
					}
					require.NoError(t, write(), "the new registration gets notifications")
					require.NotEmpty(t, cc.sent)
				})
			}
		}
	}
}

// A notification whose observation is canceled while it is prepared fails as a
// later one does, and one that cannot be prepared was not sent.
func TestQBlockObserveNotificationNotPrepared(t *testing.T) {
	cc := &qTestTransport{testClient: newTestClient(), jobs: make(map[string]qBlockTestJob)}
	b := New(cc, nil)
	defer b.CloseQBlockTransfers()
	request := pool.NewMessage(context.Background())
	request.SetCode(codes.GET)
	request.SetToken([]byte("observe"))
	request.SetObserve(0)
	require.NoError(t, b.registerQObservation(request, nil, SZX16, nil))
	write := func(body io.ReadSeeker) error {
		notification := newTestNotification(request, 2)
		notification.SetBody(body)
		handled, err := b.WriteNotification(notification, nil)
		require.True(t, handled)
		return err
	}
	body := bytes.NewReader(bytes.Repeat([]byte{2}, 32))
	var notSent *requestnotsent.Error
	err := write(unreadableBody{body})
	require.ErrorIs(t, err, ErrQBlockInvalidSize)
	require.ErrorAs(t, err, &notSent)
	require.Contains(t, b.qObservations, qObservationKey(request.Token(), nil))

	err = write(hookedBody{ReadSeeker: body, read: func() { b.CancelQBlockObservation(request.Token(), nil) }})
	require.ErrorIs(t, err, ErrQBlockObservationCanceled)
	require.NotErrorAs(t, err, &notSent)
	require.Empty(t, cc.sent)
}

// A notification that a newer one replaced before the client registered again is
// superseded: it is not to be written again.
func TestQBlockObserveNotificationReplacedThenRegisteredAgain(t *testing.T) {
	cc := &renewTransport{qTestTransport: &qTestTransport{testClient: newTestClient(), jobs: make(map[string]qBlockTestJob)}}
	b := New(cc, nil)
	defer b.CloseQBlockTransfers()
	request := pool.NewMessage(context.Background())
	request.SetCode(codes.GET)
	request.SetToken([]byte("observe"))
	request.SetObserve(0)
	require.NoError(t, b.registerQObservation(request, nil, SZX16, nil))
	write := func(observe uint32) error {
		notification := newTestNotification(request, observe)
		notification.SetType(message.NonConfirmable)
		_, err := b.WriteNotification(notification, nil)
		return err
	}
	cc.send = func(msg *pool.Message) error {
		cc.send = nil
		require.NoError(t, write(3))
		require.NoError(t, b.registerQObservation(request, nil, SZX16, nil))
		// As a connection does for a protected payload.
		return &requestnotsent.Error{Err: responseadmission.Admit(msg.Context())}
	}
	require.ErrorIs(t, write(2), ErrQBlockNotificationSuperseded)
	require.Len(t, cc.sent, 1)
}

// While the handler of a registration that replaces an observation runs, a
// notification is not sent, but the observer is not gone. Once the registration
// has ended, in whatever way, a notification is sent for it, or fails as for a
// canceled observation, so that writing it again comes to an end.
func TestQBlockObserveNotificationWhileRegistrationHandled(t *testing.T) {
	type scope struct {
		b      *Engine[*qTestTransport]
		handle func(observe uint32, handler func(w *responsewriter.ResponseWriter[*qTestTransport]))
		write  func() error
	}
	requireNotSent := func(t *testing.T, err error) {
		t.Helper()
		var notSent *requestnotsent.Error
		require.ErrorAs(t, err, &notSent)
		require.ErrorIs(t, err, errQNotificationDropped)
	}
	const token = "observe"
	key := qObservationKey(message.Token(token), nil)
	register := func(w *responsewriter.ResponseWriter[*qTestTransport]) {
		if err := w.SetResponse(codes.Content, message.AppOctets, bytes.NewReader(make([]byte, 32)),
			message.Option{ID: message.Observe, Value: []byte{1}}); err != nil {
			panic(err)
		}
	}
	refuse := func(w *responsewriter.ResponseWriter[*qTestTransport]) {
		if err := w.SetResponse(codes.NotFound, message.TextPlain, nil); err != nil {
			panic(err)
		}
	}
	for _, test := range []struct {
		name string
		// first tells how the observation that is registered again began, and
		// renew registers it again.
		final bool
		renew func(t *testing.T, s scope)
		want  error
		// closed tells that the engine no longer handles the notification.
		closed bool
	}{
		{name: "registered", renew: func(t *testing.T, s scope) {
			s.handle(0, func(w *responsewriter.ResponseWriter[*qTestTransport]) {
				requireNotSent(t, s.write())
				register(w)
			})
		}},
		{name: "registered after the final notification", final: true, renew: func(t *testing.T, s scope) {
			s.handle(0, func(w *responsewriter.ResponseWriter[*qTestTransport]) {
				requireNotSent(t, s.write())
				register(w)
			})
		}},
		{name: "refused", want: ErrQBlockObservationCanceled, renew: func(t *testing.T, s scope) {
			s.handle(0, func(w *responsewriter.ResponseWriter[*qTestTransport]) {
				requireNotSent(t, s.write())
				refuse(w)
			})
		}},
		{name: "refused after a long time", want: ErrQBlockObservationCanceled, renew: func(t *testing.T, s scope) {
			s.handle(0, func(w *responsewriter.ResponseWriter[*qTestTransport]) {
				// The cancellation is no longer remembered.
				delete(s.b.qCanceledObservations, key)
				requireNotSent(t, s.write())
				refuse(w)
			})
		}},
		{name: "not answered", want: ErrQBlockObservationCanceled, renew: func(t *testing.T, s scope) {
			s.handle(0, func(*responsewriter.ResponseWriter[*qTestTransport]) { requireNotSent(t, s.write()) })
		}},
		{name: "handler panics", want: ErrQBlockObservationCanceled, renew: func(t *testing.T, s scope) {
			require.Panics(t, func() {
				s.handle(0, func(*responsewriter.ResponseWriter[*qTestTransport]) {
					requireNotSent(t, s.write())
					panic("handler")
				})
			})
		}},
		{name: "deregistered meanwhile", want: ErrQBlockObservationCanceled, renew: func(t *testing.T, s scope) {
			s.handle(0, func(w *responsewriter.ResponseWriter[*qTestTransport]) {
				delete(s.b.qCanceledObservations, key)
				s.handle(1, refuse)
				require.ErrorIs(t, s.write(), ErrQBlockObservationCanceled)
				refuse(w)
			})
		}},
		{name: "registered twice, both refused", want: ErrQBlockObservationCanceled, renew: func(t *testing.T, s scope) {
			s.handle(0, func(w *responsewriter.ResponseWriter[*qTestTransport]) {
				s.handle(0, func(w *responsewriter.ResponseWriter[*qTestTransport]) {
					requireNotSent(t, s.write())
					refuse(w)
				})
				requireNotSent(t, s.write())
				refuse(w)
			})
		}},
		{name: "registered twice, the later one refused", renew: func(t *testing.T, s scope) {
			s.handle(0, func(w *responsewriter.ResponseWriter[*qTestTransport]) {
				s.handle(0, refuse)
				requireNotSent(t, s.write())
				register(w)
			})
		}},
		{name: "registered twice, the later one refused with a body", renew: func(t *testing.T, s scope) {
			s.handle(0, func(w *responsewriter.ResponseWriter[*qTestTransport]) {
				s.handle(0, func(w *responsewriter.ResponseWriter[*qTestTransport]) {
					require.NoError(t, w.SetResponse(codes.NotFound, message.TextPlain, bytes.NewReader(make([]byte, 32))))
				})
				requireNotSent(t, s.write())
				register(w)
			})
		}},
		{name: "registered twice, the earlier one refused", renew: func(t *testing.T, s scope) {
			s.handle(0, func(w *responsewriter.ResponseWriter[*qTestTransport]) {
				s.handle(0, register)
				require.NoError(t, s.write())
				refuse(w)
			})
		}},
		{name: "deregistration refused", renew: func(t *testing.T, s scope) {
			s.handle(1, func(w *responsewriter.ResponseWriter[*qTestTransport]) {
				require.NoError(t, s.write())
				require.NoError(t, w.SetResponse(codes.ServiceUnavailable, message.TextPlain, nil))
			})
		}},
		{name: "deregistration accepted", want: ErrQBlockObservationCanceled, renew: func(t *testing.T, s scope) {
			s.handle(1, func(w *responsewriter.ResponseWriter[*qTestTransport]) {
				require.NoError(t, w.SetResponse(codes.Content, message.TextPlain, nil))
			})
		}},
		{name: "notification of the peer with the same token", renew: func(_ *testing.T, s scope) {
			notification := newTestNotification(&pool.Message{}, 1)
			notification.SetToken(message.Token(token))
			s.b.Deregistration(notification, nil)(notification.Code())
		}},
		{name: "registered while a deregistration is handled", renew: func(t *testing.T, s scope) {
			s.handle(1, func(w *responsewriter.ResponseWriter[*qTestTransport]) {
				s.handle(0, register)
				require.NoError(t, w.SetResponse(codes.Content, message.TextPlain, nil))
			})
		}},
		{name: "closed meanwhile", closed: true, renew: func(_ *testing.T, s scope) {
			s.handle(0, func(w *responsewriter.ResponseWriter[*qTestTransport]) {
				s.b.CloseQBlockTransfers()
				refuse(w)
			})
		}},
	} {
		for _, upload := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s upload=%t", test.name, upload), func(t *testing.T) {
				cc := &qTestTransport{testClient: newTestClient(), jobs: make(map[string]qBlockTestJob)}
				b := New(cc, nil)
				defer b.CloseQBlockTransfers()
				tag := byte(0)
				s := scope{b: b}
				s.handle = func(observe uint32, handler func(w *responsewriter.ResponseWriter[*qTestTransport])) {
					tag++
					request := pool.NewMessage(context.Background())
					request.SetCode(codes.FETCH)
					request.SetType(message.NonConfirmable)
					request.SetToken(message.Token(token))
					request.SetMessageID(int32(tag))
					request.SetObserve(observe)
					block, err := EncodeQBlockOption(SZX16, 0, true)
					require.NoError(t, err)
					request.SetOptionUint32(message.QBlock2, block)
					request.SetBody(bytes.NewReader([]byte{tag}))
					if upload {
						request.SetOptionUint32(message.QBlock1, uint32(SZX16))
						request.SetOptionUint32(message.Size1, 1)
						require.NoError(t, request.SetRequestTag([]byte{tag}))
					}
					w := responsewriter.New(cc.AcquireMessage(context.Background()), cc)
					handled := false
					require.True(t, b.Handle(w, request, SZX16, nil, func(w *responsewriter.ResponseWriter[*qTestTransport], r *pool.Message) {
						handled = true
						answered := b.Deregistration(r, nil)
						handler(w)
						answered(deregistration.AnswerCode(w))
					}))
					require.True(t, handled)
				}
				s.write = func() error {
					notification := newTestNotification(&pool.Message{}, 2)
					notification.SetToken(message.Token(token))
					notification.SetType(message.NonConfirmable)
					handled, err := b.WriteNotification(notification, nil)
					require.True(t, handled)
					return err
				}
				s.handle(0, register)
				require.Contains(t, b.qObservations, key)
				if test.final {
					notification := pool.NewMessage(context.Background())
					notification.SetCode(codes.NotFound)
					notification.SetToken(message.Token(token))
					notification.SetType(message.NonConfirmable)
					notification.SetBody(bytes.NewReader(make([]byte, 32)))
					_, err := b.WriteNotification(notification, nil)
					require.NoError(t, err)
				}
				test.renew(t, s)
				require.Empty(t, b.qRenewals)
				if test.closed {
					require.Empty(t, b.qCanceledObservations)
					return
				}
				err := s.write()
				if test.want != nil {
					require.ErrorIs(t, err, test.want)
					return
				}
				require.NoError(t, err)
				require.NotContains(t, b.qCanceledObservations, key)
			})
		}
	}
}

// A registration that replaces no observation renews none: a notification for
// it is left to the caller, also after the handler refused it.
func TestQBlockObserveNotificationWhileFirstRegistrationHandled(t *testing.T) {
	cc := &qTestTransport{testClient: newTestClient(), jobs: make(map[string]qBlockTestJob)}
	b := New(cc, nil)
	defer b.CloseQBlockTransfers()
	request := pool.NewMessage(context.Background())
	request.SetCode(codes.GET)
	request.SetToken([]byte("observe"))
	request.SetObserve(0)
	requireNotHandled := func() {
		handled, err := b.WriteNotification(newTestNotification(request, 2), nil)
		require.NoError(t, err)
		require.False(t, handled)
	}
	claim := &qObservationClaim{}
	require.True(t, b.claimQObservationSlot(request, nil, claim))
	requireNotHandled()
	b.releaseQObservationClaim(claim)
	requireNotHandled()
	require.Empty(t, b.qCanceledObservations)
}

// A registration renews the observation it replaces only until it is
// registered itself, not until its handling is done.
func TestQBlockObserveRenewalEndsWithRegistration(t *testing.T) {
	cc := &qTestTransport{testClient: newTestClient(), jobs: make(map[string]qBlockTestJob)}
	b := New(cc, nil)
	defer b.CloseQBlockTransfers()
	request := pool.NewMessage(context.Background())
	request.SetCode(codes.GET)
	request.SetToken([]byte("observe"))
	request.SetObserve(0)
	require.NoError(t, b.registerQObservation(request, nil, SZX16, nil))
	claim := &qObservationClaim{}
	require.True(t, b.claimQObservationSlot(request, nil, claim))
	require.Len(t, b.qRenewals, 1)
	require.NoError(t, b.registerQObservation(request, nil, SZX16, claim))
	require.Empty(t, b.qRenewals)
	require.Empty(t, b.qCanceledObservations)
	b.releaseQObservationClaim(claim)
}

// When the earlier of two registrations handled at the same time ends first,
// the later one still renews the observation.
func TestQBlockObserveRenewalOutlivesEarlierRegistration(t *testing.T) {
	cc := &qTestTransport{testClient: newTestClient(), jobs: make(map[string]qBlockTestJob)}
	b := New(cc, nil)
	defer b.CloseQBlockTransfers()
	request := pool.NewMessage(context.Background())
	request.SetCode(codes.GET)
	request.SetToken([]byte("observe"))
	request.SetObserve(0)
	write := func() error {
		handled, err := b.WriteNotification(newTestNotification(request, 2), nil)
		require.True(t, handled)
		return err
	}
	require.NoError(t, b.registerQObservation(request, nil, SZX16, nil))
	earlier, later := &qObservationClaim{}, &qObservationClaim{}
	require.True(t, b.claimQObservationSlot(request, nil, earlier))
	require.True(t, b.claimQObservationSlot(request, nil, later))
	b.releaseQObservationClaim(earlier)
	require.ErrorIs(t, write(), errQNotificationDropped)
	b.releaseQObservationClaim(later)
	require.ErrorIs(t, write(), ErrQBlockObservationCanceled)
}

// While the final notification of an observation is written, another one was not
// sent. It fails for good once the final one may have been sent, or the client
// ended the observation, and is sent when the final one was not.
func TestQBlockObserveNotificationWhileFinalWritten(t *testing.T) {
	errWrite := errors.New("write failed")
	for _, mode := range []message.Type{message.NonConfirmable, message.Confirmable} {
		for _, test := range []struct {
			name     string
			err      error
			canceled bool
			want     error
		}{
			{name: "sent", want: ErrQBlockObservationCanceled},
			{name: "maybe sent", err: errWrite, want: ErrQBlockObservationCanceled},
			{name: "not sent", err: &requestnotsent.Error{Err: errWrite}},
			{name: "canceled meanwhile", err: &requestnotsent.Error{Err: errWrite}, canceled: true, want: ErrQBlockObservationCanceled},
		} {
			t.Run(fmt.Sprintf("%s %v", test.name, mode), func(t *testing.T) {
				cc := &qTestTransport{testClient: newTestClient(), jobs: make(map[string]qBlockTestJob)}
				b := New(cc, nil)
				defer b.CloseQBlockTransfers()
				request := pool.NewMessage(context.Background())
				request.SetCode(codes.GET)
				request.SetToken([]byte("observe"))
				request.SetObserve(0)
				require.NoError(t, b.registerQObservation(request, nil, SZX16, nil))
				registration := b.qObservations[qObservationKey(request.Token(), nil)]
				write := func(code codes.Code) error {
					notification := newTestNotification(request, 2)
					notification.SetType(mode)
					notification.SetCode(code)
					if code != codes.Content {
						notification.Remove(message.Observe)
					}
					handled, err := b.WriteNotification(notification, nil)
					require.True(t, handled)
					return err
				}
				cc.sendErr = test.err
				cc.sendHook = func() {
					cc.sendHook = nil
					var notSent *requestnotsent.Error
					require.ErrorAs(t, write(codes.Content), &notSent)
					require.ErrorIs(t, write(codes.Content), errQFinalNotificationPending)
					require.ErrorAs(t, write(codes.NotFound), &notSent)
					require.ErrorIs(t, write(codes.NotFound), errQFinalNotificationPending)
					// One that found the observation before it ended.
					b.q2SendMu.Lock()
					err := b.validateQNotificationLocked(registration)
					b.q2SendMu.Unlock()
					require.ErrorIs(t, err, errQFinalNotificationPending)
					if test.canceled {
						b.CancelQBlockObservation(request.Token(), nil)
						require.ErrorIs(t, write(codes.Content), ErrQBlockObservationCanceled)
					}
				}
				require.ErrorIs(t, write(codes.NotFound), test.err)
				cc.sendErr, cc.sendHook = nil, nil
				require.ErrorIs(t, write(codes.Content), test.want)
			})
		}
	}
}

// A notification that needs protection is refused as not sent for an observation
// that was registered in plaintext.
func TestQBlockObserveNotificationProtectionRequired(t *testing.T) {
	cc := &qTestTransport{testClient: newTestClient(), jobs: make(map[string]qBlockTestJob)}
	b := New(cc, nil)
	defer b.CloseQBlockTransfers()
	request := pool.NewMessage(context.Background())
	request.SetCode(codes.GET)
	request.SetToken([]byte("observe"))
	request.SetObserve(0)
	require.NoError(t, b.registerQObservation(request, nil, SZX16, nil))
	notification := newTestNotification(request, 2)
	notification.SetContext(responseadmission.WithProtection(notification.Context()))
	handled, err := b.WriteNotification(notification, nil)
	require.True(t, handled)
	var notSent *requestnotsent.Error
	require.ErrorAs(t, err, &notSent)
	require.ErrorIs(t, err, oscore.ErrOSCORERequired)
	require.Empty(t, cc.sent)
}

// A final notification whose first payload cannot be built, or whose body is gone,
// was not sent, and leaves the observation registered.
func TestQBlockObserveFinalNotificationFirstPayloadNotBuilt(t *testing.T) {
	for _, gone := range []bool{false, true} {
		t.Run(fmt.Sprintf("gone=%t", gone), func(t *testing.T) {
			cc := &qTestTransport{testClient: newTestClient(), jobs: make(map[string]qBlockTestJob)}
			b := New(cc, nil)
			defer b.CloseQBlockTransfers()
			request := pool.NewMessage(context.Background())
			request.SetCode(codes.GET)
			request.SetToken([]byte("observe"))
			request.SetObserve(0)
			require.NoError(t, b.registerQObservation(request, nil, SZX16, nil))
			key := qObservationKey(request.Token(), nil)
			observation := b.qObservations[key]
			response := newTestNotification(request, 2)
			response.Remove(message.Observe)
			transfer, err := b.cacheQBlock2Notification(response.Context(), observation.key, observation.identity,
				response, message.NonConfirmable, observation, nil)
			require.NoError(t, err)
			require.NotContains(t, b.qObservations, key)
			if gone {
				// E.g. as the connection closes.
				b.q2SendMu.Lock()
				b.removeQ2SenderLocked(observation.key)
				b.q2SendMu.Unlock()
			} else {
				transfer.message.SetBody(unreadableBody{bytes.NewReader(make([]byte, 64))})
			}
			err = b.sendQ2Notification(response, cc, observation, message.NonConfirmable, transfer)
			var notSent *requestnotsent.Error
			require.ErrorAs(t, err, &notSent)
			require.Empty(t, cc.sent)
			if !gone {
				require.Same(t, observation, b.qObservations[key])
			}
		})
	}
}

// A notification whose first payload cannot be built was not sent.
func TestQBlockObserveNotificationFirstPayloadNotBuilt(t *testing.T) {
	cc := &qTestTransport{testClient: newTestClient(), jobs: make(map[string]qBlockTestJob)}
	b := New(cc, nil)
	defer b.CloseQBlockTransfers()
	request := pool.NewMessage(context.Background())
	request.SetCode(codes.GET)
	request.SetToken([]byte("observe"))
	request.SetObserve(0)
	require.NoError(t, b.registerQObservation(request, nil, SZX16, nil))
	observation := b.qObservations[qObservationKey(request.Token(), nil)]
	response := newTestNotification(request, 2)
	transfer, err := b.cacheQBlock2Notification(response.Context(), observation.key, observation.identity,
		response, message.NonConfirmable, observation, nil)
	require.NoError(t, err)
	transfer.message.SetBody(unreadableBody{bytes.NewReader(make([]byte, 64))})
	err = b.sendQ2Notification(response, cc, observation, message.NonConfirmable, transfer)
	var notSent *requestnotsent.Error
	require.ErrorAs(t, err, &notSent)
	require.Empty(t, cc.sent)
}

// The body of a final notification that expires before its first payload was
// sent, or found not sent, is no longer served, but the observation goes on
// when it was not sent, unless the client ended or renewed it meanwhile.
func TestQBlockObserveFinalNotificationExpiresWhileWritten(t *testing.T) {
	notSent := &requestnotsent.Error{Err: context.DeadlineExceeded}
	nothing := func(*Engine[*qTestTransport], *pool.Message) {
		// The body only expires.
	}
	for _, mode := range []message.Type{message.NonConfirmable, message.Confirmable} {
		for _, test := range []struct {
			name      string
			err       error
			meanwhile func(b *Engine[*qTestTransport], request *pool.Message)
			// goesOn tells that the observation is still that of before.
			goesOn bool
			want   error
		}{
			{name: "not sent", err: notSent, goesOn: true, meanwhile: nothing},
			{name: "sent", want: ErrQBlockObservationCanceled, meanwhile: nothing},
			{
				name: "canceled", err: notSent, want: ErrQBlockObservationCanceled,
				meanwhile: func(b *Engine[*qTestTransport], request *pool.Message) {
					b.CancelQBlockObservation(request.Token(), nil)
				},
			},
			{
				name: "registered again", err: notSent,
				meanwhile: func(b *Engine[*qTestTransport], request *pool.Message) {
					require.NoError(t, b.registerQObservation(request, nil, SZX16, nil))
				},
			},
			{
				name: "connection closed", err: notSent,
				meanwhile: func(b *Engine[*qTestTransport], _ *pool.Message) { b.CloseQBlockTransfers() },
			},
		} {
			t.Run(fmt.Sprintf("%s %v", test.name, mode), func(t *testing.T) {
				bytesBefore, transfersBefore := qRetainedBytes.Load(), qRetainedTransfers.Load()
				observationsBefore := qRetainedObservations.Load()
				cc := &qTestTransport{testClient: newTestClient(), jobs: make(map[string]qBlockTestJob)}
				b := New(cc, nil)
				request := pool.NewMessage(context.Background())
				request.SetCode(codes.GET)
				request.SetToken([]byte("observe"))
				request.SetObserve(0)
				require.NoError(t, b.registerQObservation(request, nil, SZX16, nil))
				key := qObservationKey(request.Token(), nil)
				registration := b.qObservations[key]
				write := func(final bool) error {
					notification := newTestNotification(request, 2)
					notification.SetBody(bytes.NewReader(make([]byte, qTestSlotBytes+64)))
					notification.SetType(mode)
					if final {
						notification.Remove(message.Observe)
					}
					_, err := b.WriteNotification(notification, nil)
					return err
				}
				expired := false
				cc.sendErr = test.err
				cc.sendHook = func() {
					cc.sendHook = nil
					expired = true
					requireExpiredQBodyNotServed(t, b, registration.key, request.Token())
					test.meanwhile(b, request)
				}
				require.ErrorIs(t, write(true), test.err)
				require.True(t, expired)
				cc.sendErr, cc.sendHook = nil, nil
				b.CheckExpirations(time.Now())
				require.Empty(t, b.q2Senders, "the expired body is dropped")
				require.Equal(t, bytesBefore, qRetainedBytes.Load())
				if test.goesOn {
					require.Same(t, registration, b.qObservations[key])
				}
				require.ErrorIs(t, write(false), test.want)
				b.CloseQBlockTransfers()
				require.Equal(t, observationsBefore, qRetainedObservations.Load())
				require.Equal(t, bytesBefore, qRetainedBytes.Load())
				require.Equal(t, transfersBefore, qRetainedTransfers.Load())
			})
		}
	}
}

// requireExpiredQBodyNotServed lets the body of the final notification being
// written under key expire.
func requireExpiredQBodyNotServed(t *testing.T, b *Engine[*qTestTransport], key string, token message.Token) {
	t.Helper()
	transfer := b.q2Senders[key]
	require.NotNil(t, transfer)
	transfer.expires = time.Now().Add(-time.Second)
	charged := qRetainedBytes.Load()
	require.NotZero(t, transfer.cost)
	charged -= transfer.cost
	// While a replacement borrows the bytes, they stay charged.
	size, cost := transfer.size, transfer.cost
	transfer.quotaLent = true
	b.CheckExpirations(time.Now())
	require.Equal(t, size, transfer.size)
	require.Equal(t, cost, transfer.cost)
	transfer.quotaLent = false
	for range 2 {
		_, _, err := b.buildQBlock2ResponseFrom(context.Background(), key, token, SZX16, 1, transfer)
		require.ErrorIs(t, err, errQBlock2ResponseNotFound)
		b.CheckExpirations(time.Now())
		require.Contains(t, b.q2Senders, key, "it is kept until the write has ended")
		require.Nil(t, transfer.message.Body(), "without its body")
		require.Equal(t, charged, qRetainedBytes.Load())
		require.Zero(t, b.q2SendBytes)
	}
}

// A notification of an observation that ended is refused with the error of the
// connection too, or with oscore.ErrOSCORERequired when it would be protected.
func TestQBlockCanceledNotificationWrapsRefusal(t *testing.T) {
	refused := &requestnotsent.Error{Err: errors.New("refused")}
	for _, test := range []struct {
		name      string
		protected bool
		check     error
		// want is wrapped besides ErrQBlockObservationCanceled.
		want error
	}{
		{name: "plaintext"},
		{name: "protected", protected: true, want: oscore.ErrOSCORERequired},
		{name: "refused by the connection", check: refused, want: refused},
	} {
		t.Run(test.name, func(t *testing.T) {
			cc := &qTestTransport{testClient: newTestClient(), jobs: make(map[string]qBlockTestJob)}
			b := New(cc, nil)
			defer b.CloseQBlockTransfers()
			request := pool.NewMessage(context.Background())
			request.SetCode(codes.GET)
			request.SetToken([]byte("observe"))
			request.SetObserve(0)
			if test.protected {
				request.SetContext(oscore.ContextWithRequestInfo(request.Context(), oscore.RequestInfo{Protected: true, RecipientID: []byte("a")}))
			}
			for _, prepared := range []bool{false, true} {
				require.NoError(t, b.registerQObservation(request, nil, SZX16, nil))
				notification := newTestNotification(request, 2)
				notification.SetContext(request.Context())
				if prepared {
					// It is canceled while the body is read.
					notification.SetBody(&cancelingBody{ReadSeeker: notification.Body(), cancel: func() {
						b.CancelQBlockObservation(request.Token(), nil)
						responseadmission.Announce(notification, func() error { return test.check })
					}})
				} else {
					b.CancelQBlockObservation(request.Token(), nil)
					responseadmission.Announce(notification, func() error { return test.check })
				}
				handled, err := b.WriteNotification(notification, nil)
				require.True(t, handled)
				requireCanceledAndRefused(t, err, test.want)
				require.Empty(t, cc.sent)
			}
		})
	}
}

// requireCanceledAndRefused checks that err, that of a notification of a
// canceled observation, also wraps refusal, unless it is nil.
func requireCanceledAndRefused(t *testing.T, err, refusal error) {
	t.Helper()
	require.ErrorIs(t, err, ErrQBlockObservationCanceled)
	if refusal == nil {
		return
	}
	var notSent *requestnotsent.Error
	require.ErrorAs(t, err, &notSent)
	require.ErrorIs(t, err, refusal)
}

// cancelingBody calls cancel when it is read.
type cancelingBody struct {
	io.ReadSeeker
	cancel func()
}

func (b *cancelingBody) Read(p []byte) (int, error) {
	b.cancel()
	return b.ReadSeeker.Read(p)
}

// What a registration with Q-Block left stays when one without Q-Block that was
// handled before is accepted, by the arrival of the requests or, if they have
// none, by the order in which they were handled.
func TestQBlockObservationOfLaterRegistrationKept(t *testing.T) {
	type scope struct {
		cc      *qTestTransport
		b       *Engine[*qTestTransport]
		request *pool.Message
		replace func()
	}
	notification := func(s *scope, observe bool) *pool.Message {
		response := newTestNotification(s.request, 3)
		response.SetType(message.NonConfirmable)
		if !observe {
			response.Remove(message.Observe)
		}
		return response
	}
	requireCanceled := func(t *testing.T, s *scope) {
		t.Helper()
		_, err := s.b.WriteNotification(notification(s, true), nil)
		require.ErrorIs(t, err, ErrQBlockObservationCanceled)
	}
	for name, run := range map[string]func(t *testing.T, s *scope){
		"registered later": func(t *testing.T, s *scope) {
			var claim qObservationClaim
			require.True(t, s.b.claimQObservationSlot(s.request, nil, &claim))
			require.NoError(t, s.b.registerQObservation(s.request, nil, SZX16, &claim))
			s.replace()
			handled, err := s.b.WriteNotification(notification(s, true), nil)
			require.NoError(t, err)
			require.True(t, handled)
		},
		"canceled later": func(t *testing.T, s *scope) {
			require.NoError(t, s.b.registerQObservation(s.request, nil, SZX16, nil))
			s.b.CancelQBlockObservation(s.request.Token(), nil)
			s.replace()
			requireCanceled(t, s)
		},
		"canceled while handled": func(t *testing.T, s *scope) {
			var claim qObservationClaim
			require.True(t, s.b.claimQObservationSlot(s.request, nil, &claim))
			s.b.CancelQBlockObservation(s.request.Token(), nil)
			s.b.releaseQObservationClaim(&claim)
			s.replace()
			requireCanceled(t, s)
		},
		"refused": func(t *testing.T, s *scope) {
			var claim qObservationClaim
			require.True(t, s.b.claimQObservationSlot(s.request, nil, &claim))
			s.b.releaseQObservationClaim(&claim)
			s.replace()
			requireCanceled(t, s)
		},
		"being handled": func(t *testing.T, s *scope) {
			var claim qObservationClaim
			require.True(t, s.b.claimQObservationSlot(s.request, nil, &claim))
			s.replace()
			_, err := s.b.WriteNotification(notification(s, true), nil)
			var notSent *requestnotsent.Error
			require.ErrorAs(t, err, &notSent)
			s.b.releaseQObservationClaim(&claim)
			requireCanceled(t, s)
		},
		"ended by its final notification": func(t *testing.T, s *scope) {
			require.NoError(t, s.b.registerQObservation(s.request, nil, SZX16, nil))
			_, err := s.b.WriteNotification(notification(s, false), nil)
			require.NoError(t, err)
			s.replace()
			requireCanceled(t, s)
		},
		"final notification not sent": func(t *testing.T, s *scope) {
			require.NoError(t, s.b.registerQObservation(s.request, nil, SZX16, nil))
			s.cc.sendErr, s.cc.sendHook = &requestnotsent.Error{Err: errors.New("not sent")}, s.replace
			_, err := s.b.WriteNotification(notification(s, false), nil)
			require.Error(t, err)
			s.cc.sendErr, s.cc.sendHook = nil, nil
			require.NotEmpty(t, s.b.qObservations)
		},
	} {
		for _, arrivals := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s, arrivals %v", name, arrivals), func(t *testing.T) {
				observations := qRetainedObservations.Load()
				cc := &qTestTransport{testClient: newTestClient(), jobs: make(map[string]qBlockTestJob)}
				b := New(cc, nil)
				newRequest := func(arrival uint64) *pool.Message {
					request := pool.NewMessage(context.Background())
					if arrivals {
						request.SetContext(observationidentity.WithRequestArrival(request.Context(), arrival))
					}
					request.SetCode(codes.GET)
					request.SetToken([]byte("observe"))
					request.SetObserve(0)
					return request
				}
				earlier := newRequest(1)
				require.NoError(t, b.registerQObservation(earlier, nil, SZX16, nil))
				s := &scope{cc: cc, b: b, request: newRequest(3)}
				order := b.RegistrationOrder(0)
				s.replace = func() {
					if arrivals {
						// The later request was handled first.
						order = b.RegistrationOrder(2)
					}
					b.EndReplacedQBlockObservation(earlier.Token(), nil, order)
				}
				run(t, s)
				b.CloseQBlockTransfers()
				require.Equal(t, observations, qRetainedObservations.Load())
			})
		}
	}
}

func TestLatestQObservationOrder(t *testing.T) {
	claims := make(map[*qObservationClaim]struct{})
	require.Zero(t, latestQOrder(claims))
	const count = 16
	for i := range uint64(count) {
		claims[&qObservationClaim{order: RegistrationOrder{registrations: i + 1}}] = struct{}{}
	}
	require.Equal(t, uint64(count), latestQOrder(claims).registrations)
}

// The arrivals decide the order when both requests have one, also when they were
// handled in another order.
func TestRegistrationOrderAfter(t *testing.T) {
	for _, test := range []struct {
		name          string
		qBlock, other RegistrationOrder
		after         bool
	}{
		{name: "came and handled later", qBlock: RegistrationOrder{2, 2}, other: RegistrationOrder{1, 1}, after: true},
		{name: "came later, handled earlier", qBlock: RegistrationOrder{2, 1}, other: RegistrationOrder{1, 1}, after: true},
		{name: "came earlier, handled later", qBlock: RegistrationOrder{1, 1}, other: RegistrationOrder{2, 0}},
		{name: "came and handled earlier", qBlock: RegistrationOrder{1, 1}, other: RegistrationOrder{2, 1}},
		{name: "no arrival, handled later", qBlock: RegistrationOrder{0, 2}, other: RegistrationOrder{0, 1}, after: true},
		{name: "no arrival, handled earlier", qBlock: RegistrationOrder{0, 1}, other: RegistrationOrder{0, 1}},
		{name: "answer without arrival, handled later", qBlock: RegistrationOrder{2, 2}, other: RegistrationOrder{0, 1}, after: true},
		{name: "answer without arrival, handled earlier", qBlock: RegistrationOrder{2, 1}, other: RegistrationOrder{0, 1}},
	} {
		t.Run(test.name, func(t *testing.T) {
			require.Equal(t, test.after, test.qBlock.after(test.other))
		})
	}
}

// An observation is registered in the order in which its request was handled,
// not in that in which it was answered.
func TestQBlockObservationReplacedByLaterRequest(t *testing.T) {
	b := New(&qTestTransport{testClient: newTestClient(), jobs: make(map[string]qBlockTestJob)}, nil)
	request := pool.NewMessage(context.Background())
	request.SetCode(codes.GET)
	request.SetToken([]byte("observe"))
	request.SetObserve(0)
	var claim qObservationClaim
	require.True(t, b.claimQObservationSlot(request, nil, &claim))
	order := b.RegistrationOrder(0)
	require.NoError(t, b.registerQObservation(request, nil, SZX16, &claim))
	b.EndReplacedQBlockObservation(request.Token(), nil, order)
	require.Empty(t, b.qObservations)
	b.CloseQBlockTransfers()
}

// Only the answer to a later registration, and without OSCORE, replaces an
// observation without being marked as such by the connection.
func TestQBlockObservationAwaitsReplacement(t *testing.T) {
	for _, test := range []struct {
		name                      string
		protected, later, answers bool
	}{
		{name: "earlier observation", answers: true},
		{name: "protected observation", protected: true},
		{name: "later observation", later: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			b := New(&qTestTransport{testClient: newTestClient(), jobs: make(map[string]qBlockTestJob)}, nil)
			defer b.CloseQBlockTransfers()
			request := pool.NewMessage(oscore.ContextWithRequestInfo(context.Background(), oscore.RequestInfo{Protected: test.protected}))
			request.SetCode(codes.GET)
			request.SetToken([]byte("observe"))
			request.SetObserve(0)
			before := b.RegistrationOrder(0)
			require.NoError(t, b.registerQObservation(request, nil, SZX16, nil))
			order := b.RegistrationOrder(0)
			if test.later {
				order = before
			}
			notification := newTestNotification(request, 2)
			require.False(t, b.AnswersRegistration(notification, nil))
			b.AwaitReplacement(request.Token(), nil, order)
			require.Equal(t, test.answers, b.AnswersRegistration(notification, nil))
			handled, err := b.WriteNotification(notification, nil)
			require.NoError(t, err)
			require.Equal(t, !test.answers, handled)
		})
	}
}

// A registration without Q-Block replaces the observation of its token, but the
// token still has an observer, whose notifications are left to the caller.
func TestQBlockObservationReplaced(t *testing.T) {
	newRequest := func(arrival uint64) *pool.Message {
		request := pool.NewMessage(observationidentity.WithRequestArrival(context.Background(), arrival))
		request.SetCode(codes.GET)
		request.SetToken([]byte("observe"))
		request.SetObserve(0)
		return request
	}
	const arrival = 2
	requireNotHandled := func(t *testing.T, b *Engine[*qTestTransport]) {
		t.Helper()
		handled, err := b.WriteNotification(newTestNotification(newRequest(arrival), 2), nil)
		require.NoError(t, err)
		require.False(t, handled)
	}
	for _, test := range []struct {
		name string
		run  func(t *testing.T, cc *qTestTransport, b *Engine[*qTestTransport], request *pool.Message, replace func())
	}{
		{name: "registered", run: func(_ *testing.T, _ *qTestTransport, _ *Engine[*qTestTransport], _ *pool.Message, replace func()) {
			replace()
		}},
		{name: "canceled", run: func(_ *testing.T, _ *qTestTransport, b *Engine[*qTestTransport], request *pool.Message, replace func()) {
			b.CancelQBlockObservation(request.Token(), nil)
			replace()
		}},
		{name: "being registered again", run: func(t *testing.T, _ *qTestTransport, b *Engine[*qTestTransport], request *pool.Message, replace func()) {
			var claim qObservationClaim
			require.True(t, b.claimQObservationSlot(request, nil, &claim))
			replace()
			b.releaseQObservationClaim(&claim)
		}},
		{name: "during a notification", run: func(t *testing.T, cc *qTestTransport, b *Engine[*qTestTransport], request *pool.Message, replace func()) {
			requireReplacedNotSent(t, cc, b, newTestNotification(request, 2), replace)
		}},
		{name: "during the final notification", run: func(t *testing.T, cc *qTestTransport, b *Engine[*qTestTransport], request *pool.Message, replace func()) {
			final := newTestNotification(request, 2)
			final.Remove(message.Observe)
			requireReplacedNotSent(t, cc, b, final, replace)
		}},
	} {
		t.Run(test.name, func(t *testing.T) {
			observations := qRetainedObservations.Load()
			cc := &qTestTransport{testClient: newTestClient(), jobs: make(map[string]qBlockTestJob)}
			b := New(cc, nil)
			request := newRequest(arrival)
			require.NoError(t, b.registerQObservation(request, nil, SZX16, nil))
			b.EndReplacedQBlockObservation(request.Token(), nil, b.RegistrationOrder(arrival-1))
			require.NotEmpty(t, b.qObservations, "that of a later request stays")
			test.run(t, cc, b, request, func() { b.EndReplacedQBlockObservation(request.Token(), nil, b.RegistrationOrder(arrival+1)) })
			require.Empty(t, b.qObservations)
			requireNotHandled(t, b)
			b.CloseQBlockTransfers()
			require.Equal(t, observations, qRetainedObservations.Load())
		})
	}
}

// requireReplacedNotSent requires that notification, whose observation is
// replaced while it is written, may be written again if it was not sent.
func requireReplacedNotSent(t *testing.T, cc *qTestTransport, b *Engine[*qTestTransport], notification *pool.Message, replace func()) {
	t.Helper()
	notification.SetType(message.NonConfirmable)
	cc.sendErr, cc.sendHook = &requestnotsent.Error{Err: context.Canceled}, replace
	_, err := b.WriteNotification(notification, nil)
	cc.sendErr, cc.sendHook = nil, nil
	var notSent *requestnotsent.Error
	require.ErrorAs(t, err, &notSent)
	require.NotErrorIs(t, err, ErrQBlockObservationCanceled)
}

// The caller may change a notification and write it again: its new body gets
// an ETag of its own, so that the client does not mix the two.
func TestQBlockObserveReusedNotificationGetsNewETag(t *testing.T) {
	cc := &qTestTransport{testClient: newTestClient(), jobs: make(map[string]qBlockTestJob)}
	b := New(cc, nil)
	defer b.CloseQBlockTransfers()
	qTestRegisteredObservation(t, b)

	sequence := uint32(1)
	notification := qTestNotification(&sequence, 0)
	notification.SetType(message.NonConfirmable)
	write := func(state byte, observe uint32) []byte {
		notification.SetObserve(observe)
		notification.SetBody(bytes.NewReader(bytes.Repeat([]byte{state}, 48)))
		sent := len(cc.sent)
		handled, err := b.WriteNotification(notification, nil)
		require.True(t, handled)
		require.NoError(t, err)
		require.Greater(t, len(cc.sent), sent)
		etag, err := cc.sent[sent].GetOptionBytes(message.ETag)
		require.NoError(t, err)
		return etag
	}
	first := write(1, 1)
	require.False(t, notification.HasOption(message.ETag), "the notification of the caller was changed")
	require.NotEqual(t, first, write(2, 2))

	// An ETag of the caller stays.
	notification.SetOptionBytes(message.ETag, []byte{7})
	require.Equal(t, []byte{7}, write(3, 3))
	require.True(t, notification.HasOption(message.ETag))
}
