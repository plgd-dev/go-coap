package qblock

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"net"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/plgd-dev/go-coap/v3/internal/writecontext"
	"github.com/plgd-dev/go-coap/v3/message"
	"github.com/plgd-dev/go-coap/v3/message/codes"
	"github.com/plgd-dev/go-coap/v3/message/pool"
	"github.com/plgd-dev/go-coap/v3/net/oscore"
	"github.com/plgd-dev/go-coap/v3/net/responsewriter"
	"github.com/stretchr/testify/require"
)

func TestQBlock1ReceiveTransfersAreIsolatedByOSCOREIdentity(t *testing.T) {
	tests := []struct {
		name  string
		first *oscore.RequestInfo
		next  *oscore.RequestInfo
	}{
		{
			name:  "different recipient IDs",
			first: &oscore.RequestInfo{Protected: true, RecipientID: []byte("clientA")},
			next:  &oscore.RequestInfo{Protected: true, RecipientID: []byte("clientB")},
		},
		{
			name:  "protected and plaintext",
			first: &oscore.RequestInfo{Protected: true, RecipientID: []byte("clientA")},
		},
		{
			name:  "different ID Contexts",
			first: &oscore.RequestInfo{Protected: true, RecipientID: []byte("client"), IDContext: []byte("context-a"), IDContextSet: true},
			next:  &oscore.RequestInfo{Protected: true, RecipientID: []byte("client"), IDContext: []byte("context-b"), IDContextSet: true},
		},
		{
			name:  "absent and present empty ID Contexts",
			first: &oscore.RequestInfo{Protected: true, RecipientID: []byte("client")},
			next:  &oscore.RequestInfo{Protected: true, RecipientID: []byte("client"), IDContextSet: true},
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			transport := &qTestTransport{testClient: newTestClient(), jobs: make(map[string]qBlockTestJob)}
			engine := New(transport, func(error) {})
			defer engine.CloseQBlockTransfers()
			remote := &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 5683}
			var delivered [][]byte
			handler := func(w *responsewriter.ResponseWriter[*qTestTransport], r *pool.Message) {
				body, err := r.ReadBody()
				require.NoError(t, err)
				delivered = append(delivered, body)
				require.NoError(t, w.SetResponse(codes.Changed, message.TextPlain, nil))
			}
			send := func(info *oscore.RequestInfo, num int64, more bool, value byte) error {
				req := qBlock1Request(t, transport, info, nil, num, more, bytes.Repeat([]byte{value}, 16))
				defer transport.ReleaseMessage(req)
				w := responsewriter.New(transport.AcquireMessage(req.Context()), transport)
				defer transport.ReleaseMessage(w.Message())
				return engine.handleQBlock1(w, req, SZX16, remote, handler)
			}

			require.NoError(t, send(test.first, 0, true, 'A'))
			require.NoError(t, send(test.next, 1, false, 'B'))
			require.Empty(t, delivered, "another identity's block completed the first client's transfer")

			require.NoError(t, send(test.first, 1, false, 'A'))
			require.Equal(t, [][]byte{bytes.Repeat([]byte("A"), 32)}, delivered,
				"the original transfer must complete without the other client's payload")

			require.NoError(t, send(test.next, 0, true, 'B'))
			require.Equal(t, [][]byte{
				bytes.Repeat([]byte("A"), 32),
				bytes.Repeat([]byte("B"), 32),
			}, delivered, "the second identity's independent transfer should remain completable")
		})
	}
}

func TestQBlock1RawOSCOREOptionScopesTransfersWithoutRequestInfo(t *testing.T) {
	transport := &qTestTransport{testClient: newTestClient(), jobs: make(map[string]qBlockTestJob)}
	engine := New(transport, func(error) {})
	defer engine.CloseQBlockTransfers()
	remote := &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 5683}
	makeOption := func(senderID string, partialIV byte) []byte {
		value, err := (oscore.OptionValue{
			PartialIV: []byte{partialIV}, SenderID: []byte(senderID), SenderIDSet: true,
		}).MarshalBinary()
		require.NoError(t, err)
		return value
	}
	var delivered [][]byte
	handler := func(w *responsewriter.ResponseWriter[*qTestTransport], r *pool.Message) {
		body, err := r.ReadBody()
		require.NoError(t, err)
		delivered = append(delivered, body)
		require.NoError(t, w.SetResponse(codes.Changed, message.TextPlain, nil))
	}
	send := func(option []byte, num int64, more bool, value byte) {
		req := qBlock1Request(t, transport, nil, option, num, more, bytes.Repeat([]byte{value}, 16))
		defer transport.ReleaseMessage(req)
		w := responsewriter.New(transport.AcquireMessage(req.Context()), transport)
		defer transport.ReleaseMessage(w.Message())
		require.NoError(t, engine.handleQBlock1(w, req, SZX16, remote, handler))
	}

	clientAFirst := makeOption("clientA", 1)
	clientB := makeOption("clientB", 1)
	clientANext := makeOption("clientA", 2)
	send(clientAFirst, 0, true, 'A')
	send(clientB, 1, false, 'B')
	require.Empty(t, delivered, "a different raw OSCORE identity must not complete client A's transfer")

	send(clientANext, 1, false, 'A')
	require.Equal(t, [][]byte{bytes.Repeat([]byte("A"), 32)}, delivered,
		"Partial IV changes must not change the transfer identity")
	send(clientB, 0, true, 'B')
	require.Equal(t, [][]byte{
		bytes.Repeat([]byte("A"), 32),
		bytes.Repeat([]byte("B"), 32),
	}, delivered)
}

func TestQBlock1RawOSCOREIdentityDiffersFromTheVerifiedOne(t *testing.T) {
	transport := newTestClient()
	info := &oscore.RequestInfo{
		Protected: true, RecipientID: []byte("clientA"), IDContext: []byte{}, IDContextSet: true,
	}
	option, err := (oscore.OptionValue{
		PartialIV: []byte{1}, SenderID: []byte("clientA"), SenderIDSet: true,
		IDContext: []byte{}, IDContextSet: true,
	}).MarshalBinary()
	require.NoError(t, err)
	nextOption, err := (oscore.OptionValue{
		PartialIV: []byte{2}, SenderID: []byte("clientA"), SenderIDSet: true,
		IDContext: []byte{}, IDContextSet: true,
	}).MarshalBinary()
	require.NoError(t, err)

	makeRequest := func(info *oscore.RequestInfo, raw []byte) *pool.Message {
		req := transport.AcquireMessage(context.Background())
		req.SetCode(codes.POST)
		require.NoError(t, req.SetPath("/upload"))
		require.NoError(t, req.SetRequestTag([]byte("tag12345")))
		req.SetOptionUint32(message.Size1, 32)
		if info != nil {
			req.SetContext(oscore.ContextWithRequestInfo(req.Context(), *info))
		}
		if raw != nil {
			req.SetOptionBytes(message.OSCORE, raw)
		}
		return req
	}

	withInfo := makeRequest(info, nil)
	withRaw := makeRequest(nil, option)
	withNextRaw := makeRequest(nil, nextOption)
	withoutContext := makeRequest(&oscore.RequestInfo{Protected: true, RecipientID: []byte("clientA")}, nil)
	plaintext := makeRequest(nil, nil)
	defer transport.ReleaseMessage(withInfo)
	defer transport.ReleaseMessage(withRaw)
	defer transport.ReleaseMessage(withNextRaw)
	defer transport.ReleaseMessage(withoutContext)
	defer transport.ReleaseMessage(plaintext)

	key := qTransferKey(withInfo, nil, []byte("tag"), false)
	rawKey := qTransferKey(withRaw, nil, []byte("tag"), false)
	require.NotEqual(t, key, rawKey, "the raw OSCORE option only claims an identity")
	require.Equal(t, rawKey, qTransferKey(withNextRaw, nil, []byte("tag"), false),
		"Partial IV must not change the transfer identity")
	require.NotEqual(t, key, qTransferKey(withoutContext, nil, []byte("tag"), false),
		"a present empty ID Context must differ from an absent ID Context")
	require.NotEqual(t, key, qTransferKey(plaintext, nil, []byte("tag"), false),
		"protected and plaintext requests must not share transfer state")
}

func TestQBlock1RawOSCOREFallbackDistinguishesMalformedOptions(t *testing.T) {
	transport := newTestClient()
	tests := []struct {
		name string
		a    [][]byte
		b    [][]byte
	}{
		{
			name: "multiple options",
			a:    [][]byte{{0x09, 0x01}, {0x09, 0x02}},
			b:    [][]byte{{0x09, 0x01}, {0x09, 0x03}},
		},
		{
			name: "invalid encoding",
			a:    [][]byte{{0x09}},
			b:    [][]byte{{0xe0}},
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			makeRequest := func(values [][]byte) *pool.Message {
				req := transport.AcquireMessage(context.Background())
				req.SetCode(codes.POST)
				require.NoError(t, req.SetPath("/upload"))
				require.NoError(t, req.SetRequestTag([]byte("same-tag")))
				options := append(message.Options(nil), req.Options()...)
				for _, value := range values {
					options = append(options, message.Option{ID: message.OSCORE, Value: bytes.Clone(value)})
				}
				req.ResetOptionsTo(options)
				return req
			}
			first := makeRequest(test.a)
			defer transport.ReleaseMessage(first)
			second := makeRequest(test.b)
			defer transport.ReleaseMessage(second)

			firstKey := qTransferKey(first, nil, []byte("same-tag"), false)
			require.Equal(t, firstKey, qTransferKey(first, nil, []byte("same-tag"), false),
				"the same raw options must produce a stable transfer key")
			require.NotEqual(t, firstKey, qTransferKey(second, nil, []byte("same-tag"), false),
				"different malformed raw options must remain isolated")
		})
	}
}

func TestQBlock1QBlock2ResponseKeepsOriginalRequestIdentity(t *testing.T) {
	transport := &qTestTransport{testClient: newTestClient(), jobs: make(map[string]qBlockTestJob)}
	engine := New(transport, func(error) {})
	defer engine.CloseQBlockTransfers()
	remote := &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 5683}
	clientA := &oscore.RequestInfo{Protected: true, RecipientID: []byte("client-a")}
	clientB := oscore.RequestInfo{Protected: true, RecipientID: []byte("client-b")}
	q2Capability, err := EncodeQBlockOption(SZX16, 0, true)
	require.NoError(t, err)
	handler := func(w *responsewriter.ResponseWriter[*qTestTransport], r *pool.Message) {
		r.SetContext(oscore.ContextWithRequestInfo(r.Context(), clientB))
		require.NoError(t, w.SetResponse(codes.Changed, message.AppOctets,
			bytes.NewReader(bytes.Repeat([]byte("A"), 64))))
	}
	sendQ1 := func(num int64, more bool) {
		request := qBlock1Request(t, transport, clientA, nil, num, more, bytes.Repeat([]byte("Q"), 16))
		request.SetOptionUint32(message.QBlock2, q2Capability)
		writer := responsewriter.New(transport.AcquireMessage(request.Context()), transport)
		require.NoError(t, engine.handleQBlock1(writer, request, SZX16, remote, handler))
		transport.ReleaseMessage(request)
		transport.ReleaseMessage(writer.Message())
	}
	sendQ1(0, true)
	sendQ1(1, false)

	resumeQ2Transfer := func(info *oscore.RequestInfo) error {
		request := transport.AcquireMessage(context.Background())
		request.SetCode(codes.POST)
		request.SetType(message.NonConfirmable)
		request.SetToken([]byte("shared"))
		require.NoError(t, request.SetPath("/upload"))
		require.NoError(t, request.SetRequestTag([]byte("tag12345")))
		value, encodeErr := EncodeQBlockOption(SZX16, 1, false)
		require.NoError(t, encodeErr)
		request.SetOptionUint32(message.QBlock2, value)
		request.SetContext(oscore.ContextWithRequestInfo(request.Context(), *info))
		writer := responsewriter.New(transport.AcquireMessage(request.Context()), transport)
		err := engine.handleQBlock2(writer, request, SZX16, remote, handler)
		if err == nil {
			body, readErr := io.ReadAll(writer.Message().Body())
			require.NoError(t, readErr)
			require.Equal(t, bytes.Repeat([]byte("A"), 16), body)
		}
		transport.ReleaseMessage(request)
		transport.ReleaseMessage(writer.Message())
		return err
	}

	require.NoError(t, resumeQ2Transfer(clientA), "Q2 response must use the identity captured before the handler receives the request")
	require.ErrorIs(t, resumeQ2Transfer(&clientB), ErrQBlockInvalidNUM,
		"the handler's modified request identity must not gain access to the cached response")
}

func qBlock1Request(
	t *testing.T,
	transport *qTestTransport,
	info *oscore.RequestInfo,
	oscoreOption []byte,
	num int64,
	more bool,
	body []byte,
) *pool.Message {
	t.Helper()
	req := transport.AcquireMessage(context.Background())
	req.SetCode(codes.POST)
	req.SetType(message.NonConfirmable)
	req.SetToken([]byte("shared"))
	require.NoError(t, req.SetPath("/upload"))
	require.NoError(t, req.SetRequestTag([]byte("tag12345")))
	req.SetOptionUint32(message.Size1, 32)
	value, err := EncodeQBlockOption(SZX16, num, more)
	require.NoError(t, err)
	req.SetOptionUint32(message.QBlock1, value)
	req.SetBody(bytes.NewReader(body))
	if info != nil {
		req.SetContext(oscore.ContextWithRequestInfo(req.Context(), *info))
	}
	if oscoreOption != nil {
		req.SetOptionBytes(message.OSCORE, oscoreOption)
	}
	return req
}

// q1ScheduleFixture drives NON Q-Block1 payloads of one body through Handle
// over a transport whose deadline scheduler can be made to fail.
type q1ScheduleFixture struct {
	t         *testing.T
	cc        *qTestTransport
	b         *Engine[*qTestTransport]
	ctx       context.Context
	reported  []error
	delivered [][]byte
	// tag, when set, replaces the Request-Tag of qBlock1Request.
	tag []byte
	// noResponse, when set, is the No-Response option of each payload.
	noResponse *uint32
	// reportHook, if set, runs when the engine reports an error, after the
	// error is recorded in reported.
	reportHook func()
}

func newQ1ScheduleFixture(t *testing.T, scheduleErr error) *q1ScheduleFixture {
	f := &q1ScheduleFixture{t: t, cc: &qTestTransport{
		testClient:  newTestClient(),
		jobs:        make(map[string]qBlockTestJob),
		scheduleErr: scheduleErr,
	}, ctx: context.Background()}
	f.b = New(f.cc, func(err error) {
		f.reported = append(f.reported, err)
		if hook := f.reportHook; hook != nil {
			hook()
		}
	})
	t.Cleanup(f.b.CloseQBlockTransfers)
	return f
}

// send handles payload num of a bodySize-byte body and returns its response.
// Each payload has a token of its own, q1PayloadToken(num).
func (f *q1ScheduleFixture) send(num int64, more bool, bodySize uint32) *pool.Message {
	return f.sendType(message.NonConfirmable, num, more, bodySize)
}

// sendType is send for a payload of the given message type.
func (f *q1ScheduleFixture) sendType(typ message.Type, num int64, more bool, bodySize uint32) *pool.Message {
	return f.sendBody(typ, num, more, bodySize, nil)
}

// sendBody is sendType for a payload read from body, or from the default
// payload when body is nil.
func (f *q1ScheduleFixture) sendBody(typ message.Type, num int64, more bool, bodySize uint32, body io.ReadSeeker) *pool.Message {
	req := f.request(typ, num, more, bodySize, body)
	defer f.cc.ReleaseMessage(req)
	w := responsewriter.New(f.cc.AcquireMessage(req.Context()), f.cc, req.Options()...)
	f.t.Cleanup(func() { f.cc.ReleaseMessage(w.Message()) })
	require.True(f.t, f.b.Handle(w, req, SZX16, q1TestRemote,
		func(w *responsewriter.ResponseWriter[*qTestTransport], r *pool.Message) {
			body, err := r.ReadBody()
			require.NoError(f.t, err)
			f.delivered = append(f.delivered, body)
			require.NoError(f.t, w.SetResponse(codes.Changed, message.TextPlain, nil))
		}))
	return w.Message()
}

var q1TestRemote = &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 5683}

// request returns payload num of a bodySize-byte body, as sendBody sends it.
func (f *q1ScheduleFixture) request(typ message.Type, num int64, more bool, bodySize uint32, body io.ReadSeeker) *pool.Message {
	req := qBlock1Request(f.t, f.cc, nil, nil, num, more, bytes.Repeat([]byte{byte('A' + num)}, 16))
	if body != nil {
		req.SetBody(body)
	}
	if f.tag != nil {
		require.NoError(f.t, req.SetRequestTag(f.tag))
	}
	req.SetType(typ)
	req.SetContext(f.ctx)
	req.SetToken(q1PayloadToken(num))
	req.SetOptionUint32(message.Size1, bodySize)
	if f.noResponse != nil {
		req.SetOptionUint32(message.NoResponse, *f.noResponse)
	}
	return req
}

// requireNoResponse checks that the payload got no response: RFC 9177
// section 4.4 sends none to a NON payload of an incomplete set.
func (f *q1ScheduleFixture) requireNoResponse(response *pool.Message) {
	require.Equal(f.t, codes.Empty, response.Code())
	require.False(f.t, response.IsModified())
	require.Empty(f.t, f.cc.sent)
}

func q1PayloadToken(num int64) message.Token {
	return message.Token(fmt.Sprintf("p%d", num))
}

// transfer returns the only transfer of the engine.
func (f *q1ScheduleFixture) transfer() *q1ReceiveTransfer {
	f.b.q1ReceiveMu.Lock()
	count := len(f.b.q1Receivers)
	var transfer *q1ReceiveTransfer
	for _, current := range f.b.q1Receivers {
		transfer = current
	}
	f.b.q1ReceiveMu.Unlock()
	require.Equal(f.t, 1, count)
	return transfer
}

