package client

import (
	"bytes"
	"context"
	"io"
	"net"
	"testing"
	"time"

	"github.com/plgd-dev/go-coap/v3/message"
	"github.com/plgd-dev/go-coap/v3/message/codes"
	"github.com/plgd-dev/go-coap/v3/message/pool"
	coapNet "github.com/plgd-dev/go-coap/v3/net"
	"github.com/plgd-dev/go-coap/v3/net/oscore"
	"github.com/plgd-dev/go-coap/v3/net/responsewriter"
	"github.com/plgd-dev/go-coap/v3/tcp/coder"
	"github.com/stretchr/testify/require"
)

// receive routes msg as the reader of the connection does: a signal is
// handled by handleSignals, any other message by ProcessReceivedMessage.
func receive(cc *Conn, msg *pool.Message) {
	if cc.handleSignals(msg) {
		cc.ReleaseMessage(msg)
		return
	}
	cc.ProcessReceivedMessage(msg)
}

// sentPingToken returns the token of the Ping that cc wrote last.
func sentPingToken(t *testing.T, transport *tcpClientWriteRecorder) message.Token {
	t.Helper()
	require.NotEmpty(t, transport.writes)
	ping := pool.NewMessage(context.Background())
	_, err := ping.UnmarshalWithDecoder(coder.DefaultCoder, transport.writes[len(transport.writes)-1])
	require.NoError(t, err)
	require.Equal(t, codes.Ping, ping.Code())
	return ping.Token()
}

// A signal (RFC 8323 section 5) is not a response to a request, whatever its
// token, so none of them, the codes 7.xx that are not assigned included, may
// take or remove the handler of a pending request. TestPongWithPendingTokenIsNotResponse
// covers the Pong.
func TestSignalDoesNotTakeRequestHandler(t *testing.T) {
	for _, code := range []codes.Code{
		codes.CSM, codes.Ping, codes.Release, codes.Abort,
		codes.Code(224), codes.Code(230), codes.Code(255),
	} {
		t.Run(code.String(), func(t *testing.T) {
			cfg := DefaultConfig
			cfg.DisableTCPSignalMessageCSM = true
			cc := NewConnWithOpts(coapNet.NewConn(&tcpClientWriteRecorder{}), &cfg)
			defer func() { require.NoError(t, cc.Close()) }()

			token := message.Token{0x01, 0x02, 0x03, 0x04}
			requestCalls := 0
			cc.tokenHandlerContainer.Store(string(token), func(*responsewriter.ResponseWriter[*Conn], *pool.Message) {
				requestCalls++
			})

			signal := cc.AcquireMessage(context.Background())
			signal.SetCode(code)
			signal.SetToken(token)
			receive(cc, signal)

			require.Zero(t, requestCalls, "the signal reached the handler of the request")
			_, pending := cc.tokenHandlerContainer.Load(string(token))
			require.True(t, pending, "the signal removed the handler of the request")
		})
	}
}

// A response that carries the token of a pending Ping answers no Ping: it
// must not complete or remove the Ping, which waits for its Pong
// (TestPongCompletesPendingPing).
func TestResponseWithPingTokenKeepsPing(t *testing.T) {
	transport := &tcpClientWriteRecorder{}
	cfg := DefaultConfig
	cfg.DisableTCPSignalMessageCSM = true
	cc := NewConnWithOpts(coapNet.NewConn(transport), &cfg)
	defer func() { require.NoError(t, cc.Close()) }()

	pongs := 0
	cancelPing, err := cc.AsyncPing(func() { pongs++ })
	require.NoError(t, err)
	defer cancelPing()
	token := sentPingToken(t, transport)

	response := cc.AcquireMessage(context.Background())
	response.SetCode(codes.Content)
	response.SetToken(token)
	receive(cc, response)
	require.Zero(t, pongs)
	_, pending := cc.pongHandlerContainer.Load(string(token))
	require.True(t, pending, "the response removed the pending Ping")
}

