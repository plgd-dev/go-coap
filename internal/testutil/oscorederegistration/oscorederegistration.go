// Package oscorederegistration tests how a client protects the deregistration
// of an observation that it registered over OSCORE, against a server of the
// transport under test.
package oscorederegistration

import (
	"bytes"
	"context"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/plgd-dev/go-coap/v3/message"
	"github.com/plgd-dev/go-coap/v3/message/codes"
	"github.com/plgd-dev/go-coap/v3/message/pool"
	netClient "github.com/plgd-dev/go-coap/v3/net/client"
	"github.com/plgd-dev/go-coap/v3/net/oscore"
	"github.com/plgd-dev/go-coap/v3/net/responsewriter"
	"github.com/stretchr/testify/require"
)

const (
	// plaintext stands for the context of a message without OSCORE.
	plaintext = "plaintext"
	contextA  = "ca"
	contextB  = "cb"

	timeout = 5 * time.Second
)

// Conn is the client connection under test.
type Conn interface {
	AcquireMessage(ctx context.Context) *pool.Message
	ReleaseMessage(m *pool.Message)
	WriteMessage(m *pool.Message) error
	DoObserve(req *pool.Message, observeFunc func(*pool.Message)) (netClient.Observation, error)
}

// Transport starts a server with the processor that passes the requests it
// receives to peer.Monitor and handles them with Handle, and returns a client
// connection to it with the other processor.
type Transport func(t *testing.T, peer *Peer, server, client *oscore.Processor) Conn

// Peer records the requests that the server receives.
type Peer struct {
	// silent makes the server leave registrations unanswered.
	silent bool
	// response is the body of the response to a deregistration.
	response []byte

	mutex sync.Mutex
	// wire holds, for each message of a request, the Sender ID of the client
	// that protected it, or plaintext.
	wire []string
	// deregistrations holds the same for each complete deregistration.
	deregistrations []string
	bodies          [][]byte
}

// Monitor records req. A request sent in Outer Block-wise blocks is still
// protected, and any other one was unprotected before.
func (p *Peer) Monitor(req *pool.Message) {
	if !codes.IsRequestClassCode(req.Code()) {
		return
	}
	sender := senderOf(req)
	if value, err := req.Options().GetBytes(message.OSCORE); err == nil {
		sender = "invalid"
		if option, errU := oscore.UnmarshalOption(value); errU == nil {
			sender = string(option.SenderID)
		}
	}
	p.mutex.Lock()
	defer p.mutex.Unlock()
	p.wire = append(p.wire, sender)
}

// senderOf returns the Sender ID of the client that protected req, which the
// server has unprotected, or plaintext.
func senderOf(req *pool.Message) string {
	if info, _ := oscore.RequestInfoFromContext(req.Context()); info.Protected {
		return string(info.RecipientID)
	}
	return plaintext
}

// Handle answers registrations and deregistrations.
func Handle[C responsewriter.Client](t *testing.T, p *Peer, w *responsewriter.ResponseWriter[C], req *pool.Message) {
	observe, err := req.Observe()
	if err != nil {
		t.Errorf("request without Observe reached the handler: %v", err)
		return
	}
	if observe == 0 {
		if p.silent {
			return
		}
		if err = w.SetResponse(codes.Content, message.TextPlain, bytes.NewReader([]byte("state"))); err != nil {
			t.Errorf("set response: %v", err)
		}
		w.Message().SetObserve(2)
		return
	}
	body, err := req.ReadBody()
	if err != nil {
		t.Errorf("read deregistration: %v", err)
	}
	sender := senderOf(req)
	p.mutex.Lock()
	p.deregistrations = append(p.deregistrations, sender)
	p.bodies = append(p.bodies, bytes.Clone(body))
	p.mutex.Unlock()
	if err = w.SetResponse(codes.Content, message.TextPlain, bytes.NewReader(p.response)); err != nil {
		t.Errorf("set response: %v", err)
	}
}

func (p *Peer) received() []string {
	p.mutex.Lock()
	defer p.mutex.Unlock()
	return slices.Clone(p.wire)
}

// policy is how the client protects requests that it does not bind to a
// context.
type policy struct {
	mutex sync.Mutex
	// registration and other are the contexts that the selector returns for a
	// registration and for any other request.
	registration, other *oscore.Context
	// plaintext is the allowlist, or nil.
	plaintext func(registration bool) bool
}

func isRegistration(request message.Message) bool {
	observe, err := request.Options.Observe()
	return err == nil && observe == 0
}

func (p *policy) selectContext(request message.Message, _ []*oscore.Context) (*oscore.Context, error) {
	p.mutex.Lock()
	defer p.mutex.Unlock()
	if isRegistration(request) {
		return p.registration, nil
	}
	return p.other, nil
}

