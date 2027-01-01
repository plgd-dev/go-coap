package qblock

import (
	"bytes"
	"context"
	"errors"
	"strconv"
	"testing"
	"time"

	"github.com/plgd-dev/go-coap/v3/message"
	"github.com/plgd-dev/go-coap/v3/message/codes"
	"github.com/plgd-dev/go-coap/v3/message/pool"
	"github.com/plgd-dev/go-coap/v3/net/observation"
	"github.com/stretchr/testify/require"
)

// qRefusalCodes are error responses a server or a proxy may send to a request
// for further blocks of a body, within and beyond the codes RFC 9177 names.
var qRefusalCodes = []codes.Code{
	codes.BadRequest, codes.Unauthorized, codes.NotFound, codes.RequestEntityIncomplete,
	codes.RequestEntityTooLarge, codes.TooManyRequests, codes.InternalServerError,
	codes.BadGateway, codes.ServiceUnavailable,
}

// qRefusalStep is a step of a qRefusalExchange: a response, a wait that
// expires at once, or, with refuse set, a response without Q-Block2 with code
// refuse on the token of the refuseRequest-th request sent (1-based; 0 means
// the last one).
type qRefusalStep struct {
	msg           *pool.Message
	timeout       bool
	delay         time.Duration
	refuse        codes.Code
	refuseRequest int
	// refuseBlock2 is the value of a Block2 option of the refusal, if any.
	refuseBlock2 []byte
}

// qRefusalExchange gives each request a token of its own and records the
// requests sent, the deadline of each wait and the refusals it made.
type qRefusalExchange struct {
	t         *testing.T
	steps     []qRefusalStep
	tokens    int
	sent      []message.Token
	deadlines []time.Time
	refusals  []*pool.Message
	retired   int
	// wait makes Receive wait for the deadline once the steps are used up,
	// instead of failing with context.Canceled.
	wait bool
}

func (e *qRefusalExchange) NewToken() (message.Token, error) {
	e.tokens++
	return message.Token("r" + strconv.Itoa(e.tokens)), nil
}

func (e *qRefusalExchange) Send(request *pool.Message) error {
	e.sent = append(e.sent, bytes.Clone(request.Token()))
	return nil
}

func (*qRefusalExchange) Close() {}

func (e *qRefusalExchange) RetireAliases(message.Token) { e.retired++ }

func (e *qRefusalExchange) Receive(ctx context.Context) (*pool.Message, error) {
	deadline, _ := ctx.Deadline()
	e.deadlines = append(e.deadlines, deadline)
	if len(e.steps) == 0 {
		if e.wait {
			<-ctx.Done()
			return nil, ctx.Err()
		}
		return nil, context.Canceled
	}
	step := e.steps[0]
	e.steps = e.steps[1:]
	time.Sleep(step.delay)
	switch {
	case step.timeout:
		return nil, context.DeadlineExceeded
	case step.refuse != 0:
		require.NotEmpty(e.t, e.sent, "a refusal answers a request")
		index := len(e.sent) - 1
		if step.refuseRequest > 0 {
			index = step.refuseRequest - 1
		}
		refusal := pool.NewMessage(context.Background())
		refusal.SetCode(step.refuse)
		refusal.SetToken(e.sent[index])
		refusal.SetType(message.NonConfirmable)
		if step.refuseBlock2 != nil {
			refusal.AddOptionBytes(message.Block2, step.refuseBlock2)
		}
		e.refusals = append(e.refusals, refusal)
		return refusal, nil
	}
	return step.msg, nil
}

// qReleaseTracker counts the messages the engine releases.
type qReleaseTracker struct {
	*qTestTransport
	released map[*pool.Message]int
}

func newQReleaseTracker() *qReleaseTracker {
	return &qReleaseTracker{
		qTestTransport: &qTestTransport{testClient: newTestClient(), jobs: make(map[string]qBlockTestJob)},
		released:       make(map[*pool.Message]int),
	}
}

func (c *qReleaseTracker) ReleaseMessage(m *pool.Message) {
	c.released[m]++
	c.qTestTransport.ReleaseMessage(m)
}

func (c *qReleaseTracker) requireRefusalsReleased(t *testing.T, exchange *qRefusalExchange) {
	t.Helper()
	for _, refusal := range exchange.refusals {
		require.Equal(t, 1, c.released[refusal], "a refusal that is not the result is released once")
	}
}

func qRefusalObserveRequest() *pool.Message {
	req := pool.NewMessage(context.Background())
	req.SetCode(codes.GET)
	req.SetToken([]byte("observe"))
	req.SetType(message.NonConfirmable)
	req.SetObserve(0)
	return req
}

// A refusal of a request for blocks of a notification, whatever its code,
// gives up that notification without ending the observation: no more
// requests are sent for it and the next notification is delivered.
func TestQBlockObserveRefusalGivesUpNotification(t *testing.T) {
	for _, code := range qRefusalCodes {
		t.Run(code.String(), func(t *testing.T) {
			bytesBefore, transfersBefore := qRetainedClientBytes.Load(), qRetainedClientTransfers.Load()
			cc := newQReleaseTracker()
			b := New(cc, nil)
			defer b.CloseQBlockTransfers()
			req := qRefusalObserveRequest()
			oldSequence, newSequence := uint32(10), uint32(11)
			exchange := &qRefusalExchange{t: t, steps: []qRefusalStep{
				{timeout: true}, // NUM 1 and 2 are requested
				{refuse: code},
				{timeout: true},
				{timeout: true},
				{msg: qObservePayload(t, SZX16, 0, 32, 2, &newSequence)},
				{msg: qObservePayload(t, SZX16, 1, 32, 2, &newSequence)},
			}}

			response, err := b.ReceiveQBlock2(req, SZX16, exchange,
				qObservePayload(t, SZX16, 0, 48, 1, &oldSequence))
			require.NoError(t, err)
			defer cc.ReleaseMessage(response)
			require.Equal(t, codes.Content, response.Code(), "a refused block request is not a notification")
			body, err := response.ReadBody()
			require.NoError(t, err)
			require.Equal(t, bytes.Repeat([]byte{2}, 32), body)
			sequence, err := response.Observe()
			require.NoError(t, err)
			require.Equal(t, newSequence, sequence)
			require.Len(t, exchange.sent, 1, "no block of a notification given up is requested again")
			require.Positive(t, exchange.retired, "the recovery tokens of the notification given up are retired")
			cc.requireRefusalsReleased(t, exchange)
			require.Equal(t, bytesBefore, qRetainedClientBytes.Load())
			require.Equal(t, transfersBefore, qRetainedClientTransfers.Load())
		})
	}
}

