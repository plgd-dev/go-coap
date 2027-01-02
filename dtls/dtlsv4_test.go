package dtls_test

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/x509"
	"errors"
	"fmt"
	"net"
	"strings"
	"sync"
	"testing"
	"time"

	piondtlsv4 "github.com/pion/dtls/v4"
	"github.com/pion/dtls/v4/pkg/crypto/ciphersuite"
	"github.com/pion/dtls/v4/pkg/protocol"
	"github.com/pion/dtls/v4/pkg/protocol/recordlayer"
	"github.com/plgd-dev/go-coap/v3/dtls"
	dtlsServer "github.com/plgd-dev/go-coap/v3/dtls/server"
	"github.com/plgd-dev/go-coap/v3/examples/dtls/pki"
	"github.com/plgd-dev/go-coap/v3/internal/handshake"
	"github.com/plgd-dev/go-coap/v3/message"
	"github.com/plgd-dev/go-coap/v3/message/codes"
	"github.com/plgd-dev/go-coap/v3/message/pool"
	coapNet "github.com/plgd-dev/go-coap/v3/net"
	"github.com/plgd-dev/go-coap/v3/net/responsewriter"
	"github.com/plgd-dev/go-coap/v3/options"
	"github.com/plgd-dev/go-coap/v3/udp"
	"github.com/plgd-dev/go-coap/v3/udp/client"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

var testV4PSKKey = []byte{0xAB, 0xC1, 0x23}

// v4PSK returns the PSK option of pion/dtls/v4 for both roles.
func v4PSK() piondtlsv4.Option {
	return piondtlsv4.WithPSK(
		func() ([]piondtlsv4.PSK, error) {
			return []piondtlsv4.PSK{{Identity: []byte("go-coap client"), Key: testV4PSKKey}}, nil
		},
		func(identities [][]byte) (*piondtlsv4.PSK, error) {
			return &piondtlsv4.PSK{Identity: identities[0], Key: testV4PSKKey}, nil
		},
	)
}

// v4Versions lists the DTLS versions that the pion/dtls/v4 tests run with:
// DTLS 1.2 with a PSK cipher suite of OCF, and DTLS 1.3.
var v4Versions = []struct {
	name string
	opts []piondtlsv4.Option
}{
	{name: "dtls12", opts: []piondtlsv4.Option{
		piondtlsv4.WithMinVersion(protocol.Version1_2),
		piondtlsv4.WithMaxVersion(protocol.Version1_2),
		piondtlsv4.WithCipherSuites(ciphersuite.TLS_PSK_WITH_AES_128_CCM_8),
	}},
	{name: "dtls13", opts: []piondtlsv4.Option{
		piondtlsv4.WithMinVersion(protocol.Version1_3),
		piondtlsv4.WithMaxVersion(protocol.Version1_3),
	}},
}

func v4ServerOptions(opts ...piondtlsv4.Option) coapNet.DTLSv4ServerOptions {
	serverOpts := make([]piondtlsv4.ServerOption, 0, len(opts))
	for _, o := range opts {
		serverOpts = append(serverOpts, o)
	}
	return coapNet.NewDTLSv4ServerOptions(serverOpts...)
}

func v4ClientOptionList(opts ...piondtlsv4.Option) []piondtlsv4.ClientOption {
	clientOpts := make([]piondtlsv4.ClientOption, 0, len(opts))
	for _, o := range opts {
		clientOpts = append(clientOpts, o)
	}
	return clientOpts
}

func v4ClientOptions(opts ...piondtlsv4.Option) dtls.DTLSv4ClientOptions {
	return dtls.NewDTLSv4ClientOptions(v4ClientOptionList(opts...)...)
}

// serveDTLSv4 serves a pion/dtls/v4 listener with opts until the test ends
// and returns its address.
func serveDTLSv4(t *testing.T, serverOpts coapNet.DTLSv4ServerOptions, opts ...dtlsServer.Option) string {
	t.Helper()
	l, err := coapNet.NewDTLSListener("udp4", "127.0.0.1:0", serverOpts)
	require.NoError(t, err)
	sd := dtls.NewServer(opts...)
	serveDone := make(chan struct{})
	go func() {
		defer close(serveDone)
		// The cleanup can stop the server before Serve starts, as when the
		// test ends without a handshake; Serve then returns ErrServerClosed.
		if err := sd.Serve(l); !errors.Is(err, dtlsServer.ErrServerClosed) {
			assert.NoError(t, err)
		}
	}()
	t.Cleanup(func() {
		sd.Stop()
		<-serveDone
		_ = l.Close()
	})
	return l.Addr().String()
}

