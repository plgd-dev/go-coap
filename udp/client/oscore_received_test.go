package client

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/plgd-dev/go-coap/v3/message"
	"github.com/plgd-dev/go-coap/v3/message/codes"
	"github.com/plgd-dev/go-coap/v3/message/pool"
	"github.com/plgd-dev/go-coap/v3/net/oscore"
	"github.com/plgd-dev/go-coap/v3/net/responsewriter"
	"github.com/plgd-dev/go-coap/v3/options/config"
	"github.com/stretchr/testify/require"
)

// emptyPath is the path of a request that mixedServer answers with an Empty ACK.
const emptyPath = "empty"

// reportedErrors collects the errors that a connection reports.
type reportedErrors struct {
	mutex sync.Mutex
	errs  []error
}

func (r *reportedErrors) add(err error) {
	r.mutex.Lock()
	defer r.mutex.Unlock()
	r.errs = append(r.errs, err)
}

// take returns the errors reported since the last call.
func (r *reportedErrors) take() []error {
	r.mutex.Lock()
	defer r.mutex.Unlock()
	errs := r.errs
	r.errs = nil
	return errs
}

func newOSCORETestContext(t *testing.T, secret, sender, recipient string) *oscore.Context {
	t.Helper()
	c, err := oscore.NewContext(oscore.ContextConfig{
		UnsafeVolatileSenderSequence: true,
		AcceptReplayStateLoss:        true,
		MasterSecret:                 []byte(secret),
		SenderID:                     []byte(sender),
		RecipientID:                  []byte(recipient),
	})
	require.NoError(t, err)
	return c
}

// newTwoSendersServer returns a server with error responses whose connection
// serves two senders, as seen by each of them.
func newTwoSendersServer(t *testing.T, limit uint32, opts ...Option) (first, second *mixedServer, reported *reportedErrors) {
	t.Helper()
	processor, err := oscore.NewProcessor(oscore.ProcessorConfig{Contexts: []*oscore.Context{
		newOSCORETestContext(t, "secret of first", "server", "first"),
		newOSCORETestContext(t, "secret of second", "server", "second"),
	}})
	require.NoError(t, err)
	reported = &reportedErrors{}
	first = newMixedServer(t, func(cfg *Config) {
		cfg.OSCORE = processor
		cfg.OSCOREErrorResponses = true
		cfg.ResponseMessageCacheMaxEntries = limit
		cfg.Errors = reported.add
	}, opts...)
	first.client = newOSCORETestContext(t, "secret of first", "first", "server")
	other := *first
	other.client = newOSCORETestContext(t, "secret of second", "second", "server")
	return first, &other, reported
}

// Each sender counts its message IDs on its own, so requests of two senders with
// the same one are both handled. Their copies never get the reply to the other.
func TestOSCORERequestsOfTwoSendersWithSameMessageID(t *testing.T) {
	const mid = 1234
	for name, newOptions := range map[string]func() []Option{
		"cache that compares the order": func() []Option { return nil },
		"cache of the application":      func() []Option { return []Option{WithResponseMessageCache(newMapResponseCache())} },
	} {
		t.Run(name, func(t *testing.T) {
			first, second, reported := newTwoSendersServer(t, 0, newOptions()...)
			token := message.Token{0x01}
			ofFirst, firstExchange := first.protect(first.request(message.Confirmable, mid, token, "a"))
			ofSecond, secondExchange := second.protect(second.request(message.Confirmable, mid, token, "b"))

			first.receive(ofFirst)
			first.requireProtected(ofFirst, firstExchange, first.reply(1), "/a")
			first.receive(ofFirst)
			first.reply(2)
			second.receive(ofSecond)
			reply := second.reply(3)
			second.requireProtected(ofSecond, secondExchange, reply, "/b")

			second.receive(ofSecond)
			require.Equal(t, reply.Payload, second.reply(4).Payload)
			first.receive(ofFirst)
			first.requireNoReply(4)
			require.Equal(t, int32(2), first.calls.Load(), "a copy was handled again")
			require.Empty(t, reported.take())
		})
	}
}

// keepingCache keeps the first message that is stored with a key.
type keepingCache struct{ MessageCache }

