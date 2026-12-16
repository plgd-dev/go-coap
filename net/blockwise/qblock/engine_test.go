package qblock

import (
	"bytes"
	"context"
	"errors"
	"io"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/plgd-dev/go-coap/v3/message"
	"github.com/plgd-dev/go-coap/v3/message/codes"
	"github.com/plgd-dev/go-coap/v3/message/pool"
	"github.com/plgd-dev/go-coap/v3/net/responsewriter"
	"github.com/plgd-dev/go-coap/v3/tcp/coder"
	udpcoder "github.com/plgd-dev/go-coap/v3/udp/coder"
	"github.com/stretchr/testify/require"
)

type qTestTransport struct {
	*testClient
	jobs map[string]qBlockTestJob
	sent []*pool.Message
	// delayQBlockHook, if set, runs before DelayQBlock changes a deadline.
	delayQBlockHook func(string)
	// releaseHook, if set, runs before a message is released.
	releaseHook func(*pool.Message)
	// sendQBlockHook, if set, runs after SendQBlock records a message as sent.
	sendQBlockHook func(*pool.Message)
	scheduleErr    error
	// datagramLimit, if not 0, is the datagram budget ValidateQBlockDatagram
	// checks a message against, as the UDP connection does.
	datagramLimit int
	// sentContexts holds the context of each message in sent.
	sentContexts []context.Context
	// scheduleHook, if set, runs after a job is scheduled, before
	// ScheduleQBlockKept returns.
	scheduleHook func(key string)
	// beforeScheduleHook, if set, runs when ScheduleQBlockKept is called,
	// before it schedules the job.
	beforeScheduleHook func(key string)
	// cancelHook, if set, runs when CancelQBlock is called, before it
	// removes the job.
	cancelHook func(key string)
	// sendErr, if set, is the error SendQBlock fails with.
	sendErr error
	// scheduleCap, if set, is the number of jobs the scheduler holds.
	scheduleCap int
	// sendHook, if set, runs when SendQBlock is called, before it sends.
	sendHook func()
	// maxDatagramSize, if set, is the datagram limit QBlockMaxDatagramSize
	// gives.
	maxDatagramSize uint32
	// maxDatagramSizeHook, if set, runs when QBlockMaxDatagramSize is
	// called, as when a missing-payload report is encoded.
	maxDatagramSizeHook func()
}

func (c *qTestTransport) ValidateQBlockDatagram(m *pool.Message) error {
	if c.datagramLimit == 0 {
		return nil
	}
	wire, err := m.MarshalWithEncoder(udpcoder.DefaultCoder)
	if err != nil {
		return err
	}
	if len(wire) > c.datagramLimit {
		return ErrQBlockTooLarge
	}
	return nil
}

func (c *qTestTransport) ReleaseMessage(m *pool.Message) {
	if c.releaseHook != nil {
		c.releaseHook(m)
	}
	c.testClient.ReleaseMessage(m)
}

func (c *qTestTransport) QBlockMaxDatagramSize() uint32 {
	if hook := c.maxDatagramSizeHook; hook != nil {
		hook()
	}
	return c.maxDatagramSize
}

type testClient struct {
	p *pool.Pool
	// acquireHook, if set, runs whenever a message is acquired.
	acquireHook func()
}

func newTestClient() *testClient {
	return &testClient{p: pool.New(100, 1024)}
}

func (c *testClient) AcquireMessage(ctx context.Context) *pool.Message {
	if c.acquireHook != nil {
		c.acquireHook()
	}
	return c.p.AcquireMessage(ctx)
}

func (c *testClient) ReleaseMessage(m *pool.Message) {
	c.p.ReleaseMessage(m)
}

type qBlockTestJob struct {
	deadline time.Time
	run      func() error
}

const (
	q2TestTokenAlpha = "alpha-token"
	q2TestTokenBeta  = "beta-token"
)

func (c *qTestTransport) OpenQBlockExchange(context.Context, message.Token) (Exchange, error) {
	return nil, errors.New("not used")
}

func (c *qTestTransport) ScheduleQBlock(key string, deadline time.Time, run func() error) error {
	_, err := c.ScheduleQBlockKept(key, deadline, run)
	return err
}

func (c *qTestTransport) ScheduleQBlockKept(key string, deadline time.Time, run func() error) (bool, error) {
	if hook := c.beforeScheduleHook; hook != nil {
		hook(key)
	}
	if c.scheduleErr != nil {
		return false, c.scheduleErr
	}
	if _, exists := c.jobs[key]; !exists && c.scheduleCap > 0 && len(c.jobs) >= c.scheduleCap {
		return false, ErrQBlockScheduleFull
	}
	if old, ok := c.jobs[key]; ok && old.deadline.Before(deadline) {
		return true, nil
	}
	c.jobs[key] = qBlockTestJob{deadline, run}
	if hook := c.scheduleHook; hook != nil {
		hook(key)
	}
	return false, nil
}

func (c *qTestTransport) CancelQBlock(key string) {
	if hook := c.cancelHook; hook != nil {
		hook(key)
	}
	delete(c.jobs, key)
}

func (c *qTestTransport) DelayQBlock(key string, deadline time.Time) {
	if c.delayQBlockHook != nil {
		c.delayQBlockHook(key)
	}
	if job, ok := c.jobs[key]; ok && job.deadline.Before(deadline) {
		job.deadline = deadline
		c.jobs[key] = job
	}
}

func (c *qTestTransport) SendQBlock(msg *pool.Message) error {
	if hook := c.sendHook; hook != nil {
		hook()
	}
	if c.sendErr != nil {
		return c.sendErr
	}
	if msg.Context() == nil {
		return errors.New("scheduled Q-Block response has nil context")
	}
	cloned := pool.NewMessage(context.Background())
	if err := msg.Clone(cloned); err != nil {
		return err
	}
	// The UDP connection sets the message ID and then writes nothing over its
	// datagram budget.
	if cloned.MessageID() < 0 {
		cloned.SetMessageID(0)
	}
	if err := c.ValidateQBlockDatagram(cloned); err != nil {
		return err
	}
	c.sent = append(c.sent, cloned)
	c.sentContexts = append(c.sentContexts, msg.Context())
	if c.sendQBlockHook != nil {
		c.sendQBlockHook(cloned)
	}
	return nil
}

func qTestRequest(t *testing.T, token string, controls ...struct {
	num  int64
	more bool
},
) *pool.Message {
	t.Helper()
	req := pool.NewMessage(context.Background())
	req.SetCode(codes.GET)
	req.SetType(message.NonConfirmable)
	req.SetToken([]byte(token))
	require.NoError(t, req.SetPath("/q"))
	for _, control := range controls {
		value, err := EncodeQBlockOption(SZX16, control.num, control.more)
		require.NoError(t, err)
		req.AddOptionUint32(message.QBlock2, value)
	}
	return req
}

func TestQBlock2RequestedSets(t *testing.T) {
	type control = struct {
		num  int64
		more bool
	}
	for _, tc := range []struct {
		name     string
		controls []control
		want     []int64
		whole    bool
		invalid  bool
	}{
		{"body", []control{{0, true}}, []int64{0, 1, 2, 3, 4, 5, 6, 7, 8, 9}, true, false},
		{"continue", []control{{10, true}}, []int64{10, 11, 12, 13, 14, 15, 16, 17, 18, 19}, true, false},
		{"remainder", []control{{13, true}}, []int64{13, 14, 15, 16, 17, 18, 19}, false, false},
		{"overlap", []control{{6, true}, {8, false}}, []int64{6, 7, 8, 9}, false, false},
		{"single", []control{{13, false}}, []int64{13}, false, false},
		{"duplicate", []control{{3, false}, {3, false}}, nil, false, true},
		{"descending", []control{{3, false}, {1, false}}, nil, false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			nums, whole, err := New(newTestClient(), nil).q2RequestedBlocks(qTestRequest(t, "a", tc.controls...), SZX16, 32)
			if tc.invalid {
				require.Error(t, err)
				return
			}
			require.NoError(t, err)
			require.Equal(t, tc.want, nums)
			require.Equal(t, tc.whole, whole)
		})
	}
}