func closeClient(t *testing.T, cc *client.Conn) {
	t.Helper()
	require.NoError(t, cc.Close())
	<-cc.Done()
}

// TestDTLSv4PSK exchanges requests, one with a blockwise response, over
// pion/dtls/v4 with a PSK, for DTLS 1.2 and DTLS 1.3.
func TestDTLSv4PSK(t *testing.T) {
	for _, version := range v4Versions {
		t.Run(version.name, func(t *testing.T) {
			opts := append([]piondtlsv4.Option{v4PSK()}, version.opts...)
			addr := serveDTLSv4(t, v4ServerOptions(opts...),
				options.WithHandlerFunc(func(w *responsewriter.ResponseWriter[*client.Conn], r *pool.Message) {
					payload := []byte("b")
					if path, errP := r.Options().Path(); errP == nil && path == "/a" {
						payload = make([]byte, 5330)
					}
					assert.NoError(t, w.SetResponse(codes.Content, message.TextPlain, bytes.NewReader(payload)))
				}))

			cc, err := dtls.Dial(addr, v4ClientOptions(opts...))
			require.NoError(t, err)
			defer closeClient(t, cc)

			require.IsType(t, &piondtlsv4.Conn{}, cc.NetConn(), "Dial must use pion/dtls/v4")

			for path, want := range map[string][]byte{"/a": make([]byte, 5330), "/b": []byte("b")} {
				ctx, cancel := context.WithTimeout(context.Background(), Timeout)
				resp, err := cc.Get(ctx, path)
				cancel()
				require.NoError(t, err)
				require.Equal(t, codes.Content, resp.Code())
				body, err := resp.ReadBody()
				require.NoError(t, err)
				require.Equal(t, want, body)
			}
		})
	}
}

// createDTLSv4PKIOptions returns pion/dtls/v4 options of a server that
// requires a client certificate and of a client with such a certificate,
// both issued by one CA. serverExtra is appended to the server options.
func createDTLSv4PKIOptions(t *testing.T, serverExtra ...piondtlsv4.ServerOption) (coapNet.DTLSv4ServerOptions, dtls.DTLSv4ClientOptions, *x509.Certificate) {
	t.Helper()
	ca, rootBytes, _, caPriv, err := pki.GenerateCA()
	require.NoError(t, err)
	certPool, err := pki.LoadCertPool(rootBytes)
	require.NoError(t, err)
	certBytes, keyBytes, err := pki.GenerateCertificate(ca, caPriv, "server@test.com")
	require.NoError(t, err)
	serverCert, err := pki.LoadKeyAndCertificate(keyBytes, certBytes)
	require.NoError(t, err)
	certBytes, keyBytes, err = pki.GenerateCertificate(ca, caPriv, "client@test.com")
	require.NoError(t, err)
	clientCert, err := pki.LoadKeyAndCertificate(keyBytes, certBytes)
	require.NoError(t, err)
	clientInfo, err := x509.ParseCertificate(clientCert.Certificate[0])
	require.NoError(t, err)

	serverOpts := coapNet.NewDTLSv4ServerOptions(append([]piondtlsv4.ServerOption{
		piondtlsv4.WithCertificates(*serverCert),
		piondtlsv4.WithExtendedMasterSecret(piondtlsv4.RequireExtendedMasterSecret),
		piondtlsv4.WithClientCAs(certPool),
		piondtlsv4.WithClientAuth(piondtlsv4.RequireAndVerifyClientCert),
	}, serverExtra...)...)
	clientOpts := dtls.NewDTLSv4ClientOptions(
		piondtlsv4.WithCertificates(*clientCert),
		piondtlsv4.WithExtendedMasterSecret(piondtlsv4.RequireExtendedMasterSecret),
		piondtlsv4.WithRootCAs(certPool),
	)
	return serverOpts, clientOpts, clientInfo
}

