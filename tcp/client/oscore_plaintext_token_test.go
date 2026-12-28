package client

import (
	"bytes"
	"context"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/plgd-dev/go-coap/v3/message"
	"github.com/plgd-dev/go-coap/v3/message/codes"
	"github.com/plgd-dev/go-coap/v3/message/pool"
	coapNet "github.com/plgd-dev/go-coap/v3/net"
	"github.com/plgd-dev/go-coap/v3/net/client"
	"github.com/plgd-dev/go-coap/v3/net/oscore"
	"github.com/plgd-dev/go-coap/v3/net/responsewriter"
	"github.com/plgd-dev/go-coap/v3/tcp/coder"
	"github.com/stretchr/testify/require"
)

const tcpPlaintextTokenSecret = "TCP plaintext request reuses a token"

func newTCPPlaintextTokenConn(t *testing.T) *Conn {
	t.Helper()
	cc, _ := newTCPPlaintextTokenConnWithFrames(t, func(error) {})
	return cc
}

// newTCPPlaintextTokenConnWithFrames returns a connection whose written
// frames are handed to the returned channel, and that reports its errors to
// errorsFunc.
func newTCPPlaintextTokenConnWithFrames(t *testing.T, errorsFunc func(error)) (*Conn, chan []byte) {
	t.Helper()
	clientContext, err := oscore.NewContext(oscore.ContextConfig{
		UnsafeVolatileSenderSequence: true,
		AcceptReplayStateLoss:        true,
		MasterSecret:                 []byte(tcpPlaintextTokenSecret),
		SenderID:                     []byte("client"),
		RecipientID:                  []byte("server"),
	})
	require.NoError(t, err)
	processor, err := oscore.NewProcessor(oscore.ProcessorConfig{
		Contexts:           []*oscore.Context{clientContext},
		PlaintextAllowlist: oscore.IsWellKnownEDHOC,
	})
	require.NoError(t, err)
	cfg := DefaultConfig
	cfg.Errors = errorsFunc
	cfg.OSCORE = processor
	cfg.DisableTCPSignalMessageCSM = true
	frames := make(chan []byte, 16)
	cc := NewConnWithOpts(coapNet.NewConn(&tcpFrameConn{
		tcpClientWriteRecorder: &tcpClientWriteRecorder{},
		frames:                 frames,
	}), &cfg)
	t.Cleanup(func() { _ = cc.Close() })
	return cc, frames
}

func newTCPRequest(t *testing.T, cc *Conn, code codes.Code, path string, token message.Token) *pool.Message {
	t.Helper()
	req := cc.AcquireMessage(context.Background())
	t.Cleanup(func() { cc.ReleaseMessage(req) })
	req.SetCode(code)
	req.SetToken(token)
	require.NoError(t, req.SetPath(path))
	if code == codes.POST {
		req.SetBody(bytes.NewReader([]byte{0xf5}))
	}
	return req
}

// writeTCPRequest protects a GET of /resource with token and writes it.
func writeTCPRequest(t *testing.T, cc *Conn, token message.Token) {
	t.Helper()
	require.NoError(t, cc.writeMessage(newTCPRequest(t, cc, codes.GET, "/resource", token)))
}

func writeTCPPlaintextRequest(t *testing.T, cc *Conn, token message.Token) error {
	t.Helper()
	return cc.writeMessage(newTCPRequest(t, cc, codes.POST, "/.well-known/edhoc", token))
}

func tcpUnprotectedResponse(cc *Conn, code codes.Code, token message.Token) error {
	resp := pool.NewMessage(context.Background())
	resp.SetCode(code)
	resp.SetToken(token)
	return cc.unprotectResponse(resp)
}

