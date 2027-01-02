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

	"github.com/plgd-dev/go-coap/v3/internal/observationinstance"
	"github.com/plgd-dev/go-coap/v3/message"
	"github.com/plgd-dev/go-coap/v3/message/codes"
	"github.com/plgd-dev/go-coap/v3/message/pool"
	coapNet "github.com/plgd-dev/go-coap/v3/net"
	"github.com/plgd-dev/go-coap/v3/net/blockwise"
	netClient "github.com/plgd-dev/go-coap/v3/net/client"
	"github.com/plgd-dev/go-coap/v3/net/oscore"
	"github.com/plgd-dev/go-coap/v3/net/responsewriter"
	"github.com/plgd-dev/go-coap/v3/options/config"
	"github.com/plgd-dev/go-coap/v3/tcp/coder"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// tcpFrameConn hands each written frame to frames. While failWrite is set, a
// write calls it instead and fails with its error.
type tcpFrameConn struct {
	*tcpClientWriteRecorder
	frames    chan []byte
	failWrite atomic.Pointer[func() error]
}

func (c *tcpFrameConn) Write(p []byte) (int, error) {
	if fail := c.failWrite.Load(); fail != nil {
		return 0, (*fail)()
	}
	c.frames <- append([]byte(nil), p...)
	return len(p), nil
}

// tcpOSCOREObservePeer is an OSCORE server that answers the requests of cc
// with token.
type tcpOSCOREObservePeer struct {
	cc       *Conn
	conn     *tcpFrameConn
	server   *oscore.Context
	frames   chan []byte
	token    message.Token
	sequence uint32
	// registration is the exchange of the last registration, as the peer
	// knows it.
	registration oscore.Exchange
}

func newTCPOSCOREObservePeer(t *testing.T, configure ...func(*Config)) *tcpOSCOREObservePeer {
	t.Helper()
	const masterSecret = "TCP OSCORE observation owner"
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
	p := &tcpOSCOREObservePeer{
		server: serverContext,
		frames: make(chan []byte, 16),
		token:  message.Token("owned"),
	}
	cfg := DefaultConfig
	cfg.OSCORE = processor
	cfg.DisableTCPSignalMessageCSM = true
	cfg.GetToken = func() (message.Token, error) { return p.token, nil }
	for _, c := range configure {
		c(&cfg)
	}
	p.conn = &tcpFrameConn{
		tcpClientWriteRecorder: &tcpClientWriteRecorder{},
		frames:                 p.frames,
	}
	p.cc = NewConnWithOpts(coapNet.NewConn(p.conn), &cfg)
	t.Cleanup(func() { _ = p.cc.Close() })
	return p
}

// request returns the next request that cc sent, unprotected, and its
// exchange.
func (p *tcpOSCOREObservePeer) request(t *testing.T) (message.Message, oscore.Exchange) {
	t.Helper()
	for {
		select {
		case frame := <-p.frames:
			wire := message.Message{Options: make(message.Options, 0, 16)}
			_, err := coder.DefaultCoder.Decode(frame, &wire)
			require.NoError(t, err)
			if wire.Code >= codes.CSM {
				continue
			}
			request, exchange, err := p.server.UnprotectRequest(wire)
			require.NoError(t, err)
			return request, exchange
		case <-time.After(time.Second):
			require.FailNow(t, "no request was sent")
		}
	}
}

// respond passes cc a protected response to exchange, with an Observe option
// when observe is set.
func (p *tcpOSCOREObservePeer) respond(t *testing.T, exchange oscore.Exchange, code codes.Code, observe bool) {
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
	msg := p.cc.AcquireMessage(context.Background())
	msg.SetMessage(response)
	p.cc.ProcessReceivedMessage(msg)
}

// observe registers an observation with the token of p, which the peer
// accepts.
func (p *tcpOSCOREObservePeer) observe(t *testing.T) netClient.Observation {
	t.Helper()
	return p.observeWith(t, func(*pool.Message) {})
}

