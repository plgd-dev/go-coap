package server

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"net"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/plgd-dev/go-coap/v3/message"
	"github.com/plgd-dev/go-coap/v3/message/codes"
	"github.com/plgd-dev/go-coap/v3/message/pool"
	coapNet "github.com/plgd-dev/go-coap/v3/net"
	"github.com/plgd-dev/go-coap/v3/net/responsewriter"
	pkgErrors "github.com/plgd-dev/go-coap/v3/pkg/errors"
	"github.com/plgd-dev/go-coap/v3/udp/client"
	"github.com/plgd-dev/go-coap/v3/udp/coder"
	"github.com/stretchr/testify/require"
)

// discoveryPeer answers discovery requests from a plain UDP socket.
type discoveryPeer struct {
	t    *testing.T
	conn *net.UDPConn
}

func newDiscoveryPeer(t *testing.T) *discoveryPeer {
	t.Helper()
	conn, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	require.NoError(t, err)
	t.Cleanup(func() { _ = conn.Close() })
	return &discoveryPeer{t: t, conn: conn}
}

func (p *discoveryPeer) addr() string { return p.conn.LocalAddr().String() }

// read returns the next datagram and its sender.
func (p *discoveryPeer) read() ([]byte, *net.UDPAddr) {
	p.t.Helper()
	require.NoError(p.t, p.conn.SetReadDeadline(time.Now().Add(5*time.Second)))
	buf := make([]byte, 1500)
	n, from, err := p.conn.ReadFromUDP(buf)
	require.NoError(p.t, err)
	return buf[:n], from
}

// respond answers the next discovery request with a Non-confirmable 2.05
// response and returns the request's sender.
func (p *discoveryPeer) respond(mid uint16) *net.UDPAddr {
	p.t.Helper()
	req, from := p.read()
	tkl := int(req[0] & 0x0f)
	p.send(from, message.NonConfirmable, mid, req[4:4+tkl])
	return from
}

func (p *discoveryPeer) send(to *net.UDPAddr, typ message.Type, mid uint16, token []byte) {
	p.t.Helper()
	resp := []byte{0x40 | byte(typ)<<4 | byte(len(token)), 0x45, 0, 0}
	binary.BigEndian.PutUint16(resp[2:], mid)
	_, err := p.conn.WriteToUDP(append(resp, token...), to)
	require.NoError(p.t, err)
}

func serveForDiscovery(t *testing.T) *Server {
	t.Helper()
	s := New()
	listener, err := coapNet.NewListenUDP("udp4", "127.0.0.1:0")
	require.NoError(t, err)
	served := make(chan error, 1)
	go func() { served <- s.Serve(listener) }()
	t.Cleanup(func() {
		s.Stop()
		require.NoError(t, <-served)
		_ = listener.Close()
	})
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_, err = s.connWithin(ctx)
	require.NoError(t, err)
	return s
}

func newDiscoveryRequest(ctx context.Context, t *testing.T, token message.Token) *pool.Message {
	t.Helper()
	req := pool.NewMessage(ctx)
	require.NoError(t, req.SetupGet("/oic/res", token))
	req.SetMessageID(1)
	req.SetType(message.NonConfirmable)
	return req
}

// newEndableDiscoveryRequest returns a discovery request and a function that
// ends the discovery by canceling the request's context. The test ends the
// discovery once it has seen what it needs, so a slow runner cannot end it
// before a response has been handled.
func newEndableDiscoveryRequest(t *testing.T, token message.Token) (*pool.Message, context.CancelFunc) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	return newDiscoveryRequest(ctx, t, token), cancel
}

// newDiscoveryRequestWithin returns a discovery request whose context ends
// after d.
func newDiscoveryRequestWithin(t *testing.T, token message.Token, d time.Duration) *pool.Message {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), d)
	t.Cleanup(cancel)
	return newDiscoveryRequest(ctx, t, token)
}

