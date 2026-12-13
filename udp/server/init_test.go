package server

import (
	"context"
	"net"
	"sync/atomic"
	"testing"
	"time"

	"github.com/plgd-dev/go-coap/v3/message"
	"github.com/plgd-dev/go-coap/v3/message/codes"
	"github.com/plgd-dev/go-coap/v3/message/pool"
	coapNet "github.com/plgd-dev/go-coap/v3/net"
	"github.com/plgd-dev/go-coap/v3/net/responsewriter"
	"github.com/plgd-dev/go-coap/v3/udp/client"
	"github.com/plgd-dev/go-coap/v3/udp/coder"
	"github.com/stretchr/testify/require"
)

// newInitTestServer serves a server whose OnNewConn blocks for connections
// of block until release is closed.
func newInitTestServer(t *testing.T, block *atomic.Pointer[net.UDPAddr], started chan<- *client.Conn, release <-chan struct{}) (*Server, *net.UDPAddr, <-chan string) {
	t.Helper()
	listener, laddr := newEvictionListener(t)
	s := New()
	// handled receives the paths of the handled requests.
	handled := make(chan string, 16)
	s.cfg.Handler = func(w *responsewriter.ResponseWriter[*client.Conn], r *pool.Message) {
		path, _ := r.Path()
		handled <- path
		_ = w.SetResponse(codes.Content, message.TextPlain, nil)
	}
	s.cfg.OnNewConn = func(cc *client.Conn) {
		if b := block.Load(); b != nil && b.String() == cc.RemoteAddr().String() {
			started <- cc
			<-release
		}
	}
	serveInitTestServer(t, s, listener)
	return s, laddr, handled
}

// serveInitTestServer serves s on listener until the test ends and returns
// once the server is running, so NewConn may be called.
func serveInitTestServer(t *testing.T, s *Server, listener *coapNet.UDPConn) {
	t.Helper()
	served := make(chan error, 1)
	go func() { served <- s.Serve(listener) }()
	t.Cleanup(func() {
		s.Stop()
		require.NoError(t, <-served)
	})
	require.Eventually(t, func() bool { return s.getListener() != nil }, 5*time.Second, time.Millisecond)
}

// receiveWithin returns the value received from ch, failing the test if none
// arrives within 5 seconds.
func receiveWithin[T any](t *testing.T, ch <-chan T, what string) T {
	t.Helper()
	select {
	case v := <-ch:
		return v
	case <-time.After(5 * time.Second):
		t.Fatalf("timed out waiting for %s", what)
		var zero T
		return zero
	}
}

func initTestRequest(t *testing.T, mid int32, path string) []byte {
	t.Helper()
	req := pool.NewMessage(context.Background())
	req.SetCode(codes.GET)
	req.SetType(message.Confirmable)
	req.SetMessageID(mid)
	req.SetToken([]byte{byte(mid)})
	require.NoError(t, req.SetPath(path))
	data, err := req.MarshalWithEncoder(coder.DefaultCoder)
	require.NoError(t, err)
	return data
}

func readReply(t *testing.T, peer *net.UDPConn) *pool.Message {
	t.Helper()
	require.NoError(t, peer.SetReadDeadline(time.Now().Add(5*time.Second)))
	buf := make([]byte, 1500)
	n, err := peer.Read(buf)
	require.NoError(t, err)
	resp := pool.NewMessage(context.Background())
	_, err = resp.UnmarshalWithDecoder(coder.DefaultCoder, buf[:n])
	require.NoError(t, err)
	return resp
}

// A request of a peer whose connection NewConn created is not handled before
// OnNewConn returns, while the read loop keeps serving other peers; the held
// request is handled, and answered, once OnNewConn returns.
func TestServerHoldsDatagramsUntilOnNewConnReturns(t *testing.T) {
	peer, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	require.NoError(t, err)
	defer peer.Close()
	var block atomic.Pointer[net.UDPAddr]
	block.Store(peer.LocalAddr().(*net.UDPAddr))
	started := make(chan *client.Conn, 1)
	release := make(chan struct{})
	s, laddr, handled := newInitTestServer(t, &block, started, release)

	newConnDone := make(chan *client.Conn, 1)
	go func() {
		cc, newConnErr := s.NewConn(peer.LocalAddr().(*net.UDPAddr))
		if newConnErr != nil {
			t.Errorf("NewConn: %v", newConnErr)
		}
		newConnDone <- cc
	}()
	var cc *client.Conn
	select {
	case cc = <-started:
	case <-time.After(5 * time.Second):
		t.Fatal("OnNewConn did not start")
	}

	_, err = peer.WriteToUDP(initTestRequest(t, 1, "/held"), laddr)
	require.NoError(t, err)

	// Another peer is served meanwhile, so its request is read after the held one.
	other, err := net.DialUDP("udp4", nil, laddr)
	require.NoError(t, err)
	defer other.Close()
	_, err = other.Write(initTestRequest(t, 2, "/other"))
	require.NoError(t, err)
	select {
	case path := <-handled:
		require.Equal(t, "/other", path, "a request of the initializing connection was handled")
	case <-time.After(5 * time.Second):
		t.Fatal("the read loop stalled while OnNewConn ran")
	}
	require.Equal(t, codes.Content, readReply(t, other).Code())
	select {
	case path := <-handled:
		t.Fatalf("request %v handled before OnNewConn returned", path)
	case <-newConnDone:
		t.Fatal("NewConn returned before OnNewConn returned")
	case <-time.After(50 * time.Millisecond):
	}

	close(release)
	select {
	case got := <-newConnDone:
		require.Same(t, cc, got)
	case <-time.After(5 * time.Second):
		t.Fatal("NewConn did not return")
	}
	select {
	case path := <-handled:
		require.Equal(t, "/held", path)
	case <-time.After(5 * time.Second):
		t.Fatal("the held request was not handled")
	}
	resp := readReply(t, peer)
	require.Equal(t, codes.Content, resp.Code())
	require.Equal(t, int32(1), resp.MessageID())
}