func (p *tcpOSCOREObservePeer) observeWith(t *testing.T, handler func(*pool.Message)) netClient.Observation {
	t.Helper()
	type result struct {
		obs netClient.Observation
		err error
	}
	registered := make(chan result, 1)
	go func() {
		obs, err := p.cc.Observe(context.Background(), "/owned", handler)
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

func (p *tcpOSCOREObservePeer) exchange(t *testing.T) (tcpOSCOREExchange, bool) {
	t.Helper()
	p.cc.oscoreMu.Lock()
	defer p.cc.oscoreMu.Unlock()
	exchange, ok := p.cc.oscoreExchanges[string(p.token)]
	return exchange, ok
}

func (p *tcpOSCOREObservePeer) requireNoOSCOREState(t *testing.T) {
	t.Helper()
	key := string(p.token)
	p.cc.oscoreMu.Lock()
	defer p.cc.oscoreMu.Unlock()
	// The release keeps the exchange only until it expires, for an Observe
	// cancellation that may follow (see releaseOSCOREObservationLocked).
	if exchange, ok := p.cc.oscoreExchanges[key]; ok {
		require.True(t, exchange.released, "the exchange of the ended observation must be released")
		require.False(t, exchange.expires.IsZero(), "the released exchange must expire")
	}
	require.NotContains(t, p.cc.oscoreRequiredResponses, key)
	require.NotContains(t, p.cc.oscoreRegistrationOwners, key)
}

// An observation that ended frees its token, and a later observation may
// register with it before the connection releases what the ended one kept.
// That release must keep the OSCORE exchange and the requirement of protected
// responses of the later observation, and the OSCORE binding of an
// observation that the peer registered with the token.
func TestTCPOSCOREEndOfObservationKeepsStateThatReusesToken(t *testing.T) {
	p := newTCPOSCOREObservePeer(t)
	key := string(p.token)
	earlier := p.observe(t)
	require.True(t, p.cc.observationHandler.ForgetObservation(p.token))
	later := p.observe(t)

	laterExchange, ok := p.exchange(t)
	require.True(t, ok)
	require.Same(t, later, laterExchange.owner, "the exchange of the later observation must be owned by it")
	p.cc.oscoreMu.Lock()
	require.Contains(t, p.cc.oscoreRequiredResponses[key], laterExchange.exchange)
	// The peer registered an observation of its own with the token.
	p.cc.oscoreObservations[key] = tcpOSCORERequestContext{context: p.server}
	p.cc.oscoreMu.Unlock()

	// The release of the ended observation, delayed after the later
	// registration.
	p.cc.CancelObservationInstance(p.token, earlier)

	current, ok := p.exchange(t)
	require.True(t, ok, "the release of the ended observation removed the OSCORE exchange of the later one")
	require.Equal(t, laterExchange.exchange, current.exchange)
	require.Equal(t, laterExchange.expires, current.expires,
		"the release of the ended observation changed the expiry of the OSCORE exchange of the later one")
	p.cc.oscoreMu.Lock()
	require.Contains(t, p.cc.oscoreRequiredResponses[key], laterExchange.exchange,
		"the release of the ended observation removed the requirement of protected responses of the later one")
	require.Contains(t, p.cc.oscoreObservations, key,
		"the release of the ended observation removed the OSCORE binding of the observation of the peer")
	p.cc.oscoreMu.Unlock()

	// The end of the later observation releases its own state, but not the
	// binding of the peer.
	require.True(t, p.cc.observationHandler.ForgetObservation(p.token))
	p.requireNoOSCOREState(t)
	p.cc.oscoreMu.Lock()
	require.Contains(t, p.cc.oscoreObservations, key)
	p.cc.oscoreMu.Unlock()
}

// The end of an observation still releases the OSCORE state of its own
// registration, however it ends.
func TestTCPOSCOREEndOfObservationReleasesItsOwnState(t *testing.T) {
	for _, tc := range []struct {
		name string
		end  func(t *testing.T, p *tcpOSCOREObservePeer, obs netClient.Observation)
	}{
		{
			name: "forget",
			end: func(t *testing.T, p *tcpOSCOREObservePeer, _ netClient.Observation) {
				require.True(t, p.cc.observationHandler.ForgetObservation(p.token))
			},
		},
		{
			name: "cancel",
			end: func(t *testing.T, p *tcpOSCOREObservePeer, obs netClient.Observation) {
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
			end: func(t *testing.T, p *tcpOSCOREObservePeer, obs netClient.Observation) {
				p.respond(t, p.registration, codes.NotFound, false)
				require.Eventually(t, obs.Canceled, time.Second, time.Millisecond)
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := newTCPOSCOREObservePeer(t)
			obs := p.observe(t)
			exchange, ok := p.exchange(t)
			require.True(t, ok)
			require.Same(t, obs, exchange.owner, "the exchange of the observation must be owned by it")
			tc.end(t, p, obs)
			p.requireNoOSCOREState(t)
		})
	}
}

// The owner of a registration is looked up before its OSCORE exchange is
// published, and the observation can end, and its release run, in between.
// What the registration then publishes for the ended observation must still
// be released.
func TestTCPOSCOREObservationEndedBeforeRegistrationPublishedReleasesState(t *testing.T) {
	p := newTCPOSCOREObservePeer(t)
	ended := make(chan any, 1)
	p.cc.afterOSCORERegistrationOwnerLookup = func() {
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
	request, _ := p.request(t)
	observe, err := request.Options.Observe()
	require.NoError(t, err)
	require.Zero(t, observe)
	require.NotNil(t, <-ended, "the observation did not end while its registration was sent")
	p.requireNoOSCOREState(t)
}

// An observation can end, and its release run and find nothing, before its
// registration looks its owner up. What the registration then publishes must
// be released without a further release of the observation, also when the
// peer accepts the registration.
func TestTCPOSCOREObservationEndedBeforeOwnerLookupReleasesState(t *testing.T) {
	p := newTCPOSCOREObservePeer(t)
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
	p.requireNoOSCOREState(t)
}

// The release of an ended observation keeps the OSCORE state of a later
// request that is not an Observe registration and reuses the token.
func TestTCPOSCOREEndOfObservationKeepsStateOfLaterRequest(t *testing.T) {
	p := newTCPOSCOREObservePeer(t)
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
	p.cc.oscoreMu.Lock()
	require.Contains(t, p.cc.oscoreRequiredResponses[string(p.token)], later.exchange,
		"the release of the ended observation removed the requirement of a protected response to the later request")
	p.cc.oscoreMu.Unlock()
	p.respond(t, exchange, codes.Content, false)
	require.NoError(t, <-responded)
}

// A caller may send the message of an observation that has ended again with
// Do. That registration is not one of the observation handler: it keeps its
// OSCORE exchange and its requirement of a protected response, as one that
// never registered an observation.
func TestTCPOSCORERegistrationSentWithDoAfterObserveKeepsState(t *testing.T) {
	p := newTCPOSCOREObservePeer(t)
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
	current, ok := p.exchange(t)
	require.True(t, ok, "the OSCORE exchange of the registration sent with Do was released")
	require.Nil(t, current.owner, "a registration sent with Do has no owner")
	p.cc.oscoreMu.Lock()
	require.Contains(t, p.cc.oscoreRequiredResponses[string(p.token)], current.exchange,
		"the requirement of a protected response to the registration sent with Do was released")
	p.cc.oscoreMu.Unlock()
	p.respond(t, exchange, codes.Content, true)
	select {
	case err = <-responded:
		require.NoError(t, err)
	case <-time.After(time.Second):
		require.FailNow(t, "the registration sent with Do was not answered")
	}
}

// A FETCH registration whose body is sent in Block1 blocks is sent as
// messages of their own. An observation can end, and its release run and find
// nothing, before the first of them looks its owner up: what that block
// publishes must still be released.
func TestTCPOSCOREObservationEndedBeforeOwnerLookupReleasesBlockwiseFetchRegistration(t *testing.T) {
	p := newTCPOSCOREObservePeer(t, func(cfg *Config) {
		cfg.BlockwiseEnable = true
		cfg.BlockwiseSZX = blockwise.SZX16
	})
	// The peer supports block-wise transfers (RFC 8323 section 5.3.1).
	p.cc.peerBlockWiseTranferEnabled.Store(true)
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
	request, _ := p.request(t)
	observe, err := request.Options.Observe()
	require.NoError(t, err)
	require.Zero(t, observe)
	require.True(t, request.Options.HasOption(message.Block1), "the registration was not sent in blocks")
	require.True(t, <-ended, "the observation did not end before its registration was sent")
	p.requireNoOSCOREState(t)
}

// Two registrations with a token can be sent at once, of which the observation
// handler takes one. The other one, which gives up, must not remove the mark
// of the one taken: its observation can end, and its release run and find
// nothing, before it looks its owner up, and what it then publishes must
// still be released.
func TestTCPOSCOREObservationEndedBeforeOwnerLookupAfterOtherRegistrationGaveUp(t *testing.T) {
	p := newTCPOSCOREObservePeer(t)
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

	request, _ := p.request(t)
	observe, err := request.Options.Observe()
	require.NoError(t, err)
	require.Zero(t, observe)
	require.True(t, <-ended, "the observation did not end before its registration was sent")
	p.requireNoOSCOREState(t)
}

// Observation.Cancel attaches its cancellation to the released registration.
// The cancellation must not expire while Cancel waits for its response, even
// past the OSCORE exchange timeout, and only start to expire once Cancel
// ends.
func TestTCPOSCOREObservationCancelKeepsCancellationWhileWaiting(t *testing.T) {
	const exchangeTimeout = 200 * time.Millisecond
	var clockMu sync.Mutex
	clock := time.Now()
	now := func() time.Time {
		clockMu.Lock()
		defer clockMu.Unlock()
		return clock
	}
	advance := func(d time.Duration) time.Time {
		clockMu.Lock()
		defer clockMu.Unlock()
		clock = clock.Add(d)
		return clock
	}
	p := newTCPOSCOREObservePeer(t, func(cfg *Config) { cfg.OSCOREExchangeTimeout = exchangeTimeout })
	p.cc.oscoreNow = now
	key := string(p.token)
	obs := p.observe(t)

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	canceled := make(chan error, 1)
	go func() { canceled <- obs.Cancel(ctx) }()
	request, cancelExchange := p.request(t)
	observe, err := request.Options.Observe()
	require.NoError(t, err)
	require.Equal(t, uint32(1), observe)

	// Cancel waits past the exchange timeout, and the expiration check runs.
	p.cc.CheckExpirations(advance(3 * exchangeTimeout))
	exchange, ok := p.exchange(t)
	require.True(t, ok, "the registration must be kept while Cancel waits")
	require.True(t, exchange.pendingCancellation(now()),
		"the cancellation must not expire while Cancel waits for its response")

	p.respond(t, cancelExchange, codes.Content, false)
	select {
	case err := <-canceled:
		require.NoError(t, err, "the protected response to the cancellation must complete Cancel")
	case <-ctx.Done():
		require.FailNow(t, "the protected response to the cancellation was refused")
	}
	p.cc.CheckExpirations(advance(3 * exchangeTimeout))
	p.cc.oscoreMu.Lock()
	defer p.cc.oscoreMu.Unlock()
	require.NotContains(t, p.cc.oscoreExchanges, key)
}

// When Cancel ends without a response, the expiry of its cancellation starts,
// so the entry does not stay forever.
func TestTCPOSCOREObservationCancelStartsCancellationExpiryWhenItEnds(t *testing.T) {
	const exchangeTimeout = 200 * time.Millisecond
	var clockMu sync.Mutex
	clock := time.Now()
	advance := func(d time.Duration) time.Time {
		clockMu.Lock()
		defer clockMu.Unlock()
		clock = clock.Add(d)
		return clock
	}
	p := newTCPOSCOREObservePeer(t, func(cfg *Config) { cfg.OSCOREExchangeTimeout = exchangeTimeout })
	p.cc.oscoreNow = func() time.Time {
		clockMu.Lock()
		defer clockMu.Unlock()
		return clock
	}
	key := string(p.token)
	obs := p.observe(t)

	ctx, cancel := context.WithCancel(context.Background())
	canceled := make(chan error, 1)
	go func() { canceled <- obs.Cancel(ctx) }()
	p.request(t)
	cancel()
	require.Error(t, <-canceled)
	exchange, ok := p.exchange(t)
	require.True(t, ok)
	require.False(t, exchange.cancelExpires.IsZero(), "the cancellation must start to expire once Cancel ends")

	p.cc.CheckExpirations(advance(3 * exchangeTimeout))
	p.cc.oscoreMu.Lock()
	defer p.cc.oscoreMu.Unlock()
	require.NotContains(t, p.cc.oscoreExchanges, key)
}

// lateResponse returns a protected 2.05 response to exchange of the peer,
// as respond does, with payload and options. It reports errors instead of
// failing, so that it may run in another goroutine.
func (p *tcpOSCOREObservePeer) lateResponse(
	exchange oscore.Exchange, payload string, options message.Options,
) (*pool.Message, error) {
	response, err := p.server.ProtectResponseWithPartialIV(message.Message{
		Code: codes.Content, Token: p.token, Options: options, Payload: []byte(payload),
	}, exchange)
	if err != nil {
		return nil, err
	}
	msg := p.cc.AcquireMessage(context.Background())
	msg.SetMessage(response)
	// A message received over TCP has no type.
	msg.SetType(message.Unset)
	return msg, nil
}

// notificationOptions returns the options of the next notification.
func (p *tcpOSCOREObservePeer) notificationOptions(t *testing.T) message.Options {
	t.Helper()
	p.sequence++
	options, _, err := message.Options{}.SetObserve(make([]byte, 4), p.sequence)
	require.NoError(t, err)
	return options
}

// cancelTimedOut lets obs.Cancel send its cancellation and return before any
// response arrives, and returns the exchange of the cancellation.
func (p *tcpOSCOREObservePeer) cancelTimedOut(t *testing.T, obs netClient.Observation) oscore.Exchange {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	canceled := make(chan error, 1)
	go func() { canceled <- obs.Cancel(ctx) }()
	_, cancelExchange := p.request(t)
	cancel()
	require.Error(t, <-canceled)
	_, ok := p.exchange(t)
	require.True(t, ok, "the registration must stay verifiable after Cancel returned")
	return cancelExchange
}

// doInWindow sends a registration with Do on the token of p, and runs inWindow
// once the Do has registered its response handler and before it publishes
// its exchange, as a later Do that reuses the token does. It answers the
// registration with the payload "own", and returns the response of the Do.
func (p *tcpOSCOREObservePeer) doInWindow(t *testing.T, inWindow func() error) *pool.Message {
	t.Helper()
	var once sync.Once
	windowErr := make(chan error, 1)
	p.cc.beforeOSCORERegistrationOwnerLookup = func() {
		once.Do(func() { windowErr <- inWindow() })
	}
	t.Cleanup(func() { p.cc.beforeOSCORERegistrationOwnerLookup = nil })
	type result struct {
		resp *pool.Message
		err  error
	}
	done := make(chan result, 1)
	go func() {
		req, err := p.cc.NewGetRequest(context.Background(), "/later")
		if err != nil {
			done <- result{err: err}
			return
		}
		defer p.cc.ReleaseMessage(req)
		req.SetObserve(0)
		resp, err := p.cc.Do(req)
		done <- result{resp: resp, err: err}
	}()
	request, exchange := p.request(t)
	require.NoError(t, <-windowErr)
	observe, err := request.Options.Observe()
	require.NoError(t, err, "the later Do must send its own request first")
	require.Zero(t, observe)
	require.False(t, request.Options.HasOption(message.Block2), "a late response must not start a block-wise transfer")
	msg, err := p.lateResponse(exchange, "own", p.notificationOptions(t))
	require.NoError(t, err)
	p.cc.ProcessReceivedMessage(msg)
	select {
	case r := <-done:
		require.NoError(t, r.err)
		t.Cleanup(func() { p.cc.ReleaseMessage(r.resp) })
		return r.resp
	case <-time.After(time.Second):
		require.FailNow(t, "the later Do got no response")
		return nil
	}
}

func requireOwnResponse(t *testing.T, resp *pool.Message) {
	t.Helper()
	body, err := resp.ReadBody()
	require.NoError(t, err)
	require.Equal(t, "own", string(body), "a late response answered the later Do")
}

// Once Cancel has returned, its token is free, although the registration
// and the cancellation stay verifiable until they expire. A late response to
// either, verified with its own exchange, is not the response to a later Do
// with the token whose handler is registered but whose exchange is not yet
// published, and that Do still gets its own response.
func TestTCPOSCORELateResponseAfterCancelDoesNotAnswerLaterDo(t *testing.T) {
	for _, tc := range []struct {
		name     string
		response func(p *tcpOSCOREObservePeer, cancelExchange oscore.Exchange) (*pool.Message, error)
	}{
		{"notification", func(p *tcpOSCOREObservePeer, _ oscore.Exchange) (*pool.Message, error) {
			return p.lateResponse(p.registration, "late", p.notificationOptions(t))
		}},
		{"registration final response", func(p *tcpOSCOREObservePeer, _ oscore.Exchange) (*pool.Message, error) {
			return p.lateResponse(p.registration, "late", nil)
		}},
		{"cancellation response", func(p *tcpOSCOREObservePeer, cancelExchange oscore.Exchange) (*pool.Message, error) {
			return p.lateResponse(cancelExchange, "late", nil)
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := newTCPOSCOREObservePeer(t)
			cancelExchange := p.cancelTimedOut(t, p.observe(t))
			resp := p.doInWindow(t, func() error {
				msg, err := tc.response(p, cancelExchange)
				if err == nil {
					p.cc.ProcessReceivedMessage(msg)
				}
				return err
			})
			requireOwnResponse(t, resp)
		})
	}
}

// A late response to the cancellation in Block2 blocks is dropped before
// block-wise transfer pairs it with the request of a later Do with the
// token: it fetches no other block, and the later Do gets its own response.
func TestTCPOSCORELateBlockwiseResponseAfterCancelDoesNotAnswerLaterDo(t *testing.T) {
	for _, tc := range []struct {
		name string
		more bool
	}{
		{"single block", false},
		{"first of several blocks", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := newTCPOSCOREObservePeer(t, func(cfg *Config) {
				cfg.BlockwiseEnable = true
				cfg.BlockwiseSZX = blockwise.SZX16
			})
			p.cc.peerBlockWiseTranferEnabled.Store(true)
			p.cc.blockWise = blockwise.New(p.cc, time.Minute, func(error) {}, p.cc.GetObservationRequest)
			cancelExchange := p.cancelTimedOut(t, p.observe(t))
			block, err := blockwise.EncodeBlockOption(blockwise.SZX16, 0, tc.more)
			require.NoError(t, err)
			options, _, err := message.Options{}.SetUint32(make([]byte, 4), message.Block2, block)
			require.NoError(t, err)
			resp := p.doInWindow(t, func() error {
				msg, err := p.lateResponse(cancelExchange, "late-late-late-l", options)
				if err == nil {
					p.cc.ProcessReceivedMessage(msg)
				}
				return err
			})
			requireOwnResponse(t, resp)
		})
	}
}

// A notification verified while its observation is active, but dispatched
// once Cancel has returned, e.g. by a processor set by
// WithProcessReceivedMessageFunc, is not the response to a later Do with the
// token either.
func TestTCPOSCORENotificationVerifiedBeforeCancelDoesNotAnswerLaterDo(t *testing.T) {
	var hold atomic.Bool
	held := make(chan *pool.Message, 1)
	p := newTCPOSCOREObservePeer(t, func(cfg *Config) {
		cfg.ProcessReceivedMessage = func(req *pool.Message, cc *Conn, handler config.HandlerFunc[*Conn]) {
			if hold.CompareAndSwap(true, false) {
				held <- req
				return
			}
			cc.ProcessReceivedMessageWithHandler(req, handler)
		}
	})
	obs := p.observe(t)
	hold.Store(true)
	p.respond(t, p.registration, codes.Content, true)
	notification := <-held
	p.cancelTimedOut(t, obs)
	resp := p.doInWindow(t, func() error {
		p.cc.ProcessReceivedMessageWithHandler(notification, p.cc.handle)
		return nil
	})
	requireOwnResponse(t, resp)
}

// A response to the cancellation verified while Cancel waits, but dispatched
// once Cancel has returned, is not the response to a later Do with the token:
// Cancel stops waiting before it removes its handler.
func TestTCPOSCORECancellationResponseVerifiedBeforeCancelReturnedDoesNotAnswerLaterDo(t *testing.T) {
	var hold atomic.Bool
	held := make(chan *pool.Message, 1)
	p := newTCPOSCOREObservePeer(t, func(cfg *Config) {
		cfg.ProcessReceivedMessage = func(req *pool.Message, cc *Conn, handler config.HandlerFunc[*Conn]) {
			if hold.CompareAndSwap(true, false) {
				held <- req
				return
			}
			cc.ProcessReceivedMessageWithHandler(req, handler)
		}
	})
	obs := p.observe(t)
	ctx, cancel := context.WithCancel(context.Background())
	canceled := make(chan error, 1)
	go func() { canceled <- obs.Cancel(ctx) }()
	_, cancelExchange := p.request(t)
	hold.Store(true)
	p.respond(t, cancelExchange, codes.Content, false)
	response := <-held
	cancel()
	require.Error(t, <-canceled)
	resp := p.doInWindow(t, func() error {
		p.cc.ProcessReceivedMessageWithHandler(response, p.cc.handle)
		return nil
	})
	requireOwnResponse(t, resp)
}

// newTCPOSCOREHoldingPeer returns a peer whose received messages are
// verified and then held, instead of dispatched, while hold is set: each is
// sent to held.
func newTCPOSCOREHoldingPeer(t *testing.T) (*tcpOSCOREObservePeer, *atomic.Bool, chan *pool.Message) {
	t.Helper()
	var hold atomic.Bool
	held := make(chan *pool.Message, 4)
	p := newTCPOSCOREObservePeer(t, func(cfg *Config) {
		cfg.ProcessReceivedMessage = func(req *pool.Message, cc *Conn, handler config.HandlerFunc[*Conn]) {
			if hold.Load() {
				held <- req
				return
			}
			cc.ProcessReceivedMessageWithHandler(req, handler)
		}
	})
	return p, &hold, held
}

// holdResponse verifies a response to exchange and holds it.
func holdResponse(t *testing.T, p *tcpOSCOREObservePeer, hold *atomic.Bool, held chan *pool.Message, exchange oscore.Exchange, observe bool) *pool.Message {
	t.Helper()
	hold.Store(true)
	defer hold.Store(false)
	p.respond(t, exchange, codes.Content, observe)
	return <-held
}

// cancelWithoutResponse lets obs.Cancel send its cancellation and return
// before any response arrives.
func cancelWithoutResponse(t *testing.T, p *tcpOSCOREObservePeer, obs netClient.Observation) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	canceled := make(chan error, 1)
	go func() { canceled <- obs.Cancel(ctx) }()
	p.request(t)
	cancel()
	require.Error(t, <-canceled)
}

// A final response to a registration, verified while its observation is
// active, removes the exchange, so the end of the observation finds nothing
// to release. Dispatched once the observation has ended, it is still not the
// response to a later Do that reuses the token.
func TestTCPOSCOREHeldFinalResponseDoesNotAnswerLaterDo(t *testing.T) {
	p, hold, held := newTCPOSCOREHoldingPeer(t)
	obs := p.observe(t)
	final := holdResponse(t, p, hold, held, p.registration, false)
	cancelWithoutResponse(t, p, obs)
	resp := p.doInWindow(t, func() error {
		p.cc.ProcessReceivedMessageWithHandler(final, p.cc.handle)
		return nil
	})
	requireOwnResponse(t, resp)
}

// Nor does such a final response end a later observation that reuses the
// token.
func TestTCPOSCOREHeldFinalResponseDoesNotEndLaterObservation(t *testing.T) {
	p, hold, held := newTCPOSCOREHoldingPeer(t)
	obs := p.observe(t)
	final := holdResponse(t, p, hold, held, p.registration, false)
	cancelWithoutResponse(t, p, obs)
	var once sync.Once
	p.cc.beforeOSCORERegistrationOwnerLookup = func() {
		once.Do(func() { p.cc.ProcessReceivedMessageWithHandler(final, p.cc.handle) })
	}
	t.Cleanup(func() { p.cc.beforeOSCORERegistrationOwnerLookup = nil })
	later := p.observe(t)
	require.False(t, later.Canceled(), "the final response of the earlier registration ended the later observation")
}

// A notification verified before the final response to its registration,
// and dispatched once that response has ended the observation, is not the
// response to a later Do that reuses the token.
func TestTCPOSCOREHeldNotificationAfterFinalResponseDoesNotAnswerLaterDo(t *testing.T) {
	p, hold, held := newTCPOSCOREHoldingPeer(t)
	obs := p.observe(t)
	notification := holdResponse(t, p, hold, held, p.registration, true)
	p.respond(t, p.registration, codes.Content, false)
	require.Eventually(t, obs.Canceled, time.Second, 10*time.Millisecond,
		"the final response must end the observation")
	resp := p.doInWindow(t, func() error {
		p.cc.ProcessReceivedMessageWithHandler(notification, p.cc.handle)
		return nil
	})
	requireOwnResponse(t, resp)
}

// The release of an earlier observation with the token may run late, once a
// registration sent with Do, which has no owner, took the token: that Do
// still gets its response.
func TestTCPOSCORELateObservationReleaseKeepsResponseOfRegistrationSentWithDo(t *testing.T) {
	p := newTCPOSCOREObservePeer(t)
	type result struct {
		resp *pool.Message
		err  error
	}
	done := make(chan result, 1)
	go func() {
		req, err := p.cc.NewGetRequest(context.Background(), "/later")
		if err != nil {
			done <- result{err: err}
			return
		}
		defer p.cc.ReleaseMessage(req)
		req.SetObserve(0)
		resp, err := p.cc.Do(req)
		done <- result{resp: resp, err: err}
	}()
	_, exchange := p.request(t)
	earlier := &struct{ _ byte }{}
	p.cc.CancelObservationInstance(p.token, earlier)
	p.respond(t, exchange, codes.Content, true)
	select {
	case r := <-done:
		require.NoError(t, r.err)
		p.cc.ReleaseMessage(r.resp)
	case <-time.After(time.Second):
		require.FailNow(t, "the Do lost its response to the late release of an earlier observation")
	}
}

// A registration sent with Do has no owner. Once CancelObservation releases
// it, a late notification to it is not the response to a later Do that
// reuses the token.
func TestTCPOSCOREReleasedOwnerlessRegistrationDoesNotAnswerLaterDo(t *testing.T) {
	p := newTCPOSCOREObservePeer(t)
	done := make(chan error, 1)
	go func() {
		req, err := p.cc.NewGetRequest(context.Background(), "/owned")
		if err != nil {
			done <- err
			return
		}
		defer p.cc.ReleaseMessage(req)
		req.SetObserve(0)
		resp, err := p.cc.Do(req)
		if err == nil {
			p.cc.ReleaseMessage(resp)
		}
		done <- err
	}()
	_, registration := p.request(t)
	p.registration = registration
	p.respond(t, registration, codes.Content, true)
	require.NoError(t, <-done)
	p.cc.CancelObservation(p.token)
	resp := p.doInWindow(t, func() error {
		msg, err := p.lateResponse(registration, "late", p.notificationOptions(t))
		if err == nil {
			p.cc.ProcessReceivedMessage(msg)
		}
		return err
	})
	requireOwnResponse(t, resp)
}

// A response to a registration of the observation handler whose observation
// ended before its owner was looked up answers no request in flight; one to
// a registration without an owner that has not been released may still
// answer one.
func TestTCPOSCOREResponseWaitOfEndedRegistrationOwner(t *testing.T) {
	require.True(t, tcpOSCOREResponseWait{
		registration: &tcpOSCORERegistrationState{},
		owner:        endedOSCORERegistrationOwner,
	}.Returned())
	require.False(t, tcpOSCOREResponseWait{
		registration: &tcpOSCORERegistrationState{},
	}.Returned())
}

// A final response to the registration, verified before Cancel sent its
// cancellation and dispatched while Cancel waits, completes that Cancel: the
// observation still holds its token, which no other request may use then.
func TestTCPOSCOREHeldFinalResponseCompletesWaitingCancel(t *testing.T) {
	p, hold, held := newTCPOSCOREHoldingPeer(t)
	obs := p.observe(t)
	final := holdResponse(t, p, hold, held, p.registration, false)
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	canceled := make(chan error, 1)
	go func() { canceled <- obs.Cancel(ctx) }()
	p.request(t)
	p.cc.ProcessReceivedMessageWithHandler(final, p.cc.handle)
	require.NoError(t, <-canceled, "the final response to the registration must complete Cancel")
}

// A response verified for an observation that has ended is not delivered to
// a later observation that took its token in the meantime, also when that
// happens after the response was checked: it goes to the handler of the
// connection.
func TestTCPOSCOREResponseOfEndedObservationDoesNotReachLaterObservation(t *testing.T) {
	handled := make(chan string, 4)
	p := newTCPOSCOREObservePeer(t, func(cfg *Config) {
		cfg.Handler = func(_ *responsewriter.ResponseWriter[*Conn], r *pool.Message) {
			body, _ := r.ReadBody()
			handled <- string(body)
		}
	})
	notified := make(chan string, 4)
	registered := make(chan error, 1)
	go func() {
		_, err := p.cc.Observe(context.Background(), "/owned", func(r *pool.Message) {
			body, _ := r.ReadBody()
			notified <- string(body)
		})
		registered <- err
	}()
	_, exchange := p.request(t)
	msg, err := p.lateResponse(exchange, "own", p.notificationOptions(t))
	require.NoError(t, err)
	p.cc.ProcessReceivedMessage(msg)
	require.NoError(t, <-registered)
	require.Equal(t, "own", <-notified)

	// A notification verified for an earlier observation with the token,
	// whose check that it answers no request in flight has passed.
	earlier := &struct{ _ byte }{}
	late := p.cc.AcquireMessage(context.WithValue(context.Background(), tcpOSCOREVerifiedObservationKey{}, any(earlier)))
	late.SetMessage(message.Message{Code: codes.Content, Token: p.token, Options: p.notificationOptions(t), Payload: []byte("late")})
	p.cc.ProcessReceivedMessageWithHandler(late, p.cc.handle)
	select {
	case got := <-notified:
		require.FailNow(t, "the later observation took a notification of an earlier one", got)
	case got := <-handled:
		require.Equal(t, "late", got)
	case <-time.After(time.Second):
		require.FailNow(t, "the notification did not reach the handler of the connection")
	}
}

// When the final response to the registration completes Cancel, the
// protected response to the cancellation that follows answers no request in
// flight: it goes to the handler of the connection.
func TestTCPOSCORECancellationResponseAfterFinalResponseReachesHandler(t *testing.T) {
	handled := make(chan string, 4)
	p := newTCPOSCOREObservePeer(t, func(cfg *Config) {
		cfg.Handler = func(_ *responsewriter.ResponseWriter[*Conn], r *pool.Message) {
			body, _ := r.ReadBody()
			handled <- string(body)
		}
	})
	obs := p.observe(t)
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	canceled := make(chan error, 1)
	go func() { canceled <- obs.Cancel(ctx) }()
	_, cancelExchange := p.request(t)
	msg, err := p.lateResponse(p.registration, "final", nil)
	require.NoError(t, err)
	p.cc.ProcessReceivedMessage(msg)
	require.NoError(t, <-canceled)
	msg, err = p.lateResponse(cancelExchange, "deregistered", nil)
	require.NoError(t, err)
	p.cc.ProcessReceivedMessage(msg)
	select {
	case got := <-handled:
		require.Equal(t, "deregistered", got)
	case <-time.After(time.Second):
		require.FailNow(t, "the response to the cancellation did not reach the handler of the connection")
	}
}

// returnedDo is a Do that has returned.
type returnedDo struct{}

func (returnedDo) Returned() bool { return true }

// handleResponse passes a response verified with an exchange the client has
// released, which answers no request in flight, to the handler of the
// connection, also when it reaches handleResponse without the check of
// handle, e.g. through block-wise transfer. The rest of a response to a Do
// that returned, which block-wise transfer fetched, is dropped, as the
// observation handler drops it.
func TestTCPOSCOREHandleResponseOfReturnedExchange(t *testing.T) {
	for _, tc := range []struct {
		name    string
		mark    func(context.Context) context.Context
		handled bool
	}{
		{"released exchange", func(ctx context.Context) context.Context {
			return observationinstance.WithExchange(ctx, returnedDo{})
		}, true},
		{"rest of a response to a returned Do", func(ctx context.Context) context.Context {
			return observationinstance.WithoutObservation(ctx, returnedDo{})
		}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var handled atomic.Int32
			p := newTCPOSCOREObservePeer(t, func(cfg *Config) {
				cfg.Handler = func(*responsewriter.ResponseWriter[*Conn], *pool.Message) { handled.Add(1) }
			})
			r := p.cc.AcquireMessage(tc.mark(context.Background()))
			defer p.cc.ReleaseMessage(r)
			r.SetMessage(message.Message{Code: codes.Content, Token: p.token, Payload: []byte("late")})
			w := responsewriter.New(p.cc.AcquireMessage(context.Background()), p.cc)
			defer p.cc.ReleaseMessage(w.Message())
			p.cc.handleResponse(w, r, true)
			if tc.handled {
				require.Equal(t, int32(1), handled.Load(), "the response must reach the handler of the connection")
				return
			}
			require.Zero(t, handled.Load(), "the rest of a response to a returned Do must be dropped")
		})
	}
}

// A deregistration sent with WriteMessage after Cancel failed gets its
// response at the handler of the connection.
func TestTCPOSCOREDeregistrationWithWriteMessageAfterFailedCancelReachesHandler(t *testing.T) {
	handled := make(chan bool, 4)
	p := newTCPOSCOREObservePeer(t, func(cfg *Config) {
		cfg.Handler = func(_ *responsewriter.ResponseWriter[*Conn], r *pool.Message) {
			handled <- r.HasOption(message.Observe)
		}
	})
	p.cancelTimedOut(t, p.observe(t))
	req, err := p.cc.NewGetRequest(context.Background(), "/owned")
	require.NoError(t, err)
	defer p.cc.ReleaseMessage(req)
	req.SetToken(p.token)
	req.SetObserve(1)
	require.NoError(t, p.cc.WriteMessage(req))
	_, cancellation := p.request(t)
	p.respond(t, cancellation, codes.Content, false)
	select {
	case notification := <-handled:
		require.False(t, notification)
	case <-time.After(time.Second):
		require.FailNow(t, "the response to the deregistration did not reach the handler")
	}
}

// A late response to a deregistration sent with Do, which timed out, ends the
// observation that is still active.
func TestTCPOSCORELateResponseToTimedOutDeregistrationDoEndsObservation(t *testing.T) {
	p := newTCPOSCOREObservePeer(t)
	obs := p.observe(t)
	ctx, cancel := context.WithCancel(context.Background())
	req, err := p.cc.NewGetRequest(ctx, "/owned")
	require.NoError(t, err)
	defer p.cc.ReleaseMessage(req)
	req.SetToken(p.token)
	req.SetObserve(1)
	done := make(chan error, 1)
	go func() {
		resp, err := p.cc.Do(req)
		if err == nil {
			p.cc.ReleaseMessage(resp)
		}
		done <- err
	}()
	_, cancellation := p.request(t)
	cancel()
	require.Error(t, <-done)
	require.False(t, obs.Canceled())
	p.respond(t, cancellation, codes.Content, false)
	require.Eventually(t, obs.Canceled, time.Second, 10*time.Millisecond,
		"the late response to the deregistration must end the observation")
}

// An observation deregistered with WriteMessage, without a Do, ends with the
// response to its cancellation, which frees its token.
func TestTCPOSCOREObservationDeregisteredWithWriteMessageEnds(t *testing.T) {
	p := newTCPOSCOREObservePeer(t)
	obs := p.observe(t)
	req, err := p.cc.NewGetRequest(context.Background(), "/owned")
	require.NoError(t, err)
	defer p.cc.ReleaseMessage(req)
	req.SetToken(p.token)
	req.SetObserve(1)
	require.NoError(t, p.cc.WriteMessage(req))
	_, cancelExchange := p.request(t)
	p.respond(t, cancelExchange, codes.Content, false)
	require.Eventually(t, obs.Canceled, time.Second, 10*time.Millisecond,
		"the response to the cancellation must end the observation")
	_, ok := p.cc.observationHandler.GetObservationByToken(p.token)
	require.False(t, ok, "the token must be free once the observation ended")
}

// An observation that the application runs with WriteMessage, outside the
// observation handler, gets the response to its cancellation from the
// handler of the connection.
func TestTCPOSCOREObservationWithWriteMessageGetsCancellationResponse(t *testing.T) {
	handled := make(chan string, 4)
	p := newTCPOSCOREObservePeer(t, func(cfg *Config) {
		cfg.Handler = func(_ *responsewriter.ResponseWriter[*Conn], r *pool.Message) {
			if r.HasOption(message.Observe) {
				handled <- "notification"
				return
			}
			handled <- "final"
		}
	})
	send := func(observe uint32) oscore.Exchange {
		req, err := p.cc.NewGetRequest(context.Background(), "/owned")
		require.NoError(t, err)
		defer p.cc.ReleaseMessage(req)
		req.SetToken(p.token)
		req.SetObserve(observe)
		require.NoError(t, p.cc.WriteMessage(req))
		_, exchange := p.request(t)
		return exchange
	}
	registration := send(0)
	p.respond(t, registration, codes.Content, true)
	require.Equal(t, "notification", <-handled)
	cancellation := send(1)
	p.respond(t, cancellation, codes.Content, false)
	select {
	case got := <-handled:
		require.Equal(t, "final", got)
	case <-time.After(time.Second):
		require.FailNow(t, "the response to the cancellation did not reach the handler")
	}
}

// Do leaves req as the caller passed it: a later write of req, e.g. as an
// Observe cancellation with WriteMessage, is not one that a Do waits for.
func TestTCPOSCOREDoDoesNotLeaveRequestMarkedAsAwaited(t *testing.T) {
	p := newTCPOSCOREObservePeer(t)
	req := p.cc.AcquireMessage(context.Background())
	defer p.cc.ReleaseMessage(req)
	req.SetCode(codes.GET)
	req.SetToken(p.token)
	require.NoError(t, req.SetPath("/owned"))
	done := make(chan error, 1)
	go func() {
		resp, err := p.cc.Do(req)
		if err == nil {
			p.cc.ReleaseMessage(resp)
		}
		done <- err
	}()
	_, exchange := p.request(t)
	p.respond(t, exchange, codes.Content, false)
	select {
	case err := <-done:
		require.NoError(t, err)
	case <-time.After(time.Second):
		require.FailNow(t, "Do did not return")
	}
	require.False(t, hasTCPOSCORERequestConsumer(req),
		"req must not stay marked as a request that a Do waits for")
}

// DoObserve leaves req as the caller passed it, like Do.
func TestTCPOSCOREDoObserveDoesNotLeaveRequestMarkedAsAwaited(t *testing.T) {
	p := newTCPOSCOREObservePeer(t)
	req := p.cc.AcquireMessage(context.Background())
	defer p.cc.ReleaseMessage(req)
	req.SetCode(codes.GET)
	req.SetToken(p.token)
	require.NoError(t, req.SetPath("/owned"))
	req.SetObserve(0)
	type result struct {
		obs netClient.Observation
		err error
	}
	registered := make(chan result, 1)
	go func() {
		obs, err := p.cc.doObserve(req, func(*pool.Message) {})
		registered <- result{obs: obs, err: err}
	}()
	_, exchange := p.request(t)
	p.respond(t, exchange, codes.Content, true)
	select {
	case r := <-registered:
		require.NoError(t, r.err)
	case <-time.After(time.Second):
		require.FailNow(t, "the observation was not registered")
	}
	require.False(t, hasTCPOSCORERequestConsumer(req),
		"req must not stay marked as a request that a consumer waits for")
}

// A notification that arrives while the write of an Observe cancellation is
// failing makes the observation active, or extends the expiry of a registration
// that was not sent with DoObserve. The registration restored after the failed
// write keeps that, and the notifications that follow are still verified.
func TestTCPOSCOREFailedCancellationWriteKeepsObservationActivatedMeanwhile(t *testing.T) {
	for name, managed := range map[string]bool{"registration with DoObserve": true, "WriteMessage": false} {
		t.Run(name, func(t *testing.T) { testTCPOSCOREFailedCancellationWrite(t, managed) })
	}
}

func testTCPOSCOREFailedCancellationWrite(t *testing.T, managed bool) {
	const exchangeTimeout = 200 * time.Millisecond
	var clockMu sync.Mutex
	clock := time.Now()
	now := func() time.Time {
		clockMu.Lock()
		defer clockMu.Unlock()
		return clock
	}
	advance := func(d time.Duration) time.Time {
		clockMu.Lock()
		defer clockMu.Unlock()
		clock = clock.Add(d)
		return clock
	}
	notifications := make(chan struct{}, 4)
	errs := make(chan error, 8)
	p := newTCPOSCOREObservePeer(t, func(cfg *Config) {
		cfg.OSCOREExchangeTimeout = exchangeTimeout
		cfg.Errors = func(err error) { errs <- err }
		cfg.Handler = func(_ *responsewriter.ResponseWriter[*Conn], r *pool.Message) {
			if r.HasOption(message.Observe) {
				notifications <- struct{}{}
			}
		}
	})
	p.cc.oscoreNow = now
	requireNotification := func(msg string) {
		t.Helper()
		select {
		case <-notifications:
		case err := <-errs:
			require.FailNow(t, msg, err)
		case <-time.After(time.Second):
			require.FailNow(t, msg)
		}
	}

	req, err := p.cc.NewGetRequest(context.Background(), "/owned")
	require.NoError(t, err)
	defer p.cc.ReleaseMessage(req)
	req.SetToken(p.token)
	req.SetObserve(0)
	patience := exchangeTimeout * 3 / 4
	registered := make(chan error, 1)
	if managed {
		patience = 3 * exchangeTimeout
		registration := p.cc.AcquireMessage(context.Background())
		defer p.cc.ReleaseMessage(registration)
		require.NoError(t, req.Clone(registration))
		go func() {
			_, observeErr := p.cc.DoObserve(registration, func(*pool.Message) { notifications <- struct{}{} })
			registered <- observeErr
		}()
	} else {
		// Nothing waits for its response, so its requirement expires.
		registered <- p.cc.WriteMessage(req)
	}
	_, p.registration = p.request(t)

	advance(exchangeTimeout * 3 / 4)
	// The first notification arrives while the cancellation is written.
	fail := func() error {
		p.respond(t, p.registration, codes.Content, true)
		return errors.New("write failed")
	}
	p.conn.failWrite.Store(&fail)
	req.SetObserve(1)
	require.Error(t, p.cc.WriteMessage(req))
	p.conn.failWrite.Store(nil)
	requireNotification("the notification during the failed cancellation was not verified")

	require.NoError(t, <-registered)
	// An error without protection does not end an active observation.
	unprotected := p.cc.AcquireMessage(context.Background())
	defer p.cc.ReleaseMessage(unprotected)
	unprotected.SetCode(codes.Unauthorized)
	unprotected.SetToken(p.token)
	require.NoError(t, p.cc.unprotectResponse(unprotected))
	p.cc.CheckExpirations(advance(patience))
	p.respond(t, p.registration, codes.Content, true)
	requireNotification("a notification was not verified after the failed write")
}

// returnsAfterFirstCheck is a Do that returns right after the first check of
// whether it has returned.
type returnsAfterFirstCheck struct{ checked atomic.Bool }

func (d *returnsAfterFirstCheck) Returned() bool { return d.checked.Swap(true) }

// A Block2 response verified with an exchange that the client releases only
// after the response passed the check at dispatch, e.g. as the response to
// the cancellation completes Cancel meanwhile, is not paired with the request
// of a later Do that reused the token. Block-wise transfer sends no
// continuation for it, which would replace the exchange of that Do, so the
// Do still gets its own response, and the block reaches the handler of the
// connection as received.
func TestTCPOSCOREBlockwiseResponseReleasedAfterDispatchDoesNotContinueLaterDo(t *testing.T) {
	handled := make(chan string, 4)
	p := newTCPOSCOREObservePeer(t, func(cfg *Config) {
		cfg.BlockwiseEnable = true
		cfg.BlockwiseSZX = blockwise.SZX16
		cfg.Handler = func(_ *responsewriter.ResponseWriter[*Conn], r *pool.Message) {
			body, _ := r.ReadBody()
			handled <- string(body)
		}
	})
	p.cc.peerBlockWiseTranferEnabled.Store(true)
	p.cc.blockWise = blockwise.New(p.cc, time.Minute, func(error) {}, p.cc.GetObservationRequest)

	type result struct {
		resp *pool.Message
		err  error
	}
	done := make(chan result, 1)
	go func() {
		req, err := p.cc.NewGetRequest(context.Background(), "/later")
		if err != nil {
			done <- result{err: err}
			return
		}
		defer p.cc.ReleaseMessage(req)
		resp, err := p.cc.Do(req)
		done <- result{resp: resp, err: err}
	}()
	_, exchange := p.request(t)

	block, err := blockwise.EncodeBlockOption(blockwise.SZX16, 0, true)
	require.NoError(t, err)
	options, _, err := message.Options{}.SetUint32(make([]byte, 4), message.Block2, block)
	require.NoError(t, err)
	late := p.cc.AcquireMessage(observationinstance.WithExchange(context.Background(), &returnsAfterFirstCheck{}))
	late.SetMessage(message.Message{Code: codes.Content, Token: p.token, Options: options, Payload: []byte("late-late-late-l")})
	p.cc.ProcessReceivedMessageWithHandler(late, p.cc.handle)
	select {
	case got := <-handled:
		require.Equal(t, "late-late-late-l", got)
	case frame := <-p.frames:
		require.FailNow(t, "block-wise transfer continued the later Do with a released response", "%x", frame)
	case <-time.After(time.Second):
		require.FailNow(t, "the released response did not reach the handler of the connection")
	}

	msg, err := p.lateResponse(exchange, "own", nil)
	require.NoError(t, err)
	p.cc.ProcessReceivedMessage(msg)
	select {
	case r := <-done:
		require.NoError(t, r.err)
		defer p.cc.ReleaseMessage(r.resp)
		requireOwnResponse(t, r.resp)
	case <-time.After(time.Second):
		require.FailNow(t, "the later Do got no response")
	}
}

// returnsFromCheck is a Do that reports it has returned from its check
// number from on, counted from 1.
type returnsFromCheck struct {
	from   int32
	checks atomic.Int32
}

func (d *returnsFromCheck) Returned() bool { return d.checks.Add(1) >= d.from }

// A Block2 response whose exchange is released only after block-wise
// transfer paired it with a request, before the continuation is written, does
// not get the continuation written: a later Do may have taken the token and
// published its exchange meanwhile, which the continuation would replace.
func TestTCPOSCOREBlockwiseResponseReleasedBeforeContinuationWriteDoesNotContinue(t *testing.T) {
	handled := make(chan string, 4)
	p := newTCPOSCOREObservePeer(t, func(cfg *Config) {
		cfg.BlockwiseEnable = true
		cfg.BlockwiseSZX = blockwise.SZX16
		cfg.Handler = func(_ *responsewriter.ResponseWriter[*Conn], r *pool.Message) {
			body, _ := r.ReadBody()
			handled <- string(body)
		}
	})
	p.cc.peerBlockWiseTranferEnabled.Store(true)
	p.cc.blockWise = blockwise.New(p.cc, time.Minute, func(error) {}, p.cc.GetObservationRequest)

	type result struct {
		resp *pool.Message
		err  error
	}
	done := make(chan result, 1)
	go func() {
		req, err := p.cc.NewGetRequest(context.Background(), "/later")
		if err != nil {
			done <- result{err: err}
			return
		}
		defer p.cc.ReleaseMessage(req)
		resp, err := p.cc.Do(req)
		done <- result{resp: resp, err: err}
	}()
	_, exchange := p.request(t)

	block, err := blockwise.EncodeBlockOption(blockwise.SZX16, 0, true)
	require.NoError(t, err)
	options, _, err := message.Options{}.SetUint32(make([]byte, 4), message.Block2, block)
	require.NoError(t, err)
	// Not returned at the check of handle, nor at the check of block-wise
	// transfer after its lookup; returned from then on.
	released := &returnsFromCheck{from: 3}
	late := p.cc.AcquireMessage(observationinstance.WithExchange(context.Background(), released))
	late.SetMessage(message.Message{Code: codes.Content, Token: p.token, Options: options, Payload: []byte("late-late-late-l")})
	p.cc.ProcessReceivedMessageWithHandler(late, p.cc.handle)
	select {
	case frame := <-p.frames:
		require.FailNow(t, "a continuation of a released response was written", "%x", frame)
	case got := <-handled:
		require.FailNow(t, "the block was not paired with the request", got)
	default:
	}
	require.GreaterOrEqual(t, released.checks.Load(), int32(3), "the continuation was not checked before its write")

	msg, err := p.lateResponse(exchange, "own", nil)
	require.NoError(t, err)
	p.cc.ProcessReceivedMessage(msg)
	select {
	case r := <-done:
		require.NoError(t, r.err)
		defer p.cc.ReleaseMessage(r.resp)
		requireOwnResponse(t, r.resp)
	case <-time.After(time.Second):
		require.FailNow(t, "the later Do got no response")
	}
}

// A message that the handler of the connection sets for a response that
// answers no request in flight is written when it does not continue that
// response, e.g. a signal or a request with another token: only a block-wise
// continuation of the response is bound to it.
func TestTCPOSCOREHandlerMessageForReleasedResponseIsWritten(t *testing.T) {
	for _, tc := range []struct {
		name   string
		set    func(w *responsewriter.ResponseWriter[*Conn])
		verify func(t *testing.T, p *tcpOSCOREObservePeer)
	}{
		{"ping", func(w *responsewriter.ResponseWriter[*Conn]) {
			w.Message().SetCode(codes.Ping)
		}, func(t *testing.T, p *tcpOSCOREObservePeer) {
			select {
			case frame := <-p.frames:
				wire := message.Message{Options: make(message.Options, 0, 16)}
				_, err := coder.DefaultCoder.Decode(frame, &wire)
				require.NoError(t, err)
				require.Equal(t, codes.Ping, wire.Code)
			case <-time.After(time.Second):
				require.FailNow(t, "the ping set by the handler was not written")
			}
		}},
		{"request with the token", func(w *responsewriter.ResponseWriter[*Conn]) {
			// The token of the released response is free.
			w.Message().SetCode(codes.GET)
		}, func(t *testing.T, p *tcpOSCOREObservePeer) {
			request, _ := p.request(t)
			require.Equal(t, codes.GET, request.Code)
			require.Equal(t, p.token, request.Token)
		}},
		{"request with another token", func(w *responsewriter.ResponseWriter[*Conn]) {
			w.Message().SetCode(codes.GET)
			w.Message().SetToken(message.Token("fresh"))
			_ = w.Message().SetPath("/fresh")
		}, func(t *testing.T, p *tcpOSCOREObservePeer) {
			request, _ := p.request(t)
			require.Equal(t, codes.GET, request.Code)
			require.Equal(t, message.Token("fresh"), request.Token)
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := newTCPOSCOREObservePeer(t, func(cfg *Config) {
				cfg.Handler = func(w *responsewriter.ResponseWriter[*Conn], _ *pool.Message) { tc.set(w) }
			})
			late := p.cc.AcquireMessage(observationinstance.WithExchange(context.Background(), returnedDo{}))
			late.SetMessage(message.Message{Code: codes.Content, Token: p.token, Payload: []byte("late")})
			p.cc.ProcessReceivedMessageWithHandler(late, p.cc.handle)
			tc.verify(t, p)
		})
	}
}

// newTCPOSCOREBlockwisePeer returns a peer with block-wise transfer of blocks
// of 16 bytes, whose responses that no request takes reach handled.
func newTCPOSCOREBlockwisePeer(t *testing.T, configure ...func(*Config)) (*tcpOSCOREObservePeer, chan string) {
	t.Helper()
	handled := make(chan string, 4)
	p := newTCPOSCOREObservePeer(t, append(configure, func(cfg *Config) {
		cfg.BlockwiseEnable = true
		cfg.BlockwiseSZX = blockwise.SZX16
		cfg.Handler = func(_ *responsewriter.ResponseWriter[*Conn], r *pool.Message) {
			body, _ := r.ReadBody()
			handled <- string(body)
		}
	})...)
	p.cc.peerBlockWiseTranferEnabled.Store(true)
	p.cc.blockWise = blockwise.New(p.cc, time.Minute, func(error) {}, p.cc.GetObservationRequest)
	return p, handled
}

// block2Options returns the options of block 0 of a Block2 response in
// blocks of 16 bytes.
func block2Options(t *testing.T, more bool) message.Options {
	t.Helper()
	return blockNOptions(t, 0, more)
}

// blockNOptions returns the options of block num of a Block2 response in
// blocks of 16 bytes.
func blockNOptions(t *testing.T, num int64, more bool) message.Options {
	t.Helper()
	block, err := blockwise.EncodeBlockOption(blockwise.SZX16, num, more)
	require.NoError(t, err)
	options, _, err := message.Options{}.SetUint32(make([]byte, 4), message.Block2, block)
	require.NoError(t, err)
	return options
}

type doResult struct {
	resp *pool.Message
	err  error
}

// getInFlight sends a GET with Do on the token of p, and returns the
// exchange of its request and the channel of its result.
func (p *tcpOSCOREObservePeer) getInFlight(t *testing.T) (oscore.Exchange, chan doResult) {
	t.Helper()
	return p.getInFlightWithContext(context.Background(), t, nil)
}

// getInFlightWithContext is getInFlight for a request with ctx, which
// configure, when set, changes.
func (p *tcpOSCOREObservePeer) getInFlightWithContext(
	ctx context.Context, t *testing.T, configure func(req *pool.Message),
) (oscore.Exchange, chan doResult) {
	t.Helper()
	done := make(chan doResult, 1)
	go func() {
		req, err := p.cc.NewGetRequest(ctx, "/later")
		if err != nil {
			done <- doResult{err: err}
			return
		}
		defer p.cc.ReleaseMessage(req)
		if configure != nil {
			configure(req)
		}
		resp, err := p.cc.Do(req)
		done <- doResult{resp: resp, err: err}
	}()
	_, exchange := p.request(t)
	return exchange, done
}

func requireOwnResult(t *testing.T, done chan doResult) {
	t.Helper()
	select {
	case r := <-done:
		require.NoError(t, r.err)
		requireOwnResponse(t, r.resp)
	case <-time.After(time.Second):
		require.FailNow(t, "the later Do got no response")
	}
}

// releasedAt is a Do that has returned once released is set.
type releasedAt struct{ released atomic.Bool }

func (d *releasedAt) Returned() bool { return d.released.Load() }

// A Block2 response whose exchange is released after the last check before
// the write of its continuation, but before the continuation publishes its
// exchange, as when Cancel returns and a later Do that reuses the token
// publishes its exchange meanwhile, does not get the continuation written: it
// is checked as the continuation publishes its exchange, so it never replaces
// the exchange of that Do.
func TestTCPOSCOREBlockwiseResponseReleasedBeforeContinuationPublicationDoesNotContinue(t *testing.T) {
	p, handled := newTCPOSCOREBlockwisePeer(t)
	exchange, done := p.getInFlight(t)
	before, ok := p.exchange(t)
	require.True(t, ok)
	released := &releasedAt{}
	p.cc.beforeOSCOREExchangePublication = func() { released.released.Store(true) }
	t.Cleanup(func() { p.cc.beforeOSCOREExchangePublication = nil })
	late := p.cc.AcquireMessage(observationinstance.WithExchange(context.Background(), released))
	late.SetMessage(message.Message{Code: codes.Content, Token: p.token, Options: block2Options(t, true), Payload: []byte("late-late-late-l")})
	p.cc.ProcessReceivedMessageWithHandler(late, p.cc.handle)
	p.cc.beforeOSCOREExchangePublication = nil
	select {
	case frame := <-p.frames:
		require.FailNow(t, "a continuation of a released response was written", "%x", frame)
	case got := <-handled:
		require.FailNow(t, "the block was not paired with the request", got)
	default:
	}
	current, ok := p.exchange(t)
	require.True(t, ok)
	require.Equal(t, before.exchange, current.exchange, "the continuation replaced the exchange of the later Do")

	msg, err := p.lateResponse(exchange, "own", nil)
	require.NoError(t, err)
	p.cc.ProcessReceivedMessage(msg)
	requireOwnResult(t, done)
}

// The receive state that a Block2 response whose exchange was released
// leaves behind, as its continuation is not sent, is not taken by the Block2
// response to a later Do that reuses the token: that Do gets its own
// response, not one that keeps the context of the released response, which
// would route it to the handler of the connection.
func TestTCPOSCOREBlockwiseReceiveStateOfReleasedResponseIsNotTakenByLaterDo(t *testing.T) {
	p, handled := newTCPOSCOREBlockwisePeer(t)
	exchange, done := p.getInFlight(t)
	// Not returned at the check of handle, nor at the check of block-wise
	// transfer after its lookup; returned from then on.
	released := &returnsFromCheck{from: 3}
	late := p.cc.AcquireMessage(observationinstance.WithExchange(context.Background(), released))
	late.SetMessage(message.Message{Code: codes.Content, Token: p.token, Options: block2Options(t, true), Payload: []byte("late-late-late-l")})
	p.cc.ProcessReceivedMessageWithHandler(late, p.cc.handle)
	select {
	case frame := <-p.frames:
		require.FailNow(t, "a continuation of a released response was written", "%x", frame)
	default:
	}

	msg, err := p.lateResponse(exchange, "own", block2Options(t, false))
	require.NoError(t, err)
	p.cc.ProcessReceivedMessage(msg)
	select {
	case got := <-handled:
		require.FailNow(t, "the response of the later Do reached the handler of the connection", got)
	default:
	}
	requireOwnResult(t, done)
}

// fragmentFinalResponseWhileCancelWaits lets obs.Cancel, with ctx, send its
// cancellation, and answers the registration with the first of two Block2
// blocks of its final response, whose continuation is sent with the token.
// It returns the result of Cancel, and the exchanges of the cancellation and
// of the continuation.
func (p *tcpOSCOREObservePeer) fragmentFinalResponseWhileCancelWaits(
	ctx context.Context, t *testing.T, obs netClient.Observation,
) (chan error, oscore.Exchange, oscore.Exchange) {
	t.Helper()
	canceled := make(chan error, 1)
	go func() { canceled <- obs.Cancel(ctx) }()
	request, cancelExchange := p.request(t)
	observe, err := request.Options.Observe()
	require.NoError(t, err)
	require.Equal(t, uint32(1), observe)

	msg, err := p.lateResponse(p.registration, "final-final-fina", block2Options(t, true))
	require.NoError(t, err)
	p.cc.ProcessReceivedMessage(msg)
	continuation, continuationExchange := p.request(t)
	block, err := continuation.Options.GetUint32(message.Block2)
	require.NoError(t, err, "the rest of the final response was not requested")
	_, num, _, err := blockwise.DecodeBlockOption(block)
	require.NoError(t, err)
	require.Equal(t, int64(1), num)
	return canceled, cancelExchange, continuationExchange
}

// A final response to the registration in Block2 blocks, which arrives while
// Cancel waits, gets its continuation sent with the token. The response to
// the cancellation must still be verified then, and complete Cancel. A later
// Do that reuses the token then gets its own response, not a late one to the
// continuation.
func TestTCPOSCOREBlockwiseFinalResponseKeepsWaitingCancellation(t *testing.T) {
	p, _ := newTCPOSCOREBlockwisePeer(t)
	obs := p.observe(t)
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	canceled, cancelExchange, continuationExchange := p.fragmentFinalResponseWhileCancelWaits(ctx, t, obs)

	msg, err := p.lateResponse(cancelExchange, "canceled", nil)
	require.NoError(t, err)
	p.cc.ProcessReceivedMessage(msg)
	select {
	case err := <-canceled:
		require.NoError(t, err, "the protected response to the cancellation must complete Cancel")
	case <-ctx.Done():
		require.FailNow(t, "the protected response to the cancellation was refused")
	}
	resp := p.doInWindow(t, func() error {
		msg, err := p.lateResponse(continuationExchange, "late", blockNOptions(t, 1, false))
		if err == nil {
			p.cc.ProcessReceivedMessage(msg)
		}
		return err
	})
	requireOwnResponse(t, resp)
}

// The response to a cancellation that a continuation of the final response
// to the registration keeps verifiable answers no request in flight once
// Cancel has returned, whether Cancel timed out or the reassembled final
// response completed it: a later Do that reuses the token gets its own
// response, and a late first Block2 block of the response to the
// cancellation sends no continuation before the request of that Do.
func TestTCPOSCORECancellationKeptByContinuationDoesNotAnswerLaterDo(t *testing.T) {
	for _, tc := range []struct {
		name    string
		options func(t *testing.T) message.Options
		// completes completes Cancel with the rest of the final response;
		// otherwise Cancel times out.
		completes bool
	}{
		{"Cancel timed out, late response", func(*testing.T) message.Options { return nil }, false},
		{"Cancel timed out, late first block", func(t *testing.T) message.Options { return block2Options(t, true) }, false},
		{"final response completed Cancel, late response", func(*testing.T) message.Options { return nil }, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p, _ := newTCPOSCOREBlockwisePeer(t)
			obs := p.observe(t)
			ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
			defer cancel()
			canceled, cancelExchange, continuationExchange := p.fragmentFinalResponseWhileCancelWaits(ctx, t, obs)
			if tc.completes {
				msg, err := p.lateResponse(continuationExchange, "l", blockNOptions(t, 1, false))
				require.NoError(t, err)
				p.cc.ProcessReceivedMessage(msg)
				select {
				case err := <-canceled:
					require.NoError(t, err, "the reassembled final response must complete Cancel")
				case <-ctx.Done():
					require.FailNow(t, "the reassembled final response did not complete Cancel")
				}
			} else {
				cancel()
				require.Error(t, <-canceled)
			}
			resp := p.doInWindow(t, func() error {
				msg, err := p.lateResponse(cancelExchange, "late-late-late-l", tc.options(t))
				if err == nil {
					p.cc.ProcessReceivedMessage(msg)
				}
				return err
			})
			requireOwnResponse(t, resp)
		})
	}
}

