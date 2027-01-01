package qblock

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"testing"
	"time"

	"github.com/plgd-dev/go-coap/v3/message"
	"github.com/plgd-dev/go-coap/v3/message/codes"
	"github.com/plgd-dev/go-coap/v3/message/pool"
	"github.com/plgd-dev/go-coap/v3/net/oscore"
	"github.com/stretchr/testify/require"
)

type copyRequestBodySeeker struct {
	reader        *bytes.Reader
	failSeekCall  int
	seekErr       error
	readErr       error
	seekCallCount int
}

func (s *copyRequestBodySeeker) Read(p []byte) (int, error) {
	if s.readErr != nil {
		return 0, s.readErr
	}
	return s.reader.Read(p)
}

func (s *copyRequestBodySeeker) Seek(offset int64, whence int) (int64, error) {
	s.seekCallCount++
	if s.seekCallCount == s.failSeekCall {
		return 0, s.seekErr
	}
	return s.reader.Seek(offset, whence)
}

type budgetedQBlockClient struct {
	*testClient
	baseSize          uint64
	perOptionOverhead uint64
	limit             uint64
	validations       int
}

func (c *budgetedQBlockClient) QBlockDatagramBudget(*pool.Message) (uint64, uint64, uint64, error) {
	return c.baseSize, c.perOptionOverhead, c.limit, nil
}

func (c *budgetedQBlockClient) ValidateQBlockDatagram(*pool.Message) error {
	c.validations++
	return nil
}

func TestBuildRequestPartUsesLargestFittingOptionPrefix(t *testing.T) {
	client := &budgetedQBlockClient{
		testClient:        newTestClient(),
		baseSize:          10,
		perOptionOverhead: 1,
		limit:             17,
	}
	engine := New(client, nil)
	request := client.AcquireMessage(context.Background())
	defer client.ReleaseMessage(request)
	request.SetCode(codes.GET)

	receiver := q2BodyReceiver[*budgetedQBlockClient]{
		b: engine, req: request, szx: SZX16,
	}
	part, added, err := receiver.buildRequestPart([]int64{0, 1, 2}, false, false)
	require.NoError(t, err)
	defer client.ReleaseMessage(part)

	require.Equal(t, 2, added)
	count := 0
	for _, option := range part.Options() {
		if option.ID == message.QBlock2 {
			count++
		}
	}
	require.Equal(t, 2, count)
	require.Equal(t, 1, client.validations, "validate only the selected final request")
}

func TestQBlock2RecoveryRequestUsesAliasAndOmitsObserve(t *testing.T) {
	client := newTestClient()
	engine := New(client, nil)
	request := client.AcquireMessage(context.Background())
	defer client.ReleaseMessage(request)
	request.SetCode(codes.GET)
	request.SetToken(message.Token("observe"))
	request.SetObserve(0)
	require.NoError(t, request.SetRequestTag([]byte("tag")))
	exchange := &qObserveExchange{}
	receiver := q2BodyReceiver[*testClient]{
		b: engine, req: request, exchange: exchange, szx: SZX16, maxSZX: SZX16,
	}

	part, _, err := receiver.buildRequestPart([]int64{0}, false, true)
	require.NoError(t, err)
	defer client.ReleaseMessage(part)
	require.False(t, part.HasOption(message.Observe))
	require.Equal(t, message.Token("recovery"), part.Token())
}

func TestQBlock2RegistrationRequestPreservesObserveAndToken(t *testing.T) {
	client := newTestClient()
	engine := New(client, nil)
	request := client.AcquireMessage(context.Background())
	defer client.ReleaseMessage(request)
	request.SetCode(codes.GET)
	request.SetToken(message.Token("observe"))
	request.SetObserve(0)
	require.NoError(t, request.SetRequestTag([]byte("tag")))
	receiver := q2BodyReceiver[*testClient]{
		b: engine, req: request, exchange: &qObserveExchange{}, szx: SZX16, maxSZX: SZX16,
	}

	part, _, err := receiver.buildRequestPart([]int64{0}, true, false)
	require.NoError(t, err)
	defer client.ReleaseMessage(part)
	require.True(t, part.HasOption(message.Observe))
	require.Equal(t, message.Token("observe"), part.Token())
}

