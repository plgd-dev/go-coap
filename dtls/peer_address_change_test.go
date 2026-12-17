package dtls_test

import (
	"bytes"
	"context"
	"fmt"
	"net"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	piondtls "github.com/pion/dtls/v3"
	"github.com/plgd-dev/go-coap/v3/dtls"
	dtlsServer "github.com/plgd-dev/go-coap/v3/dtls/server"
	"github.com/plgd-dev/go-coap/v3/message"
	"github.com/plgd-dev/go-coap/v3/message/codes"
	"github.com/plgd-dev/go-coap/v3/message/pool"
	coapNet "github.com/plgd-dev/go-coap/v3/net"
	"github.com/plgd-dev/go-coap/v3/net/blockwise"
	"github.com/plgd-dev/go-coap/v3/net/responsewriter"
	"github.com/plgd-dev/go-coap/v3/options"
	"github.com/plgd-dev/go-coap/v3/udp"
	"github.com/plgd-dev/go-coap/v3/udp/client"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type handlerFunc = func(*responsewriter.ResponseWriter[*client.Conn], *pool.Message)

// addressChangingConn is an accepted DTLS connection whose RemoteAddr can be
// moved to another address, as pion/dtls moves it after a valid DTLS
// Connection ID record from a new address (RFC 9146, Section 6). The
// association, and so the records it reads and writes, stays the same.
type addressChangingConn struct {
	*piondtls.Conn
	moved atomic.Pointer[net.UDPAddr]
	// moveOnWrite moves the connection to moveTo before its write number
	// moveOnWrite; zero never moves it.
	writes      atomic.Int32
	moveOnWrite atomic.Int32
	// dropOnWrite drops the write with this number, as a lost datagram;
	// zero drops none.
	dropOnWrite atomic.Int32
	moveTo      *net.UDPAddr
}

func (c *addressChangingConn) RemoteAddr() net.Addr {
	addr := c.moved.Load()
	if addr != nil {
		return addr
	}
	return c.Conn.RemoteAddr()
}

func (c *addressChangingConn) move() { c.moved.Store(c.moveTo) }

// moveBeforeWrite moves the connection before the n-th write from now.
func (c *addressChangingConn) moveBeforeWrite(n int32) {
	c.moveOnWrite.Store(c.writes.Load() + n)
}

func (c *addressChangingConn) Write(b []byte) (int, error) {
	n := c.writes.Add(1)
	if n == c.moveOnWrite.Load() {
		c.move()
	}
	if n == c.dropOnWrite.Load() {
		return len(b), nil
	}
	return c.Conn.Write(b)
}

// addressChangingListener wraps each accepted connection in an
// addressChangingConn and hands it to the test.
type addressChangingListener struct {
	*coapNet.DTLSListener
	accepted chan *addressChangingConn
}

func (l *addressChangingListener) AcceptWithContext(ctx context.Context) (net.Conn, error) {
	conn, err := l.DTLSListener.AcceptWithContext(ctx)
	if err != nil {
		return nil, err
	}
	c := &addressChangingConn{
		Conn:   conn.(*piondtls.Conn),
		moveTo: &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 1},
	}
	l.accepted <- c
	return c, nil
}

type peerAddressChangeEnv struct {
	listener   *addressChangingListener
	serverCC   chan *client.Conn
	dialAddr   func(opts ...udp.Option) (*client.Conn, error)
	clientOpts []udp.Option
}

type peerAddressChangeConfig struct {
	serverHandler handlerFunc
	qBlock        bool
}