func TestQBlock2BurstPacingRecoveryAndChangedToken(t *testing.T) {
	cc := &qTestTransport{testClient: newTestClient(), jobs: make(map[string]qBlockTestJob)}
	b := New(cc, func(error) {})
	defer b.CloseQBlockTransfers()
	body := bytes.Repeat([]byte{7}, 32*16)
	calls := 0
	handler := func(w *responsewriter.ResponseWriter[*qTestTransport], _ *pool.Message) {
		calls++
		require.NoError(t, w.SetResponse(codes.Content, message.AppOctets, bytes.NewReader(body)))
		w.Message().SetObserve(2)
	}
	invoke := func(req *pool.Message) *pool.Message {
		w := responsewriter.New(cc.AcquireMessage(req.Context()), cc)
		require.NoError(t, b.handleQBlock2(w, req, SZX16, nil, handler))
		return w.Message()
	}
	type control = struct {
		num  int64
		more bool
	}
	first := invoke(qTestRequest(t, "first", control{0, true}))
	etag, err := first.GetOptionBytes(message.ETag)
	require.NoError(t, err)
	require.Len(t, cc.jobs, 1)
	runJob := func() time.Time {
		require.Len(t, cc.jobs, 1)
		for key, job := range cc.jobs {
			delete(cc.jobs, key)
			require.NoError(t, job.run())
			return job.deadline
		}
		return time.Time{}
	}
	runJob()
	require.Len(t, cc.sent, 9)
	for _, job := range cc.jobs {
		require.GreaterOrEqual(t, time.Until(job.deadline), 1900*time.Millisecond)
		require.LessOrEqual(t, time.Until(job.deadline), 3*time.Second)
	}
	cc.sent = nil
	second := invoke(qTestRequest(t, "changed", control{10, true}))
	require.Equal(t, message.Token("changed"), second.Token())
	require.Less(t, time.Until(runJob()), 100*time.Millisecond)
	require.Len(t, cc.sent, 9)
	for i, msg := range cc.sent {
		value, err := msg.GetOptionUint32(message.QBlock2)
		require.NoError(t, err)
		_, num, _, err := DecodeQBlockOption(value)
		require.NoError(t, err)
		require.Equal(t, int64(i+11), num)
		require.Equal(t, message.Token("changed"), msg.Token())
		gotETag, err := msg.GetOptionBytes(message.ETag)
		require.NoError(t, err)
		require.Equal(t, etag, gotETag)
		require.True(t, msg.HasOption(message.Observe))
	}
	cc.jobs = make(map[string]qBlockTestJob)
	cc.sent = nil
	recovery := invoke(qTestRequest(t, "recover", control{4, true}, control{6, false}))
	require.False(t, recovery.HasOption(message.Observe))
	runJob()
	require.Len(t, cc.sent, 5)
	for i, msg := range cc.sent {
		value, err := msg.GetOptionUint32(message.QBlock2)
		require.NoError(t, err)
		_, num, _, err := DecodeQBlockOption(value)
		require.NoError(t, err)
		require.Equal(t, int64(i+5), num)
		require.False(t, msg.HasOption(message.Observe))
	}
	cc.sent = nil
	invoke(qTestRequest(t, "spanning", control{4, true}, control{13, true}))
	runJob()
	require.Len(t, cc.sent, 5, "finish the first recovery set before the next set")
	for _, job := range cc.jobs {
		require.GreaterOrEqual(t, time.Until(job.deadline), 1900*time.Millisecond)
	}
	runJob()
	require.Len(t, cc.sent, 12, "recover both disjoint payload sets")
	for i, msg := range cc.sent[5:] {
		value, err := msg.GetOptionUint32(message.QBlock2)
		require.NoError(t, err)
		_, num, _, err := DecodeQBlockOption(value)
		require.NoError(t, err)
		require.Equal(t, int64(i+13), num)
	}
	require.Equal(t, 1, calls, "recovery must reuse the immutable response")
}

func TestQBlock2RecoveryServesExplicitBlocksAfterBound(t *testing.T) {
	cc := &qTestTransport{testClient: newTestClient(), jobs: make(map[string]qBlockTestJob)}
	b := New(cc, func(error) {})
	defer b.CloseQBlockTransfers()
	config := DefaultConfig()
	config.MaxPayloads = maxQBlockPayloads
	require.NoError(t, b.SetConfig(config))
	body := bytes.Repeat([]byte{7}, 700*16)
	handler := func(w *responsewriter.ResponseWriter[*qTestTransport], _ *pool.Message) {
		require.NoError(t, w.SetResponse(codes.Content, message.AppOctets, bytes.NewReader(body)))
	}
	invoke := func(req *pool.Message) int64 {
		w := responsewriter.New(cc.AcquireMessage(req.Context()), cc)
		require.NoError(t, b.handleQBlock2(w, req, SZX16, nil, handler))
		value, err := w.Message().GetOptionUint32(message.QBlock2)
		require.NoError(t, err)
		_, num, _, err := DecodeQBlockOption(value)
		require.NoError(t, err)
		return num
	}
	invoke(qTestRequest(t, "first", q2Control{0, true}))
	cc.jobs = make(map[string]qBlockTestJob)
	cc.sent = nil

	// 1/M implies 2..255 and 257/M implies 258..259, which uses up the bound
	// of implied blocks; the explicitly requested block 600 is still sent.
	first := invoke(qTestRequest(t, "recover", q2Control{1, true}, q2Control{257, true}, q2Control{600, false}))
	for range 10 {
		for key, job := range cc.jobs {
			delete(cc.jobs, key)
			require.NoError(t, job.run())
		}
	}
	require.Empty(t, cc.jobs)
	got := make([]int64, 0, 1+len(cc.sent))
	got = append(got, first)
	for _, msg := range cc.sent {
		value, err := msg.GetOptionUint32(message.QBlock2)
		require.NoError(t, err)
		_, num, _, err := DecodeQBlockOption(value)
		require.NoError(t, err)
		got = append(got, num)
	}
	require.Equal(t, append(q2Range(1, 255), 257, 258, 259, 600), got)

	// An option past the bound is still validated: a block number that does
	// not increase is answered with 4.00 (RFC 9177 Section 4.4).
	w := responsewriter.New(cc.AcquireMessage(context.Background()), cc)
	b.dispatchQBlock2(w, qTestRequest(t, "invalid",
		q2Control{1, true}, q2Control{257, true}, q2Control{600, false}, q2Control{600, false}), SZX16, nil, handler)
	require.Equal(t, codes.BadRequest, w.Message().Code())
}

func TestQBlockTransferLifecycleBudget(t *testing.T) {
	bytesBefore, transfersBefore := qRetainedBytes.Load(), qRetainedTransfers.Load()
	cc := newTestClient()
	b := New(cc, func(error) {})
	response := cc.AcquireMessage(context.Background())
	response.SetCode(codes.Content)
	response.SetBody(bytes.NewReader(bytes.Repeat([]byte{1}, 1024)))
	require.NoError(t, b.cacheQBlock2Response(response.Context(), "body", "identity", response, message.NonConfirmable, SZX16))
	require.Equal(t, bytesBefore+1024, qRetainedBytes.Load())
	require.Equal(t, transfersBefore+1, qRetainedTransfers.Load())
	b.CheckExpirations(time.Now().Add(61 * time.Second))
	require.Equal(t, bytesBefore, qRetainedBytes.Load())
	require.Equal(t, transfersBefore, qRetainedTransfers.Load())
	require.NoError(t, b.cacheQBlock2Response(response.Context(), "body", "identity", response, message.NonConfirmable, SZX16))
	b.CloseQBlockTransfers()
	b.CloseQBlockTransfers()
	require.ErrorIs(t, b.cacheQBlock2Response(response.Context(), "body", "identity", response, message.NonConfirmable, SZX16), context.Canceled)
	require.Equal(t, bytesBefore, qRetainedBytes.Load())
	require.Equal(t, transfersBefore, qRetainedTransfers.Load())
}

func TestQBlock2NewRequestWithPayloadIsNotResumed(t *testing.T) {
	type control = struct {
		num  int64
		more bool
	}
	for _, code := range []codes.Code{codes.POST, codes.PUT, codes.FETCH, codes.PATCH, codes.IPATCH} {
		for _, tc := range []struct {
			name string
			more bool
		}{{"whole-body", true}, {"first-block", false}} {
			t.Run(code.String()+"/"+tc.name, func(t *testing.T) {
				cc := &qTestTransport{testClient: newTestClient(), jobs: make(map[string]qBlockTestJob)}
				b := New(cc, func(error) {})
				defer b.CloseQBlockTransfers()
				calls := 0
				handler := func(w *responsewriter.ResponseWriter[*qTestTransport], r *pool.Message) {
					calls++
					payload, err := io.ReadAll(r.Body())
					require.NoError(t, err)
					require.NoError(t, w.SetResponse(codes.Changed, message.AppOctets, bytes.NewReader(bytes.Repeat(payload, 64))))
				}
				invoke := func(token, payload string, more bool) *pool.Message {
					req := qTestRequest(t, token, control{0, more})
					req.SetCode(code)
					req.SetBody(bytes.NewReader([]byte(payload)))
					w := responsewriter.New(cc.AcquireMessage(req.Context()), cc)
					require.NoError(t, b.handleQBlock2(w, req, SZX16, nil, handler))
					cc.ReleaseMessage(req)
					return w.Message()
				}
				first := invoke(q2TestTokenAlpha, "A", true)
				cc.ReleaseMessage(first)
				second := invoke(q2TestTokenBeta, "B", tc.more)
				defer cc.ReleaseMessage(second)
				require.Equal(t, 2, calls, "a new request must reach the handler")
				body, err := io.ReadAll(second.Body())
				require.NoError(t, err)
				require.Equal(t, bytes.Repeat([]byte("B"), 16), body)

				for _, expected := range []struct {
					token   string
					payload byte
				}{{q2TestTokenAlpha, 'A'}, {q2TestTokenBeta, 'B'}} {
					recovery := qTestRequest(t, expected.token, control{1, false})
					recovery.SetCode(code)
					w := responsewriter.New(cc.AcquireMessage(recovery.Context()), cc)
					require.NoError(t, b.handleQBlock2(w, recovery, SZX16, nil, handler))
					cc.ReleaseMessage(recovery)
					defer cc.ReleaseMessage(w.Message())
					require.Equal(t, 2, calls, "recovery must reuse its original cached response")
					recoveredBody, err := io.ReadAll(w.Message().Body())
					require.NoError(t, err)
					require.Equal(t, bytes.Repeat([]byte{expected.payload}, 16), recoveredBody)
				}
			})
		}
	}
}

