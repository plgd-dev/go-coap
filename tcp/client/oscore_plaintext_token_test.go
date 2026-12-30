package client

import (
	"bytes"
	"context"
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
	return newTCPPlaintextTokenConnWithAllowlist(t, errorsFunc, oscore.IsWellKnownEDHOC)
}

func newTCPPlaintextTokenConnWithAllowlist(t *testing.T, errorsFunc func(error), allowlist func(message.Message) bool) (*Conn, chan []byte) {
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
		PlaintextAllowlist: allowlist,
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

// TestTCPPlaintextResponseNeedsPlaintextRequest: with PlaintextDisabled, a
// plaintext response is accepted only for a request that the
// PlaintextAllowlist let go in plaintext, while its response is awaited.
func TestTCPPlaintextResponseNeedsPlaintextRequest(t *testing.T) {
	token := message.Token{0x71}
	refused := func(t *testing.T, cc *Conn) {
		t.Helper()
		require.ErrorIs(t, tcpUnprotectedResponse(cc, codes.Changed, token), oscore.ErrOSCORERequired)
	}
	t.Run("no request", func(t *testing.T) {
		refused(t, newTCPPlaintextTokenConn(t))
	})
	t.Run("another token", func(t *testing.T) {
		cc := newTCPPlaintextTokenConn(t)
		require.NoError(t, writeTCPPlaintextRequest(t, cc, message.Token{0x72}))
		refused(t, cc)
	})
	t.Run("a protected request took the token", func(t *testing.T) {
		cc := newTCPPlaintextTokenConn(t)
		require.NoError(t, writeTCPPlaintextRequest(t, cc, token))
		writeTCPRequest(t, cc, token)
		refused(t, cc)
		require.Empty(t, cc.oscorePlaintextRequests)
	})
	t.Run("expired", func(t *testing.T) {
		cc := newTCPPlaintextTokenConn(t)
		now := time.Now()
		cc.oscoreNow = func() time.Time { return now }
		require.NoError(t, writeTCPPlaintextRequest(t, cc, token))
		now = now.Add(time.Hour)
		refused(t, cc)
		cc.CheckExpirations(now)
		require.Empty(t, cc.oscorePlaintextRequests)
	})
	t.Run("answered", func(t *testing.T) {
		cc := newTCPPlaintextTokenConn(t)
		require.NoError(t, writeTCPPlaintextRequest(t, cc, token))
		require.NoError(t, tcpUnprotectedResponse(cc, codes.Changed, token))
		refused(t, cc)
		require.Empty(t, cc.oscorePlaintextRequests)
	})
	t.Run("its Do", func(t *testing.T) {
		cc := newTCPPlaintextTokenConn(t)
		now := time.Now()
		cc.oscoreNow = func() time.Time { return now }
		req := newTCPRequest(t, cc, codes.POST, "/.well-known/edhoc", token)
		consumer := &tcpOSCOREDoConsumer{conn: cc}
		req.SetContext(context.WithValue(req.Context(), tcpOSCOREDoConsumerKey{}, consumer))
		require.NoError(t, cc.writeMessage(req))
		now = now.Add(time.Hour)
		cc.CheckExpirations(now)
		require.NoError(t, tcpUnprotectedResponse(cc, codes.Changed, token), "the Do still waits")
		// The continuation of the response is awaited by the Do too, also
		// when the write of another one fails.
		recordTCPPlaintextContinuation(t, cc, token, true)
		recordTCPPlaintextContinuation(t, cc, token, false)
		now = now.Add(time.Hour)
		cc.CheckExpirations(now)
		require.NoError(t, tcpUnprotectedResponse(cc, codes.Changed, token), "the Do still waits")
		// The Do no longer waits before its token is released.
		consumer.returned.Store(true)
		refused(t, cc)
		cc.releaseTCPOSCOREDoConsumer(consumer)
		refused(t, cc)
	})
}

// recordTCPPlaintextContinuation records a block-wise continuation of a response
// as writePlaintextRequest does, without the context of the request that the
// response answers, as sent or not.
func recordTCPPlaintextContinuation(t *testing.T, cc *Conn, token message.Token, sent bool) {
	t.Helper()
	unsent := cc.recordTCPPlaintextRequest(newTCPRequest(t, cc, codes.GET, "/resource", token), oscore.ExchangeTrackerKey(token), true)
	if !sent {
		cc.oscoreMu.Lock()
		defer cc.oscoreMu.Unlock()
		unsent()
	}
}

// TestTCPPlaintextDoAwaitsLaterBlocks: with PlaintextDisabled, a Do in plaintext
// waits for each Block2 block of its response as long as for the first one, and
// no response with its token is accepted once it has returned.
func TestTCPPlaintextDoAwaitsLaterBlocks(t *testing.T) {
	cc, frames := newTCPPlaintextTokenConnWithFrames(t, func(error) {})
	var elapsed atomic.Int64
	start := time.Now()
	cc.oscoreNow = func() time.Time { return start.Add(time.Duration(elapsed.Load())) }
	cc.blockwiseSZX = blockwise.SZX16
	cc.peerBlockWiseTranferEnabled.Store(true)
	cc.blockWise = blockwise.New(cc, time.Minute, func(error) {}, cc.GetObservationRequest)
	token := message.Token{0x7a}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	req := newTCPRequest(t, cc, codes.POST, "/.well-known/edhoc", token)
	req.SetContext(ctx)
	type result struct {
		body []byte
		err  error
	}
	done := make(chan result, 1)
	go func() {
		resp, err := cc.Do(req)
		if err != nil {
			done <- result{err: err}
			return
		}
		defer cc.ReleaseMessage(resp)
		body, err := resp.ReadBody()
		done <- result{body: body, err: err}
	}()
	body := bytes.Repeat([]byte("0123456789abcdef"), 2)
	for num := range 2 {
		select {
		case <-frames:
		case <-ctx.Done():
			require.FailNow(t, "no request for the block", "%d", num)
		}
		// Only the OSCORE state ages, not the transfer.
		elapsed.Add(int64(time.Hour))
		cc.oscoreMu.Lock()
		cc.expireTCPPlaintextRequestsLocked(cc.now())
		cc.oscoreMu.Unlock()
		block, err := blockwise.EncodeBlockOption(blockwise.SZX16, int64(num), num == 0)
		require.NoError(t, err)
		resp := cc.AcquireMessage(context.Background())
		resp.SetCode(codes.Changed)
		resp.SetToken(token)
		resp.SetOptionUint32(message.Block2, block)
		resp.SetBody(bytes.NewReader(body[num*16 : (num+1)*16]))
		cc.ProcessReceivedMessage(resp)
	}
	got := <-done
	require.NoError(t, got.err)
	require.Equal(t, body, got.body)
	require.ErrorIs(t, tcpUnprotectedResponse(cc, codes.Changed, token), oscore.ErrOSCORERequired)
}

// TestTCPPlaintextObservationWithoutOwner: with PlaintextDisabled, an
// observation that WriteMessage registered in plaintext gets its notifications
// as long as they come, also after the rest of one was fetched, until a final
// response ends it.
func TestTCPPlaintextObservationWithoutOwner(t *testing.T) {
	cc, _ := newTCPPlaintextTokenConnWithAllowlist(t, func(error) {}, func(msg message.Message) bool {
		return msg.Code == codes.GET
	})
	now := time.Now()
	cc.oscoreNow = func() time.Time { return now }
	token := message.Token{0x78}
	notify := func() error {
		resp := pool.NewMessage(context.Background())
		resp.SetCode(codes.Content)
		resp.SetToken(token)
		resp.SetObserve(2)
		return cc.unprotectResponse(resp)
	}
	write := func(observe uint32) {
		req := newTCPRequest(t, cc, codes.GET, "/resource", token)
		req.SetObserve(observe)
		require.NoError(t, cc.writeMessage(req))
	}
	write(0)
	for range 2 {
		require.NoError(t, notify())
		now = now.Add(time.Hour)
		cc.CheckExpirations(now)
	}
	recordTCPPlaintextContinuation(t, cc, token, true)
	require.NoError(t, tcpUnprotectedResponse(cc, codes.Content, token), "the rest of the notification")
	now = now.Add(time.Hour)
	require.NoError(t, notify())
	require.NoError(t, tcpUnprotectedResponse(cc, codes.NotFound, token), "the final response")
	require.ErrorIs(t, notify(), oscore.ErrOSCORERequired)

	// A notification in flight does not take the place of the response to
	// the deregistration, and does not renew the wait for it.
	write(0)
	require.NoError(t, notify())
	write(1)
	require.NoError(t, notify())
	require.NoError(t, tcpUnprotectedResponse(cc, codes.Content, token))
	require.ErrorIs(t, notify(), oscore.ErrOSCORERequired)
	write(1)
	require.NoError(t, notify())
	now = now.Add(time.Hour)
	require.ErrorIs(t, notify(), oscore.ErrOSCORERequired)

	// The end of the observation ends it too.
	write(0)
	require.NoError(t, notify())
	cc.CancelObservation(token)
	require.ErrorIs(t, notify(), oscore.ErrOSCORERequired)
	require.Empty(t, cc.oscorePlaintextRequests)

	// A request that registers nothing gets one response, also one with an
	// Observe option.
	require.NoError(t, cc.writeMessage(newTCPRequest(t, cc, codes.GET, "/resource", token)))
	require.NoError(t, notify())
	require.ErrorIs(t, notify(), oscore.ErrOSCORERequired)
}

// TestTCPPlaintextResponseOfReturnedDoDoesNotAnswerLaterDo: a plaintext
// response that is received while its Do waits, but dispatched once that has
// returned, does not answer a later protected Do with the token.
func TestTCPPlaintextResponseOfReturnedDoDoesNotAnswerLaterDo(t *testing.T) {
	cc, frames := newTCPPlaintextTokenConnWithFrames(t, func(error) {})
	token := message.Token{0x7b}
	do := func(code codes.Code, path string) (context.CancelFunc, chan error) {
		ctx, cancel := context.WithCancel(context.Background())
		req := newTCPRequest(t, cc, code, path, token)
		req.SetContext(ctx)
		done := make(chan error, 1)
		go func() {
			_, err := cc.doInternal(req)
			done <- err
		}()
		<-frames
		return cancel, done
	}
	cancel, done := do(codes.POST, "/.well-known/edhoc")
	defer cancel()
	held := cc.AcquireMessage(context.Background())
	held.SetCode(codes.Changed)
	held.SetToken(token)
	require.NoError(t, cc.unprotectResponse(held))
	cancel()
	require.ErrorIs(t, <-done, context.Canceled)

	cancel, done = do(codes.GET, "/resource")
	defer cancel()
	cc.handle(responsewriter.New(cc.AcquireMessage(context.Background()), cc), held)
	select {
	case err := <-done:
		require.FailNow(t, "the later Do took the response", "%v", err)
	case <-time.After(20 * time.Millisecond):
	}
	cancel()
	require.ErrorIs(t, <-done, context.Canceled)
}

// TestTCPPlaintextResponseOfEndedObservationDoesNotAnswerLaterDo: a plaintext
// response to an Observe registration that is received while the observation
// is active, but dispatched once it has ended, does not answer a later
// protected Do with the token.
func TestTCPPlaintextResponseOfEndedObservationDoesNotAnswerLaterDo(t *testing.T) {
	for _, tt := range []struct {
		name string
		// registered tells that the registration is answered before the
		// response that is held.
		registered, observe bool
	}{
		{"later notification", true, true},
		{"final response", true, false},
		{"first notification of a registration that timed out", false, true},
		{"refusal of a registration that timed out", false, false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			cc, frames := newTCPPlaintextTokenConnWithAllowlist(t, func(error) {}, func(msg message.Message) bool {
				return msg.Code == codes.GET && msg.Options.HasOption(message.Observe)
			})
			token := message.Token{0x7c}
			response := func(observe bool) *pool.Message {
				msg := cc.AcquireMessage(context.Background())
				msg.SetCode(codes.Content)
				msg.SetToken(token)
				if observe {
					msg.SetObserve(2)
				}
				return msg
			}
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			req := newTCPRequest(t, cc, codes.GET, "/resource", token)
			req.SetContext(ctx)
			req.SetObserve(0)
			registered := make(chan error, 1)
			go func() {
				_, err := cc.doObserve(req, func(*pool.Message) {
					// Only the later Do matters here.
				})
				registered <- err
			}()
			<-frames
			if tt.registered {
				cc.ProcessReceivedMessage(response(true))
				require.NoError(t, <-registered)
			}
			held := response(tt.observe)
			require.NoError(t, cc.unprotectResponse(held))
			if tt.registered {
				require.True(t, cc.observationHandler.ForgetObservation(token))
			} else {
				cancel()
				require.ErrorIs(t, <-registered, context.Canceled)
				// The registration is ended at the server too, which keeps
				// the token until it is answered.
				<-frames
				cc.ProcessReceivedMessage(response(false))
				require.Eventually(t, func() bool { return !cc.observationHandler.Observing() }, 10*time.Second, time.Millisecond)
			}

			doCtx, cancelDo := context.WithCancel(context.Background())
			defer cancelDo()
			later := newTCPRequest(t, cc, codes.GET, "/resource", token)
			later.SetContext(doCtx)
			done := make(chan error, 1)
			go func() {
				_, err := cc.doInternal(later)
				done <- err
			}()
			<-frames
			cc.handle(responsewriter.New(cc.AcquireMessage(context.Background()), cc), held)
			select {
			case err := <-done:
				require.FailNow(t, "the later Do took the response", "%v", err)
			case <-time.After(20 * time.Millisecond):
			}
			cancelDo()
			require.ErrorIs(t, <-done, context.Canceled)
		})
	}
}

