package qblock

import (
	"bytes"
	"context"
	"errors"
	"testing"
	"time"

	"github.com/plgd-dev/go-coap/v3/internal/requestnotsent"
	"github.com/plgd-dev/go-coap/v3/message"
	"github.com/plgd-dev/go-coap/v3/message/codes"
	"github.com/plgd-dev/go-coap/v3/message/pool"
	"github.com/plgd-dev/go-coap/v3/net/observation"
	"github.com/stretchr/testify/require"
)

type q1RecoveryTestExchange struct {
	nums []int64
}

type q2AuthenticatedSequenceExchange struct {
	response *pool.Message
}

func (*q2AuthenticatedSequenceExchange) NewToken() (message.Token, error) {
	return message.Token("sequence"), nil
}
func (*q2AuthenticatedSequenceExchange) Send(*pool.Message) error { return nil }
func (e *q2AuthenticatedSequenceExchange) Receive(context.Context) (*pool.Message, error) {
	return e.response, nil
}
func (*q2AuthenticatedSequenceExchange) Close() {}

func (*q1RecoveryTestExchange) NewToken() (message.Token, error) {
	return message.Token("recovery"), nil
}

func (e *q1RecoveryTestExchange) Send(msg *pool.Message) error {
	value, err := msg.GetOptionUint32(message.QBlock1)
	if err != nil {
		return err
	}
	_, num, _, err := DecodeQBlockOption(value)
	if err != nil {
		return err
	}
	e.nums = append(e.nums, num)
	return nil
}

func (*q1RecoveryTestExchange) Receive(context.Context) (*pool.Message, error) {
	return nil, errors.New("not used")
}

func (*q1RecoveryTestExchange) Close() {}

type q1IncompleteTestExchange struct {
	responses []*pool.Message
	sent      int
}

func (*q1IncompleteTestExchange) NewToken() (message.Token, error) {
	return message.Token("recovery"), nil
}

func (e *q1IncompleteTestExchange) Send(*pool.Message) error {
	e.sent++
	return nil
}

func (e *q1IncompleteTestExchange) Receive(context.Context) (*pool.Message, error) {
	if len(e.responses) == 0 {
		return nil, errors.New("no test response")
	}
	response := e.responses[0]
	e.responses = e.responses[1:]
	return response, nil
}

func (*q1IncompleteTestExchange) Close() {}

func TestQBlockObserveUsesAuthenticatedFullSequence(t *testing.T) {
	receiver := q2BodyReceiver[Client]{
		observePresent:           true,
		observeSequence:          0x800000,
		observeTime:              time.Now(),
		authenticatedSequence:    0x800000,
		hasAuthenticatedSequence: true,
	}
	response := pool.NewMessage(context.Background())
	response.SetObserve(0)
	observation.SetAuthenticatedSequenceNumber(response, 0x1000000)
	sequence, err := response.Observe()
	require.NoError(t, err)
	require.True(t, receiver.isNewerSequence(response, sequence, err))

	receiver.authenticatedSequence = 0x1000000
	observation.SetAuthenticatedSequenceNumber(response, 0x800001)
	require.False(t, receiver.isNewerSequence(response, sequence, err))
}

func TestQBlockObserveOrdersANotificationWithoutPartialIVOldest(t *testing.T) {
	// RFC 8613 §4.1.3.5.2: an OSCORE notification without a Partial IV is
	// older than any with one, whatever their Observe values.
	receiver := q2BodyReceiver[Client]{
		observePresent:           true,
		observeSequence:          5,
		observeTime:              time.Now(),
		authenticatedSequence:    5,
		hasAuthenticatedSequence: true,
	}
	response := pool.NewMessage(context.Background())
	response.SetObserve(6)
	sequence, err := response.Observe()
	require.NoError(t, err)
	require.False(t, receiver.isNewerSequence(response, sequence, err))

	receiver.hasAuthenticatedSequence, receiver.observeSequence = false, 0
	response.SetObserve(0x900000)
	observation.SetAuthenticatedSequenceNumber(response, 0x900000)
	sequence, err = response.Observe()
	require.NoError(t, err)
	require.True(t, receiver.isNewerSequence(response, sequence, err))
}

