package client

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/plgd-dev/go-coap/v3/message"
	"github.com/plgd-dev/go-coap/v3/message/codes"
	"github.com/plgd-dev/go-coap/v3/message/pool"
	"github.com/plgd-dev/go-coap/v3/net/blockwise"
	netClient "github.com/plgd-dev/go-coap/v3/net/client"
	"github.com/plgd-dev/go-coap/v3/net/oscore"
	"github.com/plgd-dev/go-coap/v3/udp/coder"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type udpOSCOREPeerRequest struct {
	request  message.Message
	exchange oscore.Exchange
}

// udpOSCOREObservePeer is an OSCORE server that answers the requests of cc
// with token.
type udpOSCOREObservePeer struct {
	cc        *Conn
	server    *oscore.Context
	requests  chan udpOSCOREPeerRequest
	token     message.Token
	sequence  uint32
	messageID int32
	// registration is the exchange of the last registration, as the peer
	// knows it.
	registration oscore.Exchange
}

func newUDPOSCOREObservePeer(t *testing.T, configure ...func(*Config)) *udpOSCOREObservePeer {
	t.Helper()
	const masterSecret = "UDP OSCORE observation owner"
	clientContext, err := oscore.NewContext(oscore.ContextConfig{
		UnsafeVolatileSenderSequence: true,
		AcceptReplayStateLoss:        true,
		MasterSecret:                 []byte(masterSecret),
		SenderID:                     []byte("client"),
		RecipientID:                  []byte("server"),
	})
	require.NoError(t, err)
	serverContext, err := oscore.NewContext(oscore.ContextConfig{
		UnsafeVolatileSenderSequence: true,
		AcceptReplayStateLoss:        true,
		MasterSecret:                 []byte(masterSecret),
		SenderID:                     []byte("server"),
		RecipientID:                  []byte("client"),
	})
	require.NoError(t, err)
	processor, err := oscore.NewProcessor(oscore.ProcessorConfig{Contexts: []*oscore.Context{clientContext}})
	require.NoError(t, err)
	p := &udpOSCOREObservePeer{
		server:    serverContext,
		requests:  make(chan udpOSCOREPeerRequest, 16),
		token:     message.Token("owned"),
		messageID: 0x4000,
	}
	session := &responseRecordingSession{recordingSession: newRecordingSession()}
	t.Cleanup(func() { _ = session.Close() })
	session.onWrite = func(req *pool.Message) error {
		if req.Code() < codes.GET || req.Code() > codes.IPATCH {
			return nil
		}
		wire, wireErr := udpPoolMessageToOSCOREMessage(req)
		if wireErr != nil {
			return wireErr
		}
		request, exchange, unprotectErr := serverContext.UnprotectRequest(wire)
		if unprotectErr != nil {
			return unprotectErr
		}
		p.requests <- udpOSCOREPeerRequest{request: request, exchange: exchange}
		ack := p.cc.AcquireMessage(context.Background())
		defer p.cc.ReleaseMessage(ack)
		ack.SetType(message.Acknowledgement)
		ack.SetMessageID(req.MessageID())
		p.cc.handleSpecialMessages(ack)
		return nil
	}
	cfg := DefaultConfig
	cfg.Errors = func(error) {}
	cfg.BlockwiseEnable = false
	cfg.OSCORE = processor
	cfg.GetToken = func() (message.Token, error) { return p.token, nil }
	for _, c := range configure {
		c(&cfg)
	}
	p.cc = NewConnWithOpts(session, &cfg)
	t.Cleanup(func() { _ = p.cc.Close() })
	return p
}

// request returns the next request that cc sent, unprotected, and its
// exchange.
func (p *udpOSCOREObservePeer) request(t *testing.T) (message.Message, oscore.Exchange) {
	t.Helper()
	select {
	case r := <-p.requests:
		return r.request, r.exchange
	case <-time.After(time.Second):
		require.FailNow(t, "no request was sent")
		return message.Message{}, oscore.Exchange{}
	}
}