func TestQBlock2AssemblyBudgetIncludesBlockOverhead(t *testing.T) {
	bytesBefore := qRetainedClientBytes.Load()
	client := newTestClient()
	engine := New(client, nil)
	defer engine.CloseQBlockTransfers()

	payload := bytes.Repeat([]byte{'x'}, 16)
	cost := qBlockCost(payload)
	receiver := q2BodyReceiver[*testClient]{
		b:        engine,
		assembly: mustNewAssembly(t, SZX16, 32),
	}

	precharged := qEngineMaxBytes - cost + 1
	require.True(t, engine.qReserveClientBytes(precharged))
	response := pool.NewMessage(context.Background())
	response.SetBody(bytes.NewReader(payload))
	_, _, err := receiver.add(response, 0, true)
	require.ErrorIs(t, err, ErrQBlockTooLarge, "payload must not fit without its per-block overhead")
	require.Zero(t, receiver.retainedBytes)
	require.Empty(t, receiver.assembly.blocks)
	engine.qReleaseClientBytes(precharged)

	complete, duplicate, err := receiver.add(response, 0, true)
	require.NoError(t, err)
	require.False(t, complete)
	require.False(t, duplicate)
	_, duplicate, err = receiver.add(response, 0, true)
	require.NoError(t, err)
	require.True(t, duplicate)
	require.Equal(t, cost, receiver.retainedBytes)
	require.Equal(t, bytesBefore+cost, qRetainedClientBytes.Load())

	engine.qReleaseClientBytes(receiver.retainedBytes)
	receiver.retainedBytes = 0
	client.ReleaseMessage(response)
	require.Equal(t, bytesBefore, qRetainedClientBytes.Load())
}

func mustNewAssembly(t *testing.T, szx SZX, bodySize int64) *Assembly {
	t.Helper()
	assembly, err := NewAssembly(szx, bodySize, DefaultMaxBodySize, MaxTrackedBlocks)
	require.NoError(t, err)
	return assembly
}

func TestQBlock2FetchRecoveryPreservesSelectorBody(t *testing.T) {
	client := newTestClient()
	engine := New(client, nil)
	request := client.AcquireMessage(context.Background())
	defer client.ReleaseMessage(request)
	request.SetCode(codes.FETCH)
	request.SetToken(message.Token("observe"))
	request.SetBody(bytes.NewReader([]byte("selector")))
	receiver := q2BodyReceiver[*testClient]{
		b: engine, req: request, exchange: &qObserveExchange{}, szx: SZX16, maxSZX: SZX16,
	}

	part, _, err := receiver.buildRequestPart([]int64{0}, true, true)
	require.NoError(t, err)
	defer client.ReleaseMessage(part)
	body, err := part.ReadBody()
	require.NoError(t, err)
	require.Equal(t, []byte("selector"), body)
}

type deadlineTransport struct {
	*qTestTransport
	exchange *deadlineExchange
}

func (c *deadlineTransport) OpenQBlockExchange(context.Context, message.Token) (Exchange, error) {
	return c.exchange, nil
}

