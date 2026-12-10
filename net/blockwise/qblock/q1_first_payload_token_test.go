package qblock

import (
	"bytes"
	"context"
	"errors"
	"net"
	"testing"
	"time"

	"github.com/plgd-dev/go-coap/v3/message"
	"github.com/plgd-dev/go-coap/v3/message/codes"
	"github.com/plgd-dev/go-coap/v3/message/pool"
	"github.com/stretchr/testify/require"
)

type q1TokenTestExchange struct {
	tokens map[int64][]message.Token
}

func (*q1TokenTestExchange) NewToken() (message.Token, error) {
	return message.Token("new"), nil
}

func (e *q1TokenTestExchange) Send(msg *pool.Message) error {
	value, err := msg.GetOptionUint32(message.QBlock1)
	if err != nil {
		return err
	}
	_, num, _, err := DecodeQBlockOption(value)
	if err != nil {
		return err
	}
	e.tokens[num] = append(e.tokens[num], bytes.Clone(msg.Token()))
	return nil
}

func (*q1TokenTestExchange) Receive(context.Context) (*pool.Message, error) {
	return nil, errors.New("not used")
}

func (*q1TokenTestExchange) Close() {}

// TestQBlock1RetransmittedFirstPayloadKeepsObservationToken checks the token
// of a retransmitted first payload: the server takes it for the token of an
// Observe registration or deregistration, so it stays the token of the
// request; other requests and other payloads use new tokens.
func TestQBlock1RetransmittedFirstPayloadKeepsObservationToken(t *testing.T) {
	for _, tt := range []struct {
		name       string
		observe    int
		firstToken message.Token
	}{
		{name: "registration", observe: 0, firstToken: message.Token("observe")},
		{name: "deregistration", observe: 1, firstToken: message.Token("observe")},
		{name: "without Observe", observe: -1, firstToken: message.Token("new")},
	} {
		t.Run(tt.name, func(t *testing.T) {
			cc := &qTestTransport{testClient: newTestClient(), jobs: make(map[string]qBlockTestJob)}
			b := New(cc, nil)
			defer b.CloseQBlockTransfers()
			request := pool.NewMessage(context.Background())
			request.SetCode(codes.FETCH)
			request.SetToken([]byte("observe"))
			if tt.observe >= 0 {
				request.SetObserve(uint32(tt.observe))
			}
			body := bytes.Repeat([]byte{3}, 3*int(SZX16.Size()))
			request.SetBody(bytes.NewReader(body))
			payloadSender, err := NewSender(bytes.NewReader(body), SZX16, int64(len(body)))
			require.NoError(t, err)
			exchange := &q1TokenTestExchange{tokens: make(map[int64][]message.Token)}
			sender := &q1BodySender[*qTestTransport]{
				b: b, request: request, sender: payloadSender, exchange: exchange, tag: []byte{1},
				size: uint32(len(body)), szx: SZX16, blockCount: 3, attempts: make(map[int64]int),
			}
			// The set, then the server reports the first payload missing.
			require.NoError(t, sender.send([]int64{0, 1, 2, 0}))
			require.Equal(t, []message.Token{message.Token("observe"), tt.firstToken}, exchange.tokens[0])
			require.Equal(t, []message.Token{message.Token("new")}, exchange.tokens[1])
			require.Equal(t, []message.Token{message.Token("new")}, exchange.tokens[2])
		})
	}
}

// newQ1TestSender returns a Q-Block1 sender of a three-payload body of the
// request on the exchange, with nothing sent yet.
func newQ1TestSender(t *testing.T, request *pool.Message, exchange Exchange) *q1BodySender[*qTestTransport] {
	t.Helper()
	cc := &qTestTransport{testClient: newTestClient(), jobs: make(map[string]qBlockTestJob)}
	b := New(cc, nil)
	t.Cleanup(b.CloseQBlockTransfers)
	body := bytes.Repeat([]byte{3}, 3*int(SZX16.Size()))
	payloadSender, err := NewSender(bytes.NewReader(body), SZX16, int64(len(body)))
	require.NoError(t, err)
	return &q1BodySender[*qTestTransport]{
		b: b, request: request, sender: payloadSender, exchange: exchange, tag: []byte{1},
		size: uint32(len(body)), szx: SZX16, blockCount: 3, attempts: make(map[int64]int),
	}
}

