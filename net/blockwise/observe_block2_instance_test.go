package blockwise

import (
	"bytes"
	"context"
	"errors"
	"net"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/plgd-dev/go-coap/v3/message"
	"github.com/plgd-dev/go-coap/v3/message/codes"
	"github.com/plgd-dev/go-coap/v3/message/pool"
	"github.com/plgd-dev/go-coap/v3/net/observation"
	"github.com/plgd-dev/go-coap/v3/net/responsewriter"
	"github.com/stretchr/testify/require"
)

// observedConn is the connection of the observation handler in
// observationInstanceClient. It sends nothing: it reports each registration
// it is asked to write, and it ends the continuations of an observation that
// ends, as the UDP and TCP connections do.
type observedConn struct {
	*testClient
	ctx     context.Context
	written chan struct{}
	bw      *BlockWise[*testClient]
	// beforeCancel, when set, runs once when an observation that ended,
	// and was removed from the handler, is about to end its continuations.
	beforeCancel func()
}

func (c *observedConn) Context() context.Context { return c.ctx }

func (c *observedConn) WriteMessage(*pool.Message) error {
	c.written <- struct{}{}
	return nil
}

func (c *observedConn) CancelObservationInstance(token message.Token, instance any) {
	if hook := c.beforeCancel; hook != nil {
		c.beforeCancel = nil
		hook()
	}
	c.bw.CancelNotificationContinuations(token, instance)
}

// registered is the body of the response that accepts a registration in the
// tests, and lastBlockReply names the cases that end a continuation with the
// last block of its transfer.
const (
	registered     = "registered"
	lastBlockReply = "last block"
	// shortBody is a representation that fits one block.
	shortBody = "short"
	// withoutBlock2 and contentWithoutBlock2 name the cases that end a
	// continuation with a reply without Block2.
	withoutBlock2        = "without Block2"
	contentWithoutBlock2 = "2.05 without Block2"
	// restartedInOneBlock names the cases that end a continuation with a new
	// representation in one block.
	restartedInOneBlock = "restarted in one block"
)

type observedNotification struct {
	observe uint32
	body    string
}

// observationInstanceClient drives block-wise notifications through the
// observation handler of a connection, which tracks the observations and
// takes the reassembled notifications.
type observationInstanceClient struct {
	t       *testing.T
	token   message.Token
	body    []byte
	remote  net.Addr
	conn    *observedConn
	bw      *BlockWise[*testClient]
	handler *observation.Handler[*observedConn]
	mutex   sync.Mutex
	// received holds, for each observation started, the notifications its
	// own callback was given.
	received map[*observation.Observation[*observedConn]]*[]observedNotification
	started  []*[]observedNotification
	// unmatched counts the messages the handler passed on.
	unmatched int
	handled   bool
	// beforeLookup, when set, runs once a lookup found the observation, and
	// beforeDelivery runs before a reassembled notification is delivered.
	beforeLookup   func()
	beforeDelivery func()
	// refuseDelivery makes the connection refuse the messages it is given, as
	// one that OSCORE does not verify.
	refuseDelivery bool
	// deregistration, when set, holds the deregistration of an
	// observation given up on until it is closed.
	deregistration chan struct{}
}

func newObservationInstanceClient(t *testing.T) *observationInstanceClient {
	c := &observationInstanceClient{
		t:        t,
		token:    message.Token{0x42},
		body:     bytes.Repeat([]byte("0123456789abcdef"), 2),
		remote:   &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 5683},
		received: make(map[*observation.Observation[*observedConn]]*[]observedNotification),
	}
	tc := newTestClient()
	c.conn = &observedConn{testClient: tc, ctx: t.Context(), written: make(chan struct{}, 1)}
	c.handler = observation.NewHandler(c.conn, func(*responsewriter.ResponseWriter[*observedConn], *pool.Message) {
		c.unmatched++
	}, func(*pool.Message) (*pool.Message, error) {
		if c.deregistration != nil {
			<-c.deregistration
		}
		return nil, errors.New("not sent")
	})
	c.bw = New(tc, time.Hour, func(err error) { t.Error(err) }, func(token message.Token) (*pool.Message, bool) {
		req, ok := c.handler.GetObservationRequest(token)
		if ok && c.beforeLookup != nil {
			hook := c.beforeLookup
			c.beforeLookup = nil
			hook()
		}
		return req, ok
	})
	c.conn.bw = c.bw
	return c
}

