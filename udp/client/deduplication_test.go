package client

import (
	"bytes"
	"context"
	"errors"
	"reflect"
	"sync"
	"testing"
	"time"

	"github.com/plgd-dev/go-coap/v3/message"
	"github.com/plgd-dev/go-coap/v3/message/codes"
	"github.com/plgd-dev/go-coap/v3/message/pool"
	"github.com/plgd-dev/go-coap/v3/net/responsewriter"
	"github.com/plgd-dev/go-coap/v3/options/config"
	"github.com/plgd-dev/go-coap/v3/pkg/sync/atomic"
	"github.com/plgd-dev/go-coap/v3/udp/coder"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type failingResponseCache struct {
	MessageCache
	err error
}

func (c failingResponseCache) Load(_ string, _ *pool.Message) (bool, error) {
	return false, c.err
}

func TestResponseCacheOnlyLooksUpPeerInitiatedMessages(t *testing.T) {
	cacheErr := errors.New("cache read failed")
	cc := &Conn{responseMsgCache: failingResponseCache{MessageCache: newMessageCache(), err: cacheErr}}
	req := pool.NewMessage(context.Background())
	resp := pool.NewMessage(context.Background())
	w := responsewriter.New(resp, cc)
	for _, typ := range []message.Type{message.Confirmable, message.NonConfirmable, message.Acknowledgement, message.Reset} {
		t.Run(typ.String(), func(t *testing.T) {
			req.SetType(typ)
			req.SetMessageID(42)
			req.SetCode(codes.GET)
			hit, err := cc.checkResponseCache(cc.receivedMessageID(req), req, w)
			require.False(t, hit)
			if typ == message.Confirmable || typ == message.NonConfirmable {
				require.ErrorIs(t, err, cacheErr)
			} else {
				require.NoError(t, err)
			}
		})
	}
}

func pendingMessageCount(cc *Conn) int {
	cc.pendingMessagesMutex.Lock()
	defer cc.pendingMessagesMutex.Unlock()
	return len(cc.pendingMessages)
}

// pendingSequences returns the sequence of each pending message by message ID.
func pendingSequences(cc *Conn) map[int32]uint64 {
	cc.pendingMessagesMutex.Lock()
	defer cc.pendingMessagesMutex.Unlock()
	sequences := make(map[int32]uint64, len(cc.pendingMessages))
	for mid, pending := range cc.pendingMessages {
		sequences[mid] = pending.sequence
	}
	return sequences
}

// originalSequence is the sequence of the original of an in-flight duplicate
// in these tests. The messages the tests pass to Process get sequences counted
// from 1, so it differs from theirs.
const originalSequence = 1000

func waitForNoPendingMessages(t *testing.T, cc *Conn) {
	t.Helper()
	require.Eventually(t, func() bool { return pendingMessageCount(cc) == 0 }, time.Second, time.Millisecond)
}

func TestPeerMessageIDMatchesOutgoingID(t *testing.T) {
	session := newRecordingSession()
	defer func() { require.NoError(t, session.Close()) }()
	completed := make(chan struct{}, 2)
	var calls atomic.Int32
	cfg := DefaultConfig
	cfg.Errors = func(err error) { assert.NoError(t, err) }
	cfg.Handler = func(w *responsewriter.ResponseWriter[*Conn], req *pool.Message) {
		if req.Type() != message.Confirmable || req.Code() != codes.GET {
			return
		}
		calls.Add(1)
		assert.NoError(t, w.SetResponse(codes.Content, message.TextPlain, nil))
	}
	cfg.ProcessReceivedMessage = func(req *pool.Message, cc *Conn, handler config.HandlerFunc[*Conn]) {
		cc.ProcessReceivedMessageWithHandler(req, handler)
		completed <- struct{}{}
	}
	cc := NewConnWithOpts(session, &cfg)
	cc.msgID.Store(41)
	pong := make(chan struct{}, 1)
	cancel, err := cc.AsyncPing(func() { pong <- struct{}{} })
	require.NoError(t, err)
	defer cancel()
	require.Equal(t, int32(42), session.lastWritten().MessageID())
	req := cc.AcquireMessage(context.Background())
	defer cc.ReleaseMessage(req)
	req.SetType(message.Confirmable)
	req.SetCode(codes.GET)
	req.SetToken([]byte{1})
	req.SetMessageID(42)
	datagram, err := req.MarshalWithEncoder(coder.DefaultCoder)
	require.NoError(t, err)
	for range 2 {
		require.NoError(t, cc.Process(nil, datagram))
		select {
		case <-completed:
		case <-time.After(time.Second):
			t.Fatal("request was not processed")
		}
		waitForNoPendingMessages(t, cc)
	}
	require.Equal(t, int32(1), calls.Load())
	require.Equal(t, 3, session.writtenCount())
	require.Equal(t, message.Acknowledgement, session.lastWritten().Type())
	require.Equal(t, int32(42), session.lastWritten().MessageID())
	req.SetType(message.Reset)
	req.SetCode(codes.Empty)
	req.SetToken(nil)
	datagram, err = req.MarshalWithEncoder(coder.DefaultCoder)
	require.NoError(t, err)
	require.NoError(t, cc.Process(nil, datagram))
	select {
	case <-pong:
	case <-time.After(time.Second):
		t.Fatal("outgoing ping was not matched by its reset")
	}
	select {
	case <-completed:
	case <-time.After(time.Second):
		t.Fatal("reset was not processed")
	}
	require.Equal(t, int32(1), calls.Load())
	require.Equal(t, 3, session.writtenCount())
	require.Equal(t, int32(43), cc.GetMessageID())
}

func TestConnDropsPendingDuplicates(t *testing.T) {
	for _, typ := range []message.Type{message.Confirmable, message.NonConfirmable} {
		t.Run(typ.String(), func(t *testing.T) {
			session := newRecordingSession()
			defer func() { require.NoError(t, session.Close()) }()
			started := make(chan struct{})
			release := make(chan struct{})
			var unblock atomic.Bool
			unblockHandler := func() {
				if unblock.CompareAndSwap(false, true) {
					close(release)
				}
			}
			defer unblockHandler()
			completed := make(chan int32, 8)
			var calls atomic.Int32
			cfg := DefaultConfig
			cfg.Errors = func(err error) { assert.NoError(t, err) }
			cfg.ReceivedMessageQueueSize = 8
			cfg.Handler = func(w *responsewriter.ResponseWriter[*Conn], _ *pool.Message) {
				if calls.Add(1) == 1 {
					close(started)
					<-release
				}
				assert.NoError(t, w.SetResponse(codes.Content, message.TextPlain, nil))
			}
			cfg.ProcessReceivedMessage = func(req *pool.Message, cc *Conn, handler config.HandlerFunc[*Conn]) {
				mid := req.MessageID()
				cc.ProcessReceivedMessageWithHandler(req, handler)
				completed <- mid
			}
			cc := NewConnWithOpts(session, &cfg)
			req := cc.AcquireMessage(context.Background())
			defer cc.ReleaseMessage(req)
			req.SetType(typ)
			req.SetCode(codes.GET)
			req.SetToken([]byte{1})
			req.SetMessageID(42)
			datagram, err := req.MarshalWithEncoder(coder.DefaultCoder)
			require.NoError(t, err)
			require.NoError(t, cc.Process(nil, datagram))
			select {
			case <-started:
			case <-time.After(time.Second):
				t.Fatal("handler did not start")
			}
			for i := 0; i < 3; i++ {
				require.NoError(t, cc.Process(nil, datagram))
			}
			req.SetMessageID(43)
			next, err := req.MarshalWithEncoder(coder.DefaultCoder)
			require.NoError(t, err)
			require.NoError(t, cc.Process(nil, next))
			require.Equal(t, 2, pendingMessageCount(cc))
			unblockHandler()
			for mid := int32(0); mid != 43; {
				select {
				case mid = <-completed:
				case <-time.After(time.Second):
					t.Fatal("queued requests were not processed")
				}
			}
			waitForNoPendingMessages(t, cc)
			require.Equal(t, int32(2), calls.Load())
			require.Equal(t, 2, session.writtenCount(), "pending retransmissions must not produce queued replies")

			req.SetMessageID(42)
			datagram, err = req.MarshalWithEncoder(coder.DefaultCoder)
			require.NoError(t, err)
			require.NoError(t, cc.Process(nil, datagram))
			select {
			case mid := <-completed:
				require.Equal(t, int32(42), mid)
			case <-time.After(time.Second):
				t.Fatal("cached retry was not processed")
			}
			waitForNoPendingMessages(t, cc)
			require.Equal(t, int32(2), calls.Load())
			require.Equal(t, 3, session.writtenCount())
			require.Equal(t, codes.Content, session.lastWritten().Code())
		})
	}
}

func TestConnPendingDuplicateCustomProcessor(t *testing.T) {
	for _, name := range []string{"synchronous", "asynchronous"} {
		t.Run(name, func(t *testing.T) {
			session := newRecordingSession()
			defer func() { require.NoError(t, session.Close()) }()
			completed := make(chan struct{}, 1)
			cfg := DefaultConfig
			cfg.ProcessReceivedMessage = func(req *pool.Message, cc *Conn, _ config.HandlerFunc[*Conn]) {
				release := func() {
					req.Reset()
					cc.ReleaseMessage(req)
					completed <- struct{}{}
				}
				if name == "asynchronous" {
					go release()
				} else {
					release()
				}
			}
			cc := NewConnWithOpts(session, &cfg)
			req := cc.AcquireMessage(context.Background())
			defer cc.ReleaseMessage(req)
			req.SetType(message.Confirmable)
			req.SetCode(codes.GET)
			req.SetToken([]byte{1})
			req.SetMessageID(42)
			datagram, err := req.MarshalWithEncoder(coder.DefaultCoder)
			require.NoError(t, err)
			for i := 0; i < 2; i++ {
				require.NoError(t, cc.Process(nil, datagram))
				select {
				case <-completed:
				case <-time.After(time.Second):
					t.Fatal("custom processor did not complete")
				}
				waitForNoPendingMessages(t, cc)
			}
		})
	}
}

func TestConnAsyncProcessorReturnEndsPendingTracking(t *testing.T) {
	session := newRecordingSession()
	defer func() { require.NoError(t, session.Close()) }()
	started := make(chan struct{}, 2)
	completed := make(chan struct{}, 2)
	release := make(chan struct{})
	var unblock atomic.Bool
	unblockHandlers := func() {
		if unblock.CompareAndSwap(false, true) {
			close(release)
		}
	}
	defer unblockHandlers()
	cfg := DefaultConfig
	cfg.Errors = func(err error) { assert.NoError(t, err) }
	cfg.ProcessReceivedMessage = func(req *pool.Message, cc *Conn, _ config.HandlerFunc[*Conn]) {
		go func() {
			cc.ProcessReceivedMessageWithHandler(req, func(w *responsewriter.ResponseWriter[*Conn], _ *pool.Message) {
				w.Message().SetModified(false)
				started <- struct{}{}
				<-release
			})
			completed <- struct{}{}
		}()
	}
	cc := NewConnWithOpts(session, &cfg)
	req := cc.AcquireMessage(context.Background())
	defer cc.ReleaseMessage(req)
	req.SetType(message.Confirmable)
	req.SetCode(codes.GET)
	req.SetMessageID(42)
	datagram, err := req.MarshalWithEncoder(coder.DefaultCoder)
	require.NoError(t, err)
	for i := 0; i < 2; i++ {
		require.NoError(t, cc.Process(nil, datagram))
		select {
		case <-started:
		case <-time.After(time.Second):
			t.Fatal("asynchronous handler did not start")
		}
		waitForNoPendingMessages(t, cc)
	}
	// Both handlers are still blocked, but their dispatch callbacks returned.
	require.Empty(t, completed)
	unblockHandlers()
	for i := 0; i < 2; i++ {
		select {
		case <-completed:
		case <-time.After(time.Second):
			t.Fatal("asynchronous handler did not finish")
		}
	}
}

func TestConnHijackedRequestDoesNotRetainPendingState(t *testing.T) {
	for _, typ := range []message.Type{message.Confirmable, message.NonConfirmable} {
		t.Run(typ.String(), func(t *testing.T) {
			session := newRecordingSession()
			defer func() { require.NoError(t, session.Close()) }()
			hijacked := make(chan *pool.Message, 1)
			completed := make(chan struct{}, 1)
			var calls atomic.Int32
			cfg := DefaultConfig
			cfg.Errors = func(err error) { assert.NoError(t, err) }
			cfg.Handler = func(w *responsewriter.ResponseWriter[*Conn], r *pool.Message) {
				calls.Add(1)
				r.Hijack()
				hijacked <- r
				assert.NoError(t, w.SetResponse(codes.Content, message.TextPlain, nil))
			}
			cfg.ProcessReceivedMessage = func(req *pool.Message, cc *Conn, handler config.HandlerFunc[*Conn]) {
				cc.ProcessReceivedMessageWithHandler(req, handler)
				completed <- struct{}{}
			}
			cc := NewConnWithOpts(session, &cfg)
			req := cc.AcquireMessage(context.Background())
			defer cc.ReleaseMessage(req)
			req.SetType(typ)
			req.SetCode(codes.GET)
			req.SetToken([]byte{1})
			req.SetMessageID(42)
			datagram, err := req.MarshalWithEncoder(coder.DefaultCoder)
			require.NoError(t, err)
			require.NoError(t, cc.Process(nil, datagram))
			select {
			case owned := <-hijacked:
				defer cc.ReleaseMessage(owned)
			case <-time.After(time.Second):
				t.Fatal("handler did not hijack request")
			}
			for i := 0; i < 2; i++ {
				select {
				case <-completed:
				case <-time.After(time.Second):
					t.Fatal("processor did not complete")
				}
				waitForNoPendingMessages(t, cc)
				if i == 0 {
					require.NoError(t, cc.Process(nil, datagram))
				}
			}
			require.Equal(t, int32(1), calls.Load(), "completed retries must use the response cache")
			require.Equal(t, 2, session.writtenCount())
		})
	}
}

func TestConnPendingMessagesBoundAndExpire(t *testing.T) {
	session := newRecordingSession()
	defer func() { require.NoError(t, session.Close()) }()
	cfg := DefaultConfig
	cfg.MaxPendingMessages = 3
	reported := make(chan error, 1)
	cfg.Errors = func(err error) { reported <- err }
	cc := NewConnWithOpts(session, &cfg)
	now := time.Now()
	for mid := int32(0); mid < int32(cfg.MaxPendingMessages); mid++ {
		duplicate, err := cc.addPendingMessage(mid, uint64(mid)+1, 0, now)
		require.NoError(t, err)
		require.False(t, duplicate)
	}
	require.Equal(t, int(cfg.MaxPendingMessages), pendingMessageCount(cc))
	duplicate, err := cc.addPendingMessage(0, 2000, 0, now.Add(time.Second))
	require.NoError(t, err)
	require.True(t, duplicate, "duplicates must still be suppressed at capacity")

	req := cc.AcquireMessage(context.Background())
	defer cc.ReleaseMessage(req)
	req.SetType(message.Confirmable)
	req.SetCode(codes.GET)
	req.SetMessageID(int32(cfg.MaxPendingMessages))
	datagram, err := req.MarshalWithEncoder(coder.DefaultCoder)
	require.NoError(t, err)
	require.NoError(t, cc.Process(nil, datagram), "overload must not terminate the transport session")
	select {
	case reportedErr := <-reported:
		require.ErrorContains(t, reportedErr, "in-flight message limit (3) exceeded")
	default:
		t.Fatal("overload was not reported")
	}
	require.Equal(t, int(cfg.MaxPendingMessages), pendingMessageCount(cc))

	cc.CheckExpirations(now.Add(ExchangeLifetime - time.Nanosecond))
	require.Equal(t, int(cfg.MaxPendingMessages), pendingMessageCount(cc))
	cc.CheckExpirations(now.Add(ExchangeLifetime))
	require.Zero(t, pendingMessageCount(cc))

	duplicate, err = cc.addPendingMessage(42, 2001, 0, now)
	require.NoError(t, err)
	require.False(t, duplicate)
	duplicate, err = cc.addPendingMessage(42, 2002, 0, now.Add(ExchangeLifetime))
	require.NoError(t, err)
	require.False(t, duplicate, "admission must reclaim expired state without a periodic runner")
	cc.deletePendingMessage(42, 2001)
	require.Equal(t, 1, pendingMessageCount(cc), "stale cleanup must preserve a reused MID")
	cc.deletePendingMessage(42, 2002)
	require.Zero(t, pendingMessageCount(cc))
	_, err = cc.addPendingMessage(42, 2003, 0, now)
	require.NoError(t, err)
	require.NoError(t, cc.Close())
	require.Zero(t, pendingMessageCount(cc))
}

func TestConnPendingMessagesPruneOnlyAtCapacity(t *testing.T) {
	cc := &Conn{maxPendingMessages: 2}
	now := time.Now()
	duplicate, err := cc.addPendingMessage(1, 1, 0, now)
	require.NoError(t, err)
	require.False(t, duplicate)

	later := now.Add(ExchangeLifetime)
	duplicate, err = cc.addPendingMessage(2, 2, 0, later)
	require.NoError(t, err)
	require.False(t, duplicate)
	require.Equal(t, 2, pendingMessageCount(cc), "below capacity admission must not scan expired entries")

	duplicate, err = cc.addPendingMessage(3, 3, 0, later)
	require.NoError(t, err)
	require.False(t, duplicate)
	require.Equal(t, 2, pendingMessageCount(cc))
	cc.pendingMessagesMutex.Lock()
	_, expiredPresent := cc.pendingMessages[1]
	_, activePresent := cc.pendingMessages[2]
	_, admittedPresent := cc.pendingMessages[3]
	cc.pendingMessagesMutex.Unlock()
	require.False(t, expiredPresent)
	require.True(t, activePresent)
	require.True(t, admittedPresent)
}

// discardingResponseCache keeps no response, as a cache that chooses which
// responses to store may do (see WithResponseMessageCache).
type discardingResponseCache struct{}

func (discardingResponseCache) Load(string, *pool.Message) (bool, error) { return false, nil }

func (discardingResponseCache) Store(string, *pool.Message) error { return nil }

func (discardingResponseCache) CheckExpirations(time.Time) {}

func marshalNonGET(t *testing.T, mid int32) []byte {
	t.Helper()
	return marshalGET(t, message.NonConfirmable, mid)
}

func marshalGET(t *testing.T, typ message.Type, mid int32) []byte {
	t.Helper()
	m := pool.NewMessage(context.Background())
	m.SetType(typ)
	m.SetCode(codes.GET)
	m.SetMessageID(mid)
	data, err := m.MarshalWithEncoder(coder.DefaultCoder)
	require.NoError(t, err)
	return data
}

// A duplicate that arrives while the original request is still being processed
// is answered from the response cache once the response is cached, as a peer
// that got the response may repeat the request at once; a Confirmable one gets
// the same Acknowledgement. While no response is cached, for example because
// the cache did not keep it, the duplicate is ignored, so the request is
// processed only once (RFC 7252 §4.5).
func TestConnInFlightDuplicateAnsweredOnlyFromCache(t *testing.T) {
	for _, typ := range []message.Type{message.NonConfirmable, message.Confirmable} {
		for _, tc := range []struct {
			name     string
			opts     []Option
			answered bool
		}{
			{name: "response-cached", answered: true},
			{name: "response-not-kept", opts: []Option{WithResponseMessageCache(discardingResponseCache{})}},
		} {
			t.Run(typ.String()+"/"+tc.name, func(t *testing.T) {
				testConnInFlightDuplicateAnsweredOnlyFromCache(t, typ, tc.opts, tc.answered)
			})
		}
	}
}

func testConnInFlightDuplicateAnsweredOnlyFromCache(t *testing.T, typ message.Type, opts []Option, answered bool) {
	dispatched := make(chan int32, 4)
	handled := make(chan int32, 4)
	cfg := DefaultConfig
	cfg.Errors = func(error) {}
	cfg.Handler = func(_ *responsewriter.ResponseWriter[*Conn], r *pool.Message) {
		handled <- r.MessageID()
	}
	cfg.ProcessReceivedMessage = func(req *pool.Message, cc *Conn, handler config.HandlerFunc[*Conn]) {
		dispatched <- req.MessageID()
		cc.ProcessReceivedMessageWithHandler(req, handler)
	}
	session := newRecordingSession()
	defer func() { require.NoError(t, session.Close()) }()
	cc := NewConnWithOpts(session, &cfg, opts...)
	defer func() { require.NoError(t, cc.Close()) }()
	receive := func(c <-chan int32, what string) int32 {
		select {
		case mid := <-c:
			return mid
		case <-time.After(time.Second):
			require.FailNow(t, "no message was "+what)
			return 0
		}
	}

	// The original of message 42 is still being processed; its response has
	// been handed to the cache.
	duplicate, err := cc.addPendingMessage(42, originalSequence, 0, time.Now())
	require.NoError(t, err)
	require.False(t, duplicate)
	resp := cc.AcquireMessage(context.Background())
	defer cc.ReleaseMessage(resp)
	resp.SetCode(codes.Content)
	// The original NON was answered with a NON response of this endpoint's
	// message ID.
	resp.SetType(message.NonConfirmable)
	resp.SetMessageID(7)
	if typ == message.Confirmable {
		// The original was answered with a piggybacked response.
		resp.SetType(message.Acknowledgement)
		resp.SetMessageID(42)
	}
	require.NoError(t, cc.addResponseToCache(42, resp))

	require.NoError(t, cc.Process(nil, marshalGET(t, typ, 42)))
	require.NoError(t, cc.Process(nil, marshalNonGET(t, 43))) // dispatched after the duplicate, if that is
	if answered {
		require.Equal(t, int32(42), receive(dispatched, "dispatched"), "the duplicate was not answered")
	}
	// The reader loop dispatches message 43 once processing of the duplicate,
	// with its cleanup, has finished.
	require.Equal(t, int32(43), receive(dispatched, "dispatched"), "a duplicate with no cached response was processed again")
	require.Equal(t, int32(43), receive(handled, "handled"), "the duplicate reached the handler")
	// The duplicate neither removed the entry of the original nor added one.
	require.Eventually(t, func() bool {
		return reflect.DeepEqual(map[int32]uint64{42: originalSequence}, pendingSequences(cc))
	}, time.Second, time.Millisecond, "pending messages: %v", pendingSequences(cc))
	if !answered {
		require.Zero(t, session.writtenCount(), "a duplicate with no cached response was answered")
		return
	}
	require.Equal(t, 1, session.writtenCount())
	answer := session.firstWritten()
	require.Equal(t, codes.Content, answer.Code(), "the duplicate was not answered from the cache")
	if typ == message.Confirmable {
		require.Equal(t, int32(42), answer.MessageID(), "an ACK carries the request's message ID")
		require.Equal(t, message.Acknowledgement, answer.Type(), "the duplicate did not get the cached Acknowledgement")
		return
	}
	require.Equal(t, int32(7), answer.MessageID(), "a NON response repeats its own message ID")
	require.Equal(t, message.NonConfirmable, answer.Type())
}

// evictingResponseCache gives out each response once: a lookup also drops it,
// as a cache that evicts it right after the lookup does.
type evictingResponseCache struct {
	mu        sync.Mutex
	responses map[string][]byte
}

func (c *evictingResponseCache) Load(key string, msg *pool.Message) (bool, error) {
	c.mu.Lock()
	data, ok := c.responses[key]
	delete(c.responses, key)
	c.mu.Unlock()
	if !ok {
		return false, nil
	}
	_, err := msg.UnmarshalWithDecoder(coder.DefaultCoder, data)
	return err == nil, err
}

func (c *evictingResponseCache) Store(key string, msg *pool.Message) error {
	data, err := msg.MarshalWithEncoder(coder.DefaultCoder)
	if err != nil {
		return err
	}
	c.mu.Lock()
	c.responses[key] = append([]byte(nil), data...)
	c.mu.Unlock()
	return nil
}

func (c *evictingResponseCache) len() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return len(c.responses)
}

