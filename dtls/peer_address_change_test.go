package dtls_test

import (
	"bytes"
	"context"
	"net"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	piondtls "github.com/pion/dtls/v3"
	"github.com/plgd-dev/go-coap/v3/dtls"
	"github.com/plgd-dev/go-coap/v3/message"
	"github.com/plgd-dev/go-coap/v3/message/codes"
	"github.com/plgd-dev/go-coap/v3/message/pool"
	coapNet "github.com/plgd-dev/go-coap/v3/net"
	"github.com/plgd-dev/go-coap/v3/net/blockwise"
	"github.com/plgd-dev/go-coap/v3/net/responsewriter"
	"github.com/plgd-dev/go-coap/v3/options"
	"github.com/plgd-dev/go-coap/v3/udp"
	"github.com/plgd-dev/go-coap/v3/udp/client"
	"github.com/stretchr/testify/require"
)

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
	moveTo      *net.UDPAddr
}

func (c *addressChangingConn) RemoteAddr() net.Addr {
	if addr := c.moved.Load(); addr != nil {
		return addr
	}
	return c.Conn.RemoteAddr()
}

func (c *addressChangingConn) move() { c.moved.Store(c.moveTo) }

func (c *addressChangingConn) Write(b []byte) (int, error) {
	if n := c.writes.Add(1); n == c.moveOnWrite.Load() {
		c.move()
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
	listener *addressChangingListener
	serverCC chan *client.Conn
	dialAddr func(opts ...udp.Option) (*client.Conn, error)
}

// newPeerAddressChangeEnv starts a DTLS server with Block-wise transfers of
// 16-byte blocks whose accepted connections can change their remote address.
func newPeerAddressChangeEnv(t *testing.T) *peerAddressChangeEnv {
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
	}
	s := dtls.NewServer(
		options.WithBlockwise(true, blockwise.SZX16, 10*time.Second),
		options.WithOnNewConn(func(cc *client.Conn) { env.serverCC <- cc }),
	)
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
func (env *peerAddressChangeEnv) dial(t *testing.T, handler func(*responsewriter.ResponseWriter[*client.Conn], *pool.Message)) (*client.Conn, *client.Conn, *addressChangingConn) {
	t.Helper()
	cc, err := env.dialAddr(
		options.WithBlockwise(true, blockwise.SZX16, 10*time.Second),
		options.WithHandlerFunc(func(w *responsewriter.ResponseWriter[*client.Conn], r *pool.Message) {
			// The Reset that answers the Ping of the handshake reaches the handler too.
			if r.Code() != codes.Empty {
				handler(w, r)
			}
		}),
	)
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

func readBody(t *testing.T, m *pool.Message) string {
	t.Helper()
	body, err := m.ReadBody()
	require.NoError(t, err)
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

var largeBody = bytes.Repeat([]byte("0123456789abcdef"), 8)

// A Block2 transfer that a DTLS server requests from its client completes
// when the DTLS layer moves the client to a new address during the transfer:
// the blocks after the move still belong to the same association.
func TestDTLSPeerAddressChangeKeepsBlock2Transfer(t *testing.T) {
	env := newPeerAddressChangeEnv(t)
	_, sc, conn := env.dial(t, func(w *responsewriter.ResponseWriter[*client.Conn], _ *pool.Message) {
		require.NoError(t, w.SetResponse(codes.Content, message.TextPlain, bytes.NewReader(largeBody)))
	})
	// The first write requests the first block; the request of the second
	// block, and the responses to it, use the new address.
	conn.moveOnWrite.Store(conn.writes.Load() + 2)

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	resp, err := sc.Get(ctx, "/large")
	require.NoError(t, err)
	require.Equal(t, codes.Content, resp.Code())
	require.Equal(t, string(largeBody), readBody(t, resp))
	require.Equal(t, conn.moveTo.String(), sc.RemoteAddr().String(), "RemoteAddr must report the current address")
}

// An Observe registration that a DTLS server makes at its client keeps
// receiving notifications after the DTLS layer moves the client to a new
// address.
func TestDTLSPeerAddressChangeKeepsObservation(t *testing.T) {
	env := newPeerAddressChangeEnv(t)
	registered := make(chan message.Token, 1)
	var representation atomic.Value
	representation.Store("n2")
	cc, sc, conn := env.dial(t, func(w *responsewriter.ResponseWriter[*client.Conn], r *pool.Message) {
		body, _ := representation.Load().(string)
		require.NoError(t, w.SetResponse(codes.Content, message.TextPlain, bytes.NewReader([]byte(body))))
		if obs, err := r.Observe(); err == nil && obs == 0 {
			registered <- r.Token()
			w.Message().SetObserve(2)
		}
	})
	notifications := make(chan string, 8)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	obs, err := sc.Observe(ctx, "/obs", func(n *pool.Message) {
		notifications <- readBody(t, n)
	})
	require.NoError(t, err)
	defer func() { _ = obs.Cancel(ctx) }()
	token := <-registered
	require.Equal(t, "n2", <-notifications)

	// A notification larger than a block is fetched block by block (RFC 7959,
	// Section 2.4). The server's first write requests its second block; the
	// request of the third block, and the responses to it, use the new address.
	conn.moveOnWrite.Store(conn.writes.Load() + 2)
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

// A response or notification from another DTLS association never completes an
// exchange or feeds an observation of a connection, even with its token.
func TestDTLSPeerAssociationRejectsTokenOfAnotherAssociation(t *testing.T) {
	env := newPeerAddressChangeEnv(t)
	tokens := make(chan message.Token, 2)
	release := make(chan struct{})
	var releaseOnce sync.Once
	defer releaseOnce.Do(func() { close(release) })
	_, scA, connA := env.dial(t, func(w *responsewriter.ResponseWriter[*client.Conn], r *pool.Message) {
		tokens <- r.Token()
		if obs, err := r.Observe(); err == nil && obs == 0 {
			require.NoError(t, w.SetResponse(codes.Content, message.TextPlain, bytes.NewReader([]byte("a2"))))
			w.Message().SetObserve(2)
			return
		}
		<-release
		require.NoError(t, w.SetResponse(codes.Content, message.TextPlain, bytes.NewReader([]byte("from A"))))
	})
	ccB, _, _ := env.dial(t, func(w *responsewriter.ResponseWriter[*client.Conn], _ *pool.Message) {
		require.NoError(t, w.SetResponse(codes.NotFound, message.TextPlain, nil))
	})
	// The connection of A has moved, so neither its address nor the address
	// of B is the one its exchanges were sent to.
	connA.move()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	notifications := make(chan string, 8)
	obs, err := scA.Observe(ctx, "/obs", func(n *pool.Message) {
		notifications <- readBody(t, n)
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
		body, err := resp.ReadBody()
		got <- result{body: string(body), err: err}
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
