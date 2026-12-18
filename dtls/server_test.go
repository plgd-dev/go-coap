package dtls_test

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"io"
	"math/big"
	"net"
	"strings"
	"sync"
	"testing"
	"time"

	piondtls "github.com/pion/dtls/v3"
	"github.com/plgd-dev/go-coap/v3/dtls"
	dtlsServer "github.com/plgd-dev/go-coap/v3/dtls/server"
	"github.com/plgd-dev/go-coap/v3/examples/dtls/pki"
	"github.com/plgd-dev/go-coap/v3/message"
	"github.com/plgd-dev/go-coap/v3/message/codes"
	"github.com/plgd-dev/go-coap/v3/message/pool"
	"github.com/plgd-dev/go-coap/v3/mux"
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
			fmt.Printf("Hint: %q\n", hint)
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
	reported := make(chan error, 16)
	server := dtls.NewServer(
		options.WithMaxMessageSize(1024),
		options.WithErrors(func(err error) {
			select {
			case reported <- err:
			default:
			}
		}),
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
		_, errW := conn.Write(request)
		require.NoError(t, errW)
		response := make([]byte, 1500)
		n, errR := conn.Read(response)
		require.NoError(t, errR)
		return response[:n]
	}
	assertPingResponse := func(messageID byte) {
		response := sendAndRead([]byte{0x40, 0x00, messageID, messageID})
		require.Equal(t, []byte{0x70, 0x00, messageID, messageID}, response)
	}
	makePost := func(size int, messageID byte) []byte {
		request := make([]byte, size)
		copy(request, []byte{0x50, 0x02, messageID, messageID, 0xff})
		return request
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

func TestServerBoundsUnknownCriticalOptionDiagnostic(t *testing.T) {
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

	sendAndRead := func(req []byte) *pool.Message {
		require.NoError(t, cc.SetDeadline(time.Now().Add(time.Second)))
		_, errW := cc.Write(req)
		require.NoError(t, errW)
		buf := make([]byte, 1500)
		n, errR := cc.Read(buf)
		require.NoError(t, errR)
		require.LessOrEqual(t, n, len(req), "reply must not be larger than its request")
		resp := pool.NewMessage(context.Background())
		_, errU := resp.UnmarshalWithDecoder(coder.DefaultCoder, buf[:n])
		require.NoError(t, errU)
		return resp
	}

	req := pool.NewMessage(context.Background())
	req.SetType(message.Confirmable)
	req.SetCode(codes.GET)
	req.SetMessageID(0x4444)
	req.SetToken([]byte{1})
	for optionID := message.OptionID(1001); optionID < 1400; optionID += 2 {
		req.AddOptionBytes(optionID, nil)
	}
	request, err := req.MarshalWithEncoder(coder.DefaultCoder)
	require.NoError(t, err)

	resp := sendAndRead(request)
	require.Equal(t, codes.BadOption, resp.Code())
	require.Equal(t, message.Acknowledgement, resp.Type())
	require.Equal(t, int32(0x4444), resp.MessageID())
	diagnostic, err := resp.ReadBody()
	require.NoError(t, err)
	require.True(t, bytes.HasPrefix(diagnostic, []byte("unknown critical option(s): 1001,")), "diagnostic=%q", diagnostic)
	require.True(t, bytes.HasSuffix(diagnostic, []byte(",...")), "diagnostic=%q", diagnostic)

	// The same session still serves a valid request.
	validRequest := pool.NewMessage(context.Background())
	validRequest.SetType(message.Confirmable)
	validRequest.SetCode(codes.GET)
	validRequest.SetMessageID(0x4445)
	validRequest.SetToken([]byte{2})
	request, err = validRequest.MarshalWithEncoder(coder.DefaultCoder)
	require.NoError(t, err)
	require.NoError(t, cc.SetDeadline(time.Now().Add(time.Second)))
	_, err = cc.Write(request)
	require.NoError(t, err)
	buf := make([]byte, 1500)
	n, err := cc.Read(buf)
	require.NoError(t, err)
	resp = pool.NewMessage(context.Background())
	_, err = resp.UnmarshalWithDecoder(coder.DefaultCoder, buf[:n])
	require.NoError(t, err)
	require.Equal(t, codes.NotFound, resp.Code())

	require.Equal(t, int32(1), newConnCount.Load())
	require.False(t, closed.Load())
}

func TestServerAcceptsOCFContentFormatVersionOptions(t *testing.T) {
	serverCgf, clientCgf, _, err := createDTLSConfig()
	require.NoError(t, err)

	ld, err := coapNet.NewDTLSListener("udp4", "", serverCgf)
	require.NoError(t, err)
	defer func() {
		errC := ld.Close()
		require.NoError(t, errC)
	}()

	ocfVersion := []byte{0x08, 0x00}
	type received struct {
		accept, content []byte
		acceptErr       error
		contentErr      error
	}
	handled := make(chan received, 1)
	m := mux.NewRouter()
	err = m.Handle("/oic/res", mux.HandlerFunc(func(w mux.ResponseWriter, r *mux.Message) {
		var got received
		got.accept, got.acceptErr = r.Options().GetBytes(message.OCFAcceptContentFormatVersion)
		got.content, got.contentErr = r.Options().GetBytes(message.OCFContentFormatVersion)
		got.accept = append([]byte(nil), got.accept...)
		got.content = append([]byte(nil), got.content...)
		handled <- got
		assert.NoError(t, w.SetResponse(codes.Changed, message.TextPlain, nil))
	}))
	require.NoError(t, err)

	sd := dtls.NewServer(options.WithMux(m))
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

	// An OCF 1.0 device sends both options with every request.
	req := pool.NewMessage(context.Background())
	req.SetType(message.NonConfirmable)
	req.SetCode(codes.POST)
	req.SetMessageID(0x5555)
	req.SetToken([]byte{3})
	require.NoError(t, req.SetPath("/oic/res"))
	req.AddOptionBytes(message.OCFAcceptContentFormatVersion, ocfVersion)
	req.AddOptionBytes(message.OCFContentFormatVersion, ocfVersion)
	request, err := req.MarshalWithEncoder(coder.DefaultCoder)
	require.NoError(t, err)

	require.NoError(t, cc.SetDeadline(time.Now().Add(time.Second)))
	_, err = cc.Write(request)
	require.NoError(t, err)
	buf := make([]byte, 1500)
	n, err := cc.Read(buf)
	require.NoError(t, err)
	resp := pool.NewMessage(context.Background())
	_, err = resp.UnmarshalWithDecoder(coder.DefaultCoder, buf[:n])
	require.NoError(t, err)
	require.Equal(t, codes.Changed, resp.Code())
	require.Equal(t, []byte{3}, []byte(resp.Token()))
	select {
	case got := <-handled:
		require.NoError(t, got.acceptErr)
		require.NoError(t, got.contentErr)
		require.Equal(t, ocfVersion, got.accept)
		require.Equal(t, ocfVersion, got.content)
	default:
		require.Fail(t, "the request did not reach the handler")
	}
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

// blockedHandlerServer serves one net.Pipe connection with a handler that
// blocks on every non-confirmable request until release is called.
type blockedHandlerServer struct {
	sd         *dtlsServer.Server
	clientSide net.Conn
	conn       chan *client.Conn
	nonHandled atomic.Int32
	conHandled chan struct{}
	release    func()
	serveDone  chan struct{}
	readerDone chan struct{}
	// received gets the datagrams the server sends, while it has room.
	received chan []byte

	errorRecorder
}

func newBlockedHandlerServer(t *testing.T, opts ...dtlsServer.Option) *blockedHandlerServer {
	clientSide, serverSide := net.Pipe()
	releaseCh := make(chan struct{})
	b := &blockedHandlerServer{
		clientSide: clientSide,
		conn:       make(chan *client.Conn, 1),
		conHandled: make(chan struct{}, 1),
		release:    sync.OnceFunc(func() { close(releaseCh) }),
		serveDone:  make(chan struct{}),
		readerDone: make(chan struct{}),
		received:   make(chan []byte, 16),
	}
	opts = append([]dtlsServer.Option{
		options.WithHandlerFunc(func(_ *responsewriter.ResponseWriter[*client.Conn], r *pool.Message) {
			if r.Type() == message.Confirmable {
				select {
				case b.conHandled <- struct{}{}:
				default:
				}
				return
			}
			b.nonHandled.Add(1)
			<-releaseCh
		}),
		options.WithErrors(b.record),
		options.WithOnNewConn(func(cc *client.Conn) { b.conn <- cc }),
	}, opts...)
	b.sd = dtls.NewServer(opts...)
	go func() {
		defer close(b.serveDone)
		assert.NoError(t, b.sd.Serve(newSingleConnListener(serverSide)))
	}()
	go func() {
		defer close(b.readerDone)
		buf := make([]byte, 1500)
		for {
			n, err := clientSide.Read(buf)
			if err != nil {
				return
			}
			select {
			case b.received <- bytes.Clone(buf[:n]):
			default:
			}
		}
	}()
	t.Cleanup(func() {
		b.release()
		b.sd.Stop()
		_ = clientSide.Close()
		<-b.serveDone
		<-b.readerDone
	})
	return b
}

// writeNonConfirmable writes count non-confirmable requests and fails if the
// server stops reading them.
func (b *blockedHandlerServer) writeNonConfirmable(t *testing.T, count int) {
	require.NoError(t, b.clientSide.SetWriteDeadline(time.Now().Add(Timeout)))
	for mid := range count {
		_, err := b.clientSide.Write([]byte{0x50, 0x01, byte(mid >> 8), byte(mid)})
		require.NoError(t, err, "request %v was not read", mid)
	}
	require.NoError(t, b.clientSide.SetWriteDeadline(time.Time{}))
}

// waitForReadLoop sends a CoAP ping and waits for its Reset. The session
// answers a ping on its read loop without queuing it, and it never drops one
// for a full queue, so once the Reset arrives, every datagram written before
// the ping has been processed.
func (b *blockedHandlerServer) waitForReadLoop(t *testing.T) {
	require.NoError(t, b.clientSide.SetWriteDeadline(time.Now().Add(Timeout)))
	_, err := b.clientSide.Write([]byte{0x40, 0x00, 0xff, 0xfe})
	require.NoError(t, err)
	require.NoError(t, b.clientSide.SetWriteDeadline(time.Time{}))
	timeout := time.After(Timeout)
	for {
		select {
		case datagram := <-b.received:
			if bytes.Equal(datagram, []byte{0x70, 0x00, 0xff, 0xfe}) {
				return
			}
		case <-timeout:
			t.Fatal("no reset for the ping")
		}
	}
}

// TestServerReadsConnectionWhileHandlerIsBusy verifies that a session keeps
// reading its connection while the handler is slower than the peer, drops
// datagrams beyond its received message queue and reports the drops.
func TestServerReadsConnectionWhileHandlerIsBusy(t *testing.T) {
	const queueSize = 4
	b := newBlockedHandlerServer(t, options.WithReceivedMessageQueueSize(queueSize))
	b.writeNonConfirmable(t, 1000)
	// The drops are reported at least once; how often depends on timing.
	require.True(t, b.is(client.ErrReceivedMessageQueueFull), "dropped datagrams are reported")
	// Release the handler only once the last request has been queued or
	// dropped, so that none of them takes a slot the handler frees.
	b.waitForReadLoop(t)
	b.release()
	b.waitForConfirmableHandled(t)
	// The request being handled when the queue filled up, and the queued ones.
	handled := b.nonHandled.Load()
	require.GreaterOrEqual(t, handled, int32(queueSize))
	require.LessOrEqual(t, handled, int32(queueSize+1))
}

// TestServerStopWhileHandlerIsBlocked verifies that once the server is stopped
// while a handler is blocked, the session dispatches none of the queued
// requests, closes the connection and lets Serve return once the handler does.
func TestServerStopWhileHandlerIsBlocked(t *testing.T) {
	const queueSize = 4
	b := newBlockedHandlerServer(t, options.WithReceivedMessageQueueSize(queueSize))
	b.writeNonConfirmable(t, 100)
	require.Eventually(t, func() bool { return b.nonHandled.Load() == 1 }, Timeout, time.Millisecond)
	cc := <-b.conn

	b.sd.Stop()
	select {
	case <-cc.Done():
	case <-time.After(Timeout):
		t.Fatal("connection shutdown did not start")
	}
	select {
	case <-b.readerDone:
	case <-time.After(Timeout):
		t.Fatal("connection was not closed")
	}
	// Give the shutdown time to stop dispatching before the handler returns.
	time.Sleep(50 * time.Millisecond)
	b.release()
	select {
	case <-b.serveDone:
	case <-time.After(Timeout):
		t.Fatal("Serve did not return")
	}
	require.Equal(t, int32(1), b.nonHandled.Load(), "queued requests are not dispatched after stop")
}

// waitForConfirmableHandled writes a confirmable request until the handler
// gets one.
func (b *blockedHandlerServer) waitForConfirmableHandled(t *testing.T) {
	require.Eventually(t, func() bool {
		if _, err := b.clientSide.Write([]byte{0x40, 0x01, 0xff, 0xff}); err != nil {
			return false
		}
		select {
		case <-b.conHandled:
			return true
		case <-time.After(50 * time.Millisecond):
			return false
		}
	}, Timeout, time.Millisecond)
}

// TestServerDropsOversizedDatagram verifies that a datagram over the max
// message size is reported and dropped, a confirmable one rejected with a
// Reset (RFC 7252 section 4.2), and that the DTLS session goes on.
func TestServerDropsOversizedDatagram(t *testing.T) {
	b := newBlockedHandlerServer(t, options.WithMaxMessageSize(16))
	cc := <-b.conn
	require.NoError(t, b.clientSide.SetWriteDeadline(time.Now().Add(Timeout)))
	_, err := b.clientSide.Write(append([]byte{0x40, 0x01, 0x12, 0x34, 0xff}, make([]byte, 32)...))
	require.NoError(t, err)
	require.NoError(t, b.clientSide.SetWriteDeadline(time.Time{}))
	select {
	case rst := <-b.received:
		require.Equal(t, []byte{0x70, 0x00, 0x12, 0x34}, rst)
	case <-time.After(Timeout):
		t.Fatal("no reset for the oversized confirmable message")
	}
	b.waitForConfirmableHandled(t)
	require.True(t, b.contains("max message size(16) was exceeded 37"))
	require.Zero(t, b.nonHandled.Load())
	select {
	case <-cc.Done():
		t.Fatal("session ended")
	default:
	}
}

// newPSKConfig returns a DTLS configuration with a pre-shared key, for both
// the server and the client.
func newPSKConfig() *piondtls.Config {
	return &piondtls.Config{
		PSK: func([]byte) ([]byte, error) {
			return []byte{0xAB, 0xC1, 0x23}, nil
		},
		PSKIdentityHint: []byte("Pion DTLS Server"),
		CipherSuites:    []piondtls.CipherSuiteID{piondtls.TLS_PSK_WITH_AES_128_CCM_8},
	}
}

// errorRecorder collects reported errors.
type errorRecorder struct {
	mutex  sync.Mutex
	errors []error
}

func (r *errorRecorder) record(err error) {
	r.mutex.Lock()
	defer r.mutex.Unlock()
	r.errors = append(r.errors, err)
}

func (r *errorRecorder) is(target error) bool {
	r.mutex.Lock()
	defer r.mutex.Unlock()
	for _, err := range r.errors {
		if errors.Is(err, target) {
			return true
		}
	}
	return false
}

func (r *errorRecorder) as(target any) bool {
	r.mutex.Lock()
	defer r.mutex.Unlock()
	for _, err := range r.errors {
		if errors.As(err, target) {
			return true
		}
	}
	return false
}

func (r *errorRecorder) contains(text string) bool {
	r.mutex.Lock()
	defer r.mutex.Unlock()
	for _, err := range r.errors {
		if strings.Contains(err.Error(), text) {
			return true
		}
	}
	return false
}

// serveDTLS serves a DTLS listener with opts until the test ends and returns
// its address.
func serveDTLS(t *testing.T, opts ...dtlsServer.Option) string {
	l, err := coapNet.NewDTLSListener("udp", "127.0.0.1:0", newPSKConfig())
	require.NoError(t, err)
	sd := dtls.NewServer(opts...)
	serveDone := make(chan struct{})
	go func() {
		defer close(serveDone)
		assert.NoError(t, sd.Serve(l))
	}()
	t.Cleanup(func() {
		sd.Stop()
		<-serveDone
		_ = l.Close()
	})
	return l.Addr().String()
}

// TestServerDropsRecordLargerThanMTU verifies that a DTLS record larger than
// the read buffer (MTU) of the server is reported and dropped, and that the
// session goes on.
func TestServerDropsRecordLargerThanMTU(t *testing.T) {
	var serverErrors errorRecorder
	addr := serveDTLS(t,
		options.WithMTU(256),
		options.WithErrors(serverErrors.record),
		options.WithHandlerFunc(func(w *responsewriter.ResponseWriter[*client.Conn], _ *pool.Message) {
			assert.NoError(t, w.SetResponse(codes.Changed, message.TextPlain, nil))
		}),
	)
	cc, err := dtls.Dial(addr, newPSKConfig())
	require.NoError(t, err)
	defer func() {
		_ = cc.Close()
		<-cc.Done()
	}()

	ctx, cancel := context.WithTimeout(context.Background(), 500*time.Millisecond)
	defer cancel()
	// pion/dtls sends application data as one record, without fragmenting it,
	// so the record is larger than the server MTU: the report says so.
	_, err = cc.Post(ctx, "/a", message.TextPlain, bytes.NewReader(make([]byte, 512)))
	require.Error(t, err)
	require.Eventually(t, func() bool {
		return serverErrors.contains("DTLS record larger than the read buffer MTU(256)") && serverErrors.contains("buffer is too small")
	}, Timeout, time.Millisecond)

	ctx, cancel = context.WithTimeout(context.Background(), Timeout)
	defer cancel()
	resp, err := cc.Post(ctx, "/a", message.TextPlain, bytes.NewReader(make([]byte, 16)))
	require.NoError(t, err)
	require.Equal(t, codes.Changed, resp.Code())
}

// TestClientReportsFailedHandshake verifies that a failed handshake ends the
// client connection and is reported, and is not taken for a dropped DTLS
// record. Nothing listens on the closed port: the handshake fails with a
// refused connection where the system reports the ICMP port unreachable, and
// times out where it does not. The silent peer never answers, so the handshake
// times out. The error text depends on the system, so it is not checked.
func TestClientReportsFailedHandshake(t *testing.T) {
	closedPort := func(t *testing.T) string {
		l, err := net.ListenPacket("udp", "127.0.0.1:0")
		require.NoError(t, err)
		addr := l.LocalAddr().String()
		require.NoError(t, l.Close())
		return addr
	}
	silentPeer := func(t *testing.T) string {
		l, err := net.ListenPacket("udp", "127.0.0.1:0")
		require.NoError(t, err)
		t.Cleanup(func() { _ = l.Close() })
		return l.LocalAddr().String()
	}
	for name, peer := range map[string]func(t *testing.T) string{"closed port": closedPort, "silent peer": silentPeer} {
		t.Run(name, func(t *testing.T) {
			var clientErrors errorRecorder
			cc, err := dtls.Dial(peer(t), newPSKConfig(),
				options.WithHandshakeTimeout(500*time.Millisecond),
				options.WithErrors(clientErrors.record),
			)
			require.NoError(t, err)
			select {
			case <-cc.Done():
			case <-time.After(Timeout):
				t.Fatal("client connection did not end")
			}
			require.Eventually(t, func() bool { return clientErrors.contains("cannot read from connection") }, Timeout, time.Millisecond)
			require.False(t, clientErrors.contains("DTLS record larger than the read buffer"))
		})
	}
}

// TestClientReportsOversizedDatagram verifies that a DTLS client reports a
// datagram over its max message size, which it drops.
func TestClientReportsOversizedDatagram(t *testing.T) {
	addr := serveDTLS(t, options.WithHandlerFunc(func(w *responsewriter.ResponseWriter[*client.Conn], _ *pool.Message) {
		assert.NoError(t, w.SetResponse(codes.Content, message.TextPlain, bytes.NewReader(make([]byte, 256))))
	}))
	var clientErrors errorRecorder
	cc, err := dtls.Dial(addr, newPSKConfig(), options.WithMaxMessageSize(64), options.WithErrors(clientErrors.record))
	require.NoError(t, err)
	defer func() {
		_ = cc.Close()
		<-cc.Done()
	}()

	ctx, cancel := context.WithTimeout(context.Background(), 500*time.Millisecond)
	defer cancel()
	_, err = cc.Get(ctx, "/a")
	require.Error(t, err)
	require.True(t, clientErrors.contains("max message size(64) was exceeded"))
	select {
	case <-cc.Done():
		t.Fatal("client connection ended")
	default:
	}
}

// TestServerClosesConnectionOnProcessError verifies that an error other than
// a malformed message, here one of the request monitor, which closes the
// connection by contract, ends the session and closes its connection.
func TestServerClosesConnectionOnProcessError(t *testing.T) {
	errMonitor := errors.New("request refused by monitor")
	b := newBlockedHandlerServer(t, options.WithRequestMonitor(func(*client.Conn, *pool.Message) (bool, error) {
		return false, errMonitor
	}))
	cc := <-b.conn
	require.NoError(t, b.clientSide.SetWriteDeadline(time.Now().Add(Timeout)))
	_, err := b.clientSide.Write([]byte{0x50, 0x01, 0x00, 0x01})
	require.NoError(t, err)
	select {
	case <-cc.Done():
	case <-time.After(Timeout):
		t.Fatal("session did not end")
	}
	select {
	case <-b.readerDone:
	case <-time.After(Timeout):
		t.Fatal("connection was not closed")
	}
	require.Eventually(t, func() bool { return b.is(errMonitor) }, Timeout, time.Millisecond)
	require.Zero(t, b.nonHandled.Load())
}

// TestServerCleanUpConnsWithOptions mirrors TestServerCleanUpConns but uses
// the generic NewDTLSListener and Dial API.
func TestServerCleanUpConnsWithOptions(t *testing.T) {
	serverOpts := coapNet.NewDTLSServerOptions(
		piondtls.WithPSK(func(hint []byte) ([]byte, error) {
			fmt.Printf("Hint: %q\n", hint)
			return []byte{0xAB, 0xC1, 0x23}, nil
		}),
		piondtls.WithPSKIdentityHint([]byte("Pion DTLS Server")),
		piondtls.WithCipherSuites(piondtls.TLS_PSK_WITH_AES_128_CCM_8),
	)
	clientOpts := dtls.NewDTLSClientOptions(
		piondtls.WithPSK(func(hint []byte) ([]byte, error) {
			fmt.Printf("Hint: %q\n", hint)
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