// respond passes cc a separate, non-confirmable protected response to exchange, with an
// Observe option when observe is set.
func (p *udpOSCOREObservePeer) respond(t *testing.T, exchange oscore.Exchange, code codes.Code, observe bool) {
	t.Helper()
	var options message.Options
	if observe {
		p.sequence++
		var err error
		options, _, err = options.SetObserve(make([]byte, 4), p.sequence)
		require.NoError(t, err)
	}
	response, err := p.server.ProtectResponseWithPartialIV(message.Message{
		Code: code, Token: p.token, Options: options, Payload: []byte("state"),
	}, exchange)
	require.NoError(t, err)
	p.messageID++
	response.Type = message.NonConfirmable
	response.MessageID = p.messageID
	msg := pool.NewMessage(context.Background())
	msg.SetMessage(response)
	datagram, err := msg.MarshalWithEncoder(coder.DefaultCoder)
	require.NoError(t, err)
	require.NoError(t, p.cc.Process(nil, datagram))
}

// observe registers an observation with the token of p, which the peer
// accepts.
func (p *udpOSCOREObservePeer) observe(t *testing.T) netClient.Observation {
	t.Helper()
	type result struct {
		obs netClient.Observation
		err error
	}
	registered := make(chan result, 1)
	go func() {
		obs, err := p.cc.Observe(context.Background(), "/owned", func(*pool.Message) {})
		registered <- result{obs: obs, err: err}
	}()
	request, exchange := p.request(t)
	observe, err := request.Options.Observe()
	require.NoError(t, err)
	require.Zero(t, observe)
	p.registration = exchange
	p.respond(t, exchange, codes.Content, true)
	select {
	case r := <-registered:
		require.NoError(t, r.err)
		return r.obs
	case <-time.After(time.Second):
		require.FailNow(t, "the observation was not registered")
		return nil
	}
}

func (p *udpOSCOREObservePeer) exchange(t *testing.T) (udpOSCOREExchange, bool) {
	t.Helper()
	p.cc.oscoreMu.Lock()
	defer p.cc.oscoreMu.Unlock()
	exchange, ok := p.cc.oscoreExchanges[string(p.token)]
	return exchange, ok
}

// requireOSCOREStateExpires checks that the OSCORE state of the token is
// gone once its exchange lifetime passed.
func (p *udpOSCOREObservePeer) requireOSCOREStateExpires(t *testing.T) {
	t.Helper()
	key := string(p.token)
	if exchange, ok := p.exchange(t); ok {
		require.False(t, exchange.expires.IsZero(), "the OSCORE exchange of the ended observation never expires")
	}
	p.cc.expireOSCORERequests(time.Now().Add(ExchangeLifetime + time.Second))
	p.cc.oscoreMu.Lock()
	defer p.cc.oscoreMu.Unlock()
	require.NotContains(t, p.cc.oscoreExchanges, key)
	require.NotContains(t, p.cc.oscoreRequiredResponses, key)
}