// runMissingReport runs the only scheduled job as if its deadline passed and
// returns the 4.08 report it sent. The report answers the last payload
// received, num of the set, more: RFC 9177 section 4.4 has it carry that
// payload's token and Q-Block1 option.
func (f *q1ScheduleFixture) runMissingReport(num int64, more bool) []uint32 {
	require.Len(f.t, f.cc.jobs, 1)
	f.makeReportsDue()
	for key, job := range f.cc.jobs {
		delete(f.cc.jobs, key)
		require.NoError(f.t, job.run())
	}
	require.Len(f.t, f.cc.sent, 1)
	report := f.cc.sent[0]
	require.Equal(f.t, codes.RequestEntityIncomplete, report.Code())
	require.Equal(f.t, q1PayloadToken(num), report.Token())
	want, err := EncodeQBlockOption(SZX16, num, more)
	require.NoError(f.t, err)
	got, err := report.GetOptionUint32(message.QBlock1)
	require.NoError(f.t, err)
	require.Equal(f.t, want, got)
	body, err := report.ReadBody()
	require.NoError(f.t, err)
	missing, err := DecodeMissingBlocks(nil, body)
	require.NoError(f.t, err)
	return missing
}

func TestQBlock1StoredPayloadIsNotRefusedWhenScheduleFull(t *testing.T) {
	transfersBefore := qRetainedTransfers.Load()
	f := newQ1ScheduleFixture(t, ErrQBlockScheduleFull)

	// The payload is stored even though its missing-payload report cannot be
	// scheduled. Refusing it with 5.03 would tell the client to give up a body
	// the server keeps and may still complete and execute.
	f.requireNoResponse(f.send(0, true, 32))
	require.Len(t, f.reported, 1)
	require.ErrorIs(t, f.reported[0], ErrQBlockScheduleFull)
	require.Empty(t, f.cc.jobs)
	require.Empty(t, f.delivered)

	// Once the scheduler has room, the next payload of the body, here a
	// retransmission, arms the missing-payload report again.
	f.cc.scheduleErr = nil
	f.requireNoResponse(f.send(0, true, 32))
	require.Len(t, f.cc.jobs, 1)
	require.Len(t, f.reported, 1)

	require.Equal(t, codes.Changed, f.send(1, false, 32).Code())
	require.Equal(t, [][]byte{append(bytes.Repeat([]byte("A"), 16), bytes.Repeat([]byte("B"), 16)...)}, f.delivered)
	require.Len(t, f.reported, 1)

	f.b.CloseQBlockTransfers()
	require.Equal(t, transfersBefore, qRetainedTransfers.Load())
}

// Only a full scheduler lets a payload go on without its report; any other
// scheduling error still fails the payload.
func TestQBlock1ReportSchedulingErrorsFailThePayload(t *testing.T) {
	for _, scheduleErr := range []error{context.Canceled, errors.New("scheduler failure")} {
		t.Run(scheduleErr.Error(), func(t *testing.T) {
			transfersBefore := qRetainedTransfers.Load()
			f := newQ1ScheduleFixture(t, scheduleErr)
			require.Equal(t, codes.BadRequest, f.send(0, true, 32).Code())
			require.Len(t, f.reported, 1)
			require.ErrorIs(t, f.reported[0], scheduleErr)
			// The refused payload is not kept: it is released at once rather
			// than when its transfer expires.
			f.requireEnded(transfersBefore)
		})
	}
	t.Run("transport unavailable", func(t *testing.T) {
		cc := newTestClient()
		b := New(cc, func(error) {})
		defer b.CloseQBlockTransfers()
		req := qBlock1Request(t, &qTestTransport{testClient: cc}, nil, nil, 0, true, bytes.Repeat([]byte("A"), 16))
		defer cc.ReleaseMessage(req)
		w := responsewriter.New(cc.AcquireMessage(req.Context()), cc)
		defer cc.ReleaseMessage(w.Message())
		require.True(t, b.Handle(w, req, SZX16, &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 5683},
			func(*responsewriter.ResponseWriter[*testClient], *pool.Message) {}))
		require.Equal(t, codes.BadRequest, w.Message().Code())
	})
}

// A body whose report never got scheduled is still reclaimed by its
// expiration, without a 5.03. The expiration pass that finds it expired tries
// once to schedule the report it owes and, with the scheduler still full,
// releases it.
func TestQBlock1UnscheduledTransferExpires(t *testing.T) {
	transfersBefore := qRetainedTransfers.Load()
	f := newQ1ScheduleFixture(t, ErrQBlockScheduleFull)
	f.requireNoResponse(f.send(0, true, 48))
	f.requireNoResponse(f.send(1, true, 48))
	require.Equal(t, transfersBefore+1, qRetainedTransfers.Load())
	require.Positive(t, f.b.qRetainedBytes.Load())

	f.b.CheckExpirations(time.Now())
	require.Len(t, f.b.q1Receivers, 1)
	require.Zero(t, f.expireAll())
	require.Zero(t, f.b.q1ReceiveBytes)
	require.Zero(t, f.b.qRetainedBytes.Load())
	require.Equal(t, transfersBefore, qRetainedTransfers.Load())
	require.Empty(t, f.cc.jobs)
	require.Empty(t, f.delivered)
}

// expireAll runs expiration passes, each after the transfers, also one kept
// for its owed report, expired, until none is left. It returns the number of
// 4.08 reports sent meanwhile, which must be none, as an expiration pass
// never sends, and forgets them.
func (f *q1ScheduleFixture) expireAll() int {
	sent := 0
	at := time.Now()
	for range 3 {
		at = at.Add(f.b.config.NonPartialTimeout() + f.b.config.NonReceiveTimeout + time.Second)
		f.b.CheckExpirations(at)
		for _, report := range f.cc.sent {
			require.Equal(f.t, codes.RequestEntityIncomplete, report.Code())
		}
		sent += len(f.cc.sent)
		f.cc.sent = nil
		if len(f.b.q1Receivers) == 0 {
			return sent
		}
	}
	require.Empty(f.t, f.b.q1Receivers, "expiration must release the transfer")
	return sent
}

// RFC 9177 section 4.4: a payload lost under a full scheduler is still asked
// for once a later payload of the body arms the report.
func TestQBlock1GapIsReportedOnceTheSchedulerHasRoom(t *testing.T) {
	f := newQ1ScheduleFixture(t, ErrQBlockScheduleFull)
	f.requireNoResponse(f.send(0, true, 48))
	f.requireNoResponse(f.send(2, false, 48))
	require.Empty(t, f.cc.jobs)

	f.cc.scheduleErr = nil
	f.requireNoResponse(f.send(2, false, 48))
	require.Equal(t, []uint32{1}, f.runMissingReport(2, false))
	require.Empty(t, f.delivered)
}

// When the last payloads of a set are lost under a full scheduler, no
// further payload arms the report: the periodic expiration pass does, so
// the client is still asked for them before the body expires.
func TestQBlock1LostTailIsReportedFromCheckExpirations(t *testing.T) {
	f := newQ1ScheduleFixture(t, ErrQBlockScheduleFull)
	f.requireNoResponse(f.send(0, true, 32))
	require.Len(t, f.reported, 1)

	// Still full: the report stays pending, without an error on each pass.
	f.b.CheckExpirations(time.Now())
	require.Empty(t, f.cc.jobs)
	require.Len(t, f.reported, 1)

	f.cc.scheduleErr = nil
	f.b.CheckExpirations(time.Now())
	require.Equal(t, []uint32{1}, f.runMissingReport(0, true))
	require.Len(t, f.reported, 1)
}

// A retry that fails for another reason keeps the report pending, so a later
// pass still sends the 4.08. Such a failure is reported once, not on every
// pass.
func TestQBlock1PendingReportSurvivesOtherSchedulingErrors(t *testing.T) {
	f := newQ1ScheduleFixture(t, ErrQBlockScheduleFull)
	f.requireNoResponse(f.send(0, true, 32))
	require.Len(t, f.reported, 1)

	failure := errors.New("scheduler failure")
	f.cc.scheduleErr = failure
	f.b.CheckExpirations(time.Now())
	f.b.CheckExpirations(time.Now())
	require.Len(t, f.reported, 2)
	require.ErrorIs(t, f.reported[1], failure)
	require.Empty(t, f.cc.jobs)

	f.cc.scheduleErr = nil
	f.b.CheckExpirations(time.Now())
	require.Equal(t, []uint32{1}, f.runMissingReport(0, true))
	require.Len(t, f.reported, 2)
}

// The transport refuses to schedule once the connection has closed: the
// pending report is then dropped without an error, and the transfer is still
// reclaimed by its expiration.
func TestQBlock1PendingReportStopsWhenTheConnectionCloses(t *testing.T) {
	transfersBefore := qRetainedTransfers.Load()
	f := newQ1ScheduleFixture(t, ErrQBlockScheduleFull)
	f.requireNoResponse(f.send(0, true, 32))
	require.Len(t, f.reported, 1)

	f.cc.scheduleErr = context.Canceled
	f.b.CheckExpirations(time.Now())
	require.Empty(t, f.cc.jobs)
	require.False(t, f.transfer().unscheduled)
	require.Len(t, f.reported, 1)

	f.b.CheckExpirations(time.Now().Add(f.b.config.NonPartialTimeout() + time.Second))
	require.Empty(t, f.b.q1Receivers)
	require.Equal(t, transfersBefore, qRetainedTransfers.Load())
	require.Empty(t, f.cc.sent)
}

type q1PayloadContextKey struct{}

// sendWithContext is send of a payload with more set, with a request
// context that carries num and is canceled once the payload has been handled,
// as a processor that derives the request context may do.
func (f *q1ScheduleFixture) sendWithContext(num int64, bodySize uint32) *pool.Message {
	ctx, cancel := context.WithCancel(context.WithValue(context.Background(), q1PayloadContextKey{}, num))
	defer cancel()
	f.ctx = ctx
	return f.send(num, true, bodySize)
}

// requireReportContext checks that the report sent was sent with a live
// context of payload num, the payload whose token it carries.
func (f *q1ScheduleFixture) requireReportContext(num int64) {
	require.Len(f.t, f.cc.sentContexts, 1)
	ctx := f.cc.sentContexts[0]
	require.NoError(f.t, ctx.Err())
	require.Equal(f.t, num, ctx.Value(q1PayloadContextKey{}))
}

// A report is sent after the payload has been handled, so it must not be
// stopped by the end of the request's context, while keeping its values.
func TestQBlock1ReportOutlivesTheRequestContext(t *testing.T) {
	t.Run("scheduled", func(t *testing.T) {
		f := newQ1ScheduleFixture(t, nil)
		f.requireNoResponse(f.sendWithContext(0, 32))
		require.Equal(t, []uint32{1}, f.runMissingReport(0, true))
		f.requireReportContext(0)
	})
	t.Run("pending", func(t *testing.T) {
		f := newQ1ScheduleFixture(t, ErrQBlockScheduleFull)
		f.requireNoResponse(f.sendWithContext(0, 32))
		f.cc.scheduleErr = nil
		f.b.CheckExpirations(time.Now())
		require.Equal(t, []uint32{1}, f.runMissingReport(0, true))
		f.requireReportContext(0)
	})
}

// RFC 9177 section 4.4 has the report answer the last payload received, with
// its token, and RFC 8613 section 8.3 has an OSCORE response protected for
// the request its token names. A job armed for an earlier payload, which a
// later one keeps, must use the context of the later payload as well.
func TestQBlock1ReportContextMatchesItsToken(t *testing.T) {
	f := newQ1ScheduleFixture(t, ErrQBlockScheduleFull)
	f.requireNoResponse(f.sendWithContext(0, 48))
	f.cc.scheduleErr = nil
	f.b.CheckExpirations(time.Now())
	require.Len(t, f.cc.jobs, 1)

	f.requireNoResponse(f.sendWithContext(1, 48))
	require.Equal(t, []uint32{2}, f.runMissingReport(1, true))
	f.requireReportContext(1)
}

// A report armed by an attempt can run, and fail to rearm, before that
// attempt records its success. The refused rearm must stay pending, so a
// later pass arms it.
func TestQBlock1StaleScheduleResultKeepsANewerRefusal(t *testing.T) {
	f := newQ1ScheduleFixture(t, ErrQBlockScheduleFull)
	f.requireNoResponse(f.send(0, true, 32))
	f.cc.scheduleErr = nil
	transfer := f.transfer()
	f.b.q1ReceiveMu.Lock()
	transfer.updated = time.Now().Add(-f.b.config.NonReceiveTimeout)
	f.b.q1ReceiveMu.Unlock()
	f.cc.scheduleHook = func(key string) {
		// The overdue job runs at once, and another transfer takes the slot
		// it frees.
		f.cc.scheduleHook = nil
		job := f.cc.jobs[key]
		delete(f.cc.jobs, key)
		f.cc.scheduleErr = ErrQBlockScheduleFull
		// The refused rearm stays pending and is not the job's error.
		require.NoError(t, job.run())
	}
	f.b.CheckExpirations(time.Now())
	require.Len(t, f.cc.sent, 1)
	require.Empty(t, f.cc.jobs)
	require.True(t, f.transfer().unscheduled)

	f.cc.scheduleErr = nil
	f.b.CheckExpirations(time.Now())
	require.Len(t, f.cc.jobs, 1)
}

// A completed body, kept to replay its response, has no report to send:
// completion forgets the pending one.
func TestQBlock1CompletionForgetsPendingReport(t *testing.T) {
	f := newQ1ScheduleFixture(t, ErrQBlockScheduleFull)
	f.requireNoResponse(f.send(0, true, 32))
	require.True(t, f.transfer().unscheduled)

	require.Equal(t, codes.Changed, f.send(1, false, 32).Code())
	require.True(t, f.transfer().completed)
	require.False(t, f.transfer().unscheduled)
	require.NoError(t, f.transfer().unscheduledErr)

	f.cc.scheduleErr = nil
	f.b.CheckExpirations(time.Now())
	require.Empty(t, f.cc.jobs)
	require.Len(t, f.reported, 1)
}

// A completed body is kept to replay its response until it expires, so
// completion releases the context of its last payload rather than keep the
// request's values alive that long.
func TestQBlock1CompletionReleasesTheReportContext(t *testing.T) {
	f := newQ1ScheduleFixture(t, nil)
	f.requireNoResponse(f.sendWithContext(0, 32))
	require.NotNil(t, f.transfer().reportContext)

	require.Equal(t, codes.Changed, f.send(1, false, 32).Code())
	require.True(t, f.transfer().completed)
	require.Nil(t, f.transfer().reportContext)
}

// Attempts to schedule a report are counted per transfer, so a new transfer
// under the same key starts again at the attempt number an expired one used.
// The result of the expired transfer's attempt, returning late, must not
// clear the refusal recorded for the new transfer.
func TestQBlock1StaleScheduleResultSkipsANewTransfer(t *testing.T) {
	f := newQ1ScheduleFixture(t, nil)
	f.cc.scheduleHook = func(string) {
		// The first transfer expires while its report is being scheduled,
		// and a new body under the same key gets a full scheduler.
		f.cc.scheduleHook = nil
		f.b.CheckExpirations(time.Now().Add(f.b.config.NonPartialTimeout() + time.Second))
		require.Empty(t, f.b.q1Receivers)
		f.cc.scheduleErr = ErrQBlockScheduleFull
		f.requireNoResponse(f.send(0, true, 32))
		require.True(t, f.transfer().unscheduled)
		require.Equal(t, uint64(1), f.transfer().reportAttempt)
	}
	f.requireNoResponse(f.send(0, true, 32))
	require.True(t, f.transfer().unscheduled)
	require.ErrorIs(t, f.transfer().unscheduledErr, ErrQBlockScheduleFull)

	// The job of the expired transfer finds no transfer to report on; the
	// new transfer's report is armed by the next pass.
	clear(f.cc.jobs)
	f.cc.scheduleErr = nil
	f.b.CheckExpirations(time.Now())
	require.Len(t, f.cc.jobs, 1)
}

// A report pending for a NON transfer is collected by an expiration pass and
// armed after the pass releases the lock. If that transfer expires and
// another body takes its key in between, the collected retry belongs to no
// live transfer and must leave the new one alone. A CON transfer in
// particular gets no report: RFC 9177 section 4.4 has the server send 4.08
// for missing NON payloads only, and the report would carry the CON token.
func TestQBlock1CollectedRetrySkipsAReplacingTransfer(t *testing.T) {
	for _, typ := range []message.Type{message.Confirmable, message.NonConfirmable} {
		t.Run(typ.String(), func(t *testing.T) {
			f := newQ1ScheduleFixture(t, ErrQBlockScheduleFull)
			f.requireNoResponse(f.send(0, true, 32))
			require.True(t, f.transfer().unscheduled)
			pending, _ := f.b.expireQ1Receivers(time.Now())
			require.Len(t, pending, 1)

			f.cc.scheduleErr = nil
			f.expireAll()
			f.sendType(typ, 0, true, 32)
			replacement := f.transfer()
			attempts := replacement.reportAttempt
			jobs := len(f.cc.jobs)

			f.b.retryQ1Missing(pending)
			require.Len(t, f.cc.jobs, jobs)
			require.Empty(t, f.cc.sent)
			require.Equal(t, attempts, replacement.reportAttempt)
		})
	}
}

// Deleting an expired NON transfer cancels its report job, but the worker
// may already have taken the job and run it only once a CON body has taken
// the key. The job must not send that transfer a NON 4.08 or arm another
// report for it.
func TestQBlock1ArmedReportSkipsAReplacingCONTransfer(t *testing.T) {
	f := newQ1ScheduleFixture(t, nil)
	f.requireNoResponse(f.send(0, true, 32))
	require.Len(t, f.cc.jobs, 1)
	var earlier *qBlockTestJob
	for key, job := range f.cc.jobs {
		// The worker takes the job before the transfer is deleted.
		delete(f.cc.jobs, key)
		earlier = &job
	}

	f.b.CheckExpirations(time.Now().Add(f.b.config.NonPartialTimeout() + time.Second))
	require.Empty(t, f.b.q1Receivers)
	f.sendType(message.Confirmable, 0, true, 32)
	replacement := f.transfer()
	require.Equal(t, message.Confirmable, replacement.mode)
	f.b.q1ReceiveMu.Lock()
	replacement.updated = replacement.updated.Add(-f.b.config.NonReceiveTimeout)
	retries := replacement.retries
	f.b.q1ReceiveMu.Unlock()
	f.cc.sent = nil

	require.NotNil(t, earlier)
	require.NoError(t, earlier.run())
	require.Empty(t, f.cc.jobs, "the earlier job must not arm a report for the replacement")
	require.Empty(t, f.cc.sent, "the earlier job must not report for the replacement")
	f.b.q1ReceiveMu.Lock()
	defer f.b.q1ReceiveMu.Unlock()
	require.Equal(t, retries, replacement.retries)
}