// A Do sent with block-wise transfer shares its request with the transfer,
// which copies it for each Block2 response with its token, under the lock of
// the transfer. The Do must not change the context of the request without
// that lock as it stops waiting, while the transfer still has it: a response
// processed meanwhile copies the request, which would race with the change.
func TestTCPOSCOREBlockwiseDoEndDoesNotRaceWithResponse(t *testing.T) {
	p, _ := newTCPOSCOREBlockwisePeer(t)
	cloned := make(chan struct{})
	p.cc.afterDoCleanup = func() { <-cloned }
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		req, err := p.cc.NewGetRequest(ctx, "/later")
		if err != nil {
			done <- err
			return
		}
		defer p.cc.ReleaseMessage(req)
		_, err = p.cc.Do(req)
		done <- err
	}()
	p.request(t)
	// The Do ends, and waits at the end of its cleanup for the response,
	// which copies its request, still shared with the transfer.
	cancel()
	late := p.cc.AcquireMessage(context.Background())
	late.SetMessage(message.Message{Code: codes.Content, Token: p.token, Options: block2Options(t, true), Payload: []byte("late-late-late-l")})
	p.cc.ProcessReceivedMessageWithHandler(late, p.cc.handle)
	close(cloned)
	require.Error(t, <-done)
}

// A Block2 response that passed the check at dispatch, but whose exchange is
// released before block-wise transfer finds the request with its token, does
// not get a copy of that request, which a later Do that reuses the token may
// be sending: the Do shares its request with the transfer, and changes its
// context as it sends it, without the lock of the transfer.
func TestTCPOSCOREReleasedBlockDoesNotCopyRequestOfLaterDo(t *testing.T) {
	p, handled := newTCPOSCOREBlockwisePeer(t)
	started := make(chan struct{})
	var once sync.Once
	p.cc.atDoStart = func() { once.Do(func() { close(started) }) }
	// The Do waits, once it has set the context of its request, until the
	// response has been processed, so nothing it does next orders that
	// change before a copy of the request.
	processed := make(chan struct{})
	p.cc.beforeOSCOREExchangePublication = func() { <-processed }
	t.Cleanup(func() {
		p.cc.atDoStart = nil
		p.cc.beforeOSCOREExchangePublication = nil
	})
	done := make(chan doResult, 1)
	go func() {
		req, err := p.cc.NewGetRequest(context.Background(), "/later")
		if err != nil {
			done <- doResult{err: err}
			return
		}
		defer p.cc.ReleaseMessage(req)
		resp, err := p.cc.Do(req)
		done <- doResult{resp: resp, err: err}
	}()
	<-started
	// Not returned at the check of handle; returned once block-wise transfer
	// finds the request of the Do.
	released := &returnsFromCheck{from: 2}
	late := p.cc.AcquireMessage(observationinstance.WithExchange(context.Background(), released))
	late.SetMessage(message.Message{Code: codes.Content, Token: p.token, Options: block2Options(t, true), Payload: []byte("late-late-late-l")})
	p.cc.ProcessReceivedMessageWithHandler(late, p.cc.handle)
	close(processed)
	select {
	case got := <-handled:
		require.Equal(t, "late-late-late-l", got)
	case <-time.After(time.Second):
		require.FailNow(t, "the released response did not reach the handler of the connection")
	}
	_, exchange := p.request(t)
	msg, err := p.lateResponse(exchange, "own", nil)
	require.NoError(t, err)
	p.cc.ProcessReceivedMessage(msg)
	requireOwnResult(t, done)
}