// An observation that ended frees its token, and a later observation may
// register with it before the connection releases what the ended one kept.
// That release must keep the OSCORE exchange of the later observation from
// expiring, and keep the OSCORE binding of an observation that the peer
// registered with the token.
func TestOSCOREEndOfObservationKeepsStateThatReusesToken(t *testing.T) {
	p := newUDPOSCOREObservePeer(t)
	key := string(p.token)
	earlier := p.observe(t)
	require.True(t, p.cc.observationHandler.ForgetObservation(p.token))
	later := p.observe(t)

	laterExchange, ok := p.exchange(t)
	require.True(t, ok)
	require.Same(t, later, laterExchange.owner, "the exchange of the later observation must be owned by it")
	require.True(t, laterExchange.expires.IsZero(), "%+v", laterExchange)
	p.cc.oscoreMu.Lock()
	// The peer registered an observation of its own with the token.
	p.cc.oscoreObservations[key] = udpOSCORERequestContext{context: p.server}
	p.cc.oscoreMu.Unlock()

	// The release of the ended observation, delayed after the later
	// registration.
	p.cc.CancelObservationInstance(p.token, earlier)

	current, ok := p.exchange(t)
	require.True(t, ok)
	require.Equal(t, laterExchange.exchange, current.exchange)
	require.Equal(t, laterExchange.expires, current.expires,
		"the release of the ended observation changed the expiry of the OSCORE exchange of the later one")
	p.cc.oscoreMu.Lock()
	require.True(t, p.cc.oscoreRequiredResponses.HasToken(key))
	require.Contains(t, p.cc.oscoreObservations, key,
		"the release of the ended observation removed the OSCORE binding of the observation of the peer")
	delete(p.cc.oscoreObservations, key)
	p.cc.oscoreMu.Unlock()

	// The end of the later observation releases its own state.
	require.True(t, p.cc.observationHandler.ForgetObservation(p.token))
	p.requireOSCOREStateExpires(t)
}

// The end of an observation still releases the OSCORE state of its own
// registration, however it ends.
func TestOSCOREEndOfObservationReleasesItsOwnState(t *testing.T) {
	for _, tc := range []struct {
		name string
		end  func(t *testing.T, p *udpOSCOREObservePeer, obs netClient.Observation)
	}{
		{
			name: "forget",
			end: func(t *testing.T, p *udpOSCOREObservePeer, _ netClient.Observation) {
				require.True(t, p.cc.observationHandler.ForgetObservation(p.token))
			},
		},
		{
			name: "cancel",
			end: func(t *testing.T, p *udpOSCOREObservePeer, obs netClient.Observation) {
				canceled := make(chan error, 1)
				go func() { canceled <- obs.Cancel(context.Background()) }()
				request, exchange := p.request(t)
				observe, err := request.Options.Observe()
				require.NoError(t, err)
				require.Equal(t, uint32(1), observe)
				p.respond(t, exchange, codes.Content, false)
				require.NoError(t, <-canceled)
			},
		},
		{
			name: "terminal response",
			end: func(t *testing.T, p *udpOSCOREObservePeer, obs netClient.Observation) {
				p.respond(t, p.registration, codes.NotFound, false)
				require.Eventually(t, obs.Canceled, time.Second, time.Millisecond)
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := newUDPOSCOREObservePeer(t)
			obs := p.observe(t)
			exchange, ok := p.exchange(t)
			require.True(t, ok)
			require.Same(t, obs, exchange.owner, "the exchange of the observation must be owned by it")
			require.True(t, exchange.expires.IsZero(), "the OSCORE exchange of an active observation does not expire")
			tc.end(t, p, obs)
			p.requireOSCOREStateExpires(t)
		})
	}
}