func (p *policy) allowPlaintext(request message.Message) bool {
	p.mutex.Lock()
	defer p.mutex.Unlock()
	return p.plaintext != nil && p.plaintext(isRegistration(request))
}

type fixture struct {
	peer      *Peer
	policy    *policy
	processor *oscore.Processor
	conn      Conn
	a, b      *oscore.Context
	cfg       Config
}

func newContextPair(t *testing.T, clientID, serverID string) (client, server *oscore.Context) {
	t.Helper()
	newContext := func(senderID, recipientID string) *oscore.Context {
		c, err := oscore.NewContext(oscore.ContextConfig{
			UnsafeVolatileSenderSequence: true,
			AcceptReplayStateLoss:        true,
			MasterSecret:                 []byte("OSCORE deregistration"),
			SenderID:                     []byte(senderID),
			RecipientID:                  []byte(recipientID),
		})
		require.NoError(t, err)
		return c
	}
	return newContext(clientID, serverID), newContext(serverID, clientID)
}

func newFixture(t *testing.T, cfg Config, silent bool) *fixture {
	t.Helper()
	clientA, serverA := newContextPair(t, contextA, "sa")
	clientB, serverB := newContextPair(t, contextB, "sb")
	server, err := oscore.NewProcessor(oscore.ProcessorConfig{
		Contexts:        []*oscore.Context{serverA, serverB},
		PlaintextPolicy: oscore.PlaintextAllowed,
	})
	require.NoError(t, err)
	f := &fixture{
		peer:   &Peer{silent: silent, response: cfg.Response},
		policy: &policy{registration: clientA, other: clientA},
		a:      clientA,
		b:      clientB,
		cfg:    cfg,
	}
	f.processor, err = oscore.NewProcessor(oscore.ProcessorConfig{
		Contexts:                []*oscore.Context{clientA, clientB},
		OutgoingContextSelector: f.policy.selectContext,
		PlaintextAllowlist:      f.policy.allowPlaintext,
	})
	require.NoError(t, err)
	f.conn = cfg.Start(t, f.peer, server, f.processor)
	return f
}

// newRegistration returns a registration: a GET, or a FETCH when
// the fixture has a body.
func (f *fixture) newRegistration(ctx context.Context, t *testing.T) *pool.Message {
	t.Helper()
	req := f.conn.AcquireMessage(ctx)
	req.SetType(message.Confirmable)
	req.SetCode(codes.GET)
	req.SetToken(message.Token("observed"))
	require.NoError(t, req.SetPath("/observed"))
	req.SetObserve(0)
	if len(f.cfg.Body) > 0 {
		req.SetCode(codes.FETCH)
		req.SetContentFormat(message.AppOctets)
		req.SetBody(bytes.NewReader(f.cfg.Body))
	}
	return req
}

func (f *fixture) observe(ctx context.Context, t *testing.T) (netClient.Observation, error) {
	t.Helper()
	req := f.newRegistration(ctx, t)
	defer f.conn.ReleaseMessage(req)
	return f.conn.DoObserve(req, func(*pool.Message) {
		// The tests check what the server receives, not the notifications.
	})
}

// requireDeregistered requires one complete deregistration from sender, and
// that every message since the first n ones is from sender too.
func (f *fixture) requireDeregistered(t *testing.T, n int, sender string) {
	t.Helper()
	p := f.peer
	complete := func() bool {
		p.mutex.Lock()
		defer p.mutex.Unlock()
		return len(p.deregistrations) > 0 && len(p.wire)-n >= f.cfg.Messages
	}
	require.Eventually(t, complete, timeout, 5*time.Millisecond, "the server got no complete deregistration")
	p.mutex.Lock()
	defer p.mutex.Unlock()
	require.Equal(t, []string{sender}, p.deregistrations)
	require.True(t, bytes.Equal(f.cfg.Body, p.bodies[0]), "body of the deregistration")
	require.Equal(t, slices.Repeat([]string{sender}, len(p.wire)-n), p.wire[n:])
}

func acceptOnlyDeregistration(registration bool) bool { return !registration }

// Config configures Run.
type Config struct {
	// Body is the body of the registration, a FETCH, or empty for a GET.
	Body []byte
	// Response is the body of the response to a deregistration.
	Response []byte
	// Messages is the least number of messages that a deregistration is sent
	// in, with those that request the rest of the response.
	Messages int
	Start    Transport
}