// blockingReceiver counts its calls and blocks each until release is called.
type blockingReceiver struct {
	calls       atomic.Int32
	started     chan struct{}
	releaseCh   chan struct{}
	releaseOnce sync.Once
}

func newBlockingReceiver(t *testing.T) *blockingReceiver {
	r := &blockingReceiver{started: make(chan struct{}, 8), releaseCh: make(chan struct{})}
	t.Cleanup(r.release)
	return r
}

func (r *blockingReceiver) receive(*client.Conn, *pool.Message) {
	r.calls.Add(1)
	r.started <- struct{}{}
	<-r.releaseCh
}

func (r *blockingReceiver) release() { r.releaseOnce.Do(func() { close(r.releaseCh) }) }

func requireStarted(t *testing.T, r *blockingReceiver) {
	t.Helper()
	select {
	case <-r.started:
	case <-time.After(5 * time.Second):
		t.Fatal("receiverFunc was not called")
	}
}

func requirePending(t *testing.T, done <-chan error) {
	t.Helper()
	select {
	case err := <-done:
		t.Fatalf("the discovery returned (%v) while receiverFunc was running", err)
	case <-time.After(300 * time.Millisecond):
	}
}

func requireReturned(t *testing.T, done <-chan error) error {
	t.Helper()
	select {
	case err := <-done:
		return err
	case <-time.After(5 * time.Second):
		t.Fatal("the discovery did not return")
		return nil
	}
}

// DiscoveryRequest returns only once receiverFunc calls in progress have
// returned, and calls receiverFunc for no response that arrives later: a
// confirmable one is rejected with a Reset.
func TestDiscoveryRequestWaitsForCallbacks(t *testing.T) {
	s := serveForDiscovery(t)
	peer := newDiscoveryPeer(t)
	receiver := newBlockingReceiver(t)
	token := message.Token("wait")

	done := make(chan error, 1)
	req, end := newEndableDiscoveryRequest(t, token)
	go func() {
		done <- s.DiscoveryRequest(req, peer.addr(), receiver.receive)
	}()
	server := peer.respond(0x200)
	requireStarted(t, receiver)
	end()
	requirePending(t, done)

	// The discovery has ended: its handler is closed while it waits for
	// receiverFunc.
	h, ok := s.multicastHandler.Load(string(token))
	require.True(t, ok)
	require.Eventually(t, h.isClosed, time.Second, time.Millisecond)

	// A late response from another endpoint is handled by another connection,
	// so it is processed while the first receiverFunc call still blocks: it is
	// not passed to receiverFunc, and a confirmable one is rejected with a
	// Reset. The Reset also shows that the earlier Non-confirmable response
	// from the same endpoint has been processed.
	late := newDiscoveryPeer(t)
	late.send(server, message.NonConfirmable, 0x202, token)
	late.send(server, message.Confirmable, 0x201, token)
	reply, _ := late.read()
	require.Equal(t, []byte{0x70, 0x00, 0x02, 0x01}, reply)
	require.Equal(t, int32(1), receiver.calls.Load())
	requirePending(t, done)

	receiver.release()
	require.NoError(t, requireReturned(t, done))
	require.Equal(t, int32(1), receiver.calls.Load())
}