// The release of an ended observation may run while a later registration
// with its token is being sent. When that registration is not sent, the
// OSCORE exchange of the ended observation is restored, and it must expire
// as the release let it.
func TestOSCOREEndOfObservationExpiresExchangeThatUnsentRequestRestores(t *testing.T) {
	p := newUDPOSCOREObservePeer(t)
	key := string(p.token)
	earlier := p.observe(t)
	require.True(t, p.cc.observationHandler.ForgetObservation(p.token))
	// The release of the earlier observation is delayed: its exchange is as
	// before it ended.
	p.cc.oscoreMu.Lock()
	exchange := p.cc.oscoreExchanges[key]
	exchange.expires = time.Time{}
	p.cc.oscoreExchanges[key] = exchange
	exchange.record.exchange = exchange
	p.cc.oscoreMu.Unlock()

	session := p.cc.session.(*responseRecordingSession)
	// A deregistration would be sent, with the token, by a goroutine of its
	// own; it is held here until the test ends, so that the test fails
	// whenever one is started rather than only when it is still pending.
	// The cleanup waits for the held writes to return. The hold is bounded,
	// so a later write on the test's own goroutine fails the test instead of
	// hanging it.
	release := make(chan struct{})
	var heldMu sync.Mutex // orders heldWrites.Add before heldWrites.Wait
	var heldWrites sync.WaitGroup
	var heldTooLong atomic.Bool
	t.Cleanup(func() {
		heldMu.Lock()
		close(release)
		heldMu.Unlock()
		heldWrites.Wait()
		assert.False(t, heldTooLong.Load(), "a later write was held until its timeout")
	})
	var writes atomic.Int32
	session.onWrite = func(*pool.Message) error {
		if writes.Add(1) > 1 {
			heldMu.Lock()
			select {
			case <-release:
				heldMu.Unlock()
				return errors.New("not sent")
			default:
			}
			heldWrites.Add(1)
			heldMu.Unlock()
			defer heldWrites.Done()
			select {
			case <-release:
			case <-time.After(10 * time.Second):
				heldTooLong.Store(true)
			}
			return errors.New("not sent")
		}
		// The release runs while the later registration is pending.
		p.cc.CancelObservationInstance(p.token, earlier)
		// The registration is not sent: an error that does not say so
		// would leave it possibly sent, and the observation handler would
		// deregister it with the token in a goroutine of its own, racing
		// with the checks below.
		return &netClient.RequestNotSentError{Err: errors.New("not sent")}
	}
	_, err := p.cc.Observe(context.Background(), "/owned", func(*pool.Message) {})
	require.Error(t, err)
	// A registration that was not sent ends at once: no deregistration with
	// the token may be pending while the state of the token is checked.
	require.False(t, p.cc.observationHandler.Observing(),
		"the registration that was not sent started a deregistration")

	restored, ok := p.exchange(t)
	require.True(t, ok)
	require.Equal(t, exchange.exchange, restored.exchange)
	require.False(t, restored.expires.IsZero(),
		"the restored OSCORE exchange of the ended observation never expires")
	p.requireOSCOREStateExpires(t)
}

// The owner of a registration is looked up before its OSCORE exchange is
// published, and the observation can end, and its release run, before or
// after that. A protected notification that answers the registration of the
// ended observation must not keep its OSCORE exchange from expiring.
func TestOSCOREObservationEndedWhileRegisteringExpiresState(t *testing.T) {
	for _, tc := range []struct {
		name          string
		beforePublish bool
	}{
		{name: "before the exchange is published", beforePublish: true},
		{name: "after the exchange is published"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := newUDPOSCOREObservePeer(t)
			ended := make(chan any, 1)
			var once sync.Once
			end := func() {
				once.Do(func() {
					o, ok := p.cc.observationHandler.GetObservationByToken(p.token)
					if !ok || !p.cc.observationHandler.ForgetObservation(p.token) {
						ended <- nil
						return
					}
					ended <- o
				})
			}
			if tc.beforePublish {
				p.cc.afterOSCORERegistrationOwnerLookup = end
			} else {
				session := p.cc.session.(*responseRecordingSession)
				write := session.onWrite
				session.onWrite = func(req *pool.Message) error {
					end()
					return write(req)
				}
			}
			ctx, cancel := context.WithCancel(context.Background())
			done := make(chan struct{})
			go func() {
				defer close(done)
				_, _ = p.cc.Observe(ctx, "/owned", func(*pool.Message) {})
			}()
			t.Cleanup(func() {
				cancel()
				<-done
			})
			request, exchange := p.request(t)
			observe, err := request.Options.Observe()
			require.NoError(t, err)
			require.Zero(t, observe)
			owner := <-ended
			require.NotNil(t, owner, "the observation did not end while its registration was sent")
			current, ok := p.exchange(t)
			require.True(t, ok)
			require.Same(t, owner, current.owner)

			// The peer accepts the registration of the ended observation.
			p.respond(t, exchange, codes.Content, true)
			p.requireOSCOREStateExpires(t)
		})
	}
}