// After a refusal while the old notification is still current, its late
// payloads, which would complete it, and further refusals are ignored, and
// the newer notification is delivered.
func TestQBlockObserveRefusalIgnoresLatePayloadsOfNotificationGivenUp(t *testing.T) {
	bytesBefore, transfersBefore := qRetainedClientBytes.Load(), qRetainedClientTransfers.Load()
	cc := newQReleaseTracker()
	b := New(cc, nil)
	defer b.CloseQBlockTransfers()
	req := qRefusalObserveRequest()
	oldSequence, newSequence := uint32(10), uint32(11)
	exchange := &qRefusalExchange{t: t, steps: []qRefusalStep{
		{timeout: true},
		{refuse: codes.RequestEntityIncomplete},
		{refuse: codes.BadRequest},
		{msg: qObservePayload(t, SZX16, 1, 48, 1, &oldSequence)},
		{msg: qObservePayload(t, SZX16, 2, 48, 1, &oldSequence)},
		{timeout: true},
		{msg: qObservePayload(t, SZX16, 0, 32, 2, &newSequence)},
		{msg: qObservePayload(t, SZX16, 1, 32, 2, &newSequence)},
	}}

	response, err := b.ReceiveQBlock2(req, SZX16, exchange, qObservePayload(t, SZX16, 0, 48, 1, &oldSequence))
	require.NoError(t, err)
	defer cc.ReleaseMessage(response)
	body, err := response.ReadBody()
	require.NoError(t, err)
	require.Equal(t, bytes.Repeat([]byte{2}, 32), body)
	sequence, err := response.Observe()
	require.NoError(t, err)
	require.Equal(t, newSequence, sequence)
	require.Len(t, exchange.sent, 1, "the late payloads must not restart the notification given up")
	cc.requireRefusalsReleased(t, exchange)
	require.Equal(t, bytesBefore, qRetainedClientBytes.Load())
	require.Equal(t, transfersBefore, qRetainedClientTransfers.Load())
}

// A late refusal of a request for blocks of a notification already replaced
// neither gives up the current one nor ends a terminal body.
func TestQBlockObserveLateRefusalOfReplacedNotification(t *testing.T) {
	oldSequence, newSequence := uint32(10), uint32(11)
	tests := []struct {
		name     string
		sequence *uint32
	}{
		{name: "newer notification", sequence: &newSequence},
		{name: "terminal body"},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			bytesBefore, transfersBefore := qRetainedClientBytes.Load(), qRetainedClientTransfers.Load()
			cc := newQReleaseTracker()
			b := New(cc, nil)
			defer b.CloseQBlockTransfers()
			req := qRefusalObserveRequest()
			first := qObservePayload(t, SZX16, 0, 32, 2, test.sequence)
			first.SetToken(req.Token())
			second := qObservePayload(t, SZX16, 1, 32, 2, test.sequence)
			second.SetToken(req.Token())
			exchange := &qRefusalExchange{t: t, steps: []qRefusalStep{
				{timeout: true}, // r1 asks for NUM 1 and 2 of the old body
				{msg: first},
				{refuse: codes.BadRequest, refuseRequest: 1},
				{msg: second},
			}}

			response, err := b.ReceiveQBlock2(req, SZX16, exchange, qObservePayload(t, SZX16, 0, 48, 1, &oldSequence))
			require.NoError(t, err)
			defer cc.ReleaseMessage(response)
			require.Equal(t, codes.Content, response.Code())
			body, err := response.ReadBody()
			require.NoError(t, err)
			require.Equal(t, bytes.Repeat([]byte{2}, 32), body)
			require.Equal(t, test.sequence != nil, response.HasOption(message.Observe))
			cc.requireRefusalsReleased(t, exchange)
			require.Equal(t, bytesBefore, qRetainedClientBytes.Load())
			require.Equal(t, transfersBefore, qRetainedClientTransfers.Load())
		})
	}
}

// An ignored refusal does not put off the next wait.
func TestQBlockObserveRefusalKeepsReceiveDeadline(t *testing.T) {
	cc := newQReleaseTracker()
	b := New(cc, nil)
	defer b.CloseQBlockTransfers()
	req := qRefusalObserveRequest()
	sequence := uint32(10)
	exchange := &qRefusalExchange{t: t, steps: []qRefusalStep{
		{timeout: true},
		{refuse: codes.ServiceUnavailable, delay: 10 * time.Millisecond},
	}}

	_, err := b.ReceiveQBlock2(req, SZX16, exchange, qObservePayload(t, SZX16, 0, 48, 1, &sequence))
	require.ErrorIs(t, err, context.Canceled)
	require.Len(t, exchange.deadlines, 3)
	require.Equal(t, exchange.deadlines[1], exchange.deadlines[2],
		"the wait after an ignored refusal ends when the wait that received it would have ended")
	cc.requireRefusalsReleased(t, exchange)
}

