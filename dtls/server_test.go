package dtls_test

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"fmt"
	"io"
	"math/big"
	"net"
	"sync"
	"testing"
	"time"

	piondtls "github.com/pion/dtls/v3"
	"github.com/plgd-dev/go-coap/v3/dtls"
	"github.com/plgd-dev/go-coap/v3/examples/dtls/pki"
	"github.com/plgd-dev/go-coap/v3/message"
	"github.com/plgd-dev/go-coap/v3/message/codes"
	"github.com/plgd-dev/go-coap/v3/message/pool"
	coapNet "github.com/plgd-dev/go-coap/v3/net"
	"github.com/plgd-dev/go-coap/v3/net/responsewriter"
	"github.com/plgd-dev/go-coap/v3/options"
	"github.com/plgd-dev/go-coap/v3/options/config"
	"github.com/plgd-dev/go-coap/v3/pkg/runner/periodic"
	"github.com/plgd-dev/go-coap/v3/pkg/sync/atomic"
	"github.com/plgd-dev/go-coap/v3/udp/client"
	"github.com/plgd-dev/go-coap/v3/udp/coder"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/sync/semaphore"
)

func TestServerCleanUpConns(t *testing.T) {
	dtlsCfg := &piondtls.Config{
		PSK: func(hint []byte) ([]byte, error) {
			fmt.Printf("Hint: %s \n", hint)
			return []byte{0xAB, 0xC1, 0x23}, nil
		},
		PSKIdentityHint: []byte("Pion DTLS Server"),
		CipherSuites:    []piondtls.CipherSuiteID{piondtls.TLS_PSK_WITH_AES_128_CCM_8},
	}
	ld, err := coapNet.NewDTLSListener("udp4", "", dtlsCfg)
	require.NoError(t, err)
	defer func() {
		errC := ld.Close()
		require.NoError(t, errC)
	}()
	ctx, cancel := context.WithTimeout(context.Background(), Timeout)
	defer cancel()

	checkClose := semaphore.NewWeighted(2)
	err = checkClose.Acquire(ctx, 2)
	require.NoError(t, err)
	defer func() {
		err = checkClose.Acquire(ctx, 2)
		require.NoError(t, err)
	}()
	sd := dtls.NewServer(options.WithOnNewConn(func(cc *client.Conn) {
		cc.AddOnClose(func() {
			checkClose.Release(1)
		})
	}))
	defer sd.Stop()

	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		errS := sd.Serve(ld)
		assert.NoError(t, errS)
	}()

	cc, err := dtls.Dial(ld.Addr().String(), dtlsCfg)
	require.NoError(t, err)
	cc.AddOnClose(func() {
		checkClose.Release(1)
	})
	ctxPing, cancel := context.WithTimeout(ctx, time.Second)
	defer cancel()
	err = cc.Ping(ctxPing)
	require.NoError(t, err)
	err = cc.Close()
	require.NoError(t, err)
	<-cc.Done()
}

func createDTLSConfig() (serverConfig *piondtls.Config, clientConfig *piondtls.Config, clientSerial *big.Int, err error) {
	// root cert
	ca, rootBytes, _, caPriv, err := pki.GenerateCA()
	if err != nil {
		return serverConfig, clientConfig, clientSerial, err
	}
	// server cert
	certBytes, keyBytes, err := pki.GenerateCertificate(ca, caPriv, "server@test.com")
	if err != nil {
		return serverConfig, clientConfig, clientSerial, err
	}
	certificate, err := pki.LoadKeyAndCertificate(keyBytes, certBytes)
	if err != nil {
		return serverConfig, clientConfig, clientSerial, err
	}
	// cert pool
	certPool, err := pki.LoadCertPool(rootBytes)
	if err != nil {
		return serverConfig, clientConfig, clientSerial, err
	}

	serverConfig = &piondtls.Config{
		Certificates:         []tls.Certificate{*certificate},
		ExtendedMasterSecret: piondtls.RequireExtendedMasterSecret,
		ClientCAs:            certPool,
		ClientAuth:           piondtls.RequireAndVerifyClientCert,
	}

	// client cert
	certBytes, keyBytes, err = pki.GenerateCertificate(ca, caPriv, "client@test.com")
	if err != nil {
		return serverConfig, clientConfig, clientSerial, err
	}
	certificate, err = pki.LoadKeyAndCertificate(keyBytes, certBytes)
	if err != nil {
		return serverConfig, clientConfig, clientSerial, err
	}
	clientInfo, err := x509.ParseCertificate(certificate.Certificate[0])
	if err != nil {
		return serverConfig, clientConfig, clientSerial, err
	}
	clientSerial = clientInfo.SerialNumber

	clientConfig = &piondtls.Config{
		Certificates:         []tls.Certificate{*certificate},
		ExtendedMasterSecret: piondtls.RequireExtendedMasterSecret,
		RootCAs:              certPool,
		InsecureSkipVerify:   true,
	}

	return serverConfig, clientConfig, clientSerial, err
}