func (c *evictingResponseCache) CheckExpirations(time.Time) {}

// cachedDuplicateProcessors are processors set with WithProcessReceivedMessageFunc
// that keep, derive or replace the context of the request.
var cachedDuplicateProcessors = map[string]config.ProcessReceivedMessageFunc[*Conn]{
	"default-processor": nil,
	"derived-context": func(req *pool.Message, cc *Conn, handler config.HandlerFunc[*Conn]) {
		ctx, cancel := context.WithCancel(req.Context())
		defer cancel()
		req.SetContext(ctx)
		cc.ProcessReceivedMessageWithHandler(req, handler)
	},
	"replaced-context": func(req *pool.Message, cc *Conn, handler config.HandlerFunc[*Conn]) {
		ctx, cancel := context.WithTimeout(cc.Context(), time.Minute)
		defer cancel()
		req.SetContext(ctx)
		cc.ProcessReceivedMessageWithHandler(req, handler)
	},
}

// A duplicate admitted because a response to it was cached is only answered
// from the cache: if the cache has dropped the response by the time the
// duplicate is dispatched, the duplicate is ignored, with no reply, and the
// request is not processed again (RFC 7252 §4.5), also when the processor
// replaces the context of the request.
func TestConnCachedDuplicateNotProcessedAfterEviction(t *testing.T) {
	for _, typ := range []message.Type{message.NonConfirmable, message.Confirmable} {
		for name, processor := range cachedDuplicateProcessors {
			t.Run(typ.String()+"/"+name, func(t *testing.T) {
				testConnCachedDuplicateNotProcessedAfterEviction(t, typ, processor)
			})
		}
	}
}