// A continuation of the final response to the registration that keeps the
// pending cancellation, and whose write fails, gives the entry of the
// registration back, with the cancellation.
func TestTCPOSCOREFailedContinuationWriteKeepsCancellation(t *testing.T) {
	p, _ := newTCPOSCOREBlockwisePeer(t)
	obs := p.observe(t)
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	go func() { _ = obs.Cancel(ctx) }()
	p.request(t)
	before, ok := p.exchange(t)
	require.True(t, ok)
	require.NotNil(t, before.cancelContext)

	fail := func() error { return errors.New("write failed") }
	p.conn.failWrite.Store(&fail)
	msg, err := p.lateResponse(p.registration, "final-final-fina", block2Options(t, true))
	require.NoError(t, err)
	p.cc.ProcessReceivedMessage(msg)
	p.conn.failWrite.Store(nil)
	after, ok := p.exchange(t)
	require.True(t, ok, "the failed continuation removed the registration")
	require.Equal(t, before.exchange, after.exchange, "the failed continuation did not give the registration back")
	require.Equal(t, before.cancelExchange, after.cancelExchange)
	require.True(t, after.answered, "the final response must still have answered the registration")
}

// lateContinue returns a protected 2.31 response to exchange that
// acknowledges block num of an upload in blocks of 16 bytes.
func (p *tcpOSCOREObservePeer) lateContinue(t *testing.T, exchange oscore.Exchange, num int64) *pool.Message {
	t.Helper()
	response, err := p.server.ProtectResponseWithPartialIV(message.Message{
		Code: codes.Continue, Token: p.token, Options: block1Options(t, num),
	}, exchange)
	require.NoError(t, err)
	msg := p.cc.AcquireMessage(context.Background())
	msg.SetMessage(response)
	return msg
}

