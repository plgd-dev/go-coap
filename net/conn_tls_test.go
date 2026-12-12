package net_test

import (
	"bytes"
	"context"
	"crypto/tls"
	"errors"
	"io"
	"net"
	"sync"
	"testing"
	"time"

	"github.com/plgd-dev/go-coap/v3/internal/requestnotsent"
	"github.com/plgd-dev/go-coap/v3/internal/writecontext"
	coapNet "github.com/plgd-dev/go-coap/v3/net"
	"github.com/stretchr/testify/require"
)

func TestTLSZeroByteWriteTimeoutClosesConnection(t *testing.T) {
	cert, err := tls.X509KeyPair(CertPEMBlock, KeyPEMBlock)
	require.NoError(t, err)
	client, server := net.Pipe()
	defer client.Close()
	defer server.Close()
	tlsServer := tls.Server(server, &tls.Config{Certificates: []tls.Certificate{cert}, MinVersion: tls.VersionTLS12, MaxVersion: tls.VersionTLS12})
	tlsClient := tls.Client(client, &tls.Config{
		MinVersion: tls.VersionTLS12, MaxVersion: tls.VersionTLS12,
		InsecureSkipVerify: true,
		VerifyConnection: func(state tls.ConnectionState) error {
			if len(state.PeerCertificates) != 1 || !bytes.Equal(state.PeerCertificates[0].Raw, cert.Certificate[0]) {
				return errors.New("unexpected test certificate")
			}
			return nil
		},
	})
	handshake := make(chan error, 1)
	go func() { handshake <- tlsServer.Handshake() }()
	require.NoError(t, tlsClient.Handshake())
	require.NoError(t, <-handshake)

	conn := coapNet.NewConn(tlsClient)
	defer conn.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	start := time.Now()
	err = conn.WriteWithContext(ctx, []byte("frame"))
	require.Less(t, time.Since(start), 2*time.Second)
	var netErr net.Error
	require.ErrorAs(t, err, &netErr)
	require.True(t, netErr.Timeout())
	require.ErrorIs(t, err, context.DeadlineExceeded)
	require.NotErrorIs(t, err, coapNet.ErrWriteTimeout)
	require.ErrorIs(t, conn.WriteWithContext(context.Background(), []byte("next")), coapNet.ErrConnectionIsClosed)
}

type tlsWriteObserver struct {
	net.Conn
	started chan struct{}
	once    sync.Once
}

func (c *tlsWriteObserver) Write(data []byte) (int, error) {
	if c.started != nil {
		c.once.Do(func() { close(c.started) })
	}
	return c.Conn.Write(data)
}

func TestTLSWriteContextCauses(t *testing.T) {
	const (
		requestDeadline = "request deadline"
		serverTimeout   = "server timeout"
		requestCancel   = "request cancel"
		sessionClose    = "session close"
	)
	for _, cause := range []string{requestDeadline, serverTimeout, requestCancel, sessionClose} {
		t.Run(cause, func(t *testing.T) {
			cert, err := tls.X509KeyPair(CertPEMBlock, KeyPEMBlock)
			require.NoError(t, err)
			client, server := net.Pipe()
			defer client.Close()
			defer server.Close()
			observed := &tlsWriteObserver{Conn: client}
			tlsServer := tls.Server(server, &tls.Config{Certificates: []tls.Certificate{cert}, MinVersion: tls.VersionTLS12, MaxVersion: tls.VersionTLS12})
			tlsClient := tls.Client(observed, &tls.Config{
				MinVersion: tls.VersionTLS12, MaxVersion: tls.VersionTLS12,
				InsecureSkipVerify: true,
				VerifyConnection: func(state tls.ConnectionState) error {
					if len(state.PeerCertificates) != 1 || !bytes.Equal(state.PeerCertificates[0].Raw, cert.Certificate[0]) {
						return errors.New("unexpected test certificate")
					}
					return nil
				},
			})
			handshake := make(chan error, 1)
			go func() { handshake <- tlsServer.Handshake() }()
			require.NoError(t, tlsClient.Handshake())
			require.NoError(t, <-handshake)
			observed.started = make(chan struct{})
			conn := coapNet.NewConn(tlsClient)
			defer conn.Close()
			req, cancelReq := context.WithCancel(context.Background())
			defer cancelReq()
			closeCtx, cancelClose := context.WithCancel(context.Background())
			defer cancelClose()
			timeout := time.Duration(0)
			if cause == requestDeadline {
				var cancel context.CancelFunc
				req, cancel = context.WithTimeout(req, 200*time.Millisecond)
				defer cancel()
			}
			if cause == serverTimeout {
				timeout = 200 * time.Millisecond
			}
			ctx, cancel := writecontext.New(req, closeCtx, timeout)
			defer cancel()
			done := make(chan error, 1)
			go func() { done <- conn.WriteWithContext(ctx, []byte("frame")) }()
			select {
			case <-observed.started:
			case <-time.After(2 * time.Second):
				t.Fatal("TLS write did not start")
			}
			switch cause {
			case requestCancel:
				cancelReq()
			case sessionClose:
				cancelClose()
			}
			if cause == requestCancel || cause == requestDeadline {
				// The exchange ended after the frame started: the frame completes
				// and the connection stays open.
				<-ctx.Done()
				requireTLSRead(t, tlsServer, "frame")
				require.NoError(t, <-done)
				go func() { done <- conn.WriteWithContext(context.Background(), []byte("next")) }()
				requireTLSRead(t, tlsServer, "next")
				require.NoError(t, <-done)
				// Let the close of the open connection send its close_notify.
				go func() { _, _ = io.Copy(io.Discard, tlsServer) }()
				return
			}
			select {
			case err := <-done:
				switch cause {
				case serverTimeout:
					require.ErrorIs(t, err, context.DeadlineExceeded)
					require.ErrorIs(t, err, coapNet.ErrWriteTimeout)
				case sessionClose:
					require.ErrorIs(t, err, context.Canceled)
					require.ErrorIs(t, err, net.ErrClosed)
				}
				require.ErrorIs(t, conn.WriteWithContext(context.Background(), []byte("next")), coapNet.ErrConnectionIsClosed)
			case <-time.After(2 * time.Second):
				t.Fatal("TLS write did not stop")
			}
		})
	}
}