// Without a newer notification, a notification given up ends the transfer
// once its partial body would have expired, without further requests.
func TestQBlockObserveRefusalEndsWithoutNewerNotification(t *testing.T) {
	bytesBefore, transfersBefore := qRetainedClientBytes.Load(), qRetainedClientTransfers.Load()
	cc := newQReleaseTracker()
	b := New(cc, nil)
	defer b.CloseQBlockTransfers()
	req := qRefusalObserveRequest()
	sequence := uint32(10)
	initial := qObservePayload(t, SZX16, 0, 48, 1, &sequence)
	initial.SetOptionUint32(message.MaxAge, 1)
	exchange := &qRefusalExchange{t: t, wait: true, steps: []qRefusalStep{
		{timeout: true},
		{refuse: codes.BadRequest},
	}}

	start := time.Now()
	_, err := b.ReceiveQBlock2(req, SZX16, exchange, initial)
	require.ErrorIs(t, err, ErrQBlockIncomplete)
	require.Less(t, time.Since(start), 3*time.Second, "the partial body expires after Max-Age")
	require.Len(t, exchange.sent, 1)
	cc.requireRefusalsReleased(t, exchange)
	require.Equal(t, bytesBefore, qRetainedClientBytes.Load())
	require.Equal(t, transfersBefore, qRetainedClientTransfers.Load())
}

// A refusal of a request for further blocks is not the response to a request
// without Observe=0, which may already have been executed: the transfer fails
// as incomplete, whatever the method and the code.
func TestQBlockRefusalEndsTransferWithoutObservation(t *testing.T) {
	requests := []struct {
		name    string
		code    codes.Code
		observe int64
	}{
		{name: "GET", code: codes.GET, observe: -1},
		{name: "FETCH", code: codes.FETCH, observe: -1},
		{name: "POST", code: codes.POST, observe: -1},
		{name: "Observe=1", code: codes.GET, observe: 1},
	}
	for _, request := range requests {
		for _, code := range []codes.Code{codes.BadRequest, codes.NotFound, codes.TooManyRequests, codes.InternalServerError, codes.ServiceUnavailable} {
			t.Run(request.name+"/"+code.String(), func(t *testing.T) {
				bytesBefore, transfersBefore := qRetainedClientBytes.Load(), qRetainedClientTransfers.Load()
				cc := newQReleaseTracker()
				b := New(cc, nil)
				defer b.CloseQBlockTransfers()
				req := pool.NewMessage(context.Background())
				req.SetCode(request.code)
				req.SetToken([]byte("request"))
				req.SetType(message.NonConfirmable)
				if request.observe >= 0 {
					req.SetObserve(uint32(request.observe))
				}
				if request.code == codes.FETCH {
					req.SetBody(bytes.NewReader([]byte("selector")))
				}
				initial := qObservePayload(t, SZX16, 0, 48, 1, nil)
				initial.SetToken(req.Token())
				exchange := &qRefusalExchange{t: t, steps: []qRefusalStep{{timeout: true}, {refuse: code}}}

				response, err := b.ReceiveQBlock2(req, SZX16, exchange, initial)
				require.ErrorIs(t, err, ErrQBlockIncomplete,
					"a refused block request must not be reported as the response to the request")
				require.Nil(t, response)
				cc.requireRefusalsReleased(t, exchange)
				require.Equal(t, bytesBefore, qRetainedClientBytes.Load())
				require.Equal(t, transfersBefore, qRetainedClientTransfers.Load())
			})
		}
	}
}

// A 4.02 (Bad Option) without Q-Block2 does not follow RFC 9177: it fails the
// transfer, also of an observation, as before.
func TestQBlockBadOptionOnBlockRequestFailsTransfer(t *testing.T) {
	for _, observe := range []bool{false, true} {
		t.Run(strconv.FormatBool(observe), func(t *testing.T) {
			cc := newQReleaseTracker()
			b := New(cc, nil)
			defer b.CloseQBlockTransfers()
			req := qRefusalObserveRequest()
			sequence := uint32(10)
			initial := qObservePayload(t, SZX16, 0, 48, 1, &sequence)
			if !observe {
				req.Remove(message.Observe)
				initial = qObservePayload(t, SZX16, 0, 48, 1, nil)
				initial.SetToken(req.Token())
			}
			exchange := &qRefusalExchange{t: t, steps: []qRefusalStep{{timeout: true}, {refuse: codes.BadOption}}}

			response, err := b.ReceiveQBlock2(req, SZX16, exchange, initial)
			require.ErrorIs(t, err, ErrInvalidOptionBlock2)
			require.Nil(t, response)
			cc.requireRefusalsReleased(t, exchange)
		})
	}
}

// A 4.02 (Bad Option) with a partial RFC 7959 Block2 on a block request, once
// Q-Block2 payloads were received, fails the transfer: the peer does support
// Q-Block, so the error does not tell otherwise.
func TestQBlockBadOptionWithPartialBlock2OnBlockRequestFailsTransfer(t *testing.T) {
	cc := newQReleaseTracker()
	b := New(cc, nil)
	defer b.CloseQBlockTransfers()
	req := qRefusalObserveRequest()
	sequence := uint32(10)
	initial := qObservePayload(t, SZX16, 0, 48, 1, &sequence)
	exchange := &qRefusalExchange{t: t, steps: []qRefusalStep{
		{timeout: true}, {refuse: codes.BadOption, refuseBlock2: []byte{0x0e}},
	}}

	response, err := b.ReceiveQBlock2(req, SZX16, exchange, initial)
	require.ErrorIs(t, err, ErrInvalidOptionBlock2)
	require.NotErrorIs(t, err, ErrQBlockUnsupported)
	require.Nil(t, response)
	cc.requireRefusalsReleased(t, exchange)
}