// TestTCPPlaintextFinalResponseEndsActiveObservation: a plaintext response
// without Observe reaches the active observation and ends it, also when its
// registration has the context of a Do that has returned, or when the Do of a
// deregistration has returned without its response.
func TestTCPPlaintextFinalResponseEndsActiveObservation(t *testing.T) {
	returned := &tcpOSCOREDoWait{}
	returned.returned.Store(true)
	ofReturnedDo := context.WithValue(context.Background(), tcpOSCOREDoWaitKey{}, returned)
	for _, tt := range []struct {
		name string
		// base is the parent of the context of the registration.
		base context.Context
		// failedDeregistration tells that a Do deregisters in vain first, and
		// held that the final response is received while that Do waits, but
		// dispatched later.
		failedDeregistration, held bool
	}{
		{"own context", context.Background(), false, false},
		{"context of a returned Do", ofReturnedDo, false, false},
		{"failed deregistration", context.Background(), true, false},
		{"held during a failed deregistration", context.Background(), true, true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			cc, frames := newTCPPlaintextTokenConnWithAllowlist(t, func(error) {}, func(msg message.Message) bool {
				return msg.Code == codes.GET
			})
			token := message.Token{0x7d}
			response := func(code codes.Code, observe bool) *pool.Message {
				msg := cc.AcquireMessage(context.Background())
				msg.SetCode(code)
				msg.SetToken(token)
				if observe {
					msg.SetObserve(2)
				}
				return msg
			}
			final := response(codes.NotFound, false)
			ctx, cancel := context.WithTimeout(tt.base, 10*time.Second)
			defer cancel()
			req := newTCPRequest(t, cc, codes.GET, "/resource", token)
			req.SetContext(ctx)
			req.SetObserve(0)
			received := make(chan codes.Code, 2)
			go func() {
				<-frames
				cc.ProcessReceivedMessage(response(codes.Content, true))
			}()
			_, err := cc.doObserve(req, func(msg *pool.Message) { received <- msg.Code() })
			require.NoError(t, err)
			require.Equal(t, codes.Content, <-received)

			if tt.failedDeregistration {
				doCtx, cancelDo := context.WithCancel(ctx)
				deregistration := newTCPRequest(t, cc, codes.GET, "/resource", token)
				deregistration.SetObserve(1)
				deregistration.SetContext(doCtx)
				done := make(chan error, 1)
				go func() {
					_, errDo := cc.doInternal(deregistration)
					done <- errDo
				}()
				<-frames
				if tt.held {
					require.NoError(t, cc.unprotectResponse(final))
				}
				cancelDo()
				require.ErrorIs(t, <-done, context.Canceled)
			}
			if tt.held {
				cc.handle(responsewriter.New(cc.AcquireMessage(context.Background()), cc), final)
			} else {
				cc.ProcessReceivedMessage(final)
			}
			select {
			case code := <-received:
				require.Equal(t, codes.NotFound, code)
			case <-ctx.Done():
				require.FailNow(t, "the final response was dropped")
			}
			require.Eventually(t, func() bool { return !cc.observationHandler.Observing() }, 10*time.Second, time.Millisecond)
		})
	}
}