func requireTLSRead(t *testing.T, conn *tls.Conn, want string) {
	t.Helper()
	buf := make([]byte, len(want))
	_, err := io.ReadFull(conn, buf)
	require.NoError(t, err)
	require.Equal(t, want, string(buf))
}

// newTLSPair returns a TLS client over wrap(client end of a pipe) and the
// TLS server at the other end, both after the handshake.
func newTLSPair(t *testing.T, wrap func(net.Conn) net.Conn) (*tls.Conn, *tls.Conn) {
	t.Helper()
	cert, err := tls.X509KeyPair(CertPEMBlock, KeyPEMBlock)
	require.NoError(t, err)
	client, server := net.Pipe()
	t.Cleanup(func() {
		_ = client.Close()
		_ = server.Close()
	})
	tlsServer := tls.Server(server, &tls.Config{Certificates: []tls.Certificate{cert}, MinVersion: tls.VersionTLS12})
	tlsClient := tls.Client(wrap(client), &tls.Config{
		MinVersion:         tls.VersionTLS12,
		InsecureSkipVerify: true,
		VerifyConnection: func(state tls.ConnectionState) error {
			if len(state.PeerCertificates) != 1 || !bytes.Equal(state.PeerCertificates[0].Raw, cert.Certificate[0]) {
				return errors.New("unexpected test certificate")
			}
			return nil
		},
	})
	handshake := make(chan error, 1)
	go func() { handshake <- tlsServer.Handshake() }()
	require.NoError(t, tlsClient.Handshake())
	require.NoError(t, <-handshake)
	return tlsClient, tlsServer
}

func noWrap(c net.Conn) net.Conn { return c }

// A TLS peer that stops reading must not hold a started write forever when no
// write timeout is set: the write ends the frame completion timeout after the
// exchange ended, and the connection closes.
func TestTLSPeerStopsReadingWithoutWriteTimeout(t *testing.T) {
	defer writecontext.SetFrameCompletionTimeout(writecontext.SetFrameCompletionTimeout(100 * time.Millisecond))
	tlsClient, _ := newTLSPair(t, noWrap)
	conn := coapNet.NewConn(tlsClient)
	defer conn.Close()
	req, cancelReq := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancelReq()
	ctx, cancel := writecontext.New(req, context.Background(), 0)
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- conn.WriteWithContext(ctx, []byte("frame")) }()
	select {
	case err := <-done:
		require.ErrorIs(t, err, writecontext.ErrFrameTimeout)
		require.NotErrorIs(t, err, context.Canceled)
	case <-time.After(5 * time.Second):
		t.Fatal("a TLS write to a peer that stopped reading did not return")
	}
	require.ErrorIs(t, conn.WriteWithContext(context.Background(), []byte("next")), coapNet.ErrConnectionIsClosed)
}