// A discovery that has ended but still waits for receiverFunc keeps its token,
// so another discovery with the same token is refused until the first has
// returned.
func TestDiscoveryRequestKeepsTokenUntilCallbacksReturn(t *testing.T) {
	s := serveForDiscovery(t)
	peer := newDiscoveryPeer(t)
	receiver := newBlockingReceiver(t)
	token := message.Token("reuse")

	first := make(chan error, 1)
	req, end := newEndableDiscoveryRequest(t, token)
	go func() {
		first <- s.DiscoveryRequest(req, peer.addr(), receiver.receive)
	}()
	peer.respond(0x300)
	requireStarted(t, receiver)
	end()
	h, ok := s.multicastHandler.Load(string(token))
	require.True(t, ok)
	require.Eventually(t, h.isClosed, time.Second, time.Millisecond) // the first discovery has ended
	requirePending(t, first)

	err := s.DiscoveryRequest(newDiscoveryRequestWithin(t, token, 5*time.Second), peer.addr(), func(*client.Conn, *pool.Message) {})
	require.ErrorIs(t, err, pkgErrors.ErrKeyAlreadyExists)

	receiver.release()
	require.NoError(t, requireReturned(t, first))
	// The token is free again. This discovery ends once a response shows that
	// its request was sent, so a stalled runner cannot end it earlier.
	again, endAgain := newEndableDiscoveryRequest(t, token)
	second := make(chan error, 1)
	go func() {
		second <- s.DiscoveryRequest(again, peer.addr(), func(*client.Conn, *pool.Message) { endAgain() })
	}()
	peer.respond(0x301)
	require.NoError(t, requireReturned(t, second))
}

// When the server stops while receiverFunc runs, DiscoveryRequest still
// returns only after receiverFunc has returned.
func TestDiscoveryRequestWaitsForCallbacksOnServerStop(t *testing.T) {
	s := serveForDiscovery(t)
	peer := newDiscoveryPeer(t)
	receiver := newBlockingReceiver(t)

	done := make(chan error, 1)
	req := newDiscoveryRequest(context.Background(), t, message.Token("stop"))
	go func() {
		done <- s.DiscoveryRequest(req, peer.addr(), receiver.receive)
	}()
	peer.respond(0x400)
	requireStarted(t, receiver)
	go s.Stop()
	requirePending(t, done)

	receiver.release()
	require.ErrorIs(t, requireReturned(t, done), ErrServerClosed)
	require.Equal(t, int32(1), receiver.calls.Load())
}

// Discover calls receiverFunc for the responses and returns once ctx ends.
func TestDiscover(t *testing.T) {
	s := serveForDiscovery(t)
	peer := newDiscoveryPeer(t)
	var calls atomic.Int32
	done := make(chan error, 1)
	start := time.Now()
	ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
	defer cancel()
	go func() {
		done <- s.Discover(ctx, peer.addr(), "/oic/res", func(*client.Conn, *pool.Message) {
			calls.Add(1)
		})
	}()
	peer.respond(0x500)
	require.NoError(t, requireReturned(t, done))
	require.GreaterOrEqual(t, time.Since(start), 300*time.Millisecond)
	require.Equal(t, int32(1), calls.Load())
}

// A discovery started before Serve returns when its context ends, rather than
// waiting for the server to start serving.
func TestDiscoveryBeforeServeIsBoundedByContext(t *testing.T) {
	s := New()
	t.Cleanup(s.Stop)
	receiver := func(*client.Conn, *pool.Message) { t.Error("receiverFunc must not be called") }

	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	err := s.Discover(ctx, "127.0.0.1:5683", "/oic/res", receiver)
	require.ErrorIs(t, err, context.DeadlineExceeded)
}

// A response that arrives after the listen context has ended, but before the
// deferred cleanup closes the handler, is not passed to receiverFunc.
func TestMulticastResponseHandlerRejectsAfterListenEnds(t *testing.T) {
	writer := responsewriter.New[*client.Conn](pool.NewMessage(context.Background()), nil)
	response := pool.NewMessage(context.Background())
	var calls atomic.Int32
	receive := func(*client.Conn, *pool.Message) { calls.Add(1) }

	listen, cancelListen := context.WithCancel(context.Background())
	server, cancelServer := context.WithCancel(context.Background())
	defer cancelServer()
	h := &multicastResponseHandler{receiverFunc: receive, listen: listen, server: server}
	require.True(t, h.handle(writer, response))
	cancelListen()
	require.False(t, h.handle(writer, response))

	h = &multicastResponseHandler{receiverFunc: receive, listen: context.Background(), server: server}
	cancelServer()
	require.False(t, h.handle(writer, response))
	require.Equal(t, int32(1), calls.Load())
}