// TestTCPPlaintextResponseToDeregistration: a plaintext response to a
// deregistration answers the Do that sent it. One to a deregistration that no
// Do sent belongs to the observation: held until that has ended, it does not
// answer a later Do.
func TestTCPPlaintextResponseToDeregistration(t *testing.T) {
	for _, sentByDo := range []bool{true, false} {
		t.Run(map[bool]string{true: "Do", false: "WriteMessage"}[sentByDo], func(t *testing.T) {
			cc, frames := newTCPPlaintextTokenConnWithAllowlist(t, func(error) {}, func(msg message.Message) bool {
				return msg.Code == codes.GET && msg.Options.HasOption(message.Observe)
			})
			token := message.Token{0x7e}
			response := func(observe bool) *pool.Message {
				msg := cc.AcquireMessage(context.Background())
				msg.SetCode(codes.Content)
				msg.SetToken(token)
				if observe {
					msg.SetObserve(2)
				}
				return msg
			}
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			request := func(observe uint32) *pool.Message {
				req := newTCPRequest(t, cc, codes.GET, "/resource", token)
				req.SetContext(ctx)
				req.SetObserve(observe)
				return req
			}
			do := func(req *pool.Message) chan error {
				done := make(chan error, 1)
				go func() {
					_, err := cc.doInternal(req)
					done <- err
				}()
				<-frames
				return done
			}
			go func() {
				<-frames
				cc.ProcessReceivedMessage(response(true))
			}()
			_, err := cc.doObserve(request(0), func(*pool.Message) {
				// Only the deregistration matters here.
			})
			require.NoError(t, err)

			if sentByDo {
				done := do(request(1))
				held := response(false)
				require.NoError(t, cc.unprotectResponse(held))
				require.False(t, observationinstance.AnswersRegistration(held.Context()))
				cc.handle(responsewriter.New(cc.AcquireMessage(context.Background()), cc), held)
				require.NoError(t, <-done)
				return
			}
			require.NoError(t, cc.writeMessage(request(1)))
			<-frames
			held := response(false)
			require.NoError(t, cc.unprotectResponse(held))
			require.True(t, cc.observationHandler.ForgetObservation(token))
			later := newTCPRequest(t, cc, codes.GET, "/resource", token)
			laterCtx, cancelLater := context.WithCancel(ctx)
			defer cancelLater()
			later.SetContext(laterCtx)
			done := do(later)
			cc.handle(responsewriter.New(cc.AcquireMessage(context.Background()), cc), held)
			select {
			case err := <-done:
				require.FailNow(t, "the later Do took the response", "%v", err)
			case <-time.After(20 * time.Millisecond):
			}
			cancelLater()
			require.ErrorIs(t, <-done, context.Canceled)
		})
	}
}