// startObservation sends the registration of an observation with the token of
// c, and returns, once the registration is written or NewObservation
// returned without writing it, a function that ends NewObservation and
// returns its result.
func (c *observationInstanceClient) startObservation(ctx context.Context) func() (*observation.Observation[*observedConn], error) {
	req := pool.NewMessage(ctx)
	req.SetCode(codes.GET)
	req.SetToken(c.token)
	require.NoError(c.t, req.SetPath("/resource"))
	req.SetObserve(0)
	type result struct {
		o   *observation.Observation[*observedConn]
		err error
	}
	done := make(chan result, 1)
	// The callback records into the notifications of this observation, so
	// that a notification is attributed to the observation whose callback
	// was given it.
	received := new([]observedNotification)
	c.mutex.Lock()
	c.started = append(c.started, received)
	c.mutex.Unlock()
	go func() {
		o, err := c.handler.NewObservation(req, func(n *pool.Message) {
			c.record(received, n)
		})
		done <- result{o: o, err: err}
	}()
	// NewObservation may return without writing the registration, e.g. with
	// ErrKeyAlreadyExists: its result is then kept for the caller.
	var early *result
	select {
	case <-c.conn.written:
	case r := <-done:
		early = &r
	}
	return func() (*observation.Observation[*observedConn], error) {
		var r result
		if early != nil {
			r = *early
		} else {
			r = <-done
		}
		if r.o != nil {
			c.mutex.Lock()
			c.received[r.o] = received
			c.mutex.Unlock()
		}
		return r.o, r.err
	}
}

// observe registers an observation with the token of c; the server accepts
// it with Observe value observe.
func (c *observationInstanceClient) observe(observe uint32) *observation.Observation[*observedConn] {
	result := c.startObservation(context.Background())
	resp := pool.NewMessage(context.Background())
	resp.SetCode(codes.Content)
	resp.SetToken(c.token)
	resp.SetObserve(observe)
	resp.SetBody(bytes.NewReader([]byte(registered)))
	require.True(c.t, c.handler.HandleNotification(resp))
	o, err := result()
	require.NoError(c.t, err)
	return o
}

// record keeps n, delivered to the callback of the observation whose
// notifications received holds.
func (c *observationInstanceClient) record(received *[]observedNotification, n *pool.Message) {
	observe, err := n.Observe()
	if !errors.Is(err, message.ErrOptionNotFound) { // a response to the registration may have none
		require.NoError(c.t, err)
	}
	body, err := n.ReadBody()
	require.NoError(c.t, err)
	c.mutex.Lock()
	defer c.mutex.Unlock()
	*received = append(*received, observedNotification{observe: observe, body: string(body)})
}

// notifications returns the notifications delivered to the callback of o.
func (c *observationInstanceClient) notifications(o *observation.Observation[*observedConn]) []observedNotification {
	c.mutex.Lock()
	defer c.mutex.Unlock()
	received, ok := c.received[o]
	require.True(c.t, ok, "the observation was not started by the client")
	return slices.Clone(*received)
}

// delivered reports how many notifications were delivered to the callbacks
// of all the observations started.
func (c *observationInstanceClient) delivered() int {
	c.mutex.Lock()
	defer c.mutex.Unlock()
	n := 0
	for _, received := range c.started {
		n += len(*received)
	}
	return n
}

// receive hands resp to the client and returns the request it sends in reply,
// or nil.
func (c *observationInstanceClient) receive(resp *pool.Message) *pool.Message {
	w := responsewriter.New(c.bw.cc.AcquireMessage(context.Background()), c.bw.cc)
	c.handled = c.bw.HandleWithResult(w, resp, SZX16, 1024, c.remote, func(_ *responsewriter.ResponseWriter[*testClient], r *pool.Message) {
		if hook := c.beforeDelivery; hook != nil {
			c.beforeDelivery = nil
			hook()
		}
		if c.refuseDelivery {
			return
		}
		// As the connection does, a message no observation takes is passed
		// on, and counted in unmatched.
		next := c.bw.cc.AcquireMessage(context.Background())
		defer c.bw.cc.ReleaseMessage(next)
		c.handler.HandleNotificationOrNext(responsewriter.New(next, c.conn), r)
	})
	req := w.Message()
	if req.Code() != codes.GET {
		c.bw.cc.ReleaseMessage(req)
		return nil
	}
	return req
}