func (c keepingCache) Store(key string, msg *pool.Message) error {
	held := pool.NewMessage(msg.Context())
	if ok, err := c.Load(key, held); ok || err != nil {
		return err
	}
	return c.MessageCache.Store(key, msg)
}

// A copy does not get the reply to the request of another sender either when a
// cache of the application does not replace it.
func TestOSCORERequestsOfTwoSendersWithCacheThatKeepsTheFirstReply(t *testing.T) {
	const mid = 1234
	for path, acknowledged := range map[string]bool{"b": false, emptyPath: true} {
		t.Run(path, func(t *testing.T) {
			first, second, reported := newTwoSendersServer(t, 0, WithResponseMessageCache(keepingCache{newMapResponseCache()}))
			ofFirst, _ := first.protect(first.request(message.Confirmable, mid, message.Token{0x01}, "a"))
			first.receive(ofFirst)
			reply := first.reply(1)
			first.receive(ofFirst)
			require.Equal(t, reply.Payload, first.reply(2).Payload)

			ofSecond, _ := second.protect(second.request(message.Confirmable, mid, message.Token{0x01}, path))
			second.receive(ofSecond)
			second.reply(3)
			second.receive(ofSecond)
			if acknowledged {
				second.reply(4)
				requireEmptyAck(t, second.session.lastWritten(), mid)
			} else {
				second.requireNoReply(3)
			}
			require.Equal(t, int32(2), first.calls.Load(), "a copy was handled again")
			require.Empty(t, reported.take())
		})
	}
}

// A request that was answered with an Empty ACK gets it again also when the
// cache holds the reply to the one of another sender.
func TestOSCOREEmptyAckToOneOfTwoSendersWithSameMessageID(t *testing.T) {
	const mid = 1234
	first, second, _ := newTwoSendersServer(t, 0)
	ofFirst, _ := first.protect(first.request(message.Confirmable, mid, message.Token{0x01}, emptyPath))
	first.receive(ofFirst)
	first.reply(1)
	ofSecond, _ := second.protect(second.request(message.Confirmable, mid, message.Token{0x01}, "b"))
	second.receive(ofSecond)
	second.reply(2)
	first.receive(ofFirst)
	first.reply(3)
	requireEmptyAck(t, first.session.lastWritten(), mid)
}

// Another request of the same sender with the message ID is still refused
// (RFC 7252 section 4.4), and so is its copy, without an error response.
func TestOSCORERequestOfSameSenderWithSameMessageIDIsRefused(t *testing.T) {
	const mid = 1234
	s, _, reported := newTwoSendersServer(t, 0)
	request, _ := s.protect(s.request(message.Confirmable, mid, message.Token{0x01}, "a"))
	other, _ := s.protect(s.request(message.Confirmable, mid, message.Token{0x02}, "b"))
	s.receive(request)
	reply := s.reply(1)
	for _, wantErr := range []error{oscore.ErrInvalidOSCOREMessage, oscore.ErrReplay} {
		s.receive(other)
		errs := reported.take()
		require.Len(t, errs, 1)
		require.ErrorIs(t, errs[0], wantErr)
	}
	s.requireNoReply(1)
	require.Equal(t, int32(1), s.calls.Load())
	s.receive(request)
	require.Equal(t, reply.Payload, s.reply(2).Payload)
}

// A message that OSCORE does not verify leaves nothing behind.
func TestUnverifiedOSCORERequestIsNotRecorded(t *testing.T) {
	const mid = 1234
	s, _, _ := newTwoSendersServer(t, 0)
	request, exchange := s.protect(s.request(message.Confirmable, mid, message.Token{0x01}, "a"))
	forged := request
	forged.Payload = append([]byte{}, request.Payload...)
	forged.Payload[0] ^= 1
	s.receive(forged)
	written := s.session.writtenCount()
	require.False(t, s.cc.isVerifiedMessageIDReceived(mid))
	s.receive(request)
	s.requireProtected(request, exchange, s.reply(written+1), "/a")
}