// A report armed for an expired transfer sends nothing for a NON transfer
// that took its key and leaves its state alone. Deleting the expired
// transfer cancels its job, but the worker may already have taken the job
// and run it only once the replacement has armed its own report.
func TestQBlock1ArmedReportSkipsAReplacingNONTransfer(t *testing.T) {
	f := newQ1ScheduleFixture(t, nil)
	f.requireNoResponse(f.send(0, true, 32))
	require.Len(t, f.cc.jobs, 1)
	var earlier qBlockTestJob
	for key, job := range f.cc.jobs {
		// The worker takes the job before the transfer is deleted.
		delete(f.cc.jobs, key)
		earlier = job
	}

	f.b.CheckExpirations(time.Now().Add(f.b.config.NonPartialTimeout() + time.Second))
	require.Empty(t, f.b.q1Receivers)
	f.requireNoResponse(f.send(0, true, 32))
	require.Len(t, f.cc.jobs, 1, "the replacement must get a report job of its own")
	replacement := f.transfer()
	f.b.q1ReceiveMu.Lock()
	replacement.updated = replacement.updated.Add(-f.b.config.NonReceiveTimeout)
	f.b.q1ReceiveMu.Unlock()
	f.cc.sent = nil

	require.NoError(t, earlier.run())
	require.Empty(t, f.cc.sent, "the earlier job must not report for the replacement")
	f.b.q1ReceiveMu.Lock()
	retries := replacement.retries
	f.b.q1ReceiveMu.Unlock()
	require.Zero(t, retries)
	require.Len(t, f.cc.jobs, 1, "the replacement must keep a report job")

	for key, job := range f.cc.jobs {
		delete(f.cc.jobs, key)
		require.NoError(t, job.run())
	}
	require.Len(t, f.cc.sent, 1, "the replacement's own job reports its missing payloads")
	require.Equal(t, []byte(replacement.token), []byte(f.cc.sent[0].Token()))
}

// The report state holds the request's context through q1ReportContext, not
// as a context.Context field, which a struct should not store.
func TestQBlock1ReportStateStoresNoContext(t *testing.T) {
	contextType := reflect.TypeFor[context.Context]()
	for _, typ := range []reflect.Type{reflect.TypeFor[q1ReceiveTransfer](), reflect.TypeFor[q1UnscheduledReport]()} {
		for field := range typ.Fields() {
			require.NotEqual(t, contextType, field.Type, "%v.%v", typ, field.Name)
		}
	}
}

var errQ1TestBodyRead = errors.New("body read failure")

// q1UnreadableBody is a request body that cannot be read.
type q1UnreadableBody struct{}

func (q1UnreadableBody) Read([]byte) (int, error)       { return 0, errQ1TestBodyRead }
func (q1UnreadableBody) Seek(int64, int) (int64, error) { return 0, nil }

// requireNoLaterReport checks that, once the scheduler has room, neither an
// expiration pass nor a report job armed earlier sends a 4.08 or arms
// another report.
func (f *q1ScheduleFixture) requireNoLaterReport() {
	f.cc.scheduleErr = nil
	f.b.CheckExpirations(time.Now())
	f.makeReportsDue()
	for key, job := range f.cc.jobs {
		delete(f.cc.jobs, key)
		require.NoError(f.t, job.run())
	}
	require.Empty(f.t, f.cc.sent, "no 4.08 may follow the error response")
	require.Empty(f.t, f.cc.jobs)
}

// requireEnded checks that the only transfer has ended: it keeps no payload,
// report or request context and only its transfer slot, which it gives back
// once it expires.
func (f *q1ScheduleFixture) requireEnded(transfersBefore int64) {
	transfer := f.transfer()
	f.b.q1ReceiveMu.Lock()
	ended := *transfer
	f.b.q1ReceiveMu.Unlock()
	require.True(f.t, ended.completed)
	require.Error(f.t, ended.endErr)
	require.Nil(f.t, ended.assembly)
	require.Nil(f.t, ended.reportContext)
	require.Nil(f.t, ended.response)
	require.False(f.t, ended.unscheduled)
	require.Zero(f.t, ended.bytes)
	require.Zero(f.t, f.b.q1ReceiveBytes)
	require.Zero(f.t, f.b.qRetainedBytes.Load())
	require.Equal(f.t, transfersBefore+1, qRetainedTransfers.Load())
	f.b.CheckExpirations(time.Now().Add(f.b.config.NonPartialTimeout() + time.Second))
	require.Empty(f.t, f.b.q1Receivers)
	require.Equal(f.t, transfersBefore, qRetainedTransfers.Load())
}

// An error response to a payload of a NON body ends the body for the client,
// so the transfer releases its payloads with it: its report, pending or
// scheduled, must not ask the client later for payloads of that body.
func TestQBlock1ErrorResponseReleasesTheTransfer(t *testing.T) {
	tests := []struct {
		name string
		code codes.Code
		// fail sends a payload of a 208-byte body after payload 0, so that
		// it is answered with code.
		fail func(f *q1ScheduleFixture) *pool.Message
	}{
		{
			name: "byte budget exhausted",
			code: codes.RequestEntityTooLarge,
			fail: func(f *q1ScheduleFixture) *pool.Message {
				f.b.qRetainedBytes.Add(qEngineMaxBytes)
				defer f.b.qRetainedBytes.Add(-qEngineMaxBytes)
				return f.send(1, true, 208)
			},
		},
		{
			name: "unreadable body",
			code: codes.BadRequest,
			fail: func(f *q1ScheduleFixture) *pool.Message {
				return f.sendBody(message.NonConfirmable, 1, true, 208, q1UnreadableBody{})
			},
		},
		{
			name: "report too large",
			code: codes.RequestEntityTooLarge,
			fail: func(f *q1ScheduleFixture) *pool.Message {
				// Payload 11 is past the first set, so it is answered with a
				// 4.08 that no datagram can carry. A later report must not
				// be sent even if it would fit.
				f.cc.maxDatagramSize = 8
				defer func() { f.cc.maxDatagramSize = 0 }()
				return f.send(11, true, 208)
			},
		},
	}
	for _, tt := range tests {
		for _, pending := range []bool{true, false} {
			name := tt.name + "/scheduled report"
			var scheduleErr error
			if pending {
				name = tt.name + "/pending report"
				scheduleErr = ErrQBlockScheduleFull
			}
			t.Run(name, func(t *testing.T) {
				transfersBefore := qRetainedTransfers.Load()
				f := newQ1ScheduleFixture(t, scheduleErr)
				f.requireNoResponse(f.send(0, true, 208))
				require.Equal(t, pending, f.transfer().unscheduled)

				require.Equal(t, tt.code, tt.fail(f).Code())
				f.requireNoLaterReport()
				require.Empty(t, f.delivered)
				f.requireEnded(transfersBefore)
			})
		}
	}
}

// After an error response ends a body, a later payload of that body, one
// still in flight or a retransmission, gets the same error again and does not
// start the body over: no transfer takes its payload and no 4.08 asks the
// client for the rest. A body with another Request-Tag is not affected and
// still takes its payloads out of order.
func TestQBlock1LatePayloadsOfAnEndedBodyAreRefused(t *testing.T) {
	transfersBefore := qRetainedTransfers.Load()
	f := newQ1ScheduleFixture(t, nil)
	f.requireNoResponse(f.send(0, true, 64))
	f.b.qRetainedBytes.Add(qEngineMaxBytes)
	require.Equal(t, codes.RequestEntityTooLarge, f.send(1, true, 64).Code())
	f.b.qRetainedBytes.Add(-qEngineMaxBytes)
	require.Empty(t, f.cc.jobs)

	for _, num := range []int64{2, 0, 3} {
		response := f.send(num, num < 3, 64)
		require.Equal(t, codes.RequestEntityTooLarge, response.Code(), "payload %v", num)
		require.Equal(t, q1PayloadToken(num), response.Token(), "payload %v", num)
	}
	require.Empty(t, f.cc.jobs, "a late payload must not arm a report")
	require.Empty(t, f.delivered)
	f.requireNoLaterReport()

	f.tag = []byte("oth")
	f.requireNoResponse(f.send(2, true, 64))
	require.Len(t, f.cc.jobs, 1, "a new body must still arm its report")
	f.requireNoResponse(f.send(0, true, 64))
	f.requireNoResponse(f.send(1, true, 64))
	require.Equal(t, codes.Changed, f.send(3, false, 64).Code())
	require.Len(t, f.delivered, 1)

	f.b.CloseQBlockTransfers()
	require.Empty(t, f.b.q1Receivers)
	require.Equal(t, transfersBefore, qRetainedTransfers.Load())
}

// A report job refers to the transfer it was armed for until the scheduler
// runs or drops it. Deleting the transfer cancels the job, so it does not
// hold a scheduler slot until it runs and finds nothing; a job the worker
// already took still refers to the transfer, which must not keep its
// payloads or request context reachable outside the receive budget.
func TestQBlock1DeletedTransferReleasesItsPayloads(t *testing.T) {
	f := newQ1ScheduleFixture(t, nil)
	f.requireNoResponse(f.send(0, true, 32))
	require.Len(t, f.cc.jobs, 1)
	transfer := f.transfer()

	f.b.CheckExpirations(time.Now().Add(f.b.config.NonPartialTimeout() + time.Second))
	require.Empty(t, f.b.q1Receivers)
	require.Empty(t, f.cc.jobs, "deleting the transfer must cancel its job")
	f.b.q1ReceiveMu.Lock()
	deleted := *transfer
	f.b.q1ReceiveMu.Unlock()
	require.Nil(t, deleted.assembly, "the deleted transfer must not keep its payloads")
	require.Nil(t, deleted.reportContext, "the deleted transfer must not keep its request context")
	require.Nil(t, deleted.continues)
	require.Zero(t, deleted.bytes)
}

// endUnanswered sends payload num of a 64-byte body while the byte
// budget is exhausted, so that it ends the body, and stops before the error
// response is set, as when another handler has not answered it yet.
func (f *q1ScheduleFixture) endUnanswered(num int64) {
	req := f.request(message.NonConfirmable, num, true, 64, nil)
	defer f.cc.ReleaseMessage(req)
	w := responsewriter.New(f.cc.AcquireMessage(req.Context()), f.cc)
	defer f.cc.ReleaseMessage(w.Message())
	f.b.qRetainedBytes.Add(qEngineMaxBytes)
	defer f.b.qRetainedBytes.Add(-qEngineMaxBytes)
	require.ErrorIs(f.t, f.b.handleQBlock1(w, req, SZX16, q1TestRemote, nil), ErrQBlockTooLarge)
}

// q1HookedBody is a request body that runs hook on its first Read, and then
// fails with err if it is set.
type q1HookedBody struct {
	*bytes.Reader
	hook func()
	err  error
}

func (b *q1HookedBody) Read(p []byte) (int, error) {
	if hook := b.hook; hook != nil {
		b.hook = nil
		hook()
	}
	if b.err != nil {
		return 0, b.err
	}
	return b.Reader.Read(p)
}

// A payload of a body that ended with an error gets that error as soon as the
// body has ended, even before the payload that ended it is answered: the
// error is published with the end of the body. This holds for a payload that
// finds the body ended when it arrives and for one that finds it ended after
// reading its own body.
func TestQBlock1EndedBodyAnswersBeforeItsErrorIsSent(t *testing.T) {
	for _, afterRead := range []bool{false, true} {
		t.Run(fmt.Sprintf("after read %v", afterRead), func(t *testing.T) {
			f := newQ1ScheduleFixture(t, nil)
			f.requireNoResponse(f.send(0, true, 64))
			var body io.ReadSeeker
			if afterRead {
				body = &q1HookedBody{Reader: bytes.NewReader(bytes.Repeat([]byte("C"), 16)), hook: func() { f.endUnanswered(1) }}
			} else {
				f.endUnanswered(1)
			}
			response := f.sendBody(message.NonConfirmable, 2, true, 64, body)
			require.Equal(t, codes.RequestEntityTooLarge.String(), response.Code().String(),
				"a payload of the ended body must get its error")
			require.Equal(t, q1PayloadToken(2), response.Token())
			size, err := response.GetOptionUint32(message.Size1)
			require.NoError(t, err)
			require.Equal(t, uint32(f.b.q1MaxBodySize()), size)
			require.Empty(t, f.cc.jobs)
			require.Empty(t, f.cc.sent)
		})
	}
}

// The report job of a body that ends is cancelled while q1ReceiveMu is held,
// together with the end of the body. Cancelled after the lock is released,
// the job under the key could by then be that of a new body with the same
// key, armed after the ended transfer expired; this test arranges that
// whenever the lock is free when the job is cancelled.
func TestQBlock1EndedBodyCancelsOnlyItsOwnReport(t *testing.T) {
	tests := []struct {
		name string
		code codes.Code
		end  func(f *q1ScheduleFixture) *pool.Message
	}{
		{"byte budget exhausted", codes.RequestEntityTooLarge, func(f *q1ScheduleFixture) *pool.Message {
			f.b.qRetainedBytes.Add(qEngineMaxBytes)
			defer f.b.qRetainedBytes.Add(-qEngineMaxBytes)
			return f.send(1, true, 64)
		}},
		{"unreadable body", codes.BadRequest, func(f *q1ScheduleFixture) *pool.Message {
			return f.sendBody(message.NonConfirmable, 1, true, 64, q1UnreadableBody{})
		}},
		{"completed body", codes.Changed, func(f *q1ScheduleFixture) *pool.Message {
			f.requireNoResponse(f.send(1, true, 64))
			f.requireNoResponse(f.send(2, true, 64))
			return f.send(3, false, 64)
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f := newQ1ScheduleFixture(t, nil)
			f.requireNoResponse(f.send(0, true, 64))
			require.Len(t, f.cc.jobs, 1)
			var cancels, unlocked int
			replace := func() {
				f.b.CheckExpirations(time.Now().Add(f.b.config.NonPartialTimeout() + time.Second))
				f.tag = nil
				f.cc.sent = nil
				f.send(0, true, 64)
			}
			f.cc.cancelHook = func(string) {
				cancels++
				if !f.b.q1ReceiveMu.TryLock() {
					return
				}
				f.b.q1ReceiveMu.Unlock()
				unlocked++
				f.cc.cancelHook = nil
				replace()
			}
			require.Equal(t, tt.code.String(), tt.end(f).Code().String())
			require.Positive(t, cancels)
			f.cc.cancelHook = nil
			if unlocked == 0 {
				replace()
			}
			require.Len(t, f.cc.jobs, 1, "the new body under the key must keep its report job")
			require.Zero(t, unlocked, "the report job was cancelled without q1ReceiveMu")
		})
	}
}

// A report scheduled while the body completes, after completion cancelled
// the job under the key, is cancelled again, so it does not hold a slot of
// the connection's scheduler until its deadline.
func TestQBlock1ReportScheduledDuringCompletionIsCancelled(t *testing.T) {
	f := newQ1ScheduleFixture(t, ErrQBlockScheduleFull)
	f.requireNoResponse(f.send(0, true, 32))
	require.True(t, f.transfer().unscheduled)
	f.cc.scheduleErr = nil
	f.cc.beforeScheduleHook = func(string) {
		f.cc.beforeScheduleHook = nil
		require.Equal(t, codes.Changed, f.send(1, false, 32).Code())
	}
	f.b.CheckExpirations(time.Now())
	require.Nil(t, f.cc.beforeScheduleHook, "the retry must schedule the report")
	require.Len(t, f.delivered, 1)
	require.Empty(t, f.cc.jobs, "the report scheduled during completion must be cancelled")
}

// expireOwed makes the bodies expire, as on the clock, and runs an
// expiration pass, checking that the pass sends nothing itself.
func (f *q1ScheduleFixture) expireOwed() time.Time {
	at := time.Now()
	f.b.q1ReceiveMu.Lock()
	for _, transfer := range f.b.q1Receivers {
		transfer.expires = at.Add(-time.Second)
	}
	f.b.q1ReceiveMu.Unlock()
	f.cc.sendHook = func() { f.t.Error("an expiration pass must not send") }
	f.b.CheckExpirations(at)
	f.cc.sendHook = nil
	require.Empty(f.t, f.cc.sent)
	return at
}

// A body whose report the scheduler refused, and whose last payload was lost,
// gets its 4.08 even when it expires before an expiration pass could arm the
// report, as with a short NonPartialTimeout and a pass that runs every few
// seconds. The pass does not send the report: it schedules it, due at once,
// on the connection's job worker, and keeps the transfer one more
// NonReceiveTimeout, so the payload the report asks for completes the body.
func TestQBlock1ExpiringBodySendsItsOwedReport(t *testing.T) {
	f := newQ1ScheduleFixture(t, ErrQBlockScheduleFull)
	f.requireNoResponse(f.send(0, true, 32))
	require.True(t, f.transfer().unscheduled)
	f.cc.scheduleErr = nil

	at := f.expireOwed()
	armed := time.Now()
	require.Len(t, f.cc.jobs, 1, "the expiring body must schedule its owed report")
	for _, job := range f.cc.jobs {
		require.False(t, job.deadline.After(time.Now()), "the owed report must be due at once")
	}
	transfer := f.transfer()
	f.b.q1ReceiveMu.Lock()
	kept := *transfer
	f.b.q1ReceiveMu.Unlock()
	require.False(t, kept.expires.Before(at.Add(f.b.config.NonReceiveTimeout)))
	require.False(t, kept.expires.After(armed.Add(f.b.config.NonReceiveTimeout)))

	for key, job := range f.cc.jobs {
		delete(f.cc.jobs, key)
		require.NoError(t, job.run())
	}
	require.Len(t, f.cc.sent, 1, "the job must ask for the lost payload")
	report := f.cc.sent[0]
	require.Equal(t, codes.RequestEntityIncomplete, report.Code())
	require.Equal(t, q1PayloadToken(0), report.Token())
	body, err := report.ReadBody()
	require.NoError(t, err)
	missing, err := DecodeMissingBlocks(nil, body)
	require.NoError(t, err)
	require.Equal(t, []uint32{1}, missing)

	require.Equal(t, codes.Changed, f.send(1, false, 32).Code())
	require.Len(t, f.delivered, 1)
}

// The transfer kept for its owed report is alive from the moment the pass
// arms the report, so a payload that arrives before the report is even sent
// completes the body rather than starting a new, empty transfer.
func TestQBlock1OwedReportKeepsTheBodyForItsPayloads(t *testing.T) {
	f := newQ1ScheduleFixture(t, ErrQBlockScheduleFull)
	f.requireNoResponse(f.send(0, true, 32))
	f.cc.scheduleErr = nil
	f.expireOwed()
	require.Equal(t, codes.Changed, f.send(1, false, 32).Code())
	require.Equal(t, [][]byte{append(bytes.Repeat([]byte("A"), 16), bytes.Repeat([]byte("B"), 16)...)}, f.delivered)
}