// notification returns the first block of a notification with Observe 7.
func (c *observationInstanceClient) notification() *pool.Message {
	resp := blockOf(c.t, c.body, c.token, 0)
	resp.SetObserve(7)
	return resp
}

// observationInstanceReplies are the replies that end the continuation of a
// notification with its representation: one without Block2, and the last
// block of the transfer.
var observationInstanceReplies = []struct {
	name  string
	reply func(c *observationInstanceClient, continuation message.Token) *pool.Message
}{
	{name: contentWithoutBlock2, reply: func(_ *observationInstanceClient, continuation message.Token) *pool.Message {
		return continuationReply(continuation, codes.Content, []byte(shortBody))
	}},
	{name: lastBlockReply, reply: func(c *observationInstanceClient, continuation message.Token) *pool.Message {
		return blockOf(c.t, c.body, continuation, 1)
	}},
}

// The representation that a reply to the continuation of a notification
// completes is delivered to the observation the notification belongs to, not
// to a later observation that reuses its token, also when the observation
// ends and the token is reused after the reply ended the continuation and
// before the representation is delivered.
func TestObserveBlock2ContinuationReplyNotDeliveredToLaterObservation(t *testing.T) {
	for _, tc := range observationInstanceReplies {
		t.Run(tc.name, func(t *testing.T) {
			c := newObservationInstanceClient(t)
			first := c.observe(1)
			req := c.receive(c.notification())
			require.NotNil(t, req)

			var later *observation.Observation[*observedConn]
			c.beforeDelivery = func() {
				require.True(t, c.handler.ForgetObservation(c.token))
				later = c.observe(2)
			}
			require.Nil(t, c.receive(tc.reply(c, req.Token())))
			require.NotNil(t, later, "the representation must have been completed")
			require.True(t, c.handled, "a confirmable reply must be acknowledged, not reset")
			require.Equal(t, []observedNotification{{observe: 1, body: registered}}, c.notifications(first))
			require.Equal(t, []observedNotification{{observe: 2, body: registered}}, c.notifications(later),
				"a notification of the ended observation must not reach the later one")
			require.Zero(t, c.unmatched, "a reply to the continuation must not be passed on")
			require.Zero(t, c.bw.sendingMessagesCache.Length())
			require.Zero(t, c.bw.receivingMessagesCache.Length())
		})
	}
}

// When the observation ends, and a later one reuses the token, after a
// notification found the observation and before its continuation is stored,
// the end of the observation misses the continuation: the notification then
// starts none, and is dropped as handled.
func TestObserveBlock2ContinuationStoredAfterObservationEndsNotDeliveredToLaterObservation(t *testing.T) {
	c := newObservationInstanceClient(t)
	first := c.observe(1)
	var later *observation.Observation[*observedConn]
	c.beforeLookup = func() {
		require.True(t, c.handler.ForgetObservation(c.token))
		later = c.observe(2)
	}
	require.Nil(t, c.receive(c.notification()), "no continuation may be started for an ended observation")
	require.NotNil(t, later)
	require.True(t, c.handled, "the notification must be acknowledged, not reset")
	require.Equal(t, []observedNotification{{observe: 1, body: registered}}, c.notifications(first))
	require.Equal(t, []observedNotification{{observe: 2, body: registered}}, c.notifications(later),
		"a notification of the ended observation must not reach the later one")
	require.Zero(t, c.unmatched)
	require.Zero(t, c.bw.sendingMessagesCache.Length())
	require.Zero(t, c.bw.receivingMessagesCache.Length())
}