// When the body ends the observation, or the server did not accept the
// registration, the observation must end: the refusal on the token of a
// request for blocks of that body is the final response, on the
// registration token and without Observe, and a response on the
// registration token ends the transfer as before.
func TestQBlockRefusalOfFinalBodyEndsObservation(t *testing.T) {
	sequence := uint32(10)
	tests := []struct {
		name    string
		initial func(t *testing.T) *pool.Message
		steps   []qRefusalStep
	}{
		{
			name: "registration not accepted",
			initial: func(t *testing.T) *pool.Message {
				initial := qObservePayload(t, SZX16, 0, 48, 1, nil)
				initial.SetToken([]byte("observe"))
				return initial
			},
			steps: []qRefusalStep{{timeout: true}, {refuse: codes.RequestEntityIncomplete}},
		},
		{
			name: "terminal notification",
			initial: func(t *testing.T) *pool.Message {
				return qObservePayload(t, SZX16, 0, 48, 1, &sequence)
			},
			steps: func() []qRefusalStep {
				terminal := qObservePayload(t, SZX16, 0, 64, 2, nil)
				terminal.SetToken([]byte("observe"))
				return []qRefusalStep{{msg: terminal}, {timeout: true}, {refuse: codes.RequestEntityIncomplete}}
			}(),
		},
		{
			name: "refusal on the registration token",
			initial: func(t *testing.T) *pool.Message {
				return qObservePayload(t, SZX16, 0, 48, 1, &sequence)
			},
			steps: func() []qRefusalStep {
				refusal := pool.NewMessage(context.Background())
				refusal.SetCode(codes.RequestEntityIncomplete)
				refusal.SetToken([]byte("observe"))
				refusal.SetType(message.NonConfirmable)
				return []qRefusalStep{{timeout: true}, {msg: refusal}}
			}(),
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			bytesBefore, transfersBefore := qRetainedClientBytes.Load(), qRetainedClientTransfers.Load()
			cc := newQReleaseTracker()
			b := New(cc, nil)
			defer b.CloseQBlockTransfers()
			req := qRefusalObserveRequest()
			exchange := &qRefusalExchange{t: t, steps: test.steps}

			response, err := b.ReceiveQBlock2(req, SZX16, exchange, test.initial(t))
			require.NoError(t, err)
			defer cc.ReleaseMessage(response)
			require.Equal(t, codes.RequestEntityIncomplete, response.Code())
			require.Equal(t, message.Token("observe"), response.Token())
			require.False(t, response.HasOption(message.Observe))
			require.Equal(t, bytesBefore, qRetainedClientBytes.Load())
			require.Equal(t, transfersBefore, qRetainedClientTransfers.Load())
		})
	}
}

// qRefusalReceive runs a receiver of an Observe registration from initial
// through steps, hands its result to check, and then checks that every
// retained byte and transfer is released.
func qRefusalReceive(t *testing.T, initial *pool.Message, check func(*pool.Message, *qRefusalExchange, error),
	steps ...qRefusalStep,
) {
	t.Helper()
	bytesBefore, transfersBefore := qRetainedClientBytes.Load(), qRetainedClientTransfers.Load()
	cc := newQReleaseTracker()
	b := New(cc, nil)
	defer b.CloseQBlockTransfers()
	exchange := &qRefusalExchange{t: t, steps: steps}
	response, err := b.ReceiveQBlock2(qRefusalObserveRequest(), SZX16, exchange, initial)
	check(response, exchange, err)
	if response != nil {
		cc.ReleaseMessage(response)
	}
	cc.requireRefusalsReleased(t, exchange)
	require.Equal(t, bytesBefore, qRetainedClientBytes.Load())
	require.Equal(t, transfersBefore, qRetainedClientTransfers.Load())
}

func requireQNotification(t *testing.T, response *pool.Message, sequence uint32, body []byte) {
	t.Helper()
	require.NotNil(t, response)
	require.Equal(t, codes.Content, response.Code())
	got, err := response.Observe()
	require.NoError(t, err)
	require.Equal(t, sequence, got)
	data, err := response.ReadBody()
	require.NoError(t, err)
	require.Equal(t, body, data)
}

// After a notification is given up, a payload with the same ETag belongs to
// it only with the same Observe value, which every payload of a body carries
// (RFC 9177, Section 4.5): a newer notification of unchanged content, which
// keeps an ETag derived from the content, is received, and the late payloads
// of the notification given up are still ignored.
func TestQBlockObserveRefusalSameETag(t *testing.T) {
	oldSequence, newSequence := uint32(10), uint32(11)
	t.Run("newer notification is received", func(t *testing.T) {
		qRefusalReceive(t, qObservePayload(t, SZX16, 0, 48, 1, &oldSequence),
			func(response *pool.Message, exchange *qRefusalExchange, err error) {
				require.NoError(t, err)
				requireQNotification(t, response, newSequence, bytes.Repeat([]byte{1}, 48))
				require.Len(t, exchange.sent, 1)
			},
			qRefusalStep{timeout: true},
			qRefusalStep{refuse: codes.ServiceUnavailable},
			qRefusalStep{msg: qObservePayload(t, SZX16, 0, 48, 1, &newSequence)},
			qRefusalStep{msg: qObservePayload(t, SZX16, 1, 48, 1, &newSequence)},
			qRefusalStep{msg: qObservePayload(t, SZX16, 2, 48, 1, &newSequence)},
		)
	})
	t.Run("late payloads are ignored", func(t *testing.T) {
		qRefusalReceive(t, qObservePayload(t, SZX16, 0, 48, 1, &oldSequence),
			func(_ *pool.Message, exchange *qRefusalExchange, err error) {
				require.ErrorIs(t, err, context.Canceled)
				require.Len(t, exchange.sent, 1, "the late payloads must not restart the notification given up")
			},
			qRefusalStep{timeout: true},
			qRefusalStep{refuse: codes.ServiceUnavailable},
			qRefusalStep{msg: qObservePayload(t, SZX16, 1, 48, 1, &oldSequence)},
			qRefusalStep{msg: qObservePayload(t, SZX16, 2, 48, 1, &oldSequence)},
			qRefusalStep{timeout: true},
		)
	})
}