func testConnCachedDuplicateNotProcessedAfterEviction(t *testing.T, typ message.Type, processor config.ProcessReceivedMessageFunc[*Conn]) {
	handled := make(chan int32, 4)
	cfg := DefaultConfig
	cfg.Errors = func(error) {}
	cfg.Handler = func(_ *responsewriter.ResponseWriter[*Conn], r *pool.Message) {
		handled <- r.MessageID()
	}
	if processor != nil {
		cfg.ProcessReceivedMessage = processor
	}
	session := newRecordingSession()
	defer func() { require.NoError(t, session.Close()) }()
	cache := &evictingResponseCache{responses: make(map[string][]byte)}
	cc := NewConnWithOpts(session, &cfg, WithResponseMessageCache(cache))
	defer func() { require.NoError(t, cc.Close()) }()

	// The original of message 42 is still being processed; its response has
	// been cached.
	duplicate, err := cc.addPendingMessage(42, originalSequence, 0, time.Now())
	require.NoError(t, err)
	require.False(t, duplicate)
	resp := cc.AcquireMessage(context.Background())
	defer cc.ReleaseMessage(resp)
	resp.SetCode(codes.Content)
	resp.SetType(message.NonConfirmable)
	resp.SetMessageID(7)
	if typ == message.Confirmable {
		// The original was answered with a piggybacked response.
		resp.SetType(message.Acknowledgement)
		resp.SetMessageID(42)
	}
	require.NoError(t, cc.addResponseToCache(42, resp))

	// The lookup that admits the duplicate drops the response from the cache.
	require.NoError(t, cc.Process(nil, marshalGET(t, typ, 42)))
	require.Zero(t, cache.len(), "the duplicate was not admitted for its cached response")
	require.NoError(t, cc.Process(nil, marshalNonGET(t, 43))) // dispatched after the duplicate
	select {
	case mid := <-handled:
		require.Equal(t, int32(43), mid, "the duplicate was processed again after its response left the cache")
	case <-time.After(time.Second):
		require.FailNow(t, "message 43 was not handled")
	}
	require.Zero(t, session.writtenCount(), "the ignored duplicate was answered")
}