// newPeerAddressChangeEnv starts a DTLS server with Block-wise transfers of
// 16-byte blocks, or Q-Block transfers, whose accepted connections can change
// their remote address.
func newPeerAddressChangeEnv(t *testing.T, cfg peerAddressChangeConfig) *peerAddressChangeEnv {
	t.Helper()
	serverCfg, clientCfg, _, err := createDTLSConfig()
	require.NoError(t, err)
	l, err := coapNet.NewDTLSListener("udp4", "127.0.0.1:0", serverCfg)
	require.NoError(t, err)
	env := &peerAddressChangeEnv{
		listener: &addressChangingListener{DTLSListener: l, accepted: make(chan *addressChangingConn, 4)},
		serverCC: make(chan *client.Conn, 4),
		dialAddr: func(opts ...udp.Option) (*client.Conn, error) {
			return dtls.Dial(l.Addr().String(), clientCfg, opts...)
		},
		clientOpts: []udp.Option{options.WithBlockwise(true, blockwise.SZX16, 10*time.Second)},
	}
	serverOpts := []dtlsServer.Option{
		options.WithBlockwise(true, blockwise.SZX16, 10*time.Second),
		options.WithOnNewConn(func(cc *client.Conn) { env.serverCC <- cc }),
	}
	if cfg.qBlock {
		serverOpts = append(serverOpts, options.WithQBlockwise(options.QBlockwiseOnly))
		env.clientOpts = append(env.clientOpts, options.WithQBlockwise(options.QBlockwiseOnly))
	}
	if cfg.serverHandler != nil {
		serverOpts = append(serverOpts, options.WithHandlerFunc(cfg.serverHandler))
	}
	s := dtls.NewServer(serverOpts...)
	done := make(chan error, 1)
	go func() { done <- s.Serve(env.listener) }()
	t.Cleanup(func() {
		s.Stop()
		require.NoError(t, <-done)
	})
	return env
}

// dial connects a client served by handler and returns it with the server
// side of its connection.
func (env *peerAddressChangeEnv) dial(t *testing.T, handler handlerFunc) (*client.Conn, *client.Conn, *addressChangingConn) {
	t.Helper()
	opts := append([]udp.Option{}, env.clientOpts...)
	if handler != nil {
		opts = append(opts, options.WithHandlerFunc(func(w *responsewriter.ResponseWriter[*client.Conn], r *pool.Message) {
			// The Reset that answers the Ping of the handshake reaches the handler too.
			if r.Code() != codes.Empty {
				handler(w, r)
			}
		}))
	}
	cc, err := env.dialAddr(opts...)
	require.NoError(t, err)
	t.Cleanup(func() { _ = cc.Close() })
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	// The handshake runs on the first exchange.
	require.NoError(t, cc.Ping(ctx))
	select {
	case sc := <-env.serverCC:
		return cc, sc, <-env.listener.accepted
	case <-ctx.Done():
		t.Fatal("the server did not accept the connection")
		return nil, nil, nil
	}
}

// readBody returns the body of m, or a description of the error that it
// cannot be read with; it is safe to use in handlers and callbacks.
func readBody(m *pool.Message) string {
	body, err := m.ReadBody()
	if err != nil {
		return fmt.Sprintf("<cannot read body: %v>", err)
	}
	return string(body)
}

// sendNotification sends a notification with token from cc.
func sendNotification(t *testing.T, cc *client.Conn, token message.Token, observe uint32, body string) {
	t.Helper()
	m := cc.AcquireMessage(cc.Context())
	defer cc.ReleaseMessage(m)
	m.SetCode(codes.Content)
	m.SetType(message.NonConfirmable)
	m.SetToken(token)
	m.SetObserve(observe)
	m.SetContentFormat(message.TextPlain)
	m.SetBody(bytes.NewReader([]byte(body)))
	require.NoError(t, cc.WriteMessage(m))
}

var (
	largeBody = bytes.Repeat([]byte("0123456789abcdef"), 8)
	// qBlockBody spans several Q-Block sets of MaxPayloads blocks.
	qBlockBody = bytes.Repeat([]byte("0123456789abcdef"), 40)
)

// A Block2 transfer that a DTLS server requests from its client completes
// when the DTLS layer moves the client to a new address during the transfer:
// the blocks after the move still belong to the same association.
func TestDTLSPeerAddressChangeKeepsBlock2Transfer(t *testing.T) {
	env := newPeerAddressChangeEnv(t, peerAddressChangeConfig{})
	_, sc, conn := env.dial(t, func(w *responsewriter.ResponseWriter[*client.Conn], _ *pool.Message) {
		assert.NoError(t, w.SetResponse(codes.Content, message.TextPlain, bytes.NewReader(largeBody)))
	})
	// The first write requests the first block; the request of the second
	// block, and the responses to it, use the new address.
	conn.moveBeforeWrite(2)

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	resp, err := sc.Get(ctx, "/large")
	require.NoError(t, err)
	require.Equal(t, codes.Content, resp.Code())
	require.Equal(t, string(largeBody), readBody(resp))
	require.Equal(t, conn.moveTo.String(), sc.RemoteAddr().String(), "RemoteAddr must report the current address")
}