// A notification in one block that found the observation is delivered to it
// only: when the observation ends, and a later one reuses the token, after
// the lookup and before the notification is delivered, it is dropped as
// handled, not delivered to the later observation.
func TestObserveBlock2SingleBlockNotificationNotDeliveredToLaterObservation(t *testing.T) {
	c := newObservationInstanceClient(t)
	first := c.observe(1)
	var later *observation.Observation[*observedConn]
	c.beforeLookup = func() {
		require.True(t, c.handler.ForgetObservation(c.token))
		later = c.observe(2)
	}
	n := blockOf(t, []byte(shortBody), c.token, 0)
	n.SetObserve(7)
	require.Nil(t, c.receive(n))
	require.NotNil(t, later)
	require.True(t, c.handled, "the notification must be acknowledged, not reset")
	require.Equal(t, []observedNotification{{observe: 1, body: registered}}, c.notifications(first))
	require.Equal(t, []observedNotification{{observe: 2, body: registered}}, c.notifications(later),
		"a notification of the ended observation must not reach the later one")

	// A notification of the later observation reaches it.
	n = blockOf(t, []byte(shortBody), c.token, 0)
	n.SetObserve(8)
	require.Nil(t, c.receive(n))
	require.Equal(t, []observedNotification{{observe: 2, body: registered}, {observe: 8, body: shortBody}}, c.notifications(later))
	require.Zero(t, c.unmatched)
	require.Zero(t, c.bw.sendingMessagesCache.Length())
	require.Zero(t, c.bw.receivingMessagesCache.Length())
}

// When the observation ends after the continuation of a notification is
// stored, and before the first block of the notification is appended to its
// transfer, the end finds the continuation: no further block is requested,
// and nothing is kept for it.
func TestObserveBlock2ObservationEndsWhileFirstBlockIsAppended(t *testing.T) {
	c := newObservationInstanceClient(t)
	first := c.observe(1)
	n := c.notification()
	ended := false
	n.SetBody(&hookReader{reader: bytes.NewReader(c.body[:SZX16.Size()]), hook: func() {
		require.True(t, c.handler.ForgetObservation(c.token))
		ended = true
	}})
	require.Nil(t, c.receive(n), "no block may be requested for an ended observation")
	require.True(t, ended)
	require.True(t, c.handled, "the notification must be acknowledged, not reset")
	require.Equal(t, []observedNotification{{observe: 1, body: registered}}, c.notifications(first))
	require.Zero(t, c.unmatched)
	require.Zero(t, c.bw.sendingMessagesCache.Length())
	require.Zero(t, c.bw.receivingMessagesCache.Length())
}

// An observation that NewObservation gave up on is deregistered, and its
// token stays reserved until the deregistration ends. A notification that
// arrives meanwhile starts no continuation, and nothing is delivered for it,
// also when the deregistration starts after the notification found the
// observation.
func TestObserveBlock2NotificationDuringDeregistrationStartsNoContinuation(t *testing.T) {
	// giveUp starts an observation whose registration NewObservation gives
	// up on, and returns once the deregistration holds its token.
	giveUp := func(c *observationInstanceClient) {
		c.deregistration = make(chan struct{})
		c.t.Cleanup(func() { close(c.deregistration) })
		ctx, cancel := context.WithCancel(context.Background())
		result := c.startObservation(ctx)
		cancel()
		_, err := result()
		require.ErrorIs(c.t, err, context.Canceled)
	}

	t.Run("deregistration started", func(t *testing.T) {
		c := newObservationInstanceClient(t)
		giveUp(c)
		// A Block2 response that answers no request is reported unpaired.
		c.bw.errors = func(error) {}
		require.Nil(t, c.receive(c.notification()), "no continuation may be started")
		require.Zero(t, c.delivered())
		require.Zero(t, c.bw.sendingMessagesCache.Length())
		require.Zero(t, c.bw.receivingMessagesCache.Length())
	})

	t.Run("deregistration starts after the lookup", func(t *testing.T) {
		c := newObservationInstanceClient(t)
		c.deregistration = make(chan struct{})
		t.Cleanup(func() { close(c.deregistration) })
		ctx, cancel := context.WithCancel(context.Background())
		result := c.startObservation(ctx)
		c.beforeLookup = func() {
			cancel()
			_, err := result()
			require.ErrorIs(t, err, context.Canceled)
		}
		require.Nil(t, c.receive(c.notification()), "no continuation may be started for an ended observation")
		require.Nil(t, c.beforeLookup)
		require.True(t, c.handled, "the notification must be acknowledged, not reset")
		require.Zero(t, c.delivered())
		require.Zero(t, c.unmatched)
		require.Zero(t, c.bw.sendingMessagesCache.Length())
		require.Zero(t, c.bw.receivingMessagesCache.Length())
	})
}