func TestServerSetContextValueWithPKI(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), Timeout)
	defer cancel()
	serverCgf, clientCgf, clientSerial, err := createDTLSConfig()
	require.NoError(t, err)

	ld, err := coapNet.NewDTLSListener("udp4", "", serverCgf)
	require.NoError(t, err)
	defer func() {
		errC := ld.Close()
		require.NoError(t, errC)
	}()

	onNewConn := func(cc *client.Conn) {
		dtlsConn, ok := cc.NetConn().(*piondtls.Conn)
		assert.True(t, ok)
		errH := dtlsConn.HandshakeContext(ctx)
		assert.NoError(t, errH) //nolint:testifylint
		// set connection context certificate
		state, ok := dtlsConn.ConnectionState()
		assert.True(t, ok)
		clientCert, errP := x509.ParseCertificate(state.PeerCertificates[0])
		assert.NoError(t, errP) //nolint:testifylint
		cc.SetContextValue("client-cert", clientCert)
	}
	handle := func(w *responsewriter.ResponseWriter[*client.Conn], r *pool.Message) {
		// get certificate from connection context
		clientCert := r.Context().Value("client-cert").(*x509.Certificate)
		assert.Equal(t, clientCert.SerialNumber, clientSerial)
		assert.NotNil(t, clientCert)
		errH := w.SetResponse(codes.Content, message.TextPlain, bytes.NewReader([]byte("done")))
		assert.NoError(t, errH)
	}

	sd := dtls.NewServer(options.WithHandlerFunc(handle), options.WithOnNewConn(onNewConn))
	var wg sync.WaitGroup
	defer func() {
		sd.Stop()
		wg.Wait()
	}()
	wg.Add(1)
	go func() {
		defer wg.Done()
		errS := sd.Serve(ld)
		assert.NoError(t, errS)
	}()

	cc, err := dtls.Dial(ld.Addr().String(), clientCgf)
	require.NoError(t, err)
	defer func() {
		errC := cc.Close()
		require.NoError(t, errC)
		<-cc.Done()
	}()

	_, err = cc.Get(ctx, "/")
	require.NoError(t, err)
}