// TestDTLSv4PKI verifies a request over pion/dtls/v4 with certificates on
// both sides, and that OnNewConn reads the client certificate from the
// connection state of the pion/dtls/v4 connection.
func TestDTLSv4PKI(t *testing.T) {
	serverOpts, clientOpts, clientInfo := createDTLSv4PKIOptions(t)
	type clientCertKey struct{}
	addr := serveDTLSv4(t, serverOpts,
		options.WithOnNewConn(func(cc *client.Conn) {
			dtlsConn, ok := cc.NetConn().(*piondtlsv4.Conn)
			if !assert.True(t, ok) {
				return
			}
			state, ok := dtlsConn.ConnectionState()
			if !assert.True(t, ok) || !assert.NotEmpty(t, state.PeerCertificates) {
				return
			}
			clientCert, err := x509.ParseCertificate(state.PeerCertificates[0])
			if assert.NoError(t, err) {
				cc.SetContextValue(clientCertKey{}, clientCert)
			}
		}),
		options.WithHandlerFunc(func(w *responsewriter.ResponseWriter[*client.Conn], r *pool.Message) {
			clientCert, _ := r.Context().Value(clientCertKey{}).(*x509.Certificate)
			if assert.NotNil(t, clientCert) {
				assert.Equal(t, clientInfo.SerialNumber, clientCert.SerialNumber)
			}
			assert.NoError(t, w.SetResponse(codes.Content, message.TextPlain, bytes.NewReader([]byte("done"))))
		}),
	)

	cc, err := dtls.Dial(addr, clientOpts)
	require.NoError(t, err)
	defer closeClient(t, cc)
	ctx, cancel := context.WithTimeout(context.Background(), Timeout)
	defer cancel()
	resp, err := cc.Get(ctx, "/")
	require.NoError(t, err)
	body, err := resp.ReadBody()
	require.NoError(t, err)
	require.Equal(t, []byte("done"), body)
}