// TestTCPPlaintextResponseToRegistrationSentWhileDoWaits: a plaintext response
// to a registration that has the context of a waiting Do reaches the
// observation, also when that Do returns before the response is dispatched.
func TestTCPPlaintextResponseToRegistrationSentWhileDoWaits(t *testing.T) {
	cc, frames := newTCPPlaintextTokenConnWithAllowlist(t, func(error) {}, func(msg message.Message) bool {
		return msg.Code == codes.GET
	})
	token := message.Token{0x7f}
	wait := &tcpOSCOREDoWait{}
	ctx, cancel := context.WithTimeout(context.WithValue(context.Background(), tcpOSCOREDoWaitKey{}, wait), 10*time.Second)
	defer cancel()
	req := newTCPRequest(t, cc, codes.GET, "/resource", token)
	req.SetContext(ctx)
	req.SetObserve(0)
	registered := make(chan error, 1)
	go func() {
		_, err := cc.doObserve(req, func(*pool.Message) {
			// Only the result of the registration matters here.
		})
		registered <- err
	}()
	<-frames
	held := cc.AcquireMessage(context.Background())
	held.SetCode(codes.NotFound)
	held.SetToken(token)
	require.NoError(t, cc.unprotectResponse(held))
	wait.returned.Store(true)
	cc.handle(responsewriter.New(cc.AcquireMessage(context.Background()), cc), held)
	require.ErrorContains(t, <-registered, "NotFound")
}