func TestServerInactiveMonitor(t *testing.T) {
	var inactivityDetected atomic.Bool

	ctx, cancel := context.WithTimeout(context.Background(), Timeout)
	defer cancel()
	serverCgf, clientCgf, _, err := createDTLSConfig()
	require.NoError(t, err)

	ld, err := coapNet.NewDTLSListener("udp4", "", serverCgf)
	require.NoError(t, err)
	defer func() {
		errC := ld.Close()
		require.NoError(t, errC)
	}()

	checkClose := semaphore.NewWeighted(2)
	err = checkClose.Acquire(ctx, 2)
	require.NoError(t, err)
	sd := dtls.NewServer(
		options.WithOnNewConn(func(cc *client.Conn) {
			cc.AddOnClose(func() {
				checkClose.Release(1)
			})
		}),
		options.WithInactivityMonitor(100*time.Millisecond, func(cc *client.Conn) {
			require.False(t, inactivityDetected.Load())
			inactivityDetected.Store(true)
			errC := cc.Close()
			require.NoError(t, errC)
		}),
		options.WithPeriodicRunner(periodic.New(ctx.Done(), time.Millisecond*10)),
		options.WithReceivedMessageQueueSize(32),
		options.WithProcessReceivedMessageFunc(func(req *pool.Message, cc *client.Conn, handler config.HandlerFunc[*client.Conn]) {
			cc.ProcessReceivedMessageWithHandler(req, handler)
		}),
	)

	var serverWg sync.WaitGroup
	defer func() {
		sd.Stop()
		serverWg.Wait()
	}()
	serverWg.Add(1)
	go func() {
		defer serverWg.Done()
		errS := sd.Serve(ld)
		assert.NoError(t, errS)
	}()

	cc, err := dtls.Dial(ld.Addr().String(), clientCgf)
	require.NoError(t, err)
	cc.AddOnClose(func() {
		checkClose.Release(1)
	})

	// send ping to create serverside connection
	ctxPing, cancel := context.WithTimeout(ctx, time.Second)
	defer cancel()
	err = cc.Ping(ctxPing)
	require.NoError(t, err)

	err = cc.Ping(ctxPing)
	require.NoError(t, err)

	time.Sleep(time.Second * 2)

	err = cc.Close()
	require.NoError(t, err)
	<-cc.Done()

	err = checkClose.Acquire(ctx, 2)
	require.NoError(t, err)
	require.True(t, inactivityDetected.Load())
}

func TestServerKeepAliveMonitor(t *testing.T) {
	var inactivityDetected atomic.Bool

	ctx, cancel := context.WithTimeout(context.Background(), Timeout)
	defer cancel()
	serverCgf, clientCgf, _, err := createDTLSConfig()
	require.NoError(t, err)

	ld, err := coapNet.NewDTLSListener("udp4", "", serverCgf)
	require.NoError(t, err)
	defer func() {
		errC := ld.Close()
		require.NoError(t, errC)
	}()

	checkClose := semaphore.NewWeighted(1)
	err = checkClose.Acquire(ctx, 1)
	require.NoError(t, err)

	sd := dtls.NewServer(
		options.WithOnNewConn(func(cc *client.Conn) {
			cc.AddOnClose(func() {
				checkClose.Release(1)
			})
		}),
		options.WithKeepAlive(3, 100*time.Millisecond, func(cc *client.Conn) {
			require.False(t, inactivityDetected.Load())
			inactivityDetected.Store(true)
			errC := cc.Close()
			require.NoError(t, errC)
		}),
		options.WithPeriodicRunner(periodic.New(ctx.Done(), time.Millisecond*10)),
	)

	var serverWg sync.WaitGroup
	defer func() {
		sd.Stop()
		serverWg.Wait()
	}()
	serverWg.Add(1)
	go func() {
		defer serverWg.Done()
		errS := sd.Serve(ld)
		assert.NoError(t, errS)
	}()

	cc, err := piondtls.Dial("udp4", &net.UDPAddr{IP: []byte{127, 0, 0, 1}, Port: ld.Addr().(*net.UDPAddr).Port}, clientCgf)
	require.NoError(t, err)

	p := pool.NewMessage(ctx)
	p.SetCode(codes.GET)
	err = p.SetPath("/")
	require.NoError(t, err)
	p.SetMessageID(12345)
	p.SetType(message.NonConfirmable)

	data, err := p.MarshalWithEncoder(coder.DefaultCoder)
	require.NoError(t, err)
	_, err = cc.Write(data)
	require.NoError(t, err)

	err = checkClose.Acquire(ctx, 1)
	require.NoError(t, err)
	require.True(t, inactivityDetected.Load())
}

