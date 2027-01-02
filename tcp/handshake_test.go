package tcp_test

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"io"
	"math/big"
	"net"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	coapNet "github.com/plgd-dev/go-coap/v3/net"
	"github.com/plgd-dev/go-coap/v3/options"
	"github.com/plgd-dev/go-coap/v3/tcp"
	"github.com/plgd-dev/go-coap/v3/tcp/client"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestTLSServerPendingHandshakes(t *testing.T) {
	serverCfg, clientCfg, _, err := createTLSConfig()
	require.NoError(t, err)
	listener, err := coapNet.NewTLSListener("tcp4", "127.0.0.1:0", serverCfg)
	require.NoError(t, err)
	errs := make(chan error, 10)
	newConn := make(chan bool, 1)
	server := tcp.NewServer(
		options.WithHandshakeTimeout(time.Hour),
		options.WithMaxPendingHandshakes(2),
		options.WithDisableTCPSignalMessageCSM(),
		options.WithErrors(func(err error) { errs <- err }),
		options.WithOnNewConn(func(cc *client.Conn) {
			conn, ok := cc.NetConn().(*tls.Conn)
			newConn <- ok && conn.ConnectionState().HandshakeComplete && len(conn.ConnectionState().PeerCertificates) > 0
		}),
	)
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		assert.NoError(t, server.Serve(listener))
	}()
	defer func() {
		server.Stop()
		wg.Wait()
	}()

	addresses := make([]string, 0, 3)
	for range 3 {
		conn, dialErr := net.Dial("tcp4", listener.Addr().String())
		require.NoError(t, dialErr)
		addresses = append(addresses, conn.LocalAddr().String())
		t.Cleanup(func() { _ = conn.Close() })
	}
	select {
	case err = <-errs:
		require.ErrorContains(t, err, "handshake failed: too many pending handshakes")
		require.ErrorContains(t, err, addresses[0])
	case <-time.After(5 * time.Second):
		t.Fatal("oldest TLS handshake was not evicted")
	}
	select {
	case <-newConn:
		t.Fatal("OnNewConn called before TLS handshake")
	default:
	}

	conn, err := tls.Dial("tcp4", listener.Addr().String(), clientCfg)
	require.NoError(t, err)
	defer func() { _ = conn.Close() }()
	select {
	case err = <-errs:
		require.ErrorContains(t, err, "handshake failed: too many pending handshakes")
		require.ErrorContains(t, err, addresses[1])
	case <-time.After(5 * time.Second):
		t.Fatal("second TLS handshake was not evicted")
	}
	select {
	case verified := <-newConn:
		require.True(t, verified)
	case <-time.After(5 * time.Second):
		t.Fatal("completed TLS handshake did not reach OnNewConn")
	}
}

func TestTLSServerHandshakeTimeout(t *testing.T) {
	serverCfg, _, _, err := createTLSConfig()
	require.NoError(t, err)
	listener, err := coapNet.NewTLSListener("tcp4", "127.0.0.1:0", serverCfg)
	require.NoError(t, err)
	errs := make(chan error, 1)
	var accepted atomic.Bool
	server := tcp.NewServer(
		options.WithHandshakeTimeout(50*time.Millisecond),
		options.WithErrors(func(err error) { errs <- err }),
		options.WithOnNewConn(func(*client.Conn) { accepted.Store(true) }),
	)
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		assert.NoError(t, server.Serve(listener))
	}()
	defer func() {
		server.Stop()
		wg.Wait()
	}()
	conn, err := net.Dial("tcp4", listener.Addr().String())
	require.NoError(t, err)
	defer func() { _ = conn.Close() }()
	select {
	case err = <-errs:
		require.ErrorIs(t, err, context.DeadlineExceeded)
		require.ErrorContains(t, err, "handshake failed")
	case <-time.After(5 * time.Second):
		t.Fatal("TLS handshake timeout not reported")
	}
	require.False(t, accepted.Load())
	require.NoError(t, conn.SetReadDeadline(time.Now().Add(time.Second)))
	_, err = conn.Read(make([]byte, 1))
	require.ErrorIs(t, err, io.EOF)
}

func TestPlainTCPNotLimitedByHandshakeOptions(t *testing.T) {
	listener, err := coapNet.NewTCPListener("tcp4", "127.0.0.1:0")
	require.NoError(t, err)
	accepted := make(chan struct{}, 2)
	server := tcp.NewServer(
		options.WithHandshakeTimeout(time.Millisecond),
		options.WithMaxPendingHandshakes(1),
		options.WithDisableTCPSignalMessageCSM(),
		options.WithOnNewConn(func(*client.Conn) { accepted <- struct{}{} }),
		options.WithErrors(func(err error) {
			if strings.Contains(err.Error(), "handshake failed") {
				assert.Fail(t, "plain TCP handshake error", "%v", err)
			}
		}),
	)
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		assert.NoError(t, server.Serve(listener))
	}()
	defer func() {
		server.Stop()
		wg.Wait()
	}()
	for range 2 {
		conn, dialErr := net.Dial("tcp4", listener.Addr().String())
		require.NoError(t, dialErr)
		t.Cleanup(func() { _ = conn.Close() })
	}
	for range 2 {
		select {
		case <-accepted:
		case <-time.After(5 * time.Second):
			t.Fatal("plain TCP connection was not accepted")
		}
	}
}