// block1Options returns the options of a 2.31 response that acknowledges
// block num of an upload in blocks of 16 bytes.
func block1Options(t *testing.T, num int64) message.Options {
	t.Helper()
	block, err := blockwise.EncodeBlockOption(blockwise.SZX16, num, true)
	require.NoError(t, err)
	options, _, err := message.Options{}.SetUint32(make([]byte, 4), message.Block1, block)
	require.NoError(t, err)
	return options
}

// uploadBlock returns the exchange of the next request that cc sent, which
// must be block num of an upload.
func (p *tcpOSCOREObservePeer) uploadBlock(t *testing.T, num int64) oscore.Exchange {
	t.Helper()
	request, exchange := p.request(t)
	block, err := request.Options.GetUint32(message.Block1)
	require.NoError(t, err, "the request was not sent in Block1 blocks")
	_, got, _, err := blockwise.DecodeBlockOption(block)
	require.NoError(t, err)
	require.Equal(t, num, got)
	return exchange
}

// postInFlight sends a POST of body with Do on the token of p, and returns
// the channel of its result.
func (p *tcpOSCOREObservePeer) postInFlight(body []byte) chan doResult {
	done := make(chan doResult, 1)
	go func() {
		req, err := p.cc.NewPostRequest(context.Background(), "/later", message.TextPlain, bytes.NewReader(body))
		if err != nil {
			done <- doResult{err: err}
			return
		}
		defer p.cc.ReleaseMessage(req)
		resp, err := p.cc.Do(req)
		done <- doResult{resp: resp, err: err}
	}()
	return done
}

