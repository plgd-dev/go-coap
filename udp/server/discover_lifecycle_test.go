package server

import (
	"context"
	"encoding/binary"
	"net"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/plgd-dev/go-coap/v3/message"
	"github.com/plgd-dev/go-coap/v3/message/pool"
	coapNet "github.com/plgd-dev/go-coap/v3/net"
	"github.com/plgd-dev/go-coap/v3/net/responsewriter"
	pkgErrors "github.com/plgd-dev/go-coap/v3/pkg/errors"
	"github.com/plgd-dev/go-coap/v3/udp/client"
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
	require.Eventually(t, func() bool { return s.conn() != nil }, time.Second, time.Millisecond)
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

func requirePending(t *testing.T, done <-chan error, what string) {
	t.Helper()
	select {
	case err := <-done:
		t.Fatalf("%s returned (%v) while receiverFunc was running", what, err)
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

// DiscoveryRequest returns when the request's context ends, even while
// receiverFunc is still running.
func TestDiscoveryRequestReturnsWhenContextEnds(t *testing.T) {
	s := serveForDiscovery(t)
	peer := newDiscoveryPeer(t)
	receiver := newBlockingReceiver(t)
	ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
	defer cancel()

	done := make(chan error, 1)
	req := newDiscoveryRequest(ctx, t, message.Token("ctx"))
	go func() {
		done <- s.DiscoveryRequest(req, peer.addr(), receiver.receive)
	}()
	peer.respond(0x100)
	requireStarted(t, receiver)
	require.NoError(t, requireReturned(t, done))
}

// DiscoveryRequestFor returns only once receiverFunc calls in progress have
// returned, and calls receiverFunc for no response that arrives later: a
// confirmable one is rejected with a Reset.
func TestDiscoveryRequestForWaitsForCallbacks(t *testing.T) {
	s := serveForDiscovery(t)
	peer := newDiscoveryPeer(t)
	receiver := newBlockingReceiver(t)
	token := message.Token("wait")

	done := make(chan error, 1)
	req := newDiscoveryRequest(context.Background(), t, token)
	go func() {
		done <- s.DiscoveryRequestFor(req, 100*time.Millisecond, peer.addr(), receiver.receive)
	}()
	server := peer.respond(0x200)
	requireStarted(t, receiver)
	requirePending(t, done, "DiscoveryRequestFor")

	// The discovery has ended: its handler is closed while it waits for
	// receiverFunc, so a response arriving then is not passed to receiverFunc.
	h, ok := s.multicastHandler.Load(token.Hash())
	require.True(t, ok)
	require.Eventually(t, func() bool {
		h.mutex.Lock()
		defer h.mutex.Unlock()
		return h.closed
	}, time.Second, time.Millisecond)
	peer.send(server, message.NonConfirmable, 0x202, token)
	time.Sleep(100 * time.Millisecond)
	receiver.release()
	require.NoError(t, requireReturned(t, done))
	time.Sleep(100 * time.Millisecond)
	require.Equal(t, int32(1), receiver.calls.Load())

	peer.send(server, message.Confirmable, 0x201, token)
	reply, _ := peer.read()
	require.Equal(t, []byte{0x70, 0x00, 0x02, 0x01}, reply)
	require.Equal(t, int32(1), receiver.calls.Load())
}

// A discovery that has ended but still waits for receiverFunc keeps its token,
// so another discovery with the same token is refused until the first has
// returned.
func TestDiscoveryRequestForKeepsTokenUntilCallbacksReturn(t *testing.T) {
	s := serveForDiscovery(t)
	peer := newDiscoveryPeer(t)
	receiver := newBlockingReceiver(t)
	token := message.Token("reuse")

	first := make(chan error, 1)
	req := newDiscoveryRequest(context.Background(), t, token)
	go func() {
		first <- s.DiscoveryRequestFor(req, 100*time.Millisecond, peer.addr(), receiver.receive)
	}()
	peer.respond(0x300)
	requireStarted(t, receiver)
	time.Sleep(200 * time.Millisecond) // the first discovery has ended
	requirePending(t, first, "DiscoveryRequestFor")

	err := s.DiscoveryRequestFor(newDiscoveryRequest(context.Background(), t, token), 100*time.Millisecond, peer.addr(), func(*client.Conn, *pool.Message) {})
	require.ErrorIs(t, err, pkgErrors.ErrKeyAlreadyExists)

	receiver.release()
	require.NoError(t, requireReturned(t, first))
	require.NoError(t, s.DiscoveryRequestFor(newDiscoveryRequest(context.Background(), t, token), 100*time.Millisecond, peer.addr(), func(*client.Conn, *pool.Message) {}))
}

// When the server stops while receiverFunc runs, DiscoveryRequestFor still
// returns only after receiverFunc has returned.
func TestDiscoveryRequestForWaitsForCallbacksOnServerStop(t *testing.T) {
	s := serveForDiscovery(t)
	peer := newDiscoveryPeer(t)
	receiver := newBlockingReceiver(t)

	done := make(chan error, 1)
	req := newDiscoveryRequest(context.Background(), t, message.Token("stop"))
	go func() {
		done <- s.DiscoveryRequestFor(req, time.Minute, peer.addr(), receiver.receive)
	}()
	peer.respond(0x400)
	requireStarted(t, receiver)
	go s.Stop()
	requirePending(t, done, "DiscoveryRequestFor")

	receiver.release()
	require.Error(t, requireReturned(t, done))
	require.Equal(t, int32(1), receiver.calls.Load())
}

func TestDiscoveryForRejectsNonpositiveDuration(t *testing.T) {
	s := New()
	require.ErrorIs(t, s.DiscoverFor(context.Background(), 0, "127.0.0.1:5683", "/oic/res", func(*client.Conn, *pool.Message) {}), errInvalidDiscoveryDuration)
	require.ErrorIs(t, s.DiscoveryRequestFor(newDiscoveryRequest(context.Background(), t, message.Token("d")), -time.Second, "127.0.0.1:5683", func(*client.Conn, *pool.Message) {}), errInvalidDiscoveryDuration)
}

// DiscoverFor calls receiverFunc for the responses and returns once duration
// has elapsed.
func TestDiscoverFor(t *testing.T) {
	s := serveForDiscovery(t)
	peer := newDiscoveryPeer(t)
	var calls atomic.Int32
	done := make(chan error, 1)
	start := time.Now()
	go func() {
		done <- s.DiscoverFor(context.Background(), 300*time.Millisecond, peer.addr(), "/oic/res", func(*client.Conn, *pool.Message) {
			calls.Add(1)
		})
	}()
	peer.respond(0x500)
	require.NoError(t, requireReturned(t, done))
	require.GreaterOrEqual(t, time.Since(start), 300*time.Millisecond)
	require.Equal(t, int32(1), calls.Load())
}

// A discovery started before Serve returns when its duration or context ends,
// rather than waiting for the server to start serving.
func TestDiscoveryBeforeServeIsBoundedByDurationAndContext(t *testing.T) {
	s := New()
	t.Cleanup(s.Stop)
	receiver := func(*client.Conn, *pool.Message) { t.Error("receiverFunc must not be called") }

	start := time.Now()
	err := s.DiscoverFor(context.Background(), 50*time.Millisecond, "127.0.0.1:5683", "/oic/res", receiver)
	require.ErrorIs(t, err, context.DeadlineExceeded)
	require.Less(t, time.Since(start), 5*time.Second)

	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	err = s.Discover(ctx, "127.0.0.1:5683", "/oic/res", receiver)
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