// TestQBlock2RecoveryResendsOnlyRepeatableRequest checks a Q-Block2 transfer
// whose response never arrives: recovery resends the whole request only when
// it is safe to repeat, and the transfer ends once the retries are exhausted.
func TestQBlock2RecoveryResendsOnlyRepeatableRequest(t *testing.T) {
	tests := []struct {
		name    string
		t       message.Type
		code    codes.Code
		body    string
		options message.Options
		want    bool
	}{
		{name: "CON GET", t: message.Confirmable, code: codes.GET},
		{name: "CON POST", t: message.Confirmable, code: codes.POST},
		{name: "NON POST", t: message.NonConfirmable, code: codes.POST},
		{name: "NON PATCH", t: message.NonConfirmable, code: codes.PATCH},
		{name: "NON unknown code", t: message.NonConfirmable, code: codes.Code(0x1f)},
		{name: "NON GET", t: message.NonConfirmable, code: codes.GET, want: true},
		{name: "NON DELETE", t: message.NonConfirmable, code: codes.DELETE, want: true},
		{name: "NON PUT", t: message.NonConfirmable, code: codes.PUT, want: true},
		{name: "NON iPATCH", t: message.NonConfirmable, code: codes.IPATCH, want: true},
		{name: "NON FETCH", t: message.NonConfirmable, code: codes.FETCH, want: true},
		{name: "NON FETCH with body", t: message.NonConfirmable, code: codes.FETCH, body: "selector", want: true},
		{name: "NON PUT with body", t: message.NonConfirmable, code: codes.PUT, body: "content"},
		{name: "NON iPATCH with body", t: message.NonConfirmable, code: codes.IPATCH, body: "patch"},
		{
			name: "NON GET Observe registration", t: message.NonConfirmable, code: codes.GET,
			options: message.Options{{ID: message.Observe, Value: []byte{}}},
		},
		{
			name: "NON PUT If-Match", t: message.NonConfirmable, code: codes.PUT,
			options: message.Options{{ID: message.IfMatch, Value: []byte("etag")}},
		},
		{
			name: "NON PUT If-None-Match", t: message.NonConfirmable, code: codes.PUT,
			options: message.Options{{ID: message.IfNoneMatch}},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cc := &deadlineTransport{
				qTestTransport: &qTestTransport{testClient: newTestClient(), jobs: make(map[string]qBlockTestJob)},
				exchange:       new(deadlineExchange),
			}
			engine := New(cc, nil)
			defer engine.CloseQBlockTransfers()
			config := DefaultConfig()
			config.NonMaxRetransmit = 2
			require.NoError(t, engine.SetConfig(config))
			request := cc.AcquireMessage(context.Background())
			defer cc.ReleaseMessage(request)
			request.SetType(tt.t)
			request.SetCode(tt.code)
			request.SetToken(message.Token("original"))
			request.ResetOptionsTo(tt.options)
			if tt.body != "" {
				request.SetBody(bytes.NewReader([]byte(tt.body)))
			}

			response, err := engine.DoQBlock2(request, SZX16, nil)
			require.Nil(t, response)
			require.ErrorIs(t, err, ErrQBlockRecoveryExhausted)
			wantSent := 1
			if tt.want {
				wantSent += config.NonMaxRetransmit
			}
			sent := cc.exchange.sent
			require.Len(t, sent, wantSent, "only a request safe to repeat is sent again")
			original := sent[0]
			require.Equal(t, tt.code, original.code)
			require.Equal(t, message.Token("original"), original.token)
			tokens := map[string]bool{string(original.token): true}
			for i, resent := range sent[1:] {
				require.Equal(t, original.code, resent.code, "resend %d keeps the code", i)
				require.Equal(t, original.body, resent.body, "resend %d keeps the body", i)
				require.False(t, resent.observe, "resend %d carries no Observe", i)
				require.False(t, tokens[string(resent.token)], "resend %d has a fresh token", i)
				tokens[string(resent.token)] = true
			}
			if tt.want {
				for i, s := range sent {
					require.Equal(t, tt.body, string(s.body), "send %d carries the request body", i)
				}
			}
		})
	}
}

func TestCopyRequestBodyErrorsAndEmptyBody(t *testing.T) {
	seekErr := errors.New("seek failed")
	readErr := errors.New("read failed")
	for _, test := range []struct {
		name          string
		body          io.ReadSeeker
		wantErr       error
		wantNilCopied bool
	}{
		{name: "nil body", wantNilCopied: true},
		{
			name:    "position seek fails",
			body:    &copyRequestBodySeeker{reader: bytes.NewReader([]byte("body")), failSeekCall: 1, seekErr: seekErr},
			wantErr: seekErr,
		},
		{
			name:    "rewind seek fails",
			body:    &copyRequestBodySeeker{reader: bytes.NewReader([]byte("body")), failSeekCall: 2, seekErr: seekErr},
			wantErr: seekErr,
		},
		{
			name:    "read fails",
			body:    &copyRequestBodySeeker{reader: bytes.NewReader([]byte("body")), readErr: readErr},
			wantErr: readErr,
		},
		{
			name:    "restore seek fails",
			body:    &copyRequestBodySeeker{reader: bytes.NewReader([]byte("body")), failSeekCall: 3, seekErr: seekErr},
			wantErr: seekErr,
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			source := pool.NewMessage(context.Background())
			destination := pool.NewMessage(context.Background())
			if test.body != nil {
				source.SetBody(test.body)
			}

			err := copyRequestBody(source, destination)
			if test.wantErr != nil {
				require.ErrorIs(t, err, test.wantErr)
				return
			}

			require.NoError(t, err)
			if test.wantNilCopied {
				require.Nil(t, destination.Body())
				return
			}
		})
	}
}

