package dtls_test

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"errors"
	"net"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	piondtls "github.com/pion/dtls/v3"
	"github.com/plgd-dev/go-coap/v3/dtls"
	"github.com/plgd-dev/go-coap/v3/examples/dtls/pki"
	coapNet "github.com/plgd-dev/go-coap/v3/net"
	"github.com/plgd-dev/go-coap/v3/options"
	"github.com/stretchr/testify/require"
)

const testDeviceCN = "uuid:00000000-0000-0000-0000-000000000001"

// newDeviceCertificate returns an OCF-style device certificate: no SAN and
// the CN "uuid:<device-id>", signed by a CA in the returned pool.
func newDeviceCertificate(t *testing.T) (*tls.Certificate, *x509.CertPool) {
	t.Helper()
	ca, rootBytes, _, caPriv, err := pki.GenerateCA()
	require.NoError(t, err)
	certBytes, keyBytes, err := pki.GenerateCertificate(ca, caPriv, "server@test.com")
	require.NoError(t, err)
	cert, err := pki.LoadKeyAndCertificate(keyBytes, certBytes)
	require.NoError(t, err)
	template, err := x509.ParseCertificate(cert.Certificate[0])
	require.NoError(t, err)
	template.Subject = pkix.Name{CommonName: testDeviceCN}
	template.RawSubject = nil
	template.DNSNames = nil
	template.IPAddresses = nil
	template.EmailAddresses = nil
	template.URIs = nil
	cert.Certificate[0], err = x509.CreateCertificate(rand.Reader, template, ca, template.PublicKey, caPriv)
	require.NoError(t, err)
	leaf, err := x509.ParseCertificate(cert.Certificate[0])
	require.NoError(t, err)
	for _, ext := range leaf.Extensions {
		require.False(t, ext.Id.Equal(oidSubjectAltName))
	}
	rootCAs, err := pki.LoadCertPool(rootBytes)
	require.NoError(t, err)
	return cert, rootCAs
}

// serveVerifyTestDTLS runs a go-coap DTLS server with the given pion options and
// returns its port.
func serveVerifyTestDTLS(t *testing.T, opts ...piondtls.ServerOption) string {
	t.Helper()
	l, err := coapNet.NewDTLSListener("udp4", "127.0.0.1:0", coapNet.NewDTLSServerOptions(opts...))
	require.NoError(t, err)
	s := dtls.NewServer(options.WithErrors(func(error) {}))
	served := make(chan struct{})
	go func() {
		defer close(served)
		_ = s.Serve(l)
	}()
	t.Cleanup(func() {
		s.Stop()
		<-served
	})
	_, port, err := net.SplitHostPort(l.Addr().String())
	require.NoError(t, err)
	return port
}

func dialAndPing(target string, o dtls.DTLSClientOptions) error {
	cc, err := dtls.Dial(target, o, options.WithNetwork("udp4"), options.WithErrors(func(error) {}))
	if err != nil {
		return err
	}
	defer func() {
		_ = cc.Close()
	}()
	ctx, cancel := context.WithTimeout(context.Background(), 4*time.Second)
	defer cancel()
	return cc.Ping(ctx)
}

func checkDeviceCN(raw []byte) error {
	c, err := x509.ParseCertificate(raw)
	if err != nil {
		return err
	}
	if c.Subject.CommonName != testDeviceCN {
		return errors.New("unexpected device")
	}
	return nil
}

// TestDialVerifyCallbackServerName checks the server name the client sends
// (SNI): none when a verification callback checks the identity, the dialled
// host otherwise, and an explicit piondtls.WithServerName in both cases.
func TestDialVerifyCallbackServerName(t *testing.T) {
	cert, rootCAs := newDeviceCertificate(t)
	var mu sync.Mutex
	var sni []string
	port := serveVerifyTestDTLS(t, piondtls.WithGetCertificate(func(hello *piondtls.ClientHelloInfo) (*tls.Certificate, error) {
		mu.Lock()
		defer mu.Unlock()
		sni = append(sni, hello.ServerName)
		return cert, nil
	}))
	// An IP address is never sent as SNI, so dial a host name.
	target := net.JoinHostPort("localhost", port)
	verifyConn := func(st *piondtls.State) error {
		if len(st.PeerCertificates) == 0 {
			return errors.New("no peer certificate")
		}
		return checkDeviceCN(st.PeerCertificates[0])
	}
	verifyPeer := func(rawCerts [][]byte, verifiedChains [][]*x509.Certificate) error {
		if len(verifiedChains) == 0 || len(rawCerts) == 0 {
			return errors.New("no verified chain")
		}
		return checkDeviceCN(rawCerts[0])
	}

	tests := []struct {
		name    string
		opts    dtls.DTLSClientOptions
		wantSNI string
		wantErr string
	}{
		{
			name:    "WithoutCallback",
			opts:    dtls.NewDTLSClientOptions(piondtls.WithRootCAs(rootCAs)),
			wantSNI: "localhost",
			wantErr: "localhost",
		},
		{
			name: "WithVerifyPeerCertificate",
			opts: dtls.NewDTLSClientOptions(piondtls.WithRootCAs(rootCAs)).WithVerifyPeerCertificate(verifyPeer),
		},
		{
			name: "WithVerifyConnection",
			opts: dtls.NewDTLSClientOptions(piondtls.WithRootCAs(rootCAs)).WithVerifyConnection(verifyConn),
		},
		{
			name: "WithVerifyConnectionAndServerName",
			opts: dtls.NewDTLSClientOptions(piondtls.WithRootCAs(rootCAs), piondtls.WithServerName("device.example")).
				WithVerifyConnection(verifyConn),
			wantSNI: "device.example",
			wantErr: "device.example",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			mu.Lock()
			sni = nil
			mu.Unlock()
			err := dialAndPing(target, tt.opts)
			if tt.wantErr == "" {
				require.NoError(t, err)
			} else {
				require.ErrorContains(t, err, tt.wantErr)
			}
			mu.Lock()
			defer mu.Unlock()
			require.NotEmpty(t, sni)
			for _, got := range sni {
				require.Equal(t, tt.wantSNI, got)
			}
		})
	}
}