// The limit of the response cache also limits how many requests are recorded.
// A copy of an evicted one is neither handled again nor refused with an error
// response, as a replay with an unknown message ID is. An Empty ACK is sent again.
func TestOSCORERequestRecordsAreLimited(t *testing.T) {
	const limit = 4
	s, _, reported := newTwoSendersServer(t, limit)
	datagrams := make([]message.Message, 0, 16*limit)
	for mid := range int32(cap(datagrams)) {
		request, _ := s.protect(s.request(message.Confirmable, mid, message.Token{0x01}, []string{"a", emptyPath}[mid%2]))
		datagrams = append(datagrams, request)
		s.receive(request)
		s.reply(len(datagrams))
	}
	count := len(datagrams)
	s.cc.oscoreMu.Lock()
	require.Len(t, s.cc.oscoreRequests.byMessageID, limit)
	require.Len(t, s.cc.oscoreRequests.queue, limit)
	s.cc.oscoreMu.Unlock()
	require.True(t, s.cc.isVerifiedMessageIDReceived(0))
	require.Empty(t, reported.take())

	s.receive(datagrams[count-2])
	require.NotEmpty(t, s.reply(count+1).Payload)
	s.receive(datagrams[0])
	s.requireNoReply(count + 1)
	s.receive(datagrams[1])
	s.reply(count + 2)
	requireEmptyAck(t, s.session.lastWritten(), 1)
	require.Empty(t, reported.take())
	require.Equal(t, int32(count), s.calls.Load(), "a copy was handled again")

	replayed := datagrams[0]
	replayed.MessageID = int32(count)
	s.receive(replayed)
	require.Equal(t, codes.Unauthorized, s.reply(count+3).Code)
}

// So it is with confirmable responses.
func TestOSCOREResponseRecordsAreLimited(t *testing.T) {
	const limit = 2
	reported := &reportedErrors{}
	s := newMixedServer(t, func(cfg *Config) {
		cfg.ResponseMessageCacheMaxEntries = limit
		cfg.Errors = reported.add
	})
	first := s.answerGet(1, message.Confirmable, 0)
	// A request, the ACK of its response.
	for mid := range int32(4 * limit) {
		s.reply(2 * int(mid+1))
		s.answerGet(2*int(mid+1)+1, message.Confirmable, mid+1)
	}
	written := 2 * (4*limit + 1)
	s.reply(written)
	s.cc.oscoreMu.Lock()
	require.Len(t, s.cc.oscoreResponses.byMessageID, limit)
	require.Len(t, s.cc.oscoreResponses.queue, limit)
	s.cc.oscoreMu.Unlock()

	s.receive(first)
	s.reply(written + 1)
	requireEmptyAck(t, s.session.lastWritten(), 0)
	require.Empty(t, reported.take())

	unknown := first
	unknown.MessageID = 1000
	s.receive(unknown)
	s.requireNoReply(written + 1)
	require.Len(t, reported.take(), 1)
}

// A response is accepted also when one of another sender has its message ID.
func TestOSCOREResponsesOfTwoSendersWithSameMessageID(t *testing.T) {
	const mid = 1234
	s := newMixedServer(t, func(*Config) {})
	resp := s.cc.AcquireMessage(s.cc.Context())
	defer s.cc.ReleaseMessage(resp)
	resp.SetMessageID(mid)
	s.cc.recordIncomingOSCOREResponse(resp, newOSCORETestContext(t, "another", "server", "client"), []byte("another"))

	got := s.answerGet(1, message.Confirmable, mid)
	s.reply(2)
	requireEmptyAck(t, s.session.lastWritten(), mid)
	s.receive(got)
	s.reply(3)
	requireEmptyAck(t, s.session.lastWritten(), mid)
}

// A copy of a response that is no longer recorded is acknowledged again, also when
// another sender, whose response was not acknowledged, used its message ID.
func TestEvictedOSCOREResponseWithMessageIDOfAnotherSender(t *testing.T) {
	const mid = 1234
	reported := &reportedErrors{}
	s := newMixedServer(t, func(cfg *Config) {
		cfg.ResponseMessageCacheMaxEntries = 1
		cfg.Errors = reported.add
	})
	got := s.answerGet(1, message.Confirmable, mid)
	s.reply(2)
	resp := s.cc.AcquireMessage(s.cc.Context())
	defer s.cc.ReleaseMessage(resp)
	resp.SetMessageID(mid)
	s.cc.recordIncomingOSCOREResponse(resp, newOSCORETestContext(t, "another", "server", "client"), []byte("another"))

	s.receive(got)
	s.reply(3)
	requireEmptyAck(t, s.session.lastWritten(), mid)
	require.Empty(t, reported.take())
}