func TestQBlockOptionSizeIncrementIncludesFollowingOptions(t *testing.T) {
	request := pool.NewMessage(context.Background())
	request.SetCode(codes.GET)
	request.SetOptionBytes(message.URIHost, []byte("device"))
	request.SetOptionBytes(message.ProxyURI, []byte("coap://proxy/path"))

	baseWireSize, err := encodedOptionsSize(request.Options())
	require.NoError(t, err)
	tailAdjustment, previousID, err := qBlockOptionTailAdjustment(request.Options())
	require.NoError(t, err)

	value, err := EncodeQBlockOption(SZX16, 0, false)
	require.NoError(t, err)
	option, err := newQBlockMessageOption(value)
	require.NoError(t, err)
	optionSize, err := encodedOptionSize(option, previousID)
	require.NoError(t, err)
	request.AddOptionUint32(message.QBlock2, value)
	actualWireSize, err := encodedOptionsSize(request.Options())
	require.NoError(t, err)

	require.Equal(t, int64(actualWireSize-baseWireSize), int64(optionSize)+tailAdjustment)
}

func encodedOptionsSize(options message.Options) (int, error) {
	size, err := options.Marshal(nil)
	if err != nil && !errors.Is(err, message.ErrTooSmall) {
		return 0, err
	}
	return size, nil
}

// TestQBlock2RecoveryEndsOnClosedExchange checks that the Q-Block2 receiver
// ends the transfer when its exchange is closed, without asking again.
func TestQBlock2RecoveryEndsOnClosedExchange(t *testing.T) {
	client := newTestClient()
	engine := New(client, nil)
	request := client.AcquireMessage(context.Background())
	defer client.ReleaseMessage(request)
	request.SetCode(codes.GET)
	request.SetToken(message.Token("request"))
	exchange := &qObserveExchange{}
	receiver := q2BodyReceiver[*testClient]{
		b: engine, req: request, exchange: exchange, szx: SZX16, maxSZX: SZX16,
	}
	_, err := receiveQBlockResponse(request.Context(),
		&contextExchange{receive: func(context.Context) *pool.Message { return nil }}, time.Now().Add(time.Minute))
	require.ErrorIs(t, receiver.recover(err), net.ErrClosed)
	require.Empty(t, exchange.sent)
}

// qClosedObserveExchange returns its messages and then no response and no
// error, as a closed exchange.
type qClosedObserveExchange struct {
	qObserveExchange
}

func (e *qClosedObserveExchange) Receive(ctx context.Context) (*pool.Message, error) {
	if len(e.messages) == 0 {
		return nil, nil //nolint:nilnil // an exchange closed without an error
	}
	return e.qObserveExchange.Receive(ctx)
}

// TestQBlock2ReceiveEndsOnClosedExchange checks a whole Q-Block2 transfer on an
// exchange that returns no response after the first payload: it ends with
// net.ErrClosed without asking for the missing payloads and releases the
// transfer.
func TestQBlock2ReceiveEndsOnClosedExchange(t *testing.T) {
	cc := &qTestTransport{testClient: newTestClient(), jobs: make(map[string]qBlockTestJob)}
	b := New(cc, nil)
	defer b.CloseQBlockTransfers()
	request := pool.NewMessage(context.Background())
	request.SetCode(codes.GET)
	request.SetType(message.NonConfirmable)
	request.SetToken([]byte("request"))
	exchange := &qClosedObserveExchange{}

	response, err := b.ReceiveQBlock2(request, SZX16, exchange, qObservePayload(t, SZX16, 0, 48, 1, nil))
	require.ErrorIs(t, err, net.ErrClosed)
	require.Nil(t, response)
	require.Empty(t, exchange.sent)
	require.Zero(t, b.qRetainedClientBytes.Load())
	require.Zero(t, b.qRetainedClientTransfers.Load())
}

func newUnprotectedQ2Error(t *testing.T, qBlock2 bool) *pool.Message {
	t.Helper()
	return newUnprotectedQ2ErrorWithCode(t, qBlock2, codes.Unauthorized)
}