func TestServerRejectsMalformedConfirmableWithoutClosingSession(t *testing.T) {
	serverCgf, clientCgf, _, err := createDTLSConfig()
	require.NoError(t, err)

	ld, err := coapNet.NewDTLSListener("udp4", "", serverCgf)
	require.NoError(t, err)
	defer func() {
		errC := ld.Close()
		require.NoError(t, errC)
	}()

	var newConnCount atomic.Int32
	var closed atomic.Bool
	sd := dtls.NewServer(options.WithOnNewConn(func(cc *client.Conn) {
		newConnCount.Add(1)
		cc.AddOnClose(func() {
			closed.Store(true)
		})
	}))
	var serverWg sync.WaitGroup
	defer func() {
		sd.Stop()
		serverWg.Wait()
	}()
	serverWg.Add(1)
	go func() {
		defer serverWg.Done()
		errS := sd.Serve(ld)
		assert.NoError(t, errS)
	}()

	cc, err := piondtls.Dial("udp4", &net.UDPAddr{IP: []byte{127, 0, 0, 1}, Port: ld.Addr().(*net.UDPAddr).Port}, clientCgf)
	require.NoError(t, err)
	defer func() {
		errC := cc.Close()
		require.NoError(t, errC)
	}()

	sendAndRead := func(req []byte) []byte {
		require.NoError(t, cc.SetDeadline(time.Now().Add(time.Second)))
		_, errW := cc.Write(req)
		require.NoError(t, errW)
		buf := make([]byte, 1500)
		n, errR := cc.Read(buf)
		require.NoError(t, errR)
		return buf[:n]
	}
	requireReset := func(datagram []byte, mid uint16) {
		require.Len(t, datagram, 4)
		require.Equal(t, byte(0x70), datagram[0])
		require.Equal(t, byte(0x00), datagram[1])
		require.Equal(t, mid, uint16(datagram[2])<<8|uint16(datagram[3]))
	}

	// Malformed CON: version=1, type=CON, TKL=9 (invalid), MID=0x2222.
	requireReset(sendAndRead([]byte{0x49, 0x01, 0x22, 0x22}), 0x2222)
	// The same session still answers a valid CoAP ping.
	requireReset(sendAndRead([]byte{0x40, 0x00, 0x33, 0x33}), 0x3333)

	require.Equal(t, int32(1), newConnCount.Load())
	require.False(t, closed.Load())
}

func TestServerDiscardsOversizedMessagesWithoutClosingSession(t *testing.T) {
	serverConfig, clientConfig, _, err := createDTLSConfig()
	require.NoError(t, err)

	listener, err := coapNet.NewDTLSListener("udp4", "", serverConfig)
	require.NoError(t, err)
	defer func() {
		require.NoError(t, listener.Close())
	}()

	var opened atomic.Int32
	var closed atomic.Bool
	reported := make(chan error, 2)
	server := dtls.NewServer(
		options.WithMaxMessageSize(1024),
		options.WithErrors(func(err error) { reported <- err }),
		options.WithOnNewConn(func(conn *client.Conn) {
			opened.Add(1)
			conn.AddOnClose(func() { closed.Store(true) })
		}),
	)
	var serverWg sync.WaitGroup
	defer func() {
		server.Stop()
		serverWg.Wait()
	}()
	serverWg.Add(1)
	go func() {
		defer serverWg.Done()
		assert.NoError(t, server.Serve(listener))
	}()

	conn, err := piondtls.Dial(
		"udp4",
		&net.UDPAddr{IP: []byte{127, 0, 0, 1}, Port: listener.Addr().(*net.UDPAddr).Port},
		clientConfig,
	)
	require.NoError(t, err)
	defer func() {
		require.NoError(t, conn.Close())
	}()

	sendAndRead := func(request []byte) []byte {
		require.NoError(t, conn.SetDeadline(time.Now().Add(time.Second)))
		_, err := conn.Write(request)
		require.NoError(t, err)
		response := make([]byte, 1500)
		n, err := conn.Read(response)
		require.NoError(t, err)
		return response[:n]
	}
	assertPingResponse := func(messageID byte) {
		response := sendAndRead([]byte{0x40, 0x00, messageID, messageID})
		require.Equal(t, []byte{0x70, 0x00, messageID, messageID}, response)
	}
	makePost := func(size int, messageID byte) []byte {
		request := []byte{0x50, 0x02, messageID, messageID, 0xff}
		return append(request, make([]byte, size-len(request))...)
	}

	_, err = conn.Write(makePost(int(client.DefaultMTU)+1, 0x11))
	require.NoError(t, err)
	assertPingResponse(0x33)
	select {
	case readErr := <-reported:
		require.Contains(t, readErr.Error(), "buffer is too small")
	case <-time.After(time.Second):
		t.Fatal("oversized DTLS record was not reported")
	}

	_, err = conn.Write(makePost(1025, 0x22))
	require.NoError(t, err)
	assertPingResponse(0x44)
	select {
	case readErr := <-reported:
		require.Contains(t, readErr.Error(), "max message size(1024) was exceeded 1025")
	case <-time.After(time.Second):
		t.Fatal("message exceeding MaxMessageSize was not reported")
	}

	require.Equal(t, int32(1), opened.Load())
	require.False(t, closed.Load())
}

