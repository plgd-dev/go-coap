package blockwise

import (
	"bytes"
	"context"
	"testing"
	"time"

	"github.com/plgd-dev/go-coap/v3/internal/observationinstance"
	"github.com/plgd-dev/go-coap/v3/internal/unverifiedresponse"
	"github.com/plgd-dev/go-coap/v3/message"
	"github.com/plgd-dev/go-coap/v3/message/codes"
	"github.com/plgd-dev/go-coap/v3/message/pool"
	"github.com/plgd-dev/go-coap/v3/net/observation"
	"github.com/stretchr/testify/require"
)

// newLimitedObservationClient returns a client whose limit of received
// responses is 1024 bytes, and a function that returns the errors its
// block-wise layer reported.
func newLimitedObservationClient(t *testing.T) (*observationInstanceClient, *[]error) {
	c := newObservationInstanceClient(t)
	errs := new([]error)
	c.bw.errors = func(err error) { *errs = append(*errs, err) }
	c.bw.SetMaxReceiveResponseBodySize(1024)
	return c, errs
}

// oversized returns the first block of a notification with Observe 8 whose
// Size2 exceeds the limit.
func (c *observationInstanceClient) oversized() *pool.Message {
	resp := blockOf(c.t, c.body, c.token, 0)
	resp.SetObserve(8)
	resp.SetOptionUint32(message.Size2, 4096)
	return resp
}

type registrationResult struct {
	o   *observation.Observation[*observedConn]
	err error
}

func inBackground(result func() (*observation.Observation[*observedConn], error)) <-chan registrationResult {
	done := make(chan registrationResult, 1)
	go func() {
		o, err := result()
		done <- registrationResult{o: o, err: err}
	}()
	return done
}

func requireRegistrationResult(t *testing.T, done <-chan registrationResult) registrationResult {
	t.Helper()
	select {
	case r := <-done:
		return r
	case <-time.After(5 * time.Second):
		require.FailNow(t, "the registration still waits")
		return registrationResult{}
	}
}

// A notification refused for its size while the rest of the first response is
// fetched ends the registration once the continuation that fetches that rest
// expires: no response that could complete the registration is fetched any
// longer, and a late reply to the continuation is dropped.
func TestRefusedNotificationEndsRegistrationWhenContinuationExpires(t *testing.T) {
	c, errs := newLimitedObservationClient(t)
	done := inBackground(c.startObservation(context.Background()))
	next := c.receive(c.notification())
	require.NotNil(t, next)
	require.Nil(t, c.receive(c.oversized()))
	require.Len(t, *errs, 1)
	require.ErrorIs(t, (*errs)[0], ErrRequestEntityTooLarge)

	c.bw.CheckExpirations(time.Now())
	req, ok := c.handler.GetObservationRequest(c.token)
	require.True(t, ok)
	require.NotNil(t, observationinstance.RegistrationOf(req.Context()), "the registration must wait while the first response is fetched")

	c.bw.CheckExpirations(time.Now().Add(2 * time.Hour))
	require.ErrorIs(t, requireRegistrationResult(t, done).err, ErrRequestEntityTooLarge)
	c.receive(blockOf(t, c.body, next.Token(), 1))
	require.Zero(t, c.delivered())
}

// A first response whose continuation cannot be stored, as the sending cache
// is full, is dropped and no longer counts as fetched: a notification refused
// for its size after it ends the registration at once.
func TestRefusedNotificationEndsRegistrationWhenContinuationWasNotStored(t *testing.T) {
	c, errs := newLimitedObservationClient(t)
	c.bw.SetSendingMessagesCacheMaxEntries(1)
	msg := c.bw.cc.AcquireMessage(t.Context())
	msg.SetCode(codes.Content)
	_, _, err := c.bw.storeSendingMessage(testKey(1), newSendingMessage(msg), time.Now().Add(time.Hour))
	require.NoError(t, err)

	done := inBackground(c.startObservation(context.Background()))
	require.Nil(t, c.receive(c.notification()), "no continuation is requested")
	require.Equal(t, 1, c.bw.sendingMessagesCache.Length())
	require.Nil(t, c.receive(c.oversized()))
	require.NotEmpty(t, *errs)
	require.ErrorIs(t, (*errs)[len(*errs)-1], ErrRequestEntityTooLarge)
	require.ErrorIs(t, requireRegistrationResult(t, done).err, ErrRequestEntityTooLarge)
	require.Zero(t, c.delivered())
}