func TestDiscoveryRejectsNilReceiverFunc(t *testing.T) {
	s := New()
	t.Cleanup(s.Stop)
	require.ErrorIs(t, s.Discover(context.Background(), "127.0.0.1:5683", "/oic/res", nil), ErrNilReceiverFunc)
	require.ErrorIs(t, s.DiscoveryRequest(newDiscoveryRequest(context.Background(), t, message.Token("n")), "127.0.0.1:5683", nil), ErrNilReceiverFunc)
}

// A discovery whose context has already ended fails without sending, even
// on a serving server.
func TestDiscoveryWithEndedContextFails(t *testing.T) {
	s := serveForDiscovery(t)
	peer := newDiscoveryPeer(t)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	for range 20 {
		err := s.Discover(ctx, peer.addr(), "/oic/res", func(*client.Conn, *pool.Message) {})
		require.ErrorIs(t, err, context.Canceled)
	}
}

// While an ended discovery waits for receiverFunc, a late response that starts
// a Block2 transfer does not pair with the discovery's request: the server
// rejects it with a Reset rather than acknowledging it and requesting the next
// block.
func TestEndedDiscoveryStartsNoBlock2Transfer(t *testing.T) {
	s := serveForDiscovery(t)
	peer := newDiscoveryPeer(t)
	receiver := newBlockingReceiver(t)
	token := message.Token("block2")

	done := make(chan error, 1)
	req, end := newEndableDiscoveryRequest(t, token)
	go func() {
		done <- s.DiscoveryRequest(req, peer.addr(), receiver.receive)
	}()
	server := peer.respond(0x600)
	requireStarted(t, receiver)
	end()
	h, ok := s.multicastHandler.Load(string(token))
	require.True(t, ok)
	require.Eventually(t, h.isClosed, time.Second, time.Millisecond)
	require.Eventually(t, func() bool {
		_, ok := s.multicastRequests.Load(string(token))
		return !ok
	}, time.Second, time.Millisecond)

	// CON 2.05 with Block2 NUM=0, M=1, SZX=2 (64 bytes) and a 64-byte payload.
	late := newDiscoveryPeer(t)
	resp := make([]byte, 0, 4+len(token)+4+64)
	resp = append(resp, 0x40|byte(message.Confirmable)<<4|byte(len(token)), 0x45, 0x06, 0x01)
	resp = append(resp, token...)
	resp = append(resp, 0xd1, 23-13, 0x0a, 0xff)
	resp = append(resp, make([]byte, 64)...)
	_, err := late.conn.WriteToUDP(resp, server)
	require.NoError(t, err)
	reply, _ := late.read()
	require.Equal(t, []byte{0x70, 0x00, 0x06, 0x01}, reply)

	receiver.release()
	require.NoError(t, requireReturned(t, done))
	require.Equal(t, int32(1), receiver.calls.Load())
}

// block2Response returns a CON 2.05 response carrying block num of a body
// made of 64-byte blocks, with Block2 SZX=2 and the same ETag in every block
// (RFC 7959 section 2.4).
func block2Response(mid uint16, token message.Token, num byte, more bool, payload []byte) []byte {
	value := num<<4 | 0x02
	if more {
		value |= 0x08
	}
	etag := []byte("version1")
	resp := make([]byte, 0, 4+len(token)+1+len(etag)+4+len(payload))
	resp = append(resp, 0x40|byte(message.Confirmable)<<4|byte(len(token)), 0x45, byte(mid>>8), byte(mid))
	resp = append(resp, token...)
	resp = append(resp, byte(message.ETag)<<4|byte(len(etag)))
	resp = append(resp, etag...)
	resp = append(resp, 0xd1, byte(message.Block2-message.ETag)-13, value, 0xff)
	return append(resp, payload...)
}