// Under OSCORE each payload has a sequence of its own, so the late payloads
// of a notification given up are told from a newer notification by the ETag
// only: they do not start the notification given up again.
func TestQBlockObserveRefusalAuthenticatedSameETag(t *testing.T) {
	payload := func(num int64, etag byte, sequence uint32) *pool.Message {
		msg := qObservePayload(t, SZX16, num, 48, etag, &sequence)
		observation.SetAuthenticatedSequenceNumber(msg, uint64(sequence))
		return msg
	}
	qRefusalReceive(t, payload(0, 1, 100), func(response *pool.Message, exchange *qRefusalExchange, err error) {
		require.NoError(t, err)
		data, err := response.ReadBody()
		require.NoError(t, err)
		require.Equal(t, bytes.Repeat([]byte{2}, 48), data)
		require.Len(t, exchange.sent, 1, "the late payloads must not restart the notification given up")
	},
		qRefusalStep{timeout: true},
		qRefusalStep{refuse: codes.ServiceUnavailable},
		qRefusalStep{msg: payload(1, 1, 101)},
		qRefusalStep{msg: payload(2, 1, 102)},
		qRefusalStep{timeout: true},
		qRefusalStep{msg: payload(0, 2, 103)},
		qRefusalStep{msg: payload(1, 2, 104)},
		qRefusalStep{msg: payload(2, 2, 105)},
	)
}

func qPlainNotification(sequence uint32, body []byte) *pool.Message {
	msg := pool.NewMessage(context.Background())
	msg.SetCode(codes.Content)
	msg.SetToken([]byte("observe"))
	msg.SetType(message.NonConfirmable)
	msg.SetObserve(sequence)
	msg.SetBody(bytes.NewReader(body))
	return msg
}

// A newer notification without Q-Block2, whose representation fits in one
// message, replaces the notification being received or given up; one that
// is not newer is ignored.
func TestQBlockObservePlainNotificationReplacesBody(t *testing.T) {
	oldSequence, newSequence := uint32(10), uint32(11)
	tests := []struct {
		name  string
		steps []qRefusalStep
	}{
		{name: "partial body", steps: []qRefusalStep{
			{msg: qPlainNotification(oldSequence, []byte("old"))},
			{msg: qPlainNotification(newSequence, []byte("plain"))},
		}},
		{name: "notification given up", steps: []qRefusalStep{
			{timeout: true},
			{refuse: codes.ServiceUnavailable},
			{msg: qPlainNotification(oldSequence, []byte("old"))},
			{msg: qPlainNotification(newSequence, []byte("plain"))},
		}},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			qRefusalReceive(t, qObservePayload(t, SZX16, 0, 48, 1, &oldSequence),
				func(response *pool.Message, _ *qRefusalExchange, err error) {
					require.NoError(t, err)
					requireQNotification(t, response, newSequence, []byte("plain"))
					require.Equal(t, message.Token("observe"), response.Token())
				}, test.steps...)
		})
	}
}

// A response without Q-Block2 on a token the receiver sent no request with,
// such as a late 4.08 to a payload of the Q-Block1 request body that preceded
// the Q-Block2 response, answers no request for blocks of the body and is
// ignored. A refusal on the request token is still the final response.
func TestQBlockRefusalOnUnknownTokenWithoutObservation(t *testing.T) {
	newRequest := func() *pool.Message {
		req := pool.NewMessage(context.Background())
		req.SetCode(codes.POST)
		req.SetToken([]byte("request"))
		req.SetType(message.NonConfirmable)
		return req
	}
	newPayload := func(num int64) *pool.Message {
		payload := qObservePayload(t, SZX16, num, 48, 1, nil)
		payload.SetToken([]byte("last-q1"))
		return payload
	}
	refusal := func(token string) *pool.Message {
		msg := pool.NewMessage(context.Background())
		msg.SetCode(codes.RequestEntityIncomplete)
		msg.SetToken([]byte(token))
		msg.SetType(message.NonConfirmable)
		return msg
	}
	t.Run("unknown token", func(t *testing.T) {
		cc := newQReleaseTracker()
		b := New(cc, nil)
		defer b.CloseQBlockTransfers()
		exchange := &qRefusalExchange{t: t, steps: []qRefusalStep{
			{msg: refusal("earlier-q1")},
			{msg: newPayload(1)},
			{msg: newPayload(2)},
		}}
		response, err := b.ReceiveQBlock2(newRequest(), SZX16, exchange, newPayload(0))
		require.NoError(t, err)
		defer cc.ReleaseMessage(response)
		require.Equal(t, codes.Content, response.Code())
		body, err := response.ReadBody()
		require.NoError(t, err)
		require.Equal(t, bytes.Repeat([]byte{1}, 48), body)
	})
	t.Run("request token", func(t *testing.T) {
		cc := newQReleaseTracker()
		b := New(cc, nil)
		defer b.CloseQBlockTransfers()
		exchange := &qRefusalExchange{t: t, steps: []qRefusalStep{{msg: refusal("request")}}}
		response, err := b.ReceiveQBlock2(newRequest(), SZX16, exchange, newPayload(0))
		require.NoError(t, err)
		defer cc.ReleaseMessage(response)
		require.Equal(t, codes.RequestEntityIncomplete, response.Code())
		require.Equal(t, message.Token("request"), response.Token())
	})
}

// The receiver keeps the tokens of the newest qBodyTokenWindow requests of a
// body, as many as an exchange of a UDP connection keeps routed.
func TestQBlockBodyTokensBounded(t *testing.T) {
	s := &q2BodyReceiver[*testClient]{}
	for i := range qBodyTokenWindow + 1 {
		s.rememberBodyToken(message.Token("t" + strconv.Itoa(i)))
	}
	require.Len(t, s.bodyTokens, qBodyTokenWindow)
	require.Len(t, s.bodyTokenOrder, qBodyTokenWindow)
	require.NotContains(t, s.bodyTokens, "t0")
	require.Contains(t, s.bodyTokens, "t"+strconv.Itoa(qBodyTokenWindow))
}