// TestTCPPlaintextRequestAfterFailedCancel: once a Cancel has returned without
// a response, or with an unprotected error, the token of its observation is
// free for a plaintext request, also when the final response came meanwhile.
func TestTCPPlaintextRequestAfterFailedCancel(t *testing.T) {
	for _, tt := range []struct {
		name string
		// continued tells that the rest of the final response is fetched
		// while Cancel waits.
		final, rejected, continued bool
	}{
		{name: "timed out"},
		{name: "unprotected error", rejected: true},
		{name: "final response, then timed out", final: true},
		{name: "rest of the final response requested, then timed out", continued: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			cc, frames := newTCPPlaintextTokenConnWithFrames(t, func(error) {})
			token := message.Token{0x79}
			key := oscore.ExchangeTrackerKey(token)
			registration := newTCPRequest(t, cc, codes.GET, "/resource", token)
			registration.SetObserve(0)
			require.NoError(t, cc.writeMessage(registration))
			<-frames
			registered, ok := cc.oscoreExchangeForResponse(key)
			require.True(t, ok)
			require.NoError(t, cc.updateTCPOSCOREExchangeResponse(key, registered, false, true))
			if !tt.final {
				cc.CancelObservationInstance(token, nil)
			}

			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			req := newTCPRequest(t, cc, codes.GET, "/resource", token)
			req.SetObserve(1)
			req.SetContext(ctx)
			done := make(chan error, 1)
			go func() {
				_, err := cc.doInternal(req)
				done <- err
			}()
			<-frames
			if tt.final {
				current, ok := cc.oscoreExchangeForResponse(key)
				require.True(t, ok)
				require.NoError(t, cc.updateTCPOSCOREExchangeResponse(key, current, false, false))
			}
			if tt.continued {
				current, ok := cc.oscoreExchangeForResponse(key)
				require.True(t, ok)
				_, securityContext, exchange, err := cc.oscoreProcessor.ProtectRequestWithContext(message.Message{Code: codes.GET, Token: token})
				require.NoError(t, err)
				cc.oscoreMu.Lock()
				next, _ := cc.withTCPOSCORECancellationLocked(registration, tcpOSCOREExchange{
					context: securityContext, exchange: exchange, expires: cc.oscoreExpiry(),
				}, current, true, false, true)
				cc.oscoreExchanges[key] = next
				cc.oscoreRequiredResponses.Add(key, exchange, cc.oscoreExpiry())
				cc.oscoreMu.Unlock()
			}
			require.ErrorIs(t, writeTCPPlaintextRequest(t, cc, token), oscore.ErrTokenInUse, "the cancellation is awaited")
			if tt.rejected {
				require.NoError(t, tcpUnprotectedResponse(cc, codes.Unauthorized, token))
			}
			cancel()
			require.ErrorIs(t, <-done, context.Canceled)
			require.NoError(t, writeTCPPlaintextRequest(t, cc, token))
			require.NoError(t, tcpUnprotectedResponse(cc, codes.Changed, token))
		})
	}
}