func (p *tcpOSCOREObservePeer) requireNoFrame(t *testing.T, msg string) {
	t.Helper()
	select {
	case frame := <-p.frames:
		require.FailNow(t, msg, "%x", frame)
	default:
	}
}

// Cancel of a FETCH observation with a large body uploads the body again in
// Block1 blocks. When a final response to the registration, verified before,
// completes Cancel after a 2.31 response asked for the next block, but before
// that block publishes its exchange, the block is not sent: it would replace the
// exchange of a later Do that reuses the token, which still gets its own
// response.
func TestTCPOSCOREUploadBlockOfReturnedCancelDoesNotReplaceLaterDo(t *testing.T) {
	for _, tc := range []struct {
		name string
		// acknowledged is the block whose 2.31 asks for the block that is
		// held.
		acknowledged int64
	}{
		{name: "second block", acknowledged: 0},
		{name: "third block", acknowledged: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			testTCPOSCOREUploadBlockOfReturnedCancel(t, tc.acknowledged)
		})
	}
}

func testTCPOSCOREUploadBlockOfReturnedCancel(t *testing.T, acknowledged int64) {
	t.Helper()
	var hold atomic.Bool
	held := make(chan *pool.Message, 1)
	p, _ := newTCPOSCOREBlockwisePeer(t, func(cfg *Config) {
		cfg.ProcessReceivedMessage = func(req *pool.Message, cc *Conn, handler config.HandlerFunc[*Conn]) {
			if hold.Load() {
				held <- req
				return
			}
			cc.ProcessReceivedMessageWithHandler(req, handler)
		}
	})
	req, err := p.cc.NewFetchRequest(context.Background(), "/owned", message.TextPlain, bytes.NewReader(bytes.Repeat([]byte("x"), 40)))
	require.NoError(t, err)
	defer p.cc.ReleaseMessage(req)
	req.SetObserve(0)
	type result struct {
		obs netClient.Observation
		err error
	}
	registered := make(chan result, 1)
	go func() {
		obs, errO := p.cc.DoObserve(req, func(*pool.Message) {})
		registered <- result{obs: obs, err: errO}
	}()
	p.cc.ProcessReceivedMessage(p.lateContinue(t, p.uploadBlock(t, 0), 0))
	p.cc.ProcessReceivedMessage(p.lateContinue(t, p.uploadBlock(t, 1), 1))
	p.registration = p.uploadBlock(t, 2)
	p.respond(t, p.registration, codes.Content, true)
	var obs netClient.Observation
	select {
	case r := <-registered:
		require.NoError(t, r.err)
		obs = r.obs
	case <-time.After(time.Second):
		require.FailNow(t, "the observation was not registered")
	}

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	canceled := make(chan error, 1)
	go func() { canceled <- obs.Cancel(ctx) }()
	cancelExchange := p.uploadBlock(t, 0)
	final := holdResponse(t, p, &hold, held, p.registration, false)
	for num := range acknowledged {
		p.cc.ProcessReceivedMessage(p.lateContinue(t, cancelExchange, num))
		cancelExchange = p.uploadBlock(t, num+1)
	}

	// The next block waits right before it publishes its exchange.
	publishing := make(chan struct{})
	publish := make(chan struct{})
	var first atomic.Bool
	p.cc.beforeOSCOREExchangePublication = func() {
		if first.CompareAndSwap(false, true) {
			close(publishing)
			<-publish
		}
	}
	ack := p.lateContinue(t, cancelExchange, acknowledged)
	processed := make(chan struct{})
	go func() {
		defer close(processed)
		p.cc.ProcessReceivedMessage(ack)
	}()
	select {
	case <-publishing:
	case <-time.After(time.Second):
		require.FailNow(t, "the next block of the cancellation was not prepared")
	}
	p.cc.ProcessReceivedMessageWithHandler(final, p.cc.handle)
	require.NoError(t, <-canceled, "the final response must complete Cancel")
	exchange, done := p.getInFlight(t)
	before, ok := p.exchange(t)
	require.True(t, ok)
	close(publish)
	<-processed

	p.requireNoFrame(t, "a block of the returned Cancel was sent")
	current, ok := p.exchange(t)
	require.True(t, ok)
	require.Equal(t, before.exchange, current.exchange, "the block replaced the exchange of the later Do")
	msg, err := p.lateResponse(exchange, "own", nil)
	require.NoError(t, err)
	p.cc.ProcessReceivedMessage(msg)
	requireOwnResult(t, done)
}

// A FETCH uploaded in Block1 blocks whose Do times out after a 2.31 response
// asked for the next block, but before that block publishes its exchange,
// sends the block no more: it would replace the exchange of a later Do that
// reuses the token.
func TestTCPOSCOREUploadBlockOfTimedOutDoDoesNotReplaceLaterDo(t *testing.T) {
	for _, tc := range []struct {
		name    string
		observe bool
	}{{"request", false}, {"registration", true}} {
		t.Run(tc.name, func(t *testing.T) { testTCPOSCOREUploadBlockOfTimedOutDo(t, tc.observe) })
	}
}

func testTCPOSCOREUploadBlockOfTimedOutDo(t *testing.T, observe bool) {
	t.Helper()
	p, _ := newTCPOSCOREBlockwisePeer(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	timedOut := make(chan error, 1)
	go func() {
		req, err := p.cc.NewFetchRequest(ctx, "/first", message.TextPlain, bytes.NewReader(bytes.Repeat([]byte("x"), 40)))
		if err != nil {
			timedOut <- err
			return
		}
		defer p.cc.ReleaseMessage(req)
		if observe {
			req.SetObserve(0)
		}
		_, err = p.cc.Do(req)
		timedOut <- err
	}()
	upload := p.uploadBlock(t, 0)
	publishing := make(chan struct{})
	publish := make(chan struct{})
	var first atomic.Bool
	p.cc.beforeOSCOREExchangePublication = func() {
		if first.CompareAndSwap(false, true) {
			close(publishing)
			<-publish
		}
	}
	ack := p.lateContinue(t, upload, 0)
	processed := make(chan struct{})
	go func() {
		defer close(processed)
		p.cc.ProcessReceivedMessage(ack)
	}()
	select {
	case <-publishing:
	case <-time.After(time.Second):
		require.FailNow(t, "the next block of the upload was not prepared")
	}
	cancel()
	require.ErrorIs(t, <-timedOut, context.Canceled)
	exchange, done := p.getInFlight(t)
	before, ok := p.exchange(t)
	require.True(t, ok)
	close(publish)
	<-processed

	p.requireNoFrame(t, "a block of the returned Do was sent")
	current, ok := p.exchange(t)
	require.True(t, ok)
	require.Equal(t, before.exchange, current.exchange, "the block replaced the exchange of the later Do")
	msg, err := p.lateResponse(exchange, "own", nil)
	require.NoError(t, err)
	p.cc.ProcessReceivedMessage(msg)
	requireOwnResult(t, done)
}

// A 2.31 response whose exchange is released only after it passed the check
// at dispatch does not advance the upload of a later Do that reuses the token:
// the 2.31 response to that upload is still verified, and continues it.
func TestTCPOSCOREReleasedContinueDoesNotAdvanceLaterUpload(t *testing.T) {
	p, handled := newTCPOSCOREBlockwisePeer(t)
	done := p.postInFlight(bytes.Repeat([]byte("x"), 40))
	exchange := p.uploadBlock(t, 0)
	before, ok := p.exchange(t)
	require.True(t, ok)

	// Not returned at the check of handle; returned from then on.
	released := &returnsFromCheck{from: 2}
	late := p.cc.AcquireMessage(observationinstance.WithExchange(context.Background(), released))
	late.SetMessage(message.Message{Code: codes.Continue, Token: p.token, Options: block1Options(t, 0)})
	p.cc.ProcessReceivedMessageWithHandler(late, p.cc.handle)
	p.requireNoFrame(t, "a released response advanced the later upload")
	require.GreaterOrEqual(t, released.checks.Load(), int32(2), "the response was not checked after dispatch")
	select {
	case got := <-handled:
		require.Empty(t, got)
	default:
		require.FailNow(t, "the released response did not reach the handler of the connection")
	}
	current, ok := p.exchange(t)
	require.True(t, ok)
	require.Equal(t, before.exchange, current.exchange, "the exchange of the later upload was replaced")

	p.cc.ProcessReceivedMessage(p.lateContinue(t, exchange, 0))
	p.cc.ProcessReceivedMessage(p.lateContinue(t, p.uploadBlock(t, 1), 1))
	msg, err := p.lateResponse(p.uploadBlock(t, 2), "own", nil)
	require.NoError(t, err)
	p.cc.ProcessReceivedMessage(msg)
	requireOwnResult(t, done)
}

// Such a 2.31 response does not read the request of a later Do whose body
// fits one block either: the Do shares that request with the transfer, and
// changes its context as it sends it, without the lock of the transfer.
func TestTCPOSCOREReleasedContinueDoesNotReadRequestOfLaterDo(t *testing.T) {
	p, _ := newTCPOSCOREBlockwisePeer(t)
	started := make(chan struct{})
	p.cc.atDoStart = func() { close(started) }
	// The Do waits, once it has set the context of its request, until the
	// response has been processed, so nothing it does next orders that
	// change before a read of the request.
	processed := make(chan struct{})
	p.cc.beforeOSCOREExchangePublication = func() { <-processed }
	done := p.postInFlight([]byte("x"))
	<-started
	released := &returnsFromCheck{from: 2}
	late := p.cc.AcquireMessage(observationinstance.WithExchange(context.Background(), released))
	late.SetMessage(message.Message{Code: codes.Continue, Token: p.token, Options: block1Options(t, 0)})
	p.cc.ProcessReceivedMessageWithHandler(late, p.cc.handle)
	close(processed)
	_, exchange := p.request(t)
	msg, err := p.lateResponse(exchange, "own", nil)
	require.NoError(t, err)
	p.cc.ProcessReceivedMessage(msg)
	requireOwnResult(t, done)
}

// newTCPOSCOREHoldingBlockwisePeer is newTCPOSCOREBlockwisePeer whose
// received messages are verified and then sent to held, instead of dispatched,
// while hold is set.
func newTCPOSCOREHoldingBlockwisePeer(t *testing.T) (p *tcpOSCOREObservePeer, handled chan string, hold *atomic.Bool, held chan *pool.Message) {
	t.Helper()
	hold = &atomic.Bool{}
	held = make(chan *pool.Message, 1)
	p, handled = newTCPOSCOREBlockwisePeer(t, func(cfg *Config) {
		cfg.ProcessReceivedMessage = func(req *pool.Message, cc *Conn, handler config.HandlerFunc[*Conn]) {
			if hold.Load() {
				held <- req
				return
			}
			cc.ProcessReceivedMessageWithHandler(req, handler)
		}
	})
	return p, handled, hold, held
}

// holdLateResponse verifies the response of lateResponse and holds it.
func (p *tcpOSCOREObservePeer) holdLateResponse(
	t *testing.T, hold *atomic.Bool, held chan *pool.Message, exchange oscore.Exchange, payload string, options message.Options,
) *pool.Message {
	t.Helper()
	msg, err := p.lateResponse(exchange, payload, options)
	require.NoError(t, err)
	hold.Store(true)
	defer hold.Store(false)
	p.cc.ProcessReceivedMessage(msg)
	select {
	case msg := <-held:
		return msg
	case <-time.After(time.Second):
		require.FailNow(t, "the response was not verified")
		return nil
	}
}

// requireHeldDoesNotAnswerLaterDo dispatches held, a verified response to an
// earlier request with payload "late", while a later Do with the token waits
// that configure, when set, changes: it reaches the handler of the connection,
// and the Do gets its own response, with options.
func (p *tcpOSCOREObservePeer) requireHeldDoesNotAnswerLaterDo(
	t *testing.T, held *pool.Message, handled chan string, configure func(req *pool.Message), options message.Options,
) {
	t.Helper()
	exchange, done := p.getInFlightWithContext(context.Background(), t, configure)
	p.cc.ProcessReceivedMessageWithHandler(held, p.cc.handle)
	select {
	case got := <-handled:
		require.Equal(t, "late", got)
	case r := <-done:
		require.NoError(t, r.err)
		requireOwnResponse(t, r.resp)
	case <-time.After(time.Second):
		require.FailNow(t, "the late response did not reach the handler of the connection")
	}
	msg, err := p.lateResponse(exchange, "own", options)
	require.NoError(t, err)
	p.cc.ProcessReceivedMessage(msg)
	requireOwnResult(t, done)
}

// requestBlock2 makes req ask for block 1 of the representation only.
func requestBlock2(t *testing.T) func(req *pool.Message) {
	t.Helper()
	block, err := blockwise.EncodeBlockOption(blockwise.SZX16, 1, false)
	require.NoError(t, err)
	return func(req *pool.Message) { req.SetOptionUint32(message.Block2, block) }
}

// The last block of a final response to the registration, verified while
// Cancel waits and dispatched once Cancel has returned, does not answer a
// later Do that reuses the token and asks for a block with the same number.
func TestTCPOSCOREHeldContinuationReplyAfterCancelDoesNotAnswerLaterDo(t *testing.T) {
	p, handled, hold, held := newTCPOSCOREHoldingBlockwisePeer(t)
	obs := p.observe(t)
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	canceled, cancelExchange, continuationExchange := p.fragmentFinalResponseWhileCancelWaits(ctx, t, obs)
	late := p.holdLateResponse(t, hold, held, continuationExchange, "late", blockNOptions(t, 1, false))
	// The entry was removed with the reply just verified, or is kept for
	// the cancellation, whose response completes Cancel.
	msg, err := p.lateResponse(cancelExchange, "canceled", nil)
	require.NoError(t, err)
	p.cc.ProcessReceivedMessage(msg)
	require.NoError(t, <-canceled)
	p.requireHeldDoesNotAnswerLaterDo(t, late, handled, requestBlock2(t), blockNOptions(t, 1, false))
}

// A response to a Do that has returned, or to the Block2 continuation of its
// response, does not answer a later Do that reuses the token.
func TestTCPOSCOREResponseOfReturnedDoDoesNotAnswerLaterDo(t *testing.T) {
	giveUp := func(t *testing.T, cancel context.CancelFunc, done chan doResult) {
		t.Helper()
		cancel()
		require.ErrorIs(t, (<-done).err, context.Canceled)
	}
	t.Run("held response", func(t *testing.T) {
		for _, tc := range []struct {
			name      string
			blockwise bool
		}{{"with block-wise", true}, {"without block-wise", false}} {
			t.Run(tc.name, func(t *testing.T) {
				p, handled, hold, held := newTCPOSCOREHoldingBlockwisePeer(t)
				p.cc.peerBlockWiseTranferEnabled.Store(tc.blockwise)
				ctx, cancel := context.WithCancel(context.Background())
				exchange, done := p.getInFlightWithContext(ctx, t, nil)
				late := p.holdLateResponse(t, hold, held, exchange, "late", nil)
				giveUp(t, cancel, done)
				p.requireHeldDoesNotAnswerLaterDo(t, late, handled, nil, nil)
			})
		}
	})
	// The exchange of the continuation is kept until it expires, so a reply
	// to it is verified also after the Do returned.
	t.Run("reply to the continuation", func(t *testing.T) {
		p, handled, hold, held := newTCPOSCOREHoldingBlockwisePeer(t)
		ctx, cancel := context.WithCancel(context.Background())
		exchange, done := p.getInFlightWithContext(ctx, t, nil)
		msg, err := p.lateResponse(exchange, "first-first-firs", block2Options(t, true))
		require.NoError(t, err)
		p.cc.ProcessReceivedMessage(msg)
		_, continuation := p.request(t)
		giveUp(t, cancel, done)
		late := p.holdLateResponse(t, hold, held, continuation, "late", blockNOptions(t, 1, false))
		p.requireHeldDoesNotAnswerLaterDo(t, late, handled, requestBlock2(t), blockNOptions(t, 1, false))
	})
}

// A Block2 response dispatched while its Do waits, which returns before
// block-wise transfer looks up the request, reaches the handler of the
// connection as received, though no request is found for it.
func TestTCPOSCOREBlockwiseResponseOfDoReturnedAfterDispatchReachesHandler(t *testing.T) {
	for _, tc := range []struct {
		name string
		num  int64
		more bool
	}{{"first block", 0, true}, {"only block", 0, false}, {"last block", 1, false}} {
		t.Run(tc.name, func(t *testing.T) {
			p, handled, hold, held := newTCPOSCOREHoldingBlockwisePeer(t)
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			exchange, done := p.getInFlightWithContext(ctx, t, nil)
			late := p.holdLateResponse(t, hold, held, exchange, "late-late-late-l", blockNOptions(t, tc.num, tc.more))
			returned := make(chan error, 1)
			// This is what handle does, with the Do returning after its check.
			p.cc.ProcessReceivedMessageWithHandler(late, func(w *responsewriter.ResponseWriter[*Conn], r *pool.Message) {
				assert.False(t, answersNoRequestInFlight(r.Context()))
				cancel()
				returned <- (<-done).err
				p.cc.blockWise.Handle(w, r, p.cc.blockwiseSZX, p.cc.Session().maxMessageSize, p.cc.RemoteAddr(), p.cc.blockwiseHandle)
			})
			select {
			case got := <-handled:
				require.Equal(t, "late-late-late-l", got)
			case <-time.After(time.Second):
				require.FailNow(t, "the released response did not reach the handler of the connection")
			}
			require.ErrorIs(t, <-returned, context.Canceled)
			p.requireNoFrame(t, "the released response was continued")
		})
	}
}

// sleepingContext is a context that is not done at its deadline: a Do with it
// does not wake up then, although its entry in block-wise transfer expires.
type sleepingContext struct {
	context.Context
	deadline time.Time
}

func (c sleepingContext) Deadline() (time.Time, bool) { return c.deadline, true }

// waitUntilExpired returns once the deadline of c has passed.
func (c sleepingContext) waitUntilExpired() {
	time.Sleep(time.Until(c.deadline) + time.Millisecond)
}

// newSleepingContext returns a sleepingContext whose deadline leaves the time
// to send a request, and the function that wakes the Do up.
func newSleepingContext(t *testing.T) (sleepingContext, context.CancelFunc) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	return sleepingContext{Context: ctx, deadline: time.Now().Add(500 * time.Millisecond)}, cancel
}