// The same holds for a notification while the cancellation of its observation is
// not answered yet.
func TestEvictedOSCORENotificationWhileCancellationIsPending(t *testing.T) {
	token := message.Token{0x01}
	reported := &reportedErrors{}
	s := newMixedServer(t, func(cfg *Config) {
		cfg.ResponseMessageCacheMaxEntries = 1
		cfg.Errors = reported.add
	})
	client := newOSCORETestContext(t, "observation", "client", "server")
	peer := newOSCORETestContext(t, "observation", "server", "client")
	send := func(observe uint32) oscore.Exchange {
		req := s.cc.AcquireMessage(s.cc.Context())
		defer s.cc.ReleaseMessage(req)
		req.SetCode(codes.GET)
		req.SetToken(token)
		req.SetObserve(observe)
		original, err := udpPoolMessageToOSCOREMessage(req)
		require.NoError(t, err)
		protected, exchange, err := client.ProtectRequest(original)
		require.NoError(t, err)
		finish, err := s.cc.trackOSCOREExchange(req, client, exchange)
		require.NoError(t, err)
		finish(true)
		_, exchange, err = peer.UnprotectRequest(protected)
		require.NoError(t, err)
		return exchange
	}
	registration := send(0)
	notifications := make([]message.Message, 0, 2)
	for mid := range int32(2) {
		options, _, err := message.Options{}.SetObserve(make([]byte, 4), uint32(mid)+2)
		require.NoError(t, err)
		notification, err := peer.ProtectResponse(message.Message{
			Code: codes.Content, Type: message.Confirmable, MessageID: mid, Token: token, Options: options,
		}, registration)
		require.NoError(t, err)
		notifications = append(notifications, notification)
	}
	receive := func(notification message.Message) bool {
		resp := s.cc.AcquireMessage(s.cc.Context())
		resp.SetMessage(notification)
		handled := s.cc.processIncomingOSCOREResponse(resp, s.datagram(notification))
		if !handled {
			s.cc.ReleaseMessage(resp)
		}
		return handled
	}
	require.False(t, receive(notifications[0]))
	s.cc.oscoreMu.Lock()
	s.cc.oscoreResponses.find(0, time.Now(), func(*udpOSCOREMessage) bool { return true }).acknowledged = true
	s.cc.oscoreMu.Unlock()
	require.False(t, receive(notifications[1]), "it evicts the first one")
	send(1)

	require.True(t, receive(notifications[0]))
	s.reply(1)
	requireEmptyAck(t, s.session.lastWritten(), 0)
	require.Empty(t, reported.take())

	final, err := peer.ProtectResponse(message.Message{
		Code: codes.NotFound, Type: message.NonConfirmable, MessageID: 2, Token: token,
	}, registration)
	require.NoError(t, err)
	require.False(t, receive(final))
	require.True(t, receive(notifications[0]))
	s.reply(2)
	requireEmptyAck(t, s.session.lastWritten(), 0)
	require.Empty(t, reported.take())
}