// createDTLSOptionsConfig builds DTLSServerOptions / DTLSClientOptions using
// PKI certificates — mirrors createDTLSConfig but returns the options-based
// wrappers instead of deprecated *piondtls.Config pointers.
func createDTLSOptionsConfig() (serverOpts coapNet.DTLSServerOptions, clientOpts dtls.DTLSClientOptions, clientSerial *big.Int, err error) {
	// root cert
	ca, rootBytes, _, caPriv, err := pki.GenerateCA()
	if err != nil {
		return
	}
	certPool, err := pki.LoadCertPool(rootBytes)
	if err != nil {
		return
	}
	// server cert
	certBytes, keyBytes, err := pki.GenerateCertificate(ca, caPriv, "server@test.com")
	if err != nil {
		return
	}
	serverCert, err := pki.LoadKeyAndCertificate(keyBytes, certBytes)
	if err != nil {
		return
	}
	serverOpts = coapNet.NewDTLSServerOptions(
		piondtls.WithCertificates(*serverCert),
		piondtls.WithExtendedMasterSecret(piondtls.RequireExtendedMasterSecret),
		piondtls.WithClientCAs(certPool),
		piondtls.WithClientAuth(piondtls.RequireAndVerifyClientCert),
	)
	// client cert
	certBytes, keyBytes, err = pki.GenerateCertificate(ca, caPriv, "client@test.com")
	if err != nil {
		return
	}
	clientCert, err := pki.LoadKeyAndCertificate(keyBytes, certBytes)
	if err != nil {
		return
	}
	clientInfo, err := x509.ParseCertificate(clientCert.Certificate[0])
	if err != nil {
		return
	}
	clientSerial = clientInfo.SerialNumber
	clientOpts = dtls.NewDTLSClientOptions(
		piondtls.WithCertificates(*clientCert),
		piondtls.WithExtendedMasterSecret(piondtls.RequireExtendedMasterSecret),
		piondtls.WithRootCAs(certPool),
		piondtls.WithInsecureSkipVerify(true),
	)
	return
}