func TestQBlock2NewRequestWithSameTokenReplacesCachedResponse(t *testing.T) {
	cc := &qTestTransport{testClient: newTestClient(), jobs: make(map[string]qBlockTestJob)}
	b := New(cc, func(error) {})
	defer b.CloseQBlockTransfers()
	calls := 0
	handler := func(w *responsewriter.ResponseWriter[*qTestTransport], r *pool.Message) {
		calls++
		payload, err := io.ReadAll(r.Body())
		require.NoError(t, err)
		require.NoError(t, w.SetResponse(codes.Changed, message.AppOctets, bytes.NewReader(bytes.Repeat(payload, 32))))
	}
	invoke := func(payload string, num int64, messageID int32) *pool.Message {
		req := qTestRequest(t, "same", struct {
			num  int64
			more bool
		}{num, false})
		req.SetMessageID(messageID)
		req.SetCode(codes.POST)
		if num == 0 {
			req.SetBody(bytes.NewReader([]byte(payload)))
		}
		w := responsewriter.New(cc.AcquireMessage(req.Context()), cc)
		require.NoError(t, b.handleQBlock2(w, req, SZX16, nil, handler))
		cc.ReleaseMessage(req)
		return w.Message()
	}

	first := invoke("A", 0, 1)
	cc.ReleaseMessage(first)
	second := invoke("B", 0, 2)
	defer cc.ReleaseMessage(second)
	require.Equal(t, 2, calls)
	body, err := io.ReadAll(second.Body())
	require.NoError(t, err)
	require.Equal(t, bytes.Repeat([]byte("B"), 16), body)

	recovery := invoke("", 1, 3)
	defer cc.ReleaseMessage(recovery)
	require.Equal(t, 2, calls, "same-token continuation must use the replacement response")
	recoveredBody, err := io.ReadAll(recovery.Body())
	require.NoError(t, err)
	require.Equal(t, bytes.Repeat([]byte("B"), 16), recoveredBody)
}

func TestQBlock2RetransmittedNewRequestReusesCachedResponse(t *testing.T) {
	cc := &qTestTransport{testClient: newTestClient(), jobs: make(map[string]qBlockTestJob)}
	b := New(cc, func(error) {})
	defer b.CloseQBlockTransfers()
	calls := 0
	handler := func(w *responsewriter.ResponseWriter[*qTestTransport], r *pool.Message) {
		calls++
		payload, err := io.ReadAll(r.Body())
		require.NoError(t, err)
		require.NoError(t, w.SetResponse(codes.Changed, message.AppOctets, bytes.NewReader(bytes.Repeat(payload, 32))))
	}
	send := func() *pool.Message {
		req := qTestRequest(t, "retry", struct {
			num  int64
			more bool
		}{0, false})
		req.SetMessageID(42)
		req.SetType(message.Confirmable)
		req.SetCode(codes.POST)
		req.SetBody(bytes.NewReader([]byte("A")))
		response := cc.AcquireMessage(req.Context())
		response.SetType(message.Confirmable)
		response.SetMessageID(req.MessageID())
		w := responsewriter.New(response, cc)
		require.NoError(t, b.handleQBlock2(w, req, SZX16, nil, handler))
		cc.ReleaseMessage(req)
		return w.Message()
	}

	first := send()
	defer cc.ReleaseMessage(first)
	retransmission := send()
	defer cc.ReleaseMessage(retransmission)
	require.Equal(t, 1, calls, "a retransmission must not repeat application effects")
	require.Equal(t, int32(42), first.MessageID())
	require.Equal(t, message.Confirmable, first.Type())
	require.Equal(t, first.MessageID(), retransmission.MessageID())
	require.Equal(t, first.Type(), retransmission.Type())
	body, err := io.ReadAll(retransmission.Body())
	require.NoError(t, err)
	require.Equal(t, bytes.Repeat([]byte("A"), 16), body)
	require.Len(t, b.q2Senders, 1)
}

func TestQBlock2NegotiatedSZXDifferentMessageIDsAreNewRequests(t *testing.T) {
	cc := &qTestTransport{testClient: newTestClient(), jobs: make(map[string]qBlockTestJob)}
	b := New(cc, func(error) {})
	defer b.CloseQBlockTransfers()
	handlerCalls := 0
	handler := func(w *responsewriter.ResponseWriter[*qTestTransport], r *pool.Message) {
		handlerCalls++
		payload, err := io.ReadAll(r.Body())
		require.NoError(t, err)
		require.NoError(t, w.SetResponse(codes.Changed, message.AppOctets, bytes.NewReader(bytes.Repeat(payload, 32))))
	}
	send := func(messageID int32, payload string) *pool.Message {
		req := qTestRequest(t, "negotiated", struct {
			num  int64
			more bool
		}{0, false})
		req.SetMessageID(messageID)
		req.SetCode(codes.POST)
		req.SetBody(bytes.NewReader([]byte(payload)))
		value, err := EncodeQBlockOption(SZX32, 0, false)
		require.NoError(t, err)
		req.SetOptionUint32(message.QBlock2, value)
		w := responsewriter.New(cc.AcquireMessage(req.Context()), cc)
		require.NoError(t, b.handleQBlock2(w, req, SZX16, nil, handler))
		cc.ReleaseMessage(req)
		return w.Message()
	}

	first := send(21, "A")
	cc.ReleaseMessage(first)
	second := send(22, "B")
	defer cc.ReleaseMessage(second)
	require.Equal(t, 2, handlerCalls, "distinct request MIDs must invoke the handler independently")
	body, err := io.ReadAll(second.Body())
	require.NoError(t, err)
	require.Equal(t, bytes.Repeat([]byte("B"), 16), body)
}

func TestQBlock2NegotiatedSZXRetransmissionReusesCachedResponse(t *testing.T) {
	cc := &qTestTransport{testClient: newTestClient(), jobs: make(map[string]qBlockTestJob)}
	b := New(cc, func(error) {})
	defer b.CloseQBlockTransfers()
	handlerCalls := 0
	handler := func(w *responsewriter.ResponseWriter[*qTestTransport], r *pool.Message) {
		handlerCalls++
		payload, err := io.ReadAll(r.Body())
		require.NoError(t, err)
		require.NoError(t, w.SetResponse(codes.Changed, message.AppOctets, bytes.NewReader(bytes.Repeat(payload, 32))))
	}
	send := func() *pool.Message {
		req := qTestRequest(t, "negotiated-retry", struct {
			num  int64
			more bool
		}{0, false})
		req.SetMessageID(23)
		req.SetCode(codes.POST)
		req.SetBody(bytes.NewReader([]byte("A")))
		value, err := EncodeQBlockOption(SZX32, 0, false)
		require.NoError(t, err)
		req.SetOptionUint32(message.QBlock2, value)
		w := responsewriter.New(cc.AcquireMessage(req.Context()), cc)
		require.NoError(t, b.handleQBlock2(w, req, SZX16, nil, handler))
		cc.ReleaseMessage(req)
		return w.Message()
	}

	first := send()
	defer cc.ReleaseMessage(first)
	retransmission := send()
	defer cc.ReleaseMessage(retransmission)
	require.Equal(t, 1, handlerCalls, "same-MID retransmission must reuse the cached response")
	body, err := io.ReadAll(retransmission.Body())
	require.NoError(t, err)
	require.Equal(t, bytes.Repeat([]byte("A"), 16), body)
}