// The mark of a duplicate admitted for its cached response does not reach the
// processor, so no context derived from the request's context carries it: a
// connection built on such a context still handles its own messages.
func TestConnCachedDuplicateMarkNotInherited(t *testing.T) {
	contexts := make(chan context.Context, 1)
	cfg := DefaultConfig
	cfg.Errors = func(error) {}
	cfg.ProcessReceivedMessage = func(req *pool.Message, cc *Conn, handler config.HandlerFunc[*Conn]) {
		contexts <- req.Context()
		cc.ProcessReceivedMessageWithHandler(req, handler)
	}
	session := newRecordingSession()
	defer func() { require.NoError(t, session.Close()) }()
	cc := NewConnWithOpts(session, &cfg)
	defer func() { require.NoError(t, cc.Close()) }()

	// An in-flight duplicate of message 42 whose response is cached.
	duplicate, err := cc.addPendingMessage(42, originalSequence, 0, time.Now())
	require.NoError(t, err)
	require.False(t, duplicate)
	resp := cc.AcquireMessage(context.Background())
	defer cc.ReleaseMessage(resp)
	resp.SetCode(codes.Content)
	resp.SetType(message.NonConfirmable)
	resp.SetMessageID(7)
	require.NoError(t, cc.addResponseToCache(42, resp))
	require.NoError(t, cc.Process(nil, marshalNonGET(t, 42)))
	var processorContext context.Context
	select {
	case processorContext = <-contexts:
	case <-time.After(time.Second):
		require.FailNow(t, "the duplicate was not dispatched")
	}
	require.Nil(t, processorContext.Value(duplicateMarkKey{}), "the processor got a marked context")
	require.Eventually(t, func() bool { return session.writtenCount() == 1 }, time.Second, time.Millisecond)
	require.Equal(t, codes.Content, session.firstWritten().Code(), "the duplicate was not answered from the cache")

	// A connection built on that context, as udp.Dial with
	// options.WithContext(req.Context()) builds one.
	derivedCtx, cancel := context.WithCancel(processorContext)
	defer cancel()
	derivedSession := newRecordingSession()
	derivedSession.ctx = derivedCtx
	defer func() { require.NoError(t, derivedSession.Close()) }()
	handled := make(chan int32, 1)
	derivedCfg := DefaultConfig
	derivedCfg.Errors = func(error) {}
	derivedCfg.Handler = func(_ *responsewriter.ResponseWriter[*Conn], r *pool.Message) {
		handled <- r.MessageID()
	}
	derived := NewConnWithOpts(derivedSession, &derivedCfg)
	defer func() { require.NoError(t, derived.Close()) }()
	require.NoError(t, derived.Process(nil, marshalNonGET(t, 100)))
	select {
	case mid := <-handled:
		require.Equal(t, int32(100), mid)
	case <-time.After(time.Second):
		require.FailNow(t, "a connection built on the context of a cached duplicate ignores its own requests")
	}
}