func newUnprotectedQ2ErrorWithCode(t *testing.T, qBlock2 bool, code codes.Code) *pool.Message {
	t.Helper()
	var forged *pool.Message
	if qBlock2 {
		forged = qObservePayload(t, SZX16, 1, 48, 3, nil)
		forged.SetToken([]byte("observe"))
	} else {
		forged = pool.NewMessage(context.Background())
		forged.SetToken([]byte("observe"))
		forged.SetType(message.NonConfirmable)
	}
	forged.SetCode(code)
	forged.SetContext(oscore.ContextWithUnprotectedProcessingError(context.Background()))
	return forged
}

// An unprotected OSCORE error that arrives between the payloads of a body,
// with or without a Q-Block2 option, is neither a payload nor the end of the
// body: the body is completed from the authentic payloads.
func TestQBlock2UnprotectedErrorDoesNotDisturbBody(t *testing.T) {
	for _, qBlock2 := range []bool{false, true} {
		t.Run(fmt.Sprintf("qblock2=%t", qBlock2), func(t *testing.T) {
			cc := &qTestTransport{testClient: newTestClient(), jobs: make(map[string]qBlockTestJob)}
			b := New(cc, nil)
			defer b.CloseQBlockTransfers()
			request := pool.NewMessage(context.Background())
			request.SetCode(codes.GET)
			request.SetType(message.NonConfirmable)
			request.SetToken([]byte("observe"))
			request.SetObserve(0)
			sequence := uint32(10)
			exchange := &qObserveExchange{messages: []*pool.Message{
				newUnprotectedQ2Error(t, qBlock2),
				qObservePayload(t, SZX16, 1, 48, 1, &sequence),
				qObservePayload(t, SZX16, 2, 48, 1, &sequence),
			}}

			response, err := b.ReceiveQBlock2(request, SZX16, exchange, qObservePayload(t, SZX16, 0, 48, 1, &sequence))
			require.NoError(t, err)
			defer cc.ReleaseMessage(response)
			require.Equal(t, codes.Content, response.Code())
			require.False(t, oscore.IsUnprotectedError(response.Context()))
			body, err := response.ReadBody()
			require.NoError(t, err)
			require.Equal(t, bytes.Repeat([]byte{1}, 48), body)
		})
	}
}

// Before any payload of the body, an unprotected OSCORE error answers the
// request, whatever its code: the transfer returns it, still marked, for the
// caller to handle.
func TestQBlock2ReceiveReturnsUnprotectedErrorMarked(t *testing.T) {
	for _, code := range []codes.Code{codes.BadRequest, codes.Unauthorized, codes.BadOption} {
		for _, variant := range []struct{ observe, qBlock2 bool }{{false, false}, {false, true}, {true, false}, {true, true}} {
			qBlock2 := variant.qBlock2
			t.Run(fmt.Sprintf("%v/observe=%t/qblock2=%t", code, variant.observe, qBlock2), func(t *testing.T) {
				cc := &qTestTransport{testClient: newTestClient(), jobs: make(map[string]qBlockTestJob)}
				b := New(cc, nil)
				defer b.CloseQBlockTransfers()
				request := pool.NewMessage(context.Background())
				request.SetCode(codes.GET)
				request.SetType(message.NonConfirmable)
				request.SetToken([]byte("observe"))
				if variant.observe {
					request.SetObserve(0)
				}
				exchange := &qObserveExchange{messages: []*pool.Message{newUnprotectedQ2ErrorWithCode(t, qBlock2, code)}}

				response, err := b.ReceiveQBlock2(request, SZX16, exchange, nil)
				require.NoError(t, err)
				defer cc.ReleaseMessage(response)
				require.Equal(t, code, response.Code())
				require.Equal(t, message.Token("observe"), response.Token())
				require.True(t, oscore.IsUnprotectedProcessingError(response.Context()),
					"the unprotected-error mark must survive the transfer")
			})
		}
	}
}

// q2DeadlineExchange returns its messages and then context.Canceled, and
// records the deadline of each wait.
type q2DeadlineExchange struct {
	qObserveExchange
	deadlines []time.Time
}

func (e *q2DeadlineExchange) Receive(ctx context.Context) (*pool.Message, error) {
	deadline, _ := ctx.Deadline()
	e.deadlines = append(e.deadlines, deadline)
	if len(e.messages) == 0 {
		return nil, context.Canceled
	}
	return e.qObserveExchange.Receive(ctx)
}