// An observation may be canceled with another context than it was registered
// with. A response belongs to the one that verified it.
func TestOSCOREResponseToCancellationWithAnotherContext(t *testing.T) {
	const mid = 1234
	token := message.Token{0x01}
	reported := &reportedErrors{}
	s := newMixedServer(t, func(cfg *Config) { cfg.Errors = reported.add })
	registers, cancels := newOSCORETestContext(t, "first", "client", "server"), newOSCORETestContext(t, "second", "client", "server")
	peers := map[*oscore.Context]*oscore.Context{
		registers: newOSCORETestContext(t, "first", "server", "client"),
		cancels:   newOSCORETestContext(t, "second", "server", "client"),
	}
	// send tracks a request as sent with context. It returns the exchange of the
	// peer for it.
	send := func(context *oscore.Context, observe int) oscore.Exchange {
		req := s.cc.AcquireMessage(s.cc.Context())
		defer s.cc.ReleaseMessage(req)
		req.SetCode(codes.GET)
		req.SetToken(token)
		if observe >= 0 {
			req.SetObserve(uint32(observe))
		}
		original, err := udpPoolMessageToOSCOREMessage(req)
		require.NoError(t, err)
		protected, exchange, err := context.ProtectRequest(original)
		require.NoError(t, err)
		finish, err := s.cc.trackOSCOREExchange(req, context, exchange)
		require.NoError(t, err)
		finish(true)
		_, exchange, err = peers[context].UnprotectRequest(protected)
		require.NoError(t, err)
		return exchange
	}
	answer := func(context *oscore.Context, exchange oscore.Exchange, payload string, options ...message.Option) bool {
		response, err := peers[context].ProtectResponse(message.Message{
			Code: codes.Content, Type: message.Confirmable, MessageID: mid, Token: token, Payload: []byte(payload), Options: options,
		}, exchange)
		require.NoError(t, err)
		resp := s.cc.AcquireMessage(s.cc.Context())
		resp.SetMessage(response)
		refused := s.cc.processIncomingOSCOREResponse(resp, []byte(payload))
		if !refused {
			s.cc.ReleaseMessage(resp)
		}
		return refused
	}
	requireReused := func() {
		t.Helper()
		errs := reported.take()
		require.Len(t, errs, 1)
		require.ErrorIs(t, errs[0], oscore.ErrInvalidOSCOREMessage)
	}

	send(registers, 0)
	require.False(t, answer(cancels, send(cancels, 1), "canceled"))
	require.Empty(t, reported.take())

	require.True(t, answer(cancels, send(cancels, -1), "message ID reused after the cancellation"))
	requireReused()

	token = message.Token{0x02}
	registration := send(registers, 0)
	require.True(t, answer(cancels, send(cancels, 1), "message ID reused for the cancellation"))
	requireReused()

	// Until the cancellation is answered, a notification belongs to the context
	// of the registration, which counts its message IDs on its own.
	observe := func(value byte) message.Option { return message.Option{ID: message.Observe, Value: []byte{value}} }
	require.False(t, answer(registers, registration, "notification", observe(2)))
	require.Empty(t, reported.take())
	require.True(t, answer(registers, registration, "message ID reused for a notification", observe(3)))
	requireReused()

	// So does the response to the cancellation, whose context did not use the
	// message ID yet.
	cancels = newOSCORETestContext(t, "third", "client", "server")
	peers[cancels] = newOSCORETestContext(t, "third", "server", "client")
	token = message.Token{0x03}
	send(registers, 0)
	require.False(t, answer(cancels, send(cancels, 1), "canceled with a third context"))
	require.Empty(t, reported.take())
}

func TestOSCOREMessagesExpire(t *testing.T) {
	now := time.Now()
	messages := udpOSCOREMessages{maxEntries: 2}
	verifying := &udpOSCOREMessage{mid: 9, inFlight: true}
	messages.add(verifying)
	for i := range int32(4) {
		message := &udpOSCOREMessage{mid: i, arrival: uint64(i), inFlight: true, acknowledged: i == 1}
		messages.add(message)
		messages.keep(message, now.Add(time.Duration(i)*time.Second))
	}
	require.Equal(t, responseEvicted, messages.evictedState(0, now))
	require.Equal(t, responseEvictedEmptyAck, messages.evictedState(1, now))
	require.Equal(t, responseUnknown, messages.evictedState(2, now))
	for i := range int32(4) {
		require.True(t, messages.isKnown(i, now), fmt.Sprint(i))
	}
	require.False(t, messages.isKnown(4, now))

	later := now.Add(ExchangeLifetime + 2*time.Second)
	require.False(t, messages.isKnown(2, later), "expired, but not removed yet")
	messages.expire(later)
	require.Len(t, messages.queue, 1)
	require.Nil(t, messages.evicted)
	messages.expire(later.Add(time.Second))
	require.Nil(t, messages.queue)
	require.Len(t, messages.byMessageID, 1, "the one being verified stays")
	messages.remove(verifying)
	require.Empty(t, messages.byMessageID)
}

// Expired records are removed also when no further message arrives.
func TestOSCORERecordsAreRemovedWhenExpired(t *testing.T) {
	s := newMixedServer(t, func(*Config) {})
	request, _ := s.protect(s.request(message.Confirmable, 1, message.Token{0x01}, "a"))
	s.receive(request)
	s.reply(1)
	s.answerGet(2, message.Confirmable, 2)
	s.cc.CheckExpirations(time.Now().Add(ExchangeLifetime + time.Second))
	s.cc.oscoreMu.Lock()
	defer s.cc.oscoreMu.Unlock()
	require.Empty(t, s.cc.oscoreRequests.byMessageID)
	require.Empty(t, s.cc.oscoreResponses.byMessageID)
}