// A Do whose deadline has passed still waits until its goroutine wakes up.
// Block-wise transfer no longer has its request, so a Block2 response reaches
// the handler of the connection as received, and is not taken by the Do as
// the whole response.
func TestTCPOSCOREBlockwiseResponseToExpiredDoReachesHandler(t *testing.T) {
	for _, tc := range []struct {
		name   string
		num    int64
		more   bool
		cancel bool
	}{
		{name: "first block", more: true},
		{name: "only block"},
		{name: "last block", num: 1},
		{name: "first block of the response to a cancellation", more: true, cancel: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p, handled := newTCPOSCOREBlockwisePeer(t)
			var obs netClient.Observation
			if tc.cancel {
				obs = p.observe(t)
			}
			ctx, wakeUp := newSleepingContext(t)
			ended := make(chan error, 1)
			var exchange oscore.Exchange
			if tc.cancel {
				go func() { ended <- obs.Cancel(ctx) }()
				_, exchange = p.request(t)
			} else {
				var done chan doResult
				exchange, done = p.getInFlightWithContext(ctx, t, nil)
				go func() { ended <- (<-done).err }()
			}
			ctx.waitUntilExpired()
			msg, err := p.lateResponse(exchange, "late-late-late-l", blockNOptions(t, tc.num, tc.more))
			require.NoError(t, err)
			p.cc.ProcessReceivedMessage(msg)
			select {
			case got := <-handled:
				require.Equal(t, "late-late-late-l", got)
			case err := <-ended:
				require.FailNow(t, "the Do took a block as the whole response", "%v", err)
			case <-time.After(time.Second):
				require.FailNow(t, "the response did not reach the handler of the connection")
			}
			p.requireNoFrame(t, "the response was continued")
			wakeUp()
			require.ErrorIs(t, <-ended, context.Canceled)
		})
	}
}

// A response that needs no pairing is still taken by a Do whose deadline has
// passed, as long as the Do waits.
func TestTCPOSCOREExpiredDoTakesWholeResponse(t *testing.T) {
	p, _ := newTCPOSCOREBlockwisePeer(t)
	ctx, _ := newSleepingContext(t)
	exchange, done := p.getInFlightWithContext(ctx, t, nil)
	ctx.waitUntilExpired()
	msg, err := p.lateResponse(exchange, "own", nil)
	require.NoError(t, err)
	p.cc.ProcessReceivedMessage(msg)
	requireOwnResult(t, done)
}

// The response to a cancellation has expired only once its Do has a deadline
// that passed and its observation ended.
func TestTCPOSCOREResponseWaitExpired(t *testing.T) {
	past, future := time.Now().Add(-time.Minute), time.Now().Add(time.Minute)
	ended := &tcpOSCORERegistrationState{}
	ended.released.Store(true)
	active := &tcpOSCORERegistrationState{}
	for _, tc := range []struct {
		name string
		wait tcpOSCOREResponseWait
		want bool
	}{
		{"request", tcpOSCOREResponseWait{request: &tcpOSCOREDoWait{}, deadline: past}, true},
		{"request in time", tcpOSCOREResponseWait{request: &tcpOSCOREDoWait{}, deadline: future}, false},
		{"request without deadline", tcpOSCOREResponseWait{request: &tcpOSCOREDoWait{}}, false},
		{"cancellation", tcpOSCOREResponseWait{registration: ended, cancelWait: &tcpOSCOREDoWait{deadline: past}}, true},
		{"cancellation in time", tcpOSCOREResponseWait{registration: ended, cancelWait: &tcpOSCOREDoWait{deadline: future}}, false},
		{"cancellation of an active observation", tcpOSCOREResponseWait{registration: active, cancelWait: &tcpOSCOREDoWait{deadline: past}}, false},
		{"registration", tcpOSCOREResponseWait{registration: ended}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			require.Equal(t, tc.want, tc.wait.Expired())
		})
	}
}

// Only a response verified with the registration of an observation answers it.
func TestTCPOSCOREResponseWaitAnswersRegistration(t *testing.T) {
	registration := &tcpOSCORERegistrationState{}
	require.True(t, tcpOSCOREResponseWait{registration: registration}.AnswersRegistration())
	require.True(t, tcpOSCOREResponseWait{registration: registration, cancelWait: &tcpOSCOREDoWait{}}.AnswersRegistration())
	require.False(t, tcpOSCOREResponseWait{registration: registration, usedCancelExchange: true}.AnswersRegistration())
	require.False(t, tcpOSCOREResponseWait{request: &tcpOSCOREDoWait{}}.AnswersRegistration())
}

// dispatchBlock verifies block num of a response to exchange and dispatches it.
func (p *tcpOSCOREObservePeer) dispatchBlock(t *testing.T, exchange oscore.Exchange, payload string, num int64, more bool) {
	t.Helper()
	msg, err := p.lateResponse(exchange, payload, blockNOptions(t, num, more))
	require.NoError(t, err)
	p.cc.ProcessReceivedMessage(msg)
}

// requestBlock1 returns the exchange of the continuation that asks for block 1.
func (p *tcpOSCOREObservePeer) requestBlock1(t *testing.T) oscore.Exchange {
	t.Helper()
	return p.requestBlock(t, 1)
}

// requestBlock returns the exchange of the continuation that asks for block
// want.
func (p *tcpOSCOREObservePeer) requestBlock(t *testing.T, want int64) oscore.Exchange {
	t.Helper()
	request, exchange := p.request(t)
	block, err := request.Options.GetUint32(message.Block2)
	require.NoError(t, err, "no block was requested")
	_, num, _, err := blockwise.DecodeBlockOption(block)
	require.NoError(t, err)
	require.Equal(t, want, num)
	return exchange
}

// The final response to the registration and the response to its cancellation
// have the same token and answer the same waiting deregistration. When both
// come in Block2 blocks, with the same code and no ETag, the blocks of one are
// not added to the blocks received of the other, whichever comes first: the
// deregistration gets the response to the cancellation.
func TestTCPOSCOREBlockwiseFinalAndCancellationResponsesAreNotMixed(t *testing.T) {
	const (
		finalFirst, finalLast       = "final-final-fina", "FINAL"
		canceledFirst, canceledLast = "canceled-cancele", "CANCELED"
	)
	type state struct {
		p              *tcpOSCOREObservePeer
		hold           *atomic.Bool
		held           chan *pool.Message
		cancelExchange oscore.Exchange
	}
	for _, tc := range []struct {
		name string
		// interleave ends with the last block of the response to the
		// cancellation being requested, and returns the exchange of that
		// request.
		interleave func(t *testing.T, s state) oscore.Exchange
	}{
		{"final response first", func(t *testing.T, s state) oscore.Exchange {
			s.p.dispatchBlock(t, s.p.registration, finalFirst, 0, true)
			s.p.requestBlock1(t)
			s.p.dispatchBlock(t, s.cancelExchange, canceledFirst, 0, true)
			return s.p.requestBlock1(t)
		}},
		{"last block of the final response held", func(t *testing.T, s state) oscore.Exchange {
			s.p.dispatchBlock(t, s.p.registration, finalFirst, 0, true)
			last := s.p.holdLateResponse(t, s.hold, s.held, s.p.requestBlock1(t), finalLast, blockNOptions(t, 1, false))
			s.p.dispatchBlock(t, s.cancelExchange, canceledFirst, 0, true)
			exchange := s.p.requestBlock1(t)
			s.p.cc.ProcessReceivedMessageWithHandler(last, s.p.cc.handle)
			s.p.requireNoFrame(t, "the last block of the final response continued the response to the cancellation")
			return exchange
		}},
		{"response to the cancellation first", func(t *testing.T, s state) oscore.Exchange {
			first := s.p.holdLateResponse(t, s.hold, s.held, s.p.registration, finalFirst, blockNOptions(t, 0, true))
			s.p.dispatchBlock(t, s.cancelExchange, canceledFirst, 0, true)
			exchange := s.p.requestBlock1(t)
			s.p.cc.ProcessReceivedMessageWithHandler(first, s.p.cc.handle)
			s.p.requireNoFrame(t, "the first block of the final response continued the response to the cancellation")
			return exchange
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p, _, hold, held := newTCPOSCOREHoldingBlockwisePeer(t)
			var reported atomic.Int32
			p.cc.blockWise = blockwise.New(p.cc, time.Minute, func(error) { reported.Add(1) }, p.cc.GetObservationRequest)
			p.observe(t)
			// Cancel sends the same deregistration with Do, but does not
			// return the response.
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			cancelExchange, done := p.getInFlightWithContext(ctx, t, func(req *pool.Message) {
				req.SetToken(p.token)
				req.SetObserve(1)
			})
			exchange := tc.interleave(t, state{p: p, hold: hold, held: held, cancelExchange: cancelExchange})
			select {
			case r := <-done:
				require.FailNow(t, "the deregistration ended before its last block", "%v", r)
			default:
			}
			p.dispatchBlock(t, exchange, canceledFirst, 1, true)
			p.dispatchBlock(t, p.requestBlock(t, 2), canceledLast, 2, false)
			r := <-done
			require.NoError(t, r.err)
			defer p.cc.ReleaseMessage(r.resp)
			body, err := r.resp.ReadBody()
			require.NoError(t, err)
			require.Equal(t, canceledFirst+canceledFirst+canceledLast, string(body))
			require.Zero(t, reported.Load(), "a dropped block was reported as an error")
		})
	}
	// Cancel does not return the response, so this checks only that Cancel
	// succeeds and does not hang, not that the blocks are not mixed.
	t.Run("Cancel", func(t *testing.T) {
		p, _ := newTCPOSCOREBlockwisePeer(t)
		obs := p.observe(t)
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		canceled, cancelExchange, _ := p.fragmentFinalResponseWhileCancelWaits(ctx, t, obs)
		p.dispatchBlock(t, cancelExchange, canceledFirst, 0, true)
		p.dispatchBlock(t, p.requestBlock1(t), canceledLast, 1, false)
		require.NoError(t, <-canceled)
	})
}

// holdPublications makes each protected request that is sent from now on wait
// before it publishes its exchange. It returns the channel of the functions
// that let the waiting requests go on, in the order in which they came.
func (p *tcpOSCOREObservePeer) holdPublications() chan func() {
	waiting := make(chan func(), 4)
	p.cc.beforeOSCOREExchangePublication = func() {
		publish := make(chan struct{})
		waiting <- func() { close(publish) }
		<-publish
	}
	return waiting
}