// TestQBlock1EndsOnClosedExchange checks that only an expired receive
// deadline makes the Q-Block1 sender send payloads again, and a missing
// payload at most NON_MAX_RETRANSMIT times: an error such as a closed
// exchange ends the transfer without another send.
func TestQBlock1EndsOnClosedExchange(t *testing.T) {
	for _, tt := range []struct {
		name      string
		err       error
		recovery  bool
		lastTry   bool
		exhausted bool
		sends     int
		wantErr   bool
	}{
		{name: "closed exchange", err: net.ErrClosed, wantErr: true},
		{name: "receive deadline", err: context.DeadlineExceeded, sends: 1},
		{name: "missing payload recovery", err: context.DeadlineExceeded, recovery: true, sends: 1},
		{name: "missing payload recovery at the last try", err: context.DeadlineExceeded, recovery: true, lastTry: true, sends: 1},
		{name: "missing payload recovery exhausted", err: context.DeadlineExceeded, recovery: true, exhausted: true, wantErr: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			request := pool.NewMessage(context.Background())
			request.SetCode(codes.POST)
			request.SetToken([]byte("request"))
			exchange := &q1TokenTestExchange{tokens: make(map[int64][]message.Token)}
			sender := newQ1TestSender(t, request, exchange)
			sender.next = 3
			if tt.recovery {
				sender.pendingRecovery = []int64{2}
				switch {
				case tt.exhausted:
					sender.retries = sender.b.config.NonMaxRetransmit
				case tt.lastTry:
					sender.retries = sender.b.config.NonMaxRetransmit - 1
				}
			}
			err := sender.timeout(tt.err)
			if tt.wantErr {
				require.ErrorIs(t, err, tt.err)
				if tt.exhausted {
					require.ErrorIs(t, err, ErrQBlockRecoveryExhausted)
					require.ErrorContains(t, err, "missing payload")
				}
			} else {
				require.NoError(t, err)
			}
			require.Len(t, exchange.tokens[2], tt.sends)
		})
	}
}

// q1ClosedTestExchange records the payloads sent and is closed: Receive
// returns no response and no error.
type q1ClosedTestExchange struct {
	q1TokenTestExchange
}

func (*q1ClosedTestExchange) Receive(context.Context) (*pool.Message, error) {
	return nil, nil //nolint:nilnil // an exchange closed without an error
}

// TestQBlock1RunEndsOnClosedExchange checks a whole Q-Block1 transfer on an
// exchange that returns no response: it ends with net.ErrClosed after the
// first set, without sending again.
func TestQBlock1RunEndsOnClosedExchange(t *testing.T) {
	request := pool.NewMessage(context.Background())
	request.SetCode(codes.POST)
	request.SetType(message.NonConfirmable)
	request.SetToken([]byte("request"))
	exchange := &q1ClosedTestExchange{q1TokenTestExchange{tokens: make(map[int64][]message.Token)}}
	sender := newQ1TestSender(t, request, exchange)
	sender.delay = time.Minute
	_, err := sender.run()
	require.ErrorIs(t, err, net.ErrClosed)
	for num := range int64(3) {
		require.Len(t, exchange.tokens[num], 1, "payload %d", num)
	}
}

// TestQBlock1MissingReportRestartsRecoveryRetries checks that a new report of
// missing payloads gets its own NON_MAX_RETRANSMIT tries (RFC 9177 section 7.2)
// after the recovery of an earlier report was exhausted.
func TestQBlock1MissingReportRestartsRecoveryRetries(t *testing.T) {
	request := pool.NewMessage(context.Background())
	request.SetCode(codes.POST)
	request.SetToken([]byte("request"))
	exchange := &q1TokenTestExchange{tokens: make(map[int64][]message.Token)}
	sender := newQ1TestSender(t, request, exchange)
	sender.next, sender.pendingRecovery, sender.retries = 3, []int64{2}, sender.b.config.NonMaxRetransmit

	report, err := EncodeMissingBlocks(nil, []uint32{1})
	require.NoError(t, err)
	response := sender.b.cc.AcquireMessage(context.Background())
	response.SetCode(codes.RequestEntityIncomplete)
	response.SetContentFormat(message.AppMissingBlocksCBORSeq)
	response.SetBody(bytes.NewReader(report))
	require.NoError(t, sender.missing(response))
	require.Zero(t, sender.retries)
	require.Equal(t, []int64{1}, sender.pendingRecovery)
	require.Len(t, exchange.tokens[1], 1)

	require.NoError(t, sender.timeout(context.DeadlineExceeded))
	require.Len(t, exchange.tokens[1], 2, "the reported payload is sent again on the receive deadline")
}