// An expired body whose owed report cannot be scheduled either is released,
// and a body gets its owed report armed once: after its kept time it is
// released even if its report is pending again.
func TestQBlock1OwedReportIsArmedOnce(t *testing.T) {
	transfersBefore := qRetainedTransfers.Load()
	f := newQ1ScheduleFixture(t, ErrQBlockScheduleFull)
	f.requireNoResponse(f.send(0, true, 32))
	f.expireOwed()
	require.Empty(t, f.b.q1Receivers, "a body whose owed report cannot be scheduled must be released")
	require.Equal(t, transfersBefore, qRetainedTransfers.Load())

	f.cc.scheduleErr = nil
	f.requireNoResponse(f.send(0, true, 32))
	f.cc.scheduleErr = ErrQBlockScheduleFull
	f.requireNoResponse(f.send(0, true, 32))
	require.True(t, f.transfer().unscheduled)
	f.cc.scheduleErr = nil
	at := f.expireOwed()
	require.Len(t, f.b.q1Receivers, 1)
	f.b.q1ReceiveMu.Lock()
	for _, transfer := range f.b.q1Receivers {
		transfer.unscheduled = true
	}
	f.b.q1ReceiveMu.Unlock()
	f.b.CheckExpirations(at.Add(f.b.config.NonReceiveTimeout + time.Second))
	require.Empty(t, f.b.q1Receivers, "the owed report must be armed once")
	require.Equal(t, transfersBefore, qRetainedTransfers.Load())
}

// A report that cannot be sent, for a reason other than a closed connection,
// stays pending without counting as sent, so the next expiration pass arms
// it again and a lost tail is still asked for.
func TestQBlock1FailedReportStaysPending(t *testing.T) {
	f := newQ1ScheduleFixture(t, nil)
	f.requireNoResponse(f.send(0, true, 32))
	require.Len(t, f.cc.jobs, 1)
	errSend := errors.New("send failure")
	f.cc.sendErr = errSend
	f.makeReportsDue()
	for key, job := range f.cc.jobs {
		delete(f.cc.jobs, key)
		require.ErrorIs(t, job.run(), errSend)
	}
	transfer := f.transfer()
	f.b.q1ReceiveMu.Lock()
	failed := *transfer
	f.b.q1ReceiveMu.Unlock()
	require.True(t, failed.unscheduled, "the report must stay pending")
	require.Zero(t, failed.retries, "a report that was not sent must not count")
	require.Empty(t, f.cc.jobs)

	f.cc.sendErr = nil
	f.b.CheckExpirations(time.Now())
	require.Equal(t, []uint32{1}, f.runMissingReport(0, true))
}

// A payload whose body ends, with an error from another payload, while its
// own body is read gets that error even when reading its body then fails.
func TestQBlock1EndedBodyAnswersAFailedRead(t *testing.T) {
	f := newQ1ScheduleFixture(t, nil)
	f.requireNoResponse(f.send(0, true, 64))
	body := &q1HookedBody{
		Reader: bytes.NewReader(bytes.Repeat([]byte("C"), 16)),
		hook:   func() { f.endUnanswered(1) },
		err:    errQ1TestBodyRead,
	}
	response := f.sendBody(message.NonConfirmable, 2, true, 64, body)
	require.Equal(t, codes.RequestEntityTooLarge.String(), response.Code().String(),
		"the payload must get the error that ended the body")
	require.Equal(t, q1PayloadToken(2), response.Token())
}

// A payload about to be answered with a Continue for a complete set gets the
// error of another payload that ended the body meanwhile instead, and the
// ended transfer gets no Continue state back.
func TestQBlock1EndedBodyReplacesAContinue(t *testing.T) {
	f := newQ1ScheduleFixture(t, nil)
	config := f.b.config
	config.MaxPayloads = 2
	require.NoError(t, f.b.SetConfig(config))
	f.requireNoResponse(f.send(0, true, 64))
	f.cc.beforeScheduleHook = func(string) {
		f.cc.beforeScheduleHook = nil
		f.endUnanswered(2)
	}
	response := f.send(1, true, 64)
	require.Nil(t, f.cc.beforeScheduleHook, "the hook must run while payload 1 is answered")
	require.Equal(t, codes.RequestEntityTooLarge.String(), response.Code().String(),
		"the payload must get the error that ended the body, not a Continue")
	require.Equal(t, q1PayloadToken(1), response.Token())
	transfer := f.transfer()
	f.b.q1ReceiveMu.Lock()
	continues := transfer.continues
	f.b.q1ReceiveMu.Unlock()
	require.Nil(t, continues, "the ended transfer must not get Continue state back")
}

// The response replayed to a payload of an ended body is set after
// q1ReceiveMu is released: a No-Response option that suppresses it reports
// through the error callback, which may call back into the engine.
func TestQBlock1EndedBodyReplaysWithoutTheLock(t *testing.T) {
	f := newQ1ScheduleFixture(t, nil)
	suppress4xx := uint32(8)
	f.noResponse = &suppress4xx
	f.requireNoResponse(f.send(0, true, 64))
	require.Equal(t, codes.Empty, f.sendBody(message.NonConfirmable, 1, true, 64, q1UnreadableBody{}).Code())
	f.transfer() // the body has one transfer: payload 1 ended it
	var locked []bool
	f.b.errors = func(error) {
		free := f.b.q1ReceiveMu.TryLock()
		if free {
			f.b.q1ReceiveMu.Unlock()
		}
		locked = append(locked, !free)
	}
	require.Equal(t, codes.Empty, f.send(2, true, 64).Code())
	require.NotEmpty(t, locked, "the suppressed response must be reported")
	require.NotContains(t, locked, true, "the error callback ran with q1ReceiveMu held")
}

// A report that fails to send is not counted, unless a payload moved the
// transfer on while it was being sent: that payload reset the count, which
// must then stay as the payload set it rather than go negative and lift the
// NonMaxRetransmit bound.
func TestQBlock1FailedReportKeepsACountResetMeanwhile(t *testing.T) {
	f := newQ1ScheduleFixture(t, nil)
	f.requireNoResponse(f.send(0, true, 64))
	f.requireNoResponse(f.send(3, false, 64))
	require.Len(t, f.cc.jobs, 1)
	errSend := errors.New("send failure")
	f.cc.sendErr = errSend
	f.cc.sendHook = func() {
		f.cc.sendHook = nil
		// The lost payload 1, the first one missing, arrives while the
		// report asking for it is being sent.
		f.requireNoResponse(f.send(1, true, 64))
	}
	f.makeReportsDue()
	for key, job := range f.cc.jobs {
		delete(f.cc.jobs, key)
		require.ErrorIs(t, job.run(), errSend)
	}
	require.Nil(t, f.cc.sendHook, "payload 1 must arrive during the send")
	transfer := f.transfer()
	f.b.q1ReceiveMu.Lock()
	failed := *transfer
	f.b.q1ReceiveMu.Unlock()
	require.Zero(t, failed.retries, "the count payload 1 reset must stay")
	require.True(t, failed.unscheduled)
}

// A payload that arrives while a report fails to send, but does not fill the
// first missing payload, does not reset the count, so the failed report is
// still not counted.
func TestQBlock1FailedReportIsNotCountedAfterAnotherPayload(t *testing.T) {
	f := newQ1ScheduleFixture(t, nil)
	f.requireNoResponse(f.send(0, true, 64))
	f.requireNoResponse(f.send(3, false, 64))
	require.Len(t, f.cc.jobs, 1)
	errSend := errors.New("send failure")
	f.cc.sendErr = errSend
	f.cc.sendHook = func() {
		f.cc.sendHook = nil
		// Payload 2 arrives while the report is being sent; payload 1, the
		// first one missing, is still missing.
		f.requireNoResponse(f.send(2, true, 64))
	}
	f.makeReportsDue()
	for key, job := range f.cc.jobs {
		delete(f.cc.jobs, key)
		require.ErrorIs(t, job.run(), errSend)
	}
	require.Nil(t, f.cc.sendHook, "payload 2 must arrive during the send")
	transfer := f.transfer()
	f.b.q1ReceiveMu.Lock()
	failed := *transfer
	f.b.q1ReceiveMu.Unlock()
	require.Zero(t, failed.retries, "the failed report must not be counted")
	require.True(t, failed.unscheduled)
}

// The request that stores the final payload of a body claims its completion
// in the same critical section, so a copy of that payload which arrives
// before the body is delivered, and whose byte reservation fails, finds the
// body completed instead of ending it, and the request still delivers the
// body.
func TestQBlock1FinalPayloadClaimsItsCompletion(t *testing.T) {
	f := newQ1ScheduleFixture(t, nil)
	f.requireNoResponse(f.send(0, true, 32))
	final := f.request(message.NonConfirmable, 1, false, 32, nil)
	defer f.cc.ReleaseMessage(final)
	p, err := parseQBlock1(final)
	require.NoError(t, err)
	key := qTransferKey(final, q1TestRemote, p.tag, false)
	payload, err := readQBody(final)
	require.NoError(t, err)

	// The final request stores its payload, as handleQBlock1 does.
	f.b.q1ReceiveMu.Lock()
	transfer := f.b.q1Receivers[key]
	f.b.q1ReceiveMu.Unlock()
	require.NotNil(t, transfer)
	f.b.q1ReceiveMu.Lock()
	complete, _, err := f.b.storeQ1PayloadLocked(final, key, transfer, transfer.assembly, p, payload)
	f.b.q1ReceiveMu.Unlock()
	require.NoError(t, err)
	require.True(t, complete)

	// A copy of the final payload arrives before the body is delivered, while
	// the byte budget is exhausted.
	f.b.qRetainedBytes.Add(qEngineMaxBytes)
	copyResponse := f.send(1, false, 32)
	f.b.qRetainedBytes.Add(-qEngineMaxBytes)
	require.NotEqual(t, codes.RequestEntityTooLarge.String(), copyResponse.Code().String(),
		"a copy of the final payload must not end the completed body")

	// The final request then delivers the body.
	w := responsewriter.New(f.cc.AcquireMessage(final.Context()), f.cc)
	defer f.cc.ReleaseMessage(w.Message())
	require.NoError(t, f.b.completeQ1(w, final, key, transfer, SZX16, q1TestRemote,
		func(w *responsewriter.ResponseWriter[*qTestTransport], r *pool.Message) {
			body, err := r.ReadBody()
			require.NoError(t, err)
			f.delivered = append(f.delivered, body)
			require.NoError(t, w.SetResponse(codes.Changed, message.TextPlain, nil))
		}))
	require.Len(t, f.delivered, 1, "the final request must deliver the body")
	require.Equal(t, codes.Changed, w.Message().Code())
}

// An attempt to schedule an owed report that fails does not release the
// transfer once a later attempt, which scheduled the report, has started.
func TestQBlock1FailedOwedReportKeepsALaterAttempt(t *testing.T) {
	f := newQ1ScheduleFixture(t, ErrQBlockScheduleFull)
	f.requireNoResponse(f.send(0, true, 32))
	transfer := f.transfer()
	var key string
	f.b.q1ReceiveMu.Lock()
	for k := range f.b.q1Receivers {
		key = k
	}
	f.b.q1ReceiveMu.Unlock()
	f.cc.beforeScheduleHook = func(string) {
		f.cc.beforeScheduleHook = nil
		// An overlapping pass schedules the report while the first attempt
		// is about to be refused.
		f.cc.scheduleErr = nil
		require.NoError(t, f.b.scheduleQ1Missing(key, transfer))
		f.cc.scheduleErr = ErrQBlockScheduleFull
	}
	f.expireOwed()
	require.Nil(t, f.cc.beforeScheduleHook, "the owed report must be scheduled")
	require.Len(t, f.b.q1Receivers, 1, "a later attempt scheduled the report, so the body must stay")
	require.Len(t, f.cc.jobs, 1)
}

// A report scheduled for a deadline that is not before its body expires stays
// pending, so the expiration pass still arms it as the report the body owes
// instead of releasing the body without a 4.08.
func TestQBlock1ReportDueAfterExpiryStaysOwed(t *testing.T) {
	f := newQ1ScheduleFixture(t, ErrQBlockScheduleFull)
	config := f.b.config
	config.NonTimeout = 100 * time.Millisecond
	config.MaxLatency = 100 * time.Millisecond
	config.NonMaxRetransmit = 1
	config.NonReceiveTimeout = 1200 * time.Millisecond
	require.NoError(t, f.b.SetConfig(config))
	require.Less(t, f.b.config.NonPartialTimeout(), f.b.config.NonReceiveTimeout)
	f.requireNoResponse(f.send(0, true, 32))

	f.cc.scheduleErr = nil
	f.b.CheckExpirations(time.Now())
	require.Len(t, f.cc.jobs, 1)
	require.True(t, f.transfer().unscheduled, "a report due after its body expires must stay pending")

	f.expireOwed()
	require.Len(t, f.b.q1Receivers, 1, "the body must be kept for its owed report")
	require.Equal(t, []uint32{1}, f.runMissingReport(0, true))
}

// q1ShortLifetime configures bodies that expire, after 450 ms, before their
// first report is due, after 1.2 s.
func (f *q1ScheduleFixture) q1ShortLifetime() {
	config := f.b.config
	config.NonTimeout = 100 * time.Millisecond
	config.MaxLatency = 100 * time.Millisecond
	config.NonMaxRetransmit = 1
	config.NonReceiveTimeout = 1200 * time.Millisecond
	require.NoError(f.t, f.b.SetConfig(config))
	require.Less(f.t, f.b.config.NonPartialTimeout(), f.b.config.NonReceiveTimeout)
}

// An expiration pass schedules the reports that expired bodies owe before it
// retries the live ones, so an owed report, which has no later chance, gets a
// free slot rather than a live report that can wait for the next pass.
func TestQBlock1OwedReportsTakeFreeSlotsFirst(t *testing.T) {
	f := newQ1ScheduleFixture(t, ErrQBlockScheduleFull)
	f.requireNoResponse(f.send(0, true, 32))
	f.tag = []byte("live")
	f.requireNoResponse(f.send(0, true, 32))
	f.b.q1ReceiveMu.Lock()
	var owed *q1ReceiveTransfer
	pending := 0
	for _, transfer := range f.b.q1Receivers {
		if transfer.unscheduled {
			pending++
		}
		if owed == nil {
			owed = transfer
			transfer.expires = time.Now().Add(-time.Second)
		}
	}
	f.b.q1ReceiveMu.Unlock()
	require.Equal(t, 2, pending)

	f.cc.scheduleErr = nil
	f.cc.scheduleCap = 1
	f.b.CheckExpirations(time.Now())
	f.b.q1ReceiveMu.Lock()
	count := len(f.b.q1Receivers)
	armed := owed.owedArmed
	kept := false
	for _, transfer := range f.b.q1Receivers {
		kept = kept || transfer == owed
	}
	f.b.q1ReceiveMu.Unlock()
	require.True(t, armed)
	require.True(t, kept, "the owed report must get the free slot")
	require.Equal(t, 2, count, "the live body stays, its report pending")
	require.Len(t, f.cc.jobs, 1)
}

// runExpiredOwingJob schedules the report of a body that expires before the
// report is due (q1ShortLifetime), leaving it pending, and runs the job after
// the body expired, as the connection's worker would before the next
// expiration pass.
func (f *q1ScheduleFixture) runExpiredOwingJob() {
	f.q1ShortLifetime()
	f.requireNoResponse(f.send(0, true, 32))
	f.cc.scheduleErr = nil
	f.b.CheckExpirations(time.Now())
	require.Len(f.t, f.cc.jobs, 1)
	require.True(f.t, f.transfer().unscheduled)
	f.b.q1ReceiveMu.Lock()
	for _, transfer := range f.b.q1Receivers {
		transfer.expires = time.Now().Add(-time.Second)
		transfer.updated = transfer.updated.Add(-f.b.config.NonReceiveTimeout)
	}
	f.b.q1ReceiveMu.Unlock()
	for key, job := range f.cc.jobs {
		delete(f.cc.jobs, key)
		require.NoError(f.t, job.run())
	}
	require.Empty(f.t, f.cc.sent)
}

// A report job that finds its body expired while the body still owes its
// report arms that report itself, as an expiration pass would, so the 4.08
// goes out without waiting for the next pass.
func TestQBlock1JobArmsAnOwedReport(t *testing.T) {
	f := newQ1ScheduleFixture(t, ErrQBlockScheduleFull)
	f.runExpiredOwingJob()
	require.Len(t, f.b.q1Receivers, 1, "the job must keep the body that owes its report")
	require.Len(t, f.cc.jobs, 1, "the job must schedule the owed report")
	require.Equal(t, []uint32{1}, f.runMissingReport(0, true))
}

// A report job that finds its body expired arms the report the body owes
// even when a later payload moved the report's deadline past the job's run:
// the body is not kept again, so waiting for that deadline would leave the
// report to the next expiration pass.
func TestQBlock1JobArmsAnOwedReportBeforeItsDeadline(t *testing.T) {
	f := newQ1ScheduleFixture(t, ErrQBlockScheduleFull)
	f.q1ShortLifetime()
	f.requireNoResponse(f.send(0, true, 32))
	f.cc.scheduleErr = nil
	f.b.CheckExpirations(time.Now())
	require.Len(t, f.cc.jobs, 1)
	require.True(t, f.transfer().unscheduled)
	var deadline time.Time
	f.b.q1ReceiveMu.Lock()
	for _, transfer := range f.b.q1Receivers {
		// The body expired; its last payload keeps the deadline ahead.
		transfer.expires = time.Now().Add(-time.Second)
		deadline = f.b.q1ReportDeadlineLocked(transfer)
	}
	f.b.q1ReceiveMu.Unlock()
	require.True(t, time.Now().Before(deadline), "the report must not be due yet")
	for key, job := range f.cc.jobs {
		delete(f.cc.jobs, key)
		require.NoError(t, job.run())
	}
	require.Empty(t, f.cc.sent)
	transfer := f.transfer()
	f.b.q1ReceiveMu.Lock()
	owedArmed, reportDue := transfer.owedArmed, transfer.reportDue
	f.b.q1ReceiveMu.Unlock()
	require.True(t, owedArmed, "the job must arm the owed report")
	require.True(t, reportDue, "the owed report must be due at once")
	require.Equal(t, []uint32{1}, f.runMissingReport(0, true))
}

