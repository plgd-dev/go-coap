package dtls_test

import (
	"context"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"errors"
	"net"
	"testing"
	"time"

	piondtls "github.com/pion/dtls/v3"
	"github.com/plgd-dev/go-coap/v3/dtls"
	"github.com/plgd-dev/go-coap/v3/examples/dtls/pki"
	coapNet "github.com/plgd-dev/go-coap/v3/net"
	"github.com/plgd-dev/go-coap/v3/options"
	"github.com/plgd-dev/go-coap/v3/udp/client"
	"github.com/stretchr/testify/require"
)

func TestDialVerifiesDialledHost(t *testing.T) {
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

	l, err := coapNet.NewDTLSListener("udp4", "127.0.0.1:0", coapNet.NewDTLSServerOptions(piondtls.WithCertificates(*cert)))
	require.NoError(t, err)
	s := dtls.NewServer(options.WithErrors(func(error) {}))
	served := make(chan struct{})
	go func() {
		defer close(served)
		_ = s.Serve(l)
	}()
	defer func() {
		s.Stop()
		<-served
	}()

	_, port, err := net.SplitHostPort(l.Addr().String())
	require.NoError(t, err)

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

	withOptions := func(host string, dtlsOpts ...piondtls.ClientOption) error {
		dtlsOpts = append(dtlsOpts, piondtls.WithRootCAs(rootCAs), piondtls.WithInsecureSkipVerify(false))
		return ping(dtls.Dial(net.JoinHostPort(host, port), dtls.NewDTLSClientOptions(dtlsOpts...), udp4, quiet))
	}
	require.NoError(t, withOptions("127.0.0.1"))
	require.Error(t, withOptions("localhost"))
	require.NoError(t, withOptions("localhost", piondtls.WithServerName("127.0.0.1")))
	require.NoError(t, ping(dtls.Dial(
		net.JoinHostPort("localhost", port),
		dtls.NewDTLSClientOptions(
			piondtls.WithRootCAs(rootCAs),
			piondtls.WithInsecureSkipVerify(false),
		).WithoutHostnameVerification(),
		udp4,
		quiet,
	)))
	require.Error(t, ping(dtls.Dial(
		net.JoinHostPort("localhost", port),
		dtls.NewDTLSClientOptions(piondtls.WithRootCAs(x509.NewCertPool())).WithoutHostnameVerification(),
		udp4,
		quiet,
	)))
	require.Error(t, withOptions(""))
	require.NoError(t, withOptions("", piondtls.WithServerName("127.0.0.1")))
	require.NoError(t, ping(dtls.Dial(
		net.JoinHostPort("", port),
		dtls.NewDTLSClientOptions(piondtls.WithRootCAs(rootCAs)).WithoutHostnameVerification(),
		udp4,
		quiet,
	)))
	require.NoError(t, ping(dtls.Dial(
		net.JoinHostPort("localhost", port),
		dtls.NewDTLSClientOptions(piondtls.WithRootCAs(rootCAs), piondtls.WithServerName("tenant.example")).WithoutHostnameVerification(),
		udp4,
		quiet,
	)))
	require.Error(t, ping(dtls.Dial(
		net.JoinHostPort("127.0.0.1", port),
		dtls.NewDTLSClientOptions(piondtls.WithRootCAs(x509.NewCertPool())),
		udp4,
		quiet,
	)))

	//nolint:staticcheck // Exercise the backward-compatible Dial config path.
	cfg := &piondtls.Config{RootCAs: rootCAs}
	require.Error(t, ping(dtls.Dial(net.JoinHostPort("localhost", port), cfg, udp4, quiet)))
	require.Empty(t, cfg.ServerName)
	require.Error(t, ping(dtls.Dial(net.JoinHostPort("", port), cfg, udp4, quiet)))
	cfg.ServerName = "127.0.0.1"
	require.NoError(t, ping(dtls.Dial(net.JoinHostPort("localhost", port), cfg, udp4, quiet)))
	require.NoError(t, ping(dtls.Dial(net.JoinHostPort("", port), cfg, udp4, quiet)))
	require.Equal(t, "127.0.0.1", cfg.ServerName)
}