// A Ping that ended, because it was canceled, timed out or failed to be
// written, leaves nothing behind, and a Pong that arrives afterwards does not
// complete it.
func TestEndedPingLeavesNoHandler(t *testing.T) {
	t.Run("canceled before the Pong", func(t *testing.T) {
		transport := &tcpClientWriteRecorder{}
		cfg := DefaultConfig
		cfg.DisableTCPSignalMessageCSM = true
		cc := NewConnWithOpts(coapNet.NewConn(transport), &cfg)
		defer func() { require.NoError(t, cc.Close()) }()
		var signals []codes.Code
		cc.SetTCPSignalReceivedHandler(func(code codes.Code) { signals = append(signals, code) })

		pongs := 0
		cancelPing, err := cc.AsyncPing(func() { pongs++ })
		require.NoError(t, err)
		token := sentPingToken(t, transport)
		cancelPing()
		require.Zero(t, cc.pongHandlerContainer.Length())

		pong := cc.AcquireMessage(context.Background())
		pong.SetCode(codes.Pong)
		pong.SetToken(token)
		receive(cc, pong)
		require.Zero(t, pongs, "a Pong completed a Ping that had ended")
		require.Equal(t, []codes.Code{codes.Pong}, signals)
	})
	t.Run("context done", func(t *testing.T) {
		cfg := DefaultConfig
		cfg.DisableTCPSignalMessageCSM = true
		cc := NewConnWithOpts(coapNet.NewConn(&tcpClientWriteRecorder{}), &cfg)
		defer func() { require.NoError(t, cc.Close()) }()

		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Millisecond)
		defer cancel()
		require.ErrorIs(t, cc.Ping(ctx), context.DeadlineExceeded)
		require.Zero(t, cc.pongHandlerContainer.Length())
	})
	t.Run("write failed", func(t *testing.T) {
		cfg := DefaultConfig
		cfg.DisableTCPSignalMessageCSM = true
		cc := NewConnWithOpts(coapNet.NewConn(&tcpClientWriteDeadlineFailure{}), &cfg)
		defer func() { _ = cc.Close() }()

		_, err := cc.AsyncPing(func() {})
		require.Error(t, err)
		require.Zero(t, cc.pongHandlerContainer.Length())
	})
}

// With OSCORE, a response with any code of a response class, 2.00 included,
// is unprotected before it may reach the handler of its request (RFC 8613
// section 8.4): an unprotected one is reported and dropped, the handler stays
// registered, and the protected response still completes the request.
func TestTCPOSCOREUnprotectedResponseWithUnassignedSuccessCodeIsDropped(t *testing.T) {
	reported := make(chan error, 16)
	p := newTCPOSCOREObservePeer(t, func(cfg *Config) {
		cfg.Errors = func(err error) {
			select {
			case reported <- err:
			default:
			}
		}
	})
	type result struct {
		resp *pool.Message
		err  error
	}
	done := make(chan result, 1)
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		resp, err := p.cc.Get(ctx, "/resource")
		done <- result{resp: resp, err: err}
	}()
	_, exchange := p.request(t)

	unprotected := p.cc.AcquireMessage(context.Background())
	unprotected.SetCode(codes.ResponseClassMin)
	unprotected.SetToken(p.token)
	receive(p.cc, unprotected)
	// The message is handled synchronously: a response that reached the
	// handler would have removed it.
	_, pending := p.cc.tokenHandlerContainer.Load(string(p.token))
	require.True(t, pending, "the unprotected response reached the handler of the request")
	select {
	case err := <-reported:
		require.ErrorIs(t, err, oscore.ErrOSCORERequired)
	default:
		require.FailNow(t, "the unprotected response was not reported")
	}

	p.respond(t, exchange, codes.Content, false)
	r := <-done
	require.NoError(t, r.err)
	require.Equal(t, codes.Content, r.resp.Code())
}