// A NewConn call for a peer whose connection is initializing returns that
// connection only once its OnNewConn returns.
func TestNewConnWaitsForOnNewConn(t *testing.T) {
	remote := &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 12345}
	var block atomic.Pointer[net.UDPAddr]
	block.Store(remote)
	started := make(chan *client.Conn, 1)
	release := make(chan struct{})
	s, _, _ := newInitTestServer(t, &block, started, release)

	results := make(chan *client.Conn, 2)
	newConn := func() {
		cc, err := s.NewConn(remote)
		if err != nil {
			t.Errorf("NewConn: %v", err)
		}
		results <- cc
	}
	go newConn()
	receiveWithin(t, started, "OnNewConn")
	go newConn()
	select {
	case <-results:
		t.Fatal("NewConn returned before OnNewConn returned")
	case <-time.After(50 * time.Millisecond):
	}
	close(release)
	first, second := receiveWithin(t, results, "NewConn"), receiveWithin(t, results, "NewConn")
	require.NotNil(t, first)
	require.Same(t, first, second)
}

// A NewConn call that waits for a connection which its OnNewConn closes gets a
// new connection, initialized by a call of its own.
func TestNewConnReplacesConnectionClosedByOnNewConn(t *testing.T) {
	listener, _ := newEvictionListener(t)
	s := New()
	remote := &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 12345}
	started := make(chan struct{})
	release := make(chan struct{})
	var calls atomic.Int32
	s.cfg.OnNewConn = func(cc *client.Conn) {
		if calls.Add(1) > 1 {
			return
		}
		close(started)
		<-release
		_ = cc.Close()
	}
	serveInitTestServer(t, s, listener)

	first := make(chan *client.Conn, 1)
	go func() {
		cc, _ := s.NewConn(remote)
		first <- cc
	}()
	receiveWithin(t, started, "OnNewConn")
	second := make(chan *client.Conn, 1)
	go func() {
		cc, err := s.NewConn(remote)
		if err != nil {
			t.Errorf("NewConn: %v", err)
		}
		second <- cc
	}()
	select {
	case <-second:
		t.Fatal("NewConn returned before OnNewConn returned")
	case <-time.After(50 * time.Millisecond):
	}
	close(release)
	receiveWithin(t, first, "the first NewConn")
	cc := receiveWithin(t, second, "the second NewConn")
	require.NotNil(t, cc)
	require.NoError(t, cc.Context().Err())
	require.Equal(t, int32(2), calls.Load())
}

// Stop wakes a NewConn call waiting for an initializing connection, and the
// connection's held datagrams do not keep anything running.
func TestStopWakesNewConnWaitingForOnNewConn(t *testing.T) {
	remote := &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 12345}
	var block atomic.Pointer[net.UDPAddr]
	block.Store(remote)
	started := make(chan *client.Conn, 1)
	release := make(chan struct{})
	defer close(release)
	s, _, _ := newInitTestServer(t, &block, started, release)

	go func() { _, _ = s.NewConn(remote) }()
	receiveWithin(t, started, "OnNewConn")
	waited := make(chan error, 1)
	go func() {
		_, err := s.NewConn(remote)
		waited <- err
	}()
	select {
	case err := <-waited:
		t.Fatalf("NewConn returned before OnNewConn returned: %v", err)
	case <-time.After(50 * time.Millisecond):
	}
	s.Stop()
	select {
	case err := <-waited:
		require.Error(t, err)
	case <-time.After(5 * time.Second):
		t.Fatal("Stop did not wake the waiting NewConn")
	}
}

// Datagrams held for a connection that its OnNewConn closes are dropped, not
// handled on the closed connection; the peer's next datagram gets a new one.
func TestServerDropsHeldDatagramsOfConnectionClosedByOnNewConn(t *testing.T) {
	peer, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	require.NoError(t, err)
	defer peer.Close()
	var block atomic.Pointer[net.UDPAddr]
	block.Store(peer.LocalAddr().(*net.UDPAddr))
	started := make(chan *client.Conn, 1)
	release := make(chan struct{})
	s, laddr, handled := newInitTestServer(t, &block, started, release)

	newConnDone := make(chan struct{})
	go func() {
		defer close(newConnDone)
		_, _ = s.NewConn(peer.LocalAddr().(*net.UDPAddr))
	}()
	cc := receiveWithin(t, started, "OnNewConn")
	_, err = peer.WriteToUDP(initTestRequest(t, 1, "/held"), laddr)
	require.NoError(t, err)
	require.Eventually(t, func() bool {
		s.connsMutex.Lock()
		defer s.connsMutex.Unlock()
		init := s.initializing[cc]
		return init != nil && len(init.pending) == 1
	}, 5*time.Second, time.Millisecond)

	require.NoError(t, cc.Close())
	block.Store(nil)
	close(release)
	receiveWithin(t, newConnDone, "NewConn")
	select {
	case path := <-handled:
		t.Fatalf("held request %v handled on a closed connection", path)
	case <-time.After(50 * time.Millisecond):
	}
	s.connsMutex.Lock()
	require.Empty(t, s.initializing)
	s.connsMutex.Unlock()

	_, err = peer.WriteToUDP(initTestRequest(t, 2, "/next"), laddr)
	require.NoError(t, err)
	require.Equal(t, "/next", receiveWithin(t, handled, "the next request"))
	require.Equal(t, codes.Content, readReply(t, peer).Code())
}
