package tcp_test

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/binary"
	"io"
	"math/big"
	"net"
	"sync"
	"testing"
	"time"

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
	"github.com/plgd-dev/go-coap/v3/tcp"
	"github.com/plgd-dev/go-coap/v3/tcp/client"
	"github.com/plgd-dev/go-coap/v3/tcp/coder"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/sync/semaphore"
)

func TestProcessReceivedMessageFuncRunsOnTCPServer(t *testing.T) {
	listener, err := coapNet.NewTCPListener("tcp", "")
	require.NoError(t, err)
	defer listener.Close()

	processCalls := make(chan struct{}, 8)
	handlerCalls := make(chan struct{}, 8)
	server := tcp.NewServer(
		options.WithProcessReceivedMessageFunc(func(req *pool.Message, cc *client.Conn, handler config.HandlerFunc[*client.Conn]) {
			processCalls <- struct{}{}
			cc.ProcessReceivedMessageWithHandler(req, handler)
		}),
		options.WithHandlerFunc(func(w *responsewriter.ResponseWriter[*client.Conn], _ *pool.Message) {
			handlerCalls <- struct{}{}
			assert.NoError(t, w.SetResponse(codes.Content, message.TextPlain, nil))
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

	cc, err := tcp.Dial(listener.Addr().String())
	require.NoError(t, err)
	defer cc.Close()
	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	response, err := cc.Get(ctx, "/resource")
	require.NoError(t, err)
	defer cc.ReleaseMessage(response)
	require.Equal(t, codes.Content, response.Code())
	select {
	case <-processCalls:
	case <-ctx.Done():
		t.Fatal("configured received-message processor was not called")
	}
	select {
	case <-handlerCalls:
	case <-ctx.Done():
		t.Fatal("TCP server handler was not called")
	}
}

func TestServerCleanUpConns(t *testing.T) {
	ld, err := coapNet.NewTCPListener("tcp4", "")
	require.NoError(t, err)
	defer func() {
		errC := ld.Close()
		require.NoError(t, errC)
	}()

	ctx, cancel := context.WithTimeout(context.Background(), time.Second*8)
	defer cancel()

	checkClose := semaphore.NewWeighted(2)
	err = checkClose.Acquire(ctx, 2)
	require.NoError(t, err)
	defer func() {
		errA := checkClose.Acquire(ctx, 2)
		require.NoError(t, errA)
	}()

	sd := tcp.NewServer(options.WithOnNewConn(func(cc *client.Conn) {
		_, ok := cc.NetConn().(*tls.Conn)
		require.False(t, ok) // tcp without tls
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

	cc, err := tcp.Dial(ld.Addr().String())
	require.NoError(t, err)
	cc.AddOnClose(func() {
		checkClose.Release(1)
	})
	defer func() {
		errC := cc.Close()
		require.NoError(t, errC)
		<-cc.Done()
	}()
	ctxPing, cancel := context.WithTimeout(ctx, time.Second)
	defer cancel()
	err = cc.Ping(ctxPing)
	require.NoError(t, err)
}

func createTLSConfig() (serverConfig *tls.Config, clientConfig *tls.Config, clientSerial *big.Int, err error) {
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

	serverConfig = &tls.Config{
		Certificates: []tls.Certificate{*certificate},
		ClientAuth:   tls.RequireAndVerifyClientCert,
		ClientCAs:    certPool,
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

	clientConfig = &tls.Config{
		Certificates:       []tls.Certificate{*certificate},
		RootCAs:            certPool,
		InsecureSkipVerify: true,
	}

	return serverConfig, clientConfig, clientSerial, err
}

func TestServerSetContextValueWithPKI(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	serverCgf, clientCgf, clientSerial, err := createTLSConfig()
	require.NoError(t, err)

	ld, err := coapNet.NewTLSListener("tcp4", "", serverCgf)
	require.NoError(t, err)
	defer func() {
		errC := ld.Close()
		require.NoError(t, errC)
	}()

	onNewConn := func(cc *client.Conn) {
		require.NotNil(t, cc)
		tlscon, ok := cc.NetConn().(*tls.Conn)
		require.True(t, ok)
		// set connection context certificate
		clientCert := tlscon.ConnectionState().PeerCertificates[0]
		cc.SetContextValue("client-cert", clientCert)
	}
	handle := func(w *responsewriter.ResponseWriter[*client.Conn], r *pool.Message) {
		// get certificate from connection context
		clientCert := r.Context().Value("client-cert").(*x509.Certificate)
		require.Equal(t, clientCert.SerialNumber, clientSerial)
		require.NotNil(t, clientCert)
		errH := w.SetResponse(codes.Content, message.TextPlain, bytes.NewReader([]byte("done")))
		require.NoError(t, errH)
	}

	sd := tcp.NewServer(options.WithHandlerFunc(handle), options.WithOnNewConn(onNewConn))
	defer sd.Stop()
	go func() {
		errS := sd.Serve(ld)
		assert.NoError(t, errS)
	}()

	cc, err := tcp.Dial(ld.Addr().String(), options.WithTLS(clientCgf))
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

	ctx, cancel := context.WithTimeout(context.Background(), time.Second*8)
	defer cancel()

	ld, err := coapNet.NewTCPListener("tcp", "")
	require.NoError(t, err)
	defer func() {
		errC := ld.Close()
		require.NoError(t, errC)
	}()

	checkClose := semaphore.NewWeighted(2)
	err = checkClose.Acquire(ctx, 2)
	require.NoError(t, err)

	sd := tcp.NewServer(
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

	cc, err := tcp.Dial(
		ld.Addr().String(),
	)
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

	ld, err := coapNet.NewTCPListener("tcp", "")
	require.NoError(t, err)
	defer func() {
		errC := ld.Close()
		require.NoError(t, errC)
	}()

	ctx, cancel := context.WithTimeout(context.Background(), time.Second*8)
	defer cancel()

	checkClose := semaphore.NewWeighted(1)
	err = checkClose.Acquire(ctx, 1)
	require.NoError(t, err)
	sd := tcp.NewServer(
		options.WithOnNewConn(func(cc *client.Conn) {
			cc.AddOnClose(func() {
				checkClose.Release(1)
			})
		}),
		options.WithKeepAlive(3, 500*time.Millisecond, func(cc *client.Conn) {
			require.False(t, inactivityDetected.Load())
			inactivityDetected.Store(true)
			errC := cc.Close()
			require.NoError(t, errC)
		}),
		options.WithPeriodicRunner(periodic.New(ctx.Done(), time.Millisecond*100)),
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

	dialer := net.Dialer{}
	cc, err := dialer.DialContext(context.Background(), "tcp", ld.Addr().String())
	require.NoError(t, err)
	defer func() {
		_ = cc.Close()
	}()

	p := pool.NewMessage(ctx)
	p.SetCode(codes.GET)
	err = p.SetPath("/tmp")
	require.NoError(t, err)

	data, err := p.MarshalWithEncoder(coder.DefaultCoder)
	require.NoError(t, err)
	_, err = cc.Write(append(emptyCSM(), data...))
	require.NoError(t, err)

	err = checkClose.Acquire(ctx, 1)
	require.NoError(t, err)
	require.True(t, inactivityDetected.Load())
}

func TestServerRejectsOversizedMessageLength(t *testing.T) {
	ld, err := coapNet.NewTCPListener("tcp4", "")
	require.NoError(t, err)
	defer func() {
		errC := ld.Close()
		require.NoError(t, errC)
	}()

	ctx, cancel := context.WithTimeout(context.Background(), time.Second*8)
	defer cancel()

	var handlerCalled atomic.Bool
	connClosed := make(chan struct{})
	sd := tcp.NewServer(
		options.WithHandlerFunc(func(*responsewriter.ResponseWriter[*client.Conn], *pool.Message) {
			handlerCalled.Store(true)
		}),
		options.WithOnNewConn(func(cc *client.Conn) {
			cc.AddOnClose(func() {
				close(connClosed)
			})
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

	dialer := net.Dialer{}
	cc, err := dialer.DialContext(ctx, "tcp", ld.Addr().String())
	require.NoError(t, err)
	defer func() {
		_ = cc.Close()
	}()

	// Len=15, TKL=1 with an extended length that declares a 4 GiB message. Before the
	// total was computed in 64 bits it wrapped to 7 bytes, slipped under MaxMessageSize
	// and was dispatched as an empty GET.
	data := []byte{0xf1}
	data = binary.BigEndian.AppendUint32(data, 1<<32-coder.MessageLength15Base)
	data = append(data, byte(codes.GET), 0x01)
	_, err = cc.Write(data)
	require.NoError(t, err)

	select {
	case <-connClosed:
	case <-ctx.Done():
		require.FailNow(t, "connection was not closed")
	}
	require.False(t, handlerCalled.Load())
}

func TestCheckForLossOrder(t *testing.T) {
	ld, err := coapNet.NewTCPListener("tcp4", "")
	require.NoError(t, err)
	defer func() {
		errC := ld.Close()
		require.NoError(t, errC)
	}()

	ctx, cancel := context.WithTimeout(context.Background(), time.Second*8)
	defer cancel()

	const numMessages = 1000
	arrivedMessages := make([]uint64, 0, numMessages)
	var arrivedMessagesLock sync.Mutex

	sd := tcp.NewServer(options.WithHandlerFunc(func(resp *responsewriter.ResponseWriter[*client.Conn], req *pool.Message) {
		errH := resp.SetResponse(codes.Content, message.TextPlain, bytes.NewReader([]byte("1234")))
		require.NoError(t, errH)
		arrivedMessagesLock.Lock()
		defer arrivedMessagesLock.Unlock()
		arrivedMessages = append(arrivedMessages, binary.LittleEndian.Uint64(req.Token()))
	}))

	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		errS := sd.Serve(ld)
		assert.NoError(t, errS)
	}()
	defer func() {
		sd.Stop()
		wg.Wait()
	}()

	cc, err := tcp.Dial(ld.Addr().String())
	require.NoError(t, err)
	defer func() {
		errC := cc.Close()
		require.NoError(t, errC)
		<-cc.Done()
	}()
	for i := 0; i < numMessages; i++ {
		p, err := cc.NewGetRequest(ctx, "/tmp")
		require.NoError(t, err)
		bs := make([]byte, 8)
		binary.LittleEndian.PutUint64(bs, uint64(i))
		p.SetToken(bs)
		_, err = cc.Do(p)
		require.NoError(t, err)
	}
	arrivedMessagesLock.Lock()
	defer arrivedMessagesLock.Unlock()
	require.Len(t, arrivedMessages, numMessages)
	for idx, v := range arrivedMessages {
		require.Equal(t, uint64(idx), v)
	}
}

// readTCPFrame reads one RFC 8323 frame and returns its code and token.
func readTCPFrame(t *testing.T, conn net.Conn) (codes.Code, []byte) {
	t.Helper()
	header := make([]byte, 1)
	_, err := io.ReadFull(conn, header)
	require.NoError(t, err)
	length := int(header[0] >> 4)
	tkl := int(header[0] & 0x0f)
	require.LessOrEqual(t, tkl, 8, "TKL 9-15 is reserved (RFC 8323 section 3.2)")
	switch length {
	case 13:
		ext := make([]byte, 1)
		_, err = io.ReadFull(conn, ext)
		require.NoError(t, err)
		length = int(ext[0]) + 13
	case 14:
		ext := make([]byte, 2)
		_, err = io.ReadFull(conn, ext)
		require.NoError(t, err)
		length = int(binary.BigEndian.Uint16(ext)) + 269
	case 15:
		require.FailNow(t, "unexpected frame length")
	}
	rest := make([]byte, 1+tkl+length)
	_, err = io.ReadFull(conn, rest)
	require.NoError(t, err)
	return codes.Code(rest[0]), rest[1 : 1+tkl]
}

func TestServerHandlerPingReceivesPongWhileQueueIsFull(t *testing.T) {
	listener, err := coapNet.NewTCPListener("tcp4", "127.0.0.1:0")
	require.NoError(t, err)
	defer func() {
		errC := listener.Close()
		require.NoError(t, errC)
	}()

	pingStarted := make(chan struct{}, 1)
	pingResult := make(chan error, 1)
	s := tcp.NewServer(
		options.WithDisableTCPSignalMessageCSM(),
		options.WithDisablePeerTCPSignalMessageCSMs(),
		options.WithReceivedMessageQueueSize(1),
		options.WithHandlerFunc(func(w *responsewriter.ResponseWriter[*client.Conn], r *pool.Message) {
			if path, errP := r.Path(); errP == nil && path == "/ping" {
				ctx, cancel := context.WithTimeout(r.Context(), 5*time.Second)
				defer cancel()
				pingStarted <- struct{}{}
				pingResult <- w.Conn().Ping(ctx)
			}
		}),
	)
	var wg sync.WaitGroup
	defer func() {
		s.Stop()
		wg.Wait()
	}()
	wg.Add(1)
	go func() {
		defer wg.Done()
		errS := s.Serve(listener)
		assert.NoError(t, errS)
	}()

	peer, err := net.Dial("tcp4", listener.Addr().String())
	require.NoError(t, err)
	defer func() {
		errC := peer.Close()
		require.NoError(t, errC)
	}()

	// GET /ping, token=0x01 (RFC 8323 section 3.2 framing).
	_, err = peer.Write([]byte{0x51, 0x01, 0x01, 0xb4, 'p', 'i', 'n', 'g'})
	require.NoError(t, err)
	select {
	case <-pingStarted:
	case <-time.After(time.Second):
		require.FailNow(t, "handler did not start ping")
	}
	// Fill the received message queue before answering the ping.
	for i := range 8 {
		_, err = peer.Write([]byte{0x61, 0x01, byte(i + 2), 0xb5, 'o', 't', 'h', 'e', 'r'})
		require.NoError(t, err)
	}
	require.NoError(t, peer.SetReadDeadline(time.Now().Add(2*time.Second)))
	for {
		code, token := readTCPFrame(t, peer)
		if code == codes.Ping {
			pong := append([]byte{byte(len(token)), byte(codes.Pong)}, token...)
			_, err = peer.Write(pong)
			require.NoError(t, err)
			break
		}
	}
	select {
	case err = <-pingResult:
		require.NoError(t, err)
	case <-time.After(5 * time.Second):
		require.FailNow(t, "ping did not return")
	}
}

func TestServerSendsRequestSetAsResponse(t *testing.T) {
	listener, err := coapNet.NewTCPListener("tcp4", "127.0.0.1:0")
	require.NoError(t, err)
	defer func() { require.NoError(t, listener.Close()) }()
	s := tcp.NewServer(options.WithHandlerFunc(func(w *responsewriter.ResponseWriter[*client.Conn], r *pool.Message) {
		r.SetCode(codes.Content)
		r.Remove(message.URIPath)
		w.SetMessage(r)
	}))
	var wg sync.WaitGroup
	defer func() {
		s.Stop()
		wg.Wait()
	}()
	wg.Add(1)
	go func() {
		defer wg.Done()
		assert.NoError(t, s.Serve(listener))
	}()

	cc, err := tcp.Dial(listener.Addr().String())
	require.NoError(t, err)
	defer func() {
		require.NoError(t, cc.Close())
		<-cc.Done()
	}()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	resp, err := cc.Post(ctx, "/a", message.AppOctets, bytes.NewReader([]byte("echo")))
	require.NoError(t, err)
	require.Equal(t, codes.Content, resp.Code())
	body, err := resp.ReadBody()
	require.NoError(t, err)
	require.Equal(t, []byte("echo"), body)
}