// A Block1 upload that a DTLS server receives completes when the DTLS layer
// moves the client to a new address between its blocks.
func TestDTLSPeerAddressChangeKeepsBlock1Upload(t *testing.T) {
	uploads := make(chan string, 4)
	env := newPeerAddressChangeEnv(t, peerAddressChangeConfig{
		serverHandler: func(w *responsewriter.ResponseWriter[*client.Conn], r *pool.Message) {
			uploads <- readBody(r)
			assert.NoError(t, w.SetResponse(codes.Changed, message.TextPlain, nil))
		},
	})
	cc, sc, conn := env.dial(t, nil)
	// The server's first write is the 2.31 Continue of the first block; the
	// blocks after it come from the new address.
	conn.moveBeforeWrite(1)

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	resp, err := cc.Put(ctx, "/upload", message.TextPlain, bytes.NewReader(largeBody))
	require.NoError(t, err)
	require.Equal(t, codes.Changed, resp.Code())
	require.Equal(t, string(largeBody), <-uploads)
	// A duplicate may reach the handler a little after the first upload.
	require.Never(t, func() bool { return len(uploads) > 0 }, 150*time.Millisecond, 10*time.Millisecond,
		"the upload must reach the handler once")
	require.Equal(t, conn.moveTo.String(), sc.RemoteAddr().String())
}

// A large response that a DTLS server serves block by block continues from
// the stored response when the DTLS layer moves the client to a new address
// between its blocks: the handler does not run again for the later blocks.
func TestDTLSPeerAddressChangeKeepsServedBlock2Response(t *testing.T) {
	var calls atomic.Int32
	env := newPeerAddressChangeEnv(t, peerAddressChangeConfig{
		serverHandler: func(w *responsewriter.ResponseWriter[*client.Conn], _ *pool.Message) {
			calls.Add(1)
			assert.NoError(t, w.SetResponse(codes.Content, message.TextPlain, bytes.NewReader(largeBody)))
		},
	})
	cc, sc, conn := env.dial(t, nil)
	// The first write is the first block; the requests of the third and later
	// blocks come from the new address.
	conn.moveBeforeWrite(2)

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	resp, err := cc.Get(ctx, "/large")
	require.NoError(t, err)
	require.Equal(t, codes.Content, resp.Code())
	require.Equal(t, string(largeBody), readBody(resp))
	require.Equal(t, int32(1), calls.Load(), "the later blocks must come from the stored response")
	require.Equal(t, conn.moveTo.String(), sc.RemoteAddr().String())
}

// Q-Block1 uploads and Q-Block2 downloads (RFC 9177) that a DTLS server takes
// part in complete when the DTLS layer moves the client to a new address
// between their sets of blocks.
func TestDTLSPeerAddressChangeKeepsQBlockTransfers(t *testing.T) {
	var gets atomic.Int32
	uploads := make(chan string, 4)
	env := newPeerAddressChangeEnv(t, peerAddressChangeConfig{
		qBlock: true,
		serverHandler: func(w *responsewriter.ResponseWriter[*client.Conn], r *pool.Message) {
			if r.Code() == codes.PUT {
				uploads <- readBody(r)
				assert.NoError(t, w.SetResponse(codes.Changed, message.TextPlain, nil))
				return
			}
			gets.Add(1)
			assert.NoError(t, w.SetResponse(codes.Content, message.TextPlain, bytes.NewReader(qBlockBody)))
		},
	})

	t.Run("Q-Block1", func(t *testing.T) {
		cc, sc, conn := env.dial(t, nil)
		// The server's first write answers the first set of blocks; the later
		// sets come from the new address.
		conn.moveBeforeWrite(1)
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		resp, err := cc.Put(ctx, "/upload", message.TextPlain, bytes.NewReader(qBlockBody))
		require.NoError(t, err)
		require.Equal(t, codes.Changed, resp.Code())
		require.Equal(t, string(qBlockBody), <-uploads)
		require.Equal(t, conn.moveTo.String(), sc.RemoteAddr().String())
	})

	t.Run("Q-Block2", func(t *testing.T) {
		gets.Store(0)
		cc, sc, conn := env.dial(t, nil)
		// The server moves while it sends the first set of blocks, and its
		// third block is lost: the client requests it again from the new
		// address.
		conn.moveBeforeWrite(2)
		conn.dropOnWrite.Store(conn.writes.Load() + 3)
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		resp, err := cc.Get(ctx, "/large")
		require.NoError(t, err)
		require.Equal(t, codes.Content, resp.Code())
		require.Equal(t, string(qBlockBody), readBody(resp))
		require.Equal(t, int32(1), gets.Load(), "the later sets must come from the stored response")
		require.Equal(t, conn.moveTo.String(), sc.RemoteAddr().String())
	})
}

