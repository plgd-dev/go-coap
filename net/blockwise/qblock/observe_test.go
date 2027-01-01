package qblock

import (
	"bytes"
	"context"
	"io"
	"strconv"
	"testing"
	"time"

	"github.com/plgd-dev/go-coap/v3/message"
	"github.com/plgd-dev/go-coap/v3/message/codes"
	"github.com/plgd-dev/go-coap/v3/message/pool"
	"github.com/stretchr/testify/require"
)

type qObserveExchange struct {
	messages []*pool.Message
	cancel   context.CancelFunc
	sent     []uint32
}

type qRecoveryOptionsExchange struct {
	qObserveExchange
	options []uint32
}

func (e *qRecoveryOptionsExchange) Send(request *pool.Message) error {
	for _, option := range request.Options() {
		if option.ID != message.QBlock2 {
			continue
		}
		value, _, err := message.DecodeUint32(option.Value)
		if err != nil {
			return err
		}
		e.options = append(e.options, value)
	}
	return nil
}

func (*qObserveExchange) NewToken() (message.Token, error) { return []byte("recovery"), nil }
func (e *qObserveExchange) Send(request *pool.Message) error {
	value, err := request.GetOptionUint32(message.QBlock2)
	if err != nil {
		return err
	}
	e.sent = append(e.sent, value)
	return nil
}
func (*qObserveExchange) Close() {}
func (e *qObserveExchange) Receive(ctx context.Context) (*pool.Message, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if len(e.messages) == 0 {
		if e.cancel != nil {
			e.cancel()
		}
		return nil, context.Canceled
	}
	response := e.messages[0]
	e.messages = e.messages[1:]
	return response, nil
}

func TestQBlockConfirmableRecoveryResumesBody(t *testing.T) {
	cc := &qTestTransport{testClient: newTestClient(), jobs: make(map[string]qBlockTestJob)}
	b := New(cc, nil)
	defer b.CloseQBlockTransfers()
	req := pool.NewMessage(context.Background())
	req.SetCode(codes.GET)
	req.SetToken([]byte("original"))
	req.SetType(message.Confirmable)
	assembly, err := NewAssembly(SZX16, 321, 1024, 100)
	require.NoError(t, err)
	for num := int64(0); num < b.config.MaxPayloads; num++ {
		_, _, err = assembly.Add(num, true, bytes.Repeat([]byte{7}, 16))
		require.NoError(t, err)
	}
	exchange := new(qObserveExchange)
	receiver := q2BodyReceiver[*qTestTransport]{
		b: b, req: req, exchange: exchange, assembly: assembly, szx: SZX16, maxSZX: SZX16,
		requestedSet: 0, retries: 1, sentRequests: 1,
	}
	require.NoError(t, receiver.advance(9))
	require.Len(t, exchange.sent, 1)
	szx, num, more, err := DecodeQBlockOption(exchange.sent[0])
	require.NoError(t, err)
	require.Equal(t, SZX16, szx)
	require.EqualValues(t, 10, num)
	require.True(t, more, "resume the body, not another isolated missing-payload request")
	require.Zero(t, receiver.retries)
	require.EqualValues(t, -1, receiver.requestedSet)
	require.NoError(t, receiver.advance(9))
	require.Len(t, exchange.sent, 1, "duplicate progress cannot repeat a completed-set continuation")
}

