package qblock

import (
	"context"
	"errors"
	"fmt"
	"io"
	"testing"
	"time"

	"github.com/plgd-dev/go-coap/v3/message"
	"github.com/plgd-dev/go-coap/v3/message/codes"
	"github.com/plgd-dev/go-coap/v3/message/pool"
	"github.com/stretchr/testify/require"
)

func TestConfigDefaultsAndDerivedTimers(t *testing.T) {
	config, err := (Config{}).Resolve()
	require.NoError(t, err)
	require.Equal(t, DefaultConfig(), config)
	require.Equal(t, 247*time.Second, config.NonPartialTimeout())
	require.Equal(t, 247*time.Second, config.NonProbingWait(2*time.Second))
	require.Equal(t, 248*time.Second, config.NonProbingWait(3*time.Second))
	for range 100 {
		delay := config.nonDelay()
		require.GreaterOrEqual(t, delay, config.NonTimeout)
		require.Less(t, delay, config.NonTimeout+config.NonTimeout/2)
		require.GreaterOrEqual(t, config.NonReceiveTimeout-delay, time.Second)
	}
	config.NonTimeout, config.NonReceiveTimeout = 4*time.Second, 7*time.Second
	config.NonMaxRetransmit, config.MaxLatency = 2, 10*time.Second
	resolved, err := config.Resolve()
	require.NoError(t, err)
	require.Equal(t, 42*time.Second, resolved.NonPartialTimeout())
	require.Equal(t, 44*time.Second, resolved.NonProbingWait(6*time.Second))
}

func TestConfigLargestDerivedTimersDoNotOverflow(t *testing.T) {
	config := Config{
		MaxPayloads: 256, NonTimeout: time.Hour, NonReceiveTimeout: 2 * time.Hour,
		NonMaxRetransmit: 20, MaxLatency: 24 * time.Hour,
	}
	resolved, err := config.Resolve()
	require.NoError(t, err)
	want := time.Duration(((1<<20)-1)*90+48*60+60) * time.Minute
	require.Equal(t, want, resolved.NonPartialTimeout())
	require.Equal(t, want+30*time.Minute, resolved.NonProbingWait(90*time.Minute))
	require.Positive(t, resolved.NonReceiveTimeout<<resolved.NonMaxRetransmit)
}

func TestConfigRejectsInvalidAndOverflowingParameters(t *testing.T) {
	for _, tc := range []struct {
		name string
		edit func(*Config)
	}{
		{"zero-burst", func(c *Config) { c.MaxPayloads = 0 }},
		{"large-burst", func(c *Config) { c.MaxPayloads = 257 }},
		{"negative-timeout", func(c *Config) { c.NonTimeout = -time.Second }},
		{"large-timeout", func(c *Config) { c.NonTimeout = time.Duration(1<<63 - 1) }},
		{"receive-guard", func(c *Config) { c.NonReceiveTimeout = 3999 * time.Millisecond }},
		{"negative-receive", func(c *Config) { c.NonReceiveTimeout = -time.Second }},
		{"backoff-overflow", func(c *Config) { c.NonReceiveTimeout = time.Duration(1<<63 - 1) }},
		{"negative-retries", func(c *Config) { c.NonMaxRetransmit = -1 }},
		{"large-retries", func(c *Config) { c.NonMaxRetransmit = 21 }},
		{"zero-latency", func(c *Config) { c.MaxLatency = 0 }},
		{"large-latency", func(c *Config) { c.MaxLatency = 25 * time.Hour }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			config := DefaultConfig()
			tc.edit(&config)
			_, err := config.Resolve()
			require.ErrorIs(t, err, ErrInvalidConfig)
			engine := New(newTestClient(), nil)
			require.ErrorIs(t, engine.SetConfig(config), ErrInvalidConfig)
			require.Equal(t, DefaultConfig(), engine.config, "invalid config must not mutate engine")
		})
	}
}