func TestConnPendingMessagesDisabled(t *testing.T) {
	cfg := DefaultConfig
	cfg.MaxPendingMessages = 0
	session := newRecordingSession()
	defer func() { require.NoError(t, session.Close()) }()
	cc := NewConnWithOpts(session, &cfg)
	for i := 0; i < 3; i++ {
		duplicate, err := cc.addPendingMessage(42, uint64(i), 0, time.Now())
		require.NoError(t, err)
		require.False(t, duplicate)
	}
	require.Zero(t, pendingMessageCount(cc))
}

func TestConnStaleReceiveCleanupDoesNotResetMessage(t *testing.T) {
	session := newRecordingSession()
	defer func() { require.NoError(t, session.Close()) }()
	cfg := DefaultConfig
	cfg.MessagePool = pool.New(0, 0)
	cc := NewConnWithOpts(session, &cfg)
	req := cc.AcquireMessage(context.Background())
	req.SetMessageID(42)
	cc.ProcessReceivedMessageWithHandler(req, func(w *responsewriter.ResponseWriter[*Conn], r *pool.Message) {
		r.Hijack()
		cc.ReleaseMessage(r)
		r.Reset()
		r.SetMessageID(43)
		r.SetCode(codes.GET)
		w.Message().SetType(message.Acknowledgement)
		w.Message().SetCode(codes.Empty)
		w.Message().SetMessageID(42)
	})
	require.Equal(t, int32(43), req.MessageID())
	require.Equal(t, codes.GET, req.Code())
	require.Equal(t, 1, session.writtenCount())
}

// The peer numbers its messages independently of this endpoint. So an ACK or a
// Reset, which has the message ID of a message sent by this endpoint, is handled
// while the handler of a request of the peer with the same message ID runs.
func TestReplyWithMessageIDOfRunningRequest(t *testing.T) {
	const mid = 42
	token := message.Token{0x02}
	for name, test := range map[string]struct {
		// wait sends a message with the message ID of the request and waits.
		wait    func(ctx context.Context, cc *Conn, second <-chan struct{}) error
		replies []message.Message
	}{
		"piggybacked response": {
			wait: func(ctx context.Context, cc *Conn, _ <-chan struct{}) error {
				req, err := cc.NewGetRequest(ctx, "/peer")
				if err != nil {
					return err
				}
				defer cc.ReleaseMessage(req)
				req.SetType(message.Confirmable)
				req.SetMessageID(mid)
				req.SetToken(token)
				resp, err := cc.Do(req)
				if err != nil {
					return err
				}
				cc.ReleaseMessage(resp)
				return nil
			},
			replies: []message.Message{{Code: codes.Content, Type: message.Acknowledgement, MessageID: mid, Token: token}},
		},
		"pong before another request": {
			wait: func(ctx context.Context, cc *Conn, second <-chan struct{}) error {
				cc.msgID.Store(mid - 1)
				if err := cc.Ping(ctx); err != nil {
					return err
				}
				select {
				case <-second:
					return nil
				case <-ctx.Done():
					return ctx.Err()
				}
			},
			replies: []message.Message{
				{Code: codes.Empty, Type: message.Reset, MessageID: mid},
				{Code: codes.POST, Type: message.NonConfirmable, MessageID: mid + 1, Token: message.Token{0x03}},
			},
		},
	} {
		t.Run(name, func(t *testing.T) {
			session := newRecordingSession()
			defer func() { require.NoError(t, session.Close()) }()
			sent := make(chan int32, 8)
			session.writeHook = func(msg *pool.Message) {
				if msg.Type() == message.Confirmable {
					sent <- msg.MessageID()
				}
			}
			second, returned := make(chan struct{}), make(chan error, 1)
			cfg := DefaultConfig
			cfg.Errors = func(err error) { assert.NoError(t, err) }
			cfg.Handler = func(w *responsewriter.ResponseWriter[*Conn], req *pool.Message) {
				switch req.Code() {
				case codes.GET:
					ctx, cancel := context.WithTimeout(req.Context(), 2*time.Second)
					defer cancel()
					returned <- test.wait(ctx, w.Conn(), second)
				case codes.POST:
					close(second)
				}
			}
			cc := NewConnWithOpts(session, &cfg)
			require.NoError(t, cc.Process(nil, marshalGET(t, message.NonConfirmable, mid)))
			select {
			case sentMID := <-sent:
				require.Equal(t, int32(mid), sentMID)
			case <-time.After(time.Second):
				require.FailNow(t, "the handler did not send its message")
			}
			for _, reply := range test.replies {
				require.NoError(t, cc.Process(nil, marshalTestDatagram(t, reply)))
			}
			select {
			case err := <-returned:
				require.NoError(t, err)
			case <-time.After(5 * time.Second):
				require.FailNow(t, "the handler did not return")
			}
		})
	}
}

// msgIDLockWaiters returns how many callers hold or wait for the lock of
// message ID mid.
func msgIDLockWaiters(cc *Conn, mid int32) int {
	cc.msgIDMutex.ml.Lock()
	defer cc.msgIDMutex.ml.Unlock()
	if e, ok := cc.msgIDMutex.ma[mid]; ok {
		return e.cnt
	}
	return 0
}

// A duplicate admitted for its cached response while the original still holds
// the lock of its message ID, between caching its response and returning, waits
// for that lock and is then answered from the cache; the handler does not run
// for it.
func TestConnCachedDuplicateWaitsForOriginalLock(t *testing.T) {
	dispatched := make(chan int32, 4)
	handled := make(chan int32, 4)
	cfg := DefaultConfig
	cfg.Errors = func(error) {}
	cfg.Handler = func(_ *responsewriter.ResponseWriter[*Conn], r *pool.Message) {
		handled <- r.MessageID()
	}
	cfg.ProcessReceivedMessage = func(req *pool.Message, cc *Conn, handler config.HandlerFunc[*Conn]) {
		dispatched <- req.MessageID()
		cc.ProcessReceivedMessageWithHandler(req, handler)
	}
	session := newRecordingSession()
	defer func() { require.NoError(t, session.Close()) }()
	cc := NewConnWithOpts(session, &cfg)
	defer func() { require.NoError(t, cc.Close()) }()

	// The original of message 42 has cached its piggybacked response and still
	// holds the lock of its message ID.
	duplicate, err := cc.addPendingMessage(42, originalSequence, 0, time.Now())
	require.NoError(t, err)
	require.False(t, duplicate)
	resp := cc.AcquireMessage(context.Background())
	defer cc.ReleaseMessage(resp)
	resp.SetCode(codes.Content)
	resp.SetType(message.Acknowledgement)
	resp.SetMessageID(42)
	require.NoError(t, cc.addResponseToCache(42, resp))
	originalLock := cc.msgIDMutex.Lock(int32(42))
	unlocked := false
	defer func() {
		if !unlocked {
			originalLock.Unlock()
		}
	}()

	require.NoError(t, cc.Process(nil, marshalGET(t, message.Confirmable, 42)))
	select {
	case mid := <-dispatched:
		require.Equal(t, int32(42), mid)
	case <-time.After(time.Second):
		require.FailNow(t, "the duplicate was not dispatched")
	}
	// MutexMap.Lock counts a caller before it waits, so a count of two shows
	// that the duplicate is waiting for the lock the original holds.
	require.Eventually(t, func() bool { return msgIDLockWaiters(cc, 42) == 2 }, time.Second, time.Millisecond,
		"the duplicate did not wait for the lock of the original")
	require.Zero(t, session.writtenCount(), "the duplicate was answered while the original held its lock")

	originalLock.Unlock()
	unlocked = true
	require.Eventually(t, func() bool { return session.writtenCount() == 1 }, time.Second, time.Millisecond)
	answer := session.lastWritten()
	require.Equal(t, message.Acknowledgement, answer.Type())
	require.Equal(t, int32(42), answer.MessageID())
	require.Equal(t, codes.Content, answer.Code(), "the duplicate was not answered from the cache")
	select {
	case mid := <-handled:
		require.FailNow(t, "the handler ran for the duplicate", "message %d", mid)
	default:
	}
	// The duplicate neither removed the entry of the original nor added one.
	require.Eventually(t, func() bool {
		return reflect.DeepEqual(map[int32]uint64{42: originalSequence}, pendingSequences(cc))
	}, time.Second, time.Millisecond, "pending messages: %v", pendingSequences(cc))
}