// A token recorded again is kept once, as the newest one, so that the
// eviction of its older entry does not forget a token still in use.
func TestQBlockBodyTokenRecordedAgain(t *testing.T) {
	s := &q2BodyReceiver[*testClient]{}
	for i := range qBodyTokenWindow - 1 {
		s.rememberBodyToken(message.Token("t" + strconv.Itoa(i)))
	}
	s.rememberBodyToken(message.Token("t1"))
	require.Len(t, s.bodyTokenOrder, qBodyTokenWindow-1, "a token is recorded once")
	s.rememberBodyToken(message.Token("new1"))
	s.rememberBodyToken(message.Token("new2"))
	require.NotContains(t, s.bodyTokens, "t0")
	require.Contains(t, s.bodyTokens, "t1", "the token recorded again is not evicted as the oldest one")
	require.Contains(t, s.bodyTokens, "t2")
	require.Len(t, s.bodyTokens, qBodyTokenWindow)
	require.Len(t, s.bodyTokenOrder, qBodyTokenWindow)
}

// Once the partial body of a notification given up would have expired, the
// transfer ends with ErrQBlockIncomplete instead of waiting on.
func TestQBlockObserveAbandonedRecoverAfterExpiry(t *testing.T) {
	exchange := &qRefusalExchange{t: t}
	s := &q2BodyReceiver[*testClient]{
		b:              New(newTestClient(), nil),
		req:            qRefusalObserveRequest(),
		exchange:       exchange,
		requestedSet:   -1,
		repeatable:     true,
		abandoned:      true,
		partialExpires: time.Now().Add(-time.Millisecond),
	}
	require.ErrorIs(t, s.recover(context.DeadlineExceeded), ErrQBlockIncomplete)
	s.partialExpires = time.Now().Add(time.Minute)
	require.NoError(t, s.recover(context.DeadlineExceeded), "a notification given up is not requested again")
	require.Empty(t, exchange.sent, "a notification given up is not requested again")
	require.Zero(t, s.retries)
}

// Once a body ends the observation, an older notification without Q-Block2
// on the registration token is ignored, as are its payloads with Q-Block2,
// and the terminal body is completed.
func TestQBlockObservePlainNotificationAfterTerminalBody(t *testing.T) {
	oldSequence := uint32(10)
	terminalPayload := func(num int64) *pool.Message {
		msg := qObservePayload(t, SZX16, num, 64, 2, nil)
		msg.SetToken([]byte("observe"))
		return msg
	}
	qRefusalReceive(t, qObservePayload(t, SZX16, 0, 48, 1, &oldSequence),
		func(response *pool.Message, _ *qRefusalExchange, err error) {
			require.NoError(t, err)
			require.Equal(t, codes.Content, response.Code())
			require.False(t, response.HasOption(message.Observe), "the terminal body ends the observation")
			body, err := response.ReadBody()
			require.NoError(t, err)
			require.Equal(t, bytes.Repeat([]byte{2}, 64), body)
		},
		qRefusalStep{msg: terminalPayload(0)},
		qRefusalStep{msg: qPlainNotification(oldSequence-1, []byte("older"))},
		qRefusalStep{msg: terminalPayload(1)},
		qRefusalStep{msg: qPlainNotification(oldSequence+1, []byte("reordered"))},
		qRefusalStep{msg: terminalPayload(2)},
		qRefusalStep{msg: terminalPayload(3)},
	)
}

// Under OSCORE, a notification given up after its NUM 0 is never asked for
// that NUM again, so a NUM 0 with its ETag and a newer sequence starts a
// newer notification of unchanged content. A NUM 0 that is not newer, or
// any NUM 0 after a notification given up without its NUM 0, which recovery
// may have asked for, is still skipped.
func TestQBlockObserveRefusalAuthenticatedSameETagNewNotification(t *testing.T) {
	payload := func(num int64, sequence uint32) *pool.Message {
		msg := qObservePayload(t, SZX16, num, 48, 1, &sequence)
		observation.SetAuthenticatedSequenceNumber(msg, uint64(sequence))
		return msg
	}
	t.Run("newer NUM 0 after NUM 0", func(t *testing.T) {
		qRefusalReceive(t, payload(0, 100), func(response *pool.Message, exchange *qRefusalExchange, err error) {
			require.NoError(t, err)
			data, err := response.ReadBody()
			require.NoError(t, err)
			require.Equal(t, bytes.Repeat([]byte{1}, 48), data)
			require.Len(t, exchange.sent, 1, "the notification given up is not requested again")
		},
			qRefusalStep{timeout: true},
			qRefusalStep{refuse: codes.ServiceUnavailable},
			qRefusalStep{msg: payload(1, 101)},
			qRefusalStep{msg: payload(0, 103)},
			qRefusalStep{msg: payload(1, 104)},
			qRefusalStep{msg: payload(2, 105)},
		)
	})
	t.Run("NUM 0 not newer", func(t *testing.T) {
		qRefusalReceive(t, payload(0, 100), func(_ *pool.Message, exchange *qRefusalExchange, err error) {
			require.ErrorIs(t, err, context.Canceled)
			require.Len(t, exchange.sent, 1, "a duplicate NUM 0 must not restart the notification given up")
		},
			qRefusalStep{timeout: true},
			qRefusalStep{refuse: codes.ServiceUnavailable},
			qRefusalStep{msg: payload(0, 100)},
			qRefusalStep{timeout: true},
		)
	})
	t.Run("newer NUM 0 on a recovery token", func(t *testing.T) {
		recovery := payload(0, 103)
		recovery.SetToken([]byte("r1"))
		qRefusalReceive(t, payload(0, 100), func(_ *pool.Message, exchange *qRefusalExchange, err error) {
			require.ErrorIs(t, err, context.Canceled)
			require.Len(t, exchange.sent, 1, "a late NUM 0 of a recovery must not restart the notification given up")
		},
			qRefusalStep{timeout: true},
			qRefusalStep{refuse: codes.ServiceUnavailable},
			qRefusalStep{msg: recovery},
			qRefusalStep{msg: payload(1, 104)},
			qRefusalStep{msg: payload(2, 105)},
		)
	})
	t.Run("given up without NUM 0", func(t *testing.T) {
		qRefusalReceive(t, payload(1, 101), func(_ *pool.Message, exchange *qRefusalExchange, err error) {
			require.ErrorIs(t, err, context.Canceled)
			require.Len(t, exchange.sent, 1, "a late NUM 0 must not restart the notification given up")
		},
			qRefusalStep{timeout: true},
			qRefusalStep{refuse: codes.ServiceUnavailable},
			qRefusalStep{msg: payload(0, 103)},
			qRefusalStep{timeout: true},
		)
	})
}