func TestQBlockNonConfirmableRecoveryRequestsOnlyMissingBlocks(t *testing.T) {
	cc := &qTestTransport{testClient: newTestClient(), jobs: make(map[string]qBlockTestJob)}
	b := New(cc, nil)
	b.config.MaxPayloads = 3
	defer b.CloseQBlockTransfers()
	req := pool.NewMessage(context.Background())
	req.SetCode(codes.GET)
	req.SetToken([]byte("original"))
	req.SetType(message.NonConfirmable)
	assembly, err := NewAssembly(SZX16, 160, 1024, 100)
	require.NoError(t, err)
	exchange := new(qRecoveryOptionsExchange)
	receiver := q2BodyReceiver[*qTestTransport]{
		b: b, req: req, exchange: exchange, assembly: assembly, szx: SZX16, maxSZX: SZX16,
		requestedSet: -1,
	}
	for _, step := range []struct {
		arrivals []int64
		missing  int64
	}{
		{[]int64{0, 2, 3}, 1},
		{[]int64{5, 6}, 4},
		{[]int64{8, 9}, 7},
	} {
		for _, num := range step.arrivals {
			_, _, err := assembly.Add(num, num != 9, bytes.Repeat([]byte{7}, 16))
			require.NoError(t, err)
			require.NoError(t, receiver.advance(num))
		}
		require.Len(t, exchange.options, 1)
		szx, num, more, err := DecodeQBlockOption(exchange.options[0])
		require.NoError(t, err)
		require.Equal(t, SZX16, szx)
		require.Equal(t, step.missing, num)
		require.False(t, more, "recovery must request only the missing payload")
		exchange.options = nil
		_, _, err = assembly.Add(step.missing, true, bytes.Repeat([]byte{7}, 16))
		require.NoError(t, err)
		require.NoError(t, receiver.advance(step.missing))
		require.Empty(t, exchange.options)
	}
	require.True(t, assembly.Complete())
}

func qObservePayload(t *testing.T, szx SZX, num int64, size int, value byte, sequence *uint32) *pool.Message {
	t.Helper()
	response := pool.NewMessage(context.Background())
	response.SetCode(codes.Content)
	response.SetToken([]byte("observe"))
	if sequence == nil {
		response.SetToken([]byte("recovery"))
	}
	response.SetType(message.NonConfirmable)
	more := (num+1)*szx.Size() < int64(size)
	option, err := EncodeQBlockOption(szx, num, more)
	require.NoError(t, err)
	response.SetOptionUint32(message.QBlock2, option)
	response.SetOptionUint32(message.Size2, uint32(size))
	response.SetOptionBytes(message.ETag, []byte{value})
	if sequence != nil {
		response.SetObserve(*sequence)
	}
	response.SetBody(bytes.NewReader(bytes.Repeat([]byte{value}, int(min(szx.Size(), int64(size)-num*szx.Size())))))
	return response
}

type qSendHookExchange struct {
	qObserveExchange
	onSend func()
}

func (e *qSendHookExchange) Send(request *pool.Message) error {
	e.onSend()
	return e.qObserveExchange.Send(request)
}

// The peer decides how long a request for blocks waits for its ACK, so the
// payload that triggered it must be empty by the time the request is sent.
func TestQBlockPayloadOptionsAreNotKeptWhileRequestingBlocks(t *testing.T) {
	b := New(newTestClient(), nil)
	req := pool.NewMessage(context.Background())
	req.SetCode(codes.GET)
	req.SetToken([]byte("observe"))
	req.SetObserve(0)
	sequence := uint32(1)
	payload := qObservePayload(t, SZX16, 20, 640, 1, &sequence)
	exchange := &qSendHookExchange{onSend: func() { require.Empty(t, payload.Options()) }}
	receiver := q2BodyReceiver[*testClient]{b: b, req: req, exchange: exchange, szx: SZX16, maxSZX: SZX16, requestedSet: -1}
	defer func() { b.qReleaseClientBytes(receiver.retainedBytes) }()
	_, done, err := receiver.handleReceived(payload, nil)
	require.NoError(t, err)
	require.False(t, done)
	require.Len(t, exchange.sent, 1)
}

func TestQBlockObservePartialReplacement(t *testing.T) {
	bytesBefore, transfersBefore := qRetainedClientBytes.Load(), qRetainedClientTransfers.Load()
	cc := &qTestTransport{testClient: newTestClient(), jobs: make(map[string]qBlockTestJob)}
	b := New(cc, nil)
	defer b.CloseQBlockTransfers()
	req := pool.NewMessage(context.Background())
	req.SetCode(codes.GET)
	req.SetToken([]byte("observe"))
	req.SetType(message.Confirmable)
	req.SetObserve(0)
	oldSequence, newSequence := uint32(10), uint32(11)
	exchange := &qObserveExchange{messages: []*pool.Message{
		qObservePayload(t, SZX16, 1, 48, 2, &newSequence),
		qObservePayload(t, SZX16, 1, 32, 1, &oldSequence),
		qObservePayload(t, SZX16, 0, 48, 2, &newSequence),
		qObservePayload(t, SZX16, 2, 48, 2, nil),
	}}
	response, err := b.ReceiveQBlock2(req, SZX16, exchange, qObservePayload(t, SZX16, 0, 32, 1, &oldSequence))
	require.NoError(t, err)
	defer cc.ReleaseMessage(response)
	body, err := response.ReadBody()
	require.NoError(t, err)
	require.Equal(t, bytes.Repeat([]byte{2}, 48), body)
	sequence, err := response.Observe()
	require.NoError(t, err)
	require.Equal(t, newSequence, sequence, "a recovery's omitted Observe must not lose notification ordering")
	require.Equal(t, bytesBefore, qRetainedClientBytes.Load())
	require.Equal(t, transfersBefore, qRetainedClientTransfers.Load())
}