// An observation can end, and its release run and find nothing, before its
// registration looks its owner up. The OSCORE exchange that the registration
// then publishes must expire without a further release of the observation,
// also when the peer accepts the registration.
func TestOSCOREObservationEndedBeforeOwnerLookupExpiresState(t *testing.T) {
	p := newUDPOSCOREObservePeer(t)
	ended := make(chan any, 1)
	p.cc.beforeOSCORERegistrationOwnerLookup = func() {
		o, ok := p.cc.observationHandler.GetObservationByToken(p.token)
		if !ok || !p.cc.observationHandler.ForgetObservation(p.token) {
			ended <- nil
			return
		}
		ended <- o
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		_, _ = p.cc.Observe(ctx, "/owned", func(*pool.Message) {})
	}()
	t.Cleanup(func() {
		cancel()
		<-done
	})
	request, exchange := p.request(t)
	observe, err := request.Options.Observe()
	require.NoError(t, err)
	require.Zero(t, observe)
	require.NotNil(t, <-ended, "the observation did not end before its registration was sent")
	// The peer accepts the registration of the ended observation.
	p.respond(t, exchange, codes.Content, true)
	p.requireOSCOREStateExpires(t)
}

// The release of an ended observation keeps the OSCORE state of a later
// request that is not an Observe registration and reuses the token.
func TestOSCOREEndOfObservationKeepsStateOfLaterRequest(t *testing.T) {
	p := newUDPOSCOREObservePeer(t)
	key := string(p.token)
	earlier := p.observe(t)
	require.True(t, p.cc.observationHandler.ForgetObservation(p.token))

	responded := make(chan error, 1)
	go func() {
		_, err := p.cc.Get(context.Background(), "/owned")
		responded <- err
	}()
	_, exchange := p.request(t)
	later, ok := p.exchange(t)
	require.True(t, ok)
	require.False(t, later.observe)

	p.cc.CancelObservationInstance(p.token, earlier)

	current, ok := p.exchange(t)
	require.True(t, ok, "the release of the ended observation removed the OSCORE exchange of the later request")
	require.Equal(t, later.exchange, current.exchange)
	require.Equal(t, later.expires, current.expires,
		"the release of the ended observation changed the expiry of the OSCORE exchange of the later request")
	p.cc.oscoreMu.Lock()
	require.True(t, p.cc.oscoreRequiredResponses.HasToken(key))
	p.cc.oscoreMu.Unlock()
	p.respond(t, exchange, codes.Content, false)
	require.NoError(t, <-responded)
}

// A registration that a caller sends with Do has no observation of the
// observation handler, so nothing tells when it ends: each notification only
// extends the time until its OSCORE exchange expires.
func TestOSCORERegistrationSentWithDoExpires(t *testing.T) {
	p := newUDPOSCOREObservePeer(t)
	req, err := p.cc.NewGetRequest(context.Background(), "/owned")
	require.NoError(t, err)
	req.SetObserve(0)
	responded := make(chan error, 1)
	go func() {
		resp, doErr := p.cc.Do(req)
		if doErr == nil {
			p.cc.ReleaseMessage(resp)
		}
		responded <- doErr
	}()
	request, exchange := p.request(t)
	observe, err := request.Options.Observe()
	require.NoError(t, err)
	require.Zero(t, observe)
	current, ok := p.exchange(t)
	require.True(t, ok)
	require.Nil(t, current.owner, "a registration sent with Do has no owner")

	p.respond(t, exchange, codes.Content, true)
	require.NoError(t, <-responded)

	p.cc.oscoreMu.Lock()
	current = p.cc.oscoreExchanges[string(p.token)]
	current.expires = time.Now().Add(time.Minute)
	p.cc.oscoreExchanges[string(p.token)] = current
	p.cc.oscoreMu.Unlock()
	p.respond(t, exchange, codes.Content, true)
	require.Eventually(t, func() bool {
		current, ok = p.exchange(t)
		return ok && current.expires.After(time.Now().Add(ExchangeLifetime-time.Minute))
	}, time.Second, time.Millisecond, "a notification did not extend the time")
	p.requireOSCOREStateExpires(t)
}