// TestDuplicateNonConfirmableRequestRepeatsResponseMessageID checks that the
// cached response to a duplicate NON request is repeated with the message ID
// this endpoint first sent it with (RFC 7252 §4.4), not the peer's, so the
// peer can detect it as a duplicate (RFC 7252 §4.5).
func TestDuplicateNonConfirmableRequestRepeatsResponseMessageID(t *testing.T) {
	session := newRecordingSession()
	defer func() { require.NoError(t, session.Close()) }()
	completed := make(chan struct{}, 2)
	var handlerCalls atomic.Int32
	cfg := DefaultConfig
	cfg.Handler = func(w *responsewriter.ResponseWriter[*Conn], _ *pool.Message) {
		handlerCalls.Add(1)
		assert.NoError(t, w.SetResponse(codes.Content, message.TextPlain, bytes.NewReader([]byte("payload"))))
	}
	cfg.ProcessReceivedMessage = func(req *pool.Message, cc *Conn, handler config.HandlerFunc[*Conn]) {
		cc.ProcessReceivedMessageWithHandler(req, handler)
		completed <- struct{}{}
	}
	// A known counter, so the response's message ID is known.
	counter := &atomic.Uint32{}
	counter.Store(0x0fff)
	cc := NewConnWithOpts(session, &cfg, WithMessageIDCounter(counter))

	const peerMID = int32(0x3000)
	const responseMID = int32(0x1000)
	send := func() *pool.Message {
		t.Helper()
		req := cc.AcquireMessage(context.Background())
		defer cc.ReleaseMessage(req)
		req.SetType(message.NonConfirmable)
		req.SetCode(codes.GET)
		req.SetMessageID(peerMID)
		req.SetToken([]byte("token"))
		require.NoError(t, req.SetPath("/a"))
		datagram, err := req.MarshalWithEncoder(coder.DefaultCoder)
		require.NoError(t, err)
		require.NoError(t, cc.Process(nil, datagram))
		select {
		case <-completed:
		case <-time.After(time.Second):
			require.FailNow(t, "request was not processed")
		}
		waitForNoPendingMessages(t, cc)
		return session.lastWritten()
	}

	first := send()
	require.Equal(t, message.NonConfirmable, first.Type())
	require.Equal(t, responseMID, first.MessageID())
	repeated := send()
	require.Equal(t, 2, session.writtenCount())
	require.Equal(t, int32(1), handlerCalls.Load(), "the duplicate must be answered from the cache")
	require.Equal(t, message.NonConfirmable, repeated.Type())
	require.Equal(t, responseMID, repeated.MessageID())
}

// TestNonConfirmableDuplicateOfConfirmableRequestGetsOwnMessageID checks that
// when the cached response is the ACK to a CON request and the duplicate
// arrives as NON, the NON response gets a message ID of this endpoint instead
// of the peer's message ID the ACK carried (RFC 7252 §4.4).
func TestNonConfirmableDuplicateOfConfirmableRequestGetsOwnMessageID(t *testing.T) {
	session := newRecordingSession()
	defer func() { require.NoError(t, session.Close()) }()
	completed := make(chan struct{}, 2)
	cfg := DefaultConfig
	cfg.Handler = func(w *responsewriter.ResponseWriter[*Conn], _ *pool.Message) {
		assert.NoError(t, w.SetResponse(codes.Content, message.TextPlain, bytes.NewReader([]byte("payload"))))
	}
	cfg.ProcessReceivedMessage = func(req *pool.Message, cc *Conn, handler config.HandlerFunc[*Conn]) {
		cc.ProcessReceivedMessageWithHandler(req, handler)
		completed <- struct{}{}
	}
	// A known counter, so the message ID the NON response gets is known.
	counter := &atomic.Uint32{}
	counter.Store(0x0fff)
	cc := NewConnWithOpts(session, &cfg, WithMessageIDCounter(counter))

	const peerMID = int32(0x3001)
	const responseMID = int32(0x1000)
	send := func(typ message.Type) *pool.Message {
		t.Helper()
		req := cc.AcquireMessage(context.Background())
		defer cc.ReleaseMessage(req)
		req.SetType(typ)
		req.SetCode(codes.GET)
		req.SetMessageID(peerMID)
		req.SetToken([]byte("token"))
		require.NoError(t, req.SetPath("/a"))
		datagram, err := req.MarshalWithEncoder(coder.DefaultCoder)
		require.NoError(t, err)
		require.NoError(t, cc.Process(nil, datagram))
		select {
		case <-completed:
		case <-time.After(time.Second):
			require.FailNow(t, "request was not processed")
		}
		waitForNoPendingMessages(t, cc)
		return session.lastWritten()
	}

	ack := send(message.Confirmable)
	require.Equal(t, message.Acknowledgement, ack.Type())
	require.Equal(t, peerMID, ack.MessageID())
	repeated := send(message.NonConfirmable)
	require.Equal(t, 2, session.writtenCount())
	require.Equal(t, message.NonConfirmable, repeated.Type())
	require.Equal(t, responseMID, repeated.MessageID())
}

// TestNonConfirmableDuplicateOfEmptyAcknowledgementSendsNothing checks that
// when the cached response is the empty ACK to a CON request and the
// duplicate arrives as NON, nothing is sent: a NON message must not be Empty
// (RFC 7252 §4.3).
func TestNonConfirmableDuplicateOfEmptyAcknowledgementSendsNothing(t *testing.T) {
	session := newRecordingSession()
	defer func() { require.NoError(t, session.Close()) }()
	completed := make(chan struct{}, 1)
	var handlerCalls atomic.Int32
	cfg := DefaultConfig
	cfg.Handler = func(*responsewriter.ResponseWriter[*Conn], *pool.Message) {
		handlerCalls.Add(1)
	}
	cfg.ProcessReceivedMessage = func(req *pool.Message, cc *Conn, handler config.HandlerFunc[*Conn]) {
		cc.ProcessReceivedMessageWithHandler(req, handler)
		completed <- struct{}{}
	}
	cc := NewConnWithOpts(session, &cfg)

	const peerMID = int32(0x3002)
	ack := cc.AcquireMessage(context.Background())
	defer cc.ReleaseMessage(ack)
	ack.SetType(message.Acknowledgement)
	ack.SetCode(codes.Empty)
	ack.SetMessageID(peerMID)
	require.NoError(t, cc.addResponseToCache(peerMID, ack))

	require.NoError(t, cc.Process(nil, marshalGET(t, message.NonConfirmable, peerMID)))
	select {
	case <-completed:
	case <-time.After(time.Second):
		require.FailNow(t, "request was not processed")
	}
	waitForNoPendingMessages(t, cc)
	require.Zero(t, session.writtenCount(), "a NON duplicate of an empty ACK must not be answered")
	require.Zero(t, handlerCalls.Load(), "the duplicate must not reach the handler")
}

// newCustomCacheConn returns a connection whose response cache is cache, set
// with WithResponseMessageCache, so that it is not the default cache.
func newCustomCacheConn(t *testing.T, cfg *Config, cache MessageCache) (*Conn, *recordingSession) {
	t.Helper()
	session := newRecordingSession()
	t.Cleanup(func() { require.NoError(t, session.Close()) })
	cc := NewConnWithOpts(session, cfg, WithResponseMessageCache(cache))
	t.Cleanup(func() { require.NoError(t, cc.Close()) })
	return cc, session
}

