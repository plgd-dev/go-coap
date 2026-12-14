package server

import (
	"context"
	"errors"
	"fmt"
	"net"
	"strings"
	"sync"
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

// heldPath is the path of a request that the tests send while OnNewConn
// runs, so that it is held.
const heldPath = "/held"

// newInitTestServer serves a server whose OnNewConn blocks for connections
// of block until release is closed.
func newInitTestServer(t *testing.T, block *atomic.Pointer[net.UDPAddr], started chan<- *client.Conn, release <-chan struct{}) (*Server, *net.UDPAddr, <-chan string) {
	t.Helper()
	return newInitTestServerWith(t, func(s *Server) {
		s.cfg.OnNewConn = blockingOnNewConn(block, started, release)
	})
}

// blockingOnNewConn returns an OnNewConn that sends the connections of block
// to started and then blocks until release is closed.
func blockingOnNewConn(block *atomic.Pointer[net.UDPAddr], started chan<- *client.Conn, release <-chan struct{}) OnNewConnFunc {
	return func(cc *client.Conn) {
		if b := block.Load(); b != nil && b.String() == cc.RemoteAddr().String() {
			started <- cc
			<-release
		}
	}
}

// releaseOnCleanup returns a function that closes release, once, and also
// calls it when the test ends. Called after the server is served, it runs
// before the server is stopped, so a failing test does not leave an OnNewConn
// blocked, which Stop would wait for when it runs in the read loop.
func releaseOnCleanup(t *testing.T, release chan struct{}) func() {
	t.Helper()
	unblock := sync.OnceFunc(func() { close(release) })
	t.Cleanup(unblock)
	return unblock
}

// initializingLen returns how many connections are initializing. It does not
// assert under connsMutex, which a failed assertion would leave locked.
func initializingLen(s *Server) int {
	s.connsMutex.Lock()
	defer s.connsMutex.Unlock()
	return len(s.initializing)
}

// newInitTestServerWith serves a server, configured by configure, whose
// handler sends the paths of the requests it handles to the returned channel
// and answers them.
func newInitTestServerWith(t *testing.T, configure func(s *Server)) (*Server, *net.UDPAddr, <-chan string) {
	t.Helper()
	listener, laddr := newEvictionListener(t)
	s := New()
	handled := make(chan string, 64)
	s.cfg.Handler = func(w *responsewriter.ResponseWriter[*client.Conn], r *pool.Message) {
		path, _ := r.Path()
		handled <- path
		_ = w.SetResponse(codes.Content, message.TextPlain, nil)
	}
	configure(s)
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

func initTestMessage(t *testing.T, typ message.Type, mid int32, path string) []byte {
	t.Helper()
	req := pool.NewMessage(context.Background())
	req.SetCode(codes.GET)
	req.SetType(typ)
	req.SetMessageID(mid)
	req.SetToken([]byte{byte(mid >> 8), byte(mid)})
	require.NoError(t, req.SetPath(path))
	data, err := req.MarshalWithEncoder(coder.DefaultCoder)
	require.NoError(t, err)
	return data
}

func initTestRequest(t *testing.T, mid int32, path string) []byte {
	t.Helper()
	return initTestMessage(t, message.Confirmable, mid, path)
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

func newInitTestPeer(t *testing.T) (*net.UDPConn, *net.UDPAddr) {
	t.Helper()
	peer, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	require.NoError(t, err)
	t.Cleanup(func() { _ = peer.Close() })
	return peer, peer.LocalAddr().(*net.UDPAddr)
}

// heldCounts returns how many datagrams are pending and held for cc, and
// whether cc is initializing.
func heldCounts(s *Server, cc *client.Conn) (pending, held int, initializing bool) {
	s.connsMutex.Lock()
	defer s.connsMutex.Unlock()
	init := s.initializing[cc]
	if init == nil {
		return 0, 0, false
	}
	return len(init.pending), init.held, true
}

// requireHeld waits until pending datagrams are pending for cc.
func requireHeld(t *testing.T, s *Server, cc *client.Conn, pending int) {
	t.Helper()
	require.Eventually(t, func() bool {
		p, _, initializing := heldCounts(s, cc)
		return initializing && p == pending
	}, 5*time.Second, time.Millisecond)
}

// syncReadLoop returns once the read loop has read every datagram sent to
// laddr before: it sends a request from another peer and waits until it is
// handled, as the read loop reads datagrams in order.
func syncReadLoop(t *testing.T, laddr *net.UDPAddr, handled <-chan string, mid int32) {
	t.Helper()
	other, err := net.DialUDP("udp4", nil, laddr)
	require.NoError(t, err)
	defer other.Close()
	path := fmt.Sprintf("/sync%d", mid)
	_, err = other.Write(initTestRequest(t, mid, path))
	require.NoError(t, err)
	require.Equal(t, path, receiveWithin(t, handled, path))
	require.Equal(t, codes.Content, readReply(t, other).Code())
}

// startNewConn calls NewConn for addr in a goroutine and returns the channel
// that receives its connection.
func startNewConn(t *testing.T, s *Server, addr *net.UDPAddr) <-chan *client.Conn {
	t.Helper()
	done := make(chan *client.Conn, 1)
	go func() {
		cc, err := s.NewConn(addr)
		if err != nil {
			t.Errorf("NewConn: %v", err)
		}
		done <- cc
	}()
	return done
}

// requireNotReceived fails if ch has a value ready; it does not wait.
func requireNotReceived[T any](t *testing.T, ch <-chan T, what string) {
	t.Helper()
	select {
	case v := <-ch:
		t.Fatalf("%s: %v", what, v)
	default:
	}
}

// A request of a peer whose connection NewConn created is not handled before
// OnNewConn returns, while the read loop keeps serving other peers; the held
// request is handled, and answered, once OnNewConn returns.
func TestServerHoldsDatagramsUntilOnNewConnReturns(t *testing.T) {
	peer, peerAddr := newInitTestPeer(t)
	var block atomic.Pointer[net.UDPAddr]
	block.Store(peerAddr)
	started := make(chan *client.Conn, 1)
	release := make(chan struct{})
	s, laddr, handled := newInitTestServer(t, &block, started, release)
	unblock := releaseOnCleanup(t, release)

	newConnDone := startNewConn(t, s, peerAddr)
	cc := receiveWithin(t, started, "OnNewConn")

	_, err := peer.WriteToUDP(initTestRequest(t, 1, heldPath), laddr)
	require.NoError(t, err)
	// Another peer is served meanwhile, so the held request has been read.
	syncReadLoop(t, laddr, handled, 100)
	requireHeld(t, s, cc, 1)
	requireNotReceived(t, handled, "request handled before OnNewConn returned")
	requireNotReceived(t, newConnDone, "NewConn returned before OnNewConn returned")

	unblock()
	require.Same(t, cc, receiveWithin(t, newConnDone, "NewConn"))
	require.Equal(t, heldPath, receiveWithin(t, handled, "the held request"))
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
	var warned atomic.Bool
	s, _, _ := newInitTestServerWith(t, func(s *Server) {
		s.cfg.OnNewConn = blockingOnNewConn(&block, started, release)
		s.initWaitWarning = time.Millisecond
		s.cfg.Errors = func(err error) {
			if strings.Contains(err.Error(), "NewConn has waited") {
				warned.Store(true)
			}
		}
	})
	unblock := releaseOnCleanup(t, release)

	first := startNewConn(t, s, remote)
	cc := receiveWithin(t, started, "OnNewConn")
	second := startNewConn(t, s, remote)
	// The waiting call reports a long wait, and keeps waiting.
	require.Eventually(t, warned.Load, 5*time.Second, time.Millisecond)
	requireNotReceived(t, first, "NewConn returned before OnNewConn returned")
	requireNotReceived(t, second, "NewConn returned before OnNewConn returned")
	unblock()
	require.Same(t, cc, receiveWithin(t, first, "NewConn"))
	require.Same(t, cc, receiveWithin(t, second, "NewConn"))
}

// A NewConn call that waits for a connection which its OnNewConn closes gets
// the same new connection as the call that created the closed one, initialized
// once more.
func TestNewConnReplacesConnectionClosedByOnNewConn(t *testing.T) {
	remote := &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 12345}
	started := make(chan *client.Conn, 1)
	release := make(chan struct{})
	var calls atomic.Int32
	s, _, _ := newInitTestServerWith(t, func(s *Server) {
		s.cfg.OnNewConn = func(cc *client.Conn) {
			if calls.Add(1) > 1 {
				return
			}
			started <- cc
			<-release
			_ = cc.Close()
		}
	})
	unblock := releaseOnCleanup(t, release)

	first := startNewConn(t, s, remote)
	closed := receiveWithin(t, started, "OnNewConn")
	second := startNewConn(t, s, remote)
	requireNotReceived(t, second, "NewConn returned before OnNewConn returned")
	unblock()
	firstCC := receiveWithin(t, first, "the first NewConn")
	secondCC := receiveWithin(t, second, "the second NewConn")
	require.NotNil(t, firstCC)
	require.NotSame(t, closed, firstCC)
	require.Same(t, firstCC, secondCC)
	require.NoError(t, firstCC.Context().Err())
	require.Equal(t, int32(2), calls.Load())
}

// Stop wakes a NewConn call waiting for an initializing connection, and the
// datagrams held for the connection are freed as it closes, while its
// OnNewConn still runs.
func TestStopWakesNewConnWaitingForOnNewConn(t *testing.T) {
	peer, peerAddr := newInitTestPeer(t)
	var block atomic.Pointer[net.UDPAddr]
	block.Store(peerAddr)
	started := make(chan *client.Conn, 1)
	release := make(chan struct{})
	s, laddr, _ := newInitTestServer(t, &block, started, release)
	releaseOnCleanup(t, release)

	go func() { _, _ = s.NewConn(peerAddr) }()
	cc := receiveWithin(t, started, "OnNewConn")
	_, err := peer.WriteToUDP(initTestRequest(t, 1, heldPath), laddr)
	require.NoError(t, err)
	requireHeld(t, s, cc, 1)
	waited := make(chan error, 1)
	go func() {
		_, err := s.NewConn(peerAddr)
		waited <- err
	}()
	requireNotReceived(t, waited, "NewConn returned before OnNewConn returned")
	s.Stop()
	require.Error(t, receiveWithin(t, waited, "the waiting NewConn"))
	require.Eventually(t, func() bool {
		pending, held, initializing := heldCounts(s, cc)
		return initializing && pending == 0 && held == 0
	}, 5*time.Second, time.Millisecond)
}

// Datagrams held for a connection that its OnNewConn closes are dropped, not
// handled on the closed connection; the peer's next datagram gets a new one.
func TestServerDropsHeldDatagramsOfConnectionClosedByOnNewConn(t *testing.T) {
	peer, peerAddr := newInitTestPeer(t)
	started := make(chan *client.Conn, 1)
	release := make(chan struct{})
	var calls atomic.Int32
	s, laddr, handled := newInitTestServerWith(t, func(s *Server) {
		s.cfg.OnNewConn = func(cc *client.Conn) {
			if calls.Add(1) > 1 {
				return
			}
			started <- cc
			<-release
			_ = cc.Close()
		}
	})
	unblock := releaseOnCleanup(t, release)

	newConnDone := make(chan struct{})
	go func() {
		defer close(newConnDone)
		_, _ = s.NewConn(peerAddr)
	}()
	cc := receiveWithin(t, started, "OnNewConn")
	_, err := peer.WriteToUDP(initTestRequest(t, 1, heldPath), laddr)
	require.NoError(t, err)
	requireHeld(t, s, cc, 1)

	unblock()
	receiveWithin(t, newConnDone, "NewConn")
	require.Zero(t, initializingLen(s))

	_, err = peer.WriteToUDP(initTestRequest(t, 2, "/next"), laddr)
	require.NoError(t, err)
	// The held request would have been handled before the next one.
	require.Equal(t, "/next", receiveWithin(t, handled, "the next request"))
	require.Equal(t, codes.Content, readReply(t, peer).Code())
}

// As many datagrams as the received message queue takes, at least one, are
// held, in order; the rest are dropped and reported as for a full queue.
func TestServerHoldsAtMostQueueSizeDatagrams(t *testing.T) {
	for _, tc := range []struct {
		queueSize int
		held      int
	}{
		{queueSize: 3, held: 3},
		{queueSize: 0, held: 1},
		{queueSize: -1, held: 1},
	} {
		t.Run(fmt.Sprintf("queueSize=%d", tc.queueSize), func(t *testing.T) {
			peer, peerAddr := newInitTestPeer(t)
			var block atomic.Pointer[net.UDPAddr]
			block.Store(peerAddr)
			started := make(chan *client.Conn, 1)
			release := make(chan struct{})
			var queueFull atomic.Int32
			s, laddr, handled := newInitTestServerWith(t, func(s *Server) {
				s.cfg.ReceivedMessageQueueSize = tc.queueSize
				s.cfg.OnNewConn = blockingOnNewConn(&block, started, release)
				s.cfg.Errors = func(err error) {
					if errors.Is(err, client.ErrReceivedMessageQueueFull) {
						queueFull.Add(1)
					}
				}
			})
			unblock := releaseOnCleanup(t, release)

			newConnDone := startNewConn(t, s, peerAddr)
			cc := receiveWithin(t, started, "OnNewConn")
			const sent = 5
			for i := range sent {
				_, err := peer.WriteToUDP(initTestRequest(t, int32(i+1), fmt.Sprintf("/%d", i+1)), laddr)
				require.NoError(t, err)
			}
			syncReadLoop(t, laddr, handled, 100)
			pending, held, _ := heldCounts(s, cc)
			require.Equal(t, tc.held, pending)
			require.Equal(t, tc.held, held)
			require.Eventually(t, func() bool { return queueFull.Load() > 0 }, 5*time.Second, time.Millisecond)

			unblock()
			require.Same(t, cc, receiveWithin(t, newConnDone, "NewConn"))
			for i := range tc.held {
				require.Equal(t, fmt.Sprintf("/%d", i+1), receiveWithin(t, handled, "a held request"))
			}
			// The handler can run before the drain frees the last held slot,
			// so wait until the connection is no longer initializing.
			require.Eventually(t, func() bool { return initializingLen(s) == 0 }, 5*time.Second, time.Millisecond)
			_, err := peer.WriteToUDP(initTestRequest(t, sent+1, "/after"), laddr)
			require.NoError(t, err)
			// A dropped request would have been handled before this one.
			require.Equal(t, "/after", receiveWithin(t, handled, "the request after OnNewConn"))
		})
	}
}

// Held datagrams are handled in order of arrival, also relative to datagrams
// that arrive while the held ones are processed.
func TestServerProcessesHeldDatagramsInOrder(t *testing.T) {
	peer, peerAddr := newInitTestPeer(t)
	var block atomic.Pointer[net.UDPAddr]
	block.Store(peerAddr)
	started := make(chan *client.Conn, 1)
	release := make(chan struct{})
	s, laddr, handled := newInitTestServerWith(t, func(s *Server) {
		s.cfg.ReceivedMessageQueueSize = 32
		s.cfg.OnNewConn = blockingOnNewConn(&block, started, release)
	})
	unblock := releaseOnCleanup(t, release)

	newConnDone := startNewConn(t, s, peerAddr)
	cc := receiveWithin(t, started, "OnNewConn")
	const held, more = 8, 8
	for i := range held {
		_, err := peer.WriteToUDP(initTestRequest(t, int32(i+1), fmt.Sprintf("/%d", i+1)), laddr)
		require.NoError(t, err)
	}
	requireHeld(t, s, cc, held)
	unblock()
	for i := held; i < held+more; i++ {
		_, err := peer.WriteToUDP(initTestRequest(t, int32(i+1), fmt.Sprintf("/%d", i+1)), laddr)
		require.NoError(t, err)
	}
	require.Same(t, cc, receiveWithin(t, newConnDone, "NewConn"))
	for i := range held + more {
		require.Equal(t, fmt.Sprintf("/%d", i+1), receiveWithin(t, handled, "a request"))
	}
}

// A callback that processing a held datagram runs, here a RequestMonitor, may
// call NewConn for the peer: it returns the connection, as OnNewConn has
// returned, while the held datagrams are still being processed.
func TestNewConnFromCallbackOfHeldDatagram(t *testing.T) {
	peer, peerAddr := newInitTestPeer(t)
	var block atomic.Pointer[net.UDPAddr]
	block.Store(peerAddr)
	started := make(chan *client.Conn, 1)
	release := make(chan struct{})
	monitorConn := make(chan *client.Conn, 1)
	s, laddr, handled := newInitTestServerWith(t, func(s *Server) {
		s.cfg.OnNewConn = blockingOnNewConn(&block, started, release)
		s.cfg.RequestMonitor = func(_ *client.Conn, req *pool.Message) (bool, error) {
			if path, _ := req.Path(); path == heldPath {
				cc, err := s.NewConn(peerAddr)
				if err != nil {
					return false, err
				}
				monitorConn <- cc
			}
			return false, nil
		}
	})
	unblock := releaseOnCleanup(t, release)

	newConnDone := startNewConn(t, s, peerAddr)
	cc := receiveWithin(t, started, "OnNewConn")
	_, err := peer.WriteToUDP(initTestRequest(t, 1, heldPath), laddr)
	require.NoError(t, err)
	requireHeld(t, s, cc, 1)

	unblock()
	require.Same(t, cc, receiveWithin(t, monitorConn, "NewConn of the request monitor"))
	require.Same(t, cc, receiveWithin(t, newConnDone, "NewConn"))
	require.Equal(t, heldPath, receiveWithin(t, handled, "the held request"))
	require.Equal(t, codes.Content, readReply(t, peer).Code())
	// The held datagrams are processed by a goroutine of their own, which
	// drops the init state once they are.
	require.Eventually(t, func() bool { return initializingLen(s) == 0 }, 5*time.Second, time.Millisecond)
}

// NewConn returns once OnNewConn returns, before the datagrams held meanwhile
// are processed, so a RequestMonitor of a held request may wait for what the
// caller does after NewConn returns. Datagrams the peer sends while the held
// ones are processed are held too, and handled after them.
func TestNewConnDoesNotWaitForHeldDatagrams(t *testing.T) {
	peer, peerAddr := newInitTestPeer(t)
	var block atomic.Pointer[net.UDPAddr]
	block.Store(peerAddr)
	started := make(chan *client.Conn, 1)
	release := make(chan struct{})
	ready := make(chan struct{})
	monitoring := make(chan struct{})
	s, laddr, handled := newInitTestServerWith(t, func(s *Server) {
		s.cfg.OnNewConn = blockingOnNewConn(&block, started, release)
		s.cfg.RequestMonitor = func(_ *client.Conn, req *pool.Message) (bool, error) {
			if path, _ := req.Path(); path == heldPath {
				close(monitoring)
				<-ready
			}
			return false, nil
		}
	})
	// Registered after the server, so it runs before the server is stopped.
	publish := sync.OnceFunc(func() { close(ready) })
	t.Cleanup(publish)
	unblock := releaseOnCleanup(t, release)

	newConnDone := startNewConn(t, s, peerAddr)
	cc := receiveWithin(t, started, "OnNewConn")
	_, err := peer.WriteToUDP(initTestRequest(t, 1, heldPath), laddr)
	require.NoError(t, err)
	requireHeld(t, s, cc, 1)

	unblock()
	// NewConn returns while the request monitor of the held request waits
	// for what is published only after NewConn returns.
	require.Same(t, cc, receiveWithin(t, newConnDone, "NewConn"))
	receiveWithin(t, monitoring, "the request monitor of the held request")

	// A request sent meanwhile is held, not processed by the read loop.
	_, err = peer.WriteToUDP(initTestRequest(t, 2, "/later"), laddr)
	require.NoError(t, err)
	requireHeld(t, s, cc, 1)
	requireNotReceived(t, handled, "request handled before the held one")

	publish()
	require.Equal(t, heldPath, receiveWithin(t, handled, "the held request"))
	require.Equal(t, "/later", receiveWithin(t, handled, "the later request"))
	require.Eventually(t, func() bool { return initializingLen(s) == 0 }, 5*time.Second, time.Millisecond)
}

// Stop while a goroutine processes held datagrams: Serve returns only once
// the processing of the datagram being processed has finished, here its
// RequestMonitor and then the Errors callback that reports the monitor's
// error, and the datagrams behind it, taken with it or held after it, are
// dropped, not processed. The drain has returned and the init state is gone
// once Serve returns.
func TestServeWaitsForDrainOfHeldDatagrams(t *testing.T) {
	errMonitor := errors.New("monitor refused the held request")
	peer, peerAddr := newInitTestPeer(t)
	var block atomic.Pointer[net.UDPAddr]
	block.Store(peerAddr)
	started := make(chan *client.Conn, 1)
	release := make(chan struct{})
	monitoring := make(chan struct{})
	resume := make(chan struct{})
	reporting := make(chan struct{})
	reported := make(chan struct{})
	var monitoredMutex sync.Mutex
	var monitored []string
	listener, laddr := newEvictionListener(t)
	s := New()
	handled := make(chan string, 64)
	s.cfg.Handler = func(w *responsewriter.ResponseWriter[*client.Conn], r *pool.Message) {
		path, _ := r.Path()
		handled <- path
		_ = w.SetResponse(codes.Content, message.TextPlain, nil)
	}
	s.cfg.OnNewConn = blockingOnNewConn(&block, started, release)
	s.cfg.RequestMonitor = func(_ *client.Conn, req *pool.Message) (bool, error) {
		path, _ := req.Path()
		monitoredMutex.Lock()
		monitored = append(monitored, path)
		monitoredMutex.Unlock()
		if path == heldPath {
			close(monitoring)
			<-resume
			return false, errMonitor
		}
		return false, nil
	}
	s.cfg.Errors = func(err error) {
		if errors.Is(err, errMonitor) {
			close(reporting)
			<-reported
		}
	}
	served := make(chan error, 1)
	go func() { served <- s.Serve(listener) }()
	// Registered after Serve has started, so they run first if the test fails.
	unresume := sync.OnceFunc(func() { close(resume) })
	unreport := sync.OnceFunc(func() { close(reported) })
	t.Cleanup(func() {
		unresume()
		unreport()
		s.Stop()
	})
	unblock := releaseOnCleanup(t, release)
	require.Eventually(t, func() bool { return s.getListener() != nil }, 5*time.Second, time.Millisecond)

	newConnDone := startNewConn(t, s, peerAddr)
	cc := receiveWithin(t, started, "OnNewConn")
	for i, path := range []string{heldPath, "/taken1", "/taken2"} {
		_, err := peer.WriteToUDP(initTestRequest(t, int32(i+1), path), laddr)
		require.NoError(t, err)
	}
	requireHeld(t, s, cc, 3)
	unblock()
	require.Same(t, cc, receiveWithin(t, newConnDone, "NewConn"))
	// The drain took all three datagrams and blocks in the monitor of the
	// first one; a datagram sent meanwhile is held behind them.
	receiveWithin(t, monitoring, "the request monitor of the held request")
	_, err := peer.WriteToUDP(initTestRequest(t, 4, "/pending"), laddr)
	require.NoError(t, err)
	requireHeld(t, s, cc, 1)

	stopped := make(chan struct{})
	go func() {
		s.Stop()
		close(stopped)
	}()
	receiveWithin(t, stopped, "Stop")
	require.Error(t, cc.Context().Err())
	// Serve waits for the drain, which waits for the monitor and then for
	// the Errors callback.
	requireServing := func() {
		t.Helper()
		select {
		case err := <-served:
			t.Fatalf("Serve returned while a held datagram was being processed: %v", err)
		case <-time.After(50 * time.Millisecond):
		}
	}
	requireServing()
	unresume()
	receiveWithin(t, reporting, "the report of the monitor's error")
	requireServing()
	unreport()
	require.NoError(t, receiveWithin(t, served, "Serve"))
	drained := make(chan struct{})
	go func() {
		s.drains.Wait()
		close(drained)
	}()
	receiveWithin(t, drained, "the drain")
	require.Equal(t, 0, initializingLen(s))
	monitoredMutex.Lock()
	require.Equal(t, []string{heldPath}, monitored)
	monitoredMutex.Unlock()
	for {
		select {
		case path := <-handled:
			require.Equal(t, heldPath, path, "a datagram behind the monitored one was handled")
		default:
			return
		}
	}
}

// A datagram that has the message ID of a held confirmable one but other
// bytes, such as a valid request after a malformed one that the connection
// rejects without recording its message ID, is held too, while
// retransmissions of either are not.
func TestServerHoldsOtherDatagramWithHeldMessageID(t *testing.T) {
	peer, peerAddr := newInitTestPeer(t)
	var block atomic.Pointer[net.UDPAddr]
	block.Store(peerAddr)
	started := make(chan *client.Conn, 1)
	release := make(chan struct{})
	s, laddr, handled := newInitTestServerWith(t, func(s *Server) {
		s.cfg.ReceivedMessageQueueSize = 8
		s.cfg.OnNewConn = blockingOnNewConn(&block, started, release)
	})
	unblock := releaseOnCleanup(t, release)

	newConnDone := startNewConn(t, s, peerAddr)
	cc := receiveWithin(t, started, "OnNewConn")
	// A payload marker without a payload: the message cannot be decoded.
	malformed := []byte{0x40, 0x01, 0x12, 0x34, 0xff}
	valid := initTestRequest(t, 0x1234, "/valid")
	for _, d := range [][]byte{malformed, malformed, valid, valid} {
		_, err := peer.WriteToUDP(d, laddr)
		require.NoError(t, err)
	}
	syncReadLoop(t, laddr, handled, 100)
	pending, held, _ := heldCounts(s, cc)
	require.Equal(t, 2, pending, "a retransmission is held again, or another datagram is not")
	require.Equal(t, 2, held)
	require.Equal(t, 2, heldCONCount(s, cc))

	unblock()
	require.Same(t, cc, receiveWithin(t, newConnDone, "NewConn"))
	require.Equal(t, "/valid", receiveWithin(t, handled, "the valid request"))
	// The malformed message may be answered by a reset; the valid one is
	// answered by its response.
	for {
		resp := readReply(t, peer)
		if resp.Type() == message.Reset {
			continue
		}
		require.Equal(t, codes.Content, resp.Code())
		require.Equal(t, int32(0x1234), resp.MessageID())
		break
	}
	requireNotReceived(t, handled, "a request handled twice")
}

// A NewConn call for a peer whose connection the read loop created waits
// until OnNewConn, which runs in the read loop, returns, and gets that
// connection; the request that created it is handled only then.
func TestNewConnWaitsForOnNewConnInReadLoop(t *testing.T) {
	peer, peerAddr := newInitTestPeer(t)
	var block atomic.Pointer[net.UDPAddr]
	block.Store(peerAddr)
	started := make(chan *client.Conn, 1)
	release := make(chan struct{})
	s, laddr, handled := newInitTestServer(t, &block, started, release)
	unblock := releaseOnCleanup(t, release)

	_, err := peer.WriteToUDP(initTestRequest(t, 1, "/first"), laddr)
	require.NoError(t, err)
	cc := receiveWithin(t, started, "OnNewConn")
	newConnDone := startNewConn(t, s, peerAddr)
	require.Eventually(t, func() bool {
		s.connsMutex.Lock()
		defer s.connsMutex.Unlock()
		c := s.closerLocked(cc)
		return c != nil && c.pins == 1
	}, 5*time.Second, time.Millisecond, "NewConn did not find the connection")
	requireNotReceived(t, newConnDone, "NewConn returned before OnNewConn returned")
	requireNotReceived(t, handled, "request handled before OnNewConn returned")

	unblock()
	require.Same(t, cc, receiveWithin(t, newConnDone, "NewConn"))
	require.Equal(t, "/first", receiveWithin(t, handled, "the request"))
	require.Equal(t, codes.Content, readReply(t, peer).Code())
}

// A panic in OnNewConn closes the connection and drops its held datagrams;
// the panic reaches the NewConn caller, and a NewConn call that waited gets a
// new connection.
func TestServerClosesConnectionWhoseOnNewConnPanics(t *testing.T) {
	peer, peerAddr := newInitTestPeer(t)
	started := make(chan *client.Conn, 1)
	release := make(chan struct{})
	var calls atomic.Int32
	s, laddr, handled := newInitTestServerWith(t, func(s *Server) {
		s.cfg.OnNewConn = func(cc *client.Conn) {
			if calls.Add(1) > 1 {
				return
			}
			started <- cc
			<-release
			panic("OnNewConn failed")
		}
	})
	unblock := releaseOnCleanup(t, release)

	panicked := make(chan any, 1)
	go func() {
		defer func() { panicked <- recover() }()
		_, _ = s.NewConn(peerAddr)
	}()
	cc := receiveWithin(t, started, "OnNewConn")
	_, err := peer.WriteToUDP(initTestRequest(t, 1, heldPath), laddr)
	require.NoError(t, err)
	requireHeld(t, s, cc, 1)
	waiting := startNewConn(t, s, peerAddr)
	requireNotReceived(t, waiting, "NewConn returned before OnNewConn returned")

	unblock()
	require.Equal(t, "OnNewConn failed", receiveWithin(t, panicked, "the panic"))
	require.Error(t, cc.Context().Err(), "the connection is still open")
	replacement := receiveWithin(t, waiting, "the waiting NewConn")
	require.NotNil(t, replacement)
	require.NotSame(t, cc, replacement)
	require.NoError(t, replacement.Context().Err())
	require.Zero(t, initializingLen(s))

	_, err = peer.WriteToUDP(initTestRequest(t, 2, "/next"), laddr)
	require.NoError(t, err)
	// The held request would have been handled before the next one.
	require.Equal(t, "/next", receiveWithin(t, handled, "the next request"))
}

// Connections of many peers initialize concurrently, each holding its own
// datagrams, which are handled once its own OnNewConn returns.
func TestServerInitializesConnectionsConcurrently(t *testing.T) {
	const peers = 8
	release := make(chan struct{})
	started := make(chan *client.Conn, peers)
	s, laddr, handled := newInitTestServerWith(t, func(s *Server) {
		s.cfg.OnNewConn = func(cc *client.Conn) {
			started <- cc
			<-release
		}
	})
	unblock := releaseOnCleanup(t, release)

	type peerState struct {
		conn *net.UDPConn
		done <-chan *client.Conn
	}
	states := make([]peerState, peers)
	for i := range states {
		conn, addr := newInitTestPeer(t)
		states[i] = peerState{conn: conn, done: startNewConn(t, s, addr)}
	}
	conns := make(map[string]*client.Conn, peers)
	for range peers {
		cc := receiveWithin(t, started, "OnNewConn")
		conns[cc.RemoteAddr().String()] = cc
	}
	for i, st := range states {
		_, err := st.conn.WriteToUDP(initTestRequest(t, int32(i+1), fmt.Sprintf("/%d", i+1)), laddr)
		require.NoError(t, err)
	}
	for _, st := range states {
		requireHeld(t, s, conns[st.conn.LocalAddr().String()], 1)
	}
	requireNotReceived(t, handled, "request handled before OnNewConn returned")

	unblock()
	paths := make(map[string]bool, peers)
	for range peers {
		paths[receiveWithin(t, handled, "a held request")] = true
	}
	for i, st := range states {
		require.True(t, paths[fmt.Sprintf("/%d", i+1)])
		require.Same(t, conns[st.conn.LocalAddr().String()], receiveWithin(t, st.done, "NewConn"))
		require.Equal(t, codes.Content, readReply(t, st.conn).Code())
	}
}

// newInitializingConn returns a connection of a server whose received
// message queue takes queueSize messages, initializing as NewConn leaves it
// while its OnNewConn runs.
func newInitializingConn(t *testing.T, queueSize int) (*Server, *coapNet.UDPConn, *client.Conn) {
	t.Helper()
	listener, _ := newEvictionListener(t)
	s := New(configOption(func(cfg *Config) { cfg.ReceivedMessageQueueSize = queueSize }))
	t.Cleanup(s.Stop)
	remote := &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 12345}
	cc, created, err := s.getOrCreateConnOn(listener, remote, listener.LocalAddr().(*net.UDPAddr), 0, connLookup{create: true, received: true})
	require.NoError(t, err)
	require.True(t, created)
	return s, listener, cc
}

// takePending takes the pending datagrams of cc as drainHeld does.
func takePending(s *Server, cc *client.Conn) (*connInit, []heldDatagram) {
	s.connsMutex.Lock()
	defer s.connsMutex.Unlock()
	init := s.initializing[cc]
	taken := init.pending
	init.pending = nil
	return init, taken
}

// heldCONCount returns how many confirmable message IDs are held for cc.
func heldCONCount(s *Server, cc *client.Conn) int {
	s.connsMutex.Lock()
	defer s.connsMutex.Unlock()
	return len(s.initializing[cc].heldCON)
}

// The held datagrams are bounded also while drainHeld processes the ones it
// has taken; a retransmission of a held confirmable datagram, that is one with
// its message ID, is not held again, and a closed connection holds nothing and
// frees what it held.
func TestHoldForInitAccounting(t *testing.T) {
	s, listener, cc := newInitializingConn(t, 2)

	require.Equal(t, int32(1), s.initializingCount.Load())
	con := initTestRequest(t, 1, "/con")
	non := initTestMessage(t, message.NonConfirmable, 2, "/non")
	require.True(t, s.holdForInit(cc, nil, con))
	require.True(t, s.holdForInit(cc, nil, con), "a retransmission is taken")
	pending, held, _ := heldCounts(s, cc)
	require.Equal(t, 1, pending, "a retransmission is held again")
	require.Equal(t, 1, held)
	require.True(t, s.holdForInit(cc, nil, non))
	require.True(t, s.holdForInit(cc, nil, initTestRequest(t, 3, "/full")))
	pending, held, _ = heldCounts(s, cc)
	require.Equal(t, 2, pending)
	require.Equal(t, 2, held)
	require.Equal(t, 1, heldCONCount(s, cc), "a datagram dropped for the limit is not recorded as held")

	// drainHeld takes the pending datagrams: they still count.
	init, taken := takePending(s, cc)
	require.True(t, s.holdForInit(cc, nil, initTestRequest(t, 4, "/full")))
	pending, held, _ = heldCounts(s, cc)
	require.Equal(t, 0, pending, "a datagram is held beyond the limit")
	require.Equal(t, 2, held)

	// Once the connection is closed, the taken datagrams are dropped and
	// nothing more is held.
	require.NoError(t, cc.Close())
	s.processHeld(listener, cc, init, taken)
	pending, held, _ = heldCounts(s, cc)
	require.Equal(t, 0, pending)
	require.Equal(t, 0, held)
	require.Equal(t, 0, heldCONCount(s, cc))
	require.True(t, s.holdForInit(cc, nil, initTestRequest(t, 5, "/closed")))
	pending, held, _ = heldCounts(s, cc)
	require.Equal(t, 0, pending)
	require.Equal(t, 0, held)

	s.finishInit(listener, cc)
	_, _, initializing := heldCounts(s, cc)
	require.False(t, initializing)
	require.Equal(t, int32(0), s.initializingCount.Load())
	require.False(t, s.holdForInit(cc, nil, con), "an initialized connection holds a datagram")
}

// A retransmission of a confirmable datagram that drainHeld has taken, but
// not processed yet, is not held again; once the original is processed, the
// connection detects duplicates itself, so the message ID is held again.
func TestHoldForInitDropsRetransmissionOfTakenDatagram(t *testing.T) {
	s, listener, cc := newInitializingConn(t, 4)

	con := initTestRequest(t, 1, "/con")
	require.True(t, s.holdForInit(cc, nil, con))
	require.True(t, s.holdForInit(cc, nil, initTestMessage(t, message.NonConfirmable, 2, "/non")))
	init, taken := takePending(s, cc)
	require.Len(t, taken, 2)

	require.True(t, s.holdForInit(cc, nil, con), "a retransmission is taken")
	pending, held, _ := heldCounts(s, cc)
	require.Equal(t, 0, pending, "a retransmission of a taken datagram is held again")
	require.Equal(t, 2, held)

	s.processHeld(listener, cc, init, taken)
	pending, held, _ = heldCounts(s, cc)
	require.Equal(t, 0, pending)
	require.Equal(t, 0, held)
	require.Equal(t, 0, heldCONCount(s, cc))

	require.True(t, s.holdForInit(cc, nil, con))
	pending, held, _ = heldCounts(s, cc)
	require.Equal(t, 1, pending, "the message ID of a processed datagram is not held again")
	require.Equal(t, 1, held)
}

// A datagram without a well-formed confirmable header is never taken for a
// duplicate: each copy is held.
func TestHoldForInitHoldsMalformedDatagramsAgain(t *testing.T) {
	malformed := [][]byte{
		{0x40, 0x01, 0x00},             // shorter than a header
		{0x00, 0x01, 0x00, 0x07},       // version 0
		{0xc0, 0x01, 0x00, 0x07},       // version 3
		{0x49, 0x01, 0x00, 0x07, 0xaa}, // token length 9
		{0x42, 0x01, 0x00, 0x07, 0xaa}, // token cut short
	}
	s, _, cc := newInitializingConn(t, 2*len(malformed))
	for _, d := range malformed {
		require.True(t, s.holdForInit(cc, nil, d))
		require.True(t, s.holdForInit(cc, nil, d))
	}
	pending, held, _ := heldCounts(s, cc)
	require.Equal(t, 2*len(malformed), pending)
	require.Equal(t, 2*len(malformed), held)
	require.Equal(t, 0, heldCONCount(s, cc))
}

// Only a well-formed confirmable message is recognized as one that the peer
// retransmits, by its message ID, so only such a datagram is not held twice.
func TestConfirmableMID(t *testing.T) {
	mid, ok := confirmableMID(initTestRequest(t, 0x1234, "/a"))
	require.True(t, ok)
	require.Equal(t, uint16(0x1234), mid)
	mid, ok = confirmableMID([]byte{0x40, 0x00, 0xab, 0xcd}) // empty message
	require.True(t, ok)
	require.Equal(t, uint16(0xabcd), mid)
	mid, ok = confirmableMID([]byte{0x48, 0x01, 0x00, 0x07, 1, 2, 3, 4, 5, 6, 7, 8})
	require.True(t, ok)
	require.Equal(t, uint16(7), mid)

	for name, d := range map[string][]byte{
		"non-confirmable": initTestMessage(t, message.NonConfirmable, 1, "/a"),
		"acknowledgement": initTestMessage(t, message.Acknowledgement, 1, "/a"),
		"reset":           initTestMessage(t, message.Reset, 1, "/a"),
		"short":           {0x40, 0x01, 0x00},
		"version 0":       {0x00, 0x01, 0x00, 0x07},
		"version 2":       {0x80, 0x01, 0x00, 0x07},
		"token length 15": {0x4f, 0x01, 0x00, 0x07, 1, 2, 3, 4, 5, 6, 7, 8},
		"token cut short": {0x44, 0x01, 0x00, 0x07, 1, 2, 3},
	} {
		_, ok := confirmableMID(d)
		require.False(t, ok, name)
	}
}