// An ignored unprotected OSCORE error does not restart the wait for the
// missing payloads: the next wait keeps its deadline, so their recovery is
// not put off.
func TestQBlock2UnprotectedErrorKeepsReceiveDeadline(t *testing.T) {
	cc := &qTestTransport{testClient: newTestClient(), jobs: make(map[string]qBlockTestJob)}
	b := New(cc, nil)
	defer b.CloseQBlockTransfers()
	request := pool.NewMessage(context.Background())
	request.SetCode(codes.GET)
	request.SetType(message.NonConfirmable)
	request.SetToken([]byte("observe"))
	request.SetObserve(0)
	sequence := uint32(10)
	// NUM1 is lost: NUM2, then the error.
	exchange := &q2DeadlineExchange{qObserveExchange: qObserveExchange{messages: []*pool.Message{
		qObservePayload(t, SZX16, 2, 48, 1, &sequence),
		newUnprotectedQ2Error(t, true),
	}}}

	_, err := b.ReceiveQBlock2(request, SZX16, exchange, qObservePayload(t, SZX16, 0, 48, 1, &sequence))
	require.ErrorIs(t, err, context.Canceled)
	require.Len(t, exchange.deadlines, 3)
	require.False(t, exchange.deadlines[1].IsZero())
	require.Equal(t, exchange.deadlines[1], exchange.deadlines[2],
		"the wait after an ignored error must keep the deadline of the wait that received it")
}

// q2QueuedErrorsExchange returns its messages as a queue does, also after the
// deadline of the wait: it waits for the deadline before it returns the
// first unprotected error. It records how many messages were still queued
// when a request was sent, and returns context.Canceled once it is empty.
type q2QueuedErrorsExchange struct {
	qObserveExchange
	waited          bool
	queuedAtRequest []int
}

func (e *q2QueuedErrorsExchange) Send(request *pool.Message) error {
	e.queuedAtRequest = append(e.queuedAtRequest, len(e.messages))
	return e.qObserveExchange.Send(request)
}

func (e *q2QueuedErrorsExchange) Receive(ctx context.Context) (*pool.Message, error) {
	if len(e.messages) == 0 {
		return nil, context.Canceled
	}
	if !e.waited && oscore.IsUnprotectedError(e.messages[0].Context()) {
		e.waited = true
		<-ctx.Done()
	}
	response := e.messages[0]
	e.messages = e.messages[1:]
	return response, nil
}

// Once the wait for the missing payloads has expired, an ignored unprotected
// error does not put off their recovery, also when more of them are queued.
func TestQBlock2QueuedUnprotectedErrorsDoNotPutOffRecovery(t *testing.T) {
	cc := &qTestTransport{testClient: newTestClient(), jobs: make(map[string]qBlockTestJob)}
	b := New(cc, nil)
	defer b.CloseQBlockTransfers()
	config := DefaultConfig()
	config.NonTimeout = time.Millisecond
	config.NonReceiveTimeout = config.NonTimeout + config.NonTimeout/2 + time.Second
	require.NoError(t, b.SetConfig(config))
	request := pool.NewMessage(context.Background())
	request.SetCode(codes.GET)
	request.SetType(message.NonConfirmable)
	request.SetToken([]byte("observe"))
	request.SetObserve(0)
	sequence := uint32(10)
	// NUM1 is lost: NUM2, then errors that stay queued past the deadline.
	messages := make([]*pool.Message, 0, 5)
	messages = append(messages, qObservePayload(t, SZX16, 2, 48, 1, &sequence))
	for range 4 {
		messages = append(messages, newUnprotectedQ2Error(t, true))
	}
	exchange := &q2QueuedErrorsExchange{qObserveExchange: qObserveExchange{messages: messages}}

	_, err := b.ReceiveQBlock2(request, SZX16, exchange, qObservePayload(t, SZX16, 0, 48, 1, &sequence))
	require.ErrorIs(t, err, context.Canceled)
	require.NotEmpty(t, exchange.queuedAtRequest, "the missing payload must be requested")
	require.Equal(t, 3, exchange.queuedAtRequest[0],
		"recovery must start once the deadline expired, not once the queue is empty")
	option, err := EncodeQBlockOption(SZX16, 1, false)
	require.NoError(t, err)
	require.Contains(t, exchange.sent, option, "the request must ask for the missing payload")
}