// loadHookCache calls beforeLoad, if set, before a response is loaded.
type loadHookCache struct {
	MessageCache
	beforeLoad *func()
}

func (c loadHookCache) Load(key string, msg *pool.Message) (bool, error) {
	if hook := *c.beforeLoad; hook != nil {
		*c.beforeLoad = nil
		hook()
	}
	return c.MessageCache.Load(key, msg)
}

// A copy gets no reply when that to another sender takes its place in the cache
// while it is loaded.
func TestOSCOREReplyReplacedWhileLoadedIsNotSent(t *testing.T) {
	const mid = 1234
	var beforeLoad func()
	first, second, _ := newTwoSendersServer(t, 0, WithResponseMessageCache(loadHookCache{newMapResponseCache(), &beforeLoad}))
	ofFirst, _ := first.protect(first.request(message.Confirmable, mid, message.Token{0x01}, "a"))
	ofSecond, _ := second.protect(second.request(message.Confirmable, mid, message.Token{0x01}, "b"))
	first.receive(ofFirst)
	first.reply(1)
	first.cc.oscoreMu.Lock()
	known := *first.cc.oscoreRequests.byMessageID[mid][0]
	first.cc.oscoreMu.Unlock()
	beforeLoad = func() {
		second.receive(ofSecond)
		second.reply(2)
	}
	req := first.cc.AcquireMessage(first.cc.Context())
	defer first.cc.ReleaseMessage(req)
	req.SetMessage(ofFirst)
	require.NoError(t, first.cc.retransmitOSCOREResponse(req, known))
	first.requireNoReply(2)
}

// holdHandler lets the handler of the next message with the message ID mid wait
// until the returned function is called, and closes the channel once it waits. The messages are
// processed concurrently. Call it before any message is received.
func (s *mixedServer) holdHandler(mid int32) (waits <-chan struct{}, release func()) {
	waiting, released := make(chan struct{}), make(chan struct{})
	var held atomic.Bool
	s.cc.processReceivedMessage = func(req *pool.Message, cc *Conn, handler config.HandlerFunc[*Conn]) {
		hold := req.MessageID() == mid && held.CompareAndSwap(false, true)
		go cc.ProcessReceivedMessageWithHandler(req, func(w *responsewriter.ResponseWriter[*Conn], r *pool.Message) {
			if hold {
				close(waiting)
				<-released
			}
			handler(w, r)
		})
	}
	release = sync.OnceFunc(func() { close(released) })
	s.t.Cleanup(release)
	return waiting, release
}

// A request evicted while it was handled gets its Empty ACK again, if it was
// lost.
func TestOSCOREEmptyAckToRequestEvictedWhileHandled(t *testing.T) {
	s, _, reported := newTwoSendersServer(t, 1)
	waits, release := s.holdHandler(1)
	request, _ := s.protect(s.request(message.Confirmable, 1, message.Token{0x01}, emptyPath))
	s.receive(request)
	<-waits
	later, _ := s.protect(s.request(message.Confirmable, 2, message.Token{0x02}, "a"))
	s.receive(later)
	s.reply(1)
	s.receive(request)
	s.requireNoReply(1)
	release()
	s.reply(2)
	requireEmptyAck(t, s.session.lastWritten(), 1)
	s.receive(request)
	s.reply(3)
	requireEmptyAck(t, s.session.lastWritten(), 1)
	require.Equal(t, int32(2), s.calls.Load())
	require.Empty(t, reported.take())
}

// The Empty ACK to such a request is not sent for an evicted one of another sender
// with the same message ID, which got another reply.
func TestOSCOREEmptyAckToEvictedRequestIsNotOfAnotherSender(t *testing.T) {
	const mid = 1234
	first, second, _ := newTwoSendersServer(t, 1)
	waits, release := first.holdHandler(mid)
	ofFirst, _ := first.protect(first.request(message.Confirmable, mid, message.Token{0x01}, emptyPath))
	ofSecond, _ := second.protect(second.request(message.Confirmable, mid, message.Token{0x01}, "b"))
	later, _ := second.protect(second.request(message.Confirmable, mid+1, message.Token{0x02}, "c"))
	first.receive(ofFirst)
	<-waits
	for i, request := range []message.Message{ofSecond, later} {
		second.receive(request)
		second.reply(i + 1)
	}
	release()
	first.reply(3)
	requireEmptyAck(t, first.session.lastWritten(), mid)
	second.receive(ofSecond)
	second.requireNoReply(3)
}