func TestQBlock2BodyMethodRecoveryWithoutRetainedResponse(t *testing.T) {
	type control = struct {
		num  int64
		more bool
	}
	tests := []struct {
		name     string
		code     codes.Code
		szx      SZX
		controls []control
		size1    bool
		payload  []byte
		// observe, when not nil, is the value of an Observe option.
		observe *uint32
		// handlerRuns is false when the request must be refused with 4.00.
		handlerRuns bool
	}{
		{name: "POST block 0 only", code: codes.POST, controls: []control{{0, false}}},
		{name: "PUT block 0 only", code: codes.PUT, controls: []control{{0, false}}},
		{name: "PATCH block 0 only", code: codes.PATCH, controls: []control{{0, false}}},
		{name: "iPATCH block 0 only", code: codes.IPATCH, controls: []control{{0, false}}},
		{name: "FETCH block 0 only", code: codes.FETCH, controls: []control{{0, false}}},
		{name: "POST block 0 only with negotiated SZX", code: codes.POST, szx: SZX1024, controls: []control{{0, false}}},
		{name: "POST block 0 only with empty body", code: codes.POST, controls: []control{{0, false}}, payload: []byte{}},
		{name: "POST upload recovery entire body with Size1", code: codes.POST, controls: []control{{0, true}}, size1: true},
		{name: "POST several Q-Block2", code: codes.POST, controls: []control{{0, false}, {1, false}}},
		{name: "POST nonzero NUM", code: codes.POST, controls: []control{{1, false}}},
		{name: "fresh bodyless POST entire body", code: codes.POST, controls: []control{{0, true}}, handlerRuns: true},
		{name: "fresh bodyless PUT entire body", code: codes.PUT, controls: []control{{0, true}}, handlerRuns: true},
		{name: "fresh bodyless FETCH entire body", code: codes.FETCH, controls: []control{{0, true}}, handlerRuns: true},
		{name: "fresh bodyless PATCH entire body", code: codes.PATCH, controls: []control{{0, true}}, handlerRuns: true},
		{name: "fresh bodyless iPATCH entire body", code: codes.IPATCH, controls: []control{{0, true}}, handlerRuns: true},
		{
			name: "fresh bodyless POST entire body with negotiated SZX", code: codes.POST, szx: SZX1024,
			controls: []control{{0, true}}, handlerRuns: true,
		},
		{
			name: "POST with payload", code: codes.POST, controls: []control{{0, false}}, size1: true,
			payload: []byte("p"), handlerRuns: true,
		},
		{name: "FETCH with payload", code: codes.FETCH, controls: []control{{0, false}}, payload: []byte("p"), handlerRuns: true},
		{name: "GET block 0 only", code: codes.GET, controls: []control{{0, false}}, handlerRuns: true},
		// A request for missing blocks must not carry Observe (RFC 9177
		// Section 4.5), so a request with Observe is never one.
		{
			name: "bodyless FETCH observe registration block 0 only", code: codes.FETCH,
			controls: []control{{0, false}}, observe: new(uint32(0)), handlerRuns: true,
		},
		{
			name: "bodyless FETCH observe deregistration block 0 only", code: codes.FETCH,
			controls: []control{{0, false}}, observe: new(uint32(1)), handlerRuns: true,
		},
		{
			name: "bodyless POST observe registration block 0 only", code: codes.POST,
			controls: []control{{0, false}}, observe: new(uint32(0)), handlerRuns: true,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			request := pool.NewMessage(context.Background())
			request.SetCode(tt.code)
			request.SetType(message.NonConfirmable)
			request.SetToken([]byte("recovery"))
			require.NoError(t, request.SetPath("/q"))
			szx := SZX16
			if tt.szx != 0 {
				szx = tt.szx
			}
			for _, c := range tt.controls {
				value, err := EncodeQBlockOption(szx, c.num, c.more)
				require.NoError(t, err)
				request.AddOptionUint32(message.QBlock2, value)
			}
			if tt.size1 {
				request.SetOptionUint32(message.Size1, 1)
			}
			if tt.observe != nil {
				request.SetObserve(*tt.observe)
			}
			if tt.payload != nil {
				request.SetBody(bytes.NewReader(tt.payload))
			}

			cc := &qTestTransport{testClient: newTestClient(), jobs: make(map[string]qBlockTestJob)}
			b := New(cc, func(error) {})
			defer b.CloseQBlockTransfers()
			calls := 0
			handler := func(w *responsewriter.ResponseWriter[*qTestTransport], _ *pool.Message) {
				calls++
				require.NoError(t, w.SetResponse(codes.Changed, message.AppOctets, bytes.NewReader([]byte("ok"))))
			}
			w := responsewriter.New(cc.AcquireMessage(request.Context()), cc)
			defer cc.ReleaseMessage(w.Message())
			b.dispatchQBlock2(w, request, SZX16, nil, handler)
			if !tt.handlerRuns {
				require.Zero(t, calls, "a request for blocks without a retained response must not run the handler")
				require.Equal(t, codes.BadRequest, w.Message().Code())
				require.False(t, w.Message().HasOption(message.QBlock2))
				return
			}
			require.Equal(t, 1, calls)
			require.Equal(t, codes.Changed, w.Message().Code())
		})
	}
}

// qBodyMethodTestRequest builds a POST with a Request-Tag and a Content-Format,
// as the go-coap client sends a request and its requests for blocks.
func qBodyMethodTestRequest(t *testing.T, token string, messageID int32, payload []byte, size1 bool, controls ...struct {
	num  int64
	more bool
},
) *pool.Message {
	t.Helper()
	req := qTestRequest(t, token, controls...)
	req.SetMessageID(messageID)
	req.SetCode(codes.POST)
	req.SetContentFormat(message.AppCBOR)
	require.NoError(t, req.SetRequestTag([]byte("tag")))
	if size1 {
		req.SetOptionUint32(message.Size1, 1)
	}
	if payload != nil {
		req.SetBody(bytes.NewReader(payload))
	}
	return req
}

func TestQBlock2BodyMethodBlockRequestUsesRetainedResponse(t *testing.T) {
	type control = struct {
		num  int64
		more bool
	}
	tests := []struct {
		name string
		// newToken sends the request for blocks with a token other than the
		// one of the first request.
		newToken bool
		size1    bool
		control  control
		// noRequestTag sends both requests without a Request-Tag.
		noRequestTag bool
	}{
		{name: "same token block 0 only", control: control{0, false}},
		{name: "new token block 0 only", newToken: true, control: control{0, false}},
		{name: "new token upload recovery entire body with Size1", newToken: true, size1: true, control: control{0, true}},
		{
			name: "same token entire body with Size1 without Request-Tag", size1: true,
			control: control{0, true}, noRequestTag: true,
		},
		{
			name: "new token entire body with Size1 without Request-Tag", newToken: true, size1: true,
			control: control{0, true}, noRequestTag: true,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cc := &qTestTransport{testClient: newTestClient(), jobs: make(map[string]qBlockTestJob)}
			b := New(cc, func(error) {})
			defer b.CloseQBlockTransfers()
			calls := 0
			handler := func(w *responsewriter.ResponseWriter[*qTestTransport], _ *pool.Message) {
				calls++
				require.NoError(t, w.SetResponse(codes.Changed, message.AppOctets, bytes.NewReader(bytes.Repeat([]byte("A"), 64))))
			}
			send := func(req *pool.Message) *pool.Message {
				if tt.noRequestTag {
					req.Remove(message.RequestTag)
				}
				w := responsewriter.New(cc.AcquireMessage(req.Context()), cc)
				b.dispatchQBlock2(w, req, SZX16, nil, handler)
				cc.ReleaseMessage(req)
				return w.Message()
			}

			first := send(qBodyMethodTestRequest(t, "retained", 31, []byte("p"), false, control{0, true}))
			defer cc.ReleaseMessage(first)
			require.Equal(t, codes.Changed, first.Code())
			// A request for blocks without the payload is answered from the
			// retained response, also under a new token with the same
			// Request-Tag and Content-Format. A Size1 option marks it as such
			// even with M set and without a Request-Tag, so it does not
			// discard the retained response as a new request would.
			token := "retained"
			if tt.newToken {
				token = "recovery"
			}
			block := send(qBodyMethodTestRequest(t, token, 32, nil, tt.size1, tt.control))
			defer cc.ReleaseMessage(block)
			require.Equal(t, 1, calls, "a request for a retained block must not rerun the handler")
			require.Equal(t, codes.Changed, block.Code())
			value, err := block.GetOptionUint32(message.QBlock2)
			require.NoError(t, err)
			_, num, _, err := DecodeQBlockOption(value)
			require.NoError(t, err)
			require.Zero(t, num)
			body, err := io.ReadAll(block.Body())
			require.NoError(t, err)
			require.Equal(t, bytes.Repeat([]byte("A"), 16), body)
		})
	}
}

func TestQBlock2NegotiatedSZXHijackedRequestBodyIsIndependent(t *testing.T) {
	cc := &qTestTransport{testClient: newTestClient(), jobs: make(map[string]qBlockTestJob)}
	b := New(cc, func(error) {})
	defer b.CloseQBlockTransfers()

	makeWireRequest := func(payload []byte) []byte {
		t.Helper()
		wireRequest := pool.NewMessage(context.Background())
		wireRequest.SetCode(codes.POST)
		wireRequest.SetType(message.Confirmable)
		wireRequest.SetToken([]byte("bodycopy"))
		value, err := EncodeQBlockOption(SZX32, 0, false)
		require.NoError(t, err)
		wireRequest.SetOptionUint32(message.QBlock2, value)
		wireRequest.SetBody(bytes.NewReader(payload))
		wire, err := wireRequest.MarshalWithEncoder(coder.DefaultCoder)
		require.NoError(t, err)
		return wire
	}

	payload := []byte("first request payload")
	request := cc.AcquireMessage(context.Background())
	defer cc.ReleaseMessage(request)
	_, err := request.UnmarshalWithDecoder(coder.DefaultCoder, makeWireRequest(payload))
	require.NoError(t, err)
	writer := responsewriter.New(cc.AcquireMessage(request.Context()), cc)
	defer cc.ReleaseMessage(writer.Message())

	var hijacked *pool.Message
	require.NoError(t, b.handleQBlock2(writer, request, SZX16, nil,
		func(_ *responsewriter.ResponseWriter[*qTestTransport], r *pool.Message) {
			r.Hijack()
			hijacked = r
		}))
	require.NotNil(t, hijacked)
	defer cc.ReleaseMessage(hijacked)

	_, err = request.UnmarshalWithDecoder(coder.DefaultCoder, makeWireRequest([]byte("other request payload")))
	require.NoError(t, err)

	body, err := hijacked.ReadBody()
	require.NoError(t, err)
	require.Equal(t, payload, body)
}