type qAliasExchange struct {
	qObserveExchange
	aliases [][]byte
	retired [][][]byte
	kept    []message.Token
}

func (e *qAliasExchange) NewToken() (message.Token, error) {
	token := []byte("recovery" + strconv.Itoa(len(e.aliases)))
	e.aliases = append(e.aliases, token)
	return token, nil
}

func (e *qAliasExchange) RetireAliases(token message.Token) {
	e.retired = append(e.retired, e.aliases)
	e.aliases = nil
	e.kept = append(e.kept, token)
}

func TestQBlockObserveReplacementRetiresRecoveryTokens(t *testing.T) {
	cc := &qTestTransport{testClient: newTestClient(), jobs: make(map[string]qBlockTestJob)}
	b := New(cc, nil)
	defer b.CloseQBlockTransfers()
	req := pool.NewMessage(context.Background())
	req.SetCode(codes.GET)
	req.SetToken([]byte("observe"))
	req.SetType(message.NonConfirmable)
	req.SetObserve(0)
	const replacements = 20
	maxPayloads := b.config.MaxPayloads
	size := int(3*maxPayloads+2) * 16
	sequence := uint32(10)
	exchange := new(qAliasExchange)
	// Each representation completes its first set, which asks for the next
	// one, and skips to the third set, which asks for the missing second one:
	// two recovery tokens before the next representation replaces it.
	var initial *pool.Message
	representation := func(etag byte) {
		sequence++
		for num := range maxPayloads {
			payload := qObservePayload(t, SZX16, num, size, etag, &sequence)
			if initial == nil {
				initial = payload
				continue
			}
			exchange.messages = append(exchange.messages, payload)
		}
		exchange.messages = append(exchange.messages,
			qObservePayload(t, SZX16, 2*maxPayloads+1, size, etag, &sequence))
	}
	representation(1)
	for i := range replacements {
		representation(byte(2 + i))
	}
	_, err := b.ReceiveQBlock2(req, SZX16, exchange, initial)
	require.ErrorIs(t, err, context.Canceled)
	require.Len(t, exchange.kept, replacements)
	for i, token := range exchange.kept {
		require.Equal(t, message.Token("observe"), token)
		require.Len(t, exchange.retired[i], 2, "replacement %d", i)
	}
	require.Len(t, exchange.aliases, 2)
}

// An error response without Q-Block2 on a token the receiver did not send a
// request with during a partial body answers no request for blocks of that
// body: it is ignored, and the notification is completed.
func TestQBlockObserveResponseOnUnknownTokenDuringPartialBody(t *testing.T) {
	bytesBefore, transfersBefore := qRetainedClientBytes.Load(), qRetainedClientTransfers.Load()
	cc := &qTestTransport{testClient: newTestClient(), jobs: make(map[string]qBlockTestJob)}
	b := New(cc, nil)
	defer b.CloseQBlockTransfers()
	req := pool.NewMessage(context.Background())
	req.SetCode(codes.GET)
	req.SetToken([]byte("observe"))
	req.SetObserve(0)
	sequence := uint32(10)
	unknown := pool.NewMessage(context.Background())
	unknown.SetCode(codes.NotFound)
	unknown.SetToken([]byte("recovery"))
	exchange := &qObserveExchange{messages: []*pool.Message{
		unknown,
		qObservePayload(t, SZX16, 1, 48, 1, &sequence),
		qObservePayload(t, SZX16, 2, 48, 1, &sequence),
	}}

	response, err := b.ReceiveQBlock2(req, SZX16, exchange,
		qObservePayload(t, SZX16, 0, 48, 1, &sequence))
	require.NoError(t, err)
	defer cc.ReleaseMessage(response)
	require.Equal(t, codes.Content, response.Code())
	body, err := response.ReadBody()
	require.NoError(t, err)
	require.Equal(t, bytes.Repeat([]byte{1}, 48), body)
	require.Equal(t, bytesBefore, qRetainedClientBytes.Load())
	require.Equal(t, transfersBefore, qRetainedClientTransfers.Load())
}