// TestServerOnNewConnReadsConnectionStateWithoutManualHandshake verifies that
// the server completes the DTLS handshake before invoking OnNewConn, so the
// callback can safely call dtlsConn.ConnectionState() without needing to call
// HandshakeContext itself.
func TestServerOnNewConnReadsConnectionStateWithoutManualHandshake(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), Timeout)
	defer cancel()
	serverCfg, clientCfg, clientSerial, err := createDTLSConfig()
	require.NoError(t, err)

	ld, err := coapNet.NewDTLSListener("udp4", "", serverCfg)
	require.NoError(t, err)
	defer func() {
		errC := ld.Close()
		require.NoError(t, errC)
	}()

	onNewConn := func(cc *client.Conn) {
		dtlsConn, ok := cc.NetConn().(*piondtls.Conn)
		if !assert.True(t, ok) {
			return
		}
		// Handshake was already performed by the server before OnNewConn is called,
		// so ConnectionState() must succeed without a manual HandshakeContext call.
		state, ok := dtlsConn.ConnectionState()
		if !assert.True(t, ok) {
			return
		}
		if !assert.NotEmpty(t, state.PeerCertificates) {
			return
		}
		clientCert, errP := x509.ParseCertificate(state.PeerCertificates[0])
		if !assert.NoError(t, errP) { //nolint:testifylint
			return
		}
		cc.SetContextValue("client-cert", clientCert)
		cc.SetContextValue("client-cert", clientCert)
	}
	handle := func(w *responsewriter.ResponseWriter[*client.Conn], r *pool.Message) {
		clientCert, _ := r.Context().Value("client-cert").(*x509.Certificate)
		require.NotNil(t, clientCert)
		assert.Equal(t, clientSerial, clientCert.SerialNumber)
		errH := w.SetResponse(codes.Content, message.TextPlain, bytes.NewReader([]byte("done")))
		assert.NoError(t, errH)
	}

	sd := dtls.NewServer(options.WithHandlerFunc(handle), options.WithOnNewConn(onNewConn))
	var wg sync.WaitGroup
	defer func() {
		sd.Stop()
		wg.Wait()
	}()
	wg.Add(1)
	go func() {
		defer wg.Done()
		errS := sd.Serve(ld)
		assert.NoError(t, errS)
	}()

	cc, err := dtls.Dial(ld.Addr().String(), clientCfg)
	require.NoError(t, err)
	defer func() {
		errC := cc.Close()
		require.NoError(t, errC)
		<-cc.Done()
	}()

	_, err = cc.Get(ctx, "/")
	require.NoError(t, err)
}

// stalledHandshakeConn wraps a net.Conn and adds a HandshakeContext that blocks
// until the provided context is cancelled, simulating a stalled DTLS handshake.
type stalledHandshakeConn struct {
	net.Conn
}

func (c *stalledHandshakeConn) HandshakeContext(ctx context.Context) error {
	<-ctx.Done()
	return ctx.Err()
}

// singleConnListener is a minimal Listener that returns one conn on the first
// AcceptWithContext call and then blocks until its own context is cancelled.
type singleConnListener struct {
	ch chan net.Conn
}

func newSingleConnListener(conn net.Conn) *singleConnListener {
	l := &singleConnListener{ch: make(chan net.Conn, 1)}
	l.ch <- conn
	return l
}

func (l *singleConnListener) AcceptWithContext(ctx context.Context) (net.Conn, error) {
	select {
	case conn := <-l.ch:
		return conn, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

func (l *singleConnListener) Close() error { return nil }

// TestServerHandshakeTimeout verifies that WithDTLSHandshakeTimeout causes
// stalled DTLS handshakes to be abandoned and reported via the error callback.
//
// pion/dtls completes the handshake inside Accept(), so we use a synthetic
// Listener that returns a connection whose HandshakeContext blocks until the
// timeout fires, properly exercising the timeout path in serveConnection.
func TestServerHandshakeTimeout(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), Timeout)
	defer cancel()

	// The stalled conn blocks HandshakeContext until the context deadline.
	clientSide, serverSide := net.Pipe()
	defer func() { _ = clientSide.Close() }()
	connListener := newSingleConnListener(&stalledHandshakeConn{serverSide})

	errCh := make(chan error, 1)
	sd := dtls.NewServer(
		options.WithDTLSHandshakeTimeout(time.Millisecond),
		options.WithErrors(func(err error) {
			select {
			case errCh <- err:
			default:
			}
		}),
	)
	var serverWg sync.WaitGroup
	defer func() {
		sd.Stop()
		serverWg.Wait()
	}()
	serverWg.Add(1)
	go func() {
		defer serverWg.Done()
		errS := sd.Serve(connListener)
		assert.NoError(t, errS)
	}()

	select {
	case err := <-errCh:
		require.ErrorContains(t, err, "handshake failed")
	case <-ctx.Done():
		t.Fatal("timed out waiting for handshake error callback")
	}
}