// processHeld verifies and dispatches msg in another goroutine, and returns
// once the request sent in reply waits to publish its exchange. The returned
// function lets it go on, and returns once it is sent or refused.
func (p *tcpOSCOREObservePeer) processHeld(t *testing.T, msg *pool.Message, waiting chan func()) (publish func()) {
	t.Helper()
	processed := make(chan struct{})
	go func() {
		defer close(processed)
		p.cc.ProcessReceivedMessage(msg)
	}()
	select {
	case release := <-waiting:
		return func() {
			release()
			<-processed
		}
	case <-time.After(time.Second):
		require.FailNow(t, "no request was prepared")
		return nil
	}
}

// deregisterFunc sends the deregistration of obs, with token of p, and
// returns the function that waits until it ended and, unless the response is
// not known, checks its body.
type deregisterFunc func(ctx context.Context, t *testing.T, p *tcpOSCOREObservePeer, obs netClient.Observation) (wait func(t *testing.T, body string))

func deregisterWithDo(ctx context.Context, t *testing.T, p *tcpOSCOREObservePeer, _ netClient.Observation) func(t *testing.T, body string) {
	t.Helper()
	done := make(chan doResult, 1)
	go func() {
		req, err := p.cc.NewGetRequest(ctx, "/owned")
		if err != nil {
			done <- doResult{err: err}
			return
		}
		defer p.cc.ReleaseMessage(req)
		req.SetToken(p.token)
		req.SetObserve(1)
		resp, err := p.cc.Do(req)
		done <- doResult{resp: resp, err: err}
	}()
	return func(t *testing.T, body string) {
		t.Helper()
		r := <-done
		require.NoError(t, r.err)
		defer p.cc.ReleaseMessage(r.resp)
		got, err := r.resp.ReadBody()
		require.NoError(t, err)
		require.Equal(t, body, string(got))
	}
}

func deregisterWithCancel(ctx context.Context, t *testing.T, _ *tcpOSCOREObservePeer, obs netClient.Observation) func(t *testing.T, body string) {
	t.Helper()
	canceled := make(chan error, 1)
	go func() { canceled <- obs.Cancel(ctx) }()
	return func(t *testing.T, _ string) {
		t.Helper()
		require.NoError(t, <-canceled)
	}
}

// The continuation of the final response to the registration and that of the
// response to the deregistration are sent with the same token by two
// goroutines. In whatever order they publish their exchanges, the reply to the
// latter is verified, and completes the deregistration.
func TestTCPOSCOREFinalResponseContinuationKeepsExchangeOfCancellation(t *testing.T) {
	const (
		beforeResponse = iota
		beforeRequest1
		afterRequest1
		beforeRequest2
		afterRequest2
		afterDeregistration
	)
	for _, tc := range []struct {
		name string
		// continued is when the final response is continued.
		continued  int
		deregister deregisterFunc
	}{
		{"before the response, Do", beforeResponse, deregisterWithDo},
		{"before the response, Cancel", beforeResponse, deregisterWithCancel},
		{"before block 1 is requested, Do", beforeRequest1, deregisterWithDo},
		{"before block 1 is requested, Cancel", beforeRequest1, deregisterWithCancel},
		{"after block 1 is requested, Do", afterRequest1, deregisterWithDo},
		{"after block 1 is requested, Cancel", afterRequest1, deregisterWithCancel},
		{"before block 2 is requested, Do", beforeRequest2, deregisterWithDo},
		{"before block 2 is requested, Cancel", beforeRequest2, deregisterWithCancel},
		{"after block 2 is requested, Do", afterRequest2, deregisterWithDo},
		{"after block 2 is requested, Cancel", afterRequest2, deregisterWithCancel},
		{"after the deregistration, Do", afterDeregistration, deregisterWithDo},
		{"after the deregistration, Cancel", afterDeregistration, deregisterWithCancel},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p, _ := newTCPOSCOREBlockwisePeer(t)
			obs := p.observe(t)
			ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
			defer cancel()
			wait := tc.deregister(ctx, t, p, obs)
			_, exchange := p.request(t)

			waiting := p.holdPublications()
			late := func(exchange oscore.Exchange, payload string, num int64) *pool.Message {
				msg, err := p.lateResponse(exchange, payload, blockNOptions(t, num, true))
				require.NoError(t, err)
				return msg
			}
			publishFinal := p.processHeld(t, late(p.registration, "final-final-fina", 0), waiting)
			first := late(exchange, "canceled-cancele", 0)
			if tc.continued == beforeResponse {
				// The entry keeps the cancellation beside the exchange of
				// this request.
				publishFinal()
				p.requestBlock1(t)
			}
			reached := func(step int) {
				if tc.continued != step {
					return
				}
				before, hadExchange := p.exchange(t)
				publishFinal()
				p.requireNoFrame(t, "the final response was continued")
				current, ok := p.exchange(t)
				require.Equal(t, hadExchange, ok)
				require.Equal(t, before.exchange, current.exchange, "the continuation of the final response replaced the exchange")
			}
			publish := p.processHeld(t, first, waiting)
			reached(beforeRequest1)
			publish()
			exchange = p.requestBlock1(t)
			reached(afterRequest1)
			publish = p.processHeld(t, late(exchange, "canceled-cancele", 1), waiting)
			reached(beforeRequest2)
			publish()
			exchange = p.requestBlock(t, 2)
			reached(afterRequest2)
			p.dispatchBlock(t, exchange, "CANCELED", 2, false)
			wait(t, "canceled-cancelecanceled-canceleCANCELED")
			reached(afterDeregistration)
		})
	}
}

// observeFetch registers an observation with a FETCH request whose body is
// sent in three Block1 blocks.
func (p *tcpOSCOREObservePeer) observeFetch(t *testing.T) netClient.Observation {
	t.Helper()
	req, err := p.cc.NewFetchRequest(context.Background(), "/owned", message.TextPlain, bytes.NewReader(bytes.Repeat([]byte("x"), 40)))
	require.NoError(t, err)
	defer p.cc.ReleaseMessage(req)
	req.SetObserve(0)
	registered := make(chan error, 1)
	var obs netClient.Observation
	go func() {
		var errO error
		obs, errO = p.cc.DoObserve(req, func(*pool.Message) {})
		registered <- errO
	}()
	p.cc.ProcessReceivedMessage(p.lateContinue(t, p.uploadBlock(t, 0), 0))
	p.cc.ProcessReceivedMessage(p.lateContinue(t, p.uploadBlock(t, 1), 1))
	p.registration = p.uploadBlock(t, 2)
	p.respond(t, p.registration, codes.Content, true)
	require.NoError(t, <-registered)
	return obs
}

// As above for Cancel of a FETCH observation, which uploads the body again:
// the continuation of the final response does not replace the exchange of an
// upload block either.
func TestTCPOSCOREFinalResponseContinuationKeepsExchangeOfCancellationUpload(t *testing.T) {
	for uploaded := range int64(3) {
		t.Run(fmt.Sprintf("block %d", uploaded), func(t *testing.T) {
			p, _ := newTCPOSCOREBlockwisePeer(t)
			obs := p.observeFetch(t)
			ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
			defer cancel()
			wait := deregisterWithCancel(ctx, t, p, obs)
			exchange := p.uploadBlock(t, 0)

			waiting := p.holdPublications()
			final, err := p.lateResponse(p.registration, "final-final-fina", block2Options(t, true))
			require.NoError(t, err)
			publishFinal := p.processHeld(t, final, waiting)
			upload := func(from, to int64) {
				for num := from; num < to; num++ {
					p.processHeld(t, p.lateContinue(t, exchange, num), waiting)()
					exchange = p.uploadBlock(t, num+1)
				}
			}
			upload(0, uploaded)
			publishFinal()
			if uploaded == 0 {
				// The exchange of the first block is kept beside that of
				// the continuation, which is sent.
				p.request(t)
			}
			p.requireNoFrame(t, "the final response was continued")
			upload(uploaded, 2)
			first, err := p.lateResponse(exchange, "canceled-cancele", block2Options(t, true))
			require.NoError(t, err)
			p.processHeld(t, first, waiting)()
			_, exchange = p.request(t)
			p.dispatchBlock(t, exchange, "CANCELED", 1, false)
			wait(t, "")
		})
	}
}

// The registration sent with Do has the wait of that Do too. The final
// response to it is still continued while its deregistration waits.
func TestTCPOSCOREFinalResponseToRegistrationSentWithDoIsContinued(t *testing.T) {
	p, _ := newTCPOSCOREBlockwisePeer(t)
	registration, registered := p.getInFlightWithContext(context.Background(), t, func(req *pool.Message) {
		req.SetToken(p.token)
		req.SetObserve(0)
	})
	p.respond(t, registration, codes.Content, true)
	r := <-registered
	require.NoError(t, r.err)
	p.cc.ReleaseMessage(r.resp)
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	wait := deregisterWithDo(ctx, t, p, nil)
	p.request(t)
	p.dispatchBlock(t, registration, "final-final-fina", 0, true)
	p.dispatchBlock(t, p.requestBlock1(t), "final-final-fina", 1, true)
	p.dispatchBlock(t, p.requestBlock(t, 2), "FINAL", 2, false)
	wait(t, "final-final-finafinal-final-finaFINAL")
}

// The response to the cancellation is still verified when the continuation of
// the final response to the registration publishes its exchange between the
// lookup of the exchange that verifies the response and its commit. One whose
// cancellation was replaced meanwhile is not.
func TestTCPOSCORECancellationResponseVerifiedWhileContinuationIsPublished(t *testing.T) {
	p, _ := newTCPOSCOREBlockwisePeer(t)
	obs := p.observe(t)
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	canceled := make(chan error, 1)
	go func() { canceled <- obs.Cancel(ctx) }()
	p.request(t)
	snapshot, ok := p.exchange(t)
	require.True(t, ok)
	require.NotNil(t, snapshot.cancelContext)
	msg, err := p.lateResponse(p.registration, "final-final-fina", block2Options(t, true))
	require.NoError(t, err)
	p.cc.ProcessReceivedMessage(msg)
	p.request(t)
	current, ok := p.exchange(t)
	require.True(t, ok)
	require.NotEqual(t, snapshot.exchange, current.exchange)

	replaced := snapshot
	replaced.cancelExchange = snapshot.exchange
	require.ErrorIs(t, p.cc.updateTCPOSCOREExchangeResponse(string(p.token), replaced, true, false), oscore.ErrInvalidOSCOREMessage)
	require.NoError(t, p.cc.updateTCPOSCOREExchangeResponse(string(p.token), snapshot, true, false))
	_, ok = p.exchange(t)
	require.False(t, ok, "the response to the cancellation must end the entry")
	cancel()
	require.Error(t, <-canceled, "no response was dispatched to Cancel")
}

// onDoneContext runs onDone the first time Done is called: a block does so as
// it takes the transfer it is added to, after it was dispatched.
type onDoneContext struct {
	context.Context
	once   sync.Once
	onDone func()
}

func (c *onDoneContext) Done() <-chan struct{} {
	c.once.Do(c.onDone)
	return c.Context.Done()
}

// The rest of a response with Observe to a registration sent with Do is
// fetched with a token of its own. Once the Do has returned, a reply that
// completes it is dropped, whether it is dispatched after that or is being
// assembled meanwhile: it does not reach the handler of the connection.
func TestTCPOSCORERestOfResponseToReturnedDo(t *testing.T) {
	for _, tc := range []struct {
		name            string
		whileAssembling bool
	}{{"returned before dispatch", false}, {"returned while assembling", true}} {
		t.Run(tc.name, func(t *testing.T) {
			p, handled := newTCPOSCOREBlockwisePeer(t)
			ctx, cancel := context.WithCancel(context.Background())
			exchange, done := p.getInFlightWithContext(ctx, t, func(req *pool.Message) { req.SetObserve(0) })
			block, err := blockwise.EncodeBlockOption(blockwise.SZX16, 0, true)
			require.NoError(t, err)
			options, _, err := p.notificationOptions(t).SetUint32(make([]byte, 4), message.Block2, block)
			require.NoError(t, err)
			msg, err := p.lateResponse(exchange, "first-first-firs", options)
			require.NoError(t, err)
			p.cc.ProcessReceivedMessage(msg)
			continuation, continuationExchange := p.request(t)
			require.NotEqual(t, p.token, continuation.Token)

			returned := false
			end := func() {
				cancel()
				require.ErrorIs(t, (<-done).err, context.Canceled)
				returned = true
			}
			replyContext := context.Background()
			if tc.whileAssembling {
				replyContext = &onDoneContext{Context: replyContext, onDone: end}
			} else {
				end()
			}
			response, err := p.server.ProtectResponseWithPartialIV(message.Message{
				Code: codes.Content, Token: continuation.Token, Options: blockNOptions(t, 1, false), Payload: []byte("late"),
			}, continuationExchange)
			require.NoError(t, err)
			reply := p.cc.AcquireMessage(context.Background())
			reply.SetMessage(response)
			reply.SetContext(replyContext)
			p.cc.ProcessReceivedMessage(reply)
			require.True(t, returned)
			select {
			case got := <-handled:
				require.FailNow(t, "the rest of the response was not dropped", got)
			default:
			}
		})
	}
}

// A deregistration that the application sends with a Do of its own, which ends
// without a response, leaves the observation active. The final response is
// then still fetched, also when the request for its next block is sent only
// after the Do returned, and is delivered to the observation.
func TestTCPOSCOREFinalResponseIsContinuedAfterFailedDeregistration(t *testing.T) {
	p, _ := newTCPOSCOREBlockwisePeer(t)
	received := make(chan string, 4)
	p.observeWith(t, func(n *pool.Message) {
		body, err := n.ReadBody()
		if err != nil {
			body = []byte(err.Error())
		}
		received <- string(body)
	})
	<-received
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	_, done := p.getInFlightWithContext(ctx, t, func(req *pool.Message) {
		req.SetToken(p.token)
		req.SetObserve(1)
	})
	waiting := p.holdPublications()
	first, err := p.lateResponse(p.registration, "final-final-fina", blockNOptions(t, 0, true))
	require.NoError(t, err)
	publishFinal := p.processHeld(t, first, waiting)
	cancel()
	require.ErrorIs(t, (<-done).err, context.Canceled)

	publishFinal()
	p.cc.beforeOSCOREExchangePublication = nil
	// The Do took the transfer along, so it starts again.
	p.dispatchBlock(t, p.requestBlock(t, 1), "FINAL", 1, false)
	p.dispatchBlock(t, p.requestBlock(t, 0), "final-final-fina", 0, true)
	p.dispatchBlock(t, p.requestBlock(t, 1), "FINAL", 1, false)
	select {
	case body := <-received:
		require.Equal(t, "final-final-finaFINAL", body)
	case <-time.After(time.Second):
		require.FailNow(t, "the final response was not delivered")
	}
}