// TestTCPPlaintextRequestSupersedesAnsweredExchange: a plaintext request
// that reuses the token of an earlier protected request, answered with an
// unprotected 4.01, gets its plaintext response, and a late protected
// response to the earlier request is dropped where the connection receives
// it, not delivered as the answer to the plaintext one.
func TestTCPPlaintextRequestSupersedesAnsweredExchange(t *testing.T) {
	var (
		mu       sync.Mutex
		reported []error
	)
	cc, frames := newTCPPlaintextTokenConnWithFrames(t, func(err error) {
		mu.Lock()
		defer mu.Unlock()
		reported = append(reported, err)
	})
	token := message.Token{0x61}
	writeTCPRequest(t, cc, token)
	require.ErrorIs(t, tcpUnprotectedResponse(cc, codes.Changed, token), oscore.ErrOSCORERequired)
	require.NoError(t, tcpUnprotectedResponse(cc, codes.Unauthorized, token))
	require.NoError(t, writeTCPPlaintextRequest(t, cc, token))
	require.NoError(t, tcpUnprotectedResponse(cc, codes.Changed, token))

	serverContext := newTCPPlaintextTokenServer(t)
	protected := readTCPFrame(t, frames)
	require.True(t, protected.Options.HasOption(message.OSCORE))
	_, serverExchange, err := serverContext.UnprotectRequest(protected)
	require.NoError(t, err)
	late, err := serverContext.ProtectResponse(message.Message{
		Code: codes.Content, Token: token, Payload: []byte("late"),
	}, serverExchange)
	require.NoError(t, err)
	var delivered atomic.Bool
	cc.tokenHandlerContainer.Store(string(token), func(*responsewriter.ResponseWriter[*Conn], *pool.Message) {
		delivered.Store(true)
	})
	msg := cc.AcquireMessage(context.Background())
	msg.SetMessage(late)
	cc.ProcessReceivedMessage(msg)
	require.False(t, delivered.Load(), "the late response reached the handler of the token")
	mu.Lock()
	defer mu.Unlock()
	require.Len(t, reported, 1)
	require.ErrorIs(t, reported[0], oscore.ErrNoSecurityContext)
}

// TestTCPPlaintextRequestRejectedWhileProtectedRequestOutstanding: a
// plaintext request with the token of a protected request that awaits its
// response is not sent, and the protected response is still required.
func TestTCPPlaintextRequestRejectedWhileProtectedRequestOutstanding(t *testing.T) {
	cc := newTCPPlaintextTokenConn(t)
	token := message.Token{0x63}
	writeTCPRequest(t, cc, token)
	require.ErrorIs(t, writeTCPPlaintextRequest(t, cc, token), oscore.ErrTokenInUse)
	require.ErrorIs(t, tcpUnprotectedResponse(cc, codes.Changed, token), oscore.ErrOSCORERequired)
}

// TestTCPPlaintextRequestRejectedWhileDoAwaitsResponse: the token of a
// protected request stays in use while its Do still awaits the response,
// also after an unprotected 4.01 removed its exchange and requirement before
// reaching the Do, and is free once the Do has ended.
func TestTCPPlaintextRequestRejectedWhileDoAwaitsResponse(t *testing.T) {
	cc, frames := newTCPPlaintextTokenConnWithFrames(t, func(error) {})
	token := message.Token{0x65}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	req := newTCPRequest(t, cc, codes.GET, "/resource", token)
	req.SetContext(ctx)
	done := make(chan error, 1)
	go func() {
		_, err := cc.doInternal(req)
		done <- err
	}()
	select {
	case <-frames:
	case err := <-done:
		require.FailNow(t, "the Do ended before writing its request", "%v", err)
	case <-time.After(10 * time.Second):
		require.FailNow(t, "the Do did not write its request")
	}
	require.NoError(t, tcpUnprotectedResponse(cc, codes.Unauthorized, token))
	require.ErrorIs(t, writeTCPPlaintextRequest(t, cc, token), oscore.ErrTokenInUse,
		"the Do still awaits the response")
	cancel()
	require.ErrorIs(t, <-done, context.Canceled)
	require.NoError(t, writeTCPPlaintextRequest(t, cc, token))
}