// TestServerCleanUpConnsWithOptions mirrors TestServerCleanUpConns but uses
// the generic NewDTLSListener and Dial API.
func TestServerCleanUpConnsWithOptions(t *testing.T) {
	serverOpts := coapNet.NewDTLSServerOptions(
		piondtls.WithPSK(func(hint []byte) ([]byte, error) {
			fmt.Printf("Hint: %s \n", hint)
			return []byte{0xAB, 0xC1, 0x23}, nil
		}),
		piondtls.WithPSKIdentityHint([]byte("Pion DTLS Server")),
		piondtls.WithCipherSuites(piondtls.TLS_PSK_WITH_AES_128_CCM_8),
	)
	clientOpts := dtls.NewDTLSClientOptions(
		piondtls.WithPSK(func(hint []byte) ([]byte, error) {
			fmt.Printf("Hint: %s \n", hint)
			return []byte{0xAB, 0xC1, 0x23}, nil
		}),
		piondtls.WithPSKIdentityHint([]byte("Pion DTLS Server")),
		piondtls.WithCipherSuites(piondtls.TLS_PSK_WITH_AES_128_CCM_8),
	)

	ld, err := coapNet.NewDTLSListener("udp4", "", serverOpts)
	require.NoError(t, err)
	defer func() {
		errC := ld.Close()
		require.NoError(t, errC)
	}()
	ctx, cancel := context.WithTimeout(context.Background(), Timeout)
	defer cancel()

	checkClose := semaphore.NewWeighted(2)
	err = checkClose.Acquire(ctx, 2)
	require.NoError(t, err)
	defer func() {
		err = checkClose.Acquire(ctx, 2)
		require.NoError(t, err)
	}()
	sd := dtls.NewServer(options.WithOnNewConn(func(cc *client.Conn) {
		cc.AddOnClose(func() {
			checkClose.Release(1)
		})
	}))
	defer sd.Stop()

	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		errS := sd.Serve(ld)
		assert.NoError(t, errS)
	}()

	cc, err := dtls.Dial(ld.Addr().String(), clientOpts)
	require.NoError(t, err)
	cc.AddOnClose(func() {
		checkClose.Release(1)
	})
	ctxPing, cancel := context.WithTimeout(ctx, time.Second)
	defer cancel()
	err = cc.Ping(ctxPing)
	require.NoError(t, err)
	err = cc.Close()
	require.NoError(t, err)
	<-cc.Done()
}

// TestServerSetContextValueWithPKIAndOptions mirrors TestServerSetContextValueWithPKI
// but uses the generic NewDTLSListener and Dial API.
func TestServerSetContextValueWithPKIAndOptions(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), Timeout)
	defer cancel()
	serverOpts, clientOpts, clientSerial, err := createDTLSOptionsConfig()
	require.NoError(t, err)

	ld, err := coapNet.NewDTLSListener("udp4", "", serverOpts)
	require.NoError(t, err)
	defer func() {
		errC := ld.Close()
		require.NoError(t, errC)
	}()

	onNewConn := func(cc *client.Conn) {
		dtlsConn, ok := cc.NetConn().(*piondtls.Conn)
		assert.True(t, ok)
		errH := dtlsConn.HandshakeContext(ctx)
		assert.NoError(t, errH) //nolint:testifylint
		state, ok := dtlsConn.ConnectionState()
		assert.True(t, ok)
		clientCert, errP := x509.ParseCertificate(state.PeerCertificates[0])
		assert.NoError(t, errP) //nolint:testifylint
		cc.SetContextValue("client-cert", clientCert)
	}
	handle := func(w *responsewriter.ResponseWriter[*client.Conn], r *pool.Message) {
		clientCert := r.Context().Value("client-cert").(*x509.Certificate)
		assert.Equal(t, clientCert.SerialNumber, clientSerial)
		assert.NotNil(t, clientCert)
		errH := w.SetResponse(codes.Content, message.TextPlain, bytes.NewReader([]byte("done")))
		assert.NoError(t, errH)
	}

	sd := dtls.NewServer(options.WithHandlerFunc(handle), options.WithOnNewConn(onNewConn))
	var wg sync.WaitGroup
	defer func() {
		sd.Stop()
		wg.Wait()
	}()
	wg.Add(1)
	go func() {
		defer wg.Done()
		errS := sd.Serve(ld)
		assert.NoError(t, errS)
	}()

	cc, err := dtls.Dial(ld.Addr().String(), clientOpts)
	require.NoError(t, err)
	defer func() {
		errC := cc.Close()
		require.NoError(t, errC)
		<-cc.Done()
	}()

	_, err = cc.Get(ctx, "/")
	require.NoError(t, err)
}