// TestTCPPlaintextRequestSupersedesReleasedObservation: the exchange of an
// ended observation is kept for late responses, which does not keep the token
// from a plaintext request, unless an Observe cancellation awaits its response.
func TestTCPPlaintextRequestSupersedesReleasedObservation(t *testing.T) {
	for _, canceling := range []bool{false, true} {
		t.Run(fmt.Sprintf("cancellation pending %v", canceling), func(t *testing.T) {
			cc := newTCPPlaintextTokenConn(t)
			token := message.Token{0x73}
			for _, observe := range []uint32{0, 1} {
				if observe == 1 && !canceling {
					break
				}
				req := newTCPRequest(t, cc, codes.GET, "/resource", token)
				req.SetObserve(observe)
				require.NoError(t, cc.writeMessage(req))
			}
			cc.CancelObservationInstance(token, nil)
			// The rest of a response to the registration is requested.
			key := oscore.ExchangeTrackerKey(token)
			cc.oscoreMu.Lock()
			cc.oscoreRequiredResponses.Add(key, cc.oscoreExchanges[key].exchange, cc.oscoreExpiry())
			cc.oscoreMu.Unlock()
			err := writeTCPPlaintextRequest(t, cc, token)
			if canceling {
				require.ErrorIs(t, err, oscore.ErrTokenInUse)
				return
			}
			require.NoError(t, err)
			require.NoError(t, tcpUnprotectedResponse(cc, codes.Changed, token))
		})
	}
}