type pendingTCPListener struct {
	conns chan net.Conn
}

func (l *pendingTCPListener) AcceptWithContext(ctx context.Context) (net.Conn, error) {
	select {
	case conn := <-l.conns:
		return conn, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

func (l *pendingTCPListener) Close() error { return nil }

type pendingTCPConn struct {
	net.Conn
	started  chan<- struct{}
	canceled chan<- struct{}
}

func (c *pendingTCPConn) HandshakeContext(ctx context.Context) error {
	c.started <- struct{}{}
	<-ctx.Done()
	c.canceled <- struct{}{}
	return ctx.Err()
}

func TestTCPServerUnlimitedHandshakesAndStop(t *testing.T) {
	const count = 8
	listener := &pendingTCPListener{conns: make(chan net.Conn, count)}
	started := make(chan struct{}, count)
	canceled := make(chan struct{}, count)
	server := tcp.NewServer(options.WithHandshakeTimeout(0), options.WithMaxPendingHandshakes(0))
	done := make(chan struct{})
	go func() {
		defer close(done)
		assert.NoError(t, server.Serve(listener))
	}()
	defer func() {
		server.Stop()
		<-done
	}()
	for range count {
		peer, conn := net.Pipe()
		t.Cleanup(func() { _ = peer.Close() })
		listener.conns <- &pendingTCPConn{Conn: conn, started: started, canceled: canceled}
	}
	for range count {
		select {
		case <-started:
		case <-time.After(5 * time.Second):
			t.Fatal("handshake did not start")
		}
	}
	select {
	case <-canceled:
		t.Fatal("handshake canceled with limit and timeout disabled")
	default:
	}
	server.Stop()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("server did not stop pending handshakes")
	}
	require.Len(t, canceled, count)
}

// TestTLSClientHandshakeTimeout checks that the lazy TLS handshake of a client
// connection stops after the configured timeout when the server stays silent,
// and that it closes the connection.
func TestTLSClientHandshakeTimeout(t *testing.T) {
	_, clientCfg, _, err := createTLSConfig()
	require.NoError(t, err)
	listener, err := net.Listen("tcp4", "127.0.0.1:0")
	require.NoError(t, err)
	defer listener.Close()
	accepted := make(chan net.Conn, 1)
	go func() {
		conn, errA := listener.Accept()
		if errA == nil {
			accepted <- conn
		}
	}()

	raw, err := net.Dial("tcp4", listener.Addr().String())
	require.NoError(t, err)
	defer raw.Close()
	silent := <-accepted
	defer silent.Close()

	// The read loop or the write of the CSM starts the handshake, and its
	// timeout closes the connection. Client returns when the CSM is written.
	withErrors, errs := handshakeErrors()
	start := time.Now()
	cc, err := tcp.Client(tls.Client(raw, clientCfg), options.WithHandshakeTimeout(100*time.Millisecond), withErrors)
	require.Less(t, time.Since(start), 3*time.Second, "the handshake timeout did not end the handshake")
	requireClosedByHandshakeTimeout(t, cc, err, errs)
}

// handshakeErrors returns an option that reports the errors of a client to
// the returned channel.
func handshakeErrors() (options.ErrorsOpt, <-chan error) {
	errs := make(chan error, 16)
	return options.WithErrors(func(err error) {
		select {
		case errs <- err:
		default:
		}
	}), errs
}

// requireClosedByHandshakeTimeout checks that a client with a silent peer is
// closed soon after the handshake timeout, and that the timeout, not another
// failure, ended the handshake.
func requireClosedByHandshakeTimeout(t *testing.T, cc *client.Conn, err error, errs <-chan error) {
	t.Helper()
	timeout := time.After(3 * time.Second)
	if err == nil {
		select {
		case <-cc.Done():
		case <-timeout:
			_ = cc.Close()
			require.Fail(t, "the handshake timeout did not close the connection")
		}
	} else {
		require.ErrorIs(t, err, context.DeadlineExceeded)
		return
	}
	// The connection reports its error after Done is closed.
	for {
		select {
		case errE := <-errs:
			if errors.Is(errE, context.DeadlineExceeded) {
				return
			}
		case <-timeout:
			require.Fail(t, "the handshake did not end with its timeout")
		}
	}
}

func TestDialTLSHandshakeTimeout(t *testing.T) {
	_, clientCfg, _, err := createTLSConfig()
	require.NoError(t, err)
	listener, err := net.Listen("tcp4", "127.0.0.1:0")
	require.NoError(t, err)
	defer listener.Close()
	accepted := make(chan net.Conn, 1)
	go func() {
		conn, errA := listener.Accept()
		if errA == nil {
			accepted <- conn
		}
	}()
	defer func() {
		select {
		case conn := <-accepted:
			_ = conn.Close()
		default:
		}
	}()

	// The server accepts the connection but never answers the handshake. The
	// timeout of the dialer bounds only the TCP connection.
	withErrors, errs := handshakeErrors()
	start := time.Now()
	cc, err := tcp.Dial(listener.Addr().String(),
		options.WithTLS(clientCfg),
		options.WithDialer(&net.Dialer{Timeout: time.Minute}),
		options.WithHandshakeTimeout(100*time.Millisecond), withErrors)
	require.Less(t, time.Since(start), 3*time.Second, "the handshake ran in Dial, bounded by the dialer")
	requireClosedByHandshakeTimeout(t, cc, err, errs)
}

func TestDialTLSHandshake(t *testing.T) {
	serverCfg, clientCfg, _, err := createTLSConfig()
	require.NoError(t, err)
	l, err := coapNet.NewTLSListener("tcp4", "127.0.0.1:0", serverCfg)
	require.NoError(t, err)
	s := tcp.NewServer()
	defer s.Stop()
	go func() { _ = s.Serve(l) }()

	cc, err := tcp.Dial(l.Addr().String(), options.WithTLS(clientCfg), options.WithHandshakeTimeout(time.Second*5))
	require.NoError(t, err)
	defer func() { _ = cc.Close() }()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	require.NoError(t, cc.Ping(ctx))
}

func TestDialTLSHandshakeFailure(t *testing.T) {
	serverCfg, clientCfg, _, err := createTLSConfig()
	require.NoError(t, err)
	l, err := coapNet.NewTLSListener("tcp4", "127.0.0.1:0", serverCfg)
	require.NoError(t, err)
	s := tcp.NewServer()
	defer s.Stop()
	go func() { _ = s.Serve(l) }()

	// Dial reports a failed handshake, here a certificate of an unknown CA.
	untrusted := clientCfg.Clone()
	untrusted.InsecureSkipVerify = false
	untrusted.RootCAs = x509.NewCertPool()
	cc, err := tcp.Dial(l.Addr().String(), options.WithTLS(untrusted))
	if cc != nil {
		_ = cc.Close()
	}
	require.Nil(t, cc)
	var verifyErr *tls.CertificateVerificationError
	require.ErrorAs(t, err, &verifyErr)
}

// Dial and the lazy handshake of a connection report a failed handshake on one
// line, whatever names the certificate of the server has.
func TestTLSClientHandshakeErrorIsOneLine(t *testing.T) {
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)
	template := &x509.Certificate{
		SerialNumber: big.NewInt(1),
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(time.Hour),
		DNSNames:     []string{"first\nsecond"},
	}
	der, err := x509.CreateCertificate(rand.Reader, template, template, &key.PublicKey, key)
	require.NoError(t, err)
	l, err := tls.Listen("tcp4", "127.0.0.1:0", &tls.Config{
		Certificates: []tls.Certificate{{Certificate: [][]byte{der}, PrivateKey: key}},
	})
	require.NoError(t, err)
	defer l.Close()
	go func() {
		for {
			conn, errA := l.Accept()
			if errA != nil {
				return
			}
			if tlsConn, ok := conn.(*tls.Conn); ok {
				_ = tlsConn.HandshakeContext(t.Context())
			}
			_ = conn.Close()
		}
	}()
	requireOneLine := func(t *testing.T, err error) {
		t.Helper()
		var verifyErr *tls.CertificateVerificationError
		require.ErrorAs(t, err, &verifyErr)
		require.Contains(t, err.Error(), `first\nsecond`)
		require.NotContains(t, err.Error(), "\n")
	}
	// With roots of its own, every platform checks the name first.
	clientCfg := &tls.Config{ServerName: "localhost", RootCAs: x509.NewCertPool()}

	t.Run("dial", func(t *testing.T) {
		_, err := tcp.Dial(l.Addr().String(), options.WithTLS(clientCfg))
		requireOneLine(t, err)
	})
	t.Run("lazy handshake", func(t *testing.T) {
		raw, err := net.Dial("tcp4", l.Addr().String())
		require.NoError(t, err)
		conn := coapNet.NewConn(tls.Client(raw, clientCfg))
		defer conn.Close()
		_, err = conn.ReadWithContext(t.Context(), make([]byte, 16))
		requireOneLine(t, err)
	})
}