// The job keeps the body that owes its report before it schedules the
// report, so a payload of the body that arrives right after the job, such as
// the payload the report asks for, completes the body rather than starting
// a new, empty transfer.
func TestQBlock1JobKeepsAnOwingBodyForItsPayloads(t *testing.T) {
	f := newQ1ScheduleFixture(t, ErrQBlockScheduleFull)
	f.runExpiredOwingJob()
	require.Equal(t, codes.Changed, f.send(1, false, 32).Code())
	require.Equal(t, [][]byte{append(bytes.Repeat([]byte("A"), 16), bytes.Repeat([]byte("B"), 16)...)}, f.delivered)
}

// A report job that runs, and fails to send, before the attempt that
// scheduled it records its result leaves the report pending: that result,
// a success, must not clear the pending state.
func TestQBlock1FailedReportOutlivesItsSchedulingResult(t *testing.T) {
	f := newQ1ScheduleFixture(t, nil)
	f.requireNoResponse(f.send(0, true, 32))
	transfer := f.transfer()
	var key string
	f.b.q1ReceiveMu.Lock()
	for k := range f.b.q1Receivers {
		key = k
	}
	transfer.updated = transfer.updated.Add(-f.b.config.NonReceiveTimeout)
	f.b.q1ReceiveMu.Unlock()
	errSend := errors.New("send failure")
	f.cc.sendErr = errSend
	f.cc.scheduleHook = func(jobKey string) {
		f.cc.scheduleHook = nil
		job := f.cc.jobs[jobKey]
		delete(f.cc.jobs, jobKey)
		require.ErrorIs(t, job.run(), errSend)
	}
	require.NoError(t, f.b.scheduleQ1Missing(key, transfer))
	require.Nil(t, f.cc.scheduleHook, "the job must run before the result is recorded")
	f.b.q1ReceiveMu.Lock()
	pending := transfer.unscheduled
	f.b.q1ReceiveMu.Unlock()
	require.True(t, pending, "the failed report must stay pending")
}

// expireNow makes every transfer expired, without an expiration pass.
func (f *q1ScheduleFixture) expireNow() {
	f.b.q1ReceiveMu.Lock()
	for _, transfer := range f.b.q1Receivers {
		transfer.expires = time.Now().Add(-time.Second)
	}
	f.b.q1ReceiveMu.Unlock()
}

// A payload of a body that expired while it still owes its report, and
// arrives before an expiration pass or the report job keeps the body for
// that report, joins the stored payloads as it would after them.
func TestQBlock1PayloadKeepsAnExpiredOwingBody(t *testing.T) {
	f := newQ1ScheduleFixture(t, ErrQBlockScheduleFull)
	f.requireNoResponse(f.send(0, true, 32))
	require.True(t, f.transfer().unscheduled)
	f.cc.scheduleErr = nil
	f.expireNow()
	require.Equal(t, codes.Changed, f.send(1, false, 32).Code())
	require.Equal(t, [][]byte{append(bytes.Repeat([]byte("A"), 16), bytes.Repeat([]byte("B"), 16)...)}, f.delivered)
}

// A payload keeps an expired body that owes its report only once, and only
// when it belongs to that body: a payload of another body replaces it.
func TestQBlock1PayloadKeepsAnExpiredOwingBodyOnce(t *testing.T) {
	f := newQ1ScheduleFixture(t, ErrQBlockScheduleFull)
	f.requireNoResponse(f.send(0, true, 48))
	f.expireNow()
	f.requireNoResponse(f.send(1, true, 48))
	transfer := f.transfer()
	f.b.q1ReceiveMu.Lock()
	armed, pending := transfer.owedArmed, transfer.unscheduled
	f.b.q1ReceiveMu.Unlock()
	require.True(t, armed)
	require.True(t, pending)
	f.expireNow()
	f.requireNoResponse(f.send(2, false, 48))
	require.NotSame(t, transfer, f.transfer(), "the body must be kept once")

	f.expireNow()
	f.requireNoResponse(f.send(0, true, 64))
	require.EqualValues(t, 64, f.transfer().bodySize, "a payload of another body must replace it")
}

// A copy of a stored payload, such as a final payload resent with a new
// message ID, retains no bytes, so it does not end the body while the budget
// is exhausted, and the payload still missing completes the body.
func TestQBlock1StoredPayloadCopyNeedsNoBudget(t *testing.T) {
	f := newQ1ScheduleFixture(t, nil)
	f.requireNoResponse(f.send(0, true, 48))
	f.requireNoResponse(f.send(2, false, 48))
	free := qEngineMaxBytes - f.b.qRetainedBytes.Load()
	f.b.qRetainedBytes.Add(free)
	response := f.send(2, false, 48)
	f.b.qRetainedBytes.Add(-free)
	f.requireNoResponse(response)
	require.Equal(t, codes.Changed, f.send(1, true, 48).Code())
	require.Len(t, f.delivered, 1)
}

// A report job whose report cannot be armed again because the scheduler is
// full leaves the report pending, as a payload does, and does not report the
// full scheduler as its error: early, and after it sent its report.
func TestQBlock1JobRearmIgnoresAFullScheduler(t *testing.T) {
	for _, due := range []bool{false, true} {
		t.Run(fmt.Sprintf("due=%v", due), func(t *testing.T) {
			f := newQ1ScheduleFixture(t, nil)
			f.requireNoResponse(f.send(0, true, 32))
			require.Len(t, f.cc.jobs, 1)
			transfer := f.transfer()
			if due {
				f.b.q1ReceiveMu.Lock()
				transfer.updated = transfer.updated.Add(-f.b.config.NonReceiveTimeout)
				f.b.q1ReceiveMu.Unlock()
			}
			f.cc.scheduleErr = ErrQBlockScheduleFull
			for key, job := range f.cc.jobs {
				delete(f.cc.jobs, key)
				require.NoError(t, job.run())
			}
			if due {
				require.Len(t, f.cc.sent, 1)
			}
			f.b.q1ReceiveMu.Lock()
			pending := transfer.unscheduled
			f.b.q1ReceiveMu.Unlock()
			require.True(t, pending, "the report must stay pending")
		})
	}
}

// A report that times out waiting to be written, as with the DTLS server's
// write timeout, was not sent on a connection that stays open: it stays
// pending without counting as sent, as another failed send does.
func TestQBlock1ReportWriteTimeoutStaysPending(t *testing.T) {
	f := newQ1ScheduleFixture(t, nil)
	f.requireNoResponse(f.send(0, true, 32))
	transfer := f.transfer()
	f.b.q1ReceiveMu.Lock()
	transfer.updated = transfer.updated.Add(-f.b.config.NonReceiveTimeout)
	f.b.q1ReceiveMu.Unlock()
	f.cc.sendErr = fmt.Errorf("cannot write to connection: %w", writecontext.ErrWriteTimeout)
	for key, job := range f.cc.jobs {
		delete(f.cc.jobs, key)
		require.ErrorIs(t, job.run(), writecontext.ErrWriteTimeout)
	}
	f.b.q1ReceiveMu.Lock()
	failed := *transfer
	f.b.q1ReceiveMu.Unlock()
	require.True(t, failed.unscheduled, "the report must stay pending")
	require.Zero(t, failed.retries, "a report that was not sent must not count")

	f.cc.sendErr = nil
	f.b.CheckExpirations(time.Now())
	require.Equal(t, []uint32{1}, f.runMissingReport(0, true))
}

// makeReportsDue moves the progress time of every transfer back by
// NonReceiveTimeout, so its first report is due.
func (f *q1ScheduleFixture) makeReportsDue() {
	f.b.q1ReceiveMu.Lock()
	for _, transfer := range f.b.q1Receivers {
		transfer.updated = transfer.updated.Add(-f.b.config.NonReceiveTimeout)
	}
	f.b.q1ReceiveMu.Unlock()
}

// requireReportNotDueBefore checks that the only scheduled job is not due
// before at.
func (f *q1ScheduleFixture) requireReportNotDueBefore(at time.Time) {
	require.Len(f.t, f.cc.jobs, 1)
	for _, job := range f.cc.jobs {
		require.False(f.t, job.deadline.Before(at), "the report must follow NonReceiveTimeout after the payload")
	}
}

// A payload that keeps an expired body owing its report is progress: the
// report it leads to is due NonReceiveTimeout after it (RFC 9177 section
// 4.4), not at once, also when the scheduler refuses that report first.
func TestQBlock1PayloadKeepingAnOwingBodyDelaysItsReport(t *testing.T) {
	f := newQ1ScheduleFixture(t, ErrQBlockScheduleFull)
	f.requireNoResponse(f.send(0, true, 48))
	f.expireNow()
	stored := time.Now()
	f.requireNoResponse(f.send(1, true, 48))
	f.cc.scheduleErr = nil
	// A copy of payload 1 arms the report the scheduler refused.
	f.requireNoResponse(f.send(1, true, 48))
	f.requireReportNotDueBefore(stored.Add(f.b.config.NonReceiveTimeout))
}

// A payload stored after an expiration pass made the owed report due at once
// moves the report NonReceiveTimeout after it: the job armed earlier sends
// nothing yet and arms the report for then.
func TestQBlock1PayloadAfterAnOwedReportDelaysIt(t *testing.T) {
	f := newQ1ScheduleFixture(t, ErrQBlockScheduleFull)
	f.requireNoResponse(f.send(0, true, 48))
	f.cc.scheduleErr = nil
	f.expireOwed()
	require.Len(t, f.cc.jobs, 1)
	stored := time.Now()
	f.requireNoResponse(f.send(1, true, 48))
	for key, job := range f.cc.jobs {
		delete(f.cc.jobs, key)
		require.NoError(t, job.run())
	}
	require.Empty(t, f.cc.sent, "the report must not be sent at once")
	f.requireReportNotDueBefore(stored.Add(f.b.config.NonReceiveTimeout))
}

// A transfer kept for its owed report is kept only for a payload of the same
// message type: a CON payload replaces an expired NON body owing its report.
func TestQBlock1ExpiredOwingBodyIsReplacedByAnotherType(t *testing.T) {
	f := newQ1ScheduleFixture(t, ErrQBlockScheduleFull)
	f.requireNoResponse(f.send(0, true, 48))
	f.expireNow()
	f.cc.scheduleErr = nil
	f.sendType(message.Confirmable, 1, true, 48)
	require.Equal(t, message.Confirmable, f.transfer().mode)
}

// OSCORE does not protect the message type, so a payload of the other type gets
// no error, which the client would take for the final response, whether its body
// is still received or was delivered.
func TestQBlock1PayloadOfTheOtherTypeIsNotRefused(t *testing.T) {
	for _, types := range [][2]message.Type{
		{message.NonConfirmable, message.Confirmable},
		{message.Confirmable, message.NonConfirmable},
	} {
		typ, other := types[0], types[1]
		t.Run(typ.String()+"/receiving", func(t *testing.T) {
			f := newQ1ScheduleFixture(t, nil)
			f.requireNoResponse(f.sendType(typ, 0, true, 48))
			f.requireNoResponse(f.sendType(other, 1, true, 48))
			require.Equal(t, typ, f.transfer().mode)
			require.Equal(t, codes.Changed, f.sendType(other, 2, false, 48).Code())
			require.Equal(t, codes.Changed, f.sendType(typ, 2, false, 48).Code())
			require.Len(t, f.delivered, 1)
		})
		t.Run(typ.String()+"/delivered", func(t *testing.T) {
			f := newQ1ScheduleFixture(t, nil)
			require.Equal(t, codes.Changed, f.sendType(typ, 0, false, 16).Code())
			require.Equal(t, codes.Changed, f.sendType(other, 0, false, 16).Code())
			require.Len(t, f.delivered, 1)
		})
	}
	// An ended body still answers with the error that ended it.
	t.Run("ended", func(t *testing.T) {
		f := newQ1ScheduleFixture(t, ErrQBlockTooLarge)
		require.Equal(t, codes.RequestEntityTooLarge, f.send(0, true, 32).Code())
		require.Equal(t, codes.RequestEntityTooLarge, f.sendType(message.Confirmable, 1, false, 32).Code())
		require.Empty(t, f.delivered)
	})
}

// A copy of a stored payload that keeps an expired body owing its report
// does not make that report due at once either: it stays due
// NonReceiveTimeout after the last payload stored.
func TestQBlock1CopyKeepingAnOwingBodyDelaysItsReport(t *testing.T) {
	f := newQ1ScheduleFixture(t, ErrQBlockScheduleFull)
	stored := time.Now()
	f.requireNoResponse(f.send(0, true, 48))
	f.expireNow()
	f.cc.scheduleErr = nil
	f.requireNoResponse(f.send(0, true, 48))
	f.requireReportNotDueBefore(stored.Add(f.b.config.NonReceiveTimeout))
}

// A payload that keeps an expired body owing its report times the report
// from its arrival before its own body is read: an expiration pass during
// the read, which finds the body alive with its report pending, arms the
// report NonReceiveTimeout after the payload, not for the earlier progress
// time, already past.
func TestQBlock1PayloadKeepingAnOwingBodyTimesItsReportBeforeItsRead(t *testing.T) {
	f := newQ1ScheduleFixture(t, ErrQBlockScheduleFull)
	f.requireNoResponse(f.send(0, true, 48))
	f.makeReportsDue()
	f.expireNow()
	f.cc.scheduleErr = nil
	arrived := time.Now()
	passed := false
	body := &q1HookedBody{Reader: bytes.NewReader(bytes.Repeat([]byte("B"), 16)), hook: func() {
		passed = true
		f.b.CheckExpirations(time.Now())
	}}
	f.requireNoResponse(f.sendBody(message.NonConfirmable, 1, true, 48, body))
	require.True(t, passed)
	f.requireReportNotDueBefore(arrived.Add(f.b.config.NonReceiveTimeout))
}

// When NonPartialTimeout is shorter than the report's delay, a payload that
// keeps an expired body owing its report, here a copy of a stored payload
// that makes no progress, still uses up the one time the body is kept, and
// makes the report due at once, so it is sent before the body expires again.
// A second copy after that expiration does not keep the body again: it
// starts a new one.
func TestQBlock1PayloadKeepingABodyOnAShortLifetimeMakesItsReportDue(t *testing.T) {
	f := newQ1ScheduleFixture(t, ErrQBlockScheduleFull)
	f.q1ShortLifetime()
	f.requireNoResponse(f.send(0, true, 48))
	f.expireNow()
	f.cc.scheduleErr = nil
	f.requireNoResponse(f.send(0, true, 48))
	transfer := f.transfer()
	f.b.q1ReceiveMu.Lock()
	armed, due, expires := transfer.owedArmed, transfer.reportDue, transfer.expires
	f.b.q1ReceiveMu.Unlock()
	require.True(t, armed, "the copy must use up the one time the body is kept")
	require.True(t, due, "the report must be due before the body expires")
	require.Len(t, f.cc.jobs, 1)
	for key, job := range f.cc.jobs {
		require.True(t, job.deadline.Before(expires), "the report must be due before the body expires")
		delete(f.cc.jobs, key)
		require.NoError(t, job.run())
	}
	require.Len(t, f.cc.sent, 1, "the report must be sent before the body expires")
	body, err := f.cc.sent[0].ReadBody()
	require.NoError(t, err)
	missing, err := DecodeMissingBlocks(nil, body)
	require.NoError(t, err)
	require.Equal(t, []uint32{1, 2}, missing)
	f.cc.sent = nil

	f.expireNow()
	f.requireNoResponse(f.send(0, true, 48))
	require.NotSame(t, transfer, f.transfer(), "a second copy must not keep the expired body again")
}

// An owed report whose send fails stays due at once, so an expiration pass
// while the body is still kept for it arms a retry that is due before the
// body expires, without keeping the body any longer.
func TestQBlock1FailedOwedReportIsRetriedWhileKept(t *testing.T) {
	f := newQ1ScheduleFixture(t, ErrQBlockScheduleFull)
	f.requireNoResponse(f.send(0, true, 32))
	f.cc.scheduleErr = nil
	f.expireOwed()
	errSend := errors.New("send failure")
	f.cc.sendErr = errSend
	for key, job := range f.cc.jobs {
		delete(f.cc.jobs, key)
		require.ErrorIs(t, job.run(), errSend)
	}
	f.cc.sendErr = nil
	transfer := f.transfer()
	f.b.q1ReceiveMu.Lock()
	expires := transfer.expires
	f.b.q1ReceiveMu.Unlock()

	f.b.CheckExpirations(time.Now())
	require.Len(t, f.cc.jobs, 1)
	for _, job := range f.cc.jobs {
		require.True(t, job.deadline.Before(expires), "the retry must be due before the body expires")
	}
	f.b.q1ReceiveMu.Lock()
	kept := transfer.expires
	f.b.q1ReceiveMu.Unlock()
	require.Equal(t, expires, kept, "the retry must not keep the body longer")
	for key, job := range f.cc.jobs {
		delete(f.cc.jobs, key)
		require.NoError(t, job.run())
	}
	require.Len(t, f.cc.sent, 1)
}

// A body ended with an error keeps only that error, so its marker counts
// against the receive-cache limit, as a completed body does, but only for
// q1EndedWindow rather than the body's NonPartialTimeout. The window covers
// the client's first retransmission, NonReceiveTimeout + 1 s after its last
// payload, also with a NonPartialTimeout shorter than that: with a limit of
// one, a corrected upload with another Request-Tag is refused while a late
// payload of the ended body still gets the error, and accepted once the
// window has passed.
func TestQBlock1EndedBodyKeepsItsErrorForTheRetransmissionWindow(t *testing.T) {
	for _, short := range []bool{false, true} {
		t.Run(fmt.Sprintf("shortLifetime=%v", short), func(t *testing.T) {
			f := newQ1ScheduleFixture(t, nil)
			if short {
				f.q1ShortLifetime()
			}
			f.b.SetReceivingMessagesCacheMaxEntries(1)
			f.tag = []byte("rej")
			f.b.qRetainedBytes.Add(qEngineMaxBytes)
			sent := time.Now()
			response := f.send(0, true, 48)
			ended := time.Now()
			f.b.qRetainedBytes.Add(-qEngineMaxBytes)
			require.Equal(t, codes.RequestEntityTooLarge, response.Code())
			transfer := f.transfer()
			f.b.q1ReceiveMu.Lock()
			expires := transfer.expires
			f.b.q1ReceiveMu.Unlock()
			retransmission := sent.Add(f.b.config.NonReceiveTimeout + time.Second)
			require.True(t, expires.After(retransmission), "the marker must cover the client's first retransmission")
			require.False(t, expires.After(ended.Add(f.b.q1EndedWindow())), "the marker must not be kept longer")

			f.tag = []byte("fix")
			require.Equal(t, codes.ServiceUnavailable, f.send(0, true, 48).Code(), "the ended marker must count")
			f.cc.sent = nil
			f.tag = []byte("rej")
			f.b.CheckExpirations(retransmission)
			require.Equal(t, codes.RequestEntityTooLarge, f.send(1, true, 48).Code())

			f.b.CheckExpirations(expires)
			require.Empty(t, f.b.q1Receivers, "the ended marker must expire after its window")
			f.tag = []byte("fix")
			f.requireNoResponse(f.send(0, true, 48))
		})
	}
}