func TestQBlock2NegotiatedSZXBodyCopyError(t *testing.T) {
	cc := &qTestTransport{testClient: newTestClient(), jobs: make(map[string]qBlockTestJob)}
	b := New(cc, func(error) {})
	defer b.CloseQBlockTransfers()

	request := cc.AcquireMessage(context.Background())
	defer cc.ReleaseMessage(request)
	request.SetCode(codes.POST)
	request.SetType(message.Confirmable)
	request.SetBody(&copyRequestBodySeeker{
		reader:  bytes.NewReader([]byte("payload")),
		readErr: errors.New("request body copy failed"),
	})
	value, err := EncodeQBlockOption(SZX32, 0, false)
	require.NoError(t, err)
	request.SetOptionUint32(message.QBlock2, value)
	writer := responsewriter.New(cc.AcquireMessage(request.Context()), cc)
	defer cc.ReleaseMessage(writer.Message())

	handlerCalled := false
	err = b.handleQBlock2(writer, request, SZX16, nil,
		func(*responsewriter.ResponseWriter[*qTestTransport], *pool.Message) {
			handlerCalled = true
		})
	require.ErrorIs(t, err, request.Body().(*copyRequestBodySeeker).readErr)
	require.False(t, handlerCalled)
}

func TestQBlock2NewRequestMessageIDZeroDoesNotMatchRequestlessSender(t *testing.T) {
	cc := &qTestTransport{testClient: newTestClient(), jobs: make(map[string]qBlockTestJob)}
	b := New(cc, func(error) {})
	defer b.CloseQBlockTransfers()

	request := qTestRequest(t, "shared-token", struct {
		num  int64
		more bool
	}{0, false})
	request.SetCode(codes.POST)
	request.SetType(message.Confirmable)
	request.SetMessageID(0)
	key := q2TransferKey(request, nil)
	identity := qTransferKey(request, nil, nil, true)
	response := cc.AcquireMessage(request.Context())
	response.SetCode(codes.Content)
	response.SetType(message.Confirmable)
	response.SetMessageID(0)
	response.SetBody(bytes.NewReader(bytes.Repeat([]byte("old"), 16)))
	_, err := b.cacheQBlock2Notification(request.Context(), key, identity, response,
		message.Confirmable, nil, nil)
	require.NoError(t, err)
	cc.ReleaseMessage(response)

	handlerCalls := 0
	handler := func(w *responsewriter.ResponseWriter[*qTestTransport], _ *pool.Message) {
		handlerCalls++
		require.NoError(t, w.SetResponse(codes.Changed, message.AppOctets, bytes.NewReader(bytes.Repeat([]byte("N"), 32))))
	}
	request.SetBody(bytes.NewReader([]byte("payload")))
	w := responsewriter.New(cc.AcquireMessage(request.Context()), cc)
	require.NoError(t, b.handleQBlock2(w, request, SZX16, nil, handler))
	defer cc.ReleaseMessage(w.Message())

	require.Equal(t, 1, handlerCalls, "MID zero on a requestless sender must not look like a retransmission")
	body, err := io.ReadAll(w.Message().Body())
	require.NoError(t, err)
	require.Equal(t, bytes.Repeat([]byte("N"), 16), body)
}

func TestQBlock2ChangedTokenRecoveryRejectsAmbiguousTransfers(t *testing.T) {
	cc := &qTestTransport{testClient: newTestClient(), jobs: make(map[string]qBlockTestJob)}
	b := New(cc, func(error) {})
	defer b.CloseQBlockTransfers()
	calls := 0
	handler := func(w *responsewriter.ResponseWriter[*qTestTransport], r *pool.Message) {
		calls++
		payload, err := io.ReadAll(r.Body())
		require.NoError(t, err)
		require.NoError(t, w.SetResponse(codes.Changed, message.AppOctets, bytes.NewReader(bytes.Repeat(payload, 32))))
	}
	send := func(token, payload string, num int64) (*pool.Message, error) {
		req := qTestRequest(t, token, struct {
			num  int64
			more bool
		}{num, false})
		req.SetCode(codes.POST)
		if payload != "" {
			req.SetBody(bytes.NewReader([]byte(payload)))
		}
		w := responsewriter.New(cc.AcquireMessage(req.Context()), cc)
		err := b.handleQBlock2(w, req, SZX16, nil, handler)
		cc.ReleaseMessage(req)
		return w.Message(), err
	}

	first, err := send(q2TestTokenAlpha, "A", 0)
	require.NoError(t, err)
	cc.ReleaseMessage(first)
	second, err := send(q2TestTokenBeta, "B", 0)
	require.NoError(t, err)
	cc.ReleaseMessage(second)
	require.Equal(t, 2, calls)

	keyFor := func(token string) string {
		req := qTestRequest(t, token)
		req.SetCode(codes.POST)
		key := q2TransferKey(req, nil)
		cc.ReleaseMessage(req)
		return key
	}
	alphaKey := keyFor(q2TestTokenAlpha)
	betaKey := keyFor(q2TestTokenBeta)
	alphaSender, betaSender := b.q2Senders[alphaKey], b.q2Senders[betaKey]
	require.NotNil(t, alphaSender)
	require.NotNil(t, betaSender)

	ambiguous := qTestRequest(t, "fresh-token", struct {
		num  int64
		more bool
	}{1, false})
	ambiguous.SetCode(codes.POST)
	_, keyErr := b.q2ResponseKey(ambiguous, q2ResponseLoadContext{
		identity: qTransferKey(ambiguous, nil, nil, true), num: 1,
	})
	require.ErrorIs(t, keyErr, ErrInvalidOptionBlock2,
		"ambiguous identity-scoped recovery must not select either cached response")
	ambiguousResponse := responsewriter.New(cc.AcquireMessage(ambiguous.Context()), cc)
	b.Handle(ambiguousResponse, ambiguous, SZX16, nil, handler)
	cc.ReleaseMessage(ambiguous)
	defer cc.ReleaseMessage(ambiguousResponse.Message())
	require.Equal(t, codes.BadRequest, ambiguousResponse.Message().Code())
	require.Len(t, b.q2Senders, 2)
	require.Same(t, alphaSender, b.q2Senders[alphaKey])
	require.Same(t, betaSender, b.q2Senders[betaKey])

	// A bodyless request for the entire body with Size1 and without a
	// Request-Tag is a request for blocks too (isQ2BodylessRecovery): under a
	// new token it must neither pick one of the transfers nor run the handler.
	uploadRecovery := qTestRequest(t, "fresh-token", struct {
		num  int64
		more bool
	}{0, true})
	uploadRecovery.SetCode(codes.POST)
	uploadRecovery.SetOptionUint32(message.Size1, 1)
	uploadRecoveryResponse := responsewriter.New(cc.AcquireMessage(uploadRecovery.Context()), cc)
	b.Handle(uploadRecoveryResponse, uploadRecovery, SZX16, nil, handler)
	cc.ReleaseMessage(uploadRecovery)
	defer cc.ReleaseMessage(uploadRecoveryResponse.Message())
	require.Equal(t, codes.BadRequest, uploadRecoveryResponse.Message().Code())
	require.Equal(t, 2, calls, "an ambiguous request for blocks must not invoke the handler")
	require.Len(t, b.q2Senders, 2)
	require.Same(t, alphaSender, b.q2Senders[alphaKey])
	require.Same(t, betaSender, b.q2Senders[betaKey])

	for _, expected := range []struct {
		token   string
		payload byte
	}{{q2TestTokenAlpha, 'A'}, {q2TestTokenBeta, 'B'}} {
		recovery, err := send(expected.token, "", 1)
		require.NoError(t, err)
		body, err := io.ReadAll(recovery.Body())
		require.NoError(t, err)
		require.Equal(t, bytes.Repeat([]byte{expected.payload}, 16), body)
		cc.ReleaseMessage(recovery)
	}
	require.Equal(t, 2, calls, "recovery must not invoke the handler")
}