// The first response to a registration is paired with the request that
// GetObservationRequest returns, which is bound to the observation, not with
// the registration as written. When the registration is given up on after its
// first response, a notification in Block2 blocks, found it, and a later
// observation reuses the token before the continuation is stored, the end of
// the given up observation, which missed the continuation, is still seen: no
// continuation is started, and nothing reaches the later observation.
func TestObserveBlock2RegistrationGivenUpWhileFirstResponseIsProcessed(t *testing.T) {
	c := newObservationInstanceClient(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	result := c.startObservation(ctx)
	var later *observation.Observation[*observedConn]
	c.beforeLookup = func() {
		cancel()
		_, err := result()
		require.ErrorIs(t, err, context.Canceled)
		// The deregistration of the given up registration frees the token.
		require.Eventually(t, func() bool { return !c.handler.Observing() }, time.Second, time.Millisecond)
		later = c.observe(2)
	}
	req := c.receive(c.notification())
	if req != nil {
		// Complete the continuation, to see where its representation goes.
		c.receive(blockOf(t, c.body, req.Token(), 1))
	}
	require.Nil(t, req, "no continuation may be started for a given up registration")
	require.NotNil(t, later)
	require.True(t, c.handled, "the notification must be acknowledged, not reset")
	require.Equal(t, []observedNotification{{observe: 2, body: registered}}, c.notifications(later),
		"a notification of the given up registration must not reach the later observation")
	require.Equal(t, 1, c.delivered())
	require.Zero(t, c.unmatched)
	require.Zero(t, c.bw.sendingMessagesCache.Length())
	require.Zero(t, c.bw.receivingMessagesCache.Length())
}

// A message that no observation takes is passed on: the checks that nothing
// was passed on above would otherwise hold whatever is dispatched.
func TestObserveBlock2InstanceClientPassesOnUnmatchedMessages(t *testing.T) {
	c := newObservationInstanceClient(t)
	c.observe(1)
	require.Nil(t, c.receive(continuationReply(message.Token{0x99}, codes.Content, []byte("other"))))
	require.Equal(t, 1, c.unmatched)
}

// The end of an observation ends the continuations of its notifications only:
// a later observation that reuses the token, registered before the ended one
// ends its continuations, keeps its own.
func TestObserveBlock2ContinuationOfLaterObservationSurvivesEndOfEarlier(t *testing.T) {
	for _, tc := range observationInstanceReplies {
		t.Run(tc.name, func(t *testing.T) {
			c := newObservationInstanceClient(t)
			first := c.observe(1)
			req := c.receive(c.notification())
			require.NotNil(t, req)
			earlier := req.Token()

			var later *observation.Observation[*observedConn]
			var laterContinuation message.Token
			c.conn.beforeCancel = func() {
				later = c.observe(2)
				n := c.notification()
				n.SetObserve(8)
				next := c.receive(n)
				require.NotNil(t, next)
				laterContinuation = next.Token()
			}
			require.True(t, c.handler.ForgetObservation(c.token))
			require.NotNil(t, later)

			// The continuation of the ended observation has ended: a reply
			// to it answers no request, and is passed on or reported.
			c.bw.errors = func(error) {}
			require.Nil(t, c.receive(tc.reply(c, earlier)))
			c.bw.errors = func(err error) { t.Error(err) }
			c.unmatched = 0
			require.Nil(t, c.receive(tc.reply(c, laterContinuation)))
			require.Equal(t, []observedNotification{{observe: 1, body: registered}}, c.notifications(first))
			want := string(c.body)
			if tc.name != lastBlockReply {
				want = shortBody
			}
			require.Equal(t, []observedNotification{{observe: 2, body: registered}, {observe: 8, body: want}}, c.notifications(later),
				"the end of the earlier observation must not end the continuation of the later one")
			require.Zero(t, c.unmatched)
			require.Zero(t, c.bw.sendingMessagesCache.Length())
			require.Zero(t, c.bw.receivingMessagesCache.Length())
		})
	}
}