// An exchange that ended before its TLS write starts is not sent, even when it
// ended after the checks that precede the stream write.
func TestTLSExchangeEndedBeforeWriteIsNotSent(t *testing.T) {
	observed := &tlsWriteObserver{}
	tlsClient, tlsServer := newTLSPair(t, func(c net.Conn) net.Conn {
		observed.Conn = c
		return observed
	})
	observed.started = make(chan struct{})
	conn := coapNet.NewConn(tlsClient)
	defer conn.Close()
	req, cancelReq := context.WithCancel(context.Background())
	cancelReq()
	ctx, cancel := writecontext.New(req, context.Background(), 0)
	defer cancel()

	err := conn.WriteStreamForTest(ctx, []byte("frame"))
	var notSent *coapNet.RequestNotSentForTestError
	require.ErrorAs(t, err, &notSent)
	require.ErrorIs(t, err, context.Canceled)
	select {
	case <-observed.started:
		t.Fatal("the TLS write started")
	default:
	}
	done := make(chan error, 1)
	go func() { done <- conn.WriteWithContext(context.Background(), []byte("next")) }()
	requireTLSRead(t, tlsServer, "next")
	require.NoError(t, <-done)
	// Let the close of the open connection send its close_notify.
	go func() { _, _ = io.Copy(io.Discard, tlsServer) }()
}

// failingWriteConn fails every write with a non-timeout error once failing is
// set, before any byte is written.
type failingWriteConn struct {
	net.Conn
	failing bool
}

func (c *failingWriteConn) Write(data []byte) (int, error) {
	if c.failing {
		return 0, errors.New("broken transport")
	}
	return c.Conn.Write(data)
}

// A started TLS write that fails with any error closes the connection, even
// with 0 bytes reported, as part of its record may be on the stream.
func TestTLSFailedWriteClosesConnection(t *testing.T) {
	failing := &failingWriteConn{}
	tlsClient, _ := newTLSPair(t, func(c net.Conn) net.Conn {
		failing.Conn = c
		return failing
	})
	failing.failing = true
	conn := coapNet.NewConn(tlsClient)
	defer conn.Close()
	ctx, cancel := writecontext.New(context.Background(), context.Background(), 0)
	defer cancel()
	err := conn.WriteWithContext(ctx, []byte("frame"))
	require.Error(t, err)
	var notSent *coapNet.RequestNotSentForTestError
	require.NotErrorAs(t, err, &notSent)
	require.ErrorIs(t, conn.WriteWithContext(context.Background(), []byte("next")), coapNet.ErrConnectionIsClosed)
}

// After the exchange of a started TLS write ended, the frame bounds still end
// the write and close the connection.
func TestTLSFrameBoundsEndWriteAfterExchangeEnded(t *testing.T) {
	defer writecontext.SetFrameCompletionTimeout(writecontext.SetFrameCompletionTimeout(time.Hour))
	for _, tt := range []struct {
		name         string
		writeTimeout time.Duration
		closeSession bool
		wantErr      error
	}{
		{name: "write timeout", writeTimeout: 200 * time.Millisecond, wantErr: coapNet.ErrWriteTimeout},
		{name: "session close", closeSession: true, wantErr: net.ErrClosed},
	} {
		t.Run(tt.name, func(t *testing.T) {
			observed := &tlsWriteObserver{}
			tlsClient, _ := newTLSPair(t, func(c net.Conn) net.Conn {
				observed.Conn = c
				return observed
			})
			observed.started = make(chan struct{})
			conn := coapNet.NewConn(tlsClient)
			defer conn.Close()
			req, cancelReq := context.WithCancel(context.Background())
			defer cancelReq()
			closeCtx, closeSession := context.WithCancel(context.Background())
			defer closeSession()
			ctx, cancel := writecontext.New(req, closeCtx, tt.writeTimeout)
			defer cancel()
			done := make(chan error, 1)
			go func() { done <- conn.WriteWithContext(ctx, []byte("frame")) }()
			waitTLSWriteStarted(t, observed.started, done)
			cancelReq()
			if tt.closeSession {
				closeSession()
			}
			select {
			case err := <-done:
				require.ErrorIs(t, err, tt.wantErr)
			case <-time.After(5 * time.Second):
				t.Fatal("the TLS write did not end")
			}
			require.ErrorIs(t, conn.WriteWithContext(context.Background(), []byte("next")), coapNet.ErrConnectionIsClosed)
		})
	}
}

// waitTLSWriteStarted waits until a TLS write reaches the transport and fails
// the test when the write returns before that.
func waitTLSWriteStarted(t *testing.T, started <-chan struct{}, done <-chan error) {
	t.Helper()
	select {
	case <-started:
	case err := <-done:
		t.Fatalf("the TLS write returned before it reached the transport: %v", err)
	case <-time.After(5 * time.Second):
		t.Fatal("the TLS write did not reach the transport")
	}
}