// TestQBlock1RepeatedReportsKeepThePayloadLimit checks that reports of the
// same missing payload restart the recovery tries, but never send that payload
// more than NON_MAX_RETRANSMIT times again.
func TestQBlock1RepeatedReportsKeepThePayloadLimit(t *testing.T) {
	request := pool.NewMessage(context.Background())
	request.SetCode(codes.POST)
	request.SetToken([]byte("request"))
	exchange := &q1TokenTestExchange{tokens: make(map[int64][]message.Token)}
	sender := newQ1TestSender(t, request, exchange)
	require.NoError(t, sender.send([]int64{0, 1, 2}))
	sender.next = 3

	report, err := EncodeMissingBlocks(nil, []uint32{1})
	require.NoError(t, err)
	missing := func() error {
		response := sender.b.cc.AcquireMessage(context.Background())
		response.SetCode(codes.RequestEntityIncomplete)
		response.SetContentFormat(message.AppMissingBlocksCBORSeq)
		response.SetBody(bytes.NewReader(report))
		return sender.missing(response)
	}
	for range sender.b.config.NonMaxRetransmit {
		require.NoError(t, missing())
	}
	require.Len(t, exchange.tokens[1], sender.b.config.NonMaxRetransmit+1)
	require.ErrorIs(t, missing(), ErrQBlockRecoveryExhausted)
	require.Len(t, exchange.tokens[1], sender.b.config.NonMaxRetransmit+1)
}

// TestQBlock1SendBlockTellsInvalidFromExhaustedNUM checks that a NUM outside
// the body is reported as invalid and not as an exhausted recovery.
func TestQBlock1SendBlockTellsInvalidFromExhaustedNUM(t *testing.T) {
	request := pool.NewMessage(context.Background())
	request.SetCode(codes.POST)
	request.SetToken([]byte("request"))
	sender := newQ1TestSender(t, request, &q1TokenTestExchange{tokens: make(map[int64][]message.Token)})
	for _, num := range []int64{-1, sender.blockCount} {
		err := sender.sendBlock(num)
		require.ErrorIs(t, err, ErrQBlockInvalidNUM)
		require.NotErrorIs(t, err, ErrQBlockRecoveryExhausted)
	}
	sender.attempts[1] = sender.b.config.NonMaxRetransmit + 1
	err := sender.sendBlock(1)
	require.ErrorIs(t, err, ErrQBlockRecoveryExhausted)
	require.NotErrorIs(t, err, ErrQBlockInvalidNUM)
}

// TestQBlock1TimeoutAtPayloadLimitWrapsDeadline checks that a timeout which
// stops on the limit for one NUM also wraps the expired deadline.
func TestQBlock1TimeoutAtPayloadLimitWrapsDeadline(t *testing.T) {
	for _, pending := range []bool{true, false} {
		request := pool.NewMessage(context.Background())
		request.SetCode(codes.POST)
		request.SetToken([]byte("request"))
		sender := newQ1TestSender(t, request, &q1TokenTestExchange{tokens: make(map[int64][]message.Token)})
		num := sender.blockCount - 1
		sender.next = sender.blockCount
		if pending {
			num = 1
			sender.pendingRecovery = []int64{num}
		}
		step := "Q-Block1 final response"
		if pending {
			step = "Q-Block1 missing payload"
		}
		sender.attempts[num] = sender.b.config.NonMaxRetransmit + 1
		err := sender.timeout(context.DeadlineExceeded)
		require.ErrorIs(t, err, ErrQBlockRecoveryExhausted)
		require.ErrorIs(t, err, context.DeadlineExceeded)
		require.ErrorContains(t, err, step)
	}
}