// A response that needs a Block2 transfer during a discovery is transferred
// block by block, and receiverFunc gets the whole body.
func TestDiscoveryTransfersBlock2Response(t *testing.T) {
	s := serveForDiscovery(t)
	peer := newDiscoveryPeer(t)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	body := make(chan []byte, 1)

	done := make(chan error, 1)
	req := newDiscoveryRequest(ctx, t, message.Token("bw"))
	go func() {
		done <- s.DiscoveryRequest(req, peer.addr(), func(_ *client.Conn, resp *pool.Message) {
			data, err := resp.ReadBody()
			if err != nil {
				data = []byte(err.Error())
			}
			body <- data
			cancel()
		})
	}()
	request, server := peer.read()
	token := message.Token(request[4 : 4+int(request[0]&0x0f)])
	first := bytes.Repeat([]byte{'a'}, 64)
	second := bytes.Repeat([]byte{'b'}, 10)
	_, err := peer.conn.WriteToUDP(block2Response(0x700, token, 0, true, first), server)
	require.NoError(t, err)

	// The server acknowledges the first block and requests the next one.
	var next message.Message
	for {
		data, _ := peer.read()
		next = message.Message{Options: make(message.Options, 0, 16)}
		_, err = coder.DefaultCoder.Decode(data, &next)
		require.NoError(t, err)
		if next.Code == codes.GET {
			break
		}
	}
	block, err := next.Options.GetUint32(message.Block2)
	require.NoError(t, err)
	require.Equal(t, uint32(1), block>>4)
	_, err = peer.conn.WriteToUDP(block2Response(0x701, next.Token, 1, false, second), server)
	require.NoError(t, err)

	select {
	case data := <-body:
		require.Equal(t, append(first, second...), data)
	case <-time.After(5 * time.Second):
		t.Fatal("receiverFunc did not get the response")
	}
	require.NoError(t, requireReturned(t, done))
}

// A discovery request of a method with a body goes out with a Request-Tag, the
// continuation of a Block2 response to it repeats that tag, and the caller's
// request has no tag once the discovery has returned.
func TestDiscoveryTagsRequestWithBody(t *testing.T) {
	s := serveForDiscovery(t)
	peer := newDiscoveryPeer(t)
	req, end := newEndableDiscoveryRequest(t, message.Token("post"))
	req.SetCode(codes.POST)
	req.SetBody(bytes.NewReader([]byte("query")))
	done := make(chan error, 1)
	go func() {
		done <- s.DiscoveryRequest(req, peer.addr(), func(*client.Conn, *pool.Message) {})
	}()
	readRequest := func() (message.Message, *net.UDPAddr) {
		for {
			data, from := peer.read()
			msg := message.Message{Options: make(message.Options, 0, 16)}
			_, err := coder.DefaultCoder.Decode(data, &msg)
			require.NoError(t, err)
			if msg.Code == codes.POST {
				return msg, from
			}
		}
	}
	request, server := readRequest()
	tag, err := request.Options.GetBytes(message.RequestTag)
	require.NoError(t, err)
	_, err = peer.conn.WriteToUDP(block2Response(0x700, request.Token, 0, true, bytes.Repeat([]byte{'a'}, 64)), server)
	require.NoError(t, err)
	continuation, _ := readRequest()
	continuationTag, err := continuation.Options.GetBytes(message.RequestTag)
	require.NoError(t, err)
	require.Equal(t, tag, continuationTag)

	end()
	require.NoError(t, requireReturned(t, done))
	require.False(t, req.HasOption(message.RequestTag))
}