// So it is with a confirmable response.
func TestOSCOREEmptyAckToResponseEvictedWhileHandled(t *testing.T) {
	s := newMixedServer(t, func(cfg *Config) {
		cfg.ResponseMessageCacheMaxEntries = 1
		cfg.LimitClientParallelRequests = 2
		cfg.LimitClientEndpointParallelRequests = 2
	})
	waits, release := s.holdHandler(1)
	done := make(chan error, 1)
	go func() {
		resp, err := s.cc.Get(s.cc.Context(), "/held")
		if err == nil {
			s.cc.ReleaseMessage(resp)
		}
		done <- err
	}()
	request := s.reply(1)
	plain, exchange, err := s.client.UnprotectRequest(request)
	require.NoError(t, err)
	s.receive(message.Message{Code: codes.Empty, Type: message.Acknowledgement, MessageID: request.MessageID})
	first, err := s.client.ProtectResponse(message.Message{
		Code: codes.Content, Type: message.Confirmable, MessageID: 1, Token: plain.Token,
	}, exchange)
	require.NoError(t, err)
	s.receive(first)
	<-waits
	s.answerGet(2, message.Confirmable, 2)
	s.reply(3)
	requireEmptyAck(t, s.session.lastWritten(), 2)
	release()
	require.NoError(t, <-done)
	s.reply(4)
	requireEmptyAck(t, s.session.lastWritten(), 1)
	s.receive(first)
	s.reply(5)
	requireEmptyAck(t, s.session.lastWritten(), 1)
}

// The Empty ACK to a request is sent again also when the reply to a later one of
// another sender with the same message ID was cached before.
func TestOSCOREEmptyAckAfterReplyToLaterRequestOfAnotherSender(t *testing.T) {
	const mid = 1234
	first, second, _ := newTwoSendersServer(t, 0)
	waits, release := first.holdHandler(mid)
	ofFirst, _ := first.protect(first.request(message.Confirmable, mid, message.Token{0x01}, emptyPath))
	ofSecond, _ := second.protect(second.request(message.Confirmable, mid, message.Token{0x01}, "b"))
	first.receive(ofFirst)
	<-waits
	second.receive(ofSecond)
	reply := second.reply(1)
	release()
	first.reply(2)
	first.receive(ofFirst)
	first.reply(3)
	requireEmptyAck(t, first.session.lastWritten(), mid)
	second.receive(ofSecond)
	require.Equal(t, reply.Payload, second.reply(4).Payload)
}

// The cache keeps the reply to a later request of another sender also when the
// record of that request was evicted. A copy of the earlier request, which was
// still being verified meanwhile, does not get that reply.
func TestOSCOREReplyDeclinedByCacheIsNotOfThisRequest(t *testing.T) {
	const mid = 1234
	first, second, _ := newTwoSendersServer(t, 1)
	cc := first.cc
	earlier := &udpOSCOREMessage{mid: mid, arrival: 1, sender: first.client, inFlight: true}
	later := &udpOSCOREMessage{mid: mid, arrival: 2, sender: second.client, inFlight: true}
	other := &udpOSCOREMessage{mid: mid + 1, arrival: 3, sender: second.client, inFlight: true}
	reply := func(arrival uint64, payload string) {
		resp := pool.NewMessage(cc.Context())
		resp.SetCode(codes.Changed)
		resp.SetType(message.Acknowledgement)
		resp.SetMessageID(mid)
		resp.SetBody(strings.NewReader(payload))
		ctx := context.WithValue(cc.Context(), udpOSCORERequestContextKey{}, udpOSCORERequestContext{arrival: arrival})
		require.NoError(t, cc.addVerifiedResponseToCache(ctx, mid, resp))
	}
	cc.oscoreRequests.add(earlier)
	cc.oscoreRequests.add(later)
	cc.oscoreRequests.keep(later, time.Now())
	reply(later.arrival, "later")
	cc.oscoreRequests.add(other)
	cc.oscoreRequests.keep(other, time.Now())
	require.Nil(t, cc.oscoreRequests.ofArrival(mid, later.arrival), "the record was not evicted")
	cc.oscoreRequests.keep(earlier, time.Now())
	reply(earlier.arrival, "earlier")

	duplicate := pool.NewMessage(cc.Context())
	duplicate.SetCode(codes.POST)
	duplicate.SetType(message.Confirmable)
	duplicate.SetMessageID(mid)
	require.NoError(t, cc.retransmitOSCOREResponse(duplicate, *earlier))
	first.requireNoReply(0)
}