// TestTCPPlaintextRequestAfterDoEnded: a plaintext request whose context
// derives from that of a Do that has ended is not awaited by that Do, but its
// response is still accepted. The response to one that was not written is not.
func TestTCPPlaintextRequestAfterDoEnded(t *testing.T) {
	cc := newTCPPlaintextTokenConn(t)
	token := message.Token{0x74}
	consumer := &tcpOSCOREDoConsumer{conn: cc}
	// The Do has returned, but not yet released its tokens.
	consumer.returned.Store(true)
	req := newTCPRequest(t, cc, codes.POST, "/.well-known/edhoc", token)
	req.SetContext(context.WithValue(req.Context(), tcpOSCOREDoConsumerKey{}, consumer))
	require.NoError(t, cc.writeMessage(req))
	require.NoError(t, tcpUnprotectedResponse(cc, codes.Changed, token))

	canceled, cancel := context.WithCancel(context.Background())
	cancel()
	notWritten := message.Token{0x75}
	req = newTCPRequest(t, cc, codes.POST, "/.well-known/edhoc", notWritten)
	req.SetContext(canceled)
	require.Error(t, cc.writeMessage(req))
	require.ErrorIs(t, tcpUnprotectedResponse(cc, codes.Changed, notWritten), oscore.ErrOSCORERequired)
}