// A NON message that is not a request is looked up in a custom cache only to
// tell whether it is a duplicate to ignore: a failed lookup is a miss, not an
// error that closes the connection. A NON request is answered from the cache,
// so a failed lookup for it is an error.
func TestResponseCacheNonRequestLookupErrorIsMiss(t *testing.T) {
	cacheErr := errors.New("cache read failed")
	cfg := DefaultConfig
	cc, _ := newCustomCacheConn(t, &cfg, failingResponseCache{MessageCache: newMessageCache(), err: cacheErr})
	resp := pool.NewMessage(context.Background())
	w := responsewriter.New(resp, cc)
	for _, code := range []codes.Code{codes.GET, codes.IPATCH, codes.Code(8), codes.Code(31), codes.Empty, codes.Content, codes.NotFound} {
		t.Run(code.String(), func(t *testing.T) {
			req := pool.NewMessage(context.Background())
			req.SetType(message.NonConfirmable)
			req.SetMessageID(42)
			req.SetCode(code)
			hit, err := cc.checkResponseCache(cc.receivedMessageID(req), req, w)
			require.False(t, hit)
			if codes.IsRequestClassCode(code) {
				require.ErrorIs(t, err, cacheErr)
			} else {
				require.NoError(t, err)
			}
		})
	}
}

// mapResponseCache is a custom response cache that keeps every response.
type mapResponseCache struct {
	evictingResponseCache
}

func newMapResponseCache() *mapResponseCache {
	return &mapResponseCache{evictingResponseCache{responses: make(map[string][]byte)}}
}

func (c *mapResponseCache) Load(key string, msg *pool.Message) (bool, error) {
	c.mu.Lock()
	data, ok := c.responses[key]
	c.mu.Unlock()
	if !ok {
		return false, nil
	}
	_, err := msg.UnmarshalWithDecoder(coder.DefaultCoder, data)
	return err == nil, err
}

func marshalNonRequest(t *testing.T, typ message.Type, code codes.Code, mid int32) []byte {
	t.Helper()
	m := pool.NewMessage(context.Background())
	m.SetType(typ)
	m.SetCode(code)
	m.SetMessageID(mid)
	if code != codes.Empty {
		m.SetToken(message.Token{0x0a})
		m.SetBody(bytes.NewReader([]byte("stale")))
	}
	data, err := m.MarshalWithEncoder(coder.DefaultCoder)
	require.NoError(t, err)
	return data
}

// cachePiggybackedResponse caches a piggybacked 2.05 response with a token and
// a payload to the peer's CON request mid.
func cachePiggybackedResponse(t *testing.T, cc *Conn, mid int32) {
	t.Helper()
	resp := cc.AcquireMessage(context.Background())
	defer cc.ReleaseMessage(resp)
	resp.SetType(message.Acknowledgement)
	resp.SetCode(codes.Content)
	resp.SetMessageID(mid)
	resp.SetToken(message.Token{0x0a})
	resp.SetBody(bytes.NewReader([]byte("cached")))
	require.NoError(t, cc.addResponseToCache(mid, resp))
}

// processAndWait processes datagram and waits until its processing returned.
func processAndWait(t *testing.T, cc *Conn, completed <-chan struct{}, datagram []byte) {
	t.Helper()
	require.NoError(t, cc.Process(nil, datagram))
	select {
	case <-completed:
	case <-time.After(time.Second):
		require.FailNow(t, "message was not processed")
	}
	waitForNoPendingMessages(t, cc)
}

func requireEmptyAck(t *testing.T, msg *pool.Message, mid int32) {
	t.Helper()
	require.NotNil(t, msg)
	require.Equal(t, message.Acknowledgement, msg.Type())
	require.Equal(t, codes.Empty, msg.Code())
	require.Equal(t, mid, msg.MessageID())
	require.Empty(t, msg.Token())
	require.Empty(t, msg.Options())
	body, err := msg.ReadBody()
	require.NoError(t, err)
	require.Empty(t, body)
}

// A message that is not a request but reuses the Message ID of a request whose
// response is cached, or was evicted from the cache, is a duplicate (RFC 7252
// §4.5): it is not processed again, and it never gets the cached response,
// which may be piggybacked only on the ACK of a CON request (RFC 7252
// §5.2.1). A CON one gets an Empty ACK, a NON one nothing.
func TestConnNonRequestDuplicateNotAnsweredWithCachedResponse(t *testing.T) {
	const mid = int32(0x1000)
	for _, tc := range []struct {
		name  string
		cache func() MessageCache
		evict bool
	}{
		{name: "default-cache"},
		{name: "default-cache-evicted", evict: true},
		{name: "custom-cache", cache: func() MessageCache { return newMapResponseCache() }},
	} {
		for _, typ := range []message.Type{message.Confirmable, message.NonConfirmable} {
			for _, code := range []codes.Code{codes.Content, codes.Changed, codes.NotFound, codes.Empty} {
				if code == codes.Empty {
					// A CON Empty message is a ping, and a NON one is
					// silently ignored before deduplication (RFC 7252 §4.3).
					continue
				}
				t.Run(tc.name+"/"+typ.String()+"/"+code.String(), func(t *testing.T) {
					var handlerCalls atomic.Int32
					completed := make(chan struct{}, 1)
					cfg := DefaultConfig
					cfg.Errors = func(error) {}
					cfg.Handler = func(*responsewriter.ResponseWriter[*Conn], *pool.Message) {
						handlerCalls.Add(1)
					}
					// A response matching no request reaches only this handler.
					cfg.UnmatchedResponseHandler = func(*responsewriter.ResponseWriter[*Conn], *pool.Message) bool {
						handlerCalls.Add(1)
						return false
					}
					cfg.ProcessReceivedMessage = func(req *pool.Message, cc *Conn, handler config.HandlerFunc[*Conn]) {
						cc.ProcessReceivedMessageWithHandler(req, handler)
						completed <- struct{}{}
					}
					var opts []Option
					if tc.cache != nil {
						opts = append(opts, WithResponseMessageCache(tc.cache()))
					}
					if tc.evict {
						cfg.ResponseMessageCacheMaxEntries = 1
					}
					session := newRecordingSession()
					defer func() { require.NoError(t, session.Close()) }()
					cc := NewConnWithOpts(session, &cfg, opts...)
					defer func() { require.NoError(t, cc.Close()) }()

					cachePiggybackedResponse(t, cc, mid)
					if tc.evict {
						cachePiggybackedResponse(t, cc, mid+1)
						require.Equal(t, responseEvicted, cc.responseStateOf(mid, time.Now()))
					}

					processAndWait(t, cc, completed, marshalNonRequest(t, typ, code, mid))
					require.Zero(t, handlerCalls.Load(), "the duplicate reached the handler")
					if typ == message.NonConfirmable {
						require.Zero(t, session.writtenCount(), "a NON duplicate was answered")
						return
					}
					require.Equal(t, 1, session.writtenCount())
					requireEmptyAck(t, session.lastWritten(), mid)
				})
			}
		}
	}
}