// TestDialWithOwnPeerVerification covers OCF / iotivity-lite style device
// certificates: they carry no SAN and identify the device by the CN
// "uuid:<device-id>", which the client checks in its own callback.
func TestDialWithOwnPeerVerification(t *testing.T) {
	const deviceCN = "uuid:00000000-0000-0000-0000-000000000001"
	ca, rootBytes, _, caPriv, err := pki.GenerateCA()
	require.NoError(t, err)
	certBytes, keyBytes, err := pki.GenerateCertificate(ca, caPriv, "server@test.com")
	require.NoError(t, err)
	cert, err := pki.LoadKeyAndCertificate(keyBytes, certBytes)
	require.NoError(t, err)
	template, err := x509.ParseCertificate(cert.Certificate[0])
	require.NoError(t, err)
	template.Subject = pkix.Name{CommonName: deviceCN}
	template.RawSubject = nil
	template.DNSNames = nil
	template.IPAddresses = nil
	template.EmailAddresses = nil
	template.URIs = nil
	cert.Certificate[0], err = x509.CreateCertificate(rand.Reader, template, ca, template.PublicKey, caPriv)
	require.NoError(t, err)
	leaf, err := x509.ParseCertificate(cert.Certificate[0])
	require.NoError(t, err)
	require.Empty(t, leaf.DNSNames)
	require.Empty(t, leaf.IPAddresses)
	require.Empty(t, leaf.EmailAddresses)
	require.Equal(t, deviceCN, leaf.Subject.CommonName)
	rootCAs, err := pki.LoadCertPool(rootBytes)
	require.NoError(t, err)

	l, err := coapNet.NewDTLSListener("udp4", "127.0.0.1:0", coapNet.NewDTLSServerOptions(piondtls.WithCertificates(*cert)))
	require.NoError(t, err)
	s := dtls.NewServer(options.WithErrors(func(error) {}))
	served := make(chan struct{})
	go func() {
		defer close(served)
		_ = s.Serve(l)
	}()
	defer func() {
		s.Stop()
		<-served
	}()
	_, port, err := net.SplitHostPort(l.Addr().String())
	require.NoError(t, err)
	target := net.JoinHostPort("127.0.0.1", port)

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

	errRejected := errors.New("unexpected device")
	checkCN := func(raw []byte, want string) error {
		c, err := x509.ParseCertificate(raw)
		if err != nil {
			return err
		}
		if c.Subject.CommonName != want {
			return errRejected
		}
		return nil
	}
	// requireChain is false only with InsecureSkipVerify, where pion builds
	// no verified chains.
	verifyPeer := func(want string, requireChain bool) func([][]byte, [][]*x509.Certificate) error {
		return func(rawCerts [][]byte, verifiedChains [][]*x509.Certificate) error {
			if requireChain && len(verifiedChains) == 0 {
				return errors.New("no verified chain")
			}
			if len(rawCerts) == 0 {
				return errors.New("no peer certificate")
			}
			return checkCN(rawCerts[0], want)
		}
	}
	verifyConn := func(want string) func(*piondtls.State) error {
		return func(st *piondtls.State) error {
			if len(st.PeerCertificates) == 0 {
				return errors.New("no peer certificate")
			}
			return checkCN(st.PeerCertificates[0], want)
		}
	}

	type callbacks struct {
		peer func([][]byte, [][]*x509.Certificate) error
		conn func(*piondtls.State) error
	}
	dialOptions := func(_ *testing.T, roots *x509.CertPool, serverName string, insecure bool, cb callbacks) error {
		pionOpts := []piondtls.ClientOption{piondtls.WithRootCAs(roots), piondtls.WithInsecureSkipVerify(insecure)}
		if serverName != "" {
			pionOpts = append(pionOpts, piondtls.WithServerName(serverName))
		}
		o := dtls.NewDTLSClientOptions(pionOpts...)
		if cb.peer != nil {
			o = o.WithVerifyPeerCertificate(cb.peer)
		}
		if cb.conn != nil {
			o = o.WithVerifyConnection(cb.conn)
		}
		return ping(dtls.Dial(target, o, udp4, quiet))
	}
	dialLegacy := func(t *testing.T, roots *x509.CertPool, serverName string, insecure bool, cb callbacks) error {
		//nolint:staticcheck // Exercise the backward-compatible Dial config path.
		cfg := &piondtls.Config{
			RootCAs:               roots,
			ServerName:            serverName,
			InsecureSkipVerify:    insecure,
			VerifyPeerCertificate: cb.peer,
			VerifyConnection:      cb.conn,
		}
		err := ping(dtls.Dial(target, cfg, udp4, quiet))
		require.Equal(t, serverName, cfg.ServerName)
		return err
	}

	paths := map[string]func(*testing.T, *x509.CertPool, string, bool, callbacks) error{
		"DTLSClientOptions": dialOptions,
		"Config":            dialLegacy,
	}
	for pathName, dialWith := range paths {
		t.Run(pathName, func(t *testing.T) {
			dial := func(t *testing.T, serverName string, insecure bool, cb callbacks) error {
				t.Helper()
				return dialWith(t, rootCAs, serverName, insecure, cb)
			}
			kinds := map[string]func(want string) callbacks{
				"VerifyPeerCertificate": func(want string) callbacks {
					return callbacks{peer: verifyPeer(want, true)}
				},
				"VerifyConnection": func(want string) callbacks {
					return callbacks{conn: verifyConn(want)}
				},
			}
			for kindName, cb := range kinds {
				t.Run(kindName, func(t *testing.T) {
					if pathName == "Config" {
						// A *dtls.Config callback is additive: the dialled
						// host is still verified.
						t.Run("CallbackKeepsHostnameCheck", func(t *testing.T) {
							require.ErrorContains(t, dial(t, "", false, cb(deviceCN)), "doesn't contain any IP SANs")
						})
						return
					}
					t.Run("AcceptsDeviceWithoutSAN", func(t *testing.T) {
						require.NoError(t, dial(t, "", false, cb(deviceCN)))
					})
					t.Run("RejectingCallbackFails", func(t *testing.T) {
						require.ErrorContains(t, dial(t, "", false, cb("uuid:other")), errRejected.Error())
					})
					t.Run("ExplicitServerNameStillVerified", func(t *testing.T) {
						require.ErrorContains(t, dial(t, "device.example", false, cb(deviceCN)), "device.example")
					})
				})
			}
			t.Run("WithoutCallbackFailsOnHostname", func(t *testing.T) {
				require.ErrorContains(t, dial(t, "", false, callbacks{}), "doesn't contain any IP SANs")
			})
			// With a delegating callback, the chain is still verified.
			if pathName == "DTLSClientOptions" {
				t.Run("UntrustedRootFails", func(t *testing.T) {
					err := dialWith(t, x509.NewCertPool(), "", false, callbacks{peer: verifyPeer(deviceCN, false)})
					require.ErrorContains(t, err, "unknown authority")
				})
			}
			t.Run("InsecureSkipVerifyWithCallback", func(t *testing.T) {
				require.NoError(t, dial(t, "", true, callbacks{peer: verifyPeer(deviceCN, false)}))
				require.ErrorContains(t, dial(t, "", true, callbacks{peer: verifyPeer("uuid:other", false)}), errRejected.Error())
			})
		})
	}

	opts := func(extra ...piondtls.ClientOption) dtls.DTLSClientOptions {
		return dtls.NewDTLSClientOptions(append([]piondtls.ClientOption{piondtls.WithRootCAs(rootCAs)}, extra...)...)
	}
	t.Run("OpaquePionCallbackStillDerivesHostname", func(t *testing.T) {
		o := opts(piondtls.WithVerifyPeerCertificate(verifyPeer(deviceCN, true)))
		require.ErrorContains(t, ping(dtls.Dial(target, o, udp4, quiet)), "doesn't contain any IP SANs")
	})
	// A callback that is set and then replaced by nil skips the derived
	// hostname: pion must then refuse the nil callback, not accept the peer.
	t.Run("NilCallbackFailsClosed", func(t *testing.T) {
		o := opts().WithVerifyPeerCertificate(verifyPeer(deviceCN, true)).WithVerifyPeerCertificate(nil)
		require.ErrorContains(t, ping(dtls.Dial(target, o, udp4, quiet)), "non-nil callback")
		o = opts().WithVerifyConnection(verifyConn(deviceCN)).WithVerifyConnection(nil)
		require.ErrorContains(t, ping(dtls.Dial(target, o, udp4, quiet)), "non-nil callback")
	})
	t.Run("WithoutHostnameVerificationDropsExplicitServerName", func(t *testing.T) {
		o := opts(piondtls.WithServerName("device.example")).
			WithVerifyPeerCertificate(verifyPeer(deviceCN, true)).
			WithoutHostnameVerification()
		require.NoError(t, ping(dtls.Dial(target, o, udp4, quiet)))
	})
}