// TestTCPOSCOREDoConsumerReleasesEveryWrite: a Do that wrote several protected
// requests, or whose derived requests wrote them, releases all of their
// tokens when it ends, and only its own; a Do on another connection keeps no
// token of this one in use.
func TestTCPOSCOREDoConsumerReleasesEveryWrite(t *testing.T) {
	cc, _ := newTCPPlaintextTokenConnWithFrames(t, func(error) {})
	first, second := message.Token{0x66}, message.Token{0x67}
	do, other := &tcpOSCOREDoConsumer{conn: cc}, &tcpOSCOREDoConsumer{conn: cc}
	cc.oscoreMu.Lock()
	cc.addTCPOSCOREDoConsumerLocked(oscore.ExchangeTrackerKey(first), do)
	cc.addTCPOSCOREDoConsumerLocked(oscore.ExchangeTrackerKey(first), do)
	cc.addTCPOSCOREDoConsumerLocked(oscore.ExchangeTrackerKey(second), do)
	cc.addTCPOSCOREDoConsumerLocked(oscore.ExchangeTrackerKey(second), other)
	cc.oscoreMu.Unlock()
	require.ErrorIs(t, writeTCPPlaintextRequest(t, cc, first), oscore.ErrTokenInUse)

	cc.releaseTCPOSCOREDoConsumer(do)
	require.NoError(t, writeTCPPlaintextRequest(t, cc, first))
	require.ErrorIs(t, writeTCPPlaintextRequest(t, cc, second), oscore.ErrTokenInUse,
		"another Do still awaits a response with the token")
	cc.releaseTCPOSCOREDoConsumer(other)
	require.NoError(t, writeTCPPlaintextRequest(t, cc, second))

	// A request derived from an ended Do and written later keeps no token
	// in use.
	cc.oscoreMu.Lock()
	cc.addTCPOSCOREDoConsumerLocked(oscore.ExchangeTrackerKey(first), do)
	cc.oscoreMu.Unlock()
	require.NoError(t, writeTCPPlaintextRequest(t, cc, first))

	// A request written on this connection with the context of a Do on
	// another connection keeps no token in use: that Do releases only its
	// own connection's tokens.
	elsewhere := &tcpOSCOREDoConsumer{conn: &Conn{}}
	cc.oscoreMu.Lock()
	cc.addTCPOSCOREDoConsumerLocked(oscore.ExchangeTrackerKey(first), elsewhere)
	cc.oscoreMu.Unlock()
	require.NoError(t, writeTCPPlaintextRequest(t, cc, first))
	require.Nil(t, elsewhere.keys)
	cc.oscoreMu.Lock()
	defer cc.oscoreMu.Unlock()
	require.Empty(t, cc.oscoreDoConsumers)
}

// TestTCPOSCOREDoConsumerReleasesWriteNotSent: a protected request with the
// context of a live Do that is not sent keeps its token in use only while
// another request of that Do with the token awaits a response.
func TestTCPOSCOREDoConsumerReleasesWriteNotSent(t *testing.T) {
	cc, _ := newTCPPlaintextTokenConnWithFrames(t, func(error) {})
	token := message.Token{0x68}
	key := oscore.ExchangeTrackerKey(token)
	do := &tcpOSCOREDoConsumer{conn: cc}
	canceled, cancel := context.WithCancel(context.Background())
	cancel()
	writeNotSent := func() {
		req := newTCPRequest(t, cc, codes.GET, "/resource", token)
		req.SetContext(context.WithValue(canceled, tcpOSCOREDoConsumerKey{}, do))
		require.Error(t, cc.writeMessage(req))
	}

	writeNotSent()
	require.Empty(t, do.keys)
	require.NoError(t, writeTCPPlaintextRequest(t, cc, token))

	// Another request of the Do with the token keeps it in use.
	cc.oscoreMu.Lock()
	cc.addTCPOSCOREDoConsumerLocked(key, do)
	cc.oscoreMu.Unlock()
	writeNotSent()
	require.Equal(t, map[string]int{key: 1}, do.keys)
	require.ErrorIs(t, writeTCPPlaintextRequest(t, cc, token), oscore.ErrTokenInUse)
	cc.releaseTCPOSCOREDoConsumer(do)
	require.NoError(t, writeTCPPlaintextRequest(t, cc, token))
}

// TestTCPProtectedRequestWaitsForPlaintextWrite: while a plaintext request
// that passed the token check is being written, a protected request with
// its token is refused, so that it cannot reach the wire first.
func TestTCPProtectedRequestWaitsForPlaintextWrite(t *testing.T) {
	cc, _ := newTCPPlaintextTokenConnWithFrames(t, func(error) {})
	token := message.Token{0x69}
	key := oscore.ExchangeTrackerKey(token)
	require.NoError(t, writeTCPPlaintextRequest(t, cc, token))
	cc.oscoreMu.Lock()
	require.Empty(t, cc.oscorePlaintextWrites, "a plaintext write that returned is not counted")
	// A plaintext request with the token is being written.
	cc.oscorePlaintextWrites = map[string]int{key: 1}
	cc.oscoreMu.Unlock()

	err := cc.writeMessage(newTCPRequest(t, cc, codes.GET, "/resource", token))
	require.ErrorIs(t, err, oscore.ErrTokenInUse)
	var notSent *client.RequestNotSentError
	require.ErrorAs(t, err, &notSent)
	cc.oscoreMu.Lock()
	_, published := cc.oscoreExchanges[key]
	cc.oscoreMu.Unlock()
	require.False(t, published)
	require.NoError(t, cc.writeMessage(newTCPRequest(t, cc, codes.GET, "/resource", message.Token{0x6a})),
		"another token is not affected")

	cc.oscoreMu.Lock()
	delete(cc.oscorePlaintextWrites, key)
	cc.oscoreMu.Unlock()
	writeTCPRequest(t, cc, token)
}