// A payload that adds no block, such as a late payload of a notification
// given up or a duplicate, does not put off the next wait: a stream of them
// neither postpones the recovery of missing payloads nor, once queued
// payloads keep arriving after the deadline, the end of a notification given
// up when its partial body would have expired.
func TestQBlockSkippedPayloadsKeepReceiveDeadline(t *testing.T) {
	sequence := uint32(10)
	late := func(num int64, delay time.Duration) qRefusalStep {
		return qRefusalStep{msg: qObservePayload(t, SZX16, num, 48, 1, &sequence), delay: delay}
	}
	t.Run("notification given up", func(t *testing.T) {
		initial := qObservePayload(t, SZX16, 0, 48, 1, &sequence)
		initial.SetOptionUint32(message.MaxAge, 1)
		qRefusalReceive(t, initial, func(_ *pool.Message, exchange *qRefusalExchange, err error) {
			require.ErrorIs(t, err, ErrQBlockIncomplete)
			require.Len(t, exchange.steps, 1, "the transfer ends at the payload received after the deadline")
			require.Len(t, exchange.deadlines, 5)
			for _, deadline := range exchange.deadlines[2:] {
				require.Equal(t, exchange.deadlines[1], deadline, "a skipped payload does not put off the next wait")
			}
			require.Len(t, exchange.sent, 1)
		},
			qRefusalStep{timeout: true}, // r1 asks for NUM 1 and 2
			qRefusalStep{refuse: codes.ServiceUnavailable},
			late(1, 5*time.Millisecond),
			late(0, 5*time.Millisecond),
			late(2, 1100*time.Millisecond), // after the partial body expired
			late(1, 0),
		)
	})
	t.Run("duplicates", func(t *testing.T) {
		qRefusalReceive(t, qObservePayload(t, SZX16, 0, 48, 1, &sequence),
			func(_ *pool.Message, exchange *qRefusalExchange, err error) {
				require.ErrorIs(t, err, context.Canceled)
				require.Len(t, exchange.deadlines, 5)
				require.Equal(t, exchange.deadlines[0], exchange.deadlines[1], "a duplicate does not put off the next wait")
				require.Equal(t, exchange.deadlines[0], exchange.deadlines[2], "a duplicate does not put off the next wait")
				require.True(t, exchange.deadlines[3].After(exchange.deadlines[0]), "a new block starts a new wait")
			},
			late(0, 5*time.Millisecond),
			late(0, 5*time.Millisecond),
			late(1, 5*time.Millisecond),
			late(1, 5*time.Millisecond),
		)
	})
}

// qCompletingRefusalExchange records the sequences up to which the replay
// state of protected payloads is retired. As the OSCORE exchange does, it
// refuses to retire a sequence already retired, which is no longer tracked.
type qCompletingRefusalExchange struct {
	*qRefusalExchange
	completed []uint64
}

func (e *qCompletingRefusalExchange) CompleteQBlock2Representation(_ message.Token, sequence uint64) error {
	if len(e.completed) > 0 && sequence <= e.completed[len(e.completed)-1] {
		return errors.New("sequence already retired")
	}
	e.completed = append(e.completed, sequence)
	return nil
}

// Giving up a protected notification retires the replay state of its
// payloads, as completing it does, so that notifications given up one after
// another do not fill the replay window of the observation.
func TestQBlockObserveRefusalRetiresReplayState(t *testing.T) {
	payload := func(num int64, etag byte, sequence uint32) *pool.Message {
		msg := qObservePayload(t, SZX16, num, 48, etag, &sequence)
		observation.SetAuthenticatedSequenceNumber(msg, uint64(sequence))
		return msg
	}
	cc := newQReleaseTracker()
	b := New(cc, nil)
	defer b.CloseQBlockTransfers()
	exchange := &qCompletingRefusalExchange{qRefusalExchange: &qRefusalExchange{t: t, steps: []qRefusalStep{
		{msg: payload(1, 1, 101)},
		{timeout: true},
		{refuse: codes.ServiceUnavailable},
		{msg: payload(0, 2, 103)},
		{msg: payload(1, 2, 104)},
		{msg: payload(2, 2, 105)},
	}}}
	response, err := b.ReceiveQBlock2(qRefusalObserveRequest(), SZX16, exchange, payload(0, 1, 100))
	require.NoError(t, err)
	defer cc.ReleaseMessage(response)
	require.Equal(t, []uint64{101, 105}, exchange.completed,
		"the notification given up is retired up to its newest payload")
	cc.requireRefusalsReleased(t, exchange.qRefusalExchange)
}