func TestQBlock2FirstBlockBodyRequestDoesNotReuseCachedResponse(t *testing.T) {
	for _, code := range []codes.Code{codes.POST, codes.PUT, codes.FETCH, codes.PATCH, codes.IPATCH} {
		t.Run(code.String(), func(t *testing.T) {
			cc := &qTestTransport{testClient: newTestClient(), jobs: make(map[string]qBlockTestJob)}
			b := New(cc, func(error) {})
			defer b.CloseQBlockTransfers()
			calls := 0
			handler := func(w *responsewriter.ResponseWriter[*qTestTransport], _ *pool.Message) {
				calls++
				fill := []byte{byte('0' + calls)}
				require.NoError(t, w.SetResponse(codes.Changed, message.AppOctets, bytes.NewReader(bytes.Repeat(fill, 32))))
			}
			send := func(token, payload, tag string) []byte {
				req := qTestRequest(t, token, struct {
					num  int64
					more bool
				}{0, true})
				req.SetCode(code)
				if payload != "" {
					req.SetBody(bytes.NewReader([]byte(payload)))
				}
				if tag != "" {
					require.NoError(t, req.SetRequestTag([]byte(tag)))
				}
				w := responsewriter.New(cc.AcquireMessage(req.Context()), cc)
				require.NoError(t, b.handleQBlock2(w, req, SZX16, nil, handler))
				cc.ReleaseMessage(req)
				defer cc.ReleaseMessage(w.Message())
				body, err := io.ReadAll(w.Message().Body())
				require.NoError(t, err)
				return body
			}

			require.Equal(t, bytes.Repeat([]byte("1"), 16), send(q2TestTokenAlpha, "A", ""))
			// A new request for the entire body (NUM=0, M=1) without a payload
			// and without a Request-Tag shares the identity of the cached
			// response but must not be answered from it.
			require.Equal(t, bytes.Repeat([]byte("2"), 16), send(q2TestTokenBeta, "", ""))
			require.Equal(t, 2, calls, "a fresh body-method request must invoke the handler")

			// A bodyless request for the entire body under a new token that
			// carries the Request-Tag of a cached response asks again for that
			// body and is answered from the cache. The go-coap client recovers
			// a lost POST response this way; it repeats the payload of a FETCH,
			// which then invokes the handler again.
			require.Equal(t, bytes.Repeat([]byte("3"), 16), send("gamma-token", "C", "tag"))
			require.Equal(t, bytes.Repeat([]byte("3"), 16), send("delta-token", "", "tag"))
			require.Equal(t, 3, calls, "a Request-Tag bound recovery must not invoke the handler")
		})
	}
}

// q2BodylessTestServer answers body-method Q-Block2 requests with a 32-byte
// body filled with the digit of its handler invocation, and registers an
// observation for a request with Observe=0.
type q2BodylessTestServer struct {
	t     *testing.T
	cc    *qTestTransport
	b     *Engine[*qTestTransport]
	calls int
}

func newQ2BodylessTestServer(t *testing.T) *q2BodylessTestServer {
	t.Helper()
	cc := &qTestTransport{testClient: newTestClient(), jobs: make(map[string]qBlockTestJob)}
	s := &q2BodylessTestServer{t: t, cc: cc, b: New(cc, func(error) {})}
	t.Cleanup(s.b.CloseQBlockTransfers)
	return s
}

// q2TestBlock returns the first 16-byte block of a body filled with fill.
func q2TestBlock(fill byte) []byte {
	return bytes.Repeat([]byte{fill}, 16)
}

func (s *q2BodylessTestServer) handler(w *responsewriter.ResponseWriter[*qTestTransport], r *pool.Message) {
	s.calls++
	fill := []byte{byte('0' + s.calls)}
	require.NoError(s.t, w.SetResponse(codes.Changed, message.AppOctets, bytes.NewReader(bytes.Repeat(fill, 32))))
	if observe, err := r.Observe(); err == nil && observe == 0 {
		w.Message().SetObserve(2)
	}
}

// request builds a NON request of code for /q with one Q-Block2 option.
func (s *q2BodylessTestServer) request(code codes.Code, token, payload string, num int64, more bool) *pool.Message {
	req := qTestRequest(s.t, token, struct {
		num  int64
		more bool
	}{num, more})
	req.SetCode(code)
	if payload != "" {
		req.SetBody(bytes.NewReader([]byte(payload)))
	}
	return req
}

// confirmable builds a CON POST request like request, with messageID.
func (s *q2BodylessTestServer) confirmable(token, payload string, num int64, more bool, messageID uint16) *pool.Message {
	req := s.request(codes.POST, token, payload, num, more)
	req.SetType(message.Confirmable)
	req.SetMessageID(int32(messageID))
	return req
}

// send handles req and returns the payload of the response.
func (s *q2BodylessTestServer) send(req *pool.Message) ([]byte, error) {
	w := responsewriter.New(s.cc.AcquireMessage(req.Context()), s.cc)
	err := s.b.handleQBlock2(w, req, SZX16, nil, s.handler)
	s.cc.ReleaseMessage(req)
	defer s.cc.ReleaseMessage(w.Message())
	if err != nil {
		return nil, err
	}
	return io.ReadAll(w.Message().Body())
}

// requireBlock sends req and requires block 0 or a missing block of a body
// filled with fill in response.
func (s *q2BodylessTestServer) requireBlock(req *pool.Message, fill byte) {
	s.t.Helper()
	body, err := s.send(req)
	require.NoError(s.t, err)
	require.Equal(s.t, q2TestBlock(fill), body)
}

// store retains a response with a body filled with fill for req, as a
// request handled concurrently with others does once its handler returned.
func (s *q2BodylessTestServer) store(req *pool.Message, fill byte) {
	s.t.Helper()
	response := s.cc.AcquireMessage(req.Context())
	defer s.cc.ReleaseMessage(response)
	response.SetCode(codes.Changed)
	response.SetBody(bytes.NewReader(bytes.Repeat([]byte{fill}, 32)))
	require.NoError(s.t, s.b.cacheQBlock2ResponseForRequest(req.Context(), q2TransferKey(req, nil),
		qTransferKey(req, nil, nil, true), response, req.Type(),
		q2RequestOrigin{messageID: req.MessageID(), hasMessageID: true, bodyless: isQ2BodylessRequest(req), szx: SZX16}))
	s.cc.ReleaseMessage(req)
}

func TestQBlock2FreshBodylessRequestSupersedesOlderBodylessTransfer(t *testing.T) {
	s := newQ2BodylessTestServer(t)
	s.requireBlock(s.request(codes.POST, q2TestTokenAlpha, "", 0, true), '1')
	s.requireBlock(s.request(codes.POST, q2TestTokenBeta, "", 0, true), '2')
	// Both bodyless requests are the same request, so the first transfer only
	// holds an older representation: a request for a missing block under a
	// new token, without a Request-Tag (RFC 9177 Section 4.4), gets the
	// newest one instead of failing as ambiguous.
	s.requireBlock(s.request(codes.POST, "gamma-token", "", 1, false), '2')
	// A bodyless NUM=0 request without M asks only for block 0, so it is a
	// request for a missing block as well.
	s.requireBlock(s.request(codes.POST, "delta-token", "", 0, false), '2')
	require.Equal(t, 2, s.calls, "a request for a missing block must not invoke the handler")
	// The older transfer still answers a request under its own token.
	s.requireBlock(s.request(codes.POST, q2TestTokenAlpha, "", 1, false), '1')

	// The identity does not cover payloads, so a bodyless request leaves the
	// transfer of a request with a payload alone, and recovery without a
	// token or Request-Tag that selects one of them stays ambiguous.
	s.requireBlock(s.request(codes.POST, "epsilon-token", "P", 0, true), '3')
	s.requireBlock(s.request(codes.POST, "zeta-token", "", 0, true), '4')
	_, err := s.send(s.request(codes.POST, "eta-token", "", 1, false))
	require.ErrorIs(t, err, ErrInvalidOptionBlock2)
	require.Equal(t, 4, s.calls)
}

func TestQBlock2BodylessTransfersSupersedeInRetentionOrder(t *testing.T) {
	s := newQ2BodylessTestServer(t)
	other := s.request(codes.POST, "other-token", "", 0, true)
	require.NoError(t, other.SetPath("/other"))
	s.store(other, 'O')
	// Concurrent handler invocations for the same bodyless request retain
	// their responses in some order. Each one supersedes the transfers
	// retained before it as it is retained, so the order in which the
	// requests go on to send their responses cannot supersede the newest.
	s.store(s.request(codes.POST, q2TestTokenAlpha, "", 0, true), 'A')
	s.store(s.request(codes.POST, q2TestTokenBeta, "", 0, true), 'B')
	s.requireBlock(s.request(codes.POST, q2TestTokenBeta, "", 1, false), 'B')
	s.requireBlock(s.request(codes.POST, q2TestTokenAlpha, "", 1, false), 'A')
	s.requireBlock(s.request(codes.POST, "gamma-token", "", 1, false), 'B')

	// A transfer of a request with another identity is not superseded.
	recovery := s.request(codes.POST, "delta-token", "", 1, false)
	require.NoError(t, recovery.SetPath("/other"))
	s.requireBlock(recovery, 'O')
	require.Zero(t, s.calls)
}

func TestQBlock2BodylessTransferSupersedesOnlyTransfersOfItsMode(t *testing.T) {
	s := newQ2BodylessTestServer(t)
	s.requireBlock(s.request(codes.POST, q2TestTokenAlpha, "", 0, true), '1')
	s.requireBlock(s.confirmable(q2TestTokenBeta, "", 0, true, 1), '2')
	// Only a request of its own mode selects a transfer, so a newer transfer
	// of the other mode leaves the older one in place: a request for a
	// missing block under a new token gets the transfer of its mode.
	s.requireBlock(s.request(codes.POST, "gamma-token", "", 1, false), '1')
	s.requireBlock(s.confirmable("delta-token", "", 1, false, 2), '2')
	// A newer transfer of the same mode still supersedes the older one.
	s.requireBlock(s.request(codes.POST, "epsilon-token", "", 0, true), '3')
	s.requireBlock(s.request(codes.POST, "zeta-token", "", 1, false), '3')
	s.requireBlock(s.confirmable("eta-token", "", 1, false, 3), '2')
	require.Equal(t, 3, s.calls, "a request for a missing block must not invoke the handler")
}