// What is remembered of evicted messages with one message ID is an Empty ACK only
// if all of them got one. A late Empty ACK to an expired message changes nothing.
func TestOSCOREEvictedMessagesWithSameMessageID(t *testing.T) {
	const mid = 7
	now := time.Now()
	state := func(acknowledged ...bool) responseState {
		messages := udpOSCOREMessages{maxEntries: 1}
		for i, ack := range append(acknowledged, false) {
			message := &udpOSCOREMessage{mid: mid, arrival: uint64(i + 1), acknowledged: ack}
			if i == len(acknowledged) {
				message.mid = mid + 1
			}
			messages.add(message)
			messages.keep(message, now)
		}
		return messages.evictedState(mid, now)
	}
	require.Equal(t, responseEvictedEmptyAck, state(true))
	require.Equal(t, responseEvictedEmptyAck, state(true, true))
	require.Equal(t, responseEvicted, state(true, false))
	require.Equal(t, responseEvicted, state(false, true))

	messages := udpOSCOREMessages{maxEntries: 1}
	for i, received := range []time.Time{now.Add(-2 * ExchangeLifetime), now, now} {
		message := &udpOSCOREMessage{mid: []int32{mid, mid, mid + 1}[i], arrival: uint64(i + 1)}
		messages.add(message)
		messages.keep(message, received)
	}
	messages.recordReply(mid, 1, true, true, oscoreReplyDigest{})
	require.Equal(t, responseEvicted, messages.evictedState(mid, now), "the Empty ACK was to the expired message")
	messages.recordReply(mid, 2, false, true, oscoreReplyDigest{})
	require.Equal(t, responseEvicted, messages.evictedState(mid, now))
	messages.recordReply(mid, 2, true, true, oscoreReplyDigest{})
	require.Equal(t, responseEvictedEmptyAck, messages.evictedState(mid, now))
}

// An Empty ACK to a message that was evicted, and whose message ID is no longer
// remembered, is not taken for one to a later message with that message ID.
func TestOSCORELateEmptyAckToForgottenMessage(t *testing.T) {
	const mid = 7
	type received struct {
		mid   int32
		after time.Duration
	}
	for name, tt := range map[string]struct {
		messages []received
		late     uint64
	}{
		"remembered until its tombstone ended": {
			messages: []received{{mid, 0}, {1, 0}, {2, 100 * time.Second}, {mid, 250 * time.Second}, {3, 250 * time.Second}},
			late:     1,
		},
		"evicted shortly before it expires": {
			messages: []received{{1, 0}, {mid, 10 * time.Second}, {mid, 250 * time.Second}, {2, 250 * time.Second}},
			late:     2,
		},
	} {
		t.Run(name, func(t *testing.T) {
			now := time.Now()
			start := now.Add(-250 * time.Second)
			messages := udpOSCOREMessages{maxEntries: 1}
			for i, r := range tt.messages {
				message := &udpOSCOREMessage{mid: r.mid, arrival: uint64(i + 1)}
				messages.add(message)
				messages.keep(message, start.Add(r.after))
			}
			require.Equal(t, responseEvicted, messages.evictedState(mid, now))
			messages.recordReply(mid, tt.late, true, true, oscoreReplyDigest{})
			require.Equal(t, responseEvicted, messages.evictedState(mid, now))
			messages.recordReply(mid, uint64(len(tt.messages)-1), true, true, oscoreReplyDigest{})
			require.Equal(t, responseEvictedEmptyAck, messages.evictedState(mid, now))
		})
	}
}