// A notification refused for its size after the first response was completed,
// but before it is delivered, does not end the registration: that response
// completes it.
func TestRefusedNotificationKeepsRegistrationWhileFirstResponseIsDelivered(t *testing.T) {
	for _, tc := range []struct {
		name  string
		reply func(c *observationInstanceClient, continuation message.Token) *pool.Message
		body  string
	}{
		{name: lastBlockReply, reply: func(c *observationInstanceClient, continuation message.Token) *pool.Message {
			return blockOf(c.t, c.body, continuation, 1)
		}, body: "0123456789abcdef0123456789abcdef"},
		{name: restartedInOneBlock, reply: func(c *observationInstanceClient, continuation message.Token) *pool.Message {
			return blockOf(c.t, []byte(shortBody), continuation, 0)
		}, body: shortBody},
		{name: withoutBlock2, reply: func(_ *observationInstanceClient, continuation message.Token) *pool.Message {
			return continuationReply(continuation, codes.Content, []byte(shortBody))
		}, body: shortBody},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c, errs := newLimitedObservationClient(t)
			result := inBackground(c.startObservation(context.Background()))
			next := c.receive(c.notification())
			require.NotNil(t, next)
			refused := false
			c.beforeDelivery = func() {
				refused = true
				require.Nil(t, c.receive(c.oversized()))
			}
			require.Nil(t, c.receive(tc.reply(c, next.Token())))
			require.True(t, refused)
			require.Len(t, *errs, 1)
			require.ErrorIs(t, (*errs)[0], ErrRequestEntityTooLarge)

			r := requireRegistrationResult(t, result)
			require.NoError(t, r.err)
			require.Equal(t, []observedNotification{{observe: 7, body: tc.body}}, c.notifications(r.o))
		})
	}
}

// A block refused for its size that was found to answer an observation which
// then ended does not drop the partial response to the observation that
// reuses the token since. While its observation has not ended, it drops the
// transfer it belongs to.
func TestRefusedBlockOfEndedObservationKeepsTransferOfNextOne(t *testing.T) {
	for _, ended := range []bool{false, true} {
		t.Run(map[bool]string{false: "current observation", true: "ended observation"}[ended], func(t *testing.T) {
			c, errs := newLimitedObservationClient(t)
			firstCtx, endFirst := context.WithCancel(context.Background())
			defer endFirst()
			current := inBackground(c.startObservation(firstCtx))
			// A response without Observe is fetched on the token of the
			// registration.
			buffer := func() {
				require.NotNil(t, c.receive(blockOf(t, c.body, c.token, 0)))
				require.Equal(t, 1, c.bw.receivingMessagesCache.Length())
			}
			if ended {
				secondCtx, endSecond := context.WithCancel(context.Background())
				defer endSecond()
				c.beforeLookup = func() {
					endFirst()
					require.ErrorIs(t, requireRegistrationResult(t, current).err, context.Canceled)
					// The deregistration holds the token until it ends.
					require.Eventually(t, func() bool { return !c.handler.Observing() }, 5*time.Second, time.Millisecond)
					current = inBackground(c.startObservation(secondCtx))
					buffer()
				}
			} else {
				buffer()
			}
			stale := blockOf(t, bytes.Repeat([]byte{9}, 32), c.token, 0)
			stale.SetOptionUint32(message.Size2, 4096)
			require.Nil(t, c.receive(stale))
			require.Len(t, *errs, 1)
			require.ErrorIs(t, (*errs)[0], ErrRequestEntityTooLarge)
			if !ended {
				require.Zero(t, c.bw.receivingMessagesCache.Length())
				require.ErrorIs(t, requireRegistrationResult(t, current).err, ErrRequestEntityTooLarge)
				return
			}
			require.Equal(t, 1, c.bw.receivingMessagesCache.Length(), "the transfer of the next observation must go on")
			// The registration is still undecided, so a fitting response
			// completes it. The first result counts: a refusal by the stale
			// block would be it.
			fitting := continuationReply(c.token, codes.Content, []byte(registered))
			fitting.SetObserve(1)
			require.Nil(t, c.receive(fitting))
			r := requireRegistrationResult(t, current)
			require.NoError(t, r.err)
			require.Equal(t, []observedNotification{{observe: 1, body: registered}}, c.notifications(r.o))
			require.Len(t, *errs, 1)
		})
	}
}