// A Ping that waits for its Pong ends with an error when the connection
// closes, and the connection keeps no handler of a pending Ping, even one
// whose caller of AsyncPing never cancels it.
func TestPingEndsWhenConnectionCloses(t *testing.T) {
	local, remote := net.Pipe()
	defer func() { _ = remote.Close() }()
	go func() { _, _ = io.Copy(io.Discard, remote) }()
	transport := &writeDoneConn{Conn: local, done: make(chan struct{}, 16)}
	cfg := DefaultConfig
	cfg.DisableTCPSignalMessageCSM = true
	cfg.CloseSocket = true
	cc := NewConnWithOpts(coapNet.NewConn(transport), &cfg)
	ran := make(chan struct{})
	go func() {
		defer close(ran)
		_ = cc.Run()
	}()

	_, err := cc.AsyncPing(func() {})
	require.NoError(t, err)
	pinged := make(chan error, 1)
	go func() { pinged <- cc.Ping(context.Background()) }()
	for range 2 {
		select {
		case <-transport.done:
		case <-time.After(time.Second):
			require.FailNow(t, "the Ping was not written")
		}
	}
	require.Equal(t, 2, cc.pongHandlerContainer.Length())

	require.NoError(t, remote.Close())
	select {
	case err := <-pinged:
		require.ErrorIs(t, err, context.Canceled)
	case <-time.After(time.Second):
		require.FailNow(t, "the Ping did not end when the connection closed")
	}
	select {
	case <-ran:
	case <-time.After(time.Second):
		require.FailNow(t, "the connection did not stop")
	}
	require.Zero(t, cc.pongHandlerContainer.Length(), "a handler of a pending Ping outlived the connection")
}

// A 2.00 response (RFC 7252 section 12.1.2 leaves it unassigned) to an OSCORE
// Observe registration registers the observation, and a later notification
// with that code is protected with it (RFC 8613 section 4.1.3.5).
func TestTCPOSCOREObservationWithUnassignedSuccessCodeIsProtected(t *testing.T) {
	token := message.Token{0x4b}
	key := oscore.ExchangeTrackerKey(token)
	tc := newTCPBadOptionTestConn(t, oscore.PlaintextDisabled)

	registerOptions, _, err := (message.Options{}).SetObserve(make([]byte, 4), 0)
	require.NoError(t, err)
	request, _, _ := tc.protectedRequest(t, message.Message{
		Code: codes.GET, Token: token, Options: registerOptions,
	})
	require.NoError(t, tc.cc.unprotectIncomingRequest(request))
	binding, ok := request.Context().Value(tcpOSCORERequestContextKey{}).(tcpOSCORERequestContext)
	require.True(t, ok)
	responseOptions, _, err := (message.Options{}).SetObserve(make([]byte, 4), 1)
	require.NoError(t, err)
	response := pool.NewMessage(context.Background())
	response.SetCode(codes.ResponseClassMin)
	response.SetToken(token)
	response.ResetOptionsTo(responseOptions)
	require.NoError(t, tc.cc.protectTCPResponseForRequest(response, binding, key, 0, nil))
	tc.cc.oscoreMu.Lock()
	_, observed := tc.cc.oscoreObservations[key]
	tc.cc.oscoreMu.Unlock()
	require.True(t, observed, "the registration was not recorded")

	notificationOptions, _, err := (message.Options{}).SetObserve(make([]byte, 4), 2)
	require.NoError(t, err)
	notification := pool.NewMessage(context.Background())
	notification.SetCode(codes.ResponseClassMin)
	notification.SetToken(token)
	notification.ResetOptionsTo(notificationOptions)
	notification.SetBody(bytes.NewReader([]byte("representation")))
	written := make(chan error, 1)
	go func() { written <- tc.cc.writeMessage(notification) }()
	require.NoError(t, tc.peerConn.SetReadDeadline(time.Now().Add(time.Second)))
	wire := make([]byte, 0, 256)
	buf := make([]byte, 256)
	sent := pool.NewMessage(context.Background())
	for {
		n, readErr := tc.peerConn.Read(buf)
		require.NoError(t, readErr)
		wire = append(wire, buf[:n]...)
		if _, decodeErr := sent.UnmarshalWithDecoder(coder.DefaultCoder, wire); decodeErr == nil {
			break
		}
	}
	require.NoError(t, <-written)
	require.True(t, sent.HasOption(message.OSCORE), "the notification was sent unprotected")
	require.NotContains(t, string(wire), "representation")
}

// writeDoneConn reports on done each write that has ended, once the writer
// clears its write deadline.
type writeDoneConn struct {
	net.Conn
	done chan struct{}
}

func (c *writeDoneConn) SetWriteDeadline(deadline time.Time) error {
	err := c.Conn.SetWriteDeadline(deadline)
	if deadline.IsZero() {
		c.done <- struct{}{}
	}
	return err
}