// A discovery on a stopped server fails with an error that wraps
// ErrServerClosed, so the caller can tell it from the end of its own context.
func TestDiscoveryOnStoppedServerReportsServerClosed(t *testing.T) {
	s := New()
	s.Stop()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	err := s.Discover(ctx, "127.0.0.1:5683", "/oic/res", func(*client.Conn, *pool.Message) {})
	require.ErrorIs(t, err, ErrServerClosed)
	require.NoError(t, ctx.Err())
}

// A discovery after the server has served and stopped fails with an error
// that wraps ErrServerClosed, whichever way the server stopped serving.
func TestDiscoveryAfterServeReportsServerClosed(t *testing.T) {
	for _, tc := range []struct {
		name string
		stop func(*Server, *coapNet.UDPConn)
	}{
		{name: "stopped", stop: func(s *Server, _ *coapNet.UDPConn) { s.Stop() }},
		{name: "listener-closed", stop: func(_ *Server, l *coapNet.UDPConn) { _ = l.Close() }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := New()
			t.Cleanup(s.Stop)
			listener, err := coapNet.NewListenUDP("udp4", "127.0.0.1:0")
			require.NoError(t, err)
			t.Cleanup(func() { _ = listener.Close() })
			served := make(chan error, 1)
			go func() { served <- s.Serve(listener) }()
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			_, err = s.connWithin(ctx)
			require.NoError(t, err)

			tc.stop(s, listener)
			select {
			case serveErr := <-served:
				t.Logf("Serve returned: %v", serveErr) // the error depends on how the server stopped
			case <-time.After(5 * time.Second):
				t.Fatal("Serve did not return")
			}
			// connWithin picks at random between a started and a shut down
			// server when both apply, so try it several times.
			for range 20 {
				err = s.Discover(ctx, "127.0.0.1:5683", "/oic/res", func(*client.Conn, *pool.Message) {})
				require.ErrorIs(t, err, ErrServerClosed)
			}
			require.NoError(t, ctx.Err())
		})
	}
}

// A failed write is attributed to the server only once the server has shut
// down; the end of the caller's own context is not.
func TestServerClosedErrorKeepsTheWriteError(t *testing.T) {
	s := New()
	writeErr := fmt.Errorf("cannot write: %w", context.Canceled)
	require.Same(t, writeErr, s.serverClosedError(writeErr))

	// Stop marks the server stopped and closes its socket before it cancels
	// the server's context, so a write can fail in between.
	s.listenMutex.Lock()
	s.stopped = true
	s.listenMutex.Unlock()
	require.NoError(t, s.ctx.Err())
	otherErr := errors.New("write failed")
	err := s.serverClosedError(otherErr)
	require.ErrorIs(t, err, ErrServerClosed)
	require.ErrorIs(t, err, otherErr)
	require.ErrorIs(t, err, context.Canceled, "the error must wrap context.Canceled before the context is canceled")

	s.Stop()
	err = s.serverClosedError(writeErr)
	require.ErrorIs(t, err, ErrServerClosed)
	require.ErrorIs(t, err, writeErr)
	require.ErrorIs(t, err, context.Canceled)
}

type serverContextOption struct{ ctx context.Context }

func (o serverContextOption) UDPServerApply(cfg *Config) { cfg.Ctx = o.ctx }

// A discovery on a server whose context ended with the deadline of its parent
// fails with an error that wraps ErrServerClosed and context.Canceled, and
// still reports the deadline.
func TestDiscoveryOnServerPastParentDeadlineReportsServerClosed(t *testing.T) {
	parent, cancelParent := context.WithDeadline(context.Background(), time.Now().Add(-time.Second))
	defer cancelParent()
	s := New(serverContextOption{ctx: parent})
	defer s.Stop()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	err := s.Discover(ctx, "127.0.0.1:5683", "/oic/res", func(*client.Conn, *pool.Message) {})
	require.ErrorIs(t, err, ErrServerClosed)
	require.ErrorIs(t, err, context.Canceled)
	require.ErrorIs(t, err, context.DeadlineExceeded)
	require.NoError(t, ctx.Err())
}