func TestQBlock2PayloadTransfersOfEachModeRecoverTheirOwn(t *testing.T) {
	s := newQ2BodylessTestServer(t)
	s.requireBlock(s.request(codes.POST, q2TestTokenAlpha, "A", 0, true), '1')
	s.requireBlock(s.confirmable(q2TestTokenBeta, "B", 0, true, 1), '2')
	// The identity does not cover payloads, but only a request of its own
	// mode selects a transfer, so a request for a missing block under a new
	// token gets the transfer of its mode instead of failing as ambiguous.
	s.requireBlock(s.request(codes.POST, "gamma-token", "", 1, false), '1')
	s.requireBlock(s.confirmable("delta-token", "", 1, false, 2), '2')
	require.Equal(t, 2, s.calls, "a request for a missing block must not invoke the handler")
}

func TestQBlock2RecoveryRejectsTransferOfOtherMode(t *testing.T) {
	s := newQ2BodylessTestServer(t)
	s.requireBlock(s.confirmable(q2TestTokenAlpha, "", 0, true, 1), '1')
	// With no transfer of its mode, a request for a missing block under a new
	// token still finds the transfer of the other mode and is rejected.
	_, err := s.send(s.request(codes.POST, "gamma-token", "", 1, false))
	require.ErrorIs(t, err, errQBlockBadOption)
	require.Equal(t, 1, s.calls)
}

func TestQBlock2BodylessConfirmableRetransmissionUsesCachedResponse(t *testing.T) {
	s := newQ2BodylessTestServer(t)
	for _, more := range []bool{true, false} {
		for range 2 {
			req := s.request(codes.FETCH, q2TestTokenAlpha, "", 0, more)
			req.SetType(message.Confirmable)
			req.SetMessageID(7)
			s.requireBlock(req, '1')
		}
	}
	require.Equal(t, 1, s.calls, "a retransmission must not invoke the handler again")
}

func TestQBlock2NotificationOfBodylessRegistrationTakesItsPlace(t *testing.T) {
	for _, tc := range []struct {
		name               string
		notificationBefore bool
		newest             byte
	}{
		{"notification-before-fresh-request", true, '2'},
		{"notification-after-fresh-request", false, 'N'},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := newQ2BodylessTestServer(t)
			registration := s.request(codes.FETCH, q2TestTokenAlpha, "", 0, true)
			registration.SetObserve(0)
			key := q2TransferKey(registration, nil)
			s.requireBlock(registration, '1')
			s.b.q2SendMu.Lock()
			observation := s.b.qObservations[qObservationKey([]byte(q2TestTokenAlpha), nil)]
			s.b.q2SendMu.Unlock()
			require.NotNil(t, observation)
			notify := func() {
				notification := s.cc.AcquireMessage(context.Background())
				defer s.cc.ReleaseMessage(notification)
				notification.SetCode(codes.Content)
				notification.SetToken([]byte(q2TestTokenAlpha))
				notification.SetObserve(3)
				notification.SetBody(bytes.NewReader(bytes.Repeat([]byte("N"), 32)))
				_, err := s.b.cacheQBlock2Notification(notification.Context(), key, observation.identity,
					notification, message.NonConfirmable, observation, nil)
				require.NoError(t, err)
			}
			if tc.notificationBefore {
				notify()
			}
			s.requireBlock(s.request(codes.FETCH, q2TestTokenBeta, "", 0, true), '2')
			if !tc.notificationBefore {
				notify()
			}
			// A notification that replaces the transfer of a bodyless
			// registration is a newer representation of the same request:
			// a fresh request for the entire body supersedes it, and it
			// supersedes the transfer of an earlier fresh request.
			s.requireBlock(s.request(codes.FETCH, "gamma-token", "", 1, false), tc.newest)
			s.requireBlock(s.request(codes.FETCH, q2TestTokenAlpha, "", 1, false), 'N')
			s.requireBlock(s.request(codes.FETCH, q2TestTokenBeta, "", 1, false), '2')
		})
	}
}

func TestQBlock1UploadWithoutQBlock2AnswersMultiBlockResponseOnce(t *testing.T) {
	cc := &qTestTransport{testClient: newTestClient(), jobs: make(map[string]qBlockTestJob)}
	b := New(cc, func(error) {})
	defer b.CloseQBlockTransfers()
	request := pool.NewMessage(context.Background())
	request.SetCode(codes.POST)
	request.SetType(message.NonConfirmable)
	request.SetToken([]byte(q2TestTokenAlpha))
	require.NoError(t, request.SetPath("/q"))
	require.NoError(t, request.SetRequestTag([]byte("tag")))
	qBlock1, err := EncodeQBlockOption(SZX16, 0, false)
	require.NoError(t, err)
	request.SetOptionUint32(message.QBlock1, qBlock1)
	payload := []byte("upload")
	request.SetOptionUint32(message.Size1, uint32(len(payload)))
	request.SetBody(bytes.NewReader(payload))

	writer := responsewriter.New(cc.AcquireMessage(request.Context()), cc)
	defer cc.ReleaseMessage(writer.Message())
	calls := 0
	err = b.handleQBlock1(writer, request, SZX16, nil,
		func(w *responsewriter.ResponseWriter[*qTestTransport], _ *pool.Message) {
			calls++
			require.NoError(t, w.SetResponse(codes.Changed, message.AppOctets, bytes.NewReader(bytes.Repeat([]byte("R"), 48))))
		})
	require.NoError(t, err)
	// The Q-Block2 request derived from the upload has no payload and asks for
	// the entire body, but its Request-Tag binds it to the response just
	// cached, so the handler is not invoked again for it.
	require.Equal(t, 1, calls)
	body, err := io.ReadAll(writer.Message().Body())
	require.NoError(t, err)
	require.Equal(t, bytes.Repeat([]byte("R"), 16), body)
}

func TestQBlock2BodylessDeregistrationInvokesHandler(t *testing.T) {
	cc := &qTestTransport{testClient: newTestClient(), jobs: make(map[string]qBlockTestJob)}
	b := New(cc, func(error) {})
	defer b.CloseQBlockTransfers()
	request := qTestRequest(t, q2TestTokenAlpha, struct {
		num  int64
		more bool
	}{0, true})
	request.SetCode(codes.FETCH)
	request.SetType(message.Confirmable)
	request.SetMessageID(1)
	response := cc.AcquireMessage(request.Context())
	response.SetCode(codes.Content)
	response.SetBody(bytes.NewReader(bytes.Repeat([]byte("O"), 32)))
	err := b.cacheQBlock2ResponseForRequest(request.Context(), q2TransferKey(request, nil),
		qTransferKey(request, nil, nil, true), response, message.Confirmable,
		q2RequestOrigin{messageID: 1, hasMessageID: true, bodyless: true, szx: SZX16})
	require.NoError(t, err)
	cc.ReleaseMessage(response)

	// A deregistration under the token of the cached transfer (RFC 7641
	// Section 3.6) is a new request for the entire body, so the handler
	// processes it instead of the cached response answering it.
	request.SetMessageID(2)
	request.SetObserve(1)
	calls := 0
	w := responsewriter.New(cc.AcquireMessage(request.Context()), cc)
	defer cc.ReleaseMessage(w.Message())
	require.NoError(t, b.handleQBlock2(w, request, SZX16, nil,
		func(w *responsewriter.ResponseWriter[*qTestTransport], _ *pool.Message) {
			calls++
			require.NoError(t, w.SetResponse(codes.Content, message.AppOctets, bytes.NewReader(bytes.Repeat([]byte("N"), 32))))
		}))
	cc.ReleaseMessage(request)
	require.Equal(t, 1, calls)
	body, err := io.ReadAll(w.Message().Body())
	require.NoError(t, err)
	require.Equal(t, bytes.Repeat([]byte("N"), 16), body)
}

