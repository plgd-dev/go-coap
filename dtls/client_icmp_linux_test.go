package dtls_test

import (
	"bytes"
	"context"
	"errors"
	"net"
	"os"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	piondtlsv4 "github.com/pion/dtls/v4"
	"github.com/plgd-dev/go-coap/v3/dtls"
	"github.com/plgd-dev/go-coap/v3/internal/packetconn"
	"github.com/plgd-dev/go-coap/v3/message"
	"github.com/plgd-dev/go-coap/v3/message/codes"
	"github.com/plgd-dev/go-coap/v3/mux"
	coapNet "github.com/plgd-dev/go-coap/v3/net"
	"github.com/plgd-dev/go-coap/v3/net/blockwise"
	"github.com/plgd-dev/go-coap/v3/options"
	"github.com/plgd-dev/go-coap/v3/pkg/runner/periodic"
	"github.com/plgd-dev/go-coap/v3/udp"
	"github.com/plgd-dev/go-coap/v3/udp/client"
	"github.com/stretchr/testify/require"
)

// udpRelay forwards datagrams between one client and a server. Its
// client-facing socket can be closed and reopened on the same port, so that
// the client gets an ICMP port unreachable meanwhile, while its server-facing
// socket, and so the DTLS association with the server, stays.
type udpRelay struct {
	back   *net.UDPConn
	frontA *net.UDPAddr

	mutex  sync.Mutex
	front  *net.UDPConn
	client *net.UDPAddr
	wg     sync.WaitGroup
}

func newUDPRelay(t *testing.T, serverAddr string) *udpRelay {
	t.Helper()
	raddr, err := net.ResolveUDPAddr("udp4", serverAddr)
	require.NoError(t, err)
	back, err := net.DialUDP("udp4", nil, raddr)
	require.NoError(t, err)
	front, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	require.NoError(t, err)
	r := &udpRelay{back: back, front: front, frontA: front.LocalAddr().(*net.UDPAddr)}
	r.wg.Add(2)
	go r.forwardToClient()
	go r.forwardToServer(front)
	t.Cleanup(func() {
		r.mutex.Lock()
		_ = r.front.Close()
		r.mutex.Unlock()
		_ = r.back.Close()
		r.wg.Wait()
	})
	return r
}

func (r *udpRelay) forwardToServer(front *net.UDPConn) {
	defer r.wg.Done()
	buf := make([]byte, 2048)
	for {
		n, from, err := front.ReadFromUDP(buf)
		if err != nil {
			return
		}
		r.mutex.Lock()
		r.client = from
		r.mutex.Unlock()
		_, _ = r.back.Write(buf[:n])
	}
}

func (r *udpRelay) forwardToClient() {
	defer r.wg.Done()
	buf := make([]byte, 2048)
	for {
		n, err := r.back.Read(buf)
		if err != nil {
			if errors.Is(err, net.ErrClosed) {
				return
			}
			continue
		}
		r.mutex.Lock()
		front, client := r.front, r.client
		r.mutex.Unlock()
		if client != nil {
			_, _ = front.WriteToUDP(buf[:n], client)
		}
	}
}

func (r *udpRelay) closeFront(t *testing.T) {
	r.mutex.Lock()
	defer r.mutex.Unlock()
	require.NoError(t, r.front.Close())
}

func (r *udpRelay) reopenFront(t *testing.T) {
	front, err := net.ListenUDP("udp4", r.frontA)
	require.NoError(t, err)
	r.mutex.Lock()
	r.front = front
	r.mutex.Unlock()
	r.wg.Add(1)
	go r.forwardToServer(front)
}

func icmpTestRouter(t *testing.T) *mux.Router {
	t.Helper()
	router := mux.NewRouter()
	require.NoError(t, router.Handle("/a", mux.HandlerFunc(func(w mux.ResponseWriter, _ *mux.Message) {
		if errS := w.SetResponse(codes.Content, message.TextPlain, bytes.NewReader([]byte("a"))); errS != nil {
			t.Errorf("cannot set response: %v", errS)
		}
	})))
	return router
}

// TestClientSurvivesICMPPortUnreachable verifies that an ICMP port unreachable
// received after the handshake neither ends the DTLS client session nor the
// association: once the peer is reachable again, the same session gets
// responses.
func TestClientSurvivesICMPPortUnreachable(t *testing.T) {
	relay := newUDPRelay(t, serveDTLS(t, options.WithMux(icmpTestRouter(t))))
	var clientErrors errorRecorder
	cc, err := dtls.Dial(relay.frontA.String(), newPSKConfig(), options.WithErrors(clientErrors.record))
	require.NoError(t, err)
	testClientSurvivesICMPPortUnreachable(t, relay, cc, &clientErrors)
}