// A notification that arrives while the write of an Observe cancellation is
// failing makes the observation active, or extends the time of a registration
// that was not sent with Observe. The registration restored after the failed
// write keeps that.
func TestOSCOREFailedCancellationWriteKeepsExpiryOfNotification(t *testing.T) {
	for _, managed := range []bool{true, false} {
		t.Run(fmt.Sprintf("managed=%t", managed), func(t *testing.T) {
			p := newUDPOSCOREObservePeer(t)
			req, err := p.cc.NewGetRequest(context.Background(), "/owned")
			require.NoError(t, err)
			defer p.cc.ReleaseMessage(req)
			req.SetObserve(0)
			if managed {
				p.observe(t)
			} else {
				require.NoError(t, p.cc.WriteMessage(req))
				_, p.registration = p.request(t)
			}
			// As if no notification arrived for some time, or none yet.
			p.cc.oscoreMu.Lock()
			current := p.cc.oscoreExchanges[string(p.token)]
			current.expires = time.Now().Add(time.Minute)
			p.cc.storeOSCOREExchangeLocked(string(p.token), current)
			p.cc.oscoreMu.Unlock()
			extended := func() bool {
				updated, exists := p.exchange(t)
				if managed {
					return exists && updated.expires.IsZero()
				}
				return exists && updated.expires.After(time.Now().Add(ExchangeLifetime-time.Minute))
			}

			errWrite := errors.New("write failed")
			session, ok := p.cc.session.(*responseRecordingSession)
			require.True(t, ok)
			session.onWrite = func(*pool.Message) error {
				// The first write of the cancellation fails at once.
				p.respond(t, p.registration, codes.Content, true)
				require.Eventually(t, extended, time.Second, time.Millisecond)
				return errWrite
			}
			req.SetObserve(1)
			req.SetMessageID(p.cc.GetMessageID())
			require.ErrorIs(t, p.cc.WriteMessage(req), errWrite)

			current, ok = p.exchange(t)
			require.True(t, ok)
			require.Nil(t, current.cancelContext, "the cancellation was not sent")
			require.True(t, extended(), "the restored registration lost the time that the notification gave it")
		})
	}
}

// A notification that answers a new registration while its write is failing does
// not extend the time of the registration before it, which has another exchange.
func TestOSCOREFailedRegistrationWriteKeepsExpiryOfEarlierRegistration(t *testing.T) {
	p := newUDPOSCOREObservePeer(t)
	req, err := p.cc.NewGetRequest(context.Background(), "/owned")
	require.NoError(t, err)
	defer p.cc.ReleaseMessage(req)
	req.SetObserve(0)
	require.NoError(t, p.cc.WriteMessage(req))
	p.request(t)
	earlier, ok := p.exchange(t)
	require.True(t, ok)

	errWrite := errors.New("write failed")
	session, ok := p.cc.session.(*responseRecordingSession)
	require.True(t, ok)
	session.onWrite = func(r *pool.Message) error {
		wire, wireErr := udpPoolMessageToOSCOREMessage(r)
		require.NoError(t, wireErr)
		_, exchange, unprotectErr := p.server.UnprotectRequest(wire)
		require.NoError(t, unprotectErr)
		published, exists := p.exchange(t)
		require.True(t, exists)
		p.respond(t, exchange, codes.Content, true)
		require.Eventually(t, func() bool {
			current, found := p.exchange(t)
			return found && current.expires.After(published.expires)
		}, time.Second, time.Millisecond)
		return errWrite
	}
	req.SetMessageID(p.cc.GetMessageID())
	require.ErrorIs(t, p.cc.WriteMessage(req), errWrite)

	restored, ok := p.exchange(t)
	require.True(t, ok)
	require.Equal(t, earlier.exchange, restored.exchange)
	require.Equal(t, earlier.expires, restored.expires)
}