// A Q-Block2 observation (RFC 9177) that a DTLS server serves keeps working
// when the DTLS layer moves the client to a new address: a large notification
// sent across the move is delivered whole, and the deregistration after the
// move cancels the Q-Block observation, so the server cannot notify it again.
func TestDTLSPeerAddressChangeKeepsQBlockObservation(t *testing.T) {
	type registration struct {
		token message.Token
		sc    *client.Conn
	}
	registered := make(chan registration, 1)
	deregistered := make(chan struct{}, 1)
	env := newPeerAddressChangeEnv(t, peerAddressChangeConfig{
		qBlock: true,
		serverHandler: func(w *responsewriter.ResponseWriter[*client.Conn], r *pool.Message) {
			if err := w.SetResponse(codes.Content, message.TextPlain, bytes.NewReader(qBlockBody)); err != nil {
				t.Errorf("cannot set response: %v", err)
				return
			}
			obs, err := r.Observe()
			switch {
			case err != nil:
			case obs == 0:
				w.Message().SetObserve(2)
				registered <- registration{token: append(message.Token(nil), r.Token()...), sc: w.Conn()}
			case obs == 1:
				select {
				case deregistered <- struct{}{}:
				default: // a repeated deregistration must not block the handler
				}
			}
		},
	})
	cc, sc, conn := env.dial(t, nil)

	notifications := make(chan string, 8)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	obs, err := cc.Observe(ctx, "/obs", func(n *pool.Message) {
		notifications <- readBody(n)
	})
	require.NoError(t, err)
	reg := <-registered
	require.Equal(t, string(qBlockBody), <-notifications)

	// The server moves while it sends the first set of blocks of the
	// notification; the later blocks, and the client's requests for them,
	// use the new address.
	conn.moveBeforeWrite(2)
	updated := bytes.Repeat([]byte("fedcba9876543210"), 40)
	notify := func(observe uint32) error {
		m := reg.sc.AcquireMessage(ctx)
		defer reg.sc.ReleaseMessage(m)
		m.SetCode(codes.Content)
		m.SetType(message.NonConfirmable)
		m.SetToken(reg.token)
		m.SetObserve(observe)
		m.SetContentFormat(message.TextPlain)
		m.SetBody(bytes.NewReader(updated))
		return reg.sc.WriteMessage(m)
	}
	require.NoError(t, notify(3))
	select {
	case n := <-notifications:
		require.Equal(t, string(updated), n)
	case <-ctx.Done():
		t.Fatal("the notification transferred across the address change was dropped")
	}
	require.Equal(t, conn.moveTo.String(), sc.RemoteAddr().String())

	require.NoError(t, obs.Cancel(ctx))
	select {
	case <-deregistered:
	case <-ctx.Done():
		t.Fatal("the deregistration did not reach the server")
	}
	require.ErrorIs(t, notify(4), blockwise.ErrQBlockObservationCanceled,
		"the deregistration after the move must cancel the Q-Block observation")
}

// An Observe registration that a DTLS server makes at its client keeps
// receiving notifications after the DTLS layer moves the client to a new
// address.
func TestDTLSPeerAddressChangeKeepsObservation(t *testing.T) {
	env := newPeerAddressChangeEnv(t, peerAddressChangeConfig{})
	registered := make(chan message.Token, 1)
	var representation atomic.Value
	representation.Store("n2")
	cc, sc, conn := env.dial(t, func(w *responsewriter.ResponseWriter[*client.Conn], r *pool.Message) {
		body, _ := representation.Load().(string)
		if err := w.SetResponse(codes.Content, message.TextPlain, bytes.NewReader([]byte(body))); err != nil {
			t.Errorf("cannot set response: %v", err)
		}
		if obs, err := r.Observe(); err == nil && obs == 0 {
			registered <- r.Token()
			w.Message().SetObserve(2)
		}
	})
	notifications := make(chan string, 8)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	obs, err := sc.Observe(ctx, "/obs", func(n *pool.Message) {
		notifications <- readBody(n)
	})
	require.NoError(t, err)
	defer func() { _ = obs.Cancel(ctx) }()
	token := <-registered
	require.Equal(t, "n2", <-notifications)

	// A notification larger than a block is fetched block by block (RFC 7959,
	// Section 2.4). The server's first write requests its second block; the
	// request of the third block, and the responses to it, use the new address.
	conn.moveBeforeWrite(2)
	representation.Store(string(largeBody))
	sendNotification(t, cc, token, 3, string(largeBody))
	select {
	case n := <-notifications:
		require.Equal(t, string(largeBody), n)
	case <-ctx.Done():
		t.Fatal("the notification transferred across the address change was dropped")
	}
	require.Equal(t, conn.moveTo.String(), sc.RemoteAddr().String())
}