// The window an ended body keeps its error for does not wrap around with the
// largest NonReceiveTimeout Resolve accepts, which with NonMaxRetransmit 0
// cannot be doubled, and it is bounded: the marker holds a transfer slot, so
// with a NonReceiveTimeout larger than the body's lifetime it is kept no
// longer than NonPartialTimeout, or than the default client's window when
// that is longer. A later payload of the body gets the error while the
// marker is kept and starts a new body after it expired.
func TestQBlock1EndedWindowIsBounded(t *testing.T) {
	for _, tc := range []struct {
		name              string
		nonMaxRetransmit  int
		nonReceiveTimeout time.Duration
	}{
		{name: "largest timeout", nonMaxRetransmit: 0, nonReceiveTimeout: 1 << 62},
		{name: "timeout past the lifetime", nonMaxRetransmit: 4, nonReceiveTimeout: 200 * time.Second},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newQ1ScheduleFixture(t, nil)
			config := f.b.config
			config.NonMaxRetransmit = tc.nonMaxRetransmit
			config.NonReceiveTimeout = tc.nonReceiveTimeout
			require.NoError(t, f.b.SetConfig(config))
			window := f.b.q1EndedWindow()
			require.Equal(t, max(f.b.config.NonPartialTimeout(), 2*DefaultConfig().NonReceiveTimeout), window)
			require.Less(t, window/2, f.b.config.NonReceiveTimeout, "the bound must apply")

			start := time.Now()
			f.b.qRetainedBytes.Add(qEngineMaxBytes)
			response := f.send(0, true, 48)
			f.b.qRetainedBytes.Add(-qEngineMaxBytes)
			require.Equal(t, codes.RequestEntityTooLarge, response.Code())
			f.b.CheckExpirations(start.Add(window - time.Second))
			require.Len(t, f.b.q1Receivers, 1, "the ended marker must not expire at once")
			require.Equal(t, codes.RequestEntityTooLarge, f.send(1, true, 48).Code())

			f.b.CheckExpirations(time.Now().Add(window + time.Second))
			require.Empty(t, f.b.q1Receivers, "the ended marker must release its slot after the bound")
			f.requireNoResponse(f.send(0, true, 48))
		})
	}
}

// With a NonPartialTimeout shorter than the report's delay, a payload that
// fills only part of the gap after a pass armed the owed report, due at once,
// leaves it due at once: the payload's lifetime ends before the normal delay,
// so the job armed earlier still asks for the rest before the body expires.
func TestQBlock1PartialPayloadKeepsAnOwedReportDueOnAShortLifetime(t *testing.T) {
	f := newQ1ScheduleFixture(t, ErrQBlockScheduleFull)
	f.q1ShortLifetime()
	f.requireNoResponse(f.send(0, true, 48))
	f.cc.scheduleErr = nil
	f.expireOwed()
	require.Len(t, f.cc.jobs, 1)
	f.requireNoResponse(f.send(1, true, 48))
	for key, job := range f.cc.jobs {
		delete(f.cc.jobs, key)
		require.NoError(t, job.run())
	}
	require.Len(t, f.cc.sent, 1, "the armed report must be sent before the body expires")
	body, err := f.cc.sent[0].ReadBody()
	require.NoError(t, err)
	missing, err := DecodeMissingBlocks(nil, body)
	require.NoError(t, err)
	require.Equal(t, []uint32{2}, missing)
}

// failOwedReportWhileFilling arms the owed report of a 48-byte body that
// lacks payloads 1 and 2, and fails its send while payload 1, the first one
// missing, arrives. It returns whether the report is left due at once.
func (f *q1ScheduleFixture) failOwedReportWhileFilling() bool {
	f.requireNoResponse(f.send(0, true, 48))
	f.cc.scheduleErr = nil
	f.expireOwed()
	require.Len(f.t, f.cc.jobs, 1)
	errSend := errors.New("send failure")
	f.cc.sendErr = errSend
	f.cc.sendHook = func() {
		f.cc.sendHook = nil
		f.requireNoResponse(f.send(1, true, 48))
	}
	for key, job := range f.cc.jobs {
		delete(f.cc.jobs, key)
		require.ErrorIs(f.t, job.run(), errSend)
	}
	require.Nil(f.t, f.cc.sendHook, "payload 1 must arrive during the send")
	f.cc.sendErr = nil
	transfer := f.transfer()
	f.b.q1ReceiveMu.Lock()
	due, pending := transfer.reportDue, transfer.unscheduled
	f.b.q1ReceiveMu.Unlock()
	require.True(f.t, pending)
	return due
}

// With a NonPartialTimeout shorter than the report's delay, an owed report
// whose send fails while a payload fills part of the gap stays due at once:
// the payload's lifetime ends before the normal delay, so the retry an
// expiration pass arms still asks for the rest before the body expires,
// without keeping the body any longer.
func TestQBlock1FailedOwedReportStaysDueOnAShortLifetime(t *testing.T) {
	f := newQ1ScheduleFixture(t, ErrQBlockScheduleFull)
	f.q1ShortLifetime()
	require.True(t, f.failOwedReportWhileFilling(), "the retry must stay due before the body expires")
	transfer := f.transfer()
	f.b.q1ReceiveMu.Lock()
	expires := transfer.expires
	f.b.q1ReceiveMu.Unlock()

	f.b.CheckExpirations(time.Now())
	require.Len(t, f.cc.jobs, 1)
	for _, job := range f.cc.jobs {
		require.True(t, job.deadline.Before(expires), "the retry must be due before the body expires")
	}
	f.b.q1ReceiveMu.Lock()
	kept := transfer.expires
	f.b.q1ReceiveMu.Unlock()
	require.Equal(t, expires, kept, "the retry must not keep the body longer")
	for key, job := range f.cc.jobs {
		delete(f.cc.jobs, key)
		require.NoError(t, job.run())
	}
	require.Len(t, f.cc.sent, 1, "the retry must be sent before the body expires")
	body, err := f.cc.sent[0].ReadBody()
	require.NoError(t, err)
	missing, err := DecodeMissingBlocks(nil, body)
	require.NoError(t, err)
	require.Equal(t, []uint32{2}, missing)
}

// When the normal delay after a payload stored during a failed owed report
// ends before the body expires, the retry follows that delay instead of
// being due at once.
func TestQBlock1FailedOwedReportFollowsAPayloadThatFits(t *testing.T) {
	f := newQ1ScheduleFixture(t, ErrQBlockScheduleFull)
	require.Less(t, f.b.config.NonReceiveTimeout, f.b.config.NonPartialTimeout())
	require.False(t, f.failOwedReportWhileFilling(), "the retry must follow NonReceiveTimeout after the payload")
}

// A payload that keeps an expired body owing its report uses up the owed
// report when the report's delay after the payload's arrival fits the
// lifetime the payload gives the body. If the payload is stored so much
// later that the delay after its storage no longer fits, the report is due
// at once, so it is still sent before the body expires, which no pass keeps
// again. The read is made to take 200 ms by moving the lifetime the payload
// set back by that much, rather than by waiting.
func TestQBlock1SlowPayloadKeepingAnOwingBodyMakesItsReportDue(t *testing.T) {
	f := newQ1ScheduleFixture(t, ErrQBlockScheduleFull)
	config := f.b.config
	config.NonTimeout = 100 * time.Millisecond
	config.MaxLatency = 500 * time.Millisecond
	config.NonMaxRetransmit = 1
	config.NonReceiveTimeout = 1200 * time.Millisecond
	require.NoError(t, f.b.SetConfig(config))
	require.Greater(t, f.b.config.NonPartialTimeout(), f.b.config.NonReceiveTimeout)
	require.Less(t, f.b.config.NonPartialTimeout()-200*time.Millisecond, f.b.config.NonReceiveTimeout)

	f.requireNoResponse(f.send(0, true, 48))
	f.expireNow()
	f.cc.scheduleErr = nil
	transfer := f.transfer()
	read := false
	body := &q1HookedBody{Reader: bytes.NewReader(bytes.Repeat([]byte("B"), 16)), hook: func() {
		read = true
		f.b.q1ReceiveMu.Lock()
		transfer.expires = transfer.expires.Add(-200 * time.Millisecond)
		f.b.q1ReceiveMu.Unlock()
	}}
	f.requireNoResponse(f.sendBody(message.NonConfirmable, 1, true, 48, body))
	require.True(t, read)
	f.b.q1ReceiveMu.Lock()
	armed, expires := transfer.owedArmed, transfer.expires
	f.b.q1ReceiveMu.Unlock()
	require.True(t, armed, "the payload must use up the owed report")
	require.Len(t, f.cc.jobs, 1)
	for _, job := range f.cc.jobs {
		require.True(t, job.deadline.Before(expires), "the report must be due before the body expires")
	}
	for key, job := range f.cc.jobs {
		delete(f.cc.jobs, key)
		require.NoError(t, job.run())
	}
	require.Len(t, f.cc.sent, 1, "the report must be sent before the body expires")
	reportBody, err := f.cc.sent[0].ReadBody()
	require.NoError(t, err)
	missing, err := DecodeMissingBlocks(nil, reportBody)
	require.NoError(t, err)
	require.Equal(t, []uint32{2}, missing)
}

// An expiration pass that runs late, with a time already NonReceiveTimeout
// in the past, still keeps a body owing its report for NonReceiveTimeout
// from when it arms the report, so the report job finds the body alive and
// sends the report.
func TestQBlock1LatePassKeepsAnOwingBodyFromArming(t *testing.T) {
	f := newQ1ScheduleFixture(t, ErrQBlockScheduleFull)
	f.requireNoResponse(f.send(0, true, 32))
	f.cc.scheduleErr = nil
	timeout := f.b.config.NonReceiveTimeout
	transfer := f.transfer()
	f.b.q1ReceiveMu.Lock()
	transfer.expires = time.Now().Add(-3 * timeout)
	f.b.q1ReceiveMu.Unlock()

	f.b.CheckExpirations(time.Now().Add(-2 * timeout))
	f.b.q1ReceiveMu.Lock()
	expires := transfer.expires
	f.b.q1ReceiveMu.Unlock()
	require.True(t, expires.After(time.Now()), "the body must be kept from when the report is armed")
	require.Len(t, f.cc.jobs, 1)
	for key, job := range f.cc.jobs {
		delete(f.cc.jobs, key)
		require.NoError(t, job.run())
	}
	require.Len(t, f.cc.sent, 1, "the job must send the owed report")
}

// Once its owed report is used up, later payloads of a body that do not
// fill its first gap leave the report at its normal delay, even when that
// delay ends after the lifetime they give the body: only the payload that
// kept the expired body makes the report due at once. Otherwise each such
// payload would send a report at once and use up NonMaxRetransmit within
// milliseconds, deleting the body while the client is still sending it.
func TestQBlock1PayloadsAfterAnOwedReportDoNotMakeItDue(t *testing.T) {
	f := newQ1ScheduleFixture(t, ErrQBlockScheduleFull)
	f.q1ShortLifetime()
	f.requireNoResponse(f.send(0, true, 64))
	f.cc.scheduleErr = nil
	f.expireOwed()
	for key, job := range f.cc.jobs {
		delete(f.cc.jobs, key)
		require.NoError(t, job.run())
	}
	require.Len(t, f.cc.sent, 1, "the owed report must be sent")
	f.cc.sent = nil
	transfer := f.transfer()
	for _, num := range []int64{2, 3} {
		f.requireNoResponse(f.send(num, num < 3, 64))
		for key, job := range f.cc.jobs {
			delete(f.cc.jobs, key)
			require.NoError(t, job.run())
		}
		f.b.q1ReceiveMu.Lock()
		due, kept := transfer.reportDue, len(f.b.q1Receivers)
		f.b.q1ReceiveMu.Unlock()
		require.False(t, due, "payload %d must not make the report due at once", num)
		require.Empty(t, f.cc.sent, "payload %d must not send a report at once", num)
		require.Equal(t, 1, kept, "payload %d must not end the body", num)
	}
}

// An expiration pass that arms an owed report whose scheduling then fails
// does not release the body when a job queued earlier sent the report
// meanwhile: the payloads that report asks for must still find the body.
func TestQBlock1OwedReportSentMeanwhileKeepsTheBody(t *testing.T) {
	f := newQ1ScheduleFixture(t, ErrQBlockScheduleFull)
	f.requireNoResponse(f.send(0, true, 32))
	transfer := f.transfer()
	var key string
	f.b.q1ReceiveMu.Lock()
	for k := range f.b.q1Receivers {
		key = k
	}
	transfer.expires = time.Now().Add(-time.Second)
	f.b.q1ReceiveMu.Unlock()
	f.cc.beforeScheduleHook = func(string) {
		f.cc.beforeScheduleHook = nil
		// A job queued earlier sends the report while the pass's attempt
		// is about to be refused.
		f.b.q1ReceiveMu.Lock()
		require.NoError(t, f.b.sendQ1ReportUnlock(f.cc, key, transfer))
	}
	f.b.CheckExpirations(time.Now())
	require.Nil(t, f.cc.beforeScheduleHook, "the owed report must be scheduled")
	require.Len(t, f.cc.sent, 1)
	f.b.q1ReceiveMu.Lock()
	kept := len(f.b.q1Receivers)
	f.b.q1ReceiveMu.Unlock()
	require.Equal(t, 1, kept, "the body must stay for the payloads the sent report asks for")
	require.Equal(t, codes.Changed, f.send(1, false, 32).Code())
	require.Len(t, f.delivered, 1)
}

// A payload, here a copy of a stored one, that arrives while an owed report
// keeps an expired body for NonReceiveTimeout, longer than the
// NonPartialTimeout the payload gives it, does not shorten that window: the
// payloads the report asks for still complete the body when they arrive
// after the payload's own lifetime would have ended.
func TestQBlock1PayloadDoesNotShortenAnOwedReportWindow(t *testing.T) {
	f := newQ1ScheduleFixture(t, ErrQBlockScheduleFull)
	f.q1ShortLifetime()
	f.requireNoResponse(f.send(0, true, 48))
	f.cc.scheduleErr = nil
	f.expireOwed()
	for key, job := range f.cc.jobs {
		delete(f.cc.jobs, key)
		require.NoError(t, job.run())
	}
	require.Len(t, f.cc.sent, 1, "the owed report must be sent")
	f.cc.sent = nil
	transfer := f.transfer()
	f.b.q1ReceiveMu.Lock()
	kept := transfer.expires
	f.b.q1ReceiveMu.Unlock()

	f.requireNoResponse(f.send(0, true, 48))
	copied := time.Now()
	f.b.q1ReceiveMu.Lock()
	expires := transfer.expires
	f.b.q1ReceiveMu.Unlock()
	require.False(t, expires.Before(kept), "the copy must not shorten the window the owed report keeps")
	// The pass runs after the copy's own lifetime has ended, but before the
	// window the owed report keeps.
	pass := kept.Add(-time.Millisecond)
	require.True(t, pass.After(copied.Add(f.b.config.NonPartialTimeout())))
	f.b.CheckExpirations(pass)
	require.Same(t, transfer, f.transfer(), "the body must outlive the copy's own lifetime")
	f.requireNoResponse(f.send(1, true, 48))
	require.Equal(t, codes.Changed, f.send(2, false, 48).Code())
	require.Len(t, f.delivered, 1)
}

// A CON body whose payload fails the assembly, answered with 4.00, is
// deleted at once rather than kept as an ended marker: its payloads are
// acknowledged one by one and get no missing-payload report, so the marker
// would only hold its receive-cache slot and refuse a corrected upload with
// another Request-Tag.
func TestQBlock1FailedCONBodyFreesItsSlot(t *testing.T) {
	f := newQ1ScheduleFixture(t, nil)
	f.b.SetReceivingMessagesCacheMaxEntries(1)
	f.tag = []byte("rej")
	f.sendType(message.Confirmable, 0, true, 32)
	require.Equal(t, codes.BadRequest, f.sendType(message.Confirmable, 2, true, 32).Code())
	f.b.q1ReceiveMu.Lock()
	left := len(f.b.q1Receivers)
	f.b.q1ReceiveMu.Unlock()
	require.Zero(t, left, "the failed CON body must free its slot")

	f.tag = []byte("fix")
	require.NotEqual(t, codes.ServiceUnavailable, f.sendType(message.Confirmable, 0, true, 32).Code())
	require.Equal(t, codes.Changed, f.sendType(message.Confirmable, 1, false, 32).Code())
	require.Len(t, f.delivered, 1)
}

// A full scheduler's refusal of a report is reported once when the report
// becomes pending on it, not again for each further payload that finds the
// scheduler still full, as the expiration pass and the report job do not
// report it again either. Once the report was scheduled, a new refusal is
// reported again.
func TestQBlock1FullSchedulerIsReportedOncePerPendingReport(t *testing.T) {
	f := newQ1ScheduleFixture(t, ErrQBlockScheduleFull)
	f.requireNoResponse(f.send(0, true, 64))
	f.requireNoResponse(f.send(1, true, 64))
	require.Len(t, f.reported, 1, "the refusal must be reported once")
	require.ErrorIs(t, f.reported[0], ErrQBlockScheduleFull)

	f.cc.scheduleErr = nil
	f.requireNoResponse(f.send(2, true, 64))
	require.Len(t, f.cc.jobs, 1)
	f.cc.scheduleErr = ErrQBlockScheduleFull
	f.requireNoResponse(f.send(2, true, 64))
	require.Len(t, f.reported, 2, "a refusal after the report was scheduled must be reported")
}