func TestQBlockObserveRejectsAPlainNotificationAfterAnAuthenticatedOne(t *testing.T) {
	// A plain notification is not authenticated (RFC 8613 §8.4): after an
	// OSCORE notification with Partial IV 9 it is not newer, although its
	// Observe value is newer in serial arithmetic (RFC 7641 §3.4).
	now := time.Now()
	receiver := q2BodyReceiver[Client]{
		observePresent:           true,
		observeSequence:          9,
		observeTime:              now,
		authenticatedSequence:    9,
		hasAuthenticatedSequence: true,
	}
	response := pool.NewMessage(context.Background())
	response.SetObserve(0x800001)
	sequence, err := response.Observe()
	require.NoError(t, err)
	require.True(t, observation.ValidSequenceNumber(9, sequence, now, now))
	require.False(t, receiver.isNewerSequence(response, sequence, err))
}

func TestReceiveQBlockResponsePreservesAuthenticatedSequence(t *testing.T) {
	response := pool.NewMessage(context.Background())
	observation.SetAuthenticatedSequenceNumber(response, 0x1000000)
	received, err := receiveQBlockResponse(
		context.Background(),
		&q2AuthenticatedSequenceExchange{response: response},
		time.Now().Add(time.Second),
	)
	require.NoError(t, err)
	sequence, ok := observation.AuthenticatedSequenceNumber(received.Context())
	require.True(t, ok)
	require.Equal(t, uint64(0x1000000), sequence)
}

func TestQBlockAssemblyPreservesAuthenticatedSequence(t *testing.T) {
	ctx := context.Background()
	client := newTestClient()
	engine := New(client, nil)
	defer engine.CloseQBlockTransfers()

	req := pool.NewMessage(ctx)
	req.SetToken([]byte("authenticated"))
	assembly, err := NewAssembly(SZX16, 1, 1, 1)
	require.NoError(t, err)
	complete, _, err := assembly.Add(0, false, []byte{1})
	require.NoError(t, err)
	require.True(t, complete)

	response := pool.NewMessage(ctx)
	response.SetCode(codes.Content)
	receiver := q2BodyReceiver[*testClient]{
		b: engine, req: req, assembly: assembly, observePresent: true,
		authenticatedSequence: 0x1000000, hasAuthenticatedSequence: true,
	}
	assembled, err := receiver.finish(response)
	require.NoError(t, err)
	defer client.ReleaseMessage(assembled)

	sequence, ok := observation.AuthenticatedSequenceNumber(assembled.Context())
	require.True(t, ok)
	require.Equal(t, uint64(0x1000000), sequence)
}

type q1IncompleteTestTransport struct {
	*qTestTransport
	exchange *q1IncompleteTestExchange
}

func (c *q1IncompleteTestTransport) OpenQBlockExchange(context.Context, message.Token) (Exchange, error) {
	return c.exchange, nil
}

func TestQBlockFinalRejectsPartialBlock2(t *testing.T) {
	tests := []struct {
		name     string
		code     codes.Code
		block2   [][]byte
		complete bool
		// wantErr is the error of an incomplete response,
		// ErrInvalidOptionBlock2 by default.
		wantErr error
	}{
		{name: "first of many", block2: [][]byte{{0x0e}}},
		{name: "last of many", block2: [][]byte{{0x16}}},
		{name: "reserved SZX", block2: [][]byte{{0x07}}},
		{name: "too large", block2: [][]byte{{0x01, 0x00, 0x00, 0x00}}},
		{name: "longer than 4 bytes", block2: [][]byte{{0, 0, 0, 0, 0x08}}},
		{name: "repeated", block2: [][]byte{{0x06}, {0x16}}},
		{name: "only block", block2: [][]byte{{0x06}}, complete: true},
		{name: "bad option first of many", code: codes.BadOption, block2: [][]byte{{0x0e}}},
		{name: "bad option only block", code: codes.BadOption, block2: [][]byte{{0x06}}, wantErr: ErrQBlockUnsupported},
		{name: "bad option without Block2", code: codes.BadOption, wantErr: ErrQBlockUnsupported},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cc := &qTestTransport{testClient: newTestClient(), jobs: make(map[string]qBlockTestJob)}
			b := New(cc, nil)
			defer b.CloseQBlockTransfers()
			request := pool.NewMessage(context.Background())
			request.SetCode(codes.FETCH)
			request.SetToken([]byte("upload"))
			sender := &q1BodySender[*qTestTransport]{b: b, request: request}
			response := cc.AcquireMessage(context.Background())
			code := tt.code
			if code == codes.Empty {
				code = codes.Content
			}
			response.SetCode(code)
			response.SetToken(request.Token())
			for _, value := range tt.block2 {
				response.AddOptionBytes(message.Block2, value)
			}
			response.SetBody(bytes.NewReader(make([]byte, 1024)))
			got, err := sender.final(response)
			if tt.complete {
				require.NoError(t, err)
				cc.ReleaseMessage(got)
				return
			}
			require.Nil(t, got)
			if tt.wantErr != nil {
				require.ErrorIs(t, err, tt.wantErr)
				return
			}
			require.ErrorIs(t, err, ErrInvalidOptionBlock2)
			require.ErrorContains(t, err, code.String())
			// A 4.02 (Bad Option) also tells that the peer does not
			// support Q-Block.
			if code == codes.BadOption {
				require.ErrorIs(t, err, ErrQBlockUnsupported)
			} else {
				require.NotErrorIs(t, err, ErrQBlockUnsupported)
			}
		})
	}
}