// A refusal, whatever its code, of a request for blocks of the old body that
// arrives after a shorter notification has replaced it neither gives up the
// new notification nor ends the observation: the request tokens of the old
// body are no longer those of the body being received.
func TestQBlockObserveRefusedBlockRequestKeepsObservation(t *testing.T) {
	for _, code := range qRefusalCodes {
		t.Run(code.String(), func(t *testing.T) {
			bytesBefore, transfersBefore := qRetainedClientBytes.Load(), qRetainedClientTransfers.Load()
			cc := newQReleaseTracker()
			b := New(cc, nil)
			defer b.CloseQBlockTransfers()
			req := qRefusalObserveRequest()
			oldSequence, newSequence := uint32(10), uint32(11)
			exchange := &qRefusalExchange{t: t, steps: []qRefusalStep{
				{timeout: true}, // r1 asks for NUM 1 and 2 of the old body
				{msg: qObservePayload(t, SZX16, 0, 32, 2, &newSequence)},
				{refuse: code, refuseRequest: 1},
				{msg: qObservePayload(t, SZX16, 1, 32, 2, &newSequence)},
			}}

			response, err := b.ReceiveQBlock2(req, SZX16, exchange,
				qObservePayload(t, SZX16, 0, 48, 1, &oldSequence))
			require.NoError(t, err)
			defer cc.ReleaseMessage(response)
			require.Equal(t, []message.Token{message.Token("r1")}, exchange.sent,
				"the refused request was sent for the old body")
			require.Equal(t, codes.Content, response.Code(), "a refused block request is not a notification")
			body, err := response.ReadBody()
			require.NoError(t, err)
			require.Equal(t, bytes.Repeat([]byte{2}, 32), body)
			sequence, err := response.Observe()
			require.NoError(t, err)
			require.Equal(t, newSequence, sequence)
			cc.requireRefusalsReleased(t, exchange)
			require.Equal(t, bytesBefore, qRetainedClientBytes.Load())
			require.Equal(t, transfersBefore, qRetainedClientTransfers.Load())
		})
	}
}

func TestQBlockObserveZeroMaxAgeAllowsMultiblockBody(t *testing.T) {
	bytesBefore, transfersBefore := qRetainedClientBytes.Load(), qRetainedClientTransfers.Load()
	cc := &qTestTransport{testClient: newTestClient(), jobs: make(map[string]qBlockTestJob)}
	b := New(cc, nil)
	defer b.CloseQBlockTransfers()
	req := pool.NewMessage(context.Background())
	req.SetCode(codes.GET)
	req.SetToken([]byte("observe"))
	req.SetObserve(0)
	sequence := uint32(10)
	first := qObservePayload(t, SZX16, 0, 48, 1, &sequence)
	first.SetOptionUint32(message.MaxAge, 0)
	exchange := &qObserveExchange{messages: []*pool.Message{
		qObservePayload(t, SZX16, 1, 48, 1, nil),
		qObservePayload(t, SZX16, 2, 48, 1, nil),
	}}

	response, err := b.ReceiveQBlock2(req, SZX16, exchange, first)
	require.NoError(t, err)
	defer cc.ReleaseMessage(response)
	body, err := response.ReadBody()
	require.NoError(t, err)
	require.Equal(t, bytes.Repeat([]byte{1}, 48), body)
	require.Equal(t, bytesBefore, qRetainedClientBytes.Load())
	require.Equal(t, transfersBefore, qRetainedClientTransfers.Load())
}