// TestDialV4VerifiesDialledHost mirrors TestDialVerifiesDialledHost for
// pion/dtls/v4: the server certificate is verified against the dialled host
// unless a server name is given or hostname verification is disabled. A
// certificate without a subject alternative name, as OCF devices use, is
// accepted by an own verification callback.
func TestDialV4VerifiesDialledHost(t *testing.T) {
	ca, rootBytes, _, caPriv, err := pki.GenerateCA()
	require.NoError(t, err)
	certBytes, keyBytes, err := pki.GenerateCertificate(ca, caPriv, "server@test.com")
	require.NoError(t, err)
	cert, err := pki.LoadKeyAndCertificate(keyBytes, certBytes)
	require.NoError(t, err)
	template, err := x509.ParseCertificate(cert.Certificate[0])
	require.NoError(t, err)
	template.DNSNames = nil
	cert.Certificate[0], err = x509.CreateCertificate(rand.Reader, template, ca, template.PublicKey, caPriv)
	require.NoError(t, err)
	rootCAs, err := pki.LoadCertPool(rootBytes)
	require.NoError(t, err)

	// An OCF device certificate has no subject alternative name at all.
	ocfTemplate := *template
	ocfTemplate.IPAddresses = nil
	ocfTemplate.EmailAddresses = nil
	ocfTemplate.URIs = nil
	ocfCert := *cert
	ocfCert.Certificate = [][]byte{nil}
	ocfCert.Certificate[0], err = x509.CreateCertificate(rand.Reader, &ocfTemplate, ca, ocfTemplate.PublicKey, caPriv)
	require.NoError(t, err)

	addr := serveDTLSv4(t, coapNet.NewDTLSv4ServerOptions(piondtlsv4.WithCertificates(*cert)), options.WithErrors(func(error) {}))
	_, port, err := net.SplitHostPort(addr)
	require.NoError(t, err)
	ocfAddr := serveDTLSv4(t, coapNet.NewDTLSv4ServerOptions(piondtlsv4.WithCertificates(ocfCert)), options.WithErrors(func(error) {}))

	ping := func(cc *client.Conn, err error) error {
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
	udp4 := options.WithNetwork("udp4")
	quiet := options.WithErrors(func(error) {})
	dial := func(target string, cfg dtls.DTLSv4ClientOptions) error {
		return ping(dtls.Dial(target, cfg, udp4, quiet))
	}

	withOptions := func(host string, dtlsOpts ...piondtlsv4.ClientOption) error {
		dtlsOpts = append(dtlsOpts, piondtlsv4.WithRootCAs(rootCAs), piondtlsv4.WithInsecureSkipVerify(false))
		return dial(net.JoinHostPort(host, port), dtls.NewDTLSv4ClientOptions(dtlsOpts...))
	}
	withServerName := func(host, name string) error {
		return dial(net.JoinHostPort(host, port),
			dtls.NewDTLSv4ClientOptions(piondtlsv4.WithRootCAs(rootCAs)).WithServerName(name))
	}
	require.NoError(t, withOptions("127.0.0.1"))
	require.Error(t, withOptions("localhost"))
	require.NoError(t, withServerName("localhost", "127.0.0.1"))
	// A raw pion server name, empty or not, neither replaces the dialled host
	// nor turns the hostname check off.
	require.Error(t, withOptions("localhost", piondtlsv4.WithServerName("")))
	require.Error(t, withOptions("localhost", piondtlsv4.WithServerName("127.0.0.1")))
	require.NoError(t, withOptions("127.0.0.1", piondtlsv4.WithServerName("tenant.example")))
	require.Error(t, withServerName("localhost", ""))
	require.NoError(t, dial(net.JoinHostPort("localhost", port),
		dtls.NewDTLSv4ClientOptions(piondtlsv4.WithRootCAs(rootCAs)).WithoutHostnameVerification()))
	require.Error(t, dial(net.JoinHostPort("localhost", port),
		dtls.NewDTLSv4ClientOptions(piondtlsv4.WithRootCAs(x509.NewCertPool())).WithoutHostnameVerification()))
	require.Error(t, withOptions(""))
	require.NoError(t, withServerName("", "127.0.0.1"))
	require.NoError(t, dial(net.JoinHostPort("", port),
		dtls.NewDTLSv4ClientOptions(piondtlsv4.WithRootCAs(rootCAs)).WithoutHostnameVerification()))
	require.NoError(t, dial(net.JoinHostPort("localhost", port),
		dtls.NewDTLSv4ClientOptions(piondtlsv4.WithRootCAs(rootCAs)).WithServerName("tenant.example").WithoutHostnameVerification()))
	require.Error(t, dial(net.JoinHostPort("127.0.0.1", port),
		dtls.NewDTLSv4ClientOptions(piondtlsv4.WithRootCAs(x509.NewCertPool()))))

	// An OCF certificate fails the hostname check, but the chain alone is
	// verified without it, by the options or by an own callback.
	require.Error(t, dial(ocfAddr, dtls.NewDTLSv4ClientOptions(piondtlsv4.WithRootCAs(rootCAs))))
	require.NoError(t, dial(ocfAddr, dtls.NewDTLSv4ClientOptions(piondtlsv4.WithRootCAs(rootCAs)).WithoutHostnameVerification()))
	verifyChain := func(pool *x509.CertPool) func([][]byte, [][]*x509.Certificate) error {
		return func(rawCerts [][]byte, _ [][]*x509.Certificate) error {
			if len(rawCerts) == 0 {
				return errors.New("no certificate")
			}
			leaf, err := x509.ParseCertificate(rawCerts[0])
			if err != nil {
				return err
			}
			_, err = leaf.Verify(x509.VerifyOptions{Roots: pool, KeyUsages: []x509.ExtKeyUsage{x509.ExtKeyUsageAny}})
			return err
		}
	}
	require.NoError(t, dial(ocfAddr, dtls.NewDTLSv4ClientOptions(
		piondtlsv4.WithInsecureSkipVerify(true),
		piondtlsv4.WithVerifyPeerCertificate(verifyChain(rootCAs)),
	)))
	require.Error(t, dial(ocfAddr, dtls.NewDTLSv4ClientOptions(
		piondtlsv4.WithInsecureSkipVerify(true),
		piondtlsv4.WithVerifyPeerCertificate(verifyChain(x509.NewCertPool())),
	)))
}

// bindUDPPort binds a new socket to the port of addr on all interfaces. A
// socket that still holds the port makes it fail on every platform: Windows
// lets a socket bind a more specific address than the one a connected socket
// was bound to implicitly, but not the same wildcard address.
func bindUDPPort(t *testing.T, addr net.Addr) (*net.UDPConn, error) {
	t.Helper()
	udpAddr, ok := addr.(*net.UDPAddr)
	require.True(t, ok)
	return net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4zero, Port: udpAddr.Port})
}

// requireUDPSocketClosed checks that no socket holds the port of addr anymore,
// by binding a new one to it.
func requireUDPSocketClosed(t *testing.T, addr net.Addr) {
	t.Helper()
	socket, err := bindUDPPort(t, addr)
	require.NoError(t, err, "the UDP socket on %v is still open", addr)
	require.NoError(t, socket.Close())
}