func TestQBlock1MissingReportRecoversEveryReportedSet(t *testing.T) {
	cc := &qTestTransport{testClient: newTestClient(), jobs: make(map[string]qBlockTestJob)}
	b := New(cc, nil)
	defer b.CloseQBlockTransfers()
	request := pool.NewMessage(context.Background())
	request.SetCode(codes.POST)
	request.SetToken([]byte("upload"))
	body := bytes.Repeat([]byte{3}, 30*int(SZX16.Size()))
	request.SetBody(bytes.NewReader(body))
	require.NoError(t, request.SetRequestTag([]byte{1}))
	payloadSender, err := NewSender(bytes.NewReader(body), SZX16, int64(len(body)))
	require.NoError(t, err)
	exchange := &q1RecoveryTestExchange{}
	sender := &q1BodySender[*qTestTransport]{
		b: b, request: request, sender: payloadSender, exchange: exchange, tag: []byte{1},
		size: uint32(len(body)), szx: SZX16, blockCount: 30, attempts: make(map[int64]int),
	}
	report, err := EncodeMissingBlocks(nil, []uint32{1, 11, 22})
	require.NoError(t, err)
	response := cc.AcquireMessage(context.Background())
	response.SetCode(codes.RequestEntityIncomplete)
	response.SetContentFormat(message.AppMissingBlocksCBORSeq)
	response.SetBody(bytes.NewReader(report))

	require.NoError(t, sender.missing(response))
	require.Equal(t, []int64{1, 11, 22}, exchange.nums)
	require.Equal(t, []int64{1, 11, 22}, sender.pendingRecovery)

	exchange.nums = nil
	report, err = EncodeMissingBlocks(nil, []uint32{1, 30})
	require.NoError(t, err)
	response = cc.AcquireMessage(context.Background())
	response.SetCode(codes.RequestEntityIncomplete)
	response.SetContentFormat(message.AppMissingBlocksCBORSeq)
	response.SetBody(bytes.NewReader(report))
	require.Error(t, sender.missing(response))
	require.Empty(t, exchange.nums, "reject the whole report before sending a valid prefix")
}

func TestQBlock1NonCBORMissingResponseIsReturnedToCaller(t *testing.T) {
	missing := pool.NewMessage(context.Background())
	missing.SetCode(codes.RequestEntityIncomplete)
	missing.SetContentFormat(message.TextPlain)
	missing.SetBody(bytes.NewReader([]byte("upload incomplete")))
	exchange := &q1IncompleteTestExchange{responses: []*pool.Message{missing}}
	cc := &q1IncompleteTestTransport{
		qTestTransport: &qTestTransport{testClient: newTestClient(), jobs: make(map[string]qBlockTestJob)},
		exchange:       exchange,
	}
	b := New(cc, nil)
	defer b.CloseQBlockTransfers()
	request := pool.NewMessage(context.Background())
	request.SetCode(codes.POST)
	request.SetType(message.Confirmable)
	request.SetToken([]byte("upload"))
	request.SetBody(bytes.NewReader([]byte("payload")))

	response, err := b.DoQBlock1(request, SZX16, 1024, nil)
	require.NoError(t, err)
	defer cc.ReleaseMessage(response)
	require.Equal(t, codes.RequestEntityIncomplete, response.Code())
	require.Equal(t, request.Token(), response.Token())
	body, err := response.ReadBody()
	require.NoError(t, err)
	require.Equal(t, []byte("upload incomplete"), body)
	require.Equal(t, 1, exchange.sent, "a non-CBOR 4.08 is not interpreted as a selective recovery list")
}