// A report that a payload keeping an expired body delayed, rather than made
// due at once, and whose send then fails when the normal delay from the send
// no longer fits the body's remaining lifetime, is due at once again, so a
// pass while the body is kept arms a retry before it expires, without
// keeping the body any longer. The send is made to start late by giving the
// body one second left, rather than by waiting.
func TestQBlock1FailedDelayedOwedReportStaysRetryable(t *testing.T) {
	f := newQ1ScheduleFixture(t, ErrQBlockScheduleFull)
	config := f.b.config
	config.NonTimeout = 100 * time.Millisecond
	config.MaxLatency = 500 * time.Millisecond
	config.NonMaxRetransmit = 1
	config.NonReceiveTimeout = 1200 * time.Millisecond
	require.NoError(t, f.b.SetConfig(config))
	require.Greater(t, f.b.config.NonPartialTimeout(), f.b.config.NonReceiveTimeout)

	f.requireNoResponse(f.send(0, true, 48))
	f.expireNow()
	f.cc.scheduleErr = nil
	f.requireNoResponse(f.send(1, true, 48))
	transfer := f.transfer()
	var key string
	f.b.q1ReceiveMu.Lock()
	for k := range f.b.q1Receivers {
		key = k
	}
	armed, due := transfer.owedArmed, transfer.reportDue
	transfer.expires = time.Now().Add(time.Second)
	expires := transfer.expires
	f.b.q1ReceiveMu.Unlock()
	require.True(t, armed, "the payload must use up the owed report")
	require.False(t, due, "the payload must delay the report")
	f.cc.jobs = map[string]qBlockTestJob{}

	errSend := errors.New("send failure")
	f.cc.sendErr = errSend
	f.b.q1ReceiveMu.Lock()
	require.ErrorIs(t, f.b.sendQ1ReportUnlock(f.cc, key, transfer), errSend)
	f.cc.sendErr = nil
	f.b.q1ReceiveMu.Lock()
	due = transfer.reportDue
	f.b.q1ReceiveMu.Unlock()
	require.True(t, due, "the retry must be due before the body expires")

	f.b.CheckExpirations(time.Now())
	require.Len(t, f.cc.jobs, 1)
	for key, job := range f.cc.jobs {
		require.True(t, job.deadline.Before(expires), "the retry must be due before the body expires")
		delete(f.cc.jobs, key)
		require.NoError(t, job.run())
	}
	f.b.q1ReceiveMu.Lock()
	kept := transfer.expires
	f.b.q1ReceiveMu.Unlock()
	require.Equal(t, expires, kept, "the retry must not keep the body longer")
	require.Len(t, f.cc.sent, 1, "the retry must be sent before the body expires")
	body, err := f.cc.sent[0].ReadBody()
	require.NoError(t, err)
	missing, err := DecodeMissingBlocks(nil, body)
	require.NoError(t, err)
	require.Equal(t, []uint32{2}, missing)
}

// The marker of a body ended with an error also covers the retransmission
// of a client using the default NonReceiveTimeout when the server is
// configured with a shorter one: the client resends its last payload
// NonReceiveTimeout + 1 s after sending it, with its own timeout, and gets
// the error again rather than starting the body over.
func TestQBlock1EndedMarkerCoversADefaultClient(t *testing.T) {
	f := newQ1ScheduleFixture(t, nil)
	f.q1ShortLifetime()
	f.b.SetReceivingMessagesCacheMaxEntries(1)
	f.tag = []byte("rej")
	sent := time.Now()
	f.b.qRetainedBytes.Add(qEngineMaxBytes)
	response := f.send(0, true, 48)
	f.b.qRetainedBytes.Add(-qEngineMaxBytes)
	require.Equal(t, codes.RequestEntityTooLarge, response.Code())
	f.cc.sent = nil

	retransmission := sent.Add(DefaultConfig().NonReceiveTimeout + time.Second)
	require.True(t, retransmission.After(sent.Add(2*f.b.config.NonReceiveTimeout)))
	f.b.CheckExpirations(retransmission)
	require.Equal(t, codes.RequestEntityTooLarge, f.send(0, true, 48).Code(),
		"a default client's retransmission must get the error again")
}

// A full scheduler's refusal that the report job met when it armed the
// report again, which it records silently, is still reported once by the
// first payload that meets it too.
func TestQBlock1FullSchedulerMetByTheJobIsReportedByAPayload(t *testing.T) {
	f := newQ1ScheduleFixture(t, nil)
	f.requireNoResponse(f.send(0, true, 64))
	require.Len(t, f.cc.jobs, 1)
	f.cc.scheduleErr = ErrQBlockScheduleFull
	for key, job := range f.cc.jobs {
		delete(f.cc.jobs, key)
		// The job is not due yet, so it arms the report again and meets
		// the full scheduler.
		require.NoError(t, job.run())
	}
	require.True(t, f.transfer().unscheduled)
	require.Empty(t, f.reported, "the job must record the refusal silently")

	f.requireNoResponse(f.send(1, true, 64))
	require.Len(t, f.reported, 1, "the first payload that meets the refusal must report it")
	require.ErrorIs(t, f.reported[0], ErrQBlockScheduleFull)
	f.requireNoResponse(f.send(2, true, 64))
	require.Len(t, f.reported, 1, "the refusal must be reported once")
}

// An expiration pass whose attempt to schedule an owed report is refused
// does not release the body when the scheduler meanwhile accepted the job of
// an attempt that started earlier, such as a payload's, whose result no
// longer records as it is not the latest attempt: that job asks for the
// missing payloads, which must find the body.
func TestQBlock1EarlierAttemptsJobKeepsAnOwingBody(t *testing.T) {
	f := newQ1ScheduleFixture(t, ErrQBlockScheduleFull)
	f.requireNoResponse(f.send(0, true, 48))
	transfer := f.transfer()
	var key string
	f.b.q1ReceiveMu.Lock()
	for k := range f.b.q1Receivers {
		key = k
	}
	// An attempt, as a payload's, starts before the body expires and
	// releases the lock before it registers its job.
	earlier := startQ1TestAttemptLocked(transfer)
	transfer.expires = time.Now().Add(-time.Second)
	f.b.q1ReceiveMu.Unlock()

	f.cc.beforeScheduleHook = func(string) {
		f.cc.beforeScheduleHook = nil
		// The earlier attempt registers its job while the pass's owed
		// attempt is about to be refused.
		f.cc.jobs["q1:"+key] = qBlockTestJob{time.Now(), func() error {
			return f.b.runQ1MissingReport(f.cc, key, transfer, earlier)
		}}
		f.b.setQ1UnscheduledReport(key, transfer, q1ScheduleResult{attempt: earlier, deadline: time.Now()})
	}
	f.b.CheckExpirations(time.Now())
	require.Nil(t, f.cc.beforeScheduleHook, "the owed report must be scheduled")
	f.b.q1ReceiveMu.Lock()
	kept := len(f.b.q1Receivers)
	f.b.q1ReceiveMu.Unlock()
	require.Equal(t, 1, kept, "the body must stay for the job the scheduler accepted")

	for k, job := range f.cc.jobs {
		delete(f.cc.jobs, k)
		require.NoError(t, job.run())
	}
	require.Len(t, f.cc.sent, 1, "the accepted job must send the report")
	body, err := f.cc.sent[0].ReadBody()
	require.NoError(t, err)
	missing, err := DecodeMissingBlocks(nil, body)
	require.NoError(t, err)
	require.Equal(t, []uint32{1, 2}, missing)
}

// An expiration pass whose attempt to schedule an owed report is refused
// does not release the body while an attempt that started earlier is still
// in flight: the scheduler may already hold that attempt's job, which asks
// for the missing payloads, even though its result is not recorded yet.
func TestQBlock1InFlightAttemptKeepsAnOwingBody(t *testing.T) {
	f := newQ1ScheduleFixture(t, ErrQBlockScheduleFull)
	f.requireNoResponse(f.send(0, true, 48))
	transfer := f.transfer()
	var key string
	f.b.q1ReceiveMu.Lock()
	for k := range f.b.q1Receivers {
		key = k
	}
	f.b.q1ReceiveMu.Unlock()

	f.cc.scheduleErr = nil
	released := true
	f.cc.scheduleHook = func(string) {
		f.cc.scheduleHook = nil
		// The scheduler has accepted the earlier attempt's job, but the
		// attempt has not recorded its result yet. The body expires and a
		// pass's owed attempt is refused.
		f.cc.scheduleErr = ErrQBlockScheduleFull
		f.b.q1ReceiveMu.Lock()
		transfer.expires = time.Now().Add(-time.Second)
		f.b.q1ReceiveMu.Unlock()
		f.b.CheckExpirations(time.Now())
		f.b.q1ReceiveMu.Lock()
		released = f.b.q1Receivers[key] != transfer
		f.b.q1ReceiveMu.Unlock()
		f.cc.scheduleErr = nil
	}
	_, err := f.b.scheduleQ1MissingAttempt(key, transfer, false)
	require.NoError(t, err)
	require.Nil(t, f.cc.scheduleHook, "the earlier attempt must be scheduled")
	require.False(t, released, "the body must stay while the earlier attempt is in flight")

	require.Len(t, f.cc.jobs, 1)
	for k, job := range f.cc.jobs {
		delete(f.cc.jobs, k)
		require.NoError(t, job.run())
	}
	require.Len(t, f.cc.sent, 1, "the earlier attempt's job must send the report")
	body, err := f.cc.sent[0].ReadBody()
	require.NoError(t, err)
	missing, err := DecodeMissingBlocks(nil, body)
	require.NoError(t, err)
	require.Equal(t, []uint32{1, 2}, missing)
}

// An expiration pass releases the expired Q-Block2 bodies, and so frees the
// scheduler slots of their jobs, before it schedules the reports that
// expired Q-Block1 bodies owe, so such a report is not refused, and its body
// released, for a slot the same pass frees.
func TestQBlock1OwedReportGetsASlotAnExpiredQBlock2BodyFrees(t *testing.T) {
	f := newQ1ScheduleFixture(t, ErrQBlockScheduleFull)
	f.requireNoResponse(f.send(0, true, 48))
	f.cc.scheduleErr = nil
	f.cc.scheduleCap = 1
	f.b.q2SendMu.Lock()
	f.b.q2Senders["expired"] = &q2SendTransfer{
		message: pool.NewMessage(context.Background()),
		expires: time.Now().Add(-time.Second),
		// The transfer took no slot or bytes of its own to release.
		observationSlot: true,
		quotaLent:       true,
	}
	f.b.q2SendMu.Unlock()
	f.cc.jobs["q2:expired"] = qBlockTestJob{time.Now().Add(time.Hour), func() error { return nil }}

	f.expireOwed()
	require.Empty(t, f.b.q2Senders)
	f.b.q1ReceiveMu.Lock()
	kept := len(f.b.q1Receivers)
	f.b.q1ReceiveMu.Unlock()
	require.Equal(t, 1, kept, "the owed report must get the slot the expired Q-Block2 body freed")
	require.Len(t, f.cc.jobs, 1)
	for key := range f.cc.jobs {
		require.True(t, strings.HasPrefix(key, "q1:"))
	}
}

// A report job that the worker has taken from the scheduler, but that has
// not yet run, is still to send the report: an expiration pass whose attempt
// to schedule the body's owed report is refused does not release the body,
// and the job then sends the report.
func TestQBlock1TakenJobKeepsAnOwingBody(t *testing.T) {
	f := newQ1ScheduleFixture(t, nil)
	f.q1ShortLifetime()
	// The report's delay ends after the body expires, so the job is accepted
	// but the report stays pending, and the body will owe it.
	f.requireNoResponse(f.send(0, true, 48))
	require.True(t, f.transfer().unscheduled)
	require.Len(t, f.cc.jobs, 1)
	var taken qBlockTestJob
	for key, job := range f.cc.jobs {
		delete(f.cc.jobs, key)
		taken = job
	}

	f.cc.scheduleErr = ErrQBlockScheduleFull
	f.expireOwed()
	f.b.q1ReceiveMu.Lock()
	kept := len(f.b.q1Receivers)
	f.b.q1ReceiveMu.Unlock()
	require.Equal(t, 1, kept, "the body must stay for the job the worker took")

	require.NoError(t, taken.run())
	require.Len(t, f.cc.sent, 1, "the taken job must send the report")
	body, err := f.cc.sent[0].ReadBody()
	require.NoError(t, err)
	missing, err := DecodeMissingBlocks(nil, body)
	require.NoError(t, err)
	require.Equal(t, []uint32{1, 2}, missing)
}

// A payload's refusal by a full scheduler that is recorded only after a
// later attempt's job was accepted belongs to an episode of refusals that
// job ended, so it does not claim the notification: the first payload of
// the next episode still reports its refusal.
func TestQBlock1StaleRefusalDoesNotSilenceTheNextOne(t *testing.T) {
	f := newQ1ScheduleFixture(t, nil)
	f.requireNoResponse(f.send(0, true, 64))
	transfer := f.transfer()
	var key string
	f.b.q1ReceiveMu.Lock()
	for k := range f.b.q1Receivers {
		key = k
	}
	// A payload's attempt starts and releases the lock before it
	// schedules its job.
	stale, scheduledGen := startQ1TestAttemptLocked(transfer), transfer.scheduledGen
	f.b.q1ReceiveMu.Unlock()

	// A later attempt's job is accepted.
	_, err := f.b.scheduleQ1MissingAttempt(key, transfer, false)
	require.NoError(t, err)
	// The earlier attempt's refusal is recorded only now.
	notify := f.b.setQ1UnscheduledReport(key, transfer, q1ScheduleResult{
		attempt: stale, err: ErrQBlockScheduleFull, claim: true, scheduledGen: scheduledGen,
	})
	require.False(t, notify, "a refusal of an ended episode must not claim the notification")

	f.cc.scheduleErr = ErrQBlockScheduleFull
	f.requireNoResponse(f.send(1, true, 64))
	require.Len(t, f.reported, 1, "the next refusal must be reported")
}

// The worker may run a report job before the attempt that scheduled it
// records that the scheduler accepted it. That late record does not count
// the job as still queued: when the job's own rearm was refused, a pass
// whose attempt to schedule the owed report is refused too releases the
// body, as no job is left to send the report.
func TestQBlock1JobRunBeforeItsRecordIsNotQueued(t *testing.T) {
	f := newQ1ScheduleFixture(t, ErrQBlockScheduleFull)
	f.requireNoResponse(f.send(0, true, 48))
	transfer := f.transfer()
	var key string
	f.b.q1ReceiveMu.Lock()
	for k := range f.b.q1Receivers {
		key = k
	}
	f.b.q1ReceiveMu.Unlock()

	f.cc.scheduleErr = nil
	f.cc.scheduleHook = func(string) {
		f.cc.scheduleHook = nil
		// The worker runs the job at once; its rearm is refused.
		f.cc.scheduleErr = ErrQBlockScheduleFull
		for k, job := range f.cc.jobs {
			delete(f.cc.jobs, k)
			require.NoError(t, job.run())
		}
	}
	_, err := f.b.scheduleQ1MissingAttempt(key, transfer, false)
	require.NoError(t, err)
	require.Nil(t, f.cc.scheduleHook, "the job must run before its attempt records its result")
	require.Empty(t, f.cc.jobs)
	f.b.q1ReceiveMu.Lock()
	pending := q1ReportJobPendingLocked(transfer)
	f.b.q1ReceiveMu.Unlock()
	require.False(t, pending, "a job that already ran must not count as pending")

	f.expireOwed()
	f.b.q1ReceiveMu.Lock()
	kept := len(f.b.q1Receivers)
	f.b.q1ReceiveMu.Unlock()
	require.Zero(t, kept, "with no job left, a refused owed report must release the body")
}

// Attempts to schedule the report register their jobs in no fixed order. An
// attempt that started first may register its job only after a later
// attempt's job was accepted and has run; that job is still to run, so an
// expiration pass whose attempt to schedule the owed report is refused does
// not release the body: the job asks for the missing payloads, which must
// find the body.
func TestQBlock1EarlierAttemptsJobAfterALaterOneRanKeepsAnOwingBody(t *testing.T) {
	f := newQ1ScheduleFixture(t, nil)
	f.requireNoResponse(f.send(0, true, 48))
	transfer := f.transfer()
	var key string
	f.b.q1ReceiveMu.Lock()
	for k := range f.b.q1Receivers {
		key = k
	}
	// An attempt, as a payload's, starts and releases the lock before it
	// registers its job.
	earlier, scheduledGen := startQ1TestAttemptLocked(transfer), transfer.scheduledGen
	f.b.q1ReceiveMu.Unlock()

	// A later attempt's job is accepted and runs; the report is not due
	// yet, and the job's rearm is refused, so the report stays pending.
	_, err := f.b.scheduleQ1MissingAttempt(key, transfer, false)
	require.NoError(t, err)
	f.cc.scheduleErr = ErrQBlockScheduleFull
	for k, job := range f.cc.jobs {
		delete(f.cc.jobs, k)
		require.NoError(t, job.run())
	}
	require.True(t, f.transfer().unscheduled)
	require.Empty(t, f.cc.sent)

	// The earlier attempt registers its job and records its acceptance
	// only now; the worker takes the job.
	job := qBlockTestJob{time.Now(), func() error {
		return f.b.runQ1MissingReport(f.cc, key, transfer, earlier)
	}}
	f.b.setQ1UnscheduledReport(key, transfer, q1ScheduleResult{
		attempt: earlier, deadline: job.deadline, scheduledGen: scheduledGen,
	})

	f.expireOwed()
	f.b.q1ReceiveMu.Lock()
	kept := len(f.b.q1Receivers)
	f.b.q1ReceiveMu.Unlock()
	require.Equal(t, 1, kept, "the body must stay for the earlier attempt's job")

	require.NoError(t, job.run())
	require.Len(t, f.cc.sent, 1, "the earlier attempt's job must send the report")
	body, err := f.cc.sent[0].ReadBody()
	require.NoError(t, err)
	missing, err := DecodeMissingBlocks(nil, body)
	require.NoError(t, err)
	require.Equal(t, []uint32{1, 2}, missing)
}