// A notification refused for its size while a response without Observe, which
// is fetched with the token of the registration, is delivered does not end the
// registration: that response completes it.
func TestRefusedNotificationKeepsRegistrationWhileResponseWithoutObserveIsDelivered(t *testing.T) {
	c, errs := newLimitedObservationClient(t)
	result := inBackground(c.startObservation(context.Background()))
	require.NotNil(t, c.receive(blockOf(t, c.body, c.token, 0)))
	refused := false
	c.beforeDelivery = func() {
		refused = true
		require.Nil(t, c.receive(c.oversized()))
	}
	require.Nil(t, c.receive(blockOf(t, c.body, c.token, 1)))
	require.True(t, refused)
	require.Len(t, *errs, 1)
	require.ErrorIs(t, (*errs)[0], ErrRequestEntityTooLarge)
	r := requireRegistrationResult(t, result)
	require.NoError(t, r.err)
	require.Equal(t, []observedNotification{{body: string(c.body)}}, c.notifications(r.o))
}

// A response without Observe whose transfer cannot be stored, as the receive
// cache is full, does not count as fetched: a notification refused for its
// size after it ends the registration at once.
func TestRefusedNotificationEndsRegistrationWhenTransferWasNotStored(t *testing.T) {
	c, _ := newLimitedObservationClient(t)
	c.bw.SetReceivingMessagesCacheMaxEntries(1)
	other := blockOf(t, c.body, message.Token{0x43}, 0)
	_, unlock, err := c.bw.getCachedReceivedMessage(nil, other, receivedBlock{exchangeKey: tokenExchangeKey(other.Token())}, time.Now().Add(time.Hour))
	require.NoError(t, err)
	unlock()

	done := inBackground(c.startObservation(context.Background()))
	require.Nil(t, c.receive(blockOf(t, c.body, c.token, 0)), "no block is requested")
	require.Equal(t, 1, c.bw.receivingMessagesCache.Length())
	require.Nil(t, c.receive(c.oversized()))
	require.ErrorIs(t, requireRegistrationResult(t, done).err, ErrRequestEntityTooLarge)
}

// A response that OSCORE has not verified yet and that starts once a
// notification was refused for its size does not prolong the registration:
// it ends with the response that was fetched before.
func TestRefusedNotificationEndsRegistrationDespiteLaterUnverifiedResponse(t *testing.T) {
	for _, observed := range []bool{false, true} {
		t.Run(map[bool]string{false: "without Observe", true: "with Observe"}[observed], func(t *testing.T) {
			c, _ := newLimitedObservationClient(t)
			done := inBackground(c.startObservation(context.Background()))
			next := c.receive(c.notification())
			require.NotNil(t, next)
			require.Nil(t, c.receive(c.oversized()))
			unverified := blockOf(t, c.body, c.token, 0)
			if observed {
				unverified.SetObserve(9)
			}
			unverified.SetContext(unverifiedresponse.With(unverified.Context()))
			require.NotNil(t, c.receive(unverified))
			c.receive(continuationReply(next.Token(), codes.InternalServerError, nil))
			require.ErrorIs(t, requireRegistrationResult(t, done).err, ErrRequestEntityTooLarge)
		})
	}
}