// A notification does not extend the time until the OSCORE exchange of an ended
// observation expires.
func TestOSCORENotificationOfEndedObservationDoesNotExtendExpiry(t *testing.T) {
	p := newUDPOSCOREObservePeer(t)
	o := p.observe(t)
	require.True(t, p.cc.observationHandler.ForgetObservation(p.token))
	p.cc.CancelObservationInstance(p.token, o)
	ended, ok := p.exchange(t)
	require.True(t, ok)
	require.False(t, ended.expires.IsZero())
	require.NoError(t, p.cc.updateOSCOREExchangeResponse(string(p.token), ended, false, true, nil))
	current, ok := p.exchange(t)
	require.True(t, ok)
	require.Equal(t, ended.expires, current.expires)
}

// The OSCORE exchange of a later Q-Block1 payload of a registration, which has a
// token of its own, expires also if a response with Observe answers it.
func TestOSCORELaterQBlock1PayloadOfRegistrationExpires(t *testing.T) {
	p := newUDPOSCOREObservePeer(t, func(cfg *Config) {
		cfg.BlockwiseEnable = true
		cfg.QBlockwiseMode = blockwise.QBlockwiseOnly
		cfg.GetToken = message.GetToken
	})
	p.cc.blockWise = blockwise.New(p.cc, time.Minute, func(error) {}, p.cc.GetObservationRequest)
	req, err := p.cc.NewFetchRequest(context.Background(), "/owned", message.AppOctets, bytes.NewReader(make([]byte, 1500)))
	require.NoError(t, err)
	t.Cleanup(func() { p.cc.ReleaseMessage(req) })
	req.SetType(message.Confirmable)
	req.SetObserve(0)
	registered := make(chan error, 1)
	go func() {
		_, observeErr := p.cc.DoObserve(req, func(*pool.Message) {})
		registered <- observeErr
	}()
	p.request(t)
	payload, exchange := p.request(t)
	p.token = payload.Token
	p.respond(t, exchange, codes.NotFound, true)
	require.Error(t, <-registered)
	p.requireOSCOREStateExpires(t)
}

// A caller may send the message of an observation that has ended again with
// Do. That registration is not one of the observation handler: a notification
// that answers it does not keep its OSCORE exchange from expiring, as for one that
// never registered an observation.
func TestOSCORERegistrationSentWithDoAfterObserveExpires(t *testing.T) {
	p := newUDPOSCOREObservePeer(t)
	req, err := p.cc.NewGetRequest(context.Background(), "/owned")
	require.NoError(t, err)
	t.Cleanup(func() { p.cc.ReleaseMessage(req) })
	req.SetObserve(0)
	registered := make(chan error, 1)
	go func() {
		_, observeErr := p.cc.DoObserve(req, func(*pool.Message) {})
		registered <- observeErr
	}()
	_, exchange := p.request(t)
	p.respond(t, exchange, codes.Content, true)
	require.NoError(t, <-registered)
	require.True(t, p.cc.observationHandler.ForgetObservation(p.token))

	responded := make(chan error, 1)
	go func() {
		resp, doErr := p.cc.Do(req)
		if doErr == nil {
			p.cc.ReleaseMessage(resp)
		}
		responded <- doErr
	}()
	request, exchange := p.request(t)
	observe, err := request.Options.Observe()
	require.NoError(t, err)
	require.Zero(t, observe)
	p.respond(t, exchange, codes.Content, true)
	require.NoError(t, <-responded)
	_, ok := p.exchange(t)
	require.True(t, ok)
	p.requireOSCOREStateExpires(t)
}