func TestQBlockObservePartialCancellationBudget(t *testing.T) {
	bytesBefore, transfersBefore := qRetainedClientBytes.Load(), qRetainedClientTransfers.Load()
	cc := &qTestTransport{testClient: newTestClient(), jobs: make(map[string]qBlockTestJob)}
	b := New(cc, nil)
	defer b.CloseQBlockTransfers()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	req := pool.NewMessage(ctx)
	req.SetCode(codes.GET)
	req.SetToken([]byte("observe"))
	req.SetObserve(0)
	sequence := uint32(10)
	exchange := &qObserveExchange{cancel: cancel}
	response, err := b.ReceiveQBlock2(req, SZX1024, exchange,
		qObservePayload(t, SZX1024, 0, 1<<20, 1, &sequence))
	require.Nil(t, response)
	require.ErrorIs(t, err, context.Canceled)
	require.Equal(t, bytesBefore, qRetainedClientBytes.Load())
	require.Equal(t, transfersBefore, qRetainedClientTransfers.Load())
}

func TestQBlockAssemblyRetainedPayloadBudget(t *testing.T) {
	const bodySize = 1 << 20
	for _, szx := range []SZX{SZX16, SZX128, SZX1024} {
		t.Run(strconv.FormatInt(szx.Size(), 10), func(t *testing.T) {
			assembly, err := NewAssembly(szx, bodySize, bodySize, 65536)
			require.NoError(t, err)
			payload := bytes.Repeat([]byte{3}, int(szx.Size()))
			count := int64(bodySize) / szx.Size()
			for num := count - 1; num >= 0; num-- {
				_, duplicate, addErr := assembly.Add(num, num != count-1, payload)
				require.NoError(t, addErr)
				require.False(t, duplicate)
				_, duplicate, addErr = assembly.Add(num, num != count-1, payload)
				require.NoError(t, addErr)
				require.True(t, duplicate)
			}
			var capacity int
			for _, block := range assembly.blocks {
				capacity += cap(block)
			}
			require.LessOrEqual(t, capacity, bodySize*110/100+64<<10,
				"retained payload capacity excludes explicit sparse map/slice metadata")
			reader, err := assembly.ReadSeeker()
			require.NoError(t, err)
			sparse, ok := reader.(*qSparseReader)
			require.True(t, ok, "completion must not materialize a second contiguous body")
			for num, block := range assembly.blocks {
				require.Same(t, &block[0], &sparse.blocks[num][0])
			}
			read, err := io.Copy(io.Discard, reader)
			require.NoError(t, err)
			require.EqualValues(t, bodySize, read)
		})
	}
}

func qTestRegisteredObservation(t *testing.T, engine *Engine[*qTestTransport]) *qObservation {
	t.Helper()
	const token = "observe"
	request := pool.NewMessage(context.Background())
	request.SetCode(codes.GET)
	request.SetType(message.Confirmable)
	request.SetToken([]byte(token))
	require.NoError(t, request.SetPath("/sensor"))
	request.SetObserve(0)
	require.NoError(t, engine.registerQObservation(request, nil, SZX16, nil))
	generation := engine.qObservations[qObservationKey([]byte(token), nil)]
	require.NotNil(t, generation)
	return generation
}

func qTestNotification(sequence *uint32, size int) *pool.Message {
	response := pool.NewMessage(context.Background())
	response.SetCode(codes.Content)
	response.SetType(message.Confirmable)
	response.SetToken([]byte("observe"))
	if sequence != nil {
		response.SetObserve(*sequence)
	}
	response.SetBody(bytes.NewReader(bytes.Repeat([]byte{1}, size)))
	return response
}