// Regression guard: a response or notification that arrives on another DTLS
// connection never completes an exchange or feeds an observation of a
// connection, even with its token. Block-wise and Observe state is kept per
// connection, so this held before connections had an identity of their own;
// the test keeps it so after an address change.
func TestDTLSPeerAssociationRejectsTokenOfAnotherAssociation(t *testing.T) {
	env := newPeerAddressChangeEnv(t, peerAddressChangeConfig{})
	tokens := make(chan message.Token, 2)
	release := make(chan struct{})
	var releaseOnce sync.Once
	defer releaseOnce.Do(func() { close(release) })
	_, scA, connA := env.dial(t, func(w *responsewriter.ResponseWriter[*client.Conn], r *pool.Message) {
		tokens <- r.Token()
		if obs, err := r.Observe(); err == nil && obs == 0 {
			assert.NoError(t, w.SetResponse(codes.Content, message.TextPlain, bytes.NewReader([]byte("a2"))))
			w.Message().SetObserve(2)
			return
		}
		<-release
		assert.NoError(t, w.SetResponse(codes.Content, message.TextPlain, bytes.NewReader([]byte("from A"))))
	})
	ccB, _, _ := env.dial(t, func(w *responsewriter.ResponseWriter[*client.Conn], _ *pool.Message) {
		assert.NoError(t, w.SetResponse(codes.NotFound, message.TextPlain, nil))
	})
	// The connection of A has moved, so neither its address nor the address
	// of B is the one its exchanges were sent to.
	connA.move()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	notifications := make(chan string, 8)
	obs, err := scA.Observe(ctx, "/obs", func(n *pool.Message) {
		notifications <- readBody(n)
	})
	require.NoError(t, err)
	defer func() { _ = obs.Cancel(ctx) }()
	obsToken := <-tokens
	require.Equal(t, "a2", <-notifications)
	sendNotification(t, ccB, obsToken, 9, "spoofed by B")

	type result struct {
		body string
		err  error
	}
	got := make(chan result, 1)
	go func() {
		resp, err := scA.Get(ctx, "/slow")
		if err != nil {
			got <- result{err: err}
			return
		}
		got <- result{body: readBody(resp)}
	}()
	// Get may fail before it sends anything, for example when ctx expires,
	// and then handler A never sees a token.
	var getToken message.Token
	select {
	case getToken = <-tokens:
	case r := <-got:
		t.Fatalf("the request of A ended before it was sent: %+v", r)
	case <-ctx.Done():
		t.Fatalf("the request of A was not sent: %v", ctx.Err())
	}
	m := ccB.AcquireMessage(ctx)
	m.SetCode(codes.Content)
	m.SetType(message.NonConfirmable)
	m.SetToken(getToken)
	m.SetContentFormat(message.TextPlain)
	m.SetBody(bytes.NewReader([]byte("spoofed by B")))
	require.NoError(t, ccB.WriteMessage(m))
	ccB.ReleaseMessage(m)

	select {
	case r := <-got:
		t.Fatalf("the request of A completed with a response of B: %+v", r)
	case n := <-notifications:
		t.Fatalf("the observation of A received a notification of B: %v", n)
	case <-time.After(300 * time.Millisecond):
	}
	releaseOnce.Do(func() { close(release) })
	r := <-got
	require.NoError(t, r.err)
	require.Equal(t, "from A", r.body)
	select {
	case n := <-notifications:
		t.Fatalf("the observation of A received a notification of B: %v", n)
	default:
	}
}