// TestTCPPlaintextRequestSupersedesAnsweredRegistration: a registration that
// got its final response is kept only for the response to its Observe
// cancellation, so the token is free once that has expired.
func TestTCPPlaintextRequestSupersedesAnsweredRegistration(t *testing.T) {
	cc := newTCPPlaintextTokenConn(t)
	now := time.Now()
	cc.oscoreNow = func() time.Time { return now }
	token := message.Token{0x76}
	key := oscore.ExchangeTrackerKey(token)
	for _, observe := range []uint32{0, 1} {
		req := newTCPRequest(t, cc, codes.GET, "/resource", token)
		req.SetObserve(observe)
		require.NoError(t, cc.writeMessage(req))
	}
	current, ok := cc.oscoreExchangeForResponse(key)
	require.True(t, ok)
	require.NoError(t, cc.updateTCPOSCOREExchangeResponse(key, current, false, false))
	require.ErrorIs(t, writeTCPPlaintextRequest(t, cc, token), oscore.ErrTokenInUse)

	current = cc.oscoreExchanges[key]
	current.cancelExpires = now
	current.expires = now.Add(time.Hour)
	cc.oscoreExchanges[key] = current
	cc.oscoreRequiredResponses.RemoveToken(key)
	require.NoError(t, writeTCPPlaintextRequest(t, cc, token))
}

// TestTCPPlaintextNotificationNeedsObservation: with PlaintextDisabled, the
// notifications of an observation that the PlaintextAllowlist let register in
// plaintext are accepted until it ends, also after its registration expired.
func TestTCPPlaintextNotificationNeedsObservation(t *testing.T) {
	cc, frames := newTCPPlaintextTokenConnWithAllowlist(t, func(error) {}, func(msg message.Message) bool {
		return msg.Code == codes.GET
	})
	now := time.Now()
	cc.oscoreNow = func() time.Time { return now }
	token := message.Token{0x77}
	notify := func(observe uint32) {
		msg := cc.AcquireMessage(context.Background())
		msg.SetCode(codes.Content)
		msg.SetToken(token)
		msg.SetObserve(observe)
		cc.ProcessReceivedMessage(msg)
	}
	answered := make(chan struct{})
	go func() {
		defer close(answered)
		<-frames
		notify(2)
	}()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	req := newTCPRequest(t, cc, codes.GET, "/resource", token)
	req.SetContext(ctx)
	req.SetObserve(0)
	var notifications atomic.Int32
	_, err := cc.doObserve(req, func(*pool.Message) { notifications.Add(1) })
	require.NoError(t, err)
	<-answered

	now = now.Add(time.Hour)
	cc.CheckExpirations(now)
	require.Contains(t, cc.oscorePlaintextRequests, oscore.ExchangeTrackerKey(token))
	received := notifications.Load()
	notify(3)
	require.Eventually(t, func() bool { return notifications.Load() == received+1 }, 10*time.Second, time.Millisecond)

	// A deregistration that fails leaves the observation active.
	failed, cancelDo := context.WithCancel(context.Background())
	deregistration := newTCPRequest(t, cc, codes.GET, "/resource", token)
	deregistration.SetObserve(1)
	deregistration.SetContext(failed)
	done := make(chan error, 1)
	go func() {
		_, failedErr := cc.doInternal(deregistration)
		done <- failedErr
	}()
	<-frames
	cancelDo()
	require.ErrorIs(t, <-done, context.Canceled)
	notify(4)
	require.Eventually(t, func() bool { return notifications.Load() == received+2 }, 10*time.Second, time.Millisecond)

	require.True(t, cc.observationHandler.ForgetObservation(token))
	require.ErrorIs(t, tcpUnprotectedResponse(cc, codes.Content, token), oscore.ErrOSCORERequired)
	cc.CheckExpirations(now)
	require.Empty(t, cc.oscorePlaintextRequests)

	// The end of the observation counts, not the time since it registered.
	go func() {
		<-frames
		notify(5)
	}()
	req = newTCPRequest(t, cc, codes.GET, "/resource", token)
	req.SetContext(ctx)
	req.SetObserve(0)
	_, err = cc.doObserve(req, func(*pool.Message) {
		// Only the registration matters here.
	})
	require.NoError(t, err)
	require.True(t, cc.observationHandler.ForgetObservation(token))
	require.ErrorIs(t, tcpUnprotectedResponse(cc, codes.Content, token), oscore.ErrOSCORERequired)
}