func TestServerContinuesAfterConnectionAttemptEOF(t *testing.T) {
	for _, useOptions := range []bool{false, true} {
		for _, wrapped := range []bool{false, true} {
			t.Run(fmt.Sprintf("options=%t/wrapped=%t", useOptions, wrapped), func(t *testing.T) {
				var attempts atomic.Int32
				attempt := func(net.Addr) error {
					if attempts.Add(1) == 2 {
						if wrapped {
							return fmt.Errorf("connection policy: %w", io.EOF)
						}
						return io.EOF
					}
					return nil
				}
				psk := func([]byte) ([]byte, error) { return []byte{0xAB, 0xC1, 0x23}, nil }
				config := &piondtls.Config{
					PSK:                 psk,
					PSKIdentityHint:     []byte("identity"),
					CipherSuites:        []piondtls.CipherSuiteID{piondtls.TLS_PSK_WITH_AES_128_CCM_8},
					OnConnectionAttempt: attempt,
				}
				var listener *coapNet.DTLSListener
				var err error
				if useOptions {
					listener, err = coapNet.NewDTLSListener("udp4", "127.0.0.1:0", coapNet.NewDTLSServerOptions(
						piondtls.WithPSK(psk),
						piondtls.WithPSKIdentityHint([]byte("identity")),
						piondtls.WithCipherSuites(piondtls.TLS_PSK_WITH_AES_128_CCM_8),
						piondtls.WithOnConnectionAttempt(attempt),
					))
				} else {
					listener, err = coapNet.NewDTLSListener("udp4", "127.0.0.1:0", config)
				}
				require.NoError(t, err)
				errorsCh := make(chan error, 1)
				server := dtls.NewServer(options.WithErrors(func(err error) { errorsCh <- err }))
				done := make(chan error, 1)
				go func() { done <- server.Serve(listener) }()
				t.Cleanup(func() {
					server.Stop()
					require.NoError(t, <-done)
				})

				ctx, cancel := context.WithTimeout(context.Background(), Timeout)
				defer cancel()
				first, err := dtls.Dial(listener.Addr().String(), config)
				require.NoError(t, err)
				defer first.Close()
				require.NoError(t, first.Ping(ctx))

				second, err := dtls.Dial(listener.Addr().String(), config)
				require.NoError(t, err)
				defer second.Close()
				require.NoError(t, second.Ping(ctx))
				require.NoError(t, first.Ping(ctx))
				require.GreaterOrEqual(t, attempts.Load(), int32(3))
				select {
				case err := <-errorsCh:
					require.ErrorIs(t, err, io.EOF)
				case <-ctx.Done():
					t.Fatal("connection attempt error was not reported")
				}
			})
		}
	}
}

func TestServerStopsWhenListenerCloses(t *testing.T) {
	listener, err := coapNet.NewDTLSListener("udp4", "127.0.0.1:0", coapNet.NewDTLSServerOptions(
		piondtls.WithPSK(func([]byte) ([]byte, error) { return []byte{0xAB, 0xC1, 0x23}, nil }),
		piondtls.WithPSKIdentityHint([]byte("identity")),
		piondtls.WithCipherSuites(piondtls.TLS_PSK_WITH_AES_128_CCM_8),
	))
	require.NoError(t, err)
	server := dtls.NewServer()
	done := make(chan error, 1)
	go func() { done <- server.Serve(listener) }()
	defer server.Stop()
	require.NoError(t, listener.Close())
	select {
	case err = <-done:
		require.NoError(t, err)
	case <-time.After(Timeout):
		t.Fatal("server did not stop after the listener closed")
	}
}