func TestConfigQBlock1BackoffOverflowBoundary(t *testing.T) {
	for _, retries := range []int{0, 1, 4, 20} {
		config := DefaultConfig()
		config.NonMaxRetransmit = retries
		maxBase := time.Duration(1<<63-1) >> retries
		config.NonReceiveTimeout = maxBase - time.Second
		resolved, err := config.Resolve()
		require.NoError(t, err)
		require.Equal(t, maxBase<<retries, (resolved.NonReceiveTimeout+time.Second)<<retries)
		require.Positive(t, (resolved.NonReceiveTimeout+time.Second)<<retries)

		for _, timeout := range []time.Duration{maxBase - time.Second + time.Nanosecond, maxBase} {
			config.NonReceiveTimeout = timeout
			_, err = config.Resolve()
			require.ErrorIs(t, err, ErrInvalidConfig)
			engine := New(newTestClient(), nil)
			require.ErrorIs(t, engine.SetConfig(config), ErrInvalidConfig)
			require.Equal(t, DefaultConfig(), engine.config)
		}
	}
}

func TestConfiguredSetBoundariesAndMissingReports(t *testing.T) {
	for _, size := range []int64{1, 3, 16, 64, 256} {
		engine := New(newTestClient(), nil)
		config := DefaultConfig()
		config.MaxPayloads = size
		require.NoError(t, engine.SetConfig(config))
		request := qTestRequest(t, "a", struct {
			num  int64
			more bool
		}{size + min(size-1, 1), true})
		numbers, whole, err := engine.q2RequestedBlocks(request, SZX16, size*3)
		require.NoError(t, err)
		require.Equal(t, size*2-1, numbers[len(numbers)-1])
		require.Equal(t, size == 1, whole)
		assembly, err := NewAssembly(SZX16, 16*size*3, 16*size*3, int(size*3))
		require.NoError(t, err)
		require.Len(t, assembly.missingSet(size), int(size))
	}
}

type q2Control = struct {
	num  int64
	more bool
}

func q2MaxPayloadsEngine(t *testing.T) *Engine[*testClient] {
	t.Helper()
	engine := New(newTestClient(), nil)
	config := DefaultConfig()
	config.MaxPayloads = maxQBlockPayloads
	require.NoError(t, engine.SetConfig(config))
	return engine
}

func q2Range(first, last int64) []int64 {
	nums := make([]int64, 0, last-first+1)
	for num := first; num <= last; num++ {
		nums = append(nums, num)
	}
	return nums
}

func TestQBlock2RequestedBlocksAreBounded(t *testing.T) {
	engine := q2MaxPayloadsEngine(t)
	const setSize = maxQBlockPayloads

	// Option i asks for block i*256+1 and, with the M bit, for the rest of its
	// set. Option 0 implies blocks 2..255 (254 blocks) and option 1 implies
	// 258..259, which reaches the bound of 256 implied blocks. The NUM of every
	// option is still included.
	options := make([]q2Control, maxQBlockPayloads)
	want := q2Range(1, setSize-1)
	want = append(want, q2Range(setSize+1, setSize+3)...)
	for i := range options {
		options[i] = q2Control{num: int64(i)*setSize + 1, more: true}
		if i >= 2 {
			want = append(want, options[i].num)
		}
	}
	request := qTestRequest(t, "a", options...)

	_, num, _, err := engine.parseQBlock2(request)
	require.NoError(t, err)
	require.Equal(t, int64(1), num)
	numbers, whole, err := engine.q2RequestedBlocks(request, SZX16, qBlockMaxNUM+1)
	require.NoError(t, err)
	require.False(t, whole)
	require.Equal(t, want, numbers)
	require.Len(t, numbers, maxQBlockPayloads+q2MaxImpliedBlocks)

	// Options past the bound are still validated: a block number that does
	// not increase is rejected (RFC 9177 Section 4.4), not silently dropped.
	options[len(options)-1].num = options[len(options)-2].num
	_, _, err = engine.q2RequestedBlocks(qTestRequest(t, "b", options...), SZX16, qBlockMaxNUM+1)
	require.ErrorIs(t, err, ErrInvalidOptionBlock2)
}

func TestQBlock2ExplicitBlocksAfterBoundAreRequested(t *testing.T) {
	engine := q2MaxPayloadsEngine(t)
	// 1/M implies 2..255 and 257/M implies 258..259, which uses up the bound;
	// the explicit block 600 is still requested.
	numbers, _, err := engine.q2RequestedBlocks(qTestRequest(t, "a",
		q2Control{1, true}, q2Control{257, true}, q2Control{600, false}), SZX16, 1000)
	require.NoError(t, err)
	want := append(q2Range(1, 255), 257, 258, 259, 600)
	require.Equal(t, want, numbers)
}