// A FETCH registration whose body is sent in Block1 blocks is sent as
// messages of their own. An observation can end, and its release run and find
// nothing, before the first of them looks its owner up: the OSCORE exchange
// that block publishes must still expire, also when the peer answers it with
// a notification.
func TestOSCOREObservationEndedBeforeOwnerLookupExpiresBlockwiseFetchRegistration(t *testing.T) {
	p := newUDPOSCOREObservePeer(t, func(cfg *Config) {
		cfg.BlockwiseEnable = true
		cfg.BlockwiseSZX = blockwise.SZX16
	})
	p.cc.blockWise = blockwise.New(p.cc, time.Minute, func(error) {}, p.cc.GetObservationRequest)
	var once sync.Once
	ended := make(chan bool, 1)
	p.cc.beforeOSCORERegistrationOwnerLookup = func() {
		once.Do(func() { ended <- p.cc.observationHandler.ForgetObservation(p.token) })
	}
	ctx, cancel := context.WithCancel(context.Background())
	req, err := p.cc.NewFetchRequest(ctx, "/owned", message.AppJSON, bytes.NewReader(bytes.Repeat([]byte("x"), 64)))
	require.NoError(t, err)
	req.SetObserve(0)
	done := make(chan struct{})
	go func() {
		defer close(done)
		_, _ = p.cc.DoObserve(req, func(*pool.Message) {})
	}()
	t.Cleanup(func() {
		cancel()
		<-done
		p.cc.ReleaseMessage(req)
	})
	request, exchange := p.request(t)
	observe, err := request.Options.Observe()
	require.NoError(t, err)
	require.Zero(t, observe)
	require.True(t, request.Options.HasOption(message.Block1), "the registration was not sent in blocks")
	require.True(t, <-ended, "the observation did not end before its registration was sent")
	p.respond(t, exchange, codes.Content, true)
	p.requireOSCOREStateExpires(t)
}

// Two registrations with a token can be sent at once, of which the observation
// handler takes one. The other one, which gives up, must not remove the mark
// of the one taken: its observation can end, and its release run and find
// nothing, before it looks its owner up, and the OSCORE exchange it then
// publishes must still expire, also when the peer answers it with a
// notification.
func TestOSCOREObservationEndedBeforeOwnerLookupAfterOtherRegistrationGaveUp(t *testing.T) {
	p := newUDPOSCOREObservePeer(t)
	looking := make(chan struct{})
	gaveUp := make(chan struct{})
	ended := make(chan bool, 1)
	p.cc.beforeOSCORERegistrationOwnerLookup = func() {
		close(looking)
		<-gaveUp
		ended <- p.cc.observationHandler.ForgetObservation(p.token)
	}
	ctx, cancel := context.WithCancel(context.Background())
	newRequest := func() *pool.Message {
		req, err := p.cc.NewGetRequest(ctx, "/owned")
		require.NoError(t, err)
		req.SetObserve(0)
		t.Cleanup(func() { p.cc.ReleaseMessage(req) })
		return req
	}
	first, second := newRequest(), newRequest()
	done := make(chan struct{})
	var giveUp sync.Once
	letSecondGoOn := func() { giveUp.Do(func() { close(gaveUp) }) }
	t.Cleanup(func() {
		cancel()
		letSecondGoOn()
		select {
		case <-done:
		case <-time.After(time.Second):
			t.Error("the second registration did not return")
		}
	})
	// The first registration is marked, and gives up once the second one is
	// about to look its owner up.
	_, err := p.cc.observeManaged(first, func() (netClient.Observation, error) {
		go func() {
			defer close(done)
			_, _ = p.cc.DoObserve(second, func(*pool.Message) {})
		}()
		select {
		case <-looking:
		case <-done:
			require.FailNow(t, "the second registration returned before it looked its owner up")
		case <-time.After(time.Second):
			require.FailNow(t, "the second registration did not look its owner up")
		}
		return nil, errors.New("the token is taken")
	})
	require.Error(t, err)
	letSecondGoOn()

	request, exchange := p.request(t)
	observe, err := request.Options.Observe()
	require.NoError(t, err)
	require.Zero(t, observe)
	require.True(t, <-ended, "the observation did not end before its registration was sent")
	p.respond(t, exchange, codes.Content, true)
	p.requireOSCOREStateExpires(t)
}