// TestDialV4ClosesSocket checks that closing a client that Dial created over
// pion/dtls/v4 closes its DTLS connection and the UDP socket under it.
func TestDialV4ClosesSocket(t *testing.T) {
	addr := serveDTLSv4(t, v4ServerOptions(v4PSK()))
	for _, set := range []struct {
		name string
		opts []udp.Option
	}{
		{name: "nil", opts: nil},
		{name: "options", opts: []udp.Option{options.WithMTU(1024), options.WithMaxMessageSize(2048)}},
	} {
		t.Run(set.name, func(t *testing.T) {
			cc, err := dtls.Dial(addr, v4ClientOptions(v4PSK()), append([]udp.Option{options.WithNetwork("udp4")}, set.opts...)...)
			require.NoError(t, err)
			conn := cc.NetConn()
			localAddr := conn.LocalAddr()
			// The socket is bound while the client is open.
			probe, err := bindUDPPort(t, localAddr)
			if err == nil {
				_ = probe.Close()
			}
			require.Error(t, err)
			closeClient(t, cc)
			_, err = conn.Write([]byte{0})
			require.ErrorIs(t, err, piondtlsv4.ErrConnClosed, "Dial must close the connection it opened")
			requireUDPSocketClosed(t, localAddr)
		})
	}
}

// TestDialV4InvalidOptions checks that Dial reports invalid pion/dtls/v4
// options and closes the socket it dialled, and that NewDTLSListener reports
// invalid options.
func TestDialV4InvalidOptions(t *testing.T) {
	reserved, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	require.NoError(t, err)
	localAddr := reserved.LocalAddr()
	require.NoError(t, reserved.Close())
	_, err = dtls.Dial("127.0.0.1:5684", dtls.NewDTLSv4ClientOptions(piondtlsv4.WithConnectionID(nil, piondtlsv4.CIDPathMigrationReject)),
		options.WithNetwork("udp4"), options.WithDialer(&net.Dialer{LocalAddr: localAddr}))
	require.Error(t, err)
	requireUDPSocketClosed(t, localAddr)

	_, err = coapNet.NewDTLSListener("udp4", "127.0.0.1:0", coapNet.NewDTLSv4ServerOptions(piondtlsv4.WithCertificates()))
	require.Error(t, err)
}

// TestClientV4 creates a client over a pion/dtls/v4 connection dialled by the
// caller.
func TestClientV4(t *testing.T) {
	addr := serveDTLSv4(t, v4ServerOptions(v4PSK()))
	raddr, err := net.ResolveUDPAddr("udp4", addr)
	require.NoError(t, err)
	conn, err := piondtlsv4.Dial("udp4", raddr, v4PSK())
	require.NoError(t, err)
	cc := dtls.ClientV4(conn, options.WithCloseSocket())
	defer closeClient(t, cc)
	ctx, cancel := context.WithTimeout(context.Background(), Timeout)
	defer cancel()
	require.NoError(t, cc.Ping(ctx))
}

// TestDTLSv4ConnectionID establishes sessions with connection IDs, with the
// return routability check of RFC 9853 and with path migration rejected, and
// exchanges requests over them.
func TestDTLSv4ConnectionID(t *testing.T) {
	for _, policy := range []struct {
		name   string
		policy piondtlsv4.CIDPathMigrationPolicy
	}{
		{name: "rrc", policy: piondtlsv4.CIDPathMigrationRRC},
		{name: "reject", policy: piondtlsv4.CIDPathMigrationReject},
	} {
		for _, version := range v4Versions {
			t.Run(policy.name+"/"+version.name, func(t *testing.T) {
				opts := append([]piondtlsv4.Option{v4PSK()}, version.opts...)
				serverOpts := append([]piondtlsv4.Option{piondtlsv4.WithConnectionID(piondtlsv4.RandomCIDGenerator(8), policy.policy)}, opts...)
				clientOpts := append([]piondtlsv4.Option{piondtlsv4.WithConnectionID(piondtlsv4.RandomCIDGenerator(4), policy.policy)}, opts...)
				addr := serveDTLSv4(t, v4ServerOptions(serverOpts...),
					options.WithHandlerFunc(func(w *responsewriter.ResponseWriter[*client.Conn], _ *pool.Message) {
						assert.NoError(t, w.SetResponse(codes.Content, message.TextPlain, bytes.NewReader([]byte("cid"))))
					}))

				cc, err := dtls.Dial(addr, v4ClientOptions(clientOpts...))
				require.NoError(t, err)
				defer closeClient(t, cc)
				for range 3 {
					ctx, cancel := context.WithTimeout(context.Background(), Timeout)
					resp, err := cc.Get(ctx, "/")
					cancel()
					require.NoError(t, err)
					body, err := resp.ReadBody()
					require.NoError(t, err)
					require.Equal(t, []byte("cid"), body)
				}
			})
		}
	}
}