func TestQBlock2WholeBodyAndContinueAreNotBounded(t *testing.T) {
	engine := q2MaxPayloadsEngine(t)
	for _, tc := range []struct {
		name  string
		first int64
	}{
		{name: "whole body", first: 0},
		{name: "continue", first: maxQBlockPayloads},
	} {
		t.Run(tc.name, func(t *testing.T) {
			numbers, whole, err := engine.q2RequestedBlocks(qTestRequest(t, "a", q2Control{tc.first, true}), SZX16, 1000)
			require.NoError(t, err)
			require.True(t, whole)
			require.Equal(t, q2Range(tc.first, tc.first+maxQBlockPayloads-1), numbers)
		})
	}
}

// sentRequest records what a request carried when it was sent.
type sentRequest struct {
	code    codes.Code
	token   message.Token
	body    []byte
	observe bool
}

// deadlineExchange records the requests sent and never receives a response.
type deadlineExchange struct {
	deadline time.Time
	sent     []sentRequest
	tokens   int
}

func (e *deadlineExchange) NewToken() (message.Token, error) {
	e.tokens++
	return []byte(fmt.Sprintf("retry%d", e.tokens)), nil
}

func (e *deadlineExchange) Send(req *pool.Message) error {
	sent := sentRequest{
		code:    req.Code(),
		token:   append(message.Token(nil), req.Token()...),
		observe: req.HasOption(message.Observe),
	}
	if body := req.Body(); body != nil {
		// Read a copy of the whole body and restore the reader position.
		position, err := body.Seek(0, io.SeekCurrent)
		if err != nil {
			return err
		}
		if _, err = body.Seek(0, io.SeekStart); err != nil {
			return err
		}
		if sent.body, err = io.ReadAll(body); err != nil {
			return err
		}
		if _, err = body.Seek(position, io.SeekStart); err != nil {
			return err
		}
	}
	e.sent = append(e.sent, sent)
	return nil
}
func (*deadlineExchange) Close() {}
func (e *deadlineExchange) Receive(ctx context.Context) (*pool.Message, error) {
	e.deadline, _ = ctx.Deadline()
	return nil, context.DeadlineExceeded
}

func TestConfiguredRecoveryBackoffAndExhaustion(t *testing.T) {
	engine := New(newTestClient(), nil)
	config := DefaultConfig()
	config.NonReceiveTimeout, config.NonMaxRetransmit = 5*time.Second, 2
	require.NoError(t, engine.SetConfig(config))
	request := pool.NewMessage(context.Background())
	request.SetCode(codes.GET)
	request.SetToken([]byte("body"))
	exchange := new(deadlineExchange)
	receiver := q2BodyReceiver[*testClient]{
		b: engine, req: request, exchange: exchange, requestedSet: -1,
	}

	for retry := 0; retry <= config.NonMaxRetransmit; retry++ {
		start := time.Now()
		_, err := receiver.receive()
		require.ErrorIs(t, err, context.DeadlineExceeded)
		require.WithinDuration(t, start.Add(config.NonReceiveTimeout<<retry), exchange.deadline, 100*time.Millisecond)
		err = receiver.recover(context.DeadlineExceeded)
		if retry == config.NonMaxRetransmit {
			require.Error(t, err)
			require.ErrorIs(t, err, context.DeadlineExceeded)
		} else {
			require.NoError(t, err)
		}
	}
}

func TestQBlock2RecoveryReturnsNonTimeoutExchangeErrors(t *testing.T) {
	engine := New(newTestClient(), nil)
	request := pool.NewMessage(context.Background())
	request.SetCode(codes.GET)
	request.SetToken([]byte("body"))
	wantErr := errors.New("authenticated replay tracking exhausted")
	receiver := q2BodyReceiver[*testClient]{
		b: engine, req: request, exchange: new(deadlineExchange), requestedSet: -1,
	}
	require.ErrorIs(t, receiver.recover(wantErr), wantErr)
	require.Zero(t, receiver.retries)
	require.Zero(t, receiver.sentRequests)
}