func TestQBlock1FinalBadOptionWithQBlock2Body(t *testing.T) {
	cc := &qTestTransport{testClient: newTestClient(), jobs: make(map[string]qBlockTestJob)}
	b := New(cc, nil)
	defer b.CloseQBlockTransfers()
	request := pool.NewMessage(context.Background())
	request.SetCode(codes.POST)
	request.SetToken([]byte("upload"))
	require.NoError(t, request.SetRequestTag([]byte{1}))
	sender := &q1BodySender[*qTestTransport]{
		b: b, request: request, tag: []byte{1}, size: 8, szx: SZX16,
	}
	response := qObservePayload(t, SZX16, 0, 8, 3, nil)
	response.SetCode(codes.BadOption)

	got, err := sender.final(response)
	require.NoError(t, err)
	defer cc.ReleaseMessage(got)
	require.Equal(t, codes.BadOption, got.Code())
	require.Equal(t, request.Token(), got.Token())
	require.False(t, got.HasOption(message.QBlock2))
	body, err := got.ReadBody()
	require.NoError(t, err)
	require.Equal(t, bytes.Repeat([]byte{3}, 8), body)
}

func TestQBlock1FinalBadOptionWithoutQBlock2IsUnsupported(t *testing.T) {
	cc := &qTestTransport{testClient: newTestClient(), jobs: make(map[string]qBlockTestJob)}
	b := New(cc, nil)
	defer b.CloseQBlockTransfers()
	request := pool.NewMessage(context.Background())
	request.SetCode(codes.POST)
	request.SetToken([]byte("upload"))
	response := cc.AcquireMessage(context.Background())
	response.SetCode(codes.BadOption)

	sender := &q1BodySender[*qTestTransport]{b: b, request: request}
	got, err := sender.final(response)
	require.Nil(t, got)
	require.ErrorIs(t, err, ErrQBlockUnsupported)
}

// refusingExchange refuses the message with the index refused before it is
// sent, and gets no response.
type refusingExchange struct {
	q1RecoveryTestExchange
	refused int
	err     error
}

func (e *refusingExchange) Send(msg *pool.Message) error {
	if len(e.nums) == e.refused {
		return e.err
	}
	return e.q1RecoveryTestExchange.Send(msg)
}

func (*refusingExchange) Receive(context.Context) (*pool.Message, error) {
	return nil, context.DeadlineExceeded
}

type refusingTransport struct {
	*qTestTransport
	exchange Exchange
}

func (c *refusingTransport) OpenQBlockExchange(context.Context, message.Token) (Exchange, error) {
	return c.exchange, nil
}

// A Q-Block1 request of which a payload was refused before it was sent tells
// that nothing was sent only when no earlier payload was: the server may
// otherwise have the whole body, e.g. of an Observe registration.
func TestQBlock1PayloadNotSentAfterEarlierOne(t *testing.T) {
	for _, tc := range []struct {
		name        string
		refused     int
		nothingSent bool
	}{
		{name: "first payload", refused: 0, nothingSent: true},
		{name: "second payload", refused: 1},
		{name: "last payload sent again", refused: 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			refused := &requestnotsent.Error{Err: errors.New("refused")}
			exchange := &refusingExchange{refused: tc.refused, err: refused}
			cc := &refusingTransport{
				qTestTransport: &qTestTransport{testClient: newTestClient(), jobs: make(map[string]qBlockTestJob)},
				exchange:       exchange,
			}
			b := New(cc, nil)
			defer b.CloseQBlockTransfers()
			request := pool.NewMessage(context.Background())
			request.SetCode(codes.FETCH)
			request.SetType(message.Confirmable)
			request.SetToken([]byte("upload"))
			request.SetObserve(0)
			request.SetBody(bytes.NewReader(make([]byte, 2*SZX16.Size())))

			_, err := b.DoQBlock1(request, SZX16, 1024, nil)
			require.ErrorIs(t, err, refused)
			require.Len(t, exchange.nums, tc.refused)
			require.Equal(t, tc.nothingSent, requestnotsent.NothingSent(err))
		})
	}
}