// TestTCPPlaintextRequestSupersedesExpiredExchange: the token of a protected
// request whose exchange has expired may be reused.
func TestTCPPlaintextRequestSupersedesExpiredExchange(t *testing.T) {
	cc := newTCPPlaintextTokenConn(t)
	now := time.Now()
	cc.oscoreNow = func() time.Time { return now }
	token := message.Token{0x64}
	writeTCPRequest(t, cc, token)
	now = now.Add(time.Hour)
	require.NoError(t, writeTCPPlaintextRequest(t, cc, token))
	require.NoError(t, tcpUnprotectedResponse(cc, codes.Changed, token))
}

// TestTCPPlaintextRequestKeepsObservationRegistration: an Observe
// registration that has received no notification yet keeps its token.
func TestTCPPlaintextRequestKeepsObservationRegistration(t *testing.T) {
	cc := newTCPPlaintextTokenConn(t)
	token := message.Token{0x62}
	req := newTCPRequest(t, cc, codes.GET, "/resource", token)
	req.SetObserve(0)
	require.NoError(t, cc.writeMessage(req))
	require.ErrorIs(t, writeTCPPlaintextRequest(t, cc, token), oscore.ErrTokenInUse)
	require.ErrorIs(t, tcpUnprotectedResponse(cc, codes.Changed, token), oscore.ErrOSCORERequired)
}

// TestTCPPlaintextRequestSupersedesRefusedObservationRegistration: an
// Observe registration answered with an unprotected 4.01 before any
// notification is over, so a plaintext request may reuse its token.
func TestTCPPlaintextRequestSupersedesRefusedObservationRegistration(t *testing.T) {
	cc := newTCPPlaintextTokenConn(t)
	token := message.Token{0x66}
	req := newTCPRequest(t, cc, codes.GET, "/resource", token)
	req.SetObserve(0)
	require.NoError(t, cc.writeMessage(req))
	require.NoError(t, tcpUnprotectedResponse(cc, codes.Unauthorized, token))
	require.NoError(t, writeTCPPlaintextRequest(t, cc, token))
	require.NoError(t, tcpUnprotectedResponse(cc, codes.Changed, token))
}

// TestTCPPlaintextRequestRejectedWhileRequirementRetained: a requirement of
// a protected response that a live consumer retains keeps the token, also
// when its exchange is gone.
func TestTCPPlaintextRequestRejectedWhileRequirementRetained(t *testing.T) {
	cc := newTCPPlaintextTokenConn(t)
	now := time.Now()
	cc.oscoreNow = func() time.Time { return now }
	token := message.Token{0x67}
	req := newTCPRequest(t, cc, codes.GET, "/resource", token)
	require.NoError(t, cc.writeMessage(req))
	cc.retainTCPOSCOREResponseRequirement(req)
	key := string(token)
	cc.oscoreMu.Lock()
	delete(cc.oscoreExchanges, key)
	cc.oscoreMu.Unlock()
	// A retained requirement has no time limit: it keeps the token until
	// its consumer releases it.
	now = now.Add(time.Hour)
	require.ErrorIs(t, writeTCPPlaintextRequest(t, cc, token), oscore.ErrTokenInUse)
}

// TestTCPPlaintextRequestRejectedWhileExpiredExchangeRequirementRetained: an
// expired exchange whose requirement a consumer retains is kept, and keeps
// the token.
func TestTCPPlaintextRequestRejectedWhileExpiredExchangeRequirementRetained(t *testing.T) {
	cc := newTCPPlaintextTokenConn(t)
	now := time.Now()
	cc.oscoreNow = func() time.Time { return now }
	token := message.Token{0x68}
	req := newTCPRequest(t, cc, codes.GET, "/resource", token)
	require.NoError(t, cc.writeMessage(req))
	cc.retainTCPOSCOREResponseRequirement(req)
	now = now.Add(time.Hour)
	require.ErrorIs(t, writeTCPPlaintextRequest(t, cc, token), oscore.ErrTokenInUse)
	cc.oscoreMu.Lock()
	_, hasExchange := cc.oscoreExchanges[string(token)]
	cc.oscoreMu.Unlock()
	require.True(t, hasExchange, "the exchange was dropped")
}