// TestClientV4SurvivesICMPPortUnreachable mirrors
// TestClientSurvivesICMPPortUnreachable for pion/dtls/v4, over DTLS 1.2 and
// DTLS 1.3.
func TestClientV4SurvivesICMPPortUnreachable(t *testing.T) {
	for _, version := range v4Versions {
		t.Run(version.name, func(t *testing.T) {
			opts := append([]piondtlsv4.Option{v4PSK()}, version.opts...)
			relay := newUDPRelay(t, serveDTLSv4(t, v4ServerOptions(opts...), options.WithMux(icmpTestRouter(t))))
			var clientErrors errorRecorder
			cc, err := dtls.Dial(relay.frontA.String(), v4ClientOptions(opts...), options.WithErrors(clientErrors.record))
			require.NoError(t, err)
			require.IsType(t, &piondtlsv4.Conn{}, cc.NetConn())
			testClientSurvivesICMPPortUnreachable(t, relay, cc, &clientErrors)
		})
	}
}

func testClientSurvivesICMPPortUnreachable(t *testing.T, relay *udpRelay, cc *client.Conn, clientErrors *errorRecorder) {
	defer func() {
		_ = cc.Close()
		<-cc.Done()
	}()

	get := func(timeout time.Duration) error {
		ctx, cancel := context.WithTimeout(context.Background(), timeout)
		defer cancel()
		resp, errG := cc.Get(ctx, "/a")
		if errG != nil {
			return errG
		}
		if resp.Code() != codes.Content {
			return errors.New("unexpected response code " + resp.Code().String())
		}
		return nil
	}
	require.NoError(t, get(Timeout))

	relay.closeFront(t)
	require.Error(t, get(300*time.Millisecond))
	require.Eventually(t, func() bool {
		clientErrors.mutex.Lock()
		defer clientErrors.mutex.Unlock()
		for _, e := range clientErrors.errors {
			if coapNet.IsPeerUnreachableError(e) {
				return true
			}
		}
		return false
	}, Timeout, time.Millisecond, "the ICMP port unreachable was not reported")
	select {
	case <-cc.Done():
		t.Fatal("client session ended after an ICMP port unreachable")
	default:
	}

	relay.reopenFront(t)
	require.NoError(t, get(Timeout))
}

// TestClientSurvivesICMPErrorWithFullSendBuffer verifies that the session also
// outlives an ICMP error that reaches its socket while half or more of the
// send buffer is in use. In that state the runtime poller refuses every read
// until the socket's next event.
func TestClientSurvivesICMPErrorWithFullSendBuffer(t *testing.T) {
	t.Run("v3", func(t *testing.T) {
		testClientSurvivesICMPErrorWithFullSendBuffer(t, serveDTLS(t, options.WithMux(icmpTestRouter(t))),
			func(target string, opts ...udp.Option) (*client.Conn, error) {
				return dtls.Dial(target, newPSKConfig(), opts...)
			})
	})
	for _, version := range v4Versions {
		t.Run(version.name, func(t *testing.T) {
			pionOpts := append([]piondtlsv4.Option{v4PSK()}, version.opts...)
			testClientSurvivesICMPErrorWithFullSendBuffer(t, serveDTLSv4(t, v4ServerOptions(pionOpts...), options.WithMux(icmpTestRouter(t))),
				func(target string, opts ...udp.Option) (*client.Conn, error) {
					return dtls.Dial(target, v4ClientOptions(pionOpts...), opts...)
				})
		})
	}
}