// A notification refused for its size while a response without Observe is
// fetched ends the registration once that response will not complete it,
// however its transfer ends.
func TestRefusedNotificationEndsRegistrationWhenTransferEnds(t *testing.T) {
	block := func(c *observationInstanceClient, num int64) *pool.Message {
		resp := blockOf(t, c.body, c.token, num)
		resp.SetContext(unverifiedresponse.With(resp.Context()))
		return resp
	}
	for name, end := range map[string]func(c *observationInstanceClient){
		"transfer expires": func(c *observationInstanceClient) { c.bw.CheckExpirations(time.Now().Add(2 * time.Hour)) },
		"deleted":          func(c *observationInstanceClient) { c.bw.deleteReceivedMessage(tokenExchangeKey(c.token)) },
		// The rejection of a block that is not verified yet does not end the
		// registration itself.
		"unverified block rejected": func(c *observationInstanceClient) {
			c.bw.errors = func(error) {}
			last := block(c, 1)
			last.SetCode(codes.InternalServerError)
			c.receive(last)
		},
		"response refused": func(c *observationInstanceClient) {
			c.refuseDelivery = true
			c.receive(block(c, 1))
		},
	} {
		t.Run(name, func(t *testing.T) {
			c, _ := newLimitedObservationClient(t)
			done := inBackground(c.startObservation(context.Background()))
			require.NotNil(t, c.receive(block(c, 0)))
			require.Nil(t, c.receive(c.oversized()))
			req, ok := c.handler.GetObservationRequest(c.token)
			require.True(t, ok)
			require.NotNil(t, observationinstance.RegistrationOf(req.Context()), "the registration must wait while the response is fetched")
			end(c)
			require.ErrorIs(t, requireRegistrationResult(t, done).err, ErrRequestEntityTooLarge)
			require.Zero(t, c.delivered())
		})
	}
}

// fetchCounter counts the responses that a registration is told are fetched.
type fetchCounter struct {
	observationinstance.Registration
	fetching int
}

func (c *fetchCounter) BeginFetch(bool) bool {
	c.fetching++
	return true
}

func (c *fetchCounter) EndFetch() { c.fetching-- }

// The end of a fetch is told once, also when a transfer expires while its last
// block completes it.
func TestRegistrationFetchEndsOnce(t *testing.T) {
	counter := &fetchCounter{}
	req := pool.NewMessage(observationinstance.WithRegistration(t.Context(), counter))
	end := beginRegistrationFetch(pool.NewMessage(t.Context()), req)
	require.Equal(t, 1, counter.fetching)
	end()
	end()
	require.Zero(t, counter.fetching)
}

// refusalRecorder is a registration that keeps only the first refusal.
type refusalRecorder struct {
	observationinstance.Registration
	refusals int
}

func (r *refusalRecorder) Refuse(error) bool {
	r.refusals++
	return r.refusals == 1
}

// The transfers that expired are removed only for the refusal that the
// registration keeps, so that a peer that repeats oversized notifications
// does not make each of them search the caches.
func TestOnlyKeptRefusalRemovesExpiredTransfers(t *testing.T) {
	c, _ := newLimitedObservationClient(t)
	registration := &refusalRecorder{}
	fail := c.bw.responseWaitFailer(observationinstance.WithRegistration(t.Context(), registration), rejectedResponse{observed: true})
	require.NotNil(t, fail)
	storeExpired := func(key uint64) {
		msg := c.bw.cc.AcquireMessage(t.Context())
		_, _, err := c.bw.storeSendingMessage(testKey(key), newSendingMessage(msg), time.Now().Add(-time.Second))
		require.NoError(t, err)
		require.Equal(t, 1, c.bw.sendingMessagesCache.Length())
	}
	storeExpired(1)
	fail(ErrRequestEntityTooLarge)
	require.Zero(t, c.bw.sendingMessagesCache.Length(), "the kept refusal removes what expired")
	storeExpired(2)
	fail(ErrRequestEntityTooLarge)
	require.Equal(t, 2, registration.refusals)
	require.Equal(t, 1, c.bw.sendingMessagesCache.Length(), "a later refusal does not search the caches")
}