// TestTCPPlaintextRequestKeepsActiveObservation: an observation that has
// received a protected notification keeps its token, also after an
// unprotected 4.01, which anyone on the path could send (RFC 8613, Appendix
// D.5.3).
func TestTCPPlaintextRequestKeepsActiveObservation(t *testing.T) {
	cc, frames := newTCPPlaintextTokenConnWithFrames(t, func(error) {})
	token := message.Token{0x65}
	req := newTCPRequest(t, cc, codes.GET, "/resource", token)
	req.SetObserve(0)
	require.NoError(t, cc.writeMessage(req))
	server := newTCPPlaintextTokenServer(t)
	_, exchange, err := server.UnprotectRequest(readTCPFrame(t, frames))
	require.NoError(t, err)
	options, _, err := message.Options{}.SetObserve(make([]byte, 4), 1)
	require.NoError(t, err)
	notification, err := server.ProtectResponseWithPartialIV(message.Message{
		Code: codes.Content, Token: token, Options: options, Payload: []byte("state"),
	}, exchange)
	require.NoError(t, err)
	msg := cc.AcquireMessage(context.Background())
	msg.SetMessage(notification)
	cc.ProcessReceivedMessage(msg)
	cc.oscoreMu.Lock()
	require.True(t, cc.oscoreExchanges[string(token)].activeObservation())
	cc.oscoreMu.Unlock()

	require.NoError(t, tcpUnprotectedResponse(cc, codes.Unauthorized, token))
	require.ErrorIs(t, writeTCPPlaintextRequest(t, cc, token), oscore.ErrTokenInUse)
}

func newTCPPlaintextTokenServer(t *testing.T) *oscore.Context {
	t.Helper()
	server, err := oscore.NewContext(oscore.ContextConfig{
		UnsafeVolatileSenderSequence: true,
		AcceptReplayStateLoss:        true,
		MasterSecret:                 []byte(tcpPlaintextTokenSecret),
		SenderID:                     []byte("server"),
		RecipientID:                  []byte("client"),
	})
	require.NoError(t, err)
	return server
}

// readTCPFrame returns the message of the frame that was written first.
func readTCPFrame(t *testing.T, frames chan []byte) message.Message {
	t.Helper()
	select {
	case frame := <-frames:
		msg := message.Message{Options: make(message.Options, 0, 16)}
		_, err := coder.DefaultCoder.Decode(frame, &msg)
		require.NoError(t, err)
		return msg
	default:
		require.FailNow(t, "no frame was written")
		return message.Message{}
	}
}

// TestTCPPlaintextTokenlessDoRejectedKeepsTokenlessRequests: a plaintext
// tokenless Do rejected with oscore.ErrTokenInUse while a protected tokenless
// request is outstanding sent nothing, so it does not block later tokenless
// requests; once the protected request is answered, one is sent.
func TestTCPPlaintextTokenlessDoRejectedKeepsTokenlessRequests(t *testing.T) {
	cc := newTCPPlaintextTokenConn(t)
	writeTCPRequest(t, cc, nil)
	doPlaintext := func(timeout time.Duration) error {
		ctx, cancel := context.WithTimeout(context.Background(), timeout)
		defer cancel()
		req := cc.AcquireMessage(ctx)
		defer cc.ReleaseMessage(req)
		req.SetCode(codes.POST)
		require.NoError(t, req.SetPath("/.well-known/edhoc"))
		req.SetBody(bytes.NewReader([]byte{0xf5}))
		resp, err := cc.Do(req)
		if resp != nil {
			cc.ReleaseMessage(resp)
		}
		return err
	}
	for range 2 {
		err := doPlaintext(time.Second)
		require.ErrorIs(t, err, oscore.ErrTokenInUse)
		require.NotErrorIs(t, err, client.ErrTokenlessRequestsBlocked)
	}
	require.NoError(t, tcpUnprotectedResponse(cc, codes.Unauthorized, nil))
	// Sent, it waits for its response.
	require.ErrorIs(t, doPlaintext(50*time.Millisecond), context.DeadlineExceeded)
}