// rebindingRelay forwards datagrams between a DTLS client and server. It
// sends to the client from front until it rebinds, and from rebound after
// that, as a NAT that changes the server's address would. It forwards what
// the client sends to either address.
type rebindingRelay struct {
	front, rebound, back *net.UDPConn
	server               *net.UDPAddr
	client               atomic.Pointer[net.UDPAddr]
	toClient             atomic.Int32
	// rebindOn rebinds before the datagram from the server with this number;
	// zero never rebinds.
	rebindOn  atomic.Int32
	isRebound atomic.Bool
}

func newRebindingRelay(t *testing.T, server *net.UDPAddr) *rebindingRelay {
	t.Helper()
	listen := func() *net.UDPConn {
		c, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
		require.NoError(t, err)
		t.Cleanup(func() { _ = c.Close() })
		return c
	}
	r := &rebindingRelay{front: listen(), rebound: listen(), back: listen(), server: server}
	for _, front := range []*net.UDPConn{r.front, r.rebound} {
		go func() {
			buf := make([]byte, 65536)
			for {
				n, from, err := front.ReadFromUDP(buf)
				if err != nil {
					return
				}
				r.client.Store(from)
				_, _ = r.back.WriteToUDP(buf[:n], r.server)
			}
		}()
	}
	go func() {
		buf := make([]byte, 65536)
		for {
			n, _, err := r.back.ReadFromUDP(buf)
			if err != nil {
				return
			}
			if r.toClient.Add(1) == r.rebindOn.Load() {
				r.isRebound.Store(true)
			}
			out := r.front
			if r.isRebound.Load() {
				out = r.rebound
			}
			if to := r.client.Load(); to != nil {
				_, _ = out.WriteToUDP(buf[:n], to)
			}
		}
	}()
	return r
}

// rebindBefore rebinds before the n-th datagram from the server from now.
func (r *rebindingRelay) rebindBefore(n int32) { r.rebindOn.Store(r.toClient.Load() + n) }

// A Block2 transfer of a DTLS client completes when the server's address
// changes during the transfer. With DTLS Connection IDs, pion/dtls moves the
// client's connection to the address of the newest authenticated record, so
// RemoteAddr of the client changes while its association stays the same.
func TestDTLSClientPeerAddressChangeKeepsBlock2Transfer(t *testing.T) {
	serverCfg, clientCfg, _, err := createDTLSConfig()
	require.NoError(t, err)
	serverCfg.ConnectionIDGenerator = piondtls.RandomCIDGenerator(8)
	clientCfg.ConnectionIDGenerator = piondtls.RandomCIDGenerator(8)
	l, err := coapNet.NewDTLSListener("udp4", "127.0.0.1:0", serverCfg)
	require.NoError(t, err)
	s := dtls.NewServer(
		options.WithBlockwise(true, blockwise.SZX16, 10*time.Second),
		options.WithHandlerFunc(func(w *responsewriter.ResponseWriter[*client.Conn], _ *pool.Message) {
			assert.NoError(t, w.SetResponse(codes.Content, message.TextPlain, bytes.NewReader(largeBody)))
		}),
	)
	done := make(chan error, 1)
	go func() { done <- s.Serve(l) }()
	t.Cleanup(func() {
		s.Stop()
		require.NoError(t, <-done)
	})
	serverAddr, ok := l.Addr().(*net.UDPAddr)
	require.True(t, ok)
	relay := newRebindingRelay(t, serverAddr)

	// An unconnected socket receives from the rebound address too.
	pc, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	require.NoError(t, err)
	dtlsConn, err := piondtls.Client(pc, relay.front.LocalAddr(), clientCfg) //nolint:staticcheck // createDTLSConfig returns a *piondtls.Config
	require.NoError(t, err)
	// Closing dtlsConn closes pc too.
	cc := dtls.Client(dtlsConn, options.WithBlockwise(true, blockwise.SZX16, 10*time.Second), options.WithCloseSocket())
	t.Cleanup(func() { _ = cc.Close() })

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	require.NoError(t, cc.Ping(ctx))
	require.Equal(t, relay.front.LocalAddr().String(), cc.RemoteAddr().String())
	// The first response is the first block; the second block comes from the
	// rebound address.
	relay.rebindBefore(2)
	resp, err := cc.Get(ctx, "/large")
	require.NoError(t, err)
	require.Equal(t, codes.Content, resp.Code())
	require.Equal(t, string(largeBody), readBody(resp))
	require.Equal(t, relay.rebound.LocalAddr().String(), cc.RemoteAddr().String(), "pion/dtls must have moved the client")
}