// A job may run before the attempt that scheduled it records that the
// scheduler accepted it, and its rearm may be refused silently meanwhile.
// The late record keeps the newer pending state, but the accepted job still
// ends the episode of refusals a payload reported: the first payload that
// meets a refusal after it reports it again.
func TestQBlock1JobRunBeforeItsRecordEndsTheReportedRefusal(t *testing.T) {
	f := newQ1ScheduleFixture(t, ErrQBlockScheduleFull)
	f.requireNoResponse(f.send(0, true, 64))
	require.Len(t, f.reported, 1, "the first refusal must be reported")
	transfer := f.transfer()
	var key string
	f.b.q1ReceiveMu.Lock()
	for k := range f.b.q1Receivers {
		key = k
	}
	f.b.q1ReceiveMu.Unlock()

	f.cc.scheduleErr = nil
	f.cc.scheduleHook = func(string) {
		f.cc.scheduleHook = nil
		// The worker runs the job at once; the report is not due yet, and
		// the job's rearm is refused.
		f.cc.scheduleErr = ErrQBlockScheduleFull
		for k, job := range f.cc.jobs {
			delete(f.cc.jobs, k)
			require.NoError(t, job.run())
		}
	}
	_, err := f.b.scheduleQ1MissingAttempt(key, transfer, false)
	require.NoError(t, err)
	require.Nil(t, f.cc.scheduleHook, "the job must run before its attempt records its result")
	require.True(t, f.transfer().unscheduled, "the late record must keep the newer pending state")
	require.Len(t, f.reported, 1, "the job must record its refusal silently")

	f.requireNoResponse(f.send(1, true, 64))
	require.Len(t, f.reported, 2, "the first payload after the accepted job must report the refusal")
	require.ErrorIs(t, f.reported[1], ErrQBlockScheduleFull)
	f.requireNoResponse(f.send(2, true, 64))
	require.Len(t, f.reported, 2, "the refusal must be reported once")
}

// The transfer tracks only the report jobs that may still run: a job the
// scheduler replaced with a later attempt's, or kept an earlier one in place
// of, is not counted, so the entries stay bounded and a body whose jobs have
// all run can still be released.
func TestQBlock1ReportJobsTrackOnlyJobsThatMayRun(t *testing.T) {
	f := newQ1ScheduleFixture(t, nil)
	f.requireNoResponse(f.send(0, true, 64))
	transfer := f.transfer()
	var key string
	f.b.q1ReceiveMu.Lock()
	for k := range f.b.q1Receivers {
		key = k
	}
	f.b.q1ReceiveMu.Unlock()
	pending := func() []uint64 {
		f.b.q1ReceiveMu.Lock()
		defer f.b.q1ReceiveMu.Unlock()
		return slices.Sorted(maps.Keys(transfer.reportJobs))
	}

	// Each attempt's job replaces the one accepted before it started.
	var last uint64
	for range 4 {
		attempt, err := f.b.scheduleQ1MissingAttempt(key, transfer, false)
		require.NoError(t, err)
		last = attempt
	}
	require.Equal(t, []uint64{last}, pending())

	// The scheduler keeps the held job, due earlier, in place of a
	// payload's, which never runs.
	held := f.cc.jobs["q1:"+key]
	held.deadline = time.Now().Add(-time.Second)
	f.cc.jobs["q1:"+key] = held
	f.requireNoResponse(f.send(1, true, 64))
	require.Equal(t, []uint64{last}, pending(), "a kept job's attempt must not be counted")

	// The held job runs; its rearm is refused, so no job is left.
	f.cc.scheduleErr = ErrQBlockScheduleFull
	delete(f.cc.jobs, "q1:"+key)
	require.NoError(t, held.run())
	require.Empty(t, pending())
}

// A payload of a later set is answered with a 4.08 for the missing payloads
// of the first incomplete set. If another payload completes the body while
// the report is being scheduled, the application has accepted the upload,
// so the payload gets no answer: it must not get a 4.13 for a report left
// with nothing to report, nor a 4.08.
func TestQBlock1PayloadOfACompletedBodyGetsNoReport(t *testing.T) {
	for _, scheduleErr := range []error{nil, ErrQBlockScheduleFull} {
		t.Run(fmt.Sprint(scheduleErr), func(t *testing.T) {
			f := newQ1ScheduleFixture(t, scheduleErr)
			const bodySize = 11 * 16
			for num := int64(1); num < 10; num++ {
				f.requireNoResponse(f.send(num, true, bodySize))
			}
			var completion *pool.Message
			f.cc.beforeScheduleHook = func(string) {
				f.cc.beforeScheduleHook = nil
				// The missing payload completes the body meanwhile.
				completion = f.send(0, true, bodySize)
			}
			response := f.send(10, false, bodySize)
			require.Nil(t, f.cc.beforeScheduleHook, "the body must complete while the report is scheduled")
			require.NotNil(t, completion)
			require.Equal(t, codes.Changed, completion.Code())
			require.Len(t, f.delivered, 1)
			require.Equal(t, codes.Empty, response.Code(), "the payload must get no answer")
			require.Empty(t, f.cc.sent)
		})
	}
}

// An expiration pass whose attempt to schedule an owed report is refused
// keeps the body while an earlier attempt is still in flight, as its job
// may be accepted. If that attempt is refused too, no job is left to send
// the report, so the body is released then rather than at its next
// expiration; if its job is accepted, the body stays for it.
func TestQBlock1LastInFlightAttemptRefusedReleasesAnOwingBody(t *testing.T) {
	for _, accepted := range []bool{false, true} {
		t.Run(fmt.Sprintf("accepted=%v", accepted), func(t *testing.T) {
			f := newQ1ScheduleFixture(t, ErrQBlockScheduleFull)
			f.requireNoResponse(f.send(0, true, 48))
			transfer := f.transfer()
			var key string
			f.b.q1ReceiveMu.Lock()
			for k := range f.b.q1Receivers {
				key = k
			}
			// An attempt starts and releases the lock before it schedules
			// its job.
			earlier, scheduledGen := startQ1TestAttemptLocked(transfer), transfer.scheduledGen
			f.b.q1ReceiveMu.Unlock()

			f.expireOwed()
			f.b.q1ReceiveMu.Lock()
			kept := len(f.b.q1Receivers)
			f.b.q1ReceiveMu.Unlock()
			require.Equal(t, 1, kept, "the body must stay while the earlier attempt is in flight")

			result := q1ScheduleResult{attempt: earlier, deadline: time.Now(), scheduledGen: scheduledGen}
			if !accepted {
				result.err = ErrQBlockScheduleFull
			}
			f.b.setQ1UnscheduledReport(key, transfer, result)
			f.b.q1ReceiveMu.Lock()
			kept = len(f.b.q1Receivers)
			f.b.q1ReceiveMu.Unlock()
			if accepted {
				require.Equal(t, 1, kept, "the body must stay for the accepted job")
			} else {
				require.Zero(t, kept, "with no job left, the body must be released")
			}
		})
	}
}

// A job that runs before the attempt that scheduled it records the
// acceptance has been accepted, so its run ends the episode of refusals a
// payload reported: a payload refused after the job's rearm was refused,
// before that late record, reports the refusal, and the record does not
// start another episode.
func TestQBlock1RefusalBeforeALateRecordIsReported(t *testing.T) {
	f := newQ1ScheduleFixture(t, ErrQBlockScheduleFull)
	f.requireNoResponse(f.send(0, true, 64))
	require.Len(t, f.reported, 1, "the first refusal must be reported")
	transfer := f.transfer()
	var key string
	f.b.q1ReceiveMu.Lock()
	for k := range f.b.q1Receivers {
		key = k
	}
	f.b.q1ReceiveMu.Unlock()

	f.cc.scheduleErr = nil
	f.cc.scheduleHook = func(string) {
		f.cc.scheduleHook = nil
		// The worker runs the job at once; the report is not due yet, and
		// the job's rearm is refused.
		f.cc.scheduleErr = ErrQBlockScheduleFull
		for k, job := range f.cc.jobs {
			delete(f.cc.jobs, k)
			require.NoError(t, job.run())
		}
		require.Len(t, f.reported, 1, "the job must record its refusal silently")
		f.b.q1ReceiveMu.Lock()
		pending := q1ReportJobPendingLocked(transfer)
		f.b.q1ReceiveMu.Unlock()
		require.False(t, pending, "a job that ran must not count as one that may run")
		// A payload meets the refusal before the job's attempt records the
		// acceptance.
		f.requireNoResponse(f.send(1, true, 64))
		require.Len(t, f.reported, 2, "the first payload after the job ran must report the refusal")
	}
	_, err := f.b.scheduleQ1MissingAttempt(key, transfer, false)
	require.NoError(t, err)
	require.Nil(t, f.cc.scheduleHook, "the job must run before its attempt records its result")

	f.requireNoResponse(f.send(2, true, 64))
	require.Len(t, f.reported, 2, "the late record must not start another episode")
}

// A job the scheduler keeps in place of an attempt's was accepted by its own
// attempt, which counts that acceptance, so the kept result does not end the
// episode of refusals again: one refusal episode is reported once.
func TestQBlock1KeptResultDoesNotEndTheRefusalEpisode(t *testing.T) {
	f := newQ1ScheduleFixture(t, ErrQBlockScheduleFull)
	f.requireNoResponse(f.send(0, true, 96))
	require.Len(t, f.reported, 1, "the first refusal must be reported")
	transfer := f.transfer()
	var key string
	f.b.q1ReceiveMu.Lock()
	for k := range f.b.q1Receivers {
		key = k
	}
	// An attempt registers a job due earlier and has not recorded its
	// acceptance yet.
	earlier := startQ1TestAttemptLocked(transfer)
	f.b.q1ReceiveMu.Unlock()
	held := qBlockTestJob{time.Now().Add(-time.Second), func() error {
		return f.b.runQ1MissingReport(f.cc, key, transfer, earlier)
	}}
	f.cc.jobs["q1:"+key] = held

	// The scheduler keeps that job in place of a later attempt's.
	f.cc.scheduleErr = nil
	_, err := f.b.scheduleQ1MissingAttempt(key, transfer, false)
	require.NoError(t, err)
	require.Len(t, f.cc.jobs, 1)

	// The worker takes the held job; a payload meets a full scheduler
	// before the job runs, and the job's rearm is refused too.
	delete(f.cc.jobs, "q1:"+key)
	f.cc.scheduleErr = ErrQBlockScheduleFull
	f.requireNoResponse(f.send(1, true, 96))
	require.NoError(t, held.run())
	f.requireNoResponse(f.send(2, true, 96))
	f.requireNoResponse(f.send(3, true, 96))
	require.Len(t, f.reported, 2, "the refusal after the held job's acceptance must be reported once")
}

// A payload stored while the scheduler is full is still answered after the
// error callback reports the refusal. If an expiration pass releases the
// body meanwhile, as when the callback blocks, the payload gets neither a
// 4.08 for payloads that can no longer join the body nor a Continue, also
// not the one a first copy of it got.
func TestQBlock1ReleasedBodyAnswersNoPayload(t *testing.T) {
	const bodySize = 11 * 16
	for _, tc := range []struct {
		name   string
		stored []int64
		num    int64
		// copied, when set, sends num first, as the payload that
		// completes its set and gets a Continue.
		copied bool
	}{
		{name: "set incomplete", stored: []int64{1, 2, 3, 4, 5, 6, 7, 8, 9}, num: 10},
		{name: "set confirmed", stored: []int64{0, 1, 2, 3, 4, 5, 6, 7, 8}, num: 9},
		{name: "copy of a confirmed payload", stored: []int64{0, 1, 2, 3, 4, 5, 6, 7, 8}, num: 9, copied: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newQ1ScheduleFixture(t, nil)
			for _, num := range tc.stored {
				f.requireNoResponse(f.send(num, true, bodySize))
			}
			if tc.copied {
				require.Equal(t, codes.Continue, f.send(tc.num, true, bodySize).Code())
			}
			f.cc.scheduleErr = ErrQBlockScheduleFull
			// The report job runs early and its rearm is refused, so no
			// job is left.
			for key, job := range f.cc.jobs {
				delete(f.cc.jobs, key)
				require.NoError(t, job.run())
			}
			require.Empty(t, f.reported)
			f.reportHook = func() {
				f.reportHook = nil
				// An expiration pass releases the body: its owed report
				// cannot be scheduled and no job is left.
				f.b.CheckExpirations(time.Now().Add(f.b.config.NonPartialTimeout() + time.Second))
				f.b.q1ReceiveMu.Lock()
				defer f.b.q1ReceiveMu.Unlock()
				require.Empty(t, f.b.q1Receivers)
			}
			response := f.send(tc.num, tc.num < 10, bodySize)
			require.Nil(t, f.reportHook, "the refusal must be reported")
			require.Equal(t, codes.Empty, response.Code(), "a released body must answer no payload")
			require.Empty(t, f.cc.sent)
		})
	}
}

// A payload of a later set builds its 4.08 without q1ReceiveMu held. If
// another payload completes the body meanwhile, the completed transfer stays
// at its key to replay its response, so the payload must still find the body
// completed before it answers: it gets neither the 4.08 nor, when no
// datagram can carry the report, a 4.13 for a body the application has
// accepted.
func TestQBlock1BodyCompletedWhileItsReportIsBuiltGetsNoReport(t *testing.T) {
	for _, tc := range []struct {
		name            string
		maxDatagramSize uint32
	}{
		{name: "report fits"},
		{name: "report too large", maxDatagramSize: 8},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newQ1ScheduleFixture(t, nil)
			const bodySize = 11 * 16
			for num := int64(1); num < 10; num++ {
				f.requireNoResponse(f.send(num, true, bodySize))
			}
			var completion *pool.Message
			f.cc.maxDatagramSize = tc.maxDatagramSize
			f.cc.maxDatagramSizeHook = func() {
				f.cc.maxDatagramSizeHook = nil
				// The missing payload completes the body while the report
				// is encoded.
				completion = f.send(0, true, bodySize)
			}
			response := f.send(10, false, bodySize)
			require.Nil(t, f.cc.maxDatagramSizeHook, "the body must complete while the report is built")
			require.NotNil(t, completion)
			require.Equal(t, codes.Changed, completion.Code())
			require.Len(t, f.delivered, 1)
			f.b.q1ReceiveMu.Lock()
			kept := len(f.b.q1Receivers)
			f.b.q1ReceiveMu.Unlock()
			require.Equal(t, 1, kept, "the completed transfer stays to replay its response")
			require.Equal(t, codes.Empty, response.Code(), "the payload must get no answer")
			require.Empty(t, f.cc.sent)
		})
	}
}

// A payload of a later set than the first incomplete one is answered at once
// with a 4.08 for that set. If another payload fills the set while the
// scheduler refuses the report and the error callback runs, the payload is
// no longer past the first incomplete set: the missing payloads are now its
// own set's, which the report's deadline asks for, so it gets no 4.08 for
// them. While the earlier set is still incomplete, it gets the 4.08 at once.
func TestQBlock1LaterSetAnswerFollowsTheCurrentGap(t *testing.T) {
	for _, filled := range []bool{false, true} {
		t.Run(fmt.Sprintf("filled=%v", filled), func(t *testing.T) {
			f := newQ1ScheduleFixture(t, nil)
			config := f.b.config
			config.MaxPayloads = 2
			require.NoError(t, f.b.SetConfig(config))
			const bodySize = 6 * 16
			f.requireNoResponse(f.send(0, true, bodySize))
			f.cc.scheduleErr = ErrQBlockScheduleFull
			if filled {
				f.reportHook = func() {
					f.reportHook = nil
					// NUM 1 arrives while NUM 2's refusal is reported.
					f.requireNoResponse(f.send(1, true, bodySize))
				}
			}
			response := f.send(2, true, bodySize)
			require.Nil(t, f.reportHook, "the refusal must be reported")
			if filled {
				require.Equal(t, codes.Empty, response.Code(), "NUM 2 must not ask for its own set")
				return
			}
			require.Equal(t, codes.RequestEntityIncomplete, response.Code())
			body, err := response.ReadBody()
			require.NoError(t, err)
			missing, err := DecodeMissingBlocks(nil, body)
			require.NoError(t, err)
			require.Equal(t, []uint32{1}, missing)
		})
	}
}

// An expired body kept for the report it owes holds its transfer slot for
// one more NonReceiveTimeout, but no longer than the bound an ended body's
// marker has: with a NonReceiveTimeout far past the body's lifetime, the
// body is released after that bound, and the slot taken by a new upload.
func TestQBlock1OwedReportWindowIsBounded(t *testing.T) {
	f := newQ1ScheduleFixture(t, ErrQBlockScheduleFull)
	config := f.b.config
	config.NonTimeout = 100 * time.Millisecond
	config.MaxLatency = 100 * time.Millisecond
	config.NonMaxRetransmit = 1
	config.NonReceiveTimeout = time.Hour
	require.NoError(t, f.b.SetConfig(config))
	bound := f.b.q1SlotBound()
	require.Equal(t, 2*DefaultConfig().NonReceiveTimeout, bound)
	f.b.SetReceivingMessagesCacheMaxEntries(1)
	f.requireNoResponse(f.send(0, true, 48))
	require.True(t, f.transfer().unscheduled)
	f.cc.scheduleErr = nil

	armed := time.Now().Add(f.b.config.NonPartialTimeout() + time.Second)
	f.b.CheckExpirations(armed)
	transfer := f.transfer()
	f.b.q1ReceiveMu.Lock()
	owedArmed, expires := transfer.owedArmed, transfer.expires
	f.b.q1ReceiveMu.Unlock()
	require.True(t, owedArmed, "the pass must arm the owed report")
	require.False(t, expires.After(armed.Add(bound)), "the owed window must be bounded")
	require.True(t, expires.After(armed), "the body must be kept for its owed report")
	require.Equal(t, []uint32{1, 2}, f.runMissingReport(0, true))

	f.b.CheckExpirations(expires.Add(time.Second))
	f.b.q1ReceiveMu.Lock()
	kept := len(f.b.q1Receivers)
	f.b.q1ReceiveMu.Unlock()
	require.Zero(t, kept, "the body must release its slot after the bound")
	f.tag = []byte("next")
	f.cc.sent = nil
	f.requireNoResponse(f.send(0, true, 48))
}

// startQ1TestAttemptLocked starts an attempt to schedule the report of
// transfer as scheduleQ1MissingAttempt does before it releases the lock, and
// returns its number. q1ReceiveMu must be held.
func startQ1TestAttemptLocked(transfer *q1ReceiveTransfer) uint64 {
	transfer.reportAttempt++
	if transfer.reportJobs == nil {
		transfer.reportJobs = make(map[uint64]uint64)
	}
	transfer.reportJobs[transfer.reportAttempt] = 0
	return transfer.reportAttempt
}