func TestQBlockNotificationSlotLifecycle(t *testing.T) {
	bytesBefore, transfersBefore := qRetainedBytes.Load(), qRetainedTransfers.Load()
	observationsBefore := qRetainedObservations.Load()
	transport := &qTestTransport{testClient: newTestClient(), jobs: make(map[string]qBlockTestJob)}
	engine := New(transport, nil)
	defer engine.CloseQBlockTransfers()

	generation := qTestRegisteredObservation(t, engine)
	firstSequence := uint32(1)
	handled, err := engine.WriteNotification(qTestNotification(&firstSequence, 10), nil)
	require.NoError(t, err)
	require.True(t, handled)
	require.Equal(t, transfersBefore, qRetainedTransfers.Load(),
		"an observation and its retained body take no transfer slot")
	require.Equal(t, observationsBefore+1, qRetainedObservations.Load(),
		"the retained body shares the registered observation's slot")
	require.True(t, engine.q2Senders[generation.key].observationSlot)

	secondSequence := uint32(2)
	handled, err = engine.WriteNotification(qTestNotification(&secondSequence, 10), nil)
	require.NoError(t, err)
	require.True(t, handled)
	require.Equal(t, transfersBefore, qRetainedTransfers.Load())
	require.Equal(t, observationsBefore+1, qRetainedObservations.Load(),
		"replacing a body must not consume another slot")
	require.Equal(t, int64(10), engine.q2SendBytes)

	engine.CheckExpirations(time.Now().Add(time.Hour))
	require.Equal(t, bytesBefore, qRetainedBytes.Load())
	require.Equal(t, observationsBefore+1, qRetainedObservations.Load(),
		"expiring the body must not release the active observation's slot")
	processTransfers := int64(qProcessMaxTransfers) - qRetainedTransfers.Load()
	engineTransfers := int64(qEngineMaxTransfers) - engine.qRetainedTransfers.Load()
	qRetainedTransfers.Add(processTransfers)
	engine.qRetainedTransfers.Add(engineTransfers)
	func() {
		defer qRetainedTransfers.Add(-processTransfers)
		defer engine.qRetainedTransfers.Add(-engineTransfers)
		thirdSequence := uint32(3)
		handled, err = engine.WriteNotification(qTestNotification(&thirdSequence, 10), nil)
		require.NoError(t, err)
		require.True(t, handled, "a notification needs no transfer slot, also after its body expires")
	}()
	require.Equal(t, transfersBefore, qRetainedTransfers.Load())
	require.Equal(t, observationsBefore+1, qRetainedObservations.Load())

	engine.CancelQBlockObservation([]byte("observe"), nil)
	require.Equal(t, bytesBefore, qRetainedBytes.Load())
	require.Equal(t, transfersBefore, qRetainedTransfers.Load())
	require.Equal(t, observationsBefore, qRetainedObservations.Load())

	generation = qTestRegisteredObservation(t, engine)
	handled, err = engine.WriteNotification(qTestNotification(&firstSequence, 10), nil)
	require.NoError(t, err)
	require.True(t, handled)
	handled, err = engine.WriteNotification(qTestNotification(nil, 10), nil)
	require.NoError(t, err)
	require.True(t, handled)
	require.Empty(t, engine.qObservations)
	terminal := engine.q2Senders[generation.key]
	require.False(t, terminal.observationSlot)
	require.True(t, terminal.heldObservationSlot, "the terminal body inherits the slot after its observation ends")
	require.Equal(t, transfersBefore, qRetainedTransfers.Load())
	require.Equal(t, observationsBefore+1, qRetainedObservations.Load())

	engine.CheckExpirations(time.Now().Add(time.Hour))
	require.Equal(t, bytesBefore, qRetainedBytes.Load())
	require.Equal(t, transfersBefore, qRetainedTransfers.Load())
	require.Equal(t, observationsBefore, qRetainedObservations.Load())
	engine.CloseQBlockTransfers()
	require.Equal(t, bytesBefore, qRetainedBytes.Load())
	require.Equal(t, transfersBefore, qRetainedTransfers.Load())
	require.Equal(t, observationsBefore, qRetainedObservations.Load())
}