// Run tests the deregistration of an observation.
func Run(t *testing.T, cfg Config) {
	for _, automatic := range []bool{false, true} {
		name := "cancel"
		if automatic {
			name = "automatic"
		}
		// The registration is protected with context A.
		for _, test := range []struct {
			name      string
			configure func(*fixture)
		}{
			{name: "selector returns another context", configure: func(f *fixture) { f.policy.other = f.b }},
			{name: "allowlist accepts the deregistration", configure: func(f *fixture) { f.policy.plaintext = acceptOnlyDeregistration }},
		} {
			t.Run(name+"/"+test.name, func(t *testing.T) {
				f := newFixture(t, cfg, automatic)
				test.configure(f)
				f.testDeregistration(t, automatic, contextA)
			})
		}
	}
	t.Run("removed context", func(t *testing.T) { testRemovedContext(t, newFixture(t, cfg, false)) })
	t.Run("refreshed registration", func(t *testing.T) { testRefresh(t, newFixture(t, cfg, false)) })
	t.Run("unsent refresh", func(t *testing.T) { testUnsentRefresh(t, newFixture(t, cfg, false), contextA) })
	t.Run("unsent protected refresh of a plaintext registration", func(t *testing.T) {
		f := newFixture(t, cfg, false)
		f.policy.plaintext = func(bool) bool { return true }
		testUnsentRefresh(t, f, plaintext)
	})
	t.Run("plaintext registration", func(t *testing.T) {
		f := newFixture(t, cfg, false)
		f.policy.plaintext = func(bool) bool { return true }
		f.testDeregistration(t, false, plaintext)
	})
	t.Run("plaintext registration whose deregistration the allowlist refuses", func(t *testing.T) {
		f := newFixture(t, cfg, false)
		f.policy.plaintext = func(registration bool) bool { return registration }
		f.policy.other = f.b
		f.testDeregistration(t, false, contextB)
	})
}

func (f *fixture) testDeregistration(t *testing.T, automatic bool, sender string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	if automatic {
		registrationCtx, cancelRegistration := context.WithTimeout(ctx, 300*time.Millisecond)
		defer cancelRegistration()
		_, err := f.observe(registrationCtx, t)
		require.ErrorIs(t, err, context.DeadlineExceeded)
		f.requireDeregistered(t, 0, sender)
		return
	}
	obs, err := f.observe(ctx, t)
	require.NoError(t, err)
	n := len(f.peer.received())
	require.NoError(t, obs.Cancel(ctx))
	f.requireDeregistered(t, n, sender)
}

// Without the context of the registration, nothing is sent, although another
// context is live and the allowlist accepts the deregistration, and the
// observation ends locally. Cancel can be repeated once the context is back.
func testRemovedContext(t *testing.T, f *fixture) {
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	obs, err := f.observe(ctx, t)
	require.NoError(t, err)
	n := len(f.peer.received())
	f.policy.mutex.Lock()
	f.policy.other = f.b
	f.policy.plaintext = acceptOnlyDeregistration
	f.policy.mutex.Unlock()
	require.NoError(t, f.processor.RemoveContextInstance(f.a))
	for range 2 {
		require.ErrorIs(t, obs.Cancel(ctx), oscore.ErrNoSecurityContext)
		require.True(t, obs.Canceled())
	}
	time.Sleep(50 * time.Millisecond)
	require.Len(t, f.peer.received(), n, "a message was sent")
	require.NoError(t, f.processor.AddContext(f.a))
	require.NoError(t, obs.Cancel(ctx))
	f.requireDeregistered(t, n, contextA)
}

// refresh sends the registration again with the token of the observation (RFC
// 7641 section 3.3.1), protected with context B.
func (f *fixture) refresh(ctx context.Context, t *testing.T) error {
	t.Helper()
	f.policy.mutex.Lock()
	f.policy.registration = f.b
	f.policy.mutex.Unlock()
	req := f.newRegistration(ctx, t)
	defer f.conn.ReleaseMessage(req)
	// The refresh is sent in one message.
	req.SetBody(nil)
	return f.conn.WriteMessage(req)
}

func testRefresh(t *testing.T, f *fixture) {
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	obs, err := f.observe(ctx, t)
	require.NoError(t, err)
	n := len(f.peer.received())
	require.NoError(t, f.refresh(ctx, t))
	require.Eventually(t, func() bool { return len(f.peer.received()) > n }, timeout, 5*time.Millisecond)
	require.NoError(t, obs.Cancel(ctx))
	f.requireDeregistered(t, n, contextB)
}

// The deregistration is sent as that of the registration, from sender,
// although a refresh protected with context B was tried.
func testUnsentRefresh(t *testing.T, f *fixture, sender string) {
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	obs, err := f.observe(ctx, t)
	require.NoError(t, err)
	n := len(f.peer.received())
	f.policy.mutex.Lock()
	f.policy.plaintext = acceptOnlyDeregistration
	f.policy.mutex.Unlock()
	ended, end := context.WithCancel(ctx)
	end()
	require.ErrorIs(t, f.refresh(ended, t), context.Canceled)
	require.NoError(t, obs.Cancel(ctx))
	f.requireDeregistered(t, n, sender)
}