// TestServerV4DropsRecordLargerThanMTU mirrors TestServerDropsRecordLargerThanMTU
// for pion/dtls/v4, which returns the error of a record larger than the read
// buffer as is.
func TestServerV4DropsRecordLargerThanMTU(t *testing.T) {
	for _, version := range v4Versions {
		t.Run(version.name, func(t *testing.T) {
			opts := append([]piondtlsv4.Option{v4PSK()}, version.opts...)
			var serverErrors errorRecorder
			addr := serveDTLSv4(t, v4ServerOptions(opts...),
				options.WithMTU(256),
				options.WithErrors(serverErrors.record),
				options.WithHandlerFunc(func(w *responsewriter.ResponseWriter[*client.Conn], _ *pool.Message) {
					assert.NoError(t, w.SetResponse(codes.Changed, message.TextPlain, nil))
				}),
			)
			cc, err := dtls.Dial(addr, v4ClientOptions(opts...))
			require.NoError(t, err)
			defer closeClient(t, cc)

			ctx, cancel := context.WithTimeout(context.Background(), 500*time.Millisecond)
			defer cancel()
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
		})
	}
}

// TestDTLSv4OversizedMessageKeepsAssociation checks that pion/dtls/v4
// refusing to write a request, or a response, larger than one DTLS record
// fails that message only: the association serves the next request.
func TestDTLSv4OversizedMessageKeepsAssociation(t *testing.T) {
	const segments = 66 // 252 bytes each as an option: more than the 16384 bytes of a record
	segment := strings.Repeat("a", 250)
	for _, version := range v4Versions {
		t.Run(version.name, func(t *testing.T) {
			opts := append([]piondtlsv4.Option{v4PSK()}, version.opts...)
			var serverErrors errorRecorder
			addr := serveDTLSv4(t, v4ServerOptions(opts...),
				options.WithErrors(serverErrors.record),
				options.WithHandlerFunc(func(w *responsewriter.ResponseWriter[*client.Conn], r *pool.Message) {
					if err := w.SetResponse(codes.Content, message.TextPlain, nil); err != nil {
						t.Errorf("cannot set response: %v", err)
					}
					if path, _ := r.Options().Path(); path == "/big" {
						for range segments {
							if err := w.Message().AddOptionString(message.LocationPath, segment); err != nil {
								t.Errorf("cannot add option: %v", err)
							}
						}
					}
				}),
			)
			cc, err := dtls.Dial(addr, v4ClientOptions(opts...))
			require.NoError(t, err)
			defer closeClient(t, cc)
			get := func(path string, timeout time.Duration) error {
				ctx, cancel := context.WithTimeout(context.Background(), timeout)
				defer cancel()
				_, err := cc.Get(ctx, path)
				return err
			}

			require.ErrorIs(t, get(strings.Repeat("/"+segment, segments), Timeout), recordlayer.ErrInvalidPacketLength)
			require.NoError(t, get("/a", Timeout))

			require.ErrorIs(t, get("/big", 500*time.Millisecond), context.DeadlineExceeded)
			require.Eventually(t, func() bool {
				return serverErrors.is(recordlayer.ErrInvalidPacketLength)
			}, Timeout, time.Millisecond)
			require.NoError(t, get("/a", Timeout))
		})
	}
}

// TestDTLSv4ReceivesRecordUpToMTU exchanges requests larger than the default
// receive buffer of pion/dtls/v4, which the MTU allows, in both directions. The
// listener does not know the MTU, so its buffer is set by the application.
func TestDTLSv4ReceivesRecordUpToMTU(t *testing.T) {
	const mtu = 1 << 14
	// About 8500 bytes, as macOS sends no datagram above 9216 bytes by default. Options
	// are not split into blocks.
	path := strings.Repeat("/"+strings.Repeat("a", 255), 33)
	for _, version := range v4Versions {
		t.Run(version.name, func(t *testing.T) {
			opts := append([]piondtlsv4.Option{v4PSK()}, version.opts...)
			serverOpts := append([]piondtlsv4.Option{piondtlsv4.WithReceiveBufferSize(mtu + 2316)}, opts...)
			handler := options.WithHandlerFunc(func(w *responsewriter.ResponseWriter[*client.Conn], _ *pool.Message) {
				assert.NoError(t, w.SetResponse(codes.Content, message.TextPlain, nil))
			})
			accepted := make(chan *client.Conn, 1)
			addr := serveDTLSv4(t, v4ServerOptions(serverOpts...), options.WithMTU(mtu), handler,
				options.WithOnNewConn(func(cc *client.Conn) { accepted <- cc }))
			cc, err := dtls.Dial(addr, v4ClientOptions(opts...), options.WithMTU(mtu), handler)
			require.NoError(t, err)
			defer closeClient(t, cc)

			ctx, cancel := context.WithTimeout(context.Background(), Timeout)
			defer cancel()
			resp, err := cc.Get(ctx, path)
			require.NoError(t, err)
			require.Equal(t, codes.Content, resp.Code())
			resp, err = (<-accepted).Get(ctx, path)
			require.NoError(t, err)
			require.Equal(t, codes.Content, resp.Code())
		})
	}
}