type memorySessionStore struct {
	mu       sync.Mutex
	sessions map[string]piondtls.Session
}

func newMemorySessionStore() *memorySessionStore {
	return &memorySessionStore{sessions: make(map[string]piondtls.Session)}
}

func (s *memorySessionStore) Set(key []byte, session piondtls.Session) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.sessions[string(key)] = session
	return nil
}

func (s *memorySessionStore) Get(key []byte) (piondtls.Session, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.sessions[string(key)], nil
}

func (s *memorySessionStore) Del(key []byte) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.sessions, string(key))
	return nil
}

// TestDialVerifyCallbacksOnResumedSession documents which callback pion/dtls
// runs when the client resumes a cached session: VerifyPeerCertificate
// checks the cached certificates before the client offers the session and
// is not called again on the resumed handshake, while VerifyConnection runs
// on the resumed handshake too.
func TestDialVerifyCallbacksOnResumedSession(t *testing.T) {
	cert, rootCAs := newDeviceCertificate(t)
	port := serveVerifyTestDTLS(t, piondtls.WithCertificates(*cert), piondtls.WithSessionStore(newMemorySessionStore()))
	target := net.JoinHostPort("127.0.0.1", port)

	errRejected := errors.New("rejected by the test")
	var (
		peerCalls      atomic.Int32
		connCalls      atomic.Int32
		rejectPeerCall atomic.Int32 // 1-based index of a peer call to reject
		rejectConn     atomic.Bool
		mu             sync.Mutex
		sessionIDs     [][]byte // session ID seen by each VerifyConnection call
	)
	verifyPeer := func(rawCerts [][]byte, verifiedChains [][]*x509.Certificate) error {
		n := peerCalls.Add(1)
		if n == rejectPeerCall.Load() {
			return errRejected
		}
		if len(verifiedChains) == 0 || len(rawCerts) == 0 {
			return errors.New("no verified chain")
		}
		return checkDeviceCN(rawCerts[0])
	}
	verifyConn := func(st *piondtls.State) error {
		connCalls.Add(1)
		mu.Lock()
		sessionIDs = append(sessionIDs, bytes.Clone(st.SessionID))
		mu.Unlock()
		if rejectConn.Load() {
			return errRejected
		}
		if len(st.PeerCertificates) == 0 {
			return errors.New("no peer certificate")
		}
		return checkDeviceCN(st.PeerCertificates[0])
	}
	o := dtls.NewDTLSClientOptions(piondtls.WithRootCAs(rootCAs), piondtls.WithSessionStore(newMemorySessionStore())).
		WithVerifyPeerCertificate(verifyPeer).
		WithVerifyConnection(verifyConn)
	lastSessionID := func() []byte {
		mu.Lock()
		defer mu.Unlock()
		require.NotEmpty(t, sessionIDs)
		return sessionIDs[len(sessionIDs)-1]
	}

	// A full handshake calls both callbacks once and stores the session.
	require.NoError(t, dialAndPing(target, o))
	require.Equal(t, int32(1), peerCalls.Load())
	require.Equal(t, int32(1), connCalls.Load())
	first := lastSessionID()
	require.NotEmpty(t, first)

	// Resumption: VerifyPeerCertificate checks the cached certificates
	// before the session is offered, VerifyConnection runs on the resumed
	// handshake.
	require.NoError(t, dialAndPing(target, o))
	require.Equal(t, int32(2), peerCalls.Load())
	require.Equal(t, int32(2), connCalls.Load())
	require.Equal(t, first, lastSessionID(), "the second dial must resume the session")

	// VerifyPeerCertificate rejecting the cached certificates makes the
	// client run a full handshake, which calls it again.
	rejectPeerCall.Store(3)
	require.NoError(t, dialAndPing(target, o))
	require.Equal(t, int32(4), peerCalls.Load())
	require.Equal(t, int32(3), connCalls.Load())
	second := lastSessionID()
	require.NotEqual(t, first, second, "a rejected cached session must not be resumed")

	// VerifyConnection rejecting a resumed handshake makes the dial fail.
	rejectConn.Store(true)
	require.ErrorContains(t, dialAndPing(target, o), errRejected.Error())
	require.Equal(t, int32(5), peerCalls.Load())
	require.Equal(t, int32(4), connCalls.Load())
	require.Equal(t, second, lastSessionID(), "the rejected dial must have resumed the session")
}