// A newer notification with Block2 is one block of its body only: it does
// not replace the notification being received or given up as if it were
// complete, and the transfer fails as for any success response without
// Q-Block2.
func TestQBlockObserveBlock2NotificationIsNotComplete(t *testing.T) {
	oldSequence, newSequence := uint32(10), uint32(11)
	block2Notification := func() *pool.Message {
		msg := qPlainNotification(newSequence, []byte("first block"))
		value, err := EncodeQBlockOption(SZX16, 0, true)
		require.NoError(t, err)
		msg.SetOptionUint32(message.Block2, value)
		return msg
	}
	tests := []struct {
		name  string
		steps []qRefusalStep
	}{
		{name: "partial body", steps: []qRefusalStep{{msg: block2Notification()}}},
		{name: "notification given up", steps: []qRefusalStep{
			{timeout: true},
			{refuse: codes.ServiceUnavailable},
			{msg: block2Notification()},
		}},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			qRefusalReceive(t, qObservePayload(t, SZX16, 0, 48, 1, &oldSequence),
				func(response *pool.Message, _ *qRefusalExchange, err error) {
					require.Nil(t, response)
					require.ErrorIs(t, err, ErrInvalidOptionBlock2)
				}, test.steps...)
		})
	}
}

// A protected notification replaced by a newer one, with Q-Block2 or in one
// message, has the replay state of its payloads retired, as one completed or
// given up has, so that notifications replaced one after another do not fill
// the replay window of the observation. A notification given up before is
// not retired again.
func TestQBlockObserveReplacementRetiresReplayState(t *testing.T) {
	payload := func(num int64, etag byte, sequence uint32) *pool.Message {
		msg := qObservePayload(t, SZX16, num, 48, etag, &sequence)
		observation.SetAuthenticatedSequenceNumber(msg, uint64(sequence))
		return msg
	}
	plain := func(sequence uint32) *pool.Message {
		msg := qPlainNotification(sequence, []byte("plain"))
		observation.SetAuthenticatedSequenceNumber(msg, uint64(sequence))
		return msg
	}
	tests := []struct {
		name  string
		steps func() []qRefusalStep
		want  []uint64
	}{
		{name: "by a body", want: []uint64{101, 105}, steps: func() []qRefusalStep {
			return []qRefusalStep{
				{msg: payload(1, 1, 101)},
				{msg: payload(0, 2, 103)},
				{msg: payload(1, 2, 104)},
				{msg: payload(2, 2, 105)},
			}
		}},
		{name: "by a notification in one message", want: []uint64{101}, steps: func() []qRefusalStep {
			return []qRefusalStep{{msg: payload(1, 1, 101)}, {msg: plain(102)}}
		}},
		{name: "given up, then by a body", want: []uint64{101, 105}, steps: func() []qRefusalStep {
			return []qRefusalStep{
				{msg: payload(1, 1, 101)},
				{timeout: true},
				{refuse: codes.ServiceUnavailable},
				{msg: payload(0, 2, 103)},
				{msg: payload(1, 2, 104)},
				{msg: payload(2, 2, 105)},
			}
		}},
		{name: "given up, then by a notification in one message", want: []uint64{101}, steps: func() []qRefusalStep {
			return []qRefusalStep{
				{msg: payload(1, 1, 101)},
				{timeout: true},
				{refuse: codes.ServiceUnavailable},
				{msg: plain(103)},
			}
		}},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			cc := newQReleaseTracker()
			b := New(cc, nil)
			defer b.CloseQBlockTransfers()
			exchange := &qCompletingRefusalExchange{qRefusalExchange: &qRefusalExchange{t: t, steps: test.steps()}}
			response, err := b.ReceiveQBlock2(qRefusalObserveRequest(), SZX16, exchange, payload(0, 1, 100))
			require.NoError(t, err)
			defer cc.ReleaseMessage(response)
			require.Empty(t, exchange.steps)
			require.Equal(t, test.want, exchange.completed,
				"the notification replaced is retired once, up to its newest payload")
			cc.requireRefusalsReleased(t, exchange.qRefusalExchange)
		})
	}
}

// A body that ends the observation carries neither Observe nor an
// authenticated sequence, so it does not take the sequence of the protected
// notification it replaces or that was given up before: that notification is
// retired once, and the body is delivered, which ends the observation.
func TestQBlockObserveTerminalBodyAfterProtectedNotification(t *testing.T) {
	payload := func(num int64, sequence uint32) *pool.Message {
		msg := qObservePayload(t, SZX16, num, 48, 1, &sequence)
		observation.SetAuthenticatedSequenceNumber(msg, uint64(sequence))
		return msg
	}
	terminalPayload := func(num int64) *pool.Message {
		msg := qObservePayload(t, SZX16, num, 64, 2, nil)
		msg.SetToken([]byte("observe"))
		return msg
	}
	tests := []struct {
		name  string
		steps []qRefusalStep
	}{
		{name: "replacing the notification"},
		{name: "after the notification is given up", steps: []qRefusalStep{
			{timeout: true},
			{refuse: codes.ServiceUnavailable},
		}},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			cc := newQReleaseTracker()
			b := New(cc, nil)
			defer b.CloseQBlockTransfers()
			steps := append([]qRefusalStep{{msg: payload(1, 101)}}, test.steps...)
			for num := range int64(4) {
				steps = append(steps, qRefusalStep{msg: terminalPayload(num)})
			}
			exchange := &qCompletingRefusalExchange{qRefusalExchange: &qRefusalExchange{t: t, steps: steps}}
			response, err := b.ReceiveQBlock2(qRefusalObserveRequest(), SZX16, exchange, payload(0, 100))
			require.NoError(t, err)
			defer cc.ReleaseMessage(response)
			require.Equal(t, codes.Content, response.Code())
			require.False(t, response.HasOption(message.Observe), "the terminal body ends the observation")
			_, authenticated := observation.AuthenticatedSequenceNumber(response.Context())
			require.False(t, authenticated)
			body, err := response.ReadBody()
			require.NoError(t, err)
			require.Equal(t, bytes.Repeat([]byte{2}, 64), body)
			require.Empty(t, exchange.steps)
			require.Equal(t, []uint64{101}, exchange.completed,
				"the notification replaced or given up is retired once")
			cc.requireRefusalsReleased(t, exchange.qRefusalExchange)
		})
	}
}