func TestQBlock2ConcurrentNewRequestsKeepSeparateSenders(t *testing.T) {
	cc := &qTestTransport{testClient: newTestClient(), jobs: make(map[string]qBlockTestJob)}
	b := New(cc, func(error) {})
	defer b.CloseQBlockTransfers()
	var calls atomic.Int32
	handler := func(w *responsewriter.ResponseWriter[*qTestTransport], r *pool.Message) {
		calls.Add(1)
		payload, err := io.ReadAll(r.Body())
		require.NoError(t, err)
		require.NoError(t, w.SetResponse(codes.Changed, message.AppOctets, bytes.NewReader(bytes.Repeat(payload, 32))))
	}
	type result struct {
		token   string
		payload string
		msg     *pool.Message
		err     error
	}
	makeRequest := func(request struct {
		token   string
		payload string
	},
	) *pool.Message {
		req := qTestRequest(t, request.token, struct {
			num  int64
			more bool
		}{0, false})
		req.SetCode(codes.POST)
		req.SetBody(bytes.NewReader([]byte(request.payload)))
		return req
	}
	alphaRequest := makeRequest(struct {
		token   string
		payload string
	}{q2TestTokenAlpha, "A"})
	defer cc.ReleaseMessage(alphaRequest)
	alphaPaused, releaseAlpha := make(chan struct{}), make(chan struct{})
	var pauseAlphaOnce sync.Once
	var releaseAlphaOnce sync.Once
	defer releaseAlphaOnce.Do(func() { close(releaseAlpha) })
	// Alpha pauses when the request its handler ran with is released, once
	// the response is cached and its first payload built, with q2SendMu
	// released. The request is matched by identity, so that no other release
	// of a message with its token, such as one under q2SendMu, pauses it.
	var alphaHandlerRequest atomic.Pointer[pool.Message]
	alphaHandler := func(w *responsewriter.ResponseWriter[*qTestTransport], r *pool.Message) {
		alphaHandlerRequest.Store(r)
		handler(w, r)
	}
	cc.releaseHook = func(m *pool.Message) {
		if m == alphaHandlerRequest.Load() {
			pauseAlphaOnce.Do(func() {
				close(alphaPaused)
				<-releaseAlpha
			})
		}
	}
	alphaResult := make(chan result, 1)
	go func() {
		w := responsewriter.New(cc.AcquireMessage(alphaRequest.Context()), cc)
		err := b.handleQBlock2(w, alphaRequest, SZX16, nil, alphaHandler)
		alphaResult <- result{q2TestTokenAlpha, "A", w.Message(), err}
	}()
	select {
	case <-alphaPaused:
	case <-time.After(time.Second):
		releaseAlphaOnce.Do(func() { close(releaseAlpha) })
		<-alphaResult
		t.Fatal("alpha did not pause after its sender was cached")
	}

	betaRequest := makeRequest(struct {
		token   string
		payload string
	}{q2TestTokenBeta, "B"})
	betaWriter := responsewriter.New(cc.AcquireMessage(betaRequest.Context()), cc)
	betaErr := b.handleQBlock2(betaWriter, betaRequest, SZX16, nil, handler)
	cc.ReleaseMessage(betaRequest)
	require.NoError(t, betaErr)
	require.Len(t, b.q2Senders, 2, "beta must not remove alpha's already-cached sender")
	releaseAlphaOnce.Do(func() { close(releaseAlpha) })

	results := []result{{q2TestTokenBeta, "B", betaWriter.Message(), nil}, <-alphaResult}
	require.Len(t, b.q2Senders, 2)
	for _, result := range results {
		require.NoError(t, result.err)
		body, err := io.ReadAll(result.msg.Body())
		require.NoError(t, err)
		require.Equal(t, bytes.Repeat([]byte(result.payload), 16), body)
		cc.ReleaseMessage(result.msg)
	}
	require.EqualValues(t, 2, calls.Load())

	for _, request := range []struct {
		token   string
		payload string
	}{{q2TestTokenAlpha, "A"}, {q2TestTokenBeta, "B"}} {
		recovery := qTestRequest(t, request.token, struct {
			num  int64
			more bool
		}{1, false})
		recovery.SetCode(codes.POST)
		w := responsewriter.New(cc.AcquireMessage(recovery.Context()), cc)
		require.NoError(t, b.handleQBlock2(w, recovery, SZX16, nil, handler))
		cc.ReleaseMessage(recovery)
		body, err := io.ReadAll(w.Message().Body())
		require.NoError(t, err)
		require.Equal(t, bytes.Repeat([]byte(request.payload), 16), body)
		cc.ReleaseMessage(w.Message())
	}
	require.EqualValues(t, 2, calls.Load())
}

func TestQBlockEmptyBodies(t *testing.T) {
	cc := &qTestTransport{testClient: newTestClient(), jobs: make(map[string]qBlockTestJob)}
	b := New(cc, func(err error) { t.Error(err) })
	defer b.CloseQBlockTransfers()
	type control = struct {
		num  int64
		more bool
	}
	request := qTestRequest(t, "empty", control{0, true})
	w := responsewriter.New(cc.AcquireMessage(request.Context()), cc)
	b.Handle(w, request, SZX16, nil, func(w *responsewriter.ResponseWriter[*qTestTransport], _ *pool.Message) {
		require.NoError(t, w.SetResponse(codes.Content, message.AppOctets, nil))
	})
	size, err := w.Message().GetOptionUint32(message.Size2)
	require.NoError(t, err)
	require.Zero(t, size)
	value, err := w.Message().GetOptionUint32(message.QBlock2)
	require.NoError(t, err)
	_, num, more, err := DecodeQBlockOption(value)
	require.NoError(t, err)
	require.Zero(t, num)
	require.False(t, more)
	require.Empty(t, cc.jobs)

	request.SetCode(codes.PUT)
	request.SetOptionUint32(message.QBlock1, 0)
	request.SetOptionUint32(message.Size1, 0)
	require.NoError(t, request.SetRequestTag([]byte("empty")))
	w = responsewriter.New(cc.AcquireMessage(request.Context()), cc)
	calls := 0
	b.Handle(w, request, SZX16, nil, func(w *responsewriter.ResponseWriter[*qTestTransport], r *pool.Message) {
		calls++
		size, err := r.BodySize()
		require.NoError(t, err)
		require.Zero(t, size)
		require.NoError(t, w.SetResponse(codes.Changed, message.AppOctets, nil))
	})
	require.Equal(t, codes.Changed, w.Message().Code())
	require.Equal(t, 1, calls)
}

type qOversizedSource struct{}

func (qOversizedSource) Read([]byte) (int, error) { panic("oversized source must not be read") }
func (qOversizedSource) Seek(_ int64, whence int) (int64, error) {
	if whence == 2 {
		return q1DefaultMaxBodySize + 1, nil
	}
	return 0, nil
}

func TestQBlockOversizedResponseIsBoundedAndFinalErrorReplayed(t *testing.T) {
	cc := &qTestTransport{testClient: newTestClient(), jobs: make(map[string]qBlockTestJob)}
	b := New(cc, func(error) {})
	defer b.CloseQBlockTransfers()
	request := pool.NewMessage(context.Background())
	request.SetCode(codes.PUT)
	request.SetType(message.NonConfirmable)
	request.SetToken([]byte("first"))
	require.NoError(t, request.SetPath("/q"))
	require.NoError(t, request.SetRequestTag([]byte("body")))
	request.SetOptionUint32(message.QBlock1, 0)
	request.SetOptionUint32(message.QBlock2, 8)
	request.SetOptionUint32(message.Size1, 1)
	request.SetBody(bytes.NewReader([]byte{7}))
	calls := 0
	handler := func(w *responsewriter.ResponseWriter[*qTestTransport], _ *pool.Message) {
		calls++
		require.NoError(t, w.SetResponse(codes.Changed, message.AppOctets, qOversizedSource{}))
	}
	for _, token := range []string{"first", "retry"} {
		request.SetToken([]byte(token))
		_, err := request.Body().Seek(0, 0)
		require.NoError(t, err)
		w := responsewriter.New(cc.AcquireMessage(request.Context()), cc)
		b.Handle(w, request, SZX16, nil, handler)
		require.Equal(t, codes.RequestEntityTooLarge, w.Message().Code())
		require.Nil(t, w.Message().Body())
	}
	require.Equal(t, 1, calls)
	require.Zero(t, b.q1ReceiveBytes)
	require.Empty(t, b.q2Senders)
}

func TestQBlockConcurrentDuplicateCannotPoisonFinalResponse(t *testing.T) {
	cc := &qTestTransport{testClient: newTestClient(), jobs: make(map[string]qBlockTestJob)}
	b := New(cc, func(error) {})
	defer b.CloseQBlockTransfers()
	makeRequest := func(token string, sequence uint64, size uint32) *pool.Message {
		req := pool.NewMessage(context.Background())
		req.SetCode(codes.PUT)
		req.SetType(message.NonConfirmable)
		req.SetToken([]byte(token))
		req.SetSequence(sequence)
		require.NoError(t, req.SetRequestTag([]byte("body")))
		req.SetOptionUint32(message.QBlock1, 0)
		req.SetOptionUint32(message.Size1, size)
		req.SetBody(bytes.NewReader([]byte{7}))
		return req
	}
	started, finish, done := make(chan struct{}), make(chan struct{}), make(chan struct{})
	first := makeRequest("first", 1, 1)
	w := responsewriter.New(cc.AcquireMessage(first.Context()), cc)
	go func() {
		defer close(done)
		b.Handle(w, first, SZX16, nil, func(w *responsewriter.ResponseWriter[*qTestTransport], _ *pool.Message) {
			close(started)
			<-finish
			if err := w.SetResponse(codes.Changed, message.AppOctets, bytes.NewReader([]byte{7})); err != nil {
				t.Error(err)
			}
		})
	}()
	<-started
	bad := makeRequest("retry", 2, 2)
	badResponse := responsewriter.New(cc.AcquireMessage(bad.Context()), cc)
	b.Handle(badResponse, bad, SZX16, nil, func(*responsewriter.ResponseWriter[*qTestTransport], *pool.Message) {
		t.Error("duplicate invoked the handler")
	})
	require.Equal(t, codes.BadRequest, badResponse.Message().Code())
	close(finish)
	<-done
	require.Equal(t, codes.Changed, w.Message().Code())
	valid := makeRequest("valid", 3, 1)
	replay := responsewriter.New(cc.AcquireMessage(valid.Context()), cc)
	b.Handle(replay, valid, SZX16, nil, func(*responsewriter.ResponseWriter[*qTestTransport], *pool.Message) {
		t.Error("completed body invoked the handler")
	})
	require.Equal(t, codes.Changed, replay.Message().Code())
}
