package client

import (
	"bytes"
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/plgd-dev/go-coap/v3/message"
	"github.com/plgd-dev/go-coap/v3/message/codes"
	"github.com/plgd-dev/go-coap/v3/message/pool"
	coapNet "github.com/plgd-dev/go-coap/v3/net"
	"github.com/plgd-dev/go-coap/v3/net/blockwise"
	netClient "github.com/plgd-dev/go-coap/v3/net/client"
	"github.com/plgd-dev/go-coap/v3/net/oscore"
	"github.com/plgd-dev/go-coap/v3/tcp/coder"
	"github.com/stretchr/testify/require"
)

// tcpFrameConn hands each written frame to frames.
type tcpFrameConn struct {
	*tcpClientWriteRecorder
	frames chan []byte
	// failWrite, when set, is the error of each write.
	failWrite atomic.Pointer[error]
}

func (c *tcpFrameConn) Write(p []byte) (int, error) {
	if err := c.failWrite.Load(); err != nil {
		return 0, *err
	}
	c.frames <- append([]byte(nil), p...)
	return len(p), nil
}

// tcpOSCOREObservePeer is an OSCORE server that answers the requests of cc
// with token.
type tcpOSCOREObservePeer struct {
	cc       *Conn
	server   *oscore.Context
	frames   chan []byte
	token    message.Token
	sequence uint32
	// registration is the exchange of the last registration, as the peer
	// knows it.
	registration oscore.Exchange
	// transport is the one of cc.
	transport *tcpFrameConn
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
	p.transport = &tcpFrameConn{
		tcpClientWriteRecorder: &tcpClientWriteRecorder{},
		frames:                 p.frames,
	}
	p.cc = NewConnWithOpts(coapNet.NewConn(p.transport), &cfg)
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
	require.NotContains(t, p.cc.oscoreExchanges, key)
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