func testClientSurvivesICMPErrorWithFullSendBuffer(t *testing.T, serverAddr string, dial func(string, ...udp.Option) (*client.Conn, error)) {
	relay := newUDPRelay(t, serverAddr)
	var socket syscall.RawConn
	setsockopt := func(level, opt, value int) {
		require.NoError(t, socket.Control(func(fd uintptr) {
			require.NoError(t, syscall.SetsockoptInt(int(fd), level, opt, value))
		}))
	}
	reuse := func(_, _ string, c syscall.RawConn) error {
		socket = c
		setsockopt(syscall.SOL_SOCKET, syscall.SO_REUSEADDR, 1)
		return nil
	}
	// The provoker shares the session's address pair. What it sends draws the
	// ICMP errors, and Linux hands them to whichever socket was bound last.
	provoker, err := (&net.Dialer{Control: reuse}).Dial("udp4", relay.frontA.String())
	require.NoError(t, err)
	defer func() { _ = provoker.Close() }()
	var clientErrors errorRecorder
	cc, err := dial(relay.frontA.String(), options.WithErrors(clientErrors.record),
		options.WithDialer(&net.Dialer{Control: reuse, LocalAddr: provoker.LocalAddr()}))
	require.NoError(t, err)
	defer closeClient(t, cc)
	get := func() error {
		ctx, cancel := context.WithTimeout(context.Background(), Timeout)
		defer cancel()
		_, errG := cc.Get(ctx, "/a")
		return errG
	}
	require.NoError(t, get())
	time.Sleep(100 * time.Millisecond) // no handshake message is in flight any more

	// Like a datagram stuck in a queue, a corked one keeps its share of the
	// send buffer.
	const udpCork = 1
	relay.closeFront(t)
	setsockopt(syscall.SOL_SOCKET, syscall.SO_SNDBUF, 4096)
	setsockopt(syscall.IPPROTO_UDP, udpCork, 1)
	require.NoError(t, socket.Control(func(fd uintptr) {
		_, errW := syscall.Write(int(fd), make([]byte, 6000))
		require.NoError(t, errW)
	}))
	_, err = provoker.Write([]byte{0})
	require.NoError(t, err)
	require.Eventually(t, func() bool { return clientErrors.is(syscall.ECONNREFUSED) }, Timeout, time.Millisecond,
		"the ICMP port unreachable was not reported")
	select {
	case <-cc.Done():
		require.Fail(t, "the session was closed")
	case <-time.After(200 * time.Millisecond):
	}

	setsockopt(syscall.IPPROTO_UDP, udpCork, 0)
	relay.reopenFront(t)
	require.NoError(t, get())
}

// pendingErrorConn is a connected socket whose next writes fail the way they
// do while an ICMP "fragmentation needed" is pending at each of them.
type pendingErrorConn struct {
	net.Conn
	failures atomic.Int32
}

func (c *pendingErrorConn) Write(b []byte) (int, error) {
	if c.failures.Add(-1) >= 0 {
		return 0, &net.OpError{Op: "write", Net: "udp4", Err: os.NewSyscallError("write", syscall.EMSGSIZE)}
	}
	return c.Conn.Write(b)
}

// TestClientV4RetransmitsAfterPendingMessageSizeError verifies that a request
// over a socket that the application dialled is retransmitted when both its
// write and the retry fail with a message size error.
func TestClientV4RetransmitsAfterPendingMessageSizeError(t *testing.T) {
	for _, version := range v4Versions {
		t.Run(version.name, func(t *testing.T) {
			opts := append([]piondtlsv4.Option{v4PSK()}, version.opts...)
			dialed, err := net.Dial("udp4", serveDTLSv4(t, v4ServerOptions(opts...), options.WithMux(icmpTestRouter(t))))
			require.NoError(t, err)
			socket := &pendingErrorConn{Conn: dialed}
			conn, err := piondtlsv4.Client(packetconn.FromConn(socket), dialed.RemoteAddr(), v4ClientOptionList(opts...)...)
			require.NoError(t, err)
			ctx, cancel := context.WithTimeout(context.Background(), Timeout)
			defer cancel()
			var clientErrors errorRecorder
			cc := dtls.ClientV4(conn, options.WithCloseSocket(), options.WithErrors(clientErrors.record),
				options.WithBlockwise(false, blockwise.SZX1024, time.Second),
				options.WithTransmission(1, 50*time.Millisecond, 4),
				options.WithPeriodicRunner(periodic.New(ctx.Done(), 10*time.Millisecond)))
			defer func() {
				_ = cc.Close()
				<-cc.Done()
			}()
			require.NoError(t, cc.Ping(ctx))

			// packetconn repeats each of the two writes once.
			socket.failures.Store(4)
			resp, err := cc.Post(ctx, "/a", message.AppOctets, bytes.NewReader(make([]byte, 1024)))
			require.NoError(t, err)
			require.Equal(t, codes.Content, resp.Code())
			require.True(t, clientErrors.is(syscall.EMSGSIZE))
		})
	}
}