// tlsOnlyWrapper hides NetConn of a tls.Conn but keeps ConnectionState, so it
// is handled as TLS without access to the transport under it.
type tlsOnlyWrapper struct {
	net.Conn
	tlsConn *tls.Conn
}

func (w *tlsOnlyWrapper) ConnectionState() tls.ConnectionState {
	return w.tlsConn.ConnectionState()
}

// Closing a TLS wrapper after a failed write does not wait for close_notify
// to a peer that does not read, and the close error is not returned.
func TestTLSWrapperWithoutTransportClosesInBackground(t *testing.T) {
	defer writecontext.SetFrameCompletionTimeout(writecontext.SetFrameCompletionTimeout(100 * time.Millisecond))
	tlsClient, _ := newTLSPair(t, noWrap)
	closeErrs := make(chan error, 1)
	conn := coapNet.NewConnWithErrors(&tlsOnlyWrapper{Conn: tlsClient, tlsConn: tlsClient}, func(err error) { closeErrs <- err })
	defer conn.Close()
	req, cancelReq := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancelReq()
	ctx, cancel := writecontext.New(req, context.Background(), 0)
	defer cancel()

	start := time.Now()
	err := conn.WriteWithContext(ctx, []byte("frame"))
	require.Less(t, time.Since(start), 2*time.Second)
	require.ErrorIs(t, err, writecontext.ErrFrameTimeout)
	require.NotContains(t, err.Error(), "cannot close")
	require.ErrorIs(t, conn.WriteWithContext(context.Background(), []byte("next")), coapNet.ErrConnectionIsClosed)
	select {
	case err := <-closeErrs:
		require.Error(t, err)
	case <-time.After(10 * time.Second):
		t.Fatal("the background close did not end")
	}
}

// A request that ends before a positive write timeout does not end a started
// TLS write: the frame completes when the peer reads.
func TestTLSRequestEndsBeforeWriteTimeout(t *testing.T) {
	defer writecontext.SetFrameCompletionTimeout(writecontext.SetFrameCompletionTimeout(time.Hour))
	observed := &tlsWriteObserver{}
	tlsClient, tlsServer := newTLSPair(t, func(c net.Conn) net.Conn {
		observed.Conn = c
		return observed
	})
	observed.started = make(chan struct{})
	conn := coapNet.NewConn(tlsClient)
	defer conn.Close()
	req, cancelReq := context.WithCancel(context.Background())
	defer cancelReq()
	ctx, cancel := writecontext.New(req, context.Background(), time.Minute)
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- conn.WriteWithContext(ctx, []byte("frame")) }()
	waitTLSWriteStarted(t, observed.started, done)
	cancelReq()
	requireTLSRead(t, tlsServer, "frame")
	require.NoError(t, <-done)
	go func() { done <- conn.WriteWithContext(context.Background(), []byte("next")) }()
	requireTLSRead(t, tlsServer, "next")
	require.NoError(t, <-done)
	// Let the close of the open connection send its close_notify.
	go func() { _, _ = io.Copy(io.Discard, tlsServer) }()
}

// tlsDeadlineHook calls onDeadline when the first write deadline is set, which
// is after the exchange check of a TLS write and before its first byte.
type tlsDeadlineHook struct {
	*tls.Conn
	once       sync.Once
	onDeadline func()
}

func (c *tlsDeadlineHook) SetWriteDeadline(deadline time.Time) error {
	c.once.Do(c.onDeadline)
	return c.Conn.SetWriteDeadline(deadline)
}

// A request that ends after the exchange check of a TLS write and before its
// first byte ends the write before it starts: the frame is not sent, and the
// connection stays open.
func TestTLSRequestEndsBeforeFirstByte(t *testing.T) {
	tlsClient, tlsServer := newTLSPair(t, noWrap)
	req, cancelReq := context.WithCancel(context.Background())
	defer cancelReq()
	conn := coapNet.NewConn(&tlsDeadlineHook{Conn: tlsClient, onDeadline: cancelReq})
	defer conn.Close()
	ctx, cancel := writecontext.New(req, context.Background(), 0)
	defer cancel()

	err := conn.WriteWithContext(ctx, []byte("frame"))
	var notSent *requestnotsent.Error
	require.ErrorAs(t, err, &notSent)
	require.ErrorIs(t, err, context.Canceled)
	done := make(chan error, 1)
	go func() { done <- conn.WriteWithContext(context.Background(), []byte("next")) }()
	requireTLSRead(t, tlsServer, "next")
	require.NoError(t, <-done)
	// Let the close of the open connection send its close_notify.
	go func() { _, _ = io.Copy(io.Discard, tlsServer) }()
}