func TestQBlockNotificationReplacementSurvivesFullBudgets(t *testing.T) {
	bytesBefore, transfersBefore := qRetainedBytes.Load(), qRetainedTransfers.Load()
	transport := &qTestTransport{testClient: newTestClient(), jobs: make(map[string]qBlockTestJob)}
	engine := New(transport, nil)
	defer engine.CloseQBlockTransfers()
	generation := qTestRegisteredObservation(t, engine)
	sequence := uint32(1)
	handled, err := engine.WriteNotification(qTestNotification(&sequence, qTestSlotBytes+10), nil)
	require.NoError(t, err)
	require.True(t, handled)
	old := engine.q2Senders[generation.key]

	processBytes := int64(qProcessMaxBytes) - qRetainedBytes.Load()
	engineBytes := int64(qEngineMaxBytes) - engine.qRetainedBytes.Load()
	processTransfers := int64(qProcessMaxTransfers) - qRetainedTransfers.Load()
	engineTransfers := int64(qEngineMaxTransfers) - engine.qRetainedTransfers.Load()
	qRetainedBytes.Add(processBytes)
	engine.qRetainedBytes.Add(engineBytes)
	qRetainedTransfers.Add(processTransfers)
	engine.qRetainedTransfers.Add(engineTransfers)
	func() {
		defer qRetainedBytes.Add(-processBytes)
		defer engine.qRetainedBytes.Add(-engineBytes)
		defer qRetainedTransfers.Add(-processTransfers)
		defer engine.qRetainedTransfers.Add(-engineTransfers)

		largerSequence := uint32(2)
		handled, err = engine.WriteNotification(qTestNotification(&largerSequence, qTestSlotBytes+11), nil)
		require.True(t, handled)
		require.ErrorIs(t, err, ErrQBlockTooLarge,
			"replacements may grow only when the additional retained bytes fit the budgets")
		require.Same(t, old, engine.q2Senders[generation.key],
			"an over-budget replacement must leave the previous body available")

		handled, err = engine.WriteNotification(qTestNotification(&largerSequence, qTestSlotBytes+10), nil)
		require.NoError(t, err)
		require.True(t, handled,
			"same-sized notification replacements should reuse the old body's byte budget")
		require.NotSame(t, old, engine.q2Senders[generation.key])
		require.True(t, engine.q2Senders[generation.key].observationSlot)
		require.Equal(t, int64(qTestSlotBytes+10), engine.q2SendBytes)

		thirdSequence := uint32(3)
		handled, err = engine.WriteNotification(qTestNotification(&thirdSequence, qTestSlotBytes+5), nil)
		require.NoError(t, err)
		require.True(t, handled)
		require.Equal(t, int64(qTestSlotBytes+5), engine.q2SendBytes)
	}()

	require.Equal(t, bytesBefore+5, qRetainedBytes.Load())
	require.Equal(t, transfersBefore, qRetainedTransfers.Load())
	require.Equal(t, int64(1), engine.qRetainedObservations.Load())
	engine.CloseQBlockTransfers()
	require.Equal(t, bytesBefore, qRetainedBytes.Load())
	require.Equal(t, transfersBefore, qRetainedTransfers.Load())
}

type qCancelingReader struct {
	*bytes.Reader
	onRead func()
}

func (r *qCancelingReader) Read(p []byte) (int, error) {
	if r.onRead != nil {
		onRead := r.onRead
		r.onRead = nil
		onRead()
	}
	return r.Reader.Read(p)
}

func TestQBlockNotificationReplacementReadsBodyWithoutLock(t *testing.T) {
	bytesBefore, transfersBefore := qRetainedBytes.Load(), qRetainedTransfers.Load()
	transport := &qTestTransport{testClient: newTestClient(), jobs: make(map[string]qBlockTestJob)}
	engine := New(transport, nil)
	defer engine.CloseQBlockTransfers()
	qTestRegisteredObservation(t, engine)
	sequence := uint32(1)
	handled, err := engine.WriteNotification(qTestNotification(&sequence, 10), nil)
	require.NoError(t, err)
	require.True(t, handled)

	processBytes := int64(qProcessMaxBytes) - qRetainedBytes.Load()
	engineBytes := int64(qEngineMaxBytes) - engine.qRetainedBytes.Load()
	qRetainedBytes.Add(processBytes)
	engine.qRetainedBytes.Add(engineBytes)
	func() {
		defer qRetainedBytes.Add(-processBytes)
		defer engine.qRetainedBytes.Add(-engineBytes)

		nextSequence := uint32(2)
		response := qTestNotification(&nextSequence, 10)
		response.SetBody(&qCancelingReader{
			Reader: bytes.NewReader(bytes.Repeat([]byte{2}, 10)),
			onRead: func() { engine.CancelQBlockObservation([]byte("observe"), nil) },
		})
		done := make(chan struct{})
		go func() {
			defer close(done)
			handled, err = engine.WriteNotification(response, nil)
		}()
		select {
		case <-done:
		case <-time.After(5 * time.Second):
			require.FailNow(t, "the body reader must not run under the Q-Block2 sender lock")
		}
		require.True(t, handled)
		require.ErrorIs(t, err, context.Canceled)
		require.Empty(t, engine.q2Senders)
		require.Zero(t, engine.q2SendBytes)
	}()

	require.Equal(t, bytesBefore, qRetainedBytes.Load())
	require.Equal(t, transfersBefore, qRetainedTransfers.Load())
}