// A custom cache that no longer holds the response to a request tells nothing
// about it, so a message that is not a request but reuses its Message ID is
// processed as a new message, as documented on WithResponseMessageCache.
func TestConnNonRequestProcessedWhenCustomCacheDroppedResponse(t *testing.T) {
	const mid = int32(0x1000)
	for _, tc := range []struct {
		typ  message.Type
		code codes.Code
	}{
		{message.NonConfirmable, codes.Content},
		{message.Confirmable, codes.Content},
		// A CON Empty message is a ping: it gets a Reset in
		// handleSpecialMessages before any cache lookup, and a NON Empty
		// message is silently ignored in process (RFC 7252 §4.3), so neither
		// is listed.
	} {
		t.Run(tc.typ.String()+"/"+tc.code.String(), func(t *testing.T) {
			var handlerCalls atomic.Int32
			completed := make(chan struct{}, 1)
			cfg := DefaultConfig
			cfg.Errors = func(error) {}
			cfg.Handler = func(*responsewriter.ResponseWriter[*Conn], *pool.Message) {
				handlerCalls.Add(1)
			}
			cfg.UnmatchedResponseHandler = func(*responsewriter.ResponseWriter[*Conn], *pool.Message) bool {
				handlerCalls.Add(1)
				return false
			}
			cfg.ProcessReceivedMessage = func(req *pool.Message, cc *Conn, handler config.HandlerFunc[*Conn]) {
				cc.ProcessReceivedMessageWithHandler(req, handler)
				completed <- struct{}{}
			}
			cc, session := newCustomCacheConn(t, &cfg, discardingResponseCache{})
			cachePiggybackedResponse(t, cc, mid) // dropped by the cache

			processAndWait(t, cc, completed, marshalNonRequest(t, tc.typ, tc.code, mid))
			require.Equal(t, int32(1), handlerCalls.Load(), "the message was not processed")
			if tc.typ == message.NonConfirmable {
				require.Zero(t, session.writtenCount())
				return
			}
			// An unmatched CON response is rejected, not acknowledged.
			require.Equal(t, 1, session.writtenCount())
			require.Equal(t, message.Reset, session.lastWritten().Type())
		})
	}
}

// The cached response is repeated only to a copy of the request it answers.
// Another request with the same Message ID is neither answered nor handled.
func TestConnCachedResponseIsRepeatedOnlyToCopyOfRequest(t *testing.T) {
	session := newRecordingSession()
	defer func() { require.NoError(t, session.Close()) }()
	var handlerCalls atomic.Int32
	completed := make(chan struct{}, 1)
	cfg := DefaultConfig
	cfg.Handler = func(w *responsewriter.ResponseWriter[*Conn], r *pool.Message) {
		handlerCalls.Add(1)
		if r.Code() == codes.DELETE {
			return // answered with an Empty ACK
		}
		assert.NoError(t, w.SetResponse(codes.Content, message.TextPlain, bytes.NewReader(make([]byte, 1000))))
	}
	cfg.ProcessReceivedMessage = func(req *pool.Message, cc *Conn, handler config.HandlerFunc[*Conn]) {
		cc.ProcessReceivedMessageWithHandler(req, handler)
		completed <- struct{}{}
	}
	cc := NewConnWithOpts(session, &cfg)
	defer func() { require.NoError(t, cc.Close()) }()

	post := func(typ, fill byte) []byte {
		return append([]byte{typ, 0x02, 0x30, 0x01, 0xff}, bytes.Repeat([]byte{fill}, 400)...)
	}
	const con, non = 0x40, 0x50
	processAndWait(t, cc, completed, post(non, 'a'))
	require.Equal(t, 1, session.writtenCount())

	for _, other := range [][]byte{
		{non, 0x02, 0x30, 0x01},
		{con, 0x01, 0x30, 0x01},
		post(non, 'b'),
	} {
		require.NoError(t, cc.Process(nil, other))
		waitForNoPendingMessages(t, cc)
		require.Empty(t, completed)
		require.Equal(t, 1, session.writtenCount())
	}

	processAndWait(t, cc, completed, post(non, 'a'))
	require.Equal(t, 2, session.writtenCount())
	processAndWait(t, cc, completed, post(con, 'a')) // a copy sent as CON
	require.Equal(t, 3, session.writtenCount())
	require.Equal(t, int32(1), handlerCalls.Load())

	// A CON response with that Message ID is acknowledged, as any duplicate that
	// is not a request.
	processAndWait(t, cc, completed, marshalNonRequest(t, message.Confirmable, codes.Content, 0x3001))
	require.Equal(t, 4, session.writtenCount())
	requireEmptyAck(t, session.lastWritten(), 0x3001)

	// An Empty ACK is repeated only to a copy too: with it, the sender of
	// another request would wait for a response that never comes.
	processAndWait(t, cc, completed, []byte{con, 0x04, 0x30, 0x02, 0xff, 'a'})
	require.NoError(t, cc.Process(nil, []byte{con, 0x04, 0x30, 0x02}))
	waitForNoPendingMessages(t, cc)
	require.Empty(t, completed)
	require.Equal(t, 5, session.writtenCount())
	processAndWait(t, cc, completed, []byte{con, 0x04, 0x30, 0x02, 0xff, 'a'})
	require.Equal(t, 6, session.writtenCount())
	requireEmptyAck(t, session.lastWritten(), 0x3002)
	require.Equal(t, int32(2), handlerCalls.Load())
}

// Only the type may differ in a copy: the first byte also has the token length.
func TestRequestDigestCoversTokenLength(t *testing.T) {
	con := []byte{0x40, 0x01, 0x12, 0x34, 0xb1, 0x61}
	non := append([]byte{0x50}, con[1:]...)
	withToken := append([]byte{0x42}, con[1:]...)
	require.Equal(t, requestDigest(con), requestDigest(non))
	require.NotEqual(t, requestDigest(con), requestDigest(withToken))
	require.Zero(t, requestDigest(nil))
}

// storeAfterReadCache runs store after the first read of the response state.
type storeAfterReadCache struct {
	*messageCache
	store func()
}

func (c *storeAfterReadCache) answeredRequest(key string, now time.Time) (responseState, uint64) {
	state, request := c.messageCache.answeredRequest(key, now)
	if store := c.store; store != nil {
		c.store = nil
		store()
	}
	return state, request
}

// The response to a request may be cached while another request with its
// Message ID is admitted. The other request still does not get it.
func TestConnResponseCachedDuringAdmissionOfAnotherRequest(t *testing.T) {
	const mid = 0x3001
	session := newRecordingSession()
	defer func() { require.NoError(t, session.Close()) }()
	cc := NewConnWithOpts(session, &DefaultConfig)
	defer func() { require.NoError(t, cc.Close()) }()

	sequence := cc.Sequence()
	_, err := cc.addPendingMessage(mid, sequence, requestDigest([]byte{0x40, 0x02, 0x30, 0x01, 0xff, 'a'}), time.Now())
	require.NoError(t, err)
	cc.responseMsgCache = &storeAfterReadCache{messageCache: newMessageCache(), store: func() {
		resp := pool.NewMessage(context.Background())
		resp.SetType(message.Acknowledgement)
		resp.SetCode(codes.Content)
		resp.SetMessageID(mid)
		assert.NoError(t, cc.addResponseToCache(mid, resp))
	}}

	other := []byte{0x40, 0x02, 0x30, 0x01, 0xff, 'b'}
	req := cc.AcquireMessage(context.Background())
	_, err = req.UnmarshalWithDecoder(coder.DefaultCoder, other)
	require.NoError(t, err)
	require.False(t, cc.admitDuplicate(req, requestDigest(other), true))
	cc.ReleaseMessage(req)
	require.True(t, cc.hasCachedResponse(mid))
}

// Connections made with the same WithMessageIDCounter option share the counter,
// but each knows only its own uses of the IDs.
func TestMessageIDCounterOptionKeepsUsesPerConnection(t *testing.T) {
	cfg := DefaultConfig
	option := WithMessageIDCounter(new(atomic.Uint32))
	newConn := func() *Conn {
		session := newRecordingSession()
		cc := NewConnWithOpts(session, &cfg, option)
		t.Cleanup(func() {
			require.NoError(t, cc.Close())
			require.NoError(t, session.Close())
		})
		return cc
	}
	first, second := newConn(), newConn()
	for range 1 << 16 {
		first.GetMessageID()
	}
	write := func(cc *Conn) error {
		req := cc.AcquireMessage(context.Background())
		defer cc.ReleaseMessage(req)
		req.SetCode(codes.GET)
		req.SetToken(message.Token{1})
		req.SetType(message.NonConfirmable)
		return cc.WriteMessage(req)
	}
	require.ErrorIs(t, write(first), ErrMessageIDsInUse)
	require.NoError(t, write(second))
}