// TestClientV4ReportsFailedHandshake mirrors TestClientReportsFailedHandshake
// for pion/dtls/v4: a failed handshake ends the client connection, is
// reported, and is not taken for a dropped DTLS record or a recoverable
// network error.
func TestClientV4ReportsFailedHandshake(t *testing.T) {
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
	wrongKey := func(t *testing.T) string {
		return serveDTLSv4(t, coapNet.NewDTLSv4ServerOptions(piondtlsv4.WithPSK(nil,
			func(identities [][]byte) (*piondtlsv4.PSK, error) {
				return &piondtlsv4.PSK{Identity: identities[0], Key: []byte{1, 2, 3}}, nil
			})), options.WithErrors(func(error) {}))
	}
	for name, peer := range map[string]func(t *testing.T) string{"closed port": closedPort, "silent peer": silentPeer, "wrong key": wrongKey} {
		t.Run(name, func(t *testing.T) {
			var clientErrors errorRecorder
			cc, err := dtls.Dial(peer(t), v4ClientOptions(v4PSK()),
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

// TestServerV4OnNewConnAfterHandshake checks that the server runs the
// pion/dtls/v4 handshake before OnNewConn, as it does for pion/dtls v3.
func TestServerV4OnNewConnAfterHandshake(t *testing.T) {
	var mutex sync.Mutex
	var states []piondtlsv4.State
	addr := serveDTLSv4(t, v4ServerOptions(v4PSK()), options.WithOnNewConn(func(cc *client.Conn) {
		dtlsConn, ok := cc.NetConn().(*piondtlsv4.Conn)
		if !assert.True(t, ok) {
			return
		}
		state, ok := dtlsConn.ConnectionState()
		assert.True(t, ok)
		mutex.Lock()
		states = append(states, state)
		mutex.Unlock()
	}))
	cc, err := dtls.Dial(addr, v4ClientOptions(v4PSK()))
	require.NoError(t, err)
	defer closeClient(t, cc)
	ctx, cancel := context.WithTimeout(context.Background(), Timeout)
	defer cancel()
	require.NoError(t, cc.Ping(ctx))
	mutex.Lock()
	defer mutex.Unlock()
	require.Len(t, states, 1)
	require.NotZero(t, states[0].CipherSuiteID)
}

// TestDTLSv4ConnectionIDPathMigration moves an established DTLS 1.3 client
// to another local socket, validated by the return routability check of
// RFC 9853, and checks that the server session moves to the new address: the
// server validates the new path itself, once the client writes on it, so the
// session follows after a few requests.
func TestDTLSv4ConnectionIDPathMigration(t *testing.T) {
	opts := []piondtlsv4.Option{
		v4PSK(),
		piondtlsv4.WithMinVersion(protocol.Version1_3),
		piondtlsv4.WithMaxVersion(protocol.Version1_3),
		piondtlsv4.WithConnectionID(piondtlsv4.RandomCIDGenerator(8), piondtlsv4.CIDPathMigrationRRC),
	}
	var mutex sync.Mutex
	var remotes []string
	addr := serveDTLSv4(t, v4ServerOptions(opts...),
		options.WithHandlerFunc(func(w *responsewriter.ResponseWriter[*client.Conn], _ *pool.Message) {
			mutex.Lock()
			remotes = append(remotes, w.Conn().RemoteAddr().String())
			mutex.Unlock()
			assert.NoError(t, w.SetResponse(codes.Content, message.TextPlain, bytes.NewReader([]byte("cid"))))
		}))
	raddr, err := net.ResolveUDPAddr("udp4", addr)
	require.NoError(t, err)
	conn, err := piondtlsv4.Dial("udp4", raddr, v4ClientOptionList(opts...)...)
	require.NoError(t, err)
	ctx, cancel := context.WithTimeout(context.Background(), Timeout)
	defer cancel()
	require.NoError(t, conn.HandshakeContext(ctx))
	cc := dtls.ClientV4(conn, options.WithCloseSocket())
	defer closeClient(t, cc)

	get := func() error {
		resp, errG := cc.Get(ctx, "/")
		if errG != nil {
			return errG
		}
		if resp.Code() != codes.Content {
			return fmt.Errorf("unexpected response code %v", resp.Code())
		}
		return nil
	}
	require.NoError(t, get())
	lastRemote := func() string {
		mutex.Lock()
		defer mutex.Unlock()
		return remotes[len(remotes)-1]
	}
	oldAddr := lastRemote()

	socket, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	require.NoError(t, err)
	path, err := conn.AddPath(socket)
	require.NoError(t, err)
	require.NoError(t, path.Probe(ctx))
	require.NoError(t, path.Switch())
	newAddr := conn.LocalAddr().String()
	require.Equal(t, socket.LocalAddr().String(), newAddr)
	require.NotEqual(t, oldAddr, newAddr)
	require.Eventually(t, func() bool {
		return get() == nil && lastRemote() == newAddr
	}, Timeout, 10*time.Millisecond)
}

// TestDTLSv4ClosedConnectionEndsSession closes the pion/dtls/v4 connection
// under a client and checks that both the client and the server sessions end,
// instead of reading on as after a dropped record.
func TestDTLSv4ClosedConnectionEndsSession(t *testing.T) {
	for _, version := range v4Versions {
		t.Run(version.name, func(t *testing.T) {
			opts := append([]piondtlsv4.Option{v4PSK()}, version.opts...)
			var serverErrors, clientErrors errorRecorder
			serverConns := make(chan *client.Conn, 1)
			addr := serveDTLSv4(t, v4ServerOptions(opts...),
				options.WithErrors(serverErrors.record),
				options.WithOnNewConn(func(cc *client.Conn) { serverConns <- cc }),
			)
			cc, err := dtls.Dial(addr, v4ClientOptions(opts...), options.WithErrors(clientErrors.record))
			require.NoError(t, err)
			defer closeClient(t, cc)
			ctx, cancel := context.WithTimeout(context.Background(), Timeout)
			defer cancel()
			require.NoError(t, cc.Ping(ctx))
			serverConn := <-serverConns

			require.NoError(t, cc.NetConn().Close())
			for name, done := range map[string]<-chan struct{}{"client": cc.Done(), "server": serverConn.Done()} {
				select {
				case <-done:
				case <-time.After(Timeout):
					t.Fatalf("the %v session did not end after its connection was closed", name)
				}
			}
			require.False(t, clientErrors.contains("DTLS record larger than the read buffer"))
			require.False(t, serverErrors.contains("DTLS record larger than the read buffer"))
		})
	}
}

// TestClientV4FailedHandshake creates a client over a pion/dtls/v4
// connection whose handshake has not run yet and fails for a wrong PSK: the
// request returns the handshake error, which is not taken for a dropped record,
// and the client connection ends.
func TestClientV4FailedHandshake(t *testing.T) {
	addr := serveDTLSv4(t, coapNet.NewDTLSv4ServerOptions(piondtlsv4.WithPSK(nil,
		func(identities [][]byte) (*piondtlsv4.PSK, error) {
			return &piondtlsv4.PSK{Identity: identities[0], Key: []byte{1, 2, 3}}, nil
		})), options.WithErrors(func(error) {}))
	raddr, err := net.ResolveUDPAddr("udp4", addr)
	require.NoError(t, err)
	conn, err := piondtlsv4.Dial("udp4", raddr, v4PSK())
	require.NoError(t, err)
	var clientErrors errorRecorder
	cc := dtls.ClientV4(conn, options.WithCloseSocket(), options.WithErrors(clientErrors.record))
	defer closeClient(t, cc)

	ctx, cancel := context.WithTimeout(context.Background(), Timeout)
	defer cancel()
	err = cc.Ping(ctx)
	require.Error(t, err)
	select {
	case <-cc.Done():
	case <-time.After(Timeout):
		t.Fatal("client connection did not end")
	}
	// Either Ping or the reader runs the handshake. Ping returns its error
	// either way: also when the reader ran it and closed the connection.
	var hsErr *handshake.Error
	require.ErrorAs(t, err, &hsErr)
	require.False(t, clientErrors.contains("DTLS record larger than the read buffer"))
}
